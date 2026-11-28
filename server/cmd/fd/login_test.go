package main

import (
	"bytes"
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/kweiza/flightdeck/internal/model"
)

// 설정 판 2 · 토큰 파일 · 기기 로그인.

// ── 판 1 → 판 2 ─────────────────────────────────────────────────────────────

func writeV1(t *testing.T, path, body string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
}

// TestConfigV1MigratesOnceAndKeepsACopy 는 판 1 을 처음 읽을 때 판 2 로 옮기고, 원본을 지우기 전에 사본을 남기며, 다시 읽어도 같은
// 결과라는 것이다(사본이 늘거나 바뀌지 않는다).
func TestConfigV1MigratesOnceAndKeepsACopy(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.json")
	const v1 = `{"url": "https://fd.example.internal:7420/", "token": "shared-before-accounts"}`
	writeV1(t, path, v1)

	cfg, found, warn := LoadConfig(path)
	if !found || warn != "" {
		t.Fatalf("판 1 을 못 옮겼다(found=%v warn=%q)", found, warn)
	}
	if len(cfg.Servers) != 1 || cfg.Servers[0].Name != DefaultServerName || cfg.Servers[0].URL != "https://fd.example.internal:7420" || len(cfg.Repos) != 0 {
		t.Fatalf("옮긴 값이 틀렸다: %+v", cfg)
	}
	if bak, err := os.ReadFile(ConfigV1Backup(path)); err != nil || string(bak) != v1 {
		t.Fatalf("원본 사본이 원본과 다르다(%v): %q", err, bak)
	}
	raw, _ := os.ReadFile(path)
	if !strings.Contains(string(raw), `"schema": 2`) || strings.Contains(string(raw), "shared-before-accounts") {
		t.Fatalf("제자리가 판 2 가 아니거나 토큰 원값이 남았다:\n%s", raw)
	}
	st, ok, _ := LoadToken(path, DefaultServerName)
	if !ok || st.Token != "shared-before-accounts" || st.Origin != "https://fd.example.internal:7420" {
		t.Fatalf("토큰 파일이 틀렸다: %+v ok=%v", st, ok)
	}

	before := listDir(t, dir)
	again, _, warn := LoadConfig(path)
	if warn != "" || len(again.Servers) != 1 || again.Servers[0].URL != cfg.Servers[0].URL {
		t.Fatalf("다시 읽은 값이 다르다: %+v warn=%q", again, warn)
	}
	if after := listDir(t, dir); after != before {
		t.Fatalf("다시 읽었는데 파일이 바뀌었다:\n전 %s\n후 %s", before, after)
	}

	// 같은 원본을 다시 옮겨도(옮긴 뒤 누가 판 1 을 되돌려 놓았다) 같은 사본 하나 · 같은 토큰 파일이다.
	writeV1(t, path, v1)
	if _, _, warn := LoadConfig(path); warn != "" {
		t.Fatalf("같은 원본을 다시 옮기다 경고: %q", warn)
	}
	if after := listDir(t, dir); after != before {
		t.Fatalf("같은 원본을 다시 옮겼는데 파일 목록이 바뀌었다:\n전 %s\n후 %s", before, after)
	}
}

// TestConfigV1WithoutURLBindsTheTokenToTheDefaultServer 는 주소 없는 판 1 의 토큰이 기본 주소의 origin 에 묶인다는 것이다 - 판 1 은
// 그 토큰을 기본 주소로 보냈다.
func TestConfigV1WithoutURLBindsTheTokenToTheDefaultServer(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.json")
	writeV1(t, path, `{"token": "loopback-shared"}`)
	ep := ResolveEndpoint(envOf(map[string]string{"FD_STATE_DIR": dir}), "/h")
	if ep.URL != DefaultURL || ep.Token != "loopback-shared" {
		t.Fatalf("주소 없는 판 1 이 기본 주소로 토큰을 안 싣는다: %s %q (%s)", ep.URL, ep.Token, ep.TokenSource)
	}
}

