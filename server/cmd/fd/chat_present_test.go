//go:build unix

package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/kweiza/flightdeck/internal/board"
	"github.com/kweiza/flightdeck/internal/judge"
	"github.com/kweiza/flightdeck/internal/service"
)

// 채팅 답의 제시 · 승격 · 정산 순서: 제시 기록은 응답을 보여 준 창에 묶이고, 「예」 승격은 사람이 실제로 본 확인 줄에만 서고, 카드 연결 전에
// 온 답은 연결 뒤(또는 상한 뒤 카드 0 으로) 정산되고, 덮기는 대상마다이고, 보강 없는 답의 「접수 전」 근거는 받은 때로 재고, 카드 열기의
// 재생은 지금 카드와 맞댄다.

// useWindow 는 이 시험 동안 훅의 창을 w 로 둔다.
func useWindow(t *testing.T, w string) {
	prev := testTurnWindow
	testTurnWindow = w
	t.Cleanup(func() { testTurnWindow = prev })
}

// actsTo 는 받은 /act 본문 가운데 카드 item 에 간 것이다.
func (r *chatRig) actsTo(item string) []map[string]any {
	r.mu.Lock()
	defer r.mu.Unlock()
	var out []map[string]any
	for _, q := range r.reqs {
		if q.method != "POST" || q.path != "/api/v1/items/"+item+"/act" {
			continue
		}
		var b map[string]any
		_ = json.Unmarshal(q.body, &b)
		out = append(out, b)
	}
	return out
}

// lastSeq 는 이 대화의 마지막 접수 번호다.
func (r *chatRig) lastSeq() string {
	r.t.Helper()
	seqs, _ := turnSeqsIn(r.ccDir())
	if len(seqs) == 0 {
		r.t.Fatal("접수가 없다")
	}
	return seqs[len(seqs)-1]
}

// 막음: 같은 cc 를 재개한 두 창. 창 1 이 q1 을, 그 뒤 창 2 가 q2 를 내놓았을 때 창 1 에서 친 「A안으로 해」는 창 1 이 본 q1 의 답이다 - 마지막
// 제시 기록(창 2 의 q2)에 쓰이지 않는다.
func TestTwoWindowsReadTheirOwnPresentation(t *testing.T) {
	useWindow(t, "w-one")
	r := newChatRig(t)
	r.setOpen(`[` + askCardJSON("q1") + `,` + askCardJSON("q2") + `]`)
	r.prompt("뭐가 남았지")
	r.stop("q1 이 남았다.", stopTurnNormal)
	r.runChild(r.lastStopChild())
	testTurnWindow = "w-two"
	r.prompt("다른 건")
	r.stop("q2 가 남았다.", stopTurnNormal)
	r.runChild(r.lastStopChild())
	testTurnWindow = "w-one"
	r.prompt("A안으로 해")
	r.settleLast()
	q1, q2 := r.actsTo("q1"), r.actsTo("q2")
	if len(q2) != 0 || len(q1) != 1 || q1[0]["action"] != "choose" || q1[0]["interp"] != "exact" {
		t.Fatalf("창 1 의 답: q1 %v · q2 %v - q1 에 고르기 한 번이어야 한다", q1, q2)
	}
}

// 창을 못 가리면(하네스를 못 잼 · 시작 시각을 못 읽음) 일반 지시어는 확정하지 않는다(후보까지). 자기 식별 지시어(카드 id)는 그대로 확정한다.
func TestUnknownWindowDoesNotSettleGeneralDirectives(t *testing.T) {
	useWindow(t, "")
	for _, c := range []struct{ prompt, action string }{{"A안으로 해", board.ActCandidate}, {"q1 A안", board.ActChoose}} {
		r := newChatRig(t)
		r.prompt("뭐가 남았지")
		r.stop("q1 이 남았다.", stopTurnNormal)
		r.runChild(r.lastStopChild())
		r.prompt(c.prompt)
		r.settleLast()
		if acts := r.actsTo("q1"); len(acts) != 1 || acts[0]["action"] != c.action {
			t.Fatalf("창 모름 %q: /act %v - %s 한 번이어야 한다", c.prompt, acts, c.action)
		}
	}
}

