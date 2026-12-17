package store

import (
	"context"
	"errors"
	"slices"
	"testing"
	"time"

	"github.com/kweiza/flightdeck/internal/auth"
	"github.com/kweiza/flightdeck/internal/model"
)

// serverTxWrites 는 레거시 가져오기(legacy.Apply)가 쓰는 꼴 그대로의 쓰기다: 기기 · 세션 · 세션 있는 판단 · 세션 없는 판단 · 항목 ·
// 개정. 행위자 칸 여섯이 모두 이 쓰기에서 한 번씩 찬다.
func serverTxWrites(t *Tx) error {
	now := time.Date(2026, 3, 2, 0, 0, 0, 0, time.UTC)
	if err := t.UpsertProject(model.Project{ID: "sp", Path: "/r/sp", DefaultBranch: "main", CreatedAt: now}); err != nil {
		return err
	}
	if err := t.UpsertMachine(model.Machine{ID: "legacy-m", Hostname: "legacy-m", FirstSeen: now, LastSeen: now}); err != nil {
		return err
	}
	s, _, err := t.OpenSession("sp", "legacy-m", "/w", "cc-1", "label", time.Time{})
	if err != nil {
		return err
	}
	for _, j := range []model.Judgment{
		{Project: "sp", SessionID: s.ID, At: now, Kind: model.JudgmentDecision, Title: "절", Body: "b"},
		{Project: "sp", At: now, Kind: model.JudgmentHandoff, Title: "[fdboard] 핸드오프", Body: "b"},
	} {
		if _, err := t.AddJudgment(j); err != nil {
			return err
		}
	}
	if err := t.AddItem(model.Item{Project: "sp", ID: "si", Title: "t", Body: "b", State: model.ItemOpen, CreatedAt: now}); err != nil {
		return err
	}
	title := "고친 제목"
	_, err = t.AmendItem("sp", "si", AmendPatch{Title: &title, Reason: "r", At: now}, "")
	return err
}

// serverTxActors 는 serverTxWrites 가 쓴 행의 행위자 칸이다(빈 칸은 '-').
func serverTxActors(t *testing.T, s *Store) [][]string {
	t.Helper()
	out := [][]string{}
	for _, q := range []string{
		`SELECT id || '/' || coalesce(account_id, '-') || '/' || coalesce(name, '-') FROM machine WHERE id = 'legacy-m'`,
		`SELECT coalesce(account_id, '-') FROM session WHERE project = 'sp'`,
		`SELECT coalesce(created_by, '-') FROM item WHERE project = 'sp'`,
		`SELECT coalesce(author, '-') || '/' || coalesce(via, '-') FROM judgment WHERE project = 'sp' ORDER BY via`,
		`SELECT coalesce(author, '-') FROM item_revision WHERE project = 'sp'`,
	} {
		out = append(out, scanStrings(t, s, q))
	}
	return out
}

// 레거시 가져오기 같은 서버 안 쓰기(ServerTx)는 46→47 로 올라 잠긴 원장에서 23502 로 서지 않고 모든 행을 소유자에게 귀속한다. 잠기지
// 않은 원장(마지막 표지가 transition)에서는 지금까지처럼 칸을 비운다. 잠겼는데 소유자를 확정할 기록이 없으면 아무것도 안 쓰고 선다.
// ctx 에 관문이 실은 주체가 있으면 덮지 않는다.
func TestServerTxAttributesALockedLedgerToTheOwner(t *testing.T) {
	ctx := context.Background()
	kim := `INSERT INTO account(id, login, display_name, role, created_at) VALUES ('kim', 'kim', 'kim', 'member', '` + lockAt + `')`
	locked := func(t *testing.T, extra ...string) *Store {
		t.Helper()
		path, s := ledgerAtVersion(t, 46)
		for _, q := range append([]string{authMarker(`{"mode":"accounts"}`)}, extra...) {
			if _, err := s.db.ExecContext(ctx, q); err != nil {
				t.Fatalf("판 46 행 심기 실패(%s): %v", q, err)
			}
		}
		if err := raiseLedger(t, path, 47, nil); err != nil {
			t.Fatalf("46→47: %v", err)
		}
		for col, nn := range actorNotNull(t, s) {
			if !nn {
				t.Fatalf("전제가 깨졌다 - %s 가 47 에서 안 잠겼다", col)
			}
		}
		return s
	}

	t.Run("잠긴 원장은 소유자에게", func(t *testing.T) {
		s := locked(t, lockOwnerRow)
		if err := s.ServerTx(ctx, serverTxWrites); err != nil {
			t.Fatalf("잠긴 원장의 서버 안 쓰기: %v", err)
		}
		want := [][]string{
			{"legacy-m/owner/legacy-m"}, {"owner"}, {"owner"}, {"owner/cli", "owner/session"}, {"owner"},
		}
		if got := serverTxActors(t, s); !slices.EqualFunc(got, want, slices.Equal[[]string]) {
			t.Errorf("칸이 %v 다(기대 %v)", got, want)
		}
	})

	t.Run("관문이 실은 주체는 덮지 않는다", func(t *testing.T) {
		s := locked(t, lockOwnerRow, kim)
		as := auth.WithPrincipal(ctx, auth.Principal{Kind: auth.KindDevice, AccountID: "kim"})
		if err := s.ServerTx(as, serverTxWrites); err != nil {
			t.Fatalf("주체 있는 서버 안 쓰기: %v", err)
		}
		want := [][]string{
			{"legacy-m/kim/legacy-m"}, {"kim"}, {"kim"}, {"kim/cli", "kim/session"}, {"kim"},
		}
		if got := serverTxActors(t, s); !slices.EqualFunc(got, want, slices.Equal[[]string]) {
			t.Errorf("칸이 %v 다(기대 %v)", got, want)
		}
	})

	t.Run("소유자가 없으면 아무것도 안 쓴다", func(t *testing.T) {
		s := locked(t)
		if err := s.ServerTx(ctx, serverTxWrites); !errors.Is(err, ErrNoOwnerForServerWrite) {
			t.Fatalf("소유자 없는 잠긴 원장의 쓰기가 %v 다(기대 ErrNoOwnerForServerWrite)", err)
		}
		if n := scanStrings(t, s, `SELECT count(*)::text FROM project WHERE id = 'sp'`); !slices.Equal(n, []string{"0"}) {
			t.Errorf("선 쓰기가 프로젝트 행을 남겼다: %v", n)
		}
	})

	t.Run("잠기지 않은 원장은 지금처럼 비운다", func(t *testing.T) {
		path, s := ledgerAtVersion(t, 46)
		for _, q := range []string{lockOwnerRow, authMarker(`{"mode":"transition"}`)} {
			if _, err := s.db.ExecContext(ctx, q); err != nil {
				t.Fatal(err)
			}
		}
		if err := raiseLedger(t, path, 47, nil); err != nil {
			t.Fatalf("46→47: %v", err)
		}
		if err := s.ServerTx(ctx, serverTxWrites); err != nil {
			t.Fatalf("잠기지 않은 원장의 서버 안 쓰기: %v", err)
		}
		want := [][]string{
			{"legacy-m/-/-"}, {"-"}, {"-"}, {"-/session", "-/web"}, {"-"},
		}
		if got := serverTxActors(t, s); !slices.EqualFunc(got, want, slices.Equal[[]string]) {
			t.Errorf("칸이 %v 다(기대 %v)", got, want)
		}
	})
}
