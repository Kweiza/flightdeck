//go:build darwin || linux

package attach

import (
	"errors"
	"os"

	"golang.org/x/sys/unix"
)

// osSupported 는 이 OS 에서 같은 핸들 판정(O_NOFOLLOW · fstat · 핸들 실경로)을 할 수 있는가다.
const osSupported = true

// fileInfo 는 핸들 fstat 에서 쓰는 사실이다.
type fileInfo struct {
	regular, dir bool
	nlink        uint64
	dev, ino     uint64
	size         int64
	mtimeNS      int64
	uid          uint32
	perm         uint32
}

// openFile 은 마지막 마디가 기호 링크면 열지 않고(ELOOP), FIFO 에서 멈추지 않게(O_NONBLOCK) 읽기로 연다.
func openFile(path string) (*os.File, error) {
	fd, err := unix.Open(path, unix.O_RDONLY|unix.O_NOFOLLOW|unix.O_NONBLOCK|unix.O_CLOEXEC, 0)
	if err != nil {
		return nil, &os.PathError{Op: "open", Path: path, Err: err}
	}
	return os.NewFile(uintptr(fd), path), nil
}

// openDir 은 디렉토리를 연다. nofollow 면 마지막 마디가 기호 링크일 때 거절한다.
func openDir(path string, nofollow bool) (*os.File, error) {
	flags := unix.O_RDONLY | unix.O_DIRECTORY | unix.O_CLOEXEC
	if nofollow {
		flags |= unix.O_NOFOLLOW
	}
	fd, err := unix.Open(path, flags, 0)
	if err != nil {
		return nil, &os.PathError{Op: "open", Path: path, Err: err}
	}
	return os.NewFile(uintptr(fd), path), nil
}

func statFile(f *os.File) (fileInfo, error) {
	var st unix.Stat_t
	if err := unix.Fstat(int(f.Fd()), &st); err != nil {
		return fileInfo{}, err
	}
	return infoOf(&st), nil
}

// lstatPath 는 경로의 (장치, inode) 다(기호 링크를 안 따른다) - 뿌리 신원 대조용.
func lstatPath(path string) (fileInfo, error) {
	var st unix.Stat_t
	if err := unix.Lstat(path, &st); err != nil {
		return fileInfo{}, err
	}
	return infoOf(&st), nil
}

func infoOf(st *unix.Stat_t) fileInfo {
	mode := uint32(st.Mode) & unix.S_IFMT
	return fileInfo{
		regular: mode == unix.S_IFREG, dir: mode == unix.S_IFDIR,
		nlink: uint64(st.Nlink), dev: uint64(st.Dev), ino: uint64(st.Ino), size: st.Size,
		mtimeNS: st.Mtim.Nano(), uid: st.Uid, perm: uint32(st.Mode) & 0o7777,
	}
}

// openErrReason 은 열기 오류를 고정 사유로 옮긴다.
func openErrReason(err error) string {
	switch {
	case errors.Is(err, unix.ELOOP):
		return ReasonSymlink
	case errors.Is(err, unix.ENOENT), errors.Is(err, unix.ENOTDIR):
		return ReasonMissing
	case errors.Is(err, unix.ENXIO), errors.Is(err, unix.ENODEV):
		return ReasonNotRegular
	}
	return statErrReason(err)
}

// statErrReason 은 연 뒤 읽기 · fstat 오류의 고정 사유다: 권한(EACCES · EPERM)만 「읽을 수 없음」(고칠 길)이고, 그 밖(EMFILE · ENFILE ·
// EIO · EINTR …)은 이 쓰기의 일시 사정이라 「사본을 못 뜸」(다시 할 사유)이다.
func statErrReason(err error) string {
	if errors.Is(err, unix.EACCES) || errors.Is(err, unix.EPERM) {
		return ReasonUnreadable
	}
	return ReasonNoCopy
}

func euid() uint32 { return uint32(os.Geteuid()) }

// notExist 는 「없음」 오류(ENOENT · ENOTDIR)인가다 - 그 밖의 탐색 오류(권한 등)와 가른다.
func notExist(err error) bool { return errors.Is(err, unix.ENOENT) || errors.Is(err, unix.ENOTDIR) }
