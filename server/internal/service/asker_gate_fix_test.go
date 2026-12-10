package service

import (
	"errors"
	"testing"
	"time"

	"github.com/kweiza/flightdeck/internal/auth"
	"github.com/kweiza/flightdeck/internal/judge"
	"github.com/kweiza/flightdeck/internal/model"
)

// 물은 차례 관문의 가장자리: 물은 대화의 재개가 그 차례 답을 확인하고, 이미 running 인 카드에 다시 다는 running 이 띄운 대화를 안 바꾸며,
// 차례 조건을 실은 마무리는 닫힌 카드에서 순서와 무관하게 turn_changed 이고, 가른 수신함은 보이는 몫의 미확인 수를 따로 싣는다.

// 물은 대화가 선점을 쥔 채 물었으면 답을 받은 뒤의 pick 은 재개다 - 그 재개가 이 대화 계정 몫의 지금 차례 답을 확인한다(acked claim). 다른
// 대화가 쥔 선점의 재개(선점 행 예외)는 답의 수신권이 아니라 확인하지 않는다. 재개는 둘 다 그대로 재개다(쓰기 0 - 확인 흔적만). 철회된
// 주체의 재개는 재인가에서 선다.
func TestResumeByTheAskerAcksTheTurnsAnswer(t *testing.T) {
	f := newAckFixture(t)
	proj, far := f.id["proj"], f.id["far"]
	f.card(t, "rs-own", proj, true)
	f.beat(t, proj)
	if _, err := f.s.Pick(ownerDevice(), PickInput{Project: "p", SessionID: proj, ItemID: "rs-own"}); err != nil {
		t.Fatal(err)
	}
	own := plantTurn(t, f.st, "rs-own", i64(openTurnOf(t, f.st, "rs-own").Turn), "owner")
	res, err := f.s.Pick(ownerDevice(), PickInput{Project: "p", SessionID: proj, ItemID: "rs-own"})
	if err != nil || res.Mode != PickResumed {
		t.Fatalf("물은 대화의 재개: %v %v", res.Mode, err)
	}
	if got := markOf(t, f.st, own, "owner"); got != "acked claim" {
		t.Fatalf("물은 대화의 재개 뒤 답 %q(want acked claim)", got)
	}

	f.card(t, "rs-held", far, false)
	if _, err := f.s.Pick(farDevice(), PickInput{Project: "p", SessionID: far, ItemID: "rs-held"}); err != nil {
		t.Fatal(err)
	}
	f.label(t, proj, "rs-held", []string{judge.StatusHuman}, nil) // 남이 쥔 카드에 물은 대화가 묻는다(처음 묻기)
	if a := openTurnOf(t, f.st, "rs-held").Asked.Asker; a == nil || a.ID != proj {
		t.Fatalf("전제: 물은 세션 %+v(want %s)", a, proj)
	}
	held := plantTurn(t, f.st, "rs-held", i64(openTurnOf(t, f.st, "rs-held").Turn), "owner")
	res, err = f.s.Pick(farDevice(), PickInput{Project: "p", SessionID: far, ItemID: "rs-held"})
	if err != nil || res.Mode != PickResumed {
		t.Fatalf("선점자의 재개: %v %v", res.Mode, err)
	}
	if got := markOf(t, f.st, held, "owner"); got != "open" {
		t.Fatalf("물은 대화가 아닌 선점자의 재개가 답을 %q 로 쳤다(want 미확인)", got)
	}

	// 재개도 확인 흔적 앞에 주체를 다시 인가한다 - 철회된 기기 토큰의 재개는 401 이고 답 · 선점이 그대로다.
	rawExec(t, f.st, `UPDATE machine SET token_hash = 'th-rotated' WHERE id = 'm'`)
	if _, err := f.s.Pick(ownerDevice(), PickInput{Project: "p", SessionID: proj, ItemID: "rs-own"}); !errors.Is(err, auth.ErrActorGone) {
		t.Fatalf("철회된 주체의 재개 = %v, 재인가 거절(401)이어야 한다", err)
	}
	rawExec(t, f.st, `UPDATE machine SET token_hash = 'th-o' WHERE id = 'm'`)
}

