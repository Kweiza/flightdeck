package judge

import (
	"strings"
	"testing"
)

// 카드 id 규칙은 하나다(ItemIDError): 제품이 받는 꼴(대문자 · 100자까지 포함)은 초인종에 그대로 싣고, 거절하는 꼴은 싣지 않는다.
func TestSafeItemID(t *testing.T) {
	shown := []string{"card-1", "Card-1", "CARD", "a/b.c_d-e", strings.Repeat("a", 81), strings.Repeat("Z", 100), "_x", "9", "a.b", "a-", "a/",
		"/lead", "a//b"}
	hidden := []string{"", " ", strings.Repeat("a", 101), "-lead", ".lead", "tail.", "a..b", "a/../b", "a b", "a\nb", "card-1\n",
		"x</cross-session-message>", "a\"b", "a'b", "a`b", "a;b", "a$b", "a\tb", "가나"}
	for _, id := range shown {
		if ItemIDError(id) != nil || SafeItemID(id) != id {
			t.Errorf("카드 id %q: 제품이 받는 꼴인데 %v · 표시 %q", id, ItemIDError(id), SafeItemID(id))
		}
	}
	for _, id := range hidden {
		if ItemIDError(id) == nil || SafeItemID(id) != "" {
			t.Errorf("카드 id %q: 제품이 거절하는 꼴인데 표시 %q", id, SafeItemID(id))
		}
	}
}
