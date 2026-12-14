package service

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/kweiza/flightdeck/internal/auth"
	"github.com/kweiza/flightdeck/internal/judge"
	"github.com/kweiza/flightdeck/internal/model"
	"github.com/kweiza/flightdeck/internal/store"
)

// 넘겨받기(Take): 같은 창의 다음 방문 대화가 앞 방문 대화의 선점 하나를 넘겨받는다. 한 쓰기 Tx 에서 요청 쪽 → 쥔 선점 → 쥔 쪽 판정 → 회수
// 인가 → 반납 · 판단 · 성공 사건 → 일반 새 선점 관문을 잰다. 어디서 거절돼도 원장 변화가 0 이고(선점 · 판단 · 성공 사건 · item.claim),
// 거절은 Tx 밖 item.claim.fail{take:true} 하나로만 센다.

const takeWinID = "w00000000000000bb"

// takeFix 는 창 takeWinID 에서 대화 cc-h 가 항목 t 를 쥐고, 같은 창의 /clear 로 대화 cc-r 이 들어온 상태다(넘겨받기 적격).
type takeFix struct {
	ownerSvc
	h, r string             // 쥔 카드 · 요청 카드(같은 기기 m-a, 같은 창, 다른 대화)
	win  store.LaunchWindow // 그 창의 좌표 · 증표
}

// launch 는 주체 c 의 기기로 대화 cc 를 창 takeWinID 에 띄운다(cred 가 비면 첫 띄움).
func (f ownerSvc) launch(t *testing.T, c context.Context, cc, cred string) SessionResult {
	t.Helper()
	yes := true
	res, err := f.s.OpenSession(c, OpenSessionInput{Project: "p", ProjectPath: f.repo, MachineID: "claimed", Hostname: "h", Worktree: f.repo,
		CCSessionID: cc, Harness: model.HarnessClaude, Attended: &yes, Window: takeWinID, WindowCred: cred})
	if err != nil {
		t.Fatal(err)
	}
	return res
}

func newTakeFix(t *testing.T) takeFix {
	t.Helper()
	f := takeFix{ownerSvc: newOwnerSvc(t)}
	addItem(t, f.s, "p", "t", nil, nil)
	h := f.launch(t, f.devA, "cc-h", "")
	f.h = h.Session.ID
	f.win = store.LaunchWindow{Window: takeWinID, Cred: h.WindowCred}
	if res, err := f.s.Pick(f.devA, PickInput{Project: "p", SessionID: f.h, SessionCC: "cc-h", ItemID: "t"}); err != nil || res.Mode != PickClaimed {
		t.Fatalf("H 의 선점: %+v %v", res.Mode, err)
	}
	f.r = f.launch(t, f.devA, "cc-r", h.WindowCred).Session.ID
	return f
}

// take 는 요청이 그 창의 지금 방문 순번을 댄 넘겨받기다(제 방문 파일을 읽은 클라이언트) - 요청이 댄 방문이 지금 방문이 아닌 갈래(A7)는
// takeAt 으로 따로 잰다(TestTakeRefusesAStaleVisit).
func (f takeFix) take(c context.Context, sess, cc, item string, w store.LaunchWindow) (PickResult, error) {
	return f.takeAt(c, sess, cc, item, w, f.visitNow(w.Window))
}

func (f takeFix) takeAt(c context.Context, sess, cc, item string, w store.LaunchWindow, visit int64) (PickResult, error) {
	return f.s.Take(c, TakeInput{Project: "p", SessionID: sess, SessionCC: cc, ItemID: item, Window: w, Visit: visit})
}

// visitNow 는 창 win 의 지금(가장 늦은) 방문 순번이다. 창에 방문이 없으면 1 이다(꼴은 맞고 어느 방문도 아닌 값).
func (f takeFix) visitNow(win string) int64 {
	var n int64
	if err := f.st.DB().QueryRow(`SELECT COALESCE(max(entered_seq), 1) FROM conversation_visit WHERE window_id = $1`, win).Scan(&n); err != nil {
		return 1
	}
	return n
}

// takeLedger 는 항목 하나의 넘겨받기 자국이다: 지금 쥔 카드 · 반납 사유 · 판단 · 성공 사건 · item.claim · 넘겨받기 실패 계측, 그리고 실패
// 계측 밖 사건 전부(others - 되감긴 Tx 의 예약 사건이 흘렀나).
type takeLedger struct {
	holder, force                              string
	judgments, takes, claims, takeFail, others int
}

func (f takeFix) ledgerOf(t *testing.T, item string) takeLedger {
	t.Helper()
	ev := func(kind, extra string) int {
		return countRows(t, f.st, `SELECT count(*) FROM event WHERE kind = $1 AND payload::jsonb->>'item' = $2`+extra, kind, item)
	}
	var l takeLedger
	if err := f.st.DB().QueryRow(`SELECT CASE WHEN released_at IS NULL THEN session_id ELSE '' END, COALESCE(force_reason, '')
		FROM claim WHERE project = 'p' AND item_id = $1`, item).Scan(&l.holder, &l.force); err != nil && !strings.Contains(err.Error(), "no rows") {
		t.Fatal(err)
	}
	l.judgments = countRows(t, f.st, `SELECT count(*) FROM judgment_link WHERE target_kind = 'item' AND target_id = $1`, item)
	l.takes = ev("claim.reclaim", ` AND payload::jsonb->>'via' = 'take'`)
	l.claims = ev("item.claim", "")
	l.takeFail = ev("item.claim.fail", ` AND payload::jsonb->>'take' = 'true'`)
	l.others = countRows(t, f.st, `SELECT count(*) FROM event WHERE kind NOT LIKE '%.fail'`)
	return l
}

// refusedWhy 는 err 가 넘겨받기 거절이면 그 사유 코드다.
func refusedWhy(err error) string {
	var r *TakeRefusedError
	if errors.As(err, &r) {
		return r.Why
	}
	return ""
}

