//go:build unix

// fd agent 사용자 서비스 시험 - 서비스 · 진입 스크립트(/bin/sh) · 받는 곳 소켓이 유닉스 몫이라 agent_rig_test 와 같이 유닉스에서만 돈다.

package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/kweiza/flightdeck/internal/judge"
	"github.com/kweiza/flightdeck/internal/lang"
)

// ── 도우미 ──

// fakePluginRoot 는 parent/<v> 에 가짜 플러그인 루트를 만든다(plugin.json 판 v · 실행 가능한 bin/fd = script).
func fakePluginRoot(t *testing.T, parent, v, script string) string {
	t.Helper()
	root := filepath.Join(parent, v)
	for _, d := range []string{filepath.Join(root, "bin"), filepath.Join(root, ".claude-plugin")} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(root, ".claude-plugin", "plugin.json"), []byte(`{"name":"flightdeck","version":"`+v+`"}`), 0o644); err != nil {
		t.Fatal(err)
	}
	if script == "" {
		script = "#!/bin/sh\nexit 0\n"
	}
	if err := os.WriteFile(filepath.Join(root, "bin", "fd"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	r, err := filepath.EvalSymlinks(root)
	if err != nil {
		t.Fatal(err)
	}
	return r
}

func mapGet(m map[string]string) func(string) (string, bool) {
	return func(k string) (string, bool) { v, ok := m[k]; return v, ok }
}

// seedService 는 env 의 서비스 자리에 깔림 기록과 root 를 심는다(install 을 거치지 않는 훅 · agent 시험용).
func seedService(t *testing.T, env map[string]string, root string, rec agentServiceRecord) *privDir {
	t.Helper()
	dir, _, err := agentServiceDir(mapGet(env), env["HOME"])
	if err != nil {
		t.Fatal(err)
	}
	d, err := openPrivDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(d.close)
	if rec.Label == "" {
		rec = agentServiceRecord{V: 1, OS: runtime.GOOS, Label: "flightdeck-agent-test", Unit: filepath.Join(env["HOME"], "unit"), InstalledAt: "x", Pinned: rec.Pinned, Dev: rec.Dev}
	}
	b, _ := json.Marshal(rec)
	if err := d.writeAtomic(svcRecord, b); err != nil {
		t.Fatal(err)
	}
	if root != "" {
		if err := d.writeAtomic(svcRoot, []byte(root+"\n")); err != nil {
			t.Fatal(err)
		}
	}
	return d
}

func readSvc(t *testing.T, d *privDir, name string) string {
	t.Helper()
	v, err := d.readLine(name)
	if errors.Is(err, os.ErrNotExist) {
		return ""
	}
	if err != nil {
		t.Fatalf("%s 를 못 읽었다: %v", name, err)
	}
	return v
}

// ── 자리 · 라벨 · 환경 ──

// 서비스 자리는 ~/.local/state/flightdeck/agent-service, FD_STATE_DIR 가 있으면 그 실경로 해시 8 hex 를 단다(링크로 부른 같은 폴더는 같은 자리).
func TestAgentServiceDir(t *testing.T) {
	home := t.TempDir()
	d, suffix, err := agentServiceDir(mapGet(map[string]string{}), home)
	if err != nil || suffix != "" || d != filepath.Join(home, ".local", "state", "flightdeck", "agent-service") {
		t.Fatalf("기본 자리 = %q %q %v", d, suffix, err)
	}
	state := filepath.Join(t.TempDir(), "st")
	if err := os.MkdirAll(state, 0o700); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(t.TempDir(), "ln")
	if err := os.Symlink(state, link); err != nil {
		t.Fatal(err)
	}
	d1, s1, _ := agentServiceDir(mapGet(map[string]string{"FD_STATE_DIR": state}), home)
	d2, s2, _ := agentServiceDir(mapGet(map[string]string{"FD_STATE_DIR": link}), home)
	if len(s1) != 8 || s1 != s2 || d1 != d2 || !strings.HasSuffix(d1, "agent-service-"+s1) {
		t.Fatalf("상태 해시 자리 = %q(%q) · 링크 %q(%q), 같은 8 hex 여야 한다", d1, s1, d2, s2)
	}
	if _, _, err := agentServiceDir(mapGet(map[string]string{"FD_STATE_DIR": "rel/dir"}), home); err == nil {
		t.Fatal("상대 FD_STATE_DIR 를 받았다")
	}
	if _, _, err := agentServiceDir(mapGet(map[string]string{}), "rel"); err == nil {
		t.Fatal("상대 HOME 을 받았다")
	}
}

// FD_STATE_DIR 가 ~/.flightdeck · ~/.flightdeck-ledger 와 같거나 그 아래(링크로 가려도)면 거절, 그 밖은 받는다.
func TestAgentStateRefusal(t *testing.T) {
	home := t.TempDir()
	real := filepath.Join(t.TempDir(), "realfd")
	if err := os.MkdirAll(filepath.Join(real, "sub"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(real, filepath.Join(home, ".flightdeck-ledger")); err != nil {
		t.Fatal(err)
	}
	other := filepath.Join(t.TempDir(), "elsewhere")
	for sd, refuse := range map[string]bool{
		"":                                      false,
		filepath.Join(home, ".flightdeck"):      true,
		filepath.Join(home, ".flightdeck", "x"): true,
		filepath.Join(home, ".flightdeck-ledger", "sub"): true,
		filepath.Join(real, "sub", "deeper"):             true,
		filepath.Join(home, ".flightdeckx"):              false,
		other:                                            false,
		"relative":                                       true,
	} {
		env := map[string]string{}
		if sd != "" {
			env["FD_STATE_DIR"] = sd
		}
		if err := agentStateRefusal(mapGet(env), home); (err != nil) != refuse {
			t.Errorf("FD_STATE_DIR=%q 거절=%v(%v), %v 여야 한다", sd, err != nil, err, refuse)
		}
	}
	// 대소문자를 가리지 않는 파일시스템에서 다른 철자로 부른 같은 폴더(~/.FlightDeck/x)도 거절한다
	if err := os.MkdirAll(filepath.Join(home, ".flightdeck"), 0o700); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(home, ".FlightDeck")); err != nil {
		t.Logf("이 파일시스템은 대소문자를 가린다 - 철자 갈래는 못 잰다(%v)", err)
		return
	}
	for _, sd := range []string{filepath.Join(home, ".FlightDeck"), filepath.Join(home, ".FLIGHTDECK", "x", "y")} {
		if err := agentStateRefusal(mapGet(map[string]string{"FD_STATE_DIR": sd}), home); err == nil {
			t.Errorf("FD_STATE_DIR=%q(철자만 다른 ~/.flightdeck)를 받았다", sd)
		}
	}
}

// 기본 라벨: launchd 는 com.<사용자>.flightdeck-agent(꼴 밖 글자는 - 로 접는다), systemd 는 flightdeck-agent, 상태 해시는 끝에.
func TestAgentServiceLabel(t *testing.T) {
	for _, c := range []struct{ goos, user, suffix, want string }{
		{"darwin", "alice", "", "com.alice.flightdeck-agent"},
		{"darwin", "a.b@corp", "", "com.a-b-corp.flightdeck-agent"},
		{"darwin", "한글", "", "com.user.flightdeck-agent"},
		{"darwin", "", "0a1b2c3d", "com.user.flightdeck-agent-0a1b2c3d"},
		{"linux", "a.b@corp", "", "flightdeck-agent"},
		{"linux", "x", "0a1b2c3d", "flightdeck-agent-0a1b2c3d"},
	} {
		got := defaultAgentLabel(c.goos, c.user, c.suffix)
		if got != c.want || !svcLabelShape.MatchString(got) {
			t.Errorf("defaultAgentLabel(%s, %q, %q) = %q, %q 여야 한다(꼴 %v)", c.goos, c.user, c.suffix, got, c.want, svcLabelShape.MatchString(got))
		}
	}
}

// 서비스 환경은 허용 목록뿐: HOME 은 늘, PATH 는 go 를 맨 뒤에, FD_TOKEN · 프록시 · CLAUDE_PLUGIN_* 는 없다.
func TestAgentServiceEnvAllowlist(t *testing.T) {
	get := mapGet(map[string]string{
		"FD_TOKEN": "fdd_secret", "HTTPS_PROXY": "http://u:p@proxy", "HTTP_PROXY": "x", "CLAUDE_PLUGIN_ROOT": "/p", "CLAUDE_PLUGIN_DATA": "/d",
		"FD_PLUGIN_ROOT": "/p", "FD_STATE_DIR": "/s", "FD_ADDR": "127.0.0.1:1", "FD_LANG": "en", "SSL_CERT_FILE": "/ca.pem", "FD_LOG": "  ",
		"HOME": "/wrong",
	})
	env := agentServiceEnv(get, "/home/x", "/opt/go/bin")
	got := map[string]string{}
	for _, kv := range env {
		got[kv.K] = kv.V
	}
	want := map[string]string{"HOME": "/home/x", "PATH": "/usr/bin:/bin:/usr/sbin:/sbin:/opt/go/bin", "FD_STATE_DIR": "/s", "FD_ADDR": "127.0.0.1:1",
		"FD_LANG": "en", "SSL_CERT_FILE": "/ca.pem"}
	if len(got) != len(want) {
		t.Fatalf("서비스 환경 = %v, %v 여야 한다", got, want)
	}
	for k, v := range want {
		if got[k] != v {
			t.Fatalf("서비스 환경 %s = %q, %q 여야 한다(전체 %v)", k, got[k], v, got)
		}
	}
	if p := agentServicePath("/usr/bin"); p != "/usr/bin:/bin:/usr/sbin:/sbin" {
		t.Fatalf("이미 있는 go 자리를 또 붙였다: %q", p)
	}
}

// ── 렌더 ──

func testSpec(dir string) agentUnitSpec {
	return agentUnitSpec{Label: "com.example.flightdeck-agent", Dir: dir, Log: "/h/Library/Logs/com.example.flightdeck-agent.log",
		Env: []envKV{{"HOME", "/h"}, {"PATH", "/usr/bin:/bin"}}}
}

// launchd 정의 골든: 키 · 값과 XML 이스케이프(&<>"), 한글 · 공백 경로. darwin 이면 plutil -lint 도 지난다.
func TestAgentServiceRenderLaunchd(t *testing.T) {
	b, err := renderLaunchd(testSpec("/h/.local/state/flightdeck/agent-service"))
	if err != nil {
		t.Fatal(err)
	}
	want := `<?xml version="1.0" encoding="UTF-8"?>
<!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN" "http://www.apple.com/DTDs/PropertyList-1.0.dtd">
<plist version="1.0">
<dict>
	<key>Label</key>
	<string>com.example.flightdeck-agent</string>
	<key>ProgramArguments</key>
	<array>
		<string>/bin/sh</string>
		<string>/h/.local/state/flightdeck/agent-service/launch</string>
	</array>
	<key>EnvironmentVariables</key>
	<dict>
		<key>HOME</key>
		<string>/h</string>
		<key>PATH</key>
		<string>/usr/bin:/bin</string>
	</dict>
	<key>RunAtLoad</key>
	<true/>
	<key>KeepAlive</key>
	<true/>
	<key>ThrottleInterval</key>
	<integer>30</integer>
	<key>ExitTimeOut</key>
	<integer>30</integer>
	<key>ProcessType</key>
	<string>Standard</string>
	<key>Umask</key>
	<integer>63</integer>
	<key>WorkingDirectory</key>
	<string>/h/.local/state/flightdeck/agent-service</string>
	<key>StandardOutPath</key>
	<string>/h/Library/Logs/com.example.flightdeck-agent.log</string>
	<key>StandardErrorPath</key>
	<string>/h/Library/Logs/com.example.flightdeck-agent.log</string>
</dict>
</plist>
`
	if string(b) != want {
		t.Fatalf("launchd 정의가 골든과 다르다:\n%s", b)
	}
	odd := testSpec(`/h/공백 있는 & <자리> "따옴"`)
	odd.Env = append(odd.Env, envKV{"FD_STATE_DIR", `/s & <t>`})
	b, err = renderLaunchd(odd)
	if err != nil {
		t.Fatal(err)
	}
	for _, part := range []string{`/h/공백 있는 &amp; &lt;자리&gt; &#34;따옴&#34;/launch`, `<string>/s &amp; &lt;t&gt;</string>`} {
		if !strings.Contains(string(b), part) {
			t.Fatalf("이스케이프 %q 가 없다:\n%s", part, b)
		}
	}
	if runtime.GOOS == "darwin" {
		for _, body := range [][]byte{b} {
			f := filepath.Join(t.TempDir(), "x.plist")
			if err := os.WriteFile(f, body, 0o600); err != nil {
				t.Fatal(err)
			}
			if out, err := exec.Command("plutil", "-lint", f).CombinedOutput(); err != nil {
				t.Fatalf("plutil -lint 가 거절했다: %v %s", err, out)
			}
		}
	}
}

// systemd 정의: 포기하지 않는 꼴(StartLimitIntervalSec=0 · Restart=always · RestartSec=30 · SuccessExitStatus=75)과 이스케이프.
func TestAgentServiceRenderSystemd(t *testing.T) {
	s := testSpec(`/h/a b%c$d"e\f`)
	s.Log = ""
	s.Env = append(s.Env, envKV{"FD_STATE_DIR", `/s%1 $x "q" \b`})
	b, err := renderSystemd(s)
	if err != nil {
		t.Fatal(err)
	}
	got := string(b)
	for _, line := range []string{
		"[Unit]", "StartLimitIntervalSec=0", "[Service]", "Type=simple", "Restart=always", "RestartSec=30", "SuccessExitStatus=75",
		"TimeoutStopSec=30", "UMask=0077", "[Install]", "WantedBy=default.target",
		`ExecStart=/bin/sh "/h/a b%%c$$d\"e\\f/launch"`,
		`WorkingDirectory=/h/a b%%c$d"e\f`,
		`Environment="HOME=/h"`,
		`Environment="FD_STATE_DIR=/s%%1 $x \"q\" \\b"`,
	} {
		found := false
		for _, l := range strings.Split(got, "\n") {
			found = found || l == line
		}
		if !found {
			t.Fatalf("systemd 정의에 줄 %q 가 없다:\n%s", line, got)
		}
	}
	if strings.Contains(got, "StartLimitBurst") {
		t.Fatalf("systemd 정의가 포기 상한을 단다:\n%s", got)
	}
}

// 제어 문자(\n \r NUL ESC DEL) · 상대 경로 · 라벨 꼴은 렌더에서 거절한다.
func TestAgentServiceRefusesUnsafeValues(t *testing.T) {
	for _, bad := range []string{"\n", "\r", "\x00", "\x1b", "\x7f", "\u0085"} {
		for name, mod := range map[string]func(*agentUnitSpec){
			"자리": func(s *agentUnitSpec) { s.Dir += bad },
			"로그": func(s *agentUnitSpec) { s.Log += bad },
			"환경": func(s *agentUnitSpec) { s.Env = append(s.Env, envKV{"FD_ADDR", "a" + bad}) },
		} {
			s := testSpec("/h/d")
			mod(&s)
			if _, err := renderLaunchd(s); err == nil {
				t.Errorf("launchd 가 %s 의 %q 를 받았다", name, bad)
			}
			if _, err := renderSystemd(s); err == nil && name != "로그" {
				t.Errorf("systemd 가 %s 의 %q 를 받았다", name, bad)
			}
		}
		if _, err := renderLaunch("/h/d"+bad, 0); err == nil {
			t.Errorf("launch 가 %q 를 받았다", bad)
		}
	}
	for _, label := range []string{"", "-x", ".x", "a b", "a/b", strings.Repeat("a", 101), "한글"} {
		s := testSpec("/h/d")
		s.Label = label
		if _, err := renderLaunchd(s); err == nil {
			t.Errorf("라벨 %q 를 받았다", label)
		}
	}
	for _, rel := range []string{"rel/d", ""} {
		s := testSpec(rel)
		if _, err := renderLaunchd(s); err == nil {
			t.Errorf("상대 자리 %q 를 받았다", rel)
		}
	}
}

// ── launch(실제 /bin/sh) ──

// launchRootScript 는 가짜 bin/fd 다: selfcheck 는 mode 대로 답하고, 그 밖은 argv 와 CLAUDE_PLUGIN_ROOT · FD_PLUGIN_ROOT 유무를 루트의 ran 에 적는다.
func launchRootScript(mode string) string {
	sc := map[string]string{
		"ok":     `echo "fd agent selfcheck ok build=x version=v"; exit 0`,
		"silent": `exit 0`,
		"fail":   `echo "fd agent selfcheck: 이 판은 기동에서 진다"; exit 1`,
		"warn":   `echo "경고: 시작 머리 한 줄" >&2; echo "fd agent selfcheck ok build=x version=v"; exit 0`,
		"okfail": `echo "fd agent selfcheck ok build=x version=v"; exit 1`,
	}[mode]
	return `#!/bin/sh
here=$(cd "$(dirname "$0")/.." && pwd)
if [ "$1 $2" = "agent selfcheck" ]; then ` + sc + `; fi
{ printf '%s\n' "$*"; printf 'cpr=%s fpr=%s\n' "${CLAUDE_PLUGIN_ROOT-unset}" "${FD_PLUGIN_ROOT-unset}"; } > "$here/ran"
exit 0
`
}

// launch: root 를 그 판의 selfcheck 로 재고 exec(--service), root 가 깨졌거나 지면(빌드 실패의 0 · 무출력 포함) next 를 재고 --promote 로,
// 둘 다 지면 1. CLAUDE_PLUGIN_ROOT · FD_PLUGIN_ROOT 는 지우고 부른다. root 끝 개행이 없어도 읽는다.
func TestAgentLauncherScript(t *testing.T) {
	type tc struct {
		name          string
		root, next    string // 모드("" 면 파일 없음, "rel" 은 상대경로, "nonl" 은 끝 개행 없는 ok)
		want          string // 띄운 루트("root" · "next" · "")
		wantPromote   bool
		wantExitCode  int
		wantStderrHas string
	}
	cases := []tc{
		{"root ok", "ok", "", "root", false, 0, ""},
		{"끝 개행 없는 root", "nonl", "", "root", false, 0, ""},
		{"root ok 면 next 를 안 본다", "ok", "ok", "root", false, 0, ""},
		{"root 무출력 0 → next", "silent", "ok", "next", true, 0, "root 판이 selfcheck 에 졌다"},
		{"root 없음 → next", "", "ok", "next", true, 0, ""},
		{"root 짐 · next 짐", "fail", "fail", "", false, 1, "띄울 판이 없다"},
		{"stderr 머리 + ok 는 지난다", "warn", "", "root", false, 0, "경고: 시작 머리 한 줄"},
		{"ok 줄 + 종료 1 은 진다", "okfail", "ok", "next", true, 0, "root 판이 selfcheck 에 졌다"},
		{"상대 root · next 없음", "rel", "", "", false, 1, "띄울 판이 없다"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			dir := filepath.Join(t.TempDir(), "svc")
			if err := os.MkdirAll(dir, 0o700); err != nil {
				t.Fatal(err)
			}
			b, err := renderLaunch(dir, 0)
			if err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(dir, svcLaunch), b, 0o600); err != nil {
				t.Fatal(err)
			}
			roots := map[string]string{}
			for which, mode := range map[string]string{"root": c.root, "next": c.next} {
				switch mode {
				case "":
				case "rel":
					_ = os.WriteFile(filepath.Join(dir, which), []byte("relative/path\n"), 0o600)
				default:
					m := mode
					if m == "nonl" {
						m = "ok"
					}
					r := fakePluginRoot(t, t.TempDir(), "0.1."+map[string]string{"root": "1", "next": "2"}[which], launchRootScript(m))
					roots[which] = r
					line := r + "\n"
					if mode == "nonl" {
						line = r
					}
					_ = os.WriteFile(filepath.Join(dir, which), []byte(line), 0o600)
				}
			}
			cmd := exec.Command("/bin/sh", filepath.Join(dir, svcLaunch))
			cmd.Env = []string{"PATH=/usr/bin:/bin", "HOME=" + t.TempDir(), "CLAUDE_PLUGIN_ROOT=/leak", "FD_PLUGIN_ROOT=/leak"}
			var stderr bytes.Buffer
			cmd.Stderr = &stderr
			err = cmd.Run()
			code := 0
			var ee *exec.ExitError
			if errors.As(err, &ee) {
				code = ee.ExitCode()
			} else if err != nil {
				t.Fatal(err)
			}
			if code != c.wantExitCode || !strings.Contains(stderr.String(), c.wantStderrHas) {
				t.Fatalf("launch 종료 %d(stderr %q), %d · %q 여야 한다", code, stderr.String(), c.wantExitCode, c.wantStderrHas)
			}
			for which, r := range roots {
				ran, err := os.ReadFile(filepath.Join(r, "ran"))
				if which != c.want {
					if err == nil {
						t.Fatalf("%s 판을 띄웠다(%s) - %q 여야 한다", which, ran, c.want)
					}
					continue
				}
				wantArgv := "agent run --service"
				if c.wantPromote {
					wantArgv += " --promote"
				}
				if err != nil || string(ran) != wantArgv+"\ncpr=unset fpr=unset\n" {
					t.Fatalf("%s 판이 받은 것 = %q(%v), %q · 플러그인 변수 없음이어야 한다", which, ran, err, wantArgv)
				}
			}
		})
	}
}

