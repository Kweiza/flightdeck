package main

import (
	"context"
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

	"github.com/kweiza/flightdeck/internal/judge"
	"github.com/kweiza/flightdeck/internal/model"
)

// 등록 단계의 클라이언트 반쪽: 등록(서버 반쪽) · 미등록 표지 · 묶기로 프로젝트 키 고르기 · 서버 항목 고치기 · 묶인 저장소 첨부 뿌리 · 제안.

// regServer 는 등록 · 세션 열기 · 제안을 흉내 내는 서버다. register 가 비면 등록을 201 로 받고 key 를 그대로 돌려준다. open 은 세션 열기의
// 응답(상태, 본문)이다. 받은 요청을 경로로 적는다.
type regServer struct {
	*httptest.Server
	mu       sync.Mutex
	got      []string
	bodies   map[string][]byte
	register func(req registerReq) (int, string)
	open     func() (int, string)
	seen     string
}

func newRegServer(t *testing.T) *regServer {
	t.Helper()
	rs := &regServer{bodies: map[string][]byte{}}
	rs.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		rs.mu.Lock()
		rs.got = append(rs.got, r.Method+" "+r.URL.Path)
		rs.bodies[r.Method+" "+r.URL.Path] = body
		reg, open, seen := rs.register, rs.open, rs.seen
		rs.mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		switch r.Method + " " + r.URL.Path {
		case "POST /api/v1/projects":
			var req registerReq
			_ = json.Unmarshal(body, &req)
			if reg != nil {
				code, out := reg(req)
				w.WriteHeader(code)
				w.Write([]byte(out))
				return
			}
			w.WriteHeader(http.StatusCreated)
			out, _ := json.Marshal(map[string]any{"project": req.Key, "created": true, "matched_by": "new", "default_branch": "main",
				"fingerprint": map[string]any{"roots": req.Fingerprint, "remotes": []string{}}})
			w.Write(out)
		case "POST /api/v1/sessions":
			if open != nil {
				code, out := open()
				w.WriteHeader(code)
				w.Write([]byte(out))
				return
			}
			w.WriteHeader(http.StatusNotFound)
			w.Write([]byte(`{"error":{"code":"not_found","message":"x"}}`))
		case "GET /api/v1/worktrees/seen":
			w.WriteHeader(http.StatusOK)
			w.Write([]byte(seen))
		default:
			w.WriteHeader(http.StatusNotFound)
			w.Write([]byte(`{"error":{"code":"not_found","message":"x"}}`))
		}
	}))
	t.Cleanup(rs.Close)
	return rs
}

func (rs *regServer) requests() []string {
	rs.mu.Lock()
	defer rs.mu.Unlock()
	return append([]string(nil), rs.got...)
}

// registerRig 는 서버 항목 하나(a)와 git 저장소 하나의 기기다.
func registerRig(t *testing.T, url string) (env map[string]string, repo, path, cd string) {
	t.Helper()
	repo = gitRepo(t)
	state := t.TempDir()
	env = map[string]string{"FD_STATE_DIR": state, "HOME": t.TempDir(), "FD_LOG": "error", "FD_TIMEOUT": "2s"}
	path = filepath.Join(state, "config.json")
	writeV2(t, path, Config{Schema: ConfigSchema, Servers: []ServerEntry{{Name: "a", URL: url}}, Repos: []RepoBinding{}})
	cd = resolveProject(envOf(env), repo).CommonDir
	if cd == "" {
		t.Fatal("전제: 공통 디렉토리를 못 풀었다")
	}
	return env, repo, path, cd
}

func loadCfg(t *testing.T, path string) Config {
	t.Helper()
	cfg, _, warn := LoadConfig(path)
	if warn != "" {
		t.Fatalf("설정 경고: %s", warn)
	}
	return cfg
}

