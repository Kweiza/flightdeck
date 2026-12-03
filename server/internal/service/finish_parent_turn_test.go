package service

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/kweiza/flightdeck/internal/model"
	"github.com/kweiza/flightdeck/internal/store"
)

// 마지막 자식을 닫은 마무리의 「닫을 차례」 꼬리(FinishResult.ParentTurn)와 그 원장 기록(item.children_closed)을 제품 경로(add · pick ·
// finish)로 잰다: 마지막 자식에서만 · 같은 finish 가 만든 형제 후속이 있으면 아니다 · 쥔 쪽(없음 · 자기 · 남) · 범위 밖은 쥔 쪽 ·
// 명령 0 · 흡수할 수 있는(드라이버 오류가 아닌) 꼬리 읽기 실패는 마무리 · 기록을 안 죽인다.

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

// 첫 자식은 꼬리가 없고, 마지막 자식의 마무리는 꼬리(쥔 쪽 없음 · 부모 pick 명령)와 기록 하나를 낸다. 부모는 열린 채이고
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

// 마지막 자식의 마무리가 형제 후속(기본 부모 = 같은 부모)을 만들면 다 닫힌 것이 아니다 - 꼬리 · 기록 0.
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

// 부모를 남이 쥐었으면 그 세션 · 명령 0, 이 세션이 쥐었으면 self · 명령 0.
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

// 부모를 쥔 세션이 닫힌 카드면(옛 원장의 흔적 - 제품 길의 카드 닫기는 선점 든 카드를 거절한다) 꼬리는 쥔 쪽 other 에 표지(holder_ended)를
// 달고 명령 0 이다: 그 선점이 살아 있어 이 세션의 부모 pick 은 claim_held 로 거절된다(칠 명령을 내면 막다른 명령이다). 회수 뒤에는 선다.
func TestFinishParentTurnHolderIsAClosedCard(t *testing.T) {
	s, st, me, other := turnFixture(t)
	if _, err := s.Pick(ctx(), PickInput{Project: "p", SessionID: other, ItemID: "P"}); err != nil {
		t.Fatal(err)
	}
	addChild(t, s, "p", "C1", "P")
	rawExec(t, st, `UPDATE session SET state = 'done' WHERE id = '`+other+`'`)
	pt := pickFinish(t, s, me, "C1").ParentTurn
	if pt == nil || pt.Holder != model.ParentHolderOther || pt.HolderSession != other || !pt.HolderEnded || len(pt.Commands) != 0 {
		t.Fatalf("닫힌 카드가 쥔 부모의 꼬리 = %+v", pt)
	}
	_, err := s.Pick(ctx(), PickInput{Project: "p", SessionID: me, ItemID: "P"})
	var held *store.ClaimHeldError
	if !errors.As(err, &held) || held.Holder != other {
		t.Fatalf("닫힌 카드가 쥔 부모의 pick = %v, 원하는 것 ClaimHeldError(그래서 명령을 내지 않는다)", err)
	}
	if _, err := s.ReclaimClaim(ctx(), "p", "P", "", "쥔 세션이 닫힌 카드다"); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Pick(ctx(), PickInput{Project: "p", SessionID: me, ItemID: "P"}); err != nil {
		t.Fatalf("회수 뒤 부모 pick: %v", err)
	}
}

