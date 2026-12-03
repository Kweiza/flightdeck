package service

import (
	"encoding/json"
	"errors"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/kweiza/flightdeck/internal/judge"
	"github.com/kweiza/flightdeck/internal/model"
	"github.com/kweiza/flightdeck/internal/store"
)

// 열린 자식이 있는 부모의 새 선점 거절(Q8)을 잰다: 추천 축(rejectionsFor 의 ④b)과 명시 · 묶음 선점(쓰기 잠금 안 재판정)이 같은 판정
// (judge.OpenChildrenRejection)을 지나고, 재개 · 종료 · 남의 선점은 그 축에 안 닿으며, 실제 새 선점(점유자 없는 claimed 의 복구 선점
// 포함)만 막는다. 거절은 쓰기 0(선점 · item.claim 0, item.claim.fail 하나)이다.

// ocFixture 는 프로젝트 p 의 세션 둘(me · other)과 부모 P · 그 자식 C 를 세운다.
func ocFixture(t *testing.T) (*Service, *store.Store, string, string) {
	t.Helper()
	s, st := newSvc(t)
	repo := newRepo(t)
	me := openSession(t, s, "p", repo, repo, "cc-me", "나")
	other := openSession(t, s, "p", repo, repo, "cc-other", "남")
	addItem(t, s, "p", "P", nil, nil)
	addChild(t, s, "p", "C", "P")
	return s, st, me.Session.ID, other.Session.ID
}

// addChild 는 parent(같은 프로젝트)를 부모로 단 항목을 add 로 만든다(부모 쓰기의 제품 경로).
func addChild(t *testing.T, s *Service, project, id, parent string) {
	t.Helper()
	if _, err := s.AddItem(ctx(), AddItemInput{Project: project, ID: id, Title: id + " 제목", Body: id + " 본문",
		Parent: &model.ItemRef{Item: parent}}); err != nil {
		t.Fatalf("자식 %s 등록 실패: %v", id, err)
	}
}

func openChildrenRefusal(t *testing.T, err error) model.Rejection {
	t.Helper()
	var oc *OpenChildrenError
	if !errors.As(err, &oc) {
		t.Fatalf("열린 자식 거절(OpenChildrenError)이어야 한다: %T %v", err, err)
	}
	if oc.Rejection.Reason != judge.RejectOpenChildren {
		t.Fatalf("사유 코드 %q", oc.Rejection.Reason)
	}
	return oc.Rejection
}

// claimLedger 는 항목 하나의 선점 쓰기 자국이다: 선점 행 · item.claim 이벤트 · 열린 자식 원인의 item.claim.fail 수.
func claimLedger(t *testing.T, st *store.Store, item string) [3]int {
	t.Helper()
	return [3]int{
		countRows(t, st, `SELECT count(*) FROM claim WHERE project = 'p' AND item_id = $1`, item),
		countRows(t, st, `SELECT count(*) FROM event WHERE kind = 'item.claim' AND payload::jsonb->>'item' = $1`, item),
		countRows(t, st, `SELECT count(*) FROM event WHERE kind = 'item.claim.fail' AND payload::jsonb->>'item' = $1
			AND payload::jsonb->>'cause' = 'open-children'`, item),
	}
}

