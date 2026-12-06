package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/kweiza/flightdeck/internal/auth"
	"github.com/kweiza/flightdeck/internal/judge"
	"github.com/kweiza/flightdeck/internal/model"
)

// 시도 원장(증분 031)의 쓰기 둘 - 계획 적용(Tx.PlanAttempts) · 시도 결과 보고(Tx.SettleAttempts) - 과 시도 행의 수명(대상 CASCADE · fd move)을
// 잠근다. 판정은 judge 의 순수 시험이 잰다 - 여기서는 원장에 적힌 행과 바뀐 행 수, 커밋 뒤 신호를 잰다.

const (
	agentX = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	agentY = "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
	runX1  = "11111111111111111111111111111111"
	runX2  = "22222222222222222222222222222222"
	regA   = "0123456789abcdef"
	regB   = "fedcba9876543210"
)

// bellT0 은 시도 시험의 서버 시계 기준이다(쓰기마다 At 으로 넘긴다).
var bellT0 = time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)

// doorbellFixture 는 알림 시험의 계정 둘(notifyFixture)에 더해: 계정 a 의 기기 m-a 둘째 세션 sa2, 계정 a 의 다른 기기 m-a2 와 그 세션 sx,
// 카드 p/it 의 원장 발송 알림 n(대상 a · b, 난 때 bellT0)이다. 기기 셋(m-a · m-a2 · m-b)은 bellT0 에 세션 목록으로 점유 세대 1 을 차지했다.
type doorbellFixture struct {
	notifyFixture
	sa2, sx model.Session
	pa2     auth.Principal // 계정 a 의 기기 m-a2 토큰 주체
	n       int64
}

func doorbellAccounts(t *testing.T, s *Store) doorbellFixture {
	t.Helper()
	ctx := context.Background()
	f := doorbellFixture{notifyFixture: notifyAccounts(t, s, "p")}
	addDevice(t, s, "m-a2", "a", true)
	open := func(machine, cc string) model.Session {
		sess, _, err := s.OpenSessionAs(ctx, "p", machine, "/w/"+cc, cc, "", model.HarnessClaude, time.Time{})
		if err != nil {
			t.Fatal(err)
		}
		return sess
	}
	f.sa2, f.sx = open("m-a", "cc-a2"), open("m-a2", "cc-x")
	f.pa2 = auth.Principal{Kind: auth.KindDevice, AccountID: "a", MachineID: "m-a2"}
	mustItem(t, s, "p", "it")
	f.n = plantNotification(t, s, "p", "it", "a", "b")
	pgExec(t, s, `UPDATE notification SET ring_by = 'ledger', created_at = ? WHERE id = ?`, fmtTime(bellT0), f.n)
	for _, c := range []struct {
		machine, account, agent string
		sess                    []model.Session
	}{{"m-a", "a", agentX, []model.Session{f.sa, f.sa2}}, {"m-a2", "a", agentY, []model.Session{f.sx}}, {"m-b", "b", agentX, []model.Session{f.sb}}} {
		var o []model.DeviceSessionObs
		for _, ss := range c.sess {
			o = append(o, obsOf(ss.ID, regA, 1))
		}
		if r, err := putSessions(s, c.machine, c.account, chargeReq(c.agent, runX1, 0, 1, o...), bellT0); err != nil || r.Gen != 1 {
			t.Fatalf("기기 %s 차지: %+v, %v", c.machine, r, err)
		}
	}
	return f
}

func obsOf(id, reg string, n int64) model.DeviceSessionObs {
	return model.DeviceSessionObs{ID: id, Reg: reg, Obs: n}
}

// chargeReq 는 차지(gen 0) 요청이다. holdReq 는 같은 세대 gen 의 목록이다.
func chargeReq(agent, run string, prev, seq int64, o ...model.DeviceSessionObs) model.DeviceSessionsPut {
	return model.DeviceSessionsPut{Agent: agent, Run: run, Gen: 0, PrevGen: &prev, Seq: seq, Sessions: append([]model.DeviceSessionObs{}, o...)}
}

func holdReq(agent, run string, gen, seq int64, o ...model.DeviceSessionObs) model.DeviceSessionsPut {
	return model.DeviceSessionsPut{Agent: agent, Run: run, Gen: gen, Seq: seq, Sessions: append([]model.DeviceSessionObs{}, o...)}
}

func putSessions(s *Store, machine, account string, req model.DeviceSessionsPut, at time.Time) (model.DeviceSessionsResult, error) {
	var out model.DeviceSessionsResult
	err := s.Tx(context.Background(), func(tx *Tx) error {
		var err error
		out, err = tx.PutDeviceSessions(DevicePut{Machine: machine, Account: account, Req: req, At: at})
		return err
	})
	return out, err
}

func planAttempts(s *Store, key PairKey, p judge.Plan, at time.Time) (AttemptPlanned, error) {
	var out AttemptPlanned
	err := s.Tx(context.Background(), func(tx *Tx) error {
		var err error
		out, err = tx.PlanAttempts(AttemptPlan{Key: key, Plan: p, At: at})
		return err
	})
	return out, err
}

func mustPlan(t *testing.T, s *Store, key PairKey, p judge.Plan, at time.Time) AttemptPlanned {
	t.Helper()
	out, err := planAttempts(s, key, p, at)
	if err != nil {
		t.Fatalf("계획 적용: %v", err)
	}
	return out
}

// settleReport 는 보고 하나를 쓰기 Tx 하나로 적는다. 논리 키를 안 실은 항목(created_at · round · session 모두 빔)에는 원장 행의 것을
// 싣는다 - 기기가 GET attempts 가 준 값을 되싣는 것과 같다. 원장에 없는 id 에는 꼴만 맞는 자리 값을 싣는다(그 항목은 행 없음으로 갈린다).
func settleReport(s *Store, p auth.Principal, n int64, rep model.AttemptReport, at time.Time) (model.AttemptReportResults, error) {
	var out model.AttemptReportResults
	rep.Attempts = slices.Clone(rep.Attempts)
	for i, it := range rep.Attempts {
		if it.CreatedAt != "" || it.Round != 0 || it.Session != "" {
			continue
		}
		err := s.db.QueryRowContext(context.Background(), `SELECT n.created_at, a.round, a.session_id FROM notification_attempt a
			JOIN notification n ON n.id = a.notification_id WHERE a.id = ?`, it.ID).Scan(&it.CreatedAt, &it.Round, &it.Session)
		switch {
		case errors.Is(err, sql.ErrNoRows):
			it.CreatedAt, it.Round, it.Session = fmtTime(bellT0), 1, "s-none"
		case err != nil:
			return out, err
		}
		rep.Attempts[i] = it
	}
	err := s.Tx(context.Background(), func(tx *Tx) error {
		var err error
		out, err = tx.SettleAttempts(AttemptSettle{Principal: p, Notification: n, Report: rep, At: at})
		return err
	})
	return out, err
}

