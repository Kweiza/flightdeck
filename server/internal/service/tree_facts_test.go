package service

import (
	"context"
	"errors"
	"os/exec"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/kweiza/flightdeck/internal/gitreader"
	"github.com/kweiza/flightdeck/internal/model"
)

// 나무 사실 · 옮김의 기억(immutableMemo)과 요청 몫 diff 예산을 잰다. 리더는 대역(treeGit)이고 기다림은 시간이 아니라 끼움 자리
// (waiting · 리더 안의 채널)로 맞춘다. 끝에 ack 의 기준 최상위를 진짜 저장소로 잰다.

// treeGit 은 나무 사실 · 옮김만 답하는 GitReader 대역이다. 다른 메서드를 부르면 nil 인터페이스라 panic 한다(부르면 안 된다).
type treeGit struct {
	GitReader
	calls   atomic.Int64
	facts   func(ctx context.Context, n int64, commit string, paths []string) (model.TreeFacts, error)
	renames func(ctx context.Context, n int64, from, to string) (model.Renames, error)
}

func (g *treeGit) TreeFacts(ctx context.Context, commit string, paths []string) (model.TreeFacts, error) {
	return g.facts(ctx, g.calls.Add(1), commit, paths)
}

func (g *treeGit) RenamedPaths(ctx context.Context, from, to string) (model.Renames, error) {
	return g.renames(ctx, g.calls.Add(1), from, to)
}

func mountFacts(commit string, names ...string) model.TreeFacts {
	f := model.TreeFacts{Commit: commit, Source: model.TreeSourceMount, Top: []model.TreeName{}, Present: map[string]bool{}}
	for _, n := range names {
		f.Top = append(f.Top, model.TreeName{Name: n})
		f.Present[n] = true
	}
	return f
}

func mountRenames(_ context.Context, _ int64, from, to string) (model.Renames, error) {
	return model.Renames{From: from, To: to, Source: model.TreeSourceMount, Pairs: []model.Rename{{From: "a", To: "b"}}, Deleted: []string{}}, nil
}

// memoSvc 는 기억 · 예산만 쓰는 Service 다(원장 없음). git 은 늘 g 다.
func memoSvc(g GitReader) *Service {
	return &Service{dc: newDeriveCache(), now: func() time.Time { return time.Unix(1_700_000_000, 0) }, git: func(string) GitReader { return g }}
}

var (
	c1 = strings.Repeat("1", 40)
	c2 = strings.Repeat("2", 40)
)

// 기억하는 것은 완전한 불변 답뿐이다: 마운트 출처 · 잘리지 않은 최상위 · 물은 커밋의 답. 관측 · 출처 모름 · 잘림 · 다른 커밋의 답 ·
// 실패는 다음 읽기가 다시 잰다.
func TestTreeFactsMemoKeepsOnlyCompleteImmutableAnswers(t *testing.T) {
	for _, tc := range []struct {
		name   string
		answer func(commit string) (model.TreeFacts, error)
		kept   bool
	}{
		{"마운트 · 온전", func(c string) (model.TreeFacts, error) { return mountFacts(c, "a"), nil }, true},
		{"관측", func(c string) (model.TreeFacts, error) {
			f := mountFacts(c, "a")
			f.Source = model.TreeSourceObserved
			return f, nil
		}, false},
		{"출처 없음", func(c string) (model.TreeFacts, error) {
			f := mountFacts(c, "a")
			f.Source = ""
			return f, nil
		}, false},
		{"잘린 최상위", func(c string) (model.TreeFacts, error) {
			f := mountFacts(c, "a")
			f.TopTruncated = true
			return f, nil
		}, false},
		{"다른 커밋의 답", func(string) (model.TreeFacts, error) { return mountFacts(c2, "a"), nil }, false},
		{"실패", func(string) (model.TreeFacts, error) {
			return model.TreeFacts{}, &model.TreeError{Code: model.TreeErrTooLarge, Err: errors.New("크다")}
		}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			g := &treeGit{facts: func(_ context.Context, _ int64, c string, _ []string) (model.TreeFacts, error) { return tc.answer(c) }}
			s := memoSvc(g)
			for range 2 {
				_, _ = s.treeFacts(ctx(), g, readScreen, "/r", c1, nil)
			}
			want := int64(2)
			if tc.kept {
				want = 1
			}
			if n := g.calls.Load(); n != want {
				t.Fatalf("같은 키 두 번에 리더를 %d 번 불렀다, 기대 %d", n, want)
			}
		})
	}
}

