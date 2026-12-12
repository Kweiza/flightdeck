package service

import (
	"context"
	"errors"
	"slices"
	"testing"
	"time"

	"github.com/kweiza/flightdeck/internal/board"
	"github.com/kweiza/flightdeck/internal/judge"
	"github.com/kweiza/flightdeck/internal/model"
	"github.com/kweiza/flightdeck/internal/store"
)

// 보드 답의 전달 상태(증분 043)를 실제 원장(PG)으로 잰다. 대화는 gateFixture 의 것이다 - proj(기계 m · cc-p, 소유자 기기 토큰 ownerDevice 의
// 세션 행), sub(기계 m · cc-s), far(기계 m2 · cc-f, farDevice).

// deliveryRow 는 전달 줄 하나의 원장 값이다.
type deliveryRow struct {
	id, machine, cc, state, receipt, choice string
	emits                                   int64
}

// deliveriesOf 는 카드 item 의 전달 줄 전부다(만든 순).
func deliveriesOf(t *testing.T, st *store.Store, item string) []deliveryRow {
	t.Helper()
	rows, err := st.DB().Query(`SELECT id, machine_id, cc_session_id, state, coalesce(receipt, ''), choice, emit_count FROM answer_delivery
		WHERE project = 'p' AND item_id = $1 ORDER BY created_at, state IN ('pending', 'emitted'), id`, item) // 같은 시각(멈춘 시험 시계)이면 덮인 줄이 먼저
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var out []deliveryRow
	for rows.Next() {
		var d deliveryRow
		if err := rows.Scan(&d.id, &d.machine, &d.cc, &d.state, &d.receipt, &d.choice, &d.emits); err != nil {
			t.Fatal(err)
		}
		out = append(out, d)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	return out
}

// oneDelivery 는 카드 item 의 전달 줄이 정확히 하나라고 단정하고 그것을 낸다.
func oneDelivery(t *testing.T, st *store.Store, item string) deliveryRow {
	t.Helper()
	ds := deliveriesOf(t, st, item)
	if len(ds) != 1 {
		t.Fatalf("%s 의 전달 줄 %d 개(want 1): %+v", item, len(ds), ds)
	}
	return ds[0]
}

func deliveryIn(id, sess, cc string) DeliveryInput {
	return DeliveryInput{ID: id, Session: sess, SessionCC: cc, Receipt: judge.ReceiptTranscript}
}

func asDeliveryRefusal(t *testing.T, what string, err error, code string) {
	t.Helper()
	var de *DeliveryRefusedError
	if !errors.As(err, &de) || de.Code != code {
		t.Fatalf("%s: %T %v, want %s", what, err, err, code)
	}
}

// deliveryIDs 는 asks 의 전달 목록 id 들이다.
func deliveryIDs(a *NoticeAsks) []string {
	out := []string{}
	for _, d := range a.Deliveries {
		out = append(out, d.ID)
	}
	return out
}

// 보드 고름은 그 차례의 물은 대화에 pending 한 줄을 같은 Tx 로 쓰고, 그 대화의 asks.deliveries 에만 실린다. 계정 알림의 손 확인은 전달 상태를
// 바꾸지 않는다 - 확인 뒤에도 같은 줄이 pending 으로 실린다. 보드 정정은 옛 줄을 덮고(superseded) 새 답의 줄 하나를 쓴다.
func TestBoardChoiceDeliversToTheAskerApartFromTheAccountAck(t *testing.T) {
	f := newAckFixture(t)
	proj, sub := f.id["proj"], f.id["sub"]
	f.askCard(t, "p", "d1", proj)
	f.beat(t, proj)
	f.beat(t, sub)
	f.chooseOn(t, "p", "d1", "가")
	d := oneDelivery(t, f.st, "d1")
	if d.machine != "m" || d.cc != "cc-p" || d.state != judge.DeliveryPending || d.choice != "가" || d.emits != 0 {
		t.Fatalf("보드 고름의 전달 줄 %+v, want 물은 대화(m, cc-p) · pending · 가", d)
	}
	asks := f.s.NoticeAsks(ownerDevice(), proj, "cc-p")
	if len(asks.Deliveries) != 1 || asks.DeliveriesTruncated {
		t.Fatalf("물은 대화의 deliveries %+v (잘림 %v)", asks.Deliveries, asks.DeliveriesTruncated)
	}
	if g := asks.Deliveries[0]; g.ID != d.id || g.Project != "p" || g.Item != "d1" || g.Choice != "가" || g.State != judge.DeliveryPending ||
		g.Title != "t-d1" || g.Closes || g.ChosenAt.IsZero() {
		t.Fatalf("전달 항목 %+v", g)
	}
	if other := f.s.NoticeAsks(ownerDevice(), sub, "cc-s"); len(other.Deliveries) != 0 {
		t.Fatalf("다른 대화(sub)에 전달이 실렸다: %+v", other.Deliveries)
	}

	// 계정 알림을 손으로 확인한다 - 그 계정의 알림 목록에서 빠져도 전달 줄은 그대로다.
	var nid int64
	if err := f.st.DB().QueryRow(`SELECT t.notification_id FROM notification_target t JOIN notification n ON n.id = t.notification_id
		WHERE n.project = 'p' AND n.item_id = 'd1' AND t.account_id = $1 AND t.acked_at IS NULL ORDER BY t.notification_id LIMIT 1`,
		store.OwnerAccountID).Scan(&nid); err != nil {
		t.Fatalf("전제: 보드 고름이 소유자 계정에 확인 안 한 알림을 남기지 않았다: %v", err)
	}
	if out, err := f.s.AckNotification(ownerDevice(), NotifyAckInput{ID: nid}); err != nil || out.Unchanged {
		t.Fatalf("손 확인 %+v %v", out, err)
	}
	if got := oneDelivery(t, f.st, "d1"); got != d {
		t.Fatalf("계정 알림 확인이 전달 줄을 바꿨다 %+v → %+v", d, got)
	}
	if again := f.s.NoticeAsks(ownerDevice(), proj, "cc-p"); len(again.Deliveries) != 1 || again.Deliveries[0].ID != d.id {
		t.Fatalf("손 확인 뒤 deliveries %v, want [%s] - 수령 전에는 다시 싣는다", deliveryIDs(again), d.id)
	}

	// 보드 정정 - 옛 답의 줄은 덮이고 새 답의 줄 하나.
	in := actInChoice("d1", board.ActCorrect, "나 (추천)", f.shownView(t, "d1"))
	if _, err := f.s.HumanAct(ctx(), in); err != nil {
		t.Fatalf("보드 정정: %v", err)
	}
	ds := deliveriesOf(t, f.st, "d1")
	if len(ds) != 2 || ds[0].state != judge.DeliverySuperseded || ds[1].state != judge.DeliveryPending || ds[1].choice != "나 (추천)" ||
		ds[1].cc != "cc-p" {
		t.Fatalf("정정 뒤 전달 줄 %+v, want 옛 줄 superseded · 새 답 pending", ds)
	}
}

// 물은 대화 자신의 채팅 답은 전달 줄을 안 쓰고(그 대화가 이미 답을 안다), 물은 대화가 없는 차례의 보드 고름도 안 쓴다(건넬 대화가 없다).
func TestDeliveryNeedsAnAskerOtherThanTheWriter(t *testing.T) {
	f := newAckFixture(t)
	proj := f.id["proj"]
	f.askCard(t, "p", "own", proj)
	f.askCard(t, "p", "none", "")
	f.beat(t, proj)
	if _, err := actResult(f.s.HumanAct(ownerDevice(), f.chatIn(t, "own", board.ActChoose, "가", proj, "cc-p", 1))); err != nil {
		t.Fatalf("물은 대화의 채팅 답: %v", err)
	}
	f.chooseOn(t, "p", "none", "가")
	for _, item := range []string{"own", "none"} {
		if ds := deliveriesOf(t, f.st, item); len(ds) != 0 {
			t.Errorf("%s 의 전달 줄 %+v, want 0", item, ds)
		}
	}
}

// 출력 시도 · 수령은 그 줄의 받을 대화만 쓴다: 증명이 안 서면 403(기기 토큰 아님 · 지난 cc), 같은 기계의 다른 대화 · 다른 기계의 대화 ·
// 없는 줄은 모두 404, 대화 칸이 없으면 400 이다. 거절은 원장을 안 쓴다.
func TestDeliveryReportsOnlyFromTheTargetConversation(t *testing.T) {
	f := newAckFixture(t)
	proj, sub, far := f.id["proj"], f.id["sub"], f.id["far"]
	f.askCard(t, "p", "d2", proj)
	f.beat(t, proj)
	f.chooseOn(t, "p", "d2", "가")
	d := oneDelivery(t, f.st, "d2")
	before := inboxLedger(t, f.st)
	for _, c := range []struct {
		name string
		ctx  context.Context
		in   DeliveryInput
		code string
	}{
		{"기기 토큰 아님", ctx(), deliveryIn(d.id, proj, "cc-p"), CodeDeliveryForbidden},
		{"지난 cc", ownerDevice(), deliveryIn(d.id, proj, "cc-old"), CodeDeliveryForbidden},
		{"남의 기계의 세션 행", farDevice(), deliveryIn(d.id, proj, "cc-p"), CodeDeliveryForbidden},
		{"같은 기계 다른 대화", ownerDevice(), deliveryIn(d.id, sub, "cc-s"), CodeDeliveryNotFound},
		{"다른 기계의 대화", farDevice(), deliveryIn(d.id, far, "cc-f"), CodeDeliveryNotFound},
		{"없는 줄", ownerDevice(), deliveryIn("000000000000", proj, "cc-p"), CodeDeliveryNotFound},
		{"대화 칸 없음", ownerDevice(), DeliveryInput{ID: d.id, Receipt: judge.ReceiptAction}, CodeDeliveryBadInput},
	} {
		_, err := f.s.DeliveryEmitted(c.ctx, c.in)
		asDeliveryRefusal(t, c.name+"(emitted)", err, c.code)
		_, err = f.s.DeliveryReceived(c.ctx, c.in)
		asDeliveryRefusal(t, c.name+"(received)", err, c.code)
	}
	bad := deliveryIn(d.id, proj, "cc-p")
	bad.Receipt = "guess"
	_, err := f.s.DeliveryReceived(ownerDevice(), bad)
	asDeliveryRefusal(t, "모르는 수령 근거", err, CodeDeliveryBadInput)
	if got := oneDelivery(t, f.st, "d2"); got != d {
		t.Fatalf("거절이 전달 줄을 바꿨다 %+v → %+v", d, got)
	}
	if after := inboxLedger(t, f.st); after != before {
		t.Fatalf("거절이 원장을 썼다(%s → %s)", before, after)
	}
}

// kanbanCardOf 는 칸반 한 장에서 카드 id 를 찾는다.
func kanbanCardOf(t *testing.T, s *Service, id string) KanbanCard {
	t.Helper()
	v, err := s.Kanban(ctx(), "p", 50)
	if err != nil {
		t.Fatal(err)
	}
	for _, f := range v.Derived.Failures {
		if f.Axis == axisDeliveries {
			t.Fatalf("전달 축을 못 읽었다: %+v", f)
		}
	}
	for _, c := range v.Cards {
		if c.ID == id {
			return c
		}
	}
	t.Fatalf("칸반에 %s 가 없다", id)
	return KanbanCard{}
}

// 출력 시도가 문턱(3)에 닿고 수령이 없으면 칸반 카드에 「전달 미확인」 표지가 선다(둘째까지는 없다). 수령하면 표지가 걷히고, 그 뒤의 출력
// 시도 · 같은 수령은 쓰기 0(unchanged)이다.
func TestDeliveryBadgeAfterThreeEmitsWithoutReceipt(t *testing.T) {
	f := newAckFixture(t)
	proj := f.id["proj"]
	f.askCard(t, "p", "d3", proj)
	f.beat(t, proj)
	f.chooseOn(t, "p", "d3", "가")
	d := oneDelivery(t, f.st, "d3")
	for i := 1; i <= judge.DeliveryBadgeEmits; i++ {
		if c := kanbanCardOf(t, f.s, "d3"); c.Delivery != nil {
			t.Fatalf("시도 %d 번에 표지가 섰다: %+v", i-1, c.Delivery)
		}
		out, err := f.s.DeliveryEmitted(ownerDevice(), deliveryIn(d.id, proj, "cc-p"))
		if err != nil || out.Unchanged || out.Delivery.State != judge.DeliveryEmitted || out.Delivery.EmitCount != int64(i) ||
			out.Delivery.LastEmitAt.IsZero() {
			t.Fatalf("시도 %d: %+v %v", i, out, err)
		}
	}
	c := kanbanCardOf(t, f.s, "d3")
	if c.Delivery == nil || c.Delivery.ID != d.id || c.Delivery.EmitCount != judge.DeliveryBadgeEmits || c.Delivery.LastEmitAt.IsZero() {
		t.Fatalf("시도 %d 번 뒤 표지 %+v", judge.DeliveryBadgeEmits, c.Delivery)
	}
	out, err := f.s.DeliveryReceived(ownerDevice(), deliveryIn(d.id, proj, "cc-p"))
	if err != nil || out.Unchanged || out.Delivery.State != judge.DeliveryReceived || out.Delivery.Receipt != judge.ReceiptTranscript ||
		out.Delivery.SettledAt.IsZero() || out.CloseSkipped != "" {
		t.Fatalf("수령 %+v %v", out, err)
	}
	if c := kanbanCardOf(t, f.s, "d3"); c.Delivery != nil {
		t.Fatalf("수령 뒤에도 표지 %+v", c.Delivery)
	}
	if it := f.itemOf(t, "d3"); it.State.Closed() {
		t.Fatalf("작업 카드(묻기 카드 아님)가 수령으로 닫혔다(%s)", it.State)
	}
	if asks := f.s.NoticeAsks(ownerDevice(), proj, "cc-p"); len(asks.Deliveries) != 0 {
		t.Fatalf("수령 뒤에도 deliveries 에 실렸다 %v", deliveryIDs(asks))
	}
	before := inboxLedger(t, f.st)
	row := oneDelivery(t, f.st, "d3")
	for _, do := range []func() (DeliveryResult, error){
		func() (DeliveryResult, error) {
			return f.s.DeliveryEmitted(ownerDevice(), deliveryIn(d.id, proj, "cc-p"))
		},
		func() (DeliveryResult, error) {
			return f.s.DeliveryReceived(ownerDevice(), deliveryIn(d.id, proj, "cc-p"))
		},
	} {
		if again, err := do(); err != nil || !again.Unchanged || again.Delivery.State != judge.DeliveryReceived {
			t.Fatalf("끝난 줄의 되풀이 %+v %v, want unchanged", again, err)
		}
	}
	if got := oneDelivery(t, f.st, "d3"); got != row || inboxLedger(t, f.st) != before {
		t.Fatalf("끝난 줄의 되풀이가 썼다 %+v → %+v", row, got)
	}
}

// askCardLabeled 는 프로젝트 p 의 사람 차례 카드에 꼬리표 extra 를 더해 연다(물은 대화 asker).
func (f *gateFixture) askCardLabeled(t *testing.T, id, asker string, extra ...string) {
	t.Helper()
	it := model.Item{Project: "p", ID: id, Title: "t-" + id, Body: askBody, CreatedSession: asker, CreatedAt: time.Now(),
		Labels: append([]string{judge.StatusHuman}, extra...), Assignee: "owner"}
	if err := f.st.AddItem(context.Background(), it); err != nil {
		t.Fatal(err)
	}
}

// 묻기 카드(src:chat-ask)의 수령은 카드 닫기와 한 Tx 다: 수령을 쓴 뒤 닫기 앞에서 끊기면 수령도 0(pending · 열림 그대로)이고, 끊김 없이 다시
// 보내면 closed · 닫힘이 함께 선다. 같은 수령을 또 보내면 쓰기 0 이다. 남이 쥔 묻기 카드는 닫지 않고 수령만 적는다(까닭을 싣는다).
func TestDeliveryReceiptClosesAnAskCardInOneTx(t *testing.T) {
	f := newAckFixture(t)
	proj := f.id["proj"]
	f.askCardLabeled(t, "ask", proj, board.SrcChatAsk)
	f.askCardLabeled(t, "held", proj, board.SrcChatAsk)
	f.beat(t, proj)
	f.chooseOn(t, "p", "ask", "가")
	f.chooseOn(t, "p", "held", "가")
	d := oneDelivery(t, f.st, "ask")
	if asks := f.s.NoticeAsks(ownerDevice(), proj, "cc-p"); len(asks.Deliveries) != 2 || !asks.Deliveries[0].Closes {
		t.Fatalf("묻기 카드의 전달 항목 %+v, want closes", asks.Deliveries)
	}

	reached := false
	f.s.deliveryCloseGap = func() error { reached = true; return errors.New("닫기 앞에서 끊김") }
	if _, err := f.s.DeliveryReceived(ownerDevice(), deliveryIn(d.id, proj, "cc-p")); err == nil || !reached {
		t.Fatalf("끊긴 수령이 성공했다(끼움 닿음 %v): %v", reached, err)
	}
	f.s.deliveryCloseGap = nil
	if got := oneDelivery(t, f.st, "ask"); got != d {
		t.Fatalf("끊긴 수령이 전달 줄을 남겼다 %+v → %+v", d, got)
	}
	if it := f.itemOf(t, "ask"); it.State.Closed() {
		t.Fatalf("끊긴 수령이 카드를 닫았다(%s)", it.State)
	}

	out, err := f.s.DeliveryReceived(ownerDevice(), deliveryIn(d.id, proj, "cc-p"))
	if err != nil || out.Unchanged || out.Delivery.State != judge.DeliveryClosed || out.CloseSkipped != "" {
		t.Fatalf("수령 %+v %v", out, err)
	}
	if it := f.itemOf(t, "ask"); it.State != model.ItemDone {
		t.Fatalf("수령 뒤 묻기 카드 %s, want done", it.State)
	}
	before := inboxLedger(t, f.st)
	if again, err := f.s.DeliveryReceived(ownerDevice(), deliveryIn(d.id, proj, "cc-p")); err != nil || !again.Unchanged ||
		again.Delivery.State != judge.DeliveryClosed {
		t.Fatalf("같은 수령의 되풀이 %+v %v", again, err)
	}
	if after := inboxLedger(t, f.st); after != before {
		t.Fatalf("같은 수령의 되풀이가 썼다(%s → %s)", before, after)
	}

	h := oneDelivery(t, f.st, "held")
	if _, err := f.st.ClaimItem(ctx(), "p", "held", proj, time.Time{}); err != nil {
		t.Fatal(err)
	}
	out, err = f.s.DeliveryReceived(ownerDevice(), deliveryIn(h.id, proj, "cc-p"))
	if err != nil || out.Delivery.State != judge.DeliveryReceived || out.CloseSkipped == "" {
		t.Fatalf("쥔 묻기 카드의 수령 %+v %v, want received + 까닭", out, err)
	}
	if it := f.itemOf(t, "held"); it.State.Closed() {
		t.Fatalf("쥔 묻기 카드가 닫혔다(%s)", it.State)
	}
}

// 보드 넘기기는 같은 Tx 에서 그 카드의 열린 전달 줄을 superseded 로 두고 새 받을 대화에 같은 답의 pending 한 줄을 쓴다(시도 수 0). 옛 대화의
// 늦은 수령은 409 delivery_superseded(쓰기 0), 옛 대화의 asks 에서 빠지고 새 대화의 asks 에 실린다.
func TestHandoffReassignsTheOpenDelivery(t *testing.T) {
	f := newAckFixture(t)
	proj, far := f.id["proj"], f.id["far"]
	f.askCard(t, "p", "d4", proj)
	f.beat(t, proj)
	f.beat(t, far)
	f.chooseOn(t, "p", "d4", "가")
	old := oneDelivery(t, f.st, "d4")
	if _, err := f.s.DeliveryEmitted(ownerDevice(), deliveryIn(old.id, proj, "cc-p")); err != nil {
		t.Fatal(err)
	}
	if _, err := f.hand(ctx(), far, "cc-f", "", handCard(t, f.st, "d4")); err != nil {
		t.Fatalf("넘기기: %v", err)
	}
	ds := deliveriesOf(t, f.st, "d4")
	if len(ds) != 2 || ds[0].id != old.id || ds[0].state != judge.DeliverySuperseded || ds[1].state != judge.DeliveryPending ||
		ds[1].machine != "m2" || ds[1].cc != "cc-f" || ds[1].choice != "가" || ds[1].emits != 0 {
		t.Fatalf("넘긴 뒤 전달 줄 %+v, want 옛 줄 superseded · (m2, cc-f) pending · 시도 0", ds)
	}
	var sameAct int
	if err := f.st.DB().QueryRow(`SELECT count(DISTINCT act_event_id) FROM answer_delivery WHERE item_id = 'd4'`).Scan(&sameAct); err != nil ||
		sameAct != 1 {
		t.Fatalf("넘긴 줄이 다른 고르기를 가리킨다(고르기 %d 개): %v", sameAct, err)
	}
	if a := f.s.NoticeAsks(ownerDevice(), proj, "cc-p"); len(a.Deliveries) != 0 {
		t.Fatalf("옛 대화의 deliveries %v, want 없음", deliveryIDs(a))
	}
	if a := f.s.NoticeAsks(farDevice(), far, "cc-f"); len(a.Deliveries) != 1 || a.Deliveries[0].ID != ds[1].id {
		t.Fatalf("새 대화의 deliveries %v, want [%s]", deliveryIDs(a), ds[1].id)
	}
	before := inboxLedger(t, f.st)
	_, err := f.s.DeliveryReceived(ownerDevice(), deliveryIn(old.id, proj, "cc-p"))
	asDeliveryRefusal(t, "덮인 줄의 늦은 수령", err, CodeDeliverySuperseded)
	if after := inboxLedger(t, f.st); after != before || !slices.Equal(deliveriesOf(t, f.st, "d4"), ds) {
		t.Fatalf("덮인 줄의 수령이 썼다(%s → %s)", before, after)
	}
	if out, err := f.s.DeliveryReceived(farDevice(), deliveryIn(ds[1].id, far, "cc-f")); err != nil ||
		out.Delivery.State != judge.DeliveryReceived {
		t.Fatalf("새 대화의 수령 %+v %v", out, err)
	}
}
