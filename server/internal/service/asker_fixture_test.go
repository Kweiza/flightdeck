package service

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/kweiza/flightdeck/internal/auth"
	"github.com/kweiza/flightdeck/internal/judge"
	"github.com/kweiza/flightdeck/internal/model"
	"github.com/kweiza/flightdeck/internal/store"
)

// 물은 세션 · 처리 자격 관문 시험의 원장 고정물이다. 받는 세션 사다리의 후보는 받는 계정 기기의 세션 관측뿐이라(accountLadders), 사다리를
// 재는 시험은 watch 로 기계를 계정에 묶고 fd agent 의 세션 목록을 맡긴다. 관문 시험은 묶지 않은 기계 그대로 쓴다.

type bellFixture struct {
	s   *Service
	st  *store.Store
	id  map[string]string // 이름 → 세션 id
	obs *bellObs
}

// bellObs 는 기계마다 fd agent 가 맡길 세션 목록(세션 id → 그 기기가 관측한 띄운 자리)과, watch 뒤의 그 기계 fd agent 다.
type bellObs struct {
	rel    map[string]map[string]*string
	agents map[string]*agentObs
}

// bellDevices 는 watch 가 기계를 묶는 계정 · 토큰 지문이다: m 은 ownerDevice 의 기기, m2 는 다른 계정(alice)의 기기다.
var bellDevices = map[string][2]string{"m": {store.OwnerAccountID, "th-o"}, "m2": {"alice", "th-a"}}

func ownerDevice() context.Context {
	return auth.WithPrincipal(context.Background(), auth.Principal{Kind: auth.KindDevice, AccountID: store.OwnerAccountID,
		Role: auth.RoleAdmin, MachineID: "m", DeviceToken: "th-o"})
}

// newBellFixture: 프로젝트 p(서브 프로젝트 board · hooks)는 루트 r(서브 프로젝트 docs)의 멤버(apps/p)다. 프로젝트 q 에도 같은 id 의
// 카드가 있다. 기계 m 에 조정 세션 여럿과 다른 기계 m2 의 세션 하나.
func newBellFixture(t *testing.T) bellFixture {
	t.Helper()
	s, st := newSvc(t)
	c := context.Background()
	for _, p := range []string{"p", "q", "r"} {
		if err := st.UpsertProject(c, model.Project{ID: p, Path: "/nope/" + p, DefaultBranch: "main"}); err != nil {
			t.Fatal(err)
		}
	}
	for _, m := range []string{"m", "m2"} {
		if err := st.UpsertMachine(c, model.Machine{ID: m, Hostname: m}); err != nil {
			t.Fatal(err)
		}
	}
	if err := st.ReplaceWorkspaceMembers(c, "r", []model.WorkspaceMember{{Project: "p", Path: "apps/p"}}, time.Now()); err != nil {
		t.Fatal(err)
	}
	at := "'2026-01-01T00:00:00.000000Z'"
	rawExec(t, st,
		`INSERT INTO account(id, login, display_name, role, created_at) VALUES ('owner', 'owner', 'owner', 'admin', `+at+`)`,
		`INSERT INTO account(id, login, display_name, role, created_at) VALUES ('alice', 'alice', 'alice', 'member', `+at+`)`,
		`INSERT INTO project_subproject(project, name, paths, created_at, updated_at) VALUES ('p', 'board', '["board"]', `+at+`, `+at+`)`,
		`INSERT INTO project_subproject(project, name, paths, created_at, updated_at) VALUES ('p', 'hooks', '["hooks"]', `+at+`, `+at+`)`,
		`INSERT INTO project_subproject(project, name, paths, created_at, updated_at) VALUES ('r', 'docs', '["docs"]', `+at+`, `+at+`)`)
	f := bellFixture{s: s, st: st, id: map[string]string{}, obs: &bellObs{rel: map[string]map[string]*string{}}}
	f.coord(t, "disp", "r", "m", "cc-d", strp(""))     // 카드를 띄운 루트 조정 세션 - ①
	f.coord(t, "sub", "p", "m", "cc-s", strp("board")) // ②
	f.coord(t, "proj", "p", "m", "cc-p", strp(""))     // ③
	f.coord(t, "root", "r", "m", "cc-r", strp(""))     // ④
	f.coord(t, "null", "p", "m", "cc-n", nil)          // 띄운 자리 모름 - ⑤ 만
	f.coord(t, "far", "p", "m2", "cc-f", strp(""))     // 다른 계정의 기기 - 소유자 몫 어디에도 없다
	f.coord(t, "qq", "q", "m", "cc-q", strp(""))       // 다른 프로젝트 q 의 조정 세션
	// 카드를 띄운 세션 행은 같은 cc 의 다른 워크트리 행이다(관측되지 않는다) - ① 은 그 기계 · cc 의 세션(disp)으로 맞춘다.
	origin, _, err := st.OpenSessionAs(c, "p", "m", "/w/origin", "cc-d", "", model.HarnessClaude, time.Time{})
	if err != nil {
		t.Fatal(err)
	}
	for _, it := range []model.Item{
		{Project: "p", ID: "card", Paths: []string{"board/a.go"}, DispatchedBy: origin.ID},
		{Project: "q", ID: "card", Paths: []string{"x.go"}},
	} {
		it.Title, it.Body, it.CreatedAt = "t", "b", time.Now()
		if err := st.AddItem(c, it); err != nil {
			t.Fatal(err)
		}
	}
	return f
}

