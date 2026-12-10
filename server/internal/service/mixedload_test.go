package service

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"math/rand/v2"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/kweiza/flightdeck/internal/gitreader"
	"github.com/kweiza/flightdeck/internal/judge"
	"github.com/kweiza/flightdeck/internal/model"
	"github.com/kweiza/flightdeck/internal/store"
	"github.com/kweiza/flightdeck/internal/store/storetest/freshstore"
)

// 섞은 부하(설계 「관측 그림자」 - 섞은 부하 도구, T-B5). 기기 관측 PUT · pick · beat · 큐 쓰기를 한 원장에 함께 걸고 잠금 공간별 대기 · 못
// 얻음 · 교착 · 풀 대기 · 지연을 잰다. 그림자 켬 · 끔을 같은 부하로 두 번 돌려 그림자가 요청 경로의 잠금을 늘리지 않는지 본다.
//
//   - TestMixedLoadSmoke: 늘 돈다(PG 시험 컨테이너) - 기기 3 × 저장소 2 × 워크트리 2, 경로 200, 3초. 단정은 못 얻음 0 · 교착 0 · 전역 · 관측
//     잠금 히스토그램 둘 다 표본이 있음 · 그림자 켬에서도 같음.
//   - TestMixedLoad: FD_MIXED_LOAD=<기간> 일 때만(측정) - 기기 3 × 저장소 5, 워크트리 4 × 경로 5,000, 바뀜 비율 1.0 · 0.1. 단정은 전역 p95 ≤
//     200 ms · 못 얻음 0 · 켬/끔 pick p95 차 ≤ 10%. FD_MIXED_LOAD_OUT 에 JSON 을 쓴다. FD_MIXED_LOAD_REPO=<경로> 면 가짜 리더 대신 그 저장소의
//     실제 그림자 리더(serve 와 같은 상한)를 쓴다. 보드 GET 4 개를 함께 돌린다.
//
// 가짜 리더는 즉답이라(기본) DB 경합만 잰다.

type mixedCfg struct {
	devices, repos, worktrees, paths int
	dur                              time.Duration
	change                           float64       // PUT 마다 바뀌는 미커밋 경로 비율
	putEvery, beatEvery              time.Duration // 기기 × 저장소마다 PUT, 전체 beat 간격
	addEvery                         time.Duration // 큐 쓰기(전역 잠금) + 그 항목 pick 간격
	boards                           int           // 동시 보드 GET 수(측정 - 판정 · 파생 자리와 그림자 자리가 섞이게)
	shadow                           bool
	repo                             string // 비지 않으면 실제 그림자 리더
}

type mixedLock struct {
	P50, P95, P99 float64
	Count         uint64
	NotAcquired   uint64
}

type mixedOut struct {
	Shadow     bool                 `json:"shadow"`
	Change     float64              `json:"change"`
	Locks      map[string]mixedLock `json:"locks"`
	Deadlocks  int64                `json:"deadlocks"`
	LockFaults int64                `json:"lock_faults"`
	Errors     map[string]int64     `json:"errors"`
	PoolWaits  int64                `json:"pool_waits"`
	PoolWaitS  float64              `json:"pool_wait_s"`
	P95MS      map[string]float64   `json:"p95_ms"` // put · pick · beat · add
	Ops        map[string]int64     `json:"ops"`
}

// instantReader 는 즉답 그림자 리더다(DB 경합만 잰다).
type instantReader struct{ root string }

