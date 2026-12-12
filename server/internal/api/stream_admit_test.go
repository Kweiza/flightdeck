package api

import (
	"bufio"
	"context"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/kweiza/flightdeck/internal/auth"
	"github.com/kweiza/flightdeck/internal/store"
)

// 기기 스트림의 입장 · 인가 관문 · 끝 보류 시험: 데이터 프레임마다의 재인가 만기(초기 재생과 실시간이 같은 관문), 자격증명 쓰기의 COMMIT
// 왕복 동안 새 프레임 · 승격 멈춤, 본문 실은 요청 거절, 입장 재판정이 스트림 DB 예산 안 · 끝에 묶인 문맥, 드레인 뒤 입장 거절, 역할 세대,
// 쪽 읽기 한 번 실패의 재시도, 전송 지표 · 쓰기 기한 풀기.

// slowFrames 는 허브의 프레임 끼움(gap)을 켜고 끄는 손잡이다: 켜면 프레임 하나를 쓰기 전에 d 만큼 늦춘다(느린 소비자).
func slowFrames(on *atomic.Bool, d time.Duration) func(*env) {
	return func(e *env) {
		e.srv.hub.gap = func() {
			if on.Load() {
				time.Sleep(d)
			}
		}
	}
}

func dataFrames(rest []devFrame, after time.Time) []devFrame {
	var out []devFrame
	for _, fr := range rest {
		if fr.comment == "" && fr.at.After(after) {
			out = append(out, fr)
		}
	}
	return out
}

// 초기 재생도 실시간 notify 와 같은 재인가 관문을 지난다: 신호를 잃은 철회 뒤 느린 재생이 재인가 주기를 넘기면 다음 프레임 앞에서 다시 재고
// 철회를 찾는다 - 마지막 성공 인가 뒤 데이터는 주기 + 프레임 하나 안에서 끝난다. 재인가가 한 번 원장을 못 읽으면 재생을 그 자리에서 미루고
// 다음 박자에 이어 낸다(빠짐 · 겹침 없이 번호 오름).
func TestDeviceStreamReplayPassesTheReauthGate(t *testing.T) {
	tap := &signalTap{}
	g := &stepGate{}
	beat := 400 * time.Millisecond
	gap := 20 * time.Millisecond
	var slow atomic.Bool
	f := newStreamFixture(t, func(o *Options) { o.Heartbeat = beat; o.Authenticator = g }, func(e *env) {
		g.inner = auth.NewGate(auth.ModeTransition, sharedToken, e.st, nil)
		e.srv.dropSignal = tap.intercept
		slowFrames(&slow, gap)(e)
	})
	f.ring(t, f.admin, "bulk")
	f.plant("kim", "bulk", 60) // 60 × 20ms - 재인가 주기를 넉넉히 넘는 재생

	var authAt atomic.Int64
	admission := nthOf(f.kim, 2)
	g.set(func(req auth.Request) {
		if req.Authorization == "Bearer "+f.kim {
			authAt.Store(time.Now().UnixNano())
		}
		if admission(req) {
			time.Sleep(250 * time.Millisecond) // 느린 판정 - 마지막 성공 인가는 판정을 **시작한** 때다(끝난 때로 적으면 상한이 이만큼 밀린다)
		}
	}, nil)
	tap.set(func(sig store.CommitSignal) bool { return len(sig.Ends) > 0 })
	slow.Store(true)
	d, _ := f.open(t, f.kim, "Last-Event-ID", "0")
	lastAuth := time.Unix(0, authAt.Load()) // 입장 재판정을 시작한 때(그 뒤 성공 인가는 없다)
	f.revoke(t, "m-kim")
	rest, _ := d.end(t, "느린 재생 중 신호 잃은 철회", 5*time.Second)
	if byeOf(rest) != store.EndRevoked {
		t.Fatalf("작별 = %q", byeOf(rest))
	}
	limit := lastAuth.Add(beat + gap + 150*time.Millisecond)
	if late := dataFrames(rest, limit); len(late) > 0 {
		t.Fatalf("마지막 성공 인가 뒤 %v 에 데이터가 나갔다(상한 %v, 늦은 프레임 %d)", late[0].at.Sub(lastAuth), limit.Sub(lastAuth), len(late))
	}
	tap.set(nil)

	// 재생 중 재인가 한 번 실패(원장 장애) - 미뤘다가 다음 박자에 이어 낸다.
	third := nthOf(f.kim2, 3) // 미들웨어 · 입장 재판정 다음의 첫 만기 재인가
	calls := &authCount{}
	g.set(calls.see, func(req auth.Request, dd auth.Decision) auth.Decision {
		if third(req) {
			return auth.Decision{Unavailable: true, Reason: "시험이 꾸민 원장 장애"}
		}
		return dd
	})
	d2, _ := f.open(t, f.kim2, "Last-Event-ID", "0")
	var got []int64
	for range 60 {
		fr := d2.next(t, "미룬 재생", 5*time.Second)
		id, _ := strconv.ParseInt(fr.id, 10, 64)
		if fr.kind() != "notify" {
			t.Fatalf("재생 프레임 %q", fr.raw)
		}
		got = append(got, id)
	}
	if !slices.IsSorted(got) || len(slices.Compact(slices.Clone(got))) != 60 {
		t.Fatalf("미룬 재생이 번호 오름 · 중복 없음이 아니다: %v", got)
	}
	if n := calls.of(f.kim2); n < 4 {
		t.Fatalf("kim2 판정 %d 번 - 만기 재인가 실패 뒤 박자 재인가로 이어야 4 이상(시험 장치)", n)
	}
	d2.quiet(t, "재생 뒤", 3*beat)
}

