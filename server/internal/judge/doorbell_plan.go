package judge

import (
	"cmp"
	"slices"
	"time"

	"github.com/kweiza/flightdeck/internal/model"
)

// 원장 초인종의 계획 - 한 (알림, 받는 계정) 쌍을 다음에 어느 세션에 울릴지(PlanNext)와 받는 계정이 보는 전달 상태(Delivery)다.
// 둘 다 순수 함수이고 시각은 모두 서버 시계다. 재료(대상 · 그 쌍의 시도 전부 · 사다리 · 세션 생존)는 서비스가 모으고, 계획이 낸 행
// (끝내기 · 새 시도 · 재임대 · skipped)은 store 가 쓴다.
//
// ★ 시도는 (회차, 세션)마다 한 행이다. 끝값이 없으면 planned(임대 중)이고, 끝값은 delivered · unknown · failed · expired · skipped 다.
// 같은 회차에 같은 세션을 다시 울릴 때는 새 행이 아니라 그 행을 다시 임대한다(lease + 1, 그 일은 store 가 한다).
// ★ 회차는 첫 울림을 포함해 3이다. 같은 회차 안의 재임대 · 다음 칸은 회차를 늘리지 않는다. 다음 회차는 그 회차의 delivered · unknown 가운데
// 가장 이른 settled_at 의 15분 뒤에 연다(앞선 failed 는 기준이 아니다). 둘째 회차부터는 알림이 난 때부터 24시간 창 안에서만 열고 고른다 -
// 첫 회차는 창이 없어 첫 전달은 시간이 지나도 버리지 않는다.
// ★ 살아 있음 = 세션 목록에 있음 ∧ 지금이 관측(observed_at) + 120초 이하 ∧ 후보 경계 안. observed_at 은 실제 관측이 오른 서버 시각이라
// 캐시 재전송은 생존을 늘리지 못하고, 끝난 시도를 다시 낼 「새 관측」도 되지 못한다.
// ★ 소진 = lease ≥ 10. 둘째 회차부터는 그 세션의 그 회차 끝이고, 첫 회차에서는 속도 제한일 뿐이다 - 마지막 임대가 끝난 때 + 15분 이후의
// 새 실제 관측마다 같은 행을 다시 임대한다(한 번에 하나).
// ★ superseded(점유가 바뀌어 잘린 임대)는 세션 목록 PUT 이 끝낸다. 여기서는 내지 않고, 그렇게 끝난 시도는 칸 고르기에서 새것과 같은
// 앞자리에 선다 - 새 실행이 실제로 잰 세션에만 다시 간다.

// 초인종 계획의 상수다. 임대 기한(90초)과 생존 창(120초)은 기기 API 와 한 값이라 model 의 것을 쓴다.
const (
	DoorbellRounds       = 3                // 회차 상한(첫 울림 포함)
	DoorbellRepeatAfter  = 15 * time.Minute // 다시 울림 - 회차의 첫 delivered · unknown 이 정해진 때부터
	DoorbellWindow       = 24 * time.Hour   // 둘째 회차부터의 창 - 알림이 난 때부터
	DoorbellExhaustLease = 10               // 소진 - 이 임대 번호부터
	DoorbellRest         = 15 * time.Minute // 첫 회차 소진 뒤 쉼 - 마지막 임대가 끝난 때부터
	DoorbellUnreadAfter  = 15 * time.Minute // 안 읽힘 - 알림이 난 때부터
)

const (
	attemptLease = model.AttemptLeaseSeconds * time.Second
	deviceAlive  = model.DeviceAliveSeconds * time.Second
)

// PlanTarget 은 (알림, 받는 계정) 대상이다. 확인(Acked)이나 처리됨(Handled)이면 닫혔다.
type PlanTarget struct {
	CreatedAt time.Time // 알림이 난 서버 시각
	Acked     bool
	Handled   bool
}

func (t PlanTarget) closed() bool { return t.Acked || t.Handled }

// PlanAttempt 는 그 쌍의 시도 행 하나다(notification_attempt). Outcome 이 빈 글이면 planned(임대 중)이고 Why · SettledAt 은 비어 있다.
// Outcome · Why 는 model 의 Outcome* · Why* 글이다. CC 는 그 시도가 고정된 대화의 cc 다(시도 행의 cc - 물은 세션 제한 차례에서 계획이
// 고른 대화, 비면 그 세션 행의 지금 cc - PinnedElsewhere 가 Machine 과 짝으로 잰다).
type PlanAttempt struct {
	ID        int64
	Round     int
	Rung      int
	Session   string
	Machine   string
	CC        string
	Lease     int64
	HolderGen int64
	LeasedAt  time.Time
	ExpiresAt time.Time
	Outcome   string
	Why       string
	SettledAt time.Time
}

