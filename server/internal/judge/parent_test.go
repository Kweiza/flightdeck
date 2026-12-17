package judge

import (
	"net/http"
	"slices"
	"strings"
	"testing"

	"github.com/kweiza/flightdeck/internal/model"
)

func ref(p, i string) *model.ItemRef { return &model.ItemRef{Project: p, Item: i} }

// baseFacts 는 받아지는 붙이기 하나다: 자식 p/c(부모 없음 · 정규 표기) → 같은 프로젝트의 뿌리 p/r. 사례마다 한 칸만 바꾼다.
func baseFacts() ParentFacts {
	return ParentFacts{
		Child: model.ItemRef{Project: "p", Item: "c"}, ChildFound: true, Canonical: true,
		Want: ref("p", "r"), WantFound: true,
		Roster: Roster{Root: "p", Members: map[string]string{"m": "m"}},
	}
}

// 부모 판정 표(DESIGN 「부모 판정 표」)를 돈다: 사례마다 코드와 상태가 하나다. 규칙을 한 겹 빼면 그 줄이 빨갛다 - 사례는 기본 사실에서
// 한 칸만 바꾼다(앞 규칙이 먼저 걸리지 않게).
func TestPlanParentTable(t *testing.T) {
	cases := []struct {
		name   string
		edit   func(*ParentFacts)
		code   string
		status int
		target *model.ItemRef
		from   *model.ItemRef
		same   bool
	}{
		{"자식 없음", func(f *ParentFacts) { f.ChildFound = false }, CodeItemMissing, 404, nil, nil, false},
		{"자식 없음은 떼기보다 먼저", func(f *ParentFacts) { f.ChildFound, f.Want = false, nil }, CodeItemMissing, 404, nil, nil, false},
		{"떼기 - 부모 없음", func(f *ParentFacts) { f.Want = nil }, "", 0, nil, nil, true},
		{"떼기 - 반쪽 행은 비운다", func(f *ParentFacts) { f.Want, f.Canonical = nil, false }, "", 0, nil, nil, false},
		{"떼기 - 부모 있음(낡은 부모 · 자식 있음 · 선행 무관)", func(f *ParentFacts) {
			f.Want, f.Current, f.ChildKids = nil, ref("gone", "x"), 3
			f.ChildAfter = []model.After{{Item: "x", Project: "gone"}}
		}, "", 0, nil, nil, false},
		{"부모 없음", func(f *ParentFacts) { f.WantFound = false }, CodeParentMissing, 404, nil, nil, false},
		{"부모가 워크스페이스 밖", func(f *ParentFacts) { f.Want = ref("far", "r") }, CodeParentOutside, 400, nil, nil, false},
		{"명부 멤버 부모", func(f *ParentFacts) { f.Want = ref("m", "r") }, "", 0, ref("m", "r"), nil, false},
		{"펴기", func(f *ParentFacts) { f.WantParent, f.RootFound = ref("m", "root"), true }, "", 0, ref("m", "root"), ref("p", "r"), false},
		{"펴기 뒤 뿌리 없음", func(f *ParentFacts) { f.WantParent = ref("m", "root") }, CodeParentMissing, 404, nil, nil, false},
		{"펴기 뒤 뿌리가 밖", func(f *ParentFacts) { f.WantParent, f.RootFound = ref("far", "root"), true }, CodeParentOutside, 400, nil, nil, false},
		{"펴기 뒤 뿌리에게 부모", func(f *ParentFacts) {
			f.WantParent, f.RootFound, f.RootParent = ref("m", "root"), true, ref("p", "up")
		}, CodeParentNotRoot, 409, nil, nil, false},
		{"자기 자신", func(f *ParentFacts) { f.Want = ref("p", "c") }, CodeParentSelf, 409, nil, nil, false},
		{"순환(A→B 뒤 B→A)", func(f *ParentFacts) {
			f.WantParent, f.RootFound = ref("p", "c"), true
		}, CodeParentSelf, 409, nil, nil, false},
		{"자식에게 자식(닫힌 것 포함)", func(f *ParentFacts) { f.ChildKids = 1 }, CodeChildHasChildren, 409, nil, nil, false},
		{"자식이 부모를 선행으로", func(f *ParentFacts) { f.ChildAfter = []model.After{{Item: "r"}} }, CodeChildAfterParent, 409, nil, nil, false},
		{"자식이 부모를 명시 프로젝트로 선행", func(f *ParentFacts) { f.ChildAfter = []model.After{{Item: "r", Project: "p"}} }, CodeChildAfterParent, 409, nil, nil, false},
		{"다른 프로젝트 같은 id 선행은 받음", func(f *ParentFacts) { f.ChildAfter = []model.After{{Item: "r", Project: "m"}} }, "", 0, ref("p", "r"), nil, false},
		{"형제(펴기 전 P) 선행은 받음", func(f *ParentFacts) {
			f.WantParent, f.RootFound = ref("p", "root"), true
			f.ChildAfter = []model.After{{Item: "r"}}
		}, "", 0, ref("p", "root"), ref("p", "r"), false},
		{"펴진 뿌리를 선행으로", func(f *ParentFacts) {
			f.WantParent, f.RootFound = ref("p", "root"), true
			f.ChildAfter = []model.After{{Item: "root"}}
		}, CodeChildAfterParent, 409, nil, nil, false},
		{"같은 부모 다시", func(f *ParentFacts) { f.Current = ref("p", "r") }, "", 0, ref("p", "r"), nil, true},
		{"같은 좌표지만 비정규 표기는 다시 쓴다", func(f *ParentFacts) { f.Current, f.Canonical = ref("p", "r"), false }, "", 0, ref("p", "r"), nil, false},
		{"다른 부모로 바꿈", func(f *ParentFacts) { f.Current = ref("p", "old") }, "", 0, ref("p", "r"), nil, false},
	}
	seen := map[string]bool{}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			f := baseFacts()
			c.edit(&f)
			plan, r := PlanParent(f)
			if c.code != "" {
				if r == nil || r.Code != c.code || r.Status() != c.status {
					t.Fatalf("거절 %v(상태 %v) 기대 %s %d", r, statusOf(r), c.code, c.status)
				}
				seen[c.code] = true
				return
			}
			if r != nil {
				t.Fatalf("받아야 하는데 거절: %v", r)
			}
			if !model.SameRef(plan.Target, c.target) || !model.SameRef(plan.FlattenedFrom, c.from) || plan.Unchanged != c.same {
				t.Fatalf("계획 %+v / 대상 %v 펴기 %v unchanged %v 기대", plan, c.target, c.from, c.same)
			}
		})
	}
	// 표의 PlanParent 코드는 사례가 전부 돈다(코드 목록에서 뽑아 맞댄다 - 손 목록이 뒤처지지 않게).
	for _, code := range []string{CodeItemMissing, CodeParentMissing, CodeParentOutside, CodeParentNotRoot, CodeParentSelf,
		CodeChildHasChildren, CodeChildAfterParent} {
		if !seen[code] {
			t.Errorf("표의 코드 %s 를 도는 사례가 없다", code)
		}
	}
}