// choice 는 새 시도 하나의 고름이다(회차 1).
func choice(rung int, sess model.Session) judge.PlanChoice {
	return judge.PlanChoice{Round: 1, Rung: rung, Session: sess.ID, Machine: sess.MachineID}
}

// attemptLedger 는 시도 표 전부의 행 그림이다(id 순 - 「바뀐 행 0」을 재는 앞뒤 대조).
func attemptLedger(t *testing.T, s *Store) []string {
	t.Helper()
	return scanStrings(t, s, `SELECT id || '/' || round || '/' || session_id || '/' || lease || '/' || holder_gen || '/' ||
		coalesce(outcome, '-') || '/' || coalesce(why, '-') || '/' || coalesce(settled_at, '-') || '/' || expires_at
		FROM notification_attempt ORDER BY id`)
}

// attemptOf 는 시도 id 하나의 행이다.
func attemptOf(t *testing.T, s *Store, id int64) AttemptRow {
	t.Helper()
	a, err := scanAttempt(s.db.QueryRowContext(context.Background(), `SELECT `+attemptCols+` FROM notification_attempt a WHERE a.id = ?`, id))
	if err != nil {
		t.Fatalf("시도 %d: %v", id, err)
	}
	return a
}

// errRewind 는 시험이 Tx 를 일부러 되감는 오류다.
var errRewind = errors.New("시험이 되감는다")

func report(agent string, gen int64, items ...model.AttemptReportItem) model.AttemptReport {
	return model.AttemptReport{Agent: agent, Gen: gen, Attempts: items}
}

func item(id, gen, lease int64, outcome, why string) model.AttemptReportItem {
	return model.AttemptReportItem{ID: id, Gen: gen, Lease: lease, Outcome: outcome, Why: why}
}

func deviceRefusalCode(err error) string {
	var r *judge.DeviceRefusal
	if errors.As(err, &r) {
		return r.Code
	}
	return ""
}

