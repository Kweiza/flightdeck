package judge

import (
	"fmt"
	"net/http"
	"strings"

	"github.com/kweiza/flightdeck/internal/model"
)

// 서브태스크(부모 · 자식 카드)의 판정이다. 순수 함수만 둔다 - 쓰는 자리(store 의 Tx.SetParent · 이동 · 항목 지우기 · 선행 추가)가 같은
// 쓰기 트랜잭션에서 다시 읽은 사실을 넣고, 판정은 여기 하나다(입구마다 다시 짓지 않는다).
//
// ★ 구조 불변식: 부모는 늘 부모 없는 뿌리이고 자식은 늘 자식 없는 잎이다(한 단계). 그래서 순환은 조상 사슬을 따라가지 않고도 「펴진
// 최종 부모가 자식 자신인가」 하나로 잡힌다.

// 부모 판정의 거절 코드다. 코드 하나에 HTTP 상태 하나(ParentStatus)이고, DESIGN 「부모 판정 표」와 시험표(parent_test.go)가 이 목록을
// 돈다. PlanParent 는 위에서부터 첫 거절에서 멈춘다(순서는 PlanParent 주석).
const (
	CodeItemMissing      = "item_missing"             // 404 자식(부모를 바꿀 항목)이 원장에 없다
	CodeParentMissing    = "parent_missing"           // 404 요청 부모, 또는 펴진 뿌리가 원장에 없다
	CodeParentOutside    = "parent_outside_workspace" // 400 요청 부모 · 펴진 뿌리가 자식 쪽 워크스페이스 밖이다
	CodeParentNotRoot    = "parent_not_root"          // 409 펴진 뿌리에게 또 부모가 있다(원장이 이미 깊이 2 - 그 사슬에 붙이지 않는다)
	CodeParentSelf       = "parent_self"              // 409 요청 부모나 펴진 뿌리가 자식 자신이다(자기 자신 · 순환)
	CodeChildHasChildren = "child_has_children"       // 409 자식에게 자식이 있다(닫힌 자식 포함 - 한 단계)
	CodeChildAfterParent = "child_after_parent"       // 409 자식의 선행이 최종 부모의 전체 좌표를 가리킨다(상태 무관)
	CodeItemHasChildren  = "item_has_children"        // 409 자식이 있는 항목을 지우려 했다(닫힌 자식 포함)
	CodeMoveParentScope  = "move_parent_outside"      // 409 옮기면 이 카드의 부모가 대상 프로젝트 쪽 워크스페이스 밖이 된다
	CodeMoveChildScope   = "move_child_outside"       // 409 옮기면 자식이 가리킬 새 좌표가 그 자식 쪽 워크스페이스 밖이 된다
	CodeMoveDepth        = "move_depth"               // 409 옮기면 깊이 2 · 자기 참조가 된다(대상 쪽 낡은 참조가 이 카드에 붙는다)
	// 409 프로젝트를 지우면(명부를 주던 워크스페이스 루트) 남은 부모 관계가 자식 쪽 워크스페이스 밖이 된다
	CodeProjectRemoveScope = "project_remove_parent_scope"
)

var parentStatus = map[string]int{
	CodeItemMissing:        http.StatusNotFound,
	CodeParentMissing:      http.StatusNotFound,
	CodeParentOutside:      http.StatusBadRequest,
	CodeParentNotRoot:      http.StatusConflict,
	CodeParentSelf:         http.StatusConflict,
	CodeChildHasChildren:   http.StatusConflict,
	CodeChildAfterParent:   http.StatusConflict,
	CodeItemHasChildren:    http.StatusConflict,
	CodeMoveParentScope:    http.StatusConflict,
	CodeMoveChildScope:     http.StatusConflict,
	CodeMoveDepth:          http.StatusConflict,
	CodeProjectRemoveScope: http.StatusConflict,
}