func statusOf(r *ParentRefusal) int {
	if r == nil {
		return 0
	}
	return r.Status()
}

// 코드 표는 코드마다 상태가 정해져 있고(500 으로 떨어지는 코드 없음), 404 · 400 · 409 만 쓴다.
func TestParentCodesHaveStatus(t *testing.T) {
	codes := ParentCodes()
	if len(codes) != 12 {
		t.Fatalf("코드 수 %d: %v", len(codes), codes)
	}
	for _, c := range codes {
		if s := ParentStatus(c); !slices.Contains([]int{http.StatusNotFound, http.StatusBadRequest, http.StatusConflict}, s) {
			t.Errorf("%s 의 상태 %d", c, s)
		}
	}
	if ParentStatus("nope") != http.StatusInternalServerError {
		t.Fatal("모르는 코드가 500 이 아니다")
	}
}

// 옮길 카드 자신의 선행은 이동 뒤에도 같은 좌표를 가리키고, 저장 꼴은 대상 프로젝트 기준 정규 표기다.
func TestOwnAfterOnMove(t *testing.T) {
	moved := model.ItemRef{Project: "a", Item: "x"}
	for _, c := range []struct {
		name    string
		in, out model.After
	}{
		{"같은 프로젝트 남은 옛 프로젝트를 명시", model.After{Item: "n"}, model.After{Item: "n", Project: "a"}},
		{"자기 참조는 따라간다", model.After{Item: "x"}, model.After{Item: "x"}},
		{"대상 프로젝트 명시는 정규 표기로 빈다", model.After{Item: "n", Project: "b"}, model.After{Item: "n"}},
		{"다른 프로젝트 명시는 그대로", model.After{Item: "n", Project: "c"}, model.After{Item: "n", Project: "c"}},
		{"sha 선행은 그대로", model.After{SHA: "abc"}, model.After{SHA: "abc"}},
		{"job 선행은 그대로", model.After{Job: "j"}, model.After{Job: "j"}},
	} {
		if got := OwnAfterOnMove(c.in, moved, "b"); got != c.out {
			t.Errorf("%s: %+v → %+v (%+v 기대)", c.name, c.in, got, c.out)
		}
	}
}

