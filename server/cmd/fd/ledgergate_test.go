package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/kweiza/flightdeck/internal/store"
	"github.com/kweiza/flightdeck/internal/store/pg"
	"github.com/kweiza/flightdeck/internal/store/storetest"
)

// gateCmd 는 원장 인자를 받는 명령 하나를 원장 path 로 부르는 꼴이다. explicit 이면 --db 로, 아니면 FD_DB 로 준다.
type gateCmd struct {
	name string
	args func(db string) []string
}

// gateCmds 는 원장 관문(ledgerGate)을 지나는 명령 전부다. `fd migrate --db <있는 SQLite 파일>` 은 따로 잰다
// (TestMigrateRefusesAnExplicitSQLiteLedger).
var gateCmds = []gateCmd{
	{"serve", func(db string) []string { return []string{"serve", "--addr", "127.0.0.1:0", "--db", db} }},
	{"selfcheck", func(db string) []string { return []string{"selfcheck", "--db", db} }},
	{"migrate --rollback", func(db string) []string { return []string{"migrate", "--rollback", "--db", db} }},
	{"admin recover", func(db string) []string { return []string{"admin", "recover", "fx-admin", "--db", db} }},
	{"export --judgments", func(db string) []string {
		return []string{"export", "--judgments", "--out", filepath.Join(os.TempDir(), "fd-gate-unused-out"), "--db", db}
	}},
}

// runGate 는 명령 args 를 환경 env 로 돌려 종료 코드와 출력(표준 출력 + 오류)을 낸다.
//
// ★ serve 는 run 대신 마감(gateDeadline) 있는 ctx 로 runServe 를 부른다. 관문이 빠져 서버가 떠 버려도 시험이 마감에 빨갛게 끝나고
// 서버는 내려간다. 그때 서버가 쓰는 자리(판단 원장 내보내기 FD_LEDGER · 바이너리 캐시 FD_STATE_DIR)는 env 가 따로 안 주면 시험
// 디렉토리다 - 이 기계의 홈에 쓰지 않는다. 로그는 서버 고루틴이 runServe 반환 뒤에도 쓸 수 있어 잠근 버퍼로 받는다.
func runGate(t *testing.T, env map[string]string, args []string) (int, string) {
	t.Helper()
	if args[0] == "serve" {
		e := maps.Clone(env)
		for _, k := range []string{"FD_LEDGER", "FD_STATE_DIR"} {
			if _, ok := e[k]; !ok {
				e[k] = t.TempDir()
			}
		}
		logs := &lockedBuf{}
		code := runServe(serveCtx(t, gateDeadline), args[1:], envOf(e), newLogger(envOf(e), logs))
		return code, logs.String()
	}
	var out, errb bytes.Buffer
	code := run(args, envOf(env), strings.NewReader(""), &out, &errb)
	return code, out.String() + errb.String()
}

