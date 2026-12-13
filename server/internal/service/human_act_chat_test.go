package service

import (
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/kweiza/flightdeck/internal/board"
	"github.com/kweiza/flightdeck/internal/judge"
	"github.com/kweiza/flightdeck/internal/model"
	"github.com/kweiza/flightdeck/internal/store"
)

// 채팅 답(/act 의 via chat)과 한 Tx 충돌 갈래 · 정정 · 후보 · 여럿 고름을 실제 원장(PG)으로 잰다. 대화는 gateFixture 의 것이다 - proj(기계 m ·
// cc-p, 소유자 기기 토큰 ownerDevice 의 세션 행), sub(기계 m · cc-s, 살아 있는 다른 대화).

// lastMark 는 카드의 마지막 물은 차례의 세대다(닫힌 카드도 - 정산이 본 asked_mark 와 같은 읽기).
func lastMark(t *testing.T, st *store.Store, item string) int64 {
	t.Helper()
	var m int64
	if err := st.Tx(ctx(), func(tx *store.Tx) error {
		o, err := tx.LastAskedTurn("p", item)
		m = o.Mark
		return err
	}); err != nil {
		t.Fatal(err)
	}
	return m
}

// shownView 는 화면이 상세에서 본 표지다.
func (f *gateFixture) shownView(t *testing.T, id string) board.View {
	t.Helper()
	r, err := f.s.ShowItem(ctx(), ShowInput{Project: "p", ItemID: id})
	if err != nil || r.View == nil {
		t.Fatalf("%s 표지: %v", id, err)
	}
	return *r.View
}

// chatIn 은 대화 (sess, cc) 가 순번 seq 로 보낸 채팅 답이다 - 화면 표지 · 지금 세대 · 지금 보기 지문을 결박으로 싣는다.
func (f *gateFixture) chatIn(t *testing.T, id, action, choice, sess, cc string, seq int64) HumanActInput {
	t.Helper()
	in := actIn(id, action, f.shownView(t, id))
	in.Choice, in.Via, in.Interp = choice, model.HumanActViaChat, "exact"
	in.Session, in.SessionCC, in.Seq = sess, cc, seq
	m := lastMark(t, f.st, id)
	in.ExpectMark = &m
	in.OptsHash = judge.OptsHash(board.DirectivesOf(f.itemOf(t, id).Body, board.Bases{}).Choices)
	return in
}

// evN 은 카드 id 의 kind 이벤트 수다(커밋된 것).
func (f *gateFixture) evN(t *testing.T, kind, id string) int {
	t.Helper()
	return countRows(t, f.st, `SELECT count(*) FROM event WHERE kind = $1 AND (payload::json ->> 'item') = $2 AND payload NOT LIKE '%rolled_back%'`,
		kind, id)
}

// answerMarks 는 카드 id 의 답 쓰기 자국이다: 동작 기록 · 고르기 노트 · 진입 · 엇갈림 · 후보 · 넘기기 · 알림 수.
type answerMarks struct{ acts, notes, turns, conflicts, candidates, handoffs, notifies int }

func (f *gateFixture) marksOf(t *testing.T, id string) answerMarks {
	t.Helper()
	return answerMarks{
		acts:       f.evN(t, store.EventItemHumanAct, id),
		notes:      countRows(t, f.st, `SELECT count(*) FROM judgment_link WHERE target_kind = 'item' AND target_id = $1`, id),
		turns:      f.evN(t, store.EventItemHumanTurn, id),
		conflicts:  f.evN(t, store.EventItemAnswerConflict, id),
		candidates: f.evN(t, store.EventItemAnswerCandidate, id),
		handoffs:   f.evN(t, "item.asker_handoff", id),
		notifies:   countRows(t, f.st, `SELECT count(*) FROM notification WHERE project = 'p' AND item_id = $1`, id),
	}
}

func wantCode(t *testing.T, what string, err error, code string) {
	t.Helper()
	var ce *HumanActConflictError
	var be *HumanActBadRequestError
	switch {
	case errors.As(err, &ce) && ce.Code == code, errors.As(err, &be) && be.Code == code:
	default:
		t.Fatalf("%s: %T %v, want %s", what, err, err, code)
	}
}

// 채팅 답은 대화 증명(그 기기 토큰의 세션 행 · 그 행의 지금 cc)이 서야 하고(403), 그 차례의 물은 대화여야 한다(409 asker_only). 거절은
// 원장을 안 쓴다. 물은 대화의 채팅 답은 chosen 이고, 출처(via chat · 기계 · cc · 순번)를 동작 기록에 남기며 알림을 안 만든다(답을 친 대화가
// 곧 받는 쪽이다). 감사(actor_field_audit_test 의 via 사유)가 이 시험 이름을 가리킨다.
func TestChatAnswerNeedsProofAndAsker(t *testing.T) {
	f := newAckFixture(t)
	proj, sub := f.id["proj"], f.id["sub"]
	f.askCard(t, "p", "a", proj)
	f.beat(t, proj)
	f.beat(t, sub)
	before := f.marksOf(t, "a")

	var fe *HumanActForbiddenError
	for _, c := range []struct {
		name string
		do   func() error
	}{
		{"지난 cc", func() error {
			_, err := actResult(f.s.HumanAct(ownerDevice(), f.chatIn(t, "a", board.ActChoose, "가", proj, "cc-old", 1)))
			return err
		}},
		{"남의 기계 토큰", func() error {
			_, err := actResult(f.s.HumanAct(farDevice(), f.chatIn(t, "a", board.ActChoose, "가", proj, "cc-p", 1)))
			return err
		}},
		{"기기 토큰 아님", func() error {
			_, err := actResult(f.s.HumanAct(ctx(), f.chatIn(t, "a", board.ActChoose, "가", proj, "cc-p", 1)))
			return err
		}},
	} {
		if err := c.do(); !errors.As(err, &fe) {
			t.Errorf("%s: %T %v, want 403 HumanActForbiddenError", c.name, err, err)
		}
	}
	_, err := actResult(f.s.HumanAct(ownerDevice(), f.chatIn(t, "a", board.ActChoose, "가", sub, "cc-s", 1)))
	asAskerOnly(t, "다른 대화의 채팅 답", err)
	if got := f.marksOf(t, "a"); got != before {
		t.Fatalf("거절이 원장을 썼다 %+v → %+v", before, got)
	}

	res, err := actResult(f.s.HumanAct(ownerDevice(), f.chatIn(t, "a", board.ActChoose, "나 (추천)", proj, "cc-p", 4)))
	if err != nil || res.Outcome != OutcomeChosen || res.View.Chosen != "나 (추천)" || res.Notification != nil {
		t.Fatalf("물은 대화의 채팅 답 = %q 고른 %q 알림 %v: %v", res.Outcome, res.View.Chosen, res.Notification, err)
	}
	if got := f.marksOf(t, "a"); got.acts != before.acts+1 || got.notes != before.notes+1 || got.notifies != before.notifies {
		t.Errorf("채팅 답의 자국 %+v → %+v, want 동작 · 노트 하나씩 · 알림 0", before, got)
	}
	var via, cc, machine, seq string
	if err := f.st.DB().QueryRow(`SELECT payload::json->>'via', payload::json->>'cc', payload::json->>'machine', payload::json->>'seq' FROM event
		WHERE kind = 'item.human_act' AND (payload::json ->> 'item') = 'a' ORDER BY id DESC LIMIT 1`).Scan(&via, &cc, &machine, &seq); err != nil {
		t.Fatal(err)
	}
	if via != "chat" || cc != "cc-p" || machine != "m" || seq != "4" {
		t.Errorf("동작 기록의 출처 %s/%s/%s/%s, want chat/cc-p/m/4", via, cc, machine, seq)
	}
}

