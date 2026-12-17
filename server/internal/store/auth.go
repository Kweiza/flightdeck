package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/kweiza/flightdeck/internal/auth"
)

// 인증 원장 - 자격증명 조회(auth.Directory)와 그것을 바꾸는 쓰기(부트스트랩 · 복구 · 로그인 코드 교환 · 로그아웃 · 기기 철회 ·
// 계정 끄기). 표는 증분 020 이 만들었다(account · web_session · machine 의 토큰 칸).
//
// ★ 원장에는 비밀의 sha256 만 들어간다(auth.Hash). 원값은 만든 함수가 돌려주는 값 한 번뿐이고, 이벤트 · 오류 · 로그에는 실리지
// 않는다 - 이 파일의 이벤트 payload 는 계정 id · 로그인 이름 · 기기 id 만 싣는다.
//
// ★ 일회용 로그인 코드(auth.LoginCode)는 web_session 의 행이다: 아직 브라우저에 건네지 않은 세션. 교환(ExchangeLoginCode)이 그
// 행을 지우고 새 세션 행을 만든다. 쿠키 판정은 `fds_` 모양만 받으므로 코드 행은 쿠키로 못 쓴다 - 지문은 원값의 sha256 이고
// 접두가 원값에 들어 있어 `fds_` 값의 지문이 코드 행과 같을 수 없다. 표를 새로 두지 않은 이유: 코드가 실은 사실(누구의,
// 언제까지)이 세션 행의 칸과 같고, 쓰이면 곧 세션이 된다. 행의 user_agent 칸이 「무엇이 냈나」(loginCodeAgent…)를 적는다.

// AccountRefusedError 는 계정 쓰기를 원장 사실 때문에 거절한 것이다(409). Code 는 기계가 읽는 사유, Reason 은 사람이 읽는 문장이다.
type AccountRefusedError struct {
	Code   string
	Reason string
}

func (e *AccountRefusedError) Error() string { return e.Reason }

func refused(code, reason string) error { return &AccountRefusedError{Code: code, Reason: reason} }

// 거절 사유(AccountRefusedError.Code).
const (
	RefuseBootstrapClosed = "bootstrap_closed"
	RefuseBadLogin        = "bad_login"
	RefuseLoginTaken      = "login_taken"
	RefuseNotAdmin        = "not_admin"
	RefuseLastAdmin       = "last_admin"
	RefuseNoDeviceToken   = "no_device_token"
)

// 로그인 코드 행의 user_agent - 무엇이 그 코드를 냈나.
const (
	loginCodeAgentBootstrap = "login-code: admin bootstrap"
	loginCodeAgentRecover   = "login-code: admin recover"
)

// userAgentMax 는 세션 행에 남기는 User-Agent 의 최대 글자 수다.
const userAgentMax = 200

// ─────────────────────────────────────────────────────────────────────────────
// 조회 - auth.Directory
// ─────────────────────────────────────────────────────────────────────────────

var _ auth.Directory = (*Store)(nil)

// DeviceCredential 은 기기 토큰 지문의 행이다. 철회 · 계정 끄기 여부를 함께 싣는다 - 판정은 auth 가 한다.
func (s *Store) DeviceCredential(ctx context.Context, tokenHash string) (auth.DeviceFact, error) {
	var f auth.DeviceFact
	var revoked, disabled sql.NullString
	err := s.db.QueryRowContext(ctx, `
		SELECT m.id, m.account_id, a.role, m.token_hash, m.revoked_at, a.disabled_at
		FROM machine m JOIN account a ON a.id = m.account_id
		WHERE m.token_hash = ?`, tokenHash).
		Scan(&f.MachineID, &f.AccountID, &f.Role, &f.TokenHash, &revoked, &disabled)
	if errors.Is(err, sql.ErrNoRows) {
		return f, auth.ErrUnknown
	}
	if err != nil {
		return f, fmt.Errorf("기기 토큰 조회 실패: %w", err)
	}
	f.Revoked, f.Disabled = revoked.Valid, disabled.Valid
	return f, nil
}

