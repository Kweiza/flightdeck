package judge

import (
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/kweiza/flightdeck/internal/model"
)

// 초인종 계획 표. 알림은 planT0 에 났다. 세션 s 의 기계는 "m-" + s 이고, 시도의 HolderGen 은 판정에 안 쓰여 1 로 둔다.
// 단정은 셋을 따로 한다: 시도 행(끝내기 · 재임대 · 새 시도 · skipped 의 줄), 다음 때(WakeAt), 상태.

var planT0 = time.Date(2026, 3, 1, 9, 0, 0, 0, time.UTC)

func planAt(d time.Duration) time.Time { return planT0.Add(d) }

func planRung(n int, ids ...string) Rung {
	r := Rung{Rung: n, Name: RungNames[n], Sessions: []RungSession{}}
	for _, id := range ids {
		r.Sessions = append(r.Sessions, RungSession{SessionID: id})
	}
	return r
}

// planLives 는 경계 안 · 목록에 있는 세션들이다(세션 id → 관측 때).
func planLives(obs map[string]time.Time) map[string]PlanSession {
	out := map[string]PlanSession{}
	for s, at := range obs {
		out[s] = PlanSession{Machine: "m-" + s, ObservedAt: at, InBounds: true}
	}
	return out
}

// planHeld 는 leased 에 임대한 planned 시도다(기한 = leased + 90초).
func planHeld(id int64, round, rung int, s string, lease int64, leased time.Time) PlanAttempt {
	return PlanAttempt{ID: id, Round: round, Rung: rung, Session: s, Machine: "m-" + s, Lease: lease, HolderGen: 1,
		LeasedAt: leased, ExpiresAt: leased.Add(attemptLease)}
}

// planEnd 는 a 를 끝값 outcome(까닭 why)으로 settled 에 끝낸 시도다.
func planEnd(a PlanAttempt, outcome, why string, settled time.Time) PlanAttempt {
	a.Outcome, a.Why, a.SettledAt = outcome, why, settled
	return a
}

func planIn(now time.Time, ladder []Rung, lives map[string]PlanSession, atts ...PlanAttempt) PlanInput {
	return PlanInput{Now: now, Target: PlanTarget{CreatedAt: planT0}, Attempts: atts, Ladder: ladder, Sessions: lives}
}

// planRows 는 계획의 쓸 행을 적용 순서(Expire → Relet → New → Skip)로 한 줄에 접는다.
func planRows(p Plan) string {
	var parts []string
	for _, e := range p.Expire {
		parts = append(parts, fmt.Sprintf("expire %d %s", e.ID, e.Why))
	}
	for _, c := range p.Relet {
		parts = append(parts, fmt.Sprintf("relet %d r%d/%d %s@%s", c.ID, c.Round, c.Rung, c.Session, c.Machine))
	}
	for _, c := range p.New {
		parts = append(parts, fmt.Sprintf("new %d r%d/%d %s@%s", c.ID, c.Round, c.Rung, c.Session, c.Machine))
	}
	if c := p.Skip; c != nil {
		parts = append(parts, fmt.Sprintf("skip %d r%d/%d %s@%s", c.ID, c.Round, c.Rung, c.Session, c.Machine))
	}
	return strings.Join(parts, "; ")
}

func planCheck(t *testing.T, what string, p Plan, rows string, state PlanState, wake time.Time) {
	t.Helper()
	if got := planRows(p); got != rows {
		t.Errorf("%s: 시도 행\n got %q\nwant %q", what, got, rows)
	}
	if !p.WakeAt.Equal(wake) {
		t.Errorf("%s: 다음 때 got %v want %v", what, p.WakeAt, wake)
	}
	if p.State != state {
		t.Errorf("%s: 상태 got %q want %q", what, p.State, state)
	}
	if p.HasWrites() != (rows != "") {
		t.Errorf("%s: HasWrites = %v, 행 %q", what, p.HasWrites(), rows)
	}
}