// 재생 첫 프레임 앞의 재인가가 원장을 못 읽으면 재생 전체를 미루고 다음 박자에 커서 L 부터 다시 읽는다 - 아직 한 프레임도 안 냈을 때
// 커서가 머리 H 로 앞서 있으면 미룬 재생이 통째로 빠진다.
func TestDeviceStreamReplayDeferredBeforeFirstFrame(t *testing.T) {
	g := &stepGate{}
	beat := 300 * time.Millisecond
	f := newStreamFixture(t, func(o *Options) { o.Heartbeat = beat; o.Authenticator = g }, func(e *env) {
		g.inner = auth.NewGate(auth.ModeTransition, sharedToken, e.st, nil)
	})
	f.ring(t, f.admin, "bulk")
	f.plant("kim", "bulk", 30)
	admission, firstFrame := nthOf(f.kim, 2), nthOf(f.kim, 3)
	g.set(func(req auth.Request) {
		if admission(req) {
			time.Sleep(beat + 100*time.Millisecond) // 입장 재판정이 느려 첫 재생 프레임 앞에서 이미 낡았다
		}
	}, func(req auth.Request, d auth.Decision) auth.Decision {
		if firstFrame(req) {
			return auth.Decision{Unavailable: true, Reason: "시험이 꾸민 원장 장애"}
		}
		return d
	})
	d, _ := f.open(t, f.kim, "Last-Event-ID", "0")
	var got []int64
	for range 30 {
		fr := d.next(t, "미룬 재생", 3*time.Second)
		if fr.kind() != "notify" {
			t.Fatalf("재생 프레임 %q", fr.raw)
		}
		id, _ := strconv.ParseInt(fr.id, 10, 64)
		got = append(got, id)
	}
	if !slices.IsSorted(got) || len(slices.Compact(slices.Clone(got))) != 30 {
		t.Fatalf("미룬 재생이 번호 오름 · 중복 없음이 아니다: %v", got)
	}
	d.quiet(t, "재생 뒤", 2*beat)
}

// 실시간 notify 의 만기 검사: 박자 재인가가 한 번 원장을 못 읽어 인가가 낡은 동안 깨움이 오면, notify 는 다음 성공 재인가 **뒤**에야 나간다.
func TestDeviceStreamLiveNotifyPassesTheReauthGate(t *testing.T) {
	g := &stepGate{}
	f := newStreamFixture(t, func(o *Options) { o.Heartbeat = time.Second; o.Authenticator = g }, func(e *env) {
		g.inner = auth.NewGate(auth.ModeTransition, sharedToken, e.st, nil)
	})
	d, _ := f.open(t, f.kim)
	failed, release := make(chan struct{}), make(chan struct{})
	var state atomic.Int32 // 1: 다음 kim 판정을 원장 장애로, 2: 그다음 판정을 release 까지 붙든다, 0: 지남
	state.Store(1)
	g.set(func(req auth.Request) {
		if req.Authorization == "Bearer "+f.kim && state.CompareAndSwap(2, 0) {
			<-release
		}
	}, func(req auth.Request, dd auth.Decision) auth.Decision {
		if req.Authorization == "Bearer "+f.kim && state.CompareAndSwap(1, 2) {
			close(failed)
			return auth.Decision{Unavailable: true, Reason: "시험이 꾸민 원장 장애"}
		}
		return dd
	})
	recv(t, "박자 재인가 실패", failed, 3*time.Second)
	n := f.ring(t, f.kim2, "stale")
	d.quiet(t, "인가가 낡은 동안", 300*time.Millisecond)
	close(release)
	if fr := d.next(t, "재인가 성공 뒤", 2*time.Second); fr.id != strconv.FormatInt(n, 10) {
		t.Fatalf("재인가 뒤 프레임 %q (기대 %d)", fr.raw, n)
	}
}

