package service

import (
	"context"
	"fmt"
	"net/http"
	"strings"
	"unicode"

	"github.com/kweiza/flightdeck/internal/auth"
	"github.com/kweiza/flightdeck/internal/model"
	"github.com/kweiza/flightdeck/internal/store"
)

// 이미 있는 카드의 부모를 바꾸거나 떼는 사람 쓰기(SetItemParent - POST /api/v1/items/{id}/parent · fd parent)다. 판정과 쓰기는 부모를
// 쓰는 다른 입구(add · finish 후속)와 같은 store.Tx.SetParent 하나이고, 이 입구가 더하는 것은 계정 주체 인가 · 조건부 쓰기
// (expected_parent) · 업무 트랜잭션 멱등(카드 고정과 같은 TxIdem)이다.

// CodeParentMismatch 는 expected_parent 가 지금 부모와 다르다는 409 다(아무것도 쓰기 전이다).
const CodeParentMismatch = "parent_mismatch"

// ParentExpect 는 부른 쪽이 본 지금 부모다(조건부 쓰기). Parent 가 nil 이면 「부모가 없었다」다. 입력의 *ParentExpect 가 nil 이면
// 맞대지 않는다 - 셋(생략 · 부모 없음 · 좌표)을 한 겹 포인터로 접으면 「부모가 없을 때만」이 무조건 덮어쓰기가 된다.
type ParentExpect struct {
	Parent *model.ItemRef
}

// ItemParentInput 은 카드 부모 쓰기 한 건이다. 주체는 인자가 아니라 ctx 에서 읽는다. Parent 와 Detach 는 정확히 하나다. 좌표의
// Project 가 비면 카드의 프로젝트다(add 의 parent · after 와 같은 낱말).
type ItemParentInput struct {
	Project, ItemID string
	Parent          *model.ItemRef // 붙일 부모(그 카드에 부모가 있으면 그 뿌리 밑으로 편다)
	Detach          bool           // 부모를 뗀다(반쪽 행도 두 칸을 함께 비운다)
	Expected        *ParentExpect  // 있을 때만 지금 부모와 맞댄다(바꿀 때만 - 이미 원하는 끝 상태면 먼저 unchanged)
	// ExpectedRev 는 부른 쪽이 본 카드의 개정 번호다(서버 보드의 「부모로 묶기」 - 화면이 본 카드). 있을 때만 Expected 와 같은 자리
	// (바꿀 때만 · 판정 거절보다 먼저)에서 쓰기 전 지금 개정 번호와 맞댄다(409 rev_mismatch).
	ExpectedRev *int64
	SessionID   string
	Idem        TxIdem
}

// ItemParentResult 는 카드 부모 쓰기 한 건의 결과이자 POST 응답의 꼴이다(api 가 내고 fd 가 같은 정의로 읽는다). 좌표는 모두 전체 좌표
// ({project, item})다. After 는 쓴 뒤 같은 트랜잭션에서 다시 읽은 행의 부모이고, FlattenedFrom 은 요청한 부모가 다른 카드의 자식이라
// 그 뿌리로 폈을 때의 요청 부모다.
type ItemParentResult struct {
	Project       string         `json:"project"`
	Item          string         `json:"item"`
	Before        *model.ItemRef `json:"before"`
	After         *model.ItemRef `json:"after"`
	FlattenedFrom *model.ItemRef `json:"flattened_from,omitempty"`
	Unchanged     bool           `json:"unchanged"`
	Via           string         `json:"via"`
	SessionID     string         `json:"session_id,omitempty"`
}

