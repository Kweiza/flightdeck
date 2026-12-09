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

// 암호 - 로그인 이름 · 암호 로그인, 재설정 링크, 계정 역할 · 목록(설계 「관리자 화면」 · 「계정 · 토큰 · 행위자」).
//
// ★ argon2 는 쓰기 잠금 밖에서 돈다. 로그인은 (1) 원장에서 그 계정의 해시를 읽고(PasswordCandidate) (2) 표면이 그 해시로 암호를 잰 뒤
// (3) 쓰기 Tx 안에서 해시 · 끄기를 다시 읽어 **잰 그 해시가 아직 그대로일 때만** 세션을 넣는다(PasswordLogin). 그사이 재설정 ·
// 끄기가 커밋됐으면 옛 암호로 세션이 서지 않는다.
//
// ★ 재설정 토큰(fdr_)은 로그인 코드(fdl_)와 다른 표(password_reset)에 산다. 로그인 코드는 web_session 행이라 옛 판 서버의 /login 이
// 바꿔 준다 - 재설정 토큰을 거기 두면 옛 판이 그것을 로그인 코드처럼 받는다. 표가 다르고 접두가 달라 두 길이 서로의 값을 안 받는다.

// ResetTTL 은 재설정 링크의 수명이다.
const ResetTTL = 24 * time.Hour

// ErrPasswordRefused 는 암호 로그인을 못 했다는 것이다. 없는 계정 · 틀린 암호 · 암호 없는 계정 · 꺼진 계정을 가르지 않는다.
var ErrPasswordRefused = errors.New("로그인 이름이나 암호가 맞지 않다")

// ErrResetRefused 는 재설정 링크를 못 쓴다는 것이다. 없음 · 만료 · 이미 씀 · 꺼진 계정을 가르지 않는다.
var ErrResetRefused = errors.New("재설정 링크가 맞지 않거나 끝났다(만료 · 이미 씀) - 관리자에게 새 링크를 받아라")

// PasswordCandidate 는 암호를 잴 계정의 해시다. Hash 가 비면 잴 것이 없다(없는 계정 · 암호 없는 계정 · 꺼진 계정) - 표면은 더미 해시로
// 같은 비용을 쓴다(auth.VerifyPasswordOrDummy).
type PasswordCandidate struct {
	AccountID string
	Hash      string
}

// PasswordCandidate 는 로그인 이름의 계정 해시를 읽는다. 읽기만 한다.
func (s *Store) PasswordCandidate(ctx context.Context, login string) (PasswordCandidate, error) {
	login = strings.TrimSpace(login)
	if auth.JudgeLogin(login) != nil {
		return PasswordCandidate{}, nil
	}
	var c PasswordCandidate
	var hash, disabled sql.NullString
	err := s.db.QueryRowContext(ctx, `SELECT id, password_hash, disabled_at FROM account WHERE login = ?`, login).
		Scan(&c.AccountID, &hash, &disabled)
	if errors.Is(err, sql.ErrNoRows) {
		return PasswordCandidate{}, nil
	}
	if err != nil {
		return PasswordCandidate{}, fmt.Errorf("계정 조회 실패: %w", err)
	}
	if disabled.Valid || !hash.Valid {
		return PasswordCandidate{}, nil
	}
	c.Hash = hash.String
	return c, nil
}

