//go:build linux

package window

import (
	"os"
	"time"
)

// LaunchedAt 은 이 부팅의 시작 시각 글 started(LaunchedOf 의 값 - 부팅 뒤 틱)의 벽시계 시각이다: 지금 부팅 시각(/proc/stat btime) + 틱.
// btime 은 초 단위이고 시계를 옮기면 함께 밀린다 - 맞대는 쪽이 여유를 둔다.
func LaunchedAt(started string) (time.Time, error) {
	raw, err := os.ReadFile("/proc/stat")
	if err != nil {
		return time.Time{}, err
	}
	boot, err := bootTimeFrom(raw)
	if err != nil {
		return time.Time{}, err
	}
	return ticksAt(boot, started)
}
