package store

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/kweiza/flightdeck/internal/model"
)

// 가족 칸(ItemSnapshot.Family)의 시험이다: 셈은 상한 없이 · 목록은 앞 50 개, 정렬은 created_at · project · id, 셈과 목록이 같은
// 스냅숏, 가족 · 갈래 축의 질의 실패가 서로와 앞 축을 안 죽인다, 여러 프로젝트의 같은 이름 부모를 가른다.

// childOf 는 SQL 로 자식 행의 부모 칸을 쓴다(배포 전 꼴처럼 원장에 직접 - 부모 쓰기 판정은 이 시험의 대상이 아니다). parentProject 가
// 비면 같은 프로젝트(NULL)다.
func childOf(t *testing.T, s *Store, project, id, parentProject, parentID string) {
	t.Helper()
	var pp any
	if parentProject != "" {
		pp = parentProject
	}
	pgExec(t, s, `UPDATE item SET parent_project = ?, parent_id = ? WHERE project = ? AND id = ?`, pp, parentID, project, id)
}

func briefIDs(cs []model.ItemBrief) []string {
	out := make([]string, 0, len(cs))
	for _, c := range cs {
		out = append(out, c.Project+"/"+c.Item+":"+string(c.State))
	}
	return out
}

// 51 자식: 셈(분모)은 51 전부, 목록은 created_at 순 앞 50(상한), 닫힘 = 전체 - 열림(claimed 는 열림이다).
func TestItemSnapshotFamilyCountsAllListsFifty(t *testing.T) {
	onLedger(t, func(t *testing.T, s *Store) {
		ctx := context.Background()
		seed(t, s, "p")
		mustItem(t, s, "p", "par")
		var want []string
		for i := 0; i < 51; i++ {
			id := fmt.Sprintf("c%02d", 50-i) // id 순과 created_at 순을 거꾸로 둔다 - 정렬이 id 로 접히면 빨갛다
			mustItem(t, s, "p", id)
			childOf(t, s, "p", id, "", "par")
			pgExec(t, s, `UPDATE item SET created_at = ? WHERE project = 'p' AND id = ?`, fmt.Sprintf("2026-01-01T00:00:%02dZ", i), id)
			state := "open"
			switch i {
			case 0, 1, 2:
				state = "done"
			case 3:
				state = "dropped"
			case 4, 5:
				state = "claimed" // 닫힘(4)과 수가 달라야 claimed 를 닫힘으로 세는 꼴이 갈린다
			}
			switch state {
			case "done", "dropped":
				pgExec(t, s, `UPDATE item SET state = ?, close_reason = '끝' WHERE project = 'p' AND id = ?`, state, id)
			case "claimed":
				pgExec(t, s, `UPDATE item SET state = 'claimed' WHERE project = 'p' AND id = ?`, id)
			}
			want = append(want, "p/"+id+":"+state)
		}
		snap, err := s.ItemSnapshot(ctx, "p", "par", nil)
		if err != nil || snap.Family.Err != nil {
			t.Fatal(err, snap.Family.Err)
		}
		f := snap.Family.Family
		if f.Total != 51 || f.Open != 47 || f.Closed() != 4 || f.Parent != nil {
			t.Fatalf("셈 = 전체 %d 열림 %d 닫힘 %d 부모 %+v, 원하는 것 51 · 47 · 4 · 없음", f.Total, f.Open, f.Closed(), f.Parent)
		}
		if got := briefIDs(f.Children); !slices.Equal(got, want[:model.FamilyChildLimit]) || f.Unlisted() != 1 {
			t.Fatalf("목록(앞 50, created_at 순) = %v (밖 %d)\n원하는 것 %v", got, f.Unlisted(), want[:50])
		}
		if !f.Truncated {
			t.Fatalf("51 자식의 목록(50)에 잘림 표지가 없다: %+v", f)
		}
		if f.Children[0].Title != "c50" {
			t.Fatalf("목록에 제목이 안 실렸다: %+v", f.Children[0])
		}

		// 자식이 50 이하면 다 싣는다(상한 = 50 - 49 개로 잘리지 않는다).
		pgExec(t, s, `UPDATE item SET parent_id = NULL WHERE project = 'p' AND id = 'c00'`)
		snap, err = s.ItemSnapshot(ctx, "p", "par", nil)
		if err != nil || snap.Family.Family.Total != 50 || len(snap.Family.Family.Children) != 50 || snap.Family.Family.Unlisted() != 0 || snap.Family.Family.Truncated {
			t.Fatalf("자식 50 = %v 전체 %d 목록 %d 잘림 %v", err, snap.Family.Family.Total, len(snap.Family.Family.Children), snap.Family.Family.Truncated)
		}

		// 부모도 자식도 없는 카드는 빈 가족이다(못 읽음이 아니다).
		lone, err := s.ItemSnapshot(ctx, "p", "c00", nil)
		if err != nil || lone.Family.Err != nil || lone.Family.Family.Total != 0 || lone.Family.Family.Parent != nil ||
			lone.Family.Family.Children != nil {
			t.Fatalf("외톨이 카드 = %v %+v", err, lone.Family)
		}
	})
}

