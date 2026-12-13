//go:build unix

package main

import (
	"os"
	"syscall"

	"golang.org/x/sys/unix"
)

// fd agent · 받는 곳 등록의 플랫폼 몫(유닉스): 소켓 객체의 (dev, ino), 파일 소유 uid, 심볼릭을 안 따라가는 열기, 연 폴더 기준의 열기 ·
// 이름 바꾸기 · 지우기.
// ★ 갈리는 것은 이것들과 agentSupported 뿐이다. 판정은 agent_files.go 한 벌이다.

// agentSupported 는 이 플랫폼에서 초인종(유닉스 소켓)을 울릴 수 있는가다.
const agentSupported = true

// agentOpenFlags 는 받는 곳 · 상태 파일을 열 때 더하는 깃발이다 - 심볼릭이면 열지 않고, FIFO 에 막히지 않는다.
const agentOpenFlags = syscall.O_NOFOLLOW | syscall.O_NONBLOCK

// nonblockOpenFlag 는 손으로 둔 설정 파일(human.json)을 열 때 더하는 깃발이다 - 그 자리가 FIFO 여도 열기에서 막히지 않는다(심볼릭은
// 따라간다 - 사람이 둔 설정은 링크로 관리하기도 한다).
const nonblockOpenFlag = syscall.O_NONBLOCK

// statOwner 는 파일 정보의 (dev, ino) 와 소유 uid 다. 못 읽으면 ok 가 거짓이다.
func statOwner(fi os.FileInfo) (id sockID, uid uint32, ok bool) {
	st, ok := fi.Sys().(*syscall.Stat_t)
	if !ok {
		return sockID{}, 0, false
	}
	return sockID{Dev: uint64(st.Dev), Ino: uint64(st.Ino)}, st.Uid, true
}

// myUID 는 이 프로세스의 uid 다.
func myUID() uint32 { return uint32(os.Getuid()) }

// ★ 연 폴더(privDir) 아래의 일은 그 폴더의 fd 를 기준으로 한다(openat · mkdirat · renameat · unlinkat). 연 뒤에 부모 경로가 다른 폴더로
// 바뀌어도 처음 잰 폴더 안에서만 열고 · 놓고 · 지운다. 마지막 마디는 늘 심볼릭을 안 따라간다(O_NOFOLLOW - rename · unlink 는 링크 자체를
// 다룬다). d 가 nil 이면 name 이 경로다(지금 폴더 기준).

// dirAt 은 d 의 fd(nil 이면 지금 폴더)로 fn 을 부른다. fd 는 fn 안에서만 산다(그동안 닫히지 않는다).
func dirAt(d *privDir, fn func(fd int) error) error {
	if d == nil {
		return fn(unix.AT_FDCWD)
	}
	rc, err := d.f.SyscallConn()
	if err != nil {
		return err
	}
	var ferr error
	if err := rc.Control(func(fd uintptr) { ferr = fn(int(fd)) }); err != nil {
		return err
	}
	return ferr
}

// openAt 은 d 아래 name 을 연다(flag 에 O_NOFOLLOW · O_CLOEXEC 를 더한다).
// ★ O_EXCL 없는 O_CREAT 는 커널에 맡기지 않고 「있으면 열기 → 없으면 O_EXCL 로 만들기 → 그사이 남이 만들었으면(EEXIST) 열기」로 푼다.
// macOS 의 openat(폴더 fd, O_CREAT) 는 같은 이름을 동시에 만들 때 진 쪽이 ENOENT 로 끝난다(경로 open 은 안 그렇다) - 처음 잠금 파일을
// 함께 만드는 훅들이 잠금을 못 열고 할 일을 건너뛰었다. 「만들기」를 O_EXCL 한 번으로 좁히면 만드는 쪽은 하나고 나머지는 EEXIST 를 받는다.
func openAt(d *privDir, name string, flag int, perm os.FileMode) (*os.File, error) {
	var nfd int
	err := dirAt(d, func(fd int) error {
		var err error
		if flag&unix.O_CREAT == 0 || flag&unix.O_EXCL != 0 {
			nfd, err = openatRetry(fd, name, flag, perm)
			return err
		}
		existing := flag &^ unix.O_CREAT
		if nfd, err = openatRetry(fd, name, existing, 0); err != unix.ENOENT {
			return err
		}
		if nfd, err = openatRetry(fd, name, flag|unix.O_EXCL, perm); err != unix.EEXIST {
			return err
		}
		nfd, err = openatRetry(fd, name, existing, 0)
		return err
	})
	if err != nil {
		return nil, &os.PathError{Op: "open", Path: d.join(name), Err: err}
	}
	return os.NewFile(uintptr(nfd), d.join(name)), nil
}

// openatRetry 는 openat 한 번이다(O_NOFOLLOW · O_CLOEXEC 를 더하고, EINTR 이면 다시 부른다).
func openatRetry(fd int, name string, flag int, perm os.FileMode) (int, error) {
	for {
		n, err := unix.Openat(fd, name, flag|unix.O_NOFOLLOW|unix.O_CLOEXEC, uint32(perm.Perm()))
		if err != unix.EINTR {
			return n, err
		}
	}
}

// openDirAt 은 d 아래 폴더 name 을 연다 - 심볼릭이거나 폴더가 아니면 열지 않는다.
func openDirAt(d *privDir, name string) (*os.File, error) {
	return openAt(d, name, unix.O_RDONLY|unix.O_DIRECTORY, 0)
}

// mkdirAt 은 d 아래 폴더 name 을 0700 으로 만든다.
func mkdirAt(d *privDir, name string) error {
	err := dirAt(d, func(fd int) error { return unix.Mkdirat(fd, name, 0o700) })
	if err != nil {
		return &os.PathError{Op: "mkdir", Path: d.join(name), Err: err}
	}
	return nil
}

// renameAt 은 d 안에서 from 을 to 로 바꾼다(한 폴더 안의 원자 교체).
func renameAt(d *privDir, from, to string) error {
	err := dirAt(d, func(fd int) error { return unix.Renameat(fd, from, fd, to) })
	if err != nil {
		return &os.LinkError{Op: "rename", Old: d.join(from), New: d.join(to), Err: err}
	}
	return nil
}

// removeAt 은 d 안의 파일 name 을 지운다.
func removeAt(d *privDir, name string) error {
	err := dirAt(d, func(fd int) error { return unix.Unlinkat(fd, name, 0) })
	if err != nil {
		return &os.PathError{Op: "remove", Path: d.join(name), Err: err}
	}
	return nil
}

// removeDirAt 은 d 안의 빈 폴더 name 을 걷는다(비었을 때만 - 안에 무엇이 있으면 서지 않는다).
func removeDirAt(d *privDir, name string) error {
	err := dirAt(d, func(fd int) error { return unix.Unlinkat(fd, name, unix.AT_REMOVEDIR) })
	if err != nil {
		return &os.PathError{Op: "rmdir", Path: d.join(name), Err: err}
	}
	return nil
}

// linkAt 은 d 안에서 from 을 to 로도 잇는다(한 폴더 안의 원자 만들기 - to 가 있으면 EEXIST, 덮지 않는다).
func linkAt(d *privDir, from, to string) error {
	err := dirAt(d, func(fd int) error { return unix.Linkat(fd, from, fd, to, 0) })
	if err != nil {
		return &os.LinkError{Op: "link", Old: d.join(from), New: d.join(to), Err: err}
	}
	return nil
}
