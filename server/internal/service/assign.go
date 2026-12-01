package service

import (
	"context"
	"strings"

	"github.com/kweiza/flightdeck/internal/model"
	"github.com/kweiza/flightdeck/internal/store"
)

// AssignInput 은 항목의 담당자를 바꾸는 요청이다. 행위자 칸은 없다 - 행위자는 게이트가 실은 주체다(DESIGN 「원칙 ①」).
type AssignInput struct {
	Project string
	ItemID  string
	Login   string // 새 담당자의 로그인 이름
}

// AssignResult 는 바꾼 결과다. Before · After 는 로그인 이름이다(Before 는 담당자가 없었으면 빈 글).
type AssignResult struct {
	Item   model.Item `json:"item"`
	Before string     `json:"before"`
	After  string     `json:"after"`
}

// Assign 은 항목의 담당자를 바꾼다.
//
// ★ 판정은 쓰기 Tx 안에서 다시 읽은 값으로 한다(점검표 2): 지금 주체(RequireActor - 꺼짐 · 철회면 401), 항목의 지금 담당자 · 상태,
// 소유자, 대상 계정(있음 · 안 꺼짐). 게이트 시각의 값으로 쓰지 않는다 - 같은 카드에 동시에 온 assign 둘은 전역 쓰기 잠금으로 줄을
// 서고, 둘째는 첫째가 쓴 담당자로 판정된다. 거절은 아무것도 쓰기 전이다.
// 담당자 지우기는 없다 - 사람 차례(V3)와 부딪히고, 요구가 없다.
func (s *Service) Assign(ctx context.Context, in AssignInput) (AssignResult, error) {
	in.Project, in.ItemID, in.Login = strings.TrimSpace(in.Project), strings.TrimSpace(in.ItemID), strings.TrimSpace(in.Login)
	switch {
	case in.Project == "":
		return AssignResult{}, &RefusedError{What: "assign", Reason: "프로젝트가 비었다",
			Guidance: "요청 본문의 project 를 채워라. CLI 는 `.flightdeck.yaml` 의 프로젝트를 자동으로 싣는다."}
	case in.ItemID == "":
		return AssignResult{}, &RefusedError{What: "assign", Reason: "담당자를 바꿀 항목 id 가 비었다",
			Guidance: "fd assign <항목> <로그인>"}
	case in.Login == "":
		return AssignResult{}, &RefusedError{What: "assign", Reason: "새 담당자의 로그인 이름이 비었다",
			Guidance: "fd assign <항목> <로그인>"}
	}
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
		if cur.State != model.ItemOpen {
			return &AssignRefusedError{Code: "item_closed",
				Reason:   "항목 " + clip(in.ItemID, 64) + " 는 이미 " + string(cur.State) + " 다 - 끝난 항목의 담당자는 안 바꾼다",
				Guidance: "끝난 항목에 남길 것이 있으면 note(item_id=…) 를 얹어라."}
		}
		owner, err := t.OwnerAccount()
		if err != nil {
			return err
		}
		if v := CanAssign(now, owner, cur.Assignee); !v.OK {
			s.log.WarnContext(ctx, "담당자 바꾸기를 거절했다", "item", clip(in.ItemID, 64), "principal", now.Label())
			return &AssignForbiddenError{Reason: v.Reason}
		}
		target, err := t.AccountByLogin(in.Login)
		if err != nil {
			return err
		}
		if target.Disabled {
			return &AssignRefusedError{Code: "assignee_disabled",
				Reason:   "계정 " + clip(in.Login, 64) + " 는 꺼져 있다 - 꺼진 계정에게 맡기지 않는다",
				Guidance: "켜진 계정의 로그인 이름을 줘라(관리 화면의 계정 목록)."}
		}
		if cur.Assignee != "" {
			prev, err := t.AccountByID(cur.Assignee)
			if err != nil {
				return err
			}
			res.Before = prev.Login
		}
		res.After = target.Login
		if cur.Assignee == target.ID {
			return nil // 이미 그 담당자다 - 원장을 늘리지 않는다
		}
		return t.SetAssignee(in.Project, in.ItemID, target.ID, ActorPayload(now, "", map[string]any{
			"item": clip(in.ItemID, 100), "before": cur.Assignee, "after": target.ID,
		}))
	})
	if err != nil {
		return AssignResult{}, err
	}
	// 저장된 값을 다시 읽는다(SetLabels 와 같은 규율). 못 읽어도 쓰기는 커밋됐다 - 아는 사실만 채운다.
	it, gerr := s.st.GetItem(ctx, in.Project, in.ItemID)
	if gerr != nil {
		s.log.WarnContext(ctx, "담당자 바꾼 뒤 되읽기 실패 — 쓰기는 커밋됐다",
			"project", clip(in.Project, 64), "item", clip(in.ItemID, 64), "error", gerr.Error())
		it = model.Item{Project: in.Project, ID: in.ItemID}
	}
	res.Item = it
	return res, nil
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
	})
}
