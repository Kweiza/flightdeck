package service

import (
	"context"
	"encoding/json"
	"errors"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/kweiza/flightdeck/internal/judge"
	"github.com/kweiza/flightdeck/internal/model"
	"github.com/kweiza/flightdeck/internal/store"
)

// 같은 일의 갈래 **표지**를 제품 경로(선점 · 발자국 · git 파생 · 열람 범위 → judge.OverlapsWithLive)로 잰다. 표지는 겹침 옆에 붙기만
// 하고 겹침 · 처방 · 이벤트는 표지가 없던 때와 같다. 판정 표 · 성질 시험은 judge 의 same_work_test.

// swFixture 는 프로젝트 p 에 조정 세션 coord(부모 P = src/ 를 쥠)와 작업 세션 me 를 세우고, P 의 자식 C1(src/a.go)을 만든다.
func swFixture(t *testing.T) (s *Service, st *store.Store, repo, coord, me string) {
	t.Helper()
	s, st = newSvc(t)
	repo = newRepo(t)
	coord = openSession(t, s, "p", repo, repo, "cc-s", "조정").Session.ID
	me = openSession(t, s, "p", repo, repo, "cc-me", "작업").Session.ID
	addItem(t, s, "p", "P", []string{"src/"}, nil)
	if _, err := s.Pick(ctx(), PickInput{Project: "p", SessionID: coord, ItemID: "P"}); err != nil {
		t.Fatalf("부모 선점: %v", err)
	}
	addChildAt(t, s, "C1", []string{"src/a.go"})
	return s, st, repo, coord, me
}

// addChildAt 은 경로를 선언한 P 의 자식을 add 로 만든다.
func addChildAt(t *testing.T, s *Service, id string, paths []string) {
	t.Helper()
	if _, err := s.AddItem(ctx(), AddItemInput{Project: "p", ID: id, Title: id + " 제목", Body: id + " 본문", Paths: paths,
		Parent: &model.ItemRef{Item: "P"}}); err != nil {
		t.Fatalf("자식 %s 등록 실패: %v", id, err)
	}
}

func overlapWith(os []judge.Overlap, session string) (judge.Overlap, bool) {
	for _, o := range os {
		if o.SessionID == session {
			return o, true
		}
	}
	return judge.Overlap{}, false
}

func links(ls ...[2]string) []judge.SameWorkLink {
	var out []judge.SameWorkLink
	for _, l := range ls {
		out = append(out, judge.SameWorkLink{Parent: model.ItemRef{Project: "p", Item: l[0]}, Child: model.ItemRef{Project: "p", Item: l[1]}})
	}
	return out
}

// 자식을 집는 쪽: 부모를 쥔 조정 세션과의 겹침은 **그대로** 나고(쌍 · 수 그대로) 그 옆에 「부모 P 의 자식 C1」 표지가 붙는다.
// item.claim 이벤트는 표지가 없던 때의 칸 그대로다(same_work 칸 없음, overlaps 는 표지 달린 겹침도 센다).
func TestPickChildKeepsTheOverlapAndNotesTheParent(t *testing.T) {
	s, st, _, coord, me := swFixture(t)
	res, err := s.Pick(ctx(), PickInput{Project: "p", SessionID: me, ItemID: "C1"})
	if err != nil {
		t.Fatal(err)
	}
	o, ok := overlapWith(res.Overlaps, coord)
	if len(res.Overlaps) != 1 || !ok || !slices.Equal(o.Pairs, [][2]string{{"src/a.go", "src/"}}) {
		t.Fatalf("겹침 = %+v (부모 선언과의 쌍은 겹침이다)", res.Overlaps)
	}
	if !slices.Equal(o.SameWork, links([2]string{"P", "C1"})) {
		t.Fatalf("표지 = %+v", o.SameWork)
	}
	var keys string
	if err := st.DB().QueryRowContext(ctx(), `SELECT string_agg(k, ',' ORDER BY k) FROM event e, jsonb_object_keys(e.payload::jsonb) k
		WHERE e.kind = 'item.claim' AND e.payload::jsonb->>'item' = 'C1'`).Scan(&keys); err != nil {
		t.Fatal(err)
	}
	if keys != "claimed_at,dropped_paths,item,outside,overlaps,paths,tx" {
		t.Fatalf("item.claim 칸 = %s (표지가 없던 때의 칸 + 선점 회차(claimed_at) 그대로여야 한다 - same_work 없음)", keys)
	}
	if n := countRows(t, st, `SELECT count(*) FROM event WHERE kind = 'item.claim' AND payload::jsonb->>'item' = 'C1'
		AND (payload::jsonb->>'overlaps')::int = 1`); n != 1 {
		t.Fatalf("item.claim 이벤트(overlaps 1) = %d", n)
	}
}

