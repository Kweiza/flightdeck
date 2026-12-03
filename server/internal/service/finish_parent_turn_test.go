package service

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/kweiza/flightdeck/internal/model"
	"github.com/kweiza/flightdeck/internal/store"
)

// 마지막 자식을 닫은 마무리의 「닫을 차례」 꼬리(FinishResult.ParentTurn)와 그 원장 기록(item.children_closed)을 제품 경로(add · pick ·
// finish)로 잰다: 마지막 자식에서만 · 같은 finish 가 만든 형제 후속이 있으면 아니다 · 쥔 쪽(없음 · 자기 · 남) · 범위 밖은 쥔 쪽 ·
// 명령 0 · 꼬리 읽기 실패는 마무리 · 기록을 안 죽인다.

func turnFixture(t *testing.T, kids ...string) (*Service, *store.Store, string, string) {
	t.Helper()
	s, st := newSvc(t)
	repo := newRepo(t)
	me := openSession(t, s, "p", repo, repo, "cc-me", "나")
	other := openSession(t, s, "p", repo, repo, "cc-other", "남")
	addItem(t, s, "p", "P", nil, nil)
	for _, k := range kids {
		addChild(t, s, "p", k, "P")
	}
	return s, st, me.Session.ID, other.Session.ID
}

func pickFinish(t *testing.T, s *Service, sess, id string, ups ...FollowupInput) FinishResult {
	t.Helper()
	if _, err := s.Pick(ctx(), PickInput{Project: "p", SessionID: sess, ItemID: id}); err != nil {
		t.Fatalf("%s 선점 실패: %v", id, err)
	}
	res, err := s.Finish(ctx(), FinishInput{Project: "p", SessionID: sess, ItemID: id, Outcome: model.ItemDone,
		Title: id + " 마무리", Body: "무엇을 왜 했나", Followups: ups})
	if err != nil {
		t.Fatalf("%s 마무리 실패: %v", id, err)
	}
	return res
}

func closedEventCount(t *testing.T, st *store.Store) int {
	t.Helper()
	return countRows(t, st, `SELECT count(*) FROM event WHERE kind = $1`, store.EventItemChildrenClosed)
}

// C-1 · C-14: 첫 자식은 꼬리가 없고, 마지막 자식의 마무리는 꼬리(쥔 쪽 없음 · 부모 pick 명령)와 기록 하나를 낸다. 부모는 열린 채이고
// 그 pick 명령이 그대로 선다(자식이 다 닫혔다).
func TestFinishLastChildCarriesTheParentTurn(t *testing.T) {
	s, st, me, _ := turnFixture(t, "C1", "C2")
	if res := pickFinish(t, s, me, "C1"); res.ParentTurn != nil {
		t.Fatalf("열린 형제가 있는데 꼬리 %+v", res.ParentTurn)
	}
	res := pickFinish(t, s, me, "C2")
	pt := res.ParentTurn
	if pt == nil || pt.Parent != (model.ItemRef{Project: "p", Item: "P"}) || pt.Total != 2 || pt.Holder != model.ParentHolderNone ||
		pt.OutOfScope || pt.Unread || !slices.Equal(pt.Commands, []string{"fd pick P --project p"}) {
		t.Fatalf("꼬리 = %+v", pt)
	}
	if n := closedEventCount(t, st); n != 1 {
		t.Fatalf("기록 %d, 원하는 것 1", n)
	}
	if n := countRows(t, st, `SELECT count(*) FROM event WHERE kind = $1 AND session_id = $2 AND payload::jsonb->>'via' = 'finish'`,
		store.EventItemChildrenClosed, me); n != 1 {
		t.Fatalf("기록의 세션 · 입구가 다르다(%d)", n)
	}
	if it, err := st.GetItem(ctx(), "p", "P"); err != nil || it.State != model.ItemOpen {
		t.Fatalf("부모 = %v %v - 자동으로 닫지 않는다", it.State, err)
	}
	if _, err := s.Pick(ctx(), PickInput{Project: "p", SessionID: me, ItemID: "P"}); err != nil {
		t.Fatalf("다 닫힌 부모의 pick: %v", err)
	}
}

// C-3: 마지막 자식의 마무리가 형제 후속(기본 부모 = 같은 부모)을 만들면 다 닫힌 것이 아니다 - 꼬리 · 기록 0.
func TestFinishWithASiblingFollowupIsNotTheTurn(t *testing.T) {
	s, st, me, _ := turnFixture(t, "C1")
	res := pickFinish(t, s, me, "C1", FollowupInput{ID: "C3", Title: "남은 일", Body: "자식으로 남는다"})
	if res.ParentTurn != nil || closedEventCount(t, st) != 0 {
		t.Fatalf("형제 후속이 생겼는데 꼬리 %+v · 기록 %d", res.ParentTurn, closedEventCount(t, st))
	}
	if it, err := st.GetItem(ctx(), "p", "C3"); err != nil || it.Parent == nil || it.Parent.Item != "P" {
		t.Fatalf("후속의 부모 = %+v %v (전제: 기본 부모가 같은 부모)", it.Parent, err)
	}
}

