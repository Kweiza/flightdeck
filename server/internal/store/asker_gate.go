package store

import (
	"database/sql"
	"errors"
	"fmt"
	"time"

	"github.com/kweiza/flightdeck/internal/auth"
	"github.com/kweiza/flightdeck/internal/judge"
	"github.com/kweiza/flightdeck/internal/model"
)

// 물은 차례 관문의 재료 - 대화 관측 보존(증분 036 의 conversation_seen)을 쓰는 두 자리와, 관문 판정(judge.AskerGateStep)이 부르는 재료
// 읽기다. 판정은 judge 하나이고 여기는 IO 만 한다(DESIGN 「처리 자격 관문」).

// seenCol 은 conversation_seen 의 관측 칸 하나다.
type seenCol int

const (
	seenSignal seenCol = iota // signal_at - prompt · tool · mcp 신호
	seenDevice                // device_at - 기기 관측 오름
)

// seenUpsert 는 칸마다의 쓰기다: 없으면 행을 만들고, 있으면 더 늦은 시각일 때만 덮는다(뒤로 되돌리지 않는다 - Beat 와 같은 규율).
// 시각 글은 고정 폭(model.StampLayout - CHECK 가 맨다)이라 글 비교가 시각 비교다.
var seenUpsert = map[seenCol]string{
	seenSignal: `INSERT INTO conversation_seen(machine_id, cc_session_id, signal_at) VALUES (?, ?, ?)
		ON CONFLICT (machine_id, cc_session_id) DO UPDATE SET signal_at = excluded.signal_at
		WHERE conversation_seen.signal_at IS NULL OR excluded.signal_at > conversation_seen.signal_at`,
	seenDevice: `INSERT INTO conversation_seen(machine_id, cc_session_id, device_at) VALUES (?, ?, ?)
		ON CONFLICT (machine_id, cc_session_id) DO UPDATE SET device_at = excluded.device_at
		WHERE conversation_seen.device_at IS NULL OR excluded.device_at > conversation_seen.device_at`,
}

// seeConversation 은 세션 행 sessionID 의 **지금** 대화(기계, cc)에 관측 시각 at 을 칸 col 로 남긴다. 원래 쓰기(신호 · 기기 관측)와 같은
// Tx 에서 부른다 - 짝으로만 뜻이 있는 값(그 순간의 cc 와 그 관측)을 한 Tx 에 둔다. 원장에 없는 세션 · cc 가 빈 세션(CLI)은 남길 열쇠가
// 없어 건너뛴다.
//
// ★ 열쇠는 쓰는 순간의 cc 다. /clear 뒤의 rekey 는 세션 행의 cc 만 바꾸므로, 그 뒤의 관측은 새 대화의 행에 쌓이고 옛 대화의 행은 마지막
// 시각 그대로 남아 유예를 다 받는다. 세션 done · 기기 목록에서 빠짐은 이 행을 안 건드린다.
func (t *Tx) seeConversation(sessionID string, col seenCol, at time.Time) error {
	conv, ok, err := t.sessionConversation(sessionID)
	if err != nil || !ok || conv.Machine == "" || conv.CC == "" {
		return err
	}
	if _, err := t.tx.ExecContext(t.ctx, seenUpsert[col], conv.Machine, conv.CC, fmtTime(at)); err != nil {
		return fmt.Errorf("대화 관측 기록 실패(session=%q): %w", clip(sessionID, 64), err)
	}
	return nil
}

// sessionConversation 은 세션 행 id 의 지금 대화 열쇠(id, 기계, 지금 cc)다. 원장에 없으면 ok 가 거짓이다(오류가 아니다). 사람 차례 진입의
// 쓴 세션(turnSession) · 관문의 쓴 세션 · 대화 관측의 열쇠가 이 하나로 읽는다.
func (t *Tx) sessionConversation(id string) (judge.CardSession, bool, error) {
	out := judge.CardSession{ID: id}
	switch err := t.tx.QueryRowContext(t.ctx, `SELECT machine_id, cc_session_id FROM session WHERE id = ?`, id).Scan(&out.Machine, &out.CC); {
	case errors.Is(err, sql.ErrNoRows):
		return judge.CardSession{}, false, nil
	case err != nil:
		return judge.CardSession{}, false, fmt.Errorf("세션의 대화 조회 실패(session=%q): %w", clip(id, 64), err)
	}
	return out, true, nil
}

