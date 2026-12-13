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
// 줄(사람 · 커밋 · 미리보기 · 링크)과 코드 덩이 밖 첨부 줄(그림 · 영상 · 파일 - 자리와 무관)을 더한 것으로는 그대로다. 빈 줄 없이 자유 글에
// 붙은 사람 줄은 자유 글이라 지문에 든다.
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
		{"결정 꼴 아닌 첨부 줄 더함", "t", strings.Replace(plain, "\n\n", "\n그림: shot.png\n\n", 1), true, basePlain},
		{"결정 꼴 아닌 첨부 줄(값 다음 줄) 더함", "t", strings.Replace(plain, "\n\n", "\n파일:\n  att:sha256:"+strings.Repeat("ab", 32)+" log.txt\n\n", 1), true, basePlain},
		{"결정 꼴 아닌 빈 줄 없이 붙은 사람 줄", "t", strings.Replace(plain, "\n\n", "\n사람: 오늘 안에 정해 줘\n\n", 1), false, basePlain},
		{"결정 꼴 아닌 코드 덩이 안 첨부 꼴 줄", "t", strings.Replace(plain, "\n\n", "\n```\n그림: shot.png\n```\n\n", 1), false, basePlain},
	} {
		if got := AskHash(tc.title, tc.body, choices); (got == tc.was) != tc.same {
			t.Errorf("%s: 지문이 같다 = %v, want %v", tc.name, got == tc.was, tc.same)
		}
	}
}

// 물음 지문은 판 표지를 앞에 단다(「a1:」). 대조 쪽(AskHashAs)은 본 지문의 판 함수로 지금 물음을 다시 짓는다 - 판을 올린 뒤에도 옛 판 지문을
// 싣고 정산하는 답이 물음이 그대로면 받아들여진다. 모르는 판 · 표지 없는 지문은 지금 판으로 지어 다르다(닫힌 쪽).
func TestAskHashCarriesItsVersion(t *testing.T) {
	const body = "백업은 언제 할까\n\n선택: 가 | 나\n"
	choices := []string{"가", "나"}
	now := AskHash("t", body, choices)
	if !strings.HasPrefix(now, askHashVersion+":") || askHashVersion != "a1" {
		t.Fatalf("물음 지문 %q - 판 표지 a1: 가 앞에 와야 한다", now)
	}
	if got := AskHashAs(now, "t", body, choices); got != now {
		t.Fatalf("지금 판 지문의 대조 %q, want %q", got, now)
	}
	for _, seen := range []string{"", "zz:" + now[3:], now[3:]} {
		if got := AskHashAs(seen, "t", body, choices); got != now {
			t.Fatalf("모르는 판 %q 의 대조 %q - 지금 판으로 지어야 한다", seen, got)
		}
	}
	askHashFuncs["a0"] = func(title, _ string, _ []string) string { return "old-" + title }
	t.Cleanup(func() { delete(askHashFuncs, "a0") })
	if got := AskHashAs("a0:old-t", "t", body, choices); got != "a0:old-t" {
		t.Fatalf("옛 판 지문의 대조 %q - 그 판 함수로 지어야 한다", got)
	}
}
