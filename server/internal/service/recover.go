package service

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/kweiza/flightdeck/internal/auth"
	"github.com/kweiza/flightdeck/internal/judge"
	"github.com/kweiza/flightdeck/internal/model"
	"github.com/kweiza/flightdeck/internal/store"
)

// 사람의 회수 셋 - 선점 회수(Reclaim) · 줄 행 회수(ReleaseLane) · 항목 폐기(DropItem) - 의 공통 몫이다. 서버 보드의 /ui/reclaim ·
// /ui/lane-release · /ui/drop 이 부르고, REST · CLI 의 회수 둘(ReclaimClaim · ReleaseLaneRow)도 같은 본체를 기대값 · 키 없이 부른다.
//
// ★ 화면이 본 상태(Expected*)는 쓰기 잠금 안의 지금과 맞댄다. 다르면 아무것도 쓰기 전 - 시도 예약 이벤트도 남기기 전 - 에 409 와 지금
//   상태(RecoverConflictError.Current)를 낸다. 사람은 본 것을 보고 판정했다: 그 사이 바뀌었으면(재선점 · 줄 행 빠짐 · finish) 그
//   판정으로 지금 것을 풀지 않는다.
// ★ 판정 순서는 셋이 같다(한 규칙): ① 잠금 밖 빠른 판정(AuthorizeReclaim - 화면은 본문의 본 대상, REST · CLI 는 서버가 관측한 대상)
//   ② 쓰기 Tx 에서 지금 주체를 다시 읽는다(t.RequireActor - 잠금을 기다리는 사이 꺼짐 · 로그아웃이면 401) ③ 같은 키의 첫 응답이 있으면
//   **그 응답의 대상**(처음 회수한 점유자 · 행의 세션)으로 authorizeReclaimTx 를 지나야 재생한다 - 그 사이 남이 다시 잡았어도 같은 키는 첫
//   응답이고, 강등 뒤에는 403 이다 ④ 처음이면 잠금 안 실제 대상과 본 상태를 대조(409) → 실제 대상으로 authorizeReclaimTx(403) → 예약 ·
//   쓰기 · 봉인. 거절(400 · 401 · 403 · 409 · 명시한 줄 행 없음 404)은 원장 변화 0 이다.
// ★ 멱등은 업무 트랜잭션이 정본이다(TxIdem - 사람 동작 · 카드 부모와 같은 꼴). 회수의 둘째 호출은 「이미 없다」로 거절되므로, 결과
//   모름 뒤 같은 키의 재시도가 메모리 표를 잃은 서버에서 **성공을 실패로** 받는다. 첫 응답 · 쓰기 · 기록이 한 Tx 라 재기동 틈에도 같은
//   키는 첫 응답이다. 화면의 기록 키는 api 가 옛 판이 찾지 않는 이름 공간에 둔다(api 의 BoardIdemKey).
// ★ 사유는 입구에서 한 번 다듬는다(normalizeRecoverReason - 원문 바이트 상한 · 앞뒤 공백). 검사와 저장이 같은 값을 쓴다.

// 회수 셋의 409 · 400 코드다.
const (
	CodeClaimChanged   = "claim_changed"    // 본 선점(점유 세션 · 선점 시각)이 지금과 다르다
	CodeLaneRowChanged = "lane_row_changed" // 본 줄 행(세션 · 점유)이 지금과 다르다 - 줄에서 빠진 행은 409 가 아니라 404(NFLiveLandingRow)
	CodeItemChanged    = "item_changed"     // 본 항목(상태 · 점유 세션)이 지금과 다르다
	CodeReasonEmpty    = "reason_empty"
	CodeReasonShort    = "reason_short"
	CodeReasonLong     = "reason_long"
	CodeBadState       = "bad_state" // 닫힌 항목은 폐기하지 않는다
)

// 사유의 길이 규칙(룬)이다. 옛 화면의 회수 · 폐기 폼 규칙 그대로다 - 한 글자짜리 사유는 나중에 되짚을 수 없고, 서사는 note 의 몫이다.
const (
	RecoverReasonMin = 4
	RecoverReasonMax = 2000
)

// RecoverBadRequestError 는 회수 요청 자체가 틀렸다는 400 이다(원장을 읽기 전).
type RecoverBadRequestError struct{ Code, Reason, Guidance string }