// ParentCodes 는 거절 코드 전부다(정렬 없음 - 시험이 표와 맞댄다).
func ParentCodes() []string {
	out := make([]string, 0, len(parentStatus))
	for c := range parentStatus {
		out = append(out, c)
	}
	sortStrings(out)
	return out
}

// IsParentCode 는 code 가 부모 판정 표의 거절 코드인가다. 순수 함수다(멱등 저장 제외 · REST 거절을 판정 거절로 되옮기기가 이 하나를 쓴다).
func IsParentCode(code string) bool {
	_, ok := parentStatus[code]
	return ok
}

// ParentStatus 는 거절 코드의 HTTP 상태다. 모르는 코드는 500 이다(새 코드를 표에 안 넣으면 시험이 빨갛다).
func ParentStatus(code string) int {
	if s, ok := parentStatus[code]; ok {
		return s
	}
	return http.StatusInternalServerError
}

// ParentRefusal 은 부모 관계 판정의 거절이다 - **업무 거절**이다(원장이 지금 그 관계를 받지 않는다). 아무것도 쓰기 전에 난다.
// finish 의 후속처럼 한 묶음 안의 부수 쓰기는 이 타입만 그 후속의 부모만 건너뛰는 사유로 삼는다 - 주체 철회(auth.ErrActorGone) ·
// 세션 관문 · DB 오류는 이 타입이 아니다.
type ParentRefusal struct {
	Code     string
	Reason   string
	Guidance string
}

func (r *ParentRefusal) Error() string { return r.Code + ": " + r.Reason }

// Status 는 이 거절의 HTTP 상태다(ParentStatus).
func (r *ParentRefusal) Status() int { return ParentStatus(r.Code) }

func refuseParent(code, guidance, format string, args ...any) *ParentRefusal {
	return &ParentRefusal{Code: code, Reason: fmt.Sprintf(format, args...), Guidance: guidance}
}

// InWorkspace 는 프로젝트 self 쪽에서 target 프로젝트가 닿는가다: 같은 프로젝트이거나 self 쪽 명부(r - self 의 WorkspaceRoster)가
// 그 이름을 안다(루트 · 멤버 모두). 부모 범위 · 세션 범위 · 이동 범위가 이 하나를 쓴다.
func InWorkspace(self, target string, r Roster) bool {
	return target != "" && (target == self || r.Knows(target))
}

// AfterHitsParent 는 자식 프로젝트 childProject 의 선행 a 가 부모 좌표 p 를 가리키는가다 - 항목 축이고, 프로젝트는 원장 관례대로 비면
// 자식 프로젝트다(item_after.dep_project). **전체 좌표**로 맞댄다: 다른 프로젝트의 같은 id(형제가 아닌 남)는 걸리지 않는다.
func AfterHitsParent(childProject string, a model.After, p model.ItemRef) bool {
	if a.Item == "" || a.Item != p.Item {
		return false
	}
	dep := a.Project
	if dep == "" {
		dep = childProject
	}
	return dep == p.Project
}

// ParentFacts 는 부모 쓰기 한 번의 판정 재료다. 모두 같은 쓰기 트랜잭션에서 다시 읽은 값이다(store 의 Tx.parentFacts).
type ParentFacts struct {
	Child      model.ItemRef
	ChildFound bool
	Current    *model.ItemRef // 자식의 지금 부모(전체 좌표), 없으면 nil
	// Canonical 은 저장된 두 칸이 Current 의 정규 표기(짝 인코더 - 같은 프로젝트면 부모 프로젝트 NULL, 없으면 둘 다 NULL)와 같은가다.
	// 거짓이면(부모 id 가 NULL 인데 부모 프로젝트만 찬 반쪽 행 · 자기 프로젝트를 명시한 행) 같은 좌표라도 unchanged 가 아니다 - 다시 써서
	// 정규 표기로 맞춘다. 그래야 27→26 내림 거절이 안내하는 「fd parent <항목> --none」이 반쪽 행에서도 실제로 칸을 비운다.
	Canonical  bool
	ChildKids  int            // 자식을 부모로 가리키는 항목 수(상태 무관)
	ChildAfter []model.After  // 자식의 선행(원장 꼴 - Project 가 비면 자식 프로젝트)
	Want       *model.ItemRef // 요청 부모, nil 이면 떼기
	WantFound  bool
	WantParent *model.ItemRef // 요청 부모의 부모(있으면 그 밑으로 편다)
	RootFound  bool           // WantParent 가 원장에 있나
	RootParent *model.ItemRef // 펴진 뿌리의 부모(있으면 뿌리가 아니다)
	Roster     Roster         // 자식 쪽 워크스페이스 명부(자식 프로젝트의 WorkspaceRoster)
}

