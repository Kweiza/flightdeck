package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/kweiza/flightdeck/internal/auth"
	"github.com/kweiza/flightdeck/internal/service"
	"github.com/kweiza/flightdeck/internal/window"
)

// 창 증표 파일(wcred.go)을 가짜 서버로 잰다. 창은 이 시험 프로세스 자신이다(harnessProcOf 를 이 pid 와 그 실제 시작 시각으로 바꾼다).

type wcredRig struct {
	t     *testing.T
	srv   *httptest.Server
	mu    sync.Mutex
	opens []map[string]any // 받은 세션 열기 본문(받은 순서)
	// claims 는 받은 선점 요청(POST …/claim) 본문이다(받은 순서 - 응답은 404, 본문만 잰다).
	claims []map[string]any
	keys   []string // 그 Idempotency-Key
	// reply 는 세션 열기 n 번째(0부터)의 응답이다: 상태 · 본문. nil 이면 옛 서버 꼴(창 칸 없음) 200.
	reply func(n int, body map[string]any) (int, string)
	down  bool // 참이면 모든 요청을 끊는다(미도달)
	state string
	home  string
	cwd   string
	token string
	k     window.Key
}

func newWcredRig(t *testing.T) *wcredRig {
	t.Helper()
	pid := os.Getpid()
	started, err := window.LaunchedOf(pid)
	if err != nil {
		t.Skipf("이 플랫폼은 프로세스 시작 시각을 못 읽는다: %v", err)
	}
	prev := harnessProcOf
	harnessProcOf = func(*App) (int, string) { return pid, started }
	t.Cleanup(func() { harnessProcOf = prev })
	r := &wcredRig{t: t, state: t.TempDir(), home: t.TempDir(), cwd: t.TempDir(), token: pastTestToken}
	r.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, q *http.Request) {
		r.mu.Lock()
		down := r.down
		r.mu.Unlock()
		if down {
			if c, _, err := w.(http.Hijacker).Hijack(); err == nil {
				c.Close()
			}
			return
		}
		w.Header().Set("Content-Type", "application/json")
		switch {
		case q.URL.Path == "/healthz":
			_, _ = w.Write([]byte(`{"ok":true,"db_ok":true,"api_version":"` + clientAPIVersion + `"}`))
		case q.Method == http.MethodPost && q.URL.Path == "/api/v1/sessions":
			var body map[string]any
			_ = json.NewDecoder(q.Body).Decode(&body)
			r.mu.Lock()
			n := len(r.opens)
			r.opens = append(r.opens, body)
			r.keys = append(r.keys, q.Header.Get("Idempotency-Key"))
			reply := r.reply
			r.mu.Unlock()
			code, out := http.StatusOK, `{"session":{"id":"s-1"},"project":{"id":"testproj"}}`
			if reply != nil {
				code, out = reply(n, body)
			}
			switch code {
			case replyDropAfterRead: // 요청을 다 받은 뒤 응답 없이 끊는다(보낸 뒤 연결 끊김 - 결과 모름)
				if c, _, err := w.(http.Hijacker).Hijack(); err == nil {
					c.Close()
				}
				return
			case replyCutBody: // 성공 상태 · 본문 길이를 알린 뒤 본문 앞 몫만 쓰고 끊는다(본문 끊김 - 결과 모름)
				if c, buf, err := w.(http.Hijacker).Hijack(); err == nil {
					_, _ = fmt.Fprintf(buf, "HTTP/1.1 201 Created\r\nContent-Type: application/json\r\nContent-Length: %d\r\n\r\n%s", len(out), out[:len(out)/2])
					_ = buf.Flush()
					c.Close()
				}
				return
			}
			w.WriteHeader(code)
			_, _ = w.Write([]byte(out))
		case q.Method == http.MethodPost && strings.HasSuffix(q.URL.Path, "/claim"):
			var body map[string]any
			_ = json.NewDecoder(q.Body).Decode(&body)
			r.mu.Lock()
			r.claims = append(r.claims, body)
			r.mu.Unlock()
			w.WriteHeader(http.StatusNotFound)
			_, _ = w.Write([]byte(`{"error":{"code":"not_found","message":"없음"}}`))
		default:
			w.WriteHeader(http.StatusNotFound)
			_, _ = w.Write([]byte(`{"error":{"code":"no_route","message":"없는 경로"}}`))
		}
	}))
	t.Cleanup(r.srv.Close)
	app := newApp(envOf(r.env("cc-x")), quietLogger(), r.cwd, strings.NewReader(""))
	r.k = spaced(window.Key{MachineID: app.machine, ClaudePID: pid, Started: started})
	return r
}

