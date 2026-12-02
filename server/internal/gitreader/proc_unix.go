//go:build unix

package gitreader

import (
	"errors"
	"os"
	"os/exec"
	"sync"
	"syscall"
)

// procGroup 은 git 하나를 자기 프로세스 그룹으로 띄우고 그 그룹을 죽이는 자리다(ownGroup 이 만들고 run 이 띄운다).
//
// ★ 왜 그룹인가. exec.CommandContext 의 기본 취소는 직접 자식만 죽인다. git 이 띄운 손자(textconv · 원격 도우미 · 셸 별칭)가 파이프를
// 쥐고 있으면 Wait 는 WaitDelay 만큼 더 서고, 그 뒤에도 손자는 살아 남아 자리 · 파이프를 쥔다.
//
// ★ 언제 죽이나. 그룹 id 는 직접 자식(리더)의 pid 다. 리더를 거두기 **전**에는(살아 있거나 좀비) 그 pid 가 리더에 묶여 있어 그 번호의
// 그룹이 다른 것일 수 없다. 거둔 **뒤**에는 그룹이 비는 순간 번호가 다시 쓰일 수 있어 kill(-pgid) 가 무관한 그룹을 칠 수 있다. 그래서
// run 은 리더가 끝나기를 거두지 않고 기다린 뒤(waitExited - WNOWAIT) 그룹을 죽이고 그다음에 거둔다. 문맥 취소(Cancel)도 같은 kill 을
// 쓰고, 거두기를 시작한 뒤에는 아무것도 안 보낸다(reaping).
type procGroup struct {
	cmd     *exec.Cmd
	mu      sync.Mutex
	reaping bool // 참이면 리더를 거두는 중이거나 거뒀다 - 그 번호로 더 보내지 않는다
}

// groupKillHook 은 시험의 끼움 자리다: 그룹에 SIGKILL 을 보내기 직전에 리더 pid 로 불린다(운영은 nil). 보내는 순간 리더가 아직 안
// 거둬졌는지 재는 길이 이것뿐이다.
var groupKillHook func(pid int)

// ownGroup 은 cmd 를 자기 프로세스 그룹으로 띄우게 하고, 문맥이 끝나면(시간 상한 · 출력 넘침의 kill) 그 그룹 전체를 죽이게 한다.
func ownGroup(cmd *exec.Cmd) *procGroup {
	g := &procGroup{cmd: cmd}
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = g.kill
	return g
}

// kill 은 그룹에 SIGKILL 을 보낸다. 거두기를 시작했으면 안 보낸다(os.ErrProcessDone). 그룹이 이미 비었으면(ESRCH) 끝난 것으로 본다.
func (g *procGroup) kill() error {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.reaping {
		return os.ErrProcessDone
	}
	pid := g.cmd.Process.Pid
	if groupKillHook != nil {
		groupKillHook(pid)
	}
	err := syscall.Kill(-pid, syscall.SIGKILL)
	if errors.Is(err, syscall.ESRCH) {
		return os.ErrProcessDone
	}
	return err
}

// run 은 띄우고 → 리더가 끝나기를 거두지 않고 기다리고 → 그룹을 죽이고(남은 손자) → 거둔다(Wait). 직접 자식이 스스로 끝나고 손자만
// 파이프를 쥔 길도 이 kill 로 파이프가 닫혀 Wait 가 WaitDelay 를 기다리지 않는다.
//
// 거두지 않고 기다리기를 못 하는 유닉스(errNoWaitid - 리눅스 · 다윈 밖)는 옛 길이다: Wait 뒤 그룹에 한 번 보낸다. 그 kill 은 리더를
// 거둔 뒤라 그룹이 빈 틈에 번호가 다시 쓰이면 무관한 그룹을 칠 수 있다(지금 서버 이미지는 리눅스다).
func (g *procGroup) run() error {
	if err := g.cmd.Start(); err != nil {
		return err
	}
	pid := g.cmd.Process.Pid
	exited := waitExited(pid)
	if exited == nil {
		_ = g.kill()
		g.mu.Lock()
		g.reaping = true
		g.mu.Unlock()
	}
	err := g.cmd.Wait()
	if errors.Is(exited, errNoWaitid) {
		_ = syscall.Kill(-pid, syscall.SIGKILL)
	}
	return err
}

// errNoWaitid 는 이 플랫폼에서 리더를 거두지 않고 기다릴 수 없다는 뜻이다(waitExited).
var errNoWaitid = errors.New("거두지 않고 기다리기(waitid WNOWAIT)를 못 한다")

// openNonBlocking 은 읽기 전용으로 열되 열기가 막히지 않게 한다(FIFO 는 쓰는 쪽이 없으면 열기에서 선다). 일반 파일에는 영향이 없다.
func openNonBlocking(p string) (*os.File, error) {
	return os.OpenFile(p, os.O_RDONLY|syscall.O_NONBLOCK, 0)
}
