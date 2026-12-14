//go:build darwin

package window

import "time"

// LaunchedAt 은 이 부팅의 시작 시각 글 started(LaunchedOf 의 값)의 벽시계 시각이다(이 플랫폼은 그 글이 곧 벽시계다).
func LaunchedAt(started string) (time.Time, error) { return secUsecAt(started) }
