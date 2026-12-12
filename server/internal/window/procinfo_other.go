//go:build !linux && !darwin

package window

// 계보 · 실행 경로 · argv 를 못 읽는 플랫폼이다(windows 등). 오류를 낸다 - 빈 값이 아니다(proc_other.go 머리말과 같은 규율).
// 사람 손 판정은 이 오류를 「모름」으로 읽는다(ObserveClaude).

func PPidOf(pid int) (int, error) { return 0, ErrUnsupported }

func ExecPathOf(pid int) (string, error) { return "", ErrUnsupported }

func ArgvOf(pid int) ([]string, error) { return nil, ErrUnsupported }