func (r *wcredRig) env(cc string) map[string]string {
	return map[string]string{"FD_STATE_DIR": r.state, "HOME": r.home, "FD_PROJECT": "testproj", "FD_LOG": "debug", "FD_URL": r.srv.URL,
		"FD_TOKEN": r.token, "CLAUDE_CODE_SESSION_ID": cc, "CLAUDE_CODE_SESSION_ATTENDED": "1"}
}

// launch 는 SessionStart 훅 하나를 이 시험 프로세스 안에서 돌린다(출력 · 로그).
func (r *wcredRig) launch(cc, source string) (out, logs string) {
	r.t.Helper()
	payload, _ := json.Marshal(map[string]string{"session_id": cc, "cwd": r.cwd, "hook_event_name": "SessionStart", "source": source})
	var o, e bytes.Buffer
	run([]string{"hook", "session-start", "--harness", "claude"}, envOf(r.env(cc)), bytes.NewReader(payload), &o, &e)
	return o.String(), e.String()
}

// open 은 n 번째 세션 열기 본문이다.
func (r *wcredRig) open(n int) map[string]any {
	r.t.Helper()
	r.mu.Lock()
	defer r.mu.Unlock()
	if n >= len(r.opens) {
		r.t.Fatalf("세션 열기 %d번째가 없다(받은 것 %d)", n, len(r.opens))
	}
	return r.opens[n]
}

func (r *wcredRig) path() string { return filepath.Join(r.state, wcredDirName, r.k.FileName()) }

// file 은 이 창의 증표 파일이다(ok 가 거짓이면 없음).
func (r *wcredRig) file() (wcredFile, bool) {
	r.t.Helper()
	raw, err := os.ReadFile(r.path())
	if os.IsNotExist(err) {
		return wcredFile{}, false
	}
	if err != nil {
		r.t.Fatal(err)
	}
	var f wcredFile
	if err := json.Unmarshal(raw, &f); err != nil {
		r.t.Fatal(err)
	}
	return f, true
}

func newCred(t *testing.T) string {
	t.Helper()
	c, err := auth.NewToken(auth.WindowCred)
	if err != nil {
		t.Fatal(err)
	}
	return c
}

func credReply(cred string, visit int) string {
	b, _ := json.Marshal(map[string]any{"session": map[string]any{"id": "s-1"}, "project": map[string]any{"id": "testproj"},
		"window_cred": cred, "visit": visit})
	return string(b)
}

func str(m map[string]any, k string) string { s, _ := m[k].(string); return s }

