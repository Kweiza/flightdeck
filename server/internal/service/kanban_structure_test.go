package service

import (
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"strings"
	"testing"
	"time"

	"github.com/kweiza/flightdeck/internal/judge"
	"github.com/kweiza/flightdeck/internal/model"
	"github.com/kweiza/flightdeck/internal/store"
)

// 칸반 갈래 머리의 조정 세션 줄(kanbanCoordinators)과 낡음 건강(kanbanHealth)을 잰다: 줄은 받는 계정마다 그 갈래 카드의 실제 알림 길(계획기의
// 사다리 deviceLadder 첫 칸)과 같고, 같은 결과는 표에 한 번만 실리며, 창을 판정하지 않으므로 in_span 이 null 이다. 건강 조회 실패는 null +
// 실패 한 줄이다.

// TestKanbanBranchLinesAreTheDoorbellRoute - 루트 r(서브 프로젝트 docs · 멤버 p 의 자리 apps/p)의 칸반 갈래 머리에서, 갈래마다의 줄은 받는
// 계정마다 그 갈래에 든 실제 카드로 계획기가 고르는 첫 칸과 같다. 받는 계정은 r 에서 띄운 계정이다: alice(뿌리에서 disp · root), bob(docs 에서
// bdocs). 멤버 갈래의 카드도 r 의 카드라 알림은 r 의 사다리(③ r 조정 세션 disp · root)로 간다 - 멤버 프로젝트 p 의 사다리(③ p 조정 세션
// proj)가 아니다. 프로젝트 몫 · 멤버 갈래는 같은 결과라 표에 한 번만 실리고, docs 갈래(bob 의 ②)는 따로 실린다. 줄의 세션은 창을 판정하지
// 않았다(in_span null) - 카드 상세의 「알림이 갈 칸」도 그렇다.
func TestKanbanBranchLinesAreTheDoorbellRoute(t *testing.T) {
	now := time.Now().UTC().Truncate(time.Second)
	s, st := newSvcWithClock(t, func() time.Time { return now })
	for _, p := range []string{"p", "q", "r"} {
		if err := st.UpsertProject(ctx(), model.Project{ID: p, Path: "/nope/" + p, DefaultBranch: "main"}); err != nil {
			t.Fatal(err)
		}
	}
	if err := st.ReplaceWorkspaceMembers(ctx(), "r", []model.WorkspaceMember{{Project: "p", Path: "apps/p"}}, time.Now()); err != nil {
		t.Fatal(err)
	}
	at := "'2026-01-01T00:00:00.000000Z'"
	rawExec(t, st,
		`INSERT INTO project_subproject(project, name, paths, created_at, updated_at) VALUES ('p', 'board', '["board"]', `+at+`, `+at+`)`,
		`INSERT INTO project_subproject(project, name, paths, created_at, updated_at) VALUES ('p', 'hooks', '["hooks"]', `+at+`, `+at+`)`,
		`INSERT INTO project_subproject(project, name, paths, created_at, updated_at) VALUES ('r', 'docs', '["docs"]', `+at+`, `+at+`)`)
	bindDevice(t, st, "alice", "m", "th-a")
	bindDevice(t, st, "bob", "m2", "th-b")
	names, rels := map[string]string{}, map[string]map[string]*string{"m": {}, "m2": {}}
	coord := func(name, project, machine string, rel *string) {
		id := launchCoord(t, st, project, machine, "cc-"+name, rel, now)
		names[id], rels[machine][id] = name, rel
	}
	coord("disp", "r", "m", strp(""))     // ③ r
	coord("root", "r", "m", strp(""))     // ③ r
	coord("sub", "p", "m", strp("board")) // 멤버 p 의 ② - r 의 카드에는 없다
	coord("proj", "p", "m", strp(""))     // 멤버 p 의 ③ - r 의 카드에는 없다
	coord("null", "p", "m", nil)          // 띄운 자리 모름
	coord("qq", "q", "m", strp(""))       // 다른 프로젝트 q
	coord("bdocs", "r", "m2", strp("docs"))
	newAgentObs(s, "alice", "m", "th-a").put(t, rels["m"])
	newAgentObs(s, "bob", "m2", "th-b").put(t, rels["m2"])
	for _, it := range []model.Item{
		{Project: "r", ID: "mc", Paths: []string{"apps/p/x.go"}}, // 멤버 p 의 자리 안
		{Project: "r", ID: "dc", Paths: []string{"docs/a.md"}},   // 서브 프로젝트 docs 안
		{Project: "r", ID: "sc", Paths: []string{"x.go"}},        // 프로젝트 몫
	} {
		it.Title, it.Body, it.CreatedAt = "t", "b", now
		if err := st.AddItem(ctx(), it); err != nil {
			t.Fatal(err)
		}
	}
	rawExec(t, st, `UPDATE item SET created_by = 'alice' WHERE project = 'r' AND id = 'sc'`)

	v, err := s.Kanban(ctx(), "r", 30)
	if err != nil {
		t.Fatal(err)
	}
	b := v.Branches
	if b == nil || len(b.Branches) != 2 || b.ProjectCoordinator == nil {
		t.Fatalf("갈래 머리 = %+v · 실패 %v", b, v.Failures)
	}
	line := map[string]*ProgressCoordinator{"sc": b.Coordinators[*b.ProjectCoordinator]}
	at2 := map[string]int{"sc": *b.ProjectCoordinator}
	for _, br := range b.Branches {
		if br.Coordinator == nil {
			t.Fatalf("갈래 %s 줄 자리 = nil · 실패 %v", br.Name, v.Failures)
		}
		switch br.Kind + ":" + br.Name {
		case judge.BranchMember + ":p":
			line["mc"], at2["mc"] = b.Coordinators[*br.Coordinator], *br.Coordinator
		case judge.BranchSubproject + ":docs":
			line["dc"], at2["dc"] = b.Coordinators[*br.Coordinator], *br.Coordinator
		}
	}
	share := map[string]string{"alice": "3 project  [disp root]", "bob": "5 project_all  [bdocs]"}
	want := map[string]struct {
		rule  string
		rungs map[string]string
	}{
		"sc": {judge.RuleCoordinators, share},
		"mc": {judge.RuleCoordinators, share},
		"dc": {judge.RuleCoordinatorsSub, map[string]string{"bob": "2 subproject docs [bdocs]"}},
	}
	for card, w := range want {
		c := line[card]
		if c == nil {
			t.Fatalf("%s 갈래 줄이 없다", card)
		}
		got := lineRungs(names, c)
		if c.Rule != w.rule || !maps.Equal(got, w.rungs) {
			t.Errorf("%s 갈래 줄 = %s %v, want %s %v", card, c.Rule, got, w.rule, w.rungs)
		}
		for a, rung := range got {
			if plan := plannerRung(t, s, names, "r", card, a); plan != rung {
				t.Errorf("%s · %s: 칸반 줄 %q ≠ 그 갈래 카드의 계획 사다리 %q", card, a, rung, plan)
			}
		}
	}
	if len(b.Coordinators) != 2 || at2["mc"] != at2["sc"] || at2["dc"] == at2["sc"] {
		t.Errorf("조정 세션 표 = %d 줄 · 자리 %v - 같은 결과(프로젝트 몫 · 멤버)는 한 줄, docs 는 따로여야 한다", len(b.Coordinators), at2)
	}
	raw, err := json.Marshal(b)
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range b.Coordinators {
		for _, a := range c.Accounts {
			for _, s := range a.Sessions {
				if s.Window != nil || !s.Found {
					t.Errorf("칸반 줄 세션 %s = 창 %v · 행 %v - 창을 판정하지 않았으면 null 이어야 한다", names[s.ID], s.Window, s.Found)
				}
			}
		}
	}
	if !strings.Contains(string(raw), `"in_span":null`) || strings.Contains(string(raw), `"in_span":false`) {
		t.Errorf("칸반 줄의 in_span 직렬화 = %s - null 이어야 한다(거짓으로 접지 않는다)", clip(string(raw), 400))
	}
	// 카드 상세의 「알림이 갈 칸」(만든 계정 alice)도 창을 판정하지 않는다.
	item, err := s.KanbanItem(ctx(), "r", "sc")
	if err != nil || item.Route == nil || len(item.Route.Accounts) != 1 || len(item.Route.Accounts[0].Sessions) == 0 {
		t.Fatalf("상세의 알림이 갈 칸 = %+v, %v · 실패 %v", item.Route, err, item.Failures)
	}
	if got := lineRungs(names, item.Route); item.Route.Rule != judge.RuleCreator || got["alice"] != share["alice"] {
		t.Errorf("상세의 알림이 갈 칸 = %s %v - 만든 계정 alice 의 %s 여야 한다", item.Route.Rule, got, share["alice"])
	}
	for _, s := range item.Route.Accounts[0].Sessions {
		if s.Window != nil || !s.Found {
			t.Errorf("상세 세션 %s = 창 %v · 행 %v - 창이 null 이어야 한다", names[s.ID], s.Window, s.Found)
		}
	}
}

