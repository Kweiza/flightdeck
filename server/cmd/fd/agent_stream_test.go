//go:build unix

package main

import (
	"context"
	"errors"
	"math"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/kweiza/flightdeck/internal/auth"
	"github.com/kweiza/flightdeck/internal/judge"
	"github.com/kweiza/flightdeck/internal/model"
	"github.com/kweiza/flightdeck/internal/service"
	"github.com/kweiza/flightdeck/internal/web"
)

// fd agent 의 스트림 · 연결 갈래: 완전한 프레임만 · 커서 · 백오프 입력 · 무바이트 · 시계 뜀 · 응답 갈래 · 옛 서버.

func (r *agentRig) cursorIs(v int64) func() bool {
	return func() bool {
		c := r.state().Cursor
		return c != nil && *c == v
	}
}

// 빈 줄 전에 끊긴 프레임은 반영하지 않는다(커서 불변). CRLF 도 프레임이고, 64 KiB 를 넘는 프레임은 끊고 다시 붙는다.
func TestAgentFrameCut(t *testing.T) {
	r := newAgentRig(t)
	r.f.set(func() {
		r.f.readyFn = func(n int, last string) string {
			if n == 1 {
				return strings.ReplaceAll(readyText(model.DeviceStreamV, 5, 20), "\n", "\r\n")
			}
			cur, _ := strconv.ParseInt(last, 10, 64)
			return readyText(model.DeviceStreamV, cur, 20)
		}
	})
	r.start()
	c1 := r.f.nextConn(t)
	waitFor(t, "CRLF ready 의 id 5 가 커서가 된다", r.cursorIs(5))
	// 빈 줄 없이 끊긴 notify(id 9) - 프레임이 끝나지 않았다.
	c1.write("id: 9\ndata: {\"id\":9,\"kind\":\"notify\",\"project\":\"proj\",\"item\":\"card\",\"ring_by\":\"outside\"}\n")
	c1.close() // 실은 글을 다 쓴 뒤에 닫힌다(가짜 서버) - 덜 끝난 프레임이 닿고 나서 끊긴다
	c2 := r.f.nextConn(t)
	if c2.lastID != "5" {
		t.Fatalf("다시 붙을 때 Last-Event-ID = %q, 5 여야 한다(빈 줄 전에 끊긴 프레임이 커서를 움직였다)", c2.lastID)
	}
	c2.write(notifyText(9, model.RingOutside))
	waitFor(t, "끝난 프레임(id 9)은 커서가 된다", r.cursorIs(9))
	// 64 KiB 를 넘는 프레임 - 끊고 다시 붙되 커서는 그대로다.
	c2.write("id: 12\ndata: \"" + strings.Repeat("x", sseFrameMax+16) + "\"\n\n")
	c3 := r.f.nextConn(t)
	if c3.lastID != "9" {
		t.Fatalf("상한을 넘은 프레임 뒤 Last-Event-ID = %q, 9 여야 한다", c3.lastID)
	}
	if !strings.Contains(r.logs.String(), "64 KiB") {
		t.Fatal("상한을 넘은 프레임의 경고가 없다")
	}
}

// 스트림은 기기 API 의 요청 기한(APITimeout)을 안 쓴다 - ping 이 오는 동안 하나의 연결로 산다. 바이트가 끊기면 무바이트 기한으로 끊는다.
func TestAgentStreamOutlivesPing(t *testing.T) {
	r := newAgentRig(t)
	r.k.APITimeout = 150 * time.Millisecond
	r.noByteWait = 400 * time.Millisecond
	r.start()
	c := r.f.nextConn(t)
	for end := time.Now().Add(900 * time.Millisecond); time.Now().Before(end); {
		c.write(": ping\n\n")
		time.Sleep(50 * time.Millisecond)
	}
	select {
	case <-c.gone:
		t.Fatalf("ping 이 오는데 스트림이 끊겼다(요청 기한 %s 를 스트림이 썼다)", r.k.APITimeout)
	default:
	}
	if n := r.f.nconn.Load(); n != 1 {
		t.Fatalf("스트림 연결이 %d 번 섰다, 하나여야 한다", n)
	}
	select {
	case <-c.gone:
	case <-time.After(agentWait):
		t.Fatal("ping 이 끊긴 뒤 무바이트 기한으로 안 끊었다")
	}
	r.f.nextConn(t)
}

