package service

import (
	"bytes"
	"context"
	"database/sql"
	"log/slog"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/kweiza/flightdeck/internal/judge"
	"github.com/kweiza/flightdeck/internal/model"
	"github.com/kweiza/flightdeck/internal/store"
)

// 물은 차례 관문의 재료와 판정: 대화 관측 보존(conversation_seen)은 실제 길(신호 Beat · 기기 세션 목록 PUT)로만 쌓이고, 관문은
// pick · finish · 꼬리표 쓰기 자리에서 쓰기 잠금 뒤에 판정한다 - Refuse 면 409 asker_only 와 로그 한 줄이다(켠 판의 갈래는 asker_gate_on_test.go).

// seenAt 은 대화 (machine, cc)의 관측 행이다: 신호 시각 · 기기 관측 시각(NULL 이면 빈 글). 행이 없으면 ok 가 거짓이다.
func seenAt(t *testing.T, st *store.Store, machine, cc string) (signal, device string, ok bool) {
	t.Helper()
	var sig, dev sql.NullString
	switch err := st.DB().QueryRow(`SELECT signal_at, device_at FROM conversation_seen WHERE machine_id = $1 AND cc_session_id = $2`,
		machine, cc).Scan(&sig, &dev); {
	case err == sql.ErrNoRows:
		return "", "", false
	case err != nil:
		t.Fatal(err)
	}
	return sig.String, dev.String, true
}

