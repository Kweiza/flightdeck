package shellq

import (
	"os/exec"
	"strings"
	"testing"
)

// Quote · Word 가 낸 글은 진짜 셸에서 원래 글 하나로 돌아온다. Word 는 안전 문자만인 글을 그대로 둔다.
func TestQuoteAndWordRoundTripThroughTheShell(t *testing.T) {
	if _, err := exec.LookPath("sh"); err != nil {
		t.Skip("셸이 없다")
	}
	for _, s := range []string{"", "a", "web/board", "it's", "a b", "$HOME", "*", "-x", "한글", "a\nb", `\'"`, ":(top)x"} {
		for _, q := range []string{Quote(s), Word(s)} {
			out, err := exec.Command("sh", "-c", "printf '%s' "+q).Output()
			if err != nil || string(out) != s {
				t.Errorf("%q → %s → %q (%v)", s, q, out, err)
			}
		}
	}
	for s, want := range map[string]string{"web/board": "web/board", "a:b-c_d.e": "a:b-c_d.e", "-x": "'-x'", "": "''", "a b": "'a b'"} {
		if got := Word(s); got != want {
			t.Errorf("Word(%q) = %s, %s 여야 한다", s, got, want)
		}
	}
	if q := Quote("it's"); !strings.HasPrefix(q, "'") || q != `'it'\''s'` {
		t.Errorf("Quote = %s", q)
	}
}

func TestPlainRefusesControlCharacters(t *testing.T) {
	for s, want := range map[string]bool{"": true, "a b": true, "it's;$(x)": true, "한글": true,
		"a\nb": false, "a\tb": false, "\x1b[2J": false, "a\x7f": false, "\u0085": false, "\xff": false} {
		if got := Plain(s); got != want {
			t.Errorf("Plain(%q) = %v, want %v", s, got, want)
		}
	}
}
