package main

import (
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// 셋업 판정 — **전부 순수 함수다.** 관측(OS·go 버전·docker·healthz)은 부수효과 있는 자리에서
// 하고, 판정은 그 값만 본다. 그래야 조합 전체를 표로 돌 수 있다.

// ── 역할은 저장하지 않고 파생한다 ───────────────────────────────────────────
//
// ★ URL 이 루프백이면 이 머신이 서버다 — 루프백은 그것 말고 다른 뜻이 될 수 없다.
// 역할을 파일에 저장하면 **의도와 현실이 갈린다**(저장해 둔 "서버"인데 주소는 원격인 상태).
// 이 레포의 규율이 "파생 가능한 값에 파라미터를 두면 틀린 값이 들어온다"이다.

func TestDetectRoleReadsTheURLNotAStoredFlag(t *testing.T) {
	cases := []struct {
		url  string
		want Role
	}{
		{"http://127.0.0.1:7420", RoleServer},
		{"http://localhost:7420", RoleServer},
		{"http://[::1]:7420", RoleServer},
		{"http://127.0.0.1", RoleServer},
		// 0.0.0.0 은 "전 인터페이스로 듣는다"라 클라이언트 목적지로는 성립하지 않는다.
		// 이 머신이 서버라는 뜻으로 읽는 것이 유일하게 말이 된다.
		{"http://0.0.0.0:7420", RoleServer},
		{"http://10.0.0.5:7420", RoleClient},
		{"http://fd.internal:7420", RoleClient},
		{"https://fd.example.com", RoleClient},
		// 못 읽는 주소를 서버로 접으면 "이 머신에 서버를 세워라"라는 틀린 처방이 나간다.
		{"", RoleUnknown},
		{"::::", RoleUnknown},
	}
	for _, c := range cases {
		if got := DetectRole(c.url); got != c.want {
			t.Errorf("DetectRole(%q) = %v — %v 여야 한다", c.url, got, c.want)
		}
	}
}

// ── Go 버전 — 이번 조사에서 찾은 함정 ───────────────────────────────────────
//
// ★ **존재 검사로는 부족하다.** go.mod 가 1.25 를 요구하는데 Ubuntu apt 의 후보는 1.22 다
// (실측: `apt-cache policy golang-go` → 2:1.22~2build1). 그래서 "go 가 있다"만 보고 진행하면
// 설치는 성공하고 **빌드가 깨진다** — 사용자는 원인을 모른 채 실패를 본다.
func TestGoVersionOKRejectsWhatCannotBuild(t *testing.T) {
	cases := []struct {
		out  string // `go version` 의 출력 그대로
		want bool
	}{
		{"go version go1.26.5 linux/amd64", true},
		{"go version go1.25.0 darwin/arm64", true},
		{"go version go1.25 linux/amd64", true},
		// ↓ Ubuntu apt 가 주는 것. 이것을 통과시키면 빌드가 깨진다.
		{"go version go1.22.2 linux/amd64", false},
		{"go version go1.24.9 linux/amd64", false},
		{"go version go1.9 linux/amd64", false},
		{"", false},
		{"command not found", false},
	}
	for _, c := range cases {
		ok, why := GoVersionOK(c.out)
		if ok != c.want {
			t.Errorf("GoVersionOK(%q) = %v — %v 여야 한다 (사유: %s)", c.out, ok, c.want, why)
		}
		if strings.TrimSpace(why) == "" {
			t.Errorf("GoVersionOK(%q) 가 사유를 안 냈다 — 무엇이 부족한지 말해야 고칠 수 있다", c.out)
		}
	}
	// 거절 사유는 **필요한 버전을 말해야** 한다. "안 된다"만으로는 무엇을 설치할지 모른다.
	if _, why := GoVersionOK("go version go1.22.2 linux/amd64"); !strings.Contains(why, MinGoVersion) {
		t.Errorf("거절 사유가 필요한 버전(%s)을 안 말한다: %q", MinGoVersion, why)
	}
}

// ── 계획 ────────────────────────────────────────────────────────────────────

func state(mut func(*SetupState)) SetupState {
	s := SetupState{
		OS: "linux", Distro: "ubuntu",
		GoOutput:  "go version go1.26.5 linux/amd64",
		Docker:    true,
		Endpoint:  Endpoint{URL: DefaultURL, URLSource: "기본값"},
		Reachable: true,
	}
	if mut != nil {
		mut(&s)
	}
	return s
}

// Windows 는 **정직하게 거절한다.** 셋업 성공을 흉내내면 사용자는 훅·MCP 가 왜 안 뜨는지
// 영영 모른다 — 진입점 bin/fd 가 bash 라 Git Bash 없는 Windows 에서는 PowerShell 이 받는다.
func TestPlanRefusesWindowsInsteadOfPretending(t *testing.T) {
	p := PlanSetup(state(func(s *SetupState) { s.OS = "windows"; s.Distro = "" }))
	if !p.Refused {
		t.Fatal("Windows 에서 계획이 거절하지 않았다 — 셋업 성공을 흉내내면 안 된다")
	}
	txt := RenderSetupPlan(p)
	for _, want := range []string{"Windows", "WSL"} {
		if !strings.Contains(txt, want) {
			t.Errorf("거절 문구에 %q 가 없다 — 무엇을 하면 되는지 알 수 없다:\n%s", want, txt)
		}
	}
	if len(p.Steps) != 0 {
		t.Errorf("거절했는데 할 일을 %d개 냈다 — 따라 하면 안 되는 절차다", len(p.Steps))
	}
}

// Go 가 낮으면 **apt 가 아니라 snap** 을 낸다. 이것이 이 시험의 존재 이유다.
func TestPlanOnUbuntuAvoidsTheTooOldAptPackage(t *testing.T) {
	p := PlanSetup(state(func(s *SetupState) {
		s.GoOutput = "go version go1.22.2 linux/amd64"
	}))
	txt := RenderSetupPlan(p)
	if !strings.Contains(txt, "snap install go") {
		t.Errorf("Ubuntu 에서 Go 설치 명령이 snap 이 아니다:\n%s", txt)
	}
	if strings.Contains(txt, "apt-get install -y golang") || strings.Contains(txt, "apt install golang") {
		t.Errorf("apt 의 golang 을 제안했다 — 그 후보는 %s 미만이라 빌드가 깨진다:\n%s", MinGoVersion, txt)
	}
	// 지금 버전이 무엇인지도 말해야 한다 — "낮다"만으로는 사용자가 확인할 수 없다.
	if !strings.Contains(txt, "1.22.2") {
		t.Errorf("지금 설치된 버전을 안 말한다:\n%s", txt)
	}
}

func TestPlanOnMacUsesHomebrew(t *testing.T) {
	p := PlanSetup(state(func(s *SetupState) {
		s.OS, s.Distro = "darwin", ""
		s.GoOutput = ""
	}))
	if txt := RenderSetupPlan(p); !strings.Contains(txt, "brew install go") {
		t.Errorf("macOS 에서 brew 를 안 쓴다:\n%s", txt)
	}
}

// 이미 다 갖춰졌으면 **할 일이 없다고 말한다.** 없는 일을 만들어 내면 신뢰가 깨진다.
func TestPlanSaysNothingToDoWhenAlreadySet(t *testing.T) {
	p := PlanSetup(state(nil))
	if !p.Ready {
		t.Fatalf("전부 갖춰졌는데 Ready 가 아니다: %+v", p)
	}
	if len(p.Steps) != 0 {
		t.Errorf("할 일이 없어야 하는데 %d개다: %v", len(p.Steps), p.Steps)
	}
}

// 역할과 도달성은 **따로** 낸다 — "서버로 설정됐다"와 "서버가 떠 있다"는 다른 사실이고,
// 뭉개면 설정 문제와 기동 문제를 구분할 수 없다.
func TestPlanSeparatesRoleFromReachability(t *testing.T) {
	p := PlanSetup(state(func(s *SetupState) { s.Reachable = false }))
	if p.Role != RoleServer {
		t.Errorf("역할이 %v 다 — 루프백이면 서버여야 한다(도달 못 해도)", p.Role)
	}
	if p.Ready {
		t.Error("서버에 못 닿는데 Ready 다")
	}
	txt := RenderSetupPlan(p)
	if !strings.Contains(txt, "서버") {
		t.Errorf("역할을 안 말한다:\n%s", txt)
	}
	// 서버를 띄우는 길 둘을 **구분해서** 내야 한다 — 레포에 상시 실행의 정식 방법이 없다.
	if !strings.Contains(txt, "docker compose") {
		t.Errorf("지원되는 상시 실행 경로(docker compose)를 안 낸다:\n%s", txt)
	}
}

// 원격을 가리키는데 못 닿으면 **서버를 세우라고 하면 안 된다** — 주소가 틀렸거나 저쪽이 죽은 것이다.
func TestPlanDoesNotTellClientsToStartAServer(t *testing.T) {
	p := PlanSetup(state(func(s *SetupState) {
		s.Endpoint = Endpoint{URL: "http://10.0.0.5:7420", URLSource: "config.json"}
		s.Reachable = false
	}))
	if p.Role != RoleClient {
		t.Fatalf("역할이 %v 다 — 원격 주소면 클라이언트여야 한다", p.Role)
	}
	txt := RenderSetupPlan(p)
	if strings.Contains(txt, "docker compose up") {
		t.Errorf("클라이언트에게 서버를 띄우라고 한다 — 주소가 틀렸거나 저쪽이 죽은 것이다:\n%s", txt)
	}
	if !strings.Contains(txt, "10.0.0.5") {
		t.Errorf("어느 주소에 못 닿았는지 안 말한다:\n%s", txt)
	}
}

// 출처를 항상 낸다 — "왜 저 주소인가"에 답할 자리다.
func TestRenderAlwaysNamesWhereTheAddressCameFrom(t *testing.T) {
	txt := RenderSetupPlan(PlanSetup(state(func(s *SetupState) {
		s.Endpoint = Endpoint{URL: "http://10.0.0.5:7420", URLSource: "FD_URL 환경변수"}
	})))
	if !strings.Contains(txt, "FD_URL 환경변수") {
		t.Errorf("주소의 출처를 안 찍는다:\n%s", txt)
	}
}

// 설정 경고(깨진 파일·넓은 권한)는 계획에도 실려야 한다 — 조용히 사라지면 안 된다.
func TestPlanCarriesTheConfigWarning(t *testing.T) {
	txt := RenderSetupPlan(PlanSetup(state(func(s *SetupState) {
		s.Endpoint.Warn = "설정 파일 권한이 0644 다"
	})))
	if !strings.Contains(txt, "0644") {
		t.Errorf("설정 경고가 계획에서 사라졌다:\n%s", txt)
	}
}

// 서버 기동 명령은 **compose.yaml 이 있는 자리에서** 돈다.
//
// ★ 이 시험이 없어서 난 일: 안내가 `cd plugins/flightdeck && docker compose up -d` 였다 —
// 개발 저장소의 루트에서만 맞는 경로다. /fd-setup 스킬은 이 명령을 승인받아 **세션의 작업
// 디렉토리에서** 그대로 돌리므로, 플러그인 설치본에서는 compose 파일을 못 찾고 실패했다.
// 저장소 분리(2026-09-24) 뒤에는 `docker compose up -d` 만 남아 같은 결함이 모양만 바꿨다.
func TestServerStartRunsWhereTheComposeFileIs(t *testing.T) {
	root := "/opt/fd plugin/0.39.0" // 공백 — 인용이 빠지면 cd 가 둘로 갈린다
	p := PlanSetup(state(func(s *SetupState) { s.Reachable = false; s.PluginRoot = root }))
	var start *SetupStep
	for i := range p.Steps {
		if strings.Contains(p.Steps[i].Command, "docker compose up -d") {
			start = &p.Steps[i]
		}
	}
	if start == nil {
		t.Fatalf("서버가 안 닿는데 compose 기동 단계가 없다: %+v", p.Steps)
	}
	for _, want := range []string{"cd '" + root + "' && ", "FD_UID=$(id -u)", "FD_GID=$(id -g)", "docker compose up -d"} {
		if !strings.Contains(start.Command, want) {
			t.Errorf("기동 명령에 %q 가 없다: %s", want, start.Command)
		}
	}

	// 자리를 모르면 지어내지 않는다 — 어디서 돌려야 하는지를 말로 남긴다.
	p = PlanSetup(state(func(s *SetupState) { s.Reachable = false }))
	for _, st := range p.Steps {
		if strings.Contains(st.Command, "docker compose up -d") {
			if strings.Contains(st.Command, "cd ") {
				t.Errorf("플러그인 자리를 모르는데 cd 를 지어냈다: %s", st.Command)
			}
			if !strings.Contains(st.What, "compose.yaml") {
				t.Errorf("자리를 모를 때 어디서 돌려야 하는지 안 말한다: %s", st.What)
			}
		}
	}
}

// composeRoot 는 런처가 넘긴 FD_PLUGIN_ROOT 에 **compose.yaml 이 실제로 있을 때만** 그 자리를 낸다.
func TestComposeRootNeedsTheComposeFile(t *testing.T) {
	with := t.TempDir()
	if err := os.WriteFile(filepath.Join(with, "compose.yaml"), []byte("services: {}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	without := t.TempDir()
	for _, c := range []struct {
		name string
		env  map[string]string
		want string
	}{
		{"compose.yaml 이 있다", map[string]string{"FD_PLUGIN_ROOT": with}, with},
		{"compose.yaml 이 없다", map[string]string{"FD_PLUGIN_ROOT": without}, ""},
		{"변수가 없다", map[string]string{}, ""},
		{"빈 값", map[string]string{"FD_PLUGIN_ROOT": "  "}, ""},
	} {
		if got := composeRoot(envOf(c.env)); got != c.want {
			t.Errorf("%s: composeRoot = %q, 기대 %q", c.name, got, c.want)
		}
	}
}

// 런처는 자기가 빌드한 플러그인 트리를 바이너리에 알린다 — 그래야 fd setup 이 compose 자리를 안다.
func TestLauncherExportsThePluginRoot(t *testing.T) {
	raw, err := os.ReadFile(filepath.Join(pluginRoot(t), "bin", "fd"))
	if err != nil {
		t.Fatalf("bin/fd 를 못 읽었다: %v", err)
	}
	s := string(raw)
	exp := strings.Index(s, `export FD_PLUGIN_ROOT="$plugin_root"`)
	ex := strings.LastIndex(s, `exec "$bin" "$@"`)
	if exp < 0 || ex < 0 || exp > ex {
		t.Fatalf("bin/fd 가 exec 전에 FD_PLUGIN_ROOT 를 내보내지 않는다(export@%d exec@%d)", exp, ex)
	}
}

// TestServerStartCarriesTheServerToken 은 고침 3 의 1 의 안내 쪽이다: 서버는 루프백 밖 무토큰 transition 기동을 거절하므로, 사슬 밖의
// 기동 길(fd setup 의 기동 단계 · README 빠른 시작 두 판)이 같은 토큰 파일 한 마디(serverTokenEnsure · serverTokenEnv)로 토큰을 싣고
// 띄워야 한다. 이 머신의 세션도 같은 파일에서 받는다.
func TestServerStartCarriesTheServerToken(t *testing.T) {
	p := PlanSetup(state(func(s *SetupState) { s.Reachable = false; s.PluginRoot = "/opt/fd" }))
	var start, client string
	for _, st := range p.Steps {
		switch {
		case strings.Contains(st.Command, " up -d"):
			start = st.Command
		case strings.HasPrefix(st.Command, "fd setup --token"):
			client = st.Command
		}
	}
	if !strings.Contains(start, serverTokenEnsure+" && "+serverTokenEnv+" ") {
		t.Errorf("fd setup 의 기동이 서버 토큰을 안 싣는다: %s", start)
	}
	// 토큰은 파일 이름으로 넘긴다 - `--token "$(cat …)"` 은 셸이 펼친 뒤 argv(ps · 셸 이력)에 값이 실린다.
	if client != "fd setup --token-file "+serverTokenFile {
		t.Errorf("이 머신의 세션에 같은 토큰을 파일로 넣는 단계가 없다: %+v", p.Steps)
	}
	// 도커 없는 임시 기동은 루프백에 묶는다 - 토큰 없이 뜰 수 있는 자리다.
	p = PlanSetup(state(func(s *SetupState) { s.Reachable = false; s.Docker = false }))
	for _, st := range p.Steps {
		if strings.Contains(st.Command, "fd serve") && !strings.Contains(st.Command, "--addr 127.0.0.1:") {
			t.Errorf("도커 없는 기동이 루프백 밖에 묶는다(토큰 없이는 거절된다): %s", st.Command)
		}
	}
	root := pluginRoot(t)
	for _, f := range []string{"README.ko.md", "README.md"} {
		raw, err := os.ReadFile(filepath.Join(root, f))
		if err != nil {
			t.Fatal(err)
		}
		// 빠른 시작은 선택 파일을 켠 뒤 fdc 로 띄운다(원장이 Postgres 다 - 준비 1-5 뒤). 토큰은 서버 토큰 파일 한 마디로 싣는다.
		if !strings.Contains(string(raw), "cd flightdeck\n"+serverTokenEnsure+"\n") || !strings.Contains(string(raw), "\n  "+serverTokenEnv+" fdc up -d --build\ncurl -s localhost:7420/healthz\n") {
			t.Errorf("%s 의 빠른 시작이 서버 토큰 파일 한 마디로 토큰을 싣고 띄우지 않는다", f)
		}
	}
}

// TestServerTokenEnsureMakesOnePrivateTokenAndKeepsIt 는 그 한 마디를 실제 셸로 돌린다: 없으면 0600 파일(디렉토리 0700)에 빈 값이
// 아닌 토큰을 만들고, 다시 돌면 그대로 두며, 값을 출력하지 않는다.
func TestServerTokenEnsureMakesOnePrivateTokenAndKeepsIt(t *testing.T) {
	if _, err := exec.LookPath("openssl"); err != nil {
		t.Skip("openssl 이 없다")
	}
	home := t.TempDir()
	run := func() string {
		cmd := exec.Command("sh", "-c", serverTokenEnsure+` && printf '%s' "$(cat `+serverTokenFile+`)" | wc -c`)
		cmd.Env = append(os.Environ(), "HOME="+home)
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("한 마디가 실패했다: %v %s", err, out)
		}
		return strings.TrimSpace(string(out))
	}
	if n := run(); n != "64" {
		t.Fatalf("토큰 길이가 %s 다(64 hex 여야 한다)", n)
	}
	path := filepath.Join(home, ".flightdeck", "token")
	first, _ := os.ReadFile(path)
	if fi, err := os.Stat(path); err != nil || fi.Mode().Perm() != 0o600 {
		t.Fatalf("토큰 파일 권한이 0600 이 아니다: %v %v", fi, err)
	}
	if fi, err := os.Stat(filepath.Dir(path)); err != nil || fi.Mode().Perm() != 0o700 {
		t.Fatalf("토큰 디렉토리 권한이 0700 이 아니다: %v %v", fi, err)
	}
	run()
	if again, _ := os.ReadFile(path); string(again) != string(first) {
		t.Fatal("다시 돌았더니 있던 토큰을 바꿨다 - 붙은 세션이 전부 401 이다")
	}
	cmd := exec.Command("sh", "-c", serverTokenEnsure)
	cmd.Env = append(os.Environ(), "HOME="+home)
	if out, _ := cmd.CombinedOutput(); len(out) != 0 {
		t.Fatalf("한 마디가 무언가를 출력했다(값이 샐 수 있다): %q", out)
	}
}

// tokenInput 은 플래그를 값이 있을 때만 적은 것으로 치는 입력이다(앞 판 시험 표의 뜻 그대로). stdin 은 터미널이 아니다.
func tokenInput(flag, file string, clear bool, stdin io.Reader, read func(string) ([]byte, error)) setupTokenInput {
	return setupTokenInput{Flag: flag, FlagGiven: flag != "", File: file, FileGiven: file != "", Clear: clear, Stdin: stdin,
		IsTerminal: func(io.Reader) bool { return false }, ReadFile: read}
}

// TestResolveSetupTokenKeepsTheValueOffArgv 는 fd setup 이 토큰을 argv 밖에서 받는 두 길(--token-file · --token -)이다(막음: 기동
// 안내가 `fd setup --token "$(cat ~/.flightdeck/token)"` 이라 펼친 값이 ps 에 보였다). 겹마다 따로 잰다: 파일 · stdin 을 읽고 끝
// 줄바꿈을 다듬는다 · 둘을 함께 주거나 --clear-token 과 섞으면 거절 · 비었거나 여러 줄 · 너무 길면 거절 · 오류에 값을 안 싣는다 ·
// 옛 --token <값> 은 그대로다.
func TestResolveSetupTokenKeepsTheValueOffArgv(t *testing.T) {
	const secret = "tok-0123456789abcdef"
	files := map[string]string{"/t": secret + "\n", "/crlf": secret + "\r\n", "/empty": "", "/blank": " \n\t",
		"/two": secret + "\nsecond-line\n", "/big": strings.Repeat("a", maxTokenBytes+1)}
	read := func(f string) ([]byte, error) {
		v, ok := files[f]
		if !ok {
			return nil, fmt.Errorf("open %s: no such file", f)
		}
		return []byte(v), nil
	}
	ok := []struct {
		flag, file string
		stdin      io.Reader
		want       string
	}{
		{"", "/t", nil, secret},
		{"", " /crlf ", nil, secret},
		{"-", "", strings.NewReader(secret + "\n"), secret},
		{"legacy-value", "", nil, "legacy-value"}, // 호환
		{"", "", nil, ""},                         // 아무것도 안 줬다 - 보고 갈래
	}
	for _, c := range ok {
		got, err := resolveSetupToken(tokenInput(c.flag, c.file, false, c.stdin, read))
		if err != nil || got != c.want {
			t.Errorf("flag=%q file=%q: %q %v, 기대 %q", c.flag, c.file, got, err, c.want)
		}
	}
	bad := []struct {
		flag, file string
		clear      bool
		stdin      io.Reader
		want       string
	}{
		{"x", "/t", false, nil, "함께"},
		{"-", "/t", false, strings.NewReader(secret), "함께"},
		{"", "/t", true, nil, "--clear-token"},
		{"-", "", true, strings.NewReader(secret), "--clear-token"},
		{"x", "", true, nil, "--clear-token"},
		{"", "/empty", false, nil, "비었다"},
		{"", "/blank", false, nil, "비었다"},
		{"-", "", false, strings.NewReader(""), "비었다"},
		{"-", "", false, nil, "표준 입력이 없다"},
		{"", "/two", false, nil, "줄이 여럿"},
		{"", "/big", false, nil, "너무 길다"},
		{"-", "", false, strings.NewReader(strings.Repeat("b", maxTokenBytes+1)), "너무 길다"},
		{"", "/missing", false, nil, "--token-file"},
	}
	for _, c := range bad {
		got, err := resolveSetupToken(tokenInput(c.flag, c.file, c.clear, c.stdin, read))
		if err == nil {
			t.Errorf("flag=%q file=%q clear=%v: 통과했다(%q)", c.flag, c.file, c.clear, got)
			continue
		}
		if !strings.Contains(err.Error(), c.want) {
			t.Errorf("flag=%q file=%q: 오류가 %q 를 안 말한다: %v", c.flag, c.file, c.want, err)
		}
		if strings.Contains(err.Error(), secret) || strings.Contains(err.Error(), "second-line") {
			t.Errorf("flag=%q file=%q: 오류에 토큰 값이 실렸다: %v", c.flag, c.file, err)
		}
	}
}

// TestServerStartTellsHowToGetAnAssignee 는 새 원장의 사람 차례 409(no_assignee_account)를 서버 기동 안내 두 자리(fd setup 의 기동
// 단계 · README 빠른 시작)가 미리 알리는지 본다. 계정이 없는 새 원장에서 FD_OWNER 가 처음 거절될 때 그 길을 찾을 자리가 없었다.
func TestServerStartTellsHowToGetAnAssignee(t *testing.T) {
	p := PlanSetup(state(func(s *SetupState) { s.Reachable = false; s.PluginRoot = "/opt/fd" }))
	found := false
	for _, st := range p.Steps {
		if strings.Contains(st.Command, " up -d") {
			found = strings.Contains(st.Why, noAssigneeHint)
		}
	}
	if !found {
		t.Errorf("fd setup 의 서버 기동 단계가 계정 없는 원장의 사람 차례 거절을 안 알린다: %+v", p.Steps)
	}
	root := pluginRoot(t)
	for _, f := range []string{"README.ko.md", "README.md"} {
		raw, err := os.ReadFile(filepath.Join(root, f))
		if err != nil {
			t.Fatal(err)
		}
		quick := string(raw)
		if i := strings.Index(quick, "cd flightdeck\n"); i >= 0 {
			quick = quick[i:]
		}
		if j := strings.Index(quick, "\n## "); j >= 0 {
			quick = quick[:j]
		}
		if !strings.Contains(quick, "no_assignee_account") || !strings.Contains(quick, "fd admin bootstrap --login") {
			t.Errorf("%s 의 빠른 시작에 계정 없는 원장의 사람 차례 409 안내(no_assignee_account · fd admin bootstrap --login)가 없다", f)
		}
	}
}
