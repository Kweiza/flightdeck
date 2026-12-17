package service

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode/utf8"

	"github.com/kweiza/flightdeck/internal/buildinfo"
	"github.com/kweiza/flightdeck/internal/gitreader"
	"github.com/kweiza/flightdeck/internal/judge"
	"github.com/kweiza/flightdeck/internal/model"
	"github.com/kweiza/flightdeck/internal/store"
)

// 관측 그림자(U-OBS 4/4) - 마운트 리더(서버가 저장소를 직접 읽음)와 기기 관측을 **요청 경로 밖에서** 견준다. 판정 · 응답은 하나도 안 바꾼다.
//
// 두 비교가 있다:
//
//	(가) 관측 쌍: 그림자 기기(FD_OBS_SHADOW)의 관측이 **커밋된 뒤**(noteCommit) 열쇠마다 120초 칸의 첫 관측을 예정으로 뽑아 일꾼이 같은 저장소를
//	    마운트 리더로 읽어 축마다 견준다(상태 축 · 순수 축 · 미커밋 두 층).
//	(나) pick 쌍: pick 이 실제로 부른 겹침 판정의 인자와 결과를 붙잡아(자리 1 - 못 잡으면 busy 만 센다) 응답 뒤 관측으로 같은 판정을 다시 부른다.
//
// 자원 격리(그림자 설계 I1): 관측 쌍 일꾼 하나 · pick 일꾼 하나(pick 의 배경 읽기가 긴 관측 쌍 작업 뒤에 줄 서지 않게), 읽기는 store.ObsShadowView(필요한 칸 · 대상 기기만)로 짧은 ReadTx 하나 - 그 연결을 놓은 **뒤에** git ·
// 이벤트 쓰기. git 은 readShadow 자리(판정 · 화면 · 세션과 따로)에서 호출당 5초 · stdout 16 MiB. 공유 상태는 뮤텍스 하나 · 짧게(그 안에서
// I/O 없음). 원문(경로 · 브랜치 · 워크트리 · 오류 문구)은 이벤트 · 로그에 안 나간다 - 개수 · 사유 코드 · 지문뿐이다.

// ShadowReader 는 그림자가 마운트에 묻는 질문들이다(gitreader.Reader 가 만족한다). 그림자 전용 팩토리가 만든다 - 판정 리더와 같은 git 이되
// 호출당 시간 · 출력 상한과 줄인 로그를 건다(cmd/fd 의 serve).
type ShadowReader interface {
	Worktrees(ctx context.Context) ([]gitreader.Worktree, error)
	UncommittedPaths(ctx context.Context, worktree string) ([]string, error)
	BranchTip(ctx context.Context, branch string) (string, error)
	MergeBase(ctx context.Context, a, b string) (string, error)
	ChangedPaths(ctx context.Context, base, head string) ([]string, map[string]model.LineDelta, error)
	AheadBehind(ctx context.Context, ref, base string) (ahead, behind int, err error)
	TreeFacts(ctx context.Context, commit string, paths []string) (model.TreeFacts, error)
	UntrackedUnder(ctx context.Context, worktree, dir string, max int) ([]string, error)
}

// ShadowReaderFactory 는 저장소 경로 하나의 그림자 리더를 만든다.
type ShadowReaderFactory func(repoPath string) ShadowReader

// ShadowStreamSnap 은 기기 스트림 허브의 사실을 한 잠금으로 뜬다(api 허브 - 판정은 judge.HubStreams.Seen). pick 은 카드를 붙잡는 순간
// (T_cap) 부르고 배경 계산은 그 값만 쓴다 - 배경에서 허브를 다시 읽으면 T_cap 뒤의 끊김이 조용함으로 샌다.
type ShadowStreamSnap func() judge.HubStreams

// WithObsShadow 는 관측 그림자를 켠다. machine 은 마운트와 같은 저장소를 보는 기기(인증된 fd whoami 의 기기 id)다 - 비거나 꼴이 틀리면 끈다
// (ObsShadowMachineOK). 꺼져 있으면 넣기 · 붙잡기 · 일꾼 · git 이 0 이다.
func WithObsShadow(machine string, git ShadowReaderFactory, streamSnap ShadowStreamSnap) Option {
	return func(s *Service) {
		if !ObsShadowMachineOK(machine) || git == nil {
			return
		}
		s.shadow = &obsShadow{machine: machine, git: git, streamSnap: streamSnap}
	}
}

// AttachObsShadowStream 은 기기 스트림 허브의 스냅숏 함수를 관측 리더와 그림자에 건다(api 가 허브를 만든 뒤 부른다 - 서비스가 허브보다
// 먼저 선다). 그림자가 꺼져 있으면 관측 리더에만 건다.
func (s *Service) AttachObsShadowStream(f ShadowStreamSnap) {
	if f == nil {
		return
	}
	s.streams.Store(&f) // 관측 리더의 「조용함」 확인도 같은 허브를 본다(obs_reader.go)
	if s.shadow == nil {
		return
	}
	s.shadow.mu.Lock()
	s.shadow.streamSnap = f
	s.shadow.mu.Unlock()
}

// WithObsShadowEvery 는 추출 칸을 바꾼다(기본 judge.ShadowSlot - 첫날 미실행이 5% 를 넘으면 넓힌다). 그림자가 꺼져 있거나 0 이하면 무시한다.
// WithObsShadow 뒤에 둔다.
func WithObsShadowEvery(d time.Duration) Option {
	return func(s *Service) {
		if s.shadow != nil && d > 0 {
			s.shadow.every = d
		}
	}
}

// ObsShadowMachineOK 는 FD_OBS_SHADOW 값이 기기 id 꼴인가다(1~128 자, 영숫자 · `-` · `_` · `.` · `:`).
func ObsShadowMachineOK(id string) bool {
	if id == "" || len(id) > 128 {
		return false
	}
	for _, r := range id {
		if !(r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || strings.ContainsRune("-_.:", r)) {
			return false
		}
	}
	return true
}

type shadowKey struct{ machine, project string }

type shadowRing struct {
	commits  []judge.ShadowCommit
	slot     int64
	hasSlot  bool
	queued   bool
	lastUsed time.Time
}

type shadowWait struct {
	key      shadowKey
	axis, wt string
	gen      string
	tm       time.Time
	vals     []string
	deadline time.Time
}

type shadowObsJob struct {
	key shadowKey
	c   judge.ShadowCommit
}

// obsShadow 는 그림자 하나의 상태다. mu 아래 칸만 여러 고루틴이 만진다(요청 경로의 noteCommit · 자리 잡기, 일꾼).
type obsShadow struct {
	s          *Service
	machine    string
	git        ShadowReaderFactory
	streamSnap ShadowStreamSnap
	mono       func() time.Duration
	every      time.Duration // 추출 칸
	deadline   time.Duration // 작업 하나의 기한(기본 judge.ShadowJobDeadline - 시험만 줄인다)
	beatEvery  time.Duration // 맥박 간격(기본 judge.ShadowBeatEvery - 시험은 늘려 손으로 친다)
	batchEvery time.Duration // 배치 창(기본 judge.ShadowBatchEvery - 섞은 부하 시험은 줄여 부하 중에 배치 쓰기를 싣는다)

	obsQ    chan shadowObsJob
	pickQ   chan *pickCapture
	pickSem chan struct{}
	stop    chan struct{}
	done    chan struct{}  // 두 일꾼이 다 끝나면 닫힌다
	workers sync.WaitGroup // 관측 쌍 일꾼 · pick 일꾼
	idle    sync.WaitGroup // 넣은 작업이 끝나면 준다(시험이 기다린다)
	closing sync.Once
	ctx     context.Context    // 작업 · 이벤트 쓰기의 바탕 - close 가 끊는다(종료가 작업 기한을 기다리지 않게)
	cancel  context.CancelFunc //

	// commits 는 커밋 순번이다: noteCommit 이 커밋 확인 뒤 하나씩 올리고, pick 은 T_cap 에 읽는다(ShadowPickSeen - 시계가 아니라 순서).
	commits atomic.Int64

	// writeBatch 는 배치 쓰기다(시험이 실패를 끼운다).
	writeBatch func(ctx context.Context, lines []store.EventLine) error
	// cutHook 은 배치 직렬화(뮤텍스 밖) 앞에 부르는 시험 끼움이다 - 직렬화가 멈춰도 운영 PUT 이 안 막힘을 잰다.
	cutHook func()
	// pickHook 은 pick 배경 계산의 첫머리에 부르는 시험 끼움이다 - T_cap 과 배경 계산 사이에 허브가 바뀌어도 판정이 T_cap 의 사실로 남음을 잰다.
	pickHook func()
	// pickMerging · pickMerged 는 pick 작업의 계수를 누계에 합치기 직전 · 직후 부르는 시험 끼움이다 - 합치기에 들어설 때 자리가 이미 비었고,
	// 누계에 보인 작업의 자리가 비었음을 잰다.
	pickMerging, pickMerged func()

	mu        sync.Mutex
	rings     map[shadowKey]*shadowRing
	waits     []shadowWait
	memo      map[string]judge.ShadowFact
	cur       map[string]*judge.ShadowTally // 프로젝트 → 이번 배치
	cum       map[string]*judge.ShadowTally // 범위 → 기동 뒤 누계(/metrics)
	budget    *judge.ShadowEventBudget
	preciseRR int
	// treeAsk 는 프로젝트마다 마지막으로 읽은 「나무를 묻는가」(발급 tree_paths 가 있나)다 - 배경 읽기 없이 통째로 빠지는 관측(대기열 넘침
	// 등)의 나무 예정을 세는 데 쓴다. 배경 읽기가 있으면 그 읽기의 값이 이긴다.
	treeAsk map[string]bool
	// 배치
	boot               string
	batch              int64
	from               time.Time
	lastWall           time.Time
	lastMono           time.Duration
	alive              time.Duration
	pending            []shadowBatch
	dbPrev             store.DBStats
	ageRole, ageRoleCm map[string]*judge.ShadowHist
	put, putCum        map[string]int64
	events, batches    map[string]int64
	eventsCur          map[string]int64
	batchesCur         map[string]int64 // 이번 배치 구간의 배치 쓰기 결과(서버 줄은 차분을 싣는다 - 누계를 실으면 읽는 쪽 합이 겹쳐 센다)
}

type shadowBatch struct {
	batch int64
	lines []store.EventLine
}

