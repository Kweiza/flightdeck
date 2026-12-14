package judge

import (
	"strings"
	"testing"
	"time"
)

// 끝 관측은 최신 방문의 것만, 먼저 적힌 것(순번이 작은 쪽)이다. 창 떠남도 끝 관측이고 시각 비교는 없다.
func TestConversationEnded(t *testing.T) {
	t0 := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	open := &Visit{Seq: 10, Window: "w1", CC: "h"}
	closed := &Visit{Seq: 10, Window: "w1", CC: "h", LeftSeq: 20}
	for name, tc := range map[string]struct {
		hv     *Visit
		marks  []VisitEnd
		want   string
		wantOK bool
	}{
		"창 기록 없음":       {nil, []VisitEnd{{How: EndSessionEnd, Seq: 5}}, "", false},
		"열린 방문 · 표지 없음": {open, nil, "", false},
		"열린 방문 · 종료 훅":  {open, []VisitEnd{{How: EndSessionEnd, Seq: 15}}, EndSessionEnd, true},
		"닫힌 방문 · 표지 없음": {closed, nil, EndWindowLeft, true},
		"떠남보다 먼저 적힌 끝":  {closed, []VisitEnd{{How: EndProcessGone, Seq: 19, At: t0.Add(time.Hour)}}, EndProcessGone, true},
		"떠남보다 뒤에 적힌 끝":  {closed, []VisitEnd{{How: EndSessionEnd, Seq: 21, At: t0.Add(-time.Hour)}}, EndWindowLeft, true},
		"두 표지 중 앞의 것":   {open, []VisitEnd{{How: EndProcessGone, Seq: 18}, {How: EndSessionEnd, Seq: 12}}, EndSessionEnd, true},
	} {
		t.Run(name, func(t *testing.T) {
			got, ok := ConversationEnded(tc.hv, t0, tc.marks)
			if ok != tc.wantOK || got.How != tc.want {
				t.Fatalf("= %+v %v, want %q %v", got, ok, tc.want, tc.wantOK)
			}
			if got.How == EndWindowLeft && (!got.At.Equal(t0) || got.Seq != 20) {
				t.Fatalf("창 떠남의 순번 · 시각 = %+v", got)
			}
		})
	}
}

// 창 후계는 넘겨받기 판정 그대로다: 재료가 없으면 모름, 판정이 서면 yes, 아니면 no.
func TestWindowSuccessor(t *testing.T) {
	cur := &Visit{Seq: 30, Window: "w1", CC: "r"}
	hv := &Visit{Seq: 10, Window: "w1", CC: "h", LeftSeq: 30}
	ok := TakeFacts{RequesterOwned: true, Window: WindowProven, WindowID: "w1", RequesterCC: "r", Current: cur, RequesterLatest: cur,
		RequestVisit: 30, HolderOwned: true, HolderCC: "h", HolderLatest: hv}
	if got := WindowSuccessor(nil); got != SuccessorUnknown {
		t.Fatalf("nil = %s", got)
	}
	if got := WindowSuccessor(&ok); got != SuccessorYes {
		t.Fatalf("선다 = %s", got)
	}
	no := ok
	no.HolderOpenElsewhere = true
	if got := WindowSuccessor(&no); got != SuccessorNo {
		t.Fatalf("다른 곳에 열림 = %s", got)
	}
	revoked := ok
	revoked.Window = WindowRevoked
	if got := WindowSuccessor(&revoked); got != SuccessorNo {
		t.Fatalf("폐기된 창 = %s", got)
	}
}

func TestEndReasonOK(t *testing.T) {
	for r, want := range map[string]bool{"": true, "clear": true, strings.Repeat("a", 64): true, strings.Repeat("a", 65): false,
		"a\tb": false, string([]byte{0xc3}): false} {
		if EndReasonOK(r) != want {
			t.Fatalf("EndReasonOK(%q) != %v", r, want)
		}
	}
	if !EndReportHow(EndSessionEnd) || !EndReportHow(EndProcessGone) || EndReportHow(EndWindowLeft) || EndReportHow("") {
		t.Fatal("보고할 수 있는 갈래가 틀렸다")
	}
}
