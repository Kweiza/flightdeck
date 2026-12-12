//go:build unix

package main

import (
	"context"
	"database/sql"
	"errors"
	"maps"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/kweiza/flightdeck/internal/judge"
	"github.com/kweiza/flightdeck/internal/window"
)

// 사람 손 판정(human.go)의 훅 이음매: 훅당 한 번 재기 · 모름은 원장을 안 덮음 · 래퍼 세션은 조정 세션 · 끄는 손잡이.
// 하네스 관측은 씰(probeClaude)로 바꿔 끼운다 - 실제 프로세스 관측은 internal/window 의 실제 프로세스 시험이 잰다.

// wrapperObs 는 래퍼가 직접 띄운 하네스 관측이다(경로는 일반화한 값 - 판정은 basename 만 본다).
func wrapperObs() window.ClaudeObs {
	return window.ClaudeObs{PID: 4242, Argv: []string{"claude", "--input-format", "stream-json"}, Host: "/opt/wrapper/orca-provider-exec", Chain: []int{1, 4242}}
}

// withProbe 는 이 시험 동안 하네스 관측을 obs 로 고정하고 부른 수를 센다.
func withProbe(t *testing.T, obs window.ClaudeObs) *int {
	t.Helper()
	n := 0
	old := probeClaude
	probeClaude = func(string) window.ClaudeObs { n++; return obs }
	t.Cleanup(func() { probeClaude = old })
	return &n
}

// launchedAttended 는 원장 세션 행의 띄움 기록 attended 다(NULL 이면 Valid 거짓).
func launchedAttended(t *testing.T, h *harness, worktree, cc string) sql.NullBool {
	t.Helper()
	row := h.rowAt(t, worktree, cc)
	var v sql.NullBool
	if err := h.st.DB().QueryRow(`SELECT launched_attended FROM session WHERE id = $1`, row.ID).Scan(&v); err != nil {
		t.Fatal(err)
	}
	return v
}

// 래퍼 채팅 세션(ATTENDED=0 · entrypoint orca · 부모 래퍼 실행 파일)은 사람 손 예다: 받는 곳이 적히고 원장의 띄움 기록이 참이다. 그리고
// SessionStart 한 번(coordinatorSkip 여러 번 · 띄움 관측 · 받는 곳)이 하네스를 **한 번만** 잰다.
func TestWrapperSessionIsHumanAndProbedOncePerHook(t *testing.T) {
	h := newHarness(t)
	h.nameServer()
	n := withProbe(t, wrapperObs())
	s := newFakeSock(t, filepath.Join(shortDir(t), "w.sock"))
	env := inboxEnv(h, map[string]string{"CLAUDE_CODE_SESSION_ATTENDED": "0", "CLAUDE_CODE_ENTRYPOINT": "orca", EnvMessagingSocket: s.path})
	if code, out := h.runEnv(env, sessionStartPayload("cc-wrap", "/tmp"), "hook", "session-start", "--harness", "claude"); code != 0 {
		t.Fatalf("session-start %d: %s", code, out)
	}
	if *n != 1 {
		t.Fatalf("SessionStart 한 번에 하네스 관측 %d 번, 1 번이어야 한다", *n)
	}
	if r, ok := h.receiver("cc-wrap"); !ok || r.Attended == nil || !*r.Attended {
		t.Fatalf("래퍼 세션의 받는 곳 = %s, 적히고 attended 참이어야 한다", regLine(r, ok))
	}
	if v := launchedAttended(t, h, "/tmp", "cc-wrap"); !v.Valid || !v.Bool {
		t.Fatalf("래퍼 세션의 띄움 기록 attended = %+v, 참이어야 한다", v)
	}
	if code, out := h.runEnv(env, hookPayload("UserPromptSubmit", "cc-wrap", "/tmp"), "hook", "user-prompt", "--harness", "claude"); code != 0 {
		t.Fatalf("user-prompt %d: %s", code, out)
	}
	if *n != 2 {
		t.Fatalf("UserPromptSubmit 한 번 뒤 관측 누계 %d, 2 여야 한다(훅마다 한 번)", *n)
	}
}

