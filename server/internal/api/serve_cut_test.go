package api

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// heldInflight 는 요청 하나를 받아 그 요청의 문맥이 끊길 때까지 기다리고, 끊긴 것을 알린(cut) 뒤 hold 가 닫힐 때까지 돌아오지
// 않는 핸들러다. 돌아올 때 returned 를 켠다.
type heldInflight struct {
	in, cut, hold chan struct{}
	once          sync.Once
	returned      atomic.Bool
}

func newHeldInflight() *heldInflight {
	return &heldInflight{in: make(chan struct{}), cut: make(chan struct{}), hold: make(chan struct{})}
}

func (h *heldInflight) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	h.once.Do(func() { close(h.in) })
	<-r.Context().Done()
	close(h.cut)
	<-h.hold
	h.returned.Store(true)
}
func (h *heldInflight) Drain() {}

// dyingListener 는 첫 연결을 받은 뒤 다음 Accept 에서 die 가 닫힐 때까지 기다렸다가 스스로 죽는 리스너다.
type dyingListener struct {
	net.Listener
	n   atomic.Int32
	die chan struct{}
}

func (l *dyingListener) Accept() (net.Conn, error) {
	if l.n.Add(1) == 1 {
		return l.Listener.Accept()
	}
	<-l.die
	return nil, errors.New("시험 리스너가 스스로 죽었다")
}

// serveHeld 는 h 를 붙인 Serve 를 띄우고 요청 하나를 보내, 핸들러가 그 요청을 받을 때까지 기다린다. Serve 의 결과는 served 로 온다.
func serveHeld(t *testing.T, ctx context.Context, ln net.Listener, h *heldInflight, logs *syncBuffer) (served chan error) {
	t.Helper()
	served = make(chan error, 1)
	addr := ln.Addr().String()
	go func() { served <- Serve(ctx, ln, h, slog.New(slog.NewJSONHandler(logs, nil))) }()
	go func() {
		if resp, err := http.Get("http://" + addr + "/held"); err == nil {
			resp.Body.Close()
		}
	}()
	select {
	case <-h.in:
	case <-time.After(30 * time.Second):
		t.Fatal("핸들러가 요청을 받지 않았다")
	}
	return served
}

// expectJoined 는 끊긴 핸들러가 붙들린 동안 Serve 가 돌아오지 않고, 놓은 뒤 돌아온 순간 핸들러가 이미 돌아와 있다는 단정이다.
// 놓기 전 짧게 지켜보는 동안 Serve 가 돌아오면 핸들러를 기다리지 않은 것이다(고친 코드는 그 동안 결코 돌아올 수 없다 - 핸들러가 붙들려
// 있다. 지켜보는 시간은 기다리지 않는 코드를 잡는 감도일 뿐이다).
func expectJoined(t *testing.T, h *heldInflight, served chan error) {
	t.Helper()
	select {
	case <-served:
		t.Fatal("끊긴 핸들러가 아직 도는데 Serve 가 돌아왔다 - 호출자가 원장을 닫은 뒤 핸들러가 쓴다")
	case <-time.After(300 * time.Millisecond):
	}
	close(h.hold)
	select {
	case <-served:
		if !h.returned.Load() {
			t.Fatal("Serve 가 돌아온 순간 핸들러가 아직 돌아오지 않았다")
		}
	case <-time.After(30 * time.Second):
		t.Fatal("핸들러를 놓았는데 Serve 가 돌아오지 않았다")
	}
}

// TestServeCutsInflightAtOnceWhenTheCallerSaysSo 는 ctx 를 ErrCutInflight 사유로 끊으면 Serve 가 유예(ShutdownGrace)를 주지 않고
// 요청 문맥을 곧바로 끊은 뒤, 핸들러가 돌아오기를 기다린다는 것이다(서버 잠금을 잃은 서버가 받은 요청으로 10초 더 쓰지 않게).
// 곧바로 끊지 않으면 핸들러는 유예가 다 지난 뒤(2단)에야 끊기고 「유예 안에 마무리를 못 했다」가 남는다.
func TestServeCutsInflightAtOnceWhenTheCallerSaysSo(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	logs := &syncBuffer{}
	h := newHeldInflight()
	ctx, cancel := context.WithCancelCause(context.Background())
	defer cancel(nil)
	served := serveHeld(t, ctx, ln, h, logs)
	cancel(fmt.Errorf("%w: 서버 잠금을 잃었다", ErrCutInflight))
	select {
	case <-h.cut:
	case <-time.After(2 * ShutdownGrace):
		t.Fatal("요청 문맥이 끊기지 않았다")
	}
	if hasLogMsg(t, logs, graceExceeded) {
		t.Fatal("유예를 다 쓴 뒤에야 끊었다 - 잠금 없는 서버가 그동안 받은 요청으로 쓴다")
	}
	expectJoined(t, h, served)
}

// TestServeJoinsInflightWhenTheListenerDies 는 리스너가 스스로 죽은 갈래에서도 Serve 가 요청 문맥을 끊고 핸들러가 돌아오기를
// 기다린다는 것이다. 앞 판은 Drain 만 하고 곧바로 돌아왔다.
func TestServeJoinsInflightWhenTheListenerDies(t *testing.T) {
	raw, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	ln := &dyingListener{Listener: raw, die: make(chan struct{})}
	logs := &syncBuffer{}
	h := newHeldInflight()
	served := serveHeld(t, context.Background(), ln, h, logs)
	close(ln.die)
	select {
	case <-h.cut:
	case <-time.After(30 * time.Second):
		t.Fatal("리스너가 죽었는데 요청 문맥이 끊기지 않았다")
	}
	expectJoined(t, h, served)
}
