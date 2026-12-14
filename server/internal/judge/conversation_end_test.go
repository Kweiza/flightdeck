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

// 반사실 판정: holder_open_elsewhere 로 거절된 재료에서 종료 훅 표지가 있는 다른 곳 방문을 닫힌 것으로 치면 선다 - 단 표지 없는 방문이 하나라도
// 남거나 뒤 줄(holder_current · holder_signaled)이 거절하면 서지 않는다. 판정 재료는 바뀌지 않는다(값 복사).
func TestTakeIfEndClosed(t *testing.T) {
	const w = "w00000000000000aa"
	base := func() TakeFacts {
		return TakeFacts{RequesterOwned: true, Window: WindowProven, WindowID: w, RequesterCC: "cc-r", RequestVisit: 10,
			Current: &Visit{Seq: 10, Window: w, CC: "cc-r"}, RequesterLatest: &Visit{Seq: 10, Window: w, CC: "cc-r"},
			HolderOwned: true, HolderCC: "cc-h", HolderLatest: &Visit{Seq: 5, Window: w, CC: "cc-h", LeftSeq: 10}, HolderOpenElsewhere: true}
	}
	for _, c := range []struct {
		name          string
		edit          func(*TakeFacts)
		open, sessEnd int
		want          string
	}{
		{"다른 곳 방문이 모두 종료 훅 표지", func(*TakeFacts) {}, 2, 2, EndClosedYes},
		{"표지 없는 방문이 남음", func(*TakeFacts) {}, 2, 1, EndClosedNo},
		{"표지 없음", func(*TakeFacts) {}, 1, 0, EndClosedNo},
		{"C5 쥔 대화가 R 보다 늦게 떠남", func(f *TakeFacts) { f.HolderLatest.LeftSeq = 11 }, 1, 1, EndClosedNo},
		{"C6 떠난 뒤 신호", func(f *TakeFacts) { f.HolderLatest.LastSignalSeq = 10 }, 1, 1, EndClosedNo},
		// 어긋난 재료는 모름이다(yes 로 새지 않는다).
		{"거절은 다른 곳 열림인데 센 열린 방문 0", func(*TakeFacts) {}, 0, 0, EndClosedUnknown},
		{"표지 수가 열린 수보다 많다", func(*TakeFacts) {}, 1, 2, EndClosedUnknown},
		{"재료에 다른 곳 열림이 없다", func(f *TakeFacts) { f.HolderOpenElsewhere = false }, 1, 1, EndClosedUnknown},
	} {
		t.Run(c.name, func(t *testing.T) {
			f := base()
			c.edit(&f)
			was := f.HolderOpenElsewhere
			if got := TakeIfEndClosed(f, c.open, c.sessEnd); got != c.want {
				t.Fatalf("= %s, want %s", got, c.want)
			}
			if f.HolderOpenElsewhere != was {
				t.Fatal("반사실이 판정 재료를 바꿨다")
			}
		})
	}
}

// 표지 없는 끝 계측 사건의 받기: 같은 열쇠는 한 줄, 상한 아래는 적고, 상한에 막 닿으면 넘침 표지 한 줄, 그 너머는 버린다. 열쇠는 갈래 · 방문 ·
// 창 · 대화가 다 같아야 같다.
func TestEndMeasureAdmit(t *testing.T) {
	k := EndMeasureKey{How: EndSessionEnd, Visit: 3, Window: "w", CC: "cc"}
	if w, o := EndMeasureAdmit(nil, k); !w || o {
		t.Fatalf("빈 앞 = %v %v", w, o)
	}
	if w, _ := EndMeasureAdmit([]EndMeasureKey{k}, k); w {
		t.Fatal("같은 열쇠를 다시 적었다")
	}
	for name, other := range map[string]EndMeasureKey{
		"갈래": {How: EndProcessGone, Visit: 3, Window: "w", CC: "cc"}, "방문": {How: EndSessionEnd, Visit: 4, Window: "w", CC: "cc"},
		"창": {How: EndSessionEnd, Visit: 3, Window: "v", CC: "cc"}, "대화": {How: EndSessionEnd, Visit: 3, Window: "w", CC: "cd"},
	} {
		if w, o := EndMeasureAdmit([]EndMeasureKey{other}, k); !w || o {
			t.Fatalf("%s 가 다른 열쇠를 같은 것으로 셌다", name)
		}
	}
	prior := make([]EndMeasureKey, EndMeasureCap-1)
	for i := range prior {
		prior[i] = EndMeasureKey{How: EndSessionEnd, Visit: int64(100 + i)}
	}
	if w, o := EndMeasureAdmit(prior, k); !w || o {
		t.Fatalf("상한 아래 = %v %v", w, o)
	}
	prior = append(prior, EndMeasureKey{How: EndSessionEnd, Visit: 99})
	if w, o := EndMeasureAdmit(prior, k); !w || !o {
		t.Fatalf("상한에 닿음 = %v %v", w, o)
	}
	prior = append(prior, EndMeasureKey{OverCap: true})
	if w, _ := EndMeasureAdmit(prior, k); w {
		t.Fatal("넘침 뒤에 적었다")
	}
}

