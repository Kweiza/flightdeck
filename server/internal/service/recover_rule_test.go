package service

import (
	"bytes"
	"context"
	"errors"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/kweiza/flightdeck/internal/auth"
	"github.com/kweiza/flightdeck/internal/model"
	"github.com/kweiza/flightdeck/internal/store"
)

// 회수 셋(Reclaim · ReleaseLane · DropItem)의 한 규칙(recover.go 머리말)을 원장으로 잰다: 잠금 안 지금 주체 · 재생은 첫 응답의 대상 ·
// 폐기의 선점 시각 · 사유 다듬기 · 없는 줄 행 404 · 동시 회수.

// recoverRuleFixture 는 계정 셋(boss 관리자 · alice · bob 회원)과 그 기기의 세션 둘(sa - alice, sb - bob), sa 가 쥔 항목 x, 화면 세션
// 셋(ws-boss · ws-alice · ws-bob)이다.
type recoverRuleFixture struct {
	s      *Service
	st     *store.Store
	sa, sb string
}

func newRecoverRuleFixture(t *testing.T) recoverRuleFixture {
	t.Helper()
	s, st := newSvc(t)
	c := context.Background()
	if err := st.UpsertProject(c, model.Project{ID: "p", Path: "/p", DefaultBranch: "main"}); err != nil {
		t.Fatal(err)
	}
	for _, m := range []string{"m-a", "m-b"} {
		if err := st.UpsertMachine(c, model.Machine{ID: m, Hostname: "h-" + m}); err != nil {
			t.Fatal(err)
		}
	}
	rawExec(t, st,
		`INSERT INTO account(id, login, display_name, role, created_at) VALUES ('boss', 'boss', 'boss', 'admin', '2026-01-01T00:00:00.000000Z')`,
		`INSERT INTO account(id, login, display_name, role, created_at) VALUES ('alice', 'alice', 'alice', 'member', '2026-01-01T00:00:00.000000Z')`,
		`INSERT INTO account(id, login, display_name, role, created_at) VALUES ('bob', 'bob', 'bob', 'member', '2026-01-01T00:00:00.000000Z')`,
		`UPDATE machine SET account_id = 'alice', token_hash = 'th-a' WHERE id = 'm-a'`,
		`UPDATE machine SET account_id = 'bob', token_hash = 'th-b' WHERE id = 'm-b'`)
	for _, w := range []string{"boss", "alice", "bob"} {
		rawExec(t, st, `INSERT INTO web_session(id_hash, account_id, created_at, expires_at, last_seen_at)
			VALUES ('ws-`+w+`', '`+w+`', '2026-01-01T00:00:00.000000Z', '2099-01-01T00:00:00.000000Z', '2026-01-01T00:00:00.000000Z')`)
	}
	sa, _, err := st.OpenSession(c, "p", "m-a", "/wt-a", "cc-a", "a", time.Time{})
	if err != nil {
		t.Fatal(err)
	}
	sb, _, err := st.OpenSession(c, "p", "m-b", "/wt-b", "cc-b", "b", time.Time{})
	if err != nil {
		t.Fatal(err)
	}
	if err := st.AddItem(c, model.Item{Project: "p", ID: "x", Title: "t", Body: "b", CreatedAt: time.Now()}); err != nil {
		t.Fatal(err)
	}
	if _, err := st.ClaimItem(c, "p", "x", sa.ID, time.Time{}); err != nil {
		t.Fatal(err)
	}
	return recoverRuleFixture{s: s, st: st, sa: sa.ID, sb: sb.ID}
}

// webAs 는 화면 세션 ws-<id> 로 들어온 계정 id 의 주체다(게이트가 실은 요청 시점의 역할).
func webAs(id, role string) context.Context {
	return auth.WithPrincipal(context.Background(), auth.Principal{Kind: auth.KindWeb, AccountID: id, Role: role, WebSession: "ws-" + id})
}

