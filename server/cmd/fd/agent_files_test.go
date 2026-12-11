//go:build unix

package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/kweiza/flightdeck/internal/filelock"
	"github.com/kweiza/flightdeck/internal/model"
)

// 받는 곳 파일(훅의 차례표 · 끝 표지 · 잠금) · 상태 폴더 권한 · fd agent 하나 · 세션 상한 · status · doctor · 소켓 재기 · 울리기 결과 ·
// 클라이언트 쓰기의 Fd-Ring 머리.

// regRig 는 받는 곳 폴더 하나와 차례 · 적용을 부르는 자리다(훅의 receiverTurn · registerReceiver 가 부르는 그 함수들).
type regRig struct {
	t   *testing.T
	dir *privDir
}

func newRegRig(t *testing.T, root string) *regRig {
	t.Helper()
	dir, err := regFolder(root, agentTestServer)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(dir.close)
	return &regRig{t: t, dir: dir}
}

func (g *regRig) take() int64 {
	g.t.Helper()
	k, err := regTakeTick(g.dir)
	if err != nil {
		g.t.Fatalf("차례: %v", err)
	}
	return k
}

func (g *regRig) apply(event string, k int64, cc, session string, s *fakeSock, mode string) string {
	g.t.Helper()
	reg := sessionReg{CC: cc}
	if event != regEventEnd {
		id, ok := sockIDAt(s.path)
		if !ok {
			g.t.Fatalf("소켓 객체를 못 쟀다: %s", s.path)
		}
		reg = sessionReg{CC: cc, FdSession: session, Socket: s.path, SockID: &id, Mode: mode}
	}
	res, err := regApply(g.dir, event, k, reg, time.Now())
	if err != nil {
		g.t.Fatalf("적용(%s, 차례 %d, %s): %v", event, k, cc, err)
	}
	return res
}

// regs 는 cc → 받는 곳 파일이다(읽지 못한 파일이 있으면 실패).
func (g *regRig) regs() map[string]sessionReg {
	g.t.Helper()
	list, bad, err := listRegs(g.dir)
	if err != nil || len(bad) > 0 {
		g.t.Fatalf("받는 곳 목록: %v %v", bad, err)
	}
	out := map[string]sessionReg{}
	for _, r := range list {
		out[r.CC] = r
	}
	return out
}

func want(t *testing.T, step, got, wantRes string) {
	t.Helper()
	if got != wantRes {
		t.Fatalf("%s: 결과 %q, %q 여야 한다", step, got, wantRes)
	}
}

// A 등록 → B 등록(같은 소켓 경로) → A 의 늦은 갱신 · SessionEnd → B 만 남고, B 시도는 B 소켓에 한 줄 · A 시도는 not_local(그 소켓에 0줄).
func TestHookRegLateKeepsNewer(t *testing.T) {
	r := newAgentRig(t)
	s := r.sock("s.sock")
	g := newRegRig(t, r.root)
	kA := g.take()
	want(t, "A 시작", g.apply(regEventStart, kA, "cc-a", "sess-a", s, "default"), regWritten)
	kAprompt := g.take() // A 의 프롬프트 훅이 차례를 받고 네트워크에 머문다
	kB := g.take()
	want(t, "B 시작", g.apply(regEventStart, kB, "cc-b", "sess-b", s, "default"), regReplaced)
	want(t, "A 의 늦은 갱신", g.apply(regEventPrompt, kAprompt, "cc-a", "sess-a", s, "default"), regYield)
	want(t, "A 끝", g.apply(regEventEnd, g.take(), "cc-a", "", nil, ""), regEnded)
	regs := g.regs()
	if len(regs) != 2 || regs["cc-b"].ended() || regs["cc-b"].Tick != kB || !regs["cc-a"].ended() {
		t.Fatalf("받는 곳 = %+v, 산 B(차례 %d)와 A 의 끝 표지여야 한다", regs, kB)
	}
	r.f.setAttempts(testAttempt(1, 100, "sess-b", "cc-b", "card-b"), testAttempt(2, 101, "sess-a", "cc-a", "card-a"))
	r.start()
	waitFor(t, "B delivered · A not_local", func() bool {
		got := r.f.reported()
		return got[1].Outcome == model.OutcomeDelivered && got[2].Outcome == model.OutcomeFailed && got[2].Why == model.WhyNotLocal
	})
	if heads := s.heads(t); len(heads) != 1 || !strings.Contains(heads[0], "card-b") {
		t.Fatalf("소켓이 받은 줄 = %q, B 의 한 줄이어야 한다", heads)
	}
}

