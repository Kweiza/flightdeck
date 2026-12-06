package store

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"testing"
	"time"

	"github.com/kweiza/flightdeck/internal/judge"
	"github.com/kweiza/flightdeck/internal/model"
)

// 세션 목록 PUT(Tx.PutDeviceSessions)의 점유 · 번호 · 관측 적용과 받는 세션 후보 읽기(DeviceCandidatesIn)를 잠근다. 세션 소유권
// (CanActOnSession - 남의 세션 403)은 서비스의 몫이라 여기서는 그 재료(Tx.DeviceSessionOwners)가 맞는 기기 · 계정을 내는지만 잰다.

// presence 는 생존 표 둘의 행 그림이다(「쓰기 0」을 재는 앞뒤 대조).
func presence(t *testing.T, s *Store) []string {
	t.Helper()
	return append(scanStrings(t, s, `SELECT 'r ' || machine_id || '/' || agent_id || '/' || run_id || '/' || gen || '/' || seq || '/' ||
		body_sha || '/' || reported_at FROM device_report ORDER BY machine_id`),
		scanStrings(t, s, `SELECT 's ' || machine_id || '/' || session_id || '/' || reg || '/' || coalesce(launch_rel, '-') || '/' ||
		coalesce(attended::text, '-') || '/' || obs_gen || '/' || obs || '/' || observed_at FROM device_session ORDER BY machine_id, session_id`)...)
}

// reportOf 는 기기 하나의 점유 행이다(없으면 nil).
func reportOf(t *testing.T, s *Store, machine string) *judge.DeviceReportRow {
	t.Helper()
	r, err := DeviceReportIn(context.Background(), s.db, machine)
	if err != nil {
		t.Fatal(err)
	}
	return r
}