// TestConfigV1MigrationRefusesToOverwriteANewerTokenFile 는 토큰 파일이 이미 다른 값이면 옮기기를 멈추고 덮지 않는다는 것이다 - 그
// 파일은 다른 채널이 그새 받은 새 토큰일 수 있다. 디스크는 판 1 그대로이고, 이번 실행은 판 1 의 뜻으로 간다.
func TestConfigV1MigrationRefusesToOverwriteANewerTokenFile(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.json")
	const v1 = `{"url": "http://127.0.0.1:7420", "token": "old-shared"}`
	writeV1(t, path, v1)
	if err := SaveToken(path, DefaultServerName, StoredToken{Origin: "http://127.0.0.1:7420", Token: "newer-device"}); err != nil {
		t.Fatal(err)
	}
	ep := ResolveEndpoint(envOf(map[string]string{"FD_STATE_DIR": dir}), "/h")
	if !strings.Contains(ep.Warn, "판 2 로 못 옮겼다") {
		t.Fatalf("멈춘 옮기기를 안 알린다: %q", ep.Warn)
	}
	if raw, _ := os.ReadFile(path); string(raw) != v1 {
		t.Fatalf("멈췄다면서 원본을 바꿨다:\n%s", raw)
	}
	if st, _, _ := LoadToken(path, DefaultServerName); st.Token != "newer-device" {
		t.Fatalf("새 토큰 파일을 덮었다: %q", st.Token)
	}
	if ep.Token != "old-shared" {
		t.Fatalf("이번 실행이 판 1 의 뜻(그 토큰)으로 안 간다: %q", ep.Token)
	}
}

// TestConfigV1BackupNeverOverwritesAnEarlierCopy 는 다른 내용의 사본이 이미 있으면 지문을 붙인 새 이름으로 남긴다는 것이다.
func TestConfigV1BackupNeverOverwritesAnEarlierCopy(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.json")
	writeV1(t, ConfigV1Backup(path), `{"token": "earliest"}`)
	writeV1(t, path, `{"url": "http://127.0.0.1:7420"}`)
	if _, _, warn := LoadConfig(path); warn != "" {
		t.Fatalf("경고: %q", warn)
	}
	if b, _ := os.ReadFile(ConfigV1Backup(path)); string(b) != `{"token": "earliest"}` {
		t.Fatalf("앞선 사본을 덮었다: %s", b)
	}
	m, _ := filepath.Glob(filepath.Join(dir, "config.json.v1.*.bak"))
	if len(m) != 1 {
		t.Fatalf("새 사본이 지문 이름으로 안 남았다: %v", m)
	}
}

func listDir(t *testing.T, dir string) string {
	t.Helper()
	var b strings.Builder
	_ = filepath.Walk(dir, func(p string, fi os.FileInfo, err error) error {
		if err == nil && !fi.IsDir() {
			raw, _ := os.ReadFile(p)
			b.WriteString(strings.TrimPrefix(p, dir) + "=" + string(raw) + "\n")
		}
		return nil
	})
	return b.String()
}

// ── origin 묶기 ─────────────────────────────────────────────────────────────

// TestStoredTokenIsSentOnlyToItsOrigin 은 저장된 토큰이 그 토큰을 받은 origin 으로만 실린다는 것이다 - 실제 요청 헤더로 잰다.
// FD_URL 이 다른 서버를 가리키면 그 서버는 무토큰 요청을 받는다.
func TestStoredTokenIsSentOnlyToItsOrigin(t *testing.T) {
	record := func() (*httptest.Server, *[]string) {
		var got []string
		var mu sync.Mutex
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			mu.Lock()
			got = append(got, r.Header.Get("Authorization"))
			mu.Unlock()
			w.Write([]byte(`{"ok":true}`))
		}))
		t.Cleanup(srv.Close)
		return srv, &got
	}
	home, homeGot := record()
	other, otherGot := record()
	dir := t.TempDir()
	path := filepath.Join(dir, "config.json")
	const tok = "fdd_stored-device-token-must-stay-home"
	saveServer(t, path, home.URL, tok)

	for _, c := range []struct {
		name string
		env  map[string]string
		got  *[]string
		want string
	}{
		{"설정의 서버로는 싣는다", map[string]string{"FD_STATE_DIR": dir}, homeGot, "Bearer " + tok},
		{"FD_URL 이 다른 서버면 안 싣는다", map[string]string{"FD_STATE_DIR": dir, "FD_URL": other.URL}, otherGot, ""},
		{"FD_TOKEN 을 함께 주면 그것을 싣는다", map[string]string{"FD_STATE_DIR": dir, "FD_URL": other.URL, "FD_TOKEN": "explicit"}, otherGot, "Bearer explicit"},
	} {
		cli := newClient(ResolveStateDir(envOf(c.env), ""), envOf(c.env), "/h", quietLogger())
		if _, err := cli.Healthz(context.Background()); err != nil {
			t.Fatalf("%s: %v", c.name, err)
		}
		if n := len(*c.got); n == 0 || (*c.got)[n-1] != c.want {
			t.Fatalf("%s: 받은 헤더가 %q 다 - %q 여야 한다", c.name, *c.got, c.want)
		}
	}
	for _, h := range *otherGot {
		if strings.Contains(h, tok) {
			t.Fatal("저장된 토큰이 다른 서버로 갔다")
		}
	}

	// 서버 항목의 주소를 손으로 바꾸면 옛 주소에서 받은 토큰은 새 주소에 안 실린다.
	if err := SaveConfig(path, Config{Servers: []ServerEntry{{Name: DefaultServerName, URL: other.URL}}}); err != nil {
		t.Fatal(err)
	}
	ep := ResolveEndpoint(envOf(map[string]string{"FD_STATE_DIR": dir}), "/h")
	if ep.Token != "" || !strings.Contains(ep.TokenSource, "다른 주소") {
		t.Fatalf("옛 origin 의 토큰을 새 주소에 실었다: %q (%s)", ep.Token, ep.TokenSource)
	}
}

