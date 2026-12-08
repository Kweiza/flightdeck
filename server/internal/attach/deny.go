package attach

import (
	"regexp"
	"sort"
	"strings"

	"github.com/kweiza/flightdeck/internal/blob"
)

// 거절 규칙은 board/board.py 의 file_denied · secret_head 를 옮긴 **한 벌**이다(표와 판정 순서가 같다). 대조 시험(deny_py_test.go)이 그 파이썬 함수를
// 같은 말뭉치에 돌려 판정 글을 맞댄다 - 한쪽을 고치면 다른 쪽도 고친다.

// secretWords 는 board.py SECRET_WORDS 다: 조각을 소문자로 바꿔 a-z0-9 만 남긴 꼴 안 어디든(오탐은 감수). 대소문자 · _ · - · 점 ·
// 보이지 않는 글자로 이름을 비틀어도(ID-RSA.txt · id_rsa.txt · id.rsa.png) 같은 낱말로 잡힌다.
var secretWords = []string{"key", "secret", "token", "credential", "password", "passwd", "private", "auth",
	"idrsa", "iddsa", "idecdsa", "ided25519",
	"netrc", "pgpass", "npmrc", "pypirc", "kubeconfig", "serviceaccount", "adminsdk"}

// secretTokens 는 board.py SECRET_TOKENS 다: a-z0-9 아닌 글자로 자른 낱말 하나로 선 것만(prod.env.txt · cert.pem.png 는 거절, environment 는
// 통과).
var secretTokens = map[string]bool{"env": true, "dotenv": true, "pem": true, "p8": true, "p12": true, "pfx": true, "jks": true,
	"keystore": true, "ppk": true, "kdbx": true}

// dotAllowed 는 board.py DOT_ALLOWED 다(작업자 워크트리 · 스크린숏이 사는 숨김 조각).
var dotAllowed = map[string]bool{".claude": true, ".playwright-mcp": true}

// nonAlnum 은 a-z0-9 아닌 글자다(board.py 의 [^a-z0-9] - 소문자로 바꾼 뒤에 쓴다).
var nonAlnum = regexp.MustCompile(`[^a-z0-9]+`)

// secretName 은 board.py secret_name(part) 다: 경로 조각 하나가 비밀 꼴 이름인가. 순수 함수다.
func secretName(part string) bool {
	p := strings.ToLower(part)
	squash := nonAlnum.ReplaceAllString(p, "")
	for _, w := range secretWords {
		if strings.Contains(squash, w) {
			return true
		}
	}
	for _, t := range nonAlnum.Split(p, -1) {
		if secretTokens[t] {
			return true
		}
	}
	return false
}

// secretHead 는 board.py SECRET_HEAD 다(같은 식 - 대조 시험이 맞댄다).
var secretHead = regexp.MustCompile(`-----BEGIN (?:[A-Z0-9]+ )*PRIVATE KEY(?: BLOCK)?-----|PuTTY-User-Key-File-[0-9]+:|[Aa][Ww][Ss]_[Ss][Ee][Cc][Rr][Ee][Tt]_[Aa][Cc][Cc][Ee][Ss][Ss]_[Kk][Ee][Yy]`)

// SecretHead 는 board.py secret_head(head) 다: 내용 앞 바이트(많아야 blob.SniffLen)가 개인 키 · 자격 꼴인가. 이름을 바꿔 붙인 키
// 파일을 잡는다. 순수 함수다.
func SecretHead(head []byte) bool {
	if len(head) > blob.SniffLen {
		head = head[:blob.SniffLen]
	}
	return secretHead.Match(head)
}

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
		if secretName(part) {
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
