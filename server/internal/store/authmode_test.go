package store

import (
	"context"
	"testing"
	"time"

	"github.com/kweiza/flightdeck/internal/auth"
)

// TestAuthModeMarkerOnBothEngines 는 인증 단계 표지(server.auth_mode)를 두 엔진에서 적고 읽어, 기동 판정(auth.JudgeLedgerMode)이
// 그 값으로 「표지 전 빈 값은 지금 동작 · 표지 뒤 빈 값은 거절 · transition 명시는 통과(되돌리기 표지) · 다시 accounts」를 내는지
// 잰다(결정 D2). 마지막 표지는 id 가 가장 큰 행이다.
func TestAuthModeMarkerOnBothEngines(t *testing.T) {
	bothEngines(t, func(t *testing.T, s *Store) {
		ctx := context.Background()
		start := func(m auth.Mode, explicit bool) auth.LedgerModeVerdict {
			t.Helper()
			last, err := s.LastAuthMode(ctx)
			if err != nil {
				t.Fatal(err)
			}
			v := auth.JudgeLedgerMode(m, explicit, last)
			if v.Record != "" {
				if err := s.NoteAuthMode(ctx, string(v.Record)); err != nil {
					t.Fatal(err)
				}
			}
			return v
		}
		if got, err := s.LastAuthMode(ctx); err != nil || got != "" {
			t.Fatalf("빈 원장의 표지 = %q %v (빈 글)", got, err)
		}
		if v := start(auth.ModeTransition, false); v.Refuse {
			t.Fatalf("표지 전 빈 FD_AUTH 를 거절했다: %+v", v)
		}
		if got, _ := s.LastAuthMode(ctx); got != "" {
			t.Fatalf("빈 FD_AUTH 기동이 표지를 적었다: %q", got)
		}
		if v := start(auth.ModeAccounts, true); v.Refuse || v.Record != auth.ModeAccounts {
			t.Fatalf("accounts 명시가 표지를 안 세웠다: %+v", v)
		}
		if got, _ := s.LastAuthMode(ctx); got != "accounts" {
			t.Fatalf("표지 = %q (accounts)", got)
		}
		if v := start(auth.ModeTransition, false); !v.Refuse {
			t.Fatalf("accounts 표지 뒤 빈 FD_AUTH 를 통과시켰다: %+v", v)
		}
		if v := start(auth.ModeAccounts, true); v.Refuse || v.Record != "" {
			t.Fatalf("같은 accounts 명시가 표지를 또 적었다: %+v", v)
		}
		if v := start(auth.ModeTransition, true); v.Refuse || v.Record != auth.ModeTransition || v.Warn == "" {
			t.Fatalf("transition 명시가 되돌리지 않았다: %+v", v)
		}
		if v := start(auth.ModeTransition, false); v.Refuse {
			t.Fatalf("되돌린 뒤 빈 FD_AUTH 를 거절했다: %+v", v)
		}
		var n int
		if err := s.db.QueryRowContext(ctx, `SELECT count(*) FROM event WHERE kind=?`, eventServerAuthMode).Scan(&n); err != nil || n != 2 {
			t.Fatalf("표지 행 수 = %d %v (2 - accounts · transition)", n, err)
		}
		// 깨진 표지(모르는 꼴)는 「올렸다」로 읽힌다 - 빈 FD_AUTH 가 거절된다.
		pgExec(t, s, `INSERT INTO event(at, kind, payload) VALUES (?, ?, ?)`, fmtTime(time.Now().UTC()), eventServerAuthMode, `{"Mode":"transition"}`)
		if got, _ := s.LastAuthMode(ctx); got != "?" {
			t.Fatalf("깨진 표지 = %q (?)", got)
		}
		if v := start(auth.ModeTransition, false); !v.Refuse {
			t.Fatalf("깨진 표지 뒤 빈 FD_AUTH 를 통과시켰다: %+v", v)
		}
	})
}
