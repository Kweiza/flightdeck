package attachname

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"unicode"
)

// TestInvisibleCoversCf 는 보이지 않는 글자 목록이 이 Go 의 유니코드 Cf(서식) 범주를 다 덮는지 잰다 - Go 가 새 유니코드로 Cf 를 더하면
// 빨갛다(목록을 함께 늘린다).
func TestInvisibleCoversCf(t *testing.T) {
	n := 0
	for r := rune(0); r <= unicode.MaxRune; r++ {
		if !unicode.Is(unicode.Cf, r) {
			continue
		}
		n++
		if stripInvisible(string(r)) != "" {
			t.Errorf("U+%04X 는 Cf 인데 목록에 없다(유니코드 %s)", r, unicode.Version)
		}
	}
	if n == 0 {
		t.Fatal("Cf 글자를 하나도 못 셌다")
	}
}

// foldProbes 는 글자 하나로는 안 보이는 여러 글자 fold 꼴이다: 결합 문자 30 · 31개(x/text 는 31개째부터 U+034F 를 끼운다)와 결합 순서.
var foldProbes = []string{
	"a" + strings.Repeat("\u0301", 30) + "b", "a" + strings.Repeat("\u0301", 31) + "b", "a" + strings.Repeat("\u0301", 70) + "b",
	"\uFF4B\uFF45\uFF59\u0316\u0301", "\uFF4B\uFF45\uFF59\u0301\u0316", "\u212Ae\u00FD", "K\u034Fe",
}

// foldProjection 은 fold 꼴을 이름 규칙이 보는 만큼만 남긴다: ASCII 는 그대로, 보이지 않는 글자는 ~, 그 밖의 글자 묶음은 NUL 하나.
func foldProjection(s string) string {
	var b strings.Builder
	last := rune(-1)
	for _, r := range s {
		switch {
		case r < 0x80:
			b.WriteRune(r)
		case stripInvisible(string(r)) == "":
			b.WriteByte('~')
		case last == 0:
			continue
		default:
			b.WriteByte(0)
			r = 0
		}
		last = r
	}
	return b.String()
}

// TestFoldMatchesGolden 은 fold 를 금 표(testdata/fold.json - 옛 Python 보드와 한 벌이던 때 찍었다)와 맞댄다. 모든 코드 포인트에서 fold
// 꼴의 투영(foldProjection - 비밀 꼴 · 숨김 규칙은 ASCII 와 보이지 않는 글자로만 잰다)이 같아야 하고(foldDrift 글자는 판정이 접는 법과
// 무관하게 거절이라 뺀다), 여러 글자 꼴(foldProbes)은 fold 꼴 자체를 맞댄다. 분해 꼴이라 합성이 없고 보이지 않는 글자의 결합 등급이 모두
// 0 이라, 글자마다 투영이 같으면 문자열의 판정도 같다 - 결합 문자 재정렬은 비ASCII 끼리만 자리를 바꾼다. x/text 를 올려 유니코드 판이
// 바뀌면 빨갛다(판정에 닿는지 보고 금 표를 함께 고친다).
func TestFoldMatchesGolden(t *testing.T) {
	raw, err := os.ReadFile(filepath.Join("testdata", "fold.json"))
	if err != nil {
		t.Fatal(err)
	}
	var golden struct {
		Chars  map[string]string
		Probes []struct{ In, Fold string }
	}
	if err := json.Unmarshal(raw, &golden); err != nil {
		t.Fatalf("금 표를 못 읽었다: %v", err)
	}
	if len(golden.Chars) == 0 || len(golden.Probes) != len(foldProbes) {
		t.Fatalf("금 표가 비었거나 여러 글자 꼴 수가 다르다(글자 %d · 꼴 %d, Go 꼴 %d)", len(golden.Chars), len(golden.Probes), len(foldProbes))
	}
	got := map[string]string{}
	for c := rune(0x80); c <= unicode.MaxRune; c++ {
		if 0xD800 <= c && c <= 0xDFFF || foldDrift[c] {
			continue
		}
		if p := foldProjection(fold(string(c))); p != "\x00" {
			got[strconv.Itoa(int(c))] = p
		}
	}
	keys := map[string]bool{}
	for k := range got {
		keys[k] = true
	}
	for k := range golden.Chars {
		keys[k] = true
	}
	for k := range keys {
		if got[k] != golden.Chars[k] {
			n, _ := strconv.Atoi(k)
			t.Errorf("U+%04X 의 fold 투영 Go %q · 금 표 %q", n, got[k], golden.Chars[k])
		}
	}
	for i, p := range golden.Probes {
		if p.In != foldProbes[i] {
			t.Fatalf("여러 글자 꼴 %d 의 입력이 금 표와 다르다: %+q · %+q", i, foldProbes[i], p.In)
		}
		if f := fold(p.In); f != p.Fold {
			t.Errorf("%+q 의 fold Go %+q · 금 표 %+q", p.In, f, p.Fold)
		}
	}
}
