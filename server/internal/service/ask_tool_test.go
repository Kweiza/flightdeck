package service

import (
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/kweiza/flightdeck/internal/board"
	"github.com/kweiza/flightdeck/internal/judge"
	"github.com/kweiza/flightdeck/internal/model"
)

// 질문 도구 카드(결정 칸 origin: tool · 꼬리표 src:ask-tool - cmd/fd 의 hook_askq.go)를 실제 원장으로 잰다.

func askToolDecision() board.DecisionInput {
	return board.DecisionInput{Origin: board.DecisionOriginTool, Question: "배포 방식을 고르세요", Background: "질문 도구로 물었다",
		Options: []board.OptionInput{{Name: "빠른 길", Body: "오늘"}, {Name: "느린 길", Body: "다음 주"}}}
}

// 질문 도구 꼴은 추천 없이 서고(추천 절 「추천 없음(질문 도구)」 · 사람 차례), 그 대화의 도구 답(interp tool)이 같은 Tx 에서 카드를 닫는다.
// 여럿 고름 카드(본문 「여럿 고름」 줄)는 choices 를 받는다.
func TestAskToolCardOpensWithoutARecommendationAndClosesOnTheAnswer(t *testing.T) {
	f := newAckFixture(t)
	proj := f.id["proj"]
	in := askToolDecision()
	if _, err := f.s.AddItem(ownerDevice(), AddItemInput{Project: "p", SessionID: proj, ID: "ask-tool-000000000001", Title: "배포 방식을 고르세요",
		Labels: []string{board.SrcAskTool}, Card: &board.CardFields{Decision: &in}}); err != nil {
		t.Fatal(err)
	}
	it := f.itemOf(t, "ask-tool-000000000001")
	if !strings.Contains(it.Body, "### 추천\n"+board.ToolNoRecommend+"\n선택: 빠른 길 | 느린 길") || !slices.Contains(it.Labels, judge.StatusHuman) {
		t.Fatalf("질문 도구 카드 = %q %v", it.Body, it.Labels)
	}
	if _, d, _, ok := board.Parts(it.Body); !ok || d == nil || d.Origin != board.DecisionOriginTool {
		t.Fatalf("지은 결정이 정본으로 다시 안 읽힌다: %v %+v", ok, d)
	}
	f.beat(t, proj)
	var found bool
	for _, c := range f.s.NoticeAsks(ownerDevice(), proj, "cc-p").Open {
		if c.Item == "ask-tool-000000000001" {
			found = c.AskHash == board.DecisionAskHash("배포 방식을 고르세요", in) && c.Recommend == ""
		}
	}
	if !found {
		t.Fatal("질문 도구 카드가 이 대화의 열린 물음에 없거나 지문 · 추천이 다르다")
	}
	act := f.chatIn(t, "ask-tool-000000000001", board.ActChoose, "느린 길", proj, "cc-p", 1)
	act.Interp = judge.InterpTool
	res, err := actResult(f.s.HumanAct(ownerDevice(), act))
	if err != nil || res.Outcome != OutcomeChosen || f.itemOf(t, "ask-tool-000000000001").State != model.ItemDone {
		t.Fatalf("도구 답 = %+v %v · 상태 %s - 고르고 닫혀야 한다", res.Outcome, err, f.itemOf(t, "ask-tool-000000000001").State)
	}

	multi := askToolDecision()
	if _, err := f.s.AddItem(ownerDevice(), AddItemInput{Project: "p", SessionID: proj, ID: "ask-tool-000000000002", Title: "여럿",
		Body: board.MultiChoiceLine, Labels: []string{board.SrcAskTool}, Card: &board.CardFields{Decision: &multi}}); err != nil {
		t.Fatal(err)
	}
	f.beat(t, proj)
	act = f.chatIn(t, "ask-tool-000000000002", board.ActChoose, "", proj, "cc-p", 2)
	act.Interp, act.Choices = judge.InterpTool, []string{"느린 길", "빠른 길"}
	if res, err := actResult(f.s.HumanAct(ownerDevice(), act)); err != nil || res.View.Chosen != "빠른 길"+board.ChoiceSep+"느린 길" ||
		f.itemOf(t, "ask-tool-000000000002").State != model.ItemDone {
		t.Fatalf("여럿 고른 도구 답 = %+v %v", res.View.Chosen, err)
	}
}

