package service

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"math"
	"math/rand/v2"
	"net"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/kweiza/flightdeck/internal/auth"
	"github.com/kweiza/flightdeck/internal/gitreader"
	"github.com/kweiza/flightdeck/internal/judge"
	"github.com/kweiza/flightdeck/internal/model"
	"github.com/kweiza/flightdeck/internal/store"
	"github.com/kweiza/flightdeck/internal/store/storetest/freshstore"
)

// 섞은 부하(설계 「관측 그림자」 - 섞은 부하 도구, T-B5). 기기 관측 PUT · pick · beat · 큐 쓰기(사람 동작이라 알림 행도 쓴다)를 한 원장에
// 함께 걸고 잠금 공간별 대기 · 못 얻음 · 교착 · 풀 대기 · 지연을 잰다. 그림자 켬 · 끔을 같은 부하로 두 번 돌려 그림자가 요청 경로의 잠금을
// 늘리지 않는지 본다. 판마다 끝에 Service.Close 로 배경 고루틴을 거둔다(앞 판이 뒤 판에 남지 않게).
//
//   - TestMixedLoadSmoke: 늘 돈다(PG 시험 컨테이너) - 기기 3 × 저장소 2 × 워크트리 2, 경로 200, 3초. 단정은 못 얻음 0 · 교착 0 · 전역 · 관측
//     잠금 히스토그램 둘 다 표본이 있음 · 알림 행 > 0 · 그림자 켬이면 워크트리 비교 · 순수 축 답 · 정밀 표본 · 불일치 이벤트 · 계수 배치가 0 이 아님
//     (시험이 「켬」을 정말 재는가).
//   - TestMixedLoad: FD_MIXED_LOAD=<기간> 일 때만(측정) - 기기 3 × 저장소 5, 워크트리 4 × 경로 5,000, 바뀜 비율 1.0 · 0.1. 단정은 짧은 판의
//     것에 더해 전역 p95 ≤ 200 ms · 켬/끔 pick p95 차 ≤ 10%. FD_MIXED_LOAD_OUT 에 JSON 을 쓴다. 보드 GET 4 개를 함께 돌린다.
//     FD_MIXED_LOAD_REPO=<경로> 면 즉답 리더 대신 그 저장소의 실제 그림자 리더(serve 와 같은 상한)를 쓰고, 그림자 기기의 관측을 그 저장소의
//     실제 워크트리 경로 · head 로 지어 짝이 지어지게 한다(주 체크아웃 경로여야 한다 - 연결 워크트리 경로는 리더가 repo_outside 로
//     거절한다). FD_MIXED_LOAD_PG_DELAY=<ms> 면 PG 로 가는 연결마다 그만큼 왕복 지연을 거는 프록시를 거친다(느린 PG).
//
// 즉답 리더(기본)는 git 없이 바로 답해 DB 경합만 잰다 - 그래도 그림자 기기의 관측과 같은 경로로 답해 워크트리 비교 · 순수 축 · 정밀 표본이
// 실제로 돈다(mixedMount).

type mixedCfg struct {
	devices, repos, worktrees, paths int
	dur                              time.Duration
	change                           float64       // PUT 마다 바뀌는 미커밋 경로 비율(즉답 마운트가 관측과 다른 값을 내는 비율도 이것)
	putEvery, beatEvery              time.Duration // 기기 × 저장소마다 PUT, 전체 beat 간격
	addEvery                         time.Duration // 사람 동작의 새 카드(전역 잠금 + 알림 행) + 그 항목 pick 간격
	boards                           int           // 동시 보드 GET 수(측정 - 판정 · 파생 자리와 그림자 자리가 섞이게)
	shadow                           bool
	slot                             time.Duration // 그림자 추출 칸(0 이면 운영 값 judge.ShadowSlot)
	repo                             string        // 비지 않으면 실제 그림자 리더
	pgDelay                          time.Duration // 0 보다 크면 PG 로 가는 연결마다 이만큼 왕복 지연
}

type mixedLock struct {
	P50, P95, P99 float64
	Count         uint64
	NotAcquired   uint64
}

