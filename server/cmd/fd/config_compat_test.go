package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

// 설정 판 1 · 판 2 의 호환 거울, 쓰기 잠금, 묶기에 따른 서버 고르기(config.go 머리말).

// v059Config 는 옛 판(0.59) fd 의 설정 읽기를 글자 그대로 옮긴 것이다 - 옛 판 LoadConfig 는 이 두 칸만 json.Unmarshal 로 읽고 모르는
// 칸은 버린다. 걷은 파이썬 보드의 옛 판도 cfg.get("url") · cfg.get("token") 두 칸만 봤다.
type v059Config struct {
	URL   string `json:"url,omitempty"`
	Token string `json:"token,omitempty"`
}

func readAsV059(t *testing.T, path string) v059Config {
	t.Helper()
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var c v059Config
	if err := json.Unmarshal(raw, &c); err != nil {
		t.Fatalf("옛 판 리더가 설정을 못 읽는다: %v\n%s", err, raw)
	}
	return c
}

// writeAsV059 는 옛 판 fd setup 의 저장이다(그 판의 SaveConfig 는 두 칸짜리 구조체를 그대로 쓴다).
func writeAsV059(t *testing.T, path string, c v059Config) {
	t.Helper()
	buf, _ := json.MarshalIndent(c, "", "  ")
	if err := os.WriteFile(path, append(buf, '\n'), 0o600); err != nil {
		t.Fatal(err)
	}
}

// TestV1ConfigIsReadInPlace 는 새 판이 판 1 을 읽기만 한다는 것이다 - 파일 · 디렉토리가 한 글자도 안 바뀌고(옮기기 · 사본 · 토큰 파일
// 없음), 뜻은 첫 서버 하나 + 그 토큰이다.
func TestV1ConfigIsReadInPlace(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.json")
	const v1 = `{"url": "https://fd.example.internal:7420/", "token": "shared-before-accounts"}`
	writeV1(t, path, v1)
	before := listDir(t, dir)
	ep := ResolveEndpoint(envOf(map[string]string{"FD_STATE_DIR": dir}), "/h")
	cfg, found, warn := LoadConfig(path)
	if !found || warn != "" || len(cfg.Servers) != 1 || cfg.Servers[0].Name != DefaultServerName || cfg.Servers[0].URL != "https://fd.example.internal:7420" {
		t.Fatalf("판 1 의 뜻이 틀렸다: %+v found=%v warn=%q", cfg, found, warn)
	}
	if ep.URL != "https://fd.example.internal:7420" || ep.Token != "shared-before-accounts" || ep.TokenServer != DefaultServerName {
		t.Fatalf("판 1 의 주소 · 토큰을 안 싣는다: %s %q (%s)", ep.URL, ep.Token, ep.TokenSource)
	}
	if after := listDir(t, dir); after != before {
		t.Fatalf("읽기만 했는데 파일이 바뀌었다:\n전 %s\n후 %s", before, after)
	}
}

