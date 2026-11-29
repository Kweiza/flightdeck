package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/kweiza/flightdeck/internal/auth"
)

// 초대 - 관리자가 링크를 내고, 받은 사람이 그 링크로 계정을 만든다(설계 「관리자 화면」 · 「계정 · 토큰 · 행위자」).
//
// ★ 비밀은 링크의 토큰(fdi_) 하나다. 원장에는 해시만 남는다(invite.token_hash). 토큰 원값은 낸 그 응답에 한 번만 실리고, 이벤트 ·
// 오류 · 로그에는 초대 id 만 실린다.
//
// ★ 받는 쪽(가입 · 기기 코드 묶기)은 자격증명 없이 부르는 길이다. 틀린 토큰 · 끝난 초대는 **읽기로 먼저** 거절한다(쓰기 잠금 0) -
// 토큰을 추측하는 요청이 전역 쓰기 잠금을 줄 세우지 못하게. 소비는 잠금 안에서 같은 술어를 그때 시각으로 다시 잰다.

// InviteTTL 은 초대 링크의 수명이다.
const InviteTTL = 7 * 24 * time.Hour

// inviteEmailMax 는 초대에 적는 메일 주소의 최대 바이트다(RFC 5321 의 경로 상한).
const inviteEmailMax = 254

// 거절 사유(AccountRefusedError.Code) - 초대.
const (
	RefuseInviteUsed = "invite_used"
	RefuseBadRole    = "bad_role"
	RefuseBadEmail   = "bad_email"
)

// ErrInviteRefused 는 초대 링크를 못 쓴다는 것이다. 없음 · 만료 · 이미 씀 · 거둠을 가르지 않는다 - 가르면 토큰 추측이 「있는 초대」를
// 알아낸다. 처방은 「새 초대를 받아라」 하나로 같다.
var ErrInviteRefused = errors.New("초대 링크가 맞지 않거나 끝났다(만료 · 이미 씀 · 거둠) - 관리자에게 새 초대를 받아라")

// JudgeRole 은 계정 역할 값이 맞는가다. 순수 함수다.
func JudgeRole(role string) error {
	switch role {
	case auth.RoleMember, auth.RoleAdmin:
		return nil
	}
	return refused(RefuseBadRole, fmt.Sprintf("역할은 %s · %s 중 하나다", auth.RoleMember, auth.RoleAdmin))
}

// judgeEmail 은 초대 · 계정에 적는 메일 주소를 다듬는다. 빈 글은 「모름」이다. 순수 함수다 - 주소가 실제로 있는지는 안 잰다(보낼 곳을
// 적는 칸일 뿐 자격증명이 아니다).
func judgeEmail(v string) (string, error) {
	v = strings.TrimSpace(v)
	if v == "" {
		return "", nil
	}
	if !utf8.ValidString(v) || len(v) > inviteEmailMax || strings.ContainsAny(v, " \t\r\n<>\"") || strings.Count(v, "@") != 1 ||
		strings.HasPrefix(v, "@") || strings.HasSuffix(v, "@") {
		return "", refused(RefuseBadEmail, "메일 주소 꼴이 아니다(이름@도메인)")
	}
	return v, nil
}

// liveInviteID 는 토큰이 가리키는 살아 있는 초대의 id 다. 없음 · 만료 · 이미 씀 · 거둠은 모두 ErrInviteRefused 다. q 가 원장(읽기 먼저)이든
// 쓰기 Tx(잠금 안 재확인)든 같은 술어다.
func liveInviteID(ctx context.Context, q Reader, token string, now time.Time) (string, error) {
	if k, ok := auth.KindOf(token); !ok || k != auth.InviteToken {
		return "", ErrInviteRefused
	}
	var id string
	err := q.QueryRowContext(ctx, `
		SELECT id FROM invite WHERE token_hash = ? AND used_at IS NULL AND revoked_at IS NULL AND expires_at > ?`,
		auth.Hash(token), fmtTime(now)).Scan(&id)
	if errors.Is(err, sql.ErrNoRows) {
		return "", ErrInviteRefused
	}
	if err != nil {
		return "", fmt.Errorf("초대 조회 실패: %w", err)
	}
	return id, nil
}

// InviteGrant 는 새로 낸 초대다. Token 은 원값이고 여기 한 번뿐이다.
type InviteGrant struct {
	ID, Token, Role, Email string
	ExpiresAt              time.Time
}

