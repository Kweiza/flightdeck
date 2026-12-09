package attach

import (
	"regexp"
	"sort"
	"strings"

	"github.com/kweiza/flightdeck/internal/board"
	"golang.org/x/text/cases"
	"golang.org/x/text/unicode/norm"
)

// 거절 규칙은 board/board.py 의 file_denied 를 옮긴 **한 벌**이다(표와 판정 순서가 같다). 대조 시험(deny_py_test.go)이 그 파이썬 함수를
// 같은 말뭉치에 돌려 판정 글을 맞댄다 - 한쪽을 고치면 다른 쪽도 고친다. 내용 머리 판정은 blob.SecretHead 다.

// secretWords 는 board.py SECRET_WORDS 다: 소문자로 바꾼(ASCII · fold) 조각 안 어디든 부분 문자열(serviceAccountKey 도 - 오탐은 감수).
// 보이지 않는 글자를 지운 꼴에서도 잰다(s<U+200B>ecret.txt). 보이는 구분자(_ · - · 점)는 지우지 않는다(오탐을 늘린다).
var secretWords = []string{"key", "secret", "token", "credential", "password", "passwd", "private", "auth",
	"netrc", "pgpass", "npmrc", "pypirc"}

// secretJoined 는 board.py SECRET_JOINED 다: 여러 조각 낱말은 조각 사이 a-z0-9 아닌 글자(_ · - · 점 · 보이지 않는 글자)를 건너뛰어 잰다
// (id_rsa.txt · ID-RSA.md · id.ed25519.png). ssh 키 이름은 앞이 처음이거나 a-z0-9 아닌 글자일 때만(android-rsa.md 는 통과).
var secretJoined = regexp.MustCompile(`(?:^|[^a-z0-9])id[^a-z0-9]*(?:rsa|dsa|ecdsa|ed25519)|service[^a-z0-9]*account|admin[^a-z0-9]*sdk` +
	`|kube[^a-z0-9]*config`)

// secretTokens 는 board.py SECRET_TOKENS 다: 점으로 자른 조각 가운데 **첫 조각이 아닌** 것이 이것과 같을 때만(prod.env.json ·
// cert.pem.txt · a.p12.png 는 거절, env.ts · vite-env.d.ts · live-p8.sh 는 통과). 이름이 점으로 시작하면(.env) 숨김이 먼저 막는다.
var secretTokens = map[string]bool{"env": true, "dotenv": true, "pem": true, "p8": true, "p12": true, "pfx": true, "jks": true,
	"keystore": true, "ppk": true, "kdbx": true}

// dotAllowed 는 board.py DOT_ALLOWED 다(작업자 워크트리 · 스크린숏이 사는 숨김 조각).
var dotAllowed = map[string]bool{".claude": true, ".playwright-mcp": true}

// asciiLower 는 board.py ascii_lower 다: A-Z 만 소문자로(İ · K(켈빈) 같은 비ASCII 는 그대로 - 두 언어의 유니코드 소문자 규칙 차이를 없앤다).
// 확장자 판정은 이 꼴로만 잰다. 숨김 · 비밀 꼴 이름은 fold 꼴로도 잰다(nameForms).
func asciiLower(s string) string {
	b := []byte(s)
	for i, c := range b {
		if 'A' <= c && c <= 'Z' {
			b[i] = c + ('a' - 'A')
		}
	}
	return string(b)
}

// invisibleRanges 는 board.py INVISIBLE_RANGES 다: 보이지 않는 글자를 명시 목록으로 박는다 - 서식 글자(유니코드 15 의 Cf 범주 전부 -
// U+00AD · U+200B..200F · U+2060.. · U+FEFF · 태그 글자 등)와 기본 무시 글자 가운데 Mn(U+034F 결합 문자소 이음 · U+17B4..17B5 ·
// U+180B..180F 몽골 이체 선택자 · U+FE00..FE0F · U+E0100..E01EF 이체 선택자). unicode.Cf · unicodedata 를 그대로 쓰지 않는 까닭: 보드가
// 도는 파이썬 3.9 는 유니코드 13 이라 U+0890 · U+0891 · U+13439..1343F · U+180F 를 모른다(두 판의 판정이 갈린다). 대조 시험이 두 목록을
// 맞대고, 두 판의 시험이 각자 런타임의 Cf 를 다 덮는지 잰다(유니코드가 Cf 를 더하면 빨갛다 - 두 목록을 함께 늘린다). 이 목록에 결합 등급이
// 0 아닌 글자는 없다(정규화의 결합 문자 재정렬이 이 글자를 ASCII 글자 너머로 옮기지 않는다).
var invisibleRanges = [][2]rune{{0x00AD, 0x00AD}, {0x034F, 0x034F}, {0x0600, 0x0605}, {0x061C, 0x061C}, {0x06DD, 0x06DD},
	{0x070F, 0x070F}, {0x0890, 0x0891}, {0x08E2, 0x08E2}, {0x17B4, 0x17B5}, {0x180B, 0x180F}, {0x200B, 0x200F}, {0x202A, 0x202E},
	{0x2060, 0x2064}, {0x2066, 0x206F}, {0xFE00, 0xFE0F}, {0xFEFF, 0xFEFF}, {0xFFF9, 0xFFFB}, {0x110BD, 0x110BD}, {0x110CD, 0x110CD},
	{0x13430, 0x1343F}, {0x1BCA0, 0x1BCA3}, {0x1D173, 0x1D17A}, {0xE0001, 0xE0001}, {0xE0020, 0xE007F}, {0xE0100, 0xE01EF}}

