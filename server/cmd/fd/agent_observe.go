package main

import (
	"context"
	"fmt"
	"os"
	"slices"
	"sort"
	"sync"
	"time"

	"github.com/kweiza/flightdeck/internal/judge"
	"github.com/kweiza/flightdeck/internal/model"
	"github.com/kweiza/flightdeck/internal/observe"
)

// fd agent 의 관측 루프(설계 「fd agent 의 관측 루프」). 서버 agent 하나에 고루틴 둘을 더한다:
//
//   - obsLoop: 1초마다 한 틱. 사건(새로 채집 · 다시 붙음 · 깨움 · 주기)과 다음 시도 가능 시각을 대상(저장소 열쇠)마다 따로 들고, 틱마다
//     Once 하나. 대상은 열쇠만 기억하고 Once 직전에 지금 파일로 다시 지어(obsTargetNow) 서버 이름 · 목적지 · 자격 지문이 이 서버 agent 와
//     같을 때만 보낸다. 점유(세션 목록 PUT 이 세대를 쥠)를 쥔 동안만 관측하고, 잃으면 진행 중 Once 를 취소한다.
//   - obsBeatLoop: 맥박의 유일한 writer. 훅은 맥박을 보고 자식 · 깨움 · 아무것도 안 함을 고른다(observe.JudgeHand). obsLoop 가 끝난 **뒤**
//     맥박을 지운다.
//
// 관측 함수는 observe.Observer.Once 하나다(onceObs) - 켜기 스위치 · 기기 git 예산 · 목적지 예산 · 잠금 안 Gate 를 그대로 지난다.

// skipNotThisAgent 는 다시 지은 대상이 이 서버 agent 의 것(서버 이름 · 목적지 · 자격 지문)이 아니라는 뜻이다 - 아무것도 보내지 않는다.
const skipNotThisAgent observe.Skip = "obs_not_this_agent"

// 관측 루프의 상태 칸 값(agentObsLive.State).
const (
	obsStServing     = "serving"
	obsStPending     = "pending"
	obsStElsewhere   = "elsewhere"
	obsStOff         = "off"
	obsStEnvOverride = "env_override"
	obsStPlatform    = "platform"
	obsStNoTargets   = "no_targets"
	obsStStopped     = "stopped"
)

const (
	obsTargetsMax  = observe.BeatReposMax // 서버 agent 하나의 대상 상한
	obsTrustSentAt = 5 * time.Minute      // 서버의 「활동 있음」(next_after_s 30)은 마지막 올림이 이 안일 때만 믿는다
	obsCountWindow = 10 * time.Minute     // 상태 줄의 미룸 · 다른 서버 수를 세는 창
)

// ownState 는 이 서버 agent 의 기기 점유다(세션 목록 PUT 의 결과).
type ownState int

const (
	ownPending   ownState = iota // 시작 · 재차지 신호 뒤, 유효한 PUT 이 아직 없다
	ownHeld                      // 유효한 PUT 으로 세대를 쥐었다
	ownElsewhere                 // 409 agent_conflict - 다른 실행이 이 기기를 쥐었다
)

// agentObsLive 는 fd agent status 가 읽는 관측 루프의 모습이다(서버 agent 가 값으로 쥐고 writer 가 스냅숏 때 복사한다).
type agentObsLive struct {
	State    string `json:"state"`
	Targets  int    `json:"targets"`
	Active   int    `json:"active"`
	LastAt   string `json:"last_at,omitempty"`
	LastTrig string `json:"last_trig,omitempty"`
	LastWhy  string `json:"last_why,omitempty"`
	Deferred int    `json:"deferred"`
	MaxWaitS int    `json:"max_wait_s"`
	NotThis  int    `json:"not_this"`
}

// obsEvent 는 대상이 받을 사건의 갈래다(고르는 차례 그대로).
type obsEvent int

const (
	evNone  obsEvent = iota
	evReach          // 다시 붙음(스트림 ready - 도달 증거)
	evFresh          // 새로 채집(시작 · 켜짐 · 시계 뜀)
	evWake           // 훅 깨움
	evTick           // 주기
)