// start 는 일꾼을 띄운다(New 가 부른다).
func (sh *obsShadow) start(s *Service) {
	sh.s = s
	if sh.mono == nil {
		boot := time.Now()
		sh.mono = func() time.Duration { return time.Since(boot) }
	}
	if sh.deadline <= 0 {
		sh.deadline = judge.ShadowJobDeadline
	}
	if sh.beatEvery <= 0 {
		sh.beatEvery = judge.ShadowBeatEvery
	}
	if sh.batchEvery <= 0 {
		sh.batchEvery = judge.ShadowBatchEvery
	}
	if sh.every <= 0 {
		sh.every = judge.ShadowSlot
	}
	sh.obsQ = make(chan shadowObsJob, judge.ShadowQueueMax)
	sh.pickQ = make(chan *pickCapture, 1)
	sh.pickSem = make(chan struct{}, 1)
	sh.stop, sh.done = make(chan struct{}), make(chan struct{})
	sh.rings, sh.memo = map[shadowKey]*shadowRing{}, map[string]judge.ShadowFact{}
	sh.cur, sh.cum = map[string]*judge.ShadowTally{}, map[string]*judge.ShadowTally{}
	sh.ageRole, sh.ageRoleCm = map[string]*judge.ShadowHist{}, map[string]*judge.ShadowHist{}
	sh.put, sh.putCum, sh.events, sh.batches, sh.eventsCur, sh.batchesCur = map[string]int64{}, map[string]int64{}, map[string]int64{},
		map[string]int64{}, map[string]int64{}, map[string]int64{}
	sh.treeAsk = map[string]bool{}
	sh.ctx, sh.cancel = context.WithCancel(context.Background())
	var b [8]byte
	_, _ = rand.Read(b[:])
	sh.boot = hex.EncodeToString(b[:])
	if sh.writeBatch == nil {
		sh.writeBatch = s.st.LogEventBatch
	}
	now := s.now()
	// 예산은 원장의 지난 1시간 수로 시작한다 - 재기동해도 다시 차지 않는다. 기동을 붙들지 않게 기한을 둔다(못 세면 꽉 찬 것으로).
	cctx, ccancel := context.WithTimeout(sh.ctx, shadowWriteTimeout)
	n, err := s.st.CountEvents(cctx, judge.EventObsDisagree, now.Add(-time.Hour))
	ccancel()
	if err != nil {
		n = judge.ShadowEventHourMax // 못 셌으면 이번 시간은 꽉 찬 것으로 친다(넘치는 쪽보다 빠지는 쪽)
		s.log.Warn("그림자: 지난 1시간 불일치 이벤트 수를 못 셌다 - 이번 시간 예산을 다 쓴 것으로 시작한다", "reason", "count_failed")
	}
	sh.budget = judge.NewShadowEventBudget(now, n)
	sh.dbPrev = s.st.DBStats()
	sh.from, sh.lastWall, sh.lastMono = now, now, sh.mono()
	sh.workers.Add(2)
	go sh.pairLoop()
	go sh.pickLoop()
	go func() {
		sh.workers.Wait()
		close(sh.done)
	}()
}

// shadowWriteTimeout 은 그림자의 원장 쓰기 · 세기 하나의 상한이다(이벤트 · 배치 · 기동 때 예산 세기 - 느린 DB 가 그림자를 붙들지 않게).
const shadowWriteTimeout = 10 * time.Second

// pairLoop 는 관측 쌍 작업과 맥박을 돈다.
func (sh *obsShadow) pairLoop() {
	defer sh.workers.Done()
	beat := time.NewTicker(sh.beatEvery)
	defer beat.Stop()
	for {
		select {
		case <-sh.stop:
			return
		case j := <-sh.obsQ:
			sh.guard(func() { sh.runPair(j) })
			sh.idle.Done()
		case <-beat.C:
			sh.guard(sh.beat)
		}
	}
}

// pickLoop 는 pick 작업만 돈다 - pick 의 배경 읽기(버전 대조)가 앞에서 도는 관측 쌍 작업(최대 작업 기한)을 기다리면 그 사이 들어온 관측이
// superseded 로 빠진다. 자리가 하나라 배경 계산도 한 번에 하나다.
//
// ★ 자리를 돌려준 **뒤에** 계수를 누계에 합친다 - 누계에 이 작업이 보이면 자리는 이미 비었다(앞 pick 의 done 을 누계로 보고 다음 pick 을
// 부르는 쪽이 자리 반환을 스케줄 운에 기대지 않는다). 그사이 다음 pick 이 자리를 잡아도 그 작업은 대기열(1)에 서서 이 일꾼이 이벤트까지 쓴
// 뒤에 돈다 - 자리 하나 · 대기열 하나라 endPick 의 넣기는 막히지 않는다. 패닉한 작업도 그때까지 센 계수는 합친다(합치기를 defer 로 두던 때와
// 같다).
//
// ★ 종료(close - 바탕 문맥을 먼저 끊고 stop 을 닫는다)가 시작되면 접수한 작업을 돌리지 않고 cancelled 로 센다(자리 · idle 정리) - 버리면 계수에도
// 없고 자리 · idle 이 새며, 끊긴 문맥에서 돌리면 read_failed 로 잘못 센다. 바퀴마다 종료를 먼저 보고(대기열과 함께 준비됐으면 운에 맡기지 않는다)
// 남은 대기열을 비운다. 비우기는 endPick 의 넣기와 같은 잠금 안이라 그 뒤의 넣기는 없다(endPick 이 종료를 보고 취소로 센다). 막혀 있는 동안 둘이
// 함께 준비돼 대기열 갈래로 깨면 그 작업도 종료를 보고 돌리지 않는다.
func (sh *obsShadow) pickLoop() {
	defer sh.workers.Done()
	for {
		select {
		case <-sh.stop:
			sh.drainPicks()
			return
		default:
		}
		select {
		case <-sh.stop:
			sh.drainPicks()
			return
		case c := <-sh.pickQ:
			if sh.ctx.Err() != nil {
				sh.mu.Lock()
				sh.cancelPickLocked(c)
				sh.mu.Unlock()
				sh.idle.Done()
				continue
			}
			out := &pickOut{t: judge.NewShadowTally()}
			sh.guard(func() { sh.runPick(c, out) })
			<-sh.pickSem
			sh.guard(func() {
				if sh.pickMerging != nil {
					sh.pickMerging()
				}
				sh.merge(c.project, out.t)
				if sh.pickMerged != nil {
					sh.pickMerged()
				}
				sh.emit(c.project, out.events)
			})
			sh.idle.Done()
		}
	}
}

// drainPicks 는 종료 때 대기열에 남은 접수(자리 하나라 많아야 하나)를 cancelled 로 센다(sh.mu 안 - endPick 의 넣기와 같은 잠금).
func (sh *obsShadow) drainPicks() {
	sh.mu.Lock()
	defer sh.mu.Unlock()
	select {
	case c := <-sh.pickQ:
		sh.cancelPickLocked(c)
		sh.idle.Done()
	default:
	}
}

// cancelPickLocked 는 접수했지만 돌리지 않을 pick 작업 하나를 cancelled 로 세고 그 자리를 돌려준다(sh.mu 안 - 자리 받기는 그 작업이 쥔 것이라
// 막히지 않는다).
func (sh *obsShadow) cancelPickLocked(c *pickCapture) {
	sh.tallyLocked(c.project, func(t *judge.ShadowTally) { t.PickJobs["cancelled"]++ })
	<-sh.pickSem
}

// pickOut 은 pick 배경 계산 하나가 채우는 계수 · 불일치 이벤트다(pickLoop 가 자리를 돌려준 뒤 합치고 쓴다).
type pickOut struct {
	t      *judge.ShadowTally
	events []judge.ShadowDisagree
}

// guard 는 작업 하나를 돌리고 그 패닉을 거둔다 - 그림자는 운영 서버를 넘어뜨리지 않는다(그 작업의 계수만 잃는다: 예정 > 결말이 유실로 남는다).
func (sh *obsShadow) guard(fn func()) {
	defer func() {
		if r := recover(); r != nil {
			sh.s.log.Error("그림자: 작업이 패닉했다 - 그 작업만 버린다", "reason", "panic")
		}
	}()
	fn()
}

// close 는 일꾼을 세우고 남은 배치를 쓴다(Service.Close). budget 안에 끝난다: 작업 · 이벤트 쓰기의 바탕 ctx 를 먼저 끊어 도는 작업이 기한
// (20초)을 기다리지 않게 하고, 일꾼이 budget 안에 안 서면 기다리지 않고 지금까지의 배치만 남은 몫으로 쓴다. 못 쓴 배치는 dropped 로 세고
// 경고한다 - 그림자는 측정 장치라 기존 뒤 읽기(변경집합 · ref 관측)의 종료를 밀어내지 않는다. 0 이하 budget 은 기다리지 않는다.
func (sh *obsShadow) close(budget time.Duration) {
	sh.closing.Do(func() {
		end := time.Now().Add(budget)
		sh.cancel()
		close(sh.stop)
		wait := time.NewTimer(max(budget, 0))
		defer wait.Stop()
		select {
		case <-sh.done:
		case <-wait.C:
			sh.s.log.Warn("그림자: 종료 예산 안에 일꾼이 안 섰다 - 기다리지 않고 남은 배치만 쓴다", "reason", "close_budget", "budget", budget.String())
		}
		sh.cutBatch(sh.s.now())
		ctx, cancel := context.WithDeadline(context.Background(), end)
		defer cancel()
		if left := sh.flushPendingCtx(ctx); left > 0 {
			sh.mu.Lock()
			sh.batches["dropped"] += int64(left)
			sh.mu.Unlock()
			sh.s.log.Warn("그림자: 종료 예산 안에 못 쓴 계수 배치를 버린다", "reason", "close_budget", "count", left)
		}
	})
}

func (sh *obsShadow) role(machine string) string {
	if machine == sh.machine {
		return "mount"
	}
	return "other"
}

// tallyLocked 는 프로젝트의 이번 배치 계수와 범위 누계에 fn 을 함께 건다.
func (sh *obsShadow) tallyLocked(project string, fn func(t *judge.ShadowTally)) {
	t, ok := sh.cur[project]
	if !ok {
		t = judge.NewShadowTally()
		sh.cur[project] = t
	}
	fn(t)
	scope := judge.ShadowScope(project)
	c, ok := sh.cum[scope]
	if !ok {
		c = judge.NewShadowTally()
		sh.cum[scope] = c
	}
	fn(c)
}

// ─────────────────────────────────────────────────────────────────────────────
// (가) 관측 쌍 - 커밋 뒤 추출
// ─────────────────────────────────────────────────────────────────────────────