// duringLockWait 는 전역 쓰기 잠금을 쥔 채 call 을 띄우고, call 이 그 잠금을 기다리기 시작하면(advisory 대기 하나) during(잠금 없이
// 바로 커밋되는 원장 문장 - 강등 · 로그아웃)을 친 뒤 잠금을 놓는다. call 의 잠금 밖 빠른 판정이 지난 뒤, 잠금 안 판정 앞에 끼는 자리다.
func duringLockWait(t *testing.T, st *store.Store, during func(), call func() error) error {
	t.Helper()
	held, release := make(chan struct{}), make(chan struct{})
	holder := make(chan error, 1)
	go func() {
		holder <- st.Tx(context.Background(), func(*store.Tx) error { close(held); <-release; return nil })
	}()
	<-held
	done := make(chan error, 1)
	go func() { done <- call() }()
	for deadline := time.Now().Add(3 * time.Second); ; {
		if countRows(t, st, `SELECT count(*) FROM pg_stat_activity
			WHERE datname = current_database() AND wait_event_type = 'Lock' AND wait_event = 'advisory'`) == 1 {
			break
		}
		if time.Now().After(deadline) {
			close(release)
			<-holder
			t.Fatalf("회수가 쓰기 잠금을 기다리지 않는다(먼저 끝났다: %v)", <-done)
		}
		time.Sleep(10 * time.Millisecond)
	}
	during()
	close(release)
	if err := <-holder; err != nil {
		t.Fatal(err)
	}
	return <-done
}

// recoverPaths 는 화면 회수 셋이다 - 같은 본 상태(f 의 지금)를 실은 요청 하나씩.
func recoverPaths(t *testing.T, f recoverRuleFixture) []struct {
	name string
	call func(c context.Context, key string) error
} {
	t.Helper()
	live := liveClaimAt(t, f.st, "p", "x")
	row, err := f.s.Land(ctx(), LandInput{Project: "p", SessionID: f.sa})
	if err != nil {
		t.Fatal(err)
	}
	yes := true
	return []struct {
		name string
		call func(c context.Context, key string) error
	}{
		{"선점 회수", func(c context.Context, key string) error {
			_, err := f.s.Reclaim(c, ReclaimInput{Project: "p", ItemID: "x", Reason: "무신호 20시간", ExpectedHolder: strp(f.sa),
				ExpectedSince: &live.At, Idem: recoverIdem(key)})
			return err
		}},
		{"줄 회수", func(c context.Context, key string) error {
			_, err := f.s.ReleaseLane(c, LaneReleaseInput{Project: "p", RowID: row.RowID, Reason: "8시간째 신호가 없다",
				ExpectedSession: strp(f.sa), ExpectedHeld: &yes, Idem: recoverIdem(key)})
			return err
		}},
		{"폐기", func(c context.Context, key string) error {
			_, err := f.s.DropItem(c, DropInput{Project: "p", ItemID: "x", Reason: "필요 없어졌다", ExpectedState: "claimed",
				ExpectedHolder: f.sa, ExpectedSince: &live.At, Idem: recoverIdem(key)})
			return err
		}},
	}
}

// TestRecoverSetRechecksTheActorInsideTheLock - 잠금 밖 빠른 판정을 지난 회수가 잠금을 기다리는 사이 강등되면 403, 로그아웃되면 401 이고
// 아무것도 안 쓴다(셋 다). 요청 시점의 주체로 판정하면 강등된 회원이 남의 선점 · 줄 행 · 항목을 푼다.
func TestRecoverSetRechecksTheActorInsideTheLock(t *testing.T) {
	cuts := []struct {
		name  string
		stmt  string
		check func(error) bool
		want  string
	}{
		{"강등", `UPDATE account SET role = 'member' WHERE id = 'boss'`,
			func(err error) bool { var f *ReclaimForbiddenError; return errors.As(err, &f) }, "403 ReclaimForbiddenError"},
		{"로그아웃", `DELETE FROM web_session WHERE id_hash = 'ws-boss'`,
			func(err error) bool { return errors.Is(err, auth.ErrActorGone) }, "401 auth.ErrActorGone"},
	}
	for _, cut := range cuts {
		for i := 0; i < 3; i++ {
			f := newRecoverRuleFixture(t)
			path := recoverPaths(t, f)[i]
			t.Run(path.name+"/"+cut.name, func(t *testing.T) {
				before := ledgerPrint(t, f.st)
				err := duringLockWait(t, f.st, func() { rawExec(t, f.st, cut.stmt) },
					func() error { return path.call(webAs("boss", auth.RoleAdmin), "k-boss") })
				if !cut.check(err) {
					t.Fatalf("잠금을 기다리는 사이 %s = %v, 바라는 것 %s", cut.name, err, cut.want)
				}
				if after := ledgerPrint(t, f.st); after != before {
					t.Errorf("거절이 원장을 바꿨다: %v → %v", before, after)
				}
				if n := countRows(t, f.st, `SELECT count(*) FROM idempotency`); n != 0 {
					t.Errorf("거절이 멱등 기록 %d건을 남겼다", n)
				}
			})
		}
	}
}

