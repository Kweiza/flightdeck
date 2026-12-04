package store

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/kweiza/flightdeck/internal/model"
)

// 판 28 원장은 두 표(board_view · board_view_pref)가 **모두 비었을 때만** 27 로 내린다: 내리면 두 표와 판 28 행만 사라지고 모양이 갓 깐 판 27
// 원장과 같으며, 다시 올리면 처음 판 28 과 같다. 판 27 원장 위에 올린 판 28 도 갓 깐 판 28 과 같다(옛 판 원장 위의 증분). 보기가 하나라도
// 있으면(공용 보기 하나 · 탭 자리가 딸린 개인 보기 하나) 아무것도 안 바꾸고 그 표 이름을 대고 거절한다.
func TestMigrateDownDropsOnlyEmptyViewTables(t *testing.T) {
	ctx := context.Background()
	_, fresh27 := ledgerAtVersion(t, 27)
	want27 := catalogSnapshot(t, fresh27)
	_, fresh28 := ledgerAtVersion(t, 28)
	want28 := catalogSnapshot(t, fresh28)
	if slices.Equal(want27, want28) {
		t.Fatal("판 27 과 28 의 카탈로그가 같다 - 맞대기의 좌표가 틀렸다")
	}

	path, s := ledgerAtVersion(t, 27)
	seed(t, s, "p") // 옛 판 원장에 행이 있다 - 증분은 기존 행을 안 건드린다
	items := pgCount(t, s, `SELECT count(*) FROM project`)
	if err := raiseLedger(t, path, 28, nil); err != nil {
		t.Fatalf("27→28 올리기: %v", err)
	}
	if got := catalogSnapshot(t, s); !slices.Equal(got, want28) {
		t.Fatalf("판 27 원장 위에 올린 판 28 이 갓 깐 판 28 과 다르다:\n받음 %v\n기대 %v", got, want28)
	}
	if n := pgCount(t, s, `SELECT count(*) FROM project`); n != items {
		t.Fatalf("올리기가 기존 행을 바꿨다: 프로젝트 %d → %d", items, n)
	}
	if err := MigrateTo(ctx, path, 27, quietLog()); err != nil {
		t.Fatalf("빈 표의 28→27 내림: %v", err)
	}
	if got := catalogSnapshot(t, s); !slices.Equal(got, want27) {
		t.Fatalf("28→27 내린 원장이 갓 깐 판 27 과 다르다:\n받음 %v\n기대 %v", got, want27)
	}
	if v := pgCount(t, s, `SELECT max(version) FROM schema_version`); v != 27 {
		t.Fatalf("내린 판이 %d 다", v)
	}
	if err := raiseLedger(t, path, 28, nil); err != nil {
		t.Fatalf("27→28 다시 올리기: %v", err)
	}
	if got := catalogSnapshot(t, s); !slices.Equal(got, want28) {
		t.Fatalf("다시 올린 판 28 이 갓 깐 판 28 과 다르다:\n받음 %v\n기대 %v", got, want28)
	}

	refusedDown := func(t *testing.T, path string, s *Store, table string) {
		t.Helper()
		before := catalogSnapshot(t, s)
		rows := func() int64 {
			return pgCount(t, s, `SELECT (SELECT count(*) FROM board_view) * 1000 + (SELECT count(*) FROM board_view_pref)`)
		}
		was := rows()
		err := MigrateTo(ctx, path, 27, quietLog())
		if err == nil || !strings.Contains(err.Error(), table+" 1행") || !strings.Contains(err.Error(), "아무것도 바꾸지 않았다") {
			t.Fatalf("행이 있는 표(%s)를 내렸거나 사유가 다르다: %v", table, err)
		}
		// 거절 글이 잃는 것과 되돌리는 길(판올림 전 덤프)을 댄다 - 「추가 전용 개정」(024 의 글)이 아니고, 없는 관리 길을 권하지 않는다.
		for _, want := range []string{"저장된 보기 · 탭 자리를 잃는다", "fd migrate --rollback", "FD_BACKUP_DIR"} {
			if !strings.Contains(err.Error(), want) {
				t.Fatalf("내림 거절 글에 %q 가 없다: %v", want, err)
			}
		}
		if strings.Contains(err.Error(), "추가 전용 개정") {
			t.Fatalf("보기 표의 내림 거절 글이 개정 이력의 글이다: %v", err)
		}
		if v := pgCount(t, s, `SELECT max(version) FROM schema_version`); v != 28 {
			t.Fatalf("거절했는데 판이 %d 다", v)
		}
		if got := catalogSnapshot(t, s); !slices.Equal(got, before) || rows() != was {
			t.Fatalf("거절했는데 원장이 바뀌었다(행 %d → %d)", was, rows())
		}
	}
	t.Run("공용 보기 하나", func(t *testing.T) {
		subprojectAccount(t, s, "a1")
		insertView(t, s, "v0000000000000001", "p", "", "a1")
		refusedDown(t, path, s, "board_view")
	})
	t.Run("탭 자리가 딸린 개인 보기 하나", func(t *testing.T) {
		path, s := ledgerAtVersion(t, 28)
		seed(t, s, "p")
		subprojectAccount(t, s, "a1")
		insertView(t, s, "v0000000000000002", "p", "a1", "a1")
		pgExec(t, s, `INSERT INTO board_view_pref(account, view_id, position, hidden) VALUES ('a1', 'v0000000000000002', 0, false)`)
		refusedDown(t, path, s, "board_view")
	})
}

