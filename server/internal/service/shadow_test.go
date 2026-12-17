package service

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"path/filepath"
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

// 관측 그림자(shadow.go)의 서비스 시험. 마운트 쪽은 가짜 ShadowReader(호출을 적고 갈고리로 멈추거나 실패한다)이거나 실 git 이고, 관측 쪽은
// 기기 주체로 PutObservation 을 실제로 부른다 - 커밋 뒤 추출 · 대기열 · 일꾼 · 계수 · 이벤트를 배선 그대로 잰다.

func shSHA(i int) string { return fmt.Sprintf("%040x", i) }

// shadowClock 은 서비스 시계다(관측 나이 · 칸 · 대기 기한을 손으로 민다).
type shadowClock struct{ at atomic.Int64 }

func (c *shadowClock) now() time.Time       { return time.Unix(0, c.at.Load()).UTC() }
func (c *shadowClock) step(d time.Duration) { c.at.Add(int64(d)) }

// fakeShadowGit 은 마운트 답을 손으로 정하는 리더다. hook 이 있으면 호출마다 먼저 부른다(멈춤 · 실패 · 재기).
type fakeShadowGit struct {
	mu        sync.Mutex
	wts       []gitreader.Worktree
	unc       map[string][]string
	tip       string
	mergeBase string
	changed   []string
	ahead     int
	untracked []string
	calls     []string
	hook      func(ctx context.Context, call string) error
}

func (g *fakeShadowGit) enter(ctx context.Context, call string) error {
	g.mu.Lock()
	g.calls = append(g.calls, call)
	h := g.hook
	g.mu.Unlock()
	if h != nil {
		return h(ctx, call)
	}
	return nil
}

func (g *fakeShadowGit) set(fn func(g *fakeShadowGit)) {
	g.mu.Lock()
	defer g.mu.Unlock()
	fn(g)
}

func (g *fakeShadowGit) callsWith(prefix string) []string {
	g.mu.Lock()
	defer g.mu.Unlock()
	var out []string
	for _, c := range g.calls {
		if strings.HasPrefix(c, prefix) {
			out = append(out, c)
		}
	}
	return out
}

