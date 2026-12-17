package store

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"fmt"
	"io"
	"iter"
	"log/slog"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
	"unicode"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/stdlib"

	"github.com/kweiza/flightdeck/internal/store/pg"
)

// ─────────────────────────────────────────────────────────────────────────────
// 저장 엔진
// ─────────────────────────────────────────────────────────────────────────────
//
// 엔진이 갈리는 자리는 이 파일(열기 · 트랜잭션 시작 · 자리표시 · 엔진마다 다른 질의 조각)과 constraint.go(오류 번역)
// 둘뿐이다. 질의를 쓰는 자리(item.go 등)는 엔진을 모른다 - `?` 자리표시로 쓰고 conn · txConn 을 지난다. 스키마가
// 날 *sql.DB · *sql.Tx 는 이 파일 밖으로 안 나간다. 예외는 DB() 하나이고 시험만 쓴다. engine_test.go 가 store 안의 경계를,
// 그리고 store 밖 소스가 database/sql 을 안 쓰는 것을 소스로 잠근다.
//
// ★ 원장은 Postgres 다. engineSQLite 는 「이관 · 대조의 읽기 전용 원본」 뜻으로만 남는다(openSQLiteReader) - 그 위로는
// 읽기 트랜잭션만 연다.

type engine int

const (
	engineSQLite engine = iota
	enginePG
)

func (e engine) String() string {
	if e == enginePG {
		return "postgres"
	}
	return "sqlite"
}

// Target 은 원장 열기 인자 하나를 가른 것이다. ParseTarget 만 만든다.
//
// ★ 원칙은 하나다: **열기 인자의 원문은 열기 경계(OpenWithLogger · openPG)에서만 쓴다.** 밖으로 나가는 문자열
// (로그 · 오류 본문 · 명령 출력 · 자식 argv)에는 Shown 만 싣는다. Postgres 접속 URL 의 원문은 비밀번호를 품는다.
// 분류와 표시를 정하는 곳은 이 타입 하나다 - cmd(serve · migrate · selfcheck · export) · service(doctor)가 따로
// 가르거나 가리지 않는다. 자리마다 따로 가리면 한 자리가 빠지는 순간 샌다.
type Target struct {
	eng engine
	// open 은 열기 경계만 읽는다. Postgres 면 앞뒤 공백을 빼고 스킴을 소문자로 맞춘 값, SQLite 면 받은 값 그대로다.
	open string
}

// ParseTarget 은 열기 인자를 가른다. 순수 함수다.
//
// postgres:// · postgresql:// 로 시작하면(스킴의 대소문자는 안 가린다) Postgres 접속 URL 이고, 아니면 SQLite 파일 경로다.
//
// ★ 분류는 앞뒤 공백을 뺀 값으로 한다. 공백이 앞에 붙은 접속 URL 을 SQLite 로 가르면 파일 API(os.Stat · MkdirAll ·
// sql.Open)에 닿아 「파일이 없다」 오류에 원문이 실린다. 부르는 쪽(cmd)도 이것으로 **정규화 전에** 가른다 -
// filepath.Clean 은 `//` 를 접어 `postgres:/…` 를 만들고, filepath.Dir · MkdirAll 은 비밀번호가 든 디렉토리를 만든다.
//
// ★ 그러나 SQLite 파일 경로는 **받은 값 그대로** 연다. 끝에 공백이 든 이름(`fd.db `)도 파일 이름이고, 다듬으면
// 두 파일이 다 있을 때 오류 없이 다른 원장을 연다.
func ParseTarget(raw string) Target {
	if t := strings.TrimSpace(raw); hasPGScheme(t) {
		return Target{eng: enginePG, open: pgURL(t)}
	}
	return Target{eng: engineSQLite, open: raw}
}

func hasPGScheme(s string) bool {
	l := strings.ToLower(s)
	return strings.HasPrefix(l, "postgres://") || strings.HasPrefix(l, "postgresql://")
}

// Postgres 는 접속 URL 인가다.
func (t Target) Postgres() bool { return t.eng == enginePG }

// pgShown 은 Postgres 원장의 표시값이다. 접속 문자열에서 아무것도 꺼내지 않은 고정 문자열이다.
//
// ★ 접속 URL 에서 좌표(사용자 · 호스트 · 포트 · DB 이름)를 골라 싣던 앞 판은 해석기 둘(net/url · pgx)을 맞대도
// 세 번 연달아 틈이 났다 - 인코딩 안 한 `/ ? @` 가 든 비밀번호는 두 해석기 모두에게, 또는 한쪽에게 포트 · DB 이름으로
// 읽혔다. 게다가 pgx 해석은 비밀번호 파일 · 인증서 파일을 실제로 읽어, 응답 없는 FIFO 앞에서 표시가 멈췄다.
// 그래서 표시 경로는 해석하지 않는다. 무엇에 붙었는지는 붙은 **뒤에** 서버가 말한 값으로 기동 로그에 남긴다(openPG).
const pgShown = "postgres"

// Shown 은 로그 · 오류 · 출력에 실을 꼴이다. 접속 URL 은 원문과 무관한 pgShown, 그 밖은 sqliteShown 이다.
func (t Target) Shown() string {
	if t.eng == enginePG {
		return pgShown
	}
	return sqliteShown(t.open)
}

// hiddenLedger 는 파일 경로로 보이지 않는 원장 인자의 표시값이다.
const hiddenLedger = "FD_DB(가려짐)"

// sqliteShown 은 postgres:// 가 아닌 원장 인자의 표시값이다. 순수 함수다. 절대 경로이고 비밀이 실릴 글자(`=` `@` `?` `&`, 스킴
// 구분 `://`, 제어 문자)가 없으면 그 경로 그대로, 아니면 hiddenLedger 다.
//
// ★ 이 판은 SQLite 원장을 열지 않으므로 이 값은 거절 문구 · 로그에만 실린다 - FD_DB 에 잘못 준 키=값 꼴 접속 문자열
// (`host=db password=…`)이나 다른 스킴의 URL(`mysql://user:pw@…`)이 그 자리에 원문으로 실리면 비밀번호가 로그로 나간다.
// 파일 경로의 공백은 이름이라 그대로 둔다.
func sqliteShown(raw string) string {
	// 글자 목록의 ? 는 끝에 둔다 - store 의 문자열 조각은 SQL 로 훑인다(TestStoreSQLHasNoJSONBQuestionOperators 가 「?&」를 jsonb
	// 연산자로 읽는다).
	if !filepath.IsAbs(raw) || strings.ContainsAny(raw, "=@&?") || strings.Contains(raw, "://") ||
		strings.ContainsFunc(raw, unicode.IsControl) {
		return hiddenLedger
	}
	return raw
}

// String 은 Shown 이다. %v · %s 로 찍혀도 원문이 안 나간다.
func (t Target) String() string { return t.Shown() }

// sqliteOnly 는 SQLite 파일만 다루는 길(이관 · 대조의 원본 --from)이 Postgres 접속 URL 을
// 받았을 때의 거절이다. nil 이면 파일 경로이고, 부르는 쪽은 받은 값을 그대로 파일 경로로 쓴다(ParseTarget 의 ★).
//
// ★ 그 길들은 인자를 파일 API(os.Stat · filepath.Glob · sql.Open("sqlite"))에 넘기고 오류에 원문을 싣는다.
// 접속 URL 이 거기 닿으면 엉뚱한 「파일이 없다」로 죽으면서 비밀번호를 오류에 남긴다. 들어오는 자리에서 가린
// 표시값으로 거절한다.
func sqliteOnly(target, what string) error {
	t := ParseTarget(target)
	if !t.Postgres() {
		return nil
	}
	return fmt.Errorf("%s 는 SQLite 파일만 다룬다(%s)", what, t.Shown())
}

// lockTimeout 은 잠금 하나를 기다리는 상한이다. 원장(Postgres)은 연결마다 lock_timeout 으로, 이관 원본을 읽는
// SQLite 연결은 busy_timeout pragma(busyTimeoutMS)로 같은 값을 건다.
// DeferredFlushBudget 의 아래쪽 부등식이 이 값이다.
const lockTimeout = 5 * time.Second

// LockTimeout 은 lockTimeout 을 패키지 밖에 보인다. 서버 밖에서 pg_dump 를 부르는 매일 덤프(deploy/db-backup.sh)가 같은
// 값을 --lock-wait-timeout 으로 쓰고, 시험이 둘을 맞댄다.
const LockTimeout = lockTimeout

// idleInTxTimeout 은 Postgres 가 트랜잭션 안에서 노는(문장과 문장 사이) 연결을 끊는 상한이다.
//
// ★ 샌 트랜잭션의 마지막 안전망이다. 전역 잠금은 트랜잭션 잠금이라 그 트랜잭션이 끝나야 풀린다 - 클로저가
// 어딘가에서 멈추거나 끝을 못 맺고 사라지면, 그동안 모든 쓰기가 lockTimeout 을 기다렸다가 55P03 으로 죽는다.
// 이 상한이 지나면 Postgres 가 그 연결을 끊어 잠금을 푼다.
//
// ★ 값은 lockTimeout 보다 넉넉해야 한다. 이 시계는 문장 사이의 Go 쪽 시간만 센다(잠금을 기다리는 문장 안은
// 노는 것이 아니다). 정상 클로저의 문장 사이는 판정 · 직렬화라 밀리초이고, 길어야 클로저 안의 바깥 호출 몇 초다.
// 너무 짧으면 정상 트랜잭션이 끊기고(그 연결은 FATAL 로 닫힌다), 너무 길면 샌 트랜잭션이 그만큼 모든 쓰기를
// 돌려보낸다. 쓰기 하나가 기다리는 상한(lockTimeout)의 여섯 배로 둔다 - 정상 공백보다 한 자리 크고, 샌 것은
// 30초 안에 풀린다.
const idleInTxTimeout = 6 * lockTimeout

