package service

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"time"

	"github.com/kweiza/flightdeck/internal/auth"
	"github.com/kweiza/flightdeck/internal/store"
)

// TestProjectViewAuthorizesAfterTheLock 는 핀 · 보관의 관리자 판정 시각이 쓰기 잠금을 얻은 뒤의 시각인지 잰다: 관리자의 화면 세션이 잠금을
// 기다리는 사이에 끝나면 핀은 서지 않고 원장(프로젝트 표시 축 · 사건)은 그대로다. 잠금 전 시각으로 재면 끝난 세션이 핀을 찍는다.
func TestProjectViewAuthorizesAfterTheLock(t *testing.T) {
	f := newHumanFixture(t, true)
	t0 := time.Date(2026, 12, 4, 9, 0, 0, 0, time.UTC)
	var clock atomic.Int64
	clock.Store(t0.UnixNano())
	f.s.now = func() time.Time { return time.Unix(0, clock.Load()).UTC() }
	rawExec(t, f.st, `INSERT INTO web_session(id_hash, account_id, created_at, expires_at, last_seen_at)
		VALUES ('ws-o', 'owner', '2026-12-04T08:00:00.000000Z', '2026-12-04T09:01:00.000000Z', '2026-12-04T08:00:00.000000Z')`)
	owner := auth.WithPrincipal(context.Background(), auth.Principal{Kind: auth.KindWeb, AccountID: "owner", Role: auth.RoleAdmin,
		WebSession: "ws-o"})
	events := func() int { return countRows(t, f.st, `SELECT count(*) FROM event WHERE kind = 'web.project.view'`) }
	before := events()

	held, release := make(chan struct{}), make(chan struct{})
	holder := make(chan error, 1)
	go func() {
		holder <- f.st.Tx(context.Background(), func(*store.Tx) error { close(held); <-release; return nil })
	}()
	<-held
	done := make(chan error, 1)
	go func() {
		_, err := f.s.SetProjectView(owner, "p", ProjectPin)
		done <- err
	}()
	for deadline := time.Now().Add(3 * time.Second); ; {
		if countRows(t, f.st, `SELECT count(*) FROM pg_stat_activity
			WHERE datname = current_database() AND wait_event_type = 'Lock' AND wait_event = 'advisory'`) == 1 {
			break
		}
		if time.Now().After(deadline) {
			close(release)
			t.Fatal("핀이 쓰기 잠금을 기다리지 않는다")
		}
		time.Sleep(10 * time.Millisecond)
	}
	clock.Store(t0.Add(2 * time.Minute).UnixNano())
	close(release)
	if err := <-holder; err != nil {
		t.Fatal(err)
	}
	if err := <-done; !errors.Is(err, auth.ErrActorGone) {
		t.Fatalf("잠금을 기다리는 사이 끝난 세션의 핀 = %v, want auth.ErrActorGone", err)
	}
	p, err := f.st.GetProject(context.Background(), "p")
	if err != nil {
		t.Fatal(err)
	}
	if !p.PinnedAt.IsZero() || events() != before {
		t.Fatalf("거절인데 원장이 바뀌었다: 핀 %v, 사건 %d → %d", p.PinnedAt, before, events())
	}
	// 양성 대조: 세션이 살아 있으면(시계를 되돌림) 같은 핀이 선다.
	clock.Store(t0.UnixNano())
	if _, err := f.s.SetProjectView(owner, "p", ProjectPin); err != nil {
		t.Fatalf("살아 있는 관리자 세션의 핀 = %v", err)
	}
}
