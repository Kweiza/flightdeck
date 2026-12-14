package store

import (
	"context"
	"errors"
	"strings"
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

// finishAs 는 주체 c 로 카드 session 이 항목을 끝낸다(요청이 밝힌 대화 cc - 비면 밝히지 않음).
func (f ownerFixture) finishAs(c context.Context, item, session, cc string) error {
	return f.s.Tx(c, func(t *Tx) error {
		_, err := t.FinishItemAs(model.ItemRef{Project: "p", Item: item}, model.ItemDone, "",
			Closer{Via: CloseViaDirect, SessionID: session, SessionCC: cc, At: time.Now()})
		return err
	})
}

// 같은 대화의 형제 카드는 그 대화의 선점을 끝낸다(대화를 밝힌 요청 - 형제 cc 는 두 카드의 원장 cc 끼리). pick 재개는 카드마다라 형제의
// pick 은 「같은 대화의 다른 카드」 거절이고(병렬 작업자끼리 배타), cc 글만 같은 다른 계정 · 다른 기기 · 다른 대화 · 기기 토큰이 아닌 주체는
// 남이다.
func TestSiblingCardFinishesButDoesNotResumeTheConversationsClaim(t *testing.T) {
	f := newOwnerFixture(t)
	if _, err := f.claimAs(f.devA, "x", f.a1.ID, "cc-x"); err != nil {
		t.Fatal(err)
	}

	// pick: 형제의 재개는 거절이다 - 남이 아니라 같은 대화의 다른 카드라고 말한다(선점 행은 그대로). 그 카드의 워크트리 끝 이름은 응답 전용
	// 칸에만 있다 - 사유 · 오류 글은 item.claim.fail 에 남는다.
	var held *ClaimHeldError
	if _, err := f.claimAs(f.devA, "x", f.a2.ID, "cc-x"); !errors.As(err, &held) || !held.Sibling || held.Holder != f.a1.ID ||
		!strings.Contains(held.Reason, "같은 대화의 다른 카드") || held.HolderWorktree != "p" || strings.Contains(held.Error(), "워크트리") {
		t.Fatalf("형제 카드의 pick 이 같은 대화 거절이 아니다: %v (%+v)", err, held)
	}
	// 같은 카드라도 /clear 전 대화의 늦은 요청은 재개가 아니다 - 남이라고 하지 않고 그 사유를 말한다.
	if _, err := f.claimAs(f.devA, "x", f.a1.ID, "cc-old"); !errors.As(err, &held) || !held.SameCard || held.Sibling {
		t.Fatalf("같은 카드 · 지난 대화의 pick: %v (%+v)", err, held)
	}

	// 남: 같은 기기의 다른 대화 · 같은 계정의 다른 기기 · 다른 계정 · 기기 토큰이 아닌 주체(형제 갈래 없음) · 대화를 밝히지 않은 형제
	shared := auth.WithPrincipal(context.Background(), auth.Principal{Kind: auth.KindShared, Role: auth.RoleAdmin})
	for _, c := range []struct {
		name    string
		ctx     context.Context
		session string
		cc      string
	}{
		{"같은 기기의 다른 대화", f.devA, f.a3.ID, "cc-y"},
		{"같은 계정의 다른 기기 · 같은 cc 글", f.devA2, f.a4.ID, "cc-x"},
		{"다른 계정 · 다른 기기 · 같은 cc 글", f.devB, f.b1.ID, "cc-x"},
		{"공용 토큰 주체의 형제 카드", shared, f.a2.ID, "cc-x"},
		{"게이트를 안 지난 호출의 형제 카드", context.Background(), f.a2.ID, "cc-x"},
		{"대화를 밝히지 않은 형제(옛 클라이언트)", f.devA, f.a2.ID, ""},
		{"형제의 cc 를 대도 쓴 카드의 원장 cc 가 다르면(/clear 뒤 새 대화의 카드)", f.devA, f.a3.ID, "cc-x"},
	} {
		if _, err := f.claimAs(c.ctx, "x", c.session, c.cc); !errors.As(err, &held) || held.Holder != f.a1.ID || held.Sibling {
			t.Errorf("%s: pick 이 남의 선점 거절이 아니다: %v", c.name, err)
		}
		if err := f.finishAs(c.ctx, "x", c.session, c.cc); !errors.As(err, &held) {
			t.Errorf("%s: finish 가 남의 선점 거절이 아니다: %v", c.name, err)
		}
		if h := f.holder(t, "x"); h != f.a1.ID {
			t.Fatalf("%s: 거절 뒤 선점이 바뀌었다: %q", c.name, h)
		}
	}
	// 대화를 밝히지 않는 store 길(ReleaseClaim)은 같은 카드만이다.
	if err := f.s.Tx(f.devA, func(t *Tx) error { return t.ReleaseClaim("p", "x", f.a2.ID) }); !errors.As(err, &held) {
		t.Errorf("대화를 밝히지 않은 형제의 ReleaseClaim 이 거절이 아니다: %v", err)
	}

	// 형제의 끝내기는 선다(대화를 밝힌 요청).
	if err := f.finishAs(f.devA, "x", f.a2.ID, "cc-x"); err != nil {
		t.Fatalf("형제 카드의 finish: %v", err)
	}
	if it, err := f.s.GetItem(context.Background(), "p", "x"); err != nil || it.State != model.ItemDone {
		t.Fatalf("형제 카드가 끝냈는데 항목이 %q 다: %v", it.State, err)
	}
}

// 계정이 연 카드의 선점은 같은 카드라도 쓰기 Tx 안에서 다시 잰 그 계정 · 그 기기의 기기 토큰만 다룬다: 공용 토큰 · 주체 없는 호출 · 다른
// 기기 토큰은 카드 id 를 대도 주인이 아니다. 계정 없이 연 카드(전환 주체의 행)의 선점은 옛 동작 그대로 카드 id 만이다. 철회된 토큰은
// 빈 주체로 접히지 않고 오류다(같은 카드 예외로 떨어져 놓기가 커밋되지 않게).
func TestAccountOwnedClaimNeedsTheRemeasuredOwnerEvenOnTheSameCard(t *testing.T) {
	f := newOwnerFixture(t)
	if _, err := f.claimAs(f.devA, "x", f.a1.ID, "cc-x"); err != nil {
		t.Fatal(err)
	}
	shared := auth.WithPrincipal(context.Background(), auth.Principal{Kind: auth.KindShared, Role: auth.RoleAdmin})
	for name, c := range map[string]context.Context{"공용 토큰": shared, "주체 없는 호출": context.Background(), "같은 계정의 다른 기기 토큰": f.devA2} {
		var held *ClaimHeldError
		if _, err := f.claimAs(c, "x", f.a1.ID, "cc-x"); !errors.As(err, &held) || !held.SameCard {
			t.Errorf("%s: 계정이 연 카드의 재개가 거절이 아니다: %v", name, err)
		}
		if err := f.finishAs(c, "x", f.a1.ID, "cc-x"); !errors.As(err, &held) {
			t.Errorf("%s: 계정이 연 카드의 finish 가 거절이 아니다: %v", name, err)
		}
		if err := f.s.Tx(c, func(t *Tx) error { return t.ReleaseClaim("p", "x", f.a1.ID) }); !errors.As(err, &held) {
			t.Errorf("%s: 계정이 연 카드의 놓기가 거절이 아니다: %v", name, err)
		}
	}
	if again, err := f.claimAs(f.devA, "x", f.a1.ID, "cc-x"); err != nil || again.SessionID != f.a1.ID {
		t.Fatalf("그 계정 · 기기의 재개: %+v %v", again, err)
	}

	// 철회: 같은 카드 · 형제 모두 오류(ErrActorGone)이고 선점은 그대로다.
	pgExec(t, f.s, `UPDATE machine SET revoked_at = ? WHERE id = 'm-a'`, fmtTime(authT0))
	for name, session := range map[string]string{"같은 카드": f.a1.ID, "형제": f.a2.ID} {
		if err := f.finishAs(f.devA, "x", session, "cc-x"); !errors.Is(err, auth.ErrActorGone) {
			t.Errorf("%s: 철회된 기기 토큰의 finish 가 ErrActorGone 이 아니다: %v", name, err)
		}
		if err := f.s.Tx(f.devA, func(t *Tx) error { return t.ReleaseClaim("p", "x", session) }); !errors.Is(err, auth.ErrActorGone) {
			t.Errorf("%s: 철회된 기기 토큰의 놓기가 ErrActorGone 이 아니다: %v", name, err)
		}
	}
	if h := f.holder(t, "x"); h != f.a1.ID {
		t.Fatalf("철회된 토큰의 거절 뒤 선점이 %q 다", h)
	}
	pgExec(t, f.s, `UPDATE machine SET revoked_at = NULL WHERE id = 'm-a'`)

	// 계정 없이 연 카드(전환 단계 주체가 연 행): 카드 id 만으로 재개 · 놓기(옛 동작). 같은 기계 · 같은 cc 라도 계정이 연 형제와는 남이다.
	bare, _, err := f.s.OpenSessionAs(context.Background(), "p", "m-a", "/repo/p/.flightdeck/worktrees/z", "cc-x", "", model.HarnessClaude, time.Time{})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.claimAs(context.Background(), "y", bare.ID, ""); err != nil {
		t.Fatal(err)
	}
	if again, err := f.claimAs(context.Background(), "y", bare.ID, ""); err != nil || again.SessionID != bare.ID {
		t.Fatalf("계정 없이 연 카드의 카드 id 재개: %+v %v", again, err)
	}
	var held *ClaimHeldError
	if err := f.finishAs(f.devA, "y", f.a2.ID, "cc-x"); !errors.As(err, &held) || held.Holder != bare.ID {
		t.Fatalf("계정 없이 연 카드의 선점을 형제로 끝냈다: %v", err)
	}
	if err := f.s.Tx(context.Background(), func(t *Tx) error { return t.ReleaseClaim("p", "y", bare.ID) }); err != nil {
		t.Fatalf("계정 없이 연 카드의 카드 id 놓기: %v", err)
	}
	if err := f.finishAs(f.devA, "x", f.a2.ID, "cc-x"); err != nil {
		t.Fatalf("철회를 되돌린 뒤의 형제 finish: %v", err)
	}
}

// 배너 · 보드의 같은 대화 선점(ConversationClaims)은 지목 연산과 같은 판정이다: 카드 자신의 선점은 빼고, 다른 계정 · 기기의 같은 cc 글과
// 같은 기계 · 같은 cc 라도 계정 없이 연 카드의 선점은 없다.
func TestConversationClaimsListsOnlySiblingsTheCallerOwns(t *testing.T) {
	f := newOwnerFixture(t)
	if _, err := f.claimAs(f.devA, "x", f.a1.ID, ""); err != nil {
		t.Fatal(err)
	}
	if _, err := f.claimAs(f.devB, "y", f.b1.ID, ""); err != nil {
		t.Fatal(err)
	}
	if err := f.s.AddItem(context.Background(), model.Item{Project: "p", ID: "z", Title: "z", Body: "z", CreatedAt: time.Now()}); err != nil {
		t.Fatal(err)
	}
	bare, _, err := f.s.OpenSessionAs(context.Background(), "p", "m-a", "/repo/p/.flightdeck/worktrees/z", "cc-x", "", model.HarnessClaude, time.Time{})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.claimAs(context.Background(), "z", bare.ID, ""); err != nil {
		t.Fatal(err)
	}
	devA := OwnerAuthOf(auth.Principal{Kind: auth.KindDevice, AccountID: "acc-a", MachineID: "m-a"})
	got, err := f.s.ConversationClaims(context.Background(), f.a2.ID, devA)
	if err != nil || len(got) != 1 || got[0].Item != "x" || got[0].Card != f.a1.ID || got[0].Label != "x" || got[0].Worktree != "p" {
		t.Fatalf("형제 카드의 선점 = %+v, %v (계정 없이 연 카드의 z 는 빠져야 한다)", got, err)
	}
	if got, err := f.s.ConversationClaims(context.Background(), f.a1.ID, devA); err != nil || len(got) != 0 {
		t.Fatalf("카드 자신의 선점이 같은 대화 칸에 섞였다: %+v, %v", got, err)
	}
	if got, err := f.s.ConversationClaims(context.Background(), f.b1.ID, OwnerAuthOf(auth.Principal{Kind: auth.KindDevice, AccountID: "acc-b", MachineID: "m-b"})); err != nil || len(got) != 0 {
		t.Fatalf("다른 계정 · 기기의 같은 cc 글이 같은 대화로 보였다: %+v, %v", got, err)
	}
	if got, err := f.s.ConversationClaims(context.Background(), f.a2.ID, OwnerAuthOf(auth.Principal{Kind: auth.KindShared})); err != nil || len(got) != 0 {
		t.Fatalf("기기 토큰이 아닌 주체에 같은 대화 선점이 보였다: %+v, %v", got, err)
	}
}

// 워크트리 끝 이름은 클라이언트 기기의 경로라 서버 OS 와 무관하게 두 구분자를 다 끊는다.
func TestWorktreeTailCutsBothSeparators(t *testing.T) {
	for in, want := range map[string]string{`/repo/p/.flightdeck/worktrees/x`: "x", `C:\repo\p\wt\y`: "y", `/repo/p/`: "p", `plain`: "plain", ``: ``} {
		if got := WorktreeTail(in); got != want {
			t.Errorf("WorktreeTail(%q) = %q, want %q", in, got, want)
		}
	}
}
