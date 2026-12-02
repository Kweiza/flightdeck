package service

import (
	"context"
	"fmt"
	"slices"
	"strings"

	"github.com/kweiza/flightdeck/internal/board"
	"github.com/kweiza/flightdeck/internal/judge"
	"github.com/kweiza/flightdeck/internal/model"
	"github.com/kweiza/flightdeck/internal/store"
)

// 사람 동작(칸반 보드의 고르기 · 했어 · 옮기기 · 댓글)을 **한 요청 · 한 트랜잭션**으로 한다(POST /api/v1/items/{id}/act).
//
// ★ 왜 서버로 옮겼나: 보드가 꼬리표(/label)와 노트(/judgments)를 따로 보내면 둘 사이가 열려 있다 - 같은 카드에 두 사람이 동시에
// 고르면 고르기 노트가 둘 남고, 한쪽 요청이 꼬리표 뒤 노트에서 실패하면 차례는 넘어갔는데 자취가 없다. 여기서는 판정(기대값 ·
// 인가 · 차례)과 쓰기(꼬리표 · 노트)가 같은 쓰기 잠금 안이고, 거절은 모두 쓰기 앞이라 원장 변화가 0 이다(점검표 2).
//
// ★ 기대값: 화면은 상세(show 의 view) · 목록(board 의 open_marks)을 **한 스냅숏**으로 읽은 표지를 그대로 돌려보낸다. 서버는 같은
// 함수(board.ViewOf)로 잠금 아래에서 다시 재 맞댄다 - 개정 번호(본문 · 보기), 열(꼬리표 · 선점), 차례 세대(board.Turn - 그사이의
// 고르기 · 했어 · 옮기기). 세대는 원장의 사람 동작 노트에서 파생한다(스키마 칸 없음) - 사람 동작 밖에서 바뀐 차례(조정자 · CLI 의
// 꼬리표)는 세대를 안 바꾸고 사람 상태 대조(not_human_turn)가 남는다.

// HumanActInput 은 사람 동작 하나다. Expected* 는 화면이 본 표지(board.View)이고, nil 은 「안 보냈다」다(빈 세대 ""는 보낸 값이다).
type HumanActInput struct {
	Project string
	ItemID  string
	Action  string // board.ActChoose · ActDone · ActMove · ActNote

	ExpectedRev    *int64
	ExpectedColumn *string
	ExpectedTurn   *string

	Choice string // choose: 본문의 선택 보기 하나
	To     string // move: 옮길 열(board.ColumnWaiting · ColumnHuman · ColumnRunning)
	Text   string // note: 댓글
}

// HumanActLabels 는 꼬리표의 앞뒤와 실제로 바뀐 몫이다(LabelResult 와 같은 꼴 - 바뀌지 않았으면 Added · Removed 가 빈다).
type HumanActLabels struct {
	Before  []string `json:"before"`
	After   []string `json:"after"`
	Added   []string `json:"added"`
	Removed []string `json:"removed"`
}

// HumanActResult 는 사람 동작의 결과다. 모두 같은 쓰기 Tx 안에서 쓴 뒤 다시 읽은 값이다.
type HumanActResult struct {
	Action string `json:"action"`
	// Unchanged 는 바뀐 것이 없어 아무것도 안 썼다는 것이다(이미 그 열에 있는 카드를 옮김).
	Unchanged bool            `json:"unchanged"`
	Item      model.Item      `json:"item"`
	Judgment  *model.Judgment `json:"judgment"` // 남긴 노트(쓰지 않았으면 null)
	Labels    HumanActLabels  `json:"labels"`
	Assignee  string          `json:"assignee"`
	View      board.View      `json:"view"` // 쓴 뒤의 표지 - 화면이 다음 동작의 기대값으로 쓴다
}

// HumanActBadRequestError 는 요청 자체가 틀린 사람 동작이다(400). 원장을 읽기 전에(보기는 본문을 읽은 뒤) 난다.
type HumanActBadRequestError struct{ Code, Reason, Guidance string }

func (e *HumanActBadRequestError) Error() string { return "사람 동작 거절: " + e.Reason }

