package attach

import (
	"net/url"
	"strings"
	"unicode"

	"github.com/kweiza/flightdeck/internal/board"
)

// 줄 꼴(설계 「줄 문법」): 바꾼 줄은 `<머리>: att:sha256:<hex> <이름>` 이거나 `<머리>: (못 올림: <이름>, <사유>)` 다. 이름은 적힌 값의 밑이름
// (`/` · `\` 둘 다 구분자)만 싣고, 사유는 아래 고정 표에서만 온다 - 로컬 경로 · 디렉토리 · 서버 글이 본문에 안 나간다.

// FailPrefix 는 못 올림 값의 머리다.
const FailPrefix = "(못 올림:"

// 사유 표. 본문에 실리는 글은 이것뿐이다(상한 사유만 종류 · 숫자가 붙는다).
const (
	ReasonNotAbsolute  = "절대 경로가 아님"
	ReasonOutside      = "허용 폴더 밖"
	ReasonRepo         = "등록 전 저장소"
	ReasonNoSession    = "세션을 몰라 스크래치 허용 없음"
	ReasonOtherSession = "다른 세션 스크래치"
	ReasonSymlink      = "기호 링크"
	ReasonNotRegular   = "일반 파일이 아님"
	ReasonHardLink     = "하드 링크"
	ReasonMissing      = "파일이 없음"
	ReasonUnreadable   = "읽을 수 없음"
	ReasonNoRealPath   = "실제 경로를 못 읽음"
	ReasonHidden       = "숨김 경로"
	ReasonSecret       = "비밀 꼴 이름"
	ReasonExtension    = "보여 줄 수 없는 확장자"
	ReasonIgnored      = "git 이 무시하는 파일"
	ReasonIgnoreUnsure = "git 무시 판정을 못 함"
	ReasonEmpty        = "빈 파일"
	ReasonChanged      = "올리는 사이 파일이 바뀜"
	ReasonTimeout      = "시간 초과"
	ReasonOS           = "이 OS 에서는 못 올림"
	ReasonOverCount    = "한 쓰기 첨부 64개 넘음"
	ReasonNoCopy       = "사본을 못 뜸"
	ReasonOldServer    = "서버가 첨부를 모름"
	ReasonUnreachable  = "서버에 닿지 않음"
	ReasonAuth         = "인증 거절"
	ReasonAccountOnly  = "계정 기기 토큰이 아님(fd login)"
	ReasonQuota        = "서버 첨부 용량이 참"
	ReasonServerOff    = "서버 첨부를 못 씀"
	ReasonBusy         = "서버가 바쁨"
	ReasonRefused      = "이 서버로 보내지 않음"
	ReasonRateLimited  = "서버가 요청을 줄이라 함"
)

// nameMax 는 이름의 룬 상한이다(board.AttachmentNameMax 와 같다).
const nameMax = board.AttachmentNameMax

// BaseName 은 적힌 값의 밑이름이다: `/` · `\` 둘 다 구분자로 마지막 조각, 제어 문자 없음, 앞뒤 공백 뺌, nameMax 룬. 순수 함수다. 비면
// 「이름 없음」.
func BaseName(v string) string {
	if i := strings.LastIndexAny(v, `/\`); i >= 0 {
		v = v[i+1:]
	}
	v = strings.Map(func(r rune) rune {
		if unicode.IsControl(r) || r == ' ' || r == ' ' {
			return -1
		}
		return r
	}, v)
	v = strings.TrimSpace(v)
	if r := []rune(v); len(r) > nameMax {
		v = string(r[:nameMax])
	}
	if v == "" {
		return "이름 없음"
	}
	return v
}

// RefLine 은 올린 첨부의 줄이다.
func RefLine(kind, sha, name string) string {
	return kind + ": att:sha256:" + sha + " " + name
}

// FailLine 은 못 올린 첨부의 줄이다.
func FailLine(kind, name, reason string) string {
	return kind + ": " + FailPrefix + " " + name + ", " + reason + ")"
}

// valueKind 는 규약 줄 값의 갈래다.
type valueKind int

const (
	valuePath valueKind = iota // 바꿀 것(경로든 아니든 - 절대 경로가 아니면 못 올림)
	valueRef                   // 이미 첨부 참조
	valueFail                  // 이미 못 올림 줄
	valueURL                   // 값 전체가 외부 URL
)

// classify 는 값 v 의 갈래다. 순수 함수다.
func classify(v string) valueKind {
	switch {
	case strings.HasPrefix(v, FailPrefix):
		return valueFail
	case isRef(v):
		return valueRef
	case isURL(v):
		return valueURL
	}
	return valuePath
}

func isRef(v string) bool { _, _, ok := board.AttachmentValue(v); return ok }

// isURL 은 값 **전체**가 유효한 http(s) URL 인가다(공백 · 제어 문자 없음, 호스트 있음).
func isURL(v string) bool {
	if strings.IndexFunc(v, func(r rune) bool { return unicode.IsSpace(r) || unicode.IsControl(r) }) >= 0 {
		return false
	}
	u, err := url.Parse(v)
	return err == nil && (u.Scheme == "http" || u.Scheme == "https") && u.Host != ""
}

// unquote 는 앞뒤가 짝 맞는 따옴표(" ' `) 하나를 벗긴다.
func unquote(v string) string {
	if len(v) >= 2 {
		switch q := v[0]; q {
		case '"', '\'', '`':
			if v[len(v)-1] == q {
				return v[1 : len(v)-1]
			}
		}
	}
	return v
}

// expandPath 는 값을 경로로 편다: 따옴표 벗김 → `~/` 를 home 으로. 절대 경로(`/` 시작)가 아니면 ok=false.
func expandPath(v, home string) (string, bool) {
	p := unquote(strings.TrimSpace(v))
	if strings.HasPrefix(p, "~/") && home != "" {
		p = strings.TrimRight(home, "/") + p[1:]
	}
	if !strings.HasPrefix(p, "/") {
		return "", false
	}
	return cleanPath(p), true
}

// cleanPath 는 어휘 정리(`.` · `..` · 겹 `/`)다 - 기호 링크는 안 따른다(판정은 핸들 실경로가 한다).
func cleanPath(p string) string {
	parts := strings.Split(p, "/")
	out := make([]string, 0, len(parts))
	for _, s := range parts {
		switch s {
		case "", ".":
		case "..":
			if len(out) > 0 {
				out = out[:len(out)-1]
			}
		default:
			out = append(out, s)
		}
	}
	return "/" + strings.Join(out, "/")
}

// within 은 p 가 root 와 같거나 그 마디 아래인가다(`/a/b` 는 `/a/bc` 를 안 품는다). 순수 함수다.
func within(p, root string) bool {
	if root == "/" {
		return strings.HasPrefix(p, "/")
	}
	return p == root || strings.HasPrefix(p, root+"/")
}

// segsUnder 는 root 아래 p 의 마디들이다(within 이 참일 때만 부른다).
func segsUnder(p, root string) []string {
	rest := strings.TrimPrefix(strings.TrimPrefix(p, root), "/")
	if rest == "" {
		return nil
	}
	return strings.Split(rest, "/")
}
