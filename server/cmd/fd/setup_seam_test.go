package main

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/kweiza/flightdeck/internal/model"
)

// `fd setup` 의 **이음매** — 저장한 값이 실제로 다음 실행에 실리는가.
//
// ★ 순수 판정기 시험(setup_test.go)은 판정이 맞다는 것만 말하고 "저장이 실제로 먹히나"는
// 말하지 못한다. 여기서는 하네스로 진짜 명령을 두 번 돌려 **두 번째 실행이 첫 번째가 쓴 값을
// 읽는지**를 본다 — 설정이 안 살아남는 것이 이 항목의 본체이므로 그 축을 직접 눌러야 한다.

func TestSetupSavesAndTheNextRunReadsIt(t *testing.T) {
	h := newHarness(t)
	// 축을 푼 환경을 쓴다 — 하네스 기본 env 는 FD_URL 을 고정하고, 환경변수는 파일을 이기므로
	// 그대로 두면 이 시험이 "파일에서 읽었다"를 원리적으로 못 본다.
	env := h.unpinnedEnv(nil)
	delete(env, "FD_URL")

	// ── 대조가 성립했는지 먼저 단정한다 ─────────────────────────────────────
	code, out := h.runEnv(env, "", "setup")
	if code != 0 {
		t.Fatalf("setup 이 %d 로 끝났다:\n%s", code, out)
	}
	if !strings.Contains(out, "기본값") {
		t.Fatalf("전제가 깨졌다 — 저장 전인데 출처가 기본값이 아니다:\n%s", out)
	}

	code, out = h.runEnv(env, "", "setup", "--url", "http://10.0.0.5:7420", "--token", "s3cret")
	if code != 0 {
		t.Fatalf("setup --url 이 %d 로 끝났다:\n%s", code, out)
	}
	// ★ 저장 직후 **"다음 세션부터"** 를 반드시 말해야 한다. MCP 는 기동 시 환경을 한 번
	//   읽고 끝이라, 이 말이 없으면 사용자는 "설정했는데 안 된다"를 겪는다.
	if !strings.Contains(out, "다시 시작") {
		t.Errorf("저장했는데 '재시작해야 반영된다'를 안 말한다 — 지금 도는 MCP 는 옛 값을 든다:\n%s", out)
	}

	// 두 번째 실행이 그 값을 읽는가.
	code, out = h.runEnv(env, "", "setup")
	if code != 0 {
		t.Fatalf("두 번째 setup 이 %d 로 끝났다:\n%s", code, out)
	}
	if !strings.Contains(out, "10.0.0.5") {
		t.Errorf("저장한 주소를 다음 실행이 못 읽었다:\n%s", out)
	}
	if !strings.Contains(out, "config.json") {
		t.Errorf("출처가 config.json 이라고 안 말한다 — '왜 저 주소인가'에 답할 자리가 없다:\n%s", out)
	}
	if !strings.Contains(out, "클라이언트") {
		t.Errorf("원격 주소인데 역할을 클라이언트로 안 읽었다:\n%s", out)
	}
}

// doctor 도 같은 값을 **같은 출처와 함께** 낸다 — 두 화면이 다른 말을 하면 안 된다.
func TestDoctorReportsWhereTheAddressCameFrom(t *testing.T) {
	h := newHarness(t)
	env := h.unpinnedEnv(nil)
	delete(env, "FD_URL")

	// 이름이 안 풀리는 주소다(RFC 6761 의 .invalid - 검색 도메인을 붙여 풀리는 일도 없다) - 곧바로 미도달이다. 응답 없는 IP(블랙홀)를
	// 가리키면 doctor 가 클라이언트 제한 시간(하네스 30초)을 다 기다린다.
	if code, out := h.runEnv(env, "", "setup", "--url", "http://doctor-src.invalid:7420"); code != 0 {
		t.Fatalf("저장 실패:\n%s", out)
	}
	// ★ 종료코드를 단정하지 않는다. 일부러 없는 주소를 가리켰으니 doctor 가 미도달로
	// 0이 아닌 코드를 내는 것이 **옳은 동작**이다 — 여기서 보는 것은 출처 줄이다.
	_, out := h.runEnv(env, "", "doctor")
	for _, want := range []string{"doctor-src", "config.json"} {
		if !strings.Contains(out, want) {
			t.Errorf("doctor 출력에 %q 가 없다:\n%s", want, out)
		}
	}
}