// 고른 차례의 다른 답은 카드가 닫혔어도 item_closed 가 아니라 200 conflict 다: 확정 값 · 동작 기록 · 사람 상태는 그대로이고 엇갈림 기록
// 하나만 더한다. 같은 답은 same(쓰기 0), 고름 없이 닫힌 카드는 item_closed 다.
func TestChatAnswerOnClosedCardConflictsInsteadOfClosed(t *testing.T) {
	f := newAckFixture(t)
	proj := f.id["proj"]
	if err := f.st.AddItem(ctx(), model.Item{Project: "p", ID: "a", Title: "t", Body: askBody, CreatedSession: proj,
		Labels: []string{judge.StatusHuman, board.SrcChatAsk}, Assignee: "owner"}); err != nil {
		t.Fatal(err)
	}
	f.askCard(t, "p", "shut", proj)
	f.beat(t, proj)
	boardSaw := f.shownView(t, "a") // 보드가 채팅 답 전에 열어 둔 화면

	res, err := actResult(f.s.HumanAct(ownerDevice(), f.chatIn(t, "a", board.ActChoose, "가", proj, "cc-p", 1)))
	if err != nil || res.Outcome != OutcomeChosen || res.CloseSkipped != "" || !f.itemOf(t, "a").State.Closed() {
		t.Fatalf("채팅이 연 물음의 채팅 답 = %q 닫힘 %v 건넘 %q: %v - 같은 Tx 에서 닫혀야 한다", res.Outcome, f.itemOf(t, "a").State, res.CloseSkipped, err)
	}
	before := f.marksOf(t, "a")

	res, err = actResult(f.s.HumanAct(ownerDevice(), choose("a", "나 (추천)", boardSaw)))
	if err != nil || res.Outcome != OutcomeConflict || res.View.Chosen != "가" || !res.View.Acted || res.Judgment != nil {
		t.Fatalf("닫힌 뒤 보드의 다른 답 = %q 고른 %q: %v, want 200 conflict · 가", res.Outcome, res.View.Chosen, err)
	}
	if got := f.marksOf(t, "a"); got.conflicts != before.conflicts+1 || got.acts != before.acts || got.notes != before.notes ||
		got.turns != before.turns {
		t.Errorf("엇갈림의 자국 %+v → %+v, want 엇갈림 기록 하나만", before, got)
	}
	var kept, late, lateVia string
	if err := f.st.DB().QueryRow(`SELECT payload::json->>'kept', payload::json->>'late', payload::json->>'late_via' FROM event
		WHERE kind = 'item.answer_conflict' AND (payload::json ->> 'item') = 'a'`).Scan(&kept, &late, &lateVia); err != nil {
		t.Fatal(err)
	}
	if kept != "가" || late != "나 (추천)" || lateVia != "board" {
		t.Errorf("엇갈림 기록 kept %q late %q late_via %q", kept, late, lateVia)
	}
	if v := f.shownView(t, "a"); v.Chosen != "가" || !v.Acted {
		t.Errorf("엇갈림 뒤 표지의 고른 값 %q - 확정 값 그대로여야 한다", v.Chosen)
	}

	mid := f.marksOf(t, "a")
	res, err = actResult(f.s.HumanAct(ownerDevice(), choose("a", "가", boardSaw)))
	if err != nil || res.Outcome != OutcomeSame || !res.Unchanged {
		t.Fatalf("닫힌 뒤 같은 답 = %q: %v, want same", res.Outcome, err)
	}
	if got := f.marksOf(t, "a"); got != mid {
		t.Errorf("same 이 원장을 썼다 %+v → %+v", mid, got)
	}

	f.finish(t, proj, "shut")
	_, err = actResult(f.s.HumanAct(ownerDevice(), f.chatIn(t, "shut", board.ActChoose, "가", proj, "cc-p", 2)))
	wantCode(t, "고름 없이 닫힌 카드의 채팅 답", err, CodeItemClosed)
}

// 낡은 결박(차례 · 세대 · 보기 지문 · 후보 토큰)은 409 이고 원장을 안 쓴다.
func TestChatAnswerStaleBindingWritesNothing(t *testing.T) {
	f := newAckFixture(t)
	proj := f.id["proj"]
	f.askCard(t, "p", "a", proj)
	f.beat(t, proj)
	before := f.marksOf(t, "a")
	for _, c := range []struct {
		name, code string
		bend       func(*HumanActInput)
	}{
		{"차례", CodeTurnChanged, func(in *HumanActInput) { v := *in.ExpectedTurn + 1; in.ExpectedTurn = &v }},
		{"세대", CodeMarkChanged, func(in *HumanActInput) { v := *in.ExpectMark + 1; in.ExpectMark = &v }},
		{"보기 지문", CodeOptsChanged, func(in *HumanActInput) { in.OptsHash = "other" }},
		{"후보 토큰", CodeCandidateStale, func(in *HumanActInput) { in.Candidate = "c0000beef" }},
	} {
		in := f.chatIn(t, "a", board.ActChoose, "가", proj, "cc-p", 1)
		c.bend(&in)
		_, err := actResult(f.s.HumanAct(ownerDevice(), in))
		wantCode(t, c.name, err, c.code)
	}
	unbound := f.chatIn(t, "a", board.ActChoose, "가", proj, "cc-p", 1)
	unbound.ExpectMark = nil
	_, err := actResult(f.s.HumanAct(ownerDevice(), unbound))
	wantCode(t, "세대 없는 채팅 답", err, CodeBindingMissing)
	if got := f.marksOf(t, "a"); got != before {
		t.Errorf("낡은 결박이 원장을 썼다 %+v → %+v", before, got)
	}
}

// 같은 대화(기계, cc)의 채팅끼리는 나중 말(순번이 큰 답)이 이긴다 - 정정(새 차례 + 그 차례의 고르기). 앞선 순번은 outran(쓰기 0).
// 보드가 낀 엇갈림은 먼저 값을 지킨다. 정정 뒤 show · 보드 · notices 의 최근 고름이 같은 값을 읽는다.
func TestChatAnswerSameConversationLaterWins(t *testing.T) {
	f := newAckFixture(t)
	proj := f.id["proj"]
	f.askCard(t, "p", "a", proj)
	f.beat(t, proj)
	if res, err := actResult(f.s.HumanAct(ownerDevice(), f.chatIn(t, "a", board.ActChoose, "가", proj, "cc-p", 5))); err != nil ||
		res.Outcome != OutcomeChosen {
		t.Fatalf("첫 채팅 답 = %q: %v", res.Outcome, err)
	}
	m0 := f.marksOf(t, "a")
	res, err := actResult(f.s.HumanAct(ownerDevice(), f.chatIn(t, "a", board.ActChoose, "나 (추천)", proj, "cc-p", 3)))
	if err != nil || res.Outcome != OutcomeOutran || res.View.Chosen != "가" {
		t.Fatalf("앞선 순번 = %q 고른 %q: %v, want outran", res.Outcome, res.View.Chosen, err)
	}
	if got := f.marksOf(t, "a"); got != m0 {
		t.Errorf("outran 이 원장을 썼다 %+v → %+v", m0, got)
	}
	res, err = actResult(f.s.HumanAct(ownerDevice(), f.chatIn(t, "a", board.ActChoose, "나 (추천)", proj, "cc-p", 7)))
	if err != nil || res.Outcome != OutcomeCorrected || res.View.Chosen != "나 (추천)" {
		t.Fatalf("늦은 순번 = %q 고른 %q: %v, want corrected", res.Outcome, res.View.Chosen, err)
	}
	if got := f.marksOf(t, "a"); got.turns != m0.turns+1 || got.acts != m0.acts+1 || got.conflicts != 0 {
		t.Errorf("정정의 자국 %+v → %+v, want 새 차례 · 동작 하나씩", m0, got)
	}
	if v := f.shownView(t, "a"); v.Chosen != "나 (추천)" {
		t.Errorf("정정 뒤 show 의 고른 값 %q", v.Chosen)
	}
	asks := f.s.NoticeAsks(ownerDevice(), proj, "cc-p")
	if len(asks.RecentChosen) != 1 || asks.RecentChosen[0].View.Chosen != "나 (추천)" || asks.RecentChosen[0].Via != model.HumanActViaChat ||
		asks.RecentChosen[0].ViaCC != "cc-p" {
		t.Errorf("정정 뒤 notices 최근 고름 %+v", asks.RecentChosen)
	}
	kb, err := f.s.KanbanItem(ctx(), "p", "a")
	if err != nil {
		t.Fatal(err)
	}
	if d := kb.Card.Decision; d == nil || d.Chosen != "나 (추천)" {
		t.Errorf("정정 뒤 보드 상세의 고른 값 %+v", d)
	}

	// 보드의 답 뒤 채팅의 다른 답은 엇갈림 - 보드가 낀 차례는 먼저 값을 지킨다.
	f.askCard(t, "p", "b", proj)
	f.chooseOn(t, "p", "b", "가")
	res, err = actResult(f.s.HumanAct(ownerDevice(), f.chatIn(t, "b", board.ActChoose, "나 (추천)", proj, "cc-p", 9)))
	if err != nil || res.Outcome != OutcomeConflict || res.View.Chosen != "가" {
		t.Fatalf("보드 답 뒤 채팅 = %q 고른 %q: %v, want conflict", res.Outcome, res.View.Chosen, err)
	}
	// 보드의 정정은 정정이다.
	res, err = actResult(f.s.HumanAct(ownerDevice(), actInChoice("b", board.ActCorrect, "나 (추천)", f.shownView(t, "b"))))
	if err != nil || res.Outcome != OutcomeCorrected || res.View.Chosen != "나 (추천)" {
		t.Fatalf("보드 정정 = %q 고른 %q: %v", res.Outcome, res.View.Chosen, err)
	}
}