// noteCommit 은 관측 적재 커밋 하나를 적는다(PutObservation 이 accepted 를 커밋으로 확인한 뒤). 커밋 순번을 매겨 모든 기기가 고리에 들고
// (pick 의 버전 고르기), 그림자 기기면 추출 규칙(열쇠마다 120초 칸의 첫 커밋)으로 예정을 뽑아 대기열에 넣는다 - 못 넣으면 그 자리에서
// queue_full. 예정은 이 자리에서 관측 단위 축 · 워크트리 축(상태 · 순수) 전부를 세운다 - 그 뒤 어디서 빠져도 분모에 남는다.
func (sh *obsShadow) noteCommit(machine, project string, c judge.ShadowCommit) {
	k := shadowKey{machine, project}
	sh.mu.Lock()
	defer sh.mu.Unlock()
	c.Num = sh.commits.Add(1)
	r := sh.ringLocked(k, c.At)
	r.commits = append(r.commits, c)
	if len(r.commits) > judge.ShadowRingMax {
		r.commits = r.commits[len(r.commits)-judge.ShadowRingMax:]
	}
	if machine != sh.machine {
		return
	}
	slot := judge.ShadowSlotOf(c.At, sh.every)
	if r.hasSlot && slot <= r.slot {
		return
	}
	r.slot, r.hasSlot = slot, true
	n := int64(c.Worktrees)
	sh.tallyLocked(project, func(t *judge.ShadowTally) { shadowPlanObs(t, n) })
	if !r.queued {
		select {
		case sh.obsQ <- shadowObsJob{key: k, c: c}:
			r.queued = true
			sh.idle.Add(1)
			return
		default:
		}
	}
	tree := sh.treeAsk[project]
	sh.tallyLocked(project, func(t *judge.ShadowTally) { shadowSkipObs(t, judge.NotRunQueueFull, n, tree) })
}

// shadowObsAxes 는 관측 하나에 한 번씩 예정인 축이다.
var shadowObsAxes = []string{judge.AxisWorktrees, judge.AxisDefaultTip}

// shadowWorktreeAxes 는 워크트리마다 늘 예정인 축이다: 상태 축(head · 브랜치 · 미커밋)과 순수 축(fork · changed · changed_delta · ahead).
// 짝 없는 · 미실행 워크트리도 이 축들로 센다. 나무는 발급한 tree_paths 가 있을 때만 워크트리마다 예정이다(shadowTreeAxis).
var shadowWorktreeAxes = []string{judge.AxisHead, judge.AxisBranch, judge.AxisUncommitted, judge.AxisFork, judge.AxisChanged,
	judge.AxisChangedDelta, judge.AxisAhead}

// shadowPlanObs 는 관측 하나를 예정으로 센다(추출 자리): 관측 단위 축 하나씩 · 워크트리 축은 관측 워크트리 수만큼. 나무는 여기서 안 센다 -
// 물을지는 배경 읽기의 발급 tree_paths 가 정한다(shadowTreeAxis).
func shadowPlanObs(t *judge.ShadowTally, n int64) {
	for _, a := range shadowObsAxes {
		t.Axis(a).Planned++
	}
	for _, a := range shadowWorktreeAxes {
		t.Axis(a).Planned += n
	}
}

// shadowSkipObs 는 예정을 세운 관측 하나를 통째로 못 돌린 것을 센다: 관측 단위 축 하나씩 · 워크트리 축은 워크트리 수만큼. tree 면 나무도
// 워크트리 수만큼 예정과 미실행을 함께 더한다(나무 예정은 추출 때 안 섰다).
func shadowSkipObs(t *judge.ShadowTally, why string, n int64, tree bool) {
	for _, a := range shadowObsAxes {
		t.Axis(a).Skip(why, 1)
	}
	for _, a := range shadowWorktreeAxes {
		t.Axis(a).Skip(why, n)
	}
	if tree {
		shadowTreeAxis(t, n).Skip(why, n)
	}
}

// shadowTreeAxis 는 나무 축 예정을 n 더하고 그 계수를 낸다 - 발급한 tree_paths 가 있으면 관측 답에 나무가 있든 없든 워크트리마다 예정이다
// (답이 나무를 빠뜨리면 fail_obs 로 남는다 - 「측정 안 한 성공」을 막는다).
func shadowTreeAxis(t *judge.ShadowTally, n int64) *judge.ShadowAxisCount {
	c := t.Axis(judge.AxisTree)
	c.Planned += n
	return c
}

// ringLocked 는 열쇠의 고리다(없으면 만든다). 15분 넘게 안 쓴 열쇠는 버리고, 열쇠가 상한이면 가장 오래 안 쓴 것을 버린다.
func (sh *obsShadow) ringLocked(k shadowKey, now time.Time) *shadowRing {
	for kk, r := range sh.rings {
		if now.Sub(r.lastUsed) > judge.ShadowKeyIdle && !r.queued {
			delete(sh.rings, kk)
		}
	}
	r, ok := sh.rings[k]
	if !ok {
		if len(sh.rings) >= judge.ShadowKeysMax {
			var oldest shadowKey
			var at time.Time
			first := true
			for kk, rr := range sh.rings {
				if first || rr.lastUsed.Before(at) {
					oldest, at, first = kk, rr.lastUsed, false
				}
			}
			delete(sh.rings, oldest)
		}
		r = &shadowRing{}
		sh.rings[k] = r
	}
	r.lastUsed = now
	return r
}

// pairRun 은 관측 쌍 작업 하나의 지역 상태다(뮤텍스 밖에서 쌓고 끝에 한 번 합친다).
type pairRun struct {
	sh      *obsShadow
	ctx     context.Context
	project string
	t       *judge.ShadowTally
	events  []judge.ShadowDisagree
	waits   []shadowWait
	g       ShadowReader
	repo    string
	// mountUnc 는 이번 작업이 마운트에서 읽은 미커밋 경로(워크트리마다)다 - 정밀 표본 후보가 여기서 나온다(다시 안 읽는다).
	mountUnc map[string][]string
	// tree 는 이 관측에 나무를 묻는가(발급 tree_paths 가 있나)다 - 워크트리마다 나무 예정을 세운다.
	tree bool
}

// ask 는 마운트 질문 하나를 그림자 자리에서 부르고 그림자 git 수를 센다. 기한이 지났으면 부르지 않고 거짓이다(deadline).
func (p *pairRun) ask(fn func(ctx context.Context) error) (error, bool) {
	if p.ctx.Err() != nil {
		return nil, false
	}
	p.t.ShadowGit++
	err := withSlot(p.sh.s.dc, p.ctx, readShadow, func(err error) error { return err }, func() error { return fn(p.ctx) })
	if err != nil && p.ctx.Err() != nil {
		return nil, false
	}
	return err, true
}

// mountFail 은 마운트 실패의 사유 코드다(상한 넘침은 too_large).
func mountFail(err error) string {
	if errors.Is(err, gitreader.ErrStdoutOverflow) {
		return "too_large"
	}
	if c := gitreader.ReasonCode(err); c != "" {
		return c
	}
	return "failed"
}

// record 는 축 하나의 결과를 더하고, 이벤트 · moved 대기를 남긴다.
func (p *pairRun) record(axis string, res string, d judge.ShadowDisagree, wait *shadowWait) {
	p.t.Axis(axis).Add(res)
	if res != judge.ShadowDiffer {
		return
	}
	if judge.ShadowStateAxis(axis) {
		if wait != nil {
			p.waits = append(p.waits, *wait)
		}
		return
	}
	d.Axis, d.Class = axis, "differ"
	p.events = append(p.events, d)
}

// runPair 는 관측 쌍 작업 하나다(3.3).
func (sh *obsShadow) runPair(j shadowObsJob) {
	s := sh.s
	ctx, cancel := context.WithTimeout(sh.ctx, sh.deadline)
	defer cancel()
	p := &pairRun{sh: sh, ctx: ctx, project: j.key.project, t: judge.NewShadowTally(), mountUnc: map[string][]string{}}
	defer sh.finishPair(j, p)
	n := int64(j.c.Worktrees)

	// 1. 좁은 읽기 하나 - 연결을 놓는다. 그 뒤에 git.
	var data store.ObsShadowData
	err := s.st.ReadTx(ctx, func(q store.Reader) error {
		var err error
		data, err = store.ObsShadowView(ctx, q, j.key.project, []string{j.key.machine})
		return err
	})
	if err != nil {
		p.tree = sh.treeAskOf(j.key.project)
		p.skipAll(judge.NotRunDeadline, n)
		return
	}
	p.tree = len(data.TreePaths) > 0
	sh.mu.Lock()
	sh.treeAsk[j.key.project] = p.tree
	sh.mu.Unlock()
	row, ok := data.Repos[j.key.machine]
	switch {
	case !ok:
		p.skipAll(judge.NotRunNoRow, n)
		return
	case (judge.ShadowVer{Gen: row.Gen, Seq: row.Seq}) != j.c.Ver:
		// 그 새 관측은 자기 칸에서 따로 예정되거나 안 된다 - 바꿔 치지 않는다.
		p.skipAll(judge.NotRunSuperseded, n)
		return
	}
	p.resolveWaits(j.key, row)
	p.g, p.repo = sh.git(data.ProjectPath), data.ProjectPath
	sh.comparePair(p, row, data)
}

// skipAll 은 예정을 세운 이 관측을 통째로 못 돌린 것이다(n = 관측 워크트리 수).
func (p *pairRun) skipAll(why string, n int64) { shadowSkipObs(p.t, why, n, p.tree) }

// treeAskOf 는 프로젝트의 마지막 「나무를 묻는가」다.
func (sh *obsShadow) treeAskOf(project string) bool {
	sh.mu.Lock()
	defer sh.mu.Unlock()
	return sh.treeAsk[project]
}

// obsAxisVals 는 관측 워크트리의 상태 축 값이다(moved 판정과 비교가 같은 함수를 쓴다).
func obsBranchVal(w judge.ObsWorktree) string {
	if w.Detached {
		return "(detached)"
	}
	return deref(w.Branch)
}

func mountBranchVal(w gitreader.Worktree) string {
	if w.Detached {
		return "(detached)"
	}
	return w.ShortBranch()
}

func deref(p *string) string {
	if p == nil {
		return ""
	}
	return *p
}

func one(v string) []string {
	if v == "" {
		return nil
	}
	return []string{v}
}

