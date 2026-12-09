package api

import (
	"context"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/kweiza/flightdeck/internal/auth"
	"github.com/kweiza/flightdeck/internal/store"
)

// 기기 스트림의 끊기 · 프레임 관문 · 상한 · 느린 소비자 시험. 「처리기 끝」은 시험 서버의 감싸개가 ServeHTTP 반환 시각을 적은 것(exits)이다.

// exitOf 는 path 에서 열린 스트림(200)의 처리기가 wait 안에 반환한 시각이다(앞서 끝난 다른 경로 · 거절된 요청은 건너뛴다).
func (f *streamFixture) exitOf(t *testing.T, path string, wait time.Duration) time.Time {
	t.Helper()
	deadline := time.After(wait)
	for {
		select {
		case x := <-f.exits:
			if x.path == path && x.code == http.StatusOK {
				return x.at
			}
		case <-deadline:
			t.Fatalf("%s 처리기가 %v 안에 반환하지 않았다", path, wait)
		}
	}
}

// drainExits 는 지금까지 쌓인 처리기 반환 기록을 버린다(앞 요청들의 것).
func (f *streamFixture) drainExits() {
	for {
		select {
		case <-f.exits:
		default:
			return
		}
	}
}

func (f *streamFixture) revoke(t *testing.T, machine string) {
	t.Helper()
	if err := f.revokeErr(machine); err != nil {
		t.Fatal(err)
	}
}

func (f *streamFixture) revokeErr(machine string) error {
	_, err := f.e.st.RevokeMachine(context.Background(), machine, auth.Principal{}, func(auth.Principal, string) error { return nil },
		store.At(time.Now().UTC()))
	return err
}

// unblockOnCleanup 는 막힌 피어를 세운 시험이 중간에 져도 그 기기들을 철회해 막힌 처리기를 풀게 한다 - 쓰기 기한을 한 시간으로 둔
// 시험이 정리(Drain · Close)에서 go test 제한까지 서지 않게. 이미 철회했으면 오류는 버린다.
func (f *streamFixture) unblockOnCleanup(t *testing.T, machines ...string) {
	t.Cleanup(func() {
		for _, m := range machines {
			_ = f.revokeErr(m)
		}
	})
}

// prepareMarks 는 끝 보류의 시험 표지다: 자격증명 끝을 실은 Tx 가 COMMIT 을 보내기 직전(서버의 보류를 건 뒤)의 시각이 온다.
func (f *streamFixture) prepareMarks() <-chan time.Time {
	marks := make(chan time.Time, 16)
	f.e.st.OnPrepare(func([]store.CredentialEnd) func() {
		select {
		case marks <- time.Now():
		default:
		}
		return nil
	})
	return marks
}

func recv[T any](t *testing.T, what string, ch <-chan T, wait time.Duration) T {
	t.Helper()
	select {
	case v := <-ch:
		return v
	case <-time.After(wait):
		t.Fatalf("%s: %v 안에 안 왔다", what, wait)
	}
	panic("닿지 않는다")
}

