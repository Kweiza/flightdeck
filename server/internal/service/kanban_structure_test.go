package service

import (
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/kweiza/flightdeck/internal/judge"
	"github.com/kweiza/flightdeck/internal/model"
	"github.com/kweiza/flightdeck/internal/store"
)

// 칸반 갈래 머리의 조정 세션 줄(kanbanCoordinators)과 낡음 건강(kanbanHealth)을 잰다: 줄은 그 갈래 카드의 실제 알림 길(초인종 Doorbell 의 첫
// 칸)과 같고, 같은 결과는 표에 한 번만 실리며, 창을 판정하지 않으므로 in_span 이 null 이다. 건강 조회 실패는 null + 실패 한 줄이다.

// coordIDs 는 줄의 세션 id 들이다(순서 그대로).
func coordIDs(c *ProgressCoordinator) []string {
	if c == nil {
		return nil
	}
	return c.sessionIDs()
}

// TestKanbanBranchLinesAreTheDoorbellRoute - 루트 r(서브 프로젝트 docs · 멤버 p 의 자리 apps/p)의 칸반 갈래 머리에서, 갈래마다의 줄은 그 갈래에
// 든 실제 카드의 초인종 첫 칸과 같다. 멤버 갈래의 카드도 r 의 카드라 알림은 r 의 사다리(③ r 조정 세션)로 간다 - 멤버 프로젝트 p 의 사다리
// (③ p 조정 세션 proj)가 아니다. 세 줄이 같은 결과라 표에는 한 번만 실리고, 줄의 세션은 창을 판정하지 않았다(in_span null).
func TestKanbanBranchLinesAreTheDoorbellRoute(t *testing.T) {
	f := newBellFixture(t)
	for _, it := range []model.Item{
		{Project: "r", ID: "mc", Paths: []string{"apps/p/x.go"}}, // 멤버 p 의 자리 안
		{Project: "r", ID: "dc", Paths: []string{"docs/a.md"}},   // 서브 프로젝트 docs 안
		{Project: "r", ID: "sc", Paths: []string{"x.go"}},        // 프로젝트 몫
	} {
		it.Title, it.Body, it.CreatedAt = "t", "b", time.Now()
		if err := f.st.AddItem(ctx(), it); err != nil {
			t.Fatal(err)
		}
	}
	v, err := f.s.Kanban(ctx(), "r", 30)
	if err != nil {
		t.Fatal(err)
	}
	b := v.Branches
	if b == nil || len(b.Branches) != 2 || b.ProjectCoordinator == nil {
		t.Fatalf("갈래 머리 = %+v · 실패 %v", b, v.Failures)
	}
	line := map[string]*ProgressCoordinator{"sc": b.Coordinators[*b.ProjectCoordinator]}
	for _, br := range b.Branches {
		if br.Coordinator == nil {
			t.Fatalf("갈래 %s 줄 자리 = nil · 실패 %v", br.Name, v.Failures)
		}
		switch br.Kind + ":" + br.Name {
		case judge.BranchMember + ":p":
			line["mc"] = b.Coordinators[*br.Coordinator]
		case judge.BranchSubproject + ":docs":
			line["dc"] = b.Coordinators[*br.Coordinator]
		}
	}
	for card, want := range line {
		got, err := f.s.Doorbell(ownerDevice(), DoorbellQuery{Project: "r", Item: card})
		if err != nil || len(got.Route.Rungs) == 0 {
			t.Fatalf("%s 초인종 = %+v, %v", card, got, err)
		}
		top := got.Route.Rungs[0]
		var ids []string
		for _, s := range top.Sessions {
			ids = append(ids, s.SessionID)
		}
		if want == nil || want.Rung != top.Rung || want.Name != top.Name || want.Subproject != top.Subproject || !slices.Equal(coordIDs(want), ids) {
			t.Errorf("%s 의 칸반 줄 = %+v - 초인종 첫 칸 %d %s %v 와 같아야 한다", card, want, top.Rung, top.Name, ids)
		}
	}
	if ids := coordIDs(line["mc"]); slices.Contains(ids, f.id["proj"]) || !slices.Equal(ids, []string{f.id["disp"], f.id["root"]}) &&
		!slices.Equal(ids, []string{f.id["root"], f.id["disp"]}) {
		t.Errorf("멤버 p 갈래 줄 = %v - r 의 프로젝트 조정 세션(disp · root)이어야 한다(p 의 proj 가 아니다)", ids)
	}
	if len(b.Coordinators) != 1 {
		t.Errorf("조정 세션 표 = %d 줄 - 같은 결과 셋은 한 줄이어야 한다", len(b.Coordinators))
	}
	raw, err := json.Marshal(b)
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range b.Coordinators {
		for _, s := range c.Sessions {
			if s.Window != nil || !s.Found {
				t.Errorf("칸반 줄 세션 %s = 창 %v · 행 %v - 창을 판정하지 않았으면 null 이어야 한다", s.ID, s.Window, s.Found)
			}
		}
	}
	if !strings.Contains(string(raw), `"in_span":null`) || strings.Contains(string(raw), `"in_span":false`) {
		t.Errorf("칸반 줄의 in_span 직렬화 = %s - null 이어야 한다(거짓으로 접지 않는다)", clip(string(raw), 400))
	}
	// 카드 상세의 「알림이 갈 칸」도 창을 판정하지 않는다.
	item, err := f.s.KanbanItem(ctx(), "r", "sc")
	if err != nil || item.Route == nil || len(item.Route.Sessions) == 0 || item.Route.Sessions[0].Window != nil {
		t.Errorf("상세의 알림이 갈 칸 = %+v, %v - 세션의 창이 null 이어야 한다", item.Route, err)
	}
}