// launch 의 셸 판정과 Go 의 검증(runRootSelfcheck - selfwatch 의 판 넘김 · install 의 사전 점검)은 같은 기준이다: 종료 0 ∧ stdout 첫 줄이 계약
// 머리. 한쪽만 통과하는 판이 있으면 Go 는 root 로 올리고 launch 는 매번 거절해 영구 고리에 빠진다 - 같은 가짜 판 표로 둘을 돈다.
func TestSelfcheckJudgeSharedWithLaunch(t *testing.T) {
	for _, mode := range []string{"ok", "silent", "fail", "warn", "okfail"} {
		dir := filepath.Join(t.TempDir(), "svc")
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
		b, _ := renderLaunch(dir, 0)
		_ = os.WriteFile(filepath.Join(dir, svcLaunch), b, 0o600)
		r := fakePluginRoot(t, t.TempDir(), "0.1.1", launchRootScript(mode))
		_ = os.WriteFile(filepath.Join(dir, svcRoot), []byte(r+"\n"), 0o600)
		cmd := exec.Command("/bin/sh", filepath.Join(dir, svcLaunch))
		cmd.Env = []string{"PATH=/usr/bin:/bin", "HOME=" + t.TempDir()}
		shellOK := cmd.Run() == nil
		_, gerr := runRootSelfcheck(context.Background(), r, []string{"PATH=/usr/bin:/bin"})
		if shellOK != (gerr == nil) {
			t.Errorf("판 %s: launch 통과 %v · Go 검증 통과 %v(%v) - 같아야 한다", mode, shellOK, gerr == nil, gerr)
		}
	}
}

// launch 틀 v1 은 깔린 기기에 남는 계약이다(install 만 다시 쓴다) - 본문을 바꾸면 머리 판을 올려 doctor 가 「launch 틀이 낡았다」를 말하게 한다.
func TestAgentLaunchTemplateV1(t *testing.T) {
	b, err := renderLaunch("/svc/dir", launchSleepS)
	if err != nil {
		t.Fatal(err)
	}
	const want = "48b6e92cd563e227c7bc45e86bdd4314c890debbd9fd1a6d4d94ce9a8187ce5d"
	if sum := sha256.Sum256(b); hex.EncodeToString(sum[:]) != want || !strings.HasPrefix(string(b), "#!/bin/sh\n"+launchHeadV1+" ") {
		t.Fatalf("launch 본문이 바뀌었다(sha256 %x) - 깔린 기기는 다시 install 할 때까지 옛 본문을 돈다: 머리 판(launchHeadV1)을 올리고 이 지문을 고친다\n%s", sum, b)
	}
}

// ── fd-hook 과 같은 판 고르기 ──

// 판 고르기 규칙은 judge.PickPluginVersion 하나다 - codex 의 고정 진입점(assets/fd-hook, 셸)이 같은 표에서 같은 판을 고른다.
func TestPluginPickRuleSharedWithFdHook(t *testing.T) {
	if _, err := exec.LookPath("bash"); err != nil {
		t.Skip("bash 가 없다")
	}
	script := filepath.Join(t.TempDir(), "fd-hook")
	if err := os.WriteFile(script, codexWrapperScript, 0o700); err != nil {
		t.Fatal(err)
	}
	type ver struct {
		mk, v          string
		orphan, noExec bool
	}
	for name, vers := range map[string][]ver{
		"semver":      {{"m", "0.9.0", false, false}, {"m", "0.31.0", false, false}},
		"고아 뺌":        {{"m", "0.86.0", false, false}, {"m", "0.87.0", true, false}},
		"접미 거절":       {{"m", "0.86.0", false, false}, {"m", "0.99.0-rc1", false, false}},
		"실행 못 함 뺌":    {{"m", "0.86.0", false, false}, {"m", "0.90.0", false, true}},
		"마켓 둘":        {{"a", "0.86.0", false, false}, {"b", "0.86.2", false, false}},
		"모두 고아":       {{"m", "0.86.0", true, false}},
		"네 마디 · 두 마디": {{"m", "1.2.3.4", false, false}, {"m", "1.2", false, false}, {"m", "0.1.0", false, false}},
		"일곱 자리":       {{"m", "0.0.1234567", false, false}, {"m", "0.0.1", false, false}},
		"같은 판 앞의 것":   {{"a", "1.2.3", false, false}, {"b", "01.2.3", false, false}},
	} {
		t.Run(name, func(t *testing.T) {
			home := t.TempDir()
			for _, v := range vers {
				root := filepath.Join(home, ".claude", "plugins", "cache", v.mk, "flightdeck", v.v)
				if err := os.MkdirAll(filepath.Join(root, "bin"), 0o755); err != nil {
					t.Fatal(err)
				}
				mode := os.FileMode(0o755)
				if v.noExec {
					mode = 0o644
				}
				if err := os.WriteFile(filepath.Join(root, "bin", "fd"), []byte("#!/bin/sh\n"), mode); err != nil {
					t.Fatal(err)
				}
				if v.orphan {
					_ = os.WriteFile(filepath.Join(root, ".orphaned_at"), []byte("1"), 0o644)
				}
			}
			cmd := exec.Command("bash", script)
			cmd.Env = []string{"HOME=" + home, "PATH=/usr/bin:/bin", "FD_HOOK_PRINT_PICK=__fd_hook_pick__"}
			var stderr bytes.Buffer
			cmd.Stderr = &stderr
			if err := cmd.Run(); err != nil {
				t.Fatalf("fd-hook 이 실패했다: %v %s", err, stderr.String())
			}
			shell := ""
			if p, ok := strings.CutPrefix(strings.TrimSpace(stderr.String()), "pick="); ok {
				vdir := filepath.Dir(filepath.Dir(p))
				shell = filepath.Base(filepath.Dir(filepath.Dir(vdir))) + "/" + filepath.Base(vdir)
			}
			goPick := ""
			if v := installedPluginVersion(home); v != "" {
				paths, _ := filepath.Glob(filepath.Join(home, ".claude", "plugins", "cache", "*", "flightdeck", v))
				sort.Strings(paths)
				goPick = filepath.Base(filepath.Dir(filepath.Dir(paths[0]))) + "/" + v
			}
			if shell != goPick {
				t.Fatalf("fd-hook 이 %q 를, judge 가 %q 를 골랐다(stderr %q)", shell, goPick, stderr.String())
			}
		})
	}
}

