package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/kweiza/flightdeck/internal/durable"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/kweiza/flightdeck/internal/shellq"
	"github.com/kweiza/flightdeck/internal/store/pg"
)

// 이관 표지: SQLite 원장 옆의 <원장>.moved-to-postgres 는 「이 원장은 Postgres 로 옮겼다」는 뜻이다. 이관(ImportSQLite)이
// 커밋한 뒤 원본 옆에 남긴다. 이 판은 SQLite 원장을 열지 않는다 - 표지는 처방을 가르고, 한 원장이 두 갈래로 쓰이는 길(갈린
// 원장)을 막는다:
//
//   - SQLite 원장 인자(postgres:// 가 아닌 원장)는 표지가 있든 없든 열지도 새로 만들지도 않는다(SQLiteLedgerRefusal). 표지는
//     「옮겼다(옮겨 간 원장의 URL 을 줘라)」와 「아직 안 옮겼다(이관하라)」를 가른다. 옛 SQLite 판도 같은 표지를 보고 그 원장을
//     열지 않는다.
//   - Postgres 원장을 --db 없이 고른 기동 · 판올림은 이 환경의 SQLite 원장 자리에 표지 없는 원장이 남아 있으면 거절한다
//     (UnmovedSQLiteRefusal). 이관 없이 띄운 Postgres 원장에 쓰기 시작하는 길이다 - 그 SQLite 원장이 옛 판으로 다시 열리면 두
//     원장에 따로 쓰인다.
//   - 이관은 표지가 이미 있는 원본을 다시 옮기지 않는다(reserveMovedMark).
//
// ★ 세 판정 다 표지가 **있는가**뿐이고, 원장 자리와 표지 자리를 재는 것은 sqliteLedgerAt 하나다. 내용(movedNote)은 사람을 위한
// 것이라 못 읽어도 표지다 - 손으로 `touch` 한 빈 파일도 표지다(이관이 커밋 뒤 표지를 못 남겼을 때의 처방).
// ★ 자리를 재지 못한 것(없음 말고 - 권한 · 입출력)은 거절이다. 옮겼는지 모르는 채로 어느 쪽 원장도 열지 않는다.
// ★ 표지를 넘는 플래그는 두지 않는다 - 관문을 넘는 길이 코드에 하나 더 있으면 그 길은 절차의 대조를 건너뛴다.
// ★ 읽기만 하는 길(이관 원본 · `fd migrate verify` 의 원본)은 표지를 보지 않는다. 옮긴 뒤의 맞대기가 바로 그 원장을 읽는다.

// movedSuffix 는 표지 이름의 꼬리다.
const movedSuffix = ".moved-to-postgres"

// MovedMarker 는 SQLite 원장 path 의 이관 표지 자리다. 순수 함수다.
func MovedMarker(path string) string { return path + movedSuffix }

// movedNote 는 표지 파일의 내용(JSON 한 덩이)이다. 판정에는 쓰지 않는다(머리말의 ★). 칸 이름은 옛 판이 읽는 그대로 둔다 - 옛
// 판의 되돌리기 창은 이관 기록이 없는 원장에서 옮긴 때(moved_at)와 원장 식별(ledger)을 여기서 읽었다.
type movedNote struct {
	Note    string `json:"note"`
	MovedAt string `json:"moved_at"`
	// Ledger 는 옮겨 간 Postgres 원장의 식별이다(ledgerIDSQL - 판올림 전 덤프 이름의 <원장>과 같은 값). 못 읽었으면 비었다.
	Ledger string `json:"ledger,omitempty"`
	Schema int    `json:"schema"`
	Rows   int    `json:"rows"`
	// Rewritten 은 이관이 바꾼 칸의 기록 파일이다(TransferReport.RewriteRecord). 바꾼 칸이 없었으면 비었다.
	Rewritten string `json:"rewritten,omitempty"`
	Undo      string `json:"undo"`
}

// movedMarkMode 는 표지 파일을 만들 때 주는 모드다(umask 가 거른다). 서버가 다른 uid 여도 읽는다.
const movedMarkMode fs.FileMode = 0o644

