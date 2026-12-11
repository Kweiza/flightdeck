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
// 거절이면 AskerOnlyError(409 asker_only, 넘겨받은 물은 세션이면 handed_off)를 돌려준다 - 그 쓰기는 이벤트 예약 · 첫 쓰기 앞에서 서므로
// 원장 변화가 0 이다. 어느 쓰기가 이것을 지나는지는 호출 그래프 감사 시험(asker_gate_audit_test.go)이 소스에서 잰다.

// CodeAskerOnly 는 물은 차례 관문의 거절 코드다(409). 「아직 준비 안 됨」 거절이다 - 물은 대화가 조용해지면(유예 뒤) 같은 요청이 선다.
const CodeAskerOnly = "asker_only"

// CodeHandedOff 는 넘겨받은 물은 세션(보드 넘기기 · pick 대기열)이 살아 있는 카드의 관문 거절 코드다(409). 판정(층)은 asker_only 와 같고
// 글과 다시 태우기의 다룸만 다르다 - 이 대화의 옛 보고는 자동으로 다시 보내지 않고 인계한다. 지금 상태를 싣는 409 라 멱등에 안 남긴다.
const CodeHandedOff = "handed_off"

// CodeReceiverChanged 는 세대 조건(expect_mark)을 실은 finish 가 그 사이 넘겨졌거나 옮겨진 물은 세션을 만난 거절 코드다(409, 확정).
const CodeReceiverChanged = "receiver_changed"

// HandoffCurrentCodes 는 지금 상태를 싣는 넘기기 쪽 409 코드다 - 멱등 표에 남기지 않는다(되넘기거나 고친 뒤 같은 요청이 선다). 자동 재전송
// 대상(「아직 준비 안 됨」)은 아니다 - 다시 태우기는 이 둘을 인계한다.
var HandoffCurrentCodes = []string{CodeHandedOff, CodeReceiverChanged}

// AskerOnlyError 는 물은 대화가 살아 있는 동안 남이 그 카드를 처리하려던 쓰기의 거절이다. 아무것도 쓰기 전에 난다. Handed 가 비지 않으면
// 그 물은 대화는 넘겨받은 것이다(Code 가 handed_off). Mark 는 물은 세션의 세대(다시 태우기의 expect_mark)다.
type AskerOnlyError struct {
	Project, Item string
	Op            judge.GateOp
	Turn          int64 // 그 차례의 처음 진입 id
	Mark          int64 // 물은 세션을 정한 기록 id
	Handed        string
	Asker         judge.CardSession
	LastSeen      *time.Time
	AliveUntil    time.Time
	// Unproven 이면 요청이 대화를 밝히지 않아(session_cc 없음 - 옛 클라이언트) 사람이 보드에서 그 쓴 세션 행으로 넘긴 차례를 처리하지
	// 못했다(judge.RefuseUnproven). 코드는 handed_off 그대로다 - 옛 다시 태우기가 인계로 알아듣는다.
	Unproven bool
}

func (e *AskerOnlyError) Error() string { return e.Message() }

// Code 는 409 의 code 다: 넘겨받은 물은 세션이면 handed_off, 아니면 asker_only.
func (e *AskerOnlyError) Code() string {
	if e.Handed != "" {
		return CodeHandedOff
	}
	return CodeAskerOnly
}

// Message 는 409 의 message 다.
func (e *AskerOnlyError) Message() string {
	who := fmt.Sprintf("%s/%s", head8(e.Asker.Machine), head8(e.Asker.CC))
	if e.Unproven {
		return fmt.Sprintf("카드 %s 는 소유자가 보드에서 이 세션의 대화 %s 로 넘겼는데, 이 요청은 어느 대화의 것인지 밝히지 않았다 - /clear 전 대화의 "+
			"늦은 요청과 가를 수 없어 집거나 닫지 못한다", clip(e.Item, 200), who)
	}
	switch e.Handed {
	case judge.HandedBoard:
		return fmt.Sprintf("카드 %s 는 소유자가 보드에서 대화 %s 로 넘겼다 - 이 대화는 이 카드를 집거나 닫지 못한다(그 대화가 %s 까지 살아 있다고 본다)",
			clip(e.Item, 200), who, e.AliveUntil.UTC().Format(time.RFC3339))
	case judge.HandedPick:
		return fmt.Sprintf("카드 %s 는 대화 %s 가 대기열에서 맡았다 - 이 대화는 이 카드를 집거나 닫지 못한다(그 대화가 %s 까지 살아 있다고 본다)",
			clip(e.Item, 200), who, e.AliveUntil.UTC().Format(time.RFC3339))
	}
	return fmt.Sprintf("카드 %s 는 물은 세션의 몫이다 - 그 대화(%s)가 %s 까지 살아 있다고 본다",
		clip(e.Item, 200), who, e.AliveUntil.UTC().Format(time.RFC3339))
}

