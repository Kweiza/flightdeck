package main

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/kweiza/flightdeck/internal/service"
	"github.com/kweiza/flightdeck/internal/store"
	"github.com/kweiza/flightdeck/internal/store/storetest/freshstore"
)

// 행의 소켓과 그 소켓을 분류하는 관측(launch_rel · attended)이 늘 한 프로세스의 것인가를 실제 훅 · 실제 HTTP 로 잰다.

// hookProxy 는 시험 서버 앞의 HTTP 고정물이다: 갈래(rule)마다 그대로 넘기거나, 응답 없이 끊거나(요청은 나간 뒤), 넘긴 뒤 끊거나,
// 세션 열기 응답의 launch 칸을 지운다(옛 서버의 응답 꼴).
type hookProxy struct {
	srv  *httptest.Server
	rule atomic.Value // func(*http.Request) string
	puts atomic.Int32 // 받는 곳 적기(PUT …/inbox)가 서버에 닿은 수
}

const (
	proxyPass        = ""
	proxyDrop        = "drop"         // 요청을 읽고 응답 없이 끊는다(서버에 안 넘긴다)
	proxyPassAndDrop = "pass_drop"    // 서버에 넘겨 반영한 뒤 응답 없이 끊는다
	proxyStripLaunch = "strip_launch" // 응답 JSON 의 launch 칸을 지운다
)

func newHookProxy(t *testing.T, h *harness) *hookProxy {
	t.Helper()
	p := &hookProxy{}
	p.rule.Store(func(*http.Request) string { return proxyPass })
	inner := h.srv.Config.Handler
	p.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		rule := p.rule.Load().(func(*http.Request) string)(r)
		if r.Method == http.MethodPut && strings.HasSuffix(r.URL.Path, "/inbox") && rule != proxyDrop {
			p.puts.Add(1)
		}
		hang := func() {
			conn, _, err := w.(http.Hijacker).Hijack()
			if err == nil {
				conn.Close()
			}
		}
		if rule == proxyDrop {
			_, _ = io.Copy(io.Discard, r.Body)
			hang()
			return
		}
		rec := httptest.NewRecorder()
		inner.ServeHTTP(rec, r)
		if rule == proxyPassAndDrop {
			hang()
			return
		}
		body := rec.Body.Bytes()
		if rule == proxyStripLaunch {
			var m map[string]json.RawMessage
			if json.Unmarshal(body, &m) == nil {
				delete(m, "launch")
				body, _ = json.Marshal(m)
			}
		}
		for k, v := range rec.Header() {
			w.Header()[k] = v
		}
		w.Header().Set("Content-Length", strconv.Itoa(len(body)))
		w.WriteHeader(rec.Code)
		_, _ = w.Write(body)
	}))
	t.Cleanup(p.srv.Close)
	return p
}

func (p *hookProxy) set(f func(*http.Request) string) { p.rule.Store(f) }

func isSessionOpen(r *http.Request) bool {
	return r.Method == http.MethodPost && r.URL.Path == "/api/v1/sessions"
}

func isInboxPut(r *http.Request) bool {
	return r.Method == http.MethodPut && strings.HasSuffix(r.URL.Path, "/inbox")
}

