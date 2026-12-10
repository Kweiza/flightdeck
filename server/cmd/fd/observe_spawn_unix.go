//go:build unix

package main

import (
	"os"
	"os/exec"
	"syscall"
)

// obsAutoSpawn 은 훅이 관측 자식을 분리 실행하는가다. 유닉스만 켠다 - 자식이 새 세션(Setsid)의 리더가 되어 훅 부모 · 하네스의 프로세스
// 그룹 신호를 안 받고, 손자 git 은 gitreader 가 자기 그룹으로 띄워 기한에 그룹째 거둔다.
const obsAutoSpawn = true

// obsChildCmd 는 관측 자식의 실행 꼴이다: 이 실행 파일, 새 세션, 표준 입출력 없음(/dev/null), 작업 디렉토리 /(저장소 디렉토리를 붙잡지
// 않는다). 환경은 물려받는다 - 자식이 끄기(FD_OBSERVE) · 덮어쓰기(FD_URL · FD_TOKEN)를 다시 잰다.
func obsChildCmd(exe string, args []string) *exec.Cmd {
	cmd := exec.Command(exe, args...)
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	cmd.Stdin, cmd.Stdout, cmd.Stderr = nil, nil, nil
	cmd.Dir = "/"
	return cmd
}

// spawnObserveChild 는 관측 자식을 띄우고 기다리지 않는다(Start 뒤 Release).
func spawnObserveChild(args []string) error {
	exe, err := os.Executable()
	if err != nil {
		return err
	}
	cmd := obsChildCmd(exe, args)
	if err := cmd.Start(); err != nil {
		return err
	}
	return cmd.Process.Release()
}