// Q8-1 · Q8-2 · Q8-3: 열린(open · 남이 쥔 claimed) 자식이 있으면 추천에서 탈락하고 명시 선점도 거절한다(쓰기 0, 실패 계측 하나).
// 자식이 다 닫히면 같은 선점이 선다.
func TestPickRefusesAParentWithOpenChildren(t *testing.T) {
	s, st, me, other := ocFixture(t)

	rec, err := s.Pick(ctx(), PickInput{Project: "p", SessionID: me})
	if err != nil {
		t.Fatal(err)
	}
	var got *model.Rejection
	for i, r := range rec.Rejected {
		if r.Item == "P" {
			got = &rec.Rejected[i]
		}
	}
	if got == nil || got.Reason != judge.RejectOpenChildren || !slices.Equal(got.Commands, []string{"fd pick C --project p"}) {
		t.Fatalf("추천의 P 탈락 = %+v (전체 %+v)", got, rec.Rejected)
	}
	if rec.Item != nil && rec.Item.ID == "P" {
		t.Fatal("열린 자식이 있는 부모를 추천했다")
	}

	_, err = s.Pick(ctx(), PickInput{Project: "p", SessionID: me, ItemID: "P"})
	r := openChildrenRefusal(t, err)
	if !strings.Contains(r.Detail, "열린 자식 1건") || !slices.Equal(r.Commands, []string{"fd pick C --project p"}) {
		t.Fatalf("명시 선점 거절 = %+v", r)
	}
	if l := claimLedger(t, st, "P"); l != [3]int{0, 0, 1} {
		t.Fatalf("거절 뒤 P 의 선점 행 · item.claim · 실패 계측 = %v (기대 0 · 0 · 1)", l)
	}

	// 남이 자식을 쥐어도(claimed) 열린 자식이다.
	if _, err := s.Pick(ctx(), PickInput{Project: "p", SessionID: other, ItemID: "C"}); err != nil {
		t.Fatal(err)
	}
	_, err = s.Pick(ctx(), PickInput{Project: "p", SessionID: me, ItemID: "P"})
	openChildrenRefusal(t, err)

	// 자식이 닫히면 같은 선점이 선다.
	if err := st.FinishItem(ctx(), "p", "C", other, model.ItemDone, ""); err != nil {
		t.Fatal(err)
	}
	res, err := s.Pick(ctx(), PickInput{Project: "p", SessionID: me, ItemID: "P"})
	if err != nil || res.Mode != PickClaimed {
		t.Fatalf("자식이 다 닫힌 부모의 선점 = %v %+v", err, res.Mode)
	}
}

// Q8-4 · Q8-5 · Q8-6 과 복구 선점: 판정은 실제 새 선점에만 선다 - 이미 쥔 부모는 재개, 남이 쥔 부모는 claim_held, 닫힌 부모는 closed 로
// 끝나고(열린 자식 축에 안 닿는다), 점유자 없이 claimed 로 남은 부모의 복구 선점은 열린 자식 판정을 받는다.
func TestPickOpenChildrenOnlyBlocksANewClaim(t *testing.T) {
	s, st, me, other := ocFixture(t)
	if err := st.FinishItem(ctx(), "p", "C", me, model.ItemDone, ""); err != nil {
		t.Fatal(err)
	}

	// 재개: 쥔 뒤에 열린 자식이 붙어도 이어 쥔다.
	if _, err := s.Pick(ctx(), PickInput{Project: "p", SessionID: me, ItemID: "P"}); err != nil {
		t.Fatal(err)
	}
	addChild(t, s, "p", "C2", "P")
	res, err := s.Pick(ctx(), PickInput{Project: "p", SessionID: me, ItemID: "P"})
	if err != nil || res.Mode != PickResumed {
		t.Fatalf("쥔 부모의 재개 = %v %+v", err, res.Mode)
	}

	// 남이 쥔 부모: 점유자 거절 하나.
	_, err = s.Pick(ctx(), PickInput{Project: "p", SessionID: other, ItemID: "P"})
	var held *store.ClaimHeldError
	if !errors.As(err, &held) || held.Holder != me {
		t.Fatalf("남이 쥔 부모 = %T %v", err, err)
	}

	// 닫힌 부모(열린 자식은 원장에 직접): 종료 거절 하나.
	addItem(t, s, "p", "D", nil, nil)
	addItem(t, s, "p", "Dk", nil, nil)
	rawExec(t, st, `UPDATE item SET parent_id = 'D' WHERE project = 'p' AND id = 'Dk'`,
		`UPDATE item SET state = 'done', closed_at = '2026-01-01T00:00:00.000000Z' WHERE project = 'p' AND id = 'D'`)
	_, err = s.Pick(ctx(), PickInput{Project: "p", SessionID: me, ItemID: "D"})
	var refused *store.ClaimRefusedError
	if !errors.As(err, &refused) {
		t.Fatalf("닫힌 부모 = %T %v", err, err)
	}

	// 점유자 없이 claimed 로 남은 부모: JudgeClaim 이 복구 선점을 허락하는 갈래라 실제 새 선점이다 - 열린 자식 판정을 받는다.
	addItem(t, s, "p", "R", nil, nil)
	addChild(t, s, "p", "Rk", "R")
	rawExec(t, st, `UPDATE item SET state = 'claimed' WHERE project = 'p' AND id = 'R'`)
	_, err = s.Pick(ctx(), PickInput{Project: "p", SessionID: me, ItemID: "R"})
	openChildrenRefusal(t, err)
	if l := claimLedger(t, st, "R"); l != [3]int{0, 0, 1} {
		t.Fatalf("복구 선점 거절 뒤 R = %v", l)
	}
}

