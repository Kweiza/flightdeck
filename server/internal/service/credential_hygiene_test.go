package service

import (
	"context"
	"sync/atomic"
	"testing"
	"time"

	"github.com/kweiza/flightdeck/internal/auth"
	"github.com/kweiza/flightdeck/internal/store"
)

// 자격증명 위생(credential_hygiene.go)의 시험: 게이트를 지난 주체만 모음에 남고, 간격마다 가장 늦은 인증 시각이 원장에 한 번 쓰이며,
// 못 쓴 모음은 다음 회차로 넘어간다.

func TestSeenMarkOfOnlyAccountCredentials(t *testing.T) {
	for _, c := range []struct {
		p    auth.Principal
		want bool
	}{
		{auth.Principal{Kind: auth.KindDevice, MachineID: "m", DeviceToken: "h"}, true},
		{auth.Principal{Kind: auth.KindDevice, MachineID: "m"}, false},
		{auth.Principal{Kind: auth.KindDevice, DeviceToken: "h"}, false},
		{auth.Principal{Kind: auth.KindWeb, WebSession: "s"}, true},
		{auth.Principal{Kind: auth.KindWeb}, false},
		{auth.Principal{Kind: auth.KindShared, MachineID: "m", DeviceToken: "h", WebSession: "s"}, false},
		{auth.Principal{Kind: auth.KindAnonymous}, false},
		{auth.Principal{Kind: auth.KindBootstrap}, false},
	} {
		if _, ok := seenMarkOf(c.p); ok != c.want {
			t.Errorf("%+v: %v - %v 이어야 한다", c.p, ok, c.want)
		}
	}
}

func TestSeenLogKeepsLatestAndRestoreLosesNothingNewer(t *testing.T) {
	l := newSeenLog()
	k := seenKey{kind: store.SeenWebSession, id: "s"}
	t0 := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	l.note(k, t0.Add(2*time.Second))
	l.note(k, t0.Add(time.Second)) // 늦게 도착한 옛 시각은 안 이긴다
	got := l.take()
	if len(got) != 1 || !got[0].At.Equal(t0.Add(2*time.Second)) {
		t.Fatalf("모음 %+v", got)
	}
	if again := l.take(); len(again) != 0 {
		t.Fatalf("비운 모음이 다시 냈다 %+v", again)
	}
	// 쓰기가 실패한 사이 더 늦은 요청이 왔으면 되돌림이 그것을 덮지 않는다.
	l.note(k, t0.Add(5*time.Second))
	l.restore(got)
	if back := l.take(); len(back) != 1 || !back[0].At.Equal(t0.Add(5*time.Second)) {
		t.Fatalf("되돌린 모음 %+v", back)
	}
}

func TestFlushSeenWritesLatestAuthTime(t *testing.T) {
	clock := &atomic.Pointer[time.Time]{}
	t0 := time.Date(2026, 1, 1, 0, 10, 0, 0, time.UTC)
	clock.Store(&t0)
	svc, st := newSvc(t, WithClock(func() time.Time { return *clock.Load() }))
	at := "'2026-01-01T00:00:00.000000Z'"
	rawExec(t, st,
		`INSERT INTO account(id, login, display_name, role, created_at) VALUES ('a', 'a', 'a', 'member', `+at+`)`,
		`INSERT INTO machine(id, hostname, first_seen, last_seen, account_id, name, token_hash) VALUES ('m-a', 'm-a', `+at+`, `+at+`, 'a', 'm-a', 'h-a')`,
		`INSERT INTO web_session(id_hash, account_id, created_at, expires_at, last_seen_at) VALUES ('s-a', 'a', `+at+`, '2026-01-02T00:00:00.000000Z', `+at+`)`)

	dev := auth.Principal{Kind: auth.KindDevice, AccountID: "a", MachineID: "m-a", DeviceToken: "h-a"}
	web := auth.Principal{Kind: auth.KindWeb, AccountID: "a", WebSession: "s-a"}
	svc.NoteSeen(dev)
	t1 := t0.Add(7 * time.Second)
	clock.Store(&t1)
	svc.NoteSeen(dev)
	svc.NoteSeen(web)
	svc.NoteSeen(auth.Principal{Kind: auth.KindShared, Role: auth.RoleAdmin})
	// 원장에는 아직 안 갔다 - 쓰기는 회차의 일이다.
	if v := rawOne(t, st, `SELECT last_seen FROM machine WHERE id = 'm-a'`); v != "2026-01-01T00:00:00.000000Z" {
		t.Fatalf("회차 앞에 원장에 썼다: %s", v)
	}
	svc.flushSeen(context.Background())
	want := "2026-01-01T00:10:07.000000Z"
	if v := rawOne(t, st, `SELECT last_seen FROM machine WHERE id = 'm-a'`); v != want {
		t.Fatalf("기기 last_seen %s - %s 이어야 한다", v, want)
	}
	if v := rawOne(t, st, `SELECT last_seen_at FROM web_session WHERE id_hash = 's-a'`); v != want {
		t.Fatalf("세션 last_seen_at %s - %s 이어야 한다", v, want)
	}
	if left := svc.seen.take(); len(left) != 0 {
		t.Fatalf("쓴 모음이 남았다 %+v", left)
	}

	// 끝난 세션 치우기 - 시계가 만료를 지나면 그 행이 사라진다.
	t2 := time.Date(2026, 1, 2, 0, 0, 0, 0, time.UTC)
	clock.Store(&t2)
	svc.sweepWebSessions(context.Background())
	if v := rawOne(t, st, `SELECT count(*)::text FROM web_session`); v != "0" {
		t.Fatalf("끝난 세션 %s 행이 남았다", v)
	}
}

func TestNoteSeenOnNilServiceIsNoop(t *testing.T) {
	var s *Service
	s.NoteSeen(auth.Principal{Kind: auth.KindWeb, WebSession: "s"})
}

// rawOne 은 인자 없는 조회 한 칸을 읽는다(시험 확인용).
func rawOne(t *testing.T, st *store.Store, q string) string {
	t.Helper()
	var v string
	if err := st.DB().QueryRow(q).Scan(&v); err != nil {
		t.Fatalf("%s: %v", q, err)
	}
	return v
}
