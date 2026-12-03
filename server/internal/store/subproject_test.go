package store

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/kweiza/flightdeck/internal/model"
	"github.com/kweiza/flightdeck/internal/store/pg"
	"github.com/kweiza/flightdeck/internal/store/storetest"
)

// subprojectAccount 는 개정의 author FK 대상 계정 하나를 넣는다.
func subprojectAccount(t *testing.T, s *Store, id string) {
	t.Helper()
	pgExec(t, s, `INSERT INTO account(id, login, display_name, role, created_at) VALUES (?, ?, ?, 'admin', ?)`, id, id, id,
		fmtTime(time.Now()))
}

// reviseSubproject 는 개정 하나를 쓰기 트랜잭션으로 쓴다(머리 + 1). 판정은 안 한다 - 저장 층 시험의 준비다.
func reviseSubproject(t *testing.T, s *Store, project string, r model.SubprojectRevision, after []string) {
	t.Helper()
	if err := s.Tx(context.Background(), func(x *Tx) error {
		head, err := x.SubprojectHead(project)
		if err != nil {
			return err
		}
		r.Rev, r.At = head+1, time.Now()
		_, err = x.ReviseSubproject(project, r, after, true)
		return err
	}); err != nil {
		t.Fatalf("개정 쓰기: %v", err)
	}
}

// ackRevision 은 정의를 안 바꾸는 ack 개정이다(기기 m1 의 CLI).
func ackRevision() model.SubprojectRevision {
	return model.SubprojectRevision{Op: model.SubprojectAck, Reason: "이대로 둔다", Author: "a1", Machine: "m1", Via: "cli",
		BaseSHA: "abc", BaseTop: []string{"server"}}
}

// ackRowSQL 은 개정 표에 ack 한 줄을 SQL 로 넣는다(rev 1). 판 25 아래 원장의 준비다 - 이 바이너리의 개정 쓰기(ReviseSubproject)는
// 판 25 의 고정 셈 칸까지 적어 그 아래 판 원장에는 못 쓴다(서버는 판이 같은 원장만 연다).
func ackRowSQL(t *testing.T, s *Store, project string) {
	t.Helper()
	pgExec(t, s, `INSERT INTO project_subproject_revision(project, rev, at, op, reason, author, machine, via, base_sha, base_top)
		VALUES (?, 1, ?, 'ack', 'r', 'a1', 'm1', 'cli', 'abc', '["server"]')`, project, fmtTime(time.Now()))
}

// catalogSnapshot 은 public 스키마의 칸 · 제약 · 인덱스 · 트리거 · 권한을 한 줄씩 낸다. 증분을 깔고 걷은 뒤 모양이 같은지 잰다.
func catalogSnapshot(t *testing.T, s *Store) []string {
	t.Helper()
	return catalogNames(t, s, "카탈로그", `
		SELECT 'col ' || table_name || '.' || column_name || ' ' || data_type || ' ' || is_nullable || ' ' || coalesce(column_default, '')
		  FROM information_schema.columns WHERE table_schema = 'public'
		UNION ALL SELECT 'con ' || conrelid::regclass::text || ' ' || conname || ' ' || pg_get_constraintdef(oid)
		  FROM pg_constraint WHERE connamespace = 'public'::regnamespace
		UNION ALL SELECT 'idx ' || indexdef FROM pg_indexes WHERE schemaname = 'public'
		UNION ALL SELECT 'trg ' || pg_get_triggerdef(oid) FROM pg_trigger WHERE NOT tgisinternal
		UNION ALL SELECT 'acl ' || relname || ' ' || coalesce(relacl::text, '') FROM pg_class
		  WHERE relnamespace = 'public'::regnamespace AND relkind IN ('r', 'S')
		ORDER BY 1`)
}

