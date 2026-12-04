package store

import (
	"context"
	"testing"
	"time"

	"github.com/kweiza/flightdeck/internal/model"
)

// TestBoardSessionAccountIsTheSessionAccount 는 서버 보드의 작업 중 계정이 사람 동작의 인가와 같은 규칙(SessionAccount - 세션 행의
// account_id, 비면 기기의 계정)으로 읽히는지 잰다. 세션 칸만 찬 행(기기는 계정 없음)과 둘이 다른 행 둘 다에서 보드 · 상세 · 인가가 같은
// 계정을 낸다 - 기기 칸만 읽으면 앞의 것은 미확인, 뒤의 것은 기기 주인이 그려진다.
func TestBoardSessionAccountIsTheSessionAccount(t *testing.T) {
	s := newStore(t)
	seed(t, s, "p")
	ctx := context.Background()
	if _, err := s.db.Exec(`INSERT INTO account(id, login, display_name, role, created_at) VALUES
		('sa', 'sa', 'sa', 'member', '2026-01-01T00:00:00.000000Z'), ('ma', 'ma', 'ma', 'member', '2026-01-01T00:00:00.000000Z')`); err != nil {
		t.Fatal(err)
	}
	if err := s.UpsertMachine(ctx, model.Machine{ID: "m2", Hostname: "dev2"}); err != nil {
		t.Fatal(err)
	}
	onlySession := mustSession(t, s, "p", "cc-only")
	both, _, err := s.OpenSession(ctx, "p", "m2", "/w/cc-both", "cc-both", "", time.Time{})
	if err != nil {
		t.Fatal(err)
	}
	for _, q := range []string{
		`UPDATE machine SET account_id = NULL WHERE id = 'm1'`,
		`UPDATE machine SET account_id = 'ma' WHERE id = 'm2'`,
		`UPDATE session SET account_id = 'sa' WHERE id IN ('` + onlySession.ID + `', '` + both.ID + `')`,
	} {
		if _, err := s.db.Exec(q); err != nil {
			t.Fatal(err)
		}
	}
	for i, sid := range []string{onlySession.ID, both.ID} {
		item := []string{"only", "both"}[i]
		if err := s.AddItem(ctx, model.Item{Project: "p", ID: item, Title: "t", Body: "b", CreatedAt: time.Now()}); err != nil {
			t.Fatal(err)
		}
		if _, err := s.ClaimItem(ctx, "p", item, sid, time.Now()); err != nil {
			t.Fatal(err)
		}
	}
	snap, err := s.BoardSnapshot(ctx, "p", 30)
	if err != nil {
		t.Fatal(err)
	}
	for _, sid := range []string{onlySession.ID, both.ID} {
		authz, err := s.SessionAccount(ctx, sid)
		if err != nil {
			t.Fatal(err)
		}
		if got := snap.Sessions[sid].AccountID; got != "sa" || got != authz {
			t.Errorf("세션 %s: 보드의 작업 중 계정 %q, 인가의 세션 계정 %q - 둘 다 세션 행의 sa 여야 한다", sid, got, authz)
		}
	}
	ppl, err := s.ItemPeople(ctx, "p", "both")
	if err != nil {
		t.Fatal(err)
	}
	if got := ppl.Sessions[both.ID].AccountID; got != "sa" {
		t.Errorf("카드 상세의 작업 중 계정 %q - 세션 행의 sa 여야 한다", got)
	}
}