// TestKanbanCoordinatorTableDoesNotGrowWithDefinitions - 정의 100 · 한 계정의 조정 세션 후보 store.DoorbellCandidateMax(기기 관측 - 모두 저장소
// 뿌리에서 띄움, 어느 갈래에도 ② 가 없다)이면 갈래 줄은 모두 같은 ③ 이다. 응답은 그 줄을 한 번만 싣는다 - 정의 1 일 때보다 커진 바이트가
// 줄 하나보다 작다(갈래마다 복제하면 99 줄이 더해진다).
func TestKanbanCoordinatorTableDoesNotGrowWithDefinitions(t *testing.T) {
	now := time.Now().UTC().Truncate(time.Second)
	s, st := newSvcWithClock(t, func() time.Time { return now })
	c := ctx()
	if err := st.UpsertProject(c, model.Project{ID: "p", Path: "/nope/p", DefaultBranch: "main"}); err != nil {
		t.Fatal(err)
	}
	observeRoot(t, s, st, "alice", "p", store.DoorbellCandidateMax, now)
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
			t.Fatalf("정의 %d 칸반 갈래 머리 = %+v · 실패 %v", n, b, v.Failures)
		}
		l := b.Coordinators[0]
		if l.Rule != judge.RuleCoordinators || len(l.Accounts) != 1 || l.Accounts[0].Rung != judge.RungProject ||
			len(l.Accounts[0].Sessions) != store.DoorbellCandidateMax {
			t.Fatalf("정의 %d 의 줄 = %s 계정 %d · 첫 계정 %+v - alice 한 계정의 ③ 에 후보 전부여야 한다", n, l.Rule, len(l.Accounts),
				clip(fmt.Sprint(l.Accounts), 200))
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