// C-10: 부모를 남이 쥐었으면 그 세션 · 명령 0, 이 세션이 쥐었으면 self · 명령 0.
func TestFinishParentTurnNamesTheHolder(t *testing.T) {
	s, st, me, other := turnFixture(t)
	if _, err := s.Pick(ctx(), PickInput{Project: "p", SessionID: other, ItemID: "P"}); err != nil {
		t.Fatal(err)
	}
	addChild(t, s, "p", "C1", "P")
	pt := pickFinish(t, s, me, "C1").ParentTurn
	if pt == nil || pt.Holder != model.ParentHolderOther || pt.HolderSession != other || len(pt.Commands) != 0 {
		t.Fatalf("남이 쥠: %+v", pt)
	}
	addChild(t, s, "p", "C2", "P")
	pt = pickFinish(t, s, other, "C2").ParentTurn
	if pt == nil || pt.Holder != model.ParentHolderSelf || pt.HolderSession != "" || len(pt.Commands) != 0 {
		t.Fatalf("자기가 쥠: %+v", pt)
	}
	if n := closedEventCount(t, st); n != 2 {
		t.Fatalf("기록 %d, 원하는 것 2(전이 두 번)", n)
	}
}

// C-11: 부모가 읽기 범위 밖이면 최초 JSON 에 쥔 세션 · 명령이 0 이다(직렬화 전에 거른다). 기록은 그대로 하나다.
func TestFinishParentTurnOutOfScopeCarriesNoHolder(t *testing.T) {
	s, st, me, other := turnFixture(t)
	if _, err := s.Pick(ctx(), PickInput{Project: "p", SessionID: other, ItemID: "P"}); err != nil {
		t.Fatal(err)
	}
	addChild(t, s, "p", "C1", "P")
	s.scopeHook = replaceScope(func(context.Context, store.ScopeReader, string) (bool, error) { return false, nil })
	defer func() { s.scopeHook = nil }()
	res := pickFinish(t, s, me, "C1")
	pt := res.ParentTurn
	if pt == nil || !pt.OutOfScope || pt.Holder != "" || pt.HolderSession != "" || len(pt.Commands) != 0 {
		t.Fatalf("범위 밖 꼬리 = %+v", pt)
	}
	b, err := json.Marshal(res)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(b), `"holder`) || strings.Contains(string(b), other) || strings.Contains(string(b), "fd pick") {
		t.Fatalf("범위 밖 쥔 쪽 · 명령이 JSON 에 실렸다: %s", b)
	}
	if n := closedEventCount(t, st); n != 1 {
		t.Fatalf("기록 %d, 원하는 것 1", n)
	}
}

// C-8(결정 6): 꼬리 읽기(범위 · 쥔 세션)가 실패해도 마무리 · 판단 · 기록은 커밋되고 꼬리는 「못 읽었다」다.
func TestFinishParentTurnReadFailureKeepsTheFinish(t *testing.T) {
	s, st, me, _ := turnFixture(t, "C1")
	s.scopeHook = replaceScope(func(context.Context, store.ScopeReader, string) (bool, error) {
		return false, errors.New("끼운 범위 판정 실패")
	})
	defer func() { s.scopeHook = nil }()
	res := pickFinish(t, s, me, "C1")
	if pt := res.ParentTurn; pt == nil || !pt.Unread || pt.Holder != "" || len(pt.Commands) != 0 || pt.Total != 1 {
		t.Fatalf("꼬리 = %+v", pt)
	}
	if n := closedEventCount(t, st); n != 1 {
		t.Fatalf("기록 %d", n)
	}
	if n := countRows(t, st, `SELECT count(*) FROM judgment j JOIN judgment_link l ON l.judgment_id = j.id
		WHERE l.target_kind = 'item' AND l.target_id = 'C1'`); n != 1 {
		t.Fatalf("판단 %d, 원하는 것 1", n)
	}
}

// 다른 키로 같은 마지막 자식을 다시 마무리하면 거절이고 첫 판단 · 기록이 그대로다(닫힘 전이 술어).
func TestFinishAgainDoesNotRefireTheTurn(t *testing.T) {
	s, st, me, _ := turnFixture(t, "C1")
	pickFinish(t, s, me, "C1")
	_, err := s.Finish(ctx(), FinishInput{Project: "p", SessionID: me, ItemID: "C1", Outcome: model.ItemDone, Title: "또", Body: "또"})
	var closed *store.ItemClosedError
	if !errors.As(err, &closed) {
		t.Fatalf("다시 마무리 = %v, 원하는 것 ItemClosedError", err)
	}
	if n := closedEventCount(t, st); n != 1 {
		t.Fatalf("기록 %d, 원하는 것 1", n)
	}
}

// 보드의 칩 재료: dashboard 의 open_families 가 열린 부모의 자식 셈을 같은 스냅숏으로 낸다(자식이 다 닫힌 부모는 열린 0). 자식 없는
// 카드 · 자식 자신은 칸이 없다.
func TestBoardCarriesOpenFamilies(t *testing.T) {
	s, _, me, _ := turnFixture(t, "C1", "C2")
	pickFinish(t, s, me, "C1")
	view, err := s.Board(ctx(), "p", BoardOptions{IncludeQueue: true})
	if err != nil {
		t.Fatal(err)
	}
	if got := view.OpenFamilies; len(got) != 1 || got["P"] != (model.ChildCount{Open: 1, Total: 2}) {
		t.Fatalf("open_families = %+v", got)
	}
	pickFinish(t, s, me, "C2")
	view, err = s.Board(ctx(), "p", BoardOptions{IncludeQueue: true})
	if err != nil {
		t.Fatal(err)
	}
	if got := view.OpenFamilies["P"]; got != (model.ChildCount{Open: 0, Total: 2}) {
		t.Fatalf("다 닫힌 뒤 = %+v", got)
	}
}

// replaceScope 는 서비스의 열람 범위를 통째로 f 로 바꾸는 끼움(Service.scopeHook)이다.
func replaceScope(f store.FamilyScope) func(store.FamilyScope) store.FamilyScope {
	return func(store.FamilyScope) store.FamilyScope { return f }
}
