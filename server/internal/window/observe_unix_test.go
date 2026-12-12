//go:build darwin || linux

package window

import (
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strconv"
	"testing"
	"time"
)

// 실제 프로세스로 하네스 관측을 잰다: 시험(T) → 가운데(A, 하네스 역) → 잎(B, 훅 역). B 가 ObserveClaude 를 부르고 JSON 으로 낸다.
// 가짜 표가 아니라 OS 씰(sysctl · /proc)이 사슬 검증 · 부모 실행 경로 · 구조화 argv 를 정확히 읽는지가 여기서만 드러난다.
const observeRoleEnv = "FD_TEST_OBSERVE_ROLE"

func TestObserveHelper(t *testing.T) {
	switch os.Getenv(observeRoleEnv) {
	case "middle": // A: 잎을 띄운다. CLAUDE_PID 가 "self" 면 자기 pid 로 바꿔 준다.
		cmd := exec.Command(os.Args[0], "-test.run=^TestObserveHelper$")
		cmd.Env = append(os.Environ(), observeRoleEnv+"=leaf")
		if os.Getenv("CLAUDE_PID") == "self" {
			cmd.Env = append(cmd.Env, "CLAUDE_PID="+strconv.Itoa(os.Getpid()))
		}
		cmd.Stdout, cmd.Stderr = os.Stdout, os.Stderr
		if err := cmd.Run(); err != nil {
			os.Exit(3)
		}
		os.Exit(0)
	case "leaf":
		o := ObserveClaude(os.Getpid(), os.Getenv("CLAUDE_PID"), OSProcs(), 24)
		_ = json.NewEncoder(os.Stdout).Encode(o)
		os.Exit(0)
	case "sleep":
		time.Sleep(30 * time.Second)
		os.Exit(0)
	}
	t.Skip("하위 프로세스 역할 전용")
}

// runObserve 는 T → A → B 를 띄우고 B 의 관측과 A 의 argv 를 낸다.
func runObserve(t *testing.T, claudePID string) (ClaudeObs, []string) {
	t.Helper()
	argvA := []string{os.Args[0], "-test.run=^TestObserveHelper$", "-test.count=1"}
	cmd := exec.Command(argvA[0], argvA[1:]...)
	cmd.Env = append(os.Environ(), observeRoleEnv+"=middle", "CLAUDE_PID="+claudePID)
	out, err := cmd.Output()
	if err != nil {
		t.Fatalf("하위 프로세스 실패: %v", err)
	}
	var o ClaudeObs
	if err := json.Unmarshal(out, &o); err != nil {
		t.Fatalf("관측 JSON %q: %v", out, err)
	}
	return o, argvA
}

func TestObserveClaudeRealProcessTree(t *testing.T) {
	selfExec, err := ExecPathOf(os.Getpid())
	if err != nil {
		t.Fatalf("ExecPathOf(self): %v", err)
	}
	if filepath.Base(selfExec) != filepath.Base(os.Args[0]) {
		t.Fatalf("ExecPathOf(self) = %q, 시험 바이너리 %q 와 basename 이 달라야 할 까닭이 없다", selfExec, os.Args[0])
	}
	selfArgv, err := ArgvOf(os.Getpid())
	if err != nil || !reflect.DeepEqual(selfArgv, os.Args) {
		t.Fatalf("ArgvOf(self) = %q (%v), os.Args = %q", selfArgv, err, os.Args)
	}

	// (1) 하네스 = A(잎의 부모): argv 는 A 를 띄운 그대로, 부모 실행 경로는 이 시험 바이너리.
	o, argvA := runObserve(t, "self")
	if o.Why != "" || o.PID == 0 || o.Host != selfExec || !reflect.DeepEqual(o.Argv, argvA) || len(o.Chain) != 2 {
		t.Fatalf("하네스 = 가운데 프로세스: %+v (argv 기대 %q, 부모 기대 %q)", o, argvA, selfExec)
	}

	// (2) 하네스 = T(잎의 조부모): 사슬 깊이 3, 부모는 이 시험을 띄운 프로세스.
	o, _ = runObserve(t, strconv.Itoa(os.Getpid()))
	if o.Why != "" || o.PID != os.Getpid() || !reflect.DeepEqual(o.Argv, os.Args) || len(o.Chain) != 3 {
		t.Fatalf("하네스 = 시험 프로세스: %+v", o)
	}
	if want, err := ExecPathOf(os.Getppid()); err != nil || o.Host != want {
		t.Fatalf("부모 실행 경로 = %q, 기대 %q (%v)", o.Host, want, err)
	}

	// (3) 사슬 밖의 산 프로세스(형제)는 하네스로 안 쓴다.
	sib := exec.Command(os.Args[0], "-test.run=^TestObserveHelper$")
	sib.Env = append(os.Environ(), observeRoleEnv+"=sleep")
	if err := sib.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = sib.Process.Kill(); _ = sib.Wait() }()
	o, _ = runObserve(t, strconv.Itoa(sib.Process.Pid))
	if o.Why != ClaudeNotAncestor || o.PID != 0 || o.Argv != nil || o.Host != "" {
		t.Fatalf("사슬 밖 CLAUDE_PID → %+v, 관측 실패여야 한다", o)
	}
}