// 옮김도 같다: 물은 쌍의 마운트 답만 기억한다.
func TestRenamedPathsMemoKeepsOnlyTheAskedPairsMountAnswer(t *testing.T) {
	for _, tc := range []struct {
		name   string
		answer func(from, to string) model.Renames
		kept   bool
	}{
		{"마운트", func(f, to string) model.Renames { return model.Renames{From: f, To: to, Source: model.TreeSourceMount} }, true},
		{"관측", func(f, to string) model.Renames {
			return model.Renames{From: f, To: to, Source: model.TreeSourceObserved}
		}, false},
		{"뒤바뀐 쌍", func(f, to string) model.Renames { return model.Renames{From: to, To: f, Source: model.TreeSourceMount} }, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			g := &treeGit{renames: func(_ context.Context, _ int64, f, to string) (model.Renames, error) { return tc.answer(f, to), nil }}
			s := memoSvc(g)
			for range 2 {
				if _, err := s.renamedPaths(ctx(), g, readScreen, "/r", newDiffBudget(), c1, c2); err != nil {
					t.Fatal(err)
				}
			}
			want := int64(2)
			if tc.kept {
				want = 1
			}
			if n := g.calls.Load(); n != want {
				t.Fatalf("같은 쌍 두 번에 리더를 %d 번 불렀다, 기대 %d", n, want)
			}
		})
	}
}

// 키는 저장소 경로(Clean) · 커밋 · 정렬 · 중복 제거한 경로들이다. 경로 하나에 든 구분자가 경로 둘과 같은 키가 되지 않는다. 리더는
// 정렬 · 중복 제거한 경로를 받는다.
func TestTreeFactsMemoKeyNormalizesButNeverMerges(t *testing.T) {
	var got [][]string
	g := &treeGit{facts: func(_ context.Context, _ int64, c string, p []string) (model.TreeFacts, error) {
		got = append(got, p)
		return mountFacts(c, "a"), nil
	}}
	s := memoSvc(g)
	steps := []struct {
		repo, commit string
		paths        []string
		calls        int64
	}{
		{"/x/repo", c1, []string{"b", "a", "a"}, 1},
		{"/x/repo/", c1, []string{"a", "b"}, 1},      // 같은 키(경로 Clean · 정렬 · 중복 제거)
		{"/x/./repo", c1, []string{"b", "a"}, 1},     // 같은 키
		{"/x/repo", c1, []string{"a\x00b"}, 2},       // 구분자가 든 경로 하나 ≠ 경로 둘
		{"/x/repo", c1, []string{"a|1:b"}, 3},        // 키 꼴을 흉내 낸 경로도 따로다
		{"/x/other", c1, []string{"a", "b"}, 4},      // 다른 저장소
		{"/x/repo", c2, []string{"a", "b"}, 5},       // 다른 커밋
		{"/x/repo", c1, nil, 6},                      // 경로 없음
		{"/x/repo", c1, []string{}, 6},               // 빈 목록은 없음과 같은 키
		{"/x/repo2", c1, nil, 7},                     // 저장소 이름이 접두일 뿐인 다른 저장소
		{"/x/repo", c1 + "|" + c1, []string{"a"}, 8}, // 커밋 자리에 구분자
	}
	for i, st := range steps {
		if _, err := s.treeFacts(ctx(), g, readScreen, st.repo, st.commit, st.paths); err != nil {
			t.Fatal(err)
		}
		if n := g.calls.Load(); n != st.calls {
			t.Fatalf("단계 %d(%s %q): 리더를 %d 번 불렀다, 기대 %d", i, st.repo, st.paths, n, st.calls)
		}
	}
	if !slices.Equal(got[0], []string{"a", "b"}) {
		t.Fatalf("리더가 받은 경로 %q - 정렬 · 중복 제거한 것이어야 한다", got[0])
	}
}

// 돌려준 값은 부르는 쪽의 사본이다: 고쳐도 기억이 안 바뀐다.
func TestTreeFactsMemoHandsOutCopies(t *testing.T) {
	g := &treeGit{facts: func(_ context.Context, _ int64, c string, _ []string) (model.TreeFacts, error) {
		return mountFacts(c, "a", "b"), nil
	}}
	s := memoSvc(g)
	for i := range 3 {
		f, err := s.treeFacts(ctx(), g, readScreen, "/r", c1, nil)
		if err != nil {
			t.Fatal(err)
		}
		if !slices.Equal(f.TopNames(), []string{"a", "b"}) || len(f.Present) != 2 || !f.Present["a"] {
			t.Fatalf("%d 번째 읽기 %+v - 앞 읽기의 고침이 기억에 샜다", i, f)
		}
		f.Top[0].Name = "zz"
		f.Present["a"] = false
		f.Present["new"] = true
	}
	r, err := s.renamedPaths(ctx(), &treeGit{renames: mountRenames}, readScreen, "/r", newDiffBudget(), c1, c2)
	if err != nil {
		t.Fatal(err)
	}
	r.Pairs[0].To = "zz"
	r.Deleted = append(r.Deleted, "x")
	if r, _ = s.renamedPaths(ctx(), nil, readScreen, "/r", nil, c1, c2); r.Pairs[0].To != "b" || len(r.Deleted) != 0 {
		t.Fatalf("옮김 기억에 고침이 샜다: %+v", r)
	}
}

