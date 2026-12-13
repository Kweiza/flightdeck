package service

import (
	"errors"
	"slices"
	"sync"
	"testing"

	"github.com/kweiza/flightdeck/internal/board"
	"github.com/kweiza/flightdeck/internal/model"
)

// 채팅 답 출시 관문(G2) 가운데 서버 한 Tx 가 가르는 몫을 실제 원장(PG)으로 잰다 - 훅 쪽(가짜 서버 + 실제 훅 바이너리)은
// cmd/fd 의 settle_gate_test.go 다. G2 의 후보 덮어쓰기(candidate_stale)는 TestChatCandidateIsNotAnAct, G3 의 수령 + 묻기 카드 닫기 한 Tx 는
// TestDeliveryReceiptClosesAnAskCardInOneTx 가 잰다.

// snapshotChat 은 정산이 보낼 채팅 답이다: 차례 · 세대 · 보기 지문은 보강 스냅숏 card(사람이 답한 물음)의 값, 개정 · 열 · 사람 상태는
// 정산 직전에 다시 읽은 값(settle.go actBody 와 같은 짝).
func (f *gateFixture) snapshotChat(t *testing.T, card AskCard, choice, sess, cc string, seq int64) HumanActInput {
	t.Helper()
	in := actIn(card.Item, board.ActChoose, f.shownView(t, card.Item))
	turn, mark := card.View.Turn, card.AskedMark
	in.ExpectedTurn, in.ExpectMark, in.OptsHash = &turn, &mark, card.OptsHash
	in.Choice, in.Via, in.Interp = choice, model.HumanActViaChat, "exact"
	in.Session, in.SessionCC, in.Seq = sess, cc, seq
	return in
}

// G2: 접수(보강 스냅숏) 뒤 보드 넘기기가 끼면, 스냅숏 값을 실은 정산의 고르기는 거절되고 고름 · 동작 · 노트가 0 이다. 다른 대화로 넘긴
// 동안은 물은 대화 관문이 먼저 거절하고(asker_only), 이 대화로 되넘겨 받아도 세대가 바뀌었으니 낡음(mark_changed)이다 - 훅은 둘 다 409 낡음
// (stale)으로 닫는다.
func TestGateHandoffAfterTheSnapshotRefusesTheAnswer(t *testing.T) {
	f := newAckFixture(t)
	proj, far := f.id["proj"], f.id["far"]
	f.askCard(t, "p", "a", proj)
	f.beat(t, proj)
	f.beat(t, far)
	asks := f.s.NoticeAsks(ownerDevice(), proj, "cc-p")
	if len(asks.Open) != 1 || asks.Open[0].Item != "a" {
		t.Fatalf("스냅숏 %+v", asks.Open)
	}
	snap := asks.Open[0]
	if _, err := f.hand(ctx(), far, "cc-f", "", handCard(t, f.st, "a")); err != nil {
		t.Fatalf("넘기기: %v", err)
	}
	before := f.marksOf(t, "a")
	_, err := actResult(f.s.HumanAct(ownerDevice(), f.snapshotChat(t, snap, "가", proj, "cc-p", 1)))
	var ae *AskerOnlyError
	if !errors.As(err, &ae) {
		t.Fatalf("넘긴 동안 스냅숏 답: %T %v, want asker_only", err, err)
	}
	if _, err := f.hand(ctx(), proj, "cc-p", "", handCard(t, f.st, "a")); err != nil {
		t.Fatalf("되넘기기: %v", err)
	}
	back := f.marksOf(t, "a")
	_, err = actResult(f.s.HumanAct(ownerDevice(), f.snapshotChat(t, snap, "가", proj, "cc-p", 2)))
	wantCode(t, "되넘겨 받은 뒤 스냅숏 답", err, CodeMarkChanged)
	if got := f.marksOf(t, "a"); got.acts != before.acts || got != back || f.shownView(t, "a").Chosen != "" {
		t.Fatalf("낡은 답이 원장을 썼다 %+v → %+v → %+v", before, back, got)
	}
}

// G2: 같은 대화를 두 창에서 재개해 같은 답의 정산 둘(다른 접수 번호 · 다른 멱등 키)이 동시에 와도 확정은 하나다 - 나머지는 same(쓰기 0).
func TestGateSameConversationTwoRowsChooseOnce(t *testing.T) {
	f := newAckFixture(t)
	proj := f.id["proj"]
	f.askCard(t, "p", "a", proj)
	f.beat(t, proj)
	snap := f.s.NoticeAsks(ownerDevice(), proj, "cc-p").Open[0]
	before := f.marksOf(t, "a")
	ins := []HumanActInput{f.snapshotChat(t, snap, "가", proj, "cc-p", 5), f.snapshotChat(t, snap, "가", proj, "cc-p", 6)}
	outs := make([]string, len(ins))
	errs := make([]error, len(ins))
	var wg sync.WaitGroup
	for i := range ins {
		wg.Add(1)
		go func() {
			defer wg.Done()
			res, err := actResult(f.s.HumanAct(ownerDevice(), ins[i]))
			outs[i], errs[i] = res.Outcome, err
		}()
	}
	wg.Wait()
	for _, err := range errs {
		if err != nil {
			t.Fatalf("동시 같은 답 거절: %v", err)
		}
	}
	slices.Sort(outs)
	if !slices.Equal(outs, []string{OutcomeChosen, OutcomeSame}) {
		t.Fatalf("동시 같은 답의 결과 %v, want [chosen same]", outs)
	}
	if got := f.marksOf(t, "a"); got.acts != before.acts+1 || got.notes != before.notes+1 || got.conflicts != 0 {
		t.Fatalf("동시 같은 답의 자국 %+v → %+v, want 동작 · 노트 하나씩", before, got)
	}
}
