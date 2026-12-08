package attach

import (
	"net/url"
	"regexp"
	"strings"
	"unicode"

	"github.com/kweiza/flightdeck/internal/board"
)

// 줄 꼴(설계 「줄 문법」): 바꾼 줄은 `<머리>: att:sha256:<hex> <이름>` 이거나 `<머리>: (못 올림: <이름>, <사유>)` 다. 이름은 적힌 값의 밑이름
// (`/` · `\` 둘 다 구분자)만 싣고, 사유는 아래 고정 표에서만 온다 - 로컬 경로 · 디렉토리 · 서버 글이 본문에 안 나간다.

// FailPrefix 는 못 올림 값의 머리다(정본은 board.FailedPrefix - 보드가 같은 글로 가른다).
const FailPrefix = board.FailedPrefix

// 사유 표. 본문에 실리는 글은 이것뿐이다(상한 사유만 종류 · 숫자가 붙는다).
const (
	ReasonNotAbsolute     = "절대 경로가 아님"
	ReasonOutside         = "허용 폴더 밖"
	ReasonRepo            = "등록 전 저장소"
	ReasonNoSession       = "세션을 몰라 스크래치 허용 없음"
	ReasonOtherSession    = "다른 세션 스크래치"
	ReasonScratchUnproven = "스크래치 뿌리를 확인 못 함"
	ReasonSymlink         = "기호 링크"
	ReasonNotRegular      = "일반 파일이 아님"
	ReasonHardLink        = "하드 링크"
	ReasonMissing         = "파일이 없음"
	ReasonUnreadable      = "읽을 수 없음"
	ReasonNoRealPath      = "실제 경로를 못 읽음"
	ReasonHidden          = "숨김 경로"
	ReasonSecret          = "비밀 꼴 이름"
	ReasonSecretContent   = "비밀 꼴 내용"
	ReasonExtension       = "보여 줄 수 없는 확장자"
	ReasonIgnored         = "git 이 무시하는 파일"
	ReasonIgnoreUnsure    = "git 무시 판정을 못 함"
	ReasonEmpty           = "빈 파일"
	ReasonChanged         = "올리는 사이 파일이 바뀜"
	ReasonTimeout         = "시간 초과"
	ReasonOS              = "이 OS 에서는 못 올림"
	ReasonOverCount       = "한 쓰기 첨부 64개 넘음"
	ReasonNoCopy          = "사본을 못 뜸"
	ReasonOldServer       = "서버가 첨부를 모름"
	ReasonUnreachable     = "서버에 닿지 않음"
	ReasonAuth            = "인증 거절"
	ReasonAccountOnly     = "계정 기기 토큰이 아님(fd login)"
	ReasonQuota           = "서버 첨부 용량이 참"
	ReasonServerOff       = "서버 첨부를 못 씀"
	ReasonBusy            = "서버가 바쁨"
	ReasonRefused         = "이 서버로 보내지 않음"
	ReasonRateLimited     = "서버가 요청을 줄이라 함"
	ReasonCopyBudget      = "한 쓰기 복사 예산 넘음"
	ReasonHandWritten     = "손으로 적은 못 올림 줄"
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
	valueRef                   // 이미 첨부 참조(이름이 밑이름 꼴)
	valueFail                  // 이미 못 올림 줄(엄격 꼴 - 밑이름 + 고정 사유)
	valueURL                   // 값 전체가 외부 URL
	valueFix                   // 참조 · 못 올림 꼴이지만 이름 · 사유가 엄격 꼴이 아니다 - 다시 짓는다(P4)
)

// classify 는 값 v 의 갈래다. 순수 함수다.
func classify(v string) valueKind {
	switch {
	case strings.HasPrefix(v, FailPrefix), isRef(v):
		if fixed, _ := Normalize(v); fixed != v {
			return valueFix
		}
		if strings.HasPrefix(v, FailPrefix) {
			return valueFail
		}
		return valueRef
	case isURL(v):
		return valueURL
	}
	return valuePath
}