// 창 식별자는 조상 사슬로 검증한 하네스(CLAUDE_PID)와 그 시작 시각이다: 같은 하네스면 훅마다 같고, 하네스가 없거나 조상이 아니면 빈 글이다.
func TestTurnWindowIsTheVerifiedHarness(t *testing.T) {
	appWith := func(pid string) *App {
		env := map[string]string{"HOME": t.TempDir(), "FD_STATE_DIR": t.TempDir()}
		if pid != "" {
			env["CLAUDE_PID"] = pid
		}
		return newApp(envOf(env), slog.New(slog.NewTextHandler(io.Discard, nil)), t.TempDir(), strings.NewReader(""))
	}
	parent := strconv.Itoa(os.Getppid())
	w1, w2 := realTurnWindowOf(appWith(parent)), realTurnWindowOf(appWith(parent))
	if supported := runtime.GOOS == "darwin" || runtime.GOOS == "linux"; supported && (w1 == "" || w1 != w2) {
		t.Fatalf("같은 하네스의 창 = %q · %q - 같은 빈 아닌 값이어야 한다", w1, w2)
	}
	if w := realTurnWindowOf(appWith("")); w != "" {
		t.Fatalf("CLAUDE_PID 없음 → 창 %q", w)
	}
	if w := realTurnWindowOf(appWith(strconv.Itoa(os.Getpid()))); w != "" { // 자기 자신은 조상이 아니다
		t.Fatalf("조상 아닌 pid → 창 %q", w)
	}
}

// 막음: 「예」 승격은 사람이 본 확인 줄에만 선다. 응답이 확인 줄 토큰을 옮겨 적되 보기를 다르게 썼으면(실제 후보는 A, 응답은 B) 그 「예」는
// 확정하지 않는다. 낸 글 그대로 보였으면 승격한다(대조군).
func TestConfirmTokenMovedToAnotherChoiceIsNotPromoted(t *testing.T) {
	for _, moved := range []bool{true, false} {
		r := newChatRig(t)
		r.prompt("A안으로 해")
		var cf turnConfirm
		b, _ := os.ReadFile(filepath.Join(r.ccDir(), confirmName(testTurnWindow)))
		if json.Unmarshal(b, &cf) != nil || len(cf.Cands) != 1 || len(cf.Lines) != 1 {
			t.Fatalf("확인 줄 = %s", b)
		}
		tok, line := cf.Cands[0].Token, cf.Lines[0]
		if moved {
			line = strings.Replace(line, "'"+chatOptions[0]+"'", "'"+chatOptions[1]+"'", 1)
			if line == cf.Lines[0] {
				t.Fatalf("보기를 못 바꿨다: %q", line)
			}
		}
		r.setOpen(`[` + withCandidate(askCardJSON("q1"), tok) + `]`)
		r.stop(line, stopTurnNormal)
		r.runChild(r.lastStopChild())
		r.prompt("예")
		r.settleLast()
		var chosen []map[string]any
		for _, a := range r.actsTo("q1") {
			if a["action"] == "choose" {
				chosen = append(chosen, a)
			}
		}
		if promoted := len(chosen) == 1 && chosen[0]["candidate"] == tok && chosen[0]["choice"] == chatOptions[0]; promoted == moved || len(chosen) > 1 {
			t.Fatalf("옮겨 적음 %v: 고르기 %v", moved, chosen)
		}
	}
}

// 막음: Stop 자식이 결정 카드를 열기 전에 사람이 「추천대로」를 치면 그 답은 미정산으로 기다리다가, 카드가 열려 제시 기록에 연결된 뒤 그
// 카드로 정산된다(영구 none 이 아니다).
func TestAnswerBeforeTheCardOpensSettlesAfterTheLink(t *testing.T) {
	r := newChatRig(t)
	r.setOpen(`[]`)
	r.prompt("골라 줘")
	r.stop(stopDecisionText, stopTurnNormal)
	child := r.lastStopChild()
	r.prompt("추천대로")
	seq := r.lastSeq()
	r.settleLast() // UPS 자식 - 아직 연결 전이라 정산하지 않는다
	if _, err := os.Stat(filepath.Join(r.ccDir(), seq+".settled.json")); err == nil {
		t.Fatalf("카드 연결 전에 정산됐다: %+v", settledFor(r, seq))
	}
	askID := chatAskID(chatCC, stopAskGround)
	r.setOpen(`[` + askCardOf(askID, decisionOf(t, stopDecisionText)) + `]`)
	r.runChild(child) // 카드를 열고 제시 기록에 잇고, 이 대화의 남은 기록을 정산한다
	acts := r.actsTo(askID)
	if len(acts) != 1 || acts[0]["action"] != "choose" || acts[0]["interp"] != "exact" || settledFor(r, seq).Result != settledWritten {
		t.Fatalf("연결 뒤 /act %v · 정산 %+v - 그 카드에 고르기 한 번이어야 한다", acts, settledFor(r, seq))
	}
}

