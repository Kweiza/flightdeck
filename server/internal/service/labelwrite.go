package service

import (
	"context"
	"errors"

	"github.com/kweiza/flightdeck/internal/auth"
	"github.com/kweiza/flightdeck/internal/board"
	"github.com/kweiza/flightdeck/internal/judge"
	"github.com/kweiza/flightdeck/internal/model"
	"github.com/kweiza/flightdeck/internal/store"
)

// 꼬리표를 쓰는 자리 셋(SetLabels · AddItem · finish 의 후속 등록)이 같은 Tx 안에서 지나는 한 길이다.
//
// ★ 판정 · 기본값은 모두 쓰기 Tx(전역 쓰기 잠금) 안에서 다시 읽고 잰다(점검표 2). 게이트 · actOnSession 은 요청이 들어올 때의 값이고,
//   잠금을 기다리는 동안 기기 철회 · 계정 끄기 · 세션 지우기가 먼저 커밋될 수 있다 - 그 값으로 쓰면 이미 없는 주체가 담당자 · 띄운
//   세션으로 원장에 남는다. 거절은 Tx.LogEvent 보다 먼저라 행 · 이벤트 변화가 0 이다.

// CodeNoAssigneeAccount 는 사람 차례의 담당자로 정할 계정이 하나도 없다는 409 의 코드다. 「아직 준비 안 됨」 거절이라 멱등 기록에
// 남기지 않는다(api 의 KeepIdemResponse) - `fd admin bootstrap` 뒤 같은 키의 재시도가 새로 처리된다.
const CodeNoAssigneeAccount = "no_assignee_account"

// CodeAssigneeDisabled 는 담당자로 앉힐 계정이 꺼져 있다는 409 의 코드다(refuseDisabledAssignee). 계정을 되살리면 같은 요청이 서는
// 「아직 준비 안 됨」 거절이라 멱등 기록에 남기지 않는다(api 의 KeepIdemResponse).
const CodeAssigneeDisabled = "assignee_disabled"

// AssignRefusedError 는 담당자 쓰기가 지금 원장 상태 때문에 설 수 없다는 것이다(409). 아무것도 쓰기 전에 난다.
type AssignRefusedError struct {
	Code, Reason, Guidance string
}

func (e *AssignRefusedError) Error() string { return "담당자 거절: " + e.Reason }

// refuseDisabledAssignee 는 담당자로 앉힐 계정 a 가 꺼져 있으면 409 assignee_disabled 다. a 는 부르는 자리가 쓰기 Tx 안에서 다시 읽은
// 행이다. 담당자를 정하는 자리 - `fd assign` 의 대상, 사람 차례의 기본값(defaultAssignee) - 가 이 판정 하나만 거친다. guidance 는
// 그 자리에서 풀 길이다.
func refuseDisabledAssignee(a store.AccountRef, guidance string) error {
	if !a.Disabled {
		return nil
	}
	return &AssignRefusedError{Code: CodeAssigneeDisabled,
		Reason:   "담당자로 앉힐 계정 " + clip(a.Login, 64) + " 는 꺼져 있다 - 꺼진 계정에게 맡기지 않는다",
		Guidance: guidance}
}