// 커서는 상태 파일에 남아 다음 실행이 Last-Event-ID 로 낸다. bad_last_event_id 면 버리고, 계정이 바뀌면 버린다.
func TestAgentLastEventID(t *testing.T) {
	r := newAgentRig(t)
	r.start()
	c1 := r.f.nextConn(t)
	if c1.hasLast {
		t.Fatalf("첫 실행이 Last-Event-ID %q 를 냈다", c1.lastID)
	}
	c1.write(notifyText(7, model.RingOutside))
	waitFor(t, "커서 7 저장", r.cursorIs(7))
	r.stop()

	r.f.set(func() {
		r.f.streamFn = func(n int, _ *http.Request) *fakeReply {
			if n == 3 {
				return fdErrReply(http.StatusBadRequest, "bad_last_event_id", nil)
			}
			return nil
		}
	})
	r.start()
	c2 := r.f.nextConn(t)
	if c2.lastID != "7" {
		t.Fatalf("다음 실행의 Last-Event-ID = %q, 7 이어야 한다", c2.lastID)
	}
	c2.close() // 셋째는 400 bad_last_event_id
	c4 := r.f.nextConn(t)
	if c4.hasLast {
		t.Fatalf("bad_last_event_id 뒤에도 Last-Event-ID %q 를 냈다 - 커서를 버려야 한다", c4.lastID)
	}
	c4.write(notifyText(11, model.RingOutside))
	waitFor(t, "커서 11 저장", r.cursorIs(11))
	r.stop()

	r.saveConfig("acct-other")
	r.start()
	c5 := r.f.nextConn(t)
	if c5.hasLast {
		t.Fatalf("계정이 바뀌었는데 Last-Event-ID %q 를 냈다", c5.lastID)
	}
}

// 백오프 입력: 첫 ready 전 retry 는 FirstRetry, ready 의 retry 를 따르고, ready 뒤 60초 넘게 산 연결이면 실패 수 n 이 0 으로 돌아간다.
func TestAgentReconnect60(t *testing.T) {
	r := newAgentRig(t)
	r.f.set(func() {
		r.f.streamFn = func(n int, _ *http.Request) *fakeReply {
			if n <= 3 {
				return &fakeReply{status: http.StatusServiceUnavailable, ctype: "text/plain", body: "busy"}
			}
			return nil
		}
		r.f.readyFn = func(n int, last string) string {
			return "retry: 3000\n" + sseText("0", map[string]any{"kind": "ready", "v": 2, "cursor": 0, "ping_s": 20, "retry_ms": 3000})
		}
	})
	r.start()
	c4 := r.f.nextConn(t)
	b := r.backoffsCopy()
	if len(b) != 3 {
		t.Fatalf("503 셋 뒤 백오프 %d 번, 셋이어야 한다: %+v", len(b), b)
	}
	for i, in := range b {
		if in.Fails != i || in.Retry != judge.AgentFirstRetry || in.Lived != 0 || in.RetryAfter != 0 {
			t.Fatalf("백오프 %d 의 입력 = %+v, 실패 수 %d · retry %s(첫 ready 전) · 산 시간 0 이어야 한다", i, in, i, judge.AgentFirstRetry)
		}
	}
	waitFor(t, "ready 반영(PUT)", func() bool { return len(r.f.putsCopy()) >= 1 })
	r.clock.mono.Add(int64(61 * time.Second)) // ready 뒤 61초 산 연결
	c4.close()
	c5 := r.f.nextConn(t)
	b = r.backoffsCopy()
	if len(b) != 4 || b[3].Fails != 0 || b[3].Lived < 61*time.Second || b[3].Retry != 3*time.Second {
		t.Fatalf("오래 산 연결 뒤 백오프 입력 = %+v, 실패 수 0 · 산 시간 ≥ 61초 · retry 3초(ready)여야 한다", b)
	}
	c5.close()
	r.f.nextConn(t)
	b = r.backoffsCopy()
	if len(b) != 5 || b[4].Fails != 1 || b[4].Lived >= time.Minute {
		t.Fatalf("짧게 산 연결 뒤 백오프 입력 = %+v, 실패 수 1 이어야 한다", b)
	}
}

