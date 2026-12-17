package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// 이 파일이 지키는 것은 **하네스 자신**이다.
//
// 시험 하네스가 환경 축을 한 값에 못박으면, 그 축의 결함은 전 시험 초록 상태로 산다 —
// 시험이 그 갈래를 원리적으로 평가하지 않기 때문이다. 실제로 그렇게 살았다:
// 머신 id 가 채널마다 갈려 한 세션이 보드에 카드 세 장으로 떴는데(306f9b7), 그때까지
// 전 시험이 초록이었던 이유가 harness 의 FD_STATE_DIR 고정이다.
//
// 그래서 축을 푸는 정식 갈래(unpinnedEnv)를 뒀고, 여기서 **그 갈래가 제 일을 하는지**와
// **더 큰 사고를 새로 열지 않는지**를 함께 단정한다.

// 비시험 코드가 읽는 환경 키 전수(2026-08-04 조사, 2026-09-24 에 코드 훑기로 채움).
//
// ★ 목록을 여기 박아 두는 이유는 **새 축이 생겼을 때 알아채기 위해서**다.
// 코드가 새 환경 키를 읽기 시작하면 TestEveryEnvKeyTheCodeReadsIsInventoried(env_axis_scan_test.go)
// 가 비시험 코드의 문자열 리터럴을 훑어 빨개지고, 그때 "하네스가 이 축도 고정하는가 / 고정하면
// 무엇이 안 보이게 되는가"를 한 번은 묻게 된다. 묻지 않으면 다음 사각은 다음 사고로만 드러난다.
// (2026-09-24 전까지 이 약속은 거짓이었다 — 하네스 키 ⊆ 목록만 봐서 codex 축 넷이 목록 없이 들어왔다.)
//
// ★ 하네스가 고정하지 않은 키는 **없는 값**으로 결정적이다 — envOf 는 닫힌 맵이라 프로세스 환경을
// 안 물려받는다. 그래서 CODEX_* 가 없는 하네스는 늘 Claude Code 갈래를 돈다. codex 갈래를 보려면
// 그 키를 넣은 env 로 따로 돌려라(고정하면 Claude Code 갈래가 안 보이게 된다).
//
// FD_TEST_PG 는 시험 도우미 패키지(store/storetest)만 읽는다. 실행 파일에는 안 실리고, 시험 DB 서버
// 주소라 하네스(envOf)가 고정할 축이 아니다 — 도우미가 프로세스 환경에서 직접 읽는다.
//
// FD_TEST_CLOCK_FILE · FD_TEST_PLAN_DROP 은 실기동 시험용 끼움 자리(시계 · 계획 신호 버리기)다. 빌드 꼬리표 fdlivetest 로 지은
// fd serve 만 읽고 보통 빌드에는 안 실린다 - 하네스가 고정할 축이 아니다(없는 값이 보통 빌드와 같다).
//
// SSL_CERT_FILE · SSL_CERT_DIR · XDG_CONFIG_HOME 은 fd agent install 만 읽는다 - 앞 둘은 사용자 서비스 환경에 옮겨 싣는 값(허용 목록,
// 서비스가 이 기기 인증서 설정을 그대로 받게), 뒤는 systemd 사용자 단위 자리다. 하네스는 안 고정한다 - 없으면 시스템 인증서 · ~/.config 다.
//
// FD_ATTACH · FD_ATTACH_TIMEOUT 은 기기 쪽 자동 첨부의 스위치와 예산이다. 하네스는 안 고정한다 - 없는 값이 꺼짐(오늘과 같은 바이트)이고,
// 첨부 시험은 자기 env 에 켜서 잰다.
//
// FD_OBS_SHADOW · FD_OBS_SHADOW_EVERY 는 fd serve 의 관측 그림자 스위치와 추출 칸이다. 하네스는 안 고정한다 - 없는 값이 꺼짐(그림자
// 일꾼 · 붙잡기 · git 0)이고, 그림자 시험은 서비스 옵션으로 켜서 잰다.
//
// FD_AUTO_REGISTER 는 fd serve 의 세션 열기 자동 등록 깃발이다. 하네스는 안 고정한다 - 없는 값이 기본(켬 - 지금 동작)이고, 깃발 시험은
// 서비스 옵션으로 끄고 잰다.
//
// FD_GIT_READER 는 fd serve 의 관측 리더 깃발이다. 하네스는 안 고정한다 - 없는 값이 기본(마운트 - 지금 동작)이고, 깃발 시험은 서비스
// 옵션으로 켜서 잰다.
//
// FD_HUMAN_DRIVEN · FD_HUMAN_WRAPPERS 는 사람 손 판정의 끄는 손잡이와 래퍼 짝 더하기다(human.go). 하네스는 안 고정한다 - 없는 값이
// 기본(켬 · 기본 짝)이고, 손잡이 시험은 자기 env 에 넣어 잰다.
//
// FD_MAIN_TREE_GUARD 는 주 트리 막기 훅의 끄는 깃발이다(hook_main_tree.go). 하네스는 안 고정한다 - 없는 값이 켬이고, 막기는 묶인 저장소의
// 주 트리에만 걸리므로 하네스 시험의 편집에 닿지 않는다. 깃발 시험은 자기 env 에 넣어 잰다.
var knownEnvAxes = []string{
	"CLAUDE_CODE_ENTRYPOINT", "CLAUDE_CODE_MESSAGING_SOCKET", "CLAUDE_CODE_SESSION_ATTENDED",
	"CLAUDE_CODE_SESSION_ID", "CLAUDE_CODE_SSE_PORT", "CLAUDE_CONFIG_DIR",
	"CLAUDE_ENV_FILE", "CLAUDE_PID", "CLAUDE_PLUGIN_DATA", "CLAUDE_PLUGIN_ROOT", "CLAUDE_PROJECT_DIR",
	"CODEX_SANDBOX", "CODEX_SANDBOX_NETWORK_DISABLED", "CODEX_SESSION_ID", "CODEX_THREAD_ID",
	"FD_ADDR", "FD_ALLOWED_HOSTS", "FD_ATTACH", "FD_ATTACH_DIR", "FD_ATTACH_FILE_MAX", "FD_ATTACH_IMAGE_MAX", "FD_ATTACH_QUOTA", "FD_ATTACH_TIMEOUT", "FD_ATTACH_VIDEO_MAX", "FD_AUTH", "FD_AUTO_REGISTER", "FD_BACKUP_DIR", "FD_DB", "FD_DUMP_TIMEOUT", "FD_FOLLOWUP_SINK", "FD_GIT_READER", "FD_HUMAN_DRIVEN", "FD_HUMAN_WRAPPERS", "FD_INSECURE_HTTP", "FD_LANG", "FD_LEDGER", "FD_LOG", "FD_MAIN_TREE_GUARD", "FD_OBSERVE", "FD_OBS_SHADOW", "FD_OBS_SHADOW_EVERY", "FD_PLUGIN_ROOT", "FD_PROJECT", "FD_SESSION", "FD_STATE_DIR",
	"FD_TEST_ATTACH_SWEEP", "FD_TEST_CLOCK_FILE", "FD_TEST_PG", "FD_TEST_PLAN_DROP", "FD_TIMEOUT", "FD_TLS", "FD_TLS_CERT", "FD_TLS_KEY", "FD_TOKEN", "FD_TRUSTED_PROXY", "FD_URL", "FD_WORKTREE",
	"HOME", "PATH", "SSL_CERT_DIR", "SSL_CERT_FILE", "USER", "XDG_CONFIG_HOME", "XDG_STATE_HOME",
}

