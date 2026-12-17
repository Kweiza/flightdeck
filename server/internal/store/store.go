// Package store 는 flightdeck 의 저장 계층이다. 원장은 Postgres 이고, SQLite 원장은 이관 원본으로 읽기만 한다(importsqlite.go).
//
// 정본은 pg/001_baseline.sql 과 그 위 증분(pg.Steps)이고 이 패키지는 그 위의 얇은 접근층이다.
// 엔진이 갈리는 자리는 engine.go(열기 · 트랜잭션 시작 · 자리표시)와 constraint.go(오류 번역)뿐이다. 스키마의 제약이
// 실제로 났던 사고를 막으므로, 여기서 **제약을 미리 흉내 내 판정하지 않는다** —
// 예를 들어 자원 배타는 부분 유니크 인덱스가 지키고, 이 코드는 그 위반을 받아
// 점유자를 담은 오류로 옮길 뿐이다. 앱에서 먼저 조회해 판정하면 그 사이에 남이 잡는다.
//
// 판정이 필요한 자리는 전부 **순수 함수**로 빼고 시험이 그 함수를 직접 부른다
// (PlanMigration·UpgradeSteps·JudgeClaim·JudgeSQLState·ValidateSnapshot·
// ValidateHolder·ValidateFinish·ValidateIdemRecord).
// 판정이 함수 본문에 흩어지면 시험이 그 로직의 사본을 단정하게 되고, 그러면 변이가 조용히 샌다.
// 그리고 다중 조건은 불리언이 아니라 **사유**를 돌려준다 — 사유가 없으면
// "조건 A 때문에 탈락"과 "이 축을 아예 안 본다"가 구분되지 않는다.
package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log/slog"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	_ "modernc.org/sqlite" // 순수 Go 드라이버. CGO_ENABLED=0 에서 돌아야 한다

	"github.com/kweiza/flightdeck/internal/auth"
	"github.com/kweiza/flightdeck/internal/model"
	"github.com/kweiza/flightdeck/internal/store/pg"
)

// SchemaVersion 은 **이 바이너리가 아는** 스키마 버전이다. Postgres 기준선 위 pgMigrations 로 닿는다.
// DB 가 이보다 높으면 연다는 것 자체가 조용히 망가지는 경로이므로 거절한다.
const SchemaVersion = 50

// Migration 은 증분 하나다.
type Migration struct {
	To   int    // 적용 뒤의 버전
	Name string // 로그에 남길 이름
	SQL  string
	// base 는 빈 DB 에 까는 Postgres 기준선 단(pgBaseline)이다. 증분과 셋이 다르다: 앞선 판 대신 빈 DB 인지를 다시 재고,
	// 역할은 SQL 이 스스로 바꿔 타며(준비는 접속한 초사용자로 돌아야 한다), 판을 적기 전에 로케일 관문을 잰다(pg_trgm 이
	// 이 단 안에서 생긴다). stepBody 가 이것으로 가른다.
	base bool
}

// pgBaseline 은 빈 Postgres DB 에 까는 기준선 단이다. 준비(초사용자) · 기준선(소유 역할) · 판 행이 한 트랜잭션이다 -
// 도중에 끊기면 통째로 되감겨 빈 DB 로 남는다. 기준선은 SQLite 18판을 접어 넣은 것이다(pg/schema.go).
var pgBaseline = Migration{To: pg.BaselineVersion, Name: "Postgres 기준선(준비 · 표 · 권한)", SQL: pg.Fresh(), base: true}

// pgMigrations 는 Postgres 기준선 위에 순서대로 얹는 증분이다. 목록의 정본은 pg.Steps 다 - 시험 원판(storetest)이 같은
// 목록을 싣는다(store 를 import 못 하므로 목록이 pg 에 산다). 한 단이 한 트랜잭션이고 소유 역할로 돈다(engine.stepRole).
var pgMigrations = pgStepMigrations(pg.Steps)

// pgStepMigrations 는 pg 의 증분 목록을 이전 실행기의 단으로 옮긴다. 순수 함수다.
func pgStepMigrations(steps []pg.Step) []Migration {
	out := make([]Migration, 0, len(steps))
	for _, st := range steps {
		out = append(out, Migration{To: st.To, Name: st.Name, SQL: st.SQL})
	}
	return out
}

// timeLayout 은 저장용 시각 표기다.
//
// time.RFC3339Nano 를 쓰면 안 된다 — 소수부의 뒤 0을 잘라 내므로 **길이가 흔들리고**,
// 그러면 사전순 정렬이 시간순과 어긋난다("…:05Z" 의 'Z'(0x5A) 가 "…:05.5Z" 의 '.'(0x2E)보다 크다).
// 스키마 주석이 "정렬이 사전순과 일치한다"를 전제하므로 폭 고정이 필수다. 받는 곳의 seen_at 은 응답에도 이 꼴로 나간다(model.StampLayout).
const timeLayout = model.StampLayout

// ─────────────────────────────────────────────────────────────────────────────
// 오류
// ─────────────────────────────────────────────────────────────────────────────

// ErrNotFound 는 조회 대상이 없을 때의 표식이다. errors.Is 로 판별한다.
var ErrNotFound = errors.New("없다")

// ─────────────────────────────────────────────────────────────────────────────
// Store · Tx
// ─────────────────────────────────────────────────────────────────────────────

// Reader 는 읽기만 하는 면이다. ReadTx 의 클로저가 받는다 - 쓰기 문장(ExecContext)이 타입에 없다.
// 결과(*rowSet · *row)는 *sql.Rows · *sql.Row 처럼 읽는다. 드라이버 오류를 store 경계에서 옮기는 감싸개다(engine.go).
type Reader interface {
	QueryContext(ctx context.Context, q string, args ...any) (*rowSet, error)
	QueryRowContext(ctx context.Context, q string, args ...any) *row
}

// catalogReader 는 엔진을 아는 읽기 면이다 - 판 재기(readMigrationState)처럼 엔진마다 문장이 다른 읽기가 받는다(이관 원본
// SQLite · 원장 Postgres). dbtx 와 실행기 세션이 만족한다.
type catalogReader interface {
	Reader
	dialect() engine
}

// dbtx 는 단발 핸들(conn)과 트랜잭션(txConn)이 함께 만족하는 최소 면이다.
// 질의 구현을 한 벌로 두기 위한 것이다 — 두 벌이 되면 트랜잭션 경로와 단발 경로가 표류한다.
type dbtx interface {
	Reader
	ExecContext(ctx context.Context, q string, args ...any) (sql.Result, error)
	dialect() engine
}

// Store 는 열린 DB 하나다.
type Store struct {
	db *conn
	// path 는 SQLite 파일 경로다. Postgres 면 접속 세부 없는 표시값(Target.Shown)이다(로그 · 오류에 실린다).
	path  string
	log   *slog.Logger
	locks lockMeter
	// begins 는 트랜잭션 시작(BeginTx = 연결 받기 + BEGIN 왕복)의 시간 기록이다(종류별). 풀 대기의 위 경계다.
	begins beginMeter
	// listeners 는 커밋 뒤 신호 · 끝 보류를 받는 쪽이다(stream.go 의 OnCommit · OnPrepare).
	listeners commitListeners
	// roleGen 은 역할 바꾸기의 세대 셈이다(CredentialEnd.Gen) - 전역 쓰기 잠금 안에서만 올리므로 커밋 순서다. 프로세스마다 0 에서 시작한다
	// (세대를 맞대는 허브도 같은 프로세스의 메모리다).
	roleGen atomic.Int64
	// pgLim 은 Postgres 연결에 건 상한이다(openPGWith). SQLite 는 0 값이다.
	pgLim pgLimits

	// claimGap 은 시험의 끼움 자리다: ClaimItem 의 점유자 확인과 선점 쓰기 사이에 같은 트랜잭션으로 불린다. 운영은
	// nil 이다. 쓰기가 한 줄로 서는 동안은 그 틈에 남이 못 끼므로, 0행 경로(claimTakenMeanwhile)를 ClaimItem 호출로
	// 재현할 길이 이것뿐이다.
	claimGap func(*Tx) error
	// snapshotGap 은 시험의 끼움 자리다: ItemSnapshot 이 항목을 읽은 뒤 나머지 축을 읽기 전에, SubprojectSnapshot 이 정의를 읽은 뒤
	// 개정 머리를 읽기 전에 불린다(운영은 nil). 그 틈에 다른 연결이 커밋한 쓰기가 이 스냅숏에 안 섞이는지(한 시점) 재는 길이 이것뿐이다.
	snapshotGap func()
	// healthFault 는 시험의 끼움 자리다: 건강 재료 읽기(readHealth)의 단계가 끝날 때 불려 참이면 그 자리에서 진짜 질의 실패를 낸다
	// (운영은 nil). 건강 전용 질의의 실패가 스냅숏의 앞 축을 안 죽이는지 재는 길이 이것뿐이다.
	healthFault func(stage string) bool
	// asideFault 는 시험의 끼움 자리다: 보조 축 읽기(readAside - ItemSnapshot 의 가족 · 갈래)가 끝날 때 축 이름으로 불려 참이면 그
	// 저장점 안에서 진짜 질의 실패를 낸다(운영은 nil). 한 축의 질의 실패가 다른 축과 앞 축을 안 죽이는지 재는 길이 이것뿐이다.
	asideFault func(axis string) bool
	// closeFault 는 시험의 끼움 자리다: 마지막 자식 판정(closeTurn)의 셈 뒤 · 꼬리 읽기(ParentTurnOf)에서 단계 이름으로 불려 참이면 그
	// 자리에서 진짜 질의 실패를 낸다(운영은 nil). 전이 셈의 실패가 닫힘까지 롤백하는지, 저장점에 가둔 꼬리 읽기의 실패를 부른 쪽이
	// 흡수하면 저장점 밖이 안 죽는지 재는 길이 이것뿐이다.
	closeFault func(stage string) bool
	// notifyFault 는 시험의 끼움 자리다: 알림 쓰기(Tx.Notify)의 첫 대상 행 뒤에서 단계 이름으로 불려 참이면 진짜 질의 실패를 낸다(운영은
	// nil). 알림 · 대상 · 그 동작의 쓰기가 함께 되감기는지 재는 길이 이것뿐이다.
	notifyFault func(stage string) bool
	// healthSlow 는 시험의 끼움 자리다: 건강 재료 읽기의 단계 문장이 그 단계가 돌려준 만큼 걸린 것처럼, 그 문장 앞에서 건 상한 아래에
	// pg_sleep 을 끼운다(운영은 nil). 문장마다 남은 몫을 다시 걸지 않으면 합계가 예산을 넘는 것을 재는 길이 이것뿐이다.
	healthSlow func(stage string) time.Duration
	// healthClock 은 시험의 끼움 자리다: 건강 문장의 남은 몫을 잴 때 time.Now 대신 불린다(at - 그 SET 의 이름 · healthClockStatement,
	// 운영은 nil). SET 응답이 늦어 기한이 지난 것을 시간 대기 없이 꾸미는 길이 이것뿐이다.
	healthClock func(at string) time.Time
	// commitFault 는 시험의 끼움 자리다: 커밋이 **성공한 뒤** 불려 오류를 내면 그 커밋을 「보냈는데 답을 못 받았다」로 꾸민다(운영은 nil).
	// 커밋 결과 불명 갈래(끊기는 보수적으로 · 깨움은 헛깨움)를 재는 길이 이것뿐이다.
	commitFault func() error
	// attGate 는 첨부 관문이다(SetAttachmentGate).
	attGate atomic.Pointer[func() string]
}

// SetCommitFault 는 commitFault 를 단다(nil 이면 뗀다) - 다른 꾸러미의 시험이 커밋 결과 불명 갈래(첨부 바이트를 두는 길 등)를 꾸미는
// 자리다. 운영은 부르지 않는다. 쓰기가 없는 동안에만 바꾼다(잠그지 않는다).
func (s *Store) SetCommitFault(fn func() error) { s.commitFault = fn }

// SetAttachmentGate 는 첨부 관문을 단다: gate 가 빈 글이 아닌 까닭 코드를 내는 동안 본문의 att: 줄은 참조가 안 되고 거절 결과
// (RefStoreUnavailable)로 간다 - 볼륨이 멈춘 서버가 읽을 수 없는 첨부를 더 잇지 않게. 첨부 자리를 정한 서버(service.OpenAttachments)가
// 단다. 달지 않으면 원장만으로 참조를 채운다.
func (s *Store) SetAttachmentGate(gate func() string) { s.attGate.Store(&gate) }

// attachmentStop 은 첨부 관문의 지금 까닭 코드다(빈 글이면 참조를 채운다).
func (s *Store) attachmentStop() string {
	if g := s.attGate.Load(); g != nil && *g != nil {
		return (*g)()
	}
	return ""
}

// Tx 는 진행 중인 쓰기 트랜잭션이다.
//
// ★ **직렬성: DB 전체에서 쓰기 트랜잭션 하나씩이다**(engine.go 의 begin). READ COMMITTED 로 열고 첫 문장으로 전역
// 트랜잭션 advisory 잠금(globalLockKey)을 잡는다. 잠금은 커밋 · 롤백과 함께 풀린다. 잠금을 받은 뒤의 문장마다 새 스냅숏이라
// 앞 쓰기의 커밋이 보인다 - 그래서 「미선점 확인 → 삽입 사이에 창이 없다」 같은 클로저들의 정당화가 옛 SQLite 판(BEGIN
// IMMEDIATE)과 같이 선다. 잠금 대기 상한은 연결의 lock_timeout(lockTimeout)이다. 재시도는 없다.
//
// ★ **오류의 뜻.** 한 문장이 실패하면 Postgres 는 트랜잭션 전체를 버리고(25P02) 뒤 문장과 커밋이 다 실패한다. 클로저 안에서
// DB 오류를 받고 이어 가면 그 트랜잭션은 커밋되지 않는다 - runTx 가 그것을 TxFault(FaultAborted)로 낸다.
// 오류를 받고 이어 가야 하는 자리는 둘 중 하나로 쓴다(savepoint_guard_test.go 가 소스로 잠근다):
//   - 오류 자체를 안 만든다: 흡수할 것이 그 문장의 유니크 충돌 하나뿐이면 `INSERT … ON CONFLICT DO NOTHING RETURNING`(insertUnlessTaken).
//   - 오류를 저장점 안에 가둔다: 흡수할 오류가 남의 메서드 안에서 나거나 종류를 가려 받아야 하면 Savepoint. 읽는 면(Reader)만
//     받은 함수의 곁 읽기는 ContainRead(같은 저장점)다.
//
// 읽기 전용 작업은 Tx 를 안 거친다 - 거치면 전역 잠금을 잡아 서로 직렬화된다. Store 의 조회 메서드가 s.db 로 바로 질의하고,
// 여러 질의가 한 시점을 봐야 하는 읽기는 ReadTx 다.
//
// 중첩 트랜잭션은 지원하지 않는다. 트랜잭션 안의 저장점(Savepoint)은 오류를 가두는 데만 쓴다.
type Tx struct {
	tx  *txConn
	ctx context.Context
	s   *Store

	// deferred 는 이 트랜잭션 안에서 남기려 한 계측 이벤트다.
	//
	// 트랜잭션 안에서 별도 커넥션으로 곧장 쓰면 **교착한다** — DSN 에 `_txlock=immediate` 가
	// 걸려 있어 BEGIN 시점부터 쓰기 잠금을 쥐므로, 같은 파일에 다른 커넥션으로 INSERT 하면
	// busy_timeout 을 통째로 기다린 뒤 SQLITE_BUSY 로 실패한다(실측 4.5초, 기록 0건).
	// 그러면 이벤트를 남길 가장 자연스러운 자리(원자화된 finish 같은 트랜잭션 안)에서
	// 계측이 **구조적으로 항상 0**이 되고, "0에 수렴하면 위험 신호"라는 §10 의 지표가
	// 거짓 양성이 된다.
	//
	// 그렇다고 같은 트랜잭션에 얹으면 롤백 때 함께 사라진다 — "무엇을 시도했다 실패했나"가
	// 감사 원장의 존재 이유이므로 그것도 안 된다.
	//
	// 그래서 버퍼에 모아 **커밋·롤백이 끝난 뒤** 별도 커넥션으로 흘린다. 두 성질을 다 지킨다.
	deferred []pendingEvent

	// wake · ends · plan · planMachines 는 커밋 뒤 신호의 재료다(stream.go): 알림 대상을 넣은 계정, 끝낸 자격증명, 계획을 다시 잴 계정,
	// 새 planned 를 쓴 기기. streamsCut 은 그 신호로 끊긴 스트림 수다.
	wake         map[string]struct{}
	ends         []CredentialEnd
	plan         map[string]struct{}
	planMachines map[string]struct{}
	streamsCut   int
	// settles 는 COMMIT 직전에 건 끝 보류의 풀기다(prepare) - 결말이 정해진 뒤 finish 가 한 번 부른다.
	settles []func()
	// attRefs 는 이 Tx 의 참조 채우기 결과다(attachment.go) - 커밋되면 ctx 의 모음(WithAttachmentReport)으로 옮긴다.
	attRefs *AttachmentRefReport
	// uncertain 은 결말이 커밋 결과 불명이었는가다(finish 가 적는다 - TxSettled 가 읽는다).
	uncertain bool
	// attActor 는 att: 줄을 처리한 이 Tx 의 지금 주체다(attachment.go 의 attachActor - Tx 마다 한 번 읽는다).
	attActor *auth.Principal
}

type pendingEvent struct {
	kind      string
	project   string
	sessionID string
	payload   any
}

// LogEvent 는 트랜잭션이 끝난 뒤에 남길 계측 이벤트를 예약한다.
//
// **트랜잭션 안에서는 반드시 이것을 쓴다.** `Store.LogEvent` 를 그대로 부르면 교착한다 - 이벤트 추가도
// 같은 전역 잠금을 잡으므로(event.go), 자기가 쥔 잠금을 잠금 대기 상한까지 기다리다 죽는다(두 엔진 다).
// 롤백돼도 남는다 — 실패한 시도가 원장에서 사라지면 그 실패를 나중에 셀 수 없다.
func (t *Tx) LogEvent(kind, project, sessionID string, payload any) {
	t.deferred = append(t.deferred, pendingEvent{kind, project, sessionID, payload})
}

// DiscardReserved 는 지금까지 예약한 계측 이벤트(LogEvent)를 버린다 - 이 트랜잭션이 **쓰기 전의 거절**(잠금 안 재인가 · 쓰는 쪽 관문)로
// 끝날 때만 부른다. 거절은 시도가 아니라 「아무것도 안 했다」이므로 원장 변화가 종류 불문 0 이어야 한다(add 가 거절을 예약 앞에서 끝내는
// 것과 같은 결말). 예약 뒤에야 날 수 있는 거절(묶음 중간의 부모 쓰기 관문)이 있는 쓰기가 이것으로 그 결말을 맞춘다. 같은 트랜잭션의
// INSERT(insertEvent)는 롤백이 지운다.
func (t *Tx) DiscardReserved() { t.deferred = nil }

