package service

import (
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/kweiza/flightdeck/internal/auth"
	"github.com/kweiza/flightdeck/internal/judge"
	"github.com/kweiza/flightdeck/internal/model"
	"github.com/kweiza/flightdeck/internal/store"
)

// 받는 계정마다의 사다리(ladder.go 의 accountLadders · coordLine)를 실제 원장과 실제 계획기로 잰다. 받는 세션의 출처는 fd agent 가 맡긴 기기
// 세션 관측(device_session)뿐이고(038 - 받는 곳 표가 없다), 새로 맡길 일(ask)의 받는 계정은 24시간 띄움 기록이다. 세 화면(카드 상세 · 진행 ·
// 칸반 갈래 머리)이 낸 계정별 세션은 같은 동작으로 계획기가 실제로 고른 시도의 세션과 같아야 하고, 계정마다 따로다(합치지 않는다).

// ── 기기 관측 고정물(이 패키지 시험 공용) ──

// bindDevice 는 계정 account 의 기기 machine(토큰 지문 token)을 둔다. 계정 행이 없으면 회원으로 만든다.
func bindDevice(t *testing.T, st *store.Store, account, machine, token string) {
	t.Helper()
	if err := st.UpsertMachine(ctx(), model.Machine{ID: machine, Hostname: machine}); err != nil {
		t.Fatal(err)
	}
	rawExec(t, st,
		`INSERT INTO account(id, login, display_name, role, created_at) VALUES ('`+account+`', '`+account+`', '`+account+`', 'member',
			'2026-01-01T00:00:00.000000Z') ON CONFLICT (id) DO NOTHING`,
		`UPDATE machine SET account_id = '`+account+`', token_hash = '`+token+`' WHERE id = '`+machine+`'`)
}

// launchCoord 는 기기 machine 에서 사람이 띄운 claude 조정 세션 하나를 열고, 같은 Tx 에 띄움 기록(띄운 자리 rel - nil 이면 모름 · 때 at)을
// 남긴다 - 세션 열기가 띄움 관측(attended)을 실었을 때 service 의 OpenSession 이 하는 두 쓰기 그대로다. 세션 id 를 낸다.
func launchCoord(t *testing.T, st *store.Store, project, machine, cc string, rel *string, at time.Time) string {
	t.Helper()
	var id string
	err := st.Tx(ctx(), func(x *store.Tx) error {
		sess, _, err := x.OpenSessionAs(project, machine, "/w/"+cc, cc, "", model.HarnessClaude, at)
		if err != nil {
			return err
		}
		id = sess.ID
		return x.MarkLaunched(sess.ID, rel, true, at)
	})
	if err != nil {
		t.Fatalf("조정 세션 %s 띄우기: %v", cc, err)
	}
	return id
}

// agentObs 는 기기 하나의 fd agent 다: 세션 목록 PUT 을 차지(세대 0)부터 세대 · 순번을 이어 맡긴다. 세션마다 관측 번호는 이번 순번이라 늘
// 새 관측이다(살아 있음이 서버 지금으로 다시 선다).
type agentObs struct {
	s        *Service
	who      auth.Principal
	gen, seq int64
}

func newAgentObs(s *Service, account, machine, token string) *agentObs {
	return &agentObs{s: s, who: auth.Principal{Kind: auth.KindDevice, AccountID: account, Role: auth.RoleMember, MachineID: machine,
		DeviceToken: token}}
}

// put 은 세션 목록 하나를 맡긴다: rels 의 세션마다 그 기기가 관측한 띄운 자리(nil 이면 모름)와 사람이 띄움(참). 목록에 없는 세션은 관측이
// 끊긴다(닫았다).
func (a *agentObs) put(t *testing.T, rels map[string]*string) {
	t.Helper()
	a.seq++
	req := model.DeviceSessionsPut{Agent: planAgent, Run: planRun1, Gen: a.gen, Seq: a.seq, Sessions: []model.DeviceSessionObs{}}
	if a.gen == 0 {
		req.PrevGen = new(int64)
	}
	for _, id := range slices.Sorted(maps.Keys(rels)) {
		o := model.DeviceSessionObs{ID: id, Reg: planReg, Obs: a.seq, Attended: model.OptBool{Set: true, V: true},
			LaunchRel: model.OptString{Set: true, Null: true}}
		if r := rels[id]; r != nil {
			o.LaunchRel = model.OptString{Set: true, V: *r}
		}
		req.Sessions = append(req.Sessions, o)
	}
	out, err := a.s.PutDeviceSessions(auth.WithPrincipal(ctx(), a.who), req)
	if err != nil || out.Accepted != len(rels) {
		t.Fatalf("기기 %s 세션 목록 PUT = %+v, %v(맡긴 세션 %d)", a.who.MachineID, out, err, len(rels))
	}
	a.gen = out.Gen
}