// comparePair 는 짝지은 관측 · 마운트를 축마다 견준다. 기한이 지나면 남은 축은 deadline 미실행이다.
func (sh *obsShadow) comparePair(p *pairRun, row store.ObsShadowRepo, data store.ObsShadowData) {
	n := int64(len(row.Worktrees))
	obsWT := map[string]judge.ObsWorktree{}
	var obsPaths []string
	for _, w := range row.Worktrees {
		obsWT[w.Path] = w
		obsPaths = append(obsPaths, w.Path)
	}
	base := judge.ShadowDisagree{V: 2, ShadowV: judge.ShadowVersion, Boot: sh.boot, MachineFP: judge.ShadowFP(p.project, row.Machine),
		Role: "mount", Scope: judge.ShadowScope(p.project), ObsAgeMS: sh.s.now().Sub(row.ObservedAt).Milliseconds()}

	// 워크트리 집합.
	var mwts []gitreader.Worktree
	err, ran := p.ask(func(ctx context.Context) error {
		var err error
		mwts, err = p.g.Worktrees(ctx)
		return err
	})
	if !ran {
		p.skipAll(judge.NotRunDeadline, n)
		return
	}
	if err != nil {
		p.t.Axis(judge.AxisWorktrees).Add(judge.ShadowFailMount)
		for _, a := range shadowWorktreeAxes {
			p.t.Axis(a).FailMount += n
		}
		if p.tree {
			shadowTreeAxis(p.t, n).FailMount += n
		}
		sh.compareTip(p, row, base)
		return
	}
	mountWT := map[string]gitreader.Worktree{}
	var mountPaths []string
	for _, w := range mwts {
		if !w.Bare {
			mountWT[w.Path] = w
			mountPaths = append(mountPaths, w.Path)
		}
	}
	tm := sh.s.now()
	d := base
	oo, om := judge.ShadowSetDiff(obsPaths, mountPaths)
	d.NObs, d.NMount, d.NOnlyObs, d.NOnlyMount = len(obsPaths), len(mountPaths), len(oo), len(om)
	p.record(judge.AxisWorktrees, judge.ShadowCompare(judge.ShadowFact{Vals: obsPaths}, judge.ShadowFact{Vals: mountPaths}), d,
		&shadowWait{axis: judge.AxisWorktrees, gen: row.Gen, tm: tm, vals: mountPaths})
	sh.compareTip(p, row, base)

	// 예정 워크트리 = 관측 ∪ 마운트. 한쪽에만 있으면 그 경로의 워크트리 축(상태 · 순수 · 나무)은 unpaired. 마운트에만 있는 것은 예정을
	// 더한다(관측 수로 먼저 셌다).
	union := slices.Clone(obsPaths)
	for _, mp := range mountPaths {
		if _, ok := obsWT[mp]; !ok {
			union = append(union, mp)
			for _, a := range shadowWorktreeAxes {
				p.t.Axis(a).Planned++
			}
		}
	}
	slices.Sort(union)
	var trees []judge.ObsTreeRead
	if t, ok := judge.DecodeObsTree(row.DefaultTree); ok {
		trees = append(trees, t)
	}
	for _, w := range row.Worktrees {
		if t, ok := judge.DecodeObsTree(w.Tree); ok {
			trees = append(trees, t)
		}
	}
	for _, wt := range union {
		ow, inObs := obsWT[wt]
		mw, inMount := mountWT[wt]
		if p.tree {
			shadowTreeAxis(p.t, 1)
		}
		if !inObs || !inMount {
			for _, a := range shadowWorktreeAxes {
				p.t.Axis(a).Skip(judge.NotRunUnpaired, 1)
			}
			if p.tree {
				p.t.Axis(judge.AxisTree).Skip(judge.NotRunUnpaired, 1)
			}
			continue
		}
		sh.compareWorktree(p, row, data, ow, mw, base, trees)
	}
	sh.precise(p, row, obsWT, base)
}

// compareTip 은 기본 로컬 끝(관측 하나 단위 상태 축)이다.
func (sh *obsShadow) compareTip(p *pairRun, row store.ObsShadowRepo, base judge.ShadowDisagree) {
	var tip string
	err, ran := p.ask(func(ctx context.Context) error {
		var err error
		tip, err = p.g.BranchTip(ctx, row.DefaultName)
		return err
	})
	if !ran {
		p.t.Axis(judge.AxisDefaultTip).Skip(judge.NotRunDeadline, 1)
		return
	}
	of := judge.ShadowFact{Vals: one(deref(row.DefaultLocalSHA))}
	if row.DefaultLocalSHA == nil {
		of.Fail = "missing"
	}
	mf := judge.ShadowFact{Vals: one(tip)}
	if err != nil {
		mf.Fail = mountFail(err)
	}
	p.record(judge.AxisDefaultTip, judge.ShadowCompare(of, mf), base,
		&shadowWait{axis: judge.AxisDefaultTip, gen: row.Gen, tm: p.sh.s.now(), vals: mf.Vals})
}

// compareWorktree 는 짝지은 워크트리 하나의 축들이다. 미커밋을 먼저 읽는다(늦을수록 late 가 는다).
func (sh *obsShadow) compareWorktree(p *pairRun, row store.ObsShadowRepo, data store.ObsShadowData, ow judge.ObsWorktree,
	mw gitreader.Worktree, base judge.ShadowDisagree, trees []judge.ObsTreeRead) {

	errs := judge.DecodeObsErrors(ow.Errors)
	base.WorktreeFP = judge.ShadowFP(p.project, ow.Path)

	// 미커밋(마운트 해상도). 마운트 읽기 시각 − 관측 시각이 30초 넘으면 late(미실행 - S2 분모에 남는다).
	var mpaths []string
	tm := sh.s.now()
	err, ran := p.ask(func(ctx context.Context) error {
		var err error
		mpaths, err = p.g.UncommittedPaths(ctx, ow.Path)
		return err
	})
	switch {
	case !ran:
		p.t.Axis(judge.AxisUncommitted).Skip(judge.NotRunDeadline, 1)
	case tm.Sub(row.ObservedAt) > judge.ShadowLateAfter:
		p.t.Axis(judge.AxisUncommitted).Skip(judge.NotRunLate, 1)
	default:
		of := uncObsFact(ow, errs)
		mf := judge.ShadowFact{Vals: mpaths}
		if err != nil {
			mf.Fail = mountFail(err)
		} else {
			p.mountUnc[ow.Path] = mpaths
		}
		res := judge.ShadowCompare(of, mf)
		if res == judge.ShadowEqual || res == judge.ShadowDiffer {
			eq, onlyM, onlyO := judge.UncommittedAtMountResolution(mpaths, of.Vals)
			res = map[bool]string{true: judge.ShadowEqual, false: judge.ShadowDiffer}[eq]
			base.NOnlyMount, base.NOnlyObs = onlyM, onlyO
		}
		p.record(judge.AxisUncommitted, res, base, &shadowWait{axis: judge.AxisUncommitted, wt: ow.Path, gen: row.Gen, tm: tm, vals: mpaths})
	}

	// head · 브랜치(+detached).
	headObs := judge.ShadowFact{Vals: one(deref(ow.HeadSHA))}
	if _, bad := errs["head"]; bad {
		headObs.Fail = "axis_error"
	}
	p.record(judge.AxisHead, judge.ShadowCompare(headObs, judge.ShadowFact{Vals: one(mw.HEAD)}), base,
		&shadowWait{axis: judge.AxisHead, wt: ow.Path, gen: row.Gen, tm: tm, vals: one(mw.HEAD)})
	p.record(judge.AxisBranch, judge.ShadowCompare(judge.ShadowFact{Vals: one(obsBranchVal(ow))}, judge.ShadowFact{Vals: one(mountBranchVal(mw))}),
		base, &shadowWait{axis: judge.AxisBranch, wt: ow.Path, gen: row.Gen, tm: tm, vals: one(mountBranchVal(mw))})

	sh.comparePure(p, row, data, ow, errs, base, trees)
}

// uncObsFact 는 관측 미커밋 축의 값이다(errors · 칸 없음 · 잘림이면 fail_obs).
func uncObsFact(ow judge.ObsWorktree, errs map[string]string) judge.ShadowFact {
	if _, bad := errs["uncommitted"]; bad {
		return judge.ShadowFact{Fail: "axis_error"}
	}
	a, ok := judge.DecodeObsAxis(ow.Uncommitted)
	switch {
	case !ok:
		return judge.ShadowFact{Fail: "missing"}
	case a.Truncated:
		return judge.ShadowFact{Fail: "truncated"}
	}
	return judge.ShadowFact{Vals: a.Paths}
}

