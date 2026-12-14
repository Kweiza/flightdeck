//go:build !linux && !darwin

package window

// HostOf 는 판별자를 못 읽는 플랫폼에서 오류를 낸다(빈 값이 아니다 - proc_other.go 와 같은 규율). 이 플랫폼은 창 파일 자체를 쓰지 않는다.
func HostOf() (Host, error) { return Host{}, ErrUnsupported }
