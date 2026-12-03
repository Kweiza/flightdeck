package service

import (
	"context"
	"encoding/json"
	"errors"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/kweiza/flightdeck/internal/model"
	"github.com/kweiza/flightdeck/internal/store"
)

// 열린 자식 판정의 열람 범위 · 실패 문구 · 묶음 읽기 · 다시 닫기 · 재개 경합을 잰다(부모 pick 의 리뷰 고침).

// projectRow 는 원장에 프로젝트 행 id 를 그대로(다듬지 않고) 세운다.
func projectRow(t *testing.T, st *store.Store, id string) {
	t.Helper()
	if err := st.UpsertProject(ctx(), model.Project{ID: id, Path: "/nope/" + strings.TrimSpace(id), DefaultBranch: "main"}); err != nil {
		t.Fatalf("프로젝트 %q: %v", id, err)
	}
}

// rawItem 은 프로젝트 project(원문 그대로)에 열린 항목 id 를 원장에 직접 세운다(서비스 add 는 대상 이름을 다듬는다).
func rawItem(t *testing.T, st *store.Store, project, id string) {
	t.Helper()
	if err := st.AddItem(ctx(), model.Item{Project: project, ID: id, Title: id + " 제목", Body: id + " 본문"}); err != nil {
		t.Fatalf("항목 %q/%q: %v", project, id, err)
	}
}

// rawChild 는 rawItem 에 부모 좌표(parentProject/parent)를 단다.
func rawChild(t *testing.T, st *store.Store, project, id, parentProject, parent string) {
	t.Helper()
	rawItem(t, st, project, id)
	if _, err := st.DB().ExecContext(ctx(), `UPDATE item SET parent_project = $1, parent_id = $2 WHERE project = $3 AND id = $4`,
		parentProject, parent, project, id); err != nil {
		t.Fatal(err)
	}
}