// created_at 이 같으면 project, 그다음 id 로 가른다(여러 프로젝트에서 이 부모를 가리키는 같은 id 자식까지).
func TestItemSnapshotFamilyTieOrder(t *testing.T) {
	onLedger(t, func(t *testing.T, s *Store) {
		ctx := context.Background()
		seed(t, s, "p")
		seed(t, s, "a")
		mustItem(t, s, "p", "par")
		for _, c := range [][2]string{{"p", "b"}, {"p", "a"}, {"a", "b"}, {"a", "z"}} {
			mustItem(t, s, c[0], c[1])
			parentProject := ""
			if c[0] != "p" {
				parentProject = "p"
			}
			childOf(t, s, c[0], c[1], parentProject, "par")
			pgExec(t, s, `UPDATE item SET created_at = '2026-01-01T00:00:00Z' WHERE project = ? AND id = ?`, c[0], c[1])
		}
		mustItem(t, s, "a", "early")
		childOf(t, s, "a", "early", "p", "par")
		pgExec(t, s, `UPDATE item SET created_at = '2025-12-31T00:00:00Z' WHERE project = 'a' AND id = 'early'`)
		snap, err := s.ItemSnapshot(ctx, "p", "par", nil)
		if err != nil || snap.Family.Err != nil {
			t.Fatal(err, snap.Family.Err)
		}
		want := []string{"a/early:open", "a/b:open", "a/z:open", "p/a:open", "p/b:open"}
		if got := briefIDs(snap.Family.Family.Children); !slices.Equal(got, want) {
			t.Fatalf("동률 정렬 = %v, 원하는 것 %v", got, want)
		}
	})
}

// 셈과 목록은 항목과 한 시점이다: 항목을 읽은 뒤 다른 연결이 자식을 닫고 새 자식을 붙여도 이 스냅숏의 n/m · 목록에 안 섞이고
// 서로 어긋나지 않는다. 다음 읽기는 둘 다 본다.
func TestItemSnapshotFamilyIsOneMoment(t *testing.T) {
	onLedger(t, func(t *testing.T, s *Store) {
		ctx := context.Background()
		seed(t, s, "p")
		for _, id := range []string{"par", "k1", "k2", "late"} {
			mustItem(t, s, "p", id)
		}
		childOf(t, s, "p", "k1", "", "par")
		childOf(t, s, "p", "k2", "", "par")
		fired := false
		s.snapshotGap = func() {
			if fired {
				return
			}
			fired = true
			pgExec(t, s, `UPDATE item SET state = 'done', close_reason = '끝' WHERE project = 'p' AND id = 'k1'`)
			childOf(t, s, "p", "late", "", "par")
		}
		snap, err := s.ItemSnapshot(ctx, "p", "par", nil)
		s.snapshotGap = nil
		if err != nil || !fired || snap.Family.Err != nil {
			t.Fatalf("스냅숏 = %v (끼움 %v, 가족 %v)", err, fired, snap.Family.Err)
		}
		f := snap.Family.Family
		if f.Total != 2 || f.Open != 2 || !slices.Equal(briefIDs(f.Children), []string{"p/k1:open", "p/k2:open"}) {
			t.Fatalf("끼움 뒤 커밋이 섞였다: 전체 %d 열림 %d 목록 %v", f.Total, f.Open, briefIDs(f.Children))
		}
		next, err := s.ItemSnapshot(ctx, "p", "par", nil)
		f = next.Family.Family
		if err != nil || f.Total != 3 || f.Open != 2 || f.Closed() != 1 || len(f.Children) != 3 {
			t.Fatalf("다음 읽기가 끼움을 못 봤다: %v 전체 %d 열림 %d 목록 %v", err, f.Total, f.Open, briefIDs(f.Children))
		}
	})
}

