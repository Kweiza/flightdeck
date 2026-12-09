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

// devicePendingPerRequester 는 요청자 하나(requested_ip - api 의 요청자 키: IPv4 주소 · IPv6 /64)가 동시에 쥐는 대기 코드(만료 전 ·
// 승인 전)의 상한이다. 넘으면 **그 요청자의** 가장 오래된 대기 코드를 밀어낸다 - fd login 을 몇 번 다시 한 사람은 자기 옛 코드만 잃는다.
const devicePendingPerRequester = 5

// devicePendingMax 는 한 원장에 동시에 살아 있는 대기 기기 코드의 상한이다. 코드 내기는 자격증명 없이 부르는 길이라 상한이 없으면 아무나
// 행을 무한히 쌓는다.
//
// ★ 상한에 닿으면 **가장 많이 쥔 요청자의** 가장 오래된 대기 코드 하나를 밀어낸다 - 그 요청자가 새 요청자보다 둘 이상 더 쥐었을 때만
// (evictHeaviestRequester). 아니면 거절한다(RefuseDeviceCodeBusy). 앞선 판은 전역에서 가장 오래된 대기 코드를 밀어내서, 코드를 쏟아부으면
// 남의 대기 코드(사람이 지금 승인하려는 하나)를 골라 밀어낼 수 있었다. 이제 코드 하나를 쥔 사람은 둘 넘게 쥔 요청자가 있는 동안 안
// 밀리고, 쏟아붓는 쪽은 제 코드부터 잃는다. 상한을 고르게 채우려면 요청자 키(IPv4 주소 · IPv6 /64)가 devicePendingMax 개 가까이 있어야
// 하고, 그 속도는 api 의 전역 발급 속도 상한이 자른다.
const devicePendingMax = 200

// RefuseDeviceCodeBusy 는 전역 대기 상한에 닿아 코드를 안 낸 거절이다(잠시 뒤 다시).
const RefuseDeviceCodeBusy = "device_code_busy"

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
	RefuseDeviceRevoked      = "device_revoked"
	RefuseDeviceBadInput     = "device_bad_input"
	RefuseAccountDisabled    = "account_disabled"
)

// DeviceCodeRequest 는 코드 내기의 입력이다. 모두 요청 사실이다 - 승인 화면이 사람에게 그대로 보인다.
type DeviceCodeRequest struct {
	// Name 은 기기가 스스로 적은 이름(호스트 이름)이다. 승인 화면에 보이고 새 기기 행의 이름이 된다.
	Name string
	// MachineHint 는 이 머신의 지금 machine-id 다. 같은 계정(또는 소유자 계정이 이어받을 주인 없는 행)이면 그 행에 토큰을 단다.
	MachineHint string
	// Proof 는 이 머신이 그 hint 행에서 받아 쥔 지금 기기 토큰이다(없으면 빈 글). 토큰이 달린 행은 그 토큰을 내민 머신에게만 이어
	// 준다(JudgeHintAdoption). 원장에 남기지 않는다 - 해시를 그 행의 token_hash 와 맞대 보기만 한다.
	Proof string
	// IP 는 요청자 키다(api 의 requesterKey - 클라이언트 주소, IPv6 는 /64). 승인 화면에 보이고, 요청자마다의 대기 상한
	// (devicePendingPerRequester)이 이 값으로 묶는다.
	IP string
	// Invite 는 초대 링크의 토큰 원값이다(fd login --invite). 있으면 그 초대가 살아 있어야 코드를 내고, 코드를 그 초대에 묶는다 - 가입
	// 화면이 이 코드를 「함께 승인할 기기」로 보인다. 원장에는 초대 id 만 남는다.
	Invite string
}

