package gitreader

import (
	"unsafe"

	"golang.org/x/sys/unix"
)

// darwinPPID 는 다윈 <sys/wait.h> 의 P_PID 다(x/sys/unix 에 다윈 값이 없다).
const darwinPPID = 1

// waitExited 는 pid 가 끝날 때까지 기다리되 거두지 않는다(waitid P_PID · WEXITED|WNOWAIT) - 그 뒤에도 좀비가 pid · 그룹 id 를 쥔다.
// 시그널에 끊기면(EINTR) 다시 기다린다. x/sys/unix 에 다윈 Waitid 가 없어 시스템 호출을 바로 부른다.
func waitExited(pid int) error {
	var info [128]byte // siginfo_t(104 바이트)보다 넉넉히 - 커널이 채우고 우리는 안 읽는다
	for {
		_, _, e := unix.Syscall6(unix.SYS_WAITID, darwinPPID, uintptr(pid), uintptr(unsafe.Pointer(&info[0])),
			unix.WEXITED|unix.WNOWAIT, 0, 0)
		switch e {
		case 0:
			return nil
		case unix.EINTR:
			continue
		}
		return e
	}
}
