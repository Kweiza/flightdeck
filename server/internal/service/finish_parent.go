package service

import (
	"context"
	"errors"
	"time"

	"github.com/kweiza/flightdeck/internal/auth"
	"github.com/kweiza/flightdeck/internal/judge"
	"github.com/kweiza/flightdeck/internal/model"
	"github.com/kweiza/flightdeck/internal/store"
)

// finish 가 후속에 거는 부모다(서브태스크). 파라미터는 없다: 후속의 부모는 늘 마무리하는 항목이고, 그 항목이 자식이면 판정
// (judge.PlanParent)이 그 뿌리로 편다 - 「자식의 followups 는 원래 부모의 자식」이 따로 코드 없이 나온다.
//
//   - 새로 만든 후속(via followup): 후속 저장점 안에서 INSERT **전에** Tx.PlanNewChildParent 로 판정하고, 받으면 INSERT 뒤
//     Tx.SetParent 로 쓴다(add 와 같은 두 걸음 - 판정의 정본은 SetParent 하나다).
//   - 이은 후속(via followup_link): 지금 부모가 없을 때만 붙인다(KeepParent - 같은 트랜잭션에서 읽은 값). 이미 부모가 있으면 덮지 않고
//     그대로 둔다 - 그대로 둔 것은 붙인 것으로 세지 않는다.
//
// ★ 건너뛰는 것은 부모 관계 판정의 업무 거절(*judge.ParentRefusal)뿐이다 - 그 후속의 부모만 빼고 후속 · 판단 · 종료는 그대로 간다(부수
//   쓰기의 거절이 본체를 되감지 않는다). 그중 child_after_parent 는 after_is_parent 다: 후속이 명시한 선행(after)이 부모가 될 카드를
//   가리키면 **명시한 선행이 이기고** 기본 부모를 건너뛴다. 주체 철회(auth.ErrActorGone) · 세션 관문 · DB 오류는 삼키지 않고 묶음
//   전체를 올린다 - 쓰는 쪽이 틀렸다는 뜻이라 후속 하나의 사정이 아니다. 그 거절(finishWriterRefused)로 선 마무리는 원장 변화가
//   종류 불문 0 이다(예약 이벤트도 버린다 - finish.go).
// ★ 이은 후속이 분류 때 본 카드가 아니면(옮겨지고 같은 좌표에 새 카드 - created_at 이 다르다) 부모를 쓰지 않고 건너뛴다
//   (link_target_changed). 남이 만든 부모 없는 카드에 이 마무리의 부모를 쓰지 않는다.
// ★ 건너뛰기 기록(item.followup_parent_skipped)은 같은 트랜잭션의 INSERT 다(새 후속은 그 저장점 안) - 되감기면 함께 사라진다.

// FollowupParentAfterIsParent 는 후속의 명시 선행이 기본 부모(마무리 항목, 또는 그 뿌리)를 가리켜 부모를 건너뛴 사유 코드다.
const FollowupParentAfterIsParent = "after_is_parent"

// FollowupParentLinkTargetChanged 는 이은 후속의 카드가 분류 때 본 카드가 아니라(같은 좌표에 다른 카드) 부모를 건너뛴 사유 코드다.
const FollowupParentLinkTargetChanged = "link_target_changed"

// FollowupParents 는 이 마무리가 후속에 건 부모의 결과다. 만든 후속도 이은 후속도 없으면 FinishResult 에 칸이 없다(nil).
type FollowupParents struct {
	// Parent 는 실제로 붙인 최종 부모다 - 마무리 항목, 그 항목이 자식이면 그 뿌리(펴짐). 하나도 안 붙였으면 nil.
	Parent *model.ItemRef `json:"parent,omitempty"`
	// FlattenedFrom 은 펴졌으면 마무리 항목이다(고른 부모와 다른 카드에 붙었다는 것을 응답이 말한다).
	FlattenedFrom *model.ItemRef `json:"flattened_from,omitempty"`
	// Changed 는 이번에 부모 칸을 실제로 바꾼 후속 수다(= len(Attached)). 그대로 둔 것 · 건너뛴 것은 안 센다.
	Changed  int             `json:"changed"`
	Attached []model.ItemRef `json:"attached,omitempty"`
	// Kept 는 이은 후속 가운데 이미 부모가 있어 그대로 둔 것이다(그 부모와 함께 - 붙인 것과 갈라 말한다).
	Kept []FollowupParentKept `json:"kept,omitempty"`
	// Skipped 는 부모 판정이 거절해 부모 없이 둔 후속이다(코드 · 사유).
	Skipped []FollowupParentSkip `json:"skipped,omitempty"`
}