// 판 24 원장은 두 표가 **모두 비었을 때만** 23 으로 내린다: 내리면 두 표와 판 24 행만 사라지고 모양이 갓 깐 판 23 원장과 같으며,
// 다시 올리면 처음 판 24 와 같다. 행이 하나라도 있으면(ack 개정 하나 · 정의 하나) 아무것도 안 바꾸고 그 표 이름을 대고 거절한다.
func TestMigrateDownDropsOnlyEmptySubprojectTables(t *testing.T) {
	ctx := context.Background()
	_, fresh23 := ledgerAtVersion(t, 23)
	want23 := catalogSnapshot(t, fresh23)

	path, s := ledgerAtVersion(t, 24)
	at24 := catalogSnapshot(t, s)
	if slices.Equal(at24, want23) {
		t.Fatal("판 23 과 24 의 카탈로그가 같다 - 맞대기의 좌표가 틀렸다")
	}
	if err := MigrateTo(ctx, path, 23, quietLog()); err != nil {
		t.Fatalf("빈 표의 24→23 내림: %v", err)
	}
	if got := catalogSnapshot(t, s); !slices.Equal(got, want23) {
		t.Fatalf("24→23 내린 원장이 갓 깐 판 23 과 다르다:\n받음 %v\n기대 %v", got, want23)
	}
	if v := pgCount(t, s, `SELECT max(version) FROM schema_version`); v != 23 {
		t.Fatalf("내린 판이 %d 다", v)
	}
	if err := raiseLedger(t, path, 24, nil); err != nil {
		t.Fatalf("23→24 다시 올리기: %v", err)
	}
	if got := catalogSnapshot(t, s); !slices.Equal(got, at24) {
		t.Fatalf("다시 올린 판 24 가 처음과 다르다:\n받음 %v\n기대 %v", got, at24)
	}

	refusedDown := func(t *testing.T, path string, s *Store, table string) {
		t.Helper()
		before := catalogSnapshot(t, s)
		rows := pgCount(t, s, `SELECT (SELECT count(*) FROM project_subproject) * 1000 + (SELECT count(*) FROM project_subproject_revision)`)
		err := MigrateTo(ctx, path, 23, quietLog())
		if err == nil || !strings.Contains(err.Error(), table+" 1행") || !strings.Contains(err.Error(), "아무것도 바꾸지 않았다") {
			t.Fatalf("행이 있는 표(%s)를 내렸거나 사유가 다르다: %v", table, err)
		}
		if v := pgCount(t, s, `SELECT max(version) FROM schema_version`); v != 24 {
			t.Fatalf("거절했는데 판이 %d 다", v)
		}
		after := pgCount(t, s, `SELECT (SELECT count(*) FROM project_subproject) * 1000 + (SELECT count(*) FROM project_subproject_revision)`)
		if got := catalogSnapshot(t, s); !slices.Equal(got, before) || after != rows {
			t.Fatalf("거절했는데 원장이 바뀌었다(행 %d → %d)", rows, after)
		}
	}
	t.Run("ack 개정 하나", func(t *testing.T) {
		seed(t, s, "p")
		subprojectAccount(t, s, "a1")
		ackRowSQL(t, s, "p")
		refusedDown(t, path, s, "project_subproject_revision")
	})
	t.Run("정의 하나", func(t *testing.T) {
		path, s := ledgerAtVersion(t, 24)
		seed(t, s, "p")
		pgExec(t, s, `INSERT INTO project_subproject VALUES ('p', 'board', '["board"]', ?, ?)`, fmtTime(time.Now()), fmtTime(time.Now()))
		refusedDown(t, path, s, "project_subproject")
	})
}