// 질문 도구 꼴은 다른 결정 카드의 추천 필수를 풀지 않는다: 꼬리표 없는 새 카드 · 결정을 보내는 개정은 decision_origin(쓰기 0), 질문 도구
// 꼴에 추천을 실은 것은 decision_recommend. 질문 도구 카드의 lines 만 개정은 결정을 그대로 둔다.
func TestAskToolOriginDoesNotLoosenOtherDecisions(t *testing.T) {
	f := newAckFixture(t)
	proj := f.id["proj"]
	in := askToolDecision()
	_, err := f.s.AddItem(ownerDevice(), AddItemInput{Project: "p", SessionID: proj, ID: "plain", Title: "t", Card: &board.CardFields{Decision: &in}})
	wantConvention(t, "꼬리표 없는 질문 도구 꼴", err, board.CodeDecisionOrigin)
	if _, e := f.s.ShowItem(ctx(), ShowInput{Project: "p", ItemID: "plain"}); e == nil {
		t.Fatal("거절된 카드가 생겼다")
	}
	withRec := askToolDecision()
	withRec.Recommend = board.RecommendInput{Name: "빠른 길", Why: "오늘"}
	_, err = f.s.AddItem(ownerDevice(), AddItemInput{Project: "p", SessionID: proj, ID: "rec", Title: "t", Labels: []string{board.SrcAskTool},
		Card: &board.CardFields{Decision: &withRec}})
	wantConvention(t, "추천 실은 질문 도구 꼴", err, board.CodeDecisionRecommend)

	if _, err := f.s.AddItem(ownerDevice(), AddItemInput{Project: "p", SessionID: proj, ID: "tool", Title: "t", Labels: []string{board.SrcAskTool},
		Card: &board.CardFields{Decision: &in}}); err != nil {
		t.Fatal(err)
	}
	again := askToolDecision()
	again.Question = "다른 질문"
	_, err = f.s.AmendItem(ctx(), AmendInput{Project: "p", SessionID: proj, ItemID: "tool", Reason: "고침", Card: &board.CardFields{Decision: &again}})
	wantConvention(t, "결정을 보내는 개정", err, board.CodeDecisionOrigin)
	human := []string{"확인할 것"}
	if _, err := f.s.AmendItem(ctx(), AmendInput{Project: "p", SessionID: proj, ItemID: "tool", Reason: "고침",
		Card: &board.CardFields{Lines: &board.LinesInput{Human: &human}}}); err != nil {
		t.Fatalf("질문 도구 카드의 lines 만 개정 = %v", err)
	}
	if b := f.itemOf(t, "tool").Body; !strings.Contains(b, board.ToolNoRecommend) || !strings.Contains(b, "사람: 확인할 것") {
		t.Fatalf("lines 개정 뒤 본문 = %q", b)
	}
}

func wantConvention(t *testing.T, what string, err error, code string) {
	t.Helper()
	var ce *CardConventionError
	if !errors.As(err, &ce) || !slices.ContainsFunc(ce.Problems, func(p board.Problem) bool { return p.Code == code }) {
		t.Fatalf("%s: %T %v, want %s", what, err, err, code)
	}
}

// 후속의 질문 도구 꼴은 판정 한 자리(judgeFollowupCards)에서 decision_origin 이다.
func TestAskToolOriginRefusedInFollowups(t *testing.T) {
	in := askToolDecision()
	v := judgeCardWrite("finish", []cardPart{{Where: "후속", Fields: &board.CardFields{Decision: &in}, AddLabels: []string{board.SrcAskTool}}})
	var ce *CardConventionError
	if !errors.As(v.Err, &ce) || ce.Problems[0].Code != board.CodeDecisionOrigin {
		t.Fatalf("후속의 질문 도구 꼴 = %v", v.Err)
	}
}
