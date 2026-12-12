package board

import (
	"testing"

	"github.com/kweiza/flightdeck/internal/judge"
)

const chatDecisionText = `정리했다.

### 질문
배포를 지금 할까요?

### 배경
시험은 모두 통과했다.

### 보기: 지금 배포 (추천)
오늘 낸다.

### 보기: 내일 배포
하루 더 본다.

### 추천
위험이 낮다.
`

// TestChatAskOfDecision 은 결정 꼴 응답이 카드 쓰기 칸으로 읽히고, 결정 덩이의 질문은 「다른 질문」으로 세지 않는가다.
func TestChatAskOfDecision(t *testing.T) {
	a := ChatAskOf(chatDecisionText)
	if len(a.Decisions) != 1 || a.Shape() != judge.ShapeChoose || len(a.Problems) != 0 {
		t.Fatalf("결정 꼴이 안 읽혔다: %+v", a)
	}
	in := a.Decisions[0].Input
	if in.Question != "배포를 지금 할까요?" || len(in.Options) != 2 || in.Options[0].Name != "지금 배포" ||
		in.Recommend.Name != "지금 배포" || in.Recommend.Why != "위험이 낮다." || a.Decisions[0].Head != "배포를 지금 할까요?" {
		t.Errorf("칸이 다르다: %+v head=%q", in, a.Decisions[0].Head)
	}
	if a.Other != judge.ShapeNone {
		t.Errorf("결정 덩이의 질문이 다른 질문으로 셌다: %q", a.Other)
	}
	if b := ChatAskOf("먼저 하나: 푸시도 할까요?\n\n" + chatDecisionText); len(b.Decisions) != 1 || b.Other != judge.ShapeYesNo {
		t.Errorf("결정 밖 질문을 못 셌다: %+v", b)
	}
}

// TestChatAskOfUnreadable 은 결정 꼴인데 쓰기 판정에 걸리면(추천 절 없음) 산문 고르기이고, 결정 꼴이 없으면 글의 묻기 꼴인가다.
func TestChatAskOfUnreadable(t *testing.T) {
	noRec := "### 질문\n어느 쪽?\n\n### 배경\n둘이다.\n\n### 보기: 가\n하나.\n\n### 보기: 나\n둘.\n"
	if a := ChatAskOf(noRec); len(a.Decisions) != 0 || len(a.Problems) == 0 || a.Shape() != judge.ShapeProse {
		t.Errorf("추천 없는 결정 꼴: %+v", a)
	}
	if a := ChatAskOf("끝났다.\n\n푸시할까요?"); len(a.Decisions) != 0 || a.Shape() != judge.ShapeYesNo {
		t.Errorf("결정 꼴 없는 질문: %+v", a)
	}
}

// TestChatOptions 는 보기 옮기기가 「(추천)」을 떼고 원문 · 추천 표지를 지키는가다.
func TestChatOptions(t *testing.T) {
	got := ChatOptions([]string{"A안 (추천)", "B안"}, "A안 (추천)")
	if len(got) != 2 || got[0] != (judge.ChatOption{Name: "A안", Choice: "A안 (추천)", Recommended: true}) ||
		got[1] != (judge.ChatOption{Name: "B안", Choice: "B안"}) {
		t.Errorf("%+v", got)
	}
	if got := ChatOptions([]string{"X"}, ""); got[0].Recommended {
		t.Error("빈 추천이 보기를 추천으로 만들었다")
	}
}
