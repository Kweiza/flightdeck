package service

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/kweiza/flightdeck/internal/auth"
	"github.com/kweiza/flightdeck/internal/model"
	"github.com/kweiza/flightdeck/internal/store"
)

// 선점 주인은 대화다(store.Tx.ClaimOwned): 한 계정의 한 기기 안에서 같은 대화(cc)가 워크트리마다 연 형제 카드는 서로의 선점을 재개 ·
// 놓기 · 끝내기 한다. 자원(레인)과 랜딩 줄 행은 카드 단위 그대로다 - 형제의 finish 가 다른 형제의 레인 · 줄 행을 건드리지 않는다.

type ownerSvc struct {
	s              *Service
	st             *store.Store
	repo, wt       string
	a1, a2, a4, b1 string // a1 · a2: m-a 의 대화 cc-x 가 주 트리 · 워크트리에서 연 형제, a4: 같은 계정의 다른 기기 m-a2, b1: 다른 계정(acc-b)의 기기 m-b
	devA, devA2    context.Context
	devB           context.Context
}

func ownerDev(account, machine string) context.Context {
	return auth.WithPrincipal(context.Background(), auth.Principal{Kind: auth.KindDevice, AccountID: account, Role: auth.RoleAdmin,
		MachineID: machine, DeviceToken: "th-" + machine})
}

func newOwnerSvc(t *testing.T) ownerSvc {
	t.Helper()
	s, st := newSvc(t)
	repo, wt := newRepoWithWorktree(t, "x")
	at := "'2026-01-01T00:00:00.000000Z'"
	rawExec(t, st,
		`INSERT INTO account(id, login, display_name, role, created_at) VALUES ('`+store.OwnerAccountID+`', 'owner', 'owner', 'admin', `+at+`)`,
		`INSERT INTO account(id, login, display_name, role, created_at) VALUES ('acc-b', 'acc-b', 'acc-b', 'admin', `+at+`)`,
		`INSERT INTO machine(id, hostname, first_seen, last_seen, account_id, name, token_hash) VALUES ('m-a', 'm-a', `+at+`, `+at+`, '`+store.OwnerAccountID+`', 'm-a', 'th-m-a')`,
		`INSERT INTO machine(id, hostname, first_seen, last_seen, account_id, name, token_hash) VALUES ('m-a2', 'm-a2', `+at+`, `+at+`, '`+store.OwnerAccountID+`', 'm-a2', 'th-m-a2')`,
		`INSERT INTO machine(id, hostname, first_seen, last_seen, account_id, name, token_hash) VALUES ('m-b', 'm-b', `+at+`, `+at+`, 'acc-b', 'm-b', 'th-m-b')`)
	f := ownerSvc{s: s, st: st, repo: repo, wt: wt, devA: ownerDev(store.OwnerAccountID, "m-a"), devA2: ownerDev(store.OwnerAccountID, "m-a2"), devB: ownerDev("acc-b", "m-b")}
	f.a1 = f.open(t, f.devA, repo).Session.ID
	f.a2 = f.open(t, f.devA, wt).Session.ID
	f.a4 = f.open(t, f.devA2, repo).Session.ID
	// 등록 단계 전에는 소유자 기기만 세션을 연다(JudgeOpenBeforeRegistration) - 다른 계정의 카드는 원장에 바로 연다. 주인 판정은 그 막기가
	// 풀린 뒤에도 서야 한다.
	b1, _, err := st.OpenSessionAs(f.devB, "p", "m-b", repo, "cc-x", "", model.HarnessClaude, time.Time{})
	if err != nil {
		t.Fatal(err)
	}
	f.b1 = b1.ID
	addItem(t, s, "p", "x", nil, nil)
	addItem(t, s, "p", "y", nil, nil)
	if res, err := s.Pick(f.devA, PickInput{Project: "p", SessionID: f.a1, SessionCC: "cc-x", ItemID: "x"}); err != nil || res.Mode != PickClaimed {
		t.Fatalf("a1 의 선점: %+v %v", res.Mode, err)
	}
	return f
}

// open 은 주체 c 의 기기로 대화 cc-x 의 카드를 worktree 에 연다(기기는 토큰에서 온다 - 요청의 machine_id 는 자기 신고다).
func (f ownerSvc) open(t *testing.T, c context.Context, worktree string) SessionResult {
	t.Helper()
	res, err := f.s.OpenSession(c, OpenSessionInput{Project: "p", ProjectPath: f.repo, MachineID: "claimed", Hostname: "h",
		Worktree: worktree, CCSessionID: "cc-x"})
	if err != nil {
		t.Fatal(err)
	}
	return res
}