// TestOldReaderKeepsAddressAndTokenThroughNewWrites 는 옛 판 → 새 판 → 옛 판 왕복이다(막음: 읽는 자리의 옮기기가 옛 판 리더의 url ·
// token 을 지웠다).
//
//  1. 판 1 설정을 옛 판 리더가 읽는다.
//  2. 새 판이 읽고(바뀌면 안 된다), 판 2 로 쓰는 일(fd login 의 기기 토큰 · fd project register 의 묶기)을 한다.
//  3. 옛 판 리더는 여전히 같은 주소 · 같은 공용 토큰을 읽는다. 새 판은 로그인한 기기 토큰을 싣는다.
//  4. 옛 판 fd setup 이 판 1 로 다시 쓴다(servers[] · repos[] 가 사라진다) - 새 판은 그것을 servers[0] 으로 읽고 다시 써도 옛 판이 읽는다.
func TestOldReaderKeepsAddressAndTokenThroughNewWrites(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.json")
	const srvURL, shared, device = "https://fd.example.internal:7420", "shared-of-the-transition", "fdd_device-token-after-login"
	writeAsV059(t, path, v059Config{URL: srvURL, Token: shared})
	if c := readAsV059(t, path); c.URL != srvURL || c.Token != shared {
		t.Fatalf("전제: 옛 판이 판 1 을 못 읽는다 %+v", c)
	}
	env := envOf(map[string]string{"FD_STATE_DIR": dir})
	_ = ResolveEndpoint(env, "/h")

	// fd login 이 하는 쓰기: 토큰 파일 + 서버 항목(UpdateConfig).
	origin, _ := OriginOf(srvURL)
	if _, err := UpdateConfig(path, func(cfg *Config) error {
		if err := SaveToken(path, DefaultServerName, StoredToken{Origin: origin, Token: device}); err != nil {
			return err
		}
		*cfg = UpsertServer(*cfg, ServerEntry{Name: DefaultServerName, URL: srvURL, DeviceID: "m-1", Account: "kim"})
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	// fd project register 가 하는 쓰기.
	if _, err := UpdateConfig(path, func(cfg *Config) error {
		*cfg = BindRepo(*cfg, RepoBinding{CommonDir: "/r/one/.git", Server: DefaultServerName, Project: "one"})
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if c := readAsV059(t, path); c.URL != srvURL || c.Token != shared {
		t.Fatalf("판 2 로 쓴 뒤 옛 판 리더가 주소 · 토큰을 잃었다: %+v", c)
	}
	if ep := ResolveEndpointFor(env, "/h", "/r/one/.git", ""); ep.URL != srvURL || ep.Token != device {
		t.Fatalf("새 판이 로그인한 기기 토큰을 안 싣는다: %s %q (%s)", ep.URL, ep.Token, ep.TokenSource)
	}

	// 옛 판 fd setup --token 이 판 1 로 다시 쓴다.
	writeAsV059(t, path, v059Config{URL: srvURL, Token: "shared-rotated"})
	cfg, found, warn := LoadConfig(path)
	if !found || warn != "" || len(cfg.Servers) != 1 || cfg.Servers[0].URL != srvURL {
		t.Fatalf("옛 판이 다시 쓴 판 1 을 새 판이 못 읽는다: %+v %q", cfg, warn)
	}
	if _, err := UpdateConfig(path, func(cfg *Config) error {
		*cfg = BindRepo(*cfg, RepoBinding{CommonDir: "/r/two/.git", Server: DefaultServerName, Project: "two"})
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if c := readAsV059(t, path); c.URL != srvURL || c.Token != "shared-rotated" {
		t.Fatalf("옛 판이 다시 쓴 토큰을 새 판의 쓰기가 지웠다: %+v", c)
	}
}

// TestOldSetupRewriteKeepsServersAndRepoBindings 는 옛 → 새 → 옛 setup → 새 왕복에서 판 2 의 자료가 살아남는다는 것이다(막음: 판 2 를
// config.json 에 두어, 옛 판 fd setup 이 모르는 칸(servers[] · repos[])을 버리고 다시 쓰면 다른 서버에 묶은 저장소가 첫 서버로 접혔다).
// 판 2 의 자료는 옛 판이 안 쓰는 servers.json 에 있고, config.json 은 판 1 꼴 두 칸뿐이다.
func TestOldSetupRewriteKeepsServersAndRepoBindings(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.json")
	const urlA, urlB, urlA2 = "https://a.example.internal:7420", "https://b.example.internal:7420", "https://a2.example.internal:7420"
	writeAsV059(t, path, v059Config{URL: urlA, Token: "shared-a"}) // 옛
	// 새: 두 번째 서버 B 에 로그인하고 저장소를 B 에 묶는다.
	originB, _ := OriginOf(urlB)
	if _, err := UpdateConfigTokens(path, func(cfg *Config) ([]TokenChange, error) {
		*cfg = UpsertServer(*cfg, ServerEntry{Name: "b", URL: urlB, DeviceID: "m-b"})
		*cfg = BindRepo(*cfg, RepoBinding{CommonDir: "/r/b/.git", Server: "b", Project: "pb"})
		return []TokenChange{{Server: "b", Token: &StoredToken{Origin: originB, Token: "fdd_token-of-b"}}}, nil
	}); err != nil {
		t.Fatal(err)
	}
	raw, _ := os.ReadFile(path)
	var keys map[string]any
	if err := json.Unmarshal(raw, &keys); err != nil || len(keys) != 2 || keys["url"] != urlA || keys["token"] != "shared-a" {
		t.Fatalf("config.json 이 판 1 꼴 두 칸이 아니다: %s", raw)
	}
	// 옛 setup: config.json 을 판 1 로 다시 쓴다(주소를 바꾸고 토큰을 갈았다). servers.json 은 모른다.
	writeAsV059(t, path, v059Config{URL: urlA2, Token: "shared-a2"})
	if c := readAsV059(t, path); c.URL != urlA2 || c.Token != "shared-a2" {
		t.Fatalf("옛 판이 제 쓰기를 못 읽는다: %+v", c)
	}
	// 새: 묶기 · 두 번째 서버 · 그 토큰이 그대로고, 첫 서버는 옛 setup 이 바꾼 주소 · 토큰이다.
	env := envOf(map[string]string{"FD_STATE_DIR": dir})
	if ep := ResolveEndpointFor(env, "/h", "/r/b/.git", ""); ep.URL != urlB || ep.Token != "fdd_token-of-b" || ep.TokenServer != "b" {
		t.Fatalf("옛 setup 뒤 B 에 묶인 저장소가 B 로 안 간다: %s %q (%s)", ep.URL, ep.Token, ep.TokenSource)
	}
	if ep := ResolveEndpointFor(env, "/h", "/r/other/.git", ""); ep.URL != urlA2 || ep.Token != "shared-a2" {
		t.Fatalf("첫 서버가 옛 setup 의 주소 · 토큰을 안 따른다: %s %q", ep.URL, ep.Token)
	}
	cfg, _, warn := LoadConfig(path)
	if warn != "" || len(cfg.Servers) != 2 || cfg.Servers[1].DeviceID != "m-b" || cfg.Repo("/r/b/.git") < 0 {
		t.Fatalf("판 2 자료가 사라졌다: %+v %q", cfg, warn)
	}
	// 새 판이 다시 써도 옛 판은 제 두 칸을 그대로 읽는다.
	if _, err := UpdateConfig(path, func(*Config) error { return nil }); err != nil {
		t.Fatal(err)
	}
	if c := readAsV059(t, path); c.URL != urlA2 || c.Token != "shared-a2" {
		t.Fatalf("새 판의 다시 쓰기가 옛 판의 두 칸을 바꿨다: %+v", c)
	}
}

// TestServersFileIsNotCreatedByReading 은 읽는 자리에서 옮기지 않는다는 것이다 - 판 1 만 있는 자리에서 읽기 · 엔드포인트 고르기는
// servers.json 을 안 만든다.
func TestServersFileIsNotCreatedByReading(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.json")
	writeAsV059(t, path, v059Config{URL: "https://a.example.internal:7420", Token: "shared"})
	_, _, _ = LoadConfig(path)
	_ = ResolveEndpointFor(envOf(map[string]string{"FD_STATE_DIR": dir}), "/h", "/r/x/.git", "")
	if _, err := os.Stat(ServersPath(path)); !os.IsNotExist(err) {
		t.Fatalf("읽기가 servers.json 을 만들었다: %v", err)
	}
}

// TestMirrorTokenFollowsOnlyExplicitSetup 은 거울 칸의 공용 토큰이 fd setup 으로만 바뀐다는 것이다 - --token 은 거울까지 쓰고,
// --clear-token 은 거울까지 지우고, --url 로 다른 origin 이 되면 거울 토큰을 비운다(옛 판 리더는 origin 을 안 가려 새 주소로 보낸다).
func TestMirrorTokenFollowsOnlyExplicitSetup(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.json")
	writeAsV059(t, path, v059Config{URL: "http://127.0.0.1:7420", Token: "old-shared"})
	apply := func(u, tok string, clear bool) {
		t.Helper()
		cfg, _, _ := LoadConfig(path)
		p, err := PlanSetupSave(cfg, path, u, tok, clear)
		if err != nil {
			t.Fatal(err)
		}
		if err := p.Apply(path); err != nil {
			t.Fatal(err)
		}
	}
	apply("", "new-shared", false)
	if c := readAsV059(t, path); c.URL != "http://127.0.0.1:7420" || c.Token != "new-shared" {
		t.Fatalf("setup --token 이 거울에 안 갔다: %+v", c)
	}
	apply("https://fd.example.internal:7420", "", false)
	if c := readAsV059(t, path); c.URL != "https://fd.example.internal:7420" || c.Token != "" {
		t.Fatalf("setup --url 로 origin 이 바뀌었는데 옛 토큰이 거울에 남아 새 주소로 간다: %+v", c)
	}
	apply("", "remote-shared", false)
	apply("", "", true)
	if c := readAsV059(t, path); c.Token != "" {
		t.Fatalf("setup --clear-token 이 거울을 안 지웠다: %+v", c)
	}
	if _, ok, _ := LoadToken(path, DefaultServerName); ok {
		t.Fatal("setup --clear-token 이 토큰 파일을 안 지웠다")
	}
}

// TestConfigWritesShareOneLock 은 설정 쓰기가 같은 잠금 아래서 다시 읽고 고쳐 쓴다는 것이다 - 동시에 묶기 여럿을 더해도 하나도 안 잃는다.
// 잠금 없이 읽고-고치고-쓰면 늦은 쪽이 그사이 쓴 것을 옛 스냅숏으로 덮는다(mutate 안의 기다림이 그 창을 넓힌다).
func TestConfigWritesShareOneLock(t *testing.T) {
	if !queueLockSupported {
		t.Skip("이 플랫폼에는 잠금 기구가 없다")
	}
	path := filepath.Join(t.TempDir(), "config.json")
	writeAsV059(t, path, v059Config{URL: "http://127.0.0.1:7420", Token: "s"})
	const n = 12
	var wg sync.WaitGroup
	errs := make([]error, n)
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			_, errs[i] = UpdateConfig(path, func(cfg *Config) error {
				time.Sleep(5 * time.Millisecond)
				*cfg = BindRepo(*cfg, RepoBinding{CommonDir: fmt.Sprintf("/r/%d/.git", i), Server: DefaultServerName, Project: "p"})
				return nil
			})
		}(i)
	}
	wg.Wait()
	for _, err := range errs {
		if err != nil {
			t.Fatal(err)
		}
	}
	cfg, _, _ := LoadConfig(path)
	if len(cfg.Repos) != n {
		t.Fatalf("동시 쓰기 %d 건 중 %d 건만 남았다 - 늦은 쓰기가 옛 스냅숏으로 덮었다", n, len(cfg.Repos))
	}
	if c := readAsV059(t, path); c.Token != "s" {
		t.Fatalf("거울 토큰을 잃었다: %+v", c)
	}
}

// TestUpdateConfigDoesNotOverwriteAnUnreadableFile 은 해석 못 한 설정 파일을 쓰기가 덮지 않는다는 것이다.
func TestUpdateConfigDoesNotOverwriteAnUnreadableFile(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.json")
	writeV1(t, path, `{"url": "http://x", oops`)
	if _, err := UpdateConfig(path, func(*Config) error { return nil }); err == nil {
		t.Fatal("깨진 설정을 덮었다")
	}
	if raw, _ := os.ReadFile(path); string(raw) != `{"url": "http://x", oops` {
		t.Fatalf("깨진 설정이 바뀌었다: %s", raw)
	}
}

// TestSelectedEntrysTokenWinsOverASameOriginEntry 는 같은 origin 의 항목이 둘이어도(손으로 고친 설정) 묶인 항목의 토큰을 싣는다는
// 것이다 - origin 으로 항목을 다시 찾으면 첫 항목(다른 계정)의 토큰이 실린다. 등록은 같은 origin 의 두 번째 항목을 거절한다.
func TestSelectedEntrysTokenWinsOverASameOriginEntry(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.json")
	const u = "https://fd.example.internal:7420"
	origin, _ := OriginOf(u)
	writeV2(t, path, Config{Servers: []ServerEntry{{Name: "a", URL: u}, {Name: "b", URL: u + "/"}},
		Repos: []RepoBinding{{CommonDir: "/r/b/.git", Server: "b", Project: "pb"}}})
	for name, tok := range map[string]string{"a": "fdd_token-of-account-a", "b": "fdd_token-of-account-b"} {
		if err := SaveToken(path, name, StoredToken{Origin: origin, Token: tok}); err != nil {
			t.Fatal(err)
		}
	}
	env := envOf(map[string]string{"FD_STATE_DIR": dir})
	if ep := ResolveEndpointFor(env, "/h", "/r/b/.git", ""); ep.Token != "fdd_token-of-account-b" || ep.TokenServer != "b" {
		t.Fatalf("b 에 묶인 저장소가 b 의 토큰을 안 싣는다: %q (%s)", ep.Token, ep.TokenSource)
	}
	if ep := ResolveEndpointFor(env, "/h", "/r/other/.git", ""); ep.Token != "fdd_token-of-account-a" {
		t.Fatalf("묶기 없는 저장소가 첫 항목의 토큰을 안 싣는다: %q", ep.Token)
	}
	if _, _, warn := LoadConfig(path); !strings.Contains(warn, "같은 주소") {
		t.Fatalf("같은 origin 의 두 항목을 경고하지 않는다: %q", warn)
	}
	cfg, _, _ := LoadConfig(path)
	if err := SaveConfig(path, cfg); err == nil {
		t.Fatal("같은 origin 의 두 항목을 저장했다")
	}
	one := Config{Servers: []ServerEntry{{Name: "a", URL: u}}}
	if _, err := JudgeLoginServerName(one, u+"/", "b"); err == nil {
		t.Fatal("같은 주소에 다른 이름의 두 번째 항목을 만들려는 로그인을 받았다")
	}
	if got, err := JudgeLoginServerName(one, u, "a"); err != nil || got != "a" {
		t.Fatalf("같은 항목으로 다시 로그인을 거절했다: %q %v", got, err)
	}
	if err := JudgeServerEntries([]ServerEntry{{Name: "a", URL: "https://x.example"}, {Name: "a", URL: "https://y.example"}}); err == nil {
		t.Fatal("이름이 겹친 항목을 받았다")
	}
}

// ── 훅 입력의 저장소가 서버를 고른다 ─────────────────────────────────────────

func recordingServer(t *testing.T) (*httptest.Server, func() []string) {
	t.Helper()
	var mu sync.Mutex
	var got []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		got = append(got, r.Method+" "+r.URL.Path)
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusNotFound)
		w.Write([]byte(`{"error":{"code":"not_found","message":"x"}}`))
	}))
	t.Cleanup(srv.Close)
	return srv, func() []string { mu.Lock(); defer mu.Unlock(); return append([]string(nil), got...) }
}