// 무바이트: ready 의 ping_s 로 기한을 정하고(max(45, 2·ping_s + 5)초), 그동안 바이트가 없으면 끊고 다시 붙는다.
func TestAgentNoByte45(t *testing.T) {
	if judge.NoByteTimeout(20) != 45*time.Second || judge.NoByteTimeout(30) != 65*time.Second || judge.NoByteTimeout(0) != 45*time.Second {
		t.Fatalf("무바이트 기한 = %s · %s · %s, 45초 · 65초 · 45초여야 한다", judge.NoByteTimeout(20), judge.NoByteTimeout(30), judge.NoByteTimeout(0))
	}
	r := newAgentRig(t)
	r.noByteWait = 150 * time.Millisecond
	r.start()
	c1 := r.f.nextConn(t)
	t0 := time.Now()
	select {
	case <-c1.gone:
	case <-time.After(agentWait):
		t.Fatal("바이트가 안 오는데 무바이트 기한으로 안 끊었다")
	}
	if d := time.Since(t0); d < 120*time.Millisecond {
		t.Fatalf("무바이트 기한 전(%s)에 끊었다", d)
	}
	r.f.nextConn(t)
	r.mu.Lock()
	got := append([]int64(nil), r.noBytes...)
	r.mu.Unlock()
	seen := false
	for _, p := range got {
		seen = seen || p == 20
	}
	if !seen {
		t.Fatalf("무바이트 기한이 ready 의 ping_s(20)로 안 정해졌다: %v", got)
	}
}

// 시계 뜀(벽 − 단조 > 5초): 손에 든 시도를 버리고(대기 중 connect 취소 · 보고 없음) 백오프 없이 곧 다시 붙어, 차지가 아닌 PUT 뒤 다시 읽는다.
func TestAgentClockJump(t *testing.T) {
	r := newAgentRig(t)
	s := r.sock("a.sock")
	r.register("cc-a", "sess-a", s)
	r.f.setAttempts(testAttempt(1, 100, "sess-a", "cc-a", "card-1"))
	var armed atomic.Bool
	entered, returned := make(chan struct{}, 1), make(chan error, 1)
	r.f.set(func() {
		r.f.putFn = func(n int, _ model.DeviceSessionsPut) *fakeReply {
			if n == 1 {
				armed.Store(true)
			}
			return nil
		}
	})
	r.setDial(blockOnce(&armed, entered, returned))
	r.start()
	r.f.nextConn(t)
	waitChan(t, entered, "울리기 connect 가 막혔다")
	a := testAttempt(1, 100, "sess-a", "cc-a", "card-1")
	a.Lease = 2
	r.f.setAttempts(a)
	nb := len(r.backoffsCopy())
	r.clock.wall.Add(int64(10 * time.Second))
	select {
	case err := <-returned:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("막힌 connect 가 %v 로 끝났다, 취소여야 한다(시계 뜀이 손의 시도를 버린다)", err)
		}
	case <-time.After(agentWait):
		t.Fatal("시계 뜀 뒤 막힌 connect 가 안 끝났다")
	}
	r.f.nextConn(t)
	waitFor(t, "새 임대(2)의 delivered 보고", func() bool {
		it, ok := r.f.reported()[1]
		return ok && it.Lease == 2 && it.Outcome == model.OutcomeDelivered
	})
	if n := len(r.backoffsCopy()); n != nb {
		t.Fatalf("시계 뜀 뒤 백오프가 %d 번 불렸다 - 곧 다시 붙어야 한다", n-nb)
	}
	for _, rep := range r.f.reportsCopy() {
		for _, it := range rep.Body.Attempts {
			if it.Lease == 1 {
				t.Fatalf("버린 임대(1)를 보고했다: %+v", it)
			}
		}
	}
	if got := len(s.lines()); got != 1 {
		t.Fatalf("받은 줄 %d, 하나여야 한다", got)
	}
	puts := r.f.putsCopy()
	if len(puts) < 2 || puts[1].Gen != 1 || puts[1].PrevGen != nil || puts[1].Seq != puts[0].Seq+1 || puts[1].Run != puts[0].Run {
		t.Fatalf("시계 뜀 뒤 PUT = %+v, 지금 gen(1) · seq + 1 · 같은 run 이어야 한다(차지가 아니다)", puts)
	}
}