// ── 훅의 후보 ──

// 실제 SessionStart 훅: 안 깔린 기기에서는 서비스 자리를 만들지 않고, 깔렸으면 더 높은 판 · 깨진 root 일 때만 후보를 낸다(옛 판 · 체크아웃 ·
// 고정 · 고아는 안 낸다).
func TestHookAdvancesAgentRoot(t *testing.T) {
	h := newHarness(t)
	cache := filepath.Join(t.TempDir(), "plugins", "cache", "mk", "flightdeck")
	r86 := fakePluginRoot(t, cache, "0.86.0", "")
	r85 := fakePluginRoot(t, cache, "0.85.0", "")
	r87 := fakePluginRoot(t, cache, "0.87.0", "")
	r88o := fakePluginRoot(t, cache, "0.88.0", "")
	_ = os.WriteFile(filepath.Join(r88o, ".orphaned_at"), []byte("1"), 0o644)
	repo := filepath.Join(t.TempDir(), "repo")
	if err := os.MkdirAll(filepath.Join(repo, ".git"), 0o755); err != nil {
		t.Fatal(err)
	}
	co := fakePluginRoot(t, filepath.Join(repo, "plugins"), "0.99.0", "")
	hook := func(mine string) {
		t.Helper()
		env := map[string]string{}
		for k, v := range h.env {
			env[k] = v
		}
		env["FD_PLUGIN_ROOT"] = mine
		raw, _ := json.Marshal(map[string]any{"hook_event_name": "SessionStart", "source": "startup", "session_id": "cc-x", "cwd": "/tmp"})
		if code, out := h.runEnv(env, string(raw), "hook", "session-start", "--harness", "claude"); code != 0 {
			t.Fatalf("훅 종료 %d: %s", code, out)
		}
	}
	dir, _, _ := agentServiceDir(mapGet(h.env), h.home)
	hook(r87)
	if _, err := os.Lstat(dir); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("안 깔린 기기에서 훅이 서비스 자리를 만들었다(%v)", err)
	}
	d := seedService(t, h.env, r86, agentServiceRecord{})
	for _, c := range []struct {
		name, mine, want string
	}{
		{"옛 판", r85, ""}, {"체크아웃", co, ""}, {"고아", r88o, ""}, {"새 판", r87, r87},
	} {
		hook(c.mine)
		if got := readSvc(t, d, svcNext); got != c.want {
			t.Fatalf("%s 훅 뒤 next = %q, %q 여야 한다", c.name, got, c.want)
		}
	}
	if got := readSvc(t, d, svcRoot); got != r86 {
		t.Fatalf("훅이 root 를 바꿨다(%q) - 후보만 쓴다", got)
	}
	_ = d.remove(svcNext)
	if err := os.RemoveAll(r86); err != nil {
		t.Fatal(err)
	}
	hook(r85)
	if got := readSvc(t, d, svcNext); got != r85 {
		t.Fatalf("깨진 root 뒤 옛 판 훅의 next = %q, %q 여야 한다(자가 치유)", got, r85)
	}
	_ = d.remove(svcNext)
	seedService(t, h.env, r85, agentServiceRecord{Pinned: true})
	hook(r87)
	if got := readSvc(t, d, svcNext); got != "" {
		t.Fatalf("고정인데 훅이 후보를 냈다(%q)", got)
	}
}

// 두 판의 훅이 동시에 돌아도 후보는 높은 판으로 모인다(같은 서비스 잠금 아래 다시 읽고 판정).
func TestHookAdvanceRace(t *testing.T) {
	home, state := t.TempDir(), t.TempDir()
	cache := filepath.Join(t.TempDir(), "flightdeck")
	r86, r87, r88 := fakePluginRoot(t, cache, "0.86.0", ""), fakePluginRoot(t, cache, "0.87.0", ""), fakePluginRoot(t, cache, "0.88.0", "")
	base := map[string]string{"HOME": home, "FD_STATE_DIR": state}
	d := seedService(t, base, r86, agentServiceRecord{})
	for i := 0; i < 20; i++ {
		_ = d.remove(svcNext)
		var wg sync.WaitGroup
		for _, mine := range []string{r87, r88, r87, r88} {
			env := map[string]string{"HOME": home, "FD_STATE_DIR": state, "FD_PLUGIN_ROOT": mine}
			wg.Add(1)
			go func() { defer wg.Done(); advanceAgentService(mapGet(env), home, quietLog()) }()
		}
		wg.Wait()
		if got := readSvc(t, d, svcNext); got != r88 {
			t.Fatalf("%d 회: 동시 훅 뒤 next = %q, %q 여야 한다", i, got, r88)
		}
	}
}

// ── agent 쪽 검증 · 승격 ──

func svcRig(t *testing.T) (env map[string]string, d *privDir, r86, r87, r88 string) {
	t.Helper()
	home, state := t.TempDir(), t.TempDir()
	cache := filepath.Join(t.TempDir(), "flightdeck")
	r86, r87, r88 = fakePluginRoot(t, cache, "0.86.0", ""), fakePluginRoot(t, cache, "0.87.0", ""), fakePluginRoot(t, cache, "0.88.0", "")
	env = map[string]string{"HOME": home, "FD_STATE_DIR": state, "FD_PLUGIN_ROOT": r86}
	d = seedService(t, env, r86, agentServiceRecord{})
	return env, d, r86, r87, r88
}

// 후보가 검증을 지나면 **검증한 그 값**만 root 가 되고(next 지움), 지면 next.failed 가 남아 같은 (루트, 판)은 다시 안 잰다 - 다른 판이 후보가
// 되면 다시 잰다. 검증 중 후보가 바뀌면 승격하지 않는다.
func TestAgentServiceStep(t *testing.T) {
	env, d, r86, r87, r88 := svcRig(t)
	var calls atomic.Int32
	ok := true
	svc := newAgentSvc(mapGet(env), env["HOME"], quietLog())
	svc.verify = func(ctx context.Context, root string) (string, error) {
		calls.Add(1)
		if ok {
			return selfcheckOK + "build=x", nil
		}
		return "", errors.New("기동에서 진다")
	}
	ctx := context.Background()
	if svc.step(ctx) || calls.Load() != 0 {
		t.Fatal("후보 없이 쟀다")
	}
	_ = d.writeAtomic(svcNext, []byte(r87+"\n"))
	ok = false
	if svc.step(ctx) || readSvc(t, d, svcRoot) != r86 {
		t.Fatal("검증에 진 판으로 넘어갔다")
	}
	if f := readFailRec(d); !f.names(r87, "0.87.0") || f.Why == "" {
		t.Fatalf("실패 기록 = %+v", f)
	}
	for i := 0; i < 3; i++ {
		svc.step(ctx)
	}
	if calls.Load() != 1 {
		t.Fatalf("진 판을 %d 번 쟀다 - 한 번이어야 한다", calls.Load())
	}
	// 새 프로세스(다시 띄운 agent)도 같은 기록을 본다
	svc2 := newAgentSvc(mapGet(env), env["HOME"], quietLog())
	svc2.verify = svc.verify
	svc2.step(ctx)
	if calls.Load() != 1 {
		t.Fatal("다시 띄운 agent 가 진 판을 또 쟀다 - 실패 기록이 영속이어야 한다")
	}
	// 검증 중 후보가 바뀌면(끼움) 승격하지 않는다
	_ = d.writeAtomic(svcNext, []byte(r88+"\n"))
	ok = true
	svc.verify = func(ctx context.Context, root string) (string, error) {
		calls.Add(1)
		_ = d.writeAtomic(svcNext, []byte(r87+"x\n"))
		return selfcheckOK, nil
	}
	if svc.step(ctx) || readSvc(t, d, svcRoot) != r86 {
		t.Fatal("검증 중 바뀐 후보로 승격했다")
	}
	_ = d.writeAtomic(svcNext, []byte(r88+"\n"))
	svc.verify = func(ctx context.Context, root string) (string, error) { calls.Add(1); return selfcheckOK, nil }
	if !svc.step(ctx) || readSvc(t, d, svcRoot) != r88 || readSvc(t, d, svcNext) != "" {
		t.Fatalf("검증을 지난 후보로 안 넘어갔다(root %q next %q)", readSvc(t, d, svcRoot), readSvc(t, d, svcNext))
	}
	// 0.88 로 올랐으면 0.87 의 실패는 지난 일이다 - 남기면 건강 줄이 「0.87 의 세션에서 install」 을 짚고 그 길은 --pin 내림이다
	if f := readFailRec(d); f.V != 0 {
		t.Fatalf("root 0.88 로 올린 뒤에도 0.87 실패 기록이 남았다: %+v", f)
	}
}

// 승격(step · launch 의 --promote · install)은 새 root 판 이하의 실패 기록만 지우고, 더 높은 판의 실패는 남긴다(그 판은 여전히 다시 안 잰다).
func TestAgentPromotionClearsOnlyLowerFailures(t *testing.T) {
	fail := func(t *testing.T, d *privDir, root, v string) {
		t.Helper()
		b, _ := json.Marshal(agentFailRec{V: 1, Root: root, Version: v, At: "x", Why: "기동에서 진다"})
		if err := d.writeAtomic(svcFailed, b); err != nil {
			t.Fatal(err)
		}
	}
	t.Run("promoteSelf", func(t *testing.T) {
		env, d, _, r87, r88 := svcRig(t)
		env["FD_PLUGIN_ROOT"] = r87
		_ = d.writeAtomic(svcNext, []byte(r87+"\n"))
		fail(t, d, r88, "0.88.0")
		newAgentSvc(mapGet(env), env["HOME"], quietLog()).promoteSelf()
		if f := readFailRec(d); readSvc(t, d, svcRoot) != r87 || !f.names(r88, "0.88.0") {
			t.Fatalf("더 높은 판의 실패 기록을 지웠다(root %q 기록 %+v)", readSvc(t, d, svcRoot), f)
		}
		env["FD_PLUGIN_ROOT"] = r88
		_ = d.writeAtomic(svcNext, []byte(r88+"\n"))
		newAgentSvc(mapGet(env), env["HOME"], quietLog()).promoteSelf()
		if f := readFailRec(d); readSvc(t, d, svcRoot) != r88 || f.V != 0 {
			t.Fatalf("root 0.88 로 올린 뒤 같은 판 실패 기록이 남았다(root %q 기록 %+v)", readSvc(t, d, svcRoot), f)
		}
	})
	t.Run("install", func(t *testing.T) {
		cache := filepath.Join(t.TempDir(), "flightdeck")
		r87, r88 := fakePluginRoot(t, cache, "0.87.0", ""), fakePluginRoot(t, cache, "0.88.0", "")
		r := newInstallRig(t, r88)
		d := seedService(t, r.env, r87, agentServiceRecord{V: 1, OS: "darwin", Label: r.label(), Unit: filepath.Join(r.home, "Library", "LaunchAgents", r.label()+".plist"), InstalledAt: "x"})
		fail(t, d, filepath.Join(cache, "elsewhere-0.87.5"), "0.87.5")
		if code, out := r.install(agentInstallReq{}); code != 0 {
			t.Fatalf("install = %d %q", code, out)
		}
		if f := readFailRec(d); f.V != 0 {
			t.Fatalf("0.88 install 뒤에도 0.87.5 실패 기록이 남았다: %+v", f)
		}
	})
}

// launch 가 next 를 재고 --promote 로 띄운 실행은 자기 루트를 root 로 쓰고 같은 next 를 지운다. 잠금 아래 다시 읽어, 그사이 사람이 install 로
// 쓴 성한 root 는 덮지 않는다(next 가 이미 내가 아니다). root 가 여전히 깨졌으면 next 가 바뀌었어도 쓴다.
func TestAgentServicePromoteSelf(t *testing.T) {
	env, d, _, r87, r88 := svcRig(t)
	env["FD_PLUGIN_ROOT"] = r87
	_ = d.writeAtomic(svcNext, []byte(r87+"\n"))
	newAgentSvc(mapGet(env), env["HOME"], quietLog()).promoteSelf()
	if readSvc(t, d, svcRoot) != r87 || readSvc(t, d, svcNext) != "" {
		t.Fatalf("승격 뒤 root %q next %q", readSvc(t, d, svcRoot), readSvc(t, d, svcNext))
	}
	// launch 가 0.87 을 잰 뒤 사람이 0.88 에서 install 했다(root=0.88, 0.87 이하 next 지움) - 0.87 의 승격은 root 를 안 건드린다
	_ = d.writeAtomic(svcRoot, []byte(r88+"\n"))
	newAgentSvc(mapGet(env), env["HOME"], quietLog()).promoteSelf()
	if got := readSvc(t, d, svcRoot); got != r88 {
		t.Fatalf("그사이 install 이 쓴 root 를 늦은 승격이 덮었다(%q)", got)
	}
	// root 가 깨졌으면(그 판 폴더가 지워졌다) 그사이 훅이 다른 후보를 냈어도 내 판을 root 로 쓴다
	gone := filepath.Join(t.TempDir(), "0.85.0")
	_ = d.writeAtomic(svcRoot, []byte(gone+"\n"))
	_ = d.writeAtomic(svcNext, []byte(r88+"\n"))
	newAgentSvc(mapGet(env), env["HOME"], quietLog()).promoteSelf()
	if readSvc(t, d, svcRoot) != r87 || readSvc(t, d, svcNext) != r88 {
		t.Fatalf("깨진 root 의 승격 뒤 root %q next %q, %q · %q 여야 한다", readSvc(t, d, svcRoot), readSvc(t, d, svcNext), r87, r88)
	}
}