// Savepoint 는 fn 을 이 트랜잭션 안의 저장점에서 돌린다. fn 이 오류를 내면 저장점까지 되돌리고 그 오류를 그대로
// 낸다 - 트랜잭션은 살아 있어 뒤 문장과 커밋이 그대로 돈다. fn 이 성공하면 저장점을 풀고 쓴 것은 남긴다.
//
// ★ Tx 안에서 DB 오류를 받고 같은 Tx 로 이어 가는 자리는 반드시 이 안에서 부른다(Tx 주석의 「오류의 뜻」).
// Postgres 는 문장 하나가 실패하면 트랜잭션 전체를 버린다(25P02) - 저장점 없이 오류를 삼키면 앞서 쓴 것까지
// 커밋되지 않는다. SQLite 도 SAVEPOINT 를 같은 뜻으로 지원하므로 엔진 분기가 없다.
//
// ★ 되돌리기는 fn 전체다. fn 이 문장 둘을 쓰고 둘째에서 실패하면 첫째도 되돌아간다 - 반쯤 쓴 것을 남기지 않는다.
// 예약 이벤트(t.LogEvent)는 되돌리지 않는다 - 시도의 기록이라 트랜잭션 버퍼에 그대로 남는다.
//
// ★ 저장점을 만들거나 되돌리거나 풀지 못하면 fn 의 오류 대신 *SavepointError 를 내고 트랜잭션을 망가진 것으로
// 표시한다(그 뒤 문장과 커밋은 거절된다). 그 오류는 흡수하면 안 된다 - fn 의 오류(중복 · 없음)로 읽히지 않게
// 품지 않는다. fn 이 패닉해도 저장점까지 되돌린 뒤 패닉을 그대로 올린다 - 부른 쪽이 같은 트랜잭션에서 recover 하고
// 커밋하면 패닉 전에 쓴 것이 함께 커밋되기 때문이다.
//
// 흡수는 의도한 오류만 한다: 저장점 안에서 받은 오류라도 Unabsorbable 이면 위로 올린다.
//
// fn 은 같은 *Tx 를 받는다. 저장점은 중첩해도 된다(이름에 번호가 붙고, 되돌리기 · 풀기는 늘 가장 안쪽부터다).
func (t *Tx) Savepoint(fn func(*Tx) error) error {
	return t.tx.savepoint(t.ctx, func(*txConn) error { return fn(t) })
}

// savepoint 는 저장점의 몸이다 - Tx.Savepoint 와 곁 읽기 가두기(ContainRead)가 이 하나를 지난다(규칙은 Tx.Savepoint 주석).
// 읽기 트랜잭션(ReadTx)과 쓰기 트랜잭션의 읽는 면(Tx.Reader)도 같은 *txConn 이라, 읽는 면만 받은 함수도 저장점을 연다.
func (c *txConn) savepoint(ctx context.Context, fn func(*txConn) error) error {
	c.savepoints++
	name := "fd_sp_" + strconv.Itoa(c.savepoints)
	if _, err := c.ExecContext(ctx, "SAVEPOINT "+name); err != nil {
		return c.savepointBroke(name, "만들기", nil, err)
	}
	mark := c.cells.mark()
	returned := false
	defer func() {
		if !returned {
			_ = c.undoSavepoint(ctx, name, mark, errors.New("패닉"))
		}
	}()
	err := fn(c)
	returned = true
	if err != nil {
		if uerr := c.undoSavepoint(ctx, name, mark, err); uerr != nil {
			return uerr
		}
		return err
	}
	if _, rerr := c.ExecContext(ctx, "RELEASE SAVEPOINT "+name); rerr != nil {
		return c.savepointBroke(name, "풀기", nil, rerr)
	}
	return nil
}

// SavepointValue 는 값을 돌려주는 fn 을 저장점 안에서 부르는 Savepoint 다(읽기를 저장점에 가둘 때의 꼴).
// fn 이 오류를 내면 값은 영값이다.
func SavepointValue[T any](t *Tx, fn func(*Tx) (T, error)) (T, error) {
	var v T
	err := t.Savepoint(func(sp *Tx) error {
		var err error
		v, err = fn(sp)
		return err
	})
	if err != nil {
		var zero T
		return zero, err
	}
	return v, nil
}

// AsideValue 는 쓰기 Tx 의 곁 읽기 fn(계측 · 표시 - 업무 판정의 재료가 아닌 읽기)을 저장점에 가둬 돌린다. 결말은 ContainRead 와 같은 규칙
// (asideOutcome)이다: 그 읽기만의 실패(드라이버 오류 · 문장 시한 · 값 해석 포함)면 axisErr 이고 트랜잭션은 살아 업무를 그대로 잇는다. 저장점을
// 정리하지 못했거나(*SavepointError) ctx 가 끝났으면 err 다 - 흡수하면 뒤 문장이 다른 까닭으로 실패한다. 둘 다 아니면 v 가 값이다.
//
// ★ 업무 판정의 재료를 이것으로 읽지 않는다. 판정 재료의 읽기 실패는 그 쓰기의 실패다(SavepointValue + Unabsorbable 의 자리).
func AsideValue[T any](t *Tx, axis string, fn func(*Tx) (T, error)) (v T, axisErr, err error) {
	v, ferr := SavepointValue(t, fn)
	axisErr, err = asideOutcome(t.ctx, axis, ferr)
	return v, axisErr, err
}

// undoSavepoint 는 저장점까지 되돌리고 푼다. ROLLBACK TO 는 저장점을 남기므로, 안 풀면 같은 트랜잭션 안에 쌓인다. 저장점 안의
// 문장이 남긴 원장 칸 관문의 바꿔 넣기(mark 뒤의 것)도 버린다 - 원장에서 사라진 쓰기다.
func (c *txConn) undoSavepoint(ctx context.Context, name string, mark int, cause error) error {
	if _, err := c.ExecContext(ctx, "ROLLBACK TO SAVEPOINT "+name); err != nil {
		return c.savepointBroke(name, "되돌리기", cause, err)
	}
	c.cells.undo(mark)
	if _, err := c.ExecContext(ctx, "RELEASE SAVEPOINT "+name); err != nil {
		return c.savepointBroke(name, "풀기", cause, err)
	}
	return nil
}

// savepointBroke 는 저장점 정리 실패를 *SavepointError 로 내고 트랜잭션을 망가진 것으로 표시한다.
func (c *txConn) savepointBroke(name, step string, cause, err error) error {
	e := &SavepointError{Name: name, Step: step, Err: err}
	if cause != nil {
		e.Cause = cause.Error()
	}
	c.poison(e)
	return e
}

// ContainRead 는 읽는 면 r 의 곁 읽기 fn 을 저장점(txConn.savepoint - 저장점 규칙은 그 하나다)에 가둬 돌린다 - 곁 읽기의 실패가
// r 의 트랜잭션을 버리지 않게(PG 는 문장 하나가 실패하면 뒤 문장과 커밋을 다 거절한다, 25P02). 쓰기 트랜잭션의 읽는 면(Tx.Reader)에서
// 곁 읽기 뒤에 쓰기가 이어지는 자리(초인종 계획기의 갈래 재료)가 받는다. 결말은 axis 이름으로 readAside 와 같은 규칙(asideOutcome)으로
// 가른다. r 이 트랜잭션이 아니면(단발 조회) 버려질 트랜잭션이 없어 fn 을 그대로 돌리고 같은 규칙으로 가른다.
func ContainRead(ctx context.Context, r Reader, axis string, fn func(Reader) error) (axisErr, err error) {
	c, ok := r.(*txConn)
	if !ok {
		return asideOutcome(ctx, axis, fn(r))
	}
	return asideOutcome(ctx, axis, c.savepoint(ctx, func(c *txConn) error { return fn(c) }))
}

// asideOutcome 은 저장점에 가둔 곁 읽기의 결말 ferr 를 가른다: 그 읽기만의 실패면 axisErr 다(트랜잭션은 산다). 저장점을 만들거나
// 되돌리거나 풀지 못했으면(*SavepointError - 트랜잭션은 망가진 것으로 표시된다) 또는 ctx 가 끝났으면 트랜잭션 전체의 오류(err)다 -
// 흡수하면 뒤 문장이 다른 까닭으로 실패한다.
func asideOutcome(ctx context.Context, axis string, ferr error) (axisErr, err error) {
	if ferr == nil {
		return nil, nil
	}
	if spe := (*SavepointError)(nil); errors.As(ferr, &spe) {
		return nil, fmt.Errorf("보조 조회(%s): %w", axis, ferr)
	}
	if cerr := ctx.Err(); cerr != nil {
		return nil, cerr
	}
	return ferr, nil
}

// SavepointError 는 저장점을 만들거나 되돌리거나 풀지 못한 것이다. 그 뒤로는 트랜잭션이 어디까지 살아 있는지 모른다 -
// SQLite 는 바깥 트랜잭션이 사라진 연결에서 뒤 문장을 자동 커밋으로 돌린다. 그래서 이것이 나면 그 트랜잭션은 문장 ·
// 커밋을 더 받지 않는다(txConn.broken).
//
// ★ fn 의 오류를 품지 않는다(Unwrap 은 실패한 저장점 문장의 오류다). 품으면 errors.Is · As 가 그것을 중복 · 없음으로
// 읽어 부른 쪽이 흡수하고 이어 간다. fn 의 오류는 문구(Cause)로만 싣는다.
type SavepointError struct {
	Name  string // 저장점 이름
	Step  string // 실패한 단계: 만들기 · 되돌리기 · 풀기
	Cause string // fn 이 낸 오류의 문구. fn 이 성공했거나 안 돌았으면 빈 값
	Err   error
}

func (e *SavepointError) Error() string {
	msg := fmt.Sprintf("저장점 %s %s 실패 - 이 트랜잭션은 더 쓸 수 없다: %v", e.Name, e.Step, e.Err)
	if e.Cause != "" {
		msg += " (저장점 안의 오류: " + e.Cause + ")"
	}
	return msg
}

func (e *SavepointError) Unwrap() error { return e.Err }

// insertUnlessTaken 은 `INSERT …` 한 문장에 `ON CONFLICT <liveKey> DO NOTHING RETURNING id` 를 붙여 돌린다.
// liveKey 의 부분 유니크 인덱스에 막혀 안 들어갔으면 inserted 가 거짓이고 오류는 없다 - 트랜잭션은 멀쩡하다(Tx 주석의
// 「오류의 뜻」). 다른 위반(PK 등 다른 유니크 · FK · CHECK · NOT NULL)은 그대로 오류로 온다.
//
// liveKey 는 「살아 있는 것은 하나」를 지키는 부분 유니크 인덱스의 정의 그대로다(칸과 WHERE). 두 엔진 모두 그 정의와
// 맞는 인덱스가 없으면 문장을 거절하므로(42P10 · SQLite 의 「ON CONFLICT clause does not match」) 어긋나면 시험이 잡는다.
func (t *Tx) insertUnlessTaken(insert, liveKey string, args ...any) (id int64, inserted bool, err error) {
	err = t.tx.QueryRowContext(t.ctx, unlessTaken(insert, liveKey), args...).Scan(&id)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, false, nil
	}
	return id, err == nil, err
}

// unlessTaken 은 insertUnlessTaken 이 보내는 완성문이다. 이어 붙여 짓는 문장이라 원장 칸 관문의 꼴 시험이 이것으로 완성문을 잰다.
func unlessTaken(insert, liveKey string) string {
	return insert + `
		ON CONFLICT ` + liveKey + ` DO NOTHING
		RETURNING id`
}

// Open 은 DB 를 연다. **마이그레이션을 적용하지 않는다**(설계 §7 처방 ①).
//
// 스키마가 이 바이너리와 안 맞으면 거절하고 `fd migrate` 를 가리킨다. 적용은 그 명령의 일이다.
func Open(path string) (*Store, error) {
	return OpenWithLogger(path, slog.Default())
}

// OpenWithLogger 는 Open 에 로거를 주입한다.
//
// path 는 Postgres 접속 URL(postgres://…)이다. 원장에 붙은 뒤 판 재기(planOpen)를 지나야 연다 - 판이 이 바이너리와
// 같고 DB 로케일이 관문을 지나야 한다(기동 검사). 접속 URL 이 아니면(SQLite 파일) 붙기 전에 선다(SQLiteLedgerRefusal) -
// sql.Open 은 없는 파일을 **만든다**. 가르는 것은 ParseTarget 이다.
func OpenWithLogger(path string, log *slog.Logger) (*Store, error) {
	if log == nil {
		log = slog.Default()
	}
	t := ParseTarget(path)
	if !t.Postgres() {
		return nil, SQLiteLedgerRefusal(path)
	}
	s, err := openPG(t, log, lockTimeout)
	if err != nil {
		return nil, err
	}
	// ★ 여기서 적용하지 않는 근거는 store.go 마이그레이션 절에 있다 — 옛 판단("적용을 떼면
	//   fail-open 훅이 안 올라간 DB 를 만난다")의 전제가 전수 실측에서 거짓이었다.
	plan, err := planOpen(context.Background(), s.db)
	switch {
	case err != nil:
		err = fmt.Errorf("DB 상태를 재지 못했다(%s): %w - %s", s.path, err, migrateHint)
	case plan.Action != MigrateNone:
		err = openRefusal(plan)
	}
	if err != nil {
		s.Close()
		return nil, err
	}
	return s, nil
}

// migrateHint 는 적용이 기동에서 분리됐다는 사실과 **다음에 칠 것**을 낸다. 순수 함수다.
//
// ★ rollbackHint 와 같은 규율이다: 절차가 실패한 그 자리에 다음 수가 있어야 한다.
// 이 문구가 없으면 거절은 "안 뜬다" 로만 보이고, 그 상태에서 운영자가 할 수 있는 것은
// 같은 바이너리를 다시 띄우는 것뿐이다 — 그것이 §7 이 크래시루프라 부른 모양이다.
//
// `--db` 에 실을 것이 없다 - 표시값(pgShown)은 접속 URL 이 아니고, 원문은 비밀번호를 품는다. 접속 계정은 서버 계정(앱
// 역할)이 아니라 초사용자나 소유 역할이어야 한다 - 증분은 소유 역할로 돌고(engine.stepRole), 빈 DB 의 준비는 역할을 만든다.
const migrateHint = "적용은 기동에서 분리돼 있다(설계 §7 ①) - 같은 원장에 초사용자나 소유 역할(" + pg.OwnerRole +
	")로 접속해 `fd migrate` 를 먼저 돌려라"

// openRefusal 은 Open 이 적용 없이 거절할 때의 사유다. 순수 함수다.
//
// ★ MigrateReject 를 가르는 이유: 그 갈래는 `fd migrate` 로 못 고친다(DB 가 이 바이너리보다
// 높거나 flightdeck 의 DB 가 아니다). 거기에 같은 처방을 붙이면 운영자가 고칠 수 없는 것을
// 고치려 들고, 그 시도가 다음 판올림 대상을 한 번 더 만진다.
func openRefusal(plan MigrationPlan) error {
	if plan.Action == MigrateNone {
		return nil
	}
	if plan.Action == MigrateReject {
		return fmt.Errorf("이 바이너리는 이 DB 를 아예 열지 않는다(스키마도 안 바꾼다): %s", plan.Reason)
	}
	return fmt.Errorf("스키마가 이 바이너리와 안 맞는다(%s): %s — %s", plan.Action, plan.Reason, migrateHint)
}

// OpenRefusal 은 기동(OpenWithLogger)이 계획 plan 의 원장을 거절할 사유다. none 이면 nil 이다. fd selfcheck 가 기동과 같은
// 판정 · 같은 처방을 내려고 쓴다 - 거절 갈래(reject)와 `fd migrate` 로 고칠 갈래(apply · upgrade)의 문구가 한 벌이다.
func OpenRefusal(plan MigrationPlan) error { return openRefusal(plan) }

// sqliteURI 는 SQLite 파일 path 를 q 와 함께 여는 URI 접속 문자열(file:<경로>?<q>)이다. 읽기만 하는 두 길(이관 원본
// importSourceDSN · 판 재기 probeDSN)이 이 하나로 짓는다.
//
// ★ 경로의 %, ?, # 를 인코딩한다. 드라이버는 file: 접속 문자열을 URI 로 열고(SQLITE_OPEN_URI), SQLite 는 URI 경로의 %XX 를
// 풀고 ? 와 # 에서 경로를 끊는다. 그대로 두면 `fd%20copy.db` 가 `fd copy.db` 를 열고(없으면 만든다), `a#b.db` 가 `a` 를
// 연다. 그 셋 말고는 SQLite 가 경로에서 손대는 글자가 없어 그대로 둔다(Windows 의 \ · 드라이브 글자도 그대로다).
func sqliteURI(path string, q url.Values) string {
	return "file:" + sqlitePath.Replace(path) + "?" + q.Encode()
}

var sqlitePath = strings.NewReplacer("%", "%25", "?", "%3f", "#", "%23")

// busyTimeoutMS 는 이관 원본을 읽는 SQLite 연결의 busy_timeout pragma 값(밀리초)이다. 원장(Postgres)의 lock_timeout 과 같은 상한이다.
var busyTimeoutMS = millis(lockTimeout)

// ledgerWantPragmas 는 이관 원본 DSN(importSourceDSN · ledgerQuery)이 요청한 pragma 와 기대값이다.
//
// ★ journal_mode 가 없는 것이 요점이다. ledgerQuery 는 그것을 **일부러 요청하지 않는다**
// (파일을 바꿀 수 있는 유일한 pragma 라서다). 요청하지 않은 것을 되읽어 요구하면,
// 롤백저널 DB 마다 원인과 무관한 진단이 나온다 —
// "DSN pragma 가 실제로 걸리지 않았다: journal_mode=delete(기대 wal)".
// 그 문구는 DSN 문법을 의심하라고 말하는데 DSN 은 애초에 결백하다. 거짓 진단이다.
//
// 이 갈래가 없던 동안은 옛 SQLite 원장 판의 ProbeMigration 이 파일을 WAL 로 바꿔 준 덕에
// 이 요구가 **우연히** 통과하고 있었다. 그 우연이 곧 결함이었다.
var ledgerWantPragmas = map[string]string{
	"busy_timeout": busyTimeoutMS,
	"foreign_keys": "1",
}

// CheckPragmasAgainst 는 되읽은 pragma 값들이 want 와 맞는지 판정한다.
//
// 불리언이 아니라 **어느 pragma 가 무슨 값이었는지**를 담은 오류를 돌려준다 —
// "안 걸렸다"만 알면 DSN 문법이 틀린 것인지 드라이버가 그 이름을 모르는 것인지 구분이 안 된다.
func CheckPragmasAgainst(want, got map[string]string) error {
	var bad []string
	for name, w := range want {
		g, ok := got[name]
		if !ok {
			bad = append(bad, fmt.Sprintf("%s=<읽지 못함>(기대 %s)", name, w))
			continue
		}
		if !strings.EqualFold(g, w) {
			bad = append(bad, fmt.Sprintf("%s=%s(기대 %s)", name, g, w))
		}
	}
	if len(bad) == 0 {
		return nil
	}
	// 정렬 없이 map 순회라 순서가 흔들리지만, 사유 전문이 목적이라 순서는 무의미하다.
	return fmt.Errorf("DSN pragma 가 실제로 걸리지 않았다: %s "+
		"— 드라이버가 모르는 pragma 이름을 조용히 무시하므로 DSN 문법을 확인하라", strings.Join(bad, ", "))
}

