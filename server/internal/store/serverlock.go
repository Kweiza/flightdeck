package store

import (
	"context"
	"errors"
	"fmt"
	"os"
	"time"
)

// serveLockKey 는 서버 잠금(HoldServerLock)의 Postgres advisory 키다("fd:serve"). 업무 쓰기 잠금(globalLockKey) · 이전 실행기
// 잠금(migrateLockKey)과 다른 키다 - 서버가 쥐고 있는 동안에도 같은 원장의 fd migrate · fd admin · 덤프는 그대로 돈다.
const serveLockKey int64 = 0x6664_3a73_6572_7665

// ServerLockWait 는 fd serve 가 서버 잠금을 기다리는 기본 상한이다(업무 쓰기 잠금 대기와 같은 lockTimeout).
const ServerLockWait = lockTimeout

// serveLockPoll 은 서버 잠금을 기다리는 동안 다시 잡아 보는 간격이다.
const serveLockPoll = 100 * time.Millisecond

// ErrServerLockHeld 는 같은 원장으로 다른 fd serve 가 떠 있어 서버 잠금을 기다리다 그만둔 것이다.
var ErrServerLockHeld = errors.New("같은 원장으로 다른 fd serve 가 떠 있다(서버 잠금을 쥐고 있다) - 한 원장에는 서버 하나만 띄운다: " +
	"그 서버를 내리거나 다른 원장(--db · FD_DB)으로 띄운다")

// ServerLock 은 한 원장에 fd serve 하나만 뜨게 하는 잠금이다. Release 가 놓는다(두 번 불러도 된다).
type ServerLock struct {
	release func()
}

// Release 는 잠금을 놓는다.
func (l *ServerLock) Release() {
	if l == nil || l.release == nil {
		return
	}
	l.release()
	l.release = nil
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
//   - SQLite: 원장 파일 옆 잠금 파일(<원장>.serve-lock)의 배타 파일 잠금(flock · LockFileEx)이다. SQLite 자신의 잠금(fcntl)과
//     다른 파일이라 서로 안 건드린다. 커널이 프로세스가 죽을 때 푼다. NFS · 다른 커널 너머(VM 의 바인드 마운트)에서는 안 걸릴
//     수 있다 - 그때는 오늘처럼 무잠금이다(outbox 잠금과 같은 축).
//
// ★ 기다리는 까닭은 자기 갱신이다. 감시기는 syscall.Exec 로 새 판에 넘어가고, 옛 판이 쥔 연결 · 파일은 exec 가 닫는다(모두
// CLOEXEC). 파일 잠금은 그때 곧장 풀리지만 Postgres 는 서버 쪽 백엔드가 끊긴 것을 알고 내려갈 때 푼다 - 새 판이 그보다
// 먼저 잡아 보면 한 번은 못 잡는다. wait 는 그 틈을 덮는 상한이고, 다른 서버가 정말 떠 있으면 그 뒤 거절한다.
// ★ 남은 틈: Postgres 연결이 서버가 도는 중에 끊기면(DB 재시작) 잠금이 사라진 채 서버는 계속 돈다. 그 사이 둘째 기동은 표지를
// 읽고 판정을 지난다 - accounts 표지면 빈 FD_AUTH 는 여전히 선다.
func (s *Store) HoldServerLock(ctx context.Context, wait time.Duration) (*ServerLock, error) {
	try, release, err := s.serverLockHandle(ctx)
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
			return &ServerLock{release: release}, nil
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

// serverLockHandle 은 엔진마다의 잠금 자리를 연다: try 는 기다리지 않고 한 번 잡아 보고(남이 쥐었으면 false, nil), release 는
// 잡았든 못 잡았든 그 자리를 닫는다(잡았으면 놓는다).
func (s *Store) serverLockHandle(ctx context.Context) (try func(context.Context) (bool, error), release func(), err error) {
	if s.db.eng == enginePG {
		m, err := s.pinSession(ctx)
		if err != nil {
			return nil, nil, fmt.Errorf("서버 잠금 연결을 얻지 못했다: %w", err)
		}
		try = func(ctx context.Context) (bool, error) {
			var got bool
			err := m.QueryRowContext(ctx, `SELECT pg_try_advisory_lock(?)`, serveLockKey).Scan(&got)
			return got, err
		}
		// ★ 놓기는 이전 실행기 세션과 같다(migrateSession.release): 그 연결의 잠금을 다 놓고, 놓기가 실패하면 연결을 버린다 -
		// 쥔 채로 풀에 돌려보내면 그 연결을 받는 다음 질의가 잠금을 이어 쥔다. 이 연결은 서버 잠금만 쥔다.
		return try, m.release, nil
	}
	f, err := os.OpenFile(s.path+".serve-lock", os.O_RDWR|os.O_CREATE, 0o600)
	if err != nil {
		return nil, nil, fmt.Errorf("서버 잠금 파일을 열지 못했다: %w", err)
	}
	try = func(context.Context) (bool, error) { return tryFileLock(f) }
	release = func() {
		unlockFile(f)
		_ = f.Close()
	}
	return try, release, nil
}