// dirPrint 는 디렉토리 dir 의 파일 이름 · 크기 · 수정 시각 · 내용 지문이다(재귀, 정렬). 옆 파일(-wal · -shm · 이관 표지 · 백업)이
// 생기거나 사라져도 다르다.
func dirPrint(t *testing.T, dir string) string {
	t.Helper()
	var lines []string
	if err := filepath.WalkDir(dir, func(p string, d os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, _ := filepath.Rel(dir, p)
		if d.IsDir() {
			lines = append(lines, rel+"/")
			return nil
		}
		b, err := os.ReadFile(p)
		if err != nil {
			return err
		}
		fi, err := d.Info()
		if err != nil {
			return err
		}
		lines = append(lines, fmt.Sprintf("%s %d %d %x", rel, fi.Size(), fi.ModTime().UnixNano(), sha256.Sum256(b)))
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	slices.Sort(lines)
	return strings.Join(lines, "\n")
}

// TestLedgerGateRefusesSQLiteBeforeTouchingIt 는 원장 관문의 SQLite 갈래 셋(표지 없는 원장 · 표지 · 없는 자리)이 명령마다 서고, 원장
// 자리를 한 바이트도 안 바꾸는가다 - 디렉토리 만들기 · 판 재기 · 되돌리기 · 「이미 맞다」보다 앞이다. 원장은 데이터가 든 판 22 고정본이다
// (「이미 맞다」로 지나가던 판).
func TestLedgerGateRefusesSQLiteBeforeTouchingIt(t *testing.T) {
	for _, branch := range []struct {
		name, want string
		make       func(t *testing.T, dir string) string
	}{
		{"표지 없는 원장", "이 판부터 열지 않는다", func(t *testing.T, dir string) string {
			return copyLedger(t, storetest.SQLiteV22(t), filepath.Join(dir, "fd.db"))
		}},
		{"이관 표지", "Postgres 로 옮겼다", func(t *testing.T, dir string) string {
			at := copyLedger(t, storetest.SQLiteV22(t), filepath.Join(dir, "fd.db"))
			if err := os.WriteFile(store.MovedMarker(at), nil, 0o644); err != nil {
				t.Fatal(err)
			}
			return at
		}},
		{"없는 자리", "Postgres 접속 URL 이 아니다", func(t *testing.T, dir string) string {
			return filepath.Join(dir, "no", "such", "fd.db")
		}},
	} {
		for _, c := range gateCmds {
			for _, explicit := range []bool{true, false} {
				t.Run(branch.name+"/"+c.name+map[bool]string{true: "/--db", false: "/FD_DB"}[explicit], func(t *testing.T) {
					dir := t.TempDir()
					home := t.TempDir()
					db := branch.make(t, dir)
					before := dirPrint(t, dir)
					env := map[string]string{"HOME": home, "FD_TOKEN": "gate-test-token"}
					args := c.args(db)
					if !explicit {
						i := slices.Index(args, "--db")
						args = slices.Delete(args, i, i+2)
						env[dbEnv] = db
					}
					code, out := runGate(t, env, args)
					if code == 0 || !strings.Contains(out, branch.want) {
						t.Fatalf("rc=%d, %q 가 없다:\n%s", code, branch.want, clip(out, 1200))
					}
					if after := dirPrint(t, dir); after != before {
						t.Fatalf("거절했는데 원장 자리가 바뀌었다:\n전 %s\n뒤 %s", before, after)
					}
				})
			}
		}
	}
}

// TestMigrateRefusesAnExplicitSQLiteLedger 는 원장 관문의 SQLite 갈래에 예외가 없다는 것이다: `fd migrate --db <있는 SQLite 원장>` 은
// --to 가 없어도 · 이관 판(--to 22)을 줘도, 그 파일이 이관 판이어도 그보다 낮아도 선다. 낮은 판 사본은 마지막 SQLite 판(태그
// sqlite-last)의 fd 로 올린다 - 이 판은 SQLite 원장을 열지도 올리지도 않는다.
//
// ★ 관문에서 서는가를 출력 머리(「적용하지 않는다: 」 + 그 자리의 거절)로 가른다. 관문이 그 파일을 지나 보내도 store 뿌리
// (ProbeMigration · MigrateWith)가 같은 거절로 다시 서므로 종료 코드 · 거절 문구만으로는 관문의 예외가 안 보인다 - 그때 머리는
// 「적용 실패: 」다. 파일 자리(바이트 · 크기 · 수정 시각 · 옆 파일)는 어느 쪽이든 그대로여야 한다.
func TestMigrateRefusesAnExplicitSQLiteLedger(t *testing.T) {
	for _, src := range []struct {
		name string
		make func(t *testing.T, at string) string
	}{
		{"판 22 원장", func(t *testing.T, at string) string { return copyLedger(t, storetest.SQLiteV22(t), at) }},
		{"이관 판보다 낮은 원장", func(t *testing.T, at string) string {
			return lowerSQLiteLedger(t, copyLedger(t, storetest.SQLiteV22(t), at))
		}},
	} {
		for _, to := range []string{"", "22"} {
			t.Run(src.name+"/--to="+to, func(t *testing.T) {
				dir := t.TempDir()
				p := src.make(t, filepath.Join(dir, "fd.db"))
				before := dirPrint(t, dir)
				args := []string{"migrate", "--db", p}
				if to != "" {
					args = append(args, "--to", to)
				}
				code, out := runGate(t, map[string]string{"HOME": t.TempDir()}, args)
				head := "적용하지 않는다: " + store.SQLiteLedgerRefusal(p).Error()
				if code != 1 || !strings.HasPrefix(out, head) || !strings.Contains(out, "이 판부터 열지 않는다") {
					t.Fatalf("rc=%d (1), 머리가 관문 거절 %q 가 아니다:\n%s", code, clip(head, 200), clip(out, 1200))
				}
				if after := dirPrint(t, dir); after != before {
					t.Fatalf("거절했는데 원장 자리가 바뀌었다:\n전 %s\n뒤 %s", before, after)
				}
			})
		}
	}
}

// lowerSQLiteLedger 는 SQLite 원장 p 의 가장 높은 판 기록을 지워 한 판 낮은 원장으로 만들고 p 를 낸다(이관 판보다 낮은 원본).
func lowerSQLiteLedger(t *testing.T, p string) string {
	t.Helper()
	db, err := sql.Open("sqlite", p)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	var v int
	if _, err := db.Exec(`DELETE FROM schema_version WHERE version = (SELECT max(version) FROM schema_version)`); err != nil {
		t.Fatal(err)
	}
	if err := db.QueryRow(`SELECT max(version) FROM schema_version`).Scan(&v); err != nil || v != pg.ImportVersion-1 {
		t.Fatalf("낮춘 원장의 판 %d (%v) - %d 여야 한다", v, err, pg.ImportVersion-1)
	}
	return p
}

// TestPostgresLedgerRefusesBesideAnUnmovedSQLiteLedger 는 원장 관문의 Postgres 갈래다: FD_DB 로 고른 Postgres 원장으로 뜨는 명령
// (serve · selfcheck)은 이 환경의 SQLite 원장 자리에 이관 표지 없는 원장이 있으면 선다 - `fd migrate --to 22` 로 빈 Postgres 원장만 깐
// 뒤 serve 를 바로 띄우는 길이다. 표지가 생기면 지나가고, --db 로 준 원장은 재지 않는다.
func TestPostgresLedgerRefusesBesideAnUnmovedSQLiteLedger(t *testing.T) {
	if dataVolume() {
		t.Skip("/data 가 있는 기계다 - 이 환경의 SQLite 원장 자리가 가짜 홈 밖이다")
	}
	dsn := storetest.NewBare(t, "")
	if err := store.MigrateTo(context.Background(), dsn, pg.ImportVersion, quietLogger()); err != nil {
		t.Fatal(err)
	}
	home := t.TempDir()
	lite := filepath.Join(home, ".flightdeck", "fd.db")
	if err := os.MkdirAll(filepath.Dir(lite), 0o755); err != nil {
		t.Fatal(err)
	}
	copyLedger(t, storetest.SQLiteV22(t), lite)
	env := map[string]string{"HOME": home, dbEnv: dsn, "FD_TOKEN": "gate-test-token"}
	const unmoved = "이관 표지("
	for _, args := range [][]string{{"serve", "--addr", "127.0.0.1:0"}, {"selfcheck"}} {
		if code, out := runGate(t, env, args); code == 0 || !strings.Contains(out, unmoved) {
			t.Fatalf("fd %v: 이관 안 된 SQLite 원장 옆에서 rc=%d, %q 가 없다:\n%s", args, code, unmoved, clip(out, 1200))
		}
	}
	// 관문은 판보다 먼저 선다(위는 이관 판 22 원장이다). 아래는 관문만 재려고 이 바이너리가 여는 판까지 올린다 - 이관 판 위로는
	// 인덱스만 · 이관 밖 새 표만 · 기존 표에 NULL 칸만 더한 증분이다(pg.ImportCeiling).
	if err := store.MigrateWith(context.Background(), dsn, store.MigrateOptions{BackupDir: fakeDumpOnPath(t, dsn)}, quietLogger()); err != nil {
		t.Fatal(err)
	}
	// --db 로 준 원장은 이 환경의 원장인지 모르므로 재지 않는다.
	if code, out := runGate(t, env, []string{"selfcheck", "--db", dsn}); code != 0 {
		t.Fatalf("selfcheck --db: rc=%d:\n%s", code, clip(out, 800))
	}
	if err := os.WriteFile(store.MovedMarker(lite), nil, 0o644); err != nil {
		t.Fatal(err)
	}
	if code, out := runGate(t, env, []string{"selfcheck"}); code != 0 {
		t.Fatalf("표지가 생긴 뒤 selfcheck: rc=%d:\n%s", code, clip(out, 800))
	}
}

// TestSelfUpdateChildMeetsTheSameGate 는 자기 갱신이 새 바이너리를 자식 selfcheck 로 부르는 꼴(argv 는 늘 `selfcheck` 하나 · 원장은
// 환경 FD_DB 로만 - verifyWithSelfcheck)이 FD_DB 로 뜬 기동과 같은 관문 판정을 받는가다 - 감시기가 「ok」를 받고 넘어간 뒤 기동이
// 서는 길이 없어야 한다. SQLite 원장 · 이관 안 된 SQLite 원장 옆의 Postgres 원장은 기동과 같은 사유로 서고, 표지가 생기면 지난다.
func TestSelfUpdateChildMeetsTheSameGate(t *testing.T) {
	if dataVolume() {
		t.Skip("/data 가 있는 기계다 - 이 환경의 SQLite 원장 자리가 가짜 홈 밖이다")
	}
	dsn := storetest.NewBare(t, "")
	if err := store.Migrate(context.Background(), dsn, quietLogger()); err != nil {
		t.Fatal(err)
	}
	home := t.TempDir()
	lite := filepath.Join(home, ".flightdeck", "fd.db")
	if err := os.MkdirAll(filepath.Dir(lite), 0o755); err != nil {
		t.Fatal(err)
	}
	copyLedger(t, storetest.SQLiteV22(t), lite)
	child := func(db string) (int, string, error) {
		env := envOf(map[string]string{"HOME": home, dbEnv: db})
		var out bytes.Buffer
		code := runSelfcheck(nil, env, &out)
		return code, out.String(), ledgerGate(env, resolveDBPath(env, ""), false, 0) // FD_DB 로 뜬 기동의 판정
	}
	for _, db := range []string{lite, dsn} {
		code, out, boot := child(db)
		if boot == nil || code != 1 || !strings.Contains(out, boot.Error()) {
			t.Fatalf("자식 selfcheck(%s)가 기동의 관문 판정과 다르다(rc=%d, 기동 %v):\n%s", store.ParseTarget(db).Shown(), code, boot, clip(out, 800))
		}
	}
	if err := os.WriteFile(store.MovedMarker(lite), nil, 0o644); err != nil {
		t.Fatal(err)
	}
	if code, out, boot := child(dsn); boot != nil || code != 0 {
		t.Fatalf("표지가 생긴 뒤 자식 selfcheck rc=%d · 기동 %v:\n%s", code, boot, clip(out, 800))
	}
}

// TestSetupWithoutDockerMeetsTheLedgerGate 는 도커 없는 fd setup 의 기동 안내가 원장 관문을 비켜 가지 않는가다: 안내의 명령 그대로
// FD_DB 없이 돌리면 Postgres 접속 URL 을 달라며 서고, FD_DB 에 Postgres 를 줘도 이 환경에 이관 안 된 SQLite 원장이 있으면 선다. 안내가
// FD_DB · postgres:// 를 댄다.
func TestSetupWithoutDockerMeetsTheLedgerGate(t *testing.T) {
	if dataVolume() {
		t.Skip("/data 가 있는 기계다 - 이 환경의 SQLite 원장 자리가 가짜 홈 밖이다")
	}
	var step SetupStep
	for _, st := range PlanSetup(SetupState{OS: "linux", Endpoint: Endpoint{URL: DefaultURL, URLSource: "기본값"}}).Steps {
		if strings.HasPrefix(st.Command, "fd serve") {
			step = st
		}
	}
	if step.Command == "" || !strings.Contains(step.What+step.Why, dbEnv) || !strings.Contains(step.Why, "postgres://") {
		t.Fatalf("도커 없는 기동 안내가 FD_DB · postgres:// 를 안 댄다: %+v", step)
	}
	argv := strings.Fields(step.Command)[1:]
	home := t.TempDir()
	if code, out := runGate(t, map[string]string{"HOME": home}, argv); code == 0 || !strings.Contains(out, "Postgres 접속 URL 이 아니다") {
		t.Fatalf("FD_DB 없는 안내 그대로의 기동 rc=%d:\n%s", code, clip(out, 800))
	}
	lite := filepath.Join(home, ".flightdeck", "fd.db")
	if err := os.MkdirAll(filepath.Dir(lite), 0o755); err != nil {
		t.Fatal(err)
	}
	copyLedger(t, storetest.SQLiteV22(t), lite)
	env := map[string]string{"HOME": home, dbEnv: storetest.NewBare(t, "")}
	if code, out := runGate(t, env, argv); code == 0 || !strings.Contains(out, "이관 표지(") {
		t.Fatalf("이관 안 된 SQLite 원장 옆에서 안내 그대로의 기동 rc=%d:\n%s", code, clip(out, 800))
	}
}

// copyLedger 는 SQLite 원장 from(옆 -wal 포함)을 to 로 복사하고 to 를 낸다.
func copyLedger(t *testing.T, from, to string) string {
	t.Helper()
	for _, suf := range []string{"", "-wal"} {
		b, err := os.ReadFile(from + suf)
		if os.IsNotExist(err) && suf != "" {
			continue
		}
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(to+suf, b, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	return to
}