// sqliteLedgerAt 는 SQLite 원장 path 와 그 이관 표지가 있는가다. 표지 재기는 이 하나다(SQLiteLedgerRefusal · UnmovedSQLiteRefusal ·
// reserveMovedMark). 재지 못한 것(없음 말고 - 권한 · 입출력)은 오류다 - 부르는 쪽이 그것을 거절로 낸다.
func sqliteLedgerAt(path string) (exists, moved bool, err error) {
	for _, c := range []struct {
		at  string
		out *bool
	}{{path, &exists}, {MovedMarker(path), &moved}} {
		_, lerr := os.Lstat(c.at)
		switch {
		case lerr == nil:
			*c.out = true
		case !errors.Is(lerr, fs.ErrNotExist):
			// ★ 오류의 경로는 표시값으로만 싣는다 - PathError 의 문구는 받은 원문(키=값 접속 문자열일 수 있다)을 그대로 담는다.
			var pe *fs.PathError
			if errors.As(lerr, &pe) {
				lerr = pe.Err
			}
			return false, false, fmt.Errorf("SQLite 원장 자리 %s 를 재지 못했다 - Postgres 로 옮긴 원장인지 모른다: %w", clip(sqliteShown(c.at), 200), lerr)
		}
	}
	return exists, moved, nil
}

// SQLiteLedgerRefusal 은 SQLite 원장 path(postgres:// 가 아닌 원장 인자)를 열지 않는 사유다. 늘 오류다 - 이 판은 SQLite 원장을
// 열지도 새로 만들지도 않는다. 원장을 여는 store 의 문(OpenWithLogger · MigrateWith · ProbeMigration · Rollback)이 sql.Open 전에
// 이것으로 서고, cmd 의 원장 관문은 그 문보다 앞(디렉토리 · 잠금 · 설정을 만지기 전)에서 같은 이것을 부른다.
func SQLiteLedgerRefusal(path string) error {
	exists, moved, err := sqliteLedgerAt(path)
	if err != nil {
		return fmt.Errorf("%w - 열지도 새로 만들지도 않는다", err)
	}
	return sqliteLedgerRefusal(clip(sqliteShown(path), 200), clip(sqliteShown(MovedMarker(path)), 200), exists, moved)
}

// sqliteLedgerRefusal 은 SQLite 원장 shown(표시값, 표지 자리 mark)을 열지 않는 사유다. 순수 함수다. 갈래는 그 자리의 사실 둘(원장 ·
// 이관 표지가 있는가)로만 가른다.
func sqliteLedgerRefusal(shown, mark string, exists, moved bool) error {
	switch {
	case moved:
		return fmt.Errorf("SQLite 원장 %s 은 Postgres 로 옮겼다(이관 표지 %s) - 이 판은 SQLite 원장을 열지도 새로 만들지도 않는다. "+
			"FD_DB(또는 --db)에 옮겨 간 Postgres 원장의 접속 URL 을 준다(README 「Postgres 로 띄우기」)", shown, mark)
	case exists:
		return fmt.Errorf("SQLite 원장 %s 은 이 판부터 열지 않는다 - 원장은 Postgres 다. 서버를 내린 채 원장의 일관 사본을 떠 "+
			"`fd migrate import-sqlite --from <사본>` 으로 Postgres 로 옮긴다(README 「업그레이드: SQLite 원장을 Postgres 로」). "+
			"사본이 판 %d 보다 옛 판이면 마지막 SQLite 판(태그 sqlite-last)의 fd 로 사본만 먼저 올린다. 이 원장은 건드리지 않았다",
			shown, pg.ImportVersion)
	}
	return fmt.Errorf("원장 %s 은 Postgres 접속 URL 이 아니다 - 이 판은 SQLite 원장을 열지도 새로 만들지도 않는다. FD_DB(또는 --db)에 "+
		"postgres:// 접속 URL 을 준다(README 「Postgres 로 띄우기」)", shown)
}

