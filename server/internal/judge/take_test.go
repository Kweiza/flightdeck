package judge

import (
	"slices"
	"strings"
	"testing"
)

// 넘겨받기 자격(TakeVerdict)의 표 시험이다. 기준 사실(ok)에서 줄 하나씩만 어긋나게 해 그 줄의 사유가 나오는지 잰다 - 한 겹씩 빠진 변이가
// 각자 빨강이 되게.
func TestTakeVerdict(t *testing.T) {
	const w, other = "w00000000000000aa", "w00000000000000bb"
	base := func() TakeFacts {
		return TakeFacts{
			RequesterOwned: true, Window: WindowProven, WindowID: w, RequesterCC: "cc-r", RequestVisit: 10,
			Current:         &Visit{Seq: 10, Window: w, CC: "cc-r"},
			RequesterLatest: &Visit{Seq: 10, Window: w, CC: "cc-r"},
			HolderOwned:     true, HolderCC: "cc-h",
			HolderLatest: &Visit{Seq: 5, Window: w, CC: "cc-h", LeftSeq: 10},
		}
	}
	// side 는 그 사유가 어느 쪽 줄인가다: 요청 쪽(TakeRequester 가 같은 사유를 낸다)이면 true, 쥔 쪽 · 통과면 false(TakeRequester 는 통과).
	for _, c := range []struct {
		name      string
		edit      func(*TakeFacts)
		want      string
		requester bool
	}{
		{"같은 창의 앞 방문 · 조용함", func(*TakeFacts) {}, "", false},
		{"떠나기 전 신호는 괜찮다", func(f *TakeFacts) { f.HolderLatest.LastSignalSeq = 9 }, "", false}, // CHECK 가 막는 값이지만 판정은 R 진입과만 비교한다
		{"A2 남의 계정 · 기기 요청 카드", func(f *TakeFacts) { f.RequesterOwned = false }, TakeOtherDevice, true},
		{"A2 가 창보다 먼저", func(f *TakeFacts) { f.RequesterOwned = false; f.Window = WindowMismatch }, TakeOtherDevice, true},
		{"A5 창 행 없음", func(f *TakeFacts) { f.Window = WindowUnknown }, TakeNoWindow, true},
		{"A5 폐기된 창", func(f *TakeFacts) { f.Window = WindowRevoked }, TakeWindowUnproven, true},
		{"A5 증표 틀림", func(f *TakeFacts) { f.Window = WindowMismatch }, TakeWindowUnproven, true},
		{"A6 창의 열린 방문 없음", func(f *TakeFacts) { f.Current = nil }, TakeNotCurrent, true},
		{"A6 열린 방문이 다른 대화", func(f *TakeFacts) { f.Current.CC = "cc-x" }, TakeNotCurrent, true},
		{"A6 요청 대화 모름", func(f *TakeFacts) { f.RequesterCC = "" }, TakeNotCurrent, true},
		{"A6 요청 대화가 다른 곳에서 더 늦게 열림", func(f *TakeFacts) { f.RequesterLatest = &Visit{Seq: 12, CC: "cc-r"} }, TakeNotCurrent, true},
		{"A6 요청 대화의 방문 없음", func(f *TakeFacts) { f.RequesterLatest = nil }, TakeNotCurrent, true},
		// A7 - 같은 창이 R → H → R 로 돌아온 뒤 도착한 첫 R 방문의 늦은 요청(카드 · cc · 창 증표는 지금 방문과 같다).
		{"A7 앞 방문의 늦은 요청", func(f *TakeFacts) { f.RequestVisit = 4 }, TakeStaleVisit, true},
		{"A7 방문을 안 댐", func(f *TakeFacts) { f.RequestVisit = 0 }, TakeStaleVisit, true},
		{"A7 지금 방문보다 큰 번호", func(f *TakeFacts) { f.RequestVisit = 11 }, TakeStaleVisit, true},
		{"A6 이 A7 보다 먼저", func(f *TakeFacts) { f.Current = nil; f.RequestVisit = 4 }, TakeNotCurrent, true},
		{"A5 가 A7 보다 먼저(옛 세대의 번호는 옛 증표와만)", func(f *TakeFacts) { f.Window = WindowMismatch; f.RequestVisit = 4 }, TakeWindowUnproven, true},
		{"C1 남의 계정 · 기기 카드", func(f *TakeFacts) { f.HolderOwned = false }, TakeOtherDevice, false},
		{"C2 쥔 대화 모름", func(f *TakeFacts) { f.HolderCC = "" }, TakeHolderUnseen, false},
		{"C3 쥔 대화의 방문 없음", func(f *TakeFacts) { f.HolderLatest = nil }, TakeHolderUnseen, false},
		{"C4 다른 창", func(f *TakeFacts) { f.HolderLatest.Window = other }, TakeOtherWindow, false},
		{"C4 증명 안 된 띄움으로 다시 열림", func(f *TakeFacts) { f.HolderLatest = &Visit{Seq: 11, CC: "cc-h"} }, TakeHolderRelaunched, false},
		{"C4b 쥔 대화가 다른 창에 열려 있음", func(f *TakeFacts) { f.HolderOpenElsewhere = true }, TakeHolderOpenElsewhere, false},
		{"C4 가 C4b 보다 먼저", func(f *TakeFacts) { f.HolderLatest.Window = other; f.HolderOpenElsewhere = true }, TakeOtherWindow, false},
		{"C5 쥔 방문이 열림", func(f *TakeFacts) { f.HolderLatest.LeftSeq = 0 }, TakeHolderCurrent, false},
		{"C5 R 진입 뒤에 닫힘", func(f *TakeFacts) { f.HolderLatest.LeftSeq = 11 }, TakeHolderCurrent, false},
		{"C7 R 진입 뒤 신호", func(f *TakeFacts) { f.HolderLatest.LastSignalSeq = 11 }, TakeHolderSignaled, false},
		{"C7 R 진입과 같은 순번의 신호", func(f *TakeFacts) { f.HolderLatest.LastSignalSeq = 10 }, TakeHolderSignaled, false},
		{"요청 쪽이 쥔 쪽보다 먼저", func(f *TakeFacts) { f.Window = WindowUnknown; f.HolderOwned = false }, TakeNoWindow, true},
	} {
		f := base()
		c.edit(&f)
		ok, why := TakeVerdict(f)
		if ok != (c.want == "") || why != c.want {
			t.Errorf("%s: TakeVerdict = %v %q(기대 %q)", c.name, ok, why, c.want)
		}
		want := ""
		if c.requester {
			want = c.want
		}
		if got := TakeRequester(f); got != want {
			t.Errorf("%s: TakeRequester = %q(기대 %q) - TakeVerdict 의 요청 쪽 줄과 어긋난다", c.name, got, want)
		}
	}
}