// comparePure 는 순수 축이다 - 관측이 쓴 sha 를 그대로 마운트에 넣어 같은 질문을 묻는다(fork = MergeBase(기본 로컬 끝, head), changed ·
// changed_delta = ChangedPaths(관측 fork, head), ahead = AheadBehind(head, 기본 로컬 끝), 나무 = TreeFacts(나무 커밋, 발급 tree_paths)).
// 마운트의 지금 main 은 안 본다. 기억은 (저장소, 축, 입력 sha, 물은 경로 지문)에 마운트 원답만.
func (sh *obsShadow) comparePure(p *pairRun, row store.ObsShadowRepo, data store.ObsShadowData, ow judge.ObsWorktree, errs map[string]string,
	base judge.ShadowDisagree, trees []judge.ObsTreeRead) {

	// 예정은 이미 섰다(순수 축 넷은 추출 때, 나무는 발급 tree_paths 가 있으면 comparePair 가 워크트리마다).
	axes := []string{judge.AxisFork, judge.AxisChanged, judge.AxisChangedDelta, judge.AxisAhead}
	if p.tree {
		axes = append(axes, judge.AxisTree)
	}
	head, local, fork := deref(ow.HeadSHA), deref(row.DefaultLocalSHA), deref(ow.ForkSHA)
	inputsMissing := func(shas ...string) bool {
		for _, v := range shas {
			if !judge.ObsIsSHA(v) {
				return true
			}
		}
		return false
	}
	for _, axis := range axes {
		var of, mf judge.ShadowFact
		var ok bool
		switch axis {
		case judge.AxisFork:
			of = judge.ShadowFact{Vals: one(fork)}
			if errs["fork"] != "" || ow.ForkSHA == nil || inputsMissing(head, local) {
				of.Fail = "axis_error"
				break
			}
			mf, ok = sh.memoAsk(p, axis, []string{local, head}, nil, func(ctx context.Context) (judge.ShadowFact, error) {
				v, err := p.g.MergeBase(ctx, local, head)
				return judge.ShadowFact{Vals: one(v)}, err
			})
		case judge.AxisChanged, judge.AxisChangedDelta:
			a, has := judge.DecodeObsAxis(ow.Changed)
			switch {
			case errs["changed"] != "" || !has || inputsMissing(fork, head):
				of.Fail = "axis_error"
			case a.Truncated:
				of.Fail = "truncated"
			case axis == judge.AxisChanged:
				of.Vals = a.Paths
			default:
				for k, d := range a.Delta {
					of.Vals = append(of.Vals, k+"\x00"+strconv.FormatInt(d.Add, 10)+"\x00"+strconv.FormatInt(d.Del, 10))
				}
			}
			if of.Fail != "" {
				break
			}
			// 같은 질문(ChangedPaths(fork, head)) 하나가 두 축의 답이다 - 물은 김에 짝 축의 답도 기억해 git 을 한 번만 띄운다.
			mf, ok = sh.memoAsk(p, axis, []string{fork, head}, nil, func(ctx context.Context) (judge.ShadowFact, error) {
				paths, delta, err := p.g.ChangedPaths(ctx, fork, head)
				var vals []string
				for k, d := range delta {
					vals = append(vals, k+"\x00"+strconv.Itoa(d.Added)+"\x00"+strconv.Itoa(d.Removed))
				}
				facts := map[string]judge.ShadowFact{judge.AxisChanged: {Vals: paths}, judge.AxisChangedDelta: {Vals: vals}}
				if err == nil {
					for a, f := range facts {
						if a != axis {
							sh.memoPut(p, a, []string{fork, head}, nil, f)
						}
					}
				}
				return facts[axis], err
			})
		case judge.AxisAhead:
			if errs["ahead"] != "" || ow.Ahead == nil || inputsMissing(head, local) {
				of.Fail = "axis_error"
				break
			}
			of.Vals = []string{strconv.FormatInt(*ow.Ahead, 10)}
			mf, ok = sh.memoAsk(p, axis, []string{head, local}, nil, func(ctx context.Context) (judge.ShadowFact, error) {
				a, _, err := p.g.AheadBehind(ctx, head, local)
				return judge.ShadowFact{Vals: []string{strconv.Itoa(a)}}, err
			})
		case judge.AxisTree:
			t, has := judge.DecodeObsTree(ow.Tree)
			switch {
			case errs["tree"] != "":
				of.Fail = "axis_error"
			case !has:
				of.Fail = "missing" // 발급했는데 답에 나무가 없다 - 실패로 남긴다(예정에서 빠지지 않는다)
			}
			if of.Fail != "" {
				break
			}
			var tf model.TreeFacts
			mf, ok = sh.memoAsk(p, axis, []string{t.Commit}, data.TreePaths, func(ctx context.Context) (judge.ShadowFact, error) {
				var err error
				tf, err = p.g.TreeFacts(ctx, t.Commit, data.TreePaths)
				raw, _ := json.Marshal(tf)
				return judge.ShadowFact{Vals: []string{string(raw)}}, err
			})
			if !ok {
				break
			}
			if mf.Fail == "" && len(mf.Vals) == 1 {
				_ = json.Unmarshal([]byte(mf.Vals[0]), &tf)
			}
			v := judge.ShadowTreeCompare(t, []string{head}, data.TreePaths, tf, mf.Fail, utf8.ValidString)
			p.t.TreeMissing += int64(v.Missing)
			if fork != "" && fork != head {
				if _, hit := judge.ObsTreeAt(trees, fork, data.TreePaths); hit {
					p.t.ForkTree["hit"]++
				} else {
					p.t.ForkTree["miss"]++
				}
			}
			p.record(axis, v.Result, base, nil)
			continue
		}
		if of.Fail != "" {
			p.t.Axis(axis).Add(judge.ShadowFailObs)
			continue
		}
		if !ok {
			p.t.Axis(axis).Skip(judge.NotRunDeadline, 1)
			continue
		}
		d := base
		oo, om := judge.ShadowSetDiff(of.Vals, mf.Vals)
		d.NObs, d.NMount, d.NOnlyObs, d.NOnlyMount = len(of.Vals), len(mf.Vals), len(oo), len(om)
		if axis == judge.AxisChanged {
			d.OnlyObsFP, d.OnlyMountFP = judge.ShadowFPs(p.project, oo), judge.ShadowFPs(p.project, om)
		}
		p.record(axis, judge.ShadowCompare(of, mf), d, nil)
	}
}

// memoAsk 는 순수 축 질문 하나다: 기억(저장소, 축, 입력 sha, 물은 경로 지문)에 있으면 그 마운트 원답, 없으면 묻고 성공한 답만 기억한다.
// 기한 때문에 못 물었으면 ok 거짓.
func (sh *obsShadow) memoAsk(p *pairRun, axis string, shas, asked []string, fn func(ctx context.Context) (judge.ShadowFact, error)) (judge.ShadowFact, bool) {
	key := shadowMemoKey(p, axis, shas, asked)
	sh.mu.Lock()
	v, hit := sh.memo[key]
	sh.mu.Unlock()
	if hit {
		return v, true
	}
	var f judge.ShadowFact
	err, ran := p.ask(func(ctx context.Context) error {
		var err error
		f, err = fn(ctx)
		return err
	})
	if !ran {
		return f, false
	}
	if err != nil {
		return judge.ShadowFact{Fail: mountFail(err)}, true
	}
	sh.memoPut(p, axis, shas, asked, f)
	return f, true
}

// memoKey 는 기억 열쇠다: (저장소, 축, 입력 sha, 물은 경로 지문).
func shadowMemoKey(p *pairRun, axis string, shas, asked []string) string {
	return strings.Join([]string{p.repo, axis, strings.Join(shas, ","), judge.ShadowFP(p.repo, strings.Join(asked, "\x00"))}, "\x01")
}

// memoPut 은 성공한 마운트 원답 하나를 기억한다(상한이면 통째로 비우고 다시 쌓는다).
func (sh *obsShadow) memoPut(p *pairRun, axis string, shas, asked []string, f judge.ShadowFact) {
	sh.mu.Lock()
	defer sh.mu.Unlock()
	if len(sh.memo) >= judge.ShadowMemoMax {
		sh.memo = map[string]judge.ShadowFact{}
	}
	sh.memo[shadowMemoKey(p, axis, shas, asked)] = f
}

// precise 는 미커밋 정밀 표본(S2b)이다: 작업당 하나, 마운트 미커밋에 `d/` 가 있는 짝지은 워크트리를 돌림으로 골라 그 디렉토리의 미추적 파일
// 전부(UntrackedUnder)를 관측의 그 아래 경로와 견준다 - 마운트 해상도 층이 못 보는 형제 파일 누락을 잡는다.
// 미커밋 축과 같은 성질이라 마운트 읽기 시각 − 관측 시각이 30초 넘으면 late 미실행이다(늦게 읽고 「다름」을 내지 않는다).
func (sh *obsShadow) precise(p *pairRun, row store.ObsShadowRepo, obsWT map[string]judge.ObsWorktree, base judge.ShadowDisagree) {
	type cand struct{ wt, dir string }
	var cands []cand
	wts := make([]string, 0, len(p.mountUnc))
	for wt := range p.mountUnc {
		wts = append(wts, wt)
	}
	slices.Sort(wts)
	for _, wt := range wts {
		for _, m := range p.mountUnc[wt] {
			if strings.HasSuffix(m, "/") {
				cands = append(cands, cand{wt, m})
			}
		}
	}
	if len(cands) == 0 {
		return
	}
	sh.mu.Lock()
	c := cands[sh.preciseRR%len(cands)]
	sh.preciseRR++
	sh.mu.Unlock()
	p.t.Precise.Planned++
	var files []string
	tm := sh.s.now()
	err, ran := p.ask(func(ctx context.Context) error {
		var err error
		files, err = p.g.UntrackedUnder(ctx, c.wt, c.dir, judge.ShadowUntrackedMax)
		return err
	})
	switch {
	case !ran:
		p.t.Precise.Skip(judge.NotRunDeadline, 1)
		return
	case tm.Sub(row.ObservedAt) > judge.ShadowLateAfter:
		p.t.Precise.Skip(judge.NotRunLate, 1)
		return
	}
	of := uncObsFact(obsWT[c.wt], judge.DecodeObsErrors(obsWT[c.wt].Errors))
	switch {
	case of.Fail != "":
		p.t.Precise.Add(judge.ShadowFailObs)
	case err != nil:
		p.t.Precise.Add(judge.ShadowFailMount)
	default:
		eq, onlyM, onlyO := judge.UntrackedComplete(files, of.Vals, c.dir)
		if eq {
			p.t.Precise.Add(judge.ShadowEqual)
			return
		}
		p.t.Precise.Add(judge.ShadowDiffer)
		d := base
		d.Axis, d.Class, d.WorktreeFP, d.NOnlyMount, d.NOnlyObs = "uncommitted_precise", "differ", judge.ShadowFP(p.project, c.wt), onlyM, onlyO
		p.events = append(p.events, d)
	}
}

// resolveWaits 는 이 열쇠의 moved 대기를 지금 행으로 푼다: (같은 세대, observed_at > T_m)이고 그 값 == 그때 마운트 값이면 moved, 아니면
// unresolved. 행이 아직 T_m 앞이면 기다린다(11분 넘으면 unresolved - beat 가 거둔다).
func (p *pairRun) resolveWaits(k shadowKey, row store.ObsShadowRepo) {
	mine := p.sh.takeWaits(func(w shadowWait) bool { return w.key == k && row.ObservedAt.After(w.tm) })
	wts := map[string]judge.ObsWorktree{}
	var paths []string
	for _, w := range row.Worktrees {
		wts[w.Path] = w
		paths = append(paths, w.Path)
	}
	for _, w := range mine {
		var now []string
		ow, has := wts[w.wt]
		switch w.axis {
		case judge.AxisWorktrees:
			now = paths
		case judge.AxisDefaultTip:
			now = one(deref(row.DefaultLocalSHA))
		case judge.AxisHead:
			now = one(deref(ow.HeadSHA))
		case judge.AxisBranch:
			now = one(obsBranchVal(ow))
		case judge.AxisUncommitted:
			if f := uncObsFact(ow, judge.DecodeObsErrors(ow.Errors)); f.Fail == "" {
				now = judge.FoldToMountDirs(w.vals, f.Vals)
			} else {
				has = false
			}
		}
		moved := row.Gen == w.gen && (has || w.wt == "") && judge.ShadowCompare(judge.ShadowFact{Vals: now}, judge.ShadowFact{Vals: w.vals}) ==
			judge.ShadowEqual
		if moved {
			p.t.Axis(w.axis).Moved++
		} else {
			p.unresolved(w)
		}
	}
}

// takeWaits 는 대기에서 take 가 참인 것을 꺼낸다(뮤텍스 아래, defer 로 놓는다).
func (sh *obsShadow) takeWaits(take func(shadowWait) bool) []shadowWait {
	sh.mu.Lock()
	defer sh.mu.Unlock()
	var out []shadowWait
	keep := sh.waits[:0]
	for _, w := range sh.waits {
		if take(w) {
			out = append(out, w)
		} else {
			keep = append(keep, w)
		}
	}
	sh.waits = keep
	return out
}

