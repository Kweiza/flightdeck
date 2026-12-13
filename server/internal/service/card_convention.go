package service

import (
	"encoding/json"
	"fmt"
	"strings"
	"unicode"

	"github.com/kweiza/flightdeck/internal/auth"
	"github.com/kweiza/flightdeck/internal/board"
	"github.com/kweiza/flightdeck/internal/judge"
)

// 카드 규약 관문 - 카드 본문 쓰기(add 본문 · finish 의 새 후속 본문 · amend 본문)와 더하는 status: 꼬리표의 판정 한 자리다. 판정은 순수하고
// (prepareCard · judgeCardWrite), 반환 시점은 부르는 쪽이 정한다: 재인가 · 멱등 재생 **뒤**에 오류를 낸다(구판에서 성공한 요청의 재생이 깨지지
// 않고, 판정 응답이 인가 앞의 오라클이 되지 않는다).
//
//   - add(addItem): 입력 판정 뒤 계산해 두고 Tx 안 requireWriterAs → replayTxIdem 뒤에 반환한다.
//   - finish: 앞 관문들(JudgeFinish · 닫힘 · dropped 의존 · 후속 누락 · 후속 id)과 classifyFollowups(교차 프로젝트 후속 관문) 뒤, Tx 앞. 거절은
//     통째다(업무 행 · 선점 · 자원 변화 0, 거절 이벤트 item.finish.refused[gate=card-convention] 1건).
//   - amend: store.AmendPatch.Check 안(열림 · 해시 409 뒤, 같은 Tx 의 지금 본문으로).
//   - label: 빈 요청 · 프로젝트 관문 뒤, Tx 앞(요청 꼴만 본다 - 남의 원장 사실을 안 읽는다).
//
// 판정하지 않는 길: 사람 동작(HumanAct - 서버가 정한 이름 · 지금 본문 선택지 대조), 판단(note · finish 본문), rekey · 이동 · 규약 이관 ·
// legacy 가져오기(옛 기록 되살리기 - 본문을 새로 쓰지 않는다).

// cardPart 는 카드 쓰기 한 조각이다(add 본문 · 후속 하나 · amend 본문).
type cardPart struct {
	Where     string            // 「2번째 후속(x)」 같은 자리 머리(add · amend 는 빈 글)
	Body      string            // 칸 쓰기면 자유 본문, 아니면 원문 본문
	Fields    *board.CardFields // nil 이면 칸 없는 쓰기
	AddLabels []string          // 더하는 꼬리표
	// Resubmit 은 amend 본문의 지금 저장 본문이다 - 결정 덩이가 지금 덩이와 바이트로 같으면(재제출) 그 덩이를 판정에서 뺀다. nil 이면 손 꼴
	// 결정은 모두 거절이다(add · 후속).
	Resubmit *string
	// Kept 는 amend 의 지금 저장 본문에 이미 적힌 미리보기 값이다(board.PreviewValues) - 같은 규칙으로 그 값(같은 글)의 꼴은 재지 않는다:
	// 개정은 새로 생긴 미리보기 값만 잰다(손 본문 · 칸 모두). nil 이면 모두 잰다(add · 후속).
	Kept []string
	// ToolOrigin 은 이 조각의 결정 칸이 질문 도구 꼴(board.DecisionOriginTool - 추천 없음)이어도 되는가다(board.CheckDecisionOrigin): 꼬리표
	// board.SrcAskTool 을 단 새 카드(add), 지금 본문의 결정을 그대로 둔 칸만 개정(amend 의 Merge - 결정 칸을 안 보냄). 후속 · 결정을 보내는
	// 개정은 거짓이다 - 다른 결정 카드가 이 꼴로 추천 필수를 건너뛰지 못한다.
	ToolOrigin bool
}