// CreateInvite 는 초대 하나를 낸다. by 는 낸 관리자다 - 쓰기 Tx 안에서 그 세션 · 역할을 다시 읽어 판정한다(RequireActor). 계정이 없는
// 주체는 거절한다(invite.created_by 는 계정이어야 한다).
func (s *Store) CreateInvite(ctx context.Context, by Actor, role, email string, clock Clock) (InviteGrant, error) {
	if err := JudgeRole(role); err != nil {
		return InviteGrant{}, err
	}
	email, err := judgeEmail(email)
	if err != nil {
		return InviteGrant{}, err
	}
	var g InviteGrant
	err = s.Tx(ctx, func(t *Tx) error {
		now := atStamp(clock())
		who, err := t.RequireActor(by, now)
		if err != nil {
			return err
		}
		if who.AccountID == "" {
			return refused(RefuseNotAdmin, "초대는 관리자 계정이 낸다")
		}
		token, err := auth.NewToken(auth.InviteToken)
		if err != nil {
			return err
		}
		g = InviteGrant{ID: NewID(), Token: token, Role: role, Email: email, ExpiresAt: now.Add(InviteTTL)}
		if _, err := t.tx.ExecContext(t.ctx, `
			INSERT INTO invite(id, token_hash, created_by, role, email, created_at, expires_at)
			VALUES (?, ?, ?, ?, ?, ?, ?)`,
			g.ID, auth.Hash(token), who.AccountID, role, nullStr(email), fmtTime(now), fmtTime(g.ExpiresAt)); err != nil {
			return fmt.Errorf("초대 기록 실패: %w", err)
		}
		t.LogEvent("invite.create", "", "", map[string]any{"invite_id": g.ID, "role": role, "by": who.AccountID, "has_email": email != ""})
		return nil
	})
	if err != nil {
		return InviteGrant{}, err
	}
	return g, nil
}

// RevokeInvite 는 아직 안 쓴 초대를 거둔다. 없는 초대는 404, 이미 거둔 초대는 아무것도 안 바꾸는 성공(Changed 거짓)이다 - 둘을 같은
// Tx 안에서 가른다. 이미 쓴 초대는 거절한다(거둘 것이 없다 - 그 계정은 끄기로 다룬다).
func (s *Store) RevokeInvite(ctx context.Context, id string, by Actor, clock Clock) (bool, error) {
	changed := false
	err := s.Tx(ctx, func(t *Tx) error {
		now := atStamp(clock())
		who, err := t.RequireActor(by, now)
		if err != nil {
			return err
		}
		var used, revoked sql.NullString
		err = t.tx.QueryRowContext(t.ctx, `SELECT used_at, revoked_at FROM invite WHERE id = ?`, id).Scan(&used, &revoked)
		if errors.Is(err, sql.ErrNoRows) {
			return notFound(NFInvite, "", id)
		}
		if err != nil {
			return fmt.Errorf("초대 조회 실패(id=%q): %w", clip(id, 64), err)
		}
		switch {
		case revoked.Valid:
			return nil
		case used.Valid:
			return refused(RefuseInviteUsed, "이미 쓴 초대는 못 거둔다 - 그 계정을 끄려면 계정 목록에서 끈다")
		}
		if _, err := t.tx.ExecContext(t.ctx, `UPDATE invite SET revoked_at = ? WHERE id = ? AND used_at IS NULL AND revoked_at IS NULL`,
			fmtTime(now), id); err != nil {
			return fmt.Errorf("초대 거두기 실패: %w", err)
		}
		changed = true
		t.LogEvent("invite.revoke", "", "", map[string]any{"invite_id": id, "by": who.AccountID})
		return nil
	})
	return changed && err == nil, err
}

// InviteState 는 초대 목록에 보이는 상태다.
type InviteState string

const (
	InviteLive    InviteState = "live"
	InviteUsed    InviteState = "used"
	InviteRevoked InviteState = "revoked"
	InviteExpired InviteState = "expired"
)

// Invite 는 초대 목록의 한 행이다(비밀 칸은 없다).
type Invite struct {
	ID, Role, Email, CreatedByLogin, UsedByLogin string
	CreatedAt, ExpiresAt, UsedAt, RevokedAt      time.Time
	State                                        InviteState
}