// TestRegisterBindsOnlyWhatTheServerAccepted 는 등록이 서버에 먼저 묻고, 서버가 받았을 때만 서버가 낸 키로 묶는다는 것이다 - 거절되면
// 묶기가 안 생긴다(서버가 모르는 키로 묶으면 이 저장소의 세션이 미등록 키로 간다).
func TestRegisterBindsOnlyWhatTheServerAccepted(t *testing.T) {
	rs := newRegServer(t)
	env, repo, path, cd := registerRig(t, rs.URL)

	rs.register = func(registerReq) (int, string) {
		return http.StatusConflict, `{"error":{"code":"fingerprint_mismatch","message":"project register 거절: 다른 저장소다","guidance":"--as 로 다른 키를 쓴다"}}`
	}
	app := newApp(envOf(env), quietLogger(), repo, strings.NewReader(""))
	var out strings.Builder
	if code := app.runProject(context.Background(), []string{"register"}, &out); code == 0 {
		t.Fatalf("거절된 등록이 0 으로 끝났다:\n%s", out.String())
	}
	if cfg := loadCfg(t, path); cfg.Repo(cd) >= 0 {
		t.Fatalf("서버가 거절했는데 묶었다: %+v", cfg.Repos)
	}
	for _, want := range []string{"다른 저장소다", "--as"} {
		if !strings.Contains(out.String(), want) {
			t.Errorf("거절 글에 %q 가 없다:\n%s", want, out.String())
		}
	}

	rs.register = nil
	out.Reset()
	if code := app.runProject(context.Background(), []string{"register", "--as", "other-key"}, &out); code != 0 {
		t.Fatalf("받은 등록이 실패했다(%d):\n%s", code, out.String())
	}
	var sent registerReq
	if err := json.Unmarshal(rs.bodies["POST /api/v1/projects"], &sent); err != nil {
		t.Fatal(err)
	}
	if sent.Key != "other-key" || len(sent.Fingerprint) != 1 || len(sent.Fingerprint[0]) != 40 {
		t.Fatalf("등록 본문이 키 · 뿌리 커밋을 안 실었다: %+v", sent)
	}
	cfg := loadCfg(t, path)
	r := cfg.Repo(cd)
	if r < 0 || cfg.Repos[r].Server != "a" || cfg.Repos[r].Project != "other-key" || !cfg.Repos[r].Attach {
		t.Fatalf("받은 등록의 묶기가 아니다: %+v", cfg.Repos)
	}

	// 묶기가 고른 키가 세션 · 쓰기의 프로젝트 키다(basename 이 아니다).
	app = newApp(envOf(env), quietLogger(), repo, strings.NewReader(""))
	if app.proj.ID != "other-key" {
		t.Fatalf("묶인 저장소의 프로젝트 키가 묶기를 안 따른다: %q", app.proj.ID)
	}
}

// TestRegisterRefusesWithoutAServerAndWhenUnreachable 는 서버 항목이 없거나 못 닿으면 묶지 않는다는 것이다.
func TestRegisterRefusesWithoutAServerAndWhenUnreachable(t *testing.T) {
	dead := httptest.NewServer(http.NotFoundHandler())
	deadURL := dead.URL
	dead.Close()
	env, repo, path, cd := registerRig(t, deadURL)
	app := newApp(envOf(env), quietLogger(), repo, strings.NewReader(""))
	var out strings.Builder
	code := app.runProject(context.Background(), []string{"register"}, &out)
	if cfg := loadCfg(t, path); code == 0 || cfg.Repo(cd) >= 0 {
		t.Fatalf("못 닿은 서버에 묶었다(%d):\n%s", code, out.String())
	}
	out.Reset()
	env["FD_URL"] = deadURL
	fdURLApp := newApp(envOf(env), quietLogger(), repo, strings.NewReader(""))
	if code := fdURLApp.runProject(context.Background(), []string{"register"}, &out); code == 0 || !strings.Contains(out.String(), "FD_URL") {
		t.Fatalf("FD_URL 로 덮은 실행이 등록했다(%d):\n%s", code, out.String())
	}
	delete(env, "FD_URL")
	out.Reset()
	if code := app.runProject(context.Background(), []string{"register", "--server", "nope"}, &out); code == 0 ||
		!strings.Contains(out.String(), "nope") {
		t.Fatalf("없는 서버 항목으로 등록했다(%d):\n%s", code, out.String())
	}
}