// 서비스 모드 agent: 새 판 후보가 검증을 지나면 75 로 끝나고 root 가 그 판이다.
func TestAgentServiceRunExits75(t *testing.T) {
	r := newAgentRig(t)
	cache := filepath.Join(t.TempDir(), "flightdeck")
	r86, r87 := fakePluginRoot(t, cache, "0.86.0", ""), fakePluginRoot(t, cache, "0.87.0", "")
	r.env["FD_PLUGIN_ROOT"] = r86
	d := seedService(t, r.env, r86, agentServiceRecord{})
	_ = d.writeAtomic(svcNext, []byte(r87+"\n"))
	k := r.k
	k.SelfWatch = 50 * time.Millisecond
	k.Verify = func(ctx context.Context, root string) (string, error) { return selfcheckOK, nil }
	done := make(chan int, 1)
	go func() {
		done <- agentRun(context.Background(), envOf(r.env), r.root, r.out, quietLog(), k, agentRunOpts{watchSelf: true, service: true})
	}()
	select {
	case code := <-done:
		if code != exitMoved || readSvc(t, d, svcRoot) != r87 {
			t.Fatalf("서비스 agent 종료 %d · root %q, 75 · %q 여야 한다", code, readSvc(t, d, svcRoot), r87)
		}
	case <-time.After(agentWait):
		t.Fatal("서비스 agent 가 판 넘김으로 안 끝났다")
	}
}

// 서비스 모드는 남(손 agent)이 잠금을 쥐면 1 로 끝나지 않고 기다렸다가 넘겨받는다(agent/run 은 잠금을 잡은 뒤에만 쓴다).
func TestAgentServiceWaitsForLock(t *testing.T) {
	r := newAgentRig(t)
	release, held, err := agentLock(r.root, true)
	if err != nil || !held {
		t.Fatalf("잠금을 못 잡았다: %v", err)
	}
	k := r.k
	k.LockRetry = 50 * time.Millisecond
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan int, 1)
	go func() { done <- agentRun(ctx, envOf(r.env), r.root, r.out, quietLog(), k, agentRunOpts{service: true}) }()
	time.Sleep(1500 * time.Millisecond) // 손 agent 의 다시 잡기 예산(1초)을 넘겨 잰다 - 그 안이면 손 agent 와 갈리지 않는다
	select {
	case code := <-done:
		t.Fatalf("서비스 agent 가 잠금을 못 잡고 %d 로 끝났다", code)
	default:
	}
	if _, ok := readRunInfo(r.root); ok {
		t.Fatal("잠금을 잡기 전에 agent/run 을 썼다")
	}
	release()
	waitFor(t, "넘겨받기", func() bool {
		ri, ok := readRunInfo(r.root)
		return ok && ri.PID == os.Getpid() && ri.Service
	})
	cancel()
	if code := <-done; code != 0 {
		t.Fatalf("신호로 끝난 서비스 agent = %d, 0 이어야 한다", code)
	}
}

// fd agent selfcheck: 기동 판정(agentStartCheck)을 지나면 계약된 첫 줄과 0, 지면 1.
func TestAgentSelfcheckLine(t *testing.T) {
	state := t.TempDir()
	root := fakePluginRoot(t, t.TempDir(), "0.86.3", "")
	env := map[string]string{"FD_STATE_DIR": state, "HOME": t.TempDir(), "FD_PLUGIN_ROOT": root}
	var out, errb bytes.Buffer
	code := run([]string{"agent", "selfcheck"}, envOf(env), strings.NewReader(""), &out, &errb)
	if line := firstOutputLine(out.String()); code != 0 || !strings.HasPrefix(line, selfcheckOK+"build=") || !strings.HasSuffix(line, " version=0.86.3") {
		t.Fatalf("selfcheck = %d %q", code, out.String())
	}
	if err := os.WriteFile(filepath.Join(state, agentDirName, "id"), []byte("not-hex"), 0o600); err != nil {
		t.Fatal(err)
	}
	out.Reset()
	if code := run([]string{"agent", "selfcheck"}, envOf(env), strings.NewReader(""), &out, &errb); code != 1 || strings.HasPrefix(out.String(), selfcheckOK) {
		t.Fatalf("깨진 상태 폴더의 selfcheck = %d %q, 1 이어야 한다", code, out.String())
	}
}

