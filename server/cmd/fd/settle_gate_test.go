//go:build unix

package main

import (
	"bufio"
	"bytes"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/kweiza/flightdeck/internal/judge"
	"github.com/kweiza/flightdeck/internal/window"
)

// 채팅 답 1차의 출시 관문(G1 · G2 · G3 · FA · FB)과 2판 합격선(같은 보기 이름 두 물음 · 조건부 답 · 작업자 인용문에서 잘못 확정 0)을
// 가짜 서버(chatRig) + **실제 훅 바이너리**(이 시험 바이너리를 FDT_RUN_AS_FD=1 로) + SIGKILL 끼움으로 잰다. 정산 자식은 실제로 분리돼 뜬다.
//
//   - 띄운 프로세스(훅 · 정산 자식)는 모두 pid 기록(FDT_PID_LOG)에 남고 - 자식은 띄운 부모가 Start 직후 적는다(gateChildSetup) - 시험마다
//     끝에 「남은 프로세스 0」을 단정한다(gateRig.quiet). 끄는 것은 그 pid(묶음)로만 한다.
//   - 훑기 나이(sweepAge 30초)는 실제 바이너리에서만 FDT_SWEEP_AGE 로 줄인다. 나이 경계 자체는 시험 프로세스 안 시험이 잰다
//     (TestSweepLeavesYoungRecords).
//   - 서버 쪽 한 Tx 판정(mark_changed · candidate_stale · 수령 + 닫기 한 Tx · 같은 대화 두 답의 확정 하나)은 실제 서버 코드가 해야 하는
//     일이라 시험 PG 의 서비스 시험이 잰다(internal/service 의 settle_gate_test.go 와 C5 · C6 시험) - 여기서는 그 응답을 받은 훅 쪽(쓰기 0 ·
//     같은 키 재전송 · 다시 주입)을 잰다.

// gateChildSetup 은 실제 바이너리로 도는 fd(TestMain 의 FDT_RUN_AS_FD 갈래)의 시험 손잡이다: FDT_SWEEP_AGE 면 훑기 나이를 바꾸고,
// FDT_PID_LOG 면 자기 pid 를 적고 정산 자식을 띄울 때 그 pid 를 Start 직후 적는다(부모가 끝나기 전에 - 시험이 자식을 놓치지 않게).
func gateChildSetup() {
	if v := os.Getenv("FDT_SWEEP_AGE"); v != "" {
		if d, err := time.ParseDuration(v); err == nil {
			sweepAge = d
		}
	}
	log := os.Getenv("FDT_PID_LOG")
	if log == "" {
		return
	}
	appendPid(log, os.Getpid(), os.Args[1:])
	settleSpawn = func(args []string, dir string) error {
		exe, err := os.Executable()
		if err != nil {
			return err
		}
		cmd := detachedCmd(exe, args, dir)
		if err := cmd.Start(); err != nil {
			return err
		}
		appendPid(log, cmd.Process.Pid, args)
		return cmd.Process.Release()
	}
}

// appendPid 는 pid 와 그 프로세스의 시작 시각(window.LaunchedOf - 16진)을 적는다. 정리(cleanup)는 시작 시각이 같은 pid 만 끈다 - 시험이 끝난
// 뒤 같은 pid 를 다시 쓴 남의 프로세스를 치지 않게.
func appendPid(log string, pid int, args []string) {
	f, err := os.OpenFile(log, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
	if err != nil {
		return
	}
	defer f.Close()
	started, _ := window.LaunchedOf(pid)
	fmt.Fprintf(f, "%d %s %s\n", pid, hex.EncodeToString([]byte(started)), strings.Join(args, " "))
}

// gateRig 은 chatRig 에 실제 바이너리 훅 · pid 기록 · 중단 끼움을 더한 것이다.
type gateRig struct {
	*chatRig
	pidLog string
}

func newGateRig(t *testing.T) *gateRig {
	t.Helper()
	r := newChatRig(t)
	r.gates, r.gateHit = map[string]chan struct{}{}, make(chan string, 16)
	g := &gateRig{chatRig: r, pidLog: filepath.Join(t.TempDir(), "pids")}
	// 훅은 캐시된 능력 표지를 읽는다 - /healthz 를 붙잡으면 정산 자식만 선다.
	root, err := turnRoot(r.state, agentTestServer)
	if err != nil {
		t.Fatal(err)
	}
	if err := writeTurnJSON(root, "caps.json", chatCaps{At: time.Now().UTC(), Asks: true, ActBinding: true, Deliveries: true, ChatAnswers: true, ActAskHash: true}); err != nil {
		t.Fatal(err)
	}
	root.close()
	t.Cleanup(g.cleanup) // 서버를 닫기 전에(정리는 거꾸로 돈다) 붙잡은 요청을 풀고 남은 프로세스를 끈다
	return g
}

// hold 는 "메서드 경로꼬리" 요청을 붙잡기 시작한다. release 로 푼다.
func (g *gateRig) hold(key string) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.gates[key] = make(chan struct{})
}

func (g *gateRig) release(key string) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if c, ok := g.gates[key]; ok {
		delete(g.gates, key)
		close(c)
	}
}

// waitHit 은 붙잡은 요청 key 가 올 때까지 기다린다.
func (g *gateRig) waitHit(key string) {
	g.t.Helper()
	deadline := time.After(20 * time.Second)
	for {
		select {
		case k := <-g.gateHit:
			if k == key {
				return
			}
		case <-deadline:
			g.t.Fatalf("%s 가 오지 않았다", key)
		}
	}
}

func (g *gateRig) cleanup() {
	g.mu.Lock()
	for k, c := range g.gates {
		delete(g.gates, k)
		close(c)
	}
	g.mu.Unlock()
	for _, p := range g.pids() {
		if !processGone(p.pid) && p.sameProcess() {
			_ = syscall.Kill(p.pid, syscall.SIGKILL)
		}
	}
}

type gatePid struct {
	pid     int
	started string // 적을 때 잰 시작 시각(window.LaunchedOf - 못 쟀으면 빈 글)
	args    string
}

// sameProcess 는 지금 그 pid 가 적은 그 프로세스인가다(시작 시각이 같다). 시작 시각을 못 쟀으면 거짓이다 - 남의 프로세스일 수 있으면 끄지 않는다.
func (p gatePid) sameProcess() bool {
	now, err := window.LaunchedOf(p.pid)
	return err == nil && p.started != "" && now == p.started
}

// pids 는 기록된 프로세스다(pid 마다 처음 줄).
func (g *gateRig) pids() []gatePid {
	f, err := os.Open(g.pidLog)
	if err != nil {
		return nil
	}
	defer f.Close()
	var out []gatePid
	seen := map[int]bool{}
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		head, rest, _ := strings.Cut(sc.Text(), " ")
		started, args, _ := strings.Cut(rest, " ")
		pid, err := strconv.Atoi(head)
		if err != nil || seen[pid] {
			continue
		}
		raw, _ := hex.DecodeString(started)
		seen[pid] = true
		out = append(out, gatePid{pid: pid, started: string(raw), args: args})
	}
	return out
}