// ParentPlan 은 받은 부모 쓰기다. Target 이 nil 이면 떼기다. Unchanged 면 쓰지 않는다(이벤트도 없다).
type ParentPlan struct {
	Target        *model.ItemRef
	FlattenedFrom *model.ItemRef // 펴졌으면 요청 부모(응답 · 이벤트에 싣는다)
	Unchanged     bool
}

// PlanParent 는 부모 쓰기 한 번을 판정한다. 순서는 하나로 고정이다(첫 거절에서 멈춘다 - 같은 입력에 늘 같은 코드):
//
//  1. 자식이 원장에 없다 → item_missing
//  2. 떼기(Want nil)는 상태 · 낡은 부모와 무관하게 받는다(복구 동작 - 막으면 고칠 길이 없다). 두 칸이 모두 NULL 일 때만 unchanged
//     (반쪽 행도 두 칸을 함께 비운다).
//  3. 요청 부모 P 가 없다 → parent_missing, P 가 자식 쪽 워크스페이스 밖 → parent_outside_workspace
//  4. 펴기: P 에 부모 R 이 있으면 최종 부모는 R 이다(FlattenedFrom = P)
//  5. R 이 없다 → parent_missing, R 이 밖 → parent_outside_workspace, R 에게 또 부모가 있다 → parent_not_root
//  6. P 나 최종 부모가 자식 자신 → parent_self(A→B 뒤 B→A 는 여기서 걸린다 - B 의 요청 부모 A 가 B 로 펴진다)
//  7. 자식에게 자식이 있다(닫힌 자식 포함) → child_has_children
//  8. 자식의 선행이 최종 부모의 전체 좌표를 가리킨다(상태 무관) → child_after_parent. 펴기 전 P(형제)를 가리키는 선행은 받는다.
//  9. 지금 부모 = 최종 부모이고 저장 표기가 정규형 → unchanged
//
// 부모 · 자식의 상태(open · done · dropped)는 관계를 막지 않는다 - 끝난 카드의 후속도 그 카드의 자식이다.
func PlanParent(f ParentFacts) (ParentPlan, *ParentRefusal) {
	if !f.ChildFound {
		return ParentPlan{}, refuseParent(CodeItemMissing, "항목 id 와 프로젝트를 확인해라.",
			"항목 %s/%s 가 원장에 없다", clipWS(f.Child.Project, 64), clipWS(f.Child.Item, 64))
	}
	if f.Want == nil {
		return ParentPlan{Unchanged: f.Current == nil && f.Canonical}, nil
	}
	if !f.WantFound {
		return ParentPlan{}, refuseParent(CodeParentMissing, "부모는 원장에 있는 항목만 가리킨다 - 부모 카드를 먼저 만들어라.",
			"부모 %s/%s 가 원장에 없다", clipWS(f.Want.Project, 64), clipWS(f.Want.Item, 64))
	}
	if r := outsideRefusal(f.Child.Project, *f.Want, f.Roster); r != nil {
		return ParentPlan{}, r
	}
	target, from := *f.Want, (*model.ItemRef)(nil)
	if f.WantParent != nil {
		target, from = *f.WantParent, f.Want
		if !f.RootFound {
			return ParentPlan{}, refuseParent(CodeParentMissing, "그 부모의 부모 칸을 고치거나(fd parent <부모> --none) 다른 부모를 골라라.",
				"부모 %s/%s 는 원장에 없는 %s/%s 의 자식이다 - 낡은 사슬에 붙이지 않는다",
				clipWS(f.Want.Project, 64), clipWS(f.Want.Item, 64), clipWS(target.Project, 64), clipWS(target.Item, 64))
		}
		if r := outsideRefusal(f.Child.Project, target, f.Roster); r != nil {
			return ParentPlan{}, r
		}
		if f.RootParent != nil {
			return ParentPlan{}, refuseParent(CodeParentNotRoot, "원장의 그 사슬부터 고쳐라(fd parent <뿌리> --none).",
				"부모 %s/%s 를 펴면 %s/%s 인데 그 항목에게 또 부모 %s/%s 가 있다 - 한 단계 규칙이 이미 깨진 사슬에 붙이지 않는다",
				clipWS(f.Want.Project, 64), clipWS(f.Want.Item, 64), clipWS(target.Project, 64), clipWS(target.Item, 64),
				clipWS(f.RootParent.Project, 64), clipWS(f.RootParent.Item, 64))
		}
	}
	if *f.Want == f.Child || target == f.Child {
		return ParentPlan{}, refuseParent(CodeParentSelf, "부모는 다른 항목이어야 한다 - 둘의 관계를 바꾸려면 먼저 떼라(fd parent <항목> --none).",
			"항목 %s/%s 의 부모가 자기 자신이 된다(요청 %s/%s → 최종 %s/%s)",
			clipWS(f.Child.Project, 64), clipWS(f.Child.Item, 64), clipWS(f.Want.Project, 64), clipWS(f.Want.Item, 64),
			clipWS(target.Project, 64), clipWS(target.Item, 64))
	}
	if f.ChildKids > 0 {
		return ParentPlan{}, refuseParent(CodeChildHasChildren, "자식부터 옮겨라(fd parent <자식> <새 부모> 또는 --none) - 한 단계만 쓴다.",
			"항목 %s/%s 에게 자식이 %d 건 있다(닫힌 것 포함) - 자식이 있는 항목은 자식이 되지 않는다",
			clipWS(f.Child.Project, 64), clipWS(f.Child.Item, 64), f.ChildKids)
	}
	for _, a := range f.ChildAfter {
		if AfterHitsParent(f.Child.Project, a, target) {
			return ParentPlan{}, refuseParent(CodeChildAfterParent, "그 선행을 끊거나(fd cut) 다른 부모를 골라라 - 부모는 자식이 다 끝나야 끝난다.",
				"항목 %s/%s 가 최종 부모 %s/%s 를 선행으로 건다 - 자식이 부모를 기다리면 둘 다 영영 못 끝난다",
				clipWS(f.Child.Project, 64), clipWS(f.Child.Item, 64), clipWS(target.Project, 64), clipWS(target.Item, 64))
		}
	}
	return ParentPlan{Target: &target, FlattenedFrom: from, Unchanged: model.SameRef(f.Current, &target) && f.Canonical}, nil
}

