package store

import (
	"context"
	"database/sql"
	"encoding/json"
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
	return t.seeConversationAs(sessionID, "", col, at)
}

// seeConversationAs 는 seeConversation 에 대화 cc 를 댄 것이다: cc 가 비지 않으면 카드 행의 지금 cc 대신 그 대화로 적는다(기계는 늘 카드 행의
// 것 - 신호를 낸 호출이 시작 때 확정한 대화, Tx.BeatAs). 비면 카드 행의 지금 cc 다(옛 클라이언트 · 훅의 신호).
func (t *Tx) seeConversationAs(sessionID, cc string, col seenCol, at time.Time) error {
	conv, ok, err := t.sessionConversation(sessionID)
	if err != nil || !ok {
		return err
	}
	if cc != "" {
		conv.CC = cc
	}
	if conv.Machine == "" || conv.CC == "" {
		return nil
	}
	if _, err := t.tx.ExecContext(t.ctx, seenUpsert[col], conv.Machine, conv.CC, fmtTime(at)); err != nil {
		return fmt.Errorf("대화 관측 기록 실패(session=%q): %w", clip(sessionID, 64), err)
	}
	return nil
}

// sessionConversation 은 세션 행 id 의 지금 대화 열쇠(id, 기계, 지금 cc)다(sessionConversationIn).
func (t *Tx) sessionConversation(id string) (judge.CardSession, bool, error) {
	return sessionConversationIn(t.ctx, t.tx, id)
}

// SessionConversationIn 은 읽는 면 q 에서 세션 행 id 의 지금 대화 열쇠(id, 기계, 지금 cc)다. 원장에 없으면 ok 가 거짓이다(오류가 아니다).
// 사람 차례 진입의 쓴 세션(turnSession) · 관문의 쓴 세션 · 대화 관측의 열쇠 · 추천의 관문 미리 보기가 이 하나로 읽는다.
func SessionConversationIn(ctx context.Context, q Reader, id string) (judge.CardSession, bool, error) {
	return sessionConversationIn(ctx, q, id)
}

func sessionConversationIn(ctx context.Context, q Reader, id string) (judge.CardSession, bool, error) {
	row, ok, err := ownerCardIn(ctx, q, id)
	return row.CardSession, ok, err
}

// conversationKnownQuery 는 기계의 대화 하나에 원장 세션 행이 있나다(색인 session_by_conversation - 증분 037).
const conversationKnownQuery = `SELECT 1 FROM session WHERE machine_id = ? AND cc_session_id = ? LIMIT 1`

// ConversationKnownIn 은 기계 machine 에 대화 cc 의 원장 세션 행이 하나라도 있나다(상태 무관 - 닫힌 행도 그 대화의 것이다). 수신함의
// 「명시했지만 없음」(for_cc - 404)을 가른다.
func ConversationKnownIn(ctx context.Context, q Reader, machine, cc string) (bool, error) {
	var one int
	switch err := q.QueryRowContext(ctx, conversationKnownQuery, machine, cc).Scan(&one); {
	case errors.Is(err, sql.ErrNoRows):
		return false, nil
	case err != nil:
		return false, fmt.Errorf("대화의 세션 행 조회 실패: %w", err)
	}
	return true, nil
}

// machineConversationQuery 는 기계의 대화 하나가 원장에 남은 자리(세션 행의 지금 cc · 대화 관측)가 있나다(색인 session_by_conversation ·
// conversation_seen 의 열쇠).
const machineConversationQuery = `SELECT 1 FROM session WHERE machine_id = ? AND cc_session_id = ?
	UNION ALL SELECT 1 FROM conversation_seen WHERE machine_id = ? AND cc_session_id = ? LIMIT 1`