// Guidance 는 409 의 처방이다. 이 거절은 선점 · 레인을 풀지 않는다 - 쥔 자원은 스스로 놓아야 뒤 세션이 선다(보드 넘기기는 쥠을 함께 푼다).
func (e *AskerOnlyError) Guidance() string {
	if e.Unproven {
		return "fd 를 올려라(fd update) - 새 fd 는 요청마다 그 요청을 만든 대화(session_cc)를 싣는다. 그 사이 한 일은 판단(note)으로 남긴다. " +
			"이 보고를 자동으로 다시 보내지 않는다."
	}
	if e.Handed != "" {
		return "한 일은 판단(note)으로 남겨라 - 넘겨받은 대화가 읽는다. 쥐고 있었다면 보드 넘기기가 선점도 풀었다. 랜딩 레인을 쥐었으면 " +
			"fd land --leave 로 놓는다. 이 보고를 자동으로 다시 보내지 않는다."
	}
	return "받는 세션은 건너뛴다(board/README 「받는 세션의 규약」). 카드 선점을 쥐었으면 fd pick --leave, 랜딩 레인을 쥐었으면 " +
		"fd land --leave 로 놓는다(이 거절은 자원을 풀지 않는다). 물은 세션이 조용해지면 " + e.AliveUntil.UTC().Format(time.RFC3339) +
		" 뒤 같은 요청이 선다. 사람은 보드에서 카드를 옮겨 차례를 끝내거나 다른 대화로 넘길 수 있다."
}