func gitRepo(t *testing.T) string {
	t.Helper()
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	for _, args := range [][]string{{"init", "-q"}, {"-c", "user.email=t@example.invalid", "-c", "user.name=t", "commit", "-q", "--allow-empty", "-m", "init"}} {
		if out, err := exec.Command("git", append([]string{"-C", dir}, args...)...).CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
	}
	return dir
}

// TestHookPayloadCwdPicksTheServerOfThatRepo 는 훅을 띄운 디렉토리(A)와 입력의 cwd(B)가 다르면 요청이 B 저장소의 서버로 간다는
// 것이다(막음: 프로젝트만 B 로 바꾸고 클라이언트는 A 의 서버에 두어 B 의 세션 경로가 A 서버로 갔다). 묶기가 없는 서버를 가리키면 어느
// 서버로도 안 보낸다(첫 서버로 접지 않는다).
func TestHookPayloadCwdPicksTheServerOfThatRepo(t *testing.T) {
	srvA, gotA := recordingServer(t)
	srvB, gotB := recordingServer(t)
	repoA, repoB := gitRepo(t), gitRepo(t)
	state := t.TempDir()
	env := map[string]string{"FD_STATE_DIR": state, "HOME": t.TempDir(), "FD_LOG": "error", "FD_TIMEOUT": "2s"}
	cdA := resolveProject(envOf(env), repoA).CommonDir
	cdB := resolveProject(envOf(env), repoB).CommonDir
	if cdA == "" || cdB == "" || cdA == cdB {
		t.Fatalf("전제: 두 저장소의 공통 디렉토리 %q %q", cdA, cdB)
	}
	path := filepath.Join(state, "config.json")
	write := func(bServer string) {
		t.Helper()
		cfg := Config{Schema: 2, Servers: []ServerEntry{{Name: "a", URL: srvA.URL}, {Name: "b", URL: srvB.URL}},
			Repos: []RepoBinding{{CommonDir: cdA, Server: "a", Project: "pa"}, {CommonDir: cdB, Server: bServer, Project: "pb"}}}
		writeV2(t, path, cfg)
	}
	write("b")
	app := newApp(envOf(env), quietLogger(), repoA, strings.NewReader(""))
	if !strings.HasPrefix(app.cli.URL, srvA.URL) {
		t.Fatalf("전제: A 에서 띄운 클라이언트가 A 서버가 아니다: %s", app.cli.URL)
	}
	app.hookSessionStart(context.Background(), HookPayload{SessionID: "cc-b", CWD: repoB}, io.Discard)
	if a, b := gotA(), gotB(); len(a) != 0 || len(b) == 0 {
		t.Fatalf("B 저장소의 훅 요청이 B 서버로 안 갔다:\n  A 서버 %v\n  B 서버 %v", a, b)
	}

	// 묶기가 설정에 없는 서버를 가리킨다 - 어느 서버로도 안 보낸다.
	write("gone")
	nb := len(gotB())
	app = newApp(envOf(env), quietLogger(), repoA, strings.NewReader(""))
	app.hookSessionStart(context.Background(), HookPayload{SessionID: "cc-b", CWD: repoB}, io.Discard)
	if a, b := gotA(), gotB(); len(a) != 0 || len(b) != nb {
		t.Fatalf("깨진 묶기의 요청이 어느 서버로 갔다:\n  A 서버 %v\n  B 서버 %v", a, b[nb:])
	}
	if !strings.Contains(app.notice, "gone") {
		t.Fatalf("깨진 묶기를 알리지 않는다: %q", app.notice)
	}
	_, err := app.cli.Healthz(context.Background())
	var refused *TransportRefusal
	if !errors.As(err, &refused) {
		t.Fatalf("깨진 묶기의 요청이 전송 거절이 아니다: %v", err)
	}
}