// ListInvites 는 초대 목록이다(최근 것부터). 읽기만 한다.
func (s *Store) ListInvites(ctx context.Context, now time.Time) ([]Invite, error) {
	rows, err := s.db.QueryContext(ctx, `
		SELECT i.id, i.role, coalesce(i.email, ''), coalesce(c.login, ''), coalesce(u.login, ''),
			i.created_at, i.expires_at, coalesce(i.used_at, ''), coalesce(i.revoked_at, '')
		FROM invite i LEFT JOIN account c ON c.id = i.created_by LEFT JOIN account u ON u.id = i.used_by
		ORDER BY i.created_at DESC, i.id`)
	if err != nil {
		return nil, fmt.Errorf("초대 목록 조회 실패: %w", err)
	}
	defer rows.Close()
	var out []Invite
	for rows.Next() {
		var v Invite
		var created, expires, used, revoked string
		if err := rows.Scan(&v.ID, &v.Role, &v.Email, &v.CreatedByLogin, &v.UsedByLogin, &created, &expires, &used, &revoked); err != nil {
			return nil, fmt.Errorf("초대 행 해석 실패: %w", err)
		}
		for _, p := range []struct {
			dst *time.Time
			v   string
		}{{&v.CreatedAt, created}, {&v.ExpiresAt, expires}, {&v.UsedAt, used}, {&v.RevokedAt, revoked}} {
			if *p.dst, err = parseTime(p.v); err != nil {
				return nil, err
			}
		}
		v.State = judgeInviteState(v, now)
		out = append(out, v)
	}
	return out, rows.Err()
}

func judgeInviteState(v Invite, now time.Time) InviteState {
	switch {
	case !v.UsedAt.IsZero():
		return InviteUsed
	case !v.RevokedAt.IsZero():
		return InviteRevoked
	case !now.Before(v.ExpiresAt):
		return InviteExpired
	}
	return InviteLive
}

// InviteFact 는 가입 화면이 보이는 초대의 사실과 그 초대에 묶인 대기 기기다.
type InviteFact struct {
	ID, Role  string
	ExpiresAt time.Time
	Devices   []DeviceRequest
}

