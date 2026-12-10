package service

import (
	"context"
	"fmt"
	"time"
	"unicode/utf8"

	"github.com/kweiza/flightdeck/internal/judge"
	"github.com/kweiza/flightdeck/internal/model"
	"github.com/kweiza/flightdeck/internal/store"
)

// 물은 차례 관문의 서비스 자리 - 새 선점(pickExplicit) · finish · 사람 상태 꼬리표(SetLabels) · 답 손 확인(AckNotification)이 각자의
// 쓰기 Tx 안에서 이 하나를 부른다(DESIGN 「처리 자격 관문」). 판정은 judge.AskerGate 하나, 재료 읽기는 store 의 AskerGateInput 하나다.
// 거절이면 AskerOnlyError(409 asker_only)를 돌려준다 - 그 쓰기는 이벤트 예약 · 첫 쓰기 앞에서 서므로 원장 변화가 0 이다. 어느 쓰기가 이것을
// 지나는지는 호출 그래프 감사 시험(asker_gate_audit_test.go)이 소스에서 잰다.

// CodeAskerOnly 는 물은 차례 관문의 거절 코드다(409). 「아직 준비 안 됨」 거절이다 - 물은 대화가 조용해지면(유예 뒤) 같은 요청이 선다.
const CodeAskerOnly = "asker_only"

// AskerOnlyError 는 물은 대화가 살아 있는 동안 남이 그 카드를 처리하려던 쓰기의 거절이다. 아무것도 쓰기 전에 난다.
type AskerOnlyError struct {
	Project, Item string
	Op            judge.GateOp
	Turn          int64 // 그 차례의 처음 진입 id
	Asker         judge.CardSession
	LastSeen      *time.Time
	AliveUntil    time.Time
}

func (e *AskerOnlyError) Error() string { return e.Message() }

// Message 는 409 의 message 다.
func (e *AskerOnlyError) Message() string {
	return fmt.Sprintf("카드 %s 는 물은 세션의 몫이다 - 그 대화(%s/%s)가 %s 까지 살아 있다고 본다",
		clip(e.Item, 200), head8(e.Asker.Machine), head8(e.Asker.CC), e.AliveUntil.UTC().Format(time.RFC3339))
}

// Guidance 는 409 의 처방이다. 이 거절은 선점 · 레인을 풀지 않는다 - 쥔 자원은 스스로 놓아야 뒤 세션이 선다.
func (e *AskerOnlyError) Guidance() string {
	return "받는 세션은 건너뛴다(board/README 「받는 세션의 규약」). 카드 선점을 쥐었으면 fd pick --leave, 랜딩 레인을 쥐었으면 " +
		"fd land --leave 로 놓는다(이 거절은 자원을 풀지 않는다). 물은 세션이 조용해지면 " + e.AliveUntil.UTC().Format(time.RFC3339) +
		" 뒤 같은 요청이 선다. 사람은 보드에서 카드를 옮겨 차례를 끝낼 수 있다."
}

// Current 는 409 의 current 다. 열쇠는 앞 8자만 싣는다.
func (e *AskerOnlyError) Current() any {
	c := map[string]any{
		"turn": e.Turn, "op": string(e.Op),
		"asker":       map[string]string{"session": head8(e.Asker.ID), "machine": head8(e.Asker.Machine), "cc": head8(e.Asker.CC)},
		"alive_until": e.AliveUntil.UTC().Format(model.StampLayout),
	}
	if e.LastSeen != nil {
		c["last_seen"] = e.LastSeen.UTC().Format(model.StampLayout)
	}
	return c
}

// head8 은 앞 8글자다(열쇠를 다 싣지 않는다).
func head8(s string) string {
	if utf8.RuneCountInString(s) <= 8 {
		return s
	}
	return string([]rune(s)[:8])
}

// askerOnly 는 관문 입력 in 의 거절 판정 v 를 거절 오류로 옮긴다.
func askerOnly(project, item string, in judge.GateInput, v judge.GateVerdict) *AskerOnlyError {
	e := &AskerOnlyError{Project: project, Item: item, Op: in.Op, Turn: in.Turn, LastSeen: v.LastSeen, AliveUntil: v.AliveUntil}
	if in.Asked.Asker != nil {
		e.Asker = *in.Asked.Asker
	}
	return e
}