// 환경변수가 파일을 이긴다 — 그리고 doctor 가 **어느 쪽에서 읽었는지** 말한다.
func TestEnvWinsAndDoctorSaysSo(t *testing.T) {
	h := newHarness(t)
	env := h.unpinnedEnv(nil)
	delete(env, "FD_URL")

	if code, out := h.runEnv(env, "", "setup", "--url", "http://from-file:7420"); code != 0 {
		t.Fatalf("저장 실패:\n%s", out)
	}
	env["FD_URL"] = "http://from-env:7420"
	_, out := h.runEnv(env, "", "doctor") // 미도달이라 코드는 0이 아니다 — 볼 것은 출처다
	if !strings.Contains(out, "from-env") {
		t.Errorf("환경변수가 파일을 못 이겼다:\n%s", out)
	}
	if !strings.Contains(out, "FD_URL") {
		t.Errorf("출처가 FD_URL 이라고 안 말한다 — '저장했는데 왜 안 바뀌나'에 답할 자리다:\n%s", out)
	}
}

// 토큰을 지울 수 있어야 한다 — 서버를 무인증으로 되돌리는 경로가 없으면 막힌다.
func TestSetupCanClearTheToken(t *testing.T) {
	h := newHarness(t)
	env := h.unpinnedEnv(nil)
	delete(env, "FD_URL")
	delete(env, "FD_TOKEN")

	if code, out := h.runEnv(env, "", "setup", "--url", "http://x:7420", "--token", "s3cret"); code != 0 {
		t.Fatalf("저장 실패:\n%s", out)
	}
	if code, out := h.runEnv(env, "", "setup"); code != 0 || !strings.Contains(out, "config.json") {
		t.Fatalf("전제가 깨졌다 — 토큰이 파일에서 안 읽힌다(%d):\n%s", code, out)
	}
	if code, out := h.runEnv(env, "", "setup", "--clear-token"); code != 0 {
		t.Fatalf("토큰 지우기 실패:\n%s", out)
	}
	_, out := h.runEnv(env, "", "doctor") // 미도달이라 코드는 0이 아니다 — 볼 것은 토큰 줄이다
	if !strings.Contains(out, "서버 토큰 없음") {
		t.Errorf("토큰을 지웠는데 doctor 가 아직 설정됐다고 한다:\n%s", out)
	}
}

// 토큰을 바꾸는 자리는 아웃박스를 **옛 자격증명으로** 먼저 비운다. 멱등 표의 키는 주체 범위가 붙어서, 옛 토큰으로
// 서버에 닿았는데 답을 못 받은 줄을 새 토큰이 다시 보내면 서버는 다른 키로 읽고 판단을 한 번 더 남긴다.
// 줄을 쌓을 때의 자격증명은 설정 파일에서 오게 한다 - 환경의 FD_TOKEN 이면 setup 이 바꾸는 값이 실행에 안 닿는다.
func setupSwitchHarness(t *testing.T) (h *harness, env map[string]string, cfgPath string, ob *Outbox) {
	t.Helper()
	const oldTok = "old-shared-token-before-the-switch"
	h = newHarnessAuth(t, oldTok)
	env = map[string]string{}
	for k, v := range h.env {
		env[k] = v
	}
	delete(env, "FD_TOKEN")
	cfgPath, _ = ConfigPath(envOf(env), h.home)
	saveServer(t, cfgPath, h.srv.URL, oldTok)
	if code, out := h.runEnv(env, "", "open"); code != 0 {
		t.Fatalf("옛 토큰으로 세션 열기 실패(%d): %s", code, out)
	}
	h.down()
	if code, out := h.runEnv(env, "", "note", "--kind", "decision", "--body", "토큰을 바꾸기 전에 쓴 판단"); code != 0 {
		t.Fatalf("오프라인 note 실패(%d): %s", code, out)
	}
	ob = newOutbox(envOf(env), h.home)
	if pend, err := ob.List(); err != nil || len(pend) != 1 {
		t.Fatalf("전제가 깨졌다 - 아웃박스가 %d건이다(err=%v)", len(pend), err)
	}
	return h, env, cfgPath, ob
}