func (f ownerSvc) holder(t *testing.T, item string) string {
	t.Helper()
	var h string
	if err := f.st.Tx(context.Background(), func(x *store.Tx) error {
		c, err := x.LiveClaim("p", item)
		if errors.Is(err, store.ErrNotFound) {
			return nil
		}
		h = c.SessionID
		return err
	}); err != nil {
		t.Fatal(err)
	}
	return h
}

func TestSiblingCardResumesAndLeavesTheConversationsClaim(t *testing.T) {
	f := newOwnerSvc(t)

	res, err := f.s.Pick(f.devA, PickInput{Project: "p", SessionID: f.a2, SessionCC: "cc-x", ItemID: "x"})
	if err != nil || res.Mode != PickResumed || res.Claim == nil || res.Claim.SessionID != f.a1 {
		t.Fatalf("형제 카드의 pick 이 재개가 아니다: %+v %v", res, err)
	}

	// 남: 같은 계정의 다른 기기 · 다른 계정의 기기(둘 다 같은 cc 글 cc-x)
	for name, c := range map[string]struct {
		ctx     context.Context
		session string
	}{"같은 계정의 다른 기기": {f.devA2, f.a4}, "다른 계정 · 다른 기기": {f.devB, f.b1}} {
		var held *store.ClaimHeldError
		if res, err := f.s.Pick(c.ctx, PickInput{Project: "p", SessionID: c.session, SessionCC: "cc-x", ItemID: "x"}); !errors.As(err, &held) || held.Holder != f.a1 {
			t.Errorf("%s: pick 이 남의 선점 거절이 아니다: %+v %v", name, res.Mode, err)
		}
		var refused *RefusedError
		if _, err := f.s.LeaveClaim(c.ctx, LeaveInput{Project: "p", SessionID: c.session, ItemID: "x", Reason: "r"}); !errors.As(err, &refused) ||
			!strings.Contains(refused.Reason, "내 선점이 아니다") {
			t.Errorf("%s: leave 가 남의 선점 거절이 아니다: %v", name, err)
		}
		if _, err := f.s.Finish(c.ctx, FinishInput{Project: "p", SessionID: c.session, SessionCC: "cc-x", ItemID: "x",
			Outcome: model.ItemDone, Title: "t", Body: "b"}); !errors.As(err, &held) || held.Holder != f.a1 {
			t.Errorf("%s: finish 가 남의 선점 거절이 아니다: %v", name, err)
		}
		if h := f.holder(t, "x"); h != f.a1 {
			t.Fatalf("%s: 거절 뒤 선점이 %q 다", name, h)
		}
	}

	// 항목 없는 일괄 놓기의 대상은 이 카드가 쥔 것뿐이다 - 형제의 선점까지 한꺼번에 놓지 않는다.
	var refused *RefusedError
	if _, err := f.s.LeaveClaim(f.devA, LeaveInput{Project: "p", SessionID: f.a2, Reason: "r"}); !errors.As(err, &refused) {
		t.Fatalf("형제 선점만 있는 카드의 일괄 놓기가 거절이 아니다: %v", err)
	}

	before := time.Now()
	if out, err := f.s.LeaveClaim(f.devA, LeaveInput{Project: "p", SessionID: f.a2, ItemID: "x", Reason: "r"}); err != nil || len(out.Items) != 1 {
		t.Fatalf("형제 카드의 leave: %+v %v", out, err)
	}
	// 현재 선점과 이력 재구성이 둘 다 닫힌다: 이력 접기가 형제의 놓기를 「다른 카드의 늦은 반납」으로 버리면 a1 이 아직 쥔 것으로 남는다.
	if h := f.holder(t, "x"); h != "" {
		t.Fatalf("형제가 놓았는데 선점이 %q 에 남았다", h)
	}
	if h, err := f.st.ClaimHolderAt(context.Background(), "p", "x", time.Now()); err != nil || h != "" {
		t.Fatalf("이력 재구성이 형제의 놓기를 못 닫았다: holder=%q %v", h, err)
	}
	if h, err := f.st.ClaimHolderAt(context.Background(), "p", "x", before); err != nil || h != f.a1 {
		t.Fatalf("놓기 전 이력의 점유자 = %q(기대 a1) %v", h, err)
	}
}