// InviteView 는 토큰이 가리키는 살아 있는 초대를 읽는다(가입 화면). 읽기만 한다 - 못 쓰는 초대는 ErrInviteRefused 하나다.
func (s *Store) InviteView(ctx context.Context, token string, now time.Time) (InviteFact, error) {
	now = atStamp(now)
	id, err := liveInviteID(ctx, s.db, token, now)
	if err != nil {
		return InviteFact{}, err
	}
	f := InviteFact{ID: id}
	var exp string
	if err := s.db.QueryRowContext(ctx, `SELECT role, expires_at FROM invite WHERE id = ?`, id).Scan(&f.Role, &exp); err != nil {
		return InviteFact{}, fmt.Errorf("초대 조회 실패: %w", err)
	}
	if f.ExpiresAt, err = parseTime(exp); err != nil {
		return InviteFact{}, err
	}
	rows, err := s.db.QueryContext(ctx, `
		SELECT user_code, requested_name, requested_ip, requested_at, expires_at FROM device_code
		WHERE invite_id = ? AND approved_by IS NULL AND expires_at > ? ORDER BY requested_at, user_code`, id, fmtTime(now))
	if err != nil {
		return InviteFact{}, fmt.Errorf("초대에 묶인 기기 조회 실패: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var d DeviceRequest
		var at, dexp string
		if err := rows.Scan(&d.UserCode, &d.Name, &d.IP, &at, &dexp); err != nil {
			return InviteFact{}, fmt.Errorf("기기 행 해석 실패: %w", err)
		}
		if d.RequestedAt, err = parseTime(at); err != nil {
			return InviteFact{}, err
		}
		if d.ExpiresAt, err = parseTime(dexp); err != nil {
			return InviteFact{}, err
		}
		f.Devices = append(f.Devices, d)
	}
	return f, rows.Err()
}

// SignupRequest 는 가입 폼 하나다. PasswordHash 는 표면이 이미 해시한 글이다(argon2 는 잠금 밖에서 돈다).
type SignupRequest struct {
	Token        string
	Login        string
	DisplayName  string
	PasswordHash string
	// UserCode 는 사람이 가입 화면에서 고른 기기 하나다(터미널에 뜬 코드). 비면 기기를 승인하지 않는다.
	UserCode  string
	UserAgent string
}

// Signup 은 가입 결과다. 세션은 새 계정의 것이다.
type Signup struct {
	WebLogin
	Login, Role string
	// Device 는 함께 승인한 기기다(Approved 가 참일 때만). DeviceRefusal 은 고른 기기를 승인하지 못한 까닭이다 - 가입은 그대로 선다.
	Device        DeviceRequest
	DeviceRefusal string
}

// AcceptInvite 는 초대로 계정을 만들고 그 계정의 화면 세션을 연다. 초대는 한 번만 쓴다.
//
// ★ 기기는 **사람이 고른 그 한 건만** 승인한다: 그 초대에 묶였고 아직 승인 안 됐고 안 끝난 행이어야 한다(judgeDeviceRow 에 초대 id 를
// 넘긴다). 가입 화면을 연 뒤에 묶인 코드 · 다른 초대의 코드는 고를 수 없고, 고르지 않은 코드는 이 길로 승인되지 않는다 - 그것들은
// 기기 승인 화면(/device)에서 사람이 따로 승인한다. 고른 기기를 못 승인해도(그사이 만료) 가입은 선다 - 사유는 DeviceRefusal 로 보인다.
func (s *Store) AcceptInvite(ctx context.Context, req SignupRequest, clock Clock) (Signup, error) {
	login := strings.TrimSpace(req.Login)
	if err := auth.JudgeLogin(login); err != nil {
		return Signup{}, refused(RefuseBadLogin, err.Error())
	}
	display := clip(strings.TrimSpace(strings.ToValidUTF8(req.DisplayName, "")), 100)
	if display == "" {
		display = login
	}
	if req.PasswordHash == "" {
		return Signup{}, errors.New("가입에 암호 해시가 없다")
	}
	uc := NormalizeUserCode(req.UserCode)
	if _, err := liveInviteID(ctx, s.db, req.Token, atStamp(clock())); err != nil {
		return Signup{}, err
	}
	var out Signup
	err := s.Tx(ctx, func(t *Tx) error {
		now := atStamp(clock())
		inviteID, err := liveInviteID(t.ctx, t.tx, req.Token, now)
		if err != nil {
			return err
		}
		var role string
		var email sql.NullString
		if err := t.tx.QueryRowContext(t.ctx, `SELECT role, email FROM invite WHERE id = ?`, inviteID).Scan(&role, &email); err != nil {
			return fmt.Errorf("초대 조회 실패: %w", err)
		}
		var taken int
		if err := t.tx.QueryRowContext(t.ctx, `SELECT count(*) FROM account WHERE login = ?`, login).Scan(&taken); err != nil {
			return fmt.Errorf("로그인 이름 확인 실패: %w", err)
		}
		if taken > 0 {
			return refused(RefuseLoginTaken, fmt.Sprintf("로그인 이름 %q 는 이미 있다 - 다른 이름을 골라라", login))
		}
		id := NewID()
		if _, err := t.tx.ExecContext(t.ctx, `
			INSERT INTO account(id, login, display_name, email, role, password_hash, created_at)
			VALUES (?, ?, ?, ?, ?, ?, ?)`,
			id, login, display, email, role, req.PasswordHash, fmtTime(now)); err != nil {
			return fmt.Errorf("계정 기록 실패: %w", err)
		}
		if err := useInviteRow(t, inviteID, id, now); err != nil {
			return err
		}
		out = Signup{Login: login, Role: role}
		if uc != "" {
			d, err := approveDeviceInTx(t, uc, id, now, inviteID)
			var ref *AccountRefusedError
			switch {
			case errors.As(err, &ref):
				out.DeviceRefusal = ref.Reason
			case err != nil:
				return err
			default:
				out.Device = d
				// 사람 코드는 싣지 않는다(ApproveDeviceCode 의 ★ - 아래 세션 열기가 실패해 되감겨도 이벤트는 남는다).
				t.LogEvent("device_code.approve", "", "", map[string]any{
					"account_id": id, "target_machine": d.Target.MachineID, "replaces": d.Target.Replaces,
					"via": "invite",
				})
			}
		}
		if out.WebLogin, err = t.openWebSession(id, req.UserAgent, now); err != nil {
			return err
		}
		t.LogEvent("invite.accept", "", "", map[string]any{"invite_id": inviteID, "account_id": id, "login": login, "role": role,
			"device_approved": out.Device.Approved})
		return nil
	})
	if err != nil {
		return Signup{}, err
	}
	return out, nil
}

// useInviteRow 는 초대의 한 번 술어다(`used_at IS NULL AND revoked_at IS NULL AND expires_at > 그때`). 앞의 조회가 이미 걸렀어도 이
// 술어가 따로 선다 - 바꾼 행 수가 1 이 아니면 거절한다(TestInvitePredicateStandsAlone 이 앞 조회 없이 이것만 잰다).
func useInviteRow(t *Tx, inviteID, accountID string, now time.Time) error {
	res, err := t.tx.ExecContext(t.ctx, `
		UPDATE invite SET used_at = ?, used_by = ?
		WHERE id = ? AND used_at IS NULL AND revoked_at IS NULL AND expires_at > ?`,
		fmtTime(now), accountID, inviteID, fmtTime(now))
	if err != nil {
		return fmt.Errorf("초대 쓰기 기록 실패: %w", err)
	}
	if n, err := res.RowsAffected(); err != nil || n != 1 {
		return ErrInviteRefused
	}
	return nil
}