func TestPlanNext(t *testing.T) {
	none := time.Time{}
	lease := attemptLease

	t.Run("FirstRound", func(t *testing.T) {
		// 시도가 없으면 첫 회차의 첫 칸 세션 전부에 새 시도를 낸다(아래 칸은 안 건드린다). 다음 때는 임대 기한과 각 세션의 생존 끝 가운데 이른 때.
		now := planAt(time.Minute)
		ladder := []Rung{planRung(1, "s1", "s2"), planRung(2, "s3")}
		lives := planLives(map[string]time.Time{"s1": now.Add(-100 * time.Second), "s2": now, "s3": now})
		p := PlanNext(planIn(now, ladder, lives))
		planCheck(t, "첫 칸", p, "new 0 r1/1 s1@m-s1; new 0 r1/1 s2@m-s2", PlanRinging, now.Add(20*time.Second+time.Microsecond))

		// 첫 칸 세션이 모두 살아 있지 않으면 다음 칸이다.
		lives = planLives(map[string]time.Time{"s1": now.Add(-121 * time.Second), "s3": now})
		p = PlanNext(planIn(now, ladder, lives))
		planCheck(t, "첫 칸 죽음", p, "new 0 r1/2 s3@m-s3", PlanRinging, now.Add(lease))
	})

	t.Run("FailedNextRung", func(t *testing.T) {
		// 첫 칸 세션이 failed 이고 그 뒤 새 관측이 없으면 같은 회차의 다음 칸으로 간다.
		l := planAt(time.Minute)
		a1 := planEnd(planHeld(1, 1, 1, "s1", 1, l), model.OutcomeFailed, model.WhyDeadNoSocket, l.Add(2*time.Second))
		now := l.Add(3 * time.Second)
		lives := planLives(map[string]time.Time{"s1": l.Add(-5 * time.Second), "s2": now})
		p := PlanNext(planIn(now, []Rung{planRung(1, "s1"), planRung(2, "s2")}, lives, a1))
		planCheck(t, "다음 칸", p, "new 0 r1/2 s2@m-s2", PlanRinging, now.Add(lease))

		// 다음 칸이 없으면 전달 대기(타이머 없음).
		p = PlanNext(planIn(now, []Rung{planRung(1, "s1")}, lives, a1))
		planCheck(t, "다음 칸 없음", p, "", PlanIdle, none)
	})

	t.Run("FreshBeforeRelease", func(t *testing.T) {
		// 위 칸의 failed 가 새 관측으로 다시 낼 수 있어도, 아래 칸에 새것이 있으면 아래 칸이 먼저다.
		l := planAt(time.Minute)
		s := l.Add(2 * time.Second)
		a1 := planEnd(planHeld(1, 1, 1, "s1", 1, l), model.OutcomeFailed, model.WhyDeadRefused, s)
		now := s.Add(6 * time.Second)
		ladder := []Rung{planRung(1, "s1"), planRung(2, "s2")}
		lives := planLives(map[string]time.Time{"s1": s.Add(5 * time.Second), "s2": now})
		p := PlanNext(planIn(now, ladder, lives, a1))
		planCheck(t, "새것 먼저", p, "new 0 r1/2 s2@m-s2", PlanRinging, now.Add(lease))

		// 새것이 없으면 그 밖 다시가 있는 첫 칸이다.
		delete(lives, "s2")
		p = PlanNext(planIn(now, ladder, lives, a1))
		planCheck(t, "새것 없음", p, "relet 1 r1/1 s1@m-s1", PlanRinging, now.Add(lease))
	})

	t.Run("SupersededRelease", func(t *testing.T) {
		// 점유가 바뀌어 잘린(superseded) 시도는 새 관측이 있으면 새것과 같은 앞자리라 위 칸이 먼저 다시 간다.
		l := planAt(time.Minute)
		settled := l.Add(90 * time.Second)
		obs := settled.Add(5 * time.Second)
		now := obs.Add(time.Second)
		ladder := []Rung{planRung(1, "s1"), planRung(2, "s2")}
		lives := planLives(map[string]time.Time{"s1": obs, "s2": now})
		sup := planEnd(planHeld(1, 1, 1, "s1", 1, l), model.OutcomeExpired, model.WhySuperseded, settled)
		p := PlanNext(planIn(now, ladder, lives, sup))
		planCheck(t, "superseded 다시", p, "relet 1 r1/1 s1@m-s1", PlanRinging, now.Add(lease))

		// 같은 꼴이어도 기한(lease)으로 끝난 것은 새것 뒤다.
		byLease := planEnd(planHeld(1, 1, 1, "s1", 1, l), model.OutcomeExpired, model.WhyLease, settled)
		p = PlanNext(planIn(now, ladder, lives, byLease))
		planCheck(t, "lease 는 새것 뒤", p, "new 0 r1/2 s2@m-s2", PlanRinging, now.Add(lease))

		// superseded 라도 새 실행이 실제로 재지 않았으면(임대 뒤 관측 없음) 다시 가지 않는다.
		lives["s1"] = PlanSession{Machine: "m-s1", ObservedAt: l.Add(-time.Second), InBounds: true}
		p = PlanNext(planIn(l.Add(100*time.Second), ladder, lives, sup))
		planCheck(t, "관측 없는 superseded", p, "new 0 r1/2 s2@m-s2", PlanRinging, l.Add(100*time.Second).Add(lease))
	})

	t.Run("CachedObsNoRelease", func(t *testing.T) {
		// 캐시 재전송은 observed_at 을 올리지 않는다 - failed 의 끝난 때보다 뒤의 실제 관측이 없으면 다시 내지 않는다.
		l := planAt(time.Minute)
		s := l.Add(2 * time.Second)
		a1 := planEnd(planHeld(1, 1, 1, "s1", 1, l), model.OutcomeFailed, model.WhyTimeout, s)
		now := s.Add(30 * time.Second)
		ladder := []Rung{planRung(1, "s1")}
		for _, c := range []struct {
			name string
			obs  time.Time
			rows string
			st   PlanState
			wake time.Time
		}{
			{"끝나기 전 관측", s.Add(-time.Second), "", PlanIdle, none},
			{"끝난 때와 같은 관측", s, "", PlanIdle, none},
			{"끝난 뒤 관측", s.Add(time.Microsecond), "relet 1 r1/1 s1@m-s1", PlanRinging, now.Add(lease)},
		} {
			p := PlanNext(planIn(now, ladder, planLives(map[string]time.Time{"s1": c.obs}), a1))
			planCheck(t, c.name, p, c.rows, c.st, c.wake)
		}
	})

	t.Run("ExpiredNeedsObsAfterLease", func(t *testing.T) {
		// 기한으로 끝난 시도는 임대를 낸 때보다 뒤의 관측이 있어야 다시 낸다(끝난 때가 아니다).
		l := planAt(time.Minute)
		a1 := planHeld(1, 1, 1, "s1", 1, l)
		now := l.Add(lease)
		ladder := []Rung{planRung(1, "s1")}
		p := PlanNext(planIn(now, ladder, planLives(map[string]time.Time{"s1": l.Add(-time.Second)}), a1))
		planCheck(t, "임대 전 관측", p, "expire 1 lease", PlanIdle, none)
		p = PlanNext(planIn(now, ladder, planLives(map[string]time.Time{"s1": l}), a1))
		planCheck(t, "임대 때 관측", p, "expire 1 lease", PlanIdle, none)
		obs := l.Add(time.Second)
		p = PlanNext(planIn(now, ladder, planLives(map[string]time.Time{"s1": obs}), a1))
		planCheck(t, "임대 뒤 관측", p, "expire 1 lease; relet 1 r1/1 s1@m-s1", PlanRinging, obs.Add(120*time.Second+time.Microsecond))
	})

	t.Run("WithdrawnLapsedNow", func(t *testing.T) {
		// 기한 전이라도 목록에서 빠진 세션은 withdrawn, 생존이 끊긴 · 경계 밖 세션은 lapsed 로 지금 끝내고 같은 계획에서 다음 칸으로 간다.
		l := planAt(time.Minute)
		now := l.Add(10 * time.Second)
		lives := planLives(map[string]time.Time{"s2": now.Add(-121 * time.Second), "s3": now})
		lives["s4"] = PlanSession{Machine: "m-s4", ObservedAt: now, InBounds: false}
		ladder := []Rung{planRung(1, "s1", "s2", "s4"), planRung(2, "s3")}
		p := PlanNext(planIn(now, ladder, lives, planHeld(1, 1, 1, "s1", 1, l), planHeld(2, 1, 1, "s2", 1, l), planHeld(3, 1, 1, "s4", 1, l)))
		planCheck(t, "철회 · 끊김", p, "expire 1 withdrawn; expire 2 lapsed; expire 3 lapsed; new 0 r1/2 s3@m-s3", PlanRinging, now.Add(lease))
	})

	t.Run("Boundary90And120", func(t *testing.T) {
		l := planAt(time.Minute)
		a1 := planHeld(1, 1, 1, "s1", 1, l)
		ladder := []Rung{planRung(1, "s1")}
		before := planLives(map[string]time.Time{"s1": l.Add(-time.Second)})

		// 임대 기한: 지금 ≥ expires_at 이면 끝, 1µs 전이면 기다린다(다음 때 = 기한).
		p := PlanNext(planIn(l.Add(lease-time.Microsecond), ladder, before, a1))
		planCheck(t, "기한 1µs 전", p, "", PlanWaiting, l.Add(lease))
		p = PlanNext(planIn(l.Add(lease), ladder, before, a1))
		planCheck(t, "기한", p, "expire 1 lease", PlanIdle, none)

		// 생존: 지금 - 관측 ≤ 120초면 살아 있다(다음 때 = 생존이 처음 끝난 때 - 관측 + 120초 + 1µs), 넘으면 lapsed.
		now := l.Add(30 * time.Second)
		p = PlanNext(planIn(now, ladder, planLives(map[string]time.Time{"s1": now.Add(-120 * time.Second)}), a1))
		planCheck(t, "관측 120초", p, "", PlanWaiting, now.Add(time.Microsecond))
		p = PlanNext(planIn(now, ladder, planLives(map[string]time.Time{"s1": now.Add(-120*time.Second - time.Microsecond)}), a1))
		planCheck(t, "관측 120초 + 1µs", p, "expire 1 lapsed", PlanIdle, none)

		// 새것도 같은 생존 경계다.
		p = PlanNext(planIn(now, ladder, planLives(map[string]time.Time{"s1": now.Add(-120 * time.Second)})))
		planCheck(t, "새것 120초", p, "new 0 r1/1 s1@m-s1", PlanRinging, now.Add(time.Microsecond))
		p = PlanNext(planIn(now, ladder, planLives(map[string]time.Time{"s1": now.Add(-120*time.Second - time.Microsecond)})))
		planCheck(t, "새것 120초 + 1µs", p, "", PlanIdle, none)
	})

	t.Run("SameSessionReturns", func(t *testing.T) {
		// failed 세션이 새 관측으로 돌아오면 같은 id 를 다시 임대한다(새 행 없음 - 회차 · 세션마다 한 행).
		l := planAt(time.Minute)
		s := l.Add(time.Second)
		obs := s.Add(10 * time.Second)
		now := obs.Add(time.Second)
		ladder := []Rung{planRung(1, "s1")}
		lives := planLives(map[string]time.Time{"s1": obs})
		for _, n := range []int64{1, 3, 9} {
			a1 := planEnd(planHeld(1, 1, 1, "s1", n, l), model.OutcomeFailed, model.WhyDeadNoSocket, s)
			p := PlanNext(planIn(now, ladder, lives, a1))
			planCheck(t, fmt.Sprintf("lease %d", n), p, "relet 1 r1/1 s1@m-s1", PlanRinging, now.Add(lease))
		}
	})

	t.Run("ActorAfterRung", func(t *testing.T) {
		// 행동한 세션은 칸을 고른 뒤에 뺀다 - 같은 칸의 다른 세션만 울리고 아래 칸으로 넘어가지 않는다.
		now := planAt(time.Minute)
		ladder := []Rung{planRung(1, "s2", "sa"), planRung(2, "s3")}
		in := planIn(now, ladder, planLives(map[string]time.Time{"sa": now, "s2": now, "s3": now}))
		in.ActorSession = "sa"
		planCheck(t, "같은 칸", PlanNext(in), "new 0 r1/1 s2@m-s2", PlanRinging, now.Add(lease))

		// 행동한 세션이 살아 있지 않으면 그 칸의 후보가 아니다 - 다음 칸으로 간다.
		in = planIn(now, []Rung{planRung(1, "sa"), planRung(2, "s3")}, planLives(map[string]time.Time{"sa": now.Add(-121 * time.Second), "s3": now}))
		in.ActorSession = "sa"
		planCheck(t, "죽은 행동 세션", PlanNext(in), "new 0 r1/2 s3@m-s3", PlanRinging, now.Add(lease))
	})

	t.Run("ActorOnlySkipped", func(t *testing.T) {
		// 고른 칸의 후보가 행동한 세션뿐이면 skipped(actor) 한 줄로 끝낸다(아래 칸 안 감, 타이머 없음).
		now := planAt(time.Minute)
		ladder := []Rung{planRung(1, "sa"), planRung(2, "s3")}
		lives := planLives(map[string]time.Time{"sa": now, "s3": now})
		in := planIn(now, ladder, lives)
		in.ActorSession = "sa"
		planCheck(t, "행동 세션뿐", PlanNext(in), "skip 0 r1/1 sa@m-sa", PlanDone, none)

		// 그 skipped 가 원장에 있으면 다음 계획은 쓸 것 없이 끝이다.
		skipped := planEnd(planHeld(1, 1, 1, "sa", 1, now), model.OutcomeSkipped, model.WhyActor, now)
		in = planIn(now.Add(time.Minute), ladder, planLives(map[string]time.Time{"sa": now.Add(time.Minute), "s3": now.Add(time.Minute)}), skipped)
		in.ActorSession = "sa"
		planCheck(t, "skipped 뒤", PlanNext(in), "", PlanDone, none)
	})

	t.Run("RepeatFromFirstSettled", func(t *testing.T) {
		// 다음 회차는 delivered · unknown 가운데 가장 이른 settled_at + 15분이다(앞선 failed 는 기준이 아니다, 늦은 delivered 도 아니다).
		l := planAt(5 * time.Second)
		atts := []PlanAttempt{
			planEnd(planHeld(1, 1, 1, "s1", 1, l), model.OutcomeFailed, model.WhyDeadNoSocket, planAt(10*time.Second)),
			planEnd(planHeld(2, 1, 1, "s2", 1, l), model.OutcomeUnknown, model.WhyWriteBroken, planAt(20*time.Second)),
			planEnd(planHeld(3, 1, 1, "s3", 1, l), model.OutcomeDelivered, "", planAt(30*time.Second)),
		}
		next := planAt(20*time.Second + DoorbellRepeatAfter)
		ladder := []Rung{planRung(1, "s1", "s2", "s3")}
		lives := func(at time.Time) map[string]PlanSession {
			return planLives(map[string]time.Time{"s1": at, "s2": at, "s3": at})
		}
		now := next.Add(-time.Microsecond)
		planCheck(t, "15분 1µs 전", PlanNext(planIn(now, ladder, lives(now), atts...)), "", PlanWaiting, next)
		planCheck(t, "15분", PlanNext(planIn(next, ladder, lives(next), atts...)),
			"new 0 r2/1 s1@m-s1; new 0 r2/1 s2@m-s2; new 0 r2/1 s3@m-s3", PlanRinging, next.Add(lease))

		// 회차가 끝나도 남은 planned 는 그대로 둔다 - 그 기한이 아니라 다음 회차 때를 기다린다.
		held := planHeld(4, 1, 1, "s4", 1, planAt(25*time.Second))
		now = planAt(40 * time.Second)
		lv := lives(now)
		lv["s4"] = PlanSession{Machine: "m-s4", ObservedAt: now, InBounds: true}
		planCheck(t, "남은 planned", PlanNext(planIn(now, ladder, lv, append(atts, held)...)), "", PlanWaiting, next)
	})

	t.Run("RepeatTimerAtWindowEdge", func(t *testing.T) {
		// 다음 회차 때(T + 15분)가 창 끝(알림 + 24시간) 이후면 타이머 없이 끝이다.
		edge := planT0.Add(DoorbellWindow)
		ladder := []Rung{planRung(1, "s1")}
		at := func(settled, now time.Time) Plan {
			a := planEnd(planHeld(1, 1, 1, "s1", 1, settled.Add(-time.Second)), model.OutcomeDelivered, "", settled)
			return PlanNext(planIn(now, ladder, planLives(map[string]time.Time{"s1": now}), a))
		}
		t1 := edge.Add(-DoorbellRepeatAfter)
		planCheck(t, "창 끝 = 다음 때", at(t1, t1.Add(time.Minute)), "", PlanDone, none)
		t2 := t1.Add(-time.Microsecond)
		planCheck(t, "창 끝 1µs 전", at(t2, t2.Add(time.Minute)), "", PlanWaiting, edge.Add(-time.Microsecond))
		planCheck(t, "그 때", at(t2, edge.Add(-time.Microsecond)), "new 0 r2/1 s1@m-s1", PlanRinging, edge.Add(-time.Microsecond).Add(lease))
		planCheck(t, "늦게 깨어 창 끝", at(t2, edge), "", PlanDone, none)
	})

	t.Run("ThreeRounds", func(t *testing.T) {
		// 회차는 첫 울림을 포함해 3이다 - 셋째 회차가 끝나면 다음 때가 와도 더 없다.
		ladder := []Rung{planRung(1, "s1")}
		round := func(id int64, r int, settled time.Time) PlanAttempt {
			return planEnd(planHeld(id, r, 1, "s1", 1, settled.Add(-time.Second)), model.OutcomeDelivered, "", settled)
		}
		now := planAt(2 * time.Hour)
		lives := planLives(map[string]time.Time{"s1": now})
		two := []PlanAttempt{round(1, 1, planAt(time.Minute)), round(2, 2, planAt(20*time.Minute))}
		planCheck(t, "둘째 뒤", PlanNext(planIn(now, ladder, lives, two...)), "new 0 r3/1 s1@m-s1", PlanRinging, now.Add(lease))
		three := append(two, round(3, 3, planAt(40*time.Minute)))
		planCheck(t, "셋째 뒤", PlanNext(planIn(now, ladder, lives, three...)), "", PlanDone, none)
	})

	t.Run("FirstRoundNoWindow", func(t *testing.T) {
		// 첫 회차는 창이 없다 - 알림 + 24시간 뒤에도 첫 전달을 고른다.
		ladder := []Rung{planRung(1, "s1"), planRung(2, "s2")}
		now := planT0.Add(25 * time.Hour)
		planCheck(t, "25시간 새것", PlanNext(planIn(now, ladder, planLives(map[string]time.Time{"s1": now}))),
			"new 0 r1/1 s1@m-s1", PlanRinging, now.Add(lease))

		s := planT0.Add(30 * time.Hour)
		failed := planEnd(planHeld(1, 1, 1, "s1", 1, s.Add(-time.Second)), model.OutcomeFailed, model.WhyDeadNoSocket, s)
		now = s.Add(2 * time.Second)
		planCheck(t, "30시간 다시", PlanNext(planIn(now, ladder, planLives(map[string]time.Time{"s1": s.Add(time.Second)}), failed)),
			"relet 1 r1/1 s1@m-s1", PlanRinging, now.Add(lease))

		// 둘째 회차는 창 끝 이후면 새것이 있어도 끝이다.
		first := planEnd(planHeld(1, 1, 1, "s1", 1, planAt(time.Minute)), model.OutcomeDelivered, "", planAt(time.Minute))
		s = planT0.Add(DoorbellWindow + time.Minute)
		second := planEnd(planHeld(2, 2, 1, "s1", 1, s.Add(-time.Second)), model.OutcomeFailed, model.WhyDeadNoSocket, s)
		now = s.Add(2 * time.Second)
		planCheck(t, "둘째 회차 창 밖", PlanNext(planIn(now, ladder, planLives(map[string]time.Time{"s1": s.Add(time.Second), "s2": now}), first, second)),
			"", PlanDone, none)
	})

	t.Run("FirstRoundResumeAfterRest", func(t *testing.T) {
		// 첫 회차의 소진(lease ≥ 10)은 속도 제한이다 - 마지막 임대가 끝난 때 + 15분 이후의 새 관측이면 같은 id 를 다시 임대한다.
		l := planAt(time.Hour)
		s := l.Add(lease)
		ladder := []Rung{planRung(1, "s1")}
		run := func(n int64, outcome, why string, obs time.Time) Plan {
			a := planEnd(planHeld(1, 1, 1, "s1", n, l), outcome, why, s)
			return PlanNext(planIn(obs.Add(time.Second), ladder, planLives(map[string]time.Time{"s1": obs}), a))
		}
		rest := s.Add(DoorbellRest)
		planCheck(t, "쉼 1µs 전", run(10, model.OutcomeExpired, model.WhyLease, rest.Add(-time.Microsecond)), "", PlanIdle, none)
		planCheck(t, "쉼 뒤", run(10, model.OutcomeExpired, model.WhyLease, rest), "relet 1 r1/1 s1@m-s1", PlanRinging, rest.Add(time.Second).Add(lease))
		planCheck(t, "lease 12 쉼 뒤", run(12, model.OutcomeFailed, model.WhyDeadRefused, rest), "relet 1 r1/1 s1@m-s1", PlanRinging, rest.Add(time.Second).Add(lease))
		planCheck(t, "lease 12 쉼 전", run(12, model.OutcomeFailed, model.WhyDeadRefused, s.Add(time.Minute)), "", PlanIdle, none)
		// 소진 전(lease 9)은 쉼 없이 새 관측이면 곧 다시 낸다.
		planCheck(t, "lease 9", run(9, model.OutcomeExpired, model.WhyLease, s.Add(time.Second)), "relet 1 r1/1 s1@m-s1", PlanRinging, s.Add(2*time.Second).Add(lease))
	})

	t.Run("LaterRoundExhaustFinal", func(t *testing.T) {
		// 둘째 회차부터의 소진은 그 세션의 그 회차 끝이다 - 쉼이 지난 새 관측에도 다시 내지 않는다.
		ladder := []Rung{planRung(1, "s1")}
		first := planEnd(planHeld(1, 1, 1, "s1", 1, planAt(time.Minute)), model.OutcomeDelivered, "", planAt(time.Minute))
		l := planAt(20 * time.Minute)
		s := l.Add(time.Second)
		obs := s.Add(time.Hour)
		now := obs.Add(time.Second)
		lives := planLives(map[string]time.Time{"s1": obs})
		run := func(round int, n int64, atts ...PlanAttempt) Plan {
			a := planEnd(planHeld(2, round, 1, "s1", n, l), model.OutcomeFailed, model.WhyDeadNoSocket, s)
			return PlanNext(planIn(now, ladder, lives, append(atts, a)...))
		}
		planCheck(t, "둘째 회차 lease 10", run(2, 10, first), "", PlanIdle, none)
		planCheck(t, "둘째 회차 lease 9", run(2, 9, first), "relet 2 r2/1 s1@m-s1", PlanRinging, now.Add(lease))
		planCheck(t, "첫 회차 lease 10", run(1, 10), "relet 2 r1/1 s1@m-s1", PlanRinging, now.Add(lease))
	})

	t.Run("ClosedExpiresPlanned", func(t *testing.T) {
		// 대상이 닫히면(확인 · 처리됨) planned 를 전부 closed 로 끝내고(기한이 지난 것도 lease 가 아니라 closed) 새 시도 · 타이머 없이 끝이다.
		l := planAt(time.Minute)
		now := l.Add(30 * time.Second)
		ladder := []Rung{planRung(1, "s1", "s2", "s3"), planRung(2, "s4")}
		lives := planLives(map[string]time.Time{"s1": now, "s2": now, "s3": now, "s4": now})
		atts := []PlanAttempt{
			planHeld(1, 1, 1, "s1", 1, l),
			planHeld(2, 1, 1, "s2", 1, l.Add(-2*time.Minute)),
			planEnd(planHeld(3, 1, 1, "s3", 1, l), model.OutcomeFailed, model.WhyDeadNoSocket, l.Add(time.Second)),
		}
		for _, tg := range []PlanTarget{{CreatedAt: planT0, Acked: true}, {CreatedAt: planT0, Handled: true}} {
			in := planIn(now, ladder, lives, atts...)
			in.Target = tg
			planCheck(t, fmt.Sprintf("닫힘 %+v", tg), PlanNext(in), "expire 1 closed; expire 2 closed", PlanDone, none)
		}
		// 열린 대상이면 기한이 지난 것만 lease 로 끝내고 남은 planned 를 기다린다.
		planCheck(t, "열림", PlanNext(planIn(now, ladder, lives, atts...)), "expire 2 lease", PlanWaiting, l.Add(lease))
	})
}

