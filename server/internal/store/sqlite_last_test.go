package store

import (
	"context"
	"database/sql"
	"fmt"
	"path/filepath"
	"strings"
	"testing"

	"github.com/kweiza/flightdeck/internal/store/pg"
	"github.com/kweiza/flightdeck/internal/store/storetest"
)

// TestOldSQLiteCopiesRiseToTheImportVersion 은 이관 판(22)보다 낮은 판의 SQLite 원장 사본이 이 판의 SQLite 판올림으로 22 까지 오르고,
// 오른 사본이 빈 Postgres 원장으로 그대로 옮겨지는가를 잰다. README 의 이관 절차가 「낮은 판이면 사본만 마지막 SQLite 판 fd 로 22 까지
// 올린다」고 적는 그 길이다 - SQLite 판올림이 빠진 뒤로는 이 시험이 도는 커밋(sqlite-last)의 fd 가 그 일을 한다.
//
// 사본은 데이터가 든 판 22 고정본(storetest.SQLiteV22)을 그 판의 스키마로 깎아 만든다: 판 v 까지 올린 빈 원장(판올림 실행기가 깐 그
// 판의 DDL 그대로)에 고정본의 행 · rowid · 발번(sqlite_sequence)을 그 판에 있는 칸만 옮긴다. 판 19 사본에는 계정 표가 없고 행위자 칸도
// 없다(판 20 이 소유자 계정을 만들어 옛 행을 귀속한다), 판 21 사본에는 담당자 · 띄운 세션 칸이 없다(판 22 가 더한다).
//
//   - 올린 뒤 판이 22 이고, 사본에 있던 표마다 행이 옛 칸 값째 그대로다(rowid 순 지문), 발번 바닥이 그대로다, 외래 키가 맞는다
//   - 오른 사본을 빈 Postgres 원장(이관 판)으로 옮기면 표마다 전 칸 지문이 맞고, 따로 돈 대조(VerifySQLite)도 맞는다
func TestOldSQLiteCopiesRiseToTheImportVersion(t *testing.T) {
	ctx := context.Background()
	src := storetest.SQLiteV22(t)
	for _, v := range []int{19, 21} {
		t.Run(fmt.Sprintf("판 %d", v), func(t *testing.T) {
			old := oldSQLiteCopy(t, src, v)
			before, seqBefore := liteFacts(t, old, nil)
			if before["judgment"].rows == 0 || before["item"].rows == 0 || before["event"].rows == 0 {
				t.Fatalf("전제가 깨졌다 - 판 %d 사본에 업무 행이 없다: %v", v, before)
			}

			if err := Migrate(ctx, old, quietLog()); err != nil {
				t.Fatalf("판 %d 사본을 올리지 못했다: %v", v, err)
			}
			if got := liteVersion(t, old); got != pg.ImportVersion {
				t.Fatalf("올린 사본의 판 = %d, 기대 %d", got, pg.ImportVersion)
			}
			after, seqAfter := liteFacts(t, old, before)
			for name, b := range before {
				if a := after[name]; a.print != b.print || a.rows != b.rows {
					t.Errorf("표 %s: 올리기 전 %d 행 · 뒤 %d 행 - 옛 칸 값이 바뀌었거나 행을 잃었다", name, b.rows, a.rows)
				}
			}
			for name, n := range seqBefore {
				if seqAfter[name] != n {
					t.Errorf("발번 바닥 %s: 올리기 전 %d · 뒤 %d", name, n, seqAfter[name])
				}
			}

			dsn, _ := importTarget(t)
			rep, err := importLedger(t, ctx, old, dsn, TransferOptions{})
			if err != nil {
				t.Fatalf("오른 판 %d 사본을 옮기지 못했다: %v", v, err)
			}
			if !rep.Matched() {
				t.Fatalf("오른 판 %d 사본의 이관 대조가 어긋났다: %+v", v, rep.Tables)
			}
			settleLedger(t, dsn)
			again, err := VerifySQLite(ctx, old, dsn, VerifyOptions{}, quietLog())
			if err != nil || !again.Matched() {
				t.Fatalf("오른 판 %d 사본과 옮긴 원장의 대조: %v (%+v)", v, err, again.Tables)
			}
		})
	}
}

