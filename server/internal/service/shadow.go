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
// 자원 격리(그림자 설계 I1): 일꾼 하나, 읽기는 store.ObsShadowView(필요한 칸 · 대상 기기만)로 짧은 ReadTx 하나 - 그 연결을 놓은 **뒤에** git ·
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

// ShadowStreamSeen 은 기기 machine 의 스트림이 since 뒤에 붙었거나 지금 붙어 있는가(seen)와, 허브가 since 뒤를 아는가(known - 서버가 그 뒤에
// 떴으면 모른다)다(api 허브).
type ShadowStreamSeen func(machine string, since time.Time) (seen, known bool)

// WithObsShadow 는 관측 그림자를 켠다. machine 은 마운트와 같은 저장소를 보는 기기(인증된 fd whoami 의 기기 id)다 - 비거나 꼴이 틀리면 끈다
// (ObsShadowMachineOK). 꺼져 있으면 넣기 · 붙잡기 · 일꾼 · git 이 0 이다.
func WithObsShadow(machine string, git ShadowReaderFactory, streamSeen ShadowStreamSeen) Option {
	return func(s *Service) {
		if !ObsShadowMachineOK(machine) || git == nil {
			return
		}
		s.shadow = &obsShadow{machine: machine, git: git, streamSeen: streamSeen}
	}
}

// AttachObsShadowStream 은 기기 스트림 허브의 확인 함수를 그림자에 건다(api 가 허브를 만든 뒤 부른다 - 서비스가 허브보다 먼저 선다). 그림자가
// 꺼져 있으면 아무것도 안 한다.
func (s *Service) AttachObsShadowStream(f ShadowStreamSeen) {
	if s.shadow == nil || f == nil {
		return
	}
	s.shadow.mu.Lock()
	s.shadow.streamSeen = f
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
	streamSeen ShadowStreamSeen
	mono       func() time.Duration
	every      time.Duration // 추출 칸
	deadline   time.Duration // 작업 하나의 기한(기본 judge.ShadowJobDeadline - 시험만 줄인다)
	beatEvery  time.Duration // 맥박 간격(기본 judge.ShadowBeatEvery - 시험은 늘려 손으로 친다)

	obsQ    chan shadowObsJob
	pickQ   chan *pickCapture
	pickSem chan struct{}
	stop    chan struct{}
	done    chan struct{}
	idle    sync.WaitGroup // 넣은 작업이 끝나면 준다(시험이 기다린다)
	closing sync.Once

	// writeBatch 는 배치 쓰기다(시험이 실패를 끼운다).
	writeBatch func(ctx context.Context, lines []store.EventLine) error

	mu        sync.Mutex
	rings     map[shadowKey]*shadowRing
	waits     []shadowWait
	memo      map[string]judge.ShadowFact
	cur       map[string]*judge.ShadowTally // 프로젝트 → 이번 배치
	cum       map[string]*judge.ShadowTally // 범위 → 기동 뒤 누계(/metrics)
	budget    *judge.ShadowEventBudget
	preciseRR int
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
	sh.put, sh.putCum, sh.events, sh.batches, sh.eventsCur = map[string]int64{}, map[string]int64{}, map[string]int64{}, map[string]int64{},
		map[string]int64{}
	var b [8]byte
	_, _ = rand.Read(b[:])
	sh.boot = hex.EncodeToString(b[:])
	if sh.writeBatch == nil {
		sh.writeBatch = s.st.LogEventBatch
	}
	now := s.now()
	// 예산은 원장의 지난 1시간 수로 시작한다 - 재기동해도 다시 차지 않는다.
	n, err := s.st.CountEvents(context.Background(), judge.EventObsDisagree, now.Add(-time.Hour))
	if err != nil {
		n = judge.ShadowEventHourMax // 못 셌으면 이번 시간은 꽉 찬 것으로 친다(넘치는 쪽보다 빠지는 쪽)
		s.log.Warn("그림자: 지난 1시간 불일치 이벤트 수를 못 셌다 - 이번 시간 예산을 다 쓴 것으로 시작한다", "reason", "count_failed")
	}
	sh.budget = judge.NewShadowEventBudget(now, n)
	sh.dbPrev = s.st.DBStats()
	sh.from, sh.lastWall, sh.lastMono = now, now, sh.mono()
	go sh.loop()
}

