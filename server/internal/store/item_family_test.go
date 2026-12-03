package store

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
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
		snap, err := s.ItemSnapshot(ctx, "p", "par")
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
		if f.Children[0].Title != "c50" {
			t.Fatalf("목록에 제목이 안 실렸다: %+v", f.Children[0])
		}

		// 자식이 50 이하면 다 싣는다(상한 = 50 - 49 개로 잘리지 않는다).
		pgExec(t, s, `UPDATE item SET parent_id = NULL WHERE project = 'p' AND id = 'c00'`)
		snap, err = s.ItemSnapshot(ctx, "p", "par")
		if err != nil || snap.Family.Family.Total != 50 || len(snap.Family.Family.Children) != 50 || snap.Family.Family.Unlisted() != 0 {
			t.Fatalf("자식 50 = %v 전체 %d 목록 %d", err, snap.Family.Family.Total, len(snap.Family.Family.Children))
		}

		// 부모도 자식도 없는 카드는 빈 가족이다(못 읽음이 아니다).
		lone, err := s.ItemSnapshot(ctx, "p", "c00")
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
		snap, err := s.ItemSnapshot(ctx, "p", "par")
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
		snap, err := s.ItemSnapshot(ctx, "p", "par")
		s.snapshotGap = nil
		if err != nil || !fired || snap.Family.Err != nil {
			t.Fatalf("스냅숏 = %v (끼움 %v, 가족 %v)", err, fired, snap.Family.Err)
		}
		f := snap.Family.Family
		if f.Total != 2 || f.Open != 2 || !slices.Equal(briefIDs(f.Children), []string{"p/k1:open", "p/k2:open"}) {
			t.Fatalf("끼움 뒤 커밋이 섞였다: 전체 %d 열림 %d 목록 %v", f.Total, f.Open, briefIDs(f.Children))
		}
		next, err := s.ItemSnapshot(ctx, "p", "par")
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
		snap, err := s.ItemSnapshot(ctx, "p", "par")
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
		snap, err = s.ItemSnapshot(ctx, "p", "par")
		s.asideFault = nil
		if err != nil || snap.Branch.Err == nil || snap.Family.Err != nil || snap.Family.Family.Total != 1 {
			t.Fatalf("갈래 실패 = %v, 갈래 %v, 가족 %+v - 갈래만 실패여야 한다", err, snap.Branch.Err, snap.Family)
		}

		// 진짜 정의 표가 없을 때(갈래 SQL 실패)도 같다.
		pgExec(t, s, `ALTER TABLE project_subproject RENAME TO project_subproject_gone`)
		snap, err = s.ItemSnapshot(ctx, "p", "par")
		pgExec(t, s, `ALTER TABLE project_subproject_gone RENAME TO project_subproject`)
		if err != nil || snap.Branch.Err == nil || snap.Family.Err != nil || snap.Family.Family.Total != 1 {
			t.Fatalf("정의 표 없음 = %v, 갈래 %v, 가족 %+v", err, snap.Branch.Err, snap.Family)
		}

		s.asideFault = func(string) bool { return true }
		snap, err = s.ItemSnapshot(ctx, "p", "par")
		s.asideFault = nil
		if err != nil || snap.Branch.Err == nil || snap.Family.Err == nil || snap.Item.ID != "par" {
			t.Fatalf("두 축 실패 = %v, 갈래 %v, 가족 %v", err, snap.Branch.Err, snap.Family.Err)
		}
	})
}

// readAside 는 저장점까지 되돌린다: 실패한 보조 조회 뒤에도 같은 읽기 트랜잭션의 질의가 선다(축 하나의 배선과 무관하게 거름 자체를 잰다).
func TestReadAsideKeepsTheSnapshotAlive(t *testing.T) {
	onLedger(t, func(t *testing.T, s *Store) {
		ctx := context.Background()
		seed(t, s, "p")
		err := s.readTx(ctx, func(q *txConn) error {
			axisErr, err := s.readAside(ctx, q, "x", func() error {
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
			axisErr, err = s.readAside(ctx, q, "y", func() error { return nil })
			if err != nil || axisErr != nil {
				return fmt.Errorf("성공한 보조 조회 = 축 %v, 전체 %v", axisErr, err)
			}
			return nil
		})
		if err != nil {
			t.Fatal(err)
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
			snap, err := s.ItemSnapshot(ctx, c.project, "par")
			if err != nil || snap.Family.Err != nil {
				t.Fatal(err, snap.Family.Err)
			}
			got := briefIDs(snap.Family.Family.Children)
			slices.Sort(got)
			if !slices.Equal(got, c.want) || snap.Family.Family.Total != len(c.want) {
				t.Fatalf("%s/par 의 자식 = %v (전체 %d), 원하는 것 %v", c.project, got, snap.Family.Family.Total, c.want)
			}
		}

		snap, err := s.ItemSnapshot(ctx, "p", "c4")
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
		if want := `{"parent":{"project":"q","item":"par","title":"큐의 부모","state":"claimed"},"open":0,"total":0}`; string(raw) != want {
			t.Fatalf("가족 JSON = %s\n원하는 것 %s", raw, want)
		}

		gone, err := s.ItemSnapshot(ctx, "p", "orphan")
		if err != nil || gone.Family.Err != nil {
			t.Fatal(err, gone.Family.Err)
		}
		gp := gone.Family.Family.Parent
		if !gone.Family.Family.ParentMissing || gp == nil || gp.ItemRef != (model.ItemRef{Project: "p", Item: "gone"}) || gp.Title != "" || gp.State != "" {
			t.Fatalf("원장에 없는 부모 = %+v (없음 %v)", gp, gone.Family.Family.ParentMissing)
		}
	})
}