// HumanActConflictError 는 지금 원장이 그 동작을 받을 수 없다는 409 다. Current 는 지금 표지다 - 인가를 지난 뒤에만 싣는다(남의 카드
// 상태를 403 앞에서 알려 주지 않는다). 화면은 이것으로 상세를 다시 그린 뒤 사람에게 다시 묻는다.
type HumanActConflictError struct {
	Code, Reason, Guidance string
	Current                *board.View
}

func (e *HumanActConflictError) Error() string { return "사람 동작 거절: " + e.Reason }

// 사람 동작의 거절 코드다. 낡은 표지(Stale*)는 화면이 다시 읽으면 풀리는 거절이라 멱등 기록에 남기지 않는다(api 의 KeepIdemResponse).
const (
	CodeExpectedMissing   = "expected_missing"
	CodeBadAction         = "bad_action"
	CodeBadColumn         = "bad_column"
	CodeEmptyNote         = "empty"
	CodeBadChoice         = "bad_choice"
	CodeDoneByCoordinator = "done_by_coordinator"
	CodeItemClosed        = "item_closed"
	CodeRevMismatch       = "rev_mismatch"
	CodeColumnMismatch    = "column_mismatch"
	CodeTurnChanged       = "turn_changed"
	CodeAlreadyChosen     = "already_chosen"
	CodeNotHumanTurn      = "not_human_turn"
)

// StaleHumanActCodes 는 낡은 표지의 409 코드다 - 지금 표지(current)를 실어 내고, 같은 키의 재시도가 옛 거절을 재생하지 않게 멱등
// 기록에 남기지 않는다.
var StaleHumanActCodes = []string{CodeRevMismatch, CodeColumnMismatch, CodeTurnChanged, CodeAlreadyChosen, CodeNotHumanTurn}

const staleGuidance = "화면이 본 뒤에 카드가 바뀌었다 - 상세를 다시 읽고 다시 골라라."

// checkHumanActInput 은 원장을 읽기 전에 잴 수 있는 요청 꼴이다. 순수 함수다.
func checkHumanActInput(in HumanActInput) error {
	switch in.Action {
	case board.ActChoose, board.ActDone:
		if in.ExpectedRev == nil || in.ExpectedColumn == nil || in.ExpectedTurn == nil {
			return &HumanActBadRequestError{Code: CodeExpectedMissing,
				Reason:   "고르기 · 했어는 화면이 본 표지(expected_rev · expected_column · expected_turn)를 함께 보낸다",
				Guidance: "상세(GET /api/v1/items/{id})의 view 를 그대로 실어라."}
		}
		if in.Action == board.ActChoose && strings.TrimSpace(in.Choice) == "" {
			return &HumanActBadRequestError{Code: CodeBadChoice, Reason: "고를 보기가 비었다",
				Guidance: "본문의 `선택:` 줄 보기 하나를 choice 에 실어라."}
		}
	case board.ActMove:
		if in.ExpectedRev == nil || in.ExpectedColumn == nil {
			return &HumanActBadRequestError{Code: CodeExpectedMissing,
				Reason:   "옮기기는 화면이 본 표지(expected_rev · expected_column)를 함께 보낸다",
				Guidance: "목록(board 의 open_marks)이나 상세의 view 를 그대로 실어라."}
		}
		if in.To == board.ColumnDone {
			return &HumanActConflictError{Code: CodeDoneByCoordinator,
				Reason:   "끝남으로는 옮기지 않는다 - 닫기는 조정자가 커밋과 함께 한다",
				Guidance: "끝났다고 알리려면 「했어」나 댓글을 남겨라."}
		}
		if board.MoveLabels(in.To) == nil {
			return &HumanActBadRequestError{Code: CodeBadColumn, Reason: fmt.Sprintf("모르는 열 %q 다", clip(in.To, 32)),
				Guidance: "to 는 waiting · owner · running 중 하나다."}
		}
	case board.ActNote:
		if strings.TrimSpace(in.Text) == "" {
			return &HumanActBadRequestError{Code: CodeEmptyNote, Reason: "댓글이 비었다", Guidance: "text 에 남길 글을 실어라."}
		}
	default:
		return &HumanActBadRequestError{Code: CodeBadAction, Reason: fmt.Sprintf("모르는 동작 %q 다", clip(in.Action, 32)),
			Guidance: "action 은 choose · done · move · note 중 하나다."}
	}
	return nil
}