// 폴더 잠금을 기한(200 ms) 안에 못 잡으면 그 훅은 받는 곳을 안 고친다 - 차례도 안 올리고 덮지도 않는다.
func TestHookRegLockSkip(t *testing.T) {
	g := newRegRig(t, t.TempDir())
	s := newFakeSock(t, filepath.Join(shortDir(t), "s.sock"))
	f, err := os.OpenFile(g.dir.join(".lock"), os.O_RDWR|os.O_CREATE, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	if ok, err := filelock.TryLock(f); !ok || err != nil {
		t.Fatalf("다른 훅의 잠금을 못 흉내 냈다: %v %v", ok, err)
	}
	// 기다림의 위 문턱은 걸린 시간으로 재지 않는다(부하에서 잠자기가 늘어진 것만으로 졌다). 기한이 regLockBudget 인지는 잠금 재기 횟수로
	// 잰다 - 재기 사이는 dirLockPoll 이상 떨어지므로 그 기한의 기다림은 regLockBudget/dirLockPoll + 2 번을 넘지 않고, 부하는 횟수를 줄이기만
	// 한다. 기한이 없으면 안 돌아오므로 천장(agentWait)에서 지고, 기한 전에 그만두면 아래 문턱에서 진다. 그 기다림이 훅 예산에 드는지는
	// TestUserPromptBudgetFitsTheHookTimeout 가 상수로 잰다.
	var tries atomic.Int64
	lockPath := g.dir.join(".lock")
	try := dirTryLock
	dirTryLock = func(f *os.File) (bool, error) {
		if f.Name() == lockPath {
			tries.Add(1)
		}
		return try(f)
	}
	most := int64(regLockBudget/dirLockPoll) + 2
	var bmu sync.Mutex
	var budgets []time.Duration
	dirLockWait = func(path string, budget time.Duration) {
		if path == lockPath {
			bmu.Lock()
			budgets = append(budgets, budget)
			bmu.Unlock()
		}
	}
	t.Cleanup(func() { dirTryLock = try; dirLockWait = nil })
	// waited 는 방금 한 기다림이 기한 regLockBudget 하나로 잠금을 한 번 이상 쟀는지 단정하고 기록을 비운다.
	waited := func(what string) {
		t.Helper()
		bmu.Lock()
		got := budgets
		budgets = nil
		bmu.Unlock()
		if len(got) != 1 || got[0] != regLockBudget {
			t.Fatalf("%s 가 넘긴 잠금 기한 %v - [%s] 여야 한다", what, got, regLockBudget)
		}
		if n := tries.Swap(0); n < 1 || n > most {
			t.Fatalf("%s 가 잠금을 %d 번 쟀다 - 1..%d 번이어야 한다(기한 %s)", what, n, most, regLockBudget)
		}
	}
	t0 := time.Now()
	took := make(chan error, 1)
	go func() { _, err := regTakeTick(g.dir); took <- err }()
	if err := waitChan(t, took, "잠긴 폴더의 차례 잡기가 기한에 그만둔다"); !errors.Is(err, errDirLockBusy) {
		t.Fatalf("잠금이 잡혀 있는데 차례 = %v, errDirLockBusy 여야 한다", err)
	}
	if d := time.Since(t0); d < regLockBudget-20*time.Millisecond {
		t.Fatalf("잠금 기다림 %s, 기한(%s) 전에 그만뒀다", d, regLockBudget)
	}
	waited("차례 잡기")
	id, _ := sockIDAt(s.path)
	if _, err := regApply(g.dir, regEventStart, 1, sessionReg{CC: "cc-a", FdSession: "sess-a", Socket: s.path, SockID: &id}, time.Now()); !errors.Is(err, errDirLockBusy) {
		t.Fatalf("잠금이 잡혀 있는데 적용 = %v, errDirLockBusy 여야 한다", err)
	}
	waited("받는 곳 적용")
	if _, err := os.Lstat(g.dir.join("cc-a.json")); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("잠금 없이 받는 곳을 썼다")
	}
	filelock.Unlock(f)
	if k := g.take(); k != 1 {
		t.Fatalf("잠금이 풀린 뒤 차례 %d, 1 이어야 한다(못 잡은 훅은 차례를 안 올린다)", k)
	}
}

// SessionStart 는 같은 소켓의 남의 등록을 민다(교체) - 단, 그 등록의 차례가 내 차례보다 뒤면 못 민다.
func TestHookRegStartTakeover(t *testing.T) {
	g := newRegRig(t, t.TempDir())
	s := newFakeSock(t, filepath.Join(shortDir(t), "s.sock"))
	kA := g.take()
	want(t, "A 시작", g.apply(regEventStart, kA, "cc-a", "sess-a", s, "default"), regWritten)
	kC := g.take() // C 의 시작이 먼저 차례를 받고 늦게 쓴다
	kB := g.take()
	want(t, "B 시작", g.apply(regEventStart, kB, "cc-b", "sess-b", s, "default"), regReplaced)
	want(t, "C 의 늦은 시작", g.apply(regEventStart, kC, "cc-c", "sess-c", s, "default"), regYield)
	regs := g.regs()
	if len(regs) != 1 || regs["cc-b"].Tick != kB || regs["cc-b"].StartTick != kB {
		t.Fatalf("받는 곳 = %+v, B(차례 · 시작 차례 %d) 하나여야 한다", regs, kB)
	}
}

// UserPromptSubmit 은 산 등록(같은 소켓 객체)을 못 민다.
func TestHookRegPromptNoTakeover(t *testing.T) {
	g := newRegRig(t, t.TempDir())
	s := newFakeSock(t, filepath.Join(shortDir(t), "s.sock"))
	want(t, "A 시작", g.apply(regEventStart, g.take(), "cc-a", "sess-a", s, "default"), regWritten)
	want(t, "B 프롬프트", g.apply(regEventPrompt, g.take(), "cc-b", "sess-b", s, "default"), regYield)
	if regs := g.regs(); len(regs) != 1 || regs["cc-a"].FdSession != "sess-a" {
		t.Fatalf("받는 곳 = %+v, A 하나여야 한다", regs)
	}
}