func outsideRefusal(childProject string, p model.ItemRef, r Roster) *ParentRefusal {
	if InWorkspace(childProject, p.Project, r) {
		return nil
	}
	return refuseParent(CodeParentOutside, "무관한 프로젝트의 카드는 판단 링크(note)로 이어라 - 부모는 같은 워크스페이스 안에서만 고른다.",
		"부모 %s/%s 는 프로젝트 %s 쪽 워크스페이스 밖이다", clipWS(p.Project, 64), clipWS(p.Item, 64), clipWS(childProject, 64))
}

// MoveFacts 는 항목 하나를 다른 프로젝트로 옮길 때의 부모 판정 재료다(옮기기 **전**에 같은 트랜잭션에서 읽은 전체 좌표 · 원장 꼴 선행).
type MoveFacts struct {
	Item   model.ItemRef  // 옮기기 전 좌표
	To     string         // 대상 프로젝트
	Parent *model.ItemRef // 이 카드의 부모(전체 좌표), 없으면 nil
	// ItemAfter 는 이 카드의 선행이다(옮기기 전 원장 꼴 - Project 가 비면 옛 프로젝트). 이동 뒤 꼴은 OwnAfterOnMove 가 낸다.
	ItemAfter []model.After
	// Children 은 이동 뒤 (To, Item) 을 부모로 가리킬 항목 전부다: 이 카드를 가리키던 자식(따라옴 - 상태 무관)과 대상 좌표를 이미
	// 가리키던 낡은 참조(붙음). 둘은 범위 · 깊이 · 선행 판정을 똑같이 받는다. 정렬은 따라옴 먼저, 각각 프로젝트 · id 순이다.
	Children []MoveChild
	// Rosters 는 프로젝트 → 그 쪽 워크스페이스 명부다(To 와 Children 의 프로젝트마다).
	Rosters map[string]Roster
}