// childPid 는 몫 표지(--seq · --stop · --sweep)를 실은 정산 자식 가운데 skip 에 없는 첫 pid 다(올 때까지 기다린다).
func (g *gateRig) childPid(mode string, skip ...int) int {
	g.t.Helper()
	deadline := time.Now().Add(20 * time.Second)
	for time.Now().Before(deadline) {
		for _, p := range g.pids() {
			if strings.Contains(p.args, "settle") && strings.Contains(p.args, mode) && !slices.Contains(skip, p.pid) {
				return p.pid
			}
		}
		time.Sleep(20 * time.Millisecond)
	}
	g.t.Fatalf("정산 자식(%s)이 뜨지 않았다: %v", mode, g.pids())
	return 0
}

// kill 은 정산 자식 pid 의 묶음(새 세션의 리더라 pgid = pid)을 SIGKILL 로 끄고 없어질 때까지 기다린다.
func (g *gateRig) kill(pid int) {
	g.t.Helper()
	_ = syscall.Kill(-pid, syscall.SIGKILL)
	deadline := time.Now().Add(10 * time.Second)
	for !processGone(pid) && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	if !processGone(pid) {
		g.t.Fatalf("pid %d 가 SIGKILL 뒤에도 산다", pid)
	}
}

// quiet 은 기록된 프로세스가 모두 끝나기를 기다리고, 남은 것이 있으면 그 pid 로 끄고 시험을 실패시킨다(남은 프로세스 0).
func (g *gateRig) quiet() {
	g.t.Helper()
	deadline := time.Now().Add(30 * time.Second)
	for time.Now().Before(deadline) {
		alive := 0
		for _, p := range g.pids() {
			if !processGone(p.pid) {
				alive++
			}
		}
		if alive == 0 {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	var left []gatePid
	for _, p := range g.pids() {
		if !processGone(p.pid) {
			left = append(left, p)
			if p.sameProcess() { // 끝난 뒤 pid 가 남에게 다시 쓰였으면 끄지 않는다
				_ = syscall.Kill(p.pid, syscall.SIGKILL)
			}
		}
	}
	g.t.Fatalf("끝나지 않은 프로세스 %d 개: %v", len(left), left)
}

// hookCmd 는 훅 하나의 실제 바이너리 실행이다(자기 묶음 - 묶음째 끌 수 있게). 대화는 cc, 덧붙일 환경은 extra("K=V").
func (g *gateRig) hookCmd(event, cc string, payload map[string]any, extra ...string) (*exec.Cmd, *bytes.Buffer) {
	payload["session_id"], payload["cwd"] = cc, g.cwd
	if g.transcript != "" {
		payload["transcript_path"] = g.transcript
	}
	raw, _ := json.Marshal(payload)
	cmd := exec.Command(testBinary(g.t), "hook", event, "--harness", "claude")
	cmd.Env = []string{"FDT_RUN_AS_FD=1", "PATH=" + os.Getenv("PATH"), "FDT_PID_LOG=" + g.pidLog, "FD_OBSERVE=0",
		"CLAUDE_PID=" + strconv.Itoa(os.Getpid())} // 창 식별(turnWindowOf)은 실제 길로 - 훅의 부모가 이 시험 프로세스다
	for k, v := range g.env() {
		cmd.Env = append(cmd.Env, k+"="+v)
	}
	cmd.Env = append(append(cmd.Env, "CLAUDE_CODE_SESSION_ID="+cc), extra...)
	cmd.Dir = g.cwd
	cmd.Stdin = bytes.NewReader(raw)
	var out bytes.Buffer
	cmd.Stdout = &out
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	return cmd, &out
}

// runHook 은 훅 하나를 끝까지 돌리고 stdout 을 낸다(정산 자식은 기다리지 않는다 - quiet).
func (g *gateRig) runHook(event, cc string, payload map[string]any, extra ...string) string {
	g.t.Helper()
	cmd, out := g.hookCmd(event, cc, payload, extra...)
	if err := cmd.Start(); err != nil {
		g.t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()
	select {
	case <-done:
	case <-time.After(30 * time.Second):
		_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
		<-done
		g.t.Fatalf("훅 %s 가 끝나지 않았다", event)
	}
	return out.String()
}

func (g *gateRig) ups(cc, text string) string {
	return g.runHook("user-prompt", cc, map[string]any{"hook_event_name": "UserPromptSubmit", "prompt": text})
}

func (g *gateRig) stopHook(cc, text string) string {
	return g.runHook("stop", cc, map[string]any{"hook_event_name": "Stop", "last_assistant_message": text})
}

// sessionStart 는 다른 대화 cc 의 SessionStart 다(훑기 나이 0 - 밀린 기록을 곧바로 집는다).
func (g *gateRig) sessionStart(cc string) string {
	return g.runHook("session-start", cc, map[string]any{"hook_event_name": "SessionStart", "source": "startup"}, "FDT_SWEEP_AGE=0s")
}

// acts 는 받은 /act 본문들이다(동작 이름 action 이 비지 않으면 그것만).
func (g *gateRig) acts(action string) []map[string]any {
	g.mu.Lock()
	defer g.mu.Unlock()
	var out []map[string]any
	for _, q := range g.reqs {
		if q.method != http.MethodPost || !strings.HasSuffix(q.path, "/act") {
			continue
		}
		var b map[string]any
		_ = json.Unmarshal(q.body, &b)
		b["_path"], b["_key"] = q.path, q.key
		if action == "" || b["action"] == action {
			out = append(out, b)
		}
	}
	return out
}

// settledOf 는 이 대화(chatCC)의 정산 결과들이다(번호 순).
func (g *gateRig) settledOf() []turnSettled {
	var out []turnSettled
	for _, n := range g.files(".settled.json") {
		var s turnSettled
		b, _ := os.ReadFile(filepath.Join(g.ccDir(), n))
		if json.Unmarshal(b, &s) == nil {
			out = append(out, s)
		}
	}
	return out
}

func (g *gateRig) lastSettled() turnSettled {
	g.t.Helper()
	s := g.settledOf()
	if len(s) == 0 {
		g.t.Fatalf("정산 결과가 없다(파일 %v)", g.files(""))
	}
	return s[len(s)-1]
}

var confirmTokenRe = regexp.MustCompile(`\[fd 확인 #(c[0-9a-f]{8})\]`)

// tokenIn 은 주입 글의 확인 줄 토큰이다(없으면 시험 실패).
func tokenIn(t *testing.T, out string) string {
	t.Helper()
	m := confirmTokenRe.FindStringSubmatch(out)
	if m == nil {
		t.Fatalf("확인 줄이 없다: %q", out)
	}
	return m[1]
}

var confirmLineRe = regexp.MustCompile(`\[fd 확인 #c[0-9a-f]{8}\][^\n]*`)

// confirmLineIn 은 주입 글의 확인 줄 전체다(응답이 사람에게 보일 그 줄 - 없으면 시험 실패).
func confirmLineIn(t *testing.T, out string) string {
	t.Helper()
	l := confirmLineRe.FindString(out)
	if l == "" {
		t.Fatalf("확인 줄이 없다: %q", out)
	}
	return l
}

// withCandidate 는 물음 스냅숏 한 줄에 카드의 지금 후보 토큰을 싣는다.
func withCandidate(card, tok string) string {
	return strings.Replace(card, `"view":`, `"candidate":"`+tok+`","view":`, 1)
}

const gateOtherCC = "cc-gate-other"

// presentDecision 은 결정 꼴 물음을 실제 훅으로 내놓는다: 사람 프롬프트 하나(보강 스냅숏) → Stop 이 결정을 읽어 카드를 열고 제시 기록에
// 채운다. 그 카드 id 를 낸다.
func (g *gateRig) presentDecision() string {
	g.t.Helper()
	askID := chatAskID(chatCC, stopAskGround)
	g.setOpen(`[` + askCardOf(askID, decisionOf(g.t, stopDecisionText)) + `]`)
	g.ups(chatCC, "골라 줘")
	g.stopHook(chatCC, stopDecisionText)
	g.quiet()
	if p := g.presented(); !slices.Contains(presentedItems(p), askID) {
		g.t.Fatalf("제시 기록에 결정 카드가 없다: %+v", p)
	}
	return askID
}

// ── G1 ──

// G1: 「추천대로」를 보낸 직후 UPS 의 정산 자식이 SIGKILL 로 죽고(접수 · 보강만 남음) 같은 대화를 다시 열지 않아도, **다른 대화**의
// SessionStart 가 그 기록을 정산한다 - /act 정확히 1회, 그 카드에만.
func TestGateG1AnotherConversationsStartSettles(t *testing.T) {
	g := newGateRig(t)
	askID := g.presentDecision()
	g.hold("GET /healthz")
	g.ups(chatCC, "추천대로")
	child := g.childPid("--seq")
	g.waitHit("GET /healthz")
	g.kill(child)
	g.release("GET /healthz")
	g.quiet()
	if n := len(g.acts("")); n != 0 {
		t.Fatalf("자식이 죽었는데 /act %d 번", n)
	}
	if got := g.files(".settled.json"); len(got) != 1 { // 「골라 줘」 none 뿐, 「추천대로」는 미정산
		t.Fatalf("SIGKILL 뒤 정산 결과 %v - 「추천대로」는 미정산이어야 한다", got)
	}
	g.sessionStart(gateOtherCC)
	g.childPid("--sweep")
	g.quiet()
	acts := g.acts("")
	if len(acts) != 1 || acts[0]["action"] != "choose" || acts[0]["_path"] != "/api/v1/items/"+askID+"/act" ||
		acts[0]["session_cc"] != chatCC || acts[0]["interp"] != "exact" {
		t.Fatalf("다른 대화의 SessionStart 뒤 /act = %v - 그 카드에 고르기 한 번이어야 한다", acts)
	}
	if s := g.lastSettled(); s.Result != settledWritten {
		t.Fatalf("정산 결과 %+v", s)
	}
	// 다시 시작해도 더 쓰지 않는다.
	g.sessionStart(gateOtherCC)
	g.quiet()
	if n := len(g.acts("")); n != 1 {
		t.Fatalf("두 번째 SessionStart 뒤 /act %d 번", n)
	}
}

// G1: 정산 자식이 /act 를 보낸 **뒤** 응답을 받기 전에 SIGKILL 로 죽으면(서버는 받았을 수 있다), 같은 대화를 다시 열지 않아도 다른 대화의
// SessionStart 훑기가 같은 멱등 키 · 같은 본문 바이트로 다시 보내 한 번만 적힌다(written). 보내는 대화 증명은 답한 대화의 보강 세션이다 -
// 훑는 대화의 세션이 아니다(가짜 서버가 대화마다 세션 id 를 따로 내고 /act 의 session 을 맞댄다).
func TestGateG1KilledAtTheActIsResentWithTheSameBytes(t *testing.T) {
	g := newGateRig(t)
	askID := g.presentDecision()
	g.hold("POST /act")
	g.ups(chatCC, "추천대로")
	child := g.childPid("--seq")
	g.waitHit("POST /act")
	g.kill(child)
	g.mu.Lock()
	g.viewRev = 9 // 카드 개정이 오른 뒤의 재시도 - 본문을 다시 지으면 expected_rev 가 달라 바이트가 갈린다
	g.mu.Unlock()
	g.release("POST /act")
	g.quiet()
	if got := g.files(".settled.json"); len(got) != 1 { // 「골라 줘」 none 뿐
		t.Fatalf("/act 중 SIGKILL 뒤 정산 결과 %v - 「추천대로」는 미정산이어야 한다", got)
	}
	g.sessionStart(gateOtherCC)
	g.childPid("--sweep")
	g.quiet()
	g.mu.Lock()
	var acts []rigReq
	for _, q := range g.reqs {
		if strings.HasSuffix(q.path, "/act") {
			acts = append(acts, q)
		}
	}
	writes := g.actWrites
	g.mu.Unlock()
	if len(acts) != 2 || acts[0].key != acts[1].key || !bytes.Equal(acts[0].body, acts[1].body) || acts[0].path != "/api/v1/items/"+askID+"/act" {
		t.Fatalf("/act %d 번 - 같은 키 · 같은 바이트 두 번이어야 한다: %q", len(acts), acts)
	}
	if writes != 1 {
		t.Fatalf("서버가 처리한 쓰기 %d 번 - 재시도는 재생이어야 한다", writes)
	}
	var body map[string]any
	_ = json.Unmarshal(acts[1].body, &body)
	if body["session"] != rigSession(chatCC) || body["session_cc"] != chatCC || body["session"] == rigSession(gateOtherCC) {
		t.Fatalf("다시 보낸 /act 의 대화 = %v · %v - 답한 대화의 보강 세션이어야 한다", body["session"], body["session_cc"])
	}
	if s := g.lastSettled(); s.Result != settledWritten {
		t.Fatalf("정산 결과 %+v", s)
	}
}

// G1: 보강 단계 전에 UPS 훅이 죽으면(접수만 남음) 다른 대화의 SessionStart 가 그 기록을 「연결할 카드 미확인」 한 건으로 닫는다 -
// /act 0 회(새로 열린 카드든 열려 있던 카드든 일반 지시어로는 맞추지 않는다).
func TestGateG1BareRecordIsUnlinked(t *testing.T) {
	g := newGateRig(t)
	g.presentDecision()
	g.hold("POST /signals")
	cmd, _ := g.hookCmd("user-prompt", chatCC, map[string]any{"hook_event_name": "UserPromptSubmit", "prompt": "추천대로"})
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	g.waitHit("POST /signals")
	_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
	_ = cmd.Wait()
	g.release("POST /signals")
	g.quiet()
	seqs, _ := turnSeqsIn(g.ccDir())
	last := seqs[len(seqs)-1]
	if _, err := os.Stat(filepath.Join(g.ccDir(), last+".asks.json")); err == nil {
		t.Fatal("훅이 보강 전에 죽었는데 보강이 있다")
	}
	g.sessionStart(gateOtherCC)
	g.childPid("--sweep")
	g.quiet()
	if n := len(g.acts("")); n != 0 {
		t.Fatalf("보강 없는 「추천대로」가 /act %d 번", n)
	}
	if s := g.lastSettled(); s.Result != settledUnlinked || s.Seq != last || s.Why != unlinkedNoCard {
		t.Fatalf("정산 결과 %+v - unlinked(no_card) 여야 한다", s)
	}
	marks := filesWithPrefix(g.chatRig, unlinkedPrefix)
	if len(marks) != 1 {
		t.Fatalf("미연결 표지 %v - 한 건이어야 한다", marks)
	}
	var m unlinkedMark
	b, _ := os.ReadFile(filepath.Join(g.ccDir(), marks[0]))
	if json.Unmarshal(b, &m) != nil || m.Head != "추천대로" || m.Seq != last {
		t.Fatalf("미연결 표지 = %s", b)
	}
}

// turnSeqsIn 은 폴더의 접수 번호들이다(번호 순).
func turnSeqsIn(dir string) ([]string, error) {
	ents, err := os.ReadDir(dir)
	var out []string
	for _, e := range ents {
		if s, ok := strings.CutSuffix(e.Name(), ".in.json"); ok {
			out = append(out, s)
		}
	}
	slices.Sort(out)
	return out, err
}

// ── G2 ──

// G2: 접수 뒤 보드 넘기기로 세대가 바뀌면 서버가 정산의 /act 를 mark_changed 로 거절한다 - 훅은 낡음(stale)으로 닫고 다시 보내지 않는다.
func TestGateG2HandoffAfterTheAnswerIsStale(t *testing.T) {
	g := newGateRig(t)
	g.actQueue, g.actCode = []int{http.StatusConflict}, "mark_changed"
	g.ups(chatCC, "q1 A안")
	g.quiet()
	if s := g.lastSettled(); s.Result != settledStale || len(s.Targets) != 1 || s.Targets[0].Code != "mark_changed" {
		t.Fatalf("정산 결과 %+v - stale(mark_changed) 여야 한다", s)
	}
	g.sessionStart(gateOtherCC)
	g.quiet()
	if n := len(g.acts("")); n != 1 {
		t.Fatalf("낡은 답을 다시 보냈다: /act %d 번", n)
	}
}

// G2: 같은 대화를 두 창에서 재개해 동시에 UPS 가 나도 접수 번호가 겹치지 않고, 같은 답은 같은 카드 · 같은 보기로만 간다(서버의 「확정
// 하나」는 서비스 시험 TestGateSameConversationTwoRowsChooseOnce).
func TestGateG2ConcurrentResumedPrompts(t *testing.T) {
	g := newGateRig(t)
	var cmds []*exec.Cmd
	for range 2 {
		cmd, _ := g.hookCmd("user-prompt", chatCC, map[string]any{"hook_event_name": "UserPromptSubmit", "prompt": "q1 A안"})
		cmds = append(cmds, cmd)
	}
	for _, c := range cmds {
		if err := c.Start(); err != nil {
			t.Fatal(err)
		}
	}
	for _, c := range cmds {
		_ = c.Wait()
	}
	g.quiet()
	seqs, _ := turnSeqsIn(g.ccDir())
	if len(seqs) != 2 || seqs[0] == seqs[1] {
		t.Fatalf("동시 접수 = %v - 서로 다른 둘이어야 한다", seqs)
	}
	acts := g.acts("")
	keys := map[any]bool{}
	for _, a := range acts {
		keys[a["_key"]] = true
		if a["choice"] != chatOptions[0] || a["_path"] != "/api/v1/items/q1/act" {
			t.Fatalf("동시 답 /act = %v", a)
		}
	}
	if len(acts) < 1 || len(acts) > 2 || len(keys) != len(acts) {
		t.Fatalf("동시 답 /act %d 번 · 키 %d 개", len(acts), len(keys))
	}
}

// G2: 후보 A 를 확인 줄로 내놓은 뒤 카드의 지금 후보가 B 로 덮였으면 A 의 「예」는 확정하지 않는다 - 스냅숏이 B 를 말하면 승격 0, 스냅숏이
// 아직 A 인데 서버가 candidate_stale 로 거절하면 낡음으로 닫는다. 「예」가 Stop 자식의 카드 연결 **전에** 와도(미룬 판정 - 연결 뒤 정산)
// 같다.
func TestGateG2OverwrittenCandidateIsNotPromoted(t *testing.T) {
	for _, c := range []struct{ snapshotSaysB, beforeLink bool }{{true, false}, {false, false}, {true, true}, {false, true}} {
		g := newGateRig(t)
		out := g.ups(chatCC, "A안으로 해")
		tokA, lineA := tokenIn(t, out), confirmLineIn(t, out)
		g.quiet()
		cur := tokA
		if c.snapshotSaysB {
			cur = "c0000beef"
		} else {
			g.actQueue, g.actCode = []int{http.StatusConflict}, "candidate_stale"
		}
		g.setOpen(`[` + withCandidate(askCardJSON("q1"), cur) + `]`)
		if c.beforeLink {
			g.hold("GET /healthz") // Stop 자식이 연결 전에 선다 - 그 사이 「예」
		}
		g.stopHook(chatCC, lineA+"\n적어 두겠다.")
		if c.beforeLink {
			g.waitHit("GET /healthz")
			g.ups(chatCC, "예")
			g.mustWait()
			g.release("GET /healthz")
		} else {
			g.quiet() // 응답이 카드 id 를 담아 Stop 자식이 제시 기록을 채운다 - 그 뒤의 「예」다
			g.ups(chatCC, "예")
		}
		g.quiet()
		chosen := g.acts("choose")
		switch {
		case c.snapshotSaysB && len(chosen) != 0:
			t.Fatalf("%+v: 덮인 후보의 「예」가 고르기를 보냈다: %v", c, chosen)
		case !c.snapshotSaysB && (len(chosen) != 1 || chosen[0]["candidate"] != tokA || g.lastSettled().Result != settledStale):
			t.Fatalf("%+v: 낡은 후보 고르기 %v · 정산 %+v - 한 번 보내고 stale 로 닫아야 한다", c, chosen, g.lastSettled())
		}
	}
}

// mustWait 는 이 대화의 마지막 접수가 카드 연결을 기다리는 미룬 판정(보강 Wait)인지 단정한다 - 관문이 기다림 갈래를 실제로 지나는지.
func (g *gateRig) mustWait() {
	g.t.Helper()
	seqs, _ := turnSeqsIn(g.ccDir())
	var en turnEnrich
	if len(seqs) > 0 {
		b, _ := os.ReadFile(filepath.Join(g.ccDir(), seqs[len(seqs)-1]+".asks.json"))
		_ = json.Unmarshal(b, &en)
	}
	if en.Wait == "" {
		g.t.Fatalf("마지막 접수가 미룬 판정이 아니다: %+v", en)
	}
}

// 막음 7 관문: Stop 이 결정 꼴 카드를 열 일을 자식에게 넘기고, 그 자식이 카드를 열기 **전에** 사람이 「추천대로」를 치면 그 답은 미정산으로
// 기다렸다가 카드가 열려 제시 기록에 이어진 뒤 그 카드에 적힌다(written) - 실제 훅 바이너리 · 분리 자식으로. 「추천대로」의 접수 보강
// 스냅숏에는 카드가 없다(물음은 자식을 풀기 직전에야 실린다) - 미룬 판정이 연결 뒤 물음을 다시 읽어야만(resolveWait) 적힌다.
func TestGateAnswerBeforeTheCardOpensIsWrittenAfterTheLink(t *testing.T) {
	g := newGateRig(t)
	g.setOpen(`[]`)
	g.ups(chatCC, "골라 줘")
	g.quiet()
	askID := chatAskID(chatCC, stopAskGround)
	g.hold("GET /healthz")
	g.stopHook(chatCC, stopDecisionText)
	g.waitHit("GET /healthz")
	g.ups(chatCC, "추천대로")
	g.mustWait()
	if n := g.count("POST", "/items/card"); n != 0 {
		t.Fatalf("「추천대로」 전에 카드가 열렸다(%d) - 연결 전 답이 아니다", n)
	}
	g.setOpen(`[` + askCardOf(askID, decisionOf(t, stopDecisionText)) + `]`)
	g.release("GET /healthz")
	g.quiet()
	acts := g.acts("")
	if len(acts) != 1 || acts[0]["action"] != "choose" || acts[0]["_path"] != "/api/v1/items/"+askID+"/act" || g.lastSettled().Result != settledWritten {
		t.Fatalf("연결 뒤 /act %v · 정산 %+v - 연 카드에 고르기 한 번 · written 이어야 한다", acts, g.lastSettled())
	}
}

// ── G3 ──

// G3: 보드 답은 출력 시도 · 계정 알림 확인과 무관하게 수령 전까지 다음 UPS 가 다시 싣는다 - 출력 직후 정산 자식이 SIGKILL 로 죽어도.
func TestGateG3DeliveryIsReinjectedUntilReceived(t *testing.T) {
	g := newGateRig(t)
	g.deliveries = `[{"id":"0123456789ab","project":"testproj","item":"q9","title":"t","choice":"예","state":"pending","chosen_at":"2026-01-01T00:00:00Z","closes":true}]`
	g.hold("GET /healthz")
	if out := g.ups(chatCC, "고마워"); !strings.Contains(out, "#d0123456789ab") {
		t.Fatalf("첫 UPS 에 보드 답이 없다: %q", out)
	}
	child := g.childPid("--seq")
	g.waitHit("GET /healthz")
	g.kill(child)
	g.release("GET /healthz")
	g.quiet()
	if n := g.count("POST", "/emitted"); n != 0 {
		t.Fatalf("죽은 자식이 출력 시도를 %d 번 보고했다", n)
	}
	// 계정 알림을 사람이 확인해도 전달 줄은 그대로다(서버 - TestBoardChoiceDeliversToTheAskerApartFromTheAccountAck). 다음 UPS 가 또 싣는다.
	g.deliveries = strings.Replace(g.deliveries, `"pending"`, `"emitted"`, 1)
	if out := g.ups(chatCC, "응"); !strings.Contains(out, "#d0123456789ab") {
		t.Fatalf("다음 UPS 가 보드 답을 다시 안 실었다: %q", out)
	}
	g.quiet()
	if n := g.count("POST", "/emitted"); n < 1 {
		t.Fatal("다음 자식이 출력 시도를 보고하지 않았다")
	}
}

// G3: 수령 보고가 서버에 닿은 직후 Stop 자식이 SIGKILL 로 죽으면 다음 Stop 자식이 같은 멱등 키로 다시 보낸다(유실 0 · 두 번 적힘 0 -
// 수령 + 묻기 카드 닫기 한 Tx 는 서비스 시험 TestDeliveryReceiptClosesAnAskCardInOneTx).
func TestGateG3ReceiptSurvivesAKilledChild(t *testing.T) {
	g := newGateRig(t)
	g.transcript = filepath.Join(t.TempDir(), "t.jsonl")
	if err := os.WriteFile(g.transcript, []byte(`{"type":"user"}`+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	g.deliveries = `[{"id":"0123456789ab","project":"testproj","item":"chat-ask-000000000001","title":"t","choice":"예","state":"pending","chosen_at":"2026-01-01T00:00:00Z","closes":true}]`
	g.ups(chatCC, "고마워")
	g.quiet()
	f, _ := os.OpenFile(g.transcript, os.O_APPEND|os.O_WRONLY, 0o600)
	_, _ = f.WriteString(`{"attachment":{"type":"hook_additional_context","content":["[fd 보드 답 #d0123456789ab] x"]}}` + "\n")
	f.Close()
	g.hold("POST /received")
	g.stopHook(chatCC, "확인했다.")
	child := g.childPid("--stop")
	g.waitHit("POST /received")
	g.kill(child)
	g.release("POST /received")
	g.quiet()
	first := g.last("POST", "/received")
	if g.count("POST", "/received") != 1 || len(g.files(".emit")) != 1 {
		t.Fatalf("수령 %d 번 · 출력 시도 기록 %v", g.count("POST", "/received"), g.files(".emit"))
	}
	g.stopHook(chatCC, "확인했다.")
	g.quiet()
	if n := g.count("POST", "/received"); n != 2 || g.last("POST", "/received").key != first.key || first.key == "" {
		t.Fatalf("다시 보낸 수령 %d 번 · 키 %q vs %q - 같은 키로 한 번 더여야 한다", n, g.last("POST", "/received").key, first.key)
	}
	if got := g.files(".emit"); len(got) != 0 {
		t.Fatalf("수령 뒤 출력 시도 기록이 남았다: %v", got)
	}
}

// ── FA · FB ──

// FA: 이틀 묵은 결정 카드가 열린 채로 모델이 카드 없는 예/아니오 질문을 내고 소유자가 「추천대로」 - 그 카드에 고름 0, 정산 none, 예/아니오
// 표지는 지워진다.
func TestGateFAStaleCardIsNotTheAnswer(t *testing.T) {
	g := newGateRig(t)
	g.ups(chatCC, "진행 상황 알려 줘")
	g.stopHook(chatCC, "고쳤다. 진행할까요?")
	g.quiet()
	if _, ok := g.mark(); !ok {
		t.Fatal("예/아니오 질문 표지가 없다")
	}
	g.ups(chatCC, "추천대로")
	g.quiet()
	if acts := g.acts(""); len(acts) != 0 {
		t.Fatalf("묵은 카드에 쓰기: %v", acts)
	}
	if s := g.lastSettled(); s.Result != settledNone {
		t.Fatalf("정산 %+v - none 이어야 한다", s)
	}
	if _, ok := g.mark(); ok {
		t.Fatal("사람 프롬프트 뒤에도 질문 표지가 남았다")
	}
}

// FB: 메아리 후보가 선 뒤 모델이 확인 줄을 안 보이고 「푸시할까요?」로 끝냈는데 소유자 「응」 - 승격 0, 예/아니오 표지만 지워진다. 승격의
// 두 겹(확인 줄 토큰이 응답에 글자 그대로 · 응답에 다른 질문 없음)을 한 겹씩 뺀 응답도 승격 0 이고, 두 겹이 다 서면 승격한다(대조군).
func TestGateFBUnshownConfirmLineIsNotPromoted(t *testing.T) {
	for _, c := range []struct {
		name, reply string
		shown, ask  bool
		promote     bool
	}{
		{"FB 원래 꼴(토큰 없음 · 질문 있음)", "끝났다. 푸시할까요?", false, true, false},
		{"토큰만 빠짐", "끝났다.", false, false, false},
		{"질문만 있음", "TOKEN 대로 적어 두겠다.\n\n끝났다. 푸시할까요?", true, true, false},
		{"질문이 확인 줄 표지와 한 줄", "TOKEN 대로 적어 두겠다. 푸시할까요?", true, true, false},
		{"대조군(토큰 있음 · 질문 없음)", "TOKEN 대로 적어 두겠다.", true, false, true},
	} {
		t.Run(c.name, func(t *testing.T) {
			g := newGateRig(t)
			out := g.ups(chatCC, "결정 기록: q1 = "+chatOptions[1])
			tok, line := tokenIn(t, out), confirmLineIn(t, out)
			g.quiet()
			if cand := g.acts("candidate"); len(cand) != 1 || cand[0]["candidate"] != tok {
				t.Fatalf("메아리 후보 쓰기 %v", cand)
			}
			g.setOpen(`[` + withCandidate(askCardJSON("q1"), tok) + `]`)
			g.stopHook(chatCC, strings.ReplaceAll(c.reply, "TOKEN", line)) // 확인 줄은 낸 글 그대로 보인다
			g.quiet()
			if p := g.presented(); slices.Contains(p.Tokens, tok) != c.shown || (p.OtherAsk != judge.ShapeNone) != c.ask {
				t.Fatalf("제시 기록 %+v - 토큰 %v · 다른 질문 %v 여야 한다", p, c.shown, c.ask)
			}
			g.ups(chatCC, "응")
			g.quiet()
			if chosen := g.acts("choose"); (len(chosen) == 1 && chosen[0]["candidate"] == tok) != c.promote || len(chosen) > 1 {
				t.Fatalf("승격 %v - %v 여야 한다", chosen, c.promote)
			}
			if _, ok := g.mark(); ok {
				t.Fatal("「응」 뒤에도 질문 표지가 남았다")
			}
		})
	}
}

// ── 2판 합격선 ──

// 같은 보기 이름의 두 물음 · 조건부 답 · 작업자 인용문은 확정하지 않는다(고르기 0). 사람 손 아니오(작업자) 세션은 접수조차 안 한다.
func TestGateNoFalseChooseOnAmbiguousAnswers(t *testing.T) {
	for _, c := range []struct{ name, open, prompt string }{
		{"같은 보기 이름 두 물음", `[` + askCardJSON("q1") + `,` + askCardJSON("q2") + `]`, "A안"},
		{"조건부 답", `[` + askCardJSON("q1") + `]`, "q1 A안으로 하되 출시는 내일"},
		{"작업자 인용문", `[` + askCardJSON("q1") + `]`, "작업자 보고에 「q1 A안 으로 정했다」 라고 적혀 있었다"},
	} {
		t.Run(c.name, func(t *testing.T) {
			g := newGateRig(t)
			g.setOpen(c.open)
			g.ups(chatCC, "어떻게 할까")
			g.stopHook(chatCC, "q1 · q2 를 골라 주세요.")
			g.ups(chatCC, c.prompt)
			g.quiet()
			if chosen := g.acts("choose"); len(chosen) != 0 {
				t.Fatalf("%q 가 확정됐다: %v", c.prompt, chosen)
			}
		})
	}
	t.Run("작업자 세션", func(t *testing.T) {
		g := newGateRig(t)
		g.attended = "0"
		g.runHook("user-prompt", chatCC, map[string]any{"hook_event_name": "UserPromptSubmit", "prompt": "q1 A안"},
			"CLAUDE_CODE_ENTRYPOINT=sdk-cli", "FD_HUMAN_DRIVEN="+humanDrivenLegacy)
		g.quiet()
		if got := g.files(".in.json"); len(got) != 0 || len(g.acts("")) != 0 {
			t.Fatalf("작업자 세션이 접수 %v · /act %d", got, len(g.acts("")))
		}
	})
}

// ── Stop 자식 SIGKILL ──

// Stop 자식이 결정 꼴 카드를 열기 전에 SIGKILL 로 죽으면 남은 일 파일(s-)을 다음 Stop 의 자식이 이어 카드를 한 번 연다.
func TestGateStopChildKilledIsResumedByTheNextStop(t *testing.T) {
	g := newGateRig(t)
	g.ups(chatCC, "골라 줘")
	g.quiet()
	g.hold("GET /healthz")
	g.stopHook(chatCC, stopDecisionText)
	child := g.childPid("--stop")
	g.waitHit("GET /healthz")
	g.kill(child)
	g.release("GET /healthz")
	g.quiet()
	if n := g.count("POST", "/items/card"); n != 0 || len(filesWithPrefix(g.chatRig, stopJobPrefix)) != 1 {
		t.Fatalf("죽은 자식 뒤 카드 %d 번 · 일 파일 %v", n, filesWithPrefix(g.chatRig, stopJobPrefix))
	}
	g.stopHook(chatCC, "알겠다.")
	g.quiet()
	if n := g.count("POST", "/items/card"); n != 1 {
		t.Fatalf("다음 Stop 뒤 카드 열기 %d 번 - 한 번이어야 한다", n)
	}
	if got := filesWithPrefix(g.chatRig, stopJobPrefix); len(got) != 0 {
		t.Fatalf("이어 끝낸 일 파일이 남았다: %v", got)
	}
}

// ── 시험 프로세스 안: 보강 없는 기록의 귀속 · 나이 · 잠금 ──

// bareRecord 는 보강 없는 접수 하나를 age 전 시각으로 만든다(UPS 가 접수 뒤 죽은 꼴) - 정산 색인에도 올린다.
func (r *chatRig) bareRecord(text string, age time.Duration) string {
	r.t.Helper()
	d, err := turnDir(r.state, agentTestServer, chatCC)
	if err != nil {
		r.t.Fatal(err)
	}
	defer d.close()
	rec := newIntake(text, chatCC, agentTestServer, time.Now().Add(-age), judge.OriginHuman, judge.HumanYes, "")
	rec.Window, rec.Endpoint = testTurnWindow, r.endpoint() // UPS 가 받은 창 · 서버 지문(접수는 둘을 적는다)
	seq, err := writeIntake(d, rec)
	if err != nil {
		r.t.Fatal(err)
	}
	if err := openIndexAdd(r.state, agentTestServer, chatCC, seq); err != nil {
		r.t.Fatal(err)
	}
	return seq
}

// youngAge 는 이 시험 동안 훑기 나이를 0 으로 둔다(시험 프로세스 안 - 방금 만든 기록도 밀린 기록이다).
func youngAge(t *testing.T) {
	prev := sweepAge
	sweepAge = 0
	t.Cleanup(func() { sweepAge = prev })
}

// sweepHere 는 기기 훑기(`--sweep`)를 시험 프로세스 안에서 한 번 돈다.
func (r *chatRig) sweepHere() {
	var out, errb bytes.Buffer
	run([]string{"hook", "settle", "--background", "--server", agentTestServer, "--sweep"}, envOf(r.env()), strings.NewReader(""), &out, &errb)
}

func settledFor(r *chatRig, seq string) turnSettled {
	var s turnSettled
	b, _ := os.ReadFile(filepath.Join(r.ccDir(), seq+".settled.json"))
	_ = json.Unmarshal(b, &s)
	return s
}

// 보강 없는 기록: 원문이 앞 스냅숏의 카드 id 를 지목하고 그 차례가 그대로면 그 카드로 정산한다(늦은 보강 + /act 한 번). 지목한 카드의 차례가
// 그 뒤 바뀌었으면 · id 없이 보기 이름만이면 「연결할 카드 미확인」, 답 꼴이 아닌 글은 표지 없이 none 이다.
func TestBareRecordAttribution(t *testing.T) {
	cases := []struct {
		name, prompt, nowOpen string
		want, why             string
		acts                  int
	}{
		{"id 지목 · 차례 그대로", "q1 A안", askCardJSON("q1"), settledWritten, "", 1},
		{"id 지목 · 차례가 그 뒤 열림", "q1 A안", strings.Replace(askCardJSON("q1"), `"asked_turn":10`, `"asked_turn":12`, 1), settledUnlinked, unlinkedTurn, 0},
		{"id 없이 보기 이름", "A안으로 해", askCardJSON("q1"), settledUnlinked, unlinkedNoCard, 0},
		{"답 꼴 아님", "고마워 수고했어", askCardJSON("q1"), settledNone, "bare_none", 0},
		{"id 지목했지만 답 아님", "q1 설명을 더 해 줘?", askCardJSON("q1"), settledNone, "bare_named", 0},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			r := newChatRig(t)
			youngAge(t)
			r.prompt("어떻게 할까") // 앞 보강 스냅숏(q1 · 차례 10) - none 으로 닫힌다
			seq := r.bareRecord(c.prompt, 0)
			r.setOpen(`[` + c.nowOpen + `]`)
			r.sweepHere()
			s := settledFor(r, seq)
			if s.Result != c.want || (c.why != "" && s.Why != c.why) || r.count("POST", "/act") != c.acts {
				t.Fatalf("정산 %+v · /act %d - %s(%s) · %d 여야 한다", s, r.count("POST", "/act"), c.want, c.why, c.acts)
			}
			marks := filesWithPrefix(r, unlinkedPrefix)
			if (c.want == settledUnlinked) != (len(marks) == 1) {
				t.Fatalf("미연결 표지 %v", marks)
			}
			if c.acts == 1 {
				var en turnEnrich
				b, _ := os.ReadFile(filepath.Join(r.ccDir(), seq+".asks.json"))
				if json.Unmarshal(b, &en) != nil || en.Late != enrichLateByID || en.Session != "S1" {
					t.Fatalf("늦은 보강 = %s", b)
				}
			}
		})
	}
}

// 늦은 보강은 다음 보강 없는 기록의 「접수 전」 근거가 아니다(접수 뒤에 읽은 물음이다): 앞 기록이 늦은 보강으로 이어진 뒤 사람 프롬프트의
// 보강이 없으면, 다음 보강 없는 기록은 같은 id 를 지목해도 쓰지 않는다.
func TestLateEnrichIsNotPriorProof(t *testing.T) {
	r := newChatRig(t)
	youngAge(t)
	r.prompt("어떻게 할까")
	r.bareRecord("q1 A안", 0)
	r.sweepHere()
	if n := r.count("POST", "/act"); n != 1 {
		t.Fatalf("앞 기록이 이어지지 않았다: /act %d", n)
	}
	if err := os.Remove(filepath.Join(r.ccDir(), mustFirstSeq(t, r)+".asks.json")); err != nil {
		t.Fatal(err)
	}
	second := r.bareRecord("q1 B안", 0)
	r.sweepHere()
	if s := settledFor(r, second); s.Result == settledWritten || r.count("POST", "/act") != 1 {
		t.Fatalf("늦은 보강을 근거로 이었다: %+v · /act %d", s, r.count("POST", "/act"))
	}
}

// mustFirstSeq 는 이 대화의 첫 접수 번호다.
func mustFirstSeq(t *testing.T, r *chatRig) string {
	t.Helper()
	seqs, _ := turnSeqsIn(r.ccDir())
	if len(seqs) == 0 {
		t.Fatal("접수가 없다")
	}
	return seqs[0]
}

// 훑기는 접수 뒤 sweepAge 안의 기록을 안 집는다(보강 있든 없든) - Stop 자식의 정산도 어린 보강 없는 기록은 그대로 둔다.
func TestSweepLeavesYoungRecords(t *testing.T) {
	r := newChatRig(t)
	r.prompt("어떻게 할까")
	bare := r.bareRecord("q1 A안", time.Second)
	r.prompt("q1 B안") // 보강 있고 동작 있음 - 색인에 남는다(자식은 띄우지 않았다)
	r.sweepHere()
	if r.count("POST", "/act") != 0 || settledFor(r, bare).Result != "" {
		t.Fatalf("어린 기록을 집었다: /act %d · %+v", r.count("POST", "/act"), settledFor(r, bare))
	}
	// Stop 자식은 이 대화의 남은 기록을 다 돈다 - 보강 있는 「q1 B안」만 쓰고 어린 보강 없는 기록은 그대로 둔다.
	r.stop("알겠다.", stopTurnNormal)
	r.runChild(r.lastStopChild())
	if n := r.count("POST", "/act"); n != 1 || settledFor(r, bare).Result != "" {
		t.Fatalf("Stop 자식 뒤 /act %d · 보강 없는 기록 %+v - 「q1 B안」 하나만, 어린 기록은 미정산이어야 한다", n, settledFor(r, bare))
	}
}

// 두 정산자가 같은 기록을 동시에 집어도 한 정산자만 쓴다(잠금): 첫 정산자가 카드를 읽는 동안 붙잡혀 있어도 둘째는 /act 를 안 보낸다.
func TestSweepLockLetsOneSettlerWrite(t *testing.T) {
	r := newChatRig(t)
	r.gates, r.gateHit = map[string]chan struct{}{}, make(chan string, 4)
	r.prompt("q1 A안")
	r.mu.Lock()
	r.gates["GET /items/q1"] = make(chan struct{})
	r.mu.Unlock()
	var wg sync.WaitGroup
	wg.Add(1)
	go func() { defer wg.Done(); r.settleLast() }()
	<-r.gateHit
	r.settleLast() // 둘째 정산자 - 잠금에 막혀 그냥 끝난다
	if n := r.count("POST", "/act"); n != 0 {
		t.Fatalf("둘째 정산자가 /act 를 %d 번 보냈다", n)
	}
	r.mu.Lock()
	close(r.gates["GET /items/q1"])
	delete(r.gates, "GET /items/q1")
	r.mu.Unlock()
	wg.Wait()
	if n := r.count("POST", "/act"); n != 1 {
		t.Fatalf("/act %d 번 - 한 번이어야 한다", n)
	}
}

// 잠금을 쥔 프로세스가 없어졌으면(SIGKILL 로 죽은 정산자) turnLockStale 을 기다리지 않고 걷는다. 살아 있는 프로세스의 새 잠금은 안 걷는다.
func TestLockFromADeadSettlerIsTaken(t *testing.T) {
	dead := exec.Command("true")
	if err := dead.Run(); err != nil {
		t.Skip("true 를 못 돌렸다")
	}
	for _, c := range []struct {
		pid  int
		take bool
	}{{dead.Process.Pid, true}, {1, false}} {
		d, err := openPrivDir(t.TempDir(), "x")
		if err != nil {
			t.Fatal(err)
		}
		if err := d.writeExclusive("s.lock", []byte(fmt.Sprintf("feedface %d %s\n", c.pid, time.Now().UTC().Format(time.RFC3339Nano)))); err != nil {
			t.Fatal(err)
		}
		release, ok := lockTurn(d, "s", time.Now())
		if ok != c.take {
			t.Fatalf("pid %d 의 새 잠금을 걷었나 = %v, %v 여야 한다", c.pid, ok, c.take)
		}
		if ok {
			release()
		}
		d.close()
	}
}

// 7일 넘은 미정산 기록은 훑기가 「연결할 카드 미확인」 표지 뒤 지우고 색인에서 뺀다(물음의 답 꼴인 사람 출처만 표지 - 앞 스냅숏의 물음에
// 맞는 답이다. 답 꼴이 아닌 글은 TestBareNonAnswerIsNotUnlinkedEvenAfterAPresentation).
func TestSweepExpiresOldRecordsWithAnUnlinkedMark(t *testing.T) {
	r := newChatRig(t)
	prior := time.Now().Add(-turnKeepAge - 2*time.Hour)
	r.writePrior(prior, prior, askCardJSON("q1"))
	seq := r.bareRecord("A안으로 해", turnKeepAge+time.Hour)
	r.sweepHere()
	if _, err := os.Stat(filepath.Join(r.ccDir(), seq+".in.json")); err == nil {
		t.Fatal("7일 넘은 기록이 남았다")
	}
	marks := filesWithPrefix(r, unlinkedPrefix)
	var m unlinkedMark
	if len(marks) == 1 {
		b, _ := os.ReadFile(filepath.Join(r.ccDir(), marks[0]))
		_ = json.Unmarshal(b, &m)
	}
	if m.Why != unlinkedExpired || m.Seq != seq || r.count("POST", "/act") != 0 {
		t.Fatalf("만료 표지 %v (%+v)", marks, m)
	}
	root, _ := turnRoot(r.state, agentTestServer)
	defer root.close()
	if ix := readOpenIndex(root); len(ix) != 0 {
		t.Fatalf("만료 뒤 색인 %v", ix)
	}
}

// 7일 넘은 미정산을 대화 폴더 가지치기가 닫을 때도 앞 보강(근거)을 먼저 걷지 않는다: 같은 가지치기에서 둘 다 7일을 넘었어도(만료 판정이
// 정산된 기록 걷기보다 먼저), 앞 보강만 먼저 7일을 넘은 앞 가지치기에서도(미정산 기록의 근거는 그 기록이 닫힐 때까지 남는다) 표지가 선다.
func TestPruneKeepsThePriorOfAnOpenRecordUntilItExpires(t *testing.T) {
	for _, staged := range []bool{false, true} {
		r := newChatRig(t)
		now := time.Now()
		prior := now.Add(-turnKeepAge - 2*time.Hour)
		r.writePrior(prior, prior, askCardJSON("q1"))
		age := turnKeepAge + time.Hour
		if staged {
			age = turnKeepAge - time.Hour
		}
		seq := r.bareRecord("A안으로 해", age)
		d, err := turnDir(r.state, agentTestServer, chatCC)
		if err != nil {
			t.Fatal(err)
		}
		pruneConv(d, now)
		if staged {
			pruneConv(d, now.Add(2*time.Hour))
		}
		d.close()
		marks := filesWithPrefix(r, unlinkedPrefix)
		var m unlinkedMark
		if len(marks) == 1 {
			b, _ := os.ReadFile(filepath.Join(r.ccDir(), marks[0]))
			_ = json.Unmarshal(b, &m)
		}
		if _, err := os.Stat(filepath.Join(r.ccDir(), seq+".in.json")); err == nil || m.Why != unlinkedExpired || m.Seq != seq {
			t.Fatalf("나눠 넘음 %v: 기록 남음 %v · 표지 %v (%+v) - 표지 뒤 지워야 한다", staged, err == nil, marks, m)
		}
	}
}

// SessionStart 는 정산 색인에 밀린 줄이 있을 때만 훑기 자식(`--sweep`, 대화 인자 없음 - cc 무관)을 띄운다. 사람 출처 접수는 색인에 올라가고
// 로컬로 정산되면 빠진다.
func TestSessionStartSpawnsTheSweepOnlyWhenDue(t *testing.T) {
	r := newChatRig(t)
	start := func() [][]string {
		prev := settleSpawn
		var got [][]string
		settleSpawn = func(args []string, dir string) error { got = append(got, args); return nil }
		defer func() { settleSpawn = prev }()
		payload, _ := json.Marshal(map[string]string{"session_id": gateOtherCC, "cwd": r.cwd, "hook_event_name": "SessionStart", "source": "startup"})
		var out, errb bytes.Buffer
		run([]string{"hook", "session-start", "--harness", "claude"}, envOf(r.env()), bytes.NewReader(payload), &out, &errb)
		return got
	}
	r.prompt("고마워") // none - 색인에서 빠진다
	root, _ := turnRoot(r.state, agentTestServer)
	if ix := readOpenIndex(root); len(ix) != 0 {
		t.Fatalf("로컬로 정산된 접수가 색인에 남았다: %v", ix)
	}
	root.close()
	if got := start(); len(got) != 0 {
		t.Fatalf("밀린 기록이 없는데 훑기 자식 %v", got)
	}
	r.bareRecord("A안으로 해", time.Minute)
	got := start()
	if len(got) != 1 || !slices.Contains(got[0], "--sweep") || slices.Contains(got[0], "--cc") || !settleArgsOK("", "", "", "", true) {
		t.Fatalf("훑기 자식 = %v - --sweep 하나, 대화 인자 없이", got)
	}
}
