package judge

import (
	"slices"
	"strings"
	"testing"
	"time"
)

func TestMainDirtyPrescription(t *testing.T) {
	in := PrescribeInput{Now: pt0, SessionID: "me", MainDirty: []string{"a", "b", "c", "d"}}
	ps := Prescribe(in)
	if got := keys(ps); !slices.Equal(got, []string{PrescribeMainDirty}) {
		t.Fatalf("main-dirty 하나여야 한다: %v", got)
	}
	if !strings.Contains(ps[0].Text, "4개") || !strings.Contains(ps[0].Text, "외 1개") {
		t.Fatalf("전체 수와 남은 수를 말해야 한다: %q", ps[0].Text)
	}
	in.Emitted = map[string]time.Time{PrescribeMainDirty: pt0}
	if got := keys(Prescribe(in)); len(got) != 0 {
		t.Fatalf("낸 뒤에는 눌려야 한다: %v", got)
	}
	if got := keys(Prescribe(PrescribeInput{Now: pt0, SessionID: "me"})); len(got) != 0 {
		t.Fatalf("사실이 없으면 안 뜬다: %v", got)
	}
}

func TestStrayBranchPrescription(t *testing.T) {
	in := PrescribeInput{Now: pt0, SessionID: "me",
		AheadBranches:  []string{"zeta", "fd-held", "alpha", "alpha", " "},
		LiveClaimItems: []string{"fd-held"},
		Emitted:        map[string]time.Time{PrescribeStrayBranch + ":zeta": pt0},
	}
	ps := Prescribe(in)
	if len(ps) != 1 {
		t.Fatalf("칸 하나로 묶여야 한다: %v", keys(ps))
	}
	if got := ps[0].Keys(); !slices.Equal(got, []string{"stray-branch:alpha"}) {
		t.Fatalf("선점 · 이미 낸 · 겹친 · 빈 브랜치를 빼야 한다: %v", got)
	}
	in.Emitted = nil
	in.AheadBranches = []string{"c", "b", "a", "d"}
	ps = Prescribe(in)
	if got := ps[0].Keys(); !slices.Equal(got, []string{"stray-branch:a", "stray-branch:b", "stray-branch:c", "stray-branch:d"}) {
		t.Fatalf("정렬된 키 전부(Also)여야 한다: %v", got)
	}
	if !strings.Contains(ps[0].Text, "외 1개") {
		t.Fatalf("셋 넘으면 접는다: %q", ps[0].Text)
	}
}

// 트리 축 둘은 맨 뒤다 - 접히면 이 둘부터 접힌다.
func TestTreeAxesComeLast(t *testing.T) {
	in := PrescribeInput{Now: pt0, SessionID: "me",
		TurnPaths: []string{"cmd/fd/hook.go"}, LastJudgment: pt0, NewPaths: SilentNewPaths,
		MainDirty: []string{"x"}, AheadBranches: []string{"b"},
	}
	want := []string{"unclaimed", "silent", "main-dirty", "stray-branch:b"}
	if got := keys(Prescribe(in)); !slices.Equal(got, want) {
		t.Fatalf("축 순서: got %v want %v", got, want)
	}
}

func TestTreeAxesOf(t *testing.T) {
	str := func(s string) *string { return &s }
	n := func(v int64) *int64 { return &v }
	ws := []ObsWorktree{
		{Path: "/r", IsMain: true, Branch: str("main"), Ahead: n(0), Uncommitted: str(`{"paths":["a.go","b.go"]}`)},
		{Path: "/r/.wt/x", Branch: str("x"), Ahead: n(2), Uncommitted: str(`{"paths":["ignored-not-main.go"]}`)},
		{Path: "/r/.wt/y", Branch: str("a-first"), Ahead: n(1)},
		{Path: "/r/.wt/z", Branch: str("x"), Ahead: n(3)}, // 겹친 브랜치
		{Path: "/r/.wt/d", Branch: str("det"), Ahead: n(1), Detached: true},
		{Path: "/r/.wt/u", Branch: str("unknown")}, // ahead 를 못 읽음
	}
	dirty, ahead := TreeAxesOf(ws)
	if !slices.Equal(dirty, []string{"a.go", "b.go"}) {
		t.Fatalf("주 워크트리의 미커밋만: %v", dirty)
	}
	if !slices.Equal(ahead, []string{"a-first", "x"}) {
		t.Fatalf("앞선 브랜치(정렬 · 겹침 · 분리 · 모름 제외): %v", ahead)
	}
	if d, _ := TreeAxesOf([]ObsWorktree{{IsMain: true, Uncommitted: str("{")}}); d != nil {
		t.Fatalf("못 푼 축은 없음이다: %v", d)
	}
}
