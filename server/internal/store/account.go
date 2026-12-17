package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"

	"github.com/kweiza/flightdeck/internal/auth"
	"github.com/kweiza/flightdeck/internal/board"
	"github.com/kweiza/flightdeck/internal/judge"
)

// 계정 · 행위자 칸의 저장 계층. 표와 옛 행 귀속은 증분 020(migrations/020_accounts.sql · pg/020_accounts.sql)이 만든다. 새 행의
// 행위자 칸(session.account_id · item.created_by · judgment.author · judgment.via · item_revision.author)은 쓰기 트랜잭션의 ctx
// 에 인증 관문이 실은 주체에서 채운다(Tx.author · Tx.via) - 쓰기 메서드가 작성자를 인자로 받지 않으므로 어느 호출자도 그것을
// 빠뜨리거나 덮을 수 없다. 계정이 없는 주체(전환 단계의 공용 토큰 · 무인증)와 게이트를 안 지난 ctx(서버 안 명령)의 쓰기는
// 계정 칸이 빈다(귀속 축이 그 수를 센다). NOT NULL 로 닫는 것은 계정 단계(FD_AUTH=accounts) 전환 뒤다 - 증분 047 이
// 그 표지가 선 원장에서 빈 칸을 소유자에게 귀속하고 여섯 칸을 잠근다(그 판 전에 좁힌 원장만 - 047 머리말).

// OwnerAccountID 는 증분 020 이 옛 행을 귀속한 소유자 계정의 id 다(로그인 이름 · 표시 이름도 같다). 역할은 admin 이고 암호가 없다
// - 암호 없는 계정은 로그인할 수 없고, 암호는 관리자가 내는 재설정 링크로만 단다(020 머리말). 업무 행이 하나도 없던 원장에는 이
// 계정이 없다(이관의 빈 대상이 원본의 계정 행을 그대로 받게).
const OwnerAccountID = "owner"

// OwnerAccount 는 이 서버의 소유자 계정 id 다. 소유자를 확정한 기록이 없으면 빈 글이다.
//
// 소유자는 **한 번 확정한 것**을 읽는다 - 정렬로 고르지 않는다:
//   - 이관된 원장: 증분 020 이 만든 OwnerAccountID.
//   - 빈 원장에서 시작한 서버: 첫 부트스트랩(관리자가 0명일 때만 서는 첫 관리자)이 남긴 account.bootstrap 이벤트의 계정.
//     이벤트는 추가 전용이고 id 가 쓴 순서라, 가장 앞선 커밋된 그 행이 그 원장의 소유자를 확정한 기록이다.
//
// ★ 「가장 이른 created_at」을 안 쓰는 이유: 시각은 쓰는 쪽의 시계라 되감기거나(시계 역행) 과거 시각으로 계정을 되살리면 소유자가
// 조용히 바뀐다. 관리자가 다시 0명이 되어 두 번째 부트스트랩이 서도 소유자는 첫 기록 그대로다. 역할로도 고르지 않는다 - 관리자는
// 여럿일 수 있고 역할은 바뀐다. 소유자는 서버 마운트(FD_REPOS)의 주인이다(service 의 JudgeSessionOpener - 마운트 주인 길).
//
// 결말 표시가 커밋인 행만 받는다(PayloadCommitted) - 롤백된 시도와 결말 표시가 없는 행은 소유자를 확정한 근거가 아니다(표시 이전의
// 예약 이벤트는 롤백 뒤에도 흘렀다). 계정 행이 없는 기록도 건너뛴다. 지금 판의 기록은 계정과 같은 트랜잭션에서 쓴다(BootstrapAdmin).
func (s *Store) OwnerAccount(ctx context.Context) (string, error) {
	return ownerAccount(ctx, s.db)
}