// obsSlot 은 대상(저장소 열쇠) 하나의 기억이다. 사건은 그 사건 뒤 시작한 Once 의 올림으로만 지운다 - 건너뜀 · 실패 · 미룸은 notBefore 만
// 정한다. 시각은 단조(lastSent · notBefore · waitSince)와 깨움 파일의 벽 시각(wakeSeen · wakeNow)이다.
type obsSlot struct {
	freshGen, doneFresh int64
	reachGen, doneReach int64
	wakeSeen, wakeNow   time.Time
	lastSent            time.Time
	notBefore           time.Time
	waitSince           time.Time
	project             string
	srvActive           bool // 지난 상태 읽기: 서버가 next_after_s 30 을 줬고 마지막 올림이 5분 안
}

// event 는 지금 대상이 받을 사건이다. 순수 함수다.
func (sl *obsSlot) event(now time.Time, period time.Duration) obsEvent {
	switch {
	case sl.reachGen > sl.doneReach:
		return evReach
	case sl.freshGen > sl.doneFresh:
		return evFresh
	case !sl.wakeNow.Equal(sl.wakeSeen):
		return evWake
	case sl.lastSent.IsZero() || !now.Before(sl.lastSent.Add(period)):
		return evTick
	}
	return evNone
}

// obsCapture 는 Once 를 부르기 직전에 붙잡은 사건 값이다 - 올림이면 이것까지만 지운다(시도 중 새로 온 사건은 남는다).
type obsCapture struct {
	reach, fresh int64
	wake         time.Time
}

func (sl *obsSlot) capture() obsCapture {
	return obsCapture{reach: sl.reachGen, fresh: sl.freshGen, wake: sl.wakeNow}
}

// settle 은 올림 하나를 반영한다. 순수 함수다(슬롯만 고친다).
func (sl *obsSlot) settle(tr obsCapture, now time.Time, period time.Duration) {
	sl.doneReach, sl.doneFresh = max(sl.doneReach, tr.reach), max(sl.doneFresh, tr.fresh)
	sl.wakeSeen, sl.lastSent, sl.waitSince = tr.wake, now, time.Time{}
	sl.notBefore = now.Add(period)
}

// obsDeferSkips 는 「잠시 뒤 다시」(ObsRetry) 갈래다 - 예산 · git 입장 · 잠금 · 기한.
var obsDeferSkips = map[observe.Skip]bool{observe.SkipBusy: true, observe.SkipBudget: true, observe.SkipGitBudget: true,
	observe.SkipDeadline: true}

// obsNotBefore 는 올리지 못한(또는 올린) 시도 뒤 다음 시도 가능 시각(단조)이다. 순수 함수다. after 는 시도 뒤 다시 읽은 Gate 재료(KindAgent),
// hasAfter 가 거짓이면(대상을 못 지었다) 없다.
//
//	올림 → mono + period
//	recent_attempt → 그 저장소의 마지막 시도 + 10초(사건은 남는다 - 마지막 Stop 깨움이 주기 뒤로 묻히지 않는다)
//	busy · budget · git_budget · deadline → mono + retry
//	그 밖에 물러섬이 서 있으면 그 물러섬이 풀리는 시각, 아니면 mono + period
func obsNotBefore(r observe.Result, after observe.GateInput, hasAfter bool, mono time.Time, retry, period time.Duration) time.Time {
	wall := after.Now
	switch {
	case r.Sent():
		return mono.Add(period)
	case r.Skip == observe.SkipRecentAttempt && hasAfter:
		return mono.Add(max(0, after.Repo.AttemptAt.Add(observe.AgentAttemptGap).Sub(wall)))
	case obsDeferSkips[r.Skip]:
		return mono.Add(retry)
	case hasAfter:
		if lift := observe.BackoffLift(after); lift.After(wall) {
			return mono.Add(lift.Sub(wall))
		}
	}
	return mono.Add(period)
}

// obsLoopState 는 obsLoop 고루틴 하나만 쓰는 상태다.
type obsLoopState struct {
	slots      map[string]*obsSlot
	freshGen   int64
	reachSeen  int64
	capGen     int64 // 마지막으로 능력 재확인을 실은 연결 세대
	on         bool
	retargetAt time.Time
	wakeStamp  time.Time
	wakes      map[string]time.Time
	lastW      time.Time
	lastM      time.Time
	deferred   []time.Time
	notThis    []time.Time
	lastAt     string
	lastTrig   string
	lastWhy    string
	clock      observe.Clock
	warnedCap  bool
}