// Q8-7 · Q8-8 · Q8-12: 명령은 요청 세션의 열람 범위 안 자식만, 범위 밖을 가린 **뒤** 만든 순서로 앞 3개를 고른다(범위 밖은 수로만 -
// 응답 JSON 에 좌표 0). 판정은 범위와 무관하게 센다. 다른 프로젝트의 같은 이름 부모는 자식이 없으면 막히지 않는다.
func TestPickOpenChildrenCommandsHonorTheReadScope(t *testing.T) {
	s, st, me, _ := ocFixture(t)
	for _, id := range []string{"b", "q"} {
		if err := st.UpsertProject(ctx(), model.Project{ID: id, Path: "/nope/" + id, DefaultBranch: "main"}); err != nil {
			t.Fatal(err)
		}
	}
	if err := st.ReplaceWorkspaceMembers(ctx(), "p", []model.WorkspaceMember{{Project: "b", Path: "b"}}, time.Now()); err != nil {
		t.Fatal(err)
	}
	addItem(t, s, "b", "P", nil, nil) // 같은 이름의 다른 부모 - 자식이 없다
	for _, it := range []struct{ project, id, at string }{
		{"q", "Q1", "00"}, {"p", "C1", "01"}, {"b", "B1", "02"}, {"p", "C2", "03"}, {"p", "C3", "04"}, {"p", "C4", "05"},
	} {
		addItem(t, s, it.project, it.id, nil, nil)
		pp := "NULL"
		if it.project != "p" {
			pp = "'p'"
		}
		rawExec(t, st, `UPDATE item SET parent_project = `+pp+`, parent_id = 'P', created_at = '2020-01-01T00:00:`+it.at+
			`.000000Z' WHERE project = '`+it.project+`' AND id = '`+it.id+`'`)
	}
	rawExec(t, st, `UPDATE item SET created_at = '2019-01-01T00:00:00.000000Z' WHERE project = 'p' AND id = 'C'`,
		`UPDATE item SET state = 'done', closed_at = '2026-01-01T00:00:00.000000Z' WHERE project = 'p' AND id = 'C'`)

	_, err := s.Pick(ctx(), PickInput{Project: "p", SessionID: me, ItemID: "P"})
	r := openChildrenRefusal(t, err)
	want := []string{"fd pick C1 --project p", "fd pick B1 --project b", "fd pick C2 --project p"}
	if !slices.Equal(r.Commands, want) {
		t.Fatalf("명령 = %q (기대 %q - 범위 밖 Q1 을 가린 뒤 앞 3개)", r.Commands, want)
	}
	for _, w := range []string{"열린 자식 6건", "명령 없는 범위 안 2건", "범위 밖 1건"} {
		if !strings.Contains(r.Detail, w) {
			t.Fatalf("상세에 %q 가 없다: %s", w, r.Detail)
		}
	}
	raw, _ := json.Marshal(r)
	if strings.Contains(string(raw), "Q1") || strings.Contains(string(raw), `project q`) {
		t.Fatalf("범위 밖 자식의 좌표가 실렸다: %s", raw)
	}

	// 추천도 같은 판정 · 같은 명령이다.
	rec, err := s.Pick(ctx(), PickInput{Project: "p", SessionID: me})
	if err != nil {
		t.Fatal(err)
	}
	for _, rj := range rec.Rejected {
		if rj.Item == "P" && (rj.Reason != judge.RejectOpenChildren || !slices.Equal(rj.Commands, want) || rj.Detail != r.Detail) {
			t.Fatalf("추천의 P 탈락 = %+v (명시 거절 %+v)", rj, r)
		}
	}

	// 다른 프로젝트의 같은 이름 부모 b/P 는 자식이 없다 - 선다.
	if res, err := s.Pick(ctx(), PickInput{Project: "b", SessionID: me, ItemID: "P"}); err != nil || res.Mode != PickClaimed {
		t.Fatalf("b/P 선점 = %v", err)
	}

	// 명부에서 b 를 빼면 B1 도 범위 밖이 된다 - 명령에서 빠지고 수로 남는다.
	if err := st.ReplaceWorkspaceMembers(ctx(), "p", nil, time.Now()); err != nil {
		t.Fatal(err)
	}
	_, err = s.Pick(ctx(), PickInput{Project: "p", SessionID: me, ItemID: "P"})
	r = openChildrenRefusal(t, err)
	if want := []string{"fd pick C1 --project p", "fd pick C2 --project p", "fd pick C3 --project p"}; !slices.Equal(r.Commands, want) ||
		!strings.Contains(r.Detail, "범위 밖 2건") {
		t.Fatalf("명부에서 뺀 뒤 = %+v", r)
	}
}