// 띄울 때 쓰는 기록(agent/run)은 서버 상태(<서버>.json)와 이름 무리가 다르다 - 서버 이름 run 도 쓸 수 있어서, 같은 무리면 서로를 덮고
// status 가 기록을 서버 한 줄로 낸다.
func TestAgentRunInfoIsNotAServerState(t *testing.T) {
	root := t.TempDir()
	dir, err := openPrivDir(root, agentDirName)
	if err != nil {
		t.Fatal(err)
	}
	defer dir.close()
	if err := JudgeServerName("run"); err != nil {
		t.Fatalf("전제: 서버 이름 run 을 쓸 수 있다: %v", err)
	}
	if err := dir.writeAtomic("run.json", []byte(`{"gen":7}`)); err != nil {
		t.Fatal(err)
	}
	writeRunInfo(dir, envOf(map[string]string{}), true, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if ri, ok := readRunInfo(root); !ok || ri.PID != os.Getpid() || !ri.Service {
		t.Fatalf("readRunInfo = %+v %v", ri, ok)
	}
	if got := agentStateFiles(filepath.Join(root, agentDirName)); len(got) != 1 || got[0] != "run" {
		t.Fatalf("서버 상태 목록 = %v, [run] 하나여야 한다(띄운 기록이 끼면 안 된다)", got)
	}
	if b, _ := os.ReadFile(filepath.Join(root, agentDirName, "run.json")); string(b) != `{"gen":7}` {
		t.Fatalf("서버 run 의 상태가 덮였다: %q", b)
	}
}

// 서비스 로그는 상한을 넘으면 비우고 한 줄을 남긴다.
func TestRotateAgentLog(t *testing.T) {
	f, err := os.OpenFile(filepath.Join(t.TempDir(), "log"), os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	if _, err := f.Write(bytes.Repeat([]byte("x"), 2048)); err != nil {
		t.Fatal(err)
	}
	if rotateAgentLog(f, 4096) {
		t.Fatal("상한 아래에서 비웠다")
	}
	if _, err := f.Write(bytes.Repeat([]byte("x"), 4096)); err != nil {
		t.Fatal(err)
	}
	if !rotateAgentLog(f, 4096) {
		t.Fatal("상한 위에서 안 비웠다")
	}
	b, _ := os.ReadFile(f.Name())
	if len(b) > 200 || !strings.Contains(string(b), "로그가 4096 바이트를 넘어 비웠다") {
		t.Fatalf("비운 뒤 로그 = %q", b)
	}
}

// 관리자 명령이 기한에 죽으면 「명령이 답한 실패(ExitError)」가 아니다 - launchd State 는 ExitError 를 「그런 서비스 없음」으로 읽는다.
func TestCtlRunDeadlineIsNotAnAnswer(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	_, err := ctlRun(ctx, "/bin/sleep", "5")
	var ee *exec.ExitError
	if err == nil || errors.As(err, &ee) {
		t.Fatalf("기한에 죽은 명령의 오류 = %v(ExitError %v), ExitError 가 아니어야 한다", err, errors.As(err, &ee))
	}
	if _, err := ctlRun(context.Background(), "/bin/sh", "-c", "exit 113"); !errors.As(err, &ee) || ee.ExitCode() != 113 {
		t.Fatalf("명령이 답한 실패 = %v, ExitError 113 이어야 한다", err)
	}
}

// ── install · uninstall(가짜 관리자) ──

// fakeCtl 은 부른 명령을 적고, 띄울 때마다 가짜 agent(agent/run + agent 잠금)를 세운다. 가짜 agent 의 판은 서비스 자리의 root 에서 읽는다
// (launch 가 root 를 타는 것과 같다).
type fakeCtl struct {
	mu       sync.Mutex
	t        *testing.T
	root     string // agent 상태 폴더
	svcDir   string // 서비스 자리(root 를 읽는다)
	calls    []string
	loaded   map[string]bool
	pid      int
	readyErr error
	loadErr  error
	noStart  bool // 띄우지 못한다(pid 없음)
	blocked  bool // 띄우지만 남(손 agent)이 잠금을 쥐어 기다린다(pid 는 있고 잠금 · agent/run 은 없다)
	release  func()
}

func newFakeCtl(t *testing.T, root string) *fakeCtl {
	c := &fakeCtl{t: t, root: root, loaded: map[string]bool{}, pid: 4000}
	t.Cleanup(func() {
		if c.release != nil {
			c.release()
		}
	})
	return c
}

func (c *fakeCtl) note(s string) { c.mu.Lock(); c.calls = append(c.calls, s); c.mu.Unlock() }
func (c *fakeCtl) callsCopy() []string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return append([]string(nil), c.calls...)
}

// spawn 은 서비스가 agent 를 새로 띄운 것을 흉내 낸다(pid 를 올리고 agent/run 을 쓴다).
func (c *fakeCtl) spawn() {
	if c.noStart {
		return
	}
	c.pid++
	if c.blocked {
		return
	}
	if c.release == nil {
		rel, held, err := agentLock(c.root, true)
		if err != nil || !held {
			c.t.Fatalf("가짜 agent 가 잠금을 못 잡았다: %v", err)
		}
		c.release = rel
	}
	dir, err := openPrivDir(c.root, agentDirName)
	if err != nil {
		c.t.Fatal(err)
	}
	defer dir.close()
	ri := agentRunInfo{V: 1, PID: c.pid, Service: true, StartedAt: time.Now().UTC().Format(time.RFC3339Nano)}
	if b, err := os.ReadFile(filepath.Join(c.svcDir, svcRoot)); err == nil {
		ri.Root = strings.TrimSpace(string(b))
		ri.Version = pluginVersionAt(ri.Root)
	}
	b, _ := json.Marshal(ri)
	_ = dir.writeAtomic(agentRunFile, b)
}

func (c *fakeCtl) Ready(context.Context) error { c.note("ready"); return c.readyErr }
func (c *fakeCtl) State(_ context.Context, label string) (bool, int, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.loaded[label] && !c.noStart {
		return true, c.pid, nil
	}
	return c.loaded[label], 0, nil
}
func (c *fakeCtl) Load(_ context.Context, label, unit string) error {
	c.note("load " + label)
	if c.loadErr != nil {
		return c.loadErr
	}
	c.mu.Lock()
	c.loaded[label] = true
	c.mu.Unlock()
	c.spawn()
	return nil
}
func (c *fakeCtl) Unload(_ context.Context, label string) error {
	c.note("unload " + label)
	c.mu.Lock()
	delete(c.loaded, label)
	c.mu.Unlock()
	return nil
}
func (c *fakeCtl) Restart(_ context.Context, label string, kill bool) error {
	c.note(fmt.Sprintf("restart %s kill=%v", label, kill))
	if kill {
		c.spawn()
	}
	return nil
}
func (c *fakeCtl) Forget(context.Context) error { c.note("forget"); return nil }

type installRig struct {
	t         *testing.T
	env       map[string]string
	home      string
	state     string
	ctl       *fakeCtl
	out       *bytes.Buffer
	scErr     error
	scEnvs    [][]envKV
	goDir     string
	holder    func() int // OS 가 말할 잠금 주인 pid(nil 이면 0 - 못 잼)
	underLock func()
}

func newInstallRig(t *testing.T, root string) *installRig {
	home, state := t.TempDir(), t.TempDir()
	r := &installRig{t: t, home: home, state: state, out: &bytes.Buffer{}, goDir: "/opt/go/bin",
		env: map[string]string{"HOME": home, "FD_STATE_DIR": state, "FD_PLUGIN_ROOT": root, "FD_TOKEN": "fdd_x"}}
	r.ctl = newFakeCtl(t, state)
	r.ctl.svcDir = r.svcDir()
	return r
}

func (r *installRig) installer() *agentInstaller {
	return &agentInstaller{get: mapGet(r.env), home: r.home, goos: "darwin", user: "tester", ctl: r.ctl, out: r.out,
		goDir: func() string { return r.goDir },
		selfcheck: func(ctx context.Context, root string, env []envKV) error {
			r.scEnvs = append(r.scEnvs, env)
			return r.scErr
		},
		holder: func(context.Context, string) int {
			if r.holder == nil {
				return 0
			}
			return r.holder()
		},
		underLock: r.underLock,
		now:       time.Now, ready: 2 * time.Second, poll: 10 * time.Millisecond}
}

func (r *installRig) install(req agentInstallReq) (int, string) {
	r.out.Reset()
	code := r.installer().install(context.Background(), req)
	return code, r.out.String()
}

func (r *installRig) uninstall() (int, string) {
	r.out.Reset()
	code := r.installer().uninstall(context.Background())
	return code, r.out.String()
}

func (r *installRig) svcDir() string {
	d, _, _ := agentServiceDir(mapGet(r.env), r.home)
	return d
}

// snapshot 은 서비스 자리 · 정의 폴더의 파일 이름 · 바이트 · 수정 시각이다(「쓰기 0」 단정).
func (r *installRig) snapshot() map[string]string {
	out := map[string]string{}
	for _, dir := range []string{r.svcDir(), filepath.Join(r.home, "Library", "LaunchAgents")} {
		ents, _ := os.ReadDir(dir)
		for _, e := range ents {
			p := filepath.Join(dir, e.Name())
			b, _ := os.ReadFile(p)
			fi, _ := os.Stat(p)
			out[p] = fmt.Sprintf("%x|%d", b, fi.ModTime().UnixNano())
		}
	}
	return out
}

func (r *installRig) label() string {
	_, suffix, _ := agentServiceDir(mapGet(r.env), r.home)
	return defaultAgentLabel("darwin", "tester", suffix)
}

// 첫 install: 기록 · launch · root · 정의를 쓰고 올린 뒤, 새로 뜬 agent(관리자 pid = agent/run 의 pid)로 준비를 잰다. 서비스 환경으로 selfcheck 를 돈다.
func TestAgentInstallFresh(t *testing.T) {
	root := fakePluginRoot(t, filepath.Join(t.TempDir(), "flightdeck"), "0.86.1", "")
	r := newInstallRig(t, root)
	code, out := r.install(agentInstallReq{})
	label := r.label()
	if code != 0 || !strings.HasPrefix(out, "AGENT_READY label="+label+" root=0.86.1 pid=4001\n") || strings.Contains(out, "그대로") {
		t.Fatalf("첫 install = %d %q", code, out)
	}
	if got := r.ctl.callsCopy(); strings.Join(got, ",") != "ready,load "+label {
		t.Fatalf("부른 명령 = %v", got)
	}
	d, err := openServiceDir(r.svcDir())
	if err != nil {
		t.Fatal(err)
	}
	defer d.close()
	rec, err := readRecord(d)
	unit := filepath.Join(r.home, "Library", "LaunchAgents", label+".plist")
	if err != nil || rec.Label != label || rec.Unit != unit || rec.Pinned || rec.Dev {
		t.Fatalf("기록 = %+v %v", rec, err)
	}
	if readSvc(t, d, svcRoot) != root {
		t.Fatal("root 가 이 판이 아니다")
	}
	for _, p := range []string{unit, d.join(svcLaunch), d.join(svcRoot), d.join(svcRecord)} {
		if fi, err := os.Stat(p); err != nil || fi.Mode().Perm() != 0o600 {
			t.Fatalf("%s 권한 = %v %v, 0600 이어야 한다", p, fi, err)
		}
	}
	if len(r.scEnvs) != 1 || r.scEnvs[0][0] != (envKV{"HOME", r.home}) || r.scEnvs[0][1].V != "/usr/bin:/bin:/usr/sbin:/sbin:/opt/go/bin" {
		t.Fatalf("사전 selfcheck 환경 = %v, 서비스 환경이어야 한다", r.scEnvs)
	}
	for _, kv := range r.scEnvs[0] {
		if kv.K == "FD_TOKEN" || kv.K == "FD_PLUGIN_ROOT" {
			t.Fatalf("서비스 환경에 %s 가 실렸다", kv.K)
		}
	}
}

// 두 번 install 은 파일 쓰기 0 · 내리기 0 · pid 그대로(kickstart 만, -k 없음) · 「(그대로)」.
func TestAgentInstallTwiceNoop(t *testing.T) {
	root := fakePluginRoot(t, filepath.Join(t.TempDir(), "flightdeck"), "0.86.1", "")
	r := newInstallRig(t, root)
	if code, out := r.install(agentInstallReq{}); code != 0 {
		t.Fatalf("첫 install = %d %q", code, out)
	}
	before := r.snapshot()
	n := len(r.ctl.callsCopy())
	code, out := r.install(agentInstallReq{})
	if code != 0 || firstOutputLine(out) != "AGENT_READY label="+r.label()+" root=0.86.1 pid=4001 (그대로)" {
		t.Fatalf("둘째 install = %d %q", code, out)
	}
	if got := r.ctl.callsCopy()[n:]; strings.Join(got, ",") != "ready,restart "+r.label()+" kill=false" {
		t.Fatalf("둘째 install 이 부른 명령 = %v", got)
	}
	after := r.snapshot()
	if fmt.Sprint(before) != fmt.Sprint(after) {
		t.Fatalf("둘째 install 이 파일을 썼다:\n%v\n%v", before, after)
	}
}

// 판이 바뀐 install 은 root 를 바꾸고 kickstart -k(도는 것을 끝내고 새 판으로).
func TestAgentInstallRootChangeRestarts(t *testing.T) {
	cache := filepath.Join(t.TempDir(), "flightdeck")
	r86, r87 := fakePluginRoot(t, cache, "0.86.1", ""), fakePluginRoot(t, cache, "0.87.0", "")
	r := newInstallRig(t, r86)
	if code, out := r.install(agentInstallReq{}); code != 0 {
		t.Fatalf("첫 install = %d %q", code, out)
	}
	n := len(r.ctl.callsCopy())
	r.env["FD_PLUGIN_ROOT"] = r87
	code, out := r.install(agentInstallReq{})
	if code != 0 || !strings.HasPrefix(out, "AGENT_READY label="+r.label()+" root=0.87.0 pid=4002\n") {
		t.Fatalf("새 판 install = %d %q", code, out)
	}
	if got := r.ctl.callsCopy()[n:]; strings.Join(got, ",") != "ready,restart "+r.label()+" kill=true" {
		t.Fatalf("새 판 install 이 부른 명령 = %v", got)
	}
}

// 사전 점검에 지면 쓰기 0 · 올리기 0: 관리자 · FD_PLUGIN_ROOT 없음 · 체크아웃(--dev 없음) · 고아 · selfcheck 짐 · 상태 폴더 거절 · --dev 를 캐시에.
func TestAgentInstallPreflightWritesNothing(t *testing.T) {
	cache := filepath.Join(t.TempDir(), "flightdeck")
	good := fakePluginRoot(t, cache, "0.86.1", "")
	orphan := fakePluginRoot(t, cache, "0.86.2", "")
	_ = os.WriteFile(filepath.Join(orphan, ".orphaned_at"), []byte("1"), 0o644)
	repo := filepath.Join(t.TempDir(), "repo")
	_ = os.MkdirAll(filepath.Join(repo, ".git"), 0o755)
	co := fakePluginRoot(t, repo, "0.86.9", "")
	for name, c := range map[string]struct {
		root string
		mod  func(*installRig)
		req  agentInstallReq
		code int
	}{
		"관리자 못 닿음":    {good, func(r *installRig) { r.ctl.readyErr = errors.New("도메인 없음") }, agentInstallReq{}, 1},
		"루트 없음":       {"", func(*installRig) {}, agentInstallReq{}, 2},
		"체크아웃":        {co, func(*installRig) {}, agentInstallReq{}, 1},
		"캐시에 --dev":   {good, func(*installRig) {}, agentInstallReq{Dev: true}, 1},
		"고아":          {orphan, func(*installRig) {}, agentInstallReq{}, 1},
		"selfcheck 짐": {good, func(r *installRig) { r.scErr = errors.New("기동에서 진다") }, agentInstallReq{}, 1},
		"상태 폴더 거절":    {good, func(r *installRig) { r.env["FD_STATE_DIR"] = filepath.Join(r.home, ".flightdeck", "x") }, agentInstallReq{}, 1},
	} {
		t.Run(name, func(t *testing.T) {
			r := newInstallRig(t, c.root)
			if c.root == "" {
				delete(r.env, "FD_PLUGIN_ROOT")
			}
			c.mod(r)
			code, out := r.install(c.req)
			if code != c.code {
				t.Fatalf("install = %d %q, %d 여야 한다", code, out, c.code)
			}
			if snap := r.snapshot(); len(snap) != 0 {
				t.Fatalf("사전 점검에 졌는데 썼다: %v", snap)
			}
			if _, err := os.Lstat(r.svcDir()); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("사전 점검에 졌는데 서비스 자리를 만들었다")
			}
			for _, call := range r.ctl.callsCopy() {
				if call != "ready" {
					t.Fatalf("사전 점검에 졌는데 관리자를 불렀다: %v", r.ctl.callsCopy())
				}
			}
		})
	}
	// 체크아웃은 --dev 면 받고 기록에 dev 를 단다
	r := newInstallRig(t, co)
	if code, out := r.install(agentInstallReq{Dev: true}); code != 0 {
		t.Fatalf("--dev install = %d %q", code, out)
	}
	d, _ := openServiceDir(r.svcDir())
	defer d.close()
	if rec, _ := readRecord(d); !rec.Dev {
		t.Fatal("--dev 기록이 없다")
	}
}

// 올리기에 져도 기록은 남는다(기록 먼저) - uninstall 이 걷는다. 정의 파일 쓰기에 져도 마찬가지다.
func TestAgentInstallLoadFailKeepsRecord(t *testing.T) {
	root := fakePluginRoot(t, filepath.Join(t.TempDir(), "flightdeck"), "0.86.1", "")
	for _, mode := range []string{"load", "unit"} {
		t.Run(mode, func(t *testing.T) {
			r := newInstallRig(t, root)
			if mode == "load" {
				r.ctl.loadErr = errors.New("bootstrap 5")
			} else if err := os.MkdirAll(filepath.Join(r.home, "Library"), 0o755); err != nil {
				t.Fatal(err)
			} else if err := os.WriteFile(filepath.Join(r.home, "Library", "LaunchAgents"), []byte("파일"), 0o600); err != nil {
				t.Fatal(err)
			}
			if code, out := r.install(agentInstallReq{}); code != 1 || !strings.HasPrefix(out, "AGENT_INSTALL_FAILED: ") {
				t.Fatalf("install = %d %q", code, out)
			}
			d, err := openServiceDir(r.svcDir())
			if err != nil {
				t.Fatal(err)
			}
			if _, err := readRecord(d); err != nil {
				t.Fatalf("실패 뒤 기록이 없다: %v", err)
			}
			d.close()
			if code, out := r.uninstall(); code != 0 || !strings.HasPrefix(out, "AGENT_UNINSTALLED") {
				t.Fatalf("uninstall = %d %q", code, out)
			}
			if _, err := os.Lstat(r.svcDir()); !errors.Is(err, os.ErrNotExist) {
				ents, _ := os.ReadDir(r.svcDir())
				t.Fatalf("uninstall 뒤 서비스 자리가 남았다: %v", ents)
			}
		})
	}
}

// 지금보다 낮은 판은 --pin 없이 못 깐다(쓰기 0). --pin 이면 깔고 훅의 올림을 멈춘다 - 고정 없이 다시 깔면 풀린다.
func TestAgentInstallDowngradeNeedsPin(t *testing.T) {
	cache := filepath.Join(t.TempDir(), "flightdeck")
	r86, r87 := fakePluginRoot(t, cache, "0.86.1", ""), fakePluginRoot(t, cache, "0.87.0", "")
	r := newInstallRig(t, r87)
	if code, out := r.install(agentInstallReq{}); code != 0 {
		t.Fatalf("install = %d %q", code, out)
	}
	before := r.snapshot()
	r.env["FD_PLUGIN_ROOT"] = r86
	if code, out := r.install(agentInstallReq{}); code != 1 || !strings.Contains(out, "--pin") {
		t.Fatalf("내림 install = %d %q", code, out)
	}
	if fmt.Sprint(before) != fmt.Sprint(r.snapshot()) {
		t.Fatal("거절한 내림이 파일을 썼다")
	}
	if code, out := r.install(agentInstallReq{Pin: true}); code != 0 {
		t.Fatalf("--pin install = %d %q", code, out)
	}
	d, _ := openServiceDir(r.svcDir())
	defer d.close()
	if rec, _ := readRecord(d); !rec.Pinned || readSvc(t, d, svcRoot) != r86 {
		t.Fatalf("고정 뒤 기록 %+v root %q", rec, readSvc(t, d, svcRoot))
	}
	env := map[string]string{"HOME": r.home, "FD_STATE_DIR": r.state, "FD_PLUGIN_ROOT": r87}
	advanceAgentService(mapGet(env), r.home, quietLog())
	if readSvc(t, d, svcNext) != "" {
		t.Fatal("고정인데 훅이 후보를 냈다")
	}
}

