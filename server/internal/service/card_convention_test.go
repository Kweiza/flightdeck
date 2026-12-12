package service

import (
	"errors"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/kweiza/flightdeck/internal/board"
	"github.com/kweiza/flightdeck/internal/model"
	"github.com/kweiza/flightdeck/internal/store"
)

// 카드 규약 관문(card_convention.go)의 배선 시험이다. 기대 본문 바이트는 이 파일의 글로 고정한다(Compose 에서 가져오지 않는다).

func ccDecision() *board.DecisionInput {
	return &board.DecisionInput{
		Question: "어느 쪽?", Background: "둘이 있다.",
		Options:   []board.OptionInput{{Name: "가", Body: "가 설명"}, {Name: "나", Body: "나 설명"}},
		Recommend: board.RecommendInput{Name: "나", Why: "나가 낫다."},
		Judges:    []board.JudgeInput{{Who: "Opus", Pick: "나", Why: "싸다"}},
	}
}

// ccDecisionBody 는 ccDecision 의 정본 바이트다(자유 본문 없음).
const ccDecisionBody = "### 질문\n어느 쪽?\n### 배경\n둘이 있다.\n### 보기: 가\n가 설명\n### 보기: 나 (추천)\n나 설명\n### 추천\n→ 나\n나가 낫다.\n" +
	"Opus: 나 - 싸다\n선택: 가 | 나 (추천)"

// legacyDecisionBody 는 사건 꼴(옛 비정본 결정)이다 - 원장에 직접 둔다(새 쓰기는 이 꼴을 거절한다).
// legacyDecisionBody 는 보드가 결정으로 읽지만 정본 꼴이 아닌 옛 손 결정이다(콜론 꼴 · `/` 로 가른 선택 줄).
const legacyDecisionBody = "질문: 무엇?\n보기:\n- 가: 하나\n- 나: 둘\n선택: 가 / 나"

func asCardErr(t *testing.T, err error) *CardConventionError {
	t.Helper()
	var ce *CardConventionError
	if !errors.As(err, &ce) {
		t.Fatalf("card_convention 거절이어야 한다: %v", err)
	}
	return ce
}

func cardCodes(ce *CardConventionError) []string {
	var out []string
	for _, p := range ce.Problems {
		out = append(out, p.Code)
	}
	return out
}

// ccSvc 는 프로젝트 p · q 와 소유자 계정이 등록된 서비스다(세션 없는 쓰기는 프로젝트를 만들지 않는다). 결정 칸 카드는 사람 차례로 들어
// 담당자가 있어야 하므로 소유자 계정을 둔다(ccOwner).
func ccSvc(t *testing.T) (*Service, *store.Store) {
	t.Helper()
	s, st := newSvc(t)
	for _, id := range []string{"p", "q"} {
		if err := st.UpsertProject(ctx(), model.Project{ID: id, Path: "/repo/" + id, DefaultBranch: "main"}); err != nil {
			t.Fatal(err)
		}
	}
	ccOwner(t, st)
	return s, st
}

// ccOwner 는 소유자 계정을 둔다 - 결정 칸 카드(사람 차례)의 담당자 기본값이다.
func ccOwner(t *testing.T, st *store.Store) {
	t.Helper()
	rawExec(t, st, `INSERT INTO account(id, login, display_name, role, created_at) VALUES ('owner', 'owner', 'owner', 'admin', '2026-01-01T00:00:00.000000Z')`)
}

func eventCount(t *testing.T, st *store.Store) int {
	return countRows(t, st, `SELECT count(*) FROM event`)
}