// 계획 적용은 새 시도 · 끝내기 · 같은 id 재임대 · skipped 를 적고, 커밋 뒤 planned 가 된 시도의 기기를 깨운다. 보고는 같은 임대(holder_gen,
// lease)에서 planned · expired 를 끝값으로 적고(settled), 같은 끝값은 쓰기 0(unchanged), 다른 끝값은 409 attempt_settled, 임대가 어긋나면
// stale 이다. settled 가 있으면 보고한 계정에 계획 신호가 간다.
func TestSettleAttempts(t *testing.T) {
	s := newStore(t)
	f := doorbellAccounts(t, s)
	key := PairKey{Notification: f.n, Account: "a"}
	sig := listen(t, s)
	at := bellT0.Add(time.Second)
	planned := mustPlan(t, s, key, judge.Plan{New: []judge.PlanChoice{choice(1, f.sa), choice(1, f.sa2)}}, at)
	if len(planned.IDs) != 2 || !slices.Equal(planned.Machines, []string{"m-a", "m-a"}) {
		t.Fatalf("새 시도 %+v", planned)
	}
	got, _ := sig.take()
	if len(got) != 1 || !slices.Equal(got[0].WakePlan, []string{"m-a"}) || len(got[0].Plan) != 0 {
		t.Fatalf("계획 적용 뒤 신호 %+v(기대 기기 m-a 깨움 하나 · 계획 신호 없음)", got)
	}
	a1, a2 := planned.IDs[0], planned.IDs[1]
	if r := attemptOf(t, s, a1); r.Lease != 1 || r.HolderGen != 1 || r.Outcome != "" || !r.LeasedAt.Equal(at) ||
		!r.ExpiresAt.Equal(at.Add(90*time.Second)) || !r.ChosenAt.Equal(at) || !r.SettledAt.IsZero() {
		t.Fatalf("새 시도 행 %+v", r)
	}

	at2 := at.Add(time.Second)
	res, err := settleReport(s, f.pa, f.n, report(agentX, 1, item(a1, 1, 1, model.OutcomeDelivered, ""),
		item(a2, 1, 1, model.OutcomeFailed, model.WhyDeadRefused)), at2)
	if err != nil || !slices.Equal(res.Results, []model.AttemptReportResult{{ID: a1, Result: model.ReportSettled},
		{ID: a2, Result: model.ReportSettled}}) {
		t.Fatalf("planned 보고: %+v, %v", res, err)
	}
	if r := attemptOf(t, s, a1); r.Outcome != model.OutcomeDelivered || r.Why != "" || !r.SettledAt.Equal(at2) {
		t.Fatalf("delivered 행 %+v", r)
	}
	if r := attemptOf(t, s, a2); r.Outcome != model.OutcomeFailed || r.Why != model.WhyDeadRefused || !r.SettledAt.Equal(at2) {
		t.Fatalf("failed 행 %+v", r)
	}
	if got, _ := sig.take(); len(got) != 1 || !slices.Equal(got[0].Plan, []string{"a"}) || len(got[0].WakePlan) != 0 {
		t.Fatalf("settled 보고 뒤 신호 %+v(기대 계정 a 계획 신호 하나)", got)
	}

	t.Run("같은 끝값은 쓰기 0 · 신호 없음", func(t *testing.T) {
		before := attemptLedger(t, s)
		res, err := settleReport(s, f.pa, f.n, report(agentX, 1, item(a1, 1, 1, model.OutcomeDelivered, ""),
			item(a2, 1, 1, model.OutcomeFailed, model.WhyDeadRefused)), at2.Add(time.Minute))
		if err != nil || res.Results[0].Result != model.ReportUnchanged || res.Results[1].Result != model.ReportUnchanged {
			t.Fatalf("다시 보낸 보고: %+v, %v", res, err)
		}
		if !slices.Equal(attemptLedger(t, s), before) {
			t.Fatal("unchanged 가 행을 바꿨다")
		}
		if got, _ := sig.take(); len(got) != 0 {
			t.Fatalf("unchanged 뿐인 보고가 신호를 냈다: %+v", got)
		}
	})
	t.Run("다른 끝값은 409 attempt_settled", func(t *testing.T) {
		before := attemptLedger(t, s)
		for _, it := range []model.AttemptReportItem{item(a1, 1, 1, model.OutcomeUnknown, model.WhyWriteBroken),
			item(a2, 1, 1, model.OutcomeDelivered, "")} {
			if _, err := settleReport(s, f.pa, f.n, report(agentX, 1, it), at2); deviceRefusalCode(err) != model.CodeAttemptSettled {
				t.Fatalf("상충 끝값 %+v: %v", it, err)
			}
		}
		if !slices.Equal(attemptLedger(t, s), before) {
			t.Fatal("409 가 행을 바꿨다")
		}
	})
	t.Run("재임대 뒤 옛 임대 보고는 stale", func(t *testing.T) {
		at3 := at2.Add(time.Minute)
		// 세션이 칸을 옮겼으면(직접 열쇠를 잃어 보조 열쇠 칸) 재임대가 그 칸을 행에 적는다 - 다음 계획이 그 회차에 고른 칸을 맞게 센다.
		if r := attemptOf(t, s, a2); r.Rung != 1 {
			t.Fatalf("처음 칸 %d", r.Rung)
		}
		re := mustPlan(t, s, key, judge.Plan{Relet: []judge.PlanChoice{{ID: a2, Round: 1, Rung: 2, Session: f.sa2.ID, Machine: "m-a"}}}, at3)
		if !slices.Equal(re.IDs, []int64{a2}) {
			t.Fatalf("재임대 %+v", re)
		}
		if r := attemptOf(t, s, a2); r.Rung != 2 || r.Lease != 2 || r.HolderGen != 1 || r.Outcome != "" || r.Why != "" || !r.SettledAt.IsZero() ||
			!r.LeasedAt.Equal(at3) || !r.ExpiresAt.Equal(at3.Add(90*time.Second)) || !r.ChosenAt.Equal(at) {
			t.Fatalf("재임대 행 %+v", r)
		}
		sig.take()
		before := attemptLedger(t, s)
		res, err := settleReport(s, f.pa, f.n, report(agentX, 1, item(a2, 1, 1, model.OutcomeFailed, model.WhyDeadRefused)), at3)
		if err != nil || res.Results[0].Result != model.ReportStale || !slices.Equal(attemptLedger(t, s), before) {
			t.Fatalf("옛 임대 보고: %+v, %v", res, err)
		}
		if got, _ := sig.take(); len(got) != 0 {
			t.Fatalf("stale 뿐인 보고가 신호를 냈다: %+v", got)
		}
		res, err = settleReport(s, f.pa, f.n, report(agentX, 1, item(a2, 2, 2, model.OutcomeUnknown, model.WhyWriteTimeout)), at3)
		if err != nil || res.Results[0].Result != model.ReportStale {
			t.Fatalf("옛 세대 항목: %+v, %v", res, err)
		}
	})
	t.Run("기한으로 끝낸 시도의 늦은 보고를 받는다", func(t *testing.T) {
		at4 := at2.Add(3 * time.Minute)
		mustPlan(t, s, key, judge.Plan{Expire: []judge.PlanExpire{{ID: a2, Why: model.WhyLease}}}, at4)
		if r := attemptOf(t, s, a2); r.Outcome != model.OutcomeExpired || r.Why != model.WhyLease || !r.SettledAt.Equal(at4) {
			t.Fatalf("기한 끝내기 행 %+v", r)
		}
		at5 := at4.Add(time.Second)
		res, err := settleReport(s, f.pa, f.n, report(agentX, 1, item(a2, 1, 2, model.OutcomeDelivered, "")), at5)
		if err != nil || res.Results[0].Result != model.ReportSettled {
			t.Fatalf("늦은 보고: %+v, %v", res, err)
		}
		if r := attemptOf(t, s, a2); r.Outcome != model.OutcomeDelivered || r.Why != "" || !r.SettledAt.Equal(at5) {
			t.Fatalf("늦은 보고 행 %+v", r)
		}
	})
	t.Run("같은 Tx 에서 끝내고 곧 다시 임대 · skipped", func(t *testing.T) {
		k := PairKey{Notification: f.n, Account: "b"}
		first := mustPlan(t, s, k, judge.Plan{New: []judge.PlanChoice{choice(1, f.sb)}}, at)
		id := first.IDs[0]
		sig.take()
		at6 := at.Add(2 * time.Minute)
		out := mustPlan(t, s, k, judge.Plan{Expire: []judge.PlanExpire{{ID: id, Why: model.WhyLease}},
			Relet: []judge.PlanChoice{{ID: id, Round: 1, Rung: 1, Session: f.sb.ID, Machine: "m-b"}}}, at6)
		if r := attemptOf(t, s, id); !slices.Equal(out.IDs, []int64{id}) || r.Lease != 2 || r.Outcome != "" || !r.LeasedAt.Equal(at6) {
			t.Fatalf("끝내고 다시 임대: %+v · 행 %+v", out, r)
		}
		if got, _ := sig.take(); len(got) != 1 || !slices.Equal(got[0].WakePlan, []string{"m-b"}) {
			t.Fatalf("재임대 뒤 신호 %+v(기대 기기 m-b 깨움)", got)
		}
		skip := judge.PlanChoice{Round: 2, Rung: 1, Session: f.sb.ID, Machine: "m-b"}
		out = mustPlan(t, s, k, judge.Plan{Skip: &skip}, at6)
		if len(out.IDs) != 0 {
			t.Fatalf("skipped 는 깨울 시도가 아니다: %+v", out)
		}
		if got, _ := sig.take(); len(got) != 0 {
			t.Fatalf("skipped 만 적은 계획이 신호를 냈다: %+v", got)
		}
		row := scanStrings(t, s, `SELECT outcome || '/' || why || '/' || lease || '/' || holder_gen || '/' || (settled_at = leased_at) || '/' ||
			(expires_at = leased_at) FROM notification_attempt WHERE notification_id = ? AND account_id = 'b' AND round = 2`, f.n)
		if !slices.Equal(row, []string{"skipped/actor/1/1/true/true"}) {
			t.Fatalf("skipped 행 %v", row)
		}
		// skipped 행에 온 보고는 다른 끝값이라 409 다(같은 임대 1).
		skipID := pgCount(t, s, `SELECT id FROM notification_attempt WHERE notification_id = ? AND account_id = 'b' AND round = 2`, f.n)
		if _, err := settleReport(s, f.pb, f.n, report(agentX, 1, item(skipID, 1, 1, model.OutcomeDelivered, "")), at6); deviceRefusalCode(err) !=
			model.CodeAttemptSettled {
			t.Fatalf("skipped 에 보고: %v", err)
		}
	})
	t.Run("어긋난 계획은 Tx 를 되감는다", func(t *testing.T) {
		gone := mustPlan(t, s, key, judge.Plan{New: []judge.PlanChoice{{Round: 3, Rung: 1, Session: f.sa2.ID, Machine: "m-a"}}}, at2).IDs[0]
		mustPlan(t, s, key, judge.Plan{Expire: []judge.PlanExpire{{ID: gone, Why: model.WhyLapsed}}}, at2)
		before := attemptLedger(t, s)
		sig.take()
		for name, p := range map[string]judge.Plan{
			"끝난 시도 끝내기":     {New: []judge.PlanChoice{{Round: 2, Rung: 1, Session: f.sa.ID, Machine: "m-a"}}, Expire: []judge.PlanExpire{{ID: a1, Why: model.WhyLease}}},
			"delivered 재임대": {Relet: []judge.PlanChoice{{ID: a1, Round: 1, Rung: 1, Session: f.sa.ID, Machine: "m-a"}}},
			"남의 쌍 시도":       {Expire: []judge.PlanExpire{{ID: pgCount(t, s, `SELECT min(id) FROM notification_attempt WHERE account_id = 'b'`), Why: model.WhyLease}}},
			"다른 기기로 재임대":    {Relet: []judge.PlanChoice{{ID: gone, Round: 3, Rung: 1, Session: f.sa2.ID, Machine: "m-a2"}}},
			"목록 밖 까닭":       {Expire: []judge.PlanExpire{{ID: a2, Why: model.WhyActor}}},
			"점유 없는 기기":      {New: []judge.PlanChoice{{Round: 2, Rung: 1, Session: f.sa.ID, Machine: "m1"}}},
		} {
			if _, err := planAttempts(s, key, p, at2); err == nil {
				t.Errorf("%s: 받았다", name)
			}
		}
		if !slices.Equal(attemptLedger(t, s), before) {
			t.Fatal("되감긴 계획이 행을 남겼다")
		}
		if got, _ := sig.take(); len(got) != 0 {
			t.Fatalf("되감긴 계획이 신호를 냈다(확정 롤백은 0): %+v", got)
		}
	})
}