// pgLimits 는 Postgres 연결마다 거는 상한이다(pgSessionParams). 운영은 lockTimeout · idleInTxTimeout 이고 시험이 줄인다.
// 연 Store 가 이것을 지니므로 같은 상한을 다른 도구에 넘기는 자리(pg_dump 의 --lock-wait-timeout)도 이 값 하나를 쓴다.
type pgLimits struct {
	lock     time.Duration // lock_timeout
	idleInTx time.Duration // idle_in_transaction_session_timeout
	// stmt 는 statement_timeout 이다. 0 이면 걸지 않는다(업무 원장 - 긴 덤프 · 이관 문장이 있다). 표시 원장(OpenDisplay)만 건다.
	stmt time.Duration
	// pool 은 연결 풀 상한이다. 0 이면 업무 기본값(pgPoolMax)이다. 표시 원장은 따로 작게 둔다(displayPoolMax).
	pool int
}

// pgPoolMax 는 업무 원장의 동시 연결 상한이다(openPGWith 의 ★).
const pgPoolMax = 8

// ─────────────────────────────────────────────────────────────────────────────
// 열기
// ─────────────────────────────────────────────────────────────────────────────

// openPG 는 Postgres 원장에 붙는다. 판 · 로케일은 재지 않는다(OpenWithLogger 가 planOpen 으로, 이전 실행기가 스스로 잰다).
//
// ★ 상한(pgSessionParams)을 트랜잭션마다 `SET LOCAL` 하지 않고 연결 시작 인자로 건다. SQLite 의 busy_timeout 이
// DSN 에 있던 것과 같은 자리이고, 쓰기 트랜잭션마다 왕복 하나를 던다. 걸렸는지는 되읽어 잰다
// (verifyPragmas 와 같은 까닭: 적었다는 것은 걸렸다의 근거가 못 된다 - 사이의 연결 중개기가 버릴 수 있다).
//
// ★ 여기가 접속 문자열 원문을 쓰는 유일한 자리다(Target 의 ★). 여기서 나가는 오류는 표시값과 종류 ·
// SQLSTATE 만 싣는다 - 해석 실패의 드라이버 문구는 원문을 품고(드라이버 스스로 「깨진 문자열에서는 가리기가
// 최선일 뿐」이라고 적어 둔 자리다), 접속 실패의 문구는 원문의 조각을 다시 싣는다(pgFault).
func openPG(t Target, log *slog.Logger, wait time.Duration) (*Store, error) {
	return openPGWith(t, log, pgLimits{lock: wait, idleInTx: idleInTxTimeout})
}

// openPGWith 는 openPG 이고 상한 둘을 다 받는다(시험이 유휴 트랜잭션 상한을 줄이는 자리).
func openPGWith(t Target, log *slog.Logger, lim pgLimits) (*Store, error) {
	if log == nil {
		log = slog.Default()
	}
	shown := t.Shown()
	cfg, err := pgx.ParseConfig(t.open)
	if err != nil {
		return nil, fmt.Errorf("Postgres 접속 문자열을 해석하지 못했다(%s) - 드라이버 문구는 원문을 품어 싣지 않는다. "+
			"postgres://<사용자>@<호스트>:<포트>/<DB> 꼴인지, 비밀번호의 / ? @ 를 퍼센트 인코딩했는지 확인하라", shown)
	}
	params := pgSessionParams(lim)
	for _, p := range params {
		cfg.RuntimeParams[p.name] = p.ms
	}
	db := stdlib.OpenDB(*cfg)
	// 동시 연결 상한. 쓰기는 전역 잠금에서 한 줄로 서므로 늘려도 처리량이 안 는다. 커밋 뒤 이벤트 흘리기가
	// 연결 하나를 더 쓰므로 둘보다 작으면 안 된다(SQLite 와 같은 값).
	pool := lim.pool
	if pool <= 0 {
		pool = pgPoolMax
	}
	db.SetMaxOpenConns(pool)
	db.SetMaxIdleConns(pool)
	ctx := context.Background()
	if err := db.PingContext(ctx); err != nil {
		db.Close()
		return nil, fmt.Errorf("Postgres 접속 실패(%s): %s - 드라이버 문구는 접속 문자열의 조각을 품어 싣지 않는다. "+
			"비밀번호에 / ? @ 가 있으면 퍼센트 인코딩했는지 확인하라", shown, pgFault(err))
	}
	s := &Store{db: &conn{raw: db, eng: enginePG}, path: shown, log: log, pgLim: lim}
	for _, p := range params {
		var got string
		if err := s.db.QueryRowContext(ctx, `SELECT setting FROM pg_settings WHERE name = ?`, p.name).Scan(&got); err != nil {
			db.Close()
			return nil, fmt.Errorf("%s 되읽기 실패(%s): %s", p.name, shown, pgFault(err))
		}
		if got != p.ms {
			db.Close()
			return nil, fmt.Errorf("연결 인자 %s 가 실제로 걸리지 않았다(%s): %sms(기대 %sms) "+
				"- 연결 중개기가 시작 인자를 버리는지 확인하라", p.name, shown, got, p.ms)
		}
	}
	logPGServer(ctx, s, log)
	return s, nil
}

// logPGServer 는 붙은 서버가 스스로 말한 포트 · 판을 기동 로그에 한 줄 남긴다. 포트는 서버 쪽에서 본 값이다
// (포트 넘기기 뒤라면 접속한 포트와 다르다).
//
// ★ 표시값(pgShown)이 접속 세부를 안 싣는 대신의 진단이다. 접속 문자열을 해석해 꺼내지 않고 **붙은 뒤에** 서버에게
// 묻는다. 못 읽어도 열기는 실패시키지 않는다(진단일 뿐이다). 그 오류도 pgFault 로만 싣는다.
//
// ★ 이름(DB · 사용자)은 서버에게 물어도 싣지 않는다. 붙었다는 것은 그 이름이 맞았다는 뜻일 뿐, 비밀번호 조각이
// 아니라는 뜻이 아니다 - `postgres://fd:12/hunter2@db/fd` 를 pgx 는 DB 이름 `hunter2@db/fd` 로 읽고, 그 이름의 DB 가
// 실제로 있으면 붙는다. 그러면 current_database() 가 그 조각을 그대로 돌려준다. 포트 · 판은 숫자 · 서버 문자열이라
// 접속 문자열에서 올 길이 없다.
func logPGServer(ctx context.Context, s *Store, log *slog.Logger) {
	var version string
	var port sql.NullInt64
	err := s.db.QueryRowContext(ctx,
		`SELECT inet_server_port(), current_setting('server_version')`).Scan(&port, &version)
	if err != nil {
		log.Warn("Postgres 원장에 붙었지만 서버 좌표를 읽지 못했다", "error", pgFault(err))
		return
	}
	where := "unix 소켓"
	if port.Valid {
		where = strconv.FormatInt(port.Int64, 10)
	}
	log.Info("Postgres 원장에 붙었다", "port", where, "server_version", version)
}

// pgFault 는 드라이버 오류를 종류와 SQLSTATE 만으로 옮긴다. 순수 함수다.
//
// ★ 드라이버 문구는 싣지 않는다. 접속 단계 오류(pgconn.ConnectError)는 본문에 `user=… database=…` 와 다이얼
// 주소를 넣고, 접속 단계의 서버 거절(PgError)도 DB · 사용자 이름을 인용한다. 경계가 모호한 접속 문자열에서는 그 자리에
// 비밀번호 조각이 들어간다 - `postgres://fd:12/hunter2@db/fd` 는 pgx 에게 호스트 fd · 포트 12 · DB 이름
// `hunter2@db/fd` 다. 표시값을 통째로 가려도 오류 본문이 그 조각을 다시 싣는다. 붙은 뒤의 네트워크 오류(net.OpError)는
// 원격 주소 · 포트를 싣는다.
//
// ★ 열기 뒤에도 같은 문구가 난다. 연결 풀은 끊긴 연결을 버리고 **처음 받은 접속 문자열로** 새로 맺으므로, 재접속
// 실패의 ConnectError 도 그 사용자 · DB 이름을 다시 싣는다. 그래서 열기 뒤의 드라이버 오류도 store 경계에서
// connFault 로 이것을 지난다.
func pgFault(err error) string {
	var ce *connError
	if errors.As(err, &ce) {
		return ce.fault // 이미 옮긴 것이다(감싸개를 지난 질의가 열기 경계 안에서 난 때)
	}
	var pe *pgconn.PgError
	if errors.As(err, &pe) {
		return "서버가 거절했다(SQLSTATE " + pe.Code + ")"
	}
	var dns *net.DNSError
	var op *net.OpError
	switch {
	case errors.Is(err, context.DeadlineExceeded), errors.Is(err, os.ErrDeadlineExceeded):
		return "시간 초과"
	case errors.Is(err, context.Canceled):
		return "취소(부른 쪽의 문맥이 끝났다)"
	case errors.Is(err, pgx.ErrTxCommitRollback):
		return "커밋이 롤백으로 끝났다(앞 문장의 오류로 버려진 트랜잭션이다)"
	case err.Error() == sqlClosedText:
		// database/sql 이 닫힌 핸들에서 스스로 내는 고정 문구다(드라이버 본문이 없다). 그 표지가 패키지 밖에 안 드러나 errors.Is
		// 로 못 견주므로 문구로 읽는다. 이것을 못 읽으면 종료 중에 받은 요청의 원인이 「분류하지 못한 드라이버 오류」로 로그에 남는다.
		return "원장 핸들이 이미 닫혔다(" + sqlClosedText + ")"
	case errors.Is(err, driver.ErrBadConn):
		// database/sql 은 풀에서 꺼낸 연결이 이미 끊겨 있으면 이것을 낸다(그 연결은 버린다). 트랜잭션 안이면 그 트랜잭션이
		// 묶인 연결이 죽은 것이다.
		return "연결이 끊겨 있었다(풀이 그 연결을 버렸다 - 다음 요청이 새로 붙는다)"
	case errors.Is(err, syscall.ECONNREFUSED):
		return "연결 거부(그 주소에서 듣는 서버가 없다)"
	case errors.As(err, &dns):
		return "호스트 이름을 풀지 못했다"
	case errors.As(err, &op):
		return "네트워크 오류(" + op.Op + ")"
	case errors.Is(err, io.EOF), errors.Is(err, io.ErrUnexpectedEOF):
		return "연결이 도중에 닫혔다(EOF)"
	}
	inner := err
	for u := errors.Unwrap(inner); u != nil; u = errors.Unwrap(inner) {
		inner = u
	}
	return fmt.Sprintf("분류하지 못한 드라이버 오류(%T)", inner)
}