const switchedToken = "new-shared-token-after-the-switch"

func TestSetupDrainsTheOutboxWithTheOldTokenBeforeSwitching(t *testing.T) {
	h, env, cfgPath, ob := setupSwitchHarness(t)
	h.up()
	if got := len(h.judgments(model.JudgmentDecision)); got != 0 {
		t.Fatalf("전제가 깨졌다 - 바꾸기 전인데 판단이 %d건이다", got)
	}

	code, out := h.runEnv(env, "", "setup", "--token", switchedToken)
	if code != 0 {
		t.Fatalf("setup --token 이 %d 로 끝났다:\n%s", code, out)
	}
	if pend, err := ob.List(); err != nil || len(pend) != 0 {
		t.Fatalf("토큰을 바꿨는데 아웃박스 %d건이 남았다(err=%v) - 새 토큰의 재생이 두 번 남길 수 있다:\n%s", len(pend), err, out)
	}
	if got := len(h.judgments(model.JudgmentDecision)); got != 1 {
		t.Fatalf("옛 토큰으로 보낸 판단이 서버에 %d건이다(1건이어야 한다):\n%s", got, out)
	}
	if !strings.Contains(out, "옛 자격증명으로 비웠다") {
		t.Errorf("바꾸기 전에 비운 사실을 안 말한다:\n%s", out)
	}
	if storedTokenOf(cfgPath) != switchedToken {
		t.Fatal("비운 뒤 새 토큰이 저장되지 않았다")
	}
}

// TestSetupRefusesToSwitchWhileTheOutboxHoldsTheCurrentCredential 는 고침 2 의 항목 1(나)다: 옛 토큰으로 재생해도 못 비운 줄(지금
// 묶음)이 남아 있으면 토큰을 바꾸지 않고 거절한다 - 남은 줄 수와 비우는 법을 말한다. 고치기 전에는 미도달이어도 경고 한 줄과 함께
// 바꿨다. 명시 플래그(--hold-outbox)로만 넘어가고, 넘어간 줄은 지우지 않고 옛 자격증명에 묶인 채 보류로 남는다.
func TestSetupRefusesToSwitchWhileTheOutboxHoldsTheCurrentCredential(t *testing.T) {
	h, env, cfgPath, ob := setupSwitchHarness(t) // 서버는 내려간 채다
	code, out := h.runEnv(env, "", "setup", "--token", switchedToken)
	if code == 0 {
		t.Fatalf("못 비운 줄이 남았는데 토큰을 바꿨다:\n%s", out)
	}
	if !strings.Contains(out, "자격증명을 바꾸지 않았다") || !strings.Contains(out, "1건 남았다") ||
		!strings.Contains(out, "fd status") || !strings.Contains(out, "--"+holdOutboxFlag) {
		t.Errorf("거절이 남은 줄 수 · 비우는 법 · 넘어가는 플래그를 안 말한다:\n%s", out)
	}
	if storedTokenOf(cfgPath) == switchedToken {
		t.Fatal("거절했다면서 새 토큰을 저장했다")
	}

	code, out = h.runEnv(env, "", "setup", "--token", switchedToken, "--"+holdOutboxFlag)
	if code != 0 {
		t.Fatalf("--%s 로도 못 넘어갔다(%d):\n%s", holdOutboxFlag, code, out)
	}
	if !strings.Contains(out, "보류로 남기고 바꾼다") {
		t.Errorf("넘어간 줄이 보류로 남는다는 것을 안 말한다:\n%s", out)
	}
	if pend, err := ob.List(); err != nil || len(pend) != 1 {
		t.Fatalf("넘어간 줄이 사라졌다(%d건, err=%v)", len(pend), err)
	} else if srv, who := OutboxBinding(h.srv.URL, "old-shared-token-before-the-switch"); pend[0].Server != srv || pend[0].Principal != who {
		t.Errorf("남은 줄이 옛 자격증명에 안 묶였다(%s · %s) - 새 토큰이 그 줄을 재생한다", pend[0].Server, pend[0].Principal)
	}
	if storedTokenOf(cfgPath) != switchedToken {
		t.Fatal("새 토큰이 저장되지 않았다")
	}

	// 바꾼 뒤 서버가 살아나도 새 토큰은 그 줄을 안 보낸다 - 보류다.
	h.up()
	if code, out := h.runEnv(env, "", "doctor"); !strings.Contains(out, "그중 1건은 다른 자격증명") {
		t.Errorf("바꾼 뒤 보류된 줄을 doctor 가 안 센다(%d):\n%s", code, out)
	}
	if got := len(h.judgments(model.JudgmentDecision)); got != 0 {
		t.Fatalf("보류된 줄이 새 토큰으로 나갔다(판단 %d건)", got)
	}
}

