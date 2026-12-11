package judge

import (
	"slices"
	"testing"
	"time"

	"github.com/kweiza/flightdeck/internal/model"
)

// 넘기기 판정 표(PG 없음): 생존 · 받을 세션 · 받을 대상 · 카드 한 장 · 다른 대화 고정 · 세대 조건.

var handoffNow = *gateAt("2026-12-11T10:10:00Z")

// 생존 경계는 관문과 같은 하나다: until == now 는 없음, until - 1µs 는 산다. 관측이 없으면 마지막 관측도 없다.
func TestAliveAtBoundary(t *testing.T) {
	if until, last, alive := AliveAt(nil, handoffNow); alive || last != nil || !until.IsZero() {
		t.Fatalf("관측 없음: (%v, %v, %v)", until, last, alive)
	}
	edge := &ConversationSeen{SignalAt: gateAt("2026-12-11T09:55:00Z")}
	if until, last, alive := AliveAt(edge, handoffNow); alive || !until.Equal(handoffNow) || last == nil || !last.Equal(*edge.SignalAt) {
		t.Fatalf("until == now: (%v, %v, %v) - 없음이어야 한다", until, last, alive)
	}
	in := &ConversationSeen{SignalAt: gateAt("2026-12-11T09:55:00.000001Z")}
	if _, _, alive := AliveAt(in, handoffNow); !alive {
		t.Fatal("until - 1µs 는 산다")
	}
}

// 받을 세션 넷: 차례 밖은 빈 값, 옛 기록은 legacy, 물은 세션 「없음」은 none, 물은 대화가 있으면 생존으로 quiet · alive. 세대 · 갈래는
// 그대로 싣는다. 불변: none · quiet ⇔ 남의 pick 을 관문이 OpenNoAsker · OpenAskerGone 으로 연다(같은 재료 · 같은 now).
func TestReceiverTableAndGateInvariant(t *testing.T) {
	asker := &CardSession{ID: "s-a", Machine: "m", CC: "cc-a"}
	other := &CardSession{ID: "s-o", Machine: "m", CC: "cc-o"}
	alive := &ConversationSeen{SignalAt: gateAt("2026-12-11T10:00:00Z")}
	gone := &ConversationSeen{SignalAt: gateAt("2026-12-11T09:50:00Z")}
	edge := &ConversationSeen{SignalAt: gateAt("2026-12-11T09:55:00Z")}
	open := func(turn int64, only bool, a *CardSession) AskedOpen {
		return AskedOpen{Turn: turn, Asked: AskedLimit{Only: only, Asker: a}, Mark: turn + 4, Handed: HandedBoard}
	}
	for _, c := range []struct {
		name  string
		open  AskedOpen
		seen  *ConversationSeen
		state ReceiverState
		asker bool
		last  bool
	}{
		{"차례 밖", AskedOpen{}, alive, "", false, false},
		{"옛 기록", open(7, false, nil), alive, ReceiverLegacy, false, false},
		{"물은 세션 없음", open(7, true, nil), alive, ReceiverNone, false, false},
		{"관측 없음", open(7, true, asker), nil, ReceiverQuiet, true, false},
		{"유예 지남", open(7, true, asker), gone, ReceiverQuiet, true, true},
		{"until == now", open(7, true, asker), edge, ReceiverQuiet, true, true},
		{"살아 있음", open(7, true, asker), alive, ReceiverAlive, true, true},
	} {
		v := Receiver(c.open, c.seen, handoffNow)
		if v.State != c.state || (v.Asker != nil) != c.asker || (v.LastSeen != nil) != c.last {
			t.Errorf("%s: %+v, want state %q asker %v last %v", c.name, v, c.state, c.asker, c.last)
		}
		if c.state != "" && (v.Turn != c.open.Turn || v.Mark != c.open.Mark || v.Handed != c.open.Handed) {
			t.Errorf("%s: 차례 · 세대 · 갈래를 안 실었다 %+v", c.name, v)
		}
		if c.state == "" && v != (ReceiverView{}) {
			t.Errorf("%s: 차례 밖은 빈 값이어야 한다 %+v", c.name, v)
		}
		gate := AskerGate(withSeen(c.open.Gate(GatePick, other, "", handoffNow), c.seen))
		if v.State.Queued() != gate.Queued() {
			t.Errorf("%s: 불변 깨짐 - Receiver %q, 남의 pick 관문 %q", c.name, v.State, gate.Kind)
		}
	}
}

