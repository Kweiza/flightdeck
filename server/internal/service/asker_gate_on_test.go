package service

import (
	"context"
	"errors"
	"slices"
	"testing"
	"time"

	"github.com/kweiza/flightdeck/internal/auth"
	"github.com/kweiza/flightdeck/internal/board"
	"github.com/kweiza/flightdeck/internal/judge"
	"github.com/kweiza/flightdeck/internal/model"
	"github.com/kweiza/flightdeck/internal/store"
)

// 물은 차례 관문을 켠 판: 물은 대화가 살아 있는 동안 남의 새 선점 · finish · 사람 상태 꼬리표 · 답 손 확인은 409 asker_only 이고 원장
// 변화가 0 이다(pick 은 실패 계측 하나). 물은 대화 · 선점 행의 마무리 · 열린 쪽(차례 밖 · 물은 세션 「없음」 · 유예 지남 · 세션 없는 쓰기)은
// 지난다.

func asAskerOnly(t *testing.T, what string, err error) *AskerOnlyError {
	t.Helper()
	var ao *AskerOnlyError
	if !errors.As(err, &ao) {
		t.Fatalf("%s: 409 asker_only(AskerOnlyError)여야 한다: %T %v", what, err, err)
	}
	return ao
}

func (f *gateFixture) beat(t *testing.T, sess string) time.Time {
	t.Helper()
	if err := f.s.Beat(ctx(), sess, model.SignalPrompt, nil); err != nil {
		t.Fatal(err)
	}
	return f.clk.now()
}

// gateLedger 는 카드 하나의 쓰기 자국이다: 선점 행 · item.claim · 물은 차례 원인의 item.claim.fail · item.finish(.fail) · 카드에 걸린 판단 · 상태.
type gateLedger struct {
	claims, claimEv, claimFail, finishEv, finishFail, judgments int
	state                                                       model.ItemState
}

func (f *gateFixture) ledgerOf(t *testing.T, item string) gateLedger {
	t.Helper()
	ev := func(kind string, extra string) int {
		return countRows(t, f.st, `SELECT count(*) FROM event WHERE kind = $1 AND payload::jsonb->>'item' = $2`+extra, kind, item)
	}
	return gateLedger{
		claims:     countRows(t, f.st, `SELECT count(*) FROM claim WHERE project = 'p' AND item_id = $1`, item),
		claimEv:    ev("item.claim", ""),
		claimFail:  ev("item.claim.fail", ` AND payload::jsonb->>'cause' = 'asker-only'`),
		finishEv:   ev("item.finish", ""),
		finishFail: ev("item.finish.fail", ""),
		judgments: countRows(t, f.st, `SELECT count(*) FROM judgment_link WHERE target_kind = 'item' AND target_id = $1
			AND COALESCE(target_project, 'p') = 'p'`, item),
		state: f.itemOf(t, item).State,
	}
}

