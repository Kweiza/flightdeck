package service

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"

	"github.com/kweiza/flightdeck/internal/auth"
	"github.com/kweiza/flightdeck/internal/model"
	"github.com/kweiza/flightdeck/internal/store"
)

// 사람의 회수 셋 - 선점 회수(Reclaim) · 줄 행 회수(ReleaseLane) · 항목 폐기(DropItem) - 의 공통 몫이다. 서버 보드의 /ui/reclaim ·
// /ui/lane-release · /ui/drop 이 부르고, REST · CLI 의 회수 둘(ReclaimClaim · ReleaseLaneRow)도 같은 본체를 기대값 · 키 없이 부른다.
//
// ★ 화면이 본 상태(Expected*)는 쓰기 잠금 안의 지금과 맞댄다. 다르면 아무것도 쓰기 전 - 시도 예약 이벤트도 남기기 전 - 에 409 와 지금
//   상태(RecoverConflictError.Current)를 낸다. 사람은 본 것을 보고 판정했다: 그 사이 바뀌었으면(재선점 · 줄 행 빠짐 · finish) 그
//   판정으로 지금 것을 풀지 않는다.
// ★ 멱등은 업무 트랜잭션이 정본이다(TxIdem - 사람 동작 · 카드 부모와 같은 꼴). 회수의 둘째 호출은 「이미 없다」로 거절되므로, 결과
//   모름 뒤 같은 키의 재시도가 메모리 표를 잃은 서버에서 **성공을 실패로** 받는다. 첫 응답 · 쓰기 · 기록이 한 Tx 라 재기동 틈에도 같은
//   키는 첫 응답이다. 재생도 지금 주체로 회수 판정(AuthorizeReclaim)을 지난다 - 선점 · 줄 회수는 Tx 뒤 첫 응답의 대상 세션으로 다시 재고,
//   폐기는 Tx 앞에서 본문의 본 점유자로 늘 잰다(재생은 본문이 같고 첫 처리는 그 점유자일 때만 닫았으니 같은 값이다).