// 같은 값의 재확인(지금 「가」인 카드에 같은 대화가 「아니 가로 바꿔」)도 그 대화의 마지막 답 순번을 전진시킨다 - 쓰기는 재확인 기록 하나뿐이고
// 동작 기록 · 고르기 노트 · 차례 진입은 그대로다(outcome same). 그 뒤 늦게 닿은 앞선 순번의 다른 답(정정 꼴이어도)은 outran 이다 - 나중
// 말이 이긴다. 같은 순번의 재확인 재전송은 기록을 더 쓰지 않는다. 보드가 고른 카드도 같다(재확인한 대화의 앞선 정정이 뒤집지 않는다).
func TestChatAnswerSameValueAdvancesTheSeq(t *testing.T) {
	f := newAckFixture(t)
	proj := f.id["proj"]
	reaffirms := func(id string) int { return f.evN(t, "item.answer_reaffirm", id) }
	f.askCard(t, "p", "a", proj)
	f.beat(t, proj)
	if res, err := actResult(f.s.HumanAct(ownerDevice(), f.chatIn(t, "a", board.ActChoose, "가", proj, "cc-p", 4))); err != nil ||
		res.Outcome != OutcomeChosen {
		t.Fatalf("첫 채팅 답 = %q: %v", res.Outcome, err)
	}
	f.askCard(t, "p", "b", proj)
	f.chooseOn(t, "p", "b", "가")
	for _, id := range []string{"a", "b"} {
		m0 := f.marksOf(t, id)
		for range 2 { // 같은 순번 재전송은 기록을 더 쓰지 않는다
			res, err := actResult(f.s.HumanAct(ownerDevice(), f.chatIn(t, id, board.ActCorrect, "가", proj, "cc-p", 6)))
			if err != nil || res.Outcome != OutcomeSame || res.View.Chosen != "가" {
				t.Fatalf("%s: 같은 값 재확인 = %q 고른 %q: %v, want same", id, res.Outcome, res.View.Chosen, err)
			}
		}
		if got, n := f.marksOf(t, id), reaffirms(id); got != m0 || n != 1 {
			t.Fatalf("%s: 재확인의 자국 %+v → %+v · 재확인 기록 %d - 동작 · 노트 · 진입은 그대로, 재확인 기록 하나여야 한다", id, m0, got, n)
		}
		res, err := actResult(f.s.HumanAct(ownerDevice(), f.chatIn(t, id, board.ActCorrect, "나 (추천)", proj, "cc-p", 5)))
		if err != nil || res.Outcome != OutcomeOutran || res.View.Chosen != "가" {
			t.Fatalf("%s: 재확인보다 앞선 순번의 정정 = %q 고른 %q: %v, want outran", id, res.Outcome, res.View.Chosen, err)
		}
		if got := f.marksOf(t, id); got != m0 {
			t.Fatalf("%s: outran 이 원장을 썼다 %+v → %+v", id, m0, got)
		}
		res, err = actResult(f.s.HumanAct(ownerDevice(), f.chatIn(t, id, board.ActCorrect, "나 (추천)", proj, "cc-p", 7)))
		if err != nil || res.Outcome != OutcomeCorrected || res.View.Chosen != "나 (추천)" {
			t.Fatalf("%s: 재확인보다 늦은 순번의 정정 = %q 고른 %q: %v, want corrected", id, res.Outcome, res.View.Chosen, err)
		}
	}
}

func actInChoice(id, action, choice string, v board.View) HumanActInput {
	in := actIn(id, action, v)
	in.Choice = choice
	return in
}

// 충돌 · 후보 사건은 동작 기록(item.human_act)이 아니다 - 차례의 동작(Acted) · 고른 값(turnChoice)이 그대로다. 후보는 카드의 지금 후보를
// 덮고, 옛 토큰을 실은 고르기는 candidate_stale 이다.
func TestChatCandidateIsNotAnAct(t *testing.T) {
	f := newAckFixture(t)
	proj := f.id["proj"]
	f.askCard(t, "p", "a", proj)
	f.beat(t, proj)
	m0 := f.marksOf(t, "a")
	for i, tok := range []string{"c0000000a", "c0000000b"} {
		in := f.chatIn(t, "a", board.ActCandidate, "가", proj, "cc-p", int64(i+1))
		in.Candidate = tok
		res, err := actResult(f.s.HumanAct(ownerDevice(), in))
		if err != nil || res.Outcome != OutcomeCandidate || res.View.Acted || res.View.Chosen != "" {
			t.Fatalf("후보 %s = %q 동작 %v 고른 %q: %v", tok, res.Outcome, res.View.Acted, res.View.Chosen, err)
		}
	}
	if got := f.marksOf(t, "a"); got.candidates != 2 || got.acts != m0.acts || got.notes != m0.notes || got.turns != m0.turns {
		t.Errorf("후보의 자국 %+v → %+v, want 후보 기록만 둘", m0, got)
	}
	stale := f.chatIn(t, "a", board.ActChoose, "가", proj, "cc-p", 3)
	stale.Candidate = "c0000000a"
	_, err := actResult(f.s.HumanAct(ownerDevice(), stale))
	wantCode(t, "덮인 후보 토큰", err, CodeCandidateStale)
	in := f.chatIn(t, "a", board.ActChoose, "가", proj, "cc-p", 4)
	in.Candidate = "c0000000b"
	if res, err := actResult(f.s.HumanAct(ownerDevice(), in)); err != nil || res.Outcome != OutcomeChosen {
		t.Fatalf("지금 후보의 고르기 = %q: %v", res.Outcome, err)
	}

	// 확정 뒤 엇갈림 · 후보 · 같은 답은 동작 기록 · 고른 값을 안 바꾼다.
	f.askCard(t, "p", "b", proj)
	f.chooseOn(t, "p", "b", "가")
	b0, v0 := f.marksOf(t, "b"), f.shownView(t, "b")
	in = f.chatIn(t, "b", board.ActChoose, "나 (추천)", proj, "cc-p", 5)
	if res, err := actResult(f.s.HumanAct(ownerDevice(), in)); err != nil || res.Outcome != OutcomeConflict {
		t.Fatalf("엇갈림 = %q: %v", res.Outcome, err)
	}
	in = f.chatIn(t, "b", board.ActCandidate, "나 (추천)", proj, "cc-p", 6)
	in.Candidate = "c0000000c"
	if res, err := actResult(f.s.HumanAct(ownerDevice(), in)); err != nil || res.Outcome != OutcomeCandidate {
		t.Fatalf("확정 뒤 후보 = %q: %v", res.Outcome, err)
	}
	if got, v := f.marksOf(t, "b"), f.shownView(t, "b"); got.acts != b0.acts || got.notes != b0.notes || got.turns != b0.turns ||
		v.Chosen != v0.Chosen || v.Acted != v0.Acted || v.Turn != v0.Turn {
		t.Errorf("엇갈림 · 후보 뒤 동작 %+v → %+v, 표지 %+v → %+v - 그대로여야 한다", b0, got, v0, v)
	}
}

// 받을 세션 없음의 차례는 take_queue 로 이 대화가 같은 Tx 에서 맡고 답한다(넘기기 기록 + 확정). take_queue 없이는 asker_only 이고, 쓰는
// 사이가 끊기면 넘기기 · 노트가 함께 되감긴다.
func TestChatAnswerTakesTheQueueInOneTx(t *testing.T) {
	f := newAckFixture(t)
	proj := f.id["proj"]
	f.askCard(t, "p", "q1", "")
	f.beat(t, proj)
	_, err := actResult(f.s.HumanAct(ownerDevice(), f.chatIn(t, "q1", board.ActChoose, "가", proj, "cc-p", 1)))
	asAskerOnly(t, "take_queue 없는 대기열 차례", err)

	before := f.marksOf(t, "q1")
	f.s.humanActGap = func() error { return errors.New("노트 앞에서 끊김") }
	in := f.chatIn(t, "q1", board.ActChoose, "가", proj, "cc-p", 2)
	in.TakeQueue = true
	_, err = actResult(f.s.HumanAct(ownerDevice(), in))
	f.s.humanActGap = nil
	if err == nil {
		t.Fatal("끊긴 쓰기가 성공했다")
	}
	if got := f.marksOf(t, "q1"); got != before {
		t.Fatalf("끊긴 Tx 가 남겼다 %+v → %+v - 넘기기 · 노트가 함께 되감겨야 한다", before, got)
	}

	res, err := actResult(f.s.HumanAct(ownerDevice(), in))
	if err != nil || res.Outcome != OutcomeChosen || res.View.Chosen != "가" {
		t.Fatalf("대기열 인수 답 = %q: %v", res.Outcome, err)
	}
	if got := f.marksOf(t, "q1"); got.handoffs != before.handoffs+1 || got.acts != before.acts+1 || got.notes != before.notes+1 {
		t.Errorf("대기열 인수의 자국 %+v → %+v, want 넘기기 · 동작 · 노트 하나씩", before, got)
	}
}