// holdTurnLock 은 기록 seq 의 잠금을 산 프로세스(이 시험)가 쥔 꼴로 둔다(다른 정산자가 쥐고 있는 순간). 푸는 함수를 돌려준다.
func (r *chatRig) holdTurnLock(seq string) func() {
	r.t.Helper()
	lock := filepath.Join(r.ccDir(), seq+".lock")
	if err := os.WriteFile(lock, []byte(fmt.Sprintf("deadbeefdeadbeef %d %s\n", os.Getpid(), time.Now().UTC().Format(time.RFC3339Nano))), 0o600); err != nil {
		r.t.Fatal(err)
	}
	return func() { _ = os.Remove(lock) }
}

// stubStopBusyWait 는 Stop 자식의 「잠깐 뒤 한 번 더」 기다림을 f 로 바꾼다(시험 끝에 되돌린다).
func stubStopBusyWait(t *testing.T, f func(context.Context) bool) {
	prev := stopBusyWait
	stopBusyWait = f
	t.Cleanup(func() { stopBusyWait = prev })
}

// 중요: 미룬 답이 기다리던 제시 기록은 그 답이 정산될 때까지 가지치기가 남긴다. Stop 자식이 연결을 끝낸 순간 그 기록을 다른 정산자가 쥐고
// 있어(잠깐 뒤 한 번 더도 놓침) 정산을 못 했고, 그 뒤 같은 창에 새 제시 기록이 서고 다음 프롬프트가 가지치기를 해도, 늦게 도는 정산자는
// 기다리던 제시 기록으로 판정해 그 카드에 적는다(none 이 아니다).
func TestWaitingAnswerKeepsItsPresentationThroughPrune(t *testing.T) {
	stubStopBusyWait(t, func(context.Context) bool { return true }) // 다시 봐도 여전히 잠겨 있다
	r := newChatRig(t)
	r.setOpen(`[]`)
	r.prompt("골라 줘")
	r.stop(stopDecisionText, stopTurnNormal)
	child := r.lastStopChild()
	r.prompt("추천대로")
	seq := r.lastSeq()
	upsChild := r.spawned[len(r.spawned)-1]
	unlock := r.holdTurnLock(seq)
	askID := chatAskID(chatCC, stopAskGround)
	r.setOpen(`[` + askCardOf(askID, decisionOf(t, stopDecisionText)) + `]`)
	r.runChild(child) // 연결 끝 - 이 기록은 잠겨 있어 못 정산
	unlock()
	if _, err := os.Stat(filepath.Join(r.ccDir(), seq+".settled.json")); err == nil {
		t.Fatalf("잠긴 기록이 정산됐다: %+v", settledFor(r, seq))
	}
	r.stop("알겠다. 추천대로 진행한다.", stopTurnNormal)
	r.prompt("고마워") // 가지치기
	r.runChild(upsChild)
	if acts := r.actsTo(askID); len(acts) != 1 || acts[0]["action"] != "choose" || settledFor(r, seq).Result != settledWritten {
		t.Fatalf("미룬 「추천대로」: /act %v · 정산 %+v · 제시 기록 %v - 기다리던 카드에 고르기 한 번이어야 한다", acts, settledFor(r, seq),
			filesWithPrefix(r, "p-"))
	}
}

// 중요: Stop 자식이 남은 기록을 정산할 때 잠금으로 건너뛴 기록은 잠깐 뒤 한 번 더 본다 - 그 사이 쥔 쪽이 놓았으면 이 자식이 정산한다(다음
// 훑기 · 다음 Stop 까지 밀리지 않는다).
func TestStopChildRetriesARecordItSkippedOnTheLock(t *testing.T) {
	var unlock func()
	waited := 0
	stubStopBusyWait(t, func(context.Context) bool { waited++; unlock(); return true }) // 기다리는 동안 쥔 쪽이 놓는다
	r := newChatRig(t)
	r.setOpen(`[]`)
	r.prompt("골라 줘")
	r.stop(stopDecisionText, stopTurnNormal)
	child := r.lastStopChild()
	r.prompt("추천대로")
	seq := r.lastSeq()
	unlock = r.holdTurnLock(seq)
	askID := chatAskID(chatCC, stopAskGround)
	r.setOpen(`[` + askCardOf(askID, decisionOf(t, stopDecisionText)) + `]`)
	r.runChild(child)
	if acts := r.actsTo(askID); waited != 1 || len(acts) != 1 || settledFor(r, seq).Result != settledWritten {
		t.Fatalf("기다림 %d 번 · /act %v · 정산 %+v - 한 번 기다린 뒤 그 카드에 적어야 한다", waited, acts, settledFor(r, seq))
	}
}

