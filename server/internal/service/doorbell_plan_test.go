package service

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/kweiza/flightdeck/internal/auth"
	"github.com/kweiza/flightdeck/internal/judge"
	"github.com/kweiza/flightdeck/internal/model"
	"github.com/kweiza/flightdeck/internal/store"
)

// 원장 초인종 계획기(doorbell_plan.go)와 기기 API(devices.go)를 실제 원장(PG)과 실제 서비스 길로 잰다. 시계는 주입하고(planClock), 계획기는
// 동기 단계(signaled · dueNow · sweep)로 돌린다 - Run 의 고루틴은 신호 유실 시험 하나만 띄운다.
//
// 받는 계정은 bob 이다: 기기 mb(토큰 지문 th-b) 위 세션 둘 - sb1(카드 d 를 만든 세션, 사다리 ①) · sb2(프로젝트 몫, ⑤). alice 는 동작하는 쪽이다.

// planClock 은 손으로 미는 서버 시계다.
type planClock struct {
	mu sync.Mutex
	t  time.Time
}

func (c *planClock) now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.t
}

func (c *planClock) add(d time.Duration) {
	c.mu.Lock()
	c.t = c.t.Add(d)
	c.mu.Unlock()
}

const (
	planAgent = "a0a0a0a0a0a0a0a0a0a0a0a0a0a0a0a0"
	planRun1  = "b1b1b1b1b1b1b1b1b1b1b1b1b1b1b1b1"
	planRun2  = "b2b2b2b2b2b2b2b2b2b2b2b2b2b2b2b2"
	planReg   = "0123456789abcdef"
)

type planFixture struct {
	humanFixture
	clk      *planClock
	p        *Planner
	sb1, sb2 string
	names    map[string]string // 세션 id → 시험 이름

	mu    sync.Mutex
	plans [][]string // 커밋 신호마다 계획 계정
	wakes []string   // 커밋 신호의 WakePlan 기기(쌓임)
}

func newPlanFixture(t *testing.T, opts ...PlannerOption) *planFixture {
	t.Helper()
	clk := &planClock{t: time.Now().UTC().Truncate(time.Second)}
	f := &planFixture{humanFixture: newHumanFixture(t, true, WithClock(clk.now)), clk: clk}
	addActItem(t, f.humanFixture, "d")
	addActItem(t, f.humanFixture, "d2")
	// 계획 기계 시험의 두 카드는 이 판 앞에 물은 차례다(물은 세션 칸 없음 - 예전 사다리): 회차 · 칸 오르기 · 임대를 여러 칸 사다리에서 잰다.
	// 물은 세션 제한은 doorbell_asker_test 가 잰다.
	legacyTurn(t, f.st, "p", "d")
	legacyTurn(t, f.st, "p", "d2")
	if err := f.st.UpsertMachine(ctx(), model.Machine{ID: "mb", Hostname: "hb"}); err != nil {
		t.Fatal(err)
	}
	rawExec(t, f.st, `UPDATE machine SET account_id = 'bob', token_hash = 'th-b' WHERE id = 'mb'`,
		`UPDATE item SET created_by = 'bob' WHERE project = 'p' AND id IN ('d', 'd2', 'x')`)
	f.sb1, f.sb2 = f.open(t, "mb", "p", "ccb1"), f.open(t, "mb", "p", "ccb2")
	f.names = map[string]string{f.sb1: "sb1", f.sb2: "sb2", f.sess: "alice"}
	rawExec(t, f.st, `UPDATE item SET created_session = '`+f.sb1+`' WHERE project = 'p' AND id = 'd'`)
	f.p = NewPlanner(f.s, opts...)
	f.st.OnCommit(f.p.OnCommit)
	f.st.OnCommit(func(sig store.CommitSignal) int {
		f.mu.Lock()
		f.plans = append(f.plans, sig.Plan)
		f.wakes = append(f.wakes, sig.WakePlan...)
		f.mu.Unlock()
		return 0
	})
	return f
}

func (f *planFixture) open(t *testing.T, machine, project, cc string) string {
	t.Helper()
	sess, _, err := f.st.OpenSession(ctx(), project, machine, "/w/"+cc, cc, cc, time.Time{})
	if err != nil {
		t.Fatal(err)
	}
	return sess.ID
}

func bobDevice() context.Context {
	return auth.WithPrincipal(context.Background(), auth.Principal{Kind: auth.KindDevice, AccountID: "bob", Role: auth.RoleMember,
		MachineID: "mb", DeviceToken: "th-b"})
}

func ledger(c context.Context) context.Context { return model.WithRing(c, model.RingLedger) }