func TestAddCardConvention(t *testing.T) {
	s, st := ccSvc(t)
	t.Run("손 꼴 결정은 정확해도 거절 - 행 · 이벤트 0 · suggest", func(t *testing.T) {
		ev := eventCount(t, st)
		_, err := s.AddItem(ctx(), AddItemInput{Project: "p", ID: "hand", Title: "t", Body: ccDecisionBody})
		ce := asCardErr(t, err)
		if !slices.Contains(cardCodes(ce), board.CodeDecisionHandwritten) || ce.Suggest == nil || len(ce.Suggest.Options) != 2 {
			t.Fatalf("%v suggest=%+v", cardCodes(ce), ce.Suggest)
		}
		if n := countRows(t, st, `SELECT count(*) FROM item WHERE id = 'hand'`); n != 0 || eventCount(t, st) != ev {
			t.Fatalf("거절인데 항목 %d · 이벤트 %d→%d", n, ev, eventCount(t, st))
		}
	})
	t.Run("칸 경로 - body 없이 decision 만, 저장 바이트", func(t *testing.T) {
		if _, err := s.AddItem(ctx(), AddItemInput{Project: "p", ID: "dec", Title: "t", Card: &board.CardFields{Decision: ccDecision()}}); err != nil {
			t.Fatal(err)
		}
		if it, _ := st.GetItem(ctx(), "p", "dec"); it.Body != ccDecisionBody {
			t.Fatalf("저장 본문\n got %q\nwant %q", it.Body, ccDecisionBody)
		}
	})
	t.Run("칸 경로 - 자유 본문 + lines", func(t *testing.T) {
		h := []string{"본다"}
		if _, err := s.AddItem(ctx(), AddItemInput{Project: "p", ID: "lines", Title: "t", Body: "할 일",
			Card: &board.CardFields{Lines: &board.LinesInput{Human: &h}}}); err != nil {
			t.Fatal(err)
		}
		if it, _ := st.GetItem(ctx(), "p", "lines"); it.Body != "할 일\n\n사람: 본다" {
			t.Fatalf("%q", it.Body)
		}
	})
	t.Run("칸 경로 - 자유 본문에 결정 꼴은 decision_twice", func(t *testing.T) {
		_, err := s.AddItem(ctx(), AddItemInput{Project: "p", ID: "twice", Title: "t", Body: "### 질문\nx", Card: &board.CardFields{Decision: ccDecision()}})
		if !slices.Contains(cardCodes(asCardErr(t, err)), board.CodeDecisionTwice) {
			t.Fatal("decision_twice 가 아니다")
		}
	})
	t.Run("status: 꼬리표 대소문자", func(t *testing.T) {
		_, err := s.AddItem(ctx(), AddItemInput{Project: "p", ID: "lab", Title: "t", Body: "b", Labels: []string{"Status:Human"}})
		ce := asCardErr(t, err)
		if !slices.Contains(cardCodes(ce), "label_status_case") {
			t.Fatalf("%v", cardCodes(ce))
		}
	})
	t.Run("결정 없는 본문은 그대로", func(t *testing.T) {
		if _, err := s.AddItem(ctx(), AddItemInput{Project: "p", ID: "plain", Title: "t", Body: "그냥 일\n그림: /x/a.png"}); err != nil {
			t.Fatal(err)
		}
	})
}

// TestAddCardRefusalComesAfterReplay 는 반환 시점이다: 같은 업무 멱등 키의 기록(규약 앞 판에서 성공한 요청)은 판정보다 먼저 재생된다.
func TestAddCardRefusalComesAfterReplay(t *testing.T) {
	s, st := ccSvc(t)
	idem := TxIdem{Key: "k-card", FP: "fp-k-card", ContentType: "application/json; charset=utf-8", TTL: time.Hour, Max: 64}
	first, err := s.AddAsk(ctx(), AddItemInput{Project: "p", ID: "old", Title: "t", Body: "옛 판에서 받은 본문"}, idem)
	if err != nil || first.Replayed {
		t.Fatalf("첫 등록: %v %+v", err, first)
	}
	// 같은 키 · 같은 지문의 재시도가 지금은 거절될 본문을 실었다 - 재생이어야 한다(판정 응답이 재생을 깨지 않는다).
	again, err := s.AddAsk(ctx(), AddItemInput{Project: "p", ID: "old", Title: "t", Body: legacyDecisionBody}, idem)
	if err != nil || !again.Replayed || again.Status != 201 {
		t.Fatalf("재생이 아니다: %v %+v", err, again)
	}
	if n := countRows(t, st, `SELECT count(*) FROM item WHERE id = 'old'`); n != 1 {
		t.Fatalf("항목 %d", n)
	}
}

// finishFixture 는 선점한 항목 하나와 이 세션이 그 뒤 만든 열린 항목(잇기 후보) 하나다.
func finishFixture(t *testing.T) (*Service, *store.Store, string) {
	t.Helper()
	s, st := newSvc(t)
	repo, wt := newRepoWithWorktree(t, "feat")
	me := openSession(t, s, "p", repo, wt, "cc-1", "트랙")
	addItem(t, s, "p", "work", nil, nil)
	claimed(t, s, "p", me.Session.ID, "work")
	if _, err := s.AddItem(ctx(), AddItemInput{Project: "p", SessionID: me.Session.ID, ID: "spawned", Title: "t", Body: "b"}); err != nil {
		t.Fatal(err)
	}
	ccOwner(t, st)
	return s, st, me.Session.ID
}

func TestFinishCardConventionRefusesWhole(t *testing.T) {
	s, st, sess := finishFixture(t)
	gates := 0
	s.afterGate = func() { gates++ }
	evBefore := countRows(t, st, `SELECT count(*) FROM event WHERE kind <> 'item.finish.refused'`)
	_, err := s.Finish(ctx(), FinishInput{Project: "p", SessionID: sess, ItemID: "work", Outcome: model.ItemDone, Body: "판단 본문",
		Followups: []FollowupInput{
			{ID: "spawned"},
			{ID: "f-bad", Title: "t", Body: "선택: 예 | 아니오"},
			{ID: "f-ok", Title: "t", Body: "좋다"},
		}})
	ce := asCardErr(t, err)
	if !slices.Contains(cardCodes(ce), board.CodeChoiceWithout) || !strings.Contains(ce.Problems[0].Where, "2번째 후속(f-bad)") {
		t.Fatalf("%+v", ce.Problems)
	}
	if gates != 0 {
		t.Fatalf("거절인데 쓰기 Tx 앞 끼움 자리를 %d 번 지났다", gates)
	}
	if n := countRows(t, st, `SELECT count(*) FROM judgment`); n != 0 {
		t.Fatalf("판단 %d", n)
	}
	if n := countRows(t, st, `SELECT count(*) FROM item WHERE id IN ('f-bad', 'f-ok')`); n != 0 {
		t.Fatalf("후속 %d", n)
	}
	if n := countRows(t, st, `SELECT count(*) FROM item WHERE id = 'work' AND state = 'claimed'`); n != 1 {
		t.Fatal("항목이 선점 상태가 아니다")
	}
	if n := countRows(t, st, `SELECT count(*) FROM claim WHERE item_id = 'work'`); n != 1 {
		t.Fatalf("선점 행 %d", n)
	}
	if got := countRows(t, st, `SELECT count(*) FROM event WHERE kind <> 'item.finish.refused'`); got != evBefore {
		t.Fatalf("업무 이벤트 %d → %d", evBefore, got)
	}
	if n := countRows(t, st, `SELECT count(*) FROM event WHERE kind = 'item.finish.refused' AND payload LIKE '%card-convention%'`); n != 1 {
		t.Fatalf("거절 이벤트 %d", n)
	}
}

