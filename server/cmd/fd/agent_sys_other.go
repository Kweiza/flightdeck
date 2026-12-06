//go:build !unix

package main

import "os"

// agentSupported 는 이 플랫폼에서 초인종(유닉스 소켓)을 울릴 수 있는가다. 유닉스 밖은 소켓 객체를 못 재므로 fd agent · 받는 곳 등록을
// 하지 않는다(fd agent run 은 그 사유로 끝난다).
const agentSupported = false

const agentOpenFlags = 0

func statOwner(os.FileInfo) (sockID, uint32, bool) { return sockID{}, 0, false }

func myUID() uint32 { return 0 }