// blockOnce 는 armed 뒤 첫 connect 하나를 문맥이 끝날 때까지 막는 연결 자리다(그 밖은 실제 유닉스 소켓).
func blockOnce(armed *atomic.Bool, entered chan<- struct{}, returned chan<- error) func(ctx context.Context, path string) (net.Conn, error) {
	return func(ctx context.Context, path string) (net.Conn, error) {
		if armed.CompareAndSwap(true, false) {
			entered <- struct{}{}
			<-ctx.Done()
			returned <- ctx.Err()
			return nil, ctx.Err()
		}
		return dialUnix(ctx, path)
	}
}

func waitChan[T any](t *testing.T, ch <-chan T, what string) T {
	t.Helper()
	select {
	case v := <-ch:
		return v
	case <-time.After(agentWait):
		t.Fatalf("%s - %s 안에 안 됐다", what, agentWait)
	}
	var zero T
	return zero
}

// 401 · 403 사유: 제품 코드(credential_revoked · credential_unknown · notification_forbidden)만 그 서버를 멈추고(설정 · 토큰 파일이 바뀌면
// 다시), account_disabled 는 긴 주기로 다시 묻고, 제품 코드 없는 401 은 한 번 경고하고 백오프한다.
func TestAgent401Reasons(t *testing.T) {
	plain401 := &fakeReply{status: http.StatusUnauthorized, ctype: "text/plain", body: "Unauthorized"}
	cases := []struct {
		name  string
		code  string
		reply *fakeReply
		want  string // stop · disabled · warn
	}{
		{"revoked", auth.CodeCredentialRevoked, fdErrReply(http.StatusUnauthorized, auth.CodeCredentialRevoked, nil), "stop"},
		{"unknown", auth.CodeCredentialUnknown, fdErrReply(http.StatusUnauthorized, auth.CodeCredentialUnknown, nil), "stop"},
		{"forbidden", service.CodeNotificationForbidden, fdErrReply(http.StatusForbidden, service.CodeNotificationForbidden, nil), "stop"},
		{"disabled", auth.CodeAccountDisabled, fdErrReply(http.StatusUnauthorized, auth.CodeAccountDisabled, nil), "disabled"},
		{"no_code", "", plain401, "warn"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			r := newAgentRig(t)
			r.k.Disabled = 400 * time.Millisecond
			r.f.set(func() {
				r.f.streamFn = func(int, *http.Request) *fakeReply { return tc.reply }
			})
			r.start()
			waitFor(t, "첫 스트림 요청", func() bool { return r.f.nconn.Load() >= 1 })
			t0 := time.Now()
			switch tc.want {
			case "stop":
				waitFor(t, "멈춤 표시", func() bool { return r.state().Live.Stopped != "" })
				hold(t, 300*time.Millisecond, "멈춘 서버는 다시 붙지 않는다", func() bool { return r.f.nconn.Load() == 1 })
				if st := r.state().Live.Stopped; !strings.Contains(st, tc.code) {
					t.Fatalf("멈춘 까닭 %q 에 코드가 없다", st)
				}
				if puts := r.f.putsCopy(); len(puts) != 0 {
					t.Fatalf("멈춘 서버에 PUT %d 번", len(puts))
				}
				r.saveConfig(agentTestAccount) // 토큰 파일이 바뀌면 다시 띄운다
				waitFor(t, "토큰 파일이 바뀐 뒤 다시 붙기", func() bool { return r.f.nconn.Load() >= 2 })
			case "disabled":
				waitFor(t, "다시 묻기", func() bool { return r.f.nconn.Load() >= 2 })
				if d := time.Since(t0); d < 350*time.Millisecond {
					t.Fatalf("계정 꺼짐 뒤 %s 만에 다시 물었다 - 꺼짐 주기(%s)를 기다려야 한다", d, r.k.Disabled)
				}
				if st := r.state(); st.Live.Stopped != "" || !strings.Contains(st.Live.Warn, "꺼져") {
					t.Fatalf("계정 꺼짐의 상태 = %+v, 멈춤 없이 경고여야 한다", st.Live)
				}
				if b := r.backoffsCopy(); len(b) != 0 {
					t.Fatalf("계정 꺼짐이 백오프를 탔다: %+v", b)
				}
			case "warn":
				waitFor(t, "백오프 뒤 다시 붙기", func() bool { return r.f.nconn.Load() >= 3 })
				if st := r.state(); st.Live.Stopped != "" || !strings.Contains(st.Live.Warn, "제품 코드 없이") {
					t.Fatalf("코드 없는 401 의 상태 = %+v, 멈춤 없이 경고여야 한다", st.Live)
				}
				if b := r.backoffsCopy(); len(b) < 2 {
					t.Fatalf("코드 없는 401 이 백오프를 안 탔다: %+v", b)
				}
			}
		})
	}
}