// SetItemParent 는 카드 하나의 부모를 바꾸거나 뗀다.
//
// 잠금 밖(쓰기 0): 꼴(400) → 인가(setParentGate - 화면 주체의 세션 400 · 계정 주체 403 · 세션이 그 기기의 것인가).
// 쓰기 트랜잭션 안(전역 잠금): 쓰는 쪽 관문(store.Tx.ParentWriter - 주체 재판정 401 · 계정 주체 403 · 세션 404 · 세션 몫 403 · 세션
// 범위 403) → 같은 키의 기록이면 재생(첫 응답 바이트) · 다른 요청이면 409 → SetParent(없는 카드 item_missing 404 → 이미 원하는 끝
// 상태면 unchanged, 아니면 expected_parent 를 쓰기 전 지금 부모와 맞대 409 → 판정 표의 나머지 거절) → 응답 바이트를 멱등 기록으로
// (같은 트랜잭션).
//
// ★ 판정은 모두 트랜잭션 안에서 다시 읽은 값으로 한다. 재생도 지금 주체 · 세션 관문을 먼저 지난다 - 강등 · 명부 교체 뒤의 같은 키가
// 옛 성공을 받지 못한다. 거절은 아무것도 안 남긴다(트랜잭션이 되감긴다) - 상태에 기댄 거절이 같은 키에 굳지 않는다.
// ★ unchanged 도 재생도 item.parent 기록 0 이다(SetParent 가 바꾼 때만 남긴다) - api 의 SSE 발행도 바꾼 첫 처리만이다.
func (s *Service) SetItemParent(ctx context.Context, in ItemParentInput) (TxOutcome[ItemParentResult], error) {
	if err := shapeItemParent(&in); err != nil {
		return TxOutcome[ItemParentResult]{}, err
	}
	p, err := s.setParentGate(ctx, in.SessionID)
	if err != nil {
		return TxOutcome[ItemParentResult]{}, err
	}
	if s.afterGate != nil {
		s.afterGate()
	}
	return retakeTxIdem(func(attempt int) (TxOutcome[ItemParentResult], error) { return s.itemParentOnce(ctx, p, in, attempt) })
}

// itemParentOnce 는 SetItemParent 의 쓰기 트랜잭션 한 번이다(판정 순서는 SetItemParent 의 주석).
func (s *Service) itemParentOnce(ctx context.Context, p auth.Principal, in ItemParentInput, attempt int) (TxOutcome[ItemParentResult], error) {
	var out TxOutcome[ItemParentResult]
	err := s.st.Tx(ctx, func(t *store.Tx) error {
		w := store.ParentWrite{Child: model.ItemRef{Project: in.Project, Item: in.ItemID}, Parent: in.Parent,
			Via: store.WriteVia(p, in.SessionID), Actor: store.Actor{Principal: p, Permit: permitItemParent},
			SessionID: in.SessionID, SessionPermit: sessionPermit("parent"), At: s.now(),
			Expect: expectParent(in.Expected, expectRev(t, in.Project, in.ItemID, in.ExpectedRev))}
		if _, err := t.ParentWriter(w); err != nil {
			return err
		}
		if done, err := replayTxIdem(t, in.Idem, txIdemConflict(), &out); done || err != nil {
			return err
		}
		res, err := t.SetParent(w)
		if err != nil {
			return err
		}
		return sealTxIdem(s, t, in.Idem, attempt, http.StatusOK, ItemParentResult{Project: in.Project, Item: in.ItemID, Before: res.Before,
			After: res.After, FlattenedFrom: res.FlattenedFrom, Unchanged: res.Unchanged, Via: res.Via, SessionID: in.SessionID}, &out)
	})
	if err != nil {
		return TxOutcome[ItemParentResult]{}, err
	}
	return out, nil
}

// setParentGate 는 카드 부모 쓰기의 accountWriteGate 다(CanSetItemParent 403 parent_forbidden · 화면 세션 400). 카드 고정의
// subprojectWriteGate 와 같은 관문 하나를 지난다.
func (s *Service) setParentGate(ctx context.Context, sessionID string) (auth.Principal, error) {
	return s.accountWriteGate(ctx, sessionID, "parent", &RefusedError{What: "parent",
		Reason: "화면 주체가 세션을 댔다 - 화면의 쓰기는 세션 몫이 아니다", Guidance: "session_id 를 빼라."}, permitItemParent)
}

