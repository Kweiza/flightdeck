package main

import (
	"bytes"
	"context"
	"crypto/sha256"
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

// gateCmds 는 원장 관문(ledgerGate)을 지나는 명령 전부다. migrate 의 「사본 올리기」(--db 로 준 있는 SQLite 파일)는 따로 잰다.
var gateCmds = []gateCmd{
	{"serve", func(db string) []string { return []string{"serve", "--addr", "127.0.0.1:0", "--db", db} }},
	{"selfcheck", func(db string) []string { return []string{"selfcheck", "--db", db} }},
	{"migrate --rollback", func(db string) []string { return []string{"migrate", "--rollback", "--db", db} }},
	{"admin recover", func(db string) []string { return []string{"admin", "recover", "fx-admin", "--db", db} }},
	{"export --judgments", func(db string) []string {
		return []string{"export", "--judgments", "--out", filepath.Join(os.TempDir(), "fd-gate-unused-out"), "--db", db}
	}},
}

// runGate 는 명령 c 를 원장 db 로 돌려 종료 코드와 출력(표준 출력 + 오류)을 낸다.
func runGate(t *testing.T, env map[string]string, args []string) (int, string) {
	t.Helper()
	var out, errb bytes.Buffer
	code := run(args, envOf(env), strings.NewReader(""), &out, &errb)
	return code, out.String() + errb.String()
}

// dirPrint 는 디렉토리 dir 의 파일 이름 · 내용 지문이다(재귀, 정렬).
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
		lines = append(lines, fmt.Sprintf("%s %x", rel, sha256.Sum256(b)))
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

// TestMigrateRaisesOnlyAnExplicitSQLiteCopy 는 SQLite 원장 갈래의 예외 하나다: `fd migrate --db <있는 SQLite 파일>` 은 그 파일을 이관
// 판까지 올린다(마지막 SQLite 판이 하는 사본 올리기). 같은 파일이어도 FD_DB 로 고르거나 --rollback · 다른 --to 를 주면 선다.
func TestMigrateRaisesOnlyAnExplicitSQLiteCopy(t *testing.T) {
	ctx := context.Background()
	at21 := func(t *testing.T) string {
		t.Helper()
		p := filepath.Join(t.TempDir(), "copy.db")
		if err := store.MigrateTo(ctx, p, 21, quietLogger()); err != nil {
			t.Fatal(err)
		}
		return p
	}
	env := map[string]string{"HOME": t.TempDir()}
	for _, c := range []struct {
		name string
		args func(p string) []string
		fdDB bool
	}{
		{"FD_DB 로 고른 원장", func(string) []string { return []string{"migrate"} }, true},
		{"--rollback", func(p string) []string { return []string{"migrate", "--rollback", "--db", p} }, false},
		{"이관 판 아닌 --to", func(p string) []string { return []string{"migrate", "--to", "20", "--db", p} }, false},
	} {
		t.Run(c.name, func(t *testing.T) {
			p := at21(t)
			e := maps.Clone(env)
			if c.fdDB {
				e[dbEnv] = p
			}
			before := dirPrint(t, filepath.Dir(p))
			if code, out := runGate(t, e, c.args(p)); code == 0 || !strings.Contains(out, "이 판부터 열지 않는다") {
				t.Fatalf("rc=%d:\n%s", code, clip(out, 800))
			}
			if after := dirPrint(t, filepath.Dir(p)); after != before {
				t.Fatalf("거절했는데 사본 자리가 바뀌었다")
			}
		})
	}
	for _, to := range []string{"", "22"} {
		t.Run("사본 올리기 --to="+to, func(t *testing.T) {
			p := at21(t)
			args := []string{"migrate", "--db", p}
			if to != "" {
				args = append(args, "--to", to)
			}
			if code, out := runGate(t, env, args); code != 0 {
				t.Fatalf("사본을 올리지 못했다 rc=%d:\n%s", code, clip(out, 800))
			}
			plan, err := store.ProbeMigration(ctx, p)
			if err != nil || plan.Action != store.MigrateNone || pg.ImportVersion != store.SchemaVersion {
				t.Fatalf("올린 사본의 계획 %+v (%v) - 이관 판 %d 이어야 한다", plan, err, pg.ImportVersion)
			}
		})
	}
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

// TestSelfUpdateChildMeetsTheSameGate 는 자기 갱신이 새 바이너리를 자식 selfcheck 로 부르는 꼴(selfcheckArgs 의 argv · 환경 FD_DB)이
// FD_DB 로 뜬 기동과 같은 관문 판정을 받는가다 - 감시기가 「ok」를 받고 넘어간 뒤 기동이 서는 길이 없어야 한다. 이관 안 된 SQLite 원장
// (--db 로 실린다) · 그 옆의 Postgres 원장(환경으로만 간다)은 기동과 같은 사유로 서고, 표지가 생기면 지난다.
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
		code := runSelfcheck(selfcheckArgs(db)[1:], env, &out)
		return code, out.String(), ledgerGate(env, resolveDBPath(env, ""), false, 0, ledgerOpen) // FD_DB 로 뜬 기동의 판정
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

// TestSQLiteLedgerRefusalNamesOneWayEach 는 거절 문구 셋이 그 자리의 사실 둘(원장 · 표지)로만 갈리고, 갈래마다 다음 한 길을 대는가다.
func TestSQLiteLedgerRefusalNamesOneWayEach(t *testing.T) {
	for _, c := range []struct {
		exists, moved bool
		want, not     string
	}{
		{true, false, "import-sqlite", "옮겼다"},
		{true, true, "Postgres 로 옮겼다", "import-sqlite"},
		{false, true, "Postgres 로 옮겼다", "import-sqlite"},
		{false, false, "postgres:// 접속 URL 을 준다", "import-sqlite"},
	} {
		got := sqliteLedgerRefusal("/x/fd.db", c.exists, c.moved).Error()
		if !strings.Contains(got, c.want) || strings.Contains(got, c.not) {
			t.Errorf("원장 %v · 표지 %v: %q 가 있고 %q 는 없어야 한다:\n%s", c.exists, c.moved, c.want, c.not, got)
		}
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