// 등록의 소켓 객체가 사라졌으면(같은 경로의 새 소켓) 프롬프트가 교체한다. 같은 소켓의 다음 프롬프트는 시작 차례 · 모드를 잇는다.
func TestHookRegPromptDeadSocketTakeover(t *testing.T) {
	g := newRegRig(t, t.TempDir())
	path := filepath.Join(shortDir(t), "s.sock")
	s := newFakeSock(t, path)
	want(t, "A 시작", g.apply(regEventStart, g.take(), "cc-a", "sess-a", s, "default"), regWritten)
	old, _ := sockIDAt(path)
	s.ln.Close()
	s2 := newFakeSock(t, path)
	if now, _ := sockIDAt(path); now == old {
		t.Skip("이 파일 시스템이 같은 inode 를 다시 줬다 - 객체 바뀜을 못 만든다")
	}
	kB := g.take()
	want(t, "B 프롬프트(A 의 소켓은 사라졌다)", g.apply(regEventPrompt, kB, "cc-b", "sess-b", s2, "bypassPermissions"), regReplaced)
	want(t, "B 다음 프롬프트(빈 모드)", g.apply(regEventPrompt, g.take(), "cc-b", "sess-b", s2, ""), regWritten)
	regs := g.regs()
	b := regs["cc-b"]
	if len(regs) != 1 || b.StartTick != kB || b.Tick != kB+1 || b.Mode != "bypassPermissions" {
		t.Fatalf("받는 곳 = %+v, B 하나(시작 차례 %d · 차례 %d · 모드 이음)여야 한다", regs, kB, kB+1)
	}
}

// 이어지는 SessionStart(clear · compact · resume - 모드를 모른다, 빈 값)는 같은 소켓 객체의 산 등록이 적어 둔 모드를 잇고(시작 차례는 새로),
// 소켓 객체가 바뀌었으면 잇지 않는다(다른 프로세스다).
func TestHookRegStartKeepsKnownMode(t *testing.T) {
	g := newRegRig(t, t.TempDir())
	path := filepath.Join(shortDir(t), "s.sock")
	s := newFakeSock(t, path)
	want(t, "A 시작", g.apply(regEventStart, g.take(), "cc-a", "sess-a", s, "default"), regWritten)
	want(t, "A 프롬프트", g.apply(regEventPrompt, g.take(), "cc-a", "sess-a", s, "bypassPermissions"), regWritten)
	kClear := g.take()
	want(t, "A clear(빈 모드)", g.apply(regEventStart, kClear, "cc-a", "sess-a", s, ""), regWritten)
	if a := g.regs()["cc-a"]; a.Mode != "bypassPermissions" || a.StartTick != kClear {
		t.Fatalf("clear 뒤 받는 곳 = %+v, 모드 bypassPermissions 를 잇고 시작 차례는 %d 여야 한다", a, kClear)
	}
	old, _ := sockIDAt(path)
	s.ln.Close()
	s2 := newFakeSock(t, path)
	if now, _ := sockIDAt(path); now == old {
		t.Skip("이 파일 시스템이 같은 inode 를 다시 줬다 - 객체 바뀜을 못 만든다")
	}
	want(t, "A resume(새 소켓 객체 · 빈 모드)", g.apply(regEventStart, g.take(), "cc-a", "sess-a", s2, ""), regWritten)
	if a := g.regs()["cc-a"]; a.Mode != "" {
		t.Fatalf("새 소켓 객체의 시작 = %+v, 모드를 잇지 않아야 한다(빈 값)", a)
	}
}

// SessionEnd 는 끝 표지를 쓴다(파일이 없어도) - 끝 뒤 늦은 프롬프트 · 시작이 되살리지 못한다. agent 는 끝 표지를 등록으로 안 보고 1시간 뒤 지운다.
func TestHookRegTombstone(t *testing.T) {
	r := newAgentRig(t)
	s := r.sock("s.sock")
	g := newRegRig(t, r.root)
	want(t, "A 시작", g.apply(regEventStart, g.take(), "cc-a", "sess-a", s, "default"), regWritten)
	kLate := g.take()
	want(t, "A 끝", g.apply(regEventEnd, g.take(), "cc-a", "", nil, ""), regEnded)
	want(t, "끝 뒤 늦은 프롬프트", g.apply(regEventPrompt, kLate, "cc-a", "sess-a", s, "default"), regLate)
	kLateStart := g.take()
	want(t, "파일 없는 끝", g.apply(regEventEnd, g.take(), "cc-z", "", nil, ""), regEnded)
	want(t, "끝 뒤 늦은 시작", g.apply(regEventStart, kLateStart, "cc-z", "sess-z", s, "default"), regLate)
	regs := g.regs()
	if len(regs) != 2 || !regs["cc-a"].ended() || !regs["cc-z"].ended() || regs["cc-a"].Socket != "" {
		t.Fatalf("받는 곳 = %+v, 끝 표지 둘(소켓 없음)이어야 한다", regs)
	}
	// 오래된 끝 표지는 agent 가 지운다(갓 쓴 것은 둔다).
	old := sessionReg{V: regVersion, CC: "cc-old", EndedTick: 1, WrittenAt: time.Now().Add(-2 * time.Hour).UTC().Format(model.StampLayout)}
	if err := writeReg(g.dir, old); err != nil {
		t.Fatal(err)
	}
	r.f.setAttempts(testAttempt(1, 100, "sess-a", "cc-a", "card-a"))
	r.start()
	waitFor(t, "오래된 끝 표지 청소", func() bool {
		_, err := os.Lstat(g.dir.join("cc-old.json"))
		return errors.Is(err, os.ErrNotExist)
	})
	waitFor(t, "끝난 세션의 시도는 not_local", r.failedWith(1, model.WhyNotLocal))
	if regs := g.regs(); len(regs) != 2 {
		t.Fatalf("갓 쓴 끝 표지까지 지웠다: %+v", regs)
	}
	if len(s.lines()) != 0 {
		t.Fatal("끝난 세션의 소켓에 울렸다")
	}
}