// ownerAccount 는 q 가 보는 원장의 소유자 계정이다(OwnerAccount 의 본체). 쓰기 트랜잭션 안의 판정(기기 로그인의 옛 기기 이어 붙이기 -
// ExchangeDeviceCode)이 같은 규칙을 그 트랜잭션의 스냅숏으로 읽는다.
func ownerAccount(ctx context.Context, q Reader) (string, error) {
	var owner int
	if err := q.QueryRowContext(ctx, `SELECT count(*) FROM account WHERE id = ?`, OwnerAccountID).Scan(&owner); err != nil {
		return "", fmt.Errorf("소유자 계정 조회 실패: %w", err)
	}
	if owner > 0 {
		return OwnerAccountID, nil
	}
	rows, err := q.QueryContext(ctx, `SELECT payload FROM event WHERE kind = ? ORDER BY id`, EventAccountBootstrap)
	if err != nil {
		return "", fmt.Errorf("부트스트랩 기록 조회 실패: %w", err)
	}
	var cands []string
	for rows.Next() {
		var payload string
		if err := rows.Scan(&payload); err != nil {
			rows.Close()
			return "", fmt.Errorf("부트스트랩 기록 해석 실패: %w", err)
		}
		if !PayloadCommitted(payload) {
			continue
		}
		if id, ok, err := payloadTopString(payload, "account_id"); err == nil && ok && id != "" {
			cands = append(cands, id)
		}
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return "", fmt.Errorf("부트스트랩 기록 순회 실패: %w", err)
	}
	if len(cands) == 0 {
		return "", nil
	}
	// 기록마다 계정을 따로 묻지 않는다 - 계정 행이 사라진 기록이 쌓여도 질의 수는 셋으로 고정이다. 남은 계정 가운데 가장 앞선 기록의 것.
	var args []any
	seen := map[string]bool{}
	for _, id := range cands {
		if !seen[id] {
			seen[id] = true
			args = append(args, id)
		}
	}
	live := map[string]bool{}
	marks := qmarks(len(args))
	if err := eachRow(ctx, q, `SELECT id FROM account WHERE id IN (`+marks+`)`, args, "소유자 계정", func(r *rowSet) error {
		var id string
		if err := r.Scan(&id); err != nil {
			return err
		}
		live[id] = true
		return nil
	}); err != nil {
		return "", err
	}
	for _, id := range cands {
		if live[id] {
			return id, nil
		}
	}
	return "", nil
}

// MountMachine 은 소유자 계정 owner 의 마운트 기기다 - 서버 마운트(FD_REPOS)를 제공하는 기기 토큰 기기, 곧 마운트 사실(서버 git 이 읽은
// 워크트리 · HEAD)을 자기 사실로 받아도 되는 유일한 토큰 기기다. 소유자가 비었거나 그 계정의 산 토큰 기기가 없으면 빈 글이다.
//
// 근거는 기기 행의 first_seen(서버가 그 행을 처음 쓴 시각)이다: 소유자 계정의 **토큰이 있고 철회 안 된** 기기 가운데 가장 이른 것(같으면 id
// 순)이다. 서버 마운트는 서버를 띄운 기기의 저장소이고, 그 기기는 계정 단계 전(공용 토큰 · 무인증)부터 원장에 있던 옛 기기 행을 소유자 로그인
// 으로 이어받는다(ExchangeDeviceCode 의 옛 기기 이어 붙이기 - first_seen 을 안 바꾼다). 재로그인도 같은 행을 고친다(issued_at 만 바뀐다) -
// 그래서 발급 시각이 아니라 first_seen 이다. 토큰 없는 옛 기기 행(증분 020 · 047 이 소유자에게 귀속한 계정 단계 전의 행)은 후보가 아니다 -
// 그 행들은 기기 토큰으로 요청할 수 없고, 마운트 판정에서는 따로 옛 머신으로 다룬다(service.machineMountHost). 같은 계정의 다른 토큰 기기(뒤에
// 로그인한 노트북 등)는 같은 절대경로가 다른 체크아웃일 수 있어 마운트 사실을 받지 않는다.
func (s *Store) MountMachine(ctx context.Context, owner string) (string, error) {
	if owner == "" {
		return "", nil
	}
	var id string
	err := s.db.QueryRowContext(ctx, `SELECT id FROM machine WHERE account_id = ? AND token_hash IS NOT NULL AND revoked_at IS NULL
		ORDER BY first_seen, id LIMIT 1`, owner).Scan(&id)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	if err != nil {
		return "", fmt.Errorf("마운트 기기 조회 실패: %w", err)
	}
	return id, nil
}