// observeRoot 는 계정 account 가 프로젝트 project 의 저장소 뿌리에서 띄운 조정 세션 n 개를 열고(띄움 때 at), 그 계정 기기들의 fd agent 가
// 모두 살아 있다고 맡기게 한다. PUT 한 번에 model.DeviceSessionsMax 개까지라 기기를 그만큼씩 나눈다.
func observeRoot(t *testing.T, s *Service, st *store.Store, account, project string, n int, at time.Time) {
	t.Helper()
	for m := 0; m*model.DeviceSessionsMax < n; m++ {
		machine := fmt.Sprintf("%s-%s-%d", account, project, m)
		bindDevice(t, st, account, machine, "th-"+machine)
		rels := map[string]*string{}
		for i := m * model.DeviceSessionsMax; i < min(n, (m+1)*model.DeviceSessionsMax); i++ {
			rels[launchCoord(t, st, project, machine, fmt.Sprintf("cc-%s-%s-%03d", account, project, i), strp(""), at)] = strp("")
		}
		newAgentObs(s, account, machine, "th-"+machine).put(t, rels)
	}
}

// ── 사다리 꼴 ──

// rungOf 는 첫 칸 하나의 비교 꼴 「칸 이름 갈래 [세션…]」이다. 세션은 names 의 시험 이름이고 이름순이다(칸 안 순서는 세션 id 순이라 시험
// 이름으로는 정해지지 않는다 - 집합으로 맞댄다). 후보가 없으면 칸 0 이다.
func rungOf(names map[string]string, rung int, name, sub string, ids []string) string {
	ns := make([]string, 0, len(ids))
	for _, id := range ids {
		if n := names[id]; n != "" {
			id = n
		}
		ns = append(ns, id)
	}
	slices.Sort(ns)
	return fmt.Sprintf("%d %s %s %v", rung, name, sub, ns)
}

// lineRungs 는 조정 세션 줄의 받는 계정마다 첫 칸(rungOf)이다.
func lineRungs(names map[string]string, c *ProgressCoordinator) map[string]string {
	out := map[string]string{}
	for _, a := range c.Accounts {
		var ids []string
		for _, s := range a.Sessions {
			ids = append(ids, s.ID)
		}
		out[a.AccountID] = rungOf(names, a.Rung, a.Name, a.Subproject, ids)
	}
	return out
}

// lineAccounts 는 줄의 받는 계정 id 들이다(줄 순서 그대로).
func lineAccounts(c *ProgressCoordinator) []string {
	out := []string{}
	for _, a := range c.Accounts {
		out = append(out, a.AccountID)
	}
	return out
}

// lineTried 는 줄이 「알림이 갈 칸」으로 보인 것을 시도의 꼴(tried)로 옮긴다: 후보가 있는 계정마다 「칸 [세션…]」. 칸 0(전달 대기)인 계정은
// 시도가 없어야 하므로 빠진다.
func lineTried(names map[string]string, c *ProgressCoordinator) map[string]string {
	out := map[string]string{}
	for _, a := range c.Accounts {
		if a.Rung == 0 {
			continue
		}
		var ids []string
		for _, s := range a.Sessions {
			ids = append(ids, s.ID)
		}
		out[a.AccountID] = rungOf(names, a.Rung, "", "", ids)
	}
	return out
}

// plannerRung 은 계획기가 카드 (project, item) 의 받는 계정 account 몫에 고르는 첫 칸이다(deviceLadder - 계획 재료 읽기 그대로, 서버 지금).
func plannerRung(t *testing.T, s *Service, names map[string]string, project, item, account string) string {
	t.Helper()
	var out string
	err := s.st.ReadTx(ctx(), func(r store.Reader) error {
		var in judge.PlanInput
		if _, err := s.deviceLadder(ctx(), r, project, item, account, s.now(), nil, &in); err != nil {
			return err
		}
		top := judge.Rung{}
		if len(in.Ladder) > 0 {
			top = in.Ladder[0]
		}
		var ids []string
		for _, x := range top.Sessions {
			ids = append(ids, x.SessionID)
		}
		out = rungOf(names, top.Rung, top.Name, top.Subproject, ids)
		return nil
	})
	if err != nil {
		t.Fatalf("계획 사다리(%s/%s · %s): %v", project, item, account, err)
	}
	return out
}

