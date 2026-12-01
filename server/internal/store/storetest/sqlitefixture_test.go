package storetest

import (
	"database/sql"
	"fmt"
	"slices"
	"strings"
	"testing"
)

// liteDB 는 SQLite 파일 path 를 읽기 전용으로 연다.
func liteDB(t *testing.T, path string) *sql.DB {
	t.Helper()
	db, err := sql.Open("sqlite", "file:"+path+"?mode=ro")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	return db
}

// liteSchema 는 SQLite 원장 db 의 객체(표 · 색인 · 트리거 · 가상 표)마다 「종류 이름: 정의」다(이름순).
func liteSchema(t *testing.T, db *sql.DB) []string {
	t.Helper()
	rows, err := db.Query(`SELECT type, name, coalesce(sql, '') FROM sqlite_master ORDER BY type, name`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var typ, name, def string
		if err := rows.Scan(&typ, &name, &def); err != nil {
			t.Fatal(err)
		}
		out = append(out, typ+" "+name+": "+def)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	return out
}

// liteRowCounts 는 SQLite 원장 db 의 보통 표(전문 색인의 그림자 표 · 가상 표 빼고)마다 행 수다.
func liteRowCounts(t *testing.T, db *sql.DB) map[string]int {
	t.Helper()
	rows, err := db.Query(`SELECT name FROM sqlite_master WHERE type = 'table' AND name NOT LIKE 'judgment_fts%' ORDER BY name`)
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for rows.Next() {
		var n string
		if err := rows.Scan(&n); err != nil {
			t.Fatal(err)
		}
		names = append(names, n)
	}
	rows.Close()
	out := map[string]int{}
	for _, n := range names {
		var c int
		if err := db.QueryRow(fmt.Sprintf(`SELECT count(*) FROM "%s"`, n)).Scan(&c); err != nil {
			t.Fatal(err)
		}
		out[n] = c
	}
	return out
}

// TestEmptySQLiteV22KeepsTheSchemaAndDropsEveryRow 는 빈 고정본이 고정본과 같은 스키마 · 판 기록을 갖고 업무 행 · 발번은 하나도
// 없는지 잰다. 걸러 낸 줄 수가 고정본의 행 수와 같아야 한다 - 덤프의 행 하나가 한 줄이라는 전제(isFixtureRow)가 깨지면(여러 줄에
// 걸친 값) 여기서 빨개진다.
func TestEmptySQLiteV22KeepsTheSchemaAndDropsEveryRow(t *testing.T) {
	full, empty := liteDB(t, SQLiteV22(t)), liteDB(t, EmptySQLiteV22(t))
	if a, b := liteSchema(t, full), liteSchema(t, empty); !slices.Equal(a, b) {
		t.Fatalf("빈 고정본의 스키마가 고정본과 다르다:\n고정본 %v\n빈 것 %v", a, b)
	}
	fullRows, emptyRows := liteRowCounts(t, full), liteRowCounts(t, empty)
	filtered := 0
	for _, line := range strings.SplitAfter(string(SQLiteV22File(t, "ledger.sql")), "\n") {
		if isFixtureRow(line) && !strings.HasPrefix(line, "INSERT INTO sqlite_sequence") {
			filtered++
		}
	}
	rows := 0
	for name, n := range fullRows {
		switch name {
		case "schema_version":
			if emptyRows[name] != n || n == 0 {
				t.Errorf("판 기록: 고정본 %d 행, 빈 것 %d 행", n, emptyRows[name])
			}
		case "sqlite_sequence":
			if emptyRows[name] != 0 {
				t.Errorf("빈 고정본에 발번 %d 행이 남았다", emptyRows[name])
			}
		default:
			rows += n
			if emptyRows[name] != 0 {
				t.Errorf("빈 고정본의 %s 에 %d 행이 남았다", name, emptyRows[name])
			}
		}
	}
	if rows == 0 || rows != filtered {
		t.Fatalf("고정본의 업무 행 %d 개, 걸러 낸 줄 %d 개 - 덤프의 행 하나가 한 줄이 아니다", rows, filtered)
	}
	var v int
	if err := empty.QueryRow(`SELECT max(version) FROM schema_version`).Scan(&v); err != nil || v != 22 {
		t.Fatalf("빈 고정본의 판 %d(%v), 기대 22", v, err)
	}
}
