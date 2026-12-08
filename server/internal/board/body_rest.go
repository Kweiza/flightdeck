package board

import (
	"strings"

	"github.com/kweiza/flightdeck/internal/model"
)

// parsed 는 카드 본문 한 번의 해석이다: 줄 · 코드 덩이 · 규약 줄(scanLines) 위에 모은 규약 값, 결정 묶음과 그 묶음이 그린 줄. 카드(CardOf)와
// 본문 나머지(rest)가 이 하나를 같이 쓴다 - 결정 해석을 두 번 하지 않는다.
type parsed struct {
	lines      *bodyLines
	dirs       Directives
	hits       []directiveHit
	dec        *Decision
	decAt      []int
	decSummary string // 결정 카드의 요약 한 줄(질문 절의 코드 덩이 밖 첫 줄)
	repo       string // 커밋 링크의 원격(Bases.Repo) - 랜딩 sha 를 커밋으로 채울 때
}

func parse(body string, b Bases) *parsed {
	bl := scanLines(body)
	p := &parsed{lines: bl, repo: b.Repo}
	p.dirs, p.hits = directivesOf(bl, b)
	p.dec, p.decAt, p.decSummary = decisionOf(bl, p.dirs.Choices)
	if p.dec != nil { // 결정 묶음이 있으면 선택: 값은 보기와 짝지어진 것만 그려진다(choicesOf)
		paired := map[string]bool{}
		for _, o := range p.dec.Options {
			paired[o.Choice] = o.Choice != ""
		}
		for i := range p.hits {
			for _, c := range p.hits[i].choices {
				p.hits[i].drawn = p.hits[i].drawn && paired[c]
			}
		}
	}
	return p
}

// BodyRest 는 카드 본문에서 보드가 제 자리에 따로 그리는 것을 뺀 나머지 글이다 - 상세의 「본문」 절이 이것만 그린다. 순수 함수다.
//
// 빼는 것은 **그려진 것**뿐이고, 그린 판정이 곧 빼는 판정이다(해석 한 번 - parse):
//   - 규약 줄(키 줄부터 값 줄까지 - 값이 다음 줄인 꼴은 그 줄까지, 앞 빈 줄은 안 뺀다) 가운데 제 자리에 다 그려지는 줄. 안전한 http(s) 주소가
//     아닌 링크, sha 아닌 커밋 · sha 뒤 덧말, 결정 묶음의 보기와 짝 없는 선택: 값이 든 줄은 아무 데도 안 그려지니 남는다.
//   - 본문이 결정 카드 꼴이면 그 묶음이 그린 절(decisionOf - 질문 · 배경 · 추천은 종류마다 첫 절, 보기는 모두)의 줄. 둘째 이후 절은 남는다.
//
// 코드 덩이(``` · ~~~ 울타리) 안의 줄은 규약 줄도 결정 머리도 아니다(예시 글). 뺀 자리에 생긴 빈 줄은 하나로 접고 앞뒤 빈 줄은 걷는다(코드 덩이
// 안의 빈 줄은 그대로 둔다) - 남은 글이 빈칸뿐이면 빈 글이다(본문 절째 안 그린다).
func BodyRest(body string) string { return parse(body, Bases{}).rest() }

// CardWithRest 는 CardOf 와 그 본문의 BodyRest 를 한 해석으로 낸다(카드 상세). 순수 함수다.
func CardWithRest(it model.Item, claimed bool, b Bases) (Card, string) {
	p := parse(it.Body, b)
	return cardFrom(it, claimed, p), p.rest()
}

func (p *parsed) rest() string { return restOf(p.lines, p.hits, p.decAt) }

// MediaRest 는 판단 본문에서 첨부 줄(그림 · 영상 · 파일 규약 줄 - MediaOf 가 그 판단의 「첨부」로 그린다)만 뺀 나머지다. 순수 함수다. 판단에는
// 그 밖의 규약 줄을 따로 그리는 자리가 없어 남긴다. 덜어내기 규칙(코드 덩이 · 빈 줄 접기)은 BodyRest 와 같다.
func MediaRest(body string) string {
	bl := scanLines(body)
	_, hits := directivesOf(bl, Bases{})
	for i := range hits {
		hits[i].drawn = isMediaKey(hits[i].key)
	}
	return restOf(bl, hits, nil)
}

// restOf 는 그려진 규약 줄(hits 의 drawn - 차지한 줄 [first, last])과 drop 줄(줄 번호)을 뺀 나머지다. 줄 번호로 바로 지우니 본문 길이에 선형이다.
func restOf(bl *bodyLines, hits []directiveHit, drop []int) string {
	gone := make([]bool, len(bl.spans))
	for _, li := range drop {
		gone[li] = true
	}
	for _, h := range hits {
		if h.drawn {
			for k := h.first; k <= h.last; k++ {
				gone[k] = true
			}
		}
	}
	var out []string
	blank := false
	for i := range bl.spans {
		if gone[i] {
			continue
		}
		line := bl.text(i)
		if !bl.fenced[i] && strip(line) == "" {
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