// 철회 → 열린 스트림 끊기는 예약 이벤트 흘리기를 안 기다린다. 흘리기의 이벤트 INSERT 를 시험 연결이 쥔 잠금(pg_advisory_lock)에 세워
// 두고 ① 대상 처리기 반환 ② 읽는 쪽 끝(정상 EOF - 전송 절단이 아니다) ③ 같은 토큰 새 요청 401 을 모두 본 **뒤에야** 잠금을 푼다 -
// 끊기가 흘리기 뒤에 있으면 세 관측이 풀기 전에 안 오고(흘리기가 예산 DeferredFlushBudget 에 끊겨 응답이 먼저 온다) 이 시험이 빨갛다.
// 같은 계정의 다른 기기 · 다른 계정 스트림은 산다.
//
// ★ 「1초 안」을 걸린 시간의 위 문턱으로도, 지연 트리거의 벽시계 창(pg_sleep)으로도 재지 않는다(부하에서 늦음만으로 졌다). 흘리기는
// 시험이 풀어야 끝나므로 「세 관측이 철회 응답 앞」은 인과 순서다 - 흘리기가 잠금에 섰는지는 pg_locks 로, 그 INSERT 가 철회 이벤트였는지는
// 푼 뒤의 행으로 잰다. 이 시험은 흘리기와의 순서만 잰다 - 끊기가 커밋 신호 안에서 동기로 서는지(1초 계약)는
// TestDeviceStreamRevokeEndsInTheCommitSignal 이 잰다.
func TestDeviceStreamRevokeCutsWithinASecond(t *testing.T) {
	f := newStreamFixture(t, nil, nil)
	const gateKey = 0x66647465737431 // 시험 잠금 - 운영 잠금 키와 겹치지 않는다
	for _, q := range []string{
		fmt.Sprintf(`CREATE FUNCTION fd_test_gated_revoke_event() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN
			PERFORM set_config('lock_timeout', '0', true); PERFORM pg_advisory_lock(%d); PERFORM pg_advisory_unlock(%d); RETURN NEW; END $$`,
			gateKey, gateKey),
		`CREATE TRIGGER fd_test_gated_revoke_event BEFORE INSERT ON event FOR EACH ROW WHEN (NEW.kind = 'machine.revoke')
			EXECUTE FUNCTION fd_test_gated_revoke_event()`,
	} {
		f.e.rawExec(q)
	}
	gate, err := f.e.st.DB().Conn(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := gate.ExecContext(context.Background(), fmt.Sprintf(`SELECT pg_advisory_lock(%d)`, gateKey)); err != nil {
		t.Fatal(err)
	}
	var opened sync.Once
	open := func() { // 흘리기를 풀어 준다(중간에 실패해도 정리에서 한 번)
		opened.Do(func() {
			_, _ = gate.ExecContext(context.Background(), fmt.Sprintf(`SELECT pg_advisory_unlock(%d)`, gateKey))
			_ = gate.Close()
		})
	}
	t.Cleanup(open)
	// gated 는 흘리기의 이벤트 INSERT 가 시험 잠금을 기다리는 중인가다(pg_locks 의 못 받은 advisory 잠금).
	gated := func() bool {
		var n int
		if err := f.e.st.DB().QueryRow(fmt.Sprintf(`SELECT count(*) FROM pg_locks WHERE locktype = 'advisory' AND NOT granted
			AND ((classid::bigint << 32) | objid::bigint) = %d`, gateKey)).Scan(&n); err != nil {
			t.Fatalf("잠금 대기 읽기: %v", err)
		}
		return n == 1
	}
	kim, _ := f.open(t, f.kim)
	kim2, _ := f.open(t, f.kim2)
	lee, _ := f.open(t, f.lee)
	marks := f.prepareMarks()
	f.drainExits()

	var answered atomic.Bool
	cut := make(chan string, 1)
	go func() {
		w := f.e.write(http.MethodPost, "/api/v1/devices/m-kim/revoke", map[string]any{}, bearer(f.admin))
		answered.Store(true)
		n, ok := decodeBody(t, w)["streams_cut"].(float64)
		cut <- fmt.Sprintf("%d %v %v", w.Code, ok, n)
	}()
	t0 := recv(t, "COMMIT 직전 표지", marks, streamWait)
	waitFor(t, "흘리기가 시험 잠금에 선다", streamWait, gated)
	tEnd := f.exitOf(t, "/api/v1/stream", streamWait)
	_, code, body := f.dial(t, f.ts.URL, "/api/v1/stream", "Authorization", "Bearer "+f.kim)
	t401 := time.Now()
	if code != http.StatusUnauthorized || !strings.Contains(body, auth.CodeCredentialRevoked) {
		t.Fatalf("철회 커밋 뒤 같은 토큰 = %d %s", code, body)
	}
	rest, fin := kim.end(t, "철회된 스트림", streamWait)
	if byeOf(rest) != store.EndRevoked || fin.err != io.EOF {
		t.Fatalf("작별 = %q 끝 = %v (정상 EOF 여야 한다)", byeOf(rest), fin.err)
	}
	if !gated() || answered.Load() {
		t.Fatalf("세 관측 뒤 흘리기가 잠금에 서 있지 않다(응답 %v) - 끊기가 흘리기를 기다려 흘리기가 예산에 끊긴 뒤에야 끊겼다", answered.Load())
	}
	for what, at := range map[string]time.Time{"처리기 반환": tEnd, "읽는 쪽 끝": fin.at, "새 요청 401": t401} {
		if at.Before(t0) {
			t.Errorf("%s 가 COMMIT 직전 표지 %v 앞이다", what, t0.Sub(at))
		}
	}
	kim2.quiet(t, "같은 계정 다른 기기", 200*time.Millisecond)
	lee.quiet(t, "다른 계정", 10*time.Millisecond)
	open()
	if got := recv(t, "철회 응답", cut, streamWait); got != "200 true 1" {
		t.Fatalf("철회 응답(상태 · streams_cut 있음 · 값) = %s", got)
	}
	var events int
	if err := f.e.st.DB().QueryRow(`SELECT count(*) FROM event WHERE kind = 'machine.revoke'`).Scan(&events); err != nil || events != 1 {
		t.Fatalf("풀어 준 흘리기의 철회 이벤트 %d 행(%v) - 하나여야 한다(잠금에 선 것이 그 INSERT 였다)", events, err)
	}
	if l := metricLine(f.metrics(t), `flightdeck_device_stream_closes_total{reason="revoked"}`); !strings.HasSuffix(l, " 1") {
		t.Fatalf("철회 닫힘 지표 = %q", l)
	}
}

// 철회의 1초 계약(DESIGN - 철회 커밋 → 처리기 끝 · 읽는 쪽 EOF 는 1초 안)은 그 길에 기다림이 하나도 없다는 것으로 잰다: 끝 표시(사유 ·
// done 닫힘 · 스트림 문맥 취소)는 커밋 신호를 받는 그 자리에서 동기로 서고(허브는 잠금 안에서 표시한다 - 지킴이 고루틴 · 타이머 없음),
// 처리기는 done 을 select 하다 곧 돈다. 서버 뒤에 단 듣는 이가 같은 신호를 받는 순간 그 구독이 이미 끝나 있어야 한다 - 끝 표시를 미루거나
// 박자 · 흘리기 뒤로 보내면 여기서 빨갛다. 걸린 시간은 재지 않는다(처리기 반환은 천장 streamWait).
func TestDeviceStreamRevokeEndsInTheCommitSignal(t *testing.T) {
	f := newStreamFixture(t, nil, nil)
	kim, _ := f.open(t, f.kim)
	var sub *Sub
	func() {
		h := f.e.srv.hub
		h.mu.Lock()
		defer h.mu.Unlock()
		for s := range h.subs {
			if s.kind == subDevice && s.owner.Machine == "m-kim" {
				sub = s
			}
		}
	}()
	if sub == nil {
		t.Fatal("m-kim 의 기기 구독이 없다")
	}
	seen := make(chan string, 1)
	f.e.st.OnCommit(func(sig store.CommitSignal) int { // 서버의 듣는 이 뒤에 단다 - 같은 신호를 그다음에 받는다
		if len(sig.Ends) == 0 {
			return 0
		}
		state := sub.gate.ended()
		select {
		case <-sub.gate.done:
		default:
			state += " (done 이 안 닫혔다)"
		}
		select {
		case seen <- state:
		default:
		}
		return 0
	})
	f.drainExits()
	f.revoke(t, "m-kim")
	if got := recv(t, "철회의 커밋 신호", seen, streamWait); got != store.EndRevoked {
		t.Fatalf("커밋 신호를 받은 순간 철회된 구독의 끝 = %q - %q 여야 한다(끝 표시가 신호 안에서 동기로 서지 않았다)", got, store.EndRevoked)
	}
	f.exitOf(t, "/api/v1/stream", streamWait)
	if rest, fin := kim.end(t, "철회된 스트림", streamWait); byeOf(rest) != store.EndRevoked || fin.err != io.EOF {
		t.Fatalf("작별 = %q 끝 = %v (정상 EOF 여야 한다)", byeOf(rest), fin.err)
	}
}

// 자격증명 끝의 갈래: 역할 바꾸기는 bye reauth 이고 같은 토큰으로 다시 붙으면 200(새 역할), 계정 끄기는 bye revoked 이고 다시 붙으면 401
// account_disabled. 토큰 교체 A→B · B→C 의 두 통지를 역순으로 넣어도 옛 지문이 정확히 맞는 A · B 만 닫히고 C 는 산다 - 화면 /events 와
// 기기 스트림 둘 다.
func TestDeviceStreamCredentialEnds(t *testing.T) {
	tap := &signalTap{}
	f := newStreamFixture(t, nil, tapped(tap))
	ctx := context.Background()

	d, _ := f.open(t, f.kim)
	if _, err := f.e.st.SetAccountRole(ctx, "kim", auth.RoleAdmin, store.AccountActor(f.adminID), store.At(time.Now().UTC())); err != nil {
		t.Fatal(err)
	}
	if rest, _ := d.end(t, "역할 바꾸기", 2*time.Second); byeOf(rest) != store.EndReauth {
		t.Fatalf("역할 바꾸기 작별 = %q", byeOf(rest))
	}
	d, _ = f.open(t, f.kim)
	if _, err := f.e.st.SetAccountDisabled(ctx, "kim", true, store.AccountActor(f.adminID), store.At(time.Now().UTC())); err != nil {
		t.Fatal(err)
	}
	if rest, _ := d.end(t, "계정 끄기", 2*time.Second); byeOf(rest) != store.EndRevoked {
		t.Fatalf("계정 끄기 작별 = %q", byeOf(rest))
	}
	if _, code, body := f.dial(t, f.ts.URL, "/api/v1/stream", "Authorization", "Bearer "+f.kim); code != http.StatusUnauthorized ||
		!strings.Contains(body, auth.CodeAccountDisabled) {
		t.Fatalf("꺼진 계정 = %d %s", code, body)
	}
	if _, err := f.e.st.SetAccountDisabled(ctx, "kim", false, store.AccountActor(f.adminID), store.At(time.Now().UTC())); err != nil {
		t.Fatal(err)
	}

	// 토큰 교체: 통지를 붙잡아 두고 A→B · B→C 를 한 뒤 B→C 의 통지를 먼저 낸다.
	tap.set(func(sig store.CommitSignal) bool { return len(sig.Ends) > 0 })
	tokA := f.kim
	devA, _ := f.open(t, tokA)
	tokB := f.exchange(t, "m-kim", "kim", tokA)
	devB, _ := f.open(t, tokB)
	scrB := f.screen(t, tokB)
	tokC := f.exchange(t, "m-kim", "kim", tokB)
	devC, _ := f.open(t, tokC)
	scrC := f.screen(t, tokC)
	tap.set(nil)
	held := tap.take()
	if len(held) != 2 {
		t.Fatalf("붙잡은 교체 통지 %d", len(held))
	}
	f.e.srv.onCommit(held[1])
	f.e.srv.onCommit(held[0])
	for what, s := range map[string]*devStream{"A": devA, "B": devB} {
		if rest, _ := s.end(t, "교체된 "+what, 2*time.Second); byeOf(rest) != store.EndReplaced {
			t.Fatalf("교체된 %s 의 작별 = %q", what, byeOf(rest))
		}
	}
	if rest, _ := scrB.end(t, "교체된 B 의 화면", 2*time.Second); !strings.Contains(fmt.Sprint(byeOf(rest)), "새 토큰") {
		t.Fatalf("교체된 B 의 화면 작별 = %q", byeOf(rest))
	}
	devC.quiet(t, "C 기기 스트림", 300*time.Millisecond)
	scrC.quiet(t, "C 화면", 10*time.Millisecond)
	for tok, want := range map[string]int{tokA: http.StatusUnauthorized, tokB: http.StatusUnauthorized, tokC: http.StatusOK} {
		d, code, _ := f.dial(t, f.ts.URL, "/api/v1/stream", "Authorization", "Bearer "+tok)
		if code != want {
			t.Fatalf("교체 뒤 %s… = %d (기대 %d)", tok[:6], code, want)
		}
		if d != nil {
			d.cancel()
		}
	}
}

// exchange 는 hint 기기(proof 를 쥔 머신)의 기기 코드 흐름 한 바퀴로 새 토큰을 받는다 - 그 행의 토큰이 갈린다.
func (f *streamFixture) exchange(t *testing.T, machine, account, proof string) string {
	t.Helper()
	ctx := context.Background()
	now := time.Now().UTC()
	g, err := f.e.st.CreateDeviceCode(ctx, store.DeviceCodeRequest{Name: machine, MachineHint: machine, Proof: proof, IP: "192.0.2.20"},
		store.At(now))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.e.st.ApproveDeviceCode(ctx, g.UserCode, store.AccountActor(account), store.At(now)); err != nil {
		t.Fatal(err)
	}
	login, err := f.e.st.ExchangeDeviceCode(ctx, g.DeviceCode, "", proof, store.At(now.Add(store.DeviceCodeInterval)))
	if err != nil || login.MachineID != machine {
		t.Fatalf("교환 %+v %v", login, err)
	}
	return login.Token
}

// screen 은 화면 SSE(/events)를 기기 토큰으로 열고 성립 줄을 받는다.
func (f *streamFixture) screen(t *testing.T, tok string) *devStream {
	t.Helper()
	d, code, body := f.dial(t, f.ts.URL, "/events", "Authorization", "Bearer "+tok)
	if code != http.StatusOK {
		t.Fatalf("/events %d %s", code, body)
	}
	if fr := d.next(t, "성립 줄", 2*time.Second); !strings.HasPrefix(fr.comment, "connected") {
		t.Fatalf("/events 첫 줄 %q", fr.raw)
	}
	return d
}

// stepGate 는 판정 하나하나에 시험이 끼어드는 게이트다. before 는 판정 앞에, after 는 판정 뒤에(결과를 바꿀 수 있다) 불린다.
type stepGate struct {
	inner  auth.Authenticator
	mu     sync.Mutex
	before func(auth.Request)
	after  func(auth.Request, auth.Decision) auth.Decision
}

func (g *stepGate) Authenticate(ctx context.Context, req auth.Request) auth.Decision {
	g.mu.Lock()
	before, after := g.before, g.after
	g.mu.Unlock()
	if before != nil {
		before(req)
	}
	d := g.inner.Authenticate(ctx, req)
	if after != nil {
		d = after(req, d)
	}
	return d
}

func (g *stepGate) set(before func(auth.Request), after func(auth.Request, auth.Decision) auth.Decision) {
	g.mu.Lock()
	g.before, g.after = before, after
	g.mu.Unlock()
}

// nthOf 는 tok 을 실은 판정의 n 번째(1부터)에서만 참인 셈이다.
func nthOf(tok string, n int) func(auth.Request) bool {
	var mu sync.Mutex
	seen := 0
	return func(req auth.Request) bool {
		if req.Authorization != "Bearer "+tok {
			return false
		}
		mu.Lock()
		defer mu.Unlock()
		seen++
		return seen == n
	}
}

func steppedFixture(t *testing.T, tune func(*Options)) (*streamFixture, *stepGate) {
	g := &stepGate{}
	f := newStreamFixture(t, func(o *Options) {
		o.Authenticator = g
		if tune != nil {
			tune(o)
		}
	}, func(e *env) { g.inner = auth.NewGate(auth.ModeTransition, sharedToken, e.st, nil) })
	return f, g
}

// 후보 단계(등록 뒤 · 재판정 앞)에 커밋된 철회 → 401, 이미 열린 다른 스트림은 그대로. 재판정이 거절할 다섯째는 아무도 안 민다.
func TestDeviceStreamCandidateGap(t *testing.T) {
	f, g := steppedFixture(t, nil)
	kim2, _ := f.open(t, f.kim2)
	lee, _ := f.open(t, f.lee)

	second := nthOf(f.kim, 2)
	g.set(func(req auth.Request) {
		if second(req) {
			f.revoke(t, "m-kim")
		}
	}, nil)
	if _, code, body := f.dial(t, f.ts.URL, "/api/v1/stream", "Authorization", "Bearer "+f.kim); code != http.StatusUnauthorized ||
		!strings.Contains(body, auth.CodeCredentialRevoked) {
		t.Fatalf("후보 틈의 철회 = %d %s", code, body)
	}
	g.set(nil, nil)
	kim2.quiet(t, "다른 기기", 200*time.Millisecond)
	lee.quiet(t, "다른 계정", 10*time.Millisecond)

	var four []*devStream
	for range 4 {
		d, _ := f.open(t, f.kim2)
		four = append(four, d)
	}
	if rest, _ := kim2.end(t, "다섯째에 밀린 첫째", 2*time.Second); byeOf(rest) != reasonEvicted {
		t.Fatalf("밀린 첫째 작별 = %q", byeOf(rest))
	}
	refuse := nthOf(f.kim2, 2)
	g.set(nil, func(req auth.Request, d auth.Decision) auth.Decision {
		if refuse(req) {
			return auth.Decision{Reason: "시험이 거절한 재판정", Code: auth.CodeCredentialRevoked}
		}
		return d
	})
	if _, code, _ := f.dial(t, f.ts.URL, "/api/v1/stream", "Authorization", "Bearer "+f.kim2); code != http.StatusUnauthorized {
		t.Fatalf("재판정이 거절할 여섯째 = %d", code)
	}
	g.set(nil, nil)
	for i, d := range four {
		d.quiet(t, fmt.Sprintf("거절된 여섯째 뒤 %d 번째", i+2), 50*time.Millisecond)
	}
	lee.quiet(t, "다른 계정", 10*time.Millisecond)
	if l := metricLine(f.metrics(t), "flightdeck_device_stream_evictions_total"); l != "flightdeck_device_stream_evictions_total 1" {
		t.Fatalf("밀기 지표 = %q", l)
	}
}

// 세마포어 자리를 기다리는 스트림도 철회에 곧 끝난다 - 끝 표시가 스트림 문맥을 취소해 자리 대기 · 질의를 깬다.
//
// ★ 「곧」은 걸린 시간의 위 문턱으로 재지 않는다(부하에서 늦음만으로 졌다). 자리 대기의 기한(streamBudget)을 한 시간으로 두면 대기를 끝낼
// 것은 철회의 취소뿐이라, 천장 안에 반환한 것 자체가 그 취소가 깨웠다는 것이다.
func TestDeviceStreamRevokeWhileWaitingForDBSlot(t *testing.T) {
	var waits atomic.Int32
	f := newStreamFixture(t, nil, func(e *env) {
		e.srv.streamBudget = time.Hour
		e.srv.slotWait = func() { waits.Add(1) }
	})
	kim, _ := f.open(t, f.kim)
	f.drainExits()
	base := waits.Load()
	for range cap(f.e.srv.streamSem) {
		f.e.srv.streamSem <- struct{}{}
	}
	defer func() {
		for range cap(f.e.srv.streamSem) {
			<-f.e.srv.streamSem
		}
	}()
	f.ring(t, f.kim2, "wait")
	waitFor(t, "깨운 스트림이 자리 대기에 든다", streamWait, func() bool { return waits.Load() > base })
	f.revoke(t, "m-kim")
	f.exitOf(t, "/api/v1/stream", streamWait)
	if rest, _ := kim.end(t, "자리 대기 중 철회", streamWait); byeOf(rest) != store.EndRevoked {
		t.Fatalf("작별 = %q", byeOf(rest))
	}
	// 못 얻은 자리 대기도 자리 얻기 분포에 든다(초기 읽기 하나 + 끊긴 대기 하나).
	if l := metricLine(f.metrics(t), "flightdeck_device_stream_db_acquire_seconds_count"); l != "flightdeck_device_stream_db_acquire_seconds_count 2" {
		t.Fatalf("자리 얻기 표본 = %q", l)
	}
}

// 프레임 관문: 「끝 검사를 지난 직후 철회」(관문 통과 직후 끼움)에서도 두 SSE 경로 모두 처리기가 곧 반환하고, 끝 뒤에 새 프레임을
// 시작하지 않는다(이미 시작한 하나만 나갈 수 있다).
//
// ★ 「곧」은 천장(streamWait)으로 잰다 - 박자(Heartbeat)가 한 시간이라 끝 표시를 놓친 처리기를 다음에 깨울 것이 없다.
func TestFrameGateRevokeRightAfterTheEndCheck(t *testing.T) {
	var armed atomic.Pointer[func()]
	f := newStreamFixture(t, nil, func(e *env) {
		e.srv.hub.gap = func() {
			if fn := armed.Swap(nil); fn != nil {
				(*fn)()
			}
		}
	})
	for _, c := range []struct {
		path, machine, tok string
		write              func()
	}{
		{"/api/v1/stream", "m-kim", f.kim, func() { f.ring(t, f.kim2, "gap") }},
		{"/events", "m-lee", f.lee, func() { testFrame(t, f.e.srv.hub) }},
	} {
		var d *devStream
		if c.path == "/events" {
			d = f.screen(t, c.tok)
		} else {
			d, _ = f.open(t, c.tok)
		}
		f.drainExits()
		fire := func() { f.revoke(t, c.machine) }
		armed.Store(&fire)
		c.write()
		f.exitOf(t, c.path, streamWait)
		if armed.Load() != nil {
			t.Fatalf("%s: 끼움이 안 불렸다", c.path)
		}
		rest, _ := d.end(t, c.path, streamWait)
		data := 0
		for _, fr := range rest {
			if fr.comment == "" {
				data++
			}
		}
		if data > 1 {
			t.Fatalf("%s: 끝 뒤에 프레임 %d 개가 나갔다", c.path, data)
		}
	}
}

// stuckConn 은 읽지 않는 피어 앞의 서버 쪽 연결이다: stuck 이 켜지면 Write 가 쓰기 기한까지 막힌다(커널 송신 버퍼가 찬 것과 같다) - 기한을
// 지금으로 당기면 그 자리에서 깨어 os.ErrDeadlineExceeded 다. 소켓 버퍼 크기는 운영체제가 키워 버리므로 막힘을 이 감싸개로 정확히 만든다.
type stuckConn struct {
	net.Conn
	stuck    *atomic.Bool
	mu       sync.Mutex
	deadline time.Time
	wake     chan struct{}
	closed   bool
}

func (c *stuckConn) setWrite(t time.Time) {
	c.mu.Lock()
	c.deadline = t
	close(c.wake)
	c.wake = make(chan struct{})
	c.mu.Unlock()
}

func (c *stuckConn) SetWriteDeadline(t time.Time) error {
	c.setWrite(t)
	return c.Conn.SetWriteDeadline(t)
}
func (c *stuckConn) SetDeadline(t time.Time) error { c.setWrite(t); return c.Conn.SetDeadline(t) }

func (c *stuckConn) Close() error {
	c.mu.Lock()
	c.closed = true
	c.mu.Unlock()
	c.setWrite(time.Time{})
	return c.Conn.Close()
}

func (c *stuckConn) Write(p []byte) (int, error) {
	for c.stuck.Load() {
		c.mu.Lock()
		dl, wake, closed := c.deadline, c.wake, c.closed
		c.mu.Unlock()
		if closed {
			return 0, net.ErrClosed
		}
		if !dl.IsZero() && !time.Now().Before(dl) {
			return 0, os.ErrDeadlineExceeded
		}
		var timer <-chan time.Time
		if !dl.IsZero() {
			timer = time.After(time.Until(dl))
		}
		select {
		case <-wake:
		case <-timer:
		}
	}
	return c.Conn.Write(p)
}

// writeDeadline 은 지금 걸린 쓰기 기한이다(영값이면 없음).
func (c *stuckConn) writeDeadline() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.deadline
}

