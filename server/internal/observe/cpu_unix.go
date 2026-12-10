//go:build unix

package observe

import (
	"syscall"
	"time"
)

// ProcessCPU 는 이 프로세스(자식 제외)의 누적 사용자 · 시스템 CPU 시간이다(getrusage RUSAGE_SELF).
func ProcessCPU() (user, sys time.Duration, ok bool) {
	var ru syscall.Rusage
	if err := syscall.Getrusage(syscall.RUSAGE_SELF, &ru); err != nil {
		return 0, 0, false
	}
	return time.Duration(ru.Utime.Nano()), time.Duration(ru.Stime.Nano()), true
}