// DeviceCodeGrant 는 새로 낸 기기 코드다. DeviceCode 는 원값이고 여기 한 번뿐이다.
type DeviceCodeGrant struct {
	DeviceCode string
	UserCode   string
	ExpiresAt  time.Time
	Interval   time.Duration
	// HintDropped 는 machine_hint 를 걷었는가다. 걷었으면 교환이 새 기기 id 를 낸다. **원장 안의 사실이다 - 자격증명 이전 응답에 싣지
	// 않는다**(api 의 DeviceCodeResponse 에 이 칸이 없다): 걷은 까닭(철회됨 · 토큰 있음)이든 걷었다는 사실이든 무인증 호출자에게
	// 돌려주면 아무 기기 id 나 적어 그 행의 상태를 묻는 길이 된다. 까닭은 인증된 승인 화면(PreviewDeviceCode)이 본다.
	HintDropped bool
	// InviteBound 는 코드를 초대에 묶었는가다(가입 화면이 이 기기를 함께 승인할 수 있다).
	InviteBound bool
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

// CreateDeviceCode 는 기기 코드 하나를 낸다. 자격증명 없이 부르는 길이다(아직 토큰이 없는 기기가 부른다). 시각은 잠금을 얻은 뒤에
// 다시 읽는다(clock) - 잠금을 기다리는 사이 끝난 초대에 코드를 묶지 않고, 만료 · 치우기도 그 시각으로 잰다.
func (s *Store) CreateDeviceCode(ctx context.Context, req DeviceCodeRequest, clock Clock) (DeviceCodeGrant, error) {
	hint := strings.TrimSpace(req.MachineHint)
	if err := JudgeMachineHint(hint); err != nil {
		return DeviceCodeGrant{}, refused(RefuseDeviceBadInput, err.Error())
	}
	if !utf8.ValidString(req.Name) {
		return DeviceCodeGrant{}, refused(RefuseDeviceBadInput, "기기 이름이 UTF-8 이 아니다")
	}
	requester := clip(strings.TrimSpace(req.IP), 64)
	// 폴링 코드는 기기 토큰과 같은 세기의 난수이고 제 접두(auth.DeviceCode)를 쓴다 - 기기 토큰으로 오인되지 않고(헤더로 내밀면 pick 이
	// 거절한다) 로그 가림(auth.RedactTokens)에 걸린다.
	code, err := auth.NewToken(auth.DeviceCode)
	if err != nil {
		return DeviceCodeGrant{}, err
	}
	out := DeviceCodeGrant{DeviceCode: code, Interval: DeviceCodeInterval}
	// ★ 틀린 · 끝난 초대는 읽기로 먼저 거절한다(쓰기 잠금 0). 잠금 안에서 같은 술어를 잠금 뒤의 시각으로 다시 잰다.
	if req.Invite != "" {
		if _, err := liveInviteID(ctx, s.db, req.Invite, atStamp(clock())); err != nil {
			return DeviceCodeGrant{}, err
		}
	}
	err = s.Tx(ctx, func(t *Tx) error {
		now := atStamp(clock())
		out.ExpiresAt = now.Add(DeviceCodeTTL)
		var invite string
		if req.Invite != "" {
			var err error
			if invite, err = liveInviteID(t.ctx, t.tx, req.Invite, now); err != nil {
				return err
			}
			out.InviteBound = true
		}
		// 끝난 코드는 치운다: 만료됐고 토큰을 안 낸 행. 토큰을 낸 행은 그 기기가 어디서 왔는지의 기록이라 남긴다.
		if _, err := t.tx.ExecContext(t.ctx, `DELETE FROM device_code WHERE expires_at <= ? AND issued_machine IS NULL`, fmtTime(now)); err != nil {
			return fmt.Errorf("끝난 기기 코드 치우기 실패: %w", err)
		}
		if err := evictRequesterOverflow(t, requester); err != nil {
			return err
		}
		var pending int
		if err := t.tx.QueryRowContext(t.ctx, `SELECT count(*) FROM device_code WHERE approved_by IS NULL`).Scan(&pending); err != nil {
			return fmt.Errorf("살아 있는 기기 코드 재기 실패: %w", err)
		}
		if pending >= devicePendingMax {
			evicted, err := evictHeaviestRequester(t, requester)
			if err != nil {
				return err
			}
			if !evicted {
				return refused(RefuseDeviceCodeBusy, "대기 중인 기기 코드가 너무 많다 - 잠시 뒤 fd login 을 다시 해라")
			}
		}
		// ★ 이 hint 행을 이 요청이 이어 쓸 수 없으면(철회된 행 · 토큰이 달렸는데 그 토큰을 못 내밀었다) 힌트를 여기서 걷는다 - 승인
		// 화면이 「기존 기기 X 를 대체」라고 잘못 알리지 않게. 교환이 그 사실을 다시 잰다(그사이 행이 바뀔 수 있다).
		if hint != "" {
			f, _, err := readHintRow(t.ctx, t.tx, hint, req.Proof)
			if err != nil {
				return err
			}
			if hintOwnershipRefusal(f) != "" {
				out.HintDropped = true
				hint = ""
			}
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
			INSERT INTO device_code(code_hash, user_code, machine_hint, requested_name, requested_ip, requested_at, expires_at, invite_id)
			VALUES (?, ?, ?, ?, ?, ?, ?, ?)`,
			auth.Hash(code), out.UserCode, nullStr(hint), shownDeviceName(req.Name), requester,
			fmtTime(now), fmtTime(out.ExpiresAt), nullStr(invite))
		if err != nil {
			return fmt.Errorf("기기 코드 기록 실패: %w", err)
		}
		// ★ user_code 원문은 싣지 않는다 - 대기 중인 코드는 그 값을 친 계정이 승인하는 열쇠다(이벤트를 읽는 누구든 남의 기기를 자기
		// 계정으로 승인하게 된다). 승인 이벤트(device_code.approve)도 같다 - 되감긴 Tx 의 이벤트도 남아 그 코드가 아직 대기일 수 있다.
		t.LogEvent("device_code.create", "", "", map[string]any{"machine_hint": hint, "hint_dropped": out.HintDropped,
			"invite_id": invite})
		return nil
	})
	if err != nil {
		return DeviceCodeGrant{}, err
	}
	return out, nil
}

// evictRequesterOverflow 는 그 요청자의 대기 코드가 새 코드 하나를 더할 자리가 남게(devicePendingPerRequester - 1 개 이하) 그 요청자의
// 가장 오래된 대기 코드부터 지운다. 다른 요청자의 행은 술어(requested_ip = ?)가 안 건드린다.
func evictRequesterOverflow(t *Tx, requester string) error {
	var mine int
	if err := t.tx.QueryRowContext(t.ctx, `SELECT count(*) FROM device_code WHERE approved_by IS NULL AND requested_ip = ?`, requester).Scan(&mine); err != nil {
		return fmt.Errorf("요청자의 대기 기기 코드 재기 실패: %w", err)
	}
	over := mine - devicePendingPerRequester + 1
	if over <= 0 {
		return nil
	}
	if _, err := t.tx.ExecContext(t.ctx, `
		DELETE FROM device_code WHERE code_hash IN (
		  SELECT code_hash FROM device_code WHERE approved_by IS NULL AND requested_ip = ? ORDER BY requested_at, code_hash LIMIT ?)`,
		requester, over); err != nil {
		return fmt.Errorf("요청자의 오래된 대기 기기 코드 밀어내기 실패: %w", err)
	}
	return nil
}

// evictHeaviestRequester 는 전역 상한에서 대기 코드를 가장 많이 쥔 요청자(같으면 가장 오래된 코드를 쥔 쪽)의 가장 오래된 대기 코드 하나를
// 지운다 - 그 요청자의 몫이 이 요청자의 몫보다 둘 이상 많을 때만이다(한도를 넘은 쪽만 밀린다). 지웠으면 true 다.
func evictHeaviestRequester(t *Tx, requester string) (bool, error) {
	var mine int
	if err := t.tx.QueryRowContext(t.ctx, `SELECT count(*) FROM device_code WHERE approved_by IS NULL AND requested_ip = ?`, requester).Scan(&mine); err != nil {
		return false, fmt.Errorf("요청자의 대기 기기 코드 재기 실패: %w", err)
	}
	var heavy string
	var n int
	err := t.tx.QueryRowContext(t.ctx, `
		SELECT requested_ip, count(*) FROM device_code WHERE approved_by IS NULL
		GROUP BY requested_ip ORDER BY count(*) DESC, min(requested_at), requested_ip LIMIT 1`).Scan(&heavy, &n)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("가장 많이 쥔 요청자 재기 실패: %w", err)
	}
	if n < mine+2 {
		return false, nil
	}
	if _, err := t.tx.ExecContext(t.ctx, `
		DELETE FROM device_code WHERE code_hash IN (
		  SELECT code_hash FROM device_code WHERE approved_by IS NULL AND requested_ip = ? ORDER BY requested_at, code_hash LIMIT 1)`,
		heavy); err != nil {
		return false, fmt.Errorf("가장 많이 쥔 요청자의 대기 기기 코드 밀어내기 실패: %w", err)
	}
	return true, nil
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
	// Target 은 이 계정이 승인하면 토큰이 달릴 기기다 - 승인하는 사람이 「어느 기기를 내 기기로 들이는가」를 보고 고른다.
	Target DeviceTarget
}

// DeviceTarget 은 승인이 토큰을 달 기기 행의 판정이다(JudgeHintAdoption 의 결과를 화면 말로).
type DeviceTarget struct {
	// MachineID 는 그 기기 행의 id 다. 비면 서버가 새 id 를 짓는다(교환 때 정한다).
	MachineID string
	// Replaces 는 그 행에 이미 살아 있는 기기 토큰이 있어서 승인하면 그 토큰이 갈린다는 뜻이다(「기존 기기 X 대체」).
	Replaces bool
	// Reason 은 그렇게 판정한 까닭이다.
	Reason string
}

// ApproveDeviceCode 는 사람이 친 user_code 의 기기 코드를 그 주체의 계정으로 승인한다. 한 번만 선다(`approved_by IS NULL`). by 는
// 승인하는 사람(화면 세션의 주체)이다 - 쓰기 Tx 안에서 그 세션 · 계정을 다시 읽어 판정한다(RequireActor). 승인한 행의 요청 사실과
// 토큰이 달릴 기기(Target)를 돌려준다.
//
// ★ 없는 코드 · 만료 · 이미 승인은 **읽기로 먼저** 거절한다(쓰기 잠금 0) - 코드를 추측하는 요청이 전역 쓰기 잠금을 줄 세우지 못하게.
// 잠금 안에서는 같은 판정을 clock 의 그때 시각으로 다시 잰다(잠금을 기다리는 동안 만료된 코드는 승인하지 않는다).
func (s *Store) ApproveDeviceCode(ctx context.Context, userCode string, by Actor, clock Clock) (DeviceRequest, error) {
	uc := NormalizeUserCode(userCode)
	if _, err := judgeDeviceRow(ctx, s.db, uc, by.By(), atStamp(clock()), ""); err != nil {
		return DeviceRequest{}, err
	}
	var out DeviceRequest
	err := s.Tx(ctx, func(t *Tx) error {
		now := atStamp(clock())
		who, err := t.RequireActor(by, now)
		if err != nil {
			return err
		}
		out, err = approveDeviceInTx(t, uc, who.AccountID, now, "")
		if err != nil {
			return err
		}
		// ★ 사람 코드(user_code)는 이벤트에 싣지 않는다. 이벤트는 되감긴 Tx 의 것도 남고(flushDeferred) 모든 계정이 /events 로 읽는다 -
		//   커밋이 실패해 아직 대기 중인 코드를 남이 그 이벤트에서 보고 자기 계정으로 승인하지 못하게.
		t.LogEvent("device_code.approve", "", "", map[string]any{
			"account_id": who.AccountID, "target_machine": out.Target.MachineID, "replaces": out.Target.Replaces,
			"via": "device",
		})
		return nil
	})
	if err != nil {
		return DeviceRequest{}, err
	}
	return out, nil
}

// PreviewDeviceCode 는 승인 화면이 승인 **전에** 보이는 같은 사실이다 - 아무것도 안 쓰고 쓰기 잠금도 안 잡는다. 판정은
// ApproveDeviceCode 와 같은 함수(judgeDeviceRow)다.
func (s *Store) PreviewDeviceCode(ctx context.Context, userCode, accountID string, now time.Time) (DeviceRequest, error) {
	return judgeDeviceRow(ctx, s.db, NormalizeUserCode(userCode), accountID, atStamp(now), "")
}

// approveDeviceInTx 는 잠금 안에서 그 행을 다시 판정하고 한 번 술어로 승인한다. 초대 가입(inviteID)과 기기 승인 화면이 같이 쓴다.
func approveDeviceInTx(t *Tx, uc, accountID string, now time.Time, inviteID string) (DeviceRequest, error) {
	out, err := judgeDeviceRow(t.ctx, t.tx, uc, accountID, now, inviteID)
	if err != nil {
		return DeviceRequest{}, err
	}
	if err := approveDeviceCodeRow(t, uc, accountID, now); err != nil {
		return DeviceRequest{}, err
	}
	out.Approved = true
	return out, nil
}

// judgeDeviceRow 는 user_code 한 행을 읽어 승인할 수 있는가와 토큰이 달릴 기기(Target)를 판정한다. 읽기만 한다 - q 가 원장(읽기
// 먼저)이든 쓰기 Tx(잠금 안 재확인)든 같은 판정이다. inviteID 가 있으면 그 초대에 묶인 행만 본다(가입 화면이 고른 기기).
func judgeDeviceRow(ctx context.Context, q Reader, uc, accountID string, now time.Time, inviteID string) (DeviceRequest, error) {
	var out DeviceRequest
	approver, err := readApprover(ctx, q, accountID)
	if err != nil {
		return out, err
	}
	if approver.disabled {
		return out, refused(RefuseAccountDisabled, "꺼진 계정은 기기를 승인할 수 없다")
	}
	var reqAt, exp string
	var approvedBy, hint, invite sql.NullString
	err = q.QueryRowContext(ctx, `
		SELECT requested_name, requested_ip, requested_at, expires_at, approved_by, machine_hint, invite_id
		FROM device_code WHERE user_code = ?`, uc).Scan(&out.Name, &out.IP, &reqAt, &exp, &approvedBy, &hint, &invite)
	if errors.Is(err, sql.ErrNoRows) || err == nil && inviteID != "" && invite.String != inviteID {
		return out, refused(RefuseDeviceCodeUnknown, "그 코드의 기기 요청이 없다 - 터미널에 뜬 코드를 그대로 쳐라")
	}
	if err != nil {
		return out, fmt.Errorf("기기 코드 조회 실패: %w", err)
	}
	if out.RequestedAt, err = parseTime(reqAt); err != nil {
		return out, err
	}
	if out.ExpiresAt, err = parseTime(exp); err != nil {
		return out, err
	}
	if !now.Before(out.ExpiresAt) {
		return out, refused(RefuseDeviceCodeExpired, "그 기기 요청은 만료됐다 - 기기에서 fd login 을 다시 해라")
	}
	if approvedBy.Valid {
		return out, refused(RefuseDeviceCodeApproved, "그 기기 요청은 이미 승인됐다")
	}
	// 남은 hint 는 코드를 낼 때 소유 증명을 통과한(또는 토큰 없는 행이던) 것이다 - 그 사실을 참으로 두고 지금 행으로 판정한다.
	// 교환이 그 기기의 토큰으로 다시 잰다.
	f, _, err := readHintRow(ctx, q, hint.String, "")
	if err != nil {
		return out, err
	}
	f.ProofMatches = true
	f.Approver, f.ApproverPrivileged, f.Owner = accountID, approver.privileged, approver.owner
	v := JudgeHintAdoption(f)
	out.Target = DeviceTarget{Replaces: v.Replaces, Reason: v.Reason}
	if v.Use {
		out.Target.MachineID = hint.String
	}
	out.UserCode = uc
	return out, nil
}

// approveDeviceCodeRow 는 승인의 한 번 술어다(`approved_by IS NULL`). 앞의 조회가 이미 승인을 걸렀어도 이 술어가 따로 선다 - 바꾼 행 수가
// 1 이 아니면 거절한다(TestDeviceCodePredicatesStandAlone 이 앞 검사 없이 이것만 잰다).
func approveDeviceCodeRow(t *Tx, uc, accountID string, now time.Time) error {
	res, err := t.tx.ExecContext(t.ctx, `
		UPDATE device_code SET approved_by = ?, approved_at = ?
		WHERE user_code = ? AND approved_by IS NULL`, accountID, fmtTime(now), uc)
	if err != nil {
		return fmt.Errorf("기기 승인 기록 실패: %w", err)
	}
	if n, err := res.RowsAffected(); err != nil || n != 1 {
		return refused(RefuseDeviceCodeApproved, "그 기기 요청은 이미 승인됐다")
	}
	return nil
}

// issueDeviceCodeRow 는 교환의 한 번 술어다(`issued_machine IS NULL`). approveDeviceCodeRow 와 같은 까닭으로 따로 선다.
func issueDeviceCodeRow(t *Tx, codeHash, machineID string) error {
	res, err := t.tx.ExecContext(t.ctx, `
		UPDATE device_code SET issued_machine = ? WHERE code_hash = ? AND approved_by IS NOT NULL AND issued_machine IS NULL`,
		machineID, codeHash)
	if err != nil {
		return fmt.Errorf("기기 코드 교환 기록 실패: %w", err)
	}
	if n, err := res.RowsAffected(); err != nil || n != 1 {
		return refused(RefuseDeviceCodeIssued, "그 기기 코드는 이미 토큰으로 바뀌었다(한 번만 쓴다) - fd login 을 다시 해라")
	}
	return nil
}

// attachDeviceToken 은 있는 기기 행에 새 토큰을 단다. 철회된 행은 바꾸지 않는다(`revoked_at IS NULL`) - 판정이 그 행을 이 길로 안
// 보내도 이 술어가 따로 선다(TestDeviceCodePredicatesStandAlone 이 앞 판정 없이 이것만 잰다). 철회 표지는 건드리지 않는다.
func attachDeviceToken(t *Tx, machineID, account, name, token, origin, stamp string) error {
	// 덮어쓸 옛 지문을 같은 Tx(전역 쓰기 잠금 안)에서 읽는다 - 커밋 뒤 그 지문의 스트림만 끊는다(EndDeviceToken). 행이 없거나 철회됐으면
	// 아래 UPDATE 가 0 행이라 되감기고, 토큰이 없던 행은 끊을 것이 없다.
	if _, err := lockCredRow(t, credMachine, machineID); err != nil {
		return err
	}
	var old sql.NullString
	if err := t.tx.QueryRowContext(t.ctx, `SELECT token_hash FROM machine WHERE id = ? AND revoked_at IS NULL`, machineID).Scan(&old); err != nil &&
		!errors.Is(err, sql.ErrNoRows) {
		return fmt.Errorf("옛 기기 토큰 조회 실패: %w", err)
	}
	res, err := t.tx.ExecContext(t.ctx, `
		UPDATE machine SET account_id = ?, name = ?, token_hash = ?, token_prefix = ?, token_origin = ?, issued_at = ?, last_seen = ?
		WHERE id = ? AND revoked_at IS NULL`, account, name, auth.Hash(token), auth.Prefix(token), nullStr(origin), stamp, stamp, machineID)
	if err != nil {
		return fmt.Errorf("기기 토큰 기록 실패: %w", err)
	}
	if n, err := res.RowsAffected(); err != nil || n != 1 {
		return refused(RefuseDeviceRevoked, "그 기기 행이 그사이 철회됐다 - fd login 을 다시 해라")
	}
	if old.String != "" {
		t.EndCredential(CredentialEnd{Kind: EndDeviceToken, ID: machineID, Token: old.String, Reason: EndReplaced})
	}
	return nil
}

// approverFact 는 승인한(하려는) 계정의 사실이다.
type approverFact struct {
	disabled   bool
	privileged bool   // 소유자이거나 관리자다
	owner      string // 이 원장의 소유자 계정(store.OwnerAccount)
	login      string
}

func readApprover(ctx context.Context, q Reader, accountID string) (approverFact, error) {
	var f approverFact
	var role string
	var disabled sql.NullString
	err := q.QueryRowContext(ctx, `SELECT login, role, disabled_at FROM account WHERE id = ?`, accountID).Scan(&f.login, &role, &disabled)
	if errors.Is(err, sql.ErrNoRows) {
		return f, notFound(NFAccount, "", accountID)
	}
	if err != nil {
		return f, fmt.Errorf("계정 조회 실패: %w", err)
	}
	if f.owner, err = ownerAccount(ctx, q); err != nil {
		return f, err
	}
	f.disabled = disabled.Valid
	f.privileged = role == auth.RoleAdmin || f.owner != "" && accountID == f.owner
	return f, nil
}

// readHintRow 는 hint 행의 사실을 읽는다(행이 없으면 RowExists 거짓). proof 는 그 머신이 내민 지금 기기 토큰이다 - 해시만 맞대 본다.
// 돌려주는 HintFacts 의 승인자 칸은 비어 있다(부르는 쪽이 채운다). rowName 은 그 행의 이름이다.
func readHintRow(ctx context.Context, q Reader, hint, proof string) (f HintFacts, rowName string, err error) {
	f.Hint = hint
	if hint == "" {
		return f, "", nil
	}
	var acc, nm, tokenHash, revoked sql.NullString
	err = q.QueryRowContext(ctx, `SELECT account_id, name, token_hash, revoked_at FROM machine WHERE id = ?`, hint).
		Scan(&acc, &nm, &tokenHash, &revoked)
	if errors.Is(err, sql.ErrNoRows) {
		return f, "", nil
	}
	if err != nil {
		return f, "", fmt.Errorf("옛 기기 행 조회 실패: %w", err)
	}
	f.RowExists, f.RowAccount = true, acc.String
	f.RowHasToken = tokenHash.Valid && tokenHash.String != ""
	f.RowRevoked = revoked.Valid && revoked.String != ""
	f.ProofMatches = f.RowHasToken && proof != "" && auth.Hash(proof) == tokenHash.String
	return f, nm.String, nil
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
	// HintReason 은 그 판정의 까닭이다(CLI 가 그대로 보인다).
	HintReason string
}

// HintFacts 는 machine_hint 판정의 입력이다 - 그 행의 사실, 그 머신이 내민 소유 증명, 승인한 계정.
type HintFacts struct {
	Hint         string
	RowExists    bool
	RowAccount   string // 그 행의 계정(주인 없는 행이면 빈 글)
	RowHasToken  bool   // 그 행에 기기 토큰이 달려 있다
	RowRevoked   bool   // 그 행의 토큰이 철회됐다
	ProofMatches bool   // 그 머신이 내민 토큰이 그 행의 지금 토큰이다

	Approver           string // 승인한 계정
	ApproverPrivileged bool   // 승인한 계정이 소유자 · 관리자다
	Owner              string // 이 원장의 소유자 계정
}

// HintVerdict 는 machine_hint 를 그 기기 행으로 쓸지의 판정이다.
type HintVerdict struct {
	Use      bool // 힌트를 기기 행 id 로 쓴다
	Exists   bool // 그 id 의 행이 이미 있다(토큰을 그 행에 단다)
	Replaces bool // 그 행의 살아 있는 토큰을 간다
	Reason   string
}

// JudgeHintAdoption 은 승인한 계정의 기기 토큰을 그 머신의 machine-id(hint) 행에 달아도 되는가다. 순수 함수다.
//
// hint 는 요청이 **스스로 적은** 값이다 - 아무 기기 id 나 적을 수 있다. 그래서 행을 이어 쓰는 길마다 그 행의 주인임을 따로 잰다.
//
//   - 행이 없다: 소유자 · 관리자가 승인했을 때만 그 id 로 만든다. 아니면 서버가 id 를 짓는다 - 남의 머신이 나중에 쓸 machine-id 를
//     미리 차지해 두는 길(선점)을 막는다.
//   - 철회된 행: 새 id 를 낸다. 철회를 푸는 일은 사람이 명시로만 한다 - 다시 로그인이 그 행의 철회를 지우지 않는다.
//   - 토큰이 달린 행: 그 머신이 **그 행의 지금 토큰을 내밀었을 때만**(ProofMatches) 이어 쓴다. 아니면 새 id - 남의 기기 id 를 적어
//     그 기기의 토큰을 갈아 빼앗는 길을 막는다.
//   - 그 계정의 행: 그 행에 토큰을 단다(다시 로그인).
//   - 주인 없는 행(전환 단계의 공용 토큰 · 무인증이 연 세션의 기기, 토큰 없음): **소유자 계정만** 이어받는다. 그 세션들은 FD_TOKEN
//     하나로 붙던 지금 배포 - 소유자의 배포 - 가 연 것이다.
//   - 다른 계정의 행: 새 id 를 낸다(설계 「로그인 · 가입」의 옛 기기 문단).
func JudgeHintAdoption(f HintFacts) HintVerdict {
	switch {
	case f.Hint == "":
		return HintVerdict{Reason: "machine-id 힌트가 없다(또는 코드를 낼 때 걷었다) - 새 기기 id 를 낸다"}
	case !f.RowExists && f.ApproverPrivileged:
		return HintVerdict{Use: true, Reason: "그 machine-id 의 기기 행이 없다 - 소유자 · 관리자 승인이라 그 id 로 새 기기를 만든다"}
	case !f.RowExists:
		return HintVerdict{Reason: "그 machine-id 의 기기 행이 없다 - 소유자 · 관리자 승인이 아니면 그 id 를 쓰지 않고 새 기기 id 를 낸다"}
	case hintOwnershipRefusal(f) != "":
		return HintVerdict{Reason: hintOwnershipRefusal(f)}
	case f.Approver != "" && f.RowAccount == f.Approver:
		return HintVerdict{Use: true, Exists: true, Replaces: f.RowHasToken, Reason: "그 machine-id 는 이 계정의 기기다 - 그 행에 토큰을 단다"}
	case f.RowAccount == "" && f.Owner != "" && f.Approver == f.Owner:
		return HintVerdict{Use: true, Exists: true, Replaces: f.RowHasToken, Reason: "주인 없는 옛 기기 행을 소유자 계정이 이어받는다"}
	case f.RowAccount == "":
		return HintVerdict{Reason: "주인 없는 옛 기기 행은 소유자 계정만 이어받는다 - 새 기기 id 를 낸다"}
	}
	return HintVerdict{Reason: "그 machine-id 는 다른 계정의 기기다 - 새 기기 id 를 낸다"}
}

// hintOwnershipRefusal 은 hint 행을 **누가 승인하든** 이어 쓸 수 없는 사유다(비면 없다). 순수 함수다. 코드 내기(힌트를 걷는다)와
// JudgeHintAdoption(교환 · 승인 화면)이 같은 이 함수를 본다.
func hintOwnershipRefusal(f HintFacts) string {
	switch {
	case !f.RowExists:
		return ""
	case f.RowRevoked:
		return "그 machine-id 의 기기는 철회됐다 - 철회를 다시 로그인으로 풀지 않는다, 새 기기 id 를 낸다"
	case f.RowHasToken && !f.ProofMatches:
		return "그 machine-id 의 기기에 토큰이 달려 있는데 그 토큰을 내밀지 않았다 - 새 기기 id 를 낸다"
	}
	return ""
}

// ExchangeDeviceCode 는 승인된 기기 코드를 한 번 기기 토큰으로 바꾼다(`issued_machine IS NULL`). 승인 전이면
// RefuseDeviceCodePending 이다 - CLI 가 간격을 두고 다시 묻는다.
//
// origin 은 CLI 가 이 서버를 부른 주소의 체계 · 호스트 · 포트다. 기기 행의 token_origin(표시용)에 남는다 - 판정의 입력이 아니다.
// proof 는 그 머신이 hint 행에서 받아 쥔 지금 기기 토큰이다(JudgeHintAdoption 의 소유 증명). 판정은 **이 Tx 의 행**으로 다시 한다 -
// 코드를 낸 뒤 · 승인한 뒤 행이 바뀌었을 수 있다.
//
// ★ 없음 · 이미 바꿈 · 만료 · 승인 전은 **읽기로 먼저** 거절한다(쓰기 잠금 0) - CLI 의 대기 폴링과 코드를 추측하는 요청이 전역 쓰기
// 잠금을 줄 세우지 못하게. 잠금 안에서는 같은 판정(judgeExchangeRow)을 clock 의 그때 시각으로 다시 잰다 - 잠금을 기다리는 사이
// 만료된 코드는 토큰으로 안 바뀐다.
func (s *Store) ExchangeDeviceCode(ctx context.Context, deviceCode, origin, proof string, clock Clock) (DeviceLogin, error) {
	if !strings.HasPrefix(deviceCode, string(auth.DeviceCode)) || len(deviceCode) > 128 {
		return DeviceLogin{}, refused(RefuseDeviceCodeUnknown, "기기 코드가 아니다 - fd login 을 다시 해라")
	}
	origin = clip(strings.TrimSpace(origin), 200)
	h := auth.Hash(deviceCode)
	if _, err := judgeExchangeRow(ctx, s.db, h, atStamp(clock())); err != nil {
		return DeviceLogin{}, err
	}
	var out DeviceLogin
	err := s.Tx(ctx, func(t *Tx) error {
		now := atStamp(clock())
		row, err := judgeExchangeRow(t.ctx, t.tx, h, now)
		if err != nil {
			return err
		}
		hint, name := row.hint, row.name
		account := row.approvedBy
		approver, err := readApprover(t.ctx, t.tx, account)
		if err != nil {
			return fmt.Errorf("승인한 계정 조회 실패: %w", err)
		}
		if approver.disabled {
			return refused(RefuseAccountDisabled, "승인한 계정이 꺼져 있다 - 관리자에게 물어라")
		}
		f, rowName, err := readHintRow(t.ctx, t.tx, hint.String, proof)
		if err != nil {
			return err
		}
		f.Approver, f.ApproverPrivileged, f.Owner = account, approver.privileged, approver.owner
		v := JudgeHintAdoption(f)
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
			// ★ 토큰 칸을 새 토큰으로 간다. 철회 표지는 **건드리지 않는다** - 판정이 철회된 행을 이 길로 보내지 않고, 술어
			// `revoked_at IS NULL` 이 그 사실에 기대지 않고 따로 선다(그사이 철회됐으면 바꾼 행이 0 이라 되감는다).
			// 이름(hostname · name)은 그대로다 - 화면이 고친 이름을 다시 로그인이 덮지 않는다(이름이 없던 옛 행만 채운다).
			if rowName == "" {
				rowName = shownDeviceName(name)
			}
			if err := attachDeviceToken(t, machineID, account, rowName, token, origin, stamp); err != nil {
				return err
			}
		} else if _, err := t.tx.ExecContext(t.ctx, `
				INSERT INTO machine(id, hostname, first_seen, last_seen, account_id, name, token_hash, token_prefix, token_origin, issued_at)
				VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
			machineID, shownDeviceName(name), stamp, stamp, account, shownDeviceName(name), auth.Hash(token), auth.Prefix(token),
			nullStr(origin), stamp); err != nil {
			return fmt.Errorf("기기 토큰 기록 실패: %w", err)
		}
		if err := issueDeviceCodeRow(t, h, machineID); err != nil {
			return err
		}
		var machineName string
		if err := t.tx.QueryRowContext(t.ctx, `SELECT coalesce(name, hostname) FROM machine WHERE id = ?`, machineID).Scan(&machineName); err != nil {
			return fmt.Errorf("기기 이름 조회 실패: %w", err)
		}
		out = DeviceLogin{Token: token, MachineID: machineID, AccountID: account, Login: approver.login, Name: machineName,
			HintUsed: v.Use, HintReason: v.Reason}
		t.LogEvent("machine.login", "", "", map[string]any{
			"machine_id": machineID, "account_id": account, "hint_used": v.Use, "hint_reason": v.Reason, "replaced": v.Replaces,
		})
		return nil
	})
	if err != nil {
		return DeviceLogin{}, err
	}
	return out, nil
}

// exchangeRow 는 토큰으로 바꿀 수 있는 기기 코드 행이다(judgeExchangeRow).
type exchangeRow struct {
	hint       sql.NullString
	name       string
	approvedBy string
}

// judgeExchangeRow 는 그 폴링 코드가 지금 토큰으로 바뀔 수 있는가다 - 읽기 먼저 거절(s.db)과 잠금 안 재판정(t.tx)이 같은 이 함수를
// 쓴다. 없음 · 이미 바꿈 · 만료 · 승인 전은 거절이다.
func judgeExchangeRow(ctx context.Context, q Reader, h string, now time.Time) (exchangeRow, error) {
	var r exchangeRow
	var approvedBy, issued sql.NullString
	var exp string
	err := q.QueryRowContext(ctx, `
		SELECT machine_hint, requested_name, expires_at, approved_by, issued_machine FROM device_code WHERE code_hash = ?`, h).
		Scan(&r.hint, &r.name, &exp, &approvedBy, &issued)
	if errors.Is(err, sql.ErrNoRows) {
		return r, refused(RefuseDeviceCodeUnknown, "그 기기 코드를 서버가 모른다(만료돼 치워졌거나 밀려났거나, 승인한 계정의 암호 재설정으로 지워졌거나, 다른 서버의 것) - fd login 을 다시 해라")
	}
	if err != nil {
		return r, fmt.Errorf("기기 코드 조회 실패: %w", err)
	}
	if issued.Valid {
		return r, refused(RefuseDeviceCodeIssued, "그 기기 코드는 이미 토큰으로 바뀌었다(한 번만 쓴다) - fd login 을 다시 해라")
	}
	expires, err := parseTime(exp)
	if err != nil {
		return r, err
	}
	if !now.Before(expires) {
		return r, refused(RefuseDeviceCodeExpired, "기기 코드가 만료됐다 - fd login 을 다시 해라")
	}
	if !approvedBy.Valid {
		return r, refused(RefuseDeviceCodePending, "아직 승인되지 않았다")
	}
	r.approvedBy = approvedBy.String
	return r, nil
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