type stuckListener struct {
	net.Listener
	stuck *atomic.Bool
	conns chan *stuckConn
}

func (l stuckListener) Accept() (net.Conn, error) {
	c, err := l.Listener.Accept()
	if err != nil {
		return nil, err
	}
	sc := &stuckConn{Conn: c, stuck: l.stuck, wake: make(chan struct{})}
	select {
	case l.conns <- sc:
	default:
	}
	return sc, nil
}

// stuckServer 는 같은 처리기 앞의 둘째 시험 서버다 - stuck 을 켜면 그 서버의 모든 연결이 읽지 않는 피어가 된다.
func (f *streamFixture) stuckServer(t *testing.T) (*httptest.Server, *atomic.Bool) {
	ts, stuck, _ := f.stuckServerConns(t)
	return ts, stuck
}

// stuckServerConns 는 stuckServer 이고 받아들인 연결을 차례로 낸다(쓰기 기한을 직접 읽는 시험).
func (f *streamFixture) stuckServerConns(t *testing.T) (*httptest.Server, *atomic.Bool, <-chan *stuckConn) {
	t.Helper()
	stuck := &atomic.Bool{}
	conns := make(chan *stuckConn, 16)
	ts := httptest.NewUnstartedServer(f.ts.Config.Handler)
	ts.Listener = stuckListener{Listener: ts.Listener, stuck: stuck, conns: conns}
	ts.Start()
	t.Cleanup(func() {
		ts.CloseClientConnections() // 막힌 쓰기를 깨운다 - 닫기가 쓰기 기한을 기다리지 않게
		ts.Close()
	})
	return ts, stuck, conns
}

