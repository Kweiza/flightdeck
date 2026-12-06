//go:build darwin

package attach

import (
	"errors"
	"os"
	"runtime"
	"unsafe"

	"golang.org/x/sys/unix"
)

// realPath 는 핸들이 가리키는 실제 경로다(fcntl F_GETPATH) - 경로 문자열로 다시 풀지 않는다(그사이 링크가 바뀔 수 있다).
func realPath(f *os.File) (string, error) {
	buf := make([]byte, unix.PathMax)
	_, err := unix.FcntlInt(f.Fd(), unix.F_GETPATH, int(uintptr(unsafe.Pointer(&buf[0]))))
	runtime.KeepAlive(buf)
	if err != nil {
		return "", err
	}
	for i, b := range buf {
		if b == 0 {
			if i == 0 {
				return "", errors.New("빈 경로")
			}
			return string(buf[:i]), nil
		}
	}
	return "", errors.New("끝이 없는 경로")
}