func (e *RecoverBadRequestError) Error() string { return "거절: " + e.Reason }

// RecoverConflictError 는 화면이 본 상태가 잠금 안의 지금과 다르다는 409 다. Current 는 지금 상태다 - 잠금 밖 빠른 판정(본 대상)을 지난
// 주체에게만 낸다(지금 점유자 · 행의 세션은 진행 화면이 이미 보이는 것이다).
type RecoverConflictError struct {
	Code, Reason, Guidance string
	Current                any
}

func (e *RecoverConflictError) Error() string { return "거절: " + e.Reason }

// CheckRecoverReason 은 화면 회수 셋의 사유 규칙이다. 순수 함수다. 길이는 받은 원문(앞뒤 공백 걷음)의 룬으로 잰다.
func CheckRecoverReason(reason string) error {
	n := len([]rune(strings.TrimSpace(reason)))
	switch {
	case n == 0:
		return &RecoverBadRequestError{Code: CodeReasonEmpty, Reason: "사유가 비었다", Guidance: "사유 없는 회수 · 폐기는 나중에 되짚을 수 없다 - 무엇을 보고 했는지 적어라."}
	case n < RecoverReasonMin:
		return &RecoverBadRequestError{Code: CodeReasonShort, Reason: fmt.Sprintf("사유가 너무 짧다(최소 %d자)", RecoverReasonMin),
			Guidance: "무엇을 보고 왜 했는지가 이 기록의 존재 이유다."}
	case n > RecoverReasonMax:
		return &RecoverBadRequestError{Code: CodeReasonLong, Reason: fmt.Sprintf("사유가 너무 길다(최대 %d자)", RecoverReasonMax),
			Guidance: "서사는 note 로 남겨라."}
	}
	return nil
}

// quietRecoverRefusal 은 실패 이벤트(logFail)를 남기지 않는 거절이다 - 낡은 화면(409) · 멱등 키 충돌 · 회수 판정 거절 · 꼴 거절 · 지금
// 주체 없음(401) · 명시한 줄 행 없음(404 - 줄 행 회수는 그것을 예약 앞에서 잰다)은 아무것도 쓰기 전에 나고, 원장 변화가 0 이어야 한다(실패
// 계측도 원장 쓰기다).
func quietRecoverRefusal(err error) bool {
	var conflict *RecoverConflictError
	var act *HumanActConflictError
	var forbidden *ReclaimForbiddenError
	var bad *RecoverBadRequestError
	var nf *store.NotFoundError
	return errors.As(err, &conflict) || errors.As(err, &act) || errors.As(err, &forbidden) || errors.As(err, &bad) ||
		errors.Is(err, auth.ErrActorGone) || (errors.As(err, &nf) && nf.Kind == store.NFLiveLandingRow)
}

// RecoverReasonMaxBytes 는 회수 셋 사유 원문의 바이트 상한이다 - 2000 룬(룬마다 최대 4 바이트)을 담고 남는다. 다듬기 전에 잰다: 앞뒤 공백을
// 본문 상한(1 MiB) 가까이 덧댄 요청이 다듬기 · 룬 세기까지 가지 않게.
const RecoverReasonMaxBytes = 8 << 10

// normalizeRecoverReason 은 회수 셋 입구의 사유 한 자리다: 원문 바이트 상한 · 자리표시(judge.PlaceholderReason)를 잰 뒤 앞뒤 공백을 걷은
// 값을 돌려준다. 부르는 쪽은 이 값으로만
// 검사(화면은 CheckRecoverReason, REST · CLI 는 비지 않음)하고 저장(판단 본문 · force_reason · close_reason)한다 - 검사는 다듬은 값,
// 저장은 원문이면 공백 덧대기로 2000 룬 상한을 넘긴 사유가 추가 전용 원장에 남는다.
func normalizeRecoverReason(raw string) (string, error) {
	if len(raw) > RecoverReasonMaxBytes {
		return "", &RecoverBadRequestError{Code: CodeReasonLong, Reason: fmt.Sprintf("사유 원문이 너무 길다(최대 %d 바이트)", RecoverReasonMaxBytes),
			Guidance: "서사는 note 로 남겨라."}
	}
	// 안내의 틀 명령(judge.ReclaimCommand · lane release 안내)을 사유만 안 고치고 친 것이다 - 자리표시(「…」 · <사유>)는 사유가 아니다. 빈
	// 사유와 같은 코드로 거절한다(무엇을 보고 했는지가 없는 것은 같다). 아무것도 쓰기 전이다.
	if judge.PlaceholderReason(raw) {
		return "", &RecoverBadRequestError{Code: CodeReasonEmpty, Reason: "사유가 안내의 자리표시 그대로다",
			Guidance: "자리표시(「…」 · <사유>)를 무엇을 보고 왜 하는지로 바꿔 다시 쳐라."}
	}
	return strings.TrimSpace(raw), nil
}