// writer 는 그 기기의 열린 구독(kind)의 관문이 쓰는 중인가다(없으면 거짓).
func (f *streamFixture) writer(kind subKind, machine string) bool {
	h := f.e.srv.hub
	h.mu.Lock()
	defer h.mu.Unlock()
	for s := range h.subs {
		if s.kind == kind && s.owner.Machine == machine {
			s.gate.mu.Lock()
			defer s.gate.mu.Unlock()
			return s.gate.writing
		}
	}
	return false
}

// blocked 는 그 구독의 쓰기가 막혔다는 것이다: 더 낼 것이 없는데 300ms 넘게 쓰는 중이다.
func (f *streamFixture) blocked(t *testing.T, kind subKind, machine string) {
	t.Helper()
	waitFor(t, machine+" 의 쓰기", 5*time.Second, func() bool { return f.writer(kind, machine) })
	time.Sleep(300 * time.Millisecond)
	if !f.writer(kind, machine) {
		t.Fatalf("%s: 쓰기가 막히지 않았다 - 시험 장치가 안 섰다", machine)
	}
}

// 「이미 막힌 Flush」: 읽지 않는 피어(쓰기가 막힌 연결)에서 철회 → 두 경로 모두 처리기가 곧 반환한다(작별 없음 허용). 철회가 없으면 기기
// 스트림은 쓰기 기한 뒤 write 사유로 반환한다(TestDeviceStreamWriteDeadlineFreesTheHandler).
//
// ★ 「곧」은 걸린 시간의 위 문턱으로 재지 않는다(부하에서 늦음만으로 졌다). 쓰기 기한을 한 시간으로 두면 막힌 Flush 를 풀 것은 철회의
// 끊기뿐이라, 천장(streamWait) 안에 반환한 것 자체가 그 끊기가 풀었다는 것이다.
func TestFrameGateBlockedFlush(t *testing.T) {
	f := newStreamFixture(t, func(o *Options) { o.StreamWriteTimeout = time.Hour }, nil)
	ts, stuck := f.stuckServer(t)
	kim, code, body := f.dial(t, ts.URL, "/api/v1/stream", "Authorization", "Bearer "+f.kim)
	if code != http.StatusOK {
		t.Fatalf("스트림 %d %s", code, body)
	}
	kim.next(t, "ready", 2*time.Second)
	scr, code, body := f.dial(t, ts.URL, "/events", "Authorization", "Bearer "+f.lee)
	if code != http.StatusOK {
		t.Fatalf("/events %d %s", code, body)
	}
	scr.next(t, "성립 줄", 2*time.Second)
	stuck.Store(true)
	f.unblockOnCleanup(t, "m-kim", "m-lee")

	f.ring(t, f.kim2, "wake")
	f.blocked(t, subDevice, "m-kim")
	f.drainExits()
	f.revoke(t, "m-kim")
	f.exitOf(t, "/api/v1/stream", streamWait)

	testFrame(t, f.e.srv.hub)
	f.blocked(t, subScreen, "m-lee")
	f.revoke(t, "m-lee")
	f.exitOf(t, "/events", streamWait)
}

