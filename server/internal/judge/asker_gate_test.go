package judge

import (
	"testing"
	"time"
)

// 같은 대화는 기계 · cc 가 모두 차 있고 같을 때뿐이다 - 한쪽만 같거나 빈 열쇠는 아니다.
func TestCardSessionSameLedgerConversation(t *testing.T) {
	for _, c := range []struct {
		name string
		a, b CardSession
		want bool
	}{
		{"둘 다 같음", CardSession{Machine: "m", CC: "c"}, CardSession{ID: "other-row", Machine: "m", CC: "c"}, true},
		{"기계만 같음", CardSession{Machine: "m", CC: "c"}, CardSession{Machine: "m", CC: "d"}, false},
		{"cc 만 같음", CardSession{Machine: "m", CC: "c"}, CardSession{Machine: "n", CC: "c"}, false},
		{"빈 기계", CardSession{CC: "c"}, CardSession{CC: "c"}, false},
		{"빈 cc", CardSession{Machine: "m"}, CardSession{Machine: "m"}, false},
		{"같은 행 id 라도 cc 가 바뀌면(rekey) 다른 대화", CardSession{ID: "s", Machine: "m", CC: "c"}, CardSession{ID: "s", Machine: "m", CC: "c2"}, false},
	} {
		if got := c.a.SameLedgerConversation(c.b); got != c.want {
			t.Errorf("%s: %v, want %v", c.name, got, c.want)
		}
	}
}

// 꼬리표 관문의 방아쇠(설계 표 그대로): 사람 상태가 바뀌거나 차례가 끝나면 탄다. 철자만 · 다른 꼬리표 · 차례 밖 · 처음 묻기는 안 탄다.
func TestTouchesAskedTurnTable(t *testing.T) {
	const (
		h, hd, ha, run = StatusHuman, StatusHumanDone, StatusHumanAsk, StatusRunning
	)
	for _, c := range []struct {
		name          string
		before, after []string
		ends, touches bool
	}{
		{"human → human-done(사람이 답했다를 세션이 만듦)", []string{h}, []string{hd}, false, true},
		{"human → human + 다른 꼬리표", []string{h}, []string{h, "fires:2026-12-31"}, false, false},
		{"옛 철자 owner → human(철자만)", []string{"status:owner"}, []string{h}, false, false},
		{"옛 철자 owner-done → human-done(철자만)", []string{"status:owner-done"}, []string{hd}, false, false},
		{"human-done → + running(맡아 진행)", []string{hd}, []string{hd, run}, true, true},
		{"human-done → 사람 꼬리표 없음(할 일로)", []string{hd}, []string{}, true, true},
		{"human-done → human-ask", []string{hd}, []string{ha}, true, true},
		{"human-done → human(다시 묻기)", []string{hd}, []string{h}, true, true},
		{"옛 철자 owner-done → owner(다시 묻기)", []string{"status:owner-done"}, []string{"status:owner"}, true, true},
		{"human-done + running → human-done(running 떼기)", []string{hd, run}, []string{hd}, false, false},
		{"running 포함 → 무엇이든", []string{h, run}, []string{}, false, false},
		{"차례 밖 → human(처음 묻기)", []string{}, []string{h}, false, false},
		{"human-ask → human(차례 밖에서 묻기)", []string{ha}, []string{h}, false, false},
	} {
		if got := EndsAskedTurn(c.before, c.after); got != c.ends {
			t.Errorf("%s: EndsAskedTurn = %v, want %v", c.name, got, c.ends)
		}
		if got := TouchesAskedTurn(c.before, c.after); got != c.touches {
			t.Errorf("%s: TouchesAskedTurn = %v, want %v", c.name, got, c.touches)
		}
	}
}

func TestHumanState(t *testing.T) {
	for _, c := range []struct {
		labels []string
		want   string
	}{
		{nil, ""},
		{[]string{"x", StatusRunning}, ""},
		{[]string{"x", StatusHumanDone}, StatusHumanDone},
		{[]string{" status:owner "}, StatusHuman},
		{[]string{"status:owner-ask"}, StatusHumanAsk},
	} {
		if got := HumanState(c.labels); got != c.want {
			t.Errorf("HumanState(%v) = %q, want %q", c.labels, got, c.want)
		}
	}
}

func gateAt(s string) *time.Time {
	t, err := time.Parse(time.RFC3339Nano, s)
	if err != nil {
		panic(err)
	}
	return &t
}

