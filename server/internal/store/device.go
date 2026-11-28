package store

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/kweiza/flightdeck/internal/auth"
)

// 기기 코드 흐름(`fd login`) - 코드 내기 · 사람의 승인 · 토큰 교환. 표는 증분 020 의 device_code 와 machine 의 토큰 칸이다.
//
// ★ 비밀은 둘이다. 폴링 코드(DeviceCode, 원장에는 sha256 인 code_hash 만)는 CLI 만 쥐고, 기기 토큰(`fdd_`, 원장에는 sha256 과 앞
// 8글자만)은 교환 응답에 한 번 실린다. 사람이 화면에 치는 user_code 는 비밀이 아니다 - 터미널에 뜨고, 승인 화면에서 그 값을 쳐야만
// 승인이 켜진다(남이 보낸 링크로 남의 기기를 승인하는 길을 막는 것이 그 값의 몫이다). 이벤트 · 오류에는 비밀 원값을 안 싣는다.
//
// ★ 승인과 교환은 **한 번만** 선다. 술어가 곧 판정이다: 승인은 `approved_by IS NULL`, 교환은 `issued_machine IS NULL` 인 행만
// 바꾸고, 바꾼 행 수가 1 이 아니면 되감는다. 전역 쓰기 잠금 아래라 이미 직렬이지만 술어가 그 사실에 기대지 않는다.

// DeviceCodeTTL 은 기기 코드 하나의 수명이다(코드 내기부터 교환까지 전부).
const DeviceCodeTTL = 10 * time.Minute

// DeviceCodeInterval 은 CLI 가 교환을 다시 묻는 간격이다.
const DeviceCodeInterval = 3 * time.Second

// devicePendingMax 는 한 원장에 동시에 살아 있는(만료 전 · 승인 전) 기기 코드의 상한이다. 코드 내기는 자격증명 없이 부르는 길이라
// 상한이 없으면 아무나 행을 무한히 쌓는다.
const devicePendingMax = 200

// userCodeAlphabet 은 사람이 옮겨 치는 코드의 글자다 - 모음(낱말이 되는 것)과 헷갈리는 글자(0 O 1 I L)를 뺀 대문자 자음 20자.
const userCodeAlphabet = "BCDFGHJKMNPQRSTVWXYZ"

// userCodeLen 은 user_code 의 글자 수다(가운데 하이픈 빼고). 20^8 ≈ 2.6e10.
const userCodeLen = 8

// 거절 사유(AccountRefusedError.Code) - 기기 코드 흐름.
const (
	RefuseDeviceCodeUnknown  = "device_code_unknown"
	RefuseDeviceCodeExpired  = "device_code_expired"
	RefuseDeviceCodeApproved = "device_code_already_approved"
	RefuseDeviceCodeIssued   = "device_code_already_used"
	RefuseDeviceCodePending  = "authorization_pending"
	RefuseDeviceCodeFlood    = "device_code_flood"
	RefuseDeviceBadInput     = "device_bad_input"
	RefuseAccountDisabled    = "account_disabled"
)

// DeviceCodeRequest 는 코드 내기의 입력이다. 모두 요청 사실이다 - 승인 화면이 사람에게 그대로 보인다.
type DeviceCodeRequest struct {
	// Name 은 기기가 스스로 적은 이름(호스트 이름)이다. 승인 화면에 보이고 새 기기 행의 이름이 된다.
	Name string
	// MachineHint 는 이 머신의 지금 machine-id 다. 같은 계정(또는 소유자 계정이 이어받을 주인 없는 행)이면 그 행에 토큰을 단다.
	MachineHint string
	// IP 는 요청한 곳이다(승인 화면에 보인다).
	IP string
}

// DeviceCodeGrant 는 새로 낸 기기 코드다. DeviceCode 는 원값이고 여기 한 번뿐이다.
type DeviceCodeGrant struct {
	DeviceCode string
	UserCode   string
	ExpiresAt  time.Time
	Interval   time.Duration
}

// deviceHintMax 는 machine_hint 의 최대 길이다. machine-id 는 `m-` + 32 hex 다.
const deviceHintMax = 64

