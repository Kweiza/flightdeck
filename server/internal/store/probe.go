package store

import (
	"context"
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
	t := ParseTarget(path)
	if !t.Postgres() {
		return MigrationPlan{}, SQLiteLedgerRefusal(path)
	}
	s, err := openPG(t, slog.New(slog.DiscardHandler), lockTimeout)
	if err != nil {
		return MigrationPlan{}, err
	}
	defer s.Close()
	return planOpen(ctx, s.db)
}
