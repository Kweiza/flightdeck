//go:build !unix

package gitreader

import (
	"os"
	"os/exec"
)

// procGroup 은 유닉스가 아니면 그냥 cmd 다 - 취소는 직접 자식만 죽이고(exec 기본), 손자가 파이프를 쥐면 Wait 는 WaitDelay 상한에서
// 돌아온다. 윈도우에서 손자까지 거두려면 잡 개체가 필요하다(지금 서버 이미지는 리눅스다).
type procGroup struct{ cmd *exec.Cmd }

func ownGroup(cmd *exec.Cmd) *procGroup { return &procGroup{cmd: cmd} }

func (g *procGroup) run() error { return g.cmd.Run() }

// openNonBlocking 은 그냥 연다. 이 플랫폼의 파일 시스템 경로에는 열기에서 서는 FIFO 가 없고, 부르는 쪽이 일반 파일인지를 먼저 잰다.
func openNonBlocking(p string) (*os.File, error) { return os.Open(p) }