// 새 선점: 살아 있는 남은 409(선점 · item.claim 0, item.claim.fail 하나 - 원인 asker-only), 물은 대화 · 그 대화의 --resume 행은 지나고, 자기
// cc 의 무인 작업자는 그 카드를 물은 대화가 띄웠어도 막힌다(대변은 같은 대화뿐 - 띄움 기록으로 접지 않는다). 철회된 주체는 관문의
// current 대신 401 이다(잠금 안 재인가가 관문 앞). 유예가 지나면 같은 요청이 선다. 쥔 선점의 재개는 관문을 안 탄다.
func TestAskerGateRefusesAnotherConversationsPick(t *testing.T) {
	f := newAckFixture(t)
	proj, far := f.id["proj"], f.id["far"]
	resume, _, err := f.st.OpenSessionAs(ctx(), "p", "m", "/w/proj-resume", "cc-p", "", model.HarnessClaude, time.Time{})
	if err != nil {
		t.Fatal(err)
	}
	worker, _, err := f.st.OpenSessionAs(ctx(), "p", "m", "/w/worker", "cc-worker", "", model.HarnessClaude, time.Time{})
	if err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{"c-other", "c-self", "c-resume", "c-worker", "c-revoked"} {
		f.card(t, id, proj, true)
	}
	rawExec(t, f.st, `UPDATE item SET dispatched_by = '`+proj+`' WHERE project = 'p' AND id = 'c-worker'`)
	t0 := f.beat(t, proj)

	_, err = f.s.Pick(ctx(), PickInput{Project: "p", SessionID: far, ItemID: "c-other"})
	ao := asAskerOnly(t, "살아 있는 남의 pick", err)
	if ao.Op != judge.GatePick || ao.Turn <= 0 || ao.Asker.CC != "cc-p" || !ao.AliveUntil.Equal(t0.Add(judge.AskerGrace)) {
		t.Fatalf("거절 내용 %+v", ao)
	}
	if got := f.ledgerOf(t, "c-other"); got.claims != 0 || got.claimEv != 0 || got.claimFail != 1 || got.state != model.ItemOpen {
		t.Fatalf("거절된 pick 의 자국 %+v - 선점 · item.claim 0, item.claim.fail(asker-only) 하나여야 한다", got)
	}
	_, err = f.s.Pick(ctx(), PickInput{Project: "p", SessionID: worker.ID, ItemID: "c-worker"})
	asAskerOnly(t, "물은 대화가 띄운 카드의 자기 cc 무인 작업자", err)
	rawExec(t, f.st, `UPDATE machine SET token_hash = 'th-rotated' WHERE id = 'm2'`)
	_, err = f.s.Pick(farDevice(), PickInput{Project: "p", SessionID: far, ItemID: "c-revoked"})
	if !errors.Is(err, auth.ErrActorGone) || errors.As(err, &ao) {
		t.Fatalf("철회된 주체의 pick = %v, 재인가 거절(401)이어야 한다", err)
	}
	rawExec(t, f.st, `UPDATE machine SET token_hash = 'th-o2' WHERE id = 'm2'`)

	for _, c := range []struct{ name, sess, item string }{
		{"물은 세션", proj, "c-self"}, {"같은 cc 의 --resume 행", resume.ID, "c-resume"},
	} {
		if _, err := f.s.Pick(ctx(), PickInput{Project: "p", SessionID: c.sess, ItemID: c.item}); err != nil {
			t.Fatalf("%s 의 pick: %v", c.name, err)
		}
	}

	f.clk.add(judge.AskerGrace)
	if _, err := f.s.Pick(ctx(), PickInput{Project: "p", SessionID: far, ItemID: "c-other"}); err != nil {
		t.Fatalf("유예 뒤 같은 pick: %v", err)
	}
	f.beat(t, proj) // 물은 대화가 돌아와도 이미 쥔 선점의 재개는 관문을 안 탄다
	from := f.count()
	if res, err := f.s.Pick(ctx(), PickInput{Project: "p", SessionID: far, ItemID: "c-other"}); err != nil || res.Mode != PickResumed {
		t.Fatalf("재개: %v %v", res.Mode, err)
	}
	if n := f.count() - from; n != 0 {
		t.Fatalf("재개가 관문을 %d 번 불렀다", n)
	}
}