// 서브 프로젝트 화면(SubprojectSnapshot)은 한 시점이다: 정의를 읽은 뒤 다른 연결이 개정을 커밋해도 머리 · 정의에 섞이지 않는다 -
// 화면이 그 머리를 expected_rev 로 돌려보내므로, 둘이 다른 시점이면 본 적 없는 정의에 맞춘 쓰기가 통과한다. 다음 읽기는 다 본다.
func TestSubprojectSnapshotIsOneMoment(t *testing.T) {
	onLedger(t, func(t *testing.T, s *Store) {
		ctx := context.Background()
		seed(t, s, "p")
		subprojectAccount(t, s, "a1")
		fired := false
		s.snapshotGap = func() {
			if fired {
				return
			}
			fired = true
			r := ackRevision()
			r.Op, r.Name, r.BaseSHA, r.BaseTop = model.SubprojectSet, "board", "", nil
			reviseSubproject(t, s, "p", r, []string{"board"})
		}
		snap, err := s.SubprojectSnapshot(ctx, "p", SubprojectHistoryMax, true, time.Time{})
		s.snapshotGap = nil
		if err != nil || !fired {
			t.Fatalf("스냅숏 = %v (끼움 %v)", err, fired)
		}
		if snap.Rev != 0 || len(snap.Defs) != 0 || len(snap.History) != 0 {
			t.Fatalf("끼움 뒤 커밋이 스냅숏에 섞였다: 머리 %d · 정의 %v · 이력 %d", snap.Rev, snap.Defs, len(snap.History))
		}
		next, err := s.SubprojectSnapshot(ctx, "p", SubprojectHistoryMax, true, time.Time{})
		if err != nil || next.Rev != 1 || len(next.Defs) != 1 || len(next.History) != 1 {
			t.Fatalf("다음 읽기가 끼운 개정을 못 봤다: %+v, %v", next, err)
		}
		if _, err := s.SubprojectSnapshot(ctx, "nope", 0, true, time.Time{}); !errors.Is(err, ErrNotFound) {
			t.Fatalf("없는 프로젝트: %v", err)
		}
	})
}

// 이력은 최근 개정부터 historyLimit 개까지다: 더 있으면 HistoryMore, 0 이면 이력을 안 읽고, 상한(SubprojectHistoryMax)보다 큰
// 요청은 상한으로 줄인다.
func TestSubprojectSnapshotPagesHistory(t *testing.T) {
	onLedger(t, func(t *testing.T, s *Store) {
		ctx := context.Background()
		seed(t, s, "p")
		subprojectAccount(t, s, "a1")
		pgExec(t, s, `INSERT INTO project_subproject_revision(project, rev, at, op, reason, author, machine, via, base_sha, base_top)
			SELECT 'p', g, ?, 'ack', 'r', 'a1', 'm1', 'cli', 'abc', '["server"]' FROM generate_series(1, ?) g`,
			fmtTime(time.Now()), SubprojectHistoryMax+1)
		revs := func(snap SubprojectSnapshot) []int64 {
			out := []int64{}
			for _, r := range snap.History {
				out = append(out, r.Rev)
			}
			return out
		}
		top := int64(SubprojectHistoryMax + 1)
		for _, c := range []struct {
			limit int
			n     int
			first int64
			more  bool
		}{
			{0, 0, 0, false},
			{2, 2, top, true},
			{SubprojectHistoryMax, SubprojectHistoryMax, top, true},
			{SubprojectHistoryMax + 50, SubprojectHistoryMax, top, true},
		} {
			snap, err := s.SubprojectSnapshot(ctx, "p", c.limit, true, time.Time{})
			if err != nil {
				t.Fatalf("한도 %d: %v", c.limit, err)
			}
			got := revs(snap)
			if len(got) != c.n || snap.HistoryMore != c.more || snap.Rev != top || (c.n > 0 && (got[0] != c.first || got[1] != c.first-1)) {
				t.Errorf("한도 %d: 이력 %d 개(첫 %v) · 더 %v · 머리 %d", c.limit, len(got), got[:min(2, len(got))], snap.HistoryMore, snap.Rev)
			}
		}
		seed(t, s, "q")
		reviseSubproject(t, s, "q", ackRevision(), nil)
		if snap, err := s.SubprojectSnapshot(ctx, "q", 5, true, time.Time{}); err != nil || len(snap.History) != 1 || snap.HistoryMore {
			t.Fatalf("한도보다 적은 이력: %d 개 · 더 %v (%v)", len(snap.History), snap.HistoryMore, err)
		}
	})
}

