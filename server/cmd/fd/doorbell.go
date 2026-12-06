package main

import (
	"context"
	"errors"
	"net"
	"os"
	"sync"
	"syscall"
	"time"

	"github.com/kweiza/flightdeck/internal/model"
)

// 초인종의 부작용 - 받는 세션 소켓에 한 줄 쓰기(ringLine)와 쓰지 않는 connect 로 소켓 살아 있음 재기(probeSockets). 글은
// judge/doorbell_text.go 가 짓는다.

// 울리기 결과 넷. untried 는 보고하지 않는다(서버가 기한 · 철회로 다시 고른다).
const (
	ringFailed    = model.OutcomeFailed    // 한 바이트도 안 갔다(연결이 안 섰다)
	ringDelivered = model.OutcomeDelivered // 줄 전부를 소켓에 썼다(받는 쪽이 읽었는지는 모른다 - 수신 확인이 아니다)
	ringUnknown   = model.OutcomeUnknown   // 연결 뒤 쓰다 끊겼다(일부 또는 전부 갔을 수 있다)
	ringUntried   = "untried"              // 쓰기 직전에 기한 · 취소 - 연결은 섰을 수 있지만 한 바이트도 안 썼다
)

// ringStepCap 은 connect · write 하나에 거는 기한의 상한이다(남은 몫이 더 짧으면 그것).
const ringStepCap = 2 * time.Second

// ringDialer 는 유닉스 소켓에 잇는 자리다(시험이 막히는 연결을 끼운다).
type ringDialer func(ctx context.Context, path string) (net.Conn, error)

func dialUnix(ctx context.Context, path string) (net.Conn, error) {
	var d net.Dialer
	return d.DialContext(ctx, "unix", path)
}

// stepWait 는 블로킹 연산 하나에 걸 기한이다 - 전체 기한 deadline 의 남은 몫과 ringStepCap 가운데 짧은 것. 0 이하면 남은 몫이 없다.
func stepWait(deadline, now time.Time) time.Duration {
	left := deadline.Sub(now)
	if left > ringStepCap {
		return ringStepCap
	}
	return left
}

// ringCheck 는 연결한 뒤 · 쓰기 직전에 부르는 대조다. 빈 result 면 쓴다. 아니면 쓰지 않고 그 결과(failed 와 까닭 · untried)로 끝낸다.
type ringCheck func() (result, why string)

// ringLine 은 소켓 path 에 줄 하나를 쓴다. connect · write 마다 남은 몫(2초 상한)으로 기한을 다시 걸고, ctx 취소(연결 세대 바뀜 ·
// 밀려남)를 따른다 - 대기 중 connect 는 곧 끝나고(untried), 쓰는 중이면 연결을 닫아 끊는다(unknown). check 가 있으면 연결한 뒤 쓰기 직전에
// 부른다(받는 곳 등록의 주인이 그 사이 바뀌었으면 한 바이트도 안 쓴다).
func ringLine(ctx context.Context, dial ringDialer, path string, line []byte, deadline time.Time, check ringCheck) (result, why string) {
	wait := stepWait(deadline, time.Now())
	if ctx.Err() != nil || wait <= 0 {
		return ringUntried, ""
	}
	cctx, cancel := context.WithTimeout(ctx, wait)
	conn, err := dial(cctx, path)
	cancel()
	if err != nil {
		if ctx.Err() != nil {
			return ringUntried, ""
		}
		return ringFailed, dialWhy(err)
	}
	defer conn.Close()
	if check != nil {
		if res, why := check(); res != "" {
			return res, why
		}
	}
	wait = stepWait(deadline, time.Now()) // connect · 대조가 쓴 만큼 줄어든 남은 몫
	if ctx.Err() != nil || wait <= 0 {
		return ringUntried, ""
	}
	_ = conn.SetWriteDeadline(time.Now().Add(wait))
	stop := context.AfterFunc(ctx, func() { conn.Close() }) // 쓰는 중 취소면 연결을 닫아 끊는다
	defer stop()
	if _, err := conn.Write(line); err != nil {
		var ne net.Error
		if errors.As(err, &ne) && ne.Timeout() && ctx.Err() == nil {
			return ringUnknown, model.WhyWriteTimeout
		}
		return ringUnknown, model.WhyWriteBroken
	}
	if uc, ok := conn.(*net.UnixConn); ok {
		_ = uc.CloseWrite() // 줄은 이미 갔다 - 실패해도 결과를 안 바꾼다
	}
	return ringDelivered, ""
}

