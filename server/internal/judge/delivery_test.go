package judge

import "testing"

// 받을 대화: 물은 대화가 있고 답을 쓴 대화가 그 대화가 아닐 때만. 제한 없는 차례 · 물은 대화 없음 · 물은 대화 자신의 답은 nil 이다.
func TestDeliveryTarget(t *testing.T) {
	asker := &CardSession{ID: "s", Machine: "m", CC: "c"}
	for _, c := range []struct {
		name        string
		asked       AskedLimit
		machine, cc string
		want        bool
	}{
		{"보드 답 · 물은 대화 있음", AskedLimit{Only: true, Asker: asker}, "", "", true},
		{"제한 없는 차례", AskedLimit{Asker: asker}, "", "", false},
		{"물은 대화 없음", AskedLimit{Only: true}, "", "", false},
		{"물은 대화 자신의 채팅 답", AskedLimit{Only: true, Asker: asker}, "m", "c", false},
		{"같은 기계 다른 대화의 답", AskedLimit{Only: true, Asker: asker}, "m", "c2", true},
		{"다른 기계 같은 cc 의 답", AskedLimit{Only: true, Asker: asker}, "m2", "c", true},
	} {
		got := DeliveryTarget(c.asked, c.machine, c.cc)
		if (got != nil) != c.want || got != nil && (got.Machine != "m" || got.CC != "c" || got.ID != "s") {
			t.Errorf("%s: %+v, want 받을 대화 %v", c.name, got, c.want)
		}
	}
}

// 보고하는 대화가 받을 대화인가 - 기계와 cc 둘 다 같아야 한다(한 겹씩 빼면 거짓).
func TestDeliveryMine(t *testing.T) {
	row := CardSession{ID: "s", Machine: "m", CC: "c"}
	for _, c := range []struct {
		name                string
		row                 CardSession
		cc, machine, target string
		want                bool
	}{
		{"같은 대화", row, "c", "m", "c", true},
		{"다른 기계", row, "c", "m2", "c", false},
		{"다른 cc", row, "c2", "m", "c", false},
		{"빈 기계", CardSession{CC: "c"}, "c", "", "c", false},
		{"빈 cc", row, "", "m", "", false},
	} {
		if got := DeliveryMine(c.row, c.cc, c.machine, c.target); got != c.want {
			t.Errorf("%s: %v, want %v", c.name, got, c.want)
		}
	}
}

// 출력 시도 · 수령의 상태 옮김 표와 「전달 미확인」 문턱.
func TestDeliverySteps(t *testing.T) {
	for _, c := range []struct {
		state string
		want  DeliveryStep
	}{
		{DeliveryPending, DeliveryStep{Next: DeliveryEmitted}},
		{DeliveryEmitted, DeliveryStep{Next: DeliveryEmitted}},
		{DeliveryReceived, DeliveryStep{Next: DeliveryReceived, Unchanged: true}},
		{DeliveryClosed, DeliveryStep{Next: DeliveryClosed, Unchanged: true}},
		{DeliverySuperseded, DeliveryStep{Next: DeliverySuperseded, Unchanged: true}},
	} {
		if got := DeliveryEmitStep(c.state); got != c.want {
			t.Errorf("출력 시도 %s: %+v, want %+v", c.state, got, c.want)
		}
	}
	for _, c := range []struct {
		name               string
		state              string
		asks, closed, held bool
		want               DeliveryStep
		stale              bool // 줄의 차례가 지금 물은 차례가 아니다(나머지 칸은 지금 차례)
	}{
		{"작업 카드", DeliveryPending, false, false, false, DeliveryStep{Next: DeliveryReceived}, false},
		{"작업 카드 · 쥠", DeliveryEmitted, false, false, true, DeliveryStep{Next: DeliveryReceived}, false},
		{"묻기 카드", DeliveryEmitted, true, false, false, DeliveryStep{Next: DeliveryClosed, Close: true}, false},
		{"이미 닫힌 묻기 카드", DeliveryPending, true, true, false, DeliveryStep{Next: DeliveryClosed}, false},
		{"쥔 묻기 카드", DeliveryPending, true, false, true, DeliveryStep{Next: DeliveryReceived, Held: true}, false},
		{"이미 받음", DeliveryReceived, true, false, false, DeliveryStep{Next: DeliveryReceived, Unchanged: true}, false},
		{"이미 닫힘", DeliveryClosed, true, true, false, DeliveryStep{Next: DeliveryClosed, Unchanged: true}, false},
		{"덮임", DeliverySuperseded, true, false, false, DeliveryStep{Next: DeliverySuperseded, Unchanged: true, Superseded: true}, false},
		{"모르는 상태", "lost", false, false, false, DeliveryStep{Next: "lost", Unchanged: true, Superseded: true}, false},
		{"지난 차례의 열린 줄 · 묻기 카드", DeliveryEmitted, true, false, false,
			DeliveryStep{Next: DeliveryEmitted, Unchanged: true, Superseded: true}, true},
		{"지난 차례의 열린 줄 · 작업 카드", DeliveryPending, false, false, false,
			DeliveryStep{Next: DeliveryPending, Unchanged: true, Superseded: true}, true},
		{"지난 차례 · 이미 받음(되풀이)", DeliveryReceived, true, false, false, DeliveryStep{Next: DeliveryReceived, Unchanged: true}, true},
	} {
		if got := DeliveryReceiveStep(c.state, !c.stale, c.asks, c.closed, c.held); got != c.want {
			t.Errorf("수령 %s: %+v, want %+v", c.name, got, c.want)
		}
	}
	for _, c := range []struct {
		state string
		emits int64
		want  bool
	}{
		{DeliveryEmitted, DeliveryBadgeEmits - 1, false},
		{DeliveryEmitted, DeliveryBadgeEmits, true},
		{DeliveryPending, DeliveryBadgeEmits + 1, true},
		{DeliveryReceived, DeliveryBadgeEmits, false},
		{DeliverySuperseded, DeliveryBadgeEmits, false},
	} {
		if got := DeliveryUnconfirmed(c.state, c.emits); got != c.want {
			t.Errorf("미확인 %s · %d: %v, want %v", c.state, c.emits, got, c.want)
		}
	}
	if !ReceiptOK(ReceiptTranscript) || !ReceiptOK(ReceiptAction) || ReceiptOK("") || ReceiptOK("guess") {
		t.Error("수령 근거 꼴")
	}
}
