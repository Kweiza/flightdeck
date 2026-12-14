package service

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"reflect"
	"strings"
	"testing"

	"github.com/kweiza/flightdeck/internal/auth"
	"github.com/kweiza/flightdeck/internal/judge"
	"github.com/kweiza/flightdeck/internal/store"
)

// 대화의 끝 보고(ConversationEnded)와 끝 계측(사람 회수의 claim.reclaim · 넘겨받기 거절의 item.claim.fail). 끝은 표시 · 계측 전용이다 - 넘겨받기 ·
// 회수 판정은 끝 표지가 있어도 없어도 같다.

const endWinA = "w00000000000000a1"

// endOf 는 끝 보고 입력이다(종료 훅).
func endOf(cc, win, cred string, visit int64) ConversationEndInput {
	return ConversationEndInput{SessionCC: cc, Window: win, WindowCred: cred, Visit: visit, How: judge.EndSessionEnd, Reason: "prompt_input_exit"}
}

func endErr(err error) (int, string) {
	var e *ConversationEndError
	if errors.As(err, &e) {
		return e.Status, e.Code
	}
	return 0, ""
}

// 끝 보고는 기기 토큰만(공용 · 화면 · 무인증 403), 꼴이 틀리면 400, 그 기기에서 증명 못 한 창 · 방문은 404 - 다른 기기(같은 계정 포함)는 남의
// 창 좌표 · 증표 · 방문 번호를 다 실어도 끝으로 적지 못한다. 어느 거절이든 쓰기 0 이다. 철회된 토큰은 401.
func TestConversationEndedOnlyForThisDevice(t *testing.T) {
	f := newTakeFix(t)
	visit := int64(countRows(t, f.st, `SELECT max(entered_seq) FROM conversation_visit WHERE cc_session_id = 'cc-h'`))
	good := endOf("cc-h", f.win.Window, f.win.Cred, visit)
	untouched := func(t *testing.T) {
		t.Helper()
		if n := countRows(t, f.st, `SELECT count(*) FROM conversation_end`) + countRows(t, f.st,
			`SELECT count(*) FROM event WHERE kind = 'conversation.ended'`); n != 0 {
			t.Fatalf("거절이 %d 행을 썼다", n)
		}
	}
	for name, c := range map[string]context.Context{
		"공용 토큰": auth.WithPrincipal(context.Background(), auth.Principal{Kind: auth.KindShared, Role: auth.RoleAdmin}),
		"화면 세션": auth.WithPrincipal(context.Background(), auth.Principal{Kind: auth.KindWeb, AccountID: store.OwnerAccountID, Role: auth.RoleAdmin}),
		"무인증":   context.Background(),
	} {
		t.Run(name, func(t *testing.T) {
			_, err := f.s.ConversationEnded(c, good)
			if st, code := endErr(err); st != http.StatusForbidden || code != CodeConversationEndForbidden {
				t.Fatalf("= %d %s %v", st, code, err)
			}
			untouched(t)
		})
	}
	bad := func(mut func(*ConversationEndInput)) ConversationEndInput { in := good; mut(&in); return in }
	for name, in := range map[string]ConversationEndInput{
		"대화 없음": bad(func(in *ConversationEndInput) { in.SessionCC = "" }),
		"창 꼴":   bad(func(in *ConversationEndInput) { in.Window = "nope" }),
		"증표 없음": bad(func(in *ConversationEndInput) { in.WindowCred = "" }),
		"증표 꼴":  bad(func(in *ConversationEndInput) { in.WindowCred = "fdd_not-a-window-cred" }),
		"갈래":    bad(func(in *ConversationEndInput) { in.How = judge.EndWindowLeft }),
		"음수 방문": bad(func(in *ConversationEndInput) { in.Visit = -1 }),
		"사유 제어": bad(func(in *ConversationEndInput) { in.Reason = "a\nb" }),
		"사유 길이": bad(func(in *ConversationEndInput) { in.Reason = strings.Repeat("a", 65) }),
	} {
		t.Run("꼴 "+name, func(t *testing.T) {
			_, err := f.s.ConversationEnded(f.devA, in)
			if st, code := endErr(err); st != http.StatusBadRequest || code != CodeConversationEndBad {
				t.Fatalf("= %d %s %v", st, code, err)
			}
			untouched(t)
		})
	}
	for name, c := range map[string]context.Context{"같은 계정의 다른 기기": f.devA2, "다른 계정 · 다른 기기": f.devB} {
		t.Run(name, func(t *testing.T) {
			_, err := f.s.ConversationEnded(c, good)
			if st, code := endErr(err); st != http.StatusNotFound || code != CodeConversationUnknown {
				t.Fatalf("= %d %s %v", st, code, err)
			}
			untouched(t)
		})
	}
	t.Run("철회 토큰", func(t *testing.T) {
		rawExec(t, f.st, `UPDATE machine SET token_hash = 'th-rotated' WHERE id = 'm-a'`)
		defer rawExec(t, f.st, `UPDATE machine SET token_hash = 'th-m-a' WHERE id = 'm-a'`)
		if _, err := f.s.ConversationEnded(f.devA, good); !errors.Is(err, auth.ErrActorGone) {
			t.Fatalf("= %v", err)
		}
		untouched(t)
	})
	res, err := f.s.ConversationEnded(f.devA, good)
	if err != nil || !res.Marked {
		t.Fatalf("그 기기의 보고 = %+v %v", res, err)
	}
	if n := countRows(t, f.st, `SELECT count(*) FROM event WHERE kind = 'conversation.ended' AND payload::jsonb->>'held' = '1'`); n != 1 {
		t.Fatalf("끝날 때 선점을 든 대화의 사건 %d", n)
	}
}