// strMemo 는 값이 글인 기억의 읽기다(크기 size 로 셈한다).
func strMemo(v string, size int64, reads *int) memoRead[string] {
	return memoRead[string]{
		read:  func(context.Context) (string, error) { *reads++; return v, nil },
		keep:  func(string) (int64, bool) { return size, true },
		clone: func(s string) string { return s },
	}
}

// 건수 · 바이트 상한을 넘으면 가장 오래 안 쓴 끝난 칸부터 버린다(바이트 합도 함께 준다). 혼자 상한을 넘는 답은 기억하지 않는다. 오래
// 안 쓴 칸은 evictIdle 이 버린다.
func TestImmutableMemoEvictsLeastRecentlyUsedByCountAndBytes(t *testing.T) {
	t0 := time.Unix(0, 0)
	at := func(s int) time.Time { return t0.Add(time.Duration(s) * time.Second) }
	keys := func(m *immutableMemo[string]) []string {
		var k []string
		for key := range m.entries {
			k = append(k, key)
		}
		slices.Sort(k)
		return k
	}
	reads := 0
	get := func(m *immutableMemo[string], key string, size int64, s int) {
		t.Helper()
		if v, err := m.get(ctx(), key, readScreen, at(s), strMemo(key, size, &reads)); err != nil || v != key {
			t.Fatalf("%s: %q %v", key, v, err)
		}
	}

	t.Run("건수", func(t *testing.T) {
		m := newImmutableMemo[string](2, 1000)
		get(m, "a", 10, 1)
		get(m, "b", 20, 2)
		get(m, "a", 10, 3) // a 를 새로 쓴다 - b 가 가장 오래 안 쓴 칸이 된다
		get(m, "c", 30, 4)
		if k := keys(m); !slices.Equal(k, []string{"a", "c"}) || m.bytes != 40 {
			t.Fatalf("건수 상한 2: 칸 %q · 바이트 %d - b 가 빠지고 a · c(40)여야 한다", k, m.bytes)
		}
	})
	t.Run("바이트", func(t *testing.T) {
		m := newImmutableMemo[string](10, 100)
		get(m, "a", 40, 1)
		get(m, "b", 40, 2)
		get(m, "a", 40, 3)
		get(m, "c", 40, 4) // 120 > 100 - 가장 오래 안 쓴 b 를 버린다
		if k := keys(m); !slices.Equal(k, []string{"a", "c"}) || m.bytes != 80 {
			t.Fatalf("바이트 상한 100: 칸 %q · 바이트 %d - a · c(80)여야 한다", k, m.bytes)
		}
		before := reads
		get(m, "d", 101, 5)
		get(m, "d", 101, 6)
		if reads-before != 2 || m.bytes != 80 || m.entries["d"] != nil {
			t.Fatalf("혼자 상한을 넘는 답을 기억했다(읽기 %d 번 · 바이트 %d)", reads-before, m.bytes)
		}
		get(m, "e", 100, 7) // 꼭 상한이면 남는다 - 나머지를 다 버린다
		if k := keys(m); !slices.Equal(k, []string{"e"}) || m.bytes != 100 {
			t.Fatalf("꼭 상한인 답: 칸 %q · 바이트 %d", k, m.bytes)
		}
		m.evictIdle(at(7).Add(memoIdle))
		if len(m.entries) != 1 {
			t.Fatal("memoIdle 과 같은 나이의 칸을 버렸다 - 넘어야 버린다")
		}
		m.evictIdle(at(7).Add(memoIdle + time.Second))
		if len(m.entries) != 0 || m.bytes != 0 {
			t.Fatalf("오래 안 쓴 칸이 남았다: %d 칸 · %d 바이트", len(m.entries), m.bytes)
		}
	})
}

