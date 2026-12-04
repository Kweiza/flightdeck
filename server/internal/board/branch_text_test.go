package board

import (
	"testing"

	"github.com/kweiza/flightdeck/internal/judge"
)

func subRef(name string) *judge.BranchRef {
	return &judge.BranchRef{Kind: judge.BranchSubproject, Name: name}
}

func refs(kinds ...string) []judge.BranchRef {
	out := []judge.BranchRef{}
	for i := 0; i+1 < len(kinds); i += 2 {
		out = append(out, judge.BranchRef{Kind: kinds[i], Name: kinds[i+1]})
	}
	return out
}

// 갈래 판정마다 한 글이다. 갈래가 없는 프로젝트(none)는 빈 글이고, 모르는 까닭은 몫이라 단정하지 않고 원문을 싣는다.
func TestBranchTextTable(t *testing.T) {
	cases := []struct {
		name string
		a    judge.SubprojectAttach
		want string
	}{
		{"자동 안", judge.SubprojectAttach{Branch: subRef("board"), Why: judge.AttachInside}, "서브 프로젝트 board"},
		{"고정", judge.SubprojectAttach{Branch: subRef("hooks"), Pinned: true, Why: judge.AttachPinned}, "서브 프로젝트 hooks (사람이 고정)"},
		{"멤버", judge.SubprojectAttach{Branch: &judge.BranchRef{Kind: judge.BranchMember, Name: "m1"}, Why: judge.AttachInside}, "멤버 m1"},
		{"갈래 없음", judge.SubprojectAttach{Why: judge.AttachNone}, ""},
		{"경로 0", judge.SubprojectAttach{Why: judge.AttachNoPaths}, "프로젝트 몫 - 경로 0"},
		{"걸침", judge.SubprojectAttach{Why: judge.AttachSpan, Span: refs(judge.BranchSubproject, "board", judge.BranchMember, "m1")},
			"프로젝트 몫 - 걸침: board · m1"},
		{"걸침 상한", judge.SubprojectAttach{Why: judge.AttachSpan, Span: refs(judge.BranchSubproject, "a", judge.BranchSubproject, "b"), SpanMore: 3},
			"프로젝트 몫 - 걸침: a · b 외 3"},
		{"넓음", judge.SubprojectAttach{Why: judge.AttachWider, Span: refs(judge.BranchSubproject, "board")}, "프로젝트 몫 - 범위보다 넓다: board"},
		{"범위 밖", judge.SubprojectAttach{Why: judge.AttachOutside}, "프로젝트 몫 - 범위 밖 경로가 있다"},
		{"범위 밖 · 닿은 갈래", judge.SubprojectAttach{Why: judge.AttachOutside, Span: refs(judge.BranchSubproject, "board")},
			"프로젝트 몫 - 범위 밖 경로가 있다(닿은 갈래: board)"},
		{"모르는 까닭", judge.SubprojectAttach{Why: "future"}, "프로젝트 몫(future)"},
	}
	for _, c := range cases {
		if got := BranchText(c.a); got != c.want {
			t.Errorf("%s: %q, 원하는 것 %q", c.name, got, c.want)
		}
	}
}

func TestPinLostText(t *testing.T) {
	if got := PinLostText(judge.SubprojectAttach{Why: judge.AttachInside}); got != "" {
		t.Errorf("잃은 고정이 없는데 %q", got)
	}
	gone := judge.SubprojectAttach{Why: judge.AttachNone, PinLost: &judge.PinLost{Name: "old", Why: judge.PinGone}}
	if got := PinLostText(gone); got != "고정한 서브 프로젝트 old 가 정의에 없다(지웠다) - 자동으로 읽는다" {
		t.Errorf("지운 고정: %q", got)
	}
	shadow := judge.SubprojectAttach{Why: judge.AttachNone, PinLost: &judge.PinLost{Name: "m", Why: judge.PinShadowed}}
	if got := PinLostText(shadow); got != "고정한 서브 프로젝트 m 가 정의에 없다(명부와 겹쳐 가려졌다) - 자동으로 읽는다" {
		t.Errorf("가려진 고정: %q", got)
	}
}
