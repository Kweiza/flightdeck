package store

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"time"
)

// serveLockKey 는 서버 잠금(HoldServerLock)의 Postgres advisory 키다("fd:serve"). 업무 쓰기 잠금(globalLockKey) · 이전 실행기
// 잠금(migrateLockKey)과 다른 키다 - 서버가 쥐고 있는 동안에도 같은 원장의 fd migrate · fd admin · 덤프는 그대로 돈다.
const serveLockKey int64 = 0x6664_3a73_6572_7665

// ServerLockWait 는 fd serve 가 서버 잠금을 기다리는 기본 상한이다(업무 쓰기 잠금 대기와 같은 lockTimeout).
const ServerLockWait = lockTimeout

// serveLockPoll 은 서버 잠금을 기다리는 동안 다시 잡아 보는 간격이다.
const serveLockPoll = 100 * time.Millisecond

// ServerLockCheck 는 서버가 도는 동안 쥔 잠금을 다시 재는 간격이다(ServerLock.watch). 잠금을 잃은 뒤 서버가 내려가기까지의
// 상한이기도 하다. 시험이 줄인다(이 패키지 · cmd/fd 의 기동 배선 시험).
var ServerLockCheck = 5 * time.Second

// ErrServerLockHeld 는 같은 원장으로 다른 fd serve 가 떠 있어 서버 잠금을 기다리다 그만둔 것이다.
var ErrServerLockHeld = errors.New("같은 원장으로 다른 fd serve 가 떠 있다(서버 잠금을 쥐고 있다) - 한 원장에는 서버 하나만 띄운다: " +
	"그 서버를 내리거나 다른 원장(--db · FD_DB)으로 띄운다")

// ServerLock 은 한 원장에 fd serve 하나만 뜨게 하는 잠금이다. Release 가 놓는다(두 번 불러도 된다). 쥔 동안 ServerLockCheck 마다
// 잠금을 다시 재고, 잃었으면(연결이 끊겼다 · 그 연결이 잠금을 안 쥔다) Lost 가 닫히고 Err 가 사유를 낸다 - 서버는 그때 내려간다.
type ServerLock struct {
	release func()
	once    sync.Once
	stop    chan struct{}
	done    chan struct{}
	lost    chan struct{}
	err     error // lost 를 닫기 전에 한 번 적는다(닫기가 읽기와의 순서를 맞춘다)
}

// Release 는 잠금을 놓는다. 다시 재기를 먼저 세운 뒤 놓는다 - 놓은 연결을 재기가 읽어 「잃었다」로 적지 않는다.
func (l *ServerLock) Release() {
	if l == nil || l.release == nil {
		return
	}
	l.once.Do(func() {
		close(l.stop)
		<-l.done
		l.release()
	})
}

// Lost 는 쥔 잠금을 잃었을 때 닫히는 통로다. 잃을 일이 없는 잠금(SQLite 파일 잠금)이면 닫히지 않는다.
func (l *ServerLock) Lost() <-chan struct{} { return l.lost }

// Err 는 잠금을 잃은 사유다. 아직 쥐고 있으면 nil 이다.
func (l *ServerLock) Err() error {
	select {
	case <-l.lost:
		return l.err
	default:
		return nil
	}
}

// watch 는 쥔 동안 every 마다 check 로 잠금을 다시 잰다. 실패하면 사유를 적고 Lost 를 닫고 끝난다. check 가 nil 이면(잃을 일이
// 없다) 곧장 끝난다.
func (l *ServerLock) watch(check func(context.Context) error, every time.Duration) {
	defer close(l.done)
	if check == nil {
		return
	}
	t := time.NewTicker(every)
	defer t.Stop()
	for {
		select {
		case <-l.stop:
			return
		case <-t.C:
			ctx, cancel := context.WithTimeout(context.Background(), every)
			err := check(ctx)
			cancel()
			if err != nil {
				l.err = err
				close(l.lost)
				return
			}
		}
	}
}