// sqlClosedText 는 database/sql 이 닫힌 *sql.DB 에서 내는 오류의 문구다(그 표지 errDBClosed 는 내보내지 않는다).
const sqlClosedText = "sql: database is closed"

// connFault 는 Postgres 드라이버가 말하는 자리에서 받은 오류를 store 경계에서 옮긴다. SQLite 면 그대로 낸다.
//
// ★ 원칙은 통과 목록이다: **서버가 돌려준 SQLSTATE 오류(*pgconn.PgError)만 그대로 낸다.** 그 밖의 드라이버 ·
// 네트워크 오류는 전부 종류만 남긴 connError 로 바꾼다. 앞 판은 거꾸로 재접속 실패(ConnectError)만 골라 가렸고,
// 붙은 연결이 질의 도중 끊기면 net.OpError 의 원격 주소 · 포트가 rows.Err() 를 타고 API 오류 로그까지 갔다.
// 가릴 것을 고르는 목록은 드라이버가 새 꼴의 오류를 낼 때마다 한 자리씩 샌다. 통과시킬 것을 고르는 목록은 안 샌다.
//
// 그대로 내는 것은 둘이다.
//   - *pgconn.PgError. 단 접속 단계(ConnectError) 안의 것은 아니다 - 그 거절 문구(3D000 · 28P01 등)는 접속 문자열의
//     DB · 사용자 이름을 인용한다(pgFault 의 ★). 업무 오류(제약 · 잠금 SQLSTATE)는 JudgeError 가 이것을 읽는다.
//   - database/sql 이 스스로 낸 표지 **그 자체**(sqlMarks). 고정 문구라 드라이버 본문이 없고, 부르는 쪽이 견준다
//     (sql.ErrNoRows, 롤백의 sql.ErrTxDone). 감싼 것은 통과하지 않는다 - 감싼 쪽 문구는 드라이버가 썼다.
//
// ★ 바꾼 오류도 판정에 쓰는 표지(faultKinds)는 Unwrap 으로 남긴다. 표지 자체가 고정 문구라 본문을 다시 꺼낼 길이 없다.
//
// ★ 감싸개(conn · txConn · rowSet · row · begin · Ping)가 드라이버와 주고받는 자리마다 부른다. database/sql 의 값 변환
// 오류(Scan 이 dest 로 옮기다 난 것)는 드라이버 본문이 아니라 우리 쪽 결함이라 여기를 지나지 않는다(rowSet.Scan).
func (e engine) connFault(err error) error {
	if e != enginePG || err == nil || passesBoundary(err) {
		return err
	}
	c := &connError{fault: pgFault(err)}
	for _, k := range faultKinds {
		if errors.Is(err, k) {
			c.kind = k
			break
		}
	}
	return c
}

// sqlMarks 는 database/sql 이 스스로 내는 표지와 부른 쪽 문맥의 끝이다. 모두 고정 문구다.
var sqlMarks = []error{sql.ErrNoRows, sql.ErrTxDone, sql.ErrConnDone, context.Canceled, context.DeadlineExceeded}

// faultKinds 는 connError 가 Unwrap 으로 남기는 표지다. 부르는 쪽이 errors.Is 로 읽는다 - 문맥의 끝, 그리고 버려진
// 트랜잭션의 커밋(driverCodeOf 가 25P02 로 읽어 TxFault 로 낸다). 모두 고정 문구다.
var faultKinds = []error{context.Canceled, context.DeadlineExceeded, pgx.ErrTxCommitRollback}

// passesBoundary 는 connFault 가 그대로 내는 오류인가다(connFault 의 ★).
func passesBoundary(err error) bool {
	for _, m := range sqlMarks {
		if err == m {
			return true
		}
	}
	var ce *pgconn.ConnectError
	if errors.As(err, &ce) {
		return false
	}
	var pe *pgconn.PgError
	return errors.As(err, &pe)
}

// connError 는 store 경계에서 옮긴 Postgres 드라이버 오류다. 종류 · SQLSTATE(pgFault)와 판정 표지(kind)만 든다.
// 원래 오류는 품지 않는다 - 품으면 errors.As 로 그 본문을 다시 꺼내 싣는 자리가 생긴다.
type connError struct {
	fault string
	kind  error // faultKinds 의 하나, 없으면 nil
}

func (e *connError) Error() string {
	return "Postgres 와 주고받지 못했다(" + pgShown + "): " + e.fault
}

func (e *connError) Unwrap() error { return e.kind }

// Ping 은 원장에 지금 붙을 수 있는가다(service 의 Health).
//
// ★ Postgres 면 오류를 connFault 로 옮긴다. 풀이 끊긴 연결을 버리고 새로 맺다 난 실패는 처음 받은 접속 문자열의
// 사용자 · DB 이름을 다시 싣고(pgFault 의 ★), Health 는 그 본문을 로그 · DBError · 대시보드에 싣는다.
// SQLite 의 오류는 파일 경로를 싣고, 그것은 이미 표시값(Path)이다.
func (s *Store) Ping(ctx context.Context) error {
	return s.db.eng.connFault(s.db.raw.PingContext(ctx))
}

// pgParam 은 연결 시작 인자 하나다. ms 는 밀리초 정수 문자열이다(pg_settings 의 setting 이 같은 단위로 되읽힌다).
type pgParam struct{ name, ms string }

// pgSessionParams 는 연결마다 거는 상한들이다.
func pgSessionParams(lim pgLimits) []pgParam {
	ps := []pgParam{
		{"lock_timeout", millis(lim.lock)},
		{"idle_in_transaction_session_timeout", millis(lim.idleInTx)},
	}
	if lim.stmt > 0 {
		ps = append(ps, pgParam{"statement_timeout", millis(lim.stmt)})
	}
	return ps
}

// millis 는 시간 상한을 밀리초 정수 문자열로 쓴다(Postgres 설정 · SQLite pragma · pg_dump 인자가 같은 꼴로 받는다). 순수 함수다.
func millis(d time.Duration) string { return strconv.FormatInt(d.Milliseconds(), 10) }

// pgURL 은 접속 URL 의 스킴만 소문자로 맞춘다. 순수 함수다.
//
// ★ ParseTarget 은 스킴의 대소문자를 안 가리는데 pgx 는 소문자 접두만 URL 로 읽는다(아니면 키=값 꼴로 읽다가
// 실패한다). 판별과 열기가 다른 규칙을 쓰면 「Postgres 로 갈랐는데 못 연다」가 된다. 스킴 뒤(사용자 · 비밀번호 ·
// DB 이름)는 대소문자가 뜻이라 안 건드린다.
func pgURL(dsn string) string {
	i := strings.Index(dsn, "://")
	if i < 0 {
		return dsn
	}
	return strings.ToLower(dsn[:i]) + dsn[i:]
}

// ─────────────────────────────────────────────────────────────────────────────
// 판 재기 · 이전 실행기 - 엔진마다 다른 조각
// ─────────────────────────────────────────────────────────────────────────────

// versionTableQuery 는 판 표(schema_version)가 있는지 세는 질의다(인자 하나: 표 이름). 0 또는 1 을 낸다.
// Postgres 판은 이름 없는 질의(`FROM schema_version`)가 실제로 닿을 표를 찾는다(search_path 를 따른다).
func (e engine) versionTableQuery() string {
	if e == enginePG {
		return `SELECT count(*) FROM pg_catalog.pg_class WHERE oid = to_regclass(?)`
	}
	return `SELECT count(*) FROM sqlite_master WHERE type='table' AND name=?`
}

// schemaObjectsQuery 는 스키마 객체 수를 세는 질의다. PlanMigration 이 0(빈 DB) · 1 이하(판 표만) · 그 위를 가른다.
//
// ★ Postgres 판은 사용자 스키마 **전부**의 객체를 센다: 관계(표 · 인덱스 · 뷰 · 구체화 뷰 · 시퀀스 · 외부 표), 함수
// (pg_proc - 프로시저 · 집계 포함), 타입(pg_type - 열거 · 도메인 · 범위 · 독립 복합 타입 · 기본 타입). 시스템 스키마
// (pg_catalog · pg_toast · pg_temp_N 등 pg_ 로 시작하는 이름은 사용자가 못 만든다)와 information_schema 만 뺀다. 이름 없는
// 질의가 닿는 스키마(current_schema)만, 또는 표만 세면 public 은 비고 다른 스키마에 업무 객체가 있거나 함수 · 열거형만 있는
// 업무 DB 를 빈 DB 로 읽어, 백업 없이 기준선을 깔고 DB 단위 권한(PUBLIC 의 TEMPORARY 회수)까지 바꾼다.
//
// 세지 않는 것(pg_depend 한 규칙): 확장이 깐 것(deptype 'e') - 준비(pg/bootstrap.sql)만 돈 DB 에는 pg_trgm 이 있지만 그것은
// 아직 빈 원장이다. 다른 객체에 딸려 저절로 생긴 것(deptype 'i': 표 · 뷰의 행 타입, 배열 타입, 범위 타입의 다중 범위 타입과
// 생성자 함수, 제약이 만든 인덱스, 식별 열의 시퀀스) - 그 주인(관계 · 원소 타입 · 범위 타입 · 제약의 표)이 따로 세이거나
// 확장 것이다. 그래서 사람이 만든 객체 하나는 한 번만 세고, 거절 사유의 개수가 그 수다. 독립 복합 타입은 거꾸로 관계
// (relkind 'c')가 타입에 딸리므로 타입 쪽에서 센다. 트리거는 표 없이 못 있다. 딸린 것을 빼도 판정(0 · 1 이하)은 안
// 바뀐다: 딸린 것의 주인이 늘 함께 세인다.
func (e engine) schemaObjectsQuery() string {
	if e == enginePG {
		return `WITH ns AS (SELECT oid FROM pg_catalog.pg_namespace
		                    WHERE nspname <> 'information_schema' AND nspname !~ '^pg_'),
		          part AS (SELECT classid, objid FROM pg_catalog.pg_depend WHERE deptype IN ('e', 'i'))
		     SELECT (SELECT count(*) FROM pg_catalog.pg_class c
		              WHERE c.relnamespace IN (SELECT oid FROM ns) AND c.relkind IN ('r', 'p', 'v', 'm', 'i', 'S', 'f')
		                AND (c.tableoid, c.oid) NOT IN (SELECT classid, objid FROM part))
		          + (SELECT count(*) FROM pg_catalog.pg_proc p
		              WHERE p.pronamespace IN (SELECT oid FROM ns)
		                AND (p.tableoid, p.oid) NOT IN (SELECT classid, objid FROM part))
		          + (SELECT count(*) FROM pg_catalog.pg_type t
		              WHERE t.typnamespace IN (SELECT oid FROM ns)
		                AND (t.tableoid, t.oid) NOT IN (SELECT classid, objid FROM part))`
	}
	return `SELECT count(*) FROM sqlite_master WHERE type IN ('table','index','trigger','view')`
}

