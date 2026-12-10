package store

import (
	"context"
	"regexp"
	"sync"
	"testing"
	"time"
)

// 화면 탑재 꼬리는 원장 하나에 하나다: 처음 부른 것이 세우고, 다시 부르거나(다시 뜬 서버) 다른 연결이 함께 불러도(한 원장의 서버 둘)
// 같은 값 · 같은 선 시각을 읽는다. 다른 원장은 다른 꼬리다(짐작할 수 없는 무작위).
func TestBoardMountIsOnePerLedger(t *testing.T) {
	ctx := context.Background()
	_, s := ledgerAtVersion(t, SchemaVersion)
	t0 := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	first, err := s.BoardMount(ctx, func() time.Time { return t0 })
	if err != nil {
		t.Fatal(err)
	}
	if !regexp.MustCompile(`^[0-9a-f]{32}$`).MatchString(first.Key) || !first.Since.Equal(t0) {
		t.Fatalf("첫 꼬리 %+v - 32자 16진 · 선 시각 %v 여야 한다", first, t0)
	}
	again, err := s.BoardMount(ctx, func() time.Time { return t0.Add(time.Hour) })
	if err != nil || again != first {
		t.Fatalf("다시 부른 꼬리 %+v, %v - 처음 것(%+v) 그대로여야 한다", again, err, first)
	}

	// 갓 깐 원장에 두 연결이 함께 세워도 하나다.
	path, fresh := ledgerAtVersion(t, SchemaVersion)
	other := pgOpen(t, path)
	var wg sync.WaitGroup
	got := make([]BoardMountKey, 2)
	errs := make([]error, 2)
	for i, st := range []*Store{fresh, other} {
		wg.Add(1)
		go func() {
			defer wg.Done()
			got[i], errs[i] = st.BoardMount(ctx, time.Now)
		}()
	}
	wg.Wait()
	if errs[0] != nil || errs[1] != nil || got[0] != got[1] {
		t.Fatalf("함께 세운 꼬리 %+v / %+v (%v, %v) - 같아야 한다", got[0], got[1], errs[0], errs[1])
	}
	if got[0].Key == first.Key {
		t.Fatal("다른 원장이 같은 꼬리다")
	}
	if n := pgCount(t, fresh, `SELECT count(*) FROM server_secret`); n != 1 {
		t.Fatalf("server_secret 행 %d(기대 1)", n)
	}
}
