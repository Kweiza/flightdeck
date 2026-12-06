package gitreader

import "os/exec"

// RunGroup 은 바깥 프로세스 하나를 자기 프로세스 그룹으로 끝까지 돌린다 - git 을 부르는 exec 와 같은 규율이다(ownGroup · run: 문맥이 끝나면
// 손자까지 그룹으로 죽이고, 직접 자식이 스스로 끝나도 거두기 전에 그룹을 한 번 죽인다). cmd 는 exec.CommandContext 로 만들고 WaitDelay 를
// 부르는 쪽이 정한다. git 밖에서 같은 규율이 필요한 자리(fd agent 의 새 판 검증)가 이것을 쓴다 - 그룹 다루기를 두 벌로 두지 않는다.
func RunGroup(cmd *exec.Cmd) error { return ownGroup(cmd).run() }