// TestRecoverReplayJudgesTheFirstTarget - 같은 키의 재시도는 첫 응답의 대상(처음 회수한 점유자 · 행의 세션)으로 판정해 재생한다. A 회수 →
// B 가 다시 잡음 → A 같은 키는 첫 200 이다(새 점유자로 판정하면 alice 에게 bob 의 선점이라 403). 강등 뒤의 같은 키는 403 이다(재생도 지금
// 주체로 판정한다).
func TestRecoverReplayJudgesTheFirstTarget(t *testing.T) {
	t.Run("선점 회수", func(t *testing.T) {
		f := newRecoverRuleFixture(t)
		live := liveClaimAt(t, f.st, "p", "x")
		in := ReclaimInput{Project: "p", ItemID: "x", Reason: "무신호 20시간", ExpectedHolder: strp(f.sa), ExpectedSince: &live.At,
			Idem: recoverIdem("k1")}
		alice := webAs("alice", auth.RoleMember)
		first, err := f.s.Reclaim(alice, in)
		if err != nil || first.Replayed || first.Result.Holder != f.sa {
			t.Fatalf("첫 회수 = %+v %v", first, err)
		}
		if _, err := f.st.ClaimItem(ctx(), "p", "x", f.sb, time.Time{}); err != nil {
			t.Fatal(err)
		}
		before := ledgerPrint(t, f.st)
		again, err := f.s.Reclaim(alice, in)
		if err != nil || !again.Replayed || !bytes.Equal(again.Body, first.Body) || again.Status != http.StatusOK {
			t.Fatalf("B 가 다시 잡은 뒤 A 의 같은 키 = %+v %v, 바라는 것 첫 200 재생", again, err)
		}
		if after := ledgerPrint(t, f.st); after != before {
			t.Errorf("재생이 원장을 바꿨다: %v → %v", before, after)
		}
		if c := liveClaimAt(t, f.st, "p", "x"); c.SessionID != f.sb {
			t.Errorf("재생이 B 의 새 선점을 건드렸다: %+v", c)
		}
	})
	t.Run("줄 회수", func(t *testing.T) {
		f := newRecoverRuleFixture(t)
		row, err := f.s.Land(ctx(), LandInput{Project: "p", SessionID: f.sa})
		if err != nil {
			t.Fatal(err)
		}
		yes := true
		in := LaneReleaseInput{Project: "p", RowID: row.RowID, Reason: "8시간째 신호가 없다", ExpectedSession: strp(f.sa), ExpectedHeld: &yes,
			Idem: recoverIdem("k1")}
		alice := webAs("alice", auth.RoleMember)
		first, err := f.s.ReleaseLane(alice, in)
		if err != nil || first.Replayed || first.Result.SessionID != f.sa {
			t.Fatalf("첫 회수 = %+v %v", first, err)
		}
		if _, err := f.s.Land(ctx(), LandInput{Project: "p", SessionID: f.sb}); err != nil {
			t.Fatal(err)
		}
		before := ledgerPrint(t, f.st)
		// 행은 이미 빠졌다(없는 줄 행은 404) - 같은 키는 그보다 앞서 첫 응답이다.
		again, err := f.s.ReleaseLane(alice, in)
		if err != nil || !again.Replayed || !bytes.Equal(again.Body, first.Body) {
			t.Fatalf("B 가 줄에 선 뒤 A 의 같은 키 = %+v %v, 바라는 것 첫 200 재생", again, err)
		}
		if after := ledgerPrint(t, f.st); after != before {
			t.Errorf("재생이 원장을 바꿨다: %v → %v", before, after)
		}
	})
	t.Run("강등 뒤 같은 키", func(t *testing.T) {
		f := newRecoverRuleFixture(t)
		live := liveClaimAt(t, f.st, "p", "x")
		in := ReclaimInput{Project: "p", ItemID: "x", Reason: "무신호 20시간", ExpectedHolder: strp(f.sa), ExpectedSince: &live.At,
			Idem: recoverIdem("k1")}
		boss := webAs("boss", auth.RoleAdmin)
		if _, err := f.s.Reclaim(boss, in); err != nil {
			t.Fatal(err)
		}
		rawExec(t, f.st, `UPDATE account SET role = 'member' WHERE id = 'boss'`)
		before := ledgerPrint(t, f.st)
		var forbidden *ReclaimForbiddenError
		if _, err := f.s.Reclaim(boss, in); !errors.As(err, &forbidden) {
			t.Fatalf("강등 뒤 같은 키 = %v, 바라는 것 403(재생도 지금 주체로 판정)", err)
		}
		if after := ledgerPrint(t, f.st); after != before {
			t.Errorf("거절이 원장을 바꿨다: %v → %v", before, after)
		}
	})
}

