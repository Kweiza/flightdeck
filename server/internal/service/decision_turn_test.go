package service

import (
	"errors"
	"maps"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/kweiza/flightdeck/internal/board"
	"github.com/kweiza/flightdeck/internal/judge"
	"github.com/kweiza/flightdeck/internal/model"
	"github.com/kweiza/flightdeck/internal/store"
)

// 결정 칸 카드는 서버가 꼬리표 계획 앞에서 사람 차례로 들인다(admitDecisionTurn): 문 둘(add · finish 후속)에서 status:human + 담당자
// 기본값 + 진입 기록이 등록과 한 Tx 다. amend 는 꼬리표를 안 바꾼다.

// entries 는 카드의 진입 기록(item.human_turn) 수다.
func entries(t *testing.T, st *store.Store, project, item string) int {
	t.Helper()
	return countRows(t, st, `SELECT count(*) FROM event WHERE project = $1 AND kind = 'item.human_turn' AND (payload::json ->> 'item') = $2`,
		project, item)
}

func decisionCard() *board.CardFields { return &board.CardFields{Decision: ccDecision()} }

// add 문: 결정 칸만 준 카드는 사람 차례(새 철자) + 담당자 기본값(공용 주체 → 소유자) + 진입 기록 하나이고 응답 turn 이 entered 다. 꼬리표를
// 함께 줘도(옛 철자 포함) 같은 결과 · 진입 기록 하나, 이미 다른 사람 상태면 그대로, 결정 칸이 없으면 그대로다.
func TestAddDecisionCardEntersHumanTurn(t *testing.T) {
	f := newHumanFixture(t, true)
	cases := []struct {
		id         string
		labels     []string
		card       *board.CardFields
		wantLabels []string
		wantAssign string
		wantTurn   string
		wantEntry  int
	}{
		{"dec", nil, decisionCard(), []string{judge.StatusHuman}, store.OwnerAccountID, TurnEntered, 1},
		{"dec-human", []string{judge.StatusHuman}, decisionCard(), []string{judge.StatusHuman}, store.OwnerAccountID, TurnEntered, 1},
		{"dec-owner", []string{"status:owner", "m"}, decisionCard(), []string{judge.StatusHuman, "m"}, store.OwnerAccountID, TurnEntered, 1},
		{"dec-done", []string{judge.StatusHumanDone}, decisionCard(), []string{judge.StatusHumanDone}, "", "", 0},
		{"plain", []string{"m"}, nil, []string{"m"}, "", "", 0},
		{"lines-only", nil, &board.CardFields{Lines: &board.LinesInput{Human: &[]string{"확인해 줘"}}}, []string{}, "", "", 0},
	}
	for _, c := range cases {
		t.Run(c.id, func(t *testing.T) {
			res, err := f.s.AddItem(sharedCtx(), AddItemInput{Project: "p", ID: c.id, Title: "고를 일", Body: "앞 글", Labels: c.labels, Card: c.card})
			if err != nil {
				t.Fatal(err)
			}
			it := f.item(t, c.id)
			if !slices.Equal(it.Labels, c.wantLabels) && !(len(it.Labels) == 0 && len(c.wantLabels) == 0) {
				t.Errorf("꼬리표 = %v, want %v", it.Labels, c.wantLabels)
			}
			if it.Assignee != c.wantAssign {
				t.Errorf("담당자 = %q, want %q", it.Assignee, c.wantAssign)
			}
			if res.Turn != c.wantTurn {
				t.Errorf("turn = %q, want %q", res.Turn, c.wantTurn)
			}
			if n := entries(t, f.st, "p", c.id); n != c.wantEntry {
				t.Errorf("진입 기록 %d건, want %d", n, c.wantEntry)
			}
		})
	}
}