func TestFinishCardFollowupStoredBytes(t *testing.T) {
	s, st, sess := finishFixture(t)
	if _, err := s.Finish(ctx(), FinishInput{Project: "p", SessionID: sess, ItemID: "work", Outcome: model.ItemDone, Body: "판단",
		Followups: []FollowupInput{{ID: "spawned"}, {ID: "f-dec", Title: "고를 일", Card: &board.CardFields{Decision: ccDecision()}}}}); err != nil {
		t.Fatal(err)
	}
	if it, _ := st.GetItem(ctx(), "p", "f-dec"); it.Body != ccDecisionBody {
		t.Fatalf("후속 저장 본문(값 사본 대입이면 빈다)\n got %q\nwant %q", it.Body, ccDecisionBody)
	}
}

func TestFinishLinkFollowupWithFields(t *testing.T) {
	s, st, sess := finishFixture(t)
	h := []string{"x"}
	_, err := s.Finish(ctx(), FinishInput{Project: "p", SessionID: sess, ItemID: "work", Outcome: model.ItemDone, Body: "판단",
		Followups: []FollowupInput{{ID: "spawned", Card: &board.CardFields{Lines: &board.LinesInput{Human: &h}}}}})
	if !slices.Contains(cardCodes(asCardErr(t, err)), CodeFollowupLinkFields) {
		t.Fatal("followup_link_fields 가 아니다")
	}
	if n := countRows(t, st, `SELECT count(*) FROM judgment`); n != 0 {
		t.Fatalf("판단 %d", n)
	}
}

// TestFinishEligibilityBeforeCard 는 후속 자격 관문(classifyFollowups - 교차 프로젝트 관문이 같은 함수 안이다)이 카드 판정보다 먼저인지 잰다:
// 이을 자격 없는 기존 항목을 실은 후속은 본문이 규약을 어겨도 자격 거절이다.
func TestFinishEligibilityBeforeCard(t *testing.T) {
	s, st, sess := finishFixture(t)
	seedLegacy(t, st, "theirs", "남의 항목")
	_, err := s.Finish(ctx(), FinishInput{Project: "p", SessionID: sess, ItemID: "work", Outcome: model.ItemDone, Body: "판단",
		Followups: []FollowupInput{{ID: "spawned"}, {ID: "theirs", Title: "t", Body: legacyDecisionBody}}})
	var ce *CardConventionError
	var ref *RefusedError
	if errors.As(err, &ce) || !errors.As(err, &ref) {
		t.Fatalf("자격 관문이 먼저여야 한다: %v", err)
	}
}

func seedLegacy(t *testing.T, st *store.Store, id, body string) {
	t.Helper()
	if err := st.Tx(ctx(), func(x *store.Tx) error {
		return x.AddItem(model.Item{Project: "p", ID: id, Title: id, Body: body, State: model.ItemOpen})
	}); err != nil {
		t.Fatal(err)
	}
}

func amendBody(t *testing.T, st *store.Store, id string) string {
	t.Helper()
	it, err := st.GetItem(ctx(), "p", id)
	if err != nil {
		t.Fatal(err)
	}
	return it.Body
}