// WebSessionCredential 은 세션 쿠키 지문의 행이다.
func (s *Store) WebSessionCredential(ctx context.Context, idHash string) (auth.SessionFact, error) {
	var f auth.SessionFact
	var exp string
	var disabled sql.NullString
	err := s.db.QueryRowContext(ctx, `
		SELECT w.id_hash, w.account_id, a.role, w.expires_at, a.disabled_at
		FROM web_session w JOIN account a ON a.id = w.account_id
		WHERE w.id_hash = ?`, idHash).
		Scan(&f.IDHash, &f.AccountID, &f.Role, &exp, &disabled)
	if errors.Is(err, sql.ErrNoRows) {
		return f, auth.ErrUnknown
	}
	if err != nil {
		return f, fmt.Errorf("로그인 세션 조회 실패: %w", err)
	}
	if f.ExpiresAt, err = parseTime(exp); err != nil {
		return f, err
	}
	f.Disabled = disabled.Valid
	return f, nil
}

// AdminCount 는 관리자 계정 수다. **꺼진 관리자도 센다** - 꺼진 것만 남았다고 0 으로 세면 FD_TOKEN 을 쥔 누구나 그 틈에
// 새 관리자를 만든다. 관리자를 모두 잃은 경우의 길은 컨테이너 안의 RecoverAdmin 이다.
func (s *Store) AdminCount(ctx context.Context) (int, error) {
	return adminCount(ctx, s.db)
}

func adminCount(ctx context.Context, q Reader) (int, error) {
	var n int
	if err := q.QueryRowContext(ctx, `SELECT count(*) FROM account WHERE role = ?`, auth.RoleAdmin).Scan(&n); err != nil {
		return 0, fmt.Errorf("관리자 수 재기 실패: %w", err)
	}
	return n, nil
}

// ─────────────────────────────────────────────────────────────────────────────
// 로그인 코드 - 부트스트랩 · 복구가 내고, 화면 로그인이 바꾼다
// ─────────────────────────────────────────────────────────────────────────────

// LoginCodeGrant 는 새로 낸 로그인 코드다. Code 는 원값이고 여기 한 번뿐이다.
type LoginCodeGrant struct {
	AccountID, Login string
	Code             string
	ExpiresAt        time.Time
	// Reenabled 는 복구가 꺼진 계정을 다시 켰는가다.
	Reenabled bool
}

// insertLoginCode 는 계정 하나에 로그인 코드 행을 넣고 원값을 돌려준다.
func (t *Tx) insertLoginCode(accountID, agent string, now time.Time) (string, time.Time, error) {
	code, err := auth.NewToken(auth.LoginCode)
	if err != nil {
		return "", time.Time{}, err
	}
	exp := now.Add(auth.LoginCodeTTL)
	if err := t.insertWebSession(auth.Hash(code), accountID, agent, now, exp); err != nil {
		return "", time.Time{}, fmt.Errorf("로그인 코드 기록 실패: %w", err)
	}
	return code, exp, nil
}

// insertWebSession 은 web_session 행 하나다 - 화면 세션과 로그인 코드가 같은 꼴로 넣는다.
func (t *Tx) insertWebSession(idHash, accountID, agent string, now, expires time.Time) error {
	_, err := t.tx.ExecContext(t.ctx, `
		INSERT INTO web_session(id_hash, account_id, created_at, expires_at, last_seen_at, user_agent)
		VALUES (?, ?, ?, ?, ?, ?)`,
		idHash, accountID, fmtTime(now), fmtTime(expires), fmtTime(now), nullStr(agent))
	return err
}

// EventAccountBootstrap 은 부트스트랩이 첫 관리자를 세운 기록이다. 가장 앞선 커밋된 행이 빈 원장의 소유자를 확정한다(OwnerAccount).
// 계정과 같은 트랜잭션에서 쓴다(BootstrapAdmin) - 행이 있으면 그 계정도 커밋됐다.
const EventAccountBootstrap = "account.bootstrap"