// 끝 표지가 있어도 넘겨받기는 그대로 선다(I6 - 끝은 자격이 아니다).
func TestEndMarkDoesNotChangeTake(t *testing.T) {
	f := newTakeFix(t)
	visit := int64(countRows(t, f.st, `SELECT max(entered_seq) FROM conversation_visit WHERE cc_session_id = 'cc-h'`))
	if res, err := f.s.ConversationEnded(f.devA, endOf("cc-h", f.win.Window, f.win.Cred, visit)); err != nil || !res.Marked {
		t.Fatalf("끝 보고 = %+v %v", res, err)
	}
	if res, err := f.take(f.devA, f.r, "cc-r", "t", f.win); err != nil || res.TakenFrom.Card != f.h {
		t.Fatalf("끝 표지가 있는 넘겨받기 = %v", err)
	}
}

// 다른 창에 열린 방문(holder_open_elsewhere) 거절은 끝 표지가 있어도 거절이고(판정 불변), 그 거절의 실패 계측이 쥔 대화의 끝 관측과 「다른 곳에
// 열린 방문 가운데 끝 표지가 있는 수」를 싣는다 - 끝 보고가 방문을 닫았다면 섰을 넘겨받기의 몫이다.
func TestTakeRefusalCountsTheHolderEnd(t *testing.T) {
	f := takeFix{ownerSvc: newOwnerSvc(t)}
	addItem(t, f.s, "p", "t", nil, nil)
	// H 를 창 A 에서 띄워 선점하고, 창 A 가 끝난다(종료 훅 - 끝 표지). 그 뒤 H 를 창 W 에서 재개하고 W 에서 /clear 로 R 이 들어온다.
	ha := f.launchIn(t, f.devA, endWinA, "cc-h", "")
	f.h = ha.Session.ID
	if res, err := f.s.Pick(f.devA, PickInput{Project: "p", SessionID: f.h, SessionCC: "cc-h", ItemID: "t"}); err != nil || res.Mode != PickClaimed {
		t.Fatalf("H 의 선점: %v", err)
	}
	if res, err := f.s.ConversationEnded(f.devA, endOf("cc-h", endWinA, ha.WindowCred, ha.Visit)); err != nil || !res.Marked {
		t.Fatalf("창 A 의 끝 = %+v %v", res, err)
	}
	hw := f.launchIn(t, f.devA, takeWinID, "cc-h", "")
	f.win = store.LaunchWindow{Window: takeWinID, Cred: hw.WindowCred}
	f.r = f.launchIn(t, f.devA, takeWinID, "cc-r", hw.WindowCred).Session.ID

	fail := func(t *testing.T, ended, ifClosed string, want int) {
		t.Helper()
		_, err := f.take(f.devA, f.r, "cc-r", "t", f.win)
		if why := refusedWhy(err); why != judge.TakeHolderOpenElsewhere {
			t.Fatalf("= %q %v", why, err)
		}
		if n := countRows(t, f.st, `SELECT count(*) FROM event WHERE kind = 'item.claim.fail' AND payload::jsonb->>'take' = 'true'
			AND payload::jsonb->>'why' = 'holder_open_elsewhere' AND payload::jsonb->>'holder_end' = 'window_left'
			AND (payload::jsonb->>'holder_end_age_s')::bigint >= 0 AND NOT payload::jsonb ? 'holder_end_err'
			AND payload::jsonb->>'holder_elsewhere_open' = '1' AND payload::jsonb->>'holder_elsewhere_session_end' = $1
			AND payload::jsonb->>'take_if_end_closed' = $2`, ended, ifClosed); n != want {
			t.Fatalf("끝 관측을 실은 실패 계측(다른 곳 종료 훅 끝 %s · 반사실 %s) %d", ended, ifClosed, n)
		}
	}
	fail(t, "1", judge.EndClosedYes, 1)
	// 다른 곳 방문의 끝이 프로세스 사라짐뿐이면 반사실에 안 든다(버린 정책은 「session_end 가 닫는다」다).
	rawExec(t, f.st, `UPDATE conversation_end SET how = 'process_gone', reason = NULL`)
	fail(t, "0", judge.EndClosedNo, 1)
	rawExec(t, f.st, `DELETE FROM conversation_end`)
	fail(t, "0", judge.EndClosedNo, 2)
	// 쥔 쪽을 보기 전의 거절(요청 쪽)은 끝 관측 칸이 없다.
	if _, err := f.takeAt(f.devA, f.r, "cc-r", "t", f.win, 1); refusedWhy(err) != judge.TakeStaleVisit {
		t.Fatalf("늦은 방문 = %v", err)
	}
	if n := countRows(t, f.st, `SELECT count(*) FROM event WHERE kind = 'item.claim.fail' AND payload::jsonb->>'why' = 'stale_visit'
		AND payload::jsonb->>'holder_end' IS NULL`); n != 1 {
		t.Fatalf("요청 쪽 거절의 계측 %d", n)
	}
}