// 막힌 쓰기는 DB 자리 · 풀 연결을 쥐지 않는다(쪽을 메모리로 다 읽고 놓은 뒤에 쓴다) - 막힌 피어가 자리 수(2)만큼 있어도 다른 스트림의
// 새 알림은 곧 닿는다.
//
// ★ 「곧」은 걸린 시간의 위 문턱으로 재지 않는다(부하에서 늦음만으로 졌다). 쓰기 기한 · 자리 대기 기한을 한 시간으로 두면 막힌 쓰기가 자리를
// 쥐었을 때 그 자리를 풀 것이 없어 옆 스트림의 알림은 천장(streamWait) 안에 못 온다.
func TestBlockedWritersHoldNoDBSlot(t *testing.T) {
	f := newStreamFixture(t, func(o *Options) { o.StreamWriteTimeout = time.Hour }, func(e *env) { e.srv.streamBudget = time.Hour })
	ts, stuck := f.stuckServer(t)
	for _, tok := range []string{f.kim, f.kim} {
		d, code, body := f.dial(t, ts.URL, "/api/v1/stream", "Authorization", "Bearer "+tok)
		if code != http.StatusOK {
			t.Fatalf("스트림 %d %s", code, body)
		}
		d.next(t, "ready", 2*time.Second)
	}
	lee, _ := f.open(t, f.lee)
	stuck.Store(true)
	f.unblockOnCleanup(t, "m-kim")
	f.ring(t, f.kim2, "block")
	waitFor(t, "막힌 쓰기 둘", 3*time.Second, func() bool {
		h := f.e.srv.hub
		h.mu.Lock()
		defer h.mu.Unlock()
		n := 0
		for s := range h.subs {
			s.gate.mu.Lock()
			if s.owner.Machine == "m-kim" && s.gate.writing {
				n++
			}
			s.gate.mu.Unlock()
		}
		return n == 2
	})
	n := f.ring(t, f.lee, "free")
	if fr := lee.next(t, "막힌 피어 옆 스트림", streamWait); fr.id != fmt.Sprint(n) {
		t.Fatalf("막힌 피어 둘 옆의 새 알림 %q - %d 여야 한다", fr.raw, n)
	}
}

