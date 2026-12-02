package store

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/kweiza/flightdeck/internal/shellq"
	"github.com/kweiza/flightdeck/internal/store/pg"
	"github.com/kweiza/flightdeck/internal/store/storetest"
)

// touchMarker 는 SQLite 원장 path 의 이관 표지를 빈 파일로 남긴다(손으로 `touch` 한 표지와 같다).
func touchMarker(t *testing.T, path string) {
	t.Helper()
	if err := os.WriteFile(MovedMarker(path), nil, 0o644); err != nil {
		t.Fatal(err)
	}
}

// liteSidecars 는 SQLite 원장 path 옆에 SQLite 가 만드는 곁파일 자리다(WAL · 공유 메모리 · 롤백 저널).
func liteSidecars(path string) []string {
	return []string{path + "-wal", path + "-shm", path + "-journal"}
}

// storeRootDoors 는 원장 인자를 받아 원장을 여는 store 의 문 전부다(기동 · 판올림 · 판 재기 · 되돌리기). 이 판은 셋 다 Postgres
// 원장만 연다 - 접속 URL 이 아닌 인자는 sql.Open 전에 SQLiteLedgerRefusal 로 선다.
func storeRootDoors(t *testing.T) map[string]func(path string) error {
	ctx := context.Background()
	return map[string]func(string) error{
		"OpenWithLogger": func(path string) error {
			s, err := OpenWithLogger(path, quietLog())
			if err == nil {
				s.Close()
			}
			return err
		},
		"Migrate": func(path string) error { return Migrate(ctx, path, quietLog()) },
		"MigrateWith": func(path string) error {
			return MigrateWith(ctx, path, MigrateOptions{Target: pg.ImportVersion, BackupDir: t.TempDir()}, quietLog())
		},
		"ProbeMigration": func(path string) error {
			plan, err := ProbeMigration(ctx, path)
			if err == nil {
				return fmt.Errorf("판 재기가 오류 없이 계획 %+v 을 냈다", plan)
			}
			return err
		},
		"Rollback": func(path string) error {
			_, err := Rollback(ctx, path, t.TempDir())
			return err
		},
	}
}

// spot 은 원장 자리 하나의 겉모습이다: 디렉토리의 이름 목록, 원장 파일의 내용 · 크기 · 고친 때(없으면 빈 값), 곁파일마다 있는가.
type spot struct {
	names    []string
	body     string
	size     int64
	mtime    time.Time
	sidecars []bool
}

// spotOf 는 원장 path 자리(그 디렉토리가 없으면 빈 이름 목록)의 겉모습을 잰다.
func spotOf(t *testing.T, path string) spot {
	t.Helper()
	var sp spot
	if entries, err := os.ReadDir(filepath.Dir(path)); err == nil {
		for _, e := range entries {
			sp.names = append(sp.names, e.Name())
		}
	} else if !os.IsNotExist(err) {
		t.Fatal(err)
	}
	if fi, err := os.Stat(path); err == nil {
		raw, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		sp.body, sp.size, sp.mtime = string(raw), fi.Size(), fi.ModTime()
	}
	for _, p := range liteSidecars(path) {
		_, err := os.Lstat(p)
		sp.sidecars = append(sp.sidecars, err == nil)
	}
	return sp
}

func (a spot) equal(b spot) bool {
	return slices.Equal(a.names, b.names) && a.body == b.body && a.size == b.size && a.mtime.Equal(b.mtime) &&
		slices.Equal(a.sidecars, b.sidecars)
}

