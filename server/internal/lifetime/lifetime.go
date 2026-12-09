// Package lifetime 은 띄운 쪽이 거두는 뒤 작업의 무리다.
//
// 뒤 작업(고루틴)을 맨 go 로 띄우면 띄운 쪽이 돌아온 뒤에도 작업이 로거에 쓰고 원장을 만진다 - 그때는 원장이 닫혔거나 서버 잠금이
// 이미 놓였다. Group 은 세 가지를 한 자리에서 진다: 작업의 문맥은 주어진 문맥 또는 무리의 수명이 끝나면 끝나고, Close 는 새 작업을
// 받지 않은 채 수명을 끊고 남은 작업이 끝나기를 기다리며, 기다림이 예산을 넘으면 아직 도는 작업의 이름을 알린다.
package lifetime

import (
	"context"
	"sort"
	"sync"
	"time"
)

// Group 은 뒤 작업의 무리다. 영값은 쓰지 않는다 - New 로 만든다.
type Group struct {
	life context.Context
	end  context.CancelFunc

	mu      sync.Mutex
	closed  bool
	next    uint64
	running map[uint64]string
	wg      sync.WaitGroup
}

// New 는 parent 가 끝나거나 Close 가 불리면 수명이 끝나는 무리를 낸다.
func New(parent context.Context) *Group {
	life, end := context.WithCancel(parent)
	return &Group{life: life, end: end, running: map[uint64]string{}}
}

// Go 는 run 을 띄운다. run 의 문맥은 ctx 가 끝나거나 무리의 수명이 끝나면 끝난다(ctx 의 값은 그대로 실린다 - 요청에서 떼려면
// context.WithoutCancel(ctx) 를 준다). Close 뒤면 띄우지 않고 거짓이다: 받은 쪽이 결과를 기다리고 있으면 스스로 마무리한다.
//
// ★ recover 를 두지 않는다. 작업 하나가 패닉하면 프로세스가 통째로 죽는다 - 반쯤 선 서버를 살려 둘 까닭이 없고, 살리면 Close 가
// 그 작업을 「끝났다」로 셀 근거도 없다.
// ★ 등록을 잠금 아래에서 닫는다. Close 의 Wait 가 시작된 뒤 늦은 요청이 Add 를 하면 그 작업은 아무도 안 기다린다.
func (g *Group) Go(ctx context.Context, name string, run func(context.Context)) bool {
	g.mu.Lock()
	if g.closed {
		g.mu.Unlock()
		return false
	}
	id := g.next
	g.next++
	g.running[id] = name
	g.wg.Add(1)
	g.mu.Unlock()

	runCtx, cancel := context.WithCancel(ctx)
	unhook := context.AfterFunc(g.life, cancel)
	go func() {
		defer g.wg.Done()
		defer func() {
			g.mu.Lock()
			delete(g.running, id)
			g.mu.Unlock()
		}()
		defer unhook()
		defer cancel()
		run(runCtx)
	}()
	return true
}

// Running 은 아직 도는 작업의 이름이다(정렬).
func (g *Group) Running() []string {
	g.mu.Lock()
	defer g.mu.Unlock()
	out := make([]string, 0, len(g.running))
	for _, n := range g.running {
		out = append(out, n)
	}
	sort.Strings(out)
	return out
}

// Wait 는 지금 도는 작업이 끝나기를 기다린다. 무리를 닫지 않는다(시험이 뒤 작업의 끝을 맞출 때 쓴다).
func (g *Group) Wait() { g.wg.Wait() }

// Close 는 새 작업을 받지 않고 수명을 끊은 뒤 모든 작업이 끝나기를 기다린다. budget 안에 안 끝나면 slow 에 아직 도는 작업의
// 이름을 한 번 넘기고 **계속 기다린다** - 시간을 넘겼다고 거두기를 그만두면 그 뒤의 정리(원장 닫기 · 잠금 놓기)가 작업과 겹친다.
// 여러 번 불러도 된다.
func (g *Group) Close(budget time.Duration, slow func(running []string)) {
	g.mu.Lock()
	g.closed = true
	g.mu.Unlock()
	g.end()

	done := make(chan struct{})
	go func() { g.wg.Wait(); close(done) }()
	t := time.NewTimer(budget)
	defer t.Stop()
	select {
	case <-done:
		return
	case <-t.C:
		// 예산과 같은 순간에 다 끝났으면 알릴 것이 없다.
		if r := g.Running(); slow != nil && len(r) > 0 {
			slow(r)
		}
	}
	<-done
}