// FollowupParentKept 는 이미 부모가 있어 그대로 둔 이은 후속이다.
type FollowupParentKept struct {
	Item   model.ItemRef `json:"item"`
	Parent model.ItemRef `json:"parent"`
}

// FollowupParentSkip 은 부모를 건너뛴 후속이다. Code 는 판정 표의 코드이고, child_after_parent 만 after_is_parent 로 바꿔 싣는다.
type FollowupParentSkip struct {
	Item   model.ItemRef `json:"item"`
	Code   string        `json:"code"`
	Reason string        `json:"reason"`
}

// followupParentError 는 후속 저장점 안에서 난 부모 쪽 오류(업무 거절이 아닌 것)다 - 저장점 밖에서 중복 흡수 갈래와 가르려고 감싼다.
type followupParentError struct{ Err error }

func (e *followupParentError) Error() string { return e.Err.Error() }
func (e *followupParentError) Unwrap() error { return e.Err }

// parentRefusalOf 는 부모 쓰기의 오류를 업무 거절과 그 밖으로 가른다(거절이면 (거절, nil), 그 밖은 (nil, 오류)).
func parentRefusalOf(err error) (*judge.ParentRefusal, error) {
	var r *judge.ParentRefusal
	if errors.As(err, &r) {
		return r, nil
	}
	return nil, err
}

// followupParentWrite 는 후속 child 의 기본 부모(마무리 항목) 쓰기 요청이다. 세션은 이 잠금 안에서 다시 잰 쓰는 쪽(requireWriter)의
// 것이다(원장에 없는 세션이면 비어 세션 관문을 안 탄다 - add 와 같다). at 은 마무리가 이미 읽은 시각이다 - 시계를 새로 읽지 않는다
// (Finish 가 시계를 읽는 자리는 분류와 트랜잭션 사이 하나이고, 시험이 그 자리를 경합 창으로 쓴다).
func followupParentWrite(ctx context.Context, in FinishInput, w writer, child model.ItemRef, via string, at time.Time) store.ParentWrite {
	return store.ParentWrite{Child: child, Parent: &model.ItemRef{Project: in.Project, Item: in.ItemID}, Via: via,
		Actor: store.Actor{Principal: principalOf(ctx)}, SessionID: w.session, SessionPermit: sessionPermit("finish"), At: at,
		KeepParent: via == viaFollowupLink}
}

const (
	viaFollowup     = "followup"
	viaFollowupLink = "followup_link"
)

// addFollowupWithParent 는 저장점 sp 안에서 후속 하나를 만들고 기본 부모를 건다. 부모 판정은 INSERT 전에 한다(쓰는 쪽 관문 거절이
// 후속을 반쯤 남기지 않게). 업무 거절이면 부모 없이 만들고 건너뛰기 기록을 **같은 저장점 안에** 넣는다(저장점이 되감기면 함께 사라진다).
// 부모 쪽 그 밖의 오류(건너뛰기 기록 실패 포함)는 followupParentError 로 감싼다.
// sessionID 는 기록의 세션이다(요청 세션 - 다른 후속 기록과 같다).
func addFollowupWithParent(sp *store.Tx, it model.Item, pw store.ParentWrite, sessionID string) (*store.ParentResult, *FollowupParentSkip, error) {
	_, err := sp.PlanNewChildParent(pw, it.After)
	refusal, err := parentRefusalOf(err)
	if err != nil {
		return nil, nil, &followupParentError{Err: err}
	}
	if err := sp.AddItem(it); err != nil {
		return nil, nil, err
	}
	var res store.ParentResult
	if refusal == nil {
		res, err = sp.SetParent(pw)
		if refusal, err = parentRefusalOf(err); err != nil {
			return nil, nil, &followupParentError{Err: err}
		}
	}
	if refusal != nil {
		skip := skipOfRefusal(pw.Child, refusal)
		if err := recordFollowupParentSkip(sp, sessionID, skip); err != nil {
			return nil, nil, &followupParentError{Err: err}
		}
		return nil, &skip, nil
	}
	return &res, nil, nil
}