// 건수 상한은 읽는 중인 칸까지 센다: 칸이 다 읽는 중이라 버릴 끝난 칸이 없으면 새 키는 칸 없이 읽고(기억 안 함 · 남이 못 올라탐),
// 그 뒤 읽는 중이던 것들이 동시에 끝나도 칸 수가 상한을 넘지 않는다. 기다림은 시간이 아니라 읽기 안의 채널로 맞춘다.
func TestImmutableMemoCountsReadsInFlightAgainstTheEntryCap(t *testing.T) {
	m := newImmutableMemo[string](2, 1000)
	started := make(chan string, 3)
	release := make(chan struct{})
	blocking := func(v string) memoRead[string] {
		return memoRead[string]{
			read: func(context.Context) (string, error) {
				started <- v
				<-release
				return v, nil
			},
			keep:  func(string) (int64, bool) { return 10, true },
			clone: func(s string) string { return s },
		}
	}
	count := func() int {
		m.mu.Lock()
		defer m.mu.Unlock()
		return len(m.entries)
	}
	errs := make(chan error, 3)
	for _, k := range []string{"a", "b"} {
		go func() {
			v, err := m.get(ctx(), k, readScreen, time.Unix(1, 0), blocking(k))
			if err == nil && v != k {
				err = errors.New("다른 값: " + v)
			}
			errs <- err
		}()
	}
	<-started
	<-started // a · b 가 칸을 열고 읽는 중이다
	reads := 0
	if v, err := m.get(ctx(), "c", readScreen, time.Unix(2, 0), strMemo("c", 10, &reads)); err != nil || v != "c" || reads != 1 {
		t.Fatalf("자리 없는 새 키: %q %v 읽기 %d", v, err, reads)
	}
	if n := count(); n != 2 || m.entries["c"] != nil {
		t.Fatalf("읽는 중인 칸 2 개로 찬 기억에 새 칸을 열었다: %d 칸", n)
	}
	// 같은 키 d 를 둘이 동시에 물어도 칸이 없으니 서로 올라타지 않고 각자 읽는다.
	go func() {
		v, err := m.get(ctx(), "d", readScreen, time.Unix(3, 0), blocking("d"))
		if err == nil && v != "d" {
			err = errors.New("다른 값: " + v)
		}
		errs <- err
	}()
	<-started
	if n := count(); n != 2 {
		t.Fatalf("칸 없이 읽는 중인 d 가 칸을 열었다: %d 칸", n)
	}
	close(release) // a · b · d 가 함께 끝난다
	for range 3 {
		if err := <-errs; err != nil {
			t.Fatal(err)
		}
	}
	if n := count(); n > 2 || m.bytes != int64(10*n) {
		t.Fatalf("동시 완료 뒤 %d 칸 · %d 바이트 - 건수 상한 2 를 넘었다", n, m.bytes)
	}
	if m.entries["c"] != nil || m.entries["d"] != nil {
		t.Fatal("칸 없이 읽은 답을 기억했다")
	}
	// 끝난 칸이 생기면 다시 자리를 만든다(가장 오래 안 쓴 것부터 버린다).
	if _, err := m.get(ctx(), "e", readScreen, time.Unix(4, 0), strMemo("e", 10, &reads)); err != nil || m.entries["e"] == nil || count() != 2 {
		t.Fatalf("끝난 칸을 버리고 자리를 못 만들었다: %v · %d 칸", err, count())
	}
}

// 보관소 정리(deriveCache.evict - 화면 읽기 끝마다 부른다)가 나무 사실 · 옮김 기억의 오래 안 쓴 칸도 버린다.
func TestDeriveCacheEvictDropsIdleTreeMemos(t *testing.T) {
	g := &treeGit{
		facts: func(_ context.Context, _ int64, c string, _ []string) (model.TreeFacts, error) {
			return mountFacts(c, "a"), nil
		},
		renames: mountRenames,
	}
	s := memoSvc(g)
	if _, err := s.treeFacts(ctx(), g, readScreen, "/r", c1, nil); err != nil {
		t.Fatal(err)
	}
	if _, err := s.renamedPaths(ctx(), g, readScreen, "/r", newDiffBudget(), c1, c2); err != nil {
		t.Fatal(err)
	}
	s.dc.evict(s.now().Add(memoIdle + time.Second))
	if n, m := len(s.dc.trees.entries), len(s.dc.renames.entries); n != 0 || m != 0 {
		t.Fatalf("오래 안 쓴 기억이 남았다: 나무 사실 %d 칸 · 옮김 %d 칸", n, m)
	}
}

type factsResult struct {
	f   model.TreeFacts
	err error
}