// Current 는 409 의 current 다. 열쇠는 앞 8자만 싣는다. mark 는 다시 태우기가 세대 조건(expect_mark)으로 싣는다.
func (e *AskerOnlyError) Current() any {
	c := map[string]any{
		"turn": e.Turn, "mark": e.Mark, "op": string(e.Op),
		"asker": map[string]string{"session": head8(e.Asker.ID), "machine": head8(e.Asker.Machine), "cc": head8(e.Asker.CC)},
	}
	if !e.Unproven { // 대화를 밝히지 않은 거절은 관측을 안 잰다(judge.RefuseUnproven)
		c["alive_until"] = e.AliveUntil.UTC().Format(model.StampLayout)
	}
	if e.Handed != "" {
		c["handed"] = e.Handed
	}
	if e.Unproven {
		c["unproven"] = true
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
	e := &AskerOnlyError{Project: project, Item: item, Op: in.Op, Turn: in.Turn, Mark: in.Mark, Handed: in.Handed, LastSeen: v.LastSeen,
		AliveUntil: v.AliveUntil, Unproven: v.Kind == judge.RefuseUnproven}
	if in.Asked.Asker != nil {
		e.Asker = *in.Asked.Asker
	}
	return e
}

// TurnChangedError 는 차례 조건(expect_turn)을 실은 finish 가 그 사이 끝났거나 새로 물은 차례를 만난 거절이다(409 turn_changed). 확정
// 거절이다 - 같은 요청은 다시 서지 않는다(물은 차례 관문에 막혔던 옛 보고로 새 차례를 닫지 않는다). 아무것도 쓰기 전에 난다.
//
// Unmarked 면 차례는 같지만 세대 조건(expect_mark) 없이 넘겨진 차례를 닫으려 했다(judge.WantUnmarked - 넘기기를 모르는 판의 다시 태우기).
// 그 판이 인계로 알아듣는 같은 코드로 거절한다.
type TurnChangedError struct {
	Project, Item string
	Expect, Turn  int64 // 요청이 맡은 차례 · 지금 열린 차례(0 이면 없음)의 처음 진입 id
	Unmarked      bool
}

func (e *TurnChangedError) Error() string { return e.Message() }

// Message 는 409 의 message 다.
func (e *TurnChangedError) Message() string {
	if e.Unmarked {
		return fmt.Sprintf("카드 %s 의 물은 차례 %d 는 받을 대화가 넘겨졌다 - 세대 조건(expect_mark) 없는 보고로는 닫지 않는다", clip(e.Item, 200), e.Turn)
	}
	now := "지금 열린 물은 차례 없음"
	if e.Turn > 0 {
		now = fmt.Sprintf("지금 차례 %d", e.Turn)
	}
	return fmt.Sprintf("카드 %s 의 물은 차례가 바뀌었다 - 이 보고가 맡은 차례 %d, %s", clip(e.Item, 200), e.Expect, now)
}

// Guidance 는 409 의 처방이다.
func (e *TurnChangedError) Guidance() string {
	if e.Unmarked {
		return "이 보고는 받을 대화가 넘겨지기 전의 것인지 알 수 없어 카드를 닫지 않는다. 보고를 인계해 지금 받을 대화가 정한다. 손으로 닫으려면 " +
			"상세(GET /api/v1/items/{id})의 receiver.mark 를 expect_mark 로 함께 싣는다."
	}
	return "이 보고는 끝난 차례의 것이라 지금 차례를 닫지 않는다. 보고를 물은 세션에 넘겨(인계) 그 세션이 지금 차례에서 정한다."
}

// wantRefusal 은 관문 조건 want 가 카드의 지금 물은 차례 open 과 어긋났으면(judge.GateWant.Miss) 그 확정 거절이다(맞으면 nil). 관문과 닫힌
// 카드의 앞 관문이 이것 하나로 거절을 짓는다.
func wantRefusal(project, item string, want judge.GateWant, open judge.AskedOpen) error {
	switch want.Miss(open) {
	case judge.WantTurnGone:
		return &TurnChangedError{Project: project, Item: item, Expect: want.Turn, Turn: open.Turn}
	case judge.WantUnmarked:
		return &TurnChangedError{Project: project, Item: item, Expect: want.Turn, Turn: open.Turn, Unmarked: true}
	case judge.WantMarkGone:
		return &ReceiverChangedError{Project: project, Item: item, Expect: want.Mark, Mark: open.Mark, Turn: open.Turn}
	}
	return nil
}

// ReceiverChangedError 는 세대 조건(expect_mark)을 실은 finish 가 그 사이 넘겨졌거나(보드 · 대기열) 옮겨진 물은 세션을 만난 거절이다
// (409 receiver_changed). 확정 거절이다 - 넘기기 앞에 관문에 막혔던 옛 보고로 넘겨진 카드를 닫지 않는다. 아무것도 쓰기 전에 난다.
type ReceiverChangedError struct {
	Project, Item string
	Expect, Mark  int64 // 요청이 맡은 세대 · 지금 세대(물은 세션을 정한 기록 id)
	Turn          int64
}

func (e *ReceiverChangedError) Error() string { return e.Message() }

// Message 는 409 의 message 다.
func (e *ReceiverChangedError) Message() string {
	return fmt.Sprintf("카드 %s 의 받을 대화가 바뀌었다(넘김 · 이동) - 이 보고가 맡은 세대 %d, 지금 세대 %d", clip(e.Item, 200), e.Expect, e.Mark)
}

// Guidance 는 409 의 처방이다.
func (e *ReceiverChangedError) Guidance() string {
	return "이 보고는 받을 대화가 바뀌기 전의 것이라 카드를 닫지 않는다. 보고를 인계해 지금 받을 대화가 정한다."
}

// Current 는 409 의 current 다.
func (e *ReceiverChangedError) Current() any { return map[string]any{"turn": e.Turn, "mark": e.Mark} }

// askerGate 는 쓰기 op 의 물은 차례 관문을 이 Tx 안에서 잰다. 반드시 쓰기 잠금을 쥔 Tx 함수 안에서, 그 쓰기의 주체 · 세션 재인가 **뒤** ·
// 이벤트 예약 · 첫 쓰기 **앞**에서 부른다(DESIGN 「처리 자격 관문」의 순서 - 철회된 주체가 물은 세션의 current 를 보지 않게). 시계는
// 여기서(잠금 뒤) 읽는다 - 잠금을 기다리는 사이 유예가 지났으면 열린 쪽이 맞다. writerSession 은 그 쓰기의 세션 id 다(원장에 없으면 세션
// 없는 쓰기로 잰다), writerCC 는 그 요청이 밝힌 대화다(session_cc - 비면 밝히지 않음, judge.WriterOf). want 는 finish 의 차례 · 세대 조건이다(빈 값이면 없음 - 다른 쓰기는 빈 값).
//
// 거절은 넷이다: 조건(judge.GateWant.Miss)이 어긋나면 차례 다름 · 넘겨진 차례의 세대 없는 조건은 TurnChangedError, 세대 다름은
// ReceiverChangedError(모두 관문보다 먼저 - 확정 거절이 「아직 준비 안 됨」보다 앞선다), 판정이 Refuse 면 AskerOnlyError(넘겨받은 물은
// 세션이면 handed_off 꼴). 재료 읽기 실패도 오류다(쓰기 전체가 되감긴다 - 「없음」으로 접지 않는다). 입력과 판정을 돌려준다 - finish 는
// 그것으로 닫기 흔적이 남길 차례를 정하고(judge.CloseHeldTurn), pick 은 대기열(OpenNoAsker · OpenAskerGone)을 가른다.
func (s *Service) askerGate(ctx context.Context, t *store.Tx, op judge.GateOp, project, item, writerSession, writerCC string,
	want judge.GateWant) (judge.GateInput, judge.GateVerdict, error) {
	in, err := t.AskerGateInput(op, project, item, writerSession, writerCC, principalOf(ctx), s.now())
	if err != nil {
		return judge.GateInput{}, judge.GateVerdict{}, err
	}
	if err := wantRefusal(project, item, want, in.Open()); err != nil {
		return in, judge.GateVerdict{}, err
	}
	v := judge.AskerGate(in)
	if s.gateSeen != nil {
		s.gateSeen(in, v)
	}
	if v.Refused() {
		e := askerOnly(project, item, in, v)
		s.log.InfoContext(ctx, "물은 차례 관문이 거절했다(409 "+e.Code()+")",
			"op", string(op), "project", clip(project, 64), "item", clip(item, 64), "session", clip(writerSession, 64),
			"turn", in.Turn, "mark", in.Mark, "alive_until", e.AliveUntil.UTC().Format(model.StampLayout))
		return in, v, e
	}
	return in, v, nil
}
