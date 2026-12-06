//go:build !fdlivetest

package service

import "time"

// LiveTestSeams 는 운영 빌드에서 아무 끼움도 내지 않는다 - 실기동 끼움은 시험 빌드(-tags fdlivetest)에만 있다(livetest_seams.go).
func LiveTestSeams(func(string) (string, bool)) ([]Option, []PlannerOption) {
	return nil, nil
}

// LiveAttachSweep 은 운영 빌드에서 늘 0 이다(첨부 쓸기는 운영 간격).
func LiveAttachSweep(func(string) (string, bool)) time.Duration { return 0 }