// 묶음에 404 · 403 · 409 가운데 하나라도 섞이면 묶음 전부가 쓰기 0 이다. 갈래의 차례는 계정(404) → 기기(403) → 점유(409 superseded) →
// 상충(409 settled)이고, 앞 갈래가 뒤를 가린다.
func TestSettleMixedZeroRows(t *testing.T) {
	s := newStore(t)
	f := doorbellAccounts(t, s)
	at := bellT0.Add(time.Second)
	mine := mustPlan(t, s, PairKey{Notification: f.n, Account: "a"}, judge.Plan{New: []judge.PlanChoice{choice(1, f.sa), choice(1, f.sx)}}, at).IDs
	onA, onA2 := mine[0], mine[1] // m-a · m-a2 의 시도
	theirs := mustPlan(t, s, PairKey{Notification: f.n, Account: "b"}, judge.Plan{New: []judge.PlanChoice{choice(1, f.sb)}}, at).IDs[0]
	done := mustPlan(t, s, PairKey{Notification: f.n, Account: "a"}, judge.Plan{New: []judge.PlanChoice{choice(2, f.sa2)}}, at).IDs[0]
	if _, err := settleReport(s, f.pa, f.n, report(agentX, 1, item(done, 1, 1, model.OutcomeDelivered, "")), at); err != nil {
		t.Fatal(err)
	}
	other := plantNotification(t, s, "p", "it", "b")
	pgExec(t, s, `UPDATE notification SET ring_by = 'ledger' WHERE id = ?`, other)
	sig := listen(t, s)
	ok := item(onA, 1, 1, model.OutcomeDelivered, "")
	for _, c := range []struct {
		name     string
		p        auth.Principal
		n        int64
		rep      model.AttemptReport
		notFound bool
		code     string
		ids      []int64
	}{
		{"없는 시도", f.pa, f.n, report(agentX, 1, ok, item(onA+1000, 1, 1, model.OutcomeDelivered, "")), true, "", nil},
		{"남의 계정 시도", f.pa, f.n, report(agentX, 1, ok, item(theirs, 1, 1, model.OutcomeDelivered, "")), true, "", nil},
		{"내 대상 아닌 알림", f.pa, other, report(agentX, 1, ok), true, "", nil},
		{"다른 알림 경로", f.pb, other, report(agentX, 1, item(theirs, 1, 1, model.OutcomeDelivered, "")), true, "", nil},
		{"다른 기기 시도 403", f.pa, f.n, report(agentX, 1, ok, item(onA2, 1, 1, model.OutcomeDelivered, "")), false,
			model.CodeAttemptForbidden, []int64{onA2}},
		{"403 + 404 → 404", f.pa, f.n, report(agentX, 1, item(onA2, 1, 1, model.OutcomeDelivered, ""),
			item(theirs, 1, 1, model.OutcomeDelivered, "")), true, "", nil},
		{"403 + 409 → 403", f.pa, f.n, report(agentX, 1, item(onA2, 1, 1, model.OutcomeDelivered, ""),
			item(done, 1, 1, model.OutcomeFailed, model.WhyTimeout)), false, model.CodeAttemptForbidden, []int64{onA2}},
		{"점유 바뀜 409", f.pa, f.n, report(agentX, 2, ok), false, model.CodeAgentSuperseded, nil},
		{"다른 agent 409", f.pa, f.n, report(agentY, 1, ok), false, model.CodeAgentSuperseded, nil},
		{"상충 409 + 받을 항목", f.pa, f.n, report(agentX, 1, ok, item(done, 1, 1, model.OutcomeFailed, model.WhyTimeout)), false,
			model.CodeAttemptSettled, []int64{done}},
	} {
		before := attemptLedger(t, s)
		_, err := settleReport(s, c.p, c.n, c.rep, at.Add(time.Minute))
		switch {
		case c.notFound:
			var nf *NotFoundError
			if !errors.As(err, &nf) || nf.Kind != NFNotification || !strings.Contains(err.Error(), fmt.Sprint(c.n)) {
				t.Errorf("%s: %v(기대 알림 404)", c.name, err)
			}
		default:
			var r *judge.DeviceRefusal
			if !errors.As(err, &r) || r.Code != c.code {
				t.Errorf("%s: %v(기대 %s)", c.name, err, c.code)
			} else if c.ids != nil {
				if d, ok := r.Current.(model.AttemptsDetail); !ok || !slices.Equal(d.Attempts, c.ids) {
					t.Errorf("%s: 본문 id %v(기대 %v)", c.name, r.Current, c.ids)
				}
			}
		}
		if !slices.Equal(attemptLedger(t, s), before) {
			t.Errorf("%s: 거절했는데 행이 바뀌었다", c.name)
		}
	}
	if got, _ := sig.take(); len(got) != 0 {
		t.Fatalf("거절한 보고가 신호를 냈다: %+v", got)
	}
}