// tablesQuery 는 업무 표 이름을 이름순으로 내는 질의다. 원장 옮기기의 모양 검사(checkShape)와 표 목록을 스키마와 맞대는
// 시험(catalog_test.go)이 이 하나로 읽는다 - 엔진마다 sqlite_master · information_schema 를 따로 적으면 한 엔진의 검사만 남는다.
//
//   - SQLite: sqlite_master 의 표(FTS5 가상 표와 그 그림자 표 포함). 엔진 자신의 표(sqlite_ 로 시작)는 뺀다.
//   - Postgres: 이름 없는 질의가 닿는 스키마(current_schema)의 표.
func tablesQuery(e engine) string {
	if e == enginePG {
		return `SELECT tablename::text FROM pg_catalog.pg_tables WHERE schemaname = current_schema() ORDER BY tablename`
	}
	return `SELECT name FROM sqlite_master WHERE type = 'table' AND name NOT LIKE 'sqlite\_%' ESCAPE '\' ORDER BY name`
}

// columnsQuery 는 표 하나(인자)의 칸 이름을 선언 순서로 내는 질의다. 없는 표면 0행이다.
//
// ★ 계산 칼럼(GENERATED)은 두 엔진 모두 뺀다. SQLite 의 pragma_table_info 가 원래 그것을 안 보이고(table_xinfo 만
// 보인다), Postgres 의 계산 칼럼(snapshot.key_digest)은 누구도 손으로 못 적는 파생값이라 원장이 실을 것도 아니다.
// 한쪽만 빼면 같은 맞대기가 엔진마다 다른 것을 잰다.
func columnsQuery(e engine) string {
	if e == enginePG {
		return `SELECT a.attname::text FROM pg_catalog.pg_attribute a
		         WHERE a.attrelid = to_regclass(?) AND a.attnum > 0 AND NOT a.attisdropped AND a.attgenerated = ''
		         ORDER BY a.attnum`
	}
	return `SELECT name FROM pragma_table_info(?) ORDER BY cid`
}

// stepRole 은 증분 하나를 적용하기 전에 트랜잭션 안에서 바꿔 타는 역할이다. 빈 문자열이면 안 바꾼다.
//
// ★ Postgres 의 표 · 함수 · 트리거는 소유 역할(pg.OwnerRole)의 것이어야 앱 역할과 권한이 갈린다(pg/001_baseline.sql
// 머리말). 이전 실행기가 초사용자나 그 역할의 구성원으로 붙어도 증분이 만든 객체의 주인이 소유 역할이 되게 한다.
// LOCAL 이라 커밋 · 롤백과 함께 풀린다. 기준선 단(pg.Fresh)은 준비를 접속 사용자로 돌려야 해서 SQL 이 스스로 바꿔 탄다.
func (e engine) stepRole() string {
	if e == enginePG {
		return "SET LOCAL ROLE " + pg.OwnerRole
	}
	return ""
}

// ledgerPin 은 증분 트랜잭션의 이름 찾기를 원장 스키마(ledgerSchema)에 묶는 문장이다. 빈 문자열이면 안 묶는다(SQLite 는 스키마가 없다).
//
// ★ 증분 SQL(pg/0NN_*.sql)은 객체를 이름만으로 적는다(`ALTER TABLE item …`). 묶지 않으면 그 이름은 접속의 search_path 를 따라,
// 원장보다 앞선 스키마에 소유 역할이 쓸 수 있는 동명 표가 있으면 칸 · 색인이 그 표에 생기고 판 행은 원장에 적힌다 - 판은 올랐는데
// 원장 표는 그대로다. pg_temp 는 목록에 없으면 맨 앞에서 찾으므로 맨 뒤로 적어 둔다. LOCAL 이라 커밋 · 롤백과 함께 풀린다.
func (e engine) ledgerPin() string {
	if e == enginePG {
		return "SET LOCAL search_path TO " + pgx.Identifier{ledgerSchema}.Sanitize() + ", pg_temp"
	}
	return ""
}

// versionTable 은 판 행을 적고 지우는 표 이름이다 - Postgres 는 원장 스키마로 한정한다(search_path 를 안 탄다).
func (e engine) versionTable() string {
	if e == enginePG {
		return inLedger("schema_version")
	}
	return "schema_version"
}

// migrateLockKey 는 이전 실행기 자기 잠금의 키다("fd:migr8"). 전역 업무 잠금(globalLockKey)과 다른 키다.
const migrateLockKey int64 = 0x6664_3a6d_6967_7238

// sessHandle 은 이전 실행기 세션이 질의와 트랜잭션을 여는 날 핸들이다(*sql.DB · *sql.Conn 이 함께 만족한다).
type sessHandle interface {
	rawHandle
	BeginTx(ctx context.Context, opts *sql.TxOptions) (*sql.Tx, error)
}

// migrateSession 은 이전 실행기 한 번이 쥐는 실행 자리다. 판 재기 · 로케일 · 덤프 식별 · 판 재확인 · 증분 트랜잭션이 다
// 이것을 지난다(dbtx 를 만족하고, 증분 트랜잭션은 txSpec.on 으로 이 위에서 연다).
//
//   - Postgres: 풀에서 떼어 낸 연결 하나(pin)가 세 세션 잠금을 쥔다. 자기 잠금(migrateLockKey)은 실행기끼리를, 전역 업무
//     잠금(globalLockKey)은 실행기와 업무 쓰기를, 스키마 잠금(schemaLockKey, 배타)은 실행기와 관측 적재를 가른다. 판을 읽기
//     **전에** 셋 다 잡고, 덤프 · 판 재확인 · 모든 증분 · 판 행 갱신이 끝날 때까지 놓지 않는다. 그래서 판을 읽은 뒤 다른
//     실행기가 판을 올리지 못하고, 덤프를 시작한 뒤 첫 증분 전에 업무 쓰기도 관측 적재도 커밋하지 못한다(그 쓰기는 기다리다 판올림 뒤에 커밋하거나 lock_timeout 으로 실패한다 - 덤프 뒤에
//     끼어 복원하면 사라지는 쓰기가 없다).
//
// ★ 증분 트랜잭션은 이 연결 위에서 연다. 업무 쓰기와 같은 문장(pg_advisory_xact_lock(globalLockKey))을 첫 문장으로 잡지만
// 같은 세션이 이미 그 키를 쥐고 있으므로 곧장 받는다(권고 잠금은 세션 안에서 다시 잡혀도 기다리지 않는다). 다른 연결에서
// 열면 자기 세션 잠금에 막혀 lock_timeout 으로 죽는다.
//
// ★ pin 이 끊기면 세션 잠금도 사라진다. *sql.Conn 은 다른 연결로 갈아타지 않으므로 그 뒤의 질의 · 증분은 모두 실패한다.
// 덤프는 다른 프로세스(pg_dump)라 끊긴 것을 모르므로, 최종 이름을 붙이기 전에 held 로 잠금을 다시 잰다(sealDump).
type migrateSession struct {
	h   sessHandle
	eng engine
	pin *sql.Conn
}

func (m *migrateSession) ExecContext(ctx context.Context, q string, args ...any) (sql.Result, error) {
	return m.eng.exec(ctx, m.h, q, args)
}

func (m *migrateSession) QueryContext(ctx context.Context, q string, args ...any) (*rowSet, error) {
	return m.eng.query(ctx, m.h, q, args)
}

func (m *migrateSession) QueryRowContext(ctx context.Context, q string, args ...any) *row {
	return rowOf(m.QueryContext(ctx, q, args...))
}

func (m *migrateSession) dialect() engine { return m.eng }

// openMigrateSession 은 이전 실행기 세션을 연다. 돌려준 세션의 release 가 놓는다.
//
// ★ 자기 잠금은 기다리지 않는다(pg_try_advisory_lock). 다른 실행기가 덤프를 뜨는 중이면 몇 분이 걸린다 - 기다렸다가
// lock_timeout 으로 죽는 것보다 「다른 실행기가 돈다」를 곧장 말하는 편이 운영자에게 낫다. 전역 업무 잠금은 기다린다
// (pg_advisory_lock, 상한은 연결의 lock_timeout) - 쥐고 있는 것은 짧은 업무 쓰기 트랜잭션이다. 그 대기는 업무 쓰기와 같은
// 계측(LockGlobal)에 들고, 대기 초과는 같은 TxFault(lock_not_available)로 나간다.
func (s *Store) openMigrateSession(ctx context.Context) (*migrateSession, error) {
	m, err := s.pinSession(ctx)
	if err != nil {
		return nil, fmt.Errorf("이전 실행기 연결을 얻지 못했다: %w", err)
	}
	var got bool
	if err := m.QueryRowContext(ctx, `SELECT pg_try_advisory_lock(?)`, migrateLockKey).Scan(&got); err != nil {
		m.release()
		return nil, fmt.Errorf("이전 실행기 잠금을 잡지 못했다: %w", err)
	}
	if !got {
		m.release()
		return nil, errors.New("다른 이전 실행기(fd migrate)가 이 원장을 올리고 있다 - 그것이 끝난 뒤 다시 돌려라")
	}
	// 스키마 키(배타)를 전역 키 **앞에** 잡는다. 기다리는 것은 진행 중인 관측 트랜잭션(공유 - 적재 · want 발급)이고 상한은 같은
	// lock_timeout 이다. 이 대기 동안 쥔 것은 자기 키뿐이라 업무 쓰기는 서지 않는다(전역 키를 먼저 잡으면 관측 적재 길이만큼 업무 쓰기가
	// 선다). 받은 순간 살아 있는 관측 트랜잭션은 없고, 쥔 동안 새 관측 트랜잭션은 첫 문장에서 선다 - 덤프 스냅숏 뒤 · 증분 사이에 관측
	// 표가 바뀌지 않고, 기다리던 관측 트랜잭션은 놓인 뒤 판을 다시 재어 판이 바뀌었으면 아무것도 안 쓴다(Store.ObsTx). 그 뒤 기다리는
	// 전역 키의 주인(업무 쓰기)은 스키마 키를 안 잡으므로 고리가 없다(설계 「자격 잠금」의 교착 근거).
	start := time.Now()
	_, err = m.ExecContext(ctx, `SELECT pg_advisory_lock(?)`, schemaLockKey)
	s.locks.observe(LockSchema, time.Since(start), err)
	if err != nil {
		m.release()
		return nil, fmt.Errorf("스키마 잠금을 잡지 못했다(진행 중인 관측 적재가 끝나기를 기다린다): %w", asFault(err))
	}
	start = time.Now()
	_, err = m.ExecContext(ctx, `SELECT pg_advisory_lock(?)`, globalLockKey)
	s.locks.observe(LockGlobal, time.Since(start), err)
	if err != nil {
		m.release()
		return nil, fmt.Errorf("업무 쓰기 잠금을 잡지 못했다(진행 중인 업무 쓰기가 끝나기를 기다린다): %w", asFault(err))
	}
	return m, nil
}

