package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/kweiza/flightdeck/internal/auth"
)

// newDeviceToken 은 기기 토큰 꼴의 새 값이다.
func newDeviceToken(t *testing.T) string {
	t.Helper()
	v, err := auth.NewToken(auth.DeviceToken)
	if err != nil {
		t.Fatal(err)
	}
	return v
}

// saveDeviceLogin 은 fd login 이 남기는 꼴(설정의 서버 항목 + 그 이름의 토큰 파일, 공용 칸은 그대로)을 만든다.
func saveDeviceLogin(t *testing.T, path, url, origin, token string) {
	t.Helper()
	if err := SaveConfig(path, Config{Servers: []ServerEntry{{Name: DefaultServerName, URL: url}}}); err != nil {
		t.Fatal(err)
	}
	base, _ := TokenBase(url) // origin 이 url 과 다르면 그 출처에서 받은 토큰이다(같은 기준 경로)
	if err := SaveToken(path, DefaultServerName, StoredToken{Origin: origin, Base: base, Token: token, DeviceID: "dev-1"}); err != nil {
		t.Fatal(err)
	}
}

// TestSetupTokenRefusesToTouchADeviceToken 은 fd setup --token 이 기기 토큰을 공용 칸(config.json)에 쓰지 않고 기기 토큰 파일을 덮지
// 않는다는 것이다(결정 D1 - 덮으면 서버에서 철회되지 않은 기기 토큰을 잃는다). 두 겹(값이 기기 토큰 · 파일이 기기 토큰)을 따로 재고,
// 거절이면 두 파일(config.json · tokens/<이름>)의 바이트가 그대로다.
func TestSetupTokenRefusesToTouchADeviceToken(t *testing.T) {
	const u = "https://fd.example.internal:7420"
	origin, _ := OriginOf(u)
	dev := newDeviceToken(t)

	cases := []struct {
		name  string
		setup func(t *testing.T, path string)
		token string
		want  string
	}{
		// 겹 1: 값이 기기 토큰 - 빈 설정이어도 공용 칸에 안 쓴다(파일 겹은 여기서 안 걸린다).
		{"빈 설정에 기기 토큰", func(t *testing.T, path string) {}, dev, "기기 토큰을 줬다"},
		{"주소만 있는 설정에 기기 토큰", func(t *testing.T, path string) { saveServer(t, path, u, "") }, dev, "기기 토큰을 줬다"},
		// 겹 2: 파일이 기기 토큰 - 공용 토큰으로 덮지 않는다(값 겹은 여기서 안 걸린다).
		{"기기 토큰 파일을 공용 토큰으로", func(t *testing.T, path string) { saveDeviceLogin(t, path, u, origin, dev) }, "shared-x", "기기 토큰(fd login)이 있다"},
		// origin 과 무관하다 - 덮는 것은 파일 이름(서버 이름)이다.
		{"다른 origin 의 기기 토큰 파일", func(t *testing.T, path string) {
			saveDeviceLogin(t, path, u, "https://other.example.internal:7420", dev)
		}, "shared-x", "기기 토큰(fd login)이 있다"},
		// 같은 기기 토큰을 다시 줘도 공용 칸에 안 쓴다.
		{"같은 기기 토큰 다시", func(t *testing.T, path string) { saveDeviceLogin(t, path, u, origin, dev) }, dev, "기기 토큰"},
		// 못 읽은 토큰 파일은 안을 모르는 채 덮지 않는다.
		{"깨진 토큰 파일", func(t *testing.T, path string) {
			saveServer(t, path, u, "")
			if err := os.MkdirAll(filepath.Dir(TokenPath(path, DefaultServerName)), 0o700); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(TokenPath(path, DefaultServerName), []byte("{"), 0o600); err != nil {
				t.Fatal(err)
			}
		}, "shared-x", "읽지 못해 덮지 않는다"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			dir := t.TempDir()
			path := filepath.Join(dir, "config.json")
			c.setup(t, path)
			before := snapshot(t, dir)
			cfg, _, _ := LoadConfig(path)
			_, err := PlanSetupSave(cfg, path, "", c.token, false)
			if err == nil || !strings.Contains(err.Error(), c.want) {
				t.Fatalf("거절하지 않았거나 사유가 다르다(%q 를 기대): %v", c.want, err)
			}
			if strings.Contains(err.Error(), dev) || strings.Contains(err.Error(), auth.Prefix(dev)) {
				t.Fatalf("사유에 토큰 값 · 앞글자가 실렸다: %v", err)
			}
			if after := snapshot(t, dir); after != before {
				t.Fatalf("거절했는데 파일이 바뀌었다:\n전 %s\n후 %s", before, after)
			}
		})
	}

	// 대조: 공용 토큰 파일 위의 공용 토큰은 지금처럼 바꾼다(관문이 공용 토큰 갈래를 막지 않는다).
	dir := t.TempDir()
	path := filepath.Join(dir, "config.json")
	saveServer(t, path, u, "shared-old")
	cfg, _, _ := LoadConfig(path)
	if p, err := PlanSetupSave(cfg, path, "", "shared-new", false); err != nil || p.Apply(path) != nil {
		t.Fatalf("공용 토큰 바꾸기가 막혔다: %v", err)
	}
	if c, _, _ := LoadConfig(path); c.Token != "shared-new" {
		t.Fatalf("공용 칸이 안 바뀌었다: %q", c.Token)
	}
}

