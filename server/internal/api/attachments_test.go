package api

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	rtmetrics "runtime/metrics"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/kweiza/flightdeck/internal/auth"
	"github.com/kweiza/flightdeck/internal/blob"
	"github.com/kweiza/flightdeck/internal/model"
	"github.com/kweiza/flightdeck/internal/screen"
	"github.com/kweiza/flightdeck/internal/service"
	"github.com/kweiza/flightdeck/internal/store"
)

// 첨부 표면을 실제 사슬 · 실제 연결(httptest.Server)로 잰다. 스펙 6.3 U-ATT 의 이 카드 몫 성공 기준이 줄마다 여기 단정으로 있다:
//   - 200 MiB 올리기 동안 서버 메모리 증가 ≤ 64 MB(TestUploadStreamsWithoutBuffering)
//   - 판단 쓰기 1 MiB + 1 은 그대로 413(TestNonUploadBodiesKeepTheCap)
//   - 남의 sha HEAD 404 · 내 것 200(TestHeadOnlyForUploaderOrViewer)
//   - 남의 미참조 sha 를 인용한 쓰기의 참조 0 · GET 404(TestCitingOthersUnreferencedSHA)
//   - 내려받기: 무로그인 401 · 끈 계정 401 · 참조 없음 404 · 다른 서버 토큰 401(TestGetAttGate)
//   - 해시 어긋남 거절(TestUploadHashMismatch) · 같은 주체 둘째 올리기 0 바이트(TestSecondUploadSendsNoBody) · 용량 507(TestQuota507)

type attEnv struct {
	*env
	ts         *httptest.Server
	att        *service.Attachments
	dir        string
	tokA, tokB string
	accA       string
}

func newAttEnv(t *testing.T, lim blob.Limits) *attEnv {
	t.Helper()
	e := newEnv(t, func(o *Options) { o.Token = sharedToken })
	a := e.bootstrapOn("owner").AccountID
	e.member("b")
	tokA, tokB := e.device("m-a", a), e.device("m-b", "b")
	dir := t.TempDir()
	att := e.svc.OpenAttachments(context.Background(), dir, lim)
	if !att.Health().OK {
		t.Fatalf("첨부를 못 열었다: %+v", att.Health())
	}
	t.Cleanup(att.Close)
	e.srv.opt.Attachments = att
	ts := httptest.NewServer(e.h)
	t.Cleanup(ts.Close)
	return &attEnv{env: e, ts: ts, att: att, dir: dir, tokA: tokA, tokB: tokB, accA: a}
}

func pngBody(n int, fill byte) []byte {
	b := bytes.Repeat([]byte{fill}, n)
	copy(b, "\x89PNG\r\n\x1a\n")
	return b
}

func hexSHA(b []byte) string {
	s := sha256.Sum256(b)
	return hex.EncodeToString(s[:])
}

// req 는 실제 연결로 요청 하나를 보낸다. 본문은 다 읽어 닫는다.
func (e *attEnv) req(t *testing.T, method, path, tok string, body io.Reader, size int64, hdr ...string) (*http.Response, string) {
	t.Helper()
	r, err := http.NewRequest(method, e.ts.URL+path, body)
	if err != nil {
		t.Fatal(err)
	}
	if body != nil {
		r.ContentLength = size
	}
	if tok != "" {
		r.Header.Set("Authorization", "Bearer "+tok)
	}
	for i := 0; i+1 < len(hdr); i += 2 {
		r.Header.Set(hdr[i], hdr[i+1])
	}
	resp, err := e.ts.Client().Do(r)
	if err != nil {
		t.Fatalf("%s %s: %v", method, path, err)
	}
	b, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	return resp, string(b)
}

func (e *attEnv) put(t *testing.T, tok string, body []byte) (*http.Response, string) {
	t.Helper()
	return e.req(t, http.MethodPut, "/api/v1/attachments/"+hexSHA(body), tok, bytes.NewReader(body), int64(len(body)))
}

func (e *attEnv) files(t *testing.T, sub string) int {
	t.Helper()
	n := 0
	_ = filepath.WalkDir(filepath.Join(e.dir, sub), func(_ string, d os.DirEntry, err error) error {
		if err == nil && !d.IsDir() {
			n++
		}
		return nil
	})
	return n
}

// cite 는 계정 a 로 본문에 sha 를 인용한 카드를 원장에 직접 쓴다(참조 채우기는 store 의 작성자 안이다).
func (e *attEnv) cite(t *testing.T, id, sha string) {
	t.Helper()
	e.citeAs(t, auth.WithPrincipal(context.Background(), auth.Principal{Kind: auth.KindDevice, AccountID: e.accA, MachineID: "m-a"}), id, sha)
}

// citeAs 는 ctx 의 주체로 본문에 sha 를 인용한 카드를 원장에 직접 쓴다.
func (e *attEnv) citeAs(t *testing.T, ctx context.Context, id, sha string) {
	t.Helper()
	if err := e.st.AddItem(ctx, model.Item{Project: testProject, ID: id, Title: id, Body: "그림: att:sha256:" + sha, Paths: []string{"x/"}}); err != nil {
		t.Fatal(err)
	}
}

func (e *attEnv) seedProject(t *testing.T) {
	t.Helper()
	e.openSessionWith("cc-att", map[string]any{"machine_id": "m-a"}, bearer(e.tokA))
}

func TestUploadThenHeadThenGet(t *testing.T) {
	e := newAttEnv(t, blob.DefaultLimits)
	e.seedProject(t)
	body := pngBody(70000, 3)
	sha := hexSHA(body)
	resp, out := e.put(t, e.tokA, body)
	if resp.StatusCode != http.StatusCreated || !strings.Contains(out, `"class":"image"`) || resp.Header.Get(HeaderAttachments) != "1" {
		t.Fatalf("PUT %d %s", resp.StatusCode, out)
	}
	if resp, _ := e.req(t, http.MethodHead, "/api/v1/attachments/"+sha, e.tokA, nil, 0); resp.StatusCode != http.StatusOK {
		t.Fatalf("내 HEAD %d", resp.StatusCode)
	}
	e.cite(t, "it", sha)
	resp, got := e.req(t, http.MethodGet, "/att/"+sha, e.tokB, nil, 0)
	if resp.StatusCode != http.StatusOK || got != string(body) {
		t.Fatalf("GET %d (%d 바이트)", resp.StatusCode, len(got))
	}
	for k, v := range AttachmentHeaders(sha, "image/png") {
		if resp.Header.Get(k) != v {
			t.Errorf("머리 %s = %q, want %q", k, resp.Header.Get(k), v)
		}
	}
	// 범위 · 조건부: 권한을 지난 뒤에만 206 · 304.
	resp, got = e.req(t, http.MethodGet, "/att/"+sha, e.tokB, nil, 0, "Range", "bytes=0-9")
	if resp.StatusCode != http.StatusPartialContent || got != string(body[:10]) {
		t.Fatalf("범위 %d %q", resp.StatusCode, got)
	}
	resp, _ = e.req(t, http.MethodGet, "/att/"+sha, e.tokB, nil, 0, "If-None-Match", `"sha256-`+sha+`"`)
	if resp.StatusCode != http.StatusNotModified {
		t.Fatalf("조건부 %d", resp.StatusCode)
	}
	// 화면 쿠키도 받는다(/att/ 는 화면 경로다).
	cookie := e.webSession(e.accA)
	r, _ := http.NewRequest(http.MethodGet, e.ts.URL+"/att/"+sha, nil)
	cookie(r)
	if resp, err := e.ts.Client().Do(r); err != nil || resp.StatusCode != http.StatusOK {
		t.Fatalf("쿠키 GET %v %v", resp, err)
	}
}