// 신호는 prompt · tool · mcp 만 그 순간의 대화(세션 행의 지금 cc)에 쌓이고, commit · 더 이른 시각은 덮지 않는다. rekey(/clear) 뒤의 신호는
// 새 대화에 쌓이고 옛 대화의 시각은 그대로다. 기기 관측은 관측이 오를 때만 적고(캐시 재전송은 안 올린다 - rekey 뒤의 재전송이 옛 대화에서
// 본 시각을 새 대화에 남기지 않는다), 목록에서 빠져 device_session 이 지워져도 대화 관측은 남아 유예 안에서는 산다.
func TestConversationSeenFollowsTheRealPaths(t *testing.T) {
	f := newPlanFixture(t)
	beat := func(sess string, k model.SignalKind) {
		t.Helper()
		if err := f.s.Beat(ctx(), sess, k, nil); err != nil {
			t.Fatalf("Beat %s: %v", k, err)
		}
	}
	signal := func(cc string) string {
		t.Helper()
		sig, _, _ := seenAt(t, f.st, "mb", cc)
		return sig
	}

	beat(f.sb1, model.SignalCommit)
	if _, _, ok := seenAt(t, f.st, "mb", "ccb1"); ok {
		t.Fatal("commit 신호가 대화 관측을 남겼다")
	}
	t0 := f.clk.now()
	beat(f.sb1, model.SignalPrompt)
	if got := signal("ccb1"); got != stamp(t0) {
		t.Fatalf("prompt 뒤 신호 시각 %q, want %q", got, stamp(t0))
	}
	for _, k := range []model.SignalKind{model.SignalTool, model.SignalMCP} {
		f.clk.add(time.Minute)
		beat(f.sb1, k)
		if got := signal("ccb1"); got != stamp(f.clk.now()) {
			t.Fatalf("%s 뒤 신호 시각 %q, want %q", k, got, stamp(f.clk.now()))
		}
	}
	last := f.clk.now()
	f.clk.add(time.Minute)
	beat(f.sb1, model.SignalCommit)
	if err := f.st.Beat(ctx(), f.sb1, model.SignalPrompt, t0); err != nil {
		t.Fatal(err)
	}
	if got := signal("ccb1"); got != stamp(last) {
		t.Fatalf("commit · 더 이른 prompt 뒤 신호 시각 %q, want %q(그대로)", got, stamp(last))
	}

	if _, err := f.s.Rekey(ctx(), f.sb1, "ccb1-clear"); err != nil {
		t.Fatal(err)
	}
	f.clk.add(time.Minute)
	beat(f.sb1, model.SignalPrompt)
	if got := signal("ccb1-clear"); got != stamp(f.clk.now()) {
		t.Fatalf("rekey 뒤 신호가 새 대화에 %q, want %q", got, stamp(f.clk.now()))
	}
	if got := signal("ccb1"); got != stamp(last) {
		t.Fatalf("rekey 뒤 옛 대화의 시각이 %q 로 바뀌었다(want %q)", got, stamp(last))
	}

	device := func(cc string) string {
		t.Helper()
		_, dev, _ := seenAt(t, f.st, "mb", cc)
		return dev
	}
	f.clk.add(time.Minute)
	put1 := f.clk.now()
	f.put(t, planRun1, 0, 0, 1, map[string]int64{f.sb2: 1})
	if got := device("ccb2"); got != stamp(put1) {
		t.Fatalf("기기 관측 뒤 device_at %q, want %q", got, stamp(put1))
	}
	f.clk.add(time.Minute)
	f.put(t, planRun1, 1, 0, 2, map[string]int64{f.sb2: 1})
	if got := device("ccb2"); got != stamp(put1) {
		t.Fatalf("캐시 재전송(관측 안 오름)이 device_at 을 %q 로 올렸다", got)
	}
	// rekey 뒤에 관측은 그대로이고 받는 곳 등록만 바뀐 목록(기기 세션 행은 다시 쓴다)도 오른 관측이 아니다 - 옛 대화에서 본 시각을 새
	// 대화에 남기지 않는다.
	if _, err := f.s.Rekey(ctx(), f.sb2, "ccb2-clear"); err != nil {
		t.Fatal(err)
	}
	f.clk.add(time.Minute)
	if _, err := f.s.PutDeviceSessions(ledger(bobDevice()), model.DeviceSessionsPut{Agent: planAgent, Run: planRun1, Gen: 1, Seq: 3,
		Sessions: []model.DeviceSessionObs{{ID: f.sb2, Reg: "fedcba9876543210", Obs: 1}}}); err != nil {
		t.Fatal(err)
	}
	if _, dev, ok := seenAt(t, f.st, "mb", "ccb2-clear"); ok {
		t.Fatalf("rekey 뒤 오르지 않은 관측이 새 대화에 옛 시각 %q 를 남겼다", dev)
	}
	f.clk.add(time.Minute)
	put3 := f.clk.now()
	f.put(t, planRun1, 1, 0, 4, map[string]int64{f.sb2: 2})
	if got, old := device("ccb2-clear"), device("ccb2"); got != stamp(put3) || old != stamp(put1) {
		t.Fatalf("관측이 오른 뒤 device_at 새 대화 %q · 옛 대화 %q, want %q · %q", got, old, stamp(put3), stamp(put1))
	}
	f.put(t, planRun1, 1, 0, 5, map[string]int64{})
	var rows int
	if err := f.st.DB().QueryRow(`SELECT count(*) FROM device_session WHERE session_id = $1`, f.sb2).Scan(&rows); err != nil {
		t.Fatal(err)
	}
	if rows != 0 {
		t.Fatalf("목록에서 빠진 세션의 device_session 이 %d 행 남았다 - 전제가 깨졌다", rows)
	}
	if got := device("ccb2-clear"); got != stamp(put3) {
		t.Fatalf("목록에서 빠지자 device_at 이 %q 가 됐다(want %q 그대로)", got, stamp(put3))
	}
	at, _ := time.Parse(model.StampLayout, stamp(put3))
	until, ok := judge.AskerAliveUntil(judge.ConversationSeen{DeviceAt: &at})
	if !ok || !f.clk.now().Before(until) {
		t.Fatalf("목록에서 빠진 직후 유예 밖이다(지금 %s, 산다 %s)", f.clk.now(), until)
	}
}

// gateFixture 는 bellFixture 에 손으로 미는 시계 · 관문 판정 받기 · 로그 받기를 단다.
type gateFixture struct {
	bellFixture
	clk *planClock

	mu    sync.Mutex
	calls []gateCall
	logs  *bytes.Buffer
}

type gateCall struct {
	in judge.GateInput
	v  judge.GateVerdict
}

func newGateFixture(t *testing.T) *gateFixture {
	t.Helper()
	f := &gateFixture{bellFixture: newBellFixture(t), clk: &planClock{t: time.Now().UTC().Truncate(time.Second)}, logs: &bytes.Buffer{}}
	f.s.now = f.clk.now
	f.s.gateSeen = func(in judge.GateInput, v judge.GateVerdict) {
		f.mu.Lock()
		f.calls = append(f.calls, gateCall{in, v})
		f.mu.Unlock()
	}
	f.s.log = slog.New(slog.NewTextHandler(f.logs, nil))
	return f
}

