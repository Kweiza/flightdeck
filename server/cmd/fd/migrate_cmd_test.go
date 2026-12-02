package main

import (
	"context"
	"database/sql"
	"fmt"
	"maps"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/kweiza/flightdeck/internal/store"
	"github.com/kweiza/flightdeck/internal/store/pg"
	"github.com/kweiza/flightdeck/internal/store/storetest"
)

// ─────────────────────────────────────────────────────────────────────────────
// `fd migrate` — 설계 §7 처방 ①·③(적용 분리 · 롤백 명령)
// ─────────────────────────────────────────────────────────────────────────────
//
// ★ 이 명령이 없던 동안 §7 의 세 처방 중 ②(백업)만 구현돼 있었다. 적용이 store.Open() 안에
// 있어서 나쁜 증분은 "서버가 안 뜬다" 로 나타났고, 고칠 수단도 같은 바이너리를 다시 띄우는
// 것뿐이었다 — 그 모양을 §7 이 크래시루프라 부른다.

// --to N 은 **그 버전에서 멈춘다.**
//
// ★ 이것이 §7 ①의 실질이다. 나쁜 증분이 N 단에 있으면 N-1 까지만 올려 놓고 서버를 옛
// 바이너리로 계속 돌릴 수 있다. 그 선택지가 없으면 판올림은 전부 아니면 전무다.
func TestMigrateToStopsAtTheRequestedVersion(t *testing.T) {
	h := newHarness(t)
	dsn := storetest.NewBare(t, "")
	env := maps.Clone(h.env)
	env[backupDirEnv] = fakeDumpOnPath(t, dsn) // 판이 든 원장의 판올림은 덤프부터 뜬다
	target := store.SchemaVersion - 1

	rc, out := h.runEnv(env, "", "migrate", "--db", dsn, "--to", itoa(int64(target)))
	if rc != 0 {
		t.Fatalf("--to 적용이 rc=%d 로 끝났다: %s", rc, out)
	}

	// ★ 서버는 이 원장을 **거절해야 한다** — 아직 이 바이너리의 버전이 아니다.
	//   여기서 열리면 --to 가 무시되고 끝까지 올라간 것이다.
	if s, err := store.Open(dsn); err == nil {
		s.Close()
		t.Fatalf("--to %d 로 멈췄다는데 서버가 열었다 — 끝까지 올라갔다", target)
	}

	// 그리고 이어서 끝까지 올릴 수 있어야 한다.
	if rc, out := h.runEnv(env, "", "migrate", "--db", dsn); rc != 0 {
		t.Fatalf("이어 올리기가 rc=%d 로 끝났다: %s", rc, out)
	}
	s, err := store.Open(dsn)
	if err != nil {
		t.Fatalf("이어 올린 원장을 못 연다: %v", err)
	}
	s.Close()
}

