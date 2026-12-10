package observe

import (
	"time"

	"github.com/kweiza/flightdeck/internal/model"
)

// Stamp 는 한 순간의 두 시계다: 벽 시계(기기 시각 - observed_at 에 싣는다)와 단조 시계(프로세스 시작부터 - 잠자기 · 시계 맞춤에 안
// 흔들린다). 나이는 둘로 따로 재어 어긋나면 버린다.
type Stamp struct {
	Wall time.Time
	Mono time.Duration
}

// Clock 은 시계다(시험이 바꾼다).
type Clock interface{ Now() Stamp }

type realClock struct{ start time.Time }

// RealClock 은 실제 시계다. Wall 은 단조 읽기를 벗긴 벽 시각, Mono 는 이 시계를 만든 뒤 흐른 단조 시간이다.
func RealClock() Clock { return realClock{start: time.Now()} }

func (c realClock) Now() Stamp {
	now := time.Now()
	return Stamp{Wall: now.Round(0), Mono: now.Sub(c.start)}
}

// 나이 판정의 버림 사유.
const (
	DiscardClockBack = "clock_back" // 벽 시계가 채집 시작보다 앞이다
	DiscardTooOld    = "too_old"    // 5초를 넘었다
	DiscardClockJump = "clock_jump" // 벽 시계와 단조 시계가 1초 넘게 어긋난다(잠자기 · 시계 맞춤)
)

// clockSkewMax 는 두 시계 차이의 허용치다.
const clockSkewMax = time.Second

// JudgeSend 는 채집 시작 at 과 보내기 직전 now 로 age_ms 를 판정한다. 순수 함수다. 버리면 ok 가 거짓이고 why 가 사유다.
// 부르는 자리: 무거운 일(인코딩 · 검사 · seq 쓰기)을 다 끝낸 **뒤** - 판정과 전송 사이에는 바이트 붙이기 한 번뿐이다.
func JudgeSend(at, now Stamp) (ageMS int64, ok bool, why string) {
	wall := now.Wall.Sub(at.Wall)
	mono := now.Mono - at.Mono
	switch {
	case wall < 0:
		return 0, false, DiscardClockBack
	case wall > model.ObsAgeMSMax*time.Millisecond:
		return 0, false, DiscardTooOld
	case (wall - mono).Abs() > clockSkewMax:
		return 0, false, DiscardClockJump
	}
	return wall.Milliseconds(), true, ""
}