// ─────────────────────────────────────────────────────────────────────────────
// 항목 폐기
// ─────────────────────────────────────────────────────────────────────────────

// DropInput 은 항목 폐기 하나다. ExpectedState · ExpectedHolder · ExpectedSince 는 화면(카드 상세 한 스냅숏)이 본 항목 상태(open ·
// claimed)와 살아 있던 선점의 세션 · 선점 시각이다 - 선점이 없었으면 세션은 빈 글, 시각은 nil 이다(둘은 짝이다). 폐기는 화면만 하므로 늘
// 싣는다(생략 없음).
type DropInput struct {
	Project, ItemID, Reason       string
	ExpectedState, ExpectedHolder string
	ExpectedSince                 *time.Time
	Idem                          TxIdem
}

// DropResult 는 폐기의 결과다. Holder 는 함께 닫은 선점의 세션이다(없었으면 빈 글) - 같은 키의 재생은 이 세션으로 회수 판정을 다시 잰다.
type DropResult struct {
	Item       string `json:"item"`
	Holder     string `json:"holder"`
	JudgmentID string `json:"judgment_id"`
}

// DropNow 는 폐기 409 의 지금 상태다(선점이 없으면 Holder 가 비고 Since 가 nil).
type DropNow struct {
	State  string     `json:"state"`
	Holder string     `json:"holder"`
	Since  *time.Time `json:"since"`
}

// JudgeDropTarget 은 그 상태의 항목을 폐기해도 되는가다. 순수 함수다. 이미 끝난 항목을 다시 폐기하면 close_reason 이 덮이고 closed_at 이
// 오늘로 밀린다 - 이력이 조용히 거짓이 된다.
func JudgeDropTarget(state model.ItemState) error {
	switch state {
	case model.ItemOpen, model.ItemClaimed:
		return nil
	case model.ItemDone, model.ItemDropped:
		return &RecoverBadRequestError{Code: CodeBadState, Reason: fmt.Sprintf("이미 종료된 항목이다(state=%s) - 종료는 되돌리지 않는다", state)}
	}
	return &RecoverBadRequestError{Code: CodeBadState, Reason: fmt.Sprintf("모르는 항목 상태다(state=%q)", clip(string(state), 64))}
}

// DropObservation 은 폐기를 판정한 관측 또는 잠금 안의 지금이다: 항목 상태와 살아 있는 선점(세션 · 선점 시각 - 없으면 빈 글 · nil).
type DropObservation struct {
	State  model.ItemState
	Holder string
	Since  *time.Time
}

// JudgeDropObservation 은 폐기를 판정한 관측 saw 가 쓰기 잠금 안의 지금 now 와 같은가다. 순수 함수다.
//
// ★ 셋 다 본다. 점유자만 보면 본 점유자가 그 사이 finish 해 선점이 사라진 갈래가 「선점 없음」으로 지나고, 그 폐기가 방금 끝난 항목의
// done · 종료 사유를 dropped 로 덮는다. 상태만 보면 같은 claimed 인데 점유자가 바뀐 갈래(판정하지 않은 세션의 선점을 푼다)가 지난다.
// 시각을 안 보면 같은 세션이 놓았다 다시 잡은 **새 선점**까지 함께 닫는다(선점 회수와 같은 대조).
func JudgeDropObservation(saw, now DropObservation) (bool, string) {
	switch {
	case now.State != saw.State:
		return false, fmt.Sprintf("항목 상태가 폐기 직전에 바뀌었다(본 것 %s, 지금 %s)", saw.State, now.State)
	case now.Holder != saw.Holder:
		return false, fmt.Sprintf("선점이 폐기 직전에 바뀌었다(본 점유자 %q, 지금 %q)", clip(saw.Holder, 64), clip(now.Holder, 64))
	case (saw.Since == nil) != (now.Since == nil) || (saw.Since != nil && !saw.Since.Equal(*now.Since)):
		return false, fmt.Sprintf("선점이 폐기 직전에 놓였다 다시 잡혔다(점유자 %q, 본 선점 시각 %s, 지금 %s)", clip(now.Holder, 64),
			sinceText(saw.Since), sinceText(now.Since))
	}
	return true, ""
}

