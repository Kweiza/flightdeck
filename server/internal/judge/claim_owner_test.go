package judge

import (
	"strings"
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

// ★ 같은 카드 거절의 처방은 회수가 아니다 - 그 거절을 받는 쪽은 주인이 아니고(rekey 뒤 늦게 온 앞 대화의 요청 · 같은 계정의 다른 기기 토큰),
// 그 선점은 그 카드를 연 계정 · 기기의 지금 대화의 것이다. 처방은 그 대화 · 그 토큰으로 다시이고, 회수 명령은 싣지 않는다(실으면 그 선점을
// 푼다). 회수 안내(PriorConversationClaimAdvice)는 보드의 앞 대화 카드 줄 전용이고 같은 카드 처방과 겹치지 않는다.
func TestSameCardGuidanceIsNotAReclaim(t *testing.T) {
	g := SameCardNotOwnerGuidance
	if strings.Contains(g, "fd claim release") || strings.Contains(g, "--reason") || !strings.Contains(g, "`fd login`") ||
		!strings.Contains(g, "지금 대화") || strings.Contains(g, "\n") {
		t.Errorf("같은 카드 처방이 회수 명령을 싣거나 그 카드를 연 계정 · 기기의 지금 대화 · 그 토큰으로 보내지 않는다: %q", g)
	}
	if strings.Contains(g, PriorConversationClaimAdvice("p", "")) {
		t.Errorf("같은 카드 처방이 앞 대화 카드 줄의 회수 글을 싣는다: %q", g)
	}
}

// ★ 앞 대화 카드 줄의 회수 명령은 원래 프로젝트를 싣는다(`fd claim release` 는 생략하면 cwd · FD_PROJECT 로 간다). 파서가 그 글자 그대로 못
// 읽는 값은 자리표시로 바꾼다(ReclaimCommand - 셸이 리다이렉트로 읽어 멈춘다). 사유는 늘 자리표시다.
func TestPriorConversationAdviceCarriesTheProject(t *testing.T) {
	for _, c := range []struct{ project, item, want string }{
		{"p", "x", "fd claim release --item x --project p --reason " + ReasonPlaceholder},
		{"p q", "a b", "fd claim release --item 'a b' --project 'p q' --reason"},
		{"p", "x\ny", "fd claim release --item <항목> --project p --reason"},
		{"p", "", "fd claim release --item <항목> --project p --reason"},
		{"p", "-x", "fd claim release --item <항목> --project p --reason"},
		{"p", " x", "fd claim release --item <항목> --project p --reason"},
		{"", "x", "fd claim release --item x --project <프로젝트> --reason"},
		{"-p", "x", "fd claim release --item x --project <프로젝트> --reason"},
		{" p", "x", "fd claim release --item x --project <프로젝트> --reason"},
		{"p\nq", "x", "fd claim release --item x --project <프로젝트> --reason"},
	} {
		adv := PriorConversationClaimAdvice(c.project, c.item)
		if !strings.Contains(adv, c.want) || strings.Contains(adv, "\n") || !strings.HasSuffix(adv, ReclaimLine(c.project, c.item)) {
			t.Errorf("(%q, %q) 의 앞 대화 처방 %q - %q 를 담고 한 줄이어야 한다", c.project, c.item, adv, c.want)
		}
		// 거절은 회수의 방아쇠가 아니다: 「거절의 처방을 따른다」가 서고, 회수 명령은 넘겨받기 · 조건 뒤에만 선다.
		if why := ReclaimUnconditioned(adv, "넘겨받는다"); why != "" || !strings.Contains(adv, "거절의 처방을 따른다") || strings.Contains(adv, "거절되면 사유를 달아 회수") {
			t.Errorf("(%q, %q) 의 앞 대화 처방이 거절을 회수로 잇는다(%s): %q", c.project, c.item, why, adv)
		}
	}
}

// ★ 사유 자리표시는 사유가 아니다 - 안내의 틀 명령(ReclaimCommand)의 사유 자리가 이 판정에 걸려야 붙여 넣어도 원장 변화가 0 이다.
func TestPlaceholderReason(t *testing.T) {
	for _, c := range []struct {
		raw  string
		want bool
	}{
		{"…", true}, {"...", true}, {" … ", true}, {"……", true}, {".", true}, {"<사유>", true}, {"<REASON>", true},
		{"", false}, {"   ", false}, {"사유", false}, {"작업자가 끝났다...", false}, {"… 끝남", false}, {"<사유> 끝남", false},
	} {
		if got := PlaceholderReason(c.raw); got != c.want {
			t.Errorf("PlaceholderReason(%q) = %v, want %v", c.raw, got, c.want)
		}
	}
	// 틀 명령의 사유 자리(따옴표를 벗긴 값)는 자리표시다.
	if !PlaceholderReason(strings.Trim(ReasonPlaceholder, `"`)) {
		t.Errorf("틀 명령의 사유 %s 가 자리표시로 안 읽힌다", ReasonPlaceholder)
	}
}

// ★ 403 session_not_yours 의 처방은 받는 쪽이 같은 계정의 다른 기기여도 회수를 단독 길로 내지 않는다: 그 카드를 연 기기에서 이어 하라가
// 먼저이고, 회수 명령은 그 조건(ReclaimOnlyWhenGone) 뒤에만 선다. 명령은 ReclaimCommand 한 자리가 짓는다(--project 를 싣는다).
// 순서 판정 자체: 회수 명령이 없으면 빈 글, 조건 · 먼저 권할 길이 명령 뒤에 있거나 없으면 까닭을 낸다.
func TestReclaimUnconditioned(t *testing.T) {
	cmd := "`" + ReclaimCommand("p", "x") + "`"
	for g, want := range map[string]bool{
		"회수 명령 없음":                       true,
		ReclaimOnlyWhenGone + ": " + cmd: true,
		cmd + " " + ReclaimOnlyWhenGone:  false,
		cmd:                              false,
		"먼저 " + ReclaimOnlyWhenGone + ": " + cmd: true,
	} {
		if got := ReclaimUnconditioned(g, "") == ""; got != want {
			t.Errorf("ReclaimUnconditioned(%q) 통과 %v, want %v", g, got, want)
		}
	}
	if ReclaimUnconditioned(ReclaimOnlyWhenGone+": "+cmd, "먼저") == "" || ReclaimUnconditioned(ReclaimOnlyWhenGone+": "+cmd+" 먼저", "먼저") == "" {
		t.Error("먼저 권할 길이 없거나 명령 뒤에 있는데 통과했다")
	}
	if ReclaimUnconditioned("먼저 "+ReclaimOnlyWhenGone+": "+cmd, "먼저") != "" {
		t.Error("조건 · 먼저 권할 길이 다 앞에 있는데 거절했다")
	}
}

func TestSessionNotYoursGuidanceConditionsTheReclaim(t *testing.T) {
	g := SessionNotYoursGuidance
	if why := ReclaimUnconditioned(g, "그 카드를 연 기기에서 이어 한다"); why != "" || !strings.Contains(g, "fd claim release") || strings.Contains(g, "\n") {
		t.Errorf("403 처방이 「그 카드를 연 기기에서」 · 회수 조건을 회수 명령 앞에 안 세운다(%s): %q", why, g)
	}
	if !strings.Contains(g, ReclaimCommand("", "")) || !strings.Contains(g, "같은 계정의 다른 기기") {
		t.Errorf("403 처방이 공통 회수 명령 · 같은 계정의 다른 기기 갈래를 말하지 않는다: %q", g)
	}
}