// 끝 보류: 자격증명 쓰기의 COMMIT 왕복(지연 제약 트리거로 1.5초)이 늦어도 COMMIT 직전 표지 뒤에는 그 기기의 새 프레임이 안 나가고(진행 중 하나만),
// 그사이 붙는 같은 토큰은 승격을 기다렸다가 커밋 뒤 게이트로 돌아가 401 이다(200 뒤 빈 응답이 아니다). 처리기는 커밋 뒤 곧 나간다 - 박자가
// 한 시간이라 끝 표시 말고 처리기를 깨울 것이 없으니 천장(streamWait) 안에 나간 것으로 잰다(걸린 시간의 위 문턱은 부하에서 늦음만으로 졌다).
func TestDeviceStreamHoldsFramesDuringCommit(t *testing.T) {
	var slow atomic.Bool
	f := newStreamFixture(t, nil, slowFrames(&slow, 20*time.Millisecond))
	for _, q := range []string{
		`CREATE FUNCTION fd_test_slow_commit() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN PERFORM pg_sleep(1.5); RETURN NULL; END $$`,
		`CREATE CONSTRAINT TRIGGER fd_test_slow_commit AFTER UPDATE ON machine DEFERRABLE INITIALLY DEFERRED FOR EACH ROW
			WHEN (OLD.revoked_at IS NULL AND NEW.revoked_at IS NOT NULL) EXECUTE FUNCTION fd_test_slow_commit()`,
	} {
		f.e.rawExec(q)
	}
	f.ring(t, f.admin, "bulk")
	f.plant("kim", "bulk", 150)
	marks := f.prepareMarks()
	slow.Store(true)
	kim, _ := f.open(t, f.kim, "Last-Event-ID", "0")
	kim.next(t, "재생 시작", time.Second)
	f.drainExits()
	done := make(chan error, 1)
	var tCommit atomic.Int64
	go func() {
		_, err := f.e.st.RevokeMachine(context.Background(), "m-kim", auth.Principal{}, func(auth.Principal, string) error { return nil },
			store.At(time.Now().UTC()))
		tCommit.Store(time.Now().UnixNano())
		done <- err
	}()
	t0 := recv(t, "COMMIT 직전 표지", marks, 3*time.Second)
	_, code, body := f.dial(t, f.ts.URL, "/api/v1/stream", "Authorization", "Bearer "+f.kim)
	if code != http.StatusUnauthorized || !strings.Contains(body, auth.CodeCredentialRevoked) {
		t.Fatalf("보류 중에 붙은 같은 토큰 = %d %s (승격을 기다렸다가 401)", code, body)
	}
	if err := recv(t, "철회 커밋", done, 5*time.Second); err != nil {
		t.Fatal(err)
	}
	committed := time.Unix(0, tCommit.Load())
	if committed.Sub(t0) < time.Second {
		t.Fatalf("COMMIT 왕복이 %v 뿐이다 - 지연 제약 트리거가 안 걸렸다(시험 장치)", committed.Sub(t0))
	}
	rest, _ := kim.end(t, "커밋 왕복 중 보류된 스트림", 3*time.Second)
	if late := dataFrames(rest, t0.Add(60*time.Millisecond)); len(late) > 0 {
		t.Fatalf("COMMIT 직전 표지 뒤 %v 에 프레임 %d 개가 나갔다(진행 중 하나만 허용)", late[0].at.Sub(t0), len(late))
	}
	if byeOf(rest) != store.EndRevoked {
		t.Fatalf("작별 = %q", byeOf(rest))
	}
	f.exitOf(t, "/api/v1/stream", streamWait)
}

// 본문을 실은 SSE 요청(Content-Length · chunked)은 두 입구 모두 구독 전에 400 이고, 그 응답은 본문 배출을 기다리지 않는다(Connection: close) -
// 본문을 안 보내는 피어 앞에서 처리기가 머리를 쓰다 읽기에 서지 않는다(그 읽기는 쓰기 기한으로 못 깬다).
func TestStreamsRefuseRequestBody(t *testing.T) {
	f := newStreamFixture(t, nil, nil)
	host := strings.TrimPrefix(f.ts.URL, "http://")
	for _, c := range []struct{ path, tok, body string }{
		{"/api/v1/stream", f.kim, "Content-Length: 64"}, {"/api/v1/stream", f.kim, "Transfer-Encoding: chunked"},
		{"/events", f.lee, "Content-Length: 64"}, {"/events", f.lee, "Transfer-Encoding: chunked"},
	} {
		conn, err := net.Dial("tcp", host)
		if err != nil {
			t.Fatal(err)
		}
		fmt.Fprintf(conn, "GET %s HTTP/1.1\r\nHost: %s\r\nAuthorization: Bearer %s\r\n%s\r\n\r\n", c.path, host, c.tok, c.body)
		_ = conn.SetReadDeadline(time.Now().Add(2 * time.Second))
		br := bufio.NewReader(conn)
		resp, err := http.ReadResponse(br, nil)
		if err != nil {
			conn.Close()
			t.Fatalf("%s %s: 응답이 없다(본문을 기다리며 섰다): %v", c.path, c.body, err)
		}
		var b strings.Builder
		_, rerr := bufio.NewReader(resp.Body).WriteTo(&b)
		resp.Body.Close()
		conn.Close()
		if resp.StatusCode != http.StatusBadRequest || !strings.Contains(b.String(), "stream_body") || !resp.Close || rerr != nil {
			t.Fatalf("%s %s = %d close=%v %q %v", c.path, c.body, resp.StatusCode, resp.Close, b.String(), rerr)
		}
	}
	if n := f.e.srv.hub.Count() + f.e.srv.hub.DeviceStreams(); n != 0 {
		t.Fatalf("거절한 요청이 구독 %d 를 남겼다", n)
	}
}