// TestUnregisteredMarkStopsAllSending 은 세션 열기가 409 project_unregistered 를 받으면 그 저장소에 표지를 적고, 그 뒤 그 저장소의 훅이
// 어느 서버에도 아무것도 안 보내며 안내만 낸다는 것이다. 등록이 표지를 지우면 다시 보낸다.
func TestUnregisteredMarkStopsAllSending(t *testing.T) {
	rs := newRegServer(t)
	rs.open = func() (int, string) {
		return http.StatusConflict, `{"error":{"code":"project_unregistered","message":"session open 거절: 미등록","guidance":"fd project register"}}`
	}
	env, repo, path, cd := registerRig(t, rs.URL)
	app := newApp(envOf(env), quietLogger(), repo, strings.NewReader(""))
	_, _, err := app.OpenSession(context.Background(), "11111111-1111-4111-8111-111111111111", "")
	if !IsUnregistered(err) {
		t.Fatalf("전제: 미등록 거절이 아니다: %v", err)
	}
	cfg := loadCfg(t, path)
	if len(cfg.Unregistered) != 1 || cfg.Unregistered[0].Server != "a" || cfg.Unregistered[0].CommonDir != cd {
		t.Fatalf("미등록 표지를 안 적었다: %+v", cfg.Unregistered)
	}

	n := len(rs.requests())
	app = newApp(envOf(env), quietLogger(), repo, strings.NewReader(""))
	var out strings.Builder
	app.hookSessionStart(context.Background(), HookPayload{SessionID: "11111111-1111-4111-8111-111111111111", CWD: repo}, &out)
	if got := rs.requests(); len(got) != n {
		t.Fatalf("미등록 저장소의 훅이 서버로 보냈다: %v", got[n:])
	}
	if !strings.Contains(out.String(), "fd project register") {
		t.Fatalf("SessionStart 가 등록을 안내하지 않는다:\n%s", out.String())
	}
	if _, _, err := app.OpenSession(context.Background(), "11111111-1111-4111-8111-111111111111", ""); err == nil || len(rs.requests()) != n {
		t.Fatalf("표지가 있는 저장소의 세션 열기가 나갔다(err=%v)", err)
	}

	// 다른 저장소(표지 없음)는 그대로 보낸다 - 표지는 저장소 하나의 것이다.
	other := gitRepo(t)
	app = newApp(envOf(env), quietLogger(), other, strings.NewReader(""))
	if app.cli.Endpoint.Refuse != "" {
		t.Fatalf("표지 없는 저장소까지 막았다: %s", app.cli.Endpoint.Refuse)
	}

	// 등록하면 표지가 지워지고 다시 보낸다.
	app = newApp(envOf(env), quietLogger(), repo, strings.NewReader(""))
	var rout strings.Builder
	if code := app.runProject(context.Background(), []string{"register"}, &rout); code != 0 {
		t.Fatalf("표지가 있는 저장소의 등록이 실패했다:\n%s", rout.String())
	}
	if cfg := loadCfg(t, path); len(cfg.Unregistered) != 0 {
		t.Fatalf("등록이 표지를 안 지웠다: %+v", cfg.Unregistered)
	}
	if _, err := os.Stat(UnregisteredPath(path)); !os.IsNotExist(err) {
		t.Fatalf("빈 표지 파일을 남겼다: %v", err)
	}
	if app = newApp(envOf(env), quietLogger(), repo, strings.NewReader("")); app.cli.Endpoint.Refuse != "" {
		t.Fatalf("등록 뒤에도 막는다: %s", app.cli.Endpoint.Refuse)
	}
}