// 성공: 앞 선점이 반납되고 요청 카드가 쥔다. 판단 하나 · 성공 사건 하나(업무 Tx 안, tx:committed) · item.claim 하나, 응답은 taken_from 을
// 싣고, 선점 이력은 쥔 카드에서 닫혀 요청 카드에서 열린다.
func TestTakeHandsTheClaimToTheNextVisitInTheSameWindow(t *testing.T) {
	f := newTakeFix(t)
	before := f.ledgerOf(t, "t")
	during := time.Now().UTC()
	res, err := f.take(f.devA, f.r, "cc-r", "t", f.win)
	if err != nil {
		t.Fatal(err)
	}
	after := time.Now().UTC()
	if res.Mode != PickClaimed || res.TakenFrom.Card != f.h || res.TakenFrom.HolderCCTail != "cc-h" {
		t.Fatalf("응답 = mode %s taken_from %+v", res.Mode, res.TakenFrom)
	}
	got := f.ledgerOf(t, "t")
	if got.holder != f.r || got.judgments != before.judgments+1 || got.takes != 1 || got.claims != before.claims+1 || got.takeFail != 0 {
		t.Fatalf("성공 자국 %+v(앞 %+v)", got, before)
	}
	if n := countRows(t, f.st, `SELECT count(*) FROM event WHERE kind = 'claim.reclaim' AND project = 'p' AND session_id = $1
		AND payload::jsonb->>'tx' = 'committed' AND payload::jsonb->>'holder' = $2`, f.r, f.h); n != 1 {
		t.Fatalf("성공 사건(프로젝트 · 요청 카드 · 쥔 카드 · tx:committed) %d 행", n)
	}
	if n := countRows(t, f.st, `SELECT count(*) FROM judgment j JOIN judgment_link l ON l.judgment_id = j.id
		WHERE l.target_id = 't' AND j.title LIKE '선점 인수(take)%'`); n != 1 {
		t.Fatalf("넘겨받기 판단 %d 행", n)
	}
	if h, err := f.st.ClaimHolderAt(context.Background(), "p", "t", during); err != nil || h != f.h {
		t.Fatalf("넘겨받기 전 점유자 = %q %v", h, err)
	}
	if h, err := f.st.ClaimHolderAt(context.Background(), "p", "t", after); err != nil || h != f.r {
		t.Fatalf("넘겨받기 뒤 점유자 = %q %v", h, err)
	}
	// 같은 요청을 다시 보내면 제 선점의 재개다(쓰기 0).
	again, err := f.take(f.devA, f.r, "cc-r", "t", f.win)
	if err != nil || again.Mode != PickResumed || again.TakenFrom.Card != "" {
		t.Fatalf("다시 = %s %+v %v", again.Mode, again.TakenFrom, err)
	}
	if l := f.ledgerOf(t, "t"); l.takes != 1 || l.judgments != got.judgments {
		t.Fatalf("재개가 썼다 %+v", l)
	}
}

// assertUntouched 는 거절 뒤 원장이 앞과 같고 넘겨받기 실패 계측만 하나 늘었는지(counted) 잰다.
func (f takeFix) assertUntouched(t *testing.T, before takeLedger, counted bool) {
	t.Helper()
	f.assertUntouchedItem(t, "t", before, counted)
}

// assertUntouchedItem 은 항목 item 에 대해 assertUntouched 와 같다.
func (f takeFix) assertUntouchedItem(t *testing.T, item string, before takeLedger, counted bool) {
	t.Helper()
	got := f.ledgerOf(t, item)
	want := before
	if counted {
		want.takeFail++
	}
	if got != want {
		t.Fatalf("거절 뒤 자국 %+v - 기대 %+v(선점 · 판단 · 성공 사건 · item.claim 그대로, 실패 계측 %v)", got, want, counted)
	}
}

// 창 · 방문 줄의 거절: 원 선점 그대로, 판단 · 성공 사건 · item.claim 0, item.claim.fail{take:true, why} 정확히 하나.
func TestTakeRefusalsLeaveTheLedgerAsItWas(t *testing.T) {
	cases := map[string]struct {
		prep func(t *testing.T, f *takeFix) (context.Context, string, string, store.LaunchWindow)
		why  string
	}{
		"창 없음": {func(t *testing.T, f *takeFix) (context.Context, string, string, store.LaunchWindow) {
			return f.devA, f.r, "cc-r", store.LaunchWindow{}
		}, judge.TakeNoWindow},
		"증표 틀림": {func(t *testing.T, f *takeFix) (context.Context, string, string, store.LaunchWindow) {
			bad, err := auth.NewToken(auth.WindowCred)
			if err != nil {
				t.Fatal(err)
			}
			return f.devA, f.r, "cc-r", store.LaunchWindow{Window: takeWinID, Cred: bad}
		}, judge.TakeWindowUnproven},
		"지난 방문": {func(t *testing.T, f *takeFix) (context.Context, string, string, store.LaunchWindow) {
			f.launch(t, f.devA, "cc-r2", f.win.Cred)
			return f.devA, f.r, "cc-r", f.win
		}, judge.TakeNotCurrent},
		"쥔 대화를 옛 훅으로 다시 띄움": {func(t *testing.T, f *takeFix) (context.Context, string, string, store.LaunchWindow) {
			// 창 좌표 없는 띄움(옛 훅) - H 의 최신 방문이 증명 안 된 방문이다.
			yes := true
			if _, err := f.s.OpenSession(f.devA, OpenSessionInput{Project: "p", ProjectPath: f.repo, MachineID: "claimed", Hostname: "h",
				Worktree: f.repo, CCSessionID: "cc-h", Harness: model.HarnessClaude, Attended: &yes}); err != nil {
				t.Fatal(err)
			}
			return f.devA, f.r, "cc-r", f.win
		}, judge.TakeHolderRelaunched},
		"대화를 안 밝힘": {func(t *testing.T, f *takeFix) (context.Context, string, string, store.LaunchWindow) {
			return f.devA, f.r, "", f.win
		}, judge.TakeUndisclosed},
		"/clear 전 대화": {func(t *testing.T, f *takeFix) (context.Context, string, string, store.LaunchWindow) {
			return f.devA, f.r, "cc-old", f.win
		}, judge.TakePast},
		"쥔 대화가 다른 창에 열림": {func(t *testing.T, f *takeFix) (context.Context, string, string, store.LaunchWindow) {
			// H 가 다른 창(창 B)에서 재개된다 - H 의 최신 방문이 창 B 다.
			yes := true
			if _, err := f.s.OpenSession(f.devA, OpenSessionInput{Project: "p", ProjectPath: f.repo, MachineID: "claimed", Hostname: "h",
				Worktree: f.repo, CCSessionID: "cc-h", Harness: model.HarnessClaude, Attended: &yes, Window: "w00000000000000cc"}); err != nil {
				t.Fatal(err)
			}
			return f.devA, f.r, "cc-r", f.win
		}, judge.TakeOtherWindow},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			f := newTakeFix(t)
			c2, sess, cc, w := c.prep(t, &f)
			before := f.ledgerOf(t, "t")
			_, err := f.take(c2, sess, cc, "t", w)
			if why := refusedWhy(err); why != c.why {
				t.Fatalf("사유 %q(%v) - 기대 %q", why, err, c.why)
			}
			f.assertUntouched(t, before, true)
			if n := countRows(t, f.st, `SELECT count(*) FROM event WHERE kind = 'item.claim.fail' AND payload::jsonb->>'why' = $1`, c.why); n != 1 {
				t.Fatalf("why %s 의 실패 계측 %d", c.why, n)
			}
		})
	}
}

