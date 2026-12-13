package judge

import (
	"testing"
	"time"
)

// 선점 주인 판정(OwnerWriter.Owner)을 겹마다 잠근다: 같은 카드(계정이 연 카드면 그 계정 · 기기의 기기 토큰만) ∧ ¬Past, 또는 한 계정의 한
// 기기 토큰 안에서 원장 cc 가 같은 형제 카드(요청이 대화를 밝혔을 때만). 형제 갈래의 조건은 하나씩 빼면 그 줄에서 빨개야 한다 - cc 글만
// 같아서는 주인이 아니다.
func TestClaimOwnerIsSameCardOrSiblingWithinOneAccountAndDevice(t *testing.T) {
	dev := OwnerAuth{Account: "acc-a", Machine: "m-a"}
	card := func(id, machine, cc, account string) OwnerCard {
		return OwnerCard{CardSession: CardSession{ID: id, Machine: machine, CC: cc}, Account: account}
	}
	writer := func(w OwnerCard, proof string, by OwnerAuth) OwnerWriter {
		return OwnerWriter{GateWriter: WriterOf(w.CardSession, true, proof), Account: w.Account, Auth: by}
	}
	me := card("s-wt", "m-a", "cc-x", "acc-a")    // 워크트리에서 연 카드
	sib := card("s-main", "m-a", "cc-x", "acc-a") // 같은 대화가 주 트리에서 연 카드(선점을 집은 쪽)
	bare := card("s-bare", "m-a", "cc-x", "")     // 계정 없이 열린 카드(전환 주체의 행)
	for _, c := range []struct {
		name   string
		w      OwnerWriter
		holder OwnerCard
		want   ClaimOwner
	}{
		{"같은 카드 · 그 계정 · 기기의 토큰", writer(me, "cc-x", dev), me, ClaimSelf},
		{"같은 카드 · 대화를 밝히지 않은 옛 클라이언트", writer(me, "", dev), me, ClaimSelf},
		{"계정이 연 카드는 토큰 없는 주체(공용 · 화면 · 무인증)에 남", writer(me, "cc-x", OwnerAuth{}), me, ClaimOther},
		{"계정이 연 카드는 다른 기기 토큰에 남", writer(me, "cc-x", OwnerAuth{Account: "acc-a", Machine: "m-a2"}), me, ClaimOther},
		{"계정이 연 카드는 다른 계정 토큰에 남", writer(me, "cc-x", OwnerAuth{Account: "acc-b", Machine: "m-a"}), me, ClaimOther},
		{"계정 없이 연 카드는 카드 id 만(옛 동작)", writer(bare, "", OwnerAuth{}), bare, ClaimSelf},
		{"같은 카드라도 /clear 전 대화의 늦은 요청은 남", writer(me, "cc-old", dev), me, ClaimOther},
		{"형제 카드(같은 계정 · 같은 기기 토큰 · 같은 원장 cc)", writer(me, "cc-x", dev), sib, ClaimSibling},
		{"대화를 밝히지 않은 요청에는 형제 갈래가 없다", writer(me, "", dev), sib, ClaimOther},
		{"형제 갈래는 기기 토큰 주체에만", writer(me, "cc-x", OwnerAuth{}), sib, ClaimOther},
		{"계정 없는 기기 주체는 형제 갈래가 없다", writer(card("s-wt", "m-a", "cc-x", ""), "cc-x", OwnerAuth{Machine: "m-a"}),
			card("s-main", "m-a", "cc-x", ""), ClaimOther},
		{"다른 cc 는 남", writer(me, "cc-x", dev), card("s-main", "m-a", "cc-y", "acc-a"), ClaimOther},
		{"쓴 카드가 토큰의 기기 것이 아니면 남", writer(me, "cc-x", OwnerAuth{Account: "acc-a", Machine: "m-a2"}), sib, ClaimOther},
		{"같은 계정의 다른 기기 · 같은 cc 글은 남", writer(card("s-2", "m-a2", "cc-x", "acc-a"), "cc-x", OwnerAuth{Account: "acc-a", Machine: "m-a2"}),
			sib, ClaimOther},
		{"다른 계정 · 다른 기기 · 같은 cc 글은 남", writer(card("s-b", "m-b", "cc-x", "acc-b"), "cc-x", OwnerAuth{Account: "acc-b", Machine: "m-b"}),
			sib, ClaimOther},
		{"쥔 카드를 다른 계정이 열었으면 남", writer(me, "cc-x", dev), card("s-main", "m-a", "cc-x", "acc-b"), ClaimOther},
		{"쥔 카드를 계정 없이 열었으면 남", writer(me, "cc-x", dev), bare, ClaimOther},
		{"쓴 카드를 다른 계정이 열었으면 남", writer(card("s-wt", "m-a", "cc-x", "acc-b"), "cc-x", dev), sib, ClaimOther},
		{"/clear 전 대화가 밝힌 cc 로 그 대화의 형제를 못 쥔다(형제 cc 는 원장 값끼리)",
			writer(card("s-wt", "m-a", "cc-new", "acc-a"), "cc-x", dev), sib, ClaimOther},
		{"요청이 형제의 cc 를 대도 쓴 카드의 원장 cc 가 다르면 남", writer(card("s-wt", "m-a", "cc-y", "acc-a"), "cc-x", dev), sib, ClaimOther},
		{"쥔 카드 없음", writer(me, "cc-x", dev), OwnerCard{}, ClaimOther},
		{"쓴 카드가 원장에 없음", OwnerWriter{GateWriter: WriterOf(CardSession{}, false, "cc-x"), Auth: dev}, sib, ClaimOther},
	} {
		if got := c.w.Owner(c.holder); got != c.want {
			t.Errorf("%s: Owner = %d, want %d", c.name, got, c.want)
		}
		if got := c.w.OwnsClaim(c.holder); got != c.want.Owns() {
			t.Errorf("%s: OwnsClaim = %v, want %v", c.name, got, c.want.Owns())
		}
	}

	// 대화를 밝히지 않은 요청이 밝혔다면 형제였을 것인가(표시 전용): 밝힌 요청 · 같은 카드 · 계정 · 기기가 다른 카드 · 원장 cc 가 다른 카드는
	// 아니다.
	for _, c := range []struct {
		name   string
		w      OwnerWriter
		holder OwnerCard
		want   bool
	}{
		{"밝히지 않은 요청 · 형제 카드", writer(me, "", dev), sib, true},
		{"밝힌 요청은 Owner 가 이미 잰다", writer(me, "cc-x", dev), sib, false},
		{"밝히지 않은 요청 · 같은 카드", writer(me, "", dev), me, false},
		{"밝히지 않은 요청 · 토큰 없는 주체", writer(me, "", OwnerAuth{}), sib, false},
		{"밝히지 않은 요청 · 같은 계정의 다른 기기 카드", writer(me, "", dev), card("s-2", "m-a2", "cc-x", "acc-a"), false},
		{"밝히지 않은 요청 · 원장 cc 가 다른 카드", writer(me, "", dev), card("s-main", "m-a", "cc-y", "acc-a"), false},
	} {
		if got := c.w.SiblingIfDisclosed(c.holder); got != c.want {
			t.Errorf("%s: SiblingIfDisclosed = %v, want %v", c.name, got, c.want)
		}
		if c.w.Unproven && c.want && c.w.Owner(c.holder) != ClaimOther {
			t.Errorf("%s: 밝히지 않은 요청이 형제 갈래를 탔다", c.name)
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
	unproven := in(wt, "acc-a", sib, "acc-a", "m-a")
	unproven.WriterUnproven = true
	if got := AskerGate(unproven).Kind; got != Refuse {
		t.Errorf("대화를 밝히지 않은 형제의 finish: %s, want %s", got, Refuse)
	}
}
