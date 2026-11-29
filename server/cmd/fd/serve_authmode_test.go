package main

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"net"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/kweiza/flightdeck/internal/auth"
	"github.com/kweiza/flightdeck/internal/store"
)

// TestServeKeepsTheAccountsStageAcrossRestarts 는 runServe 의 배선이다(결정 D2): FD_AUTH=accounts 로 뜬 기동이 포트를 연 뒤 원장에
// 표지를 남기고, 그 뒤 FD_AUTH 가 빠진 기동(빠른 시작 · 새 셸의 손 up)은 **포트를 열기 전에** 거절되며, FD_AUTH=transition 을 명시한
// 기동만 통과해 되돌리기 표지를 남긴다. 그 뒤의 빈 FD_AUTH 는 지금 동작이다. 순수 판정만 재면 runServe 가 그것을 안 불러도 초록이다.
func TestServeKeepsTheAccountsStageAcrossRestarts(t *testing.T) {
	dir := t.TempDir()
	dbPath := filepath.Join(dir, "fd.db")
	if err := store.Migrate(context.Background(), dbPath, nil); err != nil {
		t.Fatalf("DB 적용 실패: %v", err)
	}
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
		env := func(k string) (string, bool) {
			switch k {
			case "FD_LEDGER":
				return filepath.Join(dir, "ledger"), true
			case "FD_TOKEN":
				return "shared-for-bootstrap", true
			case "FD_AUTH":
				return fdAuth, set
			}
			return "", false
		}
		var logs bytes.Buffer
		code := runServe([]string{"--addr", "127.0.0.1:7420", "--db", dbPath}, env, slog.New(slog.NewJSONHandler(&logs, nil)))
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
	env := func(k string) (string, bool) {
		switch k {
		case "FD_LEDGER":
			return filepath.Join(filepath.Dir(dbPath), "ledger"), true
		case "FD_TOKEN":
			return "shared-for-bootstrap", true
		case "FD_AUTH":
			return fdAuth, true
		}
		return "", false
	}
	var logs bytes.Buffer
	code := runServe([]string{"--addr", "127.0.0.1:7420", "--db", dbPath}, env, slog.New(slog.NewJSONHandler(&logs, nil)))
	return code, logs.String()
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
// 바꾸면, 다음 빈 FD_AUTH 재기동이 그것을 따른다. runServe 배선 시험은 SQLite 원장이다(표지 저장은 store 의 두 엔진 시험이 잰다).
func TestServeWritesTheMarkerOnlyAfterTheBind(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "fd.db")
	if err := store.Migrate(context.Background(), dbPath, nil); err != nil {
		t.Fatalf("DB 적용 실패: %v", err)
	}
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
	dbPath := filepath.Join(t.TempDir(), "fd.db")
	if err := store.Migrate(context.Background(), dbPath, nil); err != nil {
		t.Fatalf("DB 적용 실패: %v", err)
	}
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