// TestUnregisteredMarkIsNotWrittenForBoundReposOrFDURL 은 표지를 묶기 없이 기본 서버로 간 요청에만 적는다는 것이다.
func TestUnregisteredMarkIsNotWrittenForBoundReposOrFDURL(t *testing.T) {
	rs := newRegServer(t)
	rs.open = func() (int, string) {
		return http.StatusConflict, `{"error":{"code":"project_unregistered","message":"미등록"}}`
	}
	env, repo, path, cd := registerRig(t, rs.URL)
	env["FD_URL"] = rs.URL
	app := newApp(envOf(env), quietLogger(), repo, strings.NewReader(""))
	_, _, _ = app.OpenSession(context.Background(), "11111111-1111-4111-8111-111111111111", "")
	if cfg := loadCfg(t, path); len(cfg.Unregistered) != 0 {
		t.Fatalf("FD_URL 로 덮은 요청의 거절로 표지를 적었다: %+v", cfg.Unregistered)
	}
	delete(env, "FD_URL")
	writeV2(t, path, Config{Schema: ConfigSchema, Servers: []ServerEntry{{Name: "a", URL: rs.URL}},
		Repos: []RepoBinding{{CommonDir: cd, Server: "a", Project: "p"}}})
	app = newApp(envOf(env), quietLogger(), repo, strings.NewReader(""))
	_, _, _ = app.OpenSession(context.Background(), "11111111-1111-4111-8111-111111111111", "")
	if cfg := loadCfg(t, path); len(cfg.Unregistered) != 0 {
		t.Fatalf("묶인 저장소의 거절로 표지를 적었다: %+v", cfg.Unregistered)
	}
}

// TestSelectServerHonoursTheUnregisteredMark 는 표지 판정의 갈래다: 묶기 없음 + 기본 서버의 표지 = 거절, 묶기가 있으면 묶기, 다른 서버의
// 표지는 안 듣는다. 쓰기는 살아 있는 표지만 남긴다.
func TestSelectServerHonoursTheUnregisteredMark(t *testing.T) {
	base := Config{Schema: ConfigSchema, Servers: []ServerEntry{{Name: "a", URL: "https://a.example.invalid"}, {Name: "b", URL: "https://b.example.invalid"}}}
	marked := WithUnregistered(base, UnregisteredMark{Server: "a", CommonDir: "/r/x/.git", Project: "x", At: time.Now()})
	if i, _, refuse := marked.SelectServer("/r/x/.git", ""); i != -1 || !strings.Contains(refuse, "fd project register") {
		t.Fatalf("표지가 있는 저장소로 보낸다: %d %q", i, refuse)
	}
	if i, _, refuse := marked.SelectServer("/r/y/.git", ""); i != 0 || refuse != "" {
		t.Fatalf("다른 저장소까지 막는다: %d %q", i, refuse)
	}
	other := WithUnregistered(base, UnregisteredMark{Server: "b", CommonDir: "/r/x/.git"})
	if i, _, _ := other.SelectServer("/r/x/.git", ""); i != 0 {
		t.Fatalf("기본 서버가 아닌 서버의 표지를 들었다: %d", i)
	}
	bound := BindRepo(marked, RepoBinding{CommonDir: "/r/x/.git", Server: "b", Project: "x"})
	if i, _, _ := bound.SelectServer("/r/x/.git", ""); i != 1 || len(bound.Unregistered) != 0 {
		t.Fatalf("묶기가 표지를 안 이긴다: %d %+v", i, bound.Unregistered)
	}
	gone := marked
	gone.Servers = gone.Servers[1:]
	if live := liveUnregistered(gone); len(live) != 0 {
		t.Fatalf("지워진 서버 항목의 표지가 남는다: %+v", live)
	}
}