// readMigrationState 는 DB 의 스키마 상태를 읽는다. **순수 함수가 아니다** — 질의 셋을 던진다.
// 판정은 여기서 안 한다. 읽은 값을 PlanMigration(순수 함수)에 그대로 넘기는 것이 이 함수의 전부다.
//
// ★ Open 경로(마이그레이션 적용)와 검증 경로(ProbeMigration 읽기 전용)가 **같은 탐지를 쓴다**.
// 두 벌로 두면 한쪽만 고쳐져 실제 열기와 검증이 갈린다 — 낡은 탐지로 재기동을 승인하면
// 새 바이너리·새 DB 스키마가 실행 도중 맞지 않는 조용한 사고가 난다.
//
// ★ 엔진마다 다른 것은 카탈로그를 묻는 질의 둘뿐이다(engine.versionTableQuery · schemaObjectsQuery). 판정(PlanMigration)과
// 판 읽기는 한 벌이다 - 이전 실행기가 증분 트랜잭션 안에서 판을 다시 잴 때도 이것을 쓴다(stepReady).
func readMigrationState(ctx context.Context, db catalogReader) (hasTable bool, dbVersion, objects int, err error) {
	eng := db.dialect()
	// schema_version 테이블 존재 확인
	var n int
	if err := db.QueryRowContext(ctx, eng.versionTableQuery(), "schema_version").Scan(&n); err != nil {
		return false, 0, 0, fmt.Errorf("schema_version 테이블 존재 확인 실패: %w", err)
	}
	hasTable = n > 0

	// DB 버전 읽기
	if hasTable {
		var v sql.NullInt64
		if err := db.QueryRowContext(ctx, `SELECT MAX(version) FROM schema_version`).Scan(&v); err != nil {
			return false, 0, 0, fmt.Errorf("schema_version 읽기 실패: %w", err)
		}
		if v.Valid {
			dbVersion = int(v.Int64)
		}
	}

	// 객체 수 계산
	if err := db.QueryRowContext(ctx, eng.schemaObjectsQuery()).Scan(&objects); err != nil {
		return false, 0, 0, fmt.Errorf("스키마 객체 세기 실패: %w", err)
	}

	return hasTable, dbVersion, objects, nil
}

// planOpen 은 원장이 이 바이너리로 업무를 받아도 되는지 잰다 - 판(PlanMigration)과 DB 로케일(localeGate). 적용하지 않는다.
// 기동(OpenWithLogger)과 판 재기(ProbeMigration, fd selfcheck)가 두 엔진 모두 이 하나를 쓴다.
//
// ★ 로케일 거절은 MigrateReject 로 낸다. `fd migrate` 로 못 고치는 갈래(DB 를 새로 만들어 옮겨야 한다)라 openRefusal 이
// migrate 처방을 안 붙이고, selfcheck 가 「이 판으로 열면 거절된다」로 감시기의 재기동을 막는다. 읽기 실패는 오류다.
//
// ★ 빈 DB(MigrateApply)와 이미 거절인 판은 로케일을 안 잰다. 빈 DB 에는 아직 pg_trgm 이 없어 한글 trigram 을 잴 수
// 없다 - 이전 실행기가 기준선 단 안에서 잰다(stepBody). 그 갈래는 어차피 열리지 않는다.
func planOpen(ctx context.Context, q dbtx) (MigrationPlan, error) {
	hasTable, dbVersion, objects, err := readMigrationState(ctx, q)
	if err != nil {
		return MigrationPlan{}, err
	}
	plan := PlanMigration(hasTable, dbVersion, objects, SchemaVersion)
	if plan.Action == MigrateApply || plan.Action == MigrateReject {
		return plan, nil
	}
	// ★ 거절(*LocaleError)만 판정으로 바꾸고 읽기 실패는 그대로 낸다. 거절은 읽기가 다 성공한 뒤의 판정이라 q 가 트랜잭션이어도
	//   버려진 문장이 없다(savepoint_guard_test 의 도메인 오류 갈래).
	if err := localeGate(ctx, q); err != nil {
		var refusal *LocaleError
		if errors.As(err, &refusal) {
			return MigrationPlan{Action: MigrateReject, Reason: refusal.Error()}, nil
		}
		return MigrationPlan{}, err
	}
	return plan, nil
}

// verifyPragmas 는 want 에 적힌 pragma 만 되읽어 확인한다.
//
// ★ want 를 인자로 받는다. DSN 갈래마다 요청한 pragma 가 다르기 때문이다 —
// 요청하지 않은 pragma 를 확인하면 그 진단은 DSN 을 의심하라고 말하면서 거짓을 말한다
// (ledgerWantPragmas 주석 참고).
func (s *Store) verifyPragmas(ctx context.Context, want map[string]string) error {
	got := map[string]string{}
	for name := range want {
		var v string
		// pragma 이름은 상수 map 의 키라 주입 경로가 없다(사용자 입력이 닿지 않는다).
		if err := s.db.QueryRowContext(ctx, "PRAGMA "+name).Scan(&v); err != nil {
			return fmt.Errorf("PRAGMA %s 되읽기 실패: %w", name, err)
		}
		got[name] = v
	}
	return CheckPragmasAgainst(want, got)
}

// Close 는 DB 를 닫는다.
func (s *Store) Close() error { return s.db.Close() }

// Path 는 로그 · 출력에 실을 원장 자리다. SQLite 면 파일 경로, Postgres 면 접속 세부 없는 표시값(Target.Shown)이다.
func (s *Store) Path() string { return s.path }

// Postgres 는 이 원장이 Postgres 인가다. 참이면 Path 는 파일 경로가 아니다 - 파일 API(statfs · stat)에 넘기지 마라.
func (s *Store) Postgres() bool { return s.db.eng == enginePG }

// DB 는 저수준 핸들이다. 자리표시 감싸개를 안 지나므로 Postgres 에서는 `?` 질의가 안 돈다.
//
// ★ 시험 전용이다. store 밖 소스가 이것을 부르면 TestNoRawDatabaseOutsideStore 가 빨개진다 - 읽을 것이 필요하면
// store 에 접근자를 둔다. 접속 확인은 Ping 이다(날 핸들의 오류는 접속 문자열의 조각을 싣는다).
func (s *Store) DB() *sql.DB { return s.db.raw }

// ─────────────────────────────────────────────────────────────────────────────
// 트랜잭션 종류는 넷이다: Tx · ObsTx(runTx) · ReadTx · 실행기 세션 트랜잭션(sessionTx - 증분 적용 · SQLite 이관). 여는 자리는 engine.go 의
// begin 하나다(engine_test.go 가 소스로 잠근다).
// ─────────────────────────────────────────────────────────────────────────────

// Tx 는 fn 을 한 쓰기 트랜잭션 안에서 돌린다(전역 잠금). fn 이 오류를 내면 롤백하고 그 오류를 그대로 올린다.
func (s *Store) Tx(ctx context.Context, fn func(*Tx) error) error {
	_, err := s.txRun(ctx, fn)
	return err
}

// txRun 은 Tx 이고 끝난 트랜잭션을 함께 돌려준다 - 커밋 뒤 신호의 결과(streamsCut)를 응답에 싣는 쓰기(철회 · 끄기)가 읽는다.
func (s *Store) txRun(ctx context.Context, fn func(*Tx) error) (*Tx, error) {
	t := &Tx{ctx: ctx, s: s}
	err := s.runTx(ctx, txSpec{kind: txWrite}, func(tx *txConn) error {
		t.tx = tx
		return fn(t)
	}, t.prepare, t.finish)
	return t, err
}

// ObsTx 는 관측 적재 트랜잭션의 면이다. 클로저가 업무 *Tx 대신 이것을 받는다.
//
// ★ 타입으로 가르는 까닭: 관측 적재는 전역 잠금을 안 잡는다(Store.ObsTx). 업무 *Tx 를 넘기면 그 메서드
// (선점 · 세션 닫기처럼 업무 표를 쓰거나 이벤트를 곧장 넣는 것)를 관측 잠금만 쥔 채 부를 수 있고, 그러면 업무
// 표의 직렬성과 event.id 순서(= 커밋 순서)가 조용히 깨진다. ReadTx 가 Reader 를 받아 쓰기를 타입에서 빼는 것과
// 같은 방식이다. 관측 표에 쓰는 메서드는 관측 적재가 들어올 때 이 타입에만 붙인다 - 업무 메서드 · 이벤트 기록을
// 여기 붙이지 마라.
//
// ★ 클로저 안(과 거기서 부르는 ObsTx 메서드 · store 함수)에서 Store.Tx · ReadTx · ObsTx · LogEvent 를 부르지 마라. 이 트랜잭션이 연결
// 하나와 잠금(스키마 키 공유 · 관측 키 · 행)을 쥔 채 다른 연결을 기다리면 Go 안에서 두 연결이 서로를 기다리는 고리가 서고, DB 는 그 고리를
// 모르므로 lock_timeout 으로만 풀린다(풀 고갈까지 겹치면 더 길다). TestObsTxClosuresOpenNoOtherTransaction 이 소스로 잰다.
type ObsTx struct {
	tx  *txConn
	ctx context.Context
	// device · project 는 이 트랜잭션이 잠근 좌표다(관측 키 · 프로젝트 행). 관측 쓰기는 이 좌표에만 한다(observation.go).
	device, project string
}

// Ctx 는 이 트랜잭션이 물고 있는 컨텍스트다.
func (o *ObsTx) Ctx() context.Context { return o.ctx }

// ObsTx 는 관측 적재 트랜잭션이다. 전역 잠금이 아니라 스키마 키(공유)와 (기기, 저장소) 잠금을 잡는다 - 관측은 기기 × 저장소마다
// 잦게 오고, 관측 표 사이에는 선점 · 레인 같은 배타 불변식이 없어 업무 쓰기와 한 줄로 설 까닭이 없다.
// 같은 (기기, 저장소) 끼리만 한 줄로 선다. 저장소 정체가 따로 서기 전이라 저장소 = 프로젝트 키다.
//
// 클로저 앞에서 obsGate 를 지난다 - 판이 다르면 *ObsSchemaError, 프로젝트가 없으면 NotFound 로 아무것도 안 쓰고 끝난다.
func (s *Store) ObsTx(ctx context.Context, device, project string, fn func(*ObsTx) error) error {
	return s.runTx(ctx, txSpec{kind: txObs, device: device, repo: project}, func(tx *txConn) error {
		if err := s.obsGate(ctx, tx, project); err != nil {
			return err
		}
		return fn(&ObsTx{tx: tx, ctx: ctx, device: device, project: project})
	}, nil, nil)
}

// ObsSchemaError 는 관측 적재가 스키마 키를 받은 뒤 잰 원장 판이 이 바이너리의 판과 달라 아무것도 안 쓰고 끝난 것이다(닫힌 실패).
// 실행기가 판을 올리거나 내리는 동안 기다리던 관측 적재가 여기로 온다 - 옛 판 서버가 새 판 표를, 새 판 서버가 내림으로 사라진 표를
// 쓰지 않는다. 다시 보내면 판이 맞는 서버가 받는다(끝점은 503).
type ObsSchemaError struct {
	Ledger int // 원장의 판(판 행이 없으면 0)
	Binary int // 이 바이너리의 판(SchemaVersion)
}

func (e *ObsSchemaError) Error() string {
	return fmt.Sprintf("원장 판(%d)이 이 서버의 판(%d)과 달라 관측을 적재하지 않는다", e.Ledger, e.Binary)
}

// obsGate 는 관측 적재가 잠금 문장 뒤 · 클로저 앞에서 지나는 관문이다. 순서가 약속이다:
//
//  1. 원장 판을 스키마 키(공유)를 쥔 **뒤에** 읽는다. 쥔 동안은 실행기가 판을 못 바꾸므로 이 트랜잭션이 끝날 때까지 판이 그대로다.
//     잠금 앞에서 읽으면 기다리는 사이 바뀐 판을 못 본다.
//  2. 프로젝트 행을 FOR KEY SHARE 로 잡는다. 지우기(RemoveProject)는 셈 앞에 그 행을 FOR UPDATE 로 잡는다 - 지우기가 먼저면 여기서
//     기다렸다가 행이 없어 NotFound(쓰기 0), 관측이 먼저면 지우기가 이 커밋을 기다렸다가 그 자식까지 센다.
func (s *Store) obsGate(ctx context.Context, tx *txConn, project string) error {
	var v sql.NullInt64
	if err := tx.QueryRowContext(ctx, `SELECT MAX(version) FROM `+s.db.eng.versionTable()).Scan(&v); err != nil {
		return fmt.Errorf("관측 적재의 원장 판 읽기 실패: %w", err)
	}
	if !v.Valid || v.Int64 != SchemaVersion {
		return &ObsSchemaError{Ledger: int(v.Int64), Binary: SchemaVersion}
	}
	found, err := s.lockProjectRow(ctx, tx, project, projectRowRefer)
	if err != nil {
		return err
	}
	if !found {
		return notFound(NFProject, "", project)
	}
	return nil
}

// runTx 는 쓰기 트랜잭션 하나를 끝까지 돌린다(Tx · ObsTx 의 본체). body 가 트랜잭션 핸들을 받고, prepare 는 본문이 성공한 뒤 COMMIT 을
// 보내기 바로 앞에서 한 번 불린다(Tx 의 끝 보류, 없으면 nil - 망가진 Tx 는 COMMIT 을 안 보내므로 안 부른다),
// after 는 커밋 · 롤백이 끝난 뒤 그 결말(txOutcome - 커밋 · 확정 롤백 · 결과 불명)로 한 번 불린다(Tx 의 커밋 뒤 신호와 예약 이벤트
// 흘리기, 없으면 nil).
// 시작이 실패하면 body 도 after 도 안 불린다.
//
// 롤백 실패는 삼키지 않고 원래 오류에 합쳐 올린다 — 롤백이 실패하면 커넥션이 이상한 상태로
// 풀에 돌아가므로, 그 사실이 안 남으면 뒤따르는 무관한 실패의 원인을 영영 못 찾는다.
//
// 끝에서 오류를 한 번 옮긴다(asFault): 잠금 대기 초과 · 직렬화 실패 · 교착 · 버려진 트랜잭션은 *TxFault 로 나간다.
func (s *Store) runTx(ctx context.Context, sp txSpec, body func(*txConn) error, prepare func(), after func(txOutcome)) error {
	tx, err := s.begin(ctx, sp)
	if err != nil {
		return asFault(fmt.Errorf("트랜잭션 시작 실패: %w", err))
	}
	// 업무 쓰기는 모두 여기를 지난다 - 원장 칸 관문(cellgate.go)을 단다. 바꿔 넣은 칸은 커밋된 뒤에만 로그로 낸다.
	tx.cells = &cellGate{}
	// ★ 안전망: body 가 패닉하면 아래 커밋 · 롤백 어느 쪽에도 닿지 않는다. 그러면 연결과 잠금(Postgres 의
	//   전역 · 관측 advisory 잠금, SQLite 의 쓰기 잠금)이 ctx 가 끝날 때까지 남고, 끝나지 않는 ctx 면 영영 남아
	//   뒤 쓰기가 전부 잠금 대기 상한으로 죽는다. 이미 끝난 트랜잭션의 Rollback 은 sql.ErrTxDone 만 낸다.
	//   예약 이벤트는 여기서 흘리지 않는다(flushDeferred 의 ★).
	defer func() { _ = tx.Rollback() }()
	if after == nil {
		after = func(txOutcome) {}
	}
	// abort 는 실패한 트랜잭션을 끝낸다. **롤백이 먼저이고 예약 이벤트는 그 뒤다.** 예약 이벤트는 별도 연결로 같은
	// 전역 잠금을 잡고 쓰므로(Store.LogEvent), 이 트랜잭션이 열린 채 흘리면 자기 잠금을 잠금 대기 상한까지 기다리다
	// 기록을 잃는다. 커밋 거절 갈래가 그렇다 - 망가진 트랜잭션(txConn.broken)의 커밋은 드라이버에 안 가서 트랜잭션이
	// 열린 채 남는다. 롤백 뒤에 흘려야 실패한 시도가 원장에 남는다.
	abort := func(err error, o txOutcome) error {
		rbErr := tx.Rollback()
		after(o)
		if rbErr != nil && !errors.Is(rbErr, sql.ErrTxDone) {
			return fmt.Errorf("%w (롤백도 실패: %v)", err, rbErr)
		}
		return err
	}
	if err := body(tx); err != nil {
		return abort(asFault(err), outcomeRolledBack)
	}
	// 망가진 트랜잭션의 커밋은 드라이버에 안 간다(txConn.Commit) - 확정 롤백이다. 그 밖의 커밋 실패는 서버가 답한 거절만 확정 롤백이고
	// 나머지는 결과 불명이다(commitOutcome).
	sent := tx.broken == nil
	if sent && prepare != nil {
		prepare()
	}
	err = tx.Commit()
	if err == nil && s.commitFault != nil {
		err = s.commitFault()
	}
	if err != nil {
		// ★ 커밋 실패도 롤백이다. 여기를 true 로 두면 아무것도 안 쓴 트랜잭션이 원장에서
		//   "썼다"고 말한다 — 롤백 갈래보다 되짚기 어려운 거짓이다(여기는 fn 이 오류를
		//   안 냈으므로 service 쪽 실패 로그조차 안 남는다). Postgres 에서 클로저가 문장 오류를
		//   삼키고 끝까지 가면 커밋이 ROLLBACK 으로 끝나 이 갈래로 온다(FaultAborted).
		o := outcomeRolledBack
		if sent {
			o = commitOutcome(err)
		}
		return abort(asFault(fmt.Errorf("커밋 실패: %w", err)), o)
	}
	tx.cells.report(ctx, s.log)
	after(outcomeCommitted)
	return nil
}

// ReadTx 는 fn 의 질의들을 한 스냅숏에서 돌린다. 잠그지 않는다 - 쓰기를 막지도, 쓰기에 막히지도 않는다.
//
// ★ 여러 질의가 같은 시점을 봐야 하는 읽기의 자리다. 단발 조회(s.db)는 문장마다 새 시점이라, 질의 사이에
// 닫힌 세션이 목록에는 있고 축에는 없는 카드가 나온다. Postgres 는 REPEATABLE READ READ ONLY 로 연다
// (읽기 전용 RR 은 직렬화 실패가 없다), SQLite 는 읽기 전용 BEGIN(WAL 스냅숏)이다.
//
// 읽기만 하므로 언제나 롤백으로 끝낸다. 커밋할 것이 없다.
func (s *Store) ReadTx(ctx context.Context, fn func(Reader) error) error {
	return s.readTx(ctx, func(tx *txConn) error { return fn(tx) })
}

// ReadSnapTx 는 fn 을 ReadTx 와 같은 읽기 스냅숏(읽기 전용) 위의 Tx 면으로 돌린다 - 쓰기 Tx 의 재료 읽기 메서드(받을 대상 · 받는 계정 ·
// 물은 차례 · 쥠)를 미리 보기 · 조회가 같은 함수로 부르게. 쓰기 메서드를 부르면 원장이 거절한다(READ ONLY) - 조회는 원장을 쓰지 않는다.
func (s *Store) ReadSnapTx(ctx context.Context, fn func(*Tx) error) error {
	return s.readTx(ctx, func(tx *txConn) error { return fn(&Tx{tx: tx, ctx: ctx, s: s}) })
}

// readTx 는 ReadTx 의 안쪽이다 - 같은 스냅숏에서 판(readMigrationState)까지 읽어야 하는 패키지 안 쪽(대조)이 트랜잭션을 그대로 받는다.
func (s *Store) readTx(ctx context.Context, fn func(*txConn) error) error {
	tx, err := s.begin(ctx, txSpec{kind: txRead})
	if err != nil {
		return asFault(fmt.Errorf("읽기 트랜잭션 시작 실패: %w", err))
	}
	defer func() { _ = tx.Rollback() }()
	return asFault(fn(tx))
}