// TestDropRefusesTheSameSessionsNewClaim - 폐기는 본 선점의 시각도 맞댄다: 같은 세션이 놓았다 다시 잡았으면(점유자는 같다) 409 이고 지금
// 선점 시각을 낸다. 점유자만 맞대면 사람이 판정하지 않은 새 선점을 닫는다.
func TestDropRefusesTheSameSessionsNewClaim(t *testing.T) {
	f := newRecoverRuleFixture(t)
	old := liveClaimAt(t, f.st, "p", "x")
	if err := f.st.Tx(ctx(), func(tx *store.Tx) error { return tx.ForceReleaseClaim("p", "x", "놓음") }); err != nil {
		t.Fatal(err)
	}
	if _, err := f.st.ClaimItem(ctx(), "p", "x", f.sa, time.Time{}); err != nil {
		t.Fatal(err)
	}
	now := liveClaimAt(t, f.st, "p", "x")
	if now.At.Equal(old.At) {
		t.Fatalf("픽스처: 다시 잡은 선점 시각이 같다(%v)", now.At)
	}
	before := ledgerPrint(t, f.st)
	_, err := f.s.DropItem(ctx(), DropInput{Project: "p", ItemID: "x", Reason: "필요 없어졌다", ExpectedState: "claimed", ExpectedHolder: f.sa,
		ExpectedSince: &old.At, Idem: recoverIdem("k1")})
	var conflict *RecoverConflictError
	if !errors.As(err, &conflict) || conflict.Code != CodeItemChanged {
		t.Fatalf("다시 잡은 선점의 폐기 = %v, 바라는 것 409 %s", err, CodeItemChanged)
	}
	if got, _ := conflict.Current.(DropNow); got.Holder != f.sa || got.Since == nil || !got.Since.Equal(now.At) {
		t.Errorf("current = %#v, 바라는 것 지금 선점(%s @ %v)", conflict.Current, f.sa, now.At)
	}
	if after := ledgerPrint(t, f.st); after != before {
		t.Errorf("거절이 원장을 바꿨다: %v → %v", before, after)
	}
	// 반쪽(점유자만 · 시각만)은 읽기 전 400 이다.
	var bad *RecoverBadRequestError
	if _, err := f.s.DropItem(ctx(), DropInput{Project: "p", ItemID: "x", Reason: "필요 없어졌다", ExpectedState: "claimed",
		ExpectedHolder: f.sa}); !errors.As(err, &bad) || bad.Code != CodeExpectedMissing {
		t.Fatalf("시각 없는 점유자 = %v, 바라는 것 400 %s", err, CodeExpectedMissing)
	}
	if _, err := f.s.DropItem(ctx(), DropInput{Project: "p", ItemID: "x", Reason: "필요 없어졌다", ExpectedState: "open",
		ExpectedSince: &now.At}); !errors.As(err, &bad) || bad.Code != CodeExpectedMissing {
		t.Fatalf("점유자 없는 시각 = %v, 바라는 것 400 %s", err, CodeExpectedMissing)
	}
}