// 행동한 세션이 선 칸: 그 회차에 그 칸 번호로 실제 수신자를 고른 적이 없고 살아 있는 후보가 행동한 세션뿐이면 skipped(actor) 로 끝이고,
// 그 칸의 실제 수신자가 실패 · 만료한 뒤 행동한 세션만 남았으면 다음 칸으로 간다. 다음 계획의 행 · 상태와, 그 계획을 적용한 뒤의 받는 쪽 전달
// 상태(Delivery)를 함께 잰다 - 실제 수신자가 실패했는데 「없음」(행동한 세션뿐)을 보이지 않는다.
func TestPlanActorRung(t *testing.T) {
	now := planAt(time.Minute)
	sent := planAt(10 * time.Second)
	failedS2 := planEnd(planHeld(1, 1, 1, "s2", 1, sent), model.OutcomeFailed, model.WhyDeadRefused, planAt(11*time.Second))
	deliveredS2 := planEnd(planHeld(1, 1, 1, "s2", 1, sent), model.OutcomeDelivered, "", planAt(11*time.Second))
	shared := []Rung{planRung(1, "s2", "sa"), planRung(2, "s3")}
	// applied 는 계획 p 를 적용한 뒤의 시도들이다(새 시도 · skipped 는 다음 id, 끝값은 지금).
	applied := func(atts []PlanAttempt, p Plan) []PlanAttempt {
		out := append([]PlanAttempt{}, atts...)
		next := int64(len(atts) + 1)
		for _, c := range p.New {
			out = append(out, planHeld(next, c.Round, c.Rung, c.Session, 1, now))
			next++
		}
		if c := p.Skip; c != nil {
			out = append(out, planEnd(planHeld(next, c.Round, c.Rung, c.Session, 1, now), model.OutcomeSkipped, model.WhyActor, now))
		}
		return out
	}
	for _, c := range []struct {
		name     string
		ladder   []Rung
		obs      map[string]time.Time
		atts     []PlanAttempt
		rows     string
		state    PlanState
		wake     time.Time
		delivery string
	}{
		{"같은 칸 수신자 실패 뒤 - 다음 칸", shared, map[string]time.Time{"sa": now, "s2": planAt(5 * time.Second), "s3": now},
			[]PlanAttempt{failedS2}, "new 0 r1/2 s3@m-s3", PlanRinging, now.Add(attemptLease), model.DeliveryRinging},
		{"같은 칸 수신자 실패 뒤 새 관측 - 아래 칸 새것이 먼저", shared, map[string]time.Time{"sa": now, "s2": now, "s3": now},
			[]PlanAttempt{failedS2}, "new 0 r1/2 s3@m-s3", PlanRinging, now.Add(attemptLease), model.DeliveryRinging},
		{"같은 칸 수신자 실패 뒤 아래 칸 없음 - 전달 대기", shared[:1], map[string]time.Time{"sa": now, "s2": planAt(5 * time.Second)},
			[]PlanAttempt{failedS2}, "", PlanIdle, time.Time{}, model.DeliveryWaiting},
		{"처음부터 행동 세션뿐 - skipped", []Rung{planRung(1, "sa"), planRung(2, "s3")}, map[string]time.Time{"sa": now, "s3": now},
			nil, "skip 0 r1/1 sa@m-sa", PlanDone, time.Time{}, model.DeliveryNone},
		{"위 칸 실패 뒤 다음 칸이 행동 세션뿐 - skipped", []Rung{planRung(1, "s2"), planRung(2, "sa"), planRung(3, "s3")},
			map[string]time.Time{"sa": now, "s2": planAt(5 * time.Second), "s3": now}, []PlanAttempt{failedS2}, "skip 0 r1/2 sa@m-sa",
			PlanDone, time.Time{}, model.DeliveryNone},
		{"같은 칸 수신자 첫 계획 - 행동 세션 빼고", shared, map[string]time.Time{"sa": now, "s2": now, "s3": now}, nil,
			"new 0 r1/1 s2@m-s2", PlanRinging, now.Add(attemptLease), model.DeliveryRinging},
		{"같은 칸 수신자 성공 - 다음 회차를 기다림", shared, map[string]time.Time{"sa": now, "s2": now, "s3": now},
			[]PlanAttempt{deliveredS2}, "", PlanWaiting, planAt(11*time.Second + DoorbellRepeatAfter), model.DeliveryDelivered},
	} {
		in := planIn(now, c.ladder, planLives(c.obs), c.atts...)
		in.ActorSession = "sa"
		p := PlanNext(in)
		planCheck(t, c.name, p, c.rows, c.state, c.wake)
		if d := Delivery(model.RingLedger, in.Target, applied(c.atts, p), now).Delivery; d == nil || d.State != c.delivery {
			t.Errorf("%s: 적용 뒤 전달 상태 %+v, 기대 %s", c.name, d, c.delivery)
		}
	}
}