// skipOfRefusal 은 부모 판정의 업무 거절을 응답 · 기록의 건너뛰기로 바꾼다(child_after_parent 만 after_is_parent 로).
func skipOfRefusal(child model.ItemRef, r *judge.ParentRefusal) FollowupParentSkip {
	code := r.Code
	if code == judge.CodeChildAfterParent {
		code = FollowupParentAfterIsParent
	}
	return FollowupParentSkip{Item: child, Code: code, Reason: r.Reason}
}

// linkTargetChangedSkip 은 이은 후속의 카드가 분류 때 본 카드가 아닌 건너뛰기다.
func linkTargetChangedSkip(child model.ItemRef) FollowupParentSkip {
	return FollowupParentSkip{Item: child, Code: FollowupParentLinkTargetChanged,
		Reason: "이을 카드가 분류 뒤 바뀌었다(같은 좌표에 다른 카드 - 만든 시각이 다르다) - 남의 카드에 부모를 쓰지 않는다"}
}

// recordFollowupParentSkip 은 건너뛰기 하나를 같은 트랜잭션(t 가 저장점이면 그 안)에 기록한다.
func recordFollowupParentSkip(t *store.Tx, sessionID string, sk FollowupParentSkip) error {
	return t.RecordFollowupParentSkipped(sk.Item, sessionID, sk.Code, clip(sk.Reason, 300)+" — 후속은 그대로 두고 부모만 건너뛴다")
}

// followupParentTally 는 한 마무리의 후속 부모 결과를 모은다.
type followupParentTally struct {
	out     FollowupParents
	touched bool // 만든 후속이나 이은 후속이 하나라도 있었다
}

// record 는 후속 child 하나의 결과를 싣는다(res 와 skip 중 하나). 순수하다 - 건너뛰기의 원장 기록은 그것을 정한 자리가 같은
// 트랜잭션에 이미 넣었다(recordFollowupParentSkip).
func (p *followupParentTally) record(child model.ItemRef, res *store.ParentResult, skip *FollowupParentSkip) {
	p.touched = true
	switch {
	case skip != nil:
		p.out.Skipped = append(p.out.Skipped, *skip)
	case res == nil:
	case res.Unchanged && res.Before != nil:
		p.out.Kept = append(p.out.Kept, FollowupParentKept{Item: child, Parent: *res.Before})
	case !res.Unchanged && res.After != nil:
		p.out.Attached = append(p.out.Attached, child)
		p.out.Changed = len(p.out.Attached)
		p.out.Parent, p.out.FlattenedFrom = res.After, res.FlattenedFrom
	}
}

// result 는 응답 칸이다 - 후속이 하나도 없던 마무리면 nil.
func (p *followupParentTally) result() *FollowupParents {
	if !p.touched {
		return nil
	}
	out := p.out
	return &out
}

// finishWriterRefused 는 마무리를 세운 오류가 **쓰기 전의 거절**인가다: 잠금 안 재인가(주체 철회 · 꺼짐 auth.ErrActorGone, 세션 몫
// *SessionForbiddenError, 잠금을 기다리는 동안 지워진 세션 NFSession)와 부모 쓰기의 쓰는 쪽 관문(*store.ParentGateError). 이것이면
// 마무리의 원장 변화는 종류 불문 0 이다(예약 이벤트 · 실패 이벤트도 없다 - finish.go). 그 밖의 실패(DB · 선점 · 저장점)는 시도 기록과
// item.finish.fail 을 그대로 남긴다.
func finishWriterRefused(err error) bool {
	var forbidden *SessionForbiddenError
	var gate *store.ParentGateError
	var nf *store.NotFoundError
	return errors.Is(err, auth.ErrActorGone) || errors.As(err, &forbidden) || errors.As(err, &gate) ||
		(errors.As(err, &nf) && nf.Kind == store.NFSession)
}