// DeferredFlushBudget 는 flushDeferred 가 예약 이벤트 **전부**를 흘리는 데 쓰는 상한이다.
//
// 왜 상한이 필요한가. flushDeferred 는 트랜잭션의 ctx 에서 취소를 뗀 ctx 로 쓰는데,
// context.WithoutCancel 은 취소만이 아니라 **마감도 같이 버린다**(값만 남는다).
// 그러면 남는 대기가 둘 다 무제한이 된다: database/sql 의 커넥션 대기(MaxOpenConns=8 이
// 다 찼을 때, 자기 마감이 없는 요청은 자리가 날 때까지 영원히 선다)와 드라이버의 잠금
// 대기다. 거기 매달리면 계측 하나 때문에 상위 응답이 멈추는데, 그것은 LogEvent 가
// "계측이 기능을 죽이면 안 된다"로 세운 규율의 정반대다.
//
// **8초는 잰 값이 아니라 부등식 둘이 가둔 값이다. 양끝이 둘 다 이 저장소의 상수다.**
//
// lockTimeout(5s) < DeferredFlushBudget(8s) < api.ShutdownGrace(10s)
//
// 아래쪽 5초는 쓰기 하나가 잠금을 기다리는 최댓값이다(연결의 lock_timeout).
// 예산이 그보다 작거나 같으면 정상적으로 줄 선 쓰기를 예산이 먼저 자른다 —
// 고치려던 유실을 다른 사유로 다시 만드는 것이다.
// 위쪽 10초는 종료 유예다(api.ShutdownGrace). 그 유예를 넘긴 인플라이트는 끊기고
// 곧 store 가 닫히므로, 예산이 그보다 크면 남는 시간에 할 수 있는 일이 "닫힌 DB 에
// 매달리기"뿐이다. 예산이 유예 안에서 끝나야 마지막 흘리기가 열린 DB 를 본다.
//
// 그 구간에서 8초를 고른 것은 아래로 3초, 위로 2초를 남기는 값이라서다.
// 두 부등식은 시험이 지킨다 — 아래쪽은 store(event_flush_detached_ctx_test.go), 위쪽은
// api(flush_budget_test.go). 자리가 갈리는 이유는 import 방향이다(api → store).
//
// ★ **공개인 이유가 그 위쪽 부등식이다.** ShutdownGrace 가 공개인 이유와 같다 —
// 여기서만 알면 그쪽이 같은 숫자를 다시 적게 되고, 두 벌은 반드시 표류한다.
const DeferredFlushBudget = 8 * time.Second

// flushCtx 는 예약 이벤트를 흘릴 ctx 를 만든다. 트랜잭션의 ctx 에서 취소와 마감만 떼고
// 값은 남긴 뒤 예산을 다시 건다.
//
// ★ 순수하게 판정 가능한 자리로 뺀다. 이 세 성질(값 보존 · 취소 비전파 · 마감 존재)을
// 동작으로만 재려면 store 안에 관측점이 없다 — 이 패키지는 ctx 값을 아무 데서도 안 읽고,
// 예산은 8초라 동작 시험이 그 시간을 통째로 쓴다. 판정을 순수 함수로 빼고 시험이 그
// 함수를 직접 부르는 것은 이 패키지의 규율이다(패키지 독 코멘트).
func flushCtx(parent context.Context) (context.Context, context.CancelFunc) {
	return context.WithTimeout(context.WithoutCancel(parent), DeferredFlushBudget)
}

// flushDeferred 는 예약된 계측 이벤트를 별도 커넥션으로 흘린다.
// 트랜잭션이 끝난 뒤에만 불린다 — 그 전에 부르면 쓰기 잠금 때문에 교착한다.
//
// ★ **트랜잭션의 ctx 를 그대로 안 쓴다.** 그 ctx 는 요청의 것이고, 이 자리에 오는 가장 흔한
// 갈래가 바로 "그 요청이 끊겨서 트랜잭션이 죽었다"이다. 그대로 쓰면 취소된 ctx 로 INSERT 를
// 걸게 되어 database/sql 이 문을 보내기도 전에 되돌린다(실측: 롤백 갈래 기록 0건 ·
// `이벤트 기록 실패(…): context canceled` WARN 한 줄). 즉 **끊긴 시도일수록 원장에 안
// 남았다** — 남겨야 할 이유가 가장 큰 것이 정확히 그것이다. middleware.go 의 멱등 기록
// 저장이 같은 이유로 같은 관용구를 쓴다("끊는 클라이언트일수록 멱등 기억이 안 남는다 —
// 재시도하는 쪽이 정확히 그 클라이언트다").
//
// ★ 값은 남긴다. context.Background() 로 갈아타면 api 의 요청 상관 정보(reqInfo)가 끊겨,
// 이 층이 나중에 WarnContext 로 옮겨도 그 상관키가 안 붙는다.
//
// ★ 예산은 **한 번**이다(DeferredFlushBudget). 예약 이벤트마다 걸면 이벤트 수만큼 곱해져
// (Finish 는 후속마다 한 건을 예약할 수 있다) 상한이 사실상 사라진다.
//
// ★ 그래도 안 남는 갈래가 있다. BeginTx 가 실패하면 클로저를 아예 안 부르므로 예약 자체가
// 없고(TestTxBeginFailureLeavesNothingReserved), 쓰기가 실패하면 LogEvent 가 WARN 으로
// 삼키고, 프로세스가 여기 닿기 전에 죽으면 버퍼가 메모리째 사라진다. 클로저 안 패닉도
// 마찬가지다. runTx 의 안전망 defer 는 **롤백만** 한다. 그 목적은 잠금을 풀어 뒤 쓰기를 살리는
// 것이고, 되감기 도중에 별도 커넥션으로 잠금을 다시 잡으며 쓰는 일까지 얹지는 않는다.
// 그래서 이 수를 읽는 표면의 "하한이다" 단서는 이 수정 뒤에도 안 뗀다.
//
// ★ committed 를 받는다. 여기가 **트랜잭션의 결말을 아는 유일한 자리**다 — 호출자(service)는
// fn 이 오류를 냈는지만 알고 커밋 자체가 실패한 갈래는 모른다. 그 사실을 payload 에 안 찍으면
// 소비자가 항목 상태로 되추론해야 하는데, 그 되추론은 실측으로 죽었다
// (event.go 의 markTxOutcome · QueueReproduction · DESIGN §10).
func (t *Tx) flushDeferred(committed bool) {
	if len(t.deferred) == 0 {
		return
	}
	ctx, cancel := flushCtx(t.ctx)
	defer cancel()
	for _, e := range t.deferred {
		t.s.LogEvent(ctx, e.kind, e.project, e.sessionID, markTxOutcome(e.payload, committed))
	}
	t.deferred = nil
}

// Ctx 는 이 트랜잭션이 물고 있는 컨텍스트다.
func (t *Tx) Ctx() context.Context { return t.ctx }

// Reader 는 이 쓰기 트랜잭션 안의 읽는 면이다(읽기만 - 쓰기는 Tx 메서드로만 한다). 잠금 밖에서 읽고 판정한 일을 잠금 아래 **같은 읽기
// 함수**(…In)로 다시 읽어 다시 판정하는 쓰기(초인종 계획)가 받는다 - 읽기를 두 벌로 짓지 않게.
func (t *Tx) Reader() Reader { return t.tx }

// ─────────────────────────────────────────────────────────────────────────────
// 마이그레이션 — 판정은 순수 함수, 실행만 여기
// ─────────────────────────────────────────────────────────────────────────────
//
// ★ **설계 §7 과 맞춰진 자리다(2026-08-23).** 2026-08-03 부터 이 자리에는 "§7 과 어긋난다,
// 다음 세션이 '설계대로 돼 있다'고 믿지 않게 적는다"는 경고가 서 있었다. 그 경고가 무엇을
// 했는지 남긴다 — 없는 처방에 **미리 이름이 붙어 있던 덕에**, 지을 때가 왔을 때 무엇을
// 지어야 하는지를 다시 발견할 필요가 없었다.
//
// §7 의 "나쁜 스키마 변경으로 크래시루프" 행은 처방을 셋으로 적었고, 이제 **셋 다 있다**:
//
//	① 마이그레이션을 **별도 one-shot 으로 분리** — compose.yaml 의 migrate 서비스가
//	   `fd migrate` 를 돌고, 서버는 service_completed_successfully 로 그것이 성공으로
//	   끝난 뒤에만 뜬다. 이 파일의 Open 은 **어떤 적용도 하지 않는다.**
//	② 기동 전 DB 백업 — PlanMigration 이 판정하고 판올림 전 덤프(pg_dump -Fc)를 뜬다(backupPG).
//	③ 롤백 명령 — `fd migrate --rollback` 이 판올림 전 덤프 중 최신으로 되돌린다(rollbackPG).
//	   더하기만 한 판(인덱스 · 빈 새 표 · 모두 NULL 인 새 칸)은 `fd migrate --to N` 이 기록을 잃지 않고 내린다(DownSteps). 명시 폐기
//	   규칙의 표를 걷은 판(038)도 같은 명령이 내린다 - 그 표를 기준선 꼴 그대로 빈 채로 되살린다(걷을 때 버린 행은 안 돌아온다).
//
// **적용을 기동에 남겼던 옛 판단과 그것이 뒤집힌 경위.** 근거는 한 문장이었다: "적용을 떼면
// 모든 명령(fail-open 훅 4종 포함)이 '스키마가 아직 안 올라간 DB' 를 만나는 새 경로가 생기고,
// 훅은 정의상 조용히 죽으므로 그 실패가 침묵한다."
//
// 그 전제가 전수 실측에서 **거짓**이었다(2026-08-23). cmd/ 에서 DB 를 여는 문은 셋뿐이고
// (serve · 이관용 openDB · OpenLedger), **훅 여섯은 하나도 DB 를 열지 않는다** — beatFromHook 은
// a.cli.Write 로 REST 를 치고 실패하면 아웃박스로 흐른다. failopen_test.go 의 "fail-open" 은
// **큐 잠금** 축이지 DB 스키마 축이 아니다. 그리고 셋 중 OpenLedger 는 이미 ProbeMigration →
// 거절 패턴이었다. 새로 발명한 것이 아니라 남은 둘에 같은 것을 두른 일이다.
//
// ★ **절반만 뗄 수는 없었다.** MigrateApply(빈 DB 신규 설치) 갈래도 증분 적용(applySteps)을 타므로
// (아래 그 자리의 주석), 업그레이드만 분리하면 크래시루프 경로가 절반 남는다. 그리고
// neverExempt 가 DROP TABLE 을 여는 근거가 "적용이 기동 밖에 있다" 인데, 신규 설치에서
// 여전히 안이면 그 조작이 기동 경로에서 돌아 근거 자체가 안 선다.
//
// ★ 그 위에서 증분 011 이 item_dependents 를 **DROP TABLE** 했다(항목
// fd-drop-item-dependents-needs-fd-migrate-first). 010 이 값을 비우고 011 이 구조를 걷는
// 두 단계였고, 011 이 가능해진 것은 이 절의 ①·③ 이 먼저 지어졌기 때문이다.
//
// ★ 그래서 파괴적 증분은 무조건 막는 대신 **근거를 요구하는 예외**로 통과시킨다.
// migrate_guard_test.go 의 destructiveExempt 가 증분 번호마다 (허용 조작, 사유) 를 담고,
// 사유가 비면 예외로 안 쳐 준다. 구조가 사라지는 조작(DROP TABLE·DROP COLUMN·RENAME)은
// neverExempt 라 그 예외로도 못 연다 — 그 셋을 "다른 시험이 본다" 고 적어 뒀던 것이
// 실측으로 거짓이었기 때문이다(지목된 두 시험이 DROP TABLE 을 둘 다 통과시켰다).
//
// **그 조건은 2026-08-23 에 충족됐고 처방이 이행됐다.** rollbackHint 는 이제 문구로 자리를
// 메우는 것이 아니라 **실제 명령을 가리킨다** — 절차가 실패한 그 자리에 수단이 있어야
// 한다는 규율은 그대로이고, 가리키는 곳만 바뀌었다.
//
// ★ **그 조건은 이제 시험이 지킨다** — TestBundledMigrationsAreAdditive(migrate_guard_test.go).
// 만료 조건이 문서와 주석에만 있으면 아무도 그 순간을 안 본다. 파괴적 증분이 들어오는 날
// 이 판단은 근거를 잃는데, 그 사실이 어디에도 안 뜨면 **만료된 판단 위에서 계속 돌게 된다** —
// 이 절이 없애려던 위험("설계대로 돼 있다고 믿는 것")이 정확히 그 모양이다.

// Migrate 는 DB 를 이 바이너리가 아는 스키마 버전까지 올린다. **`fd migrate` 의 본체다.**
//
// ★ 이 함수가 존재하는 것이 설계 §7 처방 ①(적용을 기동에서 분리)의 이행이다. 그 전까지
// 적용은 Open() 안에 있었고, 그래서 나쁜 증분은 "서버가 안 뜬다" 로 나타났으며 고칠 수단도
// 같은 바이너리를 다시 띄우는 것뿐이었다 — §7 이 크래시루프라 부른 모양이다.
//
// ★ **판정과 백업은 그대로 s.migrateTo 가 진다.** 여기서 다시 판정하면 판정이 두 벌이 되고,
// 두 벌은 반드시 표류한다. 이 함수가 더하는 것은 "누가 언제 부르는가" 하나다.
func Migrate(ctx context.Context, path string, log *slog.Logger) error {
	return MigrateWith(ctx, path, MigrateOptions{}, log)
}

// MigrateTo 는 target 까지만 올린다. `fd migrate --to N` 의 본체다.
func MigrateTo(ctx context.Context, path string, target int, log *slog.Logger) error {
	return MigrateWith(ctx, path, MigrateOptions{Target: target}, log)
}

// MigrateOptions 는 이전 실행기 한 번의 선택이다. 0 값은 「이 바이너리가 아는 최신 판까지, 덤프 자리 없음」이다.
type MigrateOptions struct {
	// Target 은 이 판까지만 올린다. 0 이면 SchemaVersion 이다.
	Target int
	// BackupDir 은 Postgres 원장의 판올림 전 덤프(pg_dump -Fc) 자리다. 기존 데이터 위에 증분을 얹는데 비어 있으면
	// 거절한다 - 덤프 없이 판을 올리지 않는다(dumpPG).
	BackupDir string
	// DumpTimeout 은 Postgres 판올림 전 덤프 한 번의 기한이다(FD_DUMP_TIMEOUT). 0 이면 DefaultDumpTimeout 이다. 같은 값이
	// 스냅숏 트랜잭션의 서버 상한과 pg_dump 자식의 문맥에 걸린다(snapshotTxLimits · backupPG).
	DumpTimeout time.Duration
	// RequireEmpty 는 빈 원장일 때만 판을 바꾼다(requireEmptyTarget) - 이관 대상을 까는 `fd migrate --to 22 --require-empty`.
	RequireEmpty bool
}

// MigrateWith 는 Postgres 원장 path 를 opt 대로 올린다. 접속 URL 이 아니면 열기 전에 선다(SQLiteLedgerRefusal).
func MigrateWith(ctx context.Context, path string, opt MigrateOptions, log *slog.Logger) error {
	if log == nil {
		log = slog.Default()
	}
	s, run, err := openMigrator(path, opt, log)
	if err != nil {
		return err
	}
	defer s.Close()
	return s.migrateTo(ctx, run)
}

// openMigrator 는 이전 실행기가 쓸 원장(판 재기 없이 연다)과 실행 입력(기준선 위 증분 목록 pgMigrations · 판올림 전 덤프)을
// 낸다.
func openMigrator(path string, opt MigrateOptions, log *slog.Logger) (*Store, migrateRun, error) {
	run := migrateRun{target: opt.Target, requireEmpty: opt.RequireEmpty}
	if run.target == 0 {
		run.target = SchemaVersion
	}
	t := ParseTarget(path)
	if !t.Postgres() {
		return nil, run, SQLiteLedgerRefusal(path)
	}
	limit, err := opt.dumpTimeout()
	if err != nil {
		return nil, run, err
	}
	s, err := openPG(t, log, lockTimeout)
	if err != nil {
		return nil, run, err
	}
	run.steps = pgMigrations
	run.backup = func(ctx context.Context, sess *migrateSession, from int) (string, error) {
		return s.backupPG(ctx, t, sess, from, opt.BackupDir, limit)
	}
	return s, run, nil
}

// MigrationAction 은 여는 시점에 무엇을 할지다.
type MigrationAction string

const (
	MigrateNone    MigrationAction = "none"    // 이미 맞다
	MigrateApply   MigrationAction = "apply"   // 스키마를 새로 적용한다(그 뒤 증분이 따라온다)
	MigrateUpgrade MigrationAction = "upgrade" // 기존 DB 에 증분을 얹는다
	MigrateReject  MigrationAction = "reject"  // 열지 않는다
)

// MigrationPlan 은 판정 결과다. Reason 은 **항상** 채운다 —
// 사유가 없으면 "조건 때문에 거절"과 "이 축을 안 본다"가 구분되지 않는다.
type MigrationPlan struct {
	Action MigrationAction
	Backup bool
	Reason string
}

// PlanMigration 은 DB 의 현재 상태만 보고 무엇을 할지 정한다. 순수 함수다.
//
//   - hasVersionTable: schema_version 테이블이 있는가
//   - dbVersion:       그 표의 MAX(version). 표가 없거나 행이 없으면 0
//   - objectCount:     sqlite_master 의 객체 수. 0 이면 완전히 빈 파일이다
//   - codeVersion:     이 바이너리가 아는 버전(SchemaVersion)
//
// 백업 판정을 여기에 둔 이유: "언제 백업하는가"가 조건 넷의 조합이라
// 본문에 흩어지면 시험이 그 조합의 사본을 단정하게 된다.
func PlanMigration(hasVersionTable bool, dbVersion, objectCount, codeVersion int) MigrationPlan {
	switch {
	case !hasVersionTable && objectCount == 0:
		return MigrationPlan{
			Action: MigrateApply, Backup: false,
			Reason: "빈 DB 다 — 스키마를 새로 적용한다(잃을 것이 없으므로 백업하지 않는다)",
		}

	case !hasVersionTable && objectCount > 0:
		// 여기서 스키마를 덮어 적용하면 남의 DB 를 망가뜨리거나, 중간에 끊긴
		// 마이그레이션 위에 또 얹게 된다. 둘 다 조용히 망가지는 경로다.
		return MigrationPlan{
			Action: MigrateReject, Backup: false,
			Reason: fmt.Sprintf("schema_version 표가 없는데 객체가 %d개 있다 "+
				"— flightdeck 의 DB 가 아니거나 마이그레이션이 중간에 끊긴 것이다. 손으로 확인하라", objectCount),
		}

	case dbVersion == 0 && objectCount <= 1:
		// 표는 있는데 행이 없고, 그 표 말고는 아무것도 없다 =
		// 앞선 적용이 schema_version 만 만들고 곧바로 끊겼다. 안전하게 다시 적용할 수 있다.
		// 파일이 이미 있으므로 백업은 뜬다(비용이 거의 없고, 여기서 안 뜨면 백업 경로가 통째로 죽는다).
		return MigrationPlan{
			Action: MigrateApply, Backup: true,
			Reason: "schema_version 표만 있고 기록된 버전이 없다 — 앞선 적용이 곧바로 끊긴 것으로 보고 다시 적용한다",
		}

	case dbVersion == 0:
		// ★ 객체는 있는데 버전 기록이 없다. **다시 적용하면 안 된다** —
		//   기준선은 멱등이 아니다(IF NOT EXISTS 는 schema_version 하나뿐이라
		//   재적용이 "table already exists" 로 죽고, 그 시점의 DB 는 반쯤 적용된 채 남는다).
		//   조용히 시도해 실패하는 것보다 사유를 말하고 멈추는 쪽이 복구 가능하다.
		return MigrationPlan{
			Action: MigrateReject, Backup: false,
			Reason: fmt.Sprintf("스키마 객체가 %d개 있는데 schema_version 에 기록된 버전이 없다 "+
				"— 기준선(pg/001_baseline.sql)은 멱등이 아니라 재적용이 실패한다. "+
				"앞선 마이그레이션이 중간에 끊긴 것이므로 판올림 전 덤프(fd-<원장>-from<판>-<시각>.dump)에서 "+
				"되돌리거나 손으로 버전을 기록하라", objectCount),
		}

	case dbVersion > codeVersion:
		// ★ 구 바이너리가 신 DB 를 여는 것. 조용히 열면 모르는 컬럼·제약 위에서 돌게 된다.
		return MigrationPlan{
			Action: MigrateReject, Backup: false,
			Reason: fmt.Sprintf("DB 스키마 버전이 %d 인데 이 바이너리는 %d 까지만 안다 "+
				"— 구 바이너리로 신 DB 를 여는 것은 조용히 망가지는 경로라 거절한다. 바이너리를 올려라",
				dbVersion, codeVersion),
		}

	case dbVersion < codeVersion:
		// ★ 여기서 경로 유무를 판정하지 않는다 — 그것은 증분 목록을 봐야 알 수 있어
		//   이 함수가 순수하지 않게 된다. 실제 경로 해석은 UpgradeSteps 가 하고,
		//   빠진 단이 있으면 **거기서** 사유를 담아 거절한다.
		//   백업은 무조건 뜬다: 나쁜 마이그레이션은 1인 운영에서 복구 불가 사건이다.
		return MigrationPlan{
			Action: MigrateUpgrade, Backup: true,
			Reason: fmt.Sprintf("DB 스키마 버전이 %d 이고 이 바이너리는 %d 를 기대한다 "+
				"— %d→%d 증분을 얹는다(적용 전에 백업한다)", dbVersion, codeVersion, dbVersion, codeVersion),
		}

	default:
		return MigrationPlan{
			Action: MigrateNone, Backup: false,
			Reason: fmt.Sprintf("스키마 버전 %d 로 이미 맞다", dbVersion),
		}
	}
}

