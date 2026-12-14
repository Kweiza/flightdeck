package service

import (
	"context"
	"errors"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/kweiza/flightdeck/internal/auth"
	"github.com/kweiza/flightdeck/internal/judge"
	"github.com/kweiza/flightdeck/internal/model"
	"github.com/kweiza/flightdeck/internal/store"
)

// 선점 주인은 대화다(store.Tx.ClaimOwned): 한 계정의 한 기기 안에서 같은 원장 cc 의 형제 카드는 서로의 선점을 끝내고(finish) 놓는다(항목을
// 지목한 leave - 요청이 대화를 밝혀야 한다). pick 재개는 카드마다다 - 형제가 쥔 선점의 pick 은 「같은 대화의 다른 카드」 거절이다. 자원(레인)과
// 랜딩 줄 행은 카드 단위 그대로다 - 형제의 finish 가 다른 형제의 레인 · 줄 행을 건드리지 않고, 남은 것을 응답이 알린다.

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

func newOwnerSvc(t *testing.T, opts ...Option) ownerSvc {
	t.Helper()
	s, st := newSvc(t, opts...)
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

// leave 는 카드 sess 가 항목 item(빈 글이면 이 카드가 쥔 전부)을 대화 cc 로 놓는다.
func (f ownerSvc) leave(c context.Context, sess, cc, item string) (ClaimLeaveResult, error) {
	return f.s.LeaveClaim(c, LeaveInput{Project: "p", SessionID: sess, SessionCC: cc, ItemID: item, Reason: "r"})
}

func refusedWith(err error, want string) bool {
	var refused *RefusedError
	return errors.As(err, &refused) && strings.Contains(refused.Reason, want)
}

func TestSiblingCardLeavesButDoesNotResumeTheConversationsClaim(t *testing.T) {
	f := newOwnerSvc(t)

	// pick 재개는 카드마다다: 형제가 쥔 선점의 pick 은 남의 선점과 갈린 「같은 대화의 다른 카드」 거절이다.
	var held *store.ClaimHeldError
	if res, err := f.s.Pick(f.devA, PickInput{Project: "p", SessionID: f.a2, SessionCC: "cc-x", ItemID: "x"}); !errors.As(err, &held) ||
		!held.Sibling || held.SameCard || held.Holder != f.a1 || !strings.Contains(held.Reason, "같은 대화의 다른 카드") ||
		held.HolderWorktree != store.WorktreeTail(f.repo) || strings.Contains(held.Error(), "워크트리") {
		t.Fatalf("형제 카드의 pick 이 형제 거절이 아니다: %+v %v", res.Mode, err)
	}

	// 남: 같은 계정의 다른 기기 · 다른 계정의 기기(둘 다 같은 cc 글 cc-x)
	for name, c := range map[string]struct {
		ctx     context.Context
		session string
	}{"같은 계정의 다른 기기": {f.devA2, f.a4}, "다른 계정 · 다른 기기": {f.devB, f.b1}} {
		if res, err := f.s.Pick(c.ctx, PickInput{Project: "p", SessionID: c.session, SessionCC: "cc-x", ItemID: "x"}); !errors.As(err, &held) ||
			held.Holder != f.a1 || held.Sibling || held.SameCard {
			t.Errorf("%s: pick 이 남의 선점 거절이 아니다: %+v %v", name, res.Mode, err)
		}
		if _, err := f.leave(c.ctx, c.session, "cc-x", "x"); !refusedWith(err, "내 선점이 아니다") {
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

	// 형제의 leave 는 대화를 밝혀야 한다: cc 없는 요청(옛 클라이언트) · 원장 cc 와 다른 cc(/clear 전 대화)는 형제 갈래가 없다. 항목 없는
	// 일괄 놓기의 대상은 이 카드가 쥔 것뿐이다 - 형제의 선점까지 한꺼번에 놓지 않는다.
	if _, err := f.leave(f.devA, f.a2, "cc-old", "x"); !refusedWith(err, "내 선점이 아니다") {
		t.Errorf("/clear 전 대화의 형제 leave 가 거절이 아니다: %v", err)
	}
	// 대화를 안 밝힌 형제 leave 는 거절이되 회수로 보내지 않는다 - 그 카드에서 놓거나 대화를 밝히는 클라이언트로 다시. 밝혔어도 형제가 아닌
	// 카드(같은 계정의 다른 기기)는 예전 거절 그대로다.
	// 쥔 카드의 워크트리 이름은 응답 전용 칸(Note)에만 있다 - 사유 · 처방 · 오류 글(claim.leave.fail 이 싣는다)에는 없다. 처방은 원래 동작
	// (leave) 하나를 원래 프로젝트로 다시다.
	tail := store.WorktreeTail(f.repo)
	var refused *RefusedError
	if _, err := f.leave(f.devA, f.a2, "", "x"); !errors.As(err, &refused) || refused.Reason != judge.UndisclosedSiblingReason("x", f.a1) ||
		refused.Note != judge.HeldWorktreeNote(tail) || refused.Note == "" || strings.Contains(refused.Error(), "워크트리: "+tail) ||
		refused.Guidance != judge.UndisclosedSiblingGuidance(judge.CloseLeave, "p", "x") ||
		!strings.Contains(refused.Guidance, "`fd pick x --project p --leave \"사유\"`") || strings.Contains(refused.Guidance, "--item") {
		t.Errorf("대화를 안 밝힌 형제 leave 의 거절 · 안내: %v / %+v", err, refused)
	}
	// 대화를 안 밝힌 형제 finish 도 같은 거절 · 같은 처방이다(judge 의 한 글 - API 가 claim_held 에 싣는다). 다른 기기 · 다른 계정의
	// 카드는 같은 cc 글이라도 「이 대화의 것」이라 말하지 않는다 - 예전 거절(남 · 회수) 그대로다.
	if _, err := f.s.Finish(f.devA, FinishInput{Project: "p", SessionID: f.a2, ItemID: "x", Outcome: model.ItemDone, Title: "t", Body: "b"}); !errors.As(err, &held) ||
		!held.Undisclosed || held.Sibling || held.SameCard || held.Holder != f.a1 ||
		held.Reason != judge.UndisclosedSiblingReason("x", f.a1) || held.HolderWorktree != tail {
		t.Errorf("대화를 안 밝힌 형제 finish 의 거절: %v / %+v", err, held)
	}
	for name, c := range map[string]struct {
		ctx     context.Context
		session string
	}{"같은 계정의 다른 기기": {f.devA2, f.a4}, "다른 계정 · 다른 기기": {f.devB, f.b1}} {
		if _, err := f.leave(c.ctx, c.session, "", "x"); !errors.As(err, &refused) || !strings.Contains(refused.Reason, "내 선점이 아니다") ||
			!strings.Contains(refused.Guidance, "fd claim release --item") || strings.Contains(refused.Reason+refused.Guidance, "같은 대화") ||
			strings.Contains(refused.Reason+refused.Guidance, "이 카드의 선점") {
			t.Errorf("%s: cc 없는 leave 가 예전 거절이 아니다: %v / %+v", name, err, refused)
		}
		if _, err := f.s.Finish(c.ctx, FinishInput{Project: "p", SessionID: c.session, ItemID: "x", Outcome: model.ItemDone, Title: "t", Body: "b"}); !errors.As(err, &held) ||
			held.Undisclosed || held.Sibling || held.SameCard || strings.Contains(held.Reason, "같은 대화") {
			t.Errorf("%s: cc 없는 finish 가 남의 선점 거절이 아니다: %v / %+v", name, err, held)
		}
	}
	if _, err := f.leave(f.devA, f.a2, "cc-x", ""); !refusedWith(err, "쥔 선점이 없다") {
		t.Fatalf("형제 선점만 있는 카드의 일괄 놓기가 거절이 아니다: %v", err)
	}
	if h := f.holder(t, "x"); h != f.a1 {
		t.Fatalf("거절된 놓기 뒤 선점이 %q 다", h)
	}

	// 형제가 쥔 x 를 a2 의 추천이 형제 탈락으로 거른다 - 그 탈락이 pick_eval(영구 기록)에 남는다(아래 공유 기록 단정이 잰다).
	if _, err := f.s.Pick(f.devA, PickInput{Project: "p", SessionID: f.a2, SessionCC: "cc-x"}); err != nil {
		t.Fatal(err)
	}

	before := time.Now()
	// 형제의 leave 는 쥔 카드(워크트리 끝 이름)를 응답과 판단에 싣는다 - 조용한 성공이 없다.
	out, err := f.leave(f.devA, f.a2, "cc-x", "x")
	if err != nil || len(out.Items) != 1 || out.HolderCard != f.a1 || out.HolderWorktree != store.WorktreeTail(f.repo) {
		t.Fatalf("형제 카드의 leave: %+v %v", out, err)
	}
	// 판단(공유 기록)에는 쥔 카드 id 만 - 워크트리 이름은 응답에만 있다. 렌더와 한 줄 꼴이다(judge.HolderCardLine).
	if n := countRows(t, f.st, `SELECT count(*) FROM judgment WHERE id = $1 AND body LIKE '%' || $2 || '%'`, out.JudgmentID,
		judge.HolderCardLine(f.a1, "", judge.CloseLeave)); n != 1 {
		t.Fatalf("형제 leave 의 판단에 쥔 카드가 없다: %d", n)
	}
	assertNoWorktreeInSharedRecords(t, f, tail)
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
	// claim.leave 는 놓은 선점의 회차(쥔 카드 · 취득 시각)를 싣는다 - 취득 시각은 그 선점의 item.claim 이 실은 값과 같다.
	if n := countRows(t, f.st, `SELECT count(*) FROM event l JOIN event c ON c.kind = 'item.claim' AND c.session_id = $2
		AND c.payload::jsonb->>'item' = 'x' AND c.payload::jsonb->>'claimed_at' = l.payload::jsonb->'holders'->'x'->>'at'
		WHERE l.kind = 'claim.leave' AND l.session_id = $1 AND l.payload::jsonb->'holders'->'x'->>'card' = $2`, f.a2, f.a1); n != 1 {
		t.Fatalf("claim.leave 의 회차가 a1 의 item.claim 과 안 맞는다: %d", n)
	}
}

// 묶음 구성원의 선점 거절 코드는 쥔 쪽과의 관계를 가른다: 남(claimed) · 같은 대화의 다른 카드(claimed-by-sibling) · 이 카드 자신인데 이
// 요청이 주인이 아님(claimed-by-self - 적격 판정이 이 카드의 선점에 내는 코드, 처방은 회수가 아니라 지금 대화 · 그 토큰으로 다시).
func TestBundleMemberRejectionTellsTheHoldersRelation(t *testing.T) {
	for name, c := range map[string]struct {
		err  error
		want string
	}{
		"남":            {&store.ClaimHeldError{Holder: "s", Reason: "r"}, judge.RejectClaimed},
		"같은 대화의 다른 카드": {&store.ClaimHeldError{Holder: "s", Reason: "r", Sibling: true, HolderWorktree: "wt-x"}, judge.RejectClaimedBySibling},
		"이 카드 · 주인 아님": {&store.ClaimHeldError{Holder: "s", Reason: "r", SameCard: true}, judge.RejectClaimedBySelf},
	} {
		if got := rejectionOf("x", c.err); got.Reason != c.want || !strings.Contains(got.Detail, "r") {
			t.Errorf("%s: 탈락 = %+v, want %s", name, got, c.want)
		}
	}
	// 형제 탈락의 상세는 이 요청의 응답이다 - 오류 글에 없는 쥔 카드의 워크트리(응답 전용 칸)를 덧붙인다.
	if got := rejectionOf("x", &store.ClaimHeldError{Holder: "s", Reason: "r", Sibling: true, HolderWorktree: "wt-x"}); !strings.HasSuffix(got.Detail,
		judge.HeldWorktreeNote("wt-x")) {
		t.Errorf("형제 탈락 상세에 쥔 카드의 워크트리가 없다: %q", got.Detail)
	}
}

// 항목 없는 일괄 놓기는 같은 Tx 에서 (project, session_id = 행위 카드)로 고른다: 형제가 쥔 다른 항목도, 후보를 읽은 뒤 형제가 다시 집은 같은 id
// 도 대상이 아니다. 추천의 탈락 사유도 형제가 쥔 선점을 남의 것과 가른다.
func TestBulkLeaveTakesOnlyTheActingCardsClaimsInsideTheLock(t *testing.T) {
	var armed atomic.Bool
	var onNow func()
	f := newOwnerSvc(t, WithClock(func() time.Time {
		if armed.CompareAndSwap(true, false) {
			onNow()
		}
		return time.Now()
	}))

	// a2 의 추천: x 는 형제 a1(주 트리 repo)이 쥐어 「같은 대화의 다른 카드」로 탈락하고 y 를 권한다. a2 가 y 를 집는다.
	rec, err := f.s.Pick(f.devA, PickInput{Project: "p", SessionID: f.a2, SessionCC: "cc-x"})
	if err != nil || rec.Item == nil || rec.Item.ID != "y" {
		t.Fatalf("a2 의 추천: %+v %v", rec, err)
	}
	sibling := false
	for _, r := range rec.Rejected {
		if r.Item == "x" {
			// 응답 사본에는 쥔 카드의 워크트리가 붙는다(저장값 pick_eval 에는 없다 - assertNoWorktreeInSharedRecords).
			sibling = r.Reason == judge.RejectClaimedBySibling && r.Detail == judge.SiblingClaimReason(f.a1)+" "+
				judge.HeldWorktreeNote(store.WorktreeTail(f.repo))
		}
	}
	if !sibling {
		t.Fatalf("추천이 형제의 선점을 형제로 안 갈랐다: %+v", rec.Rejected)
	}
	if _, err := f.s.Pick(f.devA, PickInput{Project: "p", SessionID: f.a2, SessionCC: "cc-x", ItemID: "y"}); err != nil {
		t.Fatal(err)
	}

	// 일괄 놓기는 이 카드 것(x)만이다 - 형제가 쥔 y 는 그대로다.
	if out, err := f.leave(f.devA, f.a1, "cc-x", ""); err != nil || strings.Join(out.Items, ",") != "x" || out.HolderCard != "" || out.HolderWorktree != "" {
		t.Fatalf("a1 의 일괄 놓기: %+v %v", out, err)
	}
	if h := f.holder(t, "y"); h != f.a2 {
		t.Fatalf("a1 의 일괄 놓기가 형제의 y 를 건드렸다: %q", h)
	}

	// a1 이 x 를 다시 쥔 뒤 일괄 놓기를 부르고, 그 시계 읽기(Tx 앞) 자리에서 a1 이 x 를 놓고 형제 a2 가 x 를 집는다. 대상을 잠금 밖에서 미리
	// 골랐다면 Tx 안의 x 는 형제 것이라 주인 판정이 형제로 통과시켜 a2 의 x 를 푼다.
	if _, err := f.s.Pick(f.devA, PickInput{Project: "p", SessionID: f.a1, SessionCC: "cc-x", ItemID: "x"}); err != nil {
		t.Fatal(err)
	}
	onNow = func() {
		if _, err := f.leave(f.devA, f.a1, "cc-x", "x"); err != nil {
			t.Errorf("끼움: a1 의 놓기: %v", err)
		}
		if _, err := f.s.Pick(f.devA, PickInput{Project: "p", SessionID: f.a2, SessionCC: "cc-x", ItemID: "x"}); err != nil {
			t.Errorf("끼움: a2 의 집기: %v", err)
		}
	}
	armed.Store(true)
	if _, err := f.leave(f.devA, f.a1, "cc-x", ""); !refusedWith(err, "쥔 선점이 없다") {
		t.Fatalf("끼움 뒤 a1 의 일괄 놓기가 「쥔 선점이 없다」가 아니다: %v", err)
	}
	if armed.Load() {
		t.Fatal("끼움이 안 닿았다(시계를 안 읽었다)")
	}
	if h := f.holder(t, "x"); h != f.a2 {
		t.Fatalf("끼움 뒤 형제가 집은 x 가 %q 다(a2 기대)", h)
	}
}

// 같은 카드라도 /clear 전 대화의 늦은 요청(요청 cc 가 원장 cc 와 다르다)은 주인이 아니다 - pick 재개 · 묶음 pick · finish · leave 모두 요청
// cc 를 판정에 싣는다. 대화를 안 밝힌 요청(옛 클라이언트)과 지금 대화는 같은 카드의 주인이다.
func TestStaleConversationOnTheSameCardIsNotTheOwner(t *testing.T) {
	f := newOwnerSvc(t)
	var held *store.ClaimHeldError
	if _, err := f.s.Pick(f.devA, PickInput{Project: "p", SessionID: f.a1, SessionCC: "cc-old", ItemID: "x"}); !errors.As(err, &held) ||
		!held.SameCard || held.Sibling {
		t.Fatalf("/clear 전 대화의 pick 재개가 같은 카드 거절이 아니다: %v", err)
	}
	if _, err := f.s.Pick(f.devA, PickInput{Project: "p", SessionID: f.a1, SessionCC: "cc-old", ItemIDs: []string{"x", "y"}}); err == nil {
		t.Fatal("/clear 전 대화의 묶음 pick 이 지났다 - 묶음 구성원 판정이 요청 cc 를 잃었다")
	}
	if h := f.holder(t, "y"); h != "" {
		t.Fatalf("거절된 묶음 pick 이 y 를 %q 로 집었다", h)
	}
	if _, err := f.s.Finish(f.devA, FinishInput{Project: "p", SessionID: f.a1, SessionCC: "cc-old", ItemID: "x",
		Outcome: model.ItemDone, Title: "t", Body: "b"}); !errors.As(err, &held) || !held.SameCard {
		t.Fatalf("/clear 전 대화의 finish 가 같은 카드 거절이 아니다: %v", err)
	}
	// leave 도 pick · finish 와 같은 사유 · 처방이다(judge.SameCardNotOwner*): 회수가 아니라 그 카드를 연 계정 · 기기의 지금 대화 · 그 토큰.
	assertSameCardLeave := func(name string, c context.Context, cc, item string) {
		t.Helper()
		var refused *RefusedError
		if _, err := f.leave(c, f.a1, cc, item); !errors.As(err, &refused) || refused.Reason != "x 는 "+judge.SameCardNotOwner ||
			refused.Guidance != judge.SameCardNotOwnerGuidance {
			t.Fatalf("%s 의 같은 카드 leave 가 같은 카드 거절이 아니다: %v / %+v", name, err, refused)
		}
	}
	assertSameCardLeave("/clear 전 대화", f.devA, "cc-old", "x")
	// 항목 없는 일괄 놓기도 이 카드가 쥔 첫 항목에서 같은 거절이다 - 대상을 이 카드의 선점으로 골라도 주인 판정은 요청 cc 로 잰다.
	assertSameCardLeave("/clear 전 대화의 일괄 놓기", f.devA, "cc-old", "")
	// 계정이 연 카드에 그 계정 · 기기가 아닌 주체(공용 토큰)가 카드 id 만 대고 놓으려 해도 같은 거절이다 - 회수로 보내지 않는다.
	assertSameCardLeave("공용 토큰", auth.WithPrincipal(context.Background(), auth.Principal{Kind: auth.KindShared, Role: auth.RoleAdmin}), "cc-x", "x")
	// ★ 같은 계정의 **다른 기기**(m-a2) 토큰이 그 카드 id · 그 대화로 pick 재개 · finish · leave 를 불러도 그 선점을 못 다루고, 받는 처방
	//   어디에도 회수 명령이 없다 - 회수는 같은 계정이면 서버가 받으므로(CanReclaim) 처방에 실으면 다른 기기가 첫 기기에서 살아 있는 선점을
	//   푸는 길이 된다. 지금은 카드 인가(그 카드를 연 기기만 - actOnSession)가 주인 판정보다 먼저 거절하고, 그 관문이 없어도 주인 판정은
	//   같은 카드 거절(judge 의 「계정이 연 카드는 다른 기기 토큰에 남」)이라 처방은 SameCardNotOwnerGuidance 다(api 의 claim_held 시험).
	//   지금 이 거절은 카드 인가의 403(SessionForbiddenError)이고, 그 처방(API 가 그대로 싣는 Guidance)은 회수를 「그 카드가 끝났을 때만」
	//   조건 뒤에만 싣고 그 카드를 연 기기에서 이어 하라를 먼저 말한다. 다른 거절(같은 카드 · 남)이면 회수 명령이 아예 없어야 한다.
	noReclaim := func(name string, err error) {
		t.Helper()
		var forbidden *SessionForbiddenError
		var held *store.ClaimHeldError
		var refused *RefusedError
		text := ""
		switch {
		case err == nil:
			t.Fatalf("같은 계정 다른 기기의 %s 가 지났다", name)
		case errors.As(err, &forbidden):
			g := forbidden.Guidance()
			if why := judge.ReclaimUnconditioned(g, "그 카드를 연 기기에서 이어 한다"); why != "" || !strings.Contains(g, "fd claim release") {
				t.Fatalf("같은 계정 다른 기기의 %s 403 처방이 회수를 조건 없이 권한다(%s): %s", name, why, g)
			}
			return
		case errors.As(err, &held):
			text = held.Guidance()
		case errors.As(err, &refused):
			text = refused.Guidance
		}
		if text += " " + err.Error(); strings.Contains(text, "fd claim release") {
			t.Fatalf("같은 계정 다른 기기의 %s 거절이 회수 명령을 싣는다: %s", name, text)
		}
	}
	_, err := f.s.Pick(f.devA2, PickInput{Project: "p", SessionID: f.a1, SessionCC: "cc-x", ItemID: "x"})
	noReclaim("pick 재개", err)
	_, err = f.s.Finish(f.devA2, FinishInput{Project: "p", SessionID: f.a1, SessionCC: "cc-x", ItemID: "x", Outcome: model.ItemDone, Title: "t", Body: "b"})
	noReclaim("finish", err)
	_, err = f.leave(f.devA2, f.a1, "cc-x", "x")
	noReclaim("leave", err)
	if h := f.holder(t, "x"); h != f.a1 {
		t.Fatalf("거절 뒤 선점이 %q 다", h)
	}
	for _, cc := range []string{"cc-x", ""} {
		if res, err := f.s.Pick(f.devA, PickInput{Project: "p", SessionID: f.a1, SessionCC: cc, ItemID: "x"}); err != nil || res.Mode != PickResumed {
			t.Fatalf("cc %q 의 같은 카드 재개: %+v %v", cc, res.Mode, err)
		}
	}
	if out, err := f.leave(f.devA, f.a1, "cc-x", "x"); err != nil || out.HolderCard != "" || out.HolderWorktree != "" {
		t.Fatalf("지금 대화의 같은 카드 leave: %+v %v", out, err)
	}
}

// 형제의 finish 응답은 끝낸 선점을 쥐었던 카드(워크트리 끝 이름 포함)와 그 카드에 남은 레인 · 줄 행, 그리고 같은 대화의 다른 카드가 아직 쥔
// 선점을 낸다 - a1 이 x · y 를 쥐고 a2 가 x 를 끝내면 a2 몫(StillHeld)은 0건이어도 y 는 a1 에 남았다. 서버가 그 칸을 늘 빈 목록으로 채우면
// 렌더가 「남은 선점이 없다」를 단정한다.
func TestSiblingFinishLeavesTheOtherCardsLaneAndQueueRow(t *testing.T) {
	f := newOwnerSvc(t)
	if _, err := f.s.Pick(f.devA, PickInput{Project: "p", SessionID: f.a1, SessionCC: "cc-x", ItemID: "y"}); err != nil {
		t.Fatalf("a1 의 y 선점: %v", err)
	}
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
	// 응답이 쥔 카드(워크트리 끝 이름)와 거기 남은 레인 · 줄 행을 알리고, 같은 대화의 다른 카드가 아직 쥔 선점(a1 의 y)을 낸다.
	if res.HolderCard != f.a1 || res.HolderWorktree != store.WorktreeTail(f.repo) || len(res.HolderLanes) != 1 || !res.HolderQueued {
		t.Fatalf("쥔 카드의 남은 것 = %q %q %v %v", res.HolderCard, res.HolderWorktree, res.HolderLanes, res.HolderQueued)
	}
	if res.StillHeld == nil || len(*res.StillHeld) != 0 {
		t.Fatalf("a2 가 쥔 남은 선점 = %v", res.StillHeld)
	}
	if res.ConversationHeld == nil || len(*res.ConversationHeld) != 1 {
		t.Fatalf("같은 대화의 남은 선점 = %v (a1 의 y 하나 기대)", res.ConversationHeld)
	}
	if c := (*res.ConversationHeld)[0]; c.Project != "p" || c.Item != "y" || c.Label != "y" || c.Card != f.a1 || c.Worktree != store.WorktreeTail(f.repo) {
		t.Fatalf("같은 대화의 남은 선점 = %+v (a1 의 y 기대)", c)
	}
	if n := countRows(t, f.st, `SELECT count(*) FROM event f JOIN event c ON c.kind = 'item.claim' AND c.session_id = $2
		AND c.payload::jsonb->>'item' = 'x' AND c.payload::jsonb->>'claimed_at' = f.payload::jsonb->'holder'->>'at'
		WHERE f.kind = 'item.finish' AND f.session_id = $1 AND f.payload::jsonb->'holder'->>'card' = $2`, f.a2, f.a1); n != 1 {
		t.Fatalf("item.finish 에 쥔 선점의 회차가 안 실렸다: %d", n)
	}
	if h, err := f.st.ClaimHolderAt(context.Background(), "p", "x", time.Now()); err != nil || h != "" {
		t.Fatalf("형제의 finish 뒤 이력 재구성이 선점을 못 닫았다: holder=%q %v", h, err)
	}
}

// 물은 차례 관문의 선점 행 마무리(PassHolder)도 같은 주인 판정이다(store.Tx.AskerGateInputOn 의 계정 칸 · fillGate 의 쥔 카드 행): 다른
// 기기의 조정 대화가 물은 차례 카드를 a1 이 쥐고 있으면, 형제 a2 의 finish 는 PassHolder 로 지나고 같은 cc 글의 a4 · b1 은
// 409 asker_only 다. 관문이 「남」이라 하고 FinishItemAs 가 「주인」이라 하는 갈림이 생기면 형제의 finish 가 막힌다.
func TestAskerGatePassesTheSiblingsCloseOfTheConversationsClaim(t *testing.T) {
	f := newOwnerSvc(t)
	var mu sync.Mutex
	var verdicts []judge.GateVerdict
	f.s.gateSeen = func(_ judge.GateInput, v judge.GateVerdict) {
		mu.Lock()
		verdicts = append(verdicts, v)
		mu.Unlock()
	}
	// 물은 대화 q1: 같은 계정의 다른 기기 m-a2 에서 사람이 연 조정 대화(띄움 관측 attended - judge.AskerFit)
	yes := true
	q, err := f.s.OpenSession(f.devA2, OpenSessionInput{Project: "p", MachineID: "claimed", Hostname: "h", Worktree: "/w/q",
		CCSessionID: "cc-q", Harness: model.HarnessClaude, Attended: &yes})
	if err != nil {
		t.Fatal(err)
	}
	q1 := q.Session
	addItem(t, f.s, "p", "g", nil, nil)
	if _, err := f.s.Pick(f.devA, PickInput{Project: "p", SessionID: f.a1, SessionCC: "cc-x", ItemID: "g"}); err != nil {
		t.Fatal(err)
	}
	if _, err := f.s.SetLabels(f.devA2, LabelInput{Project: "p", SessionID: q1.ID, SessionCC: "cc-q", ItemID: "g",
		Add: []string{judge.StatusHuman}}); err != nil {
		t.Fatalf("q1 의 물음: %v", err)
	}
	if err := f.s.Beat(f.devA2, q1.ID, model.SignalPrompt, nil); err != nil {
		t.Fatal(err)
	}

	for name, c := range map[string]struct {
		ctx     context.Context
		session string
	}{"같은 계정의 다른 기기": {f.devA2, f.a4}, "다른 계정 · 다른 기기": {f.devB, f.b1}} {
		_, err := f.s.Finish(c.ctx, FinishInput{Project: "p", SessionID: c.session, SessionCC: "cc-x", ItemID: "g",
			Outcome: model.ItemDone, Title: "t", Body: "b"})
		asAskerOnly(t, name+" 의 finish", err)
	}
	if h := f.holder(t, "g"); h != f.a1 {
		t.Fatalf("거절 뒤 g 의 선점이 %q 다", h)
	}
	mu.Lock()
	verdicts = nil
	mu.Unlock()
	if _, err := f.s.Finish(f.devA, FinishInput{Project: "p", SessionID: f.a2, SessionCC: "cc-x", ItemID: "g",
		Outcome: model.ItemDone, Title: "g 끝", Body: "형제 카드가 끝낸다"}); err != nil {
		t.Fatalf("형제 a2 의 finish 가 관문에 막혔다: %v", err)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(verdicts) != 1 || verdicts[0].Kind != judge.PassHolder {
		t.Fatalf("형제 a2 의 finish 관문 판정 = %+v (PassHolder 하나 기대)", verdicts)
	}
}

// 배너(OpenSession)와 보드의 「같은 대화의 다른 카드가 쥔 선점」은 별도 칸이다 - res.Claims(fd close · 종료 훅 가드가 쓰는 카드 단위)는 그대로다.
// 같은 기기 · 같은 cc 라도 계정 없이 연 카드(옛 원장 · 전이 주체)의 선점은 형제가 아니다 - SQL 이 아닌 주인 판정이 거른다.
func TestBannerAndBoardShowTheConversationsClaimsApartFromTheCards(t *testing.T) {
	f := newOwnerSvc(t)
	bare, _, err := f.st.OpenSessionAs(context.Background(), "p", "m-a", "/w/bare", "cc-x", "", model.HarnessClaude, time.Time{})
	if err != nil {
		t.Fatal(err)
	}
	rawExec(t, f.st, `INSERT INTO claim(project, item_id, session_id, at) VALUES ('p', 'y', '`+bare.ID+`', '2026-01-01T00:00:00.000000Z')`)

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
	if !marked[f.a1] || marked[f.b1] || marked[f.a4] || marked[f.a2] || marked[bare.ID] {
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

// assertNoWorktreeInSharedRecords 는 형제 카드의 워크트리 이름(tail)이 원장의 영구 기록에 없다는 단정이다: 실패 이벤트(*.fail - 거절 사유 ·
// 처방의 오류 글), 판단 본문, 추천 탈락 기록(pick_eval), 그리고 다른 계정이 읽은 항목 판단 · 진행 화면의 탈락 사유 예시. 이름은 그 요청의
// 응답(응답 전용 칸 · 응답 사본)에만 실린다(judge.WorktreeNote 의 ★). 이름을 담는 두 꼴(WorktreeNote 「(워크트리 X)」 · HeldWorktreeNote
// 「워크트리: X」)로 찾고, 앞서 형제 pick · 대화를 안 밝힌 leave · finish 거절의 실패 이벤트와 형제 추천 탈락(claimed-by-sibling)이 실제로
// 남았는지부터 잰다(없으면 이 단정은 빈 집합을 잰 것이다).
func assertNoWorktreeInSharedRecords(t *testing.T, f ownerSvc, tail string) {
	t.Helper()
	for _, kind := range []string{"item.claim.fail", "claim.leave.fail", "item.finish.fail"} {
		if n := countRows(t, f.st, `SELECT count(*) FROM event WHERE kind = $1 AND session_id = $2`, kind, f.a2); n == 0 {
			t.Fatalf("형제 카드의 %s 가 안 남았다 - 공유 기록 단정이 빈 집합을 잰다", kind)
		}
	}
	if n := countRows(t, f.st, `SELECT count(*) FROM pick_eval WHERE session_id = $1 AND rejected LIKE '%' || $2 || '%'`, f.a2,
		`"reason_code":"`+judge.RejectClaimedBySibling+`"`); n == 0 {
		t.Fatal("형제 카드의 추천 탈락(claimed-by-sibling)이 pick_eval 에 안 남았다 - 공유 기록 단정이 빈 집합을 잰다")
	}
	for _, pat := range []string{"워크트리 " + tail, "워크트리: " + tail} {
		if n := countRows(t, f.st, `SELECT count(*) FROM pick_eval WHERE rejected LIKE '%' || $1 || '%'`, pat); n != 0 {
			t.Errorf("추천 탈락 기록 %d건에 워크트리 이름(%q)이 남았다", n, pat)
		}
		if n := countRows(t, f.st, `SELECT count(*) FROM event WHERE kind LIKE '%.fail' AND payload LIKE '%' || $1 || '%'`, pat); n != 0 {
			t.Errorf("실패 이벤트 %d건에 워크트리 이름(%q)이 남았다", n, pat)
		}
		if n := countRows(t, f.st, `SELECT count(*) FROM judgment WHERE body LIKE '%' || $1 || '%'`, pat); n != 0 {
			t.Errorf("판단 %d건에 워크트리 이름(%q)이 남았다", n, pat)
		}
	}
	shown, err := f.s.ShowItem(f.devB, ShowInput{Project: "p", ItemID: "x"})
	if err != nil || len(shown.Judgments) == 0 {
		t.Fatalf("다른 계정의 항목 읽기: %d건 %v", len(shown.Judgments), err)
	}
	for _, j := range shown.Judgments {
		if strings.Contains(j.Body, "워크트리 "+tail) || strings.Contains(j.Body, "워크트리: "+tail) {
			t.Errorf("다른 계정이 읽은 판단 %s 에 워크트리 이름이 있다: %q", j.ID, j.Body)
		}
	}
	// 진행 화면의 탈락 사유 분포는 pick_eval 의 상세를 사유마다 예시로 싣는다(RejectionDistribution) - 형제 사유의 예시가 실제로 있고
	// 이름이 없어야 한다.
	pv, err := f.s.Progress(f.devB, "p")
	if err != nil || pv.Rejections == nil {
		t.Fatalf("다른 계정의 진행 화면: %+v %v", pv.Rejections, err)
	}
	sibling := false
	for _, r := range pv.Rejections.Reasons {
		sibling = sibling || (r.Reason == judge.RejectClaimedBySibling && r.Example != "")
		if strings.Contains(r.Example, "워크트리 "+tail) || strings.Contains(r.Example, "워크트리: "+tail) {
			t.Errorf("다른 계정이 읽은 진행 화면의 %s 사유 예시에 워크트리 이름이 있다: %q", r.Reason, r.Example)
		}
	}
	if !sibling {
		t.Fatalf("다른 계정의 진행 화면에 형제 사유 예시가 없다 - 단정이 빈 집합을 잰다: %+v", pv.Rejections.Reasons)
	}
}

// 남의 선점을 지목한 leave 거절의 처방: 회수의 조건이 명령보다 앞에 서고, 명령의 항목은 자리표시다 - 받는 쪽은 살아 있는 세션이고 쥔 쪽도
// 살아 있을 수 있어, 사유 한 낱말만 바꿔 붙여 넣으면 그 선점이 풀리는 틀을 내지 않는다.
func TestLeaveOfOthersClaimConditionsTheReclaim(t *testing.T) {
	f := newOwnerSvc(t)
	addItem(t, f.s, "p", "o", nil, nil)
	if _, err := f.s.Pick(f.devB, PickInput{Project: "p", SessionID: f.b1, ItemID: "o"}); err != nil {
		t.Fatal(err)
	}
	_, err := f.leave(f.devA, f.a1, "cc-x", "o")
	var refused *RefusedError
	if !errors.As(err, &refused) {
		t.Fatalf("남의 선점 leave = %v", err)
	}
	g := refused.Guidance
	if why := judge.ReclaimUnconditioned(g, ""); why != "" || !strings.Contains(g, "fd claim release --item "+judge.ItemPlaceholder) {
		t.Fatalf("남의 선점 leave 처방(%s): %s", why, g)
	}
	if h := f.holder(t, "o"); h != f.b1 {
		t.Fatalf("거절 뒤 선점이 %q 다", h)
	}
}

// 반납 사유가 안내 예시의 자리표시 그대로면(409 session_holds_claims 의 `fd pick --leave "…"`) 반납하지 않는다 - 판단 본문이 자리표시 하나로
// 남지 않는다(회수 입구와 같은 판정).
func TestLeaveRefusesThePlaceholderReason(t *testing.T) {
	f := newOwnerSvc(t)
	addItem(t, f.s, "p", "lv", nil, nil)
	if _, err := f.s.Pick(f.devA, PickInput{Project: "p", SessionID: f.a1, SessionCC: "cc-x", ItemID: "lv"}); err != nil {
		t.Fatal(err)
	}
	for _, r := range []string{"…", "<사유>"} {
		_, err := f.s.LeaveClaim(f.devA, LeaveInput{Project: "p", SessionID: f.a1, SessionCC: "cc-x", ItemID: "lv", Reason: r})
		var refused *RefusedError
		if !errors.As(err, &refused) {
			t.Fatalf("자리표시 사유 %q 의 leave = %v", r, err)
		}
	}
	if h := f.holder(t, "lv"); h != f.a1 {
		t.Fatalf("자리표시 사유 leave 뒤 선점이 %q 다", h)
	}
}
