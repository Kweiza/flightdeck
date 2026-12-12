package judge

import (
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/kweiza/flightdeck/internal/auth"
)

// 인용 - 사람이 친 글을 원장(채팅 답의 quote · 질문 표지 · 세션 카드 머리)에 실는 꼴이다. 원문 전체는 그 기기의 로컬 기록에만 남고
// 원장에는 가린 뒤 자른 짧은 조각만 간다.

// QuoteRunes 는 원장에 싣는 인용의 룬 상한이다.
const QuoteRunes = 60

// quoteEllipsis 는 잘린 쪽에 붙는 표지다(상한 안에 든다).
const quoteEllipsis = "…"

// Span 은 글 안의 바이트 범위 [Start, End) 다.
type Span struct {
	Start int `json:"start"`
	End   int `json:"end"`
}

// QuoteSnippet 은 text 를 **전부 가린 뒤**(auth.RedactSecrets) 자른 한 줄 조각이다. 순수 함수다. 가림이 먼저라 자르기 경계에 걸친 비밀의
// 조각이 남지 않는다 - 결과는 늘 가린 전체 글(공백 접기 · 제어 문자 걷기 뒤)의 부분 문자열(과 잘림 표지)이다.
//
// span 은 보여 줄 자리다(원문 바이트). 그 끝이 상한 안이면 글 머리부터, 아니면 span 이 보이도록 창을 옮긴다. 창 자리는 원문 앞부분을
// 따로 가려 잰다 - 경계 비밀 때문에 자리가 몇 글자 어긋나도 내보내는 글은 전체를 가린 글에서만 나온다. n 이 1 이하이거나 글이 비면 빈 글이다.
func QuoteSnippet(text string, span Span, n int) string {
	full := []rune(quoteLine(auth.RedactSecrets(text)))
	if n <= 1 || len(full) == 0 {
		return ""
	}
	if len(full) <= n {
		return string(full)
	}
	end := quoteRunesBefore(text, span.End)
	start := 0
	if end > n-1 { // 머리부터는 span 이 안 보인다 - span 끝이 창 끝 가까이에 오게
		start = quoteRunesBefore(text, span.Start)
		if start > len(full)-(n-1) {
			start = len(full) - (n - 1)
		}
	}
	if start <= 0 {
		return string(full[:n-1]) + quoteEllipsis
	}
	if start+(n-1) >= len(full) {
		return quoteEllipsis + string(full[len(full)-(n-1):])
	}
	return quoteEllipsis + string(full[start:start+n-2]) + quoteEllipsis
}

// quoteRunesBefore 는 원문 바이트 자리 at 앞부분을 같은 꼴(가림 · 공백 접기)로 만든 룬 수다 - 창 자리 잡기에만 쓴다.
func quoteRunesBefore(text string, at int) int {
	if at <= 0 {
		return 0
	}
	if at > len(text) {
		at = len(text)
	}
	for at > 0 && at < len(text) && !utf8.RuneStart(text[at]) {
		at--
	}
	return utf8.RuneCountInString(quoteLine(auth.RedactSecrets(text[:at])))
}

// quoteLine 은 글을 한 줄로 만든다: 제어 문자(C0 · DEL · C1)와 공백 덩이를 공백 하나로, 앞뒤 공백은 걷는다. 치환 문자(U+FFFD)는 그대로 둔다.
func quoteLine(s string) string {
	var b strings.Builder
	space := false
	for _, r := range s {
		if unicode.IsSpace(r) || unicode.IsControl(r) {
			space = true
			continue
		}
		if space && b.Len() > 0 {
			b.WriteByte(' ')
		}
		space = false
		b.WriteRune(r)
	}
	return b.String()
}
