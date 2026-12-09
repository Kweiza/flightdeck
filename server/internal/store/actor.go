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

// 쓰기 주체를 쓰기 트랜잭션 안에서 다시 재는 자리(설계 「계정 · 토큰 · 행위자」).
//
// ★ 게이트가 실은 주체는 요청이 들어올 때의 것이다. 관리자 쓰기(초대 · 재설정 링크 · 역할 · 끄기 · 기기 철회 · 프로젝트 보관/지우기)는
// 그 뒤 전역 쓰기 잠금을 기다리고, 그사이 강등 · 끄기 · 로그아웃 · 재설정이 먼저 커밋될 수 있다. 그래서 그 쓰기들은 Tx 안에서 주체의
// 계정 · 세션 · 기기 행을 다시 읽어(ActorNow) 지금 주체로 판정(Actor.Permit)한 뒤에만 쓴다. 판정 규칙은 auth 의 순수 함수
// (JudgeActorNow · JudgeAccountScreen)이고, 여기는 읽기만 한다.

// Clock 은 잠금을 쥔 뒤에 시각을 읽는 시계다. 소비(로그인 코드 · 초대 · 재설정)는 잠금을 기다리는 동안 만료될 수 있어, 만료를 요청
// 시각이 아니라 잠금 안의 시각으로 잰다.
type Clock func() time.Time

// At 은 늘 같은 시각을 내는 시계다(시험 · 서버 안 명령).
func At(t time.Time) Clock { return func() time.Time { return t } }

// Actor 는 쓰기를 하는 주체와 그 쓰기를 해도 되는지의 판정이다. Permit 은 Tx 안에서 다시 읽은 **지금** 주체를 받는다 - nil 이면 늘
// 된다(서버 안 명령 · 시험의 직접 호출).
type Actor struct {
	Principal auth.Principal
	Permit    func(now auth.Principal) error
}

// By 는 원장에 남길 행위자 계정 id 다(계정이 없는 주체는 빈 글).
func (a Actor) By() string { return a.Principal.AccountID }

// ActorNow 는 주체의 지금 사실을 읽어 지금 주체로 갈음한다(auth.JudgeActorNow). 자격증명이 사라졌으면 auth.ErrActorGone 이다.
// now 는 잠금을 쥔 뒤의 시각이다(만료를 그때 잰다).
func (t *Tx) ActorNow(p auth.Principal, now time.Time) (auth.Principal, error) {
	f, err := readActorFact(t.ctx, t.tx, p)
	if err != nil {
		return auth.Principal{}, err
	}
	return auth.JudgeActorNow(p, f, now)
}

// RequireActor 는 지금 주체를 재고 그 주체로 Permit 을 부른다. 통과한 지금 주체를 돌려준다 - 원장에 남길 행위자는 이것에서 읽는다.
func (t *Tx) RequireActor(a Actor, at time.Time) (auth.Principal, error) {
	now, err := t.ActorNow(a.Principal, at)
	if err != nil {
		return auth.Principal{}, err
	}
	if a.Permit != nil {
		if err := a.Permit(now); err != nil {
			return auth.Principal{}, err
		}
	}
	return now, nil
}

// readActorFact 는 주체가 가리키는 계정 · 세션 · 기기 행을 읽는다. 계정이 없는 주체는 읽을 것이 없다.
func readActorFact(ctx context.Context, q Reader, p auth.Principal) (auth.ActorFact, error) {
	var f auth.ActorFact
	if p.AccountID == "" {
		return f, nil
	}
	var disabled sql.NullString
	err := q.QueryRowContext(ctx, `SELECT role, disabled_at FROM account WHERE id = ?`, p.AccountID).Scan(&f.Role, &disabled)
	switch {
	case errors.Is(err, sql.ErrNoRows):
		return f, nil
	case err != nil:
		return f, fmt.Errorf("쓰기 주체의 계정 조회 실패: %w", err)
	}
	f.AccountFound, f.Disabled = true, disabled.Valid
	if p.WebSession != "" {
		var exp string
		err := q.QueryRowContext(ctx, `SELECT expires_at FROM web_session WHERE id_hash = ? AND account_id = ?`,
			p.WebSession, p.AccountID).Scan(&exp)
		switch {
		case errors.Is(err, sql.ErrNoRows):
		case err != nil:
			return f, fmt.Errorf("쓰기 주체의 세션 조회 실패: %w", err)
		default:
			if f.SessionExpires, err = parseTime(exp); err != nil {
				return f, err
			}
			f.SessionFound = true
		}
	}
	if p.MachineID != "" {
		// ★ 게이트가 지은 기기 주체는 토큰 지문을 든다 - 그 기기의 **지금** 토큰이 이 요청의 토큰일 때만 산다(그사이 fd login 이
		//   같은 행의 토큰을 갈았으면 옛 토큰의 쓰기는 안 선다). 지문이 없는 주체(서버 안 명령 · 시험이 지은 것)는 행이 살아 있는가만 본다.
		q1 := `SELECT count(*) FROM machine WHERE id = ? AND account_id = ? AND revoked_at IS NULL AND token_hash IS NOT NULL`
		args := []any{p.MachineID, p.AccountID}
		if p.DeviceToken != "" {
			q1 += ` AND token_hash = ?`
			args = append(args, p.DeviceToken)
		}
		var n int
		if err := q.QueryRowContext(ctx, q1, args...).Scan(&n); err != nil {
			return f, fmt.Errorf("쓰기 주체의 기기 조회 실패: %w", err)
		}
		f.MachineLive = n == 1
	}
	return f, nil
}