// TestDropJudgmentNamesTheStateAndHolderInsideTheLock - 폐기 판단 본문은 잠금 안에서 읽은 그때 상태와 함께 닫은 선점(점유자 · 선점 시각)을
// 싣는다.
func TestDropJudgmentNamesTheStateAndHolderInsideTheLock(t *testing.T) {
	f := newRecoverRuleFixture(t)
	live := liveClaimAt(t, f.st, "p", "x")
	out, err := f.s.DropItem(ctx(), DropInput{Project: "p", ItemID: "x", Reason: "필요 없어졌다", ExpectedState: "claimed",
		ExpectedHolder: f.sa, ExpectedSince: &live.At})
	if err != nil {
		t.Fatal(err)
	}
	j, err := f.st.GetJudgment(ctx(), out.Result.JudgmentID)
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"그때 상태: claimed", "점유자 " + f.sa, live.At.Format(time.RFC3339Nano)} {
		if !strings.Contains(j.Body, want) {
			t.Errorf("폐기 본문에 %q 가 없다:\n%s", want, j.Body)
		}
	}
}

// TestDropOfAnUnclaimedCardIsOpenToMembers - 아무도 안 쥔 카드의 폐기는 화면 쓰기를 지난 구성원 누구나다(옛 대시보드 폐기와 같은 규칙 -
// 회수 판정의 대상 세션이 없다). 남이 담당한 카드여도 그렇다. 담당자 축으로 좁히지 않는다.
func TestDropOfAnUnclaimedCardIsOpenToMembers(t *testing.T) {
	f := newRecoverRuleFixture(t)
	if err := f.st.AddItem(ctx(), model.Item{Project: "p", ID: "y", Title: "t", Body: "b", CreatedAt: time.Now()}); err != nil {
		t.Fatal(err)
	}
	rawExec(t, f.st, `UPDATE item SET assignee = 'alice' WHERE project = 'p' AND id = 'y'`)
	out, err := f.s.DropItem(webAs("bob", auth.RoleMember), DropInput{Project: "p", ItemID: "y", Reason: "필요 없어졌다", ExpectedState: "open"})
	if err != nil || out.Result.Holder != "" {
		t.Fatalf("회원의 빈 카드 폐기 = %+v %v, 바라는 것 200", out, err)
	}
	// 쥔 카드는 회수 판정이다 - 다른 계정 세션의 선점을 닫는 회원은 403.
	live := liveClaimAt(t, f.st, "p", "x")
	var forbidden *ReclaimForbiddenError
	if _, err := f.s.DropItem(webAs("bob", auth.RoleMember), DropInput{Project: "p", ItemID: "x", Reason: "필요 없어졌다",
		ExpectedState: "claimed", ExpectedHolder: f.sa, ExpectedSince: &live.At}); !errors.As(err, &forbidden) {
		t.Fatalf("남의 선점이 있는 카드의 폐기 = %v, 바라는 것 403", err)
	}
}

