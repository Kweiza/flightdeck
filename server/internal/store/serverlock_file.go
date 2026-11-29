package store

import (
	"os"

	"github.com/kweiza/flightdeck/internal/filelock"
)

// tryFileLock · unlockFile 은 SQLite 서버 잠금의 파일 잠금이다(internal/filelock 한 벌 - 아웃박스 잠금과 같다). 잠금 기구가 없는
// 플랫폼이면 잠근 것으로 친다 - 그 플랫폼에서는 오늘처럼 무잠금이다(잰 척은 로그가 아니라 이 주석이 말한다).
func tryFileLock(f *os.File) (bool, error) {
	if !filelock.Supported {
		return true, nil
	}
	return filelock.TryLock(f)
}

func unlockFile(f *os.File) { filelock.Unlock(f) }
