package board

import "testing"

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