// 요청자가 부모: 부모를 쥔 조정 세션이 P 를 고쳐 범위를 넓혀도 자식을 쥔 작업자와의 겹침은 남고 표지가 붙는다(리뷰 숨김 꼴 「요청자가
// 부모」).
func TestAmendByTheParentHolderKeepsTheOverlap(t *testing.T) {
	s, _, _, coord, me := swFixture(t)
	if _, err := s.Pick(ctx(), PickInput{Project: "p", SessionID: me, ItemID: "C1"}); err != nil {
		t.Fatal(err)
	}
	res, err := s.AmendItem(ctx(), AmendInput{Project: "p", SessionID: coord, ItemID: "P", Paths: &[]string{"src/", "doc/"}, Reason: "범위 넓힘"})
	if err != nil {
		t.Fatal(err)
	}
	o, ok := overlapWith(res.Overlaps, me)
	if len(res.Overlaps) != 1 || !ok || !slices.Equal(o.SameWork, links([2]string{"P", "C1"})) {
		t.Fatalf("amend 겹침 = %+v", res.Overlaps)
	}
}

// 남이 쥔 카드 이중: 아무것도 안 쥔 세션이 남(조정)이 쥔 P 를 고치면 그 상대와의 겹침이 나고 표지는 없다 - 고친 항목은 요청자의 가상
// 선점으로 세지 않는다(P ↔ P 가 갈래가 되지 않는다).
func TestAmendOfSomeoneElsesCardNotesNothing(t *testing.T) {
	s, _, _, coord, me := swFixture(t)
	res, err := s.AmendItem(ctx(), AmendInput{Project: "p", SessionID: me, ItemID: "P", Paths: &[]string{"src/", "doc/"}, Reason: "남의 카드 고침"})
	if err != nil {
		t.Fatal(err)
	}
	o, ok := overlapWith(res.Overlaps, coord)
	if len(res.Overlaps) != 1 || !ok || len(o.SameWork) != 0 {
		t.Fatalf("겹침 = %+v (조정 세션과의 겹침 1, 표지 0)", res.Overlaps)
	}
}

// 안 쥔 자식을 고침: 아무것도 안 쥔 세션이 미선점 자식 C1 의 범위를 넓히면 부모를 쥔 조정 세션과의 겹침이 나고 표지는 없다 - 고친 항목은
// 요청자의 가상 선점으로 세지 않으므로 「부모 P 의 자식 C1」 이 서지 않는다(요청자는 C1 을 쥐지 않았다).
func TestAmendOfAnUnheldChildNotesNothing(t *testing.T) {
	s, _, _, coord, me := swFixture(t)
	res, err := s.AmendItem(ctx(), AmendInput{Project: "p", SessionID: me, ItemID: "C1", Paths: &[]string{"src/a.go", "src/b.go"}, Reason: "범위 넓힘"})
	if err != nil {
		t.Fatal(err)
	}
	o, ok := overlapWith(res.Overlaps, coord)
	if len(res.Overlaps) != 1 || !ok || len(o.SameWork) != 0 {
		t.Fatalf("겹침 = %+v (조정 세션과의 겹침 1, 표지 0)", res.Overlaps)
	}
}