// migrateLockKeys 는 이전 실행기 세션이 쥐는 세 키다(잡는 순서대로 - openMigrateSession). held 가 다시 재는 목록이다.
var migrateLockKeys = [...]int64{migrateLockKey, schemaLockKey, globalLockKey}

// held 는 이 세션이 세 잠금을 아직 **배타로** 쥐고 있는가를 잰다. 연결이 끊겼으면 질의가 실패하고, 살아 있어도 잠금이 없거나
// 공유로만 쥐었으면 거절한다 - 공유로 쥔 스키마 키는 관측 적재를 막지 못한다.
func (m *migrateSession) held(ctx context.Context) error {
	n, err := m.advisoryHeld(ctx, migrateLockKeys[:]...)
	if err != nil {
		return fmt.Errorf("이전 실행기 잠금을 다시 재지 못했다(연결이 끊겼으면 잠금도 사라졌다): %w", err)
	}
	if n != len(migrateLockKeys) {
		return fmt.Errorf("이전 실행기가 잠금을 잃었다(배타로 쥔 잠금 %d개, 기대 %d)", n, len(migrateLockKeys))
	}
	return nil
}

// advisoryHeld 는 이 세션의 연결이 지금 **배타로** 쥔 세션 advisory 잠금 가운데 keys 에 든 것의 수다 - 쥔 잠금을 다시 재는 한
// 자리다(이전 실행기 held · 서버 잠금의 다시 재기). 공유 모드(ShareLock)는 세지 않는다 - 같은 키를 공유로 쥔 남과 함께 서므로
// 「쥐었다」가 막는다는 뜻이 아니다. 연결이 끊겼으면 질의가 실패한다.
func (m *migrateSession) advisoryHeld(ctx context.Context, keys ...int64) (int, error) {
	args := make([]any, len(keys))
	for i, k := range keys {
		args[i] = k
	}
	in := qmarks(len(keys))
	var n int
	err := m.QueryRowContext(ctx, `SELECT count(DISTINCT (classid, objid)) FROM pg_catalog.pg_locks
		WHERE locktype = 'advisory' AND pid = pg_backend_pid() AND granted AND objsubid = 1 AND mode = 'ExclusiveLock'
		  AND ((classid::bigint << 32) | objid::bigint) IN (`+in+`)`, args...).Scan(&n)
	return n, err
}

// release 는 세션을 놓는다. 놓기가 실패해도(연결이 이미 끊겼다) 잠금은 세션과 함께 사라진다. 살아 있는데 실패했으면
// 연결을 버려 세션을 끝낸다 - 쥔 채로 풀에 돌려보내면 그 연결을 받는 다음 질의가 잠금을 쥔 줄 모르고 쥔다.
// pinSession 은 Postgres 풀에서 연결 하나를 떼어 낸 세션이다 - 세션 advisory 잠금은 연결에 붙으므로 쥐는 동안 그 연결을 놓지
// 않는다(이전 실행기 잠금 · 서버 잠금). release 가 그 연결의 잠금을 다 놓고 닫는다.
func (s *Store) pinSession(ctx context.Context) (*migrateSession, error) {
	c, err := s.db.raw.Conn(ctx)
	if err != nil {
		return nil, s.db.eng.connFault(err)
	}
	return &migrateSession{h: c, eng: s.db.eng, pin: c}, nil
}

func (m *migrateSession) release() {
	if _, err := m.ExecContext(context.Background(), `SELECT pg_advisory_unlock_all()`); err != nil {
		_ = m.pin.Raw(func(any) error { return driver.ErrBadConn })
	}
	_ = m.pin.Close()
}

// ─────────────────────────────────────────────────────────────────────────────
// 감싸개 - 모든 실행 자리가 지난다
// ─────────────────────────────────────────────────────────────────────────────

// rawHandle 은 날 *sql.DB · *sql.Tx 가 함께 만족하는 실행 면이다. conn · txConn 이 한 벌의 실행(exec · query)을 쓴다 -
// 두 벌이면 한쪽만 connFault 를 지나는 표류가 난다(앞 판의 txConn 이 그랬다).
type rawHandle interface {
	ExecContext(ctx context.Context, q string, args ...any) (sql.Result, error)
	QueryContext(ctx context.Context, q string, args ...any) (*sql.Rows, error)
}

// exec 는 문장을 자리표시를 옮겨 실행하고 드라이버 오류를 connFault 로 옮긴다.
func (e engine) exec(ctx context.Context, h rawHandle, q string, args []any) (sql.Result, error) {
	b, err := e.bind(q)
	if err != nil {
		return nil, err
	}
	res, err := h.ExecContext(ctx, b, args...)
	return res, e.connFault(err)
}

// query 는 질의를 자리표시를 옮겨 실행하고 결과를 rowSet 으로 감싼다.
func (e engine) query(ctx context.Context, h rawHandle, q string, args []any) (*rowSet, error) {
	b, err := e.bind(q)
	if err != nil {
		return nil, err
	}
	raw, err := h.QueryContext(ctx, b, args...)
	if err != nil {
		return nil, e.connFault(err)
	}
	return &rowSet{raw: raw, eng: e}, nil
}

// conn 은 store 의 단발 질의가 지나는 DB 핸들이다(Store.db).
type conn struct {
	raw *sql.DB
	eng engine
}

func (c *conn) ExecContext(ctx context.Context, q string, args ...any) (sql.Result, error) {
	return c.eng.exec(ctx, c.raw, q, args)
}

func (c *conn) QueryContext(ctx context.Context, q string, args ...any) (*rowSet, error) {
	return c.eng.query(ctx, c.raw, q, args)
}

func (c *conn) QueryRowContext(ctx context.Context, q string, args ...any) *row {
	return rowOf(c.QueryContext(ctx, q, args...))
}

// Exec · Query · QueryRow 는 시험이 쓰는 꼴(ctx 없음)이다. 같은 감싸개를 지난다.
func (c *conn) Exec(q string, args ...any) (sql.Result, error) {
	return c.ExecContext(context.Background(), q, args...)
}

func (c *conn) Query(q string, args ...any) (*rowSet, error) {
	return c.QueryContext(context.Background(), q, args...)
}

func (c *conn) QueryRow(q string, args ...any) *row {
	return c.QueryRowContext(context.Background(), q, args...)
}

func (c *conn) Close() error { return c.raw.Close() }

// rowSet 은 여러 행 질의의 결과다. 쓰는 쪽은 *sql.Rows 처럼 Next · Scan · Err · Close 를 부른다.
//
// ★ 날 *sql.Rows 를 내지 않는 까닭: 질의 도중 연결이 끊긴 오류는 질의를 연 자리가 아니라 Next 가 false 를 낸 뒤의
// Err 로 드러난다(*sql.Rows 가 미룬다). 날 것을 내면 그 본문(원격 주소 · 포트)이 store 경계를 그대로 넘는다.
type rowSet struct {
	raw *sql.Rows
	eng engine
	// onRow 는 첫 행을 받았을 때 한 번 부른다. 원장 칸 관문이 INSERT · UPDATE … RETURNING 의 바꿔 넣기를 그 문장이 행을 썼을
	// 때만 남기는 자리다(txConn.QueryContext) - 행을 안 돌려준 문장(insertUnlessTaken 의 충돌)은 원장에 닿지 않았다.
	onRow func()
}

func (r *rowSet) Next() bool {
	ok := r.raw.Next()
	if ok && r.onRow != nil {
		r.onRow()
		r.onRow = nil
	}
	return ok
}

// Scan 의 오류는 두 갈래다. Next 가 드라이버에게서 받은 오류(그때 Err 가 같은 것을 낸다 - Next 가 false 를 낸 뒤 부른
// 결함이다)와, 받은 값을 dest 로 옮기다 난 database/sql 의 변환 오류다. 앞쪽만 드라이버 본문을 싣는다 - 뒤쪽은 우리
// 쪽 결함(열 수 · 타입)이라 그대로 내야 고칠 수 있다.
func (r *rowSet) Scan(dest ...any) error {
	err := r.raw.Scan(dest...)
	if err != nil && r.raw.Err() != nil {
		return r.Err()
	}
	return err
}

func (r *rowSet) Err() error   { return r.eng.connFault(r.raw.Err()) }
func (r *rowSet) Close() error { return r.eng.connFault(r.raw.Close()) }

// row 는 한 행 질의의 결과다. 쓰는 쪽은 *sql.Row 처럼 Scan 만 부른다.
//
// ★ *sql.Row 를 감싸지 않고 rowSet 위에 다시 세운다. *sql.Row.Scan 은 드라이버 오류(질의 · 도중 끊김 · 닫기)와 값
// 변환 오류를 한 반환값에 섞어 내서, 드라이버 오류만 옮길 자리가 없다. 또 *sql.Row 는 패키지 밖에서 오류를 실어
// 만들 수 없다 - 자리표시 옮기기(bind)가 거절한 문장의 오류는 err 에 실어 Scan 이 낸다.
type row struct {
	rs  *rowSet
	err error
}