// JudgeMachineHint 는 machine_hint 가 쓸 만한 모양인가다. 순수 함수다. 빈 글은 「힌트 없음」이다. 영숫자와 `-` `_` `.` 만 -
// 기기 id 는 원장 키이자 로그 · 화면에 그대로 실린다.
func JudgeMachineHint(hint string) error {
	if hint == "" {
		return nil
	}
	if len(hint) > deviceHintMax {
		return fmt.Errorf("machine_hint 가 %d 자를 넘는다", deviceHintMax)
	}
	for i := 0; i < len(hint); i++ {
		c := hint[i]
		if !(c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || c == '-' || c == '_' || c == '.') {
			return errors.New("machine_hint 에 쓸 수 없는 글자가 있다 - 영숫자 · - _ . 만 쓴다")
		}
	}
	return nil
}

// deviceNameMax 는 기기 이름의 최대 글자 수다.
const deviceNameMax = 64

// shownDeviceName 은 기기가 적은 이름을 원장 칸에 맞게 다듬는다(제어 문자를 걷고 자른다). 비면 "unnamed" 다.
func shownDeviceName(name string) string {
	n := clip(shownAgent(name), deviceNameMax)
	if n == "" {
		return "unnamed"
	}
	return n
}

// CreateDeviceCode 는 기기 코드 하나를 낸다. 자격증명 없이 부르는 길이다(아직 토큰이 없는 기기가 부른다).
func (s *Store) CreateDeviceCode(ctx context.Context, req DeviceCodeRequest, now time.Time) (DeviceCodeGrant, error) {
	hint := strings.TrimSpace(req.MachineHint)
	if err := JudgeMachineHint(hint); err != nil {
		return DeviceCodeGrant{}, refused(RefuseDeviceBadInput, err.Error())
	}
	if !utf8.ValidString(req.Name) {
		return DeviceCodeGrant{}, refused(RefuseDeviceBadInput, "기기 이름이 UTF-8 이 아니다")
	}
	now = atStamp(now)
	code, err := auth.NewToken(auth.DeviceToken)
	if err != nil {
		return DeviceCodeGrant{}, err
	}
	// 폴링 코드는 기기 토큰과 같은 세기의 난수다. 접두를 바꿔 기기 토큰으로 오인되지 않게 한다(헤더로 내밀면 모양에서 거절된다).
	code = "fdc_" + strings.TrimPrefix(code, string(auth.DeviceToken))
	out := DeviceCodeGrant{DeviceCode: code, ExpiresAt: now.Add(DeviceCodeTTL), Interval: DeviceCodeInterval}
	err = s.Tx(ctx, func(t *Tx) error {
		// 끝난 코드는 치운다: 만료됐고 토큰을 안 낸 행. 토큰을 낸 행은 그 기기가 어디서 왔는지의 기록이라 남긴다.
		if _, err := t.tx.ExecContext(t.ctx, `DELETE FROM device_code WHERE expires_at <= ? AND issued_machine IS NULL`, fmtTime(now)); err != nil {
			return fmt.Errorf("끝난 기기 코드 치우기 실패: %w", err)
		}
		var pending int
		if err := t.tx.QueryRowContext(t.ctx, `SELECT count(*) FROM device_code WHERE approved_by IS NULL`).Scan(&pending); err != nil {
			return fmt.Errorf("살아 있는 기기 코드 재기 실패: %w", err)
		}
		if pending >= devicePendingMax {
			return refused(RefuseDeviceCodeFlood, "승인을 기다리는 기기 코드가 너무 많다 - 몇 분 뒤에 다시 해라")
		}
		for try := 0; ; try++ {
			uc, err := newUserCode()
			if err != nil {
				return err
			}
			var n int
			if err := t.tx.QueryRowContext(t.ctx, `SELECT count(*) FROM device_code WHERE user_code = ?`, uc).Scan(&n); err != nil {
				return fmt.Errorf("기기 코드 겹침 확인 실패: %w", err)
			}
			if n == 0 {
				out.UserCode = uc
				break
			}
			if try >= 8 {
				return errors.New("겹치지 않는 사람 코드를 못 골랐다")
			}
		}
		_, err := t.tx.ExecContext(t.ctx, `
			INSERT INTO device_code(code_hash, user_code, machine_hint, requested_name, requested_ip, requested_at, expires_at)
			VALUES (?, ?, ?, ?, ?, ?, ?)`,
			auth.Hash(code), out.UserCode, nullStr(hint), shownDeviceName(req.Name), clip(strings.TrimSpace(req.IP), 64),
			fmtTime(now), fmtTime(out.ExpiresAt))
		if err != nil {
			return fmt.Errorf("기기 코드 기록 실패: %w", err)
		}
		t.LogEvent("device_code.create", "", "", map[string]any{"user_code": out.UserCode, "machine_hint": hint})
		return nil
	})
	if err != nil {
		return DeviceCodeGrant{}, err
	}
	return out, nil
}