// launchWithBoard 는 저장소 하나와 서브 프로젝트 board 정의, 그리고 board/ 에서 띄워 뿌리 워크트리에 등록한 첫 프로세스(소켓 a)다.
func launchWithBoard(t *testing.T, h *harness, url string) (launchRepo, map[string]string) {
	t.Helper()
	r := newLaunchRepo(t, "repo")
	procA := inboxEnv(h, map[string]string{"CLAUDE_PROJECT_DIR": filepath.Join(r.root, "board"),
		EnvMessagingSocket: "/tmp/fd-launch-test/a.sock", "FD_URL": url})
	if code, out := h.runEnv(procA, hookPayload("SessionStart", "cc-setup", r.root), "hook", "session-start", "--harness", "claude"); code != 0 {
		t.Fatalf("준비 session-start %d: %s", code, out)
	}
	if _, err := h.st.DB().Exec(`INSERT INTO project_subproject(project, name, paths, created_at, updated_at) VALUES ($1, 'board', '["board"]', $2, $2)`,
		h.project, "2026-12-01T00:00:00.000000Z"); err != nil {
		t.Fatal(err)
	}
	if code, out := h.runEnv(procA, hookPayload("SessionStart", "cc-1", r.root), "hook", "session-start", "--harness", "claude"); code != 0 {
		t.Fatalf("session-start %d: %s", code, out)
	}
	if row, s := h.sessionAt(t, r.root, "cc-1"); relOf(row) != `"board"` || attOf(row) != "true" || s != "/tmp/fd-launch-test/a.sock" {
		t.Fatalf("A 등록 뒤 행 = rel %s att %s sock %q", relOf(row), attOf(row), s)
	}
	return r, procA
}

// (a) 같은 cc 의 둘째 프로세스가 띄운 자리를 못 재고(관측 실패) 소켓 b 로 등록하면 launch_rel 은 NULL 이다 - A 의 board 가 b 에 안
// 붙는다. (b) 받는 곳을 안 적는 둘째 프로세스(무인 세션)의 세션 열기는 A 의 소켓 · 관측을 안 건드린다.
func TestSecondProcessCannotInheritOrOverwriteThePair(t *testing.T) {
	h := newHarness(t)
	r, _ := launchWithBoard(t, h, h.srv.URL)

	worker := inboxEnv(h, map[string]string{"CLAUDE_PROJECT_DIR": r.root, "CLAUDE_CODE_SESSION_ATTENDED": "0",
		EnvMessagingSocket: "/tmp/fd-launch-test/w.sock"})
	if code, out := h.runEnv(worker, hookPayload("SessionStart", "cc-1", r.root), "hook", "session-start", "--harness", "claude"); code != 0 {
		t.Fatalf("무인 둘째 프로세스 session-start %d: %s", code, out)
	}
	if row, s := h.sessionAt(t, r.root, "cc-1"); relOf(row) != `"board"` || attOf(row) != "true" || s != "/tmp/fd-launch-test/a.sock" {
		t.Fatalf("(b) 무인 프로세스의 열기 뒤 행 = rel %s att %s sock %q (A 의 짝 그대로여야 한다)", relOf(row), attOf(row), s)
	}

	blind := inboxEnv(h, map[string]string{"CLAUDE_PROJECT_DIR": "", EnvMessagingSocket: "/tmp/fd-launch-test/b.sock"})
	if code, out := h.runEnv(blind, hookPayload("SessionStart", "cc-1", r.root), "hook", "session-start", "--harness", "claude"); code != 0 {
		t.Fatalf("관측 실패 둘째 프로세스 session-start %d: %s", code, out)
	}
	if row, s := h.sessionAt(t, r.root, "cc-1"); relOf(row) != "<nil>" || attOf(row) != "true" || s != "/tmp/fd-launch-test/b.sock" {
		t.Fatalf("(a) 관측 실패 등록 뒤 행 = rel %s att %s sock %q (NULL · true · b 여야 한다)", relOf(row), attOf(row), s)
	}
}