func TestDeviceStreamWriteDeadlineFreesTheHandler(t *testing.T) {
	f := newStreamFixture(t, func(o *Options) { o.StreamWriteTimeout = 300 * time.Millisecond }, nil)
	ts, stuck := f.stuckServer(t)
	kim, code, body := f.dial(t, ts.URL, "/api/v1/stream", "Authorization", "Bearer "+f.kim)
	if code != http.StatusOK {
		t.Fatalf("스트림 %d %s", code, body)
	}
	kim.next(t, "ready", 2*time.Second)
	stuck.Store(true)
	f.drainExits()
	f.ring(t, f.kim2, "wake")
	// 천장을 기본 쓰기 기한(10초)의 절반으로 둔다 - 옵션의 300ms 대신 기본값을 쓰면 천장 안에 못 돌아온다(걸린 시간의 위 문턱은 두지 않는다).
	f.exitOf(t, "/api/v1/stream", StreamWriteTimeoutDefault/2)
	if l := metricLine(f.metrics(t), `flightdeck_device_stream_closes_total{reason="write"}`); !strings.HasSuffix(l, " 1") {
		t.Fatalf("쓰기 닫힘 지표 = %q", l)
	}
}

// 상한: 서버 전체 자리는 끊겼으나 아직 반환 안 한 처리기까지 센다 - 차면 503 stream_full + Retry-After, 있던 스트림 영향 없음, 반환한 뒤에
// 자리가 난다. 드레인은 열린 스트림에 bye draining 을 낸다.
func TestDeviceStreamServerCapAndDrain(t *testing.T) {
	var armed atomic.Pointer[func()]
	f := newStreamFixture(t, func(o *Options) { o.DeviceStreamMax = 2 }, func(e *env) {
		e.srv.hub.gap = func() {
			if fn := armed.Swap(nil); fn != nil {
				(*fn)()
			}
		}
	})
	kim, _ := f.open(t, f.kim)
	lee, _ := f.open(t, f.lee)
	refused := func(what string) {
		t.Helper()
		req, _ := http.NewRequest(http.MethodGet, f.ts.URL+"/api/v1/stream", nil)
		req.Header.Set("Authorization", "Bearer "+f.kim2)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		if resp.StatusCode != http.StatusServiceUnavailable || resp.Header.Get("Retry-After") != "30" {
			t.Fatalf("%s: %d Retry-After %q", what, resp.StatusCode, resp.Header.Get("Retry-After"))
		}
	}
	refused("자리가 찼을 때")
	lee.quiet(t, "거절 뒤 있던 스트림", 100*time.Millisecond)

	release := make(chan struct{})
	var once sync.Once
	free := func() { once.Do(func() { close(release) }) }
	t.Cleanup(free) // 시험이 중간에 서도 멈춘 처리기를 풀어 서버 닫기가 안 걸리게
	hold := func() {
		f.e.srv.hub.End(store.CredentialEnd{Kind: store.EndMachine, ID: "m-kim", Reason: reasonEvicted})
		<-release
	}
	armed.Store(&hold)
	f.ring(t, f.kim2, "hold") // kim 의 스트림이 쓰다가 끼움에서 끊기고 반환을 멈춘다
	waitFor(t, "끊기고 멈춘 처리기", 2*time.Second, func() bool { return armed.Load() == nil })
	refused("끊겼으나 반환 안 한 처리기가 자리를 쥐었을 때")
	free()
	kim.end(t, "끊긴 kim", 2*time.Second)
	waitFor(t, "자리 반납", 2*time.Second, func() bool { return f.e.srv.hub.DeviceStreams() == 1 })
	k2, _ := f.open(t, f.kim2)
	if l := metricLine(f.metrics(t), `flightdeck_device_stream_refused_total{reason="full"}`); !strings.HasSuffix(l, " 2") {
		t.Fatalf("거절 지표 = %q", l)
	}

	f.e.srv.Drain()
	for _, d := range []*devStream{lee, k2} {
		if rest, _ := d.end(t, "드레인", 2*time.Second); byeOf(rest) != reasonDraining {
			t.Fatalf("드레인 작별 = %q", byeOf(rest))
		}
	}
}

// 허브의 종류 가르기와 상한(순수): Publish 는 화면에만, Wake 는 기기에만, 후보는 끊기만 받는다. 후보 상한 · 전체 자리는 집합 크기가 아니라
// 따로 센 수다. 기기 상한은 같은 계정 · 같은 기기만 밀고, 자리가 차면 아무도 안 민다.
func TestHubKindsAndLimits(t *testing.T) {
	h := NewHub(4)
	h.lim = hubLimits{devices: 3, candidates: 2, perDevice: 2}
	kim := StreamOwner{Account: "kim", Machine: "m-kim"}
	scr := h.Subscribe("", kim)
	cand, err := h.Candidate(kim)
	if err != nil {
		t.Fatal(err)
	}
	dev := func(o StreamOwner) *Sub {
		t.Helper()
		c, err := h.Candidate(o)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := h.Promote(c); err != nil {
			t.Fatal(err)
		}
		return c
	}
	d1 := dev(kim)
	testFrame(t, h)
	h.Wake([]string{"kim"}, time.Now())
	if len(scr.ch) != 1 || cand.ch != nil || d1.ch != nil || len(cand.wake) != 0 || len(d1.wake) != 1 || scr.wake != nil {
		t.Fatalf("종류 가르기: 화면 %d 후보 깨움 %d 기기 깨움 %d", len(scr.ch), len(cand.wake), len(d1.wake))
	}
	if h.Count() != 1 || h.DeviceStreams() != 1 || h.Dropped() != 0 {
		t.Fatalf("화면 %d 기기 자리 %d 버림 %d(화면 아닌 구독에 밀면 버림이 는다)", h.Count(), h.DeviceStreams(), h.Dropped())
	}
	if _, err := h.Candidate(kim); err != nil {
		t.Fatal(err)
	}
	if _, err := h.Candidate(kim); err != errStreamFull {
		t.Fatalf("후보 상한 넘김 = %v", err)
	}
	h.Unsubscribe(cand)
	d2 := dev(StreamOwner{Account: "kim", Machine: "m-other"})
	d3 := dev(kim) // 기기 상한 2 - 아직 안 민다
	select {
	case <-d1.Done():
		t.Fatal("상한 안에서 밀었다")
	default:
	}
	c4, _ := h.Candidate(kim)
	if _, err := h.Promote(c4); err != errStreamFull {
		t.Fatalf("전체 자리 3 이 찼는데 승격 = %v", err)
	}
	for _, s := range []*Sub{d1, d2, d3} {
		select {
		case <-s.Done():
			t.Fatal("자리가 찼을 때 밀었다")
		default:
		}
	}
	h.Unsubscribe(c4)
	h.End(store.CredentialEnd{Kind: store.EndMachine, ID: "m-other", Reason: store.EndRevoked})
	if h.DeviceStreams() != 3 {
		t.Fatalf("끊겼으나 반환 안 한 자리 = %d (3)", h.DeviceStreams())
	}
	c6, _ := h.Candidate(kim)
	if _, err := h.Promote(c6); err != errStreamFull {
		t.Fatalf("끊겼으나 반환 안 한 처리기가 자리를 쥐었는데 승격 = %v", err)
	}
	h.Unsubscribe(c6)
	h.Unsubscribe(d2)
	c5, _ := h.Candidate(kim)
	if n, err := h.Promote(c5); err != nil || n != 1 || d1.gate.ended() != reasonEvicted || d3.gate.ended() != "" {
		t.Fatalf("기기 상한 밀기 = %d %v (가장 오래된 d1 만)", n, err)
	}
}

