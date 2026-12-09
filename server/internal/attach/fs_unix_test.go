//go:build darwin || linux

package attach

import (
	"fmt"
	"testing"

	"golang.org/x/sys/unix"
)

// TestErrnoReasons 는 열기 · fstat 오류의 사유다: 권한만 「읽을 수 없음」(고칠 길), 자원 · 입출력 · 끼어듦은 「사본을 못 뜸」(다시 할 사유).
func TestErrnoReasons(t *testing.T) {
	for _, c := range []struct {
		err  error
		open string
		stat string
	}{
		{unix.EACCES, ReasonUnreadable, ReasonUnreadable},
		{unix.EPERM, ReasonUnreadable, ReasonUnreadable},
		{unix.EMFILE, ReasonNoCopy, ReasonNoCopy},
		{unix.ENFILE, ReasonNoCopy, ReasonNoCopy},
		{unix.EIO, ReasonNoCopy, ReasonNoCopy},
		{unix.EINTR, ReasonNoCopy, ReasonNoCopy},
		{unix.ENOENT, ReasonMissing, ReasonNoCopy},
		{unix.ELOOP, ReasonSymlink, ReasonNoCopy},
	} {
		w := fmt.Errorf("open x: %w", c.err)
		if got := openErrReason(w); got != c.open {
			t.Errorf("열기 %v: %q, 바란 것 %q", c.err, got, c.open)
		}
		if got := statErrReason(w); got != c.stat {
			t.Errorf("fstat %v: %q, 바란 것 %q", c.err, got, c.stat)
		}
	}
	if !Retryable(statErrReason(unix.EIO)) || Retryable(statErrReason(unix.EACCES)) {
		t.Fatal("일시 입출력 오류는 다시 하고, 권한은 고칠 길이다")
	}
}
