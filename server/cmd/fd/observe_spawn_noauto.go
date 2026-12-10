//go:build !(linux || darwin)

package main

import "errors"

// obsAutoPlatform 은 거짓이다 - 이 플랫폼에서는 취소가 손자 git 을 안전하게 거둔다고 보장하지 못한다(observe_spawn_auto.go). 자동 관측
// (훅 자식 · 요청 전 동기 관측)은 없고 사람이 부르는 fd observe 만 돈다.
const obsAutoPlatform = false

func spawnObserveChild([]string) error {
	return errors.New("이 플랫폼은 관측 자식을 분리 실행하지 않는다")
}