// newUserCode 는 사람이 치는 코드 하나다: XXXX-XXXX.
func newUserCode() (string, error) {
	var b [userCodeLen]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", fmt.Errorf("난수를 못 읽었다: %w", err)
	}
	var sb strings.Builder
	for i, v := range b {
		if i == userCodeLen/2 {
			sb.WriteByte('-')
		}
		// 256 은 20 의 배수가 아니라 아주 조금 치우친다(앞 16글자가 1/256 더 자주). 사람 코드의 몫(남의 링크로 승인 못 하게)에는
		// 상관없다.
		sb.WriteByte(userCodeAlphabet[int(v)%len(userCodeAlphabet)])
	}
	return sb.String(), nil
}

// NormalizeUserCode 는 사람이 친 코드를 원장의 꼴(대문자 XXXX-XXXX)로 맞춘다. 순수 함수다. 공백 · 하이픈 · 대소문자를 가리지 않는다.
func NormalizeUserCode(v string) string {
	var sb strings.Builder
	for _, r := range strings.ToUpper(v) {
		if r >= 'A' && r <= 'Z' {
			sb.WriteRune(r)
		}
	}
	s := sb.String()
	if len(s) != userCodeLen {
		return s
	}
	return s[:userCodeLen/2] + "-" + s[userCodeLen/2:]
}

// DeviceRequest 는 승인 화면이 보이는 기기 코드 한 행이다(비밀 칸은 없다).
type DeviceRequest struct {
	UserCode    string
	Name        string
	IP          string
	RequestedAt time.Time
	ExpiresAt   time.Time
	Approved    bool
}

// ApproveDeviceCode 는 사람이 친 user_code 의 기기 코드를 그 계정으로 승인한다. 한 번만 선다(`approved_by IS NULL`). accountID 는
// 승인하는 사람의 계정(화면 세션의 주체)이다. 승인한 행의 요청 사실을 돌려준다.
func (s *Store) ApproveDeviceCode(ctx context.Context, userCode, accountID string, now time.Time) (DeviceRequest, error) {
	uc := NormalizeUserCode(userCode)
	now = atStamp(now)
	var out DeviceRequest
	err := s.Tx(ctx, func(t *Tx) error {
		var disabled sql.NullString
		err := t.tx.QueryRowContext(t.ctx, `SELECT disabled_at FROM account WHERE id = ?`, accountID).Scan(&disabled)
		if errors.Is(err, sql.ErrNoRows) {
			return notFound(NFAccount, "", accountID)
		}
		if err != nil {
			return fmt.Errorf("계정 조회 실패: %w", err)
		}
		if disabled.Valid {
			return refused(RefuseAccountDisabled, "꺼진 계정은 기기를 승인할 수 없다")
		}
		var reqAt, exp string
		var approvedBy sql.NullString
		err = t.tx.QueryRowContext(t.ctx, `
			SELECT requested_name, requested_ip, requested_at, expires_at, approved_by
			FROM device_code WHERE user_code = ?`, uc).Scan(&out.Name, &out.IP, &reqAt, &exp, &approvedBy)
		if errors.Is(err, sql.ErrNoRows) {
			return refused(RefuseDeviceCodeUnknown, "그 코드의 기기 요청이 없다 - 터미널에 뜬 코드를 그대로 쳐라")
		}
		if err != nil {
			return fmt.Errorf("기기 코드 조회 실패: %w", err)
		}
		if out.RequestedAt, err = parseTime(reqAt); err != nil {
			return err
		}
		if out.ExpiresAt, err = parseTime(exp); err != nil {
			return err
		}
		if !now.Before(out.ExpiresAt) {
			return refused(RefuseDeviceCodeExpired, "그 기기 요청은 만료됐다 - 기기에서 fd login 을 다시 해라")
		}
		if approvedBy.Valid {
			return refused(RefuseDeviceCodeApproved, "그 기기 요청은 이미 승인됐다")
		}
		res, err := t.tx.ExecContext(t.ctx, `
			UPDATE device_code SET approved_by = ?, approved_at = ?
			WHERE user_code = ? AND approved_by IS NULL`, accountID, fmtTime(now), uc)
		if err != nil {
			return fmt.Errorf("기기 승인 기록 실패: %w", err)
		}
		if n, err := res.RowsAffected(); err != nil || n != 1 {
			return refused(RefuseDeviceCodeApproved, "그 기기 요청은 이미 승인됐다")
		}
		out.UserCode, out.Approved = uc, true
		t.LogEvent("device_code.approve", "", "", map[string]any{"user_code": uc, "account_id": accountID})
		return nil
	})
	if err != nil {
		return DeviceRequest{}, err
	}
	return out, nil
}