// finish: 살아 있는 남의 마무리는 409 이고 판단 · 후속 · 이벤트(시도 · 실패 계측) · 닫힘이 0 이다. 물은 대화와 선점 행의 마무리는 지나고,
// 같은 cc 의 다른 행은 선점 행이 아니라 막힌다. 철회된 주체는 관문의 current 대신 401(재인가가 관문 앞이다 - 후속 없는 finish 도).
func TestAskerGateRefusesAnotherConversationsFinish(t *testing.T) {
	f := newAckFixture(t)
	proj, far := f.id["proj"], f.id["far"]
	far2, _, err := f.st.OpenSessionAs(ctx(), "p", "m2", "/w/far2", "cc-f", "", model.HarnessClaude, time.Time{})
	if err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{"k-other", "k-self", "k-revoked"} {
		f.card(t, id, proj, true)
	}
	// far 가 차례 밖에서 둘을 쥔 뒤 물은 대화가 묻는다(조용한 물은 대화의 차례를 집으면 대기열로 far 가 물은 세션이 된다 - 선점 행이 남인
	// 차례는 이 길로만 난다).
	for _, id := range []string{"k-holder", "k-row2"} {
		f.card(t, id, proj, false)
		if _, err := f.s.Pick(ctx(), PickInput{Project: "p", SessionID: far, ItemID: id}); err != nil {
			t.Fatal(err)
		}
		f.label(t, proj, id, []string{judge.StatusHuman}, nil)
	}
	f.beat(t, proj)

	_, err = f.s.Finish(ctx(), FinishInput{Project: "p", SessionID: far, ItemID: "k-other", Outcome: model.ItemDone, Title: "t", Body: "끝",
		Followups: []FollowupInput{{ID: "k-other-next", Title: "다음", Body: "다음 일"}}})
	asAskerOnly(t, "살아 있는 남의 finish", err)
	if got := f.ledgerOf(t, "k-other"); got.finishEv != 0 || got.finishFail != 0 || got.judgments != 0 || got.state != model.ItemOpen {
		t.Fatalf("거절된 finish 의 자국 %+v", got)
	}
	if n := countRows(t, f.st, `SELECT count(*) FROM item WHERE id = 'k-other-next'`); n != 0 {
		t.Fatal("거절된 finish 의 후속이 생겼다")
	}

	_, err = f.s.Finish(ctx(), FinishInput{Project: "p", SessionID: far2.ID, ItemID: "k-row2", Outcome: model.ItemDone, Title: "t", Body: "끝"})
	asAskerOnly(t, "같은 cc 의 다른 행(선점 행 아님)", err)
	if got := f.ledgerOf(t, "k-row2"); got.claims != 1 || got.state != model.ItemClaimed || got.finishEv != 0 {
		t.Fatalf("거절된 finish 가 선점 · 상태를 건드렸다 %+v", got)
	}

	f.finish(t, far, "k-holder")
	f.finish(t, proj, "k-self")

	// 철회: 잠금 밖 인가(세션의 기계)는 지나고 잠금 안 재인가에서 끊긴다 - 관문 current 가 아니다.
	rawExec(t, f.st, `UPDATE machine SET token_hash = 'th-rotated' WHERE id = 'm2'`)
	_, err = f.s.Finish(farDevice(), FinishInput{Project: "p", SessionID: far, ItemID: "k-revoked", Outcome: model.ItemDone, Title: "t",
		Body: "끝"})
	var ao *AskerOnlyError
	if !errors.Is(err, auth.ErrActorGone) || errors.As(err, &ao) {
		t.Fatalf("철회된 주체의 finish = %v, 재인가 거절(401)이어야 한다", err)
	}
	if got := f.ledgerOf(t, "k-revoked"); got.finishEv != 0 || got.finishFail != 0 || got.state != model.ItemOpen {
		t.Fatalf("재인가 거절의 자국 %+v", got)
	}
}

// 차례 조건(expect_turn): 그 차례면 관문 판정 그대로(물은 대화는 닫는다), 다른 차례 · 끝난 차례면 409 turn_changed(쓰기 0) - 관문의
// 「아직 준비 안 됨」보다 먼저다(옛 보고가 기다렸다 새 차례를 닫지 않게).
func TestFinishExpectTurnRefusesAChangedTurn(t *testing.T) {
	f := newGateFixture(t)
	proj, far := f.id["proj"], f.id["far"]
	for _, id := range []string{"e-same", "e-other", "e-ended", "e-far"} {
		f.card(t, id, proj, true)
	}
	f.beat(t, proj)
	turn := openTurnOf(t, f.st, "e-same").Turn
	finish := func(sess, item string, expect int64) error {
		_, err := f.s.Finish(ctx(), FinishInput{Project: "p", SessionID: sess, ItemID: item, Outcome: model.ItemDone, Title: "t", Body: "끝",
			ExpectTurn: expect})
		return err
	}
	if err := finish(proj, "e-same", turn); err != nil {
		t.Fatalf("같은 차례 조건의 물은 대화 finish: %v", err)
	}
	changed := func(what string, err error, want int64) {
		t.Helper()
		var tc *TurnChangedError
		if !errors.As(err, &tc) || tc.Turn != want {
			t.Fatalf("%s: turn_changed(지금 차례 %d)여야 한다: %v", what, want, err)
		}
	}
	other := openTurnOf(t, f.st, "e-other").Turn
	changed("다른 차례", finish(proj, "e-other", other+1000), other)
	f.label(t, proj, "e-ended", []string{judge.StatusRunning}, nil) // 물은 대화가 맡아 진행 = 차례 끝
	changed("끝난 차례", finish(proj, "e-ended", openTurnOf(t, f.st, "e-far").Turn), 0)
	changed("살아 있는 남 + 다른 차례", finish(far, "e-far", 1), openTurnOf(t, f.st, "e-far").Turn)
	for _, id := range []string{"e-other", "e-ended", "e-far"} {
		if got := f.ledgerOf(t, id); got.finishEv != 0 || got.finishFail != 0 || got.state.Closed() {
			t.Fatalf("%s: turn_changed 의 자국 %+v", id, got)
		}
	}
}