type mixedOut struct {
	Shadow     bool                 `json:"shadow"`
	Change     float64              `json:"change"`
	RealRepo   bool                 `json:"real_repo"`
	PGDelayMS  int64                `json:"pg_delay_ms"`
	Locks      map[string]mixedLock `json:"locks"`
	Deadlocks  int64                `json:"deadlocks"`
	LockFaults int64                `json:"lock_faults"`
	Errors     map[string]int64     `json:"errors"`
	PoolWaits  int64                `json:"pool_waits"`
	PoolWaitS  float64              `json:"pool_wait_s"`
	P95MS      map[string]float64   `json:"p95_ms"` // put · pick · beat · add
	Ops        map[string]int64     `json:"ops"`
	// Notifications 는 부하가 쓴 알림 행 수다(사람 동작의 새 카드 - 알림 쓰기가 전역 잠금에 실렸는가).
	Notifications int `json:"notifications"`
	// Ran 은 그림자 켬에서 부하가 실제로 태운 그림자 일이다(시험이 「켬」을 재는가 - 꺼져 있으면 0).
	Ran mixedRan `json:"ran"`
}

// mixedRan 은 그림자 일의 결말 수다: 짝지은 워크트리의 상태 축 비교 · 순수 축(마운트 git) 답 · 정밀 표본(equal + differ), 원장에 쓴 불일치
// 이벤트 · 계수 배치 행.
type mixedRan struct {
	Worktree, Pure, Precise int64
	Events, Batches         int
}

// shadowRan 은 그림자 누계에서 결말(equal + differ)을 센다.
func shadowRan(t *judge.ShadowTally, axes ...string) int64 {
	var n int64
	for _, a := range axes {
		n += t.Pairs[a].Equal + t.Pairs[a].Differ
	}
	return n
}

// mixedMountDev 는 그림자 기기(마운트와 같은 저장소를 보는 기기)의 번호다 - 기기 m0.
const mixedMountDev = 0

// mixedUntracked 는 워크트리마다 관측 미커밋에 싣는 미추적 디렉토리다: 기기는 그 안 파일 mixedUntrackedN 개를, 마운트는 `d/` 하나를 낸다
// (그림자 정밀 표본의 후보).
const (
	mixedUntracked  = "src/new/"
	mixedUntrackedN = 2
)

// mixedShadowBeat 는 섞은 부하의 그림자 맥박 간격이다(운영 30초 - 짧은 판 안에 배치 쓰기가 실리게 줄인다).
const mixedShadowBeat = time.Second

// mixedWorktree 는 기기 dev 의 워크트리 w 경로다 - 기기 관측과 즉답 마운트가 이 한 함수로 경로를 짓는다(짝이 지어진다).
func mixedWorktree(root string, dev, w int) string {
	return filepath.Join(root, fmt.Sprintf("d%d-wt%d", dev, w))
}

// mixedWT 는 관측에 싣는 워크트리 하나의 머리다. branch 가 비면 detached, fork 가 비면 갈래점 없음이다.
type mixedWT struct{ path, head, branch, fork string }

// doc 은 미커밋 unc 를 실은 관측 워크트리다(shWT 꼴에 갈래점 · detached 를 덮는다).
func (w mixedWT) doc(unc []string) map[string]any {
	d := shWT(w.path, w.head, w.branch, unc...)
	d["fork_sha"] = w.fork
	if w.fork == "" {
		d["fork_sha"] = nil
	}
	if w.branch == "" {
		d["branch"], d["detached"] = nil, true
	}
	return d
}

// mixedMount 는 즉답 그림자 리더들이 함께 보는 마운트다(git 없이 바로 답한다). 워크트리는 그림자 기기의 관측과 같은 경로 · head 로, 미커밋은
// 그 기기가 마지막으로 올린 값을 마운트 해상도로 접어(미추적 디렉토리는 `d/`) 답하고, 읽기 가운데 바뀜 비율만큼은 관측과 다른 값을 낸다
// (첫 읽기는 다르다 - 판마다 불일치 · 정밀 표본 다름이 적어도 하나 난다). 저장소 경로(root)마다 리더가 새로 서도 상태는 이 하나다.
type mixedMount struct {
	worktrees int
	change    float64
	mu        sync.Mutex
	unc       map[string][]string // 워크트리 → 그림자 기기가 마지막으로 올린 미커밋
	reads     map[string]int      // 읽기 종류 → 읽은 수
}

func newMixedMount(worktrees int, change float64) *mixedMount {
	return &mixedMount{worktrees: worktrees, change: change, unc: map[string][]string{}, reads: map[string]int{}}
}

