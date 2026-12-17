package store

import (
	"context"
	"testing"
	"time"

	"github.com/kweiza/flightdeck/internal/auth"
)

// 마지막 본 시각 쓰기(TouchSeen)와 끝난 화면 세션 치우기(SweepExpiredWebSessions)의 시험.

func machineLastSeen(t *testing.T, s *Store, id string) string {
	t.Helper()
	var v string
	if err := s.db.QueryRow(`SELECT last_seen FROM machine WHERE id = ?`, id).Scan(&v); err != nil {
		t.Fatal(err)
	}
	return v
}

func sessionLastSeen(t *testing.T, s *Store, idHash string) (string, bool) {
	t.Helper()
	var v string
	err := s.db.QueryRow(`SELECT last_seen_at FROM web_session WHERE id_hash = ?`, idHash).Scan(&v)
	if err != nil {
		return "", false
	}
	return v, true
}

func TestTouchSeenOnlyMovesForwardAndOnlyTheSeenToken(t *testing.T) {
	onLedger(t, func(t *testing.T, s *Store) {
		ctx := context.Background()
		addAccount(t, s, "acct-a", auth.RoleMember)
		tok := addDevice(t, s, "m-a", "acct-a", true)
		addDevice(t, s, "m-b", "acct-a", true)
		var sess string
		if err := s.Tx(ctx, func(tx *Tx) error {
			sess = auth.Hash("fds_seen-fixture")
			return tx.insertWebSession(sess, "acct-a", "ua", authT0, authT0.Add(time.Hour))
		}); err != nil {
			t.Fatal(err)
		}

		t1 := authT0.Add(10 * time.Minute)
		n, err := s.TouchSeen(ctx, []SeenMark{
			{Kind: SeenMachine, ID: "m-a", Token: auth.Hash(tok), At: t1},
			// 다른 기기의 행을 남의 토큰 지문으로는 못 고친다.
			{Kind: SeenMachine, ID: "m-b", Token: auth.Hash(tok), At: t1},
			{Kind: SeenWebSession, ID: sess, At: t1},
			// 없는 세션은 행을 만들지 않는다.
			{Kind: SeenWebSession, ID: auth.Hash("fds_gone"), At: t1},
		})
		if err != nil || n != 2 {
			t.Fatalf("고친 행 %d, %v - 2 이어야 한다", n, err)
		}
		if got := machineLastSeen(t, s, "m-a"); got != fmtTime(t1) {
			t.Fatalf("m-a last_seen %s", got)
		}
		if got := machineLastSeen(t, s, "m-b"); got != fmtTime(authT0) {
			t.Fatalf("남의 토큰 지문이 m-b 를 고쳤다: %s", got)
		}
		if got, ok := sessionLastSeen(t, s, sess); !ok || got != fmtTime(t1) {
			t.Fatalf("세션 last_seen_at %s %v", got, ok)
		}
		var rows int
		if err := s.db.QueryRow(`SELECT count(*) FROM web_session`).Scan(&rows); err != nil || rows != 1 {
			t.Fatalf("세션 행 %d, %v - 없는 세션을 만들었다", rows, err)
		}

		// 늦게 온 옛 시각은 되돌리지 않는다.
		if n, err := s.TouchSeen(ctx, []SeenMark{
			{Kind: SeenMachine, ID: "m-a", Token: auth.Hash(tok), At: authT0.Add(time.Minute)},
			{Kind: SeenWebSession, ID: sess, At: authT0.Add(time.Minute)},
		}); err != nil || n != 0 {
			t.Fatalf("옛 시각이 %d 행을 고쳤다, %v", n, err)
		}
		if got := machineLastSeen(t, s, "m-a"); got != fmtTime(t1) {
			t.Fatalf("옛 시각이 m-a 를 되돌렸다: %s", got)
		}
		if n, err := s.TouchSeen(ctx, []SeenMark{{Kind: "nope", ID: "x", At: t1}}); err == nil {
			t.Fatalf("모르는 갈래가 통했다(%d)", n)
		}
		if n, err := s.TouchSeen(ctx, nil); err != nil || n != 0 {
			t.Fatalf("빈 모음 %d, %v", n, err)
		}
	})
}

func TestSweepExpiredWebSessionsKeepsLiveOnes(t *testing.T) {
	onLedger(t, func(t *testing.T, s *Store) {
		ctx := context.Background()
		addAccount(t, s, "acct-a", auth.RoleMember)
		now := authT0.Add(time.Hour)
		live, edge, old := auth.Hash("fds_live"), auth.Hash("fds_edge"), auth.Hash("fds_old")
		if err := s.Tx(ctx, func(tx *Tx) error {
			for _, r := range []struct {
				id  string
				exp time.Time
			}{{live, now.Add(time.Microsecond)}, {edge, now}, {old, now.Add(-time.Minute)}} {
				if err := tx.insertWebSession(r.id, "acct-a", "ua", authT0, r.exp); err != nil {
					return err
				}
			}
			return nil
		}); err != nil {
			t.Fatal(err)
		}
		n, err := s.SweepExpiredWebSessions(ctx, At(now))
		if err != nil || n != 2 {
			t.Fatalf("치운 행 %d, %v - 만료 시각이 지금인 행과 지난 행 2 이어야 한다", n, err)
		}
		if _, ok := sessionLastSeen(t, s, live); !ok {
			t.Fatal("살아 있는 세션을 치웠다")
		}
		for _, id := range []string{edge, old} {
			if _, ok := sessionLastSeen(t, s, id); ok {
				t.Fatalf("끝난 세션이 남았다")
			}
		}
		// 판정과 같은 경계다 - 남은 행은 지금 통과하는 행이다.
		f, err := s.WebSessionCredential(ctx, live)
		if err != nil || !now.Before(f.ExpiresAt) {
			t.Fatalf("남은 세션 %+v, %v", f, err)
		}
	})
}