// freshAll 은 모든 대상(이후 생길 대상 포함)에 새로 채집 사건을 준다.
func (ls *obsLoopState) freshAll() {
	ls.freshGen++
	for _, sl := range ls.slots {
		sl.freshGen, sl.notBefore = ls.freshGen, time.Time{}
	}
}

// agentObsClock 은 노브 시계로 지은 관측 시계다(가짜 시계 시험이 Once 의 시각까지 민다).
type agentObsClock struct {
	k    agentKnobs
	base time.Time
}

func (c agentObsClock) Now() observe.Stamp {
	return observe.Stamp{Wall: c.k.Wall(), Mono: c.k.Mono().Sub(c.base)}
}

// sendLatest 는 버퍼 하나 채널에 v 를 넣는다 - 차 있으면 옛 값을 버리고 넣는다(마지막 값이 이긴다). 보내는 쪽은 하나다(스트림 고루틴).
func sendLatest(ch chan int64, v int64) {
	if ch == nil {
		return
	}
	for {
		select {
		case ch <- v:
			return
		default:
		}
		select {
		case <-ch:
		default:
		}
	}
}

// ── 점유 ──

// setOwnLocked 는 점유를 바꾼다(s.mu 아래). 쥐면 관측 범위(obsCtx)를 새로 짓고, 쥔 상태를 떠나면 그 범위를 취소한다 - 진행 중 Once 의 git
// 은 그룹째 거둬지고 PUT 은 끊긴다(이미 서버에 닿은 PUT 은 되돌릴 수 없다).
func (s *serverAgent) setOwnLocked(o ownState) {
	if o == ownHeld {
		if s.obsCancel == nil {
			parent := s.obsParent
			if parent == nil {
				parent = context.Background()
			}
			s.obsCtx, s.obsCancel = context.WithCancel(parent)
		}
	} else if s.obsCancel != nil {
		s.obsCancel()
		s.obsCtx, s.obsCancel = nil, nil
	}
	s.owner = o
}

func (s *serverAgent) setOwn(o ownState) {
	s.mu.Lock()
	s.setOwnLocked(o)
	s.mu.Unlock()
}

// ownNow 는 지금 점유와 (쥐었으면) 관측 범위다.
func (s *serverAgent) ownNow() (ownState, context.Context) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.owner, s.obsCtx
}

// ── 관측 루프 ──

// startObs 는 관측 루프 · 맥박 writer 를 띄운다(자동 관측 플랫폼일 때만). 띄웠으면 넘기기 폴더 핸들을 낸다(run 이 끝에 닫는다).
func (s *serverAgent) startObs(ctx context.Context, wg *sync.WaitGroup) *agentRelay {
	if !s.k.ObsPlatform {
		s.mu.Lock()
		s.obsLive = agentObsLive{State: obsStPlatform}
		s.mu.Unlock()
		return nil
	}
	relay, err := openAgentRelay(s.r.dir)
	if err != nil {
		s.log.Warn("fd agent: 관측 넘기기 폴더를 못 열어 관측 루프를 안 띄운다", "error", err.Error())
		return nil
	}
	s.mu.Lock()
	s.obsParent = ctx
	s.mu.Unlock()
	done := make(chan struct{})
	wg.Add(2)
	go func() { defer wg.Done(); s.obsLoop(ctx, relay, done) }()
	go func() { defer wg.Done(); s.obsBeatLoop(ctx, relay, done) }()
	return relay
}

// obsDest 는 이 서버 agent 가 붙은 목적지다(설정이 바뀌어도 supervise 가 다시 띄우기 전까지 이 값).
func (s *serverAgent) obsDest() (string, bool) { return AttachDest(s.spec.URL) }

func (s *serverAgent) obsTrace(op string) {
	if s.k.ObsTrace != nil {
		s.k.ObsTrace(op)
	}
}

