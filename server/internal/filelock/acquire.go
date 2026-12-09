package filelock

import (
	"os"
	"time"
)

// Acquire 는 이미 연 f 의 배타 잠금을 잡는다. budget 이 0 이면 한 번만 잰다. 아니면 poll 간격으로 다시 재며, budget 이 지난 것을
// 안 뒤의 재기를 끝으로 포기한다 - 재기는 budget/poll + 2 번을 넘지 않는다.
//
//   - (true, nil)   잡았다. 놓는 것은 Unlock 이다(파일을 여닫는 것은 부른 쪽 몫이다).
//   - (false, nil)  기한 안에 못 잡았다. 기구가 없는 플랫폼(Supported 거짓)도 이것이다 - 잰 척하지 않는다(설계 §13).
//   - (false, err)  잠금 기구 자체가 실패했다.
//
// 여는 방식(권한 · 링크 거절 · 폴더 기준 열기)과 대기 정책(기한 · 간격)은 부르는 쪽마다 다르다 - 그것은 여기 두지 않는다.
func Acquire(f *os.File, budget, poll time.Duration) (bool, error) {
	return AcquireWith(TryLock, f, budget, poll)
}

// AcquireWith 는 잠금 재기 한 번을 try 로 바꾼 Acquire 다 - 시험이 재기 횟수로 기다림의 기한을 잰다(걸린 시간의 위 문턱은 부하에서
// 늦음만으로 진다).
func AcquireWith(try func(*os.File) (bool, error), f *os.File, budget, poll time.Duration) (bool, error) {
	if !Supported {
		return false, nil
	}
	end := time.Now().Add(budget)
	for {
		ok, err := try(f)
		if err != nil || ok {
			return ok, err
		}
		if !time.Now().Before(end) {
			return false, nil
		}
		time.Sleep(poll)
	}
}