// TestSetupSwitchIgnoresEntriesHeldByAnotherCredential 은 거절의 축이 「지금 묶음」 이라는 것이다: 이미 다른 자격증명에 묶여
// 보류된 줄은 이번 바꾸기와 무관하다(바꿔도 그대로 보류다) - 그 줄로 막으면 영영 못 바꾼다.
func TestSetupSwitchIgnoresEntriesHeldByAnotherCredential(t *testing.T) {
	h, env, cfgPath, ob := setupSwitchHarness(t)
	pend, _ := ob.List()
	srv, _ := OutboxBinding(h.srv.URL, "")
	moved := pend[0]
	moved.Principal = "sha256:" + strings.Repeat("0", 32) // 다른 주체에 묶인 줄로 바꿔 둔다
	if err := os.Remove(filepath.Join(ob.pendingDir(), moved.file)); err != nil {
		t.Fatal(err)
	}
	moved.Server = srv
	if err := ob.Append(moved); err != nil {
		t.Fatal(err)
	}
	if code, out := h.runEnv(env, "", "setup", "--token", switchedToken); code != 0 {
		t.Fatalf("다른 자격증명의 보류 줄 때문에 바꾸기를 거절했다(%d):\n%s", code, out)
	}
	if storedTokenOf(cfgPath) != switchedToken {
		t.Fatal("새 토큰이 저장되지 않았다")
	}
	if pend, err := ob.List(); err != nil || len(pend) != 1 {
		t.Fatalf("보류 줄이 사라졌다(%d건, err=%v)", len(pend), err)
	}
}

// storedTokenOf 는 첫 서버(default)의 토큰 파일 값이다(없으면 빈 글).
func storedTokenOf(cfgPath string) string {
	st, _, _ := LoadToken(cfgPath, DefaultServerName)
	return st.Token
}

