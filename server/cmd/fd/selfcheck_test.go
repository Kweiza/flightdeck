package main

import (
	"bytes"
	"context"
	"database/sql"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/kweiza/flightdeck/internal/store"
	"github.com/kweiza/flightdeck/internal/store/storetest"
)

// pgLedger 는 빈 Postgres 원장(시험 DB)을 version 판으로 맞춘다: 음수면 빈 채, 아니면 지금 판까지 올린 뒤 판 기록만 version 으로 바꾼다.
func pgLedger(t *testing.T, version int) string {
	t.Helper()
	dsn := storetest.NewBare(t, "")
	if version < 0 {
		return dsn
	}
	migrated(t, dsn, 0)
	if version != store.SchemaVersion {
		db, err := sql.Open("pgx", dsn)
		if err != nil {
			t.Fatal(err)
		}
		defer db.Close()
		if _, err := db.Exec(`UPDATE schema_version SET version = $1`, version); err != nil {
			t.Fatal(err)
		}
	}
	return dsn
}

// selfcheckEnv 는 FD_DB 만 db 로 주는 환경이다. HOME 은 빈 임시 자리다 - 원장 관문이 FD_DB 로 고른 Postgres 원장 옆의 SQLite 원장 자리를
// 그 홈에서 재므로, 비우면 시험이 사용자의 진짜 홈을 잰다.
func selfcheckEnv(t *testing.T, db string) func(string) (string, bool) {
	home := t.TempDir()
	return func(k string) (string, bool) {
		switch k {
		case dbEnv:
			return db, db != ""
		case "HOME":
			return home, true
		}
		return "", false
	}
}

// migrated 는 path 의 원장을 이전 실행기로 target 판까지 올린다(0 이면 지금 판).
func migrated(t *testing.T, path string, target int) string {
	t.Helper()
	if target == 0 {
		target = store.SchemaVersion
	}
	if err := store.MigrateTo(context.Background(), path, target, slog.New(slog.NewTextHandler(io.Discard, nil))); err != nil {
		t.Fatalf("이전 실행기: %v", err)
	}
	return path
}

func TestSelfcheckPassesOnCleanDB(t *testing.T) {
	var out bytes.Buffer
	code := runSelfcheck([]string{"--db", pgLedger(t, store.SchemaVersion)}, noSelfcheckEnv, &out)
	if code != 0 {
		t.Fatalf("깨끗한 원장인데 종료코드 %d — %s", code, out.String())
	}
	if !strings.HasPrefix(out.String(), "fd selfcheck ok build=") {
		t.Fatalf("계약된 첫 줄이 아니다: %q", out.String())
	}
}

// TestSelfcheckPassesOnlyWhatBootOpens 는 selfcheck 의 판정이 기동 검사와 같은지 잰다: 증분 계획이 none 일 때만 통과다.
// apply(빈 DB) · upgrade(낮은 판)를 통과로 내면 감시기가 새 판으로 넘어간 뒤 그 기동이 「fd migrate 를 먼저 돌려라」로 죽는다 -
// 기동은 증분을 적용하지 않는다. SQLite 원장은 기동도 selfcheck 도 같은 원장 관문에서 선다(TestLedgerGateRefusesSQLiteBeforeTouchingIt).
func TestSelfcheckPassesOnlyWhatBootOpens(t *testing.T) {
	for _, c := range []struct {
		name    string
		version int
		plan    store.MigrationAction
	}{
		{"Postgres none", store.SchemaVersion, store.MigrateNone},
		{"Postgres apply", -1, store.MigrateApply},
		{"Postgres upgrade", store.SchemaVersion - 1, store.MigrateUpgrade},
	} {
		t.Run(c.name, func(t *testing.T) {
			path := pgLedger(t, c.version)
			if plan, err := store.ProbeMigration(context.Background(), path); err != nil || plan.Action != c.plan {
				t.Fatalf("준비한 원장의 계획 %+v, %v (기대 %s)", plan, err, c.plan)
			}
			var out bytes.Buffer
			code := runSelfcheck(nil, selfcheckEnv(t, path), &out)
			if c.plan == store.MigrateNone {
				if code != 0 || !strings.HasPrefix(out.String(), "fd selfcheck ok build=") {
					t.Fatalf("기동이 여는 원장인데 종료코드 %d - %s", code, out.String())
				}
				return
			}
			if code != 1 || !strings.Contains(out.String(), "("+string(c.plan)+")") || !strings.Contains(out.String(), "fd migrate") {
				t.Fatalf("기동이 거절할 원장(%s)인데 종료코드 %d - %s", c.plan, code, out.String())
			}
			if _, err := store.Open(path); err == nil {
				t.Fatalf("selfcheck 가 거절한 원장(%s)을 기동이 열었다 - 두 판정이 어긋난다", c.plan)
			}
		})
	}
}