// 세션 열기가 미도달이라 캐시 행으로 떨어진 프롬프트는 받는 곳을 적지 않는다 - 캐시 행은 cc 하나로 찾은 것이라 지금 cwd 의 행이
// 아닐 수 있다(PUT 0, 원장의 받는 곳 그대로).
func TestPromptOnACachedSessionRowDoesNotRegister(t *testing.T) {
	h := newHarness(t)
	px := newHookProxy(t, h)
	r, procA := launchWithBoard(t, h, px.srv.URL)

	px.set(func(r *http.Request) string {
		if isSessionOpen(r) {
			return proxyDrop
		}
		return proxyPass
	})
	before := px.puts.Load()
	if code, out := h.runEnv(procA, hookPayload("UserPromptSubmit", "cc-1", r.wt), "hook", "user-prompt", "--harness", "claude"); code != 0 {
		t.Fatalf("user-prompt %d: %s", code, out)
	}
	if n := px.puts.Load() - before; n != 0 {
		t.Fatalf("캐시 행으로 떨어진 프롬프트가 받는 곳 적기를 %d 번 보냈다 - 0 이어야 한다", n)
	}
	if row, s := h.sessionAt(t, r.root, "cc-1"); relOf(row) != `"board"` || s != "/tmp/fd-launch-test/a.sock" {
		t.Fatalf("뿌리 행 = rel %s sock %q (그대로여야 한다)", relOf(row), s)
	}

	// 대조: 세션 열기가 닿으면 같은 프롬프트가 연결 워크트리 행에 적는다(위 0 이 미도달 때문이었다).
	px.set(func(*http.Request) string { return proxyPass })
	if code, out := h.runEnv(procA, hookPayload("UserPromptSubmit", "cc-1", r.wt), "hook", "user-prompt", "--harness", "claude"); code != 0 {
		t.Fatalf("user-prompt %d: %s", code, out)
	}
	if px.puts.Load() == before {
		t.Fatal("대조: 닿은 프롬프트도 받는 곳을 안 적었다")
	}
	if _, s := h.sessionAt(t, r.wt, "cc-1"); s != "/tmp/fd-launch-test/a.sock" {
		t.Fatalf("대조: 연결 워크트리 행의 소켓 = %q", s)
	}
}

// 받는 곳 적기의 응답만 잃으면(서버는 반영했다) 배너는 「등록 못 함」이 아니라 「등록 미확인」이다.
func TestInboxReplyLostIsUnconfirmed(t *testing.T) {
	h := newHarness(t)
	px := newHookProxy(t, h)
	r := newLaunchRepo(t, "repo")
	px.set(func(r *http.Request) string {
		if isInboxPut(r) {
			return proxyPassAndDrop
		}
		return proxyPass
	})
	env := inboxEnv(h, map[string]string{"CLAUDE_PROJECT_DIR": r.root, "FD_URL": px.srv.URL})
	code, out := h.runEnv(env, hookPayload("SessionStart", "cc-u", r.root), "hook", "session-start", "--harness", "claude")
	if code != 0 {
		t.Fatalf("%d: %s", code, out)
	}
	mustContain(t, "배너", out, "이 세션: 프로젝트 조정(보드 알림 등록 미확인)")
	if _, s := h.sessionAt(t, r.root, "cc-u"); s == "" {
		t.Fatal("전제가 깨졌다 - 서버가 받는 곳을 반영하지 않았다")
	}
}

// 옛 서버(세션 열기 응답에 launch 칸이 없다): 세션 열기 · 받는 곳 적기는 성공하고 배너는 역할을 안 붙인다.
func TestOldServerReplyOmitsTheRole(t *testing.T) {
	h := newHarness(t)
	px := newHookProxy(t, h)
	r := newLaunchRepo(t, "repo")
	px.set(func(r *http.Request) string {
		if isSessionOpen(r) {
			return proxyStripLaunch
		}
		return proxyPass
	})
	env := inboxEnv(h, map[string]string{"CLAUDE_PROJECT_DIR": r.root, "FD_URL": px.srv.URL})
	code, out := h.runEnv(env, hookPayload("SessionStart", "cc-o", r.root), "hook", "session-start", "--harness", "claude")
	if code != 0 {
		t.Fatalf("%d: %s", code, out)
	}
	if strings.Contains(out, "이 세션:") {
		t.Fatalf("launch 없는 옛 응답에 역할 배너가 붙었다:\n%s", out)
	}
	if px.puts.Load() == 0 {
		t.Fatal("받는 곳 적기가 안 나갔다")
	}
	if _, s := h.sessionAt(t, r.root, "cc-o"); s == "" {
		t.Fatal("받는 곳 적기가 원장에 없다")
	}
}

