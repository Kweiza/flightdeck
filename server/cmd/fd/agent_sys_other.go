//go:build !unix

package main

import (
	"errors"
	"os"
)

// agentSupported 는 이 플랫폼에서 초인종(유닉스 소켓)을 울릴 수 있는가다. 유닉스 밖은 소켓 객체를 못 재므로 fd agent · 받는 곳 등록을
// 하지 않는다(fd agent run 은 그 사유로 끝난다).
const agentSupported = false

const agentOpenFlags = 0

const nonblockOpenFlag = 0

func statOwner(os.FileInfo) (sockID, uint32, bool) { return sockID{}, 0, false }

func myUID() uint32 { return 0 }

// 연 폴더(privDir) 아래의 일은 유닉스 밖에서는 경로로 한다(지금 동작 그대로 - 이 플랫폼은 agent 를 띄우지 않는다).

func openAt(d *privDir, name string, flag int, perm os.FileMode) (*os.File, error) {
	return os.OpenFile(d.join(name), flag, perm)
}

var errSymlinkDir = errors.New("심볼릭이다 - 따라가지 않는다")

// openDirAt 은 d 아래 폴더 name 을 연다 - 심볼릭이면 열지 않는다(Lstat 로 잰다).
func openDirAt(d *privDir, name string) (*os.File, error) {
	fi, err := os.Lstat(d.join(name))
	if err != nil {
		return nil, err
	}
	if fi.Mode()&os.ModeSymlink != 0 {
		return nil, &os.PathError{Op: "open", Path: d.join(name), Err: errSymlinkDir}
	}
	return os.Open(d.join(name))
}

func mkdirAt(d *privDir, name string) error { return os.Mkdir(d.join(name), 0o700) }

func renameAt(d *privDir, from, to string) error { return os.Rename(d.join(from), d.join(to)) }

func removeAt(d *privDir, name string) error { return os.Remove(d.join(name)) }

func removeDirAt(d *privDir, name string) error { return os.Remove(d.join(name)) }

func linkAt(d *privDir, from, to string) error { return os.Link(d.join(from), d.join(to)) }