// BootstrapAdmin 은 관리자가 0명인 원장에 첫 관리자를 만들고 그 계정의 로그인 코드를 낸다. 관리자가 하나라도 있으면
// 거절한다(RefuseBootstrapClosed) - 세기와 넣기가 한 트랜잭션(전역 쓰기 잠금) 안이라 동시에 두 번 불러도 하나만 선다.
func (s *Store) BootstrapAdmin(ctx context.Context, login, displayName, email string, now time.Time) (LoginCodeGrant, error) {
	login = strings.TrimSpace(login)
	if err := auth.JudgeLogin(login); err != nil {
		return LoginCodeGrant{}, refused(RefuseBadLogin, err.Error())
	}
	displayName = strings.TrimSpace(displayName)
	if displayName == "" {
		displayName = login
	}
	now = atStamp(now)
	var g LoginCodeGrant
	err := s.Tx(ctx, func(t *Tx) error {
		n, err := adminCount(t.ctx, t.tx)
		if err != nil {
			return err
		}
		if n > 0 {
			return refused(RefuseBootstrapClosed, "관리자가 이미 있다 - 부트스트랩은 관리자가 0명일 때 한 번뿐이다. "+auth.RecoverHint)
		}
		var taken int
		if err := t.tx.QueryRowContext(t.ctx, `SELECT count(*) FROM account WHERE login = ?`, login).Scan(&taken); err != nil {
			return fmt.Errorf("로그인 이름 확인 실패: %w", err)
		}
		if taken > 0 {
			return refused(RefuseLoginTaken, fmt.Sprintf("로그인 이름 %q 는 이미 있다(관리자가 아닌 계정)", login))
		}
		id := NewID()
		if _, err := t.tx.ExecContext(t.ctx, `
			INSERT INTO account(id, login, display_name, email, role, created_at)
			VALUES (?, ?, ?, ?, ?, ?)`,
			id, login, displayName, nullStr(strings.TrimSpace(email)), auth.RoleAdmin, fmtTime(now)); err != nil {
			return fmt.Errorf("첫 관리자 기록 실패: %w", err)
		}
		code, exp, err := t.insertLoginCode(id, loginCodeAgentBootstrap, now)
		if err != nil {
			return err
		}
		g = LoginCodeGrant{AccountID: id, Login: login, Code: code, ExpiresAt: exp}
		// ★ 소유자 확정 기록은 계정과 **같은 트랜잭션**에 직접 넣는다(예약 LogEvent 가 아니다). 예약 이벤트는 커밋 뒤 따로 흐르므로 그
		//   사이에 프로세스가 끝나면 관리자는 있는데 소유자를 확정한 기록이 없는 원장이 된다 - 이 행은 OwnerAccount 가 읽는 가드라 계정과
		//   원자적이어야 한다(CloseSessionWhoseWorktreeIsGone 과 같은 근거). 행은 커밋될 때만 있으므로 결말은 늘 committed 다.
		return t.insertCommittedEvent(EventAccountBootstrap, map[string]any{"account_id": id, "login": login})
	})
	return g, err
}

// RecoverAdmin 은 관리자 계정 하나에 로그인 코드를 새로 낸다. 꺼져 있으면 다시 켠다(그 사실을 돌려준다). 관리자가 아닌 계정은
// 거절한다 - 이 길은 「관리자를 모두 잃었을 때」의 것이고, 일반 계정의 암호 재설정은 관리자 화면의 일이다.
//
// ★ HTTP 에 이 길이 없다. 원장에 직접 붙는 사람(서버 컨테이너 안의 fd admin recover)만 부른다 - HTTP 로 열면 FD_TOKEN 하나로
// 관리자의 로그인 코드를 만들 수 있어 사실상 전권이 된다.
func (s *Store) RecoverAdmin(ctx context.Context, login string, now time.Time) (LoginCodeGrant, error) {
	login = strings.TrimSpace(login)
	now = atStamp(now)
	var g LoginCodeGrant
	err := s.Tx(ctx, func(t *Tx) error {
		var id, role string
		var disabled sql.NullString
		err := t.tx.QueryRowContext(t.ctx, `SELECT id FROM account WHERE login = ?`, login).Scan(&id)
		if errors.Is(err, sql.ErrNoRows) {
			return notFound(NFAccount, "", login)
		}
		if err != nil {
			return fmt.Errorf("계정 조회 실패(login=%q): %w", clip(login, 64), err)
		}
		// 다시 켜기는 자격 변경이다 - 행을 잡은 뒤 판정할 값(역할 · 꺼짐)을 읽는다(lockCredRow).
		if _, err := lockCredRow(t, credAccount, id); err != nil {
			return err
		}
		err = t.tx.QueryRowContext(t.ctx, `SELECT role, disabled_at FROM account WHERE id = ?`, id).Scan(&role, &disabled)
		if errors.Is(err, sql.ErrNoRows) {
			return notFound(NFAccount, "", login)
		}
		if err != nil {
			return fmt.Errorf("계정 조회 실패(login=%q): %w", clip(login, 64), err)
		}
		if role != auth.RoleAdmin {
			return refused(RefuseNotAdmin, fmt.Sprintf("%q 는 관리자가 아니다 - 복구는 관리자 계정만 한다", clip(login, 64)))
		}
		if disabled.Valid {
			if _, err := t.tx.ExecContext(t.ctx, `UPDATE account SET disabled_at = ? WHERE id = ?`, nil, id); err != nil {
				return fmt.Errorf("계정 다시 켜기 실패: %w", err)
			}
		}
		code, exp, err := t.insertLoginCode(id, loginCodeAgentRecover, now)
		if err != nil {
			return err
		}
		g = LoginCodeGrant{AccountID: id, Login: login, Code: code, ExpiresAt: exp, Reenabled: disabled.Valid}
		t.LogEvent("account.recover", "", "", map[string]any{"account_id": id, "login": login, "reenabled": disabled.Valid})
		return nil
	})
	return g, err
}