// observed 는 기기 하나의 관측 행이다(세션 id → 행).
func observed(t *testing.T, s *Store, machine string) map[string]judge.DeviceSessionState {
	t.Helper()
	var out map[string]judge.DeviceSessionState
	if err := s.Tx(context.Background(), func(tx *Tx) error {
		var err error
		out, err = tx.deviceSessionStates(machine)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	return out
}

func TestPutSessions(t *testing.T) {
	ctx := context.Background()
	s := newStore(t)
	f := notifyAccounts(t, s, "p")
	sa2, _, err := s.OpenSessionAs(ctx, "p", "m-a", "/w/a2", "cc-a2", "", model.HarnessClaude, time.Time{})
	if err != nil {
		t.Fatal(err)
	}
	sig := listen(t, s)
	t0 := bellT0
	put := func(req model.DeviceSessionsPut, at time.Time) (model.DeviceSessionsResult, error) {
		return putSessions(s, "m-a", "a", req, at)
	}
	mustPut := func(t *testing.T, req model.DeviceSessionsPut, at time.Time) model.DeviceSessionsResult {
		t.Helper()
		r, err := put(req, at)
		if err != nil {
			t.Fatalf("PUT: %v", err)
		}
		return r
	}
	// refusedPut 은 거절 코드와 「쓰기 0 · 신호 0」을 잰다.
	refusedPut := func(t *testing.T, req model.DeviceSessionsPut, at time.Time, code string) *judge.DeviceRefusal {
		t.Helper()
		before := presence(t, s)
		_, err := put(req, at)
		if deviceRefusalCode(err) != code {
			t.Fatalf("거절 %v(기대 %s)", err, code)
		}
		if got := presence(t, s); !slices.Equal(got, before) {
			t.Fatalf("거절했는데 생존 표가 바뀌었다:\n%v\n→ %v", before, got)
		}
		if got, _ := sig.take(); len(got) != 0 {
			t.Fatalf("거절이 신호를 냈다: %+v", got)
		}
		r, _ := err.(*judge.DeviceRefusal)
		return r
	}
	planSignal := func(t *testing.T, want ...string) {
		t.Helper()
		got, _ := sig.take()
		if len(want) == 0 {
			if len(got) != 0 {
				t.Fatalf("신호 %+v(기대 없음)", got)
			}
			return
		}
		if len(got) != 1 || !slices.Equal(got[0].Plan, want) || len(got[0].WakePlan) != 0 {
			t.Fatalf("신호 %+v(기대 계정 %v 계획 신호 하나)", got, want)
		}
	}

	// ── 차지: 새 행 → 재생 → 뒤 실행(옛 세대 planned 는 superseded) → 옛 실행의 늦은 차지 409 → 다른 agent 는 120초 뒤 넘김.
	res := mustPut(t, chargeReq(agentX, runX1, 4, 1, obsOf(f.sa.ID, regA, 1)), t0)
	if res.Gen != 5 || res.Accepted != 1 || len(res.Unknown) != 0 || res.Unknown == nil || res.AliveS != 120 || res.Stale || res.Unchanged {
		t.Fatalf("새 행 차지 %+v(기대 세대 prev + 1 = 5)", res)
	}
	if r := reportOf(t, s, "m-a"); r.Agent != agentX || r.Run != runX1 || r.Gen != 5 || r.Seq != 1 || !r.ReportedAt.Equal(t0) ||
		r.BodySHA != judge.SessionsPutDigest(chargeReq(agentX, runX1, 4, 1, obsOf(f.sa.ID, regA, 1))) {
		t.Fatalf("점유 행 %+v", r)
	}
	if o := observed(t, s, "m-a")[f.sa.ID]; o.Reg != regA || o.ObsGen != 5 || o.Obs != 1 || !o.ObservedAt.Equal(t0) {
		t.Fatalf("관측 행 %+v", o)
	}
	planSignal(t, "a")

	t.Run("차지 재생은 같은 세대 · 쓰기 0", func(t *testing.T) {
		before := presence(t, s)
		r := mustPut(t, chargeReq(agentX, runX1, 4, 1, obsOf(f.sa.ID, regA, 1)), t0.Add(time.Second))
		if r.Gen != 5 || !r.Unchanged || r.Stale {
			t.Fatalf("재생 %+v", r)
		}
		if !slices.Equal(presence(t, s), before) {
			t.Fatal("재생이 점유 시각 · 관측을 바꿨다")
		}
		planSignal(t)
	})

	t.Run("뒤 실행은 세대를 올리고 옛 세대 planned 를 superseded 로 끝낸다", func(t *testing.T) {
		mustItem(t, s, "p", "it2")
		n := plantNotification(t, s, "p", "it2", "a")
		pgExec(t, s, `UPDATE notification SET ring_by = 'ledger' WHERE id = ?`, n)
		ids := mustPlan(t, s, PairKey{Notification: n, Account: "a"}, judge.Plan{New: []judge.PlanChoice{choice(1, f.sa)}}, t0).IDs
		sig.take()
		at := t0.Add(2 * time.Second)
		r := mustPut(t, chargeReq(agentX, runX2, 5, 1, obsOf(f.sa.ID, regA, 1)), at)
		if r.Gen != 6 || r.Unchanged || r.Stale {
			t.Fatalf("뒤 실행 %+v", r)
		}
		if a := attemptOf(t, s, ids[0]); a.Outcome != model.OutcomeExpired || a.Why != model.WhySuperseded || !a.SettledAt.Equal(at) {
			t.Fatalf("옛 세대 planned %+v", a)
		}
		// 옛 실행의 관측 열쇠는 세대가 달라 새 관측이다(obs 가 같아도 오른다).
		if o := observed(t, s, "m-a")[f.sa.ID]; o.ObsGen != 6 || o.Obs != 1 || !o.ObservedAt.Equal(at) {
			t.Fatalf("새 세대 관측 %+v", o)
		}
		planSignal(t, "a")
	})
	t.Run("옛 실행의 늦은 차지 · 다른 agent 는 120초 안이면 409", func(t *testing.T) {
		at := t0.Add(62 * time.Second) // 점유 시각(t0 + 2초)부터 60초
		r := refusedPut(t, chargeReq(agentX, runX1, 5, 1, obsOf(f.sa.ID, regA, 1)), at, model.CodeAgentConflict)
		if d, ok := r.Current.(model.AgentConflictDetail); !ok || d.RetryAfterS != 60 {
			t.Fatalf("retry_after_s %+v(기대 60)", r.Current)
		}
		refusedPut(t, chargeReq(agentY, runX1, 0, 1, obsOf(f.sa.ID, regA, 1)), at, model.CodeAgentConflict)
	})
	t.Run("다른 agent 는 120초 뒤 넘겨받는다", func(t *testing.T) {
		r := mustPut(t, chargeReq(agentY, runX1, 0, 1, obsOf(f.sa.ID, regA, 1)), t0.Add(122*time.Second))
		if r.Gen != 7 {
			t.Fatalf("넘김 %+v(기대 세대 7)", r)
		}
		planSignal(t, "a")
	})
	t.Run("지금 점유 아닌 목록은 409 superseded", func(t *testing.T) {
		at := t0.Add(123 * time.Second)
		refusedPut(t, holdReq(agentY, runX1, 6, 2, obsOf(f.sa.ID, regA, 1)), at, model.CodeAgentSuperseded)
		refusedPut(t, holdReq(agentX, runX1, 7, 2, obsOf(f.sa.ID, regA, 1)), at, model.CodeAgentSuperseded)
		refusedPut(t, holdReq(agentY, runX2, 7, 2, obsOf(f.sa.ID, regA, 1)), at, model.CodeAgentSuperseded)
		if _, err := putSessions(s, "m-b", "b", holdReq(agentX, runX1, 1, 1, obsOf(f.sb.ID, regA, 1)), at); deviceRefusalCode(err) !=
			model.CodeAgentSuperseded {
			t.Fatalf("점유 없는 기기의 유지 목록: %v", err)
		}
	})

	// ── 같은 세대(7) 안의 번호 · 관측.
	t7 := t0.Add(200 * time.Second)
	mustPut(t, holdReq(agentY, runX1, 7, 5, obsOf(f.sa.ID, regA, 3)), t7)
	planSignal(t, "a")
	t.Run("옛 번호는 stale - 점유 시각 · 생존 불변", func(t *testing.T) {
		before := presence(t, s)
		r := mustPut(t, holdReq(agentY, runX1, 7, 4, obsOf(f.sa.ID, regA, 9), obsOf(sa2.ID, regA, 1)), t7.Add(10*time.Second))
		if !r.Stale || r.Unchanged || r.Gen != 7 {
			t.Fatalf("옛 번호 %+v", r)
		}
		if !slices.Equal(presence(t, s), before) {
			t.Fatal("stale 이 생존 표를 바꿨다")
		}
		planSignal(t)
	})
	t.Run("같은 번호 · 같은 본문은 unchanged, 다른 본문은 409", func(t *testing.T) {
		before := presence(t, s)
		r := mustPut(t, holdReq(agentY, runX1, 7, 5, obsOf(f.sa.ID, regA, 3)), t7.Add(10*time.Second))
		if !r.Unchanged || r.Stale || !slices.Equal(presence(t, s), before) {
			t.Fatalf("같은 번호 · 같은 본문 %+v", r)
		}
		planSignal(t)
		refusedPut(t, holdReq(agentY, runX1, 7, 5, obsOf(f.sa.ID, regA, 4)), t7.Add(10*time.Second), model.CodeSeqConflict)
	})
	t.Run("65 개는 400 too_many_sessions 쓰기 0", func(t *testing.T) {
		var many []model.DeviceSessionObs
		for i := range model.DeviceSessionsMax + 1 {
			many = append(many, obsOf(fmt.Sprintf("s%02d", i), regA, 1))
		}
		refusedPut(t, holdReq(agentY, runX1, 7, 6, many...), t7, model.CodeTooManySessions)
		refusedPut(t, holdReq(agentY, runX1, 7, 6, obsOf(f.sa.ID, "zz", 1)), t7, model.CodeBadSessions)
	})
	t.Run("같은 세대의 obs 되감김은 400 쓰기 0 - 되감긴 세션만 짚는다", func(t *testing.T) {
		r := refusedPut(t, holdReq(agentY, runX1, 7, 6, obsOf(f.sa.ID, regA, 2), obsOf(sa2.ID, regA, 1)), t7, model.CodeBadSessions)
		if d, ok := r.Current.(model.SessionsDetail); !ok || !slices.Equal(d.Sessions, []string{f.sa.ID}) {
			t.Fatalf("되감김이 짚은 세션 %v(기대 %s)", r.Current, f.sa.ID)
		}
	})
	t.Run("관측 오름은 observed_at 을 서버 지금으로 · 캐시 재전송은 그대로", func(t *testing.T) {
		at := t7.Add(30 * time.Second)
		mustPut(t, holdReq(agentY, runX1, 7, 6, obsOf(f.sa.ID, regA, 3)), at) // 같은 열쇠 - 캐시
		if o := observed(t, s, "m-a")[f.sa.ID]; o.Obs != 3 || !o.ObservedAt.Equal(t7) {
			t.Fatalf("캐시 재전송이 관측을 바꿨다: %+v", o)
		}
		if r := reportOf(t, s, "m-a"); r.Seq != 6 || !r.ReportedAt.Equal(at) {
			t.Fatalf("적용한 목록의 번호 · 시각 %+v", r)
		}
		planSignal(t) // 구성원 · 관측 · 세대가 그대로면 계획 신호가 없다
		at2 := at.Add(30 * time.Second)
		mustPut(t, holdReq(agentY, runX1, 7, 7, obsOf(f.sa.ID, regA, 4)), at2)
		if o := observed(t, s, "m-a")[f.sa.ID]; o.Obs != 4 || !o.ObservedAt.Equal(at2) {
			t.Fatalf("관측 오름 %+v", o)
		}
		planSignal(t, "a")
	})
	t.Run("없는 세션은 unknown 으로 돌려주고 안 적는다", func(t *testing.T) {
		r := mustPut(t, holdReq(agentY, runX1, 7, 8, obsOf(f.sa.ID, regA, 4), obsOf("nope", regA, 1), obsOf(sa2.ID, regA, 1)),
			t7.Add(90*time.Second))
		if r.Accepted != 2 || !slices.Equal(r.Unknown, []string{"nope"}) {
			t.Fatalf("unknown %+v", r)
		}
		got := observed(t, s, "m-a")
		if _, ok := got["nope"]; ok || len(got) != 2 {
			t.Fatalf("관측 행 %v", got)
		}
		planSignal(t, "a") // 구성원이 늘었다
	})
	t.Run("관측 칸: 생략은 그대로 · null 은 비움 · reg 바뀜은 통째", func(t *testing.T) {
		at := t7.Add(100 * time.Second)
		set := func(o model.DeviceSessionObs, rel model.OptString, att model.OptBool) model.DeviceSessionObs {
			o.LaunchRel, o.Attended = rel, att
			return o
		}
		on := model.OptBool{Set: true, V: true}
		sub := model.OptString{Set: true, V: "sub"}
		check := func(t *testing.T, rel string, att string) {
			t.Helper()
			o := observed(t, s, "m-a")[sa2.ID]
			gotRel, gotAtt := "-", "-"
			if o.LaunchRel != nil {
				gotRel = *o.LaunchRel
			}
			if o.Attended != nil {
				gotAtt = fmt.Sprint(*o.Attended)
			}
			if gotRel != rel || gotAtt != att {
				t.Fatalf("launch_rel %q attended %q(기대 %q %q)", gotRel, gotAtt, rel, att)
			}
		}
		mustPut(t, holdReq(agentY, runX1, 7, 9, obsOf(f.sa.ID, regA, 4), set(obsOf(sa2.ID, regA, 1), sub, on)), at)
		check(t, "sub", "true")
		mustPut(t, holdReq(agentY, runX1, 7, 10, obsOf(f.sa.ID, regA, 4), obsOf(sa2.ID, regA, 1)), at)
		check(t, "sub", "true")
		mustPut(t, holdReq(agentY, runX1, 7, 11, obsOf(f.sa.ID, regA, 4), set(obsOf(sa2.ID, regA, 1), model.OptString{Set: true, Null: true},
			model.OptBool{})), at)
		check(t, "-", "true")
		mustPut(t, holdReq(agentY, runX1, 7, 12, obsOf(f.sa.ID, regA, 4), set(obsOf(sa2.ID, regA, 2), sub, on)), at)
		check(t, "sub", "true")
		mustPut(t, holdReq(agentY, runX1, 7, 13, obsOf(f.sa.ID, regA, 4), obsOf(sa2.ID, regB, 3)), at)
		check(t, "-", "-")
		sig.take()
	})
	t.Run("빠진 세션은 관측 행을 지우고 그 planned 의 계정에 계획 신호", func(t *testing.T) {
		mustItem(t, s, "p", "it3")
		nb := plantNotification(t, s, "p", "it3", "b")
		pgExec(t, s, `UPDATE notification SET ring_by = 'ledger' WHERE id = ?`, nb)
		// 계정 b 몫의 시도가 m-a 의 세션 sa2 에 걸린 원장(계정 경계는 계획의 몫이다 - 여기서는 철회가 그 계정도 깨우는지만 잰다).
		mustPlan(t, s, PairKey{Notification: nb, Account: "b"}, judge.Plan{New: []judge.PlanChoice{{Round: 1, Rung: 1, Session: sa2.ID,
			Machine: "m-a"}}}, t7)
		sig.take()
		mustPut(t, holdReq(agentY, runX1, 7, 14, obsOf(f.sa.ID, regA, 4)), t7.Add(110*time.Second))
		if got := observed(t, s, "m-a"); len(got) != 1 {
			t.Fatalf("빠진 세션의 관측 행이 남았다: %v", got)
		}
		planSignal(t, "a", "b")
	})
	t.Run("남의 계정 세션은 원장에 없는 세션처럼 unknown · 안 적는다", func(t *testing.T) {
		r := mustPut(t, holdReq(agentY, runX1, 7, 15, obsOf(f.sa.ID, regA, 4), obsOf(f.sb.ID, regA, 1)), t7.Add(115*time.Second))
		if r.Accepted != 1 || !slices.Equal(r.Unknown, []string{f.sb.ID}) {
			t.Fatalf("남의 계정 세션 %+v(기대 unknown)", r)
		}
		if got := observed(t, s, "m-a"); len(got) != 1 || got[f.sa.ID].Obs != 4 {
			t.Fatalf("관측 행 %v", got)
		}
		planSignal(t)
	})
	t.Run("같은 계정 남의 기기 세션은 소유권 관문을 안 지난 호출이라 오류 · 쓰기 0", func(t *testing.T) {
		addDevice(t, s, "m-a2", "a", true)
		other, _, err := s.OpenSessionAs(ctx, "p", "m-a2", "/w/x", "cc-x", "", model.HarnessClaude, time.Time{})
		if err != nil {
			t.Fatal(err)
		}
		before := presence(t, s)
		if _, err := put(holdReq(agentY, runX1, 7, 16, obsOf(other.ID, regA, 1)), t7.Add(120*time.Second)); err == nil ||
			deviceRefusalCode(err) != "" {
			t.Fatalf("남의 기기 세션: %v", err)
		}
		if !slices.Equal(presence(t, s), before) {
			t.Fatal("오류가 생존 표를 바꿨다")
		}
		planSignal(t)
	})
	t.Run("되감긴 Tx 는 쓰기 0 · 신호 0", func(t *testing.T) {
		before := presence(t, s)
		err := s.Tx(ctx, func(tx *Tx) error {
			if _, err := tx.PutDeviceSessions(DevicePut{Machine: "m-a", Account: "a", At: t7.Add(130 * time.Second),
				Req: holdReq(agentY, runX1, 7, 16, obsOf(f.sa.ID, regA, 9), obsOf(sa2.ID, regA, 1))}); err != nil {
				return err
			}
			return errRewind
		})
		if !errors.Is(err, errRewind) || !slices.Equal(presence(t, s), before) {
			t.Fatalf("되감기: %v", err)
		}
		planSignal(t)
	})
	t.Run("생존 창은 서버 시계로 잰다", func(t *testing.T) {
		at := time.Date(2026, 12, 1, 21, 4, 5, 123456789, time.FixedZone("x", 9*3600))
		mustPut(t, holdReq(agentY, runX1, 7, 17, obsOf(f.sa.ID, regA, 10)), at)
		o, r := observed(t, s, "m-a")[f.sa.ID], reportOf(t, s, "m-a")
		want := at.UTC().Truncate(time.Microsecond)
		if !o.ObservedAt.Equal(want) || !r.ReportedAt.Equal(want) || o.ObservedAt.Location() != time.UTC {
			t.Fatalf("observed_at %v · reported_at %v(기대 서버 지금 %v)", o.ObservedAt, r.ReportedAt, want)
		}
		sig.take()
	})
	t.Run("세션 소유 재료는 그 계정 세션의 기기 · 계정이다 - 남의 계정 · 없는 세션은 빠진다", func(t *testing.T) {
		owners := func(account string) map[string]DeviceSessionOwner {
			var got map[string]DeviceSessionOwner
			if err := s.Tx(ctx, func(tx *Tx) error {
				var err error
				got, err = tx.DeviceSessionOwners(account, []string{f.sa.ID, f.sb.ID, "nope"})
				return err
			}); err != nil {
				t.Fatal(err)
			}
			return got
		}
		if got := owners("a"); len(got) != 1 || got[f.sa.ID].Session.MachineID != "m-a" || got[f.sa.ID].Account != "a" {
			t.Fatalf("계정 a 의 세션 소유 재료 %+v", got)
		}
		if got := owners("b"); len(got) != 1 || got[f.sb.ID].Session.MachineID != "m-b" || got[f.sb.ID].Account != "b" {
			t.Fatalf("계정 b 의 세션 소유 재료 %+v", got)
		}
		if got := owners(""); len(got) != 0 {
			t.Fatalf("계정 없는 물음 %+v", got)
		}
	})
}

// 받는 세션 후보는 계정 · 기기 경계(관측 행 · 세션 계정 = 대상 계정 · 기기 안 철회 · 세션 done 아님) 안에서 서버 시계로 살아 있는(관측 +
// 120초 안) 세션 가운데 범위(프로젝트 · 직접 키 · 정확한 (기기, cc))에 드는 것을 세션 id 순으로 낸다.
func TestDeviceCandidates(t *testing.T) {
	ctx := context.Background()
	s := newStore(t)
	f := doorbellAccounts(t, s)
	ids := func(t *testing.T, q DeviceCandidateQuery) []string {
		t.Helper()
		if q.Now.IsZero() {
			q.Now = bellT0.Add(time.Second)
		}
		cs, err := DeviceCandidatesIn(ctx, s.db, q)
		if err != nil {
			t.Fatal(err)
		}
		var out []string
		for _, c := range cs {
			if c.Account != q.Account || c.Obs.Reg != regA || c.Obs.ObsGen != 1 || c.Obs.Obs != 1 || !c.Obs.ObservedAt.Equal(bellT0) {
				t.Fatalf("후보 %+v", c)
			}
			out = append(out, c.Session.ID)
		}
		return out
	}
	sorted := func(v ...string) []string { slices.Sort(v); return v }
	if got, want := ids(t, DeviceCandidateQuery{Account: "a", Project: "p"}), sorted(f.sa.ID, f.sa2.ID, f.sx.ID); !slices.Equal(got, want) {
		t.Fatalf("프로젝트 범위 %v(기대 %v)", got, want)
	}
	if got := ids(t, DeviceCandidateQuery{Account: "a", Sessions: []string{f.sa.ID, f.sb.ID}}); !slices.Equal(got, []string{f.sa.ID}) {
		t.Fatalf("직접 키 %v(남의 계정 세션은 빠진다)", got)
	}
	if got := ids(t, DeviceCandidateQuery{Account: "a", Pairs: []MachineCC{{Machine: "m-a", CC: "cc-a2"}, {Machine: "m-a", CC: "cc-x"}}}); !slices.Equal(got,
		[]string{f.sa2.ID}) {
		t.Fatalf("정확한 (기기, cc) %v", got)
	}
	if got := ids(t, DeviceCandidateQuery{Account: "a", Project: "zz"}); len(got) != 0 {
		t.Fatalf("다른 프로젝트 %v", got)
	}
	if got := ids(t, DeviceCandidateQuery{Account: "a"}); len(got) != 0 {
		t.Fatalf("범위 없음 %v", got)
	}
	// 생존은 서버 시계로 먼저 거른다: 관측 + 120초 그 순간까지는 살아 있고, 그 뒤는 후보가 아니다.
	if got, want := ids(t, DeviceCandidateQuery{Account: "a", Project: "p", Now: bellT0.Add(120 * time.Second)}), sorted(f.sa.ID, f.sa2.ID, f.sx.ID); !slices.Equal(got, want) {
		t.Fatalf("생존 창 끝 순간 %v(기대 %v)", got, want)
	}
	if got := ids(t, DeviceCandidateQuery{Account: "a", Project: "p", Now: bellT0.Add(120*time.Second + time.Microsecond)}); len(got) != 0 {
		t.Fatalf("생존 창 뒤 후보 %v", got)
	}
	// 오래된 관측은 상한(DoorbellCandidateMax)에 안 센다 - 살아 있는 후보만 센다.
	stale := fmtTime(bellT0.Add(-time.Hour))
	pgExec(t, s, `INSERT INTO session(id, project, machine_id, worktree, cc_session_id, state, opened_at)
		SELECT 'old-' || lpad(g::text, 4, '0'), 'p', 'm-a', '/w/old' || g, 'cc-old' || g, 'active', ? FROM generate_series(1, ?) g`,
		stale, DoorbellCandidateMax+1)
	pgExec(t, s, `INSERT INTO device_session(machine_id, session_id, reg, obs_gen, obs, observed_at)
		SELECT 'm-a', id, ?, 1, 1, ? FROM session WHERE id LIKE 'old-%'`, regA, stale)
	if got, want := ids(t, DeviceCandidateQuery{Account: "a", Project: "p"}), sorted(f.sa.ID, f.sa2.ID, f.sx.ID); !slices.Equal(got, want) {
		t.Fatalf("오래된 관측 %d 개 뒤 후보 %v(기대 %v)", DoorbellCandidateMax+1, got, want)
	}
	if _, err := DeviceCandidatesIn(ctx, s.db, DeviceCandidateQuery{Account: "a", Project: "p"}); err == nil {
		t.Fatal("서버 지금 없는 후보 읽기를 받았다")
	}
	pgExec(t, s, `UPDATE machine SET revoked_at = ? WHERE id = 'm-a2'`, fmtTime(bellT0))
	pgExec(t, s, `UPDATE session SET state = 'done' WHERE id = ?`, f.sa2.ID)
	if got := ids(t, DeviceCandidateQuery{Account: "a", Project: "p"}); !slices.Equal(got, []string{f.sa.ID}) {
		t.Fatalf("철회 기기 · done 세션을 뺀 뒤 %v", got)
	}
	if got := ids(t, DeviceCandidateQuery{Account: "b", Project: "p"}); !slices.Equal(got, []string{f.sb.ID}) {
		t.Fatalf("계정 b %v", got)
	}
}
