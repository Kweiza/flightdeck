//go:build !darwin && !linux

package attach

import (
	"errors"
	"os"
)

// osSupported 는 거짓이다 - 이 OS 에서는 같은 핸들 판정을 못 하므로 올리지 않는다(줄은 「이 OS 에서는 못 올림」으로 바뀌고 경로는 안 나간다).
const osSupported = false

var errUnsupported = errors.New("이 OS 에서는 첨부를 올리지 않는다")

type fileInfo struct {
	regular, dir bool
	nlink        uint64
	dev, ino     uint64
	size         int64
	mtimeNS      int64
	uid          uint32
	perm         uint32
}

func openFile(string) (*os.File, error)      { return nil, errUnsupported }
func openDir(string, bool) (*os.File, error) { return nil, errUnsupported }
func statFile(*os.File) (fileInfo, error)    { return fileInfo{}, errUnsupported }
func lstatPath(string) (fileInfo, error)     { return fileInfo{}, errUnsupported }
func realPath(*os.File) (string, error)      { return "", errUnsupported }
func openErrReason(error) string             { return ReasonOS }
func statErrReason(error) string             { return ReasonOS }
func euid() uint32                           { return 0 }
func notExist(err error) bool                { return errors.Is(err, os.ErrNotExist) }