// 보고의 논리 키(알림 난 때 · 회차 · 세션)가 지금 행과 다르면 임대(gen, lease)가 맞아도 그 항목은 stale 이고 행은 그대로다(신호 없음).
// 첫 갈래는 덤프 복원 뒤 꼴이다: 같은 알림 번호를 새 알림이 다시 쓰고 같은 시도 번호 · 세대 · 임대가 그 새 알림의 시도를 가리키는데,
// 기기에 남은 옛 결과(옛 알림의 난 때)가 늦게 온다. 같은 묶음의 맞는 항목은 적는다.
func TestSettleLogicalKey(t *testing.T) {
	s := newStore(t)
	f := doorbellAccounts(t, s)
	key := PairKey{Notification: f.n, Account: "a"}
	at := bellT0.Add(time.Second)
	ids := mustPlan(t, s, key, judge.Plan{New: []judge.PlanChoice{choice(1, f.sa), choice(1, f.sa2)}}, at).IDs
	sig := listen(t, s)
	keyed := func(id int64, created string, round int, sess string) model.AttemptReportItem {
		it := item(id, 1, 1, model.OutcomeDelivered, "")
		it.CreatedAt, it.Round, it.Session = created, round, sess
		return it
	}
	old := fmtTime(bellT0)
	reborn := fmtTime(bellT0.Add(time.Hour))
	pgExec(t, s, `UPDATE notification SET created_at = ? WHERE id = ?`, reborn, f.n)
	for _, c := range []struct {
		name string
		it   model.AttemptReportItem
	}{
		{"복원 뒤 다시 쓰인 번호 - 옛 알림의 난 때", keyed(ids[0], old, 1, f.sa.ID)},
		{"회차 다름", keyed(ids[0], reborn, 2, f.sa.ID)},
		{"세션 다름", keyed(ids[0], reborn, 1, f.sa2.ID)},
	} {
		before := attemptLedger(t, s)
		res, err := settleReport(s, f.pa, f.n, report(agentX, 1, c.it), at.Add(time.Second))
		if err != nil || !slices.Equal(res.Results, []model.AttemptReportResult{{ID: ids[0], Result: model.ReportStale}}) {
			t.Fatalf("%s: %+v, %v(기대 stale)", c.name, res, err)
		}
		if !slices.Equal(attemptLedger(t, s), before) {
			t.Fatalf("%s: stale 인데 행이 바뀌었다", c.name)
		}
	}
	if got, _ := sig.take(); len(got) != 0 {
		t.Fatalf("stale 뿐인 보고가 신호를 냈다: %+v", got)
	}
	res, err := settleReport(s, f.pa, f.n, report(agentX, 1, keyed(ids[0], reborn, 1, f.sa.ID), keyed(ids[1], old, 1, f.sa2.ID)), at.Add(time.Second))
	if err != nil || !slices.Equal(res.Results, []model.AttemptReportResult{{ID: ids[0], Result: model.ReportSettled},
		{ID: ids[1], Result: model.ReportStale}}) {
		t.Fatalf("맞는 키 + 옛 키 묶음: %+v, %v", res, err)
	}
	if a, b := attemptOf(t, s, ids[0]), attemptOf(t, s, ids[1]); a.Outcome != model.OutcomeDelivered || b.Outcome != "" {
		t.Fatalf("맞는 키만 적어야 한다: %+v · %+v", a, b)
	}
}

// 기기 철회는 그 기기에 planned 가 걸린 계정에 계획 신호를 낸다 - 계획이 곧바로 그 planned 를 끝내고(경계 밖) 다음 칸을 고른다(기한까지
// 기다리지 않는다). 이미 철회된 기기를 다시 철회하면 바뀐 것이 없어 신호도 없다.
func TestRevokeSignalsPlan(t *testing.T) {
	ctx := context.Background()
	s := newStore(t)
	f := doorbellAccounts(t, s)
	mustPlan(t, s, PairKey{Notification: f.n, Account: "a"}, judge.Plan{New: []judge.PlanChoice{choice(1, f.sa), choice(1, f.sx)}},
		bellT0.Add(time.Second))
	sig := listen(t, s)
	revoke := func() {
		t.Helper()
		if _, err := s.RevokeMachine(ctx, "m-a2", auth.Principal{}, func(auth.Principal, string) error { return nil },
			At(bellT0.Add(2*time.Second))); err != nil {
			t.Fatal(err)
		}
	}
	revoke()
	if got, _ := sig.take(); len(got) != 1 || !slices.Equal(got[0].Plan, []string{"a"}) {
		t.Fatalf("철회 뒤 신호 %+v(기대 계정 a 계획 신호)", got)
	}
	revoke()
	if got, _ := sig.take(); len(got) != 1 || len(got[0].Plan) != 0 {
		t.Fatalf("다시 철회한 뒤 신호 %+v(기대 계획 신호 없음)", got)
	}
}

