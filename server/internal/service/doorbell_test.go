package service

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/kweiza/flightdeck/internal/auth"
	"github.com/kweiza/flightdeck/internal/judge"
	"github.com/kweiza/flightdeck/internal/model"
	"github.com/kweiza/flightdeck/internal/store"
)

// 받는 세션 사다리(Doorbell)를 실제 원장에서 잰다: 한 스냅숏 · 인가 먼저 · 안 보임 ≠ 없음 · (project, item) 정확 일치 · 쓰기 0.

type bellFixture struct {
	s  *Service
	st *store.Store
	id map[string]string // 이름 → 세션 id
}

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
	f := bellFixture{s: s, st: st, id: map[string]string{}}
	f.coord(t, "disp", "r", "m", "cc-d", strp(""))     // 카드를 띄운 루트 조정 세션 - ①
	f.coord(t, "sub", "p", "m", "cc-s", strp("board")) // ②
	f.coord(t, "proj", "p", "m", "cc-p", strp(""))     // ③
	f.coord(t, "root", "r", "m", "cc-r", strp(""))     // ④
	f.coord(t, "null", "p", "m", "cc-n", nil)          // 띄운 자리 모름 - ⑤ 만
	f.coord(t, "far", "p", "m2", "cc-f", strp(""))     // 다른 기계 - 어디에도 없다
	f.coord(t, "qq", "q", "m", "cc-q", strp(""))       // 다른 프로젝트 q 의 조정 세션
	// 카드를 띄운 세션 행은 같은 cc 의 다른 워크트리 행이다(받는 곳은 cwd 의 행으로 옮겨 다닌다) - ① 은 cc 로 맞춘다.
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

func strp(v string) *string { return &v }

// coord 는 사람이 연 claude 세션을 열고 받는 곳을 적는다(rel nil 이면 띄운 자리 모름).
func (f bellFixture) coord(t *testing.T, name, project, machine, cc string, rel *string) {
	t.Helper()
	c := context.Background()
	sess, _, err := f.st.OpenSessionAs(c, project, machine, "/w/"+name, cc, "", model.HarnessClaude, time.Time{})
	if err != nil {
		t.Fatal(err)
	}
	yes := true
	if _, err := f.st.PutInbox(c, sess.ID, "/s/"+name, "default", store.LaunchObs{Observed: true, Rel: rel, Attended: &yes}, time.Now()); err != nil {
		t.Fatal(err)
	}
	f.id[name] = sess.ID
}

// ladder 는 응답의 사다리를 이름으로 접는다: 「번호:이름,이름」.
func (f bellFixture) ladder(r InboxRoute) string {
	back := map[string]string{}
	for n, id := range f.id {
		back[id] = n
	}
	var parts []string
	for _, rg := range r.Route.Rungs {
		var ns []string
		for _, s := range rg.Sessions {
			ns = append(ns, back[s.SessionID])
		}
		parts = append(parts, fmt.Sprintf("%d:%s", rg.Rung, strings.Join(ns, ",")))
	}
	return strings.Join(parts, " ")
}

func (f bellFixture) ledgerRows(t *testing.T) string {
	t.Helper()
	return fmt.Sprintf("이벤트 %d · 받는 곳 %d · 세션 %d · 항목 %d",
		countRows(t, f.st, `SELECT count(*) FROM event`), countRows(t, f.st, `SELECT count(*) FROM session_inbox`),
		countRows(t, f.st, `SELECT count(*) FROM session`), countRows(t, f.st, `SELECT count(*) FROM item`))
}