// TestRepoBindingSelectsTheServer 는 저장소 묶기가 요청이 갈 서버를 고르고, 묶기가 없으면 첫 서버라는 것이다.
func TestRepoBindingSelectsTheServer(t *testing.T) {
	cfg := Config{Servers: []ServerEntry{{Name: "a", URL: "https://a.example"}, {Name: "b", URL: "https://b.example"}}}
	cfg = BindRepo(cfg, RepoBinding{CommonDir: "/r/one/.git", Server: "b", Project: "one"})
	if i, _ := cfg.SelectServer("/r/one/.git/"); i != 1 {
		t.Fatalf("묶인 저장소가 서버 b 로 안 간다: %d", i)
	}
	if i, _ := cfg.SelectServer("/r/two/.git"); i != 0 {
		t.Fatalf("묶기 없는 저장소가 첫 서버로 안 간다: %d", i)
	}
	cfg.Repos[0].Attach = true
	cfg = BindRepo(cfg, RepoBinding{CommonDir: "/r/one/.git", Server: "a", Project: "one"})
	if len(cfg.Repos) != 1 || cfg.Repos[0].Server != "a" || !cfg.Repos[0].Attach {
		t.Fatalf("다시 묶기가 바꾸지 않거나 붙이기를 잃었다: %+v", cfg.Repos)
	}
	cfg, ok := UnbindRepo(cfg, "/r/one/.git")
	if !ok || len(cfg.Repos) != 0 {
		t.Fatalf("풀기 실패: %+v", cfg.Repos)
	}
	if got := RootCommits("b\n\na\n"); strings.Join(got, ",") != "a,b" {
		t.Fatalf("지문이 정렬되지 않았다: %v", got)
	}
}

func TestJudgeLoginServerName(t *testing.T) {
	empty := Config{}
	one := Config{Servers: []ServerEntry{{Name: "default", URL: "https://fd.example.internal:7420"}}}
	for _, c := range []struct {
		cfg       Config
		url, flag string
		want      string
		bad       bool
	}{
		{empty, "https://x.example", "", "default", false},
		{one, "https://FD.example.internal:7420/", "", "default", false},
		{one, "https://team.example.org", "", "team.example.org", false},
		{one, "https://team.example.org", "work", "work", false},
		{one, "https://team.example.org", "default", "", true}, // 다른 주소의 항목 이름
		{one, "https://team.example.org", "../x", "", true},
		{one, "not a url", "", "", true},
	} {
		got, err := JudgeLoginServerName(c.cfg, c.url, c.flag)
		if (err != nil) != c.bad || got != c.want {
			t.Errorf("%s %q: %q %v - %q bad=%v 여야 한다", c.url, c.flag, got, err, c.want, c.bad)
		}
	}
}

// TestPlanSetupSaveDoesNotCarryTheTokenToANewURL 은 fd setup --url 로 주소만 바꾸면 옛 토큰이 새 주소로 안 실린다는 것이다(바꾸기는
// 자격증명 변경이라 관문을 지난다).
func TestPlanSetupSaveDoesNotCarryTheTokenToANewURL(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.json")
	saveServer(t, path, "http://127.0.0.1:7420", "loopback-token")
	cfg, _, _ := LoadConfig(path)
	p, err := PlanSetupSave(cfg, path, "https://fd.example.internal:7420", "", false)
	if err != nil || !p.Changed || !strings.Contains(p.TokenLabel, "안 싣는다") {
		t.Fatalf("주소 바꾸기 계획이 틀렸다: %+v %v", p, err)
	}
	if p, _ := PlanSetupSave(cfg, path, "", "loopback-token", false); p.Changed {
		t.Fatal("같은 토큰을 다시 넣었는데 자격증명이 바뀐다고 한다")
	}
	if p, _ := PlanSetupSave(cfg, path, "", "", true); !p.Changed || !p.RemoveToken {
		t.Fatalf("토큰 지우기 계획이 틀렸다: %+v", p)
	}
}

