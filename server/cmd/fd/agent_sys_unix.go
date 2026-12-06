//go:build unix

package main

import (
	"os"
	"syscall"
)

// fd agent · 받는 곳 등록의 플랫폼 몫(유닉스): 소켓 객체의 (dev, ino), 파일 소유 uid, 심볼릭을 안 따라가는 열기.
// ★ 갈리는 것은 이 셋과 agentSupported 뿐이다. 판정은 agent_files.go 한 벌이다.

// agentSupported 는 이 플랫폼에서 초인종(유닉스 소켓)을 울릴 수 있는가다.
const agentSupported = true

// agentOpenFlags 는 받는 곳 · 상태 파일을 열 때 더하는 깃발이다 - 심볼릭이면 열지 않고, FIFO 에 막히지 않는다.
const agentOpenFlags = syscall.O_NOFOLLOW | syscall.O_NONBLOCK

// statOwner 는 파일 정보의 (dev, ino) 와 소유 uid 다. 못 읽으면 ok 가 거짓이다.
func statOwner(fi os.FileInfo) (id sockID, uid uint32, ok bool) {
	st, ok := fi.Sys().(*syscall.Stat_t)
	if !ok {
		return sockID{}, 0, false
	}
	return sockID{Dev: uint64(st.Dev), Ino: uint64(st.Ino)}, st.Uid, true
}

// myUID 는 이 프로세스의 uid 다.
func myUID() uint32 { return uint32(os.Getuid()) }