// coord 는 사람이 연 claude 세션을 실제 세션 열기 길(SessionStart 훅의 attended=true - 띄움 관측)로 열고, 그 기계 fd agent 의 세션 목록에
// 싣는다(rel nil 이면 띄운 자리 모름). watch 뒤면 목록을 곧바로 다시 맡긴다.
func (f bellFixture) coord(t *testing.T, name, project, machine, cc string, rel *string) {
	t.Helper()
	yes := true
	res, err := f.s.OpenSession(context.Background(), OpenSessionInput{Project: project, MachineID: machine, Hostname: machine,
		Worktree: "/w/" + name, CCSessionID: cc, Harness: model.HarnessClaude, LaunchRel: rel, Attended: &yes})
	if err != nil {
		t.Fatal(err)
	}
	f.id[name] = res.Session.ID
	if f.obs.rel[machine] == nil {
		f.obs.rel[machine] = map[string]*string{}
	}
	f.obs.rel[machine][res.Session.ID] = rel
	f.report(t, machine)
}

// watch 는 두 기계를 계정에 묶고(bellDevices) 그 fd agent 가 지금 세션 목록을 맡기게 한다 - 그 뒤 사다리의 후보가 선다.
func (f bellFixture) watch(t *testing.T) {
	t.Helper()
	f.obs.agents = map[string]*agentObs{}
	for m, d := range bellDevices {
		bindDevice(t, f.st, d[0], m, d[1])
		f.obs.agents[m] = newAgentObs(f.s, d[0], m, d[1])
		f.report(t, m)
	}
}

// report 는 기계 machine 의 fd agent 가 지금 세션 목록을 맡긴다(watch 전에는 아무것도 안 한다).
func (f bellFixture) report(t *testing.T, machine string) {
	t.Helper()
	if a := f.obs.agents[machine]; a != nil {
		a.put(t, f.obs.rel[machine])
	}
}

// unobserve 는 세션 name 을 그 기계 fd agent 의 목록에서 뺀다(세션을 닫았다 - 관측이 끊긴다).
func (f bellFixture) unobserve(t *testing.T, name string) {
	t.Helper()
	for m, rels := range f.obs.rel {
		if _, ok := rels[f.id[name]]; ok {
			delete(rels, f.id[name])
			f.report(t, m)
		}
	}
}

// route 는 카드 (p, item) 의 소유자 계정 몫 사다리를 「칸:이름,이름 …」으로 접는다 - 원장 초인종 계획의 재료 읽기(deviceLadder, 알림 묶음
// 없이 - 카드의 지금 차례 제한) 그대로이고, 카드 상세의 「알림이 갈 칸」 · 진행 화면도 같은 함수(accountLadders)를 지난다.
func (f bellFixture) route(t *testing.T, item string) (string, error) {
	t.Helper()
	var out string
	err := f.st.ReadTx(context.Background(), func(r store.Reader) error {
		var in judge.PlanInput
		if _, err := f.s.deviceLadder(context.Background(), r, "p", item, store.OwnerAccountID, f.s.now(), nil, &in); err != nil {
			return err
		}
		out = ladderNames(in.Ladder, f.names())
		return nil
	})
	return out, err
}

// ladderNames 는 사다리를 「칸:이름,이름 …」으로 접는다(칸 안은 세션 id 순 그대로).
func ladderNames(rungs []judge.Rung, names map[string]string) string {
	var parts []string
	for _, rg := range rungs {
		var ns []string
		for _, s := range rg.Sessions {
			ns = append(ns, names[s.SessionID])
		}
		parts = append(parts, fmt.Sprintf("%d:%s", rg.Rung, strings.Join(ns, ",")))
	}
	return strings.Join(parts, " ")
}