// TestStoreRootNeverOpensASQLiteLedger 는 store 의 뿌리(기동 · 판올림 · 판 재기 · 되돌리기)가 SQLite 원장을 열지도 새로 만들지도
// 않는다는 것이다. 없는 디렉토리 아래 없는 자리에는 파일도 디렉토리도 만들지 않고, 판 22 원장(이관 판 고정본)은 「이 판부터 열지
// 않는다」로 서며 그 파일의 바이트 · 크기 · 고친 때와 곁파일(-wal · -shm · -journal)의 있고 없음이 그대로다. 문마다 오류는
// SQLiteLedgerRefusal(path) 와 같다 - 원장 관문(cmd)과 같은 처방이다.
//
// ★ sql.Open("sqlite") 는 없는 파일을 만들고, 읽기만 해도 곁파일을 만들거나 WAL 헤더를 고친다. 거절이 여는 것보다 뒤에 있으면 여기서
// 빨갛다.
func TestStoreRootNeverOpensASQLiteLedger(t *testing.T) {
	fixture := storetest.SQLiteV22(t)
	for door, open := range storeRootDoors(t) {
		t.Run(door, func(t *testing.T) {
			// (i) 없는 디렉토리 아래 없는 자리
			parent := filepath.Join(t.TempDir(), "없는-디렉토리")
			missing := filepath.Join(parent, "fd.db")
			err := open(missing)
			if want := SQLiteLedgerRefusal(missing); err == nil || err.Error() != want.Error() {
				t.Errorf("없는 자리: %v\n 기대 %v", err, want)
			}
			if err != nil && !strings.Contains(err.Error(), "Postgres 접속 URL 이 아니다") {
				t.Errorf("없는 자리의 거절이 접속 URL 처방이 아니다: %v", err)
			}
			if _, serr := os.Lstat(parent); !os.IsNotExist(serr) {
				t.Errorf("없는 자리를 거절하며 디렉토리를 만들었다: %v", serr)
			}

			// (ii) 판 22 원장 - 이관 판 고정본의 사본(고친 때를 과거로 박아 고침이 보이게)
			dir := t.TempDir()
			path := filepath.Join(dir, "fd.db")
			mustWrite(t, path, mustRead(t, fixture))
			old := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
			must(t, os.Chtimes(path, old, old))
			before := spotOf(t, path)
			err = open(path)
			if want := SQLiteLedgerRefusal(path); err == nil || err.Error() != want.Error() {
				t.Errorf("판 22 원장: %v\n 기대 %v", err, want)
			}
			if err != nil && (!strings.Contains(err.Error(), "이 판부터 열지 않는다") || !strings.Contains(err.Error(), "이 원장은 건드리지 않았다")) {
				t.Errorf("판 22 원장의 거절이 이관 처방이 아니다: %v", err)
			}
			if after := spotOf(t, path); !after.equal(before) {
				t.Errorf("판 22 원장을 거절하며 자리를 바꿨다:\n 전 이름 %v 크기 %d 고친 때 %v 곁파일 %v\n 뒤 이름 %v 크기 %d 고친 때 %v 곁파일 %v (내용 같음 %v)",
					before.names, before.size, before.mtime, before.sidecars, after.names, after.size, after.mtime, after.sidecars, after.body == before.body)
			}
		})
	}
}