// 부모가 읽기 범위 밖이면 최초 JSON 에 쥔 세션 · 명령이 0 이다(직렬화 전에 거른다). 기록은 그대로 하나다. 범위는 끼움 없이 실제
// 판정(readScope - 세션 · 원장 · 명부)으로 잰다: 부모 Q 는 이 세션의 명부 밖 프로젝트 q 에 있고 q 의 세션이 쥐었다. 같은 부모를 명부에
// 넣으면 쥔 세션이 실리고(판정이 실제로 돈다), 세션 없이 닫으면 같은 프로젝트의 부모라도 범위 밖이다(세션 없음은 열람 확인이 아니다).
func TestFinishParentTurnOutOfScopeCarriesNoHolder(t *testing.T) {
	s, st, me, _ := turnFixture(t)
	repoQ := newRepo(t)
	qs := openSession(t, s, "q", repoQ, repoQ, "cc-q", "q쪽").Session.ID
	addItem(t, s, "q", "Q", nil, nil)
	if _, err := s.Pick(ctx(), PickInput{Project: "q", SessionID: qs, ItemID: "Q"}); err != nil {
		t.Fatal(err)
	}
	rawChild(t, st, "p", "C1", "q", "Q") // 명부 밖 프로젝트의 부모는 제품 길(add)이 막는다 - 부모 칸을 원장에 직접 쓴다
	res := pickFinish(t, s, me, "C1")
	pt := res.ParentTurn
	if pt == nil || !pt.OutOfScope || pt.Holder != "" || pt.HolderSession != "" || pt.HolderEnded || len(pt.Commands) != 0 || pt.Total != 1 {
		t.Fatalf("범위 밖 꼬리 = %+v", pt)
	}
	b, err := json.Marshal(res)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(b), `"out_of_scope":true`) || strings.Contains(string(b), `"holder`) || strings.Contains(string(b), qs) ||
		strings.Contains(string(b), "fd pick") {
		t.Fatalf("범위 밖 쥔 쪽 · 명령이 JSON 에 실렸거나 범위 밖 표지가 없다: %s", b)
	}
	if n := closedEventCount(t, st); n != 1 {
		t.Fatalf("기록 %d, 원하는 것 1", n)
	}

	// 대조: q 를 명부에 넣으면 같은 판정이 범위 안을 내고 쥔 세션이 실린다(명령 0 - 남이 쥐었다).
	if err := st.ReplaceWorkspaceMembers(ctx(), "p", []model.WorkspaceMember{{Project: "q", Path: "q"}}, time.Now()); err != nil {
		t.Fatal(err)
	}
	rawChild(t, st, "p", "C2", "q", "Q")
	if pt := pickFinish(t, s, me, "C2").ParentTurn; pt == nil || pt.OutOfScope || pt.Holder != model.ParentHolderOther ||
		pt.HolderSession != qs || len(pt.Commands) != 0 {
		t.Fatalf("명부 안 꼬리 = %+v", pt)
	}

	// 세션 없는 마무리: 같은 프로젝트의 아무도 안 쥔 부모라도 범위 밖이다(쥔 쪽 · 명령 0).
	addItem(t, s, "p", "P2", nil, nil)
	addChild(t, s, "p", "K", "P2")
	res, err = s.Finish(ctx(), FinishInput{Project: "p", ItemID: "K", Outcome: model.ItemDone, Title: "K 마무리", Body: "무엇을 왜 했나"})
	if err != nil {
		t.Fatal(err)
	}
	if pt := res.ParentTurn; pt == nil || !pt.OutOfScope || pt.Holder != "" || len(pt.Commands) != 0 {
		t.Fatalf("세션 없는 마무리의 꼬리 = %+v", pt)
	}
}

// 꼬리 읽기(범위 · 쥔 세션)가 흡수할 수 있는 실패(드라이버 오류가 아닌 범위 판정 오류)면 마무리 · 판단 · 기록은 커밋되고
// 꼬리는 「못 읽었다」다. 드라이버 오류는 흡수하지 않는다(parentTurnTail - 마무리 전체가 되감긴다).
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