// 이관 기록: 이관(ImportSQLite)은 커밋하는 트랜잭션 안에서 옮겨 간 Postgres 원장의 판 표(schema_version)에 옮긴 때를 주석으로
// 단다(MovedRecordSQL). 언제 옮긴 원장인지의 정본이다 - 표지 파일은 이 환경의 SQLite 원장 자리 옆에 있어 그 원장과 묶이지 않는다.
// 이관 커밋의 증거이기도 하다 - 빈 대상 판정(occupied)이 읽어(movedRecorded), 행 없는 사본을 옮긴 원장도 빈 원장으로 내지 않는다.
//
// ★ 표 · 칸이 아니라 판 표의 주석인 까닭: 판 규칙을 안 건드린다. 판 기록(판 · 적용 시각 행)은 MAX(version) · 사본 대조 · 내림이 읽는
// 정의라 이관 행을 섞으면 그 셋이 다 그 행을 알아야 하고, 새 표 · 칸은 판을 올린다. 주석은 판과 무관하게 기준선 위 어느 판에나
// 달리고, 트랜잭션에 묶여 되감기면(예행 · 실패한 이관) 함께 사라지며, 덤프(pg_dump -Fc)와 복원이 그대로 옮긴다. 다는 것은 표의
// 주인(소유 역할 - 이관이 바꿔 탄다)뿐이라 앱 역할은 못 고친다.

// movedRecordPrefix 는 이관 기록(판 표의 주석)의 머리다. 그 뒤가 옮긴 때(RFC3339, UTC)다. 머리가 다른 주석은 이관 기록이 아니다.
const movedRecordPrefix = "flightdeck moved-from-sqlite "

// MovedRecordSQL 은 옮긴 때 at 의 이관 기록을 Postgres 원장에 다는 문장이다. 순수 함수다. 이관이 커밋 직전 그 트랜잭션에서 돈다.
func MovedRecordSQL(at time.Time) string {
	return `COMMENT ON TABLE schema_version IS '` + movedRecordPrefix + at.UTC().Format(time.RFC3339) + `'`
}

// movedRecorded 는 Postgres 원장에 이관 기록(MovedRecordSQL 이 단 판 표의 주석)이 있는가다. 판 표가 없으면 없다. 읽기뿐이다.
func movedRecorded(ctx context.Context, q Reader) (bool, error) {
	var note sql.NullString
	if err := q.QueryRowContext(ctx, `SELECT obj_description(to_regclass('schema_version'), 'pg_class')`).Scan(&note); err != nil {
		return false, fmt.Errorf("대상의 이관 기록을 재지 못했다: %w", err)
	}
	return note.Valid && strings.HasPrefix(note.String, movedRecordPrefix), nil
}