func (p *pairRun) unresolved(w shadowWait) {
	p.t.Axis(w.axis).Unresolved++
	d := judge.ShadowDisagree{V: 2, ShadowV: judge.ShadowVersion, Boot: p.sh.boot, MachineFP: judge.ShadowFP(w.key.project, w.key.machine),
		Role: "mount", Scope: judge.ShadowScope(w.key.project), Axis: w.axis, Class: "unresolved"}
	if w.wt != "" {
		d.WorktreeFP = judge.ShadowFP(w.key.project, w.wt)
	}
	p.events = append(p.events, d)
}

// finishPair 는 작업 하나의 지역 계수를 합치고(뮤텍스 아래 짧게) 이벤트를 쓴다(뮤텍스 밖).
func (sh *obsShadow) finishPair(j shadowObsJob, p *pairRun) {
	sh.mergePair(j, p)
	sh.emit(j.key.project, p.events)
}

// mergePair 는 finishPair 의 뮤텍스 구간이다(defer 로 놓는다 - 패닉을 guard 가 거둬도 잠금이 쥔 채 남지 않는다).
func (sh *obsShadow) mergePair(j shadowObsJob, p *pairRun) {
	sh.mu.Lock()
	defer sh.mu.Unlock()
	if r, ok := sh.rings[j.key]; ok {
		r.queued = false
	}
	for i := range p.waits {
		p.waits[i].key = j.key
		p.waits[i].deadline = p.waits[i].tm.Add(judge.ShadowMovedWait)
		if len(sh.waits) >= judge.ShadowWaitMax {
			// 대기 넘침은 unresolved 다(조용히 버리지 않는다).
			p.unresolved(p.waits[i])
			continue
		}
		sh.waits = append(sh.waits, p.waits[i])
	}
	sh.tallyLocked(j.key.project, func(t *judge.ShadowTally) { t.Merge(p.t) })
}

// merge 는 작업 하나의 지역 계수를 프로젝트 계수에 더한다(뮤텍스 아래 짧게).
func (sh *obsShadow) merge(project string, t *judge.ShadowTally) {
	sh.mu.Lock()
	defer sh.mu.Unlock()
	sh.tallyLocked(project, func(x *judge.ShadowTally) { x.Merge(t) })
}

// emit 은 불일치 이벤트들을 예산 안에서 쓴다(뮤텍스 · 다른 연결 없이 TryLogEvent, 쓰기마다 기한 - close 가 끊으면 바로 끝난다). 실패는
// 사유 코드 경고와 계수.
func (sh *obsShadow) emit(project string, evs []judge.ShadowDisagree) {
	for _, d := range evs {
		if !sh.allowEvent(project, d.Axis) {
			continue
		}
		res := "sent"
		ctx, cancel := context.WithTimeout(sh.ctx, shadowWriteTimeout)
		err := sh.s.st.TryLogEvent(ctx, judge.EventObsDisagree, project, "", json.RawMessage(judge.ShadowDisagreeBody(d)))
		cancel()
		if err != nil {
			res = "failed"
			sh.s.log.Warn("그림자: 불일치 이벤트를 못 썼다", "reason", "event_write_failed")
		}
		sh.countEvent(res)
	}
}

// allowEvent 는 이벤트 예산 하나를 쓴다(넘치면 suppressed 를 센다).
func (sh *obsShadow) allowEvent(project, axis string) bool {
	sh.mu.Lock()
	defer sh.mu.Unlock()
	if sh.budget.Allow(project+"\x00"+axis, sh.s.now()) {
		return true
	}
	sh.tallyLocked(project, func(t *judge.ShadowTally) { t.Suppressed++ })
	sh.events["suppressed"]++
	return false
}

func (sh *obsShadow) countEvent(res string) {
	sh.mu.Lock()
	defer sh.mu.Unlock()
	sh.events[res]++
	sh.eventsCur[res]++
}

// ─────────────────────────────────────────────────────────────────────────────
// (나) pick 쌍
// ─────────────────────────────────────────────────────────────────────────────

// pickCard 는 pick 이 실제로 쓴 카드 하나의 git 몫(참조 - 조립 뒤 바뀌지 않는다)이다.
type pickCard struct {
	machine, worktree string
	footprint         []string
	branchAdded       bool
	mountPartial      bool // 마운트 쪽 git 축 하나라도 실패
	gone              bool // 워크트리가 서버에서 사라졌다(마운트가 미커밋을 못 읽음)
	lastSignal        time.Time
}

// pickCapture 는 pick 하나에서 붙잡은 판정 재료다. sessionCardsAndRoots(readNow)가 카드 몫을, pick 의 겹침 자리가 호출 인자 · 결과를 채운다.
type pickCapture struct {
	project      string
	tcap         time.Time         // 카드를 붙잡은 서비스 시각(관측 나이 · 시간대 · 해상도 증거 시차의 기준)
	capNum       int64             // 그 순간의 커밋 순번(ShadowPickSeen - 본 관측을 가르는 기준)
	hub          *judge.HubStreams // 그 순간 뜬 기기 스트림 허브의 사실(허브가 안 걸렸으면 nil - 기기 몫 조용함을 확인 못 한다)
	cards        map[string]*pickCard
	live         []judge.LiveSession
	self, selfCC string
	paths        []string
	inCall       []model.Item
	result       []judge.Overlap
	called       bool
}

// setLive 는 pick 의 겹침 판정에 넣은 살아 있는 세션 목록(참조)과 요청 세션 · 대화를 붙잡는다. nil 이면 아무것도 안 한다.
func (c *pickCapture) setLive(live []judge.LiveSession, self, selfCC string) {
	if c != nil {
		c.live, c.self, c.selfCC = live, self, selfCC
	}
}

// setCall 은 pick 이 실제로 부른 OverlapsWithLive 의 대상 경로 · inCall · 결과(참조)를 붙잡는다. nil 이면 아무것도 안 한다.
func (c *pickCapture) setCall(paths []string, inCall []model.Item, result []judge.Overlap) {
	if c != nil {
		c.paths, c.inCall, c.result, c.called = paths, inCall, result, true
	}
}

// card 는 세션 id 의 카드 몫이다(없으면 만든다).
func (c *pickCapture) card(id string) *pickCard {
	pc, ok := c.cards[id]
	if !ok {
		pc = &pickCard{}
		c.cards[id] = pc
	}
	return pc
}

// tryPick 은 pick 진입에서 그림자 자리를 잡는다. 못 잡으면 busy 만 세고 nil 이다(아무것도 안 붙잡는다).
func (sh *obsShadow) tryPick(project string) *pickCapture {
	if sh == nil {
		return nil
	}
	select {
	case sh.pickSem <- struct{}{}:
		return &pickCapture{project: project, cards: map[string]*pickCard{}}
	default:
	}
	sh.mu.Lock()
	sh.tallyLocked(project, func(t *judge.ShadowTally) { t.PickJobs["busy"]++ })
	sh.mu.Unlock()
	return nil
}

// endPick 은 pick 이 끝난 자리다: 성공이고 겹침 자리가 채워졌으면 배경 작업으로 넘기고, 아니면 자리만 돌려준다. 넘기기는 일꾼의 종료 비우기와
// 같은 잠금(sh.mu) 안이다 - 종료가 시작됐으면(바탕 문맥이 끊겼다) 넣지 않고 cancelled 로 센다. 그래서 일꾼이 비우고 선 뒤 아무도 안 돌릴 작업이
// 대기열에 남지 않는다.
func (sh *obsShadow) endPick(c *pickCapture, ok bool) {
	if sh == nil || c == nil {
		return
	}
	if !ok || !c.called {
		<-sh.pickSem
		return
	}
	sh.mu.Lock()
	defer sh.mu.Unlock()
	if sh.ctx.Err() != nil {
		sh.cancelPickLocked(c)
		return
	}
	sh.idle.Add(1)
	sh.pickQ <- c // 자리 1 · 채널 1 - 잠금 안이어도 막히지 않는다
}