func TestAmendCardConvention(t *testing.T) {
	s, st := ccSvc(t)
	if _, err := s.AddItem(ctx(), AddItemInput{Project: "p", ID: "c", Title: "t", Body: "앞 글", Card: &board.CardFields{Decision: ccDecision()}}); err != nil {
		t.Fatal(err)
	}
	canon := "앞 글\n\n" + ccDecisionBody
	ptr := func(s string) *string { return &s }
	t.Run("칸만 - Merge 결과 저장", func(t *testing.T) {
		h := []string{"본다"}
		if _, err := s.AmendItem(ctx(), AmendInput{Project: "p", ItemID: "c", Reason: "r", Card: &board.CardFields{Lines: &board.LinesInput{Human: &h}}}); err != nil {
			t.Fatal(err)
		}
		if got := amendBody(t, st, "c"); got != canon+"\n\n사람: 본다" {
			t.Fatalf("%q", got)
		}
	})
	t.Run("옛 경로 - 같은 덩이 재제출 통과", func(t *testing.T) {
		if _, err := s.AmendItem(ctx(), AmendInput{Project: "p", ItemID: "c", Reason: "r", Body: ptr("고친 앞 글\n\n" + ccDecisionBody)}); err != nil {
			t.Fatal(err)
		}
	})
	t.Run("옛 경로 - 덩이 바꿈 거절", func(t *testing.T) {
		changed := strings.Replace(ccDecisionBody, "어느 쪽?", "어디?", 1)
		_, err := s.AmendItem(ctx(), AmendInput{Project: "p", ItemID: "c", Reason: "r", Body: &changed})
		if !slices.Contains(cardCodes(asCardErr(t, err)), board.CodeDecisionHandwritten) {
			t.Fatal("덩이 바꿈이 지나갔다")
		}
		if got := amendBody(t, st, "c"); got != "고친 앞 글\n\n"+ccDecisionBody {
			t.Fatalf("거절인데 바뀌었다: %q", got)
		}
	})
	t.Run("옛 경로 - 덩이 지움 통과", func(t *testing.T) {
		if _, err := s.AmendItem(ctx(), AmendInput{Project: "p", ItemID: "c", Reason: "r", Body: ptr("결정 없음")}); err != nil {
			t.Fatal(err)
		}
	})
	seedLegacy(t, st, "old", legacyDecisionBody)
	t.Run("옛 비정본에 칸만 - amend_needs_body + suggest", func(t *testing.T) {
		h := []string{"x"}
		_, err := s.AmendItem(ctx(), AmendInput{Project: "p", ItemID: "old", Reason: "r", Card: &board.CardFields{Lines: &board.LinesInput{Human: &h}}})
		ce := asCardErr(t, err)
		if !slices.Contains(cardCodes(ce), CodeAmendNeedsBody) || ce.Suggest == nil {
			t.Fatalf("%v", cardCodes(ce))
		}
	})
	t.Run("옛 비정본 - 제목만 · 같은 본문 재제출", func(t *testing.T) {
		if _, err := s.AmendItem(ctx(), AmendInput{Project: "p", ItemID: "old", Reason: "r", Title: ptr("새 제목")}); err != nil {
			t.Fatal(err)
		}
		if _, err := s.AmendItem(ctx(), AmendInput{Project: "p", ItemID: "old", Reason: "r", Body: ptr("앞에 더함\n\n" + legacyDecisionBody + "\n\n## 메모\n덧붙임")}); err != nil {
			t.Fatalf("저장된 덩이 그대로 재제출(앞 · `## ` 머리 아래 덧붙임): %v", err)
		}
	})
	t.Run("옛 비정본 - 덩이 바로 뒤 덧붙임은 보기 글이 된다 - 거절", func(t *testing.T) {
		cur := amendBody(t, st, "old")
		_, err := s.AmendItem(ctx(), AmendInput{Project: "p", ItemID: "old", Reason: "r", Body: ptr(strings.Replace(cur, "선택: 가 / 나", "선택: 가 / 나\n덧붙임", 1))})
		if !slices.Contains(cardCodes(asCardErr(t, err)), board.CodeDecisionHandwritten) {
			t.Fatal("보기 글을 바꾼 덧붙임이 지나갔다")
		}
	})
}