// publish 는 그림자 기기가 올릴 미커밋을 마운트의 작업 트리로 둔다(PUT 앞).
func (m *mixedMount) publish(wt string, paths []string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.unc[wt] = slices.Clone(paths)
}

// differLocked 는 읽기 종류 kind 의 이번 읽기가 관측과 다른 값을 낼지다: n 번째까지 ⌈n × 바뀜⌉ 번(첫 읽기 포함).
func (m *mixedMount) differLocked(kind string) bool {
	n := m.reads[kind]
	m.reads[kind]++
	return math.Ceil(float64(n+1)*m.change) > math.Ceil(float64(n)*m.change)
}

// instantReader 는 즉답 그림자 리더다(DB 경합만 잰다). 저장소 root 의 그림자 기기 워크트리를 mixedMount 로 답한다.
type instantReader struct {
	m    *mixedMount
	root string
}

func (r instantReader) Worktrees(context.Context) ([]gitreader.Worktree, error) {
	out := make([]gitreader.Worktree, 0, r.m.worktrees)
	for w := 0; w < r.m.worktrees; w++ {
		out = append(out, gitreader.Worktree{Path: mixedWorktree(r.root, mixedMountDev, w), HEAD: shSHA(2), Branch: "refs/heads/main"})
	}
	return out, nil
}

// UncommittedPaths 는 기기가 올린 미커밋을 마운트 해상도로 접어 낸다. 바뀜 비율만큼은 마운트에만 있는 경로를 더한다(differ).
func (r instantReader) UncommittedPaths(_ context.Context, wt string) ([]string, error) {
	r.m.mu.Lock()
	defer r.m.mu.Unlock()
	out := judge.FoldToMountDirs([]string{mixedUntracked}, r.m.unc[wt])
	slices.Sort(out)
	out = slices.Compact(out)
	if r.m.differLocked(judge.AxisUncommitted) {
		out = append(out, "src/mount-only.go")
	}
	return out, nil
}

// UntrackedUnder 는 미추적 디렉토리 아래 파일 전부다(정밀 표본). 바뀜 비율만큼은 기기가 빠뜨린 형제 파일 하나를 더한다(differ).
func (r instantReader) UntrackedUnder(_ context.Context, wt, dir string, _ int) ([]string, error) {
	r.m.mu.Lock()
	defer r.m.mu.Unlock()
	var out []string
	for _, p := range r.m.unc[wt] {
		if strings.HasPrefix(p, dir) {
			out = append(out, p)
		}
	}
	if r.m.differLocked("precise") {
		out = append(out, dir+"mount-only.go")
	}
	return out, nil
}

func (instantReader) BranchTip(context.Context, string) (string, error)         { return shSHA(1), nil }
func (instantReader) MergeBase(context.Context, string, string) (string, error) { return shSHA(1), nil }
func (instantReader) ChangedPaths(context.Context, string, string) ([]string, map[string]model.LineDelta, error) {
	return nil, nil, nil
}
func (instantReader) AheadBehind(context.Context, string, string) (int, int, error) { return 0, 0, nil }
func (instantReader) TreeFacts(context.Context, string, []string) (model.TreeFacts, error) {
	return model.TreeFacts{}, nil
}

// mixedRepoWorktrees 는 실제 저장소의 워크트리(`git worktree list --porcelain` - 마운트 리더와 같은 읽기)와 기본 갈래 끝 · 갈래점으로 그림자
// 기기의 관측 머리를 짓는다 - 마운트(같은 저장소)와 경로 · head 가 맞아 짝이 지어지고 미커밋 · 순수 축 · 정밀 표본이 실제 git 을 탄다.
func mixedRepoWorktrees(t *testing.T, repo string, log *slog.Logger) (name, local string, out []mixedWT) {
	t.Helper()
	ctx := context.Background()
	g := gitreader.New(repo, gitreader.WithLogger(log))
	wts, err := g.Worktrees(ctx)
	if err != nil {
		t.Fatalf("FD_MIXED_LOAD_REPO 워크트리 읽기: %v", err)
	}
	for _, w := range wts {
		if !w.Bare && !w.Detached && w.Branch != "" {
			name = w.ShortBranch() // 첫 워크트리(주 워크트리)의 갈래를 기본 갈래로 본다
			break
		}
	}
	if name == "" {
		t.Fatalf("FD_MIXED_LOAD_REPO 에 갈래를 쥔 워크트리가 없다")
	}
	if local, err = g.BranchTip(ctx, name); err != nil {
		t.Fatalf("FD_MIXED_LOAD_REPO 기본 갈래 끝: %v", err)
	}
	for _, w := range wts {
		if w.Bare || w.HEAD == "" {
			continue
		}
		ow := mixedWT{path: w.Path, head: w.HEAD}
		if !w.Detached {
			ow.branch = w.ShortBranch()
		}
		if fork, err := g.MergeBase(ctx, local, w.HEAD); err == nil {
			ow.fork = fork
		}
		out = append(out, ow)
	}
	return name, local, out
}