// 형제 P+C2 ↔ C1: 조정 세션 K 가 부모 P(src/)와 자식 C2 를 함께 쥐고 C2 를 src/a.go 로 고쳤다(발자국은 낡았다). 작업자가 C1(src/a.go)을
// 집으면 K 와의 겹침이 남는다 - 표지는 사실(P 의 자식 C1) 그대로 붙지만 겹침을 빼지 않는다(리뷰 숨김 꼴 「형제」).
func TestSiblingDeclarationUnderTheParentHolderStaysAnOverlap(t *testing.T) {
	s, _, _, coord, me := swFixture(t)
	addChildAt(t, s, "C2", []string{"doc/x.md"})
	if _, err := s.Pick(ctx(), PickInput{Project: "p", SessionID: coord, ItemID: "C2"}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.AmendItem(ctx(), AmendInput{Project: "p", SessionID: coord, ItemID: "C2", Paths: &[]string{"src/a.go"}, Reason: "범위 옮김"}); err != nil {
		t.Fatal(err)
	}
	res, err := s.Pick(ctx(), PickInput{Project: "p", SessionID: me, ItemID: "C1"})
	if err != nil {
		t.Fatal(err)
	}
	o, ok := overlapWith(res.Overlaps, coord)
	if !ok || !slices.Contains(o.Pairs, [2]string{"src/a.go", "src/"}) || !slices.Equal(o.SameWork, links([2]string{"P", "C1"})) {
		t.Fatalf("겹침 = %+v", res.Overlaps)
	}
}

// 훅 밖 git 편집 · 턴 끝 처방: 부모를 쥔 조정 세션이 훅 밖에서(발자국 없이) src/a.go 를 고쳐 미커밋으로만 남았어도, 자식을 집는 쪽의
// 겹침에 그 쌍이 그대로 있고, 작업자가 그 파일을 만진 턴의 「조율하라」 처방도 그대로 난다(표지가 없던 때와 같다).
func TestUncommittedParentEditAndPrescriptionStayWithoutChange(t *testing.T) {
	s, _, repo, coord, me := swFixture(t)
	writeFile(t, repo, "src/a.go", "package src\n")
	runGit(t, repo, "add", "src/a.go") // 미추적 디렉토리는 status 가 디렉토리로 접는다 - 올려 둔 미커밋 편집으로 세운다
	res, err := s.Pick(ctx(), PickInput{Project: "p", SessionID: me, ItemID: "C1"})
	if err != nil {
		t.Fatal(err)
	}
	o, ok := overlapWith(res.Overlaps, coord)
	if !ok || !slices.Contains(o.Pairs, [2]string{"src/a.go", "src/a.go"}) || !slices.Contains(o.Pairs, [2]string{"src/a.go", "src/"}) {
		t.Fatalf("미커밋 편집 쌍이 겹침에 없다: %+v", res.Overlaps)
	}
	time.Sleep(5 * time.Millisecond)
	if err := s.Beat(ctx(), me, model.SignalTool, []string{filepath.Join(repo, "src", "a.go")}); err != nil {
		t.Fatal(err)
	}
	n := 0
	for _, p := range prescribeOrFail(t, s, me).All {
		if p.Key == judge.PrescribeOverlap+":"+coord {
			n++
		}
	}
	if n != 1 {
		t.Fatalf("부모를 쥔 세션과 겹친 턴의 「조율하라」 = %d (표지가 없던 때처럼 1)", n)
	}
}

// 묶음 · 추천도 같은 표지다: 자식 둘(C1 · C3)을 묶어 집거나 추천받으면 부모를 쥔 세션과의 겹침 하나에 표지 둘이 붙는다.
func TestBundleAndRecommendNoteEveryChild(t *testing.T) {
	s, _, _, coord, me := swFixture(t)
	addChildAt(t, s, "C3", []string{"src/c.go"})
	want := links([2]string{"P", "C1"}, [2]string{"P", "C3"})
	rec, err := s.Pick(ctx(), PickInput{Project: "p", SessionID: me})
	if err != nil {
		t.Fatal(err)
	}
	if o, ok := overlapWith(rec.Overlaps, coord); rec.Item == nil || !ok || len(o.SameWork) == 0 {
		t.Fatalf("추천 %+v: 겹침 %+v", rec.Item, rec.Overlaps)
	}
	res, err := s.Pick(ctx(), PickInput{Project: "p", SessionID: me, ItemIDs: []string{"C1", "C3"}})
	if err != nil {
		t.Fatal(err)
	}
	if o, ok := overlapWith(res.Overlaps, coord); len(res.Overlaps) != 1 || !ok || len(o.Pairs) != 2 || !slices.Equal(o.SameWork, want) {
		t.Fatalf("묶음 겹침 = %+v", res.Overlaps)
	}
}

// 열람 범위: 범위 밖 프로젝트의 선점(항목이든 부모 좌표든)은 카드의 claim_refs 에 안 실리고 pick 응답 어디에도 안 나온다. 범위 안
// 선점은 실린다. 세션 없는 보드에는 칸이 없다.
func TestClaimRefsCarryOnlyInScopeCoordinates(t *testing.T) {
	s, st, _, coord, me := swFixture(t)
	if err := st.UpsertProject(ctx(), model.Project{ID: "q", Path: "/nope/q", DefaultBranch: "main"}); err != nil {
		t.Fatal(err)
	}
	addItem(t, s, "q", "HIDDENQ", []string{"x/"}, nil)
	addItem(t, s, "p", "ORPHAN", []string{"y/"}, nil)
	rawExec(t, st,
		`INSERT INTO claim(project, item_id, session_id, at) VALUES ('q', 'HIDDENQ', '`+coord+`', '2026-01-01T00:00:00.000000Z')`,
		`UPDATE item SET parent_project = 'q', parent_id = 'HIDDENP' WHERE project = 'p' AND id = 'ORPHAN'`,
		`INSERT INTO claim(project, item_id, session_id, at) VALUES ('p', 'ORPHAN', '`+coord+`', '2026-01-01T00:00:00.000000Z')`)
	res, err := s.Pick(ctx(), PickInput{Project: "p", SessionID: me, ItemID: "C1"})
	if err != nil {
		t.Fatal(err)
	}
	if o, ok := overlapWith(res.Overlaps, coord); !ok || !slices.Equal(o.SameWork, links([2]string{"P", "C1"})) {
		t.Fatalf("범위 안 표지가 안 섰다: %+v", res.Overlaps)
	}
	raw, _ := json.Marshal(res)
	for _, hidden := range []string{"HIDDENQ", "HIDDENP"} {
		if strings.Contains(string(raw), hidden) {
			t.Fatalf("범위 밖 좌표 %s 가 pick 응답에 실렸다: %s", hidden, raw)
		}
	}
	view, err := s.Board(ctx(), "p", BoardOptions{Self: me})
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range view.Sessions {
		raw, _ := json.Marshal(c.ClaimRefs)
		if strings.Contains(string(raw), "HIDDEN") || strings.Contains(string(raw), `"q"`) || strings.Contains(string(raw), "ORPHAN") {
			t.Fatalf("범위 밖 좌표가 보드 claim_refs 에 실렸다: %s", raw)
		}
		if c.View.Session.ID == coord && !slices.Equal(c.ClaimRefs, []model.ClaimRef{{Item: model.ItemRef{Project: "p", Item: "P"}}}) {
			t.Fatalf("조정 카드의 claim_refs = %+v (범위 안 P 하나)", c.ClaimRefs)
		}
	}
	if hasAxis(view.Derived.Failures, AxisSameWork) {
		t.Fatalf("범위 밖은 실패가 아니다: %+v", view.Derived.Failures)
	}
	anon, err := s.Board(ctx(), "p", BoardOptions{})
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range anon.Sessions {
		if c.ClaimRefs != nil {
			t.Fatalf("세션 없는 보드에 표지 재료가 실렸다: %+v", c.ClaimRefs)
		}
	}
}

// 표지 재료를 못 읽거나 열람 범위를 못 재면 same-work 축 실패를 고정 문구로 남긴다 - 오류 원문(내부 문장 · 좌표)을 응답에 싣지 않는다.
// 카드에는 못 잰 좌표가 안 실린다.
func TestClaimRefFailuresUseFixedDetail(t *testing.T) {
	s, _, _, coord, me := swFixture(t)
	cards := []SessionCard{{View: model.SessionView{Session: model.Session{ID: coord}}}}

	gone, cancel := context.WithCancel(ctx())
	cancel()
	d := &derive{}
	s.attachClaimRefsIn(gone, me, readScope(me), cards, d)
	if len(d.failures) != 1 || d.failures[0].Axis != AxisSameWork || d.failures[0].Detail != sameWorkUnreadDetail || cards[0].ClaimRefs != nil {
		t.Fatalf("읽기 실패 = %+v, 카드 %+v", d.failures, cards[0].ClaimRefs)
	}

	d = &derive{}
	secret := errors.New("SECRET-SCOPE-ERROR project=hidden")
	s.attachClaimRefsIn(ctx(), me, func(context.Context, store.ScopeReader, string) (bool, error) { return false, secret }, cards, d)
	if len(d.failures) != 1 || d.failures[0].Detail != sameWorkScopeDetail || strings.Contains(d.failures[0].Detail, "SECRET") ||
		cards[0].ClaimRefs != nil {
		t.Fatalf("범위 판정 실패 = %+v, 카드 %+v", d.failures, cards[0].ClaimRefs)
	}
}