// 랜딩 레인만 쥔 세션의 finish 가 관문에 막혀도(자원을 풀지 않는다) land(leave) 는 홀로 서고 다음 대기자가 레인을 얻는다.
func TestAskerOnlyFinishLeavesTheLaneToLandLeave(t *testing.T) {
	f := newGateFixture(t)
	proj, far, sub := f.id["proj"], f.id["far"], f.id["sub"]
	f.card(t, "l-card", proj, true)
	f.beat(t, proj)
	if r, err := f.s.Land(ctx(), LandInput{Project: "p", SessionID: far}); err != nil || r.State != "turn" {
		t.Fatalf("far 의 land: %+v %v", r, err)
	}
	if r, err := f.s.Land(ctx(), LandInput{Project: "p", SessionID: sub}); err != nil || r.State != "waiting" {
		t.Fatalf("sub 의 land: %+v %v", r, err)
	}
	f.label(t, sub, "l-card", []string{"area:x"}, nil) // 차례를 안 건드리는 쓰기는 지난다(대조)
	_, err := f.s.Finish(ctx(), FinishInput{Project: "p", SessionID: far, ItemID: "l-card", Outcome: model.ItemDone, Title: "t", Body: "끝"})
	asAskerOnly(t, "레인 쥔 남의 finish", err)
	if r, err := f.s.Land(ctx(), LandInput{Project: "p", SessionID: sub}); err != nil || r.State != "waiting" {
		t.Fatalf("거절된 finish 가 레인을 풀었다(sub 의 land): %+v %v", r, err)
	}
	if r, err := f.s.LandLeave(ctx(), LandLeaveInput{Project: "p", SessionID: far, Detail: "물은 세션의 몫이라 빠진다"}); err != nil ||
		r.State != "left" {
		t.Fatalf("거절 뒤 land(leave): %+v %v", r, err)
	}
	if r, err := f.s.Land(ctx(), LandInput{Project: "p", SessionID: sub}); err != nil || r.State != "turn" {
		t.Fatalf("다음 대기자의 land: %+v %v", r, err)
	}
}