// PasswordLogin 은 표면이 암호를 맞춰 본 그 해시로 화면 세션을 연다. 잠금 안에서 그 계정의 해시가 c.Hash 와 같고 켜져 있을 때만 선다.
func (s *Store) PasswordLogin(ctx context.Context, c PasswordCandidate, userAgent string, clock Clock) (WebLogin, error) {
	if c.AccountID == "" || c.Hash == "" {
		return WebLogin{}, ErrPasswordRefused
	}
	var out WebLogin
	err := s.Tx(ctx, func(t *Tx) error {
		now := atStamp(clock())
		var hash, disabled sql.NullString
		err := t.tx.QueryRowContext(t.ctx, `SELECT password_hash, disabled_at FROM account WHERE id = ?`, c.AccountID).Scan(&hash, &disabled)
		if errors.Is(err, sql.ErrNoRows) {
			return ErrPasswordRefused
		}
		if err != nil {
			return fmt.Errorf("계정 조회 실패: %w", err)
		}
		if disabled.Valid || !hash.Valid || hash.String != c.Hash {
			return ErrPasswordRefused
		}
		if out, err = t.openWebSession(c.AccountID, userAgent, now); err != nil {
			return err
		}
		t.LogEvent("web_session.login", "", "", map[string]any{"account_id": c.AccountID, "via": "password"})
		return nil
	})
	if err != nil {
		return WebLogin{}, err
	}
	return out, nil
}

// openWebSession 은 새 화면 세션 하나를 넣고 쿠키 원값을 돌려준다(로그인 코드 · 암호 · 가입 · 재설정이 같이 쓴다).
func (t *Tx) openWebSession(accountID, userAgent string, now time.Time) (WebLogin, error) {
	cookie, err := auth.NewToken(auth.SessionToken)
	if err != nil {
		return WebLogin{}, err
	}
	out := WebLogin{AccountID: accountID, Cookie: cookie, IDHash: auth.Hash(cookie), ExpiresAt: now.Add(auth.SessionTTL)}
	if err := t.insertWebSession(out.IDHash, accountID, shownAgent(userAgent), now, out.ExpiresAt); err != nil {
		return WebLogin{}, fmt.Errorf("화면 세션 기록 실패: %w", err)
	}
	return out, nil
}

// ResetGrant 는 새로 낸 재설정 링크다. Token 은 원값이고 여기 한 번뿐이다.
type ResetGrant struct {
	AccountID, Login, Email, Token string
	ExpiresAt                      time.Time
}

// IssueResetLink 는 계정 하나에 재설정 링크를 낸다. 그 계정의 앞선 링크는 지운다(살아 있는 링크는 늘 하나). by 는 낸 관리자다 - 쓰기
// Tx 안에서 다시 판정한다. 꺼진 계정에는 안 낸다(켜기가 먼저다).
func (s *Store) IssueResetLink(ctx context.Context, accountID string, by Actor, clock Clock) (ResetGrant, error) {
	var g ResetGrant
	err := s.Tx(ctx, func(t *Tx) error {
		now := atStamp(clock())
		who, err := t.RequireActor(by, now)
		if err != nil {
			return err
		}
		if who.AccountID == "" {
			return refused(RefuseNotAdmin, "재설정 링크는 관리자 계정이 낸다")
		}
		var login string
		var email, disabled sql.NullString
		err = t.tx.QueryRowContext(t.ctx, `SELECT login, email, disabled_at FROM account WHERE id = ?`, accountID).
			Scan(&login, &email, &disabled)
		if errors.Is(err, sql.ErrNoRows) {
			return notFound(NFAccount, "", accountID)
		}
		if err != nil {
			return fmt.Errorf("계정 조회 실패(id=%q): %w", clip(accountID, 64), err)
		}
		if disabled.Valid {
			return refused(RefuseAccountDisabled, "꺼진 계정에는 재설정 링크를 안 낸다 - 먼저 켜라")
		}
		token, err := auth.NewToken(auth.ResetToken)
		if err != nil {
			return err
		}
		if _, err := t.tx.ExecContext(t.ctx, `DELETE FROM password_reset WHERE account_id = ?`, accountID); err != nil {
			return fmt.Errorf("앞선 재설정 링크 지우기 실패: %w", err)
		}
		g = ResetGrant{AccountID: accountID, Login: login, Email: email.String, Token: token, ExpiresAt: now.Add(ResetTTL)}
		if _, err := t.tx.ExecContext(t.ctx, `
			INSERT INTO password_reset(token_hash, account_id, created_by, created_at, expires_at) VALUES (?, ?, ?, ?, ?)`,
			auth.Hash(token), accountID, who.AccountID, fmtTime(now), fmtTime(g.ExpiresAt)); err != nil {
			return fmt.Errorf("재설정 링크 기록 실패: %w", err)
		}
		t.LogEvent("account.reset_link", "", "", map[string]any{"account_id": accountID, "by": who.AccountID})
		return nil
	})
	if err != nil {
		return ResetGrant{}, err
	}
	return g, nil
}