// 끝 관측 칸은 최신 방문의 관측(ConversationEnded)이고, 관측이 없으면 none 이다. 창 기록(최신 방문)이 없거나 최신 방문이 창을 증명 못 했으면
// none 이 아니라 no_record(모름)다.
func TestEndViewOf(t *testing.T) {
	t0 := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	if got := EndViewOf(nil, t0, []VisitEnd{{How: EndSessionEnd, Seq: 5, At: t0}}); got != (EndView{How: EndNoRecord}) {
		t.Fatalf("창 기록 없음 = %+v", got)
	}
	open := &Visit{Seq: 10, Window: "w1", CC: "h"}
	if got := EndViewOf(open, time.Time{}, nil); got != (EndView{How: EndNone}) {
		t.Fatalf("열린 방문 = %+v", got)
	}
	if got := EndViewOf(open, time.Time{}, []VisitEnd{{How: EndProcessGone, Seq: 12, At: t0}}); got != (EndView{How: EndProcessGone, At: t0}) {
		t.Fatalf("표지 = %+v", got)
	}
	if got := EndViewOf(&Visit{Seq: 10, Window: "w1", LeftSeq: 11}, t0, nil); got != (EndView{How: EndWindowLeft, At: t0}) {
		t.Fatalf("창 떠남 = %+v", got)
	}
	// 창을 증명 못 한 최신 방문(창 없는 방문 - 끝 표지 · 창 떠남을 못 받는다)도 「끝 보고 없음」이 아니라 모름이다.
	if got := EndViewOf(&Visit{Seq: 10, CC: "h"}, time.Time{}, nil); got != (EndView{How: EndNoRecord}) {
		t.Fatalf("창을 증명 못 한 방문 = %+v", got)
	}
}

// 기기 토큰의 끝 관측 범위: 같은 계정 · 같은 기기다. 계정이나 기기가 비면 아무것도 못 본다(화면 세션의 범위는 service 의 회수 권한 규칙).
func TestEndViewerSees(t *testing.T) {
	card := func(account, machine string) OwnerCard {
		return OwnerCard{CardSession: CardSession{ID: "s", Machine: machine, CC: "c"}, Account: account}
	}
	dev := EndViewer{Account: "a", Machine: "m"}
	for name, tc := range map[string]struct {
		v    EndViewer
		c    OwnerCard
		want bool
	}{
		"같은 계정 · 같은 기기":    {dev, card("a", "m"), true},
		"같은 계정 · 다른 기기":    {dev, card("a", "m2"), false},
		"다른 계정 · 같은 기기 id": {dev, card("b", "m"), false},
		"계정 없는 카드":         {dev, card("", "m"), false},
		"계정 없는 주체":         {EndViewer{Machine: "m"}, card("", "m"), false},
		"기계 없는 주체":         {EndViewer{Account: "a"}, card("a", ""), false},
	} {
		if got := tc.v.Sees(tc.c); got != tc.want {
			t.Fatalf("%s = %v", name, got)
		}
	}
}

// 끝 관측 한 줄을 거절 글에 잇는 꼴은 하나다: 마침표로 끝난 글 뒤에 빈칸 · 그 줄 · 마침표. 칸이 없거나 모르는 갈래면 글 그대로다.
func TestWithEndLine(t *testing.T) {
	none := EndView{How: EndNone}
	for _, tc := range []struct {
		m    string
		e    *EndView
		want string
	}{
		{"거절", &none, "거절. 쥔 대화의 끝 보고 없음."},
		{"거절.", &none, "거절. 쥔 대화의 끝 보고 없음."},
		{"거절", nil, "거절"},
		{"거절", &EndView{How: "zzz"}, "거절"},
	} {
		if got := WithEndLine(tc.m, tc.e); got != tc.want {
			t.Errorf("WithEndLine(%q, %+v) = %q, want %q", tc.m, tc.e, got, tc.want)
		}
	}
}

// 보드 꼬리는 끝이 관측된 갈래에만 선다.
func TestEndObserved(t *testing.T) {
	for how, want := range map[string]bool{EndSessionEnd: true, EndProcessGone: true, EndWindowLeft: true,
		EndNone: false, EndNoRecord: false, EndUnread: false, "": false} {
		if EndObserved(how) != want {
			t.Errorf("EndObserved(%q) != %v", how, want)
		}
	}
}

// 끝 관측 한 줄: 보고된 끝 · 창 떠남은 시각(있으면)과 「선점은 그대로다」, 없음 · 못 읽음은 그 말, 모르는 갈래는 빈 글이다.
func TestEndLine(t *testing.T) {
	at := time.Date(2026, 12, 1, 3, 4, 0, 0, time.FixedZone("KST", 9*3600))
	for e, want := range map[EndView]string{
		{How: EndSessionEnd, At: at}:  "쥔 대화는 2026-11-30 18:04Z에 끝났다고 보고됐다(SessionEnd) · 선점은 그대로다",
		{How: EndProcessGone, At: at}: "쥔 대화는 2026-11-30 18:04Z에 끝났다고 보고됐다(프로세스 사라짐) · 선점은 그대로다",
		{How: EndSessionEnd}:          "쥔 대화는 끝났다고 보고됐다(SessionEnd) · 선점은 그대로다",
		{How: EndWindowLeft, At: at}:  "쥔 대화는 2026-11-30 18:04Z에 그 창을 떠났다(같은 창에 다음 대화) · 선점은 그대로다",
		{How: EndNone}:                "쥔 대화의 끝 보고 없음",
		{How: EndNoRecord}:            "쥔 대화의 창 기록이 없거나 창을 증명 못 해 끝을 알 수 없다",
		{How: EndUnread}:              "쥔 대화의 끝 관측을 못 읽었다",
		{How: "zzz"}:                  "",
	} {
		if got := EndLine(e); got != want {
			t.Fatalf("EndLine(%+v) = %q, want %q", e, got, want)
		}
	}
}