// HoldServerLock 은 이 원장의 서버 잠금을 잡는다. 다른 서버가 쥐고 있으면 wait 동안 다시 잡아 보고, 그래도 못 잡으면
// ErrServerLockHeld 다. 잡은 잠금은 Release 할 때까지(또는 이 프로세스가 끝날 때까지) 쥔다.
//
// ★ 왜 서버 잠금인가. 기동은 원장의 인증 단계 표지를 읽어 판정하고(auth.JudgeLedgerMode) 포트를 연 뒤 표지를 적는다. 읽기와
// 쓰기 사이에 같은 원장의 다른 기동이 끼면 둘 다 「표지 없음」을 읽고, 하나가 accounts 를 적은 뒤에도 다른 하나는 transition
// (공용 토큰 · 무인증 통과)으로 요청을 받는다. 판정 앞에서 잡아 서버가 끝날 때까지 쥐면 그 창이 없다 - 둘째 기동은 판정에
// 닿기 전에 선다.
//
//   - Postgres: 풀에서 떼어 낸 연결 하나(pin)가 세션 advisory 잠금(serveLockKey)을 쥔다. advisory 잠금은 DB 마다 따로라 같은
//     클러스터의 다른 원장(DB)과 안 부딪힌다. 연결이 끊기면 잠금도 사라진다(DB 재시작 - 남은 틈, 아래 ★). 풀 상한(8) 가운데
//     하나를 쥔다 - 커밋 뒤 이벤트 흘리기가 쓰는 둘째 연결까지 남는다.
//   - SQLite: 원장 실경로(심볼릭 링크를 푼 자리, serverLockPath) 옆 잠금 파일(<원장>.serve-lock)의 배타 파일 잠금(flock ·
//     LockFileEx)이다. SQLite 자신의 잠금(fcntl)과 다른 파일이라 서로 안 건드린다. 커널이 프로세스가 죽을 때 푼다. 파일 잠금 기구가
//     없는 플랫폼이면 잡은 척하지 않고 기동을 거절한다(tryFileLock). NFS · 다른 커널 너머(VM 의 바인드 마운트)에서는 안 걸릴 수
//     있다 - 그때는 오늘처럼 무잠금이다(outbox 잠금과 같은 축).
//
// ★ 기다리는 까닭은 자기 갱신이다. 감시기는 syscall.Exec 로 새 판에 넘어가고, 옛 판이 쥔 연결 · 파일은 exec 가 닫는다(모두
// CLOEXEC). 파일 잠금은 그때 곧장 풀리지만 Postgres 는 서버 쪽 백엔드가 끊긴 것을 알고 내려갈 때 푼다 - 새 판이 그보다
// 먼저 잡아 보면 한 번은 못 잡는다. wait 는 그 틈을 덮는 상한이고, 다른 서버가 정말 떠 있으면 그 뒤 거절한다.
// ★ 잠금은 쥔 뒤에도 잃을 수 있다: Postgres 연결이 서버가 도는 중에 끊기면(DB 재시작 · pg_terminate_backend) 잠금도 사라진다.
// 그대로 돌면 둘째 기동이 잠금을 잡고 표지 판정을 지나 서버 둘이 같은 원장으로 돈다. 그래서 쥔 동안 ServerLockCheck 마다 그 연결이
// 잠금을 아직 쥐는지 다시 재고, 못 재거나 안 쥐면 Lost 를 닫는다 - fd serve 는 그때 요청을 더 받지 않고 0 아닌 코드로 내려간다
// (serveUnderLock). 남는 틈은 잃은 때부터 다음 재기까지(최대 ServerLockCheck)다.
func (s *Store) HoldServerLock(ctx context.Context, wait time.Duration) (*ServerLock, error) {
	try, check, release, err := s.serverLockHandle(ctx)
	if err != nil {
		return nil, err
	}
	deadline := time.Now().Add(wait)
	for {
		got, err := try(ctx)
		if err != nil {
			release()
			return nil, fmt.Errorf("서버 잠금을 잡지 못했다: %w", err)
		}
		if got {
			l := &ServerLock{release: release, stop: make(chan struct{}), done: make(chan struct{}), lost: make(chan struct{})}
			go l.watch(check, ServerLockCheck)
			return l, nil
		}
		if !time.Now().Before(deadline) {
			release()
			return nil, ErrServerLockHeld
		}
		select {
		case <-ctx.Done():
			release()
			return nil, ctx.Err()
		case <-time.After(serveLockPoll):
		}
	}
}