// MachineAccountToken 은 기기 행의 계정 id 와 토큰을 받은 적이 있는가다(철회돼도 참). 행이 없으면 빈 글 · 거짓이다. 마운트 판정이 토큰 없는
// 옛 기기 행(계정 단계 전 - 그때의 열기는 서버 마운트 주인 길이었다)과 토큰 기기를 가른다(service.machineMountHosts).
func (s *Store) MachineAccountToken(ctx context.Context, machineID string) (string, bool, error) {
	var account, token sql.NullString
	err := s.db.QueryRowContext(ctx, `SELECT account_id, token_hash FROM machine WHERE id = ?`, machineID).Scan(&account, &token)
	if errors.Is(err, sql.ErrNoRows) {
		return "", false, nil
	}
	if err != nil {
		return "", false, fmt.Errorf("기기 주인 조회 실패: %w", err)
	}
	return account.String, token.Valid && token.String != "", nil
}

// TipHosts 는 기기들 machines 마다 그 관측이 프로젝트의 기본 브랜치 끝을 정하는 데 드는가다(judge.TipMachine - 기기 행의 계정과 소유자
// 계정). q 가 보는 원장 한 시점에서 읽는다. 기기 행이 없거나 계정이 비면 계정 없는 옛 머신으로 읽는다. 소유자는 계정 있는 기기가 있을 때만
// 읽는다 - 계정 없는 옛 머신뿐인 원장(전환 단계)은 소유자 기록을 안 읽는다. 기본 브랜치 끝(ObsProjectTip)이 이 하나를 쓴다.
func TipHosts(ctx context.Context, q Reader, machines []string) (map[string]bool, error) {
	out := make(map[string]bool, len(machines))
	var ids []string
	for _, m := range machines {
		if _, seen := out[m]; !seen {
			out[m] = false
			ids = append(ids, m)
		}
	}
	if len(ids) == 0 {
		return out, nil
	}
	accounts := map[string]string{}
	err := eachRow(ctx, q, `SELECT id, account_id FROM machine WHERE id IN (`+qmarks(len(ids))+`)`, anys(ids), "기기 계정",
		func(r *rowSet) error {
			var id string
			var account sql.NullString
			if err := r.Scan(&id, &account); err != nil {
				return err
			}
			accounts[id] = account.String
			return nil
		})
	if err != nil {
		return nil, err
	}
	owner := ""
	for _, id := range ids {
		if accounts[id] != "" {
			if owner, err = ownerAccount(ctx, q); err != nil {
				return nil, err
			}
			break
		}
	}
	for _, id := range ids {
		out[id] = judge.TipMachine(accounts[id], owner)
	}
	return out, nil
}

// sessionAccountSQL 은 「세션의 계정」 한 규칙이다: 세션 행의 account_id, 비었으면 그 세션 기기의 계정(별칭 s = session, m = machine 을
// LEFT JOIN 한 질의에 넣는다). 사람 동작의 인가(SessionAccount)와 서버 보드의 작업 중 계정(readBoardSessions)이 이 조각 하나를 쓴다 -
// 화면이 그리는 사람과 인가가 재는 사람이 갈리지 않게.
const sessionAccountSQL = "coalesce(s.account_id, m.account_id)"

// SessionAccount 는 세션이 속한 계정 id 다: 세션 행의 account_id, 비었으면 그 세션 기기의 계정. 둘 다 비면 빈 글이다(전환 단계의
// 공용 토큰 · 무인증이 연 세션). 세션이 없으면 NotFound 다.
//
// 사람 동작(남의 카드 닫기 · 선점 · 줄 회수)의 판정 축이다(service 의 CanCloseCard · CanReclaim) - 세션 몫의 쓰기(기기 축)가 아니다.
func (s *Store) SessionAccount(ctx context.Context, sessionID string) (string, error) {
	return sessionAccount(ctx, s.db, sessionID)
}

// SessionAccount 는 이 Tx 의 스냅숏으로 읽은 세션의 계정이다(Store.SessionAccount 와 같은 규칙) - 쓰기 잠금 안의 회수 판정이 쓴다.
func (t *Tx) SessionAccount(sessionID string) (string, error) {
	return sessionAccount(t.ctx, t.tx, sessionID)
}

