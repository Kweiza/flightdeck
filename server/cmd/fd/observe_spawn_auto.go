//go:build linux || darwin

package main

import (
	"errors"
	"os"
	"os/exec"
	"syscall"
)

// obsAutoPlatform 은 이 플랫폼에서 자동 관측(훅 자식 분리 실행 · 요청 전 동기 관측)을 하는가다. 리눅스 · 다윈만 켠다 - gitreader 가 손자
// git 을 자기 그룹으로 띄워 기한에 리더를 거두기 **전에** 그룹째 죽인다(proc_waitid). 다른 유닉스는 리더를 거둔 뒤 옛 그룹 번호로
// 신호를 보내(번호 재사용 위험), 윈도우는 직접 자식만 끝내 손자 git 을 남길 수 있다. 자식은 새 세션(Setsid)의 리더가 되어 훅 부모 ·
// 하네스의 프로세스 그룹 신호를 안 받는다.
const obsAutoPlatform = true

// obsChildCmd 는 관측 자식의 실행 꼴이다: 이 실행 파일, 새 세션, 표준 입출력 없음(/dev/null), 작업 디렉토리 /(저장소 디렉토리를 붙잡지
// 않는다). 환경은 물려받는다 - 자식이 끄기(FD_OBSERVE) · 덮어쓰기(FD_URL · FD_TOKEN)를 다시 잰다.
func obsChildCmd(exe string, args []string) *exec.Cmd { return detachedCmd(exe, args, "/") }

// detachedCmd 는 훅이 띄우는 분리 자식(관측 · 채팅 답 정산)의 실행 꼴 하나다: 새 세션(Setsid - 훅 부모 · 하네스의 프로세스 그룹 신호를 안
// 받는다, 부모가 SIGKILL 로 죽어도 산다), 표준 입출력 없음, 작업 디렉토리 dir.
func detachedCmd(exe string, args []string, dir string) *exec.Cmd {
	cmd := exec.Command(exe, args...)
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	cmd.Stdin, cmd.Stdout, cmd.Stderr = nil, nil, nil
	cmd.Dir = dir
	return cmd
}

// spawnObserveChild 는 관측 자식을 띄우고 기다리지 않는다(Start 뒤 Release).
func spawnObserveChild(args []string) error { return spawnDetached(args, "/") }

// spawnDetached 는 이 실행 파일을 분리 자식(detachedCmd)으로 띄우고 기다리지 않는다(Start 뒤 Release).
func spawnDetached(args []string, dir string) error {
	exe, err := os.Executable()
	if err != nil {
		return err
	}
	cmd := detachedCmd(exe, args, dir)
	if err := cmd.Start(); err != nil {
		return err
	}
	return cmd.Process.Release()
}

// processGone 은 pid 가 이 기기에 없나다(signal 0 의 ESRCH 만 - EPERM 은 남의 프로세스로 살아 있다). 정산 잠금이 죽은 정산자의 것인지 가른다.
func processGone(pid int) bool { return errors.Is(syscall.Kill(pid, 0), syscall.ESRCH) }