// 다른 계정 · 다른 기기 · 공용 토큰 · 철회 토큰의 넘겨받기는 거절이고 원장 변화가 0 이다. 같은 대화 글(cc-r)을 실어도 같은 주인이 아니다.
func TestTakeRefusesOtherPrincipalsWithoutWriting(t *testing.T) {
	f := newTakeFix(t)
	shared := auth.WithPrincipal(context.Background(), auth.Principal{Kind: auth.KindShared, Role: auth.RoleAdmin})
	// 남의 기기 카드를 부르면 세션 인가(다른 세션 쓰기와 같은 관문)가 먼저 403 이다 - 원장 변화도 실패 계측도 0.
	for name, c := range map[string]context.Context{"같은 계정의 다른 기기": f.devA2, "다른 계정 · 다른 기기": f.devB} {
		t.Run(name, func(t *testing.T) {
			before := f.ledgerOf(t, "t")
			_, err := f.take(c, f.r, "cc-r", "t", f.win)
			var forbidden *SessionForbiddenError
			if !errors.As(err, &forbidden) {
				t.Fatalf("남의 기기 카드 = %v - 403 이어야 한다", err)
			}
			f.assertUntouched(t, before, false)
		})
	}
	for name, c := range map[string]struct {
		ctx      context.Context
		why      string
		sess, cc string
	}{
		"공용 토큰": {shared, judge.TakeNotDevice, f.r, "cc-r"},
		// 다른 계정 기기가 제 카드로 남의 창 좌표 · 증표를 실으면 그 기기에는 그 창이 없다.
		"다른 계정 기기가 제 카드로": {f.devB, judge.TakeNoWindow, f.b1, "cc-x"},
	} {
		t.Run(name, func(t *testing.T) {
			before := f.ledgerOf(t, "t")
			_, err := f.take(c.ctx, c.sess, c.cc, "t", f.win)
			if why := refusedWhy(err); why != c.why {
				t.Fatalf("사유 %q(%v) - 기대 %q", why, err, c.why)
			}
			f.assertUntouched(t, before, true)
		})
	}
	t.Run("철회 토큰", func(t *testing.T) {
		before := f.ledgerOf(t, "t")
		rawExec(t, f.st, `UPDATE machine SET token_hash = 'th-rotated' WHERE id = 'm-a'`)
		defer rawExec(t, f.st, `UPDATE machine SET token_hash = 'th-m-a' WHERE id = 'm-a'`)
		_, err := f.take(f.devA, f.r, "cc-r", "t", f.win)
		if !errors.Is(err, auth.ErrActorGone) {
			t.Fatalf("철회 토큰 = %v - 401(사라진 자격증명)이어야 한다", err)
		}
		f.assertUntouched(t, before, false) // 인증 실패는 시도가 아니다
	})
}

// 순서: 요청 쪽을 쥔 선점보다 먼저 잰다 - 빈 항목이어도 남의 기기 · 증표 틀림 · 범위 밖은 그 사유로 거절이고, 정상 빈 항목은 nothing_to_take
// (쓰기 0). 없는 요청 카드 · 항목은 404 이고 실패 계측도 없다.
func TestTakeChecksTheRequesterBeforeTheClaim(t *testing.T) {
	f := newTakeFix(t)
	addItem(t, f.s, "p", "free", nil, nil)
	freeClaims := func() int {
		return countRows(t, f.st, `SELECT count(*) FROM claim WHERE item_id = 'free'`)
	}
	if _, err := f.take(f.devB, f.b1, "cc-x", "free", f.win); refusedWhy(err) != judge.TakeNoWindow {
		t.Fatalf("빈 항목 + 남의 창 = %v", err)
	}
	if _, err := f.take(f.devA, f.r, "cc-r", "free", store.LaunchWindow{Window: takeWinID}); refusedWhy(err) != judge.TakeWindowUnproven {
		t.Fatalf("빈 항목 + 증표 없음 = %v", err)
	}
	if _, err := f.s.Take(f.devA, TakeInput{Project: "nope", SessionID: f.r, SessionCC: "cc-r", ItemID: "free", Window: f.win,
		Visit: f.visitNow(takeWinID)}); err == nil ||
		refusedWhy(err) != "" {
		t.Fatalf("빈 항목 + 범위 밖 = %v - 범위 관문의 거절이어야 한다", err)
	}
	_, err := f.take(f.devA, f.r, "cc-r", "free", f.win)
	var r *TakeRefusedError
	if !errors.As(err, &r) || r.Code() != CodeNothingToTake || !strings.Contains(r.Guidance(), "fd pick") {
		t.Fatalf("정상 빈 항목 = %v", err)
	}
	if n := freeClaims(); n != 0 {
		t.Fatalf("빈 항목 넘겨받기가 선점 %d 행을 썼다", n)
	}
	fails := countRows(t, f.st, `SELECT count(*) FROM event WHERE kind = 'item.claim.fail' AND payload::jsonb->>'take' = 'true'`)
	if _, err := f.take(f.devA, "no-such-card", "cc-r", "t", f.win); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("없는 요청 카드 = %v", err)
	}
	if _, err := f.take(f.devA, f.r, "cc-r", "no-such-item", f.win); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("없는 항목 = %v", err)
	}
	if n := countRows(t, f.st, `SELECT count(*) FROM event WHERE kind = 'item.claim.fail' AND payload::jsonb->>'take' = 'true'`); n != fails {
		t.Fatalf("404 가 실패 계측 %d → %d 를 남겼다", fails, n)
	}
	// 꼴이 틀린 요청은 400 이고 시도가 아니다.
	for name, in := range map[string]TakeInput{
		"항목 없음": {Project: "p", SessionID: f.r, SessionCC: "cc-r", Window: f.win},
		"창 꼴":   {Project: "p", SessionID: f.r, SessionCC: "cc-r", ItemID: "t", Window: store.LaunchWindow{Window: "W-bad"}},
		"증표 꼴":  {Project: "p", SessionID: f.r, SessionCC: "cc-r", ItemID: "t", Window: store.LaunchWindow{Window: takeWinID, Cred: "fdd_x"}},
		"방문 없음": {Project: "p", SessionID: f.r, SessionCC: "cc-r", ItemID: "t", Window: f.win},
	} {
		var bad *RefusedError
		if _, err := f.s.Take(f.devA, in); !errors.As(err, &bad) {
			t.Fatalf("%s = %v - 400 꼴 거절이어야 한다", name, err)
		}
	}
	if n := countRows(t, f.st, `SELECT count(*) FROM event WHERE kind = 'item.claim.fail' AND payload::jsonb->>'take' = 'true'`); n != fails {
		t.Fatalf("꼴 거절이 실패 계측 %d → %d 를 남겼다", fails, n)
	}
}