// put 은 bob 기기의 세션 목록 PUT 이다. gen 0 이면 차지(prev 가 앞 세대)다. obs 는 세션 id → 관측 번호.
func (f *planFixture) put(t *testing.T, run string, gen, prev, seq int64, obs map[string]int64) model.DeviceSessionsResult {
	t.Helper()
	req := model.DeviceSessionsPut{Agent: planAgent, Run: run, Gen: gen, Seq: seq, Sessions: []model.DeviceSessionObs{}}
	if gen == 0 {
		req.PrevGen = &prev
	}
	ids := make([]string, 0, len(obs))
	for id := range obs {
		ids = append(ids, id)
	}
	slices.Sort(ids)
	for _, id := range ids {
		req.Sessions = append(req.Sessions, model.DeviceSessionObs{ID: id, Reg: planReg, Obs: obs[id]})
	}
	out, err := f.s.PutDeviceSessions(ledger(bobDevice()), req)
	if err != nil {
		t.Fatalf("세션 목록 PUT: %v", err)
	}
	return out
}

// report 는 bob 기기의 시도 결과 보고 하나다. 항목마다 원장 행의 논리 키(알림 난 때 · 회차 · 세션)를 싣는다 - 기기가 GET attempts 가 준
// 값을 되싣는 것과 같다.
func (f *planFixture) report(t *testing.T, n int64, gen int64, items ...model.AttemptReportItem) []string {
	t.Helper()
	for i := range items {
		it := &items[i]
		if err := f.st.DB().QueryRow(`SELECT n.created_at, a.round, a.session_id FROM notification_attempt a
			JOIN notification n ON n.id = a.notification_id WHERE a.id = $1`, it.ID).Scan(&it.CreatedAt, &it.Round, &it.Session); err != nil {
			t.Fatalf("시도 %d 의 논리 키: %v", it.ID, err)
		}
	}
	out, err := f.s.ReportAttempts(ledger(bobDevice()), n, model.AttemptReport{Agent: planAgent, Gen: gen, Attempts: items})
	if err != nil {
		t.Fatalf("보고: %v", err)
	}
	var rs []string
	for _, r := range out.Results {
		rs = append(rs, r.Result)
	}
	return rs
}

