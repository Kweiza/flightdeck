package main

import (
	"context"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/kweiza/flightdeck/internal/gitreader"
	"github.com/kweiza/flightdeck/internal/model"
	"github.com/kweiza/flightdeck/internal/observe"
)

// ── 목적지 = origin + 기준 경로 ───────────────────────────────────────────────────────────────────────────────────────

// pathSeen 은 두 서비스 경로를 둔 서버가 받은 요청 하나다.
type pathSeen struct{ path, auth string }

// twoServices 는 한 호스트에 /team-a · /team-b 두 서비스를 둔 가짜 서버다(각자 healthz · 관측 PUT 을 받는다).
func twoServices(t *testing.T) (*httptest.Server, func() []pathSeen) {
	var mu sync.Mutex
	var seen []pathSeen
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		io.Copy(io.Discard, r.Body)
		mu.Lock()
		seen = append(seen, pathSeen{r.URL.Path, r.Header.Get("Authorization")})
		mu.Unlock()
		for _, base := range []string{"/team-a", "/team-b"} {
			switch r.URL.Path {
			case base + "/healthz":
				w.Write([]byte(`{"ok":true,"api_version":"t","observations":true}`))
				return
			case base + model.ObservationsPath:
				w.Header().Set(model.HeaderObservations, "1")
				w.Write([]byte(`{"accepted":true,"want":{"ancestry":[],"files":[]},"want_unknown":false,"next_after_s":30}`))
				return
			}
		}
		w.Write([]byte(`{}`))
	}))
	t.Cleanup(srv.Close)
	return srv, func() []pathSeen { mu.Lock(); defer mu.Unlock(); return append([]pathSeen(nil), seen...) }
}

// 같은 호스트의 다른 기준 경로는 다른 목적지다: /team-a 로 세션을 연 단서는 설정이 /team-b 로 바뀐 뒤 쓰이지 않는다 - B 가 받은 요청
// (본문 · Authorization 포함) 0. 대조로 /team-a 면 그 경로로만 간다.
func TestObserveDestIncludesTheBasePath(t *testing.T) {
	srv, seen := twoServices(t)
	e := newObsEnv(t)
	repo, cd := obsGitRepo(t)
	origin, _ := OriginOf(srv.URL)
	setURL := func(u string) {
		if _, err := UpdateConfig(e.cfgPath(), func(c *Config) error {
			c.Servers = []ServerEntry{{Name: "s", URL: u}}
			c.Repos = []RepoBinding{{CommonDir: cd, Server: "s", Project: "p1"}}
			return nil
		}); err != nil {
			t.Fatal(err)
		}
	}
	setURL(srv.URL + "/team-a")
	if err := SaveToken(e.cfgPath(), "s", StoredToken{Origin: origin, Base: "/team-a/", Token: tokA}); err != nil {
		t.Fatal(err)
	}
	if err := observe.WriteHint(e.root(), observe.Hint{Dest: srv.URL + "/team-a", CommonDir: cd, DirID: observe.DirIdentity(cd),
		Project: "p1", DefaultBranch: "main", MainPath: repo, At: time.Now()}); err != nil {
		t.Fatal(err)
	}
	setURL(srv.URL + "/team-b")
	code, out, _ := e.runFD(repo, e.env, "observe")
	// 토큰은 /team-a 에서 받은 것이라 /team-b 항목에는 저장 기기 토큰이 없다 - 단서를 보기 전에 선다.
	if code != 3 || !strings.Contains(out, "저장 기기 토큰이 없다") {
		t.Fatalf("다른 기준 경로로 보내려 했다: %d %q", code, out)
	}
	for _, r := range seen() {
		if strings.HasPrefix(r.path, "/team-b") {
			t.Fatalf("B 가 요청을 받았다: %+v", r)
		}
	}
	setURL(srv.URL + "/team-a")
	if code, out, _ := e.runFD(repo, e.env, "observe"); code != 0 {
		t.Fatalf("A: %d %q", code, out)
	}
	for _, r := range seen() {
		if !strings.HasPrefix(r.path, "/team-a/") {
			t.Fatalf("A 의 관측이 다른 경로로 갔다: %+v", r)
		}
	}
	if n := len(seen()); n < 2 {
		t.Fatalf("A 가 받은 요청 %d", n)
	}
}

// ── 기기 토큰만 ───────────────────────────────────────────────────────────────────────────────────────────────────

