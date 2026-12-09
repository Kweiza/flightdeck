package attachname

import (
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"unicode"
)

// TestInvisibleMatchesBoardPy 는 보이지 않는 글자 목록이 board.py INVISIBLE_RANGES 와 같은지 맞댄다(파이썬이 없으면 실패 - 건너뛰면 두 판이
// 조용히 갈린다).
func TestInvisibleMatchesBoardPy(t *testing.T) {
	py, err := exec.LookPath("python3")
	if err != nil {
		t.Fatal("python3 가 없다 - 목록 대조를 못 한다")
	}
	raw, err := exec.Command(py, "-I", "-B", "-c", `
import json, sys
sys.path.insert(0, sys.argv[1])
import board
print(json.dumps(board.INVISIBLE_RANGES))
`, filepath.Join("..", "..", "..", "board")).Output()
	if err != nil {
		t.Fatalf("board.py 를 못 돌렸다: %v", err)
	}
	var want [][2]rune
	if err := json.Unmarshal(raw, &want); err != nil {
		t.Fatalf("파이썬 표를 못 읽었다(%v): %s", err, raw)
	}
	if !slices.Equal(want, invisibleRanges) {
		t.Fatalf("보이지 않는 글자 목록이 다르다: Go %X · board.py %X", invisibleRanges, want)
	}
}

// TestInvisibleCoversCf 는 보이지 않는 글자 목록이 이 Go 의 유니코드 Cf(서식) 범주를 다 덮는지 잰다 - Go 가 새 유니코드로 Cf 를 더하면
// 빨갛다(두 판의 목록을 함께 늘린다). 파이썬 쪽은 test_board.py 가 그 런타임의 unicodedata 로 같은 것을 잰다.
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

// TestFoldMatchesBoardPy 는 fold 가 board.py fold 와 한 벌인지 잰다. 모든 코드 포인트에서 fold 꼴의 투영(foldProjection - 비밀 꼴 ·
// 숨김 규칙은 ASCII 와 보이지 않는 글자로만 잰다)이 같아야 하고, 다른 글자는 foldDrift 뿐이어야 한다(그 글자는 판정이 접는 법과 무관하게
// 거절이다). 분해 꼴이라 합성이 없고 보이지 않는 글자의 결합 등급이 모두 0 이라, 글자마다 투영이 같으면 문자열의 판정도 같다 - 결합 문자
// 재정렬은 비ASCII 끼리만 자리를 바꾼다. 여러 글자 꼴(foldProbes)은 fold 꼴 자체를 맞댄다. x/text 와 파이썬 unicodedata 의 유니코드 판이
// 다르면 빨갛다. 보드가 도는 /usr/bin/python3(3.9 는 유니코드 13)가 있으면 그것으로도 잰다.
func TestFoldMatchesBoardPy(t *testing.T) {
	want := map[string]string{}
	for c := rune(0x80); c <= unicode.MaxRune; c++ {
		if 0xD800 <= c && c <= 0xDFFF {
			continue
		}
		if p := foldProjection(fold(string(c))); p != "\x00" {
			want[strconv.Itoa(int(c))] = p
		}
	}
	if len(want) == 0 {
		t.Fatal("투영이 남는 글자를 하나도 못 셌다")
	}
	probes := make([]string, len(foldProbes))
	for i, p := range foldProbes {
		probes[i] = fold(p)
	}
	py, err := exec.LookPath("python3")
	if err != nil {
		t.Fatal("python3 가 없다 - fold 대조를 못 한다")
	}
	pys := []string{py}
	if _, err := os.Stat("/usr/bin/python3"); err == nil {
		pys = append(pys, "/usr/bin/python3")
	} else {
		t.Log("/usr/bin/python3 가 없다 - 3.9 대조 건너뜀")
	}
	in, _ := json.Marshal(foldProbes)
	for _, py := range pys {
		cmd := exec.Command(py, "-I", "-B", "-c", `
import json, sys
sys.path.insert(0, sys.argv[1])
import board
def proj(s):
    out = []
    for ch in s:
        if ch < "\x80":
            out.append(ch)
        elif not board.strip_invisible(ch):
            out.append("~")
        elif not out or out[-1] != "\0":
            out.append("\0")
    return "".join(out)
chars = {}
for c in range(0x80, 0x110000):
    if 0xD800 <= c <= 0xDFFF:
        continue
    p = proj(board.fold(chr(c)))
    if p != "\0":
        chars[str(c)] = p
probes = [board.fold(p) for p in json.load(sys.stdin)]
print(json.dumps({"chars": chars, "probes": probes, "drift": sorted(board.FOLD_DRIFT)}))
`, filepath.Join("..", "..", "..", "board"))
		cmd.Stdin = strings.NewReader(string(in))
		out, err := cmd.Output()
		if err != nil {
			t.Fatalf("%s 로 board.py 를 못 돌렸다: %v", py, err)
		}
		var got struct {
			Chars  map[string]string
			Probes []string
			Drift  []rune
		}
		if err := json.Unmarshal(out, &got); err != nil {
			t.Fatalf("%s 의 답을 못 읽었다: %v", py, err)
		}
		if len(got.Drift) != len(foldDrift) {
			t.Fatalf("%s: foldDrift 표가 다르다: Go %v · board.py %X", py, foldDrift, got.Drift)
		}
		for _, r := range got.Drift {
			if !foldDrift[r] {
				t.Fatalf("%s: board.py FOLD_DRIFT 의 U+%04X 가 Go 표에 없다", py, r)
			}
		}
		keys := map[string]bool{}
		for k := range want {
			keys[k] = true
		}
		for k := range got.Chars {
			keys[k] = true
		}
		for k := range keys {
			n, _ := strconv.Atoi(k)
			if foldDrift[rune(n)] {
				continue
			}
			if got.Chars[k] != want[k] {
				t.Errorf("%s: U+%04X 의 fold 투영 Go %q · board.py %q", py, n, want[k], got.Chars[k])
			}
		}
		if !slices.Equal(got.Probes, probes) {
			for i := range probes {
				if i >= len(got.Probes) || got.Probes[i] != probes[i] {
					t.Errorf("%s: %q 의 fold Go %+q · board.py %+q", py, foldProbes[i], probes[i], got.Probes[i])
				}
			}
		}
	}
}