// tried 는 알림 n 의 1회차 시도를 받는 계정마다 「칸 [세션…]」으로 낸다 - 계획기가 실제로 고른 첫 칸이다. 시도가 없는 계정은 없다.
func (f *planFixture) tried(t *testing.T, n int64) map[string]string {
	t.Helper()
	rows, err := f.st.DB().Query(`SELECT account_id, rung, session_id FROM notification_attempt WHERE notification_id = $1 AND round = 1
		ORDER BY account_id, session_id`, n)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	rung := map[string]int{}
	ids := map[string][]string{}
	for rows.Next() {
		var a, sess string
		var r int
		if err := rows.Scan(&a, &r, &sess); err != nil {
			t.Fatal(err)
		}
		if old, ok := rung[a]; ok && old != r {
			t.Fatalf("알림 %d 의 계정 %s 1회차가 칸 %d · %d 에 걸쳤다", n, a, old, r)
		}
		rung[a], ids[a] = r, append(ids[a], sess)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	out := map[string]string{}
	for a, r := range rung {
		out[a] = rungOf(f.names, r, "", "", ids[a])
	}
	return out
}

// targets 는 알림 n 의 받는 줄과 받는 계정(id 순)이다.
func (f *planFixture) targets(t *testing.T, n int64) (string, []string) {
	t.Helper()
	var rule string
	if err := f.st.DB().QueryRow(`SELECT rule FROM notification WHERE id = $1`, n).Scan(&rule); err != nil {
		t.Fatal(err)
	}
	rows, err := f.st.DB().Query(`SELECT account_id FROM notification_target WHERE notification_id = $1 ORDER BY account_id`, n)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	out := []string{}
	for rows.Next() {
		var a string
		if err := rows.Scan(&a); err != nil {
			t.Fatal(err)
		}
		out = append(out, a)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	return rule, out
}

// ── 시험 ──

// ladderFixture 는 planFixture(프로젝트 p · 계정 owner · alice(기기 m) · bob(기기 mb) · 계획기) 위에 서브 프로젝트 web 과 받는 계정 셋을
// 세운다. 모두 지금 띄웠다(24시간 창 안).
//   - alice: aw(web 에서 띄움) · ap(뿌리에서 띄움) - 둘 다 관측된다.
//   - bob: bw(web 에서 띄움 - 이미 닫아 fd agent 목록에 없다) · bp(뿌리에서 띄움 - 관측된다). web 갈래의 받는 계정이지만 거기 살아 있는
//     세션은 없다 - 그의 첫 칸은 ③ 이다.
//   - carol: cp(뿌리에서 띄움) - 그 기기에 fd agent 가 없어 관측이 없다(받는 계정인데 후보 없음 - 칸 0).
//
// 받는 곳 표(session_inbox)는 원장에 없다.
type ladderFixture struct {
	*planFixture
	aw, ap, bw, bp, cp string
}

func newLadderFixture(t *testing.T) *ladderFixture {
	t.Helper()
	f := &ladderFixture{planFixture: newPlanFixture(t)}
	at := f.clk.now()
	rawExec(t, f.st, `INSERT INTO project_subproject(project, name, paths, created_at, updated_at) VALUES ('p', 'web', '["web"]',
		'2026-01-01T00:00:00.000000Z', '2026-01-01T00:00:00.000000Z')`)
	bindDevice(t, f.st, "carol", "mc", "th-c")
	f.aw = launchCoord(t, f.st, "p", "m", "cc-aw", strp("web"), at)
	f.ap = launchCoord(t, f.st, "p", "m", "cc-ap", strp(""), at)
	f.bw = launchCoord(t, f.st, "p", "mb", "cc-bw", strp("web"), at)
	f.bp = launchCoord(t, f.st, "p", "mb", "cc-bp", strp(""), at)
	f.cp = launchCoord(t, f.st, "p", "mc", "cc-cp", strp(""), at)
	for id, n := range map[string]string{f.aw: "aw", f.ap: "ap", f.bw: "bw", f.bp: "bp", f.cp: "cp"} {
		f.names[id] = n
	}
	newAgentObs(f.s, "alice", "m", "th-a").put(t, map[string]*string{f.aw: strp("web"), f.ap: strp("")})
	newAgentObs(f.s, "bob", "mb", "th-b").put(t, map[string]*string{f.bp: strp("")})
	if n := countRows(t, f.st, `SELECT count(*) FROM information_schema.tables WHERE table_name = 'session_inbox'`); n != 0 {
		t.Errorf("session_inbox 표가 %d 개 있다 - 받는 세션은 기기 관측뿐이어야 한다(038)", n)
	}
	f.settle()
	return f
}

// notifyMark 는 지금까지 쓴 알림의 마지막 번호다(없으면 0).
func (f *ladderFixture) notifyMark(t *testing.T) int64 {
	t.Helper()
	return int64(countRows(t, f.st, `SELECT coalesce(max(id), 0) FROM notification`))
}

// lastNotificationOf 는 동작 what 뒤 새로 생긴 알림이다(before 는 그 앞의 notifyMark - 새 알림이 없으면 시험 실패).
func (f *ladderFixture) lastNotificationOf(t *testing.T, before int64, what string) int64 {
	t.Helper()
	n := f.notifyMark(t)
	if n <= before {
		t.Fatalf("%s 뒤 새 알림이 없다", what)
	}
	return n
}

// 세 화면이 낸 계정별 세션 = 같은 동작으로 계획기가 실제로 고른 시도의 세션:
//   - 카드 상세(cardRoute): 그 카드에 사람 댓글을 단 뒤 생긴 알림의 받는 줄 · 계정 · 1회차 시도. 만든 계정(x - bob, ③)과 쥔 계정(ca - alice 의
//     aw 가 쥐었다, ①) 둘 다.
//   - 진행 화면 · 칸반 갈래 머리(프로젝트 몫 · 서브 프로젝트 web): 그 갈래에 세션 없는 새 ask 카드(사람이 맡긴 일)를 넣은 뒤 생긴 알림. 받는
//     계정마다 첫 칸이 따로다 - alice 의 ② 가 bob 의 ③ 을 가리지 않고, 후보 없는 carol 은 칸 0 이며 계획기도 그에게 시도를 안 만든다.
//   - 카드 재료가 있는 ask(alice 의 ap 가 띄운 카드)에서 alice 의 ① 이 bob 의 ③ 을 가리지 않는다 - 줄을 짓는 함수(coordLine)와 계획기가 같다.
//
// 기대는 값으로도 박는다 - 화면과 계획기가 같은 읽기를 지나므로 둘이 함께 비면(관측을 버리면) 같음만으로는 못 잡는다.
func TestScreenLaddersAreThePlannersAttempts(t *testing.T) {
	f := newLadderFixture(t)
	alice, bob := ledger(asAccount("alice", auth.RoleMember)), ledger(asAccount("bob", auth.RoleMember))
	owner := ledger(asAccount("owner", auth.RoleAdmin))

	// (a) 카드 상세 ↔ 댓글 알림.
	if err := f.st.AddItem(ctx(), model.Item{Project: "p", ID: "ca", Title: "웹", Body: "b", Paths: []string{"web/a.go"},
		CreatedAt: time.Now()}); err != nil {
		t.Fatal(err)
	}
	if _, err := f.s.Pick(aliceDevice(), PickInput{Project: "p", SessionID: f.aw, ItemID: "ca"}); err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct {
		item string
		by   context.Context
		rule string
		want map[string]string
	}{
		{"x", alice, judge.RuleCreator, map[string]string{"bob": "3 project  [bp]"}},
		{"ca", bob, judge.RuleClaimer, map[string]string{"alice": "1 card  [aw]"}},
	} {
		v, err := f.s.KanbanItem(ctx(), "p", c.item)
		if err != nil || v.Route == nil {
			t.Fatalf("%s 상세 = %+v, %v · 실패 %v", c.item, v.Route, err, v.Failures)
		}
		if got := lineRungs(f.names, v.Route); v.Route.Rule != c.rule || !maps.Equal(got, c.want) {
			t.Errorf("%s 의 알림이 갈 칸 = %s %v, want %s %v", c.item, v.Route.Rule, got, c.rule, c.want)
		}
		for a, want := range lineRungs(f.names, v.Route) {
			if got := plannerRung(t, f.s, f.names, "p", c.item, a); got != want {
				t.Errorf("%s · %s: 상세 %q ≠ 계획 사다리 %q", c.item, a, want, got)
			}
		}
		before := f.notifyMark(t)
		if _, err := actResult(f.s.HumanAct(c.by, commentAct(c.item, "봐 줘", f.seen(t, c.item)))); err != nil {
			t.Fatal(err)
		}
		n := f.lastNotificationOf(t, before, c.item+" 댓글")
		f.settle()
		if rule, accts := f.targets(t, n); rule != v.Route.Rule || !slices.Equal(accts, lineAccounts(v.Route)) {
			t.Errorf("%s 댓글 알림의 받는 줄 = %s %v, 상세 = %s %v", c.item, rule, accts, v.Route.Rule, lineAccounts(v.Route))
		}
		if got, want := f.tried(t, n), lineTried(f.names, v.Route); !maps.Equal(got, want) {
			t.Errorf("%s 댓글 알림의 시도 %v ≠ 상세가 보인 칸 %v", c.item, got, want)
		}
	}

	// (b) 진행 화면 · 칸반 갈래 머리 ↔ 그 갈래의 새 ask 카드 알림.
	pv, err := f.s.Progress(ctx(), "p")
	if err != nil || pv.Coordinator == nil {
		t.Fatalf("진행 화면 조정 세션 줄 = %+v, %v · 실패 %v", pv.Coordinator, err, pv.Failures)
	}
	kv, err := f.s.Kanban(ctx(), "p", 30)
	if err != nil {
		t.Fatal(err)
	}
	b := kv.Branches
	if b == nil || b.ProjectCoordinator == nil || len(b.Branches) != 1 || b.Branches[0].Name != "web" || b.Branches[0].Coordinator == nil {
		t.Fatalf("칸반 갈래 머리 = %+v · 실패 %v", b, kv.Failures)
	}
	share, web := b.Coordinators[*b.ProjectCoordinator], b.Coordinators[*b.Branches[0].Coordinator]
	wantShare := map[string]string{"alice": "3 project  [ap]", "bob": "3 project  [bp]", "carol": "0   []"}
	wantWeb := map[string]string{"alice": "2 subproject web [aw]", "bob": "3 project  [bp]"}
	for _, c := range []struct {
		what string
		line *ProgressCoordinator
		rule string
		want map[string]string
	}{
		{"진행 화면", pv.Coordinator, judge.RuleCoordinators, wantShare},
		{"칸반 프로젝트 몫", share, judge.RuleCoordinators, wantShare},
		{"칸반 web 갈래", web, judge.RuleCoordinatorsSub, wantWeb},
	} {
		if got := lineRungs(f.names, c.line); c.line.Rule != c.rule || c.line.Degraded || !maps.Equal(got, c.want) {
			t.Errorf("%s 줄 = %s(degraded %v) %v, want %s %v - 받는 계정마다 첫 칸이 따로여야 한다", c.what, c.line.Rule, c.line.Degraded, got,
				c.rule, c.want)
		}
	}
	for _, c := range []struct {
		item  string
		paths []string
		line  *ProgressCoordinator
	}{
		{"ask-share", []string{"x.go"}, share},
		{"ask-web", []string{"web/x.go"}, web},
	} {
		before := f.notifyMark(t)
		if _, err := f.s.AddAsk(owner, AddItemInput{Project: "p", ID: c.item, Title: "맡긴 일", Body: "해 줘", Paths: c.paths,
			Labels: []string{judge.StatusHumanAsk}}, txIdem("K-"+c.item)); err != nil {
			t.Fatal(err)
		}
		n := f.lastNotificationOf(t, before, c.item)
		for a, want := range lineRungs(f.names, c.line) {
			if got := plannerRung(t, f.s, f.names, "p", c.item, a); got != want {
				t.Errorf("%s · %s: 갈래 줄 %q ≠ 그 갈래 카드의 계획 사다리 %q", c.item, a, want, got)
			}
		}
		f.settle()
		if rule, accts := f.targets(t, n); rule != c.line.Rule || !slices.Equal(accts, lineAccounts(c.line)) {
			t.Errorf("%s 알림의 받는 줄 = %s %v, 갈래 줄 = %s %v", c.item, rule, accts, c.line.Rule, lineAccounts(c.line))
		}
		if got, want := f.tried(t, n), lineTried(f.names, c.line); !maps.Equal(got, want) {
			t.Errorf("%s 알림의 시도 %v ≠ 갈래 줄이 보인 칸 %v(칸 0 인 계정은 시도가 없다)", c.item, got, want)
		}
	}

	// (c) 받는 계정 둘의 카드 재료: alice 의 ap 가 띄운(status:running) ask 카드 - alice 는 ①, bob 은 ③ 이다.
	before := f.notifyMark(t)
	if _, err := f.s.AddAsk(owner, AddItemInput{Project: "p", ID: "ask-disp", Title: "맡긴 일", Body: "해 줘", Paths: []string{"y.go"},
		Labels: []string{judge.StatusHumanAsk}}, txIdem("K-disp")); err != nil {
		t.Fatal(err)
	}
	n := f.lastNotificationOf(t, before, "ask-disp")
	if _, err := f.s.SetLabels(aliceDevice(), LabelInput{Project: "p", SessionID: f.ap, ItemID: "ask-disp",
		Add: []string{judge.StatusRunning}}); err != nil {
		t.Fatal(err)
	}
	f.settle()
	rule, accts := f.targets(t, n)
	var line *ProgressCoordinator
	err = f.st.ReadTx(ctx(), func(r store.Reader) error {
		card, keys, err := cardSessionsIn(ctx(), r, "p", "ask-disp")
		if err != nil {
			return err
		}
		base, per, err := f.s.accountLadders(ctx(), r, "p", card, keys, accts, f.clk.now())
		if err != nil {
			return err
		}
		line = coordLine(rule, accts, base.In.BranchesKnown, per, nil)
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if got, want := lineRungs(f.names, line), map[string]string{"alice": "1 card  [ap]", "bob": "3 project  [bp]", "carol": "0   []"}; rule !=
		judge.RuleCoordinators || !maps.Equal(got, want) {
		t.Errorf("띄운 ask 카드의 줄 = %s %v, want coordinators %v - 한 계정의 ① 이 다른 계정의 ③ 을 가리면 안 된다", rule, got, want)
	}
	if got, want := f.tried(t, n), lineTried(f.names, line); !maps.Equal(got, want) {
		t.Errorf("띄운 ask 카드의 시도 %v ≠ 줄 %v", got, want)
	}
}

// 갈래 재료 질의가 진짜로 실패해도(PG - 표가 없다, 42P01) 계획기의 쓰기 트랜잭션은 산다: 그 실패는 저장점(store.ContainRead) 안에 갇혀
// 사다리가 ① · ⑤ 만 내고(degraded), 같은 트랜잭션의 시도 쓰기(PlanAttempts)가 커밋된다 - 카드 상세가 degraded 로 보인 ① 의 세션에 시도가
// 간다. 저장점이 없으면 갈래 질의의 실패가 트랜잭션을 버려(25P02) 화면에 보인 칸의 시도가 0 이다.
func TestPlannerAttemptSurvivesBranchReadFailure(t *testing.T) {
	f := newLadderFixture(t)
	if err := f.st.AddItem(ctx(), model.Item{Project: "p", ID: "ca", Title: "웹", Body: "b", Paths: []string{"web/a.go"},
		CreatedAt: time.Now()}); err != nil {
		t.Fatal(err)
	}
	if _, err := f.s.Pick(aliceDevice(), PickInput{Project: "p", SessionID: f.aw, ItemID: "ca"}); err != nil {
		t.Fatal(err)
	}
	rawExec(t, f.st, `ALTER TABLE project_subproject RENAME TO project_subproject_gone`)
	t.Cleanup(func() { rawExec(t, f.st, `ALTER TABLE project_subproject_gone RENAME TO project_subproject`) })

	v, err := f.s.KanbanItem(ctx(), "p", "ca")
	if err != nil || v.Route == nil {
		t.Fatalf("ca 상세 = %+v, %v · 실패 %v", v.Route, err, v.Failures)
	}
	want := map[string]string{"alice": "1 card  [aw]"}
	if got := lineRungs(f.names, v.Route); !v.Route.Degraded || v.Route.Rule != judge.RuleClaimer || !maps.Equal(got, want) {
		t.Fatalf("갈래 재료를 못 읽은 상세 = %s(degraded %v) %v, want claimer(degraded) %v", v.Route.Rule, v.Route.Degraded, got, want)
	}
	before := f.notifyMark(t)
	if _, err := actResult(f.s.HumanAct(ledger(asAccount("bob", auth.RoleMember)), commentAct("ca", "봐 줘", f.seen(t, "ca")))); err != nil {
		t.Fatal(err)
	}
	n := f.lastNotificationOf(t, before, "ca 댓글")
	f.settle()
	if got, want := f.tried(t, n), lineTried(f.names, v.Route); !maps.Equal(got, want) {
		t.Errorf("갈래 재료 실패 뒤 시도 %v ≠ 상세가 보인 칸 %v - 갈래 질의의 실패가 계획기 트랜잭션을 버렸다", got, want)
	}
}

// 멤버 프로젝트의 갈래 재료는 읽는데 루트의 것만 못 읽으면(루트의 정의 행이 깨졌다) 칸반 web 갈래 줄의 받는 계정은 실제 새 ask 알림의
// 받는 계정(notification_target)과 같다: 쓰기(askMaterial)는 이 프로젝트의 갈래 재료만으로 서브 프로젝트 줄을 고르므로, 화면도 루트 재료와
// 따로 그 몫을 안다 - 루트를 못 읽었다고 프로젝트 줄(모든 띄운 계정)로 접지 않는다. 사다리는 루트 재료가 없어 갈래를 모른다(degraded).
func TestBranchAskRecipientsSurviveAnUnreadRoot(t *testing.T) {
	f := newLadderFixture(t)
	if err := f.st.UpsertProject(ctx(), model.Project{ID: "r", Path: "/nope/r", DefaultBranch: "main"}); err != nil {
		t.Fatal(err)
	}
	at := "'2026-01-01T00:00:00.000000Z'"
	rawExec(t, f.st, `INSERT INTO project_member(root_project, member_project, path, declared_at) VALUES ('r', 'p', 'p', `+at+`)`,
		`INSERT INTO project_subproject(project, name, paths, created_at, updated_at) VALUES ('r', 'bad', '{', `+at+`, `+at+`)`)

	kv, err := f.s.Kanban(ctx(), "p", 30)
	if err != nil {
		t.Fatal(err)
	}
	b := kv.Branches
	var web *ProgressCoordinator
	if b != nil {
		for _, br := range b.Branches {
			if br.Kind == judge.BranchSubproject && br.Name == "web" && br.Coordinator != nil {
				web = b.Coordinators[*br.Coordinator]
			}
		}
	}
	if web == nil {
		t.Fatalf("칸반 web 갈래 줄이 없다: %+v · 실패 %v", b, kv.Failures)
	}
	if web.Rule != judge.RuleCoordinatorsSub || !slices.Equal(lineAccounts(web), []string{"alice", "bob"}) || !web.Degraded {
		t.Errorf("루트만 못 읽은 web 갈래 줄 = %s %v(degraded %v), want coordinators_sub [alice bob](degraded) - 받는 계정은 이 프로젝트의 갈래 "+
			"재료로 정한다", web.Rule, lineAccounts(web), web.Degraded)
	}
	before := f.notifyMark(t)
	if _, err := f.s.AddAsk(ledger(asAccount("owner", auth.RoleAdmin)), AddItemInput{Project: "p", ID: "ask-web", Title: "맡긴 일", Body: "해 줘",
		Paths: []string{"web/x.go"}, Labels: []string{judge.StatusHumanAsk}}, txIdem("K-root")); err != nil {
		t.Fatal(err)
	}
	n := f.lastNotificationOf(t, before, "ask-web")
	if rule, accts := f.targets(t, n); rule != web.Rule || !slices.Equal(accts, lineAccounts(web)) {
		t.Errorf("web 갈래 새 ask 알림의 받는 줄 = %s %v, 화면의 web 갈래 줄 = %s %v - 둘이 같아야 한다", rule, accts, web.Rule, lineAccounts(web))
	}
}

// 세 화면은 셋을 가른다: 받는 계정 없음(줄은 있고 rule 빈 글 · accounts 빈 배열 - 띄움 기록 없는 프로젝트), 계정은 있으나 후보 없음(그 계정
// rung 0 · sessions 빈 배열 - 띄웠지만 기기 관측이 없다), 조회 실패(줄 null + 실패 한 줄 - 받는 계정 후보가 상한 store.DoorbellCandidateMax 를
// 넘었다). 진행 화면의 프로젝트 몫 · 칸반 갈래 머리(표 · 자리 모두) · 카드 상세 셋 다다. 받는 계정 없는 프로젝트의 새 ask 는 만든 사람에게
// 간다(rule creator - 화면은 그 줄을 안 그린다).
func TestScreenLadderNoneWaitingFailedAreApart(t *testing.T) {
	now := time.Now().UTC().Truncate(time.Second)
	s, st := newSvcWithClock(t, func() time.Time { return now })
	at := "'2026-01-01T00:00:00.000000Z'"
	for _, p := range []string{"none", "wait", "fail"} {
		if err := st.UpsertProject(ctx(), model.Project{ID: p, Path: "/nope/" + p, DefaultBranch: "main"}); err != nil {
			t.Fatal(err)
		}
		rawExec(t, st, `INSERT INTO project_subproject(project, name, paths, created_at, updated_at) VALUES ('`+p+`', 'docs', '["docs"]', `+at+`, `+at+`)`)
	}
	bindDevice(t, st, "erin", "me", "th-e")
	launchCoord(t, st, "wait", "me", "cc-wait", strp(""), now) // 띄웠지만 fd agent 가 관측을 안 맡겼다
	observeRoot(t, s, st, "dave", "fail", store.DoorbellCandidateMax+1, now)
	rawExec(t, st, `INSERT INTO account(id, login, display_name, role, created_at) VALUES ('owner', 'owner', 'owner', 'admin', `+at+`)`)
	for p, creator := range map[string]string{"none": "", "wait": "erin", "fail": "dave"} {
		if err := st.AddItem(ctx(), model.Item{Project: p, ID: "c", Title: "t", Body: "b", CreatedAt: now}); err != nil {
			t.Fatal(err)
		}
		if creator != "" {
			rawExec(t, st, `UPDATE item SET created_by = '`+creator+`' WHERE project = '`+p+`' AND id = 'c'`)
		}
	}

	type screens struct {
		progress, share, branch, route *ProgressCoordinator
		failures                       []string
	}
	read := func(p string) screens {
		t.Helper()
		var out screens
		pv, err := s.Progress(ctx(), p)
		if err != nil {
			t.Fatal(err)
		}
		kv, err := s.Kanban(ctx(), p, 30)
		if err != nil {
			t.Fatal(err)
		}
		iv, err := s.KanbanItem(ctx(), p, "c")
		if err != nil {
			t.Fatal(err)
		}
		out.progress, out.route = pv.Coordinator, iv.Route
		if b := kv.Branches; b != nil && len(b.Branches) == 1 {
			if b.ProjectCoordinator != nil {
				out.share = b.Coordinators[*b.ProjectCoordinator]
			}
			if b.Branches[0].Coordinator != nil {
				out.branch = b.Coordinators[*b.Branches[0].Coordinator]
			}
			if (b.Coordinators == nil) != (b.ProjectCoordinator == nil) || (b.Coordinators == nil) != (b.Branches[0].Coordinator == nil) {
				t.Errorf("%s 칸반 갈래 머리 = 표 %v · 몫 자리 %v · 갈래 자리 %v - 셋이 함께 null 이거나 함께 있어야 한다", p,
					b.Coordinators, b.ProjectCoordinator, b.Branches[0].Coordinator)
			}
		} else {
			t.Fatalf("%s 칸반 갈래 머리 = %+v · 실패 %v", p, kv.Branches, kv.Failures)
		}
		for _, f := range append(append(pv.Failures, kv.Failures...), iv.Failures...) {
			if f.Axis == axisCoordinator || f.Axis == axisRoute {
				out.failures = append(out.failures, f.Axis)
			}
		}
		return out
	}

	// 받는 계정 없음: 줄은 있다 - rule 빈 글 · accounts 빈 배열(직렬화 []).
	none := read("none")
	for what, c := range map[string]*ProgressCoordinator{"진행": none.progress, "칸반 몫": none.share, "칸반 갈래": none.branch, "상세": none.route} {
		raw, _ := json.Marshal(c)
		if c == nil || c.Rule != "" || c.Accounts == nil || len(c.Accounts) != 0 || !strings.Contains(string(raw), `"accounts":[]`) {
			t.Errorf("받는 계정 없음의 %s 줄 = %s - rule 빈 글 · accounts [] 여야 한다", what, raw)
		}
	}
	if len(none.failures) != 0 {
		t.Errorf("받는 계정 없음의 실패 줄 = %v - 없어야 한다", none.failures)
	}
	if _, err := s.AddAsk(ledger(asAccount("owner", auth.RoleAdmin)), AddItemInput{Project: "none", ID: "ask", Title: "맡긴 일", Body: "해 줘",
		Labels: []string{judge.StatusHumanAsk}}, txIdem("K-none")); err != nil {
		t.Fatal(err)
	}
	if got := countRows(t, st, `SELECT count(*) FROM notification n JOIN notification_target g ON g.notification_id = n.id
		WHERE n.project = 'none' AND n.item_id = 'ask' AND n.rule = 'creator' AND g.account_id = 'owner'`); got != 1 {
		t.Errorf("받는 계정 없는 프로젝트의 새 ask 알림(만든 사람에게) = %d, want 1", got)
	}

	// 계정은 있으나 후보 없음: 그 계정 rung 0 · sessions [](전달 대기).
	wait := read("wait")
	for what, c := range map[string]*ProgressCoordinator{"진행": wait.progress, "칸반 몫": wait.share, "칸반 갈래": wait.branch, "상세": wait.route} {
		raw, _ := json.Marshal(c)
		if c == nil || len(c.Accounts) != 1 || c.Accounts[0].AccountID != "erin" || c.Accounts[0].Rung != 0 || c.Accounts[0].Sessions == nil ||
			!strings.Contains(string(raw), `"rung":0`) || !strings.Contains(string(raw), `"sessions":[]`) {
			t.Errorf("후보 없음의 %s 줄 = %s - erin 한 줄 rung 0 · sessions [] 여야 한다", what, raw)
		}
	}
	if len(wait.failures) != 0 {
		t.Errorf("후보 없음의 실패 줄 = %v - 없어야 한다", wait.failures)
	}

	// 조회 실패: 줄 null + 실패 한 줄(진행 · 칸반 coordinator, 상세 route).
	fail := read("fail")
	if fail.progress != nil || fail.share != nil || fail.branch != nil || fail.route != nil {
		t.Errorf("조회 실패의 줄 = 진행 %+v · 칸반 몫 %+v · 갈래 %+v · 상세 %+v - 모두 null 이어야 한다", fail.progress, fail.share, fail.branch,
			fail.route)
	}
	if want := []string{axisCoordinator, axisCoordinator, axisRoute}; !slices.Equal(fail.failures, want) {
		t.Errorf("조회 실패의 실패 줄 = %v, want %v(화면마다 한 줄)", fail.failures, want)
	}
}
