package judge

import (
	"slices"
	"strings"
	"testing"

	"github.com/kweiza/flightdeck/internal/model"
)

// 닫을 차례 꼬리의 명령: 아무도 안 쥐었을 때만 부모 pick 하나(대상 프로젝트를 늘 싣고 인용), 자기 · 남 · 범위 밖 · 못 읽음 · 제어 문자
// 값은 명령 0. finish 틀 명령은 내지 않는다.
func TestParentTurnCommands(t *testing.T) {
	long := strings.Repeat("p", 100)
	base := model.ParentTurn{Parent: model.ItemRef{Project: "동 명", Item: long}, Total: 3, Holder: model.ParentHolderNone}
	if got := ParentTurnCommands(base); !slices.Equal(got, []string{"fd pick " + long + " --project '동 명'"}) {
		t.Fatalf("명령 = %q", got)
	}
	for name, pt := range map[string]model.ParentTurn{
		"자기":         {Parent: base.Parent, Holder: model.ParentHolderSelf},
		"남":          {Parent: base.Parent, Holder: model.ParentHolderOther, HolderSession: "s"},
		"남(닫힌 카드)":   {Parent: base.Parent, Holder: model.ParentHolderOther, HolderSession: "s", HolderEnded: true},
		"범위 밖":       {Parent: base.Parent, OutOfScope: true},
		"못 읽음":       {Parent: base.Parent, Unread: true, Holder: model.ParentHolderNone},
		"제어 문자":      {Parent: model.ItemRef{Project: "p", Item: "a\nb"}, Holder: model.ParentHolderNone},
		"제어 문자 프로젝트": {Parent: model.ItemRef{Project: "p\x1b", Item: "P"}, Holder: model.ParentHolderNone},
		"- 로 시작":     {Parent: model.ItemRef{Project: "p", Item: "-P"}, Holder: model.ParentHolderNone},
		"- 프로젝트":     {Parent: model.ItemRef{Project: "-p", Item: "P"}, Holder: model.ParentHolderNone},
		"앞 공백":       {Parent: model.ItemRef{Project: "p", Item: " P"}, Holder: model.ParentHolderNone},
	} {
		if got := ParentTurnCommands(pt); len(got) != 0 {
			t.Fatalf("%s: 명령 %q, 원하는 것 0", name, got)
		}
	}
	for _, c := range ParentTurnCommands(base) {
		if strings.Contains(c, "finish") {
			t.Fatalf("finish 틀 명령이 실렸다: %q", c)
		}
	}
}