// 같은 키를 누가 읽는 중이면 올라탄다(리더 한 번). 판정 자리(readNow)는 판정이 연 읽기에만 올라타고, 화면 · 세션이 연 읽기는 안 기다리고
// 따로 읽는다 - 그 답은 기억하지 않고, 연 쪽의 답이 기억된다.
func TestTreeFactsMemoJoinsAReadInFlight(t *testing.T) {
	for _, tc := range []struct {
		name       string
		lead, join readMode
		joins      bool
	}{
		{"화면 → 화면", readScreen, readScreen, true},
		{"판정 → 판정", readNow, readNow, true},
		{"판정 → 화면", readNow, readScreen, true},
		{"세션 → 세션", readSession, readSession, true},
		{"화면 → 판정", readScreen, readNow, false},
		{"세션 → 판정", readSession, readNow, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			release, entered := make(chan struct{}), make(chan struct{}, 1)
			g := &treeGit{facts: func(_ context.Context, n int64, c string, _ []string) (model.TreeFacts, error) {
				if n == 1 {
					entered <- struct{}{}
					<-release
					return mountFacts(c, "lead"), nil
				}
				return mountFacts(c, "alone"), nil
			}}
			s := memoSvc(g)
			waiting := make(chan struct{}, 1)
			s.dc.trees.waiting = func() { waiting <- struct{}{} }
			call := func(mode readMode) chan factsResult {
				ch := make(chan factsResult, 1)
				go func() {
					f, err := s.treeFacts(ctx(), g, mode, "/r", c1, nil)
					ch <- factsResult{f, err}
				}()
				return ch
			}
			lead := call(tc.lead)
			<-entered
			join := call(tc.join)
			if tc.joins {
				<-waiting
				close(release)
				if r := <-join; r.err != nil || !slices.Equal(r.f.TopNames(), []string{"lead"}) {
					t.Fatalf("올라탄 쪽 %+v - 연 쪽의 답이어야 한다", r)
				}
			} else {
				if r := <-join; r.err != nil || !slices.Equal(r.f.TopNames(), []string{"alone"}) {
					t.Fatalf("판정 자리 %+v - 화면이 연 읽기를 기다리지 않고 따로 읽어야 한다", r)
				}
				close(release)
			}
			if r := <-lead; r.err != nil || !slices.Equal(r.f.TopNames(), []string{"lead"}) {
				t.Fatalf("연 쪽 %+v", r)
			}
			calls := g.calls.Load()
			if want := map[bool]int64{true: 1, false: 2}[tc.joins]; calls != want {
				t.Fatalf("리더를 %d 번 불렀다, 기대 %d", calls, want)
			}
			if f, _ := s.treeFacts(ctx(), g, tc.join, "/r", c1, nil); !slices.Equal(f.TopNames(), []string{"lead"}) || g.calls.Load() != calls {
				t.Fatalf("기억된 답 %q(리더 %d 번) - 연 쪽의 답이 기억돼야 한다", f.TopNames(), g.calls.Load())
			}
		})
	}
}

// 올라탄 쪽의 기다림은 자기 ctx 안이다: 끝나면 ctx 오류(사유 timeout)로 돌아오고, 연 쪽은 그대로 읽어 기억한다.
func TestTreeFactsMemoWaiterHonoursItsOwnDeadline(t *testing.T) {
	release, entered := make(chan struct{}), make(chan struct{}, 1)
	g := &treeGit{facts: func(_ context.Context, _ int64, c string, _ []string) (model.TreeFacts, error) {
		entered <- struct{}{}
		<-release
		return mountFacts(c, "a"), nil
	}}
	s := memoSvc(g)
	waiting := make(chan struct{}, 1)
	s.dc.trees.waiting = func() { waiting <- struct{}{} }
	lead := make(chan error, 1)
	go func() { _, err := s.treeFacts(ctx(), g, readScreen, "/r", c1, nil); lead <- err }()
	<-entered
	wctx, cancel := context.WithCancel(ctx())
	join := make(chan error, 1)
	go func() { _, err := s.treeFacts(wctx, g, readScreen, "/r", c1, nil); join <- err }()
	<-waiting
	cancel()
	if err := <-join; !errors.Is(err, context.Canceled) || model.TreeErrCode(err) != model.TreeErrTimeout {
		t.Fatalf("끊긴 기다림 %v(사유 %q) - ctx 오류 · timeout 이어야 한다", err, model.TreeErrCode(err))
	}
	close(release)
	if err := <-lead; err != nil {
		t.Fatal(err)
	}
	if _, err := s.treeFacts(ctx(), g, readScreen, "/r", c1, nil); err != nil || g.calls.Load() != 1 {
		t.Fatalf("연 쪽의 답이 기억되지 않았다(리더 %d 번, %v)", g.calls.Load(), err)
	}
}