func TestAttachmentHeadersPerType(t *testing.T) {
	sha := strings.Repeat("ab", 32)
	for _, c := range []struct {
		mime, ct, disp string
	}{
		{"image/png", "image/png", "inline"},
		{"video/quicktime", "video/quicktime", "inline"},
		{"text/plain; charset=utf-8", "text/plain; charset=utf-8", `attachment; filename="att-abababababab.txt"`},
		{"text/plain; charset=utf-16le", "text/plain; charset=utf-16le", `attachment; filename="att-abababababab.txt"`},
		{"application/pdf", "application/octet-stream", `attachment; filename="att-abababababab.pdf"`},
		{"text/html; charset=utf-8", "application/octet-stream", `attachment; filename="att-abababababab"`},
		{"image/svg+xml", "application/octet-stream", `attachment; filename="att-abababababab"`},
	} {
		h := AttachmentHeaders(sha, c.mime)
		if h["Content-Type"] != c.ct || h["Content-Disposition"] != c.disp || h["X-Content-Type-Options"] != "nosniff" ||
			h["Content-Security-Policy"] != "default-src 'none'; sandbox" || h["Cache-Control"] != "private, no-cache" ||
			h["Cross-Origin-Resource-Policy"] != "same-origin" || h["Referrer-Policy"] != "no-referrer" {
			t.Errorf("%s: %v", c.mime, h)
		}
	}
}

func TestGetAttGate(t *testing.T) {
	e := newAttEnv(t, blob.DefaultLimits)
	e.seedProject(t)
	body := []byte("plain text attachment\n")
	sha := hexSHA(body)
	if resp, out := e.put(t, e.tokA, body); resp.StatusCode != http.StatusCreated {
		t.Fatalf("PUT %d %s", resp.StatusCode, out)
	}
	// 참조 없음: 올린 사람에게도 404.
	if resp, _ := e.req(t, http.MethodGet, "/att/"+sha, e.tokA, nil, 0); resp.StatusCode != http.StatusNotFound {
		t.Fatalf("참조 없는 GET %d", resp.StatusCode)
	}
	e.cite(t, "it", sha)
	resp, _ := e.req(t, http.MethodGet, "/att/"+sha, e.tokA, nil, 0)
	if resp.StatusCode != http.StatusOK || resp.Header.Get("Content-Type") != "text/plain; charset=utf-8" ||
		!strings.HasPrefix(resp.Header.Get("Content-Disposition"), "attachment;") {
		t.Fatalf("글 GET %d %v", resp.StatusCode, resp.Header)
	}
	other, err := auth.NewToken(auth.DeviceToken)
	if err != nil {
		t.Fatal(err)
	}
	for name, tok := range map[string]string{"무로그인": "", "다른 서버의 토큰": other} {
		resp, _ := e.req(t, http.MethodGet, "/att/"+sha, tok, nil, 0)
		if resp.StatusCode != http.StatusUnauthorized || resp.Header.Get(HeaderAttachments) != "1" {
			t.Errorf("%s GET %d (능력 머리 %q)", name, resp.StatusCode, resp.Header.Get(HeaderAttachments))
		}
	}
	// 끈 계정: 권한이 ETag 보다 먼저다 - 조건부 요청도 304 가 아니라 401.
	e.rawExec("UPDATE account SET disabled_at = '2026-01-01T00:00:00.000000Z' WHERE id = 'b'")
	if resp, _ := e.req(t, http.MethodGet, "/att/"+sha, e.tokB, nil, 0, "If-None-Match", `"sha256-`+sha+`"`); resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("끈 계정의 조건부 GET %d", resp.StatusCode)
	}
	e.rawExec("UPDATE machine SET revoked_at = '2026-01-01T00:00:00.000000Z' WHERE id = 'm-a'")
	if resp, _ := e.req(t, http.MethodGet, "/att/"+sha, e.tokA, nil, 0, "Range", "bytes=0-3"); resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("철회된 기기의 범위 GET %d", resp.StatusCode)
	}
	if resp, _ := e.req(t, http.MethodGet, "/att/NOTASHA", e.tokB, nil, 0); resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("끈 계정의 엉뚱한 sha %d (게이트가 먼저)", resp.StatusCode)
	}
}

func TestHeadOnlyForUploaderOrViewer(t *testing.T) {
	e := newAttEnv(t, blob.DefaultLimits)
	e.seedProject(t)
	body := pngBody(3000, 9)
	sha := hexSHA(body)
	if resp, _ := e.put(t, e.tokA, body); resp.StatusCode != http.StatusCreated {
		t.Fatal(resp.StatusCode)
	}
	head := func(tok, sha string) int {
		resp, _ := e.req(t, http.MethodHead, "/api/v1/attachments/"+sha, tok, nil, 0)
		return resp.StatusCode
	}
	if head(e.tokB, sha) != http.StatusNotFound || head(e.tokB, hexSHA([]byte("없음"))) != http.StatusNotFound {
		t.Fatal("남의 sha · 없는 sha 의 HEAD 가 404 로 같지 않다")
	}
	if head(e.tokA, sha) != http.StatusOK {
		t.Fatal("올린 사람의 HEAD 가 200 이 아니다")
	}
	if head(sharedToken, sha) != http.StatusForbidden {
		t.Fatal("공용 토큰의 HEAD 가 403 이 아니다")
	}
	e.cite(t, "it", sha)
	if head(e.tokB, sha) != http.StatusOK {
		t.Fatal("보이는 참조가 생긴 뒤 남의 HEAD 가 200 이 아니다")
	}
}

