package service

import (
	"context"
	"net/http"
	"strings"

	"github.com/kweiza/flightdeck/internal/auth"
	"github.com/kweiza/flightdeck/internal/judge"
	"github.com/kweiza/flightdeck/internal/model"
	"github.com/kweiza/flightdeck/internal/store"
)

// AssignInput 은 항목의 담당자를 바꾸는 요청이다. 행위자 칸은 없다 - 행위자는 게이트가 실은 주체다(DESIGN 「원칙 ①」).
type AssignInput struct {
	Project string
	ItemID  string
	Login   string // 새 담당자의 로그인 이름
	// Idem 은 업무 트랜잭션 멱등이다(사람 동작과 같은 꼴) - 담당자 · 알림 · 응답을 한 Tx 에 봉인한다. 키가 비면 멱등 없이 한 번 쓴다.
	Idem TxIdem
}

// AssignResult 는 바꾼 결과다. Before · After 는 로그인 이름이다(Before 는 담당자가 없었으면 빈 글). Item 은 같은 Tx 에서 다시 읽은
// 행이고, Notification 은 같은 Tx 에 쓴 알림이다(이미 그 담당자였거나 받는 계정이 없으면 null).
type AssignResult struct {
	Item         model.Item          `json:"item"`
	Before       string              `json:"before"`
	After        string              `json:"after"`
	Notification *store.NotifyRecord `json:"notification"`
}

// Assign 은 항목의 담당자를 바꾼다.
//
// ★ 판정은 쓰기 Tx 안에서 다시 읽은 값으로 한다(점검표 2): 지금 주체(RequireActor - 꺼짐 · 철회면 401), 항목의 지금 담당자 · 상태,
// 소유자, 대상 계정(있음 · 안 꺼짐). 게이트 시각의 값으로 쓰지 않는다 - 같은 카드에 동시에 온 assign 둘은 전역 쓰기 잠금으로 줄을
// 서고, 둘째는 첫째가 쓴 담당자로 판정된다. 거절은 아무것도 쓰기 전이다.
// ★ 멱등은 업무 트랜잭션이 정본이다(in.Idem): 담당자 · 알림 · 첫 응답 바이트가 한 Tx 다. 미들웨어의 메모리 기록이었을 때는 재기동
// 뒤의 같은 키 재시도가 다시 돌아, 그 사이 남이 B→C 로 바꾼 카드를 B 로 되돌리고 알림을 하나 더 냈다. 같은 키의 재생은 지금
// 주체를 처음 처리가 본 담당자(기록의 before)로 다시 잰 뒤에만 낸다(authorizeAssignReplay - AuthorizeAssign 과 같은 규칙).
// 담당자 지우기는 없다 - 사람 차례(V3)와 부딪히고, 요구가 없다.
func (s *Service) Assign(ctx context.Context, in AssignInput) (TxOutcome[AssignResult], error) {
	in.Project, in.ItemID, in.Login = strings.TrimSpace(in.Project), strings.TrimSpace(in.ItemID), strings.TrimSpace(in.Login)
	switch {
	case in.Project == "":
		return TxOutcome[AssignResult]{}, &RefusedError{What: "assign", Reason: "프로젝트가 비었다",
			Guidance: "요청 본문의 project 를 채워라. CLI 는 `.flightdeck.yaml` 의 프로젝트를 자동으로 싣는다."}
	case in.ItemID == "":
		return TxOutcome[AssignResult]{}, &RefusedError{What: "assign", Reason: "담당자를 바꿀 항목 id 가 비었다",
			Guidance: "fd assign <항목> <로그인>"}
	case in.Login == "":
		return TxOutcome[AssignResult]{}, &RefusedError{What: "assign", Reason: "새 담당자의 로그인 이름이 비었다",
			Guidance: "fd assign <항목> <로그인>"}
	}
	return retakeTxIdem(func(attempt int) (TxOutcome[AssignResult], error) { return s.assignOnce(ctx, in, attempt) })
}

