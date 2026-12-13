//go:build darwin

package window

import (
	"fmt"

	"golang.org/x/sys/unix"
)

// LaunchedOf 는 그 프로세스의 시작 시각이다(kern.proc.pid 의 p_starttime, 「초.마이크로초」 글). 쓰는 쪽과 읽는 쪽이 같은 헬퍼라 일관성만
// 있으면 된다(StartedOf 와 같은 규율). 대화 창 식별(채팅 답 제시 기록을 응답을 보여 준 창에 묶는다)에만 쓴다 - 창 비콘의 시작 시각
// (StartedOf)은 이 플랫폼에서 아직 안 켠다(proc_other.go 머리말).
func LaunchedOf(pid int) (string, error) {
	if pid <= 0 {
		return "", fmt.Errorf("pid %d 는 프로세스가 아니다", pid)
	}
	kp, err := unix.SysctlKinfoProc("kern.proc.pid", pid)
	if err != nil {
		return "", fmt.Errorf("pid %d 의 kinfo_proc 를 못 읽었다: %w", pid, err)
	}
	if int(kp.Proc.P_pid) != pid {
		return "", fmt.Errorf("pid %d 를 물었는데 %d 의 kinfo_proc 가 왔다", pid, kp.Proc.P_pid)
	}
	st := kp.Proc.P_starttime
	if st.Sec <= 0 {
		return "", fmt.Errorf("pid %d 의 시작 시각이 비었다", pid)
	}
	return fmt.Sprintf("%d.%06d", st.Sec, st.Usec), nil
}
