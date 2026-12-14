package main

import (
	"path/filepath"
	"strings"
	"testing"
)

// TestMCPMachineAxisFollowsTheTokenFile 은 토큰 파일 → Endpoint.DeviceAxis → mcpsrv.WithDeviceAxis 배선이다: MCP 가 카드를 열기 전 기계 축의
// 처음 값은 서버가 이 기기의 카드에 적을 값이다. 운영 진입점이 짓는 서버(newMCPServer)로 잰다 - mcp.go 의 배선 한 줄을 빼면 기기 토큰
// 갈래가 machine-id 로 떨어져 빨갛다.
//   - 기기 토큰 + 토큰 파일의 device_id: 그 기기 id.
//   - 기기 토큰인데 기기 id 를 모른다(device_id 없는 옛 토큰 파일 · FD_TOKEN 의 기기 토큰): 빈 값(재지 않음).
//   - 공용 토큰: machine-id(서버가 요청 값을 적는다).
func TestMCPMachineAxisFollowsTheTokenFile(t *testing.T) {
	const u = "https://fd.example.internal:7420"
	origin, ok := OriginOf(u)
	if !ok {
		t.Fatal("origin 을 못 읽었다")
	}
	dev := newDeviceToken(t)
	cases := []struct {
		name  string
		setup func(t *testing.T, path string) map[string]string
		want  func(machine string) string
	}{
		{"기기 토큰 파일 · 기기 id 있음", func(t *testing.T, path string) map[string]string {
			saveDeviceLogin(t, path, u, origin, dev) // device_id "dev-1"
			return nil
		}, func(string) string { return "dev-1" }},
		{"기기 토큰 파일 · 기기 id 없는 옛 파일", func(t *testing.T, path string) map[string]string {
			saveServer(t, path, u, dev)
			return nil
		}, func(string) string { return "" }},
		{"FD_TOKEN 의 기기 토큰", func(t *testing.T, path string) map[string]string {
			saveServer(t, path, u, "")
			return map[string]string{"FD_TOKEN": dev}
		}, func(string) string { return "" }},
		{"공용 토큰 파일", func(t *testing.T, path string) map[string]string {
			saveServer(t, path, u, "shared-token")
			return nil
		}, func(m string) string { return m }},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			dir := t.TempDir()
			path := filepath.Join(dir, "config.json")
			env := map[string]string{"FD_STATE_DIR": dir, "HOME": t.TempDir()}
			for k, v := range c.setup(t, path) {
				env[k] = v
			}
			app := newApp(envOf(env), quietLogger(), t.TempDir(), strings.NewReader(""))
			if app.machine == "" {
				t.Fatal("전제가 깨졌다 - machine-id 가 비었다")
			}
			if got, want := newMCPServer(app, quietLogger()).MachineAxis(), c.want(app.machine); got != want {
				t.Errorf("기계 축의 처음 값 = %q, want %q (토큰 출처 %s)", got, want, app.cli.Endpoint.TokenSource)
			}
		})
	}
}