// permitItemParent 는 CanSetItemParent 의 거절을 부모 쓰기의 쓰는 쪽 관문 거절(403 parent_forbidden)로 낸다. 잠금 밖 관문과 쓰기
// 트랜잭션 안의 주체 재판정(store.Actor.Permit)이 이것 하나를 쓴다.
func permitItemParent(p auth.Principal) error {
	if v := CanSetItemParent(p); !v.OK {
		return &store.ParentGateError{Code: store.CodeParentForbidden, Reason: v.Reason,
			Guidance: "fd login 으로 기기 토큰을 받아라 - 이미 있는 카드의 부모는 계정 주체(기기 토큰 · 화면)만 바꾼다."}
	}
	return nil
}

// txIdemConflict 는 업무 트랜잭션 멱등 쓰기(카드 부모 · 사람 동작 · 보드의 새 카드)의 같은 키 · 다른 요청 거절(409)이다 - 키는 요청
// 하나에 하나다. current 를 싣지 않는다(HumanActCurrentCodes 밖). 부를 때마다 새 값이다 - 패키지 변수 포인터 하나를 모든 요청이 같이
// 쓰면 나중에 칸(current 등)을 채울 때 요청 사이에 값이 샌다.
func txIdemConflict() error {
	return &HumanActConflictError{Code: CodeIdempotencyConflict,
		Reason:   "이 멱등 키는 다른 요청에 이미 쓰였다",
		Guidance: "키는 요청 1건에 하나다 - 새 키로 불러라."}
}

// expectParent 는 expected_parent 의 맞대기다(store.ParentWrite.Expect - 바꿀 때만 · 판정 거절보다 먼저 · 쓰기 전 지금 부모로 부른다).
// 부모를 맞댄 뒤 more(개정 번호 맞대기 - expectRev)가 있으면 그것도 부른다. 둘 다 생략이면 nil 이다.
func expectParent(e *ParentExpect, more func() error) func(*model.ItemRef) error {
	if e == nil && more == nil {
		return nil
	}
	return func(cur *model.ItemRef) error {
		if e != nil && !model.SameRef(e.Parent, cur) {
			return &HumanActConflictError{Code: CodeParentMismatch, Bare: true,
				Reason:   fmt.Sprintf("기대한 부모: %s, 지금 부모: %s - 그 사이 다른 쓰기가 있었다", refText(e.Parent), refText(cur)),
				Guidance: "fd show <항목> 으로 지금 부모를 보고 다시 정해라."}
		}
		if more != nil {
			return more()
		}
		return nil
	}
}

// expectRev 는 expected_rev 의 맞대기다: 쓰기 트랜잭션 t 에서 카드의 지금 개정 번호를 다시 읽어 본 번호와 맞댄다(409 rev_mismatch - current
// 를 싣지 않는다, 원장 변화 0). 생략이면 nil 이다. 부르는 자리는 expectParent 의 맞대기 하나다(바꿀 때만 · 판정 거절보다 먼저).
func expectRev(t *store.Tx, project, itemID string, want *int64) func() error {
	if want == nil {
		return nil
	}
	return func() error {
		now, err := t.ItemRev(project, itemID)
		if err != nil {
			return err
		}
		if now != *want {
			return &HumanActConflictError{Code: CodeRevMismatch, Bare: true,
				Reason:   fmt.Sprintf("카드 본문이 고쳐졌다(본 개정 %d, 지금 %d)", *want, now),
				Guidance: staleGuidance}
		}
		return nil
	}
}

// refText 는 부모 좌표의 사람 글이다(nil 이면 「없음」 - 어긋남 문구의 「지금 부모: 없음」).
func refText(r *model.ItemRef) string {
	if r == nil {
		return "없음"
	}
	return clip(r.Project, 64) + "/" + clip(r.Item, 64)
}