// 지금보다 낮은 --to 는 인덱스만 더한 판을 내린다(기록을 잃지 않는다): 19→18 은 되고, 서버는 그 원장을 (판이 낮아) 거절하고, 다시
// 올리면 연다. 기준선(18) 아래는 길이 없어 거절하고, 표를 바꾼 판(20→19, 21→20 …)을 지나는 내림은 거절하며 판올림 전 덤프로 되돌리는
// 길을 말한다. 지금 판에서 25→22 는 된다(023 은 인덱스만, 024 는 이관 밖 새 표만, 025 는 기존 표에 NULL 칸만 더했고 그 표 · 칸이
// 비었다 - 한 트랜잭션).
//
// ★ 내리는 판 번호가 리터럴이다(SchemaVersion-1 이 아니다). 내릴 수 있는 증분은 019 · 023 · 024 · 025 이고(store.TestDownStepsLowerOnlyAdditiveSteps),
// 그 사실은 뒤에 증분이 더 붙어도 안 변한다 - 22 아래로 내리는 길은 022→021 을 지나 거절이다(21 아래 19 까지 잰다).
func TestMigrateToLowersAnIndexOnlyStep(t *testing.T) {
	h := newHarness(t)
	dsn := storetest.NewBare(t, "")
	env := maps.Clone(h.env)
	env[backupDirEnv] = fakeDumpOnPath(t, dsn)
	if rc, out := h.runEnv(env, "", "migrate", "--db", dsn, "--to", "19"); rc != 0 {
		t.Fatalf("판 19 적용 실패(rc=%d): %s", rc, out)
	}
	rc, out := h.runEnv(env, "", "migrate", "--db", dsn, "--to", "18")
	if rc != 0 || !strings.Contains(out, "맞췄다: 스키마 18판") {
		t.Fatalf("내림이 rc=%d 로 끝났거나 판을 안 말한다: %s", rc, out)
	}
	if s, err := store.Open(dsn); err == nil {
		s.Close()
		t.Fatal("내렸다는데 서버가 그대로 연다")
	}
	refused := func(to string, why ...string) {
		t.Helper()
		rc, out := h.runEnv(env, "", "migrate", "--db", dsn, "--to", to)
		if rc == 0 {
			t.Fatalf("--to %s: 내렸다(rc=0): %s", to, out)
		}
		for _, w := range why {
			if !strings.Contains(out, w) {
				t.Fatalf("--to %s: 사유에 %q 가 없다(rc=%d): %s", to, w, rc, out)
			}
		}
	}
	refused("17", "기준선은 내리지 않는다")
	if rc, out := h.runEnv(env, "", "migrate", "--db", dsn); rc != 0 {
		t.Fatalf("다시 올리기 실패(rc=%d): %s", rc, out)
	}
	for v := 21; v >= 19; v-- {
		refused(itoa(int64(v)), "인덱스 · 이관 밖의 새 표 · 기존 표의 NULL 칸만 더한 것이 아니라", "fd migrate --rollback")
	}
	s, err := store.Open(dsn)
	if err != nil {
		t.Fatalf("다시 올린 원장을 못 연다(거절한 내림이 원장을 바꿨나): %v", err)
	}
	s.Close()
	if rc, out := h.runEnv(env, "", "migrate", "--db", dsn, "--to", "22"); rc != 0 || !strings.Contains(out, "맞췄다: 스키마 22판") {
		t.Fatalf("25→22 내림이 rc=%d 로 끝났거나 판을 안 말한다: %s", rc, out)
	}
	if s, err := store.Open(dsn); err == nil {
		s.Close()
		t.Fatal("22 로 내렸다는데 서버가 그대로 연다")
	}
	if rc, out := h.runEnv(env, "", "migrate", "--db", dsn); rc != 0 {
		t.Fatalf("22 에서 다시 올리기 실패(rc=%d): %s", rc, out)
	}
	if s, err = store.Open(dsn); err != nil {
		t.Fatalf("22 에서 다시 올린 원장을 못 연다: %v", err)
	}
	s.Close()
}

// --to 와 --rollback 을 함께 주면 아무것도 하지 않는다(runExport 의 형식 규율과 같다).
func TestMigrateRefusesToAndRollbackTogether(t *testing.T) {
	h := newHarness(t)
	rc, out := h.run("", "migrate", "--db", storetest.NewBare(t, ""), "--to", "2", "--rollback")
	if rc != 2 || !strings.Contains(out, "함께 줬다") {
		t.Fatalf("--to 와 --rollback 을 함께 받았다(rc=%d, 2 여야 한다): %s", rc, out)
	}
}