func (sh *obsShadow) loop() {
	defer close(sh.done)
	beat := time.NewTicker(sh.beatEvery)
	defer beat.Stop()
	for {
		select {
		case <-sh.stop:
			return
		case j := <-sh.obsQ:
			sh.guard(func() { sh.runPair(j) })
			sh.idle.Done()
		case c := <-sh.pickQ:
			sh.guard(func() { sh.runPick(c) })
			<-sh.pickSem
			sh.idle.Done()
		case <-beat.C:
			sh.beat()
		}
	}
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

// close 는 일꾼을 세우고 남은 배치를 쓴다(Service.Close).
func (sh *obsShadow) close() {
	sh.closing.Do(func() {
		close(sh.stop)
		<-sh.done
		sh.mu.Lock()
		sh.cutBatchLocked(sh.s.now())
		sh.mu.Unlock()
		sh.flushPending()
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

// noteCommit 은 관측 적재 커밋 하나를 적는다(PutObservation 이 accepted 를 커밋으로 확인한 뒤). 모든 기기가 고리에 들고(pick 의 버전
// 고르기), 그림자 기기면 추출 규칙(열쇠마다 120초 칸의 첫 커밋)으로 예정을 뽑아 대기열에 넣는다 - 못 넣으면 그 자리에서 queue_full.
func (sh *obsShadow) noteCommit(machine, project string, c judge.ShadowCommit) {
	k := shadowKey{machine, project}
	sh.mu.Lock()
	defer sh.mu.Unlock()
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
	sh.planJobLocked(project, n)
	if !r.queued {
		select {
		case sh.obsQ <- shadowObsJob{key: k, c: c}:
			r.queued = true
			sh.idle.Add(1)
			return
		default:
		}
	}
	sh.skipJobLocked(project, judge.NotRunQueueFull, n)
}

// planJobLocked 는 관측 하나를 예정으로 센다: 관측 단위 축 하나씩 · 워크트리 축은 관측 워크트리 수만큼.
func (sh *obsShadow) planJobLocked(project string, n int64) {
	sh.tallyLocked(project, func(t *judge.ShadowTally) {
		for _, a := range []string{judge.AxisWorktrees, judge.AxisDefaultTip} {
			t.Axis(a).Planned++
		}
		for _, a := range shadowWorktreeAxes {
			t.Axis(a).Planned += n
		}
	})
}

// shadowWorktreeAxes 는 워크트리마다 늘 예정인 상태 축이다(짝 없는 · 미실행 워크트리가 이 축들로 센다).
var shadowWorktreeAxes = []string{judge.AxisHead, judge.AxisBranch, judge.AxisUncommitted}

// skipJobLocked 는 관측 하나를 통째로 못 돌린 것을 센다: 관측 단위 축 하나씩 · 워크트리 축은 예정 워크트리 수만큼.
func (sh *obsShadow) skipJobLocked(project, why string, n int64) {
	sh.tallyLocked(project, func(t *judge.ShadowTally) {
		for _, a := range []string{judge.AxisWorktrees, judge.AxisDefaultTip} {
			t.Axis(a).Skip(why, 1)
		}
		for _, a := range shadowWorktreeAxes {
			t.Axis(a).Skip(why, n)
		}
	})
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
	ctx, cancel := context.WithTimeout(context.Background(), sh.deadline)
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
	row, ok := data.Repos[j.key.machine]
	switch {
	case err != nil:
		p.skipAll(judge.NotRunDeadline, n)
		return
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

func (p *pairRun) skipAll(why string, n int64) {
	for _, a := range []string{judge.AxisWorktrees, judge.AxisDefaultTip} {
		p.t.Axis(a).Skip(why, 1)
	}
	for _, a := range shadowWorktreeAxes {
		p.t.Axis(a).Skip(why, n)
	}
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

	// 예정 워크트리 = 관측 ∪ 마운트. 한쪽에만 있으면 그 경로의 상태 축은 unpaired. 마운트에만 있는 것은 예정을 더한다(관측 수로 먼저 셌다).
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
		if !inObs || !inMount {
			for _, a := range shadowWorktreeAxes {
				p.t.Axis(a).Skip(judge.NotRunUnpaired, 1)
			}
			continue
		}
		sh.compareWorktree(p, row, data, ow, mw, base, trees)
	}
	sh.precise(p, obsWT, base)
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

	axes := []string{judge.AxisFork, judge.AxisChanged, judge.AxisChangedDelta, judge.AxisAhead}
	if ow.Tree != nil || errs["tree"] != "" {
		axes = append(axes, judge.AxisTree)
	}
	for _, a := range axes {
		p.t.Axis(a).Planned++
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
			if errs["tree"] != "" || !has {
				of.Fail = "axis_error"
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
func (sh *obsShadow) precise(p *pairRun, obsWT map[string]judge.ObsWorktree, base judge.ShadowDisagree) {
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
	err, ran := p.ask(func(ctx context.Context) error {
		var err error
		files, err = p.g.UntrackedUnder(ctx, c.wt, c.dir, judge.ShadowUntrackedMax)
		return err
	})
	if !ran {
		p.t.Precise.Skip(judge.NotRunDeadline, 1)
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
	sh := p.sh
	sh.mu.Lock()
	var mine []shadowWait
	keep := sh.waits[:0]
	for _, w := range sh.waits {
		if w.key == k && row.ObservedAt.After(w.tm) {
			mine = append(mine, w)
		} else {
			keep = append(keep, w)
		}
	}
	sh.waits = keep
	sh.mu.Unlock()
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
	sh.mu.Lock()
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
	sh.mu.Unlock()
	sh.emit(j.key.project, p.events)
}

// emit 은 불일치 이벤트들을 예산 안에서 쓴다(뮤텍스 · 다른 연결 없이 TryLogEvent). 실패는 사유 코드 경고와 계수.
func (sh *obsShadow) emit(project string, evs []judge.ShadowDisagree) {
	for _, d := range evs {
		sh.mu.Lock()
		ok := sh.budget.Allow(project+"\x00"+d.Axis, sh.s.now())
		if !ok {
			sh.tallyLocked(project, func(t *judge.ShadowTally) { t.Suppressed++ })
			sh.events["suppressed"]++
		}
		sh.mu.Unlock()
		if !ok {
			continue
		}
		res := "sent"
		if err := sh.s.st.TryLogEvent(context.Background(), judge.EventObsDisagree, project, "", json.RawMessage(judge.ShadowDisagreeBody(d))); err != nil {
			res = "failed"
			sh.s.log.Warn("그림자: 불일치 이벤트를 못 썼다", "reason", "event_write_failed")
		}
		sh.mu.Lock()
		sh.events[res]++
		sh.eventsCur[res]++
		sh.mu.Unlock()
	}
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
	tcap         time.Time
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

// endPick 은 pick 이 끝난 자리다: 성공이고 겹침 자리가 채워졌으면 배경 작업으로 넘기고, 아니면 자리만 돌려준다.
func (sh *obsShadow) endPick(c *pickCapture, ok bool) {
	if sh == nil || c == nil {
		return
	}
	if !ok || !c.called {
		<-sh.pickSem
		return
	}
	sh.idle.Add(1)
	sh.pickQ <- c // 자리 1 · 채널 1 - 막히지 않는다
}

// runPick 은 pick 하나의 배경 계산이다(4.2).
func (sh *obsShadow) runPick(c *pickCapture) {
	s := sh.s
	ctx, cancel := context.WithTimeout(context.Background(), sh.deadline)
	defer cancel()
	t := judge.NewShadowTally()
	var events []judge.ShadowDisagree
	defer func() {
		sh.mu.Lock()
		sh.tallyLocked(c.project, func(x *judge.ShadowTally) { x.Merge(t) })
		sh.mu.Unlock()
		sh.emit(c.project, events)
	}()
	t.PickJobs["done"]++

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
	// 1. 버전 고르기(뮤텍스 아래 - 고리만).
	seen := map[string]judge.ShadowCommit{}
	status := map[string]string{}
	sh.mu.Lock()
	for _, m := range ms {
		var ring []judge.ShadowCommit
		if r, ok := sh.rings[shadowKey{m, c.project}]; ok {
			ring = slices.Clone(r.commits)
		}
		seen[m], status[m] = judge.ShadowSeenVersion(ring, c.tcap)
	}
	sh.mu.Unlock()
	// 2. 좁은 읽기 하나 - 연결을 놓는다.
	var data store.ObsShadowData
	if err := s.st.ReadTx(ctx, func(q store.Reader) error {
		var err error
		data, err = store.ObsShadowView(ctx, q, c.project, ms)
		return err
	}); err != nil {
		t.PickJobs["read_failed"]++
		return
	}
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
		case status[m] != judge.SeenOK:
			ds.state, ds.why = status[m], ""
			continue
		case !has:
			ds.state, ds.why = judge.ObsDeviceState(judge.ShadowDeviceIn{})
			continue
		case (judge.ShadowVer{Gen: row.Gen, Seq: row.Seq}) != seen[m].Ver:
			ds.state = judge.NotRunSuperseded
			continue
		}
		ds.usable = true
		ds.age = c.tcap.Sub(row.ObservedAt)
		ds.state = judge.DevFresh
	}
	for id, card := range cards {
		ds := dev[card.machine]
		if ph := judge.ShadowPhase(card.lastSignal, c.tcap); ph == "active" {
			ds.phase = "active"
		}
		if !ds.usable {
			continue
		}
		row := data.Repos[card.machine]
		ow, found := obsWorktreeFor(row.Worktrees, card.worktree)
		in := judge.ShadowDeviceIn{HasRow: true, Age: ds.age, LastSeen: row.LastSeen, ReceivedAt: row.ReceivedAt,
			Active: judge.ShadowPhase(card.lastSignal, c.tcap) == "active"}
		sh.mu.Lock()
		seenFn := sh.streamSeen
		sh.mu.Unlock()
		if seenFn != nil {
			in.HubSeen, in.HubKnown = seenFn(card.machine, row.ReceivedAt)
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
		case judge.SeenAmbiguous:
			pc.Ambiguous++
		case judge.SeenNone:
			pc.NoVersion++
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
	// 4. 관측 판정 - 붙잡은 인자 그대로, git 몫만 관측으로.
	mounts := map[string]judge.ShadowCardMount{}
	for id, card := range cards {
		if dev[card.machine].usable {
			mounts[id] = judge.ShadowCardMount{Footprint: card.footprint, BranchAdded: card.branchAdded}
		}
	}
	obsClass := judge.ShadowPickRejudge(c.paths, c.live, c.self, c.selfCC, c.inCall, mounts, obs)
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
		t.MountPositiveComparable++
		if oc == judge.ObsOverlap {
			continue
		}
		// 6. 놓침 - 해상도 산물인가(그림자 자리 안에서 미추적 파일 하나씩), 아니면 관측 나이로.
		untracked := map[string][]string{}
		for _, pr := range ov.Pairs {
			if !strings.HasSuffix(pr[1], "/") {
				continue
			}
			if _, done := untracked[pr[1]]; done || ctx.Err() != nil {
				continue
			}
			g := sh.git(data.ProjectPath)
			t.ShadowGit++
			var files []string
			err := withSlot(s.dc, ctx, readShadow, func(err error) error { return err }, func() error {
				var err error
				files, err = g.UntrackedUnder(ctx, card.worktree, pr[1], judge.ShadowUntrackedMax)
				return err
			})
			if err == nil {
				untracked[pr[1]] = files
			}
		}
		class := judge.ShadowMissClass(judge.ShadowResolutionArtifact(ov.Pairs, untracked), ds.age)
		t.Missed[class]++
		if class != judge.MissResolution {
			events = append(events, judge.ShadowDisagree{V: 2, ShadowV: judge.ShadowVersion, Boot: sh.boot,
				MachineFP: judge.ShadowFP(c.project, card.machine), Role: ds.role, Scope: judge.ShadowScope(c.project), Axis: "pick",
				Class: class, WorktreeFP: judge.ShadowFP(c.project, card.worktree), NOnlyMount: len(ov.Pairs), ObsAgeMS: ds.age.Milliseconds()})
		}
	}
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

// beat 는 30초 맥박이다: 덮음을 더하거나(ShadowBeat) 배치를 끊고, 10분이 차면 배치를 낸다. 지난 moved 대기를 거둔다. 쓰기는 뮤텍스 밖이다.
func (sh *obsShadow) beat() {
	wall, mono := sh.s.now(), sh.mono()
	sh.mu.Lock()
	alive, cut := judge.ShadowBeat(wall.Sub(sh.lastWall), mono-sh.lastMono)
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
	switch {
	case cut:
		// 맥박 사이가 길었거나 벽시계가 뒤로 갔다 - 그 사이는 덮음에 안 든다. 지금까지를 내고 새 배치를 지금부터 연다.
		sh.cutBatchLocked(wall)
		sh.from = wall
	default:
		sh.alive += alive
		if wall.Sub(sh.from) >= judge.ShadowBatchEvery {
			sh.cutBatchLocked(wall)
			sh.from = wall
		}
	}
	sh.mu.Unlock()
	for project, e := range evs {
		sh.emit(project, e)
	}
	sh.flushPending()
}

// cutBatchLocked 는 이번 배치를 닫아 쓰기 대기에 넣는다(계수는 대기에 옮겨 둔다 - 성공 확인 뒤에야 버린다). 빈 배치(덮음 0 · 계수 0)는 안 낸다.
func (sh *obsShadow) cutBatchLocked(to time.Time) {
	empty := sh.alive == 0
	for _, t := range sh.cur {
		if !t.Empty() {
			empty = false
		}
	}
	if empty && len(sh.put) == 0 && len(sh.eventsCur) == 0 {
		sh.from = to
		return
	}
	sh.batch++
	hdr := func() (string, string, int64) {
		return sh.from.UTC().Format(time.RFC3339Nano), to.UTC().Format(time.RFC3339Nano), int64(sh.alive / time.Second)
	}
	from, toS, alive := hdr()
	var lines []store.EventLine
	projects := make([]string, 0, len(sh.cur))
	for p := range sh.cur {
		projects = append(projects, p)
	}
	slices.Sort(projects)
	for _, p := range projects {
		line := judge.ShadowTallyLine{V: 2, ShadowV: judge.ShadowVersion, Boot: sh.boot, Batch: sh.batch, From: from, To: toS, AliveS: alive,
			Server: buildinfo.Short(buildinfo.Self()), Scope: judge.ShadowScope(p), MountFP: judge.ShadowFP(p, sh.machine), ShadowTally: sh.cur[p]}
		raw, _ := json.Marshal(line)
		lines = append(lines, store.EventLine{Kind: judge.EventObsShadowTally, Project: p, Payload: raw})
	}
	db := sh.s.st.DBStats()
	srv := judge.ShadowServerLine{V: 2, ShadowV: judge.ShadowVersion, Boot: sh.boot, Batch: sh.batch, From: from, To: toS, AliveS: alive,
		Server: buildinfo.Short(buildinfo.Self()), Locks: map[string]judge.ShadowWait{}, PoolWaits: db.PoolWaits - sh.dbPrev.PoolWaits,
		PoolWaitS: db.PoolWaitSeconds - sh.dbPrev.PoolWaitSeconds, ObsPut: sh.put, AgeAtLoad: map[string]judge.ShadowHist{},
		Batches: maps2(sh.batches), EventsSent: sh.eventsCur}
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
	for r, h := range sh.ageRole {
		srv.AgeAtLoad[r] = *h
	}
	raw, _ := json.Marshal(srv)
	lines = append(lines, store.EventLine{Kind: judge.EventObsShadowTally, Payload: raw})
	sh.pending = append(sh.pending, shadowBatch{batch: sh.batch, lines: lines})
	sh.cur, sh.put, sh.eventsCur, sh.ageRole = map[string]*judge.ShadowTally{}, map[string]int64{}, map[string]int64{},
		map[string]*judge.ShadowHist{}
	sh.dbPrev, sh.alive, sh.from = db, 0, to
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

// flushPending 은 쓰기 대기 배치를 오래된 것부터 쓴다. 실패 · 결과 모름은 같은 (boot, batch) 로 다음 맥박에 다시 쓴다(읽는 쪽이 중복을 지운다).
func (sh *obsShadow) flushPending() {
	for {
		sh.mu.Lock()
		if len(sh.pending) > shadowPendingMax {
			sh.batches["dropped"] += int64(len(sh.pending) - shadowPendingMax)
			sh.pending = sh.pending[len(sh.pending)-shadowPendingMax:]
		}
		if len(sh.pending) == 0 {
			sh.mu.Unlock()
			return
		}
		b := sh.pending[0]
		sh.mu.Unlock()
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		err := sh.writeBatch(ctx, b.lines)
		cancel()
		sh.mu.Lock()
		if err != nil {
			sh.batches["failed"]++
			sh.mu.Unlock()
			sh.s.log.Warn("그림자: 계수 배치를 못 썼다 - 다음 맥박에 같은 배치로 다시 쓴다", "reason", "batch_write_failed", "count", b.batch)
			return
		}
		sh.batches["written"]++
		sh.pending = sh.pending[1:]
		sh.mu.Unlock()
	}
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
