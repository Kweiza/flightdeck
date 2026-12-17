package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/kweiza/flightdeck/internal/attach"
	"github.com/kweiza/flightdeck/internal/auth"
	"github.com/kweiza/flightdeck/internal/blob"
	"github.com/kweiza/flightdeck/internal/board"
	"github.com/kweiza/flightdeck/internal/model"
	"github.com/kweiza/flightdeck/internal/store"
)

// 기기 쪽 첨부의 끝-끝 시험(스펙 6.3 U-ATT 의 이 카드 몫): 실제 서버(계정 단계 · 첨부 볼륨) 앞에 세는 층을 끼우고, 이 판 fd 의 세 입구(CLI ·
// MCP · 작업자 닫기 훅)가 같은 쓰기 감싸개를 타서 본문의 로컬 경로 줄이 att 참조 · 못 올림으로만 나가는지, 서버가 받은 바이트가 파일과
// 같은지, 두 번째 같은 sha 는 PUT 0 인지 잰다.

const attCC = "0b3c1f9e-aaaa-4bbb-8ccc-ddddeeeeffff"

// attCounter 는 서버 앞의 세는 층이다: 첨부 HEAD · PUT 요청 수와 PUT 본문 바이트, 그리고 쓰기 POST 본문 전부(로컬 경로가 나갔나).
type attCounter struct {
	mu       sync.Mutex
	heads    int
	puts     int
	putBytes int64
	limits   int
	posts    []string
}

func (c *attCounter) wrap(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		p := r.URL.Path
		switch {
		case r.Method == http.MethodHead && strings.HasPrefix(p, "/api/v1/attachments/"):
			c.mu.Lock()
			c.heads++
			c.mu.Unlock()
		case r.Method == http.MethodPut && strings.HasPrefix(p, "/api/v1/attachments/"):
			c.mu.Lock()
			c.puts++
			c.mu.Unlock()
			r.Body = &countBody{r: r.Body, c: c}
		case r.Method == http.MethodGet && p == attachLimitsPath:
			c.mu.Lock()
			c.limits++
			c.mu.Unlock()
		case r.Method == http.MethodPost:
			b, _ := io.ReadAll(r.Body)
			r.Body = io.NopCloser(bytes.NewReader(b))
			c.mu.Lock()
			c.posts = append(c.posts, string(b))
			c.mu.Unlock()
		}
		next.ServeHTTP(w, r)
	})
}

func (c *attCounter) snap() (heads, puts int, bytes int64) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.heads, c.puts, c.putBytes
}

type countBody struct {
	r io.ReadCloser
	c *attCounter
}

func (b *countBody) Read(p []byte) (int, error) {
	n, err := b.r.Read(p)
	b.c.mu.Lock()
	b.c.putBytes += int64(n)
	b.c.mu.Unlock()
	return n, err
}
func (b *countBody) Close() error { return b.r.Close() }

// attRig 는 첨부 끝-끝 자리다.
type attRig struct {
	h       *harness
	root    string // 서버 항목 attach_roots(허가 목적지 묶음)
	scratch string // 이 세션 스크래치(임시 뿌리/<slug>/<cc>)
	tmpRoot string
	cnt     *attCounter
	tok     string
}

