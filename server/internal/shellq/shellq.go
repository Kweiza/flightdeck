// Package shellq 는 사람이 셸에 그대로 붙여 넣을 명령 글의 POSIX 따옴표다. 순수 함수 둘이다 - 복구 절차(store 의 덤프 · 되돌리기
// 안내), 워크트리 명령(service 의 pick), 서브 프로젝트 낡음의 칠 명령(judge.DriftFix.Command)이 같은 규칙을 쓴다. 따옴표 함수를
// 자리마다 두면 한 자리만 고쳤을 때 붙여 넣은 명령이 다른 인자를 받는다.
package shellq

import "strings"

// Quote 는 s 를 늘 작은따옴표로 감싼다(안의 작은따옴표는 '\” 로 닫았다 연다). 어떤 바이트든 글자 그대로 한 인자다 - 셸이 풀지
// 않는다(변수 · 글롭 · 공백 나눔 없음).
func Quote(s string) string {
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}

// Word 는 s 를 셸 인자 하나로 낸다: 안전 문자([A-Za-z0-9_./:-])만이고 `-` 로 시작하지 않는 비어 있지 않은 글이면 그대로, 아니면
// Quote 다. 사람이 읽는 명령에서 흔한 이름 · 경로를 따옴표 없이 보이되, 셸이 다르게 읽을 수 있는 글은 늘 감싼다.
//
// ★ `-` 로 시작하는 글을 감싸도 받는 프로그램의 옵션 파서는 그 인자를 여전히 옵션으로 읽는다 - 따옴표는 셸 몫만 막는다. 그런 인자가
// 옵션으로 읽히지 않는지는 부르는 쪽이 따로 잰다(judge.DriftFix 의 구체 명령 조건).
func Word(s string) string {
	if s == "" || s[0] == '-' {
		return Quote(s)
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		switch {
		case c >= 'a' && c <= 'z', c >= 'A' && c <= 'Z', c >= '0' && c <= '9':
		case c == '_' || c == '.' || c == '/' || c == '-' || c == ':':
		default:
			return Quote(s)
		}
	}
	return s
}