func rowOf(rs *rowSet, err error) *row { return &row{rs: rs, err: err} }

// Scan 은 *sql.Row.Scan 과 같은 차례로 읽는다: 질의 오류, 첫 행이 없으면 순회 오류 또는 sql.ErrNoRows, 값 옮기기,
// 닫기(남은 응답을 끝까지 받아 그 오류도 낸다).
func (r *row) Scan(dest ...any) error {
	if r.err != nil {
		return r.err
	}
	defer r.rs.Close()
	if !r.rs.Next() {
		if err := r.rs.Err(); err != nil {
			return err
		}
		return sql.ErrNoRows
	}
	if err := r.rs.Scan(dest...); err != nil {
		return err
	}
	return r.rs.Close()
}

// Err 는 질의 오류다(*sql.Row.Err 와 같다). 순회 · 닫기의 오류는 Scan 이 낸다.
func (r *row) Err() error { return r.err }

// pinned 는 풀에서 쥔 연결 하나의 읽기 면이다(기기 스트림의 단발 읽기 - Store.StreamRead). 트랜잭션도 잠금도 없다. 문장은 감싸개(query)를
// 지난다. 다 쓰면 Close 로 풀에 돌려준다.
type pinned struct {
	raw *sql.Conn
	eng engine
}

// pin 은 풀에서 연결 하나를 쥔다(자리가 없으면 ctx 가 끝날 때까지 기다린다).
func (c *conn) pin(ctx context.Context) (pinned, error) {
	raw, err := c.raw.Conn(ctx)
	if err != nil {
		return pinned{}, c.eng.connFault(err)
	}
	return pinned{raw: raw, eng: c.eng}, nil
}

func (p pinned) QueryContext(ctx context.Context, q string, args ...any) (*rowSet, error) {
	return p.eng.query(ctx, p.raw, q, args)
}

func (p pinned) QueryRowContext(ctx context.Context, q string, args ...any) *row {
	return rowOf(p.QueryContext(ctx, q, args...))
}

func (p pinned) Close() error { return p.raw.Close() }

// txConn 은 진행 중인 트랜잭션의 핸들이다. begin 만 만든다.
type txConn struct {
	raw *sql.Tx
	eng engine

	// broken 은 이 트랜잭션을 더 쓸 수 없게 된 까닭이다(저장점 정리 실패, txConn.savepoint). 차면 문장과 커밋을 다
	// 거절한다 - 바깥 트랜잭션이 사라진 SQLite 연결은 뒤 문장을 자동 커밋으로 돌리므로, 부른 쪽이 그 오류를
	// 흡수하고 이어 가도 아무것도 쓰이지 않게 여기서 막는다. 롤백은 막지 않는다.
	broken error

	// cells 는 원장 칸 관문이다(cellgate.go). 업무 쓰기 트랜잭션(runTx)만 단다 - 차 있으면 문장마다 인자에 그것이 닿는 자리의
	// 규칙(칸 값이면 이관과 같은 칸 규칙, 그 밖의 글이면 이름 규칙)을 걸고, 거절이면 문장을 보내지 않고 트랜잭션을 망가진
	// 것으로 표시한다. 바꿔 넣기는 그 문장이 원장에 닿았을 때만 남긴다(영향 행 · 돌려받은 행).
	cells *cellGate

	// savepoints 는 이 트랜잭션이 연 저장점 수다. 저장점 이름의 번호가 된다(savepoint).
	savepoints int
}

// poison 은 이 트랜잭션을 망가진 것으로 표시한다. 처음 까닭만 남긴다.
func (t *txConn) poison(err error) {
	if t.broken == nil {
		t.broken = err
	}
}

// ExecContext 는 관문을 지나 문장을 보낸다. 바꿔 넣기는 문장이 성공하고 행을 하나라도 바꿨을 때만 남긴다(영향 행 수를 못 읽는
// 드라이버면 남긴다 - 바꿔 넣은 칸을 빠뜨리는 쪽보다 낫다).
func (t *txConn) ExecContext(ctx context.Context, q string, args ...any) (sql.Result, error) {
	args, pend, err := t.ready(q, args)
	if err != nil {
		return nil, err
	}
	res, err := t.eng.exec(ctx, t.raw, q, args)
	if err == nil && len(pend) > 0 {
		if n, rerr := res.RowsAffected(); rerr != nil || n > 0 {
			t.cells.keep(pend)
		}
	}
	return res, err
}

// QueryContext 도 관문을 지난다 - 쓰기 문장이 행을 돌려받는 자리(INSERT … RETURNING, insertUnlessTaken)가 이리로 온다. 바꿔
// 넣기는 첫 행을 받았을 때 남긴다(rowSet.onRow).
func (t *txConn) QueryContext(ctx context.Context, q string, args ...any) (*rowSet, error) {
	args, pend, err := t.ready(q, args)
	if err != nil {
		return nil, err
	}
	rs, err := t.eng.query(ctx, t.raw, q, args)
	if err == nil && len(pend) > 0 {
		rs.onRow = func() { t.cells.keep(pend) }
	}
	return rs, err
}

// ready 는 문장을 보내기 전의 몫이다: 망가진 트랜잭션이면 그 까닭이고, 원장 칸 관문이 거절하면 트랜잭션을 망가뜨리고 그 거절이다.
// 관문이 있으면 규칙을 건 인자와 그 문장이 원장에 닿으면 남길 바꿔 넣기를 낸다.
func (t *txConn) ready(q string, args []any) ([]any, []cellRewrite, error) {
	if t.broken != nil {
		return nil, nil, t.broken
	}
	if t.cells == nil {
		return args, nil, nil
	}
	args, pend, err := gateArgs(q, args)
	if err != nil {
		t.poison(err)
		return nil, nil, err
	}
	return args, pend, nil
}

func (t *txConn) QueryRowContext(ctx context.Context, q string, args ...any) *row {
	return rowOf(t.QueryContext(ctx, q, args...))
}

// Commit · Rollback 도 드라이버와 주고받는다(연결이 그 사이 끊기면 네트워크 오류다). 버려진 트랜잭션의 커밋
// (pgx.ErrTxCommitRollback)은 connError 의 표지로 남아 runTx 가 TxFault(aborted)로 낸다.
//
// 망가진 트랜잭션(broken)의 커밋은 드라이버에 안 보내고 그 까닭으로 거절한다 - runTx 가 롤백으로 끝낸다.
func (t *txConn) Commit() error {
	if t.broken != nil {
		return t.broken
	}
	return t.eng.connFault(t.raw.Commit())
}
func (t *txConn) Rollback() error { return t.eng.connFault(t.raw.Rollback()) }

// dialect 는 이 핸들의 엔진이다. 이관이 원본(SQLite)과 대상(Postgres)을 가를 때 본다.
func (t *txConn) dialect() engine { return t.eng }
func (c *conn) dialect() engine   { return c.eng }

// bind 는 질의를 엔진의 자리표시로 옮긴다. SQLite 는 `?` 그대로다.
func (e engine) bind(q string) (string, error) {
	if e != enginePG {
		return q, nil
	}
	return bindDollar(q)
}

// bindDollar 는 자리표시 `?` 를 나온 순서대로 $1, $2 … 로 바꾼다. 순수 함수다.
//
// ★ 소스를 일괄로 안 바꾸고 실행 때 바꾸는 까닭: SQL 을 실행 중 조립하는 자리(IN 목록, 조건에 따라 붙는
// 거름)는 갈래마다 자리표시 수가 달라 번호를 소스에 못 박는다. 실행 직전의 완성된 문장만 번호가 정해진다.
//
// ★ `?` 는 낱말을 스스로 끊지만 `$n` 은 아니다 - `$1AND` 를 PG 는 「매개변수 뒤의 군더더기」로 거절한다.
// 그래서 뒤에 이름 글자가 붙어 있으면 빈칸을 하나 넣는다.
//
// ★ `?` 와 `$n` 을 한 문장에 섞으면 거절한다. `SELECT $1, ?` 의 `?` 는 $1 이 되어 앞 자리와 겹치고, 인자 하나가
// 조용히 두 자리에 들어간다. `$n` 만 쓴 문장은 그대로 둔다.
//
// ★ 인자 수는 보지 않는다 - 인자가 0개인 문장(증분 SQL · DDL)의 `?` 도 똑같이 바꾼다. 인자 수로 문법을 가르면
// 같은 문장이 부르는 자리마다 다른 뜻이 된다(인자가 있으면 자리표시, 없으면 jsonb 연산자). 인자 없는 문장의
// 따옴표 밖 `?` 는 Postgres 가 「매개변수 $1 이 없다」로 시끄럽게 거절하고, SQLite 는 조용히 NULL 로 묶으니
// 어느 쪽이든 결함이다. 그래서 인자 없이 도는 store 의 .sql 파일에는 따옴표 밖 `?` 가 하나도 없어야 한다.
//
// ★ jsonb 의 `?` · `?|` · `?&` 연산자는 자리표시와 못 가른다. store 의 SQL 은 그것을 쓰지 않는다
// (engine_test.go 가 Go 소스의 SQL 조각과 .sql 파일을 훑어 막는다).
func bindDollar(q string) (string, error) {
	pos, positional := placeholders(q)
	if len(pos) == 0 {
		return q, nil
	}
	if positional {
		return "", fmt.Errorf("자리표시 `?` 와 `$n` 을 한 문장에 섞었다 - 번호가 겹친다. 한쪽으로 써라: %s", clip(q, 160))
	}
	var b strings.Builder
	b.Grow(len(q) + 3*len(pos))
	last := 0
	for k, p := range pos {
		b.WriteString(q[last:p])
		b.WriteByte('$')
		b.WriteString(strconv.Itoa(k + 1))
		if p+1 < len(q) && isIdentByte(q[p+1]) {
			b.WriteByte(' ')
		}
		last = p + 1
	}
	b.WriteString(q[last:])
	return b.String(), nil
}