// stale 과 settled 가 섞인 묶음은 유효 항목(settled)만 적는다.
func TestSettleStaleAndSettled(t *testing.T) {
	s := newStore(t)
	f := doorbellAccounts(t, s)
	at := bellT0.Add(time.Second)
	key := PairKey{Notification: f.n, Account: "a"}
	ids := mustPlan(t, s, key, judge.Plan{New: []judge.PlanChoice{choice(1, f.sa), choice(1, f.sa2)}}, at).IDs
	before := attemptOf(t, s, ids[1])
	at2 := at.Add(time.Second)
	res, err := settleReport(s, f.pa, f.n, report(agentX, 1, item(ids[0], 1, 1, model.OutcomeUnknown, model.WhyWriteTimeout),
		item(ids[1], 1, 7, model.OutcomeDelivered, "")), at2)
	if err != nil || !slices.Equal(res.Results, []model.AttemptReportResult{{ID: ids[0], Result: model.ReportSettled},
		{ID: ids[1], Result: model.ReportStale}}) {
		t.Fatalf("섞인 묶음: %+v, %v", res, err)
	}
	if r := attemptOf(t, s, ids[0]); r.Outcome != model.OutcomeUnknown || r.Why != model.WhyWriteTimeout || !r.SettledAt.Equal(at2) {
		t.Fatalf("settled 항목 %+v", r)
	}
	if r := attemptOf(t, s, ids[1]); r != before {
		t.Fatalf("stale 항목이 바뀌었다: %+v → %+v", before, r)
	}
}

// 시도는 대상이 지워지면 함께 지워진다. 고른 세션 · 기기가 지워져도 시도 기록은 남는다(FK 없는 기록 칸) - 관측 행만 함께 간다.
func TestAttemptCascade(t *testing.T) {
	ctx := context.Background()
	s := newStore(t)
	f := doorbellAccounts(t, s)
	at := bellT0.Add(time.Second)
	mustPlan(t, s, PairKey{Notification: f.n, Account: "a"}, judge.Plan{New: []judge.PlanChoice{choice(1, f.sa), choice(1, f.sx)}}, at)
	mustPlan(t, s, PairKey{Notification: f.n, Account: "b"}, judge.Plan{New: []judge.PlanChoice{choice(1, f.sb)}}, at)

	pgExec(t, s, `DELETE FROM session WHERE id = ?`, f.sx.ID)
	if n := pgCount(t, s, `SELECT count(*) FROM device_session WHERE session_id = ?`, f.sx.ID); n != 0 {
		t.Fatalf("지운 세션의 관측 행 %d", n)
	}
	pgExec(t, s, `DELETE FROM machine WHERE id = 'm-a2'`)
	if n := pgCount(t, s, `SELECT count(*) FROM device_report WHERE machine_id = 'm-a2'`); n != 0 {
		t.Fatalf("지운 기기의 점유 행 %d", n)
	}
	if n := pgCount(t, s, `SELECT count(*) FROM notification_attempt`); n != 3 {
		t.Fatalf("세션 · 기기를 지우니 시도가 %d 행(기대 3 - 기록은 남는다)", n)
	}
	if err := s.DeleteItem(ctx, "p", "it"); err != nil {
		t.Fatal(err)
	}
	for _, tb := range []string{"notification", "notification_target", "notification_attempt"} {
		if n := pgCount(t, s, `SELECT count(*) FROM `+tb); n != 0 {
			t.Fatalf("카드를 지웠는데 %s 가 %d 행", tb, n)
		}
	}
	if n := pgCount(t, s, `SELECT count(*) FROM device_session`); n != 3 {
		t.Fatalf("카드 삭제가 관측 행을 건드렸다: %d(기대 3)", n)
	}
}

// fd move 는 대상 좌표만 바꾼다 - 시도 행은 id · 임대 · 끝값 그대로이고, 기기 시도 목록은 옮긴 프로젝트로 낸다.
func TestAttemptMoveUnaffected(t *testing.T) {
	ctx := context.Background()
	s := newStore(t)
	f := doorbellAccounts(t, s)
	seed(t, s, "q")
	at := bellT0.Add(time.Second)
	mustPlan(t, s, PairKey{Notification: f.n, Account: "a"}, judge.Plan{New: []judge.PlanChoice{choice(1, f.sa)}}, at)
	before := attemptLedger(t, s)
	if err := s.Tx(ctx, func(tx *Tx) error { return tx.MoveItem(MoveWrite{Project: "p", ItemID: "it", To: "q"}) }); err != nil {
		t.Fatalf("옮기기: %v", err)
	}
	if got := attemptLedger(t, s); !slices.Equal(got, before) {
		t.Fatalf("옮기기가 시도 행을 바꿨다: %v → %v", before, got)
	}
	page, err := DeviceAttemptsIn(ctx, s.db, DeviceAttemptsQuery{Machine: "m-a", Account: "a", Agent: agentX, Gen: 1, Limit: 10, Now: at})
	if err != nil || len(page.Attempts) != 1 || page.Attempts[0].Project != "q" || page.Attempts[0].Item != "it" {
		t.Fatalf("옮긴 뒤 기기 시도 목록 %+v, %v", page, err)
	}
}

// (알림, 계정, 회차, 세션)은 한 번이다 - 같은 회차 같은 세션에 둘째 시도를 내는 계획은 Tx 째 되감긴다. 회차 · 계정이 다르면 선다.
func TestAttemptUnique(t *testing.T) {
	s := newStore(t)
	f := doorbellAccounts(t, s)
	at := bellT0.Add(time.Second)
	key := PairKey{Notification: f.n, Account: "a"}
	mustPlan(t, s, key, judge.Plan{New: []judge.PlanChoice{choice(1, f.sa)}}, at)
	before := attemptLedger(t, s)
	if _, err := planAttempts(s, key, judge.Plan{New: []judge.PlanChoice{choice(2, f.sa2), choice(3, f.sa)}}, at); err == nil ||
		JudgeError(err).Kind != ConflictDuplicate {
		t.Fatalf("같은 회차 · 세션 둘째 시도: %v", err)
	}
	if !slices.Equal(attemptLedger(t, s), before) {
		t.Fatal("되감긴 계획이 앞 행을 남겼다")
	}
	mustPlan(t, s, key, judge.Plan{New: []judge.PlanChoice{{Round: 2, Rung: 1, Session: f.sa.ID, Machine: "m-a"}}}, at)
	if _, err := planAttempts(s, PairKey{Notification: f.n, Account: "b"}, judge.Plan{New: []judge.PlanChoice{choice(1, f.sb)}}, at); err != nil {
		t.Fatalf("다른 계정의 같은 회차: %v", err)
	}
	if n := pgCount(t, s, `SELECT count(*) FROM notification_attempt`); n != 3 {
		t.Fatalf("시도 %d 행(기대 3)", n)
	}
}