// Q8-9: 묶음 선두가 열린 자식을 가진 부모면 전체 거절(쓰기 0), 뒤 구성원이면 그 부모만 open-children 으로 못 집고 나머지는 집는다
// (부모를 흡수하지 않는다).
func TestPickBundleWithAParentWithOpenChildren(t *testing.T) {
	s, st, me, _ := ocFixture(t)
	addItem(t, s, "p", "X", nil, nil)

	_, err := s.Pick(ctx(), PickInput{Project: "p", SessionID: me, ItemIDs: []string{"P", "X"}})
	openChildrenRefusal(t, err)
	if n := countRows(t, st, `SELECT count(*) FROM claim`); n != 0 {
		t.Fatalf("선두 거절인데 선점 행 %d", n)
	}

	res, err := s.Pick(ctx(), PickInput{Project: "p", SessionID: me, ItemIDs: []string{"X", "P"}})
	if err != nil || res.Mode != PickClaimed || res.Bundle == nil || len(res.Bundle.Members) != 1 {
		t.Fatalf("[X, P] = %v %+v", err, res.Bundle)
	}
	m := res.Bundle.Members[0]
	if m.Claimed || m.Rejection == nil || m.Rejection.Reason != judge.RejectOpenChildren ||
		!slices.Equal(m.Rejection.Commands, []string{"fd pick C --project p"}) {
		t.Fatalf("구성원 P = %+v %+v", m, m.Rejection)
	}
	if l := claimLedger(t, st, "P"); l[0] != 0 || l[1] != 0 {
		t.Fatalf("구성원 P 의 쓰기 = %v", l)
	}
}

// 경합(결정 10) ①: 잠금 밖 사전 읽기 뒤 · 쓰기 Tx 앞에 다른 요청이 자식(add parent)을 먼저 커밋하면, 잠금 안 재판정이 거절한다 - 앞의
// 읽기는 힌트일 뿐이다.
func TestPickRefusesAChildCommittedBeforeTheLock(t *testing.T) {
	s, st, me, _ := ocFixture(t)
	if err := st.FinishItem(ctx(), "p", "C", me, model.ItemDone, ""); err != nil {
		t.Fatal(err)
	}
	fired := false
	s.pickGap = func(stage string) {
		if stage == pickGapBeforeTx && !fired {
			fired = true
			addChild(t, s, "p", "late", "P") // 자기 Tx 로 커밋한다 - 선점은 아직 잠금을 안 쥐었다
		}
	}
	_, err := s.Pick(ctx(), PickInput{Project: "p", SessionID: me, ItemID: "P"})
	s.pickGap = nil
	if !fired {
		t.Fatal("끼움 자리가 안 불렸다")
	}
	if r := openChildrenRefusal(t, err); !slices.Equal(r.Commands, []string{"fd pick late --project p"}) {
		t.Fatalf("잠금 앞에 붙은 자식 = %+v", r)
	}
	if l := claimLedger(t, st, "P"); l != [3]int{0, 0, 1} {
		t.Fatalf("P = %v", l)
	}
}

