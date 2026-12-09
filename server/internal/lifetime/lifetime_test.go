package lifetime

import (
	"context"
	"reflect"
	"testing"
	"time"
)

// stuck 은 시험이 멈췄을 때만 쓰는 상한이다(판정은 사건 순서로 한다).
const stuck = 30 * time.Second

// TestCloseCutsAndReaps 는 Close 가 작업의 문맥을 끊고, 작업이 끝난 뒤에야 돌아온다는 것이다. 작업은 문맥이 끊긴 뒤 release 를
// 기다리므로, 놓기 전에 Close 가 돌아오면 작업을 남긴 채 돌아온 것이다. 놓는 때는 예산을 넘겨 slow 가 불린 때다(사건).
func TestCloseCutsAndReaps(t *testing.T) {
	g := New(context.Background())
	cut := make(chan struct{})
	release := make(chan struct{})
	exited := make(chan struct{})
	if !g.Go(context.Background(), "held", func(ctx context.Context) {
		<-ctx.Done()
		close(cut)
		<-release
		close(exited)
	}) {
		t.Fatal("열린 무리가 작업을 거절했다")
	}
	var slowSaw []string
	closed := make(chan struct{})
	go func() {
		g.Close(0, func(r []string) { slowSaw = r; close(release) })
		close(closed)
	}()
	select {
	case <-cut:
	case <-time.After(stuck):
		t.Fatal("Close 가 작업의 문맥을 끊지 않았다")
	}
	select {
	case <-closed:
		select {
		case <-exited:
		default:
			t.Fatal("Close 가 작업이 끝나기 전에 돌아왔다")
		}
	case <-time.After(stuck):
		t.Fatal("Close 가 돌아오지 않았다")
	}
	if !reflect.DeepEqual(slowSaw, []string{"held"}) {
		t.Fatalf("예산을 넘긴 때 남은 작업 = %v ([held])", slowSaw)
	}
	if got := g.Running(); len(got) != 0 {
		t.Fatalf("Close 뒤 도는 작업 = %v", got)
	}
}

// TestGoAfterCloseIsRefused 는 Close 뒤에는 새 작업을 띄우지 않는다는 것이다 - 늦은 등록을 아무도 안 기다린다.
func TestGoAfterCloseIsRefused(t *testing.T) {
	g := New(context.Background())
	g.Close(time.Hour, nil)
	ran := false
	if g.Go(context.Background(), "late", func(context.Context) { ran = true }) {
		t.Fatal("닫힌 무리가 작업을 받았다")
	}
	g.Close(time.Hour, nil) // 두 번 불러도 된다
	if ran {
		t.Fatal("닫힌 무리가 작업을 돌렸다")
	}
}

// TestGoKeepsTheNarrowerContext 는 작업의 문맥이 주어진 문맥이 끝나면 무리와 상관없이 끝난다는 것이다.
func TestGoKeepsTheNarrowerContext(t *testing.T) {
	g := New(context.Background())
	defer g.Close(time.Hour, nil)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	g.Go(ctx, "narrow", func(ctx context.Context) { <-ctx.Done(); close(done) })
	cancel()
	select {
	case <-done:
	case <-time.After(stuck):
		t.Fatal("주어진 문맥이 끝났는데 작업의 문맥이 안 끝났다")
	}
}