// WebLogin 은 로그인 코드를 바꿔 낸 화면 세션이다. Cookie 는 원값이고 여기 한 번뿐이다.
type WebLogin struct {
	AccountID string
	Cookie    string
	IDHash    string
	ExpiresAt time.Time
}

// ErrLoginCodeRefused 는 로그인 코드를 못 바꿨다는 것이다. 없음 · 만료 · 이미 씀 · 꺼진 계정을 가르지 않는다 - 가르면 코드
// 추측이 「있는 코드」를 알아낸다. 사람에게는 「새 코드를 받아라」 하나로 처방이 같다.
var ErrLoginCodeRefused = errors.New("로그인 코드가 맞지 않거나 만료됐다(한 번만 쓴다) - 관리자에게 새 코드를 받아라")

// ExchangeLoginCode 는 로그인 코드를 한 번 바꿔 새 화면 세션을 연다. 코드 행은 지운다(일회용). 지우기와 새 행 넣기가 한
// 트랜잭션이라 같은 코드로 동시에 두 번 불러도 하나만 선다.
//
// ★ 없는 코드 · 만료 · 꺼진 계정은 **읽기로 먼저** 거절한다(쓰기 잠금 0). 잠금 안에서는 지우기 술어가 clock 의 그때 시각으로 만료를
// 다시 잰다 - 잠금을 기다리는 동안 만료된 코드는 바꾸지 않는다.
func (s *Store) ExchangeLoginCode(ctx context.Context, code, userAgent string, clock Clock) (WebLogin, error) {
	if k, ok := auth.KindOf(code); !ok || k != auth.LoginCode {
		return WebLogin{}, ErrLoginCodeRefused
	}
	if _, err := liveLoginCode(ctx, s.db, code, atStamp(clock())); err != nil {
		return WebLogin{}, err
	}
	var out WebLogin
	err := s.Tx(ctx, func(t *Tx) error {
		now := atStamp(clock())
		account, err := liveLoginCode(t.ctx, t.tx, code, now)
		if err != nil {
			return err
		}
		res, err := t.tx.ExecContext(t.ctx, `DELETE FROM web_session WHERE id_hash = ? AND expires_at > ?`, auth.Hash(code), fmtTime(now))
		if err != nil {
			return fmt.Errorf("로그인 코드 지우기 실패: %w", err)
		}
		if n, err := res.RowsAffected(); err != nil || n != 1 {
			return ErrLoginCodeRefused
		}
		if out, err = t.openWebSession(account, userAgent, now); err != nil {
			return err
		}
		t.LogEvent("web_session.login", "", "", map[string]any{"account_id": account, "via": "login-code"})
		return nil
	})
	if err != nil {
		return WebLogin{}, err
	}
	return out, nil
}

