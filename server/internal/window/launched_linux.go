//go:build linux

package window

// LaunchedOf 는 그 프로세스의 시작 시각이다(StartedOf 와 같은 값 - 부팅 뒤 경과 틱). 대화 창 식별에만 쓴다(launched_darwin.go).
func LaunchedOf(pid int) (string, error) { return StartedOf(pid) }