// ── fd logout 의 관문 · 철회 판정 ─────────────────────────────────────────────

// logoutApp 은 서버 a(요청이 가는 서버)와 b(로그아웃할 서버) 두 항목의 설정이다. 이 실행은 묶기 없는 디렉토리라 요청은 a 로 간다.
func logoutApp(t *testing.T, aURL, bURL, bToken string) (app *App, path string) {
	t.Helper()
	state := t.TempDir()
	env := envOf(map[string]string{"FD_STATE_DIR": state, "HOME": t.TempDir(), "FD_LOG": "error", "FD_TIMEOUT": "2s"})
	path = filepath.Join(state, "config.json")
	cfg := Config{Schema: ConfigSchema, Servers: []ServerEntry{{Name: "a", URL: aURL}, {Name: "b", URL: bURL}}}
	writeV2(t, path, cfg)
	origin, _ := OriginOf(bURL)
	if err := SaveToken(path, "b", StoredToken{Origin: origin, Token: bToken}); err != nil {
		t.Fatal(err)
	}
	app = newApp(env, quietLogger(), t.TempDir(), strings.NewReader(""))
	if !strings.HasPrefix(app.cli.URL, aURL) {
		t.Fatalf("전제: 이 실행의 요청이 a 로 안 간다: %s", app.cli.URL)
	}
	return app, path
}

