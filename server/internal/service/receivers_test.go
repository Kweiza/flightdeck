package service

import (
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/kweiza/flightdeck/internal/auth"
	"github.com/kweiza/flightdeck/internal/judge"
	"github.com/kweiza/flightdeck/internal/model"
	"github.com/kweiza/flightdeck/internal/store"
)

// 받을 세션 읽기 표면(PG): 넘길 후보(제한 푼 범위 · 기기 관측 닿음 · 순서 · 추천), 답 대기(TurnWaitsIn)와 그 칸 · 머리 집계, 추천의 표지와
// 대기열 거르기. 순서 · 추천 · 칸의 판정 자체는 judge · board 표가 잰다.

// receiverNames 는 후보의 세션 이름 목록이다(순서 그대로).
func receiverNames(f *gateFixture, cs []ReceiverCandidate) []string {
	names := f.names()
	var out []string
	for _, c := range cs {
		out = append(out, names[c.Session])
	}
	return out
}

// 넘길 후보: 제한을 푼 범위(카드 프로젝트 · 루트 · 카드 세션의 대화)에서 받을 대상 판정을 지난 대화만 - 지금 물은 대화 자신 · 받는 계정 밖(far)은
// 빠진다. 닿음은 기기 세션 관측 하나다(관측이 끊긴 대화는 살아 있어도 닿지 않고 뒤에 선다). 물은 대화가 살아 있으면 추천이 없고, 조용해지면
// 닿는 첫째를 추천한다. 물은 세션 「없음」 카드도 같은 후보를 낸다. 조회는 쓰지 않는다.
func TestReceiversReadTheUnrestrictedScope(t *testing.T) {
	f := newGateFixture(t)
	f.watch(t)
	proj := f.id["proj"]
	f.card(t, "rv", proj, true)
	f.card(t, "rv-same", proj, true)
	f.card(t, "rv-none", "", true)
	f.card(t, "rv-nobody", "", true) // 받는 계정 없음 - 넘겨도 아무도 안 깨운다
	rawExec(t, f.st, `UPDATE item SET created_by = 'owner' WHERE project = 'p' AND id = 'rv-none'`)
	live := []string{"proj", "sub", "root", "null", "far"}
	beatAll := func(names ...string) {
		for _, n := range names {
			f.beat(t, f.id[n])
		}
	}
	beatAll(live...)
	// read 는 넘길 후보 읽기 한 번이다 - 앞뒤 원장 행 수가 같아야 한다(조회는 쓰지 않는다).
	read := func(item string) (ReceiversView, error) {
		t.Helper()
		print := handPrint(t, f.st)
		v, err := f.s.Receivers(ctx(), "p", item)
		if got := handPrint(t, f.st); got != print {
			t.Fatalf("%s 조회가 썼다: %v → %v", item, print, got)
		}
		return v, err
	}

	v, err := read("rv")
	if err != nil {
		t.Fatal(err)
	}
	if v.Receiver == nil || v.Receiver.State != string(judge.ReceiverAlive) || v.Receiver.Session != proj || v.Hold != nil {
		t.Fatalf("받을 세션 %+v hold %+v", v.Receiver, v.Hold)
	}
	got := receiverNames(f, v.Candidates)
	for _, want := range []string{"sub", "root", "null"} {
		if !slices.Contains(got, want) {
			t.Fatalf("후보 %v 에 %s 가 없다", got, want)
		}
	}
	for _, never := range []string{"proj", "far", "qq"} {
		if slices.Contains(got, never) {
			t.Fatalf("후보 %v 에 %s 가 있다(지금 물은 대화 · 받는 계정 밖 · 범위 밖)", got, never)
		}
	}
	for i, c := range v.Candidates {
		if c.Recommended {
			t.Fatalf("물은 대화가 살아 있는데 추천 %s", got[i])
		}
		if !c.Reachable || c.Rung <= 0 || c.LastSeen == nil || c.AliveUntil == nil || c.Label == "" || c.Claims == nil {
			t.Fatalf("후보 %s %+v", got[i], c)
		}
		if i > 0 && c.Rung < v.Candidates[i-1].Rung {
			t.Fatalf("닿는 후보가 칸 순이 아니다 %+v", v.Candidates)
		}
	}
	if len(v.SameAsker) != 1 || v.SameAsker[0].Item != "rv-same" || v.SameAsker[0].Turn <= 0 || v.SameAsker[0].Mark <= 0 {
		t.Fatalf("같은 물은 대화 카드 %+v", v.SameAsker)
	}

	f.clk.add(judge.AskerGrace + 3*time.Minute) // 기기 관측의 생존 창(120초)까지 지난다
	f.unobserve(t, "proj")                      // 물은 대화의 관측이 끊기고 유예가 지났다 - 조용함
	beatAll("sub", "root", "null")
	f.unobserve(t, "root") // 관측이 끊겨도 대화는 살아 있다(신호) - 닿지 않는 후보다
	v, err = read("rv")
	if err != nil {
		t.Fatal(err)
	}
	got = receiverNames(f, v.Candidates)
	if v.Receiver.State != string(judge.ReceiverQuiet) || len(got) == 0 || got[len(got)-1] != "root" {
		t.Fatalf("조용한 차례의 후보 %v (상태 %q)", got, v.Receiver.State)
	}
	last := v.Candidates[len(v.Candidates)-1]
	if last.Reachable || last.Rung != 0 || last.LaunchRel != nil || last.Recommended {
		t.Fatalf("관측 끊긴 후보 %+v", last)
	}
	if !v.Candidates[0].Recommended || !v.Candidates[0].Reachable {
		t.Fatalf("조용한 차례의 추천은 닿는 첫째여야 한다 %+v", v.Candidates[0])
	}
	if !slices.Contains(got, "sub") || slices.Contains(got, "proj") {
		t.Fatalf("조용한 물은 대화는 여전히 빠진다(칸 receiver) %v", got)
	}

	v, err = read("rv-none")
	if err != nil {
		t.Fatal(err)
	}
	if v.Receiver == nil || v.Receiver.State != string(judge.ReceiverNone) || len(v.SameAsker) != 0 || len(v.Candidates) == 0 ||
		!v.Candidates[0].Recommended {
		t.Fatalf("물은 세션 없음 카드 %+v", v)
	}

	if v, err := read("rv-nobody"); err != nil || v.Receiver == nil || len(v.Candidates) != 0 {
		t.Fatalf("받는 계정 없는 카드의 후보 %+v %v - 없어야 한다(no_recipient)", v.Candidates, err)
	}
	v, err = read("card") // 차례 밖 카드: 칸 · 후보 없음
	if err != nil || v.Receiver != nil || len(v.Candidates) != 0 {
		t.Fatalf("차례 밖 카드 %+v %v", v, err)
	}
	if _, err := read("nope"); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("없는 카드 = %v, 404 여야 한다", err)
	}
}