// 첫 띄움은 창 식별만 싣고 받은 증표를 파일(0600 · 폴더 0700)에 둔다. 다음 띄움(/clear)은 그 증표를 싣고 받은 방문을 더한다. 증표 원값은
// 증표 파일 밖 어디에도(상태 · 홈 폴더의 다른 파일 - 응답 캐시 포함, 훅 출력, 로그) 없다.
func TestSessionStartKeepsWindowCredOnlyInItsFile(t *testing.T) {
	r := newWcredRig(t)
	cred := newCred(t)
	r.reply = func(n int, _ map[string]any) (int, string) {
		if n == 0 {
			return http.StatusCreated, credReply(cred, 11)
		}
		return http.StatusCreated, credReply("", 12+n)
	}
	out1, log1 := r.launch("cc-a", "startup")
	first := r.open(0)
	win := windowIDOf(r.k)
	if str(first, "window") != win || str(first, "window_cred") != "" || first["attended"] == nil || first["launched"] != true {
		t.Fatalf("첫 띄움 본문 = window %q cred %q attended %v launched %v, want %q · 빈 증표 · 띄움 관측 · 띄움 표시", str(first, "window"),
			str(first, "window_cred"), first["attended"], first["launched"], win)
	}
	f, ok := r.file()
	if !ok || f.Cred != cred || f.Window != win || len(f.Visits) != 1 || f.Visits[0] != (wcredVisit{CC: "cc-a", Visit: 11}) {
		t.Fatalf("첫 띄움 뒤 파일 = %+v (%v)", f, ok)
	}
	for p, want := range map[string]fs.FileMode{r.path(): 0o600, filepath.Dir(r.path()): 0o700} {
		fi, err := os.Lstat(p)
		if err != nil || fi.Mode().Perm() != want {
			t.Fatalf("%s 권한 = %v (%v), want %v", p, fi.Mode().Perm(), err, want)
		}
	}
	out2, log2 := r.launch("cc-b", "clear")
	if got := str(r.open(1), "window_cred"); got != cred {
		t.Fatalf("다음 띄움이 실은 증표 = %q, want 파일의 증표", got)
	}
	if f, _ := r.file(); f.Cred != cred || len(f.Visits) != 2 || f.Visits[1] != (wcredVisit{CC: "cc-b", Visit: 13}) {
		t.Fatalf("다음 띄움 뒤 파일 = %+v", f)
	}
	// compact(같은 대화 · 같은 방문)는 목록을 늘리지 않는다.
	r.reply = func(int, map[string]any) (int, string) { return http.StatusOK, credReply("", 13) }
	r.launch("cc-b", "compact")
	if f, _ := r.file(); len(f.Visits) != 2 {
		t.Fatalf("같은 방문의 compact 뒤 방문 %d개, want 2", len(f.Visits))
	}
	secret := cred[len("fdw_"):]
	for name, s := range map[string]string{"출력1": out1, "출력2": out2, "로그1": log1, "로그2": log2} {
		if strings.Contains(s, secret) {
			t.Errorf("%s 에 증표 원값이 있다", name)
		}
	}
	if !strings.Contains(log1+log2, `"level":"DEBUG"`) && !strings.Contains(log1+log2, `"level":"INFO"`) {
		t.Fatal("전제: 로그를 못 모았다(FD_LOG=debug)")
	}
	scanned := 0
	for _, root := range []string{r.state, r.home} {
		_ = filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
			if err != nil || d.IsDir() || p == r.path() {
				return nil
			}
			raw, rerr := os.ReadFile(p)
			if rerr == nil {
				scanned++
				if bytes.Contains(raw, []byte(secret)) {
					t.Errorf("증표 원값이 %s 에 남았다", p)
				}
			}
			return nil
		})
	}
	if scanned == 0 {
		t.Fatal("전제: 훑은 다른 파일이 0개다")
	}
	var cached bool
	_ = filepath.WalkDir(r.state, func(p string, d fs.DirEntry, err error) error {
		if err == nil && !d.IsDir() && strings.Contains(p, "cache") {
			if raw, _ := os.ReadFile(p); bytes.Contains(raw, []byte(`"visit"`)) {
				cached = true
			}
		}
		return nil
	})
	if !cached {
		t.Fatal("전제: 세션 응답 캐시 파일을 못 찾았다(증표 없음 단정이 빈 것을 잰다)")
	}
}

// 옛 서버(창 칸 없는 응답) · 띄움이 아닌 열기에는 파일을 안 쓴다. 창 좌표를 못 지으면 창 식별을 안 싣는다.
func TestSessionStartWritesNoWcredWithoutAnIssuedCred(t *testing.T) {
	r := newWcredRig(t)
	r.launch("cc-a", "startup")
	if str(r.open(0), "window") == "" {
		t.Fatal("전제: 창 식별을 안 실었다")
	}
	if _, ok := r.file(); ok {
		t.Fatal("옛 서버 응답 뒤 증표 파일이 생겼다")
	}
	harnessProcOf = func(*App) (int, string) { return 0, "" }
	r.launch("cc-b", "clear")
	if b := r.open(1); str(b, "window") != "" || str(b, "window_cred") != "" {
		t.Fatalf("창 좌표 없이 실은 창 = %q %q", str(b, "window"), str(b, "window_cred"))
	}
}

// 캐시 갈래(서버 미도달)는 증표 파일을 안 고친다 - 캐시의 방문 번호는 지금 것이 아니다.
func TestSessionStartCacheBranchLeavesWcredAlone(t *testing.T) {
	r := newWcredRig(t)
	cred := newCred(t)
	r.reply = func(n int, _ map[string]any) (int, string) {
		if n == 0 {
			return http.StatusCreated, credReply(cred, 1)
		}
		return http.StatusCreated, credReply("", 2)
	}
	r.launch("cc-a", "startup")
	r.launch("cc-b", "clear")
	before, _ := os.ReadFile(r.path())
	r.mu.Lock()
	r.down = true
	r.mu.Unlock()
	out, _ := r.launch("cc-a", "resume") // cc-a 의 캐시(방문 1)로 연다
	if !strings.Contains(out, "캐시") {
		t.Fatalf("전제: 캐시 갈래가 아니다:\n%s", out)
	}
	if after, _ := os.ReadFile(r.path()); !bytes.Equal(before, after) {
		t.Fatalf("캐시 갈래가 증표 파일을 고쳤다:\n%s\n→\n%s", before, after)
	}
}