// ★ 이 시험의 핵심. 축을 푸는 것 자체보다 **푸는 순간 열리는 문**이 위험하다.
//
// FD_STATE_DIR 를 빼면 MachineIDPath 의 둘째 가지(~/.flightdeck/machine-id)가 열리고,
// homeDir 은 주입된 HOME 이 없으면 os.UserHomeDir() 로 떨어진다 — 그것은 **프로세스
// 환경**이라 시험이 못 바꾼다. 즉 HOME 없이 축만 풀면 시험이 사용자의 진짜 홈에
// machine-id 를 읽고 쓴다. 지금 그 문을 막고 있는 유일한 것이 다름 아닌 그 고정이었다.
//
// 맵에 "HOME" 키가 있는지를 보는 것으로는 부족하다 — 실제로 위험한 것은 **합성 결과**인
// machine-id 경로이므로 그것을 계산해서 단정한다.
func TestUnpinnedEnvNeverReachesTheRealHome(t *testing.T) {
	h := newHarness(t)
	env := h.unpinnedEnv(nil)

	realHome, err := os.UserHomeDir()
	if err != nil || strings.TrimSpace(realHome) == "" {
		t.Skipf("이 머신에서 진짜 홈을 못 읽어 대조가 성립하지 않는다: %v", err)
	}

	// ── 대조가 성립했는지 먼저 단정한다 ─────────────────────────────────────
	// 축이 안 풀렸으면 아래 검사는 "위험한 가지에 아예 안 갔다"를 보는 것이라 무의미하다.
	if _, pinned := env["FD_STATE_DIR"]; pinned {
		t.Fatal("전제가 깨졌다 — unpinnedEnv 가 FD_STATE_DIR 를 여전히 들고 있다. 축이 안 풀렸다")
	}

	home := homeDir(envOf(env))
	if home == realHome {
		t.Fatalf("unpinnedEnv 가 **진짜 홈**을 준다(%s) — 시험이 사용자 상태를 오염시킨다", realHome)
	}

	path, source := MachineIDPath(envOf(env), home)
	if strings.HasPrefix(filepath.Clean(path), filepath.Clean(realHome)+string(filepath.Separator)) {
		t.Fatalf("machine-id 경로가 진짜 홈 아래다: %s (source=%s)\n"+
			"FD_STATE_DIR 를 뺐으면 HOME 을 함께 옮겨야 한다 — 안 그러면 시험이 "+
			"사용자의 ~/.flightdeck/machine-id 를 읽고 덮어쓴다.", path, source)
	}
	if !strings.HasPrefix(filepath.Clean(path), filepath.Clean(h.home)) {
		t.Errorf("machine-id 경로가 하네스의 가짜 홈(%s) 아래가 아니다: %s", h.home, path)
	}
}

