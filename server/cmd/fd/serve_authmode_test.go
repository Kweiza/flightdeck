package main

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"net"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/kweiza/flightdeck/internal/api"
	"github.com/kweiza/flightdeck/internal/auth"
	"github.com/kweiza/flightdeck/internal/store"
	"github.com/kweiza/flightdeck/internal/store/storetest"
	"github.com/kweiza/flightdeck/internal/store/storetest/freshstore"
)

// TestServeKeepsTheAccountsStageAcrossRestarts 는 runServe 의 배선이다(결정 D2): FD_AUTH=accounts 로 뜬 기동이 포트를 연 뒤 원장에
// 표지를 남기고, 그 뒤 FD_AUTH 가 빠진 기동(빠른 시작 · 새 셸의 손 up)은 **포트를 열기 전에** 거절되며, FD_AUTH=transition 을 명시한
// 기동만 통과해 되돌리기 표지를 남긴다. 그 뒤의 빈 FD_AUTH 는 지금 동작이다. 순수 판정만 재면 runServe 가 그것을 안 불러도 초록이다.
func TestServeKeepsTheAccountsStageAcrossRestarts(t *testing.T) {
	dir := t.TempDir()
	dbPath := freshstore.NewPostgres(t) // 운영과 같은 엔진의 지금 판 원장
	listened := 0
	prev := serveListen
	serveListen = func(_ context.Context, addr string, _ *slog.Logger) (net.Listener, error) {
		listened++
		// 루프백에 묶인 척하되 받지 않는 리스너 - 표지를 적은 뒤 api.Serve 가 곧 끝난다.
		return &boundListener{addr: tcpAddr("127.0.0.1:7420")}, nil
	}
	t.Cleanup(func() { serveListen = prev })

	serve := func(fdAuth string, set bool) (int, string) {
		t.Helper()
		var logs bytes.Buffer
		code := runServe(serveCtx(t, serveDeadline), []string{"--addr", "127.0.0.1:7420", "--db", dbPath},
			serveTestEnv(filepath.Join(dir, "ledger"), fdAuth, set), slog.New(slog.NewJSONHandler(&logs, nil)))
		return code, logs.String()
	}
	last := func() string {
		t.Helper()
		st, err := store.Open(dbPath)
		if err != nil {
			t.Fatal(err)
		}
		defer st.Close()
		m, err := st.LastAuthMode(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		return m
	}

	// 표지 전 빈 FD_AUTH 는 지금 동작 - 포트까지 가고 표지를 안 적는다.
	if _, logs := serve("", false); listened != 1 || last() != "" {
		t.Fatalf("표지 전 빈 FD_AUTH: 포트 %d회 · 표지 %q (1 · 빈 글). 로그: %s", listened, last(), logs)
	}
	// accounts 로 좁힌다 - 포트를 연 뒤 표지가 선다.
	if _, logs := serve("accounts", true); listened != 2 || last() != "accounts" {
		t.Fatalf("accounts 기동: 포트 %d회 · 표지 %q (2 · accounts). 로그: %s", listened, last(), logs)
	}
	// 새 셸에서 FD_AUTH 없이 - 포트를 열기 전에 거절한다. 빈 글로 준 칸(compose 의 ${FD_AUTH:-})도 같다.
	for _, c := range []struct {
		v   string
		set bool
	}{{"", false}, {"", true}, {"  ", true}} {
		code, logs := serve(c.v, c.set)
		if code != 1 || listened != 2 || !strings.Contains(logs, "계정 단계로 좁힌 원장을 FD_AUTH 없이 띄우지 않는다") {
			t.Fatalf("좁힌 원장의 빈 FD_AUTH(%q set=%v) 가 떴다: 종료 %d · 포트 %d회. 로그: %s", c.v, c.set, code, listened, logs)
		}
	}
	// 명시한 transition 만 되돌린다 - 포트까지 가고 되돌리기 표지를 적는다.
	if _, logs := serve("transition", true); listened != 3 || last() != "transition" || !strings.Contains(logs, "인증 단계를 되돌린다") {
		t.Fatalf("transition 명시: 포트 %d회 · 표지 %q (3 · transition). 로그: %s", listened, last(), logs)
	}
	if _, logs := serve("", false); listened != 4 {
		t.Fatalf("되돌린 뒤 빈 FD_AUTH 가 막혔다: 포트 %d회. 로그: %s", listened, logs)
	}
}

// failingModeStore 는 표지를 못 읽거나 못 적는 원장이다.
type failingModeStore struct{ readErr, writeErr error }

func (f failingModeStore) LastAuthMode(context.Context) (string, error) { return "", f.readErr }
func (f failingModeStore) NoteAuthMode(context.Context, string) error   { return f.writeErr }

// TestLedgerModeFailsClosed 는 표지를 못 읽으면 뜨지 않고, 적어야 할 표지를 못 적어도 뜨지 않는다는 것이다 - 모르는 채 뜨면 좁힌
// 원장이 빈 FD_AUTH 로 transition 에 뜬다.
func TestLedgerModeFailsClosed(t *testing.T) {
	log := slog.New(slog.NewTextHandler(&bytes.Buffer{}, nil))
	boom := errors.New("원장에 못 붙었다")
	if _, ok := gateLedgerMode(context.Background(), failingModeStore{readErr: boom}, authConfig{Mode: auth.ModeTransition}, log); ok {
		t.Fatal("표지를 못 읽었는데 뜬다")
	}
	if noteLedgerMode(context.Background(), failingModeStore{writeErr: boom}, auth.ModeAccounts, log) {
		t.Fatal("표지를 못 적었는데 뜬다")
	}
	if !noteLedgerMode(context.Background(), failingModeStore{writeErr: boom}, "", log) {
		t.Fatal("적을 표지가 없는데 쓰기 실패로 막았다")
	}
}

// serveOnce 는 dbPath 원장으로 runServe 를 한 번 돌린다(FD_AUTH=fdAuth 명시). listen 이 serveListen 자리를 대신한다.
func serveOnce(t *testing.T, dbPath, fdAuth string, listen func(context.Context, string, *slog.Logger) (net.Listener, error)) (int, string) {
	t.Helper()
	prev := serveListen
	serveListen = listen
	t.Cleanup(func() { serveListen = prev })
	var logs bytes.Buffer
	code := runServe(serveCtx(t, serveDeadline), []string{"--addr", "127.0.0.1:7420", "--db", dbPath},
		serveTestEnv(t.TempDir(), fdAuth, true), slog.New(slog.NewJSONHandler(&logs, nil)))
	return code, logs.String()
}

// serveTestEnv 는 runServe 시험의 환경이다: 원장 백업 자리 ledger, 공유 토큰, FD_AUTH=fdAuth(set 이 거짓이면 없는 칸).
func serveTestEnv(ledger, fdAuth string, set bool) func(string) (string, bool) {
	return func(k string) (string, bool) {
		switch k {
		case "FD_LEDGER":
			return ledger, true
		case "FD_TOKEN":
			return "shared-for-bootstrap", true
		case "FD_AUTH":
			return fdAuth, set
		}
		return "", false
	}
}

// heldLogHandler 는 원장 백업 회차의 로그 줄(「판단 원장 백업…」)에서 release 가 닫힐 때까지 그 작업을 붙든다. 처음 붙든 때 entered 를
// 닫는다. 「남은 뒤 작업」 예산 경고 줄이 오면 그 줄을 slow 로 한 번 넘긴다.
type heldLogHandler struct {
	slog.Handler
	entered, release chan struct{}
	slow             chan slog.Record
	once, slowOnce   *sync.Once
}

func (h heldLogHandler) Handle(ctx context.Context, r slog.Record) error {
	switch {
	case strings.HasPrefix(r.Message, "판단 원장 백업"):
		h.once.Do(func() { close(h.entered) })
		<-h.release
	case strings.HasPrefix(r.Message, "종료 예산을 넘겼다 - 남은 뒤 작업"):
		h.slowOnce.Do(func() { h.slow <- r.Clone() })
	}
	return h.Handler.Handle(ctx, r)
}
func (h heldLogHandler) WithAttrs(as []slog.Attr) slog.Handler {
	h.Handler = h.Handler.WithAttrs(as)
	return h
}
func (h heldLogHandler) WithGroup(name string) slog.Handler {
	h.Handler = h.Handler.WithGroup(name)
	return h
}

// dieListener 는 루프백에 묶인 척하고 die 가 닫히면 스스로 죽는 리스너다(받는 연결은 없다).
type dieListener struct {
	addr net.Addr
	die  chan struct{}
	once sync.Once
}

func (l *dieListener) Accept() (net.Conn, error) {
	<-l.die
	return nil, errors.New("시험 리스너가 스스로 죽었다")
}
func (l *dieListener) Close() error   { l.once.Do(func() { close(l.die) }); return nil }
func (l *dieListener) Addr() net.Addr { return l.addr }

// eventLog 는 사건의 순서다.
type eventLog struct {
	mu sync.Mutex
	ev []string
}

func (e *eventLog) add(s string) { e.mu.Lock(); e.ev = append(e.ev, s); e.mu.Unlock() }
func (e *eventLog) index(s string) int {
	e.mu.Lock()
	defer e.mu.Unlock()
	return slices.Index(e.ev, s)
}

// TestServeReapsItsBackgroundJobsBeforeReturning 은 runServe 가 자기가 띄운 뒤 작업(원장 백업 · 계획기)을 거두고, 그 뒤에야 서버
// 잠금을 놓고 돌아온다는 것이다. 바깥 ctx 는 끝나지 않는다 - 리스너가 스스로 죽는 갈래다(그때 작업을 따로 끊지 않으면 영영 돈다).
// 모든 판정은 사건으로 한다: 원장 백업이 첫 회차 로그에 붙들림 → 리스너가 죽음 → runServe 가 예산을 넘겨 남은 작업을 알림(놓기 전에
// 돌아오면 작업을 남긴 채 돌아온 것이다) → 놓음 → 「작업 둘 종료 → 잠금 놓음 → 반환」 순서. 시간 상한은 시험이 멈췄을 때만 쓴다.
func TestServeReapsItsBackgroundJobsBeforeReturning(t *testing.T) {
	dbPath := freshstore.NewPostgres(t)
	ln := &dieListener{addr: tcpAddr("127.0.0.1:7420"), die: make(chan struct{})}
	prev := serveListen
	serveListen = func(context.Context, string, *slog.Logger) (net.Listener, error) { return ln, nil }
	t.Cleanup(func() { serveListen = prev })
	ev := &eventLog{}
	prevExited, prevReleased, prevBudget := serveJobExited, serveLockReleased, serveReapBudget
	serveJobExited = func(name string) { ev.add("exit:" + name) }
	serveLockReleased = func() { ev.add("lock-released") }
	serveReapBudget = 0
	t.Cleanup(func() { serveJobExited, serveLockReleased, serveReapBudget = prevExited, prevReleased, prevBudget })

	h := heldLogHandler{Handler: slog.NewJSONHandler(&lockedBuf{}, nil), entered: make(chan struct{}), release: make(chan struct{}),
		slow: make(chan slog.Record, 1), once: &sync.Once{}, slowOnce: &sync.Once{}}
	var releaseOnce sync.Once
	release := func() { releaseOnce.Do(func() { close(h.release) }) }
	t.Cleanup(release) // 빨간 갈래에서 붙든 작업을 풀어 준다
	ended := make(chan int, 1)
	go func() {
		code := runServe(serveCtx(t, serveDeadline), []string{"--addr", "127.0.0.1:7420", "--db", dbPath},
			serveTestEnv(t.TempDir(), "transition", true), slog.New(h))
		ev.add("returned")
		ended <- code
	}()
	const stuck = 30 * time.Second
	select {
	case <-h.entered:
	case code := <-ended:
		t.Fatalf("원장 백업이 첫 회차에 닿기 전에 runServe 가 %d 로 끝났다", code)
	case <-time.After(stuck):
		t.Fatal("원장 백업 작업이 첫 회차 로그에 닿지 않았다")
	}
	ln.Close() // 리스너가 스스로 죽는다 - 바깥 ctx 는 살아 있다
	select {
	case code := <-ended:
		t.Fatalf("원장 백업 작업이 붙들린 채 runServe 가 %d 로 돌아왔다 - 띄운 작업을 거두지 않는다. 사건: %v", code, ev.ev)
	case r := <-h.slow:
		var running string
		r.Attrs(func(a slog.Attr) bool {
			if a.Key == "running" {
				running = a.Value.String()
			}
			return true
		})
		if !strings.Contains(running, "ledger-backup") {
			t.Fatalf("예산을 넘긴 때 남은 작업 = %s (ledger-backup 이 있어야 한다)", running)
		}
	case <-time.After(stuck):
		t.Fatal("runServe 가 예산을 넘겼다고 남은 작업을 알리지 않았다")
	}
	release()
	select {
	case <-ended:
	case <-time.After(stuck):
		t.Fatal("붙든 작업을 놓았는데 runServe 가 돌아오지 않았다")
	}
	backup, planner, released, returned := ev.index("exit:ledger-backup"), ev.index("exit:planner"), ev.index("lock-released"), ev.index("returned")
	if backup < 0 || planner < 0 || released < 0 || backup > released || planner > released || released > returned {
		t.Fatalf("사건 순서가 「작업 둘 종료 → 잠금 놓음 → 반환」이 아니다: %v", ev.ev)
	}
}

func lastAuthModeOf(t *testing.T, dbPath string) string {
	t.Helper()
	st, err := store.Open(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	m, err := st.LastAuthMode(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	return m
}

// TestServeWritesTheMarkerOnlyAfterTheBind 는 「표지는 포트를 연 뒤 적는다」의 배선이다: 포트를 못 연 accounts 기동은 원장의
// 단계를 바꾸지 않는다. 표지 쓰기를 판정 바로 뒤(포트 앞)로 옮기면 빨갛다 - 같은 원장에 물린 포트로 뜨려던 둘째 기동이 표지를
// 바꾸면, 다음 빈 FD_AUTH 재기동이 그것을 따른다. runServe 배선 시험은 운영과 같은 Postgres 원장이다(표지 저장은 store 시험이 잰다).
func TestServeWritesTheMarkerOnlyAfterTheBind(t *testing.T) {
	dbPath := freshstore.NewPostgres(t)
	refused := func(context.Context, string, *slog.Logger) (net.Listener, error) {
		return nil, errors.New("address already in use")
	}
	if code, logs := serveOnce(t, dbPath, "accounts", refused); code != 1 || lastAuthModeOf(t, dbPath) != "" {
		t.Fatalf("포트를 못 연 accounts 기동: 종료 %d · 표지 %q (1 · 빈 글). 로그: %s", code, lastAuthModeOf(t, dbPath), logs)
	}
}

// TestServeRefusesASecondServerOnTheSameLedger 는 서버 잠금의 배선이다: 같은 원장의 서버 잠금을 다른 프로세스(여기서는 따로 연
// Store)가 쥐고 있으면 runServe 는 표지 판정 · 포트에 닿기 전에 선다 - 표지를 읽고 쓰는 사이에 다른 기동이 낄 틈이 없다. 쥔 쪽이
// 놓으면 같은 기동이 뜬다.
func TestServeRefusesASecondServerOnTheSameLedger(t *testing.T) {
	dbPath := freshstore.NewPostgres(t)
	prevWait := serveLockWait
	serveLockWait = 100 * time.Millisecond
	t.Cleanup(func() { serveLockWait = prevWait })
	other, err := store.Open(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer other.Close()
	held, err := other.HoldServerLock(context.Background(), 0)
	if err != nil {
		t.Fatal(err)
	}
	listened := 0
	listen := func(context.Context, string, *slog.Logger) (net.Listener, error) {
		listened++
		return &boundListener{addr: tcpAddr("127.0.0.1:7420")}, nil
	}
	code, logs := serveOnce(t, dbPath, "accounts", listen)
	if code != 1 || listened != 0 || lastAuthModeOf(t, dbPath) != "" || !strings.Contains(logs, "서버 잠금을 못 잡아") {
		t.Fatalf("같은 원장에 둘째 서버: 종료 %d · 포트 %d회 · 표지 %q (1 · 0 · 빈 글). 로그: %s", code, listened, lastAuthModeOf(t, dbPath), logs)
	}
	held.Release()
	if code, logs := serveOnce(t, dbPath, "accounts", listen); listened != 1 || lastAuthModeOf(t, dbPath) != "accounts" {
		t.Fatalf("잠금을 놓은 뒤 기동: 종료 %d · 포트 %d회 · 표지 %q (1회 · accounts). 로그: %s", code, listened, lastAuthModeOf(t, dbPath), logs)
	}
}

// fakeHeldLock 은 serveUnderLock 시험의 잠금이다 - lose 가 잃게 한다.
type fakeHeldLock struct {
	lost chan struct{}
	err  error
}

func (l *fakeHeldLock) Lost() <-chan struct{} { return l.lost }
func (l *fakeHeldLock) Err() error {
	select {
	case <-l.lost:
		return l.err
	default:
		return nil
	}
}
func (l *fakeHeldLock) lose(err error) { l.err = err; close(l.lost) }

// TestServeStopsWhenTheServerLockIsLost 는 서버 잠금을 잃은 서버의 배선이다(serveUnderLock): 잃으면 요청 받기(run)의 문맥이 끝나고,
// 사유가 로그 한 줄에 남으며, run 이 0 을 내도 종료 코드는 1 이다. 잃지 않으면 run 의 코드 그대로다. 잠금을 실제로 잃는 갈래(잠금
// 연결 끊기)는 store 의 TestServerLockIsLostWhenItsConnectionDies 가 잰다.
func TestServeStopsWhenTheServerLockIsLost(t *testing.T) {
	var buf bytes.Buffer
	log := slog.New(slog.NewTextHandler(&buf, nil))
	lock := &fakeHeldLock{lost: make(chan struct{})}
	ended := make(chan int, 1)
	go func() {
		ended <- serveUnderLock(context.Background(), lock, log, func(ctx context.Context) int {
			select {
			case <-ctx.Done():
				return 0 // 드레인 뒤 정상 종료처럼 돌아온다
			case <-time.After(5 * time.Second):
				return 7
			}
		})
	}()
	lock.lose(errors.New("서버 잠금을 다시 재지 못했다(연결이 끊겼다)"))
	select {
	case code := <-ended:
		if code != 1 || !strings.Contains(buf.String(), "서버 잠금을 잃어") || !strings.Contains(buf.String(), "연결이 끊겼다") {
			t.Fatalf("잠금을 잃은 서버: 종료 %d (1) · 로그 %s", code, buf.String())
		}
	case <-time.After(3 * time.Second):
		t.Fatal("잠금을 잃었는데 서버 문맥이 끝나지 않았다 - 잠금 없이 요청을 계속 받는다")
	}
	kept := &fakeHeldLock{lost: make(chan struct{})}
	if code := serveUnderLock(context.Background(), kept, log, func(context.Context) int { return 0 }); code != 0 {
		t.Fatalf("잠금을 쥔 채 정상 종료한 서버의 코드 = %d (0)", code)
	}
}

// lostLogHandler 는 「서버 잠금을 잃어」 줄에서 release 가 닫힐 때까지 쓰는 쪽을 붙든다. 처음 붙든 때 entered 를 닫고, 그 줄의 수를 센다.
type lostLogHandler struct {
	slog.Handler
	entered, release chan struct{}
	once             *sync.Once
	n                *atomic.Int32
}

func (h lostLogHandler) Handle(ctx context.Context, r slog.Record) error {
	if strings.Contains(r.Message, "서버 잠금을 잃어") {
		h.n.Add(1)
		h.once.Do(func() { close(h.entered) })
		<-h.release
	}
	return h.Handler.Handle(ctx, r)
}
func (h lostLogHandler) WithAttrs(as []slog.Attr) slog.Handler {
	h.Handler = h.Handler.WithAttrs(as)
	return h
}
func (h lostLogHandler) WithGroup(name string) slog.Handler {
	h.Handler = h.Handler.WithGroup(name)
	return h
}

// TestServeUnderLockLogsTheLossOnceBeforeReturning 은 잠금 상실의 기록이 serveUnderLock 이 돌아오기 전에 끝나고(지킴이를 거둔 뒤
// 이 함수가 쓴다 - 돌아온 뒤 로거에 쓰는 고루틴이 없다), 종료와 잃음이 함께 준비돼도 사유가 정확히 한 번 남으며, 요청 받기의 문맥이
// api.ErrCutInflight 사유로 끊긴다는 것이다(받은 요청도 유예 없이 끊는다). 순서는 사건으로 정한다: 바깥 ctx 가 먼저 끝나고(지킴이는
// 종료를 고른다), 그 뒤 run 이 돌아오기 전에 잠금을 잃는다 - 지킴이가 로그를 쓰던 앞 판은 이때 사유를 빠뜨렸다.
func TestServeUnderLockLogsTheLossOnceBeforeReturning(t *testing.T) {
	var buf bytes.Buffer // 잠그지 않는다 - 돌아온 뒤 누가 쓰면 -race 가 잡는다
	h := lostLogHandler{Handler: slog.NewTextHandler(&buf, nil), entered: make(chan struct{}), release: make(chan struct{}),
		once: &sync.Once{}, n: &atomic.Int32{}}
	var releaseOnce sync.Once
	release := func() { releaseOnce.Do(func() { close(h.release) }) }
	t.Cleanup(release)

	// 잃음이 지킴이에 닿는 갈래: run 이 끊긴 사유를 잰다.
	lock := &fakeHeldLock{lost: make(chan struct{})}
	cause := make(chan error, 1)
	ended := make(chan int, 1)
	go func() {
		ended <- serveUnderLock(context.Background(), lock, slog.New(h), func(ctx context.Context) int {
			<-ctx.Done()
			cause <- context.Cause(ctx)
			return 0
		})
	}()
	lock.lose(errors.New("연결이 끊겼다"))
	const stuck = 30 * time.Second
	select {
	case err := <-cause:
		if !errors.Is(err, api.ErrCutInflight) {
			t.Fatalf("잠금을 잃은 요청 받기의 문맥 사유 = %v (api.ErrCutInflight 를 싣는다)", err)
		}
	case <-time.After(stuck):
		t.Fatal("잠금을 잃었는데 요청 받기의 문맥이 안 끊겼다 - 끊기 전에 로그에 붙들렸다(취소가 로그보다 먼저여야 한다)")
	}
	select {
	case <-h.entered:
	case <-time.After(stuck):
		t.Fatal("잠금 상실이 기록되지 않았다")
	}
	select {
	case code := <-ended:
		t.Fatalf("잠금 상실 기록이 끝나기 전에 serveUnderLock 이 %d 로 돌아왔다", code)
	default:
	}
	release()
	var code int
	select {
	case code = <-ended:
	case <-time.After(stuck):
		t.Fatal("serveUnderLock 이 돌아오지 않았다")
	}
	if code != 1 || h.n.Load() != 1 || !strings.Contains(buf.String(), "연결이 끊겼다") {
		t.Fatalf("잠금을 잃은 서버: 종료 %d (1) · 상실 줄 %d (1) · 로그 %s", code, h.n.Load(), buf.String())
	}

	// 종료가 먼저 준비되고 그 뒤에 잃는 갈래: 사유가 빠지지 않는다.
	buf.Reset()
	h.n.Store(0)
	lock2 := &fakeHeldLock{lost: make(chan struct{})}
	parent, cancel := context.WithCancel(context.Background())
	sawDone := make(chan struct{})
	lostNow := make(chan struct{})
	go func() {
		ended <- serveUnderLock(parent, lock2, slog.New(h), func(ctx context.Context) int {
			<-ctx.Done()
			close(sawDone)
			<-lostNow
			return 0
		})
	}()
	cancel()
	<-sawDone
	lock2.lose(errors.New("종료 중에 잃었다"))
	close(lostNow)
	select {
	case code = <-ended:
	case <-time.After(stuck):
		t.Fatal("serveUnderLock 이 돌아오지 않았다")
	}
	if code != 1 || h.n.Load() != 1 || !strings.Contains(buf.String(), "종료 중에 잃었다") {
		t.Fatalf("종료와 함께 잃은 서버: 종료 %d (1) · 상실 줄 %d (1) · 로그 %s", code, h.n.Load(), buf.String())
	}
}

// lockedBuf 는 여러 고루틴이 쓰는 로그 버퍼다.
type lockedBuf struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (w *lockedBuf) Write(p []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.b.Write(p)
}
func (w *lockedBuf) String() string { w.mu.Lock(); defer w.mu.Unlock(); return w.b.String() }

// TestServeGoesDownWhenItLosesTheServerLock 는 서버 잠금을 잃는 갈래의 runServe 배선이다(Postgres 원장): 뜬 서버의 원장 연결을 모두
// 끊으면(DB 재시작 꼴 - 잠금 연결도 끊겨 잠금이 사라진다) 서버가 사유를 로그에 남기고 1 로 내려간다. serveUnderLock 을 안 거치면
// 서버는 잠금 없이 계속 돈다.
func TestServeGoesDownWhenItLosesTheServerLock(t *testing.T) {
	dsn := storetest.NewBare(t, "")
	if err := store.Migrate(context.Background(), dsn, nil); err != nil {
		t.Fatalf("이전 실행기: %v", err)
	}
	prevCheck := store.ServerLockCheck
	store.ServerLockCheck = 50 * time.Millisecond
	t.Cleanup(func() { store.ServerLockCheck = prevCheck })
	bound := make(chan net.Addr, 1)
	prev := serveListen
	serveListen = func(context.Context, string, *slog.Logger) (net.Listener, error) {
		ln, err := net.Listen("tcp", "127.0.0.1:0")
		if err == nil {
			bound <- ln.Addr()
		}
		return ln, err
	}
	t.Cleanup(func() { serveListen = prev })
	ledger := t.TempDir()
	env := func(k string) (string, bool) {
		switch k {
		case "FD_LEDGER":
			return ledger, true
		case "FD_TOKEN":
			return "shared-for-bootstrap", true
		case "FD_AUTH":
			return "transition", true
		}
		return "", false
	}
	logs := &lockedBuf{}
	ended := make(chan int, 1)
	ctx := serveCtx(t, serveDeadline)
	go func() {
		ended <- runServe(ctx, []string{"--addr", "127.0.0.1:7420", "--db", dsn}, env, slog.New(slog.NewJSONHandler(logs, nil)))
	}()
	select {
	case <-bound:
	case code := <-ended:
		t.Fatalf("서버가 뜨기 전에 %d 로 끝났다: %s", code, logs.String())
	case <-time.After(30 * time.Second):
		t.Fatalf("서버가 뜨지 않았다: %s", logs.String())
	}
	time.Sleep(5 * store.ServerLockCheck)
	select {
	case code := <-ended:
		t.Fatalf("잠금을 쥔 서버가 %d 로 내려갔다: %s", code, logs.String())
	default:
	}
	storetest.CutConnections(t, dsn)
	select {
	case code := <-ended:
		if code != 1 || !strings.Contains(logs.String(), "서버 잠금을 잃어") {
			t.Fatalf("잠금을 잃은 서버: 종료 %d (1) · 로그 %s", code, logs.String())
		}
	case <-time.After(15 * time.Second):
		t.Fatalf("원장 연결이 끊겨 잠금을 잃었는데 서버가 내려가지 않았다: %s", logs.String())
	}
}