// serverLockHandle 은 엔진마다의 잠금 자리를 연다: try 는 기다리지 않고 한 번 잡아 보고(남이 쥐었으면 false, nil), check 는 잡은
// 잠금을 아직 쥐는지 다시 잰다(잃을 일이 없으면 nil), release 는 잡았든 못 잡았든 그 자리를 닫는다(잡았으면 놓는다).
func (s *Store) serverLockHandle(ctx context.Context) (try func(context.Context) (bool, error), check func(context.Context) error, release func(), err error) {
	if s.db.eng == enginePG {
		m, err := s.pinSession(ctx)
		if err != nil {
			return nil, nil, nil, fmt.Errorf("서버 잠금 연결을 얻지 못했다: %w", err)
		}
		try = func(ctx context.Context) (bool, error) {
			var got bool
			err := m.QueryRowContext(ctx, `SELECT pg_try_advisory_lock(?)`, serveLockKey).Scan(&got)
			return got, err
		}
		check = m.checkServerLock
		// ★ 놓기는 이전 실행기 세션과 같다(migrateSession.release): 그 연결의 잠금을 다 놓고, 놓기가 실패하면 연결을 버린다 -
		// 쥔 채로 풀에 돌려보내면 그 연결을 받는 다음 질의가 잠금을 이어 쥔다. 이 연결은 서버 잠금만 쥔다.
		return try, check, m.release, nil
	}
	lockPath, err := serverLockPath(s.path)
	if err != nil {
		return nil, nil, nil, err
	}
	f, err := os.OpenFile(lockPath, os.O_RDWR|os.O_CREATE, 0o600)
	if err != nil {
		return nil, nil, nil, fmt.Errorf("서버 잠금 파일을 열지 못했다: %w", err)
	}
	try = func(context.Context) (bool, error) { return tryFileLock(f) }
	release = func() {
		unlockFile(f)
		_ = f.Close()
	}
	// 파일 잠금은 프로세스가 쥐는 동안 잃지 않는다(커널이 프로세스가 죽을 때 푼다) - 다시 잴 것이 없다.
	return try, nil, release, nil
}

// serverLockPath 는 SQLite 원장의 서버 잠금 파일 자리다: 원장 경로를 절대 경로로 · 심볼릭 링크를 다 푼 실경로 옆의
// <원장>.serve-lock.
//
// ★ 실경로에서 만든다. 원장 경로를 그대로 쓰면 같은 원장을 심볼릭 링크(또는 다른 상대 경로)로 연 둘째 서버가 다른 잠금 파일을 잡아,
// 원장 하나에 서버 둘이 뜬다. 원장은 이미 열렸으니(OpenWithLogger) 풀 수 없으면 기동을 거절한다.
func serverLockPath(path string) (string, error) {
	abs, err := filepath.Abs(path)
	if err != nil {
		return "", fmt.Errorf("서버 잠금 자리를 정하지 못했다(원장 경로를 절대 경로로 못 바꿨다): %w", err)
	}
	real, err := filepath.EvalSymlinks(abs)
	if err != nil {
		return "", fmt.Errorf("서버 잠금 자리를 정하지 못했다(원장 경로의 심볼릭 링크를 못 풀었다): %w", err)
	}
	return real + ".serve-lock", nil
}

// checkServerLock 은 이 세션의 연결이 서버 잠금을 아직 쥐는지 잰다(ServerLock.watch 의 Postgres 재기). 연결이 끊겼으면 질의가
// 실패하고, 살아 있어도 그 잠금을 안 쥐면 오류다.
func (m *migrateSession) checkServerLock(ctx context.Context) error {
	n, err := m.advisoryHeld(ctx, serveLockKey)
	if err != nil {
		return fmt.Errorf("서버 잠금을 다시 재지 못했다(연결이 끊겼으면 잠금도 사라졌다): %w", err)
	}
	if n != 1 {
		return errors.New("서버 잠금을 잃었다(잠금 연결이 그 잠금을 쥐고 있지 않다)")
	}
	return nil
}