// 「다른 창에서 재개한 뒤 앞 창을 닫음」 길(리뷰의 중요 순서): H 가 창 A 에 열린 채 창 W 에서 재개되고(W 의 방문이 H 의 최신), W 에서 /clear 로
// R 이 들어온 뒤에야 창 A 가 닫힌다. 창 A 의 종료 훅 보고는 최신이 아닌 방문의 늦은 끝이지만 증표로 증명된 그 방문에 표지로 붙고(stale 사건과
// 함께), 그 뒤 R 의 넘겨받기 거절(holder_open_elsewhere - 판정은 그대로)의 반사실은 yes 다. 표시는 최신 방문(W - 창 떠남)만이다.
func TestTakeRefusalCountsALateEndOfTheOtherWindow(t *testing.T) {
	f := takeFix{ownerSvc: newOwnerSvc(t)}
	addItem(t, f.s, "p", "t", nil, nil)
	ha := f.launchIn(t, f.devA, endWinA, "cc-h", "")
	f.h = ha.Session.ID
	if res, err := f.s.Pick(f.devA, PickInput{Project: "p", SessionID: f.h, SessionCC: "cc-h", ItemID: "t"}); err != nil || res.Mode != PickClaimed {
		t.Fatalf("H 의 선점: %v", err)
	}
	hw := f.launchIn(t, f.devA, takeWinID, "cc-h", "")
	f.win = store.LaunchWindow{Window: takeWinID, Cred: hw.WindowCred}
	f.r = f.launchIn(t, f.devA, takeWinID, "cc-r", hw.WindowCred).Session.ID
	res, err := f.s.ConversationEnded(f.devA, endOf("cc-h", endWinA, ha.WindowCred, ha.Visit))
	if err != nil || !res.Marked || !res.Stale {
		t.Fatalf("창 A 의 늦은 끝 = %+v %v", res, err)
	}
	if n := countRows(t, f.st, `SELECT count(*) FROM conversation_end WHERE entered_seq = $1 AND how = 'session_end'`, ha.Visit); n != 1 {
		t.Fatalf("늦은 끝이 그 방문의 표지 %d 행", n)
	}
	if n := countRows(t, f.st, `SELECT count(*) FROM event WHERE kind = 'conversation.ended' AND payload::jsonb->>'stale' = 'true'
		AND (payload::jsonb->>'visit')::bigint = $1 AND payload::jsonb->>'held' IS NULL`, ha.Visit); n != 1 {
		t.Fatalf("늦은 끝의 stale 사건 %d", n)
	}
	// 같은 늦은 끝을 다시 보내도 표지 · 사건은 그대로다.
	if again, err := f.s.ConversationEnded(f.devA, endOf("cc-h", endWinA, ha.WindowCred, ha.Visit)); err != nil || !again.Duplicate || !again.Stale || again.Marked {
		t.Fatalf("되풀이 = %+v %v", again, err)
	}
	if n := countRows(t, f.st, `SELECT count(*) FROM event WHERE kind = 'conversation.ended'`); n != 1 {
		t.Fatalf("되풀이 뒤 끝 사건 %d", n)
	}
	_, err = f.take(f.devA, f.r, "cc-r", "t", f.win)
	if why := refusedWhy(err); why != judge.TakeHolderOpenElsewhere {
		t.Fatalf("= %q %v", why, err)
	}
	if n := countRows(t, f.st, `SELECT count(*) FROM event WHERE kind = 'item.claim.fail' AND payload::jsonb->>'why' = 'holder_open_elsewhere'
		AND payload::jsonb->>'holder_end' = 'window_left' AND payload::jsonb->>'holder_elsewhere_open' = '1'
		AND payload::jsonb->>'holder_elsewhere_session_end' = '1' AND payload::jsonb->>'take_if_end_closed' = 'yes'`); n != 1 {
		t.Fatalf("늦은 끝을 센 반사실 %d", n)
	}
	var te *TakeRefusedError
	if !errors.As(err, &te) || !strings.Contains(te.Message(), "그 창을 떠났다") || strings.Contains(te.Message(), "끝났다고 보고됐다") {
		t.Fatalf("거절 글이 앞 방문의 끝을 보였다: %v", err)
	}
}