// 꼬리의 범위 판정이 드라이버 오류(진짜 질의 실패 - 명부 표를 치웠다)로 실패하면 흡수하지 않는다: 마무리 전체(판단 · 종료 · 닫을 차례
// 기록)가 되감기고, 실패 원장(item.finish.fail)에는 겉말만 실린다 - 확인 못 한 부모 프로젝트 이름과 드라이버 원문은 서버 로그에만 간다.
func TestFinishParentTurnScopeDriverFailureRollsBackWithoutRawText(t *testing.T) {
	s, st, me, _ := turnFixture(t)
	const hidden = "scope-hidden-proj"
	projectRow(t, st, hidden)
	rawItem(t, st, hidden, "Q")
	rawChild(t, st, "p", "C1", hidden, "Q") // 명부 밖 프로젝트의 부모 - 범위 판정이 명부를 읽는다
	if _, err := s.Pick(ctx(), PickInput{Project: "p", SessionID: me, ItemID: "C1"}); err != nil {
		t.Fatal(err)
	}
	rawExec(t, st, `ALTER TABLE project_member RENAME TO project_member_gone`)
	_, err := s.Finish(ctx(), FinishInput{Project: "p", SessionID: me, ItemID: "C1", Outcome: model.ItemDone,
		Title: "C1 마무리", Body: "무엇을 왜 했나"})
	var se *store.ScopeError
	if !errors.As(err, &se) || !store.Unabsorbable(err) {
		t.Fatalf("마무리 = %T %v, 원하는 것 드라이버 오류를 품은 범위 판정 실패(*store.ScopeError)", err, err)
	}
	rawExec(t, st, `ALTER TABLE project_member_gone RENAME TO project_member`)
	if it, gerr := st.GetItem(ctx(), "p", "C1"); gerr != nil || it.State != model.ItemClaimed {
		t.Fatalf("되감긴 뒤 C1 = %v %v, 원하는 것 claimed", it.State, gerr)
	}
	if n := closedEventCount(t, st); n != 0 {
		t.Fatalf("닫을 차례 기록 %d - 되감겨야 한다", n)
	}
	if n := countRows(t, st, `SELECT count(*) FROM judgment j JOIN judgment_link l ON l.judgment_id = j.id
		WHERE l.target_kind = 'item' AND l.target_id = 'C1'`); n != 0 {
		t.Fatalf("판단 %d - 되감겨야 한다", n)
	}
	var payload string
	if qerr := st.DB().QueryRow(`SELECT payload FROM event WHERE kind = 'item.finish.fail'`).Scan(&payload); qerr != nil {
		t.Fatalf("실패 기록: %v", qerr)
	}
	var fail map[string]any
	if jerr := json.Unmarshal([]byte(payload), &fail); jerr != nil {
		t.Fatal(jerr)
	}
	if fail["error"] != errScopeUnread.Error() || strings.Contains(payload, hidden) || strings.Contains(payload, "project_member") ||
		strings.Contains(payload, "42P01") {
		t.Fatalf("실패 기록에 원문이 실렸다: %s", payload)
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

// 보드의 자식 셈을 못 읽으면(진짜 질의 실패 - 부모 칸을 묶을 수 없는 꼴로 바꿨다) 보드는 그대로 나오고 open_families 칸만 빠지며 family
// 축 실패(부분 표지 - 고정 문구, 원문은 서버 로그에만)가 남는다 - 칩은 부가 표시다. 「칸 없음」이지 빈 셈이 아니다(빈 셈이면 「자식
// 없음」으로 읽힌다).
func TestBoardFamilyCountFailureDropsOnlyTheChip(t *testing.T) {
	s, st, _, _ := turnFixture(t, "C1")
	rawExec(t, st, `DROP INDEX item_by_parent`, `ALTER TABLE item ALTER COLUMN parent_id TYPE xml USING parent_id::xml`)
	view, err := s.Board(ctx(), "p", BoardOptions{IncludeQueue: true})
	if err != nil {
		t.Fatalf("자식 셈 실패가 보드 전체를 죽였다: %v", err)
	}
	if view.OpenFamilies != nil || !hasAxis(view.Derived.Failures, store.AxisFamily) || len(view.OpenItems) != 2 {
		t.Fatalf("셈 실패 뒤 보드 = 셈 %+v 실패 %+v 열린 항목 %d - 셈 칸만 빠지고 family 축 실패, 목록은 그대로", view.OpenFamilies,
			view.Derived.Failures, len(view.OpenItems))
	}
	raw, err := json.Marshal(view)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(raw), "open_families") {
		t.Fatalf("못 읽은 셈이 칸으로 나갔다: %s", raw)
	}
	// 실패 상세는 고정 문구다 - 질의 실패의 원문(드라이버 글 · SQLSTATE · 칸 이름)은 대시보드 JSON 에 안 실린다.
	for _, leak := range []string{"xml", "parent_id", "SQLSTATE", "ERROR"} {
		if strings.Contains(string(raw), leak) {
			t.Fatalf("자식 셈 실패의 원문 %q 가 보드 JSON 에 실렸다: %s", leak, raw)
		}
	}
	if !strings.Contains(string(raw), boardFamiliesUnreadDetail) {
		t.Fatalf("자식 셈 실패의 고정 문구가 없다: %s", raw)
	}
}

// replaceScope 는 서비스의 열람 범위를 통째로 f 로 바꾸는 끼움(Service.scopeHook)이다.
func replaceScope(f store.FamilyScope) func(store.FamilyScope) store.FamilyScope {
	return func(store.FamilyScope) store.FamilyScope { return f }
}