// stripInvisible 은 board.py strip_invisible 이다: invisibleRanges 의 글자를 지운다. 순수 함수다. 판정에만 쓴다(사유 글은 원래 조각).
func stripInvisible(s string) string {
	return strings.Map(func(r rune) rune {
		for _, rg := range invisibleRanges {
			if rg[0] <= r && r <= rg[1] {
				return -1
			}
		}
		return r
	}, s)
}

// fold 는 board.py fold 다: 호환 분해(NFKD) → 대소문자 접기(full case folding, 터키어 규칙 없이) → 정준 분해(NFD) → U+034F 지우기.
// APFS 는 정규화 · 대소문자를 무시해 이름을 찾고(켈빈 기호 U+212A 로 적은 Key.txt 가 key.txt 다), 전각 · 수학 글자 · ß 같은 꼴은 눈에는
// 같은 낱말이다. 분해 꼴이라 합성 여부(keý 와 key<U+0301>)가 판정을 가르지 않는다. U+034F 는 x/text 가 결합 문자 31개째부터 끼우고
// (Stream-Safe) 파이썬은 안 끼우므로 두 판이 같아지게 지운다(보이지 않는 글자이기도 하다). 순수 함수다. 판정에만 쓴다(사유 글은 원래 조각).
// 두 판의 유니코드 판이 달라 생기는 차이는 대조 시험(TestFoldMatchesBoardPy)이 글자 하나씩 맞대고, 남는 차이는 foldDrift 다.
func fold(s string) string {
	return strings.ReplaceAll(norm.NFD.String(cases.Fold().String(norm.NFKD.String(s))), "\u034f", "")
}

// foldDrift 는 board.py FOLD_DRIFT 다: 보드가 도는 파이썬 3.9(유니코드 13)와 x/text(유니코드 15)의 fold 가 판정에 닿게 다른 글자 - 유니코드
// 14 가 더한, ASCII 로 접히는 위 첨자 글자들. 이 글자가 든 조각은 접는 법을 맞추지 않고 비밀 꼴로 거절한다(닫힌 쪽, 일반 이름에 안 쓰인다).
var foldDrift = map[rune]bool{0xA7F2: true, 0xA7F3: true, 0xA7F4: true, 0x107A5: true}

// nameForms 는 board.py name_forms 다: 경로 조각 하나를 재는 꼴들. ASCII 조각은 ASCII 소문자 꼴 하나다(fold 해도 같다). 비ASCII 조각은
// ASCII 소문자 꼴과 fold 꼴을, 각각 원래 꼴과 보이지 않는 글자를 지운 꼴로 잰다 - 지운 꼴은 낱말 사이에 숨긴 글자(s<U+200B>ecret)를, 원래
// 꼴은 그 글자가 ssh 키 이름의 앞 경계 노릇을 하던 것(x<U+200B>id_rsa)을, fold 꼴은 켈빈 · 전각 · ß · 합성 글자를 잡고, ASCII 꼴은 fold 가
// 앞 경계를 지우는 것(² 는 fold 에서 2 라 ²id_rsa 의 id 앞이 a-z0-9 가 된다)을 잡는다.
func nameForms(part string) []string {
	low := asciiLower(part)
	if isASCII(part) {
		return []string{low}
	}
	f := fold(part)
	return []string{low, stripInvisible(low), f, stripInvisible(f)}
}

func isASCII(s string) bool {
	for i := 0; i < len(s); i++ {
		if s[i] >= 0x80 {
			return false
		}
	}
	return true
}