// TestMarkerDecidesBothRefusals 는 원장 자리와 이관 표지를 재는 곳이 하나(sqliteLedgerAt)라서 두 거절이 같은 자리를 같게 읽는다는
// 것이다. 표지가 있으면 SQLiteLedgerRefusal 은 「Postgres 로 옮겼다」 갈래(표지 자리를 댄다)이고 UnmovedSQLiteRefusal 은 받는다.
// 표지 없이 원장이 있으면 UnmovedSQLiteRefusal 은 거절하되 이관 판까지만 까는 단계(--to pg.ImportVersion)는 받는다. 자리를 재지
// 못하면(부모가 파일 · 표지 이름이 NAME_MAX 를 넘는다) 둘 다 「재지 못했다」로 선다 - 옮겼는지 모르는 채로 어느 쪽도 열지 않는다.
func TestMarkerDecidesBothRefusals(t *testing.T) {
	for _, withLedger := range []bool{true, false} {
		path := filepath.Join(t.TempDir(), "fd.db")
		if withLedger {
			mustWrite(t, path, mustRead(t, storetest.SQLiteV22(t)))
		}
		touchMarker(t, path)
		if exists, moved, err := sqliteLedgerAt(path); err != nil || exists != withLedger || !moved {
			t.Fatalf("원장 %v · 표지 있음을 (%v, %v, %v) 로 쟀다", withLedger, exists, moved, err)
		}
		err := SQLiteLedgerRefusal(path)
		if err == nil || !strings.Contains(err.Error(), "Postgres 로 옮겼다(이관 표지 "+MovedMarker(path)+")") {
			t.Errorf("원장 %v · 표지 있음: 옮겼다 갈래가 아니다: %v", withLedger, err)
		}
		if err := UnmovedSQLiteRefusal(path, 0); err != nil {
			t.Errorf("원장 %v · 표지 있음: Postgres 쪽이 거절했다: %v", withLedger, err)
		}
	}

	path := filepath.Join(t.TempDir(), "fd.db")
	mustWrite(t, path, mustRead(t, storetest.SQLiteV22(t)))
	if exists, moved, err := sqliteLedgerAt(path); err != nil || !exists || moved {
		t.Fatalf("원장 있음 · 표지 없음을 (%v, %v, %v) 로 쟀다", exists, moved, err)
	}
	if err := SQLiteLedgerRefusal(path); err == nil || !strings.Contains(err.Error(), "이 판부터 열지 않는다") {
		t.Errorf("표지 없는 원장: 원장 있음 갈래가 아니다: %v", err)
	}
	if err := UnmovedSQLiteRefusal(path, 0); err == nil || !strings.Contains(err.Error(), "이관 표지(") {
		t.Errorf("표지 없는 원장을 두고 Postgres 쪽이 받았다: %v", err)
	}
	if err := UnmovedSQLiteRefusal(path, pg.ImportVersion); err != nil {
		t.Errorf("이관 판까지만 까는 단계(--to %d)를 거절했다: %v", pg.ImportVersion, err)
	}

	// 재지 못하는 자리 둘: 부모가 파일(ENOTDIR) · 원장 이름은 되지만 표지 이름이 NAME_MAX(255)를 넘는다(ENAMETOOLONG).
	dir := t.TempDir()
	file := filepath.Join(dir, "plain")
	must(t, os.WriteFile(file, nil, 0o644))
	long := filepath.Join(dir, strings.Repeat("l", 236)+".db")
	must(t, os.WriteFile(long, nil, 0o644))
	for name, at := range map[string]string{"부모가 파일": filepath.Join(file, "fd.db"), "표지 이름이 길다": long} {
		if _, _, err := sqliteLedgerAt(at); err == nil || !strings.Contains(err.Error(), "재지 못했다") {
			t.Errorf("%s: 재지 못한 자리를 잰 것으로 봤다: %v", name, err)
		}
		if err := SQLiteLedgerRefusal(at); err == nil || !strings.Contains(err.Error(), "재지 못했다") {
			t.Errorf("%s: SQLiteLedgerRefusal 이 재지 못한 것을 안 말한다: %v", name, err)
		}
		if err := UnmovedSQLiteRefusal(at, 0); err == nil || !strings.Contains(err.Error(), "재지 못했다") {
			t.Errorf("%s: 재지 못한 자리를 Postgres 쪽이 받았다: %v", name, err)
		}
	}
}

