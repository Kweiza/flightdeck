//go:build darwin || linux

package window

import (
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"runtime"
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
	case "leaf": // CLAUDE_PID 가 "leafself" 면 잎 자기 pid 로 바꾼다.
		env := os.Getenv("CLAUDE_PID")
		if env == "leafself" {
			env = strconv.Itoa(os.Getpid())
		}
		o := ObserveClaude(os.Getpid(), env, OSProcs(), 24)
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

	// (2) 하네스 = T(잎의 조부모): 사이의 A 가 T 와 같은 실행 파일이다 - 안쪽 하네스가 바깥 값을 물려받은 꼴이라 모름이다(실제 프로세스로
	// 잰 ClaudeNested).
	o, _ = runObserve(t, strconv.Itoa(os.Getpid()))
	if o.Why != ClaudeNested || o.PID != 0 || o.Argv != nil || o.Host != "" {
		t.Fatalf("사이에 같은 실행 파일이 낀 CLAUDE_PID → %+v, 모름이어야 한다", o)
	}

	// (3) CLAUDE_PID 가 잎(훅 역) 자신이면 조상이 아니다 - 자기 실행 경로가 실제로 읽혀도 패닉 없이 관측 실패다.
	o, _ = runObserve(t, "leafself")
	if o.Why != ClaudeNotAncestor || o.PID != 0 || o.Argv != nil || o.Host != "" {
		t.Fatalf("CLAUDE_PID = 자기 pid → %+v, 관측 실패여야 한다", o)
	}

	// (4) 사슬 밖의 산 프로세스(형제)는 하네스로 안 쓴다.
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

// 빈 argv[0] 으로 띄운 실제 프로세스: 리눅스는 /proc cmdline 이 빈 칸을 그대로 주고, darwin 은 procargs2 에서 빈 argv[0] 이 실행 경로
// 채움과 붙어 못 가르므로 오류다(밀린 argv 를 내지 않는다).
func TestArgvOfEmptyArgv0RealProcess(t *testing.T) {
	cmd := exec.Command(os.Args[0])
	cmd.Args = []string{"", "-test.run=^TestObserveHelper$"}
	cmd.Env = append(os.Environ(), observeRoleEnv+"=sleep")
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = cmd.Process.Kill(); _ = cmd.Wait() }()
	argv, err := ArgvOf(cmd.Process.Pid)
	switch runtime.GOOS {
	case "linux":
		if err != nil || !reflect.DeepEqual(argv, cmd.Args) {
			t.Fatalf("리눅스 빈 argv[0] = %q (%v), %q 여야 한다", argv, err, cmd.Args)
		}
	default:
		if err == nil {
			t.Fatalf("darwin 빈 argv[0] = %q, 오류여야 한다(채움과 못 가른다)", argv)
		}
	}
	// 실행 경로는 argv 꼴과 따로 읽힌다(사이 프로세스 이름 비교가 argv 꼴 때문에 모름이 되지 않는다).
	if ex, err := ExecPathOf(cmd.Process.Pid); err != nil || filepath.Base(ex) != filepath.Base(os.Args[0]) {
		t.Fatalf("빈 argv[0] 프로세스의 실행 경로 = %q (%v)", ex, err)
	}
}
