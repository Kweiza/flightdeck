package main

import (
	"testing"

	"github.com/kweiza/flightdeck/internal/window"
)

// ★ 사다리의 주인은 하나다. cmd/fd 가 자기 판본을 갖게 두면
// client.go 의 newClient 주석이 "같은 판단이 두 자리에 살아 세 번 데였다"고 적어 둔 그 실수가 반복된다.
func TestBeaconDirDelegatesToTheOneOwner(t *testing.T) {
	env := envOf(map[string]string{"FD_STATE_DIR": "/pin"})
	gotPath, gotSrc := BeaconDir(env, "/home/u")
	wantPath, wantSrc := window.Dir(env, "/home/u")
	if gotPath != wantPath || gotSrc != wantSrc {
		t.Fatalf("BeaconDir = (%q,%q), window.Dir = (%q,%q) — 사다리가 두 벌이다",
			gotPath, gotSrc, wantPath, wantSrc)
	}
}
