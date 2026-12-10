//go:build !unix

package observe

import "time"

// ProcessCPU 는 이 플랫폼에서 못 잰다(자동 관측 자체가 linux · darwin 만이다).
func ProcessCPU() (user, sys time.Duration, ok bool) { return 0, 0, false }
