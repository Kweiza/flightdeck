package judge

import (
	"strings"
	"testing"
	"unicode/utf8"
)

// TestQuoteSnippetRedactsBeforeCut 는 가림이 자르기보다 먼저인가다. 자른 뒤 가리면 두 꼴이 샌다: (가) 머리부터 자를 때 경계에 걸친 긴 hex
// 덩어리의 앞부분(32자 미만이 되어 가림 꼴이 아니게 된다), (나) span 으로 창을 옮길 때 창 밖으로 밀린 비밀 낱말 뒤의 값.
func TestQuoteSnippetRedactsBeforeCut(t *testing.T) {
	hex40 := "0123456789abcdef0123456789abcdef01234567"
	head := strings.Repeat("가", 40) + " " + hex40 + " 끝"
	if got := QuoteSnippet(head, Span{}, QuoteRunes); strings.Contains(got, hex40[:8]) || utf8.RuneCountInString(got) > QuoteRunes {
		t.Errorf("(가) 경계 덩어리가 샜거나 상한을 넘었다: %q", got)
	}
	text := strings.Repeat("x ", 40) + "token: hunter2 다음 글 " + strings.Repeat("y ", 40) + "끝"
	at := strings.Index(text, "hunter2")
	got := QuoteSnippet(text, Span{Start: at, End: at + len("hunter2")}, QuoteRunes)
	if strings.Contains(got, "hunter") || !strings.Contains(got, "•••") || utf8.RuneCountInString(got) > QuoteRunes {
		t.Errorf("(나) 창 밖 낱말 뒤 값이 샜거나 가린 자리가 안 보인다: %q", got)
	}
}

// TestQuoteSnippetShape 는 인용 꼴이다: 짧으면 그대로(공백 접기 · 제어 문자 걷기), 길면 상한 안에서 잘림 표지, span 이 멀면 그 자리가 보인다.
func TestQuoteSnippetShape(t *testing.T) {
	if got := QuoteSnippet("  A로\n\t해\x00\u0085  ", Span{}, QuoteRunes); got != "A로 해" {
		t.Errorf("짧은 글: %q", got)
	}
	long := strings.Repeat("나", 100)
	if got := QuoteSnippet(long, Span{}, QuoteRunes); utf8.RuneCountInString(got) != QuoteRunes || !strings.HasSuffix(got, "…") {
		t.Errorf("긴 글: %q", got)
	}
	far := strings.Repeat("나", 100) + " 표지 " + strings.Repeat("다", 100)
	at := strings.Index(far, "표지")
	got := QuoteSnippet(far, Span{Start: at, End: at + len("표지")}, QuoteRunes)
	if !strings.Contains(got, "표지") || utf8.RuneCountInString(got) != QuoteRunes || !strings.HasPrefix(got, "…") || !strings.HasSuffix(got, "…") {
		t.Errorf("먼 span: %q", got)
	}
	tail := strings.Repeat("나", 100) + " 끝표지"
	at = strings.Index(tail, "끝표지")
	if got := QuoteSnippet(tail, Span{Start: at, End: len(tail)}, QuoteRunes); !strings.HasSuffix(got, "끝표지") || utf8.RuneCountInString(got) != QuoteRunes {
		t.Errorf("끝 span: %q", got)
	}
	if QuoteSnippet("", Span{}, QuoteRunes) != "" || QuoteSnippet("abc", Span{}, 1) != "" {
		t.Error("빈 글 · 상한 1 이 빈 글이 아니다")
	}
}