// insertView 는 보기 한 행을 쓰기 트랜잭션으로 넣는다(판정 없이 - 저장 층 시험의 준비다). owner 가 비면 공용이다.
func insertView(t *testing.T, s *Store, id, project, owner, by string) {
	t.Helper()
	now := time.Now().UTC()
	if err := s.Tx(context.Background(), func(tx *Tx) error {
		_, err := tx.InsertBoardView(model.BoardView{ID: id, Project: project, Owner: owner, Name: "보기", Kind: "table", Spec: `{}`, Rev: 1,
			CreatedBy: by, CreatedAt: now, UpdatedBy: by, UpdatedAt: now})
		return err
	}); err != nil {
		t.Fatalf("보기 넣기: %v", err)
	}
}

// 보기 읽기 · 쓰기의 저장 층: 볼 수 있는 보기는 그 프로젝트의 공용 + 그 계정의 개인뿐이고(남의 개인 · 다른 프로젝트 0, 계정 없음은 공용만),
// 고치기 · 지우기는 본 개정의 행 하나에만 닿으며(다른 개정이면 실패), 탭 자리 갈아 끼우기는 그 사람 · 그 프로젝트의 행만 바꾼다. 프로젝트를
// 지우면 그 프로젝트의 보기와 딸린 탭 자리가 함께 지워지고 다른 프로젝트의 것은 남는다.
func TestBoardViewStoreScopesAndRemoval(t *testing.T) {
	onLedger(t, func(t *testing.T, s *Store) {
		ctx := context.Background()
		seed(t, s, "p")
		seed(t, s, "q")
		subprojectAccount(t, s, "a1")
		subprojectAccount(t, s, "a2")
		insertView(t, s, "v0000000000000001", "p", "", "a1")   // p 공용
		insertView(t, s, "v0000000000000002", "p", "a1", "a1") // p 의 a1 개인
		insertView(t, s, "v0000000000000003", "p", "a2", "a2") // p 의 a2 개인
		insertView(t, s, "v0000000000000004", "q", "", "a1")   // q 공용
		ids := func(vs []model.BoardView) string {
			var out []string
			for _, v := range vs {
				out = append(out, v.ID[len(v.ID)-1:])
			}
			return strings.Join(out, ",")
		}
		for _, c := range []struct{ project, account, want string }{
			{"p", "a1", "1,2"}, {"p", "a2", "1,3"}, {"p", "", "1"}, {"q", "a1", "4"},
		} {
			views, prefs, err := s.BoardViews(ctx, c.project, c.account)
			if err != nil {
				t.Fatal(err)
			}
			if got := ids(views); got != c.want || len(prefs) != 0 {
				t.Errorf("%s · %q 가 보는 보기 = %q(탭 %d) - %q 여야 한다", c.project, c.account, got, len(prefs), c.want)
			}
		}
		// 없는 프로젝트는 빈 목록이 아니라 없음이다(읽기 스냅숏 안에서 잰다 - 화면이 404 하나를 본다).
		var nf *NotFoundError
		if _, _, err := s.BoardViews(ctx, "r", "a1"); !errors.As(err, &nf) {
			t.Errorf("없는 프로젝트의 보기 목록 = %v - NotFoundError 여야 한다", err)
		}

		err := s.Tx(ctx, func(tx *Tx) error {
			v, found, err := tx.BoardView("v0000000000000001")
			if err != nil || !found {
				t.Fatalf("보기 1 을 못 읽었다: %v %v", found, err)
			}
			if _, found, _ := tx.BoardView("v00000000000000ff"); found {
				t.Fatal("없는 보기를 찾았다")
			}
			v.Name, v.Rev = "고친 이름", 2
			if _, err := tx.UpdateBoardView(v, 5); err == nil {
				t.Fatal("다른 개정(5)의 고치기가 닿았다")
			}
			if _, err := tx.UpdateBoardView(v, 1); err != nil {
				return err
			}
			if n, err := tx.CountBoardViews("p", ""); err != nil || n != 1 {
				t.Fatalf("p 공용 수 = %d %v", n, err)
			}
			if n, err := tx.CountBoardViews("p", "a1"); err != nil || n != 1 {
				t.Fatalf("p 의 a1 개인 수 = %d %v", n, err)
			}
			if err := tx.ReplaceViewPrefs("p", "a1", []model.BoardViewPref{{ViewID: "v0000000000000002", Position: 0},
				{ViewID: "v0000000000000001", Position: 1, Hidden: true}}); err != nil {
				return err
			}
			if err := tx.ReplaceViewPrefs("q", "a1", []model.BoardViewPref{{ViewID: "v0000000000000004", Position: 0}}); err != nil {
				return err
			}
			// p 를 다시 갈아 끼워도 q 의 자리는 그대로다.
			return tx.ReplaceViewPrefs("p", "a1", []model.BoardViewPref{{ViewID: "v0000000000000001", Position: 0}})
		})
		if err != nil {
			t.Fatal(err)
		}
		if _, prefs, _ := s.BoardViews(ctx, "q", "a1"); len(prefs) != 1 {
			t.Fatalf("p 의 탭을 갈아 끼웠는데 q 의 탭이 %d 행이다", len(prefs))
		}
		if _, prefs, _ := s.BoardViews(ctx, "p", "a1"); len(prefs) != 1 || prefs[0].ViewID != "v0000000000000001" || prefs[0].Hidden {
			t.Fatalf("p 의 탭 = %+v", prefs)
		}
		if err := s.Tx(ctx, func(tx *Tx) error { return tx.DeleteBoardView("v0000000000000003", 9) }); err == nil {
			t.Fatal("다른 개정(9)의 지우기가 닿았다")
		}

		counts, err := s.ProjectRefCounts(ctx, "p")
		if err != nil {
			t.Fatal(err)
		}
		if counts["board_view"] != 3 {
			t.Fatalf("p 의 보기 셈 = %d - 3 이어야 한다", counts["board_view"])
		}
		if _, err := s.RemoveProject(ctx, "p", Actor{}, At(time.Now())); err != nil {
			t.Fatalf("보기만 있는 프로젝트를 못 지웠다: %v", err)
		}
		if n := pgCount(t, s, `SELECT count(*) FROM board_view WHERE project = 'p'`); n != 0 {
			t.Fatalf("p 를 지웠는데 보기 %d 개가 남았다", n)
		}
		if n := pgCount(t, s, `SELECT count(*) FROM board_view_pref`); n != 1 {
			t.Fatalf("p 를 지운 뒤 탭 자리가 %d 행이다(q 의 것 1 이어야 한다)", n)
		}
		if n := pgCount(t, s, `SELECT count(*) FROM board_view WHERE project = 'q'`); n != 1 {
			t.Fatal("p 를 지우면서 q 의 보기가 사라졌다")
		}
	})
}