func newAttRig(t *testing.T) *attRig {
	t.Helper()
	h := newHarness(t)
	base := t.TempDir()
	r := &attRig{h: h, root: filepath.Join(base, "allowed"), tmpRoot: filepath.Join(base, "claude-tmp"), cnt: &attCounter{}}
	r.scratch = filepath.Join(r.tmpRoot, "-proj", attCC, "scratchpad")
	for _, d := range []string{r.root, r.tmpRoot, r.scratch} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			t.Fatal(err)
		}
		_ = os.Chmod(d, 0o700)
	}
	prev := claudeTmpRootsFn
	claudeTmpRootsFn = func() []string { return []string{r.tmpRoot} }
	t.Cleanup(func() { claudeTmpRootsFn = prev })

	att := h.svc.OpenAttachments(context.Background(), filepath.Join(base, "vol"), blob.DefaultLimits)
	if !att.Health().OK {
		t.Fatalf("첨부를 못 열었다: %+v", att.Health())
	}
	t.Cleanup(att.Close)
	tok, err := auth.NewToken(auth.DeviceToken)
	if err != nil {
		t.Fatal(err)
	}
	at := time.Now().UTC().Format("2006-01-02T15:04:05.000000Z")
	db := h.st.DB()
	if _, err := db.Exec(`INSERT INTO account(id, login, display_name, role, created_at) VALUES ($1,'acc-a','acc-a','admin',$2)`, store.OwnerAccountID, at); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`INSERT INTO machine(id, hostname, first_seen, last_seen, account_id, name, token_hash, token_prefix)
		VALUES ('m-att','m-att',$1,$1,$2,'m-att',$3,$4)`, at, store.OwnerAccountID, auth.Hash(tok), auth.Prefix(tok)); err != nil {
		t.Fatal(err)
	}
	r.tok = tok
	h.down()
	h.mode, h.att, h.wrap = auth.ModeAccounts, att, r.cnt.wrap
	h.up()
	// 설정: 서버 항목 하나(주소 = 하네스 서버) + 그 origin 의 기기 토큰 + attach_roots(허가 목적지 = 그 주소)
	path, _ := ConfigPath(envOf(h.env), h.home)
	origin, _ := OriginOf(h.srv.URL)
	dest, _ := AttachDest(h.srv.URL)
	rootID, _, err := attach.IdentifyRoot(r.root, "")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := UpdateConfigTokens(path, func(cfg *Config) ([]TokenChange, error) {
		cfg.Servers = []ServerEntry{{Name: "t", URL: h.srv.URL, AttachRoots: []string{r.root}, AttachFor: dest, AttachIDs: map[string]string{r.root: rootID}}}
		return []TokenChange{{Server: "t", Token: &StoredToken{Origin: origin, Token: tok}}}, nil
	}); err != nil {
		t.Fatal(err)
	}
	h.env[attachSwitchEnv] = "1"
	h.env["CLAUDE_CODE_SESSION_ID"] = attCC
	return r
}

func (r *attRig) file(t *testing.T, dir, name string, b []byte) string {
	t.Helper()
	p := filepath.Join(dir, name)
	if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, b, 0o600); err != nil {
		t.Fatal(err)
	}
	return p
}

// fetch 는 GET /att/{sha} 로 서버가 가진 바이트를 읽는다(기기 토큰 - 참조가 있어야 200).
func (r *attRig) fetch(t *testing.T, sha string) []byte {
	t.Helper()
	req, _ := http.NewRequest(http.MethodGet, r.h.srv.URL+"/att/"+sha, nil)
	req.Header.Set("Authorization", "Bearer "+r.tok)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET /att/%s = %d %s", sha[:12], resp.StatusCode, b)
	}
	return b
}

// assertNoLocalPaths 는 서버로 간 쓰기 본문 어디에도 로컬 뿌리 글자가 없는지 잰다.
func (r *attRig) assertNoLocalPaths(t *testing.T) {
	t.Helper()
	r.cnt.mu.Lock()
	defer r.cnt.mu.Unlock()
	for _, b := range r.cnt.posts {
		for _, p := range []string{r.root, r.tmpRoot} {
			if strings.Contains(b, p) || strings.Contains(b, strings.ReplaceAll(p, "/", `\/`)) {
				t.Fatalf("로컬 경로가 서버로 갔다: %s", clip(b, 400))
			}
		}
	}
}

func shaOf(b []byte) string { s := sha256.Sum256(b); return hex.EncodeToString(s[:]) }

func pngBytes(n int, fill byte) []byte {
	b := bytes.Repeat([]byte{fill}, n)
	copy(b, "\x89PNG\r\n\x1a\n")
	return b
}