// MoveChild 는 이동 뒤 (To, Item) 을 부모로 가리킬 항목 하나의 재료다.
type MoveChild struct {
	Ref     model.ItemRef
	Adopted bool          // 대상 좌표를 가리키던 낡은 참조(붙음)인가 - 아니면 옮길 카드를 가리키던 자식(따라옴)
	Kids    int           // 이 항목을 부모로 가리키는 항목 수(붙는 참조만 잰다 - 붙으면 깊이 2)
	After   []model.After // 이 항목의 선행(원장 꼴, 이동 전)
}

// MoveRewrite 는 이동 뒤 부모 칸을 (To, Item) 으로 다시 적을 자식 하나다. Before 는 이동 전 그 칸이 가리키던 전체 좌표다(따라온
// 자식은 옛 좌표, 붙은 참조는 대상 좌표 그대로 - item.parent 의 before).
type MoveRewrite struct {
	Child   model.ItemRef
	Before  model.ItemRef
	Adopted bool
}

// MovePlan 은 옮긴 뒤 다시 적을 부모 칸이다. 옮긴 카드의 부모는 전체 좌표가 그대로고 원장 표기(같은 프로젝트면 NULL)만 새 자리에
// 맞게 다시 쓴다.
type MovePlan struct {
	At       model.ItemRef  // 옮긴 카드의 이동 뒤 좌표 (To, Item)
	Parent   *model.ItemRef // 옮긴 카드의 부모(같은 좌표), 없으면 nil
	Children []MoveRewrite  // 부모를 (To, Item) 으로 다시 적을 자식(따라옴 · 붙음)
}

// Rows 는 이 계획이 부모 칸(parent_project · parent_id)을 다시 쓸 행 **전부**의 이동 뒤 좌표다: 옮긴 카드 자신(부모가 있으면 - 같은
// 전체 좌표를 새 자리의 표기로 다시 쓴다, 예: a/C 의 부모 a/P 면 b/C 의 parent_project 가 NULL 에서 a 가 된다)과 자식 전부. 쓰는 쪽
// 관문의 세션 범위 대상이 이것이다 - 다시 쓸 행을 짓는 자리(MoveRewrites)에서 뽑고 따로 세지 않는다.
func (p MovePlan) Rows() []model.ItemRef {
	out := make([]model.ItemRef, 0, len(p.Children)+1)
	if p.Parent != nil {
		out = append(out, p.At)
	}
	for _, c := range p.Children {
		out = append(out, c.Child)
	}
	return out
}

// MoveRewrites 는 이동이 다시 쓸 부모 칸을 재료에서 짓는다(판정 없음). 판정(PlanMoveParents)이 받으면 이 계획 그대로 쓰고, 판정
// 앞의 쓰는 쪽 관문은 이 계획의 Rows 로 범위를 잰다 - 두 자리가 같은 목록을 본다.
func MoveRewrites(f MoveFacts) MovePlan {
	at := model.ItemRef{Project: f.To, Item: f.Item.Item}
	plan := MovePlan{At: at, Parent: f.Parent, Children: make([]MoveRewrite, 0, len(f.Children))}
	for _, c := range f.Children {
		before := f.Item
		if c.Adopted {
			before = at
		}
		plan.Children = append(plan.Children, MoveRewrite{Child: c.Ref, Before: before, Adopted: c.Adopted})
	}
	return plan
}