// 전역 잠금 안에서 도는 서브 프로젝트 질의는 PK 나 색인을 탄다(행 수는 작지만 잠금 아래 훑기는 모든 쓰기를 세운다). 행이 적으면
// 계획기가 순차 훑기를 고르므로 그 선택지를 끄고 키가 **쓰일 수 있는지**를 본다.
func TestSubprojectQueriesUseKeys(t *testing.T) {
	onLedger(t, func(t *testing.T, s *Store) {
		ctx := context.Background()
		c, err := s.DB().Conn(ctx)
		if err != nil {
			t.Fatal(err)
		}
		defer c.Close()
		if _, err := c.ExecContext(ctx, "SET enable_seqscan = off"); err != nil {
			t.Fatal(err)
		}
		defer c.ExecContext(ctx, "RESET enable_seqscan")
		for _, q := range []struct{ name, sql, key string }{
			{"정의", `SELECT name, paths, created_at, updated_at FROM project_subproject WHERE project = 'p' ORDER BY name`,
				"project_subproject_pkey"},
			{"머리", `SELECT COALESCE(MAX(rev), 0) FROM project_subproject_revision WHERE project = 'p'`,
				"project_subproject_revision_pkey"},
			{"이력", `SELECT rev FROM project_subproject_revision r WHERE r.project = 'p' ORDER BY r.rev DESC LIMIT 201`,
				"project_subproject_revision_pkey"},
			{"멱등 키", `SELECT project FROM project_subproject_revision WHERE idem_key = 'k'`,
				"project_subproject_revision_idem"},
			{"남의 개정", `SELECT count(*) FROM project_subproject_revision r JOIN session s ON s.id = r.session_id
				WHERE r.project <> s.project AND s.project = 'p'`, "project_subproject_revision_by_session"},
		} {
			rows, err := c.QueryContext(ctx, "EXPLAIN "+q.sql)
			if err != nil {
				t.Fatalf("%s: %v", q.name, err)
			}
			var plan strings.Builder
			for rows.Next() {
				var line string
				if err := rows.Scan(&line); err != nil {
					t.Fatal(err)
				}
				plan.WriteString(line + "\n")
			}
			rows.Close()
			if !strings.Contains(plan.String(), q.key) {
				t.Errorf("%s 질의가 %s 를 안 탄다:\n%s", q.name, q.key, plan.String())
			}
		}

		// 멱등 재생의 「그 개정 직후 값」(SubprojectAfter)은 코드의 문장 그대로 일반 계획을 잰다: 다음 개정은 이름 색인의 (project,
		// name, rev) 범위 한 칸(정렬 없이 LIMIT 1 에서 멈춘다), 지금 정의는 PK 점 조회다. PK (project, rev) 로 읽고 이름을 사후에
		// 거르면 그 프로젝트의 rev 뒤 개정을 전역 잠금 아래에서 다 훑는다. 정의 지우기(rm)의 고정 셈(SubprojectPinned)은 고정 있는
		// 행만 담는 부분 색인(item_by_subproject_pin)의 (project, subproject_pin) 범위다 - 프로젝트 항목 색인으로 읽고 이름을 사후에
		// 거르면 그 프로젝트의 항목 이력을 전역 잠금 아래에서 다 훑는다.
		simple := pgx.QueryExecModeSimpleProtocol
		if _, err := c.ExecContext(ctx, `SET plan_cache_mode = force_generic_plan`, simple); err != nil {
			t.Fatal(err)
		}
		defer c.ExecContext(ctx, "RESET plan_cache_mode", simple)
		for i, q := range []struct{ name, sql, args, key, cond string }{
			{"뒤 값 - 다음 개정", subprojectNextRevisionSQL, "'p', 'a', 3", "project_subproject_revision_by_name", "rev > $3"},
			{"뒤 값 - 지금 정의", subprojectDefPathsSQL, "'p', 'a'", "project_subproject_pkey", "name = $2"},
			{"고정 셈", subprojectPinnedSQL, "'open', 'claimed', 'open', 'claimed', 'p', 'a'", "item_by_subproject_pin",
				"subproject_pin = $6"},
		} {
			bound, err := enginePG.bind(q.sql)
			if err != nil {
				t.Fatal(err)
			}
			name := "sp" + strconv.Itoa(i)
			if _, err := c.ExecContext(ctx, "PREPARE "+name+" AS "+bound, simple); err != nil {
				t.Fatalf("%s PREPARE: %v", q.name, err)
			}
			var raw string
			if err := c.QueryRowContext(ctx, "EXPLAIN (FORMAT JSON) EXECUTE "+name+"("+q.args+")", simple).Scan(&raw); err != nil {
				t.Fatalf("%s EXPLAIN: %v", q.name, err)
			}
			var plans []struct {
				Plan planNode `json:"Plan"`
			}
			if err := json.Unmarshal([]byte(raw), &plans); err != nil || len(plans) != 1 {
				t.Fatalf("%s 계획을 못 읽었다(%v): %s", q.name, err, raw)
			}
			var used []string
			sorted := false
			plans[0].Plan.walk(func(n planNode) {
				if n.Index != "" {
					used = append(used, n.Index+" ["+n.IndexCond+"]")
				}
				sorted = sorted || n.Type == "Sort" || n.Type == "Incremental Sort"
			})
			if len(used) != 1 || !strings.HasPrefix(used[0], q.key+" [") || !strings.Contains(used[0], q.cond) || sorted {
				t.Errorf("%s 의 일반 계획이 %s 범위(%s) 하나가 아니다(색인 %q · 정렬 %v):\n%s", q.name, q.key, q.cond, used, sorted, raw)
			}
		}
	})
}

