package observe

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/kweiza/flightdeck/internal/gitreader"
	"github.com/kweiza/flightdeck/internal/judge"
	"github.com/kweiza/flightdeck/internal/model"
)

func sha(i int) string { return fmt.Sprintf("%040x", i) }

// fakeGit 은 채집의 가짜 git 이다 - 부른 수(Execs)와 파일 읽기를 센다.
type fakeGit struct {
	mu          sync.Mutex
	execs       atomic.Int64
	wts         []gitreader.Worktree
	tip         string
	remote      *gitreader.RemoteTip
	roots       []string
	changed     []string
	uncommitted map[string][]string
	tree        model.TreeFacts
	files       map[string][]byte
	fileCalls   []string
	ancCalls    int
	anc         judge.AncestryResult
	block       chan struct{} // 있으면 BoundedWorktrees 가 기다린다
	uncErr      error         // 있으면 UncommittedPaths 가 이 오류
	wtErr       error         // 있으면 BoundedWorktrees 가 이 오류
}

func newFakeGit() *fakeGit {
	return &fakeGit{
		wts: []gitreader.Worktree{
			{Path: "/w/main", HEAD: sha(1), Branch: "refs/heads/main"},
			{Path: "/w/x", HEAD: sha(2), Branch: "refs/heads/x"},
		},
		tip: sha(1), roots: []string{sha(100)}, changed: []string{"b.go"},
		uncommitted: map[string][]string{"/w/main": {"a.go"}, "/w/x": {}},
		tree:        model.TreeFacts{Commit: sha(1), Top: []model.TreeName{{Name: "server"}, {Name: "web"}}, Present: map[string]bool{"web": true}},
		files:       map[string][]byte{},
		anc:         judge.AncestryYes,
	}
}

func (g *fakeGit) n() { g.execs.Add(1) }
func (g *fakeGit) BoundedWorktrees(ctx context.Context) ([]gitreader.Worktree, error) {
	g.n()
	if g.block != nil {
		<-g.block
	}
	if g.wtErr != nil {
		return nil, g.wtErr
	}
	return g.wts, nil
}
func (g *fakeGit) BranchTip(context.Context, string) (string, error) {
	g.n()
	if g.tip == "" {
		return "", &model.TreeError{Code: model.TreeErrNoRef}
	}
	return g.tip, nil
}
func (g *fakeGit) RemoteTip(context.Context, string) (gitreader.RemoteTip, bool, error) {
	g.n()
	if g.remote == nil {
		return gitreader.RemoteTip{}, false, nil
	}
	return *g.remote, true, nil
}
func (g *fakeGit) BoundedMergeBase(_ context.Context, a, _ string) (string, error) {
	g.n()
	return a, nil
}
func (g *fakeGit) ChangedPaths(context.Context, string, string) ([]string, map[string]model.LineDelta, error) {
	g.n()
	return g.changed, map[string]model.LineDelta{}, nil
}
func (g *fakeGit) AheadBehind(context.Context, string, string) (int, int, error) {
	g.n()
	return 1, 0, nil
}
func (g *fakeGit) UncommittedPaths(_ context.Context, wt string) ([]string, error) {
	g.n()
	if g.uncErr != nil {
		return nil, g.uncErr
	}
	return g.uncommitted[wt], nil
}
func (g *fakeGit) UncommittedDelta(context.Context, string) (map[string]model.LineDelta, error) {
	g.n()
	return nil, nil
}
func (g *fakeGit) TreeFacts(_ context.Context, commit string, _ []string) (model.TreeFacts, error) {
	g.n()
	t := g.tree
	t.Commit = commit
	return t, nil
}
func (g *fakeGit) BoundedAncestry(context.Context, string, string) (judge.AncestryResult, error) {
	g.n()
	g.mu.Lock()
	g.ancCalls++
	g.mu.Unlock()
	return g.anc, nil
}
func (g *fakeGit) FileAt(_ context.Context, ref, path string) ([]byte, error) {
	g.n()
	g.mu.Lock()
	g.fileCalls = append(g.fileCalls, ref+":"+path)
	g.mu.Unlock()
	if b, ok := g.files[ref+":"+path]; ok {
		return b, nil
	}
	return nil, gitreader.ErrFileNotInRef
}
func (g *fakeGit) RootCommits(context.Context, string) ([]string, error) {
	g.n()
	return g.roots, nil
}
func (g *fakeGit) Execs() int64 { return g.execs.Load() }

// fakeClock 은 손으로 옮기는 두 시계다.
type fakeClock struct {
	mu sync.Mutex
	s  Stamp
}

func newFakeClock() *fakeClock {
	return &fakeClock{s: Stamp{Wall: time.Date(2026, 12, 1, 9, 0, 0, 0, time.UTC), Mono: time.Hour}}
}
func (c *fakeClock) Now() Stamp {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.s
}
func (c *fakeClock) step(wall, mono time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.s.Wall, c.s.Mono = c.s.Wall.Add(wall), c.s.Mono+mono
}