// 이미 status:running 인 카드에 다른 세션이 running 을 다시 달아도 띄운 세션 · 띄운 대화(dispatched_by · dispatched_cc)는 처음 띄운 쪽
// 그대로다 - 그래서 그 뒤 무인 작업자(자기 cc, 조정 세션 아님)가 물으면 물은 세션은 실제로 띄운 대화다.
func TestRunningAgainKeepsTheDispatcher(t *testing.T) {
	f := newGateFixture(t)
	proj, sub := f.id["proj"], f.id["sub"]
	f.card(t, "dd", proj, false)
	f.label(t, proj, "dd", []string{judge.StatusRunning}, nil)
	f.label(t, sub, "dd", []string{judge.StatusRunning}, nil)
	var by, cc string
	if err := f.st.DB().QueryRow(`SELECT coalesce(dispatched_by, ''), coalesce(dispatched_cc, '') FROM item WHERE project = 'p' AND id = 'dd'`).
		Scan(&by, &cc); err != nil {
		t.Fatal(err)
	}
	if by != proj || cc != "cc-p" {
		t.Fatalf("다시 단 running 뒤 띄운 세션 %q · 대화 %q(want %s · cc-p 그대로)", by, cc, proj)
	}
	w, _, err := f.st.OpenSessionAs(ctx(), "p", "m", "/w/worker", "cc-w", "", model.HarnessClaude, time.Time{})
	if err != nil {
		t.Fatal(err)
	}
	f.label(t, w.ID, "dd", []string{judge.StatusHuman}, []string{judge.StatusRunning})
	if a := openTurnOf(t, f.st, "dd").Asked.Asker; a == nil || a.ID != proj {
		t.Fatalf("무인 작업자가 물은 차례의 물은 세션 %+v(want 처음 띄운 %s)", a, proj)
	}
}

// 차례 조건(expect_turn)을 실은 마무리는 닫힌 카드(done · dropped)에서 turn_changed 다 - 남이 잠금 밖 앞 관문 전에 닫았든, 앞 관문과 쓰기
// 잠금 사이에 닫았든 같다. 자국(판단 · 시도 이벤트)은 그대로다.
func TestFinishExpectTurnOnAClosedCardIsTurnChanged(t *testing.T) {
	f := newGateFixture(t)
	proj, far := f.id["proj"], f.id["far"]
	finish := func(sess, item string, outcome model.ItemState, expect int64) error {
		in := FinishInput{Project: "p", SessionID: sess, ItemID: item, Outcome: outcome, Title: "t", Body: "끝", ExpectTurn: expect}
		if outcome == model.ItemDropped {
			in.CloseReason = "그만"
		}
		_, err := f.s.Finish(ctx(), in)
		return err
	}
	for _, outcome := range []model.ItemState{model.ItemDone, model.ItemDropped} {
		for _, between := range []bool{false, true} {
			id := "ct-" + string(outcome)
			if between {
				id += "-between"
			}
			f.card(t, id, proj, true)
			turn := openTurnOf(t, f.st, id).Turn
			closeIt := func() {
				if err := finish(proj, id, outcome, 0); err != nil {
					t.Fatalf("%s 닫기: %v", id, err)
				}
			}
			if between {
				f.s.afterGate = func() { f.s.afterGate = nil; closeIt() }
			} else {
				closeIt()
			}
			err := finish(far, id, model.ItemDone, turn)
			f.s.afterGate = nil
			var tc *TurnChangedError
			if !errors.As(err, &tc) || tc.Expect != turn || tc.Turn != 0 {
				t.Fatalf("%s: 닫힌 카드의 차례 조건 마무리 %T %v(want turn_changed, 지금 차례 0)", id, err, err)
			}
			if got := f.ledgerOf(t, id); got.finishEv != 1 || got.finishFail != 0 || got.judgments != 1 || got.state != outcome {
				t.Fatalf("%s: 자국 %+v(want 닫은 마무리 하나뿐 - 시도 1 · 판단 1 · 실패 0 · %s)", id, got, outcome)
			}
		}
	}
}

// 같은 차례 조건 + 살아 있는 남의 마무리는 turn_changed 가 아니라 asker_only 다(차례가 그대로라 관문이 판정한다) - 자국 0.
func TestExpectTurnSameTurnLiveOtherIsAskerOnly(t *testing.T) {
	f := newGateFixture(t)
	proj, far := f.id["proj"], f.id["far"]
	f.card(t, "st-e", proj, true)
	f.beat(t, proj)
	turn := openTurnOf(t, f.st, "st-e").Turn
	_, err := f.s.Finish(ctx(), FinishInput{Project: "p", SessionID: far, ItemID: "st-e", Outcome: model.ItemDone, Title: "t", Body: "끝",
		ExpectTurn: turn})
	if ao := asAskerOnly(t, "같은 차례 + 산 남", err); ao.Turn != turn {
		t.Fatalf("asker_only 차례 %d, want %d", ao.Turn, turn)
	}
	if got := f.ledgerOf(t, "st-e"); got.finishEv != 0 || got.state != model.ItemOpen {
		t.Fatalf("자국 %+v", got)
	}
}