// 답 대기: 대기열 차례(none · quiet)에 묶인 열린 대상(확인 · 처리됨 아님, 계정 무관)만 센다 - 차례가 같거나 NULL(옛 알림)이면 묶이고, 다른
// 차례 · 확인된 대상은 아니다. 카드 칸(상세 view · 칸반 mark · 대시보드 open_marks)의 waiting 과 머리 집계(receiver_waits)가 같은 값이다.
// 받을 세션이 살아 있는 카드는 답이 있어도 waiting 이 없다.
func TestReceiverWaitsCountTheQueuedAnswers(t *testing.T) {
	f := newAckFixture(t)
	proj := f.id["proj"]
	f.card(t, "w-none", "", true)
	f.card(t, "w-alive", proj, true)
	f.beat(t, proj)
	turn := openTurnOf(t, f.st, "w-none").Turn
	plantTurn(t, f.st, "w-none", &turn, "owner", "alice")
	plantTurn(t, f.st, "w-none", nil, "owner")
	other := turn + 1000
	plantTurn(t, f.st, "w-none", &other, "owner")
	acked := plantTurn(t, f.st, "w-none", &turn, "owner")
	rawExec(t, f.st, `UPDATE notification_target SET acked_at = '2026-01-01T00:00:00.000000Z', ack_via = 'manual' WHERE notification_id = `+strconv.FormatInt(acked, 10))
	aliveTurn := openTurnOf(t, f.st, "w-alive").Turn
	plantTurn(t, f.st, "w-alive", &aliveTurn, "owner")

	show, err := f.s.ShowItem(ctx(), ShowInput{Project: "p", ItemID: "w-none"})
	if err != nil {
		t.Fatal(err)
	}
	w := show.Receiver
	if w == nil || w.State != string(judge.ReceiverNone) || w.Waiting == nil || w.Waiting.Count != 3 || w.Turn != turn {
		t.Fatalf("상세의 받을 세션 칸 %+v", w)
	}
	if alive, err := f.s.ShowItem(ctx(), ShowInput{Project: "p", ItemID: "w-alive"}); err != nil || alive.Receiver == nil ||
		alive.Receiver.State != string(judge.ReceiverAlive) || alive.Receiver.Waiting != nil {
		t.Fatalf("살아 있는 받을 세션 카드 %+v %v", alive.Receiver, err)
	}
	if plain, err := f.s.ShowItem(ctx(), ShowInput{Project: "p", ItemID: "card"}); err != nil || plain.Receiver != nil {
		t.Fatalf("차례 밖 카드의 칸 %+v %v", plain.Receiver, err)
	}
	// 카드 상세(item.json)의 카드 칸은 상세(show)의 칸 그대로다. 표지(view)는 칸을 안 싣는다 - /act 의 기대값이 읽을 때마다 달라지지 않는다.
	item, err := f.s.KanbanItem(ctx(), "p", "w-none")
	if err != nil {
		t.Fatal(err)
	}
	if ic := item.Card.Receiver; ic == nil || ic.Waiting == nil || ic.Waiting.Count != w.Waiting.Count ||
		!ic.Waiting.Since.Equal(w.Waiting.Since) || ic.Turn != w.Turn ||
		ic.Mark != w.Mark || item.View == nil || *item.View != *show.View {
		t.Fatalf("카드 상세의 칸 %+v · 표지 %+v (상세 %+v · %+v)", item.Card.Receiver, item.View, w, show.View)
	}
	if raw, err := json.Marshal(item.View); err != nil || strings.Contains(string(raw), "receiver") {
		t.Fatalf("표지에 받을 세션 칸이 섞였다: %s %v", raw, err)
	}

	k, err := f.s.Kanban(ctx(), "p", 0)
	if err != nil {
		t.Fatal(err)
	}
	if k.ReceiverWaits == nil || k.ReceiverWaits.Cards != 1 || k.ReceiverWaits.Count != 3 || k.ReceiverWaits.Oldest == nil ||
		k.ReceiverWaits.Clipped {
		t.Fatalf("칸반 머리 %+v", k.ReceiverWaits)
	}
	for _, c := range k.Cards {
		if c.Card.ID == "w-none" && (c.Receiver == nil || c.Receiver.Waiting == nil || c.Receiver.Waiting.Count != 3) {
			t.Fatalf("칸반 카드 칸 %+v", c.Receiver)
		}
	}
	b, err := f.s.Board(ctx(), "p", BoardOptions{IncludeQueue: true})
	if err != nil {
		t.Fatal(err)
	}
	if bw, kw := b.ReceiverWaits, k.ReceiverWaits; bw == nil || bw.Cards != kw.Cards || bw.Count != kw.Count || bw.Oldest == nil ||
		!bw.Oldest.Equal(*kw.Oldest) || bw.Clipped != kw.Clipped {
		t.Fatalf("대시보드 머리 %+v, 칸반 %+v", b.ReceiverWaits, k.ReceiverWaits)
	}
	if m := b.OpenReceivers["w-none"]; m == nil || m.Waiting == nil || m.Waiting.Count != 3 {
		t.Fatalf("대시보드 open_receivers %+v", m)
	}
	if _, ok := b.OpenReceivers["card"]; ok {
		t.Fatal("차례 밖 카드가 대시보드 open_receivers 에 있다")
	}
}