// UnmovedSQLiteRefusal 은 Postgres 원장을 판올림(fd migrate)하려는데 이 환경의 SQLite 원장 자리 sqlite 에 표지 없는 원장이
// 남아 있어 거절하는 사유다. 받으면 nil 이다. to 는 판올림의 목표 판(--to, 0 이면 최신)이다.
//
// ★ 판(빈 클러스터의 기준선 · 그 위 증분)과 상관없이 잰다. 이관 없이 띄운 compose 가 빈 클러스터에 기준선을
// 까는 날이 본체지만, 기준선을 깐 뒤 이관 전에 띄운 `up` 도, 사본을 옮겨(--from 사본) 원본에 표지가 없는 것도 같은 갈림이다 -
// 그 SQLite 원장이 다시 열리면 두 원장에 따로 쓰인다.
// ★ 이관 판까지만 까는 단계(--to pg.ImportVersion - 기준선과 그 위 증분)는 받는다. 이관이 그 위에서만 돌고(README 「업그레이드: SQLite 원장을 Postgres
// 로」), 그 단계는 서버를 띄우지 않는다.
func UnmovedSQLiteRefusal(sqlite string, to int) error {
	if to == pg.ImportVersion {
		return nil
	}
	exists, moved, err := sqliteLedgerAt(sqlite)
	switch {
	case err != nil:
		return fmt.Errorf("%w - 이관을 거치지 않은 원장이 남았는지 모르므로 Postgres 원장을 올리지 않는다", err)
	case !exists || moved:
		return nil
	}
	mark := MovedMarker(sqlite)
	return fmt.Errorf("SQLite 원장 %s 이 이관 표지(%s) 없이 남아 있다 - 이관을 거치지 않은 새 원장이다. 이대로 Postgres 원장을 "+
		"올려 띄우면 두 원장에 따로 쓰이므로 올리지 않는다. SQLite 원장을 들고 옮기려면 README 「업그레이드: SQLite 원장을 "+
		"Postgres 로」를 따른다(이관 판까지만 까는 `fd migrate --to %d` 는 받는다). 그 원장을 버리고 Postgres 로 새로 시작하려면 그 "+
		"파일을 원장 자리 밖으로 옮긴다. 이미 옮겼는데 표지만 없으면(사본을 옮겼거나 이관이 표지를 못 남겼다) "+
		"`fd migrate verify --from %s` 로 맞는지 본 뒤 표지를 남긴다(touch). 두 원장에 이미 따로 쓰였으면 두 서버를 다 내리고 "+
		"두 원장을 지우지 말고 맞대 본다",
		clip(sqliteShown(sqlite), 200), clip(sqliteShown(mark), 200), pg.ImportVersion, clip(sqliteShown(sqlite), 200))
}

// movedMark 는 이관이 원본 옆에 표지를 남기려고 미리 잡은 자리다(reserveMovedMark).
type movedMark struct {
	path string // 표지 자리
	tmp  string // 같은 디렉토리의 임시 파일 - publish 가 내용을 쓰고 표지 이름으로 바꾼다
}

// reserveMovedMark 는 SQLite 원본 from 옆에 표지를 남길 수 있는지 커밋 **전에** 재고 그 자리를 잡는다. 표지가 이미 있으면
// (옮긴 원본이다) 거절하고, 원본 디렉토리에 임시 파일을 못 만들면 거절한다 - 옮긴 뒤 표지를 못 남기면 그 원장에 SQLite 쪽 관문이
// 서지 않는다. 예행도 잰다(본 실행이 받을 거절을 예행이 먼저 받는다). 잡은 자리는 release 로 놓는다.
func reserveMovedMark(from string) (*movedMark, error) {
	_, moved, err := sqliteLedgerAt(from)
	switch {
	case err != nil:
		return nil, fmt.Errorf("%w - 다시 옮기지 않는다", err)
	case moved:
		return nil, fmt.Errorf("SQLite 원장 %s 은 이미 Postgres 로 옮겼다(이관 표지 %s) - 다시 옮기지 않는다. 옮긴 원장과 맞대려면 "+
			"`fd migrate verify --from %s` 를 돈다", clip(from, 200), clip(MovedMarker(from), 200), clip(from, 200))
	}
	f, err := createExclusive(filepath.Dir(from), "."+filepath.Base(from)+movedSuffix+"-", movedMarkMode)
	if err != nil {
		return nil, fmt.Errorf("원본 디렉토리에 이관 표지를 남길 수 없다(%s 에 쓸 수 있어야 한다) - 옮긴 뒤 표지가 없으면 SQLite "+
			"판이 옛 원장을 다시 열 수 있으므로 옮기지 않는다: %w", clip(filepath.Dir(from), 200), err)
	}
	m := &movedMark{path: MovedMarker(from), tmp: f.Name()}
	if err := f.Close(); err != nil {
		m.release(slog.Default())
		return nil, fmt.Errorf("이관 표지의 임시 파일을 닫지 못했다 - 옮기지 않는다: %w", err)
	}
	return m, nil
}