// 기기 시도 목록은 이 기기 · 이 계정 · planned · 지금 세대 · 기한 안 · 대상 열림 · 원장 발송만 id 오름으로 내고, 한 쪽을 넘으면 more 다.
// (agent, gen) 이 지금 점유가 아니면 409 agent_superseded 다. age_s · expires_in_ms 는 서버 지금으로 잰다.
func TestDeviceAttemptsPage(t *testing.T) {
	ctx := context.Background()
	s := newStore(t)
	f := doorbellAccounts(t, s)
	at := bellT0.Add(10 * time.Second)
	key := PairKey{Notification: f.n, Account: "a"}
	ids := mustPlan(t, s, key, judge.Plan{New: []judge.PlanChoice{choice(1, f.sa), choice(1, f.sa2), choice(1, f.sx)}}, at).IDs
	mustPlan(t, s, PairKey{Notification: f.n, Account: "b"}, judge.Plan{New: []judge.PlanChoice{choice(1, f.sb)}}, at)
	q := DeviceAttemptsQuery{Machine: "m-a", Account: "a", Agent: agentX, Gen: 1, Limit: 1, Now: at.Add(30 * time.Second)}
	page, err := DeviceAttemptsIn(ctx, s.db, q)
	if err != nil || len(page.Attempts) != 1 || !page.More {
		t.Fatalf("첫 쪽 %+v, %v", page, err)
	}
	d := page.Attempts[0]
	if d.ID != ids[0] || d.Gen != 1 || d.Lease != 1 || d.Notification != f.n || d.CreatedAt != fmtTime(bellT0) || d.AgeS != 40 ||
		d.Round != 1 || d.Rung != 1 || d.Session != f.sa.ID || d.CC != "cc-a" || d.Kind != "comment" || d.Project != "p" || d.Item != "it" ||
		d.ExpiresInMS != 60000 {
		t.Fatalf("항목 %+v", d)
	}
	q.After, q.Limit = d.ID, 100
	if page, err = DeviceAttemptsIn(ctx, s.db, q); err != nil || len(page.Attempts) != 1 || page.Attempts[0].ID != ids[1] || page.More {
		t.Fatalf("다음 쪽 %+v, %v", page, err)
	}
	// 거르는 조건마다: 원장을 한 Tx 안에서 바꾸고 그 Tx 에서 읽은 뒤 되감는다(다음 조건은 처음 원장에서).
	q.After, q.Limit = 0, 100
	for _, c := range []struct {
		name string
		sql  string
		args []any
		now  time.Time
		gen  int64
	}{
		{"기한 지남", "", nil, at.Add(90 * time.Second), 0},
		{"대상 닫힘", `UPDATE notification_target SET acked_at = ?, ack_via = 'manual' WHERE account_id = 'a'`, []any{fmtTime(at)}, q.Now, 0},
		{"밖 발송", `UPDATE notification SET ring_by = 'outside' WHERE id = ?`, []any{f.n}, q.Now, 0},
		{"끝난 시도", `UPDATE notification_attempt SET outcome = 'failed', why = 'timeout', settled_at = ? WHERE machine_id = 'm-a'`,
			[]any{fmtTime(at)}, q.Now, 0},
		{"옛 세대 임대", `UPDATE device_report SET gen = gen + 1 WHERE machine_id = 'm-a'`, nil, q.Now, q.Gen + 1},
	} {
		err := s.Tx(ctx, func(tx *Tx) error {
			if c.sql != "" {
				if _, err := tx.tx.ExecContext(ctx, c.sql, c.args...); err != nil {
					return err
				}
			}
			cq := q
			cq.Now = c.now
			if c.gen != 0 {
				cq.Gen = c.gen
			}
			page, err := DeviceAttemptsIn(ctx, tx.tx, cq)
			if err != nil || len(page.Attempts) != 0 {
				t.Errorf("%s: %+v, %v", c.name, page, err)
			}
			return errRewind
		})
		if !errors.Is(err, errRewind) {
			t.Fatalf("%s: %v", c.name, err)
		}
	}
	if page, err := DeviceAttemptsIn(ctx, s.db, q); err != nil || len(page.Attempts) != 2 {
		t.Fatalf("되감은 뒤 %+v, %v", page, err)
	}
	for _, c := range []DeviceAttemptsQuery{
		{Machine: "m-a", Account: "a", Agent: agentX, Gen: 2, Limit: 10, Now: at},
		{Machine: "m-a", Account: "a", Agent: agentY, Gen: 1, Limit: 10, Now: at},
		{Machine: "m1", Account: "a", Agent: agentX, Gen: 1, Limit: 10, Now: at},
	} {
		if _, err := DeviceAttemptsIn(ctx, s.db, c); deviceRefusalCode(err) != model.CodeAgentSuperseded {
			t.Errorf("점유 아닌 조회 %+v: %v", c, err)
		}
	}
	for _, l := range []int{0, model.AttemptsPageMax + 1} {
		if _, err := DeviceAttemptsIn(ctx, s.db, DeviceAttemptsQuery{Machine: "m-a", Account: "a", Agent: agentX, Gen: 1, Limit: l, Now: at}); err == nil {
			t.Errorf("한 쪽 %d 를 받았다", l)
		}
	}
}