// 꼬리표: 세션을 실은 남의 사람 상태 바꾸기(human → human-done)와 차례 끝 · 다시 묻기는 409, 철자만 · 다른 꼬리표는 지난다. 물은 대화 ·
// 세션 없는 쓰기는 지나고, 보드 옮기기(/act - 관문 밖)는 차례를 끝내 그 뒤 남의 pick 이 선다.
func TestAskerGateRefusesAnotherConversationsHumanLabels(t *testing.T) {
	f := newGateFixture(t)
	proj, sub, far := f.id["proj"], f.id["sub"], f.id["far"]
	for _, id := range []string{"h-1", "h-free", "h-move"} {
		f.card(t, id, proj, true)
	}
	f.beat(t, proj)
	refused := func(what string, add, rm []string) {
		t.Helper()
		before := f.itemOf(t, "h-1").Labels
		_, err := f.s.SetLabels(ctx(), LabelInput{Project: "p", SessionID: sub, ItemID: "h-1", Add: add, Rm: rm})
		asAskerOnly(t, what, err)
		if after := f.itemOf(t, "h-1").Labels; !slices.Equal(after, before) {
			t.Fatalf("%s: 거절인데 꼬리표가 %v → %v", what, before, after)
		}
	}
	refused("남의 human → human-done", []string{judge.StatusHumanDone}, []string{judge.StatusHuman})
	refused("남의 차례 끝(사람 꼬리표 빼기)", nil, []string{judge.StatusHuman})
	refused("남의 맡아 진행", []string{judge.StatusRunning}, nil)
	f.label(t, sub, "h-1", []string{"area:x"}, nil)
	f.label(t, sub, "h-1", []string{"status:owner"}, nil) // 옛 철자 - 사람 상태 그대로
	f.label(t, proj, "h-1", []string{judge.StatusHumanDone}, []string{judge.StatusHuman})
	refused("남의 다시 묻기(human-done → human)", []string{judge.StatusHuman}, []string{judge.StatusHumanDone})

	f.label(t, "", "h-free", []string{judge.StatusHumanDone}, []string{judge.StatusHuman}) // 세션 없는 쓰기(사람 셸 · 옛 보드)

	shown, err := f.s.ShowItem(ctx(), ShowInput{Project: "p", ItemID: "h-move"})
	if err != nil || shown.View == nil {
		t.Fatalf("보드 표지: %+v %v", shown.View, err)
	}
	move := actIn("h-move", board.ActMove, *shown.View)
	move.To = board.ColumnWaiting
	if _, err := f.s.HumanAct(ctx(), move); err != nil {
		t.Fatalf("보드 옮기기: %v", err)
	}
	if _, err := f.s.Pick(ctx(), PickInput{Project: "p", SessionID: far, ItemID: "h-move"}); err != nil {
		t.Fatalf("옮겨 차례가 끝난 뒤 남의 pick: %v", err)
	}
}

// 손 확인: 지금 열린 물은 차례에 묶인 답을 살아 있는 남의 세션이 확인하면 409(acked 그대로), 세션 없는 손 확인은 지난다.
func TestAskerGateRefusesAnotherConversationsAck(t *testing.T) {
	f := newAckFixture(t)
	proj, sub := f.id["proj"], f.id["sub"]
	f.card(t, "a-1", proj, true)
	f.beat(t, proj)
	turn := openTurnOf(t, f.st, "a-1").Turn
	n1 := plantTurn(t, f.st, "a-1", &turn, store.OwnerAccountID)
	n2 := plantTurn(t, f.st, "a-1", &turn, store.OwnerAccountID)
	_, err := f.s.AckNotification(ownerDevice(), NotifyAckInput{ID: n1, SessionID: sub})
	asAskerOnly(t, "남의 손 확인", err)
	if a, h := targetOf(t, f.st, n1, store.OwnerAccountID); a != "" || h != "" {
		t.Fatalf("거절된 손 확인이 %q · %q 를 남겼다", a, h)
	}
	if n := countRows(t, f.st, `SELECT count(*) FROM notification_target WHERE notification_id = $1 AND acked_at IS NULL`, n1); n != 1 {
		t.Fatal("거절된 손 확인이 확인을 적었다")
	}
	if _, err := f.s.AckNotification(ownerDevice(), NotifyAckInput{ID: n2}); err != nil {
		t.Fatalf("세션 없는 손 확인: %v", err)
	}
	if res, err := f.s.AckNotification(ownerDevice(), NotifyAckInput{ID: n1, SessionID: proj}); err != nil || res.Unchanged {
		t.Fatalf("물은 대화의 손 확인: %+v %v", res, err)
	}
}

