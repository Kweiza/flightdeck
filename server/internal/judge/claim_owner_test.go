package judge

import (
	"testing"
	"time"
)

// 선점 주인 판정(OwnerWriter.OwnsClaim)을 겹마다 잠근다: 같은 카드 ∧ ¬Past, 또는 한 계정의 한 기기 토큰 안에서 같은 대화(cc)의 형제 카드.
// 형제 갈래의 조건은 하나씩 빼면 그 줄에서 빨개야 한다 - cc 글만 같아서는 주인이 아니다.
func TestOwnsClaimIsSameCardOrSiblingWithinOneAccountAndDevice(t *testing.T) {
	dev := OwnerAuth{Account: "acc-a", Machine: "m-a"}
	card := func(id, machine, cc, account string) OwnerCard {
		return OwnerCard{CardSession: CardSession{ID: id, Machine: machine, CC: cc}, Account: account}
	}
	writer := func(w OwnerCard, proof string, by OwnerAuth) OwnerWriter {
		return OwnerWriter{GateWriter: WriterOf(w.CardSession, true, proof), Account: w.Account, Auth: by}
	}
	me := card("s-wt", "m-a", "cc-x", "acc-a")    // 워크트리에서 연 카드
	sib := card("s-main", "m-a", "cc-x", "acc-a") // 같은 대화가 주 트리에서 연 카드(선점을 집은 쪽)
	for _, c := range []struct {
		name   string
		w      OwnerWriter
		holder OwnerCard
		want   bool
	}{
		{"같은 카드", writer(me, "", OwnerAuth{}), me, true},
		{"같은 카드 · 지금 대화가 밝힘", writer(me, "cc-x", OwnerAuth{}), me, true},
		{"같은 카드라도 /clear 전 대화의 늦은 요청은 남", writer(me, "cc-old", dev), me, false},
		{"형제 카드(같은 계정 · 같은 기기 토큰 · 같은 cc)", writer(me, "", dev), sib, true},
		{"형제 갈래는 기기 토큰 주체에만(공용 · 무인증 · 화면은 카드 id 만)", writer(me, "", OwnerAuth{}), sib, false},
		{"계정 없는 기기 주체는 형제 갈래가 없다", writer(card("s-wt", "m-a", "cc-x", ""), "", OwnerAuth{Machine: "m-a"}),
			card("s-main", "m-a", "cc-x", ""), false},
		{"다른 cc 는 남", writer(me, "", dev), card("s-main", "m-a", "cc-y", "acc-a"), false},
		{"빈 cc 끼리는 남", writer(card("s-wt", "m-a", "", "acc-a"), "", dev), card("s-main", "m-a", "", "acc-a"), false},
		{"쓴 카드가 토큰의 기기 것이 아니면 남", writer(me, "", OwnerAuth{Account: "acc-a", Machine: "m-a2"}), sib, false},
		{"같은 계정의 다른 기기 · 같은 cc 글은 남", writer(card("s-2", "m-a2", "cc-x", "acc-a"), "", OwnerAuth{Account: "acc-a", Machine: "m-a2"}),
			sib, false},
		{"다른 계정 · 다른 기기 · 같은 cc 글은 남", writer(card("s-b", "m-b", "cc-x", "acc-b"), "", OwnerAuth{Account: "acc-b", Machine: "m-b"}),
			sib, false},
		{"쥔 카드를 다른 계정이 열었으면 남", writer(me, "", dev), card("s-main", "m-a", "cc-x", "acc-b"), false},
		{"쓴 카드를 다른 계정이 열었으면 남", writer(card("s-wt", "m-a", "cc-x", "acc-b"), "", dev), sib, false},
		{"/clear 전 대화가 밝힌 cc 로 그 대화의 형제를 쥔다", writer(card("s-wt", "m-a", "cc-new", "acc-a"), "cc-x", dev), sib, true},
		{"쥔 카드 없음", writer(me, "", dev), OwnerCard{}, false},
		{"쓴 카드가 원장에 없음", OwnerWriter{GateWriter: WriterOf(CardSession{}, false, ""), Auth: dev}, sib, false},
	} {
		if got := c.w.OwnsClaim(c.holder); got != c.want {
			t.Errorf("%s: OwnsClaim = %v, want %v", c.name, got, c.want)
		}
	}
}

// 물은 차례 관문의 PassHolder 는 지목 연산과 같은 주인 판정이다 - 형제 카드의 finish 도 선점 예외로 지나고, 다른 기기의 같은 cc 는 못 지난다.
func TestPassHolderUsesTheClaimOwnerPredicate(t *testing.T) {
	now := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	asker := &CardSession{ID: "s-asker", Machine: "m-q", CC: "cc-q"}
	alive := &ConversationSeen{SignalAt: &now}
	in := func(writer CardSession, writerAccount string, holder OwnerCard, authAccount, authMachine string) GateInput {
		w := writer
		return GateInput{Op: GateFinish, Asked: AskedLimit{Only: true, Asker: asker}, Turn: 1, Writer: &w, WriterAccount: writerAccount,
			AuthAccount: authAccount, AuthMachine: authMachine, Holder: holder, HolderRead: true, Seen: alive, SeenRead: true, Now: now}
	}
	wt := CardSession{ID: "s-wt", Machine: "m-a", CC: "cc-x"}
	sib := OwnerCard{CardSession: CardSession{ID: "s-main", Machine: "m-a", CC: "cc-x"}, Account: "acc-a"}
	if got := AskerGate(in(wt, "acc-a", sib, "acc-a", "m-a")).Kind; got != PassHolder {
		t.Errorf("형제 카드의 finish: %s, want %s", got, PassHolder)
	}
	if got := AskerGate(in(CardSession{ID: "s-b", Machine: "m-b", CC: "cc-x"}, "acc-b", sib, "acc-b", "m-b")).Kind; got != Refuse {
		t.Errorf("다른 계정 · 다른 기기의 같은 cc: %s, want %s", got, Refuse)
	}
	if got := AskerGate(in(wt, "acc-a", sib, "", "")).Kind; got != Refuse {
		t.Errorf("기기 토큰이 아닌 주체의 형제: %s, want %s", got, Refuse)
	}
}