// 연 쪽의 요청이 끊겨 난 실패는 올라탄 쪽에 넘기지 않는다 - 올라탄 쪽이 다시 읽는다. 그 밖의 실패는 함께 쓰되 기억하지 않는다.
func TestTreeFactsMemoSharesFailuresButRetriesAnAbandonedRead(t *testing.T) {
	t.Run("연 쪽이 끊김", func(t *testing.T) {
		entered := make(chan struct{}, 1)
		g := &treeGit{facts: func(c context.Context, n int64, commit string, _ []string) (model.TreeFacts, error) {
			if n == 1 {
				entered <- struct{}{}
				<-c.Done()
				return model.TreeFacts{}, c.Err()
			}
			return mountFacts(commit, "a"), nil
		}}
		s := memoSvc(g)
		waiting := make(chan struct{}, 1)
		s.dc.trees.waiting = func() { waiting <- struct{}{} }
		lctx, cancel := context.WithCancel(ctx())
		lead := make(chan error, 1)
		go func() { _, err := s.treeFacts(lctx, g, readScreen, "/r", c1, nil); lead <- err }()
		<-entered
		join := make(chan factsResult, 1)
		go func() { f, err := s.treeFacts(ctx(), g, readScreen, "/r", c1, nil); join <- factsResult{f, err} }()
		<-waiting
		cancel()
		if err := <-lead; !errors.Is(err, context.Canceled) {
			t.Fatalf("연 쪽 %v", err)
		}
		if r := <-join; r.err != nil || !r.f.Present["a"] || g.calls.Load() != 2 {
			t.Fatalf("올라탄 쪽 %+v(리더 %d 번) - 자기가 다시 읽어야 한다", r, g.calls.Load())
		}
		if _, err := s.treeFacts(ctx(), g, readScreen, "/r", c1, nil); err != nil || g.calls.Load() != 2 {
			t.Fatalf("다시 읽은 답이 기억되지 않았다(리더 %d 번)", g.calls.Load())
		}
	})
	t.Run("그 밖의 실패", func(t *testing.T) {
		release, entered := make(chan struct{}), make(chan struct{}, 1)
		boom := &model.TreeError{Code: model.TreeErrTooLarge, Err: errors.New("크다")}
		g := &treeGit{facts: func(_ context.Context, n int64, _ string, _ []string) (model.TreeFacts, error) {
			if n == 1 {
				entered <- struct{}{}
				<-release
			}
			return model.TreeFacts{}, boom
		}}
		s := memoSvc(g)
		waiting := make(chan struct{}, 1)
		s.dc.trees.waiting = func() { waiting <- struct{}{} }
		lead := make(chan error, 1)
		go func() { _, err := s.treeFacts(ctx(), g, readScreen, "/r", c1, nil); lead <- err }()
		<-entered
		join := make(chan error, 1)
		go func() { _, err := s.treeFacts(ctx(), g, readScreen, "/r", c1, nil); join <- err }()
		<-waiting
		close(release)
		if l, j := <-lead, <-join; !errors.Is(l, boom) || !errors.Is(j, boom) || g.calls.Load() != 1 {
			t.Fatalf("연 쪽 %v · 올라탄 쪽 %v(리더 %d 번) - 한 읽기의 실패를 함께 써야 한다", l, j, g.calls.Load())
		}
		if _, err := s.treeFacts(ctx(), g, readScreen, "/r", c1, nil); !errors.Is(err, boom) || g.calls.Load() != 2 {
			t.Fatalf("실패를 기억했다(리더 %d 번)", g.calls.Load())
		}
	})
}

// 리더가 panic 해도 칸이 남지 않는다: 올라탄 쪽은 다시 읽고, 그 키는 막히지 않는다.
func TestTreeFactsMemoSurvivesAPanickingRead(t *testing.T) {
	release, entered := make(chan struct{}), make(chan struct{}, 1)
	g := &treeGit{facts: func(_ context.Context, n int64, c string, _ []string) (model.TreeFacts, error) {
		if n == 1 {
			entered <- struct{}{}
			<-release
			panic("리더가 무너졌다")
		}
		return mountFacts(c, "a"), nil
	}}
	s := memoSvc(g)
	waiting := make(chan struct{}, 1)
	s.dc.trees.waiting = func() { waiting <- struct{}{} }
	recovered := make(chan any, 1)
	go func() {
		defer func() { recovered <- recover() }()
		_, _ = s.treeFacts(ctx(), g, readScreen, "/r", c1, nil)
	}()
	<-entered
	join := make(chan factsResult, 1)
	go func() { f, err := s.treeFacts(ctx(), g, readScreen, "/r", c1, nil); join <- factsResult{f, err} }()
	<-waiting
	close(release)
	if p := <-recovered; p == nil {
		t.Fatal("panic 이 삼켜졌다 - 부른 쪽까지 올라가야 한다")
	}
	if r := <-join; r.err != nil || !r.f.Present["a"] || g.calls.Load() != 2 {
		t.Fatalf("올라탄 쪽 %+v(리더 %d 번) - 자기가 다시 읽어야 한다", r, g.calls.Load())
	}
}

