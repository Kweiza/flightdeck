package main

import (
	"github.com/kweiza/flightdeck/internal/store"
)

// 원장 관문: 원장 인자를 받는 명령(serve · migrate · selfcheck · admin · export · import)이 원장을 열기 **전에** 부르는 한 판정이다.
// 원장은 Postgres 다. SQLite 원장은 이관 원본으로 읽기만 한다(`fd migrate import-sqlite` · `verify`).
//
// ★ 자리: 판 재기(ProbeMigration) · 되돌리기(Rollback) · 「이미 맞다」 반환보다 앞이다. store 의 뿌리(OpenWithLogger · MigrateWith ·
// ProbeMigration · Rollback)도 SQLite 원장을 같은 거절(store.SQLiteLedgerRefusal)로 열기 전에 선다 - 관문은 그 거절을 명령이 일을
// 벌이기 전에(「이미 맞다」 출력 · 덤프 자리 재기) 당겨 낼 뿐이고, 원장 자리와 이관 표지를 재는 함수는 store 의 하나다.
// ★ 판정은 읽기(Lstat)뿐이다. 자동으로 옮기지 않는다.
//
// 갈래:
//   - Postgres 원장을 --db 없이(FD_DB · 기본) 고른 기동은 이 환경의 SQLite 원장 자리에 이관 표지 없는 원장이 남았으면 선다
//     (store.UnmovedSQLiteRefusal). `fd migrate --to 22` 로 빈 Postgres 원장만 깐 뒤 `fd serve` 를 바로 띄워도 같다 - 두 원장에 따로
//     쓰이는 길이다. --db 로 준 원장은 이 환경의 원장인지 모르므로 재지 않는다.
//   - SQLite 원장(postgres:// 가 아닌 인자)은 열지도 만들지도 않는다. 예외가 없다 - 이관 판보다 낮은 SQLite 사본은 마지막 SQLite
//     판(태그 sqlite-last)의 fd 로 올린다(README 「업그레이드: SQLite 원장을 Postgres 로」).

// ledgerGate 는 원장 path(resolveDBPath 의 결과)를 열기 전의 판정이다. explicit 은 --db 로 줬는가, to 는 `fd migrate --to`(그 밖은 0)다.
// 받으면 nil 이다.
func ledgerGate(env func(string) (string, bool), path string, explicit bool, to int) error {
	if !store.ParseTarget(path).Postgres() {
		return store.SQLiteLedgerRefusal(path)
	}
	if explicit {
		return nil
	}
	return store.UnmovedSQLiteRefusal(sqliteLedgerPath(env), to)
}