// 열람 범위는 쓰기 관문의 「없는 이름은 404 를 위해 통과」를 허가로 쓰지 않는다: 이름은 원문 그대로이고, 자기 프로젝트이거나 원장에
// 있고 명부 안일 때만 안이다. 명부 안 이름(b)에 공백을 붙인 별개 프로젝트(" b") · 다듬으면 원장에 없는 이름("ghost ")의 자식은 pick ·
// 추천 · show 어디서도 좌표 · 명령이 안 실리고 수로만 남는다. 마무리 꼬리(닫을 차례)의 부모도 같은 판정을 받는다.
func TestOpenChildrenReadScopeUsesTheRawName(t *testing.T) {
	s, st, me, other := ocFixture(t)
	for _, id := range []string{"b", " b", "ghost "} {
		projectRow(t, st, id)
	}
	if err := st.ReplaceWorkspaceMembers(ctx(), "p", []model.WorkspaceMember{{Project: "b", Path: "b"}}, time.Now()); err != nil {
		t.Fatal(err)
	}
	rawChild(t, st, " b", "S1", "p", "P")
	rawChild(t, st, "ghost ", "S2", "p", "P")
	rawChild(t, st, "b", "B1", "p", "P")
	rawExec(t, st, `UPDATE item SET state = 'done', closed_at = '2026-01-01T00:00:00.000000Z' WHERE project = 'p' AND id = 'C'`)

	_, err := s.Pick(ctx(), PickInput{Project: "p", SessionID: me, ItemID: "P"})
	r := openChildrenRefusal(t, err)
	if !slices.Equal(r.Commands, []string{"fd pick B1 --project b"}) || !strings.Contains(r.Detail, "범위 밖 2건") {
		t.Fatalf("명시 선점 거절 = %+v", r)
	}
	rec, err := s.Pick(ctx(), PickInput{Project: "p", SessionID: me})
	if err != nil {
		t.Fatal(err)
	}
	raw, _ := json.Marshal([]any{r, rec})
	for _, leak := range []string{"S1", "S2", "ghost"} {
		if strings.Contains(string(raw), leak) {
			t.Fatalf("범위 밖 자식 좌표 %q 가 실렸다: %s", leak, raw)
		}
	}

	show, err := s.ShowItem(ctx(), ShowInput{Project: "p", SessionID: me, ItemID: "P"})
	if err != nil || show.Family == nil {
		t.Fatalf("show = %v %+v", err, show.Family)
	}
	var kids []string
	for _, c := range show.Family.Children {
		kids = append(kids, c.Project+"/"+c.Item)
	}
	if !slices.Equal(kids, []string{"p/C", "b/B1"}) || show.Family.Open != 3 || show.Family.OutOfScope != 2 {
		t.Fatalf("show 가족 자식 = %q (열림 %d · 범위 밖 %d) - 범위 안 p/C · b/B1 만, 열림 셋 · 범위 밖 둘", kids, show.Family.Open,
			show.Family.OutOfScope)
	}

	// 판정 함수 그대로: 자기 · 명부 안은 안, 공백 붙은 이름 · 다듬으면 없는 이름 · 원장에 없는 이름 · 빈 이름은 밖.
	in := readScope(me)
	for project, want := range map[string]bool{"p": true, "b": true, " b": false, "ghost ": false, "nope": false, "": false, "b ": false} {
		if got, err := in(ctx(), st, project); err != nil || got != want {
			t.Fatalf("readScope(%q) = %v %v, 원하는 것 %v", project, got, err, want)
		}
	}

	// 같은 일의 갈래 표지 재료(보드 카드의 claim_refs)도 같은 엄격한 판정이다: 남이 쥔 " b" 의 S1 은 안 실리고 명부 안 b 의 B1 은 실린다.
	rawExec(t, st, `INSERT INTO claim(project, item_id, session_id, at) VALUES (' b', 'S1', '`+other+`', '2026-01-01T00:00:00.000000Z')`,
		`INSERT INTO claim(project, item_id, session_id, at) VALUES ('b', 'B1', '`+other+`', '2026-01-01T00:00:00.000000Z')`)
	view, err := s.Board(ctx(), "p", BoardOptions{Self: me})
	if err != nil {
		t.Fatal(err)
	}
	var refs []model.ClaimRef
	for _, c := range view.Sessions {
		if c.View.Session.ID == other {
			refs = c.ClaimRefs
		}
	}
	if want := []model.ClaimRef{{Item: model.ItemRef{Project: "b", Item: "B1"}, Parent: &model.ItemRef{Project: "p", Item: "P"}}}; !reflect.DeepEqual(refs, want) {
		t.Fatalf("남의 카드 claim_refs = %+v, 원하는 것 %+v(공백 붙은 \" b\" 의 선점은 범위 밖)", refs, want)
	}
	rawExec(t, st, `DELETE FROM claim WHERE session_id = '`+other+`'`)

	// 마무리 꼬리도 같은 엄격한 판정이다: 부모가 명부 안 이름(b)에 공백을 붙인 별개 프로젝트(" b")에 있으면 범위 밖이다(쥔 쪽 · 명령 0).
	rawItem(t, st, " b", "GP")
	rawChild(t, st, "p", "K", " b", "GP")
	res := pickFinish(t, s, me, "K")
	if pt := res.ParentTurn; pt == nil || !pt.OutOfScope || pt.Holder != "" || len(pt.Commands) != 0 {
		t.Fatalf("공백 붙은 이름의 부모 꼬리 = %+v", pt)
	}
}

// 범위 판정이 실패하면 그 원문(확인 못 한 프로젝트 이름 · 내부 문구)은 응답 · 묶음 rejection.detail · 실패 이벤트에 안 실린다 - 고정
// 문구만 싣는다. 묶음 [X, P] 의 P 자식 범위 판정 실패, 단독 P 선점, show 가족 셋 다.
func TestOpenChildrenScopeFailureCarriesNoRawText(t *testing.T) {
	s, st, me, _ := ocFixture(t)
	projectRow(t, st, "hushproj")
	rawChild(t, st, "hushproj", "H1", "p", "P")
	addItem(t, s, "p", "X", nil, nil)
	const marker = "끼운-원문-표지"
	s.scopeHook = replaceScope(func(_ context.Context, _ store.ScopeReader, project string) (bool, error) {
		if project == "hushproj" {
			return false, errors.New(marker + " 조회 실패")
		}
		return true, nil
	})
	defer func() { s.scopeHook = nil }()

	res, err := s.Pick(ctx(), PickInput{Project: "p", SessionID: me, ItemIDs: []string{"X", "P"}})
	if err != nil || res.Bundle == nil || len(res.Bundle.Members) != 1 {
		t.Fatalf("[X, P] = %v %+v", err, res.Bundle)
	}
	m := res.Bundle.Members[0]
	if m.Claimed || m.Rejection == nil || m.Rejection.Detail != "열린 자식 범위를 확인하지 못했다" {
		t.Fatalf("구성원 P = %+v %+v", m, m.Rejection)
	}
	raw, _ := json.Marshal(res)
	if strings.Contains(string(raw), "hushproj") || strings.Contains(string(raw), marker) {
		t.Fatalf("200 원본 JSON 에 범위 판정 원문이 실렸다: %s", raw)
	}

	_, err = s.Pick(ctx(), PickInput{Project: "p", SessionID: me, ItemID: "P"})
	if err == nil || err.Error() != "열린 자식 범위를 확인하지 못했다" {
		t.Fatalf("단독 P = %v", err)
	}

	show, err := s.ShowItem(ctx(), ShowInput{Project: "p", SessionID: me, ItemID: "P"})
	if err != nil {
		t.Fatal(err)
	}
	raw, _ = json.Marshal(show)
	if strings.Contains(string(raw), "hushproj") || strings.Contains(string(raw), marker) || !strings.Contains(string(raw), "읽기 범위를 확인하지 못했다") {
		t.Fatalf("show 에 범위 판정 원문이 실렸거나 겉말이 없다: %s", raw)
	}
	if n := countRows(t, st, `SELECT count(*) FROM event WHERE payload LIKE '%'||$1||'%'`, marker); n != 0 {
		t.Fatalf("원장 이벤트 %d 건에 범위 판정 원문이 실렸다", n)
	}
}