// liveLoginCode 는 로그인 코드가 가리키는 켜진 계정이다(안 끝난 코드). 못 쓰면 ErrLoginCodeRefused 하나다.
func liveLoginCode(ctx context.Context, q Reader, code string, now time.Time) (string, error) {
	var account string
	err := q.QueryRowContext(ctx, `
		SELECT w.account_id FROM web_session w JOIN account a ON a.id = w.account_id
		WHERE w.id_hash = ? AND w.expires_at > ? AND a.disabled_at IS NULL`, auth.Hash(code), fmtTime(now)).Scan(&account)
	if errors.Is(err, sql.ErrNoRows) {
		return "", ErrLoginCodeRefused
	}
	if err != nil {
		return "", fmt.Errorf("로그인 코드 조회 실패: %w", err)
	}
	return account, nil
}

// shownAgent 는 User-Agent 를 원장 칸에 맞게 다듬는다(깨진 UTF-8 · 제어 문자를 걷고 자른다).
func shownAgent(ua string) string {
	ua = strings.Map(func(r rune) rune {
		if r < 0x20 || r == 0x7f {
			return -1
		}
		return r
	}, strings.ToValidUTF8(ua, ""))
	return clip(strings.TrimSpace(ua), userAgentMax)
}

// EndWebSession 은 화면 세션 하나를 지운다(로그아웃). 계정 id 와 지웠는가를 돌려준다 - 그 세션의 열린 스트림은 커밋 뒤 신호로 끊긴다
// (EndCredential). ★ 행이 이미 없어도 그 지문의 끝을 낸다(멱등): 첫 삭제의 신호를 잃은 열린 스트림을 다시 누른 로그아웃이 끊는다 -
// 행이 있을 때만 내면 그 스트림은 로그아웃을 몇 번 해도 산다.
func (s *Store) EndWebSession(ctx context.Context, idHash string) (accountID string, ended bool, err error) {
	err = s.Tx(ctx, func(t *Tx) error {
		t.EndCredential(CredentialEnd{Kind: EndWebSession, ID: idHash, Reason: EndRevoked})
		err := t.tx.QueryRowContext(t.ctx, `SELECT account_id FROM web_session WHERE id_hash = ?`, idHash).Scan(&accountID)
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		if err != nil {
			return fmt.Errorf("화면 세션 조회 실패: %w", err)
		}
		if _, err := t.tx.ExecContext(t.ctx, `DELETE FROM web_session WHERE id_hash = ?`, idHash); err != nil {
			return fmt.Errorf("화면 세션 지우기 실패: %w", err)
		}
		ended = true
		t.LogEvent("web_session.logout", "", "", map[string]any{"account_id": accountID})
		return nil
	})
	return accountID, ended && err == nil, err
}

// ─────────────────────────────────────────────────────────────────────────────
// 철회 · 끄기
// ─────────────────────────────────────────────────────────────────────────────

// Revocation 은 철회 · 끄기 한 번의 결과다. Changed 가 거짓이면 이미 그 상태였다(쓰기 0). StreamsCut 은 그 커밋 뒤 신호로 끊긴 열린
// 스트림 수다(stream.go - 셈의 자리는 그 신호 하나).
type Revocation struct {
	AccountID  string
	Changed    bool
	StreamsCut int
}

// MachineOwner 는 기기 행의 계정이다(없는 기기 · 계정 없는 옛 머신이면 빈 글). 읽기만 한다 - 멱등 재생이 기기 철회의 인가를 지금
// 주체로 다시 잴 때 쓴다(처음 처리는 RevokeMachine 의 쓰기 Tx 안에서 같은 행을 읽는다). 없는 기기도 빈 글이라 판정이 같다 - 남의
// 기기를 철회할 수 없는 계정에게는 있든 없든 403 이다.
func (s *Store) MachineOwner(ctx context.Context, machineID string) (string, error) {
	var account sql.NullString
	err := s.db.QueryRowContext(ctx, `SELECT account_id FROM machine WHERE id = ?`, machineID).Scan(&account)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	if err != nil {
		return "", fmt.Errorf("기기 주인 조회 실패: %w", err)
	}
	return account.String, nil
}