func sessionAccount(ctx context.Context, q Reader, sessionID string) (string, error) {
	var acc sql.NullString
	err := q.QueryRowContext(ctx, `
		SELECT `+sessionAccountSQL+`
		FROM session s LEFT JOIN machine m ON m.id = s.machine_id
		WHERE s.id = ?`, sessionID).Scan(&acc)
	if errors.Is(err, sql.ErrNoRows) {
		return "", notFound(NFSession, "", sessionID)
	}
	if err != nil {
		return "", fmt.Errorf("세션 계정 조회 실패(session_id=%q): %w", clip(sessionID, 64), err)
	}
	return acc.String, nil
}

// ActorColumn 은 행위자 칸 하나의 귀속 상태다: 표의 행 수와 그 칸이 빈 행 수.
type ActorColumn struct {
	Table, Column string
	Rows, Null    int64
}

// Attribution 은 원장 한 벌의 소유자 귀속 축이다(이관 · 대조 보고의 한 축). 원본 훑기와 같은 읽기 트랜잭션에서 잰다.
//
// ★ 지금은 재기만 하고 판정에 넣지 않는다. 전환 단계의 쓰기(계정이 없는 주체 - 위 머리말)는 칸을 비우는 것이 맞다 - 빈 칸을
// 거절하면 그 원장을 옮기지 못한다. 계정 단계 전환 뒤의 증분이 그 칸을 NOT NULL 로 닫고, 이 축은 그 증분 전의 원장이 몇 행을
// 못 채웠는지 말하는 자리로 남는다.
type Attribution struct {
	// Owner 는 소유자 계정(OwnerAccountID)이 있는가다.
	Owner bool
	// Columns 는 actorColumns 순서다.
	Columns []ActorColumn
	// Via 는 judgment.via 값마다 행 수다(값 순). 빈 칸은 값 "" 로 센다.
	Via []ViaCount
}

// ViaCount 는 judgment.via 값 하나의 행 수다.
type ViaCount struct {
	Via  string
	Rows int64
}

// Unattributed 는 행위자 칸이 빈 행의 합이다(칸마다 센 것을 더한다 - 한 행이 두 칸에서 비면 둘로 센다).
func (a Attribution) Unattributed() int64 {
	var n int64
	for _, c := range a.Columns {
		n += c.Null
	}
	return n
}

// actorColumns 는 옛 행 귀속(증분 020)이 채우는 칸이다. item.created_session 은 귀속이 채우지 않으므로 없다(020 머리말 - 어느
// 세션이 만들었는지는 event 에 있다). machine.name 은 행위자가 아니라 기기의 표시 이름이다.
var actorColumns = []struct{ table, column string }{
	{"machine", "account_id"},
	{"session", "account_id"},
	{"item", "created_by"},
	{"judgment", "author"},
	{"judgment", "via"},
	{"item_revision", "author"},
}