// 설정에 옛 공용 토큰(기기 토큰 꼴이 아님)만 있으면 자동 · 사람 관측 모두 자식 0 · git 0 · healthz 0 · PUT 0 이고, 원래 요청은 그대로다.
func TestSharedTokenNeverObserves(t *testing.T) {
	a := newObsFake(t)
	e := newObsEnv(t)
	e.on()
	e.server("a", a, "shared-team-token-1234")
	repo, cd := obsGitRepo(t)
	e.bind(cd, repo, "a", a, "p1")
	app := e.app(repo, e.env)
	var spawned int
	app.obsSpawn = func([]string) error { spawned++; return nil }
	marker := fakeGitMarker(t) // 앱을 지은 뒤부터 - 일반 초기화의 git 은 관측이 아니다
	app.pokeObserve("hook:post-tool")
	if _, err := app.cli.Write(context.Background(), "pick", "/api/v1/items/x/claim", claimReq{Project: "p1"}); err != nil {
		t.Fatal(err)
	}
	if b, err := os.ReadFile(marker); err == nil {
		t.Fatalf("자동 관측이 git 을 불렀다: %s", b)
	}
	code, out, _ := e.runFD(repo, e.env, "observe")
	if code != 3 || !strings.Contains(out, "기기 토큰이 없다") {
		t.Fatalf("사람 관측: %d %q", code, out)
	}
	if spawned != 0 || a.count("/healthz")+a.count(model.ObservationsPath) != 0 || a.count("/api/v1/items/x/claim") != 1 {
		t.Fatalf("자식 %d · 관측 요청 %d · claim %d", spawned, a.count("/healthz")+a.count(model.ObservationsPath), a.count("/api/v1/items/x/claim"))
	}
}

// ── 같은 경로 재클론 ─────────────────────────────────────────────────────────────────────────────────────────────

// 단서를 남긴 저장소를 지우고 같은 경로에 다른 저장소를 클론하면(디렉토리 정체 · 뿌리 커밋이 다르다) 옛 단서 · 묶기로 보내지 않는다.
func TestRecloneAtTheSamePathIsNotObserved(t *testing.T) {
	a := newObsFake(t)
	e := newObsEnv(t)
	e.server("a", a, tokA)
	repo, cd := obsGitRepo(t)
	e.bind(cd, repo, "a", a, "p1")
	if code, out, _ := e.runFD(repo, e.env, "observe"); code != 0 {
		t.Fatalf("첫 관측: %d %q", code, out)
	}
	if err := os.RemoveAll(repo); err != nil {
		t.Fatal(err)
	}
	os.MkdirAll(repo, 0o755)
	git := func(args ...string) {
		cmd := exec.Command("git", append([]string{"-C", repo, "-c", "user.name=t", "-c", "user.email=t@example.com",
			"-c", "commit.gpgsign=false", "-c", "init.defaultBranch=main"}, args...)...)
		cmd.Env = append(gitreader.Env(os.Environ()), "GIT_CONFIG_NOSYSTEM=1", "HOME="+t.TempDir())
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v %s", args, err, out)
		}
	}
	git("init", "-q")
	os.WriteFile(filepath.Join(repo, "other.txt"), []byte("다른 저장소\n"), 0o644)
	git("add", "other.txt")
	git("commit", "-q", "-m", "other root")
	code, out, _ := e.runFD(repo, e.env, "observe")
	if code != 3 || !strings.Contains(out, "저장소가 아니다") || a.count(model.ObservationsPath) != 1 {
		t.Fatalf("재클론: %d %q PUT %d", code, out, a.count(model.ObservationsPath))
	}
}

// ── 송신 어댑터 ──────────────────────────────────────────────────────────────────────────────────────────────────

// 관측 송신은 평문 동의(설정 파일 읽기 - 마지막 로컬 I/O)를 먼저 읽고 그 뒤에 prepare(나이 판정)를 부른다. 보낸 뒤에는 keep-alive 연결을
// 닫는다(오래 사는 fd mcp 에 관측마다 연결이 남지 않게).
func TestObsSenderReadsConsentBeforePreparingAndClosesConns(t *testing.T) {
	var mu sync.Mutex
	open := map[net.Conn]bool{}
	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		io.Copy(io.Discard, r.Body)
		w.Header().Set(model.HeaderObservations, "1")
		w.Write([]byte(`{"accepted":true}`))
	}))
	srv.Config.ConnState = func(c net.Conn, s http.ConnState) {
		mu.Lock()
		defer mu.Unlock()
		switch s {
		case http.StateNew:
			open[c] = true
		case http.StateClosed, http.StateHijacked:
			delete(open, c)
		}
	}
	srv.Start()
	t.Cleanup(srv.Close)
	snd := newObsSender(obsDest{Server: "s", URL: srv.URL, Token: tokA}, quietLogger())
	var order []string
	snd.consent = func() string { order = append(order, "consent"); return "" }
	rep := snd.Put(context.Background(), func() ([]byte, bool) { order = append(order, "prepare"); return []byte(`{}`), true })
	if rep.Status != http.StatusOK || !slices.Equal(order, []string{"consent", "prepare"}) {
		t.Fatalf("%+v 순서 %v", rep, order)
	}
	snd.close()
	for deadline := time.Now().Add(3 * time.Second); time.Now().Before(deadline); time.Sleep(20 * time.Millisecond) {
		mu.Lock()
		n := len(open)
		mu.Unlock()
		if n == 0 {
			return
		}
	}
	t.Fatal("관측 뒤 keep-alive 연결이 남았다")
}