func TestSiblingFinishLeavesTheOtherCardsLaneAndQueueRow(t *testing.T) {
	f := newOwnerSvc(t)
	mine, err := f.s.Land(f.devA, LandInput{Project: "p", SessionID: f.a1})
	if err != nil || mine.State != "turn" {
		t.Fatalf("a1 의 줄 서기: %+v %v", mine, err)
	}
	sib, err := f.s.Land(f.devA, LandInput{Project: "p", SessionID: f.a2})
	if err != nil || sib.State != "waiting" {
		t.Fatalf("a2 의 줄 서기: %+v %v", sib, err)
	}

	res, err := f.s.Finish(f.devA, FinishInput{Project: "p", SessionID: f.a2, SessionCC: "cc-x", ItemID: "x",
		Outcome: model.ItemDone, Title: "x 끝", Body: "형제 카드가 끝낸다"})
	if err != nil {
		t.Fatalf("형제 카드의 finish: %v", err)
	}
	if len(res.Released) != 0 {
		t.Fatalf("형제의 finish 가 다른 카드의 자원을 반납했다: %v", res.Released)
	}
	if n := countRows(t, f.st, `SELECT count(*) FROM resource_hold WHERE session_id = $1 AND released_at IS NULL`, f.a1); n != 1 {
		t.Fatalf("a1 의 레인 자원이 %d 건이다(기대 1 - 형제의 finish 는 카드 단위 자원을 안 건드린다)", n)
	}
	if n := countRows(t, f.st, `SELECT count(*) FROM landing_queue WHERE id = $1 AND left_at IS NULL`, mine.RowID); n != 1 {
		t.Fatalf("a1 의 줄 행이 형제의 finish 로 닫혔다(id=%d)", mine.RowID)
	}
	if n := countRows(t, f.st, `SELECT count(*) FROM landing_queue WHERE id = $1 AND left_kind = 'finish'`, sib.RowID); n != 1 {
		t.Fatalf("끝낸 카드(a2) 자신의 줄 행이 finish 로 안 닫혔다(id=%d)", sib.RowID)
	}
	if n := countRows(t, f.st, `SELECT count(*) FROM event WHERE kind = 'item.finish' AND session_id = $1 AND payload LIKE $2`,
		f.a2, `%"holder_card":"`+f.a1+`"%`); n != 1 {
		t.Fatalf("item.finish 에 쥔 카드(holder_card)가 안 실렸다: %d", n)
	}
	if h, err := f.st.ClaimHolderAt(context.Background(), "p", "x", time.Now()); err != nil || h != "" {
		t.Fatalf("형제의 finish 뒤 이력 재구성이 선점을 못 닫았다: holder=%q %v", h, err)
	}
}

// 배너(OpenSession)와 보드의 「같은 대화의 다른 카드가 쥔 선점」은 별도 칸이다 - res.Claims(fd close · 종료 훅 가드가 쓰는 카드 단위)는 그대로다.
func TestBannerAndBoardShowTheConversationsClaimsApartFromTheCards(t *testing.T) {
	f := newOwnerSvc(t)

	re := f.open(t, f.devA, f.wt)
	if len(re.Claims) != 0 {
		t.Fatalf("형제의 선점이 카드 단위 칸(Claims)에 섞였다: %+v", re.Claims)
	}
	if len(re.ConversationClaims) != 1 || re.ConversationClaims[0].Item != "x" || re.ConversationClaims[0].Card != f.a1 {
		t.Fatalf("배너의 같은 대화 선점 = %+v", re.ConversationClaims)
	}
	if other := f.open(t, f.devA2, f.repo); len(other.ConversationClaims) != 0 {
		t.Fatalf("같은 계정의 다른 기기 · 같은 cc 글에 남의 선점이 보였다: %+v", other.ConversationClaims)
	}

	view, err := f.s.Board(f.devA, "p", BoardOptions{Self: f.a2})
	if err != nil {
		t.Fatal(err)
	}
	marked := map[string]bool{}
	for _, c := range view.Sessions {
		marked[c.View.Session.ID] = c.SameOwner
	}
	if !marked[f.a1] || marked[f.b1] || marked[f.a4] || marked[f.a2] {
		t.Fatalf("보드의 같은 주인 표지 = %v (a1 만 기대)", marked)
	}
	view, err = f.s.Board(f.devB, "p", BoardOptions{Self: f.b1})
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range view.Sessions {
		if c.SameOwner {
			t.Fatalf("다른 계정의 보드에 같은 주인 표지가 섰다: %s", c.View.Session.ID)
		}
	}
}