// judgeHumanAct 는 잠금 아래에서 다시 읽은 지금 표지 now 와 화면이 본 표지(in.Expected*)를 맞댄다. 순수 함수다. 대조 순서는 개정
// 번호(본문 · 보기) → 열(꼬리표 · 선점) → 차례 세대 → 사람 상태다. last 는 지금 세대의 노트(없으면 nil)다 - 세대가 바뀐 까닭이
// 먼저 온 고르기면 already_chosen(이긴 보기는 current.chosen)이다.
func judgeHumanAct(in HumanActInput, now board.View, last *model.Judgment) error {
	if in.Action == board.ActNote {
		return nil
	}
	conflict := func(code, reason string) error {
		cur := now
		return &HumanActConflictError{Code: code, Reason: reason, Guidance: staleGuidance, Current: &cur}
	}
	if *in.ExpectedRev != now.Rev {
		return conflict(CodeRevMismatch, fmt.Sprintf("카드 본문이 고쳐졌다(본 개정 %d, 지금 %d)", *in.ExpectedRev, now.Rev))
	}
	if *in.ExpectedColumn != now.Column {
		return conflict(CodeColumnMismatch, fmt.Sprintf("카드의 열이 바뀌었다(본 열 %s, 지금 %s)", clip(*in.ExpectedColumn, 32), now.Column))
	}
	if in.Action == board.ActMove {
		return nil
	}
	if *in.ExpectedTurn != now.Turn {
		if in.Action == board.ActChoose && last != nil && board.HumanNoteAct(*last) == board.ActChoose {
			return conflict(CodeAlreadyChosen, "그사이 다른 사람이 먼저 골랐다")
		}
		return conflict(CodeTurnChanged, "그사이 이 카드의 사람 차례가 바뀌었다")
	}
	if now.HumanState != board.HumanTodo {
		return conflict(CodeNotHumanTurn, "사람 차례(status:human) 카드가 아니다")
	}
	return nil
}

// humanActNote 는 동작이 남길 노트의 제목 · 본문이다(board 꾸러미의 꼴 - 보드 · 서버 · HumanNoteAct 가 같은 꼴을 읽고 쓴다).
func humanActNote(in HumanActInput) (title, body string) {
	switch in.Action {
	case board.ActChoose:
		return board.ChoiceTitle(in.Choice), board.ChoicePrefix + in.Choice
	case board.ActDone:
		return board.NoteTitle(board.DoneText), board.DoneText
	case board.ActMove:
		t := board.MovePrefix + board.ColumnNames[in.To]
		return board.NoteTitle(t), t
	}
	return board.NoteTitle(board.CommentTitle), strings.TrimSpace(in.Text)
}

// humanActView 는 이 Tx 에서 읽은 항목의 지금 표지와 지금 세대의 노트다(ItemSnapshot 과 같은 축 · 같은 함수).
func humanActView(t *store.Tx, it model.Item) (board.View, []model.Judgment, error) {
	rev, err := t.ItemRev(it.Project, it.ID)
	if err != nil {
		return board.View{}, nil, err
	}
	claimed, err := t.Claimed(it.Project, it.ID)
	if err != nil {
		return board.View{}, nil, err
	}
	js, err := t.JudgmentsForItem(it.Project, it.ID)
	if err != nil {
		return board.View{}, nil, err
	}
	return board.ViewOf(it, claimed, rev, js), js, nil
}