// 가른 수신함의 scope 는 읽은 범위에서 이 대화에 보이는 몫의 미확인 수(unacked)와 숨긴 남의 몫(hidden_notifications)을 따로 싣는다 - 알림
// 칸의 unacked 는 계정 전체 그대로다. 물은 대화가 부르면 그 답이 보이는 몫이다.
func TestSplitInboxCountsTheVisibleShare(t *testing.T) {
	f := newAckFixture(t)
	proj := f.id["proj"]
	f.card(t, "sv-a", proj, true)
	f.beat(t, proj)
	f.humanDone(t, "p", "sv-a")
	for _, c := range []struct {
		forCC          string
		mine, hidden   int
		items, account int
	}{{"cc-s", 0, 1, 0, 1}, {"cc-p", 1, 0, 1, 1}} {
		got, err := f.s.InboxNotify(ownerDevice(), InboxQuery{Project: "p", ForCC: c.forCC})
		if err != nil {
			t.Fatal(err)
		}
		if sc := got.Scope; sc == nil || sc.Unacked != c.mine || sc.HiddenNotifications != c.hidden ||
			len(got.Notifications.Items) != c.items || got.Notifications.Unacked != c.account {
			t.Fatalf("for_cc=%s: scope %+v · 보인 알림 %d · 계정 전체 %d(want 몫 %d · 숨김 %d · %d · %d)", c.forCC, got.Scope,
				len(got.Notifications.Items), got.Notifications.Unacked, c.mine, c.hidden, c.items, c.account)
		}
	}
}

// 차례가 정말 끝난 카드(물은 대화가 running 을 달았다)의 답은 일반 활동(판단)이 확인한다 - 거름은 지금 열린 차례만이다. 물은 세션 「없음」
// 차례 카드를 다른 세션이 닫으면 지금 차례 답은 닫은 계정 몫 확인 · 다른 계정 몫 처리됨이다(열린 갈래는 예전처럼).
func TestEndedTurnAndNullAskerCloseAckAsBefore(t *testing.T) {
	f := newAckFixture(t)
	proj, sub := f.id["proj"], f.id["sub"]
	f.card(t, "en-run", proj, true)
	ended := plantTurn(t, f.st, "en-run", i64(openTurnOf(t, f.st, "en-run").Turn), "owner")
	if _, err := f.s.SetLabels(ownerDevice(), LabelInput{Project: "p", SessionID: proj, ItemID: "en-run", Add: []string{judge.StatusRunning}}); err != nil {
		t.Fatal(err)
	}
	if open := openTurnOf(t, f.st, "en-run"); open.Turn != 0 {
		t.Fatalf("전제: running 뒤 열린 차례 %d", open.Turn)
	}
	if _, err := f.s.Note(ownerDevice(), NoteInput{Project: "p", SessionID: proj, Kind: model.JudgmentDecision, Title: "t", Body: "b",
		Links: []model.JudgmentLink{{TargetKind: "item", TargetID: "en-run"}}}); err != nil {
		t.Fatal(err)
	}
	if got := markOf(t, f.st, ended, "owner"); got != "acked judgment" {
		t.Fatalf("끝난 차례의 답 %q(want acked judgment)", got)
	}

	f.card(t, "en-null", "", true)
	null := plantTurn(t, f.st, "en-null", i64(openTurnOf(t, f.st, "en-null").Turn), "owner", "alice")
	if _, err := f.s.Finish(ownerDevice(), FinishInput{Project: "p", SessionID: sub, ItemID: "en-null", Outcome: model.ItemDone, Title: "t",
		Body: "끝"}); err != nil {
		t.Fatal(err)
	}
	if o, a := markOf(t, f.st, null, "owner"), markOf(t, f.st, null, "alice"); o != "acked close" || a != "handled close" {
		t.Fatalf("물은 세션 없음 차례를 남이 닫은 뒤 owner %q · alice %q(want acked close · handled close)", o, a)
	}
}
