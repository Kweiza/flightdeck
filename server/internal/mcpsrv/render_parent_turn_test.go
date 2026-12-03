package mcpsrv

import (
	"strings"
	"testing"

	"github.com/kweiza/flightdeck/internal/model"
	"github.com/kweiza/flightdeck/internal/service"
)

// 마무리 꼬리의 닫을 차례: 칸이 없으면 0 줄, 있으면 「자동으로 닫히지 않는다」와 쥔 쪽별 문장, 명령은 줄째로. 범위 밖은 좌표 · 쥔 쪽
// 없이 수만 말한다.
func TestRenderFinishParentTurn(t *testing.T) {
	item := model.Item{Project: "p", ID: "C2", State: model.ItemDone}
	if out := RenderFinish(service.FinishResult{Item: item}); strings.Contains(out, "닫을 차례") {
		t.Fatalf("칸이 없는데 꼬리가 나왔다:\n%s", out)
	}
	long := strings.Repeat("P", 100)
	cmd := "fd pick " + long + " --project p"
	for name, c := range map[string]struct {
		pt        model.ParentTurn
		want, not []string
	}{
		"없음": {model.ParentTurn{Parent: model.ItemRef{Project: "p", Item: long}, Total: 2, Holder: model.ParentHolderNone, Commands: []string{cmd}},
			[]string{"자식 2개가 다 닫혀 닫을 차례", "자동으로 닫히지 않는다", "아무도 부모를 안 쥐었다", "판단 본문", "  칠 명령: `" + cmd + "`\n"}, nil},
		"자기": {model.ParentTurn{Parent: model.ItemRef{Project: "p", Item: "P"}, Total: 1, Holder: model.ParentHolderSelf},
			[]string{"이 세션이 부모를 쥐고 있다", "finish"}, []string{"칠 명령"}},
		"남": {model.ParentTurn{Parent: model.ItemRef{Project: "p", Item: "P"}, Total: 1, Holder: model.ParentHolderOther, HolderSession: "sess-x"},
			[]string{"세션 sess-x 가 부모를 쥐고 있다", "그 세션이 판단 본문과 함께"}, []string{"칠 명령", "회수"}},
		"남(닫힌 카드)": {model.ParentTurn{Parent: model.ItemRef{Project: "p", Item: "P"}, Total: 1, Holder: model.ParentHolderOther,
			HolderSession: "sess-x", HolderEnded: true},
			[]string{"세션 sess-x 가 부모를 쥔 채 닫힌 카드다", "fd claim release", "회수"}, []string{"칠 명령", "그 세션이 판단 본문과 함께"}},
		"못 읽음": {model.ParentTurn{Parent: model.ItemRef{Project: "p", Item: "P"}, Total: 1, Unread: true},
			[]string{"못 읽었다"}, []string{"칠 명령"}},
		"범위 밖": {model.ParentTurn{Parent: model.ItemRef{Project: "비밀", Item: "숨은부모"}, Total: 4, OutOfScope: true},
			[]string{"읽기 범위 밖", "자식 4개"}, []string{"비밀", "숨은부모", "칠 명령"}},
	} {
		pt := c.pt
		out := RenderFinish(service.FinishResult{Item: item, ParentTurn: &pt})
		for _, w := range c.want {
			if !strings.Contains(out, w) {
				t.Fatalf("%s: %q 가 없다:\n%s", name, w, out)
			}
		}
		for _, w := range c.not {
			if strings.Contains(out, w) {
				t.Fatalf("%s: %q 가 실렸다:\n%s", name, w, out)
			}
		}
	}
}