// TestSetupTokenGateHoldsInsideTheLock 은 계획 뒤 · 쓰기 전에 다른 fd 가 로그인해 기기 토큰 파일을 썼으면 Apply 가 잠금 안에서 다시
// 세운 계획으로 거절하고 두 파일이 그대로라는 것이다(점검표 2 - 판정은 쓰기와 같은 잠금 안에서 다시 읽는다).
func TestSetupTokenGateHoldsInsideTheLock(t *testing.T) {
	const u = "https://fd.example.internal:7420"
	origin, _ := OriginOf(u)
	dir := t.TempDir()
	path := filepath.Join(dir, "config.json")
	saveServer(t, path, u, "")
	cfg, _, _ := LoadConfig(path)
	plan, err := PlanSetupSave(cfg, path, "", "shared-x", false)
	if err != nil {
		t.Fatalf("전제: 로그인 전 계획은 선다: %v", err)
	}
	dev := newDeviceToken(t)
	if err := SaveToken(path, DefaultServerName, StoredToken{Origin: origin, Base: "/", Token: dev}); err != nil {
		t.Fatal(err)
	}
	before := snapshot(t, dir)
	if err := plan.Apply(path); err == nil || !strings.Contains(err.Error(), "기기 토큰(fd login)이 있다") {
		t.Fatalf("그사이 생긴 기기 토큰 파일을 덮었다: %v", err)
	}
	if after := snapshot(t, dir); after != before {
		t.Fatalf("거절했는데 파일이 바뀌었다:\n전 %s\n후 %s", before, after)
	}
}

// TestSetupClearTokenNamesTheUnrevokedDevice 는 --clear-token(탈출구)이 기기 토큰 파일을 지우되 그 기기가 서버에서 철회되지 않았다는
// 사실을 결과 줄에 싣는다는 것이다. 공용 토큰을 지울 때는 그 줄이 없다.
func TestSetupClearTokenNamesTheUnrevokedDevice(t *testing.T) {
	const u = "https://fd.example.internal:7420"
	origin, _ := OriginOf(u)
	dir := t.TempDir()
	path := filepath.Join(dir, "config.json")
	saveDeviceLogin(t, path, u, origin, newDeviceToken(t))
	cfg, _, _ := LoadConfig(path)
	p, err := PlanSetupSave(cfg, path, "", "", true)
	if err != nil || !p.RemoveToken || !strings.Contains(p.TokenLabel, "철회되지 않았다") {
		t.Fatalf("기기 토큰 지우기가 철회 안 됨을 안 짚는다: %+v %v", p, err)
	}
	saveServer(t, path, u, "shared-old")
	cfg, _, _ = LoadConfig(path)
	if p, err := PlanSetupSave(cfg, path, "", "", true); err != nil || strings.Contains(p.TokenLabel, "철회") {
		t.Fatalf("공용 토큰 지우기에 철회 줄이 붙었다: %+v %v", p, err)
	}
}

