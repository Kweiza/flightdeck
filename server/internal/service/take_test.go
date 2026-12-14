package service

import (
	"context"
	"errors"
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

func (f takeFix) take(c context.Context, sess, cc, item string, w store.LaunchWindow) (PickResult, error) {
	return f.s.Take(c, TakeInput{Project: "p", SessionID: sess, SessionCC: cc, ItemID: item, Window: w})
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
	got := f.ledgerOf(t, "t")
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
	if _, err := f.s.Take(f.devA, TakeInput{Project: "nope", SessionID: f.r, SessionCC: "cc-r", ItemID: "free", Window: f.win}); err == nil ||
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
	var held *store.ClaimHeldError
	if _, err := f.take(f.devA, f.r, "cc-r", "sib", f.win); !errors.As(err, &held) || !held.Sibling {
		t.Fatalf("형제 선점 = %v", err)
	}
	if h := f.holder(t, "sib"); h != sib.Session.ID {
		t.Fatalf("형제 선점이 옮겨졌다: %s", h)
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
	_, err := f.s.Pick(f.devA, PickInput{Project: "p", SessionID: f.r, SessionCC: "cc-r", ItemID: "t", Window: f.win})
	var held *store.ClaimHeldError
	if !errors.As(err, &held) || !held.Takeable || !strings.Contains(held.Guidance(), "--take") {
		t.Fatalf("적격 409 = %v takeable=%v", err, held != nil && held.Takeable)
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