// oldSQLiteCopy 는 SQLite 원장 src(판 22)를 판 v 의 스키마로 깎은 새 사본의 경로다. 판 v 의 표 · 칸만 옮기고, 그 판에 있는 칸이 판 22
// 에 없으면(판올림이 칸을 지우거나 이름을 바꿨다) 시험이 선다 - 깎기로는 그 판의 원장을 못 만든다.
func oldSQLiteCopy(t *testing.T, src string, v int) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "fd.db")
	mustMigrateTo(t, path, v)
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	db.SetMaxOpenConns(1) // PRAGMA · ATTACH 는 연결마다다
	exec := func(q string, args ...any) {
		t.Helper()
		if _, err := db.Exec(q, args...); err != nil {
			t.Fatalf("판 %d 사본 만들기(%s): %v", v, clip(q, 80), err)
		}
	}
	exec(`PRAGMA foreign_keys = OFF`)
	exec(`ATTACH DATABASE ? AS src`, src)
	exec(`BEGIN`)
	tables, fts := liteTableNames(t, db, "main")
	for _, name := range tables {
		cols := liteColumns(t, db, "main", name)
		have := map[string]bool{}
		for _, c := range liteColumns(t, db, "src", name) {
			have[c] = true
		}
		for _, c := range cols {
			if !have[c] {
				t.Fatalf("판 %d 의 %s.%s 가 판 22 에 없다 - 고정본을 깎아 그 판의 원장을 만들 수 없다", v, name, c)
			}
		}
		list := `"` + strings.Join(cols, `","`) + `"`
		exec(fmt.Sprintf(`INSERT INTO main."%s"(rowid, %s) SELECT rowid, %s FROM src."%s"`, name, list, list, name))
	}
	exec(`DELETE FROM main.sqlite_sequence`)
	exec(`INSERT INTO main.sqlite_sequence(name, seq) SELECT name, seq FROM src.sqlite_sequence
		WHERE name IN (SELECT name FROM main.sqlite_master WHERE type = 'table')`)
	for _, name := range fts {
		exec(fmt.Sprintf(`INSERT INTO main."%s"("%s") VALUES('rebuild')`, name, name))
	}
	exec(`COMMIT`)
	exec(`DETACH DATABASE src`)
	rows, err := db.Query(`PRAGMA foreign_key_check`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	if rows.Next() {
		t.Fatalf("판 %d 사본의 외래 키가 어긋났다 - 고정본을 그 판으로 깎는 데 행이 빠졌다", v)
	}
	return path
}

// liteTableNames 는 SQLite 원장 db 의 스키마 schema 안 보통 표(판 표 · sqlite_ 내부 표 · 가상 표의 그림자 표 빼고)와 가상 표 이름이다.
func liteTableNames(t *testing.T, db *sql.DB, schema string) (tables, virtual []string) {
	t.Helper()
	rows, err := db.Query(fmt.Sprintf(`SELECT name, sql FROM %s.sqlite_master WHERE type = 'table' ORDER BY name`, schema))
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var all []string
	ddl := map[string]string{}
	for rows.Next() {
		var name, q string
		if err := rows.Scan(&name, &q); err != nil {
			t.Fatal(err)
		}
		all = append(all, name)
		ddl[name] = q
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	for _, name := range all {
		if strings.HasPrefix(strings.ToUpper(ddl[name]), "CREATE VIRTUAL TABLE") {
			virtual = append(virtual, name)
		}
	}
	for _, name := range all {
		shadow := false
		for _, vt := range virtual {
			shadow = shadow || strings.HasPrefix(name, vt+"_")
		}
		if shadow || strings.HasPrefix(name, "sqlite_") || name == "schema_version" ||
			strings.HasPrefix(strings.ToUpper(ddl[name]), "CREATE VIRTUAL TABLE") {
			continue
		}
		tables = append(tables, name)
	}
	return tables, virtual
}

// liteColumns 는 표 name 의 칸 이름(정의 순서)이다.
func liteColumns(t *testing.T, db *sql.DB, schema, name string) []string {
	t.Helper()
	rows, err := db.Query(fmt.Sprintf(`SELECT name FROM pragma_table_info(?, ?) ORDER BY cid`), name, schema)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var c string
		if err := rows.Scan(&c); err != nil {
			t.Fatal(err)
		}
		out = append(out, c)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	return out
}

// liteTable 은 표 하나의 행 수와 행 지문(rowid 순으로 칸 값 · 저장 꼴을 이은 글)이다.
type liteTable struct {
	rows  int
	cols  []string
	print string
}

// liteFacts 는 SQLite 원장 path 의 표마다 행 수 · 행 지문과 발번 바닥(sqlite_sequence)이다. like 가 있으면 그 표들을 그 칸들로만 잰다
// (올리기 전 사본의 표 · 칸 - 올린 뒤 더해진 칸은 옛 값 대조에 안 넣는다).
func liteFacts(t *testing.T, path string, like map[string]liteTable) (map[string]liteTable, map[string]int64) {
	t.Helper()
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	tables, _ := liteTableNames(t, db, "main")
	out := map[string]liteTable{}
	for _, name := range tables {
		cols := liteColumns(t, db, "main", name)
		if like != nil {
			prev, ok := like[name]
			if !ok {
				continue
			}
			cols = prev.cols
		}
		var parts []string
		for _, c := range cols {
			parts = append(parts, fmt.Sprintf(`quote("%s") || ':' || typeof("%s")`, c, c))
		}
		var n int
		var print sql.NullString
		q := fmt.Sprintf(`SELECT count(*), group_concat(r, char(10)) FROM (SELECT %s AS r FROM "%s" ORDER BY rowid)`,
			strings.Join(parts, ` || '|' || `), name)
		if err := db.QueryRow(q).Scan(&n, &print); err != nil {
			t.Fatalf("표 %s 지문: %v", name, err)
		}
		out[name] = liteTable{rows: n, cols: cols, print: print.String}
	}
	seq := map[string]int64{}
	rows, err := db.Query(`SELECT name, seq FROM sqlite_sequence`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	for rows.Next() {
		var name string
		var n int64
		if err := rows.Scan(&name, &n); err != nil {
			t.Fatal(err)
		}
		seq[name] = n
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	return out, seq
}

// liteVersion 은 SQLite 원장 path 의 판(schema_version 의 최댓값)이다.
func liteVersion(t *testing.T, path string) int {
	t.Helper()
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	var v int
	if err := db.QueryRow(`SELECT MAX(version) FROM schema_version`).Scan(&v); err != nil {
		t.Fatal(err)
	}
	return v
}