// onceObs 가 송신 어댑터를 닫는다(관측 한 번 뒤 연결 0).
func TestOnceObsClosesIdleConnections(t *testing.T) {
	var mu sync.Mutex
	open := map[net.Conn]bool{}
	a := newObsFake(t)
	a.set(func(f *obsFake) {
		f.conn = func(c net.Conn, s http.ConnState) {
			mu.Lock()
			defer mu.Unlock()
			switch s {
			case http.StateNew:
				open[c] = true
			case http.StateClosed, http.StateHijacked:
				delete(open, c)
			}
		}
	})
	e := newObsEnv(t)
	e.server("a", a, tokA)
	repo, cd := obsGitRepo(t)
	e.bind(cd, repo, "a", a, "p1")
	p := loadObsPlan(envOf(e.env), e.env["HOME"], cd, time.Now(), observe.KindManual)
	if _, r := observeWith(context.Background(), p, envOf(e.env), "cmd:observe", observe.Options{LockWait: time.Second}, quietLogger(), obsHow{}); !r.Sent() {
		t.Fatal(r)
	}
	for deadline := time.Now().Add(3 * time.Second); time.Now().Before(deadline); time.Sleep(20 * time.Millisecond) {
		mu.Lock()
		n := len(open)
		mu.Unlock()
		if n == 0 {
			return
		}
	}
	t.Fatal("관측 뒤 keep-alive 연결이 남았다")
}

// ── 플랫폼 · 자식 로그 ─────────────────────────────────────────────────────────────────────────────────────────────

// 자동 관측(훅 자식 · 요청 전 동기)은 손자 git 을 그룹째 거두는 플랫폼(리눅스 · 다윈)에서만 켠다.
func TestAutoObservePlatforms(t *testing.T) {
	if want := runtime.GOOS == "linux" || runtime.GOOS == "darwin"; obsAutoPlatform != want {
		t.Fatalf("%s: obsAutoPlatform = %v", runtime.GOOS, obsAutoPlatform)
	}
}

// 훅 자식의 결과는 크기 상한이 있는 obs/child.log 에 남는다(사유 코드 · 수만 - 토큰 · 저장소 경로 없음). 상한을 넘은 옛 로그는 .1 로 민다.
func TestObserveChildLogsToACappedFile(t *testing.T) {
	a := newObsFake(t)
	e := newObsEnv(t)
	e.server("a", a, tokA)
	repo, cd := obsGitRepo(t)
	e.bind(cd, repo, "a", a, "p1")
	os.MkdirAll(e.root(), 0o700)
	logPath := filepath.Join(e.root(), obsChildLogName)
	os.WriteFile(logPath, []byte(strings.Repeat("x", obsChildLogMax+1)), 0o600)
	if code, _, _ := e.runFD("", e.with("FD_OBSERVE", "1"), "observe", "--background", "--trigger", "hook:post-tool", "--common-dir", cd); code != 0 {
		t.Fatalf("자식: %d", code)
	}
	b, err := os.ReadFile(logPath)
	if err != nil || !strings.Contains(string(b), `"outcome":"loaded"`) || len(b) > obsChildLogMax {
		t.Fatalf("자식 로그 %v %q", err, b)
	}
	if strings.Contains(string(b), tokA) || strings.Contains(string(b), repo) {
		t.Fatalf("자식 로그에 토큰 · 경로가 실렸다: %s", b)
	}
	if fi, err := os.Stat(logPath + ".1"); err != nil || fi.Size() <= obsChildLogMax {
		t.Fatalf("옛 로그를 밀지 않았다: %v", err)
	}
}