// 요청 하나는 옮김 diff 를 renameDiffsPerRequest 번까지 새로 띄운다. 넘으면 git 을 안 부르고 diff_budget 이다. 기억에 맞거나 도는
// 읽기에 올라타면 세지 않는다. nil 예산은 다 쓴 것과 같다.
func TestRenamedPathsSpendsTheRequestDiffBudgetOnlyOnNewDiffs(t *testing.T) {
	g := &treeGit{renames: mountRenames}
	s := memoSvc(g)
	from := func(i int) string { return strings.Repeat(string(rune('a'+i)), 40) }
	b := newDiffBudget()
	for i := range renameDiffsPerRequest {
		if _, err := s.renamedPaths(ctx(), g, readScreen, "/r", b, from(i), c2); err != nil {
			t.Fatalf("%d 번째 diff: %v", i+1, err)
		}
	}
	_, err := s.renamedPaths(ctx(), g, readScreen, "/r", b, from(renameDiffsPerRequest), c2)
	if model.TreeErrCode(err) != model.TreeErrBudget || g.calls.Load() != renameDiffsPerRequest {
		t.Fatalf("예산을 넘는 diff: %v(리더 %d 번) - git 없이 diff_budget 이어야 한다", err, g.calls.Load())
	}
	if _, err := s.renamedPaths(ctx(), g, readScreen, "/r", b, from(0), c2); err != nil {
		t.Fatalf("다 쓴 예산의 기억 맞음: %v - 세지 않아야 한다", err)
	}
	if _, err := s.renamedPaths(ctx(), g, readScreen, "/r", nil, from(0), c2); err != nil {
		t.Fatalf("nil 예산의 기억 맞음: %v", err)
	}
	if _, err := s.renamedPaths(ctx(), g, readNow, "/r", nil, from(9), c2); model.TreeErrCode(err) != model.TreeErrBudget {
		t.Fatalf("nil 예산의 새 diff: %v - diff_budget 이어야 한다", err)
	}

	// 도는 읽기에 올라타면 다 쓴 예산으로도 답을 받는다.
	release, entered := make(chan struct{}), make(chan struct{}, 1)
	g2 := &treeGit{renames: func(c context.Context, n int64, f, to string) (model.Renames, error) {
		entered <- struct{}{}
		<-release
		return mountRenames(c, n, f, to)
	}}
	s2 := memoSvc(g2)
	waiting := make(chan struct{}, 1)
	s2.dc.renames.waiting = func() { waiting <- struct{}{} }
	lead := make(chan error, 1)
	go func() { _, err := s2.renamedPaths(ctx(), g2, readScreen, "/r", newDiffBudget(), c1, c2); lead <- err }()
	<-entered
	join := make(chan error, 1)
	go func() { _, err := s2.renamedPaths(ctx(), g2, readScreen, "/r", nil, c1, c2); join <- err }()
	<-waiting
	close(release)
	if l, j := <-lead, <-join; l != nil || j != nil || g2.calls.Load() != 1 {
		t.Fatalf("연 쪽 %v · 올라탄 쪽 %v(리더 %d 번)", l, j, g2.calls.Load())
	}

	// 판정 자리가 따로 읽는 것은 새 diff 다 - 예산을 쓴다.
	release2, entered2 := make(chan struct{}), make(chan struct{}, 1)
	g3 := &treeGit{renames: func(c context.Context, n int64, f, to string) (model.Renames, error) {
		if n == 1 {
			entered2 <- struct{}{}
			<-release2
		}
		return mountRenames(c, n, f, to)
	}}
	s3 := memoSvc(g3)
	go func() { _, err := s3.renamedPaths(ctx(), g3, readScreen, "/r", newDiffBudget(), c1, c2); lead <- err }()
	<-entered2
	if _, err := s3.renamedPaths(ctx(), g3, readNow, "/r", nil, c1, c2); model.TreeErrCode(err) != model.TreeErrBudget {
		t.Fatalf("판정 자리의 따로 읽기가 예산 없이 diff 를 띄웠다: %v", err)
	}
	close(release2)
	if err := <-lead; err != nil {
		t.Fatal(err)
	}
}

// 기억이 맞으면 git 자리를 안 잡는다: 판정 자리가 다 찬 채 끝난 ctx 로도 기억은 답하고, 기억에 없는 키는 자리를 못 잡아 ctx 오류다.
func TestTreeFactsMemoHitTakesNoGitSlot(t *testing.T) {
	g := &treeGit{facts: func(_ context.Context, _ int64, c string, _ []string) (model.TreeFacts, error) {
		return mountFacts(c, "a"), nil
	}}
	s := memoSvc(g)
	if _, err := s.treeFacts(ctx(), s.gitIn("/r", readNow), readNow, "/r", c1, nil); err != nil {
		t.Fatal(err)
	}
	for range cap(s.dc.judgeSem) {
		s.dc.judgeSem <- struct{}{}
	}
	done, cancel := context.WithCancel(ctx())
	cancel()
	if f, err := s.treeFacts(done, s.gitIn("/r", readNow), readNow, "/r", c1, nil); err != nil || !f.Present["a"] {
		t.Fatalf("기억 맞음이 자리를 기다렸다: %+v %v", f, err)
	}
	if _, err := s.treeFacts(done, s.gitIn("/r", readNow), readNow, "/r", c2, nil); !errors.Is(err, context.Canceled) {
		t.Fatalf("기억에 없는 키: %v - 자리를 못 잡아 ctx 오류여야 한다", err)
	}
	if n := g.calls.Load(); n != 1 {
		t.Fatalf("리더를 %d 번 불렀다, 기대 1", n)
	}
}

// ── ack 의 기준 최상위(진짜 저장소) ──

// gitStdinIn 은 준비용 git 을 stdin 과 함께 부른다(피시험 코드가 아니다).
func gitStdinIn(t *testing.T, dir, stdin string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", append([]string{"-C", dir, "-c", "user.name=fd test", "-c", "user.email=fd@test.invalid"}, args...)...)
	cmd.Stdin = strings.NewReader(stdin)
	out, err := cmd.Output()
	if err != nil {
		t.Fatalf("준비용 git %v 실패: %v", args[:1], err)
	}
	return strings.TrimSpace(string(out))
}