// ResetFact 는 암호 정하기 화면이 보이는 재설정 링크의 사실이다. LiveDevices 는 지금 살아 있는 그 계정의 기기 토큰 수다(ResetView 만
// 채운다 - 정하면 끊긴다는 안내에 싣는다).
type ResetFact struct {
	AccountID, Login string
	ExpiresAt        time.Time
	LiveDevices      int
}

// liveReset 은 토큰이 가리키는 살아 있는 재설정 링크다(켜진 계정). 못 쓰면 ErrResetRefused 하나다. q 가 원장(읽기 먼저)이든 쓰기
// Tx(잠금 안 재확인)든 같은 술어다.
func liveReset(ctx context.Context, q Reader, token string, now time.Time) (ResetFact, error) {
	if k, ok := auth.KindOf(token); !ok || k != auth.ResetToken {
		return ResetFact{}, ErrResetRefused
	}
	var f ResetFact
	var exp string
	err := q.QueryRowContext(ctx, `
		SELECT r.account_id, a.login, r.expires_at FROM password_reset r JOIN account a ON a.id = r.account_id
		WHERE r.token_hash = ? AND r.expires_at > ? AND a.disabled_at IS NULL`, auth.Hash(token), fmtTime(now)).
		Scan(&f.AccountID, &f.Login, &exp)
	if errors.Is(err, sql.ErrNoRows) {
		return ResetFact{}, ErrResetRefused
	}
	if err != nil {
		return ResetFact{}, fmt.Errorf("재설정 링크 조회 실패: %w", err)
	}
	if f.ExpiresAt, err = parseTime(exp); err != nil {
		return ResetFact{}, err
	}
	return f, nil
}

// ResetView 는 토큰이 가리키는 살아 있는 재설정 링크와 그 계정의 살아 있는 기기 토큰 수를 읽는다(암호 정하기 화면). 읽기만 한다 - 수는
// 안내용이라 링크와 한 시점일 필요가 없다(철회는 ConsumeReset 이 잠금 안에서 다시 고른다).
func (s *Store) ResetView(ctx context.Context, token string, now time.Time) (ResetFact, error) {
	f, err := liveReset(ctx, s.db, token, atStamp(now))
	if err != nil {
		return f, err
	}
	if err := s.db.QueryRowContext(ctx, `SELECT count(*) `+liveAccountDevices, f.AccountID).Scan(&f.LiveDevices); err != nil {
		return ResetFact{}, fmt.Errorf("계정 기기 수 조회 실패: %w", err)
	}
	return f, nil
}

// liveDevice 는 machine 행이 살아 있는 기기 토큰인가다 - 토큰 없는 옛 머신 · 이미 철회된 기기는 빠진다. 재설정이 철회할 것, 암호 정하기
// 화면이 미리 세는 것, 관리 화면의 계정별 기기 수가 같은 술어다.
const liveDevice = `token_hash IS NOT NULL AND revoked_at IS NULL`

// liveAccountDevices 는 계정 하나(자리표 하나)의 살아 있는 기기 토큰이다.
const liveAccountDevices = `FROM machine WHERE account_id = ? AND ` + liveDevice

// ResetResult 는 재설정 결과다. 세션은 그 계정의 새 것이고, EndedSessions 는 지운 앞선 세션들의 id 해시다(표면이 그 스트림을 끊는다).
// RevokedDevices 는 이 재설정이 철회한 기기 토큰 수, DroppedCodes 는 지운 승인 대기 기기 코드 수다(둘 다 fd login 을 다시 해야 한다).
type ResetResult struct {
	WebLogin
	Login          string
	EndedSessions  []string
	RevokedDevices int
	DroppedCodes   int64
}