func moveBase() MoveFacts {
	return MoveFacts{Item: model.ItemRef{Project: "a", Item: "x"}, To: "b",
		Rosters: map[string]Roster{"b": {Root: "b", Members: map[string]string{"a": "a", "c": "c"}},
			"a": {Root: "b", Members: map[string]string{"a": "a", "c": "c"}},
			"c": {Root: "b", Members: map[string]string{"a": "a", "c": "c"}},
			"z": {}}}
}

func kid(p, i string, adopted bool, after ...model.After) MoveChild {
	return MoveChild{Ref: model.ItemRef{Project: p, Item: i}, Adopted: adopted, After: after}
}

// 이동의 부모 판정 표: 양방향 범위 · 자기 참조 · 깊이 · 이동 뒤 선행(따라옴 · 붙음 모두 같은 판정).
func TestPlanMoveParentsTable(t *testing.T) {
	cases := []struct {
		name string
		edit func(*MoveFacts)
		code string
	}{
		{"부모 · 자식 없음", func(*MoveFacts) {}, ""},
		{"부모가 대상 워크스페이스 안", func(f *MoveFacts) { f.Parent = ref("a", "r") }, ""},
		{"부모가 대상 워크스페이스 밖", func(f *MoveFacts) { f.Parent = ref("z", "r") }, CodeMoveParentScope},
		{"부모가 옮긴 자리 자신", func(f *MoveFacts) { f.Parent = ref("b", "x") }, CodeMoveDepth},
		{"자식이 닿음(셋째 프로젝트)", func(f *MoveFacts) { f.Children = []MoveChild{kid("c", "k", false)} }, ""},
		{"자식 쪽에서 대상이 밖", func(f *MoveFacts) { f.Children = []MoveChild{kid("z", "k", false)} }, CodeMoveChildScope},
		{"붙을 낡은 참조 쪽에서 대상이 밖", func(f *MoveFacts) { f.Children = []MoveChild{kid("z", "k", true)} }, CodeMoveChildScope},
		{"부모 있는 채 낡은 참조가 붙음", func(f *MoveFacts) {
			f.Parent, f.Children = ref("a", "r"), []MoveChild{kid("b", "o", true)}
		}, CodeMoveDepth},
		{"붙을 낡은 참조에게 자식", func(f *MoveFacts) {
			c := kid("b", "o", true)
			c.Kids = 1
			f.Children = []MoveChild{c}
		}, CodeMoveDepth},
		{"부모 없는 카드에 낡은 참조가 붙음", func(f *MoveFacts) { f.Children = []MoveChild{kid("b", "o", true)} }, ""},
		// 꼴 ①: a/x 의 부모 b/r, 선행 b/r(대상 프로젝트 명시). 옮기면 같은 프로젝트 선행이 되어 그대로 부모를 가리킨다.
		{"옮길 카드의 선행이 이동 뒤 부모", func(f *MoveFacts) {
			f.Parent, f.ItemAfter = ref("b", "r"), []model.After{{Item: "r", Project: "b"}}
		}, CodeChildAfterParent},
		// 같은 프로젝트 선행 r(= a/r)은 옮겨도 a/r 을 가리킨다 - 부모 b/r 와 다른 좌표다.
		{"옮길 카드의 같은 프로젝트 선행은 옛 좌표 그대로", func(f *MoveFacts) {
			f.Parent, f.ItemAfter = ref("b", "r"), []model.After{{Item: "r"}}
		}, ""},
		{"옮길 카드의 선행이 옛 프로젝트 명시(남)", func(f *MoveFacts) {
			f.Parent, f.ItemAfter = ref("b", "r"), []model.After{{Item: "r", Project: "a"}}
		}, ""},
		// 꼴 ②: b/c 의 부모 a/x, 선행 x(같은 프로젝트 - 아직 없는 b/x). 옮기면 부모 b/x 를 기다린다.
		{"따라올 자식의 선행이 새 좌표", func(f *MoveFacts) {
			f.Children = []MoveChild{kid("b", "c", false, model.After{Item: "x"})}
		}, CodeChildAfterParent},
		{"옛 프로젝트 자식의 같은 프로젝트 선행은 새 프로젝트로 다시 쓰인다", func(f *MoveFacts) {
			f.Children = []MoveChild{kid("a", "c", false, model.After{Item: "x"})}
		}, CodeChildAfterParent},
		{"붙을 참조의 선행이 새 좌표", func(f *MoveFacts) {
			f.Children = []MoveChild{kid("c", "o", true, model.After{Item: "x", Project: "b"})}
		}, CodeChildAfterParent},
		{"자식의 선행이 다른 프로젝트 같은 id", func(f *MoveFacts) {
			f.Children = []MoveChild{kid("c", "k", false, model.After{Item: "x"})}
		}, ""},
	}
	seen := map[string]bool{}
	for _, c := range cases {
		seen[c.code] = true
		t.Run(c.name, func(t *testing.T) {
			f := moveBase()
			c.edit(&f)
			plan, r := PlanMoveParents(f)
			if c.code == "" {
				if r != nil || !model.SameRef(plan.Parent, f.Parent) || len(plan.Children) != len(f.Children) {
					t.Fatalf("받아야 한다: %v %+v", r, plan)
				}
				for i, rw := range plan.Children {
					want := f.Item
					if f.Children[i].Adopted {
						want = model.ItemRef{Project: f.To, Item: f.Item.Item}
					}
					if rw.Child != f.Children[i].Ref || rw.Before != want || rw.Adopted != f.Children[i].Adopted {
						t.Fatalf("다시 쓰기 %d: %+v (before %v 기대)", i, rw, want)
					}
				}
				return
			}
			if r == nil || r.Code != c.code {
				t.Fatalf("거절 %v, 기대 %s", r, c.code)
			}
		})
	}
	for _, code := range []string{CodeMoveParentScope, CodeMoveChildScope, CodeMoveDepth, CodeChildAfterParent} {
		if !seen[code] {
			t.Errorf("이동 표에 코드 %s 를 도는 사례가 없다", code)
		}
	}
}