// 서버가 연 스트림을 닫는 작별(`: bye <사유>` + EOF)은 사유와 무관하게 한 길이다: 같은 토큰 · 같은 커서로 백오프(ready 의 retry 2초 + 지터
// 1초 안) 뒤 다시 붙고, 다시 붙은 ready 가 미확인 맞추기와 세션 목록 PUT 을 다시 깨운다. 멈추지 않고, status 경고 칸을 안 바꾸고, 사유는 로그
// 한 줄뿐이다.
//   - reauth: 역할 바꾸기 · 재인가. REST 가 정상이라 다시 붙은 뒤 PUT 은 차지가 아니다(지금 gen · seq + 1).
//   - unheard: 서버가 그 기기를 240초 넘게 못 들어 끊었다 - 여기서는 작별 앞의 REST 가 인증 입구 앞에서 429 로 돌아오던 살아 있는 기기(알려진
//     오탐)이고, 다시 붙은 뒤에는 REST 가 풀린다.
//
// 잠그는 것: agent 를 안 바꾸는 근거(unheard 도 reauth 와 같은 비용)와 「경고 없음」 - 작별 하나로는 REST 장애 · 잠자기 · 훑기 지연을 못 가르므로
// 경고를 지금 안 낸다. 작별과 다음 ready 사이에도, REST 가 받아들여진 끝 상태에도 경고 칸이 비어 있다(늘 429 면 그 거절 경고가 끝 상태를 덮어
// 다음 ready 뒤에 세운 경고를 못 본다). 다시 붙은 뒤의 수는 다시 붙기 앞에서 는 것으로 잰다(429 를 다루는 길과 묶지 않는다). unheard 경고를
// 넣는 날 이 표의 기대를 바꾼다.
func TestAgentByeReconnect(t *testing.T) {
	for _, tc := range []struct {
		reason      string
		restRefused bool // 참이면 작별 앞의 미확인 맞추기 · 세션 목록 PUT 이 429(인증 앞 속도 제한) - 다시 붙은 뒤에는 풀린다
	}{{"reauth", false}, {"unheard", true}} {
		t.Run(tc.reason, func(t *testing.T) {
			r := newAgentRig(t)
			r.k.Rescan = time.Hour // 세션 목록 PUT 은 ready 가 깨울 때만 - 다시 붙은 뒤의 PUT 이 그 ready 의 것이다
			// 다시 붙기(둘째 스트림 요청)를 잡아 두는 자리 - 작별을 처리하고 다음 ready 가 경고 칸을 비우기 전의 상태를 읽는다.
			entered, gate := make(chan struct{}, 1), make(chan struct{})
			var once sync.Once
			open := func() { once.Do(func() { close(gate) }) }
			t.Cleanup(open)
			r.f.set(func() {
				r.f.streamFn = func(n int, _ *http.Request) *fakeReply {
					if n == 2 {
						entered <- struct{}{}
						<-gate
					}
					return nil
				}
				if tc.restRefused { // 첫 차례(작별 앞 - ready 하나가 깨운 하나씩)만 거절한다
					r.f.putFn = func(n int, _ model.DeviceSessionsPut) *fakeReply {
						if n == 1 {
							return fdErrReply(http.StatusTooManyRequests, "rate_limited", nil)
						}
						return nil
					}
					var gets atomic.Int32
					r.f.unackedFn = func(url.Values) *fakeReply {
						if gets.Add(1) == 1 {
							return fdErrReply(http.StatusTooManyRequests, "rate_limited", nil)
						}
						return nil
					}
				}
			})
			r.start()
			c1 := r.f.nextConn(t)
			wantWarn := ""
			if tc.restRefused {
				wantWarn = putRefusedWarn(http.StatusTooManyRequests) // 작별 앞에 이미 있던 경고 - 작별이 이것을 바꾸지 않는다
			}
			waitFor(t, "첫 PUT · 미확인 맞추기 · 붙음 기록", func() bool {
				st := r.state().Live
				return len(r.f.putsCopy()) == 1 && r.f.unackedCount() == 1 && st.Connected && st.Warn == wantWarn
			})
			c1.write(notifyText(7, model.RingOutside))
			waitFor(t, "커서 7", r.cursorIs(7))
			c1.write(": ping\n\n")
			c1.write(": ping\n\n")
			c1.write(": bye " + tc.reason + "\n\n")
			c1.close() // 실은 글(작별까지)을 다 쓴 뒤에 닫힌다(가짜 서버)

			waitChan(t, entered, "다시 붙기")
			// 작별은 EOF 앞에 읽혀 다시 붙기 전에 로그에 닿았다.
			if !strings.Contains(r.logs.String(), "reason="+tc.reason) {
				t.Fatalf("다시 붙기 전에 작별 사유 %q 가 로그에 없다", tc.reason)
			}
			waitFor(t, "끊김 기록", func() bool { return !r.state().Live.Connected })
			if st := r.state().Live; st.Stopped != "" || st.Warn != wantWarn {
				t.Fatalf("작별 뒤 상태 = 멈춤 %q 경고 %q - 멈춤 없이 경고 칸 %q 그대로여야 한다", st.Stopped, st.Warn, wantWarn)
			}
			puts0, gets0 := len(r.f.putsCopy()), r.f.unackedCount() // 다시 붙기 앞의 수 - 뒤는 이것에서 는 것으로 잰다
			open()
			c2 := r.f.nextConn(t)
			if c2.auth != c1.auth || c2.auth != "Bearer "+agentTestToken || c2.lastID != "7" {
				t.Fatalf("다시 붙기 = 토큰 %t · Last-Event-ID %q - 같은 기기 토큰 · 커서 7 이어야 한다", c2.auth == c1.auth, c2.lastID)
			}
			b := r.backoffsCopy()
			if len(b) != 1 || b[0].Retry != 2*time.Second || b[0].Fails != 0 || b[0].RetryAfter != 0 {
				t.Fatalf("백오프 입력 = %+v, ready 의 retry 2초 · 실패 수 0 · Retry-After 없음 하나여야 한다", b)
			}
			if lo, hi := judge.Backoff(b[0], 0), judge.Backoff(b[0], math.Nextafter(1, 0)); lo != 2*time.Second || hi >= 3*time.Second {
				t.Fatalf("백오프 %v ~ %v - 2초 이상 3초 미만이어야 한다", lo, hi)
			}
			waitFor(t, "다시 붙은 ready 뒤 미확인 맞추기 · PUT", func() bool {
				return len(r.f.putsCopy()) > puts0 && r.f.unackedCount() > gets0
			})
			puts := r.f.putsCopy()
			if prev, next := puts[puts0-1], puts[puts0]; next.Seq != prev.Seq+1 || next.Run != prev.Run {
				t.Fatalf("PUT = %+v, 다시 붙은 뒤의 첫 PUT 은 앞 것의 seq + 1 · 같은 run 이어야 한다(같은 실행의 다음 목록)", puts)
			} else if !tc.restRefused && (prev.Gen != 0 || next.Gen != 1 || next.PrevGen != nil) {
				t.Fatalf("PUT = %+v, 앞 것만 차지(gen 0)이고 다시 붙은 뒤의 것은 gen 1 이어야 한다", puts)
			}
			// 끝 상태: 다시 붙은 뒤 REST 가 받아들여지면 경고 칸이 빈다 - 작별이 다음 ready 뒤에 경고를 세우지 않는다.
			waitFor(t, "다시 붙은 뒤 경고 칸 비움", func() bool { st := r.state().Live; return st.Connected && st.Warn == "" })
			if st := r.state().Live; st.Stopped != "" {
				t.Fatalf("%s 작별에 멈췄다: %q", tc.reason, st.Stopped)
			}
		})
	}
}