// AccountActor 는 계정 하나를 주체로 하는 Actor 다(세션 · 기기를 거치지 않은 계정 주체 - 서버 안 명령 · 시험). 쓰기 Tx 안에서 그 계정이
// 없거나 꺼졌으면 auth.ErrActorGone 이다.
func AccountActor(accountID string) Actor {
	return Actor{Principal: auth.Principal{AccountID: accountID}}
}

// ActorPayload 는 이벤트 payload 에 행위자를 싣는다. 순수 함수다. 원장 이벤트(서비스 · 저장 계층의 쓰기 - 부모 쓰기는 저장 계층이 그
// 트랜잭션에서 다시 잰 주체로 싣는다)와 SSE 알림(api 의 publish)이 이 한 함수를 쓴다. actor 는 언제나 주체이고, 자기 신고는 비지
// 않았을 때만 claimed_actor 로 따로 싣는다 - 한 칸에 섞으면 감사 기록이 아무나 적은 이름을 계정 행위처럼 말한다.
func ActorPayload(p auth.Principal, claimed string, payload map[string]any) map[string]any {
	payload["actor"] = clip(p.Label(), 120)
	if strings.TrimSpace(claimed) != "" {
		payload["claimed_actor"] = clip(claimed, 120)
	}
	return payload
}

// credRow 는 자격 행의 표다 - 계정(켜짐 · 꺼짐)과 기기(토큰 · 철회).
type credRow string

const (
	credAccount credRow = "account"
	credMachine credRow = "machine"
)

// lockCredRow 는 자격을 바꾸는 업무 쓰기(토큰 교체 · 철회 · 계정 끄기/켜기)가 그 행을 바꾸기 **전에**, 판정할 값을 읽기 전에 부르는 한
// 자리다: 그 자격 행 하나를 FOR UPDATE 로 잡는다. 관측 트랜잭션(ObsTx.actorNow)은 같은 행을 FOR KEY SHARE 로 잡은 뒤 주체를 다시 재므로,
// 둘은 그 행에서 한 줄로 선다 - 변경이 먼저면 관측은 바뀐 자격을 보고(401 · 쓰기 0 · 발급 0), 관측이 먼저면 변경이 그 커밋을 기다린다.
// FOR KEY SHARE 와 부딪히는 세기는 FOR UPDATE 뿐이라 beat 의 last_seen 갱신(FOR NO KEY UPDATE)은 관측을 안 막는다. 잠금 순서와 교착이 없는
// 근거는 설계 「자격 잠금」이다 - 업무 쓰기는 이 세기로 자격 행을 **하나만** 잡는다. 행이 없으면 아무것도 안 잡고 nil 이다(뒤 조회가 없음을
// 낸다).
//
// 잡은 행을 credLock 으로 돌려준다 - 잠금 없이 자격 칸을 바꾸는 도우미(revokeMachineRow)가 그것을 받아 자기가 바꿀 행이 그 잠금 아래인지
// 잰다(credLock.covers).
func lockCredRow(t *Tx, tbl credRow, id string) (credLock, error) {
	var got string
	err := t.tx.QueryRowContext(t.ctx, `SELECT id FROM `+string(tbl)+` WHERE id = ? FOR UPDATE`, id).Scan(&got)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return credLock{}, fmt.Errorf("자격 행 잠금(%s) 실패: %w", tbl, err)
	}
	return credLock{tbl: tbl, id: id}, nil
}

// credLock 은 lockCredRow 가 이 Tx 에서 잡은 자격 행 하나다(표 · id). 만드는 자리는 lockCredRow 하나다 - 다른 자리에서 값을 지어 넘기면
// 잡지 않은 행을 잡았다고 내미는 것이라 소스 감사(TestCredentialWritesTakeTheCredRowLockFirst)가 거절한다. 영값은 아무 행도 덮지 않는다.
type credLock struct {
	tbl credRow
	id  string
}

// covers 는 이 잠금이 표 tbl 의 행 id 를 잡은 것인가다. 순수 함수다.
func (l credLock) covers(tbl credRow, id string) bool {
	return l.id != "" && l.tbl == tbl && l.id == id
}