// 남이 올린 참조 없는 sha 를 인용한 쓰기(REST)는 본문은 서고 참조 0, 결과 머리가 그 sha 를 unavailable 로 알리며, GET 은 404 다.
func TestCitingOthersUnreferencedSHA(t *testing.T) {
	e := newAttEnv(t, blob.DefaultLimits)
	sess := e.openSessionWith("cc-a", map[string]any{"machine_id": "m-a"}, bearer(e.tokA))
	body := pngBody(2000, 4)
	sha := hexSHA(body)
	if resp, _ := e.put(t, e.tokB, body); resp.StatusCode != http.StatusCreated {
		t.Fatal(resp.StatusCode)
	}
	w := e.write(http.MethodPost, "/api/v1/items", map[string]any{"project": testProject, "session_id": sess, "id": "steal",
		"title": "t", "body": "그림: att:sha256:" + sha + " 남의 것.png"}, bearer(e.tokA))
	if w.Code != http.StatusCreated && w.Code != http.StatusOK {
		t.Fatalf("카드 쓰기 %d %s", w.Code, w.Body.String())
	}
	if got := w.Header().Get(HeaderAttachmentRefs); got != "added=0; refused=1; first="+sha+":unavailable" {
		t.Fatalf("결과 머리 %q", got)
	}
	if n := e.rawCount("attachment_ref"); n != 0 {
		t.Fatalf("참조 %d 행", n)
	}
	if resp, _ := e.req(t, http.MethodGet, "/att/"+sha, e.tokA, nil, 0); resp.StatusCode != http.StatusNotFound {
		t.Fatalf("인용한 쪽의 GET %d", resp.StatusCode)
	}
	// 내 것을 인용하면 1, 복구 길은 같은 결과를 다시 낸다(행은 안 는다).
	mine := pngBody(2000, 5)
	if resp, _ := e.put(t, e.tokA, mine); resp.StatusCode != http.StatusCreated {
		t.Fatal(resp.StatusCode)
	}
	w = e.write(http.MethodPost, "/api/v1/items", map[string]any{"project": testProject, "session_id": sess, "id": "mine",
		"title": "t", "body": "그림: att:sha256:" + hexSHA(mine)}, bearer(e.tokA))
	if got := w.Header().Get(HeaderAttachmentRefs); got != "added=1" {
		t.Fatalf("내 것 결과 머리 %q (%d)", got, w.Code)
	}
	w = e.write(http.MethodPost, "/api/v1/attachments/refs", map[string]any{"project": testProject, "item_id": "steal"}, bearer(e.tokA))
	if w.Code != http.StatusOK || w.Body.String() != `{"added":0,"refused":[{"sha256":"`+sha+`","code":"unavailable"}]}` ||
		w.Header().Get(HeaderAttachments) != "1" {
		t.Fatalf("인용한 쪽의 다시 채우기 %d %q", w.Code, w.Body.String())
	}
	// 그 바이트를 올린 사람이 다시 채우면 참조가 선다(올린 사람이 붙이는 길) - 그 뒤로는 카드를 볼 수 있는 누구나 연다.
	w = e.write(http.MethodPost, "/api/v1/attachments/refs", map[string]any{"project": testProject, "item_id": "steal"}, bearer(e.tokB))
	if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), `"added":1`) {
		t.Fatalf("올린 사람의 다시 채우기 %d %s", w.Code, w.Body.String())
	}
	if resp, _ := e.req(t, http.MethodGet, "/att/"+sha, e.tokA, nil, 0); resp.StatusCode != http.StatusOK {
		t.Fatalf("참조가 선 뒤 GET %d", resp.StatusCode)
	}
	// att: 줄 없는 쓰기에는 머리가 없다.
	w = e.write(http.MethodPost, "/api/v1/items", map[string]any{"project": testProject, "session_id": sess, "id": "plain",
		"title": "t", "body": "그냥"}, bearer(e.tokA))
	if _, ok := w.Header()[HeaderAttachmentRefs]; ok {
		t.Fatal("att: 줄 없는 쓰기에 결과 머리가 실렸다")
	}
}

func TestUploadHashMismatch(t *testing.T) {
	e := newAttEnv(t, blob.DefaultLimits)
	body := pngBody(4000, 1)
	other := pngBody(4000, 2)
	resp, out := e.req(t, http.MethodPut, "/api/v1/attachments/"+hexSHA(body), e.tokA, bytes.NewReader(other), int64(len(other)))
	if resp.StatusCode != http.StatusBadRequest || !strings.Contains(out, service.CodeHashMismatch) {
		t.Fatalf("해시 어긋남 %d %s", resp.StatusCode, out)
	}
	if e.files(t, "sha256") != 0 || e.files(t, "tmp") != 0 {
		t.Fatalf("어긋난 본문이 자리에 남았다(sha256 %d · tmp %d)", e.files(t, "sha256"), e.files(t, "tmp"))
	}
	for name, c := range map[string]struct {
		path string
		code string
		want int
	}{
		"꼴 아닌 sha": {"/api/v1/attachments/ABC", service.CodeBadSHA, http.StatusBadRequest},
		"대문자 sha":  {"/api/v1/attachments/" + strings.ToUpper(hexSHA(body)), service.CodeBadSHA, http.StatusBadRequest},
	} {
		resp, out := e.req(t, http.MethodPut, c.path, e.tokA, bytes.NewReader(body), int64(len(body)))
		if resp.StatusCode != c.want || !strings.Contains(out, c.code) {
			t.Errorf("%s %d %s", name, resp.StatusCode, out)
		}
	}
}

// countingReader 는 읽힌 바이트를 센다.
type countingReader struct {
	r io.Reader
	n atomic.Int64
}

func (c *countingReader) Read(p []byte) (int, error) {
	n, err := c.r.Read(p)
	c.n.Add(int64(n))
	return n, err
}

// 같은 주체의 둘째 올리기는 본문을 0 바이트 보낸다: 서버가 본문을 안 읽고 200 을 내면 Expect: 100-continue 클라이언트는 본문을 안 보낸다.
func TestSecondUploadSendsNoBody(t *testing.T) {
	e := newAttEnv(t, blob.DefaultLimits)
	body := pngBody(300000, 6)
	if resp, _ := e.put(t, e.tokA, body); resp.StatusCode != http.StatusCreated {
		t.Fatal(resp.StatusCode)
	}
	tr := &http.Transport{ExpectContinueTimeout: 10 * time.Second}
	defer tr.CloseIdleConnections()
	cr := &countingReader{r: bytes.NewReader(body)}
	r, _ := http.NewRequest(http.MethodPut, e.ts.URL+"/api/v1/attachments/"+hexSHA(body), cr)
	r.ContentLength = int64(len(body))
	r.Header.Set("Authorization", "Bearer "+e.tokA)
	r.Header.Set("Expect", "100-continue")
	resp, err := (&http.Client{Transport: tr}).Do(r)
	if err != nil {
		t.Fatal(err)
	}
	out, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK || cr.n.Load() != 0 {
		t.Fatalf("둘째 올리기 %d %s (보낸 본문 %d 바이트)", resp.StatusCode, out, cr.n.Load())
	}
	// 다른 주체는 본문을 다 보낸다(201) - 남이 올렸는지가 안 드러난다.
	cr = &countingReader{r: bytes.NewReader(body)}
	r, _ = http.NewRequest(http.MethodPut, e.ts.URL+"/api/v1/attachments/"+hexSHA(body), cr)
	r.ContentLength = int64(len(body))
	r.Header.Set("Authorization", "Bearer "+e.tokB)
	r.Header.Set("Expect", "100-continue")
	resp, err = (&http.Client{Transport: tr}).Do(r)
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusCreated || cr.n.Load() != int64(len(body)) {
		t.Fatalf("남의 올리기 %d (보낸 %d)", resp.StatusCode, cr.n.Load())
	}
}