// 쥔 쪽이 같은 대화면 일반 지정 pick 과 같은 갈래다: 제 카드면 재개, 같은 대화의 형제 카드면 형제 거절(쓰기 0).
func TestTakeOfOwnOrSiblingClaimFollowsPick(t *testing.T) {
	f := newTakeFix(t)
	if res, err := f.take(f.devA, f.h, "cc-h", "t", f.win); err == nil || res.Mode == PickClaimed {
		// H 는 이 창의 지금 방문이 아니다 - 요청 쪽에서 not_current.
		t.Fatalf("지난 방문의 제 선점 = %s %v", res.Mode, err)
	}
	// R 이 다른 항목을 쥔 뒤 그 항목을 넘겨받으려 하면 재개다.
	addItem(t, f.s, "p", "mine", nil, nil)
	if _, err := f.s.Pick(f.devA, PickInput{Project: "p", SessionID: f.r, SessionCC: "cc-r", ItemID: "mine"}); err != nil {
		t.Fatal(err)
	}
	if res, err := f.take(f.devA, f.r, "cc-r", "mine", f.win); err != nil || res.Mode != PickResumed || res.TakenFrom.Card != "" {
		t.Fatalf("제 선점 = %s %+v %v", res.Mode, res.TakenFrom, err)
	}
	// 같은 대화 cc-r 이 워크트리에서 연 형제 카드가 쥔 항목은 형제 거절이다.
	sib, err := f.s.OpenSession(f.devA, OpenSessionInput{Project: "p", ProjectPath: f.repo, MachineID: "claimed", Hostname: "h",
		Worktree: f.wt, CCSessionID: "cc-r"})
	if err != nil {
		t.Fatal(err)
	}
	addItem(t, f.s, "p", "sib", nil, nil)
	if _, err := f.s.Pick(f.devA, PickInput{Project: "p", SessionID: sib.Session.ID, SessionCC: "cc-r", ItemID: "sib"}); err != nil {
		t.Fatal(err)
	}
	// 형제 갈래는 claimUnderLock 이 item.claim 을 예약한 **뒤에** 거절된다 - 넘겨받기는 그 예약을 버린다(item.claim 0 · 다른 사건 그대로 ·
	// 실패 계측 1). Take 의 DiscardReserved 를 빼면 이 단정이 빨갛다.
	before := f.ledgerOf(t, "sib")
	var held *store.ClaimHeldError
	if _, err := f.take(f.devA, f.r, "cc-r", "sib", f.win); !errors.As(err, &held) || !held.Sibling {
		t.Fatalf("형제 선점 = %v", err)
	}
	if h := f.holder(t, "sib"); h != sib.Session.ID {
		t.Fatalf("형제 선점이 옮겨졌다: %s", h)
	}
	f.assertUntouchedItem(t, "sib", before, true)
}

// 쥔 선점이 같은 계정의 **다른 기기** 카드면 넘겨받지 않는다(other_device - 회수 인가 CanReclaim 은 같은 계정이라 통과하므로, 쥔 쪽 기계 축의
// 관문은 TakeVerdict 의 Owns 하나다). 원장 변화 0 · 실패 계측 1.
func TestTakeRefusesAHolderOnAnotherDeviceOfTheSameAccount(t *testing.T) {
	f := newTakeFix(t)
	addItem(t, f.s, "p", "o", nil, nil)
	if _, err := f.s.Pick(f.devA2, PickInput{Project: "p", SessionID: f.a4, ItemID: "o"}); err != nil {
		t.Fatal(err)
	}
	before := f.ledgerOf(t, "o")
	if _, err := f.take(f.devA, f.r, "cc-r", "o", f.win); refusedWhy(err) != judge.TakeOtherDevice {
		t.Fatalf("같은 계정 다른 기기의 선점 = %v", err)
	}
	f.assertUntouchedItem(t, "o", before, true)
	if h := f.holder(t, "o"); h != f.a4 {
		t.Fatalf("다른 기기의 선점이 옮겨졌다: %s", h)
	}
}

// 끝났거나 폐기된 항목은 「그냥 집어라」(nothing_to_take)가 아니라 지정 pick 과 같은 종료 거절이다.
func TestTakeOfAnEndedItemRefusesLikePick(t *testing.T) {
	for _, state := range []string{"done", "dropped"} {
		t.Run(state, func(t *testing.T) {
			f := newTakeFix(t)
			addItem(t, f.s, "p", "e", nil, nil)
			rawExec(t, f.st, `UPDATE item SET state = '`+state+`', close_reason = '끝', closed_at = created_at WHERE project = 'p' AND id = 'e'`)
			_, pickErr := f.s.Pick(f.devA, PickInput{Project: "p", SessionID: f.r, SessionCC: "cc-r", ItemID: "e"})
			if pickErr == nil {
				t.Fatal("끝난 항목의 지정 pick 이 섰다")
			}
			before := f.ledgerOf(t, "e")
			_, err := f.take(f.devA, f.r, "cc-r", "e", f.win)
			if err == nil || refusedWhy(err) == judge.TakeNothing || err.Error() != pickErr.Error() {
				t.Fatalf("끝난 항목의 넘겨받기 = %v - 지정 pick 은 %v", err, pickErr)
			}
			f.assertUntouchedItem(t, "e", before, true)
		})
	}
}

// 쥔 대화가 이 창을 떠난 뒤 대화를 밝히고 한 쓰기(pick · finish · leave · label · ack)도 떠난 뒤 신호로 센다(holder_signaled - 안전 쪽). 대화를
// 밝히지 않은 쓰기(옛 클라이언트)는 어느 대화의 것인지 몰라 세지 않는다. 쓰기마다 따로 재서 한 자리를 빼면 그 갈래가 빨갛다.
func TestTakeCountsHolderWritesAfterLeave(t *testing.T) {
	// 쓰기 재료: H 가 대화를 안 밝히고 쥔 항목 w(떠난 뒤 쓰기로 세지 않는다)와 H 계정 몫 알림 하나.
	prep := func(t *testing.T, f takeFix) int64 {
		t.Helper()
		addItem(t, f.s, "p", "w", nil, nil)
		if _, err := f.s.Pick(f.devA, PickInput{Project: "p", SessionID: f.h, ItemID: "w"}); err != nil {
			t.Fatal(err)
		}
		at := time.Now().UTC().Format(model.StampLayout)
		rawExec(t, f.st, `INSERT INTO notification(project, item_id, kind, rule, ring_by, created_at) VALUES ('p', 'w', 'comment', 'creator', 'ledger', '`+at+`')`,
			`INSERT INTO notification_target(notification_id, account_id, project, item_id) SELECT id, '`+store.OwnerAccountID+`', 'p', 'w' FROM notification`)
		var id int64
		if err := f.st.DB().QueryRow(`SELECT id FROM notification`).Scan(&id); err != nil {
			t.Fatal(err)
		}
		return id
	}
	writes := map[string]func(f takeFix, cc string, note int64) error{
		"pick": func(f takeFix, cc string, _ int64) error {
			addItem(t, f.s, "p", "w2", nil, nil)
			_, err := f.s.Pick(f.devA, PickInput{Project: "p", SessionID: f.h, SessionCC: cc, ItemID: "w2"})
			return err
		},
		"finish": func(f takeFix, cc string, _ int64) error {
			_, err := f.s.Finish(f.devA, FinishInput{Project: "p", SessionID: f.h, SessionCC: cc, ItemID: "w", Outcome: model.ItemDone,
				Title: "끝", Body: "끝냈다"})
			return err
		},
		"leave": func(f takeFix, cc string, _ int64) error {
			_, err := f.s.LeaveClaim(f.devA, LeaveInput{Project: "p", SessionID: f.h, SessionCC: cc, ItemID: "w", Reason: "놓는다"})
			return err
		},
		"label": func(f takeFix, cc string, _ int64) error {
			_, err := f.s.SetLabels(f.devA, LabelInput{Project: "p", SessionID: f.h, SessionCC: cc, ItemID: "w", Add: []string{"x"}})
			return err
		},
		"ack": func(f takeFix, cc string, note int64) error {
			_, err := f.s.AckNotification(f.devA, NotifyAckInput{ID: note, SessionID: f.h, SessionCC: cc})
			return err
		},
	}
	for name, write := range writes {
		t.Run(name, func(t *testing.T) {
			f := newTakeFix(t)
			note := prep(t, f)
			if err := write(f, "cc-h", note); err != nil {
				t.Fatal(err)
			}
			if n := countRows(t, f.st, `SELECT count(*) FROM conversation_visit WHERE cc_session_id = 'cc-h' AND last_signal_seq IS NOT NULL`); n != 1 {
				t.Fatalf("떠난 뒤 쓰기의 순번 %d 행", n)
			}
			before := f.ledgerOf(t, "t")
			if _, err := f.take(f.devA, f.r, "cc-r", "t", f.win); refusedWhy(err) != judge.TakeHolderSignaled {
				t.Fatalf("떠난 뒤 %s = %v", name, err)
			}
			f.assertUntouched(t, before, true)
		})
		t.Run(name+" 대화 안 밝힘", func(t *testing.T) {
			f := newTakeFix(t)
			note := prep(t, f)
			if err := write(f, "", note); err != nil {
				t.Fatal(err)
			}
			if res, err := f.take(f.devA, f.r, "cc-r", "t", f.win); err != nil || res.TakenFrom.Card != f.h {
				t.Fatalf("대화를 안 밝힌 %s 뒤 넘겨받기 = %v", name, err)
			}
		})
	}
}