// dialWhy 는 연결 실패의 까닭(failed 의 why 허용 목록 안)이다.
func dialWhy(err error) string {
	var ne net.Error
	switch {
	case errors.Is(err, os.ErrNotExist), errors.Is(err, syscall.ENOENT):
		return model.WhyDeadNoSocket
	case errors.Is(err, context.DeadlineExceeded), errors.As(err, &ne) && ne.Timeout():
		return model.WhyTimeout
	}
	return model.WhyDeadRefused
}

// 소켓 재기 결과.
const (
	probeAlive   = "alive"   // 쓰지 않는 connect 가 섰다 - 실제 관측
	probeDead    = "dead"    // 확정 죽음(없음 · 소켓 아님 · 객체 바뀜 · 거절)
	probeUnknown = "unknown" // 기한 · 그 밖 - 모른다(못 잰 것과 같다)
)

// 소켓 재기의 한도.
const (
	probeConnectWait = time.Second     // connect 하나의 기한
	probeParallel    = 8               // 동시 connect
	probeBudget      = 3 * time.Second // 한 훑기 전체의 예산 - 넘으면 못 잰 것(모름)
)

// probeTarget 은 재기 하나다: 소켓 경로와 등록이 적은 소켓 객체.
type probeTarget struct {
	Socket string
	SockID *sockID
}

// probeSocket 은 소켓 하나를 잰다. Lstat 으로 소켓 아님 · 없음 · 객체 바뀜이면 connect 없이 확정 죽음, 같으면 기한 있는 connect 뒤 쓰지
// 않고 닫는다 - 성공이면 실제 관측, 거절 · ENOENT 면 확정 죽음, 기한 · 그 밖은 모름.
func probeSocket(ctx context.Context, dial ringDialer, t probeTarget, wait time.Duration) string {
	id, ok := sockIDAt(t.Socket)
	if !ok || t.SockID == nil || id != *t.SockID {
		return probeDead
	}
	cctx, cancel := context.WithTimeout(ctx, wait)
	defer cancel()
	conn, err := dial(cctx, t.Socket)
	if err != nil {
		if w := dialWhy(err); w == model.WhyDeadNoSocket || (w == model.WhyDeadRefused && errors.Is(err, syscall.ECONNREFUSED)) {
			return probeDead
		}
		return probeUnknown
	}
	conn.Close()
	return probeAlive
}

// probeSockets 는 재기 여럿을 동시 probeParallel 로, 전체 budget 안에서 잰다. 예산 안에 못 잰 것은 모름이다. 결과는 targets 와 같은 자리다.
func probeSockets(ctx context.Context, dial ringDialer, targets []probeTarget, budget time.Duration) []string {
	out := make([]string, len(targets))
	for i := range out {
		out[i] = probeUnknown
	}
	bctx, cancel := context.WithTimeout(ctx, budget)
	defer cancel()
	var mu sync.Mutex
	var wg sync.WaitGroup
	sem := make(chan struct{}, probeParallel)
	for i, t := range targets {
		select {
		case sem <- struct{}{}:
		case <-bctx.Done():
			wg.Wait()
			return out
		}
		wg.Add(1)
		go func(i int, t probeTarget) {
			defer wg.Done()
			defer func() { <-sem }()
			r := probeSocket(bctx, dial, t, probeConnectWait)
			if bctx.Err() != nil && r != probeAlive && r != probeDead {
				return
			}
			mu.Lock()
			out[i] = r
			mu.Unlock()
		}(i, t)
	}
	wg.Wait()
	return out
}