// 실제 훅(SessionStart · UserPromptSubmit · SessionEnd)으로 한 소켓에는 등록 하나: 새 세션의 시작이 옛 등록을 갈고, 옛 세션의
// 프롬프트는 산 등록을 못 밀고, 끝은 끝 표지를 쓴다.
func TestHookRegOneSocketOne(t *testing.T) {
	h := newHarness(t)
	s := newFakeSock(t, filepath.Join(shortDir(t), "c.sock"))
	if err := SaveConfig(filepath.Join(h.state, "config.json"), Config{Servers: []ServerEntry{{Name: agentTestServer, URL: h.srv.URL}}}); err != nil {
		t.Fatal(err)
	}
	env := inboxEnv(h, map[string]string{EnvMessagingSocket: s.path})
	hook := func(cc, event string, payload map[string]any) {
		t.Helper()
		payload["session_id"], payload["cwd"] = cc, "/tmp"
		raw, _ := json.Marshal(payload)
		env["CLAUDE_CODE_SESSION_ID"] = cc
		if code, out := h.runEnv(env, string(raw), "hook", event, "--harness", "claude"); code != 0 {
			t.Fatalf("%s(%s) 종료코드 %d: %s", event, cc, code, out)
		}
	}
	id, _ := sockIDAt(s.path)

	hook("cc-one", "session-start", map[string]any{"hook_event_name": "SessionStart", "source": "startup"})
	g := newRegRig(t, h.state)
	regs := g.regs()
	one := regs["cc-one"]
	if len(regs) != 1 || one.FdSession == "" || one.Socket != s.path || one.SockID == nil || *one.SockID != id || one.Tick != 1 {
		t.Fatalf("첫 시작 뒤 받는 곳 = %+v, cc-one(원장 세션 · 소켓 · 소켓 객체 · 차례 1) 하나여야 한다", regs)
	}
	hook("cc-two", "session-start", map[string]any{"hook_event_name": "SessionStart", "source": "startup"})
	regs = g.regs()
	two := regs["cc-two"]
	if len(regs) != 1 || two.FdSession == "" || two.FdSession == one.FdSession {
		t.Fatalf("둘째 시작 뒤 받는 곳 = %+v, cc-two 하나여야 한다(한 소켓에 등록 하나)", regs)
	}
	hook("cc-one", "user-prompt", map[string]any{"hook_event_name": "UserPromptSubmit", "prompt": "x"})
	if regs = g.regs(); len(regs) != 1 || regs["cc-two"].Tick != two.Tick {
		t.Fatalf("옛 세션의 프롬프트 뒤 받는 곳 = %+v, cc-two 그대로여야 한다", regs)
	}
	hook("cc-two", "user-prompt", map[string]any{"hook_event_name": "UserPromptSubmit", "prompt": "x", "permission_mode": "bypassPermissions"})
	regs = g.regs()
	if got := regs["cc-two"]; got.Tick <= two.Tick || got.StartTick != two.StartTick || got.Mode != "bypassPermissions" {
		t.Fatalf("프롬프트 뒤 cc-two = %+v, 차례가 오르고 시작 차례는 그대로 · 모드는 페이로드여야 한다", got)
	}
	hook("cc-two", "session-end", map[string]any{"hook_event_name": "SessionEnd", "reason": "other"})
	if regs = g.regs(); len(regs) != 1 || !regs["cc-two"].ended() {
		t.Fatalf("끝 뒤 받는 곳 = %+v, cc-two 의 끝 표지여야 한다", regs)
	}
}

// 한 상태 폴더에는 fd agent 하나다 - 둘째는 곧 1 로 끝난다.
func TestAgentSecondExits(t *testing.T) {
	r := newAgentRig(t)
	r.start()
	r.f.nextConn(t)
	var out, errb bytes.Buffer
	done := make(chan int, 1)
	go func() { done <- run([]string{"agent", "run"}, envOf(r.env), strings.NewReader(""), &out, &errb) }()
	select {
	case code := <-done:
		if code != 1 || !strings.Contains(out.String(), "이미 돈다") {
			t.Fatalf("둘째 fd agent run = %d %q, 1 과 「이미 돈다」여야 한다", code, out.String())
		}
	case <-time.After(agentWait):
		t.Fatal("둘째 fd agent run 이 안 끝났다")
	}
}