// prepareCard 는 조각 하나를 짓고 판정한다. 순수 함수다. 지은 본문 · 입력 문제 · 서버 불일치(입력 판정을 다 지났는데 다시 읽어 안 맞음)를
// 가른다.
func prepareCard(p cardPart) (body string, input, internal []board.Problem) {
	input = append(input, labelProblems(p.AddLabels)...)
	if p.Fields == nil || p.Fields.Empty() {
		input = append(input, handBodyProblems(p.Body, p.Resubmit, p.Kept)...)
		return p.Body, input, nil
	}
	if p.Fields.Decision != nil {
		input = append(input, board.CheckDecision(*p.Fields.Decision)...)
		input = append(input, board.CheckDecisionOrigin(*p.Fields.Decision, p.ToolOrigin)...)
	}
	if p.Fields.Lines != nil {
		input = append(input, board.CheckLines(*p.Fields.Lines, p.Kept)...)
	}
	input = append(input, board.CheckFree(p.Body, p.Fields.Decision != nil, p.Kept)...)
	if len(input) > 0 {
		return "", input, nil
	}
	body = board.Compose(p.Body, *p.Fields)
	return body, nil, board.Verify(body, *p.Fields, p.Kept)
}

// handBodyProblems 는 칸 없는 본문의 판정이다. cur 가 있으면(amend) 결정 덩이가 지금 덩이와 바이트로 같을 때만 그 덩이를 뺀다. kept 는 꼴을
// 재지 않을 미리보기 값이다(cardPart.Kept).
func handBodyProblems(body string, cur *string, kept []string) []board.Problem {
	if cur != nil {
		if ns, ne, ok := board.DecisionSpan(body); ok {
			if os, oe, had := board.DecisionSpan(*cur); had && (*cur)[os:oe] == body[ns:ne] {
				return board.CheckBodyOutside(body, ns, ne, kept)
			}
		}
	}
	return board.CheckBody(body, kept)
}

// labelProblems 는 더하는 꼬리표의 status: 판정을 규약 문제로 옮긴다.
func labelProblems(add []string) []board.Problem {
	var out []board.Problem
	for i, lp := range judge.CheckStatusLabels(add) {
		why, fix := "status: 꼬리표는 정본 철자만 더한다: "+strings.Join(statusSpellingHint, " · "), "꼬리표를 정본 철자로 고쳐라"
		if lp.Fix != "" {
			why, fix = "status: 꼬리표의 대소문자가 정본 철자와 다르다 - 사람 차례 판정이 놓친다", "`"+lp.Fix+"` 로 써라"
		}
		out = append(out, board.Problem{Code: lp.Code, Where: fmt.Sprintf("labels[%d]", i+1), Text: board.ClipRunes(lp.Label, board.ProblemTextRunes),
			Why: why, Fix: fix})
	}
	return out
}

// statusSpellingHint 는 거절 문구에 내는 정본 철자다(새 넷 - 옛 셋은 섞인 판 몫이라 권하지 않는다).
var statusSpellingHint = append(append([]string{}, judge.HumanStatuses...), judge.StatusRunning)

// cardVerdict 는 조각들의 판정을 모은 것이다. Err 은 *CardConventionError(400) · *CardComposeError(500) 다.
type cardVerdict struct {
	Bodies []string
	Err    error
}

// judgeCardWrite 는 조각들을 판정한다. 순수 함수다. 입력 문제가 하나라도 있으면 400, 없는데 다시 읽기가 어긋나면 500 이다.
func judgeCardWrite(what string, parts []cardPart) cardVerdict {
	var v cardVerdict
	var input []board.Problem
	var codes []string
	var suggest *board.DecisionInput
	for _, p := range parts {
		body, in, internal := prepareCard(p)
		v.Bodies = append(v.Bodies, body)
		for _, q := range in {
			if p.Where != "" {
				q.Where = p.Where + " " + q.Where
			}
			input = append(input, q)
			if (q.Code == board.CodeDecisionHandwritten || q.Code == board.CodeChoiceWithout) && suggest == nil {
				suggest = board.SuggestDecision(p.Body)
			}
		}
		for _, q := range internal {
			codes = append(codes, q.Where)
		}
	}
	switch {
	case len(input) > 0:
		v.Err = &CardConventionError{What: what, Problems: input, Suggest: suggest}
	case len(codes) > 0:
		v.Err = &CardComposeError{What: what, Codes: codes}
	}
	return v
}