// obsLoop 는 관측 루프다. 끝나면 done 을 닫는다(맥박 writer 가 그 뒤에 맥박을 지운다).
func (s *serverAgent) obsLoop(ctx context.Context, relay *agentRelay, done chan struct{}) {
	defer close(done)
	defer s.obsTrace("obs_end")
	ls := &obsLoopState{slots: map[string]*obsSlot{}, clock: agentObsClock{k: s.k, base: s.k.Mono()}}
	t := time.NewTicker(s.k.ObsTick)
	defer t.Stop()
	for {
		s.obsStep(ctx, ls, relay)
		select {
		case <-ctx.Done():
			return
		case v := <-s.obsReach:
			s.noteReach(ls, v)
		case <-t.C:
		}
	}
}

// noteReach 는 다시 붙음 사건(연결 세대 v)을 모든 대상에 준다.
func (s *serverAgent) noteReach(ls *obsLoopState, v int64) {
	if v <= ls.reachSeen {
		return
	}
	ls.reachSeen = v
	for _, sl := range ls.slots {
		sl.reachGen, sl.notBefore = v, time.Time{}
	}
}

// obsStep 은 관측 루프의 한 틱이다(설계 「고르기 · 한 틱」).
func (s *serverAgent) obsStep(ctx context.Context, ls *obsLoopState, relay *agentRelay) {
	w, m := s.k.Wall(), s.k.Mono()
	s.obsProgress.Store(m.UnixNano())
	if !ls.lastW.IsZero() && judge.ClockJumped(ls.lastW, ls.lastM, w, m) {
		ls.freshAll()
	}
	ls.lastW, ls.lastM = w, m
	select {
	case v := <-s.obsReach:
		s.noteReach(ls, v)
	default:
	}
	root := obsRoot(s.r.get, s.r.home)
	switch {
	case obsEnvOverride(s.r.get):
		ls.on = false
		s.publishObs(ls, obsStEnvOverride, m)
		return
	case !observe.AutoOn(root, envGetter(s.r.get)):
		ls.on = false
		s.publishObs(ls, obsStOff, m)
		return
	}
	if !ls.on {
		ls.on = true
		ls.freshAll()
	}
	dest, ok := s.obsDest()
	if !ok {
		s.publishObs(ls, obsStNoTargets, m)
		return
	}
	if st := relay.wakeStamp(); !st.Equal(ls.wakeStamp) {
		ls.wakeStamp, ls.wakes = st, relay.readWakes(dest)
		for k := range ls.wakes {
			if _, known := ls.slots[k]; !known {
				ls.retargetAt = time.Time{} // 모르는 열쇠의 깨움 - 대상을 곧 다시 짓는다
				break
			}
		}
	}
	if !m.Before(ls.retargetAt) {
		s.obsRetarget(ls, root, dest, w, m)
	}
	for k, at := range ls.wakes {
		if sl := ls.slots[k]; sl != nil && !at.Equal(sl.wakeNow) {
			sl.wakeNow, sl.notBefore = at, time.Time{}
		}
	}
	if len(ls.slots) == 0 {
		s.publishObs(ls, obsStNoTargets, m)
		return
	}
	own, octx := s.ownNow()
	switch {
	case own == ownElsewhere:
		s.publishObs(ls, obsStElsewhere, m)
		return
	case own != ownHeld || octx == nil:
		s.publishObs(ls, obsStPending, m)
		return
	}
	if rk, sl, ev := s.obsPick(ls, m); sl != nil {
		s.obsTry(octx, ls, rk, sl, ev, w, m)
	}
	s.publishObs(ls, obsStServing, s.k.Mono())
	s.obsProgress.Store(s.k.Mono().UnixNano())
}