func TestWindowIDShape(t *testing.T) {
	for v, want := range map[string]bool{"w00000000000000aa": true, "w0123456789abcdef": true, "": false, "w00000000000000AA": false,
		"w00000000000000a": false, "w00000000000000aaa": false, "x00000000000000aa": false} {
		if WindowIDShape.MatchString(v) != want {
			t.Errorf("WindowIDShape(%q) = %v", v, !want)
		}
	}
}

// stale_visit 의 처방은 「다시 불러라」로 끝나지 않는다: 이 창의 증표 파일이 지금 방문을 끝내 못 받았으면 다시 불러도 같은 번호라 또
// stale_visit 다 - 그때의 길(이 대화를 다시 띄워 지금 방문을 받기 · 사람 회수)을 함께 말한다.
func TestStaleVisitGuidanceNamesTheWayOutWhenItRepeats(t *testing.T) {
	_, g := TakeRefusal(TakeStaleVisit, "p", "t1")
	for _, want := range []string{"다시 불러라", "거듭 나면", "다시 띄워", ReclaimLine("p", "t1")} {
		if !strings.Contains(g, want) {
			t.Errorf("stale_visit 처방에 %q 가 없다: %s", want, g)
		}
	}
}

// 거절 글은 사유 · 회수 앞 처방(Lead) · 회수 줄(Reclaim) 셋이고, 처방 전체(Guidance - 409)는 Lead 「. 아니면 」 Reclaim 이다(하나만 있으면
// 그것). 회수가 처방인 사유는 Reclaim 이 그 항목의 회수 줄이고, 그 사유에만 맞는 길(holder_signaled 의 /mcp 재연결 · FD_SESSION 셸 닫기)은
// Lead 에 있다 - 배너(Lead 만)와 409(Guidance)가 같은 글에서 나온다. TakeRefusal 은 그 둘(Reason · Guidance)이다.
func TestTakeRefusalSplitsLeadAndReclaim(t *testing.T) {
	reclaimed := []string{TakeOtherWindow, TakeHolderCurrent, TakeHolderRelaunched, TakeHolderSignaled, TakeStaleVisit, TakeNoWindow,
		TakeWindowUnproven, TakeNotCurrent, TakeHolderOpenElsewhere, TakeHolderUnseen, "모르는-사유"}
	plain := []string{TakeNothing, TakeUndisclosed, TakePast, TakeNotDevice, TakeOtherDevice}
	for _, why := range append(append([]string{}, reclaimed...), plain...) {
		r := TakeRefusalOf(why, "p", "t1")
		reason, g := TakeRefusal(why, "p", "t1")
		if reason != r.Reason || g != r.Guidance() || r.Reason == "" || g == "" {
			t.Errorf("%s: TakeRefusal(%q, %q) 와 TakeRefusalOf %+v 가 다르다", why, reason, g, r)
		}
		wantReclaim := slices.Contains(reclaimed, why)
		if (r.Reclaim == ReclaimLine("p", "t1")) != wantReclaim || (!wantReclaim && r.Reclaim != "") {
			t.Errorf("%s: Reclaim %q", why, r.Reclaim)
		}
		if strings.Contains(r.Lead, ReclaimCommand("p", "t1")) {
			t.Errorf("%s: 회수 앞 처방에 회수 명령이 샜다: %q", why, r.Lead)
		}
		switch {
		case r.Lead != "" && r.Reclaim != "":
			if g != r.Lead+". 아니면 "+r.Reclaim {
				t.Errorf("%s: 잇기 %q", why, g)
			}
		case r.Lead != "":
			if g != r.Lead {
				t.Errorf("%s: Lead 만 %q", why, g)
			}
		default:
			if g != r.Reclaim {
				t.Errorf("%s: Reclaim 만 %q", why, g)
			}
		}
	}
	if l := TakeRefusalOf(TakeHolderSignaled, "p", "t1").Lead; !strings.Contains(l, "/mcp 로 다시 연결") || !strings.Contains(l, "그 셸을 닫은 뒤") {
		t.Errorf("holder_signaled 의 회수 앞 처방이 원래 길을 잃었다: %q", l)
	}
}

// 배너가 말하지 않는 거절은 「이 창의 앞 대화 것이 아님」 셋뿐이다 - 다른 거절(다른 창에 아직 열림 · 떠난 뒤 신호 · 쥔 대화의 창 기록 없음 …)은
// 이 창의 앞 대화가 맞으니 사유와 처방으로 싣는다. 넘겨받기가 서는 것(빈 사유)도 싣는다.
func TestTakeNotPredecessor(t *testing.T) {
	for _, why := range []string{TakeOtherDevice, TakeOtherWindow, TakeHolderRelaunched} {
		if !TakeNotPredecessor(why) {
			t.Errorf("%s 를 배너가 말한다", why)
		}
	}
	for _, why := range []string{"", TakeHolderOpenElsewhere, TakeHolderSignaled, TakeHolderCurrent, TakeHolderUnseen, TakeNoWindow, TakeStaleVisit} {
		if TakeNotPredecessor(why) {
			t.Errorf("%q 를 배너가 숨긴다", why)
		}
	}
}
