package board

import "strings"

// BodyRest 는 카드 본문에서 보드가 제 자리에 따로 그리는 것을 뺀 나머지 글이다 - 상세의 「본문」 절이 이것만 그린다. 순수 함수다.
//
// 빼는 것은 **그려진 것**뿐이고, 그린 판정이 곧 빼는 판정이다(해석 한 번):
//   - 규약 줄(directivesScan - 값이 다음 줄인 꼴은 그 줄까지) 가운데 제 자리에 다 그려지는 줄. http 아닌 링크, sha 아닌 커밋 · sha 뒤 덧말,
//     결정 묶음의 보기와 짝 없는 선택: 값이 든 줄은 아무 데도 안 그려지니 남는다.
//   - 본문이 결정 카드 꼴이면 그 묶음이 그린 절(decisionOf - 질문 · 배경 · 추천은 종류마다 첫 절, 보기는 모두)의 줄. 둘째 이후 절은 남는다.
//
// 코드 덩이(``` · ~~~ 울타리) 안의 규약 꼴 줄은 예시 글이라 남긴다. 뺀 자리에 생긴 빈 줄은 하나로 접고 앞뒤 빈 줄은 걷는다 - 남은 글이
// 빈칸뿐이면 빈 글이다(본문 절째 안 그린다).
func BodyRest(body string) string {
	dirs, hits := directivesScan(body, Bases{})
	dec, decLines := decisionOf(body, dirs.Choices)
	if dec != nil { // 결정 묶음이 있으면 선택: 값은 보기와 짝지어진 것만 그려진다(choicesOf)
		paired := map[string]bool{}
		for _, o := range dec.Options {
			paired[o.Choice] = o.Choice != ""
		}
		for i := range hits {
			for _, c := range hits[i].choices {
				hits[i].drawn = hits[i].drawn && paired[c]
			}
		}
	}
	return restOf(body, hits, decLines)
}

// MediaRest 는 판단 본문에서 첨부 줄(그림 · 영상 · 파일 규약 줄 - MediaOf 가 그 판단의 「첨부」로 그린다)만 뺀 나머지다. 순수 함수다. 판단에는
// 그 밖의 규약 줄을 따로 그리는 자리가 없어 남긴다. 덜어내기 규칙(코드 덩이 · 빈 줄 접기)은 BodyRest 와 같다.
func MediaRest(body string) string {
	_, hits := directivesScan(body, Bases{})
	for i := range hits {
		switch hits[i].key {
		case "그림", "영상", "파일":
		default:
			hits[i].drawn = false
		}
	}
	return restOf(body, hits, nil)
}

// restOf 는 body 에서 그려진 규약 매치(hits 의 drawn - 자리 오름차순)에 걸친 줄과 drop 줄(splitLines 번호)을 뺀 나머지다. 코드 덩이 안의 줄은
// 규약 매치여도 남긴다. 매치와 줄 자리가 둘 다 정렬돼 있어 두 포인터로 한 번 훑는다(본문 길이에 선형).
func restOf(body string, hits []directiveHit, drop []int) string {
	spans := lineSpans(body)
	gone := make([]bool, len(spans))
	for _, li := range drop {
		gone[li] = true
	}
	fenced := fencedLines(body, spans)
	j := 0
	for i, sp := range spans {
		// 매치는 줄 머리에서 시작해 값 끝에서 끝난다 - 값이 다음 줄이면 사이 빈 줄까지 걸친다. 이 줄보다 앞에서 끝난 매치는 다시 안 본다.
		for j < len(hits) && hits[j].end <= sp[0] {
			j++
		}
		for k := j; k < len(hits) && hits[k].start <= sp[1]; k++ {
			if hits[k].drawn && !fenced[i] {
				gone[i] = true
			}
		}
	}
	var out []string
	blank := false
	for i, sp := range spans {
		if gone[i] {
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