// 쉬는 스트림은 풀 연결을 안 쥐고, 동시 깨움 20 에도 스트림 질의는 자리 수(2)를 넘지 않는다.
func TestDeviceStreamPoolAndFanout(t *testing.T) {
	f := newStreamFixture(t, nil, nil)
	inUse := f.e.st.DB().Stats().InUse
	var all []*devStream
	for i := range 5 {
		m := fmt.Sprintf("m-k%d", i)
		tok := f.e.device(m, "kim")
		for range 4 {
			d, _ := f.open(t, tok)
			all = append(all, d)
		}
	}
	if n := f.e.st.DB().Stats().InUse; n > inUse {
		t.Fatalf("쉬는 스트림 20 이 풀 연결을 쥐었다: %d → %d", inUse, n)
	}
	f.e.srv.streamPeak.Store(0)
	n := f.ring(t, f.kim, "fan")
	for i, d := range all {
		if fr := d.next(t, fmt.Sprintf("깨움 %d", i), 3*time.Second); fr.id != fmt.Sprint(n) {
			t.Fatalf("깨움 %d: %q", i, fr.raw)
		}
	}
	if p := f.e.srv.streamPeak.Load(); p < 1 || p > int32(StreamDBSlotsDefault) {
		t.Fatalf("동시 깨움 20 의 스트림 질의 최고 동시 수 %d (1..%d)", p, StreamDBSlotsDefault)
	}

}

// 두 SSE 경로 모두 유휴 ping 두 번을 지나 산다(기기는 ping 마다 재인가도 지난다).
func TestStreamsLiveThroughIdlePings(t *testing.T) {
	f := newStreamFixture(t, func(o *Options) { o.Heartbeat = 150 * time.Millisecond }, nil)
	dev, _ := f.open(t, f.kim)
	scr := f.screen(t, f.lee)
	for what, d := range map[string]*devStream{"기기": dev, "화면": scr} {
		pings := 0
		deadline := time.After(2 * time.Second)
		for pings < 2 {
			select {
			case fr, ok := <-d.frames:
				if !ok {
					t.Fatalf("%s: 유휴 중에 끝났다", what)
				}
				if fr.comment == "ping" || fr.comment == "heartbeat" {
					pings++
				}
			case <-deadline:
				t.Fatalf("%s: ping %d 번뿐", what, pings)
			}
		}
	}
}

// 재인가: 끊기 신호를 잃어도(억제) ping 의 재인가가 철회를 찾아 닫는다. 원장을 못 읽은 재인가가 두 번 잇달면 bye db. 마지막 성공 인가 뒤
// 데이터를 내는 시간의 상한은 프레임마다의 만기 검사가 잰다(stream_admit_test.go).
func TestDeviceStreamPingReauth(t *testing.T) {
	tap := &signalTap{}
	g := &stepGate{}
	beats := make(chan time.Time)
	f := newStreamFixture(t, func(o *Options) {
		o.Heartbeat = time.Hour // 박자는 시험이 beats 로 하나씩 일으킨다 - 데이터 프레임의 「인가가 낡았다」도 안 선다
		o.StreamWriteTimeout = 200 * time.Millisecond
		o.Authenticator = g
	}, func(e *env) {
		g.inner = auth.NewGate(auth.ModeTransition, sharedToken, e.st, nil)
		e.srv.dropSignal = tap.intercept
		e.srv.beats = beats
	})
	// beat 는 열린 스트림 하나에 박자 하나를 건넨다(받을 때까지 기다린다 - 받는 스트림이 하나뿐이라 그 스트림이 받았다).
	beat := func(what string) {
		t.Helper()
		select {
		case beats <- time.Now():
		case <-time.After(streamWait):
			t.Fatalf("%s: 박자를 받는 스트림이 없다", what)
		}
	}
	pingsOf := func(rest []devFrame) int {
		n := 0
		for _, fr := range rest {
			if fr.comment == "ping" {
				n++
			}
		}
		return n
	}
	kim, _ := f.open(t, f.kim)
	tap.set(func(sig store.CommitSignal) bool { return len(sig.Ends) > 0 })
	f.revoke(t, "m-kim")
	// 끊기 신호를 잃었으니 스트림을 닫을 것은 ping 재인가뿐이다. 철회 뒤 박자 하나만 일으키고 둘째는 안 준다 - 그 박자의 재인가가 철회를
	// 찾아야 닫힌다(걸린 시간을 재지 않는다).
	beat("철회 뒤 첫 박자")
	rest, _ := kim.end(t, "신호 잃은 철회", streamWait)
	if byeOf(rest) != store.EndRevoked || pingsOf(rest) != 1 {
		t.Fatalf("철회 뒤 박자 하나: 작별 %q ping %d - revoked · ping 하나여야 한다", byeOf(rest), pingsOf(rest))
	}
	tap.set(nil)

	lee, _ := f.open(t, f.lee)
	g.set(nil, func(req auth.Request, d auth.Decision) auth.Decision {
		if req.Authorization == "Bearer "+f.lee {
			return auth.Decision{Unavailable: true, Reason: "시험이 꾸민 원장 장애"}
		}
		return d
	})
	beat("원장 장애 첫 박자")
	beat("원장 장애 둘째 박자")
	rest, _ = lee.end(t, "재인가 두 번 실패", streamWait)
	g.set(nil, nil)
	if byeOf(rest) != reasonDB || pingsOf(rest) != 2 {
		t.Fatalf("재인가 두 번 실패: 작별 %q ping %d - db · ping 둘이어야 한다", byeOf(rest), pingsOf(rest))
	}
}