// /clear 뒤 R 의 실행(SessionStart · UPS 자식의 기기 훑기)이 떠난 H 의 밀린 몫(여기서는 대화 표지 - 전달 보고 · 채팅 답과 같은 기준
// noteReportedWrite)을 H 의 카드 · cc 그대로 올려도 R 의 넘겨받기는 선다: 보낸 실행의 대화(cc-r)가 쓰기의 대화(cc-h)가 아니다. 보낸 대화를
// 안 밝힌 옛 클라이언트도 안 센다. H 자신의 실행이 보낸 것이면 떠난 뒤 쓰기라 holder_signaled 다.
func TestTakeIgnoresWritesSweptOnBehalfOfTheLeftConversation(t *testing.T) {
	for _, c := range []struct{ reporter, want string }{{"cc-r", ""}, {"", ""}, {"cc-h", judge.TakeHolderSignaled}} {
		t.Run("보낸 대화 "+c.reporter, func(t *testing.T) {
			f := newTakeFix(t)
			if err := f.s.RecordSessionMark(f.devA, f.h, SessionMarkInput{Kind: MarkKindUnlinked, CC: "cc-h", Seq: 1, Head: "밀린 답",
				Why: "no_card", Reporter: c.reporter}); err != nil {
				t.Fatal(err)
			}
			res, err := f.take(f.devA, f.r, "cc-r", "t", f.win)
			if got := refusedWhy(err); got != c.want || c.want == "" && (err != nil || res.TakenFrom.Card != f.h) {
				t.Fatalf("H 몫 표지(보낸 대화 %q) 뒤 넘겨받기 = %v(사유 %q, 기대 %q)", c.reporter, err, got, c.want)
			}
		})
	}
}

// 넘겨받기는 선언 발자국(origin=claimed)도 옮긴다: 넘겨준 카드에는 남은 선점이 선언한 경로의 것만 남는다 - 같은 경로를 집는 제3 카드의 겹침에
// 빈 앞 카드가 유령으로 뜨지 않는다. 남은 선점이 같은 경로를 선언했으면 그 카드는 겹침에 남는다(그 경로를 아직 쥐었다).
func TestTakeMovesTheClaimedFootprints(t *testing.T) {
	claimedPaths := func(t *testing.T, f takeFix, sess string) string {
		t.Helper()
		var got []string
		rows, err := f.st.DB().Query(`SELECT path FROM footprint WHERE session_id = $1 AND origin = 'claimed' ORDER BY path`, sess)
		if err != nil {
			t.Fatal(err)
		}
		defer rows.Close()
		for rows.Next() {
			var p string
			if err := rows.Scan(&p); err != nil {
				t.Fatal(err)
			}
			got = append(got, p)
		}
		if err := rows.Err(); err != nil {
			t.Fatal(err)
		}
		return strings.Join(got, ",")
	}
	overlapCards := func(t *testing.T, f takeFix, item string) string {
		t.Helper()
		addItem(t, f.s, "p", item, []string{"a/x.go"}, nil)
		res, err := f.s.Pick(f.devA, PickInput{Project: "p", SessionID: f.a1, SessionCC: "cc-x", ItemID: item})
		if err != nil {
			t.Fatal(err)
		}
		var out []string
		for _, o := range res.Overlaps {
			out = append(out, o.SessionID)
		}
		slices.Sort(out)
		return strings.Join(out, ",")
	}
	for _, c := range []struct {
		name string
		keep bool // H 가 같은 경로를 선언한 다른 선점을 쥐었나
	}{{"남은 선점 없음", false}, {"남은 선점이 같은 경로", true}} {
		t.Run(c.name, func(t *testing.T) {
			f := newTakeFix(t)
			addItem(t, f.s, "p", "fp", []string{"a/x.go", "b/y.go"}, nil)
			// 대화를 밝히지 않은 쓰기로 집는다(밝히면 떠난 뒤 쓰기라 넘겨받기가 거절된다).
			if _, err := f.s.Pick(f.devA, PickInput{Project: "p", SessionID: f.h, ItemID: "fp"}); err != nil {
				t.Fatal(err)
			}
			if c.keep {
				addItem(t, f.s, "p", "keep", []string{"a/x.go"}, nil)
				if _, err := f.s.Pick(f.devA, PickInput{Project: "p", SessionID: f.h, ItemID: "keep"}); err != nil {
					t.Fatal(err)
				}
			}
			if _, err := f.take(f.devA, f.r, "cc-r", "fp", f.win); err != nil {
				t.Fatal(err)
			}
			wantH := ""
			if c.keep {
				wantH = "a/x.go"
			}
			if got := claimedPaths(t, f, f.h); got != wantH {
				t.Fatalf("넘겨준 카드의 선언 발자국 %q - 기대 %q", got, wantH)
			}
			if got := claimedPaths(t, f, f.r); got != "a/x.go,b/y.go" {
				t.Fatalf("넘겨받은 카드의 선언 발자국 %q", got)
			}
			want := []string{f.r}
			if c.keep {
				want = append(want, f.h)
			}
			slices.Sort(want)
			if got := overlapCards(t, f, "third"); got != strings.Join(want, ",") {
				t.Fatalf("제3 카드의 겹침 %q - 기대 %q", got, strings.Join(want, ","))
			}
		})
	}
}

