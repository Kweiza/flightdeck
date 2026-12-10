package main

import (
	"context"
	"fmt"
	"os"
	"slices"
	"sort"
	"sync"
	"sync/atomic"
	"time"

	"github.com/kweiza/flightdeck/internal/buildinfo"
	"github.com/kweiza/flightdeck/internal/judge"
	"github.com/kweiza/flightdeck/internal/model"
	"github.com/kweiza/flightdeck/internal/observe"
)

// fd agent 의 관측 루프(설계 「fd agent 의 관측 루프」). 서버 agent 하나에 고루틴 둘을 더한다:
//
//   - obsLoop: 1초마다 한 틱. 사건(새로 채집 · 다시 붙음 · 깨움 · 주기)과 시도 조건(주기 기준 · 재시도 하한)을 대상(저장소 열쇠)마다 따로
//     들고, 틱마다 Once 하나. 대상은 열쇠만 기억하고 Once 직전에 지금 파일로 다시 지어(obsTargetNow) 서버 이름 · 목적지 · 자격 지문이 이
//     서버 agent 와 같을 때만 부르고, Once 안에서도 healthz · PUT 직전마다 다시 잰다(onceObs 의 송신 경계). 점유(세션 목록 PUT 이 양수
//     세대를 쥠)를 쥔 동안만 관측하고, 잃거나 확인이 만료되면 진행 중 Once 를 취소한다. 느린 파일 작업(단서 훑기 · 대상 재판정 · Once)은
//     기한 있는 작업 하나(동시성 1)로 떼어 종료 경로가 그것을 기다리지 않는다.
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
	obsStStuck       = "stuck" // 점유 미확인이 기한(ObsPending)을 넘었다 - 훅이 자식으로 돌아간다
	obsStElsewhere   = "elsewhere"
	obsStOff         = "off"
	obsStEnvOverride = "env_override"
	obsStPlatform    = "platform"
	obsStRelayFailed = "relay_failed"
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
	ownPending   ownState = iota // 시작 · 재차지 신호 · 확인 만료 뒤, 유효한 PUT 이 아직 없다
	ownHeld                      // 유효한 PUT(양수 세대 · 요청과 맞음)으로 세대를 쥐었고 그 확인이 ObsHeldFor 안이다
	ownElsewhere                 // 409 agent_conflict - 다른 실행이 이 기기를 쥐었다
)