// 프로젝트 지우기 전 · 뒤의 명부로 잰 부모 관계: 지우기 전에는 안이던 관계가 밖이 되면 project_remove_parent_scope(409)이고 문구는 앞
// 셋과 나머지 수를 싣는다. 지우기 전부터 밖이던 관계는 막지 않는다. 같은 프로젝트 · 명부 안 관계는 받는다. 자식 프로젝트의 명부를
// 모르면(지운 뒤 단일 프로젝트) 다른 프로젝트 부모는 밖이다.
func TestPlanProjectRemovalParents(t *testing.T) {
	ws := Roster{Root: "r", Members: map[string]string{"m": "m", "n": "n"}}
	link := func(cp, ci, pp, pi string) ParentLink { return ParentLink{Child: *ref(cp, ci), Parent: *ref(pp, pi)} }
	before := map[string]Roster{"m": ws}
	if r := PlanProjectRemovalParents("w", []ParentLink{link("m", "c", "n", "p"), link("m", "d", "m", "r")},
		before, map[string]Roster{"m": ws}); r != nil {
		t.Fatalf("범위 안 관계가 거절됐다: %v", r)
	}
	if r := PlanProjectRemovalParents("w", nil, nil, nil); r != nil {
		t.Fatalf("관계 없음이 거절됐다: %v", r)
	}
	links := []ParentLink{link("m", "same", "m", "r"), link("m", "c1", "n", "p"), link("m", "c2", "n", "p"), link("m", "c3", "n", "p"),
		link("m", "c4", "n", "p"), link("m", "c5", "n", "p")}
	// 지우기 전부터 밖이던 관계(명부에서 n 이 먼저 빠졌다)는 이 지우기가 바꾸지 않는다 - 막지 않는다.
	if r := PlanProjectRemovalParents("w", links, map[string]Roster{"m": {Root: "r", Members: map[string]string{"m": "m"}}},
		map[string]Roster{"m": {}}); r != nil {
		t.Fatalf("지우기 전부터 밖이던 관계가 거절됐다: %v", r)
	}
	r := PlanProjectRemovalParents("w", links, before, map[string]Roster{"m": {}})
	if r == nil || r.Code != CodeProjectRemoveScope || r.Status() != http.StatusConflict {
		t.Fatalf("범위 밖 관계: %v", r)
	}
	for _, want := range []string{"5 건", "m/c1 → n/p", "m/c3 → n/p", "외 2 건"} {
		if !strings.Contains(r.Reason, want) {
			t.Errorf("문구 %q 에 %q 가 없다", r.Reason, want)
		}
	}
	if strings.Contains(r.Reason, "m/c4") || strings.Contains(r.Reason, "m/same") {
		t.Errorf("문구 %q 가 앞 셋 밖 · 범위 안 관계를 싣는다", r.Reason)
	}
}