// TestRecoverReasonIsTrimmedOnceAtTheDoor - 사유는 입구에서 한 번 다듬고 그 값으로 검사 · 저장한다(공백 덧댄 사유가 원장에 그대로 남지
// 않는다). 원문 바이트 상한은 다듬기 전에 잰다 - 화면 · REST 같은 본체.
func TestRecoverReasonIsTrimmedOnceAtTheDoor(t *testing.T) {
	const reason = "무신호 20시간"
	padded := "  \n" + reason + "\t  "
	t.Run("선점 회수", func(t *testing.T) {
		f := newRecoverRuleFixture(t)
		live := liveClaimAt(t, f.st, "p", "x")
		out, err := f.s.Reclaim(ctx(), ReclaimInput{Project: "p", ItemID: "x", Reason: padded, ExpectedHolder: strp(f.sa),
			ExpectedSince: &live.At})
		if err != nil {
			t.Fatal(err)
		}
		if n := countRows(t, f.st, `SELECT count(*) FROM claim WHERE item_id = 'x' AND force_reason = $1`, reason); n != 1 {
			t.Errorf("force_reason 이 다듬은 사유가 아니다(%d건)", n)
		}
		j, err := f.st.GetJudgment(ctx(), out.Result.JudgmentID)
		if err != nil || !strings.Contains(j.Body, "\n사유: "+reason+"\n") {
			t.Errorf("판단 본문의 사유가 다듬은 값이 아니다: %q %v", j.Body, err)
		}
	})
	t.Run("줄 회수", func(t *testing.T) {
		f := newRecoverRuleFixture(t)
		row, err := f.s.Land(ctx(), LandInput{Project: "p", SessionID: f.sa})
		if err != nil {
			t.Fatal(err)
		}
		out, err := f.s.ReleaseLaneRow(ctx(), "p", row.RowID, "사람", padded)
		if err != nil {
			t.Fatal(err)
		}
		j, err := f.st.GetJudgment(ctx(), out.JudgmentID)
		if err != nil || !strings.Contains(j.Body, reason) || strings.Contains(j.Body, padded) {
			t.Errorf("판단 본문의 사유가 다듬은 값이 아니다: %q %v", j.Body, err)
		}
	})
	t.Run("폐기", func(t *testing.T) {
		f := newRecoverRuleFixture(t)
		live := liveClaimAt(t, f.st, "p", "x")
		if _, err := f.s.DropItem(ctx(), DropInput{Project: "p", ItemID: "x", Reason: padded, ExpectedState: "claimed", ExpectedHolder: f.sa,
			ExpectedSince: &live.At}); err != nil {
			t.Fatal(err)
		}
		if it, _ := f.st.GetItem(ctx(), "p", "x"); it.CloseReason != reason {
			t.Errorf("close_reason = %q, 바라는 것 다듬은 %q", it.CloseReason, reason)
		}
		if n := countRows(t, f.st, `SELECT count(*) FROM claim WHERE item_id = 'x' AND force_reason = $1`, reason); n != 1 {
			t.Errorf("함께 닫은 선점의 force_reason 이 다듬은 사유가 아니다(%d건)", n)
		}
	})
	t.Run("원문 바이트 상한", func(t *testing.T) {
		f := newRecoverRuleFixture(t)
		before := ledgerPrint(t, f.st)
		huge := strings.Repeat(" ", RecoverReasonMaxBytes) + reason // 다듬으면 짧지만 원문이 상한을 넘는다
		var bad *RecoverBadRequestError
		if _, err := f.s.ReclaimClaim(ctx(), "p", "x", "사람", huge); !errors.As(err, &bad) || bad.Code != CodeReasonLong {
			t.Fatalf("REST 회수의 큰 원문 = %v, 바라는 것 400 %s", err, CodeReasonLong)
		}
		if _, err := f.s.DropItem(ctx(), DropInput{Project: "p", ItemID: "x", Reason: huge, ExpectedState: "open"}); !errors.As(err, &bad) ||
			bad.Code != CodeReasonLong {
			t.Fatalf("폐기의 큰 원문 = %v, 바라는 것 400 %s", err, CodeReasonLong)
		}
		if after := ledgerPrint(t, f.st); after != before {
			t.Errorf("거절이 원장을 바꿨다: %v → %v", before, after)
		}
	})
}