// 상태 폴더는 0700 · 파일은 0600 이고, 심볼릭 · 넓은 권한 · 남의 것은 읽지 않는다(내 폴더가 넓으면 좁힌다).
func TestAgentFilePerms(t *testing.T) {
	r := newAgentRig(t)
	s := r.sock("a.sock")
	r.register("cc-a", "sess-a", s)
	r.start()
	r.f.nextConn(t)
	waitFor(t, "차지 저장", func() bool { return r.state().Gen == 1 })
	r.stop()
	sess := filepath.Join(r.root, sessionsDirName, agentTestServer)
	for path, mode := range map[string]os.FileMode{
		r.stateDir(): 0o700, filepath.Join(r.stateDir(), "id"): 0o600, filepath.Join(r.stateDir(), "salt"): 0o600,
		filepath.Join(r.stateDir(), "lock"): 0o600, agentStatePath(r.stateDir(), agentTestServer): 0o600,
		filepath.Join(r.root, sessionsDirName): 0o700, sess: 0o700, filepath.Join(sess, "cc-a.json"): 0o600, filepath.Join(sess, ".tick"): 0o600,
	} {
		fi, err := os.Lstat(path)
		if err != nil || fi.Mode().Perm() != mode || fi.Mode()&os.ModeSymlink != 0 {
			t.Fatalf("%s 의 권한 = %v (%v), %o 여야 한다", filepath.Base(path), fi.Mode(), err, mode)
		}
	}
	for _, name := range []string{"id", "salt"} {
		b, _ := os.ReadFile(filepath.Join(r.stateDir(), name))
		if !isHex32(string(b)) {
			t.Fatalf("agent/%s = %q, 32 hex 여야 한다", name, b)
		}
	}
	// 심볼릭 · 넓은 권한의 받는 곳 파일은 읽지 않는다.
	if err := os.Symlink(filepath.Join(sess, "cc-a.json"), filepath.Join(sess, "cc-link.json")); err != nil {
		t.Fatal(err)
	}
	wide, _ := os.ReadFile(filepath.Join(sess, "cc-a.json"))
	wide = bytes.Replace(wide, []byte(`"cc":"cc-a"`), []byte(`"cc":"cc-wide"`), 1)
	if err := os.WriteFile(filepath.Join(sess, "cc-wide.json"), wide, 0o644); err != nil {
		t.Fatal(err)
	}
	regs, bad, err := listRegs(r.regDir())
	if err != nil || len(regs) != 1 || strings.Join(bad, ",") != "cc-link.json,cc-wide.json" {
		t.Fatalf("받는 곳 = %d 개 · 못 읽음 %v (%v), cc-a 하나와 심볼릭 · 넓은 권한 둘이어야 한다", len(regs), bad, err)
	}
	// 심볼릭 상태 파일은 따라가지 않는다(새로 시작한다).
	statePath := agentStatePath(r.stateDir(), agentTestServer)
	real := filepath.Join(r.stateDir(), "elsewhere")
	if err := os.Rename(statePath, real); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(real, statePath); err != nil {
		t.Fatal(err)
	}
	origin, _ := OriginOf(r.f.srv.URL)
	if st, why := loadAgentState(r.stateH(), agentTestServer, origin, agentTestAccount, agentTestMachine); st.Gen != 0 || why == "" {
		t.Fatalf("심볼릭 상태 파일을 따라갔다(gen %d, 까닭 %q)", st.Gen, why)
	}
	// 내 폴더가 넓으면 좁히고, 심볼릭 폴더는 거절한다.
	if err := os.Chmod(sess, 0o755); err != nil {
		t.Fatal(err)
	}
	if _, err := regFolder(r.root, agentTestServer); err != nil {
		t.Fatal(err)
	}
	if fi, _ := os.Lstat(sess); fi.Mode().Perm() != 0o700 {
		t.Fatalf("넓은 받는 곳 폴더를 안 좁혔다: %v", fi.Mode())
	}
	if err := os.Symlink(t.TempDir(), filepath.Join(r.root, sessionsDirName, "other")); err != nil {
		t.Fatal(err)
	}
	if _, err := regFolder(r.root, "other"); err == nil {
		t.Fatal("심볼릭 받는 곳 폴더를 받아들였다")
	}
}

// 살아 있는 세션이 64 를 넘으면 written_at 최근 64 만 싣고(status 에 뺀 수), 줄면 뺐던 세션이 다음 PUT 에 돌아온다.
func TestAgentSessionCap65(t *testing.T) {
	r := newAgentRig(t)
	dir := r.regDir()
	base := time.Now().Add(-time.Hour)
	for i := 0; i < 65; i++ {
		// 세션마다 제 소켓이다 - 한 소켓 경로의 산 등록은 가장 늦은 차례 하나만 주인이라 목록에 오른다.
		s := r.sock(fmt.Sprintf("s%02d.sock", i))
		id, _ := sockIDAt(s.path)
		reg := sessionReg{V: regVersion, CC: fmt.Sprintf("cc-%02d", i), FdSession: fmt.Sprintf("sess-%02d", i), Socket: s.path, SockID: &id,
			Tick: int64(i + 1), StartTick: int64(i + 1), WrittenAt: base.Add(time.Duration(i) * time.Second).UTC().Format(model.StampLayout)}
		if err := writeReg(dir, reg); err != nil {
			t.Fatal(err)
		}
	}
	has := func(p model.DeviceSessionsPut, id string) bool {
		for _, o := range p.Sessions {
			if o.ID == id {
				return true
			}
		}
		return false
	}
	r.start()
	waitFor(t, "첫 PUT", func() bool { return len(r.f.putsCopy()) >= 1 })
	p := r.f.putsCopy()[0]
	if len(p.Sessions) != model.DeviceSessionsMax || has(p, "sess-00") || !has(p, "sess-64") {
		t.Fatalf("첫 PUT 세션 %d 개(sess-00 있음 %v), 가장 오래된 하나를 뺀 64 여야 한다", len(p.Sessions), has(p, "sess-00"))
	}
	waitFor(t, "뺀 수 저장", func() bool { st := r.state(); return st.Live.Excluded == 1 && st.Live.Sessions == 64 })
	if line := agentStatusLine(agentTestServer, r.state()); !strings.Contains(line, "세션 64(64 넘어 뺀 1)") {
		t.Fatalf("status 줄 %q 에 뺀 수가 없다", line)
	}
	n := len(r.f.putsCopy())
	if err := os.Remove(dir.join("cc-64.json")); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "줄어든 뒤 PUT", func() bool { return len(r.f.putsCopy()) > n })
	p = r.f.putsCopy()[n]
	if len(p.Sessions) != model.DeviceSessionsMax || !has(p, "sess-00") || has(p, "sess-64") {
		t.Fatalf("줄어든 뒤 PUT 세션 %d 개, 뺐던 sess-00 이 돌아와야 한다", len(p.Sessions))
	}
	waitFor(t, "뺀 수 0", func() bool { return r.state().Live.Excluded == 0 })
}

