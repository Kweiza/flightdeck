package judge

import (
	"testing"

	"github.com/kweiza/flightdeck/internal/model"
)

func bp(v bool) *bool       { return &v }
func strp(v string) *string { return &v }

// 조정 세션 판정 하나: 출처마다 같은 칸이 다른 증거다. 겹마다 한 줄씩 - 한 겹을 빼면 그 줄이 빨갛다.
func TestCoordinatorWhyTable(t *testing.T) {
	claude, codex := model.HarnessClaude, "codex"
	cases := []struct {
		name string
		in   CoordinatorInput
		why  string
		comp string
	}{
		// 로컬 관측: 선언 claude · 사람 · 소켓이 모두 있어야 한다. 미상은 거절이다.
		{"local ok", CoordinatorInput{CoordLocal, claude, bp(true), true}, "", ""},
		{"local harness unknown", CoordinatorInput{CoordLocal, "", bp(true), true}, CoordNotClaude, ""},
		{"local codex", CoordinatorInput{CoordLocal, codex, bp(true), true}, CoordNotClaude, ""},
		{"local unattended", CoordinatorInput{CoordLocal, claude, bp(false), true}, CoordUnattended, ""},
		{"local attended nil", CoordinatorInput{CoordLocal, claude, nil, true}, CoordUnattended, ""},
		{"local no socket", CoordinatorInput{CoordLocal, claude, bp(true), false}, CoordNoSocket, ""},
		// 첫 등록 요청: 미상은 호환 예외(이름이 붙는다), 알려진 비-Claude · false 는 예외로 살리지 않는다.
		{"first ok", CoordinatorInput{CoordFirstPut, claude, bp(true), true}, "", ""},
		{"first harness unknown", CoordinatorInput{CoordFirstPut, "", bp(true), true}, "", CoordCompatFirstPut},
		{"first attended unknown", CoordinatorInput{CoordFirstPut, claude, nil, true}, "", CoordCompatFirstPut},
		{"first codex", CoordinatorInput{CoordFirstPut, codex, nil, true}, CoordNotClaude, ""},
		{"first unattended", CoordinatorInput{CoordFirstPut, "", bp(false), true}, CoordUnattended, ""},
		{"first no socket", CoordinatorInput{CoordFirstPut, claude, bp(true), false}, CoordNoSocket, ""},
		// 기존 등록 행: 같은 규칙, 예외 이름만 다르다.
		{"row ok", CoordinatorInput{CoordRegistered, claude, bp(true), true}, "", ""},
		{"row legacy", CoordinatorInput{CoordRegistered, "", nil, true}, "", CoordCompatRegistered},
		{"row codex", CoordinatorInput{CoordRegistered, codex, bp(true), true}, CoordNotClaude, ""},
		{"row unattended", CoordinatorInput{CoordRegistered, claude, bp(false), true}, CoordUnattended, ""},
		{"row no socket", CoordinatorInput{CoordRegistered, claude, bp(true), false}, CoordNoSocket, ""},
		// 출처가 없으면 닫힌 쪽이다.
		{"no source", CoordinatorInput{0, claude, bp(true), true}, CoordBadSource, ""},
		{"bad source", CoordinatorInput{9, claude, bp(true), true}, CoordBadSource, ""},
	}
	for _, c := range cases {
		got := CoordinatorWhy(c.in)
		if got.Why != c.why || got.Compat != c.comp || got.OK() != (c.why == "") {
			t.Errorf("%s: CoordinatorWhy(%+v) = %+v, 기대 why=%q compat=%q", c.name, c.in, got, c.why, c.comp)
		}
	}
}

// 띄운 자리의 갈래: 살아 있는 정의 하나 안(같은 자리 포함)만 그 이름, 나머지는 프로젝트 몫, nil · 꼴 밖은 모름.
func TestLaunchBranchTable(t *testing.T) {
	defs := []model.Subproject{
		{Name: "board", Paths: []string{"board"}},
		{Name: "srv", Paths: []string{"server/internal"}},
		{Name: "proj", Paths: []string{"x"}}, // 프로젝트 키와 같은 이름 - 가려진다(name_taken)
	}
	s := SubprojectScopeOf("proj", Roster{}, defs)
	root := SubprojectScopeOf("root", Roster{Root: "root", Members: map[string]string{"m": "mem"}}, nil)
	cases := []struct {
		name  string
		rel   *string
		scope SubprojectScope
		want  string
		known bool
	}{
		{"nil", nil, s, "", false},
		{"bad shape", strp("board/"), s, "", false},
		{"dotdot", strp("../board"), s, "", false},
		{"root", strp(""), s, "", true},
		{"same spot", strp("board"), s, "board", true},
		{"inside", strp("board/src/deep"), s, "board", true},
		{"wider", strp("server"), s, "", true},
		{"inside deeper def", strp("server/internal/x"), s, "srv", true},
		{"outside", strp("docs"), s, "", true},
		{"shadowed def", strp("x/y"), s, "", true},
		{"space not trimmed", strp(" board"), s, "", true},
		{"case sensitive", strp("Board"), s, "", true},
		{"member seat", strp("mem/a"), root, "", true},
		{"no defs", strp("board"), SubprojectScopeOf("p", Roster{}, nil), "", true},
	}
	for _, c := range cases {
		got, known := LaunchBranch(c.rel, c.scope)
		if got != c.want || known != c.known {
			t.Errorf("%s: LaunchBranch = (%q, %v), 기대 (%q, %v)", c.name, got, known, c.want, c.known)
		}
	}
}

// 손으로 고친 원장에서 두 정의가 한 자리를 품으면 하나로 고르지 않는다(프로젝트 몫).
func TestLaunchBranchTwoDefsAtOnePlace(t *testing.T) {
	s := SubprojectScopeOf("p", Roster{}, []model.Subproject{
		{Name: "a", Paths: []string{"web"}},
		{Name: "b", Paths: []string{"web/app"}},
	})
	if got, known := LaunchBranch(strp("web/app/x"), s); got != "" || !known {
		t.Fatalf("두 정의 안 = (%q, %v), 프로젝트 몫이어야 한다", got, known)
	}
	if got, known := LaunchBranch(strp("web"), s); got != "" || !known {
		t.Fatalf("a 안이지만 b 보다 넓은 자리 = (%q, %v), 프로젝트 몫이어야 한다", got, known)
	}
	if got, _ := LaunchBranch(strp("web/other"), s); got != "a" {
		t.Fatalf("한 정의 안 = %q, a 여야 한다", got)
	}
}