func TestQuota507(t *testing.T) {
	e := newAttEnv(t, blob.Limits{Image: blob.MiB, Video: blob.MiB, File: blob.MiB, Total: blob.MiB})
	if resp, _ := e.put(t, e.tokA, pngBody(700000, 1)); resp.StatusCode != http.StatusCreated {
		t.Fatal(resp.StatusCode)
	}
	resp, out := e.put(t, e.tokB, pngBody(700000, 2))
	if resp.StatusCode != http.StatusInsufficientStorage || !strings.Contains(out, service.CodeQuota) {
		t.Fatalf("용량 %d %s", resp.StatusCode, out)
	}
	// 종류 상한 · 길이 없음 · 빈 본문.
	resp, out = e.put(t, e.tokA, pngBody(int(blob.MiB)+1, 3))
	if resp.StatusCode != http.StatusRequestEntityTooLarge || !strings.Contains(out, service.CodeTooLarge) {
		t.Fatalf("상한 %d %s", resp.StatusCode, out)
	}
	resp, out = e.req(t, http.MethodPut, "/api/v1/attachments/"+hexSHA(nil), e.tokA, bytes.NewReader(nil), 0)
	if resp.StatusCode != http.StatusBadRequest || !strings.Contains(out, service.CodeEmpty) {
		t.Fatalf("빈 본문 %d %s", resp.StatusCode, out)
	}
	if e.files(t, "tmp") != 0 {
		t.Fatal("거절 뒤 tmp 가 남았다")
	}
}

// 판단 · 카드 쓰기의 1 MiB 본문 상한은 그대로다 - 스트리밍 면제는 PUT /api/v1/attachments/<한 마디> 하나다.
func TestNonUploadBodiesKeepTheCap(t *testing.T) {
	e := newAttEnv(t, blob.DefaultLimits)
	sess := e.openSessionWith("cc-a", map[string]any{"machine_id": "m-a"}, bearer(e.tokA))
	pad := strings.Repeat("x", int(e.srv.opt.MaxBodyBytes)+1)
	body, err := jsonBytes(map[string]any{"project": testProject, "session_id": sess, "kind": "decision", "title": "t", "body": ""})
	if err != nil {
		t.Fatal(err)
	}
	// 정확히 MaxBodyBytes + 1 바이트인 JSON 본문.
	raw := strings.Replace(string(body), `"body":""`, `"body":"`+pad[:int(e.srv.opt.MaxBodyBytes)+1-len(body)]+`"`, 1)
	if int64(len(raw)) != e.srv.opt.MaxBodyBytes+1 {
		t.Fatalf("본문 %d 바이트(want %d)", len(raw), e.srv.opt.MaxBodyBytes+1)
	}
	resp, out := e.req(t, http.MethodPost, "/api/v1/judgments", e.tokA, strings.NewReader(raw), int64(len(raw)),
		"Idempotency-Key", "k-big", "Content-Type", "application/json")
	if resp.StatusCode != http.StatusRequestEntityTooLarge {
		t.Fatalf("1 MiB + 1 판단 %d %s", resp.StatusCode, out)
	}
	// 올리기 처리기에 안 닿는 경로(깊은 마디 · 꼬리 /)는 유효 멱등 키를 달아도 정확히 413 이다 - 404 · 405 로 지나가지 않는다. mux 가 올리기
	// 라우트로 고르는 비정규 철자(빈 마디 · 이스케이프)는 본문 전 400 이다(TestOwnBodyNonCanonicalSpellingsAreRefusedBeforeTheBody).
	sha64 := strings.Repeat("a", 64)
	for _, p := range []string{"/api/v1/attachments/" + sha64 + "/x", "/api/v1/attachments/refs/", "/api/v1/attachments/" + sha64 + "/"} {
		resp, out := e.req(t, http.MethodPut, p, e.tokA, strings.NewReader(pad), int64(len(pad)), "Idempotency-Key", "k-"+p)
		if resp.StatusCode != http.StatusRequestEntityTooLarge || !strings.Contains(out, "body_too_large") {
			t.Errorf("%s: 상한 넘는 본문 = %d %s (want 413 body_too_large)", p, resp.StatusCode, out)
		}
	}
	for _, c := range []struct {
		method, path string
		want         bool
	}{
		{http.MethodPut, "/api/v1/attachments/" + strings.Repeat("a", 64), true},
		{http.MethodPut, "/api/v1/attachments/x", true},
		{http.MethodPost, "/api/v1/attachments/" + strings.Repeat("a", 64), false},
		{http.MethodPut, "/api/v1/attachments/", false},
		{http.MethodPut, "/api/v1/attachments/a/b", false},
		{http.MethodPut, "/api/v1/attachments/" + strings.Repeat("a", 64) + "/", false},
		{http.MethodPut, "/api/v1/attachments//" + strings.Repeat("a", 64), false},
		{http.MethodPut, "//api/v1/attachments/" + strings.Repeat("a", 64), false},
		{http.MethodPut, "/api/v1/attachments/.", false},
		{http.MethodPut, "/api/v1/attachments/..", false},
		{http.MethodPut, "/api/v1/items/a", false},
		{http.MethodPut, "/api/v1/attachments%2Fa", false},
		// 관측 올리기는 정확히 한 경로 · 한 메서드다.
		{http.MethodPut, "/api/v1/observations", true},
		{http.MethodPost, "/api/v1/observations", false},
		{http.MethodPatch, "/api/v1/observations", false},
		{http.MethodPut, "/api/v1/observations/", false},
		{http.MethodPut, "/api/v1/observations/x", false},
		{http.MethodPut, "//api/v1/observations", false},
		{http.MethodPut, "/api/v1/%6Fbservations", false},
		{http.MethodPut, "/api/v1/observations%2F", false},
	} {
		if got := JudgeOwnBodyWrite(c.method, c.path); got != c.want {
			t.Errorf("JudgeOwnBodyWrite(%s %s) = %v", c.method, c.path, got)
		}
	}
}