// UpgradeSteps 는 from 에서 to 까지 얹을 증분을 순서대로 고른다. 순수 함수다.
//
// ★ 한 단이라도 빠지면 **사유를 담아 거절한다.** 조용히 건너뛰면 "모르는 구 스키마 위에서
// 도는" 상태가 침묵으로 열리고, 그 침묵은 그 표를 처음 읽는 질의가 죽을 때까지 안 보인다.
// 사유에 무엇이 있는지까지 적는 이유: "1→3 경로가 없다"만으로는 2가 없는 것인지
// 3이 없는 것인지 운영자가 못 가린다.
func UpgradeSteps(from, to int, avail []Migration) ([]Migration, error) {
	if from > to {
		return nil, fmt.Errorf("내려가는 마이그레이션은 없다(%d→%d)", from, to)
	}
	have := map[int]Migration{}
	var haveList []int
	for _, m := range avail {
		have[m.To] = m
		haveList = append(haveList, m.To)
	}
	var out []Migration
	for v := from + 1; v <= to; v++ {
		m, ok := have[v]
		if !ok {
			return nil, fmt.Errorf("%d→%d 업그레이드 경로가 없다 — %d 로 올리는 증분이 없다(가진 증분: %v)",
				from, to, v, haveList)
		}
		out = append(out, m)
	}
	return out, nil
}

// migrateRun 은 이전 실행기 한 번의 입력이다(openMigrator 가 채운다).
type migrateRun struct {
	target int
	// requireEmpty 는 판을 바꾸기 전에 빈 원장인지 잰다(requireEmptyTarget).
	requireEmpty bool
	// steps 는 기준선 위 증분이다(pgMigrations). 시험이 바꿔 넣는다.
	steps []Migration
	// backup 은 판올림 전 백업을 뜨고 그 자리를 낸다. sess 는 실행기 세션(잠금을 쥔 연결)이고 from 은 덤프를 뜨는 판이다 -
	// 덤프는 최종 이름을 붙이기 전에 그 세션에서 잠금을 다시 잰다(sealDump).
	backup func(ctx context.Context, sess *migrateSession, from int) (string, error)
}

// migrateTo 는 run.target 까지 올린다. 두 엔진이 같은 길을 탄다:
// 세션(잠금) → 판 재기 → 판정 → (경로 · 로케일 확인) → 백업 → 기준선 → 증분 → 끝.
//
// ★ target 을 받는 것이 `fd migrate --to N` 의 실질이다. 나쁜 증분이 N 단에 있으면
// N-1 까지만 올려 두고 옛 바이너리로 계속 돌 수 있다 — 그 선택지가 없으면 판올림은
// 전부 아니면 전무이고, 그것이 설계 §7 이 크래시루프라 부른 상태의 절반이다.
//
// ★ 판 재기부터 마지막 증분까지가 한 세션(openMigrateSession)이다. Postgres 는 그 세션이 판을 읽기 전에 자기 잠금 → 스키마 키(배타) →
// 전역 업무 잠금을 잡고 끝까지 쥔다 - 실행기끼리는 자기 잠금이, 실행기와 관측 적재는 스키마 키가, 실행기와 업무 쓰기는 업무 잠금이 가른다. 그래서 읽은 판 ·
// 덤프 · 증분이 한 상태를 본다: 판을 읽은 뒤 남이 판을 올리지 못하고, 덤프 뒤 첫 증분 전에 업무 쓰기가 끼지 못한다.
func (s *Store) migrateTo(ctx context.Context, run migrateRun) error {
	sess, err := s.openMigrateSession(ctx)
	if err != nil {
		return err
	}
	defer sess.release()

	hasTable, dbVersion, objects, err := readMigrationState(ctx, sess)
	if err != nil {
		return err
	}
	if run.requireEmpty {
		if err := requireEmptyTarget(ctx, sess, hasTable, dbVersion, objects, run.target); err != nil {
			return err
		}
	}
	// ★ 이 바이너리가 아는 판에서 더 낮은 --to 는 내림이다(migrateDown). 모르는 판(SchemaVersion 위)은 PlanMigration 이 거절한다 -
	//   그 판의 증분을 모르면 무엇을 지울지도 모른다.
	if hasTable && dbVersion > run.target && dbVersion <= SchemaVersion {
		return s.migrateDown(ctx, sess, dbVersion, run)
	}
	plan := PlanMigration(hasTable, dbVersion, objects, run.target)

	switch plan.Action {
	case MigrateNone:
		// 판이 맞아도 로케일이 틀리면 서버가 안 뜬다(OpenWithLogger). one-shot 이 성공으로 끝나고 서버만 죽는 것보다 여기서
		// 같은 판정으로 멈추는 편이 사유가 한 자리에 모인다.
		if err := localeGate(ctx, sess); err != nil {
			return err
		}
		s.log.Info("스키마 확인", "path", s.path, "version", dbVersion, "reason", plan.Reason)
		return nil
	case MigrateReject:
		// 열지 못한 사유는 원인 전문으로 남긴다. 이 오류가 곧 운영자가 볼 유일한 단서다.
		s.log.Error("스키마 버전 불일치로 DB 를 열지 않는다",
			"path", s.path, "db_version", dbVersion, "code_version", run.target, "reason", plan.Reason)
		return fmt.Errorf("스키마 거절: %s", plan.Reason)
	case MigrateApply, MigrateUpgrade:
	default:
		return fmt.Errorf("알 수 없는 마이그레이션 판정: %q (%s)", plan.Action, plan.Reason)
	}

	// ★ 증분 경로 · 로케일 · 인덱스 키 상한을 백업 · 적용 **전에** 잰다(upgradePreflight - fd selfcheck --migrate-first 가 같은
	//   함수를 쓴다).
	steps, err := upgradePreflight(ctx, sess, plan, dbVersion, run.target, run.steps)
	if err != nil {
		s.log.Error("판올림 사전 판정에서 서 DB 를 올리지 않는다",
			"path", s.path, "db_version", dbVersion, "code_version", run.target, "error", err.Error())
		return err
	}

	start := time.Now()
	s.log.Info("마이그레이션 시작",
		"path", s.path, "from", dbVersion, "to", run.target, "backup", plan.Backup, "reason", plan.Reason)
	// ★ backupPath 를 실패 문구까지 끌고 간다. 앞선 판은 업그레이드 경로에서 이것을 지역 변수로 버려,
	//   정확히 설계 §7 이 겨냥한 상황에서 유일한 탈출구의 좌표가 사라졌다.
	var backupPath string
	if plan.Backup {
		// ★ 나쁜 마이그레이션은 1인 운영에서 복구 불가 사건이다. 적용 **전에** 뜬다.
		if backupPath, err = run.backup(ctx, sess, dbVersion); err != nil {
			return err
		}
		s.log.Info("마이그레이션 전 백업 완료", "path", s.path, "backup", backupPath)
	}
	if plan.Action == MigrateApply {
		if err := s.applyBase(ctx, sess); err != nil {
			return s.rollbackable(err, backupPath)
		}
	}
	if err := s.applySteps(ctx, sess, steps); err != nil {
		return s.rollbackable(err, backupPath)
	}
	s.log.Info("마이그레이션 완료",
		"path", s.path, "version", run.target, "duration", time.Since(start).Seconds())
	return nil
}

// upgradePreflight 는 판올림이 원장을 바꾸기(백업 · 기준선 · 증분) 전에 읽기만으로 거는 판정이고, 얹을 증분을 낸다. 쓰지 않는다.
// migrateTo 와 판올림 사전 점검(ProbeUpgrade - fd selfcheck --migrate-first)이 **같은 함수**를 쓴다 - 사전 점검이 따로 재면
// 실제 migrate 가 거절할 원장(키 상한을 넘는 행)을 통과로 내고, 갱신 사슬이 그 사이 옛 서버를 내린다.
//
// ★ 얹을 증분을 백업 · 적용 **전에** 고른다. 빠진 단이 있으면 아무것도 안 바꾸고 거절한다. 뒤에서 알면 백업만 하나 늘고,
// Postgres 는 기준선이 커밋된 채 남는다(기준선 18판보다 낮은 --to 가 그 모양이다).
// ★ 신규 DB 도 증분을 그대로 탄다. 신규용으로 기준선에 같은 표를 또 적으면 정의가 두 벌이 되고, 신규 설치와 업그레이드가 다른
// 모양의 DB 를 갖게 된다.
// ★ 로케일 · 인덱스 키 상한(keyLimitGate)은 판올림(upgrade)에서만 잰다 - 거절될 DB 의 덤프를 뜨고 증분을 얹을 까닭이 없다. 빈 DB 는
// 로케일을 기준선 단 안에서 잰다(pg_trgm 이 거기서 생긴다, stepBody).
func upgradePreflight(ctx context.Context, q dbtx, plan MigrationPlan, dbVersion, target int, avail []Migration) ([]Migration, error) {
	from := dbVersion
	if plan.Action == MigrateApply {
		from = pgBaseline.To
	}
	steps, err := UpgradeSteps(from, target, avail)
	if err != nil {
		return nil, fmt.Errorf("스키마 거절: %w", err)
	}
	if plan.Action == MigrateUpgrade {
		if err := localeGate(ctx, q); err != nil {
			return nil, err
		}
		if err := keyLimitGate(ctx, q, dbVersion); err != nil {
			return nil, err
		}
	}
	return steps, nil
}

// DownSteps 는 from 판에서 to 판으로 내릴 증분을 내리는 순서(위 판부터)로 고른다. 순수 함수다. `fd migrate --to N`(N 이 지금
// 판보다 낮다)의 판정이다.
//
// ★ 더하기만 한 증분(pg.AdditionOf - 인덱스만 · 이관 판 위의 새 표만 · 이관 판 위의 기존 표에 NULL 칸만)과 명시 폐기 규칙의 표 하나를
// 지운 증분(pg.RetiredOf)과 명시 잠금 규칙의 칸을 잠근 증분(pg.LockOf - NOT NULL 만 걷는다)만 내린다 - 고르는 자리는 pg.ShapeOf 하나다(downShape). 인덱스를 지우고 판 행을 지우면 표 · 칸 · 행이 그대로라
// 기록을 하나도 잃지 않는다 - 판올림 전 사본으로 덮는 `fd migrate --rollback` 이 그 사본 뒤의 기록을 잃는 것과 다르다. 새 표는 **그 표가
// 모두 비었을 때만**, 새 칸은 **그 칸이 모두 NULL 이고 그 증분이 만들지 않은 것이 칸에 걸려 있지 않을 때만** 지운다. 폐기한 표는 **원장
// 스키마에 그 이름이 없을 때만** 기준선 꼴 그대로 빈 채로 되살린다(올림이 버린 행은 덧없는 관측이라 돌려놓을 것이 없다). 그 판정은 내림
// 트랜잭션 안에서 표를 잠근 뒤에 한다(downBody). 내림 SQL 은 따로 적지 않고 올림 SQL · 기준선에서 읽는다(pg.ShapeOf · pg.BaselineDDL).
// 하나라도 다른 증분이 끼거나 증분 목록에 없는 판(기준선)에 닿으면 아무것도 안 바꾸고 사유를 담아 거절한다 - 일부만 내려 두는 일이 없다.
func DownSteps(from, to int, avail []Migration) ([]Migration, error) {
	if to >= from {
		return nil, fmt.Errorf("내림은 더 낮은 판으로만 간다(%d→%d)", from, to)
	}
	have := map[int]Migration{}
	for _, m := range avail {
		have[m.To] = m
	}
	var out []Migration
	for v := from; v > to; v-- {
		m, ok := have[v]
		if !ok {
			return nil, fmt.Errorf("%d→%d 로 내릴 길이 없다 - 판 %d 은 증분이 아니다(기준선은 내리지 않는다)", from, to, v)
		}
		if _, ok := downShape(m); !ok {
			return nil, fmt.Errorf("%d→%d 로 내리지 않는다 - 증분 %d(%s)는 인덱스 · 이관 밖의 새 표 · 기존 표의 NULL 칸만 더한 것이 아니라(명시 "+
				"폐기 규칙의 표 하나만 지운 것도 아니다) 내리면 기록이나 모양을 잃는다. 그 판은 판올림 전 사본으로만 되돌린다: `fd migrate --rollback`"+
				"(그 사본 뒤에 쓴 기록을 잃는다)",
				from, to, v, m.Name)
		}
		out = append(out, m)
	}
	return out, nil
}

// downShape 는 증분 m 을 내릴 때 지울 것(pg.AdditionOf - 인덱스 · 새 표 · 새 칸과 그 위 부분 색인)이나 되살릴 폐기 표(pg.RetiredOf)다.
// 둘 다 아니면 ok 가 거짓이다. 순수 함수다 - 판정(DownSteps)과 실행(downBody)이 이 하나로, 판 범위의 위쪽(pg.ImportCeiling)과 같은
// pg.ShapeOf 로 고른다.
func downShape(m Migration) (pg.Shape, bool) {
	return pg.ShapeOf(pg.Step{To: m.To, Name: m.Name, SQL: m.SQL})
}

// migrateDown 은 from 판의 원장을 run.target 판으로 내린다(DownSteps). **내릴 단 전부가 트랜잭션 하나다** - 단 하나라도 거절하거나
// 실패하면(검사 · DROP · 판 행 지우기 어디서든) 통째로 되감겨 from 판 그대로 남는다.
//
// ★ 왜 단마다 나누지 않나: 단마다 커밋하면 25→22 에서 25 단(칸 지우기)이 커밋된 뒤 24 단이 거절해 판 24 에 선다 - 「거절하면 아무것도
// 안 바꾼다」가 거짓이 되고, 미리 재 두어도 재기와 지우기 사이의 실패(DROP 이 종속 객체에 걸린다 등)는 못 막는다.
// ★ 판올림 전 백업을 뜨지 않는다. 지우는 것이 인덱스 · 빈 새 표 · 모두 NULL 인 새 칸뿐이고 되살리는 것이 빈 폐기 표뿐이라 잃을 것이
// 없고, 다시 올리면(판올림) 같은 것을 다시 만들거나 지운다.
func (s *Store) migrateDown(ctx context.Context, sess *migrateSession, from int, run migrateRun) error {
	steps, err := DownSteps(from, run.target, run.steps)
	if err != nil {
		s.log.Error("내릴 길이 없어 DB 를 내리지 않는다",
			"path", s.path, "db_version", from, "target", run.target, "error", err.Error())
		return fmt.Errorf("스키마 거절: %w", err)
	}
	s.log.Info("내림 시작(인덱스 · 빈 새 표 · 모두 NULL 인 새 칸만 지우고 폐기한 표는 빈 채로 되살린다, 한 트랜잭션)",
		"path", s.path, "from", from, "to", run.target)
	if err := s.sessionTx(ctx, sess, fmt.Sprintf("%d→%d 내림", from, run.target), func(ctx context.Context, tx *txConn) error {
		return downBody(ctx, tx, from, steps)
	}); err != nil {
		return err
	}
	for _, m := range steps {
		s.log.Info("증분 내림 완료", "path", s.path, "version", m.To-1, "reason", m.Name)
	}
	return nil
}

// downStep 은 내릴 증분 하나와 그 꼴(더한 것 · 지운 폐기 표)이다.
type downStep struct {
	m   Migration
	add pg.Shape
}

