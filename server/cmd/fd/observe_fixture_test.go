package main

import (
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/kweiza/flightdeck/internal/auth"
	"github.com/kweiza/flightdeck/internal/gitreader"
	"github.com/kweiza/flightdeck/internal/model"
	"github.com/kweiza/flightdeck/internal/observe"
)

// 관측 시험의 틀: 가짜 fd 서버(요청을 다 적는다), 실제 git 저장소, 설정 파일(서버 항목 · 저장 토큰 · 묶기), 세션 단서.

// obsSeen 은 가짜 서버가 받은 요청 하나다.
type obsSeen struct {
	Method, Path, Auth string
	Body               []byte
	At                 time.Time
}

// obsFake 는 가짜 fd 서버다. 기본은 healthz 능력 참 · PUT 200 accepted · 그 밖 200 {} 이다. put · other 로 바꾼다.
type obsFake struct {
	t     *testing.T
	srv   *httptest.Server
	mu    sync.Mutex
	seen  []obsSeen
	put   func(w http.ResponseWriter, r *http.Request)
	other func(w http.ResponseWriter, r *http.Request)
	hz    func(w http.ResponseWriter, r *http.Request)
	conn  func(c net.Conn, s http.ConnState) // 연결 상태 관찰(서버가 뜬 뒤 Config 를 고치면 경합이라 이 자리로 바꾼다)
}

func newObsFake(t *testing.T) *obsFake {
	f := &obsFake{t: t}
	f.srv = httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		f.mu.Lock()
		f.seen = append(f.seen, obsSeen{Method: r.Method, Path: r.URL.Path, Auth: r.Header.Get("Authorization"), Body: b, At: time.Now()})
		put, other, hz := f.put, f.other, f.hz
		f.mu.Unlock()
		switch {
		case r.URL.Path == "/healthz" && hz != nil:
			hz(w, r)
		case r.URL.Path == "/healthz":
			w.Write([]byte(`{"ok":true,"api_version":"t","observations":true}`))
		case r.URL.Path == model.ObservationsPath && put != nil:
			put(w, r)
		case r.URL.Path == model.ObservationsPath:
			w.Header().Set(model.HeaderObservations, "1")
			w.Write([]byte(`{"accepted":true,"want":{"ancestry":[],"files":[]},"want_unknown":false,"next_after_s":30}`))
		case other != nil:
			other(w, r)
		default:
			w.Write([]byte(`{}`))
		}
	}))
	f.srv.Config.ConnState = func(c net.Conn, s http.ConnState) {
		f.mu.Lock()
		fn := f.conn
		f.mu.Unlock()
		if fn != nil {
			fn(c, s)
		}
	}
	f.srv.Start()
	t.Cleanup(f.srv.Close)
	return f
}

func (f *obsFake) set(fn func(*obsFake)) {
	f.mu.Lock()
	defer f.mu.Unlock()
	fn(f)
}

// count 는 경로가 path 인 요청 수다.
func (f *obsFake) count(path string) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	n := 0
	for _, s := range f.seen {
		if s.Path == path {
			n++
		}
	}
	return n
}

func (f *obsFake) requests() []obsSeen {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]obsSeen(nil), f.seen...)
}

// dest 는 가짜 서버 주소의 관측 목적지(origin + 기준 경로)다.
func (f *obsFake) dest() string {
	d, ok := AttachDest(f.srv.URL)
	if !ok {
		f.t.Fatal("가짜 서버 주소의 목적지를 못 풀었다")
	}
	return d
}

func (f *obsFake) origin() string {
	o, ok := OriginOf(f.srv.URL)
	if !ok {
		f.t.Fatal("가짜 서버 주소의 origin 을 못 풀었다")
	}
	return o
}

