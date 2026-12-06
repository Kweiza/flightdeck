//go:build !fdlivetest

package service

// LiveTestSeams 는 운영 빌드에서 아무 끼움도 내지 않는다 - 실기동 끼움은 시험 빌드(-tags fdlivetest)에만 있다(livetest_seams.go).
func LiveTestSeams(func(string) (string, bool)) ([]Option, []PlannerOption) {
	return nil, nil
}
