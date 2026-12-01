package main

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/kweiza/flightdeck/internal/auth"
	"github.com/kweiza/flightdeck/internal/model"
	"github.com/kweiza/flightdeck/internal/store"
)

// 설정 판 2 · 토큰 파일 · 기기 로그인.

// ── 판 1 을 그대로 읽기 ─────────────────────────────────────────────────────────────

// writeV2 는 판 2 설정을 판정 없이 두 파일로 쓴다(servers.json + config.json 의 url) - 손으로 고친 설정(같은 주소의 두 항목 등)을
// 그대로 놓는 시험용이다. 판정을 지나는 쓰기는 SaveConfig 다.
func writeV2(t *testing.T, path string, cfg Config) {
	t.Helper()
	sf := serversFile{Schema: ConfigSchema, Servers: cfg.Servers, Repos: cfg.Repos}
	buf, err := json.Marshal(sf)
	if err != nil {
		t.Fatal(err)
	}
	writeV1(t, ServersPath(path), string(buf))
	u := cfg.URL
	if u == "" && len(cfg.Servers) > 0 {
		u = cfg.Servers[0].URL
	}
	v1, _ := json.Marshal(configV1{URL: u, Token: cfg.Token})
	writeV1(t, path, string(v1))
}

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

// snapshot 은 디렉토리 아래 모든 파일의 이름 · 바이트다(잠금 파일은 뺀다).
func snapshot(t *testing.T, dir string) string {
	t.Helper()
	var b strings.Builder
	_ = filepath.Walk(dir, func(p string, fi os.FileInfo, err error) error {
		if err != nil || fi.IsDir() || strings.HasSuffix(p, ".lock") {
			return nil
		}
		raw, _ := os.ReadFile(p)
		rel, _ := filepath.Rel(dir, p)
		b.WriteString(rel + "=" + string(raw) + "\n")
		return nil
	})
	return b.String()
}