// TurnChangedError 는 차례 조건(expect_turn)을 실은 finish 가 그 사이 끝났거나 새로 물은 차례를 만난 거절이다(409 turn_changed). 확정
// 거절이다 - 같은 요청은 다시 서지 않는다(물은 차례 관문에 막혔던 옛 보고로 새 차례를 닫지 않는다). 아무것도 쓰기 전에 난다.
type TurnChangedError struct {
	Project, Item string
	Expect, Turn  int64 // 요청이 맡은 차례 · 지금 열린 차례(0 이면 없음)의 처음 진입 id
}

func (e *TurnChangedError) Error() string { return e.Message() }

// Message 는 409 의 message 다.
func (e *TurnChangedError) Message() string {
	now := "지금 열린 물은 차례 없음"
	if e.Turn > 0 {
		now = fmt.Sprintf("지금 차례 %d", e.Turn)
	}
	return fmt.Sprintf("카드 %s 의 물은 차례가 바뀌었다 - 이 보고가 맡은 차례 %d, %s", clip(e.Item, 200), e.Expect, now)
}

// Guidance 는 409 의 처방이다.
func (e *TurnChangedError) Guidance() string {
	return "이 보고는 끝난 차례의 것이라 지금 차례를 닫지 않는다. 보고를 물은 세션에 넘겨(인계) 그 세션이 지금 차례에서 정한다."
}

// askerGate 는 쓰기 op 의 물은 차례 관문을 이 Tx 안에서 잰다. 반드시 쓰기 잠금을 쥔 Tx 함수 안에서, 그 쓰기의 주체 · 세션 재인가 **뒤** ·
// 이벤트 예약 · 첫 쓰기 **앞**에서 부른다(DESIGN 「처리 자격 관문」의 순서 - 철회된 주체가 물은 세션의 current 를 보지 않게). 시계는
// 여기서(잠금 뒤) 읽는다 - 잠금을 기다리는 사이 유예가 지났으면 열린 쪽이 맞다. writerSession 은 그 쓰기의 세션 id 다(원장에 없으면 세션
// 없는 쓰기로 잰다). expectTurn 은 finish 의 차례 조건이다(0 이면 없음 - 다른 쓰기는 0).
//
// 거절은 둘이다: 차례 조건이 어긋나면 TurnChangedError(관문보다 먼저 - 확정 거절이 「아직 준비 안 됨」보다 앞선다), 판정이 Refuse 면
// AskerOnlyError. 재료 읽기 실패도 오류다(쓰기 전체가 되감긴다 - 「없음」으로 접지 않는다). 입력과 판정을 돌려준다 - finish 는 그것으로
// 닫기 흔적이 남길 차례를 정한다(judge.CloseHeldTurn).
func (s *Service) askerGate(ctx context.Context, t *store.Tx, op judge.GateOp, project, item, writerSession string,
	expectTurn int64) (judge.GateInput, judge.GateVerdict, error) {
	in, err := t.AskerGateInput(op, project, item, writerSession, principalOf(ctx), s.now())
	if err != nil {
		return judge.GateInput{}, judge.GateVerdict{}, err
	}
	if judge.TurnGone(expectTurn, in.Turn) {
		return in, judge.GateVerdict{}, &TurnChangedError{Project: project, Item: item, Expect: expectTurn, Turn: in.Turn}
	}
	v := judge.AskerGate(in)
	if s.gateSeen != nil {
		s.gateSeen(in, v)
	}
	if v.Refused() {
		e := askerOnly(project, item, in, v)
		s.log.InfoContext(ctx, "물은 차례 관문이 거절했다(409 asker_only)",
			"op", string(op), "project", clip(project, 64), "item", clip(item, 64), "session", clip(writerSession, 64),
			"turn", in.Turn, "alive_until", e.AliveUntil.UTC().Format(model.StampLayout))
		return in, v, e
	}
	return in, v, nil
}