// lat 은 지연 표본 모음이다.
type lat struct {
	mu sync.Mutex
	v  map[string][]time.Duration
}

func (l *lat) add(k string, d time.Duration) {
	l.mu.Lock()
	l.v[k] = append(l.v[k], d)
	l.mu.Unlock()
}

func p95ms(ds []time.Duration) float64 {
	if len(ds) == 0 {
		return 0
	}
	s := slices.Clone(ds)
	slices.Sort(s)
	return float64(s[(len(s)*95+99)/100-1].Microseconds()) / 1000
}

// pgDelayProxy 는 PG 로 가는 TCP 지연 프록시를 띄우고 dsn 의 주소를 그 프록시로 바꿔 낸다(느린 PG 흉내): 연결마다 상류에 따로 붙고, 두 방향
// 모두 조각을 받은 시각에서 왕복 지연의 절반 뒤에 넘긴다 - 대역은 그대로 두고 왕복마다 rtt 가 붙는다. 시험이 끝나면 리스너 · 연결 · 고루틴을
// 다 거둔다(원장을 닫은 뒤 - 먼저 건 Cleanup 이 나중에 돈다).
func pgDelayProxy(t *testing.T, dsn string, rtt time.Duration) string {
	t.Helper()
	u, err := url.Parse(dsn)
	if err != nil {
		t.Fatalf("PG 주소: %v", err)
	}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("지연 프록시 리스너: %v", err)
	}
	upstream := u.Host
	var wg sync.WaitGroup
	var mu sync.Mutex
	conns := map[net.Conn]bool{}
	track := func(cs ...net.Conn) bool {
		mu.Lock()
		defer mu.Unlock()
		if conns == nil { // 이미 거뒀다
			return false
		}
		for _, c := range cs {
			conns[c] = true
		}
		return true
	}
	wg.Add(1)
	go func() {
		defer wg.Done()
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			up, err := net.Dial("tcp", upstream)
			if err != nil {
				c.Close()
				continue
			}
			if !track(c, up) {
				c.Close()
				up.Close()
				return
			}
			delayPipe(&wg, up, c, rtt/2)
			delayPipe(&wg, c, up, rtt/2)
		}
	}()
	t.Cleanup(func() {
		ln.Close()
		mu.Lock()
		for c := range conns {
			c.Close()
		}
		conns = nil
		mu.Unlock()
		wg.Wait()
	})
	u.Host = ln.Addr().String()
	return u.String()
}

// delayPipe 는 src 에서 받은 조각을 받은 시각 + d 에 dst 로 넘긴다(순서 유지 - 읽기 · 쓰기 고루틴 둘, wg 에 든다). 한쪽이 끊기면 dst 를
// 닫아 반대 방향도 끝나게 한다.
func delayPipe(wg *sync.WaitGroup, dst, src net.Conn, d time.Duration) {
	type chunk struct {
		b  []byte
		at time.Time
	}
	ch := make(chan chunk, 256)
	wg.Add(2)
	go func() {
		defer wg.Done()
		defer close(ch)
		for {
			buf := make([]byte, 32<<10)
			n, err := src.Read(buf)
			if n > 0 {
				ch <- chunk{buf[:n], time.Now().Add(d)}
			}
			if err != nil {
				return
			}
		}
	}()
	go func() {
		defer wg.Done()
		defer dst.Close()
		for c := range ch {
			time.Sleep(time.Until(c.at))
			if _, err := dst.Write(c.b); err != nil {
				src.Close()
				for range ch { // 읽기 고루틴이 막히지 않게 비운다
				}
				return
			}
		}
	}()
}