// attempts 는 알림 n 의 시도마다 「회차/칸/세션/임대/끝값/까닭」 이다(id 순).
func (f *planFixture) attempts(t *testing.T, n int64) []string {
	t.Helper()
	rows, err := f.st.DB().Query(`SELECT round, rung, session_id, lease, coalesce(outcome, ''), coalesce(why, '')
		FROM notification_attempt WHERE notification_id = $1 ORDER BY id`, n)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	out := []string{}
	for rows.Next() {
		var round, rung int
		var sess, outcome, why string
		var lease int64
		if err := rows.Scan(&round, &rung, &sess, &lease, &outcome, &why); err != nil {
			t.Fatal(err)
		}
		name := f.names[sess]
		if name == "" {
			name = sess
		}
		out = append(out, fmt.Sprintf("%d/%d/%s/%d/%s/%s", round, rung, name, lease, outcome, why))
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	return out
}

// attemptID 는 알림 n 에서 세션 sess 의 회차 round 시도 id · 임대 · 붙든 세대다.
func (f *planFixture) attemptID(t *testing.T, n int64, round int, sess string) (id, lease, gen int64) {
	t.Helper()
	if err := f.st.DB().QueryRow(`SELECT id, lease, holder_gen FROM notification_attempt WHERE notification_id = $1 AND round = $2
		AND session_id = $3`, n, round, sess).Scan(&id, &lease, &gen); err != nil {
		t.Fatalf("시도(알림 %d 회차 %d 세션 %s): %v", n, round, f.names[sess], err)
	}
	return id, lease, gen
}

func (f *planFixture) lastNotification(t *testing.T) int64 {
	t.Helper()
	var n int64
	if err := f.st.DB().QueryRow(`SELECT max(id) FROM notification`).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

func (f *planFixture) settle() {
	f.p.signaled(ctx())
	f.p.dueNow(ctx())
}

// 실제 서비스 길을 처음부터 끝까지: 입구 표지 · 첫 회차 · 실패 → 다음 칸 · 기한 → 새 관측일 때만 같은 id 재임대 · 늦은 옛 세대 stale ·
// 점유 바뀜 superseded → 다시 잰 세션에 재임대 · 전달 15분 뒤 2회차.
func TestPlannerFlow(t *testing.T) {
	f := newPlanFixture(t)
	if got := f.put(t, planRun1, 0, 0, 1, map[string]int64{f.sb1: 1, f.sb2: 1}); got.Gen != 1 || got.Accepted != 2 {
		t.Fatalf("차지 = %+v", got)
	}
	f.settle()

	// 서버 보드 동작(/ui/act - 원장 표지) → 1회차: 카드를 만든 세션(①) 하나에 시도.
	alice := asAccount("alice", auth.RoleMember)
	if _, err := actResult(f.s.HumanAct(ledger(alice), choose("d", "A", f.seen(t, "d")))); err != nil {
		t.Fatal(err)
	}
	n1 := f.lastNotification(t)
	f.settle()
	if got, want := f.attempts(t, n1), []string{"1/1/sb1/1//"}; !slices.Equal(got, want) {
		t.Fatalf("/ui/act 뒤 시도 %v, want %v", got, want)
	}
	f.mu.Lock()
	woke := slices.Contains(f.wakes, "mb")
	f.mu.Unlock()
	if !woke {
		t.Fatal("새 planned 의 기기를 커밋 뒤에 안 깨웠다(CommitSignal.WakePlan)")
	}

	// 표지 없는 REST /act → 밖 발송: 신호 · 훑기 어디서도 시도 0.
	if _, err := actResult(f.s.HumanAct(alice, choose("d2", "A", f.seen(t, "d2")))); err != nil {
		t.Fatal(err)
	}
	n2 := f.lastNotification(t)
	f.settle()
	f.p.sweep(ctx())
	if got := f.attempts(t, n2); len(got) != 0 {
		t.Fatalf("표지 없는 REST 의 시도 %v", got)
	}

	// 새 CLI 의 세션 없는 add · assign · 마지막 자식의 닫을 차례(표지 있음) → 각각 bob 의 프로젝트 몫(⑤)에 시도.
	if _, err := f.s.AddAsk(ledger(bobDevice()), AddItemInput{Project: "p", ID: "ask-1", Title: "맡긴 일", Body: "해 줘",
		Labels: []string{judge.StatusHumanAsk}}, txIdem("K1")); err != nil {
		t.Fatal(err)
	}
	nAdd := f.lastNotification(t)
	if _, err := f.s.Assign(ledger(asAccount("owner", auth.RoleAdmin)), AssignInput{Project: "p", ItemID: "x", Login: "alice",
		Idem: txIdem("A1")}); err != nil {
		t.Fatal(err)
	}
	nAssign := f.lastNotification(t)
	if err := f.st.AddItem(ctx(), model.Item{Project: "p", ID: "kid", Title: "자식", Body: "b", CreatedAt: time.Now()}); err != nil {
		t.Fatal(err)
	}
	rawExec(t, f.st, `UPDATE item SET parent_id = 'x' WHERE project = 'p' AND id = 'kid'`)
	if _, err := f.s.Pick(aliceDevice(), PickInput{Project: "p", SessionID: f.sess, ItemID: "kid"}); err != nil {
		t.Fatal(err)
	}
	if _, err := f.s.Finish(ledger(aliceDevice()), FinishInput{Project: "p", SessionID: f.sess, ItemID: "kid", Outcome: model.ItemDone,
		Title: "끝", Body: "끝냈다"}); err != nil {
		t.Fatal(err)
	}
	nTurn := f.lastNotification(t)
	f.settle()
	for what, n := range map[string]int64{"세션 없는 add": nAdd, "assign": nAssign, "닫을 차례": nTurn} {
		if got, want := f.attempts(t, n), []string{"1/5/sb1/1//", "1/5/sb2/1//"}; !slices.Equal(got, want) {
			t.Errorf("%s(알림 %d) 시도 %v, want %v", what, n, got, want)
		}
	}

	// ① 이 failed → 같은 회차의 다음 칸(⑤ 에서 아직 안 울린 sb2).
	a1, _, _ := f.attemptID(t, n1, 1, f.sb1)
	if got := f.report(t, n1, 1, model.AttemptReportItem{ID: a1, Gen: 1, Lease: 1, Outcome: model.OutcomeFailed,
		Why: model.WhyDeadNoSocket}); !slices.Equal(got, []string{model.ReportSettled}) {
		t.Fatalf("failed 보고 %v", got)
	}
	f.settle()
	if got, want := f.attempts(t, n1), []string{"1/1/sb1/1/failed/dead_no_socket", "1/5/sb2/1//"}; !slices.Equal(got, want) {
		t.Fatalf("failed 뒤 %v, want %v", got, want)
	}

	// 기한(90초) → expired(lease). 새 관측이 없으면 재임대하지 않는다(전달 대기) - 새 관측(obs 오름)이 오면 같은 id 를 임대 2 로.
	a2, _, _ := f.attemptID(t, n1, 1, f.sb2)
	f.clk.add(91 * time.Second)
	f.settle()
	if got, want := f.attempts(t, n1), []string{"1/1/sb1/1/failed/dead_no_socket", "1/5/sb2/1/expired/lease"}; !slices.Equal(got, want) {
		t.Fatalf("기한 뒤 %v, want %v", got, want)
	}
	f.put(t, planRun1, 1, 0, 2, map[string]int64{f.sb1: 1, f.sb2: 2}) // sb1 은 캐시 재전송 - 관측이 안 오른다
	f.settle()
	if id, lease, _ := f.attemptID(t, n1, 1, f.sb2); id != a2 || lease != 2 {
		t.Fatalf("새 관측 뒤 재임대 = id %d 임대 %d, want id %d 임대 2 (%v)", id, lease, a2, f.attempts(t, n1))
	}
	if got := f.attempts(t, n1); len(got) != 2 {
		t.Fatalf("재임대는 새 행이 아니다: %v", got)
	}

	// 늦게 온 옛 임대(임대 1)의 보고 → stale, 행 불변.
	if got := f.report(t, n1, 1, model.AttemptReportItem{ID: a2, Gen: 1, Lease: 1, Outcome: model.OutcomeDelivered}); !slices.Equal(got,
		[]string{model.ReportStale}) {
		t.Fatalf("옛 임대 보고 %v", got)
	}
	if id, lease, _ := f.attemptID(t, n1, 1, f.sb2); id != a2 || lease != 2 {
		t.Fatalf("stale 보고가 행을 바꿨다: 임대 %d", lease)
	}

	// 점유 바뀜(같은 agent 의 뒤 실행이 차지 - 세대 2) → planned 는 superseded, 새 실행이 실제로 잰 세션에 같은 id 재임대(임대 3, 세대 2).
	// 재임대에는 임대 뒤의 관측이 필요하다 - 같은 순간의 차지는 「새 관측」이 아니다.
	f.clk.add(5 * time.Second)
	if got := f.put(t, planRun2, 0, 1, 1, map[string]int64{f.sb1: 1, f.sb2: 1}); got.Gen != 2 {
		t.Fatalf("뒤 실행 차지 = %+v", got)
	}
	if got := f.attempts(t, n1)[1]; got != "1/5/sb2/2/expired/superseded" {
		t.Fatalf("차지 뒤 sb2 시도 %q", got)
	}
	f.settle()
	id, lease, gen := f.attemptID(t, n1, 1, f.sb2)
	if id != a2 || lease != 3 || gen != 2 {
		t.Fatalf("superseded 뒤 재임대 = id %d 임대 %d 세대 %d (%v)", id, lease, gen, f.attempts(t, n1))
	}

	// 전달 → 회차 끝. 다음 회차는 전달 15분 뒤(때 더미) - 그 사이 관측을 이어 가면 그때 2회차가 ① 부터 새로.
	if got := f.report(t, n1, 2, model.AttemptReportItem{ID: a2, Gen: 2, Lease: 3, Outcome: model.OutcomeDelivered}); !slices.Equal(got,
		[]string{model.ReportSettled}) {
		t.Fatalf("delivered 보고 %v", got)
	}
	f.settle()
	f.clk.add(14 * time.Minute)
	f.put(t, planRun2, 2, 0, 2, map[string]int64{f.sb1: 2, f.sb2: 2})
	f.settle()
	if got := f.attempts(t, n1); len(got) != 2 {
		t.Fatalf("15분 전에 2회차를 열었다: %v", got)
	}
	f.clk.add(time.Minute)
	f.p.dueNow(ctx())
	if got, want := f.attempts(t, n1)[2:], []string{"2/1/sb1/1//"}; !slices.Equal(got, want) {
		t.Fatalf("15분 뒤 %v, want %v", f.attempts(t, n1), want)
	}
}

// 기기를 철회하면 그 기기에 걸린 planned 는 기한(90초)을 기다리지 않고 곧바로 끝난다: 철회 Tx 가 그 시도의 계정에 계획 신호를 싣고,
// 계획은 철회한 기기의 세션을 후보 경계 밖(살아 있지 않음)으로 보아 lapsed 로 끝낸다. 그 기기의 다른 세션도 경계 밖이라 새 시도는 없다.
func TestPlannerRevoke(t *testing.T) {
	f := newPlanFixture(t)
	f.put(t, planRun1, 0, 0, 1, map[string]int64{f.sb1: 1, f.sb2: 1})
	f.settle()
	if _, err := actResult(f.s.HumanAct(ledger(asAccount("alice", auth.RoleMember)), choose("d", "A", f.seen(t, "d")))); err != nil {
		t.Fatal(err)
	}
	n := f.lastNotification(t)
	f.settle()
	if got, want := f.attempts(t, n), []string{"1/1/sb1/1//"}; !slices.Equal(got, want) {
		t.Fatalf("철회 전 시도 %v, want %v", got, want)
	}
	owner := auth.Principal{Kind: auth.KindWeb, AccountID: "owner", Role: auth.RoleAdmin}
	if _, err := f.st.RevokeMachine(ctx(), "mb", owner, func(auth.Principal, string) error { return nil }, f.clk.now); err != nil {
		t.Fatal(err)
	}
	f.settle()
	if got, want := f.attempts(t, n), []string{"1/1/sb1/1/expired/lapsed"}; !slices.Equal(got, want) {
		t.Fatalf("철회 뒤 시도 %v, want %v(기한 전에 곧바로 끝난다)", got, want)
	}
}

// 같은 목록의 새 관측(obs 오름)은 계획 신호를 내고, 캐시 재전송(같은 obs · 다음 seq)은 안 낸다.
func TestPlannerObsWakes(t *testing.T) {
	f := newPlanFixture(t)
	f.put(t, planRun1, 0, 0, 1, map[string]int64{f.sb1: 1})
	signals := func() [][]string {
		f.mu.Lock()
		defer f.mu.Unlock()
		out := f.plans
		f.plans = nil
		return out
	}
	signals()
	f.put(t, planRun1, 1, 0, 2, map[string]int64{f.sb1: 2})
	if got := signals(); len(got) != 1 || !slices.Equal(got[0], []string{"bob"}) {
		t.Fatalf("새 관측의 계획 신호 %v", got)
	}
	f.put(t, planRun1, 1, 0, 3, map[string]int64{f.sb1: 2})
	for _, accounts := range signals() {
		if len(accounts) > 0 {
			t.Fatalf("캐시 재전송이 계획 신호를 냈다: %v", accounts)
		}
	}
	f.p.mu.Lock()
	pending := len(f.p.accounts)
	f.p.mu.Unlock()
	if pending != 1 {
		t.Fatalf("계획기에 쌓인 계정 %d(새 관측 PUT 의 bob 하나)", pending)
	}
}

// 계획 신호를 잃어도(끼움) 주기 훑기가 거둔다 - Run 의 훑기 시계를 줄여 고루틴 그대로 잰다.
func TestPlannerSignalLost(t *testing.T) {
	f := newPlanFixture(t, withPlanSignalDrop(func() bool { return true }))
	f.put(t, planRun1, 0, 0, 1, map[string]int64{f.sb1: 1})
	if _, err := actResult(f.s.HumanAct(ledger(asAccount("alice", auth.RoleMember)), choose("d", "A", f.seen(t, "d")))); err != nil {
		t.Fatal(err)
	}
	n := f.lastNotification(t)
	f.p.signaled(ctx())
	if got := f.attempts(t, n); len(got) != 0 {
		t.Fatalf("버린 신호로 계획했다: %v", got)
	}
	f.p.sweepEvery = 20 * time.Millisecond
	c, cancel := context.WithCancel(ctx())
	done := make(chan struct{})
	go func() { f.p.Run(c); close(done) }()
	defer func() { cancel(); <-done }()
	deadline := time.Now().Add(10 * time.Second)
	for len(f.attempts(t, n)) == 0 {
		if time.Now().After(deadline) {
			t.Fatal("훑기가 잃은 신호의 쌍을 안 거뒀다")
		}
		time.Sleep(10 * time.Millisecond)
	}
	if got, want := f.attempts(t, n), []string{"1/1/sb1/1//"}; !slices.Equal(got, want) {
		t.Fatalf("훑기 뒤 %v, want %v", got, want)
	}
}

// 훑기는 50 쌍씩 끝까지 읽는다 - 51 쌍이면 둘째 쪽의 하나까지 계획한다.
func TestPlannerSweep51(t *testing.T) {
	f := newPlanFixture(t, withPlanSignalDrop(func() bool { return true }))
	f.put(t, planRun1, 0, 0, 1, map[string]int64{f.sb2: 1})
	at := f.clk.now().Format(model.StampLayout)
	rawExec(t, f.st, `INSERT INTO notification(project, item_id, kind, rule, ring_by, created_at)
		SELECT 'p', 'x', 'comment', 'creator', 'ledger', '`+at+`' FROM generate_series(1, 51)`,
		`INSERT INTO notification_target(notification_id, account_id, project, item_id) SELECT id, 'bob', 'p', 'x' FROM notification`)
	if n := countRows(t, f.st, `SELECT count(*) FROM notification_target`); n != store.PairScanMax+1 {
		t.Fatalf("심은 쌍 %d", n)
	}
	f.p.sweep(ctx())
	if n := countRows(t, f.st, `SELECT count(DISTINCT notification_id) FROM notification_attempt WHERE outcome IS NULL`); n != store.PairScanMax+1 {
		t.Fatalf("계획한 쌍 %d, want %d", n, store.PairScanMax+1)
	}
}

// 재기동한 계획기(때 더미가 빈 새 것)는 기동 훑기로 기한 지난 planned 를 끝내고, 닫힌 대상의 planned 도 closed 로 끝낸다.
func TestPlannerRestart(t *testing.T) {
	f := newPlanFixture(t)
	f.put(t, planRun1, 0, 0, 1, map[string]int64{f.sb1: 1, f.sb2: 1})
	if _, err := actResult(f.s.HumanAct(ledger(asAccount("alice", auth.RoleMember)), choose("d", "A", f.seen(t, "d")))); err != nil {
		t.Fatal(err)
	}
	nOpen := f.lastNotification(t)
	if _, err := f.s.Assign(ledger(asAccount("owner", auth.RoleAdmin)), AssignInput{Project: "p", ItemID: "x", Login: "alice",
		Idem: txIdem("A1")}); err != nil {
		t.Fatal(err)
	}
	nClosed := f.lastNotification(t)
	f.settle()
	if len(f.attempts(t, nOpen)) != 1 || len(f.attempts(t, nClosed)) != 2 {
		t.Fatalf("재기동 전 시도 %v · %v", f.attempts(t, nOpen), f.attempts(t, nClosed))
	}
	if _, err := f.s.AckNotification(bobDevice(), NotifyAckInput{ID: nClosed}); err != nil {
		t.Fatal(err)
	}
	f.clk.add(91 * time.Second)

	again := NewPlanner(f.s)
	c, cancel := context.WithCancel(ctx())
	done := make(chan struct{})
	go func() { again.Run(c); close(done) }()
	// 열린 대상은 기한 지난 ① 을 끝내고 아직 사는 ⑤ 의 새 세션으로 간다(관측 91초 - 생존 120초 안). 닫힌 대상은 planned 를 closed 로
	// 끝낸다. 훑기는 쌍을 하나씩 적으므로 둘 다 적힐 때까지 기다린 뒤 멈춘다 - 앞 쌍만 보고 멈추면 뒤 쌍을 적기 전에 문맥이 끝날 수 있다.
	wantOpen := []string{"1/1/sb1/1/expired/lease", "1/5/sb2/1//"}
	wantClosed := []string{"1/5/sb1/1/expired/closed", "1/5/sb2/1/expired/closed"}
	deadline := time.Now().Add(10 * time.Second)
	for !(slices.Equal(f.attempts(t, nOpen), wantOpen) && slices.Equal(f.attempts(t, nClosed), wantClosed)) && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	cancel()
	<-done
	if got := f.attempts(t, nOpen); !slices.Equal(got, wantOpen) {
		t.Fatalf("기동 훑기 뒤 열린 대상 %v, want %v", got, wantOpen)
	}
	if got := f.attempts(t, nClosed); !slices.Equal(got, wantClosed) {
		t.Fatalf("기동 훑기 뒤 닫힌 대상 %v, want %v", got, wantClosed)
	}
}

// 계획은 사람 동작과 따로 Tx 다 - 계획 쓰기가 실패해도 동작(노트 · 알림)은 커밋된 그대로이고, 다음 훑기가 다시 계획한다.
func TestPlannerSeparateTx(t *testing.T) {
	f := newPlanFixture(t)
	f.put(t, planRun1, 0, 0, 1, map[string]int64{f.sb1: 1})
	before := countRows(t, f.st, `SELECT count(*) FROM judgment`)
	f.p.writeGap = func(store.PairKey) error { return errors.New("끼운 계획 실패") }
	if _, err := actResult(f.s.HumanAct(ledger(asAccount("alice", auth.RoleMember)), choose("d", "A", f.seen(t, "d")))); err != nil {
		t.Fatalf("계획 실패가 사람 동작에 샜다: %v", err)
	}
	n := f.lastNotification(t)
	f.settle()
	if got := f.attempts(t, n); len(got) != 0 {
		t.Fatalf("실패한 계획이 남았다: %v", got)
	}
	if countRows(t, f.st, `SELECT count(*) FROM judgment`) != before+1 || countRows(t, f.st,
		`SELECT count(*) FROM notification_target WHERE notification_id = $1`, n) != 1 {
		t.Fatal("계획 실패가 사람 동작(노트 · 알림)을 되감았다")
	}
	f.p.writeGap = nil
	f.p.sweep(ctx())
	if got, want := f.attempts(t, n), []string{"1/1/sb1/1//"}; !slices.Equal(got, want) {
		t.Fatalf("다음 훑기 뒤 %v, want %v", got, want)
	}
}

// 계획의 사다리는 카드 상세의 「알림이 갈 칸」과 같은 재료 · 같은 판정이다(계정 사다리 한 벌 - accountLadders): 카드를 만든 세션이 다른
// 프로젝트로 가도 ① 이고, 다른 기기의 같은 cc 세션은 ① 이 아니다(정확한 (기기, cc) 만). 상세가 보이는 받는 계정의 첫 칸과 계획의 첫 칸이
// 세션까지 같다. 받는 곳 행은 없다(038 - 기기 세션 관측만).
func TestPlannerCandidatesMatchCardPreview(t *testing.T) {
	f := newPlanFixture(t)
	if err := f.st.UpsertProject(ctx(), model.Project{ID: "q", Path: "/q", DefaultBranch: "main"}); err != nil {
		t.Fatal(err)
	}
	if err := f.st.UpsertMachine(ctx(), model.Machine{ID: "mb2", Hostname: "hb2"}); err != nil {
		t.Fatal(err)
	}
	rawExec(t, f.st, `UPDATE machine SET account_id = 'bob', token_hash = 'th-b2' WHERE id = 'mb2'`)
	twin := f.open(t, "mb2", "q", "ccb1") // 다른 기기 · 같은 cc · 다른 프로젝트
	f.names[twin] = "twin"
	rawExec(t, f.st, `UPDATE session SET project = 'q' WHERE id = '`+f.sb1+`'`) // 카드를 만든 세션이 다른 프로젝트로 갔다
	f.put(t, planRun1, 0, 0, 1, map[string]int64{f.sb1: 1, f.sb2: 1})
	twinCtx := auth.WithPrincipal(ledger(context.Background()), auth.Principal{Kind: auth.KindDevice, AccountID: "bob",
		Role: auth.RoleMember, MachineID: "mb2", DeviceToken: "th-b2"})
	if _, err := f.s.PutDeviceSessions(twinCtx, model.DeviceSessionsPut{Agent: planAgent, Run: planRun1, Gen: 0, PrevGen: new(int64), Seq: 1,
		Sessions: []model.DeviceSessionObs{{ID: twin, Reg: planReg, Obs: 1}}}); err != nil {
		t.Fatal(err)
	}
	if n := countRows(t, f.st, `SELECT count(*) FROM information_schema.tables WHERE table_name = 'session_inbox'`); n != 0 {
		t.Fatalf("session_inbox 표가 %d 개 있다(038 뒤에는 없어야 한다)", n)
	}
	shape := func(rung int, sessions []string) string {
		var names []string
		for _, s := range sessions {
			names = append(names, f.names[s])
		}
		return fmt.Sprintf("%d:%s", rung, strings.Join(names, ","))
	}
	var plan []string
	err := f.st.ReadTx(ctx(), func(r store.Reader) error {
		var pin judge.PlanInput
		if _, err := f.s.deviceLadder(ctx(), r, "p", "d", "bob", f.clk.now(), nil, &pin); err != nil {
			return err
		}
		for _, rg := range pin.Ladder {
			var ids []string
			for _, s := range rg.Sessions {
				ids = append(ids, s.SessionID)
			}
			plan = append(plan, shape(rg.Rung, ids))
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	d := &derive{}
	route := f.s.cardRoute(ctx(), "p", "d", d)
	if route == nil || len(d.failures) != 0 || route.Rule != judge.RuleCreator || len(route.Accounts) != 1 || route.Accounts[0].AccountID != "bob" {
		t.Fatalf("상세의 알림이 갈 칸 = %+v · 실패 %v, want 만든 계정 bob 한 줄", route, d.failures)
	}
	var ids []string
	for _, s := range route.Accounts[0].Sessions {
		ids = append(ids, s.ID)
	}
	preview := shape(route.Accounts[0].Rung, ids)
	if want := []string{"1:sb1", "5:sb2"}; !slices.Equal(plan, want) || preview != plan[0] {
		t.Fatalf("계획 사다리 %v · 상세 첫 칸 %s, want 계획 %v · 상세는 그 첫 칸", plan, preview, want)
	}
}

// 사다리는 서버 시계로 살아 있는 후보로 짓는다: 관측이 끊긴 카드 직접 키(카드를 만든 세션)는 ① 의 보조 키(같은 기기 · 같은 cc - 다른
// 프로젝트에서 다시 연 세션)를 가리지 않는다. 그 직접 키에 걸린 planned 는 따로 읽은 관측으로 lapsed 로 끝낸다(목록에 있으니 withdrawn 이
// 아니다).
func TestPlannerStaleDirectKey(t *testing.T) {
	f := newPlanFixture(t)
	if err := f.st.UpsertProject(ctx(), model.Project{ID: "q", Path: "/q", DefaultBranch: "main"}); err != nil {
		t.Fatal(err)
	}
	resumed, _, err := f.st.OpenSession(ctx(), "q", "mb", "/q/ccb1", "ccb1", "ccb1", time.Time{}) // sb1 과 같은 기기 · 같은 cc
	if err != nil {
		t.Fatal(err)
	}
	f.names[resumed.ID] = "resumed"
	f.put(t, planRun1, 0, 0, 1, map[string]int64{f.sb1: 1, f.sb2: 1, resumed.ID: 1})
	// sb1 만 관측이 끊긴다(캐시 재전송) - 나머지는 이어 간다. 그 60초 뒤의 동작은 아직 사는 직접 키 sb1 에 간다(임대 기한 150초).
	f.clk.add(60 * time.Second)
	f.put(t, planRun1, 1, 0, 2, map[string]int64{f.sb1: 1, f.sb2: 2, resumed.ID: 2})
	f.settle()
	alice := asAccount("alice", auth.RoleMember)
	if _, err := actResult(f.s.HumanAct(ledger(alice), choose("d", "A", f.seen(t, "d")))); err != nil {
		t.Fatal(err)
	}
	n := f.lastNotification(t)
	f.settle()
	if got, want := f.attempts(t, n), []string{"1/1/sb1/1//"}; !slices.Equal(got, want) {
		t.Fatalf("직접 키가 살아 있을 때 %v, want %v(직접 키 먼저)", got, want)
	}
	// 첫 관측 121초 뒤 sb1 은 살아 있지 않다(임대 기한 전) - 때 더미가 깨운다.
	f.clk.add(61 * time.Second)
	f.p.dueNow(ctx())
	f.settle()
	if got, want := f.attempts(t, n), []string{"1/1/sb1/1/expired/lapsed", "1/1/resumed/1//"}; !slices.Equal(got, want) {
		t.Fatalf("직접 키의 관측이 끊긴 뒤 %v, want %v", got, want)
	}
}

// 세션 목록의 세션은 자기 계정 범위만 본다: 남의 계정 세션은 원장에 없는 세션처럼 200 unknown 이고 안 적는다(있음을 알리지 않는다).
// 같은 계정 다른 기기의 세션이 하나라도 있으면 목록 전부 403 session_forbidden 이고 error.current 가 그 세션만 짚는다(쓰기 0).
func TestPutDeviceSessionsScope(t *testing.T) {
	f := newPlanFixture(t)
	if err := f.st.UpsertMachine(ctx(), model.Machine{ID: "mb2", Hostname: "hb2"}); err != nil {
		t.Fatal(err)
	}
	rawExec(t, f.st, `UPDATE machine SET account_id = 'bob', token_hash = 'th-b2' WHERE id = 'mb2'`)
	twin := f.open(t, "mb2", "p", "ccb9") // bob 의 다른 기기 세션
	req := func(ids ...string) model.DeviceSessionsPut {
		r := model.DeviceSessionsPut{Agent: planAgent, Run: planRun1, PrevGen: new(int64), Seq: 1, Sessions: []model.DeviceSessionObs{}}
		for _, id := range ids {
			r.Sessions = append(r.Sessions, model.DeviceSessionObs{ID: id, Reg: planReg, Obs: 1})
		}
		return r
	}
	_, err := f.s.PutDeviceSessions(bobDevice(), req(f.sb1, twin, f.sess))
	var refusal *judge.DeviceRefusal
	if !errors.As(err, &refusal) || refusal.Code != model.CodeSessionForbidden || refusal.Status() != 403 {
		t.Fatalf("다른 기기 세션 PUT = %v", err)
	}
	if d, ok := refusal.Current.(model.SessionsDetail); !ok || !slices.Equal(d.Sessions, []string{twin}) {
		t.Fatalf("403 이 짚은 세션 %v, want [%s](남의 계정 세션은 안 짚는다)", refusal.Current, twin)
	}
	if n := countRows(t, f.st, `SELECT (SELECT count(*) FROM device_report) + (SELECT count(*) FROM device_session)`); n != 0 {
		t.Fatalf("거절인데 %d 행을 썼다", n)
	}
	out, err := f.s.PutDeviceSessions(bobDevice(), req(f.sb1, f.sess))
	if err != nil || out.Accepted != 1 || !slices.Equal(out.Unknown, []string{f.sess}) {
		t.Fatalf("남의 계정 세션 PUT = %+v, %v(기대 accepted 1 · unknown [alice 세션])", out, err)
	}
	if n := countRows(t, f.st, `SELECT count(*) FROM device_session WHERE session_id = $1`, f.sess); n != 0 {
		t.Fatalf("남의 계정 세션을 %d 행 적었다", n)
	}
}