func TestDelivery(t *testing.T) {
	l := planAt(30 * time.Second)
	held := func(id int64, round, rung int) PlanAttempt {
		return planHeld(id, round, rung, fmt.Sprintf("s%d", id), 1, l)
	}
	ended := func(id int64, round, rung int, outcome, why string, settled time.Time) PlanAttempt {
		return planEnd(held(id, round, rung), outcome, why, settled)
	}
	open := PlanTarget{CreatedAt: planT0}
	ptr := func(t time.Time) *time.Time { return &t }

	cases := []struct {
		name   string
		ringBy string
		target PlanTarget
		atts   []PlanAttempt
		now    time.Time
		want   *model.Delivery
		at     *time.Time
		rung   int
	}{
		{"outside 재지 않음", model.RingOutside, open, []PlanAttempt{ended(1, 1, 1, model.OutcomeDelivered, "", planAt(time.Minute))}, planAt(time.Hour),
			nil, nil, 0},
		{"시도 없음 전달 대기", model.RingLedger, open, nil, planAt(time.Minute),
			&model.Delivery{State: model.DeliveryWaiting}, nil, 0},
		{"확인됨", model.RingLedger, PlanTarget{CreatedAt: planT0, Acked: true}, []PlanAttempt{ended(1, 1, 2, model.OutcomeDelivered, "", planAt(time.Minute))}, planAt(time.Hour),
			&model.Delivery{State: model.DeliveryAcked, Rounds: 1}, ptr(planAt(time.Minute)), 2},
		{"처리됨", model.RingLedger, PlanTarget{CreatedAt: planT0, Handled: true}, nil, planAt(time.Hour),
			&model.Delivery{State: model.DeliveryHandled}, nil, 0},
		{"확인됨 unknown 은 전달 시각 없음", model.RingLedger, PlanTarget{CreatedAt: planT0, Acked: true}, []PlanAttempt{ended(1, 1, 1, model.OutcomeUnknown, model.WhyWriteTimeout, planAt(time.Minute))}, planAt(time.Hour),
			&model.Delivery{State: model.DeliveryAcked, Rounds: 1}, nil, 0},
		{"기한 안 planned", model.RingLedger, open, []PlanAttempt{held(1, 1, 1)}, l.Add(attemptLease - time.Microsecond),
			&model.Delivery{State: model.DeliveryRinging, Rounds: 1}, nil, 0},
		{"기한 지난 planned 는 전달 대기", model.RingLedger, open, []PlanAttempt{held(1, 1, 1)}, l.Add(attemptLease),
			&model.Delivery{State: model.DeliveryWaiting, Rounds: 1}, nil, 0},
		{"울림이 전달보다 먼저", model.RingLedger, open, []PlanAttempt{ended(1, 1, 1, model.OutcomeDelivered, "", planAt(time.Minute)),
			planHeld(2, 2, 1, "s1", 1, planAt(20*time.Minute))}, planAt(20*time.Minute + 10*time.Second),
			&model.Delivery{State: model.DeliveryRinging, Rounds: 2}, ptr(planAt(time.Minute)), 1},
		{"전달 15분 1µs 전", model.RingLedger, open, []PlanAttempt{ended(1, 1, 1, model.OutcomeDelivered, "", planAt(time.Minute))}, planAt(DoorbellUnreadAfter - time.Microsecond),
			&model.Delivery{State: model.DeliveryDelivered, Rounds: 1}, ptr(planAt(time.Minute)), 1},
		{"안 읽힘 15분", model.RingLedger, open, []PlanAttempt{ended(1, 1, 1, model.OutcomeDelivered, "", planAt(time.Minute))}, planAt(DoorbellUnreadAfter),
			&model.Delivery{State: model.DeliveryUnread, Minutes: 15, Rounds: 1}, ptr(planAt(time.Minute)), 1},
		{"안 읽힘 분은 난 때부터 내림", model.RingLedger, open, []PlanAttempt{ended(1, 1, 1, model.OutcomeDelivered, "", planAt(10*time.Minute))}, planAt(47*time.Minute + 59*time.Second),
			&model.Delivery{State: model.DeliveryUnread, Minutes: 47, Rounds: 1}, ptr(planAt(10 * time.Minute)), 1},
		{"전달 시각은 가장 이른 delivered", model.RingLedger, open, []PlanAttempt{
			ended(1, 1, 1, model.OutcomeUnknown, model.WhyWriteBroken, planAt(30*time.Second)),
			ended(2, 1, 2, model.OutcomeDelivered, "", planAt(2*time.Minute)),
			ended(3, 1, 3, model.OutcomeDelivered, "", planAt(time.Minute))}, planAt(5 * time.Minute),
			&model.Delivery{State: model.DeliveryDelivered, Rounds: 1}, ptr(planAt(time.Minute)), 3},
		{"unknown 뿐 전달 불명", model.RingLedger, open, []PlanAttempt{
			ended(1, 1, 1, model.OutcomeFailed, model.WhyDeadNoSocket, planAt(40*time.Second)),
			ended(2, 1, 2, model.OutcomeUnknown, model.WhyWriteTimeout, planAt(time.Minute))}, planAt(time.Hour),
			&model.Delivery{State: model.DeliveryUnknown, Rounds: 1}, nil, 0},
		{"마지막 회차 skipped", model.RingLedger, open, []PlanAttempt{ended(1, 1, 1, model.OutcomeSkipped, model.WhyActor, l)}, planAt(time.Hour),
			&model.Delivery{State: model.DeliveryNone, Rounds: 1}, nil, 0},
		{"실패 · 만료뿐 전달 대기", model.RingLedger, open, []PlanAttempt{
			ended(1, 1, 1, model.OutcomeFailed, model.WhyNotLocal, planAt(time.Minute)),
			ended(2, 1, 2, model.OutcomeExpired, model.WhyLease, planAt(2*time.Minute))}, planAt(time.Hour),
			&model.Delivery{State: model.DeliveryWaiting, Rounds: 1}, nil, 0},
		// 넘기기가 다른 대화로 옮겨 끝낸 시도(expired · reassigned)는 「넘겨짐」 표지다 - 상태 줄과 따로 잰다(S5).
		{"넘겨짐 표지", model.RingLedger, open, []PlanAttempt{
			ended(1, 1, 1, model.OutcomeExpired, model.WhyReassigned, planAt(time.Minute))}, planAt(time.Hour),
			&model.Delivery{State: model.DeliveryWaiting, Rounds: 1, Reassigned: true}, nil, 0},
		{"넘겨진 뒤 새 대화에 전달", model.RingLedger, open, []PlanAttempt{
			ended(1, 1, 1, model.OutcomeExpired, model.WhyReassigned, planAt(time.Minute)),
			ended(2, 1, 1, model.OutcomeDelivered, "", planAt(2*time.Minute))}, planAt(3 * time.Minute),
			&model.Delivery{State: model.DeliveryDelivered, Rounds: 1, Reassigned: true}, ptr(planAt(2 * time.Minute)), 1},
	}
	for _, c := range cases {
		got := Delivery(c.ringBy, c.target, c.atts, c.now)
		switch {
		case c.want == nil && got.Delivery != nil:
			t.Errorf("%s: 상태 got %+v want nil", c.name, *got.Delivery)
		case c.want != nil && got.Delivery == nil:
			t.Errorf("%s: 상태 got nil want %+v", c.name, *c.want)
		case c.want != nil && *got.Delivery != *c.want:
			t.Errorf("%s: 상태 got %+v want %+v", c.name, *got.Delivery, *c.want)
		}
		switch {
		case (c.at == nil) != (got.DeliveredAt == nil):
			t.Errorf("%s: 전달 시각 got %v want %v", c.name, got.DeliveredAt, c.at)
		case c.at != nil && !got.DeliveredAt.Equal(*c.at):
			t.Errorf("%s: 전달 시각 got %v want %v", c.name, *got.DeliveredAt, *c.at)
		}
		if got.DeliveredRung != c.rung {
			t.Errorf("%s: 전달 칸 got %d want %d", c.name, got.DeliveredRung, c.rung)
		}
	}
}