// DeviceLogin 은 교환으로 낸 기기 토큰이다. Token 은 원값이고 여기 한 번뿐이다.
type DeviceLogin struct {
	Token     string
	MachineID string
	AccountID string
	Login     string
	Name      string
	// HintUsed 는 기기 행이 그 머신의 machine-id(힌트)와 같은가다. 거짓이면 새 id 를 냈다(힌트가 없었거나 남의 행이었다).
	HintUsed bool
}

// HintVerdict 는 machine_hint 를 그 기기 행으로 쓸지의 판정이다.
type HintVerdict struct {
	Use    bool // 힌트를 기기 행 id 로 쓴다
	Exists bool // 그 id 의 행이 이미 있다(토큰을 그 행에 단다)
	Reason string
}

// JudgeHintAdoption 은 승인한 계정 account 의 기기 토큰을 그 머신의 machine-id(hint) 행에 달아도 되는가다. 순수 함수다.
// rowExists · rowAccount 는 hint 행의 사실(없으면 거짓 · 빈 글), owner 는 이 원장의 소유자 계정(store.OwnerAccount)이다.
//
//   - 행이 없다: 그 id 로 새 행을 만든다. 로그인 전에 그 머신이 연 세션이 없다는 뜻이라 이어 붙일 것도 없지만, 이후 그 머신의 로컬
//     id 와 토큰의 기기가 같아진다.
//   - 행이 그 계정의 것: 그 행에 토큰을 단다(다시 로그인 · 철회 뒤 다시 로그인).
//   - 행에 계정이 없다(전환 단계의 공용 토큰 · 무인증이 연 세션의 기기): **소유자 계정만** 이어받는다. 그 세션들은 FD_TOKEN 하나로 붙던
//     지금 배포 - 소유자의 배포 - 가 연 것이다. 다른 계정이 이어받으면 소유자의 옛 카드가 그 계정의 기기 몫이 된다.
//   - 행이 다른 계정의 것: 무시하고 새 id 를 낸다(설계 「로그인 · 가입」의 옛 기기 문단).
func JudgeHintAdoption(hint string, rowExists bool, rowAccount, account, owner string) HintVerdict {
	switch {
	case hint == "":
		return HintVerdict{Reason: "machine-id 힌트가 없다 - 새 기기 id 를 낸다"}
	case !rowExists:
		return HintVerdict{Use: true, Reason: "그 machine-id 의 기기 행이 없다 - 그 id 로 새 기기를 만든다"}
	case account != "" && rowAccount == account:
		return HintVerdict{Use: true, Exists: true, Reason: "그 machine-id 는 이 계정의 기기다 - 그 행에 토큰을 단다"}
	case rowAccount == "" && owner != "" && account == owner:
		return HintVerdict{Use: true, Exists: true, Reason: "주인 없는 옛 기기 행을 소유자 계정이 이어받는다"}
	case rowAccount == "":
		return HintVerdict{Reason: "주인 없는 옛 기기 행은 소유자 계정만 이어받는다 - 새 기기 id 를 낸다"}
	}
	return HintVerdict{Reason: "그 machine-id 는 다른 계정의 기기다 - 새 기기 id 를 낸다"}
}