// Postgres 원장도 같은 명령이 빈 DB 에 기준선을 깔고, 서버가 그것을 연다. 두 번째는 아무것도 안 한다. 접속 URL 의
// 어떤 조각도 출력에 안 실린다(표시값은 postgres 다).
func TestMigrateLaysAPostgresLedgerTheServerCanOpen(t *testing.T) {
	h := newHarness(t)
	dsn := storetest.NewBare(t, "")
	u, err := url.Parse(dsn)
	if err != nil {
		t.Fatal(err)
	}
	name := strings.TrimPrefix(u.Path, "/")

	rc, first := h.run("", "migrate", "--db", dsn)
	if rc != 0 {
		t.Fatalf("Postgres 적용이 rc=%d 로 끝났다: %s", rc, first)
	}
	s, err := store.Open(dsn)
	if err != nil {
		t.Fatalf("적용했다는데 서버가 그 원장을 못 연다: %v\n출력: %s", err, first)
	}
	s.Close()
	rc, second := h.run("", "migrate", "--db", dsn)
	if rc != 0 || !strings.Contains(second, "이미") {
		t.Fatalf("두 번째 적용(rc=%d)이 '이미 맞다'를 안 말한다: %s", rc, second)
	}
	for _, out := range []string{first, second} {
		if strings.Contains(out, dsn) || strings.Contains(out, name) {
			t.Fatalf("출력에 접속 URL 조각이 실렸다: %s", out)
		}
	}
}

