package store

import (
	"context"
	"testing"

	"github.com/kweiza/flightdeck/internal/store/storetest"
)

// ledgerAtVersion 은 빈 Postgres 원장을 판 v 까지 올려 낸다: 원장 접속 URL 과 그 원장을 연 Store. 증분 하나의 앞뒤를 재는 시험이
// 그 판에서 행을 심고 raiseLedger 로 올린다.
func ledgerAtVersion(t *testing.T, v int) (string, *Store) {
	t.Helper()
	path := storetest.NewBare(t, "")
	if err := MigrateTo(context.Background(), path, v, quietLog()); err != nil {
		t.Fatalf("빈 Postgres 원장을 판 %d 로: %v", v, err)
	}
	return path, pgOpen(t, path)
}

// raiseLedger 는 Postgres 원장 path 를 판 target 까지 올린다. 판올림 전 백업은 막는다 - 이 시험들의 몫이 아니고, Postgres 의
// 덤프는 pg_dump 를 부른다. edit 가 nil 이 아니면 증분 목록을 바꿔 넣는다(증분 하나를 망가뜨려 보는 시험).
func raiseLedger(t *testing.T, path string, target int, edit func([]Migration) []Migration) error {
	t.Helper()
	m, run := pgMigrator(t, path, MigrateOptions{Target: target, BackupDir: t.TempDir()})
	run.backup = func(context.Context, *migrateSession, int) (string, error) { return "시험 덤프", nil }
	if edit != nil {
		run.steps = edit(run.steps)
	}
	return m.migrateTo(context.Background(), run)
}