// ── 기기 로그인(하네스) ──────────────────────────────────────────────────────

// syncBuffer 는 run 이 쓰는 동안 시험이 읽는 stdout 이다.
type syncBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (s *syncBuffer) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.Write(p)
}

func (s *syncBuffer) String() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.String()
}

var userCodeRE = regexp.MustCompile(`[B-Z]{4}-[B-Z]{4}`)

// runLoginApproving 는 fd login 을 돌리고, 폴링 첫 기다림에서 화면에 나온 user_code 를 그 계정으로 승인한다(사람이 브라우저에서 하는
// 일). stdout · stderr 를 함께 낸다.
func runLoginApproving(t *testing.T, h *harness, env map[string]string, account string, args ...string) (int, string, string) {
	t.Helper()
	var out, errb syncBuffer
	approved := false
	old := loginSleep
	loginSleep = func(ctx context.Context, d time.Duration) error {
		if !approved {
			code := userCodeRE.FindString(out.String())
			if code == "" {
				t.Fatalf("화면에 user_code 가 없다:\n%s", out.String())
			}
			if _, err := h.st.ApproveDeviceCode(ctx, code, account, time.Now().UTC()); err != nil {
				t.Fatalf("승인 실패: %v", err)
			}
			approved = true
		}
		return nil
	}
	t.Cleanup(func() { loginSleep = old })
	code := run(append([]string{"login"}, args...), envOf(env), strings.NewReader(""), &out, &errb)
	loginSleep = old
	return code, out.String(), errb.String()
}