// authCount 는 게이트 판정을 토큰마다 센다.
type authCount struct {
	mu sync.Mutex
	n  map[string]int
}

func (c *authCount) see(req auth.Request) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.n == nil {
		c.n = map[string]int{}
	}
	c.n[req.Authorization]++
}

func (c *authCount) of(tok string) int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.n["Bearer "+tok]
}

type dialed struct {
	d    *devStream
	code int
	body string
}

func (f *streamFixture) dialAsync(t *testing.T, path, tok string) <-chan dialed {
	out := make(chan dialed, 1)
	go func() {
		d, code, body := f.dial(t, f.ts.URL, path, "Authorization", "Bearer "+tok)
		out <- dialed{d, code, body}
	}()
	return out
}

// cands 는 허브의 후보 수다(잠금 아래).
func (f *streamFixture) cands() int {
	f.e.srv.hub.mu.Lock()
	defer f.e.srv.hub.mu.Unlock()
	return f.e.srv.hub.cands
}

func (f *streamFixture) fillStreamSlots() func() {
	for range cap(f.e.srv.streamSem) {
		f.e.srv.streamSem <- struct{}{}
	}
	var once sync.Once
	return func() {
		once.Do(func() {
			for range cap(f.e.srv.streamSem) {
				<-f.e.srv.streamSem
			}
		})
	}
}

