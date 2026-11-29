package store

import (
	"context"
	"errors"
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
		a = newStore(t)
		b, err := OpenWithLogger(a.path, quietLog())
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = b.Close() })
		return a, b, newStore(t)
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