// placeholders 는 q 에서 자리표시 `?` 의 바이트 위치와, 따옴표 · 주석 밖에 위치 매개변수(`$1` 꼴)가 있는가를 낸다.
// 순수 함수다. 낱말 나누기는 lexSQL 이다(원장 칸 관문의 문장 꼴 읽기 - cellgate.go 의 shapeOf - 와 한 벌이다).
func placeholders(q string) (marks []int, positional bool) {
	for t := range lexSQL(q) {
		switch t.kind {
		case tokMark:
			marks = append(marks, t.at)
		case tokPos:
			positional = true
		}
	}
	return marks, positional
}

// tokKind 는 lexSQL 이 낸 낱말의 갈래다.
type tokKind uint8

const (
	tokPunct tokKind = iota // 그 밖의 한 바이트(괄호 · 쉼표 · 연산자)
	tokWord                 // 이름 · 키워드 · 수(isIdentByte 의 묶음)
	tokMark                 // 자리표시 `?`
	tokPos                  // 위치 매개변수(`$1` 꼴)의 `$`
	tokLit                  // 따옴표 글 · 큰따옴표 식별자 · 달러 따옴표
)

// sqlTok 은 낱말 하나다: q[at:end].
type sqlTok struct {
	kind    tokKind
	at, end int
}

// lexSQL 은 q 를 낱말로 나눠 앞에서부터 낸다. 공백 · 주석은 건너뛴다. 순수 함수다.
//
// 자리표시가 아닌 `?`: 작은따옴표 문자열(E'…' 의 역슬래시 이스케이프 포함) · 큰따옴표 식별자 ·
// 달러 따옴표($$…$$, $tag$…$tag$) · 줄 주석(--) · 블록 주석(/* */, PG 처럼 겹칠 수 있다) 안의 것.
// 닫히지 않은 따옴표 · 주석은 끝까지 그 안으로 본다 - 문장 오류는 DB 가 낸다.
func lexSQL(q string) iter.Seq[sqlTok] {
	return func(yield func(sqlTok) bool) {
		n := len(q)
		for i := 0; i < n; {
			c, at, kind := q[i], i, tokPunct
			switch {
			case c == '\'':
				esc := i > 0 && (q[i-1] == 'E' || q[i-1] == 'e') && (i < 2 || !isIdentByte(q[i-2]))
				i, kind = skipQuoted(q, i, '\'', esc), tokLit
			case c == '"':
				i, kind = skipQuoted(q, i, '"', false), tokLit
			case c == '-' && i+1 < n && q[i+1] == '-':
				if j := strings.IndexByte(q[i:], '\n'); j >= 0 {
					i += j + 1
				} else {
					i = n
				}
				continue
			case c == '/' && i+1 < n && q[i+1] == '*':
				i = skipBlockComment(q, i)
				continue
			case c == '$' && (i == 0 || !isIdentByte(q[i-1])):
				tag, ok := dollarTag(q, i)
				if !ok {
					if i+1 < n && q[i+1] >= '0' && q[i+1] <= '9' {
						kind = tokPos
					}
					i++
					break
				}
				if j := strings.Index(q[i+len(tag):], tag); j >= 0 {
					i += 2*len(tag) + j
				} else {
					i = n
				}
				kind = tokLit
			case c == '?':
				i, kind = i+1, tokMark
			case isIdentByte(c):
				for i < n && isIdentByte(q[i]) {
					i++
				}
				kind = tokWord
			case c == ' ' || c == '\t' || c == '\n' || c == '\r' || c == '\f' || c == '\v':
				i++
				continue
			default:
				i++
			}
			if !yield(sqlTok{kind: kind, at: at, end: i}) {
				return
			}
		}
	}
}

// skipQuoted 는 q[i] 의 따옴표로 연 것이 닫힌 바로 뒤 위치를 낸다. 따옴표 두 개는 그 글자 하나다.
// backslash 면 역슬래시가 다음 글자를 품는다(E'…').
func skipQuoted(q string, i int, quote byte, backslash bool) int {
	n := len(q)
	for j := i + 1; j < n; j++ {
		switch {
		case backslash && q[j] == '\\':
			j++
		case q[j] == quote:
			if j+1 < n && q[j+1] == quote {
				j++
				continue
			}
			return j + 1
		}
	}
	return n
}

// skipBlockComment 는 q[i] 에서 연 블록 주석이 닫힌 바로 뒤 위치를 낸다. 겹친 주석을 센다.
func skipBlockComment(q string, i int) int {
	n, depth := len(q), 0
	for j := i; j < n; {
		switch {
		case j+1 < n && q[j] == '/' && q[j+1] == '*':
			depth++
			j += 2
		case j+1 < n && q[j] == '*' && q[j+1] == '/':
			depth--
			j += 2
			if depth == 0 {
				return j
			}
		default:
			j++
		}
	}
	return n
}

// dollarTag 는 q[i] 가 달러 따옴표의 여는 꼬리표($$ 또는 $이름$)면 그 꼬리표를 낸다.
// `$1` 같은 위치 매개변수는 꼬리표가 아니다(이름은 숫자로 시작하지 못한다).
func dollarTag(q string, i int) (string, bool) {
	j := i + 1
	if j < len(q) && q[j] == '$' {
		return "$$", true
	}
	if j >= len(q) || (q[j] >= '0' && q[j] <= '9') || !isIdentByte(q[j]) {
		return "", false
	}
	for j < len(q) && isIdentByte(q[j]) {
		j++
	}
	if j < len(q) && q[j] == '$' {
		return q[i : j+1], true
	}
	return "", false
}