// noAssigneeGuidance 는 담당자로 정할 계정이 없을 때(소유자 확정 기록이 없고 쓰는 주체가 담당자를 못 정한다) 그 원장에서 풀 길이다.
// 순수 함수다. admins 는 BootstrapAdmin 의 관문과 같은 관리자 수(Tx.AdminCount)다.
//
//   - 0: `fd admin bootstrap` 이 서고, 그 첫 관리자가 소유자 확정 기록을 남겨 기본 담당자가 된다.
//   - 그 밖(관리자는 있는데 소유자 기록이 없는 옛 원장): 부트스트랩은 거절된다(꺼진 관리자도 센다). 담당자를 정할 수 있는 관리자가
//     직접 정하고, 관리자가 모두 꺼졌으면 `fd admin recover` 가 되살린다.
func noAssigneeGuidance(admins int) string {
	if admins == 0 {
		return "`fd admin bootstrap --login <이름>` 으로 첫 관리자를 만든 뒤 다시 하라 - 그 계정이 소유자 기본 담당자가 된다."
	}
	return "관리자는 있는데 소유자 확정 기록이 없는 원장이라 `fd admin bootstrap` 은 거절된다 - 관리자가 `fd assign <항목> <로그인>` 으로 " +
		"담당자를 정하거나, status:human 꼬리표를 관리자 토큰으로 달아라(그 관리자가 담당자가 된다). 켜진 관리자가 없으면 서버 컨테이너 안의 " +
		"`fd admin recover <로그인>` 으로 되살린다."
}

// noAssigneeRefusal 은 사람 차례의 담당자로 정할 계정이 없다는 409 no_assignee_account 다. 안내는 이 Tx 에서 잰 관리자 수로 가른다.
func noAssigneeRefusal(t *store.Tx) error {
	admins, err := t.AdminCount()
	if err != nil {
		return err
	}
	return &AssignRefusedError{Code: CodeNoAssigneeAccount,
		Reason:   "사람 차례(status:human)에는 담당자가 있어야 하는데 담당자로 정할 계정이 없다",
		Guidance: noAssigneeGuidance(admins)}
}

// AssignForbiddenError 는 CanAssign 의 거절이다(403). 아무것도 쓰기 전에 난다.
type AssignForbiddenError struct{ Reason string }

func (e *AssignForbiddenError) Error() string { return "assign 거절: " + e.Reason }

// writer 는 쓰기 Tx 안에서 다시 잰 지금 주체와 세션이다.
type writer struct {
	p       auth.Principal
	session string // 원장에 있는 세션일 때만(띄운 세션 칸에 쓸 수 있는 값)
}

// writeProbe 는 쓰기 Tx 앞(잠금 밖)에서 본 세션의 있음이다 - probeWriter 가 짓고 requireWriter 가 받는다.
//
// ★ 전환 단계 주체는 원장에 없는 세션 id 로도 쓴다(옛 클라이언트, store 의 AddItem). 그 「처음부터 미등록」과, 잠금 밖에서 있던
// 세션이 잠금을 기다리는 동안 지워진 「확인 뒤 지워짐」은 다른 입력이다 - 뒤의 것을 출처 · 띄운 세션 칸이 빈 성공으로 접으면
// 지워진 세션의 쓰기가 원장에 남는다. 그래서 잠금 앞에서 한 번 보고(seen), 잠금 안에서 다시 봐 없어졌으면 404 다.
type writeProbe struct {
	sessionID string
	seen      bool // 잠금 앞에서 원장에 있었다(전환 단계 주체 · 서버 안 호출만 잰다 - 기기 주체는 잠금 안에서 늘 404 다)
}

// probeWriter 는 쓰기 Tx 앞에서 세션의 있음을 본다. 읽기만 한다. add · label · finish 가 세션을 **처음 보는 자리**(워크스페이스 관문
// GateTargetProject 앞)에서 부르고 그 값을 쓰기 Tx 까지 넘긴다 - 관문도 세션을 읽으므로, 그 뒤에 다시 재면 관문과 재기 사이에 지워진
// 세션이 「처음부터 미등록」으로 보인다.
func (s *Service) probeWriter(ctx context.Context, sessionID string) (writeProbe, error) {
	pr := writeProbe{sessionID: sessionID}
	if sessionID == "" || principalOf(ctx).Kind == auth.KindDevice {
		return pr, nil
	}
	_, err := s.st.GetSession(ctx, sessionID)
	switch {
	case err == nil:
		pr.seen = true
	case !errors.Is(err, store.ErrNotFound):
		return pr, err
	}
	return pr, nil
}