// EventAccountPasswordSet 은 재설정 링크로 암호를 정한 기록이다 - 끝낸 세션 수 · 철회한 기기(수 · id) · 지운 기기 코드 수를 싣는다.
const EventAccountPasswordSet = "account.password_set"

// ConsumeReset 은 재설정 링크를 한 번 써서 암호를 바꾸고, 그 계정의 앞선 화면 세션 · 로그인 코드와 기기 토큰 · 승인 대기 기기 코드를 모두
// 끝내고, 새 세션을 연다. passwordHash 는 표면이 잠금 밖에서 해시한 글이다.
//
// ★ 재설정은 계정을 되찾는 길이라 그 계정의 자격증명을 전부 끊는다(설계 「관리자 화면」). 화면 세션만 끝내고 기기 토큰을 남기면, 탈취한
// 쪽이 그사이 묶은 기기가 재설정 뒤에도 그 계정으로 계속 쓴다.
//
// ★ 링크를 쓴(useResetRow) 바로 뒤, 무엇이든 바꾸기 **전에** 그 계정 행을 잡는다(lockCredRow). 관측 트랜잭션은 계정 행 → 기기 행 순으로
// FOR KEY SHARE 를 잡고 기기 철회 UPDATE 는 그와 안 부딪히므로, 계정 행 하나로 그 계정의 모든 기기 관측과 한 줄로 선다(잡는 자격 행은
// 하나뿐이다). 다른 업무 쓰기와는 이미 전역 쓰기 잠금으로 줄 섰다.
//
// ★ 재설정 기록(account.password_set)은 커밋 뒤 예약(LogEvent)이 아니라 **이 Tx 안에** 넣는다(insertCommittedEvent) - 커밋 뒤 흘리기는
// 예산 하나를 나눠 쓰므로 기기가 많으면 계정 복구의 감사 근거가 빠질 수 있다. 철회한 기기 id 를 함께 실어, 기기마다의 machine.revoke(기기
// 철회와 같은 한 자리 - 예약)가 빠져도 무엇을 끊었는지가 원장에 남는다. 행은 커밋될 때만 있다.
func (s *Store) ConsumeReset(ctx context.Context, token, passwordHash, userAgent string, clock Clock) (ResetResult, error) {
	if passwordHash == "" {
		return ResetResult{}, errors.New("재설정에 암호 해시가 없다")
	}
	if _, err := liveReset(ctx, s.db, token, atStamp(clock())); err != nil {
		return ResetResult{}, err
	}
	var out ResetResult
	err := s.Tx(ctx, func(t *Tx) error {
		now := atStamp(clock())
		f, err := liveReset(t.ctx, t.tx, token, now)
		if err != nil {
			return err
		}
		if err := useResetRow(t, token, now); err != nil {
			return err
		}
		lk, err := lockCredRow(t, credAccount, f.AccountID)
		if err != nil {
			return err
		}
		if _, err := t.tx.ExecContext(t.ctx, `UPDATE account SET password_hash = ? WHERE id = ?`, passwordHash, f.AccountID); err != nil {
			return fmt.Errorf("암호 기록 실패: %w", err)
		}
		ended, err := endAccountSessions(t, f.AccountID)
		if err != nil {
			return err
		}
		dev, err := revokeAccountDevices(t, lk, f.AccountID, now)
		if err != nil {
			return err
		}
		login, err := t.openWebSession(f.AccountID, userAgent, now)
		if err != nil {
			return err
		}
		out = ResetResult{WebLogin: login, Login: f.Login, EndedSessions: ended, RevokedDevices: len(dev.machines), DroppedCodes: dev.codes}
		return t.insertCommittedEvent(EventAccountPasswordSet, map[string]any{"account_id": f.AccountID, "via": revokeViaReset,
			"sessions_ended": len(ended), "devices_revoked": len(dev.machines), "machine_ids": dev.machines,
			"device_codes_dropped": dev.codes})
	})
	if err != nil {
		return ResetResult{}, err
	}
	return out, nil
}