// TestSQLiteLedgerRefusalNamesOneWayEach 는 SQLite 원장 거절의 순수 갈래 셋이 저마다 한 길만 댄다는 것이다: 표지가 있으면 옮겨 간
// 원장의 URL 을 주라 하고 표지 자리를 대며, 표지 없이 원장이 있으면 사본을 떠 import-sqlite 로 옮기라 하고(이관 판 · 옛 사본을
// 올릴 마지막 SQLite 판 태그), 둘 다 없으면 postgres:// 접속 URL 을 주라 한다. 표지가 있으면 원장이 있어도 옮겼다 갈래다.
func TestSQLiteLedgerRefusalNamesOneWayEach(t *testing.T) {
	const shown, mark = "/x/fd.db", "/x/fd.db.moved-to-postgres"
	for _, c := range []struct {
		exists, moved bool
		want          []string
		not           []string
	}{
		{true, true, []string{"Postgres 로 옮겼다(이관 표지 " + mark + ")"}, []string{"import-sqlite", "Postgres 접속 URL 이 아니다"}},
		{false, true, []string{"Postgres 로 옮겼다(이관 표지 " + mark + ")"}, []string{"import-sqlite", "Postgres 접속 URL 이 아니다"}},
		{true, false, []string{"`fd migrate import-sqlite --from <사본>`", "태그 sqlite-last", fmt.Sprintf("판 %d ", pg.ImportVersion), "이 판부터 열지 않는다"},
			[]string{"옮겼다(", "Postgres 접속 URL 이 아니다"}},
		{false, false, []string{"Postgres 접속 URL 이 아니다", "postgres:// 접속 URL 을 준다"}, []string{"import-sqlite", "옮겼다("}},
	} {
		got := sqliteLedgerRefusal(shown, mark, c.exists, c.moved).Error()
		for _, w := range c.want {
			if !strings.Contains(got, w) {
				t.Errorf("원장 %v · 표지 %v: %q 가 없다:\n%s", c.exists, c.moved, w, got)
			}
		}
		for _, n := range c.not {
			if strings.Contains(got, n) {
				t.Errorf("원장 %v · 표지 %v: %q 가 있다:\n%s", c.exists, c.moved, n, got)
			}
		}
		if !strings.Contains(got, shown) || strings.Contains(got, "—") {
			t.Errorf("원장 %v · 표지 %v: 원장 자리를 안 대거나 긴 대시가 있다:\n%s", c.exists, c.moved, got)
		}
	}
}

// 이관 표지가 있으면 store 의 문이 전부 같은 처방(옮겼다)으로 선다 - 원장 파일이 있든 없든. 없는 자리에는 파일을 만들지 않고,
// 있는 원장은 바이트 하나 안 바뀐다.
func TestMovedMarkerClosesEverySQLiteDoor(t *testing.T) {
	for _, withFile := range []bool{true, false} {
		name := "원장 없음"
		if withFile {
			name = "원장 있음"
		}
		t.Run(name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "fd.db")
			if withFile {
				mustWrite(t, path, mustRead(t, storetest.SQLiteV22(t)))
			}
			touchMarker(t, path)
			before := spotOf(t, path)
			for door, open := range storeRootDoors(t) {
				if err := open(path); err == nil || !strings.Contains(err.Error(), "Postgres 로 옮겼다") {
					t.Errorf("%s 가 표지를 보고 옮겼다 처방으로 서지 않았다: %v", door, err)
				}
			}
			if after := spotOf(t, path); !after.equal(before) {
				t.Fatalf("표지가 있는데 자리가 바뀌었다: %v → %v", before.names, after.names)
			}
		})
	}
}

// 표지는 있는가만 본다 - 빈 파일 · 못 읽는 파일 · 디렉토리 · 내용 있는 파일 모두 표지다.
func TestMovedMarkerIsPresenceOnly(t *testing.T) {
	cases := []struct {
		name string
		make func(t *testing.T, mark string)
	}{
		{"빈 파일", func(t *testing.T, mark string) { must(t, os.WriteFile(mark, nil, 0o644)) }},
		{"못 읽는 파일", func(t *testing.T, mark string) { must(t, os.WriteFile(mark, []byte("{}"), 0)) }},
		{"디렉토리", func(t *testing.T, mark string) { must(t, os.Mkdir(mark, 0o755)) }},
		{"내용", func(t *testing.T, mark string) {
			raw, _ := json.Marshal(movedNote{MovedAt: "2026-11-27T01:02:03Z", Ledger: "0123456789abcdef", Rows: 42})
			must(t, os.WriteFile(mark, raw, 0o644))
		}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "fd.db")
			c.make(t, MovedMarker(path))
			if err := SQLiteLedgerRefusal(path); err == nil || !strings.Contains(err.Error(), "Postgres 로 옮겼다") {
				t.Fatalf("표지(%s)를 보고 서지 않았다: %v", c.name, err)
			}
		})
	}
}