// 일반 새 선점 관문(닫힌 카드 · 열린 자식)에서 거절되면 반납 · 판단 · 성공 사건까지 통째로 되감긴다.
func TestTakeRollsBackWhenThePickGateRefuses(t *testing.T) {
	t.Run("열린 자식", func(t *testing.T) {
		f := newTakeFix(t)
		addChild(t, f.s, "p", "c", "t")
		before := f.ledgerOf(t, "t")
		_, err := f.take(f.devA, f.r, "cc-r", "t", f.win)
		var oc *OpenChildrenError
		if !errors.As(err, &oc) {
			t.Fatalf("열린 자식 거절이어야 한다: %v", err)
		}
		f.assertUntouched(t, before, true)
		if before.holder != f.h {
			t.Fatalf("원 선점 %q", before.holder)
		}
	})
	t.Run("닫힌 카드", func(t *testing.T) {
		f := newTakeFix(t)
		rawExec(t, f.st, `UPDATE session SET state = 'done' WHERE id = '`+f.r+`'`)
		before := f.ledgerOf(t, "t")
		_, err := f.take(f.devA, f.r, "cc-r", "t", f.win)
		var cr *store.ClaimRefusedError
		if !errors.As(err, &cr) {
			t.Fatalf("닫힌 카드 거절이어야 한다: %T %v", err, err)
		}
		f.assertUntouched(t, before, true)
	})
}

// 쥔 대화가 다른 창에 열린 방문을 가지면 거절이고, 그 줄은 사람 회수 명령을 싣는다.
func TestTakeHolderOpenElsewhereNamesTheReclaimCommand(t *testing.T) {
	f := newTakeFix(t)
	// H 를 옛 훅(창 좌표 없음)으로 다시 띄운 뒤 이 창에서 다시 열고 /clear 한다 - H 의 최신 방문은 이 창(닫힘)이지만 증명 안 된 방문이
	// 열린 채다(어느 창인지 원장이 가를 수 없다).
	yes := true
	if _, err := f.s.OpenSession(f.devA, OpenSessionInput{Project: "p", ProjectPath: f.repo, MachineID: "claimed", Hostname: "h",
		Worktree: f.repo, CCSessionID: "cc-h", Harness: model.HarnessClaude, Attended: &yes}); err != nil {
		t.Fatal(err)
	}
	f.launch(t, f.devA, "cc-h", f.win.Cred)
	r2 := f.launch(t, f.devA, "cc-r2", f.win.Cred).Session.ID
	before := f.ledgerOf(t, "t")
	_, err := f.take(f.devA, r2, "cc-r2", "t", f.win)
	var r *TakeRefusedError
	if !errors.As(err, &r) || r.Why != judge.TakeHolderOpenElsewhere {
		t.Fatalf("다른 곳에 열린 H = %v", err)
	}
	if want := judge.ReclaimCommand("p", "t"); !strings.Contains(r.Guidance(), want) {
		t.Fatalf("처방에 사람 회수 명령 %q 이 없다: %s", want, r.Guidance())
	}
	f.assertUntouched(t, before, true)
}

// 옛 MCP 가 옛 대화로 신호를 낸 뒤(holder_signaled) 새 /clear 로 들어온 방문은 넘겨받는다 - 그 신호가 새 방문보다 앞이다.
func TestTakeAfterOldMCPSignalNeedsANewVisit(t *testing.T) {
	f := newTakeFix(t)
	if err := f.st.Tx(context.Background(), func(x *store.Tx) error { return x.Beat(f.h, model.SignalPrompt, time.Now()) }); err != nil {
		t.Fatal(err)
	}
	if n := countRows(t, f.st, `SELECT count(*) FROM conversation_visit WHERE cc_session_id = 'cc-h' AND last_signal_seq IS NOT NULL
		AND last_signal_at IS NOT NULL`); n != 1 {
		t.Fatalf("떠난 뒤 신호의 순번 · 시각 %d 행", n)
	}
	if _, err := f.take(f.devA, f.r, "cc-r", "t", f.win); refusedWhy(err) != judge.TakeHolderSignaled {
		t.Fatalf("떠난 뒤 신호 = %v", err)
	}
	r2 := f.launch(t, f.devA, "cc-r2", f.win.Cred).Session.ID
	if res, err := f.take(f.devA, r2, "cc-r2", "t", f.win); err != nil || res.TakenFrom.Card != f.h {
		t.Fatalf("새 방문 = %v", err)
	}
	// 판단 본문은 떠남 · 신호 시각을 싣는다.
	if n := countRows(t, f.st, `SELECT count(*) FROM judgment WHERE title LIKE '선점 인수(take)%' AND body LIKE '%신호%'`); n != 1 {
		t.Fatalf("판단 본문의 신호 줄 %d", n)
	}
}

// 일반 pick 이 창을 실어 남의 선점에 막히면, 넘겨받기가 설 때만 409 처방에 --take 한 줄이 붙는다.
func TestPickHeldAdvisesTakeOnlyWhenTakeable(t *testing.T) {
	f := newTakeFix(t)
	cur := f.visitNow(takeWinID)
	_, err := f.s.Pick(f.devA, PickInput{Project: "p", SessionID: f.r, SessionCC: "cc-r", ItemID: "t", Window: f.win, Visit: cur})
	var held *store.ClaimHeldError
	if !errors.As(err, &held) || !held.Takeable || !strings.Contains(held.Guidance(), "--take") {
		t.Fatalf("적격 409 = %v takeable=%v", err, held != nil && held.Takeable)
	}
	// 방문을 안 실었거나 지금 방문이 아닌 방문을 실은 pick 은 --take 를 권하지 않는다 - 그 넘겨받기는 visit 400 · stale_visit 로 선다.
	for _, v := range []int64{0, cur - 1} {
		_, err = f.s.Pick(f.devA, PickInput{Project: "p", SessionID: f.r, SessionCC: "cc-r", ItemID: "t", Window: f.win, Visit: v})
		if !errors.As(err, &held) || held.Takeable || strings.Contains(held.Guidance(), "--take") {
			t.Fatalf("방문 %d 의 409 = %v", v, err)
		}
	}
	_, err = f.s.Pick(f.devA, PickInput{Project: "p", SessionID: f.r, SessionCC: "cc-r", ItemID: "t"})
	if !errors.As(err, &held) || held.Takeable || strings.Contains(held.Guidance(), "--take") {
		t.Fatalf("창 없는 409 = %v", err)
	}
	_, err = f.s.Pick(f.devA, PickInput{Project: "p", SessionID: f.r, SessionCC: "cc-r", ItemID: "t", Window: store.LaunchWindow{Window: takeWinID}})
	if !errors.As(err, &held) || held.Takeable {
		t.Fatalf("증표 없는 409 = %v", err)
	}
	if h := f.holder(t, "t"); h != f.h {
		t.Fatalf("pick 409 가 선점을 옮겼다: %s", h)
	}
}