func assertBoardV4(t *testing.T, body string) {
	t.Helper()
	d := board.DirectivesOf(body, board.Bases{})
	for _, vs := range [][]string{d.Images, d.Videos, d.Files} {
		for _, v := range vs {
			_, _, ref := board.AttachmentValue(v)
			if !ref && !strings.HasPrefix(v, attach.FailPrefix) && !strings.HasPrefix(v, "http") {
				t.Fatalf("V4: 보드가 로컬 경로를 그린다 %q\n%s", v, body)
			}
		}
	}
}

func TestAttachE2ECLI(t *testing.T) {
	r := newAttRig(t)
	img := pngBytes(4000, 3)
	p := r.file(t, r.root, "shots/a.png", img)
	s := r.file(t, r.scratch, "s.png", pngBytes(2000, 4))
	out := r.h.env["HOME"] // 쓰지 않는다 - 경로 글자가 아닌지 확인할 때 대조용
	_ = out
	code, o := r.h.run("그림: "+p+"\n그림: "+s+"\n파일: /etc/hosts\n", "add", "--id", "att-1", "--title", "t", "--body", "-")
	if code != 0 {
		t.Fatalf("add 실패 %d:\n%s", code, o)
	}
	mustContain(t, "꼬리", o, "첨부: 새로 올림 2 · 이미 있음 0 · 못 올림 1")
	mustContain(t, "고칠 길 안내", o, "고칠 길("+attach.ReasonOutside+"): 그 폴더를 fd attach --allow")
	it := r.h.item("att-1")
	assertBoardV4(t, it.Body)
	if !strings.Contains(it.Body, "그림: att:sha256:"+shaOf(img)+" a.png") || !strings.Contains(it.Body, "(못 올림: hosts, ") {
		t.Fatalf("본문:\n%s", it.Body)
	}
	if got := r.fetch(t, shaOf(img)); !bytes.Equal(got, img) {
		t.Fatal("서버가 가진 바이트가 파일과 다르다")
	}
	// 같은 주체 같은 sha 둘째 쓰기: HEAD 200 → PUT 0
	_, puts, _ := r.cnt.snap()
	code, o = r.h.run("그림: "+p, "note", "--kind", "decision", "--body", "-")
	if code != 0 {
		t.Fatalf("note 실패:\n%s", o)
	}
	if _, puts2, _ := r.cnt.snap(); puts2 != puts {
		t.Fatalf("둘째 같은 sha 가 다시 올라갔다(PUT %d → %d)", puts, puts2)
	}
	mustContain(t, "둘째 꼬리", o, "이미 있음 1")
	// amend: 있던 줄은 두고 새 줄만 바꾼다
	q := r.file(t, r.root, "b.png", pngBytes(3000, 5))
	cur := r.h.item("att-1").Body
	code, o = r.h.run(cur+"\n그림: "+q, "amend", "att-1", "--body", "-", "--reason", "그림 더함")
	if code != 0 {
		t.Fatalf("amend 실패:\n%s", o)
	}
	nb := r.h.item("att-1").Body
	assertBoardV4(t, nb)
	if !strings.Contains(nb, "att:sha256:"+shaOf(pngBytes(3000, 5))) || !strings.HasPrefix(nb, cur) {
		t.Fatalf("amend 본문:\n%s", nb)
	}
	r.assertNoLocalPaths(t)
}

func TestAttachE2EOffSwitchSendsBytesAsToday(t *testing.T) {
	r := newAttRig(t)
	p := r.file(t, r.root, "a.png", pngBytes(100, 1))
	r.h.env[attachSwitchEnv] = "0"
	if code, o := r.h.run("그림: "+p, "add", "--id", "att-off", "--title", "t", "--body", "-"); code != 0 || strings.Contains(o, "첨부:") {
		t.Fatalf("꺼짐인데 바꿨다(%d):\n%s", code, o)
	}
	if r.h.item("att-off").Body != "그림: "+p {
		t.Fatal("꺼짐은 오늘과 같은 바이트여야 한다")
	}
	if h, pu, _ := r.cnt.snap(); h+pu != 0 || r.cnt.limits != 0 {
		t.Fatal("꺼짐인데 첨부 요청을 했다")
	}
}