// 남의 계정 · 기기 카드가 쥔 선점의 넘겨받기 거절(other_device)에는 끝 관측을 싣지 않는다 - 그 기기 대화의 방문 · 끝을 요청자의 사건에 남기지
// 않는다. 같은 계정의 다른 기기도 남의 기기다. 이 기기 카드의 쥔 쪽 거절은 싣는다(위 거름이 모든 거절을 막은 게 아니다).
func TestTakeRefusalOnAnotherDeviceCarriesNoHolderEnd(t *testing.T) {
	f := newTakeFix(t)
	addItem(t, f.s, "p", "o", nil, nil)
	if _, err := f.s.Pick(f.devA2, PickInput{Project: "p", SessionID: f.a4, ItemID: "o"}); err != nil {
		t.Fatal(err)
	}
	if _, err := f.take(f.devA, f.r, "cc-r", "o", f.win); refusedWhy(err) != judge.TakeOtherDevice {
		t.Fatalf("다른 기기의 선점 = %v", err)
	}
	if n := countRows(t, f.st, `SELECT count(*) FROM event WHERE kind = 'item.claim.fail' AND payload::jsonb->>'why' = 'other_device'`); n != 1 {
		t.Fatalf("other_device 실패 계측 %d", n)
	}
	if n := countRows(t, f.st, `SELECT count(*) FROM event WHERE kind = 'item.claim.fail' AND payload::jsonb->>'why' = 'other_device'
		AND (payload::jsonb ? 'holder_end' OR payload::jsonb ? 'holder_elsewhere_open' OR payload::jsonb ? 'take_if_end_closed')`); n != 0 {
		t.Fatalf("다른 기기 카드의 거절에 끝 관측 %d", n)
	}
	// 이 기기 카드의 쥔 쪽 거절(쥔 대화가 그 창의 지금 방문 - 넘겨받기 전 상태로 되돌린다)은 싣는다.
	g := takeFix{ownerSvc: newOwnerSvc(t)}
	addItem(t, g.s, "p", "t", nil, nil)
	g.h = g.launch(t, g.devA, "cc-h", "").Session.ID
	if _, err := g.s.Pick(g.devA, PickInput{Project: "p", SessionID: g.h, SessionCC: "cc-h", ItemID: "t"}); err != nil {
		t.Fatal(err)
	}
	hw := g.launchIn(t, g.devA, endWinA, "cc-r", "")
	if _, err := g.s.Take(g.devA, TakeInput{Project: "p", SessionID: hw.Session.ID, SessionCC: "cc-r", ItemID: "t",
		Window: store.LaunchWindow{Window: endWinA, Cred: hw.WindowCred}, Visit: hw.Visit}); refusedWhy(err) == "" {
		t.Fatalf("다른 창의 쥔 대화 = %v", err)
	}
	if n := countRows(t, g.st, `SELECT count(*) FROM event WHERE kind = 'item.claim.fail' AND payload::jsonb->>'take' = 'true'
		AND payload::jsonb ? 'holder_end' AND NOT payload::jsonb ? 'take_if_end_closed'`); n != 1 {
		t.Fatalf("이 기기 카드의 쥔 쪽 거절(holder_open_elsewhere 아님 - 반사실 칸 없음)에 끝 관측 %d", n)
	}
}