// 입장 재판정(기기 후보 · 화면 /events 의 재인가 · 프로젝트 조회)은 스트림 DB 자리 안에서 돈다 - 자리가 없으면 미들웨어 판정 하나 뒤에
// 기다리고, 자리가 나면 곧 붙는다. 그 대기는 등록 즉시 끝에 묶인 문맥이라 드레인이 곧 깨운다(503 server_draining - 자리 예산을 다 안 기다린다).
// 드레인 뒤의 새 입장은 등록 전에 503 이다(드레인과 재판정 재시도는 다른 사유).
//
// ★ 「곧 깨운다」는 걸린 시간의 위 문턱으로 재지 않는다(부하에서 늦음만으로 졌다). 자리 예산(streamBudget)을 한 시간으로 두면 대기를 끝낼
// 것은 드레인의 취소뿐이라, 천장(streamWait) 안에 답이 온 것 자체가 드레인이 깨웠다는 것이다.
func TestStreamAdmissionInsideTheDBBudget(t *testing.T) {
	f, g := steppedFixture(t, nil)
	f.e.srv.streamBudget = time.Hour // 스트림을 열기 전이다
	var waits atomic.Int32
	f.e.srv.slotWait = func() { waits.Add(1) }
	calls := &authCount{}
	g.set(calls.see, nil)

	free := f.fillStreamSlots()
	t.Cleanup(free)
	dev := f.dialAsync(t, "/api/v1/stream", f.kim)
	scr := f.dialAsync(t, "/events?project="+testProject, f.lee)
	waitFor(t, "미들웨어 판정", 2*time.Second, func() bool { return calls.of(f.kim) >= 1 && calls.of(f.lee) >= 1 })
	time.Sleep(200 * time.Millisecond)
	if k, l := calls.of(f.kim), calls.of(f.lee); k != 1 || l != 1 {
		t.Fatalf("자리 없이 입장 재판정이 돌았다: 기기 %d 화면 %d (미들웨어 하나씩이어야)", k, l)
	}
	free()
	r := recv(t, "자리가 난 기기 입장", dev, 3*time.Second)
	if r.code != http.StatusOK {
		t.Fatalf("기기 입장 %d %s", r.code, r.body)
	}
	r.d.next(t, "ready", 2*time.Second)
	if s := recv(t, "자리가 난 화면 입장", scr, 3*time.Second); s.code != http.StatusOK {
		t.Fatalf("화면 입장 %d %s", s.code, s.body)
	} else if fr := s.d.next(t, "성립 줄", 2*time.Second); !strings.Contains(fr.comment, testProject) {
		t.Fatalf("성립 줄 %q", fr.raw)
	}
	if k := calls.of(f.kim); k != 2 {
		t.Fatalf("기기 입장의 판정 %d (미들웨어 + 재판정)", k)
	}

	free = f.fillStreamSlots()
	t.Cleanup(free)                                  // 중간에 져도 자리를 돌려준다(한 번만 - free 는 몇 번 불러도 같다)
	base, leeBefore := waits.Load(), calls.of(f.lee) // 두 입장을 띄우기 전에 읽는다
	waiting := f.dialAsync(t, "/api/v1/stream", f.kim2)
	waitingScr := f.dialAsync(t, "/events?project="+testProject, f.lee)
	waitFor(t, "kim2 · lee 미들웨어 판정", streamWait, func() bool { return calls.of(f.kim2) >= 1 && calls.of(f.lee) > leeBefore })
	waitFor(t, "kim2 · lee 입장 재판정이 자리 대기에 든다", streamWait, func() bool { return waits.Load() >= base+2 })
	f.e.srv.Drain()
	w := recv(t, "드레인이 깨운 입장", waiting, streamWait)
	if w.code != http.StatusServiceUnavailable || !strings.Contains(w.body, "server_draining") {
		t.Fatalf("자리 대기 중 드레인 = %d %s", w.code, w.body)
	}
	// 화면은 구독이 이미 걸린 뒤의 끝이라 머리 뒤 첫 줄이 작별이다(재인가 대기를 깬 취소를 인가 거절로 읽지 않는다).
	ws := recv(t, "드레인이 깨운 화면 입장", waitingScr, streamWait)
	if ws.code != http.StatusOK {
		t.Fatalf("자리 대기 중 드레인(화면) = %d %s", ws.code, ws.body)
	}
	if fr := ws.d.next(t, "화면 작별", time.Second); ": "+fr.comment+"\n\n" != byeDraining {
		t.Fatalf("화면 첫 줄 %q (작별이어야)", fr.raw)
	}
	free()
	before := calls.of(f.kim2)
	for _, c := range []struct{ path, tok string }{{"/api/v1/stream", f.kim2}, {"/events", f.lee}} {
		if _, code, body := f.dial(t, f.ts.URL, c.path, "Authorization", "Bearer "+c.tok); code != http.StatusServiceUnavailable ||
			!strings.Contains(body, "server_draining") {
			t.Fatalf("드레인 뒤 %s = %d %s", c.path, code, body)
		}
	}
	if n := calls.of(f.kim2) - before; n != 1 {
		t.Fatalf("드레인 뒤 기기 입장의 판정 %d (미들웨어 하나 - 등록 전에 거절)", n)
	}
	waitFor(t, "드레인 뒤 자리 · 후보", 2*time.Second, func() bool {
		h := f.e.srv.hub
		h.mu.Lock()
		defer h.mu.Unlock()
		return h.slots == 0 && h.cands == 0 && len(h.subs) == 0
	})
}

// 입장 재판정이 스트림 DB 자리를 예산(streamBudget - 자리 대기 포함) 안에 못 얻으면 판정하지 못한 것이다: 401 로 접지 않고 503
// auth_unavailable 이고, 다른 머리 전 일시 거절과 같은 Retry-After(ready 의 retry 초)를 단다 - 기기 스트림 · 화면 /events 둘 다. 몰림에서
// 자리를 기다리다 기한을 넘긴 입장도 관문 코드와 같은 물러섬 지시를 받는다. 거절된 기기 후보는 자리를 돌려주고, 자리가 나면 같은 토큰으로
// 곧 붙는다.
//
// ★ 깨움은 예산 만료 하나뿐이다(자리는 시험이 쥔다) - 걸린 시간을 재지 않고 천장(dialStream 의 머리 기한 streamWait) 안에 답이 온 것으로 잰다.
func TestStreamAdmissionBudgetOverrunRetryAfter(t *testing.T) {
	f := newStreamFixture(t, nil, func(e *env) { e.srv.streamBudget = 50 * time.Millisecond })
	free := f.fillStreamSlots()
	t.Cleanup(free)
	want := strconv.FormatInt(int64(streamRetry/time.Second), 10)
	for _, c := range []struct{ path, tok string }{{"/api/v1/stream", f.kim}, {"/events?project=" + testProject, f.lee}} {
		d, rep, err := dialStream(context.Background(), http.DefaultClient, f.ts.URL+c.path, "Authorization", "Bearer "+c.tok)
		if err != nil {
			t.Fatalf("%s: %v", c.path, err)
		}
		if d != nil {
			d.cancel()
			t.Fatalf("%s: 자리 없이 섰다", c.path)
		}
		if rep.status != http.StatusServiceUnavailable || rep.code != "auth_unavailable" || rep.retryAfter != want {
			t.Errorf("%s: %d %q Retry-After %q - 503 auth_unavailable · Retry-After %s 여야 한다", c.path, rep.status, rep.code, rep.retryAfter, want)
		}
	}
	if c := f.cands(); c != 0 {
		t.Fatalf("기한을 넘긴 입장 뒤 후보 %d - 0 이어야 한다", c)
	}
	free()
	f.open(t, f.kim)
}