func (r instantReader) Worktrees(context.Context) ([]gitreader.Worktree, error) {
	return []gitreader.Worktree{{Path: r.root, HEAD: shSHA(2), Branch: "refs/heads/main"}}, nil
}
func (instantReader) UncommittedPaths(context.Context, string) ([]string, error) { return nil, nil }
func (instantReader) BranchTip(context.Context, string) (string, error)          { return shSHA(1), nil }
func (instantReader) MergeBase(context.Context, string, string) (string, error)  { return shSHA(1), nil }
func (instantReader) ChangedPaths(context.Context, string, string) ([]string, map[string]model.LineDelta, error) {
	return nil, nil, nil
}
func (instantReader) AheadBehind(context.Context, string, string) (int, int, error) { return 0, 0, nil }
func (instantReader) TreeFacts(context.Context, string, []string) (model.TreeFacts, error) {
	return model.TreeFacts{}, nil
}
func (instantReader) UntrackedUnder(context.Context, string, string, int) ([]string, error) {
	return nil, nil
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

func runMixed(t *testing.T, cfg mixedCfg) mixedOut {
	t.Helper()
	st, _ := freshstore.OpenOn(t, freshstore.Postgres, nil)
	base := filepath.Join(tmpBase(t), "mixed")
	var opts []Option
	if cfg.shadow {
		factory := func(root string) ShadowReader { return instantReader{root: root} }
		if cfg.repo != "" {
			factory = func(string) ShadowReader {
				return gitreader.New(cfg.repo, gitreader.WithTimeout(judge.ShadowCallTimeout), gitreader.WithStdoutCap(judge.ShadowStdoutMax),
					gitreader.WithRedactedLog())
			}
		}
		opts = append(opts, WithObsShadow("m0", factory, nil))
	}
	s := New(st, slog.New(slog.NewTextHandler(io.Discard, nil)), opts...)
	t.Cleanup(func() {
		if s.shadow != nil {
			s.shadow.close()
		}
	})
	bg := context.Background()
	type dev struct {
		project, machine string
		sess             string
		ctx              context.Context
		wts              []string
	}
	var devs []*dev
	for r := 0; r < cfg.repos; r++ {
		project := fmt.Sprintf("mix%d", r)
		root := filepath.Join(base, project)
		for d := 0; d < cfg.devices; d++ {
			machine := fmt.Sprintf("m%d", d)
			v := &dev{project: project, machine: machine}
			for w := 0; w < cfg.worktrees; w++ {
				v.wts = append(v.wts, filepath.Join(root, fmt.Sprintf("d%d-wt%d", d, w)))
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
	before := st.DBStats()
	out := mixedOut{Shadow: cfg.shadow, Change: cfg.change, Errors: map[string]int64{}, Ops: map[string]int64{}, Locks: map[string]mixedLock{},
		P95MS: map[string]float64{}}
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
				time.Sleep(every)
			}
		}()
	}
	for _, v := range devs {
		v := v
		rng := rand.New(rand.NewPCG(uint64(len(v.project)), uint64(len(v.machine))))
		paths := make([][]string, len(v.wts))
		for w := range paths {
			for i := 0; i < cfg.paths; i++ {
				paths[w] = append(paths[w], fmt.Sprintf("src/p%04d.go", i))
			}
		}
		gen := 0
		loop(cfg.putEvery, func(i int) {
			var wts []map[string]any
			for w, wt := range v.wts {
				for k := range paths[w] {
					if rng.Float64() < cfg.change {
						gen++
						paths[w][k] = fmt.Sprintf("src/p%04d-%d.go", k, gen)
					}
				}
				wts = append(wts, shWT(wt, shSHA(2), "main", paths[w]...))
			}
			doc := map[string]any{"project": v.project, "repo_fingerprint": []string{shSHA(1)}, "seq": i + 1,
				"observed_at": time.Now().UTC().Format(time.RFC3339), "age_ms": 0, "trigger": "agent:tick",
				"default_branch": map[string]any{"name": "main", "local_sha": shSHA(1)}, "worktrees": wts}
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
		_, err := s.AddItem(bg, AddItemInput{Project: v.project, ID: id, Title: id, Body: "부하", Paths: []string{"src/" + id + ".go"}})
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
	return out
}

func checkMixed(t *testing.T, o mixedOut) {
	t.Helper()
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
}

func TestMixedLoadSmoke(t *testing.T) {
	for _, shadow := range []bool{false, true} {
		o := runMixed(t, mixedCfg{devices: 3, repos: 2, worktrees: 2, paths: 200, dur: 3 * time.Second, change: 0.1,
			putEvery: 100 * time.Millisecond, beatEvery: 50 * time.Millisecond,
			addEvery: 200 * time.Millisecond, shadow: shadow})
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
	var runs []mixedOut
	for _, change := range []float64{1.0, 0.1} {
		pair := map[bool]mixedOut{}
		for _, shadow := range []bool{false, true} {
			o := runMixed(t, mixedCfg{devices: 3, repos: 5, worktrees: 4, paths: 5000, dur: dur, change: change,
				putEvery: 30 * time.Second, beatEvery: 100 * time.Millisecond, addEvery: time.Second, boards: 4,
				shadow: shadow, repo: os.Getenv("FD_MIXED_LOAD_REPO")})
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