// 계획이 다시 볼 쌍은 열린 원장 발송 대상과 planned 가 남은 쌍(대상이 닫혔어도)을 (알림, 계정) 열쇠로 끝까지 읽는다.
func TestPendingPairs(t *testing.T) {
	ctx := context.Background()
	s := newStore(t)
	f := doorbellAccounts(t, s)
	n2 := plantNotification(t, s, "p", "it", "a", "b")
	pgExec(t, s, `UPDATE notification SET ring_by = 'ledger' WHERE id = ?`, n2)
	outside := plantNotification(t, s, "p", "it", "a")
	pgExec(t, s, `UPDATE notification_target SET handled_at = ?, handled_via = 'close' WHERE notification_id = ? AND account_id = 'b'`,
		fmtTime(bellT0), n2)
	mustPlan(t, s, PairKey{Notification: f.n, Account: "a"}, judge.Plan{New: []judge.PlanChoice{choice(1, f.sa)}}, bellT0)
	all := func(q PairScan) []string {
		var out []string
		for {
			page, err := PendingPairsIn(ctx, s.db, q)
			if err != nil {
				t.Fatal(err)
			}
			for _, k := range page {
				out = append(out, fmt.Sprintf("%d/%s", k.Notification, k.Account))
			}
			if len(page) < q.Limit {
				return out
			}
			q.After = page[len(page)-1]
		}
	}
	key := func(n int64, a string) string { return fmt.Sprintf("%d/%s", n, a) }
	if got, want := all(PairScan{Limit: 1}), []string{key(f.n, "a"), key(f.n, "b"), key(n2, "a")}; !slices.Equal(got, want) {
		t.Fatalf("훑기 %v(기대 %v - 밖 발송 %d · planned 없는 닫힌 대상은 빠진다)", got, want, outside)
	}
	if got, want := all(PairScan{Account: "a", Limit: PairScanMax}), []string{key(f.n, "a"), key(n2, "a")}; !slices.Equal(got, want) {
		t.Fatalf("계정 a 대기 쌍 %v(기대 %v)", got, want)
	}
	// planned 가 남은 쌍은 대상이 닫혀도 낸다(그 planned 를 closed 로 끝낼 자리).
	pgExec(t, s, `UPDATE notification_target SET acked_at = ?, ack_via = 'manual' WHERE notification_id = ? AND account_id = 'a'`, fmtTime(bellT0), f.n)
	if got, want := all(PairScan{Account: "a", Limit: PairScanMax}), []string{key(f.n, "a"), key(n2, "a")}; !slices.Equal(got, want) {
		t.Fatalf("닫힌 대상의 planned 쌍 %v(기대 %v)", got, want)
	}
	pgExec(t, s, `UPDATE notification_target SET acked_at = ?, ack_via = 'manual' WHERE notification_id = ? AND account_id = 'a'`, fmtTime(bellT0), n2)
	if got, want := all(PairScan{Account: "a", Limit: PairScanMax}), []string{key(f.n, "a")}; !slices.Equal(got, want) {
		t.Fatalf("planned 없는 닫힌 대상은 빠진다 %v(기대 %v)", got, want)
	}
}

// 알림 목록 항목의 전달 재료는 받는 계정 몫의 시도와 발송 표지다 - 남의 계정 몫 · 남의 알림은 안 싣는다.
func TestNotificationAttempts(t *testing.T) {
	ctx := context.Background()
	s := newStore(t)
	f := doorbellAccounts(t, s)
	mustPlan(t, s, PairKey{Notification: f.n, Account: "a"}, judge.Plan{New: []judge.PlanChoice{choice(1, f.sa), choice(1, f.sx)}}, bellT0)
	mustPlan(t, s, PairKey{Notification: f.n, Account: "b"}, judge.Plan{New: []judge.PlanChoice{choice(1, f.sb)}}, bellT0)
	only := plantNotification(t, s, "p", "it", "b")
	got, err := NotificationAttemptsIn(ctx, s.db, "a", []int64{f.n, only})
	if err != nil || len(got) != 1 || got[f.n].RingBy != model.RingLedger || len(got[f.n].Attempts) != 2 {
		t.Fatalf("계정 a 재료 %+v, %v", got, err)
	}
	for _, a := range got[f.n].Attempts {
		if a.Account != "a" || a.Notification != f.n {
			t.Fatalf("남의 몫이 섞였다: %+v", a)
		}
	}
	if pa := PlanAttemptsOf(got[f.n].Attempts); len(pa) != 2 || pa[0].Session != f.sa.ID || pa[1].Machine != "m-a2" {
		t.Fatalf("판정 재료 %+v", pa)
	}
	if got, err := NotificationAttemptsIn(ctx, s.db, "a", nil); err != nil || len(got) != 0 {
		t.Fatalf("빈 목록 %+v, %v", got, err)
	}
}

// 알림 쓰기(Tx.Notify)의 발송 표지는 요청 문맥의 표지(model.RingOf)다: ledger 면 ring_by ledger 로 적고 커밋 뒤 받는 계정에 계획 신호를 내며,
// 표지가 없거나 모르는 값이면 outside 로 적고 계획 신호가 없다(깨움은 둘 다). 되감긴 Tx 는 신호 0 이다.
func TestNotifyRingBy(t *testing.T) {
	s := newStore(t)
	notifyAccounts(t, s, "p")
	mustItem(t, s, "p", "it")
	pgExec(t, s, `UPDATE item SET created_by = 'a' WHERE project = 'p' AND id = 'it'`)
	sig := listen(t, s)
	notify := func(ctx context.Context, rewind bool) error {
		return s.Tx(ctx, func(x *Tx) error {
			if _, err := x.Notify(NotifyWrite{Project: "p", ItemID: "it", Kind: judge.NotifyComment, Actor: "b"}); err != nil {
				return err
			}
			if rewind {
				return errRewind
			}
			return nil
		})
	}
	for _, c := range []struct {
		name string
		ctx  context.Context
		ring string
		plan []string
	}{
		{"표지 ledger", model.WithRing(context.Background(), model.RingLedger), model.RingLedger, []string{"a"}},
		{"표지 없음", context.Background(), model.RingOutside, nil},
		{"모르는 표지", model.WithRing(context.Background(), "Ledger"), model.RingOutside, nil},
	} {
		if err := notify(c.ctx, false); err != nil {
			t.Fatalf("%s: %v", c.name, err)
		}
		if got := scanStrings(t, s, `SELECT ring_by FROM notification ORDER BY id DESC LIMIT 1`); !slices.Equal(got, []string{c.ring}) {
			t.Errorf("%s: ring_by %v(기대 %s)", c.name, got, c.ring)
		}
		got, _ := sig.take()
		if len(got) != 1 || !slices.Equal(got[0].Wake, []string{"a"}) || !slices.Equal(got[0].Plan, c.plan) {
			t.Errorf("%s: 신호 %+v(기대 깨움 [a] · 계획 %v)", c.name, got, c.plan)
		}
	}
	if err := notify(model.WithRing(context.Background(), model.RingLedger), true); !errors.Is(err, errRewind) {
		t.Fatal(err)
	}
	if got, _ := sig.take(); len(got) != 0 {
		t.Fatalf("되감긴 원장 발송 알림이 신호를 냈다: %+v", got)
	}
}