// runPick 은 pick 하나의 배경 계산이다(4.2). pick 일꾼이 pick 직후 돌린다(관측 쌍 작업 뒤에 줄 서지 않는다). 계수 · 이벤트는 out 에 채운다 -
// 누계에 합치고 쓰는 것은 자리를 돌려준 뒤의 pickLoop 몫이다.
func (sh *obsShadow) runPick(c *pickCapture, out *pickOut) {
	if sh.pickHook != nil {
		sh.pickHook()
	}
	s := sh.s
	ctx, cancel := context.WithTimeout(sh.ctx, sh.deadline)
	defer cancel()
	t := out.t
	// 판정 대상 카드만 센다 - 요청 세션 자신 · 같은 대화의 카드는 겹침 판정이 안 보므로 기기 몫 상태에도 안 든다.
	cards := map[string]*pickCard{}
	for id, card := range c.cards {
		if id != c.self && (c.selfCC == "" || liveCC(c.live, id) != c.selfCC) {
			cards[id] = card
		}
	}
	machines := map[string]bool{}
	for _, card := range cards {
		machines[card.machine] = true
	}
	var ms []string
	for m := range machines {
		ms = append(ms, m)
	}
	slices.Sort(ms)
	// 1. 좁은 읽기 하나 - 연결을 놓는다.
	var data store.ObsShadowData
	if err := s.st.ReadTx(ctx, func(q store.Reader) error {
		var err error
		data, err = store.ObsShadowView(ctx, q, c.project, ms)
		return err
	}); err != nil {
		t.PickJobs["read_failed"]++
		return
	}
	t.PickJobs["done"]++
	// 2. 본 버전 가르기(커밋 번호): 고리는 읽기 **뒤에** 찍는다 - 읽기가 본 커밋은 거의 늘 고리에 닿아 있다(ShadowPickSeen 의 남는 틈).
	rings := sh.ringsOf(c.project, ms)
	// 3. 기기 몫 상태 · 카드 관측.
	type devState struct {
		state, why  string
		age         time.Duration
		role, phase string
		usable      bool
	}
	dev := map[string]*devState{}
	obs := map[string]judge.ShadowCardObs{}
	for _, m := range ms {
		ds := &devState{role: sh.role(m), phase: "idle"}
		dev[m] = ds
		row, has := data.Repos[m]
		switch {
		case !has:
			ds.state, ds.why = judge.ObsDeviceState(judge.ShadowDeviceIn{})
			continue
		case !judge.ShadowPickSeen(rings[m].commits, rings[m].has, c.capNum, judge.ShadowVer{Gen: row.Gen, Seq: row.Seq}):
			ds.state = judge.NotRunSuperseded
			continue
		}
		ds.usable = true
		ds.age = c.tcap.Sub(row.ObservedAt)
		ds.state = judge.DevFresh
	}
	for id, card := range cards {
		ds := dev[card.machine]
		if judge.ShadowPhase(card.lastSignal, c.tcap) == "active" {
			ds.phase = "active"
		}
		if !ds.usable {
			continue
		}
		row := data.Repos[card.machine]
		ow, found := obsWorktreeFor(row.Worktrees, card.worktree)
		in := judge.ShadowDeviceIn{HasRow: true, Age: ds.age, LastSeen: row.LastSeen, ReceivedAt: row.ReceivedAt,
			Active: judge.ShadowPhase(card.lastSignal, c.tcap) == "active"}
		if c.hub != nil { // T_cap 의 허브 사실이다 - 여기서 허브를 다시 읽지 않는다
			in.HubSeen, in.HubKnown = c.hub.Seen(card.machine, row.ReceivedAt)
		}
		var co judge.ShadowCardObs
		if found {
			errs := judge.DecodeObsErrors(ow.Errors)
			if f := uncObsFact(ow, errs); f.Fail == "" {
				co.Unc, co.UncKnown = f.Vals, true
			} else if f.Fail == "truncated" {
				in.Truncated = true
			} else {
				in.AxisError = true
			}
			if card.branchAdded {
				a, ok := judge.DecodeObsAxis(ow.Changed)
				switch {
				case errs["changed"] != "" || !ok:
					in.AxisError = true
				case a.Truncated:
					in.Truncated = true
				default:
					co.Changed, co.ChangedKnown = a.Paths, true
				}
			}
		} else {
			in.AxisError = true
		}
		obs[id] = co
		st, why := judge.ObsDeviceState(in)
		ds.state, ds.why = judge.WorseDeviceState(ds.state, ds.why, st, why)
	}
	// 기기 몫 계수.
	for _, m := range ms {
		ds := dev[m]
		pc := t.PickOf(ds.role, ds.phase)
		pc.Devices++
		switch ds.state {
		case judge.NotRunSuperseded:
			pc.Superseded++
		case judge.DevFresh:
			pc.Fresh++
		case judge.DevQuiet:
			pc.Quiet++
		default:
			if pc.Unknown == nil {
				pc.Unknown = map[string]int64{}
			}
			pc.Unknown[ds.why]++
		}
		if ds.usable {
			pc.Age.Observe(ds.age.Seconds())
		}
	}
	// 4. 관측 판정 - 붙잡은 인자 그대로, git 몫만 관측으로. 발자국만으로 다시 부른 판정은 S4 분모에서 뺄 쌍을 가린다.
	mounts, footprints := map[string]judge.ShadowCardMount{}, map[string]judge.ShadowCardMount{}
	for id, card := range cards {
		m := judge.ShadowCardMount{Footprint: card.footprint, BranchAdded: card.branchAdded}
		footprints[id] = m
		if dev[card.machine].usable {
			mounts[id] = m
		}
	}
	obsClass := judge.ShadowPickRejudge(c.paths, c.live, c.self, c.selfCC, c.inCall, mounts, obs)
	fpHit := judge.ShadowFootprintHits(c.paths, c.live, c.self, c.selfCC, c.inCall, footprints)
	// 5. 마운트 판정 = 붙잡은 결과 그대로.
	mountHit := map[string]judge.Overlap{}
	for _, o := range c.result {
		mountHit[o.SessionID] = o
	}
	ids := make([]string, 0, len(cards))
	for id := range cards {
		ids = append(ids, id)
	}
	slices.Sort(ids)
	for _, id := range ids {
		card := cards[id]
		ds := dev[card.machine]
		oc, known := obsClass[id]
		if !known {
			oc = judge.ObsUnknown
		}
		if oc == judge.ObsNone && ds.state == judge.DevQuiet {
			oc = judge.ObsNoneQuiet
		}
		ov, hit := mountHit[id]
		mc := map[bool]string{true: judge.ObsOverlap, false: judge.ObsNone}[hit]
		switch {
		case card.gone:
			mc = "obs_only"
		case card.mountPartial && !hit:
			mc = "mount_partial"
		}
		t.Overlap[mc+"/"+oc]++
		if !hit || oc == judge.ObsUnknown {
			continue
		}
		if fpHit[id] {
			// 발자국만으로 이미 겹친다 - 관측 판정도 늘 겹침이라 견줄 것이 없다(분모를 묽히지 않게 따로 센다).
			t.FootprintPositive++
			continue
		}
		t.MountPositiveComparable++
		if oc == judge.ObsOverlap {
			continue
		}
		// 6. 놓침 - 해상도 산물인가(그림자 자리 안에서 미추적 파일 하나씩 - 그 목록을 읽은 시각이 증거 시차다), 아니면 관측 나이로.
		untracked, lag := sh.untrackedFor(ctx, t, data.ProjectPath, card.worktree, ov.Pairs, c.tcap)
		class := judge.ShadowMissClass(judge.ShadowResolutionArtifact(ov.Pairs, untracked), lag, ds.age)
		t.Missed[class]++
		if class != judge.MissResolution {
			out.events = append(out.events, judge.ShadowDisagree{V: 2, ShadowV: judge.ShadowVersion, Boot: sh.boot,
				MachineFP: judge.ShadowFP(c.project, card.machine), Role: ds.role, Scope: judge.ShadowScope(c.project), Axis: "pick",
				Class: class, WorktreeFP: judge.ShadowFP(c.project, card.worktree), NOnlyMount: len(ov.Pairs), ObsAgeMS: ds.age.Milliseconds()})
		}
	}
}

// shadowRingView 는 pick 이 본 버전을 가르는 데 쓰는 열쇠 하나의 고리 사본이다.
type shadowRingView struct {
	commits []judge.ShadowCommit
	has     bool
}

// ringsOf 는 기기들의 고리 사본이다(뮤텍스 아래 복사만).
func (sh *obsShadow) ringsOf(project string, ms []string) map[string]shadowRingView {
	sh.mu.Lock()
	defer sh.mu.Unlock()
	out := map[string]shadowRingView{}
	for _, m := range ms {
		if r, ok := sh.rings[shadowKey{m, project}]; ok {
			out[m] = shadowRingView{commits: slices.Clone(r.commits), has: true}
		}
	}
	return out
}

// hubSnap 은 지금 허브의 사실을 뜬다(허브가 안 걸렸으면 nil). 허브는 그림자 잠금 밖에서 읽는다.
func (sh *obsShadow) hubSnap() *judge.HubStreams {
	sh.mu.Lock()
	f := sh.streamSnap
	sh.mu.Unlock()
	if f == nil {
		return nil
	}
	h := f()
	return &h
}

// untrackedFor 는 놓친 겹침 쌍 가운데 `d/` 요약 상대 경로마다 마운트 미추적 파일 목록을 그림자 자리에서 읽는다. lag 은 마지막 목록을
// 다 읽은 시각 − T_cap 이다(해상도 산물 면제의 증거 시차 - judge.ShadowMissClass). 읽은 목록이 없으면 lag 은 0 이다(면제가 안 난다).
func (sh *obsShadow) untrackedFor(ctx context.Context, t *judge.ShadowTally, repo, worktree string, pairs [][2]string,
	tcap time.Time) (map[string][]string, time.Duration) {

	untracked := map[string][]string{}
	var lag time.Duration
	for _, pr := range pairs {
		if !strings.HasSuffix(pr[1], "/") {
			continue
		}
		if _, done := untracked[pr[1]]; done || ctx.Err() != nil {
			continue
		}
		g := sh.git(repo)
		t.ShadowGit++
		var files []string
		err := withSlot(sh.s.dc, ctx, readShadow, func(err error) error { return err }, func() error {
			var err error
			files, err = g.UntrackedUnder(ctx, worktree, pr[1], judge.ShadowUntrackedMax)
			return err
		})
		if err == nil {
			untracked[pr[1]] = files
			lag = max(lag, sh.s.now().Sub(tcap))
		}
	}
	return untracked, lag
}

func liveCC(live []judge.LiveSession, id string) string {
	for _, l := range live {
		if l.ID == id {
			return l.CCSessionID
		}
	}
	return ""
}

// obsWorktreeFor 는 카드 워크트리에 맞는 관측 워크트리다: 같은 경로, 없으면 그 경로를 품은 가장 긴 워크트리(카드는 워크트리의 하위 디렉토리를
// 쥘 수 있다).
func obsWorktreeFor(ws []judge.ObsWorktree, wt string) (judge.ObsWorktree, bool) {
	var best judge.ObsWorktree
	found := false
	for _, w := range ws {
		if w.Path == wt {
			return w, true
		}
		if strings.HasPrefix(wt, strings.TrimSuffix(w.Path, "/")+"/") && (!found || len(w.Path) > len(best.Path)) {
			best, found = w, true
		}
	}
	return best, found
}

// ─────────────────────────────────────────────────────────────────────────────
// 배치 (5.2)
// ─────────────────────────────────────────────────────────────────────────────

// beat 는 30초 맥박이다: 덮음을 더하거나(ShadowBeat) 배치를 끊고, 10분이 차면 배치를 낸다. 지난 moved 대기를 거둔다. 쓰기 · 직렬화는
// 뮤텍스 밖이다(guard 안에서 돈다).
func (sh *obsShadow) beat() {
	wall, mono := sh.s.now(), sh.mono()
	evs, cut := sh.beatLocked(wall, mono)
	for project, e := range evs {
		sh.emit(project, e)
	}
	if cut {
		sh.cutBatch(wall)
	}
	sh.flushPending()
}

// beatLocked 는 맥박의 뮤텍스 구간이다: 덮음 · 지난 대기. 배치를 끊어야 하면 cut 참(끊기는 cutBatch 가 뮤텍스 밖에서).
func (sh *obsShadow) beatLocked(wall time.Time, mono time.Duration) (map[string][]judge.ShadowDisagree, bool) {
	sh.mu.Lock()
	defer sh.mu.Unlock()
	alive, gap := judge.ShadowBeat(wall.Sub(sh.lastWall), mono-sh.lastMono)
	sh.lastWall, sh.lastMono = wall, mono
	var evs map[string][]judge.ShadowDisagree
	keep := sh.waits[:0]
	for _, w := range sh.waits {
		if wall.After(w.deadline) {
			p := &pairRun{sh: sh, project: w.key.project, t: judge.NewShadowTally()}
			p.unresolved(w)
			sh.tallyLocked(w.key.project, func(t *judge.ShadowTally) { t.Merge(p.t) })
			if evs == nil {
				evs = map[string][]judge.ShadowDisagree{}
			}
			evs[w.key.project] = append(evs[w.key.project], p.events...)
			continue
		}
		keep = append(keep, w)
	}
	sh.waits = keep
	if gap {
		// 맥박 사이가 길었거나 벽시계가 뒤로 갔다 - 그 사이는 덮음에 안 든다. 지금까지를 내고 새 배치를 지금부터 연다.
		return evs, true
	}
	sh.alive += alive
	return evs, wall.Sub(sh.from) >= sh.batchEvery
}