// handoffTarget 은 다른 기계(m2)의 조정 대화(cc-b)이고 계정 owner, 경계 안, 살아 있다.
func handoffTarget() HandoffTarget {
	return HandoffTarget{
		Session: &TurnSession{CardSession: CardSession{ID: "s-b", Machine: "m2", CC: "cc-b"}, Harness: model.HarnessClaude,
			Launched: bp(true)},
		Account: "owner", InBounds: true, Seen: &ConversationSeen{SignalAt: gateAt("2026-12-11T10:00:00Z")},
	}
}

// 받을 대상 여섯 층과 그 순서: 조정 대화 → 경계 → 받는 계정 없음 → 받는 계정 밖 → pick 범위 → 생존. Self(pick 대기열의 쓴 대화 자신)는
// 경계 · 생존을 안 재고 받는 계정이 비면 그 대조도 건너뛴다.
func TestHandoffFitLayers(t *testing.T) {
	card := HandoffCard{Recipients: []string{"owner"}, InScope: true}
	with := func(f func(*HandoffTarget, *HandoffCard)) (HandoffTarget, HandoffCard) {
		tg, c := handoffTarget(), card
		c.Recipients = append([]string(nil), card.Recipients...)
		f(&tg, &c)
		return tg, c
	}
	worker := func(tg *HandoffTarget) { tg.Session.Launched = bp(false) }
	out := func(tg *HandoffTarget) { tg.InBounds = false }
	gone := func(tg *HandoffTarget) { tg.Seen = &ConversationSeen{SignalAt: gateAt("2026-12-11T09:55:00Z")} }
	for _, c := range []struct {
		name string
		f    func(*HandoffTarget, *HandoffCard)
		want FitWhy
	}{
		{"맞음", func(*HandoffTarget, *HandoffCard) {}, ""},
		{"무인 작업자", func(tg *HandoffTarget, _ *HandoffCard) { worker(tg) }, FitNotCoordinator},
		{"cc 없는 세션", func(tg *HandoffTarget, _ *HandoffCard) { tg.Session.CC = "" }, FitNotCoordinator},
		{"조정 대화가 경계보다 먼저", func(tg *HandoffTarget, _ *HandoffCard) { worker(tg); out(tg); gone(tg) }, FitNotCoordinator},
		{"경계 밖", func(tg *HandoffTarget, _ *HandoffCard) { out(tg) }, FitOutOfBounds},
		{"경계가 받는 계정보다 먼저", func(tg *HandoffTarget, c *HandoffCard) { out(tg); c.Recipients = nil }, FitOutOfBounds},
		{"받는 계정 없음", func(_ *HandoffTarget, c *HandoffCard) { c.Recipients = nil }, FitNoRecipient},
		{"받는 계정 밖", func(tg *HandoffTarget, _ *HandoffCard) { tg.Account = "alice" }, FitNotRecipient},
		{"빈 계정은 밖", func(tg *HandoffTarget, _ *HandoffCard) { tg.Account = "" }, FitNotRecipient},
		{"받는 계정이 범위보다 먼저", func(tg *HandoffTarget, c *HandoffCard) { tg.Account = "alice"; c.InScope = false }, FitNotRecipient},
		{"여럿 가운데 하나", func(tg *HandoffTarget, c *HandoffCard) {
			tg.Account = "alice"
			c.Recipients = []string{"owner", "alice"}
		}, ""},
		{"범위 밖", func(_ *HandoffTarget, c *HandoffCard) { c.InScope = false }, FitOutOfScope},
		{"범위가 생존보다 먼저", func(tg *HandoffTarget, c *HandoffCard) { c.InScope = false; gone(tg) }, FitOutOfScope},
		{"until == now", func(tg *HandoffTarget, _ *HandoffCard) { gone(tg) }, FitTargetGone},
		{"관측 없음", func(tg *HandoffTarget, _ *HandoffCard) { tg.Seen = nil }, FitTargetGone},
		{"Self 는 경계 · 생존 · 빈 받는 계정을 안 잰다", func(tg *HandoffTarget, c *HandoffCard) {
			tg.Self = true
			out(tg)
			tg.Seen = nil
			c.Recipients = nil
		}, ""},
		{"Self 도 조정 대화여야 한다", func(tg *HandoffTarget, _ *HandoffCard) { tg.Self = true; worker(tg) }, FitNotCoordinator},
		{"Self 도 받는 계정 안이어야 한다", func(tg *HandoffTarget, _ *HandoffCard) { tg.Self = true; tg.Account = "alice" }, FitNotRecipient},
		{"Self 도 범위 안이어야 한다", func(tg *HandoffTarget, c *HandoffCard) { tg.Self = true; c.InScope = false }, FitOutOfScope},
	} {
		tg, cd := with(c.f)
		if got := HandoffFit(tg, cd, handoffNow); got != c.want {
			t.Errorf("%s: %q, want %q", c.name, got, c.want)
		}
	}
}