// 프로젝트 지우기는 서브 프로젝트 개정을 막는 셈으로 센다: 자기 개정(project_subproject_revision - 추가 전용이라 못 지운다)과, 남의
// 프로젝트 개정이 이 프로젝트의 세션을 가리키는 것(subproject_revision_foreign - 그 세션을 지우면 FK 가 깨진다). 둘 다 미리 세기와
// 트랜잭션 안 재-판정이 같은 셈으로 거절하고 아무것도 안 지운다. 셈 전부(ProjectRefCountsAll)도 같은 값이다.
func TestRemoveProjectRefusesWithSubprojectRevisions(t *testing.T) {
	onLedger(t, func(t *testing.T, s *Store) {
		ctx := context.Background()
		seed(t, s, "p")
		seed(t, s, "q")
		subprojectAccount(t, s, "a1")
		sq := mustSession(t, s, "q", "cc-q")
		r := ackRevision()
		r.Via, r.SessionID = "session", sq.ID // q 의 세션으로 p 의 개정을 남겼다
		reviseSubproject(t, s, "p", r, nil)

		all, err := s.ProjectRefCountsAll(ctx)
		if err != nil {
			t.Fatal(err)
		}
		for _, c := range []struct {
			project, key, why string
		}{
			{"p", "project_subproject_revision", "서브 프로젝트 개정이 1건"},
			{"q", "subproject_revision_foreign", "서브 프로젝트 개정"},
		} {
			counts, err := s.ProjectRefCounts(ctx, c.project)
			if err != nil {
				t.Fatal(err)
			}
			if counts[c.key] != 1 || all[c.project][c.key] != 1 {
				t.Fatalf("%s 의 %s 셈이 %d(전부 %d) 다 - 1 이어야 한다", c.project, c.key, counts[c.key], all[c.project][c.key])
			}
			if ok, why := JudgeProjectRemoval(counts); ok || !strings.Contains(why, c.why) {
				t.Fatalf("%s: 판정 ok=%v 사유 %q", c.project, ok, why)
			}
			var refused *RemovalRefusedError
			if _, err := s.RemoveProject(ctx, c.project, Actor{}, At(time.Now())); !errors.As(err, &refused) {
				t.Fatalf("%s 를 지웠거나 다른 오류다: %v", c.project, err)
			}
		}
		if n := pgCount(t, s, `SELECT count(*) FROM project WHERE id IN ('p', 'q')`); n != 2 {
			t.Fatalf("거절했는데 프로젝트가 %d 개 남았다", n)
		}
		if n := pgCount(t, s, `SELECT count(*) FROM session WHERE id = ?`, sq.ID); n != 1 {
			t.Fatal("거절했는데 세션이 지워졌다")
		}
	})
}

