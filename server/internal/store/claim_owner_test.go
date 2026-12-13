package store

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/kweiza/flightdeck/internal/auth"
	"github.com/kweiza/flightdeck/internal/model"
)

// 선점 주인 판정(Tx.ClaimOwned)의 원장 시험이다: 같은 대화(한 계정의 한 기기 안의 같은 cc)가 워크트리마다 연 형제 카드는 같은 주인이고,
// cc 글만 같은 다른 계정 · 다른 기기 · 다른 대화 · 기기 토큰이 아닌 주체는 남이다. 지목 연산 셋(ClaimItem 의 재개 · ReleaseClaim ·
// FinishItemAs)이 같은 판정을 쓴다.

// ownerFixture 는 계정 둘(acc-a · acc-b)과 기기 셋(m-a · m-a2 는 acc-a, m-b 는 acc-b), 그리고 그 기기 토큰으로 연 카드들이다.
type ownerFixture struct {
	s                 *Store
	a1, a2, a3, a4    model.Session // a1 · a2: m-a 의 대화 cc-x 가 주 트리 · 워크트리에서 연 형제, a3: m-a 의 다른 대화, a4: m-a2 의 cc-x
	b1                model.Session // m-b(acc-b)의 같은 cc 글 cc-x
	devA, devA2, devB context.Context
}

func devOf(account, machine string) context.Context {
	return auth.WithPrincipal(context.Background(), auth.Principal{Kind: auth.KindDevice, AccountID: account, Role: auth.RoleAdmin,
		MachineID: machine, DeviceToken: "th-" + machine})
}

func newOwnerFixture(t *testing.T) ownerFixture {
	t.Helper()
	s := newStore(t)
	ctx := context.Background()
	if err := s.UpsertProject(ctx, model.Project{ID: "p", Path: "/repo/p", DefaultBranch: "main"}); err != nil {
		t.Fatal(err)
	}
	addAccount(t, s, "acc-a", auth.RoleAdmin)
	addAccount(t, s, "acc-b", auth.RoleAdmin)
	for m, acc := range map[string]string{"m-a": "acc-a", "m-a2": "acc-a", "m-b": "acc-b"} {
		pgExec(t, s, `INSERT INTO machine(id, hostname, first_seen, last_seen, account_id, name, token_hash) VALUES (?, ?, ?, ?, ?, ?, ?)`,
			m, m, fmtTime(authT0), fmtTime(authT0), acc, m, "th-"+m)
	}
	f := ownerFixture{s: s, devA: devOf("acc-a", "m-a"), devA2: devOf("acc-a", "m-a2"), devB: devOf("acc-b", "m-b")}
	open := func(c context.Context, machine, wt, cc string) model.Session {
		sess, _, err := s.OpenSessionAs(c, "p", machine, wt, cc, "", model.HarnessClaude, time.Time{})
		if err != nil {
			t.Fatal(err)
		}
		return sess
	}
	f.a1 = open(f.devA, "m-a", "/repo/p", "cc-x")
	f.a2 = open(f.devA, "m-a", "/repo/p/.flightdeck/worktrees/x", "cc-x")
	f.a3 = open(f.devA, "m-a", "/repo/p/.flightdeck/worktrees/y", "cc-y")
	f.a4 = open(f.devA2, "m-a2", "/repo/p", "cc-x")
	f.b1 = open(f.devB, "m-b", "/repo/p", "cc-x")
	for _, id := range []string{"x", "y"} {
		if err := s.AddItem(ctx, model.Item{Project: "p", ID: id, Title: id, Body: id, CreatedAt: time.Now()}); err != nil {
			t.Fatal(err)
		}
	}
	return f
}

// claimAs 는 주체 c 로 카드 session 이 항목을 집는다(요청이 밝힌 대화 cc - 비면 밝히지 않음).
func (f ownerFixture) claimAs(c context.Context, item, session, cc string) (model.Claim, error) {
	var out model.Claim
	err := f.s.Tx(c, func(t *Tx) error {
		var e error
		out, e = t.ClaimItemAs("p", item, session, cc, time.Now())
		return e
	})
	return out, err
}