// TestResetCutsOnlyThatAccountsOpenStreams 는 암호 재설정이 그 계정의 열린 스트림(화면 세션의 /events · 기기의 /api/v1/stream)만 끊고
// 다른 계정의 것은 두는지, 그리고 Tx 가 마지막 걸음(새 화면 세션 넣기)에서 실패하면 아무것도 끊기지 않고 원장도 그대로인지 본다 - 기기
// 토큰 · 화면 세션 · 승인 대기 기기 코드 · 재설정 링크가 모두 살아 있어 같은 링크로 다시 하면 선다.
func TestResetCutsOnlyThatAccountsOpenStreams(t *testing.T) {
	f := newStreamFixture(t, nil, nil)
	ctx := context.Background()
	cookieOf := func(account string) string {
		req := httptest.NewRequest(http.MethodGet, "/events", nil)
		f.e.webSession(account)(req)
		return req.Header.Get("Cookie")
	}
	screenOf := func(cookie string) *devStream {
		d, code, body := f.dial(t, f.ts.URL, "/events", "Cookie", cookie)
		if code != http.StatusOK {
			t.Fatalf("/events %d %s", code, body)
		}
		d.next(t, "성립 줄", 2*time.Second)
		return d
	}
	kimScr, leeScr := screenOf(cookieOf("kim")), screenOf(cookieOf("lee"))
	kim, _ := f.open(t, f.kim)
	kim2, _ := f.open(t, f.kim2)
	lee, _ := f.open(t, f.lee)
	at := time.Now().UTC().Format("2006-01-02T15:04:05.000000Z")
	exp := time.Now().UTC().Add(time.Hour).Format("2006-01-02T15:04:05.000000Z")
	f.e.rawExec(`INSERT INTO device_code(code_hash, user_code, requested_name, requested_ip, requested_at, expires_at, approved_by, approved_at)
		VALUES (` + sqlLit("h-kim", "KKKK-KKKK", "x", "192.0.2.1", at, exp, "kim", at) + `)`)
	g, err := f.e.st.IssueResetLink(ctx, "kim", store.AccountActor(f.adminID), store.At(time.Now().UTC()))
	if err != nil {
		t.Fatal(err)
	}
	ledger := func() string {
		return f.e.rawCell(`SELECT concat_ws(' ', (SELECT count(*) FROM web_session WHERE account_id = 'kim'),
			(SELECT count(*) FROM machine WHERE revoked_at IS NOT NULL), (SELECT count(*) FROM device_code),
			(SELECT count(*) FROM password_reset), (SELECT coalesce(password_hash, '-') FROM account WHERE id = 'kim'),
			(SELECT count(*) FROM event WHERE kind = 'account.password_set'))`)
	}
	before := ledger()

	// 마지막 걸음이 실패하면 전부 되돌아간다.
	f.e.rawExec(`CREATE FUNCTION fd_test_refuse_session() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN
		RAISE EXCEPTION 'fd_test: 새 화면 세션 거절'; END $$`)
	f.e.rawExec(`CREATE TRIGGER fd_test_refuse_session BEFORE INSERT ON web_session FOR EACH ROW EXECUTE FUNCTION fd_test_refuse_session()`)
	if _, err := f.e.st.ConsumeReset(ctx, g.Token, "new-hash", "", store.At(time.Now().UTC())); err == nil {
		t.Fatal("새 화면 세션을 못 넣었는데 재설정이 섰다")
	}
	if got := ledger(); got != before {
		t.Fatalf("실패한 재설정이 원장을 바꿨다: %s → %s", before, got)
	}
	if n := f.e.rawCell(`SELECT count(*) FROM event WHERE kind = 'machine.revoke' AND payload::jsonb ->> 'tx' <> 'rolled_back'`); n != "0" {
		t.Fatalf("실패한 재설정의 machine.revoke 가 커밋으로 남았다(%s)", n)
	}
	for what, d := range map[string]*devStream{"kim 화면": kimScr, "kim 기기": kim, "kim 다른 기기": kim2} {
		d.quiet(t, "실패한 재설정 뒤 "+what, 100*time.Millisecond)
	}
	if w := f.e.do(http.MethodGet, dash, nil, bearer(f.kim)); w.Code != http.StatusOK {
		t.Fatalf("실패한 재설정 뒤 kim 기기 토큰 %d", w.Code)
	}
	if _, err := f.e.st.ResetView(ctx, g.Token, time.Now().UTC()); err != nil {
		t.Fatalf("실패한 재설정 뒤 링크: %v", err)
	}

	// 같은 링크로 다시 하면 서고, kim 의 스트림만 끊긴다.
	f.e.rawExec(`DROP TRIGGER fd_test_refuse_session ON web_session`)
	got, err := f.e.st.ConsumeReset(ctx, g.Token, "new-hash", "", store.At(time.Now().UTC()))
	if err != nil {
		t.Fatal(err)
	}
	if got.RevokedDevices != 2 || got.DroppedCodes != 1 {
		t.Fatalf("재설정이 기기 %d 대 · 코드 %d 개를 끝냈다 - 2 · 1 이어야 한다", got.RevokedDevices, got.DroppedCodes)
	}
	for what, d := range map[string]*devStream{"kim 기기": kim, "kim 다른 기기": kim2} {
		if rest, fin := d.end(t, what, streamWait); byeOf(rest) != store.EndRevoked || fin.err != io.EOF {
			t.Fatalf("%s: 작별 = %q 끝 = %v (철회 · 정상 EOF 여야 한다)", what, byeOf(rest), fin.err)
		}
	}
	if _, fin := kimScr.end(t, "kim 화면", streamWait); fin.err != io.EOF {
		t.Fatalf("kim 화면 스트림 끝 = %v (정상 EOF 여야 한다)", fin.err)
	}
	lee.quiet(t, "다른 계정의 기기", 100*time.Millisecond)
	leeScr.quiet(t, "다른 계정의 화면", 10*time.Millisecond)
	if w := f.e.do(http.MethodGet, dash, nil, bearer(f.kim)); w.Code != http.StatusUnauthorized {
		t.Fatalf("재설정 뒤 kim 기기 토큰 %d", w.Code)
	}
	if w := f.e.do(http.MethodGet, dash, nil, bearer(f.lee)); w.Code != http.StatusOK {
		t.Fatalf("kim 의 재설정 뒤 lee 기기 토큰 %d", w.Code)
	}
}
