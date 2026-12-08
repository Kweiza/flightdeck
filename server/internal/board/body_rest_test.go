package board

import (
	"strings"
	"testing"
)

// TestBodyRest 는 상세 「본문」 절에 남는 글의 표다: 규약 줄(값이 다음 줄인 꼴 포함) · 결정 묶음은 빠지고, 코드 덩이 안의 규약 꼴 줄과 결정 꼴이
// 아닌 본문의 「질문:」 줄은 남으며, 남은 것이 빈칸뿐이면 빈 글이다.
func TestBodyRest(t *testing.T) {
	sha := strings.Repeat("a", 40)
	cases := []struct{ name, body, want string }{
		{"빈 본문", "", ""},
		{"규약 줄만", "사람: 콘솔에서 승인\n그림: (못 올림: a.png, 등록 전 저장소)\n커밋: " + sha + "\n미리보기: https://p.example/\n링크: 문서 | https://d.example/", ""},
		{"규약 줄 사이 글", "앞 글\n\n커밋: " + sha + "\n\n뒤 글\n영상: att:sha256:" + shaN(1) + " a.mp4", "앞 글\n\n뒤 글"},
		{"값이 다음 줄인 규약 줄", "그림:\n/abs/next.png\n남는 줄", "남는 줄"},
		{"옛 줄 머리 소유자", "소유자: 확인\n글", "글"},
		{"코드 덩이 안의 커밋 줄은 남김", "예시:\n```\n커밋: " + sha + "\n```\n커밋: " + sha, "예시:\n```\n커밋: " + sha + "\n```"},
		{"결정 묶음 + 나머지 글", strings.Join([]string{
			"맥락 한 줄",
			"",
			"### 질문",
			"값을 얼마로?",
			"### 배경",
			"객단가",
			"### 보기: 2,500원 (추천)",
			"유지",
			"### 보기: 3,000원",
			"올림",
			"### 추천",
			"2,500원",
			"Claude: 2,500원 - 유지",
			"선택: 2,500원 (추천) | 3,000원",
			"## 참고",
			"끝 글",
		}, "\n"), "맥락 한 줄\n\n## 참고\n끝 글"},
		{"콜론 꼴 결정 묶음", "질문: 고를까?\n보기:\n- 가: 하나\n- 나: 둘\n추천: 가\n선택: 가 | 나", ""},
		{"결정 꼴이 아니면 질문 줄은 본문", "질문: 보기 없는 물음\n글", "질문: 보기 없는 물음\n글"},
		{"빈칸만 남으면 빈 글", "\n  \n사람: x\n\t\n", ""},
	}
	for _, c := range cases {
		if got := BodyRest(c.body); got != c.want {
			t.Errorf("%s: BodyRest =\n%q\nwant\n%q", c.name, got, c.want)
		}
	}
}