// TestServerAddRemove 는 서버 항목 고치기의 거절 갈래다.
func TestServerAddRemove(t *testing.T) {
	cfg := Config{Schema: ConfigSchema}
	cfg, err := AddServer(cfg, "home", "https://fd.example.invalid/")
	if err != nil || len(cfg.Servers) != 1 || cfg.Servers[0].URL != "https://fd.example.invalid" {
		t.Fatalf("더하기: %v %+v", err, cfg.Servers)
	}
	for name, c := range map[string]struct{ name, url string }{
		"이름 겹침": {"home", "https://other.example.invalid"},
		"이름 꼴":  {"Home", "https://other.example.invalid"},
		"주소 꼴":  {"two", "fd.example.invalid"},
		"주소 체계": {"two", "ftp://fd.example.invalid"},
	} {
		if _, err := AddServer(cfg, c.name, c.url); err == nil {
			t.Errorf("%s: 거절하지 않았다", name)
		}
	}
	cfg, _ = AddServer(cfg, "work", "https://work.example.invalid")
	cfg = BindRepo(cfg, RepoBinding{CommonDir: "/r/x/.git", Server: "work", Project: "x"})
	if _, err := RemoveServer(cfg, "work", false); err == nil || !strings.Contains(err.Error(), "unregister") {
		t.Fatalf("묶인 저장소가 있는 항목을 뺐다: %v", err)
	}
	if _, err := RemoveServer(cfg, "home", true); err == nil || !strings.Contains(err.Error(), "logout") {
		t.Fatalf("토큰이 있는 항목을 뺐다: %v", err)
	}
	if _, err := RemoveServer(cfg, "nope", false); err == nil {
		t.Fatal("없는 항목을 뺐다")
	}
	cfg.URL, cfg.Token = "https://fd.example.invalid", "tok"
	next, err := RemoveServer(cfg, "home", false)
	if err != nil || len(next.Servers) != 1 || next.Servers[0].Name != "work" {
		t.Fatalf("첫 항목 빼기: %v %+v", err, next.Servers)
	}
	next, _ = UnbindRepo(next, "/r/x/.git")
	last, err := RemoveServer(next, "work", false)
	if err != nil || len(last.Servers) != 0 || last.URL != "" || last.Token != "" {
		t.Fatalf("마지막 항목을 빼도 거울 칸이 남아 기본 항목이 되살아난다: %v %+v", err, last)
	}
}

// TestServerCommandsRoundTrip 은 fd server add · ls · rm 이 설정 파일을 고친다는 것이다(마지막 항목을 빼면 다음 읽기에 항목이 없다).
func TestServerCommandsRoundTrip(t *testing.T) {
	state := t.TempDir()
	env := envOf(map[string]string{"FD_STATE_DIR": state, "HOME": t.TempDir(), "FD_LOG": "error"})
	app := newApp(env, quietLogger(), t.TempDir(), strings.NewReader(""))
	path := filepath.Join(state, "config.json")
	var out strings.Builder
	if code := app.runServer(context.Background(), []string{"add", "home", "https://fd.example.invalid"}, &out); code != 0 {
		t.Fatalf("add: %d\n%s", code, out.String())
	}
	out.Reset()
	app.runServer(context.Background(), []string{"ls"}, &out)
	if !strings.Contains(out.String(), "home (기본)") || !strings.Contains(out.String(), "토큰 없음") {
		t.Fatalf("ls:\n%s", out.String())
	}
	out.Reset()
	if code := app.runServer(context.Background(), []string{"rm", "home"}, &out); code != 0 {
		t.Fatalf("rm: %d\n%s", code, out.String())
	}
	if cfg := loadCfg(t, path); len(cfg.Servers) != 0 {
		t.Fatalf("뺀 항목이 다음 읽기에 되살아났다: %+v", cfg.Servers)
	}
}

// TestApplyBoundProject 는 묶기의 키가 basename 을 이기고 FD_PROJECT 가 묶기를 이긴다는 것이다.
func TestApplyBoundProject(t *testing.T) {
	c := ProjectCoord{ID: "repo"}
	if got := applyBoundProject(envOf(nil), c, "key"); got.ID != "key" {
		t.Fatalf("묶기를 안 따른다: %q", got.ID)
	}
	if got := applyBoundProject(envOf(map[string]string{"FD_PROJECT": "manual"}), ProjectCoord{ID: "manual"}, "key"); got.ID != "manual" {
		t.Fatalf("FD_PROJECT 를 묶기가 이겼다: %q", got.ID)
	}
	if got := applyBoundProject(envOf(nil), c, ""); got.ID != "repo" {
		t.Fatalf("묶기 없음이 키를 바꿨다: %q", got.ID)
	}
}