// 같은 환경이라도 부모가 셸이면(래퍼 세션이 셸로 띄운 claude) 옛 규칙 - ATTENDED=0 이면 아니오다.
func TestShellChildOfAWrapperIsNotHuman(t *testing.T) {
	h := newHarness(t)
	h.nameServer()
	obs := wrapperObs()
	obs.Host = "/bin/zsh"
	withProbe(t, obs)
	s := newFakeSock(t, filepath.Join(shortDir(t), "c.sock"))
	env := inboxEnv(h, map[string]string{"CLAUDE_CODE_SESSION_ATTENDED": "0", "CLAUDE_CODE_ENTRYPOINT": "orca", EnvMessagingSocket: s.path})
	if code, out := h.runEnv(env, sessionStartPayload("cc-child", "/tmp"), "hook", "session-start", "--harness", "claude"); code != 0 {
		t.Fatalf("session-start %d: %s", code, out)
	}
	if r, ok := h.receiver("cc-child"); ok {
		t.Fatalf("셸 자식의 받는 곳 = %s, 없어야 한다", regLine(r, ok))
	}
	if v := launchedAttended(t, h, "/tmp", "cc-child"); !v.Valid || v.Bool {
		t.Fatalf("셸 자식의 띄움 기록 attended = %+v, 거짓이어야 한다", v)
	}
}

// 모름(하네스를 못 잼)은 원장의 띄움 기록을 덮지 않는다: 앞서 참으로 적힌 행이 그대로다. 대조: 같은 열기를 관측이 「아니오」로 내면
// 거짓으로 덮인다 - 그대로인 까닭이 모름이라는 것을 가른다.
func TestUnknownVerdictLeavesTheLedgerValue(t *testing.T) {
	h := newHarness(t)
	h.nameServer()
	withProbe(t, wrapperObs())
	s := newFakeSock(t, filepath.Join(shortDir(t), "u.sock"))
	env := inboxEnv(h, map[string]string{"CLAUDE_CODE_SESSION_ATTENDED": "0", "CLAUDE_CODE_ENTRYPOINT": "orca", EnvMessagingSocket: s.path})
	if code, out := h.runEnv(env, sessionStartPayload("cc-u", "/tmp"), "hook", "session-start", "--harness", "claude"); code != 0 {
		t.Fatalf("첫 session-start %d: %s", code, out)
	}
	if v := launchedAttended(t, h, "/tmp", "cc-u"); !v.Valid || !v.Bool {
		t.Fatalf("전제: 띄움 기록 참, 얻은 값 %+v", v)
	}

	withProbe(t, window.ClaudeObs{Why: window.ClaudeNotAncestor})
	if code, out := h.runEnv(env, sessionStartPayload("cc-u", "/tmp"), "hook", "session-start", "--harness", "claude"); code != 0 {
		t.Fatalf("모름 session-start %d: %s", code, out)
	}
	if v := launchedAttended(t, h, "/tmp", "cc-u"); !v.Valid || !v.Bool {
		t.Fatalf("모름 뒤 띄움 기록 = %+v, 앞 값(참) 그대로여야 한다", v)
	}

	shell := wrapperObs()
	shell.Host = "/bin/zsh"
	withProbe(t, shell)
	if code, out := h.runEnv(env, sessionStartPayload("cc-u", "/tmp"), "hook", "session-start", "--harness", "claude"); code != 0 {
		t.Fatalf("대조 session-start %d: %s", code, out)
	}
	if v := launchedAttended(t, h, "/tmp", "cc-u"); !v.Valid || v.Bool {
		t.Fatalf("대조(아니오) 뒤 띄움 기록 = %+v, 거짓으로 덮여야 한다", v)
	}
}