// 능력 머리는 첨부 경로 묶음의 처리기 앞 응답(게이트 401 · 한도 429)에도 실린다 - 클라이언트는 이 머리 없는 404 만 옛 서버로 읽는다.
func TestCapabilityHeaderOnEveryAttachmentResponse(t *testing.T) {
	e := newEnv(t, func(o *Options) { o.Token = sharedToken; o.RatePerMinute = 1; o.Burst = 1 })
	ts := httptest.NewServer(e.h)
	defer ts.Close()
	get := func(path string) *http.Response {
		resp, err := ts.Client().Head(ts.URL + path)
		if err != nil {
			t.Fatal(err)
		}
		_ = resp.Body.Close()
		return resp
	}
	first := get("/api/v1/attachments/" + strings.Repeat("a", 64))
	second := get("/att/" + strings.Repeat("a", 64))
	if first.StatusCode != http.StatusUnauthorized || second.StatusCode != http.StatusTooManyRequests {
		t.Fatalf("전제: %d · %d", first.StatusCode, second.StatusCode)
	}
	for _, r := range []*http.Response{first, second} {
		if r.Header.Get(HeaderAttachments) != "1" {
			t.Errorf("%d 응답에 능력 머리가 없다", r.StatusCode)
		}
	}
	if !AttachmentSurface("/api/v1/attachments") || AttachmentSurface("/api/v1/items") || AttachmentSurface("/attic") {
		t.Fatal("첨부 경로 묶음 판정이 어긋났다")
	}
}

// 올리는 중 연결이 끊기면 tmp 도 예약도 안 남는다 - 용량을 꽉 채운 다음 올리기가 507 이 아니다.
func TestDroppedUploadLeavesNothing(t *testing.T) {
	size := int64(blob.MiB)
	e := newAttEnv(t, blob.Limits{Image: size, Video: size, File: size, Total: size})
	body := pngBody(int(size), 7)
	conn, err := net.Dial("tcp", e.ts.Listener.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	fmt.Fprintf(conn, "PUT /api/v1/attachments/%s HTTP/1.1\r\nHost: x\r\nAuthorization: Bearer %s\r\nContent-Length: %d\r\n\r\n", hexSHA(body), e.tokA, size)
	if _, err := conn.Write(body[:100000]); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "tmp 가 생긴다", 10*time.Second, func() bool { return e.files(t, "tmp") == 1 })
	_ = conn.Close()
	waitFor(t, "끊긴 올리기의 tmp 가 지워진다", 10*time.Second, func() bool { return e.files(t, "tmp") == 0 })
	waitFor(t, "끊긴 올리기의 예약이 풀려 꽉 찬 올리기가 선다", 10*time.Second, func() bool {
		resp, _ := e.put(t, e.tokA, body)
		return resp.StatusCode == http.StatusCreated
	})
}

// 멈춘 송신(무진척 기한)과 느린 송신(전체 기한)은 서버가 끊는다 - 끊긴 올리기는 tmp 를 지우고 예약 · 자리를 놓아, 같은 sha 를 곧바로
// 다시 올릴 수 있다. 기한이 안 걸리면 멈춘 클라이언트 하나가 자리와 예약을 영영 쥔다.
func TestStalledAndSlowUploadsAreCut(t *testing.T) {
	for _, c := range []struct {
		name        string
		idle, total time.Duration
		trickle     bool
	}{
		{"멈춘 송신", 300 * time.Millisecond, time.Minute, false},
		{"느린 송신", 5 * time.Second, 700 * time.Millisecond, true},
	} {
		t.Run(c.name, func(t *testing.T) {
			oldIdle, oldTotal := uploadIdle, uploadTotal
			uploadIdle, uploadTotal = c.idle, c.total
			t.Cleanup(func() { uploadIdle, uploadTotal = oldIdle, oldTotal })
			size := int64(blob.MiB)
			e := newAttEnv(t, blob.Limits{Image: size, Video: size, File: size, Total: size})
			body := pngBody(int(size), 6)
			conn, err := net.Dial("tcp", e.ts.Listener.Addr().String())
			if err != nil {
				t.Fatal(err)
			}
			defer conn.Close()
			fmt.Fprintf(conn, "PUT /api/v1/attachments/%s HTTP/1.1\r\nHost: x\r\nAuthorization: Bearer %s\r\nContent-Length: %d\r\n\r\n", hexSHA(body), e.tokA, size)
			if _, err := conn.Write(body[:100000]); err != nil {
				t.Fatal(err)
			}
			waitFor(t, "tmp 가 생긴다", 10*time.Second, func() bool { return e.files(t, "tmp") == 1 })
			if c.trickle {
				stop := make(chan struct{})
				defer close(stop)
				go func() {
					for i := 100000; i < len(body); i += 100 {
						select {
						case <-stop:
							return
						case <-time.After(100 * time.Millisecond):
						}
						if _, err := conn.Write(body[i : i+100]); err != nil {
							return
						}
					}
				}()
			}
			waitFor(t, "기한이 올리기를 끊어 tmp 가 지워진다", 10*time.Second, func() bool { return e.files(t, "tmp") == 0 })
			if n := e.files(t, "sha256"); n != 0 {
				t.Fatalf("끊긴 올리기가 제자리에 %d 개를 남겼다", n)
			}
			// 짧은 기한 그대로 다시 올린다(1 MiB 는 기한 안에 끝난다) - 기한 값은 서버가 끝난 뒤(Cleanup)에만 되돌린다.
			if resp, out := e.put(t, e.tokA, body); resp.StatusCode != http.StatusCreated {
				t.Fatalf("끊긴 뒤 같은 sha 다시 올리기 %d %s - 예약 · 자리가 안 풀렸다", resp.StatusCode, out)
			}
		})
	}
}