// readAttribution 은 q 가 보는 원장의 소유자 귀속 축이다. q 는 읽기 트랜잭션이다 - 표마다 따로 읽어도 한 스냅숏이다.
func readAttribution(ctx context.Context, q Reader) (Attribution, error) {
	var a Attribution
	var owners int64
	if err := q.QueryRowContext(ctx, `SELECT count(*) FROM account WHERE id = ?`, OwnerAccountID).Scan(&owners); err != nil {
		return a, fmt.Errorf("소유자 계정 재기 실패: %w", err)
	}
	a.Owner = owners > 0
	for _, c := range actorColumns {
		var rows, filled int64
		// 표 · 칸 이름은 위 상수다(입력이 아니다).
		if err := q.QueryRowContext(ctx, `SELECT count(*), count(`+c.column+`) FROM `+c.table).Scan(&rows, &filled); err != nil {
			return a, fmt.Errorf("행위자 칸 %s.%s 재기 실패: %w", c.table, c.column, err)
		}
		a.Columns = append(a.Columns, ActorColumn{Table: c.table, Column: c.column, Rows: rows, Null: rows - filled})
	}
	rows, err := q.QueryContext(ctx, `SELECT coalesce(via, ''), count(*) FROM judgment GROUP BY coalesce(via, '') ORDER BY 1`)
	if err != nil {
		return a, fmt.Errorf("judgment.via 재기 실패: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var v ViaCount
		if err := rows.Scan(&v.Via, &v.Rows); err != nil {
			return a, fmt.Errorf("judgment.via 행 해석 실패: %w", err)
		}
		a.Via = append(a.Via, v)
	}
	if err := rows.Err(); err != nil {
		return a, fmt.Errorf("judgment.via 순회 실패: %w", err)
	}
	return a, nil
}

// principal 은 이 트랜잭션의 쓰기 주체다 - 인증 관문이 ctx 에 실은 것이다. 행의 작성자 칸(author · via)과 그 쓰기의 처리 흔적(TraceBy)이
// 이 한 자리에서 읽는다(한 쓰기의 주체 출처가 둘로 갈리지 않게).
func (t *Tx) principal() auth.Principal {
	p, _ := auth.FromContext(t.ctx)
	return p
}

// ErrNoOwnerForServerWrite 는 행위자 칸이 잠긴 원장에서 서버 안 쓰기(ServerTx)가 귀속할 소유자를 확정할 기록이 없어 아무것도 안 쓰고
// 선 것이다. 첫 관리자를 만든(부트스트랩) 뒤 다시 하면 그 계정이 소유자다.
var ErrNoOwnerForServerWrite = errors.New("행위자 칸이 잠긴 원장인데 귀속할 소유자 계정을 확정할 기록이 없다 - 첫 관리자를 만든(부트스트랩) 뒤 다시 하라")

// ServerTx 는 인증 관문을 안 지난 서버 안 쓰기(레거시 가져오기 `fd import --apply`)의 쓰기 트랜잭션이다. Tx 와 같고, 클로저 앞에서
// 같은 트랜잭션의 스냅숏으로 그 쓰기의 주체를 정한다:
//   - ctx 에 관문이 실은 주체가 있으면 그대로 둔다(덮지 않는다).
//   - 행위자 칸이 잠긴 원장(증분 047 이 NOT NULL 로 잠근 칸이 하나라도 있다 - actorColumnsLocked)이면 소유자(ownerAccount - 047 · 022 와
//     같은 규칙)를 주체로 싣는다. 행 작성자 칸(Tx.author)과 기기 행의 계정(UpsertMachine)이 모두 그 하나에서 읽는다 - 가져오기가 쓰는
//     기기 · 세션 · 항목 · 판단 · 개정이 한 계정으로 귀속된다. 소유자를 확정할 기록이 없으면 ErrNoOwnerForServerWrite 로 아무것도 안 쓴다.
//   - 잠기지 않은 원장(전환 단계)이면 주체 없이 쓴다 - 지금까지처럼 칸이 비고 귀속 축이 그 수를 센다(뒤의 047 이 소유자에게 귀속한다).
//
// ★ 잠금을 판정 축으로 삼는 까닭: 쓰기가 서는지는 칸의 NOT NULL 이 정한다. 인증 단계 표지(LastAuthMode)로 재면 잠근 뒤 transition 으로
// 되돌린 원장(047 머리말)에서 빈 칸을 써 23502 로 선다.
func (s *Store) ServerTx(ctx context.Context, fn func(*Tx) error) error {
	return s.Tx(ctx, func(t *Tx) error {
		if err := t.actAsOwnerWhenLocked(); err != nil {
			return err
		}
		return fn(t)
	})
}

// actAsOwnerWhenLocked 는 ServerTx 의 주체 판정이다(위 세 갈래). 정한 주체는 이 Tx 의 ctx 에 싣는다 - 계정 칸만 채우고 종류(Kind)는
// 비운다: 관문을 지난 자격증명이 아니므로 기기 · 화면 세션 · 공용 토큰 어느 것도 아니다(행위자 이름은 account:<소유자>).
func (t *Tx) actAsOwnerWhenLocked() error {
	if _, ok := auth.FromContext(t.ctx); ok {
		return nil
	}
	locked, err := actorColumnsLocked(t.ctx, t.tx)
	if err != nil || !locked {
		return err
	}
	owner, err := ownerAccount(t.ctx, t.tx)
	if err != nil {
		return err
	}
	if owner == "" {
		return ErrNoOwnerForServerWrite
	}
	t.ctx = auth.WithPrincipal(t.ctx, auth.Principal{AccountID: owner})
	return nil
}

// actorColumnsLocked 는 actorColumns 가운데 NOT NULL 인 칸이 하나라도 있는가다(증분 047 은 여섯을 함께 잠그고 내림이 함께 푼다).
func actorColumnsLocked(ctx context.Context, q Reader) (bool, error) {
	n, err := actorColumnLocks(ctx, q)
	return n > 0, err
}

// actorColumnLocks 는 actorColumns 가운데 NOT NULL 인 칸의 수다. 늦은 잠금(LockActorColumns)은 이것이 len(actorColumns) 일 때만
// 「이미 잠겼다」로 읽는다 - 일부만 잠긴 원장(손 SQL)은 다시 돌아 나머지를 잠근다.
func actorColumnLocks(ctx context.Context, q Reader) (int, error) {
	n := 0
	for _, c := range actorColumns {
		var nn bool
		err := q.QueryRowContext(ctx, `SELECT attnotnull FROM pg_attribute
			WHERE attrelid = to_regclass(?) AND attname = ? AND NOT attisdropped`, c.table, c.column).Scan(&nn)
		if err != nil {
			return 0, fmt.Errorf("행위자 칸 %s.%s 의 잠금 읽기 실패: %w", c.table, c.column, err)
		}
		if nn {
			n++
		}
	}
	return n, nil
}

// author 는 이 트랜잭션이 쓰는 행의 작성자 계정이다(칸 값 - 없으면 NULL). 인증 관문이 ctx 에 실은 주체에서만 읽는다.
func (t *Tx) author() any {
	return nullStr(t.principal().AccountID)
}

// via 는 이 트랜잭션이 쓰는 판단의 judgment.via 다.
func (t *Tx) via(sessionID, title string) string {
	return JudgmentVia(t.principal(), sessionID, title)
}

// JudgmentVia 는 판단이 어느 표면에서 왔는가(judgment.via)다. 순수 함수다. 출처는 서버가 주체에서 판정한다: 화면 표면
// (auth.Principal.Screen)이면 web, 세션이 있으면 session, 그 밖은 cli 다.
//
// ★ 제목 머리 `[fdboard]`(board.NoteMark - 보드가 사람 노트를 알아보는 머리와 한 벌)로 web 을 고르는 것은
// **계정이 없는 주체**(전환 단계의 공용 토큰 · 무인증, 게이트를 안 지난 ctx)에만 남긴다 - 증분 020 이 옛 행에 쓴 규칙과
// 같고, 그 주체의 쓰기는 옛 행과 같은 모양이어야 같은 원장에서 새 행과 옛 행이 다른 뜻으로 안 갈린다(0.104 에서 걷은 로컬
// 보드가 그 배포에서 FD_TOKEN 으로 세션 없이 소유자 노트를 썼다 - 그 판이 섞여 도는 동안의 쓰기도 같은 모양이다). 계정이 정해진 주체(기기 토큰 · 화면 세션)의 쓰기는 제목을 안
// 본다: 제목은 요청 본문이라 아무 쓰기나 `[fdboard]` 로 시작해 출처를 web 으로 영구히 적을 수 있다. 그래서 기기 토큰으로
// 쓴 보드의 소유자 노트는 cli 다 - 서버는 그것이 보드인지 셸인지 모르고, 모르는 것을 본문에서 읽지 않는다.
func JudgmentVia(p auth.Principal, sessionID, title string) string {
	if v := WriteVia(p, sessionID); v != "cli" || p.AccountID != "" || !strings.HasPrefix(title, board.NoteMark) {
		return v
	}
	return "web"
}

// WriteVia 는 쓰기가 어느 표면에서 왔는가(via)다. 순수 함수다: 화면 표면(auth.Principal.Screen)이면 web, 세션이 있으면 session,
// 그 밖은 cli 다. 판단(JudgmentVia - 그 위에 옛 행의 제목 규칙만 더한다)과 서브 프로젝트 개정이 이 하나를 쓴다.
func WriteVia(p auth.Principal, sessionID string) string {
	switch {
	case p.Screen:
		return "web"
	case sessionID != "":
		return "session"
	}
	return "cli"
}