func must(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

// Postgres 판올림 관문의 갈래 전부: 원장이 없거나 표지가 있으면 받고, 표지 없는 원장이 남았으면 이관 판까지만 까는 단계(--to pg.ImportVersion)
// 말고는 거절하며, 원장 자리를 재지 못하면 거절한다.
func TestUnmovedSQLiteRefusal(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "fd.db")
	if err := UnmovedSQLiteRefusal(path, 0); err != nil {
		t.Fatalf("SQLite 원장이 없는데 거절했다: %v", err)
	}
	mustWrite(t, path, mustRead(t, storetest.SQLiteV22(t)))
	for _, to := range []int{0, pg.ImportVersion - 1, pg.ImportVersion + 1} {
		err := UnmovedSQLiteRefusal(path, to)
		if err == nil || !strings.Contains(err.Error(), "이관을 거치지 않은 새 원장") ||
			!strings.Contains(err.Error(), "업그레이드: SQLite 원장을 Postgres 로") || !strings.Contains(err.Error(), "touch") {
			t.Fatalf("--to %d: 표지 없는 원장을 두고 처방과 함께 서지 않았다: %v", to, err)
		}
	}
	if err := UnmovedSQLiteRefusal(path, pg.ImportVersion); err != nil {
		t.Fatalf("이관 판까지만 까는 단계(--to %d)를 거절했다: %v", pg.ImportVersion, err)
	}
	touchMarker(t, path)
	if err := UnmovedSQLiteRefusal(path, 0); err != nil {
		t.Fatalf("표지가 있는데 거절했다: %v", err)
	}

	// 원장 자리 자체를 재지 못한다(부모가 파일이라 ENOTDIR).
	file := filepath.Join(dir, "plain")
	must(t, os.WriteFile(file, nil, 0o644))
	if err := UnmovedSQLiteRefusal(filepath.Join(file, "fd.db"), 0); err == nil || !strings.Contains(err.Error(), "재지 못했다") {
		t.Fatalf("재지 못한 원장 자리를 없는 것으로 봤다: %v", err)
	}
}