// REST 등록(AddAsk - 업무 트랜잭션 멱등)도 같은 길이다: 봉인한 201 이 turn 을 싣고, 같은 키의 재시도는 그 바이트를 받으며 진입 기록을 더
// 남기지 않는다.
func TestAddAskSealsTheDecisionTurn(t *testing.T) {
	f := newHumanFixture(t, true)
	in := AddItemInput{Project: "p", ID: "dec", Title: "고를 일", Body: "앞 글", Card: decisionCard()}
	idem := TxIdem{Key: "k-dec", FP: "fp-k-dec", ContentType: "application/json; charset=utf-8", TTL: time.Hour, Max: 64}
	first, err := f.s.AddAsk(sharedCtx(), in, idem)
	if err != nil {
		t.Fatal(err)
	}
	if first.Result.Turn != TurnEntered || !strings.Contains(string(first.Body), `"turn":"entered"`) {
		t.Fatalf("첫 응답 turn = %q / 봉인 바이트 %s", first.Result.Turn, first.Body)
	}
	again, err := f.s.AddAsk(sharedCtx(), in, idem)
	if err != nil {
		t.Fatal(err)
	}
	if !again.Replayed || string(again.Body) != string(first.Body) {
		t.Fatalf("재시도가 첫 바이트를 재생하지 않았다: replayed=%v", again.Replayed)
	}
	if n := entries(t, f.st, "p", "dec"); n != 1 {
		t.Fatalf("진입 기록 %d건, want 1", n)
	}
}

// status:running 이 있는 결정 카드는 꼬리표만 더한다 - 보드의 열은 board.Column 순서대로 진행 중이다(의도). 띄운 세션 · 담당자 기본값은
// 같은 계획에서 정해진다(회원 기기 → 소유자). 그 카드를 쥐어도(선점 중) 사람 상태 꼬리표는 그대로이고 열은 진행 중이다.
func TestRunningDecisionCardKeepsTheRunningColumn(t *testing.T) {
	f := newHumanFixture(t, true)
	res, err := f.s.AddItem(aliceDevice(), AddItemInput{Project: "p", ID: "dec", Title: "고를 일", Body: "앞 글", SessionID: f.sess,
		Labels: []string{judge.StatusRunning}, Card: decisionCard()})
	if err != nil {
		t.Fatal(err)
	}
	it := f.item(t, "dec")
	if !slices.Equal(it.Labels, []string{judge.StatusRunning, judge.StatusHuman}) || it.Assignee != store.OwnerAccountID ||
		it.DispatchedBy != f.sess || res.Turn != TurnEntered {
		t.Fatalf("dec = %v / %q / %q / turn %q", it.Labels, it.Assignee, it.DispatchedBy, res.Turn)
	}
	if col := board.Column(it, false); col != board.ColumnRunning {
		t.Fatalf("열 = %s, want 진행 중", col)
	}
	if _, err := f.s.AddItem(sharedCtx(), AddItemInput{Project: "p", ID: "held", Title: "고를 일", Body: "앞 글", Card: decisionCard()}); err != nil {
		t.Fatal(err)
	}
	if err := f.st.Tx(ctx(), func(tx *store.Tx) error {
		_, err := tx.ClaimItem("p", "held", f.sess, time.Now())
		return err
	}); err != nil {
		t.Fatal(err)
	}
	held := f.item(t, "held")
	if !slices.Equal(held.Labels, []string{judge.StatusHuman}) || held.Assignee != store.OwnerAccountID {
		t.Fatalf("선점 뒤 = %v / %q", held.Labels, held.Assignee)
	}
	if col := board.Column(held, true); col != board.ColumnRunning {
		t.Fatalf("선점 중 열 = %s, want 진행 중", col)
	}
}