// obsRetarget 은 대상 목록을 다시 짓는다: 이 목적지의 단서 가운데 7일 안 · 디렉토리 있는 것의 저장소 열쇠(최근 64). 열쇠만 남긴다 - 계획 ·
// 대상은 Once 직전에 다시 짓는다.
func (s *serverAgent) obsRetarget(ls *obsLoopState, root, dest string, w, m time.Time) {
	s.obsTrace("retarget")
	ls.retargetAt = m.Add(s.k.ObsRetarget)
	hints := observe.LoadHints(root, dest)
	sort.Slice(hints, func(i, j int) bool { return hints[i].At.After(hints[j].At) })
	var keys []string
	for _, h := range hints {
		if !h.DirExists || h.Real == "" || !observe.HintFresh(h, w) {
			continue
		}
		if k := observe.RepoKey(h.Real); !slices.Contains(keys, k) {
			keys = append(keys, k)
		}
	}
	if len(keys) > obsTargetsMax {
		if !ls.warnedCap {
			ls.warnedCap = true
			s.log.Warn("fd agent: 관측 대상이 상한을 넘어 최근 단서만 맡는다", "max", obsTargetsMax, "excluded", len(keys)-obsTargetsMax)
		}
		keys = keys[:obsTargetsMax]
	}
	for _, k := range keys {
		if ls.slots[k] == nil {
			ls.slots[k] = &obsSlot{freshGen: ls.freshGen, waitSince: m}
		}
	}
	for k := range ls.slots {
		if !slices.Contains(keys, k) {
			delete(ls.slots, k)
		}
	}
	s.mu.Lock()
	s.obsKeys = beatRepos(keys)
	s.mu.Unlock()
}

// obsPeriod 는 대상의 주기다: 활동 있음(서버 30초 신호 · 10분 안 깨움 · 소켓으로 산 것이 확인된 받는 곳의 프로젝트) 30초, 없음 5분.
func (s *serverAgent) obsPeriod(sl *obsSlot, live map[string]bool) time.Duration {
	if obsActive(sl, live, time.Now()) {
		return s.k.ObsLive
	}
	return s.k.ObsIdle
}

// obsActive 는 대상이 「활동 있음」인가다. 순수 함수다. 깨움은 훅이 실제 시계로 적으므로 실제 시계로 잰다.
func obsActive(sl *obsSlot, live map[string]bool, now time.Time) bool {
	return sl.srvActive || !sl.wakeNow.IsZero() && !now.Before(sl.wakeNow) && now.Sub(sl.wakeNow) < observe.WakeActive ||
		sl.project != "" && live[sl.project]
}

func (s *serverAgent) liveSet() map[string]bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.liveProjects
}

// obsPick 은 사건이 있고 notBefore 가 지난 대상 하나를 고른다: 다시 붙음 → 새로 채집 → 깨움 → 주기, 같은 갈래 안에서는 오래 기다린 순.
func (s *serverAgent) obsPick(ls *obsLoopState, m time.Time) (string, *obsSlot, obsEvent) {
	live := s.liveSet()
	var bestK string
	var best *obsSlot
	bestEv := evNone
	keys := make([]string, 0, len(ls.slots))
	for k := range ls.slots {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		sl := ls.slots[k]
		ev := sl.event(m, s.obsPeriod(sl, live))
		if ev == evNone {
			continue
		}
		if sl.waitSince.IsZero() {
			sl.waitSince = m
		}
		if m.Before(sl.notBefore) {
			continue
		}
		if best == nil || ev < bestEv || ev == bestEv && sl.waitSince.Before(best.waitSince) {
			bestK, best, bestEv = k, sl, ev
		}
	}
	return bestK, best, bestEv
}

// obsKindOf 는 사건의 계기 · trigger 다.
func obsKindOf(ev obsEvent) (observe.Kind, string) {
	switch ev {
	case evReach:
		return observe.KindResync, "agent:resync"
	case evFresh:
		return observe.KindAgent, "agent:fresh"
	case evWake:
		return observe.KindAgent, "agent:wake"
	}
	return observe.KindAgent, "agent:tick"
}