// 추천: 받을 대화가 될 수 없는 세션(조정 대화 없는 작업자)에게 대기열 카드는 asker-unfit 으로 탈락한다(쓰기 관문 pickQueue 와 같은 판정의
// 미리 보기). 조정 대화의 추천 선두가 대기열 카드이고 답이 묶였으면 queued_answer 표지가 실린다 - 순위에는 안 든다.
func TestRecommendPreviewsTheQueue(t *testing.T) {
	f := newAckFixture(t)
	far := f.id["far"]
	no := false
	worker := f.launchWorker(t, "wk", "p", "cc-wk", model.HarnessClaude, &no)
	f.card(t, "rq", "", true)
	rawExec(t, f.st, `UPDATE item SET created_at = '2020-01-01T00:00:00.000000Z' WHERE project = 'p' AND id = 'rq'`)
	turn := openTurnOf(t, f.st, "rq").Turn
	plantTurn(t, f.st, "rq", &turn, "owner")
	f.beat(t, far)
	f.beat(t, worker)

	res, err := f.s.Pick(ctx(), PickInput{Project: "p", SessionID: worker})
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for _, r := range res.Rejected {
		if r.Item == "rq" {
			found = r.Reason == judge.RejectAskerUnfit
		}
	}
	if !found || (res.Item != nil && res.Item.ID == "rq") {
		t.Fatalf("작업자 추천의 대기열 카드: 탈락 %+v 선두 %+v", res.Rejected, res.Item)
	}
	// 표지가 없으면 칸째 없다(0 값 생략) - 옛 클라이언트는 그대로 읽고, 「답 0건」 표지로 읽히지 않는다.
	if raw, err := json.Marshal(res); err != nil || strings.Contains(string(raw), "queued_answer") {
		t.Fatalf("대기열 선두가 아닌 추천에 queued_answer 칸이 있다: %v", err)
	}
	res, err = f.s.Pick(ctx(), PickInput{Project: "p", SessionID: far})
	if err != nil {
		t.Fatal(err)
	}
	if res.Mode != PickRecommended || res.Item == nil || res.Item.ID != "rq" || res.QueuedAnswer.Count != 1 {
		t.Fatalf("조정 대화의 추천 %s %+v queued %+v", res.Mode, res.Item, res.QueuedAnswer)
	}
}

