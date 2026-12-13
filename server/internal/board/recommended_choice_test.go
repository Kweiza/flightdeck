package board

import (
	"strings"
	"testing"
)

// 추천 보기 원문: 결정 꼴의 추천(머리 · 선택: 줄의 「(추천)」)이 먼저, 결정 꼴이 없으면 선택: 줄의 「(추천)」, 없으면 빈 글(지어내지 않는다).
func TestRecommendedChoice(t *testing.T) {
	decision := "### 질문\n무엇\n### 보기: 가 (추천)\n첫\n### 보기: 나\n둘\n"
	for _, tc := range []struct {
		name, body string
		choices    []string
		want       string
	}{
		{"머리의 추천", decision, []string{"가", "나"}, "가"},
		{"선택 줄의 추천", "### 질문\n무엇\n### 보기: 가\n첫\n### 보기: 나\n둘\n", []string{"가", "나 (추천)"}, "나 (추천)"},
		{"결정 꼴 없음", "본문", []string{"A", "B (추천)"}, "B (추천)"},
		{"추천 없음", "본문", []string{"A", "B"}, ""},
		{"보기 없음", decision, nil, ""},
		// 결정 꼴의 추천 보기(다)에 맞는 선택 값이 없으면 그 보기를 건너뛰고 선택 값이 있는 추천으로 간다 - 빈 글을 추천으로 내지 않는다
		{"선택 값 없는 추천 보기", "### 질문\n무엇\n### 보기: 다 (추천)\n셋\n### 보기: 나\n둘\n", []string{"가", "나 (추천)"}, "나 (추천)"},
	} {
		if got := RecommendedChoice(tc.body, tc.choices); got != tc.want {
			t.Errorf("%s: %q, want %q", tc.name, got, tc.want)
		}
	}
}

// 물음 지문(AskHash): 결정 꼴 카드는 제목 · 질문 · 배경 · 보기 이름 · 보기 설명이 바뀌면 달라지고 결정 꼴 밖 본문(끝의 규약 줄 · 메모)으로는
// 그대로다. 결정 꼴이 아닌 카드는 물음이 자유 본문에 있다 - 자유 본문이 바뀌면 달라지고(제목뿐이면 고친 질문에 옛 답이 적힌다), 끝의 규약
// 줄(사람 · 커밋 · 미리보기 · 링크)을 더한 것으로는 그대로다.
func TestAskHashCoversTheQuestion(t *testing.T) {
	const dec = "### 질문\n무엇으로 할까\n### 배경\n지금은 느리다\n### 보기: 가\n첫 길\n### 보기: 나\n둘째 길\n선택: 가 | 나\n"
	const plain = "백업은 언제 할까\n\n선택: 가 | 나\n"
	choices := []string{"가", "나"}
	base, basePlain := AskHash("t", dec, choices), AskHash("t", plain, choices)
	for _, tc := range []struct {
		name, title, body string
		same              bool
		was               string
	}{
		{"제목", "t2", dec, false, base},
		{"배경", "t", strings.Replace(dec, "지금은 느리다", "지금은 빠르다", 1), false, base},
		{"보기 설명", "t", strings.Replace(dec, "둘째 길", "셋째 길", 1), false, base},
		{"결정 꼴 끝 규약 줄", "t", dec + "\n사람: 메모 줄\n", true, base},
		{"결정 꼴 아닌 자유 본문", "t", strings.Replace(plain, "언제", "어디에", 1), false, basePlain},
		{"결정 꼴 아닌 끝 규약 줄", "t", plain + "\n사람: 메모 줄\n커밋: 0123abc\n", true, basePlain},
	} {
		if got := AskHash(tc.title, tc.body, choices); (got == tc.was) != tc.same {
			t.Errorf("%s: 지문이 같다 = %v, want %v", tc.name, got == tc.was, tc.same)
		}
	}
}