// useResetRow 는 재설정의 한 번 술어다(지우기 + 아직 안 끝남). 바꾼 행 수가 1 이 아니면 거절한다(TestResetPredicateStandsAlone).
func useResetRow(t *Tx, token string, now time.Time) error {
	res, err := t.tx.ExecContext(t.ctx, `DELETE FROM password_reset WHERE token_hash = ? AND expires_at > ?`, auth.Hash(token), fmtTime(now))
	if err != nil {
		return fmt.Errorf("재설정 링크 지우기 실패: %w", err)
	}
	if n, err := res.RowsAffected(); err != nil || n != 1 {
		return ErrResetRefused
	}
	return nil
}

// endAccountSessions 는 계정의 화면 세션 · 로그인 코드 행을 모두 지우고 그 id 해시를 돌려준다.
func endAccountSessions(t *Tx, accountID string) ([]string, error) {
	rows, err := t.tx.QueryContext(t.ctx, `SELECT id_hash FROM web_session WHERE account_id = ? ORDER BY id_hash`, accountID)
	if err != nil {
		return nil, fmt.Errorf("화면 세션 조회 실패: %w", err)
	}
	var ended []string
	for rows.Next() {
		var h string
		if err := rows.Scan(&h); err != nil {
			rows.Close()
			return nil, fmt.Errorf("화면 세션 행 해석 실패: %w", err)
		}
		ended = append(ended, h)
	}
	// ★ 훑기 오류를 지우기 전에 잰다 - 일부만 읽은 목록으로 행을 다 지우면 끊을 스트림이 빠진다.
	if err := rows.Err(); err != nil {
		rows.Close()
		return nil, fmt.Errorf("화면 세션 훑기 실패: %w", err)
	}
	if err := rows.Close(); err != nil {
		return nil, err
	}
	if _, err := t.tx.ExecContext(t.ctx, `DELETE FROM web_session WHERE account_id = ?`, accountID); err != nil {
		return nil, fmt.Errorf("화면 세션 지우기 실패: %w", err)
	}
	for _, h := range ended {
		t.EndCredential(CredentialEnd{Kind: EndWebSession, ID: h, Reason: EndRevoked})
	}
	return ended, nil
}

// revokedDevices 는 revokeAccountDevices 가 끝낸 것이다: 철회한 기기 id(순서대로)와 지운 기기 코드 수.
type revokedDevices struct {
	machines []string
	codes    int64
}

// revokeAccountDevices 는 계정의 살아 있는 기기 토큰을 모두 철회하고(기기마다 revokeMachineRow - 기기 철회와 같은 원장 · 끊기 · 기록),
// 그 계정으로 승인됐지만 아직 토큰으로 안 바꾼 기기 코드를 지운다(승인한 기기가 재설정 뒤에 교환해 새 토큰을 받지 않게 - 이미 바꾼 코드는
// 남겨 그 재폴링이 「이미 썼다」를 계속 받는다). 토큰 없는 옛 머신 · 이미 철회된 기기는 건드리지 않는다. 철회의 「누가」는 그 계정
// 자신이다(재설정 링크를 쓴 사람).
//
// lk 는 부르는 쪽이 이 Tx 에서 잡은 그 계정 행이다 - 기기 목록을 그 잠금 아래에서 읽고, 기기마다 revokeMachineRow 가 그것을 다시 잰다.
func revokeAccountDevices(t *Tx, lk credLock, accountID string, now time.Time) (revokedDevices, error) {
	var d revokedDevices
	if err := eachRow(t.ctx, t.tx, `SELECT id `+liveAccountDevices+` ORDER BY id`, []any{accountID}, "계정 기기", func(r *rowSet) error {
		var id string
		if err := r.Scan(&id); err != nil {
			return err
		}
		d.machines = append(d.machines, id)
		return nil
	}); err != nil {
		return d, err
	}
	for _, id := range d.machines {
		if err := revokeMachineRow(t, lk, id, accountID, accountID, revokeViaReset, now); err != nil {
			return d, err
		}
	}
	res, err := t.tx.ExecContext(t.ctx, `DELETE FROM device_code WHERE approved_by = ? AND issued_machine IS NULL`, accountID)
	if err != nil {
		return d, fmt.Errorf("승인된 기기 코드 지우기 실패: %w", err)
	}
	if d.codes, err = res.RowsAffected(); err != nil {
		return d, err
	}
	return d, nil
}

