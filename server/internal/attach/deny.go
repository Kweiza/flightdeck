package attach

import (
	"sort"
	"strings"
)

// 거절 규칙은 board/board.py 의 file_denied 를 옮긴 **한 벌**이다(표 넷과 판정 순서가 같다). 대조 시험(deny_py_test.go)이 그 파이썬 함수를
// 같은 말뭉치에 돌려 판정 글을 맞댄다 - 한쪽을 고치면 다른 쪽도 고친다.

// secretWords 는 board.py SECRET_WORDS 다(조각 안 어디든 - 오탐은 감수).
var secretWords = []string{"key", "secret", "token", "credential", "password", "passwd", "private", "auth"}

// dotAllowed 는 board.py DOT_ALLOWED 다(작업자 워크트리 · 스크린숏이 사는 숨김 조각).
var dotAllowed = map[string]bool{".claude": true, ".playwright-mcp": true}

// secretSuffixes 는 비밀 꼴 확장자다.
var secretSuffixes = []string{".pem", ".p12", ".jks", ".keystore"}

// TextTypes · MediaTypes 는 board.py TEXT_TYPES · MEDIA_TYPES 의 확장자다(값 형식은 보드 몫이라 여기서는 이름만 쓴다).
var (
	TextTypes = []string{".md", ".markdown", ".log", ".txt", ".json", ".jsonl", ".csv", ".gd", ".py", ".sh", ".toml", ".yaml", ".yml",
		".ts", ".tscn"}
	MediaTypes = []string{".mp4", ".m4v", ".webm", ".mov", ".webp", ".png", ".jpg", ".jpeg", ".gif", ".ogg", ".wav", ".mp3"}
)

var knownExt = func() map[string]bool {
	m := map[string]bool{}
	for _, e := range append(append([]string{}, TextTypes...), MediaTypes...) {
		m[e] = true
	}
	return m
}()

// pyExt 는 Python os.path.splitext(path)[1] 이다: 마지막 조각에서 앞쪽 점들을 건너뛴 뒤의 마지막 점부터. 순수 함수다.
func pyExt(path string) string {
	base := path[strings.LastIndex(path, "/")+1:]
	i := 0
	for i < len(base) && base[i] == '.' {
		i++
	}
	dot := strings.LastIndex(base[i:], ".")
	if dot < 0 {
		return ""
	}
	return base[i+dot:]
}

// SortPrefixes 는 뿌리 접두 목록을 board.py roots_of 처럼 길이 내림차순으로 줄 세운다(같은 길이는 글자 순 - 판정에는 영향 없다).
func SortPrefixes(ps []string) []string {
	out := append([]string(nil), ps...)
	sort.SliceStable(out, func(i, j int) bool {
		if len(out[i]) != len(out[j]) {
			return len(out[i]) > len(out[j])
		}
		return out[i] < out[j]
	})
	return out
}

// Denied 는 board.py file_denied(path) 다: 거절이면 사유 글, 통과면 빈 글. 순수 함수다. prefixes 는 board.py ROOT_PREFIXES 처럼 길이
// 내림차순인 뿌리 꼴들이다(SortPrefixes) - 뿌리 자체의 조각(우리가 정한 값)은 안 보고 그 아래 조각만 본다.
func Denied(path string, prefixes []string) string {
	ext := strings.ToLower(pyExt(path))
	if !knownExt[ext] {
		if ext == "" {
			return "보여 줄 수 있는 확장자가 아님: (없음)"
		}
		return "보여 줄 수 있는 확장자가 아님: " + ext
	}
	for _, root := range prefixes {
		if strings.HasPrefix(path, root+"/") {
			path = path[len(root):]
			break
		}
	}
	for _, part := range strings.Split(path, "/") {
		p := strings.ToLower(part)
		if p == "" {
			continue
		}
		if strings.HasPrefix(p, ".") && !dotAllowed[p] {
			return "숨김 경로 조각: " + part
		}
		secret := false
		for _, w := range secretWords {
			if strings.Contains(p, w) {
				secret = true
				break
			}
		}
		for _, s := range secretSuffixes {
			if strings.HasSuffix(p, s) {
				secret = true
			}
		}
		if secret {
			return "비밀 꼴 이름: " + part
		}
	}
	return ""
}

// deniedReason 은 Denied 의 글을 본문에 싣는 고정 사유로 접는다(조각 이름 · 경로를 안 싣는다).
func deniedReason(why string) string {
	switch {
	case strings.HasPrefix(why, "숨김 경로"):
		return ReasonHidden
	case strings.HasPrefix(why, "비밀 꼴"):
		return ReasonSecret
	default:
		return ReasonExtension
	}
}
