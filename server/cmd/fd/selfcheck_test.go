package main

import (
	"bytes"
	"context"
	"database/sql"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/kweiza/flightdeck/internal/store"
	"github.com/kweiza/flightdeck/internal/store/pg"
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

// TestSelfcheckRequiresDBFlag 는 --db · FD_DB 가 비거나 공백이면 기동과 같은 기본 자리(SQLite)를 원장 관문이 재 거절하는지다 - 빈
// 값이 통과로 새지 않는다(관문 앞의 따로 거절은 걷었다: TestSelfcheckWithoutLedgerArgMeetsTheGateFirst). HOME 은 빈 임시 자리다.
func TestSelfcheckRequiresDBFlag(t *testing.T) {
	var out bytes.Buffer
	if code := runSelfcheck(nil, selfcheckEnv(t, ""), &out); code != 1 {
		t.Fatalf("--db 없이 종료코드 %d - %s", code, out.String())
	}
	home := t.TempDir()
	blank := func(k string) (string, bool) {
		switch k {
		case dbEnv:
			return "  ", true
		case "HOME":
			return home, true
		}
		return "", false
	}
	out.Reset()
	if code := runSelfcheck([]string{"--db", " "}, blank, &out); code != 1 || !strings.Contains(out.String(), "Postgres 접속 URL 이 아니다") {
		t.Fatalf("--db 도 FD_DB 도 공백인데 종료코드 %d - %s", code, out.String())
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

// TestSelfcheckMigrateFirstRefusesWhatMigrateRefuses 는 --migrate-first 가 판올림 대기를 「upgrade 라서」 받지 않고, 실제 migrate 가
// 원장을 바꾸기 전에 거는 판정(증분 경로 · 키 상한 - store 의 upgradePreflight)을 같은 함수로 지나야 받는지다. 판 18 원장에
// 인덱스 키 상한을 넘는 event.project 가 있으면 migrate 가 서므로 selfcheck 도 선다 - 받으면 갱신 사슬이 그 사이 옛 서버를 내린다.
// 같은 원장에서 실제 migrate 도 같은 사유로 서는지 함께 잰다(두 판정이 한 함수다).
func TestSelfcheckMigrateFirstRefusesWhatMigrateRefuses(t *testing.T) {
	dsn := pgLedger(t, -1)
	migrated(t, dsn, pg.BaselineVersion)
	db, err := sql.Open("pgx", dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec(`INSERT INTO event(at, project, kind, payload) VALUES ('a', $1, 'k', '{}')`, strings.Repeat("p", pg.EventProjectMaxBytes+1)); err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	if code := runSelfcheck([]string{"--migrate-first"}, selfcheckEnv(t, dsn), &out); code != 1 || !strings.Contains(out.String(), "인덱스 키 상한을 넘는") {
		t.Fatalf("키 상한을 넘는 판 %d 원장을 --migrate-first 가 받았다(%d): %s", pg.BaselineVersion, code, out.String())
	}
	err = store.MigrateTo(context.Background(), dsn, store.SchemaVersion, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err == nil || !strings.Contains(err.Error(), "인덱스 키 상한을 넘는") {
		t.Fatalf("같은 원장에서 실제 migrate 가 키 상한으로 서지 않았다: %v", err)
	}
	var v int
	if err := db.QueryRow(`SELECT MAX(version) FROM schema_version`).Scan(&v); err != nil || v != pg.BaselineVersion {
		t.Fatalf("거절했는데 원장의 판이 %d 다(%v)", v, err)
	}
}

// TestSelfcheckMigrateFirstGivesTheUpgradeCheckNoDeadline 은 --migrate-first 가 판올림 대기에 거는 migrate 의 사전 판정(키 상한 -
// 큰 event 표를 훑는다)에 selfcheck 의 10초 제한을 물려주지 않는다는 것이다. 실제 migrate 에는 제한이 없다 - 물려주면 migrate 가
// 지날 원장을 이것만 계속 거절한다.
func TestSelfcheckMigrateFirstGivesTheUpgradeCheckNoDeadline(t *testing.T) {
	path := pgLedger(t, store.SchemaVersion-1)
	called := false
	orig := probeUpgrade
	t.Cleanup(func() { probeUpgrade = orig })
	probeUpgrade = func(ctx context.Context, p string) error {
		called = true
		if d, ok := ctx.Deadline(); ok {
			t.Errorf("판올림 사전 판정에 제한(%s 남음)을 물려줬다 - 실제 migrate 에는 없다", time.Until(d).Round(time.Second))
		}
		return orig(ctx, p)
	}
	var out bytes.Buffer
	if code := runSelfcheck([]string{"--migrate-first"}, selfcheckEnv(t, path), &out); code != 0 || !called {
		t.Fatalf("판올림 대기를 받지 않았거나(%d) 사전 판정을 안 불렀다(%v): %s", code, called, out.String())
	}
}

// TestSelfcheckMigrateFirstPassesAPendingUpgrade 는 갱신 스킬이 새 판 자리에서 부르는 `selfcheck --migrate-first` 가 판올림을 기다리는
// Postgres 원장(이 판보다 한 판 낮다 - 4 의 올리기에서 migrate 가 서버보다 먼저 올린다)을 통과로 내고, 플래그 없는 selfcheck(감시기의
// 제자리 재기동)는 그대로 거절하는지다. 빈 DB(apply) · 이 판보다 높은 원장 · 거절 계획은 --migrate-first 여도 선다.
//
// ★ 한때 새 판의 selfcheck 가 판 21 Postgres 원장(정상적인 21→22 판올림 대기)을 거절해, 갱신 스킬이 내리기 전에 섰다.
func TestSelfcheckMigrateFirstPassesAPendingUpgrade(t *testing.T) {
	for _, c := range []struct {
		name    string
		version int
		first   int // --migrate-first 의 종료 코드
	}{
		{"한 판 낮다(판올림 대기)", store.SchemaVersion - 1, 0},
		{"이 판", store.SchemaVersion, 0},
		{"빈 DB", -1, 1},
		{"이 판보다 높다", store.SchemaVersion + 1, 1},
	} {
		t.Run(c.name, func(t *testing.T) {
			path := pgLedger(t, c.version)
			var out bytes.Buffer
			if code := runSelfcheck([]string{"--migrate-first"}, selfcheckEnv(t, path), &out); code != c.first {
				t.Fatalf("--migrate-first 의 종료 코드 %d(기대 %d) - %s", code, c.first, out.String())
			}
			if c.first == 0 && !strings.HasPrefix(out.String(), "fd selfcheck ok build=") {
				t.Fatalf("계약된 첫 줄이 아니다: %s", out.String())
			}
			out.Reset()
			want := 1
			if c.version == store.SchemaVersion {
				want = 0
			}
			if code := runSelfcheck(nil, selfcheckEnv(t, path), &out); code != want {
				t.Fatalf("플래그 없는 selfcheck 의 종료 코드 %d(기대 %d) - %s", code, want, out.String())
			}
		})
	}
}

// TestSelfcheckWithoutLedgerArgMeetsTheGateFirst 는 --db · FD_DB 가 비면 selfcheck 가 기동과 같은 기본 자리(홈의 SQLite 원장)를
// 원장 관문으로 재는지다: 그 자리에 옛 SQLite 원장이 있으면 기동처럼 이관 안내로 선다. 빈 값을 관문보다 먼저 따로 거절하던 때는
// 그 안내가 안 나왔다.
func TestSelfcheckWithoutLedgerArgMeetsTheGateFirst(t *testing.T) {
	if _, err := os.Stat("/data"); err == nil {
		t.Skip("/data 가 있는 자리(컨테이너)에서는 기본 원장 자리가 /data/fd.db 다")
	}
	home := t.TempDir()
	env := func(k string) (string, bool) {
		if k == "HOME" {
			return home, true
		}
		return "", false
	}
	var out bytes.Buffer
	if code := runSelfcheck(nil, env, &out); code != 1 || !strings.Contains(out.String(), "Postgres 접속 URL 이 아니다") {
		t.Fatalf("원장 인자 없이(기본 자리에 원장 없음) 종료코드 %d - %s", code, out.String())
	}
	if err := os.MkdirAll(filepath.Join(home, ".flightdeck"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(home, ".flightdeck", "fd.db"), []byte("old"), 0o600); err != nil {
		t.Fatal(err)
	}
	out.Reset()
	if code := runSelfcheck([]string{"--db", " "}, env, &out); code != 1 || !strings.Contains(out.String(), "이 판부터 열지 않는다") || !strings.Contains(out.String(), "sqlite-last") {
		t.Fatalf("기본 자리에 옛 SQLite 원장이 있는데 이관 안내로 서지 않았다(종료코드 %d) - %s", code, out.String())
	}
}

// TestNonPostgresLedgerArgNeverLeaksASecret 은 FD_DB · --db 에 postgres:// 가 아닌 접속 문자열(키=값 꼴 · 다른 스킴의 URL · 질의가
// 붙은 경로)을 잘못 줬을 때 serve · migrate · selfcheck 의 거절 출력(표준 출력 · 로그)에 그 비밀번호가 실리지 않는지다 - 그 출력은
// 로그 · 감시기 화면으로 그대로 간다. 자리는 가린 표시값(FD_DB(가려짐))으로 댄다.
func TestNonPostgresLedgerArgNeverLeaksASecret(t *testing.T) {
	const secret = "pw-must-not-leak"
	for _, raw := range []string{
		"host=db user=fd_server password=" + secret + " dbname=flightdeck",
		"mysql://fd:" + secret + "@db/flightdeck",
		"/data/fd.db?_pragma=key(" + secret + ")",
	} {
		home := t.TempDir()
		env := func(k string) (string, bool) {
			switch k {
			case dbEnv:
				return raw, true
			case "HOME":
				return home, true
			case "FD_TOKEN":
				return "token-for-the-leak-test-0123456789", true
			}
			return "", false
		}
		for _, args := range [][]string{
			{"serve", "--addr", "127.0.0.1:0"},
			{"migrate"},
			{"migrate", "--db", raw},
			{"migrate", "--db", raw, "--to", "22", "--require-empty"},
			{"selfcheck"},
			{"selfcheck", "--db", raw, "--migrate-first"},
		} {
			t.Run(fmt.Sprintf("%.12s/%s", raw, strings.Join(args, " ")), func(t *testing.T) {
				t.Chdir(t.TempDir())
				var out, errb bytes.Buffer
				rc := run(args, env, strings.NewReader(""), &out, &errb)
				got := out.String() + errb.String()
				if rc == 0 || strings.Contains(got, secret) || !strings.Contains(got, "FD_DB(가려짐)") {
					t.Fatalf("종료코드 %d - 비밀번호가 실렸거나 가린 표시값으로 대지 않았다:\n%s", rc, got)
				}
			})
		}
	}
}