// requireWriter 는 쓰기 Tx 안에서 주체와 세션을 다시 잰다(add · label · finish 후속의 맨 앞).
//
//   - 주체: t.RequireActor - 계정이 꺼졌거나 기기 토큰이 철회 · 교체됐으면 auth.ErrActorGone(401).
//   - 세션(기기 토큰): 다시 읽는다. 게이트 앞의 actOnSession 이 있다고 본 세션이 그사이 지워졌으면 404 다 - 띄운 세션 칸 · 출처 칸을
//     NULL 로 바꿔 쓰지 않는다(「명시했지만 없음」은 「생략」이 아니다). 세션의 기기도 다시 잰다(CanActOnSession).
//   - 세션(전환 단계 주체 · 서버 안 호출): 처음부터 원장에 없던 세션 id 는 옛 동작 그대로 출처 · 띄운 세션 칸이 비는 것뿐이다(옛
//     클라이언트가 아직 원장에 없는 세션 id 로 쓴다, store 의 AddItem). 잠금 앞에서 있던(pr.seen) 세션이 지금 없으면 404 다.
func (s *Service) requireWriter(ctx context.Context, t *store.Tx, pr writeProbe) (writer, error) {
	return s.requireWriterAs(ctx, t, pr, "label")
}

// requireWriterAs 는 requireWriter 와 같되 세션 몫 거절 문구의 동사(what)를 부른 쪽이 정한다(finish 는 "finish").
func (s *Service) requireWriterAs(ctx context.Context, t *store.Tx, pr writeProbe, what string) (writer, error) {
	sessionID := pr.sessionID
	now, err := t.RequireActor(store.Actor{Principal: principalOf(ctx)}, s.now())
	if err != nil {
		return writer{}, err
	}
	w := writer{p: now}
	if sessionID == "" {
		return w, nil
	}
	if now.Kind == auth.KindDevice {
		sess, err := t.GetSession(sessionID)
		if err != nil {
			return writer{}, err // 없음은 store 의 NotFound(404) 그대로다
		}
		if v := CanActOnSession(now, sess); !v.OK {
			return writer{}, &SessionForbiddenError{What: what, SessionID: sessionID, Reason: v.Reason}
		}
		w.session = sessionID
		return w, nil
	}
	known, err := t.SessionKnown(sessionID)
	if err != nil {
		return writer{}, err
	}
	switch {
	case known:
		w.session = sessionID
	case pr.seen:
		return writer{}, &store.NotFoundError{Kind: store.NFSession, ID: sessionID} // 잠금을 기다리는 동안 지워졌다
	}
	return w, nil
}