// TestLoginKeepsThisMachinesSessionAndTheSharedTokenStillWorks 는 기기 로그인의 끝에서 끝이다:
//   - 판 1 설정(공용 토큰)으로 연 세션 · 든 선점이, 로그인 뒤 기기 토큰으로 같은 세션에서 판단 · 종료까지 간다 - 기기 id 가 이 머신의
//     machine-id 라서다(소유자 계정이 승인해 주인 없는 옛 행을 이어 붙였다).
//   - 전환 단계 + FD_TOKEN 배포는 로그인 안 한 기기에 그대로 통한다(그 기기에 아무것도 안 바뀐다).
//   - 토큰 원값 · 폴링 코드는 화면 · 로그에 안 나온다.
//   - fd logout 은 서버에서 그 기기를 철회하고 토큰 파일을 지운다.
func TestLoginKeepsThisMachinesSessionAndTheSharedTokenStillWorks(t *testing.T) {
	const shared = "shared-token-of-the-transition-deployment"
	h := newHarnessAuth(t, shared)
	env := map[string]string{}
	for k, v := range h.env {
		env[k] = v
	}
	cfgPath, _ := ConfigPath(envOf(env), h.home)
	writeV1(t, cfgPath, `{"url": "`+h.srv.URL+`", "token": "`+shared+`"}`)
	var seen strings.Builder
	runOK := func(e map[string]string, args ...string) string {
		t.Helper()
		var out, errb bytes.Buffer
		if code := run(args, envOf(e), strings.NewReader(""), &out, &errb); code != 0 {
			t.Fatalf("fd %s 실패(%d):\n%s\n%s", strings.Join(args, " "), code, out.String(), errb.String())
		}
		seen.WriteString(out.String() + errb.String())
		return out.String()
	}
	runOK(env, "open")
	runOK(env, "add", "--id", "dl-1", "--title", "제목", "--body", "본문")
	runOK(env, "pick", "dl-1")
	if _, err := os.Stat(ConfigV1Backup(cfgPath)); err != nil {
		t.Fatalf("판 1 사본이 없다: %v", err)
	}

	owner, err := h.st.BootstrapAdmin(context.Background(), "kim", "Kim", "", time.Now().UTC())
	if err != nil {
		t.Fatal(err)
	}
	code, out, errOut := runLoginApproving(t, h, env, owner.AccountID)
	seen.WriteString(out + errOut)
	if code != 0 {
		t.Fatalf("login 실패(%d):\n%s\n%s", code, out, errOut)
	}
	mid, _, _ := MachineID(envOf(env), h.home)
	st, ok, _ := LoadToken(cfgPath, DefaultServerName)
	if !ok || !strings.HasPrefix(st.Token, "fdd_") {
		t.Fatalf("기기 토큰이 저장되지 않았다: %+v", st)
	}
	if o, _ := OriginOf(h.srv.URL); st.Origin != o {
		t.Fatalf("토큰이 받은 origin 에 안 묶였다: %q", st.Origin)
	}
	cfg, _, _ := LoadConfig(cfgPath)
	if cfg.Servers[0].DeviceID != mid || cfg.Servers[0].Account != "kim" {
		t.Fatalf("기기 id 가 이 머신의 machine-id(%s)가 아니다: %+v", mid, cfg.Servers[0])
	}
	if strings.Contains(out, "machine-id") && strings.Contains(out, "다르다") {
		t.Fatalf("옛 기기를 이어 붙이지 않았다:\n%s", out)
	}

	who := runOK(env, "whoami")
	if !strings.Contains(who, "주체 device") || !strings.Contains(who, "kim") || !strings.Contains(who, mid) {
		t.Fatalf("whoami 가 기기 토큰의 주체를 안 낸다:\n%s", who)
	}
	runOK(env, "beat", "--kind", "tool")
	runOK(env, "note", "--kind", "decision", "--body", "로그인 뒤 같은 세션에서 쓴 판단")
	runOK(env, "finish", "dl-1", "--body", "로그인 뒤 같은 세션에서 끝냈다")
	if got := len(h.judgments(model.JudgmentDecision)); got < 1 {
		t.Fatalf("로그인 뒤 판단이 서버에 없다(%d)", got)
	}

	// 로그인 안 한 다른 기기: 공용 토큰 그대로 통한다.
	other := map[string]string{}
	for k, v := range h.env {
		other[k] = v
	}
	other["FD_STATE_DIR"] = filepath.Join(t.TempDir(), "other-state")
	other["FD_TOKEN"] = shared
	other["CLAUDE_CODE_SESSION_ID"] = "cc-session-of-another-device"
	runOK(other, "open")
	runOK(other, "note", "--kind", "decision", "--body", "로그인 안 한 기기의 판단")

	for _, secret := range []string{st.Token, "fdc_"} {
		if strings.Contains(seen.String(), secret) {
			t.Fatalf("비밀(%s…)이 화면 · 로그에 나왔다", secret[:4])
		}
	}

	runOK(env, "logout")
	if _, ok, _ := LoadToken(cfgPath, DefaultServerName); ok {
		t.Fatal("logout 뒤에도 토큰 파일이 남았다")
	}
	ds, err := h.st.ListDevices(context.Background(), owner.AccountID)
	if err != nil {
		t.Fatal(err)
	}
	revoked := false
	for _, d := range ds {
		if d.ID == mid && !d.RevokedAt.IsZero() {
			revoked = true
		}
	}
	if !revoked {
		t.Fatalf("logout 이 서버에서 기기를 철회하지 않았다: %+v", ds)
	}
}

// TestLoginAndLogoutShareTheCredentialGate 는 fd login · fd logout 이 fd setup 과 같은 자격증명 관문(credentialSwitch)을 지난다는
// 것이다: 지금 자격증명으로 쌓인 아웃박스 줄이 남아 있으면 바꾸지 않고, 서버에는 아무것도 묻지 않는다.
func TestLoginAndLogoutShareTheCredentialGate(t *testing.T) {
	h, env, cfgPath, ob := setupSwitchHarness(t) // 서버는 내려간 채, 줄 1건
	for _, args := range [][]string{{"login"}, {"logout"}} {
		code, out := h.runEnv(env, "", args...)
		if code == 0 || !strings.Contains(out, "자격증명을 바꾸지 않았다") || !strings.Contains(out, "--"+holdOutboxFlag) {
			t.Fatalf("fd %s 가 관문을 안 지났다(%d):\n%s", args[0], code, out)
		}
	}
	if storedTokenOf(cfgPath) != "old-shared-token-before-the-switch" {
		t.Fatal("거절했다면서 토큰 파일을 바꿨다")
	}
	if pend, err := ob.List(); err != nil || len(pend) != 1 {
		t.Fatalf("줄이 사라졌다(%d, %v)", len(pend), err)
	}
}