func (a PlanAttempt) planned() bool { return a.Outcome == "" }

// PlanSession 은 세션 하나의 생존 재료다. PlanInput.Sessions 에는 세션 목록(device_session 행)에 있는 세션만 둔다 - 없으면 「목록에 없음」이다.
//   - Machine: 그 세션의 기계(새 시도 · 재임대 행에 적는다). ObservedAt: 그 세션의 실제 관측이 오른 서버 시각.
//   - InBounds: 후보 경계 안인가(세션 계정 = 대상 계정 · 기기 안 철회 · 세션이 done 아님). 목록에 있어도 경계 밖이면 살아 있지 않다.
type PlanSession struct {
	Machine    string
	ObservedAt time.Time
	InBounds   bool
}

// PlanInput 은 한 (알림, 받는 계정) 쌍의 계획 재료다.
//   - Now: 서버 시계의 지금. Target: 대상. Attempts: 그 쌍의 시도 전부(순서 무관).
//   - Ladder: DoorbellLadder 가 낸 칸(번호 순 · 한 세션은 한 칸에만 선다). 칸 번호와 세션 id 만 읽는다.
//   - Sessions: 세션 id → 생존 재료. ActorSession: 알림을 낸 세션(세션 없는 동작이면 빈 글).
//   - Pin: 물은 세션 제한 사다리다 - 고른 시도에 그 세션의 대화 cc(사다리 칸의 CCSessionID)를 박는다(PlanChoice.CC). 고른 뒤 그 세션 행이
//     rekey 돼도 기기는 고른 대화로만 보낸다. Asker 는 그 제한의 물은 대화다(Pin 일 때만 읽는다 - nil 이면 물은 세션 없음): 다른 대화에
//     고정된 planned 는 reassigned 로 끝낸다(PinnedElsewhere - 넘기기 · 받는 대화의 /clear).
//   - Stop: 비지 않으면 그 알림의 초인종을 멈춘다(그 까닭 - model.WhyTurnEnded): planned 를 그 까닭으로 끝내고 더 고르지 않는다.
type PlanInput struct {
	Now          time.Time
	Target       PlanTarget
	Attempts     []PlanAttempt
	Ladder       []Rung
	Sessions     map[string]PlanSession
	ActorSession string
	Pin          bool
	Asker        *CardSession
	Stop         string
}

// PlanState 는 계획을 적용한 뒤 그 쌍의 상태다.
type PlanState string

const (
	PlanRinging PlanState = "ringing" // 새 시도 · 재임대를 낸다. WakeAt 은 그 임대들의 기한 · 생존 끝 가운데 가장 이른 때다
	PlanWaiting PlanState = "waiting" // planned 의 결과나 다음 회차 때를 기다린다. WakeAt 이 다시 볼 때다
	PlanIdle    PlanState = "idle"    // 전달 대기 - 고를 세션이 없다. WakeAt 없이 세션 목록 PUT 의 계획 신호 · 훑기가 깨운다
	PlanDone    PlanState = "done"    // 끝 - 이 쌍은 더 울리지 않는다(닫힘 · 회차 끝 · 창 끝 · 고른 칸이 행동한 세션뿐)
)

// PlanExpire 는 끝낼 planned 시도 하나다(expired + Why: model.WhyLease · WhyWithdrawn · WhyLapsed · WhyReassigned · WhyClosed · WhyTurnEnded).
type PlanExpire struct {
	ID  int64
	Why string
}

// PlanChoice 는 고른 (회차, 칸, 세션) 하나다. Machine 은 세션 재료의 기계다. ID 는 재임대일 때만 그 시도 행이고 새 행이면 0 이다. CC 는
// 고른 대화의 cc 다(PlanInput.Pin 일 때만 - 아니면 빈 글, 기기는 지금 세션 행의 cc 로 찾는다).
type PlanChoice struct {
	ID      int64
	Round   int
	Rung    int
	Session string
	Machine string
	CC      string
}