// planLabelWrite 는 지금 꼬리표 cur · 담당자 curAssignee 위에 더하기 · 빼기를 얹은 쓰기 한 번이다. 같은 Tx 안에서 부른다.
//
//   - 이름: 옛 이름은 새 이름으로, 사람 셋은 하나만(judge.PlanHumanLabels). 서로 다른 사람 상태를 함께 더하면 거절(400).
//   - 담당자 기본값: 쓴 뒤 사람 차례(status:human)인데 담당자가 비면 채운다(V3). 이미 있으면 덮지 않고, 사람 차례를 떼도 그대로 둔다.
//     누구로: DefaultAssignee(이 Tx 에서 다시 잰 주체, 이 Tx 스냅숏의 소유자) - CanAssign 이 통과하는 주체(관리자 · 소유자 계정)는
//     자기 계정, 그 밖(회원 · 공용 토큰 · 무인증 · 서버 안 호출)은 소유자 계정이다. 정할 계정이 없거나(no_assignee_account) 정한
//     계정이 꺼져 있으면(assignee_disabled) AssignRefusedError(409, 원장 변화 0) - defaultAssignee.
//   - 띄운 세션: 더하기에 status:running 이 있고 지금 꼬리표에 그것이 없으며(이번 쓰기가 새로 단다) 쓰기를 부른 세션이 원장에 있으면 그
//     세션. 이미 running 인 카드에 다시 더하면 칸을 안 바꾼다 - 남의 다중 카드 띄우기가 뒤 카드에서 거절돼 작업자가 안 떠도, 앞 카드의
//     띄운 대화(물은 차례의 대변 · 무인 작업자가 물으면 답을 받는 대화)가 실제로 띄운 쪽에서 바뀌지 않게. 세션 없는 더하기는 칸을
//     안 바꾸고, status:running 을 떼도 그대로 둔다(그 카드의 답을 띄운 세션이 받는다).
func planLabelWrite(t *store.Tx, w writer, cur []string, curAssignee string, add, rm []string) (store.LabelWrite, error) {
	add2, rm2, err := judge.PlanHumanLabels(add, rm)
	if err != nil {
		var conflict *judge.HumanConflictError
		if errors.As(err, &conflict) {
			return store.LabelWrite{}, &RefusedError{What: "label", Reason: conflict.Error(),
				Guidance: "사람 상태(status:human · human-done · human-ask)는 한 번에 하나만 더해라 - 더하면 나머지는 서버가 뺀다."}
		}
		return store.LabelWrite{}, err
	}
	out := store.LabelWrite{Labels: judge.ApplyLabels(cur, add2, rm2), Note: map[string]any{}}
	if judge.NeedsAssignee(out.Labels, curAssignee) {
		a, err := defaultAssignee(t, w.p)
		if err != nil {
			return store.LabelWrite{}, err
		}
		out.Assignee = &a
		out.Note["assignee_default"] = a
	}
	if w.session != "" && judge.HasLabel(add2, judge.StatusRunning) && !judge.HasLabel(cur, judge.StatusRunning) {
		sess := w.session
		out.DispatchedBy = &sess
		out.Note["dispatched_by"] = sess
	}
	return out, nil
}

// disabledOwnerGuidance 는 기본 담당자(소유자 계정)가 꺼져 있을 때 풀 길이다.
const disabledOwnerGuidance = "소유자 계정을 되살리거나(관리 화면의 켜기), 관리자가 `fd assign <항목> <로그인>` 으로 담당자를 정하라."

// defaultAssignee 는 사람 차례의 담당자 기본값이다(planLabelWrite 머리말). 정할 계정이 없으면 409 no_assignee_account(noAssigneeRefusal),
// 정한 계정을 이 Tx 에서 다시 읽어 꺼져 있으면 409 assignee_disabled(refuseDisabledAssignee - `fd assign` 과 같은 판정)다. 관리자 ·
// 소유자 주체의 자기 계정은 RequireActor 를 지나 늘 켜져 있으니, 실제로 걸리는 것은 꺼진 소유자 계정이다.
func defaultAssignee(t *store.Tx, p auth.Principal) (string, error) {
	owner, err := t.OwnerAccount()
	if err != nil {
		return "", err
	}
	a := DefaultAssignee(p, owner)
	if a == "" {
		return "", noAssigneeRefusal(t)
	}
	ref, err := t.AccountByID(a)
	if err != nil {
		return "", err
	}
	if err := refuseDisabledAssignee(ref, disabledOwnerGuidance); err != nil {
		return "", err
	}
	return a, nil
}

// labelItem 은 쓰기 Tx 안에서 새 항목의 꼬리표 · 담당자 · 띄운 세션을 정한다(AddItem · 후속 등록). 받은 꼬리표는 더하기로 읽는다.
func labelItem(t *store.Tx, w writer, it *model.Item) error {
	lw, err := planLabelWrite(t, w, nil, it.Assignee, it.Labels, nil)
	if err != nil {
		return err
	}
	it.Labels = lw.Labels
	if lw.Assignee != nil {
		it.Assignee = *lw.Assignee
	}
	if lw.DispatchedBy != nil {
		it.DispatchedBy = *lw.DispatchedBy
	}
	return nil
}