// 클라이언트가 머리 전에 끊으면(초기 읽기가 표 잠금에 막힌 동안) 닫힘은 client 이고 db 가 아니다.
func TestDeviceStreamClientGoneBeforeHeaders(t *testing.T) {
	f := newStreamFixture(t, nil, nil)
	bg := context.Background()
	conn, err := f.e.st.DB().Conn(bg)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	tx, err := conn.BeginTx(bg, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback() }()
	if _, err := tx.Exec(`LOCK TABLE notification_target IN ACCESS EXCLUSIVE MODE`); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(bg)
	defer cancel()
	req, _ := http.NewRequestWithContext(ctx, http.MethodGet, f.ts.URL+"/api/v1/stream", nil)
	req.Header.Set("Authorization", "Bearer "+f.kim)
	go func() {
		if resp, err := http.DefaultClient.Do(req); err == nil {
			resp.Body.Close()
		}
	}()
	waitFor(t, "초기 읽기가 표 잠금에 앉음", 3*time.Second, func() bool {
		var n int
		_ = f.e.st.DB().QueryRow(`SELECT count(*) FROM pg_stat_activity WHERE wait_event_type = 'Lock' AND query LIKE '%notification_target%'`).Scan(&n)
		return n > 0
	})
	cancel()
	waitFor(t, "client 닫힘", 3*time.Second, func() bool {
		return strings.HasSuffix(metricLine(f.metrics(t), `flightdeck_device_stream_closes_total{reason="client"}`), " 1")
	})
	if l := metricLine(f.metrics(t), `flightdeck_device_stream_closes_total{reason="db"}`); !strings.HasSuffix(l, " 0") {
		t.Fatalf("클라이언트가 끊은 초기 읽기가 db 로 셌다: %q", l)
	}
}

// 후보가 재판정 뒤 두 번 잇달아 끊기면 503 stream_retry 다 - 자리가 찬 것(stream_full)이 아니다.
func TestDeviceStreamCandidateCutTwiceIsRetry(t *testing.T) {
	f, g := steppedFixture(t, nil)
	g.set(nil, func(req auth.Request, d auth.Decision) auth.Decision {
		if req.Authorization == "Bearer "+f.kim {
			f.e.srv.hub.End(store.CredentialEnd{Kind: store.EndMachine, ID: "m-kim", Reason: store.EndReauth})
		}
		return d
	})
	req, _ := http.NewRequest(http.MethodGet, f.ts.URL+"/api/v1/stream", nil)
	req.Header.Set("Authorization", "Bearer "+f.kim)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	var b strings.Builder
	_, _ = bufio.NewReader(resp.Body).WriteTo(&b)
	resp.Body.Close()
	if resp.StatusCode != http.StatusServiceUnavailable || !strings.Contains(b.String(), "stream_retry") || resp.Header.Get("Retry-After") == "" {
		t.Fatalf("두 번 끊긴 후보 = %d %q Retry-After %q", resp.StatusCode, b.String(), resp.Header.Get("Retry-After"))
	}
	m := f.metrics(t)
	if !strings.HasSuffix(metricLine(m, `flightdeck_device_stream_refused_total{reason="full"}`), " 0") ||
		!strings.HasSuffix(metricLine(m, `flightdeck_device_stream_refused_total{reason="retry"}`), " 1") {
		t.Fatalf("거절 지표: %q %q", metricLine(m, `flightdeck_device_stream_refused_total{reason="full"}`),
			metricLine(m, `flightdeck_device_stream_refused_total{reason="retry"}`))
	}
}

// 재시도 입장의 재판정 중에 드레인이 오면 드레인으로 거절한다(503 server_draining) - 두 번째 끊김이 드레인이면 재시도 소진(stream_retry)이 아니다.
func TestDeviceStreamDrainDuringRetriedAdmission(t *testing.T) {
	f, g := steppedFixture(t, nil)
	var n atomic.Int32
	g.set(nil, func(req auth.Request, d auth.Decision) auth.Decision {
		if req.Authorization == "Bearer "+f.kim {
			switch n.Add(1) {
			case 2: // 첫 입장 재판정 - 역할 바꾸기 신호로 후보가 끊긴다
				f.e.srv.hub.End(store.CredentialEnd{Kind: store.EndMachine, ID: "m-kim", Reason: store.EndReauth})
			case 3: // 다시 지난 입장 재판정 - 드레인
				f.e.srv.Drain()
			}
		}
		return d
	})
	if _, code, body := f.dial(t, f.ts.URL, "/api/v1/stream", "Authorization", "Bearer "+f.kim); code != http.StatusServiceUnavailable ||
		!strings.Contains(body, "server_draining") {
		t.Fatalf("재시도 입장 중 드레인 = %d %s", code, body)
	}
	if got := n.Load(); got != 3 {
		t.Fatalf("kim 판정 %d 번(미들웨어 + 입장 둘)", got)
	}
}