// AfterOnMove 는 항목 moved 를 프로젝트 to 로 옮긴 **뒤** 프로젝트 owner 의 항목(옮긴 카드 아님)에 걸린 선행 a 를 원장 꼴로 낸다.
// 이동은 옛 프로젝트에서 그 카드를 같은 프로젝트(dep_project NULL)로 가리키던 선행을 새 프로젝트로 다시 쓴다(store.RewriteDepProject
// 와 같은 규칙) - 그 밖의 선행은 저장값 그대로다. 옮긴 카드 자신의 선행은 OwnAfterOnMove 다.
func AfterOnMove(owner string, a model.After, moved model.ItemRef, to string) model.After {
	if a.Project == "" && owner == moved.Project && a.Item == moved.Item {
		a.Project = to
	}
	return a
}

// OwnAfterOnMove 는 항목 moved 를 프로젝트 to 로 옮긴 **뒤** 그 카드 자신에 걸린 선행 a 를 원장 꼴(owner = to)로 낸다. 행은 카드와 함께
// to 로 따라가지만 가리키는 좌표는 그대로다(store.MoveItem 의 pinMovedAfterDeps 와 같은 규칙):
//   - 같은 프로젝트(Project 빔)의 남은 옛 프로젝트 좌표를 명시한다 - 비워 두면 행이 to 로 따라가 to 의 같은 id(대개 없는 항목)를 가리킨다.
//   - 자기 자신(Project 빔 · Item = 옮긴 카드)은 카드와 함께 따라가므로 그대로 빈다.
//   - to 를 명시한 선행은 이제 같은 프로젝트라 정규 표기(빔)로 바꾼다 - 같은 사실을 두 표기로 안 적는다(store.addAfter).
//   - 그 밖(다른 프로젝트 명시 · 항목 축이 아닌 선행)은 저장값 그대로다.
func OwnAfterOnMove(a model.After, moved model.ItemRef, to string) model.After {
	switch {
	case a.Item == "":
	case a.Project == "" && a.Item != moved.Item:
		a.Project = moved.Project
	case a.Project == to:
		a.Project = ""
	}
	return a
}

