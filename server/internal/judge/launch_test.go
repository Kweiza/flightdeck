package judge

import (
	"errors"
	"regexp"
	"strings"
	"testing"
)

// 띄운 자리는 원문 그대로 받거나 사유 코드로 거절한다: 정리해서 받지 않고(앞뒤 공백 · `./` · 빈 성분 · 끝 `/`), 받은 값은 그대로
// 다시 넣어도 같으며(재제출 왕복), 증분 026 의 CHECK 꼴(성분이 `/` · 제어 문자 없는 글 하나 이상)을 늘 지난다 - 저장층 거절이 세션
// 열기를 세우지 않게 CHECK 보다 넓게 막는다.
func TestCanonicalLaunchRel(t *testing.T) {
	long := strings.Repeat("a", LaunchRelMaxBytes)
	deep := strings.Repeat("a/", LaunchRelMaxComponents-1) + "a"
	for _, c := range []struct {
		name, raw, code string
	}{
		{"뿌리", "", ""},
		{"한 성분", "board", ""},
		{"하위 경로", "board/src/ui", ""},
		{"공백 · 글롭 · 점이 든 이름", " a b/[x]*?/.hidden/v1.2", ""},
		{"한글", "보드/화면", ""},
		{"상한", long, ""},
		{"성분 상한", deep, ""},

		{"깨진 UTF-8", "a/\xff", LaunchRelUTF8},
		{"치환 문자", "a/�", LaunchRelReplacement},
		{"NUL", "a\x00b", LaunchRelControl},
		{"개행", "a\nb", LaunchRelControl},
		{"끝 개행", "a\n", LaunchRelControl},
		{"탭", "a\tb", LaunchRelControl},
		{"DEL", "a\x7fb", LaunchRelControl},
		{"C1", "a\u0085b", LaunchRelControl},
		{"줄 구분자", "a b", LaunchRelControl},
		{"문단 구분자", "a b", LaunchRelControl},
		{"역슬래시", `a\b`, LaunchRelBackslash},
		{"절대경로", "/a", LaunchRelAbsolute},
		{"뿌리 하나", "/", LaunchRelAbsolute},
		{"끝 /", "a/", LaunchRelTrailing},
		{"빈 성분", "a//b", LaunchRelEmptyPart},
		{"점", ".", LaunchRelDot},
		{"점 성분", "a/./b", LaunchRelDot},
		{"앞 점", "./a", LaunchRelDot},
		{"점점", "..", LaunchRelDot},
		{"점점 성분", "a/../b", LaunchRelDot},
		{"넘는 길이", long + "a", LaunchRelTooLong},
		{"넘는 성분", deep + "/a", LaunchRelTooDeep},
	} {
		got, err := CanonicalLaunchRel(c.raw)
		if c.code == "" {
			if err != nil || got != c.raw {
				t.Errorf("%s: %q → %q, %v(기대 그대로 받기)", c.name, c.raw, got, err)
				continue
			}
			if again, err := CanonicalLaunchRel(got); err != nil || again != got {
				t.Errorf("%s: 받은 값 %q 를 다시 넣으면 %q, %v", c.name, got, again, err)
			}
			continue
		}
		var why *LaunchRelError
		if !errors.As(err, &why) || why.Code != c.code || why.Bytes != len(c.raw) || got != "" {
			t.Errorf("%s: %q → %q, %v(기대 코드 %s · %d 바이트)", c.name, c.raw, got, err, c.code, len(c.raw))
		}
	}
}

// 받은 값은 모두 증분 026 의 CHECK 꼴(`^([^/[:cntrl:]]+(/[^/[:cntrl:]]+)*)?$`)을 지난다 - 성분 규칙이 CHECK 보다 좁지 않다. 바이트를
// 하나씩 바꿔 본 경로들로 잰다(받은 것이 하나라도 CHECK 밖이면 빨강).
func TestCanonicalLaunchRelStaysInsideTheCheck(t *testing.T) {
	check := regexp.MustCompile(`^([^/\p{Cc}]+(/[^/\p{Cc}]+)*)?$`)
	accepted := 0
	for _, base := range []string{"a/b", "ab", "a/b/c"} {
		for i := 0; i <= len(base); i++ {
			for _, r := range []string{"", "/", "//", ".", "..", "\x00", "\n", " ", "\\", " ", "\x7f", "가"} {
				raw := base[:i] + r + base[i:]
				got, err := CanonicalLaunchRel(raw)
				if err != nil {
					continue
				}
				accepted++
				if !check.MatchString(got) {
					t.Errorf("%q 를 받았는데 CHECK 꼴 밖이다", got)
				}
			}
		}
	}
	if accepted == 0 {
		t.Fatal("받은 값이 하나도 없다 - 시험이 아무것도 안 쟀다")
	}
}