// 역할 세대: 역할 바꾸기 신호는 그보다 앞서 인가된 스트림만 끊는다 - 늦게 온 옛 신호는 그 뒤의 역할로 연 연결을 안 끊고, 역할 바꾸기의
// streams_cut 은 실제로 끊은 수다. 신호를 잃으면 박자 재인가가 역할이 달라진 것을 보고 bye reauth 로 닫는다(같은 토큰으로 다시 붙으면 200).
func TestDeviceStreamRoleGeneration(t *testing.T) {
	tap := &signalTap{}
	f := newStreamFixture(t, nil, tapped(tap))
	ctx := context.Background()
	setRole := func(f *streamFixture, role string) store.Revocation {
		t.Helper()
		res, err := f.e.st.SetAccountRole(ctx, "kim", role, store.AccountActor(f.adminID), store.At(time.Now().UTC()))
		if err != nil {
			t.Fatal(err)
		}
		return res
	}
	a, _ := f.open(t, f.kim)
	tap.set(func(sig store.CommitSignal) bool { return len(sig.Ends) > 0 })
	setRole(f, auth.RoleAdmin)
	tap.set(nil)
	held := tap.take()
	if len(held) != 1 {
		t.Fatalf("붙잡은 역할 신호 %d", len(held))
	}
	if res := setRole(f, auth.RoleMember); res.StreamsCut != 1 {
		t.Fatalf("역할 바꾸기의 streams_cut = %d (열린 스트림 하나를 끊었다)", res.StreamsCut)
	}
	if rest, _ := a.end(t, "역할 바꾸기", 2*time.Second); byeOf(rest) != store.EndReauth {
		t.Fatalf("작별 = %q", byeOf(rest))
	}
	d, _ := f.open(t, f.kim)
	if n := f.e.srv.onCommit(held[0]); n != 0 {
		t.Fatalf("늦게 온 옛 역할 신호가 %d 개를 끊었다", n)
	}
	d.quiet(t, "늦은 옛 신호 뒤 새 역할 연결", 200*time.Millisecond)

	tap2 := &signalTap{}
	beat := 300 * time.Millisecond
	f2 := newStreamFixture(t, func(o *Options) { o.Heartbeat = beat }, tapped(tap2))
	d2, _ := f2.open(t, f2.kim)
	tap2.set(func(sig store.CommitSignal) bool { return len(sig.Ends) > 0 })
	setRole(f2, auth.RoleAdmin)
	// 끊기 신호를 잃었으니 스트림을 닫을 것은 박자 재인가뿐이다 - 천장(streamWait) 안에 닫힌 것 자체가 재인가가 찾았다는 것이다(걸린 시간의
	// 위 문턱은 부하에서 늦음만으로 졌다).
	rest, _ := d2.end(t, "신호 잃은 역할 바꾸기", streamWait)
	if byeOf(rest) != store.EndReauth {
		t.Fatalf("신호 잃은 역할 바꾸기: 작별 %q", byeOf(rest))
	}
	f2.open(t, f2.kim)
}

// 쪽 읽기가 한 번 못 되면(자리 예산 넘김) 커서를 두고 다음 박자에 다시 읽는다 - 곧 닫지 않는다. 잇단 실패 둘(쪽 읽기 · 다음 재인가)이면 bye db.
func TestDeviceStreamReadMissWaitsABeat(t *testing.T) {
	f := newStreamFixture(t, func(o *Options) { o.Heartbeat = 300 * time.Millisecond }, func(e *env) {
		e.srv.streamBudget = 100 * time.Millisecond
	})
	d, _ := f.open(t, f.kim)
	acquires := func() string { return metricLine(f.metrics(t), "flightdeck_device_stream_db_acquire_seconds_count") }
	base := acquires()
	free := f.fillStreamSlots()
	t.Cleanup(free)
	n := f.ring(t, f.kim2, "miss")
	waitFor(t, "못 얻은 쪽 읽기", 2*time.Second, func() bool { return acquires() != base })
	free()
	if fr := d.next(t, "다음 박자에 다시 읽은 알림", 2*time.Second); fr.id != strconv.FormatInt(n, 10) {
		t.Fatalf("다시 읽은 프레임 %q (기대 %d)", fr.raw, n)
	}
	free = f.fillStreamSlots()
	t.Cleanup(free)
	f.ring(t, f.kim2, "miss2")
	if rest, _ := d.end(t, "잇단 실패 둘", 3*time.Second); byeOf(rest) != reasonDB {
		t.Fatalf("잇단 실패 둘의 작별 = %q", byeOf(rest))
	}
}

