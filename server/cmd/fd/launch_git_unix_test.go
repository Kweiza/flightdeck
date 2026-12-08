//go:build unix

package main

import (
	"bytes"
	"context"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

// 띄운 자리를 재는 git 한 번의 실행 규율(환경 · 파이프 대기)을 가짜 git 으로 잰다(유닉스 셸 스크립트).

// launchFakeGitHold 는 가짜 git 의 손자가 출력 파이프를 쥐는 시간이다. 파이프 대기를 못 끊으면 재기가 이만큼 걸리므로, 시험은 그 절반을
// 문턱으로 잰다 - 기한(launchGitBudget) 자체를 문턱으로 쓰면 부하에서 git 이 늦게 뜬 것만으로 기한을 살짝 넘겨 진다.
const launchFakeGitHold = time.Minute

// launchFakeGit 은 PATH 앞에 둔 가짜 git 이다: 받은 환경을 envOut 에 적고 공통 디렉토리 common 과 prefix board/ 를 낸 뒤, hold 면 출력
// 파이프를 쥔 손자(sleep launchFakeGitHold)를 남기고 먼저 끝난다(그 pid 는 pidOut).
func launchFakeGit(t *testing.T, common string, hold bool) (envOut, pidOut string) {
	t.Helper()
	dir := t.TempDir()
	envOut, pidOut = filepath.Join(dir, "env"), filepath.Join(dir, "pid")
	script := "#!/bin/sh\nenv > '" + envOut + "'\nprintf '%s\\nboard/\\n' '" + common + "'\n"
	if hold {
		script += "sleep " + strconv.Itoa(int(launchFakeGitHold.Seconds())) + " &\necho $! > '" + pidOut + "'\n"
	}
	if err := os.WriteFile(filepath.Join(dir, "git"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Cleanup(func() {
		if raw, err := os.ReadFile(pidOut); err == nil {
			if pid, err := strconv.Atoi(strings.TrimSpace(string(raw))); err == nil && pid > 0 {
				_ = syscall.Kill(pid, syscall.SIGKILL)
			}
		}
	})
	return envOut, pidOut
}

func launchApp() *App {
	env := map[string]string{"CLAUDE_PROJECT_DIR": "/"}
	return &App{
		env:  func(k string) (string, bool) { v, ok := env[k]; return v, ok },
		log:  slog.New(slog.NewTextHandler(io.Discard, nil)),
		proj: ProjectCoord{Worktree: "/"},
	}
}

// 띄운 자리를 재는 git 은 훅 환경의 저장소 지정을 물려받지 않는다.
func TestLaunchRelGitDropsRepoEnvironment(t *testing.T) {
	common := t.TempDir()
	envOut, _ := launchFakeGit(t, common, false)
	scrubbed := []string{"GIT_DIR", "GIT_WORK_TREE", "GIT_COMMON_DIR", "GIT_INDEX_FILE", "GIT_OBJECT_DIRECTORY",
		"GIT_ALTERNATE_OBJECT_DIRECTORIES", "GIT_CEILING_DIRECTORIES"}
	for _, k := range scrubbed {
		t.Setenv(k, "/elsewhere")
	}
	// launchRel 과 같은 길(launchRelWithin - 환경 · 실행기 배선)을 타되 기한은 천장(agentWait)으로 준다 - 여기서 재는 것은 환경이고,
	// 운영 기한(launchGitBudget)이면 부하에서 셸 git 둘이 2초를 넘겨 관측 실패(nil)로 떨어져 환경을 못 잰다. 기한 갈래는
	// TestLaunchRelGitDoesNotWaitForAPipeHolder 가 운영 launchRel 로 잰다.
	rel := launchApp().launchRelWithin(context.Background(), agentWait)
	if rel == nil || *rel != "board" {
		t.Fatalf("가짜 git 으로 잰 띄운 자리 = %v, board 여야 한다", rel)
	}
	raw, err := os.ReadFile(envOut)
	if err != nil {
		t.Fatal(err)
	}
	seen := map[string]bool{}
	for _, line := range bytes.Split(raw, []byte("\n")) {
		name, _, _ := strings.Cut(string(line), "=")
		seen[name] = true
	}
	if !seen["PATH"] {
		t.Fatal("전제가 깨졌다 - 가짜 git 이 환경을 못 적었다")
	}
	for _, k := range scrubbed {
		if seen[k] {
			t.Errorf("git 이 훅 환경의 %s 를 물려받았다", k)
		}
	}
}

// git 이 끝난 뒤 손자가 출력 파이프를 쥐어도 WaitDelay 만큼만 기다리고 관측 실패(nil)로 돌아온다.
func TestLaunchRelGitDoesNotWaitForAPipeHolder(t *testing.T) {
	common := t.TempDir()
	launchFakeGit(t, common, true)
	start := time.Now()
	rel := launchApp().launchRel(context.Background())
	if took := time.Since(start); took > launchFakeGitHold/2 {
		t.Fatalf("파이프를 쥔 손자를 %v 기다렸다 - 기한(%v)과 WaitDelay(%v) 뒤에 돌아와야 한다", took, launchGitBudget, launchGitWaitDelay)
	}
	if rel != nil {
		t.Fatalf("파이프 대기를 끊은 결과 = %q, 관측 실패(nil)여야 한다", *rel)
	}
}