// 카드 한 장 일곱 층과 그 순서(닫힘 → 차례 밖 → 차례 → 쥠 → unchanged → 세대 → 넘김). 쥔 대화가 대상이면 풀지 않고, 대상이 이미 물은
// 대화여도 남의 쥠을 풀면 넘긴다(unchanged 아님).
func TestHandoffStepLayers(t *testing.T) {
	asker := &CardSession{ID: "s-a", Machine: "m", CC: "cc-a"}
	target := CardSession{ID: "s-b", Machine: "m2", CC: "cc-b"}
	since := handoffNow.Add(-time.Hour)
	open := AskedOpen{Turn: 7, Asked: AskedLimit{Only: true, Asker: asker}, Mark: 11}
	want := HandoffWant{ExpectTurn: 7, ExpectMark: 11}
	heldBy := func(id, machine, cc string) HandoffHold {
		return HandoffHold{Holder: id, HolderConv: CardSession{ID: id, Machine: machine, CC: cc}, Since: since}
	}
	byC := heldBy("s-c", "m", "cc-c")
	byB := heldBy("s-b2", "m2", "cc-b") // 대상과 같은 대화의 다른 행
	rel := func(holder string, at time.Time) HandoffWant {
		w := want
		w.Release = &HandoffRelease{Holder: holder, Since: at}
		return w
	}
	withMark := func(w HandoffWant, m int64) HandoffWant { w.ExpectMark = m; return w }
	withTurn := func(w HandoffWant, n int64) HandoffWant { w.ExpectTurn = n; return w }
	selfOpen := open
	selfOpen.Asked.Asker = &CardSession{ID: "s-b3", Machine: "m2", CC: "cc-b"}
	for _, c := range []struct {
		name    string
		open    AskedOpen
		closed  bool
		hold    HandoffHold
		want    HandoffWant
		kind    HandoffKind
		release bool
	}{
		{"닫힘이 차례보다 먼저", AskedOpen{}, true, byC, want, HandoffItemClosed, false},
		{"차례 밖", AskedOpen{}, false, HandoffHold{}, want, HandoffNotAskedTurn, false},
		{"차례 다름이 쥠보다 먼저", open, false, byC, withTurn(want, 8), HandoffTurnChanged, false},
		{"남이 쥠 · 풀기 없음", open, false, byC, want, HandoffHeldByOther, false},
		{"쥠이 세대보다 먼저", open, false, byC, withMark(want, 12), HandoffHeldByOther, false},
		{"남이 쥠 · 본 점유자 다름", open, false, byC, rel("s-x", since), HandoffClaimChanged, false},
		{"남이 쥠 · 본 시각 다름", open, false, byC, rel("s-c", since.Add(time.Second)), HandoffClaimChanged, false},
		{"남이 쥠 · 본 값 맞음", open, false, byC, rel("s-c", since), HandoffHanded, true},
		{"남이 쥠 · 풀어도 세대는 잰다", open, false, byC, withMark(rel("s-c", since), 12), HandoffReceiverChanged, false},
		{"대상이 쥠 · 풀기 없음", open, false, byB, want, HandoffHanded, false},
		{"대상이 쥠 · 본 값 맞음(풀지 않는다)", open, false, byB, rel("s-b2", since), HandoffHanded, false},
		{"대상이 쥠 · 본 값 다름", open, false, byB, rel("s-c", since), HandoffClaimChanged, false},
		{"쥠 없음 · 본 값 실음", open, false, HandoffHold{}, rel("s-c", since), HandoffClaimChanged, false},
		{"이미 대상 · 세대 달라도 unchanged", selfOpen, false, HandoffHold{}, withMark(want, 12), HandoffUnchanged, false},
		{"이미 대상 · 남의 쥠만 푼다(세대 그대로)", selfOpen, false, byC, rel("s-c", since), HandoffReleased, true},
		{"이미 대상 · 남의 쥠만 풀 때 세대는 안 잰다", selfOpen, false, byC, withMark(rel("s-c", since), 12), HandoffReleased, true},
		{"세대 다름", open, false, HandoffHold{}, withMark(want, 12), HandoffReceiverChanged, false},
		{"넘김", open, false, HandoffHold{}, want, HandoffHanded, false},
		{"옛 기록 차례도 넘긴다", AskedOpen{Turn: 7, Mark: 11}, false, HandoffHold{}, want, HandoffHanded, false},
		{"물은 세션 없음 차례", AskedOpen{Turn: 7, Asked: AskedLimit{Only: true}, Mark: 11}, false, HandoffHold{}, want, HandoffHanded, false},
	} {
		got := HandoffStep(c.open, c.closed, c.hold, c.want, target)
		if got.Kind != c.kind || got.Release != c.release {
			t.Errorf("%s: %+v, want %s release %v", c.name, got, c.kind, c.release)
		}
		if got.Kind.Refused() == (c.kind == HandoffHanded || c.kind == HandoffUnchanged || c.kind == HandoffReleased) {
			t.Errorf("%s: Refused 가 판정과 어긋난다", c.name)
		}
		// 넘긴 뒤 쥘 세션(HolderAfter - 후보 읽기 · planHandoff 의 받는 계정)은 넘기는 판정의 풀기와 같은 술어다: 풀면 빈 글, 아니면 지금 쥔 세션.
		after := c.hold.HolderAfter(target)
		if !got.Kind.Refused() && (after == "") != (got.Release || c.hold.Holder == "") {
			t.Errorf("%s: HolderAfter %q 가 풀기 %v 와 어긋난다", c.name, after, got.Release)
		}
		if after != "" && after != c.hold.Holder {
			t.Errorf("%s: HolderAfter %q 는 지금 쥔 세션이거나 빈 글이어야 한다", c.name, after)
		}
	}
}