// SetAccountRole 은 계정의 역할을 바꾼다. 마지막으로 켜진 관리자를 내리는 것은 거절한다(RefuseLastAdmin). 같은 역할이면 아무것도 안
// 바꾸는 성공이다. by 는 바꾼 관리자다 - 쓰기 Tx 안에서 다시 판정한다(서로를 동시에 내리는 두 관리자 중 뒤에 선 쪽은 이미 관리자가
// 아니라 거절된다).
func (s *Store) SetAccountRole(ctx context.Context, accountID, role string, by Actor, clock Clock) (Revocation, error) {
	if err := JudgeRole(role); err != nil {
		return Revocation{}, err
	}
	r := Revocation{AccountID: accountID}
	t, err := s.txRun(ctx, func(t *Tx) error {
		now := atStamp(clock())
		who, err := t.RequireActor(by, now)
		if err != nil {
			return err
		}
		var cur string
		var disabled sql.NullString
		err = t.tx.QueryRowContext(t.ctx, `SELECT role, disabled_at FROM account WHERE id = ?`, accountID).Scan(&cur, &disabled)
		if errors.Is(err, sql.ErrNoRows) {
			return notFound(NFAccount, "", accountID)
		}
		if err != nil {
			return fmt.Errorf("계정 조회 실패(id=%q): %w", clip(accountID, 64), err)
		}
		if cur == role {
			return nil
		}
		if cur == auth.RoleAdmin && !disabled.Valid {
			if err := refuseLastLiveAdmin(t, "마지막으로 켜진 관리자는 못 내린다 - 다른 관리자를 먼저 세워라"); err != nil {
				return err
			}
		}
		if _, err := t.tx.ExecContext(t.ctx, `UPDATE account SET role = ? WHERE id = ?`, role, accountID); err != nil {
			return fmt.Errorf("역할 바꾸기 실패: %w", err)
		}
		payload := map[string]any{"account_id": accountID, "role": role, "by": who.AccountID}
		if cur == auth.RoleAdmin {
			d, err := dropIssuedLinks(t, accountID, false, now)
			if err != nil {
				return err
			}
			d.into(payload)
		}
		r.Changed = true
		// 역할 바꾸기는 토큰을 철회하지 않는다 - 옛 역할을 쥔 열린 스트림만 끊고(reauth), 같은 자격증명으로 다시 붙으면 새 역할을 읽는다.
		// 세대는 이 잠금 안에서 낸다 - 늦게 온 이 신호가 그 뒤의 역할로 인가된 스트림을 고르지 않게.
		t.EndCredential(CredentialEnd{Kind: EndAccount, ID: accountID, Reason: EndReauth, Gen: s.roleGen.Add(1)})
		t.LogEvent("account.role", "", "", payload)
		return nil
	})
	r.StreamsCut = t.streamsCut
	return r, err
}

// droppedLinks 는 dropIssuedLinks 가 끝낸 링크 수다.
type droppedLinks struct{ invites, resets int64 }

func (d droppedLinks) into(payload map[string]any) {
	payload["invites_revoked"], payload["resets_dropped"] = d.invites, d.resets
}

