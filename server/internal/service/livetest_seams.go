//go:build fdlivetest

package service

import (
	"os"
	"strings"
	"sync"
	"time"
)

// 시험 빌드(-tags fdlivetest)의 실기동 끼움이다. 운영 빌드에는 실리지 않는다(livetest_seams_off.go).
//   - FD_TEST_CLOCK_FILE: 서버 시계의 어긋남(Go 기간 글, 예: 15m)을 담은 파일 경로. 파일을 고치면 1초 안에 새 어긋남을 읽는다 - 서버를
//     다시 띄우지 않고 「15분 뒤」(안 읽힘 · 다음 회차)를 잰다. 파일이 없거나 못 읽으면 어긋남 0 이다.
//   - FD_TEST_PLAN_DROP: 비지 않으면 계정 계획 신호를 버린다 - 신호를 잃어도 주기 훑기가 거두는가를 잰다.
//   - FD_TEST_ATTACH_SWEEP: 첨부 쓸기의 첫 회 · 간격(Go 기간 글, 예: 2s) - 시계를 민 뒤 지우기를 곧바로 잰다.

// LiveTestSeams 는 환경 get 에서 실기동 끼움을 읽어 서비스 · 계획기 선택 설정으로 낸다.
func LiveTestSeams(get func(string) (string, bool)) ([]Option, []PlannerOption) {
	var svc []Option
	var plan []PlannerOption
	if path, _ := get("FD_TEST_CLOCK_FILE"); path != "" {
		c := &fileClock{path: path}
		svc = append(svc, WithClock(c.now))
	}
	if v, _ := get("FD_TEST_PLAN_DROP"); v != "" {
		plan = append(plan, withPlanSignalDrop(func() bool { return true }))
	}
	return svc, plan
}

// fileClock 은 파일이 적은 어긋남만큼 민 지금이다.
type fileClock struct {
	path string

	mu     sync.Mutex
	offset time.Duration
	read   time.Time
}

func (c *fileClock) now() time.Time {
	real := time.Now()
	c.mu.Lock()
	defer c.mu.Unlock()
	if real.Sub(c.read) >= time.Second {
		c.read, c.offset = real, 0
		if b, err := os.ReadFile(c.path); err == nil {
			if d, err := time.ParseDuration(strings.TrimSpace(string(b))); err == nil {
				c.offset = d
			}
		}
	}
	return real.Add(c.offset)
}

// LiveAttachSweep 은 FD_TEST_ATTACH_SWEEP 의 기간이다(없거나 못 읽으면 0 - 운영 간격).
func LiveAttachSweep(get func(string) (string, bool)) time.Duration {
	v, _ := get("FD_TEST_ATTACH_SWEEP")
	d, err := time.ParseDuration(strings.TrimSpace(v))
	if err != nil || d <= 0 {
		return 0
	}
	return d
}