// 넘긴 뒤 닿음(ReachesAfterHandoff)은 대화를 수신자로 고정한 사다리 그대로다 - 제한 없는 사다리 ①~⑤ 의 칸 조건(띄운 자리)과 무관하게 같은 대화의
// 조정 후보가 관측에 있으면 닿고, 없거나 조정 대화가 아니면 안 닿는다.
func TestReachesAfterHandoff(t *testing.T) {
	in := ladderIn(nil, "", nil,
		rcand("s-docs", "r", "cc-docs", "docs"),         // 루트의 하위 디렉토리에서 띄움 - ④ 밖
		rcand("s-null", "r", "cc-null", "-"),            // 띄운 자리 모름 - 루트라 ⑤ 밖
		unattended(rcand("s-work", "p", "cc-work", ""))) // 무인 작업자 - 조정 대화 아님
	if got := DoorbellLadder(in); len(got) != 0 {
		t.Fatalf("전제: 제한 없는 사다리가 비어야 한다 %+v", got)
	}
	for _, c := range []struct {
		conv CardSession
		want bool
	}{
		{CardSession{ID: "s-docs", Machine: "m", CC: "cc-docs"}, true},
		{CardSession{ID: "s-null", Machine: "m", CC: "cc-null"}, true},
		{CardSession{ID: "s-other", Machine: "m", CC: "cc-docs"}, true}, // 같은 대화의 다른 행(보조 키)
		{CardSession{ID: "s-work", Machine: "m", CC: "cc-work"}, false},
		{CardSession{ID: "s-gone", Machine: "m", CC: "cc-gone"}, false},
	} {
		if got := ReachesAfterHandoff(in, c.conv); got != c.want {
			t.Errorf("%+v: %v, want %v", c.conv, got, c.want)
		}
	}
	if in.Asked.Only {
		t.Fatal("ReachesAfterHandoff 가 부른 쪽 입력의 제한을 바꿨다")
	}
}