// TestAmendKeepsPreviewLinesAlreadyWritten 은 개정이 새로 생긴 미리보기 값만 재는지다: 0.103 까지 관문이 받던 주소 뒤만 적은 줄(`?tab=1`)이 든 옛
// 카드는 그 줄을 둔 채 손 본문으로도(같은 줄 그대로) · lines 칸만으로도(커밋 줄 더하기 - 옛 줄은 Merge 가 그대로 싣는다) · 본문 + 칸으로도
// 개정된다. 같은 개정에 새로 적은 상대 값은 그것만 400 line_preview 로 거절하고 본문 그대로다. add 는 그 꼴을 그대로 거절한다(새 규칙).
func TestAmendKeepsPreviewLinesAlreadyWritten(t *testing.T) {
	s, st := ccSvc(t)
	const old = "본문\n\n미리보기: ?tab=1"
	ptr := func(s string) *string { return &s }
	refusedOnly := func(t *testing.T, err error, id, want string) {
		t.Helper()
		ce := asCardErr(t, err)
		if len(ce.Problems) != 1 || ce.Problems[0].Code != board.CodeLinePreview || !strings.Contains(ce.Problems[0].Text, want) {
			t.Fatalf("새로 적은 상대 값 %q 하나만 line_preview 로 거절해야 한다: %+v", want, ce.Problems)
		}
		if got := amendBody(t, st, id); got != old {
			t.Fatalf("거절인데 바뀌었다: %q", got)
		}
	}
	t.Run("손 본문", func(t *testing.T) {
		seedLegacy(t, st, "hand", old)
		_, err := s.AmendItem(ctx(), AmendInput{Project: "p", ItemID: "hand", Reason: "r", Body: ptr(old + "\n미리보기: /new")})
		refusedOnly(t, err, "hand", "/new")
		if _, err := s.AmendItem(ctx(), AmendInput{Project: "p", ItemID: "hand", Reason: "r", Body: ptr("본문 고침\n\n미리보기: ?tab=1")}); err != nil {
			t.Fatalf("옛 미리보기 줄을 둔 손 본문 개정: %v", err)
		}
		if got := amendBody(t, st, "hand"); got != "본문 고침\n\n미리보기: ?tab=1" {
			t.Fatalf("%q", got)
		}
	})
	t.Run("lines 칸만", func(t *testing.T) {
		seedLegacy(t, st, "lines", old)
		_, err := s.AmendItem(ctx(), AmendInput{Project: "p", ItemID: "lines", Reason: "r",
			Card: &board.CardFields{Lines: &board.LinesInput{Preview: &[]string{"?tab=2"}}}})
		refusedOnly(t, err, "lines", "?tab=2")
		if _, err := s.AmendItem(ctx(), AmendInput{Project: "p", ItemID: "lines", Reason: "r",
			Card: &board.CardFields{Lines: &board.LinesInput{Commit: &[]string{"abc1234"}}}}); err != nil {
			t.Fatalf("옛 미리보기 줄이 든 카드의 커밋 줄 개정: %v", err)
		}
		if got := amendBody(t, st, "lines"); got != old+"\n\n커밋: abc1234" {
			t.Fatalf("%q", got)
		}
	})
	t.Run("본문 + 칸", func(t *testing.T) {
		seedLegacy(t, st, "both", old)
		if _, err := s.AmendItem(ctx(), AmendInput{Project: "p", ItemID: "both", Reason: "r", Body: ptr(old),
			Card: &board.CardFields{Lines: &board.LinesInput{Commit: &[]string{"abc1234"}}}}); err != nil {
			t.Fatalf("옛 미리보기 줄을 둔 본문 + 칸 개정: %v", err)
		}
	})
	t.Run("add 는 새 규칙", func(t *testing.T) {
		_, err := s.AddItem(ctx(), AddItemInput{Project: "p", ID: "new-hand", Title: "t", Body: old})
		if !slices.Contains(cardCodes(asCardErr(t, err)), board.CodeLinePreview) {
			t.Fatal("add 손 본문의 상대 미리보기가 지나갔다")
		}
		_, err = s.AddItem(ctx(), AddItemInput{Project: "p", ID: "new-lines", Title: "t", Body: "본문",
			Card: &board.CardFields{Lines: &board.LinesInput{Preview: &[]string{"?tab=1"}}}})
		if !slices.Contains(cardCodes(asCardErr(t, err)), board.CodeLinePreview) {
			t.Fatal("add lines 칸의 상대 미리보기가 지나갔다")
		}
	})
}

// TestAmendResubmitTailChangesDecision 은 정본 덩이 뒤에 붙여 보드의 결정 묶음을 바꾸는 꼬리(판정자 줄 · 빈 줄 뒤 메모 · 옛 콜론 꼴 꼬리 목록)
// 를 옛 경로 개정이 거절하는지 잰다 - 덩이 바이트만 같아 지나가던 길이다. 거절이면 저장 본문 그대로다.
func TestAmendResubmitTailChangesDecision(t *testing.T) {
	s, st := ccSvc(t)
	if _, err := s.AddItem(ctx(), AddItemInput{Project: "p", ID: "c", Title: "t", Card: &board.CardFields{Decision: ccDecision()}}); err != nil {
		t.Fatal(err)
	}
	seedLegacy(t, st, "colon", "질문: q\n보기:\n- A: x\n- B: y")
	for _, c := range []struct{ name, id, tail string }{
		{"꼬리 판정자 줄", "c", "\nCodex: 가 - 사실 이쪽"},
		{"빈 줄 뒤 메모", "c", "\n\n메모 한 줄"},
		{"옛 콜론 꼴 꼬리 목록", "colon", "\n- C: 새 보기"},
	} {
		t.Run(c.name, func(t *testing.T) {
			cur := amendBody(t, st, c.id)
			body := cur + c.tail
			_, err := s.AmendItem(ctx(), AmendInput{Project: "p", ItemID: c.id, Reason: "r", Body: &body})
			if !slices.Contains(cardCodes(asCardErr(t, err)), board.CodeDecisionHandwritten) {
				t.Fatalf("꼬리가 지나갔다: %v", err)
			}
			if got := amendBody(t, st, c.id); got != cur {
				t.Fatalf("거절인데 바뀌었다: %q", got)
			}
		})
	}
	t.Run("## 머리 아래 메모는 통과", func(t *testing.T) {
		body := amendBody(t, st, "c") + "\n\n## 메모\n결정과 무관"
		if _, err := s.AmendItem(ctx(), AmendInput{Project: "p", ItemID: "c", Reason: "r", Body: &body}); err != nil {
			t.Fatal(err)
		}
	})
}