// 남의 창 파일 · 이 창 이름의 다른 창 내용 · 다른 서버 범위의 증표는 싣지 않는다. 이 창 이름의 파일을 못 읽으면 창 식별도 빼서 서버의
// 창을 폐기하지 않는다. 심볼릭 링크는 따라가지 않는다.
func TestWindowProofReadsOnlyThisWindowsCred(t *testing.T) {
	r := newWcredRig(t)
	app := newApp(envOf(r.env("cc-x")), quietLogger(), r.cwd, strings.NewReader(""))
	win := windowIDOf(r.k)
	dir := filepath.Join(r.state, wcredDirName)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	put := func(name string, f wcredFile) {
		raw, _ := json.Marshal(f)
		if err := os.WriteFile(filepath.Join(dir, name), raw, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	own := func(cred, scope string) wcredFile {
		return wcredFile{V: wcredV, MachineID: r.k.MachineID, ClaudePID: r.k.ClaudePID, ClaudeStarted: r.k.Started, Window: win, Scope: scope, Cred: cred, Host: testBoot()}
	}
	other := window.Key{MachineID: r.k.MachineID, ClaudePID: r.k.ClaudePID + 1, Started: r.k.Started, Space: r.k.Space}
	otherCred := newCred(t)
	put(other.FileName(), wcredFile{V: wcredV, MachineID: other.MachineID, ClaudePID: other.ClaudePID, ClaudeStarted: other.Started,
		Window: windowIDOf(other), Scope: app.credScope(), Cred: otherCred, Host: testBoot()})
	check := func(step, wantWin, wantCred string) {
		t.Helper()
		if w, c := app.windowProof(r.k); w != wantWin || c != wantCred {
			t.Errorf("%s: windowProof = %q %q, want %q %q", step, w, c, wantWin, wantCred)
		}
	}
	check("이 창 파일 없음(남의 창 파일만)", win, "")
	mine := newCred(t)
	put(r.k.FileName(), own(mine, app.credScope()))
	check("이 창 파일", win, mine)
	put(r.k.FileName(), own(mine, credScope("https://other.example")))
	check("다른 서버가 발급", win, "")
	put(r.k.FileName(), own(mine, credScope(r.srv.URL+"/other-prefix")))
	check("같은 origin 의 다른 경로 접두가 발급", win, "")
	// 토큰은 범위가 아니다 - 같은 서버의 재로그인(토큰 교체) 뒤에도 그 창의 증표를 싣는다(싣지 않으면 서버가 그 창을 폐기한다).
	relogin := map[string]string{}
	for k, v := range r.env("cc-x") {
		relogin[k] = v
	}
	relogin["FD_TOKEN"] = "fdd_" + strings.Repeat("Q", 43)
	put(r.k.FileName(), own(mine, app.credScope()))
	if w, c := newApp(envOf(relogin), quietLogger(), r.cwd, strings.NewReader("")).windowProof(r.k); w != win || c != mine {
		t.Errorf("토큰을 바꾼 같은 서버: windowProof = %q %q", w, c)
	}
	put(r.k.FileName(), own("fdd_"+strings.Repeat("Q", 43), app.credScope()))
	check("증표 칸이 창 증표 꼴이 아님(다른 종류의 비밀)", "", "")
	put(r.k.FileName(), own("fdw_깨짐", app.credScope()))
	check("증표 칸이 깨짐", "", "")
	bad := own(mine, app.credScope())
	bad.ClaudePID = other.ClaudePID
	put(r.k.FileName(), bad)
	check("이 창 이름에 다른 창 내용", "", "")
	nv := own(mine, app.credScope())
	nv.V = wcredV + 1
	put(r.k.FileName(), nv)
	check("다른 판 파일", "", "")
	if err := os.Remove(filepath.Join(dir, r.k.FileName())); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(dir, other.FileName()), filepath.Join(dir, r.k.FileName())); err != nil {
		t.Fatal(err)
	}
	check("심볼릭 링크", "", "")
	if w, c := app.windowProof(window.Key{}); w != "" || c != "" {
		t.Errorf("반쪽 좌표 = %q %q", w, c)
	}
}

// 결과를 모르는 세션 열기(보낸 뒤 응답을 잃음 - 상류 502 의 fd 꼴 아닌 본문)는 같은 키로 한 번 더 묻고, 재생된 증표를 파일에 둔다.
func TestSessionStartRetriesAnUnknownOutcomeWithTheSameKey(t *testing.T) {
	r := newWcredRig(t)
	cred := newCred(t)
	r.reply = func(n int, _ map[string]any) (int, string) {
		if n == 0 {
			return http.StatusBadGateway, "<html>bad gateway</html>"
		}
		return http.StatusCreated, credReply(cred, 1)
	}
	r.launch("cc-a", "startup")
	r.mu.Lock()
	keys := append([]string(nil), r.keys...)
	r.mu.Unlock()
	if len(keys) != 2 || keys[0] == "" || keys[0] != keys[1] {
		t.Fatalf("세션 열기 키 = %v, want 같은 키 둘", keys)
	}
	if f, ok := r.file(); !ok || f.Cred != cred {
		t.Fatalf("재문의 뒤 파일 = %+v (%v)", f, ok)
	}
}

// reply 가 낼 수 있는 특수 상태다(실제 상태가 아니라 끊는 꼴): 요청을 다 받은 뒤 응답 없이 끊기 · 성공 본문 중간에서 끊기.
const (
	replyDropAfterRead = -1
	replyCutBody       = -2
)

// 결과 모름의 흔한 갈래들 - 요청을 다 받은 뒤 연결이 끊김(보낸 뒤 응답을 잃음) · 성공 상태에서 본문이 끊김 - 도 같은 키로 한 번 더 묻고 재생된
// 증표를 파일에 둔다.
func TestSessionStartRetriesEveryUnknownOutcomeWithTheSameKey(t *testing.T) {
	for name, first := range map[string]int{"보낸 뒤 끊김": replyDropAfterRead, "본문 끊김": replyCutBody} {
		t.Run(name, func(t *testing.T) {
			r := newWcredRig(t)
			cred := newCred(t)
			r.reply = func(n int, _ map[string]any) (int, string) {
				if n == 0 {
					return first, credReply(cred, 1)
				}
				return http.StatusCreated, credReply(cred, 1)
			}
			r.launch("cc-a", "startup")
			r.mu.Lock()
			keys := append([]string(nil), r.keys...)
			r.mu.Unlock()
			if len(keys) != 2 || keys[0] == "" || keys[0] != keys[1] {
				t.Fatalf("세션 열기 키 = %v, want 같은 키 둘", keys)
			}
			if f, ok := r.file(); !ok || f.Cred != cred {
				t.Fatalf("재문의 뒤 파일 = %+v (%v)", f, ok)
			}
		})
	}
}

// 훅의 남은 몫이 다했으면(retry 가 0) 결과를 몰라도 다시 묻지 않는다 - 요청 하나, 증표 파일 없음.
func TestOpenSessionDoesNotRetryWithoutBudget(t *testing.T) {
	r := newWcredRig(t)
	r.reply = func(int, map[string]any) (int, string) { return replyDropAfterRead, "" }
	app := newApp(envOf(r.env("cc-a")), quietLogger(), r.cwd, strings.NewReader(""))
	asked := 0
	_, _, err := app.openSession(context.Background(), openReq{Project: "testproj", CCSessionID: "cc-a"},
		func() time.Duration { asked++; return 0 })
	r.mu.Lock()
	n := len(r.opens)
	r.mu.Unlock()
	if !errors.Is(err, ErrOutcomeUnknown) || asked != 1 || n != 1 {
		t.Fatalf("기한 없는 결과 모름: err %v · 기한 물음 %d · 요청 %d", err, asked, n)
	}
}

// 증표 파일의 읽고-고쳐-쓰기는 폴더 잠금 아래다: 남이 잠금을 쥔 채 낡은 읽기로 다시 쓰는 동안 keepWindowCred 는 기다렸다가 그 뒤의 파일에
// 제 방문을 얹는다 - 두 방문이 다 남는다. 잠금을 빼면 keepWindowCred 가 먼저 쓰고 남의 낡은 쓰기가 그 방문을 지운다.
func TestKeepWindowCredWaitsForTheDirLock(t *testing.T) {
	r := newWcredRig(t)
	app := newApp(envOf(r.env("cc-a")), quietLogger(), r.cwd, strings.NewReader(""))
	cred := newCred(t)
	scope := app.credScope()
	app.keepWindowCred(r.k, scope, "cc-a", service.SessionResult{WindowCred: cred, Visit: 1})
	stale, ok := r.file()
	if !ok || len(stale.Visits) != 1 {
		t.Fatalf("첫 방문 파일 = %+v (%v)", stale, ok)
	}
	d, err := openPrivDir(agentRoot(app.env, homeDir(app.env)), wcredDirName)
	if err != nil {
		t.Fatal(err)
	}
	defer d.close()
	waiting, done := make(chan struct{}, 1), make(chan struct{})
	if err := withDirLock(d, time.Second, func() error {
		prev := dirLockWait
		dirLockWait = func(string, time.Duration) { waiting <- struct{}{} }
		defer func() { dirLockWait = prev }()
		go func() {
			defer close(done)
			app.keepWindowCred(r.k, scope, "cc-c", service.SessionResult{Visit: 3})
		}()
		select { // 잠금을 기다리기 시작했거나(잠금 있음) 이미 끝났다(잠금 없음)
		case <-waiting:
		case <-done:
		case <-time.After(5 * time.Second):
			t.Fatal("keepWindowCred 가 기다리지도 끝나지도 않았다")
		}
		next := stale
		next.Visits = append(slices.Clone(stale.Visits), wcredVisit{CC: "cc-b", Visit: 2})
		buf, err := json.Marshal(next)
		if err != nil {
			return err
		}
		return d.writeAtomic(r.k.FileName(), buf)
	}); err != nil {
		t.Fatal(err)
	}
	<-done
	f, ok := r.file()
	want := []wcredVisit{{CC: "cc-a", Visit: 1}, {CC: "cc-b", Visit: 2}, {CC: "cc-c", Visit: 3}}
	if !ok || !slices.Equal(f.Visits, want) {
		t.Fatalf("겹친 쓰기 뒤 방문 = %+v (%v), want %+v", f.Visits, ok, want)
	}
}

// 쓰다 죽은 임시 파일(증표 원값)은 한 시간이 지나면 가지치기가 지운다. 새 임시 파일 · 잠금 파일 · 남의 기계 임시 파일은 둔다.
func TestPruneWcredTempsDropsOldTemps(t *testing.T) {
	r := newWcredRig(t)
	app := newApp(envOf(r.env("cc-a")), quietLogger(), r.cwd, strings.NewReader(""))
	app.keepWindowCred(r.k, app.credScope(), "cc-a", service.SessionResult{WindowCred: newCred(t), Visit: 1})
	dir := filepath.Join(r.state, wcredDirName)
	old := time.Now().Add(-2 * time.Hour)
	mine := "." + r.k.FileName() + ".tmp-00aa"
	fresh := "." + r.k.FileName() + ".tmp-00bb"
	others := ".zz-other-1-1.json.tmp-00cc"
	for _, n := range []string{mine, fresh, others} {
		if err := os.WriteFile(filepath.Join(dir, n), []byte(`{"cred":"x"}`), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	for _, n := range []string{mine, others} {
		if err := os.Chtimes(filepath.Join(dir, n), old, old); err != nil {
			t.Fatal(err)
		}
	}
	app.pruneWcredTemps(time.Now())
	for n, want := range map[string]bool{mine: false, fresh: true, others: true, r.k.FileName(): true, ".lock": true} {
		if _, err := os.Stat(filepath.Join(dir, n)); (err == nil) != want {
			t.Errorf("%s 남음 = %v, want %v", n, err == nil, want)
		}
	}
}

// 결과를 아는 거절(fd 꼴 오류)은 다시 묻지 않는다.
func TestSessionStartDoesNotRetryAKnownRefusal(t *testing.T) {
	r := newWcredRig(t)
	r.reply = func(int, map[string]any) (int, string) {
		return http.StatusForbidden, `{"error":{"code":"forbidden","message":"안 된다"}}`
	}
	r.launch("cc-a", "startup")
	r.mu.Lock()
	n := len(r.opens)
	r.mu.Unlock()
	if n != 1 {
		t.Fatalf("세션 열기 %d번, want 1", n)
	}
}

func TestNextWcred(t *testing.T) {
	h1, h2 := window.Host{ID: "i", Boot: "b1"}, window.Host{ID: "i", Boot: "b2"}
	h1j := window.Host{ID: "j", Boot: "b1"} // 같은 pid 표 · 다른 ID
	k := window.Key{MachineID: "m", ClaudePID: 7, Started: "1.5", Space: h1.Space()}
	base := func(cred string, vs ...wcredVisit) wcredFile {
		return wcredFile{V: wcredV, MachineID: "m", ClaudePID: 7, ClaudeStarted: "1.5", Window: windowIDOf(k), Scope: "s", Cred: cred, Visits: vs, Host: h1}
	}
	a1, b2 := wcredVisit{"a", 1}, wcredVisit{"b", 2}
	on := func(f wcredFile, h window.Host) wcredFile { f.Host = h; return f }
	cases := []struct {
		name      string
		prev      wcredFile
		ok        bool
		host      window.Host
		scope     string
		cred, cc  string
		visit     int64
		want      wcredFile
		wantWrite bool
	}{
		{"첫 증표", wcredFile{}, false, h1, "s", "c1", "a", 1, base("c1", a1), true},
		{"방문 더함", base("c1", a1), true, h1, "s", "", "b", 2, base("c1", a1, b2), true},
		{"같은 방문(compact)", base("c1", a1, b2), true, h1, "s", "", "b", 2, base("c1", a1, b2), false},
		{"같은 증표 재발급 응답(재생)", base("c1", a1), true, h1, "s", "c1", "a", 1, base("c1", a1), false},
		{"증표가 바뀌면 방문을 비운다", base("c1", a1, b2), true, h1, "s", "c2", "a", 9, base("c2", wcredVisit{"a", 9}), true},
		{"증표 없는 응답 · 파일 없음", wcredFile{}, false, h1, "s", "", "a", 1, wcredFile{}, false},
		{"증표 없는 응답 · 다른 범위", base("c1", a1), true, h1, "t", "", "b", 2, base("c1", a1), false},
		{"새 범위의 증표", base("c1", a1), true, h1, "t", "c1", "b", 2, func() wcredFile { f := base("c1", b2); f.Scope = "t"; return f }(), true},
		{"첫 증표 · 판별자 못 읽음은 안 쓴다", wcredFile{}, false, window.Host{}, "s", "c1", "a", 1, wcredFile{}, false},
		{"첫 증표 · 다른 pid 표의 판별자는 안 쓴다", wcredFile{}, false, h2, "s", "c1", "a", 1, wcredFile{}, false},
		{"첫 증표 · 같은 pid 표 다른 ID", wcredFile{}, false, h1j, "s", "c1", "a", 1, on(base("c1", a1), h1j), true},
		{"방문 더함 · 넘긴 판별자로 안 바꾼다", base("c1", a1), true, h1j, "s", "", "b", 2, base("c1", a1, b2), true},
		{"새 증표 · 앞 파일의 판별자를 둔다", base("c1", a1), true, h1j, "s", "c2", "a", 9, base("c2", wcredVisit{"a", 9}), true},
		{"새 증표 · 판별자 못 읽어도 앞 파일의 것", base("c1", a1), true, window.Host{}, "s", "c2", "a", 9, base("c2", wcredVisit{"a", 9}), true},
		{"같은 방문 · 판별자만 다름은 안 쓴다", base("c1", a1), true, h1j, "s", "", "a", 1, base("c1", a1), false},
	}
	for _, c := range cases {
		got, write := nextWcred(c.prev, c.ok, k, c.host, c.scope, c.cred, c.cc, c.visit)
		if write != c.wantWrite {
			t.Errorf("%s: write = %v", c.name, write)
		}
		gj, _ := json.Marshal(got)
		wj, _ := json.Marshal(c.want)
		if c.wantWrite && string(gj) != string(wj) {
			t.Errorf("%s: %s, want %s", c.name, gj, wj)
		}
	}
	f := base("c1")
	for i := range wcredVisitsMax + 3 {
		f, _ = nextWcred(f, true, k, h1, "s", "", "a", int64(i+1))
	}
	if len(f.Visits) != wcredVisitsMax || f.Visits[0].Visit != 4 || f.Visits[wcredVisitsMax-1].Visit != wcredVisitsMax+3 {
		t.Errorf("상한 뒤 방문 = %+v", f.Visits)
	}
}

func TestSessionCacheBody(t *testing.T) {
	plain := []byte(`{"session":{"id":"s"},"visit":3}`)
	if got := sessionCacheBody(plain); !bytes.Equal(got, plain) {
		t.Errorf("증표 없는 본문을 바꿨다: %s", got)
	}
	got := sessionCacheBody([]byte(`{"session":{"id":"s"},"window_cred":"fdw_secret","visit":3}`))
	if bytes.Contains(got, []byte("fdw_secret")) || !bytes.Contains(got, []byte(`"visit":3`)) || !bytes.Contains(got, []byte(`"id":"s"`)) {
		t.Errorf("증표를 뺀 본문 = %s", got)
	}
	if got := sessionCacheBody([]byte(`"window_cred" 깨진`)); got != nil {
		t.Errorf("못 푸는 본문 = %s, want nil(캐시 안 함)", got)
	}
}

// 끝난 지 오래된 창은 대화 비콘 · 증표 파일을 함께 걷고(증표 파일만 남은 창도), 산 창 · 남의 기계 파일과, 한 파일이라도 아직 젊은 끝난 창은
// 둔다(창의 나이는 그 창 파일 가운데 가장 새것).
func TestPruneRetiresWcredWithTheBeacon(t *testing.T) {
	r := newPastRig(t)
	r.hook("user-prompt", "UserPromptSubmit", "cc-live", "")
	var machine string
	for _, b := range r.beacons() {
		machine = b.MachineID
	}
	pid, started := harnessProcOf(nil)
	wdir := filepath.Join(r.state, wcredDirName)
	if err := os.MkdirAll(wdir, 0o700); err != nil {
		t.Fatal(err)
	}
	plantW := func(k window.Key) string {
		raw, _ := json.Marshal(wcredFile{V: wcredV, MachineID: k.MachineID, ClaudePID: k.ClaudePID, ClaudeStarted: k.Started,
			Window: windowIDOf(k), Cred: "fdw_x"})
		if err := os.WriteFile(filepath.Join(wdir, k.FileName()), raw, 0o600); err != nil {
			t.Fatal(err)
		}
		return k.FileName()
	}
	plantC := func(k window.Key) {
		raw, _ := json.Marshal(window.ConvBeaconOf(k, window.Host{}, "cc-dead"))
		if err := os.WriteFile(filepath.Join(r.state, convsDirName, k.FileName()), raw, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	live := plantW(window.Key{MachineID: machine, ClaudePID: pid, Started: started})
	deadBoth := window.Key{MachineID: machine, ClaudePID: pid, Started: "1.000001"}
	plantC(deadBoth)
	plantW(deadBoth)
	deadAlone := plantW(window.Key{MachineID: machine, ClaudePID: pid, Started: "1.000002"})
	foreign := plantW(window.Key{MachineID: "other-machine", ClaudePID: pid, Started: "1.000001"})
	halfYoung := window.Key{MachineID: machine, ClaudePID: pid, Started: "1.000003"}
	plantC(halfYoung)
	plantW(halfYoung)
	old := convRetireAge + time.Hour
	for _, p := range []string{filepath.Join(r.state, convsDirName, deadBoth.FileName()), filepath.Join(wdir, deadBoth.FileName()),
		filepath.Join(wdir, deadAlone), filepath.Join(wdir, foreign), filepath.Join(wdir, halfYoung.FileName())} {
		ageFile(t, p, old)
	}
	r.hook("session-start", "SessionStart", "cc-live", "resume")
	names := map[string]bool{}
	ents, _ := os.ReadDir(wdir)
	for _, e := range ents {
		names[e.Name()] = true
	}
	if names[deadBoth.FileName()] || names[deadAlone] || r.beacons2(t)[deadBoth.FileName()] {
		t.Errorf("끝난 창 파일이 남았다: %v", names)
	}
	if !names[live] || !names[foreign] {
		t.Errorf("산 창 · 남의 기계 증표 파일을 지웠다: %v", names)
	}
	if !names[halfYoung.FileName()] || !r.beacons2(t)[halfYoung.FileName()] {
		t.Errorf("비콘이 아직 젊은 끝난 창의 파일을 지웠다: %v", names)
	}
}

// testBoot 는 이 시험 프로세스의 지금 부팅 판별자다(convBootOf - ID 없음. 못 읽는 플랫폼이면 영값). 훅 · MCP 가 짓는 창 좌표의 pid 표가 이것의
// Space 다.
func testBoot() window.Host {
	h, _ := convBootOf()
	return h
}

// spaced 는 좌표 k 에 지금 pid 표(testBoot)를 단 것이다 - 훅 · MCP 가 짓는 창 좌표와 같다.
func spaced(k window.Key) window.Key {
	k.Space = testBoot().Space()
	return k
}