// 옛 서버: 정상 제품 /healthz 에 device_stream_v 가 없고 스트림 경로가 실제 제품 404(평문 fallback · JSON no_route)일 때만 「스트림 없음」
// (PUT 없이 미확인 맞추기만 긴 주기). 제품 꼴 아닌 404 는 device_stream_v 가 있으면 경로 경고 + 백오프, 판별 불가면 백오프.
func TestAgentOldServer(t *testing.T) {
	// 제품 평문 404 의 고정 글은 실제 화면 처리기가 내는 본문 그대로다.
	rec := httptest.NewRecorder()
	web.New(nil).ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/v1/stream", nil))
	if rec.Code != http.StatusNotFound || rec.Body.String() != judge.WebNotFoundText ||
		!strings.HasPrefix(rec.Header().Get("Content-Type"), "text/plain") {
		t.Fatalf("화면 fallback 404 = %d %q %q, judge.WebNotFoundText 와 같아야 한다", rec.Code, rec.Header().Get("Content-Type"), rec.Body.String())
	}
	plain := &fakeReply{status: http.StatusNotFound, ctype: rec.Header().Get("Content-Type"), body: rec.Body.String()}
	oldHealthz := jsonReply(http.StatusOK, map[string]any{"status": "ok", "api_version": "1"})
	newHealthz := jsonReply(http.StatusOK, map[string]any{"status": "ok", "api_version": "1", "device_stream_v": 2})
	cases := []struct {
		name    string
		stream  *fakeReply
		healthz *fakeReply
		want    string // no_stream · path · backoff
	}{
		{"plain404", plain, oldHealthz, "no_stream"},
		{"no_route", fdErrReply(http.StatusNotFound, judge.NoRouteCode, nil), oldHealthz, "no_stream"},
		{"proxy404", &fakeReply{status: http.StatusNotFound, ctype: "text/html", body: "<html>404 Not Found</html>"}, newHealthz, "path"},
		{"undeterminable", plain, &fakeReply{status: http.StatusBadGateway, ctype: "text/html", body: "<html>bad gateway</html>"}, "backoff"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			r := newAgentRig(t)
			r.k.Reconcile = 200 * time.Millisecond
			r.f.set(func() {
				r.f.streamFn = func(int, *http.Request) *fakeReply { return tc.stream }
				r.f.healthzFn = func() *fakeReply { return tc.healthz }
			})
			r.start()
			switch tc.want {
			case "no_stream":
				waitFor(t, "스트림 없음 경고", func() bool { return strings.Contains(r.state().Live.Warn, "스트림이 없다") })
				waitFor(t, "미확인 맞추기 둘", func() bool { return r.f.unackedCount() >= 2 })
				if b := r.backoffsCopy(); len(b) != 0 {
					t.Fatalf("옛 서버가 백오프를 탔다(긴 주기여야 한다): %+v", b)
				}
				if n := r.f.nconn.Load(); n > 6 {
					t.Fatalf("옛 서버에 스트림을 %d 번 물었다 - 긴 주기여야 한다", n)
				}
			case "path":
				waitFor(t, "경로 경고", func() bool { return strings.Contains(r.state().Live.Warn, "프록시") })
				waitFor(t, "백오프 뒤 다시", func() bool { return r.f.nconn.Load() >= 3 })
				if b := r.backoffsCopy(); len(b) < 2 {
					t.Fatalf("경로 경고가 백오프를 안 탔다: %+v", b)
				}
			case "backoff":
				waitFor(t, "백오프 뒤 다시", func() bool { return r.f.nconn.Load() >= 3 })
				if w := r.state().Live.Warn; strings.Contains(w, "스트림이 없다") || strings.Contains(w, "프록시") {
					t.Fatalf("판별 불가인데 경고 %q - 백오프만이어야 한다", w)
				}
				if b := r.backoffsCopy(); len(b) < 2 {
					t.Fatalf("판별 불가가 백오프를 안 탔다: %+v", b)
				}
			}
			if puts := r.f.putsCopy(); len(puts) != 0 {
				t.Fatalf("스트림이 안 섰는데 PUT %d 번", len(puts))
			}
		})
	}
}