// TestPlainHeadingsAreNotHandDecisions 는 보드가 결정으로 안 읽는 보통 본문(「## 배경」 · 「질문: 왜 느린가?」 …)이 add · finish 후속 ·
// amend 어디서도 막히지 않는지 잰다.
func TestPlainHeadingsAreNotHandDecisions(t *testing.T) {
	bodies := []string{"## 배경\n지금 느리다.\n## 할 일\n고친다", "### 배경\n지금 느리다.", "## 질문들", "### 보기 좋게 다듬기", "# 추천 순서",
		"#추천도서", "배경: 회색", "질문: 왜 느린가?", "- 파일: server/x.go\n- 링크: 자료 폴더"}
	s, st, sess := finishFixture(t)
	for i, b := range bodies {
		if _, err := s.AddItem(ctx(), AddItemInput{Project: "p", ID: fmt.Sprintf("plain-%d", i), Title: "t", Body: b}); err != nil {
			t.Fatalf("add %q: %v", b, err)
		}
	}
	fus := []FollowupInput{{ID: "spawned"}}
	for i, b := range bodies {
		fus = append(fus, FollowupInput{ID: fmt.Sprintf("fu-%d", i), Title: "t", Body: b})
	}
	if _, err := s.Finish(ctx(), FinishInput{Project: "p", SessionID: sess, ItemID: "work", Outcome: model.ItemDone, Body: "판단", Followups: fus}); err != nil {
		t.Fatalf("finish: %v", err)
	}
	body := bodies[0] + "\n한 줄 더"
	if _, err := s.AmendItem(ctx(), AmendInput{Project: "p", ItemID: "plain-0", Reason: "r", Body: &body}); err != nil {
		t.Fatalf("amend: %v", err)
	}
	if n := countRows(t, st, `SELECT count(*) FROM item WHERE id LIKE 'fu-%'`); n != len(bodies) {
		t.Fatalf("후속 %d", n)
	}
}

// TestAmendLinesRetry 는 lines 칸 개정을 두 번 보내도 자유 글이 안 줄어드는지(`[]` 재시도), 다시 가르면 자유 글이 드러나는 개정은 쓰기 전에
// 거절되는지 잰다. 바이트는 표로 고정한다.
func TestAmendLinesRetry(t *testing.T) {
	s, st := ccSvc(t)
	empty := []string{}
	req := AmendInput{Project: "p", ItemID: "free", Reason: "r", Card: &board.CardFields{Lines: &board.LinesInput{Human: &empty}}}
	seedLegacy(t, st, "free", "소개\n사람: 본문 메모\n\n사람: 지울 일")
	for i := 0; i < 2; i++ {
		if _, err := s.AmendItem(ctx(), req); err != nil {
			t.Fatalf("%d 번째: %v", i+1, err)
		}
		if got := amendBody(t, st, "free"); got != "소개\n사람: 본문 메모" {
			t.Fatalf("%d 번째 뒤 %q", i+1, got)
		}
	}
	seedLegacy(t, st, "exposed", "A\n\n사람: x\n\n사람: y")
	req.ItemID = "exposed"
	_, err := s.AmendItem(ctx(), req)
	if !slices.Contains(cardCodes(asCardErr(t, err)), CodeLinesBoundary) {
		t.Fatalf("드러나는 개정이 지나갔다: %v", err)
	}
	if got := amendBody(t, st, "exposed"); got != "A\n\n사람: x\n\n사람: y" {
		t.Fatalf("거절인데 바뀌었다: %q", got)
	}
	seedLegacy(t, st, "commas", "할 일\n\n커밋: abc1234, def5678")
	h := []string{"본다"}
	if _, err := s.AmendItem(ctx(), AmendInput{Project: "p", ItemID: "commas", Reason: "r", Card: &board.CardFields{Lines: &board.LinesInput{Human: &h}}}); err != nil {
		t.Fatalf("옛 쉼표 커밋 줄이 무관한 개정을 막았다: %v", err)
	}
}

func TestConditionalAmendOrder(t *testing.T) {
	s, st := ccSvc(t)
	orig := "글\n그림: /x/a.png"
	moved := "글\n그림: (못 올림: a.png, 허용 밖)"
	seedLegacy(t, st, "m", orig)
	cond := func(body, sha string) error {
		_, err := s.AmendItem(ctx(), AmendInput{Project: "p", ItemID: "m", Reason: "r", Body: &body, ExpectBodySHA256: sha, ExpectOpen: true})
		return err
	}
	var condErr *store.AmendConditionError
	if err := cond(moved+"\n바꿔치기", store.BodyDigest("낡은")); !errors.As(err, &condErr) || condErr.Code != store.AmendBodyChanged {
		t.Fatalf("낡은 해시는 409 가 먼저: %v", err)
	}
	var bad *BackfillNotMediaOnlyError
	if err := cond(moved+"\n바꿔치기", store.BodyDigest(orig)); !errors.As(err, &bad) {
		t.Fatalf("바꿔치기: %v", err)
	}
	rawExec(t, st, `UPDATE item SET state = 'done' WHERE id = 'm'`)
	if err := cond(moved+"\n바꿔치기", store.BodyDigest(orig)); !errors.As(err, &condErr) || condErr.Code != store.AmendItemClosed {
		t.Fatalf("닫힌 항목은 409 가 먼저: %v", err)
	}
	rawExec(t, st, `UPDATE item SET state = 'open' WHERE id = 'm'`)
	if err := cond(moved, store.BodyDigest(orig)); err != nil {
		t.Fatalf("정상 이관: %v", err)
	}
	if amendBody(t, st, "m") != moved {
		t.Fatal("정상 이관이 안 썼다")
	}
}