// downBody 는 내림 트랜잭션 안의 일이다: 판을 다시 재고 → (소유 역할로) 지울 표 · 칸이 걸린 표를 이름 순서로 한 번에 잠그고 → 단
// 전부를 위 판부터 재고(downRefusal) → 하나라도 거절이면 아무것도 안 바꾸고 단마다 사유를 대고 거절하고 → 아니면 단마다 위 판부터
// 그 증분이 더한 것을 거꾸로 지우거나 지운 폐기 표를 되살리고(restoreRetired) 판 행을 지운다.
//
// ★ 재기는 ACCESS EXCLUSIVE 잠금 뒤다. 실행기 세션이 전역 잠금을 쥐어 업무 쓰기는 이미 서 있지만(applyStep 의 ★), 그 잠금을 안
// 거치는 쓰기(옛 바이너리 · 손 SQL)가 끼어도 재고 지우는 사이에 행 · 값이 들어오지 못한다. 잠그는 순서는 표 이름 순서 하나다.
// ★ CASCADE 로 지우지 않는다: 새 표를 가리키는 다른 것이 생겼다면 DROP 이 실패해 되감기는 편이 옳다. 칸은 DROP COLUMN 이 그 칸의
// 색인 · 표 제약을 말없이 함께 지우므로, 증분이 만들지 않은 것이 칸에 걸려 있으면 지우기 전에 거절한다(addedColumnDependents).
// ★ 재기 · 잠금 · 지우기는 모두 원장 스키마로 한정한 같은 객체를 가리킨다(inLedger · ledgerSchema) - 이름만 쓰면 search_path 에서 원장보다
// 앞선 스키마의 동명 객체를 잠그고 지운다(재기는 원장 것을 보고 지우기는 남의 것을 지운다).
func downBody(ctx context.Context, tx *txConn, from int, steps []Migration) error {
	_, v, _, err := readMigrationState(ctx, tx)
	if err != nil {
		return err
	}
	if v != from {
		return fmt.Errorf("이 내림은 판 %d 에서 내리는데 DB 가 %d판이다 - 판을 잰 뒤에 다른 실행기가 바꿨다. 다시 돌려라", from, v)
	}
	if role := tx.dialect().stepRole(); role != "" {
		if _, err := tx.ExecContext(ctx, role); err != nil {
			return fmt.Errorf("소유 역할로 바꾸지 못했다: %w", err)
		}
	}
	// 이름 찾기를 원장 스키마에 묶는다(올림의 증분 Tx 와 같다) - 생존 표의 꼴(volatileShape)이 담는 제약 정의의 표 이름이 접속의 search_path
	// 에 따라 달리 찍히지 않게. 재기 · 잠금 · 지우기는 이와 무관하게 원장 스키마로 한정한다(inLedger).
	if pin := tx.dialect().ledgerPin(); pin != "" {
		if _, err := tx.ExecContext(ctx, pin); err != nil {
			return fmt.Errorf("원장 스키마에 묶지 못했다: %w", err)
		}
	}
	plan := make([]downStep, 0, len(steps))
	var locks []string
	for _, m := range steps {
		add, ok := downShape(m)
		if !ok {
			return fmt.Errorf("증분 %d(%s)는 내릴 수 있는 꼴이 아니다", m.To, m.Name)
		}
		plan = append(plan, downStep{m: m, add: add})
		locks = append(locks, add.Tables...)
		for _, c := range add.Columns {
			locks = append(locks, c.Table)
		}
		for _, c := range add.Locked {
			locks = append(locks, c.Table)
		}
		for _, name := range add.Indexes {
			if ix, ok := pg.AddedIndexOf(name); ok {
				locks = append(locks, ix.Table) // 그 인덱스의 정의를 잰 뒤 지울 때까지 남이 바꾸지 못하게
			}
		}
	}
	slices.Sort(locks)
	if locks = slices.Compact(locks); len(locks) > 0 {
		qualified := make([]string, len(locks))
		for i, t := range locks {
			qualified[i] = inLedger(t)
		}
		if _, err := tx.ExecContext(ctx, "LOCK TABLE "+strings.Join(qualified, ", ")+" IN ACCESS EXCLUSIVE MODE"); err != nil {
			return fmt.Errorf("내릴 표(%s)를 잠그지 못했다: %w", strings.Join(locks, ", "), err)
		}
	}
	// ★ 생존 표는 비우기 **전에** 그 증분이 만든 꼴인지 잰다(volatileShapeRefusal) - 이름만 보고 비우면 원래 표를 다른 이름으로 옮기고 같은
	//   이름에 다른 정의로 만든 남의 표의 행을 지운다(뒤의 행 세기 · 지우기는 이미 빈 표를 본다). 하나라도 다르면 행 · 판을 그대로 두고 거절한다.
	var misshapen []string
	for _, d := range plan {
		for _, t := range d.add.Tables {
			if _, ok := downVolatileTables[t]; !ok {
				continue
			}
			why, err := volatileShapeRefusal(ctx, tx, d, t)
			if err != nil {
				return err
			}
			if why != "" {
				misshapen = append(misshapen, why)
			}
		}
	}
	if len(misshapen) > 0 {
		return fmt.Errorf("%s - 아무것도 바꾸지 않았다(행 · 판 그대로). 그 이름을 비우거나 증분이 만든 꼴로 되돌린 뒤 다시 내려라",
			strings.Join(misshapen, "; "))
	}
	// 생존 표는 잃을 것이 거의 없어(downVolatileTables) 재기 전에 이 Tx 에서 비운다 - 다른 거절이 나면 함께 되감긴다. 휘발 기록 칸
	// (downVolatileColumns)은 비우지 않는다: 값은 DROP COLUMN 이 칸째 버리고(카탈로그만 바꾼다 - 행을 다시 쓰지 않는다), 재기(downRefusal)가
	// 그 칸의 값을 세지 않는다. 칸마다 UPDATE 로 비우면 값이 많은 원장에서 ACCESS EXCLUSIVE 를 쥔 채 표를 칸 수만큼 다시 쓰고 센다.
	for _, d := range plan {
		for _, t := range d.add.Tables {
			if _, ok := downVolatileTables[t]; !ok {
				continue
			}
			if _, err := tx.ExecContext(ctx, "DELETE FROM "+inLedger(t)); err != nil {
				return fmt.Errorf("생존 표 %s 를 비우지 못했다: %w", t, err)
			}
		}
	}
	var refused []string
	for _, d := range plan {
		why, err := downRefusal(ctx, tx, d)
		if err != nil {
			return err
		}
		if why != "" {
			refused = append(refused, why)
		}
	}
	if len(refused) > 0 {
		return fmt.Errorf("%s - 아무것도 바꾸지 않았다. 이 판에 머물거나, 판올림 전 사본으로 `fd migrate --rollback`(그 사본 뒤에 쓴 기록을 "+
			"잃는다)", strings.Join(refused, "; "))
	}
	for _, d := range plan {
		if err := dropAddition(ctx, tx, d); err != nil {
			return err
		}
		if err := restoreRetired(ctx, tx, d.add.Retired); err != nil {
			return err
		}
		// 잠금 증분(pg.LockOf)은 NOT NULL 만 걷는다 - 채운 값은 아래 판도 받는 값이라 그대로 둔다. 칸이 이미 NULL 을 받으면(표지가 안
		// 선 원장에서 그 증분이 아무것도 안 바꿨다) 그대로 지나간다.
		for _, c := range d.add.Locked {
			if _, err := tx.ExecContext(ctx, "ALTER TABLE "+inLedger(c.Table)+" ALTER COLUMN "+c.Column+" DROP NOT NULL"); err != nil {
				return fmt.Errorf("증분 %d 이 잠근 칸 %s.%s 의 NOT NULL 을 걷지 못했다: %w", d.m.To, c.Table, c.Column, err)
			}
		}
		if _, err := tx.ExecContext(ctx, `DELETE FROM `+tx.dialect().versionTable()+` WHERE version = ?`, d.m.To); err != nil {
			return fmt.Errorf("판 %d 기록을 지우지 못했다: %w", d.m.To, err)
		}
	}
	return nil
}

// downVolatileColumns 는 더한 칸 가운데 내림이 **값이 있어도** 칸째 지우는 휘발 기록 칸과 그 까닭이다(값을 세지도 비우지도 않는다 -
// downBody). 세션의 띄움 기록(증분 030)은 24시간 창
// 안에서만 읽는 관측이라(사람이 맡긴 일의 받는 계정) 비워도 잃는 것은 그 창의 받는 계정 고르기뿐이다 - 다시 올린 뒤 다음 세션 열기가 다시
// 적는다. 그래서 그 값이 있다는 이유로 판 내림을 막지 않는다(막으면 배포 뒤 SessionStart 한 번으로 되돌리기가 덤프뿐이 된다).
var downVolatileColumns = map[string]string{
	"session.launched_at":       launchVolatile,
	"session.launched_rel":      launchVolatile,
	"session.launched_attended": launchVolatile,
	// 물은 대화의 묶음(증분 035)은 쓸 때 정한 힌트다 - 비우면 이 판 앞처럼 지금 값(띄운 세션 행의 cc · 지금 카드 · 지금 세션 행의 cc)으로
	// 짓는다. 잃는 것은 비운 동안 쌓인 묶음뿐이다.
	"item.dispatched_cc":                 askerBindingVolatile,
	"notification.turn":                  askerBindingVolatile,
	"notification_attempt.cc_session_id": askerBindingVolatile,
	"item.created_cc":                    createdCCVolatile,
	"item.inherited_by":                  createdCCVolatile,
	"item.inherited_cc":                  createdCCVolatile,
	"item.dispatched_mark":               createdCCVolatile,
}

const askerBindingVolatile = "물은 대화의 묶음 - 비우면 지금 값으로 짓는다(이 판 앞의 동작)"

// createdCCVolatile 은 증분 040 의 사다리 묶음(만든 대화 · 후속이 물려받은 띄운 대화)의 까닭이다 - 39 는 그 칸들을 읽지 않는다. 이미 적힌
// 진입 기록의 물은 세션은 기록 payload 에 있어 비워도 바뀌지 않는다.
const createdCCVolatile = "진입 사다리의 묶음(만든 대화 · 물려받은 띄운 대화 · 띄움 표지) - 39 는 읽지 않는다"

const launchVolatile = "24시간 창의 띄움 기록 - 다음 세션 열기가 다시 적는다"

// downVolatileTables 는 새 표 가운데 내림이 **먼저 비우고** 내리는 생존 표와 그 까닭이다. 기기 점유 · 기기 세션 관측(증분 031)은 120초
// 생존 창 안에서만 뜻이 있는 관측이라 비워도 잃는 것은 그 창의 생존뿐이다 - 다시 올린 뒤 fd agent 의 다음 목록 PUT(60초마다)이 다시 채운다.
// 같은 증분의 시도 원장(notification_attempt)은 여기 없다 - 기기의 로컬 기록이 그 번호를 열쇠로 쓴다(downTableLoss).
var downVolatileTables = map[string]string{
	"device_report":  presenceVolatile,
	"device_session": presenceVolatile,
	// 기기 관측(증분 033)은 기기마다의 그림자다 - 공유 정본이 아니고, 수집기의 다음 관측(주기 30초 · 훅 찌르기)이 다시 채운다. 물음 · 답도
	// 다음 관측 응답이 다시 발급 · 다시 받는다.
	"observation_repo":     observationVolatile,
	"observation_worktree": observationVolatile,
	"observation_want":     observationVolatile,
	"observation_answer":   observationVolatile,
	// 서버 비밀(증분 034)은 서버가 뜰 때 없으면 새로 세운다(BoardMount). 잃는 것은 지금 보드 주소(탑재 이름)뿐이다 - 다시 올리면 새 이름이
	// 서고 사람은 그 주소로 다시 로그인한다.
	"server_secret": "화면 탑재 이름 - 서버가 다시 뜨면 새 값이 서고 사람은 새 보드 주소로 다시 로그인한다",
	// 대화 관측 보존(증분 036)은 물은 차례 관문의 생존 재료다 - 비면 판정은 「관측 없음」(열린 쪽)이고 다음 신호 · 기기 관측이 다시 채운다.
	"conversation_seen": "대화의 마지막 관측 시각 - 비면 관문이 열린 쪽이고 다음 신호가 다시 채운다",
	// 대화의 띄움 관측(증분 041)은 물은 대화 사다리의 자격 재료다 - 비면 모든 대화가 부적격(모름)이고 다음 SessionStart 가 다시 채운다. 비우는
	// 것이 옳기도 하다: 옛 판이 칸에만 남긴 띄움을 다시 올린 뒤 낡은 관측이 가리지 않는다.
	"conversation_launch": "대화의 마지막 띄움 관측 - 비면 물은 대화 자격이 모름이고 다음 SessionStart 가 다시 채운다",
	// 보드 답의 전달 상태(증분 043)는 받을 대화마다의 출력 시도 · 수령 표지다 - 42 는 이 표를 모르고 답은 계정 알림으로 그대로 닿는다. 비우면
	// 다시 올린 뒤 그 전의 답은 전달 줄 없이(계정 알림만) 남는다. id 가 무작위라 다시 올린 원장이 옛 수령 표지의 번호를 다시 내지 않는다.
	"answer_delivery": "보드 답의 전달 상태 - 비면 그 전의 답은 계정 알림으로만 닿고 다음 보드 고르기가 다시 채운다",
	// 대화 창의 증표 · 방문 세대 · 순번 · 끝 표지(증분 046)는 넘겨받기(pick --take)의 재료다 - 비면 모든 대화가 「창 기록 없음」이라 넘겨받기는
	// 거절 쪽이고(사람 회수만 남는다), 다음 띄움(SessionStart)이 창을 새로 발급하고 방문을 다시 적는다. 비우는 것이 옳기도 하다: 내린 동안
	// 옛 판이 띄운 대화의 방문이 빠져 있으므로, 남은 옛 방문으로 자격을 재면 그 사이의 다시 띄움을 못 본다. 카운터도 비운다 - 다시 올린 뒤
	// 첫 순번 발급이 원장 시계의 마이크로초에서 다시 세우므로(clockNext) 기기 파일 · 사건에 남은 옛 방문 번호보다 작아지지 않는다.
	"conversation_clock":  conversationWindowVolatile,
	"conversation_window": conversationWindowVolatile,
	"conversation_visit":  conversationWindowVolatile,
	"conversation_end":    conversationWindowVolatile,
	// 작업자 run 표시(증분 049)는 보드 칩만 그리는 표시 데이터다 - 업무는 이 표를 읽지 않는다. 비우면 잃는 것은 지금 떠 있는 「작업자 N」
	// 칩뿐이고 다음 작업자 띄움 · 끝 보고가 다시 채운다. 행이 있다고 거절하면 표시 하나가 배포 되돌리기를 막는다.
	"worker_run": "작업자 run 표시 - 비면 보드 칩만 사라지고 다음 띄움 · 끝 보고가 다시 채운다",
}

const conversationWindowVolatile = "대화 창의 증표 · 방문 세대 - 비면 넘겨받기가 거절 쪽이고 다음 띄움이 다시 채운다"

const observationVolatile = "기기마다의 관측 그림자 - 수집기의 다음 관측이 다시 채운다"

const presenceVolatile = "120초 생존 창의 관측 - fd agent 의 다음 목록 PUT 이 다시 채운다"

// downColumnRelease 는 더한 칸 가운데 사람이 값을 비울 길이 있는 칸과 그 명령이다(내림 거절 문구가 댄다). 개정 행의 칸(추가 전용)은
// 비울 길이 없어 없다.
var downColumnRelease = map[string]string{
	"item.subproject_pin": "카드마다 `fd project sub pin <항목> --auto` - 닫힌 카드의 고정도 푼다",
	// 부모 칸 둘은 한 짝이라 같은 길이다(부모 id 를 비우는 쓰기가 부모 프로젝트도 함께 비운다).
	"item.parent_project": parentRelease,
	"item.parent_id":      parentRelease,
}

// parentRelease 는 부모 칸 둘을 비우는 길이다. 그 명령은 계정 주체만 받는다(pin 과 같은 판정 - 공용 토큰 · 무인증은 403
// parent_forbidden) - 공용 토큰 · 무인증 원장도 add 의 parent 로 부모를 만들 수 있으므로, 뗄 주체를 먼저 갖추라고 같이 말한다.
const parentRelease = "자식 카드마다 `fd parent <항목> --none` - 닫힌 카드의 부모도 뗀다. 계정 기기 토큰(fd login)이 필요하다 - " +
	"공용 토큰 · 무인증 원장은 먼저 계정 기기를 만든다, 다른 프로젝트 카드면 --project <p>"

// downTableLoss 는 새 표 증분의 표마다 내림 거절 문구가 댈 「잃는 것」과 「되돌리는 길」이다. 없는 표는 개정 이력(추가 전용)이라 기본 문구다.
// 서버 보드의 저장된 보기 · 탭 자리(증분 028)는 설정이지만 남의 개인 보기는 관리자도 못 지우므로(있음을 안 알린다) 관리자가 비울 길이 없다 -
// 보기가 남은 원장의 되돌리기는 판올림 전 덤프다.
var downTableLoss = map[string]downLoss{"board_view": boardViewLoss, "board_view_pref": boardViewLoss,
	"notification": notificationLoss, "notification_target": notificationLoss, "notification_attempt": notificationLoss,
	"attachment": attachmentLoss, "attachment_ref": attachmentLoss}

// attachmentLoss 는 첨부 원장(증분 032)의 내림 문구다. 첨부 행 · 참조를 지우는 관리 길은 sha 하나씩이다(관리 화면의 「첨부 지우기」 -
// store.PurgeAttachment) - 많으면 판올림 전 덤프가 되돌리기다. 디스크의 바이트는 내림이 건드리지 않는다.
var attachmentLoss = downLoss{What: "첨부 · 첨부 참조 기록을",
	Way: "관리 화면(/admin)의 「첨부 지우기」로 sha 마다 지우거나(바이트도 함께 지운다), 판올림 전 덤프로 `fd migrate --rollback`" +
		"(덤프 자리 FD_BACKUP_DIR · --backup-dir, 그 덤프 뒤의 쓰기를 잃는다 - 디스크의 첨부 바이트는 그대로 남는다)"}

// downIndexGuards 는 인덱스를 지우기 전에 원장의 뜻을 재는 관문이다(더한 인덱스 이름 → 관문, 잠근 뒤 내림 Tx 에서 돈다). 인덱스만 더한
// 증분은 기록을 잃지 않지만, 그 판이 새로 읽기 시작한 기록을 아래 판이 안 읽으면 뜻이 바뀐다 - 그런 증분은 뜻이 바뀌는 행이 없을 때만
// 내린다. 관문은 빈 글이면 통과, 아니면 거절 사유다.
var downIndexGuards = map[string]func(context.Context, Reader) (string, error){
	"event_asker_handoff_by_item": handoffDownRefusal,
}

// downLoss 는 내림이 잃는 것(What)과 되돌리는 길(Way)이다.
type downLoss struct{ What, Way string }

var boardViewLoss = downLoss{What: "저장된 보기 · 탭 자리를",
	Way: "보기는 저마다 주인(개인) · 만든 사람이나 관리자(공용)가 화면에서만 지운다 - 남의 개인 보기를 비울 관리 길은 없다. " +
		"되돌리려면 판올림 전 덤프로 `fd migrate --rollback`(덤프 자리 FD_BACKUP_DIR · --backup-dir, 그 덤프 뒤의 쓰기를 잃는다)"}

// notificationLoss 는 알림 원장(증분 029 · 031)의 내림 문구다. 알림 · 시도를 지우는 관리 길은 없다(카드 · 프로젝트를 지우면 함께
// 지워진다) - 알림 · 시도가 남은 원장, 또는 번호를 낸 적이 있는 원장의 되돌리기는 판올림 전 덤프다.
var notificationLoss = downLoss{What: "알림 · 받는 계정 · 확인 · 전달 시도 기록을",
	Way: "알림만 지우는 길은 없다. 되돌리려면 판올림 전 덤프로 `fd migrate --rollback`(덤프 자리 FD_BACKUP_DIR · --backup-dir, " +
		"그 덤프 뒤의 쓰기를 잃는다)"}

