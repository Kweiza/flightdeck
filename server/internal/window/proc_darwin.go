//go:build darwin

package window

import (
	"fmt"

	"golang.org/x/sys/unix"
)

// PPidOf 는 sysctl kern.proc.pid 로 부모 pid 를 읽는다(ancestry_darwin_test.go 가 이 길을 처음 쟀다).
//
// ★ 없는 pid 는 x/sys 가 길이 불일치(EIO)로 낸다. 받은 구조의 pid 가 물은 pid 와 다르면 그것도 못 읽은 것이다 - 0 을 부모로 내면
// 걷기가 「꼭대기에 닿았다」로 오독한다.
func PPidOf(pid int) (int, error) {
	if pid <= 0 {
		return 0, fmt.Errorf("pid %d 는 프로세스가 아니다", pid)
	}
	kp, err := unix.SysctlKinfoProc("kern.proc.pid", pid)
	if err != nil {
		return 0, fmt.Errorf("pid %d 의 kinfo_proc 를 못 읽었다: %w", pid, err)
	}
	if int(kp.Proc.P_pid) != pid {
		return 0, fmt.Errorf("pid %d 를 물었는데 %d 의 kinfo_proc 가 왔다", pid, kp.Proc.P_pid)
	}
	return int(kp.Eproc.Ppid), nil
}

// ExecPathOf 는 그 프로세스를 띄운 실행 파일 경로다(kern.procargs2 의 첫 문자열 - 실행할 때 쓴 경로 그대로, 심볼릭 링크를 안 푼다).
// ps comm 은 쓰지 않는다 - 16자에서 잘린다.
// ★ argv 꼴(빈 argv[0] · argc 모자람)에 안 묶는다 - 실행 경로는 첫 NUL 까지면 선다(ProcArgs2Exec). 묶으면 argv 가 이상한 사이
// 프로세스 하나가 이름 비교를 모름으로 만든다.
func ExecPathOf(pid int) (string, error) {
	raw, err := procArgs2Raw(pid)
	if err != nil {
		return "", err
	}
	return ProcArgs2Exec(raw)
}

// ArgvOf 는 그 프로세스의 구조화된 argv 다(kern.procargs2 의 argv 배열). 공백으로 이은 ps args 는 낱말 경계를 잃는다.
func ArgvOf(pid int) ([]string, error) {
	raw, err := procArgs2Raw(pid)
	if err != nil {
		return nil, err
	}
	_, argv, err := ParseProcArgs2(raw)
	return argv, err
}

func procArgs2Raw(pid int) ([]byte, error) {
	if pid <= 0 {
		return nil, fmt.Errorf("pid %d 는 프로세스가 아니다", pid)
	}
	raw, err := unix.SysctlRaw("kern.procargs2", pid)
	if err != nil {
		return nil, fmt.Errorf("pid %d 의 procargs2 를 못 읽었다: %w", pid, err)
	}
	return raw, nil
}
