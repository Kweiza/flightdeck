//go:build !linux && !darwin

package window

import "time"

// LaunchedAt 은 시작 시각을 못 읽는 플랫폼에서 오류를 낸다(LaunchedOf 와 같다).
func LaunchedAt(string) (time.Time, error) { return time.Time{}, ErrUnsupported }