// card 는 프로젝트 p 의 카드 id 를 연다. asker 가 비지 않으면 그 세션이 만든 사람 차례 카드(물은 세션 = 그 대화), 빈 글이면 세션 없이
// 만든 사람 차례(물은 세션 「없음」), human 이 거짓이면 차례 밖 카드다.
func (f *gateFixture) card(t *testing.T, id, asker string, human bool) {
	t.Helper()
	it := model.Item{Project: "p", ID: id, Title: "t", Body: "b", CreatedSession: asker, CreatedAt: time.Now()}
	if human {
		it.Labels, it.Assignee = []string{judge.StatusHuman}, "owner"
	}
	if err := f.st.AddItem(context.Background(), it); err != nil {
		t.Fatal(err)
	}
}

// count 는 지금까지 관문이 판정한 수다.
func (f *gateFixture) count() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.calls)
}

// last 는 마지막 판정이다. from 뒤에 판정이 정확히 하나여야 한다.
func (f *gateFixture) last(t *testing.T, what string, from int) gateCall {
	t.Helper()
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.calls) != from+1 {
		t.Fatalf("%s: 관문 판정 %d 번(want 1)", what, len(f.calls)-from)
	}
	return f.calls[from]
}

func (f *gateFixture) pick(t *testing.T, sess, item string) {
	t.Helper()
	if _, err := f.s.Pick(ctx(), PickInput{Project: "p", SessionID: sess, ItemID: item}); err != nil {
		t.Fatalf("%s pick: %v - 열린 쪽 판정이어야 한다", item, err)
	}
}

func (f *gateFixture) finish(t *testing.T, sess, item string) {
	t.Helper()
	if _, err := f.s.Finish(ctx(), FinishInput{Project: "p", SessionID: sess, ItemID: item, Outcome: model.ItemDone, Title: "t",
		Body: "끝"}); err != nil {
		t.Fatalf("%s finish: %v - 열린 쪽 판정이어야 한다", item, err)
	}
}

func (f *gateFixture) label(t *testing.T, sess, item string, add, rm []string) {
	t.Helper()
	if _, err := f.s.SetLabels(ctx(), LabelInput{Project: "p", SessionID: sess, ItemID: item, Add: add, Rm: rm}); err != nil {
		t.Fatalf("%s 꼬리표: %v - 열린 쪽 판정이어야 한다", item, err)
	}
}