// TurnEntered 는 등록 응답의 turn 칸 값이다: 결정 칸이 있는 새 카드가 사람 차례(status:human)로 들었다(admitDecisionTurn).
const TurnEntered = "entered"

// hasDecision 은 본문에 보드가 결정으로 읽는 덩이가 있는가다. 순수 함수다. 지은 본문(카드 규약 관문을 지난 것)으로 잰다 - 손으로 새로 쓴
// 결정은 그 관문이 거절하므로, 새 카드에서는 decision 칸으로 지은 덩이다. 「결정인가」는 보드가 그릴 때 쓰는 판정 하나(board.DecisionSpan)다.
func hasDecision(body string) bool {
	_, _, ok := board.DecisionSpan(body)
	return ok
}

// admitDecisionTurn 은 새 항목이 결정 칸 카드면 사람 차례로 들인다(judge.DecisionTurnLabels). 문 둘 - add(addItem) · finish 의 후속 등록 -
// 이 labelItem **앞**에서 부른다: 그래야 담당자 기본값 · 띄운 세션이 같은 꼬리표 계획에서 정해지고, 진입 기록이 등록과 같은 Tx 에 남는다
// (store 의 AddItem). 계획 뒤에 더하면 담당자 없는 status:human 이 생긴다. amend 는 꼬리표를 안 쓰는 문이라 부르지 않는다.
func admitDecisionTurn(it *model.Item) {
	it.Labels = judge.DecisionTurnLabels(it.Labels, hasDecision(it.Body))
}

// decisionTurnOf 는 꼬리표 계획을 지난 새 항목의 turn 칸이다: 결정 칸이 있고 사람 차례(status:human)면 TurnEntered, 아니면 빈 글이다.
// 모델이 status:human(옛 status:owner)을 함께 줘도 같은 값이다(멱등). 순수 함수다.
func decisionTurnOf(it model.Item) string {
	if judge.InHumanTurn(it.Labels) && hasDecision(it.Body) {
		return TurnEntered
	}
	return ""
}

// labelRefusal 은 labelItem 의 오류가 그 항목만의 거절 - 담당자로 정할 계정이 없거나 꺼져 있다(AssignRefusedError) · 서로 다른 사람 상태를 함께
// 더했다(RefusedError) - 이면 그 사유다. finish 가 그 후속만 건너뛰는 갈래를 고른다(저장층 실패는 거짓).
func labelRefusal(err error) (string, bool) {
	var refused *AssignRefusedError
	var conflict *RefusedError
	if errors.As(err, &refused) || errors.As(err, &conflict) {
		return err.Error(), true
	}
	return "", false
}

// refusedBeforeWrite 는 그 오류가 쓰기 전의 거절(주체 · 세션 재판정 · 담당자 판정 · 부모 판정과 그 쓰는 쪽 관문)인가다 - 거절이면 실패
// 이벤트도 남기지 않는다(원장 변화 0). 부모 판정 거절은 원장 상태(부모가 아직 없음 · 이미 자식 있음 …)에 기댄 것이라 실패로 세면
// 부모를 만든 뒤 같은 요청이 서는 정상 흐름이 실패 계측에 쌓인다.
func refusedBeforeWrite(err error) bool {
	var forbidden *SessionForbiddenError
	var refused *AssignRefusedError
	var conflict *RefusedError
	var nf *store.NotFoundError
	var parent *judge.ParentRefusal
	var gate *store.ParentGateError
	var card *CardConventionError
	var composed *CardComposeError
	return errors.As(err, &card) || errors.As(err, &composed) || errors.Is(err, auth.ErrActorGone) || errors.As(err, &forbidden) || errors.As(err, &refused) ||
		errors.As(err, &conflict) || (errors.As(err, &nf) && nf.Kind == store.NFSession) ||
		errors.As(err, &parent) || errors.As(err, &gate)
}