// 여럿 고름 카드는 보기 묶음을 받고 순서와 무관하게 같은 답이다. 여럿 고름 줄이 없는 카드의 묶음은 400 이다.
func TestChatAnswerMultiChoice(t *testing.T) {
	f := newAckFixture(t)
	proj := f.id["proj"]
	if err := f.st.AddItem(ctx(), model.Item{Project: "p", ID: "m", Title: "t", Body: askBody + board.MultiChoiceLine + "\n",
		CreatedSession: proj, Labels: []string{judge.StatusHuman}, Assignee: "owner"}); err != nil {
		t.Fatal(err)
	}
	f.askCard(t, "p", "one", proj)
	f.beat(t, proj)
	in := f.chatIn(t, "m", board.ActChoose, "", proj, "cc-p", 1)
	in.Choices = []string{"나 (추천)", "가"}
	res, err := actResult(f.s.HumanAct(ownerDevice(), in))
	if want := "가" + board.ChoiceSep + "나 (추천)"; err != nil || res.Outcome != OutcomeChosen || res.View.Chosen != want {
		t.Fatalf("여럿 고름 = %q 고른 %q: %v, want %q", res.Outcome, res.View.Chosen, err, want)
	}
	in = f.chatIn(t, "m", board.ActChoose, "", proj, "cc-p", 2)
	in.Choices = []string{"가", "나 (추천)"}
	if res, err := actResult(f.s.HumanAct(ownerDevice(), in)); err != nil || res.Outcome != OutcomeSame {
		t.Fatalf("순서만 다른 같은 묶음 = %q: %v, want same", res.Outcome, err)
	}
	in = f.chatIn(t, "one", board.ActChoose, "", proj, "cc-p", 3)
	in.Choices = []string{"가", "나 (추천)"}
	_, err = actResult(f.s.HumanAct(ownerDevice(), in))
	wantCode(t, "여럿 고름 아닌 카드의 묶음", err, CodeBadChoice)
}

// 다른 프로젝트로 옮긴 카드의 차례는 채팅 답의 출처(via · 기계 · cc · 순번)를 잇는다 - 옮긴 뒤 같은 대화의 나중 말이 여전히 정정이다.
func TestChatAnswerSourceSurvivesMove(t *testing.T) {
	f := newAckFixture(t)
	proj := f.id["proj"]
	f.askCard(t, "p", "mv", proj)
	f.beat(t, proj)
	if _, err := actResult(f.s.HumanAct(ownerDevice(), f.chatIn(t, "mv", board.ActChoose, "가", proj, "cc-p", 3))); err != nil {
		t.Fatal(err)
	}
	if _, err := f.st.MoveItem(ctx(), store.MoveWrite{Project: "p", ItemID: "mv", To: "q"}); err != nil {
		t.Fatal(err)
	}
	var via, cc, machine, seq string
	if err := f.st.DB().QueryRow(`SELECT payload::json->>'via', payload::json->>'cc', payload::json->>'machine', payload::json->>'seq' FROM event
		WHERE project = 'q' AND kind = 'item.human_act' AND (payload::json ->> 'item') = 'mv' ORDER BY id DESC LIMIT 1`).Scan(&via, &cc, &machine,
		&seq); err != nil {
		t.Fatal(err)
	}
	if via != "chat" || cc != "cc-p" || machine != "m" || seq != "3" {
		t.Errorf("옮긴 차례의 출처 %s/%s/%s/%s, want chat/cc-p/m/3", via, cc, machine, seq)
	}
}

// judgeAnswer 의 판정 순서를 표로 잰다(순수). 고른 차례는 닫힘보다 먼저 가르고, 같은 대화는 기계 · cc 가 둘 다 같아야 한다. 같은 순번의
// 다른 답은 엇갈림이고(조용히 버리지 않는다), 정정 창(judge.AskChosenWindow) 밖의 고름은 채팅이 못 바꾼다(보드 정정은 바꾼다).
func TestJudgeAnswerOrder(t *testing.T) {
	t0 := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	soon, late := t0.Add(time.Hour), t0.Add(judge.AskChosenWindow)
	v := board.View{Mark: board.Mark{Rev: 1, Column: board.ColumnHuman}, Turn: 10, HumanState: board.HumanTodo}
	base := func(action string) HumanActInput {
		rev, col, turn, hs := v.Rev, v.Column, v.Turn, v.HumanState
		return HumanActInput{Action: action, ExpectedRev: &rev, ExpectedColumn: &col, ExpectedTurn: &turn, ExpectedHumanState: &hs}
	}
	chatAs := func(action string, seq int64) HumanActInput {
		in := base(action)
		in.Via, in.Seq = model.HumanActViaChat, seq
		return in
	}
	chatIn := func(seq int64) HumanActInput { return chatAs(board.ActChoose, seq) }
	chosenBy := func(via, machine, cc string, seq int64) model.HumanTurn {
		note := &model.Judgment{Title: board.ChoiceTitle("가"), Body: board.ChoicePrefix + "가", At: t0}
		return model.HumanTurn{Acted: board.ActChoose, Note: note, Via: via, ViaMachine: machine, ViaCC: cc, ViaSeq: seq}
	}
	me := judge.CardSession{Machine: "m", CC: "cc"}
	cases := []struct {
		name string
		in   HumanActInput
		key  string
		now  answerNow
		want answerVerdict
		code string
	}{
		{"열린 차례", base(board.ActChoose), "가", answerNow{View: v}, verdictChoose, ""},
		{"고른 뒤 닫힌 카드의 다른 답", base(board.ActChoose), "나", answerNow{View: v, Closed: true, Turn: chosenBy("board", "", "", 0)}, verdictConflict, ""},
		{"고른 뒤 닫힌 카드의 같은 답", base(board.ActChoose), "가", answerNow{View: v, Closed: true, Turn: chosenBy("board", "", "", 0)}, verdictSame, ""},
		{"고름 없이 닫힘", base(board.ActChoose), "가", answerNow{View: v, Closed: true}, "", CodeItemClosed},
		{"했어로 끝나고 닫힘", base(board.ActChoose), "가", answerNow{View: v, Closed: true, Turn: model.HumanTurn{Acted: board.ActDone}}, "", CodeItemClosed},
		{"같은 대화 늦은 순번", chatIn(5), "나", answerNow{View: v, Writer: me, Now: soon, Turn: chosenBy("chat", "m", "cc", 3)}, verdictCorrect, ""},
		{"같은 대화 앞선 순번", chatIn(2), "나", answerNow{View: v, Writer: me, Now: soon, Turn: chosenBy("chat", "m", "cc", 3)}, verdictOutran, ""},
		{"같은 대화 같은 순번", chatIn(3), "나", answerNow{View: v, Writer: me, Now: soon, Turn: chosenBy("chat", "m", "cc", 3)}, verdictConflict, ""},
		{"같은 대화 같은 순번 같은 답", chatIn(3), "가", answerNow{View: v, Writer: me, Now: soon, Turn: chosenBy("chat", "m", "cc", 3)}, verdictSame, ""},
		{"다른 cc", chatIn(5), "나", answerNow{View: v, Writer: me, Now: soon, Turn: chosenBy("chat", "m", "cc2", 3)}, verdictConflict, ""},
		{"다른 기계", chatIn(5), "나", answerNow{View: v, Writer: me, Now: soon, Turn: chosenBy("chat", "m2", "cc", 3)}, verdictConflict, ""},
		{"보드 답 뒤 채팅", chatIn(5), "나", answerNow{View: v, Writer: me, Now: soon, Turn: chosenBy("board", "", "", 0)}, verdictConflict, ""},
		{"정정", base(board.ActCorrect), "나", answerNow{View: v, Now: soon, Turn: chosenBy("board", "", "", 0)}, verdictCorrect, ""},
		{"창 안 채팅 정정", chatAs(board.ActCorrect, 5), "나", answerNow{View: v, Writer: me, Now: soon, Turn: chosenBy("board", "", "", 0)}, verdictCorrect, ""},
		{"창 밖 같은 대화 늦은 순번", chatIn(5), "나", answerNow{View: v, Writer: me, Now: late, Turn: chosenBy("chat", "m", "cc", 3)}, verdictConflict, ""},
		{"창 밖 채팅 정정", chatAs(board.ActCorrect, 5), "나", answerNow{View: v, Writer: me, Now: late, Turn: chosenBy("board", "", "", 0)}, verdictConflict, ""},
		{"창 밖 보드 정정", base(board.ActCorrect), "나", answerNow{View: v, Now: late, Turn: chosenBy("board", "", "", 0)}, verdictCorrect, ""},
		{"창 밖 채팅 후보", chatAs(board.ActCandidate, 5), "나", answerNow{View: v, Writer: me, Now: late, Turn: chosenBy("board", "", "", 0)}, verdictCandidate, ""},
		{"창 밖 같은 답", chatIn(5), "가", answerNow{View: v, Writer: me, Now: late, Turn: chosenBy("chat", "m", "cc", 3)}, verdictSame, ""},
		{"재확인보다 앞선 순번의 정정", chatAs(board.ActCorrect, 5), "나", answerNow{View: v, Writer: me, Now: soon, Reaffirmed: 6, Turn: chosenBy("board", "", "", 0)}, verdictOutran, ""},
		{"재확인보다 늦은 순번의 정정", chatAs(board.ActCorrect, 7), "나", answerNow{View: v, Writer: me, Now: soon, Reaffirmed: 6, Turn: chosenBy("board", "", "", 0)}, verdictCorrect, ""},
		{"고른 답보다 앞선 순번의 정정", chatAs(board.ActCorrect, 2), "나", answerNow{View: v, Writer: me, Now: soon, Turn: chosenBy("chat", "m", "cc", 3)}, verdictOutran, ""},
		{"재확인보다 앞선 같은 대화 늦은 순번", chatIn(5), "나", answerNow{View: v, Writer: me, Now: soon, Reaffirmed: 6, Turn: chosenBy("chat", "m", "cc", 3)}, verdictOutran, ""},
		{"다른 대화의 고른 순번은 안 셈", chatAs(board.ActCorrect, 2), "나", answerNow{View: v, Writer: me, Now: soon, Turn: chosenBy("chat", "m", "cc2", 3)}, verdictCorrect, ""},
	}
	for _, c := range cases {
		got, err := judgeAnswer(c.in, c.key, c.now)
		if c.code != "" {
			wantCode(t, c.name, err, c.code)
			continue
		}
		if err != nil || got != c.want {
			t.Errorf("%s: %q %v, want %q", c.name, got, err, c.want)
		}
	}
}