// countingScope 는 ScopeReader 의 읽기 수를 센다.
type countingScope struct {
	store.ScopeReader
	mu                         sync.Mutex
	sessions, rosters, project int
}

func (c *countingScope) GetSession(ctx context.Context, id string) (model.Session, error) {
	c.mu.Lock()
	c.sessions++
	c.mu.Unlock()
	return c.ScopeReader.GetSession(ctx, id)
}

func (c *countingScope) GetProject(ctx context.Context, id string) (model.Project, error) {
	c.mu.Lock()
	c.project++
	c.mu.Unlock()
	return c.ScopeReader.GetProject(ctx, id)
}

func (c *countingScope) WorkspaceRoster(ctx context.Context, project string) (string, []model.WorkspaceMember, error) {
	c.mu.Lock()
	c.rosters++
	c.mu.Unlock()
	return c.ScopeReader.WorkspaceRoster(ctx, project)
}

// 추천의 열린 자식은 후보 묶음 한 읽기로 읽고(부모마다의 단건 읽기와 같은 값), 범위 판정은 한 판정기에서 세션 · 명부 한 번 · 프로젝트마다
// 한 번이다.
func TestOpenChildrenBatchReadMatchesTheSingleRead(t *testing.T) {
	s, st, me, _ := ocFixture(t)
	for _, id := range []string{"b", "q"} {
		projectRow(t, st, id)
	}
	if err := st.ReplaceWorkspaceMembers(ctx(), "p", []model.WorkspaceMember{{Project: "b", Path: "b"}}, time.Now()); err != nil {
		t.Fatal(err)
	}
	addItem(t, s, "p", "P2", nil, nil)
	addItem(t, s, "p", "P3", nil, nil) // 자식 없음
	for i, c := range []struct{ project, id, parent string }{
		{"p", "k1", "P"}, {"b", "k2", "P"}, {"q", "k3", "P"}, {"p", "k4", "P"}, {"p", "k5", "P"},
		{"q", "m1", "P2"}, {"p", "m2", "P2"}, {"b", "m3", "P2"},
	} {
		rawChild(t, st, c.project, c.id, "p", c.parent)
		rawExec(t, st, `UPDATE item SET created_at = '2020-01-01T00:00:0`+string(rune('0'+i))+`.000000Z' WHERE project = '`+c.project+
			`' AND id = '`+c.id+`'`)
	}
	rawExec(t, st, `UPDATE item SET state = 'done', closed_at = '2026-01-01T00:00:00.000000Z' WHERE project = 'p' AND id = 'k4'`)

	batch, err := st.OpenChildrenOfProject(ctx(), "p", readScope(me), model.OpenChildListLimit)
	if err != nil {
		t.Fatal(err)
	}
	for _, parent := range []string{"P", "P2", "P3"} {
		var single model.OpenChildren
		if err := st.Tx(ctx(), func(x *store.Tx) error {
			var err error
			single, err = x.OpenChildren(model.ItemRef{Project: "p", Item: parent}, readScope(me), model.OpenChildListLimit)
			return err
		}); err != nil {
			t.Fatal(err)
		}
		if !reflect.DeepEqual(batch[parent], single) {
			t.Fatalf("%s: 묶음 %+v ≠ 단건 %+v", parent, batch[parent], single)
		}
	}
	if got := batch["P"]; got.Total != 5 || got.Hidden != 1 || len(got.Listed) != 3 {
		t.Fatalf("P = %+v (열림 C · k1 · k2 · k3 · k5, 범위 밖 k3)", got)
	}

	c := &countingScope{ScopeReader: st}
	in := readScope(me)
	for range 3 {
		for _, p := range []string{"b", "q", "p", "b", "q"} {
			if _, err := in(ctx(), c, p); err != nil {
				t.Fatal(err)
			}
		}
	}
	if c.sessions != 1 || c.rosters != 1 || c.project != 2 {
		t.Fatalf("세션 %d · 명부 %d · 프로젝트 %d 번 읽었다(기대 1 · 1 · 2 - 자기 프로젝트는 안 읽는다)", c.sessions, c.rosters, c.project)
	}
}