func (s *Service) assignOnce(ctx context.Context, in AssignInput, attempt int) (TxOutcome[AssignResult], error) {
	var out TxOutcome[AssignResult]
	var res AssignResult
	err := s.st.Tx(ctx, func(t *store.Tx) error {
		now, err := t.RequireActor(store.Actor{Principal: principalOf(ctx)}, s.now())
		if err != nil {
			return err
		}
		cur, err := t.GetItem(in.Project, in.ItemID)
		if err != nil {
			return err
		}
		owner, err := t.OwnerAccount()
		if err != nil {
			return err
		}
		done, err := replayTxIdem(t, in.Idem, txIdemConflict(), &out)
		if err != nil {
			return err
		}
		if done { // 같은 키의 첫 응답 - 판정 대상은 첫 처리가 본 담당자다
			return authorizeAssignReplay(t, now, owner, out.Result.Before)
		}
		if cur.State != model.ItemOpen {
			return &AssignRefusedError{Code: "item_closed",
				Reason:   "항목 " + clip(in.ItemID, 64) + " 는 이미 " + string(cur.State) + " 다 - 끝난 항목의 담당자는 안 바꾼다",
				Guidance: "끝난 항목에 남길 것이 있으면 note(item_id=…) 를 얹어라."}
		}
		if v := CanAssign(now, owner, cur.Assignee); !v.OK {
			s.log.WarnContext(ctx, "담당자 바꾸기를 거절했다", "item", clip(in.ItemID, 64), "principal", now.Label())
			return &AssignForbiddenError{Reason: v.Reason}
		}
		target, err := t.AccountByLogin(in.Login)
		if err != nil {
			return err
		}
		if err := refuseDisabledAssignee(target, "켜진 계정의 로그인 이름을 줘라(관리 화면의 계정 목록)."); err != nil {
			return err
		}
		if cur.Assignee != "" {
			prev, err := t.AccountByID(cur.Assignee)
			if err != nil {
				return err
			}
			res.Before = prev.Login
		}
		res.After = target.Login
		if cur.Assignee != target.ID { // 이미 그 담당자면 원장을 늘리지 않는다(알림도 없다)
			if err := t.SetAssignee(in.Project, in.ItemID, target.ID, store.ActorPayload(now, "", map[string]any{
				"item": clip(in.ItemID, 100), "before": cur.Assignee, "after": target.ID,
			})); err != nil {
				return err
			}
			if res.Notification, err = t.Notify(store.NotifyWrite{Project: in.Project, ItemID: in.ItemID, Kind: judge.NotifyAssign,
				Actor: now.AccountID, At: s.now()}); err != nil {
				return err
			}
		}
		if res.Item, err = t.GetItem(in.Project, in.ItemID); err != nil {
			return err
		}
		return sealTxIdem(s, t, in.Idem, attempt, http.StatusOK, res, &out)
	})
	if err != nil {
		return TxOutcome[AssignResult]{}, err
	}
	return out, nil
}

// authorizeAssignReplay 는 저장된 assign 성공을 **지금** 주체 now 에게 내줘도 되는가다 - 처음 처리의 판정(CanAssign)을 그 처리가 본
// 담당자(before 로그인)로 다시 잰다. 부른 쪽 Tx 안에서 읽기만 한다.
//
// ★ 판정에 넣는 「지금 담당자」는 원장의 지금 값이 아니라 저장된 응답의 before 다. 넘기기가 커밋되면 담당자가 바뀌어 지금 값으로는
// 넘긴 사람 자신의 재시도가 403 이 되고, 반대로 그 뒤 카드를 받은 사람은 자기가 안 한 넘기기의 성공을 받는다.
func authorizeAssignReplay(t *store.Tx, now auth.Principal, owner, before string) error {
	cur := ""
	if before != "" && now.AccountID != "" {
		me, err := t.AccountByID(now.AccountID)
		if err != nil {
			return err
		}
		if me.Login == before {
			cur = now.AccountID
		}
	}
	if v := CanAssign(now, owner, cur); !v.OK {
		return &AssignForbiddenError{Reason: v.Reason}
	}
	return nil
}

// AuthorizeAssign 은 멱등 재생 전에 저장된 assign 성공을 **지금** 주체에게 내줘도 되는가다 - 처음 처리의 판정(CanAssign)을 그 처리가
// 본 담당자로 다시 잰다. 아무것도 쓰지 않는다. 항목이 없으면 그 없음을 그대로 낸다.
//
// ★ 판정에 넣는 「지금 담당자」는 원장의 지금 값이 아니라 저장된 응답의 before(처음 처리가 본 담당자의 로그인)다. 넘기기가
// 커밋되면 담당자가 바뀌어 지금 값으로는 넘긴 사람 자신의 재시도가 403 이 되고, 반대로 그 뒤 카드를 받은 사람은 자기가 안 한
// 넘기기의 성공을 받는다. 주체는 쓰기 Tx 안에서 다시 읽는다(RequireActor - 꺼짐 · 철회 · 강등이 반영된 값, Assign 과 같은 규율).
func (s *Service) AuthorizeAssign(ctx context.Context, project, itemID, before string) error {
	return s.st.Tx(ctx, func(t *store.Tx) error {
		now, err := t.RequireActor(store.Actor{Principal: principalOf(ctx)}, s.now())
		if err != nil {
			return err
		}
		if _, err := t.GetItem(strings.TrimSpace(project), strings.TrimSpace(itemID)); err != nil {
			return err
		}
		owner, err := t.OwnerAccount()
		if err != nil {
			return err
		}
		return authorizeAssignReplay(t, now, owner, before)
	})
}