// conversationSeen 은 대화 (machine, cc)의 관측 행이다(없으면 nil). 열쇠(PK) 한 번이다 - 전역 쓰기 잠금 안에서 부른다.
func (t *Tx) conversationSeen(machine, cc string) (*judge.ConversationSeen, error) {
	var sig, dev sql.NullString
	switch err := t.tx.QueryRowContext(t.ctx, `SELECT signal_at, device_at FROM conversation_seen WHERE machine_id = ? AND cc_session_id = ?`,
		machine, cc).Scan(&sig, &dev); {
	case errors.Is(err, sql.ErrNoRows):
		return nil, nil
	case err != nil:
		return nil, fmt.Errorf("대화 관측 조회 실패: %w", err)
	}
	out := &judge.ConversationSeen{}
	for _, c := range []struct {
		stamp sql.NullString
		dst   **time.Time
	}{{sig, &out.SignalAt}, {dev, &out.DeviceAt}} {
		if !c.stamp.Valid {
			continue
		}
		v, err := parseTime(c.stamp.String)
		if err != nil {
			return nil, fmt.Errorf("대화 관측 시각 해석 실패: %w", err)
		}
		*c.dst = &v
	}
	return out, nil
}

// AskedTurn 은 카드 (project, item)의 지금 물은 차례다(cardAsked - 사다리 재료 · 알림의 차례 묶음과 같은 읽기). 이 Tx(쓰기 잠금) 안에서
// 읽는다. 카드가 없으면 차례 밖이다(오류가 아니다 - 없는 카드의 거절은 그 쓰기 자신이 낸다).
func (t *Tx) AskedTurn(project, item string) (judge.AskedOpen, error) {
	var labels, state, born string
	switch err := t.tx.QueryRowContext(t.ctx, `SELECT labels, state, created_at FROM item WHERE project = ? AND id = ?`, project, item).
		Scan(&labels, &state, &born); {
	case errors.Is(err, sql.ErrNoRows):
		return judge.AskedOpen{}, nil
	case err != nil:
		return judge.AskedOpen{}, fmt.Errorf("물은 차례 카드 조회 실패(project=%q item=%q): %w", clip(project, 64), clip(item, 64), err)
	}
	bornAt, err := parseTime(born)
	if err != nil {
		return judge.AskedOpen{}, fmt.Errorf("물은 차례 카드 생성 시각 해석 실패(project=%q item=%q): %w", clip(project, 64), clip(item, 64), err)
	}
	lim, turn, err := cardAsked(t.ctx, t.tx, project, item, labels, state, bornAt)
	if err != nil {
		return judge.AskedOpen{}, err
	}
	return judge.AskedOpen{Turn: turn, Asked: lim}, nil
}

// AskerGateInput 은 쓰기 op 의 관문 재료다: 카드의 물은 차례, 쓴 세션 행(writerSession - 빈 글 · 원장에 없는 id 는 세션 없는 쓰기)의 지금
// (기계, cc), 주체 p 의 토큰 기계, 그리고 판정에 필요할 때만(judge.AskerGateStep 의 need) 카드의 살아 있는 선점 행과 물은 대화의 관측
// 행이다. now 는 부른 쪽이 쓰기 잠금 뒤에 읽은 서버 시계다(store 는 time.Now 를 부르지 않는다).
//
// ★ 이 Tx(전역 쓰기 잠금) 안에서 다시 읽은 값만 쓴다. 읽기 오류는 「없음」이 아니라 오류다 - 부른 쓰기 전체가 되감긴다(닫힌 쪽 실패).
func (t *Tx) AskerGateInput(op judge.GateOp, project, item, writerSession string, p auth.Principal, now time.Time) (judge.GateInput, error) {
	in := judge.GateInput{Op: op, Now: now}
	if p.Kind == auth.KindDevice {
		in.AuthMachine = p.MachineID
	}
	open, err := t.AskedTurn(project, item)
	if err != nil {
		return in, err
	}
	in.Asked, in.Turn = open.Asked, open.Turn
	if !in.Asked.Only {
		return in, nil
	}
	if writerSession != "" {
		w, ok, err := t.sessionConversation(writerSession)
		if err != nil {
			return in, err
		}
		if ok {
			in.Writer = &w
		}
	}
	for {
		_, need := judge.AskerGateStep(in)
		switch need {
		case judge.NeedHolder:
			var holder sql.NullString
			if err := t.tx.QueryRowContext(t.ctx, `SELECT session_id FROM claim WHERE project = ? AND item_id = ? AND released_at IS NULL`,
				project, item).Scan(&holder); err != nil && !errors.Is(err, sql.ErrNoRows) {
				return in, fmt.Errorf("관문의 선점 행 조회 실패(project=%q item=%q): %w", clip(project, 64), clip(item, 64), err)
			}
			in.HolderSession, in.HolderRead = str(holder), true
		case judge.NeedSeen:
			a := in.Asked.Asker
			if in.Seen, err = t.conversationSeen(a.Machine, a.CC); err != nil {
				return in, err
			}
			in.SeenRead = true
		default:
			return in, nil
		}
	}
}

// signalSeesConversation 은 신호 종류 k 가 대화의 생존 관측인가다: prompt · tool · mcp. commit · push 는 워크트리의 일이라 아니다.
func signalSeesConversation(k model.SignalKind) bool {
	return k == model.SignalPrompt || k == model.SignalTool || k == model.SignalMCP
}
