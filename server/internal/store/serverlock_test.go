package store

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/kweiza/flightdeck/internal/store/storetest"
)

// TestServerLockAdmitsOneServerPerLedger 는 원장 하나에 서버 잠금을 하나만 준다는 것이다(두 엔진): 같은 원장을 따로 연 둘이
// 동시에 잡으면 하나만 잡고 다른 하나는 ErrServerLockHeld 다. 쥔 쪽이 놓으면 기다리던 쪽이 그 상한 안에서 잡고(자기 갱신의 exec
// 틈), 다른 원장은 처음부터 안 부딪힌다.
func TestServerLockAdmitsOneServerPerLedger(t *testing.T) {
	ctx := context.Background()
	for _, engine := range []string{"sqlite", "postgres"} {
		t.Run(engine, func(t *testing.T) {
			a, b, other := openLockTrio(t, engine)

			var wg sync.WaitGroup
			locks := make([]*ServerLock, 2)
			errs := make([]error, 2)
			for i, s := range []*Store{a, b} {
				wg.Add(1)
				go func(i int, s *Store) {
					defer wg.Done()
					locks[i], errs[i] = s.HoldServerLock(ctx, 300*time.Millisecond)
				}(i, s)
			}
			wg.Wait()
			won := -1
			for i := range locks {
				switch {
				case errs[i] == nil && won == -1:
					won = i
				case errs[i] == nil:
					t.Fatalf("같은 원장의 둘이 다 서버 잠금을 잡았다")
				case !errors.Is(errs[i], ErrServerLockHeld):
					t.Fatalf("못 잡은 쪽의 오류 = %v (ErrServerLockHeld)", errs[i])
				}
			}
			if won == -1 {
				t.Fatalf("아무도 못 잡았다: %v · %v", errs[0], errs[1])
			}
			lost := []*Store{a, b}[1-won]

			// 다른 원장은 안 부딪힌다.
			ol, err := other.HoldServerLock(ctx, 0)
			if err != nil {
				t.Fatalf("다른 원장의 서버 잠금이 막혔다: %v", err)
			}
			ol.Release()

			// 서버 잠금은 이전 실행기 · 업무 쓰기 잠금과 다른 키다 - 서버가 떠 있는 동안에도 같은 원장의 fd migrate 가 돈다.
			ms, err := lost.openMigrateSession(ctx)
			if err != nil {
				t.Fatalf("서버 잠금을 쥔 동안 같은 원장의 이전 실행기 세션이 막혔다: %v", err)
			}
			ms.release()

			// 쥔 쪽이 놓으면 기다리던 쪽이 상한 안에서 잡는다.
			go func() {
				time.Sleep(200 * time.Millisecond)
				locks[won].Release()
			}()
			got, err := lost.HoldServerLock(ctx, 3*time.Second)
			if err != nil {
				t.Fatalf("쥔 쪽이 놓았는데 기다리던 쪽이 못 잡았다: %v", err)
			}
			// 그 사이 처음 쪽은 다시 못 잡는다 - 놓은 잠금이 풀(연결)에 남아 다음 질의가 이어 쥐지 않는다.
			if _, err := []*Store{a, b}[won].HoldServerLock(ctx, 0); !errors.Is(err, ErrServerLockHeld) {
				t.Fatalf("잠금이 넘어간 뒤 처음 쪽이 다시 잡았다(또는 다른 오류): %v", err)
			}
			got.Release()
			got.Release() // 두 번 놓아도 된다
			again, err := a.HoldServerLock(ctx, 0)
			if err != nil {
				t.Fatalf("다 놓은 뒤 잡지 못했다: %v", err)
			}
			again.Release()
		})
	}
}