// TestSetupGateMeasuresThePlannedCredential 은 고침 3 의 2 다(막음: 계획 · 관문 · 적용이 토큰을 따로 읽어, 계획 때 A · 관문 때 B ·
// 적용 때 다시 A 면 관문이 B 의 줄을 재고 적용은 계획과 같다고 보고 A 로 쌓인 줄을 확인 없이 넘겼다). 관문은 계획이 잡은 스냅숏(옛
// 주소 · 그 토큰 A)으로 잰다 - 관문 직전에 토큰 파일이 B 로 바뀌어도 A 로 쌓인 줄을 세어 거절한다.
func TestSetupGateMeasuresThePlannedCredential(t *testing.T) {
	_, env, cfgPath, ob := setupSwitchHarness(t) // 서버는 내려간 채 - A(옛 토큰)로 쌓인 줄 1건
	cfg, _, _ := LoadConfig(cfgPath)
	plan, err := PlanSetupSave(cfg, cfgPath, "", switchedToken, false)
	if err != nil || !plan.Changed || plan.GateToken != "old-shared-token-before-the-switch" {
		t.Fatalf("전제가 깨졌다 - 계획이 A 를 스냅숏으로 안 잡았다: %+v %v", plan, err)
	}
	origin, _ := OriginOf(plan.OldURL)
	if err := SaveToken(cfgPath, DefaultServerName, StoredToken{Origin: origin, Token: "token-b-written-by-another-fd"}); err != nil {
		t.Fatal(err)
	}
	app := newApp(envOf(env), quietLogger(), t.TempDir(), strings.NewReader(""))
	var out strings.Builder
	if app.setupGate(context.Background(), &out, false, plan) {
		t.Fatalf("관문이 계획 뒤 바뀐 토큰(B)으로 재서 A 로 쌓인 줄을 못 봤다:\n%s", out.String())
	}
	if !strings.Contains(out.String(), "1건 남았다") {
		t.Errorf("거절이 A 로 쌓인 줄 수를 안 말한다:\n%s", out.String())
	}
	if pend, err := ob.List(); err != nil || len(pend) != 1 {
		t.Fatalf("관문이 줄을 건드렸다(%d건, err=%v)", len(pend), err)
	}
}

// TestSetupSavesATokenFromAFileOrStdin 은 --token-file · --token - 이 실제 명령 길에서 저장까지 가고, 파일의 ~/ 앞머리를 HOME 으로
// 읽으며, 거절된 입력은 설정을 안 바꾼다는 것이다. 볼 것은 이 서버 주소로 싣는 토큰(TokenFor)이다.
func TestSetupSavesATokenFromAFileOrStdin(t *testing.T) {
	h := newHarness(t)
	env := h.unpinnedEnv(nil)
	delete(env, "FD_URL")
	delete(env, "FD_TOKEN")
	cfgPath, _ := ConfigPath(envOf(env), h.home)
	stored := func() string {
		t.Helper()
		cfg, _, _ := LoadConfig(cfgPath)
		o, _ := OriginOf("http://x:7420")
		tf, found, _, _ := cfg.TokenFor(cfgPath, cfg.Servers[0].Name, o)
		if !found {
			return ""
		}
		return tf.Token
	}
	if err := os.MkdirAll(filepath.Join(h.home, ".flightdeck"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(h.home, ".flightdeck", "token"), []byte("from-file-token\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if code, out := h.runEnv(env, "", "setup", "--url", "http://x:7420", "--token-file", "~/.flightdeck/token"); code != 0 {
		t.Fatalf("--token-file 저장 실패:\n%s", out)
	}
	if got := stored(); got != "from-file-token" {
		t.Fatalf("--token-file 의 값이 저장되지 않았다: %q", got)
	}
	code, out := h.runEnv(env, "from-stdin-token\n", "setup", "--token", "-")
	if code != 0 {
		t.Fatalf("--token - 저장 실패:\n%s", out)
	}
	if got := stored(); got != "from-stdin-token" {
		t.Fatalf("--token - 의 값이 저장되지 않았다: %q", got)
	}
	if strings.Contains(out, "from-stdin-token") {
		t.Errorf("저장 출력에 토큰 값이 나왔다:\n%s", out)
	}
	// 거절된 입력은 아무것도 안 바꾼다 - 빈 stdin 이 보고 갈래로 접혀 「저장했다」고 믿게 하지 않는다.
	if code, out := h.runEnv(env, "", "setup", "--token", "-"); code == 0 || !strings.Contains(out, "저장하지 않았다") {
		t.Fatalf("빈 stdin 이 통과했다(%d):\n%s", code, out)
	}
	if code, out := h.runEnv(env, "", "setup", "--token-file", filepath.Join(h.home, "nope")); code == 0 {
		t.Fatalf("없는 파일이 통과했다:\n%s", out)
	}
	if got := stored(); got != "from-stdin-token" {
		t.Fatalf("거절된 입력이 저장된 토큰을 바꿨다: %q", got)
	}
}