// shadowCut 은 뮤텍스 아래에서 떼어 낸 한 배치의 재료다(직렬화 · DB 통계는 뮤텍스 밖에서).
type shadowCut struct {
	batch                int64
	from, to             time.Time
	alive                time.Duration
	cur                  map[string]*judge.ShadowTally
	put, events, batches map[string]int64
	ageRole              map[string]*judge.ShadowHist
}

// cutBatch 는 이번 배치를 닫아 쓰기 대기에 넣는다. 뮤텍스 아래에서는 계수 맵을 새 것과 바꿔 떼어 내기만 하고, 정렬 · JSON · DB 통계는
// 밖에서 한다 - 운영 PUT 의 noteCommit 이 같은 뮤텍스를 기다리므로(그림자 설계 I1). 빈 배치(덮음 0 · 계수 0)는 안 낸다. 부르는 쪽은
// pairLoop(맥박)와 일꾼이 선 뒤의 close 뿐이라 둘이 겹치지 않는다(dbPrev 는 이 둘만 만진다).
func (sh *obsShadow) cutBatch(to time.Time) {
	c, ok := sh.takeCut(to)
	if !ok {
		return
	}
	if sh.cutHook != nil {
		sh.cutHook()
	}
	from, toS, alive := c.from.UTC().Format(time.RFC3339Nano), c.to.UTC().Format(time.RFC3339Nano), int64(c.alive/time.Second)
	server := buildinfo.Short(buildinfo.Self())
	var lines []store.EventLine
	projects := make([]string, 0, len(c.cur))
	for p := range c.cur {
		projects = append(projects, p)
	}
	slices.Sort(projects)
	for _, p := range projects {
		line := judge.ShadowTallyLine{V: 2, ShadowV: judge.ShadowVersion, Boot: sh.boot, Batch: c.batch, From: from, To: toS, AliveS: alive,
			Server: server, Scope: judge.ShadowScope(p), MountFP: judge.ShadowFP(p, sh.machine), ShadowTally: c.cur[p]}
		raw, _ := json.Marshal(line)
		lines = append(lines, store.EventLine{Kind: judge.EventObsShadowTally, Project: p, Payload: raw})
	}
	db := sh.s.st.DBStats()
	srv := judge.ShadowServerLine{V: 2, ShadowV: judge.ShadowVersion, Boot: sh.boot, Batch: c.batch, From: from, To: toS, AliveS: alive,
		Server: server, Locks: map[string]judge.ShadowWait{}, PoolWaits: db.PoolWaits - sh.dbPrev.PoolWaits,
		PoolWaitS: db.PoolWaitSeconds - sh.dbPrev.PoolWaitSeconds, ObsPut: c.put, AgeAtLoad: map[string]judge.ShadowHist{},
		Batches: c.batches, EventsSent: c.events}
	for sp, w := range db.Locks {
		prev := sh.dbPrev.Locks[sp]
		d := judge.ShadowWait{Count: w.Count - prev.Count, Sum: w.Sum - prev.Sum, NotAcquired: w.NotAcquired - prev.NotAcquired}
		for i := range w.Buckets {
			var b uint64
			if i < len(prev.Buckets) {
				b = prev.Buckets[i]
			}
			d.Buckets = append(d.Buckets, w.Buckets[i]-b)
		}
		srv.Locks[string(sp)] = d
	}
	for r, h := range c.ageRole {
		srv.AgeAtLoad[r] = *h
	}
	raw, _ := json.Marshal(srv)
	lines = append(lines, store.EventLine{Kind: judge.EventObsShadowTally, Payload: raw})
	sh.dbPrev = db
	sh.mu.Lock()
	defer sh.mu.Unlock()
	sh.pending = append(sh.pending, shadowBatch{batch: c.batch, lines: lines})
}

// takeCut 은 cutBatch 의 뮤텍스 구간이다: 배치 번호를 올리고 이번 계수 맵들을 새 것과 바꿔 떼어 낸다. 빈 배치면 거짓(창만 옮긴다).
func (sh *obsShadow) takeCut(to time.Time) (shadowCut, bool) {
	sh.mu.Lock()
	defer sh.mu.Unlock()
	empty := sh.alive == 0 && len(sh.put) == 0 && len(sh.eventsCur) == 0 && len(sh.batchesCur) == 0
	for _, t := range sh.cur {
		if !t.Empty() {
			empty = false
		}
	}
	if empty {
		sh.from = to
		return shadowCut{}, false
	}
	sh.batch++
	c := shadowCut{batch: sh.batch, from: sh.from, to: to, alive: sh.alive, cur: sh.cur, put: sh.put, events: sh.eventsCur,
		batches: sh.batchesCur, ageRole: sh.ageRole}
	sh.cur, sh.put, sh.eventsCur, sh.batchesCur, sh.ageRole = map[string]*judge.ShadowTally{}, map[string]int64{}, map[string]int64{},
		map[string]int64{}, map[string]*judge.ShadowHist{}
	sh.alive, sh.from = 0, to
	return c, true
}

func maps2(m map[string]int64) map[string]int64 {
	out := make(map[string]int64, len(m))
	for k, v := range m {
		out[k] = v
	}
	return out
}

// shadowPendingMax 는 못 쓴 배치를 쥐는 상한이다(넘으면 가장 오래된 것을 버리고 센다 - 그 구간은 덮음 · 계수 둘 다 없다).
const shadowPendingMax = 12

// flushPending 은 쓰기 대기 배치를 오래된 것부터 쓴다(배치마다 기한). 실패 · 결과 모름은 같은 (boot, batch) 로 다음 맥박에 다시 쓴다(읽는
// 쪽이 중복을 지운다).
func (sh *obsShadow) flushPending() {
	sh.flushPendingCtx(context.Background())
}

// flushPendingCtx 는 ctx 안에서 대기 배치를 쓰고 못 쓴 배치 수를 낸다(close 가 종료 예산을 건다).
func (sh *obsShadow) flushPendingCtx(base context.Context) int {
	for {
		b, left := sh.nextPending()
		if left == 0 {
			return 0
		}
		ctx, cancel := context.WithTimeout(base, shadowWriteTimeout)
		err := sh.writeBatch(ctx, b.lines)
		cancel()
		if err != nil {
			sh.countBatch("failed")
			sh.s.log.Warn("그림자: 계수 배치를 못 썼다 - 다음 맥박에 같은 배치로 다시 쓴다", "reason", "batch_write_failed", "count", b.batch)
			return left
		}
		sh.doneBatch()
	}
}

// nextPending 은 가장 오래된 대기 배치와 대기 수다(상한을 넘은 것은 버리고 dropped 로 센다).
func (sh *obsShadow) nextPending() (shadowBatch, int) {
	sh.mu.Lock()
	defer sh.mu.Unlock()
	if len(sh.pending) > shadowPendingMax {
		n := int64(len(sh.pending) - shadowPendingMax)
		sh.batches["dropped"] += n
		sh.batchesCur["dropped"] += n
		sh.pending = sh.pending[len(sh.pending)-shadowPendingMax:]
	}
	if len(sh.pending) == 0 {
		return shadowBatch{}, 0
	}
	return sh.pending[0], len(sh.pending)
}

func (sh *obsShadow) countBatch(res string) {
	sh.mu.Lock()
	defer sh.mu.Unlock()
	sh.batches[res]++
	sh.batchesCur[res]++
}

func (sh *obsShadow) doneBatch() {
	sh.mu.Lock()
	defer sh.mu.Unlock()
	sh.batches["written"]++
	sh.batchesCur["written"]++
	sh.pending = sh.pending[1:]
}

// noteLoad 는 관측 적재 한 건의 결과 · 역할별 수신 나이를 센다(PutObservation).
func (sh *obsShadow) noteLoad(machine string, tr ObsTrace) {
	if sh == nil {
		return
	}
	sh.mu.Lock()
	defer sh.mu.Unlock()
	res := tr.Result
	if res == "" {
		res = "error"
	}
	sh.put[res]++
	sh.putCum[res]++
	if tr.Loaded {
		for _, m := range []map[string]*judge.ShadowHist{sh.ageRole, sh.ageRoleCm} {
			h, ok := m[sh.role(machine)]
			if !ok {
				h = &judge.ShadowHist{}
				m[sh.role(machine)] = h
			}
			h.Observe(tr.AgeAtLoad.Seconds())
		}
	}
}

// ─────────────────────────────────────────────────────────────────────────────
// /metrics
// ─────────────────────────────────────────────────────────────────────────────

// ObsShadowMetrics 는 그림자의 기동 뒤 누계다(/metrics). 꺼져 있으면 Enabled 거짓 · 나머지 빈 값이다.
type ObsShadowMetrics struct {
	Enabled   bool
	ByScope   map[string]*judge.ShadowTally
	AgeByRole map[string]judge.ShadowHist
	Events    map[string]int64
	Batches   map[string]int64
}

// ObsShadowMetrics 는 지금의 누계 사본이다.
func (s *Service) ObsShadowMetrics() ObsShadowMetrics {
	sh := s.shadow
	if sh == nil {
		return ObsShadowMetrics{}
	}
	sh.mu.Lock()
	defer sh.mu.Unlock()
	out := ObsShadowMetrics{Enabled: true, ByScope: map[string]*judge.ShadowTally{}, AgeByRole: map[string]judge.ShadowHist{},
		Events: maps2(sh.events), Batches: maps2(sh.batches)}
	for k, t := range sh.cum {
		c := judge.NewShadowTally()
		c.Merge(t)
		out.ByScope[k] = c
	}
	for k, h := range sh.ageRoleCm {
		out.AgeByRole[k] = judge.ShadowHist{Buckets: slices.Clone(h.Buckets), Count: h.Count, Sum: h.Sum}
	}
	return out
}

// shadowCommit 은 PutObservation 이 커밋을 확인한 관측 하나를 그림자에 적는다.
func (s *Service) shadowCommit(machine, project, cred string, seq int64, observed time.Time, worktrees int) {
	if s.shadow == nil {
		return
	}
	s.shadow.noteCommit(machine, project, judge.ShadowCommit{Ver: judge.ShadowVer{Gen: judge.ShadowGen(cred), Seq: seq}, At: s.now(),
		ObservedAt: observed, Worktrees: worktrees})
}