// CardConventionError 는 카드 규약 어긋남이다(400 card_convention). 아무것도 안 썼다. Suggest 는 손 꼴 결정에서 서버가 읽은 내용이다.
type CardConventionError struct {
	What     string
	Problems []board.Problem
	Suggest  *board.DecisionInput
}

func (e *CardConventionError) Error() string {
	return fmt.Sprintf("%s 거절: 카드 규약 어긋남 %d곳(card_convention)", e.What, len(e.Problems))
}

// cardMessageMax 는 거절 문구에 곳마다 줄로 싣는 수다(나머지는 「외 N곳」 - problems 칸에는 다 싣는다).
const cardMessageMax = 20

// Echoed 는 응답 · 로그에 되비칠 문제 목록이다: 곳의 글 · 까닭 · 고친 꼴을 echo 로 다듬는다(토큰 꼴 가림 · 제어 문자 걷기).
func (e *CardConventionError) Echoed() []board.Problem {
	ps := make([]board.Problem, 0, len(e.Problems))
	for _, p := range e.Problems {
		p.Where, p.Text, p.Why, p.Fix = echo(p.Where), board.ClipRunes(echo(p.Text), board.ProblemTextRunes), echo(p.Why), echo(p.Fix)
		ps = append(ps, p)
	}
	return ps
}

// Message 는 거절 문구다(REST 400 message · 같은 프로세스 MCP 거절 머리): 곳마다 한 줄 - 코드 · 자리 · 줄 · 글 · 까닭.
func (e *CardConventionError) Message() string {
	ps := e.Echoed()
	var msg strings.Builder
	msg.WriteString(e.Error())
	for i, p := range ps {
		if i == cardMessageMax {
			fmt.Fprintf(&msg, "\n외 %d곳", len(ps)-cardMessageMax)
			break
		}
		fmt.Fprintf(&msg, "\n%d) [%s] %s", i+1, p.Code, p.Where)
		if p.Line > 0 {
			fmt.Fprintf(&msg, " %d줄", p.Line)
		}
		if p.Text != "" {
			fmt.Fprintf(&msg, " `%s`", p.Text)
		}
		fmt.Fprintf(&msg, " - %s", p.Why)
	}
	return msg.String()
}

// Guidance 는 처방이다: 겹치지 않는 고친 꼴 · decision 칸 안내 · 서버가 읽은 결정(suggest, decision 칸 꼴 JSON) · 갱신 안내.
func (e *CardConventionError) Guidance() string {
	var guide strings.Builder
	fixes := map[string]bool{}
	for _, p := range e.Echoed() {
		if !fixes[p.Fix] {
			fixes[p.Fix] = true
			guide.WriteString("- " + p.Fix + "\n")
		}
	}
	guide.WriteString("결정은 decision 칸으로(서버가 머리 · (추천) · 선택: 줄을 짓는다): CLI `fd add|amend --decision @x.json` · MCP add/amend 의 " +
		"decision 인자 · 후속 객체의 decision 키. 규약 줄 꼴은 board/README 「카드 본문 규약」.")
	if e.Suggest != nil {
		if b, err := json.Marshal(e.Suggest); err == nil {
			guide.WriteString("\n서버가 읽은 결정(decision 칸 꼴): " + echo(string(b)))
		}
	}
	guide.WriteString("\ndecision 칸이 없는 클라이언트면 /fd-update.")
	return guide.String()
}