// 멈춘 송신은 끊긴 뒤 답(408 attachment_timeout, 연결 닫음)을 받는다 - 남은 본문이 작으면 서버가 응답 머리 앞에서 그것을 버리려 읽는데,
// 본문 읽기 기한을 풀어 두면 그 읽기가 멈춘 송신을 영영 기다려 답도 연결도 안 끝난다.
func TestStalledUploadIsAnswered(t *testing.T) {
	oldIdle := uploadIdle
	uploadIdle = 300 * time.Millisecond
	t.Cleanup(func() { uploadIdle = oldIdle })
	e := newAttEnv(t, blob.DefaultLimits)
	body := pngBody(1000, 7)
	conn, err := net.Dial("tcp", e.ts.Listener.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	fmt.Fprintf(conn, "PUT /api/v1/attachments/%s HTTP/1.1\r\nHost: x\r\nAuthorization: Bearer %s\r\nContent-Length: %d\r\n\r\n", hexSHA(body), e.tokA, len(body))
	if _, err := conn.Write(body[:600]); err != nil {
		t.Fatal(err)
	}
	_ = conn.SetReadDeadline(time.Now().Add(5 * time.Second))
	resp, err := http.ReadResponse(bufio.NewReader(conn), nil)
	if err != nil {
		t.Fatalf("멈춘 송신이 답을 못 받았다(서버가 남은 본문을 기한 없이 기다린다): %v", err)
	}
	out, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != http.StatusRequestTimeout || !strings.Contains(string(out), service.CodeTimeout) || !resp.Close {
		t.Fatalf("멈춘 송신 %d close=%v %s", resp.StatusCode, resp.Close, out)
	}
}

// 드레인 통지는 도는 올리기를 곧바로 끊고 503 attachment_draining 을 낸다(바이트 0).
func TestDrainCutsUploads(t *testing.T) {
	e := newAttEnv(t, blob.DefaultLimits)
	body := pngBody(int(blob.MiB), 8)
	conn, err := net.Dial("tcp", e.ts.Listener.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	fmt.Fprintf(conn, "PUT /api/v1/attachments/%s HTTP/1.1\r\nHost: x\r\nAuthorization: Bearer %s\r\nContent-Length: %d\r\n\r\n", hexSHA(body), e.tokA, len(body))
	if _, err := conn.Write(body[:100000]); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "tmp 가 생긴다", 10*time.Second, func() bool { return e.files(t, "tmp") == 1 })
	e.srv.Drain()
	_ = conn.SetReadDeadline(time.Now().Add(10 * time.Second))
	resp, err := http.ReadResponse(bufio.NewReader(conn), nil)
	if err != nil {
		t.Fatal(err)
	}
	out, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != http.StatusServiceUnavailable || !strings.Contains(string(out), service.CodeDraining) || resp.Header.Get("Retry-After") == "" {
		t.Fatalf("드레인 %d %s", resp.StatusCode, out)
	}
	waitFor(t, "드레인한 올리기가 자리에서 빠진다", 10*time.Second, func() bool { return e.files(t, "tmp") == 0 && e.files(t, "sha256") == 0 })
}

// 200 MiB 올리기 동안 프로세스 힙 증가가 64 MB 를 안 넘는다 - 본문은 256 KiB 버퍼 하나로 흐르고 어디에도 모이지 않는다(멱등 미들웨어의
// 본문 읽기를 건너뛴다). 클라이언트도 같은 프로세스라 그 몫까지 센다(보수적이다).
func TestUploadStreamsWithoutBuffering(t *testing.T) {
	if testing.Short() {
		t.Skip("200 MiB")
	}
	size := 200 * blob.MiB
	e := newAttEnv(t, blob.DefaultLimits)
	src := func() io.Reader {
		return io.MultiReader(bytes.NewReader(mp4Head()), io.LimitReader(zeroReader{}, size-int64(len(mp4Head()))))
	}
	h := sha256.New()
	if _, err := io.Copy(h, src()); err != nil {
		t.Fatal(err)
	}
	sha := hex.EncodeToString(h.Sum(nil))
	sample := []rtmetrics.Sample{{Name: "/memory/classes/heap/objects:bytes"}}
	heap := func() uint64 { rtmetrics.Read(sample); return sample[0].Value.Uint64() }
	runtime.GC()
	base := heap()
	var peak atomic.Uint64
	stop := make(chan struct{})
	done := make(chan struct{})
	go func() {
		defer close(done)
		tk := time.NewTicker(2 * time.Millisecond)
		defer tk.Stop()
		for {
			if v := heap(); v > peak.Load() {
				peak.Store(v)
			}
			select {
			case <-stop:
				return
			case <-tk.C:
			}
		}
	}()
	resp, out := e.req(t, http.MethodPut, "/api/v1/attachments/"+sha, e.tokA, src(), size)
	close(stop)
	<-done
	if resp.StatusCode != http.StatusCreated || !strings.Contains(out, `"class":"video"`) {
		t.Fatalf("200 MiB 올리기 %d %s", resp.StatusCode, out)
	}
	grow := int64(peak.Load()) - int64(base)
	t.Logf("힙 기준 %d MiB · 최고 %d MiB · 증가 %d MiB", base>>20, peak.Load()>>20, grow>>20)
	if grow > 64<<20 {
		t.Fatalf("200 MiB 올리기 동안 힙이 %d MiB 늘었다(상한 64 MB)", grow>>20)
	}
}

// 결과 머리는 거절 수와 무관하게 유계다(개수 + 앞 표본) - 커진 머리를 앞단 프록시가 거절하면 이미 커밋된 쓰기가 실패로 보인다. 전체 목록은
// 복구 길의 JSON 이 낸다.
func TestAttachmentRefsHeaderIsBounded(t *testing.T) {
	e := newAttEnv(t, blob.DefaultLimits)
	sess := e.openSessionWith("cc-a", map[string]any{"machine_id": "m-a"}, bearer(e.tokA))
	var lines []string
	for i := 0; i < 70; i++ {
		lines = append(lines, fmt.Sprintf("그림: att:sha256:%064x 없는 것.png", 0xbeef00+i))
	}
	w := e.write(http.MethodPost, "/api/v1/items", map[string]any{"project": testProject, "session_id": sess, "id": "many",
		"title": "t", "body": strings.Join(lines, "\n")}, bearer(e.tokA))
	if w.Code != http.StatusCreated && w.Code != http.StatusOK {
		t.Fatalf("카드 쓰기 %d %s", w.Code, w.Body.String())
	}
	got := w.Header().Get(HeaderAttachmentRefs)
	if !strings.HasPrefix(got, "added=0; refused=70; first=") || strings.Count(got, ":") != AttachmentRefsHeaderSample || len(got) > 512 {
		t.Fatalf("결과 머리(%d 바이트) %q", len(got), got)
	}
	w = e.write(http.MethodPost, "/api/v1/attachments/refs", map[string]any{"project": testProject, "item_id": "many"}, bearer(e.tokA))
	var res struct {
		Refused []map[string]string `json:"refused"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &res); err != nil || w.Code != http.StatusOK || len(res.Refused) != 70 {
		t.Fatalf("복구 길의 거절 목록 %d 개 %d %v", len(res.Refused), w.Code, err)
	}
	many := make([]store.AttachmentRefusal, 5000)
	for i := range many {
		many[i] = store.AttachmentRefusal{SHA: strings.Repeat("f", 64), Code: store.RefOverLimit}
	}
	if v := AttachmentRefsHeader(true, 3, many); len(v) > 512 || !strings.Contains(v, "refused=5000") {
		t.Fatalf("5000 거절의 머리 %d 바이트", len(v))
	}
}

// 앞 512 바이트(종류 재기)를 처리기가 먼저 읽은 뒤 본문에 다시 잇는다 - 경계 둘레(511 · 512 · 513 바이트)의 올리기가 HTTP 로 올라가 GET 으로
// 바이트 그대로 돌아온다(앞 바이트가 빠지거나 두 번 들어가면 크기 · 해시가 어긋난다).
func TestUploadAroundSniffBoundaryRoundTrips(t *testing.T) {
	e := newAttEnv(t, blob.DefaultLimits)
	e.seedProject(t)
	for _, n := range []int{blob.SniffLen - 1, blob.SniffLen, blob.SniffLen + 1, blob.HeadScanLen - 1, blob.HeadScanLen, blob.HeadScanLen + 1} {
		body := pngBody(n, byte(n))
		sha := hexSHA(body)
		if resp, out := e.put(t, e.tokA, body); resp.StatusCode != http.StatusCreated {
			t.Fatalf("%d 바이트 올리기 %d %s", n, resp.StatusCode, out)
		}
		e.cite(t, fmt.Sprintf("edge-%d", n), sha)
		resp, got := e.req(t, http.MethodGet, "/att/"+sha, e.tokA, nil, 0)
		if resp.StatusCode != http.StatusOK || got != string(body) {
			t.Fatalf("%d 바이트 GET %d (%d 바이트 · 같음 %v)", n, resp.StatusCode, len(got), got == string(body))
		}
	}
}

// TestUploadSecretHeadRefusedOnTheWire 는 옛 클라이언트가 이름을 바꾼 키 파일을 올린 경우를 실제 연결로 잰다: 422 와 코드 머리
// attachment_secret_content(기기는 코드 허용 목록으로만 문구를 짓는다), 능력 머리, 머리 뒤 본문이 남아 있어도 답이 오고(연결 닫음), 자리에
// 아무것도 안 남는다. 본문 머리 안에 박은 고유 글자는 답의 본문 · 머리 어디에도 안 실린다(내용을 되돌려 보내지 않는다).
func TestUploadSecretHeadRefusedOnTheWire(t *testing.T) {
	e := newAttEnv(t, blob.DefaultLimits)
	const canary = "fdcanary7f3e91c2b8d4"
	body := bytes.Repeat([]byte("a"), 1<<20)
	copy(body, "-----BEGIN OPENSSH PRIVATE KEY-----\n"+canary+"\n")
	resp, out := e.put(t, e.tokA, body)
	if resp.StatusCode != http.StatusUnprocessableEntity || resp.Header.Get(HeaderAttachmentError) != service.CodeSecretContent ||
		resp.Header.Get(HeaderAttachments) != "1" || !strings.Contains(out, service.CodeSecretContent) || !resp.Close {
		t.Fatalf("비밀 꼴 머리 %d %q close=%v %s", resp.StatusCode, resp.Header.Get(HeaderAttachmentError), resp.Close, out)
	}
	if strings.Contains(out, canary) || strings.Contains(fmt.Sprint(resp.Header), canary) {
		t.Fatalf("답이 본문 내용을 되돌려 보냈다: %v %s", resp.Header, out)
	}
	if e.files(t, "sha256") != 0 || e.files(t, "tmp") != 0 {
		t.Fatalf("거절한 본문이 자리에 남았다(sha256 %d · tmp %d)", e.files(t, "sha256"), e.files(t, "tmp"))
	}
}

// TestUnreadBodyRejectionAnswersStalledSender 는 본문을 끝까지 안 읽고 거절하는 갈래(머리 판정 422 · 본문 전 판정 400 · 415)가 송신이 멈춘
// 연결에도 곧바로 답하고 연결을 닫는지 잰다. 남은 본문이 256 KiB 아래면 HTTP/1.1 서버가 응답 머리 앞에서 그것을 버리려 읽는데, 읽기 기한을
// 지금으로 두지 않으면 답이 무진척 기한만큼(본문 전 거절이면 끝없이) 늦는다.
func TestUnreadBodyRejectionAnswersStalledSender(t *testing.T) {
	e := newAttEnv(t, blob.DefaultLimits)
	secret := bytes.Repeat([]byte("a"), 100000)
	copy(secret, "-----BEGIN OPENSSH PRIVATE KEY-----\n")
	for _, c := range []struct {
		name   string
		path   string
		extra  string
		sent   []byte
		size   int
		status int
		code   string
	}{
		{"머리 판정 422", "/api/v1/attachments/" + hexSHA(secret), "", secret[:2000], len(secret), http.StatusUnprocessableEntity, service.CodeSecretContent},
		{"본문 전 400", "/api/v1/attachments/ABC", "", nil, 1000, http.StatusBadRequest, service.CodeBadSHA},
		{"인코딩 415", "/api/v1/attachments/" + hexSHA(secret), "Content-Encoding: gzip\r\n", secret[:10], len(secret), http.StatusUnsupportedMediaType, service.CodeEncoding},
	} {
		t.Run(c.name, func(t *testing.T) {
			conn, err := net.Dial("tcp", e.ts.Listener.Addr().String())
			if err != nil {
				t.Fatal(err)
			}
			defer conn.Close()
			fmt.Fprintf(conn, "PUT %s HTTP/1.1\r\nHost: x\r\nAuthorization: Bearer %s\r\n%sContent-Length: %d\r\n\r\n", c.path, e.tokA, c.extra, c.size)
			if _, err := conn.Write(c.sent); err != nil {
				t.Fatal(err)
			}
			_ = conn.SetReadDeadline(time.Now().Add(5 * time.Second))
			resp, err := http.ReadResponse(bufio.NewReader(conn), nil)
			if err != nil {
				t.Fatalf("멈춘 송신이 거절 답을 못 받았다(서버가 남은 본문을 기다린다): %v", err)
			}
			out, _ := io.ReadAll(resp.Body)
			if resp.StatusCode != c.status || resp.Header.Get(HeaderAttachmentError) != c.code || !resp.Close {
				t.Fatalf("%d %q close=%v %s", resp.StatusCode, resp.Header.Get(HeaderAttachmentError), resp.Close, out)
			}
		})
	}
	if e.files(t, "sha256") != 0 || e.files(t, "tmp") != 0 {
		t.Fatalf("거절한 본문이 자리에 남았다(sha256 %d · tmp %d)", e.files(t, "sha256"), e.files(t, "tmp"))
	}
}

// identity Content-Encoding 은 원시 바이트 그대로라 받는다.
func TestIdentityEncodingUploads(t *testing.T) {
	e := newAttEnv(t, blob.DefaultLimits)
	body := pngBody(3000, 4)
	resp, out := e.req(t, http.MethodPut, "/api/v1/attachments/"+hexSHA(body), e.tokA, bytes.NewReader(body), int64(len(body)),
		"Content-Encoding", "identity")
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("identity 올리기 %d %s", resp.StatusCode, out)
	}
}

// 드레인 통지 뒤의 새 올리기는 본문 전에 503 attachment_draining 이다 - 이미 올린 바이트의 빠른 200 도 내지 않는다(볼륨 잠금을 곧 놓을
// 서버가 새 일을 받지 않는다).
func TestDrainRefusesNewUploads(t *testing.T) {
	e := newAttEnv(t, blob.DefaultLimits)
	body := pngBody(3000, 9)
	if resp, _ := e.put(t, e.tokA, body); resp.StatusCode != http.StatusCreated {
		t.Fatal(resp.StatusCode)
	}
	e.srv.Drain()
	resp, out := e.put(t, e.tokA, body)
	if resp.StatusCode != http.StatusServiceUnavailable || !strings.Contains(out, service.CodeDraining) {
		t.Fatalf("드레인 뒤 올리기 %d %s", resp.StatusCode, out)
	}
}

// 읽기 기한은 본문이 실제로 끝날 때(EOF)까지다: 선언한 바이트를 다 보냈지만 끝 표시(HTTP/2 END_STREAM)를 안 보내는 송신은 기한에서 끊긴다
// (408 attachment_timeout) - 선언한 크기에서 기한을 풀면 저장기의 넘침 재기 읽기가 자리를 영영 쥔다.
func TestUploadDeadlineHoldsUntilEndOfStream(t *testing.T) {
	oldIdle := uploadIdle
	uploadIdle = 300 * time.Millisecond
	t.Cleanup(func() { uploadIdle = oldIdle })
	e := newAttEnv(t, blob.DefaultLimits)
	ts := httptest.NewUnstartedServer(e.h)
	ts.EnableHTTP2 = true
	ts.StartTLS()
	t.Cleanup(ts.Close)
	body := pngBody(5000, 4)
	pr := &withheldEnd{b: body, block: make(chan struct{})} // 다 보내고 끝 표시는 안 보낸다
	t.Cleanup(func() { _ = pr.Close() })
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	r, _ := http.NewRequestWithContext(ctx, http.MethodPut, ts.URL+"/api/v1/attachments/"+hexSHA(body), pr)
	r.ContentLength = int64(len(body))
	r.Header.Set("Authorization", "Bearer "+e.tokA)
	resp, err := ts.Client().Do(r)
	if err != nil {
		t.Fatalf("끝 표시 없는 올리기가 기한에서 안 끊겼다: %v", err)
	}
	out, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if resp.ProtoMajor != 2 || resp.StatusCode != http.StatusRequestTimeout || !strings.Contains(string(out), service.CodeTimeout) {
		t.Fatalf("HTTP/%d %d %s", resp.ProtoMajor, resp.StatusCode, out)
	}
	waitFor(t, "끊긴 올리기가 자리에서 빠진다", 10*time.Second, func() bool { return e.files(t, "tmp") == 0 && e.files(t, "sha256") == 0 })
}

// withheldEnd 는 본문 바이트를 다 내준 뒤 끝(EOF)을 block 이 닫힐 때까지 미루는 송신이다. HTTP/2 전송은 선언 길이만큼 읽으면 마지막 조각을
// 보내기 전에 한 번 더 읽어 끝을 확인하는데, 그 읽기에 (0, nil) 을 한 번 주면 마지막 조각까지 보내고 END_STREAM 없이 다음 읽기에서 선다 -
// 서버는 선언한 바이트를 다 받고 끝 표시만 못 받는다(끝을 미루기만 하는 파이프는 마지막 조각까지 붙들어 이 갈래에 안 닿는다). Close 가 미룬
// 끝을 푼다 - 전송은 응답 본문을 닫을 때 요청 본문을 닫고 그 쓰기가 끝나기를 기다린다.
type withheldEnd struct {
	b      []byte
	paused bool
	block  chan struct{}
	once   sync.Once
}

func (w *withheldEnd) Close() error {
	w.once.Do(func() { close(w.block) })
	return nil
}

func (w *withheldEnd) Read(p []byte) (int, error) {
	if len(w.b) > 0 {
		n := copy(p, w.b)
		w.b = w.b[n:]
		return n, nil
	}
	if !w.paused {
		w.paused = true
		return 0, nil
	}
	<-w.block
	return 0, io.EOF
}

func mp4Head() []byte {
	b := []byte{0, 0, 0, 24, 'f', 't', 'y', 'p', 'm', 'p', '4', '2', 0, 0, 0, 0, 'i', 's', 'o', 'm', 'm', 'p', '4', '2'}
	return append(b, make([]byte, 40)...)
}

type zeroReader struct{}

func (zeroReader) Read(p []byte) (int, error) {
	clear(p)
	return len(p), nil
}

func jsonBytes(v any) ([]byte, error) { return json.Marshal(v) }

// TestAdminShowsAttachmentUsage 는 관리 화면 설정 표가 첨부 사용량(서로 다른 바이트의 합 - 전체 상한과 맞대는 값)을 보인다는 것이다:
// 올리기 전 0, 올린 뒤 그 크기다.
func TestAdminShowsAttachmentUsage(t *testing.T) {
	e := newAccountEnv(t)
	att := e.svc.OpenAttachments(context.Background(), t.TempDir(), blob.DefaultLimits)
	if !att.Health().OK {
		t.Fatalf("첨부를 못 열었다: %+v", att.Health())
	}
	t.Cleanup(att.Close)
	e.srv.opt.Attachments = att
	ts := httptest.NewServer(e.h)
	t.Cleanup(ts.Close)
	usage := func() string {
		t.Helper()
		for _, s := range view[screen.Admin](t, e.page(AdminPath, e.adminCookie)).Settings {
			if s.Name == "첨부 사용량" {
				return s.Value
			}
		}
		return "(줄이 없다)"
	}
	if got := usage(); got != "0 바이트" {
		t.Fatalf("올리기 전 사용량 %q - 0 바이트여야 한다", got)
	}
	ae := &attEnv{env: e.env, ts: ts, att: att, tokA: e.device("m-admin", e.admin.AccountID)}
	body := pngBody(70000, 9)
	if resp, out := ae.put(t, ae.tokA, body); resp.StatusCode != http.StatusCreated {
		t.Fatalf("PUT %d %s", resp.StatusCode, out)
	}
	if got := usage(); got != "70000 바이트" {
		t.Fatalf("올린 뒤 사용량 %q - 70000 바이트여야 한다", got)
	}
}

// TestAttachmentLimitsRouteAndErrorHeader 는 기기 쪽이 sha 없이 상한을 아는 길(GET /api/v1/attachments - 머리 · JSON 같은 값)과, 본문
// 없는 HEAD 의 거절에도 코드 머리(Fd-Attachment-Error)가 실리는지 잰다.
func TestAttachmentLimitsRouteAndErrorHeader(t *testing.T) {
	lim := blob.Limits{Image: 11, Video: 22, File: 33, Total: blob.GiB}
	e := newAttEnv(t, lim)
	resp, body := e.req(t, http.MethodGet, "/api/v1/attachments", e.tokA, nil, 0)
	if resp.StatusCode != http.StatusOK || resp.Header.Get(HeaderAttachments) != "1" {
		t.Fatalf("상한 조회 %d %s", resp.StatusCode, body)
	}
	got, ok := blob.ParseLimitsHeader(resp.Header.Get(blob.HeaderLimits))
	if !ok || got.Image != 11 || got.Video != 22 || got.File != 33 || !strings.Contains(body, `"video":22`) {
		t.Fatalf("상한 머리 %q 본문 %s", resp.Header.Get(blob.HeaderLimits), body)
	}
	resp, _ = e.req(t, http.MethodHead, "/api/v1/attachments/"+strings.Repeat("a", 64), sharedToken, nil, 0)
	if resp.StatusCode != http.StatusForbidden || resp.Header.Get(HeaderAttachmentError) != "attachment_account_only" {
		t.Fatalf("HEAD 거절의 코드 머리: %d %q", resp.StatusCode, resp.Header.Get(HeaderAttachmentError))
	}
}
