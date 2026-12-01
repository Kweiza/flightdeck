package store

import (
	"context"
	"testing"

	"github.com/kweiza/flightdeck/internal/store/storetest"
)

// 판 재기(ProbeMigration)는 Postgres 원장을 읽기만 해서 기동이 그것을 어떻게 다룰지를 낸다. 접속 URL 이 아닌 경로(SQLite
// 파일)를 거절하고 아무것도 만들지 않는 것은 moved_test.go 의 TestStoreRootNeverOpensASQLiteLedger 가 잰다.

// probePG 는 빈 시험 DB 에 sqls 를 초사용자로 차례로 돌리고 그 원장의 접속 URL 을 낸다(비면 빈 DB 그대로).
func probePG(t *testing.T, sqls ...string) string {
	t.Helper()
	dsn := storetest.NewBare(t, "")
	if len(sqls) > 0 {
		s := pgOpen(t, dsn)
		for _, q := range sqls {
			pgExec(t, s, q)
		}
	}
	return dsn
}

func TestProbeMigrationEmptyDBPlansApply(t *testing.T) {
	plan, err := ProbeMigration(context.Background(), probePG(t))
	if err != nil {
		t.Fatalf("probe 실패: %v", err)
	}
	if plan.Action != MigrateApply {
		t.Fatalf("빈 DB 인데 %q 다 — 사유 %q", plan.Action, plan.Reason)
	}
}

// ★ 이 갈래가 selfcheck 의 존재 이유다 — 강등하면 여기서 걸린다.
func TestProbeMigrationRejectsWhenDBIsAheadOfCode(t *testing.T) {
	dsn, s := pgMigrated(t)
	pgExec(t, s, `INSERT INTO schema_version VALUES (9999, '2026-01-01T00:00:00Z')`)
	plan, err := ProbeMigration(context.Background(), dsn)
	if err != nil {
		t.Fatalf("probe 실패: %v", err)
	}
	if plan.Action != MigrateReject {
		t.Fatalf("DB 가 코드보다 앞선데 %q 다 — 사유 %q", plan.Action, plan.Reason)
	}
}

func TestProbeMigrationRejectsForeignDB(t *testing.T) {
	plan, err := ProbeMigration(context.Background(), probePG(t, `CREATE TABLE somebody_elses (a text)`))
	if err != nil {
		t.Fatalf("probe 실패: %v", err)
	}
	if plan.Action != MigrateReject {
		t.Fatalf("남의 DB 인데 %q 다", plan.Action)
	}
}
