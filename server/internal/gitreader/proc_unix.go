//go:build unix

package gitreader

import (
	"errors"
	"os"
	"os/exec"
	"syscall"
)

// ownGroup 은 git 을 자기 프로세스 그룹으로 띄우고, 문맥이 끝나면(시간 상한 · 출력 넘침의 kill) 그 그룹 전체를 죽이게 한다.
//
// ★ 왜 그룹인가. exec.CommandContext 의 기본 취소는 직접 자식만 죽인다. git 이 띄운 손자(textconv · 원격 도우미 · 셸 별칭)가 파이프를
// 쥐고 있으면 Wait 는 WaitDelay 만큼 더 서고, 그 뒤에도 손자는 살아 남아 자리 · 파이프를 쥔다. 그룹 id 는 자식 pid 이고 그룹에 누가
// 남아 있는 동안은 그 번호가 다시 쓰이지 않는다 - 그룹이 이미 비었으면 ESRCH 다(끝난 것으로 본다).
func ownGroup(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error {
		err := syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
		if errors.Is(err, syscall.ESRCH) {
			return os.ErrProcessDone
		}
		return err
	}
}

// reapGroup 은 Wait 가 돌아온 뒤 그 git 의 프로세스 그룹에 SIGKILL 을 한 번 보낸다(성공 · 실패 · WaitDelay 어느 쪽이든). ESRCH(그룹이
// 이미 비었다)는 무시한다.
//
// ★ 왜 Cancel 로 모자라나. 직접 자식이 먼저 끝나고 손자만 파이프를 쥐면 문맥은 안 끝났으니 Cancel 이 불리지 않는다 - Wait 는
// WaitDelay 뒤 파이프만 닫고 돌아오고 손자는 살아 남는다. 그룹 id 는 자식 pid 이고, 손자가 그룹에 남아 있는 동안은 그 번호가 다시
// 쓰이지 않는다. 그룹이 비었으면 그 번호의 그룹은 없어 ESRCH 다.
func reapGroup(cmd *exec.Cmd) {
	if cmd.Process == nil {
		return
	}
	_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
}

// openNonBlocking 은 읽기 전용으로 열되 열기가 막히지 않게 한다(FIFO 는 쓰는 쪽이 없으면 열기에서 선다). 일반 파일에는 영향이 없다.
func openNonBlocking(p string) (*os.File, error) {
	return os.OpenFile(p, os.O_RDONLY|syscall.O_NONBLOCK, 0)
}