// 도는 agent 를 바꿀 일이 없는 install(--pin 걸기 · 풀기, doctor 가 「launch 틀이 낡았다 - fd agent install」 을 짚은 뒤)은 기록 · launch 만
// 고치고 도는 실행을 그대로 둔 채 곧 준비다 - 다시 띄우기를 기다리다 거짓 실패(「못 띄웠다 · uninstall」)를 내지 않는다.
func TestAgentInstallSameAgentRecordOnly(t *testing.T) {
	root := fakePluginRoot(t, filepath.Join(t.TempDir(), "flightdeck"), "0.86.1", "")
	r := newInstallRig(t, root)
	if code, out := r.install(agentInstallReq{}); code != 0 {
		t.Fatalf("첫 install = %d %q", code, out)
	}
	d, err := openServiceDir(r.svcDir())
	if err != nil {
		t.Fatal(err)
	}
	defer d.close()
	same := func(name string, req agentInstallReq, wantPinned bool) {
		t.Helper()
		n := len(r.ctl.callsCopy())
		code, out := r.install(req)
		if code != 0 || firstOutputLine(out) != "AGENT_READY label="+r.label()+" root=0.86.1 pid=4001 (그대로)" {
			t.Fatalf("%s install = %d %q", name, code, out)
		}
		if got := r.ctl.callsCopy()[n:]; strings.Join(got, ",") != "ready,restart "+r.label()+" kill=false" {
			t.Fatalf("%s install 이 부른 명령 = %v", name, got)
		}
		if rec, _ := readRecord(d); rec.Pinned != wantPinned {
			t.Fatalf("%s 뒤 기록 pinned = %v, %v 여야 한다", name, rec.Pinned, wantPinned)
		}
	}
	same("고정 걸기", agentInstallReq{Pin: true}, true)
	same("고정 풀기", agentInstallReq{}, false)
	// doctor 의 처방을 따른 길: launch 틀이 낡았다는 줄이 나오고, 그 처방대로 install 하면 그 줄이 사라진다
	if err := d.writeAtomic(svcLaunch, []byte("#!/bin/sh\n# flightdeck agent launch v0 - 옛 틀\n")); err != nil {
		t.Fatal(err)
	}
	const stale = "서비스 진입 스크립트(launch)가 이 판의 틀과 다르다 - fd agent install 로 다시 깐다"
	lines := func() string {
		var b []string
		for _, l := range agentHealthLines(observeAgentHealth(context.Background(), mapGet(r.env), true)) {
			b = append(b, l.Text)
		}
		return strings.Join(b, "\n")
	}
	if !strings.Contains(lines(), stale) {
		t.Fatalf("낡은 launch 인데 건강 줄에 처방이 없다:\n%s", lines())
	}
	same("launch 틀 갱신", agentInstallReq{}, false)
	if strings.Contains(lines(), stale) {
		t.Fatalf("처방대로 install 했는데 낡은 틀 줄이 남았다:\n%s", lines())
	}
}

// 첫 install 에서 손으로 띄운 agent(기록 전 옛 판 - agent/run 이 없다)가 잠금을 쥐고 있으면, 서비스는 그것을 기다리며 돌고 install 은 OS 가 말한
// 잠금 주인 pid 를 짚어 준비 줄을 낸다(거짓 실패 · 로그인 항목 안내가 아니다). doctor 첫 줄과 같은 판정(whoHoldsAgent) · 같은 말이다.
func TestAgentInstallHandAgentHoldsLock(t *testing.T) {
	root := fakePluginRoot(t, filepath.Join(t.TempDir(), "flightdeck"), "0.86.1", "")
	hold := func(r *installRig) {
		t.Helper()
		release, held, err := agentLock(r.state, true)
		if err != nil || !held {
			t.Fatalf("손 agent 잠금을 못 잡았다: %v", err)
		}
		t.Cleanup(release)
		r.ctl.blocked = true
	}
	t.Run("주인 pid 를 잰다", func(t *testing.T) {
		r := newInstallRig(t, root)
		hold(r)
		// 「기한을 안 기다린다」는 걸린 시간이 아니라 주인을 잰 횟수로 잰다(부하에서 늦음만으로 졌다): 같은 pid 를 두 번 잇달아 보면 그때
		// 돌아온다 - 기한까지 돌면 재기 간격마다 한 번씩 더 잰다.
		var asked atomic.Int32
		r.holder = func() int { asked.Add(1); return 777 }
		code, out := r.install(agentInstallReq{})
		want := "AGENT_READY label=" + r.label() + " root=0.86.1 pid=4001 - " + agentHandHolds(777) + "\n"
		if code != 0 || out != want || asked.Load() != 2 {
			t.Fatalf("손 agent 가 쥔 첫 install = %d %q(주인 재기 %d 번), %q · 두 번이어야 한다", code, out, asked.Load(), want)
		}
		f := observeAgentHealth(context.Background(), mapGet(r.env), true)
		f.Holder = 777 // doctor 가 OS 에서 잴 값
		if l := agentHealthLines(f)[0]; !l.Warn || l.Text != "fd agent 켜짐 - "+agentHandHolds(777) {
			t.Fatalf("같은 상태의 doctor 첫 줄 = %+v", l)
		}
	})
	t.Run("주인을 못 재면 기한에 그 말", func(t *testing.T) {
		r := newInstallRig(t, root)
		hold(r)
		code, out := r.install(agentInstallReq{})
		if code != 0 || !strings.HasPrefix(out, "AGENT_READY label="+r.label()+" root=0.86.1 pid=4001 - 다른 fd agent 가 이 상태 폴더를 쥐고 있다(누군지 못 쟀다") {
			t.Fatalf("주인 모르는 손 agent 의 install = %d %q", code, out)
		}
	})
	t.Run("흔들리는 주인은 확정하지 않는다", func(t *testing.T) {
		r := newInstallRig(t, root)
		hold(r)
		var n atomic.Int32
		r.holder = func() int { return 900 + int(n.Add(1)) } // 잴 때마다 다른 pid(잠깐 여는 이들) - 두 번 잇달아 같은 pid 가 아니다
		code, out := r.install(agentInstallReq{})
		if strings.Contains(out, "손으로 띄운 agent") {
			t.Fatalf("한 번 본 pid 로 손 agent 를 확정했다: %d %q", code, out)
		}
	})
	t.Run("아무도 안 쥐면 실패", func(t *testing.T) {
		r := newInstallRig(t, root)
		r.ctl.noStart = true
		if code, out := r.install(agentInstallReq{}); code != 1 || !strings.HasPrefix(out, "AGENT_INSTALL_FAILED: ") {
			t.Fatalf("못 띄운 install = %d %q", code, out)
		}
	})
}

// 정의 자리에 이 서비스가 쓰지 않은 파일(다른 앱 · 라벨 오타 · 손으로 건 옛 서비스)이 있으면 install 은 쓰기 0 · 관리자 부르기 0 으로 거절하고,
// uninstall 도 지우지 않는다. 건강 줄도 그것을 「정의만 남음」으로 짚지 않는다.
func TestAgentInstallRefusesForeignUnit(t *testing.T) {
	root := fakePluginRoot(t, filepath.Join(t.TempDir(), "flightdeck"), "0.86.1", "")
	r := newInstallRig(t, root)
	unit := filepath.Join(r.home, "Library", "LaunchAgents", r.label()+".plist")
	if err := os.MkdirAll(filepath.Dir(unit), 0o755); err != nil {
		t.Fatal(err)
	}
	foreign := []byte("<plist><dict><key>Label</key><string>" + r.label() + "</string><key>ProgramArguments</key><array><string>/usr/local/bin/other</string></array></dict></plist>\n")
	if err := os.WriteFile(unit, foreign, 0o644); err != nil {
		t.Fatal(err)
	}
	code, out := r.install(agentInstallReq{})
	if code != 1 || !strings.HasPrefix(out, "AGENT_INSTALL_FAILED: 정의 자리(") {
		t.Fatalf("남의 정의 위 install = %d %q", code, out)
	}
	if b, _ := os.ReadFile(unit); !bytes.Equal(b, foreign) {
		t.Fatal("남의 정의를 덮었다")
	}
	d, err := openServiceDir(r.svcDir())
	if err != nil {
		t.Fatal(err)
	}
	defer d.close()
	if names, _ := d.names(); len(names) > 1 || len(names) == 1 && names[0] != ".lock" {
		t.Fatalf("거절한 install 이 서비스 자리에 썼다: %v", names)
	}
	for _, call := range r.ctl.callsCopy() {
		if call != "ready" {
			t.Fatalf("거절한 install 이 관리자를 불렀다: %v", r.ctl.callsCopy())
		}
	}
	if code, out := r.uninstall(); code != 1 || !strings.HasPrefix(out, "AGENT_UNINSTALL_FAILED: 정의 자리(") {
		t.Fatalf("기록 없이 남의 정의 위 uninstall = %d %q", code, out)
	}
	if b, _ := os.ReadFile(unit); !bytes.Equal(b, foreign) {
		t.Fatal("uninstall 이 남의 정의를 지웠다")
	}
	if !unitCallsLaunch("darwin", rigLaunchdUnit(t, r), filepath.Join(r.svcDir(), svcLaunch)) || unitCallsLaunch("darwin", foreign, filepath.Join(r.svcDir(), svcLaunch)) {
		t.Fatal("우리가 쓴 정의 판정이 렌더와 어긋난다")
	}
	s := agentUnitSpec{Label: "x", Dir: r.svcDir(), Env: []envKV{{"HOME", "/h"}}}
	if b, err := renderSystemd(s); err != nil || !unitCallsLaunch("linux", b, filepath.Join(r.svcDir(), svcLaunch)) || unitCallsLaunch("linux", b, "/other/launch") {
		t.Fatalf("systemd 정의의 우리 것 판정이 렌더와 어긋난다(%v)", err)
	}
	// 건강 줄의 「정의만 남음」도 우리가 쓴 정의만이다(남의 파일에 install · uninstall 을 짚으면 둘 다 거절한다)
	_, suffix, _ := agentServiceDir(mapGet(r.env), r.home)
	here, _ := agentUnitPaths(runtime.GOOS, mapGet(r.env), r.home, defaultAgentLabel(runtime.GOOS, osUserName(), suffix))
	_ = os.Remove(unit)
	if err := os.MkdirAll(filepath.Dir(here), 0o755); err != nil {
		t.Fatal(err)
	}
	ours := rigLaunchdUnit(t, r)
	if runtime.GOOS != "darwin" {
		ours, _ = renderSystemd(s)
	}
	for _, c := range []struct {
		body []byte
		want string
	}{{foreign, ""}, {ours, here}} {
		if err := os.WriteFile(here, c.body, 0o600); err != nil {
			t.Fatal(err)
		}
		if got := observeAgentHealth(context.Background(), mapGet(r.env), true).DefOnly; got != c.want {
			t.Fatalf("정의만 남음 = %q, %q 여야 한다(본문 %q)", got, c.want, clip(string(c.body), 80))
		}
	}
}

// rigLaunchdUnit 은 rig 의 launchd 정의다.
func rigLaunchdUnit(t *testing.T, r *installRig) []byte {
	t.Helper()
	b, err := renderLaunchd(agentUnitSpec{Label: r.label(), Dir: r.svcDir(), Log: "/h/l.log", Env: []envKV{{"HOME", r.home}}})
	if err != nil {
		t.Fatal(err)
	}
	return b
}

// 서비스 PATH 에 go 가 없으면 준비 줄 뒤에 그 말을 한 줄 단다(지금은 돌지만 캐시가 지워지면 다시 못 짓는다).
func TestAgentInstallWarnsNoGo(t *testing.T) {
	root := fakePluginRoot(t, filepath.Join(t.TempDir(), "flightdeck"), "0.86.1", "")
	r := newInstallRig(t, root)
	r.goDir = ""
	code, out := r.install(agentInstallReq{})
	if code != 0 || !strings.HasPrefix(out, "AGENT_READY ") || !strings.Contains(out, "\n  서비스 PATH 에 go 가 없다 - ") {
		t.Fatalf("go 없는 install = %d %q", code, out)
	}
	r2 := newInstallRig(t, root)
	if _, out := r2.install(agentInstallReq{}); strings.Contains(out, "go 가 없다") {
		t.Fatalf("go 가 있는데 경고했다: %q", out)
	}
}

// install 과 훅의 후보 쓰기는 같은 서비스 잠금이다: install 이 잠금을 쥔 동안 친 더 높은 판의 훅은 200 ms 안에 못 잡고 건너뛴다(쓰기 0).
func TestAgentInstallAndHookShareLock(t *testing.T) {
	cache := filepath.Join(t.TempDir(), "flightdeck")
	r86, r87 := fakePluginRoot(t, cache, "0.86.1", ""), fakePluginRoot(t, cache, "0.87.0", "")
	r := newInstallRig(t, r86)
	if code, out := r.install(agentInstallReq{}); code != 0 {
		t.Fatalf("첫 install = %d %q", code, out)
	}
	hooked := false
	r.underLock = func() {
		env := map[string]string{"HOME": r.home, "FD_STATE_DIR": r.state, "FD_PLUGIN_ROOT": r87}
		done := make(chan struct{})
		go func() { defer close(done); advanceAgentService(mapGet(env), r.home, quietLog()) }()
		<-done // 훅은 다른 고루틴 - 잠금을 못 잡고 제 기한(200 ms)에 끝나야 한다
		hooked = true
	}
	if code, out := r.install(agentInstallReq{}); code != 0 || !hooked {
		t.Fatalf("둘째 install = %d %q(훅 %v)", code, out, hooked)
	}
	d, _ := openServiceDir(r.svcDir())
	defer d.close()
	if got := readSvc(t, d, svcNext); got != "" {
		t.Fatalf("install 이 잠금을 쥔 동안 훅이 후보를 썼다(%q)", got)
	}
}