// publish 는 커밋한 이관의 표지를 남긴다: 잡아 둔 임시 파일에 note 를 쓰고 굳힌 뒤 표지 이름으로 바꾸고 디렉토리를 굳힌다
// (durable.SyncDir). 디렉토리를 굳히기 전에는 전원이 나가면 이름이 사라질 수 있다.
func (m *movedMark) publish(note movedNote) error {
	raw, err := json.MarshalIndent(note, "", "  ")
	if err != nil {
		return err
	}
	f, err := os.OpenFile(m.tmp, os.O_WRONLY|os.O_TRUNC, 0)
	if err != nil {
		return err
	}
	_, err = f.Write(append(raw, '\n'))
	if err == nil {
		err = f.Sync()
	}
	if cerr := f.Close(); cerr != nil && err == nil {
		err = cerr
	}
	if err != nil {
		return err
	}
	if err := os.Rename(m.tmp, m.path); err != nil {
		return err
	}
	return durable.SyncDir(filepath.Dir(m.path))
}

// release 는 잡아 둔 임시 파일을 지운다. 표지 이름으로 바꾼 뒤면 지울 것이 없다.
func (m *movedMark) release(log *slog.Logger) {
	if err := os.Remove(m.tmp); err != nil && !errors.Is(err, fs.ErrNotExist) {
		log.Warn("이관 표지의 임시 파일을 지우지 못했다", "path", m.tmp, "error", err.Error())
	}
}

// leaveMovedMark 는 이 Postgres 원장으로 rows 행을 옮겨 at 에 커밋한 이관의 표지를 mark 자리에 남긴다. at 은 그 이관이 원장에
// 남긴 기록(MovedRecordSQL)과 같은 때다. record 는 바꾼 칸의 기록 파일이다(없으면 빈 값).
//
// ★ 커밋한 뒤에만 부른다. 못 남기면 실패로 내되 커밋은 이미 됐다고 말하고 손으로 남기는 길(touch)을 같이 낸다 - 그대로 두면
// SQLite 쪽 관문이 이 원장에 안 서고, Postgres 판올림은 표지 없는 원장을 보고 선다(UnmovedSQLiteRefusal).
func (s *Store) leaveMovedMark(ctx context.Context, mark *movedMark, at time.Time, rows int, record string) error {
	if err := mark.publish(s.movedNoteFor(ctx, at, rows, record)); err != nil {
		return fmt.Errorf("옮겼다(%d 행, 커밋했다) - 그런데 원본 옆에 이관 표지를 남기지 못했다: %w. 서버를 띄우기 전에 손으로 "+
			"남긴다: touch %s", rows, err, shellq.Quote(mark.path))
	}
	return nil
}

// movedNoteFor 는 Postgres 원장 s 로 rows 행을 at 에 옮긴 이관의 표지 내용이다(record 는 바꾼 칸의 기록 파일). 원장 식별은 못 읽으면
// 비운다 - 커밋은 이미 끝났고 표지는 내용 없이도 표지다(머리말의 ★). 취소된 ctx 여도 표지는 남겨야 하므로 식별 읽기만 ctx 를 탄다.
func (s *Store) movedNoteFor(ctx context.Context, at time.Time, rows int, record string) movedNote {
	n := movedNote{
		Note: "이 SQLite 원장은 Postgres 원장으로 옮겼다. 이 파일이 있는 동안 SQLite 판(fd migrate · fd serve)은 이 원장을 " +
			"열지도 새로 만들지도 않는다.",
		MovedAt:   at.UTC().Format(time.RFC3339),
		Schema:    pg.ImportVersion,
		Rows:      rows,
		Rewritten: record,
		Undo: "되돌리기는 Postgres 안에서 한다 - 판올림 전 덤프로 덮는 fd migrate --rollback, 또는 매일 덤프(README " +
			"「Postgres 원장의 매일 덤프」). 이 SQLite 원장으로 돌아가면 옮긴 뒤의 쓰기를 잃는다.",
	}
	if err := s.ReadTx(ctx, func(q Reader) error {
		led, err := readLedgerFacts(ctx, q)
		n.Ledger = led.ID
		return err
	}); err != nil {
		n.Ledger = ""
	}
	return n
}
