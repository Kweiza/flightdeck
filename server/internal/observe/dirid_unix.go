//go:build unix

package observe

import (
	"os"
	"strconv"
	"syscall"
)

// DirIdentity 는 디렉토리의 정체(장치 · inode)다. 같은 경로를 지우고 다시 클론하면 대개 달라진다(inode 를 곧바로 다시 쓰는 파일
// 체계도 있어 채집이 뿌리 커밋을 한 번 더 맞댄다). 못 재면 빈 글이다.
func DirIdentity(path string) string {
	fi, err := os.Stat(path)
	if err != nil {
		return ""
	}
	st, ok := fi.Sys().(*syscall.Stat_t)
	if !ok {
		return ""
	}
	return strconv.FormatUint(uint64(st.Dev), 10) + ":" + strconv.FormatUint(uint64(st.Ino), 10)
}
