package service

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/kweiza/flightdeck/internal/gitreader"
	"github.com/kweiza/flightdeck/internal/store/storetest/freshstore"
)

// stuckUncommitted 는 stuck 이 켜져 있으면 미커밋 읽기가 ctx 가 끝날 때까지 안 돌아오는 리더다(큰 저장소의 느린 git status 의 끝 모양).
type stuckUncommitted struct {
	GitReader
	stuck *atomic.Bool
}

func (g stuckUncommitted) UncommittedPaths(ctx context.Context, wt string) ([]string, error) {
	if g.stuck.Load() {
		<-ctx.Done()
		return nil, ctx.Err()
	}
	return g.GitReader.UncommittedPaths(ctx, wt)
}

func newStuckSvc(t *testing.T) (*Service, *atomic.Bool) {
	t.Helper()
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	st, _ := freshstore.OpenOn(t, freshstore.Postgres, log)
	stuck := &atomic.Bool{}
	s := New(st, log, WithGitFactory(func(repo string) GitReader {
		return stuckUncommitted{GitReader: gitreader.New(repo), stuck: stuck}
	}))
	return s, stuck
}

// 판정 자리 git 이 클라이언트 기한을 넘겨도 선점은 그 기한 안에 성공으로 돌아오고, 못 읽은 축을 기한 사유로 고백한다.
// 고치기 전에는 요청 ctx 가 안 끊기는 한 git 을 끝까지 기다렸다(운영에서는 클라이언트가 5초에 끊어 500).
func TestPickCutsJudgeGitAtClientDeadline(t *testing.T) {
	s, stuck := newStuckSvc(t)
	repo, wt := newRepoWithWorktree(t, "feat")
	waitBehind(t, s)
	sess := openSession(t, s, "p", repo, wt, "cc-1", "feat").Session
	addItem(t, s, "p", "it", []string{"a.go"}, nil)

	stuck.Store(true)
	type out struct {
		res PickResult
		err error
	}
	done := make(chan out, 1)
	start := time.Now()
	go func() {
		res, err := s.Pick(ctx(), PickInput{Project: "p", SessionID: sess.ID, ItemID: "it",
			ClientDeadline: time.Now().Add(400 * time.Millisecond)})
		done <- out{res, err}
	}()
	var got out
	select {
	case got = <-done:
	case <-time.After(30 * time.Second):
		stuck.Store(false)
		t.Fatal("pick 이 판정 git 기한에서 안 끊기고 매달렸다")
	}
	if got.err != nil {
		t.Fatalf("기한을 넘긴 git 이 선점을 실패시켰다: %v", got.err)
	}
	if el := time.Since(start); el > 10*time.Second {
		t.Errorf("pick 이 %v 걸렸다 - 판정 git 기한(클라이언트 기한의 절반)에서 끊기지 않았다", el)
	}
	var cut bool
	for _, f := range got.res.Derived.Failures {
		if strings.HasPrefix(f.Axis, "uncommitted:") && strings.Contains(f.Detail, errJudgeBudget.Error()) {
			cut = true
		}
	}
	if !cut {
		t.Fatalf("끊긴 미커밋 축을 기한 사유로 고백하지 않았다: %+v", got.res.Derived.Failures)
	}
}

// 기한을 모르면(옛 클라이언트) 판정 자리는 옛 동작 그대로 끝까지 읽는다 - 축에 기한 사유가 안 붙는다.
func TestPickWithoutClientDeadlineReadsFully(t *testing.T) {
	s, _ := newStuckSvc(t)
	repo, wt := newRepoWithWorktree(t, "feat")
	waitBehind(t, s)
	sess := openSession(t, s, "p", repo, wt, "cc-1", "feat").Session
	addItem(t, s, "p", "it", []string{"a.go"}, nil)
	res, err := s.Pick(ctx(), PickInput{Project: "p", SessionID: sess.ID, ItemID: "it"})
	if err != nil {
		t.Fatal(err)
	}
	for _, f := range res.Derived.Failures {
		if strings.Contains(f.Detail, errJudgeBudget.Error()) {
			t.Fatalf("기한이 없는데 기한 사유가 붙었다: %+v", f)
		}
	}
}

func TestJudgeGitBy(t *testing.T) {
	now := time.Unix(1_000_000, 0)
	at := func(d time.Duration) time.Time { return now.Add(d) }
	for _, c := range []struct {
		name string
		dls  []time.Time
		want time.Time
	}{
		{"없음", nil, time.Time{}},
		{"모름(제로값)", []time.Time{{}, {}}, time.Time{}},
		{"클라이언트 5초", []time.Time{{}, at(5 * time.Second)}, at(2500 * time.Millisecond)},
		{"요청 ctx 가 더 짧다", []time.Time{at(time.Second), at(5 * time.Second)}, at(500 * time.Millisecond)},
		{"지난 기한", []time.Time{at(-time.Second)}, at(-500 * time.Millisecond)},
	} {
		if got := judgeGitBy(now, c.dls...); !got.Equal(c.want) {
			t.Errorf("%s: judgeGitBy = %v, 기대 %v", c.name, got, c.want)
		}
	}
}

// 요청 자체가 끊긴 실패 · 기한이 안 걸린 실패는 기한 사유로 감싸지 않는다(사유가 거짓이 된다).
func TestJudgeCutLabelsOnlyBudgetCuts(t *testing.T) {
	other := errors.New("git 실패")
	req := context.Background()
	if err := judgeCut(req, req)(other); err != other {
		t.Errorf("기한 없는 실패를 감쌌다: %v", err)
	}
	g, cancel := context.WithDeadlineCause(req, time.Now().Add(-time.Second), errJudgeBudget)
	defer cancel()
	if err := judgeCut(req, g)(other); !errors.Is(err, errJudgeBudget) || !strings.Contains(err.Error(), other.Error()) {
		t.Errorf("기한에 끊긴 실패를 사유와 원 오류로 감싸지 않았다: %v", err)
	}
	if err := judgeCut(req, g)(nil); err != nil {
		t.Errorf("성공을 실패로 바꿨다: %v", err)
	}
	gone, stop := context.WithCancel(req)
	stop()
	g2, cancel2 := context.WithDeadlineCause(gone, time.Now().Add(-time.Second), errJudgeBudget)
	defer cancel2()
	if err := judgeCut(gone, g2)(other); err != other {
		t.Errorf("요청이 끊긴 실패를 기한 사유로 감쌌다: %v", err)
	}
}