// 담당자를 정할 계정이 없는 원장의 결정 카드 add 는 status:human 을 단 add 와 같은 409 no_assignee_account 이고 원장 변화가 0 이다
// (planLabelWrite 의 규칙 그대로 - 담당자 없는 사람 차례를 만들지 않는다).
func TestAddDecisionCardWithoutAnyAccountIsRefused(t *testing.T) {
	f := newHumanFixture(t, false)
	before := countRows(t, f.st, `SELECT count(*) FROM event`)
	_, err := f.s.AddItem(sharedCtx(), AddItemInput{Project: "p", ID: "dec", Title: "고를 일", Body: "앞 글", Card: decisionCard()})
	var refused *AssignRefusedError
	if !errors.As(err, &refused) || refused.Code != CodeNoAssigneeAccount {
		t.Fatalf("err = %v, want no_assignee_account", err)
	}
	if n := countRows(t, f.st, `SELECT count(*) FROM item WHERE id = 'dec'`); n != 0 {
		t.Fatalf("거절됐는데 항목 %d건", n)
	}
	if after := countRows(t, f.st, `SELECT count(*) FROM event`); after != before {
		t.Fatalf("거절됐는데 이벤트 %d → %d", before, after)
	}
}

// 진입 기록은 등록과 한 Tx 다: 진입 기록 뒤의 문장(부모 쓰기의 item.parent 기록)이 실패하면 항목 · 진입 기록이 함께 없다.
func TestAddDecisionTurnRollsBackWithTheAdd(t *testing.T) {
	f := newHumanFixture(t, true)
	armParentEventFailure(t, f.st)
	_, err := f.s.AddItem(sharedCtx(), AddItemInput{Project: "p", ID: "dec", Title: "고를 일", Body: "앞 글", Card: decisionCard(),
		Parent: &model.ItemRef{Project: "p", Item: "x"}})
	if err == nil || !strings.Contains(err.Error(), "fd test") {
		t.Fatalf("err = %v - 부모 기록 실패 트리거가 안 닿았다", err)
	}
	if n := countRows(t, f.st, `SELECT count(*) FROM item WHERE id = 'dec'`); n != 0 {
		t.Fatalf("항목 %d건", n)
	}
	if n := entries(t, f.st, "p", "dec"); n != 0 {
		t.Fatalf("진입 기록 %d건", n)
	}
}

// decisionFinishFixture 는 소유자 계정이 있는(withOwner) 원장에서 세션이 항목 w 를 쥔 상태다.
func decisionFinishFixture(t *testing.T, withOwner bool) (*Service, *store.Store, string) {
	t.Helper()
	s, st := newSvc(t)
	repo, wt := newRepoWithWorktree(t, "feat")
	me := openSession(t, s, "p", repo, wt, "cc-1", "트랙")
	addItem(t, s, "p", "w", nil, nil)
	claimed(t, s, "p", me.Session.ID, "w")
	if withOwner {
		rawExec(t, st, `INSERT INTO account(id, login, display_name, role, created_at) VALUES ('owner', 'owner', 'owner', 'admin', '2026-01-01T00:00:00.000000Z')`)
	}
	return s, st, me.Session.ID
}