func sinceText(at *time.Time) string {
	if at == nil {
		return "없음"
	}
	return at.Format(time.RFC3339Nano)
}

// DropItem 은 항목 하나를 폐기한다. 사유는 close_reason · 함께 닫은 선점의 force_reason · 판단(decision) 셋에 남는다.
//
// 순서는 회수 셋의 한 규칙(파일 머리말)이다: 꼴(잠금 밖 - 사유 · 본 상태) → 본 점유자로 빠른 회수 판정 → 쓰기 Tx: 지금 주체 → 같은 키면 첫
// 응답의 점유자로 판정해 재생 → 본 상태 대조(어긋나면 409, 예약 앞) → 지금 점유자로 판정(403) → 시도 예약 → 선점 닫기 → 닫기(CloseItem -
// 마지막 자식이면 부모 차례) → 판단 → 첫 응답 봉인.
//
// 선점이 없는 카드의 폐기는 판정할 대상 세션이 없어 화면 쓰기를 지난 주체(그 프로젝트를 읽는 구성원) 누구나 한다 - 옛 대시보드의 폐기
// 규칙 그대로다(담당자를 보지 않는다). 선점이 있으면 그 세션을 회수하는 판정(CanReclaim)을 지나야 한다.
func (s *Service) DropItem(ctx context.Context, in DropInput) (TxOutcome[DropResult], error) {
	in.Project, in.ItemID = strings.TrimSpace(in.Project), strings.TrimSpace(in.ItemID)
	if in.Project == "" || in.ItemID == "" {
		return TxOutcome[DropResult]{}, &RefusedError{What: "item drop", Reason: "프로젝트나 항목 id 가 비었다"}
	}
	if len([]rune(in.ItemID)) > 200 {
		return TxOutcome[DropResult]{}, &RefusedError{What: "item drop", Reason: "항목 id 가 너무 길다(최대 200자)"}
	}
	reason, err := normalizeRecoverReason(in.Reason)
	if err != nil {
		return TxOutcome[DropResult]{}, err
	}
	if err := CheckRecoverReason(reason); err != nil {
		return TxOutcome[DropResult]{}, err
	}
	if in.ExpectedState == "" {
		return TxOutcome[DropResult]{}, &RecoverBadRequestError{Code: CodeExpectedMissing, Reason: "본 상태(expected_state)가 없다",
			Guidance: "화면이 본 항목 상태와 점유 세션을 실어라 - 본 것과 지금이 다르면 폐기하지 않는다."}
	}
	if (in.ExpectedHolder == "") != (in.ExpectedSince == nil) {
		return TxOutcome[DropResult]{}, &RecoverBadRequestError{Code: CodeExpectedMissing,
			Reason: "본 선점은 점유 세션(expected_holder)과 선점 시각(expected_since)을 함께 싣는다 - 선점이 없었으면 둘 다 비운다"}
	}
	saw := DropObservation{State: model.ItemState(in.ExpectedState), Holder: in.ExpectedHolder, Since: in.ExpectedSince}
	if err := JudgeDropTarget(saw.State); err != nil {
		return TxOutcome[DropResult]{}, err
	}
	if err := s.AuthorizeReclaim(ctx, saw.Holder, "item drop"); err != nil {
		return TxOutcome[DropResult]{}, err
	}
	if s.afterGate != nil {
		s.afterGate()
	}
	out, err := retakeTxIdem(func(attempt int) (TxOutcome[DropResult], error) {
		var out TxOutcome[DropResult]
		err := s.st.Tx(ctx, func(t *store.Tx) error {
			p, err := t.RequireActor(store.Actor{Principal: principalOf(ctx)}, s.now())
			if err != nil {
				return err
			}
			done, err := replayTxIdem(t, in.Idem, txIdemConflict(), &out)
			if err != nil {
				return err
			}
			if done { // 같은 키의 첫 응답 - 판정 대상은 첫 처리가 함께 닫은 선점의 점유자다
				return s.authorizeReclaimTx(ctx, t, p, out.Result.Holder, "item drop")
			}
			cur, err := t.GetItem(in.Project, in.ItemID)
			if err != nil {
				return err
			}
			now := DropObservation{State: cur.State}
			switch live, lerr := t.LiveClaim(in.Project, in.ItemID); {
			case lerr == nil:
				at := live.At
				now.Holder, now.Since = live.SessionID, &at
			case !errors.Is(lerr, store.ErrNotFound):
				return lerr
			}
			if ok, why := JudgeDropObservation(saw, now); !ok {
				return &RecoverConflictError{Code: CodeItemChanged, Reason: why, Guidance: "보드를 다시 보고 판정해라 - 같은 판정이면 다시 누르면 된다.",
					Current: DropNow{State: string(now.State), Holder: now.Holder, Since: now.Since}}
			}
			if err := s.authorizeReclaimTx(ctx, t, p, now.Holder, "item drop"); err != nil {
				return err
			}
			// 시도를 먼저 예약한다 - 아래가 통째로 죽어도 「누가 무엇을 폐기하려 했나」가 남는다(결과는 싣지 않는다).
			t.LogEvent("web.item.drop", in.Project, "", store.ActorPayload(p, "", map[string]any{"item": in.ItemID, "state": string(cur.State)}))
			// 선점을 닫는 쓰기를 닫기 **앞**에 둔다 - ForceReleaseClaim 은 claimed 인 항목을 open 으로 되돌리는 UPDATE 를 함께 친다.
			// 사유는 폐기 사유 그대로다(회수 경로와 같은 꼴 - force_reason 을 읽는 쪽이 접두를 벗기지 않게).
			claimLine := "선점: 폐기 시점에 살아 있는 선점이 없었다."
			switch err := t.ForceReleaseClaim(in.Project, in.ItemID, reason); {
			case err == nil:
				claimLine = fmt.Sprintf("선점: 살아 있던 선점(점유자 %s · 선점 시각 %s)을 이 폐기와 같은 트랜잭션에서 함께 닫았다. "+
					"사유는 claim.force_reason 에도 그대로 남았다.", now.Holder, sinceText(now.Since))
			case errors.Is(err, store.ErrNotFound): // 선점이 원래 없었다 - 열린 항목의 폐기가 가장 흔하다
			default:
				return err
			}
			if _, err := t.CloseItem(model.ItemRef{Project: in.Project, Item: in.ItemID}, model.ItemDropped, reason,
				store.Closer{Via: store.CloseViaWeb, Actor: p, At: s.now()}); err != nil {
				return err
			}
			// 본문에 항목 제목을 안 붙인다 - 원장 꼴의 제목(\x00 표기)이 관문에서 한 번 더 옮겨진다. 항목은 id 와 링크로 가리킨다. 그때 상태 ·
			// 점유자는 잠금 안에서 읽은 값이다.
			j, err := t.AddJudgment(model.Judgment{
				Project: in.Project, Kind: model.JudgmentDecision,
				Title: "항목 폐기: " + in.ItemID,
				Body: fmt.Sprintf("서버 보드에서 항목을 폐기했다.\n항목: %s\n그때 상태: %s\n사유: %s\n%s\n%s",
					in.ItemID, now.State, OneLine(reason), claimLine, ActorLine(p, "")),
				Links: []model.JudgmentLink{{TargetKind: "item", TargetID: in.ItemID}},
			})
			if err != nil {
				return err
			}
			return sealTxIdem(s, t, in.Idem, attempt, http.StatusOK, DropResult{Item: in.ItemID, Holder: now.Holder, JudgmentID: j.ID}, &out)
		})
		return out, err
	})
	if err != nil {
		if !quietRecoverRefusal(err) {
			s.logFail(ctx, "web.item.drop", in.Project, "", err, failAbout{Item: in.ItemID})
			s.log.ErrorContext(ctx, "항목 폐기 실패", "project", clip(in.Project, 64), "item", clip(in.ItemID, 64), "error", err.Error())
		}
		return TxOutcome[DropResult]{}, err
	}
	s.log.InfoContext(ctx, "항목 폐기", "project", clip(in.Project, 64), "item", clip(in.ItemID, 64), "replayed", out.Replayed)
	return out, nil
}