// obsGitRepo 는 커밋 하나가 있는 저장소(실경로)와 그 공통 디렉토리다.
func obsGitRepo(t *testing.T) (repo, commonDir string) {
	t.Helper()
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	repo = filepath.Join(root, "repo")
	if err := os.MkdirAll(repo, 0o755); err != nil {
		t.Fatal(err)
	}
	git := func(args ...string) {
		cmd := exec.Command("git", append([]string{"-C", repo, "-c", "user.name=t", "-c", "user.email=t@example.com",
			"-c", "commit.gpgsign=false", "-c", "init.defaultBranch=main"}, args...)...)
		cmd.Env = append(gitreader.Env(os.Environ()), "GIT_CONFIG_NOSYSTEM=1", "HOME="+root)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v %s", args, err, out)
		}
	}
	git("init", "-q")
	if err := os.WriteFile(filepath.Join(repo, "a.txt"), []byte("a\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	git("add", "a.txt")
	git("commit", "-q", "-m", "first")
	return repo, filepath.Join(repo, ".git")
}

// obsEnv 는 관측 시험의 환경이다(가짜 홈 · 상태 디렉토리, FD_URL · FD_TOKEN 없음).
type obsEnv struct {
	t     *testing.T
	env   map[string]string
	state string
}

func newObsEnv(t *testing.T) *obsEnv {
	t.Helper()
	dir := t.TempDir()
	e := &obsEnv{t: t, state: filepath.Join(dir, "state")}
	e.env = map[string]string{
		"HOME": filepath.Join(dir, "home"), "FD_STATE_DIR": e.state, "FD_LOG": "error", "FD_TIMEOUT": "20s",
		"CLAUDE_CODE_SESSION_ID": "cc-obs-1", "PATH": os.Getenv("PATH"),
	}
	return e
}

func (e *obsEnv) cfgPath() string { p, _ := ConfigPath(envOf(e.env), e.env["HOME"]); return p }
func (e *obsEnv) root() string    { return obsRoot(envOf(e.env), e.env["HOME"]) }

// server 는 서버 항목 name(주소 f)과 그 origin 의 저장 토큰을 설정에 넣는다.
func (e *obsEnv) server(name string, f *obsFake, token string) {
	e.t.Helper()
	if _, err := UpdateConfig(e.cfgPath(), func(c *Config) error {
		c.Servers = append(c.Servers, ServerEntry{Name: name, URL: f.srv.URL})
		return nil
	}); err != nil {
		e.t.Fatal(err)
	}
	if err := SaveToken(e.cfgPath(), name, StoredToken{Origin: f.origin(), Token: token}); err != nil {
		e.t.Fatal(err)
	}
}

// bind 는 저장소를 서버 항목에 묶고, 그 서버로 세션을 연 단서를 남긴다(프로젝트 project, 기본 브랜치 main).
func (e *obsEnv) bind(commonDir, repo, server string, f *obsFake, project string) {
	e.t.Helper()
	if _, err := UpdateConfig(e.cfgPath(), func(c *Config) error {
		c.Repos = append(c.Repos, RepoBinding{CommonDir: commonDir, Server: server, Project: project})
		return nil
	}); err != nil {
		e.t.Fatal(err)
	}
	e.hint(commonDir, repo, f, project)
}

func (e *obsEnv) hint(commonDir, repo string, f *obsFake, project string) {
	e.t.Helper()
	if err := observe.WriteHint(e.root(), observe.Hint{Dest: f.dest(), CommonDir: commonDir, DirID: observe.DirIdentity(commonDir),
		Project: project, DefaultBranch: "main", MainPath: repo, At: time.Now()}); err != nil {
		e.t.Fatal(err)
	}
}

// on 은 자동 관측을 켠다(켜기 파일 - 기본은 꺼짐).
func (e *obsEnv) on() {
	e.t.Helper()
	if err := setAutoObserve(e.root(), true); err != nil {
		e.t.Fatal(err)
	}
}

// with 은 환경 사본에 덮어쓴 것이다.
func (e *obsEnv) with(kv ...string) map[string]string {
	m := map[string]string{}
	for k, v := range e.env {
		m[k] = v
	}
	for i := 0; i+1 < len(kv); i += 2 {
		m[kv[i]] = kv[i+1]
	}
	return m
}

// app 은 저장소 repo 에서 띄운 App 이다(관측 자식 띄우기는 spawn 으로).
func (e *obsEnv) app(repo string, env map[string]string) *App {
	e.t.Helper()
	env = cloneEnv(env)
	env["FD_WORKTREE"] = repo
	return newApp(envOf(env), quietLogger(), repo, strings.NewReader(""))
}

func cloneEnv(m map[string]string) map[string]string {
	out := map[string]string{}
	for k, v := range m {
		out[k] = v
	}
	return out
}

// runFD 는 fd 를 이 프로세스 안에서 돈다(저장소는 FD_WORKTREE 로).
func (e *obsEnv) runFD(repo string, env map[string]string, args ...string) (int, string, string) {
	e.t.Helper()
	env = cloneEnv(env)
	if repo != "" {
		env["FD_WORKTREE"] = repo
	}
	var out, errb strings.Builder
	code := run(args, envOf(env), strings.NewReader(""), &out, &errb)
	return code, out.String(), errb.String()
}

// 관측 자격은 기기 토큰 꼴만이다 - 시험의 저장 토큰도 그 꼴로 짓는다.
var tokA, tokB = mustDeviceToken(), mustDeviceToken()

func mustDeviceToken() string {
	v, err := auth.NewToken(auth.DeviceToken)
	if err != nil {
		panic(err)
	}
	return v
}

// putBodies 는 받은 관측 본문들의 project 칸이다.
func putProjects(t *testing.T, reqs []obsSeen) []string {
	t.Helper()
	var out []string
	for _, r := range reqs {
		if r.Path != model.ObservationsPath {
			continue
		}
		var b struct {
			Project string `json:"project"`
		}
		if err := json.Unmarshal(r.Body, &b); err != nil {
			t.Fatalf("관측 본문 해석 실패: %v", err)
		}
		out = append(out, b.Project)
	}
	return out
}