// `fd migrate --to 22 --require-empty`(README 이관 절의 대상 깔기)는 빈 원장을 올리고, 판이 맞은 빈 원장을 다시 돌려도 「이미 맞다」로
// 건너뛰지 않고 실행기에서 빈 원장인지 잰다. 행이 하나라도 생긴 원장은 판을 그대로 두고 1 로 선다. 접속 URL 은 출력에 없다.
func TestMigrateRequireEmptyLaysOnlyAnEmptyTarget(t *testing.T) {
	h := newHarness(t)
	dsn := storetest.NewBare(t, "")
	args := []string{"migrate", "--db", dsn, "--to", itoa(int64(pg.ImportVersion)), "--require-empty"}
	for i := 0; i < 2; i++ {
		if rc, out := h.run("", args...); rc != 0 || !strings.Contains(out, "빈 원장을 맞췄다") {
			t.Fatalf("%d 번째: 빈 원장 깔기가 rc=%d: %s", i+1, rc, out)
		}
	}
	db, err := sql.Open("pgx", dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec(`INSERT INTO project(id, path, created_at) VALUES ('p', '/repo', '2026-01-01T00:00:00Z')`); err != nil {
		t.Fatal(err)
	}
	rc, out := h.run("", args...)
	if rc != 1 || !strings.Contains(out, "대상이 비어 있지 않다") || strings.Contains(out, dsn) {
		t.Fatalf("행이 있는 원장을 rc=%d 로 받았거나 접속 URL 을 냈다: %s", rc, out)
	}
}

// `fd migrate --to 22 --require-empty --dry-run`(README 「켜기 전에 섰을 때」의 가)은 실행기와 같은 빈 대상 판정을 읽기만 해서 잰다:
// 빈 DB · 기준선만 깐 빈 원장은 0, 행이 생긴 원장은 1 이고, 어느 쪽이든 판 · 스키마를 바꾸지 않는다. --require-empty 없이는 받지 않는다.
func TestMigrateRequireEmptyDryRunOnlyMeasures(t *testing.T) {
	h := newHarness(t)
	dsn := storetest.NewBare(t, "")
	db, err := sql.Open("pgx", dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	hasVersion := func() bool {
		var ok bool
		if err := db.QueryRow(`SELECT to_regclass('schema_version') IS NOT NULL`).Scan(&ok); err != nil {
			t.Fatal(err)
		}
		return ok
	}
	dry := []string{"migrate", "--db", dsn, "--to", itoa(int64(pg.ImportVersion)), "--require-empty", "--dry-run"}
	if rc, out := h.run("", dry...); rc != 0 || !strings.Contains(out, "빈 원장이다") || hasVersion() {
		t.Fatalf("빈 DB 의 재기가 rc=%d 거나 판을 깔았다(%v): %s", rc, hasVersion(), out)
	}
	if rc, out := h.run("", "migrate", "--db", dsn, "--to", itoa(int64(pg.ImportVersion)), "--require-empty"); rc != 0 {
		t.Fatalf("빈 원장 깔기가 rc=%d: %s", rc, out)
	}
	if rc, out := h.run("", dry...); rc != 0 || !strings.Contains(out, "빈 원장이다") {
		t.Fatalf("기준선만 깐 빈 원장의 재기가 rc=%d: %s", rc, out)
	}
	if _, err := db.Exec(`INSERT INTO project(id, path, created_at) VALUES ('p', '/repo', '2026-01-01T00:00:00Z')`); err != nil {
		t.Fatal(err)
	}
	if rc, out := h.run("", dry...); rc != 1 || !strings.Contains(out, "대상이 비어 있지 않다") || strings.Contains(out, dsn) {
		t.Fatalf("행이 있는 원장의 재기가 rc=%d 거나 접속 URL 을 냈다: %s", rc, out)
	}
	if rc, out := h.run("", "migrate", "--db", dsn, "--dry-run"); rc != 2 || !strings.Contains(out, "--require-empty 와 함께만") {
		t.Fatalf("--require-empty 없는 --dry-run 을 받았다(rc=%d): %s", rc, out)
	}
}

// Postgres 의 --rollback 은 원장에 붙어 그 원장의 가장 최근 덤프를 고르고 복원 스크립트를 내며, 되돌렸다고 말하지 않는다.
// 덤프 자리는 --backup-dir, 없으면 FD_BACKUP_DIR 이다. 원장을 --db 없이 FD_DB 로 골라도 같다 - 이 환경의 SQLite 원장 자리가
// 비었으면 SQLite 판정(원장 관문)에서 서지 않고 그 원장의 덤프 고르기에 닿으며, 그 자리에 아무것도 만들지 않는다. 출력에 접속
// URL 의 조각이 없다.
func TestMigrateRollbackNamesThePostgresDump(t *testing.T) {
	h := newHarness(t)
	dsn := storetest.NewBare(t, "")
	if err := store.Migrate(context.Background(), dsn, nil); err != nil {
		t.Fatalf("이전 실행기: %v", err)
	}
	u, err := url.Parse(dsn)
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()

	rc, out := h.run("", "migrate", "--db", dsn, "--rollback", "--backup-dir", dir)
	if rc == 0 || !strings.Contains(out, "되돌릴 덤프가 없다") {
		t.Fatalf("덤프 없는 되돌리기(rc=%d): %s", rc, out)
	}
	id := regexp.MustCompile(`식별 ([0-9a-f]{16})`).FindStringSubmatch(out)
	if id == nil {
		t.Fatalf("덤프 없는 되돌리기가 원장 식별을 안 말한다: %s", out)
	}
	dump := filepath.Join(dir, fmt.Sprintf("fd-%s-from%d-20261126T160203Z.dump", id[1], store.SchemaVersion))
	if err := os.WriteFile(dump, []byte(storetest.FakeDump(strings.TrimPrefix(u.Path, "/"), 16)), 0o600); err != nil {
		t.Fatal(err)
	}
	db, err := sql.Open("pgx", dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec(`UPDATE schema_version SET version = version + 1`); err != nil { // 덤프 뒤로 판올림이 커밋됐다
		t.Fatal(err)
	}
	env := map[string]string{backupDirEnv: dir}
	for k, v := range h.env {
		env[k] = v
	}
	viaEnv := maps.Clone(env)
	viaEnv[dbEnv] = dsn
	for _, c := range []struct {
		name string
		env  map[string]string
		args []string
	}{
		{"--db · --backup-dir", env, []string{"migrate", "--db", dsn, "--rollback", "--backup-dir", dir}},
		{"--db · FD_BACKUP_DIR", env, []string{"migrate", "--db", dsn, "--rollback"}},
		{"FD_DB · FD_BACKUP_DIR", viaEnv, []string{"migrate", "--rollback"}},
	} {
		t.Run(c.name, func(t *testing.T) {
			lite := sqliteLedgerPath(envOf(c.env))
			if _, viaFD := c.env[dbEnv]; viaFD {
				if dataVolume() {
					t.Skip("/data 가 있는 기계다 - 이 환경의 SQLite 원장 자리가 가짜 홈 밖이다")
				}
				if _, err := os.Lstat(lite); !os.IsNotExist(err) {
					t.Fatalf("전제가 깨졌다 - 이 환경의 SQLite 원장 자리 %s 가 비어 있지 않다(%v)", lite, err)
				}
			}
			rc, out := h.runEnv(c.env, "", c.args...)
			if rc != 0 {
				t.Fatalf("%q: rc=%d: %s", c.args, rc, out)
			}
			for _, frag := range []string{"덤프: " + dump, "아직 되돌리지 않았다", "\n#!/bin/sh\n", `pg_restore -h "$PGHOST" -p "$PGPORT" -U "$PGUSER"`} {
				if !strings.Contains(out, frag) {
					t.Errorf("%q: 출력에 %q 가 없다: %s", c.args, frag, out)
				}
			}
			if strings.Contains(out, "에서 되돌렸다") || strings.Contains(out, strings.TrimPrefix(u.Path, "/")) || strings.Contains(out, u.Host) {
				t.Errorf("%q: 되돌렸다고 말하거나 접속 조각을 실었다: %s", c.args, out)
			}
			if _, err := os.Lstat(filepath.Dir(lite)); !os.IsNotExist(err) && !dataVolume() {
				t.Errorf("%q: 되돌리기가 이 환경의 SQLite 원장 자리(%s)에 무엇을 만들었다(%v)", c.args, filepath.Dir(lite), err)
			}
		})
	}
}

func TestResolveBackupDir(t *testing.T) {
	fallback := ""
	if fi, err := os.Stat(defaultBackupDir); err == nil && fi.IsDir() {
		fallback = defaultBackupDir
	}
	for _, c := range []struct {
		env        map[string]string
		flag, want string
	}{
		{map[string]string{backupDirEnv: "/from-env"}, "/from-flag", "/from-flag"},
		{map[string]string{backupDirEnv: "/from-env"}, " ", "/from-env"},
		{map[string]string{backupDirEnv: "  "}, "", fallback},
		{nil, "", fallback},
	} {
		if got := resolveBackupDir(envOf(c.env), c.flag); got != c.want {
			t.Errorf("resolveBackupDir(%v, %q) = %q, 기대 %q", c.env, c.flag, got, c.want)
		}
	}
}

// FD_DUMP_TIMEOUT 은 Go 시간 표기의 양수만 받는다. 비면 0(store 의 기본값)이다. 못 읽는 값 · 0 이하는 거절한다 - 기본값으로
// 물러서면 늘렸다고 믿은 기한이 기본값에서 끊기고, 0 은 「기한 없음」이 아니다. 범위(1초 이상 · 밀리초 int 최댓값 이하)도 store 와
// 같은 판정으로 여기서 거절한다.
func TestResolveDumpTimeout(t *testing.T) {
	for _, c := range []struct {
		env  map[string]string
		want time.Duration
		ok   bool
	}{
		{nil, 0, true},
		{map[string]string{dumpTimeoutEnv: "  "}, 0, true},
		{map[string]string{dumpTimeoutEnv: "45m"}, 45 * time.Minute, true},
		{map[string]string{dumpTimeoutEnv: " 2h "}, 2 * time.Hour, true},
		{map[string]string{dumpTimeoutEnv: "30"}, 0, false},
		{map[string]string{dumpTimeoutEnv: "0"}, 0, false},
		{map[string]string{dumpTimeoutEnv: "-5m"}, 0, false},
		{map[string]string{dumpTimeoutEnv: "1s"}, time.Second, true},
		{map[string]string{dumpTimeoutEnv: "30ms"}, 0, false},
		{map[string]string{dumpTimeoutEnv: "999ms"}, 0, false},
		{map[string]string{dumpTimeoutEnv: "600h"}, 0, false},
	} {
		got, err := resolveDumpTimeout(envOf(c.env))
		if (err == nil) != c.ok || got != c.want {
			t.Errorf("resolveDumpTimeout(%v) = %s, %v (기대 %s, 받음 %v)", c.env, got, err, c.want, c.ok)
		}
		if err != nil && !strings.Contains(err.Error(), dumpTimeoutEnv) {
			t.Errorf("resolveDumpTimeout(%v) 의 거절이 변수 이름을 안 말한다: %v", c.env, err)
		}
	}
}

// 못 읽는 FD_DUMP_TIMEOUT 이면 `fd migrate` 는 원장을 건드리지 않고 거절한다 - 판이 이미 맞는 날에도 그렇다.
func TestMigrateRefusesAnUnreadableDumpTimeout(t *testing.T) {
	h := newHarness(t)
	fresh := storetest.NewBare(t, "")
	env := map[string]string{dumpTimeoutEnv: "half an hour"}
	for k, v := range h.env {
		env[k] = v
	}
	rc, out := h.runEnv(env, "", "migrate", "--db", fresh)
	if rc != 2 || !strings.Contains(out, dumpTimeoutEnv) {
		t.Fatalf("못 읽는 덤프 기한(rc=%d): %s", rc, out)
	}
	if plan, err := store.ProbeMigration(context.Background(), fresh); err != nil || plan.Action != store.MigrateApply {
		t.Fatalf("거절했는데 빈 원장에 무엇을 깔았다: %+v %v", plan, err)
	}
}

// 범위 밖 FD_DUMP_TIMEOUT 도 판이 이미 맞는 날에 거절한다(종료 코드 2). 판이 맞으면 실행기를 열지 않고 끝나므로, 범위를
// 실행기에만 맡기면 그날은 「이미 맞다」로 지나고 다음 판올림 날에야 실패한다.
func TestMigrateRefusesAnOutOfRangeDumpTimeoutWhenUpToDate(t *testing.T) {
	h := newHarness(t)
	fresh := storetest.NewBare(t, "")
	if rc, out := h.run("", "migrate", "--db", fresh); rc != 0 {
		t.Fatalf("첫 적용 실패(rc=%d): %s", rc, out)
	}
	env := map[string]string{dumpTimeoutEnv: "30ms"}
	for k, v := range h.env {
		env[k] = v
	}
	rc, out := h.runEnv(env, "", "migrate", "--db", fresh)
	if rc != 2 || !strings.Contains(out, dumpTimeoutEnv) || !strings.Contains(out, "30ms") || strings.Contains(out, "이미 맞다") {
		t.Fatalf("판이 맞는 날의 범위 밖 덤프 기한(rc=%d): %s", rc, out)
	}
}

// Postgres 판올림(--db 없이 FD_DB)은 이 환경의 SQLite 원장 자리(가짜 홈의 ~/.flightdeck/fd.db)에 이관 표지 없는 원장이 남아
// 있으면 기준선을 깔지도 판을 올리지도 않는다 - 이관 판까지만 까는 --to pg.ImportVersion 은 받는다. 표지가 있거나 원장이 없으면 받고, --db 로 준
// 원장은 재지 않는다. 거꾸로 표지가 있으면 그 SQLite 원장을 고른 판올림이 선다(원장 관문).
func TestMigratePostgresRefusesBesideAnUnmovedSQLiteLedger(t *testing.T) {
	if dataVolume() {
		t.Skip("/data 가 있는 기계다 - 이 환경의 SQLite 원장 자리가 가짜 홈 밖이다")
	}
	ctx := context.Background()
	h := newHarness(t)
	dsn := storetest.NewBare(t, "")
	u, err := url.Parse(dsn)
	if err != nil {
		t.Fatal(err)
	}
	env := maps.Clone(h.env)
	env[dbEnv] = dsn
	env[backupDirEnv] = fakeDumpOnPath(t, dsn) // --db 로 준 원장은 이관 판 위로 올린다 - 판이 든 원장의 판올림은 덤프부터 뜬다
	lite := filepath.Join(h.home, ".flightdeck", "fd.db")
	if got := sqliteLedgerPath(envOf(env)); got != lite {
		t.Fatalf("이 환경의 SQLite 원장 자리가 %q 다 - 가짜 홈의 %q 여야 한다", got, lite)
	}
	if err := os.MkdirAll(filepath.Dir(lite), 0o755); err != nil {
		t.Fatal(err)
	}
	copyLedger(t, storetest.SQLiteV22(t), lite) // 옮기지 않고 남은 SQLite 판 원장
	var outs []string
	step := func(want int, wantText string, args ...string) {
		t.Helper()
		rc, out := h.runEnv(env, "", append([]string{"migrate"}, args...)...)
		outs = append(outs, out)
		if rc != want || !strings.Contains(out, wantText) {
			t.Fatalf("fd migrate %v: rc=%d(기대 %d), %q 가 없다:\n%s", args, rc, want, wantText, out)
		}
	}
	plan := func() store.MigrationAction {
		t.Helper()
		p, err := store.ProbeMigration(ctx, dsn)
		if err != nil {
			t.Fatal(err)
		}
		return p.Action
	}

	step(1, "이관을 거치지 않은 새 원장")
	if got := plan(); got != store.MigrateApply {
		t.Fatalf("거절했는데 빈 클러스터에 무엇을 깔았다: %s", got)
	}
	step(0, fmt.Sprintf("맞췄다: 스키마 %d판", pg.ImportVersion), "--to", fmt.Sprint(pg.ImportVersion))
	step(1, "이관을 거치지 않은 새 원장")                                             // 기준선을 깐 뒤 이관 전에 띄운 up
	step(0, fmt.Sprintf("올렸다: 스키마 %d판", store.SchemaVersion), "--db", dsn) // --db 로 준 원장은 재지 않는다

	if err := os.WriteFile(store.MovedMarker(lite), nil, 0o644); err != nil {
		t.Fatal(err)
	}
	step(0, "이미 맞다")
	step(1, "Postgres 로 옮겼다", "--db", lite) // SQLite 쪽은 표지를 보고 선다

	if err := os.Remove(store.MovedMarker(lite)); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(lite, lite+".aside"); err != nil {
		t.Fatal(err)
	}
	step(0, "이미 맞다") // SQLite 원장이 없다
	for _, out := range outs {
		if strings.Contains(out, dsn) || strings.Contains(out, u.Host) {
			t.Fatalf("출력에 접속 URL 조각이 실렸다:\n%s", out)
		}
	}
}

// fakeDumpOnPath 는 PATH 앞에 원장 dsn 의 이름을 머리에 실은 가짜 pg_dump 를 두고 덤프 자리를 낸다 - 판올림이 덤프에서 서지
// 않고 판까지 오르는지 재려는 것이다(덤프의 실행 경계는 store 의 시험이 잰다).
func fakeDumpOnPath(t *testing.T, dsn string) string {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("가짜 pg_dump 는 sh 스크립트다")
	}
	u, err := url.Parse(dsn)
	if err != nil {
		t.Fatal(err)
	}
	bin := t.TempDir()
	head := filepath.Join(bin, "head.dump")
	if err := os.WriteFile(head, []byte(storetest.FakeDump(strings.TrimPrefix(u.Path, "/"), 16)), 0o600); err != nil {
		t.Fatal(err)
	}
	script := "#!/bin/sh\nfor a in \"$@\"; do case \"$a\" in --file=*) out=\"${a#--file=}\";; esac; done\ncat '" + head + "' > \"$out\"\n"
	if err := os.WriteFile(filepath.Join(bin, "pg_dump"), []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	return t.TempDir()
}