// 다른 대화 고정: 대화(기계, cc)로 맞댄다 - 같은 세션 id 라도 cc 가 다르면(/clear 전후) 다른 대화, cc 빈 시도 · 물은 세션 없음은 고정이 어긋난 것이다.
func TestPinnedElsewhere(t *testing.T) {
	asker := &CardSession{ID: "s-1", Machine: "m", CC: "cc-new"}
	for _, c := range []struct {
		name string
		att  PlanAttempt
		a    *CardSession
		want bool
	}{
		{"같은 대화", PlanAttempt{Session: "s-1", Machine: "m", CC: "cc-new"}, asker, false},
		{"같은 대화의 다른 행(--resume)", PlanAttempt{Session: "s-9", Machine: "m", CC: "cc-new"}, asker, false},
		{"같은 세션 id · 다른 cc", PlanAttempt{Session: "s-1", Machine: "m", CC: "cc-old"}, asker, true},
		{"다른 기계", PlanAttempt{Session: "s-1", Machine: "m2", CC: "cc-new"}, asker, true},
		{"cc 빈 시도", PlanAttempt{Session: "s-1", Machine: "m"}, asker, true},
		{"물은 세션 없음", PlanAttempt{Session: "s-1", Machine: "m", CC: "cc-new"}, nil, true},
	} {
		if got := PinnedElsewhere(c.att, c.a); got != c.want {
			t.Errorf("%s: %v, want %v", c.name, got, c.want)
		}
	}
}

// 계획기(Pin): 넘긴 뒤 옛 대화에 고정된 planned 는 reassigned 로 끝나고 같은 회차에 새 물은 대화로 새 시도를 낸다(그 cc). 같은 세션 행의
// /clear 는 그 시도를 같은 id 로 다시 임대한다(새 cc). Pin 이 아니면 고정을 안 잰다. 기한 · 철회 · 생존이 먼저다.
func TestPlanNextReassignsPinnedElsewhere(t *testing.T) {
	now := planAt(10 * time.Second)
	cc := func(id, cc string) Rung {
		r := planRung(1)
		r.Sessions = append(r.Sessions, RungSession{SessionID: id, CCSessionID: cc})
		return r
	}
	lives := planLives(map[string]time.Time{"sA": now, "sB": now})
	heldA := planHeld(1, 1, 1, "sA", 1, planAt(0))
	heldA.CC = "cc-a"
	toB := &CardSession{ID: "sB", Machine: "m-sB", CC: "cc-b"}

	in := planIn(now, []Rung{cc("sB", "cc-b")}, lives, heldA)
	in.Pin, in.Asker = true, toB
	p := PlanNext(in)
	planCheck(t, "넘긴 뒤", p, "expire 1 reassigned; new 0 r1/1 sB@m-sB", PlanRinging, now.Add(attemptLease))
	if len(p.New) != 1 || p.New[0].CC != "cc-b" {
		t.Fatalf("새 시도의 대화 = %+v, cc-b 여야 한다", p.New)
	}

	in.Pin = false
	planCheck(t, "Pin 아님", PlanNext(in), "", PlanWaiting, heldA.ExpiresAt)

	in.Pin, in.Asker = true, &CardSession{ID: "sA", Machine: "m-sA", CC: "cc-a"}
	planCheck(t, "고정 대화 그대로", PlanNext(in), "", PlanWaiting, heldA.ExpiresAt)

	// /clear: 같은 세션 행 sB 의 옛 cc 시도 → reassigned, 같은 id 를 새 cc 로 다시 임대(관측이 임대 뒤).
	heldB := planHeld(2, 1, 1, "sB", 1, planAt(0))
	heldB.CC = "cc-old"
	in = planIn(now, []Rung{cc("sB", "cc-b")}, lives, heldB)
	in.Pin, in.Asker = true, toB
	p = PlanNext(in)
	planCheck(t, "/clear", p, "expire 2 reassigned; relet 2 r1/1 sB@m-sB", PlanRinging, now.Add(attemptLease))
	if len(p.Relet) != 1 || p.Relet[0].CC != "cc-b" {
		t.Fatalf("재임대의 대화 = %+v, cc-b 여야 한다", p.Relet)
	}

	// 기한이 지났으면 lease 가 먼저다.
	late := planIn(heldA.ExpiresAt, []Rung{cc("sB", "cc-b")}, planLives(map[string]time.Time{"sA": heldA.ExpiresAt, "sB": heldA.ExpiresAt}), heldA)
	late.Pin, late.Asker = true, toB
	if p := PlanNext(late); len(p.Expire) != 1 || p.Expire[0].Why != model.WhyLease {
		t.Fatalf("기한 지난 고정 시도의 끝 = %+v, lease 여야 한다", p.Expire)
	}
}

