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

// ── 판 1 을 그대로 읽기 ─────────────────────────────────────────────────────────────

func writeV1(t *testing.T, path, body string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatal(err)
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
	if i, _, _ := cfg.SelectServer("/r/one/.git/"); i != 1 {
		t.Fatalf("묶인 저장소가 서버 b 로 안 간다: %d", i)
	}
	if i, _, _ := cfg.SelectServer("/r/two/.git"); i != 0 {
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
	if raw, _ := os.ReadFile(cfgPath); !strings.Contains(string(raw), shared) || strings.Contains(string(raw), "schema") {
		t.Fatalf("읽기만 했는데 판 1 설정이 바뀌었다:\n%s", raw)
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

	// 다시 로그인: 이 머신이 지금 기기 토큰을 소유 증명으로 내밀어 같은 기기 행을 잇는다(토큰은 갈린다).
	code, out, errOut = runLoginApproving(t, h, env, owner.AccountID)
	seen.WriteString(out + errOut)
	if code != 0 {
		t.Fatalf("다시 login 실패(%d):\n%s\n%s", code, out, errOut)
	}
	st2, _, _ := LoadToken(cfgPath, DefaultServerName)
	if cfg, _, _ := LoadConfig(cfgPath); cfg.Servers[0].DeviceID != mid || st2.Token == st.Token {
		t.Fatalf("다시 로그인이 같은 기기 행을 안 이었다(기기 %s, 토큰 갈림 %v):\n%s", cfg.Servers[0].DeviceID, st2.Token != st.Token, out)
	}
	runOK(env, "note", "--kind", "decision", "--body", "다시 로그인 뒤 같은 세션에서 쓴 판단")
	st = st2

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