// finishLeavesNoTrace 는 마무리 트랜잭션의 실패 err 가 원장에 아무 자국도 안 남길 거절인가다: 쓰기 전의 거절(finishWriterRefused), 이미
// 닫힌 항목의 다시 닫기(store.ItemClosedError.Reclose - 앞 관문 뒤 · 잠금 전에 닫힌 경합), 물은 차례 관문의 거절(asker_only · handed_off ·
// turn_changed · receiver_changed - 판단 · 후속 · 닫힘 · 자원 반납 앞이다)이다. 예약 이벤트를 버리고 실패 계측도 안 남긴다.
func finishLeavesNoTrace(err error) bool {
	var closed *store.ItemClosedError
	var askerOnly *AskerOnlyError
	var turnChanged *TurnChangedError
	var receiverChanged *ReceiverChangedError
	return finishWriterRefused(err) || (errors.As(err, &closed) && closed.Reclose()) || errors.As(err, &askerOnly) ||
		errors.As(err, &turnChanged) || errors.As(err, &receiverChanged)
}

// refuseClosedFinish 는 이미 닫힌 항목 in.ItemID 의 마무리를 트랜잭션 앞에서 끊는다(409 item_closed - 쓰기 · 이벤트 0). 상태 칸 하나만
// 읽는다(store.ClosedItemRefusal). 이 관문은 판단 · 후속을 짓기 전에 끊는 앞당김이고 정본은 트랜잭션 안 종료 술어다 - 그래서 없는 항목과
// 조회 실패는 여기서 막지 않고 트랜잭션에 맡긴다(없음은 종료가 NFItem 을, 못 읽음은 같은 표를 잠금 안에서 다시 읽는 쪽이 낸다). 조회
// 실패를 「열림」으로 접어도 닫힌 항목을 다시 닫지 못한다 - 술어가 막고, 그 갈래도 자국 0 이다(finishLeavesNoTrace).
//
// ★ 차례 조건(ExpectTurn)을 실은 마무리는 닫힌 카드에서 409 turn_changed 다 - 닫힌 카드에는 열린 물은 차례가 없다(지금 차례 0). 잠금
// 안에서는 관문이 같은 판정(judge.TurnGone(expect, 0))을 종료 술어보다 먼저 내므로, 남이 잠금 전에 닫았든 이 읽기 전에 닫았든 다시 태우기는
// 같은 인계(「차례가 바뀌었다」)를 받는다. 세대 조건(ExpectMark)만 실은 마무리도 같다(judge.MarkGone(expect, 0) - 409 receiver_changed).
func (s *Service) refuseClosedFinish(ctx context.Context, in FinishInput) error {
	err := s.st.ClosedItemRefusal(ctx, in.Project, in.ItemID, in.Outcome)
	var closed *store.ItemClosedError
	switch {
	case errors.As(err, &closed) && judge.TurnGone(in.ExpectTurn, 0):
		return &TurnChangedError{Project: in.Project, Item: in.ItemID, Expect: in.ExpectTurn}
	case errors.As(err, &closed) && judge.MarkGone(in.ExpectMark, 0):
		return &ReceiverChangedError{Project: in.Project, Item: in.ItemID, Expect: in.ExpectMark}
	case errors.As(err, &closed):
		return err
	case err != nil && !errors.Is(err, store.ErrNotFound):
		s.log.WarnContext(ctx, "마무리 앞 관문: 항목 상태를 못 읽었다 - 트랜잭션 안 종료 술어에 맡긴다",
			"project", clip(in.Project, 64), "item", clip(in.ItemID, 64), "error", err.Error())
	}
	return nil
}
