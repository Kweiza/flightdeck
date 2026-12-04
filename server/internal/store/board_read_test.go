package store

import (
	"context"
	"slices"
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
	snap, err := s.BoardSnapshot(ctx, "p", 30, BoardAxes{})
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

// TestBoardSnapshotStructure 는 칸반 스냅숏의 구조 축(자식 셈 · 부모 요약 · 갈래 재료)을 잰다: 묻지 않으면 nil(진행 화면 - 읽고 안 쓰는
// 축 0), 물으면 끝남 열 카드의 자식 셈 · 부모 요약까지 한 스냅숏이고, 범위 밖 부모는 제목 · 상태 없이 OutOfScope, 원장에 없는 부모는
// 좌표만 차고 Missing 이다. 가족 축 · 갈래 축의 실패는 그 축만이다(목록 · 다른 축은 선다).
func TestBoardSnapshotStructure(t *testing.T) {
	onLedger(t, func(t *testing.T, s *Store) {
		ctx := context.Background()
		seed(t, s, "p")
		seed(t, s, "q")
		for _, id := range []string{"par", "k1", "k2", "ghostkid", "farkid", "donepar", "dk"} {
			mustItem(t, s, "p", id)
		}
		mustItem(t, s, "q", "qpar")
		childOf(t, s, "p", "k1", "", "par")
		childOf(t, s, "p", "k2", "", "par")
		childOf(t, s, "p", "ghostkid", "", "ghost")
		childOf(t, s, "p", "farkid", "q", "qpar")
		childOf(t, s, "p", "dk", "", "donepar")
		pgExec(t, s, `UPDATE item SET state = 'done', close_reason = '끝', closed_at = created_at WHERE project = 'p' AND id IN ('k2', 'donepar', 'dk')`)

		off, err := s.BoardSnapshot(ctx, "p", 30, BoardAxes{})
		if err != nil || off.Structure != nil {
			t.Fatalf("묻지 않은 구조 축 = %v, %+v - nil 이어야 한다", err, off.Structure)
		}
		onlyP := func(_ context.Context, _ ScopeReader, project string) (bool, error) { return project == "p", nil }
		snap, err := s.BoardSnapshot(ctx, "p", 30, BoardAxes{Structure: true, Scope: onlyP})
		if err != nil || snap.Structure == nil {
			t.Fatalf("구조 축 = %v", err)
		}
		st := snap.Structure
		if st.FamilyErr != nil || st.Branch.Err != nil || st.Health != nil {
			t.Fatalf("축 실패 · 정의 없는 건강 = %v · %v · %+v", st.FamilyErr, st.Branch.Err, st.Health)
		}
		if c := st.Children["par"]; c != (model.ChildCount{Open: 1, Total: 2}) {
			t.Errorf("par 의 자식 셈 = %+v", c)
		}
		if c := st.Children["donepar"]; c != (model.ChildCount{Open: 0, Total: 1}) {
			t.Errorf("끝남 열 카드의 자식 셈 = %+v - 끝남 열도 후보 n/m 을 그린다", c)
		}
		if _, ok := st.Children["k1"]; ok {
			t.Error("자식 없는 카드에 셈 키가 있다")
		}
		par := st.Parents[model.ItemRef{Project: "p", Item: "par"}]
		if par.Missing || par.OutOfScope || par.Brief.Title != "par" || par.Brief.State != model.ItemOpen {
			t.Errorf("부모 요약 = %+v", par)
		}
		if g := st.Parents[model.ItemRef{Project: "p", Item: "ghost"}]; !g.Missing || g.Brief.Item != "ghost" || g.Brief.Title != "" {
			t.Errorf("원장에 없는 부모 = %+v - 좌표만 찬 Missing 이어야 한다", g)
		}
		if f := st.Parents[model.ItemRef{Project: "q", Item: "qpar"}]; !f.OutOfScope || f.Brief.Title != "" || f.Brief.State != "" {
			t.Errorf("범위 밖 부모 = %+v - 제목 · 상태 없이 OutOfScope 여야 한다", f)
		}
		if d := st.Parents[model.ItemRef{Project: "p", Item: "donepar"}]; d.Brief.State != model.ItemDone {
			t.Errorf("끝남 열 자식의 부모 요약 = %+v", d)
		}
		if len(st.Parents) != 4 {
			t.Errorf("부모 좌표 %d 개 - 4 개여야 한다: %+v", len(st.Parents), st.Parents)
		}

		s.asideFault = func(axis string) bool { return axis == AxisFamily }
		snap, err = s.BoardSnapshot(ctx, "p", 30, BoardAxes{Structure: true})
		s.asideFault = nil
		if err != nil || snap.Structure.FamilyErr == nil || snap.Structure.Children != nil || snap.Structure.Parents != nil ||
			snap.Structure.Branch.Err != nil || len(snap.Items) == 0 {
			t.Fatalf("가족 실패 = %v, %+v - 가족만 실패여야 한다", err, snap.Structure)
		}
		s.asideFault = func(axis string) bool { return axis == AxisSubproject }
		snap, err = s.BoardSnapshot(ctx, "p", 30, BoardAxes{Structure: true})
		s.asideFault = nil
		if err != nil || snap.Structure.Branch.Err == nil || snap.Structure.FamilyErr != nil || len(snap.Structure.Children) == 0 {
			t.Fatalf("갈래 실패 = %v, %+v - 갈래만 실패여야 한다", err, snap.Structure)
		}
		failing := func(context.Context, ScopeReader, string) (bool, error) { return false, context.DeadlineExceeded }
		snap, err = s.BoardSnapshot(ctx, "p", 30, BoardAxes{Structure: true, Scope: failing})
		if err != nil || snap.Structure.FamilyErr == nil || snap.Structure.Parents != nil {
			t.Fatalf("범위 판정 실패 = %v, %+v - 가족 축 실패여야 한다(범위 안 · 밖으로 접지 않는다)", err, snap.Structure)
		}
	})
}

// TestBoardSnapshotAfterBatches 는 칸반 스냅숏의 선행 좌표(readBoardAfter - 표 전용 축)가 묶음 경계를 넘어도 항목마다 seq 순서 그대로 채워지는가다: 묶음
// 크기를 2 로 줄여 열린 · 닫힌 항목이 여러 묶음에 걸치게 하고, 결과를 항목 하나씩 읽는 afterOf 와 맞댄다. 다른 프로젝트의 같은 id 선행은
// 섞이지 않고, 선행 없는 항목은 nil 이다.
func TestBoardSnapshotAfterBatches(t *testing.T) {
	onLedger(t, func(t *testing.T, s *Store) {
		ctx := context.Background()
		seed(t, s, "p")
		seed(t, s, "q")
		old := boardAfterBatch
		boardAfterBatch = 2
		t.Cleanup(func() { boardAfterBatch = old })
		add := func(project, id string, after ...model.After) {
			t.Helper()
			if err := s.AddItem(ctx, model.Item{Project: project, ID: id, Title: id, Body: "본문", After: after}); err != nil {
				t.Fatalf("항목 %s/%s: %v", project, id, err)
			}
		}
		add("p", "a0")
		add("p", "a1", model.After{Item: "a0"}, model.After{Job: "j1"}, model.After{SHA: "abc1234"})
		add("p", "a2", model.After{SHA: "def5678"})
		add("p", "a3", model.After{Item: "a2"}, model.After{Item: "a1"})
		add("p", "a4", model.After{Item: "a3"})
		add("p", "c0", model.After{Item: "a0"})
		add("p", "c1", model.After{Job: "j2"}, model.After{Item: "a4"})
		add("q", "a1", model.After{Job: "남의 잡"})
		pgExec(t, s, `UPDATE item SET state = 'done', close_reason = '끝', closed_at = created_at WHERE project = 'p' AND id IN ('c0', 'c1')`)

		snap, err := s.BoardSnapshot(ctx, "p", -1, BoardAxes{Structure: true, Links: true})
		if err != nil || snap.Structure == nil || snap.Structure.After == nil {
			t.Fatalf("선행 좌표 = %v, %+v", err, snap.Structure)
		}
		got := map[string][]model.After{}
		for _, it := range append(append([]model.Item{}, snap.Items...), snap.Closed...) {
			got[it.ID] = snap.Structure.After[it.ID]
		}
		if len(got) != 7 {
			t.Fatalf("스냅숏 항목 %d 개 - 7 개여야 한다", len(got))
		}
		err = s.readTx(ctx, func(q *txConn) error {
			for id, after := range got {
				want, err := afterOf(ctx, q, "p", id)
				if err != nil {
					return err
				}
				if !slices.Equal(after, want) {
					t.Errorf("%s 의 선행 = %+v - 하나씩 읽은 %+v 와 같아야 한다", id, after, want)
				}
			}
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
		if got["a0"] != nil || len(got["a1"]) != 3 || got["a1"][1].Job != "j1" || len(got["c1"]) != 2 || got["c1"][1].Item != "a4" {
			t.Errorf("선행 = %+v", got)
		}
	})
}