// uninstall: 정의 · launch · root · 기록을 지우고 정체 · 서버별 상태 · 받는 곳은 남긴다. 두 번째는 AGENT_NOT_INSTALLED · 0.
func TestAgentUninstallKeepsIdentity(t *testing.T) {
	root := fakePluginRoot(t, filepath.Join(t.TempDir(), "flightdeck"), "0.86.1", "")
	r := newInstallRig(t, root)
	if code, out := r.install(agentInstallReq{}); code != 0 {
		t.Fatalf("install = %d %q", code, out)
	}
	keep := []string{filepath.Join(r.state, agentDirName, "id"), filepath.Join(r.state, agentDirName, "main.json"), filepath.Join(r.state, sessionsDirName, "main", "cc.json")}
	for _, p := range keep {
		_ = os.MkdirAll(filepath.Dir(p), 0o700)
		if err := os.WriteFile(p, []byte("{}"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	unit := filepath.Join(r.home, "Library", "LaunchAgents", r.label()+".plist")
	code, out := r.uninstall()
	if code != 0 || !strings.HasPrefix(out, "AGENT_UNINSTALLED label="+r.label()+"\n") || !strings.Contains(out, "남긴 것") {
		t.Fatalf("uninstall = %d %q", code, out)
	}
	if _, err := os.Lstat(unit); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("정의 파일이 남았다")
	}
	if _, err := os.Lstat(r.svcDir()); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("서비스 자리가 남았다")
	}
	for _, p := range keep {
		if _, err := os.Stat(p); err != nil {
			t.Fatalf("남겨야 할 %s 를 지웠다", p)
		}
	}
	n := len(r.ctl.callsCopy())
	if code, out := r.uninstall(); code != 0 || out != "AGENT_NOT_INSTALLED\n" || len(r.ctl.callsCopy()) != n {
		t.Fatalf("둘째 uninstall = %d %q(부른 명령 %v)", code, out, r.ctl.callsCopy()[n:])
	}
}

// 기록의 정의 자리가 지금 규칙의 자리와 다르면 아무것도 안 지운다.
func TestAgentUninstallRefusesForeignRecordPath(t *testing.T) {
	root := fakePluginRoot(t, filepath.Join(t.TempDir(), "flightdeck"), "0.86.1", "")
	r := newInstallRig(t, root)
	foreign := filepath.Join(t.TempDir(), "someone-elses.plist")
	_ = os.WriteFile(foreign, []byte("x"), 0o600)
	seedService(t, r.env, root, agentServiceRecord{V: 1, OS: "darwin", Label: r.label(), Unit: foreign, InstalledAt: "x"})
	before := r.snapshot()
	if code, out := r.uninstall(); code != 1 || !strings.HasPrefix(out, "AGENT_UNINSTALL_FAILED: ") {
		t.Fatalf("uninstall = %d %q", code, out)
	}
	if _, err := os.Stat(foreign); err != nil || fmt.Sprint(before) != fmt.Sprint(r.snapshot()) {
		t.Fatal("남의 자리를 가리키는 기록인데 지웠다")
	}
}

// ── 문구 ──

// 배너 꼬리 · doctor 줄 · setup 절이 한 관측에서 나온다. 배너는 받는 세션 ∧ 기기 토큰 ∧ 꺼짐일 때만.
func TestAgentHealthLines(t *testing.T) {
	rec := agentServiceRecord{V: 1, Label: "com.u.flightdeck-agent", Log: "/h/Library/Logs/x.log"}
	on := agentHealthFacts{Supported: true, Running: true, RunOK: true, Run: agentRunInfo{V: 1, PID: 4001, Service: true, Version: "0.86.1"}, Installed: true, Rec: rec}
	on.Root.Path, on.Root.Version, on.Root.Healthy = "/c/0.86.1", "0.86.1", true
	off := on
	off.Running, off.RunOK, off.Run = false, false, agentRunInfo{}
	none := agentHealthFacts{Supported: true}

	// 배너
	for _, c := range []struct {
		name             string
		f                agentHealthFacts
		receiver, device bool
		want             string
	}{
		{"켜짐", on, true, true, ""},
		{"안 깔림", none, true, true, " · fd agent 꺼짐 - 이 기기 세션에 보드 알림이 안 울린다(한 번: fd agent install)"},
		{"공용 토큰", none, true, false, ""},
		{"받는 세션 아님", none, false, true, ""},
		{"지원 없음", agentHealthFacts{}, true, true, ""},
		{"깔림 꺼짐", off, true, true, " · fd agent 꺼짐 - 서비스는 깔렸는데 안 돈다(fd agent status)"},
		{"다시 뜨는 중", func() agentHealthFacts { f := off; f.Ctl = "loaded"; return f }(), true, true, " · fd agent 다시 뜨는 중(서비스 com.u.flightdeck-agent - 안 뜨면 fd agent status)"},
		{"정의만", agentHealthFacts{Supported: true, DefOnly: "/u"}, true, true, " · fd agent 꺼짐 - 서비스 정의만 남았다(fd agent install)"},
	} {
		if got := agentBannerTail(c.f, c.receiver, c.device); got != c.want {
			t.Errorf("배너 %s = %q, %q 여야 한다", c.name, got, c.want)
		}
	}
	// doctor · status 줄
	texts := func(f agentHealthFacts) string {
		var b []string
		for _, l := range agentHealthLines(f) {
			b = append(b, map[bool]string{true: "! ", false: ""}[l.Warn]+l.Text)
		}
		return strings.Join(b, "\n")
	}
	for _, c := range []struct {
		name string
		f    agentHealthFacts
		want string
	}{
		{"켜짐 서비스", on, "fd agent 켜짐 - 서비스 com.u.flightdeck-agent · 판 0.86.1"},
		{"안 깔림", none, "! " + agentOffNotInstalled},
		{"깔림 꺼짐", off, "! fd agent 꺼짐 - 서비스 com.u.flightdeck-agent 이 깔렸는데 안 돈다(로그 /h/Library/Logs/x.log)"},
		{"손 agent", agentHealthFacts{Supported: true, Running: true, RunOK: true, Run: agentRunInfo{V: 1, PID: 55}}, "fd agent 켜짐 - 손으로 띄움(pid 55 · fd agent status 로 서버마다 본다)"},
		{"검증 실패", func() agentHealthFacts {
			f := on
			f.Failed = agentFailRec{V: 1, Root: "/c/0.87.0", Version: "0.87.0", Why: "기동에서 진다"}
			return f
		}(), "fd agent 켜짐 - 서비스 com.u.flightdeck-agent · 판 0.86.1\n! 새 판 0.87.0 이 검증에 졌다 - 옛 판으로 돈다(기동에서 진다) · 다시 재려면 그 판의 세션에서 fd agent install"},
		{"설치본이 더 높다", func() agentHealthFacts { f := on; f.CacheVersion = "0.87.0"; return f }(),
			"fd agent 켜짐 - 서비스 com.u.flightdeck-agent · 판 0.86.1\nfd agent 판 0.86.1 < 설치본 0.87.0 - 새 세션을 열면 넘어간다"},
		{"설치본이 검증에 진 판", func() agentHealthFacts {
			f := on
			f.CacheVersion = "0.87.0"
			f.Failed = agentFailRec{V: 1, Root: "/c/0.87.0", Version: "0.87.0", Why: "기동에서 진다"}
			return f
		}(), "fd agent 켜짐 - 서비스 com.u.flightdeck-agent · 판 0.86.1\n! 새 판 0.87.0 이 검증에 졌다 - 옛 판으로 돈다(기동에서 진다) · 다시 재려면 그 판의 세션에서 fd agent install"},
		{"꺼짐 + 검증 실패", func() agentHealthFacts {
			f := off
			f.Failed = agentFailRec{V: 1, Root: "/c/0.87.0", Version: "0.87.0", Why: "기동에서 진다"}
			return f
		}(), "! fd agent 꺼짐 - 서비스 com.u.flightdeck-agent 이 깔렸는데 안 돈다(로그 /h/Library/Logs/x.log)\n! 새 판 0.87.0 이 검증에 졌다(기동에서 진다) · 다시 재려면 그 판의 세션에서 fd agent install"},
		{"root 깨짐", func() agentHealthFacts { f := off; f.Root.Healthy = false; return f }(),
			"! fd agent 꺼짐 - 서비스 com.u.flightdeck-agent 이 깔렸는데 안 돈다(로그 /h/Library/Logs/x.log)\n! 서비스가 가리키는 판이 없다(/c/0.86.1) - 세션을 하나 열면 훅이 새 판을 후보로 내고, 아니면 fd agent install"},
		{"낡은 틀", func() agentHealthFacts { f := on; f.StaleTmpl = true; return f }(),
			"fd agent 켜짐 - 서비스 com.u.flightdeck-agent · 판 0.86.1\n! 서비스 진입 스크립트(launch)가 이 판의 틀과 다르다 - fd agent install 로 다시 깐다"},
		{"후보 대기", func() agentHealthFacts { f := on; f.Next.Path, f.Next.Version = "/c/0.87.0", "0.87.0"; return f }(),
			"fd agent 켜짐 - 서비스 com.u.flightdeck-agent · 판 0.86.1\n판 넘김 대기 - 후보 0.87.0(도는 agent 가 30초 안에 잰다)"},
		{"꺼짐 + 후보 대기", func() agentHealthFacts { f := off; f.Next.Path, f.Next.Version = "/c/0.87.0", "0.87.0"; return f }(),
			"! fd agent 꺼짐 - 서비스 com.u.flightdeck-agent 이 깔렸는데 안 돈다(로그 /h/Library/Logs/x.log)\n판 넘김 대기 - 후보 0.87.0(다음에 뜰 때 잰다)"},
		{"root 이하 판의 실패 기록", func() agentHealthFacts {
			f := on
			f.Failed = agentFailRec{V: 1, Root: "/c/0.86.0", Version: "0.86.0", Why: "기동에서 진다"}
			return f
		}(), "fd agent 켜짐 - 서비스 com.u.flightdeck-agent · 판 0.86.1"},
		{"root 와 같은 판의 실패 기록(다른 자리)", func() agentHealthFacts {
			f := on
			f.Failed = agentFailRec{V: 1, Root: "/other/0.86.1", Version: "0.86.1", Why: "기동에서 진다"}
			return f
		}(), "fd agent 켜짐 - 서비스 com.u.flightdeck-agent · 판 0.86.1"},
		{"고정 + root 깨짐", func() agentHealthFacts { f := off; f.Root.Healthy = false; f.Rec.Pinned = true; return f }(),
			"! fd agent 꺼짐 - 서비스 com.u.flightdeck-agent 이 깔렸는데 안 돈다(로그 /h/Library/Logs/x.log)\n! 서비스가 가리키는 판이 없다(/c/0.86.1) - 고정(--pin · --dev)이라 훅이 안 고친다, fd agent install 로 다시 건다\n서비스 판이 0.86.1 에 고정됐다(--pin) - 훅이 판을 안 올린다(풀기: 고정 없이 fd agent install)"},
		{"손 agent(기록 없음) + 서비스 깔림", func() agentHealthFacts { f := off; f.Running, f.Holder = true, 777; return f }(),
			"! fd agent 켜짐 - 손으로 띄운 agent(pid 777)가 돈다 - 내리면 서비스가 이어받는다"},
		{"낡은 서비스 기록 + 다른 주인", func() agentHealthFacts { f := on; f.Run.PID, f.Holder = 10, 777; return f }(),
			"! fd agent 켜짐 - 손으로 띄운 agent(pid 777)가 돈다 - 내리면 서비스가 이어받는다"},
		{"서비스 관리자 없는 유닉스 · 꺼짐", agentHealthFacts{Supported: true, NoCtl: true}, "! " + agentOffNoService},
		{"서비스 관리자 없는 유닉스 · 켜짐", agentHealthFacts{Supported: true, NoCtl: true, Running: true}, "fd agent 켜짐(fd agent status 로 서버마다 본다)"},
		{"초인종 못 울리는 플랫폼", agentHealthFacts{}, "fd agent - 이 플랫폼에서는 초인종(유닉스 소켓)을 못 울린다"},
	} {
		if got := texts(c.f); got != c.want {
			t.Errorf("줄 %s =\n%s\n여야 한다\n%s", c.name, got, c.want)
		}
	}
	// setup 절
	if s := RenderAgentSetup(none, true); !strings.Contains(s, "$ fd agent install") {
		t.Errorf("안 깔린 setup 절 = %q", s)
	}
	if s := RenderAgentSetup(none, false); s != "" {
		t.Errorf("기기 토큰 없는 setup 절 = %q, 비어야 한다", s)
	}
	if s := RenderAgentSetup(on, true); !strings.Contains(s, "✓ fd agent 켜짐") || strings.Contains(s, "$ fd agent install") {
		t.Errorf("켜진 setup 절 = %q", s)
	}
	// 서비스 관리자가 없는 유닉스: install 을 짚는 배너 · setup 절을 내지 않는다
	if got := agentBannerTail(agentHealthFacts{Supported: true, NoCtl: true}, true, true); got != "" {
		t.Errorf("서비스 관리자 없는 배너 = %q, 비어야 한다", got)
	}
	if got := RenderAgentSetup(agentHealthFacts{Supported: true, NoCtl: true}, true); got != "" {
		t.Errorf("서비스 관리자 없는 setup 절 = %q, 비어야 한다", got)
	}
}

// 잠금 주인 판정 하나(whoHoldsAgent): OS 가 말한 주인 · 관리자 pid · 띄운 기록을 맞댄다 - doctor(관리자 0)와 install(관리자 pid)이 같이 쓴다.
func TestWhoHoldsAgent(t *testing.T) {
	svc := agentRunInfo{V: 1, PID: 10, Service: true}
	hand := agentRunInfo{V: 1, PID: 20}
	for _, c := range []struct {
		name        string
		held        bool
		run         agentRunInfo
		runOK       bool
		holder, mgr int
		want        agentHolder
		wantPID     int
	}{
		{"안 쥠", false, svc, true, 10, 10, holderNone, 0},
		{"관리자 pid 가 쥠(기록 늦음)", true, agentRunInfo{}, false, 10, 10, holderService, 10},
		{"관리자 pid 를 기록이 짚음(주인 못 잼)", true, svc, true, 0, 10, holderService, 10},
		{"기록 없는 주인 - 기록 전 옛 판 손 실행", true, agentRunInfo{}, false, 777, 10, holderHand, 777},
		{"낡은 서비스 기록 · 다른 주인", true, svc, true, 777, 11, holderHand, 777},
		{"손 기록이 주인", true, hand, true, 20, 11, holderHand, 20},
		{"서비스 기록이 주인(doctor)", true, svc, true, 10, 0, holderService, 10},
		{"주인 못 잼 · 손 기록", true, hand, true, 0, 11, holderHand, 20},
		{"주인 못 잼 · 기록 없음", true, agentRunInfo{}, false, 0, 11, holderUnknown, 0},
		{"주인 못 잼 · 낡은 서비스 기록(관리자 다름)", true, svc, true, 0, 11, holderUnknown, 0},
		{"주인 못 잼 · 서비스 기록(doctor)", true, svc, true, 0, 0, holderService, 10},
	} {
		if got, pid := whoHoldsAgent(c.held, c.run, c.runOK, c.holder, c.mgr); got != c.want || pid != c.wantPID {
			t.Errorf("%s: = %v pid %d, %v pid %d 여야 한다", c.name, got, pid, c.want, c.wantPID)
		}
	}
}

// OS 의 잠금 주인 읽기: /proc/locks 는 그 (장치, inode) 의 FLOCK 쓰기 잠금 주인(기다리는 줄 뺌), lsof 는 연 프로세스가 하나일 때만.
func TestAgentLockHolderParse(t *testing.T) {
	dev := uint64(0xfd<<8 | 0x01) // major fd · minor 01
	locks := "1: POSIX  ADVISORY  WRITE 11 fd:01:5678 0 EOF\n" +
		"2: FLOCK  ADVISORY  WRITE 4242 fd:01:5678 0 EOF\n" +
		"2: -> FLOCK  ADVISORY  WRITE 4343 fd:01:5678 0 EOF\n" +
		"3: FLOCK  ADVISORY  WRITE 99 08:01:5678 0 EOF\n" +
		"4: FLOCK  ADVISORY  WRITE 98 fd:01:56789 0 EOF\n"
	if got := holderFromProcLocks(locks, dev, 5678); got != 4242 {
		t.Fatalf("/proc/locks 주인 = %d, 4242 여야 한다", got)
	}
	if got := holderFromProcLocks(locks+"5: FLOCK  ADVISORY  WRITE 4444 fd:01:5678 0 EOF\n", dev, 5678); got != 0 {
		t.Fatalf("주인이 둘인 /proc/locks = %d, 0(모름)이어야 한다", got)
	}
	big := uint64(0x103)<<8 | 0x02 | uint64(0x1000)<<32 // major 0x1103(12 비트 넘음) · minor 02
	if got := holderFromProcLocks("1: FLOCK  ADVISORY  WRITE 7 1103:02:9 0 EOF\n", big, 9); got != 7 {
		t.Fatalf("큰 major 의 /proc/locks 주인 = %d, 7 이어야 한다", got)
	}
	for out, want := range map[string]int{"p4242\nf3\n": 4242, "p4242\nf3\nf4\n": 4242, "p4242\nf3\np5\nf3\n": 0, "": 0, "px\n": 0} {
		if got := holderFromLsof(out); got != want {
			t.Errorf("lsof %q = %d, %d 여야 한다", out, got, want)
		}
	}
}

// 실제 OS 에서: 이 프로세스가 agent 잠금을 쥐면 주인 pid 는 이 프로세스다(linux /proc/locks · darwin lsof).
func TestAgentLockHolderLive(t *testing.T) {
	switch runtime.GOOS {
	case "linux":
	case "darwin":
		if _, err := os.Stat("/usr/sbin/lsof"); err != nil {
			t.Skip("lsof 가 없다")
		}
	default:
		t.Skip("이 플랫폼은 잠금 주인을 안 잰다")
	}
	liveLockHolder(t)
	state := t.TempDir()
	if got := agentLockHolder(context.Background(), state); got != 0 {
		t.Fatalf("잠금 파일이 없는데 주인 %d", got)
	}
	release, held, err := agentLock(state, true)
	if err != nil || !held {
		t.Fatalf("잠금을 못 잡았다: %v", err)
	}
	if got := agentLockHolder(context.Background(), state); got != os.Getpid() {
		t.Fatalf("잠금 주인 = %d, 이 프로세스 %d 여야 한다", got, os.Getpid())
	}
	release()
}

// liveLockHolder 는 잠금 주인 재기(lockHolderRun)를 제품과 같은 실행 · 출력 처리(ctlRunWithin)로 부르되 기한만 시험 -timeout 보다 길게
// 끼운다. darwin lsof 는 모든 프로세스를 훑어 부하에서 수 초, 드물게 1분 넘게도 걸린다 - 잠금 주인을 OS 가 말하는지 재는 시험이 그 늦음을
// 「모름」으로 읽어 지지 않게 한다. 기한 넘김의 갈래(모름)는 순수 함수(whoHoldsAgent)의 시험이 잰다.
func liveLockHolder(t *testing.T) {
	t.Helper()
	old := lockHolderRun
	lockHolderRun = func(ctx context.Context, name string, args ...string) (string, error) {
		return ctlRunWithin(ctx, time.Hour, name, args...)
	}
	t.Cleanup(func() { lockHolderRun = old })
}

// 받는 곳 끝 표지는 모든 사유에, 카드 닫기는 clear 만(matcher 를 없앤 뒤 코드가 유일한 거름이다).
// FD_LANG=en: 건강 줄 · 배너 꼬리 · setup 절의 모든 갈래가 한글 0자다(표가 문장을 빗나가면 그 줄만 한국어로 돌아온다).
func TestAgentHealthEnglish(t *testing.T) {
	rec := agentServiceRecord{V: 1, Label: "com.u.flightdeck-agent", Log: "/h/Library/Logs/x.log"}
	root := judge.AgentRootSide{Path: "/c/0.86.1", Version: "0.86.1", Healthy: true}
	on := agentHealthFacts{Supported: true, Running: true, RunOK: true, Run: agentRunInfo{V: 1, PID: 4001, Service: true, Version: "0.86.1", Root: "/r/x"},
		Installed: true, Rec: rec, Root: root, CacheVersion: "0.87.0"}
	all := []agentHealthFacts{
		{}, {Supported: true}, {Supported: true, DefOnly: "/h/Library/LaunchAgents/x.plist"},
		{Supported: true, Running: true}, {Supported: true, Running: true, RunOK: true, Run: agentRunInfo{V: 1}},
		{Supported: true, Installed: true, Rec: rec, Root: root, Ctl: "loaded"}, {Supported: true, Installed: true, Rec: rec, Root: root, Ctl: "unloaded"},
	}
	full := on
	full.RunCheckout, full.StaleTmpl = true, true
	full.Root.Healthy = false
	full.Rec.Dev, full.Rec.Pinned = true, true
	full.Failed = agentFailRec{V: 1, Root: "/c/0.88.0", Version: "0.88.0", Why: "exit status 1"}
	full.Next = judge.AgentRootSide{Path: "/c/0.87.0", Version: "0.87.0", Healthy: true}
	off := full
	off.Running, off.RunOK = false, false
	cache := on
	cache.Root.Healthy = true
	handInst := off
	handInst.Running, handInst.Holder = true, 777
	pinBroken := off
	pinBroken.Rec.Pinned, pinBroken.Root.Healthy, pinBroken.Failed = true, false, agentFailRec{}
	all = append(all, on, full, off, cache, handInst, pinBroken,
		agentHealthFacts{Supported: true, Running: true, RunOK: true, Run: agentRunInfo{V: 1, PID: 55}},
		agentHealthFacts{Supported: true, NoCtl: true}, agentHealthFacts{Supported: true, NoCtl: true, Running: true})
	n := 0
	for _, f := range all {
		var texts []string
		for _, l := range agentHealthLines(f) {
			texts = append(texts, l.Text)
		}
		texts = append(texts, agentBannerTail(f, true, true), RenderAgentSetup(f, true))
		for _, ko := range texts {
			for _, line := range strings.Split(ko, "\n") {
				if line == "" {
					continue
				}
				n++
				if en := lang.English.Text(line); lang.HasHangul(en) {
					t.Errorf("영어로 안 옮겨졌다: %q → %q", line, en)
				}
			}
		}
	}
	if n < 25 {
		t.Fatalf("잰 줄이 %d 줄뿐이다 - 갈래가 빠졌다", n)
	}
	// install 의 준비 · 보탬 줄
	for _, line := range []string{
		"AGENT_READY label=com.u.flightdeck-agent root=0.86.1 pid=4001 - " + agentHandHolds(777),
		"AGENT_READY label=com.u.flightdeck-agent root=0.86.1 pid=4001 - 다른 fd agent 가 이 상태 폴더를 쥐고 있다(누군지 못 쟀다 - 옛 판 손 실행일 수 있다), 내리면 서비스가 이어받는다",
		"  서비스 PATH 에 go 가 없다 - 캐시가 지워져 바이너리를 다시 지어야 할 때 서비스가 못 짓는다(go 를 PATH 에 두고 다시 fd agent install)",
	} {
		if en := lang.English.Text(line); lang.HasHangul(en) {
			t.Errorf("영어로 안 옮겨졌다: %q → %q", line, en)
		}
	}
}

// 실제 SessionStart 훅의 첫 줄 꼬리: 받는 세션이어도 그 서버 토큰이 기기 토큰일 때만 fd agent 꺼짐을 단다(공용 토큰 · 무인증 원장에서는
// agent 가 안 돌므로 「한 번: fd agent install」이 거짓 처방이다).
func TestHookBannerTailNeedsDeviceToken(t *testing.T) {
	h := newHarness(t)
	s := newFakeSock(t, filepath.Join(shortDir(t), "c.sock"))
	if err := SaveConfig(filepath.Join(h.state, "config.json"), Config{Servers: []ServerEntry{{Name: agentTestServer, URL: h.srv.URL}}}); err != nil {
		t.Fatal(err)
	}
	const tail = "fd agent 꺼짐 - 이 기기 세션에 보드 알림이 안 울린다(한 번: fd agent install)"
	for _, c := range []struct {
		name, token string
		want        bool
	}{{"토큰 없음", "", false}, {"공용 토큰", "shared-of-the-transition", false}, {"기기 토큰", agentTestToken, true}} {
		env := inboxEnv(h, map[string]string{EnvMessagingSocket: s.path, "CLAUDE_CODE_SESSION_ID": "cc-one", "FD_TOKEN": c.token})
		raw, _ := json.Marshal(map[string]any{"hook_event_name": "SessionStart", "source": "startup", "session_id": "cc-one", "cwd": "/tmp"})
		code, out := h.runEnv(env, string(raw), "hook", "session-start", "--harness", "claude")
		if code != 0 {
			t.Fatalf("%s: 훅 종료 %d: %s", c.name, code, out)
		}
		if got := strings.Contains(out, tail); got != c.want {
			t.Fatalf("%s: 꺼짐 꼬리 %v, %v 여야 한다: %s", c.name, got, c.want, clip(out, 600))
		}
	}
}

func TestSessionEndEndMarkerEveryReason(t *testing.T) {
	for _, reason := range []string{"clear", "resume", "logout", "prompt_input_exit", "other", ""} {
		t.Run("사유="+reason, func(t *testing.T) {
			h := newHarness(t)
			s := newFakeSock(t, filepath.Join(shortDir(t), "c.sock"))
			if err := SaveConfig(filepath.Join(h.state, "config.json"), Config{Servers: []ServerEntry{{Name: agentTestServer, URL: h.srv.URL}}}); err != nil {
				t.Fatal(err)
			}
			env := inboxEnv(h, map[string]string{EnvMessagingSocket: s.path, "CLAUDE_CODE_SESSION_ID": "cc-one"})
			hook := func(event string, payload map[string]any) {
				payload["session_id"], payload["cwd"] = "cc-one", "/tmp"
				raw, _ := json.Marshal(payload)
				if code, out := h.runEnv(env, string(raw), "hook", event, "--harness", "claude"); code != 0 {
					t.Fatalf("%s 종료 %d: %s", event, code, out)
				}
			}
			hook("session-start", map[string]any{"hook_event_name": "SessionStart", "source": "startup"})
			if live := len(h.liveSessions()); live != 1 {
				t.Fatalf("시작 뒤 살아 있는 카드 %d", live)
			}
			hook("session-end", map[string]any{"hook_event_name": "SessionEnd", "reason": reason})
			if regs := newRegRig(t, h.state).regs(); !regs["cc-one"].ended() {
				t.Fatalf("사유 %q 뒤 받는 곳 = %+v, 끝 표지여야 한다", reason, regs)
			}
			wantLive := 1
			if reason == "clear" {
				wantLive = 0
			}
			if live := len(h.liveSessions()); live != wantLive {
				t.Fatalf("사유 %q 뒤 살아 있는 카드 %d, %d 여야 한다", reason, live, wantLive)
			}
		})
	}
}