// 계측 읽기가 실패해도(여기서는 끝 표지 표를 숨겨 그 질의가 드라이버 오류를 낸다 - PG 는 저장점 없이 이어 가면 트랜잭션 전체를 버린다) 사람
// 회수는 커밋되고(선점 반납 · 판단 하나 · 시도 사건에 unread), 넘겨받기 거절은 409 와 원래 사유(why) 그대로다(실패 계측에 unread · 반사실
// unknown).
func TestEndMeasureReadFailureKeepsReclaimAndRefusal(t *testing.T) {
	hide := func(t *testing.T, f takeFix) {
		t.Helper()
		rawExec(t, f.st, `ALTER TABLE conversation_end RENAME TO conversation_end_hidden`)
	}
	t.Run("사람 회수", func(t *testing.T) {
		f := newTakeFix(t)
		hide(t, f)
		before := f.ledgerOf(t, "t")
		res, err := f.s.ReclaimClaim(f.devA, "p", "t", "사람", "보드를 보고 회수한다")
		if err != nil || res.Holder != f.h {
			t.Fatalf("계측 실패가 회수를 막았다: %+v %v", res, err)
		}
		if got := f.ledgerOf(t, "t"); got.holder != "" || got.judgments != before.judgments+1 {
			t.Fatalf("회수 자국 %+v(앞 %+v)", got, before)
		}
		if n := countRows(t, f.st, `SELECT count(*) FROM event WHERE kind = 'claim.reclaim' AND payload::jsonb->>'via' IS NULL
			AND payload::jsonb->>'holder_end' = 'unread' AND payload::jsonb->>'holder_window_successor' = 'unknown'
			AND NOT payload::jsonb ? 'holder_end_age_s' AND payload::jsonb->>'holder_end_err' = '42P01' AND payload::jsonb->>'tx' = 'committed'`); n != 1 {
			t.Fatalf("unread 회수 사건 %d", n)
		}
	})
	t.Run("넘겨받기 거절", func(t *testing.T) {
		f := takeFix{ownerSvc: newOwnerSvc(t)}
		addItem(t, f.s, "p", "t", nil, nil)
		ha := f.launchIn(t, f.devA, endWinA, "cc-h", "")
		f.h = ha.Session.ID
		if _, err := f.s.Pick(f.devA, PickInput{Project: "p", SessionID: f.h, SessionCC: "cc-h", ItemID: "t"}); err != nil {
			t.Fatal(err)
		}
		hw := f.launchIn(t, f.devA, takeWinID, "cc-h", "")
		f.win = store.LaunchWindow{Window: takeWinID, Cred: hw.WindowCred}
		f.r = f.launchIn(t, f.devA, takeWinID, "cc-r", hw.WindowCred).Session.ID
		hide(t, f)
		_, err := f.take(f.devA, f.r, "cc-r", "t", f.win)
		var refused *TakeRefusedError
		if !errors.As(err, &refused) || refused.Why != judge.TakeHolderOpenElsewhere || refused.Code() != CodeTakeRefused {
			t.Fatalf("계측 실패가 거절을 바꿨다: %v", err)
		}
		if n := countRows(t, f.st, `SELECT count(*) FROM event WHERE kind = 'item.claim.fail' AND payload::jsonb->>'take' = 'true'
			AND payload::jsonb->>'why' = 'holder_open_elsewhere' AND payload::jsonb->>'holder_end' = 'unread'
			AND payload::jsonb->>'take_if_end_closed' = 'unknown' AND payload::jsonb->>'holder_end_err' = '42P01'`); n != 1 {
			t.Fatalf("unread 거절 계측 %d", n)
		}
	})
}