// downRefusal 은 잠근 뒤 증분 하나를 내리면 무엇을 잃는가다. 빈 글이면 잃을 것이 없다. 새 표 갈래는 행이 있는 표, 새 칸 갈래는
// 값이 있는 칸과 그 증분이 만들지 않은 채 칸에 걸린 것을 댄다. 어느 갈래든 지울 인덱스가 그 증분이 만든 꼴이 아니면(없거나 · 다른
// 표 · 다른 칸 · 다른 부분 WHERE) 댄다 - 이름만 보고 지우면 같은 이름으로 다시 만든 남의 인덱스를 지운다. 칸 갈래는 그 증분이 단 CHECK
// 이름이 칸의 표에 다른 꼴로 있어도 댄다(addedCheckRefusal). 폐기 갈래는 되살릴 이름이 원장 스키마에 이미 있으면 댄다(retiredRefusal).
func downRefusal(ctx context.Context, tx *txConn, d downStep) (string, error) {
	var why []string
	for _, shape := range []func(context.Context, *txConn, downStep) (string, error){addedIndexRefusal, addedCheckRefusal, retiredRefusal} {
		w, err := shape(ctx, tx, d)
		if err != nil {
			return "", err
		}
		if w != "" {
			why = append(why, w)
		}
	}
	for _, name := range d.add.Indexes {
		guard, ok := downIndexGuards[name]
		if !ok {
			continue
		}
		w, err := guard(ctx, tx)
		if err != nil {
			return "", err
		}
		if w != "" {
			why = append(why, fmt.Sprintf("증분 %d(%s)를 내리면 %s", d.m.To, d.m.Name, w))
		}
	}
	var busy []string
	loss := downLoss{What: "추가 전용 개정을"}
	for _, t := range d.add.Tables {
		var n int64
		if err := tx.QueryRowContext(ctx, "SELECT count(*) FROM "+inLedger(t)).Scan(&n); err != nil {
			return "", fmt.Errorf("표 %s 의 행을 세지 못했다: %w", t, err)
		}
		if n > 0 {
			busy = append(busy, fmt.Sprintf("%s %d행", t, n))
			if l, ok := downTableLoss[t]; ok {
				loss = l
			}
		}
	}
	if len(busy) > 0 {
		w := fmt.Sprintf("증분 %d(%s)의 표에 행이 있다(%s) - 내리면 %s 잃는다", d.m.To, d.m.Name, strings.Join(busy, " · "), loss.What)
		if loss.Way != "" {
			w += "(" + loss.Way + ")"
		}
		why = append(why, w)
		return strings.Join(why, "; "), nil
	}
	issued, issuedLoss, err := issuedIdentities(ctx, tx, d.add.Tables)
	if err != nil {
		return "", err
	}
	if len(issued) > 0 {
		w := fmt.Sprintf("증분 %d(%s)의 표가 번호를 낸 적이 있다(%s) - 표가 비어도 내렸다 다시 올리면 같은 번호를 다시 내 옛 화면 · "+
			"기록의 번호가 새 행을 가리킨다", d.m.To, d.m.Name, strings.Join(issued, " · "))
		if issuedLoss.Way != "" {
			w += "(" + issuedLoss.Way + ")"
		}
		why = append(why, w)
		return strings.Join(why, "; "), nil
	}
	var filled, foreign, release []string
	for _, c := range d.add.Columns {
		var n int64
		if _, volatile := downVolatileColumns[c.Table+"."+c.Col.Name]; !volatile { // 휘발 기록 칸은 값이 있어도 칸째 버린다(downBody)
			if err := tx.QueryRowContext(ctx, "SELECT count(*) FROM "+inLedger(c.Table)+" WHERE "+c.Col.Name+" IS NOT NULL").Scan(&n); err != nil {
				return "", fmt.Errorf("칸 %s.%s 의 값을 세지 못했다: %w", c.Table, c.Col.Name, err)
			}
		}
		if n > 0 {
			filled = append(filled, fmt.Sprintf("%s.%s %d행", c.Table, c.Col.Name, n))
			if r, ok := downColumnRelease[c.Table+"."+c.Col.Name]; ok && !slices.Contains(release, r) {
				release = append(release, r)
			}
		}
		deps, err := addedColumnDependents(ctx, tx, c, d.add.Indexes)
		if err != nil {
			return "", err
		}
		foreign = append(foreign, deps...)
	}
	if len(filled) > 0 {
		w := fmt.Sprintf("증분 %d(%s)의 칸에 값이 있다(%s) - 내리면 그 값을 잃는다", d.m.To, d.m.Name, strings.Join(filled, " · "))
		if len(release) > 0 {
			w += "(값을 비우는 길: " + strings.Join(release, " · ") + ")"
		}
		why = append(why, w)
	}
	if len(foreign) > 0 {
		why = append(why, fmt.Sprintf("증분 %d(%s)의 칸에 그 증분이 만들지 않은 것이 걸려 있다(%s) - 칸을 지우면 Postgres 가 그것을 말없이 "+
			"함께 지운다. 그것을 먼저 치워라", d.m.To, d.m.Name, strings.Join(foreign, " · ")))
	}
	return strings.Join(why, "; "), nil
}

// issuedIdentities 는 새 표 tables 가운데 identity 칸이 번호를 한 번이라도 낸 것(「표.칸 마지막 n」)과 그 표의 내림 문구다. 비었으면
// 낸 적이 없다. 잠근 뒤에 잰다.
//
// ★ 빈 표만 보면 모자라다: 번호를 낸 뒤 행이 모두 지워진(카드 삭제의 CASCADE) 표를 내렸다 다시 올리면 identity 가 1 부터 다시 나와,
// 사람이 옛 화면에서 본 번호(`fd inbox ack <id>`)가 새 행을 친다. 시퀀스의 is_called 가 참이면 낸 적이 있다.
func issuedIdentities(ctx context.Context, tx *txConn, tables []string) ([]string, downLoss, error) {
	var out []string
	loss := downLoss{}
	for _, name := range tables {
		for _, t := range pg.PGOnlyTables() {
			if t.Name != name {
				continue
			}
			col, ok := t.Identity()
			if !ok {
				continue
			}
			var seq sql.NullString
			if err := tx.QueryRowContext(ctx, `SELECT pg_get_serial_sequence(?, ?)`, inLedger(name), col.Name).Scan(&seq); err != nil {
				return nil, loss, fmt.Errorf("표 %s 의 번호 시퀀스를 찾지 못했다: %w", name, err)
			}
			if !seq.Valid {
				return nil, loss, fmt.Errorf("표 %s 의 %s 칸에 번호 시퀀스가 없다 - 증분이 만든 꼴이 아니다", name, col.Name)
			}
			var called bool
			var last int64
			if err := tx.QueryRowContext(ctx, "SELECT is_called, last_value FROM "+seq.String).Scan(&called, &last); err != nil {
				return nil, loss, fmt.Errorf("시퀀스 %s 를 읽지 못했다: %w", seq.String, err)
			}
			if called {
				out = append(out, fmt.Sprintf("%s.%s 마지막 %d", name, col.Name, last))
				if l, ok := downTableLoss[name]; ok {
					loss = l
				}
			}
		}
	}
	return out, loss, nil
}

// addedIndexRefusal 은 증분 d 가 더한 인덱스 가운데 대상에 그 증분이 만든 꼴(pg.AddedIndexOf - 표 · 칸 · 부분 WHERE 를 담은
// pg_get_indexdef 정규형)로 있지 않은 것의 사유다(없으면 빈 글). 잠근 뒤에 잰다 - 표 잠금이 그 사이의 다시 만들기를 막는다.
func addedIndexRefusal(ctx context.Context, tx *txConn, d downStep) (string, error) {
	var bad []string
	for _, name := range d.add.Indexes {
		want, ok := pg.AddedIndexOf(name)
		if !ok {
			bad = append(bad, name+"(증분이 만든 꼴을 이 판이 모른다)")
			continue
		}
		var got string
		err := tx.QueryRowContext(ctx, `SELECT pg_get_indexdef(i.oid) FROM pg_class i JOIN pg_namespace n ON n.oid = i.relnamespace
			WHERE n.nspname = ? AND i.relname = ? AND i.relkind = 'i'`, ledgerSchema, name).Scan(&got)
		switch {
		case errors.Is(err, sql.ErrNoRows):
			bad = append(bad, name+"(없다)")
		case err != nil:
			return "", fmt.Errorf("인덱스 %s 의 정의를 읽지 못했다: %w", name, err)
		case got != want.Def:
			bad = append(bad, fmt.Sprintf("%s(지금 %q - 증분은 %q)", name, got, want.Def))
		}
	}
	if len(bad) == 0 {
		return "", nil
	}
	return fmt.Sprintf("증분 %d(%s)가 만든 인덱스가 그 꼴로 있지 않다(%s) - 같은 이름의 남의 인덱스를 지우지 않는다. 그 이름을 비우거나 "+
		"증분이 만든 꼴로 되돌려라", d.m.To, d.m.Name, strings.Join(bad, " · ")), nil
}

// addedCheckRefusal 은 증분 d 가 더한 칸의 CHECK 가운데, 그 이름의 제약이 칸의 표(원장 스키마)에 증분이 만든 꼴(pg.PGOnlyColumnOf 의
// CheckDef)과 다르게 있는 것의 사유다(없으면 빈 글). 없는 것은 잃을 것이 없어 지나간다 - 다시 올리면 증분이 다시 단다.
//
// ★ 왜 칸 의존(addedColumnDependents)과 따로 재나: 그 재기는 칸에 걸린 것만 본다. 같은 이름의 제약이 칸을 안 보는 꼴(`CHECK (rev > 0)`)로
// 바뀌어 있으면 거기 안 잡히고, 칸을 지워도 그 제약은 남아 판 24 로 내려간 뒤 다음 24→25 가 그 이름에 부딪힌다. 표 + 이름으로 찾는다.
func addedCheckRefusal(ctx context.Context, tx *txConn, d downStep) (string, error) {
	var bad []string
	for _, c := range d.add.Columns {
		if c.Check == "" {
			continue
		}
		want, ok := pg.PGOnlyColumnOf(c.Table, c.Col.Name)
		if !ok || want.Check != c.Check {
			bad = append(bad, c.Check+"(증분이 만든 꼴을 이 판이 모른다)")
			continue
		}
		var got string
		err := tx.QueryRowContext(ctx, `SELECT pg_get_constraintdef(k.oid) FROM pg_constraint k JOIN pg_class t ON t.oid = k.conrelid
			JOIN pg_namespace n ON n.oid = t.relnamespace WHERE n.nspname = ? AND t.relname = ? AND k.conname = ?`,
			ledgerSchema, c.Table, c.Check).Scan(&got)
		switch {
		case errors.Is(err, sql.ErrNoRows):
		case err != nil:
			return "", fmt.Errorf("제약 %s.%s 의 정의를 읽지 못했다: %w", c.Table, c.Check, err)
		case got != want.CheckDef:
			bad = append(bad, fmt.Sprintf("%s.%s(지금 %q - 증분은 %q)", c.Table, c.Check, got, want.CheckDef))
		}
	}
	if len(bad) == 0 {
		return "", nil
	}
	return fmt.Sprintf("증분 %d(%s)가 단 CHECK 이름의 제약이 그 꼴로 있지 않다(%s) - 칸만 지우면 그 제약이 남아 다시 올릴 때 그 이름에 "+
		"부딪힌다. 그 이름을 비우거나 증분이 만든 꼴로 되돌려라", d.m.To, d.m.Name, strings.Join(bad, " · ")), nil
}

// volatileShapeQuery 는 원장 스키마의 표 하나의 꼴이다: 칸(이름 · 종류 · NOT NULL · 기본값, 선언 순서)과 제약(종류 · 정의, 정렬)과 제약 밖
// 인덱스(정의, 정렬). 표가 없으면 행이 없다. 제약 정의의 참조 표 이름은 search_path 에 따라 찍히므로 내림 Tx 가 원장 스키마에 묶은 뒤 잰다.
const volatileShapeQuery = `SELECT
	  COALESCE((SELECT string_agg(a.attname || ' ' || format_type(a.atttypid, a.atttypmod) ||
	      CASE WHEN a.attnotnull THEN ' not null' ELSE '' END || COALESCE(' default ' || pg_get_expr(d.adbin, d.adrelid), ''), ', ' ORDER BY a.attnum)
	    FROM pg_attribute a LEFT JOIN pg_attrdef d ON d.adrelid = a.attrelid AND d.adnum = a.attnum
	    WHERE a.attrelid = c.oid AND a.attnum > 0 AND NOT a.attisdropped), '') || ' | ' ||
	  COALESCE((SELECT string_agg(k.contype::text || ' ' || pg_get_constraintdef(k.oid), '; ' ORDER BY k.contype::text, pg_get_constraintdef(k.oid))
	    FROM pg_constraint k WHERE k.conrelid = c.oid), '') || ' | ' ||
	  COALESCE((SELECT string_agg(pg_get_indexdef(i.indexrelid), '; ' ORDER BY pg_get_indexdef(i.indexrelid))
	    FROM pg_index i WHERE i.indrelid = c.oid AND NOT EXISTS (SELECT 1 FROM pg_constraint k WHERE k.conindid = i.indexrelid)), '')
	FROM pg_class c JOIN pg_namespace n ON n.oid = c.relnamespace WHERE n.nspname = ? AND c.relname = ? AND c.relkind = 'r'`

// volatileShapeRefusal 은 생존 표 table 이 원장 스키마에 증분 d 가 만든 꼴(downVolatileShapes)로 있지 않을 때의 사유다(같으면 빈 글). 잠근
// 뒤에 잰다. 꼴을 이 판이 모르면(목록에 없음) 거절이다 - 모르는 것을 같다고 치지 않는다.
func volatileShapeRefusal(ctx context.Context, tx *txConn, d downStep, table string) (string, error) {
	want, ok := downVolatileShapes[table]
	if !ok {
		return fmt.Sprintf("증분 %d(%s)의 생존 표 %s 의 꼴을 이 판이 모른다 - 비우지 않는다", d.m.To, d.m.Name, table), nil
	}
	var got string
	switch err := tx.QueryRowContext(ctx, volatileShapeQuery, ledgerSchema, table).Scan(&got); {
	case errors.Is(err, sql.ErrNoRows):
		return fmt.Sprintf("증분 %d(%s)의 생존 표 %s 가 원장 스키마에 없다", d.m.To, d.m.Name, table), nil
	case err != nil:
		return "", fmt.Errorf("생존 표 %s 의 꼴을 읽지 못했다: %w", table, err)
	case got != want:
		return fmt.Sprintf("증분 %d(%s)의 생존 표 %s 가 그 증분이 만든 꼴이 아니다(지금 %q) - 같은 이름의 남의 표를 비우지 않는다", d.m.To,
			d.m.Name, table, got), nil
	}
	return "", nil
}

// retiredRefusal 은 폐기 증분 d 를 내릴 때 되살릴 이름이 원장 스키마에 이미 있는 것의 사유다(없으면 빈 글 - 더하기 갈래도 빈 글).
// 이름은 그 표 · 기본키 색인 · 기준선이 그 표에 거는 색인이고(pg.BaselineDDL), 관계(pg_class - 표 · 뷰 · 색인 · 시퀀스 무엇이든)와 형
// (pg_type - 표 이름은 같은 이름의 행 형을 함께 짓는다)으로 찾는다. 잠근 뒤에 잰다.
//
// ★ 왜 미리 재나: 이름이 부딪히면 CREATE 가 실패해 통째로 되감기긴 하지만 사유 없는 Postgres 오류만 남고, 기본키 색인 이름은 부딪혀도
// Postgres 가 다른 이름(…_pkey1)을 지어 말없이 기준선과 다른 표가 선다. 남이 같은 이름으로 만든 것을 덮지도 지우지도 않는다 - 거절한다.
// ★ 원장 스키마만 본다(ledgerSchema). search_path 앞 스키마의 동명 표는 되살리기가 건드리지 않으므로 막지 않는다(restoreRetired).
func retiredRefusal(ctx context.Context, tx *txConn, d downStep) (string, error) {
	if d.add.Retired == "" {
		return "", nil
	}
	_, names, ok := pg.BaselineDDL(d.add.Retired)
	if !ok {
		return fmt.Sprintf("증분 %d(%s)가 지운 표 %s 의 기준선 꼴을 이 판이 못 읽는다", d.m.To, d.m.Name, d.add.Retired), nil
	}
	var taken []string
	for _, n := range names {
		kind, ok, err := ledgerRelKind(ctx, tx, n)
		if err != nil {
			return "", fmt.Errorf("이름 %s 가 원장에 있는지 재지 못했다: %w", n, err)
		}
		if ok {
			taken = append(taken, fmt.Sprintf("%s(relkind %s)", n, kind))
		}
	}
	var types int64
	if err := tx.QueryRowContext(ctx, `SELECT count(*) FROM pg_type t JOIN pg_namespace s ON s.oid = t.typnamespace
		WHERE s.nspname = ? AND t.typname = ?`, ledgerSchema, d.add.Retired).Scan(&types); err != nil {
		return "", fmt.Errorf("형 %s 가 원장에 있는지 재지 못했다: %w", d.add.Retired, err)
	}
	if types > 0 && len(taken) == 0 {
		taken = append(taken, d.add.Retired+"(형)")
	}
	if len(taken) == 0 {
		return "", nil
	}
	return fmt.Sprintf("증분 %d(%s)가 지운 표 %s 를 되살릴 이름이 원장 스키마(%s)에 이미 있다(%s) - 남이 만든 것을 덮지 않는다. 그 이름을 "+
		"비우고 다시 내려라", d.m.To, d.m.Name, d.add.Retired, ledgerSchema, strings.Join(taken, " · ")), nil
}

// restoreRetired 는 폐기 증분이 지운 표 table 을 기준선의 꼴 그대로 빈 채로 되살린다(table 이 비면 할 일이 없다). 기준선의 그 표 문장
// (pg.BaselineDDL - 사본을 두지 않는다)을 소유 역할로 돌려(downBody 가 이미 바꿔 탔다) 주인 · FK · CHECK · 유일 색인이 기준선과 같고, 앱
// 역할에 기준선과 같은 행 권한(SELECT · INSERT · UPDATE · DELETE)을 같은 트랜잭션에서 준다. 「이름이 이미 있음」은 잠근 뒤의 재기
// (retiredRefusal)가 먼저 거절했다.
//
// ★ 기준선 문장은 이름만 적는다(`CREATE TABLE session_inbox (… REFERENCES session(id) …)`). 그래서 이름 찾기가 원장 스키마에 묶인 뒤에
// 돌린다 - downBody 가 Tx 첫머리에서 묶는다(engine.ledgerPin - 판올림 증분과 같은 묶음). 안 묶으면 search_path 앞 스키마에 표가 생기거나
// 그 스키마의 동명 표를 FK 가 가리킨다. 권한은 원장 스키마로 한정한 이름에 준다(inLedger).
func restoreRetired(ctx context.Context, tx *txConn, table string) error {
	if table == "" {
		return nil
	}
	stmts, _, ok := pg.BaselineDDL(table)
	if !ok {
		return fmt.Errorf("폐기 표 %s 의 기준선 꼴을 읽지 못했다", table)
	}
	for _, q := range stmts {
		if _, err := tx.ExecContext(ctx, q); err != nil {
			return fmt.Errorf("폐기 표 %s 를 되살리지 못했다: %w", table, err)
		}
	}
	if _, err := tx.ExecContext(ctx, "GRANT SELECT, INSERT, UPDATE, DELETE ON "+inLedger(table)+" TO "+pg.AppRole); err != nil {
		return fmt.Errorf("되살린 표 %s 에 앱 역할 권한을 주지 못했다: %w", table, err)
	}
	return nil
}

// ledgerSchema 는 원장 객체가 사는 스키마다. 내림의 재기 · 잠금 · 지우기가 이 하나로 같은 객체를 가리킨다(inLedger).
const ledgerSchema = "public"

// inLedger 는 원장 스키마로 한정한 객체 이름이다. name 은 증분 SQL 에서 읽은 식별자(pg.AdditionOf - `[a-z_][a-z0-9_]*`)다.
func inLedger(name string) string { return ledgerSchema + "." + name }

// ledgerRelKind 는 원장 스키마(ledgerSchema)에 이름 name 인 관계(표 · 뷰 · 색인 · 시퀀스 · 복합 형 무엇이든)가 있으면 그 relkind 다(없으면
// ok 가 거짓). 이름만 풀지 않고(to_regclass) 카탈로그를 스키마로 못 박아 읽는다 - search_path 앞 스키마의 동명 객체를 원장 것으로 읽지
// 않는다. 이관 · 대조의 모양 재기(pgOnlyPristine · retiredAbsent)와 내림의 이름 재기(retiredRefusal)가 이 하나를 지난다.
func ledgerRelKind(ctx context.Context, q Reader, name string) (kind string, ok bool, err error) {
	err = q.QueryRowContext(ctx, `SELECT c.relkind::text FROM pg_class c JOIN pg_namespace n ON n.oid = c.relnamespace
		WHERE n.nspname = ? AND c.relname = ?`, ledgerSchema, name).Scan(&kind)
	if errors.Is(err, sql.ErrNoRows) {
		return "", false, nil
	}
	return kind, err == nil, err
}

