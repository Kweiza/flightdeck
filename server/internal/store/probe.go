package store

import (
	"context"
	"fmt"
	"log/slog"
)

// ProbeMigration 은 Postgres 원장을 **읽기만 해서** 이 바이너리가 그것을 어떻게 다룰지를 낸다.
//
// ★ store.Open 과 다른 점이 전부다: **적용하지 않는다.** 검증 도중 증분이 붙어 버리면,
// 그 뒤 재기동이 실패했을 때 옛 프로세스가 새 스키마 위에서 돌게 된다 —
// 조용히 망가지는 경로이고, 그때는 되돌릴 자리도 없다.
//
// ★ 기동(OpenWithLogger)과 같은 판 재기(planOpen)를 쓰므로 판과 DB 로케일을 함께 보고, 로케일 거절은 MigrateReject 로 낸다 -
// fd selfcheck 가 그것으로 감시기의 재기동을 막는다. 쓰지 않는다(카탈로그 · schema_version · pg_database 를 읽고 show_trgm 을
// 부를 뿐이다). 붙었다는 기동 로그 한 줄은 버린다 - 이 재기는 서버를 띄우는 것이 아니다.
// ★ 접속 URL 이 아니면(SQLite 파일) 붙기 전에 선다(SQLiteLedgerRefusal) - 이 판은 SQLite 원장을 열지 않는다.
func ProbeMigration(ctx context.Context, path string) (MigrationPlan, error) {
	s, err := probeOpen(path)
	if err != nil {
		return MigrationPlan{}, err
	}
	defer s.Close()
	return planOpen(ctx, s.db)
}

// ProbeUpgrade 는 「up 의 migrate 가 이 원장을 이 판까지 올리는가」를 **읽기만 해서** 잰다: 판 재기가 판올림(upgrade)이면 실제
// migrate 가 원장을 바꾸기 전에 거는 판정(upgradePreflight - 증분 경로 · 로케일 · 인덱스 키 상한)을 같은 함수로 돌려, 거절이면 그
// 사유를 낸다. 판올림이 아니면(none · apply · reject) 거절이다 - 이 재기는 판올림 대기만 받는다(fd selfcheck --migrate-first).
//
// ★ 잠금을 잡지 않는다. 갱신 사슬은 옛 서버가 도는 동안 이것을 부른다 - migrate 의 업무 잠금을 기다리면 옛 서버의 쓰기와
// 엇갈린다. 실제 migrate 는 잠금 안에서 같은 판정을 다시 건다(migrateTo) - 이 재기는 내리기 전의 앞 거름이다.
func ProbeUpgrade(ctx context.Context, path string) error {
	s, err := probeOpen(path)
	if err != nil {
		return err
	}
	defer s.Close()
	hasTable, dbVersion, objects, err := readMigrationState(ctx, s.db)
	if err != nil {
		return err
	}
	plan := PlanMigration(hasTable, dbVersion, objects, SchemaVersion)
	if plan.Action != MigrateUpgrade {
		return fmt.Errorf("판올림 대기가 아니다(%s - %s)", plan.Action, plan.Reason)
	}
	_, err = upgradePreflight(ctx, s.db, plan, dbVersion, SchemaVersion, pgMigrations)
	return err
}

// ProbeEmptyTarget 은 이관 대상을 까는 판올림(`fd migrate --to N --require-empty`)의 빈 대상 판정(requireEmptyTarget - 같은 함수)을
// **읽기만 해서** 잰다: 판 · 스키마를 바꾸지 않고 잠금도 잡지 않는다. nil 이면 빈 원장이다(객체 없는 빈 DB 이거나, 판이 target
// 이하이고 원장 행 · 번호를 낸 순번 · 이관 기록이 없다 - 실행기와 같은 판 재기 값 · 같은 기준). 업그레이드가 켜기 전에 섰을 때 앞
// 실행이 Postgres 원장에 커밋했는지를 사본 없이 잰다 - 표지 · 그 실행의 마지막 출력으로는 모른다(이관은 커밋한 **뒤에** 표지를
// 쓴다). 커밋의 증거는 이관이 커밋하는 트랜잭션에서 남긴 이관 기록이다(행 없는 사본도 남긴다).
func ProbeEmptyTarget(ctx context.Context, path string, target int) error {
	s, err := probeOpen(path)
	if err != nil {
		return err
	}
	defer s.Close()
	hasTable, dbVersion, objects, err := readMigrationState(ctx, s.db)
	if err != nil {
		return err
	}
	return requireEmptyTarget(ctx, s.db, hasTable, dbVersion, objects, target)
}

// probeOpen 은 읽기 재기가 붙는 원장이다. 접속 URL 이 아니면(SQLite 파일) 붙기 전에 선다. 붙었다는 기동 로그 한 줄은 버린다.
func probeOpen(path string) (*Store, error) {
	t := ParseTarget(path)
	if !t.Postgres() {
		return nil, SQLiteLedgerRefusal(path)
	}
	return openPG(t, slog.New(slog.DiscardHandler), lockTimeout)
}