// 살아 있는 끝은 max(신호, 기기 관측 + 120초) + 15분이다. 관측이 없으면 모른다(거짓).
func TestAskerAliveUntil(t *testing.T) {
	sig, dev := gateAt("2026-12-11T10:00:00Z"), gateAt("2026-12-11T09:59:00Z")
	for _, c := range []struct {
		name string
		seen ConversationSeen
		want string
		ok   bool
	}{
		{"관측 없음", ConversationSeen{}, "", false},
		{"신호만", ConversationSeen{SignalAt: sig}, "2026-12-11T10:15:00Z", true},
		{"기기만(+120초)", ConversationSeen{DeviceAt: dev}, "2026-12-11T10:16:00Z", true},
		{"둘(기기 + 120초가 더 늦다)", ConversationSeen{SignalAt: sig, DeviceAt: dev}, "2026-12-11T10:16:00Z", true},
		{"둘(신호가 더 늦다)", ConversationSeen{SignalAt: gateAt("2026-12-11T10:05:00Z"), DeviceAt: dev}, "2026-12-11T10:20:00Z", true},
	} {
		got, ok := AskerAliveUntil(c.seen)
		if ok != c.ok || (ok && !got.Equal(*gateAt(c.want))) {
			t.Errorf("%s: (%v, %v), want (%s, %v)", c.name, got, ok, c.want, c.ok)
		}
	}
}

// gateIn 은 물은 대화(m, cc-a)가 연 차례 7 의 관문 입력이다(재료는 아직 안 읽음).
func gateIn(op GateOp, writer *CardSession, now time.Time) GateInput {
	asker := CardSession{ID: "s-asker", Machine: "m", CC: "cc-a"}
	return GateInput{Op: op, Asked: AskedLimit{Only: true, Asker: &asker}, Turn: 7, Writer: writer, Now: now}
}

// 관문 일곱 층과 그 순서: 앞 층에서 판정이 나면 뒤 재료를 안 읽는다(AskerGateStep 의 need). 대변은 살아 있음보다 먼저다.
func TestAskerGateLayers(t *testing.T) {
	now := *gateAt("2026-12-11T10:10:00Z")
	alive := &ConversationSeen{SignalAt: gateAt("2026-12-11T10:00:00Z")}         // until 10:15 - 산다
	gone := &ConversationSeen{SignalAt: gateAt("2026-12-11T09:50:00Z")}          // until 10:05 - 지났다
	edge := &ConversationSeen{SignalAt: gateAt("2026-12-11T09:55:00Z")}          // until 10:10 = now - 지났다(경계는 없음)
	justIn := &ConversationSeen{SignalAt: gateAt("2026-12-11T09:55:00.000001Z")} // until now + 1µs - 산다
	asker := &CardSession{ID: "s-asker", Machine: "m", CC: "cc-a"}
	resume := &CardSession{ID: "s-resume", Machine: "m", CC: "cc-a"} // 같은 cc 의 --resume(다른 원장 행)
	other := &CardSession{ID: "s-other", Machine: "m", CC: "cc-o"}   // 살아 있는 남
	worker := &CardSession{ID: "s-worker", Machine: "m", CC: "cc-w"} // 자기 cc 의 무인 작업자(카드를 띄운 대화가 물은 대화여도)
	far := &CardSession{ID: "s-far", Machine: "m2", CC: "cc-a"}      // 다른 기계의 같은 cc 글
	type want struct {
		kind GateKind
		need GateNeed // 재료를 안 읽은 입력에서 처음 낸 need
	}
	for _, c := range []struct {
		name string
		in   GateInput
		want want
	}{
		{"차례 밖", GateInput{Op: GatePick, Writer: other, Now: now}, want{OpenNoTurn, NeedNothing}},
		{"세션 없는 쓰기", gateIn(GatePick, nil, now), want{OpenSessionless, NeedNothing}},
		{"물은 세션 null", GateInput{Op: GatePick, Asked: AskedLimit{Only: true}, Writer: other, Now: now}, want{OpenNoAsker, NeedNothing}},
		{"물은 대화 자신(관측 안 읽음)", gateIn(GatePick, asker, now), want{PassAsker, NeedNothing}},
		{"같은 cc 의 --resume 행", gateIn(GateFinish, resume, now), want{PassAsker, NeedNothing}},
		{"다른 기계의 같은 cc 글", withSeen(gateIn(GatePick, far, now), alive), want{Refuse, NeedSeen}},
		{"살아 있는 남의 pick", withSeen(gateIn(GatePick, other, now), alive), want{Refuse, NeedSeen}},
		{"자기 cc 의 무인 작업자 finish", withHolder(withSeen(gateIn(GateFinish, worker, now), alive), ""), want{Refuse, NeedHolder}},
		{"남의 finish 이지만 선점 행 자신", withHolder(withSeen(gateIn(GateFinish, other, now), alive), "s-other"), want{PassHolder, NeedHolder}},
		{"같은 cc 의 다른 행은 선점자가 아니다", withHolder(withSeen(gateIn(GateFinish, other, now), alive), "s-other-2"), want{Refuse, NeedHolder}},
		{"선점 예외는 finish 에만(label)", withHolder(withSeen(gateIn(GateLabel, other, now), alive), "s-other"), want{Refuse, NeedSeen}},
		{"선점 예외는 finish 에만(pick)", withHolder(withSeen(gateIn(GatePick, other, now), alive), "s-other"), want{Refuse, NeedSeen}},
		{"선점 예외는 finish 에만(ack)", withHolder(withSeen(gateIn(GateAck, other, now), alive), "s-other"), want{Refuse, NeedSeen}},
		{"관측 행 없음", withSeen(gateIn(GatePick, other, now), nil), want{OpenAskerGone, NeedSeen}},
		{"유예 지남", withSeen(gateIn(GatePick, other, now), gone), want{OpenAskerGone, NeedSeen}},
		{"Now == until 은 없음", withSeen(gateIn(GatePick, other, now), edge), want{OpenAskerGone, NeedSeen}},
		{"until - 1µs 는 산다", withSeen(gateIn(GatePick, other, now), justIn), want{Refuse, NeedSeen}},
		{"물은 대화는 관측이 없어도 자기 쓰기", withSeen(gateIn(GatePick, asker, now), nil), want{PassAsker, NeedNothing}},
	} {
		if got := AskerGate(c.in).Kind; got != c.want.kind {
			t.Errorf("%s: AskerGate = %s, want %s", c.name, got, c.want.kind)
		}
		bare := c.in
		bare.HolderRead, bare.SeenRead, bare.HolderSession, bare.Seen = false, false, "", nil
		if _, need := AskerGateStep(bare); need != c.want.need {
			t.Errorf("%s: 재료 없이 처음 낸 need = %d, want %d", c.name, need, c.want.need)
		}
	}
}