// TestLaneReleaseOfAMissingRowIsNotFound - 명시한 줄 행이 줄에 없으면(이미 빠졌거나 다른 프로젝트의 번호) 화면 · REST 모두 404 이고 원장
// 변화 0 이다(시도 예약 · 실패 이벤트도 없다).
func TestLaneReleaseOfAMissingRowIsNotFound(t *testing.T) {
	f := newRecoverRuleFixture(t)
	no := false
	before := ledgerPrint(t, f.st)
	for name, call := range map[string]func() error{
		"화면": func() error {
			_, err := f.s.ReleaseLane(ctx(), LaneReleaseInput{Project: "p", RowID: 999, Reason: "8시간째 신호가 없다",
				ExpectedSession: strp(f.sa), ExpectedHeld: &no, Idem: recoverIdem("k-gone")})
			return err
		},
		"REST": func() error {
			_, err := f.s.ReleaseLaneRow(ctx(), "p", 999, "사람", "8시간째 신호가 없다")
			return err
		},
	} {
		var nf *store.NotFoundError
		if err := call(); !errors.As(err, &nf) || nf.Kind != store.NFLiveLandingRow {
			t.Fatalf("%s: 없는 줄 행 = %v, 바라는 것 404 %s", name, err, store.NFLiveLandingRow)
		}
	}
	if after := ledgerPrint(t, f.st); after != before {
		t.Errorf("없는 줄 행의 거절이 원장을 바꿨다: %v → %v", before, after)
	}
}

// TestConcurrentRecoversOfOneTarget - 같은 본 상태를 실은 다른 키의 회수 둘이 겹치면 하나만 서고(200) 하나는 409 다. 판단 · 멱등 성공
// 기록은 각 하나다(선점 회수 · 폐기). 회수 뒤 다른 키 · 같은 본 상태는 409 다.
func TestConcurrentRecoversOfOneTarget(t *testing.T) {
	for _, name := range []string{"선점 회수", "폐기"} {
		t.Run(name, func(t *testing.T) {
			f := newRecoverRuleFixture(t)
			live := liveClaimAt(t, f.st, "p", "x")
			call := func(key string) error {
				if name == "폐기" {
					_, err := f.s.DropItem(ctx(), DropInput{Project: "p", ItemID: "x", Reason: "필요 없어졌다", ExpectedState: "claimed",
						ExpectedHolder: f.sa, ExpectedSince: &live.At, Idem: recoverIdem(key)})
					return err
				}
				_, err := f.s.Reclaim(ctx(), ReclaimInput{Project: "p", ItemID: "x", Reason: "무신호 20시간", ExpectedHolder: strp(f.sa),
					ExpectedSince: &live.At, Idem: recoverIdem(key)})
				return err
			}
			judgments := countRows(t, f.st, `SELECT count(*) FROM judgment`)
			var wg sync.WaitGroup
			start := make(chan struct{})
			errs := make([]error, 2)
			for i := range errs {
				wg.Add(1)
				go func(i int) {
					defer wg.Done()
					<-start
					errs[i] = call([]string{"k-a", "k-b"}[i])
				}(i)
			}
			close(start)
			wg.Wait()
			ok, conflicts := 0, 0
			for _, err := range errs {
				var conflict *RecoverConflictError
				switch {
				case err == nil:
					ok++
				case errors.As(err, &conflict):
					conflicts++
				default:
					t.Errorf("겹친 회수의 다른 오류: %v", err)
				}
			}
			if ok != 1 || conflicts != 1 {
				t.Fatalf("겹친 회수 둘 = 성공 %d · 409 %d (%v), 바라는 것 1 · 1", ok, conflicts, errs)
			}
			if n := countRows(t, f.st, `SELECT count(*) FROM judgment`) - judgments; n != 1 {
				t.Errorf("판단 %d건, 바라는 것 1", n)
			}
			if n := countRows(t, f.st, `SELECT count(*) FROM idempotency`); n != 1 {
				t.Errorf("멱등 기록 %d건, 바라는 것 1(성공 하나)", n)
			}
			// 회수 뒤 다른 키 · 같은 본 상태 - 첫 응답의 재생이 아니라 「바뀌었다」다.
			var conflict *RecoverConflictError
			if err := call("k-c"); !errors.As(err, &conflict) {
				t.Fatalf("회수 뒤 다른 키 = %v, 바라는 것 409", err)
			}
		})
	}
}