// 작음: 미룬 답의 판정이 물음을 못 읽어(결과 모름) 되풀이돼도 시도 상한을 탄다 - settleTriesMax 번 센 뒤 unknown(tries)으로 닫는다(끝없이
// 미정산으로 남지 않는다).
func TestWaitingAnswerUnreadableAsksCountsTries(t *testing.T) {
	stubStopBusyWait(t, func(context.Context) bool { return true })
	r := newChatRig(t)
	r.setOpen(`[]`)
	r.prompt("골라 줘")
	r.stop(stopDecisionText, stopTurnNormal)
	child := r.lastStopChild()
	r.prompt("추천대로")
	seq := r.lastSeq()
	upsChild := r.spawned[len(r.spawned)-1]
	unlock := r.holdTurnLock(seq)
	r.setOpen(`[` + askCardOf(chatAskID(chatCC, stopAskGround), decisionOf(t, stopDecisionText)) + `]`)
	r.runChild(child) // 연결 끝(이 기록은 잠겨 못 정산)
	unlock()
	r.mu.Lock()
	r.notices = "" // 이제 물음을 못 읽는다(503)
	r.mu.Unlock()
	for range settleTriesMax {
		r.runChild(upsChild)
	}
	if _, err := os.Stat(filepath.Join(r.ccDir(), seq+".settled.json")); err == nil {
		t.Fatalf("상한 전에 닫혔다: %+v", settledFor(r, seq))
	}
	r.runChild(upsChild)
	if got := settledFor(r, seq); got.Result != settledUnknown || got.Why != "tries" || r.count("POST", "/act") != 0 {
		t.Fatalf("시도 상한 뒤 정산 %+v · /act %d 번 - unknown(tries), 쓰기 0 이어야 한다", got, r.count("POST", "/act"))
	}
}

// 작음: 미룬 답이 후보로 정산되면(「응」 - 제시 카드 하나의 추천) 그 확인 줄이 같은 창의 다음 사람 프롬프트에 실리고, 응답이 그 줄을
// 보이면 「예」가 승격한다. 미룬 답의 UPS 는 확인 줄을 안 실었다 - 이 길이 없으면 후보는 보드에서만 확정된다.
func TestDeferredCandidateConfirmLineReachesTheNextPrompt(t *testing.T) {
	r := newChatRig(t)
	r.setOpen(`[]`)
	r.prompt("골라 줘")
	r.stop(stopDecisionText, stopTurnNormal)
	child := r.lastStopChild()
	if out := r.prompt("응"); strings.Contains(out, "[fd 확인 #") {
		t.Fatalf("미룬 답의 UPS 가 확인 줄을 실었다: %q", out)
	}
	askID := chatAskID(chatCC, stopAskGround)
	card := askCardOf(askID, decisionOf(t, stopDecisionText))
	r.setOpen(`[` + card + `]`)
	r.runChild(child) // 연결 → 미룬 「응」을 후보로 정산
	acts := r.actsTo(askID)
	if len(acts) != 1 || acts[0]["action"] != "candidate" {
		t.Fatalf("미룬 「응」 /act %v - 후보 한 번이어야 한다", acts)
	}
	tok, _ := acts[0]["candidate"].(string)
	r.stop("알겠다.", stopTurnNormal)
	out := r.prompt("로그 좀 보여 줘")
	line := confirmLineIn(t, out)
	if !strings.Contains(line, "#"+tok+"]") {
		t.Fatalf("다음 프롬프트의 확인 줄 %q - 후보 %s 의 줄이어야 한다", line, tok)
	}
	if left := filesWithPrefix(r, deferredConfirmPrefix); len(left) != 0 {
		t.Fatalf("내놓은 미룬 확인 줄 표지가 남았다: %v", left)
	}
	r.setOpen(`[` + withCandidate(card, tok) + `]`)
	r.stop(line, stopTurnNormal)
	r.runChild(r.lastStopChild())
	r.prompt("예")
	r.settleLast()
	var chosen []map[string]any
	for _, a := range r.actsTo(askID) {
		if a["action"] == "choose" {
			chosen = append(chosen, a)
		}
	}
	if len(chosen) != 1 || chosen[0]["candidate"] != tok {
		t.Fatalf("확인 줄을 보인 뒤 「예」의 고르기 %v - 후보 %s 로 한 번이어야 한다", chosen, tok)
	}
}