// fakeSender 는 가짜 서버다: 능력과 응답을 정하고, 받은 본문 · 동시 PUT 수를 센다.
type fakeSender struct {
	mu        sync.Mutex
	cap       Capability
	capErr    error
	capCalls  int
	bodies    [][]byte
	inFlight  atomic.Int32
	maxFlight atomic.Int32
	reply     func(body []byte) Reply
	hold      time.Duration
	origin    string // Bound - 비면 testTarget 의 것
	cred      string
	// beforePrepare 는 Put 이 prepare 를 부르기 직전이다(실제 송신 어댑터의 마지막 로컬 I/O 자리).
	beforePrepare func()
}

func (s *fakeSender) Bound() (string, string) {
	if s.origin == "" {
		t := testTarget()
		return t.Dest, t.CredFP
	}
	return s.origin, s.cred
}

func (s *fakeSender) Capability(context.Context) (Capability, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.capCalls++
	return s.cap, s.capErr
}

func (s *fakeSender) Put(_ context.Context, prepare func() ([]byte, bool)) Reply {
	if s.beforePrepare != nil {
		s.beforePrepare()
	}
	body, ok := prepare()
	if !ok {
		return Reply{NotSent: true}
	}
	n := s.inFlight.Add(1)
	defer s.inFlight.Add(-1)
	for {
		m := s.maxFlight.Load()
		if n <= m || s.maxFlight.CompareAndSwap(m, n) {
			break
		}
	}
	if s.hold > 0 {
		time.Sleep(s.hold)
	}
	s.mu.Lock()
	s.bodies = append(s.bodies, append([]byte(nil), body...))
	f := s.reply
	s.mu.Unlock()
	if f == nil {
		return okReply(model.ObservationResult{Accepted: true, Want: &model.ObsWantOut{}, NextAfterS: 30})
	}
	return f(body)
}

func (s *fakeSender) puts() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.bodies)
}

func (s *fakeSender) last(t *testing.T) model.ObservationPut {
	t.Helper()
	s.mu.Lock()
	defer s.mu.Unlock()
	put, err := judge.DecodeObservation(s.bodies[len(s.bodies)-1])
	if err != nil {
		t.Fatal(err)
	}
	return put
}

func okReply(r model.ObservationResult) Reply {
	b, _ := json.Marshal(r)
	return Reply{Status: 200, Header: http.Header{model.HeaderObservations: {"1"}}, Body: b}
}

func errReply(status int, code string, marked bool, extra ...string) Reply {
	h := http.Header{}
	if marked {
		h.Set(model.HeaderObservations, "1")
	}
	for i := 0; i+1 < len(extra); i += 2 {
		h.Set(extra[i], extra[i+1])
	}
	return Reply{Status: status, Header: h, Body: []byte(`{"error":{"code":"` + code + `","message":"m"}}`)}
}

func testTarget() Target {
	origin := "https://fd.test"
	return Target{Dest: origin, DestKey: DestKey(origin), ServerName: "s", CredFP: CredFP("tok"), Project: "proj",
		DefaultBranch: "main", CommonDir: "/w/main/.git", MainPath: "/w/main"}
}

// newObs 는 가짜 git · 시계 · 서버로 지은 관측 함수다.
func newObs(t *testing.T) (*Observer, *fakeGit, *fakeSender, *fakeClock) {
	t.Helper()
	g, s, c := newFakeGit(), &fakeSender{cap: Capability{Observations: true}}, newFakeClock()
	o := &Observer{Root: t.TempDir(), Clock: c, Git: func(Target) Git { return g }, Sender: s,
		InRepo: func(string, string) (bool, error) { return true, nil }}
	return o, g, s, c
}

// turnOn 은 자동 관측 켜기 파일을 둔다.
func turnOn(t *testing.T, root string) {
	t.Helper()
	if err := os.MkdirAll(root, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(OnPath(root), nil, 0o600); err != nil {
		t.Fatal(err)
	}
}

// putState 는 대상의 저장소 상태를 고쳐 쓴다(잠금 밖 - 시험이 Once 앞에서만 부른다).
func putState(t *testing.T, o *Observer, mut func(*RepoState)) {
	t.Helper()
	tg := testTarget()
	rs := LoadRepoState(o.Root, tg)
	mut(&rs)
	os.MkdirAll(filepath.Join(o.Root, tg.DestKey), 0o700)
	if err := os.WriteFile(statePath(o.Root, tg), marshal(rs), 0o600); err != nil {
		t.Fatal(err)
	}
}

// putServer 는 목적지 상태를 고쳐 쓴다.
func putServer(t *testing.T, o *Observer, mut func(*ServerState)) {
	t.Helper()
	tg := testTarget()
	sv := loadServer(o.Root, tg)
	mut(&sv)
	os.MkdirAll(filepath.Join(o.Root, tg.DestKey), 0o700)
	if err := os.WriteFile(serverPath(o.Root, tg.DestKey), marshal(sv), 0o600); err != nil {
		t.Fatal(err)
	}
}