// TestKanbanCoordinatorTableDoesNotGrowWithDefinitions - 정의 100 · 조정 세션 후보 256(모두 저장소 뿌리에서 띄움 - 어느 갈래에도 ② 가 없다)이면
// 갈래 줄은 모두 같은 ③ 이다. 응답은 그 줄을 한 번만 싣는다 - 정의 1 일 때보다 커진 바이트가 줄 하나보다 작다(갈래마다 복제하면 99 줄이
// 더해진다).
func TestKanbanCoordinatorTableDoesNotGrowWithDefinitions(t *testing.T) {
	s, st := newSvc(t)
	c := ctx()
	if err := st.UpsertProject(c, model.Project{ID: "p", Path: "/nope/p", DefaultBranch: "main"}); err != nil {
		t.Fatal(err)
	}
	if err := st.UpsertMachine(c, model.Machine{ID: "m", Hostname: "m"}); err != nil {
		t.Fatal(err)
	}
	yes, root := true, ""
	for i := range store.DoorbellCandidateMax {
		sess, _, err := st.OpenSessionAs(c, "p", "m", fmt.Sprintf("/w/%03d", i), fmt.Sprintf("cc-%03d", i), "", model.HarnessClaude, time.Time{})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := st.PutInbox(c, sess.ID, fmt.Sprintf("/s/%03d", i), "default", store.LaunchObs{Observed: true, Rel: &root, Attended: &yes},
			time.Now()); err != nil {
			t.Fatal(err)
		}
	}
	at := "'2026-01-01T00:00:00.000000Z'"
	def := func(from, to int) {
		t.Helper()
		var stmts []string
		for i := from; i < to; i++ {
			stmts = append(stmts, fmt.Sprintf(`INSERT INTO project_subproject(project, name, paths, created_at, updated_at) VALUES ('p', 's%03d', '["s%03d"]', %s, %s)`,
				i, i, at, at))
		}
		rawExec(t, st, stmts...)
	}
	measure := func(n int) (int, *KanbanBranches) {
		t.Helper()
		v, err := s.Kanban(c, "p", 30)
		if err != nil {
			t.Fatal(err)
		}
		b := v.Branches
		if b == nil || len(b.Branches) != n || len(b.Coordinators) != 1 || b.ProjectCoordinator == nil {
			t.Fatalf("정의 %d 칸반 갈래 머리 = 갈래 %d · 표 %d · 실패 %v", n, len(b.Branches), len(b.Coordinators), v.Failures)
		}
		if got := len(b.Coordinators[0].Sessions); got != store.DoorbellCandidateMax || b.Coordinators[0].Rung != judge.RungProject {
			t.Fatalf("정의 %d 의 줄 = 칸 %d · 세션 %d - ③ 에 후보 전부여야 한다", n, b.Coordinators[0].Rung, got)
		}
		for _, br := range b.Branches {
			if br.Coordinator == nil || *br.Coordinator != *b.ProjectCoordinator {
				t.Fatalf("갈래 %s 의 자리 = %v - 프로젝트 몫과 같은 줄을 가리켜야 한다", br.Name, br.Coordinator)
			}
		}
		raw, err := json.Marshal(v)
		if err != nil {
			t.Fatal(err)
		}
		return len(raw), b
	}
	def(0, 1)
	one, b := measure(1)
	lineRaw, err := json.Marshal(b.Coordinators[0])
	if err != nil {
		t.Fatal(err)
	}
	def(1, 100)
	hundred, _ := measure(100)
	t.Logf("응답 바이트: 정의 1 = %d · 정의 100 = %d · 줄 하나 = %d", one, hundred, len(lineRaw))
	if grow := hundred - one; grow >= len(lineRaw) {
		t.Fatalf("정의 99 개를 더하자 응답이 %d 바이트 커졌다 - 줄 하나(%d)보다 작아야 한다(갈래마다 세션 목록을 복제하지 않는다)", grow, len(lineRaw))
	}
}

// TestKanbanHealthReadFailureIsAFailure - 건강 원장 재료를 못 읽었으면(HealthRead.Err - 시간 초과 · 질의 실패) 칸반의 subproject_health 는 null 이고
// 실패 한 줄(subproject_health)이다. 읽었지만 판정할 수 없는 것(저장소 없음)은 건강 한 줄의 미확인 글로 실린다(실패 줄 없음).
func TestKanbanHealthReadFailureIsAFailure(t *testing.T) {
	s, _ := newSvc(t)
	src := store.BranchSource{Defs: []model.Subproject{{Name: "web", Paths: []string{"web"}}}}
	snap := func(h store.HealthRead) store.BoardSnapshot {
		return store.BoardSnapshot{Structure: &store.BoardStructure{Branch: store.BranchRead{Source: src}, Health: &h}}
	}
	d := &derive{}
	if h := s.kanbanHealth(ctx(), "p", snap(store.HealthRead{Stage: store.HealthStageHeads, Err: errors.New("lock timeout")}), time.Now().Add(time.Second), d); h != nil {
		t.Errorf("조회 실패의 건강 = %+v - null 이어야 한다", h)
	}
	if len(d.failures) != 1 || d.failures[0].Axis != axisSubprojectHealth {
		t.Errorf("조회 실패의 실패 줄 = %+v - subproject_health 한 줄이어야 한다", d.failures)
	}
	d = &derive{}
	h := s.kanbanHealth(ctx(), "p", snap(store.HealthRead{Project: model.Project{ID: "p"}}), time.Now().Add(time.Second), d)
	if h == nil || h.Line == "" || h.Unknown == 0 || len(d.failures) != 0 {
		t.Errorf("판정 불가(저장소 없음)의 건강 = %+v · 실패 %v - 미확인 글을 싣고 실패 줄은 없어야 한다", h, d.failures)
	}
}