// PlanMoveParents 는 이동이 부모 관계를 깨지 않는지 판정한다. 양방향이고, 모두 이동 **뒤**의 전체 좌표로 잰다:
//
//   - 이 카드의 부모: 옮긴 뒤에도 같은 전체 좌표를 가리킨다. 그 좌표가 옮긴 자리 자신이면 move_depth(자기 참조), 대상 프로젝트 쪽
//     워크스페이스 밖이면 move_parent_outside - 조용히 떼지 않는다(떼기는 사람이 fd parent --none 으로).
//   - 이동 뒤 (To, Item) 을 가리킬 항목(따라오는 자식 · 붙는 낡은 참조 - 어느 프로젝트든, 닫힌 것도): 새 좌표가 그 항목 쪽
//     워크스페이스 밖이면 move_child_outside.
//   - 깊이: 이 카드에게 부모가 있으면서 자식이 생기거나, 붙는 참조에게 자식이 있으면 move_depth.
//   - 선행(결정 3): 이 카드의 선행을 이동 뒤 해석(OwnAfterOnMove)한 것이 이 카드의 부모를, 또는 자식의 선행을 이동 뒤
//     해석(AfterOnMove)한 것이 (To, Item) 을 가리키면 child_after_parent - 판정 술어는 AfterHitsParent 하나다.
func PlanMoveParents(f MoveFacts) (MovePlan, *ParentRefusal) {
	at := model.ItemRef{Project: f.To, Item: f.Item.Item}
	if f.Parent != nil {
		if *f.Parent == at {
			return MovePlan{}, refuseParent(CodeMoveDepth, "먼저 부모를 떼라(fd parent <항목> --none).",
				"항목 %s 를 %s 로 옮기면 부모 %s/%s 가 자기 자신이 된다", clipWS(f.Item.Item, 64), clipWS(f.To, 64),
				clipWS(f.Parent.Project, 64), clipWS(f.Parent.Item, 64))
		}
		if !InWorkspace(f.To, f.Parent.Project, f.Rosters[f.To]) {
			return MovePlan{}, refuseParent(CodeMoveParentScope, "먼저 부모를 떼거나(fd parent <항목> --none) 같은 워크스페이스로 옮겨라.",
				"항목 %s 를 %s 로 옮기면 부모 %s/%s 가 그 워크스페이스 밖이 된다", clipWS(f.Item.Item, 64), clipWS(f.To, 64),
				clipWS(f.Parent.Project, 64), clipWS(f.Parent.Item, 64))
		}
	}
	followed, adopted := 0, 0
	for _, c := range f.Children {
		if c.Adopted {
			adopted++
		} else {
			followed++
		}
		if !InWorkspace(c.Ref.Project, f.To, f.Rosters[c.Ref.Project]) {
			return MovePlan{}, refuseParent(CodeMoveChildScope, "그 자식의 부모를 먼저 떼라(fd parent <자식> --none).",
				"항목 %s 를 %s 로 옮기면 자식 %s/%s 의 부모가 그 자식 쪽 워크스페이스 밖이 된다", clipWS(f.Item.Item, 64),
				clipWS(f.To, 64), clipWS(c.Ref.Project, 64), clipWS(c.Ref.Item, 64))
		}
	}
	if f.Parent != nil && len(f.Children) > 0 {
		return MovePlan{}, refuseParent(CodeMoveDepth, "부모를 먼저 떼거나 자식 · 낡은 참조를 먼저 떼라(fd parent <항목> --none).",
			"항목 %s 를 %s 로 옮기면 부모가 있는 채로 자식 %d 건(옮겨 오는 %d · 대상 쪽 낡은 참조 %d)을 갖는다 - 한 단계를 넘는다",
			clipWS(f.Item.Item, 64), clipWS(f.To, 64), len(f.Children), followed, adopted)
	}
	for _, c := range f.Children {
		if c.Adopted && c.Kids > 0 {
			return MovePlan{}, refuseParent(CodeMoveDepth, "그 낡은 참조를 먼저 떼라(fd parent <항목> --none).",
				"항목 %s 를 %s 로 옮기면 그 좌표를 가리키던 %s/%s(자식 있음)가 자식으로 붙어 한 단계를 넘는다", clipWS(f.Item.Item, 64),
				clipWS(f.To, 64), clipWS(c.Ref.Project, 64), clipWS(c.Ref.Item, 64))
		}
	}
	if f.Parent != nil {
		for _, a := range f.ItemAfter {
			if AfterHitsParent(f.To, OwnAfterOnMove(a, f.Item, f.To), *f.Parent) {
				return MovePlan{}, moveAfterRefusal(f, at, *f.Parent)
			}
		}
	}
	for _, c := range f.Children {
		for _, a := range c.After {
			if AfterHitsParent(c.Ref.Project, AfterOnMove(c.Ref.Project, a, f.Item, f.To), at) {
				return MovePlan{}, moveAfterRefusal(f, c.Ref, at)
			}
		}
	}
	return MoveRewrites(f), nil
}