// Plan 은 한 쌍의 다음 일이다. store 는 Expire → Relet → New → Skip 순서로 한 Tx 에 적용한다(같은 id 가 Expire 와 Relet 에 함께 오면
// 이번에 기한 · 생존으로 끝내고 곧바로 다시 임대하는 것이다).
//   - Expire: 끝낼 planned(id 오름). New: 새 시도(lease 1). Relet: 같은 id 재임대(lease + 1). Skip: skipped(actor) 한 줄(없으면 nil).
//   - WakeAt: 다음에 이 쌍을 다시 볼 서버 시각(zero 면 없음 - 전달 대기거나 끝). State: 적용 뒤 상태.
type Plan struct {
	Expire []PlanExpire
	New    []PlanChoice
	Relet  []PlanChoice
	Skip   *PlanChoice
	WakeAt time.Time
	State  PlanState
}

// HasWrites 는 쓸 행이 있는가다(없으면 다음 때만 잡고 쓰기 Tx 를 열지 않는다).
func (p Plan) HasWrites() bool {
	return len(p.Expire) > 0 || len(p.New) > 0 || len(p.Relet) > 0 || p.Skip != nil
}

// PlanNext 는 한 (알림, 받는 계정) 쌍의 다음 일이다. 순수 함수다.
func PlanNext(in PlanInput) Plan {
	atts := sortedAttempts(in.Attempts)
	var p Plan

	// 대상이 닫혔으면(확인 · 처리됨) planned 를 전부 closed 로 끝내고 더 울리지 않는다. 기한 · 생존보다 먼저 본다 - 닫힘이 까닭이다.
	if in.Target.closed() {
		for _, a := range atts {
			if a.planned() {
				p.Expire = append(p.Expire, PlanExpire{ID: a.ID, Why: model.WhyClosed})
			}
		}
		p.State = PlanDone
		return p
	}

	// 알림이 난 물은 차례가 끝났으면(다시 물음 · 진행 중 - PlanInput.Stop) planned 를 그 까닭으로 끝내고 더 울리지 않는다. 낡은 답을 새 물은
	// 세션이나 예전 사다리로 울리지 않는다 - 그 답은 원장 · 수신함에 남는다.
	if in.Stop != "" {
		for _, a := range atts {
			if a.planned() {
				p.Expire = append(p.Expire, PlanExpire{ID: a.ID, Why: in.Stop})
			}
		}
		p.State = PlanDone
		return p
	}

	// planned 마다(회차 무관): 지금이 기한 이후면 lease, 세션이 목록에서 빠졌으면 withdrawn, 목록에 있으나 살아 있지 않으면 lapsed 로 끝낸다.
	// 아래 판정은 끝낸 뒤의 모습(expired, settled_at = 지금)으로 본다.
	for i, a := range atts {
		if !a.planned() {
			continue
		}
		why := in.expireWhy(a)
		if why == "" {
			continue
		}
		p.Expire = append(p.Expire, PlanExpire{ID: a.ID, Why: why})
		atts[i].Outcome, atts[i].Why, atts[i].SettledAt = model.OutcomeExpired, why, in.Now
	}

	last := lastRound(atts)
	cur := slices.DeleteFunc(slices.Clone(atts), func(a PlanAttempt) bool { return a.Round != last })

	// 마지막 회차에 delivered · unknown 이 있으면 그 회차는 끝났다(남은 planned 는 그대로 둔다). 다음 회차는 그 가운데 가장 이른 settled_at
	// 의 15분 뒤다. 회차 상한에 닿았거나 그때가 창 끝(알림 + 24시간) 이후면 타이머 없이 끝이다. 그때가 됐으면 새 회차를 고르고, 아니면 그때까지 기다린다.
	if first, ok := firstReached(cur); ok {
		next := first.Add(DoorbellRepeatAfter)
		if last >= DoorbellRounds || !next.Before(in.Target.CreatedAt.Add(DoorbellWindow)) {
			p.State = PlanDone
			return p
		}
		if in.Now.Before(next) {
			p.State, p.WakeAt = PlanWaiting, next
			return p
		}
		return in.choose(p, atts, last+1)
	}

	// 마지막 회차에 planned 가 남았으면 그 결과를 기다린다 - 그 기한과 그 세션의 생존 끝(관측 + 120초) 가운데 가장 이른 때에 다시 본다.
	var wait time.Time
	for _, a := range cur {
		if a.planned() {
			wait = earlier(wait, earlier(a.ExpiresAt, lapseAt(in.Sessions[a.Session].ObservedAt)))
		}
	}
	if !wait.IsZero() {
		p.State, p.WakeAt = PlanWaiting, wait
		return p
	}

	// 마지막 회차에 skipped 가 있으면 끝이다 - 고른 칸의 후보가 행동한 세션뿐이었고 그 세션이 받는 쪽이라 아래 칸으로 안 간다.
	if slices.ContainsFunc(cur, func(a PlanAttempt) bool { return a.Outcome == model.OutcomeSkipped }) {
		p.State = PlanDone
		return p
	}

	// 그 밖(시도가 없으면 첫 회차, 마지막 회차가 failed · expired 뿐이면 그 회차)은 그 회차 안에서 다음 칸을 고른다.
	return in.choose(p, atts, max(last, 1))
}