// RevokeMachine 은 기기 토큰을 철회한다. by 는 철회하는 주체다 - 쓰기 Tx 안에서 그 세션 · 기기 · 역할을 다시 읽어(ActorNow) 지금
// 주체로 permit(지금 주체, 그 기기의 계정 id - 없는 기기면 빈 글)을 부른다. 원장에 남는 「누가」는 지금 주체의 계정이다(없으면 빈 글 -
// FD_TOKEN 전환 단계). 없는 기기는 404, 이미 철회된 기기는 아무것도 안 바꾸는 성공이다 - 둘을 같은 Tx 안에서 가른다. 토큰이 없는
// 기기(훅이 등록한 옛 머신)는 거절한다.
func (s *Store) RevokeMachine(ctx context.Context, machineID string, by auth.Principal,
	permit func(now auth.Principal, owner string) error, clock Clock) (Revocation, error) {
	var r Revocation
	t, err := s.txRun(ctx, func(t *Tx) error {
		now := atStamp(clock())
		who, err := t.ActorNow(by, now)
		if err != nil {
			return err
		}
		lk, err := lockCredRow(t, credMachine, machineID)
		if err != nil {
			return err
		}
		var account, token, revoked sql.NullString
		err = t.tx.QueryRowContext(t.ctx, `SELECT account_id, token_hash, revoked_at FROM machine WHERE id = ?`, machineID).
			Scan(&account, &token, &revoked)
		if errors.Is(err, sql.ErrNoRows) {
			// ★ 없는 기기도 permit 을 먼저 지난다(주인 없음 = 빈 글). 404 를 먼저 내면 남의 기기를 철회할 수 없는 계정이
			// 기기 id 가 있는지 없는지를 캐 볼 수 있다.
			if err := permit(who, ""); err != nil {
				return err
			}
			return notFound(NFMachine, "", machineID)
		}
		if err != nil {
			return fmt.Errorf("기기 조회 실패(id=%q): %w", clip(machineID, 64), err)
		}
		if err := permit(who, account.String); err != nil {
			return err
		}
		r.AccountID = account.String
		if !token.Valid {
			return refused(RefuseNoDeviceToken, "이 기기에는 기기 토큰이 없다 - 철회할 것이 없다(FD_TOKEN 으로 붙는 기기는 FD_TOKEN 을 바꿔 끊는다)")
		}
		if revoked.Valid {
			// 이미 철회된 기기도 끊는다 - 그 기기의 열린 스트림은 어느 쪽이든 자격이 없다(끊는 것은 안전하다).
			t.EndCredential(CredentialEnd{Kind: EndMachine, ID: machineID, Reason: EndRevoked})
			return nil
		}
		if err := revokeMachineRow(t, lk, machineID, account.String, who.AccountID, "device_revoke", now); err != nil {
			return err
		}
		r.Changed = true
		return nil
	})
	r.StreamsCut = t.streamsCut
	return r, err
}

// machine.revoke · account.password_set 의 via 값이다 - 어느 길이 철회했나(기기 철회 화면 · API · fd logout 은 하나, 재설정 링크는 하나).
const (
	revokeViaDevice = "device_revoke"
	revokeViaReset  = "reset_link"
)