// openLockTrio 는 엔진마다 같은 원장을 따로 연 Store 둘과 다른 원장 하나를 낸다(두 서버 프로세스의 흉내).
func openLockTrio(t *testing.T, engine string) (a, b, other *Store) {
	t.Helper()
	if engine == "sqlite" {
		a = newSQLiteStore(t)
		b, err := OpenWithLogger(a.path, quietLog())
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = b.Close() })
		return a, b, newSQLiteStore(t)
	}
	openTwice := func() (*Store, *Store) {
		dsn := storetest.New(t)
		var out [2]*Store
		for i := range out {
			s, err := openPG(ParseTarget(dsn), quietLog(), lockTimeout)
			if err != nil {
				t.Fatalf("openPG: %v", err)
			}
			t.Cleanup(func() { _ = s.Close() })
			out[i] = s
		}
		return out[0], out[1]
	}
	a, b = openTwice()
	other, _ = openTwice()
	return a, b, other
}

// TestServerLockIsLostWhenItsConnectionDies 는 쥔 서버 잠금을 잃는 갈래다(Postgres): 잠금 연결을 서버 쪽에서 끊으면
// (pg_terminate_backend - DB 재시작과 같은 꼴) 다시 재기가 그것을 보고 Lost 를 닫고 Err 가 사유를 낸다. 쥐고 있는 동안은 닫히지
// 않는다. 그 뒤 같은 원장의 다른 기동은 잠금을 잡는다 - 잃은 쪽이 내려가야 하는 까닭이다(cmd/fd serveUnderLock).
// SQLite 파일 잠금은 프로세스가 쥐는 동안 잃지 않는다 - Lost 가 닫히지 않는다.
//
// ★ 한때 잠금은 잡을 때 한 번만 쟀다 - 연결이 끊겨 잠금이 사라져도 서버는 그대로 돌고, 둘째 기동이 잠금 · 표지 판정을 지나 서버
// 둘이 한 원장으로 돌았다.
func TestServerLockIsLostWhenItsConnectionDies(t *testing.T) {
	prev := ServerLockCheck
	ServerLockCheck = 30 * time.Millisecond
	t.Cleanup(func() { ServerLockCheck = prev })
	ctx := context.Background()
	for _, engine := range []string{"sqlite", "postgres"} {
		t.Run(engine, func(t *testing.T) {
			a, b, _ := openLockTrio(t, engine)
			lock, err := a.HoldServerLock(ctx, 0)
			if err != nil {
				t.Fatal(err)
			}
			defer lock.Release()
			time.Sleep(10 * ServerLockCheck)
			if err := lock.Err(); err != nil {
				t.Fatalf("쥐고 있는데 잃었다고 한다: %v", err)
			}
			select {
			case <-lock.Lost():
				t.Fatal("쥐고 있는데 Lost 가 닫혔다")
			default:
			}
			if engine == "sqlite" {
				return
			}
			var pid int
			if err := b.db.raw.QueryRowContext(ctx, `SELECT pid FROM pg_catalog.pg_locks WHERE locktype = 'advisory' AND granted
				AND objsubid = 1 AND ((classid::bigint << 32) | objid::bigint) = $1`, serveLockKey).Scan(&pid); err != nil {
				t.Fatalf("서버 잠금을 쥔 연결을 못 찾았다: %v", err)
			}
			var ended bool
			if err := b.db.raw.QueryRowContext(ctx, `SELECT pg_terminate_backend($1)`, pid).Scan(&ended); err != nil || !ended {
				t.Fatalf("잠금 연결을 끊지 못했다: %v · %v", ended, err)
			}
			select {
			case <-lock.Lost():
			case <-time.After(5 * time.Second):
				t.Fatal("잠금 연결이 끊겼는데 Lost 가 닫히지 않았다 - 서버가 잠금 없이 계속 돈다")
			}
			if lock.Err() == nil {
				t.Fatal("Lost 가 닫혔는데 Err 가 사유를 안 낸다")
			}
			// 잃은 잠금은 정말 사라졌다 - 같은 원장의 다른 기동이 잡는다.
			other, err := b.HoldServerLock(ctx, 3*time.Second)
			if err != nil {
				t.Fatalf("잃은 잠금을 다른 기동이 못 잡았다: %v", err)
			}
			other.Release()
		})
	}
}