// 세션 쪽 공통 디렉토리를 다듬으면 끝 공백만 다른 두 git 디렉토리가 같은 저장소로 접힌다 - 원문끼리 맞대 다른 저장소("")다.
func TestLaunchRelKeepsTrailingSpaceInGitDir(t *testing.T) {
	h := newHarness(t)
	base := t.TempDir()
	mk := func(work, gitdir string) string {
		t.Helper()
		wd := filepath.Join(base, work)
		if err := os.MkdirAll(filepath.Join(wd, "board"), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(wd, "board", "f.txt"), []byte("x"), 0o644); err != nil {
			t.Fatal(err)
		}
		gitRun(t, wd, "init", "-q", "--separate-git-dir", filepath.Join(base, gitdir))
		gitRun(t, wd, "add", ".")
		gitRun(t, wd, "commit", "-q", "-m", "init")
		return wd
	}
	session := mk("session", "gd ")
	launched := mk("launched", "gd")
	env := inboxEnv(h, map[string]string{"CLAUDE_PROJECT_DIR": filepath.Join(launched, "board")})
	if code, out := h.runEnv(env, hookPayload("SessionStart", "cc-sp", session), "hook", "session-start", "--harness", "claude"); code != 0 {
		t.Fatalf("%d: %s", code, out)
	}
	if row, s := h.sessionAt(t, session, "cc-sp"); relOf(row) != `""` || s == "" {
		t.Fatalf("끝 공백만 다른 git 디렉토리 = rel %s sock %q (확인된 다른 저장소 \"\" 여야 한다)", relOf(row), s)
	}
}

func TestLaunchGitLines(t *testing.T) {
	for _, c := range []struct{ out, common, prefix string }{
		{"/r/gd \nboard/\n", "/r/gd ", "board/"},
		{" /r/gd\n\n", " /r/gd", ""},
		{"/r/gd/\n x /\n", "/r/gd/", " x /"}, // Clean · TrimSpace 하지 않는다
		{"/r/gd\nboard/", "", ""},            // 끝 줄바꿈 없음
		{"/r/g\nd\n\n", "", ""},              // 이름의 개행
		{"/r/gd\n", "", ""},                  // 줄 하나
		{"/r/gd\nboard/\n\n", "", ""},        // 줄 셋
		{"\nboard/\n", "", ""},               // 빈 공통 디렉토리
	} {
		common, prefix, ok := launchGitLines(c.out)
		if ok != (c.common != "") || common != c.common || prefix != c.prefix {
			t.Errorf("launchGitLines(%q) = (%q, %q, %v), 기대 (%q, %q)", c.out, common, prefix, ok, c.common, c.prefix)
		}
	}
}

// 훅 환경의 GIT_COMMON_DIR 이 다른 저장소를 가리켜도 board/ 에서 띄운 세션의 띄운 자리는 board 다 - 세션 쪽과 띄운 쪽 공통
// 디렉토리를 같은 실행기(저장소 환경을 지운 git)로 잰다. 세션 쪽만 그 환경을 물려받으면 「확인된 다른 저장소」("")로 잘못 확정된다.
func TestLaunchRelIgnoresInheritedGitCommonDirOnBothSides(t *testing.T) {
	h := newHarness(t)
	r := newLaunchRepo(t, "repo")
	other := newLaunchRepo(t, "other")
	t.Setenv("GIT_COMMON_DIR", filepath.Join(other.root, ".git"))
	env := inboxEnv(h, map[string]string{"CLAUDE_PROJECT_DIR": filepath.Join(r.root, "board")})
	if code, out := h.runEnv(env, hookPayload("SessionStart", "cc-gcd", r.root), "hook", "session-start", "--harness", "claude"); code != 0 {
		t.Fatalf("session-start %d: %s", code, out)
	}
	if row, s := h.sessionAt(t, r.root, "cc-gcd"); relOf(row) != `"board"` || s == "" {
		t.Fatalf("다른 저장소의 GIT_COMMON_DIR 을 물려받은 훅의 행 = rel %s sock %q (board 여야 한다)", relOf(row), s)
	}
}