// importTargetAt 은 빈 Postgres 원장을 판 v 까지 깐 이관 대상이다. 연결을 놓아 두는 Store 다(이관은 다른 연결이 없어야 한다).
func importTargetAt(t *testing.T, v int) (string, *Store) {
	t.Helper()
	dsn := storetest.NewBare(t, "")
	if err := MigrateTo(context.Background(), dsn, v, quietLog()); err != nil {
		t.Fatalf("이관 대상을 판 %d 로: %v", v, err)
	}
	s := pgOpen(t, dsn)
	s.db.raw.SetMaxIdleConns(0)
	return dsn, s
}

// 이관 · 대조는 대상의 **실제 판**으로 이관 밖 표 · 칸을 고른다: 판 22 · 23 대상은 그 표를 묻지 않고(없다), 판 24 · 25 대상은 두 표가
// 있고 비어야 하며, 판 25 대상은 더한 칸이 모두 NULL 이어야 한다(칸 모양은 subproject_pin_test.go). 없거나 행이 있으면 그 표 이름을
// 대고 거절하고(예행도) 아무것도 옮기지 않는다. 옮긴 뒤 그 표에 행이 생기면 대조가 거절한다.
func TestImportTargetChecksPGOnlyTablesByItsVersion(t *testing.T) {
	ctx := context.Background()
	for _, v := range []int{pg.ImportVersion, 23, 24, 25} {
		dsn, dst := importTargetAt(t, v)
		src := importSource(t, importSeed)
		if _, err := importLedger(t, ctx, src, dsn, TransferOptions{}); err != nil {
			t.Fatalf("판 %d 대상: %v", v, err)
		}
		settleLedger(t, dsn)
		if _, err := VerifySQLite(ctx, src, dsn, quietLog()); err != nil {
			t.Fatalf("판 %d 대상의 대조: %v", v, err)
		}
		if v >= 24 {
			pgExec(t, dst, `INSERT INTO project_subproject VALUES ('p', 'board', '["board"]', ?, ?)`, fmtTime(time.Now()), fmtTime(time.Now()))
			settleLedger(t, dsn)
			if _, err := VerifySQLite(ctx, src, dsn, quietLog()); err == nil || !strings.Contains(err.Error(), "project_subproject 에 행이 있다") {
				t.Fatalf("옮긴 뒤 이관 밖 표에 행이 생겼는데 대조가 받았다: %v", err)
			}
		}
	}

	for _, c := range []struct {
		name, table, why string
		spoil            func(t *testing.T, s *Store)
	}{
		{"정의 행", "project_subproject", "행이 있다", func(t *testing.T, s *Store) {
			seed(t, s, "x")
			pgExec(t, s, `INSERT INTO project_subproject VALUES ('x', 'board', '["board"]', ?, ?)`, fmtTime(time.Now()), fmtTime(time.Now()))
		}},
		{"ack 개정", "project_subproject_revision", "행이 있다", func(t *testing.T, s *Store) {
			seed(t, s, "x")
			subprojectAccount(t, s, "a1")
			ackRowSQL(t, s, "x")
		}},
		{"표가 없다", "project_subproject", "가 없다", func(t *testing.T, s *Store) {
			pgExec(t, s, `DROP TABLE project_subproject`)
		}},
		{"같은 이름 빈 뷰", "project_subproject", "일반 표가 아니다", func(t *testing.T, s *Store) {
			pgExec(t, s, `DROP TABLE project_subproject`)
			pgExec(t, s, `CREATE VIEW project_subproject AS SELECT 'p'::text AS project WHERE false`)
		}},
	} {
		t.Run(c.name, func(t *testing.T) {
			dsn, dst := importTargetAt(t, 24)
			c.spoil(t, dst)
			before := targetRows(t, dst)
			src := importSource(t, importSeed)
			for _, dry := range []bool{true, false} {
				_, err := importLedger(t, ctx, src, dsn, TransferOptions{DryRun: dry})
				if err == nil || !strings.Contains(err.Error(), c.table) || !strings.Contains(err.Error(), c.why) {
					t.Fatalf("예행 %v: %s 대상을 받았거나 사유가 다르다: %v", dry, c.name, err)
				}
			}
			if after := targetRows(t, dst); after != before {
				t.Fatalf("거절했는데 대상 행 수가 %d → %d", before, after)
			}
		})
	}

	// 대조도 같은 판정이다: 옮긴 뒤 이관 밖 표가 같은 이름의 빈 뷰로 바뀌면 「있고 비었다」가 아니다.
	t.Run("대조 - 같은 이름 빈 뷰", func(t *testing.T) {
		dsn, dst := importTargetAt(t, 24)
		src := importSource(t, importSeed)
		if _, err := importLedger(t, ctx, src, dsn, TransferOptions{}); err != nil {
			t.Fatal(err)
		}
		settleLedger(t, dsn)
		if _, err := VerifySQLite(ctx, src, dsn, quietLog()); err != nil {
			t.Fatalf("전제가 깨졌다 - 온전한 대상의 대조: %v", err)
		}
		pgExec(t, dst, `ALTER TABLE project_subproject_revision RENAME TO project_subproject_revision_old`)
		pgExec(t, dst, `CREATE VIEW project_subproject_revision AS SELECT 1::bigint AS rev WHERE false`)
		settleLedger(t, dsn)
		if _, err := VerifySQLite(ctx, src, dsn, quietLog()); err == nil || !strings.Contains(err.Error(), "project_subproject_revision 가 일반 표가 아니다") {
			t.Fatalf("이관 밖 표 자리의 빈 뷰를 대조가 받았거나 사유가 다르다: %v", err)
		}
	})
}