// TestServerLockFollowsSymlinks 는 SQLite 서버 잠금 파일이 원장 실경로에서 만들어진다는 것이다: 같은 원장을 심볼릭 링크로 연 둘째
// 서버도 같은 잠금에서 부딪힌다. 잠금 파일은 실경로 옆에 하나다.
//
// ★ 한때 잠금 파일은 연 경로 그대로 옆이었다 - 링크로 연 둘째 서버는 다른 잠금 파일을 잡아 한 원장에 서버 둘이 떴다.
func TestServerLockFollowsSymlinks(t *testing.T) {
	ctx := context.Background()
	a := newSQLiteStore(t)
	link := filepath.Join(t.TempDir(), "via-link.db")
	if err := os.Symlink(a.path, link); err != nil {
		t.Skipf("심볼릭 링크를 못 만든다: %v", err)
	}
	b, err := OpenWithLogger(link, quietLog())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = b.Close() })
	held, err := a.HoldServerLock(ctx, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer held.Release()
	if _, err := b.HoldServerLock(ctx, 0); !errors.Is(err, ErrServerLockHeld) {
		t.Fatalf("링크로 연 같은 원장이 서버 잠금을 잡았다(또는 다른 오류): %v", err)
	}
	if _, err := os.Stat(link + ".serve-lock"); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("링크 옆에 잠금 파일이 생겼다(실경로 옆이어야 한다): %v", err)
	}
}

// TestServerLockRefusesWithoutFileLocking 은 파일 잠금 기구가 없는 플랫폼의 SQLite 서버 잠금이 잡은 척하지 않고 오류라는
// 것이다(기동 거절). 기구가 있으면 잡는다.
func TestServerLockRefusesWithoutFileLocking(t *testing.T) {
	f, err := os.Create(filepath.Join(t.TempDir(), "fd.db.serve-lock"))
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	if got, err := tryFileLockOn(false, f); got || !errors.Is(err, errServerLockUnsupported) {
		t.Fatalf("잠금 기구가 없는 플랫폼 = (%v, %v) - (false, errServerLockUnsupported) 여야 한다", got, err)
	}
	if got, err := tryFileLockOn(true, f); !got || err != nil {
		t.Fatalf("잠금 기구가 있는 플랫폼 = (%v, %v) - 잡아야 한다", got, err)
	}
	unlockFile(f)
}

// TestServerLockCheckSeesALiveConnectionWithoutTheLock 은 Postgres 재기의 둘째 갈래다: 연결은 살아 있는데 그 연결이 서버 잠금을 안
// 쥐면 오류다(끊긴 연결은 TestServerLockIsLostWhenItsConnectionDies). 잡으면 지나고, 놓으면 다시 오류다.
func TestServerLockCheckSeesALiveConnectionWithoutTheLock(t *testing.T) {
	ctx := context.Background()
	a, _, _ := openLockTrio(t, "postgres")
	m, err := a.pinSession(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer m.release()
	if err := m.checkServerLock(ctx); err == nil || !strings.Contains(err.Error(), "잃었다") {
		t.Fatalf("잠금을 안 쥔 연결의 재기 = %v - 잃었다여야 한다", err)
	}
	if _, err := m.ExecContext(ctx, `SELECT pg_advisory_lock(?)`, serveLockKey); err != nil {
		t.Fatal(err)
	}
	if err := m.checkServerLock(ctx); err != nil {
		t.Fatalf("잠금을 쥔 연결의 재기 = %v", err)
	}
	if _, err := m.ExecContext(ctx, `SELECT pg_advisory_unlock(?)`, serveLockKey); err != nil {
		t.Fatal(err)
	}
	if err := m.checkServerLock(ctx); err == nil {
		t.Fatal("놓은 뒤의 재기가 지났다")
	}
}