// 이관은 커밋한 뒤에만 원본 옆에 표지를 남긴다: 예행은 아무것도 안 남기고, 본 실행은 표지(내용 · 모드)만 남기며 임시 파일을
// 안 남긴다. 그 뒤 store 의 문은 옮겼다 처방으로 서고, 읽기만 하는 맞대기는 그대로 돌며, 같은 원본을 다시 옮기지 않는다.
func TestImportSQLiteLeavesTheMovedMarker(t *testing.T) {
	ctx := context.Background()
	src := importSource(t, importSeed)
	dir := filepath.Dir(src)
	dsn, tgt := importTarget(t)
	before := dirNames(t, dir)

	if _, err := importLedger(t, ctx, src, dsn, TransferOptions{DryRun: true}); err != nil {
		t.Fatalf("예행: %v", err)
	}
	if _, ok := ledgerMovedAt(t, tgt); ok {
		t.Fatal("예행이 대상 원장에 이관 기록을 남겼다")
	}
	// 읽기 전용으로 열어도 SQLite 가 빈 옆 파일(-wal · -shm)을 만든다 - 그것 말고는 그대로여야 한다.
	if got := slices.DeleteFunc(dirNames(t, dir), func(n string) bool { return slices.Contains(liteSidecars(src), filepath.Join(dir, n)) }); !slices.Equal(got, before) {
		t.Fatalf("예행이 원본 디렉토리에 무엇을 남겼다: %v → %v", before, got)
	}

	start := time.Now().UTC().Truncate(time.Second)
	rep, err := importLedger(t, ctx, src, dsn, TransferOptions{})
	if err != nil {
		t.Fatalf("이관: %v", err)
	}
	mark := MovedMarker(src)
	fi, err := os.Stat(mark)
	if err != nil {
		t.Fatalf("이관이 표지를 안 남겼다: %v", err)
	}
	if fi.Mode().Perm()&0o044 == 0 {
		t.Errorf("표지 모드 %v - 서버의 다른 uid 가 못 읽는다", fi.Mode().Perm())
	}
	for _, n := range dirNames(t, dir) {
		if strings.HasPrefix(n, ".") {
			t.Errorf("이관이 임시 파일 %s 를 남겼다", n)
		}
	}
	raw, err := os.ReadFile(mark)
	if err != nil {
		t.Fatal(err)
	}
	var note movedNote
	if err := json.Unmarshal(raw, &note); err != nil {
		t.Fatalf("표지 내용이 JSON 이 아니다: %v\n%s", err, raw)
	}
	at, err := time.Parse(time.RFC3339, note.MovedAt)
	if err != nil || at.Before(start) || at.After(time.Now().UTC().Add(time.Second)) {
		t.Errorf("표지의 옮긴 때 %q 가 이관 시각이 아니다(%v)", note.MovedAt, err)
	}
	// 대상 원장의 이관 기록(언제 옮긴 원장인지의 정본)이 표지의 옮긴 때와 같다.
	if rec, ok := ledgerMovedAt(t, tgt); !ok || !rec.Equal(at) {
		t.Errorf("대상 원장의 이관 기록 %v(%v)이 표지의 옮긴 때 %v 와 다르다", rec, ok, at)
	}
	if note.Schema != pg.ImportVersion || note.Rows != rep.Copied || rep.Copied == 0 {
		t.Errorf("표지의 판 %d · 행 %d, 옮긴 행 %d", note.Schema, note.Rows, rep.Copied)
	}
	if !regexp.MustCompile(`^[0-9a-f]{16}$`).MatchString(note.Ledger) {
		t.Errorf("표지의 원장 식별 %q 가 덤프 이름의 원장 식별 꼴이 아니다", note.Ledger)
	}
	// 되돌리기는 Postgres 안에서 한다(판올림 전 덤프 · 매일 덤프) - 역이관(export-sqlite)과 표지 지우기(rm)는 길과 함께 사라졌다.
	if note.Note == "" || !strings.Contains(note.Undo, "fd migrate --rollback") || !strings.Contains(note.Undo, "매일 덤프") {
		t.Errorf("표지가 무엇인지 · 되돌리는 길을 안 적었다: %+v", note)
	}

	for door, open := range storeRootDoors(t) {
		if err := open(src); err == nil || !strings.Contains(err.Error(), "Postgres 로 옮겼다") {
			t.Errorf("옮긴 원본을 %s 가 옮겼다 처방으로 거절하지 않았다: %v", door, err)
		}
	}
	if again, err := VerifySQLite(ctx, src, dsn, quietLog()); err != nil || !again.Matched() {
		t.Fatalf("옮긴 원본과의 맞대기가 섰다: %v", err)
	}
	fresh, dst := importTarget(t)
	for _, dry := range []bool{true, false} {
		_, err := importLedger(t, ctx, src, fresh, TransferOptions{DryRun: dry})
		if err == nil || !strings.Contains(err.Error(), "다시 옮기지 않는다") {
			t.Fatalf("예행 %v: 옮긴 원본을 다시 옮겼다: %v", dry, err)
		}
	}
	if n := targetRows(t, dst); n != 0 {
		t.Fatalf("거절했는데 새 대상에 %d 행", n)
	}
	if _, ok := ledgerMovedAt(t, dst); ok {
		t.Fatal("거절했는데 새 대상에 이관 기록이 남았다")
	}
}

// 원본 디렉토리에 표지를 남길 수 없으면 옮기기 전에(예행도) 거절하고 대상에 아무것도 쓰지 않는다.
func TestImportSQLiteRefusesWhenTheMarkerCannotBeLeft(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root 는 디렉토리 권한을 넘는다")
	}
	ctx := context.Background()
	src := importSource(t, importSeed)
	dir := filepath.Dir(src)
	dsn, dst := importTarget(t)
	// 옆 파일이 미리 있으면 SQLite 는 읽기 전용 디렉토리에서도 원본을 연다(옆 파일에 쓴다) - 거절이 원본 열기가 아니라 표지
	// 자리에서 나야 한다.
	for _, p := range liteSidecars(src)[:2] {
		must(t, os.WriteFile(p, nil, 0o644))
	}
	must(t, os.Chmod(dir, 0o555))
	t.Cleanup(func() { _ = os.Chmod(dir, 0o755) })
	for _, dry := range []bool{true, false} {
		_, err := importLedger(t, ctx, src, dsn, TransferOptions{DryRun: dry})
		if err == nil || !strings.Contains(err.Error(), "이관 표지를 남길 수 없다") {
			t.Fatalf("예행 %v: 표지를 못 남기는 자리에서 옮겼다: %v", dry, err)
		}
	}
	if n := targetRows(t, dst); n != 0 {
		t.Fatalf("거절했는데 대상에 %d 행", n)
	}
	if _, err := os.Lstat(MovedMarker(src)); err == nil {
		t.Fatal("거절했는데 표지가 생겼다")
	}
}

