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

// 물은 차례 관문의 서비스 자리 - 새 선점(pickExplicit) · finish · 사람 상태 꼬리표(SetLabels)가 각자의 쓰기 Tx 안에서 이 하나를 부른다
// (DESIGN 「처리 자격 관문」). 판정은 judge.AskerGate 하나, 재료 읽기는 store 의 AskerGateInput 하나다.
//
// ★ 지금 판은 그림자다: 판정만 하고, 거절 판정이면 그 쓰기가 받을 409 의 문구를 로그 한 줄로 남긴 뒤 쓰기는 그대로 간다. 관측
// (conversation_seen)이 쌓인 뒤 켜는 판에서 같은 자리가 AskerOnlyError 를 돌려준다 - 판정 · 문구 · 재료는 지금 것 그대로다.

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

// askerGate 는 쓰기 op 의 물은 차례 관문을 이 Tx 안에서 잰다. 반드시 쓰기 잠금을 쥔 Tx 함수 안에서, 그 쓰기의 이벤트 예약 · 첫 쓰기
// **앞**에서 부른다. 시계는 여기서(잠금 뒤) 읽는다 - 잠금을 기다리는 사이 유예가 지났으면 열린 쪽이 맞다. writerSession 은 그 쓰기의
// 세션 id 다(원장에 없으면 세션 없는 쓰기로 잰다).
//
// 재료 읽기 실패는 오류다(쓰기 전체가 되감긴다 - 「없음」으로 접지 않는다). 거절 판정은 지금 판에서 로그 한 줄이고 오류가 아니다(그림자).
// 입력과 판정을 돌려준다 - finish 는 그것으로 닫기 흔적이 남길 차례를 정한다(judge.CloseHeldTurn).
func (s *Service) askerGate(ctx context.Context, t *store.Tx, op judge.GateOp, project, item, writerSession string) (judge.GateInput,
	judge.GateVerdict, error) {
	in, err := t.AskerGateInput(op, project, item, writerSession, principalOf(ctx), s.now())
	if err != nil {
		return judge.GateInput{}, judge.GateVerdict{}, err
	}
	v := judge.AskerGate(in)
	if s.gateSeen != nil {
		s.gateSeen(in, v)
	}
	if v.Refused() {
		e := askerOnly(project, item, in, v)
		s.log.InfoContext(ctx, "물은 차례 관문(그림자) - 켜는 판에서는 이 쓰기가 409 asker_only 다",
			"op", string(op), "project", clip(project, 64), "item", clip(item, 64), "session", clip(writerSession, 64),
			"turn", in.Turn, "alive_until", e.AliveUntil.UTC().Format(model.StampLayout), "message", e.Message())
	}
	return in, v, nil
}
