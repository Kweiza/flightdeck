package board

import "strings"

// BodyRest 는 카드 본문에서 보드가 제 자리에 따로 그리는 것을 뺀 나머지 글이다 - 상세의 「본문」 절이 이것만 그린다. 순수 함수다.
//
// 빼는 것은 이 패키지가 읽는 그대로다: 규약 줄(directiveRE - 미리보기 · 그림 · 영상 · 파일 · 링크 · 커밋 · 사람 · 소유자 · 선택, 값이 다음
// 줄인 꼴은 그 줄까지)과, 본문이 결정 카드 꼴이면(DecisionOf 와 같은 판정) 결정 묶음 줄(질문 · 배경 · 보기 · 추천 머리와 그 절 글 -
// sectionLines). 코드 덩이(``` · ~~~ 울타리) 안의 규약 꼴 줄은 예시 글이라 남긴다. 뺀 자리에 생긴 빈 줄은 하나로 접고 앞뒤 빈 줄은
// 걷는다 - 남은 글이 빈칸뿐이면 빈 글이다(본문 절째 안 그린다).
func BodyRest(body string) string {
	spans := lineSpans(body)
	drop := make([]bool, len(spans))
	secs, used := sectionLines(body)
	if _, _, ok := decisionShape(secs); ok {
		copy(drop, used)
	}
	fenced := fencedLines(body, spans)
	for _, m := range directiveRE.FindAllStringIndex(body, -1) {
		for i, sp := range spans {
			// 매치는 줄 머리에서 시작해 값 끝에서 끝난다 - 값이 다음 줄이면 사이 빈 줄까지 걸친다.
			if sp[0] < m[1] && m[0] <= sp[1] && !fenced[i] {
				drop[i] = true
			}
		}
	}
	var out []string
	blank := false
	for i, sp := range spans {
		if drop[i] {
			continue
		}
		line := body[sp[0]:sp[1]]
		if strip(line) == "" {
			blank = len(out) > 0
			continue
		}
		if blank {
			out = append(out, "")
			blank = false
		}
		out = append(out, line)
	}
	return strings.Join(out, "\n")
}

// fencedLines 는 줄마다 코드 덩이 울타리(``` · ~~~ 로 시작하는 줄과 그 사이)인가다. 닫히지 않은 울타리는 본문 끝까지다.
func fencedLines(body string, spans [][2]int) []bool {
	out := make([]bool, len(spans))
	fence := ""
	for i, sp := range spans {
		t := strip(body[sp[0]:sp[1]])
		if fence == "" {
			if strings.HasPrefix(t, "```") || strings.HasPrefix(t, "~~~") {
				fence = t[:3]
				out[i] = true
			}
			continue
		}
		out[i] = true
		if strings.HasPrefix(t, fence) {
			fence = ""
		}
	}
	return out
}
