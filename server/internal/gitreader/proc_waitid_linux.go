package gitreader

import "golang.org/x/sys/unix"

// waitExited 는 pid 가 끝날 때까지 기다리되 거두지 않는다(waitid P_PID · WEXITED|WNOWAIT) - 그 뒤에도 좀비가 pid · 그룹 id 를 쥔다.
// 시그널에 끊기면(EINTR) 다시 기다린다.
func waitExited(pid int) error {
	var info unix.Siginfo
	for {
		err := unix.Waitid(unix.P_PID, pid, &info, unix.WEXITED|unix.WNOWAIT, nil)
		if err != unix.EINTR {
			return err
		}
	}
}