// 전송 지표는 그 프레임의 Flush 가 성공한 뒤에만 센다(초기 재생 포함) - ready 는 나갔으나 피어가 읽지 않아 쓰기 기한에 걸린 재생 notify 는
// 낸 것이 아니다.
func TestDeviceStreamCountsOnlyFlushedFrames(t *testing.T) {
	f := newStreamFixture(t, func(o *Options) { o.StreamWriteTimeout = 200 * time.Millisecond }, nil)
	ts, stuck := f.stuckServer(t)
	var writes atomic.Int32
	f.e.srv.hub.gap = func() {
		if writes.Add(1) == 2 { // 첫 쓰기(ready)는 나가고, 재생의 첫 notify 부터 피어가 읽지 않는다
			stuck.Store(true)
		}
	}
	f.ring(t, f.admin, "bulk")
	f.plant("kim", "bulk", 5)
	f.drainExits()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	req, _ := http.NewRequestWithContext(ctx, http.MethodGet, ts.URL+"/api/v1/stream", nil)
	req.Header.Set("Authorization", "Bearer "+f.kim)
	req.Header.Set("Last-Event-ID", "0")
	go func() {
		if resp, err := http.DefaultClient.Do(req); err == nil {
			<-ctx.Done() // 연결은 열어 둔다 - 닫힘이 클라이언트 이탈이 아니라 쓰기 기한이게
			resp.Body.Close()
		}
	}()
	f.exitOf(t, "/api/v1/stream", 3*time.Second)
	if n := writes.Load(); n < 2 {
		t.Fatalf("재생 notify 쓰기에 닿지 않았다(쓰기 %d)", n)
	}
	m := f.metrics(t)
	if l := metricLine(m, `flightdeck_device_stream_events_total{kind="notify"}`); !strings.HasSuffix(l, " 0") {
		t.Fatalf("못 쓴 재생을 셌다: %q", l)
	}
	if l := metricLine(m, `flightdeck_device_stream_closes_total{reason="write"}`); !strings.HasSuffix(l, " 1") {
		t.Fatalf("쓰기 닫힘 = %q", l)
	}
}

// 쓰기 기한은 성공한 Flush 바로 뒤에 풀린다(두 경로). 그래서 HTTP/2 에서 유휴(ping 사이)가 쓰기 기한보다 길어도 스트림이 산다 - 남은 기한의
// 타이머가 쉬는 스트림을 끊지 않는다.
func TestStreamWriteDeadlineClearedAfterFlush(t *testing.T) {
	f := newStreamFixture(t, func(o *Options) {
		o.StreamWriteTimeout = 200 * time.Millisecond
		o.Heartbeat = 700 * time.Millisecond
	}, nil)
	ts, _, conns := f.stuckServerConns(t)
	for _, c := range []struct{ path, tok string }{{"/api/v1/stream", f.kim}, {"/events", f.lee}} {
		d, code, body := f.dial(t, ts.URL, c.path, "Authorization", "Bearer "+c.tok)
		if code != http.StatusOK {
			t.Fatalf("%s %d %s", c.path, code, body)
		}
		d.next(t, c.path+" 첫 프레임", 2*time.Second)
		conn := recv(t, c.path+" 연결", conns, time.Second)
		waitFor(t, c.path+" 쓰기 기한 풀림", time.Second, func() bool { return conn.writeDeadline().IsZero() })
	}

	h2 := httptest.NewUnstartedServer(f.ts.Config.Handler)
	h2.EnableHTTP2 = true
	h2.StartTLS()
	t.Cleanup(h2.Close)
	for _, c := range []struct{ path, tok string }{{"/api/v1/stream", f.kim2}, {"/events", f.lee}} {
		d, code, body := f.dialWith(t, h2.Client(), h2.URL, c.path, "Authorization", "Bearer "+c.tok)
		if code != http.StatusOK {
			t.Fatalf("h2 %s %d %s", c.path, code, body)
		}
		pings := 0
		deadline := time.After(3 * time.Second)
		for pings < 2 {
			select {
			case fr, ok := <-d.frames:
				if !ok {
					fin := <-d.fin
					t.Fatalf("h2 %s: 유휴 중에 끝났다(%v)", c.path, fin.err)
				}
				if fr.comment == "ping" || fr.comment == "heartbeat" {
					pings++
				}
			case <-deadline:
				t.Fatalf("h2 %s: ping %d 번뿐", c.path, pings)
			}
		}
		d.cancel()
	}
}