// 끄는 손잡이(환경 FD_HUMAN_DRIVEN · 설정 human.json)면 옛 규칙 하나다: 하네스를 재지 않고, 래퍼 세션은 ATTENDED=0 이라 아니오다.
func TestHumanDrivenLegacyKnob(t *testing.T) {
	for _, via := range []string{"env", "file"} {
		t.Run(via, func(t *testing.T) {
			h := newHarness(t)
			h.nameServer()
			n := withProbe(t, wrapperObs())
			s := newFakeSock(t, filepath.Join(shortDir(t), "k.sock"))
			extra := map[string]string{"CLAUDE_CODE_SESSION_ATTENDED": "0", "CLAUDE_CODE_ENTRYPOINT": "orca", EnvMessagingSocket: s.path}
			if via == "env" {
				extra[EnvHumanDriven] = "legacy"
			} else {
				if err := os.WriteFile(filepath.Join(h.state, HumanConfigName), []byte(`{"human_driven":"legacy"}`), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			env := inboxEnv(h, extra)
			if code, out := h.runEnv(env, sessionStartPayload("cc-k", "/tmp"), "hook", "session-start", "--harness", "claude"); code != 0 {
				t.Fatalf("session-start %d: %s", code, out)
			}
			if *n != 0 {
				t.Fatalf("끄는 손잡이인데 하네스를 %d 번 쟀다", *n)
			}
			if r, ok := h.receiver("cc-k"); ok {
				t.Fatalf("끈 판정의 래퍼 세션 받는 곳 = %s, 없어야 한다(옛 동작)", regLine(r, ok))
			}
			if v := launchedAttended(t, h, "/tmp", "cc-k"); !v.Valid || v.Bool {
				t.Fatalf("끈 판정의 띄움 기록 = %+v, 거짓이어야 한다(옛 동작)", v)
			}
		})
	}
}

// 모름의 라우팅은 옛 규칙이다: 하네스를 못 재도 옛 규칙이 예(ATTENDED 없음 · entrypoint cli)면 받는 곳이 attended 참으로 적히고(fd agent 가
// 그 값을 그대로 서버 사다리 후보로 올린다 - nil 이면 서버가 옛 등록 호환으로 읽는다), 새 세션의 띄움 기록은 비어 있다(모름은 안 적는다).
func TestUnknownVerdictRoutesByTheOldRule(t *testing.T) {
	h := newHarness(t)
	h.nameServer()
	withProbe(t, window.ClaudeObs{Why: window.ClaudeNoPID})
	s := newFakeSock(t, filepath.Join(shortDir(t), "o.sock"))
	env := inboxEnv(h, map[string]string{"CLAUDE_CODE_SESSION_ATTENDED": "", "CLAUDE_CODE_ENTRYPOINT": "cli", EnvMessagingSocket: s.path})
	if code, out := h.runEnv(env, sessionStartPayload("cc-o", "/tmp"), "hook", "session-start", "--harness", "claude"); code != 0 {
		t.Fatalf("session-start %d: %s", code, out)
	}
	if r, ok := h.receiver("cc-o"); !ok || r.Attended == nil || !*r.Attended {
		t.Fatalf("모름 · 옛 규칙 예의 받는 곳 = %s, 적히고 attended 참이어야 한다", regLine(r, ok))
	}
	if v := launchedAttended(t, h, "/tmp", "cc-o"); v.Valid {
		t.Fatalf("모름인 새 세션의 띄움 기록 = %+v, 비어 있어야 한다", v)
	}
}

// 끄는 손잡이는 이미 등록된 래퍼 세션도 끈다: 래퍼 세션 등록(attended 참 · fd agent 후보) → 손잡이 켬 → 다음 프롬프트가 그 받는 곳을 끝
// 표지로 내리고 → fd agent 의 훑기가 그 세션을 서버 후보에서 뺀다. 대조: 손잡이 대신 관측 실패(모름)인 프롬프트는 등록을 그대로 둔다.
func TestLegacyKnobRetiresARegisteredWrapperSession(t *testing.T) {
	for _, via := range []string{"env", "file"} {
		t.Run(via, func(t *testing.T) {
			h := newHarness(t)
			h.nameServer()
			withProbe(t, wrapperObs())
			s := newFakeSock(t, filepath.Join(shortDir(t), "r.sock"))
			env := inboxEnv(h, map[string]string{"CLAUDE_CODE_SESSION_ATTENDED": "0", "CLAUDE_CODE_ENTRYPOINT": "orca", EnvMessagingSocket: s.path})
			if code, out := h.runEnv(env, sessionStartPayload("cc-r", "/tmp"), "hook", "session-start", "--harness", "claude"); code != 0 {
				t.Fatalf("session-start %d: %s", code, out)
			}
			r, ok := h.receiver("cc-r")
			if !ok || r.ended() || r.Attended == nil || !*r.Attended {
				t.Fatalf("전제: 래퍼 세션의 받는 곳 = %s, 산 등록 · attended 참이어야 한다", regLine(r, ok))
			}
			agent := scanAgentFor(t, h)
			if got := scannedIDs(agent); len(got) != 1 || got[0] != r.FdSession {
				t.Fatalf("전제: 손잡이 전 훑기 = %v, 래퍼 세션 %s 하나여야 한다", got, r.FdSession)
			}

			// 대조: 같은 cc 를 다시 쓰는 다른 프로세스(`claude -p -r <cc>` - 제 소켓 · 아니오(print))의 훅은 남의 산 등록을 내리지 않는다.
			printObs := wrapperObs()
			printObs.Argv = []string{"claude", "-p", "-r", "cc-r", "hi"}
			withProbe(t, printObs)
			other := newFakeSock(t, filepath.Join(shortDir(t), "p.sock"))
			penv := maps.Clone(env)
			penv[EnvMessagingSocket] = other.path
			if code, out := h.runEnv(penv, hookPayload("UserPromptSubmit", "cc-r", "/tmp"), "hook", "user-prompt", "--harness", "claude"); code != 0 {
				t.Fatalf("같은 cc 다른 프로세스 user-prompt %d: %s", code, out)
			}
			if r2, ok := h.receiver("cc-r"); !ok || r2.ended() {
				t.Fatalf("같은 cc 다른 프로세스의 훅 뒤 받는 곳 = %s, 산 등록 그대로여야 한다", regLine(r2, ok))
			}

			// 대조: 모름(관측 실패)인 프롬프트는 산 등록을 내리지 않는다.
			withProbe(t, window.ClaudeObs{Why: window.ClaudeBudget})
			if code, out := h.runEnv(env, hookPayload("UserPromptSubmit", "cc-r", "/tmp"), "hook", "user-prompt", "--harness", "claude"); code != 0 {
				t.Fatalf("모름 user-prompt %d: %s", code, out)
			}
			if r2, ok := h.receiver("cc-r"); !ok || r2.ended() {
				t.Fatalf("모름 프롬프트 뒤 받는 곳 = %s, 산 등록 그대로여야 한다", regLine(r2, ok))
			}

			withProbe(t, wrapperObs())
			if via == "env" {
				env[EnvHumanDriven] = "legacy"
			} else if err := os.WriteFile(filepath.Join(h.state, HumanConfigName), []byte(`{"human_driven":"legacy"}`), 0o600); err != nil {
				t.Fatal(err)
			}
			if code, out := h.runEnv(env, hookPayload("UserPromptSubmit", "cc-r", "/tmp"), "hook", "user-prompt", "--harness", "claude"); code != 0 {
				t.Fatalf("끈 뒤 user-prompt %d: %s", code, out)
			}
			if r3, ok := h.receiver("cc-r"); !ok || !r3.ended() {
				t.Fatalf("끈 뒤 받는 곳 = %s, 끝 표지여야 한다", regLine(r3, ok))
			}
			if got := scannedIDs(agent); len(got) != 0 {
				t.Fatalf("끈 뒤 훑기 = %v, 래퍼 세션이 후보에서 빠져야 한다", got)
			}
		})
	}
}

// 등록이 없는 조정 세션 아닌 훅(-p 작업자)은 받는 곳 폴더를 만들지도 차례를 받지도 않는다 - 작업자마다 파일을 남기지 않는다.
func TestPrintWorkerLeavesNoReceiverFolder(t *testing.T) {
	h := newHarness(t)
	h.nameServer()
	o := wrapperObs()
	o.Argv = []string{"claude", "-p", "hi"}
	withProbe(t, o)
	s := newFakeSock(t, filepath.Join(shortDir(t), "w.sock"))
	env := inboxEnv(h, map[string]string{"CLAUDE_CODE_SESSION_ATTENDED": "0", "CLAUDE_CODE_ENTRYPOINT": "orca", EnvMessagingSocket: s.path})
	if code, out := h.runEnv(env, sessionStartPayload("cc-w", "/tmp"), "hook", "session-start", "--harness", "claude"); code != 0 {
		t.Fatalf("session-start %d: %s", code, out)
	}
	if code, out := h.runEnv(env, hookPayload("UserPromptSubmit", "cc-w", "/tmp"), "hook", "user-prompt", "--harness", "claude"); code != 0 {
		t.Fatalf("user-prompt %d: %s", code, out)
	}
	dir := filepath.Join(agentRoot(envOf(h.env), h.home), sessionsDirName, agentTestServer)
	if _, err := os.Lstat(dir); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("-p 작업자 훅 뒤 받는 곳 폴더 %v, 없어야 한다", err)
	}
}

// scanAgentFor 는 하네스 h 의 상태 폴더 받는 곳을 훑는 fd agent 다(스트림 연결 범위가 있는 상태 - 산 등록이 관측 번호를 받는다).
func scanAgentFor(t *testing.T, h *harness) *serverAgent {
	t.Helper()
	root := agentRoot(envOf(h.env), h.home)
	s := unitAgent(t, map[string]string{"FD_STATE_DIR": root, "HOME": h.home}, h.srv.URL, "", defaultAgentKnobs())
	dir, err := regFolder(root, agentTestServer)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(dir.close)
	s.regDir = dir
	cctx, ccancel := context.WithCancel(context.Background())
	t.Cleanup(ccancel)
	s.conn = &connScope{id: 1, ctx: cctx, cancel: ccancel}
	s.gen, s.charged = 1, true
	return s
}

func scannedIDs(s *serverAgent) []string {
	var ids []string
	for _, o := range s.scanSessions(context.Background()) {
		ids = append(ids, o.ID)
	}
	return ids
}

// -p 낱말이 옵션인지 앞 옵션의 값인지 못 가르는 argv(모르는 옵션 뒤 -p)는 모름이다: SessionStart 가 앞서 참으로 적힌 띄움 기록을 거짓으로
// 덮지 않고, 받는 곳의 산 등록도 내리지 않는다. 대조: 값을 먹는 옵션 뒤의 -p(시스템 프롬프트 글)는 옵션이 아니라 래퍼 세션 그대로 예다.
func TestAmbiguousPrintArgvLeavesTheLedgerValue(t *testing.T) {
	h := newHarness(t)
	h.nameServer()
	withProbe(t, wrapperObs())
	s := newFakeSock(t, filepath.Join(shortDir(t), "a.sock"))
	env := inboxEnv(h, map[string]string{"CLAUDE_CODE_SESSION_ATTENDED": "0", "CLAUDE_CODE_ENTRYPOINT": "orca", EnvMessagingSocket: s.path})
	start := func(step string, argv ...string) {
		t.Helper()
		o := wrapperObs()
		o.Argv = argv
		withProbe(t, o)
		if code, out := h.runEnv(env, sessionStartPayload("cc-a", "/tmp"), "hook", "session-start", "--harness", "claude"); code != 0 {
			t.Fatalf("%s session-start %d: %s", step, code, out)
		}
	}
	start("값 옵션 뒤 -p", "claude", "--append-system-prompt", "-p")
	if v := launchedAttended(t, h, "/tmp", "cc-a"); !v.Valid || !v.Bool {
		t.Fatalf("값 옵션 뒤 -p 의 띄움 기록 = %+v, 참이어야 한다(-p 는 옵션 값)", v)
	}
	start("못 가름", "claude", "--hidden-flag", "-p")
	if v := launchedAttended(t, h, "/tmp", "cc-a"); !v.Valid || !v.Bool {
		t.Fatalf("못 가르는 argv 뒤 띄움 기록 = %+v, 앞 값(참) 그대로여야 한다", v)
	}
	if r, ok := h.receiver("cc-a"); !ok || r.ended() {
		t.Fatalf("못 가르는 argv 뒤 받는 곳 = %s, 산 등록 그대로여야 한다", regLine(r, ok))
	}
}

// human.json 읽기: 그 자리가 FIFO(쓰는 쪽 없음)여도 막히지 않고 경고와 함께 켠 채로 둔다. 환경이 끄는 손잡이면 파일을 아예 안 연다(깨진
// 파일의 경고가 없다).
func TestHumanFileNeverBlocks(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, HumanConfigName)
	if err := syscall.Mkfifo(path, 0o600); err != nil {
		t.Fatal(err)
	}
	load := func(m map[string]string) humanConfig {
		t.Helper()
		done := make(chan humanConfig, 1)
		go func() { done <- loadHumanConfig(envOf(m), "") }()
		select {
		case c := <-done:
			return c
		case <-time.After(5 * time.Second):
			t.Fatal("human.json(FIFO) 읽기가 막혔다")
		}
		return humanConfig{}
	}
	c := load(map[string]string{"FD_STATE_DIR": dir})
	if c.Legacy || !strings.Contains(c.Warn, "일반 파일이 아니다") || !reflect.DeepEqual(c.Wrappers, judge.DefaultHumanWrappers) {
		t.Fatalf("FIFO = %+v, 경고와 함께 켠 채여야 한다", c)
	}
	c = load(map[string]string{"FD_STATE_DIR": dir, EnvHumanDriven: " legacy "})
	if !c.Legacy || c.Warn != "" || c.Source != EnvHumanDriven {
		t.Fatalf("환경 끄는 손잡이 + FIFO = %+v, 파일을 안 읽고 끔이어야 한다", c)
	}
}