// 인용은 비밀 꼴을 가린 **뒤** 60자로 자른다 - 경계에 걸친 토큰의 앞부분이 남지 않는다. 제어 문자는 빈칸이 된다.
func TestAnswerQuoteRedactsBeforeClipping(t *testing.T) {
	long := strings.Repeat("가", 61)
	if got := []rune(answerQuote(long)); len(got) > judge.QuoteRunes {
		t.Errorf("61자 인용이 %d 자로 남았다", len(got))
	}
	tok := "fdd_" + strings.Repeat("A", 43)
	q := answerQuote(strings.Repeat("가", 50) + tok)
	if strings.Contains(q, "AAAA") || !strings.Contains(q, "fdd_") {
		t.Errorf("경계에 걸친 토큰의 인용 %q - 접두만 남기고 가려야 한다", q)
	}
	if q := answerQuote("a\x00b\nc"); strings.ContainsAny(q, "\x00\n") {
		t.Errorf("제어 문자가 남았다 %q", q)
	}
}

// quoteOf 는 카드 id 의 kind 사건 가운데 가장 늦은 것의 payload quote 다.
func (f *gateFixture) quoteOf(t *testing.T, kind, id string) string {
	t.Helper()
	var q string
	if err := f.st.DB().QueryRow(`SELECT coalesce(payload::json->>'quote', '') FROM event WHERE kind = $1 AND (payload::json ->> 'item') = $2
		ORDER BY id DESC LIMIT 1`, kind, id).Scan(&q); err != nil {
		t.Fatalf("%s 의 %s 사건: %v", id, kind, err)
	}
	return q
}

// 원장에 남는 채팅 답 인용(확정 · 엇갈림 · 후보)은 서버가 다시 가린 뒤 자른 조각이다(answerQuote = judge.QuoteSnippet): 예약 접두 토큰은
// 접두만, 비밀 낱말 뒤 값(auth.RedactSecrets 몫 - RedactTokens 만으로는 안 가려진다)은 가리고, 60룬을 넘지 않는다. 클라이언트가 원문을
// 그대로 보내도 같다.
func TestChatAnswerQuoteIsRedactedInTheLedger(t *testing.T) {
	f := newAckFixture(t)
	proj := f.id["proj"]
	f.askCard(t, "p", "a", proj)
	f.askCard(t, "p", "b", proj)
	f.askCard(t, "p", "c", proj)
	f.beat(t, proj)
	raw := "가로 해 password: hunter2zz " + "fdd_" + strings.Repeat("A", 43) + " " + strings.Repeat("나", 61)
	check := func(what, got string) {
		t.Helper()
		if got != answerQuote(raw) || strings.Contains(got, "hunter2zz") || strings.Contains(got, "AAAA") || !strings.Contains(got, "fdd_") ||
			len([]rune(got)) > judge.QuoteRunes {
			t.Errorf("%s 의 원장 인용 %q - 가린 뒤 %d 룬 안으로 잘라야 한다(want %q)", what, got, judge.QuoteRunes, answerQuote(raw))
		}
	}
	in := f.chatIn(t, "a", board.ActChoose, "가", proj, "cc-p", 1)
	in.Quote = raw
	if res, err := actResult(f.s.HumanAct(ownerDevice(), in)); err != nil || res.Outcome != OutcomeChosen {
		t.Fatalf("확정 = %q: %v", res.Outcome, err)
	}
	check("확정", f.quoteOf(t, store.EventItemHumanAct, "a"))

	f.chooseOn(t, "p", "b", "가")
	in = f.chatIn(t, "b", board.ActChoose, "나 (추천)", proj, "cc-p", 2)
	in.Quote = raw
	if res, err := actResult(f.s.HumanAct(ownerDevice(), in)); err != nil || res.Outcome != OutcomeConflict {
		t.Fatalf("엇갈림 = %q: %v", res.Outcome, err)
	}
	check("엇갈림", f.quoteOf(t, store.EventItemAnswerConflict, "b"))

	in = f.chatIn(t, "c", board.ActCandidate, "가", proj, "cc-p", 3)
	in.Quote, in.Candidate = raw, "c0000000d"
	if res, err := actResult(f.s.HumanAct(ownerDevice(), in)); err != nil || res.Outcome != OutcomeCandidate {
		t.Fatalf("후보 = %q: %v", res.Outcome, err)
	}
	check("후보", f.quoteOf(t, store.EventItemAnswerCandidate, "c"))
}

// 인용 원문이 받는 상한(8KB)을 넘으면 400 bad_quote 이고 원장을 안 쓴다. 상한 그대로는 받는다.
func TestChatAnswerQuoteCap(t *testing.T) {
	f := newAckFixture(t)
	proj := f.id["proj"]
	f.askCard(t, "p", "a", proj)
	f.beat(t, proj)
	before := f.marksOf(t, "a")
	in := f.chatIn(t, "a", board.ActChoose, "가", proj, "cc-p", 1)
	in.Quote = strings.Repeat("x", answerQuoteMaxBytes+1)
	_, err := actResult(f.s.HumanAct(ownerDevice(), in))
	wantCode(t, "8KB 넘는 인용", err, CodeBadQuote)
	if got := f.marksOf(t, "a"); got != before {
		t.Fatalf("상한 넘은 인용이 원장을 썼다 %+v → %+v", before, got)
	}
	in.Quote = strings.Repeat("x", answerQuoteMaxBytes)
	if res, err := actResult(f.s.HumanAct(ownerDevice(), in)); err != nil || res.Outcome != OutcomeChosen {
		t.Fatalf("상한 그대로의 인용 = %q: %v", res.Outcome, err)
	}
}