// 관문은 pick · finish · 꼬리표 쓰기마다 원장에서 다시 읽은 재료로 일곱 층 중 하나를 판정하고, Refuse 면 409 asker_only 로 쓰기를 막는다
// (선점 행 · 닫힘 · 꼬리표가 안 남는다). Refuse 만 로그 한 줄을 남긴다. 물은 대화(이 세션 · 같은 cc 의 --resume 행)는 PassAsker, 선점 행의
// 닫기는 PassHolder, 물은 세션 「없음」 · 옛 차례 · 세션 없는 쓰기 · 차례 밖 카드는 열린 쪽, 물은 대화의 마지막 관측에서 유예가 지나면
// 「없음」이다. 차례를 안 건드리는 꼬리표 쓰기는 관문을 안 부른다.
func TestAskerGateJudgesEveryGatedWrite(t *testing.T) {
	f := newGateFixture(t)
	proj, far, sub := f.id["proj"], f.id["far"], f.id["sub"]
	resume, _, err := f.st.OpenSessionAs(ctx(), "p", "m", "/w/proj-resume", "cc-p", "", model.HarnessClaude, time.Time{})
	if err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{"c-refuse", "c-asker", "c-resume", "c-label", "c-free", "c-legacy", "c-gone"} {
		f.card(t, id, proj, true)
	}
	legacyTurn(t, f.st, "p", "c-legacy")
	f.card(t, "c-null", "", true)
	f.card(t, "c-plain", "", false)
	f.card(t, "c-plain2", "", false)
	if err := f.s.Beat(ctx(), proj, model.SignalPrompt, nil); err != nil {
		t.Fatal(err)
	}
	t0 := f.clk.now()
	until := t0.Add(judge.AskerGrace)
	refused := func(what string, err error) { asAskerOnly(t, what, err) }

	cases := []struct {
		name string
		do   func()
		want judge.GateKind
	}{
		{"산 물은 대화의 남이 집는다", func() {
			_, err := f.s.Pick(ctx(), PickInput{Project: "p", SessionID: far, ItemID: "c-refuse"})
			refused("남의 pick", err)
		}, judge.Refuse},
		{"산 물은 대화의 남이 닫는다", func() {
			_, err := f.s.Finish(ctx(), FinishInput{Project: "p", SessionID: far, ItemID: "c-refuse", Outcome: model.ItemDone, Title: "t",
				Body: "끝"})
			refused("남의 finish", err)
		}, judge.Refuse},
		{"물은 세션이 집는다", func() { f.pick(t, proj, "c-asker") }, judge.PassAsker},
		{"물은 대화의 --resume 행이 집는다", func() { f.pick(t, resume.ID, "c-resume") }, judge.PassAsker},
		{"산 물은 대화의 남이 차례를 끝낸다", func() {
			_, err := f.s.SetLabels(ctx(), LabelInput{Project: "p", SessionID: sub, ItemID: "c-label", Add: []string{judge.StatusHumanDone},
				Rm: []string{judge.StatusHuman}})
			refused("남의 꼬리표", err)
		}, judge.Refuse},
		{"세션 없는 쓰기(보드)가 차례를 끝낸다", func() { f.label(t, "", "c-free", []string{judge.StatusHumanDone}, []string{judge.StatusHuman}) },
			judge.OpenSessionless},
		{"물은 세션 「없음」 차례를 남이 집는다", func() { f.pick(t, far, "c-null") }, judge.OpenNoAsker},
		{"옛 차례(물은 세션 칸 없음)를 남이 집는다", func() { f.pick(t, far, "c-legacy") }, judge.OpenNoTurn},
		{"차례 밖 카드를 닫는다", func() { f.finish(t, far, "c-plain") }, judge.OpenNoTurn},
	}
	for _, c := range cases {
		from := f.count()
		c.do()
		got := f.last(t, c.name, from)
		if got.v.Kind != c.want {
			t.Errorf("%s: 판정 %s, want %s", c.name, got.v.Kind, c.want)
		}
		if c.want == judge.Refuse && (!got.v.AliveUntil.Equal(until) || got.v.LastSeen == nil || !got.v.LastSeen.Equal(t0)) {
			t.Errorf("%s: 살아 있음 %s · 마지막 관측 %v, want %s · %s", c.name, got.v.AliveUntil, got.v.LastSeen, until, t0)
		}
	}

	// 거절은 쓰기 0: 선점 · 닫힘 · 꼬리표가 그대로다.
	if n := countRows(t, f.st, `SELECT count(*) FROM claim WHERE project = 'p' AND item_id = 'c-refuse'`); n != 0 {
		t.Fatalf("Refuse 판정의 pick 이 선점 %d 행을 남겼다", n)
	}
	if it := f.itemOf(t, "c-refuse"); it.State != model.ItemOpen {
		t.Fatalf("Refuse 판정의 닫기가 섰다: %s", it.State)
	}
	if it := f.itemOf(t, "c-label"); slices.Contains(it.Labels, judge.StatusHumanDone) || !slices.Contains(it.Labels, judge.StatusHuman) {
		t.Fatalf("Refuse 판정의 꼬리표 쓰기가 섰다: %v", it.Labels)
	}

	// 차례를 안 건드리는 꼬리표 쓰기 · 차례 밖 카드의 pick 은 관문을 안 부른다.
	from := f.count()
	f.label(t, sub, "c-asker", []string{"area:x"}, nil)
	f.pick(t, far, "c-plain2")
	if n := f.count() - from; n != 0 {
		t.Fatalf("차례를 안 건드리는 쓰기가 관문을 %d 번 불렀다", n)
	}

	// 유예가 지나면 물은 대화는 「없음」이다 - 남의 pick 이 열리고(대기열) 집은 대화가 물은 세션이 된다. 옛 물은 대화가 돌아와도 집은 대화의
	// 닫기는 PassAsker 로 지난다(선점 행의 닫기 PassHolder 는 TestCloseAcksTheOpenTurnOnlyForTheAskingConversation 이 잰다).
	f.clk.add(judge.AskerGrace)
	from = f.count()
	f.pick(t, far, "c-gone")
	if got := f.last(t, "유예 끝", from); got.v.Kind != judge.OpenAskerGone || got.v.LastSeen == nil || !got.v.LastSeen.Equal(t0) {
		t.Fatalf("유예 끝(지금 = 살아 있음 끝) 판정 %s · 마지막 관측 %v, want %s · %s", got.v.Kind, got.v.LastSeen, judge.OpenAskerGone, t0)
	}
	if err := f.s.Beat(ctx(), proj, model.SignalPrompt, nil); err != nil {
		t.Fatal(err)
	}
	from = f.count()
	f.finish(t, far, "c-gone")
	if got := f.last(t, "집은 대화의 닫기", from); got.v.Kind != judge.PassAsker {
		t.Fatalf("옛 물은 대화가 돌아온 뒤 집은 대화의 닫기 판정 %s, want %s", got.v.Kind, judge.PassAsker)
	}

	lines := strings.Split(strings.TrimSpace(f.logs.String()), "\n")
	var refusals []string
	for _, l := range lines {
		if strings.Contains(l, "물은 차례 관문이 거절했다(409 asker_only)") {
			refusals = append(refusals, l)
		}
	}
	if len(refusals) != 3 || !strings.Contains(refusals[0], "op=pick") || !strings.Contains(refusals[0], "item=c-refuse") ||
		!strings.Contains(refusals[1], "op=finish") || !strings.Contains(refusals[2], "op=label") ||
		!strings.Contains(refusals[2], "item=c-label") || !strings.Contains(refusals[0], stamp(until)) {
		t.Fatalf("거절 로그는 Refuse 셋(pick · finish c-refuse · label c-label)만이어야 한다:\n%s", strings.Join(refusals, "\n"))
	}
}