// planCand 는 칸 고르기의 후보 하나다. again 이 nil 이면 새것(회차 r 에 그 세션의 시도가 없다), 아니면 다시 임대할 그 시도다.
type planCand struct {
	session string
	cc      string
	live    PlanSession
	again   *PlanAttempt
}

// choose 는 회차 r 에서 울릴 칸 하나를 고른다. p 에는 앞에서 끝낸 planned 가 실려 온다.
func (in PlanInput) choose(p Plan, atts []PlanAttempt, r int) Plan {
	// 둘째 회차부터는 창(알림 + 24시간) 안에서만 고른다. 첫 회차는 창이 없다.
	if r >= 2 && !in.Now.Before(in.Target.CreatedAt.Add(DoorbellWindow)) {
		p.State = PlanDone
		return p
	}

	// 회차 r 의 세션별 시도(회차 · 세션마다 한 행이다)와, 그 회차에 실제 수신자를 고른 적이 있는 칸 번호. skipped 가 있는 회차는 여기 안
	// 온다(PlanNext 가 먼저 끝낸다) - 회차 r 의 행은 모두 실제 수신자의 것이다.
	had := map[string]PlanAttempt{}
	triedRung := map[int]bool{}
	for _, a := range atts {
		if a.Round == r {
			had[a.Session] = a
			triedRung[a.Rung] = true
		}
	}

	// 칸마다 후보: 행동한 세션 밖의 살아 있는 세션 가운데 새것, 또는 다시 낼 수 있는 failed · expired 시도의 세션. 행동한 세션은 시도를
	// 받지 않으므로 후보로 세지 않고 그 칸에 살아 있는지만 적는다.
	rungs := make([]planRungCands, len(in.Ladder))
	for i, rg := range in.Ladder {
		for _, si := range rg.Sessions {
			s := si.SessionID
			live, ok := in.alive(s)
			if !ok {
				continue
			}
			if s == in.ActorSession {
				rungs[i].actor = &planCand{session: s, live: live}
				continue
			}
			a, tried := had[s]
			cc := ""
			if in.Pin {
				cc = si.CCSessionID
			}
			switch {
			case !tried:
				rungs[i].cands = append(rungs[i].cands, planCand{session: s, cc: cc, live: live})
			case canRelet(a, live, r):
				rungs[i].cands = append(rungs[i].cands, planCand{session: s, cc: cc, live: live, again: &a})
			}
		}
		rungs[i].actorOnly = rungs[i].actor != nil && len(rungs[i].cands) == 0 && !triedRung[rg.Rung]
	}

	// 칸 순으로 새것이나 superseded 로 끝난 시도의 다시가 있는 첫 칸, 또는 그 회차에 고른 적 없는 칸인데 살아 있는 세션이 행동한 세션뿐인
	// 첫 칸을 고른다 - 소비 안 된 위 칸(failed · 기한 만료)을 다시 내주느라 살아 있는 아래 칸이 밀리지 않게. 그 칸의 실제 수신자가 실패 ·
	// 만료한 뒤 행동한 세션만 남은 칸은 고르지 않고 지나간다. 없으면 칸 순으로 그 밖 다시가 있는 첫 칸. 그것도 없으면 전달 대기다(타이머 없음).
	pick := slices.IndexFunc(rungs, func(rc planRungCands) bool {
		return rc.actorOnly || slices.ContainsFunc(rc.cands, func(c planCand) bool { return c.again == nil || c.again.Why == model.WhySuperseded })
	})
	if pick < 0 {
		pick = slices.IndexFunc(rungs, func(rc planRungCands) bool { return len(rc.cands) > 0 })
	}
	if pick < 0 {
		p.State = PlanIdle
		return p
	}

	// 고른 칸이 행동한 세션뿐이면 skipped(actor) 한 줄로 끝낸다 - 그 세션이 받는 쪽이라 아래 칸으로 안 간다. 아니면 후보마다 새 시도 또는
	// 같은 id 재임대를 낸다. 다음 때는 그 임대들의 기한(지금 + 90초)과 생존 끝(관측 + 120초) 가운데 가장 이른 때다.
	rung := in.Ladder[pick].Rung
	if rc := rungs[pick]; rc.actorOnly {
		p.Skip = &PlanChoice{Round: r, Rung: rung, Session: rc.actor.session, Machine: rc.actor.live.Machine}
		p.State = PlanDone
		return p
	}
	for _, c := range rungs[pick].cands {
		ch := PlanChoice{Round: r, Rung: rung, Session: c.session, Machine: c.live.Machine, CC: c.cc}
		if c.again == nil {
			p.New = append(p.New, ch)
		} else {
			ch.ID = c.again.ID
			p.Relet = append(p.Relet, ch)
		}
		p.WakeAt = earlier(p.WakeAt, earlier(in.Now.Add(attemptLease), lapseAt(c.live.ObservedAt)))
	}
	p.State = PlanRinging
	return p
}