// revokeMachineRow 는 살아 있는 기기 토큰 하나를 철회하는 한 자리다(기기 철회 RevokeMachine · 암호 재설정 revokeAccountDevices). 부르는
// 쪽이 같은 Tx 에서 자격 행을 잡고(lockCredRow - 기기 철회는 그 기기 행, 재설정은 그 기기의 계정 행) 그 기기가 아직 철회 전임을 읽은
// 뒤에 부른다. lk 는 그 잠금이다 - 그 기기 행도 그 계정 행도 덮지 않으면 아무것도 안 쓰고 거절한다(잠그지 않은 길 · 다른 행을 잠근 길).
// 커밋 뒤 그 기기의 스트림을 끊고, planned 가 걸린 계정의 계획을 다시 재며, machine.revoke(via - 어느 길인가)를 남긴다 - 길이 둘이어도
// 원장 · 끊기 · 기록의 꼴이 같다. by 는 원장에 남는 「누가」다(빈 글이면 NULL - FD_TOKEN 전환 단계).
func revokeMachineRow(t *Tx, lk credLock, machineID, account, by, via string, now time.Time) error {
	if !lk.covers(credMachine, machineID) && !lk.covers(credAccount, account) {
		return fmt.Errorf("기기 철회(%s)가 그 기기 · 계정 행의 잠금 밖이다(잡은 것: %s %q)", clip(machineID, 64), lk.tbl, clip(lk.id, 64))
	}
	// 끊기 표시는 UPDATE 앞이어도 된다 - 커밋 뒤에야 신호가 나가고, 아래 쓰기가 실패하면 Tx 가 롤백돼 표시째 버려진다(EndCredential).
	t.EndCredential(CredentialEnd{Kind: EndMachine, ID: machineID, Reason: EndRevoked})
	if _, err := t.tx.ExecContext(t.ctx, `UPDATE machine SET revoked_at = ?, revoked_by = ? WHERE id = ?`,
		fmtTime(now), nullStr(by), machineID); err != nil {
		return fmt.Errorf("기기 철회 실패: %w", err)
	}
	// 그 기기에 planned 가 걸린 계정은 커밋 뒤 계획을 다시 잰다 - 철회한 기기는 후보 경계 밖이라 그 planned 를 곧바로 끝내고 다음 칸으로
	// 간다(임대 기한까지 기다리지 않는다).
	accts, err := t.plannedAccountsOn(machineID)
	if err != nil {
		return err
	}
	t.planAccounts(accts)
	t.LogEvent("machine.revoke", "", "", map[string]any{"machine_id": machineID, "account_id": account, "by": by, "via": via})
	return nil
}

// SetAccountDisabled 는 계정을 끄거나 켠다. 마지막으로 켜진 관리자를 끄는 것은 거절한다(RefuseLastAdmin) - 끄면 화면으로
// 관리할 사람이 없어진다. by 는 바꾼 주체다 - 쓰기 Tx 안에서 그 세션 · 역할을 다시 읽어 판정한다(RequireActor).
func (s *Store) SetAccountDisabled(ctx context.Context, accountID string, disable bool, by Actor, clock Clock) (Revocation, error) {
	r := Revocation{AccountID: accountID}
	t, err := s.txRun(ctx, func(t *Tx) error {
		now := atStamp(clock())
		who, err := t.RequireActor(by, now)
		if err != nil {
			return err
		}
		if _, err := lockCredRow(t, credAccount, accountID); err != nil {
			return err
		}
		var role string
		var disabled sql.NullString
		err = t.tx.QueryRowContext(t.ctx, `SELECT role, disabled_at FROM account WHERE id = ?`, accountID).Scan(&role, &disabled)
		if errors.Is(err, sql.ErrNoRows) {
			return notFound(NFAccount, "", accountID)
		}
		if err != nil {
			return fmt.Errorf("계정 조회 실패(id=%q): %w", clip(accountID, 64), err)
		}
		if disable {
			// 이미 꺼진 계정도 끊는다(RevokeMachine 과 같은 까닭).
			t.EndCredential(CredentialEnd{Kind: EndAccount, ID: accountID, Reason: EndRevoked})
		}
		if disabled.Valid == disable {
			return nil
		}
		var at any
		kind := "account.enable"
		payload := map[string]any{"account_id": accountID, "by": who.AccountID}
		if disable {
			if role == auth.RoleAdmin {
				if err := refuseLastLiveAdmin(t, "마지막으로 켜진 관리자는 못 끈다 - 다른 관리자를 먼저 세워라"); err != nil {
					return err
				}
			}
			at, kind = fmtTime(now), "account.disable"
			d, err := dropIssuedLinks(t, accountID, true, now)
			if err != nil {
				return err
			}
			d.into(payload)
		}
		if _, err := t.tx.ExecContext(t.ctx, `UPDATE account SET disabled_at = ? WHERE id = ?`, at, accountID); err != nil {
			return fmt.Errorf("계정 상태 바꾸기 실패: %w", err)
		}
		r.Changed = true
		t.LogEvent(kind, "", "", payload)
		return nil
	})
	r.StreamsCut = t.streamsCut
	return r, err
}

// ─────────────────────────────────────────────────────────────────────────────
// 마지막 본 시각 · 끝난 화면 세션 치우기
// ─────────────────────────────────────────────────────────────────────────────