// shapeItemParent 는 카드 부모 쓰기의 꼴이다(400, 쓰기 0). 자식 id 와 좌표는 다듬지 않는다 - 부모 · 기대 부모와 같은 원문 검사
// (ValidateItemID - 빈 값 · 앞뒤 공백은 400)다. 다듬으면 ' kid ' 가 입력 오류가 아니라 실제 kid 의 부모 쓰기가 된다. 좌표의 정규형은
// add 의 parent 와 같은 parentRefOf 하나다.
func shapeItemParent(in *ItemParentInput) error {
	in.Project = strings.TrimSpace(in.Project)
	refuse := func(reason, guidance string) error {
		return &RefusedError{What: "parent", Reason: reason, Guidance: guidance}
	}
	switch {
	case in.Project == "":
		return refuse("프로젝트가 비었다", "요청 본문의 project 를 채워라.")
	case strings.TrimSpace(in.ItemID) == "":
		return refuse("부모를 바꿀 항목 id 가 비었다", "fd parent <항목> <부모> | <항목> --none")
	}
	if err := ValidateItemID(in.ItemID); err != nil {
		return refuse("부모를 바꿀 항목: "+err.Error(), "원장에 있는 카드의 id 를 그대로 준다(앞뒤 공백 없이).")
	}
	if (in.Parent == nil) == !in.Detach {
		return refuse("부모 좌표와 떼기 가운데 정확히 하나를 실어라",
			"붙이기는 parent: {item, project?}(fd parent <항목> <부모>), 떼기는 parent: null(fd parent <항목> --none)이다.")
	}
	var err error
	if in.Parent, err = parentRefOf("parent", "부모(parent)", in.Project, in.Parent,
		"떼려면 parent 를 null 로, 붙이려면 부모 카드의 id 를 item 에 줘라."); err != nil {
		return err
	}
	if in.Expected != nil {
		if in.Expected.Parent, err = parentRefOf("parent", "기대 부모(expected_parent)", in.Project, in.Expected.Parent,
			"부모가 없었으면 expected_parent 를 null 로, 있었으면 그 카드의 id 를 item 에 줘라."); err != nil {
			return err
		}
	}
	return nil
}

// parentRefOf 는 부모 좌표 요청 p 를 전체 좌표로 편다(꼴 거절은 쓰기 앞 - 400 refused). nil 이면 nil 이다. item 은 필수이고 다듬지
// 않으며, project 는 주면 원문 꼴(projectShape)이어야 하고 비면 카드의 프로젝트 project 다. what 은 거절의 동사, field 는 그 칸의 이름, emptyGuide 는 item 이 빈 때의 처방이다.
// add 의 parent(parentOfAdd)와 사람 라우트의 parent · expected_parent 가 이것 하나를 지난다.
func parentRefOf(what, field, project string, p *model.ItemRef, emptyGuide string) (*model.ItemRef, error) {
	if p == nil {
		return nil, nil
	}
	if p.Item == "" {
		return nil, &RefusedError{What: what, Reason: field + "의 item 이 비었다", Guidance: emptyGuide}
	}
	if err := ValidateItemID(p.Item); err != nil {
		return nil, &RefusedError{What: what, Reason: field + ": " + err.Error(),
			Guidance: "부모는 원장에 있는 카드의 id 를 그대로 준다(앞뒤 공백 없이)."}
	}
	if p.Project != "" && !projectShape(p.Project) {
		return nil, &RefusedError{What: what, Reason: fmt.Sprintf("%s의 project %q 가 프로젝트 id 꼴이 아니다(공백뿐 · 앞뒤 공백 · 제어 문자)",
			field, clip(p.Project, 64)), Guidance: "같은 프로젝트면 project 를 빼고, 다른 프로젝트면 그 id 를 그대로 준다(앞뒤 공백 없이)."}
	}
	r := *p
	if r.Project == "" {
		r.Project = project
	}
	return &r, nil
}

// projectShape 는 좌표의 project 원문이 프로젝트 id 꼴인가다: 비지 않고 · 앞뒤 공백이 없고 · 제어 문자가 없다. 프로젝트 id 는 명부의
// 선언 · 경로 마디라 글자 집합을 더 좁히지 않는다 - 다듬으면 꼴 거절(400)이 「부모 없음」 404 · parent_mismatch 409 같은 상태 거절로
// 숨는다.
func projectShape(p string) bool {
	if strings.TrimSpace(p) == "" || p != strings.TrimSpace(p) {
		return false
	}
	for _, r := range p {
		if unicode.IsControl(r) {
			return false
		}
	}
	return true
}
