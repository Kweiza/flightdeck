package ledger

import (
	"bufio"
	"errors"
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

const lockHolderEnv = "FD_LEDGER_LOCK_HOLDER_DIR"

// TestLockSpotHolderProcess 는 아래 시험이 띄우는 자식 프로세스다: 잠금을 잡고 알린 뒤 죽을 때까지 쥔다.
func TestLockSpotHolderProcess(t *testing.T) {
	dir := os.Getenv(lockHolderEnv)
	if dir == "" {
		t.Skip("자식 프로세스로만 돈다")
	}
	if _, err := LockSpot(dir); err != nil {
		os.Stdout.WriteString("fail " + err.Error() + "\n")
		os.Exit(1)
	}
	os.Stdout.WriteString("held\n")
	select {}
}

// 잠금을 쥔 프로세스가 죽으면(SIGKILL) 커널이 푼다 - 남은 잠금 파일이 다음 서버를 막지 않는다.
func TestLockSpotReleasedWhenHolderDies(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "spot")
	cmd := exec.Command(os.Args[0], "-test.run=^TestLockSpotHolderProcess$")
	cmd.Env = append(os.Environ(), lockHolderEnv+"="+dir)
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	killed := false
	defer func() {
		if !killed {
			_ = cmd.Process.Kill()
			_ = cmd.Wait()
		}
	}()
	line, err := bufio.NewReader(stdout).ReadString('\n')
	if err != nil || line != "held\n" {
		t.Fatalf("자식이 잠금을 못 잡았다: %q, %v", line, err)
	}
	if _, err := LockSpot(dir); !errors.Is(err, ErrSpotBusy) {
		t.Fatalf("살아 있는 자식이 쥔 잠금을 잡았다(%v)", err)
	}
	_ = cmd.Process.Kill()
	_ = cmd.Wait()
	killed = true
	if _, err := os.Stat(filepath.Join(dir, LockName)); err != nil {
		t.Fatalf("잠금 파일이 남아 있어야 이 시험이 낡은 잠금을 잰다: %v", err)
	}
	release, err := LockSpot(dir)
	if err != nil {
		t.Fatalf("죽은 프로세스의 잠금이 안 풀렸다: %v", err)
	}
	release()
}