func (f *gateFixture) itemOf(t *testing.T, id string) model.Item {
	t.Helper()
	it, err := f.st.GetItem(ctx(), "p", id)
	if err != nil {
		t.Fatal(err)
	}
	return it
}

// 관문의 now 는 쓰기 잠금 뒤에 읽는다: 남이 쓰기 잠금을 쥔 사이 pick 이 기다리고, 그동안 시계가 물은 대화의 유예를 넘으면 풀린 뒤의 판정은
// 「없음」(열림)이다. 잠금 앞에서 읽은 now 라면 이미 지난 순간으로 Refuse 를 낸다.
func TestAskerGateReadsTheClockAfterTheWriteLock(t *testing.T) {
	f := newGateFixture(t)
	proj, far := f.id["proj"], f.id["far"]
	f.card(t, "c-wait", proj, true)
	if err := f.s.Beat(ctx(), proj, model.SignalPrompt, nil); err != nil {
		t.Fatal(err)
	}
	held, release := make(chan struct{}), make(chan struct{})
	holderDone := make(chan error, 1)
	go func() {
		holderDone <- f.st.Tx(ctx(), func(*store.Tx) error {
			close(held)
			<-release
			return nil
		})
	}()
	<-held
	picked := make(chan error, 1)
	go func() {
		_, err := f.s.Pick(ctx(), PickInput{Project: "p", SessionID: far, ItemID: "c-wait"})
		picked <- err
	}()
	deadline := time.Now().Add(10 * time.Second)
	for {
		var n int
		if err := f.st.DB().QueryRow(`SELECT count(*) FROM pg_locks l JOIN pg_database d ON d.oid = l.database
			WHERE l.locktype = 'advisory' AND NOT l.granted AND d.datname = current_database()`).Scan(&n); err != nil {
			t.Fatal(err)
		}
		if n == 1 {
			break
		}
		if time.Now().After(deadline) {
			close(release)
			t.Fatal("pick 이 쓰기 잠금을 기다리지 않는다")
		}
		time.Sleep(10 * time.Millisecond)
	}
	f.clk.add(judge.AskerGrace)
	close(release)
	if err := <-holderDone; err != nil {
		t.Fatal(err)
	}
	if err := <-picked; err != nil {
		t.Fatalf("pick: %v", err)
	}
	if got := f.last(t, "잠금 대기 뒤", 0); got.v.Kind != judge.OpenAskerGone {
		t.Fatalf("잠금을 기다리는 사이 유예가 지났는데 판정 %s(want %s) - now 를 잠금 앞에서 읽었다", got.v.Kind, judge.OpenAskerGone)
	}
}