// MachineConversationIn 은 대화 cc 가 기계 machine 의 대화였나다: 그 (기계, cc)의 세션 행이 있거나(상태 무관) 그 대화의 관측 행이 있다.
// 옛 대화 역조회(GET /api/v1/asks?for_cc=)의 증명 재료다.
//
// ★ ConversationKnownIn(세션 행만)과 따로다. 창 비콘이 선 기계에서는 /clear 가 세션 행의 cc 를 새 대화로 갈아끼워(rekey) 옛 cc 의 세션
// 행이 남지 않는다 - 그 대화가 이 기계에서 남긴 관측(conversation_seen, 신호마다 그 행의 그때 cc 로 적힌다)은 남는다. 수신함의 「명시했지만
// 없음」(404)은 지금처럼 세션 행만 본다.
func MachineConversationIn(ctx context.Context, q Reader, machine, cc string) (bool, error) {
	var one int
	switch err := q.QueryRowContext(ctx, machineConversationQuery, machine, cc, machine, cc).Scan(&one); {
	case errors.Is(err, sql.ErrNoRows):
		return false, nil
	case err != nil:
		return false, fmt.Errorf("대화의 기계 조회 실패: %w", err)
	}
	return true, nil
}

// conversationSeenIn 은 대화 (machine, cc)의 관측 행이다(없으면 nil). 열쇠(PK) 한 번이다 - 전역 쓰기 잠금 안에서도 부른다.
func conversationSeenIn(ctx context.Context, q Reader, machine, cc string) (*judge.ConversationSeen, error) {
	var sig, dev sql.NullString
	switch err := q.QueryRowContext(ctx, `SELECT signal_at, device_at FROM conversation_seen WHERE machine_id = ? AND cc_session_id = ?`,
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
	return askedOpenOf(t.ctx, t.tx, project, item, labels, state, born)
}

// askedOpenOf 는 카드 행 칸(꼬리표 원문 · 상태 · 생성 시각 원문)에서 그 카드의 지금 물은 차례를 읽는다(cardAsked). 쓰기 Tx 의 한 카드
// 읽기(AskedTurn)다 - 여러 카드 읽기(AskerGatesIn)는 같은 경계 규칙(askedTurnFrom)의 일괄판(askedTurnsIn)을 지난다.
func askedOpenOf(ctx context.Context, q Reader, project, item, labels, state, born string) (judge.AskedOpen, error) {
	bornAt, err := parseTime(born)
	if err != nil {
		return judge.AskedOpen{}, fmt.Errorf("물은 차례 카드 생성 시각 해석 실패(project=%q item=%q): %w", clip(project, 64), clip(item, 64), err)
	}
	return cardAsked(ctx, q, project, item, labels, state, bornAt)
}

// AskerGateInput 은 쓰기 op 의 관문 재료다: 카드의 물은 차례, 쓴 대화(쓴 세션 행 writerSession - 빈 글 · 원장에 없는 id 는 세션 없는
// 쓰기 - 의 지금 기계 · 연 계정과, 요청이 밝힌 cc writerCC - judge.WriterOf), 주체 p 의 토큰 기계 · 계정(OwnerAuthOf), 그리고 판정에 필요할
// 때만(judge.AskerGateStep 의 need) 카드의 살아 있는 선점 행을 쥔 카드와 물은 대화의 관측 행이다. now 는 부른 쪽이 쓰기 잠금 뒤에 읽은 서버
// 시계다(store 는 time.Now 를 부르지 않는다). p 는 이 Tx 에서 이미 다시 잰 주체와 같은 정체여야 한다 - 관문을 부르는 쓰기는 모두 그
// 앞에서 주체 · 세션을 다시 잰다(service 의 requireWriterAs, asker_gate_audit_test 가 순서를 잠근다).
//
// ★ 이 Tx(전역 쓰기 잠금) 안에서 다시 읽은 값만 쓴다. 읽기 오류는 「없음」이 아니라 오류다 - 부른 쓰기 전체가 되감긴다(닫힌 쪽 실패).
func (t *Tx) AskerGateInput(op judge.GateOp, project, item, writerSession, writerCC string, p auth.Principal,
	now time.Time) (judge.GateInput, error) {
	open, err := t.AskedTurn(project, item)
	if err != nil {
		return judge.GateInput{Op: op, Now: now, AuthMachine: AuthMachineOf(p)}, err
	}
	return t.AskerGateInputOn(op, open, project, item, writerSession, writerCC, p, now)
}

// LastAskedTurn 은 카드 (project, item)의 **마지막** 물은 차례다 - 카드가 닫혔거나 그 차례가 끝났어도(사람 상태 human-done · 닫힌 카드)
// 그 차례의 물은 세션 · 세대를 낸다(LastTurnGatesIn 의 한 카드 쓰기 Tx 판). 채팅 답(/act via chat)이 이미 고른 · 닫힌 카드의 「같은 대화의
// 정정」을 그 차례의 물은 대화에 묶는 데 쓴다. 카드가 없으면 빈 값이다. 이 Tx(쓰기 잠금) 안에서 읽는다.
func (t *Tx) LastAskedTurn(project, item string) (judge.AskedOpen, error) {
	var born string
	switch err := t.tx.QueryRowContext(t.ctx, `SELECT created_at FROM item WHERE project = ? AND id = ?`, project, item).Scan(&born); {
	case errors.Is(err, sql.ErrNoRows):
		return judge.AskedOpen{}, nil
	case err != nil:
		return judge.AskedOpen{}, fmt.Errorf("마지막 물은 차례 카드 조회 실패(project=%q item=%q): %w", clip(project, 64), clip(item, 64), err)
	}
	bornAt, err := parseTime(born)
	if err != nil {
		return judge.AskedOpen{}, fmt.Errorf("마지막 물은 차례 카드 생성 시각 해석 실패(project=%q item=%q): %w", clip(project, 64), clip(item, 64), err)
	}
	at, err := askedTurnOf(t.ctx, t.tx, project, item, bornAt)
	if err != nil {
		return judge.AskedOpen{}, err
	}
	return at.open(), nil
}

// AskerGateInputOn 은 AskerGateInput 의 몸이다 - 카드의 물은 차례 open 을 부른 쪽이 읽어 준다(지금 열린 차례 AskedTurn 또는 마지막 차례
// LastAskedTurn). 재료 읽기 규칙은 AskerGateInput 그대로다.
func (t *Tx) AskerGateInputOn(op judge.GateOp, open judge.AskedOpen, project, item, writerSession, writerCC string, p auth.Principal,
	now time.Time) (judge.GateInput, error) {
	in := open.Gate(op, nil, AuthMachineOf(p), now)
	if !in.Asked.Only {
		return in, nil
	}
	if writerSession != "" {
		row, ok, err := ownerCardIn(t.ctx, t.tx, writerSession)
		if err != nil {
			return in, err
		}
		in = open.GateBy(op, judge.WriterOf(row.CardSession, ok, writerCC), AuthMachineOf(p), now)
		in.WriterAccount, in.AuthAccount = row.Account, OwnerAuthOf(p).Account
	}
	return fillGate(t.ctx, t.tx, project, item, in, func(machine, cc string) (*judge.ConversationSeen, error) {
		return conversationSeenIn(t.ctx, t.tx, machine, cc)
	})
}

// AuthMachineOf 는 관문의 토큰 기계다: 기기 토큰이면 그 기계, 그 밖 주체는 빈 글.
func AuthMachineOf(p auth.Principal) string {
	if p.Kind == auth.KindDevice {
		return p.MachineID
	}
	return ""
}

// fillGate 는 관문 입력 in 에 판정(judge.AskerGateStep)이 내는 다음 재료만 차례로 읽어 채운다: 카드의 살아 있는 선점 행, 물은 대화의
// 관측 행(seenOf). 판정이 나면 멈춘다 - 앞 층에서 판정이 나는 쓰기(물은 대화 자신)는 관측 질의를 안 탄다. 읽기 오류는 오류다.
func fillGate(ctx context.Context, q Reader, project, item string, in judge.GateInput,
	seenOf func(machine, cc string) (*judge.ConversationSeen, error)) (judge.GateInput, error) {
	for {
		_, need := judge.AskerGateStep(in)
		switch need {
		case judge.NeedHolder:
			var holder sql.NullString
			if err := q.QueryRowContext(ctx, `SELECT session_id FROM claim WHERE project = ? AND item_id = ? AND released_at IS NULL`,
				project, item).Scan(&holder); err != nil && !errors.Is(err, sql.ErrNoRows) {
				return in, fmt.Errorf("관문의 선점 행 조회 실패(project=%q item=%q): %w", clip(project, 64), clip(item, 64), err)
			}
			if holder.String != "" {
				card, _, err := ownerCardIn(ctx, q, holder.String)
				if err != nil {
					return in, err
				}
				in.Holder = card
			}
			in.HolderRead = true
		case judge.NeedHandedFrom:
			from, err := handedFromIn(ctx, q, in.Mark)
			if err != nil {
				return in, err
			}
			in.HandedFrom, in.HandedFromRead = from, true
		case judge.NeedSeen:
			a := in.Asked.Asker
			seen, err := seenOf(a.Machine, a.CC)
			if err != nil {
				return in, err
			}
			in.Seen, in.SeenRead = seen, true
		default:
			return in, nil
		}
	}
}

// handedFromIn 은 물은 세션을 정한 기록 mark 가 넘기기 기록이면 그 앞 물은 세션(payload 의 from - 세션이 아니면 nil)이다. 이동 경계 ·
// 진입 기록이면 nil 이다. 열쇠(id) 한 번이다.
func handedFromIn(ctx context.Context, q Reader, mark int64) (*judge.CardSession, error) {
	var payload string
	switch err := q.QueryRowContext(ctx, `SELECT payload FROM event WHERE id = ? AND kind = '`+EventItemAskerHandoff+`'`, mark).Scan(&payload); {
	case errors.Is(err, sql.ErrNoRows):
		return nil, nil
	case err != nil:
		return nil, fmt.Errorf("넘기기 기록 조회 실패(id=%d): %w", mark, err)
	}
	raw, ok, err := payloadTopRaw(payload, handoffFromKey)
	if err != nil || !ok || string(raw) == "null" {
		return nil, nil
	}
	var a model.TurnAsker
	if json.Unmarshal(raw, &a) != nil || a.Session == "" || a.Machine == "" || a.CC == "" {
		return nil, nil
	}
	return &judge.CardSession{ID: a.Session, Machine: a.Machine, CC: a.CC}, nil
}

// CardGate 는 카드 하나의 관문 미리 보기다(AskerGatesIn): 그 카드의 지금 물은 차례와, 부른 대화가 op 를 한다면의 판정이다.
type CardGate struct {
	Open    judge.AskedOpen
	Verdict judge.GateVerdict
}

// AskerGatesIn 은 읽는 면 q(한 읽기 스냅숏)에서 카드 keys 마다 관문 미리 보기를 낸다: 부른 대화 writer(Conv 가 nil 이면 세션 없는 부름 - 쓰기 관문과 같은 증명 칸)가 op 를
// 한다면 judge.AskerGate 가 무엇을 낼까. 수신함 가르기(judge.InboxShare)와 추천의 asker-only 가 쓴다 - 판정은 쓰기 관문과 같은 함수 ·
// 같은 재료 규칙(cardAsked · fillGate)이고, 쓰기 Tx 밖의 미리 보기라 실제 쓰기는 그 Tx 안에서 다시 잰다.
//
// ★ 카드의 물은 차례는 받을 세션 읽기(ReceiversIn)와 같은 일괄 읽기(askedOpensIn) 하나다. 물은 대화의 관측은 대화마다 한 번이다(선점 행은
// finish 미리 보기만 카드마다 읽는다 - 수신함 · 추천은 pick 이라 안 읽는다). 없는 카드 · 차례 밖 카드는 OpenNoTurn 이다. 읽기 오류는
// 오류다(못 읽은 것을 「차례 밖」으로 접어 보이지 않는다).
func AskerGatesIn(ctx context.Context, q Reader, op judge.GateOp, keys []model.ItemRef, writer judge.GateWriter, authMachine string,
	now time.Time) (map[model.ItemRef]CardGate, error) {
	return gatesOf(ctx, q, op, keys, writer, authMachine, now, cardTurnOpen)
}

// LastTurnGatesIn 은 AskerGatesIn 과 같은 미리 보기를 카드의 **마지막** 물은 차례로 낸다 - 카드가 닫혔거나 그 차례가 끝났어도(사람 상태
// 꼬리표가 바뀜) 그 차례의 기록(진입 · 이동 경계 · 넘기기 - askedTurnFrom)으로 짓는다. 「그 차례의 물은 대화 몫인가」(judge.InboxShare 의
// mine)를 닫힌 카드에도 같은 판정으로 묻는 자리(notices 의 최근 고름 - 정정 대상)가 쓴다. 기록이 없는 카드는 OpenNoTurn 이다.
func LastTurnGatesIn(ctx context.Context, q Reader, op judge.GateOp, keys []model.ItemRef, writer judge.GateWriter, authMachine string,
	now time.Time) (map[model.ItemRef]CardGate, error) {
	return gatesOf(ctx, q, op, keys, writer, authMachine, now, anyCardTurn)
}

// gatesOf 는 AskerGatesIn · LastTurnGatesIn 의 몸이다 - keep 이 카드 행 칸(꼬리표 원문 · 상태)으로 읽을 카드를 고른다.
func gatesOf(ctx context.Context, q Reader, op judge.GateOp, keys []model.ItemRef, writer judge.GateWriter, authMachine string,
	now time.Time, keep func(labels, state string) bool) (map[model.ItemRef]CardGate, error) {
	opens, err := cardTurnsIn(ctx, q, keys, keep)
	if err != nil {
		return nil, err
	}
	out := make(map[model.ItemRef]CardGate, len(keys))
	for _, k := range keys {
		out[k] = CardGate{Verdict: judge.GateVerdict{Kind: judge.OpenNoTurn}}
	}
	seenOf := seenCache(ctx, q)
	for k, open := range opens {
		in := open.GateBy(op, writer, authMachine, now)
		if in, err = fillGate(ctx, q, k.Project, k.Item, in, seenOf); err != nil {
			return nil, err
		}
		v, _ := judge.AskerGateStep(in)
		out[k] = CardGate{Open: open, Verdict: v}
	}
	return out, nil
}

// anyCardTurn 은 카드 상태 · 꼬리표와 무관하게 그 카드의 마지막 물은 차례를 읽는다는 고름이다(LastTurnGatesIn).
func anyCardTurn(string, string) bool { return true }

// seenCache 는 읽는 면 q 의 대화 관측 읽기(conversationSeenIn)를 대화마다 한 번으로 묶는다(한 일괄 읽기 안에서만 쓴다).
func seenCache(ctx context.Context, q Reader) func(machine, cc string) (*judge.ConversationSeen, error) {
	seen := map[[2]string]*judge.ConversationSeen{}
	return func(machine, cc string) (*judge.ConversationSeen, error) {
		k := [2]string{machine, cc}
		if v, ok := seen[k]; ok {
			return v, nil
		}
		v, err := conversationSeenIn(ctx, q, machine, cc)
		if err != nil {
			return nil, err
		}
		seen[k] = v
		return v, nil
	}
}

// askedOpensChunk 는 askedOpensIn 이 카드 행을 한 질의로 읽는 id 수다.
const askedOpensChunk = 200

// askedOpensIn 은 읽는 면 q 에서 카드 keys 가운데 열린 물은 차례 카드마다 그 물은 차례(judge.AskedOpen - 차례 · 물은 세션 · 세대 · 넘기기
// 갈래)를 낸다. 관문 미리 보기(AskerGatesIn)와 받을 세션 읽기(ReceiversIn)가 이것 하나로 읽는다. 없는 카드 · 차례 밖 카드는 결과에 없다.
//
// ★ 카드 동일성은 (project, item) 이다 - 같은 id 의 두 프로젝트 카드는 따로 읽고, 물은 차례의 경계는 카드마다 같은 규칙(askedTurnFrom - 이동
// 경계 · 생성 시각 · 넘기기)으로 짓는다. 질의는 카드 수에 비례하지 않는다: 카드 행과 물은 차례 기록은 프로젝트마다 묶음 하나씩(askedTurnsIn)
// 이다. 읽기 오류는 오류다.
func askedOpensIn(ctx context.Context, q Reader, keys []model.ItemRef) (map[model.ItemRef]judge.AskedOpen, error) {
	return cardTurnsIn(ctx, q, keys, cardTurnOpen)
}

// cardTurnsIn 은 askedOpensIn 의 몸이다 - keep 이 참인 카드 행만 경계를 읽는다(열린 물은 차례만 · 마지막 차례 모두).
func cardTurnsIn(ctx context.Context, q Reader, keys []model.ItemRef, keep func(labels, state string) bool) (map[model.ItemRef]judge.AskedOpen, error) {
	byProject := map[string][]string{}
	var projects []string
	dup := map[model.ItemRef]bool{}
	for _, k := range keys {
		if dup[k] {
			continue
		}
		dup[k] = true
		if _, ok := byProject[k.Project]; !ok {
			projects = append(projects, k.Project)
		}
		byProject[k.Project] = append(byProject[k.Project], k.Item)
	}
	// keep 이 고른 카드만 경계를 읽는다(열린 물은 차례면 cardAsked 의 앞 거름과 같은 판정) - 프로젝트마다 묶음 하나다.
	turnBorn := map[string]map[string]time.Time{}
	for _, p := range projects {
		ids := byProject[p]
		for len(ids) > 0 {
			n := min(len(ids), askedOpensChunk)
			args := []any{p}
			for _, id := range ids[:n] {
				args = append(args, id)
			}
			err := eachRow(ctx, q, `SELECT id, labels, state, created_at FROM item WHERE project = ? AND id IN (`+qmarks(n)+`)`, args,
				"물은 차례 카드", func(rs *rowSet) error {
					var id, labels, state, born string
					if err := rs.Scan(&id, &labels, &state, &born); err != nil {
						return err
					}
					if !keep(labels, state) {
						return nil
					}
					at, err := parseTime(born)
					if err != nil {
						return fmt.Errorf("물은 차례 카드 생성 시각 해석 실패(project=%q item=%q): %w", clip(p, 64), clip(id, 64), err)
					}
					if turnBorn[p] == nil {
						turnBorn[p] = map[string]time.Time{}
					}
					turnBorn[p][id] = at
					return nil
				})
			if err != nil {
				return nil, err
			}
			ids = ids[n:]
		}
	}
	out := map[model.ItemRef]judge.AskedOpen{}
	for _, p := range projects {
		if len(turnBorn[p]) == 0 {
			continue
		}
		turns, err := askedTurnsIn(ctx, q, p, turnBorn[p])
		if err != nil {
			return nil, err
		}
		for item := range turnBorn[p] {
			if open := turns[item].open(); open.Turn > 0 {
				out[model.ItemRef{Project: p, Item: item}] = open
			}
		}
	}
	return out, nil
}

// signalSeesConversation 은 신호 종류 k 가 대화의 생존 관측인가다: prompt · tool · mcp. commit · push 는 워크트리의 일이라 아니다.
func signalSeesConversation(k model.SignalKind) bool {
	return k == model.SignalPrompt || k == model.SignalTool || k == model.SignalMCP
}
