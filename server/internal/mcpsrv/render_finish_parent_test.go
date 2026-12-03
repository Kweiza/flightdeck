package mcpsrv

import (
	"strings"
	"testing"

	"github.com/kweiza/flightdeck/internal/model"
	"github.com/kweiza/flightdeck/internal/service"
)

// 마무리 화면(MCP · CLI 가 같은 RenderFinish)은 후속에 붙인 부모 · 펴짐 · 그대로 둔 것 · 건너뛴 것을 갈라 말하고, 칸이 없으면(옛 서버 ·
// 후속 0) 부모 줄을 하나도 안 낸다.
func TestRenderFinishFollowupParents(t *testing.T) {
	r := finishWithBalance(nil)
	r.Item.Project, r.Item.ID = "p", "i1"
	plain := RenderFinish(r)
	if strings.Contains(plain, "자식으로 붙였다") || strings.Contains(plain, "부모 없이") || strings.Contains(plain, "그대로 뒀다") {
		t.Fatalf("칸 없는 응답에 부모 줄이 있다:\n%s", plain)
	}
	ref := func(p, id string) model.ItemRef { return model.ItemRef{Project: p, Item: id} }
	root, kid := ref("p", "root"), ref("p", "i1")
	r.FollowupParents = &service.FollowupParents{Parent: &root, FlattenedFrom: &kid, Changed: 2,
		Attached: []model.ItemRef{ref("p", "a"), ref("web", "b")},
		Kept:     []service.FollowupParentKept{{Item: ref("p", "l"), Parent: ref("p", "other")}},
		Skipped: []service.FollowupParentSkip{{Item: ref("p", "w"), Code: service.FollowupParentAfterIsParent},
			{Item: ref("p", "z"), Code: "parent_outside_workspace", Reason: "밖이다"},
			{Item: ref("web", "m"), Code: service.FollowupParentLinkTargetChanged, Reason: "바뀌었다"}}}
	got := RenderFinish(r)
	for _, want := range []string{
		"후속 2건을 root (프로젝트 p) 의 자식으로 붙였다: a, web/b",
		"마무리한 i1 는 root 의 자식이라",
		"이은 후속 1건은 이미 부모가 있어 그대로 뒀다: l(부모 other)",
		"후속 w 는 부모 없이 뒀다(after_is_parent) - 그 후속이 부모가 될 카드를 선행(after)으로 걸어 명시한 선행이 이겼다",
		"후속 z 는 부모 없이 뒀다(parent_outside_workspace): 밖이다\n  붙이려면: fd parent 'z' 'i1'\n",
		"  그 선행을 끊은 뒤 붙이려면: fd parent 'w' 'i1'\n",
		"후속 web/m 는 부모 없이 뒀다(link_target_changed): 바뀌었다\n  붙이려면: fd parent 'm' 'i1' --parent-project 'p' --project 'web'\n",
	} {
		if !strings.Contains(got, want) {
			t.Fatalf("화면에 %q 가 없다:\n%s", want, got)
		}
	}
}