func (f ownerFixture) holder(t *testing.T, item string) string {
	t.Helper()
	var holder string
	if err := f.s.Tx(context.Background(), func(x *Tx) error {
		c, err := x.LiveClaim("p", item)
		if errors.Is(err, ErrNotFound) {
			return nil
		}
		holder = c.SessionID
		return err
	}); err != nil {
		t.Fatal(err)
	}
	return holder
}

func TestSiblingCardOfTheSameConversationOwnsTheClaim(t *testing.T) {
	f := newOwnerFixture(t)
	held, err := f.claimAs(f.devA, "x", f.a1.ID, "")
	if err != nil {
		t.Fatal(err)
	}

	// 재개: 워크트리 카드가 같은 항목을 집으면 새 선점이 아니라 이어 쥐기다 - 선점 행은 집은 카드 그대로다(쓰기 0).
	again, err := f.claimAs(f.devA, "x", f.a2.ID, "cc-x")
	if err != nil || again.SessionID != f.a1.ID || !again.At.Equal(held.At) {
		t.Fatalf("형제 카드의 pick 이 재개가 아니다: %+v %v", again, err)
	}

	// 남: 같은 기기의 다른 대화 · 같은 계정의 다른 기기 · 다른 계정 · 기기 토큰이 아닌 주체(형제 갈래 없음)
	shared := auth.WithPrincipal(context.Background(), auth.Principal{Kind: auth.KindShared, Role: auth.RoleAdmin})
	for _, c := range []struct {
		name    string
		ctx     context.Context
		session string
	}{
		{"같은 기기의 다른 대화", f.devA, f.a3.ID},
		{"같은 계정의 다른 기기 · 같은 cc 글", f.devA2, f.a4.ID},
		{"다른 계정 · 다른 기기 · 같은 cc 글", f.devB, f.b1.ID},
		{"공용 토큰 주체의 형제 카드", shared, f.a2.ID},
		{"게이트를 안 지난 호출의 형제 카드", context.Background(), f.a2.ID},
	} {
		var held *ClaimHeldError
		if _, err := f.claimAs(c.ctx, "x", c.session, ""); !errors.As(err, &held) || held.Holder != f.a1.ID {
			t.Errorf("%s: pick 이 남의 선점 거절이 아니다: %v", c.name, err)
		}
		if err := f.s.Tx(c.ctx, func(t *Tx) error { return t.ReleaseClaim("p", "x", c.session) }); !errors.As(err, &held) {
			t.Errorf("%s: leave 가 남의 선점 거절이 아니다: %v", c.name, err)
		}
		if err := f.s.FinishItem(c.ctx, "p", "x", c.session, model.ItemDone, ""); !errors.As(err, &held) {
			t.Errorf("%s: finish 가 남의 선점 거절이 아니다: %v", c.name, err)
		}
		if h := f.holder(t, "x"); h != f.a1.ID {
			t.Fatalf("%s: 거절 뒤 선점이 바뀌었다: %q", c.name, h)
		}
	}

	// 같은 카드라도 /clear 전 대화의 늦은 요청(밝힌 cc 가 그 카드의 지금 cc 가 아님)은 남이다.
	var stale *ClaimHeldError
	if _, err := f.claimAs(f.devA, "x", f.a1.ID, "cc-old"); !errors.As(err, &stale) {
		t.Errorf("같은 카드 · 지난 대화의 pick 이 거절이 아니다: %v", err)
	}

	// 형제의 놓기 · 끝내기는 선다.
	if err := f.s.Tx(f.devA, func(t *Tx) error { return t.ReleaseClaim("p", "x", f.a2.ID) }); err != nil {
		t.Fatalf("형제 카드의 leave: %v", err)
	}
	if h := f.holder(t, "x"); h != "" {
		t.Fatalf("형제 카드가 놓았는데 선점이 남았다: %q", h)
	}
	if _, err := f.claimAs(f.devA, "x", f.a1.ID, ""); err != nil {
		t.Fatal(err)
	}
	if err := f.s.FinishItem(f.devA, "p", "x", f.a2.ID, model.ItemDone, ""); err != nil {
		t.Fatalf("형제 카드의 finish: %v", err)
	}
	if it, err := f.s.GetItem(context.Background(), "p", "x"); err != nil || it.State != model.ItemDone {
		t.Fatalf("형제 카드가 끝냈는데 항목이 %q 다: %v", it.State, err)
	}
}