// 경합(결정 10) ②: 선점이 쓰기 잠금을 먼저 쥐고 자식 add 가 뒤따르면(잠금을 기다린다), 선점은 그 자식을 못 본 채 서고 add 는 선점
// 커밋 뒤에 쥔 부모 밑으로 붙는다(이미 쥔 부모는 그대로). 같은 부모의 다음 pick 은 재개다.
func TestPickTakesTheLockBeforeAChild(t *testing.T) {
	s, st, me, _ := ocFixture(t)
	if err := st.FinishItem(ctx(), "p", "C", me, model.ItemDone, ""); err != nil {
		t.Fatal(err)
	}
	var wg sync.WaitGroup
	var addErr error
	s.pickGap = func(stage string) {
		if stage != pickGapInTx {
			return
		}
		s.pickGap = nil
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, addErr = s.AddItem(ctx(), AddItemInput{Project: "p", ID: "late", Title: "t", Body: "b",
				Parent: &model.ItemRef{Item: "P"}})
		}()
		// add 가 전역 쓰기 잠금을 기다리기 시작할 때까지(시간이 아니라 그 상태를 기다린다).
		deadline := time.Now().Add(10 * time.Second)
		for countRows(t, st, `SELECT count(*) FROM pg_locks l JOIN pg_database d ON d.oid = l.database
			WHERE l.locktype = 'advisory' AND NOT l.granted AND d.datname = current_database()`) == 0 {
			if time.Now().After(deadline) {
				t.Error("add 가 쓰기 잠금을 기다리지 않는다")
				return
			}
			time.Sleep(5 * time.Millisecond)
		}
	}
	res, err := s.Pick(ctx(), PickInput{Project: "p", SessionID: me, ItemID: "P"})
	wg.Wait()
	if err != nil || res.Mode != PickClaimed || addErr != nil {
		t.Fatalf("선점 %v %+v · add %v", err, res.Mode, addErr)
	}
	if n := countRows(t, st, `SELECT count(*) FROM item WHERE project = 'p' AND id = 'late' AND parent_id = 'P'`); n != 1 {
		t.Fatalf("뒤따른 자식이 부모 밑에 없다(%d)", n)
	}
	if again, err := s.Pick(ctx(), PickInput{Project: "p", SessionID: me, ItemID: "P"}); err != nil || again.Mode != PickResumed {
		t.Fatalf("쥔 부모의 다음 pick = %v %+v", err, again.Mode)
	}
}

// 결정 5: 닫힘 전이는 open|claimed → done|dropped 하나다. 이미 닫힌 항목을 다시 finish 하거나(다른 키) 웹 폐기 뒤 finish 하면 409
// item_closed(다시 닫기)이고 첫 종료(상태 · 사유 · 닫힌 시각 · 판단 수)가 그대로다.
func TestFinishDoesNotRecloseAClosedItem(t *testing.T) {
	s, st, me, _ := ocFixture(t)
	closedRow := func(id string) string {
		t.Helper()
		var state, reason, at string
		if err := st.DB().QueryRow(`SELECT state, COALESCE(close_reason, '-'), COALESCE(closed_at, '-') FROM item
			WHERE project = 'p' AND id = $1`, id).Scan(&state, &reason, &at); err != nil {
			t.Fatal(err)
		}
		return state + " · " + reason + " · " + at + " · 판단 " +
			strconv.Itoa(countRows(t, st, `SELECT count(*) FROM judgment_link WHERE target_id = $1`, id))
	}
	finish := func(id string, outcome model.ItemState, reason string) error {
		_, err := s.Finish(ctx(), FinishInput{Project: "p", SessionID: me, ItemID: id, Outcome: outcome,
			CloseReason: reason, Title: "끝", Body: "한 일과 안 한 일"})
		return err
	}
	if _, err := s.Pick(ctx(), PickInput{Project: "p", SessionID: me, ItemID: "C"}); err != nil {
		t.Fatal(err)
	}
	if err := finish("C", model.ItemDone, ""); err != nil {
		t.Fatal(err)
	}
	first := closedRow("C")
	events := func() int { return countRows(t, st, `SELECT count(*) FROM event`) }
	for _, o := range []struct {
		state  model.ItemState
		reason string
	}{{model.ItemDone, ""}, {model.ItemDropped, "다시 접는다"}} {
		before := events()
		reached := false
		s.afterGate = func() { reached = true } // 쓰기 Tx 바로 앞 - 앞 관문이 끊으면 안 닿는다
		err := finish("C", o.state, o.reason)
		s.afterGate = nil
		if reached {
			t.Fatalf("닫힌 C 의 %s finish 가 쓰기 Tx 앞까지 갔다 - 판단 · 후속을 짓기 전 앞 관문이 끊어야 한다", o.state)
		}
		var closed *store.ItemClosedError
		if !errors.As(err, &closed) || !closed.Reclose() || closed.State != model.ItemDone {
			t.Fatalf("닫힌 C 의 %s finish = %T %v", o.state, err, err)
		}
		if got := closedRow("C"); got != first {
			t.Fatalf("다시 닫기가 첫 종료를 바꿨다\n  %s\n→ %s", first, got)
		}
		if got := events(); got != before {
			t.Fatalf("닫힌 C 의 %s finish 가 이벤트를 남겼다: %d → %d (쓰기 · 이벤트 0 이어야 한다)", o.state, before, got)
		}
	}

	// 웹 폐기(actions.go 의 같은 두 쓰기 - 선점 회수 뒤 dropped) 뒤 쥐었던 세션의 finish.
	addItem(t, s, "p", "W", nil, nil)
	if _, err := s.Pick(ctx(), PickInput{Project: "p", SessionID: me, ItemID: "W"}); err != nil {
		t.Fatal(err)
	}
	if err := st.Tx(ctx(), func(x *store.Tx) error {
		if err := x.ForceReleaseClaim("p", "W", "사람이 접었다"); err != nil {
			return err
		}
		return x.SetItemState("p", "W", model.ItemDropped, "사람이 접었다")
	}); err != nil {
		t.Fatal(err)
	}
	dropped := closedRow("W")
	before := events()
	err := finish("W", model.ItemDone, "")
	var closed *store.ItemClosedError
	if !errors.As(err, &closed) || closed.State != model.ItemDropped || closed.Want != model.ItemDone {
		t.Fatalf("폐기 뒤 finish = %T %v", err, err)
	}
	if got := closedRow("W"); got != dropped || !strings.Contains(got, "dropped · 사람이 접었다") {
		t.Fatalf("폐기 뒤 finish 가 종료를 바꿨다\n  %s\n→ %s", dropped, got)
	}
	if got := events(); got != before {
		t.Fatalf("폐기 뒤 finish 가 이벤트를 남겼다: %d → %d", before, got)
	}
}