// 경합: 물은 대화의 신호(Beat)와 남의 pick 은 전역 쓰기 잠금으로 줄을 선다. 신호가 먼저 커밋되면 pick 은 그 신호를 보고 409, pick 이 잠금을
// 쥔 사이 신호가 오면 신호는 기다리고 pick 은 신호 전 관측(유예 지남)으로 선다. 끼움은 별도 고루틴과 「잠금 기다리기 시작함」으로 맞춘다.
func TestAskerGateOrdersBeatAndPickByTheWriteLock(t *testing.T) {
	f := newGateFixture(t)
	proj, far := f.id["proj"], f.id["far"]
	f.card(t, "r-beat-first", proj, true)
	f.card(t, "r-pick-first", proj, true)
	f.beat(t, proj)
	f.clk.add(judge.AskerGrace) // 지금은 물은 대화가 조용하다 - 끼는 신호가 판정을 가른다

	beatDone := make(chan error, 1)
	f.s.pickGap = func(stage string) {
		if stage == pickGapBeforeTx {
			go func() { beatDone <- f.s.Beat(context.Background(), proj, model.SignalPrompt, nil) }()
			if err := <-beatDone; err != nil {
				t.Error(err)
			}
		}
	}
	_, err := f.s.Pick(ctx(), PickInput{Project: "p", SessionID: far, ItemID: "r-beat-first"})
	asAskerOnly(t, "신호가 먼저 커밋된 뒤의 pick", err)

	f.clk.add(judge.AskerGrace)
	f.s.pickGap = func(stage string) {
		if stage != pickGapInTx {
			return
		}
		go func() { beatDone <- f.s.Beat(context.Background(), proj, model.SignalPrompt, nil) }()
		waitLockWaiter(t, f.st)
	}
	if _, err := f.s.Pick(ctx(), PickInput{Project: "p", SessionID: far, ItemID: "r-pick-first"}); err != nil {
		t.Fatalf("pick 이 잠금을 쥔 사이 온 신호: pick 은 서야 한다: %v", err)
	}
	f.s.pickGap = nil
	if err := <-beatDone; err != nil {
		t.Fatal(err)
	}
	if sig, _, _ := seenAt(t, f.st, "m", "cc-p"); sig != stamp(f.clk.now()) {
		t.Fatalf("pick 뒤 신호가 커밋되지 않았다(%q)", sig)
	}
}

// waitLockWaiter 는 다른 연결 하나가 전역 쓰기 잠금(advisory)을 기다리기 시작할 때까지 기다린다.
func waitLockWaiter(t *testing.T, st *store.Store) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for {
		if countRows(t, st, `SELECT count(*) FROM pg_locks l JOIN pg_database d ON d.oid = l.database
			WHERE l.locktype = 'advisory' AND NOT l.granted AND d.datname = current_database()`) >= 1 {
			return
		}
		if time.Now().After(deadline) {
			t.Fatal("다른 쓰기가 잠금을 기다리지 않는다")
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// 추천: 살아 있는 다른 대화가 물은 카드는 탈락 사유 asker-only(쓰기 관문의 미리 보기)이고, 물은 대화 자신에게는 후보다.
func TestPickRecommendationRejectsAskerOnly(t *testing.T) {
	f := newGateFixture(t)
	proj, far := f.id["proj"], f.id["far"]
	f.card(t, "ro-asked", proj, true)
	f.beat(t, proj)
	rejected := func(sess string) []model.Rejection {
		t.Helper()
		res, err := f.s.Pick(ctx(), PickInput{Project: "p", SessionID: sess})
		if err != nil {
			t.Fatal(err)
		}
		var out []model.Rejection
		for _, r := range res.Rejected {
			if r.Item == "ro-asked" {
				out = append(out, r)
			}
		}
		return out
	}
	if got := rejected(far); len(got) != 1 || got[0].Reason != judge.RejectAskerOnly {
		t.Fatalf("남에게 물은 차례 카드의 탈락 = %+v, asker-only 하나여야 한다", got)
	}
	for _, r := range rejected(proj) {
		if r.Reason == judge.RejectAskerOnly {
			t.Fatalf("물은 대화 자신에게 asker-only 탈락: %+v", r)
		}
	}
	f.clk.add(judge.AskerGrace)
	for _, r := range rejected(far) {
		if r.Reason == judge.RejectAskerOnly {
			t.Fatalf("유예 뒤에도 asker-only 탈락: %+v", r)
		}
	}
}