// take_queue 는 대기열 판정이 받을 대화로 **이 대화 자신**을 세울 때만 맡는다. 무인 작업자가 쓴 답은 받을 대화가 카드를 띄운 조정 대화로
// 접히므로 asker_only 이고 넘기기 · 노트를 안 쓴다(같은 카드를 그 조정 대화는 맡는다).
func TestChatAnswerTakeQueueOnlyForItself(t *testing.T) {
	f := newAckFixture(t)
	proj := f.id["proj"]
	no := false
	worker := f.launchWorker(t, "wk", "p", "cc-wk", model.HarnessClaude, &no)
	f.askCard(t, "p", "qd", "")
	rawExec(t, f.st, `UPDATE item SET dispatched_by = '`+proj+`' WHERE project = 'p' AND id = 'qd'`)
	f.beat(t, proj)
	f.beat(t, worker)
	before := f.marksOf(t, "qd")
	in := f.chatIn(t, "qd", board.ActChoose, "가", worker, "cc-wk", 1)
	in.TakeQueue = true
	_, err := actResult(f.s.HumanAct(ownerDevice(), in))
	asAskerOnly(t, "받을 대화가 이 대화가 아닌 대기열 인수", err)
	if got := f.marksOf(t, "qd"); got != before {
		t.Fatalf("남의 몫 대기열 인수가 원장을 썼다 %+v → %+v", before, got)
	}
	in = f.chatIn(t, "qd", board.ActChoose, "가", proj, "cc-p", 2)
	in.TakeQueue = true
	if res, err := actResult(f.s.HumanAct(ownerDevice(), in)); err != nil || res.Outcome != OutcomeChosen {
		t.Fatalf("띄운 조정 대화의 대기열 인수 = %q: %v", res.Outcome, err)
	}
	if got := f.marksOf(t, "qd"); got.handoffs != before.handoffs+1 {
		t.Errorf("띄운 조정 대화의 인수 넘기기 %d → %d, want 하나", before.handoffs, got.handoffs)
	}
}

// 후보는 대기열을 맡지 않는다(400 bad_candidate - 넘기기는 확정과 같은 Tx 에서만).
func TestChatCandidateRefusesTakeQueue(t *testing.T) {
	m := int64(1)
	rev, col, turn, hs := int64(1), board.ColumnHuman, int64(1), board.HumanTodo
	in := HumanActInput{Project: "p", ItemID: "a", Action: board.ActCandidate, ExpectedRev: &rev, ExpectedColumn: &col, ExpectedTurn: &turn,
		ExpectedHumanState: &hs, Choice: "가", Via: model.HumanActViaChat, Session: "s", SessionCC: "cc", Seq: 1, ExpectMark: &m, OptsHash: "h",
		Candidate: "c0000000a", TakeQueue: true}
	wantCode(t, "후보 + take_queue", checkHumanActInput(in), CodeBadCandidate)
	in.TakeQueue = false
	if err := checkHumanActInput(in); err != nil {
		t.Fatalf("take_queue 없는 후보 = %v", err)
	}
}

// 채팅이 연 물음 카드라도 남이 선점 중이면 답과 같은 Tx 에서 닫지 않고 그 까닭(close_skipped)을 낸다 - 답은 적는다.
func TestChatAnswerSkipsClosingAHeldCard(t *testing.T) {
	f := newAckFixture(t)
	proj, sub := f.id["proj"], f.id["sub"]
	if err := f.st.AddItem(ctx(), model.Item{Project: "p", ID: "held", Title: "t", Body: askBody, CreatedSession: proj,
		Labels: []string{judge.StatusHuman, board.SrcChatAsk}, Assignee: "owner"}); err != nil {
		t.Fatal(err)
	}
	f.beat(t, proj)
	if _, err := f.st.ClaimItem(ctx(), "p", "held", sub, f.clk.now()); err != nil {
		t.Fatal(err)
	}
	res, err := actResult(f.s.HumanAct(ownerDevice(), f.chatIn(t, "held", board.ActChoose, "가", proj, "cc-p", 1)))
	if err != nil || res.Outcome != OutcomeChosen || res.View.Chosen != "가" {
		t.Fatalf("선점 중인 물음 카드의 채팅 답 = %q 고른 %q: %v", res.Outcome, res.View.Chosen, err)
	}
	if res.CloseSkipped == "" || f.itemOf(t, "held").State.Closed() {
		t.Errorf("선점 중인 카드 닫힘 %v 건넘 %q - 닫지 않고 까닭을 내야 한다", f.itemOf(t, "held").State, res.CloseSkipped)
	}
}

// 같은 대화의 같은 순번 다른 답은 outran 으로 버리지 않고 엇갈림으로 적는다(먼저 값 유지). 정정 창 밖의 고름은 같은 대화의 늦은 순번 ·
// 채팅 정정도 엇갈림이고, 보드 정정만 바꾼다. 보드 정정 뒤 show · 수신함이 같은 값을 읽는다.
func TestChatAnswerSameSeqAndWindow(t *testing.T) {
	f := newAckFixture(t)
	proj := f.id["proj"]
	f.askCard(t, "p", "a", proj)
	f.beat(t, proj)
	if res, err := actResult(f.s.HumanAct(ownerDevice(), f.chatIn(t, "a", board.ActChoose, "가", proj, "cc-p", 5))); err != nil ||
		res.Outcome != OutcomeChosen {
		t.Fatalf("첫 채팅 답 = %q: %v", res.Outcome, err)
	}
	m0 := f.marksOf(t, "a")
	res, err := actResult(f.s.HumanAct(ownerDevice(), f.chatIn(t, "a", board.ActChoose, "나 (추천)", proj, "cc-p", 5)))
	if err != nil || res.Outcome != OutcomeConflict || res.View.Chosen != "가" || res.ChosenVia != model.HumanActViaChat {
		t.Fatalf("같은 순번 다른 답 = %q 고른 %q 출처 %q: %v, want conflict · 가 · chat", res.Outcome, res.View.Chosen, res.ChosenVia, err)
	}
	if got := f.marksOf(t, "a"); got.conflicts != m0.conflicts+1 || got.acts != m0.acts || got.turns != m0.turns {
		t.Errorf("같은 순번 엇갈림의 자국 %+v → %+v, want 엇갈림 기록 하나만", m0, got)
	}

	f.clk.add(judge.AskChosenWindow)
	f.beat(t, proj)
	m1 := f.marksOf(t, "a")
	for _, action := range []string{board.ActChoose, board.ActCorrect} {
		res, err := actResult(f.s.HumanAct(ownerDevice(), f.chatIn(t, "a", action, "나 (추천)", proj, "cc-p", 9)))
		if err != nil || res.Outcome != OutcomeConflict || res.View.Chosen != "가" {
			t.Fatalf("창 밖 채팅 %s = %q 고른 %q: %v, want conflict · 가", action, res.Outcome, res.View.Chosen, err)
		}
	}
	if got := f.marksOf(t, "a"); got.conflicts != m1.conflicts+2 || got.turns != m1.turns || got.acts != m1.acts {
		t.Errorf("창 밖 채팅의 자국 %+v → %+v, want 엇갈림 기록 둘만", m1, got)
	}
	res, err = actResult(f.s.HumanAct(ownerDevice(), actInChoice("a", board.ActCorrect, "나 (추천)", f.shownView(t, "a"))))
	if err != nil || res.Outcome != OutcomeCorrected || res.View.Chosen != "나 (추천)" {
		t.Fatalf("창 밖 보드 정정 = %q 고른 %q: %v", res.Outcome, res.View.Chosen, err)
	}
	if v := f.shownView(t, "a"); v.Chosen != "나 (추천)" {
		t.Errorf("보드 정정 뒤 show 의 고른 값 %q", v.Chosen)
	}
	in, err := f.s.InboxNotify(ownerDevice(), InboxQuery{Project: "p"})
	if err != nil {
		t.Fatal(err)
	}
	var last *InboxHumanNote
	for _, r := range in.Returned {
		for i, n := range r.Notes {
			if r.Item == "a" && board.HumanNoteAct(model.Judgment{Title: n.Title, Body: n.Body}) == board.ActChoose && (last == nil || !n.At.Before(last.At)) {
				last = &r.Notes[i]
			}
		}
	}
	if last == nil || last.Body != board.ChoicePrefix+"나 (추천)" {
		t.Errorf("보드 정정 뒤 수신함의 마지막 고르기 노트 %+v, want %q", last, board.ChoicePrefix+"나 (추천)")
	}
}

// 여럿 고름 카드의 보기 이름에 묶음 가름(board.ChoiceSep)이 들면 400 이다 - 보기 「가, 나」 하나와 묶음 {가, 나} 가 같은 열쇠가 된다.
func TestChatAnswerMultiChoiceRefusesSeparatorInName(t *testing.T) {
	f := newAckFixture(t)
	proj := f.id["proj"]
	body := "### 질문\n무엇으로 할까\n### 보기: 가\n첫 길\n### 보기: 나 (추천)\n둘째 길\n### 보기: 가, 나 (추천)\n둘 다\n선택: 가 | 나 (추천) | 가, 나 (추천)\n" +
		board.MultiChoiceLine + "\n"
	if err := f.st.AddItem(ctx(), model.Item{Project: "p", ID: "m", Title: "t", Body: body, CreatedSession: proj,
		Labels: []string{judge.StatusHuman}, Assignee: "owner"}); err != nil {
		t.Fatal(err)
	}
	f.beat(t, proj)
	if got := board.DirectivesOf(body, board.Bases{}).Choices; !slices.Contains(got, "가, 나 (추천)") {
		t.Fatalf("시험 본문의 보기 %q 에 가름 든 이름이 없다", got)
	}
	before := f.marksOf(t, "m")
	_, err := actResult(f.s.HumanAct(ownerDevice(), f.chatIn(t, "m", board.ActChoose, "가, 나 (추천)", proj, "cc-p", 1)))
	wantCode(t, "가름 든 보기 이름", err, CodeBadChoice)
	if got := f.marksOf(t, "m"); got != before {
		t.Fatalf("거절이 원장을 썼다 %+v → %+v", before, got)
	}
	in := f.chatIn(t, "m", board.ActChoose, "", proj, "cc-p", 2)
	in.Choices = []string{"가", "나 (추천)"}
	if res, err := actResult(f.s.HumanAct(ownerDevice(), in)); err != nil || res.Outcome != OutcomeChosen {
		t.Fatalf("가름 없는 묶음 = %q: %v", res.Outcome, err)
	}
}