// TestRepoRootsOnlyForTheBoundServer 는 (가) 묶인 저장소 뿌리가 요청이 가는 항목 = 묶기의 항목이고 자동 첨부가 켜졌을 때만이라는 것이다.
func TestRepoRootsOnlyForTheBoundServer(t *testing.T) {
	cfg := Config{Servers: []ServerEntry{{Name: "a"}, {Name: "b"}},
		Repos: []RepoBinding{{CommonDir: "/r/x/.git", Server: "a", Project: "x", Attach: true}, {CommonDir: "/r/y/.git", Server: "a", Project: "y"}}}
	if got := RepoRootsIn(cfg, "/r/x/.git", "a", "/r/x-wt"); len(got) != 1 || got[0] != "/r/x-wt" {
		t.Fatalf("묶인 저장소의 워크트리를 안 낸다: %v", got)
	}
	for name, c := range map[string]struct{ cd, server string }{
		"다른 서버로 가는 쓰기": {"/r/x/.git", "b"},
		"자동 첨부 꺼짐":     {"/r/y/.git", "a"},
		"묶기 없음":        {"/r/z/.git", "a"},
		"항목 모름":        {"/r/x/.git", ""},
	} {
		if got := RepoRootsIn(cfg, c.cd, c.server, "/r/wt"); got != nil {
			t.Errorf("%s: 뿌리를 냈다 %v", name, got)
		}
	}
	cfg.AttachUnsafe = "남이 쓸 수 있다"
	if got := RepoRootsIn(cfg, "/r/x/.git", "a", "/r/x-wt"); got != nil {
		t.Fatalf("남이 쓸 수 있는 설정의 묶기로 뿌리를 냈다: %v", got)
	}
}

// TestSuggestListsOnlyExistingWorktrees 는 제안이 서버가 아는 경로 중 지금 있는 것만(디스크를 훑지 않고) 보인다는 것이다.
func TestSuggestListsOnlyExistingWorktrees(t *testing.T) {
	live := t.TempDir()
	seen := []model.SeenWorktree{{Worktree: live, Project: "p"}, {Worktree: live, Project: "p"}, {Worktree: filepath.Join(live, "gone")},
		{Worktree: "relative/path"}, {Worktree: ""}}
	body, _ := json.Marshal(map[string]any{"worktrees": seen})
	rs := newRegServer(t)
	rs.seen = string(body)
	env, repo, _, _ := registerRig(t, rs.URL)
	app := newApp(envOf(env), quietLogger(), repo, strings.NewReader(""))
	var out strings.Builder
	if code := app.runProject(context.Background(), []string{"register", "--suggest"}, &out); code != 0 {
		t.Fatalf("suggest: %d\n%s", code, out.String())
	}
	if strings.Count(out.String(), live) != 1 || strings.Contains(out.String(), "gone") || strings.Contains(out.String(), "relative") {
		t.Fatalf("있는 워크트리만 한 번씩 보여야 한다:\n%s", out.String())
	}
	for _, r := range rs.requests() {
		if strings.HasPrefix(r, "POST") {
			t.Fatalf("제안이 쓰기를 냈다: %v", rs.requests())
		}
	}
}