// TestLogoutGatesOnTheTargetsCredential 는 로그아웃 관문이 **지우는 항목의 자격증명**으로 아웃박스를 잰다는 것이다(막음: 이 실행의
// 요청 자격증명 a 로 재서, b 의 자격증명으로 쌓인 줄을 안 보고 b 토큰을 지웠다 - 그 줄은 갈 곳을 잃는다).
func TestLogoutGatesOnTheTargetsCredential(t *testing.T) {
	srvA, _ := recordingServer(t)
	srvB := httptest.NewServer(http.NotFoundHandler())
	bURL := srvB.URL
	srvB.Close() // b 는 지금 못 닿는다 - 그 줄은 비울 수 없다
	const tokB = "shared-token-of-server-b"
	app, path := logoutApp(t, srvA.URL, bURL, tokB)
	server, principal := OutboxBinding(bURL, tokB)
	if err := app.cli.Outbox.Append(OutboxEntry{Key: FreshKey(""), At: time.Now().UTC(), Path: "/api/v1/judgments",
		Body: json.RawMessage(`{}`), Server: server, Principal: principal}); err != nil {
		t.Fatal(err)
	}
	var out strings.Builder
	if code := app.runLogout(context.Background(), []string{"--server", "b"}, &out); code == 0 {
		t.Fatalf("b 의 자격증명으로 쌓인 줄이 남았는데 b 를 로그아웃했다:\n%s", out.String())
	}
	if _, ok, _ := LoadToken(path, "b"); !ok {
		t.Fatalf("관문이 거절했는데 b 의 토큰 파일이 지워졌다:\n%s", out.String())
	}
	if !strings.Contains(out.String(), "자격증명을 바꾸지 않았다") {
		t.Fatalf("관문의 거절을 안 말한다:\n%s", out.String())
	}
}