// 가족 축의 질의 실패는 그 축만이다: 갈래 축(뒤에 읽는다)과 앞 축은 그대로 읽힌다 - 저장점이 없으면 PG 가 뒤 질의를 다 거절해 갈래까지
// 실패한다. 갈래 축의 실패도 가족을 안 죽인다. 둘 다 실패해도 스냅숏(항목 · 표지)은 선다.
func TestItemSnapshotAsideAxesFailAlone(t *testing.T) {
	onLedger(t, func(t *testing.T, s *Store) {
		ctx := context.Background()
		seed(t, s, "p")
		mustItem(t, s, "p", "par")
		mustItem(t, s, "p", "k")
		childOf(t, s, "p", "k", "", "par")

		s.asideFault = func(axis string) bool { return axis == AxisFamily }
		snap, err := s.ItemSnapshot(ctx, "p", "par", nil)
		s.asideFault = nil
		if err != nil || snap.Item.ID != "par" {
			t.Fatalf("가족 실패가 스냅숏을 죽였다: %v", err)
		}
		if snap.Family.Err == nil || snap.Family.Family.Total != 0 || snap.Family.Family.Children != nil {
			t.Fatalf("가족 실패가 축에 안 남았다(또는 반쯤 읽은 값이 남았다): %+v", snap.Family)
		}
		if snap.Branch.Err != nil {
			t.Fatalf("가족 실패가 뒤의 갈래 축까지 죽였다: %v", snap.Branch.Err)
		}

		s.asideFault = func(axis string) bool { return axis == AxisSubproject }
		snap, err = s.ItemSnapshot(ctx, "p", "par", nil)
		s.asideFault = nil
		if err != nil || snap.Branch.Err == nil || snap.Family.Err != nil || snap.Family.Family.Total != 1 {
			t.Fatalf("갈래 실패 = %v, 갈래 %v, 가족 %+v - 갈래만 실패여야 한다", err, snap.Branch.Err, snap.Family)
		}

		// 진짜 정의 표가 없을 때(갈래 SQL 실패)도 같다.
		pgExec(t, s, `ALTER TABLE project_subproject RENAME TO project_subproject_gone`)
		snap, err = s.ItemSnapshot(ctx, "p", "par", nil)
		pgExec(t, s, `ALTER TABLE project_subproject_gone RENAME TO project_subproject`)
		if err != nil || snap.Branch.Err == nil || snap.Family.Err != nil || snap.Family.Family.Total != 1 {
			t.Fatalf("정의 표 없음 = %v, 갈래 %v, 가족 %+v", err, snap.Branch.Err, snap.Family)
		}

		s.asideFault = func(string) bool { return true }
		snap, err = s.ItemSnapshot(ctx, "p", "par", nil)
		s.asideFault = nil
		if err != nil || snap.Branch.Err == nil || snap.Family.Err == nil || snap.Item.ID != "par" {
			t.Fatalf("두 축 실패 = %v, 갈래 %v, 가족 %v", err, snap.Branch.Err, snap.Family.Err)
		}
	})
}

