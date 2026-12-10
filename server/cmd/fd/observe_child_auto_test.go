//go:build linux || darwin

package main

import (
	"errors"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

func assertSetsid(t *testing.T, cmd *exec.Cmd) {
	t.Helper()
	if cmd.SysProcAttr == nil || !cmd.SysProcAttr.Setsid {
		t.Fatal("관측 자식은 새 세션(Setsid)이어야 한다")
	}
}

// 자식 실행 꼴: 새 세션 · 표준 입출력 없음(/dev/null) · 작업 디렉토리 /.
func TestObserveChildCmdShape(t *testing.T) {
	cmd := obsChildCmd("/bin/true", []string{"observe"})
	if cmd.Stdin != nil || cmd.Stdout != nil || cmd.Stderr != nil || cmd.Dir != "/" {
		t.Fatalf("자식 입출력 · 자리: %+v", cmd)
	}
	assertSetsid(t, cmd)
}

func alive(pid int) bool {
	err := syscall.Kill(pid, 0)
	return err == nil || errors.Is(err, syscall.EPERM)
}

// 자식 회수: 실제 바이너리의 훅이 띄운 자식은 새 세션(pgid = 자기 pid ≠ 시험)이고, 훅은 자식을 기다리지 않고 끝난다. 가짜 git(PATH 앞)이
// 채집에서 무한히 멈춰도 자식은 기한(채집 예산 · 프로세스 시작부터 15초 한 기한) 안에 끝나고 손자 git 도 남지 않는다.
func TestObserveChildIsReapedWithItsGit(t *testing.T) {
	if testing.Short() {
		t.Skip("15초 기한을 실제로 기다린다")
	}
	realGit, err := exec.LookPath("git")
	if err != nil {
		t.Skip("git 이 없다")
	}
	a := newObsFake(t)
	e := newObsEnv(t)
	e.server("a", a, tokA)
	repo, cd := obsGitRepo(t)
	e.bind(cd, repo, "a", a, "p1")

	bin := t.TempDir()
	mark := filepath.Join(bin, "hung")
	script := "#!/bin/sh\nfor a in \"$@\"; do case \"$a\" in worktree)\n  echo \"$$ $PPID\" >> " + mark + "\n  exec sleep 600;;\nesac; done\nexec " +
		realGit + " \"$@\"\n"
	if err := os.WriteFile(filepath.Join(bin, "git"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	env := []string{"FDT_RUN_AS_FD=1", "FD_OBSERVE=1", "HOME=" + e.env["HOME"], "FD_STATE_DIR=" + e.state, "FD_LOG=error", "FD_TIMEOUT=5s",
		"PATH=" + bin + string(os.PathListSeparator) + os.Getenv("PATH"), "CLAUDE_CODE_SESSION_ID=cc-obs-1"}
	hook := exec.Command(testBinary(t), "hook", "post-tool")
	hook.Env, hook.Dir = env, repo
	hook.Stdin = strings.NewReader(`{"session_id":"cc-obs-1","cwd":"` + repo + `","hook_event_name":"PostToolUse","tool_name":"Read","tool_input":{}}`)
	start := time.Now()
	if out, err := hook.CombinedOutput(); err != nil {
		t.Fatalf("훅 실패: %v %s", err, out)
	}
	if d := time.Since(start); d > 12*time.Second {
		t.Fatalf("훅이 자식을 기다렸다(%s)", d)
	}

	var gitPid, childPid int
	for deadline := time.Now().Add(20 * time.Second); time.Now().Before(deadline); time.Sleep(100 * time.Millisecond) {
		b, _ := os.ReadFile(mark)
		if f := strings.Fields(string(b)); len(f) >= 2 {
			gitPid, _ = strconv.Atoi(f[0])
			childPid, _ = strconv.Atoi(f[1])
			break
		}
	}
	if gitPid == 0 {
		t.Fatal("자식이 채집 git 에 닿지 않았다")
	}
	t.Cleanup(func() {
		for _, p := range []int{gitPid, childPid} {
			if alive(p) {
				syscall.Kill(p, syscall.SIGKILL)
			}
		}
	})
	pgid, err := syscall.Getpgid(childPid)
	if err != nil {
		t.Fatalf("자식 pgid: %v", err)
	}
	if pgid != childPid || pgid == syscall.Getpgrp() {
		t.Fatalf("자식이 새 세션의 리더가 아니다: pgid %d · 자식 %d · 시험 %d", pgid, childPid, syscall.Getpgrp())
	}
	for deadline := start.Add(obsChildDeadline + obsChildGrace + 8*time.Second); time.Now().Before(deadline); time.Sleep(200 * time.Millisecond) {
		if !alive(gitPid) && !alive(childPid) {
			return
		}
	}
	t.Fatalf("기한이 지나도 남았다: git %v · 자식 %v", alive(gitPid), alive(childPid))
}

// 자식의 한 기한: healthz 가 끝없이 멈춰도 자식은 주어진 기한(시험은 --deadline 2s) 안에 끝난다. 실제 바이너리로 돈다(기한을 넘기면
// 스스로 끝내는 갈래가 이 시험 프로세스를 끝내지 않게).
func TestObserveChildHonorsOneDeadline(t *testing.T) {
	a := newObsFake(t)
	stuck := make(chan struct{})
	defer close(stuck)
	a.set(func(f *obsFake) {
		f.hz = func(w http.ResponseWriter, r *http.Request) {
			select {
			case <-stuck:
			case <-r.Context().Done():
			}
		}
	})
	e := newObsEnv(t)
	e.server("a", a, tokA)
	repo, cd := obsGitRepo(t)
	e.bind(cd, repo, "a", a, "p1")
	cmd := exec.Command(testBinary(t), "observe", "--background", "--trigger", "hook:stop", "--common-dir", cd, "--deadline", "2s")
	cmd.Env = []string{"FDT_RUN_AS_FD=1", "FD_OBSERVE=1", "HOME=" + e.env["HOME"], "FD_STATE_DIR=" + e.state, "FD_LOG=error",
		"PATH=" + os.Getenv("PATH")}
	start := time.Now()
	_ = cmd.Run()
	if d := time.Since(start); d > 2*time.Second+obsChildGrace+2*time.Second {
		t.Fatalf("자식이 기한을 넘겨 %s 돌았다", d)
	}
	if a.count("/healthz") != 1 {
		t.Fatalf("healthz 에 닿지 않았다(%d) - 시험이 기한을 재지 못했다", a.count("/healthz"))
	}
}