// moveMainTo 는 기본 브랜치 끝을 나무 tree 의 새 커밋으로 옮기고 그 OID 를 낸다.
func moveMainTo(t *testing.T, repo, tree string) string {
	t.Helper()
	c := gitStdinIn(t, repo, "", "commit-tree", tree, "-p", "refs/heads/main", "-m", "t")
	runGit(t, repo, "update-ref", "refs/heads/main", c)
	return c
}

// ack 의 기준 최상위는 gitlink 를 포함한 이름 전부를 git 의 나무 순서로 남긴다 - `ls-tree --name-only` 의 이름을 UTF-8 로 고친 것과 같다
// (깨진 바이트는 U+FFFD). 빈 나무는 빈 목록 [] 이다(NULL 이 아니다).
func TestSubprojectAckBaseIsTheWholeTopInTreeOrder(t *testing.T) {
	f := newSubprojectFixture(t)
	b := gitStdinIn(t, f.repo, "x\n", "hash-object", "-w", "--stdin")
	server := strings.TrimSpace(runGit(t, f.repo, "rev-parse", "HEAD:server"))
	line := func(mode, typ, oid, name string) string { return mode + " " + typ + " " + oid + "\t" + name + "\x00" }
	tree := gitStdinIn(t, f.repo, line("100644", "blob", b, "README.md")+line("040000", "tree", server, "server")+
		line("160000", "commit", strings.Repeat("c", 40), "vendor")+line("100644", "blob", b, "a\xffb")+
		line("100644", "blob", b, "a-b")+line("120000", "blob", b, "link"), "mktree", "-z")
	head := moveMainTo(t, f.repo, tree)

	var want []string
	for _, n := range strings.Split(strings.TrimSuffix(runGit(t, f.repo, "ls-tree", "-z", "--name-only", head), "\x00"), "\x00") {
		want = append(want, strings.ToValidUTF8(n, "�"))
	}
	if !slices.Contains(want, "vendor") || !slices.Contains(want, "a�b") || len(want) != 6 {
		t.Fatalf("전제가 깨졌다 - ls-tree 이름 %q", want)
	}
	r := f.revise(t, aliceDevice(), subAck())
	if r.Base.SHA != head || !slices.Equal(r.Base.Top, want) {
		t.Fatalf("ack 기준 %s %q - %s 의 이름 전부(나무 순서) %q 여야 한다", r.Base.SHA, r.Base.Top, head, want)
	}

	moveMainTo(t, f.repo, gitStdinIn(t, f.repo, "", "mktree", "-z"))
	r = f.revise(t, aliceDevice(), subAck())
	if r.Base.Top == nil || len(r.Base.Top) != 0 {
		t.Fatalf("빈 나무의 ack 기준 %#v - 빈 목록이어야 한다", r.Base.Top)
	}
	if n := countRows(t, f.st, `SELECT count(*) FROM project_subproject_revision WHERE rev = $1 AND base_top = '[]'`, r.Rev); n != 1 {
		t.Fatalf("빈 나무의 ack 가 base_top 을 [] 로 남기지 않았다(%d 행)", n)
	}
}

// failTreeGit 은 기본 브랜치 끝은 진짜로 읽고 나무 사실은 err 로 실패한다.
type failTreeGit struct {
	GitReader
	err error
}

func (g failTreeGit) TreeFacts(context.Context, string, []string) (model.TreeFacts, error) {
	return model.TreeFacts{}, g.err
}

// 최상위 이름을 못 읽으면(상한 넘음 · 시간 초과 · 저장소 밖 등) ack 는 409 subproject_base_unknown 이고 원장 변화 0 이다.
func TestSubprojectAckRefusesWhenTheTopCannotBeRead(t *testing.T) {
	for _, code := range []string{model.TreeErrTooLarge, model.TreeErrTimeout, model.TreeErrOutside, model.TreeErrLazyFetch} {
		t.Run(code, func(t *testing.T) {
			f := newSubprojectFixture(t, WithGitFactory(func(repo string) GitReader {
				return failTreeGit{GitReader: gitreader.New(repo), err: &model.TreeError{Code: code, Err: errors.New("못 읽는다")}}
			}))
			before := f.ledger(t)
			_, err := f.s.ReviseSubprojects(aliceDevice(), subAck())
			if c := subprojectCode(err); c != CodeSubprojectBaseUnknown {
				t.Fatalf("최상위를 못 읽는 ack: %s(%v) - %s 여야 한다", c, err, CodeSubprojectBaseUnknown)
			}
			if after := f.ledger(t); after != before {
				t.Fatalf("거절이 원장을 바꿨다: %s → %s", before, after)
			}
		})
	}
}
