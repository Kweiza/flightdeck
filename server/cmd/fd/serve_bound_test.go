package main

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"net"
	"net/netip"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/kweiza/flightdeck/internal/auth"
	"github.com/kweiza/flightdeck/internal/store"
	"github.com/kweiza/flightdeck/internal/store/storetest/freshstore"
)

// boundListener 는 묶인 주소만 지어낸 리스너다. 이름이 루프백 밖으로 풀리는 호스트를 시험 기계에서 못 만들어 Addr 만 바꿔 낸다.
type boundListener struct {
	addr   net.Addr
	closed bool
}

func (l *boundListener) Accept() (net.Conn, error) {
	return nil, errors.New("시험 리스너는 받지 않는다")
}
func (l *boundListener) Close() error   { l.closed = true; return nil }
func (l *boundListener) Addr() net.Addr { return l.addr }

func tcpAddr(s string) net.Addr { return net.TCPAddrFromAddrPort(netip.MustParseAddrPort(s)) }

// TestRefuseExposedListenerJudgesTheBoundAddress 는 기동 판정을 --addr 의 이름이 아니라 실제로 묶인 주소로 다시 재는가다.
// 재현: --addr localhost:7420 은 이름 판정을 지나지만, localhost 가 루프백 밖으로 풀리는 호스트에서는 리스너가 그 주소에 묶여
// 무인증 관리자 서버가 밖에서 듣는다.
func TestRefuseExposedListenerJudgesTheBoundAddress(t *testing.T) {
	off := authConfig{Mode: auth.ModeTransition, TLS: auth.TLSPolicy{Mode: auth.TLSOff}}
	cases := []struct {
		name     string
		bound    string
		ac       authConfig
		tokenSet bool
		refuse   bool
	}{
		{"루프백 v4 로 묶였다", "127.0.0.1:7420", off, false, false},
		{"루프백 v6 로 묶였다", "[::1]:7420", off, false, false},
		{"이름이 루프백 밖으로 풀렸다", "10.0.0.5:7420", off, false, true},
		{"모든 인터페이스", "[::]:7420", off, false, true},
		{"토큰이 있으면 이 판정의 몫이 아니다", "10.0.0.5:7420", off, true, false},
		{"accounts 는 무인증 주체가 없다", "10.0.0.5:7420", authConfig{Mode: auth.ModeAccounts, TLS: auth.TLSPolicy{Mode: auth.TLSProxy}}, false, false},
		// 묶인 주소로 듣는 주소 판정(JudgeBind)도 다시 잰다: off · accounts 의 이름(localhost)이 루프백 밖으로 풀렸으면 평문 bind 거절이다.
		{"accounts 의 이름이 루프백 밖으로 풀렸다", "10.0.0.5:7420", authConfig{Mode: auth.ModeAccounts, TLS: off.TLS}, true, true},
		{"accounts 의 이름이 루프백으로 풀렸다", "127.0.0.1:7420", authConfig{Mode: auth.ModeAccounts, TLS: off.TLS}, true, false},
	}
	for _, c := range cases {
		ln := &boundListener{addr: tcpAddr(c.bound)}
		err := refuseExposedListener(ln, c.ac, c.tokenSet)
		if (err != nil) != c.refuse {
			t.Errorf("%s: 거절 = %v, 기대 %v", c.name, err, c.refuse)
		}
		if ln.closed != c.refuse {
			t.Errorf("%s: 리스너 닫힘 = %v, 기대 %v - 거절한 리스너가 열린 채 남거나 통과한 것이 닫혔다", c.name, ln.closed, c.refuse)
		}
		if err != nil && !strings.Contains(err.Error(), c.bound) {
			t.Errorf("%s: 이유가 묶인 주소를 안 말한다(사람은 --addr 만 봤다): %v", c.name, err)
		}
	}
}

// TestServeRefusesWhenTheNameBindsOffLoopback 은 runServe 의 배선이다 - 이름 판정을 지난 --addr localhost 가 루프백 밖에 묶이면
// 요청을 받기 전에 리스너를 닫고 1 로 끝내며 배포도 안 남긴다. 순수 판정만 재면 runServe 가 그 판정을 안 불러도 초록이다.
func TestServeRefusesWhenTheNameBindsOffLoopback(t *testing.T) {
	ln := &boundListener{addr: tcpAddr("10.0.0.5:7420")}
	var gotAddr string
	prev := serveListen
	serveListen = func(_ context.Context, addr string, _ *slog.Logger) (net.Listener, error) {
		gotAddr = addr
		return ln, nil
	}
	t.Cleanup(func() { serveListen = prev })

	dir := t.TempDir()
	dbPath := freshstore.NewPostgres(t) // 운영과 같은 엔진의 지금 판 원장
	env := func(k string) (string, bool) {
		if k == "FD_LEDGER" {
			return filepath.Join(dir, "ledger"), true
		}
		return "", false
	}
	var logs bytes.Buffer
	log := slog.New(slog.NewJSONHandler(&logs, nil))

	if got := runServe(serveCtx(t, serveDeadline), []string{"--addr", "localhost:7420", "--db", dbPath}, env, log); got != 1 {
		t.Fatalf("루프백 밖에 묶인 무인증 서버인데 runServe 가 %d 를 냈다. 로그: %s", got, logs.String())
	}
	if gotAddr != "localhost:7420" {
		t.Fatalf("전제가 깨졌다 - 시험 리스너가 안 불렸다(%q). 로그: %s", gotAddr, logs.String())
	}
	if !ln.closed {
		t.Error("거절한 리스너를 안 닫았다")
	}
	if !strings.Contains(logs.String(), "묶인 주소로는 띄우지 않는다") {
		t.Errorf("거절 로그가 없다 - 다른 조기 반환이 1 을 냈을 수 있다. 로그: %s", logs.String())
	}
	st, err := store.Open(dbPath)
	if err != nil {
		t.Fatalf("DB 를 못 열었다: %v", err)
	}
	t.Cleanup(func() { st.Close() })
	evs, err := st.ListEvents(context.Background(), "server.deploy", time.Time{}, 10)
	if err != nil {
		t.Fatalf("ListEvents: %v", err)
	}
	if len(evs) != 0 {
		t.Fatalf("뜨지 않은 기동이 배포를 %d건 남겼다", len(evs))
	}
}
