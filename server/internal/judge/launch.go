package judge

import (
	"fmt"
	"strings"
	"unicode"
	"unicode/utf8"
)

// 띄운 자리(session.launch_rel, 증분 026)의 순수 규칙이다. 값은 fd 훅이 세션을 열 때 싣는 로컬 관측이다: 그 Claude Code 세션을 띄운
// 폴더를 그 폴더의 저장소 뿌리 기준으로 적은 상대 경로("" 가 뿌리). 받는 세션 사다리가 서브 프로젝트 범위와 맞대는 열쇠라 경로
// 좌표다 - 정리해서 받지 않고, 받을 수 없으면 사유 코드를 낸다.

// 띄운 자리의 상한이다. 서브 프로젝트 범위 경로 하나와 같은 바이트 상한이다(SubprojectMaxPathBytes) - 같은 좌표계에서 맞대는 값이다.
const (
	LaunchRelMaxBytes      = SubprojectMaxPathBytes
	LaunchRelMaxComponents = 64
)

// 띄운 자리를 받지 않는 사유 코드다(LaunchRelError.Code). 로그는 이 코드와 바이트 수만 싣는다 - 원문은 이 기기의 경로라 싣지 않는다.
const (
	LaunchRelUTF8        = "utf8"           // 깨진 UTF-8
	LaunchRelReplacement = "replacement"    // U+FFFD - 풀기가 바꿔 넣은 글일 수 있어 경로 정체성으로 안 쓴다
	LaunchRelControl     = "control"        // 제어 문자(NUL · 개행 · 탭 포함) · 줄 · 문단 구분자
	LaunchRelBackslash   = "backslash"      // 역슬래시 - 좌표계가 `/` 다(Windows 구분자 · 이스케이프를 받지 않는다)
	LaunchRelAbsolute    = "absolute"       // `/` 로 시작한다
	LaunchRelTrailing    = "trailing_slash" // `/` 로 끝난다
	LaunchRelEmptyPart   = "empty_part"     // 빈 성분(`a//b`)
	LaunchRelDot         = "dot_part"       // `.` · `..` 성분
	LaunchRelTooLong     = "too_long"       // LaunchRelMaxBytes 를 넘는다
	LaunchRelTooDeep     = "too_deep"       // 성분이 LaunchRelMaxComponents 를 넘는다
)

// LaunchRelError 는 띄운 자리를 받지 않는 판정이다. Code 는 위 코드 하나, Bytes 는 원문의 바이트 수다.
type LaunchRelError struct {
	Code  string
	Bytes int
}

func (e *LaunchRelError) Error() string {
	return fmt.Sprintf("띄운 자리(launch_rel)를 받지 않는다: %s(%d 바이트)", e.Code, e.Bytes)
}

// CanonicalLaunchRel 은 띄운 자리 원문 raw 가 저장할 수 있는 꼴인가다. 받으면 raw 그대로를 낸다(바꾸지 않는다), 아니면 *LaunchRelError
// 다. "" 는 뿌리라 받는다. 순수 함수다.
//
// ★ 다듬지 않는다. 앞뒤 공백 · 빈 성분 · `./` 를 말없이 정리하면 관측한 자리와 저장한 자리가 갈린다(git 이 낸 prefix 를 그대로 쓴다
//   - 경로 산수 · 심볼릭 풀기 · Clean 금지). 디렉토리 이름에 올 수 있는 공백 · 글롭 문자는 받는다 - 판정에 글롭을 쓰지 않는다.
//
// ★ 정리 뒤 검사가 따로 없는 까닭: 값을 바꾸지 않으므로 정리한 값이 곧 원문이고, 성분 규칙(앞뒤 `/` · 빈 성분 · `.` · `..` 없음)을
// 지난 값은 path.Clean 이 바꿀 자리가 없다. 받은 값을 다시 넣으면 같은 값이다(재제출 왕복 - 시험이 잰다).
// ★ 제어 문자는 Go 의 Cc 에 줄 · 문단 구분자(U+2028 · U+2029)를 더한 것이다 - 증분 026 의 CHECK(`[:cntrl:]`)보다 넓게 막아
// 저장층 거절(23514)이 세션 열기를 세우지 않게 한다.
func CanonicalLaunchRel(raw string) (string, error) {
	refuse := func(code string) (string, error) { return "", &LaunchRelError{Code: code, Bytes: len(raw)} }
	switch {
	case !utf8.ValidString(raw):
		return refuse(LaunchRelUTF8)
	case len(raw) > LaunchRelMaxBytes:
		return refuse(LaunchRelTooLong)
	case strings.ContainsRune(raw, utf8.RuneError):
		return refuse(LaunchRelReplacement)
	case strings.IndexFunc(raw, launchControl) >= 0:
		return refuse(LaunchRelControl)
	case strings.ContainsRune(raw, '\\'):
		return refuse(LaunchRelBackslash)
	case raw == "":
		return raw, nil
	case strings.HasPrefix(raw, "/"):
		return refuse(LaunchRelAbsolute)
	case strings.HasSuffix(raw, "/"):
		return refuse(LaunchRelTrailing)
	}
	parts := strings.Split(raw, "/")
	if len(parts) > LaunchRelMaxComponents {
		return refuse(LaunchRelTooDeep)
	}
	for _, p := range parts {
		switch p {
		case "":
			return refuse(LaunchRelEmptyPart)
		case ".", "..":
			return refuse(LaunchRelDot)
		}
	}
	return raw, nil
}

// launchControl 은 띄운 자리에 못 오는 글자다: 제어 문자(Cc)와 줄 · 문단 구분자.
func launchControl(r rune) bool {
	return unicode.IsControl(r) || r == ' ' || r == ' '
}
