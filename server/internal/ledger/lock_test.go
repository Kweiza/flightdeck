package ledger

import (
	"bufio"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
)

// 잠금은 놓기 전까지 다른 쓰기를 막고(같은 프로세스 안에서 따로 연 파일도), 놓으면 다음 쓰기가 잡는다.
func TestLockSpotExcludesUntilReleased(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "spot")
	release, err := LockSpot(dir)
	if err != nil {
		t.Fatalf("빈 자리의 잠금을 못 잡았다: %v", err)
	}
	if _, err := LockSpot(dir); !errors.Is(err, ErrSpotBusy) {
		t.Fatalf("쥔 잠금을 또 잡았다(%v) - ErrSpotBusy 여야 한다", err)
	}
	release()
	again, err := LockSpot(dir)
	if err != nil {
		t.Fatalf("놓은 잠금을 다시 못 잡았다: %v", err)
	}
	again()
}

// 잠금 파일만 있는 자리는 빈 자리다 - 표지 없는 기본 자리도 이 원장 것으로 적는다(잠금 파일이 이어받기 판정을 안 바꾼다).
func TestLockFileKeepsSpotEmpty(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "spot")
	release, err := LockSpot(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer release()
	if err := ClaimDir(implicit(dir), testID, dumpWith()); err != nil {
		t.Fatalf("잠금 파일만 있는 자리를 빈 자리로 안 봤다: %v", err)
	}
}

// 남이 먼저 만든 잠금 파일(다른 UID 의 서버가 만든 0644 - 이 프로세스는 쓸 수 없다)도 읽기로 열어 잠근다.
func TestLockSpotOpensSomeoneElsesReadOnlyFile(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "spot")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, LockName)
	if err := os.WriteFile(path, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	// 쓰기 권한을 빼 「남의 파일」을 흉내 낸다 - 쓰기로 열면 여기서 EACCES 다.
	if err := os.Chmod(path, 0o444); err != nil {
		t.Fatal(err)
	}
	release, err := LockSpot(dir)
	if err != nil {
		t.Fatalf("읽기만 되는 잠금 파일을 못 잠갔다: %v", err)
	}
	defer release()
	if _, err := LockSpot(dir); !errors.Is(err, ErrSpotBusy) {
		t.Fatalf("읽기 핸들의 잠금이 다른 쓰기를 안 막았다(%v)", err)
	}
}

const lockHolderEnv = "FD_LEDGER_LOCK_HOLDER_DIR"

// TestLockSpotHolderProcess 는 아래 시험이 띄우는 자식 프로세스다: 잠금을 잡고 알린 뒤, 놓는 함수를 쥔 채 표준 입력이 닫힐
// 때까지(부모가 죽이거나 끝날 때까지) 막는다.
//
// ★ select{} 로 막지 않는다 - 다른 고루틴이 없으면 런타임이 교착으로 보고 곧바로 죽는다. 놓는 함수를 버리지도 않는다 - GC 가
// 파일을 먼저 닫아 잠금이 풀릴 수 있다.
func TestLockSpotHolderProcess(t *testing.T) {
	dir := os.Getenv(lockHolderEnv)
	if dir == "" {
		t.Skip("자식 프로세스로만 돈다")
	}
	release, err := LockSpot(dir)
	if err != nil {
		os.Stdout.WriteString("fail " + err.Error() + "\n")
		os.Exit(1)
	}
	os.Stdout.WriteString("held\n")
	_, _ = io.Copy(io.Discard, os.Stdin)
	release()
	os.Exit(0)
}

// 잠금을 쥔 프로세스가 죽으면(SIGKILL) 커널이 푼다 - 남은 잠금 파일이 다음 서버를 막지 않는다.
func TestLockSpotReleasedWhenHolderDies(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "spot")
	cmd := exec.Command(os.Args[0], "-test.run=^TestLockSpotHolderProcess$")
	cmd.Env = append(os.Environ(), lockHolderEnv+"="+dir)
	stdin, err := cmd.StdinPipe() // 부모가 쥔다 - 자식은 이것이 닫힐 때까지 잠금을 쥔다
	if err != nil {
		t.Fatal(err)
	}
	defer stdin.Close()
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	waited := false
	defer func() {
		if !waited {
			_ = cmd.Process.Kill()
			_ = cmd.Wait()
		}
	}()
	line, err := bufio.NewReader(stdout).ReadString('\n')
	if err != nil || line != "held\n" {
		t.Fatalf("자식이 잠금을 못 잡았다: %q, %v", line, err)
	}
	if release, err := LockSpot(dir); !errors.Is(err, ErrSpotBusy) {
		if release != nil {
			release()
		}
		t.Fatalf("살아 있는 자식이 쥔 잠금을 잡았다(%v)", err)
	}
	if err := cmd.Process.Kill(); err != nil {
		t.Fatal(err)
	}
	_ = cmd.Wait()
	waited = true
	if _, err := os.Stat(filepath.Join(dir, LockName)); err != nil {
		t.Fatalf("잠금 파일이 남아 있어야 이 시험이 낡은 잠금을 잰다: %v", err)
	}
	release, err := LockSpot(dir)
	if err != nil {
		t.Fatalf("죽은 프로세스의 잠금이 안 풀렸다: %v", err)
	}
	release()
}