// obsTry 는 고른 대상 하나의 시도다: 다시 짓기(B1 장벽) → 미리 보기(Peek) → Once → 사건 · 다음 시도 가능 시각 반영.
func (s *serverAgent) obsTry(octx context.Context, ls *obsLoopState, rk string, sl *obsSlot, ev obsEvent, w, m time.Time) {
	if s.k.ObsBeforeTry != nil {
		s.k.ObsBeforeTry(s.spec.Name, rk)
	}
	kind, trig := obsKindOf(ev)
	recheck := ev == evReach && ls.capGen < sl.reachGen
	tr := sl.capture()
	p, t, skip := s.obsTargetNow(rk, w)
	var r observe.Result
	switch {
	case skip != "":
		r = observe.Result{Outcome: observe.ResSkipped, Skip: skip}
	default:
		sl.project = t.Project
		if g := observe.Gate(peekObs(p.Root, t, kind, recheck, w)); g != "" {
			r = observe.Result{Outcome: observe.ResSkipped, Skip: g}
			break
		}
		if recheck {
			ls.capGen = sl.reachGen
		}
		cctx, cancel := context.WithTimeout(octx, s.k.ObsOnce)
		r = onceObs(cctx, p, t, s.r.get, trig, observe.Options{Kind: kind, RecheckCap: recheck}, s.log, ls.clock)
		cancel()
	}
	m2 := s.k.Mono()
	var after observe.GateInput
	hasAfter := skip == ""
	if hasAfter {
		after = peekObs(p.Root, t, observe.KindAgent, false, s.k.Wall())
		sl.srvActive = after.Repo.NextAfterS == model.ObsNextActiveS && !after.Repo.SentAt.IsZero() &&
			after.Now.Sub(after.Repo.SentAt) < obsTrustSentAt
	}
	period := s.obsPeriod(sl, s.liveSet())
	if r.Sent() {
		sl.settle(tr, m2, period)
		ls.lastAt, ls.lastTrig = s.stamp(), trig
	} else {
		sl.notBefore = obsNotBefore(r, after, hasAfter, m2, s.k.ObsRetry, period)
	}
	ls.lastWhy = obsWhy(r)
	switch {
	case obsDeferSkips[r.Skip] && r.Skip != observe.SkipDeadline:
		ls.deferred = append(ls.deferred, m2)
	case r.Skip == skipNotThisAgent:
		ls.notThis = append(ls.notThis, m2)
	}
	if s.k.ObsAfterTry != nil { // 반영을 다 끝낸 뒤 - 시험이 이것을 본 뒤에 시계를 민다
		s.k.ObsAfterTry(s.spec.Name, rk, trig, r)
	}
}

// obsWhy 는 결과의 사유 코드 한 낱말이다(상태 줄).
func obsWhy(r observe.Result) string {
	switch {
	case r.Skip != "":
		return string(r.Skip)
	case r.Load != "":
		return r.Load
	}
	return r.Outcome
}

// obsTargetNow 는 저장소 열쇠 rk 의 대상을 지금 파일로 다시 짓는다(설계 「Once 직전 재판정」): 자기 단서(7일 · 디렉토리 있음) → 묶기 ·
// 서버 고르기 · 목적지 · 기기 토큰 · 디렉토리 정체(loadObsPlan) → JudgeTarget → 서버 이름 · 목적지 · 자격 지문이 이 서버 agent 와 같은가.
// 하나라도 다르면 건너뛴다 - 송신을 짓지 않으니 healthz · PUT · Authorization 0.
func (s *serverAgent) obsTargetNow(rk string, now time.Time) (obsPlan, observe.Target, observe.Skip) {
	dest, ok := s.obsDest()
	if !ok {
		return obsPlan{}, observe.Target{}, observe.SkipNoServer
	}
	root := obsRoot(s.r.get, s.r.home)
	real := ""
	for _, h := range observe.LoadHints(root, dest) {
		if h.DirExists && observe.RepoKey(h.Real) == rk && observe.HintFresh(h, now) {
			real = h.Real
			break
		}
	}
	if real == "" {
		return obsPlan{}, observe.Target{}, observe.SkipNoSessionHint
	}
	p := loadObsPlan(s.r.get, s.r.home, real, now, observe.KindAgent)
	t, skip, _ := observe.JudgeTarget(p.In)
	if skip != "" {
		return p, t, skip
	}
	if p.In.Server.Name != s.spec.Name || p.In.Server.Dest != dest || t.CredFP != observe.CredFP(s.spec.Token) {
		return p, t, skipNotThisAgent
	}
	return p, t, ""
}

// trimSince 는 창(window) 밖의 시각을 버린다.
func trimSince(ts []time.Time, now time.Time, window time.Duration) []time.Time {
	out := ts[:0]
	for _, t := range ts {
		if now.Sub(t) < window {
			out = append(out, t)
		}
	}
	return out
}