// mixedOpen 은 빈 원장을 연다. pgDelay 가 있으면 지연 프록시를 거쳐 열고, 왕복 하나가 정말 그만큼 늦는지 잰다(프록시를 안 탔으면 실패).
func mixedOpen(t *testing.T, pgDelay time.Duration, log *slog.Logger) *store.Store {
	t.Helper()
	at := freshstore.NewPostgres(t)
	if pgDelay > 0 {
		at = pgDelayProxy(t, at, pgDelay)
	}
	st, err := store.OpenWithLogger(at, log)
	if err != nil {
		t.Fatalf("DB 열기 실패: %v", err)
	}
	t.Cleanup(func() { st.Close() })
	if pgDelay > 0 {
		var one int
		from := time.Now()
		if err := st.DB().QueryRowContext(context.Background(), `SELECT 1`).Scan(&one); err != nil {
			t.Fatalf("지연 프록시 왕복: %v", err)
		}
		if took := time.Since(from); took < pgDelay {
			t.Fatalf("PG 지연 %v 를 걸었는데 왕복이 %v 다(지연 프록시를 안 탔거나 지연이 안 실렸다)", pgDelay, took)
		}
	}
	return st
}

func runMixed(t *testing.T, cfg mixedCfg) mixedOut {
	t.Helper()
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	st := mixedOpen(t, cfg.pgDelay, log)
	base := filepath.Join(tmpBase(t), "mixed")
	var opts []Option
	var mount *mixedMount
	if cfg.shadow {
		var factory ShadowReaderFactory
		if cfg.repo != "" {
			factory = func(string) ShadowReader {
				return gitreader.New(cfg.repo, gitreader.WithTimeout(judge.ShadowCallTimeout), gitreader.WithStdoutCap(judge.ShadowStdoutMax),
					gitreader.WithRedactedLog())
			}
		} else {
			mount = newMixedMount(cfg.worktrees, cfg.change)
			factory = func(root string) ShadowReader { return instantReader{m: mount, root: root} }
		}
		opts = append(opts, WithObsShadow(fmt.Sprintf("m%d", mixedMountDev), factory, nil), WithObsShadowEvery(cfg.slot),
			// 맥박을 줄이고 배치 창을 맥박 하나로 - 운영 10분 창을 기다리지 않고 부하 중에 계수 배치 쓰기가 실린다.
			withShadowTune(func(sh *obsShadow) { sh.beatEvery, sh.batchEvery = mixedShadowBeat, mixedShadowBeat }))
	}
	s := New(st, log, opts...)
	closeSvc := sync.OnceFunc(func() { s.Close(time.Minute) })
	t.Cleanup(closeSvc)
	bg := context.Background()
	type dev struct {
		project, machine string
		idx              int
		sess             string
		ctx              context.Context
		wts              []string  // 세션 워크트리
		obs              []mixedWT // 관측에 싣는 워크트리
		defName, local   string    // 관측의 기본 갈래
	}
	var repoWT struct {
		name, local string
		wts         []mixedWT
	}
	if cfg.repo != "" {
		repoWT.name, repoWT.local, repoWT.wts = mixedRepoWorktrees(t, cfg.repo, log)
	}
	var devs []*dev
	for r := 0; r < cfg.repos; r++ {
		project := fmt.Sprintf("mix%d", r)
		root := filepath.Join(base, project)
		for d := 0; d < cfg.devices; d++ {
			machine := fmt.Sprintf("m%d", d)
			v := &dev{project: project, machine: machine, idx: d, defName: "main", local: shSHA(1)}
			for w := 0; w < cfg.worktrees; w++ {
				v.wts = append(v.wts, mixedWorktree(root, d, w))
				v.obs = append(v.obs, mixedWT{path: v.wts[w], head: shSHA(2), branch: "main", fork: shSHA(1)})
			}
			if d == mixedMountDev && cfg.repo != "" {
				v.defName, v.local, v.obs = repoWT.name, repoWT.local, repoWT.wts
			}
			res, err := s.OpenSession(bg, OpenSessionInput{Project: project, ProjectPath: root, MachineID: machine, Hostname: machine,
				Worktree: v.wts[0], CCSessionID: fmt.Sprintf("cc-%s-%s", project, machine), Label: "부하"})
			if err != nil {
				t.Fatalf("세션 열기: %v", err)
			}
			v.sess = res.Session.ID
			devs = append(devs, v)
		}
	}
	for _, v := range devs {
		v.ctx = shadowDevice(t, st, v.machine) // 같은 기기 행이 저장소마다 같다 - 토큰을 마지막 것으로 맞춘다
	}
	ctxOf := map[string]context.Context{}
	for _, v := range devs {
		ctxOf[v.machine] = v.ctx
	}
	// 사람 동작(세션 없는 새 카드)의 주체 - 만든 계정이 차서 같은 Tx 에 그 계정 몫 알림 행을 쓴다(설계의 「알림 행 쓰는 기존 동작」).
	human := auth.WithPrincipal(bg, auth.Principal{Kind: auth.KindWeb, AccountID: shadowAccount, Role: auth.RoleAdmin})
	before := st.DBStats()
	out := mixedOut{Shadow: cfg.shadow, Change: cfg.change, RealRepo: cfg.repo != "", PGDelayMS: cfg.pgDelay.Milliseconds(),
		Errors: map[string]int64{}, Ops: map[string]int64{}, Locks: map[string]mixedLock{}, P95MS: map[string]float64{}}
	var errMu sync.Mutex
	fail := func(op string, err error) {
		errMu.Lock()
		defer errMu.Unlock()
		switch store.JudgeError(err).Fault {
		case store.FaultDeadlock:
			out.Deadlocks++
		case store.FaultLockUnavailable:
			out.LockFaults++
		}
		out.Errors[op]++
	}
	l := &lat{v: map[string][]time.Duration{}}
	stop := time.Now().Add(cfg.dur)
	var wg sync.WaitGroup
	var ops sync.Map
	count := func(op string) {
		c, _ := ops.LoadOrStore(op, new(atomic.Int64))
		c.(*atomic.Int64).Add(1)
	}
	loop := func(every time.Duration, fn func(i int)) {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := 0; time.Now().Before(stop); i++ {
				fn(i)
				time.Sleep(min(every, time.Until(stop))) // 간격이 기간보다 길어도 기간 끝에 선다
			}
		}()
	}
	for _, v := range devs {
		v := v
		rng := rand.New(rand.NewPCG(uint64(len(v.project)), uint64(len(v.machine))))
		paths := make([][]string, len(v.obs))
		for w := range paths {
			for i := 0; i < cfg.paths; i++ {
				p := fmt.Sprintf("src/p%04d.go", i)
				if i < mixedUntrackedN {
					p = fmt.Sprintf("%su%d.go", mixedUntracked, i)
				}
				paths[w] = append(paths[w], p)
			}
		}
		pub := mount
		if v.idx != mixedMountDev {
			pub = nil
		}
		gen := 0
		loop(cfg.putEvery, func(i int) {
			var wts []map[string]any
			for w, ow := range v.obs {
				for k := mixedUntrackedN; k < len(paths[w]); k++ {
					if rng.Float64() < cfg.change {
						gen++
						paths[w][k] = fmt.Sprintf("src/p%04d-%d.go", k, gen)
					}
				}
				if pub != nil {
					pub.publish(ow.path, paths[w])
				}
				wts = append(wts, ow.doc(paths[w]))
			}
			doc := map[string]any{"project": v.project, "repo_fingerprint": []string{shSHA(1)}, "seq": i + 1,
				"observed_at": time.Now().UTC().Format(time.RFC3339Nano), "age_ms": 0, "trigger": "agent:tick",
				"default_branch": map[string]any{"name": v.defName, "local_sha": v.local}, "worktrees": wts}
			raw, _ := json.Marshal(doc)
			req, err := judge.DecodeObservation(raw)
			if err != nil {
				t.Errorf("관측 본문: %v", err)
				return
			}
			at := time.Now()
			_, _, err = s.PutObservation(ctxOf[v.machine], req, s.Now())
			l.add("put", time.Since(at))
			count("put")
			if err != nil {
				fail("put", err)
			}
		})
	}
	var itemN atomic.Int64
	loop(cfg.addEvery, func(int) {
		v := devs[int(itemN.Load())%len(devs)]
		id := "mx-" + strconv.FormatInt(itemN.Add(1), 10)
		at := time.Now()
		_, err := s.AddItem(human, AddItemInput{Project: v.project, ID: id, Title: id, Body: "부하", Paths: []string{"src/" + id + ".go"}})
		l.add("add", time.Since(at))
		count("add")
		if err != nil {
			fail("add", err)
			return
		}
		at = time.Now()
		_, err = s.Pick(bg, PickInput{Project: v.project, SessionID: v.sess, ItemID: id})
		l.add("pick", time.Since(at))
		count("pick")
		if err != nil {
			fail("pick", err)
		}
	})
	loop(cfg.beatEvery, func(i int) {
		v := devs[i%len(devs)]
		at := time.Now()
		err := s.Beat(bg, v.sess, model.SignalTool, []string{"src/p0001.go"})
		l.add("beat", time.Since(at))
		count("beat")
		if err != nil {
			fail("beat", err)
		}
	})
	for b := 0; b < cfg.boards; b++ {
		loop(50*time.Millisecond, func(i int) {
			at := time.Now()
			_, err := s.Board(bg, devs[(b+i)%len(devs)].project, BoardOptions{IncludeQueue: true})
			l.add("board", time.Since(at))
			count("board")
			if err != nil {
				fail("board", err)
			}
		})
	}
	wg.Wait()
	if s.shadow != nil {
		s.shadow.idle.Wait()
	}
	after := st.DBStats()
	for sp, w := range after.Locks {
		p := before.Locks[sp]
		var b []int64
		for i := range w.Buckets {
			b = append(b, int64(w.Buckets[i]-p.Buckets[i]))
		}
		n := int64(w.Count - p.Count)
		q := func(x float64) float64 { v, _, _ := judge.ShadowHistUpper(store.LockWaitBuckets[:], b, n, x); return v }
		out.Locks[string(sp)] = mixedLock{P50: q(0.5), P95: q(0.95), P99: q(0.99), Count: w.Count - p.Count, NotAcquired: w.NotAcquired - p.NotAcquired}
	}
	out.PoolWaits, out.PoolWaitS = after.PoolWaits-before.PoolWaits, after.PoolWaitSeconds-before.PoolWaitSeconds
	for k, v := range l.v {
		out.P95MS[k] = p95ms(v)
	}
	ops.Range(func(k, v any) bool { out.Ops[k.(string)] = v.(*atomic.Int64).Load(); return true })
	out.Notifications = countRows(t, st, `SELECT count(*) FROM notification`)
	if tl := s.ObsShadowMetrics().ByScope["ops"]; tl != nil {
		out.Ran = mixedRan{Worktree: shadowRan(tl, judge.AxisHead, judge.AxisBranch, judge.AxisUncommitted),
			Pure:    shadowRan(tl, judge.AxisFork, judge.AxisChanged, judge.AxisChangedDelta, judge.AxisAhead),
			Precise: tl.Precise.Equal + tl.Precise.Differ}
	}
	// 부하 중에 쓴 행만 센다(닫기의 마지막 배치 앞).
	out.Ran.Events = countRows(t, st, `SELECT count(*) FROM event WHERE kind = $1`, judge.EventObsDisagree)
	out.Ran.Batches = countRows(t, st, `SELECT count(*) FROM event WHERE kind = $1`, judge.EventObsShadowTally)
	closeSvc()
	if s.shadow != nil {
		select {
		case <-s.shadow.done:
		default:
			t.Errorf("판 끝에 닫았는데 그림자 일꾼이 안 섰다(다음 판에 남는다)")
		}
	}
	return out
}