func withSeen(in GateInput, s *ConversationSeen) GateInput {
	in.Seen, in.SeenRead = s, true
	return in
}

func withHolder(in GateInput, h string) GateInput {
	in.HolderSession, in.HolderRead = h, true
	return in
}

// 기기 토큰이면 쓴 세션이 그 토큰의 기계 세션일 때만 대변이 선다(다른 기계의 토큰이 남의 세션 id 를 대면 대변이 아니다).
func TestAskerGateBindsTheTokenMachine(t *testing.T) {
	now := *gateAt("2026-12-11T10:10:00Z")
	asker := &CardSession{ID: "s-asker", Machine: "m", CC: "cc-a"}
	in := withSeen(gateIn(GatePick, asker, now), &ConversationSeen{SignalAt: gateAt("2026-12-11T10:00:00Z")})
	for _, c := range []struct {
		auth string
		want GateKind
	}{{"", PassAsker}, {"m", PassAsker}, {"m2", Refuse}} {
		in.AuthMachine = c.auth
		if got := AskerGate(in).Kind; got != c.want {
			t.Errorf("토큰 기계 %q: %s, want %s", c.auth, got, c.want)
		}
	}
}

// 거절 · 유예 지남 판정은 관측의 마지막 시각과 살아 있는 끝을 싣는다(409 의 current 재료).
func TestAskerGateCarriesTheSeenTimes(t *testing.T) {
	now := *gateAt("2026-12-11T10:10:00Z")
	other := &CardSession{ID: "s-other", Machine: "m", CC: "cc-o"}
	v := AskerGate(withSeen(gateIn(GatePick, other, now), &ConversationSeen{SignalAt: gateAt("2026-12-11T10:00:00Z"), DeviceAt: gateAt("2026-12-11T09:00:00Z")}))
	if !v.Refused() || v.LastSeen == nil || !v.LastSeen.Equal(*gateAt("2026-12-11T10:00:00Z")) || !v.AliveUntil.Equal(*gateAt("2026-12-11T10:15:00Z")) {
		t.Fatalf("판정 = %+v", v)
	}
}

// 일반 활동의 확인 막기는 알림의 차례가 지금 열린 차례와 같을 때뿐이다 - 물은 세션 유무와 무관하다.
func TestTurnBoundAck(t *testing.T) {
	n := func(v int64) *int64 { return &v }
	asker := &CardSession{ID: "s", Machine: "m", CC: "c"}
	for _, lim := range []struct {
		name string
		l    AskedLimit
	}{{"asker 세션", AskedLimit{Only: true, Asker: asker}}, {"asker null", AskedLimit{Only: true}}, {"칸 없는 옛 기록", AskedLimit{}}} {
		for _, c := range []struct {
			name  string
			notif *int64
			open  int64
			want  bool
		}{
			{"turn NULL(이 판 앞의 알림)", nil, 7, false},
			{"turn 0(차례 밖에서 난 알림)", n(0), 7, false},
			{"같은 차례", n(7), 7, true},
			{"다른 차례(다시 물음)", n(6), 7, false},
			{"차례 닫힘", n(7), 0, false},
		} {
			if got := TurnBoundAck(c.notif, AskedOpen{Turn: c.open, Asked: lim.l}); got != c.want {
				t.Errorf("%s · %s: %v, want %v", lim.name, c.name, got, c.want)
			}
		}
	}
}