// readAside 는 저장점까지 되돌린다: 실패한 보조 조회 뒤에도 같은 읽기 트랜잭션의 질의가 선다(축 하나의 배선과 무관하게 거름 자체를 잰다).
// 저장점 정리에 실패하면 Tx.Savepoint 와 같은 꼴이다 - 축 오류가 아니라 스냅숏 전체의 오류(*SavepointError)이고 트랜잭션은 망가진 것으로
// 표시돼 뒤 질의를 받지 않는다(저장점 규칙은 Tx.Savepoint 하나다).
func TestReadAsideKeepsTheSnapshotAlive(t *testing.T) {
	onLedger(t, func(t *testing.T, s *Store) {
		ctx := context.Background()
		seed(t, s, "p")
		err := s.readTx(ctx, func(q *txConn) error {
			aside := &Tx{tx: q, ctx: ctx, s: s}
			axisErr, err := s.readAside(aside, "x", func() error {
				_, err := q.ExecContext(ctx, `SELECT 1/0`)
				return err
			})
			if err != nil || axisErr == nil {
				return fmt.Errorf("실패한 보조 조회 = 축 %v, 전체 %v", axisErr, err)
			}
			var n int
			if err := q.QueryRowContext(ctx, `SELECT count(*) FROM project`).Scan(&n); err != nil || n != 1 {
				return fmt.Errorf("저장점 뒤 질의 = %d, %v", n, err)
			}
			axisErr, err = s.readAside(aside, "y", func() error { return nil })
			if err != nil || axisErr != nil {
				return fmt.Errorf("성공한 보조 조회 = 축 %v, 전체 %v", axisErr, err)
			}
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}

		var axisErr, wholeErr, afterErr error
		_ = s.readTx(ctx, func(q *txConn) error {
			aside := &Tx{tx: q, ctx: ctx, s: s}
			axisErr, wholeErr = s.readAside(aside, "z", func() error {
				// 저장점을 먼저 풀어 뒤의 ROLLBACK TO 가 실패하게 한다(정리 실패).
				if _, err := q.raw.ExecContext(ctx, "RELEASE SAVEPOINT fd_sp_1"); err != nil {
					return fmt.Errorf("시험 준비(저장점 풀기) 실패: %w", err)
				}
				return ErrNotFound
			})
			var n int
			afterErr = q.QueryRowContext(ctx, `SELECT count(*) FROM project`).Scan(&n)
			return nil
		})
		var se *SavepointError
		if axisErr != nil || !errors.As(wholeErr, &se) || se.Step != "되돌리기" || errors.Is(wholeErr, ErrNotFound) {
			t.Fatalf("저장점 정리 실패 = 축 %v, 전체 %v - 전체 오류 *SavepointError(되돌리기)여야 하고 fn 의 오류를 품지 않는다", axisErr, wholeErr)
		}
		if !errors.Is(afterErr, se) {
			t.Fatalf("망가진 읽기 트랜잭션이 뒤 질의를 받았다: %v", afterErr)
		}
	})
}

// 여러 프로젝트에 같은 이름의 부모가 있으면 좌표(프로젝트까지)로 가른다: 자식은 제 부모의 것만, 부모 요약은 그 프로젝트의 행이다.
// 원장에 없는 부모 좌표는 「없음」으로 표시하고 좌표는 그대로 낸다. JSON 좌표는 {project, item} 꼴이다.
func TestItemSnapshotFamilySameNameParents(t *testing.T) {
	onLedger(t, func(t *testing.T, s *Store) {
		ctx := context.Background()
		seed(t, s, "p")
		seed(t, s, "q")
		seed(t, s, "r")
		for _, c := range [][2]string{{"p", "par"}, {"q", "par"}, {"p", "c1"}, {"q", "c2"}, {"q", "c3"}, {"p", "c4"}, {"r", "c5"}, {"p", "orphan"}} {
			mustItem(t, s, c[0], c[1])
		}
		pgExec(t, s, `UPDATE item SET title = '큐의 부모', state = 'claimed' WHERE project = 'q' AND id = 'par'`)
		childOf(t, s, "p", "c1", "", "par")  // p/par
		childOf(t, s, "q", "c2", "", "par")  // q/par
		childOf(t, s, "q", "c3", "p", "par") // p/par(남의 프로젝트에서)
		childOf(t, s, "p", "c4", "q", "par") // q/par(남의 프로젝트로)
		childOf(t, s, "r", "c5", "p", "par") // p/par(셋째 프로젝트에서) - 자식 프로젝트로 거르는 꼴과 수가 갈리게
		childOf(t, s, "p", "orphan", "", "gone")

		for _, c := range []struct {
			project string
			want    []string
		}{{"p", []string{"p/c1:open", "q/c3:open", "r/c5:open"}}, {"q", []string{"p/c4:open", "q/c2:open"}}} {
			snap, err := s.ItemSnapshot(ctx, c.project, "par", nil)
			if err != nil || snap.Family.Err != nil {
				t.Fatal(err, snap.Family.Err)
			}
			got := briefIDs(snap.Family.Family.Children)
			slices.Sort(got)
			if !slices.Equal(got, c.want) || snap.Family.Family.Total != len(c.want) {
				t.Fatalf("%s/par 의 자식 = %v (전체 %d), 원하는 것 %v", c.project, got, snap.Family.Family.Total, c.want)
			}
		}

		snap, err := s.ItemSnapshot(ctx, "p", "c4", nil)
		if err != nil || snap.Family.Err != nil {
			t.Fatal(err, snap.Family.Err)
		}
		p := snap.Family.Family.Parent
		if p == nil || p.ItemRef != (model.ItemRef{Project: "q", Item: "par"}) || p.Title != "큐의 부모" || p.State != model.ItemClaimed ||
			snap.Family.Family.ParentMissing {
			t.Fatalf("p/c4 의 부모 = %+v (없음 %v)", p, snap.Family.Family.ParentMissing)
		}
		raw, err := json.Marshal(snap.Family.Family)
		if err != nil {
			t.Fatal(err)
		}
		if want := `{"parent":{"project":"q","item":"par","title":"큐의 부모","state":"claimed"},"open":0,"total":0,"truncated":false}`; string(raw) != want {
			t.Fatalf("가족 JSON = %s\n원하는 것 %s", raw, want)
		}

		gone, err := s.ItemSnapshot(ctx, "p", "orphan", nil)
		if err != nil || gone.Family.Err != nil {
			t.Fatal(err, gone.Family.Err)
		}
		gp := gone.Family.Family.Parent
		if !gone.Family.Family.ParentMissing || gp == nil || gp.ItemRef != (model.ItemRef{Project: "p", Item: "gone"}) || gp.Title != "" || gp.State != "" {
			t.Fatalf("원장에 없는 부모 = %+v (없음 %v)", gp, gone.Family.Family.ParentMissing)
		}
	})
}

// 읽기 범위(FamilyScope)는 같은 스냅숏에서 좌표의 프로젝트마다 잰다: 범위 밖 자식은 셈(열림 · 전체)에는 들고 범위 밖 수로만 드러나며
// 좌표 · 제목 · 상태가 목록에 없다. 범위 밖 부모는 요약 없이 표지만이다(원장에 없음이 아니다). 판정 오류는 가족 축의 실패다(다른 축은
// 산다). 잘림 표지는 범위 안 자식이 목록에 다 실렸는지다(범위 밖 수는 잘림이 아니다).
func TestItemSnapshotFamilyScope(t *testing.T) {
	onLedger(t, func(t *testing.T, s *Store) {
		ctx := context.Background()
		seed(t, s, "a")
		seed(t, s, "b")
		for _, c := range [][2]string{{"a", "par"}, {"a", "k1"}, {"b", "k2"}, {"b", "bpar"}, {"a", "akid"}} {
			mustItem(t, s, c[0], c[1])
		}
		pgExec(t, s, `UPDATE item SET title = '비밀 제목' WHERE project = 'b'`)
		pgExec(t, s, `UPDATE item SET state = 'done', close_reason = '끝' WHERE project = 'b' AND id = 'k2'`)
		childOf(t, s, "a", "k1", "", "par")
		childOf(t, s, "b", "k2", "a", "par")
		childOf(t, s, "a", "akid", "b", "bpar")

		var asked []string
		onlyA := func(_ context.Context, r ScopeReader, project string) (bool, error) {
			asked = append(asked, project)
			if _, err := r.GetProject(ctx, project); err != nil { // 재료를 같은 스냅숏에서 읽는다
				return false, err
			}
			return project == "a", nil
		}
		snap, err := s.ItemSnapshot(ctx, "a", "par", onlyA)
		if err != nil || snap.Family.Err != nil {
			t.Fatal(err, snap.Family.Err)
		}
		f := snap.Family.Family
		if f.Total != 2 || f.Open != 1 || f.OutOfScope != 1 || briefIDs(f.Children)[0] != "a/k1:open" || len(f.Children) != 1 ||
			f.Truncated || f.Unlisted() != 0 {
			t.Fatalf("범위 밖 자식 = %+v - 셈 2 · 열림 1 · 범위 밖 1, 목록은 a/k1 하나, 잘림 아님", f)
		}
		raw, _ := json.Marshal(f)
		if strings.Contains(string(raw), "k2") || strings.Contains(string(raw), "비밀") || strings.Contains(string(raw), `"b"`) {
			t.Fatalf("범위 밖 자식의 좌표 · 제목이 실렸다: %s", raw)
		}
		if slices.Sort(asked); !slices.Equal(asked, []string{"a", "b"}) {
			t.Fatalf("범위 판정은 프로젝트마다 한 번이어야 한다: %v", asked)
		}

		snap, err = s.ItemSnapshot(ctx, "a", "akid", onlyA)
		if err != nil || snap.Family.Err != nil {
			t.Fatal(err, snap.Family.Err)
		}
		f = snap.Family.Family
		if !f.ParentOutOfScope || f.Parent != nil || f.ParentMissing {
			t.Fatalf("범위 밖 부모 = %+v - 요약 없이 범위 밖 표지(원장에 없음 아님)", f)
		}
		if raw, _ := json.Marshal(f); strings.Contains(string(raw), "bpar") || strings.Contains(string(raw), "비밀") {
			t.Fatalf("범위 밖 부모의 좌표 · 제목이 실렸다: %s", raw)
		}

		// 판정 오류는 가족 축의 실패다 - 범위 안 · 밖으로 접지 않고, 갈래 축과 스냅숏은 산다.
		boom := func(context.Context, ScopeReader, string) (bool, error) {
			return false, errors.New("명부 못 읽음")
		}
		snap, err = s.ItemSnapshot(ctx, "a", "par", boom)
		if err != nil || snap.Family.Err == nil || snap.Branch.Err != nil || snap.Family.Family.Total != 0 {
			t.Fatalf("판정 오류 = %v 가족 %+v 갈래 %v", err, snap.Family, snap.Branch.Err)
		}
	})
}

// 가족 칸의 제목은 서버가 model.FamilyTitleLimit 룬에서 자르고 표지를 단다(부모 · 자식 둘 다) - 상한 이하는 그대로다.
func TestItemSnapshotFamilyClipsTitles(t *testing.T) {
	onLedger(t, func(t *testing.T, s *Store) {
		ctx := context.Background()
		seed(t, s, "p")
		for _, id := range []string{"par", "long", "edge"} {
			mustItem(t, s, "p", id)
		}
		long := strings.Repeat("가", model.FamilyTitleLimit+1)
		edge := strings.Repeat("나", model.FamilyTitleLimit)
		pgExec(t, s, `UPDATE item SET title = ? WHERE project = 'p' AND id = 'long'`, long)
		pgExec(t, s, `UPDATE item SET title = ? WHERE project = 'p' AND id = 'par'`, long)
		pgExec(t, s, `UPDATE item SET title = ? WHERE project = 'p' AND id = 'edge'`, edge)
		childOf(t, s, "p", "long", "", "par")
		childOf(t, s, "p", "edge", "", "par")

		snap, err := s.ItemSnapshot(ctx, "p", "par", nil)
		if err != nil || snap.Family.Err != nil {
			t.Fatal(err, snap.Family.Err)
		}
		got := map[string]model.ItemBrief{}
		for _, c := range snap.Family.Family.Children {
			got[c.Item] = c
		}
		if c := got["long"]; c.Title != strings.Repeat("가", model.FamilyTitleLimit) || !c.TitleTruncated {
			t.Fatalf("긴 제목 = %d 룬 잘림 %v", len([]rune(c.Title)), c.TitleTruncated)
		}
		if c := got["edge"]; c.Title != edge || c.TitleTruncated {
			t.Fatalf("상한 제목 = %d 룬 잘림 %v", len([]rune(c.Title)), c.TitleTruncated)
		}
		kid, err := s.ItemSnapshot(ctx, "p", "long", nil)
		if err != nil || kid.Family.Err != nil {
			t.Fatal(err, kid.Family.Err)
		}
		if p := kid.Family.Family.Parent; p == nil || len([]rune(p.Title)) != model.FamilyTitleLimit || !p.TitleTruncated {
			t.Fatalf("긴 부모 제목 = %+v", p)
		}
	})
}