// 세대 조건: 조건 없음(0)은 늘 거짓, 같으면 거짓, 다르거나 차례가 끝났으면(0) 참.
func TestMarkGone(t *testing.T) {
	for _, c := range []struct {
		expect, mark int64
		want         bool
	}{{0, 9, false}, {0, 0, false}, {5, 5, false}, {5, 6, true}, {5, 0, true}} {
		if got := MarkGone(c.expect, c.mark); got != c.want {
			t.Errorf("MarkGone(%d, %d) = %v, want %v", c.expect, c.mark, got, c.want)
		}
	}
}

// 관문 조건(I1): 차례가 끝났으면 turn_gone, 본 세대가 지금과 다르면 mark_gone, 세대 조건 없이(0.103 묶음) 넘겨진 차례면 unmarked - 세대를
// 실었거나 넘기기가 없는 차례 · 차례 조건이 없는 부름은 맞다.
func TestGateWantMiss(t *testing.T) {
	handed := AskedOpen{Turn: 7, Mark: 11, Handed: HandedBoard}
	plain := AskedOpen{Turn: 7, Mark: 3}
	for _, c := range []struct {
		name string
		want GateWant
		open AskedOpen
		miss WantMiss
	}{
		{"조건 없음", GateWant{}, handed, ""},
		{"차례 끝남", GateWant{Turn: 6}, handed, WantTurnGone},
		{"차례 끝남이 세대보다 먼저", GateWant{Turn: 6, Mark: 2}, handed, WantTurnGone},
		{"세대 다름", GateWant{Turn: 7, Mark: 10}, handed, WantMarkGone},
		{"세대 맞음", GateWant{Turn: 7, Mark: 11}, handed, ""},
		{"0.103 묶음 · 넘겨진 차례", GateWant{Turn: 7}, handed, WantUnmarked},
		{"0.103 묶음 · pick 대기열 차례", GateWant{Turn: 7}, AskedOpen{Turn: 7, Mark: 4, Handed: HandedPick}, WantUnmarked},
		{"0.103 묶음 · 넘기기 없는 차례", GateWant{Turn: 7}, plain, ""},
		{"세대만 실음 · 넘겨진 차례", GateWant{Mark: 11}, handed, ""},
	} {
		if got := c.want.Miss(c.open); got != c.miss {
			t.Errorf("%s: Miss = %q, want %q", c.name, got, c.miss)
		}
	}
}