// hiddenName 은 board.py hidden_name 이다: 조각의 어느 꼴(forms = nameForms(조각))이든 점으로 시작하고 허용 숨김 조각이 아니면 숨김이다
// (．gnupg · ․env 처럼 접으면 점인 꼴도).
func hiddenName(forms []string) bool {
	for _, p := range forms {
		if strings.HasPrefix(p, ".") && !dotAllowed[p] {
			return true
		}
	}
	return false
}

// secretName 은 board.py secret_name(part) 다: 경로 조각 하나가 비밀 꼴 이름인가. 순수 함수다. 어느 꼴(forms = nameForms(part))이든
// 걸리면 비밀 꼴이다(닫힌 쪽), foldDrift 글자가 들어 있어도 그렇다.
func secretName(part string, forms []string) bool {
	if strings.ContainsFunc(part, func(r rune) bool { return foldDrift[r] }) {
		return true
	}
	for _, p := range forms {
		if secretForm(p) {
			return true
		}
	}
	return false
}

// secretForm 은 소문자로 바꾼(ASCII 또는 fold) 조각 하나에 세 규칙(낱말 · 여러 조각 낱말 · 점 조각 토큰)을 잰다.
func secretForm(p string) bool {
	for _, w := range secretWords {
		if strings.Contains(p, w) {
			return true
		}
	}
	if secretJoined.MatchString(p) {
		return true
	}
	segs := strings.Split(p, ".")
	for _, t := range segs[1:] {
		if secretTokens[t] {
			return true
		}
	}
	return false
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

// Denied 는 board.py file_denied(path) 다: 거절이면 사유 글, 통과면 빈 글. 순수 함수다. prefixes 는 뿌리 꼴들이다 - 뿌리 자체의
// 조각(우리가 정한 값)은 안 보고 그 아래 조각만 본다. 겹친 뿌리면 맞은 뿌리**마다** 따로 재고 하나라도 거절이면 거절이다(위 뿌리 기준도 -
// 맞은 뿌리가 없으면 전체 경로로 잰다, 닫힌 쪽). 사유는 prefixes 순서로 처음 거절한 것이다.
func Denied(path string, prefixes []string) string {
	ext := asciiLower(pyExt(path))
	if !knownExt[ext] {
		if ext == "" {
			return "보여 줄 수 있는 확장자가 아님: (없음)"
		}
		return "보여 줄 수 있는 확장자가 아님: " + ext
	}
	matched := false
	for _, root := range prefixes {
		if strings.HasPrefix(path, root+"/") {
			matched = true
			if why := deniedParts(path[len(root):]); why != "" {
				return why
			}
		}
	}
	if matched {
		return ""
	}
	return deniedParts(path)
}

// DeniedName 은 첨부 참조 이름(본문 `att:` 줄의 이름 칸 원문)의 숨김 · 비밀 꼴 판정이다: 보드가 보이는 그 밑이름(board.DisplayName - 자르기 ·
// 제어 문자 지우기 전)을 Denied 의 조각 판정(deniedParts)에 돌려 고정 사유(ReasonHidden · ReasonSecret), 통과면 빈 글을 낸다. 순수 함수다.
// 서버의 참조 채우기와 보드 첨부 보기가 줄마다 부른다 - 올리기(PUT)는 이름을 안 받으므로 이름 판정을 거치지 않은 옛 기기의 줄도 여기서
// 걸린다. 이름은 내용 경계가 아니다(내용은 PUT 의 blob.SecretHead). 확장자는 안 잰다(이름은 표시용이라 손으로 적은 이름 · 빈 이름이
// 확장자 없이 온다). 디렉토리 조각도 안 잰다(뿌리를 모르는 서버가 홈 · 저장소 이름에 걸리지 않게). 기기와 같은 보수 정책이라 부분 일치
// 오탐(keyboard · monkey 의 key)은 감수한다.
func DeniedName(name string) string { return DeniedBase(board.DisplayName(name)) }

// DeniedBase 는 이미 뽑은 밑이름(board.DisplayName 의 값 - board.Media.Name)의 DeniedName 이다. 순수 함수다. 보드 첨부 보기가 줄의
// 표시명으로 서버 참조 채우기와 같은 답을 낸다.
func DeniedBase(base string) string {
	if why := deniedParts(base); why != "" {
		return deniedReason(why)
	}
	return ""
}

// deniedParts 는 뿌리를 뗀 나머지 조각들의 숨김 · 비밀 꼴 판정이다(board.py denied_parts).
func deniedParts(rest string) string {
	for _, part := range strings.Split(rest, "/") {
		if part == "" {
			continue
		}
		forms := nameForms(part) // fold 는 조각마다 한 번
		if hiddenName(forms) {
			return "숨김 경로 조각: " + part
		}
		if secretName(part, forms) {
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
