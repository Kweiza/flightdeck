package board

import (
	"testing"
	"time"

	"github.com/kweiza/flightdeck/internal/judge"
)

// 받을 세션 칸: 답 대기는 대기열 차례(none · quiet)에만, /clear 힌트는 물은 대화가 있을 때만 싣는다. 살아 있는 끝이 없으면 칸이 없다.
func TestReceiverOf(t *testing.T) {
	at := time.Date(2026, 12, 11, 10, 0, 0, 0, time.UTC)
	asker := &judge.CardSession{ID: "s-a", Machine: "m", CC: "cc-a"}
	wait := Waiting{Count: 2, Since: at}
	for _, c := range []struct {
		name    string
		view    judge.ReceiverView
		waiting bool
		cleared bool
	}{
		{"없음 · 답 대기", judge.ReceiverView{State: judge.ReceiverNone, Turn: 7, Mark: 9}, true, false},
		{"조용함 · 답 대기 · /clear", judge.ReceiverView{State: judge.ReceiverQuiet, Asker: asker, Turn: 7, Mark: 9, LastSeen: &at}, true, true},
		{"살아 있음 · 답 대기 안 실음", judge.ReceiverView{State: judge.ReceiverAlive, Asker: asker, Turn: 7, Mark: 9,
			AliveUntil: at.Add(time.Minute)}, false, true},
		{"옛 기록 · 답 대기 안 실음", judge.ReceiverView{State: judge.ReceiverLegacy, Turn: 7}, false, false},
	} {
		got := ReceiverOf(c.view, "label", "cc-new", wait)
		if (got.Waiting != nil) != c.waiting || (got.Cleared != "") != c.cleared {
			t.Errorf("%s: %+v, want waiting %v cleared %v", c.name, got, c.waiting, c.cleared)
		}
		if got.State != string(c.view.State) || got.Turn != c.view.Turn || got.Mark != c.view.Mark {
			t.Errorf("%s: 상태 · 차례 · 세대를 안 실었다 %+v", c.name, got)
		}
		if (got.AliveUntil != nil) != !c.view.AliveUntil.IsZero() || (got.Label != "") != (c.view.Asker != nil) {
			t.Errorf("%s: 살아 있는 끝 · 표지 %+v", c.name, got)
		}
	}
	if got := ReceiverOf(judge.ReceiverView{State: judge.ReceiverNone, Turn: 7}, "", "", Waiting{}); got.Waiting != nil {
		t.Errorf("열린 답 0 건에 waiting 을 실었다: %+v", got.Waiting)
	}
}