func (g *fakeShadowGit) Worktrees(ctx context.Context) ([]gitreader.Worktree, error) {
	if err := g.enter(ctx, "Worktrees"); err != nil {
		return nil, err
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	return append([]gitreader.Worktree(nil), g.wts...), nil
}

func (g *fakeShadowGit) UncommittedPaths(ctx context.Context, wt string) ([]string, error) {
	if err := g.enter(ctx, "UncommittedPaths "+wt); err != nil {
		return nil, err
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	return append([]string(nil), g.unc[wt]...), nil
}

func (g *fakeShadowGit) BranchTip(ctx context.Context, branch string) (string, error) {
	if err := g.enter(ctx, "BranchTip "+branch); err != nil {
		return "", err
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.tip, nil
}

func (g *fakeShadowGit) MergeBase(ctx context.Context, a, b string) (string, error) {
	if err := g.enter(ctx, "MergeBase "+a+" "+b); err != nil {
		return "", err
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.mergeBase, nil
}

func (g *fakeShadowGit) ChangedPaths(ctx context.Context, base, head string) ([]string, map[string]model.LineDelta, error) {
	if err := g.enter(ctx, "ChangedPaths "+base+" "+head); err != nil {
		return nil, nil, err
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	return append([]string(nil), g.changed...), nil, nil
}

func (g *fakeShadowGit) AheadBehind(ctx context.Context, ref, base string) (int, int, error) {
	if err := g.enter(ctx, "AheadBehind "+ref+" "+base); err != nil {
		return 0, 0, err
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.ahead, 0, nil
}

func (g *fakeShadowGit) TreeFacts(ctx context.Context, commit string, paths []string) (model.TreeFacts, error) {
	if err := g.enter(ctx, "TreeFacts "+commit); err != nil {
		return model.TreeFacts{}, err
	}
	return model.TreeFacts{Commit: commit}, nil
}

func (g *fakeShadowGit) UntrackedUnder(ctx context.Context, wt, dir string, max int) ([]string, error) {
	if err := g.enter(ctx, "UntrackedUnder "+wt+" "+dir); err != nil {
		return nil, err
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	return append([]string(nil), g.untracked...), nil
}

// panicShadowGit 은 부르면 패닉하는 리더다(T-A9).
type panicShadowGit struct{}

func (panicShadowGit) Worktrees(context.Context) ([]gitreader.Worktree, error) { panic("shadow git") }
func (panicShadowGit) UncommittedPaths(context.Context, string) ([]string, error) {
	panic("shadow git")
}
func (panicShadowGit) BranchTip(context.Context, string) (string, error)         { panic("shadow git") }
func (panicShadowGit) MergeBase(context.Context, string, string) (string, error) { panic("shadow git") }
func (panicShadowGit) ChangedPaths(context.Context, string, string) ([]string, map[string]model.LineDelta, error) {
	panic("shadow git")
}
func (panicShadowGit) AheadBehind(context.Context, string, string) (int, int, error) {
	panic("shadow git")
}
func (panicShadowGit) TreeFacts(context.Context, string, []string) (model.TreeFacts, error) {
	panic("shadow git")
}
func (panicShadowGit) UntrackedUnder(context.Context, string, string, int) ([]string, error) {
	panic("shadow git")
}

// withShadowTune 은 시험이 그림자 칸(기한 · 맥박 · 배치 쓰기)을 일꾼이 서기 전에 바꾸는 옵션이다. WithObsShadow 뒤에 둔다.
func withShadowTune(fn func(sh *obsShadow)) Option {
	return func(s *Service) {
		if s.shadow != nil {
			fn(s.shadow)
		}
	}
}

type shadowFix struct {
	s    *Service
	st   *store.Store
	sh   *obsShadow
	clk  *shadowClock
	repo string
	dev  context.Context
	logs *bytes.Buffer
	logM *sync.Mutex
}

type lockedBuf struct {
	mu *sync.Mutex
	b  *bytes.Buffer
}

func (l lockedBuf) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.Write(p)
}

func (f *shadowFix) logText() string {
	f.logM.Lock()
	defer f.logM.Unlock()
	return f.logs.String()
}

// shadowAccount 는 그림자 기기의 계정이다 - 운영에서 그림자 기기는 마운트 주인(소유자 계정)의 기기라 소유자 계정으로 둔다(관측 리더의
// JudgeGitRoute 가 소유자 밖 기기를 마운트로 안 읽는다).
const shadowAccount = store.OwnerAccountID

// newShadowFix 는 그림자 기기 m1 · 프로젝트 p(repo) 한 벌이다. repo 가 비면 git 이 아닌 빈 디렉토리다. 기기 m1 은 계정에 묶인 토큰을 가진다.
func newShadowFix(t *testing.T, machine string, repo string, factory ShadowReaderFactory, opts ...Option) *shadowFix {
	t.Helper()
	if repo == "" {
		repo = filepath.Join(tmpBase(t), "repo")
	}
	logs, logM := &bytes.Buffer{}, &sync.Mutex{}
	log := slog.New(slog.NewJSONHandler(lockedBuf{logM, logs}, &slog.HandlerOptions{Level: slog.LevelDebug}))
	st, _ := freshstore.OpenOn(t, freshstore.Postgres, log)
	clk := &shadowClock{}
	clk.at.Store(time.Date(2026, 12, 1, 9, 0, 0, 0, time.UTC).UnixNano())
	all := append([]Option{WithClock(clk.now), WithObsShadow(machine, factory, nil),
		withShadowTune(func(sh *obsShadow) { sh.beatEvery = time.Hour })}, opts...)
	s := New(st, log, all...)
	t.Cleanup(func() {
		if s.shadow != nil {
			s.shadow.close(time.Minute)
		}
	})
	openSession(t, s, "p", repo, repo, "cc-0", "기준")
	return &shadowFix{s: s, st: st, sh: s.shadow, clk: clk, repo: repo, dev: shadowDevice(t, st, "m1"), logs: logs, logM: logM}
}

// shadowDevice 는 기기 행을 계정에 묶고 토큰 지문을 달아 그 기기 주체의 ctx 를 낸다.
func shadowDevice(t *testing.T, st *store.Store, machine string) context.Context {
	t.Helper()
	return accountDevice(t, st, machine, shadowAccount, auth.RoleAdmin)
}

// accountDevice 는 기기 행 machine 을 계정 account(없으면 만든다)에 묶고 토큰 지문을 달아 그 기기 주체의 ctx 를 낸다.
func accountDevice(t *testing.T, st *store.Store, machine, account, role string) context.Context {
	t.Helper()
	tok, err := auth.NewToken(auth.DeviceToken)
	if err != nil {
		t.Fatal(err)
	}
	rawExec(t, st, `INSERT INTO account(id, login, display_name, role, created_at) VALUES ('`+account+`', '`+account+`', 's', '`+role+`',
		'2026-11-01T00:00:00.000000Z') ON CONFLICT DO NOTHING`,
		`UPDATE machine SET account_id = '`+account+`', token_hash = '`+auth.Hash(tok)+`', token_prefix = '`+auth.Prefix(tok)+
			`' WHERE id = '`+machine+`'`)
	return auth.WithPrincipal(context.Background(), auth.Principal{Kind: auth.KindDevice, AccountID: account, Role: role,
		MachineID: machine, DeviceToken: auth.Hash(tok), Bearer: true})
}

// shWT 는 관측 워크트리 하나다(fork = sha1, ahead 0, 바뀐 경로 없음 - 가짜 리더의 기본 답과 같다).
func shWT(path, head, branch string, unc ...string) map[string]any {
	if unc == nil {
		unc = []string{}
	}
	return map[string]any{"path": path, "head_sha": head, "branch": branch, "fork_sha": shSHA(1), "ahead": 0,
		"changed": map[string]any{"paths": []string{}}, "uncommitted": map[string]any{"paths": unc}}
}

// put 은 기기 ctx 로 관측 한 건을 올리고 그림자 일꾼이 다 돌기를 기다린다.
func (f *shadowFix) put(t *testing.T, dev context.Context, seq int, ageMS int64, local string, wts ...map[string]any) {
	t.Helper()
	f.putNoWait(t, dev, seq, ageMS, local, wts...)
	f.sh.idle.Wait()
}

func (f *shadowFix) putNoWait(t *testing.T, dev context.Context, seq int, ageMS int64, local string, wts ...map[string]any) {
	t.Helper()
	putObservation(t, f.s, dev, seq, ageMS, local, wts...)
}

// putObservation 은 기기 ctx 로 프로젝트 p 의 관측 한 건을 올린다(새 행이어야 한다).
func putObservation(t *testing.T, s *Service, dev context.Context, seq int, ageMS int64, local string, wts ...map[string]any) {
	t.Helper()
	if wts == nil {
		wts = []map[string]any{}
	}
	putObservationDoc(t, s, dev, map[string]any{"project": "p", "repo_fingerprint": []string{shSHA(1)}, "seq": seq,
		"observed_at": "2026-12-01T09:00:00Z", "age_ms": ageMS, "trigger": "agent:tick",
		"default_branch": map[string]any{"name": "main", "local_sha": local}, "worktrees": wts})
}

// putObservationDoc 는 기기 ctx 로 관측 본문 doc 한 건을 올리고 결과를 낸다(새 행이어야 한다).
func putObservationDoc(t *testing.T, s *Service, dev context.Context, doc map[string]any) model.ObservationResult {
	t.Helper()
	raw, err := json.Marshal(doc)
	if err != nil {
		t.Fatal(err)
	}
	req, err := judge.DecodeObservation(raw)
	if err != nil {
		t.Fatalf("관측 본문 해석 실패: %v", err)
	}
	res, _, err := s.PutObservation(dev, req, s.Now())
	if err != nil || !res.Accepted || res.Unchanged {
		t.Fatalf("관측 적재가 새 행이 아니다: %+v err=%v", res, err)
	}
	return res
}

func (f *shadowFix) metrics(t *testing.T) *judge.ShadowTally {
	t.Helper()
	m := f.s.ObsShadowMetrics()
	if !m.Enabled {
		t.Fatalf("그림자가 꺼져 있다")
	}
	if m.ByScope["ops"] == nil {
		return judge.NewShadowTally()
	}
	return m.ByScope["ops"]
}

// axisWant 는 축 하나의 기대 계수다(not_run 은 사유별).
type axisWant struct {
	planned, equal, differ, moved, unresolved, failObs, failMount int64
	notRun                                                        map[string]int64
}

type axisCounts struct{ planned, equal, differ, moved, unresolved, failObs, failMount int64 }

func checkAxis(t *testing.T, tl *judge.ShadowTally, axis string, w axisWant) {
	t.Helper()
	c := tl.Pairs[axis]
	got := axisCounts{c.Planned, c.Equal, c.Differ, c.Moved, c.Unresolved, c.FailObs, c.FailMount}
	want := axisCounts{w.planned, w.equal, w.differ, w.moved, w.unresolved, w.failObs, w.failMount}
	if got != want {
		t.Errorf("축 %s 계수 %+v, 기대 %+v", axis, got, want)
	}
	for _, why := range judge.ShadowNotRunReasons {
		if c.NotRun[why] != w.notRun[why] {
			t.Errorf("축 %s 미실행 %s = %d, 기대 %d", axis, why, c.NotRun[why], w.notRun[why])
		}
	}
	if lost, ok := c.Balance(); !ok || lost != 0 {
		t.Errorf("축 %s 분모가 안 맞는다: 예정 %d, 결말 %d", axis, c.Planned, c.Done())
	}
}

func eventPayloads(t *testing.T, st *store.Store, kind string) []string {
	t.Helper()
	rows, err := st.DB().QueryContext(context.Background(), `SELECT payload::text FROM event WHERE kind = '`+kind+`' ORDER BY id`)
	if err != nil {
		t.Fatalf("이벤트 읽기 실패: %v", err)
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var p string
		if err := rows.Scan(&p); err != nil {
			t.Fatal(err)
		}
		out = append(out, p)
	}
	return out
}

// noRaw 는 원문(경로 · 브랜치 · 워크트리 · 저장소 경로)이 이벤트 · 로그에 안 나갔는가다.
func noRaw(t *testing.T, where string, texts []string, raws ...string) {
	t.Helper()
	for _, s := range texts {
		for _, r := range raws {
			if strings.Contains(s, r) {
				t.Errorf("%s 에 원문 %q 가 나갔다: %s", where, r, s)
			}
		}
	}
}

func baseGit(repo string) *fakeShadowGit {
	return &fakeShadowGit{wts: []gitreader.Worktree{{Path: repo, HEAD: shSHA(2), Branch: "refs/heads/main"}},
		unc: map[string][]string{repo: {"a.go"}}, tip: shSHA(1), mergeBase: shSHA(1)}
}

// T-A3 · T-A8: 같은 사실이면 모든 축이 equal 이고 예정 = 결말이다. 미커밋이 다르면 differ 로 세고, 다음 관측이 그때의 마운트 값이면 moved,
// 다른 값이면 unresolved, 11분 안에 안 풀리면 unresolved 다. 그림자는 change_set 을 안 쓴다.
func TestShadowPairEqualThenMovedOrUnresolved(t *testing.T) {
	var g *fakeShadowGit
	f := newShadowFix(t, "m1", "", func(string) ShadowReader { return g })
	g = baseGit(f.repo)
	cs := countRows(t, f.st, `SELECT count(*) FROM change_set`)

	f.put(t, f.dev, 1, 0, shSHA(1), shWT(f.repo, shSHA(2), "main", "a.go"))
	tl := f.metrics(t)
	for _, a := range []string{judge.AxisWorktrees, judge.AxisDefaultTip, judge.AxisHead, judge.AxisBranch, judge.AxisUncommitted,
		judge.AxisFork, judge.AxisChanged, judge.AxisChangedDelta, judge.AxisAhead} {
		checkAxis(t, tl, a, axisWant{planned: 1, equal: 1})
	}
	checkAxis(t, tl, judge.AxisTree, axisWant{})

	// 마운트가 움직였다 → differ, 다음 칸의 관측이 그 마운트 값이면 moved.
	g.set(func(g *fakeShadowGit) { g.unc[f.repo] = []string{"b.go"} })
	f.clk.step(2 * time.Minute)
	f.put(t, f.dev, 2, 0, shSHA(1), shWT(f.repo, shSHA(2), "main", "a.go"))
	f.clk.step(2 * time.Minute)
	f.put(t, f.dev, 3, 0, shSHA(1), shWT(f.repo, shSHA(2), "main", "b.go"))
	// 다시 움직였고 관측은 다른 값으로 갔다 → unresolved. 마지막 differ 는 11분 안에 안 풀린다 → beat 가 unresolved 로 거둔다.
	g.set(func(g *fakeShadowGit) { g.unc[f.repo] = []string{"c.go"} })
	f.clk.step(2 * time.Minute)
	f.put(t, f.dev, 4, 0, shSHA(1), shWT(f.repo, shSHA(2), "main", "b.go"))
	f.clk.step(2 * time.Minute)
	f.put(t, f.dev, 5, 0, shSHA(1), shWT(f.repo, shSHA(2), "main", "d.go"))
	f.clk.step(12 * time.Minute)
	f.sh.beat()

	tl = f.metrics(t)
	checkAxis(t, tl, judge.AxisUncommitted, axisWant{planned: 5, equal: 2, differ: 3, moved: 1, unresolved: 2})
	checkAxis(t, tl, judge.AxisHead, axisWant{planned: 5, equal: 5})
	evs := eventPayloads(t, f.st, judge.EventObsDisagree)
	if len(evs) != 2 {
		t.Fatalf("불일치 이벤트 %d 건, 기대 2(unresolved 둘): %v", len(evs), evs)
	}
	for _, e := range evs {
		if !strings.Contains(e, `"class": "unresolved"`) && !strings.Contains(e, `"class":"unresolved"`) {
			t.Errorf("이벤트 갈래가 unresolved 가 아니다: %s", e)
		}
	}
	noRaw(t, "이벤트", append(evs, eventPayloads(t, f.st, judge.EventObsShadowTally)...), "a.go", "b.go", "c.go", "d.go", f.repo, `"p"`)
	noRaw(t, "로그", []string{f.logText()}, "a.go", "b.go", "c.go", "d.go")
	if n := countRows(t, f.st, `SELECT count(*) FROM change_set`); n != cs {
		t.Fatalf("그림자가 change_set 을 썼다: %d → %d", cs, n)
	}
}

// T-A4: 순수 축은 관측이 쓴 sha 를 그대로 마운트에 묻는다 - 마운트의 지금 main 이 달라도 fork · ahead 는 equal 이다.
func TestShadowPureAxesUseObservedInputs(t *testing.T) {
	var g *fakeShadowGit
	f := newShadowFix(t, "m1", "", func(string) ShadowReader { return g })
	g = baseGit(f.repo)
	g.tip = shSHA(9) // 마운트 main 이 앞서 있다

	f.put(t, f.dev, 1, 0, shSHA(5), shWT(f.repo, shSHA(2), "main", "a.go"))
	tl := f.metrics(t)
	checkAxis(t, tl, judge.AxisDefaultTip, axisWant{planned: 1, differ: 1})
	checkAxis(t, tl, judge.AxisFork, axisWant{planned: 1, equal: 1})
	checkAxis(t, tl, judge.AxisAhead, axisWant{planned: 1, equal: 1})
	for call, want := range map[string]string{"MergeBase": "MergeBase " + shSHA(5) + " " + shSHA(2),
		"AheadBehind": "AheadBehind " + shSHA(2) + " " + shSHA(5), "ChangedPaths": "ChangedPaths " + shSHA(1) + " " + shSHA(2)} {
		got := g.callsWith(call)
		if len(got) != 1 || got[0] != want {
			t.Errorf("%s 인자 %v, 기대 [%s]", call, got, want)
		}
	}
}

// T-A5 · T-A17: 꺼짐 · 꼴 틀린 기기 id 면 그림자가 없다 - 리더를 안 만들고, 적재 · pick 이 그대로이며, 지표는 꺼짐이다.
func TestShadowOffMeansNothing(t *testing.T) {
	for _, id := range []string{"", "bad id!", strings.Repeat("a", 129), "m/1"} {
		made := 0
		s, _ := newSvc(t, WithObsShadow(id, func(string) ShadowReader { made++; return &fakeShadowGit{} }, nil))
		if s.shadow != nil || s.ObsShadowMetrics().Enabled {
			t.Fatalf("기기 id %q 에 그림자가 켜졌다", id)
		}
		repo, wt := newRepoWithWorktree(t, "feat")
		me := openSession(t, s, "p", repo, wt, "cc-1", "나")
		addItem(t, s, "p", "x", []string{"a.go"}, nil)
		if _, err := s.Pick(ctx(), PickInput{Project: "p", SessionID: me.Session.ID, ItemID: "x"}); err != nil {
			t.Fatalf("그림자 꺼짐에서 pick 실패: %v", err)
		}
		if made != 0 {
			t.Fatalf("꺼진 그림자가 리더를 %d 번 만들었다", made)
		}
	}
}

// T-A6: 분모 보존 - 기한에 걸리면 비교 8 · 미실행 52 · 예정 60 이다.
func TestShadowDeadlineKeepsTheDenominator(t *testing.T) {
	var g *fakeShadowGit
	f := newShadowFix(t, "m1", "", func(string) ShadowReader { return g },
		withShadowTune(func(sh *obsShadow) { sh.deadline = 2 * time.Second }))
	g = baseGit(f.repo)
	var wts []map[string]any
	g.wts, g.unc = nil, map[string][]string{}
	for i := 0; i < 60; i++ {
		p := filepath.Join(f.repo, fmt.Sprintf("w%02d", i))
		wts = append(wts, shWT(p, shSHA(2), "main"))
		g.wts = append(g.wts, gitreader.Worktree{Path: p, HEAD: shSHA(2), Branch: "refs/heads/main"})
	}
	var n atomic.Int32
	g.hook = func(ctx context.Context, call string) error {
		if strings.HasPrefix(call, "UncommittedPaths") && n.Add(1) > 8 {
			<-ctx.Done()
			return ctx.Err()
		}
		return nil
	}
	f.put(t, f.dev, 1, 0, shSHA(1), wts...)
	tl := f.metrics(t)
	checkAxis(t, tl, judge.AxisUncommitted, axisWant{planned: 60, equal: 8, notRun: map[string]int64{judge.NotRunDeadline: 52}})
	checkAxis(t, tl, judge.AxisHead, axisWant{planned: 60, equal: 60})
	if got := len(g.callsWith("UncommittedPaths")); got != 9 {
		t.Fatalf("기한 뒤에도 마운트를 불렀다: 미커밋 질문 %d 번(기대 9)", got)
	}
}

// T-A6 · T-A17: 미실행 사유가 각자 자리에서 센다 - unpaired · late · queue_full(열쇠당 하나 · 전체 32) · superseded · no_row(폐기 기기 포함).
func TestShadowNotRunReasons(t *testing.T) {
	var g *fakeShadowGit
	f := newShadowFix(t, "m1", "", func(string) ShadowReader { return g })
	g = baseGit(f.repo)
	onlyObs, onlyMount := filepath.Join(f.repo, "only-obs"), filepath.Join(f.repo, "only-mount")
	g.wts = append(g.wts, gitreader.Worktree{Path: onlyMount, HEAD: shSHA(3), Branch: "refs/heads/x"})

	// unpaired: 양쪽에 하나씩만 있다 - 예정 3(관측 2 + 마운트에만 1), 짝 없음 2.
	f.put(t, f.dev, 1, 0, shSHA(1), shWT(f.repo, shSHA(2), "main", "a.go"), shWT(onlyObs, shSHA(3), "y"))
	tl := f.metrics(t)
	checkAxis(t, tl, judge.AxisHead, axisWant{planned: 3, equal: 1, notRun: map[string]int64{judge.NotRunUnpaired: 2}})
	checkAxis(t, tl, judge.AxisWorktrees, axisWant{planned: 1, differ: 1})
	// 순수 축도 추출 때 예정이 서서 짝 없는 워크트리가 분모에 남는다(돈 것만 세면 제외율 0% 로 통과한다).
	for _, a := range []string{judge.AxisFork, judge.AxisChanged, judge.AxisChangedDelta, judge.AxisAhead} {
		checkAxis(t, tl, a, axisWant{planned: 3, equal: 1, notRun: map[string]int64{judge.NotRunUnpaired: 2}})
	}

	// late: 마운트가 관측보다 40초 뒤에 읽었다(일꾼이 늦게 돌았다) - 미커밋은 late(분모에 남는다), head 는 견준다.
	g.set(func(g *fakeShadowGit) {
		g.wts = g.wts[:1]
		g.hook = func(ctx context.Context, call string) error {
			if call == "Worktrees" {
				f.clk.step(40 * time.Second)
			}
			return nil
		}
	})
	f.clk.step(2 * time.Minute)
	f.put(t, f.dev, 2, 0, shSHA(1), shWT(f.repo, shSHA(2), "main", "a.go"))
	tl = f.metrics(t)
	checkAxis(t, tl, judge.AxisUncommitted, axisWant{planned: 4, equal: 1, notRun: map[string]int64{judge.NotRunUnpaired: 2, judge.NotRunLate: 1}})

	// queue_full: 일꾼을 멈춰 두고 같은 열쇠의 다음 칸 하나 · 다른 열쇠 33개를 넣는다 - 열쇠당 하나, 전체 32.
	gate := make(chan struct{})
	entered := make(chan struct{}, 1)
	g.set(func(g *fakeShadowGit) {
		g.hook = func(ctx context.Context, call string) error {
			if call == "Worktrees" {
				select {
				case entered <- struct{}{}:
				default:
				}
				<-gate
			}
			return nil
		}
	})
	f.clk.step(2 * time.Minute)
	f.putNoWait(t, f.dev, 3, 0, shSHA(1), shWT(f.repo, shSHA(2), "main", "a.go"))
	<-entered
	f.clk.step(2 * time.Minute)
	f.putNoWait(t, f.dev, 4, 0, shSHA(1), shWT(f.repo, shSHA(2), "main", "a.go"))
	for i := 0; i < judge.ShadowQueueMax+1; i++ {
		f.sh.noteCommit("m1", fmt.Sprintf("q%02d", i), judge.ShadowCommit{At: f.s.Now(), Worktrees: 1})
	}
	close(gate)
	f.sh.idle.Wait()
	g.set(func(g *fakeShadowGit) { g.hook = nil })
	tl = f.metrics(t)
	wt := tl.Pairs[judge.AxisWorktrees]
	if wt.NotRun[judge.NotRunQueueFull] != 2 || wt.NotRun[judge.NotRunNoRow] != judge.ShadowQueueMax {
		t.Fatalf("queue_full %d(기대 2) · no_row %d(기대 %d)", wt.NotRun[judge.NotRunQueueFull], wt.NotRun[judge.NotRunNoRow],
			judge.ShadowQueueMax)
	}
	// 통째로 빠진 관측(queue_full · no_row)도 순수 축의 분모에 그 워크트리 수(여기서는 1)만큼 남는다.
	for _, a := range []string{judge.AxisFork, judge.AxisChanged, judge.AxisChangedDelta, judge.AxisAhead} {
		c := tl.Pairs[a]
		if c.NotRun[judge.NotRunQueueFull] != 2 || c.NotRun[judge.NotRunNoRow] != judge.ShadowQueueMax {
			t.Fatalf("순수 축 %s: queue_full %d · no_row %d - 상태 축과 같은 2 · %d 여야 한다", a, c.NotRun[judge.NotRunQueueFull],
				c.NotRun[judge.NotRunNoRow], judge.ShadowQueueMax)
		}
	}

	// superseded: 대기열에 있던 작업의 관측이 그 사이 덮였다(작업을 직접 돌린다 - 대기열 순서는 위에서 쟀다). 직접 돌리는 작업도
	// 추출이 하듯 예정부터 센다.
	gen := judge.ShadowGen(principalOf(f.dev).DeviceToken)
	direct := func(seq int64) {
		f.sh.mu.Lock()
		f.sh.tallyLocked("p", func(t *judge.ShadowTally) { shadowPlanObs(t, 1) })
		f.sh.mu.Unlock()
		f.sh.runPair(shadowObsJob{key: shadowKey{"m1", "p"}, c: judge.ShadowCommit{Ver: judge.ShadowVer{Gen: gen, Seq: seq}, Worktrees: 1}})
	}
	before := tl.Pairs[judge.AxisWorktrees].NotRun[judge.NotRunSuperseded]
	direct(3)
	tl = f.metrics(t)
	if got := tl.Pairs[judge.AxisWorktrees].NotRun[judge.NotRunSuperseded] - before; got != 1 {
		t.Fatalf("덮인 관측이 superseded 로 안 셌다: %d", got)
	}
	// 같은 버전이면 돈다 - 대조군.
	cur := tl.Pairs[judge.AxisWorktrees].Equal
	direct(4)
	if f.metrics(t).Pairs[judge.AxisWorktrees].Equal != cur+1 {
		t.Fatalf("지금 버전의 작업이 견주지 않았다")
	}
	// 폐기된 기기의 행은 그림자 읽기에 안 보인다 → no_row.
	rawExec(t, f.st, `UPDATE machine SET revoked_at = '2026-12-01T10:00:00.000000Z' WHERE id = 'm1'`)
	nr := f.metrics(t).Pairs[judge.AxisWorktrees].NotRun[judge.NotRunNoRow]
	direct(4)
	if f.metrics(t).Pairs[judge.AxisWorktrees].NotRun[judge.NotRunNoRow] != nr+1 {
		t.Fatalf("폐기 기기의 관측이 no_row 로 안 셌다")
	}
	for _, a := range judge.ShadowAxes {
		if lost, ok := f.metrics(t).Pairs[a].Balance(); !ok || lost != 0 {
			t.Errorf("축 %s 분모 유실 %d", a, lost)
		}
	}
}

// T-A7: 자원 격리 - 그림자 git 은 DB 연결 · 그림자 뮤텍스를 놓은 뒤에 불리고, 그림자 리더가 멈춰 있어도 pick · 보드는 기다리지 않는다.
func TestShadowIsolation(t *testing.T) {
	repo, wt := newRepoWithWorktree(t, "feat")
	var g *fakeShadowGit
	f := newShadowFix(t, "m1", repo, func(string) ShadowReader { return g })
	g = baseGit(repo)
	ready, gate := make(chan struct{}), make(chan struct{})
	var held, locked, slot atomic.Int32
	var once sync.Once
	checked := make(chan struct{})
	g.hook = func(ctx context.Context, call string) error {
		// 첫 호출(작업의 첫 git - 좁은 읽기 직후)에서 잰다. 그때 원장을 만지는 것은 이 시험뿐이다(적재 요청은 끝났고 보드 · pick 은 아직이다).
		once.Do(func() {
			<-ready
			if f.st.DB().Stats().InUse != 0 {
				held.Add(1)
			}
			if !f.sh.mu.TryLock() {
				locked.Add(1)
			} else {
				f.sh.mu.Unlock()
			}
			slot.Store(int32(len(f.s.dc.shadowSem))) // 그림자 자리(판정 · 화면 · 세션 자리와 따로)를 쥐고 있다
			close(checked)
			<-gate // 멈춘다 - readShadow 자리를 쥔 채
		})
		return nil
	}
	f.putNoWait(t, f.dev, 1, 0, shSHA(1), shWT(repo, shSHA(2), "main", "a.go"))
	me := openSession(t, f.s, "p", repo, wt, "cc-1", "나")
	addItem(t, f.s, "p", "x", []string{"a.go"}, nil)
	close(ready)
	<-checked
	done := make(chan error, 1)
	go func() {
		if _, err := f.s.Board(ctx(), "p", BoardOptions{}); err != nil {
			done <- err
			return
		}
		_, err := f.s.Pick(ctx(), PickInput{Project: "p", SessionID: me.Session.ID, ItemID: "x"})
		done <- err
	}()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("보드 · pick 실패: %v", err)
		}
	case <-time.After(20 * time.Second):
		t.Fatalf("그림자 리더가 멈추자 보드 · pick 이 기다렸다")
	}
	close(gate)
	f.sh.idle.Wait()
	if slot.Load() != 1 {
		t.Fatalf("그림자 git 이 그림자 자리 밖에서 돌았다(그림자 자리 사용 %d)", slot.Load())
	}
	if held.Load() != 0 || locked.Load() != 0 {
		t.Fatalf("그림자 git 이 DB 연결(%d 번) · 그림자 뮤텍스(%d 번)를 쥔 채 불렸다", held.Load(), locked.Load())
	}
	if len(g.callsWith("")) == 0 {
		t.Fatalf("그림자 git 이 안 불렸다 - 잰 것이 없다")
	}
}

// T-A9: 그림자 리더가 패닉해도 서버는 산다 - 관측 쌍은 그 작업만 버리고, pick 재판정(관측 쪽 계산)은 git 을 안 불러 끝난다.
func TestShadowPanickingReader(t *testing.T) {
	repo, wt := newRepoWithWorktree(t, "feat")
	f := newShadowFix(t, "m1", repo, func(string) ShadowReader { return panicShadowGit{} })
	f.put(t, f.dev, 1, 0, shSHA(1), shWT(repo, shSHA(2), "main", "pipeline/run.py"))
	if !strings.Contains(f.logText(), `"reason":"panic"`) {
		t.Fatalf("패닉을 거둔 기록이 없다")
	}
	f.clk.step(2 * time.Second) // 관측 나이 2초 - 신선 · wrong 구간
	other := openSession(t, f.s, "p", repo, repo, "cc-2", "남")
	if err := f.s.Beat(ctx(), other.Session.ID, model.SignalTool, []string{filepath.Join(repo, "pipeline", "run.py")}); err != nil {
		t.Fatal(err)
	}
	me := openSession(t, f.s, "p", repo, wt, "cc-1", "나")
	addItem(t, f.s, "p", "x", []string{"pipeline/"}, nil)
	res, err := f.s.Pick(ctx(), PickInput{Project: "p", SessionID: me.Session.ID, ItemID: "x"})
	if err != nil || len(res.Overlaps) != 1 {
		t.Fatalf("pick %+v err=%v", res.Overlaps, err)
	}
	f.sh.idle.Wait()
	tl := f.metrics(t)
	if tl.PickJobs["done"] != 1 || tl.Overlap["overlap/overlap"] != 1 {
		t.Fatalf("pick 작업 %v · 겹침 %v", tl.PickJobs, tl.Overlap)
	}
}

// T-A11(서비스 한 줄): 실 git 에서 남의 워크트리 미커밋이 겹치는데 그 기기 관측은 깨끗하다 - 관측 나이 5초 이하면 wrong, 넘으면 aged.
func TestShadowPickMissIsClassifiedByAge(t *testing.T) {
	for _, c := range []struct {
		age  time.Duration
		want string
	}{{3 * time.Second, judge.MissWrong}, {60 * time.Second, judge.MissAged}} {
		t.Run(c.want, func(t *testing.T) {
			repo, wt := newRepoWithWorktree(t, "feat")
			writeFile(t, repo, "pipeline/run.py", "v1\n")
			runGit(t, repo, "add", "-A")
			runGit(t, repo, "commit", "-q", "-m", "run")
			f := newShadowFix(t, "m1", repo, func(r string) ShadowReader { return gitreader.New(r) })
			// 남의 카드는 기준 세션(cc-0, 워크트리 repo)이다.
			head := strings.TrimSpace(runGit(t, repo, "rev-parse", "HEAD"))
			f.put(t, f.dev, 1, 0, head, shWT(repo, head, "main"))
			writeFile(t, repo, "pipeline/run.py", "v2\n") // 관측 뒤에 고쳤다 - 마운트만 본다
			f.clk.step(c.age)
			me := openSession(t, f.s, "p", repo, wt, "cc-1", "나")
			addItem(t, f.s, "p", "x", []string{"pipeline/run.py"}, nil)
			res, err := f.s.Pick(ctx(), PickInput{Project: "p", SessionID: me.Session.ID, ItemID: "x"})
			if err != nil || len(res.Overlaps) != 1 {
				t.Fatalf("마운트 겹침이 안 났다: %+v err=%v", res.Overlaps, err)
			}
			f.sh.idle.Wait()
			tl := f.metrics(t)
			if tl.Missed[c.want] != 1 || tl.Overlap["overlap/none"] != 1 || tl.MountPositiveComparable != 1 {
				t.Fatalf("놓침 %v · 겹침 %v · 비교 가능 양성 %d", tl.Missed, tl.Overlap, tl.MountPositiveComparable)
			}
			var picks []string
			for _, e := range eventPayloads(t, f.st, judge.EventObsDisagree) {
				if strings.Contains(e, `"pick"`) {
					picks = append(picks, e)
				}
			}
			if len(picks) != 1 || !strings.Contains(picks[0], c.want) {
				t.Fatalf("pick 놓침 이벤트 %v", picks)
			}
			noRaw(t, "이벤트", picks, "pipeline", "run.py", repo)
		})
	}
}

// T-A13: 붙잡기는 응답을 안 바꾼다(켬 · 끔 같은 결과) - 자리가 차 있으면 아무것도 안 붙잡고 busy 만 센다.
func TestShadowPickDoesNotChangeTheAnswer(t *testing.T) {
	run := func(on bool, prefill bool) (PickResult, *shadowFix) {
		repo, wt := newRepoWithWorktree(t, "feat")
		var f *shadowFix
		machine := ""
		if on {
			machine = "m1"
		}
		f = newShadowFix(t, machine, repo, func(r string) ShadowReader { return gitreader.New(r) })
		other := openSession(t, f.s, "p", repo, repo, "cc-2", "남")
		if err := f.s.Beat(ctx(), other.Session.ID, model.SignalTool, []string{filepath.Join(repo, "pipeline", "run.py")}); err != nil {
			t.Fatal(err)
		}
		me := openSession(t, f.s, "p", repo, wt, "cc-1", "나")
		addItem(t, f.s, "p", "x", []string{"pipeline/"}, nil)
		if prefill {
			f.sh.pickSem <- struct{}{}
		}
		res, err := f.s.Pick(ctx(), PickInput{Project: "p", SessionID: me.Session.ID, ItemID: "x"})
		if err != nil {
			t.Fatal(err)
		}
		if prefill {
			<-f.sh.pickSem
		}
		if f.sh != nil {
			f.sh.idle.Wait()
		}
		return res, f
	}
	shape := func(r PickResult) string {
		var b strings.Builder
		fmt.Fprintf(&b, "%s|%s|", r.Mode, r.Item.ID)
		for _, o := range r.Overlaps {
			fmt.Fprintf(&b, "%v;", o.Pairs)
		}
		return b.String()
	}
	off, _ := run(false, false)
	on, fOn := run(true, false)
	busy, fBusy := run(true, true)
	if shape(off) != shape(on) || shape(off) != shape(busy) {
		t.Fatalf("그림자가 응답을 바꿨다:\n끔   %s\n켬   %s\n자리참 %s", shape(off), shape(on), shape(busy))
	}
	if j := fOn.metrics(t).PickJobs; j["done"] != 1 || j["busy"] != 0 {
		t.Fatalf("켬: pick 작업 %v", j)
	}
	if j := fBusy.metrics(t).PickJobs; j["done"] != 0 || j["busy"] != 1 {
		t.Fatalf("자리 참: pick 작업 %v(붙잡지 말고 busy 만)", j)
	}
}

// T-A14: 이벤트 예산은 원장의 지난 1시간 수로 시작한다 - 재기동해도 다시 차지 않는다.
func TestShadowEventBudgetStartsFromTheLedger(t *testing.T) {
	var g *fakeShadowGit
	f := newShadowFix(t, "m1", "", func(string) ShadowReader { return g })
	g = baseGit(f.repo)
	for i := 0; i < judge.ShadowEventHourMax; i++ {
		if err := f.st.TryLogEvent(ctx(), judge.EventObsDisagree, "p", "", json.RawMessage(`{"v":2}`)); err != nil {
			t.Fatal(err)
		}
	}
	// 같은 원장 위에 서버를 다시 세운다(재기동).
	log := slog.New(slog.NewTextHandler(&bytes.Buffer{}, nil))
	s2 := New(f.st, log, WithClock(f.clk.now), WithObsShadow("m1", func(string) ShadowReader { return g }, nil),
		withShadowTune(func(sh *obsShadow) { sh.beatEvery = time.Hour }))
	t.Cleanup(func() { s2.shadow.close(time.Minute) })
	f2 := &shadowFix{s: s2, st: f.st, sh: s2.shadow, clk: f.clk, repo: f.repo, dev: f.dev, logs: f.logs, logM: f.logM}
	g.changed = []string{"x.go"} // 순수 축 differ - 이벤트감
	f2.put(t, f.dev, 1, 0, shSHA(1), shWT(f.repo, shSHA(2), "main", "a.go"))
	tl := f2.metrics(t)
	if tl.Pairs[judge.AxisChanged].Differ != 1 || tl.Suppressed != 1 {
		t.Fatalf("changed differ %d · 억제 %d", tl.Pairs[judge.AxisChanged].Differ, tl.Suppressed)
	}
	if n := len(eventPayloads(t, f.st, judge.EventObsDisagree)); n != judge.ShadowEventHourMax {
		t.Fatalf("예산이 찼는데 이벤트를 더 썼다: %d", n)
	}
}

// T-A15: 계수 배치 - 줄 전부가 한 Tx 이고(나쁜 줄 하나면 0행), 쓰기 실패는 같은 (boot, batch) 로 다시 쓰며, 닫기 전에는 0행이다.
func TestShadowTallyBatches(t *testing.T) {
	var g *fakeShadowGit
	var fail atomic.Bool
	var tries []int64
	var mu sync.Mutex
	var f *shadowFix
	f = newShadowFix(t, "m1", "", func(string) ShadowReader { return g }, withShadowTune(func(sh *obsShadow) {
		sh.writeBatch = func(ctx context.Context, lines []store.EventLine) error {
			var hdr struct{ Batch int64 }
			_ = json.Unmarshal(lines[0].Payload, &hdr)
			mu.Lock()
			tries = append(tries, hdr.Batch)
			mu.Unlock()
			if fail.Load() {
				return errors.New("쓰기 실패")
			}
			return f.st.LogEventBatch(ctx, lines)
		}
	}))
	g = baseGit(f.repo)

	// 한 Tx: 나쁜 줄(원장이 거절하는 NUL 바이트)을 끼우면 앞의 좋은 줄도 안 남는다.
	err := f.st.LogEventBatch(ctx(), []store.EventLine{{Kind: judge.EventObsShadowTally, Project: "p", Payload: []byte(`{"v":2}`)},
		{Kind: judge.EventObsShadowTally, Payload: []byte("{\"v\":\"\x00\"}")}})
	if err == nil || len(eventPayloads(t, f.st, judge.EventObsShadowTally)) != 0 {
		t.Fatalf("나쁜 줄이 낀 배치가 일부 남았다(err=%v)", err)
	}

	f.put(t, f.dev, 1, 0, shSHA(1), shWT(f.repo, shSHA(2), "main", "a.go"))
	if n := len(eventPayloads(t, f.st, judge.EventObsShadowTally)); n != 0 {
		t.Fatalf("배치를 끊기 전에 %d 행", n)
	}
	fail.Store(true)
	f.clk.step(11 * time.Minute)
	f.sh.beat() // 벽시계가 단조시계보다 크게 뛰었다 - 끊고 쓴다(실패)
	fail.Store(false)
	f.sh.beat() // 같은 배치를 다시 쓴다
	rows := eventPayloads(t, f.st, judge.EventObsShadowTally)
	if len(rows) != 2 { // 프로젝트 줄 + 서버 줄
		t.Fatalf("배치 행 %d(기대 2): %v", len(rows), rows)
	}
	mu.Lock()
	got := fmt.Sprint(tries)
	mu.Unlock()
	if got != "[1 1]" {
		t.Fatalf("쓰기 시도 배치 번호 %s, 기대 [1 1](실패 뒤 같은 번호)", got)
	}
	if b := f.s.ObsShadowMetrics().Batches; b["failed"] != 1 || b["written"] != 1 {
		t.Fatalf("배치 계수 %v", b)
	}
	var line struct {
		Boot   string `json:"boot"`
		Batch  int64  `json:"batch"`
		AliveS int64  `json:"alive_s"`
	}
	if err := json.Unmarshal([]byte(rows[0]), &line); err != nil || line.Batch != 1 || len(line.Boot) != 16 {
		t.Fatalf("배치 머리 %+v err=%v", line, err)
	}
	if line.AliveS != 0 {
		t.Fatalf("끊긴 구간(벽시계 도약)을 덮음에 넣었다: %d 초", line.AliveS)
	}
	noRaw(t, "배치", rows, f.repo, `"p"`, "a.go")

	// 서버 줄의 batches 는 그 배치 구간의 차분이다(누계를 실으면 읽는 쪽 합이 겹쳐 센다): 배치 2 는 배치 1 의 실패 1 · 쓰기 1 을, 배치 3 은
	// 배치 2 의 쓰기 1 만 싣는다.
	for range 2 {
		f.clk.step(11 * time.Minute)
		f.sh.beat()
	}
	srv := map[int64]map[string]int64{}
	for _, r := range eventPayloads(t, f.st, judge.EventObsShadowTally) {
		var l struct {
			Batch   int64            `json:"batch"`
			Scope   *string          `json:"scope"`
			Batches map[string]int64 `json:"batches"`
		}
		if err := json.Unmarshal([]byte(r), &l); err != nil {
			t.Fatal(err)
		}
		if l.Scope == nil {
			srv[l.Batch] = l.Batches
		}
	}
	if fmt.Sprint(srv[2]) != "map[failed:1 written:1]" || fmt.Sprint(srv[3]) != "map[written:1]" {
		t.Fatalf("서버 줄 batches 차분: 배치 2 %v · 배치 3 %v - map[failed:1 written:1] · map[written:1] 이어야 한다", srv[2], srv[3])
	}
}

// T-A19: 열쇠는 256 개까지 - 넘치면 가장 오래 안 쓴 것을 버리고, 15분 안 쓴 열쇠도 버린다.
func TestShadowKeysAreBounded(t *testing.T) {
	f := newShadowFix(t, "m1", "", func(string) ShadowReader { return &fakeShadowGit{} })
	at := f.s.Now()
	for i := 0; i <= judge.ShadowKeysMax; i++ {
		f.sh.noteCommit("other", fmt.Sprintf("k%03d", i), judge.ShadowCommit{At: at.Add(time.Duration(i) * time.Millisecond)})
	}
	f.sh.mu.Lock()
	n := len(f.sh.rings)
	_, first := f.sh.rings[shadowKey{"other", "k000"}]
	_, last := f.sh.rings[shadowKey{"other", fmt.Sprintf("k%03d", judge.ShadowKeysMax)}]
	f.sh.mu.Unlock()
	if n != judge.ShadowKeysMax || first || !last {
		t.Fatalf("열쇠 %d(기대 %d) · 가장 오래된 것 남음 %v · 새것 있음 %v", n, judge.ShadowKeysMax, first, last)
	}
	f.sh.noteCommit("other", "late", judge.ShadowCommit{At: at.Add(judge.ShadowKeyIdle + time.Minute)})
	f.sh.mu.Lock()
	n = len(f.sh.rings)
	f.sh.mu.Unlock()
	if n != 1 {
		t.Fatalf("15분 안 쓴 열쇠가 남았다: %d", n)
	}
}

// T-A2(서비스): 미커밋 정밀 표본 - 마운트가 `d/` 로 접은 디렉토리의 미추적 파일 전부를 관측의 그 아래 경로와 견준다. 해상도 층은 같다고
// 보지만(관측 d/a.go 가 d/ 로 접힌다) 형제 d/b.go 의 누락을 표본이 잡는다.
func TestShadowPreciseSample(t *testing.T) {
	var g *fakeShadowGit
	f := newShadowFix(t, "m1", "", func(string) ShadowReader { return g })
	g = baseGit(f.repo)
	g.unc[f.repo] = []string{"d/"}
	g.untracked = []string{"d/a.go", "d/b.go"}
	f.put(t, f.dev, 1, 0, shSHA(1), shWT(f.repo, shSHA(2), "main", "d/a.go"))
	tl := f.metrics(t)
	checkAxis(t, tl, judge.AxisUncommitted, axisWant{planned: 1, equal: 1})
	if p := tl.Precise; p.Planned != 1 || p.Differ != 1 {
		t.Fatalf("정밀 표본 %+v, 기대 예정 1 · differ 1", p)
	}
	if got := g.callsWith("UntrackedUnder"); len(got) != 1 || got[0] != "UntrackedUnder "+f.repo+" d/" {
		t.Fatalf("정밀 표본 질문 %v", got)
	}
	evs := eventPayloads(t, f.st, judge.EventObsDisagree)
	if len(evs) != 1 || !strings.Contains(evs[0], "uncommitted_precise") {
		t.Fatalf("정밀 표본 이벤트 %v", evs)
	}
	noRaw(t, "이벤트", evs, "a.go", "b.go", f.repo)
}

// T-A12(서비스): pick 이 고리에서 고른 관측 버전과 지금 행의 버전이 다르면(행이 그 뒤 덮였다) 그 행으로 판정하지 않고 superseded 로 센다.
func TestShadowPickSkipsASupersededRow(t *testing.T) {
	for _, c := range []struct {
		drop, reissue bool
	}{{false, false}, {true, false}, {true, true}} {
		drop := c.drop
		repo, wt := newRepoWithWorktree(t, "feat")
		f := newShadowFix(t, "m1", repo, func(r string) ShadowReader { return gitreader.New(r) })
		f.put(t, f.dev, 1, 0, shSHA(1), shWT(repo, shSHA(2), "main"))
		f.clk.step(2 * time.Minute)
		if c.reissue { // 토큰을 다시 받았다 - 새 세대의 seq 1 이다(seq 만 보면 앞 세대의 seq 1 과 같아 보인다)
			f.put(t, shadowDevice(t, f.st, "m1"), 1, 0, shSHA(1), shWT(repo, shSHA(2), "main"))
		} else {
			f.put(t, f.dev, 2, 0, shSHA(1), shWT(repo, shSHA(2), "main"))
		}
		f.clk.step(2 * time.Second)
		if drop { // seq 2 의 커밋 기록이 아직 고리에 안 닿았다(행은 이미 seq 2)
			f.sh.mu.Lock()
			r := f.sh.rings[shadowKey{"m1", "p"}]
			r.commits = r.commits[:len(r.commits)-1]
			f.sh.mu.Unlock()
		}
		me := openSession(t, f.s, "p", repo, wt, "cc-1", "나")
		addItem(t, f.s, "p", "x", []string{"a.go"}, nil)
		if _, err := f.s.Pick(ctx(), PickInput{Project: "p", SessionID: me.Session.ID, ItemID: "x"}); err != nil {
			t.Fatal(err)
		}
		f.sh.idle.Wait()
		pc := f.metrics(t).PickOf("mount", "idle")
		if drop && (pc.Superseded != 1 || pc.Fresh != 0) || !drop && (pc.Superseded != 0 || pc.Fresh != 1) {
			t.Fatalf("고리 버전 뒤처짐 %+v: 기기 몫 %+v", c, *pc)
		}
	}
}

// 기기 몫 조용함의 허브 재료는 pick 이 카드를 붙잡는 순간(T_cap)의 것이다: T_cap 에 붙어 있던 기기 스트림이 배경 계산 전에 떨어져도 이번
// pick 은 그 기기를 봤음(slow_cadence)으로 세고, 떨어진 뒤의 다음 pick 이 조용함으로 센다. 배경 계산이 허브를 다시 읽으면 이번 pick 이
// 조용함으로 샌다(T_cap 에 기기는 붙어 있었다).
func TestShadowPickReadsTheHubAtCapture(t *testing.T) {
	repo, wt := newRepoWithWorktree(t, "feat")
	gate := make(chan struct{}, 2)
	f := newShadowFix(t, "m1", repo, func(r string) ShadowReader { return gitreader.New(r) },
		withShadowTune(func(sh *obsShadow) { sh.pickHook = func() { <-gate } }))
	var hubMu sync.Mutex
	hub := judge.HubStreams{Born: f.s.Now().Add(-time.Hour), Attached: map[string]time.Time{"m1": f.s.Now()},
		Live: map[string]bool{"m1": true}}
	f.s.AttachObsShadowStream(func() judge.HubStreams {
		hubMu.Lock()
		defer hubMu.Unlock()
		return judge.HubStreams{Born: hub.Born, Attached: maps.Clone(hub.Attached), Live: maps.Clone(hub.Live)}
	})
	me := openSession(t, f.s, "p", repo, wt, "cc-1", "나") // 관측 앞 - 관측 뒤 기기가 말이 없다
	f.clk.step(time.Second)
	f.put(t, f.dev, 1, 0, shSHA(1), shWT(repo, shSHA(2), "main"))
	f.clk.step(11 * time.Minute) // 나이 > 120초 · 시간대 idle
	pick := func(id string) {
		t.Helper()
		addItem(t, f.s, "p", id, []string{"a.go"}, nil)
		if _, err := f.s.Pick(ctx(), PickInput{Project: "p", SessionID: me.Session.ID, ItemID: id}); err != nil {
			t.Fatal(err)
		}
	}
	pick("x") // T_cap: 붙어 있다
	hubMu.Lock()
	hub.Live = map[string]bool{} // 배경 계산 전에 떨어진다(붙은 시각은 관측 앞 그대로)
	hubMu.Unlock()
	gate <- struct{}{}
	f.sh.idle.Wait()
	if pc := f.metrics(t).PickOf("mount", "idle"); pc.Quiet != 0 || pc.Unknown[judge.WhySlowCadence] != 1 {
		t.Fatalf("T_cap 에 붙어 있던 기기: %+v - slow_cadence 1 · quiet 0 이어야 한다", *pc)
	}
	gate <- struct{}{}
	pick("y") // T_cap: 떨어져 있다
	f.sh.idle.Wait()
	if pc := f.metrics(t).PickOf("mount", "idle"); pc.Quiet != 1 || pc.Unknown[judge.WhySlowCadence] != 1 {
		t.Fatalf("T_cap 에 떨어져 있던 기기: %+v - 누계 quiet 1 · slow_cadence 1 이어야 한다", *pc)
	}
}

// pick 일꾼은 자리를 돌려준 뒤에 계수를 누계에 합친다: 누계에 앞 pick 의 done 이 보이는 순간 다음 pick 은 자리를 잡는다(busy 로 안 빠진다).
// 누계로 차례를 재는 쪽(앞 pick 의 done 을 보고 다음 pick 을 부르는 시험)이 자리 반환을 스케줄 운에 기대지 않게 하는 순서다.
//
// ★ 시간으로 맞추지 않는다: 앞 작업을 누계를 합친 직후의 끼움(pickMerged)에 세워 두고, 그동안 시험 고루틴이 다음 pick 을 부른다 - 자리 반환이
// 끼움 뒤로 가면 그 pick 이 늘 busy 다. 자리 반환이 합치기와 끼움 사이로 가면(누계는 보이는데 자리는 아직 찬 순간) 그 pick 은 자리를 잡지만,
// 합치기에 들어서는 끼움(pickMerging)이 그때 자리가 찼음을 본다.
func TestShadowPickFreesTheSlotBeforeTheTally(t *testing.T) {
	repo, wt := newRepoWithWorktree(t, "feat")
	merged, gate := make(chan struct{}, 2), make(chan struct{})
	var once sync.Once
	open := func() { once.Do(func() { close(gate) }) }
	t.Cleanup(open) // 중간에 져도 일꾼을 세워 두지 않는다
	var merging, heldAtMerge atomic.Int32
	f := newShadowFix(t, "m1", repo, func(r string) ShadowReader { return gitreader.New(r) },
		withShadowTune(func(sh *obsShadow) {
			sh.pickMerging = func() {
				merging.Add(1)
				heldAtMerge.Add(int32(len(sh.pickSem)))
			}
			sh.pickMerged = func() { merged <- struct{}{}; <-gate }
		}))
	me := openSession(t, f.s, "p", repo, wt, "cc-1", "나")
	f.clk.step(time.Second)
	f.put(t, f.dev, 1, 0, shSHA(1), shWT(repo, shSHA(2), "main"))
	pick := func(id string) {
		t.Helper()
		addItem(t, f.s, "p", id, []string{"a.go"}, nil)
		if _, err := f.s.Pick(ctx(), PickInput{Project: "p", SessionID: me.Session.ID, ItemID: id}); err != nil {
			t.Fatal(err)
		}
	}
	pick("x")
	select {
	case <-merged:
	case <-time.After(10 * time.Second):
		t.Fatal("앞 pick 의 배경 계산이 누계를 합치지 않았다")
	}
	if j := f.metrics(t).PickJobs; j["done"] != 1 {
		t.Fatalf("앞 pick 을 합친 누계 %v - done 1 이어야 한다", j)
	}
	pick("y") // 앞 작업은 아직 끼움에 서 있다(이벤트 · idle 전)
	open()
	f.sh.idle.Wait()
	if j := f.metrics(t).PickJobs; j["done"] != 2 || j["busy"] != 0 {
		t.Fatalf("pick 작업 %v - 앞 pick 의 done 이 보인 뒤의 pick 은 자리를 잡아야 한다(done 2 · busy 0)", j)
	}
	if m, h := merging.Load(), heldAtMerge.Load(); m != 2 || h != 0 {
		t.Fatalf("합치기에 들어선 작업 %d · 그때 찬 자리 %d - 2 · 0 이어야 한다(누계가 보이기 전에 자리가 비었다)", m, h)
	}
}

// 종료 때 이미 접수한 pick 은 버리지 않는다: 앞 작업이 자리를 돌려준 뒤(합친 직후 끼움)에 다음 pick 이 대기열에 들고 그림자가 서면, 일꾼이
// 끼움에서 돌아온 바퀴에는 종료와 대기열이 함께 준비돼 있다 - 종료를 먼저 보고 대기열을 비워 그 작업을 cancelled 로 세며 자리 · idle 을 정리한다
// (idle 이 서고 자리가 빈다). 버리면 계수에도 없고 자리 · idle 이 새고, 끊긴 바탕 문맥에서 돌리면 read_failed 로 잘못 센다. 종료 뒤의 pick 은
// 대기열에 넣지 않고 그 자리에서 cancelled 다.
func TestShadowStopCancelsTheQueuedPick(t *testing.T) {
	repo, wt := newRepoWithWorktree(t, "feat")
	merged, gate := make(chan struct{}, 2), make(chan struct{})
	var once sync.Once
	open := func() { once.Do(func() { close(gate) }) }
	t.Cleanup(open)
	f := newShadowFix(t, "m1", repo, func(r string) ShadowReader { return gitreader.New(r) },
		withShadowTune(func(sh *obsShadow) { sh.pickMerged = func() { merged <- struct{}{}; <-gate } }))
	me := openSession(t, f.s, "p", repo, wt, "cc-1", "나")
	f.clk.step(time.Second)
	f.put(t, f.dev, 1, 0, shSHA(1), shWT(repo, shSHA(2), "main"))
	pick := func(id string) {
		t.Helper()
		addItem(t, f.s, "p", id, []string{"a.go"}, nil)
		if _, err := f.s.Pick(ctx(), PickInput{Project: "p", SessionID: me.Session.ID, ItemID: id}); err != nil {
			t.Fatal(err)
		}
	}
	idle := func(what string) {
		t.Helper()
		done := make(chan struct{})
		go func() { f.sh.idle.Wait(); close(done) }()
		select {
		case <-done:
		case <-time.After(10 * time.Second):
			t.Fatalf("%s: idle 이 안 선다 - 접수한 작업이 안 끝났다", what)
		}
	}
	pick("x")
	select {
	case <-merged:
	case <-time.After(10 * time.Second):
		t.Fatal("앞 pick 의 배경 계산이 누계를 합치지 않았다")
	}
	pick("y") // 대기열에 든다 - 앞 작업이 자리를 돌려줬고 일꾼은 끼움에 서 있다
	if n := len(f.sh.pickQ); n != 1 {
		t.Fatalf("대기열 %d - 다음 pick 하나가 들어 있어야 한다", n)
	}
	closed := make(chan struct{})
	go func() { f.sh.close(10 * time.Second); close(closed) }()
	<-f.sh.stop // 종료가 시작됐다(바탕 문맥이 끊기고 stop 이 닫혔다) - 일꾼은 아직 끼움에 서 있다
	open()
	select {
	case <-closed:
	case <-time.After(15 * time.Second):
		t.Fatal("그림자가 종료 예산 안에 안 섰다")
	}
	idle("종료")
	if j := f.metrics(t).PickJobs; j["done"] != 1 || j["cancelled"] != 1 || j["read_failed"] != 0 {
		t.Fatalf("pick 작업 %v - done 1 · cancelled 1 · read_failed 0 이어야 한다(접수한 작업을 버리거나 끊긴 문맥에서 돌리지 않는다)", j)
	}
	if n := len(f.sh.pickSem); n != 0 {
		t.Fatalf("종료 뒤 자리 %d - 비어야 한다", n)
	}
	pick("z") // 종료 뒤의 pick - 자리를 잡지만 넣지 않는다
	idle("종료 뒤 pick")
	if j := f.metrics(t).PickJobs; j["cancelled"] != 2 || len(f.sh.pickSem) != 0 || len(f.sh.pickQ) != 0 {
		t.Fatalf("종료 뒤 pick: 작업 %v · 자리 %d · 대기열 %d - cancelled 2 · 빈 자리 · 빈 대기열이어야 한다", j, len(f.sh.pickSem), len(f.sh.pickQ))
	}
}

// 종료가 시작된 뒤(바탕 문맥이 끊긴 뒤) 대기열 갈래로 꺼낸 작업은 돌리지 않는다: 일꾼이 막혀 있는 동안 넣기와 종료가 함께 와 대기열 갈래로 깨는
// 순서다. 시험은 그 상태를 직접 만든다 - 문맥만 끊고(stop 은 아직 열림) 자리를 잡은 작업을 endPick 을 거치지 않고 대기열에 넣는다(endPick 은
// 끊긴 문맥을 보고 넣지 않는다 - 끊기기 직전에 넣은 작업의 자리다). 대기열 하나만 준비돼 있어 일꾼은 그 갈래로 꺼낸다.
func TestShadowPickTakenAfterCancelIsNotRun(t *testing.T) {
	repo, wt := newRepoWithWorktree(t, "feat")
	f := newShadowFix(t, "m1", repo, func(r string) ShadowReader { return gitreader.New(r) })
	openSession(t, f.s, "p", repo, wt, "cc-1", "나")
	f.sh.cancel()
	c := f.sh.tryPick("p")
	if c == nil {
		t.Fatal("자리를 못 잡았다")
	}
	c.called = true
	f.sh.idle.Add(1)
	f.sh.pickQ <- c
	done := make(chan struct{})
	go func() { f.sh.idle.Wait(); close(done) }()
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("idle 이 안 선다 - 꺼낸 작업이 안 끝났다")
	}
	if j := f.metrics(t).PickJobs; j["cancelled"] != 1 || j["read_failed"] != 0 || j["done"] != 0 {
		t.Fatalf("pick 작업 %v - cancelled 1 · read_failed 0 · done 0 이어야 한다(끊긴 문맥에서 돌리지 않는다)", j)
	}
	if n := len(f.sh.pickSem); n != 0 {
		t.Fatalf("자리 %d - 비어야 한다", n)
	}
}
