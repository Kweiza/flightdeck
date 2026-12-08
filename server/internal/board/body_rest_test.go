package board

import (
	"strings"
	"testing"
	"time"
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

// TestBodyRestKeepsUndrawnSections 는 결정 묶음이 그리지 않는 절(종류마다 둘째 이후 질문 · 배경 · 추천)이 본문에 남는가다 - 묶음이 그린 절만 빠진다.
func TestBodyRestKeepsUndrawnSections(t *testing.T) {
	cases := []struct{ name, body, want, drawn string }{
		{"메모 아래 배경 줄", strings.Join([]string{
			"### 질문", "고를까?", "### 배경", "첫 배경", "### 보기: 가", "하나", "### 보기: 나", "둘", "선택: 가 | 나",
			"## 메모", "배경: 메모 속 둘째 배경",
		}, "\n"), "## 메모\n배경: 메모 속 둘째 배경", "고를까?|첫 배경|"},
		{"둘째 질문", strings.Join([]string{
			"질문: 첫 물음", "보기:", "- 가: 하나", "- 나: 둘", "선택: 가 | 나", "", "### 질문", "둘째 물음",
		}, "\n"), "### 질문\n둘째 물음", "첫 물음||"},
		{"보기 설명 안의 추천 줄", strings.Join([]string{
			"### 질문", "고를까?", "### 보기: 가", "하나", "추천: 보기 안 한마디", "### 보기: 나", "둘", "### 추천", "진짜 추천 글",
			"선택: 가 | 나",
		}, "\n"), "### 추천\n진짜 추천 글", "고를까?||보기 안 한마디"},
	}
	for _, c := range cases {
		if got := BodyRest(c.body); got != c.want {
			t.Errorf("%s: BodyRest =\n%q\nwant\n%q", c.name, got, c.want)
		}
		d := DecisionOf(c.body, DirectivesOf(c.body, Bases{}).Choices)
		if d == nil || d.Question+"|"+d.Background+"|"+d.Recommendation != c.drawn { // 묶음이 그린 것은 첫 절이다 - 남긴 절과 겹치지 않는다
			t.Errorf("%s: 묶음 = %+v, want 질문|배경|추천 %q", c.name, d, c.drawn)
		}
	}
}

// TestBodyRestKeepsUndrawnDirectives 는 규약 꼴이지만 제 자리에 안 그려지는 값의 줄이 본문에 남는가다 - 그려진 값의 줄만 빠진다.
func TestBodyRestKeepsUndrawnDirectives(t *testing.T) {
	sha, sha2 := strings.Repeat("a", 40), strings.Repeat("b", 7)
	cases := []struct{ name, body, want string }{
		{"http 아닌 링크", "링크: 위키 참고\n링크: 문서 | docs/x.md\n링크: 됨 | https://d.example/", "링크: 위키 참고\n링크: 문서 | docs/x.md"},
		{"sha 아닌 커밋", "커밋: 아직 없음\n커밋: " + sha, "커밋: 아직 없음"},
		{"sha 뒤 덧말", "커밋: " + sha2 + " (리버트됨)\n커밋: " + sha + ", " + sha2, "커밋: " + sha2 + " (리버트됨)"},
		{"보기와 짝 없는 선택 값", "질문: 고를까?\n보기:\n- 가: 하나\n- 나: 둘\n선택: 가 | 나\n선택: 다", "선택: 다"},
		{"결정 없으면 선택 줄은 보기로 그려진다", "선택: 다 | 라\n글", "글"},
		{"빈 선택 값", "선택: |\n글", "선택: |\n글"},
	}
	for _, c := range cases {
		if got := BodyRest(c.body); got != c.want {
			t.Errorf("%s: BodyRest =\n%q\nwant\n%q", c.name, got, c.want)
		}
	}
}

// TestMediaRest 는 판단 본문에서 첨부 줄만 빠지는가다(첨부 목록이 그린다) - 다른 규약 줄은 판단에 그릴 자리가 없어 남는다.
func TestMediaRest(t *testing.T) {
	body := "앞 글\n그림: (못 올림: /home/someone/a.png, 허용 폴더 밖)\n파일: att:sha256:" + shaN(1) + " a.txt\n링크: 문서 | https://d.example/\n뒤 글"
	want := "앞 글\n링크: 문서 | https://d.example/\n뒤 글"
	if got := MediaRest(body); got != want {
		t.Errorf("MediaRest =\n%q\nwant\n%q", got, want)
	}
}

// TestBodyRestLinear 는 큰 본문(10만 줄 - 절반이 규약 줄)에서 BodyRest 가 DirectivesOf 와 같은 차수인가다: 매치마다 모든 줄을 다시 훑으면
// (이중 루프) 줄 수의 제곱이라 몇 초에서 몇 분이 걸린다. 선형이면 1~2 배, 이중 루프면 20 배를 넘는다 - 비율은 8 배로 넉넉히 잡고, 아주 짧은 재기의
// 흔들림은 절대 바닥으로 거른다.
func TestBodyRestLinear(t *testing.T) {
	var b strings.Builder
	for i := 0; i < 50000; i++ {
		b.WriteString("커밋: " + strings.Repeat("c", 40) + "\n글 한 줄\n")
	}
	body := b.String()
	t0 := time.Now()
	DirectivesOf(body, Bases{})
	dir := time.Since(t0)
	t0 = time.Now()
	rest := BodyRest(body)
	got := time.Since(t0)
	if got > 8*dir && got > time.Second {
		t.Fatalf("BodyRest %v, DirectivesOf %v - 같은 차수가 아니다", got, dir)
	}
	if strings.Count(rest, "\n") != 49999 || strings.Contains(rest, "커밋:") {
		t.Fatalf("10만 줄 본문의 나머지가 틀렸다: %d 줄", strings.Count(rest, "\n")+1)
	}
}