// TestLogoutKeepsTheTokenUnlessTheServerSaysItIsGone 은 철회 판정이 서버의 **영구** 거절(credential_revoked · credential_unknown)만
// 철회로 본다는 것이다(중요: 401 이면 모두 철회로 보아, 계정이 잠시 꺼진 401 account_disabled 에 살아 있는 기기 토큰 파일을 지웠다).
func TestLogoutKeepsTheTokenUnlessTheServerSaysItIsGone(t *testing.T) {
	for _, tc := range []struct {
		code string
		gone bool
	}{
		{"account_disabled", false},
		{"", false},
		{"credential_revoked", true},
		{"credential_unknown", true},
	} {
		t.Run("401 "+orDash(tc.code), func(t *testing.T) {
			srvA, _ := recordingServer(t)
			srvB := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusUnauthorized)
				fmt.Fprintf(w, `{"error":{"code":%q,"message":"x"}}`, tc.code)
			}))
			t.Cleanup(srvB.Close)
			app, path := logoutApp(t, srvA.URL, srvB.URL, "fdd_"+strings.Repeat("A", 43))
			var out strings.Builder
			code := app.runLogout(context.Background(), []string{"--server", "b"}, &out)
			_, kept, _ := LoadToken(path, "b")
			if tc.gone && (code != 0 || kept) {
				t.Fatalf("서버가 토큰이 없다고 했는데 파일을 남겼다(%d, kept=%v):\n%s", code, kept, out.String())
			}
			if !tc.gone && (code == 0 || !kept) {
				t.Fatalf("일시 거절에 기기 토큰 파일을 지웠다(%d, kept=%v):\n%s", code, kept, out.String())
			}
		})
	}
}