func TestLabelStatusConvention(t *testing.T) {
	s, st := ccSvc(t)
	addItem(t, s, "p", "l", nil, nil)
	_, err := s.SetLabels(ctx(), LabelInput{Project: "p", ItemID: "l", Add: []string{"status:blocked"}})
	if !slices.Contains(cardCodes(asCardErr(t, err)), "label_status") {
		t.Fatal("모르는 status: 가 지나갔다")
	}
	_, err = s.SetLabels(ctx(), LabelInput{Project: "p", ItemID: "l", Add: []string{"Status:Human"}})
	if !slices.Contains(cardCodes(asCardErr(t, err)), "label_status_case") {
		t.Fatal("대소문자 다른 철자가 지나갔다")
	}
	// 아는 철자는 지난다(옛 철자 status:owner 의 새 이름 저장 · 담당자 채움은 assignee_test 가 잰다).
	if _, err := s.SetLabels(ctx(), LabelInput{Project: "p", ItemID: "l", Add: []string{"status:running", "아무 꼬리표"}}); err != nil {
		t.Fatal(err)
	}
	// 빼기는 무엇이든(원장의 어긋난 꼬리표를 걷는 길).
	rawExec(t, st, `UPDATE item SET labels = '["Status:Weird"]' WHERE id = 'l'`)
	if _, err := s.SetLabels(ctx(), LabelInput{Project: "p", ItemID: "l", Rm: []string{"Status:Weird"}}); err != nil {
		t.Fatalf("빼기가 막혔다: %v", err)
	}
}