// planRungCands 는 칸 하나의 고르기 재료다: 행동한 세션 밖의 후보, 그 칸에 살아 있는 행동한 세션(없으면 nil), 그 회차에 그 칸 번호로 실제
// 수신자를 고른 적이 없는데 살아 있는 세션이 행동한 세션뿐인가.
type planRungCands struct {
	cands     []planCand
	actor     *planCand
	actorOnly bool
}

// expireWhy 는 planned 시도 a 를 지금 끝낼 까닭이다(끝내지 않으면 빈 글). 기한 → 목록에서 빠짐 → 살아 있지 않음 → 다른 대화에 고정됨(물은
// 세션 제한 사다리만 - PinnedElsewhere) 순서로 본다.
func (in PlanInput) expireWhy(a PlanAttempt) string {
	if !in.Now.Before(a.ExpiresAt) {
		return model.WhyLease
	}
	if _, listed := in.Sessions[a.Session]; !listed {
		return model.WhyWithdrawn
	}
	if _, ok := in.alive(a.Session); !ok {
		return model.WhyLapsed
	}
	if in.Pin && PinnedElsewhere(a, in.Asker) {
		return model.WhyReassigned
	}
	return ""
}

// alive 는 세션 s 가 지금 살아 있는가와 그 재료다: 목록에 있고 · 후보 경계 안이고 · 지금이 관측 + 120초 이하.
// lapseAt 은 관측 o 의 생존이 처음으로 끝난 때다 - 생존은 「지금 − 관측 ≤ 120초」라 관측 + 120초 그 순간은 아직 살아 있다. 다음 때를
// 그 순간에 두면 깬 계획이 아무 일 없이 같은 때를 다시 내므로(얼린 시계에서는 끝없이), 원장 시각의 가장 작은 단위(마이크로초) 뒤로 둔다.
func lapseAt(o time.Time) time.Time { return o.Add(deviceAlive + time.Microsecond) }

func (in PlanInput) alive(s string) (PlanSession, bool) {
	live, listed := in.Sessions[s]
	return live, listed && live.InBounds && !in.Now.After(live.ObservedAt.Add(deviceAlive))
}

// canRelet 은 회차 r 의 끝난 시도 a 를 그 세션의 지금 재료(live)로 같은 행에 다시 임대할 수 있는가다. a 가 failed · expired 이고, 그 뒤
// 새 실제 관측이 있어야 한다(failed 는 끝난 때보다, expired 는 임대를 낸 때보다 뒤). 그리고 소진 전이거나, 첫 회차에서 관측이 쉼
// (끝난 때 + 15분) 이후여야 한다.
func canRelet(a PlanAttempt, live PlanSession, r int) bool {
	var observed bool
	switch a.Outcome {
	case model.OutcomeFailed:
		observed = live.ObservedAt.After(a.SettledAt)
	case model.OutcomeExpired:
		observed = live.ObservedAt.After(a.LeasedAt)
	default:
		return false
	}
	if !observed {
		return false
	}
	return a.Lease < DoorbellExhaustLease || (r == 1 && !live.ObservedAt.Before(a.SettledAt.Add(DoorbellRest)))
}

// firstReached 는 시도들 가운데 delivered · unknown 의 가장 이른 settled_at 이다. 없으면 거짓이다.
func firstReached(atts []PlanAttempt) (time.Time, bool) {
	var first time.Time
	for _, a := range atts {
		if a.Outcome == model.OutcomeDelivered || a.Outcome == model.OutcomeUnknown {
			first = earlier(first, a.SettledAt)
		}
	}
	return first, !first.IsZero()
}