// isIdentByte 는 이름(식별자 · 키워드)을 이루는 바이트인가다. UTF-8 의 여러 바이트 글자도 이름 글자로 본다.
func isIdentByte(c byte) bool {
	return c == '_' || c >= 0x80 || (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9')
}

// ─────────────────────────────────────────────────────────────────────────────
// 트랜잭션 시작 - 직렬성 규칙이 사는 단 한 자리
// ─────────────────────────────────────────────────────────────────────────────

// txKind 는 트랜잭션의 종류다. 증분 적용은 쓰기(txWrite)와 같은 잠금을 잡는다.
type txKind int

const (
	// txWrite 는 업무 쓰기(Tx) · 이벤트 추가 · 증분 적용이다. 전역 잠금 하나에서 한 줄로 선다.
	txWrite txKind = iota
	// txObs 는 관측 적재(ObsTx)다. 스키마 키(공유) → (기기, 저장소) 잠금을 잡는다 - 전역 잠금은 안 잡아 업무 쓰기와 서로 안 막는다.
	txObs
	// txRead 는 여러 질의 읽기(ReadTx)다. 잠그지 않고 한 스냅숏을 본다.
	txRead
)

// txSpec 은 트랜잭션 하나의 종류와 잠금 좌표다.
type txSpec struct {
	kind         txKind
	device, repo string // txObs 의 잠금 좌표
	// on 은 트랜잭션을 열 이전 실행기 세션이다(증분 적용). nil 이면 풀에서 연다. 증분은 실행기가 쥔 세 세션 잠금과 같은
	// 연결에서 돌아야 전역 잠금을 다시 잡다가 스스로 막히지 않는다(migrateSession 의 ★).
	on *migrateSession
}

// 잠금 키. 전역 · 스키마 키는 bigint 한 개 공간, 관측 키는 int4 두 개 공간이다 - PG 는 두 공간을 겹치지 않게 둔다.
const (
	// globalLockKey 는 업무 쓰기 전부가 트랜잭션 첫 문장으로 잡는 advisory 잠금 키다("fd:txlck").
	globalLockKey int64 = 0x6664_3a74_786c_636b
	// schemaLockKey 는 스키마 판을 가르는 키다("fd:schem"). 관측 적재가 트랜잭션 첫 문장으로 **공유**로, 이전 실행기가 세션으로
	// **배타**로 잡는다. 업무 쓰기는 안 잡는다 - 그것은 실행기와 전역 키로 이미 한 줄이다. 관측 적재는 전역 키를 안 잡으므로 이 키가
	// 없으면 덤프 스냅숏과 증분 사이에 관측 쓰기가 끼어 되돌리기에서 사라지고, 내림 뒤에도 옛 판 표를 쓴다.
	schemaLockKey int64 = 0x6664_3a73_6368_656d
	// obsLockSpace 는 관측 적재 잠금의 첫 키다("fdob"). 둘째 키가 (기기, 저장소) 의 해시다.
	obsLockSpace int32 = 0x6664_6f62
)

// txOptions 는 종류별 격리 수준이다.
//
// ★ Postgres 의 쓰기는 READ COMMITTED 를 **명시해서** 연다. 잠금을 받은 뒤의 문장마다 새 스냅숏을 봐야
// 앞 쓰기의 커밋이 보인다. REPEATABLE READ 면 스냅숏이 잠금 문장 시작에 잡혀, 잠금을 기다린 뒤에도 옛 상태를
// 읽고 이중 취득이 **조용히** 난다(pg_tx_test.go 의 잠금 다음 읽기 시험이 그것을 빨갛게 잡는다).
//
// ★ Postgres 의 읽기는 REPEATABLE READ READ ONLY 다. 여러 질의가 한 스냅숏을 봐야 질의 사이에 닫힌 세션이
// 목록에는 있고 축에는 없는 카드가 안 나온다. 읽기 전용 RR 은 직렬화 실패가 없다.
//
// ★ SQLite 는 이관 · 대조의 원본(읽기 전용 연결)만 연다. 드라이버가 그냥 BEGIN(deferred)을 내고, WAL 에서 첫 읽기에
// 스냅숏이 잡힌다.
func (e engine) txOptions(k txKind) *sql.TxOptions {
	switch {
	case e == enginePG && k == txRead:
		return &sql.TxOptions{Isolation: sql.LevelRepeatableRead, ReadOnly: true}
	case k == txRead:
		return &sql.TxOptions{ReadOnly: true}
	}
	return &sql.TxOptions{Isolation: sql.LevelReadCommitted}
}

// deferForeignKeys 는 이 트랜잭션의 FK 검사를 커밋까지 미루는 문장이다(항목 옮기기 · 원장 되쓰기 · 이관). 이 트랜잭션에만
// 걸린다. 미룰 수 있는 것은 DEFERRABLE 로 선언한 제약뿐이라 기준선(pg/001_baseline.sql)이 FK 를 전부 DEFERRABLE INITIALLY
// IMMEDIATE 로 둔다 - 평소에는 문장마다 검사하고, 이 문장 뒤로만 커밋까지 미룬다.
const deferForeignKeys = "SET CONSTRAINTS ALL DEFERRED"

// lockStep 은 트랜잭션 머리에서 잡는 잠금 문장 하나다.
type lockStep struct {
	q    string
	args []any
}

// lockStmts 는 트랜잭션이 첫 문장들로 잡는 잠금이다. 적힌 순서대로 잡는다. 비면 따로 잡지 않는다. 관측 트랜잭션이 스키마 키를 관측 키보다
// 먼저 잡으므로, 실행기 뒤에 서서 스키마 키를 기다리는 관측 적재는 관측 키를 쥐지 않는다(같은 좌표의 다른 관측 적재를 그 대기에 묶지
// 않는다) - 이 순서가 하는 일은 그 정도다. 교착이 없는 근거는 순서 하나가 아니라 아래 ★ 의 잠금 집합과 설계 「자격 잠금」이다.
// 트랜잭션 잠금(xact)이라 커밋 · 롤백 · 연결 끊김 어느 쪽으로 끝나도 풀린다.
//
// ★ 관측 트랜잭션은 스키마 키(공유) → (기기, 저장소) 키 순이다. 실행기는 자기 키 → 스키마 키(배타) → 전역 키 순이고(openMigrateSession),
// 업무 쓰기는 전역 키 하나다. 관측 트랜잭션은 전역 키를, 업무 쓰기는 스키마 · 관측 키를 안 잡으므로 셋 사이에 고리가 없다.
func (e engine) lockStmts(sp txSpec) []lockStep {
	switch sp.kind {
	case txWrite:
		return []lockStep{{`SELECT pg_advisory_xact_lock(?)`, []any{globalLockKey}}}
	case txObs:
		return []lockStep{
			{`SELECT pg_advisory_xact_lock_shared(?)`, []any{schemaLockKey}},
			// 해시가 겹치면 서로 다른 (기기, 저장소) 가 한 줄로 설 뿐이다 - 틀리지 않고 느려질 뿐이다.
			{`SELECT pg_advisory_xact_lock(?, hashtext(?::text || '|' || ?::text))`, []any{obsLockSpace, sp.device, sp.repo}},
		}
	}
	return nil
}

// begin 은 store 의 트랜잭션이 열리는 단 한 자리다. 종류가 격리 수준과 잠금을 정한다.
// 부르는 자리는 runTx(Tx · ObsTx) · ReadTx · sessionTx(증분 · SQLite 이관) · exportSnapshot(판올림 전 덤프의 스냅숏) 넷뿐이다
// (engine_test.go 가 잠근다).
//
// 쓰기 종류는 잠금을 받기까지 기다린 시간을 잰다(/metrics). 잠금 문장만 잰다 - 연결 풀 대기는 DBStats 의 풀 축이 따로 센다.
func (s *Store) begin(ctx context.Context, sp txSpec) (*txConn, error) {
	eng := s.db.eng
	var h sessHandle = s.db.raw
	if sp.on != nil {
		h = sp.on.h
	}
	start := time.Now()
	raw, err := h.BeginTx(ctx, eng.txOptions(sp.kind))
	err = eng.connFault(err)
	// 실패한 시작(풀 대기 중 기한 끝 등)도 그때까지 걸린 시간으로 센다 - 성공만 세면 가장 나쁜 꼬리가 분포에서 사라진다.
	s.begins.observe(sp.kind, time.Since(start))
	var tx *txConn
	if err == nil {
		tx = &txConn{raw: raw, eng: eng}
		start = time.Now()
		for _, l := range eng.lockStmts(sp) {
			if _, err = tx.ExecContext(ctx, l.q, l.args...); err != nil {
				_ = tx.Rollback()
				break
			}
		}
	}
	if sp.kind != txRead {
		s.locks.observe(lockSpace(sp.kind), time.Since(start), err)
	}
	if err != nil {
		return nil, err
	}
	return tx, nil
}

// ─────────────────────────────────────────────────────────────────────────────
// 잠금 대기 계측
// ─────────────────────────────────────────────────────────────────────────────

// LockSpace 는 잠금 공간이다. /metrics 의 라벨 값이다.
type LockSpace string

const (
	LockGlobal LockSpace = "global" // 업무 쓰기 · 이벤트 추가 · 증분 적용
	LockObs    LockSpace = "obs"    // 관측 적재(스키마 키 공유 + (기기, 저장소) 잠금)
	// LockSchema 는 이전 실행기가 스키마 키를 배타로 받기까지(진행 중인 관측 적재가 끝나기를) 기다린 시간이다.
	LockSchema LockSpace = "schema"
	// LockProjectRow 는 관측 적재(FOR KEY SHARE)와 프로젝트 지우기(FOR UPDATE)가 프로젝트 행을 받기까지 기다린 시간이다(lockProjectRow).
	LockProjectRow LockSpace = "project_row"
)

// LockSpaces 는 잠금 공간 전부다. 표면이 둘 다 늘 내도록(0 과 「안 잰다」를 안 섞게) 목록으로 둔다.
func LockSpaces() []LockSpace { return []LockSpace{LockGlobal, LockObs, LockSchema, LockProjectRow} }

// lockSpace 는 쓰기 종류가 실제로 잡는 잠금 공간이다(lockStmts 와 짝). 순수 함수다.
func lockSpace(k txKind) LockSpace {
	if k == txObs {
		return LockObs
	}
	return LockGlobal
}

// LockWaitBuckets 는 잠금 대기 히스토그램의 칸 상한(초)이다. 0.2 칸은 「대기 p95 가 200 ms 를 넘으면
// 잠금을 좁히는 것을 검토한다」는 문턱을 그대로 읽게 하려고 둔다. 마지막 칸은 lockTimeout 이다.
var LockWaitBuckets = [...]float64{0.001, 0.005, 0.01, 0.025, 0.05, 0.1, 0.2, 0.5, 1, 2.5, 5}

// LockWait 는 잠금 공간 하나의 대기 기록이다. 잠금을 받은 것만 칸에 들고, 잠금을 못 얻은 것은 NotAcquired 다.
type LockWait struct {
	// Buckets[i] 는 대기가 (LockWaitBuckets[i-1], LockWaitBuckets[i]] 에 든 건수다(누적이 아니다).
	// 마지막 칸을 넘은 것은 어느 칸에도 없고 Count 에만 있다.
	Buckets [len(LockWaitBuckets)]uint64
	Count   uint64
	Sum     float64
	// NotAcquired 는 잠금을 못 얻고 실패한 건수다(FaultLockUnavailable).
	NotAcquired uint64
}

// beginMeter 는 트랜잭션 시작(BeginTx - 풀에서 연결 받기 + BEGIN 왕복)의 누산기다. 영값을 그대로 쓴다. 실패한 시작도 그때까지의 시간으로
// 센다 - 그 값은 연결 풀 대기의 **위 경계**이지 풀 대기 자체가 아니다(BEGIN 왕복이 섞인다).
type beginMeter struct {
	mu sync.Mutex
	m  map[string]*LockWait
}

// TxKinds 는 트랜잭션 시작 기록의 종류 이름이다(/metrics 의 tx 라벨 - 늘 셋 다 낸다).
func TxKinds() []string { return []string{"write", "obs", "read"} }

func (k txKind) String() string {
	switch k {
	case txObs:
		return "obs"
	case txRead:
		return "read"
	}
	return "write"
}

func (b *beginMeter) observe(k txKind, d time.Duration) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.m == nil {
		b.m = map[string]*LockWait{}
	}
	w := b.m[k.String()]
	if w == nil {
		w = &LockWait{}
		b.m[k.String()] = w
	}
	w.Observe(d.Seconds())
}

// Observe 는 잰 값 하나(초)를 칸에 넣는다. 잠금 대기 · 트랜잭션 시작 · api 의 스트림 지표가 같은 칸을 쓴다.
func (w *LockWait) Observe(sec float64) {
	w.Count++
	w.Sum += sec
	for i, le := range LockWaitBuckets {
		if sec <= le {
			w.Buckets[i]++
			break
		}
	}
}

// DBStats 는 /metrics 에 실을 저장 계층 계측이다.
type DBStats struct {
	Engine string
	Locks  map[LockSpace]LockWait
	// Begins 는 트랜잭션 시작 시간의 기록이다(TxKinds 마다, NotAcquired 는 안 쓴다).
	Begins map[string]LockWait
	// PoolWaits · PoolWaitSeconds 는 연결 풀에서 연결을 기다린 횟수와 시간 합이다(database/sql 이 센다).
	PoolWaits       int64
	PoolWaitSeconds float64
}

// lockMeter 는 잠금 대기 누산기다. 영값을 그대로 쓴다.
type lockMeter struct {
	mu sync.Mutex
	m  map[LockSpace]*LockWait
}

func (l *lockMeter) observe(space LockSpace, d time.Duration, err error) {
	refused := err != nil && JudgeError(err).Fault == FaultLockUnavailable
	if err != nil && !refused {
		return // 잠금과 무관한 실패(취소 등)는 대기 축이 아니다
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.m == nil {
		l.m = map[LockSpace]*LockWait{}
	}
	w := l.m[space]
	if w == nil {
		w = &LockWait{}
		l.m[space] = w
	}
	if refused {
		w.NotAcquired++
		return
	}
	w.Observe(d.Seconds())
}

// DBStats 는 지금까지의 계측 사본이다.
func (s *Store) DBStats() DBStats {
	out := DBStats{Engine: s.db.eng.String(), Locks: map[LockSpace]LockWait{}}
	s.locks.mu.Lock()
	for _, sp := range LockSpaces() {
		if w := s.locks.m[sp]; w != nil {
			out.Locks[sp] = *w
		} else {
			out.Locks[sp] = LockWait{}
		}
	}
	s.locks.mu.Unlock()
	out.Begins = map[string]LockWait{}
	s.begins.mu.Lock()
	for _, k := range TxKinds() {
		if w := s.begins.m[k]; w != nil {
			out.Begins[k] = *w
		} else {
			out.Begins[k] = LockWait{}
		}
	}
	s.begins.mu.Unlock()
	st := s.db.raw.Stats()
	out.PoolWaits, out.PoolWaitSeconds = st.WaitCount, st.WaitDuration.Seconds()
	return out
}