func TestAttachE2EFailureStillWritesAndHidesPath(t *testing.T) {
	r := newAttRig(t)
	p := r.file(t, r.root, "a.png", pngBytes(100, 1))
	r.h.down()
	inner := r.cnt.wrap
	r.h.wrap = func(next http.Handler) http.Handler {
		h := inner(next)
		return http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
			if req.Method == http.MethodPut && strings.HasPrefix(req.URL.Path, "/api/v1/attachments/") {
				w.Header().Set("Fd-Attachments", "1")
				w.Header().Set("Fd-Attachment-Error", "attachments_off")
				w.WriteHeader(http.StatusServiceUnavailable)
				return
			}
			h.ServeHTTP(w, req)
		})
	}
	r.h.up()
	code, o := r.h.run("그림: "+p, "add", "--id", "att-503", "--title", "t", "--body", "-")
	if code != 0 {
		t.Fatalf("첨부 실패가 쓰기를 막았다:\n%s", o)
	}
	if b := r.h.item("att-503").Body; b != "그림: (못 올림: a.png, "+attach.ReasonServerOff+")" {
		t.Fatalf("본문 %q", b)
	}
	r.assertNoLocalPaths(t)
}

func TestAttachE2EMCPWritesShareTheWrapper(t *testing.T) {
	r := newAttRig(t)
	r.h.env["FD_TIMEOUT"] = "5s" // mcpServe 의 30초 문맥 안에 올리기 예산이 남게(예산 = 문맥 남은 몫 - (HTTP 기한 + 5초))
	rig := newMCPRig(t, r.h, attCC)
	img := pngBytes(1500, 7)
	p := r.file(t, r.scratch, "m.png", img)
	frames := mcpServe(t, rig,
		mcpCall("add", map[string]any{"id": "att-m", "title": "t", "body": "그림: " + p}),
		mcpCall("note", map[string]any{"kind": "decision", "body": "영상: " + p, "item_id": "att-m"}),
	)
	if len(frames) != 2 {
		t.Fatalf("프레임 %d", len(frames))
	}
	text, _ := mcpText(t, frames[0])
	if !strings.Contains(text, "첨부: 새로 올림 1") || strings.Contains(text, r.tmpRoot) {
		t.Fatalf("MCP 꼬리에 첨부 줄이 없거나 로컬 경로가 실렸다:\n%s", text)
	}
	assertBoardV4(t, r.h.item("att-m").Body)
	for _, j := range r.h.judgments(model.JudgmentDecision) {
		assertBoardV4(t, j.Body)
	}
	if !bytes.Equal(r.fetch(t, shaOf(img)), img) {
		t.Fatal("바이트가 다르다")
	}
	r.assertNoLocalPaths(t)
}

func TestAttachE2EWorkerCloseHook(t *testing.T) {
	r := newAttRig(t)
	repo := fdRepo(t, true)
	r.h.addItem("att-w")
	r.h.addItem("att-sink")
	r.h.env["FD_FOLLOWUP_SINK"] = "att-sink"
	tu := r.h.launch(repo, "fd:att-w 하라")
	img := pngBytes(2500, 9)
	p := r.file(t, r.root, "w.png", img)
	q := r.file(t, r.root, "f.png", pngBytes(2600, 8))
	msg := "보고\nFD_FINISH att-w\n무엇을 했나\n그림: " + p + "\n" +
		`FD_FOLLOWUPS [{"title":"그림 하나 더","body":"그림: ` + q + `"}]` + "\nFD_END\n"
	_, out := r.h.run(closePayload(t, repo, "agent-att12345", tu, msg), "hook", "worker-close")
	if !strings.Contains(out, "att-w: finish done 완료") || !strings.Contains(out, "첨부: 새로 올림") || strings.Contains(out, r.root) {
		t.Fatalf("닫기 결과:\n%s", out)
	}
	var fin, sink string
	for _, j := range r.h.judgments(model.JudgmentHandoff) {
		fin = j.Body
	}
	for _, j := range r.h.judgments(model.JudgmentNotDone) {
		sink = j.Body
	}
	for _, b := range []string{fin, sink} {
		assertBoardV4(t, b)
	}
	if !strings.Contains(fin, "att:sha256:"+shaOf(img)) || !strings.Contains(sink, "att:sha256:"+shaOf(pngBytes(2600, 8))) {
		t.Fatalf("finish · 미룬 목록 본문:\n%s\n---\n%s", fin, sink)
	}
	if strings.Contains(r.h.closeLog(), r.root) {
		t.Fatal("훅 로그에 로컬 경로가 남았다")
	}
	r.assertNoLocalPaths(t)
}