// HumanAct 는 사람 동작 하나를 한 쓰기 Tx 에서 한다. 순서(모두 같은 잠금 아래, 거절은 쓰기 앞):
//
//  1. 요청 꼴(checkHumanActInput) - 잠금 밖, 원장을 안 읽는다.
//  2. 지금 주체(RequireActor) · 항목(없으면 404) · 인가(authorizeHumanAct - 지금 주체 · 지금 담당자, 403).
//  3. 닫힘(상태 동작 셋만 409 item_closed - 댓글은 닫힌 카드에도 남는다) · 표지 대조(judgeHumanAct) · 보기(본문의 선택 줄).
//  4. 꼬리표(planLabelWrite - 이름 · 배타 · 담당자 기본값, add · label 과 같은 길) · 노트(addNoteTx, 세션 없음).
//  5. 같은 Tx 에서 다시 읽은 항목 · 표지를 낸다.
func (s *Service) HumanAct(ctx context.Context, in HumanActInput) (HumanActResult, error) {
	in.Project, in.ItemID, in.Action = strings.TrimSpace(in.Project), strings.TrimSpace(in.ItemID), strings.TrimSpace(in.Action)
	in.Choice, in.To = strings.TrimSpace(in.Choice), strings.TrimSpace(in.To)
	if in.Project == "" || in.ItemID == "" {
		return HumanActResult{}, &RefusedError{What: "act", Reason: "프로젝트나 항목 id 가 비었다",
			Guidance: "요청 본문의 project 와 경로의 항목 id 를 채워라."}
	}
	if err := checkHumanActInput(in); err != nil {
		return HumanActResult{}, err
	}
	res := HumanActResult{Action: in.Action}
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
		if err := authorizeHumanAct(now, owner, cur.Assignee, in.Action); err != nil {
			return err
		}
		view, js, err := humanActView(t, cur)
		if err != nil {
			return err
		}
		if in.Action != board.ActNote && (cur.State == model.ItemDone || cur.State == model.ItemDropped) {
			return &HumanActConflictError{Code: CodeItemClosed, Current: &view,
				Reason:   fmt.Sprintf("항목 %s 는 이미 %s 다 - 닫힌 카드의 차례 · 열은 안 바꾼다", clip(in.ItemID, 64), cur.State),
				Guidance: "남길 것이 있으면 댓글을 달아라 - 댓글은 닫힌 카드에도 남는다."}
		}
		if err := judgeHumanAct(in, view, board.TurnNote(js)); err != nil {
			return err
		}
		if in.Action == board.ActChoose && !slices.Contains(board.DirectivesOf(cur.Body, board.Bases{}).Choices, in.Choice) {
			return &HumanActBadRequestError{Code: CodeBadChoice, Reason: fmt.Sprintf("본문의 선택 보기에 없는 값 %q 다", clip(in.Choice, 80)),
				Guidance: "본문의 `선택:` 줄 보기 하나를 그대로 실어라."}
		}

		res.Labels = HumanActLabels{Before: cur.Labels, After: cur.Labels, Added: []string{}, Removed: []string{}}
		var add, rm []string
		switch in.Action {
		case board.ActChoose, board.ActDone:
			add = []string{judge.StatusHumanDone} // 사람 상태 배타가 status:human(두 철자)을 뺀다(judge.PlanHumanLabels)
		case board.ActMove:
			d := board.MoveLabels(in.To).Delta(cur.Labels)
			if len(d.Add)+len(d.Rm) == 0 {
				res.Unchanged = true
				res.Item, res.Assignee, res.View = cur, cur.Assignee, view
				return nil // 이미 그 열이다 - 꼬리표도 노트도 안 쓴다
			}
			add, rm = d.Add, d.Rm
		}
		if len(add)+len(rm) > 0 {
			lw, err := planLabelWrite(t, writer{p: now}, cur.Labels, cur.Assignee, add, rm)
			if err != nil {
				return err
			}
			if err := t.SetLabels(in.Project, in.ItemID, "", lw); err != nil {
				return err
			}
			res.Labels.After, res.Labels.Added, res.Labels.Removed = lw.Labels, onlyIn(lw.Labels, cur.Labels), onlyIn(cur.Labels, lw.Labels)
		}
		if s.humanActGap != nil {
			if err := s.humanActGap(); err != nil {
				return err
			}
		}
		title, body := humanActNote(in)
		j, err := addNoteTx(t, in.ItemID, model.Judgment{
			Project: in.Project, SessionID: "", At: s.now(), Kind: model.JudgmentDecision, Title: title, Body: body,
			Links: []model.JudgmentLink{{TargetKind: "item", TargetID: in.ItemID}},
		})
		if err != nil {
			return err
		}
		res.Judgment = &j
		after, err := t.GetItem(in.Project, in.ItemID)
		if err != nil {
			return err
		}
		if res.View, _, err = humanActView(t, after); err != nil {
			return err
		}
		res.Item, res.Assignee = after, after.Assignee
		return nil
	})
	if err != nil {
		return HumanActResult{}, err
	}
	s.log.InfoContext(ctx, "사람 동작", "project", in.Project, "item", clip(in.ItemID, 64), "mode", in.Action,
		"unchanged", res.Unchanged)
	return res, nil
}
