//go:build unix

package ledger

import (
	"errors"
	"os"
	"path/filepath"
	"syscall"
	"testing"
)

// 새로 만드는 잠금 파일은 0644 다 - 다른 UID 의 원래 서버가 읽기로 열 수 있어야 한다.
func TestLockSpotCreatesWorldReadableFile(t *testing.T) {
	old := syscall.Umask(0o022)
	defer syscall.Umask(old)
	dir := filepath.Join(t.TempDir(), "spot")
	release, err := LockSpot(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer release()
	fi, err := os.Stat(filepath.Join(dir, LockName))
	if err != nil {
		t.Fatal(err)
	}
	if got := fi.Mode().Perm(); got != 0o644 {
		t.Errorf("잠금 파일 권한이 %o 다 - 644 여야 한다", got)
	}
}

// 잠금 이름 자리에 링크가 있으면 따라가지 않고 거절한다 - 링크 너머의 파일을 만들거나 잠그지 않는다.
func TestLockSpotRefusesSymlink(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "spot")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	target := filepath.Join(t.TempDir(), "elsewhere")
	if err := os.Symlink(target, filepath.Join(dir, LockName)); err != nil {
		t.Fatal(err)
	}
	if release, err := LockSpot(dir); err == nil || errors.Is(err, ErrSpotBusy) {
		if release != nil {
			release()
		}
		t.Fatalf("링크를 따라가 잠갔다(%v)", err)
	}
	if _, err := os.Lstat(target); !os.IsNotExist(err) {
		t.Errorf("링크 너머에 파일을 만들었다(%v)", err)
	}
}