// 작음: 확인 줄은 창마다 하나다 - 같은 cc 를 재개한 다른 창의 새 후보가 이 창에 내놓은 줄을 덮지 않아, 이 창의 응답이 그 줄을 보인 뒤의
// 「예」가 승격한다.
func TestConfirmLinesAreKeptPerWindow(t *testing.T) {
	prev := testTurnWindow
	t.Cleanup(func() { testTurnWindow = prev })
	r := newChatRig(t)
	testTurnWindow = "w-test-1"
	line1 := confirmLineIn(t, r.prompt("A안으로 해"))
	testTurnWindow = "w-test-2"
	line2 := confirmLineIn(t, r.prompt("B안으로 해"))
	if line1 == line2 {
		t.Fatalf("두 창의 확인 줄이 같다: %q", line1)
	}
	testTurnWindow = "w-test-1"
	tok := tokenIn(t, line1)
	r.setOpen(`[` + withCandidate(askCardJSON("q1"), tok) + `]`)
	r.stop(line1, stopTurnNormal)
	r.runChild(r.lastStopChild())
	r.prompt("예")
	r.settleLast()
	var chosen []map[string]any
	for _, a := range r.actsTo("q1") {
		if a["action"] == "choose" {
			chosen = append(chosen, a)
		}
	}
	if len(chosen) != 1 || chosen[0]["candidate"] != tok || chosen[0]["choice"] != chatOptions[0] {
		t.Fatalf("창 1 의 「예」 고르기 %v - 창 1 후보 %s(A안)로 한 번이어야 한다", chosen, tok)
	}
}

// 기다림의 상한: 카드 연결이 끝나지 않은 채(Stop 자식이 죽음 · 카드 열기 거절) presentWaitMax 가 지나면 그 답은 카드 0 으로 정산된다 - 그
// 사이 열린 카드에 맞추지 않는다.
func TestWaitingAnswerSettlesWithNoCardsAfterTheBound(t *testing.T) {
	r := newChatRig(t)
	r.setOpen(`[]`)
	r.prompt("골라 줘")
	r.stop(stopDecisionText, stopTurnNormal) // 자식은 끝내 안 돈다
	r.prompt("추천대로")
	seq := r.lastSeq()
	d, err := turnDir(r.state, agentTestServer, chatCC)
	if err != nil {
		t.Fatal(err)
	}
	defer d.close()
	var en turnEnrich
	if readTurnJSON(d, seq+".asks.json", &en) != nil || en.Wait == "" {
		t.Fatalf("미룬 판정이 아니다: %+v", en)
	}
	old, _ := newTurnSeq(time.Now().Add(-presentWaitMax - time.Second)) // 상한을 넘긴 연결 전 제시 기록
	if err := writePresented(d, turnPresented{Seq: old, Window: testTurnWindow, Await: true}); err != nil {
		t.Fatal(err)
	}
	en.Wait = old
	if err := writeTurnJSON(d, seq+".asks.json", en); err != nil {
		t.Fatal(err)
	}
	askID := chatAskID(chatCC, stopAskGround)
	r.setOpen(`[` + askCardOf(askID, decisionOf(t, stopDecisionText)) + `]`) // 그 사이 카드는 열렸다
	r.settleLast()
	if s := settledFor(r, seq); s.Result != settledNone || len(r.actsTo(askID)) != 0 {
		t.Fatalf("상한 뒤 정산 %+v · /act %v - 카드 0 으로 none 이어야 한다", s, r.actsTo(askID))
	}
}