// ★ FD_URL 은 **일부러 고정된 채로 남는다.** 풀면 DefaultURL(127.0.0.1:7420)로 떨어져
// 시험이 개발자 머신의 진짜 조정 서버를 친다. 사각을 여는 것과 사고를 여는 것은 다르다.
func TestUnpinnedEnvKeepsTheServerAddressPinned(t *testing.T) {
	h := newHarness(t)
	env := h.unpinnedEnv(nil)

	if got := env["FD_URL"]; got != h.srv.URL {
		t.Fatalf("FD_URL 이 시험 서버(%s)를 안 가리킨다: %q\n"+
			"이 축까지 풀면 시험이 %s 의 진짜 서버를 친다.", h.srv.URL, got, DefaultURL)
	}
}

// 축을 푼 갈래에서 **나머지 네 가지가 실제로 평가되는지**를 본다.
// 이것이 초록이어야 "사각이 열렸다"고 말할 수 있다.
func TestUnpinnedEnvReachesEveryStateDirBranch(t *testing.T) {
	h := newHarness(t)

	pluginData, xdg := t.TempDir(), t.TempDir()
	cases := []struct {
		name   string
		extra  map[string]string
		want   string
		source string
	}{
		{
			name:   "CLAUDE_PLUGIN_DATA (훅·MCP 프로세스에는 Claude Code 가 넣어 준다)",
			extra:  map[string]string{"CLAUDE_PLUGIN_DATA": pluginData, "XDG_STATE_HOME": xdg},
			want:   filepath.Join(pluginData, "flightdeck"),
			source: "CLAUDE_PLUGIN_DATA",
		},
		{
			name:   "XDG_STATE_HOME (CLAUDE_PLUGIN_DATA 가 없는 사용자 셸)",
			extra:  map[string]string{"XDG_STATE_HOME": xdg},
			want:   filepath.Join(xdg, "flightdeck"),
			source: "XDG_STATE_HOME",
		},
		{
			name:   "홈 폴백 — 둘 다 없다",
			extra:  nil,
			want:   filepath.Join(h.home, ".local", "state", "flightdeck"),
			source: "~/.local/state",
		},
	}

	seen := map[string]bool{}
	for _, c := range cases {
		env := h.unpinnedEnv(c.extra)
		sd := ResolveStateDir(envOf(env), homeDir(envOf(env)))
		if sd.Path != c.want {
			t.Errorf("%s: 상태 디렉토리가 %q 여야 하는데 %q 다", c.name, c.want, sd.Path)
		}
		if !strings.Contains(sd.Source, c.source) {
			t.Errorf("%s: 사유에 %q 가 없다 — 왜 그 자리인지 말하지 못한다: %q", c.name, c.source, sd.Source)
		}
		seen[sd.Path] = true
	}

	// ★ 세 갈래가 **서로 다른 자리**로 갔는지. 우연히 같은 곳으로 가면 이 시험은
	//   가지 셋을 다 돌았다고 믿으면서 실제로는 하나만 본 것이 된다.
	if len(seen) != len(cases) {
		t.Errorf("가지 %d개가 자리 %d곳으로만 갔다 — 갈림을 실제로 안 본 것이다: %v",
			len(cases), len(seen), seen)
	}
}