// 형제 갈래는 쓰기 Tx 안에서 다시 잰 기기 주체에만 선다: 토큰이 철회된 기기 · 계정 없이 열린 카드는 형제가 아니다.
func TestSiblingBranchNeedsTheRemeasuredDeviceAndAccountOpenedCards(t *testing.T) {
	f := newOwnerFixture(t)
	if _, err := f.claimAs(f.devA, "x", f.a1.ID, ""); err != nil {
		t.Fatal(err)
	}
	pgExec(t, f.s, `UPDATE machine SET revoked_at = ? WHERE id = 'm-a'`, fmtTime(authT0))
	var held *ClaimHeldError
	if err := f.s.FinishItem(f.devA, "p", "x", f.a2.ID, model.ItemDone, ""); !errors.As(err, &held) {
		t.Fatalf("철회된 기기 토큰의 형제 finish 가 거절이 아니다: %v", err)
	}
	pgExec(t, f.s, `UPDATE machine SET revoked_at = NULL WHERE id = 'm-a'`)

	// 계정 없이 열린 카드(전환 단계 주체가 연 행)는 같은 기계 · 같은 cc 라도 형제가 아니다.
	bare, _, err := f.s.OpenSessionAs(context.Background(), "p", "m-a", "/repo/p/.flightdeck/worktrees/z", "cc-x", "", model.HarnessClaude, time.Time{})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.claimAs(context.Background(), "y", bare.ID, ""); err != nil {
		t.Fatal(err)
	}
	if err := f.s.FinishItem(f.devA, "p", "y", f.a2.ID, model.ItemDone, ""); !errors.As(err, &held) || held.Holder != bare.ID {
		t.Fatalf("계정 없이 열린 카드의 선점을 형제로 끝냈다: %v", err)
	}
	if err := f.s.FinishItem(f.devA, "p", "x", f.a2.ID, model.ItemDone, ""); err != nil {
		t.Fatalf("철회를 되돌린 뒤의 형제 finish: %v", err)
	}
}

// 배너 · 보드의 같은 대화 선점(ConversationClaims)은 지목 연산과 같은 판정이다: 카드 자신의 선점은 빼고, 다른 계정 · 기기의 같은 cc 글은 없다.
func TestConversationClaimsListsOnlySiblingsTheCallerOwns(t *testing.T) {
	f := newOwnerFixture(t)
	if _, err := f.claimAs(f.devA, "x", f.a1.ID, ""); err != nil {
		t.Fatal(err)
	}
	if _, err := f.claimAs(f.devB, "y", f.b1.ID, ""); err != nil {
		t.Fatal(err)
	}
	got, err := f.s.ConversationClaims(context.Background(), f.a2.ID, OwnerAuthOf(auth.Principal{Kind: auth.KindDevice, AccountID: "acc-a", MachineID: "m-a"}))
	if err != nil || len(got) != 1 || got[0].Item != "x" || got[0].Card != f.a1.ID || got[0].Label != "x" || got[0].Worktree != "p" {
		t.Fatalf("형제 카드의 선점 = %+v, %v", got, err)
	}
	if got, err := f.s.ConversationClaims(context.Background(), f.a1.ID, OwnerAuthOf(auth.Principal{Kind: auth.KindDevice, AccountID: "acc-a", MachineID: "m-a"})); err != nil || len(got) != 0 {
		t.Fatalf("카드 자신의 선점이 같은 대화 칸에 섞였다: %+v, %v", got, err)
	}
	if got, err := f.s.ConversationClaims(context.Background(), f.b1.ID, OwnerAuthOf(auth.Principal{Kind: auth.KindDevice, AccountID: "acc-b", MachineID: "m-b"})); err != nil || len(got) != 0 {
		t.Fatalf("다른 계정 · 기기의 같은 cc 글이 같은 대화로 보였다: %+v, %v", got, err)
	}
	if got, err := f.s.ConversationClaims(context.Background(), f.a2.ID, OwnerAuthOf(auth.Principal{Kind: auth.KindShared})); err != nil || len(got) != 0 {
		t.Fatalf("기기 토큰이 아닌 주체에 같은 대화 선점이 보였다: %+v, %v", got, err)
	}
}