// 막음: 「둘 다 추천대로」가 미정산인 동안 「q1 B안」이 들어오면 q1 몫만 덮인다 - q2 는 그대로 적는다.
func TestSupersedeIsPerTarget(t *testing.T) {
	r := newChatRig(t)
	r.setOpen(`[` + askCardJSON("q1") + `,` + askCardJSON("q2") + `]`)
	r.prompt("뭐가 남았지")
	r.stop("q1 · q2 가 남았다.", stopTurnNormal)
	r.runChild(r.lastStopChild())
	r.prompt("둘 다 추천대로")
	both := r.spawned[len(r.spawned)-1]
	r.prompt("q1 B안")
	later := r.spawned[len(r.spawned)-1]
	r.runChild(both)
	if q1, q2 := r.actsTo("q1"), r.actsTo("q2"); len(q1) != 0 || len(q2) != 1 || q2[0]["action"] != "choose" || q2[0]["choice"] != chatOptions[0] {
		t.Fatalf("묶음 답의 정산: q1 %v · q2 %v - q2 에만 고르기 한 번이어야 한다", q1, q2)
	}
	r.runChild(later)
	if q1 := r.actsTo("q1"); len(q1) != 1 || q1[0]["choice"] != chatOptions[1] {
		t.Fatalf("뒤 답의 정산: q1 %v - B안 고르기 한 번이어야 한다", q1)
	}
}

// writePrior 는 사람 출처 접수 하나와 그 보강(물음을 받은 때 readAt, 열린 물음 open)을 at 시각으로 만들고 정산된 것으로 둔다.
func (r *chatRig) writePrior(at, readAt time.Time, open ...string) string {
	r.t.Helper()
	d, err := turnDir(r.state, agentTestServer, chatCC)
	if err != nil {
		r.t.Fatal(err)
	}
	defer d.close()
	rec := newIntake("뭐가 남았지", chatCC, agentTestServer, at, judge.OriginHuman, judge.HumanYes, "")
	rec.Window, rec.Endpoint = testTurnWindow, r.endpoint()
	seq, err := writeIntake(d, rec)
	if err != nil {
		r.t.Fatal(err)
	}
	asks := &service.NoticeAsks{ForCC: service.AsksForCCOK}
	for _, o := range open {
		var c service.AskCard
		if err := json.Unmarshal([]byte(o), &c); err != nil {
			r.t.Fatal(err)
		}
		asks.Open = append(asks.Open, c)
	}
	if err := writeTurnJSON(d, seq+".asks.json", turnEnrich{V: turnRecordV, Seq: seq, Session: "S1", SessionCC: chatCC, Asks: asks,
		Chat: true, ReadAt: readAt.UTC()}); err != nil {
		r.t.Fatal(err)
	}
	if err := writeSettled(d, seq, turnSettled{Result: settledNone}, at); err != nil {
		r.t.Fatal(err)
	}
	return seq
}

// writeFilled 는 at 시각의 제시 기록 하나에 카드 cards 를 filledAt 에 채운 꼴로 둔다(직전 응답에서 모델이 연 카드).
func (r *chatRig) writeFilled(at, filledAt time.Time, items ...string) {
	r.t.Helper()
	d, err := turnDir(r.state, agentTestServer, chatCC)
	if err != nil {
		r.t.Fatal(err)
	}
	defer d.close()
	seq, _ := newTurnSeq(at)
	p := turnPresented{Seq: seq, Window: testTurnWindow, Await: true, Linked: true, FilledAt: filledAt.UTC()}
	for _, it := range items {
		p.Cards = append(p.Cards, judge.PresentedCard{Project: "testproj", Item: it, AskedTurn: 10, AskedMark: 20, OptsHash: judge.OptsHash(chatOptions)})
	}
	if err := writePresented(d, p); err != nil {
		r.t.Fatal(err)
	}
}

// 막음: 보강 없는 답의 「접수 전에 열린 차례」 근거는 그 물음을 **접수 전에 받았다**는 기록이다. 앞 접수의 보강이 뒤 접수보다 늦게 끝나(같은
// cc 의 UPS 둘이 겹침) 그 뒤에 열린 카드를 담았으면 근거가 아니다 - 미연결. 접수 전에 받은 보강이면 그 카드로 정산한다(대조군).
func TestBareEvidenceMustBeReadBeforeTheIntake(t *testing.T) {
	for _, before := range []bool{false, true} {
		r := newChatRig(t)
		r.setOpen(`[` + askCardJSON("q7") + `]`)
		now := time.Now()
		bareAt := now.Add(-time.Minute)
		readAt := bareAt.Add(time.Second)
		if before {
			readAt = bareAt.Add(-time.Second)
		}
		r.writePrior(now.Add(-2*time.Minute), readAt, askCardJSON("q7"))
		seq := r.bareRecord("q7 A안", time.Minute)
		r.sweepHere()
		s := settledFor(r, seq)
		switch {
		case before && (s.Result != settledWritten || len(r.actsTo("q7")) != 1):
			t.Fatalf("접수 전에 받은 근거: 정산 %+v · /act %v", s, r.actsTo("q7"))
		case !before && (s.Result != settledUnlinked || len(r.actsTo("q7")) != 0):
			t.Fatalf("접수 뒤에 받은 근거: 정산 %+v · /act %v - 미연결이어야 한다", s, r.actsTo("q7"))
		}
	}
}