// 사람 회수의 시도 사건이 그 순간 쥔 대화의 끝 관측(holder_end)과 그 창에 넘겨받을 수 있는 다음 방문이 있었나(holder_window_successor)를 싣는다:
// 같은 창에 다음 방문이 들어온 H 는 yes · 창 떠남, 그 창의 지금 방문인 H 는 no · none, 창 기록이 없는 대화는 unknown · none.
func TestReclaimCountsTheHolderEnd(t *testing.T) {
	reclaim := func(t *testing.T, f takeFix, item, holder string) (successor, end string) {
		t.Helper()
		if _, err := f.s.ReclaimClaim(f.devA, "p", item, "사람", "보드를 보고 회수한다"); err != nil {
			t.Fatal(err)
		}
		if err := f.st.DB().QueryRow(`SELECT payload::jsonb->>'holder_window_successor', payload::jsonb->>'holder_end' FROM event WHERE kind = 'claim.reclaim' AND payload::jsonb->>'item' = $1 AND payload::jsonb->>'holder' = $2
			AND payload::jsonb->>'via' IS NULL`, item, holder).Scan(&successor, &end); err != nil {
			t.Fatal(err)
		}
		return successor, end
	}
	t.Run("같은 창의 다음 방문", func(t *testing.T) {
		f := newTakeFix(t)
		if s, e := reclaim(t, f, "t", f.h); s != judge.SuccessorYes || e != judge.EndWindowLeft {
			t.Fatalf("= %s %s", s, e)
		}
		if n := countRows(t, f.st, `SELECT count(*) FROM event WHERE kind = 'claim.reclaim' AND (payload::jsonb->>'holder_end_age_s')::bigint >= 0`); n != 1 {
			t.Fatalf("끝 관측의 나이 %d", n)
		}
	})
	t.Run("지금 방문인 쥔 대화", func(t *testing.T) {
		f := takeFix{ownerSvc: newOwnerSvc(t)}
		addItem(t, f.s, "p", "t", nil, nil)
		f.h = f.launch(t, f.devA, "cc-h", "").Session.ID
		if _, err := f.s.Pick(f.devA, PickInput{Project: "p", SessionID: f.h, SessionCC: "cc-h", ItemID: "t"}); err != nil {
			t.Fatal(err)
		}
		if s, e := reclaim(t, f, "t", f.h); s != judge.SuccessorNo || e != judge.EndNone {
			t.Fatalf("= %s %s", s, e)
		}
	})
	t.Run("창 기록 없음", func(t *testing.T) {
		f := takeFix{ownerSvc: newOwnerSvc(t)} // a1 이 x 를 쥐었다(창 없이 연 카드) - 끝도 「없음」이 아니라 「창 기록 없음」(모름)이다
		if s, e := reclaim(t, f, "x", f.a1); s != judge.SuccessorUnknown || e != judge.EndNoRecord {
			t.Fatalf("= %s %s", s, e)
		}
	})
}