// 429 · 503 의 Retry-After 는 백오프 입력의 서버 지시가 된다(없으면 그냥 백오프).
func TestAgentRetryAfter(t *testing.T) {
	if d := judge.Backoff(judge.BackoffIn{Retry: 2 * time.Second, RetryAfter: 90 * time.Second}, 0.5); d < 90*time.Second {
		t.Fatalf("Retry-After 90초인데 지연 %s - 60초 넘어도 서버 지시가 이긴다", d)
	}
	r := newAgentRig(t)
	ra := func(status int, v string) *fakeReply {
		rep := &fakeReply{status: status, ctype: "text/plain", body: "busy"}
		if v != "" {
			rep.hdr = http.Header{"Retry-After": {v}}
		}
		return rep
	}
	r.f.set(func() {
		r.f.streamFn = func(n int, _ *http.Request) *fakeReply {
			switch n {
			case 1:
				return ra(http.StatusServiceUnavailable, "7")
			case 2:
				return ra(http.StatusTooManyRequests, "3")
			case 3:
				return ra(http.StatusServiceUnavailable, "")
			}
			return nil
		}
	})
	r.start()
	r.f.nextConn(t)
	b := r.backoffsCopy()
	if len(b) != 3 || b[0].RetryAfter != 7*time.Second || b[1].RetryAfter != 3*time.Second || b[2].RetryAfter != 0 {
		t.Fatalf("백오프 입력 = %+v, Retry-After 7초 · 3초 · 없음이어야 한다", b)
	}
}