// 수신함의 돌아온 줄은 넘겨받은 카드에 그 갈래(handed)를 싣는다 - 받은 대화에는 앞 맥락이 없다는 표지다. 넘기기가 없는 카드 · 가르지 않는
// 열람은 비어 있다.
func TestInboxReturnedCarriesHanded(t *testing.T) {
	f := newAckFixture(t)
	proj, sub := f.id["proj"], f.id["sub"]
	f.card(t, "ih", proj, true)
	f.card(t, "ih-plain", sub, true)
	f.beat(t, proj)
	f.beat(t, sub)
	if _, err := f.hand(ctx(), sub, "cc-s", "", handCard(t, f.st, "ih")); err != nil {
		t.Fatal(err)
	}
	f.humanDone(t, "p", "ih")
	f.humanDone(t, "p", "ih-plain")
	handed := func(forCC string) map[string]string {
		t.Helper()
		got, err := f.s.InboxNotify(ownerDevice(), InboxQuery{Project: "p", ForCC: forCC})
		if err != nil {
			t.Fatal(err)
		}
		out := map[string]string{}
		for _, r := range got.Returned {
			out[r.Item] = r.Handed
		}
		return out
	}
	if got := handed("cc-s"); got["ih"] != judge.HandedBoard || got["ih-plain"] != "" {
		t.Fatalf("받은 대화의 돌아온 줄 %v", got)
	}
	if got := handed(""); got["ih"] != "" {
		t.Fatalf("가르지 않는 열람에 handed %v", got)
	}
}