// 물음 지문(ask_hash): 선택 이름 · 차례 · 세대가 그대로여도 제목 · 질문 · 보기 설명이 바뀌었으면 사람이 본 물음이 아니다 - 409 ask_changed ·
// 쓰기 0. 물음 아닌 본문(결정 꼴 밖 메모)만 바뀌면 같은 지문이라 그대로 적힌다. 칸을 안 싣는 옛 훅은 대조하지 않는다(섞인 판 - 옛 동작).
func TestChatAnswerAskHashCatchesAChangedQuestion(t *testing.T) {
	f := newAckFixture(t)
	proj := f.id["proj"]
	f.askCard(t, "p", "a", proj)
	f.askCard(t, "p", "b", proj)
	f.beat(t, proj)
	seen := map[string]string{}
	for _, c := range f.s.NoticeAsks(ownerDevice(), proj, "cc-p").Open {
		seen[c.Item] = c.AskHash
	}
	if seen["a"] == "" || seen["a"] != board.AskHash("t-a", askBody, board.ChoicesOf(askBody)) {
		t.Fatalf("notices 의 물음 지문 %q", seen["a"])
	}
	amend := func(id, body string) {
		t.Helper()
		if err := f.st.Tx(ctx(), func(tx *store.Tx) error {
			_, err := tx.AmendItem("p", id, store.AmendPatch{Body: &body, Reason: "시험 고치기"}, "")
			return err
		}); err != nil {
			t.Fatal(err)
		}
	}
	amend("a", strings.Replace(askBody, "무엇으로 할까", "백업은 언제 할까", 1)) // 보기 이름 · 보기 지문은 그대로
	in := f.chatIn(t, "a", board.ActChoose, "가", proj, "cc-p", 1)
	if in.OptsHash != judge.OptsHash(board.ChoicesOf(askBody)) {
		t.Fatal("시험 전제: 보기 지문이 바뀌면 안 된다")
	}
	before := f.marksOf(t, "a")
	in.AskHash = seen["a"]
	_, err := actResult(f.s.HumanAct(ownerDevice(), in))
	wantCode(t, "질문이 바뀐 카드의 옛 답", err, CodeAskChanged)
	if got := f.marksOf(t, "a"); got != before {
		t.Errorf("물음 지문 거절이 원장을 썼다 %+v → %+v", before, got)
	}
	old := f.chatIn(t, "a", board.ActChoose, "가", proj, "cc-p", 2) // 옛 훅: ask_hash 없음
	if res, err := actResult(f.s.HumanAct(ownerDevice(), old)); err != nil || res.Outcome != OutcomeChosen {
		t.Fatalf("물음 지문 없는 옛 훅의 답 = %q: %v, want chosen(대조 안 함)", res.Outcome, err)
	}
	amend("b", "메모: 물음과 무관한 줄\n\n"+askBody)
	kept := f.chatIn(t, "b", board.ActChoose, "가", proj, "cc-p", 3)
	kept.AskHash = seen["b"]
	if res, err := actResult(f.s.HumanAct(ownerDevice(), kept)); err != nil || res.Outcome != OutcomeChosen {
		t.Fatalf("물음 밖 본문만 바뀐 카드의 답 = %q: %v, want chosen", res.Outcome, err)
	}
}

// 채팅 결정 꼴 카드의 대체(cmd/fd 의 supersedeAsks): 같은 대화가 같은 보기로 다시 물어 새 카드를 열면, 앞 카드를 열기 전 스냅숏(notices asks)의
// 물은 차례 · 세대를 조건으로 실은 finish dropped 로 닫는다 - 물은 대화의 닫기라 관문을 지난다. 대체된 카드로 늦게 온 채팅 답은 고름 없이 닫힌
// 카드라 409 item_closed(쓰기 0)다. 스냅숏 뒤 사람이 보드에서 먼저 골랐으면 물은 차례 조건은 그대로라 못 가르고, 답 있는 물음 카드의
// 폐기 거절(refuseDroppingAnsweredAsk - 409 already_chosen, 쓰기 · 이벤트 0)이 막아 고른 값이 그대로 남는다.
func TestSupersededAskRefusesTheLateAnswer(t *testing.T) {
	f := newAckFixture(t)
	proj := f.id["proj"]
	for _, id := range []string{"old", "raced"} {
		if err := f.st.AddItem(ctx(), model.Item{Project: "p", ID: id, Title: "t", Body: askBody, CreatedSession: proj,
			Labels: []string{judge.StatusHuman, board.SrcChatAsk}, Assignee: "owner"}); err != nil {
			t.Fatal(err)
		}
	}
	f.beat(t, proj)
	snap := map[string]AskCard{}
	for _, c := range f.s.NoticeAsks(ownerDevice(), proj, "cc-p").Open {
		snap[c.Item] = c
	}
	if snap["old"].AskedTurn <= 0 || snap["old"].AskedMark <= 0 || snap["raced"].AskedTurn <= 0 {
		t.Fatalf("스냅숏 %+v - 두 카드가 이 대화의 열린 물음이어야 한다", snap)
	}
	supersede := func(id string) error {
		_, err := f.s.Finish(ctx(), FinishInput{Project: "p", SessionID: proj, SessionCC: "cc-p", ItemID: id, Outcome: model.ItemDropped,
			Title: "다시 물은 질문으로 대체", Body: "새 카드로 대체했다", CloseReason: "superseded by new", ExpectTurn: snap[id].AskedTurn,
			ExpectMark: snap[id].AskedMark})
		return err
	}

	if err := supersede("old"); err != nil || f.itemOf(t, "old").State != model.ItemDropped {
		t.Fatalf("대체 닫기 = %v · 상태 %s - dropped 로 닫혀야 한다", err, f.itemOf(t, "old").State)
	}
	before := f.marksOf(t, "old")
	_, err := actResult(f.s.HumanAct(ownerDevice(), f.chatIn(t, "old", board.ActChoose, "나 (추천)", proj, "cc-p", 7)))
	wantCode(t, "대체된 카드의 늦은 채팅 답", err, CodeItemClosed)
	if got := f.marksOf(t, "old"); got != before {
		t.Fatalf("늦은 답이 원장을 썼다 %+v → %+v", before, got)
	}

	f.chooseOn(t, "p", "raced", "가")
	finishEvents := func() int {
		return countRows(t, f.st, `SELECT count(*) FROM event WHERE kind LIKE 'item.finish%' AND (payload::json ->> 'item') = 'raced'`)
	}
	racedBefore := finishEvents()
	wantCode(t, "스냅숏 뒤 보드에서 고른 카드의 대체 닫기", supersede("raced"), CodeAlreadyChosen)
	if n := finishEvents(); n != racedBefore {
		t.Fatalf("거절된 대체 닫기가 이벤트를 남겼다(%d → %d)", racedBefore, n)
	}
	if it, v := f.itemOf(t, "raced"), f.shownView(t, "raced"); it.State.Closed() || v.Chosen != "가" {
		t.Fatalf("거절된 대체 뒤 상태 %s · 고른 값 %q - 열린 채 「가」여야 한다", it.State, v.Chosen)
	}

	// 작업 카드(채팅 · 도구가 연 묻기 카드가 아님)는 고른 뒤에도 폐기로 닫힌다 - 이 거절은 묻기 카드만이다.
	f.askCard(t, "p", "work", proj)
	f.chooseOn(t, "p", "work", "가")
	if _, err := f.s.Finish(ctx(), FinishInput{Project: "p", SessionID: proj, ItemID: "work", Outcome: model.ItemDropped, Title: "t",
		Body: "버린다", CloseReason: "뜻을 잃었다"}); err != nil || f.itemOf(t, "work").State != model.ItemDropped {
		t.Fatalf("고른 작업 카드의 폐기 = %v · 상태 %s - 닫혀야 한다", err, f.itemOf(t, "work").State)
	}
}