// addedColumnDependents 는 더한 칸 c 에 걸린 것(pg_depend 가 그 칸을 가리키는 객체) 가운데 증분이 만들지 않은 것의 설명이다. 증분이
// 만든 것은 그 칸의 CHECK 제약(c.Check 이름 · 카탈로그의 CheckDef 꼴)과 그 증분의 부분 색인(indexes - 꼴은 addedIndexRefusal 이
// 잰다)뿐이다 - 이름이 같아도 꼴이 다르면 남의 것이다(칸을 지우면 Postgres 가 그것을 말없이 함께 지운다).
//
// ★ 왜 재나: `ALTER TABLE … DROP COLUMN` 은 CASCADE 없이도 그 칸을 쓰는 색인 · 표 제약을 말없이 함께 지운다(뷰처럼 표 밖의 것만
// 거절한다). 누가 그 칸에 색인 · 제약을 더했다면 내림이 그것을 잃는다 - 내림은 잃는 것이 없을 때만 선다.
func addedColumnDependents(ctx context.Context, tx *txConn, c pg.AddedColumn, indexes []string) ([]string, error) {
	var out []string
	err := eachRow(ctx, tx, `
		SELECT pg_describe_object(d.classid, d.objid, d.objsubid),
		  COALESCE((SELECT k.conname::text || ' ' || pg_get_constraintdef(k.oid) FROM pg_constraint k
		    WHERE d.classid = 'pg_constraint'::regclass AND k.oid = d.objid), ''),
		  COALESCE((SELECT i.relname::text FROM pg_class i
		    WHERE d.classid = 'pg_class'::regclass AND i.oid = d.objid AND i.relkind = 'i'), '')
		FROM pg_depend d
		JOIN pg_class t ON t.oid = d.refobjid
		JOIN pg_namespace n ON n.oid = t.relnamespace
		JOIN pg_attribute a ON a.attrelid = t.oid AND a.attnum = d.refobjsubid
		WHERE d.refclassid = 'pg_class'::regclass AND n.nspname = ? AND t.relname = ? AND a.attname = ?
		ORDER BY 1`, []any{ledgerSchema, c.Table, c.Col.Name}, c.Table+"."+c.Col.Name+" 에 걸린 것", func(r *rowSet) error {
		var desc, con, idx string
		if err := r.Scan(&desc, &con, &idx); err != nil {
			return err
		}
		// 인덱스는 이름으로 빼도 된다 - 같은 이름의 꼴은 같은 재기(downRefusal 의 addedIndexRefusal)가 따로 잰다.
		if ownCheck(c, con) || (idx != "" && slices.Contains(indexes, idx)) {
			return nil
		}
		out = append(out, desc)
		return nil
	})
	return out, err
}

// ownCheck 는 「이름 정의」 꼴의 제약 desc 가 더한 칸 c 에 증분이 단 CHECK 와 이름 · 꼴(카탈로그의 CheckDef - pg.PGOnlyColumnOf)이 모두
// 같은가다. 소속 표는 꼴이 가린다 - 칸의 CHECK 는 그 칸의 표에만 걸리고, 다른 표의 제약(FK 따위)은 꼴이 다르다.
func ownCheck(c pg.AddedColumn, desc string) bool {
	want, ok := pg.PGOnlyColumnOf(c.Table, c.Col.Name)
	return ok && c.Check != "" && want.Check == c.Check && desc == want.Check+" "+want.CheckDef
}

// dropAddition 은 잰 뒤 증분 하나가 더한 것을 거꾸로 지운다: 새 표 갈래는 표를, 그 밖은 색인을 거꾸로 지우고 새 칸 갈래는 그 뒤에
// 칸을 거꾸로 지운다(칸의 CHECK 제약은 칸과 함께 간다 - 그 이름 · 꼴은 addedCheckRefusal 이 같은 표에서 쟀다). 이름은 모두 원장
// 스키마로 한정한다(inLedger).
func dropAddition(ctx context.Context, tx *txConn, d downStep) error {
	for i := len(d.add.Tables) - 1; i >= 0; i-- {
		if _, err := tx.ExecContext(ctx, "DROP TABLE "+inLedger(d.add.Tables[i])); err != nil {
			return fmt.Errorf("표 %s 를 지우지 못했다: %w", d.add.Tables[i], err)
		}
	}
	for i := len(d.add.Indexes) - 1; i >= 0; i-- {
		if _, err := tx.ExecContext(ctx, "DROP INDEX "+inLedger(d.add.Indexes[i])); err != nil {
			return fmt.Errorf("인덱스 %s 를 지우지 못했다: %w", d.add.Indexes[i], err)
		}
	}
	for i := len(d.add.Columns) - 1; i >= 0; i-- {
		c := d.add.Columns[i]
		if _, err := tx.ExecContext(ctx, "ALTER TABLE "+inLedger(c.Table)+" DROP COLUMN "+c.Col.Name); err != nil {
			return fmt.Errorf("칸 %s.%s 를 지우지 못했다: %w", c.Table, c.Col.Name, err)
		}
	}
	return nil
}

// applyBase 는 빈 DB 에 기준선을 깐다. 준비 · 기준선 · 판 행이 한 트랜잭션(pgBaseline 단)이다 - 끊기면 통째로 되감겨 빈
// DB 로 남는다.
func (s *Store) applyBase(ctx context.Context, sess *migrateSession) error {
	return s.applySteps(ctx, sess, []Migration{pgBaseline})
}

// applySteps 는 고른 증분을 차례로 얹는다. **한 단이 한 트랜잭션이다** — 중간에 끊겨도 얹힌 단까지는 버전 기록과
// 실제 스키마가 일치하고, 그러면 다음 실행이 남은 단부터 이어서 얹는다. 트랜잭션은 실행기 세션(sess) 위에서 연다.
func (s *Store) applySteps(ctx context.Context, sess *migrateSession, steps []Migration) error {
	for _, m := range steps {
		if err := s.applyStep(ctx, sess, m); err != nil {
			return err
		}
	}
	return nil
}

// applyStep 은 증분 하나를 한 트랜잭션으로 얹는다.
//
// ★ **증분 트랜잭션은 업무 쓰기와 같은 전역 잠금을 잡는다**(txWrite). 잠금이 다르면 DDL 도중에 업무 쓰기가
// 끼어 반쯤 바뀐 스키마 위에서 커밋할 수 있다. 같은 잠금이면 적용이 도는 동안 들어온 쓰기는 적용이 끝날
// 때까지 기다린다(pg_tx_test.go 의 DDL 중 쓰기 시험). SQLite 는 BEGIN IMMEDIATE 라 원래 그렇다. Postgres 는 실행기
// 세션이 그 잠금을 이미 쥐고 있고, 트랜잭션을 그 세션에서 열므로 곧장 받는다(migrateSession 의 ★).
func (s *Store) applyStep(ctx context.Context, sess *migrateSession, m Migration) error {
	return s.stepTx(ctx, sess, m, stepBody)
}

// stepTx 는 증분 트랜잭션 하나다: 실행기 세션 트랜잭션(sessionTx) 안에서 body 를 돌리고, 커밋하면 적용 로그를 남긴다.
// 안의 일(stepBody)과 가른 것은 수명 규칙(어느 길로 나가도 닫는다)을 따로 재려고다.
func (s *Store) stepTx(ctx context.Context, sess *migrateSession, m Migration, body func(context.Context, *txConn, Migration) error) error {
	start := time.Now()
	err := s.sessionTx(ctx, sess, fmt.Sprintf("증분 %d(%s)", m.To, m.Name), func(ctx context.Context, tx *txConn) error {
		return body(ctx, tx, m)
	})
	if err != nil {
		return err
	}
	s.log.Info("증분 적용 완료",
		"path", s.path, "version", m.To, "reason", m.Name,
		"duration", time.Since(start).Seconds())
	return nil
}

// sessionTx 는 실행기 세션(sess) 위 쓰기 트랜잭션 하나의 수명이다: 열고 → body → 커밋, 실패하면 되감는다. 증분 적용
// (stepTx)과 원장 옮기기(transferInto - 이관)가 쓴다 - 둘 다 실행기가 쥔 세 세션 잠금과 같은 연결에서 돌아야 한다(txSpec.on).
// what 은 오류 문구의 머리다. 끝에서 오류를 한 번 옮긴다(asFault) - 잠금 대기 초과(55P03)도 Tx 와 같은 *TxFault 로 나간다.
//
// ★ 열자마자 되감기를 미뤄 둔다(defer). body 가 패닉이면 명시 롤백을 건너뛰는데, 그러면 트랜잭션이 열린 채로 세션 해제
// (migrateSession.release)까지 올라가고 *sql.Conn 의 Close 가 열린 트랜잭션이 끝나기를 영영 기다린다 - 패닉이 밖으로
// 나가지도 못하고 실행기가 선다. defer 는 세션 해제보다 먼저 돈다(안쪽 함수의 defer 가 먼저다). 커밋한 뒤의 되감기는
// sql.ErrTxDone 으로 아무것도 안 한다.
// errRollbackFailed 는 sessionTx 의 되감기가 실패했다는 표지다. body 오류(예: 예행의 errDryRun)와 함께 싸여 나간다.
var errRollbackFailed = errors.New("롤백도 실패")

func (s *Store) sessionTx(ctx context.Context, sess *migrateSession, what string, body func(context.Context, *txConn) error) (err error) {
	defer func() { err = asFault(err) }()
	tx, err := s.begin(ctx, txSpec{kind: txWrite, on: sess})
	if err != nil {
		return fmt.Errorf("%s 트랜잭션 시작 실패(path=%q): %w", what, s.path, err)
	}
	defer func() { _ = tx.Rollback() }()
	if err := body(ctx, tx); err != nil {
		if rbErr := tx.Rollback(); rbErr != nil && !errors.Is(rbErr, sql.ErrTxDone) {
			return fmt.Errorf("%s 실패(path=%q): %w (%w: %v)", what, s.path, err, errRollbackFailed, rbErr)
		}
		return fmt.Errorf("%s 실패(path=%q): %w", what, s.path, err)
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("%s 커밋 실패(path=%q): %w", what, s.path, err)
	}
	return nil
}

// stepBody 는 증분 트랜잭션 안의 일이다: 판을 다시 재고 → (소유 역할로) 폐기 증분이면 지울 표를 잠가 기준선 모양인지 재고(retireGate) →
// SQL 을 돌리고 → 판을 적는다.
//
// ★ 기준선 단(m.base)은 역할을 SQL 이 스스로 바꿔 탄다 - 준비(pg/bootstrap.sql)는 역할을 만들고 스키마 권한을 주므로
// 접속한 초사용자로 돌아야 한다. 판 행은 두 갈래 모두 소유 역할로 적는다(앱 역할은 그 표를 읽기만 한다).
// 기준선 단은 판을 적기 전에 로케일을 잰다. 거절이면 준비 · 표가 함께 되감겨 빈 DB 로 남는다.
//
// ★ 증분 단은 첫 문장으로 이름 찾기를 원장 스키마에 묶는다(engine.ledgerPin) - 판 재기 · 증분 SQL · 판 행이 모두 원장의 것을
// 가리킨다. 기준선 단은 준비가 스스로 정하므로 묶지 않되, 판 행만은 원장 스키마로 한정해 적는다(engine.versionTable) - 기준선이
// 다른 스키마에 깔렸으면 판 행을 못 적어 통째로 되감긴다.
func stepBody(ctx context.Context, tx *txConn, m Migration) error {
	eng := tx.dialect()
	if pin := eng.ledgerPin(); pin != "" && !m.base {
		if _, err := tx.ExecContext(ctx, pin); err != nil {
			return fmt.Errorf("이름 찾기를 원장 스키마에 묶지 못했다: %w", err)
		}
	}
	if err := stepReady(ctx, tx, m); err != nil {
		return err
	}
	role := eng.stepRole()
	if role != "" && !m.base {
		if _, err := tx.ExecContext(ctx, role); err != nil {
			return fmt.Errorf("소유 역할로 바꾸지 못했다: %w", err)
		}
	}
	if err := retireGate(ctx, tx, m); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, m.SQL); err != nil {
		return fmt.Errorf("적용 실패: %w", err)
	}
	if m.base {
		if err := localeGate(ctx, tx); err != nil {
			return err
		}
		if role != "" {
			if _, err := tx.ExecContext(ctx, role); err != nil {
				return fmt.Errorf("소유 역할로 바꾸지 못했다: %w", err)
			}
		}
	}
	if _, err := tx.ExecContext(ctx,
		`INSERT INTO `+eng.versionTable()+`(version, applied_at) VALUES (?, ?)`, m.To, fmtTime(time.Now())); err != nil {
		return fmt.Errorf("버전 기록 실패: %w", err)
	}
	return nil
}

// stepReady 는 증분을 얹기 직전, 잠금 안에서 판을 다시 잰다.
//
// ★ 판정은 트랜잭션 밖에서 읽은 판으로 했다. 그 사이에 다른 실행기가 같은 단을 얹었으면(자기 잠금이 없는 SQLite 판을 두
// 프로세스가 돌렸다) 여기서 멈춘다. Postgres 는 실행기 세션이 세 잠금을 쥔 채 판을 읽으므로 그런 일이 없지만, 같은 판정을
// 한 벌로 두려고 두 엔진이 함께 탄다. 이것이 없으면 같은 증분이 두 번 얹혀 DDL 이 「이미 있다」로 죽거나, 멱등인 증분이면
// 판 행이 두 번 적힌다.
func stepReady(ctx context.Context, tx *txConn, m Migration) error {
	hasTable, v, objects, err := readMigrationState(ctx, tx)
	if err != nil {
		return err
	}
	switch {
	case m.base && (hasTable || objects > 0):
		return fmt.Errorf("기준선은 빈 DB 에만 깐다 - 판 표 %t · 객체 %d개가 있다"+
			"(판을 잰 뒤에 다른 실행기가 깔았거나, 손으로 만든 것이 있다)", hasTable, objects)
	case !m.base && v != m.To-1:
		return fmt.Errorf("이 증분은 %d판 위에 얹는데 DB 가 %d판이다 - 판을 잰 뒤에 다른 실행기가 올렸다. 다시 돌려라",
			m.To-1, v)
	}
	return nil
}

// rollbackable 은 마이그레이션 실패에 **되돌리는 절차**를 붙인다.
//
// 두 경로(신규 적용·증분 업그레이드)가 같은 문구를 쓰게 하려고 헬퍼로 뺐다 —
// 두 벌로 두면 한쪽만 고쳐지고, 그 비대칭이 다시 "어디로 되돌리나"를 지운다.
func (s *Store) rollbackable(err error, backupPath string) error {
	hint := s.rollbackHint(backupPath)
	s.log.Error("마이그레이션 실패 — 되돌리는 절차를 함께 낸다",
		"path", s.path, "reason", hint, "error", err.Error())
	return fmt.Errorf("%w — %s", err, hint)
}

// rollbackHint 는 판올림이 깨졌을 때의 되돌리기 절차다. 실패한 단이 트랜잭션째 되감긴다는 것부터 말한다 - 덤프 복원은 끝까지
// 커밋된 판올림을 통째로 물릴 때의 수단이다.
func (s *Store) rollbackHint(backupPath string) string {
	return "실패한 단은 트랜잭션째 되감겼다(DB 는 마지막으로 커밋된 판에 있다). " + pgFailureHint(backupPath)
}

// ─────────────────────────────────────────────────────────────────────────────
// 잡동사니
// ─────────────────────────────────────────────────────────────────────────────

func fmtTime(t time.Time) string { return t.UTC().Format(timeLayout) }

// nowStamp 는 **저장 표기와 정확히 같은 해상도**의 지금 시각이다.
//
// 함수가 시각을 스스로 만들고 그것을 구조체에 담아 돌려줄 때 반드시 이걸 쓴다.
// time.Now() 를 그대로 담으면 반환값(로컬 시간대·나노초)과 다시 읽은 값
// (UTC·마이크로초)이 달라서, "방금 만든 것"과 "다시 읽은 것"의 비교가 조용히 틀어진다.
// 재개 판정이 정확히 그 비교다.
func nowStamp() time.Time { return time.Now().UTC().Truncate(time.Microsecond) }

// atStamp 는 **받은** 시각을 같은 해상도로 맞춘다. 영값이면 지금이다.
//
// nowStamp 의 짝이고, 이유도 같다. 시각을 주입받는 쓰기가 그 값을 구조체에 담아
// 돌려줄 때 반드시 이걸 거친다 — 서비스의 시계는 `time.Now().UTC()` 라 나노초를 담고
// 있는데 행은 마이크로초로 저장되므로(timeLayout), 받은 값을 그대로 돌려주면
// "방금 만든 것"과 "다시 읽은 것"이 미세하게 갈린다. 그 어긋남은 두 값을 비교하는
// 자리에서만 드러나고 그때는 이미 원인에서 멀다.
//
// ★ Beat·Touch 는 아직 안 거친다. 그 둘은 받은 시각을 구조체로 돌려주지 않아 같은
// 비교가 생기지 않는다 — 돌려주게 되는 날 이 함수를 거쳐야 한다.
func atStamp(at time.Time) time.Time {
	if at.IsZero() {
		return nowStamp()
	}
	return at.UTC().Truncate(time.Microsecond)
}

func parseTime(s string) (time.Time, error) {
	if s == "" {
		return time.Time{}, nil
	}
	t, err := time.Parse(time.RFC3339, s)
	if err != nil {
		return time.Time{}, fmt.Errorf("시각 해석 실패(%q): %w", clip(s, 64), err)
	}
	return t.UTC(), nil
}

func parseNullTime(ns sql.NullString) (*time.Time, error) {
	if !ns.Valid || ns.String == "" {
		return nil, nil
	}
	t, err := parseTime(ns.String)
	if err != nil {
		return nil, err
	}
	return &t, nil
}

// withLimit 은 목록 질의 끝에 LIMIT 을 붙인 질의와 인자를 낸다. limit 이 음수면 안 붙인다 - 「전부」다.
//
// ★ 음수 LIMIT 의 뜻이 엔진마다 다르다. SQLite 는 「상한 없음」이고 Postgres 는 오류로 거절한다. 절을 빼서 두 엔진에
// 같은 뜻을 세운다. 0 은 두 엔진 모두 빈 목록이다. args 는 고치지 않는다(사본에 덧붙인다).
func withLimit(q string, args []any, limit int) (string, []any) {
	if limit < 0 {
		return q, args
	}
	return q + ` LIMIT ?`, append(slices.Clip(args), limit)
}

// qmarks 는 IN (…) · VALUES (…) 의 자리표시 n 개(`?, ?, ?`)다. n 이 0 이면 빈 글이다 - 빈 IN 은 SQL 오류라 부르는 쪽이 0 개를 먼저
// 가른다. 자리표시를 짓는 자리는 이것 하나다(TestPlaceholdersComeFromOneHelper 가 소스로 잰다).
func qmarks(n int) string {
	if n <= 0 {
		return ""
	}
	return strings.Repeat("?, ", n-1) + "?"
}

// nullStr 은 빈 문자열을 NULL 로 바꾼다.
// 빈 문자열을 그대로 넣으면 FK 가 "" 라는 없는 키를 찾다 실패하고,
// 그 실패는 "값을 안 준 것"과 구분되지 않는다.
func nullStr(s string) any {
	if s == "" {
		return nil
	}
	return s
}

func str(ns sql.NullString) string {
	if !ns.Valid {
		return ""
	}
	return ns.String
}

// clip 은 오류·로그에 실을 외부 문자열을 자르고 제어문자를 걷어낸다.
// 로그 주입과 무한장 오류 메시지를 막는다.
func clip(s string, n int) string {
	s = strings.Map(func(r rune) rune {
		if r < 0x20 || r == 0x7f {
			return ' '
		}
		return r
	}, s)
	rs := []rune(s)
	if len(rs) <= n {
		return s
	}
	return string(rs[:n]) + "…"
}