// TestAttachE2ERetryReusesFirstRewrite 는 설계 B4 다: 커밋 직후 응답을 잃은 쓰기를 다시 하면(새 프로세스) 다시 올리지 않고 첫 바꾸기의
// (키, 바이트)를 그대로 보내 판단이 정확히 하나다 - 그사이 파일이 지워져도(다시 바꾸면 못 올림 줄이 돼 키가 갈린다).
func TestAttachE2ERetryReusesFirstRewrite(t *testing.T) {
	r := newAttRig(t)
	p := r.file(t, r.root, "r.png", pngBytes(1200, 2))
	r.h.down()
	inner := r.cnt.wrap
	lost := 0
	r.h.wrap = func(next http.Handler) http.Handler {
		h := inner(next)
		return http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
			if lost == 0 && req.Method == http.MethodPost && strings.Contains(req.URL.Path, "judgments") {
				lost++
				h.ServeHTTP(newDiscardWriter(), req)
				if hj, ok := w.(http.Hijacker); ok {
					if c, _, err := hj.Hijack(); err == nil {
						_ = c.Close()
						return
					}
				}
			}
			h.ServeHTTP(w, req)
		})
	}
	r.h.up()
	before := len(r.h.judgments(model.JudgmentDecision))
	r.h.run("그림: "+p, "note", "--kind", "decision", "--body", "-")
	if lost != 1 {
		t.Fatal("응답을 잃게 하지 못했다")
	}
	_ = os.Remove(p)
	_, puts, _ := r.cnt.snap()
	code, o := r.h.run("그림: "+p, "note", "--kind", "decision", "--body", "-")
	if code != 0 {
		t.Fatalf("다시 하기 실패:\n%s", o)
	}
	if n := len(r.h.judgments(model.JudgmentDecision)) - before; n != 1 {
		t.Fatalf("판단이 %d건이다 - 정확히 1이어야 한다", n)
	}
	if _, puts2, _ := r.cnt.snap(); puts2 != puts {
		t.Fatal("다시 하기가 다시 올렸다")
	}
	mustContain(t, "재사용 꼬리", o, "같은 요청의 첫 결과를 그대로 보냈다")
}

type discardWriter struct{ h http.Header }

func newDiscardWriter() *discardWriter               { return &discardWriter{h: http.Header{}} }
func (d *discardWriter) Header() http.Header         { return d.h }
func (d *discardWriter) Write(b []byte) (int, error) { return len(b), nil }
func (d *discardWriter) WriteHeader(int)             {}