// 계정 없는 대화의 받는 계정 층 거절만 0.103 처럼 기록 없이 집는다(S1) - 계정이 있거나 다른 층의 거절은 아니다.
func TestQueueAccountless(t *testing.T) {
	for _, c := range []struct {
		name    string
		account string
		why     FitWhy
		want    bool
	}{
		{"계정 없음 · 받는 계정 없음", "", FitNoRecipient, true},
		{"계정 없음 · 받는 계정 밖", "", FitNotRecipient, true},
		{"계정 없음 · 맞음", "", "", false},
		{"계정 없음 · 범위 밖", "", FitOutOfScope, false},
		{"계정 없음 · 경계 밖", "", FitOutOfBounds, false},
		{"계정 있음 · 받는 계정 밖", "acc", FitNotRecipient, false},
	} {
		if got := QueueAccountless(HandoffTarget{Account: c.account}, c.why); got != c.want {
			t.Errorf("%s: %v, want %v", c.name, got, c.want)
		}
	}
}

// 넘길 후보 순서 · 추천: 닿는 후보(칸 순 · 세션 id) → 닿지 않는 후보(마지막 관측 늦은 순 · 관측 없음 끝). 추천은 닿는 첫째, /clear 관계 후보가
// 닿으면 그것, 닿는 후보가 없거나 물은 대화가 살아 있으면 없다.
func TestOrderReceiverCandidates(t *testing.T) {
	at := func(m int) *time.Time { v := handoffNow.Add(-time.Duration(m) * time.Minute); return &v }
	base := func() []ReceiverCandidate {
		return []ReceiverCandidate{
			{Session: "s-old", LastSeen: at(30)},
			{Session: "s-r3", Rung: 3, LastSeen: at(1)},
			{Session: "s-none"},
			{Session: "s-r1b", Rung: 1},
			{Session: "s-new", LastSeen: at(2)},
			{Session: "s-r1a", Rung: 1},
		}
	}
	order := func(cs []ReceiverCandidate) []string {
		var out []string
		for _, c := range cs {
			out = append(out, c.Session)
		}
		return out
	}
	cs := base()
	rec := OrderReceiverCandidates(cs, ReceiverQuiet)
	if got, want := order(cs), []string{"s-r1a", "s-r1b", "s-r3", "s-new", "s-old", "s-none"}; !slices.Equal(got, want) {
		t.Fatalf("순서 %v, want %v", got, want)
	}
	if rec != 0 {
		t.Fatalf("추천 %d, want 0(닿는 첫째)", rec)
	}
	cs = base()
	cs[1].Cleared = true // s-r3
	if rec := OrderReceiverCandidates(cs, ReceiverNone); rec != 2 || cs[rec].Session != "s-r3" {
		t.Fatalf("/clear 관계 후보가 닿으면 추천 = %d", rec)
	}
	cs = base()
	cs[0].Cleared = true // s-old - 닿지 않으면 추천하지 않는다
	if rec := OrderReceiverCandidates(cs, ReceiverQuiet); rec != 0 || cs[rec].Session != "s-r1a" {
		t.Fatalf("닿지 않는 /clear 후보 = %d", rec)
	}
	if rec := OrderReceiverCandidates(base(), ReceiverAlive); rec != -1 {
		t.Fatalf("물은 대화가 살아 있으면 추천 없음, got %d", rec)
	}
	far := []ReceiverCandidate{{Session: "s-b", LastSeen: at(5)}, {Session: "s-a", LastSeen: at(5)}}
	if rec := OrderReceiverCandidates(far, ReceiverQuiet); rec != -1 || far[0].Session != "s-a" {
		t.Fatalf("닿는 후보 없음: 추천 %d · 같은 관측은 세션 id 순 %v", rec, order(far))
	}
}

// 대기열 상태는 none · quiet 둘이다(관문의 OpenNoAsker · OpenAskerGone 과 같은 집합 - TestReceiverTableAndGateInvariant).
func TestReceiverStateQueued(t *testing.T) {
	for st, want := range map[ReceiverState]bool{ReceiverNone: true, ReceiverQuiet: true, ReceiverAlive: false, ReceiverLegacy: false, "": false} {
		if st.Queued() != want {
			t.Errorf("%q.Queued() = %v, want %v", st, !want, want)
		}
	}
}
