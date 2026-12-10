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

// coord 는 사람이 연 claude 세션을 실제 세션 열기 길(SessionStart 훅의 attended=true - 띄움 관측)로 열고 받는 곳을 적는다(rel nil 이면
// 띄운 자리 모름).
func (f bellFixture) coord(t *testing.T, name, project, machine, cc string, rel *string) {
	t.Helper()
	c := context.Background()
	yes := true
	res, err := f.s.OpenSession(c, OpenSessionInput{Project: project, MachineID: machine, Hostname: machine, Worktree: "/w/" + name,
		CCSessionID: cc, Harness: model.HarnessClaude, LaunchRel: rel, Attended: &yes})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.st.PutInbox(c, res.Session.ID, "/s/"+name, "default", store.LaunchObs{Observed: true, Rel: rel, Attended: &yes},
		time.Now()); err != nil {
		t.Fatal(err)
	}
	f.id[name] = res.Session.ID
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

// 조합 표: 단계 둘 × 주체. 소유자 한정은 accounts 단계(와 단계 모름)의 기기 토큰에만 - 전환 단계의 기기는 item 없는 읽기와 같은
// 규칙(토큰의 기계)이고, 공용 토큰 · 무인증은 지금 규칙, 화면 · 부트스트랩 · 모르는 갈래는 단계와 무관하게 거절이다.
func TestCanReadDoorbellRouteTable(t *testing.T) {
	type row struct {
		p     auth.Principal
		owner string
		ok    map[auth.Mode]bool // 단계별 기대("" = 단계 모름)
	}
	all := func(v bool) map[auth.Mode]bool {
		return map[auth.Mode]bool{auth.ModeTransition: v, auth.ModeAccounts: v, "": v}
	}
	strict := func(v bool) map[auth.Mode]bool { // 전환 단계만 통과, 나머지는 v
		return map[auth.Mode]bool{auth.ModeTransition: true, auth.ModeAccounts: v, "": v}
	}
	rows := []row{
		{auth.Principal{Kind: auth.KindDevice, AccountID: "owner"}, "owner", all(true)},     // 소유자 기기
		{auth.Principal{Kind: auth.KindDevice, AccountID: "alice"}, "owner", strict(false)}, // 회원 기기
		{auth.Principal{Kind: auth.KindDevice, AccountID: ""}, "", strict(false)},           // 소유자를 확정한 기록이 없다
		{auth.Principal{Kind: auth.KindShared}, "", all(true)},                              // 공용 토큰
		{auth.Principal{Kind: auth.KindAnonymous}, "", all(true)},                           // 허용된 무인증
		{auth.Principal{}, "", all(true)},                                                   // 서버 안 호출
		{auth.Principal{Kind: auth.KindWeb, AccountID: "owner"}, "owner", all(false)},       // 화면 쿠키
		{auth.Principal{Kind: auth.KindBootstrap}, "owner", all(false)},                     // 부트스트랩
		{auth.Principal{Kind: "future"}, "owner", all(false)},                               // 모르는 갈래
	}
	for _, c := range rows {
		for mode, want := range c.ok {
			p := c.p
			if p.Kind != "" {
				p.Mode = mode
			}
			if v := CanReadDoorbellRoute(p, c.owner); v.OK != want || v.Reason == "" {
				t.Errorf("%+v owner=%q = %+v, ok=%v 여야 한다", p, c.owner, v, want)
			}
			if doorbellNeedsOwner(p) != (p.Kind == auth.KindDevice && mode != auth.ModeTransition) {
				t.Errorf("%+v: 소유자를 견주는 갈래 판정이 틀렸다", p)
			}
		}
	}
}

// 전환 단계의 회원 기기는 토큰의 기계로 읽는다(쿼리 machine 은 버린다) - 소유자 기록을 읽지 않는다(account 표를 가려도 선다).
func TestDoorbellRouteTransitionDeviceUsesTheTokenMachine(t *testing.T) {
	f := newBellFixture(t)
	kim := auth.WithPrincipal(context.Background(), auth.Principal{Kind: auth.KindDevice, AccountID: "alice", MachineID: "m2",
		DeviceToken: "th-k", Mode: auth.ModeTransition})
	rawExec(t, f.st, `ALTER TABLE account RENAME TO account_hidden`)
	got, err := f.s.Doorbell(kim, DoorbellQuery{Project: "p", Item: "card", Machine: "m"})
	rawExec(t, f.st, `ALTER TABLE account_hidden RENAME TO account`)
	if err != nil || f.ladder(got) != "3:far" {
		t.Fatalf("전환 단계 회원 기기 = %q, %v - 토큰의 기계 m2 의 사다리여야 한다", f.ladder(got), err)
	}
	acc := auth.WithPrincipal(context.Background(), auth.Principal{Kind: auth.KindDevice, AccountID: "alice", MachineID: "m2",
		DeviceToken: "th-k", Mode: auth.ModeAccounts})
	var rf *RouteForbiddenError
	if _, err := f.s.Doorbell(acc, DoorbellQuery{Project: "p", Item: "card"}); !errors.As(err, &rf) {
		t.Fatalf("accounts 단계 회원 기기 = %v, 거절이어야 한다", err)
	}
}

// ① 은 카드 세션의 직접 키가 먼저다: 카드를 띄운 세션의 받는 곳이 살아 있으면, 같은 기계 다른 프로젝트에서 같은 cc 로 다시 연 세션은
// ① 이 아니다(제 칸으로 간다). 직접 키의 받는 곳이 없을 때만 보조 키로 옮겨 간 받는 곳을 찾는다.
func TestDoorbellRouteCardRungPrefersTheDirectSession(t *testing.T) {
	f := newBellFixture(t)
	c := context.Background()
	var origin string
	if err := f.st.DB().QueryRow(`SELECT dispatched_by FROM item WHERE project = 'p' AND id = 'card'`).Scan(&origin); err != nil {
		t.Fatal(err)
	}
	yes := true
	if _, err := f.st.PutInbox(c, origin, "/s/origin", "default", store.LaunchObs{Observed: true, Rel: strp(""), Attended: &yes}, time.Now()); err != nil {
		t.Fatal(err)
	}
	f.id["origin"] = origin
	got, err := f.s.Doorbell(ownerDevice(), DoorbellQuery{Project: "p", Item: "card"})
	if err != nil || f.ladder(got) != "1:origin 2:sub 3:proj 4:disp,root 5:null" {
		t.Fatalf("직접 키가 살아 있을 때 = %q, %v - ① 은 origin 만이어야 한다", f.ladder(got), err)
	}
	rawExec(t, f.st, `DELETE FROM session_inbox WHERE session_id = '`+origin+`'`)
	if got, err := f.s.Doorbell(ownerDevice(), DoorbellQuery{Project: "p", Item: "card"}); err != nil || !strings.HasPrefix(f.ladder(got), "1:disp ") {
		t.Fatalf("직접 키의 받는 곳이 없을 때 = %q, %v - 보조 키(같은 cc)의 disp 가 ① 이어야 한다", f.ladder(got), err)
	}
}

// 후보가 상한을 넘으면 잘린 사다리가 아니라 오류다.
func TestDoorbellRouteRefusesTooManyCandidates(t *testing.T) {
	f := newBellFixture(t)
	at := "'2026-01-01T00:00:00.000000Z'"
	rawExec(t, f.st,
		`INSERT INTO session(id, project, machine_id, worktree, cc_session_id, state, opened_at, harness, attended)
		 SELECT 'n-' || lpad(g::text, 4, '0'), 'p', 'm', '/w/n' || g, 'cc-n' || g, 'active', `+at+`, 'claude', true FROM generate_series(1, `+
			fmt.Sprint(store.DoorbellCandidateMax)+`) g`,
		`INSERT INTO session_inbox(session_id, machine_id, socket, mode, seen_at) SELECT id, 'm', '/s/' || id, 'default', `+at+` FROM session WHERE id LIKE 'n-%'`)
	var over *store.DoorbellCandidatesOverflowError
	if got, err := f.s.Doorbell(ownerDevice(), DoorbellQuery{Project: "p", Item: "card"}); !errors.As(err, &over) {
		t.Fatalf("후보 상한을 넘었는데 %q, %v", f.ladder(got), err)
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

	// 카드 paths 를 못 풀면 갈래 재료 실패다: ① · ⑤ 만(500 이 아니다).
	rawExec(t, f.st, `UPDATE item SET paths = 'not json' WHERE project = 'p' AND id = 'card'`)
	got, err = f.s.Doorbell(ownerDevice(), DoorbellQuery{Project: "p", Item: "card"})
	if err != nil || f.ladder(got) != "1:disp 5:sub,proj,null" || got.Route.Degraded != DoorbellDegradedBranches ||
		got.Route.Attach != DoorbellAttachUnread {
		t.Fatalf("깨진 paths 의 사다리 = %q · %+v, %v", f.ladder(got), got.Route, err)
	}
	rawExec(t, f.st, `UPDATE item SET paths = '["board/a.go"]' WHERE project = 'p' AND id = 'card'`)

	// 루트 재료만 못 읽어도(P 는 읽음) 반쪽 재료로 ②③ 을 세우지 않는다: ① · ⑤ 만.
	rawExec(t, f.st, `UPDATE project_subproject SET paths = 'not json' WHERE project = 'r'`)
	got, err = f.s.Doorbell(ownerDevice(), DoorbellQuery{Project: "p", Item: "card"})
	if err != nil || f.ladder(got) != "1:disp 5:sub,proj,null" || got.Route.Degraded != DoorbellDegradedBranches ||
		got.Route.Attach != DoorbellAttachUnread {
		t.Fatalf("루트 재료만 못 읽은 사다리 = %q · %+v, %v", f.ladder(got), got.Route, err)
	}
	rawExec(t, f.st, `UPDATE project_subproject SET paths = '["docs"]' WHERE project = 'r'`)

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
	// 마지막 질의 뒤에 기한이 끝나도 오류다: 워크스페이스 밖 q 는 P 갈래 재료(branches)가 마지막 질의다.
	c2, cancel2 := context.WithCancel(ownerDevice())
	f.s.doorbellGap = func(step string) {
		if step == "branches" {
			cancel2()
		}
	}
	if got, err := f.s.Doorbell(c2, DoorbellQuery{Project: "q", Item: "card"}); !errors.Is(err, context.Canceled) {
		t.Fatalf("마지막 질의 뒤 기한이 끝났는데 %q, %v", f.ladder(got), err)
	}
}

// 한 응답은 한 시점이다: 단계 사이에 다른 연결이 받는 곳 · 선점 · 정의 · 카드를 바꿔 커밋해도 응답은 첫 질의의 스냅숏이다.
func TestDoorbellRouteIsOneSnapshot(t *testing.T) {
	for _, step := range []string{"card", "candidates", "legacy", "branches"} {
		t.Run(step, func(t *testing.T) {
			f := newBellFixture(t)
			ask := DoorbellQuery{Project: "p", Item: "card", Legacy: []store.LegacyAsk{{CC: "cc-p", Dir: "/w/proj"}}}
			want, err := f.s.Doorbell(ownerDevice(), ask)
			if err != nil || fmt.Sprint(want.Legacy) != "[cc-p]" {
				t.Fatalf("기준 = %v, %v", want.Legacy, err)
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
					`UPDATE project_member SET path = 'apps/moved'`,
					`UPDATE session SET launch_rel = 'hooks', worktree = '/w/moved' WHERE id = '`+f.id["proj"]+`'`,
					`UPDATE project_subproject SET paths = 'not json' WHERE project = 'r'`) // 루트 정의 - 보이면 degraded 다
			}
			snap := func(r InboxRoute) string {
				return fmt.Sprintf("%s · %s · %s · %v", f.ladder(r), r.Route.Attach, r.Route.Degraded, r.Legacy)
			}
			got, err := f.s.Doorbell(ownerDevice(), ask)
			if err != nil || !fired {
				t.Fatalf("끼운 읽기 = %v (끼움 %v)", err, fired)
			}
			if snap(got) != snap(want) {
				t.Fatalf("끼운 변경이 응답에 섞였다: %q ≠ %q", snap(got), snap(want))
			}
			f.s.doorbellGap = nil
			after, err := f.s.Doorbell(ownerDevice(), ask)
			if err != nil || f.ladder(after) == f.ladder(want) || fmt.Sprint(after.Legacy) != "[]" || after.Route.Degraded == "" {
				t.Fatalf("변경 뒤 새 읽기는 사다리 · 옛 등록 · 루트 정의 모두 달라야 한다(끼움이 닿았는지): %q, %v", snap(after), err)
			}
		})
	}
}