// 하네스가 고정하는 축은 전부 알려진 축이어야 한다. 코드 쪽 대조는
// TestEveryEnvKeyTheCodeReadsIsInventoried 가 한다 — 이 시험만으로는 새 축을 못 본다.
func TestEnvAxisInventoryIsCurrent(t *testing.T) {
	known := map[string]bool{}
	for _, k := range knownEnvAxes {
		known[k] = true
	}
	// 하네스가 고정하는 축은 전부 알려진 축이어야 한다 — 목록이 낡으면 여기서 걸린다.
	h := newHarness(t)
	for k := range h.env {
		if !known[k] {
			t.Errorf("하네스가 고정하는 %q 가 knownEnvAxes 에 없다 — 목록이 낡았다", k)
		}
	}
}

// 축을 푼 갈래가 **진짜 run() 경로 끝까지** 도는지 본다.
//
// 위 시험들은 ResolveStateDir 를 직접 부른다 — 그것은 판정 함수가 맞다는 것만 말하고
// "fd 를 그 환경으로 돌리면 실제로 그 자리를 쓰나"는 말하지 못한다. 하네스 갈래의
// 존재 이유가 후자이므로 여기서 그것을 단정한다.
func TestUnpinnedRunActuallyUsesTheResolvedStateDir(t *testing.T) {
	h := newHarness(t)
	pluginData := t.TempDir()

	code, out := h.runUnpinned(map[string]string{"CLAUDE_PLUGIN_DATA": pluginData}, "", "doctor")
	if code != 0 {
		t.Fatalf("doctor 가 %d 로 끝났다:\n%s", code, out)
	}

	want := filepath.Join(pluginData, "flightdeck")
	if !strings.Contains(out, want) {
		t.Errorf("doctor 가 상태 디렉토리로 %q 를 안 찍었다 — 축이 실제 경로까지 안 닿았다:\n%s", want, out)
	}
	// ★ 하네스의 고정값이 아직 이기고 있으면 위 검사가 우연히 통과할 수 있으므로 함께 본다.
	if strings.Contains(out, h.state) {
		t.Errorf("doctor 가 여전히 하네스의 고정 상태 디렉토리(%s)를 쓴다 — 축이 안 풀렸다:\n%s", h.state, out)
	}
}

// 하네스 기본 환경이 HOME 을 고정하는지.
//
// ★ 왜 이 축이 생겼나. 옛 채널 자리 재생(Client.Flush)이 ~/.local/state/flightdeck/outbox 를
// 후보로 삼아 **거기 있는 판단을 서버로 보내고 큐를 비운다.** HOME 이 안 고정되면
// 시험이 개발자의 진짜 판단을 시험 서버로 보낸다 — 사각이 아니라 사고다.
//
// TestUnpinnedEnvNeverReachesTheRealHome 은 unpinnedEnv 갈래만 지킨다. 그런데
// degrade_path_test.go 와 hook_stop_test.go 가 손으로 env 를 만들어 그 감시를 우회한
// 전례가 있다(실측 2026-08-05: HOME=<임시> 로 돌리면 <임시>/.flightdeck/machine-id 가 생겼다).
// 그래서 **기본 env 자체**를 단정한다.
func TestHarnessPinsHomeSoLegacyReplayNeverReachesTheRealHome(t *testing.T) {
	h := newHarness(t)
	if got := h.env["HOME"]; got != h.home {
		t.Fatalf("하네스 기본 환경의 HOME 이 %q 다 — 가짜 홈 %q 여야 한다.\n"+
			"안 고정하면 옛 자리 재생이 개발자의 진짜 ~/.local/state 를 비운다", got, h.home)
	}
}