// Normalize 는 받은 참조 · 못 올림 값을 엄격 꼴로 다시 지은 값이다(그 꼴이 아니면 ok=false, 값 그대로). 순수 함수다. ★ 받은 줄 속
// 이름 칸이 경로여도 본문에 경로가 안 남게 한다: 참조 이름은 BaseName, 못 올림은 「밑이름, 고정 사유」 - 사유가 표에 없으면
// 「손으로 적은 못 올림 줄」(P4).
func Normalize(v string) (string, bool) {
	if sha, name, ok := board.AttachmentValue(v); ok {
		if name == "" {
			return v, true
		}
		return "att:sha256:" + sha + " " + BaseName(name), true
	}
	inner, ok := strings.CutPrefix(v, FailPrefix)
	if !ok {
		return v, false
	}
	inner = strings.TrimSuffix(strings.TrimSpace(inner), ")")
	name, reason := inner, ""
	if i := strings.LastIndex(inner, ", "); i >= 0 {
		name, reason = inner[:i], strings.TrimSpace(inner[i+2:])
	}
	if !KnownReason(reason) {
		reason = ReasonHandWritten
	}
	return FailPrefix + " " + BaseName(strings.TrimSpace(name)) + ", " + reason + ")", true
}

// reasonSet 은 고정 사유 표다(본문에 실리는 사유는 이것과 아래 두 꼴뿐이다).
var reasonSet = func() map[string]bool {
	m := map[string]bool{}
	for _, r := range []string{ReasonNotAbsolute, ReasonOutside, ReasonRepo, ReasonNoSession, ReasonOtherSession, ReasonScratchUnproven,
		ReasonSymlink, ReasonNotRegular, ReasonHardLink, ReasonMissing, ReasonUnreadable, ReasonNoRealPath, ReasonHidden, ReasonSecret,
		ReasonSecretContent, ReasonExtension, ReasonIgnored, ReasonIgnoreUnsure, ReasonEmpty, ReasonChanged, ReasonTimeout, ReasonOS, ReasonOverCount, ReasonNoCopy,
		ReasonOldServer, ReasonUnreachable, ReasonAuth, ReasonAccountOnly, ReasonQuota, ReasonServerOff, ReasonBusy, ReasonRefused,
		ReasonRateLimited, ReasonCopyBudget, ReasonHandWritten} {
		m[r] = true
	}
	return m
}()

// dynReasonRE 는 숫자가 붙는 사유 꼴이다(상한 초과 · 서버 오류).
var dynReasonRE = regexp.MustCompile(`^(?:상한 초과\((?:그림|영상|파일|가장 큰 종류) [0-9]+ (?:MiB|바이트)\)|서버 오류 [0-9]{3})$`)

// KnownReason 은 r 이 고정 사유 표의 글인가다. 순수 함수다.
func KnownReason(r string) bool { return reasonSet[r] || dynReasonRE.MatchString(r) }

// retryReasons 는 다시 하면 될 수 있는 사유다: 전송 · 서버(인증 · 용량 · 닿지 않음 · 서버 오류)와 그 쓰기의 일시 사정(시간 · 사본 · 올리는
// 사이 바뀜). 나머지(허용 밖 · 파일 없음 · 거절 규칙 · 상한 · 이 OS)는 그 파일 · 이 기기의 성질이라 다시 해도 같다.
var retryReasons = map[string]bool{ReasonChanged: true, ReasonTimeout: true, ReasonNoCopy: true, ReasonCopyBudget: true, ReasonOldServer: true,
	ReasonUnreachable: true, ReasonAuth: true, ReasonAccountOnly: true, ReasonQuota: true, ReasonServerOff: true, ReasonBusy: true,
	ReasonRefused: true, ReasonRateLimited: true}

// Retryable 은 못 올린 사유 r 이 전송 · 서버 · 일시 쪽(다시 하면 될 수 있다)인가다. 순수 함수다. fd attach --backfill 이 이것으로 예상한 건너뜀과
// 전송 실패(비영 종료)를 가른다.
func Retryable(r string) bool { return retryReasons[r] || strings.HasPrefix(r, "서버 오류 ") }

func isRef(v string) bool { _, _, ok := board.AttachmentValue(v); return ok }

// isURL 은 값 **전체**가 유효한 http(s) URL 인가다(공백 · 제어 문자 없음, 호스트 있음).
func isURL(v string) bool {
	if strings.IndexFunc(v, func(r rune) bool { return unicode.IsSpace(r) || unicode.IsControl(r) }) >= 0 {
		return false
	}
	u, err := url.Parse(v)
	return err == nil && (u.Scheme == "http" || u.Scheme == "https") && u.Host != ""
}

// unquote 는 앞뒤가 짝 맞는 따옴표 하나를 벗긴다(board.Unquote - 보드의 갈래와 한 규칙).
func unquote(v string) string { return board.Unquote(v) }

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