// TestSetupCLIRefusesTheDeviceTokenOverwrite 는 명령 층(fd setup --token-file)에서도 같은 거절이 나고 종료 코드가 1 이며 출력에 토큰이
// 없다는 것이다 - 빠른 시작 · fd setup 기동 안내의 둘째 단계를 로그인한 서버 호스트가 다시 따른 경우다.
func TestSetupCLIRefusesTheDeviceTokenOverwrite(t *testing.T) {
	h := newHarness(t)
	env := h.unpinnedEnv(nil)
	delete(env, "FD_URL")
	delete(env, "FD_TOKEN")
	cfgPath, _ := ConfigPath(envOf(env), h.home)
	const u = "http://127.0.0.1:7420"
	origin, _ := OriginOf(u)
	dev := newDeviceToken(t)
	saveDeviceLogin(t, cfgPath, u, origin, dev)
	if err := os.WriteFile(filepath.Join(filepath.Dir(cfgPath), "token"), []byte("server-shared-token\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	// 두 파일만 잰다 - 실행은 같은 디렉토리에 머신 id · 아웃박스 같은 다른 파일을 쓸 수 있다.
	twoFiles := func() string {
		t.Helper()
		var b strings.Builder
		for _, p := range []string{cfgPath, TokenPath(cfgPath, DefaultServerName)} {
			raw, err := os.ReadFile(p)
			if err != nil {
				t.Fatal(err)
			}
			b.WriteString(p + "=" + string(raw) + "\n")
		}
		return b.String()
	}
	before := twoFiles()
	code, out := h.runEnv(env, "", "setup", "--token-file", "~/.flightdeck/token")
	if code != 1 || !strings.Contains(out, "설정을 저장하지 않았다") || !strings.Contains(out, "기기 토큰(fd login)이 있다") {
		t.Fatalf("기기 토큰 덮기를 거절하지 않았다(%d):\n%s", code, out)
	}
	if strings.Contains(out, dev) || strings.Contains(out, "server-shared-token") {
		t.Fatalf("출력에 토큰 값이 나왔다:\n%s", out)
	}
	if after := twoFiles(); after != before {
		t.Fatalf("거절했는데 파일이 바뀌었다:\n전 %s\n후 %s", before, after)
	}
}

// TestSetupTokenRefusalIsTheSaveGate 는 fd setup 의 권고가 쓰는 판정(SetupTokenRefusal)이 실제 저장 관문(PlanSetupSave 의
// JudgeSetupToken)과 같은 답을 낸다는 것이다 - 기기 토큰 파일이 있으면 둘 다 거절, 없으면 둘 다 통과. 권고가 거절될 명령을 권하지
// 않는다(fd setup --token-file 대신 fd logout 먼저).
func TestSetupTokenRefusalIsTheSaveGate(t *testing.T) {
	const u = "https://fd.example.internal:7420"
	origin, _ := OriginOf(u)
	for _, c := range []struct {
		name   string
		setup  func(t *testing.T, path string)
		refuse bool
	}{
		{"빈 설정", func(*testing.T, string) {}, false},
		{"공용 토큰만", func(t *testing.T, path string) { saveServer(t, path, u, "shared-x") }, false},
		{"기기 토큰 파일", func(t *testing.T, path string) { saveDeviceLogin(t, path, u, origin, newDeviceToken(t)) }, true},
	} {
		t.Run(c.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "config.json")
			c.setup(t, path)
			cfg, _, _ := LoadConfig(path)
			_, saveErr := PlanSetupSave(cfg, path, "", "shared-new", false)
			gateErr := SetupTokenRefusal(path)
			if (gateErr != nil) != c.refuse || (saveErr != nil) != c.refuse {
				t.Fatalf("권고 판정 %v · 저장 관문 %v - 둘 다 거절=%v 여야 한다", gateErr, saveErr, c.refuse)
			}
		})
	}
}