// echo 는 응답에 되비칠 사용자 글을 다듬는다: 토큰 꼴을 가리고 제어 문자(줄 끝 포함) · 줄 · 문단 구분자를 공백으로 바꾼다.
func echo(s string) string {
	return strings.Map(func(r rune) rune {
		if unicode.IsControl(r) || r == '\u2028' || r == '\u2029' {
			return ' '
		}
		return r
	}, auth.RedactTokens(s))
}

// CardComposeError 는 서버가 지은 본문이 다시 읽기(board.Verify)에서 요청과 어긋난 것이다(500 card_compose_failed - 서버 결함). 아무것도 안
// 썼다. Codes 는 어긋난 자리 이름뿐이다(본문 · 줄 글 없음).
type CardComposeError struct {
	What  string
	Codes []string
}

func (e *CardComposeError) Error() string {
	return fmt.Sprintf("%s: 지은 카드 본문이 다시 읽기와 어긋났다(%s)", e.What, strings.Join(e.Codes, ","))
}

// 카드 규약 하위 코드 가운데 서비스가 정하는 것(board 의 표 밖).
const (
	CodeAmendNeedsBody       = "amend_needs_body"        // 지금 결정이 정본이 아니라 칸만 개정을 못 한다 - 본문째 보내라
	CodeFollowupLinkFields   = "followup_link_fields"    // 잇기로 분류된 후속에 decision · lines 칸이 실렸다
	CodeBackfillNotMediaOnly = "backfill_not_media_only" // 조건부 개정이 첨부 값 치환 밖 바이트를 바꿨다
	CodeLinesBoundary        = "lines_boundary"          // 칸만 개정의 결과가 다시 갈라 같은 재료가 아니다(같은 요청 두 번이 같은 바이트가 아니다)
)

// BackfillNotMediaOnlyError 는 조건부 개정(fd attach --backfill 전용)이 첨부 줄 값 치환 밖을 바꾼 거절이다(400). 아무것도 안 썼다.
type BackfillNotMediaOnlyError struct{ Project, ItemID string }

func (e *BackfillNotMediaOnlyError) Error() string {
	return fmt.Sprintf("항목 %s/%s: 조건부 개정은 이관 전 경로 첨부 줄 값을 참조로 바꾸는 것만 받는다", clip(e.Project, 64), clip(e.ItemID, 64))
}

// amendCheck 는 amend 의 본문 판정이다(store.AmendPatch.Check - 같은 Tx 의 지금 본문 old 로 부른다). 판정이 없으면 nil 이다.
//
//	title · paths 만     판정 없음
//	body 만(옛 경로)     손 꼴 판정 + 결정 덩이 재제출 비교
//	body + 칸            자유 본문 + 칸으로 짓기 → 다시 읽기(지금 본문은 미리보기 값만 본다)
//	칸만                 board.Merge(지금 본문) → 다시 읽기. 지금 결정이 비정본이면 amend_needs_body
//	조건부(backfill)     board.MediaOnlyRewrite(지금, 새) - 아니면 backfill_not_media_only
//
// 판정하는 세 갈래 모두 지금 본문에 이미 적힌 미리보기 값(board.PreviewValues(old))은 꼴을 재지 않는다(cardPart.Kept) - 개정은 새로 생긴
// 미리보기 값만 잰다.
func amendCheck(in AmendInput) func(old string) (*string, error) {
	switch {
	case in.ExpectBodySHA256 != "" && in.Body != nil:
		return func(old string) (*string, error) {
			if !board.MediaOnlyRewrite(old, *in.Body) {
				return nil, &BackfillNotMediaOnlyError{Project: in.Project, ItemID: in.ItemID}
			}
			return nil, nil
		}
	case in.Card != nil && !in.Card.Empty() && in.Body == nil:
		return func(old string) (*string, error) {
			free, final, ok := board.Merge(old, *in.Card)
			if !ok {
				return nil, &CardConventionError{What: "amend", Suggest: board.SuggestDecision(old), Problems: []board.Problem{{
					Code: CodeAmendNeedsBody, Where: "본문",
					Why: "지금 본문의 결정 덩이가 정본 꼴이 아니라 칸만 갈아 끼울 수 없다",
					Fix: "body(결정 꼴 줄을 뺀 자유 본문)와 decision 칸을 함께 보내라 - suggest 가 서버가 읽은 결정이다"}}}
			}
			// 결정 칸을 안 보낸 개정은 지금 본문의 결정을 그대로 다시 짓는다 - 질문 도구 결정도 그대로 둘 수 있다(lines 만 고치는 개정).
			v := judgeCardWrite("amend", []cardPart{{Body: free, Fields: &final, Kept: board.PreviewValues(old), ToolOrigin: in.Card.Decision == nil}})
			if v.Err != nil {
				return nil, v.Err
			}
			if !board.MergeStable(free, final) {
				return nil, &CardConventionError{What: "amend", Problems: []board.Problem{{
					Code: CodeLinesBoundary, Where: "본문",
					Why: "이 개정 뒤 자유 본문 끝의 규약 줄이 lines 덩이로 읽힌다 - 같은 요청을 다시 보내면 그 자유 글 줄까지 지운다",
					Fix: "body(자유 본문 - 남길 규약 줄을 다른 글 뒤로 옮기거나 lines 칸으로)와 lines 칸을 함께 보내라"}}}
			}
			return &v.Bodies[0], nil
		}
	case in.Body != nil:
		return func(old string) (*string, error) {
			part := cardPart{Body: *in.Body, Fields: in.Card, Kept: board.PreviewValues(old)}
			if in.Card == nil || in.Card.Empty() {
				part.Resubmit = &old
			}
			v := judgeCardWrite("amend", []cardPart{part})
			if v.Err != nil {
				return nil, v.Err
			}
			return &v.Bodies[0], nil
		}
	}
	return nil
}