// moveAfterRefusal 은 이동 뒤 자식 child 의 선행이 그 부모 parent 를 가리키게 되는 거절이다(child_after_parent - 부모 쓰기 · 선행
// 추가와 같은 코드).
func moveAfterRefusal(f MoveFacts, child, parent model.ItemRef) *ParentRefusal {
	return refuseParent(CodeChildAfterParent, "그 선행을 끊거나(fd cut) 부모를 먼저 떼라(fd parent <항목> --none) - 부모는 자식이 다 끝나야 끝난다.",
		"항목 %s/%s 를 %s 로 옮기면 %s/%s 의 선행이 그 부모 %s/%s 를 가리킨다 - 자식이 부모를 기다리면 둘 다 영영 못 끝난다",
		clipWS(f.Item.Project, 64), clipWS(f.Item.Item, 64), clipWS(f.To, 64), clipWS(child.Project, 64), clipWS(child.Item, 64),
		clipWS(parent.Project, 64), clipWS(parent.Item, 64))
}

// ParentLink 는 원장의 부모 관계 하나다(자식 · 부모의 전체 좌표).
type ParentLink struct {
	Child  model.ItemRef
	Parent model.ItemRef
}

// removeScopeShown 은 project_remove_parent_scope 거절이 문구에 싣는 관계 수의 상한이다(나머지는 수로만).
const removeScopeShown = 3

// PlanProjectRemovalParents 는 프로젝트 project 를 지우기 **전**의 명부(before)와 지운 **뒤**의 명부(after - 자식 프로젝트 → 지운 뒤
// 다시 읽은 그 쪽 워크스페이스 명부)로 살아 있는 부모 관계 links 를 다시 잰다. 지우기 전에는 자식 쪽 워크스페이스 안이던 관계가 하나라도
// 밖이 되면 project_remove_parent_scope 로 거절한다 - 지울 프로젝트가 명부를 주던 루트면(항목이 없어도) 그 멤버 사이의 정상 관계가
// 범위 밖으로 남는다. 지우기 전부터 밖이던 관계(명부에서 먼저 빠진 멤버를 가리키는 등)는 이 지우기가 바꾸지 않으므로 막지 않는다.
// 범위 술어는 InWorkspace 하나다(부모 쓰기 · 이동과 같다). 문구에는 앞 removeScopeShown 개를 싣는다(links 의 순서 그대로).
func PlanProjectRemovalParents(project string, links []ParentLink, before, after map[string]Roster) *ParentRefusal {
	var out []string
	for _, l := range links {
		if !InWorkspace(l.Child.Project, l.Parent.Project, before[l.Child.Project]) ||
			InWorkspace(l.Child.Project, l.Parent.Project, after[l.Child.Project]) {
			continue
		}
		out = append(out, fmt.Sprintf("%s/%s → %s/%s", clipWS(l.Child.Project, 64), clipWS(l.Child.Item, 64),
			clipWS(l.Parent.Project, 64), clipWS(l.Parent.Item, 64)))
	}
	if len(out) == 0 {
		return nil
	}
	shown := out
	if len(shown) > removeScopeShown {
		shown = shown[:removeScopeShown]
	}
	more := ""
	if n := len(out) - len(shown); n > 0 {
		more = fmt.Sprintf(" 외 %d 건", n)
	}
	return refuseParent(CodeProjectRemoveScope, "그 관계를 먼저 떼거나(fd parent <자식> --none) 명부를 옮긴 뒤 지워라 - 프로젝트 지우기는 관계를 조용히 떼지 않는다.",
		"프로젝트 %s 를 지우면 부모 관계 %d 건이 자식 쪽 워크스페이스 밖이 된다(%s%s) - 그 프로젝트가 명부를 주던 루트다",
		clipWS(project, 64), len(out), strings.Join(shown, ", "), more)
}

// RosterOf 는 저장 표현(루트 · 멤버 명부, store 의 WorkspaceRoster)을 판정 표현으로 옮긴다. 판정 재료를 짓는 자리(service · store 의
// 쓰기 트랜잭션)가 이 하나를 쓴다.
func RosterOf(root string, members []model.WorkspaceMember) Roster {
	r := Roster{Root: root, Members: make(map[string]string, len(members))}
	for _, m := range members {
		r.Members[m.Project] = m.Path
	}
	return r
}