// finish 문: 결정 칸 후속은 사람 차례 + 담당자 기본값 + 진입 기록 하나이고 응답 followup_turns 에 실린다. 꼬리표를 함께 줘도 진입 기록
// 하나, 결정 칸 없는 후속은 그대로다.
func TestFinishDecisionFollowupEntersHumanTurn(t *testing.T) {
	s, st, sess := decisionFinishFixture(t, true)
	res, err := s.Finish(ctx(), FinishInput{
		Project: "p", SessionID: sess, ItemID: "w", Outcome: model.ItemDone, Title: "w", Body: "①…②…③…④…",
		Followups: []FollowupInput{
			{ID: "dec", Title: "고를 일", Body: "앞 글", Card: decisionCard()},
			{ID: "dec-owner", Title: "고를 일", Body: "앞 글", Labels: []string{"status:owner"}, Card: decisionCard()},
			{ID: "plain", Title: "보통", Body: "b"},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Followups) != 3 || len(res.SkippedFollowups) != 0 {
		t.Fatalf("followups=%d skipped=%v", len(res.Followups), res.SkippedFollowups)
	}
	if want := map[string]string{"dec": TurnEntered, "dec-owner": TurnEntered}; !maps.Equal(res.FollowupTurns, want) {
		t.Fatalf("followup_turns = %v, want %v", res.FollowupTurns, want)
	}
	for _, id := range []string{"dec", "dec-owner"} {
		it, err := st.GetItem(ctx(), "p", id)
		if err != nil {
			t.Fatal(err)
		}
		if !slices.Equal(it.Labels, []string{judge.StatusHuman}) || it.Assignee != store.OwnerAccountID {
			t.Errorf("%s = %v / %q", id, it.Labels, it.Assignee)
		}
		if n := entries(t, st, "p", id); n != 1 {
			t.Errorf("%s 진입 기록 %d건, want 1", id, n)
		}
	}
	if n := entries(t, st, "p", "plain"); n != 0 {
		t.Errorf("plain 진입 기록 %d건", n)
	}
}

// 담당자를 정할 수 없는 결정 칸 후속은 planLabelWrite 의 규칙대로 그 후속만 건너뛰고 판단은 남는다(finish 전체 실패가 아니다).
func TestFinishSkipsADecisionFollowupWithoutAnAssignee(t *testing.T) {
	s, st, sess := decisionFinishFixture(t, false)
	res, err := s.Finish(ctx(), FinishInput{
		Project: "p", SessionID: sess, ItemID: "w", Outcome: model.ItemDone, Title: "w", Body: "①…②…③…④…",
		Followups: []FollowupInput{
			{ID: "dec", Title: "고를 일", Body: "앞 글", Card: decisionCard()},
			{ID: "plain", Title: "보통", Body: "b"},
		},
	})
	if err != nil {
		t.Fatalf("담당자 거절이 판단까지 죽였다: %v", err)
	}
	if !slices.Equal(res.SkippedFollowups, []string{"dec"}) || len(res.Followups) != 1 || res.Followups[0].ID != "plain" || res.FollowupTurns != nil {
		t.Fatalf("skipped=%v followups=%v turns=%v", res.SkippedFollowups, res.Followups, res.FollowupTurns)
	}
	if n := countRows(t, st, `SELECT count(*) FROM judgment`); n != 1 {
		t.Errorf("판단 %d건", n)
	}
	if n := countRows(t, st, `SELECT count(*) FROM item WHERE id = 'dec'`); n != 0 {
		t.Errorf("건너뛴 후속이 %d건 만들어졌다", n)
	}
	if n := countRows(t, st, `SELECT count(*) FROM event WHERE kind = 'item.followup_skipped' AND payload LIKE '%"item":"dec"%'`); n != 1 {
		t.Errorf("건너뜀 기록 %d건", n)
	}
}

// amend 는 꼬리표를 안 쓰는 문이다: 열린 카드 · 닫힌 카드에 결정 칸을 새로 실어도 꼬리표 · 담당자 · 진입 기록이 그대로다.
func TestAmendDecisionDoesNotEnterHumanTurn(t *testing.T) {
	s, st, sess := decisionFinishFixture(t, true)
	addItem(t, s, "p", "open", nil, nil)
	if _, err := s.Finish(ctx(), FinishInput{Project: "p", SessionID: sess, ItemID: "w", Outcome: model.ItemDone, Title: "w", Body: "①…②…③…④…"}); err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{"open", "w"} {
		if _, err := s.AmendItem(ctx(), AmendInput{Project: "p", ItemID: id, Reason: "r", Card: decisionCard()}); err != nil {
			t.Fatalf("%s amend: %v", id, err)
		}
		it, err := st.GetItem(ctx(), "p", id)
		if err != nil {
			t.Fatal(err)
		}
		if !hasDecision(it.Body) {
			t.Fatalf("%s: 전제 - 결정 칸이 실리지 않았다", id)
		}
		if len(it.Labels) != 0 || it.Assignee != "" || entries(t, st, "p", id) != 0 {
			t.Errorf("%s amend 가 사람 차례를 바꿨다: %v / %q / 진입 %d", id, it.Labels, it.Assignee, entries(t, st, "p", id))
		}
	}
}