// agentObsLive 는 fd agent status 가 읽는 관측 루프의 모습이다(서버 agent 가 값으로 쥐고 writer 가 스냅숏 때 복사한다). 내용이 바뀔 때만
// 상태 파일을 쓴다 - 초마다 바뀌는 칸을 싣지 않는다(최장 대기는 시작 시각으로 싣고 읽는 쪽이 지금과 뺀다).
type agentObsLive struct {
	State     string `json:"state"`
	Targets   int    `json:"targets"`
	Active    int    `json:"active"`
	LastAt    string `json:"last_at,omitempty"`
	LastTrig  string `json:"last_trig,omitempty"`
	LastWhy   string `json:"last_why,omitempty"`
	Deferred  int    `json:"deferred"`
	WaitSince string `json:"wait_since,omitempty"` // 이 agent 가 보낼 수 있는데 아직 못 올린 가장 오래된 대상이 기다리기 시작한 벽 시각
	NotThis   int    `json:"not_this"`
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

// obsSlot 은 대상(저장소 열쇠) 하나의 기억이다. 사건은 그 사건 뒤 시작한 Once 의 올림으로만 지운다 - 건너뜀 · 실패 · 미룸은 시도 조건만
// 정한다. 시도 조건은 둘이다:
//
//	dueBase    주기의 기준(단조) - 올림 · 주기로 미룬 시도의 시각. 주기(활동 30초 · 없음 5분)는 고를 때마다 지금 활동으로 다시 잰다.
//	           새 사건(깨움 · 새로 채집 · 다시 붙음)은 이것을 지운다(곧 시도).
//	retryFloor 재시도 하한(단조) - 잠금 · 예산 · git 입장 · 기한 · 최근 시도 · 물러섬. 깨움 · 새로 채집은 못 당긴다. 다시 붙음(새 연결
//	           세대 - 도달 증거)은 물러섬에서 온 하한만 지운다(미도달 · 결과 모름 · 음성 능력 재확인은 KindResync 의 Gate 가 넘고, 서버가
//	           시킨 물러섬은 다시 막혀 같은 하한이 선다). 잠금 · 예산 · 최근 시도 하한은 다시 붙음도 못 지운다.
type obsSlot struct {
	freshGen, doneFresh int64
	reachGen, doneReach int64
	wakeSeen, wakeNow   time.Time
	dueBase             time.Time
	retryFloor          time.Time
	floorLift           bool      // retryFloor 가 물러섬이 풀리는 시각이다 - 다시 붙음(새 연결 세대)만 이것을 지운다(Gate 의 KindResync 가 다시 잰다)
	waitSince           time.Time // 고를 수 있게 된 뒤 아직 못 올린 첫 시각(단조) - 영값이면 안 기다린다
	waitWall            time.Time // waitSince 의 벽 시각(상태 줄)
	waitOff             bool      // 지난 시도가 이 agent 가 풀 수 없는 것(다른 서버 항목 · 서버 물러섬)이다 - 최장 대기에서 뺀다
	project             string
	srvActive           bool // 지난 상태 읽기: 서버가 next_after_s 30 을 줬고 마지막 올림이 5분 안
}

// due 는 주기 기준으로 지금 시도할 수 있는가다. 순수 함수다.
func (sl *obsSlot) due(now time.Time, period time.Duration) bool {
	return sl.dueBase.IsZero() || !now.Before(sl.dueBase.Add(period))
}

// event 는 지금 대상이 받을 사건이다(주기 기준 전이면 없음). 순수 함수다.
func (sl *obsSlot) event(now time.Time, period time.Duration) obsEvent {
	switch {
	case !sl.due(now, period):
		return evNone
	case sl.reachGen > sl.doneReach:
		return evReach
	case sl.freshGen > sl.doneFresh:
		return evFresh
	case !sl.wakeNow.Equal(sl.wakeSeen):
		return evWake
	}
	return evTick
}

// nudge 는 새 사건이다 - 주기 기준만 지운다(재시도 하한은 그대로).
func (sl *obsSlot) nudge() { sl.dueBase = time.Time{} }

// obsCapture 는 Once 를 부르기 직전에 붙잡은 사건 값이다 - 올림이면 이것까지만 지운다(시도 중 새로 온 사건은 남는다).
type obsCapture struct {
	reach, fresh int64
	wake         time.Time
}

func (sl *obsSlot) capture() obsCapture {
	return obsCapture{reach: sl.reachGen, fresh: sl.freshGen, wake: sl.wakeNow}
}

// settle 은 올림 하나를 반영한다. 순수 함수다(슬롯만 고친다).
func (sl *obsSlot) settle(tr obsCapture, now time.Time) {
	sl.doneReach, sl.doneFresh = max(sl.doneReach, tr.reach), max(sl.doneFresh, tr.fresh)
	sl.wakeSeen, sl.dueBase, sl.retryFloor, sl.floorLift = tr.wake, now, time.Time{}, false
	sl.waitSince, sl.waitWall, sl.waitOff = time.Time{}, time.Time{}, false
}

// obsDeferSkips 는 「잠시 뒤 다시」(ObsRetry) 갈래다 - 예산 · git 입장 · 잠금 · 기한.
var obsDeferSkips = map[observe.Skip]bool{observe.SkipBusy: true, observe.SkipBudget: true, observe.SkipGitBudget: true,
	observe.SkipDeadline: true}

// obsNextOut 은 올리지 못한 시도 뒤 시도 조건이다.
type obsNextOut struct {
	floor time.Time // 재시도 하한(영값이면 없음)
	lift  bool      // floor 가 물러섬이 풀리는 시각이다(다시 붙음만 지운다)
	due   bool      // 주기 기준을 mono 로 둔다
	off   bool      // 이 agent 가 풀 수 없는 기다림이다(최장 대기에서 뺀다)
}

// obsNext 는 올리지 못한 시도 뒤 시도 조건이다. 순수 함수다. after 는 시도 뒤 다시 읽은 Gate 재료(KindAgent), hasAfter 가 거짓이면(대상을
// 못 지었다) 없다.
//
//	recent_attempt → 하한 = 그 저장소의 마지막 시도 + 10초(사건은 남는다 - 마지막 Stop 깨움이 주기 뒤로 묻히지 않는다)
//	busy · budget · git_budget · deadline → 하한 = mono + retry
//	물러섬이 서 있다 → 하한 = 그 물러섬이 풀리는 시각(lift · off)
//	다른 서버 항목의 저장소 → 주기 기준(off)
//	그 밖 → 주기 기준
func obsNext(r observe.Result, after observe.GateInput, hasAfter bool, mono time.Time, retry time.Duration) obsNextOut {
	wall := after.Now
	switch {
	case r.Skip == observe.SkipRecentAttempt && hasAfter:
		return obsNextOut{floor: mono.Add(max(0, after.Repo.AttemptAt.Add(observe.AgentAttemptGap).Sub(wall)))}
	case obsDeferSkips[r.Skip]:
		return obsNextOut{floor: mono.Add(retry)}
	case r.Skip == skipNotThisAgent:
		return obsNextOut{due: true, off: true}
	case hasAfter:
		if lift := observe.BackoffLift(after); lift.After(wall) {
			return obsNextOut{floor: mono.Add(lift.Sub(wall)), lift: true, off: true}
		}
	}
	return obsNextOut{due: true}
}

// obsLoopState 는 obsLoop 고루틴 하나만 쓰는 상태다(io 는 떼어 낸 작업과 함께 쓴다).
type obsLoopState struct {
	slots       map[string]*obsSlot
	freshGen    int64
	reachSeen   int64
	capGen      int64 // 능력 재확인을 실제 healthz 로 소비한 연결 세대
	reachBad    int64 // 도달 증거가 반증된 연결 세대(그 세대의 다시 붙음 시도가 미도달) - 그 세대의 남은 다시 붙음은 KindAgent 로 간다
	on          bool
	retargetAt  time.Time
	wakeStamp   time.Time
	wakeReadAt  time.Time
	wakes       map[string]time.Time
	unknownSeen map[string]time.Time // 대상 밖 열쇠의 깨움 - 같은 깨움으로는 대상을 다시 짓지 않는다
	lastW       time.Time
	lastM       time.Time
	deferred    []time.Time
	notThis     []time.Time
	lastAt      string
	lastTrig    string
	lastWhy     string
	clock       observe.Clock
	warnedCap   bool
	io          atomic.Bool // 떼어 낸 느린 파일 작업이 돌고 있다(동시성 1 - 멎은 작업이 있으면 새로 띄우지 않는다)
}

// freshAll 은 모든 대상(이후 생길 대상 포함)에 새로 채집 사건을 준다.
func (ls *obsLoopState) freshAll() {
	ls.freshGen++
	for _, sl := range ls.slots {
		sl.freshGen = ls.freshGen
		sl.nudge()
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

// boundedIO 는 느린 파일 작업 fn 을 떼어 돌리고 d · ctx 안에서만 기다린다(ok 가 거짓이면 결과 없음). 앞 작업이 아직 돌면(busy) 새로 띄우지
// 않는다 - 멎은 마운트에 고루틴이 쌓이지 않게. 버려 둔 작업은 끝나면 결과를 버린다(공유 상태를 쓰지 않는다).
func boundedIO[T any](ctx context.Context, busy *atomic.Bool, d time.Duration, fn func() T) (T, bool) {
	var zero T
	if !busy.CompareAndSwap(false, true) {
		return zero, false
	}
	ch := make(chan T, 1)
	go func() {
		defer busy.Store(false)
		ch <- fn()
	}()
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case v := <-ch:
		return v, true
	case <-ctx.Done():
	case <-t.C:
	}
	return zero, false
}

// drainIO 는 떼어 낸 작업이 끝나기를 d 까지 기다린다(관측 루프 끝에서만 - 끝났으면 참).
func drainIO(busy *atomic.Bool, d time.Duration) bool {
	deadline := time.Now().Add(d)
	for busy.Load() {
		if !time.Now().Before(deadline) {
			return false
		}
		time.Sleep(5 * time.Millisecond)
	}
	return true
}

// ── 점유 ──

// setOwnLocked 는 점유를 바꾼다(s.mu 아래). 쥐면(유효한 PUT 마다) 확인 시각을 새로 하고 관측 범위(obsCtx)가 없으면 짓는다. 쥔 상태를
// 떠나면 그 범위를 취소한다 - 진행 중 Once 의 git 은 그룹째 거둬지고 PUT 은 끊긴다(이미 서버에 닿은 PUT 은 되돌릴 수 없다). 미확인으로
// 들어오면 그 시각부터 기한(ObsPending)을 잰다.
func (s *serverAgent) setOwnLocked(o ownState) {
	now := time.Now()
	if o == ownHeld {
		s.heldAt = now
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
	if o == ownPending && s.owner != ownPending {
		s.pendingSince = now
	}
	s.owner = o
}

func (s *serverAgent) setOwn(o ownState) {
	s.mu.Lock()
	s.setOwnLocked(o)
	s.mu.Unlock()
}

// ownNow 는 지금 점유와 (쥐었으면) 관측 범위, 미확인이 기한을 넘었는가(stuck)다. 마지막 유효한 확인이 ObsHeldFor(서버의 인계 창 120초보다
// 짧다) 넘게 지났으면 여기서 미확인으로 내린다 - 진행 중 Once 도 취소된다. 맥박 writer(관측 루프와 따로 5초마다)와 관측 루프가 모두
// 부르므로 Once 가 도는 동안에도 만료가 걸린다.
func (s *serverAgent) ownNow() (own ownState, octx context.Context, stuck bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.owner == ownHeld && time.Since(s.heldAt) > s.k.ObsHeldFor {
		s.setOwnLocked(ownPending)
		s.log.Info("fd agent: 점유 확인이 만료됐다 - 관측을 멈추고 다시 확인한다")
		s.obsTrace("held_expired")
	}
	return s.owner, s.obsCtx, s.owner == ownPending && time.Since(s.pendingSince) > s.k.ObsPending
}

// ── 관측 루프 ──

// startObs 는 관측 루프 · 맥박 writer 를 띄운다(자동 관측 플랫폼일 때만). 띄웠으면 넘기기 폴더 핸들을 낸다(run 이 끝에 닫는다). 첫 세션
// 목록 PUT 보다 먼저 맥박을 한 번 쓴다 - 점유가 정해지기 전 틈에 훅이 「agent 없음」으로 읽어 자식을 띄우지 않게(대상이 0 개여도).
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
		s.mu.Lock()
		s.obsLive = agentObsLive{State: obsStRelayFailed}
		s.mu.Unlock()
		return nil
	}
	on, by := observe.AutoSource(obsRoot(s.r.get, s.r.home), envGetter(s.r.get))
	st := obsStPending
	switch {
	case obsEnvOverride(s.r.get):
		st = obsStEnvOverride
	case !on:
		st = obsStOff
	}
	now := time.Now()
	s.mu.Lock()
	s.obsParent, s.obsBase, s.pendingSince = ctx, now, now
	s.obsOn, s.obsOnBy = on, by
	s.obsLive = agentObsLive{State: st}
	s.mu.Unlock()
	dest, ok := s.obsDest()
	var lw *observe.LedgerWriter // boot · cpu 줄의 막지 않는 쓰기 - 기동 · 맥박이 장부 파일 체계를 기다리지 않는다(맥박 writer 가 끝에 닫는다)
	if ok {
		lw = observe.NewLedgerWriter(obsRoot(s.r.get, s.r.home), observe.DestKey(dest), obsLedgerAppend)
	}
	s.cpuBase()
	s.writeBeat(relay, dest)
	if s.obsLedgerOn() { // 첫 맥박 뒤 - 맥박이 「agent 없음」 틈을 막는 것이 먼저다
		lw.Put(observe.BootLine(os.Getpid(), agentBuild(), s.cpu.wall))
	}
	done := make(chan struct{})
	wg.Add(2)
	go func() { defer wg.Done(); s.obsLoop(ctx, relay, done) }()
	go func() { defer wg.Done(); s.obsBeatLoop(ctx, relay, done, lw) }()
	return relay
}

// obsDest 는 이 서버 agent 가 붙은 목적지다(설정이 바뀌어도 supervise 가 다시 띄우기 전까지 이 값).
func (s *serverAgent) obsDest() (string, bool) { return AttachDest(s.spec.URL) }

func (s *serverAgent) obsTrace(op string) {
	if s.k.ObsTrace != nil {
		s.k.ObsTrace(op)
	}
}

func (s *serverAgent) obsIOHook(op string) {
	if s.k.ObsIO != nil {
		s.k.ObsIO(op)
	}
}

// obsSince 는 관측 루프가 뜬 뒤의 프로세스 단조 경과다 - 맥박 진척 나이는 이것끼리만 뺀다(벽시계 · 노브 시계와 무관).
func (s *serverAgent) obsSince() time.Duration { return time.Since(s.obsBase) }

// obsLoop 는 관측 루프다. 끝나면 맥박 쓰기를 닫고(그 뒤의 쓰기 0) done 을 닫는다(맥박 writer 가 그 뒤에 맥박을 지운다).
func (s *serverAgent) obsLoop(ctx context.Context, relay *agentRelay, done chan struct{}) {
	defer close(done)
	ls := &obsLoopState{slots: map[string]*obsSlot{}, unknownSeen: map[string]time.Time{}, clock: agentObsClock{k: s.k, base: s.k.Mono()}}
	defer func() {
		// 떼어 낸 작업(취소된 관측 범위로 곧 끝난다)이 상태를 다 쓰기를 ObsIOWait 까지만 기다린다 - 멎은 파일 작업은 두고 간다.
		if !drainIO(&ls.io, s.k.ObsIOWait) {
			s.obsTrace("io_abandoned")
		}
		s.beatMu.Lock()
		s.beatEnded = true
		s.beatMu.Unlock()
		s.obsTrace("obs_end")
	}()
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
		sl.reachGen = v
		sl.nudge()
		if sl.floorLift { // 도달 증거 - 물러섬 하한은 KindResync 의 Gate 가 다시 잰다(잠금 · 예산 · 최근 시도 하한은 그대로)
			sl.retryFloor, sl.floorLift = time.Time{}, false
		}
	}
}