// dropIssuedLinks 는 그 계정이 낸 안 쓴 초대를 철회하고 그 계정이 낸 재설정 링크를 지운다. 관리자 자격을 잃는(강등 · 끄기) 같은 Tx
// 에서 부른다. ownResets 면 그 계정 **앞으로** 난 재설정 링크도 지운다(끄기 - 다시 켰을 때 옛 링크가 되살아나지 않게).
//
// ★ 링크를 낸 관리자는 결과 화면에서 그 링크를 봤다(기본 Mailer 는 화면에 보이기다). 소비 술어는 낸 사람의 지금 자격을 안 보므로,
// 여기서 끝내지 않으면 강등 · 끄기 뒤에도 그 링크로 관리자 계정을 세우거나 남의 암호를 정할 수 있다. 다시 올리거나 켜도 끝낸 링크는
// 안 살아난다.
func dropIssuedLinks(t *Tx, accountID string, ownResets bool, now time.Time) (droppedLinks, error) {
	var d droppedLinks
	res, err := t.tx.ExecContext(t.ctx, `UPDATE invite SET revoked_at = ? WHERE created_by = ? AND used_at IS NULL AND revoked_at IS NULL`,
		fmtTime(now), accountID)
	if err != nil {
		return d, fmt.Errorf("낸 초대 철회 실패: %w", err)
	}
	if d.invites, err = res.RowsAffected(); err != nil {
		return d, err
	}
	q := `DELETE FROM password_reset WHERE created_by = ?`
	args := []any{accountID}
	if ownResets {
		q += ` OR account_id = ?`
		args = append(args, accountID)
	}
	if res, err = t.tx.ExecContext(t.ctx, q, args...); err != nil {
		return d, fmt.Errorf("재설정 링크 지우기 실패: %w", err)
	}
	if d.resets, err = res.RowsAffected(); err != nil {
		return d, err
	}
	return d, nil
}

// refuseLastLiveAdmin 은 켜진 관리자가 하나뿐이면 거절한다(그 하나를 내리거나 끄기 직전에 부른다).
func refuseLastLiveAdmin(t *Tx, reason string) error {
	var live int
	if err := t.tx.QueryRowContext(t.ctx,
		`SELECT count(*) FROM account WHERE role = ? AND disabled_at IS NULL`, auth.RoleAdmin).Scan(&live); err != nil {
		return fmt.Errorf("켜진 관리자 재기 실패: %w", err)
	}
	if live <= 1 {
		return refused(RefuseLastAdmin, reason)
	}
	return nil
}

// Account 는 계정 목록의 한 행이다(비밀 칸은 없다 - 암호는 있는가만).
type Account struct {
	ID, Login, DisplayName, Email, Role string
	CreatedAt, DisabledAt               time.Time
	HasPassword                         bool
	// LiveDevices 는 철회되지 않은 기기 토큰 수다.
	LiveDevices int
}

// ListAccounts 는 계정 목록이다(로그인 이름 순). 읽기만 한다.
func (s *Store) ListAccounts(ctx context.Context) ([]Account, error) {
	rows, err := s.db.QueryContext(ctx, `
		SELECT a.id, a.login, a.display_name, coalesce(a.email, ''), a.role, a.created_at, coalesce(a.disabled_at, ''),
			a.password_hash IS NOT NULL,
			(SELECT count(*) FROM machine m WHERE m.account_id = a.id AND `+liveDevice+`)
		FROM account a ORDER BY a.login`)
	if err != nil {
		return nil, fmt.Errorf("계정 목록 조회 실패: %w", err)
	}
	defer rows.Close()
	var out []Account
	for rows.Next() {
		var a Account
		var created, disabled string
		if err := rows.Scan(&a.ID, &a.Login, &a.DisplayName, &a.Email, &a.Role, &created, &disabled, &a.HasPassword,
			&a.LiveDevices); err != nil {
			return nil, fmt.Errorf("계정 행 해석 실패: %w", err)
		}
		if a.CreatedAt, err = parseTime(created); err != nil {
			return nil, err
		}
		if a.DisabledAt, err = parseTime(disabled); err != nil {
			return nil, err
		}
		out = append(out, a)
	}
	return out, rows.Err()
}
