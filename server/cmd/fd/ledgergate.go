package main

import (
	"errors"
	"fmt"
	"io/fs"
	"os"

	"github.com/kweiza/flightdeck/internal/store"
	"github.com/kweiza/flightdeck/internal/store/pg"
)

// 원장 관문: 원장 인자를 받는 명령(serve · migrate · selfcheck · admin · export · import)이 원장을 열거나 만들기 **전에** 부르는 한 판정이다.
// 원장은 Postgres 다. SQLite 원장은 이관 원본으로 읽기만 한다(`fd migrate import-sqlite` · `verify`).
//
// ★ 자리: 디렉토리 만들기(ensureDBDir) · 판 재기(ProbeMigration) · 되돌리기(Rollback) · 「이미 맞다」 반환보다 앞이다. 그 넷은 SQLite
// 경로를 받으면 디렉토리를 만들거나 파일을 열고, 「이미 맞다」는 판 22 SQLite 원장에 성공을 낸다 - 관문이 뒤에 있으면 거절 전에 일이 난다.
// ★ 판정은 읽기(Lstat)뿐이다. 자동으로 옮기지 않는다.
//
// 갈래:
//   - Postgres 원장을 --db 없이(FD_DB · 기본) 고른 기동은 이 환경의 SQLite 원장 자리에 이관 표지 없는 원장이 남았으면 선다
//     (store.UnmovedSQLiteRefusal). `fd migrate --to 22` 로 빈 Postgres 원장만 깐 뒤 `fd serve` 를 바로 띄워도 같다 - 두 원장에 따로
//     쓰이는 길이다. --db 로 준 원장은 이 환경의 원장인지 모르므로 재지 않는다.
//   - SQLite 원장(postgres:// 가 아닌 인자)은 열지도 만들지도 않는다(sqliteLedgerRefusal). 예외 하나: `fd migrate --db <있는 SQLite 파일>`
//     로 그 파일을 이관 판까지 올리는 것(ledgerRaiseCopy) - 마지막 SQLite 판(태그 sqlite-last)의 fd 가 판 22 보다 낮은 원장 사본을
//     이관 전에 올리는 일이다(README 「업그레이드: SQLite 원장을 Postgres 로」).

// ledgerUse 는 관문을 부르는 명령이 원장으로 무엇을 하는가다.
type ledgerUse int

const (
	// ledgerOpen 은 원장을 열어 읽거나 쓴다(serve · selfcheck · admin · export · import · migrate 의 판올림 · 되돌리기).
	ledgerOpen ledgerUse = iota
	// ledgerRaiseCopy 는 `fd migrate --db <파일>` 이다(--rollback 아님). SQLite 파일이면 이관 원본 사본을 이관 판까지 올리는 일만 받는다.
	ledgerRaiseCopy
)

// ledgerGate 는 원장 path(resolveDBPath 의 결과)를 열기 전의 판정이다. explicit 은 --db 로 줬는가, to 는 `fd migrate --to`(그 밖은 0)다.
// 받으면 nil 이다.
func ledgerGate(env func(string) (string, bool), path string, explicit bool, to int, use ledgerUse) error {
	if store.ParseTarget(path).Postgres() {
		if explicit {
			return nil
		}
		return store.UnmovedSQLiteRefusal(sqliteLedgerPath(env), to)
	}
	exists, moved, err := statSQLiteLedger(path)
	if err != nil {
		return err
	}
	if use == ledgerRaiseCopy && explicit && exists && !moved && (to == 0 || to == pg.ImportVersion) {
		return nil
	}
	return sqliteLedgerRefusal(clip(path, 200), exists, moved)
}

// statSQLiteLedger 는 SQLite 원장 path 와 그 이관 표지가 있는가다. 재지 못한 것(없음 말고 - 권한 · 입출력)은 오류다 - 옮겼는지 모르는
// 채로 어느 쪽으로도 넘기지 않는다.
func statSQLiteLedger(path string) (exists, moved bool, err error) {
	for _, c := range []struct {
		at  string
		out *bool
	}{{path, &exists}, {store.MovedMarker(path), &moved}} {
		_, lerr := os.Lstat(c.at)
		switch {
		case lerr == nil:
			*c.out = true
		case !errors.Is(lerr, fs.ErrNotExist):
			return false, false, fmt.Errorf("SQLite 원장 자리 %s 를 재지 못했다 - 열지도 새로 만들지도 않는다: %w", clip(c.at, 200), lerr)
		}
	}
	return exists, moved, nil
}

// sqliteLedgerRefusal 은 SQLite 원장 shown(표시값)을 열지 않는 사유다. 순수 함수다. 갈래는 그 자리의 사실 둘(원장 · 이관 표지가 있는가)로만
// 가른다.
func sqliteLedgerRefusal(shown string, exists, moved bool) error {
	switch {
	case moved:
		return fmt.Errorf("SQLite 원장 %s 은 Postgres 로 옮겼다(이관 표지 %s) - 이 판은 SQLite 원장을 열지도 새로 만들지도 않는다. "+
			"FD_DB(또는 --db)에 옮겨 간 Postgres 원장의 접속 URL 을 준다(README 「Postgres 로 띄우기」)", shown, store.MovedMarker(shown))
	case exists:
		return fmt.Errorf("SQLite 원장 %s 은 이 판부터 열지 않는다 - 원장은 Postgres 다. 서버를 내린 채 원장의 일관 사본을 떠 "+
			"`fd migrate import-sqlite --from <사본>` 으로 Postgres 로 옮긴다(README 「업그레이드: SQLite 원장을 Postgres 로」). "+
			"이 원장은 건드리지 않았다", shown)
	}
	return fmt.Errorf("원장 %s 은 Postgres 접속 URL 이 아니다 - 이 판은 SQLite 원장을 열지도 새로 만들지도 않는다. FD_DB(또는 --db)에 "+
		"postgres:// 접속 URL 을 준다(README 「Postgres 로 띄우기」)", shown)
}
