package service

import (
	"context"
	"errors"
	"fmt"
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
		_, err := deliveryEmitted(f.s, c.ctx, c.in)
		asDeliveryRefusal(t, c.name+"(emitted)", err, c.code)
		_, err = deliveryReceived(f.s, c.ctx, c.in)
		asDeliveryRefusal(t, c.name+"(received)", err, c.code)
	}
	bad := deliveryIn(d.id, proj, "cc-p")
	bad.Receipt = "guess"
	_, err := deliveryReceived(f.s, ownerDevice(), bad)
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
		out, err := deliveryEmitted(f.s, ownerDevice(), deliveryIn(d.id, proj, "cc-p"))
		if err != nil || out.Unchanged || out.Delivery.State != judge.DeliveryEmitted || out.Delivery.EmitCount != int64(i) ||
			out.Delivery.LastEmitAt.IsZero() {
			t.Fatalf("시도 %d: %+v %v", i, out, err)
		}
	}
	c := kanbanCardOf(t, f.s, "d3")
	if c.Delivery == nil || c.Delivery.ID != d.id || c.Delivery.EmitCount != judge.DeliveryBadgeEmits || c.Delivery.LastEmitAt.IsZero() {
		t.Fatalf("시도 %d 번 뒤 표지 %+v", judge.DeliveryBadgeEmits, c.Delivery)
	}
	out, err := deliveryReceived(f.s, ownerDevice(), deliveryIn(d.id, proj, "cc-p"))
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
			return deliveryEmitted(f.s, ownerDevice(), deliveryIn(d.id, proj, "cc-p"))
		},
		func() (DeliveryResult, error) {
			return deliveryReceived(f.s, ownerDevice(), deliveryIn(d.id, proj, "cc-p"))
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
	if _, err := deliveryReceived(f.s, ownerDevice(), deliveryIn(d.id, proj, "cc-p")); err == nil || !reached {
		t.Fatalf("끊긴 수령이 성공했다(끼움 닿음 %v): %v", reached, err)
	}
	f.s.deliveryCloseGap = nil
	if got := oneDelivery(t, f.st, "ask"); got != d {
		t.Fatalf("끊긴 수령이 전달 줄을 남겼다 %+v → %+v", d, got)
	}
	if it := f.itemOf(t, "ask"); it.State.Closed() {
		t.Fatalf("끊긴 수령이 카드를 닫았다(%s)", it.State)
	}

	out, err := deliveryReceived(f.s, ownerDevice(), deliveryIn(d.id, proj, "cc-p"))
	if err != nil || out.Unchanged || out.Delivery.State != judge.DeliveryClosed || out.CloseSkipped != "" {
		t.Fatalf("수령 %+v %v", out, err)
	}
	if it := f.itemOf(t, "ask"); it.State != model.ItemDone {
		t.Fatalf("수령 뒤 묻기 카드 %s, want done", it.State)
	}
	before := inboxLedger(t, f.st)
	if again, err := deliveryReceived(f.s, ownerDevice(), deliveryIn(d.id, proj, "cc-p")); err != nil || !again.Unchanged ||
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
	out, err = deliveryReceived(f.s, ownerDevice(), deliveryIn(h.id, proj, "cc-p"))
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
	if _, err := deliveryEmitted(f.s, ownerDevice(), deliveryIn(old.id, proj, "cc-p")); err != nil {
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
	_, err := deliveryReceived(f.s, ownerDevice(), deliveryIn(old.id, proj, "cc-p"))
	asDeliveryRefusal(t, "덮인 줄의 늦은 수령", err, CodeDeliverySuperseded)
	if after := inboxLedger(t, f.st); after != before || !slices.Equal(deliveriesOf(t, f.st, "d4"), ds) {
		t.Fatalf("덮인 줄의 수령이 썼다(%s → %s)", before, after)
	}
	if out, err := deliveryReceived(f.s, farDevice(), deliveryIn(ds[1].id, far, "cc-f")); err != nil ||
		out.Delivery.State != judge.DeliveryReceived {
		t.Fatalf("새 대화의 수령 %+v %v", out, err)
	}
}

// lastTurnOf 는 카드의 마지막 물은 차례(처음 진입 id - 전달 줄의 turn 과 수령 판정이 맞대는 값)다.
func lastTurnOf(t *testing.T, st *store.Store, project, item string) int64 {
	t.Helper()
	var turn int64
	if err := st.Tx(ctx(), func(tx *store.Tx) error {
		o, err := tx.LastAskedTurn(project, item)
		turn = o.Turn
		return err
	}); err != nil {
		t.Fatal(err)
	}
	return turn
}

// plantDelivery 는 카드 item(프로젝트 p)에 열린 전달 줄 하나를 원장에 바로 넣는다 - 서버 길로는 생기지 않는 꼴(이 판 앞 서버가 남긴 줄 ·
// 지난 차례의 줄 · 이미 받을 대화에 있는 줄)을 세운다. id 를 낸다.
func plantDelivery(t *testing.T, st *store.Store, id, item string, turn int64, machine, cc string) string {
	t.Helper()
	rawExec(t, st, fmt.Sprintf(`INSERT INTO answer_delivery(id, project, item_id, turn, act_event_id, judgment_id, choice, machine_id,
		cc_session_id, state, emit_count, created_at) VALUES ('%s', 'p', '%s', %d, 1, 'j-planted', '가', '%s', '%s', 'pending', 0,
		'2026-01-01T00:00:00.000000Z')`, id, item, turn, machine, cc))
	return id
}

// 새 고르기는 받을 대화와 무관하게 그 카드의 열린 줄을 모두 덮는다: 물은 대화 자신의 채팅 답(받을 대화 없음 - 새 줄을 안 쓴다)이어도, 그
// 카드에 먼저 열려 있던 줄은 덮이고 그 대화의 asks.deliveries 에서 빠진다(옛 답이 새 답 뒤에 계속 실리지 않게).
func TestNewChoiceSupersedesEveryOpenDeliveryOfTheCard(t *testing.T) {
	f := newAckFixture(t)
	proj := f.id["proj"]
	f.askCard(t, "p", "c1", proj)
	f.beat(t, proj)
	old := plantDelivery(t, f.st, "c1c1c1c1c1c1", "c1", lastTurnOf(t, f.st, "p", "c1"), "m", "cc-p")
	if a := f.s.NoticeAsks(ownerDevice(), proj, "cc-p"); !slices.Equal(deliveryIDs(a), []string{old}) {
		t.Fatalf("전제: 심은 줄이 물은 대화에 안 실린다 %v", deliveryIDs(a))
	}
	if _, err := actResult(f.s.HumanAct(ownerDevice(), f.chatIn(t, "c1", board.ActChoose, "가", proj, "cc-p", 1))); err != nil {
		t.Fatalf("물은 대화의 채팅 답: %v", err)
	}
	if d := oneDelivery(t, f.st, "c1"); d.id != old || d.state != judge.DeliverySuperseded {
		t.Fatalf("새 고르기 뒤 옛 줄 %+v, want %s superseded(새 줄 없음)", d, old)
	}
	if a := f.s.NoticeAsks(ownerDevice(), proj, "cc-p"); len(a.Deliveries) != 0 {
		t.Fatalf("새 고르기 뒤에도 옛 답이 실린다 %v", deliveryIDs(a))
	}
}

// (리뷰 재현 b) 보드 답이 닿기 전에 같은 카드를 다시 물으면(새 차례) 옛 답의 줄은 차례 진입과 같은 Tx 에서 덮이고, 옛 줄의 늦은 수령은 409 ·
// 닫기 0 이다 - 다시 물은 묻기 카드가 낡은 답의 수령으로 닫히지 않는다. 덮이지 않고 열린 채 남은 지난 차례의 줄(이 판 앞 서버가 남긴 꼴)도
// 수령 판정이 줄의 차례를 지금 물은 차례와 맞대 409 · 닫기 0 이다.
func TestReaskSupersedesTheOldAnswersDelivery(t *testing.T) {
	f := newAckFixture(t)
	proj := f.id["proj"]
	f.askCardLabeled(t, "rb", proj, board.SrcChatAsk)
	f.beat(t, proj)
	f.chooseOn(t, "p", "rb", "가")
	old := oneDelivery(t, f.st, "rb")
	for _, l := range []string{judge.StatusHumanDone, judge.StatusHuman} { // 조정자의 다시 묻기
		if _, err := f.s.SetLabels(sharedCtx(), LabelInput{Project: "p", ItemID: "rb", Add: []string{l}}); err != nil {
			t.Fatalf("다시 묻기: %v", err)
		}
	}
	if d := oneDelivery(t, f.st, "rb"); d.id != old.id || d.state != judge.DeliverySuperseded {
		t.Fatalf("다시 묻기 뒤 옛 답의 줄 %+v, want superseded", d)
	}
	if a := f.s.NoticeAsks(ownerDevice(), proj, "cc-p"); len(a.Deliveries) != 0 {
		t.Fatalf("다시 묻기 뒤에도 옛 답이 실린다 %v", deliveryIDs(a))
	}
	before := deliveriesOf(t, f.st, "rb")
	_, err := deliveryReceived(f.s, ownerDevice(), deliveryIn(old.id, proj, "cc-p"))
	asDeliveryRefusal(t, "다시 물은 뒤 옛 줄의 수령", err, CodeDeliverySuperseded)
	if it := f.itemOf(t, "rb"); it.State.Closed() || !slices.Equal(deliveriesOf(t, f.st, "rb"), before) {
		t.Fatalf("옛 줄의 수령이 썼다(카드 %s)", it.State)
	}

	// 지난 차례의 줄이 열린 채 남았다(이 판 앞 서버) - 수령은 줄의 차례로 거절한다.
	rawExec(t, f.st, `UPDATE answer_delivery SET state = 'pending', settled_at = NULL WHERE id = '`+old.id+`'`)
	if n := countRows(t, f.st, `SELECT count(*) FROM answer_delivery WHERE id = $1 AND turn <> $2`, old.id, lastTurnOf(t, f.st, "p", "rb")); n != 1 {
		t.Fatal("전제: 옛 줄의 차례가 다시 물은 카드의 지금 차례와 다르지 않다")
	}
	_, err = deliveryReceived(f.s, ownerDevice(), deliveryIn(old.id, proj, "cc-p"))
	asDeliveryRefusal(t, "열린 채 남은 지난 차례 줄의 수령", err, CodeDeliverySuperseded)
	if it := f.itemOf(t, "rb"); it.State.Closed() {
		t.Fatalf("지난 차례 줄의 수령이 다시 물은 카드를 닫았다(%s)", it.State)
	}
	if d := oneDelivery(t, f.st, "rb"); d.state != judge.DeliveryPending || d.receipt != "" {
		t.Fatalf("거절한 수령이 줄을 썼다 %+v", d)
	}
}

// (리뷰 재현 a) 보드 답이 물은 대화에 닿기 전에 그 대화가 채팅으로 정정하면(새 차례 + 그 대화의 답 - 받을 대화 없음) 옛 보드 답의 줄은 덮이고
// 새 줄은 없다 - 그 대화의 asks.deliveries 에 옛 답이 남지 않는다.
func TestChatCorrectionSupersedesTheBoardAnswersDelivery(t *testing.T) {
	f := newAckFixture(t)
	proj := f.id["proj"]
	f.askCard(t, "p", "ra", proj)
	f.beat(t, proj)
	f.chooseOn(t, "p", "ra", "가")
	old := oneDelivery(t, f.st, "ra")
	out, err := actResult(f.s.HumanAct(ownerDevice(), f.chatIn(t, "ra", board.ActCorrect, "나 (추천)", proj, "cc-p", 1)))
	if err != nil || out.Outcome != OutcomeCorrected {
		t.Fatalf("물은 대화의 채팅 정정 %+v: %v", out, err)
	}
	if d := oneDelivery(t, f.st, "ra"); d.id != old.id || d.state != judge.DeliverySuperseded {
		t.Fatalf("채팅 정정 뒤 옛 보드 답의 줄 %+v, want superseded(새 줄 없음)", d)
	}
	if a := f.s.NoticeAsks(ownerDevice(), proj, "cc-p"); len(a.Deliveries) != 0 {
		t.Fatalf("채팅 정정 뒤에도 옛 보드 답이 실린다 %v", deliveryIDs(a))
	}
}

// 넘기기는 넘긴 차례의 줄만 새 대화로 옮긴다: 지난 차례의 열린 줄(이 판 앞 서버가 남긴 꼴)은 덮고 옮기지 않는다.
func TestHandoffMovesOnlyTheHandedTurnsDelivery(t *testing.T) {
	f := newAckFixture(t)
	proj, far := f.id["proj"], f.id["far"]
	f.askCard(t, "p", "h1", proj)
	f.beat(t, proj)
	f.beat(t, far)
	f.chooseOn(t, "p", "h1", "가")
	cur := oneDelivery(t, f.st, "h1")
	turn := lastTurnOf(t, f.st, "p", "h1")
	stale := plantDelivery(t, f.st, "5a1e05a1e05a", "h1", turn+1000, "m", "cc-p")
	if _, err := f.hand(ctx(), far, "cc-f", "", handCard(t, f.st, "h1")); err != nil {
		t.Fatalf("넘기기: %v", err)
	}
	open := 0
	for _, d := range deliveriesOf(t, f.st, "h1") {
		switch {
		case d.id == stale || d.id == cur.id:
			if d.state != judge.DeliverySuperseded {
				t.Errorf("넘긴 뒤 옛 줄 %+v, want superseded", d)
			}
		case judge.DeliveryOpen(d.state):
			open++
			if d.machine != "m2" || d.cc != "cc-f" || d.choice != "가" {
				t.Errorf("넘긴 줄 %+v, want (m2, cc-f) · 가", d)
			}
		}
	}
	var turns []int64
	rows, err := f.st.DB().Query(`SELECT turn FROM answer_delivery WHERE item_id = 'h1' AND state IN ('pending', 'emitted')`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	for rows.Next() {
		var v int64
		if err := rows.Scan(&v); err != nil {
			t.Fatal(err)
		}
		turns = append(turns, v)
	}
	if open != 1 || !slices.Equal(turns, []int64{turn}) {
		t.Fatalf("넘긴 뒤 열린 줄 %d 개 · 차례 %v, want 넘긴 차례(%d)의 한 줄", open, turns, turn)
	}
}

// 넘기기의 받을 대화에 이미 열린 줄은 그대로다 - 같은 id · 같은 출력 시도 수(덮고 다시 넣지 않는다).
func TestHandoffKeepsTheLineAlreadyAtTheNewAsker(t *testing.T) {
	f := newAckFixture(t)
	proj, far := f.id["proj"], f.id["far"]
	f.askCard(t, "p", "h2", proj)
	f.beat(t, proj)
	f.beat(t, far)
	f.chooseOn(t, "p", "h2", "가")
	d := oneDelivery(t, f.st, "h2")
	rawExec(t, f.st, `UPDATE answer_delivery SET machine_id = 'm2', cc_session_id = 'cc-f' WHERE id = '`+d.id+`'`)
	if out, err := deliveryEmitted(f.s, farDevice(), deliveryIn(d.id, far, "cc-f")); err != nil || out.Delivery.EmitCount != 1 {
		t.Fatalf("전제: 받을 대화의 출력 시도 %+v %v", out, err)
	}
	if _, err := f.hand(ctx(), far, "cc-f", "", handCard(t, f.st, "h2")); err != nil {
		t.Fatalf("넘기기: %v", err)
	}
	if got := oneDelivery(t, f.st, "h2"); got.id != d.id || got.state != judge.DeliveryEmitted || got.emits != 1 || got.cc != "cc-f" {
		t.Fatalf("받을 대화에 있던 줄 %+v, want 같은 id %s · emitted · 시도 1", got, d.id)
	}
}

// 이동의 잇기는 차례(처음 진입 id)를 이으므로 그 차례의 아직 안 닿은 답은 덮이지 않고 옮긴 자리에서 수령으로 끝난다. 지난 차례의 열린 줄은
// 이동과 같은 Tx 에서 덮인다.
func TestMoveKeepsTheSameTurnsDelivery(t *testing.T) {
	f := newAckFixture(t)
	proj := f.id["proj"]
	f.askCard(t, "p", "mv", proj)
	f.beat(t, proj)
	f.chooseOn(t, "p", "mv", "가")
	d := oneDelivery(t, f.st, "mv")
	stale := plantDelivery(t, f.st, "5a1e05a1e05a", "mv", lastTurnOf(t, f.st, "p", "mv")+1000, "m", "cc-p") // 지난 차례의 열린 줄(이 판 앞 서버)
	if _, err := f.s.MoveItem(ctx(), MoveInput{Project: "p", ItemID: "mv", To: "q"}); err != nil {
		t.Fatalf("옮기기: %v", err)
	}
	var project, state string
	if err := f.st.DB().QueryRow(`SELECT project, state FROM answer_delivery WHERE id = $1`, d.id).Scan(&project, &state); err != nil ||
		project != "q" || state != judge.DeliveryPending {
		t.Fatalf("옮긴 뒤 줄 (%s, %s) %v, want (q, pending)", project, state, err)
	}
	if err := f.st.DB().QueryRow(`SELECT state FROM answer_delivery WHERE id = $1`, stale).Scan(&state); err != nil ||
		state != judge.DeliverySuperseded {
		t.Fatalf("옮긴 뒤 지난 차례의 줄 %s %v, want superseded", state, err)
	}
	if out, err := deliveryReceived(f.s, ownerDevice(), deliveryIn(d.id, proj, "cc-p")); err != nil ||
		out.Delivery.State != judge.DeliveryReceived {
		t.Fatalf("옮긴 자리의 수령 %+v %v", out, err)
	}
}

// asks.deliveries 는 상한(judge.AsksCap)까지 싣고, 넘치면 잘림 표지를 세운다(상한과 같은 수는 잘림이 아니다).
func TestNoticeAsksClipsDeliveriesAtTheCap(t *testing.T) {
	f := newAckFixture(t)
	proj := f.id["proj"]
	f.beat(t, proj)
	for i := range judge.AsksCap + 1 {
		id := fmt.Sprintf("cap%d", i)
		f.askCard(t, "p", id, proj)
		f.chooseOn(t, "p", id, "가")
		a := f.s.NoticeAsks(ownerDevice(), proj, "cc-p")
		want, trunc := min(i+1, judge.AsksCap), i+1 > judge.AsksCap
		if len(a.Deliveries) != want || a.DeliveriesTruncated != trunc {
			t.Fatalf("줄 %d 개일 때 deliveries %d 개 · 잘림 %v, want %d · %v", i+1, len(a.Deliveries), a.DeliveriesTruncated, want, trunc)
		}
	}
}

// deliveryEmitted · deliveryReceived 는 멱등 키 없는 보고의 결과다(업무 Tx 멱등의 재생 몫은 TestDeliveryReportIdempotentInTheTx).
func deliveryEmitted(s *Service, ctx context.Context, in DeliveryInput) (DeliveryResult, error) {
	out, err := s.DeliveryEmitted(ctx, in)
	return out.Result, err
}

func deliveryReceived(s *Service, ctx context.Context, in DeliveryInput) (DeliveryResult, error) {
	out, err := s.DeliveryReceived(ctx, in)
	return out.Result, err
}

// 전달 보고의 멱등은 업무 Tx 가 정본이다(/act 와 같은 꼴): 같은 키 · 같은 요청은 첫 응답 바이트 재생이고 시도 수를 두 번 세지 않는다, 같은
// 키의 다른 요청은 409, 재생도 지금 대화 증명(deliveryOfMine)을 먼저 지난다 - 증명이 안 서는 주체의 같은 키는 옛 성공이 아니라 403 이다.
func TestDeliveryReportIdempotentInTheTx(t *testing.T) {
	f := newAckFixture(t)
	proj := f.id["proj"]
	f.askCard(t, "p", "di", proj)
	f.beat(t, proj)
	f.chooseOn(t, "p", "di", "가")
	d := oneDelivery(t, f.st, "di")
	in := deliveryIn(d.id, proj, "cc-p")
	in.Idem = TxIdem{Key: "k-emit", FP: "fp-emit", ContentType: "application/json; charset=utf-8", TTL: time.Hour, Max: 64}
	first, err := f.s.DeliveryEmitted(ownerDevice(), in)
	if err != nil || first.Replayed || first.Result.Delivery.EmitCount != 1 {
		t.Fatalf("첫 출력 시도 %+v %v", first, err)
	}
	again, err := f.s.DeliveryEmitted(ownerDevice(), in)
	if err != nil || !again.Replayed || string(again.Body) != string(first.Body) || again.Status != first.Status {
		t.Fatalf("같은 키의 재시도 %+v %v - 첫 응답 바이트 재생이어야 한다", again, err)
	}
	if got := oneDelivery(t, f.st, "di"); got.emits != 1 {
		t.Fatalf("같은 키 두 번에 시도 수 %d, want 1", got.emits)
	}
	other := in
	other.Idem.FP = "fp-other"
	var ce *HumanActConflictError
	if _, err := f.s.DeliveryEmitted(ownerDevice(), other); !errors.As(err, &ce) || ce.Code != CodeIdempotencyConflict {
		t.Fatalf("같은 키 · 다른 요청 %T %v, want idempotency_conflict", err, err)
	}
	if _, err := f.s.DeliveryEmitted(farDevice(), in); err == nil {
		t.Fatal("증명이 안 서는 주체의 같은 키가 옛 성공을 재생했다")
	} else {
		asDeliveryRefusal(t, "남의 기계의 같은 키", err, CodeDeliveryForbidden)
	}
	rin := in
	rin.Idem = TxIdem{Key: "k-recv", FP: "fp-recv", ContentType: "application/json; charset=utf-8", TTL: time.Hour, Max: 64}
	got, err := f.s.DeliveryReceived(ownerDevice(), rin)
	if err != nil || got.Replayed || got.Result.Delivery.State != judge.DeliveryReceived {
		t.Fatalf("수령 %+v %v", got, err)
	}
	re, err := f.s.DeliveryReceived(ownerDevice(), rin)
	if err != nil || !re.Replayed || string(re.Body) != string(got.Body) || re.Result.Unchanged {
		t.Fatalf("같은 키의 수령 재시도 %+v %v - 첫 응답(unchanged 아님) 재생이어야 한다", re, err)
	}
}

// 카드가 dropped 로 닫히는 길은 그 카드의 열린 전달 줄을 같은 Tx 로 덮는다: 보드에서 고른 답이 전달을 기다리는 묻기 카드를 사람이 보드
// [폐기]로 닫으면(세션의 finish(dropped) 거절과 달리 통과한다 - 사람 판단) 그 줄은 superseded 이고, 물은 대화의 asks.deliveries 에서 빠져
// 다음 프롬프트에 「[fd 보드 답]」이 안 실린다. 늦은 수령은 409 delivery_superseded, 출력 시도는 쓰기 0 이다. 세션의 finish(dropped)로
// 닫는 작업 카드도 같다. done 으로 닫은 카드의 줄은 그대로 열려 있다(받으면 closed - 지금 규칙).
func TestDroppingACardSupersedesItsOpenDelivery(t *testing.T) {
	f := newAckFixture(t)
	proj := f.id["proj"]
	f.askCardLabeled(t, "ask", proj, board.SrcChatAsk)
	f.askCard(t, "p", "work", proj)
	f.askCard(t, "p", "kept", proj)
	f.beat(t, proj)
	for _, id := range []string{"ask", "work", "kept"} {
		f.chooseOn(t, "p", id, "가")
	}
	ask, work, kept := oneDelivery(t, f.st, "ask"), oneDelivery(t, f.st, "work"), oneDelivery(t, f.st, "kept")
	if a := f.s.NoticeAsks(ownerDevice(), proj, "cc-p"); len(a.Deliveries) != 3 {
		t.Fatalf("전제: 세 카드의 답이 물은 대화에 실려야 한다 %v", deliveryIDs(a))
	}

	if _, err := f.s.DropItem(ctx(), DropInput{Project: "p", ItemID: "ask", Reason: "필요 없어졌다", ExpectedState: "open"}); err != nil {
		t.Fatalf("보드 [폐기]: %v", err)
	}
	if it := f.itemOf(t, "ask"); it.State != model.ItemDropped {
		t.Fatalf("보드 [폐기] 뒤 묻기 카드 %s, want dropped", it.State)
	}
	if got := oneDelivery(t, f.st, "ask"); got.id != ask.id || got.state != judge.DeliverySuperseded {
		t.Fatalf("보드 [폐기] 뒤 전달 줄 %+v, want %s superseded", got, ask.id)
	}
	if a := f.s.NoticeAsks(ownerDevice(), proj, "cc-p"); slices.Contains(deliveryIDs(a), ask.id) {
		t.Fatalf("폐기한 카드의 답이 아직 물은 대화에 실린다 %v", deliveryIDs(a))
	}
	_, err := deliveryReceived(f.s, ownerDevice(), deliveryIn(ask.id, proj, "cc-p"))
	asDeliveryRefusal(t, "폐기한 카드 줄의 늦은 수령", err, CodeDeliverySuperseded)
	if out, err := deliveryEmitted(f.s, ownerDevice(), deliveryIn(ask.id, proj, "cc-p")); err != nil || !out.Unchanged ||
		out.Delivery.State != judge.DeliverySuperseded {
		t.Fatalf("폐기한 카드 줄의 출력 시도 %+v %v, want unchanged superseded", out, err)
	}

	if _, err := f.s.Finish(ctx(), FinishInput{Project: "p", SessionID: proj, ItemID: "work", Outcome: model.ItemDropped, Title: "t",
		Body: "버린다", CloseReason: "뜻을 잃었다"}); err != nil {
		t.Fatalf("작업 카드의 finish(dropped): %v", err)
	}
	if got := oneDelivery(t, f.st, "work"); got.id != work.id || got.state != judge.DeliverySuperseded {
		t.Fatalf("finish(dropped) 뒤 전달 줄 %+v, want %s superseded", got, work.id)
	}

	if _, err := f.s.Finish(ctx(), FinishInput{Project: "p", SessionID: proj, ItemID: "kept", Outcome: model.ItemDone, Title: "t",
		Body: "끝냈다"}); err != nil {
		t.Fatalf("작업 카드의 finish(done): %v", err)
	}
	if got := oneDelivery(t, f.st, "kept"); got != kept {
		t.Fatalf("done 마무리가 전달 줄을 바꿨다 %+v → %+v", kept, got)
	}
	if a := f.s.NoticeAsks(ownerDevice(), proj, "cc-p"); !slices.Equal(deliveryIDs(a), []string{kept.id}) {
		t.Fatalf("마무리 뒤 물은 대화의 deliveries %v, want [%s]", deliveryIDs(a), kept.id)
	}
}

// 폐기한 카드에는 새 전달 줄이 안 생긴다: 보드 [정정]은 폐기한 카드에도 기록되지만(고른 답이 바뀐다) 받을 대화에 건네지 않는다 - 넣는 자리
// (store 의 insertDelivery)가 같은 Tx 에서 카드 상태를 다시 읽는다.
func TestCorrectionOnADroppedCardEnqueuesNoDelivery(t *testing.T) {
	f := newAckFixture(t)
	proj := f.id["proj"]
	f.askCard(t, "p", "dr", proj)
	f.beat(t, proj)
	f.chooseOn(t, "p", "dr", "가")
	before := oneDelivery(t, f.st, "dr")
	if _, err := f.s.DropItem(ctx(), DropInput{Project: "p", ItemID: "dr", Reason: "필요 없어졌다", ExpectedState: "open"}); err != nil {
		t.Fatalf("보드 [폐기]: %v", err)
	}
	if _, err := f.s.HumanAct(ctx(), actInChoice("dr", board.ActCorrect, "나 (추천)", f.shownView(t, "dr"))); err != nil {
		t.Fatalf("폐기한 카드의 보드 정정: %v", err)
	}
	if v := f.shownView(t, "dr"); v.Chosen != "나 (추천)" {
		t.Fatalf("폐기한 카드의 정정이 기록되지 않았다(고른 값 %q)", v.Chosen)
	}
	if got := oneDelivery(t, f.st, "dr"); got.id != before.id || got.state != judge.DeliverySuperseded {
		t.Fatalf("폐기한 카드의 정정 뒤 전달 줄 %+v, want 옛 줄 superseded 하나뿐", deliveriesOf(t, f.st, "dr"))
	}
	if a := f.s.NoticeAsks(ownerDevice(), proj, "cc-p"); len(a.Deliveries) != 0 {
		t.Fatalf("폐기한 카드의 답이 물은 대화에 실렸다 %v", deliveryIDs(a))
	}
}

// 폐기 닫기가 열린 줄을 덮기 전(44)에 폐기된 카드의 열린 줄은 읽기에서 빠지고(물은 대화의 asks.deliveries · 보드의 전달 미확인 칩), 출력
// 시도 · 수령 보고는 409 delivery_superseded 로 거절한다(쓰기 0). 옛 꼴은 원장에 직접 만든다(카드 상태만 dropped, 줄은 열린 그대로).
func TestOpenDeliveryOfAnAlreadyDroppedCardIsNotDelivered(t *testing.T) {
	f := newAckFixture(t)
	proj := f.id["proj"]
	f.askCardLabeled(t, "old", proj, board.SrcChatAsk)
	f.askCard(t, "p", "live", proj)
	f.beat(t, proj)
	f.chooseOn(t, "p", "old", "가")
	f.chooseOn(t, "p", "live", "가")
	old, live := oneDelivery(t, f.st, "old"), oneDelivery(t, f.st, "live")
	for i := 0; i < judge.DeliveryBadgeEmits; i++ {
		for _, id := range []string{old.id, live.id} {
			if _, err := deliveryEmitted(f.s, ownerDevice(), deliveryIn(id, proj, "cc-p")); err != nil {
				t.Fatalf("전제: 출력 시도 %v", err)
			}
		}
	}
	rawExec(t, f.st, `UPDATE item SET state = 'dropped', close_reason = '옛 판의 폐기', closed_at = '2026-01-02T00:00:00.000000Z'
		WHERE project = 'p' AND id = 'old'`)
	row := oneDelivery(t, f.st, "old")
	if row.state != judge.DeliveryEmitted {
		t.Fatalf("전제: 옛 꼴은 폐기한 카드에 열린 줄이다 %+v", row)
	}
	if a := f.s.NoticeAsks(ownerDevice(), proj, "cc-p"); !slices.Equal(deliveryIDs(a), []string{live.id}) {
		t.Fatalf("물은 대화의 deliveries %v, want [%s] - 폐기한 카드의 줄은 빠진다", deliveryIDs(a), live.id)
	}
	badges, err := f.st.UnconfirmedDeliveries(ctx(), "p", []string{"old", "live"})
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := badges["old"]; ok || badges["live"].ID != live.id {
		t.Fatalf("전달 미확인 칩 %+v, want live 만", badges)
	}
	_, err = deliveryEmitted(f.s, ownerDevice(), deliveryIn(old.id, proj, "cc-p"))
	asDeliveryRefusal(t, "폐기한 카드 열린 줄의 출력 시도", err, CodeDeliverySuperseded)
	_, err = deliveryReceived(f.s, ownerDevice(), deliveryIn(old.id, proj, "cc-p"))
	asDeliveryRefusal(t, "폐기한 카드 열린 줄의 수령", err, CodeDeliverySuperseded)
	if got := oneDelivery(t, f.st, "old"); got != row {
		t.Fatalf("거절한 보고가 줄을 바꿨다 %+v → %+v", row, got)
	}
	if it := f.itemOf(t, "old"); it.State != model.ItemDropped {
		t.Fatalf("거절한 수령이 카드를 바꿨다(%s)", it.State)
	}
}

// leaveWindow 는 기계 m 의 대화 cc-p(카드 left)를 한 창에 띄운 뒤 같은 창에 대화 cc-s(카드 next)를 띄워, cc-p 의 방문을 떠난 방문으로 만든다.
// 돌려주는 것은 cc-p 방문의 떠난 뒤 신호 순번을 읽는 함수다(없으면 0).
func leaveWindow(t *testing.T, st *store.Store, left, next string) func() int64 {
	t.Helper()
	const win = "w0000000000000dd1"
	var cred string
	if err := st.Tx(ownerDevice(), func(tx *store.Tx) error {
		e, err := tx.EnterWindow(left, store.LaunchWindow{Window: win}, time.Now())
		if err != nil {
			return err
		}
		cred = e.Cred
		_, err = tx.EnterWindow(next, store.LaunchWindow{Window: win, Cred: cred}, time.Now())
		return err
	}); err != nil {
		t.Fatal(err)
	}
	if cred == "" {
		t.Fatal("전제: 첫 띄움이 증표를 못 받았다")
	}
	return func() int64 {
		return int64(countRows(t, st, `SELECT COALESCE(max(last_signal_seq), 0) FROM conversation_visit WHERE cc_session_id = 'cc-p' AND left_seq IS NOT NULL`))
	}
}

// 전달 보고(출력 시도 · 수령)는 대화를 증명한 쓰기라 그 대화가 창을 떠난 뒤면 떠난 뒤 신호로도 센다(넘겨받기의 holder_signaled 재료) -
// 보낸 실행이 그 대화일 때(Reporter = session_cc)만, 실제로 바뀐 것이 있을 때만이다. 기기 훑기가 다른 대화(cc-s)의 실행에서 대신 보낸
// 것 · 보낸 대화를 안 밝힌 옛 클라이언트의 것은 바뀌어도 안 센다. 같은 키의 재생 · 끝난 줄의 되풀이(Unchanged)는 표시를 다시 올리지 않는다.
func TestDeliveryReportsCountAsWritesAfterLeave(t *testing.T) {
	f := newAckFixture(t)
	proj, sub := f.id["proj"], f.id["sub"]
	f.askCard(t, "p", "dl", proj)
	f.beat(t, proj)
	f.chooseOn(t, "p", "dl", "가")
	sig := leaveWindow(t, f.st, proj, sub)
	if n := sig(); n != 0 {
		t.Fatalf("전제: 떠난 직후 신호 순번 %d", n)
	}
	id := oneDelivery(t, f.st, "dl").id
	for _, reporter := range []string{"cc-s", ""} {
		on := deliveryIn(id, proj, "cc-p")
		on.Reporter = reporter
		if out, err := deliveryEmitted(f.s, ownerDevice(), on); err != nil || out.Unchanged {
			t.Fatalf("보낸 대화 %q 의 출력 시도 = unchanged %v %v", reporter, out.Unchanged, err)
		}
		if n := sig(); n != 0 {
			t.Fatalf("보낸 대화 %q(쓰기의 대화 아님)의 출력 시도가 떠난 뒤 쓰기로 섰다(순번 %d)", reporter, n)
		}
	}
	in := deliveryIn(id, proj, "cc-p")
	in.Reporter = "cc-p"
	in.Idem = TxIdem{Key: "k-e", FP: "fp-e", ContentType: "application/json; charset=utf-8", TTL: time.Hour, Max: 64}
	if _, err := f.s.DeliveryEmitted(ownerDevice(), in); err != nil {
		t.Fatal(err)
	}
	emitted := sig()
	if emitted == 0 {
		t.Fatal("떠난 대화의 출력 시도가 떠난 뒤 쓰기로 안 섰다")
	}
	if out, err := f.s.DeliveryEmitted(ownerDevice(), in); err != nil || !out.Replayed || sig() != emitted {
		t.Fatalf("같은 키 재생 = %+v %v · 순번 %d → %d - 재생은 표시를 안 올린다", out.Replayed, err, emitted, sig())
	}
	rin := deliveryIn(in.ID, proj, "cc-p")
	rin.Receipt, rin.Reporter = "transcript", "cc-p"
	if _, err := deliveryReceived(f.s, ownerDevice(), rin); err != nil {
		t.Fatal(err)
	}
	received := sig()
	if received <= emitted {
		t.Fatalf("떠난 대화의 수령 = 순번 %d(출력 시도 %d) - 더 늦은 순번이어야 한다", received, emitted)
	}
	if out, err := deliveryEmitted(f.s, ownerDevice(), deliveryIn(in.ID, proj, "cc-p")); err != nil || !out.Unchanged || sig() != received {
		t.Fatalf("끝난 줄의 출력 시도 = unchanged %v %v · 순번 %d → %d", out.Unchanged, err, received, sig())
	}
}

// 채팅 답도 대화를 증명한 쓰기라 그 대화가 창을 떠난 뒤면 떠난 뒤 신호로 센다 - 보낸 실행이 그 대화일 때만이다(기기 훑기가 다른 대화의
// 실행에서 대신 보낸 밀린 답 · 보낸 대화를 안 밝힌 옛 클라이언트의 답은 적혀도 안 센다). 보드 고름(세션 없음)은 어느 대화의 쓰기도 아니라
// 안 센다.
func TestChatAnswerCountsAsAWriteAfterLeave(t *testing.T) {
	f := newAckFixture(t)
	proj, sub := f.id["proj"], f.id["sub"]
	f.askCard(t, "p", "board", proj)
	f.askCard(t, "p", "swept", proj)
	f.askCard(t, "p", "old", proj)
	f.askCard(t, "p", "chat", proj)
	f.beat(t, proj)
	sig := leaveWindow(t, f.st, proj, sub)
	f.chooseOn(t, "p", "board", "가")
	if n := sig(); n != 0 {
		t.Fatalf("보드 고름이 물은 대화의 떠난 뒤 신호 %d 를 남겼다", n)
	}
	for item, reporter := range map[string]string{"swept": "cc-s", "old": ""} {
		in := f.chatIn(t, item, board.ActChoose, "가", proj, "cc-p", 1)
		in.Reporter = reporter
		if res, err := actResult(f.s.HumanAct(ownerDevice(), in)); err != nil || res.Outcome != OutcomeChosen {
			t.Fatalf("보낸 대화 %q 의 채팅 답 = %+v %v", reporter, res.Outcome, err)
		}
		if n := sig(); n != 0 {
			t.Fatalf("보낸 대화 %q(쓰기의 대화 아님)의 채팅 답이 떠난 뒤 쓰기로 섰다(순번 %d)", reporter, n)
		}
	}
	in := f.chatIn(t, "chat", board.ActChoose, "가", proj, "cc-p", 1)
	in.Reporter = "cc-p"
	if _, err := actResult(f.s.HumanAct(ownerDevice(), in)); err != nil {
		t.Fatalf("떠난 대화의 채팅 답: %v", err)
	}
	if n := sig(); n == 0 {
		t.Fatal("떠난 대화의 채팅 답이 떠난 뒤 쓰기로 안 섰다")
	}
}