// judgeFollowupCards 는 마무리 후속의 카드 규약 판정이다. 잇기로 분류된 후속에 칸이 실렸는지는 **원 요청**(in.Followups)으로 잰다 -
// 분류 결과(plan.Link)에는 id 뿐이다. 통과면 지은 본문을 plan.Create[i].Item.Body 에 대입한다(트랜잭션이 읽는 원소 - 값 사본이 아니다).
func judgeFollowupCards(in FinishInput, plan *followupPlan) error {
	at := make(map[string]int, len(in.Followups))
	for i, f := range in.Followups {
		at[f.ID] = i
	}
	var linkProblems []board.Problem
	for _, l := range plan.Link {
		i := at[l.ID]
		if f := in.Followups[i]; f.Card != nil && !f.Card.Empty() {
			linkProblems = append(linkProblems, board.Problem{Code: CodeFollowupLinkFields,
				Where: fmt.Sprintf("%d번째 후속(%s)", i+1, clip(l.ID, 64)),
				Why:   "이 후속은 이 세션이 만든 열린 카드에 잇는다 - 잇기는 기존 카드 본문을 안 덮는다",
				Fix:   "그 후속에서 decision · lines 를 빼라. 그 카드의 결정을 바꾸려면 amend 의 decision 칸으로"})
		}
	}
	parts := make([]cardPart, 0, len(plan.Create))
	for _, c := range plan.Create {
		parts = append(parts, cardPart{Where: fmt.Sprintf("%d번째 후속(%s)", c.Index, clip(c.Item.ID, 64)),
			Body: c.Item.Body, Fields: c.Item.Card, AddLabels: c.Item.Labels})
	}
	v := judgeCardWrite("finish", parts)
	if len(linkProblems) > 0 {
		e := &CardConventionError{What: "finish", Problems: linkProblems}
		if ce, ok := v.Err.(*CardConventionError); ok {
			e.Problems, e.Suggest = append(e.Problems, ce.Problems...), ce.Suggest
		}
		return e
	}
	if v.Err != nil {
		return v.Err
	}
	for i := range plan.Create {
		plan.Create[i].Item.Body = v.Bodies[i]
	}
	return nil
}
