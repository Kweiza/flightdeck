package main

import (
	"context"
	"database/sql"
	"testing"

	"github.com/kweiza/flightdeck/internal/store"
	"github.com/kweiza/flightdeck/internal/store/storetest"
)

// TestImportApplyPassesALockedLedger 는 증분 047 이 행위자 칸 여섯을 NOT NULL 로 잠근 원장(판 46 에 계정 단계 표지와 소유자를 두고
// 46→47 로 실제로 올린 것)에서 `fd import --apply` 가 23502 로 되감기지 않고 들어가며, 가져온 기기 · 세션 · 항목 · 판단이 모두
// 소유자 계정에 귀속되는지 잰다. 표마다 행이 있는지(없는 행과 NULL 인 행을 가른다)와 소유자 아닌 칸 수를 함께 본다.
func TestImportApplyPassesALockedLedger(t *testing.T) {
	h := newHarness(t)
	code, docs := fixtureArgs()
	ctx := context.Background()
	dsn := storetest.NewBare(t, "")
	if err := store.MigrateTo(ctx, dsn, 46, quietLogger()); err != nil {
		t.Fatal(err)
	}
	db, err := sql.Open("pgx", dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	const at = "'2026-03-01T00:00:00.000000Z'"
	for _, q := range []string{
		`INSERT INTO account(id, login, display_name, role, created_at) VALUES ('owner', 'owner', 'owner', 'admin', ` + at + `)`,
		`INSERT INTO event(at, kind, payload) VALUES (` + at + `, 'server.auth_mode', '{"mode":"accounts"}')`,
	} {
		if _, err := db.ExecContext(ctx, q); err != nil {
			t.Fatalf("판 46 행 심기(%s): %v", q, err)
		}
	}
	if err := store.MigrateWith(ctx, dsn, store.MigrateOptions{BackupDir: fakeDumpOnPath(t, dsn)}, quietLogger()); err != nil {
		t.Fatalf("46→47: %v", err)
	}
	var nn bool
	if err := db.QueryRowContext(ctx, `SELECT attnotnull FROM pg_attribute
		WHERE attrelid = to_regclass('machine') AND attname = 'account_id'`).Scan(&nn); err != nil || !nn {
		t.Fatalf("전제가 깨졌다 - 47 로 오른 원장의 machine.account_id 가 안 잠겼다(%v, %v)", nn, err)
	}

	rc, out := h.run("", "import", "--from-code", code, "--from-docs", docs,
		"--project", h.project, "--db", dsn, "--apply")
	if rc != 0 {
		t.Fatalf("잠긴 원장에서 적용이 실패했다(rc=%d):\n%s", rc, out)
	}
	for _, c := range []struct{ table, column string }{
		{"machine", "account_id"}, {"session", "account_id"}, {"item", "created_by"}, {"judgment", "author"},
	} {
		var rows, other int
		if err := db.QueryRowContext(ctx, `SELECT count(*), count(*) FILTER (WHERE `+c.column+` IS DISTINCT FROM 'owner') FROM `+c.table).
			Scan(&rows, &other); err != nil {
			t.Fatal(err)
		}
		if rows == 0 || other != 0 {
			t.Errorf("%s.%s: 행 %d개 가운데 소유자 아닌 칸 %d개 - 가져온 행은 있고 모두 소유자여야 한다", c.table, c.column, rows, other)
		}
	}
}