// TestRegisterNeverSendsTheOriginCredentials 는 등록 본문에 origin 원문(사용자 정보 · 토큰 · 포트)이 없고, 서버가 접는 지문은 원문과
// 같다는 것이다(막음: 등록이 git 호스트 자격증명이 든 origin 원문을 등록 서버로 POST 했다). 서버가 거절할 꼴(질의)은 보내지도 않는다.
func TestRegisterNeverSendsTheOriginCredentials(t *testing.T) {
	rs := newRegServer(t)
	env, repo, _, _ := registerRig(t, rs.URL)
	const raw = "https://alice:leak-tok-9@git.example.com:8443/org/repo.git"
	pgit(t, repo, "remote", "add", "origin", raw)
	app := newApp(envOf(env), quietLogger(), repo, strings.NewReader(""))
	var out strings.Builder
	if code := app.runProject(context.Background(), []string{"register"}, &out); code != 0 {
		t.Fatalf("등록이 실패했다(%d):\n%s", code, out.String())
	}
	body := string(rs.bodies["POST /api/v1/projects"])
	for _, leak := range []string{"alice", "leak-tok-9", "8443", "https://"} {
		if strings.Contains(body, leak) {
			t.Fatalf("등록 본문에 origin 원문 조각 %q 가 실렸다: %s", leak, body)
		}
	}
	var sent registerReq
	if err := json.Unmarshal([]byte(body), &sent); err != nil {
		t.Fatal(err)
	}
	want, _ := judge.NormalizeRemote(raw)
	if got, _ := judge.NormalizeRemote(sent.RemoteURL); want == "" || got != want {
		t.Fatalf("서버가 접을 지문 %q - 원문의 지문 %q 와 같아야 한다(보낸 것 %q)", got, want, sent.RemoteURL)
	}

	// 질의에 토큰을 실은 origin 은 서버도 거절한다 - 원문을 보내 거절받지 않고 여기서 멈춘다.
	pgit(t, repo, "remote", "set-url", "origin", "https://git.example.com/org/repo?private_token=leak-tok-9")
	n := len(rs.requests())
	out.Reset()
	if code := app.runProject(context.Background(), []string{"register"}, &out); code == 0 {
		t.Fatalf("질의가 든 origin 의 등록이 0 으로 끝났다:\n%s", out.String())
	}
	if got := rs.requests(); len(got) != n {
		t.Fatalf("질의가 든 origin 으로 서버에 보냈다: %v", got[n:])
	}
	if strings.Contains(out.String(), "leak-tok-9") {
		t.Fatalf("거절 글에 origin 원문이 실렸다:\n%s", out.String())
	}
}

// TestSessionOpenCarriesTheRepoRoots 는 세션 열기 요청이 등록과 같은 읽기(readRepoRoots)로 잰 이 저장소의 뿌리 커밋을 roots 칸에
// 싣는다는 것이다 - 서버가 키의 지문과 맞대 이름만 같은 다른 저장소의 세션을 거절한다. 잰 값은 roots/ 에 두고 다시 쓴다.
func TestSessionOpenCarriesTheRepoRoots(t *testing.T) {
	rs := newRegServer(t)
	env, repo, _, _ := registerRig(t, rs.URL)
	want, why := readRepoRoots(repo)
	if why != "" || len(want) != 1 {
		t.Fatalf("전제: 뿌리를 못 읽었다 %v %q", want, why)
	}
	app := newApp(envOf(env), quietLogger(), repo, strings.NewReader(""))
	_, _, _ = app.OpenSession(context.Background(), "11111111-1111-4111-8111-111111111111", "")
	var sent struct {
		Roots []string `json:"fingerprint"`
	}
	if err := json.Unmarshal(rs.bodies["POST /api/v1/sessions"], &sent); err != nil {
		t.Fatal(err)
	}
	if len(sent.Roots) != 1 || sent.Roots[0] != want[0] {
		t.Fatalf("세션 열기의 fingerprint %v - 등록이 재는 뿌리 %v 여야 한다", sent.Roots, want)
	}
	if ents, err := os.ReadDir(app.sd.sub("roots")); err != nil || len(ents) != 1 {
		t.Fatalf("잰 뿌리를 roots/ 에 두지 않았다: %v %d", err, len(ents))
	}
	// 남긴 칸은 그 경로의 것만 쓴다 - 다른 경로 칸으로 바꿔 두면 다시 잰다.
	file := filepath.Join(app.sd.sub("roots"), CacheKey(repo))
	b, _ := json.Marshal(sessionRootsEntry{At: app.now(), Path: "/elsewhere", Roots: []string{strings.Repeat("a", 40)}})
	if err := os.WriteFile(file, b, 0o600); err != nil {
		t.Fatal(err)
	}
	if got := app.sessionRoots(repo); len(got) != 1 || got[0] != want[0] {
		t.Fatalf("다른 경로의 칸을 썼다: %v", got)
	}
	// 저장소가 아니면 칸을 싣지 않는다(모름을 빈 지문으로 접지 않는다).
	if got := app.sessionRoots(t.TempDir()); got != nil {
		t.Fatalf("저장소가 아닌 자리의 뿌리 %v", got)
	}
}