// 판올림 창: 옛 판 지문(「a0:…」 - 옛 서버의 notices 가 낸 값)을 싣고 정산하는 채팅 답은 물음이 그대로면 받아들여진다 - 서버는 요청이 본
// 지문의 판 함수로 지금 물음을 다시 지어 맞댄다(board.AskHashAs). 같은 옛 판이라도 다른 물음의 지문이면 ask_changed(쓰기 0)다.
func TestChatAnswerAcceptsAnOlderAskHashVersion(t *testing.T) {
	restore := board.AddAskHashVersionForTest("a0", func(title, _ string, _ []string) string { return "old-" + title })
	t.Cleanup(restore)
	f := newAckFixture(t)
	proj := f.id["proj"]
	f.askCard(t, "p", "a", proj)
	f.askCard(t, "p", "b", proj)
	f.beat(t, proj)
	stale := f.chatIn(t, "b", board.ActChoose, "가", proj, "cc-p", 1)
	stale.AskHash = "a0:old-다른 물음"
	before := f.marksOf(t, "b")
	_, err := actResult(f.s.HumanAct(ownerDevice(), stale))
	wantCode(t, "옛 판의 다른 물음 지문", err, CodeAskChanged)
	if got := f.marksOf(t, "b"); got != before {
		t.Fatalf("거절이 원장을 썼다 %+v → %+v", before, got)
	}
	in := f.chatIn(t, "a", board.ActChoose, "가", proj, "cc-p", 2)
	in.AskHash = "a0:old-" + f.itemOf(t, "a").Title
	if res, err := actResult(f.s.HumanAct(ownerDevice(), in)); err != nil || res.Outcome != OutcomeChosen {
		t.Fatalf("옛 판 지문의 같은 물음 답 = %q: %v, want chosen", res.Outcome, err)
	}
}

// 채팅 답이 후보(item.answer_candidate - 확인 줄을 기다린다)로 닿은 묻기 카드는 지금 차례에 고른 답이 없어도 대체 닫기(finish dropped)가
// 409 already_chosen 으로 거절된다(쓰기 · 이벤트 0, 후보는 그대로 지금 후보다). 대체를 모은 스냅숏(notices asks)이 후보 전이라 물은 차례
// 조건으로는 못 가른다. 지난 차례(다시 물은 앞)의 후보는 막지 않고, 작업 카드는 후보가 있어도 폐기로 닫힌다.
func TestSupersedeRefusesACardWithACandidate(t *testing.T) {
	f := newAckFixture(t)
	proj := f.id["proj"]
	for _, id := range []string{"cand", "reasked"} {
		if err := f.st.AddItem(ctx(), model.Item{Project: "p", ID: id, Title: "t", Body: askBody, CreatedSession: proj,
			Labels: []string{judge.StatusHuman, board.SrcChatAsk}, Assignee: "owner"}); err != nil {
			t.Fatal(err)
		}
	}
	f.askCard(t, "p", "work", proj)
	f.beat(t, proj)
	snap := func() map[string]AskCard {
		out := map[string]AskCard{}
		for _, c := range f.s.NoticeAsks(ownerDevice(), proj, "cc-p").Open {
			out[c.Item] = c
		}
		return out
	}
	before := snap()
	candidate := func(id, tok string, seq int64) {
		t.Helper()
		in := f.chatIn(t, id, board.ActCandidate, "가", proj, "cc-p", seq)
		in.Candidate = tok
		if res, err := actResult(f.s.HumanAct(ownerDevice(), in)); err != nil || res.Outcome != OutcomeCandidate {
			t.Fatalf("%s 후보 = %q: %v", id, res.Outcome, err)
		}
	}
	drop := func(id string, c AskCard) error {
		_, err := f.s.Finish(ctx(), FinishInput{Project: "p", SessionID: proj, SessionCC: "cc-p", ItemID: id, Outcome: model.ItemDropped,
			Title: "다시 물은 질문으로 대체", Body: "새 카드로 대체했다", CloseReason: "superseded by new", ExpectTurn: c.AskedTurn,
			ExpectMark: c.AskedMark})
		return err
	}
	finishEvents := func(id string) int {
		return countRows(t, f.st, `SELECT count(*) FROM event WHERE kind LIKE 'item.finish%' AND (payload::json ->> 'item') = $1`, id)
	}

	candidate("cand", "c0000cad1", 1)
	m0, e0 := f.marksOf(t, "cand"), finishEvents("cand")
	wantCode(t, "후보가 닿은 카드의 대체 닫기", drop("cand", before["cand"]), CodeAlreadyChosen)
	if got, n := f.marksOf(t, "cand"), finishEvents("cand"); got != m0 || n != e0 || f.itemOf(t, "cand").State.Closed() {
		t.Fatalf("거절된 대체가 원장을 썼다 - 자국 %+v → %+v, 마무리 이벤트 %d → %d, 상태 %s", m0, got, e0, n, f.itemOf(t, "cand").State)
	}
	if c := snap()["cand"]; c.Candidate != "c0000cad1" {
		t.Fatalf("거절 뒤 지금 후보 %q - 그대로 c0000cad1 여야 한다", c.Candidate)
	}

	// 다시 물어 새 차례에 들어가면 앞 차례의 후보는 낡았다 - 그 카드의 대체는 선다.
	candidate("reasked", "c000ead01", 2)
	if err := f.st.Tx(ctx(), func(tx *store.Tx) error { return tx.EnterHumanTurn("p", "reasked", proj) }); err != nil {
		t.Fatal(err)
	}
	now := snap()["reasked"]
	if now.Candidate != "" || now.AskedTurn == before["reasked"].AskedTurn {
		t.Fatalf("다시 물은 뒤 스냅숏 %+v - 새 차례 · 빈 후보여야 한다", now)
	}
	if err := drop("reasked", now); err != nil || f.itemOf(t, "reasked").State != model.ItemDropped {
		t.Fatalf("지난 차례 후보뿐인 카드의 대체 = %v · 상태 %s - dropped 로 닫혀야 한다", err, f.itemOf(t, "reasked").State)
	}

	// 작업 카드(채팅 · 도구가 연 묻기 카드가 아님)는 후보가 있어도 폐기로 닫힌다.
	candidate("work", "c0000bee1", 3)
	if _, err := f.s.Finish(ctx(), FinishInput{Project: "p", SessionID: proj, ItemID: "work", Outcome: model.ItemDropped, Title: "t",
		Body: "버린다", CloseReason: "뜻을 잃었다"}); err != nil || f.itemOf(t, "work").State != model.ItemDropped {
		t.Fatalf("후보 있는 작업 카드의 폐기 = %v · 상태 %s - 닫혀야 한다", err, f.itemOf(t, "work").State)
	}
}

// 채팅이 연 결정 꼴 카드(결정 칸 · src:chat-ask)의 물음 지문은 서버 스냅숏(NoticeAsks)과 클라이언트가 board.DecisionAskHash 로 미리 잰
// 값이 같다 - 글자 그대로 되물은 앞 카드의 대체 판정(cmd/fd 의 Stop 자식)이 이 같음에 기댄다. 배경의 문단 나눔 · 끝 공백도 같게 잰다.
func TestChatAskCardHashMatchesTheClient(t *testing.T) {
	f := newAckFixture(t)
	proj := f.id["proj"]
	title := "배포 시점을 정해야 합니다."
	in := board.DecisionInput{Question: "배포는 언제 할까요?", Background: title + "\n\n배포는 언제 할까요?  ",
		Options:   []board.OptionInput{{Name: "지금", Body: "오늘 낸다"}, {Name: "나중에", Body: "다음 주에 낸다"}},
		Recommend: board.RecommendInput{Name: "지금", Why: "오늘 낸다"}}
	if _, err := f.s.AddItem(ownerDevice(), AddItemInput{Project: "p", SessionID: proj, ID: "chat-ask-hash0001", Title: title,
		Labels: []string{board.SrcChatAsk}, Card: &board.CardFields{Decision: &in}}); err != nil {
		t.Fatal(err)
	}
	f.beat(t, proj)
	for _, c := range f.s.NoticeAsks(ownerDevice(), proj, "cc-p").Open {
		if c.Item == "chat-ask-hash0001" {
			if want := board.DecisionAskHash(title, in); c.AskHash != want || want == board.DecisionAskHash(title+" ", in) {
				t.Fatalf("스냅숏 지문 %q, 클라이언트 지문 %q - 같아야 하고 제목이 바뀌면 달라야 한다", c.AskHash, want)
			}
			return
		}
	}
	t.Fatal("채팅이 연 결정 꼴 카드가 이 대화의 열린 물음에 없다")
}
