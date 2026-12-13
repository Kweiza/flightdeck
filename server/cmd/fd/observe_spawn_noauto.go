//go:build !(linux || darwin)

package main

import "errors"

// obsAutoPlatform 은 거짓이다 - 이 플랫폼에서는 취소가 손자 git 을 안전하게 거둔다고 보장하지 못한다(observe_spawn_auto.go). 자동 관측
// (훅 자식 · 요청 전 동기 관측)은 없고 사람이 부르는 fd observe 만 돈다.
const obsAutoPlatform = false

func spawnObserveChild([]string) error {
	return errors.New("이 플랫폼은 관측 자식을 분리 실행하지 않는다")
}

// spawnDetached 는 이 플랫폼에서 분리 자식을 띄우지 않는다(채팅 답 정산 자식도 - 원문 접수는 남고 정산은 하지 않는다).
func spawnDetached([]string, string) error {
	return errors.New("이 플랫폼은 분리 자식을 띄우지 않는다")
}

// processGone 은 이 플랫폼에서 늘 거짓이다(잠금은 turnLockStale 로만 걷는다).
func processGone(int) bool { return false }