// TestUnregisteredMarkBlocksOnlyThatProjectKey 는 미등록 표지가 거절받은 프로젝트 키만 막는다는 것이다(막음: 표지가 서버 이름 ·
// 공통 디렉토리만 봐서 같은 저장소의 이미 등록된 다른 FD_PROJECT 세션까지 막았다). 옛 꼴 표지(키 없음)는 그 저장소 전체를 막고, 등록이나
// 같은 짝의 새 표지가 지운다.
func TestUnregisteredMarkBlocksOnlyThatProjectKey(t *testing.T) {
	rs := newRegServer(t)
	rs.open = func() (int, string) {
		return http.StatusConflict, `{"error":{"code":"project_unregistered","message":"미등록"}}`
	}
	env, repo, path, cd := registerRig(t, rs.URL)
	env["FD_PROJECT"] = "unreg-key"
	app := newApp(envOf(env), quietLogger(), repo, strings.NewReader(""))
	_, _, _ = app.OpenSession(context.Background(), "11111111-1111-4111-8111-111111111111", "")
	cfg := loadCfg(t, path)
	if len(cfg.Unregistered) != 1 || cfg.Unregistered[0].Project != "unreg-key" {
		t.Fatalf("거절받은 키를 표지에 안 적었다: %+v", cfg.Unregistered)
	}
	if app = newApp(envOf(env), quietLogger(), repo, strings.NewReader("")); app.cli.Endpoint.Refuse == "" || !app.cli.Endpoint.Unregistered {
		t.Fatal("거절받은 키의 세션이 다시 나간다")
	}
	env["FD_PROJECT"] = "registered-key"
	if app = newApp(envOf(env), quietLogger(), repo, strings.NewReader("")); app.cli.Endpoint.Refuse != "" || app.cli.Endpoint.Unregistered {
		t.Fatalf("같은 저장소의 다른 키까지 막았다: %q", app.cli.Endpoint.Refuse)
	}

	// 판정 갈래: 키가 같을 때만 막고, 옛 꼴(키 없음) · 키를 모르는 부름(관측)은 막는다.
	base := Config{Schema: ConfigSchema, Servers: []ServerEntry{{Name: "a", URL: "https://a.example.invalid"}}}
	keyed := WithUnregistered(base, UnregisteredMark{Server: "a", CommonDir: cd, Project: "k1", At: time.Now()})
	for _, c := range []struct {
		cfg     Config
		project string
		blocked bool
	}{
		{keyed, "k1", true}, {keyed, "k2", false}, {keyed, "", true},
		{WithUnregistered(base, UnregisteredMark{Server: "a", CommonDir: cd}), "k2", true},
	} {
		if i, _, _ := c.cfg.SelectServer(cd, c.project); (i == -1) != c.blocked {
			t.Errorf("표지 %+v · 키 %q: 고른 자리 %d - 막음 %v 여야 한다", c.cfg.Unregistered, c.project, i, c.blocked)
		}
	}
	// 같은 짝의 키 있는 새 표지가 옛 꼴을 갈음하고, 다른 키 표지는 따로 남는다.
	old := WithUnregistered(base, UnregisteredMark{Server: "a", CommonDir: cd})
	next := WithUnregistered(WithUnregistered(old, UnregisteredMark{Server: "a", CommonDir: cd, Project: "k1"}), UnregisteredMark{Server: "a", CommonDir: cd, Project: "k3"})
	if len(next.Unregistered) != 2 {
		t.Fatalf("표지 %+v - 옛 꼴은 지워지고 k1 · k3 둘이 남아야 한다", next.Unregistered)
	}
	if i, _, _ := next.SelectServer(cd, "k2"); i != 0 {
		t.Fatal("옛 꼴을 갈음한 뒤에도 다른 키를 막는다")
	}
}