// TestBoardViewWritesReturnTheStoredRow 는 보기 넣기 · 고치기가 원장에 남은 꼴을 돌려주는가다: 나노초가 든 시각으로 써도 돌려받은 시각이 다시
// 읽은 행의 시각(저장 해상도 - 마이크로초)과 같다. 응답 · 멱등 기록이 이 값을 싣는다 - 시계가 나노초인 기계에서 만든 응답과 목록이 갈리지 않게.
func TestBoardViewWritesReturnTheStoredRow(t *testing.T) {
	onLedger(t, func(t *testing.T, s *Store) {
		ctx := context.Background()
		seed(t, s, "p")
		subprojectAccount(t, s, "a1")
		at := time.Date(2026, 12, 5, 1, 2, 3, 123456789, time.UTC)
		var made, upd model.BoardView
		if err := s.Tx(ctx, func(tx *Tx) error {
			var err error
			if made, err = tx.InsertBoardView(model.BoardView{ID: "v00000000000000a1", Project: "p", Name: "보기", Kind: "table", Spec: `{}`, Rev: 1,
				CreatedBy: "a1", CreatedAt: at, UpdatedBy: "a1", UpdatedAt: at}); err != nil {
				return err
			}
			next := made
			next.Rev, next.Name, next.UpdatedAt = 2, "고친 보기", at.Add(time.Second)
			upd, err = tx.UpdateBoardView(next, 1)
			return err
		}); err != nil {
			t.Fatal(err)
		}
		views, _, err := s.BoardViews(ctx, "p", "a1")
		if err != nil || len(views) != 1 {
			t.Fatalf("보기 목록 = %v (%v)", views, err)
		}
		got := views[0]
		if !made.CreatedAt.Equal(got.CreatedAt) || made.CreatedAt.Nanosecond()%1000 != 0 {
			t.Errorf("넣기가 돌려준 만든 때 %v - 다시 읽은 %v 와 같아야 한다(저장 해상도)", made.CreatedAt, got.CreatedAt)
		}
		if !upd.UpdatedAt.Equal(got.UpdatedAt) || upd.UpdatedAt.Nanosecond()%1000 != 0 || got.Rev != 2 {
			t.Errorf("고치기가 돌려준 고친 때 %v - 다시 읽은 %v 와 같아야 한다", upd.UpdatedAt, got.UpdatedAt)
		}
	})
}