// 결정 1 경합: 잠금 밖 사전 읽기가 「내 선점 → 재개」로 본 뒤 · 잠금 전에 내 선점이 반납되고 자식이 붙으면, 재개가 아니라 실제 새 선점이고
// 열린 자식 판정을 받는다(409) - 재개도 쓰기 잠금 안에서 다시 읽는다.
func TestPickResumeRejudgesUnderTheLock(t *testing.T) {
	s, st, me, _ := ocFixture(t)
	if err := st.FinishItem(ctx(), "p", "C", me, model.ItemDone, ""); err != nil {
		t.Fatal(err)
	}
	if res, err := s.Pick(ctx(), PickInput{Project: "p", SessionID: me, ItemID: "P"}); err != nil || res.Mode != PickClaimed {
		t.Fatalf("첫 선점 = %v", err)
	}
	fired := false
	s.pickGap = func(stage string) {
		if stage == pickGapBeforeTx && !fired {
			fired = true
			if err := st.Tx(ctx(), func(x *store.Tx) error { return x.ForceReleaseClaim("p", "P", "사람이 풀었다") }); err != nil {
				t.Error(err)
			}
			addChild(t, s, "p", "late", "P")
		}
	}
	_, err := s.Pick(ctx(), PickInput{Project: "p", SessionID: me, ItemID: "P"})
	s.pickGap = nil
	if !fired {
		t.Fatal("끼움 자리가 안 불렸다")
	}
	if r := openChildrenRefusal(t, err); !slices.Equal(r.Commands, []string{"fd pick late --project p"}) {
		t.Fatalf("반납 · 자식 뒤 pick = %+v", r)
	}
	if n := countRows(t, st, `SELECT count(*) FROM claim WHERE project = 'p' AND item_id = 'P' AND released_at IS NULL`); n != 0 {
		t.Fatalf("P 의 살아 있는 선점 행 %d - 재개로 답했거나 새로 집었다", n)
	}
}

// 범위 밖 열린 자식만 남은 부모의 거절 안내는 「자식을 먼저 집어라」가 아니라 담당 · 사람의 떼기다(이 세션이 할 수 있는 일이 없다).
func TestOpenChildrenHiddenOnlyGuidance(t *testing.T) {
	s, st, me, _ := ocFixture(t)
	projectRow(t, st, "q")
	rawChild(t, st, "q", "Q1", "p", "P")
	rawExec(t, st, `UPDATE item SET state = 'done', closed_at = '2026-01-01T00:00:00.000000Z' WHERE project = 'p' AND id = 'C'`)
	_, err := s.Pick(ctx(), PickInput{Project: "p", SessionID: me, ItemID: "P"})
	var oc *OpenChildrenError
	if !errors.As(err, &oc) {
		t.Fatalf("거절 = %T %v", err, err)
	}
	g := oc.Guidance()
	if !strings.Contains(g, "범위 밖 자식 1건") || !strings.Contains(g, "fd parent") || strings.Contains(g, "자식을 먼저 집어") {
		t.Fatalf("범위 밖만 남은 안내 = %q", g)
	}
	// 범위 안 자식이 있으면 자식 명령이 앞이고, 범위 밖 수가 함께 붙는다.
	addChild(t, s, "p", "C2", "P")
	_, err = s.Pick(ctx(), PickInput{Project: "p", SessionID: me, ItemID: "P"})
	if !errors.As(err, &oc) {
		t.Fatalf("거절 = %T %v", err, err)
	}
	if g := oc.Guidance(); !strings.Contains(g, "자식을 먼저 집어") || !strings.Contains(g, "fd pick C2 --project p") || !strings.Contains(g, "범위 밖 자식 1건") {
		t.Fatalf("섞인 안내 = %q", g)
	}
}