// TestBrokenServersFileSendsNowhere 는 고침 3 의 4 다(막음: servers.json 해석 실패를 「묶기 없음」으로 읽어, 서버 B 에 묶인 저장소의
// 요청을 config.json 의 A 로 보냈다). 판 2 머신에서 어느 쪽 파일이든 못 읽었으면 어느 서버에도 안 보낸다(fail closed) - 사유는 어느
// 파일 · 무엇이 깨졌는지를 싣는다. FD_URL 로 이 실행의 주소를 명시하면 보내되 저장된 토큰은 안 싣는다(FD_TOKEN 뿐).
func TestBrokenServersFileSendsNowhere(t *testing.T) {
	srvA, gotA := recordingServer(t)
	repo := gitRepo(t)
	state := t.TempDir()
	env := map[string]string{"FD_STATE_DIR": state, "HOME": t.TempDir(), "FD_LOG": "error", "FD_TIMEOUT": "2s"}
	path := filepath.Join(state, "config.json")
	cd := resolveProject(envOf(env), repo).CommonDir
	writeV2(t, path, Config{Schema: 2, Token: "shared-token-of-a", Servers: []ServerEntry{{Name: "a", URL: srvA.URL}, {Name: "b", URL: "https://fd-b.example.internal:7420"}},
		Repos: []RepoBinding{{CommonDir: cd, Server: "b", Project: "pb"}}})
	writeV1(t, ServersPath(path), `{"schema":2,"servers":[{"name":"a"},{"name":"b","url":"https://fd-b.example.internal:7420"}],"repos":[`) // 잘렸다

	ep := ResolveEndpointFor(envOf(env), env["HOME"], cd, "")
	if ep.Refuse == "" || ep.Token != "" {
		t.Fatalf("깨진 servers.json 으로 보낸다: refuse=%q token=%q url=%s", ep.Refuse, ep.Token, ep.URL)
	}
	for _, want := range []string{"servers.json", "해석하지 못했다", "FD_URL"} {
		if !strings.Contains(ep.Refuse, want) {
			t.Errorf("거절이 %q 를 안 말한다: %s", want, ep.Refuse)
		}
	}
	if ep0 := ResolveEndpointFor(envOf(env), env["HOME"], "", ""); ep0.Refuse == "" {
		t.Errorf("묶기 없는 요청도 config.json 의 첫 서버로 보낸다 - 그 첫 서버가 목록의 첫 서버인지 모른다: %s", ep0.URL)
	}
	app := newApp(envOf(env), quietLogger(), repo, strings.NewReader(""))
	_, err := app.cli.Healthz(context.Background())
	var refused *TransportRefusal
	if !errors.As(err, &refused) || len(gotA()) != 0 {
		t.Fatalf("깨진 servers.json 의 요청이 A 로 갔다(err=%v, A %v)", err, gotA())
	}
	// 고칠 쓰기도 서버에 묻기 전에 선다.
	var out strings.Builder
	if code := app.runLogin(context.Background(), []string{srvA.URL}, &out); code == 0 || !strings.Contains(out.String(), "servers.json") || len(gotA()) != 0 {
		t.Fatalf("깨진 설정으로 로그인이 서버에 물었다(%d, A %v):\n%s", code, gotA(), out.String())
	}

	// FD_URL 로 명시하면 보낸다 - 저장된 토큰(config.json 의 공용 토큰)은 안 싣는다.
	env["FD_URL"] = srvA.URL
	if ep := ResolveEndpointFor(envOf(env), env["HOME"], cd, ""); ep.Refuse != "" || ep.Token != "" {
		t.Fatalf("FD_URL 로 명시했는데 거절하거나 저장된 토큰을 실었다: refuse=%q token=%q", ep.Refuse, ep.Token)
	}
	delete(env, "FD_URL")

	// servers.json 이 멀쩡하고 config.json 이 깨져도 판 2 머신이라 선다.
	writeV2(t, path, Config{Schema: 2, Servers: []ServerEntry{{Name: "a", URL: srvA.URL}}, Repos: []RepoBinding{}})
	writeV1(t, path, `{"url": `)
	if ep := ResolveEndpointFor(envOf(env), env["HOME"], cd, ""); ep.Refuse == "" || !strings.Contains(ep.Refuse, "config.json") {
		t.Fatalf("판 2 머신의 깨진 config.json 으로 보낸다: %+v", ep)
	}
	// 판 1 만 있는 머신(servers.json 없음)의 깨진 config.json 은 옛 판처럼 기본값으로 간다 - 어길 묶기가 없다.
	if err := os.Remove(ServersPath(path)); err != nil {
		t.Fatal(err)
	}
	if ep := ResolveEndpointFor(envOf(env), env["HOME"], cd, ""); ep.Refuse != "" {
		t.Fatalf("판 1 머신의 깨진 config.json 을 거절했다: %s", ep.Refuse)
	}
}