// TestSetupApplyReplansInsideTheLock 는 fd setup 의 저장이 잠금 안에서 다시 읽고 다시 세운 계획으로 쓴다는 것이다(막음: 잠금 밖에서
// 세운 계획의 설정 · 토큰을 그대로 얹어, 그사이 다른 setup 이 지운 토큰을 되살리거나 관문이 안 잰 자격증명으로 바꿨다). 계획 뒤 그
// 항목의 토큰이 바뀌었으면 아무것도 안 쓰고 거절한다.
func TestSetupApplyReplansInsideTheLock(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.json")
	const u = "https://fd.example.internal:7420"
	saveServer(t, path, u, "")
	cfg, _, _ := LoadConfig(path)
	if p, err := PlanSetupSave(cfg, path, "", "shared-1", false); err != nil || p.Apply(path) != nil {
		t.Fatalf("전제: 토큰 넣기 %v", err)
	}
	// 계획 A: 같은 origin 의 주소 바꾸기(관문은 shared-1 로 잰다).
	cfg, _, _ = LoadConfig(path)
	planA, err := PlanSetupSave(cfg, path, u+"/", "", false)
	if err != nil {
		t.Fatal(err)
	}
	planA.Changed = true // 관문을 지났다고 친다 - 이 시험은 잠금 안의 다시 재기를 본다
	// 그사이 다른 fd setup --clear-token 이 끝났다.
	cfg2, _, _ := LoadConfig(path)
	if p, err := PlanSetupSave(cfg2, path, "", "", true); err != nil || p.Apply(path) != nil {
		t.Fatalf("다른 setup 의 지우기 %v", err)
	}
	before := snapshot(t, dir)
	if err := planA.Apply(path); err == nil || !strings.Contains(err.Error(), "계획한 뒤 설정이 바뀌었다") {
		t.Fatalf("계획 뒤 토큰이 바뀌었는데 거절하지 않았다: %v", err)
	}
	if after := snapshot(t, dir); after != before {
		t.Fatalf("거절했는데 파일이 바뀌었다:\n전 %s\n후 %s", before, after)
	}
	if c, _, _ := LoadConfig(path); c.Token != "" || c.HasStoredToken(path, DefaultServerName) {
		t.Fatalf("지운 토큰이 되살아났다: %+v", c)
	}
	// 계획 뒤 다른 항목이 더해졌다 - 계획이 그대로면 그 항목을 지우지 않고 쓴다.
	cfg, _, _ = LoadConfig(path)
	planB, err := PlanSetupSave(cfg, path, "", "shared-2", false)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := UpdateConfig(path, func(c *Config) error {
		*c = UpsertServer(*c, ServerEntry{Name: "b", URL: "https://b.example.internal:7420"})
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if err := planB.Apply(path); err != nil {
		t.Fatal(err)
	}
	if c, _, _ := LoadConfig(path); len(c.Servers) != 2 || c.Token != "shared-2" {
		t.Fatalf("잠금 밖 계획이 그사이 더한 항목을 덮었다: %+v", c)
	}
}

// TestSetupApplyJudgesBeforeWriting 은 판정(같은 주소의 두 항목)이 거절하면 토큰 파일도 안 바뀐다는 것이다(막음: 토큰 파일을 먼저 쓰고
// 설정 저장에서 거절해, 첫 서버의 토큰 파일이 이미 덮여 있었다).
func TestSetupApplyJudgesBeforeWriting(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.json")
	const urlA, urlB = "https://a.example.internal:7420", "https://b.example.internal:7420"
	saveServer(t, path, urlA, "fdd_token-of-a")
	if _, err := UpdateConfig(path, func(c *Config) error {
		*c = UpsertServer(*c, ServerEntry{Name: "b", URL: urlB})
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	before := snapshot(t, dir)
	cfg, _, _ := LoadConfig(path)
	plan, err := PlanSetupSave(cfg, path, urlB, "shared-x", false)
	if err != nil {
		t.Fatal(err)
	}
	if err := plan.Apply(path); err == nil || !strings.Contains(err.Error(), "같은") {
		t.Fatalf("같은 주소의 두 항목을 거절하지 않았다: %v", err)
	}
	if after := snapshot(t, dir); after != before {
		t.Fatalf("거절했는데 파일이 바뀌었다:\n전 %s\n후 %s", before, after)
	}
}

// TestSetupApplyRollsBackOnAFailedWrite 는 쓰기 도중 실패하면 앞서 쓴 토큰 파일을 되돌린다는 것이다(부분 쓰기 금지). 설정 디렉토리만
// 쓰기 금지로 두어 토큰 파일 뒤의 servers.json 쓰기가 실패하게 한다.
func TestSetupApplyRollsBackOnAFailedWrite(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root 는 디렉토리 권한을 무시한다")
	}
	for _, had := range []bool{true, false} {
		dir := t.TempDir()
		path := filepath.Join(dir, "config.json")
		tok := ""
		if had {
			tok = "shared-old"
		}
		saveServer(t, path, "https://fd.example.internal:7420", tok)
		if err := os.MkdirAll(filepath.Dir(TokenPath(path, DefaultServerName)), 0o700); err != nil {
			t.Fatal(err)
		}
		if _, err := UpdateConfig(path, func(*Config) error { return nil }); err != nil { // 잠금 파일을 미리 만든다
			t.Fatal(err)
		}
		before := snapshot(t, dir)
		cfg, _, _ := LoadConfig(path)
		plan, err := PlanSetupSave(cfg, path, "", "shared-new", false)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(dir, 0o500); err != nil {
			t.Fatal(err)
		}
		err = plan.Apply(path)
		_ = os.Chmod(dir, 0o700)
		if err == nil || !strings.Contains(err.Error(), "되돌렸다") {
			t.Fatalf("쓰기가 실패했는데 되돌렸다고 하지 않는다(토큰 파일 있었음 %v): %v", had, err)
		}
		if after := snapshot(t, dir); after != before {
			t.Fatalf("쓰기 실패 뒤 파일이 바뀌었다(토큰 파일 있었음 %v):\n전 %s\n후 %s", had, before, after)
		}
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
			if _, err := h.st.ApproveDeviceCode(ctx, code, store.AccountActor(account), store.At(time.Now().UTC())); err != nil {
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

// TestReloginReusesTheStoredDeviceID 는 다시 로그인이 저장된 기기 id 를 힌트로 내민다는 것이다(막음: 언제나 이 머신의 machine-id 를
// 내밀어, 첫 로그인에서 서버가 machine-id 를 걷고 새 id 를 냈으면 다시 로그인할 때마다 또 새 행을 받고 옛 행의 토큰이 살아 남았다).
func TestReloginReusesTheStoredDeviceID(t *testing.T) {
	h := newHarnessAuth(t, "shared-token-of-the-transition-deployment")
	env := map[string]string{}
	for k, v := range h.env {
		env[k] = v
	}
	cfgPath, _ := ConfigPath(envOf(env), h.home)
	writeV1(t, cfgPath, `{"url": "`+h.srv.URL+`"}`)
	owner, err := h.st.BootstrapAdmin(context.Background(), "kim", "Kim", "", time.Now().UTC())
	if err != nil {
		t.Fatal(err)
	}
	// 이 머신의 machine-id 행은 철회됐다 - 서버는 그 id 를 걷고 새 id 를 낸다.
	mid, _, _ := MachineID(envOf(env), h.home)
	at := time.Now().UTC().Format("2006-01-02T15:04:05.000000Z")
	if _, err := h.st.DB().Exec(`INSERT INTO machine(id, hostname, first_seen, last_seen, revoked_at) VALUES ($1, 'h', $2, $3, $4)`, mid, at, at, at); err != nil {
		t.Fatal(err)
	}
	login := func() (string, StoredToken) {
		t.Helper()
		code, out, errOut := runLoginApproving(t, h, env, owner.AccountID)
		if code != 0 {
			t.Fatalf("login 실패(%d):\n%s\n%s", code, out, errOut)
		}
		cfg, _, _ := LoadConfig(cfgPath)
		st, _, _ := LoadToken(cfgPath, DefaultServerName)
		return cfg.Servers[0].DeviceID, st
	}
	id1, tok1 := login()
	if id1 == "" || id1 == mid {
		t.Fatalf("전제: 철회된 machine-id 를 걷고 새 id 를 받아야 한다: %q", id1)
	}
	id2, tok2 := login()
	if id2 != id1 || tok2.Token == tok1.Token {
		t.Fatalf("다시 로그인이 저장된 기기 행(%s)을 안 이었다: %s (토큰 갈림 %v)", id1, id2, tok2.Token != tok1.Token)
	}
	if _, err := h.st.DeviceCredential(context.Background(), auth.Hash(tok1.Token)); err == nil {
		t.Fatal("다시 로그인한 뒤에도 옛 토큰이 통한다")
	}
	var rows int
	if err := h.st.DB().QueryRow(`SELECT count(*) FROM machine WHERE token_hash IS NOT NULL`).Scan(&rows); err != nil || rows != 1 {
		t.Fatalf("토큰 달린 기기 행 %d 개(하나여야 한다), %v", rows, err)
	}
}

// TestLoginKeepsTheNewTokenWhenTheConfigWriteFails 는 고침 3 의 3 이다(막음: 교환으로 서버가 그 기기 행의 토큰을 갈아 끼운 뒤 servers.json
// 쓰기가 실패하면 토큰 파일까지 되돌려, 로컬에는 무효인 옛 토큰만 남고 다시 로그인은 그 행의 소유를 증명하지 못해 새 행을 받았다).
// 새 토큰은 토큰 파일에 먼저 쓰고 되돌리지 않는다 - 설정만 못 고친 것을 말하고, 고친 뒤 다시 로그인하면 같은 행을 이어 받는다.
func TestLoginKeepsTheNewTokenWhenTheConfigWriteFails(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root 는 디렉토리 권한을 무시한다")
	}
	const shared = "shared-token-of-the-transition-deployment"
	h := newHarnessAuth(t, shared)
	env := map[string]string{}
	for k, v := range h.env {
		env[k] = v
	}
	cfgPath, _ := ConfigPath(envOf(env), h.home)
	writeV1(t, cfgPath, `{"url": "`+h.srv.URL+`", "token": "`+shared+`"}`)
	if err := os.MkdirAll(filepath.Dir(TokenPath(cfgPath, DefaultServerName)), 0o700); err != nil {
		t.Fatal(err)
	}
	if _, err := UpdateConfig(cfgPath, func(*Config) error { return nil }); err != nil { // 잠금 파일 · servers.json 을 미리 만든다
		t.Fatal(err)
	}
	owner, err := h.st.BootstrapAdmin(context.Background(), "kim", "Kim", "", time.Now().UTC())
	if err != nil {
		t.Fatal(err)
	}
	// 이 머신의 machine-id 행을 철회해 둔다(로그인 → 로그아웃) - 다음 로그인이 machine-id 가 아닌 새 id 를 받아, 다시 로그인이 그 id 를
	// 설정이 아니라 토큰 파일에서 읽어야 하는 갈래를 세운다.
	if code, o, e := runLoginApproving(t, h, env, owner.AccountID); code != 0 {
		t.Fatalf("첫 login 실패(%d):\n%s\n%s", code, o, e)
	}
	if w := runWho(t, env); !strings.Contains(w, "주체 device") {
		t.Fatalf("전제: 첫 로그인이 안 통한다:\n%s", w)
	}
	{
		var o, e bytes.Buffer
		if code := run([]string{"logout"}, envOf(env), strings.NewReader(""), &o, &e); code != 0 {
			t.Fatalf("logout 실패(%d):\n%s\n%s", code, o.String(), e.String())
		}
	}
	mid, _, _ := MachineID(envOf(env), h.home)
	dir := filepath.Dir(cfgPath)
	// 승인하는 순간(교환 전) 설정 디렉토리만 쓰기 금지로 둔다 - tokens/ 는 쓸 수 있고, servers.json 의 임시 파일은 못 만든다.
	var out, errb syncBuffer
	approved := false
	old := loginSleep
	loginSleep = func(ctx context.Context, d time.Duration) error {
		if !approved {
			if _, err := h.st.ApproveDeviceCode(ctx, userCodeRE.FindString(out.String()), store.AccountActor(owner.AccountID), store.At(time.Now().UTC())); err != nil {
				t.Fatalf("승인 실패: %v", err)
			}
			if err := os.Chmod(dir, 0o500); err != nil {
				t.Fatal(err)
			}
			approved = true
		}
		return nil
	}
	t.Cleanup(func() { loginSleep = old; _ = os.Chmod(dir, 0o700) })
	code := run([]string{"login"}, envOf(env), strings.NewReader(""), &out, &errb)
	loginSleep = old
	_ = os.Chmod(dir, 0o700)
	if code == 0 {
		t.Fatalf("설정을 못 썼는데 로그인이 성공했다고 한다:\n%s", out.String())
	}
	st, ok, _ := LoadToken(cfgPath, DefaultServerName)
	if !ok || !strings.HasPrefix(st.Token, "fdd_") || st.DeviceID == "" {
		t.Fatalf("교환으로 받은 새 토큰을 버렸다 - 서버는 이미 갈았다: %+v\n%s", st, out.String())
	}
	if st.DeviceID == mid {
		t.Fatalf("전제: 철회된 machine-id 행(%s)을 다시 받았다", mid)
	}
	if cfg, _, _ := LoadConfig(cfgPath); cfg.Servers[0].DeviceID == st.DeviceID {
		t.Fatalf("전제: 설정을 못 썼다는데 설정에 새 기기 id 가 있다")
	}
	for _, want := range []string{"저장했다", "설정은 못 고쳤다", "fd login"} {
		if !strings.Contains(out.String(), want) {
			t.Errorf("안내가 %q 를 안 말한다:\n%s", want, out.String())
		}
	}
	if strings.Contains(out.String()+errb.String(), st.Token) {
		t.Fatal("토큰 원값이 화면에 나왔다")
	}
	if who := runWho(t, env); !strings.Contains(who, "주체 device") || !strings.Contains(who, st.DeviceID) {
		t.Fatalf("저장된 새 토큰이 통하지 않는다:\n%s", who)
	}

	// 까닭을 고친 뒤 다시 로그인: 새 토큰을 소유 증명으로 내밀어 같은 행을 잇는다.
	code, out2, errOut := runLoginApproving(t, h, env, owner.AccountID)
	if code != 0 {
		t.Fatalf("다시 login 실패(%d):\n%s\n%s", code, out2, errOut)
	}
	st2, _, _ := LoadToken(cfgPath, DefaultServerName)
	cfg, _, _ := LoadConfig(cfgPath)
	if st2.DeviceID != st.DeviceID || cfg.Servers[0].DeviceID != st.DeviceID || st2.Token == st.Token {
		t.Fatalf("다시 로그인이 같은 기기 행(%s)을 안 이었다: 토큰 파일 %s · 설정 %s\n%s", st.DeviceID, st2.DeviceID, cfg.Servers[0].DeviceID, out2)
	}
	ds, err := h.st.ListDevices(context.Background(), owner.AccountID)
	if err != nil {
		t.Fatal(err)
	}
	live := 0
	for _, d := range ds {
		if d.RevokedAt.IsZero() {
			live++
		}
	}
	if len(ds) != 2 || live != 1 {
		t.Fatalf("기기 행이 %d개(살아 있는 것 %d)다 - 다시 로그인이 새 행을 받았다(철회된 machine-id 행 하나 · 이어 받은 행 하나여야 한다): %+v", len(ds), live, ds)
	}
}

// runWho 는 fd whoami 의 화면이다.
func runWho(t *testing.T, env map[string]string) string {
	t.Helper()
	var out, errb bytes.Buffer
	run([]string{"whoami"}, envOf(env), strings.NewReader(""), &out, &errb)
	return out.String() + errb.String()
}