func TestDoorbellRouteOnTheLedger(t *testing.T) {
	f := newBellFixture(t)
	before := f.ledgerRows(t)
	got, err := f.s.Doorbell(ownerDevice(), DoorbellQuery{Project: "p", Item: "card", Machine: "ignored"})
	if err != nil {
		t.Fatal(err)
	}
	if l := f.ladder(got); l != "1:disp 2:sub 3:proj 4:root 5:null" {
		t.Fatalf("사다리 = %q", l)
	}
	if got.Route.Attach != judge.AttachInside || got.Route.Degraded != "" || got.Route.Rungs[1].Subproject != "board" ||
		got.Route.Project != "p" || got.Route.Item != "card" {
		t.Fatalf("route = %+v", got.Route)
	}
	if len(got.Inbox) != 1 || got.Inbox[0].SessionID != f.id["disp"] || got.Legacy == nil {
		t.Fatalf("inbox 는 첫 칸이어야 한다: %+v", got)
	}
	// ④ 는 예전 규칙(그 프로젝트 · 그 기계)으로는 0건이었다.
	old, err := f.st.ListInbox(context.Background(), "p", "m")
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range old {
		if e.SessionID == f.id["root"] || e.SessionID == f.id["disp"] {
			t.Fatalf("예전 목록에 루트 세션이 있다: %+v", e)
		}
	}
	// 같은 이름의 다른 프로젝트 카드: 정확히 (q, card) - p 의 띄운 세션은 ① 이 아니다.
	q, err := f.s.Doorbell(ownerDevice(), DoorbellQuery{Project: "q", Item: "card"})
	if err != nil {
		t.Fatal(err)
	}
	if l := f.ladder(q); l != "3:qq" || q.Route.Attach != judge.AttachNone {
		t.Fatalf("q/card 사다리 = %q · %s", l, q.Route.Attach)
	}
	if after := f.ledgerRows(t); after != before {
		t.Fatalf("읽기가 원장을 바꿨다: %s → %s", before, after)
	}
	// ① 의 세 열쇠: 만든 세션 · 지금 선점한 세션도 ① 이고, 카드를 띄운 세션 행이 닫혔어도(상태 무관) 같은 cc 의 받는 곳은 ① 이다.
	c := context.Background()
	for _, it := range []model.Item{
		{Project: "p", ID: "made", Paths: []string{"x.go"}, CreatedSession: f.id["sub"]},
		{Project: "p", ID: "held", Paths: []string{"x.go"}},
	} {
		it.Title, it.Body, it.CreatedAt = "t", "b", time.Now()
		if err := f.st.AddItem(c, it); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := f.st.ClaimItem(c, "p", "held", f.id["null"], time.Now()); err != nil {
		t.Fatal(err)
	}
	for item, want := range map[string]string{"made": "1:sub 3:proj 4:disp,root 5:null", "held": "1:null 3:proj 4:disp,root 5:sub"} {
		got, err := f.s.Doorbell(ownerDevice(), DoorbellQuery{Project: "p", Item: item})
		if err != nil || f.ladder(got) != want {
			t.Fatalf("%s 사다리 = %q, %v - %q 여야 한다", item, f.ladder(got), err, want)
		}
	}
	rawExec(t, f.st, `UPDATE session SET state = 'done' WHERE id = (SELECT dispatched_by FROM item WHERE project = 'p' AND id = 'card')`)
	if got, err := f.s.Doorbell(ownerDevice(), DoorbellQuery{Project: "p", Item: "card"}); err != nil || !strings.HasPrefix(f.ladder(got), "1:disp ") {
		t.Fatalf("띄운 세션 행이 닫힌 뒤 = %q, %v - 같은 cc 의 받는 곳이 ① 이어야 한다", f.ladder(got), err)
	}
	// 닫힌 세션은 후보가 아니다.
	if err := f.st.SetSessionState(context.Background(), f.id["sub"], model.SessionDone, ""); err != nil {
		t.Fatal(err)
	}
	got, err = f.s.Doorbell(ownerDevice(), DoorbellQuery{Project: "p", Item: "card"})
	if err != nil || f.ladder(got) != "1:disp 3:proj 4:root 5:null" {
		t.Fatalf("닫힌 ② 세션 뒤 사다리 = %q, %v", f.ladder(got), err)
	}
}

// 인가: 소유자 기기만(기계는 토큰), 전환 주체는 쿼리 machine, 그 밖은 거절. 거절은 카드를 읽기 전이라 카드가 있든 없든 같다.
func TestDoorbellRouteAuthorization(t *testing.T) {
	f := newBellFixture(t)
	alice := auth.WithPrincipal(context.Background(), auth.Principal{Kind: auth.KindDevice, AccountID: "alice", MachineID: "m", DeviceToken: "th-a"})
	web := auth.WithPrincipal(context.Background(), auth.Principal{Kind: auth.KindWeb, AccountID: store.OwnerAccountID, Role: auth.RoleAdmin})
	boot := auth.WithPrincipal(context.Background(), auth.Principal{Kind: auth.KindBootstrap})
	anon := auth.WithPrincipal(context.Background(), auth.Principal{Kind: auth.KindAnonymous, Role: auth.RoleAdmin})
	before := f.ledgerRows(t)
	for name, c := range map[string]context.Context{"비소유자 기기": alice, "화면": web, "부트스트랩": boot} {
		var msgs []string
		for _, item := range []string{"card", "nope"} {
			_, err := f.s.Doorbell(c, DoorbellQuery{Project: "p", Item: item, Machine: "m"})
			var rf *RouteForbiddenError
			if !errors.As(err, &rf) {
				t.Fatalf("%s · %s = %v, 거절이어야 한다", name, item, err)
			}
			msgs = append(msgs, err.Error())
		}
		if msgs[0] != msgs[1] {
			t.Fatalf("%s: 있는 카드와 없는 카드의 거절이 다르다 - 카드 존재 오라클: %q / %q", name, msgs[0], msgs[1])
		}
	}
	for name, c := range map[string]context.Context{"공용": sharedCtx(), "무인증": anon} {
		if _, err := f.s.Doorbell(c, DoorbellQuery{Project: "p", Item: "card"}); err == nil || !strings.Contains(err.Error(), "machine") {
			t.Fatalf("%s 주체에 machine 없음 = %v, 거절이어야 한다", name, err)
		}
		got, err := f.s.Doorbell(c, DoorbellQuery{Project: "p", Item: "card", Machine: "m2"})
		if err != nil || f.ladder(got) != "3:far" {
			t.Fatalf("%s 주체의 쿼리 기계 m2 = %q, %v", name, f.ladder(got), err)
		}
	}
	// 소유자 기기는 쿼리 machine 을 버린다(m2 를 적어도 m 의 사다리).
	got, err := f.s.Doorbell(ownerDevice(), DoorbellQuery{Project: "p", Item: "card", Machine: "m2"})
	if err != nil || !strings.HasPrefix(f.ladder(got), "1:disp") {
		t.Fatalf("소유자 기기의 machine 쿼리 = %q, %v", f.ladder(got), err)
	}
	var nf *store.NotFoundError
	if _, err := f.s.Doorbell(ownerDevice(), DoorbellQuery{Project: "p", Item: "nope"}); !errors.As(err, &nf) || nf.Kind != store.NFItem {
		t.Fatalf("없는 카드 = %v, NFItem 이어야 한다", err)
	}
	if after := f.ledgerRows(t); after != before {
		t.Fatalf("거절 · 읽기가 원장을 바꿨다: %s → %s", before, after)
	}
}

func TestCanReadDoorbellRouteTable(t *testing.T) {
	cases := []struct {
		p     auth.Principal
		owner string
		ok    bool
	}{
		{auth.Principal{Kind: auth.KindDevice, AccountID: "owner"}, "owner", true},
		{auth.Principal{Kind: auth.KindDevice, AccountID: "alice"}, "owner", false},
		{auth.Principal{Kind: auth.KindDevice, AccountID: ""}, "", false}, // 소유자를 확정한 기록이 없다
		{auth.Principal{Kind: auth.KindShared}, "", true},
		{auth.Principal{Kind: auth.KindAnonymous}, "", true},
		{auth.Principal{}, "", true},
		{auth.Principal{Kind: auth.KindWeb, AccountID: "owner"}, "owner", false},
		{auth.Principal{Kind: auth.KindBootstrap}, "owner", false},
		{auth.Principal{Kind: "future"}, "owner", false},
	}
	for _, c := range cases {
		if v := CanReadDoorbellRoute(c.p, c.owner); v.OK != c.ok || v.Reason == "" {
			t.Errorf("%+v owner=%q = %+v, ok=%v 여야 한다", c.p, c.owner, v, c.ok)
		}
	}
}

// 안 보임 ≠ 없음: 정의를 못 읽으면 ① 과 프로젝트 한정 ⑤ 만(attach unread · degraded). 인가 · 필수 읽기 실패와 요청 기한 만료는 ⑤ 로
// 접지 않고 오류다.
func TestDoorbellRouteUnreadMaterials(t *testing.T) {
	f := newBellFixture(t)
	rawExec(t, f.st, `ALTER TABLE project_subproject RENAME TO project_subproject_hidden`)
	got, err := f.s.Doorbell(ownerDevice(), DoorbellQuery{Project: "p", Item: "card"})
	if err != nil {
		t.Fatalf("정의를 못 읽어도 사다리는 서야 한다: %v", err)
	}
	if l := f.ladder(got); l != "1:disp 5:sub,proj,null" || got.Route.Degraded != DoorbellDegradedBranches ||
		got.Route.Attach != DoorbellAttachUnread {
		t.Fatalf("재료 없는 사다리 = %q · %+v", l, got.Route)
	}
	rawExec(t, f.st, `ALTER TABLE project_subproject_hidden RENAME TO project_subproject`)

	for _, tbl := range []string{"account", "session_inbox", "claim"} {
		rawExec(t, f.st, `ALTER TABLE `+tbl+` RENAME TO `+tbl+`_hidden`)
		_, err := f.s.Doorbell(ownerDevice(), DoorbellQuery{Project: "p", Item: "card"})
		rawExec(t, f.st, `ALTER TABLE `+tbl+`_hidden RENAME TO `+tbl)
		var rf *RouteForbiddenError
		if err == nil || errors.As(err, &rf) {
			t.Fatalf("%s 를 못 읽었는데 %v - 오류여야 한다(거절 · 사다리 아님)", tbl, err)
		}
	}

	// 요청 기한이 갈래 재료 읽기 앞에서 끝나면 degraded 가 아니라 오류다.
	c, cancel := context.WithCancel(ownerDevice())
	f.s.doorbellGap = func(step string) {
		if step == "legacy" {
			cancel()
		}
	}
	defer func() { f.s.doorbellGap = nil }()
	if got, err := f.s.Doorbell(c, DoorbellQuery{Project: "p", Item: "card"}); err == nil {
		t.Fatalf("기한이 끝났는데 응답 %+v", got.Route)
	}
}

// 한 응답은 한 시점이다: 단계 사이에 다른 연결이 받는 곳 · 선점 · 정의 · 카드를 바꿔 커밋해도 응답은 첫 질의의 스냅숏이다.
func TestDoorbellRouteIsOneSnapshot(t *testing.T) {
	for _, step := range []string{"card", "candidates", "legacy"} {
		t.Run(step, func(t *testing.T) {
			f := newBellFixture(t)
			want, err := f.s.Doorbell(ownerDevice(), DoorbellQuery{Project: "p", Item: "card"})
			if err != nil {
				t.Fatal(err)
			}
			fired := false
			f.s.doorbellGap = func(s string) {
				if s != step || fired {
					return
				}
				fired = true
				rawExec(t, f.st,
					`DELETE FROM session_inbox WHERE session_id = '`+f.id["disp"]+`'`,
					`UPDATE item SET dispatched_by = NULL, paths = '["hooks/x"]' WHERE project = 'p' AND id = 'card'`,
					`UPDATE project_subproject SET paths = '["elsewhere"]' WHERE project = 'p' AND name = 'board'`,
					`DELETE FROM project_member`,
					`UPDATE session SET launch_rel = 'hooks' WHERE id = '`+f.id["proj"]+`'`)
			}
			got, err := f.s.Doorbell(ownerDevice(), DoorbellQuery{Project: "p", Item: "card"})
			if err != nil || !fired {
				t.Fatalf("끼운 읽기 = %v (끼움 %v)", err, fired)
			}
			if f.ladder(got) != f.ladder(want) || got.Route.Attach != want.Route.Attach {
				t.Fatalf("끼운 변경이 응답에 섞였다: %q ≠ %q", f.ladder(got), f.ladder(want))
			}
			f.s.doorbellGap = nil
			after, err := f.s.Doorbell(ownerDevice(), DoorbellQuery{Project: "p", Item: "card"})
			if err != nil || f.ladder(after) == f.ladder(want) {
				t.Fatalf("변경 뒤 새 읽기는 달라야 한다(끼움이 닿았는지): %q, %v", f.ladder(after), err)
			}
		})
	}
}