// TestLegacyCardUntouchedPaths 는 판정하지 않는 길의 회귀다: 옛 비정본 결정 카드의 이동 · 제목 개정 · 꼬리표 빼기가 그대로 된다.
func TestLegacyCardUntouchedPaths(t *testing.T) {
	s, st := ccSvc(t)
	seedLegacy(t, st, "rev2", legacyDecisionBody)
	if _, err := s.SetLabels(ctx(), LabelInput{Project: "p", ItemID: "rev2", Add: []string{"x"}}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.SetLabels(ctx(), LabelInput{Project: "p", ItemID: "rev2", Rm: []string{"x"}}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.MoveItem(ctx(), MoveInput{Project: "p", ItemID: "rev2", To: "q"}); err != nil {
		t.Fatalf("이동: %v", err)
	}
	if it, err := st.GetItem(ctx(), "q", "rev2"); err != nil || it.Body != legacyDecisionBody {
		t.Fatalf("이동 뒤 본문: %q %v", it.Body, err)
	}
}

// TestCardGateCallGraph 는 카드 쓰기 문이 판정 한 자리(judgeCardWrite)를 부르고 결과를 버리지 않는지 소스로 잰다: 문 함수마다 judgeCardWrite
// (또는 그것을 부르는 judgeFollowupCards · amendCheck) 호출이 있고, 그 결과가 반환 · 오류 갈래로 이어진다(.Err 를 읽거나 오류를 return).
// TestCardGateCallGraph 는 카드 쓰기 판정 한 자리(judgeCardWrite)의 부르는 자리를 소스에서 모두 찾아, 결과를 버리지 않는지 잰다: 패키지의 어느
// 함수든 judgeCardWrite 를 부르면 그 결과 변수의 .Err 를 **return** 하는 문이 부름 수만큼 있어야 한다. 쓰기 문 넷(addItem · SetLabels ·
// judgeFollowupCards · amendCheck)은 부르는 자리에 반드시 있고, Finish 는 judgeFollowupCards 의 오류를 return 하며, AmendItem 은
// Check: amendCheck(...) 를 store 에 넘긴다.
func TestCardGateCallGraph(t *testing.T) {
	fset := token.NewFileSet()
	pkgs, err := parser.ParseDir(fset, ".", func(fi os.FileInfo) bool { return !strings.HasSuffix(fi.Name(), "_test.go") }, 0)
	if err != nil {
		t.Fatal(err)
	}
	callee := func(n ast.Node) string {
		if c, ok := n.(*ast.CallExpr); ok {
			if id, ok := c.Fun.(*ast.Ident); ok {
				return id.Name
			}
		}
		return ""
	}
	callers := map[string]bool{}
	finishReturns, amendCheckPassed := false, false
	for _, pkg := range pkgs {
		for _, f := range pkg.Files {
			for _, d := range f.Decls {
				fd, ok := d.(*ast.FuncDecl)
				if !ok || fd.Body == nil {
					continue
				}
				calls, returns := 0, 0
				vars := map[string]bool{}
				ast.Inspect(fd.Body, func(n ast.Node) bool {
					switch x := n.(type) {
					case *ast.AssignStmt:
						if len(x.Rhs) == 1 && callee(x.Rhs[0]) == "judgeCardWrite" {
							for _, l := range x.Lhs {
								if id, ok := l.(*ast.Ident); ok {
									vars[id.Name] = true
								}
							}
						}
					case *ast.CallExpr:
						if callee(x) == "judgeCardWrite" {
							calls++
						}
					case *ast.IfStmt:
						if as, ok := x.Init.(*ast.AssignStmt); ok && fd.Name.Name == "Finish" && len(as.Rhs) == 1 &&
							callee(as.Rhs[0]) == "judgeFollowupCards" {
							errName := as.Lhs[0].(*ast.Ident).Name
							ast.Inspect(x.Body, func(m ast.Node) bool {
								if r, ok := m.(*ast.ReturnStmt); ok {
									for _, e := range r.Results {
										if id, ok := e.(*ast.Ident); ok && id.Name == errName {
											finishReturns = true
										}
									}
								}
								return true
							})
						}
					case *ast.KeyValueExpr:
						if k, ok := x.Key.(*ast.Ident); ok && k.Name == "Check" && fd.Name.Name == "AmendItem" && callee(x.Value) == "amendCheck" {
							amendCheckPassed = true
						}
					}
					return true
				})
				ast.Inspect(fd.Body, func(n ast.Node) bool {
					if r, ok := n.(*ast.ReturnStmt); ok {
						for _, e := range r.Results {
							if sel, ok := e.(*ast.SelectorExpr); ok && sel.Sel.Name == "Err" {
								if id, ok := sel.X.(*ast.Ident); ok && vars[id.Name] {
									returns++
								}
							}
						}
					}
					return true
				})
				if calls == 0 {
					continue
				}
				callers[fd.Name.Name] = true
				if returns < calls {
					t.Errorf("%s 가 judgeCardWrite 를 %d번 부르고 그 .Err 를 %d번만 return 한다", fd.Name.Name, calls, returns)
				}
			}
		}
	}
	for _, want := range []string{"addItem", "SetLabels", "judgeFollowupCards", "amendCheck"} {
		if !callers[want] {
			t.Errorf("%s 가 judgeCardWrite 를 부르지 않는다(부르는 자리: %v)", want, callers)
		}
	}
	if !finishReturns {
		t.Error("Finish 가 judgeFollowupCards 의 오류를 return 하지 않는다")
	}
	if !amendCheckPassed {
		t.Error("AmendItem 이 Check: amendCheck(...) 를 넘기지 않는다")
	}
}

// TestJudgeCardWriteFreeBodySwallows 는 자유 본문이 결정을 삼키는 두 꼴(안 닫힌 울타리 · 끝의 빈 규약 머리)을 판정 자리가 막는지 잰다: 입력 판정 겹(CheckFree)이
// 400 으로 막고, 그 겹이 빠져도 다시 읽기(Verify)가 500 으로 막는다(오류가 있으면 부르는 쪽은 Bodies 를 쓰지 않는다).
func TestJudgeCardWriteFreeBodySwallows(t *testing.T) {
	for _, free := range []string{"예시:\n```\n코드", "할 일\n사람:"} {
		v := judgeCardWrite("add", []cardPart{{Body: free, Fields: &board.CardFields{Decision: ccDecision()}}})
		var ce *CardConventionError
		var ie *CardComposeError
		if v.Err == nil || !(errors.As(v.Err, &ce) || errors.As(v.Err, &ie)) {
			t.Fatalf("%q 가 지나갔다: %v %q", free, v.Err, v.Bodies)
		}
	}
}

// 머리 레벨이 틀려 보드가 결정으로 못 읽는 본문의 `선택:` 줄은 choice_without_decision 이고, 거절에 서버가 느슨히 읽은 결정(suggest)을 싣는다.
func TestJudgeCardWriteChoiceWithoutSuggests(t *testing.T) {
	body := "## 질문: 무엇?\n## 보기: 가\n하나\n## 보기: 나\n둘\n선택: 가 / 나"
	v := judgeCardWrite("add", []cardPart{{Body: body}})
	var ce *CardConventionError
	if !errors.As(v.Err, &ce) || len(ce.Problems) != 1 || ce.Problems[0].Code != board.CodeChoiceWithout {
		t.Fatalf("판정: %v", v.Err)
	}
	if ce.Suggest == nil || len(ce.Suggest.Options) != 2 || ce.Suggest.Options[0].Name != "가" {
		t.Fatalf("suggest: %+v", ce.Suggest)
	}
}

// decision 칸과 함께 온 자유 본문의 결정 절 머리(질문: · ### 보기: · 선택:)는 decision_twice 다 - 지은 결정 앞에서 결정의 절을 가로챈다.
// lines 칸만이면 같은 본문이 보통 글로 지난다(결정을 짓지 않는다).
func TestJudgeCardWriteFreeSectionHeadWithDecision(t *testing.T) {
	for _, free := range []string{"배경 설명\n질문: 왜 느린가?", "### 보기: 가\n설명"} {
		v := judgeCardWrite("add", []cardPart{{Body: free, Fields: &board.CardFields{Decision: ccDecision()}}})
		var ce *CardConventionError
		if !errors.As(v.Err, &ce) || len(ce.Problems) == 0 || ce.Problems[0].Code != board.CodeDecisionTwice {
			t.Fatalf("%q: %v", free, v.Err)
		}
		lines := &board.LinesInput{Human: &[]string{"확인"}}
		if v := judgeCardWrite("add", []cardPart{{Body: free, Fields: &board.CardFields{Lines: lines}}}); v.Err != nil {
			t.Fatalf("lines 칸만인데 %q 가 거절됐다: %v", free, v.Err)
		}
	}
}