func checkMixed(t *testing.T, o mixedOut) {
	t.Helper()
	t.Logf("그림자 %v 바뀜 %.1f: 동작 %v · 알림 행 %d · 그림자 일 %+v", o.Shadow, o.Change, o.Ops, o.Notifications, o.Ran)
	if o.Deadlocks != 0 || o.LockFaults != 0 {
		t.Errorf("그림자 %v: 교착 %d · 잠금 못 얻음 %d", o.Shadow, o.Deadlocks, o.LockFaults)
	}
	for _, sp := range []string{string(store.LockGlobal), string(store.LockObs)} {
		w := o.Locks[sp]
		if w.Count == 0 {
			t.Errorf("그림자 %v: %s 잠금 대기 표본이 0 이다(부하가 그 공간을 안 탔다)", o.Shadow, sp)
		}
		if w.NotAcquired != 0 {
			t.Errorf("그림자 %v: %s 잠금 못 얻음 %d", o.Shadow, sp, w.NotAcquired)
		}
	}
	for _, op := range []string{"put", "pick", "beat", "add"} {
		if o.Ops[op] == 0 {
			t.Errorf("그림자 %v: %s 를 한 번도 안 돌렸다", o.Shadow, op)
		}
	}
	if len(o.Errors) != 0 {
		t.Errorf("그림자 %v: 실패 %v", o.Shadow, o.Errors)
	}
	if o.Notifications == 0 {
		t.Errorf("그림자 %v: 알림 행이 0 이다(부하가 알림 쓰기를 안 탔다)", o.Shadow)
	}
	if !o.Shadow {
		return
	}
	if o.Ran.Worktree == 0 || o.Ran.Pure == 0 {
		t.Errorf("그림자 켬인데 워크트리 비교 %d · 순수 축 답 %d 이다(그림자가 짝을 못 지어 「켬」을 안 쟀다)", o.Ran.Worktree, o.Ran.Pure)
	}
	if o.Ran.Batches == 0 {
		t.Errorf("그림자 켬인데 부하 중 계수 배치 행이 0 이다(배치 쓰기가 안 실렸다)")
	}
	// 실제 저장소는 마운트 답을 시험이 못 정한다(미추적 디렉토리가 없으면 정밀 표본이 없고, 한 칸 안에서는 다름이 이벤트로 안 풀린다).
	if !o.RealRepo && (o.Ran.Precise == 0 || o.Ran.Events == 0) {
		t.Errorf("그림자 켬인데 정밀 표본 %d · 불일치 이벤트 행 %d 이다(정밀 표본 · 이벤트 쓰기가 안 실렸다)", o.Ran.Precise, o.Ran.Events)
	}
}