// 다시 닫기의 경합 갈래: 앞 관문(닫힌 항목)을 지난 뒤 · 쓰기 잠금 전에 항목이 닫히면, 트랜잭션 안의 종료 술어가 다시 닫기(ItemClosedError)를
// 내고 그 사이 예약한 시도 이벤트(item.finish …)를 버리며 item.finish.fail 도 안 남긴다 - 끼운 닫기 뒤 이벤트 수 그대로다.
func TestFinishRecloseRaceLeavesNoTrace(t *testing.T) {
	s, st, me, _ := ocFixture(t)
	if _, err := s.Pick(ctx(), PickInput{Project: "p", SessionID: me, ItemID: "C"}); err != nil {
		t.Fatal(err)
	}
	after := -1
	s.afterGate = func() {
		s.afterGate = nil
		if err := st.Tx(ctx(), func(x *store.Tx) error {
			if err := x.ForceReleaseClaim("p", "C", "사람이 접었다"); err != nil {
				return err
			}
			return x.SetItemState("p", "C", model.ItemDropped, "사람이 접었다")
		}); err != nil {
			t.Error(err)
		}
		after = countRows(t, st, `SELECT count(*) FROM event`)
	}
	_, err := s.Finish(ctx(), FinishInput{Project: "p", SessionID: me, ItemID: "C", Outcome: model.ItemDone,
		Title: "끝", Body: "한 일과 안 한 일"})
	var closed *store.ItemClosedError
	if after < 0 || !errors.As(err, &closed) || !closed.Reclose() || closed.State != model.ItemDropped {
		t.Fatalf("경합 = %T %v (끼움 %d)", err, err, after)
	}
	if got := countRows(t, st, `SELECT count(*) FROM event`); got != after {
		t.Fatalf("경합 갈래가 이벤트를 남겼다: %d → %d", after, got)
	}
	if n := countRows(t, st, `SELECT count(*) FROM event WHERE kind IN ('item.finish', 'item.finish.fail')`); n != 0 {
		t.Fatalf("item.finish · item.finish.fail %d 건", n)
	}
	if failCause(err) != CauseItemClosed {
		t.Fatalf("원인 갈래 = %q", failCause(err))
	}
}