// SeenKind 는 마지막 본 시각을 고칠 자격증명 갈래다.
type SeenKind string

const (
	SeenMachine    SeenKind = "machine"     // 기기 토큰 - machine.last_seen
	SeenWebSession SeenKind = "web_session" // 화면 세션 쿠키 - web_session.last_seen_at
)

// SeenMark 는 자격증명 하나를 마지막으로 본 시각이다. ID 는 기기 id 또는 세션 지문이고, Token 은 기기 토큰의 지문이다(화면 세션은 비운다).
// 원값은 실리지 않는다.
type SeenMark struct {
	Kind      SeenKind
	ID, Token string
	At        time.Time
}

// TouchSeen 은 자격증명들의 마지막 본 시각을 한 쓰기 트랜잭션에 고친다. 고친 행 수를 돌려준다.
//
// ★ 값은 큰 쪽으로만 간다(`칸 < 그 시각`) - 늦게 도착한 모음이 더 새 시각을 되돌리지 않는다. 행을 만들지 않는다: 그새 로그아웃 · 지워진
// 세션 · 토큰이 갈린 기기는 영향 행 0 이다(그 기기의 지금 토큰이 본 토큰일 때만 고친다 - 남의 행을 서버 관측만으로 바꾸지 않는다).
// ★ 이 쓰기는 판정의 재료가 아니라 「언제 마지막으로 왔나」의 표시다. 그래서 요청마다가 아니라 모아서(service 의 자격증명 위생) 쓴다 -
// 전역 쓰기 잠금을 요청마다 잡지 않는다.
func (s *Store) TouchSeen(ctx context.Context, marks []SeenMark) (int64, error) {
	if len(marks) == 0 {
		return 0, nil
	}
	var touched int64
	err := s.Tx(ctx, func(t *Tx) error {
		touched = 0
		for _, m := range marks {
			at := fmtTime(atStamp(m.At))
			var res sql.Result
			var err error
			switch m.Kind {
			case SeenMachine:
				res, err = t.tx.ExecContext(t.ctx, `UPDATE machine SET last_seen = ? WHERE id = ? AND token_hash = ? AND last_seen < ?`,
					at, m.ID, m.Token, at)
			case SeenWebSession:
				res, err = t.tx.ExecContext(t.ctx, `UPDATE web_session SET last_seen_at = ? WHERE id_hash = ? AND last_seen_at < ?`,
					at, m.ID, at)
			default:
				return fmt.Errorf("모르는 자격증명 갈래 %q - 마지막 본 시각을 못 고친다", clip(string(m.Kind), 32))
			}
			if err != nil {
				return fmt.Errorf("마지막 본 시각 고치기 실패(%s): %w", m.Kind, err)
			}
			n, err := res.RowsAffected()
			if err != nil {
				return fmt.Errorf("마지막 본 시각 고친 행 수 못 읽음(%s): %w", m.Kind, err)
			}
			touched += n
		}
		return nil
	})
	return touched, err
}

// SweepExpiredWebSessions 는 끝난 web_session 행(만료된 화면 세션 · 안 쓰고 만료된 로그인 코드)을 지운다. 지운 행 수를 돌려준다.
//
// ★ 끝난 행은 이미 아무것도 통과시키지 않는다(judgeSession · liveLoginCode · ActorNow 가 만료를 잰다) - 지워도 판정이 안 바뀌고, 그 세션의
// 열린 스트림은 만료 시각에 스스로 닫혔다(Principal.ExpiresAt). 지우는 술어는 그 판정들과 같은 경계다(`expires_at <= 지금` 이 끝남).
func (s *Store) SweepExpiredWebSessions(ctx context.Context, clock Clock) (int64, error) {
	var n int64
	err := s.Tx(ctx, func(t *Tx) error {
		res, err := t.tx.ExecContext(t.ctx, `DELETE FROM web_session WHERE expires_at <= ?`, fmtTime(atStamp(clock())))
		if err != nil {
			return fmt.Errorf("끝난 화면 세션 치우기 실패: %w", err)
		}
		if n, err = res.RowsAffected(); err != nil {
			return fmt.Errorf("치운 화면 세션 수 못 읽음: %w", err)
		}
		return nil
	})
	return n, err
}