// ExchangeDeviceCode 는 승인된 기기 코드를 한 번 기기 토큰으로 바꾼다(`issued_machine IS NULL`). 승인 전이면
// RefuseDeviceCodePending 이다 - CLI 가 간격을 두고 다시 묻는다.
//
// origin 은 CLI 가 이 서버를 부른 주소의 체계 · 호스트 · 포트다. 기기 행의 token_origin(표시용)에 남는다 - 판정의 입력이 아니다.
func (s *Store) ExchangeDeviceCode(ctx context.Context, deviceCode, origin string, now time.Time) (DeviceLogin, error) {
	if !strings.HasPrefix(deviceCode, "fdc_") || len(deviceCode) > 128 {
		return DeviceLogin{}, refused(RefuseDeviceCodeUnknown, "기기 코드가 아니다 - fd login 을 다시 해라")
	}
	origin = clip(strings.TrimSpace(origin), 200)
	now = atStamp(now)
	var out DeviceLogin
	err := s.Tx(ctx, func(t *Tx) error {
		h := auth.Hash(deviceCode)
		var hint, approvedBy, issued sql.NullString
		var name, exp string
		err := t.tx.QueryRowContext(t.ctx, `
			SELECT machine_hint, requested_name, expires_at, approved_by, issued_machine FROM device_code WHERE code_hash = ?`, h).
			Scan(&hint, &name, &exp, &approvedBy, &issued)
		if errors.Is(err, sql.ErrNoRows) {
			return refused(RefuseDeviceCodeUnknown, "그 기기 코드를 서버가 모른다(만료돼 치워졌거나 다른 서버의 것) - fd login 을 다시 해라")
		}
		if err != nil {
			return fmt.Errorf("기기 코드 조회 실패: %w", err)
		}
		if issued.Valid {
			return refused(RefuseDeviceCodeIssued, "그 기기 코드는 이미 토큰으로 바뀌었다(한 번만 쓴다) - fd login 을 다시 해라")
		}
		expires, err := parseTime(exp)
		if err != nil {
			return err
		}
		if !now.Before(expires) {
			return refused(RefuseDeviceCodeExpired, "기기 코드가 만료됐다 - fd login 을 다시 해라")
		}
		if !approvedBy.Valid {
			return refused(RefuseDeviceCodePending, "아직 승인되지 않았다")
		}
		account := approvedBy.String
		var login string
		var disabled sql.NullString
		if err := t.tx.QueryRowContext(t.ctx, `SELECT login, disabled_at FROM account WHERE id = ?`, account).Scan(&login, &disabled); err != nil {
			return fmt.Errorf("승인한 계정 조회 실패: %w", err)
		}
		if disabled.Valid {
			return refused(RefuseAccountDisabled, "승인한 계정이 꺼져 있다 - 관리자에게 물어라")
		}
		owner, err := ownerAccount(t.ctx, t.tx)
		if err != nil {
			return err
		}
		rowExists, rowAccount, rowName := false, "", ""
		if hint.Valid {
			var acc, nm sql.NullString
			err := t.tx.QueryRowContext(t.ctx, `SELECT account_id, name FROM machine WHERE id = ?`, hint.String).Scan(&acc, &nm)
			switch {
			case errors.Is(err, sql.ErrNoRows):
			case err != nil:
				return fmt.Errorf("옛 기기 행 조회 실패: %w", err)
			default:
				rowExists, rowAccount, rowName = true, acc.String, nm.String
			}
		}
		v := JudgeHintAdoption(hint.String, rowExists, rowAccount, account, owner)
		token, err := auth.NewToken(auth.DeviceToken)
		if err != nil {
			return err
		}
		machineID := hint.String
		if !v.Use {
			if machineID, err = newMachineID(); err != nil {
				return err
			}
		}
		stamp := fmtTime(now)
		if v.Exists {
			// ★ 토큰 칸 전부를 새 토큰으로 갈고 철회 표지를 지운다 - 철회는 그 토큰의 것이고, 사람이 그 기기를 다시 승인했다.
			// 이름(hostname · name)은 그대로다 - 화면이 고친 이름을 다시 로그인이 덮지 않는다(이름이 없던 옛 행만 채운다).
			if rowName == "" {
				rowName = shownDeviceName(name)
			}
			_, err = t.tx.ExecContext(t.ctx, `
				UPDATE machine SET account_id = ?, name = ?, token_hash = ?, token_prefix = ?, token_origin = ?,
				  issued_at = ?, revoked_at = NULL, revoked_by = NULL, last_seen = ?
				WHERE id = ?`, account, rowName, auth.Hash(token), auth.Prefix(token), nullStr(origin), stamp, stamp, machineID)
		} else {
			_, err = t.tx.ExecContext(t.ctx, `
				INSERT INTO machine(id, hostname, first_seen, last_seen, account_id, name, token_hash, token_prefix, token_origin, issued_at)
				VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
				machineID, shownDeviceName(name), stamp, stamp, account, shownDeviceName(name), auth.Hash(token), auth.Prefix(token),
				nullStr(origin), stamp)
		}
		if err != nil {
			return fmt.Errorf("기기 토큰 기록 실패: %w", err)
		}
		res, err := t.tx.ExecContext(t.ctx, `
			UPDATE device_code SET issued_machine = ? WHERE code_hash = ? AND approved_by IS NOT NULL AND issued_machine IS NULL`,
			machineID, h)
		if err != nil {
			return fmt.Errorf("기기 코드 교환 기록 실패: %w", err)
		}
		if n, err := res.RowsAffected(); err != nil || n != 1 {
			return refused(RefuseDeviceCodeIssued, "그 기기 코드는 이미 토큰으로 바뀌었다(한 번만 쓴다) - fd login 을 다시 해라")
		}
		var machineName string
		if err := t.tx.QueryRowContext(t.ctx, `SELECT coalesce(name, hostname) FROM machine WHERE id = ?`, machineID).Scan(&machineName); err != nil {
			return fmt.Errorf("기기 이름 조회 실패: %w", err)
		}
		out = DeviceLogin{Token: token, MachineID: machineID, AccountID: account, Login: login, Name: machineName, HintUsed: v.Use}
		t.LogEvent("machine.login", "", "", map[string]any{
			"machine_id": machineID, "account_id": account, "hint_used": v.Use, "hint_reason": v.Reason,
		})
		return nil
	})
	if err != nil {
		return DeviceLogin{}, err
	}
	return out, nil
}

// newMachineID 는 서버가 내는 기기 id 다. 클라이언트의 machine-id 와 같은 꼴(`m-` + 32 hex)이다.
func newMachineID() (string, error) {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", fmt.Errorf("난수를 못 읽었다: %w", err)
	}
	return "m-" + hex.EncodeToString(b[:]), nil
}

// Identity 는 주체 하나가 누구인가다(`fd whoami`).
type Identity struct {
	AccountID, Login, DisplayName, Role string
	MachineID, MachineName              string
}

// WhoAmI 는 계정(과 기기)의 표시 사실이다. machineID 가 비면 계정만 읽는다.
func (s *Store) WhoAmI(ctx context.Context, accountID, machineID string) (Identity, error) {
	id := Identity{AccountID: accountID, MachineID: machineID}
	err := s.db.QueryRowContext(ctx, `SELECT login, display_name, role FROM account WHERE id = ?`, accountID).
		Scan(&id.Login, &id.DisplayName, &id.Role)
	if errors.Is(err, sql.ErrNoRows) {
		return id, notFound(NFAccount, "", accountID)
	}
	if err != nil {
		return id, fmt.Errorf("계정 조회 실패: %w", err)
	}
	if machineID == "" {
		return id, nil
	}
	err = s.db.QueryRowContext(ctx, `SELECT coalesce(name, hostname) FROM machine WHERE id = ?`, machineID).Scan(&id.MachineName)
	if errors.Is(err, sql.ErrNoRows) {
		return id, notFound(NFMachine, "", machineID)
	}
	if err != nil {
		return id, fmt.Errorf("기기 조회 실패: %w", err)
	}
	return id, nil
}

// Device 는 기기 목록의 한 행이다(비밀 칸은 앞 8글자뿐).
type Device struct {
	ID, AccountID, Name, TokenPrefix, TokenOrigin string
	IssuedAt, LastSeen, RevokedAt                 time.Time
	HasToken                                      bool
}

// ListDevices 는 계정의 기기 목록이다. accountID 가 비면 전부다(관리자).
func (s *Store) ListDevices(ctx context.Context, accountID string) ([]Device, error) {
	q := `SELECT id, coalesce(account_id, ''), coalesce(name, hostname), coalesce(token_prefix, ''), coalesce(token_origin, ''),
		coalesce(issued_at, ''), last_seen, coalesce(revoked_at, ''), token_hash IS NOT NULL
		FROM machine`
	var args []any
	if accountID != "" {
		q += ` WHERE account_id = ?`
		args = append(args, accountID)
	}
	q += ` ORDER BY id`
	rows, err := s.db.QueryContext(ctx, q, args...)
	if err != nil {
		return nil, fmt.Errorf("기기 목록 조회 실패: %w", err)
	}
	defer rows.Close()
	var out []Device
	for rows.Next() {
		var d Device
		var issued, seen, revoked string
		if err := rows.Scan(&d.ID, &d.AccountID, &d.Name, &d.TokenPrefix, &d.TokenOrigin, &issued, &seen, &revoked, &d.HasToken); err != nil {
			return nil, fmt.Errorf("기기 행 해석 실패: %w", err)
		}
		for _, p := range []struct {
			dst *time.Time
			v   string
		}{{&d.IssuedAt, issued}, {&d.LastSeen, seen}, {&d.RevokedAt, revoked}} {
			if *p.dst, err = parseTime(p.v); err != nil {
				return nil, err
			}
		}
		out = append(out, d)
	}
	return out, rows.Err()
}