// handoffAllowed 는 같은 원장 시점에서 카드 item 을 픽스처의 세션마다로 「올바른 풀기(지금 쥠)」를 실어 넘기면 넘어가는(handed) 대화의 집합이다 -
// 넘기기 쓰기의 판정(planHandoff · planRefusal) 그대로이고 쓰지 않는다.
func handoffAllowed(t *testing.T, f *gateFixture, item string) []store.MachineCC {
	t.Helper()
	var out []store.MachineCC
	err := f.st.Tx(ctx(), func(tx *store.Tx) error {
		it, err := tx.GetItem("p", item)
		if err != nil {
			return err
		}
		open, err := tx.AskedTurn("p", item)
		if err != nil {
			return err
		}
		hold, err := tx.HandoffHoldOf("p", item)
		if err != nil {
			return err
		}
		card := HandoffCard{Project: "p", Item: item, ExpectedTurn: open.Turn, ExpectedMark: open.Mark}
		if hold.Holder != "" {
			card.Release = &HandoffRelease{Holder: hold.Holder, Since: hold.Since}
		}
		for _, id := range f.id {
			tgt, ok, err := tx.HandoffTargetOf(id)
			if err != nil || !ok {
				return err
			}
			p, err := f.s.planHandoff(ctx(), tx, card, it, tgt, f.s.now())
			if err != nil {
				return err
			}
			if c, _ := planRefusal(p); c == "" && p.step.Kind == judge.HandoffHanded {
				k := store.MachineCC{Machine: tgt.Target.Session.Machine, CC: tgt.Target.Session.CC}
				if !slices.Contains(out, k) {
					out = append(out, k)
				}
			}
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	slices.SortFunc(out, func(a, b store.MachineCC) int { return strings.Compare(a.Machine+"/"+a.CC, b.Machine+"/"+b.CC) })
	return out
}

// candidateConvs 는 후보의 대화 목록이다(기계/cc 순).
func candidateConvs(cs []ReceiverCandidate) []store.MachineCC {
	out := []store.MachineCC{}
	for _, c := range cs {
		out = append(out, store.MachineCC{Machine: c.Machine, CC: c.CC})
	}
	slices.SortFunc(out, func(a, b store.MachineCC) int { return strings.Compare(a.Machine+"/"+a.CC, b.Machine+"/"+b.CC) })
	return out
}

// 쥔 카드의 후보(넘기기 쓰기와 같은 받는 계정): 후보마다 그 대화로 넘긴 **뒤**의 받는 계정으로 거른다 - 다른 대화가 쥔 카드는 넘기면 쥠이 풀린다.
// 후보 목록은 같은 시점에서 올바른 풀기를 실은 넘기기가 받는 대상과 같다.
//   - 여러 계정: 소유자가 만든 카드를 alice 의 조정 대화(far)가 대기열로 집었다 - 소유자의 대화가 후보로 서고, 그 가운데 하나로 far 의 쥠을
//     풀고 넘기면 선다.
//   - 만든 계정 없는 카드를 소유자의 대화(sub)가 대기열로 집었다 - 풀면 알림이 어느 계정에도 안 가므로 후보가 없고, 넘기기도 409 target_unfit 이다.
func TestReceiversOfAHeldCardMatchTheHandoffWrite(t *testing.T) {
	f := newGateFixture(t)
	f.watch(t)
	for _, n := range []string{"proj", "sub", "root", "null", "far", "disp"} {
		f.beat(t, f.id[n])
	}
	far, sub, proj := f.id["far"], f.id["sub"], f.id["proj"]

	f.card(t, "held-x", "", true)
	rawExec(t, f.st, `UPDATE item SET created_by = 'owner' WHERE project = 'p' AND id = 'held-x'`)
	if _, err := f.s.Pick(auth.WithPrincipal(ctx(), auth.Principal{Kind: auth.KindDevice, AccountID: "alice", Role: auth.RoleMember, MachineID: "m2",
		DeviceToken: "th-a"}), PickInput{Project: "p", SessionID: far, ItemID: "held-x"}); err != nil {
		t.Fatal(err)
	}
	if c := liveClaimAt(t, f.st, "p", "held-x"); c.SessionID != far {
		t.Fatalf("전제: far 가 쥐어야 한다 %+v", c)
	}
	v, err := f.s.Receivers(ctx(), "p", "held-x")
	if err != nil {
		t.Fatal(err)
	}
	got, want := candidateConvs(v.Candidates), handoffAllowed(t, f, "held-x")
	if len(want) == 0 || !slices.Equal(got, want) {
		t.Fatalf("여러 계정 · 쥔 카드: 후보 %v, 넘기기가 받는 대상 %v", got, want)
	}
	if !slices.Contains(receiverNames(f, v.Candidates), "sub") {
		t.Fatalf("소유자의 대화 sub 가 후보에 없다 %v", receiverNames(f, v.Candidates))
	}
	if v.Hold == nil || v.Hold.Machine != "m2" || v.Hold.CC != "cc-f" { // 쥔 대화 전체 - 화면이 표지 아닌 대화로 「풀기」를 잰다
		t.Fatalf("쥠의 대화 %+v", v.Hold)
	}
	card := handCard(t, f.st, "held-x")
	card.Release = &HandoffRelease{Holder: v.Hold.Holder, Since: v.Hold.Since}
	if out, err := f.hand(ctx(), sub, "cc-s", "", card); err != nil || out.Result.Cards[0].Result != string(judge.HandoffHanded) ||
		out.Result.Cards[0].Released == nil {
		t.Fatalf("후보 sub 로 far 의 쥠을 풀고 넘기기: %+v %v", out.Result, err)
	}

	f.card(t, "held-none", "", true) // 만든 계정 없음
	f.pick(t, sub, "held-none")
	v, err = f.s.Receivers(ctx(), "p", "held-none")
	if err != nil {
		t.Fatal(err)
	}
	if got, want := candidateConvs(v.Candidates), handoffAllowed(t, f, "held-none"); len(got) != 0 || len(want) != 0 {
		t.Fatalf("만든 계정 없는 쥔 카드: 후보 %v · 넘기기가 받는 대상 %v - 둘 다 없어야 한다", got, want)
	}
	card = handCard(t, f.st, "held-none")
	card.Release = &HandoffRelease{Holder: v.Hold.Holder, Since: v.Hold.Since}
	_, err = f.hand(ctx(), proj, "cc-p", "", card)
	asConflict(t, "풀면 받는 계정이 없는 카드", err, CodeTargetUnfit)
}

// 닿음은 넘긴 뒤 계획기의 판정이다(judge.ReachesAfterHandoff): 루트의 하위 디렉토리에서 띄운 대화 · 띄운 자리를 모르는 루트 대화는 제한 없는
// 사다리 ①~⑤ 어디에도 안 서지만 넘기면 울린다 - 후보는 reachable(순서 칸 judge.RungOffLadder)이고, 그 대화로 넘긴 뒤 계획기 사다리가 그 대화다.
func TestReceiverReachMatchesThePlannerAfterHandoff(t *testing.T) {
	f := newGateFixture(t)
	f.watch(t)
	f.coord(t, "rootdocs", "r", "m", "cc-rd", strp("docs"))
	f.coord(t, "rootnull", "r", "m", "cc-rn", nil)
	proj := f.id["proj"]
	f.card(t, "reach", proj, true)
	for _, n := range []string{"proj", "rootdocs", "rootnull"} {
		f.beat(t, f.id[n])
	}
	v, err := f.s.Receivers(ctx(), "p", "reach")
	if err != nil {
		t.Fatal(err)
	}
	names := receiverNames(f, v.Candidates)
	for _, n := range []string{"rootdocs", "rootnull"} {
		i := slices.Index(names, n)
		if i < 0 {
			t.Fatalf("후보 %v 에 %s 가 없다", names, n)
		}
		if c := v.Candidates[i]; !c.Reachable || c.Rung != judge.RungOffLadder {
			t.Fatalf("%s 후보 %+v - 넘기면 닿는다(칸 밖 순서 %d)", n, c, judge.RungOffLadder)
		}
	}
	if _, err := f.hand(ctx(), f.id["rootdocs"], "cc-rd", "", handCard(t, f.st, "reach")); err != nil {
		t.Fatal(err)
	}
	if got, err := f.route(t, "reach"); err != nil || got != "1:rootdocs" {
		t.Fatalf("넘긴 뒤 계획기 사다리 %q %v, want 1:rootdocs", got, err)
	}
}

// 후보 대화 읽기의 상한은 마지막 관측 늦은 순으로 자른다 - 낡은 대화가 많아도 살아 있는 대화가 잘리지 않는다. 후보가 쥔 카드 좌표는 카드 프로젝트의 읽기 범위 안만 싣고 밖은 수만 남긴다.
func TestReceiverSessionsClipAfterTheLiveOnes(t *testing.T) {
	f := newAckFixture(t) // 기기 관측(watch) 없이 계정만 - 후보가 원장 세션 행 읽기 하나에서 온다
	proj, sub := f.id["proj"], f.id["sub"]
	f.card(t, "clip", proj, true)
	f.beat(t, proj)
	f.beat(t, sub)
	var stale []string
	for i := 0; i < store.ReceiverSessionMax+6; i++ {
		cc := fmt.Sprintf("cc-a%02d", i) // (기계, cc) 순이면 살아 있는 대화(cc-p · cc-s)보다 앞이다
		s, _, err := f.st.OpenSession(ctx(), "p", "m", "/w/"+cc, cc, cc, time.Time{})
		if err != nil {
			t.Fatal(err)
		}
		stale = append(stale, s.ID)
	}
	// 관측이 하나도 없는 대화는 넘길 수 없다(target_gone) - 상한 앞에서 빠져 잘림을 만들지 않는다.
	if v, err := f.s.Receivers(ctx(), "p", "clip"); err != nil || v.Truncated || !slices.Contains(receiverNames(f, v.Candidates), "sub") {
		t.Fatalf("관측 없는 대화 %d 개: 후보 %v 잘림 %v %v", len(stale), receiverNames(f, v.Candidates), v.Truncated, err)
	}
	for _, id := range stale {
		f.beat(t, id) // 예전에 관측됐다(곧 유예가 지난다)
	}
	f.clk.add(judge.AskerGrace + 3*time.Minute)
	f.beat(t, proj)
	f.beat(t, sub)
	rawExec(t, f.st, `INSERT INTO claim(project, item_id, session_id, at) VALUES ('q', 'card', '`+sub+`', '2026-01-01T00:00:00.000000Z')`)
	v, err := f.s.Receivers(ctx(), "p", "clip")
	if err != nil {
		t.Fatal(err)
	}
	i := slices.Index(receiverNames(f, v.Candidates), "sub")
	if i < 0 || !v.Truncated {
		t.Fatalf("후보 %v(잘림 %v) - 살아 있는 sub 가 서고 낡은 대화가 상한을 넘었다", receiverNames(f, v.Candidates), v.Truncated)
	}
	if c := v.Candidates[i]; len(c.Claims) != 0 || c.ClaimsOutOfScope != 1 {
		t.Fatalf("범위 밖 카드를 쥔 후보 %+v - 좌표 없이 수만", c)
	}
}

// 추천은 후보 상한에 잘리지 않는다 - 상한 밖이면 남는 마지막 자리로 올리고 나머지 순서는 그대로다.
func TestClipKeepsTheRecommended(t *testing.T) {
	mk := func(n int) []judge.ReceiverCandidate {
		out := make([]judge.ReceiverCandidate, n)
		for i := range out {
			out[i].Session = fmt.Sprintf("s%02d", i)
		}
		return out
	}
	sessions := func(cs []judge.ReceiverCandidate) string {
		var out []string
		for _, c := range cs {
			out = append(out, c.Session)
		}
		return strings.Join(out, ",")
	}
	for _, c := range []struct {
		n, rec, max int
		want        string
		wantRec     int
		clipped     bool
	}{
		{3, 1, 4, "s00,s01,s02", 1, false},
		{6, 1, 4, "s00,s01,s02,s03", 1, true},
		{6, 5, 4, "s00,s01,s02,s05", 3, true},
		{6, -1, 4, "s00,s01,s02,s03", -1, true},
		{6, 3, 4, "s00,s01,s02,s03", 3, true},
	} {
		got, rec, clipped := clipKeepingRecommended(mk(c.n), c.rec, c.max)
		if sessions(got) != c.want || rec != c.wantRec || clipped != c.clipped {
			t.Errorf("%+v: %s rec %d clipped %v", c, sessions(got), rec, clipped)
		}
	}
}