// 경합: 넘겨받기의 판정과 쓰기 사이(pickGap)에 다른 쓰기가 끼지 못한다 - 같은 잠금이다. 병렬 넘겨받기 둘은 하나만 선다.
func TestTakeRacesSerializeUnderTheWriteLock(t *testing.T) {
	t.Run("병렬 넘겨받기 둘", func(t *testing.T) {
		f := newTakeFix(t)
		var wg sync.WaitGroup
		errs := make([]error, 2)
		for i := range errs {
			wg.Add(1)
			go func(i int) {
				defer wg.Done()
				_, errs[i] = f.take(f.devA, f.r, "cc-r", "t", f.win)
			}(i)
		}
		wg.Wait()
		if errs[0] != nil || errs[1] != nil {
			t.Fatalf("같은 요청 둘 = %v / %v - 하나는 넘겨받고 하나는 재개여야 한다", errs[0], errs[1])
		}
		if l := f.ledgerOf(t, "t"); l.takes != 1 || l.holder != f.r {
			t.Fatalf("병렬 자국 %+v", l)
		}
	})
	gapCases := map[string]func(t *testing.T, f *takeFix){
		"H 신호": func(t *testing.T, f *takeFix) {
			if err := f.st.Tx(context.Background(), func(x *store.Tx) error { return x.Beat(f.h, model.SignalPrompt, time.Now()) }); err != nil {
				t.Error(err)
			}
		},
		"H 재띄움": func(t *testing.T, f *takeFix) { f.launch(t, f.devA, "cc-h", f.win.Cred) },
		"H finish": func(t *testing.T, f *takeFix) {
			// 넘겨받기가 먼저 커밋되므로 H 의 finish 는 남의 선점 거절이다(넘겨받기 뒤에 섰다는 증거).
			var held *store.ClaimHeldError
			if _, err := f.s.Finish(f.devA, FinishInput{Project: "p", SessionID: f.h, SessionCC: "cc-h", ItemID: "t", Outcome: model.ItemDone,
				Title: "t", Body: "b"}); !errors.As(err, &held) {
				t.Errorf("넘겨받기 뒤 H finish = %v", err)
			}
		},
		"사람 회수": func(t *testing.T, f *takeFix) {
			// 잠금 밖에서 본 점유자(H)가 잠금 안에서 R 로 바뀌었으면 회수는 거절이다 - 어느 쪽이든 넘겨받기 사이에 끼지 않았다.
			_, _ = f.s.ReclaimClaim(f.devA, "p", "t", "", "사람")
		},
	}
	for name, other := range gapCases {
		t.Run(name, func(t *testing.T) {
			f := newTakeFix(t)
			gate := make(chan struct{})
			entered := make(chan struct{}, 1)
			var once sync.Once
			f.s.pickGap = func(stage string) {
				if stage != pickGapInTx {
					return
				}
				once.Do(func() {
					entered <- struct{}{}
					<-gate
				})
			}
			done := make(chan error, 1)
			go func() {
				_, err := f.take(f.devA, f.r, "cc-r", "t", f.win)
				done <- err
			}()
			<-entered
			otherDone := make(chan struct{})
			go func() { other(t, &f); close(otherDone) }()
			select {
			case <-otherDone:
				t.Fatalf("다른 쓰기(%s)가 넘겨받기 잠금 안에 끼었다", name)
			case <-time.After(300 * time.Millisecond):
			}
			close(gate)
			if err := <-done; err != nil {
				t.Fatalf("넘겨받기 = %v", err)
			}
			<-otherDone
			if l := f.ledgerOf(t, "t"); l.takes != 1 {
				t.Fatalf("성공 사건 %d", l.takes)
			}
		})
	}
}

// A7: 요청이 댄 방문 순번이 그 창의 지금 방문이 아니면 stale_visit 다(쓰기 0, 실패 계측 하나). R 이 창에 들어온 뒤(방문 v1) H 가 돌아왔다가
// R 이 다시 들어오면(v3) v1 을 실은 늦은 요청(호출을 v1 때 시작한 MCP · CLI)은 R 이 지금 방문이어도 서면 안 된다 - 그 사이 H 의 방문이
// 끼었기 때문이다. v3 을 실은 요청은 선다.
func TestTakeRefusesAStaleVisit(t *testing.T) {
	f := newTakeFix(t)
	v1 := f.visitNow(takeWinID)
	f.launch(t, f.devA, "cc-h", f.win.Cred)
	f.launch(t, f.devA, "cc-r", f.win.Cred)
	v3 := f.visitNow(takeWinID)
	if v3 <= v1 {
		t.Fatalf("돌아온 R 의 방문 %d <= 처음 방문 %d", v3, v1)
	}
	before := f.ledgerOf(t, "t")
	if _, err := f.takeAt(f.devA, f.r, "cc-r", "t", f.win, v1); refusedWhy(err) != judge.TakeStaleVisit {
		t.Fatalf("앞 방문의 늦은 요청 = %v(기대 stale_visit)", err)
	}
	got := f.ledgerOf(t, "t")
	if got.holder != f.h || got.judgments != before.judgments || got.takes != 0 || got.claims != before.claims || got.takeFail != before.takeFail+1 {
		t.Fatalf("stale_visit 자국 %+v(앞 %+v)", got, before)
	}
	if res, err := f.takeAt(f.devA, f.r, "cc-r", "t", f.win, v3); err != nil || res.TakenFrom.Card != f.h {
		t.Fatalf("지금 방문의 요청 = %+v %v", res.TakenFrom, err)
	}
}

// 띄움(Launched)은 사람 손 판정(Attended)과 따로다: 사람 손을 몰라도 띄움이면 그 창의 방문을 남긴다(증표가 맞으면 증명된 방문, 없으면
// 증명 안 된 방문). 띄움이 아닌 일반 열기(MCP · CLI)는 방문을 안 남긴다. 옛 클라이언트(Launched 를 모른다)는 Attended 를 실은 열기만 띄움이다.
func TestLaunchRecordsAVisitWithoutAttended(t *testing.T) {
	f := newTakeFix(t)
	visitsOf := func(cc string) int {
		return countRows(t, f.st, `SELECT count(*) FROM conversation_visit WHERE cc_session_id = $1`, cc)
	}
	open := func(cc string, launched bool, attended *bool, cred string) SessionResult {
		res, err := f.s.OpenSession(f.devA, OpenSessionInput{Project: "p", ProjectPath: f.repo, MachineID: "claimed", Hostname: "h", Worktree: f.repo,
			CCSessionID: cc, Harness: model.HarnessClaude, Launched: launched, Attended: attended, Window: takeWinID, WindowCred: cred})
		if err != nil {
			t.Fatal(err)
		}
		return res
	}
	if res := open("cc-l", true, nil, f.win.Cred); res.Visit <= 0 || visitsOf("cc-l") != 1 {
		t.Fatalf("사람 손 없는 증명된 띄움 = 방문 %d · 행 %d", res.Visit, visitsOf("cc-l"))
	}
	if open("cc-m", false, nil, f.win.Cred); visitsOf("cc-m") != 0 {
		t.Fatalf("일반 열기가 방문 %d 행을 남겼다", visitsOf("cc-m"))
	}
	no := false
	if res := open("cc-o", false, &no, f.win.Cred); res.Visit <= 0 || visitsOf("cc-o") != 1 {
		t.Fatalf("옛 클라이언트의 띄움(사람 손만) = 방문 %d · 행 %d", res.Visit, visitsOf("cc-o"))
	}
	// 증표 없는 띄움은 창을 폐기하므로 마지막에 잰다.
	if res := open("cc-u", true, nil, ""); res.Visit != 0 || visitsOf("cc-u") != 1 {
		t.Fatalf("사람 손 없는 증표 없는 띄움 = 방문 %d · 행 %d(증명 안 된 방문 하나여야 한다)", res.Visit, visitsOf("cc-u"))
	}
}

