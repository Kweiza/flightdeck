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

// openNonBlocking 은 읽기 전용으로 열되 열기가 막히지 않게 한다(FIFO 는 쓰는 쪽이 없으면 열기에서 선다). 일반 파일에는 영향이 없다.
func openNonBlocking(p string) (*os.File, error) {
	return os.OpenFile(p, os.O_RDONLY|syscall.O_NONBLOCK, 0)
}