// fd agent status: 꺼짐이면 한 줄과 종료 1, 켜짐이면 서버마다 연결 · 세대 · 미보고 · 영구 소멸 · 미확인 · 세션 수.
func TestAgentStatus(t *testing.T) {
	r := newAgentRig(t)
	status := func() (int, string) {
		var out, errb bytes.Buffer
		code := run([]string{"agent", "status"}, envOf(r.env), strings.NewReader(""), &out, &errb)
		return code, out.String()
	}
	offLine := agentOffLineHere()
	if code, out := status(); code != 1 || out != offLine+"\n" {
		t.Fatalf("꺼진 status = %d %q", code, out)
	}
	s := r.sock("a.sock")
	r.register("cc-a", "sess-a", s)
	r.f.setAttempts(testAttempt(1, 100, "sess-a", "cc-a", "card-1"))
	r.f.set(func() {
		r.f.unackedFn = func(url.Values) *fakeReply {
			return jsonReply(http.StatusOK, map[string]any{"notifications": []any{}, "unacked": 3, "more": false, "next": 0})
		}
	})
	r.start()
	waitFor(t, "보고 · 미확인 저장", func() bool {
		st := r.state()
		rec, _ := r.record(1)
		return rec.Reported == reportedYes && st.Unacked.Count == 3 && st.Live.Connected
	})
	code, out := status()
	for _, part := range []string{"fd agent 켜짐", "서버 main: 연결됨(붙은 때 ", "gen 1", "미보고 0", "영구 소멸 0", "미확인 3", "세션 1"} {
		if code != 0 || !strings.Contains(out, part) {
			t.Fatalf("켜진 status = %d %q, %q 가 있어야 한다", code, out, part)
		}
	}
	r.stop()
	if code, out := status(); code != 1 || !strings.Contains(out, offLine) {
		t.Fatalf("끝난 뒤 status = %d %q", code, out)
	}
	line := agentStatusLine("x", agentState{Gen: 3, Rang: []rangRecord{{Reported: reportedNo}, {Reported: reportedGone}, {Reported: reportedYes}},
		Unacked: agentUnacked{Count: 2}, Live: agentLive{Stopped: "까닭", Sessions: 64, Excluded: 2, Warn: "경고 글"}})
	if want := "서버 x: 멈춤(까닭) · gen 3 · 미보고 1 · 영구 소멸 1 · 미확인 2 · 세션 64(64 넘어 뺀 2) · 경고: 경고 글"; line != want {
		t.Fatalf("status 줄 = %q\n            %q 여야 한다", line, want)
	}
}

// agentOffLineHere 는 이 플랫폼에서 안 깔린 기기의 꺼짐 줄이다 - 서비스 관리자가 없는 유닉스(BSD 등)는 install 을 짚지 않는다.
func agentOffLineHere() string {
	if ctlFor(runtime.GOOS) == nil {
		return agentOffNoService
	}
	return agentOffNotInstalled
}

// fd doctor 는 같은 잠금 판정으로 fd agent 꺼짐 한 줄을 낸다(켜져 있으면 켜짐).
func TestDoctorAgentOff(t *testing.T) {
	liveLockHolder(t)
	h := newHarness(t)
	_, out := h.run("", "doctor")
	if !strings.Contains(out, agentOffLineHere()) {
		t.Fatalf("fd agent 가 꺼졌는데 doctor 에 %q 가 없다:\n%s", agentOffLineHere(), out)
	}
	if _, err := os.Lstat(filepath.Join(h.state, agentDirName)); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("doctor 의 꺼짐 판정이 agent 폴더를 만들었다")
	}
	release, held, err := agentLock(h.state, true)
	if err != nil || !held {
		t.Fatalf("agent 잠금을 못 잡았다: %v", err)
	}
	defer release()
	_, out = h.run("", "doctor")
	if strings.Contains(out, agentOffLineHere()) || !strings.Contains(out, "fd agent 켜짐") {
		t.Fatalf("fd agent 가 도는데 doctor 가 꺼짐을 냈다:\n%s", out)
	}
	// 띄운 기록(agent/run) 없이 잠금을 쥔 실행(기록 전 옛 판의 손 agent)은 OS 가 말한 잠금 주인 pid 로 짚는다(linux /proc/locks · darwin lsof)
	if runtime.GOOS == "linux" || runtime.GOOS == "darwin" {
		if want := fmt.Sprintf("fd agent 켜짐 - 손으로 띄움(pid %d ", os.Getpid()); !strings.Contains(out, want) {
			t.Fatalf("기록 없는 잠금 주인을 doctor 가 짚지 않았다(%q 가 없다):\n%s", want, out)
		}
	}
}

