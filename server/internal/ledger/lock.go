package ledger

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"

	"github.com/kweiza/flightdeck/internal/filelock"
)

// LockName 은 백업 자리의 쓰기 잠금 파일 이름이다. 점으로 시작하는 파일이라 빈 자리 판정(isEmptySpot)이 숨김 잡파일로 본다 -
// 잠금 파일만 있는 자리는 여전히 빈 자리이고, 표지 없는 자리를 이어받는 판정도 이 파일 때문에 달라지지 않는다. 저널(journal.git)에도
// 안 실린다 - 저널은 Encode 가 낸 이름만 쌓는다.
const LockName = ".fd-ledger.lock"

// ErrSpotBusy 는 다른 쓰기(다른 서버 · 같은 서버의 다른 회차)가 그 자리의 잠금을 쥐고 있다는 뜻이다. 기다리지 않는다 - 부르는
// 쪽이 그 회차를 건너뛰고 다음 회차에 다시 잰다.
var ErrSpotBusy = errors.New("백업 자리를 다른 쓰기가 쥐고 있다")

// LockSpot 은 dir 의 쓰기 잠금을 **기다리지 않고** 한 번 잰다. 잡으면 놓는 함수를 낸다 - 회차 전체(주인 판정 · 데이터 파일 ·
// 저널)를 그 사이에 둔다. 남이 쥐고 있으면 ErrSpotBusy 다.
//
// ★ 왜. 서버 잠금(store.HoldServerLock)은 확인 주기 사이에 새 서버가 잡을 수 있고, 앞 서버는 상실을 알아채기까지 회차를 계속
// 돈다. 그 사이 두 회차가 같은 자리의 JSONL 을 번갈아 덮거나 저널의 부모를 같이 읽고 커밋해 세대를 잃는다. 서버 잠금이 아니라
// **자리** 를 잠가야 그 창이 닫힌다 - 같은 자리를 쓰는 다른 원장의 백업 회차(ClaimDir 이 거절할 쪽)와 손으로 치는
// `fd export --judgments` 도 같은 잠금을 거친다.
//
// ★ flock(Windows 는 LockFileEx)이라 쥔 프로세스가 죽으면 커널이 푼다 - 낡은 잠금 파일이 다음 서버를 막지 않는다. 같은
// 프로세스 안에서도 따로 연 파일끼리는 서로 막는다(잠금이 열린 파일에 붙는다). NFS 처럼 잠금이 조용히 안 걸리는 자리는 잡았다고
// 나온다 - 그 자리는 이 잠금 전과 같다(filelock_unix.go). 커널이 다른 쪽끼리(Docker Desktop 의 호스트 프로세스와 bind mount 너머
// 컨테이너)도 서로 못 막는다.
//
// ★ 파일은 0644 로 만들고 **읽기 전용**으로 열어 잠근다(flock · LockFileEx 둘 다 읽기 핸들로 된다). 다른 UID 의 서버(주인 판정에서
// 거절될 쪽)가 먼저 만들어도 원래 서버가 열 수 있어야 한다 - 0600 이면 원래 서버가 매 회차 EACCES 로 선다. 유닉스는 링크를 안
// 따라간다 - 자리 안에 심은 링크로 남의 파일을 만들거나 잠그지 않는다.
//
// ★ 잠금 파일은 주인 판정(ClaimDir)보다 먼저 만든다. 판정 · 읽기를 잠금 안에 둬야 낡은 판이 새 판을 덮는 순서가 안 생긴다.
// 그래서 다른 원장의 자리로 거절될 자리에도 이 숨김 파일 하나는 남는다(빈 디렉토리 만들기와 같은 급이다).
func LockSpot(dir string) (release func(), err error) {
	if !filelock.Supported {
		// 잰 척하지 않는다(설계 §13) - 잠금 없이 쓰면 이 잠금이 막는 겹침이 그대로라 쓰지 않는다.
		return nil, errors.New("이 플랫폼에는 파일 잠금 기구가 없어 백업 자리를 잠그지 못한다")
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return nil, fmt.Errorf("원장 디렉토리 생성 실패(%q): %w", clip(dir, 200), err)
	}
	path := filepath.Join(dir, LockName)
	f, err := os.OpenFile(path, os.O_RDONLY|os.O_CREATE|lockNoFollow, 0o644)
	if err != nil {
		return nil, fmt.Errorf("백업 자리 잠금 파일을 못 열었다(%q): %w", clip(path, 200), err)
	}
	ok, err := filelock.Acquire(f, 0, 0)
	if err != nil {
		f.Close()
		return nil, fmt.Errorf("백업 자리 잠금 실패(%q): %w", clip(path, 200), err)
	}
	if !ok {
		f.Close()
		return nil, ErrSpotBusy
	}
	return func() {
		filelock.Unlock(f)
		f.Close()
	}, nil
}