// TestAttachRootsBoundToDestination 은 설계 B1 이다: attach_roots 는 허가한 목적지로 가는 요청에만 쓴다.
func TestAttachRootsBoundToDestination(t *testing.T) {
	e := ServerEntry{Name: "s", URL: "https://a.example:8443/fd", AttachRoots: []string{"/x"}, AttachFor: "https://a.example:8443/fd"}
	if got, why := AttachRootsFor(e, "https://a.example:8443/fd/"); len(got) != 1 || why != "" {
		t.Fatalf("같은 목적지: %v %q", got, why)
	}
	for _, u := range []string{"https://b.example:8443/fd", "https://a.example:9443/fd", "http://a.example:8443/fd", "https://a.example:8443/other"} {
		if got, why := AttachRootsFor(e, u); len(got) != 0 || why == "" {
			t.Fatalf("다른 목적지 %s 에 허가가 쓰였다", u)
		}
	}
	e.AttachFor = ""
	if got, _ := AttachRootsFor(e, e.URL); len(got) != 0 {
		t.Fatal("허가 목적지 없는 뿌리가 쓰였다")
	}
	// 설정 끝-끝: 주소를 바꾸면(옛 setup) · FD_TOKEN 으로 덮으면 뿌리가 없다
	dir := t.TempDir()
	get := envOf(map[string]string{"FD_STATE_DIR": dir, "HOME": dir})
	path, _ := ConfigPath(get, dir)
	write := func(url, forDest string) {
		if _, err := UpdateConfig(path, func(cfg *Config) error {
			cfg.Servers = []ServerEntry{{Name: "s", URL: url, AttachRoots: []string{"/x"}, AttachFor: forDest}}
			return nil
		}); err != nil {
			t.Fatal(err)
		}
	}
	a, _ := AttachDest("https://a.example")
	write("https://a.example", a)
	if ep := ResolveEndpointFor(get, dir, "", ""); len(ep.AttachRoots) != 1 {
		t.Fatalf("허가한 그대로인데 뿌리가 없다: %q", ep.AttachWhy)
	}
	write("https://moved.example", a)
	if ep := ResolveEndpointFor(get, dir, "", ""); len(ep.AttachRoots) != 0 || ep.AttachWhy == "" {
		t.Fatal("주소를 바꿨는데 옛 허가가 따라갔다")
	}
	write("https://a.example", a)
	tok := envOf(map[string]string{"FD_STATE_DIR": dir, "HOME": dir, "FD_TOKEN": "x"})
	if ep := ResolveEndpointFor(tok, dir, "", ""); len(ep.AttachRoots) != 0 {
		t.Fatal("FD_TOKEN 으로 덮었는데 허가가 쓰였다")
	}
	other := envOf(map[string]string{"FD_STATE_DIR": dir, "HOME": dir, "FD_URL": "https://b.example"})
	if ep := ResolveEndpointFor(other, dir, "", ""); len(ep.AttachRoots) != 0 {
		t.Fatal("FD_URL 로 다른 서버를 가리켰는데 허가가 쓰였다")
	}
	_ = json.Valid
}

// TestAttachE2ECrossServerSendsNothing 은 서버 사이 시험이다: 다른 서버(A)에 허가한 attach_roots 속 파일을 이 서버(B)로 가는 쓰기에 적으면
// 허용 폴더 밖으로 거절되고 B 에는 HEAD · PUT 이 한 번도 안 가며, 쓰기 자체는 경로 없이 남는다.
func TestAttachE2ECrossServerSendsNothing(t *testing.T) {
	r := newAttRig(t)
	a := httptest.NewServer(http.NotFoundHandler())
	t.Cleanup(a.Close)
	destA, _ := AttachDest(a.URL)
	path, _ := ConfigPath(envOf(r.h.env), r.h.home)
	if _, err := UpdateConfig(path, func(cfg *Config) error {
		cfg.Servers[0].AttachFor = destA // 이 기기는 r.root 를 A 에게만 허가했다
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	p := r.file(t, r.root, "only-a.png", pngBytes(1000, 7))
	code, o := r.h.run("그림: "+p, "add", "--id", "att-x", "--title", "t", "--body", "-")
	if code != 0 {
		t.Fatalf("add 실패 %d:\n%s", code, o)
	}
	if heads, puts, n := r.cnt.snap(); heads+puts != 0 || n != 0 {
		t.Fatalf("B 로 첨부 왕복이 갔다: HEAD %d PUT %d 바이트 %d", heads, puts, n)
	}
	body := r.h.item("att-x").Body
	if !strings.Contains(body, "(못 올림: only-a.png, "+attach.ReasonOutside+")") {
		t.Fatalf("본문:\n%s", body)
	}
	r.assertNoLocalPaths(t)
}
