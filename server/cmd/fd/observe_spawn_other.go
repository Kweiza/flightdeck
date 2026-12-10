//go:build !unix

package main

import "errors"

// obsAutoSpawn 은 거짓이다 - 이 플랫폼에서는 취소가 직접 자식만 끝내 손자 git 을 거둔다고 보장하지 못한다. 자동 관측(훅 자식)은 없고
// 사람이 부르는 fd observe 만 돈다.
const obsAutoSpawn = false

func spawnObserveChild([]string) error {
	return errors.New("이 플랫폼은 관측 자식을 분리 실행하지 않는다")
}