// captureReader 는 받은 질의 글을 모으고 inner 에 넘긴다.
type captureReader struct {
	inner   Reader
	queries []string
}

func (c *captureReader) QueryContext(ctx context.Context, q string, args ...any) (*rowSet, error) {
	c.queries = append(c.queries, q)
	return c.inner.QueryContext(ctx, q, args...)
}

func (c *captureReader) QueryRowContext(ctx context.Context, q string, args ...any) *row {
	c.queries = append(c.queries, q)
	return c.inner.QueryRowContext(ctx, q, args...)
}

// 이력은 base_top 을 물었을 때만 그 칸을 SELECT 한다: 안 물은 읽기는 질의 글에 그 칸이 없고(원장에서 그 바이트를 끌어오지 않는다)
// 그 칸이 해석할 수 없는 값이어도 읽힌다. 물은 읽기는 그 칸을 읽고 해석한다 - 그래서 깨진 값이면 실패한다.
func TestSubprojectHistorySelectsBaseTopOnlyWhenAsked(t *testing.T) {
	onLedger(t, func(t *testing.T, s *Store) {
		ctx := context.Background()
		seed(t, s, "p")
		subprojectAccount(t, s, "a1")
		pgExec(t, s, `INSERT INTO project_subproject_revision(project, rev, at, op, reason, author, machine, via, base_sha, base_top)
			VALUES ('p', 1, ?, 'ack', 'r', 'a1', 'm1', 'cli', 'abc', 'not json')`, fmtTime(time.Now()))

		snap, err := s.SubprojectSnapshot(ctx, "p", 5, false, time.Time{})
		if err != nil || len(snap.History) != 1 || snap.History[0].BaseSHA != "abc" || snap.History[0].BaseTop != nil {
			t.Fatalf("base_top 을 안 물은 이력: %+v, %v - 그 칸 없이 읽혀야 한다", snap.History, err)
		}
		if _, err := s.SubprojectSnapshot(ctx, "p", 5, true, time.Time{}); err == nil || !strings.Contains(err.Error(), "base_top") {
			t.Fatalf("base_top 을 물은 이력이 그 칸을 안 읽었다: %v", err)
		}
		for _, asked := range []bool{false, true} {
			cr := &captureReader{}
			if err := s.readTx(ctx, func(tx *txConn) error {
				cr.inner = tx
				_, _ = subprojectRevisions(ctx, cr, asked, `r.project = ?`, "p") // 물으면 깨진 칸에서 실패한다 - 질의 글만 잰다
				return nil
			}); err != nil {
				t.Fatal(err)
			}
			if len(cr.queries) != 1 || strings.Contains(cr.queries[0], "base_top") != asked {
				t.Fatalf("base_top 물음 %v 인데 질의 %q", asked, cr.queries)
			}
		}
	})
}