// 직전 응답에서 모델이 연 카드(제시 기록 - 앞 보강 스냅숏에는 없다)를 지목한 보강 없는 답은, 자식이 그 카드를 접수 전에 채웠으면 그 카드로
// 정산한다. 채운 때가 접수 뒤면 근거가 아니다.
func TestBarePresentedCardIsEvidence(t *testing.T) {
	for _, before := range []bool{true, false} {
		r := newChatRig(t)
		r.setOpen(`[` + askCardJSON("q77") + `]`)
		now := time.Now()
		bareAt := now.Add(-time.Minute)
		r.writePrior(now.Add(-3*time.Minute), now.Add(-3*time.Minute))
		filled := bareAt.Add(-time.Second)
		if !before {
			filled = bareAt.Add(time.Second)
		}
		r.writeFilled(now.Add(-2*time.Minute), filled, "q77")
		seq := r.bareRecord("q77 A안", time.Minute)
		r.sweepHere()
		if s, n := settledFor(r, seq), len(r.actsTo("q77")); (s.Result == settledWritten && n == 1) != before {
			t.Fatalf("채운 때가 접수 전 %v: 정산 %+v · /act %d", before, s, n)
		}
	}
}

// 답 꼴이 아닌 보강 없는 글(「고마워」)은 직전 응답이 카드를 내놓았어도 「연결할 카드 미확인」이 아니다(표지 없이 none) - 7일 넘어 닫는
// 미정산도 같은 판정이다.
func TestBareNonAnswerIsNotUnlinkedEvenAfterAPresentation(t *testing.T) {
	r := newChatRig(t)
	now := time.Now()
	r.writePrior(now.Add(-3*time.Minute), now.Add(-3*time.Minute), askCardJSON("q1"))
	r.writeFilled(now.Add(-2*time.Minute), now.Add(-2*time.Minute), "q1")
	seq := r.bareRecord("고마워", time.Minute)
	r.sweepHere()
	if s := settledFor(r, seq); s.Result != settledNone || len(filesWithPrefix(r, unlinkedPrefix)) != 0 {
		t.Fatalf("「고마워」 정산 %+v · 표지 %v - 표지 없이 none 이어야 한다", s, filesWithPrefix(r, unlinkedPrefix))
	}
	old := r.bareRecord("고마워", turnKeepAge+time.Hour)
	r.sweepHere()
	if _, err := os.Stat(filepath.Join(r.ccDir(), old+".in.json")); err == nil || len(filesWithPrefix(r, unlinkedPrefix)) != 0 {
		t.Fatalf("7일 넘은 「고마워」: 남음 %v · 표지 %v", err == nil, filesWithPrefix(r, unlinkedPrefix))
	}
}

// 중요: 같은 세션이 닫힌 질문을 똑같이 다시 물으면 카드 열기의 같은 본문이 앞 회차의 성공을 재생한다 - 재생도 지금 카드와 맞대, 닫힌 옛 카드를
// 제시하지 않고 다음 id 로 새 카드를 연다.
func TestReplayedCardOfAnEarlierRoundIsNotPresented(t *testing.T) {
	r := newChatRig(t)
	r.setOpen(`[]`)
	r.prompt("골라 줘")
	r.stop(stopDecisionText, stopTurnNormal)
	r.runChild(r.lastStopChild())
	askID := chatAskID(chatCC, stopAskGround)
	r.mu.Lock()
	r.cardClosed[askID] = true // 사람이 보드에서 답해 닫혔다
	r.mu.Unlock()
	dec := decisionOf(t, stopDecisionText)
	next := chatAskIDNext(askID, judge.OptsHash(board.DecisionChoices(dec)), 1)
	r.setOpen(`[` + askCardOf(next, dec) + `]`) // 새로 열릴 카드가 물음에 실린다
	r.prompt("다시 물어봐")
	r.stop(stopDecisionText, stopTurnNormal)
	r.runChild(r.lastStopChild())
	ids := r.cardIDs()
	items := presentedItems(r.presented())
	if len(ids) != 2 || !slices.Contains(ids, next) || !slices.Equal(items, []string{next}) {
		t.Fatalf("다시 물은 질문: 카드 %v · 제시 %v - 닫힌 %s 말고 새 카드를 열어 제시해야 한다", ids, items, askID)
	}
}