// 끝 계측 읽기가 트랜잭션 전체의 오류로 끝나면(ctx 끝 - 저장점을 만들거나 되돌리지 못함) unread 로 접지 않고 오류로 올린다: 흡수하면 뒤 문장이
// 다른 까닭으로 실패한다(store.AsideValue 의 err 갈래).
func TestHolderEndOfRaisesATransactionFailure(t *testing.T) {
	f := newTakeFix(t)
	ctx, cancel := context.WithCancel(f.devA)
	var obs holderEndObs
	var got error
	err := f.st.Tx(ctx, func(tx *store.Tx) error {
		cancel()
		obs, got = f.s.holderEndOf(ctx, tx, f.h)
		return got
	})
	if got == nil || err == nil || obs.Unread || obs.End != "" {
		t.Fatalf("ctx 가 끝난 끝 계측 = %+v · %v · Tx %v", obs, got, err)
	}
	if !errors.Is(got, context.Canceled) {
		t.Fatalf("오류가 ctx 끝을 안 품었다: %v", got)
	}
}

// 서비스 층도 끝 보고 결과의 계약을 지킨다: 원장 결과(store.EndResult)의 칸마다 같은 이름의 응답 칸이 있고, 그 칸 하나만 참인 원장 결과는 그
// 칸 하나만 참인 응답(JSON 에도 그 칸이 참)이 된다. 원장에 칸이 늘면 응답이 그 칸을 잃지 않는지 여기서 잰다.
func TestEndResultCarriesEveryLedgerFlag(t *testing.T) {
	st := reflect.TypeOf(store.EndResult{})
	rt := reflect.TypeOf(ConversationEndResult{})
	if st.NumField() != rt.NumField() || st.NumField() < 4 {
		t.Fatalf("원장 칸 %d · 응답 칸 %d", st.NumField(), rt.NumField())
	}
	for i := range st.NumField() {
		name := st.Field(i).Name
		f, ok := rt.FieldByName(name)
		if !ok {
			t.Fatalf("응답에 %s 칸이 없다", name)
		}
		var in store.EndResult
		reflect.ValueOf(&in).Elem().Field(i).SetBool(true)
		out := reflect.ValueOf(endResultOf(in))
		for j := range rt.NumField() {
			if got := out.Field(j).Bool(); got != (rt.Field(j).Name == name) {
				t.Fatalf("원장 %s 만 참인데 응답 %s = %v", name, rt.Field(j).Name, got)
			}
		}
		raw, _ := json.Marshal(endResultOf(in))
		var m map[string]any
		tag, _, _ := strings.Cut(f.Tag.Get("json"), ",")
		if json.Unmarshal(raw, &m) != nil || m[tag] != true {
			t.Fatalf("원장 %s 만 참인데 JSON %s", name, raw)
		}
	}
}
