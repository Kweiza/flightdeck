package board

import (
	"regexp"
	"strings"
)

// bodyLines 는 본문 한 번의 줄 해석이다 - 규약 줄 · 결정 꼴 · 본문 나머지(BodyRest)가 **같은 줄 경계와 같은 코드 덩이 문맥**을 쓰게 한다.
//
//   - 줄 경계는 lineSpans(Python str.splitlines) 하나다. CRLF · 단독 CR · U+2028 · U+2029 … 가 모두 줄 끝이다 - 규약 줄 값이 다음 줄로
//     새지 않는다(정규식 `.` 이 단독 CR · U+2028 을 지나 다음 규약 줄까지 값으로 삼키던 것을 막는다).
//   - 코드 덩이(``` · ~~~ 울타리 - 들여 쓴 울타리도)는 한 번 가른다. 그 안의 줄은 규약 줄도 결정 머리도 아니다(예시 글이다).
//   - 규약 줄(dirs)은 키 줄부터 값 줄까지를 차지한다(owned). 결정 꼴 파서는 차지된 줄을 건너뛴다 - 한 줄씩 다시 재지 않는다(빈 `그림:` 뒤
//     다음 줄의 경로가 결정 글로 읽히지 않는다).
type bodyLines struct {
	body   string
	spans  [][2]int
	fenced []bool
	owned  []bool
	dirs   []dirLine
}

// dirLine 은 규약 줄 하나다. keyAt 은 머리 낱말의 시작, [valStart, valEnd) 는 앞뒤 공백을 뺀 값의 바이트 자리, first · last 는 그 규약이
// 차지한 줄 번호(키 줄 · 값 줄 - 값이 같은 줄이면 같다)다.
type dirLine struct {
	key                     string
	keyAt, valStart, valEnd int
	first, last             int
}

func (d dirLine) val(body string) string { return body[d.valStart:d.valEnd] }

// directiveLineRE 는 한 줄이 규약 줄 머리인가다(줄 하나에만 건다 - 줄 끝 글자는 lineSpans 가 이미 뗐다). 값이 비면 다음 빈칸 아닌 줄이 값이다.
// 줄 머리 `소유자:` 는 `사람:` 의 옛 이름이다.
var directiveLineRE = regexp.MustCompile(`^` + spaceClass + `*(미리보기|그림|영상|파일|링크|커밋|사람|소유자|선택)` + spaceClass +
	`*:` + spaceClass + `*(.*?)` + spaceClass + `*$`)

// scanLines 는 본문을 줄 · 코드 덩이 · 규약 줄로 한 번 가른다. 순수 함수다. 본문 길이에 선형이다.
func scanLines(body string) *bodyLines {
	spans := lineSpans(body)
	bl := &bodyLines{body: body, spans: spans, fenced: fencedLines(body, spans), owned: make([]bool, len(spans))}
	for i := 0; i < len(spans); i++ {
		if bl.fenced[i] {
			continue
		}
		line := bl.text(i)
		m := directiveLineRE.FindStringSubmatchIndex(line)
		if m == nil {
			continue
		}
		at := spans[i][0]
		d := dirLine{key: line[m[2]:m[3]], keyAt: at + m[2], valStart: at + m[4], valEnd: at + m[5], first: i, last: i}
		if m[4] == m[5] { // 값이 다음 줄이다 - 다음 빈칸 아닌 줄(코드 덩이 밖) 통째가 값이다. 없으면 규약 줄이 아니다.
			j := i + 1
			for j < len(spans) && !bl.fenced[j] && strip(bl.text(j)) == "" {
				j++
			}
			if j >= len(spans) || bl.fenced[j] {
				continue
			}
			v := bl.text(j)
			lead := len(v) - len(strings.TrimLeftFunc(v, isSpace))
			d.valStart, d.valEnd, d.last = spans[j][0]+lead, spans[j][0]+len(strings.TrimRightFunc(v, isSpace)), j
		}
		for k := d.first; k <= d.last; k++ {
			bl.owned[k] = true
		}
		bl.dirs = append(bl.dirs, d)
		i = d.last
	}
	return bl
}

func (bl *bodyLines) text(i int) string { return bl.body[bl.spans[i][0]:bl.spans[i][1]] }

// fencedLines 는 줄마다 코드 덩이 울타리(여는 줄 · 닫는 줄과 그 사이)인가다. 줄 앞뒤 공백은 걷고 잰다. 닫히지 않은 울타리는 본문 끝까지다.
// 울타리 꼴은 CommonMark 를 따른다(들여쓰기는 따지지 않는다):
//   - 여는 줄은 ``` 또는 ~~~ 3개 이상으로 시작한다. ``` 로 여는 줄의 나머지(info)에 백틱이 있으면 울타리가 아니다(「```inline``` 설명」).
//   - 닫는 줄은 여는 글자와 같은 글자만 여는 길이 이상이다(뒤에 공백만). 「~~~ 글」 · 더 짧은 줄은 덩이 안의 글이다.
func fencedLines(body string, spans [][2]int) []bool {
	out := make([]bool, len(spans))
	var ch byte
	n := 0 // 열린 울타리의 길이(0 이면 덩이 밖)
	for i, sp := range spans {
		t := strip(body[sp[0]:sp[1]])
		if n == 0 {
			if c, k := fenceRun(t); k >= 3 && (c == '~' || !strings.Contains(t[k:], "`")) {
				ch, n = c, k
				out[i] = true
			}
			continue
		}
		out[i] = true
		if c, k := fenceRun(t); c == ch && k >= n && k == len(t) {
			n = 0
		}
	}
	return out
}

// fenceRun 은 t 머리의 ` 또는 ~ 연속(글자와 길이)이다. 머리가 둘 다 아니면 길이 0 이다.
func fenceRun(t string) (byte, int) {
	if t == "" || (t[0] != '`' && t[0] != '~') {
		return 0, 0
	}
	k := 1
	for k < len(t) && t[k] == t[0] {
		k++
	}
	return t[0], k
}