// 같은 Stop 일의 재시도(앞 자식이 보내고 응답을 잃어 일 파일이 남음)가 받은 재생은 내가 연 카드다(멱등 범위가 이 Stop 의 번호): 그새
// 닫혔으면 다시 묻지 않는다(새 카드 0).
func TestReplayOfThisJobsOwnCardIsNotReasked(t *testing.T) {
	r := newChatRig(t)
	r.setOpen(`[]`)
	r.prompt("골라 줘")
	r.stop(stopDecisionText, stopTurnNormal)
	child := r.lastStopChild()
	jobs := filesWithPrefix(r, stopJobPrefix)
	if len(jobs) != 1 {
		t.Fatalf("일 파일 = %v", jobs)
	}
	raw, err := os.ReadFile(filepath.Join(r.ccDir(), jobs[0]))
	if err != nil {
		t.Fatal(err)
	}
	r.runChild(child) // 첫 자식: 카드를 연다(이 시험에서는 응답을 잃은 것으로 친다 - 일 파일을 되살린다)
	askID := chatAskID(chatCC, stopAskGround)
	r.mu.Lock()
	r.cardClosed[askID] = true
	r.mu.Unlock()
	if err := os.WriteFile(filepath.Join(r.ccDir(), jobs[0]), raw, 0o600); err != nil {
		t.Fatal(err)
	}
	r.runChild(child)
	if ids, n := r.cardIDs(), r.count("POST", "/items/card"); len(ids) != 1 || n != 2 {
		t.Fatalf("재시도: 카드 %v · 열기 %d 번 - 재생 한 번뿐 새 카드 0 이어야 한다", ids, n)
	}
}

// 중요: 앞 회차의 닫힌 같은 질문을 새 회차가 다시 물었는데 첫 자식이 409 뒤 카드 읽기에서 순간 장애(503)로 결과 모름이 되면, 다음 자식은 그
// id 를 「내가 연 카드」로 읽지 않는다 - 멱등 범위가 회차마다 달라 앞 회차 성공이 재생되지 않고, 다음 자식도 409 대조로 닫힌 것을 보고 새
// 카드를 연다.
func TestEarlierRoundCardAfterTransientShowStillOpensTheNewQuestion(t *testing.T) {
	r := newChatRig(t)
	r.setOpen(`[]`)
	r.prompt("골라 줘")
	r.stop(stopDecisionText, stopTurnNormal)
	r.runChild(r.lastStopChild())
	askID := chatAskID(chatCC, stopAskGround)
	r.mu.Lock()
	r.cardClosed[askID] = true
	r.mu.Unlock()
	dec := decisionOf(t, stopDecisionText)
	next := chatAskIDNext(askID, judge.OptsHash(board.DecisionChoices(dec)), 1)
	r.setOpen(`[` + askCardOf(next, dec) + `]`)
	r.prompt("다시 물어봐")
	r.stop(stopDecisionText, stopTurnNormal)
	child := r.lastStopChild()
	r.mu.Lock()
	r.viewStatus = http.StatusServiceUnavailable
	r.mu.Unlock()
	r.runChild(child) // 첫 자식: 카드 읽기 503 - 결과 모름
	if ids := r.cardIDs(); slices.Contains(ids, next) || len(filesWithPrefix(r, stopJobPrefix)) != 1 {
		t.Fatalf("첫 자식 뒤 카드 %v · 일 파일 %v - 새 카드 없이 일이 남아야 한다", ids, filesWithPrefix(r, stopJobPrefix))
	}
	r.mu.Lock()
	r.viewStatus = 0
	r.mu.Unlock()
	r.runChild(child)
	if ids, items := r.cardIDs(), presentedItems(r.presented()); !slices.Contains(ids, next) || !slices.Equal(items, []string{next}) {
		t.Fatalf("다음 자식 뒤 카드 %v · 제시 %v - 새 질문 카드 %s 를 열어 제시해야 한다", ids, items, next)
	}
}