// 회수 셋의 409 · 400 코드다.
const (
	CodeClaimChanged   = "claim_changed"    // 본 선점(점유 세션 · 선점 시각)이 지금과 다르다
	CodeLaneRowChanged = "lane_row_changed" // 본 줄 행(세션 · 점유)이 지금과 다르다 - 빠졌으면 current.live 거짓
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

// RecoverConflictError 는 화면이 본 상태가 잠금 안의 지금과 다르다는 409 다. Current 는 지금 상태다 - 회수 판정을 지난 뒤에만 싣는다.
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

// quietRecoverRefusal 은 실패 이벤트(logFail)를 남기지 않는 거절이다 - 낡은 화면(409) · 멱등 키 충돌 · 회수 판정 거절은 아무것도 쓰기
// 전에 나고, 원장 변화가 0 이어야 한다(실패 계측도 원장 쓰기다).
func quietRecoverRefusal(err error) bool {
	var conflict *RecoverConflictError
	var act *HumanActConflictError
	var forbidden *ReclaimForbiddenError
	var bad *RecoverBadRequestError
	return errors.As(err, &conflict) || errors.As(err, &act) || errors.As(err, &forbidden) || errors.As(err, &bad)
}

// ─────────────────────────────────────────────────────────────────────────────
// 항목 폐기
// ─────────────────────────────────────────────────────────────────────────────

// DropInput 은 항목 폐기 하나다. ExpectedState · ExpectedHolder 는 화면이 본 항목 상태(open · claimed)와 살아 있던 선점의 세션(없으면 빈
// 글)이다 - 폐기는 화면만 하므로 늘 싣는다(생략 없음).
type DropInput struct {
	Project, ItemID, Reason       string
	ExpectedState, ExpectedHolder string
	Idem                          TxIdem
}

// DropResult 는 폐기의 결과다. Holder 는 함께 닫은 선점의 세션이다(없었으면 빈 글).
type DropResult struct {
	Item       string `json:"item"`
	Holder     string `json:"holder"`
	JudgmentID string `json:"judgment_id"`
}

// DropNow 는 폐기 409 의 지금 상태다.
type DropNow struct {
	State  string `json:"state"`
	Holder string `json:"holder"`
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

// JudgeDropObservation 은 폐기를 판정한 관측(본 상태 saw · 본 점유자 sawHolder)이 쓰기 잠금 안의 지금과 같은가다. 순수 함수다.
//
// ★ 둘 다 본다. 점유자만 보면 본 점유자가 그 사이 finish 해 선점이 사라진 갈래가 「선점 없음」으로 지나고, 그 폐기가 방금 끝난 항목의
// done · 종료 사유를 dropped 로 덮는다. 상태만 보면 같은 claimed 인데 점유자가 바뀐 갈래(판정하지 않은 세션의 선점을 푼다)가 지난다.
func JudgeDropObservation(saw model.ItemState, sawHolder string, now model.ItemState, nowHolder string) (bool, string) {
	switch {
	case now != saw:
		return false, fmt.Sprintf("항목 상태가 폐기 직전에 바뀌었다(본 것 %s, 지금 %s)", saw, now)
	case nowHolder != sawHolder:
		return false, fmt.Sprintf("선점이 폐기 직전에 바뀌었다(본 점유자 %q, 지금 %q)", clip(sawHolder, 64), clip(nowHolder, 64))
	}
	return true, ""
}

// DropItem 은 항목 하나를 폐기한다. 사유는 close_reason · 함께 닫은 선점의 force_reason · 판단(decision) 셋에 남는다.
//
// 순서: 꼴(잠금 밖) → 회수 판정(본 점유자로 - 폐기는 남의 선점을 함께 닫는 사람 동작이라 회수와 같은 판정, 거절은 이벤트 0) → 쓰기 Tx:
// 같은 키면 재생 → 본 상태 대조(어긋나면 409, 예약 앞) → 시도 예약 → 선점 닫기 → 닫기(CloseItem - 마지막 자식이면 부모 차례) → 판단 →
// 첫 응답 봉인.
func (s *Service) DropItem(ctx context.Context, in DropInput) (TxOutcome[DropResult], error) {
	in.Project, in.ItemID = strings.TrimSpace(in.Project), strings.TrimSpace(in.ItemID)
	if in.Project == "" || in.ItemID == "" {
		return TxOutcome[DropResult]{}, &RefusedError{What: "item drop", Reason: "프로젝트나 항목 id 가 비었다"}
	}
	if len([]rune(in.ItemID)) > 200 {
		return TxOutcome[DropResult]{}, &RefusedError{What: "item drop", Reason: "항목 id 가 너무 길다(최대 200자)"}
	}
	if strings.TrimSpace(in.Reason) == "" {
		return TxOutcome[DropResult]{}, &RefusedError{What: "item drop", Reason: "폐기 사유가 비었다"}
	}
	if in.ExpectedState == "" {
		return TxOutcome[DropResult]{}, &RecoverBadRequestError{Code: CodeExpectedMissing, Reason: "본 상태(expected_state)가 없다",
			Guidance: "화면이 본 항목 상태와 점유 세션을 실어라 - 본 것과 지금이 다르면 폐기하지 않는다."}
	}
	saw := model.ItemState(in.ExpectedState)
	if err := JudgeDropTarget(saw); err != nil {
		return TxOutcome[DropResult]{}, err
	}
	if err := s.AuthorizeReclaim(ctx, in.ExpectedHolder, "item drop"); err != nil {
		return TxOutcome[DropResult]{}, err
	}
	p, _ := auth.FromContext(ctx)
	out, err := retakeTxIdem(func(attempt int) (TxOutcome[DropResult], error) {
		var out TxOutcome[DropResult]
		err := s.st.Tx(ctx, func(t *store.Tx) error {
			if done, err := replayTxIdem(t, in.Idem, txIdemConflict(), &out); done || err != nil {
				return err
			}
			cur, err := t.GetItem(in.Project, in.ItemID)
			if err != nil {
				return err
			}
			holder := ""
			switch live, lerr := t.LiveClaim(in.Project, in.ItemID); {
			case lerr == nil:
				holder = live.SessionID
			case !errors.Is(lerr, store.ErrNotFound):
				return lerr
			}
			if ok, why := JudgeDropObservation(saw, in.ExpectedHolder, cur.State, holder); !ok {
				return &RecoverConflictError{Code: CodeItemChanged, Reason: why, Guidance: "보드를 다시 보고 판정해라 - 같은 판정이면 다시 누르면 된다.",
					Current: DropNow{State: string(cur.State), Holder: holder}}
			}
			// 시도를 먼저 예약한다 - 아래가 통째로 죽어도 「누가 무엇을 폐기하려 했나」가 남는다(결과는 싣지 않는다).
			t.LogEvent("web.item.drop", in.Project, "", store.ActorPayload(p, "", map[string]any{"item": in.ItemID, "state": string(cur.State)}))
			// 선점을 닫는 쓰기를 닫기 **앞**에 둔다 - ForceReleaseClaim 은 claimed 인 항목을 open 으로 되돌리는 UPDATE 를 함께 친다.
			// 사유는 폐기 사유 그대로다(회수 경로와 같은 꼴 - force_reason 을 읽는 쪽이 접두를 벗기지 않게).
			claimLine := "선점: 폐기 시점에 살아 있는 선점이 없었다."
			switch err := t.ForceReleaseClaim(in.Project, in.ItemID, in.Reason); {
			case err == nil:
				claimLine = "선점: 살아 있던 선점을 이 폐기와 같은 트랜잭션에서 함께 닫았다. 사유는 claim.force_reason 에도 그대로 남았다."
			case errors.Is(err, store.ErrNotFound): // 선점이 원래 없었다 - 열린 항목의 폐기가 가장 흔하다
			default:
				return err
			}
			if _, err := t.CloseItem(model.ItemRef{Project: in.Project, Item: in.ItemID}, model.ItemDropped, in.Reason,
				store.Closer{Via: store.CloseViaWeb, Actor: p}); err != nil {
				return err
			}
			// 본문에 항목 제목을 안 붙인다 - 원장 꼴의 제목(\x00 표기)이 관문에서 한 번 더 옮겨진다. 항목은 id 와 링크로 가리킨다.
			j, err := t.AddJudgment(model.Judgment{
				Project: in.Project, Kind: model.JudgmentDecision,
				Title: "항목 폐기: " + in.ItemID,
				Body: fmt.Sprintf("서버 보드에서 항목을 폐기했다.\n항목: %s\n사유: %s\n%s\n%s",
					in.ItemID, in.Reason, claimLine, ActorLine(p, "")),
				Links: []model.JudgmentLink{{TargetKind: "item", TargetID: in.ItemID}},
			})
			if err != nil {
				return err
			}
			return sealTxIdem(s, t, in.Idem, attempt, http.StatusOK, DropResult{Item: in.ItemID, Holder: holder, JudgmentID: j.ID}, &out)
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
	// 재생도 지금 판정을 지났다: 위 회수 판정은 본문의 본 점유자로 Tx 앞에서 늘 잰다 - 같은 키의 재생은 본문이 같고(지문), 첫 처리가
	// 그 점유자와 지금이 같을 때만 닫았으므로 첫 응답의 점유자와 같은 판정이다(선점 회수는 지금 관측한 점유자로 재서 따로 다시 잰다).
	s.log.InfoContext(ctx, "항목 폐기", "project", clip(in.Project, 64), "item", clip(in.ItemID, 64), "replayed", out.Replayed)
	return out, nil
}