// publishObs 는 상태 칸(s.obsLive)을 고치고, 바뀌었으면 상태 파일 쓰기를 청한다.
func (s *serverAgent) publishObs(ls *obsLoopState, state string, m time.Time) {
	ls.deferred, ls.notThis = trimSince(ls.deferred, m, obsCountWindow), trimSince(ls.notThis, m, obsCountWindow)
	live := s.liveSet()
	o := agentObsLive{State: state, Targets: len(ls.slots), LastAt: ls.lastAt, LastTrig: ls.lastTrig, LastWhy: ls.lastWhy,
		Deferred: len(ls.deferred), NotThis: len(ls.notThis)}
	now := time.Now()
	for _, sl := range ls.slots {
		if obsActive(sl, live, now) {
			o.Active++
		}
		if !sl.waitSince.IsZero() {
			o.MaxWaitS = max(o.MaxWaitS, int(m.Sub(sl.waitSince)/time.Second))
		}
	}
	s.mu.Lock()
	changed := s.obsLive != o
	s.obsLive = o
	s.mu.Unlock()
	if changed {
		s.persist(false)
	}
}

// ── 맥박 ──

// obsBeatLoop 는 맥박의 유일한 writer 다. BeatEvery 마다 지금 모습을 쓰고, ctx 가 끝나면 obsLoop 가 끝나기(obsDone)를 기다린 **뒤** 맥박을
// 지운다 - 늦은 쓰기가 삭제 뒤에 남는 순서가 없다.
func (s *serverAgent) obsBeatLoop(ctx context.Context, relay *agentRelay, obsDone chan struct{}) {
	dest, _ := s.obsDest()
	t := time.NewTicker(s.k.ObsBeat)
	defer t.Stop()
	for {
		s.writeBeat(relay, dest)
		select {
		case <-ctx.Done():
			<-obsDone
			if err := relay.removeBeat(dest, s.spec.Name); err != nil {
				s.log.Warn("fd agent: 관측 맥박을 못 지웠다", "error", err.Error())
			}
			s.obsTrace("beat_remove")
			return
		case <-t.C:
		}
	}
}

// beatFor 는 지금 쓸 맥박이다. 순수 함수다. write 가 거짓이면 쓰지 않는다, remove 가 참이면 지운다.
//
//	관측이 안 도는 상태(꺼짐 · 덮어쓰기 · 플랫폼 · 대상 없음 · 아직 첫 틱 전) → 지움
//	남이 점유 → elsewhere(지우지 않는다 - 지우면 그 폴더의 훅이 「agent 없음」으로 읽고 자식을 띄운다)
//	점유 미확인 → pending
//	점유 + 관측 루프가 freshFor 안에 진척 → serving, 아니면 쓰지 않음(맥박이 낡아 훅이 자식으로 돌아간다)
func beatFor(state string, own ownState, keys []string, progressAge, freshFor time.Duration) (st observe.BeatState, write, remove bool) {
	switch {
	case state == "" || state == obsStOff || state == obsStEnvOverride || state == obsStPlatform || state == obsStNoTargets ||
		state == obsStStopped || len(keys) == 0:
		return "", false, true
	case own == ownElsewhere:
		return observe.BeatElsewhere, true, false
	case own == ownPending:
		return observe.BeatPending, true, false
	case progressAge <= freshFor:
		return observe.BeatServing, true, false
	}
	return "", false, false
}

func (s *serverAgent) writeBeat(relay *agentRelay, dest string) {
	s.mu.Lock()
	state, own, keys := s.obsLive.State, s.owner, s.obsKeys
	s.mu.Unlock()
	age := s.k.Mono().Sub(time.Unix(0, s.obsProgress.Load()))
	st, write, remove := beatFor(state, own, keys, age, s.k.ObsOnce+s.k.ObsBeat)
	switch {
	case remove:
		if err := relay.removeBeat(dest, s.spec.Name); err == nil {
			s.obsTrace("beat_clear")
		}
	case write:
		b := observe.AgentBeat{Schema: observe.BeatSchema, Dest: dest, Server: s.spec.Name, State: st, PID: os.Getpid(),
			At: time.Now().Round(0), Repos: []string{}}
		if st != observe.BeatElsewhere {
			b.Repos = keys
		}
		if err := relay.writeBeat(b); err != nil {
			s.log.Warn("fd agent: 관측 맥박을 못 썼다", "error", err.Error())
			return
		}
		s.obsTrace("beat:" + string(st))
	}
}

// ── 보이는 줄 ──