// ★ 이 갈래가 이 명령의 존재 이유다.
func TestSelfcheckFailsWhenMigrationWouldBeRejected(t *testing.T) {
	path := pgLedger(t, -1)
	db, err := sql.Open("pgx", path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec(`CREATE TABLE somebody_elses (a TEXT)`); err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	code := runSelfcheck([]string{"--db", path}, noSelfcheckEnv, &out)
	if code == 0 {
		t.Fatalf("증분이 거절될 DB 인데 통과했다 — %s", out.String())
	}
	if !strings.Contains(out.String(), "schema_version") {
		t.Fatalf("사유가 원인을 안 나른다: %q", out.String())
	}
}

func TestSelfcheckFailsWhenDBMissing(t *testing.T) {
	var out bytes.Buffer
	if code := runSelfcheck([]string{"--db", filepath.Join(t.TempDir(), "nope.db")}, noSelfcheckEnv, &out); code == 0 {
		t.Fatalf("없는 DB 인데 통과했다 — %s", out.String())
	}
}

func TestSelfcheckRequiresDBFlag(t *testing.T) {
	var out bytes.Buffer
	if code := runSelfcheck(nil, noSelfcheckEnv, &out); code == 0 {
		t.Fatal("--db 없이 통과했다")
	}
	blank := func(k string) (string, bool) { return "  ", k == "FD_DB" }
	if code := runSelfcheck([]string{"--db", " "}, blank, &out); code != 2 {
		t.Fatalf("--db 도 FD_DB 도 공백인데 종료코드 %d", code)
	}
}

func noSelfcheckEnv(string) (string, bool) { return "", false }

// TestSelfcheckRefusesPostgresWithoutLeaking 은 닿지 않는 Postgres 원장을 받으면 원문을 싣지 않고 표시값과 함께
// 거절하는지 잰다. 이 출력은 감시기의 거절 사유로 로그 · 화면에 그대로 간다. 앞에 공백이 붙은 URL 도 Postgres 로
// 갈라야 한다 - SQLite 로 가르면 파일 API(os.Stat)에 닿아 「파일이 없다」 오류에 원문이 실린다.
func TestSelfcheckRefusesPostgresWithoutLeaking(t *testing.T) {
	const dsn = "postgres://fd:hunter2@127.0.0.1:1/fd?sslpassword=hunter2"
	for name, c := range map[string]struct {
		args []string
		env  string
	}{
		"FD_DB":    {nil, dsn},
		"--db":     {[]string{"--db", dsn}, ""},
		"앞 공백":     {[]string{"--db", "  " + dsn}, ""},
		"FD_DB 공백": {nil, "\t" + dsn + " "},
	} {
		t.Run(name, func(t *testing.T) {
			t.Chdir(t.TempDir())
			var out bytes.Buffer
			if code := runSelfcheck(c.args, selfcheckEnv(t, c.env), &out); code != 1 {
				t.Fatalf("Postgres 원장인데 종료코드 %d - %s", code, out.String())
			}
			got := out.String()
			for _, piece := range []string{"hunter2", "127.0.0.1", "fd@"} {
				if strings.Contains(got, piece) {
					t.Fatalf("출력에 접속 문자열의 조각(%s)이 실렸다: %s", piece, got)
				}
			}
			if !strings.Contains(got, "읽지 못했다") || !strings.Contains(got, "접속 실패(postgres)") {
				t.Fatalf("Postgres 거절 사유를 표시값과 함께 안 냈다: %s", got)
			}
			if left, err := os.ReadDir("."); err != nil || len(left) != 0 {
				t.Fatalf("접속 URL 이 파일 API 에 닿아 무언가를 남겼다: %v %v", left, err)
			}
		})
	}
}

// TestSelfcheckKeepsFileNameAsGiven 은 원장 경로를 다듬지 않고 받은 그대로 재는지 잰다. 이름 끝의 공백도 이름이다 - 다듬으면
// 없는 `fd.db` 를 재거나, 둘 다 있으면 다른 원장을 잰다. 이 판은 SQLite 원장을 열지 않으므로 관문이 그 이름의 원장을 보고 서는지로
// 잰다: 다듬으면 없는 자리의 거절(「접속 URL 이 아니다」)로 갈린다.
func TestSelfcheckKeepsFileNameAsGiven(t *testing.T) {
	path := filepath.Join(t.TempDir(), "fd.db ")
	if err := os.WriteFile(path, []byte("SQLite format 3\x00"), 0o644); err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	if code := runSelfcheck([]string{"--db", path}, noSelfcheckEnv, &out); code != 1 || !strings.Contains(out.String(), "이 판부터 열지 않는다") {
		t.Fatalf("이름 끝에 공백이 든 원장을 그 이름으로 안 쟀다(종료코드 %d) - %s", code, out.String())
	}
}

// main 의 서브명령 표에 실제로 걸렸는가 — 없으면 감시기가 부를 때 usage 만 나온다.
//
// run 의 시그니처는 main.go:55 다:
//
//	func run(args []string, env func(string) (string, bool), stdin io.Reader, stdout, stderr io.Writer) int
func TestSelfcheckIsWiredIntoMain(t *testing.T) {
	var out, errBuf bytes.Buffer
	noEnv := func(string) (string, bool) { return "", false }
	code := run([]string{"selfcheck", "--db", pgLedger(t, store.SchemaVersion)},
		noEnv, strings.NewReader(""), &out, &errBuf)
	if code != 0 {
		t.Fatalf("main 경유 종료코드 %d — out=%q err=%q", code, out.String(), errBuf.String())
	}
	if !strings.Contains(out.String(), "fd selfcheck ok") {
		t.Fatalf("계약된 첫 줄이 stdout 으로 안 나왔다: %q", out.String())
	}
}

// TestSelfcheckPassesAMigratedPostgresLedger 는 이전 실행기가 올린 Postgres 원장을 selfcheck 가 기동과 같은 판 재기로
// 통과시키는지 잰다. --db 가 비면 FD_DB 를 잰다 - 감시기는 원장 자리를 늘 이 환경 변수로 넘기고, 접속 URL 은 argv 에 싣지 않는다
// (verifyWithSelfcheck). 출력에 그 원문이 없어야 한다.
func TestSelfcheckPassesAMigratedPostgresLedger(t *testing.T) {
	dsn := storetest.NewBare(t, "")
	if err := store.Migrate(context.Background(), dsn, slog.New(slog.NewTextHandler(io.Discard, nil))); err != nil {
		t.Fatalf("이전 실행기: %v", err)
	}
	var out bytes.Buffer
	if code := runSelfcheck(nil, selfcheckEnv(t, dsn), &out); code != 0 {
		t.Fatalf("올린 Postgres 원장인데 종료코드 %d - %s", code, out.String())
	}
	got := out.String()
	if !strings.HasPrefix(got, "fd selfcheck ok build=") || !strings.Contains(got, "증분 계획: none") {
		t.Fatalf("계약된 첫 줄 · 판정이 아니다: %s", got)
	}
	if strings.Contains(got, dsn) {
		t.Fatalf("출력에 접속 URL 원문이 실렸다: %s", got)
	}
}
