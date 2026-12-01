package storetest

import (
	"database/sql"
	"embed"
	"path"
	"path/filepath"
	"strings"
	"testing"

	_ "modernc.org/sqlite" // 고정본을 SQLite 파일로 깔 때만 쓴다
)

// SQLite 원장 판 22 고정본과 그 기대값이다. SQLite 쓰기 길이 아직 있을 때 실물 쓰기 길(REST · 멱등 기록 · 프로젝트 지우기)로
// 만들어 얼렸다 - 만든 시험(internal/service/sqlite_v22_fixture_test.go)은 그 쓰기 길과 함께 지웠다. SQLite 판은 22 에서 다시 안 오르므로 이 파일들은
// 바뀌지 않는다. 손으로 고치지 마라.
//
//   - ledger.sql: 데이터가 든 판 22 원장의 SQL 덤프(표 · 행 · rowid · sqlite_sequence · 색인 · 트리거, FTS 는 다시 짓는다)
//   - export/*: 그 원장을 SQLite 판 fd 가 내보낸 판단 원장 파일(ledger.Encode, 판 22 · 고정 시각)의 바이트
//   - search.json: 그 원장에 SQLite 전문 검색(FTS5)이 낸 결과(질의 → 판단 id 순서)
//
// ★ go:embed 로 싣는다. 이 패키지를 부르는 시험이 어느 디렉토리에서 돌든 같은 바이트를 읽는다.
//
//go:embed testdata/sqlite-v22
var sqliteV22 embed.FS

// SQLiteV22Dir 는 고정본 파일들의 자리다(이 패키지 디렉토리 기준). 만드는 시험이 여기에 쓴다.
const SQLiteV22Dir = "testdata/sqlite-v22"

// SQLiteV22 는 판 22 고정본(ledger.sql)을 이 시험만의 새 SQLite 파일에 깔고 그 경로를 낸다. 파일은 WAL 모드다(SQLite 판 서버가
// 만든 원장과 같다). 시험이 끝나면 지운다.
func SQLiteV22(tb testing.TB) string {
	tb.Helper()
	dump := SQLiteV22File(tb, "ledger.sql")
	if len(dump) == 0 {
		tb.Fatal("고정본 ledger.sql 이 비었다 - 얼린 파일이 빠졌다(git 에서 되살린다. 만드는 길은 없다)")
	}
	return LoadSQLiteDump(tb, string(dump))
}

// EmptySQLiteV22 는 판 22 고정본의 스키마(표 · 색인 · 트리거 · 판 기록 schema_version)만 행 없이 이 시험만의 새 SQLite 파일에
// 깔고 그 경로를 낸다. 시험이 제 행을 넣는 이관 원본이 쓴다 - 이 판에는 SQLite 원장을 새로 만드는 길(판올림 실행기)이 없다.
// 업무 행과 발번(sqlite_sequence)은 싣지 않는다. 고정본 덤프는 행 하나가 한 줄(INSERT INTO "표")이다 - 그 줄을 걸러 낸다.
func EmptySQLiteV22(tb testing.TB) string {
	tb.Helper()
	var keep strings.Builder
	for _, line := range strings.SplitAfter(string(SQLiteV22File(tb, "ledger.sql")), "\n") {
		if !isFixtureRow(line) {
			keep.WriteString(line)
		}
	}
	return LoadSQLiteDump(tb, keep.String())
}

// isFixtureRow 는 고정본 덤프의 줄 line 이 업무 행 · 발번 한 줄인가다. 판 기록과 전문 색인 다시 짓기('rebuild')는 행이 아니다.
func isFixtureRow(line string) bool {
	switch {
	case strings.HasPrefix(line, `INSERT INTO "schema_version"`), strings.HasPrefix(line, `INSERT INTO "judgment_fts"`):
		return false
	case strings.HasPrefix(line, "INSERT INTO sqlite_sequence"):
		return true
	}
	return strings.HasPrefix(line, `INSERT INTO "`)
}

// SQLiteV22File 은 고정본 디렉토리 안 name(예: "search.json", "export/judgments.jsonl")의 바이트를 낸다.
func SQLiteV22File(tb testing.TB, name string) []byte {
	tb.Helper()
	b, err := sqliteV22.ReadFile(path.Join(SQLiteV22Dir, name))
	if err != nil {
		tb.Fatalf("고정본 %s 를 못 읽었다: %v", name, err)
	}
	return b
}

// SQLiteV22Names 는 고정본 디렉토리 안 sub 아래 파일 이름들이다(정렬).
func SQLiteV22Names(tb testing.TB, sub string) []string {
	tb.Helper()
	ents, err := sqliteV22.ReadDir(path.Join(SQLiteV22Dir, sub))
	if err != nil {
		tb.Fatalf("고정본 디렉토리 %s 를 못 읽었다: %v", sub, err)
	}
	var out []string
	for _, e := range ents {
		if !e.IsDir() {
			out = append(out, e.Name())
		}
	}
	return out
}

// LoadSQLiteDump 는 SQL 덤프 dump 를 이 시험만의 새 SQLite 파일에 한 연결로 깔고, 그 파일을 WAL 모드로 바꿔 닫은 뒤 경로를 낸다.
// 덤프는 스스로 트랜잭션 · FK 설정을 든다(고정본 머리말).
func LoadSQLiteDump(tb testing.TB, dump string) string {
	tb.Helper()
	at := filepath.Join(tb.TempDir(), "fd.db")
	db, err := sql.Open("sqlite", at)
	if err != nil {
		tb.Fatal(err)
	}
	defer db.Close()
	db.SetMaxOpenConns(1) // PRAGMA 는 연결마다다 - 덤프와 같은 연결이어야 한다
	if _, err := db.Exec(dump); err != nil {
		tb.Fatalf("SQLite 덤프 깔기 실패: %v", err)
	}
	var mode string
	if err := db.QueryRow(`PRAGMA journal_mode=WAL`).Scan(&mode); err != nil || mode != "wal" {
		tb.Fatalf("WAL 로 못 바꿨다(%q): %v", mode, err)
	}
	return at
}