// 수신함 가르기에서 알림이 카드의 몫을 따르는 것은 지금 열린 물은 차례에 묶인 알림과 묶음 없는 옛 알림(turn NULL)이다. 같은 집합을 계획기가
// 카드의 지금 물은 세션 제한으로 울린다(NotificationAsked 가 카드 제한 · 멈추지 않음) - 0 · 끝난 차례는 그 제한 밖이다.
func TestInboxTurnBound(t *testing.T) {
	n := func(v int64) *int64 { return &v }
	card := AskedLimit{Only: true, Asker: &CardSession{ID: "s", Machine: "m", CC: "c"}}
	for _, c := range []struct {
		name  string
		notif *int64
		open  int64
		want  bool
	}{
		{"turn NULL(이 판 앞의 알림) - 카드의 지금 차례를 따른다", nil, 7, true},
		{"turn NULL · 열린 물은 차례 아님", nil, 0, false},
		{"turn 0(차례 밖에서 난 알림)", n(0), 7, false},
		{"같은 차례", n(7), 7, true},
		{"다른 차례(다시 물음)", n(6), 7, false},
		{"차례 닫힘", n(7), 0, false},
	} {
		open := AskedOpen{Turn: c.open, Asked: card}
		if got := InboxTurnBound(c.notif, open); got != c.want {
			t.Errorf("%s: %v, want %v", c.name, got, c.want)
		}
		limit := AskedLimit{}
		if c.open > 0 {
			limit = card
		}
		got, stop := NotificationAsked(c.notif, c.open, limit)
		if planned := c.open > 0 && !stop && got.Only && got.Asker == card.Asker; planned != c.want {
			t.Errorf("%s: 수신함 몫 %v 와 계획기의 카드 제한 %v(%+v, stop %v)가 다르다", c.name, c.want, planned, got, stop)
		}
	}
}

// 닫기가 확인으로 적지 않을 차례는 답의 수신권이 없는 갈래(선점 행의 마무리 · 세션 없는 쓰기 · 그림자의 거절)의 그 차례뿐이다. 물은
// 대화 자신과 관문이 열린 갈래는 지금처럼 확인한다(0). 차례가 없으면(0) 늘 0 이다.
func TestCloseHeldTurn(t *testing.T) {
	for k, want := range map[GateKind]int64{
		PassAsker: 0, OpenNoTurn: 0, OpenNoAsker: 0, OpenAskerGone: 0,
		PassHolder: 7, OpenSessionless: 7, Refuse: 7,
	} {
		if got := CloseHeldTurn(GateInput{Op: GateFinish, Turn: 7}, GateVerdict{Kind: k}); got != want {
			t.Errorf("%s: %d, want %d", k, got, want)
		}
		if got := CloseHeldTurn(GateInput{Op: GateFinish}, GateVerdict{Kind: k}); got != 0 {
			t.Errorf("%s · 차례 없음: %d, want 0", k, got)
		}
	}
}

// 수신함 몫은 관문 판정을 옮긴 것이다. PassHolder 는 pick 판정에 안 나오고, 나오면 숨긴다(답은 물은 대화의 것).
func TestInboxShare(t *testing.T) {
	for k, want := range map[GateKind]Share{
		PassAsker: ShareMine, OpenNoTurn: ShareOpen, OpenSessionless: ShareUnsplit, OpenNoAsker: ShareNoReceiver,
		OpenAskerGone: ShareNoReceiver, Refuse: ShareOthers, PassHolder: ShareOthers,
	} {
		if got := InboxShare(GateVerdict{Kind: k}); got != want {
			t.Errorf("%s: %q, want %q", k, got, want)
		}
	}
	// 불변: Mine 은 pick 의 대변 통과뿐이다.
	now := *gateAt("2026-12-11T10:10:00Z")
	for _, w := range []*CardSession{{ID: "s-asker", Machine: "m", CC: "cc-a"}, {ID: "o", Machine: "m", CC: "cc-o"}} {
		v := AskerGate(withSeen(gateIn(GatePick, w, now), &ConversationSeen{SignalAt: gateAt("2026-12-11T10:00:00Z")}))
		if (InboxShare(v) == ShareMine) != (v.Kind == PassAsker) {
			t.Errorf("%s: 몫 %q 와 판정 %s 가 어긋난다", w.ID, InboxShare(v), v.Kind)
		}
	}
}
