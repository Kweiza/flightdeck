package store

import (
	"errors"
	"os"

	"github.com/kweiza/flightdeck/internal/filelock"
)

// errServerLockUnsupported 는 파일 잠금 기구가 없는 플랫폼의 SQLite 서버 잠금이다 - 잡은 척하지 않는다.
var errServerLockUnsupported = errors.New("이 플랫폼에는 파일 잠금 기구가 없어 SQLite 원장의 서버 잠금(원장 하나에 서버 하나)을 걸지 " +
	"못한다 - 기동을 거절한다: 유닉스 · Windows 에서 띄우거나 Postgres 원장으로 띄운다")

// tryFileLock · unlockFile 은 SQLite 서버 잠금의 파일 잠금이다(internal/filelock 한 벌 - 아웃박스 잠금과 같다).
//
// ★ 잠금 기구가 없는 플랫폼(filelock.Supported 거짓)이면 오류다 - 잡은 것으로 치면 그 플랫폼에서는 원장 하나에 서버 둘이 뜨는데
// 기동은 잠갔다고 믿는다. 아웃박스 잠금(cmd/fd)은 그 플랫폼에서 무잠금으로 떨어지는 오늘 동작 그대로다 - 서버 잠금만 거절한다.
func tryFileLock(f *os.File) (bool, error) { return tryFileLockOn(filelock.Supported, f) }

// tryFileLockOn 은 tryFileLock 의 판정이다 - 플랫폼 갈래(supported)를 인자로 받아 시험이 어느 플랫폼에서나 두 갈래를 잰다.
func tryFileLockOn(supported bool, f *os.File) (bool, error) {
	if !supported {
		return false, errServerLockUnsupported
	}
	return filelock.TryLock(f)
}

func unlockFile(f *os.File) { filelock.Unlock(f) }