// DeliveryResult 는 알림 목록 항목(받는 계정 자기 몫)의 전달 칸이다.
//   - Delivery: 전달 상태(nil 이면 재지 않는다 - ring_by outside).
//   - DeliveredAt: 그 쌍의 delivered 가운데 가장 이른 settled_at(없으면 nil), DeliveredRung: 그 시도의 칸(없으면 0). unknown 은 「전달
//     불명」이라 채우지 않는다. 대상이 닫혀도 그대로 낸다.
type DeliveryResult struct {
	Delivery      *model.Delivery
	DeliveredAt   *time.Time
	DeliveredRung int
}

// Delivery 는 한 (알림, 받는 계정) 쌍의 전달 상태다. 순수 함수다. 위에서부터 처음 맞는 줄이다.
//   - ring_by outside(원장이 울리지 않는다): 재지 않는다(nil).
//   - 닫힘: acked · handled.
//   - 기한 안 planned 가 있음: ringing(울리는 중).
//   - delivered 가 있음: 알림이 난 뒤 15분 이상이면 unread(Minutes = 난 뒤 지난 분), 미만이면 delivered.
//   - unknown 이 있음(delivered 없이): unknown(전달 불명).
//   - 마지막 회차에 skipped: none(행동한 세션뿐이라 울리지 않았다).
//   - 그 밖(시도 없음 · 실패 · 기한 만료 · 첫 회차 소진의 쉼): waiting(전달 대기).
//
// Rounds 는 지금까지 연 회차 수(시도의 가장 큰 회차)다. Reassigned 는 넘기기가 다른 대화로 옮겨 끝낸 시도(expired · reassigned)가 있는가다
// (글 「넘겨짐」 - 상태 줄과 따로 잰다).
func Delivery(ringBy string, target PlanTarget, attempts []PlanAttempt, now time.Time) DeliveryResult {
	if ringBy != model.RingLedger {
		return DeliveryResult{}
	}
	atts := sortedAttempts(attempts)
	var out DeliveryResult
	for _, a := range atts {
		if a.Outcome == model.OutcomeDelivered && (out.DeliveredAt == nil || a.SettledAt.Before(*out.DeliveredAt)) {
			at := a.SettledAt
			out.DeliveredAt, out.DeliveredRung = &at, a.Rung
		}
	}
	last := lastRound(atts)
	has := func(f func(PlanAttempt) bool) bool { return slices.ContainsFunc(atts, f) }
	d := model.Delivery{Rounds: last,
		Reassigned: has(func(a PlanAttempt) bool { return a.Outcome == model.OutcomeExpired && a.Why == model.WhyReassigned })}
	switch {
	case target.Acked:
		d.State = model.DeliveryAcked
	case target.Handled:
		d.State = model.DeliveryHandled
	case has(func(a PlanAttempt) bool { return a.planned() && now.Before(a.ExpiresAt) }):
		d.State = model.DeliveryRinging
	case out.DeliveredAt != nil:
		if age := now.Sub(target.CreatedAt); age >= DoorbellUnreadAfter {
			d.State, d.Minutes = model.DeliveryUnread, int64(age/time.Minute)
		} else {
			d.State = model.DeliveryDelivered
		}
	case has(func(a PlanAttempt) bool { return a.Outcome == model.OutcomeUnknown }):
		d.State = model.DeliveryUnknown
	case has(func(a PlanAttempt) bool { return a.Round == last && a.Outcome == model.OutcomeSkipped }):
		d.State = model.DeliveryNone
	default:
		d.State = model.DeliveryWaiting
	}
	out.Delivery = &d
	return out
}

// sortedAttempts 는 시도들의 id 순 사본이다(입력 순서에 기대지 않는다).
func sortedAttempts(in []PlanAttempt) []PlanAttempt {
	out := slices.Clone(in)
	slices.SortFunc(out, func(a, b PlanAttempt) int { return cmp.Compare(a.ID, b.ID) })
	return out
}

// lastRound 는 시도들의 가장 큰 회차다(없으면 0).
func lastRound(atts []PlanAttempt) int {
	last := 0
	for _, a := range atts {
		last = max(last, a.Round)
	}
	return last
}

// earlier 는 두 때 가운데 이른 것이다. zero 는 「없음」이라 다른 쪽을 낸다.
func earlier(a, b time.Time) time.Time {
	switch {
	case a.IsZero():
		return b
	case b.IsZero() || a.Before(b):
		return a
	}
	return b
}