// 클라이언트 기한(FD_TIMEOUT)이 서버의 배너 갈래 읽기 상한보다 짧고 정의 표가 잠겨 있어도 세션 열기 성공 응답이 그 기한 안에 와서 받는
// 곳 적기(소켓 등록)까지 이어진다 - CLI 가 자기 기한을 요청 머리에 싣고 서버가 배너 갈래 읽기를 그 절반 안에서 끊는다. 고정 상한만
// 쓰면 훅이 먼저 만료된다.
//
// ★ 운영 값 그대로(상한 1초 · 훅 기한 500ms)면 끊은 뒤 응답 몫이 250ms 라 부하에서 응답 하나가 그만큼 늦은 것만으로 졌다. 그래서 서버
// 상한(노브 WithLaunchBudget)을 launchBudgetCeiling 으로 늘려 상한이 머리를 가리지 못하게 하고, 클라이언트 기한은 원장의 잠금 기다림 상한
// (store.LockTimeout - 잠긴 읽기는 머리가 없어도 그때 끊긴다)의 9할로 둔다. 머리를 따르면 그 절반에서 끊겨 나머지 절반이 응답 몫이고,
// 머리를 무시하면 읽기는 잠금 상한에서야 끊겨 클라이언트 기한을 반드시 넘긴다(부하는 이 변이 쪽을 늦출 뿐이다).
const shortClientTimeout = store.LockTimeout * 9 / 10

// launchBudgetCeiling 은 이 시험이 서버의 배너 갈래 읽기 상한에 거는 값이다 - 클라이언트 기한 · 잠금 상한보다 길어 그 둘을 가리지 않는다.
const launchBudgetCeiling = time.Minute

func TestShortClientTimeoutStillRegistersTheSocketWhileDefinitionsAreLocked(t *testing.T) {
	h := newHarnessAt(t, "", freshstore.NewPostgres(t), service.WithLaunchBudget(launchBudgetCeiling))
	if shortClientTimeout >= min(launchBudgetCeiling, store.LockTimeout) {
		t.Fatalf("클라이언트 기한 %v 이 서버 상한 %v · 잠금 상한 %v 보다 짧아야 머리를 무시한 변이가 진다", shortClientTimeout, launchBudgetCeiling, store.LockTimeout)
	}
	px := newHookProxy(t, h)
	r, _ := launchWithBoard(t, h, px.srv.URL)
	var opened atomic.Int32
	px.set(func(req *http.Request) string {
		if isSessionOpen(req) && req.Header.Get("FD-Client-Timeout-Ms") != "" {
			opened.Add(1)
		}
		return proxyPass
	})

	// 끼움 자리: 다른 연결이 정의 표를 ACCESS EXCLUSIVE 로 쥔다 - 배너 갈래 읽기는 그 잠금을 기다린다.
	lock, err := h.st.DB().Begin()
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = lock.Rollback() }()
	if _, err := lock.Exec(`LOCK TABLE project_subproject IN ACCESS EXCLUSIVE MODE`); err != nil {
		t.Fatal(err)
	}
	env := inboxEnv(h, map[string]string{"CLAUDE_PROJECT_DIR": filepath.Join(r.root, "board"), "FD_URL": px.srv.URL,
		"FD_TIMEOUT": shortClientTimeout.String(), EnvMessagingSocket: "/tmp/fd-launch-test/short.sock"})
	code, out := h.runEnv(env, hookPayload("SessionStart", "cc-short", r.root), "hook", "session-start", "--harness", "claude")
	_ = lock.Rollback()
	if code != 0 {
		t.Fatalf("session-start %d: %s", code, out)
	}
	if _, s := h.sessionAt(t, r.root, "cc-short"); s != "/tmp/fd-launch-test/short.sock" {
		t.Fatalf("짧은 클라이언트 기한 · 정의 표 잠금에서 받는 곳 = %q (short.sock 이어야 한다)\n%s", s, out)
	}
	if opened.Load() == 0 {
		t.Fatal("세션 열기가 클라이언트 기한 머리를 싣지 않았다")
	}
}
