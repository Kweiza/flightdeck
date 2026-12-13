//go:build !linux && !darwin

package window

// LaunchedOf 는 시작 시각을 못 읽는 플랫폼에서 오류를 낸다(빈 값이 아니다 - proc_other.go 머리말과 같은 규율). 대화 창을 못 가리면 채팅 답은
// 일반 지시어를 확정하지 않는다(안전 쪽).
func LaunchedOf(pid int) (string, error) { return "", ErrUnsupported }
