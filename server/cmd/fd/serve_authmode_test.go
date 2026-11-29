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
