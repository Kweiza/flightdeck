package service

import (
	"encoding/json"
	"errors"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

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
