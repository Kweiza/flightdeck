package judge

import "testing"

// 넘겨받기 자격(TakeVerdict)의 표 시험이다. 기준 사실(ok)에서 줄 하나씩만 어긋나게 해 그 줄의 사유가 나오는지 잰다 - 한 겹씩 빠진 변이가
// 각자 빨강이 되게.
func TestTakeVerdict(t *testing.T) {
	const w, other = "w00000000000000aa", "w00000000000000bb"
	base := func() TakeFacts {
		return TakeFacts{
			Window: WindowProven, WindowID: w, RequesterCC: "cc-r",
			Current:         &Visit{Seq: 10, Window: w, CC: "cc-r"},
			RequesterLatest: &Visit{Seq: 10, Window: w, CC: "cc-r"},
			HolderOwned:     true, HolderCC: "cc-h",
			HolderLatest: &Visit{Seq: 5, Window: w, CC: "cc-h", LeftSeq: 10},
		}
	}
	for _, c := range []struct {
		name string
		edit func(*TakeFacts)
		want string
	}{
		{"같은 창의 앞 방문 · 조용함", func(*TakeFacts) {}, ""},
		{"떠나기 전 신호는 괜찮다", func(f *TakeFacts) { f.HolderLatest.LastSignalSeq = 9 }, ""}, // CHECK 가 막는 값이지만 판정은 R 진입과만 비교한다
		{"A5 창 행 없음", func(f *TakeFacts) { f.Window = WindowUnknown }, TakeNoWindow},
		{"A5 폐기된 창", func(f *TakeFacts) { f.Window = WindowRevoked }, TakeWindowUnproven},
		{"A5 증표 틀림", func(f *TakeFacts) { f.Window = WindowMismatch }, TakeWindowUnproven},
		{"A6 창의 열린 방문 없음", func(f *TakeFacts) { f.Current = nil }, TakeNotCurrent},
		{"A6 열린 방문이 다른 대화", func(f *TakeFacts) { f.Current.CC = "cc-x" }, TakeNotCurrent},
		{"A6 요청 대화 모름", func(f *TakeFacts) { f.RequesterCC = "" }, TakeNotCurrent},
		{"A6 요청 대화가 다른 곳에서 더 늦게 열림", func(f *TakeFacts) { f.RequesterLatest = &Visit{Seq: 12, CC: "cc-r"} }, TakeNotCurrent},
		{"A6 요청 대화의 방문 없음", func(f *TakeFacts) { f.RequesterLatest = nil }, TakeNotCurrent},
		{"C1 남의 계정 · 기기 카드", func(f *TakeFacts) { f.HolderOwned = false }, TakeOtherDevice},
		{"C2 쥔 대화 모름", func(f *TakeFacts) { f.HolderCC = "" }, TakeHolderUnseen},
		{"C3 쥔 대화의 방문 없음", func(f *TakeFacts) { f.HolderLatest = nil }, TakeHolderUnseen},
		{"C4 다른 창", func(f *TakeFacts) { f.HolderLatest.Window = other }, TakeOtherWindow},
		{"C4 증명 안 된 띄움으로 다시 열림", func(f *TakeFacts) { f.HolderLatest = &Visit{Seq: 11, CC: "cc-h"} }, TakeHolderRelaunched},
		{"C5 쥔 방문이 열림", func(f *TakeFacts) { f.HolderLatest.LeftSeq = 0 }, TakeHolderCurrent},
		{"C5 R 진입 뒤에 닫힘", func(f *TakeFacts) { f.HolderLatest.LeftSeq = 11 }, TakeHolderCurrent},
		{"C7 R 진입 뒤 신호", func(f *TakeFacts) { f.HolderLatest.LastSignalSeq = 11 }, TakeHolderSignaled},
		{"C7 R 진입과 같은 순번의 신호", func(f *TakeFacts) { f.HolderLatest.LastSignalSeq = 10 }, TakeHolderSignaled},
		{"요청 쪽이 쥔 쪽보다 먼저", func(f *TakeFacts) { f.Window = WindowUnknown; f.HolderOwned = false }, TakeNoWindow},
	} {
		f := base()
		c.edit(&f)
		ok, why := TakeVerdict(f)
		if ok != (c.want == "") || why != c.want {
			t.Errorf("%s: TakeVerdict = %v %q(기대 %q)", c.name, ok, why, c.want)
		}
		if got := TakeRequester(f); c.want != "" && (got == "") != (why != TakeNoWindow && why != TakeWindowUnproven && why != TakeNotCurrent) {
			t.Errorf("%s: TakeRequester = %q 가 TakeVerdict 의 요청 쪽 줄(%q)과 어긋난다", c.name, got, why)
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