// agentObsLine 은 fd agent status 의 관측 한 줄이다. 순수 함수다.
func agentObsLine(o *agentObsLive, now time.Time) string {
	if o == nil {
		return "관측: 이 agent 판은 관측을 안 한다"
	}
	var line string
	switch o.State {
	case obsStServing:
		line = fmt.Sprintf("관측: 맡음 · 대상 %d(활동 %d)", o.Targets, o.Active)
		if at, err := time.Parse(model.StampLayout, o.LastAt); err == nil {
			line += fmt.Sprintf(" · 마지막 올림 %s 전(%s)", now.Sub(at).Round(time.Second), o.LastTrig)
		} else {
			line += " · 아직 올림 없음"
		}
		if o.LastWhy != "" {
			line += " · 마지막 결과 " + o.LastWhy
		}
		line += fmt.Sprintf(" · 미룸 %d · 최장 대기 %d초 - 저장소별은 fd observe --status", o.Deferred, o.MaxWaitS)
	case obsStPending:
		line = "관측: 점유 확인 중"
	case obsStElsewhere:
		line = "관측: 멈춤 - 다른 fd agent 가 이 기기를 쥐었다"
	case obsStOff:
		line = "관측: 꺼짐 - fd observe --on 으로 켠다"
	case obsStEnvOverride:
		line = "관측: 안 함 - FD_URL · FD_TOKEN 덮어쓰기가 agent 환경에 있다"
	case obsStPlatform:
		line = "관측: 안 함 - 이 플랫폼은 자동 관측이 없다(linux · darwin 만)"
	case obsStNoTargets:
		line = "관측: 대상 없음 - 이 서버로 7일 안에 세션을 연 저장소가 없다"
	case obsStStopped:
		line = "관측: 멈춤 - 서버 agent 가 끝났다"
	default:
		line = "관측: 시작 중"
	}
	if o.NotThis > 0 {
		line += fmt.Sprintf(" · 다른 서버로 묶인 저장소 %d(설정이 바뀌었으면 곧 다시 붙는다)", o.NotThis)
	}
	return line
}

// obsDoctorLine 은 fd doctor 의 자동 관측 한 줄이다(앞의 「! 」 는 경고). 순수 함수다. beats 는 이 상태 폴더의 맥박 전부다.
func obsDoctorLine(on, platform bool, beats []observe.AgentBeat, now time.Time) string {
	switch {
	case !platform:
		return "자동 관측: 이 플랫폼은 없다(linux · darwin 만) - fd observe 를 손으로"
	case !on:
		return "자동 관측: 꺼짐(켜려면 fd observe --on)"
	}
	serving, elsewhere := 0, 0
	for _, b := range beats {
		if !observe.BeatAlive(b, true, b.Dest, b.Server, now) {
			continue
		}
		switch b.State {
		case observe.BeatServing, observe.BeatPending:
			serving++
		case observe.BeatElsewhere:
			elsewhere++
		}
	}
	switch {
	case serving > 0:
		return fmt.Sprintf("자동 관측: 켜짐 · fd agent 가 서버 %d 개를 맡음", serving)
	case elsewhere > 0:
		return "! 자동 관측: 켜짐 · fd agent 가 다른 실행에 밀림 - 이 상태 폴더의 훅은 관측을 안 띄운다"
	}
	return "! 자동 관측: 켜짐 · fd agent 가 안 맡음 - 훅 자식 · 요청 전 관측만 돈다(세션 밖 변경은 다음 훅까지 안 올라간다)"
}

// obsStatusAgentLine 은 fd observe --status 의 목적지 줄 꼬리다(JudgeHand 와 같은 나이 판정). 순수 함수다.
func obsStatusAgentLine(b observe.AgentBeat, ok bool, dest, server string, now time.Time) string {
	if !observe.BeatAlive(b, ok, dest, server, now) {
		return "fd agent: 없음"
	}
	switch b.State {
	case observe.BeatServing:
		return fmt.Sprintf("fd agent: 맡음(%s 전 · 저장소 %d)", now.Sub(b.At).Round(time.Second), len(b.Repos))
	case observe.BeatPending:
		return "fd agent: 점유 확인 중"
	case observe.BeatElsewhere:
		return "fd agent: 밀림"
	}
	return "fd agent: 없음"
}