// 소켓 재기: 쓰지 않는 connect 가 서면 살아 있음, 거절 · 없음 · 소켓 아님 · 객체 바뀜은 확정 죽음, 막히는 connect 는 모름이다. 죽은
// 소켓 셋이 connect 에서 막혀도 한 훑기는 3초 예산 안에 끝난다(동시 8, connect 하나 1초).
//
// ★ 「얼마 안에」는 걸린 시간의 위 문턱이 아니라 connect 마다 받은 기한으로 잰다 - 막히는 connect 가 받은 남은 몫이 connect 하나의 기한 ·
// 훑기 예산을 넘지 않으면 그 안에 끝난다. 걸린 시간을 위로 재면 부하에서 고루틴 깨움이 늦은 것만으로 졌다. 아래 문턱(기한 전에 안
// 끊었다)은 부하가 키우기만 하므로 남긴다.
func TestProbeDeadSocketsBudget(t *testing.T) {
	dir := shortDir(t)
	alive := newFakeSock(t, filepath.Join(dir, "alive.sock"))
	refused := filepath.Join(dir, "refused.sock")
	ln, err := net.Listen("unix", refused)
	if err != nil {
		t.Fatal(err)
	}
	ln.(*net.UnixListener).SetUnlinkOnClose(false)
	ln.Close() // 소켓 파일은 남고 듣는 이는 없다 - connect 거절
	plain := filepath.Join(dir, "plain.sock")
	if err := os.WriteFile(plain, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	moved := newFakeSock(t, filepath.Join(dir, "moved.sock"))
	id := func(p string) *sockID {
		v, ok := sockIDAt(p)
		if !ok {
			return &sockID{Dev: 1, Ino: 1}
		}
		return &v
	}
	movedID := *id(moved.path)
	movedID.Ino++
	hang := map[string]bool{}
	var hangs []probeTarget
	for i := 0; i < 3; i++ {
		s := newFakeSock(t, filepath.Join(dir, fmt.Sprintf("hang%d.sock", i)))
		hang[s.path] = true
		hangs = append(hangs, probeTarget{Socket: s.path, SockID: id(s.path)})
	}
	var mu sync.Mutex
	dials := 0
	var hangLeft []time.Duration // 막히는 connect 마다 받은 기한의 남은 몫
	dial := func(ctx context.Context, path string) (net.Conn, error) {
		mu.Lock()
		dials++
		mu.Unlock()
		if hang[path] {
			dl, ok := ctx.Deadline()
			left := time.Until(dl)
			if !ok {
				left = time.Duration(math.MaxInt64)
			}
			mu.Lock()
			hangLeft = append(hangLeft, left)
			mu.Unlock()
			<-ctx.Done()
			return nil, ctx.Err()
		}
		return dialUnix(ctx, path)
	}
	// probe 는 한 훑기를 돌리고 막히는 connect 가 받은 기한의 가장 큰 남은 몫을 함께 낸다. 기한이 아예 없으면 훑기가 안 끝나므로 천장
	// (agentWait)에서 진다.
	probe := func(targets []probeTarget, budget time.Duration) ([]string, time.Duration) {
		t.Helper()
		mu.Lock()
		hangLeft = nil
		mu.Unlock()
		done := make(chan []string, 1)
		go func() { done <- probeSockets(context.Background(), dial, targets, budget) }()
		got := waitChan(t, done, "소켓 재기가 끝난다")
		mu.Lock()
		defer mu.Unlock()
		var most time.Duration
		for _, l := range hangLeft {
			most = max(most, l)
		}
		return got, most
	}
	targets := []probeTarget{
		{Socket: alive.path, SockID: id(alive.path)},
		{Socket: refused, SockID: id(refused)},
		{Socket: filepath.Join(dir, "missing.sock"), SockID: &sockID{Dev: 1, Ino: 2}},
		{Socket: plain, SockID: id(plain)},
		{Socket: moved.path, SockID: &movedID},
	}
	got, _ := probe(append(targets, hangs...), probeBudget)
	wantRes := []string{probeAlive, probeDead, probeDead, probeDead, probeDead, probeUnknown, probeUnknown, probeUnknown}
	if strings.Join(got, ",") != strings.Join(wantRes, ",") {
		t.Fatalf("소켓 재기 = %v, %v 여야 한다", got, wantRes)
	}
	if dials != 5 {
		t.Fatalf("connect %d 번, 다섯(살아 있음 · 거절 · 막힘 셋)이어야 한다 - 소켓 아님 · 없음 · 객체 바뀜은 connect 안 한다", dials)
	}
	if n := len(alive.lines()); n != 0 {
		t.Fatalf("소켓 재기가 %d 줄 썼다", n)
	}
	// 막히는 죽은 소켓 셋: 3초 예산 안(connect 하나의 기한 1초)에 끝난다.
	t0 := time.Now()
	_, left := probe(hangs, probeBudget)
	if d := time.Since(t0); d < probeConnectWait-50*time.Millisecond {
		t.Fatalf("막히는 소켓 셋 재기 %s, connect 기한(%s) 전에 끊었다", d, probeConnectWait)
	}
	if left > probeConnectWait {
		t.Fatalf("막히는 connect 가 남은 몫 %s 의 기한을 받았다 - connect 하나의 기한(%s) 안이어야 한다", left, probeConnectWait)
	}
	// 예산이 다하면 못 잰 것은 모름이다(동시 8 을 넘는 막힘).
	var many []probeTarget
	for i := 0; i < 20; i++ {
		many = append(many, hangs[i%3])
	}
	got, left = probe(many, 300*time.Millisecond)
	if left > 300*time.Millisecond {
		t.Fatalf("예산 300ms 의 재기에서 막히는 connect 가 남은 몫 %s 의 기한을 받았다 - 예산을 넘는다", left)
	}
	for i, v := range got {
		if v != probeUnknown {
			t.Fatalf("예산 밖 재기 %d = %s, 모름이어야 한다", i, v)
		}
	}
}

// 울리기 결과 넷: 줄을 다 쓰면 delivered, 연결이 안 서면 failed(없음 · 거절), 쓰다 기한이면 unknown write_timeout, 쓰기 전 취소면 untried.
func TestRingLineResults(t *testing.T) {
	dir := shortDir(t)
	s := newFakeSock(t, filepath.Join(dir, "ok.sock"))
	line := []byte("{\"type\":\"user\"}\n")
	soon := func() time.Time { return time.Now().Add(5 * time.Second) }
	if res, why := ringLine(context.Background(), dialUnix, s.path, line, soon(), nil); res != ringDelivered || why != "" {
		t.Fatalf("산 소켓 = %s %s, delivered 여야 한다", res, why)
	}
	waitFor(t, "받은 줄", func() bool { return len(s.lines()) == 1 && s.lines()[0] == string(line) })
	if res, why := ringLine(context.Background(), dialUnix, filepath.Join(dir, "none.sock"), line, soon(), nil); res != ringFailed || why != model.WhyDeadNoSocket {
		t.Fatalf("없는 소켓 = %s %s, failed dead_no_socket 이어야 한다", res, why)
	}
	refused := filepath.Join(dir, "ref.sock")
	ln, err := net.Listen("unix", refused)
	if err != nil {
		t.Fatal(err)
	}
	ln.(*net.UnixListener).SetUnlinkOnClose(false)
	ln.Close()
	if res, why := ringLine(context.Background(), dialUnix, refused, line, soon(), nil); res != ringFailed || why != model.WhyDeadRefused {
		t.Fatalf("거절 소켓 = %s %s, failed dead_refused 여야 한다", res, why)
	}
	pipe := func(ctx context.Context, _ string) (net.Conn, error) {
		c, srv := net.Pipe()
		t.Cleanup(func() { srv.Close() })
		return c, nil
	}
	if res, why := ringLine(context.Background(), pipe, "x", line, time.Now().Add(100*time.Millisecond), nil); res != ringUnknown || why != model.WhyWriteTimeout {
		t.Fatalf("안 읽는 받는 쪽 = %s %s, unknown write_timeout 이어야 한다", res, why)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if res, _ := ringLine(ctx, dialUnix, s.path, line, soon(), nil); res != ringUntried {
		t.Fatalf("취소된 문맥 = %s, untried 여야 한다", res)
	}
	if res, _ := ringLine(context.Background(), dialUnix, s.path, line, time.Now().Add(-time.Second), nil); res != ringUntried {
		t.Fatalf("기한 지난 줄 = %s, untried 여야 한다", res)
	}
}

// 클라이언트 전송 한 자리: 쓰기(POST · PUT · PATCH · DELETE)는 Fd-Ring: ledger 를 싣고 읽기(GET)는 싣지 않는다.
func TestClientRingHeaderOnWrites(t *testing.T) {
	var mu sync.Mutex
	got := map[string]string{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		mu.Lock()
		got[r.Method] = r.Header.Get(model.HeaderRing)
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{}`))
	}))
	defer srv.Close()
	cli := &Client{URL: srv.URL, HTTP: &http.Client{Timeout: 2 * time.Second}, Log: slog.New(slog.NewTextHandler(io.Discard, nil)),
		Now: func() time.Time { return time.Now().UTC() }}
	for _, m := range []string{http.MethodGet, http.MethodPost, http.MethodPut, http.MethodPatch, http.MethodDelete} {
		var body any
		if m != http.MethodGet && m != http.MethodDelete {
			body = map[string]string{"x": "y"}
		}
		if _, _, err := cli.do(context.Background(), m, "/api/v1/x", body, ""); err != nil {
			t.Fatalf("%s: %v", m, err)
		}
	}
	for m, v := range got {
		if w := map[bool]string{true: "", false: model.RingLedger}[m == http.MethodGet]; v != w {
			t.Fatalf("%s 의 Fd-Ring = %q, %q 여야 한다", m, v, w)
		}
	}
	if len(got) != 5 {
		t.Fatalf("요청 %d 개만 받았다", len(got))
	}
}

// 여럿이 같은 새 이름을 O_CREAT 로 동시에 열어도(처음 잠금 파일을 함께 만드는 훅들) 모두 같은 파일을 연다. macOS 의 openat(O_CREAT)
// 는 진 쪽에 ENOENT 를 냈다 - 훅이 잠금을 못 열고 후보를 건너뛰었다(TestHookAdvanceRace 의 첫 회).
func TestOpenAtConcurrentCreate(t *testing.T) {
	for round := 0; round < 200; round++ {
		d, err := openPrivDir(filepath.Join(t.TempDir(), "svc"))
		if err != nil {
			t.Fatal(err)
		}
		var wg sync.WaitGroup
		errs := make(chan error, 8)
		for g := 0; g < 8; g++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				f, err := d.open(".lock", os.O_RDWR|os.O_CREATE, 0o600)
				if err != nil {
					errs <- err
					return
				}
				f.Close()
			}()
		}
		wg.Wait()
		d.close()
		close(errs)
		for err := range errs {
			t.Fatalf("%d 회: 동시에 만들며 연 쪽이 졌다: %v", round, err)
		}
	}
}