// 선점을 잃은 카드의 발자국 정리는 길(넘겨받기 · 사람 회수)마다 같고, 지우는 것은 그 카드의 선언 발자국(origin=claimed)뿐이다: 그 카드가
// 같은 경로에 남긴 관측 발자국(실제로 만진 흔적), 그 카드에 남은 선점이 선언한 같은 경로, 제3 카드의 같은 경로 선언 발자국은 그대로다. 보드
// 넘기기는 같은 회수 쓰기(reclaimTx)를 지난다(TestOnlyReclaimTxForceReleasesClaims 가 소스에서 잠근다).
func TestClaimLossKeepsFootprintsItDoesNotOwn(t *testing.T) {
	rows := func(t *testing.T, f takeFix, sess string) string {
		t.Helper()
		r, err := f.st.DB().Query(`SELECT path || ':' || origin FROM footprint WHERE session_id = $1 ORDER BY path, origin`, sess)
		if err != nil {
			t.Fatal(err)
		}
		defer r.Close()
		var out []string
		for r.Next() {
			var s string
			if err := r.Scan(&s); err != nil {
				t.Fatal(err)
			}
			out = append(out, s)
		}
		if err := r.Err(); err != nil {
			t.Fatal(err)
		}
		return strings.Join(out, ",")
	}
	release := map[string]func(t *testing.T, f takeFix){
		"넘겨받기": func(t *testing.T, f takeFix) {
			if _, err := f.take(f.devA, f.r, "cc-r", "fp", f.win); err != nil {
				t.Fatal(err)
			}
		},
		"사람 회수": func(t *testing.T, f takeFix) {
			if _, err := f.s.ReclaimClaim(f.devA, "p", "fp", "", "사람이 푼다"); err != nil {
				t.Fatal(err)
			}
		},
	}
	for path, rel := range release {
		for _, keep := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s 남은 선점 %v", path, keep), func(t *testing.T) {
				f := newTakeFix(t)
				addItem(t, f.s, "p", "fp", []string{"a/x.go", "b/y.go"}, nil)
				if _, err := f.s.Pick(f.devA, PickInput{Project: "p", SessionID: f.h, ItemID: "fp"}); err != nil {
					t.Fatal(err)
				}
				if keep {
					addItem(t, f.s, "p", "keep", []string{"b/y.go"}, nil)
					if _, err := f.s.Pick(f.devA, PickInput{Project: "p", SessionID: f.h, ItemID: "keep"}); err != nil {
						t.Fatal(err)
					}
				}
				at := time.Now().UTC().Format(model.StampLayout)
				rawExec(t, f.st, `INSERT INTO footprint(session_id, path, origin, first_at, last_at) VALUES ('`+f.h+`', 'a/x.go', 'observed', '`+at+`', '`+at+`')`)
				addItem(t, f.s, "p", "third", []string{"a/x.go"}, nil)
				if _, err := f.s.Pick(f.devA, PickInput{Project: "p", SessionID: f.a1, ItemID: "third"}); err != nil {
					t.Fatal(err)
				}
				thirdBefore := rows(t, f, f.a1)
				rel(t, f)
				want := "a/x.go:observed"
				if keep {
					want += ",b/y.go:claimed"
				}
				if got := rows(t, f, f.h); got != want {
					t.Fatalf("선점을 잃은 카드의 발자국 %q - 기대 %q", got, want)
				}
				if got := rows(t, f, f.a1); got != thirdBefore || !strings.Contains(got, "a/x.go:claimed") {
					t.Fatalf("제3 카드의 발자국 %q → %q", thirdBefore, got)
				}
			})
		}
	}
}

// 쥔 대화가 떠난 뒤 대화를 밝히고 한 pick 이 거절되면(끝난 항목) 떠난 뒤 쓰기 표시도 그 Tx 와 함께 되감긴다 - 아무것도 안 쓴 요청은 살아
// 있다는 증거로 세지 않는다. 그 뒤 넘겨받기는 선다.
func TestRefusedPickLeavesNoWriteAfterLeave(t *testing.T) {
	f := newTakeFix(t)
	addItem(t, f.s, "p", "e", nil, nil)
	rawExec(t, f.st, `UPDATE item SET state = 'done', close_reason = '끝', closed_at = created_at WHERE project = 'p' AND id = 'e'`)
	if _, err := f.s.Pick(f.devA, PickInput{Project: "p", SessionID: f.h, SessionCC: "cc-h", ItemID: "e"}); err == nil {
		t.Fatal("끝난 항목의 pick 이 섰다")
	}
	if n := countRows(t, f.st, `SELECT count(*) FROM conversation_visit WHERE cc_session_id = 'cc-h' AND last_signal_seq IS NOT NULL`); n != 0 {
		t.Fatalf("거절된 pick 이 떠난 뒤 쓰기 %d 행을 남겼다", n)
	}
	if res, err := f.take(f.devA, f.r, "cc-r", "t", f.win); err != nil || res.TakenFrom.Card != f.h {
		t.Fatalf("거절된 pick 뒤 넘겨받기 = %v", err)
	}
}

// 선점을 강제로 푸는 원장 쓰기(Tx.ForceReleaseClaim)를 부르는 자리는 소스에서 잠근다: 남의 선점을 푸는 길(넘겨받기 · 사람 회수 · 보드
// 넘기기)은 모두 회수 쓰기(reclaimTx) 한 자리를 지나 발자국 정리(keepClaimedFootprints) · 판단을 같이 남긴다. 그 밖의 두 자리는 제 선점
// 놓기(LeaveClaim)와 항목 폐기(DropItem)다 - 둘은 선언 발자국을 지금 정리하지 않는다(알려진 차이, 넘겨받기 범위 밖). 새 자리가 원시를 바로
// 부르면 빨갛다.
func TestOnlyReclaimTxForceReleasesClaims(t *testing.T) {
	_, self, _, _ := runtime.Caller(0)
	_, funcs, _ := auditConvWrites(t, filepath.Dir(self))
	// callersOf 는 name 을 부르는 함수 이름이다: store 원시(다른 값의 메서드 - foreign)나 꾸러미 함수 · Service 메서드(간선).
	callersOf := func(name string) string {
		var out []string
		for fn, f := range funcs {
			if f.foreign[name] || f.calls[name] || f.calls["Service."+name] {
				out = append(out, strings.TrimPrefix(fn, "Service."))
			}
		}
		slices.Sort(out)
		return strings.Join(out, ",")
	}
	if got := callersOf("ForceReleaseClaim"); got != "DropItem,LeaveClaim,reclaimTx" {
		t.Fatalf("ForceReleaseClaim 을 부르는 service 함수 %s", got)
	}
	if got := callersOf("keepClaimedFootprints"); got != "reclaimTx" {
		t.Fatalf("keepClaimedFootprints 를 부르는 service 함수 %s - 회수 쓰기 한 자리여야 한다", got)
	}
	if got := callersOf("reclaimTx"); got != "Reclaim,takeUnderLock,writeHandoff" {
		t.Fatalf("reclaimTx 를 부르는 자리 %s - 사람 회수 · 넘겨받기 · 보드 넘기기여야 한다", got)
	}
}