// obsStep 은 관측 루프의 한 틱이다(설계 「고르기 · 한 틱」).
func (s *serverAgent) obsStep(ctx context.Context, ls *obsLoopState, relay *agentRelay) {
	w, m := s.k.Wall(), s.k.Mono()
	s.obsProgress.Store(int64(s.obsSince()))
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
	on, by := observe.AutoSource(root, envGetter(s.r.get))
	s.mu.Lock()
	s.obsOn, s.obsOnBy = on, by
	s.mu.Unlock()
	switch {
	case obsEnvOverride(s.r.get):
		ls.on = false
		s.publishObs(ls, obsStEnvOverride, m)
		return
	case !on:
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
	s.obsWakes(ls, relay, dest, m)
	if !m.Before(ls.retargetAt) {
		s.obsRetarget(ctx, ls, root, dest, w, m)
	}
	for k, at := range ls.wakes {
		if sl := ls.slots[k]; sl != nil && !at.Equal(sl.wakeNow) {
			sl.wakeNow = at
			sl.nudge()
		}
	}
	own, octx, stuck := s.ownNow()
	switch {
	case own == ownElsewhere:
		s.publishObs(ls, obsStElsewhere, m)
		return
	case (own != ownHeld || octx == nil) && stuck:
		s.publishObs(ls, obsStStuck, m)
		return
	case own != ownHeld || octx == nil:
		s.publishObs(ls, obsStPending, m)
		return
	case len(ls.slots) == 0:
		s.publishObs(ls, obsStNoTargets, m)
		return
	}
	if rk, sl, ev := s.obsPick(ls, w, m); sl != nil {
		s.obsTry(ctx, octx, ls, rk, sl, ev, w)
	}
	s.publishObs(ls, obsStServing, s.k.Mono())
	s.obsProgress.Store(int64(s.obsSince()))
}

// obsWakes 는 깨움 폴더를 읽는다: 폴더가 갈렸으면(같은 사용자의 다른 0700 폴더로 바뀜) 재고 다시 열고, 폴더 시각이 바뀌었거나 대상
// 재탐색 주기(거친 시각 해상도에서 같은 틱 안 두 쓰기 중 뒤엣것을 놓친 것을 메운다)면 읽는다. 읽기에 성공한 스캔만 처리 시각을 전진시킨다.
// 대상 밖 열쇠의 깨움은 같은 깨움(이름 · 시각)마다 한 번만 대상 다시 짓기를 당긴다 - 대상에서 빠진 저장소의 옛 깨움이 깨움마다 단서 전부를
// 다시 읽게 하지 않는다.
func (s *serverAgent) obsWakes(ls *obsLoopState, relay *agentRelay, dest string, m time.Time) {
	if relay.refreshWake() {
		s.obsTrace("wake_reopen")
		ls.wakeStamp = time.Time{}
	}
	st := relay.wakeStamp()
	if st.Equal(ls.wakeStamp) && !ls.wakeReadAt.IsZero() && m.Before(ls.wakeReadAt.Add(s.k.ObsRetarget)) {
		return
	}
	wakes, err := relay.readWakes(dest)
	if err != nil {
		return
	}
	ls.wakeStamp, ls.wakes, ls.wakeReadAt = st, wakes, m
	for k, at := range wakes {
		if _, known := ls.slots[k]; known {
			continue
		}
		if seen, ok := ls.unknownSeen[k]; ok && seen.Equal(at) {
			continue
		}
		ls.unknownSeen[k] = at
		ls.retargetAt = time.Time{} // 모르는 열쇠의 새 깨움 - 대상을 곧 다시 짓는다
	}
	for k := range ls.unknownSeen {
		if _, ok := wakes[k]; !ok {
			delete(ls.unknownSeen, k)
		}
	}
}

// obsScanKeys 는 목적지 dest 의 단서 가운데 7일 안 · 디렉토리 있는 것의 저장소 열쇠다(최근 순, 겹침 없음). 파일만 읽는다(떼어 낸 작업).
func obsScanKeys(root, dest string, now time.Time) []string {
	hints := observe.LoadHints(root, dest)
	sort.Slice(hints, func(i, j int) bool { return hints[i].At.After(hints[j].At) })
	var keys []string
	for _, h := range hints {
		if !h.DirExists || h.Real == "" || !observe.HintFresh(h, now) {
			continue
		}
		if k := observe.RepoKey(h.Real); !slices.Contains(keys, k) {
			keys = append(keys, k)
		}
	}
	return keys
}

// obsRetarget 은 대상 목록을 다시 짓는다(최근 64). 열쇠만 남긴다 - 계획 · 대상은 Once 직전에 다시 짓는다. 단서 훑기는 기한 있는 작업이다 -
// 멎으면 옛 목록으로 계속 간다.
func (s *serverAgent) obsRetarget(ctx context.Context, ls *obsLoopState, root, dest string, w, m time.Time) {
	s.obsTrace("retarget")
	ls.retargetAt = m.Add(s.k.ObsRetarget)
	keys, ok := boundedIO(ctx, &ls.io, s.k.ObsIOWait, func() []string { s.obsIOHook("retarget"); return obsScanKeys(root, dest, w) })
	if !ok {
		s.obsTrace("io_stalled")
		return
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
			ls.slots[k] = &obsSlot{freshGen: ls.freshGen}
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

// obsPick 은 사건이 있고(주기 기준 지남 · 지금 활동으로 잰 주기) 재시도 하한이 지난 대상 하나를 고른다: 다시 붙음 → 새로 채집 → 깨움 →
// 주기, 같은 갈래 안에서는 오래 기다린 순. 고를 수 있게 된 대상은 기다림을 재기 시작한다.
func (s *serverAgent) obsPick(ls *obsLoopState, w, m time.Time) (string, *obsSlot, obsEvent) {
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
		if ev == evNone || m.Before(sl.retryFloor) {
			continue
		}
		if sl.waitSince.IsZero() {
			sl.waitSince, sl.waitWall = m, w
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

// obsTryOut 은 떼어 낸 시도 하나의 결과다(값만 - 관측 루프가 반영한다).
type obsTryOut struct {
	t        observe.Target
	skip     observe.Skip // 대상을 못 지은 까닭(비면 지었다)
	r        observe.Result
	after    observe.GateInput
	hasAfter bool
}

// obsTry 는 고른 대상 하나의 시도다: (떼어 낸 작업) 다시 짓기(B1 장벽) → 미리 보기(Peek) → Once(송신 경계마다 재판정) → 다시 읽기, 그
// 뒤 관측 루프에서 사건 · 시도 조건 반영. ctx 가 끝나면 작업을 기다리지 않고 돌아간다(종료 경로).
//
// 다시 붙음은 연결 세대마다: 그 세대의 시도가 미도달이면(healthz 실패 포함) 남은 대상은 KindAgent 로 가서 미도달 물러섬을 지킨다. 음성 능력
// 재확인은 그 세대에 healthz 를 실제로 낸 시도가 소비한다 - 잠금 · 예산으로 빠진 시도는 소비하지 않는다.
func (s *serverAgent) obsTry(ctx, octx context.Context, ls *obsLoopState, rk string, sl *obsSlot, ev obsEvent, w time.Time) {
	if s.k.ObsBeforeTry != nil {
		s.k.ObsBeforeTry(s.spec.Name, rk)
	}
	kind, trig := obsKindOf(ev)
	if kind == observe.KindResync && ls.reachBad >= sl.reachGen {
		kind = observe.KindAgent
	}
	recheck := kind == observe.KindResync && ls.capGen < sl.reachGen
	gen, tr, clk := sl.reachGen, sl.capture(), ls.clock
	wait := obsWait{active: obsActive(sl, s.liveSet(), time.Now()), since: sl.waitSince}
	out, ok := boundedIO(ctx, &ls.io, s.k.ObsOnce+s.k.ObsIOWait, func() obsTryOut {
		return s.obsTryIO(octx, rk, kind, trig, recheck, w, clk, wait)
	})
	if !ok {
		if ctx.Err() != nil {
			return
		}
		s.obsTrace("io_stalled")
		out = obsTryOut{skip: observe.SkipDeadline, r: observe.Result{Outcome: observe.ResSkipped, Skip: observe.SkipDeadline}}
	}
	r := out.r
	m2 := s.k.Mono()
	if out.skip == "" {
		sl.project = out.t.Project
	}
	if out.hasAfter {
		sl.srvActive = out.after.Repo.NextAfterS == model.ObsNextActiveS && !out.after.Repo.SentAt.IsZero() &&
			out.after.Now.Sub(out.after.Repo.SentAt) < obsTrustSentAt
	}
	if recheck && r.Healthz {
		ls.capGen = max(ls.capGen, gen)
	}
	if kind == observe.KindResync && r.Outcome == observe.OutUnreachable {
		ls.reachBad = max(ls.reachBad, gen)
	}
	if r.Sent() {
		sl.settle(tr, m2)
		ls.lastAt, ls.lastTrig = s.stamp(), trig
	} else {
		nx := obsNext(r, out.after, out.hasAfter, m2, s.k.ObsRetry)
		sl.retryFloor, sl.floorLift, sl.waitOff = nx.floor, nx.lift, nx.off
		if nx.off { // 이 agent 가 풀 수 없는 기다림(서버 물러섬 · 미도달 · 다른 서버 항목) - 그 동안은 대기를 쌓지 않는다(D2 · 상태 줄)
			sl.waitSince, sl.waitWall = time.Time{}, time.Time{}
		}
		if nx.due {
			sl.dueBase = m2
		}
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

// obsTryIO 는 시도 하나의 파일 · git · 네트워크 몫이다(떼어 낸 작업 - 공유 상태를 쓰지 않고 값만 낸다).
func (s *serverAgent) obsTryIO(octx context.Context, rk string, kind observe.Kind, trig string, recheck bool, w time.Time,
	clk observe.Clock, wait obsWait) obsTryOut {
	s.obsIOHook("try")
	p, t, skip := s.obsTargetNow(rk, w)
	if skip != "" {
		if dest, ok := s.obsDest(); ok {
			obsLedgerSkip(obsRoot(s.r.get, s.r.home), observe.DestKey(dest), observe.LedgerRK(rk), t.Project, kind, trig, skip, w, s.log)
		}
		return obsTryOut{t: t, skip: skip, r: observe.Result{Outcome: observe.ResSkipped, Skip: skip}}
	}
	out := obsTryOut{t: t, hasAfter: true}
	if g := gateObs(p.Root, t, kind, recheck, trig, w, s.log); g != "" {
		out.r = observe.Result{Outcome: observe.ResSkipped, Skip: g}
	} else {
		how := obsHow{clk: clk}
		if s.k.ObsGit != nil {
			how.onGit = func() { s.k.ObsGit(s.spec.Name, rk) }
		}
		cctx, cancel := context.WithTimeout(octx, s.k.ObsOnce)
		out.r = onceObs(cctx, p, t, s.r.get, trig, observe.Options{Kind: kind, RecheckCap: recheck}, s.log, how)
		cancel()
		if out.r.Sent() {
			ln := observe.SendLine(trig, observe.LedgerRepoKey(t.CommonDir), t.Project, wait.active, s.k.Mono().Sub(wait.since), s.k.Wall())
			if err := obsLedgerAppend(p.Root, t.DestKey, ln); err != nil { // boundedIO 안 - 멎어도 시도가 ObsOnce + ObsIOWait 에 끊긴다
				s.log.Debug("관측 장부를 못 썼다", "reason", "ledger_write_failed")
			}
		}
	}
	out.after = peekObs(p.Root, t, observe.KindAgent, false, s.k.Wall())
	return out
}

// obsWait 는 시도를 고른 순간의 대상 모습이다 - 올리면 장부 send 줄에 활동 여부와 대기(고를 수 있게 된 단조 시각부터 올림까지)로 남긴다.
type obsWait struct {
	active bool
	since  time.Time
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

// obsTargetNow 는 저장소 열쇠 rk 의 대상을 지금 파일로 다시 짓는다(설계 「Once 직전 재판정」): 자기 단서(7일 · 디렉토리 있음 - 그 열쇠의
// 단서 파일만) → 묶기 · 서버 고르기 · 목적지 · 기기 토큰 · 디렉토리 정체(loadObsPlan) → JudgeTarget → 서버 이름 · 목적지 · 자격 지문이 이
// 서버 agent 와 같은가. 하나라도 다르면 건너뛴다 - 송신을 짓지 않으니 healthz · PUT · Authorization 0.
func (s *serverAgent) obsTargetNow(rk string, now time.Time) (obsPlan, observe.Target, observe.Skip) {
	dest, ok := s.obsDest()
	if !ok {
		return obsPlan{}, observe.Target{}, observe.SkipNoServer
	}
	root := obsRoot(s.r.get, s.r.home)
	real := hintRealFor(observe.LoadRepoHints(root, dest, rk), rk, now)
	if real == "" { // 단서를 쓴 뒤 경로가 다른 실경로로 풀리면 이름의 열쇠와 어긋난다 - 그때만 전부 읽는다
		real = hintRealFor(observe.LoadHints(root, dest), rk, now)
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

// hintRealFor 는 단서 가운데 열쇠 rk 인 7일 안 · 디렉토리 있는 것의 실경로다(없으면 빈 글).
func hintRealFor(hints []observe.Hint, rk string, now time.Time) string {
	for _, h := range hints {
		if h.DirExists && observe.RepoKey(h.Real) == rk && observe.HintFresh(h, now) {
			return h.Real
		}
	}
	return ""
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

// publishObs 는 상태 칸(s.obsLive)을 고치고, 내용이 바뀌었을 때만 상태 파일 쓰기를 청한다. 최장 대기는 이 agent 가 보낼 수 있는 대상만
// 센다(다른 서버 항목 · 서버 물러섬은 빼고 NotThis · 미룸으로만).
func (s *serverAgent) publishObs(ls *obsLoopState, state string, m time.Time) {
	ls.deferred, ls.notThis = trimSince(ls.deferred, m, obsCountWindow), trimSince(ls.notThis, m, obsCountWindow)
	live := s.liveSet()
	o := agentObsLive{State: state, Targets: len(ls.slots), LastAt: ls.lastAt, LastTrig: ls.lastTrig, LastWhy: ls.lastWhy,
		Deferred: len(ls.deferred), NotThis: len(ls.notThis)}
	now := time.Now()
	var oldest time.Time
	for _, sl := range ls.slots {
		if obsActive(sl, live, now) {
			o.Active++
		}
		if !sl.waitSince.IsZero() && !sl.waitOff && (oldest.IsZero() || sl.waitWall.Before(oldest)) {
			oldest = sl.waitWall
		}
	}
	if !oldest.IsZero() {
		o.WaitSince = oldest.UTC().Format(model.StampLayout)
	}
	s.mu.Lock()
	changed := s.obsLive != o
	s.obsLive = o
	s.mu.Unlock()
	if changed {
		s.obsTrace("obs_state")
		s.persist(false)
	}
}

// ── 맥박 ──

// obsBeatLoop 는 맥박의 유일한 writer 다. BeatEvery 마다 지금 모습을 쓰고, ctx 가 끝나면 obsLoop 가 끝나기(obsDone)를 기다린 **뒤** 맥박을
// 지운다 - 늦은 쓰기가 삭제 뒤에 남는 순서가 없다. obsLoop 는 느린 파일 작업을 기다리지 않고 끝난다(boundedIO). 장부 cpu 줄은 맡기기만
// 하고(lw - 막지 않는 쓰기), 끝에 남은 줄을 ObsIOWait 까지만 기다린다.
func (s *serverAgent) obsBeatLoop(ctx context.Context, relay *agentRelay, obsDone chan struct{}, lw *observe.LedgerWriter) {
	dest, _ := s.obsDest()
	t := time.NewTicker(s.k.ObsBeat)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			<-obsDone
			if err := relay.removeBeat(dest, s.spec.Name); err != nil {
				s.log.Warn("fd agent: 관측 맥박을 못 지웠다", "error", err.Error())
			}
			s.obsTrace("beat_remove")
			if !lw.Close(s.k.ObsIOWait) {
				s.obsTrace("ledger_abandoned")
			}
			return
		case <-t.C:
		}
		s.writeBeat(relay, dest)
		s.sampleCPU(lw)
	}
}

// ── 장부 ──

// agentCPU 는 cpu 표본의 기준이다(단조 · 벽 시각과 그때의 누적 CPU).
type agentCPU struct {
	mono, wall time.Time
	user, sys  time.Duration
	ok         bool
}

// agentProcessCPU 는 이 프로세스의 누적 CPU 다(시험이 정한 값을 넣는다 - 운영은 observe.ProcessCPU).
var agentProcessCPU = observe.ProcessCPU

// agentBuild 는 장부 boot · cpu 줄의 판 좌표다(리비전 앞 7자, 모르면 unknown).
func agentBuild() string {
	if c := buildinfo.Self(); c.Known && c.Revision != "" {
		return buildinfo.ShortRev(c.Revision)
	}
	return "unknown"
}

// cpuBase 는 지금을 다음 cpu 표본의 기준으로 둔다.
func (s *serverAgent) cpuBase() {
	u, sy, ok := agentProcessCPU()
	s.cpu = agentCPU{mono: s.k.Mono(), wall: s.k.Wall(), user: u, sys: sy, ok: ok}
}

// obsLedgerOn 은 이 agent 가 장부를 써도 되는가다 - 자동 관측이 켜졌고 덮어쓰기가 없을 때만(꺼짐 뒤 obs/ 쓰기 0).
func (s *serverAgent) obsLedgerOn() bool {
	s.mu.Lock()
	on := s.obsOn
	s.mu.Unlock()
	return on && !obsEnvOverride(s.r.get)
}

// sampleCPU 는 기준 뒤 ObsCPUEvery(단조)가 지났으면 이 프로세스의 CPU 차분을 장부 cpu 줄로 맡기고 기준을 옮긴다(맥박 writer 만 부른다 -
// getrusage 한 번과 맡기기뿐이라 맥박을 늦추지 않는다). 꺼진 동안도 기준은 옮긴다 - 켠 뒤 첫 줄의 경과는 기준부터라 덮음 상한
// (judge.DeviceCPUGapMax)을 넘으면 그 표본은 덮음에도 CPU 평균에도 안 든다.
func (s *serverAgent) sampleCPU(lw *observe.LedgerWriter) {
	if s.k.Mono().Sub(s.cpu.mono) < s.k.ObsCPUEvery {
		return
	}
	prev := s.cpu
	s.cpuBase()
	if !prev.ok || !s.cpu.ok || !s.obsLedgerOn() {
		return
	}
	lw.Put(observe.CPULine(s.cpu.user-prev.user, s.cpu.sys-prev.sys, s.cpu.mono.Sub(prev.mono), s.cpu.wall.Sub(prev.wall),
		os.Getpid(), agentBuild(), s.cpu.wall))
	s.obsTrace("cpu")
}

// beatFor 는 지금 쓸 맥박이다. 순수 함수다. write 가 거짓이면 쓰지 않는다, remove 가 참이면 지운다.
//
//	관측이 안 도는 상태(덮어쓰기 · 플랫폼 · 넘기기 폴더 실패 · 멈춤) → 지움
//	남이 점유 → elsewhere(대상 수 · 스위치와 무관 - 지우면 그 폴더의 훅이 「agent 없음」으로 읽고 자식을 띄운다)
//	자동 관측 꺼짐 → off(훅은 자식 갈래 - 진단이 agent 의 실효 상태를 읽는다)
//	점유 미확인 → 기한 안 pending, 넘으면 stuck(훅이 자식으로 돌아간다)
//	점유 + 관측 루프가 freshFor 안에 진척 → serving, 아니면 쓰지 않음(맥박이 낡아 훅이 자식으로 돌아간다)
func beatFor(state string, on bool, own ownState, stuck bool, progressAge, freshFor time.Duration) (st observe.BeatState, write, remove bool) {
	switch {
	case state == obsStEnvOverride || state == obsStPlatform || state == obsStRelayFailed || state == obsStStopped:
		return "", false, true
	case own == ownElsewhere:
		return observe.BeatElsewhere, true, false
	case !on:
		return observe.BeatOff, true, false
	case own == ownPending && stuck:
		return observe.BeatStuck, true, false
	case own == ownPending:
		return observe.BeatPending, true, false
	case progressAge <= freshFor:
		return observe.BeatServing, true, false
	}
	return "", false, false
}

func (s *serverAgent) writeBeat(relay *agentRelay, dest string) {
	s.beatMu.Lock() // 관측 루프 끝(beatEnded)과 한 줄로 - 끝 뒤에 쓰기가 남지 않는다
	defer s.beatMu.Unlock()
	if s.beatEnded {
		return
	}
	relay.refreshBeat()
	own, _, stuck := s.ownNow()
	s.mu.Lock()
	state, keys, on, by := s.obsLive.State, s.obsKeys, s.obsOn, s.obsOnBy
	s.mu.Unlock()
	age := s.obsSince() - time.Duration(s.obsProgress.Load())
	st, write, remove := beatFor(state, on, own, stuck, age, s.k.ObsOnce+s.k.ObsBeat)
	switch {
	case remove:
		if err := relay.removeBeat(dest, s.spec.Name); err == nil {
			s.obsTrace("beat_clear")
		}
	case write:
		b := observe.AgentBeat{Schema: observe.BeatSchema, Dest: dest, Server: s.spec.Name, State: st, PID: os.Getpid(),
			At: time.Now().Round(0), Repos: []string{}, On: on, OnBy: by}
		if st == observe.BeatServing || st == observe.BeatPending || st == observe.BeatStuck {
			b.Repos = keys
			if b.Repos == nil {
				b.Repos = []string{}
			}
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
		if at, err := time.Parse(model.StampLayout, o.WaitSince); err == nil {
			line += fmt.Sprintf(" · 미룸 %d · 최장 대기 %s - 저장소별은 fd observe --status", o.Deferred, max(0, now.Sub(at)).Round(time.Second))
		} else {
			line += fmt.Sprintf(" · 미룸 %d · 기다리는 저장소 없음", o.Deferred)
		}
	case obsStPending:
		line = "관측: 점유 확인 중"
	case obsStStuck:
		line = "관측: 점유를 확인 못 함 - 훅 자식 · 요청 전 관측이 대신 돈다(세션 목록이 받아지면 다시 맡는다)"
	case obsStElsewhere:
		line = "관측: 멈춤 - 다른 fd agent 가 이 기기를 쥐었다"
	case obsStOff:
		line = "관측: 꺼짐 - fd observe --on 으로 켠다"
	case obsStEnvOverride:
		line = "관측: 안 함 - FD_URL · FD_TOKEN 덮어쓰기가 agent 환경에 있다"
	case obsStPlatform:
		line = "관측: 안 함 - 이 플랫폼은 자동 관측이 없다(linux · darwin 만)"
	case obsStRelayFailed:
		line = "관측: 안 함 - 넘기기 폴더(agent/relay)를 못 열었다(로그를 본다)"
	case obsStNoTargets:
		line = "관측: 대상 없음 - 이 서버로 7일 안에 세션을 연 저장소가 없다"
	case obsStStopped:
		line = "관측: 멈춤 - 서버 agent 가 끝났다"
	default:
		line = "관측: 시작 중"
	}
	if o.NotThis > 0 {
		line += fmt.Sprintf(" · 다른 서버 항목으로 묶인 저장소를 건너뜀 %d회(10분)", o.NotThis)
	}
	return line
}

// obsBeatsAlive 는 살아 있는 맥박(나이 · 꼴)만 낸다.
func obsBeatsAlive(beats []observe.AgentBeat, now time.Time) []observe.AgentBeat {
	var out []observe.AgentBeat
	for _, b := range beats {
		if observe.BeatAlive(b, true, b.Dest, b.Server, now) {
			out = append(out, b)
		}
	}
	return out
}

// obsShellNote 는 이 셸의 자동 관측 스위치가 살아 있는 fd agent 의 실효 스위치(맥박)와 다를 때의 한 줄이다(같거나 맥박이 없으면 빈 글).
// 순수 함수다. 서비스로 도는 agent 는 셸의 FD_OBSERVE 를 못 본다.
func obsShellNote(shellOn bool, shellBy string, alive []observe.AgentBeat) string {
	if len(alive) == 0 || alive[0].On == shellOn {
		return ""
	}
	switch {
	case shellBy == observe.AutoByEnv && !shellOn:
		return "! 이 셸의 FD_OBSERVE=0 은 fd agent 에 안 닿는다 - agent 의 자동 관측을 끄려면 fd observe --off"
	case shellBy == observe.AutoByEnv:
		return "! 이 셸의 FD_OBSERVE=1 은 fd agent 에 안 닿는다 - agent 의 자동 관측을 켜려면 fd observe --on"
	case alive[0].OnBy == observe.AutoByEnv:
		return "! fd agent 환경의 FD_OBSERVE 가 켜기 파일을 이긴다 - 켜기 파일을 따르게 하려면 agent 환경에서 그 값을 뺀다"
	}
	return ""
}

// obsDoctorLines 는 fd doctor 의 자동 관측 줄이다(앞의 「! 」 는 경고). 순수 함수다. shellOn · shellBy 는 이 셸의 스위치(AutoSource),
// beats 는 이 상태 폴더의 맥박 전부다. 살아 있는 agent 맥박이 있으면 셸 값이 아니라 그 맥박의 실효 상태를 말하고, 둘이 다르면 한 줄 더한다.
func obsDoctorLines(shellOn bool, shellBy string, platform bool, beats []observe.AgentBeat, now time.Time) []string {
	if !platform {
		return []string{"자동 관측: 이 플랫폼은 없다(linux · darwin 만) - fd observe 를 손으로"}
	}
	alive := obsBeatsAlive(beats, now)
	n := map[observe.BeatState]int{}
	for _, b := range alive {
		n[b.State]++
	}
	var line string
	switch {
	case len(alive) == 0 && !shellOn:
		line = "자동 관측: 꺼짐(켜려면 fd observe --on)"
	case len(alive) == 0:
		line = "! 자동 관측: 켜짐 · fd agent 가 안 맡음 - 훅 자식 · 요청 전 관측만 돈다(세션 밖 변경은 다음 훅까지 안 올라간다)"
	case n[observe.BeatServing] > 0:
		line = fmt.Sprintf("자동 관측: 켜짐 · fd agent 가 서버 %d 개를 맡음", n[observe.BeatServing])
	case n[observe.BeatElsewhere] > 0:
		line = "! 자동 관측: 켜짐 · fd agent 가 다른 실행에 밀림 - 이 상태 폴더의 훅은 관측을 안 띄운다"
	case n[observe.BeatPending] > 0:
		line = "자동 관측: 켜짐 · fd agent 가 점유 확인 중"
	case n[observe.BeatStuck] > 0:
		line = "! 자동 관측: 켜짐 · fd agent 가 점유를 확인 못 함 - 훅 자식 · 요청 전 관측이 대신 돈다"
	case alive[0].OnBy == observe.AutoByEnv:
		line = "자동 관측: fd agent 는 꺼짐(agent 환경의 FD_OBSERVE=0)"
	default:
		line = "자동 관측: fd agent 는 꺼짐(켜려면 fd observe --on)"
	}
	out := []string{line}
	if note := obsShellNote(shellOn, shellBy, alive); note != "" {
		out = append(out, note)
	}
	return out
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
	case observe.BeatStuck:
		return "fd agent: 점유를 확인 못 함(훅 자식이 대신 돈다)"
	case observe.BeatElsewhere:
		return "fd agent: 밀림"
	case observe.BeatOff:
		return "fd agent: 자동 관측 꺼짐"
	}
	return "fd agent: 없음"
}
