package board

import (
	"strings"
	"unicode"
	"unicode/utf8"
)

// Python 3 의 글자 규칙(str.isspace · str.strip · str.splitlines · re 의 \s · \w)을 옮긴 것이다. 카드 본문은 이 규칙으로 읽는다(옛
// Python 보드에서 정한 규칙이고, 이제 Go 판이 정본이다). Go 의 기본으로는 모자란다: regexp 의 \s 는 ASCII 뿐이고, strings.TrimSpace 는 \x1c-\x1f 를 안
// 걷으며, 줄 끝은 \n 하나가 아니고(CRLF · U+2028 …), \b 는 ASCII 낱말만 본다(한글이 붙은 sha 가 갈린다).
// 세 집합(공백 · 줄 끝 · 낱말 글자)은 testdata/cards.json 의 py_space · py_line_break · py_word 금 표가 잠근다(Python 에서 찍은 집합).

// spaceClass 는 Python re 의 \s(str 패턴)와 같은 글자 묶음이다. isSpace 와 같은 집합이다(시험이 전 범위로 맞댄다).
const spaceClass = `[\t\n\v\f\r\x{1c}-\x{20}\x{85}\x{a0}\x{1680}\x{2000}-\x{200a}\x{2028}\x{2029}\x{202f}\x{205f}\x{3000}]`

// isSpace 는 Python str.isspace 다: 유니코드 White_Space 에 \x1c-\x1f(정보 구분자)가 더해진다.
func isSpace(r rune) bool { return unicode.IsSpace(r) || (r >= 0x1c && r <= 0x1f) }

// strip 은 Python str.strip() 이다.
func strip(s string) string { return strings.TrimFunc(s, isSpace) }

// isLineBreak 는 Python str.splitlines 가 줄을 끊는 글자다(\r\n 은 둘을 한 끊음으로 친다).
func isLineBreak(r rune) bool {
	switch r {
	case '\n', '\r', '\v', '\f', 0x1c, 0x1d, 0x1e, 0x85, 0x2028, 0x2029:
		return true
	}
	return false
}

// splitLines 는 Python str.splitlines() 다(끊는 글자는 버린다). 빈 글은 줄 0개, 끝의 끊음 하나는 빈 줄을 안 만든다.
func splitLines(s string) []string {
	spans := lineSpans(s)
	out := make([]string, 0, len(spans))
	for _, sp := range spans {
		out = append(out, s[sp[0]:sp[1]])
	}
	return out
}

// lineSpans 는 splitLines 의 줄마다 s 안의 바이트 자리 [시작, 끝)이다(끊는 글자는 끝 밖). 같은 줄 나눔을 자리로 낸다 - 정규식 매치 자리와
// 줄을 맞댈 때 쓴다(BodyRest).
func lineSpans(s string) [][2]int {
	var out [][2]int
	start := 0
	for i := 0; i < len(s); {
		r, n := utf8.DecodeRuneInString(s[i:])
		i += n
		if !isLineBreak(r) {
			continue
		}
		out = append(out, [2]int{start, i - n})
		if r == '\r' && i < len(s) && s[i] == '\n' {
			i++
		}
		start = i
	}
	if start < len(s) {
		out = append(out, [2]int{start, len(s)})
	}
	return out
}

// isWord 는 Python re 의 \w(str 패턴)다: 글자 · 숫자(유니코드) 또는 밑줄.
func isWord(r rune) bool { return r == '_' || unicode.IsLetter(r) || unicode.IsNumber(r) }

// ClipRunes 는 Python s[:n] 이다(바이트가 아니라 글자로 자른다).
func ClipRunes(s string, n int) string {
	if utf8.RuneCountInString(s) <= n {
		return s
	}
	return string([]rune(s)[:n])
}