// 커밋한 뒤 표지를 못 남기면 실패로 내되 커밋했다고 말하고 손으로 남기는 명령(touch)을 낸다.
func TestLeaveMovedMarkSaysTheCommitHappened(t *testing.T) {
	src := importSource(t, "")
	_, dst := importTarget(t)
	mark, err := reserveMovedMark(src)
	if err != nil {
		t.Fatal(err)
	}
	defer mark.release(quietLog())
	must(t, os.Remove(mark.tmp)) // 잡아 둔 자리가 사라졌다
	err = dst.leaveMovedMark(context.Background(), mark, time.Now(), 7, "")
	if err == nil || !strings.Contains(err.Error(), "7 행, 커밋했다") || !strings.Contains(err.Error(), "touch "+shellq.Quote(MovedMarker(src))) {
		t.Fatalf("표지를 못 남긴 실패가 커밋 · 손 처방을 안 말한다: %v", err)
	}
	if _, err := os.Lstat(MovedMarker(src)); err == nil {
		t.Fatal("실패했다면서 표지가 생겼다")
	}
}

// ledgerMovedAt 은 Postgres 원장 s 의 이관 기록(판 표의 주석, MovedRecordSQL)이 적은 옮긴 때다(기록이 없으면 false).
func ledgerMovedAt(t *testing.T, s *Store) (time.Time, bool) {
	t.Helper()
	var note *string
	if err := s.db.raw.QueryRowContext(context.Background(),
		`SELECT obj_description('schema_version'::regclass, 'pg_class')`).Scan(&note); err != nil {
		t.Fatal(err)
	}
	if note == nil || !strings.HasPrefix(*note, movedRecordPrefix) {
		return time.Time{}, false
	}
	at, err := time.Parse(time.RFC3339, strings.TrimPrefix(*note, movedRecordPrefix))
	if err != nil {
		t.Fatalf("이관 기록 %q 의 때를 못 읽는다: %v", *note, err)
	}
	return at, true
}

// 이관 기록은 판 표의 주석이다: 머리 뒤에 옮긴 때를 UTC RFC3339 로 적는다(옛 판이 그 꼴로 읽었다). 기록을 안 단 원장 · 머리가 다른
// 주석은 기록이 아니다.
func TestMovedRecordIsATableCommentInUTC(t *testing.T) {
	_, s := ledgerAtVersion(t, pg.ImportVersion)
	if _, ok := ledgerMovedAt(t, s); ok {
		t.Fatal("기록을 안 단 원장에 기록이 있다")
	}
	pgExec(t, s, `COMMENT ON TABLE schema_version IS '사람이 단 설명'`)
	if _, ok := ledgerMovedAt(t, s); ok {
		t.Fatal("머리가 다른 주석을 기록으로 읽었다")
	}
	at := time.Date(2026, 11, 27, 1, 2, 3, 0, time.FixedZone("KST", 9*3600))
	pgExec(t, s, MovedRecordSQL(at))
	var note string
	if err := s.db.raw.QueryRowContext(context.Background(),
		`SELECT obj_description('schema_version'::regclass, 'pg_class')`).Scan(&note); err != nil {
		t.Fatal(err)
	}
	if want := movedRecordPrefix + "2026-11-26T16:02:03Z"; note != want {
		t.Fatalf("이관 기록 %q, 기대 %q", note, want)
	}
	if got, ok := ledgerMovedAt(t, s); !ok || !got.Equal(at) {
		t.Fatalf("기록 %v %v, 기대 %v", got, ok, at)
	}
}