func TestMixedLoadSmoke(t *testing.T) {
	for _, shadow := range []bool{false, true} {
		// 추출 칸을 줄인다(운영 120초 - 3초 안에 열쇠마다 작업 하나뿐이면 다음 PUT 에 밀린 superseded 하나로 「켬」 단정이 흔들린다).
		o := runMixed(t, mixedCfg{devices: 3, repos: 2, worktrees: 2, paths: 200, dur: 3 * time.Second, change: 0.1,
			putEvery: 100 * time.Millisecond, beatEvery: 50 * time.Millisecond,
			addEvery: 200 * time.Millisecond, shadow: shadow, slot: 500 * time.Millisecond})
		checkMixed(t, o)
	}
}

func TestMixedLoad(t *testing.T) {
	spec := os.Getenv("FD_MIXED_LOAD")
	if spec == "" {
		t.Skip("측정 전용 - FD_MIXED_LOAD=<기간> 일 때만 돈다")
	}
	dur, err := time.ParseDuration(spec)
	if err != nil {
		t.Fatalf("FD_MIXED_LOAD=%q: %v", spec, err)
	}
	var delay time.Duration
	if v := os.Getenv("FD_MIXED_LOAD_PG_DELAY"); v != "" {
		ms, err := strconv.Atoi(v)
		if err != nil || ms < 0 {
			t.Fatalf("FD_MIXED_LOAD_PG_DELAY=%q: 0 이상 정수(ms)여야 한다", v)
		}
		delay = time.Duration(ms) * time.Millisecond
	}
	var runs []mixedOut
	for _, change := range []float64{1.0, 0.1} {
		pair := map[bool]mixedOut{}
		for _, shadow := range []bool{false, true} {
			o := runMixed(t, mixedCfg{devices: 3, repos: 5, worktrees: 4, paths: 5000, dur: dur, change: change,
				putEvery: 30 * time.Second, beatEvery: 100 * time.Millisecond, addEvery: time.Second, boards: 4,
				shadow: shadow, repo: os.Getenv("FD_MIXED_LOAD_REPO"), pgDelay: delay})
			checkMixed(t, o)
			if p95 := o.Locks[string(store.LockGlobal)].P95; p95 > judge.ShadowLockP95Max {
				t.Errorf("바뀜 %.1f 그림자 %v: 전역 잠금 p95 %.3f초 > %.1f초", change, shadow, p95, judge.ShadowLockP95Max)
			}
			pair[shadow] = o
			runs = append(runs, o)
		}
		if off, on := pair[false].P95MS["pick"], pair[true].P95MS["pick"]; off > 0 && on > off*1.10 {
			t.Errorf("바뀜 %.1f: pick p95 켬 %.1fms > 끔 %.1fms × 1.10", change, on, off)
		}
	}
	if p := os.Getenv("FD_MIXED_LOAD_OUT"); p != "" {
		raw, _ := json.MarshalIndent(runs, "", "  ")
		if err := os.WriteFile(p, raw, 0o644); err != nil {
			t.Fatal(err)
		}
	}
}
