package judge

import (
	"cmp"
	"slices"

	"github.com/kweiza/flightdeck/internal/model"
)

// 같은 일의 갈래 - 겹침 상대가 내 카드의 부모(또는 자식)를 쥐었다는 **표지**다. 겹침을 빼지도 바꾸지도 않는다: 겹침의 있고 없음 · 수 ·
// 쌍 · 정렬 · 턴 끝 처방 · 이벤트는 표지가 없던 때와 같고, Overlap.SameWork 칸 하나만 더 찬다.
//
// ★ 왜 빼지 않나. 부모 · 자식을 나눠 쥔 사이라도 같은 파일을 함께 고치면 충돌이다(형제의 선언 · 부모 쪽 실제 편집 · 무관한 선점이 같은
// 상대에 섞인다). 그것을 경로 쌍마다 가려 빼는 판정은 재료(발자국 출처 · git 편집 · 선점과 발자국의 두 스냅숏) 하나만 어긋나도 진짜
// 겹침을 숨긴다 - 그래서 가르지 않고 알리기만 한다. 표지가 틀리거나 빠져도 잃는 것은 설명 한 줄이지 겹침이 아니다.

// SameWorkLink 는 표지 하나다: 한쪽이 쥔 부모 카드와 다른 쪽이 쥔 그 자식 카드의 좌표(원장 부모 좌표가 맞는 쌍).
type SameWorkLink struct {
	Parent model.ItemRef `json:"parent"`
	Child  model.ItemRef `json:"child"`
}

// SameWorkNote 는 서로 다른 두 쪽(mine · theirs)이 쥔 선점에서 같은 일의 갈래 표지를 낸다. 순수 함수다.
//
// 표지는 한쪽 카드의 원장 부모 좌표가 다른 쪽 카드의 좌표와 같을 때만 선다. 두 쪽에 함께 있는 카드는 재료에서 뺀다(같은 카드를 두 번
// 세면 남이 쥔 부모를 내 것으로도 쳐 부모 ↔ 부모가 선다). 결과는 (부모, 자식) 좌표 순이고 겹친 표지는 하나로 접는다 - 같은 입력에 같은 출력.
func SameWorkNote(mine, theirs []model.ClaimRef) []SameWorkLink {
	var out []SameWorkLink
	for _, a := range mine {
		if holds(theirs, a.Item) {
			continue
		}
		for _, b := range theirs {
			if holds(mine, b.Item) {
				continue
			}
			switch {
			case a.Parent != nil && *a.Parent == b.Item:
				out = append(out, SameWorkLink{Parent: b.Item, Child: a.Item})
			case b.Parent != nil && *b.Parent == a.Item:
				out = append(out, SameWorkLink{Parent: a.Item, Child: b.Item})
			}
		}
	}
	slices.SortFunc(out, func(x, y SameWorkLink) int {
		return cmp.Or(cmp.Compare(x.Parent.Project, y.Parent.Project), cmp.Compare(x.Parent.Item, y.Parent.Item),
			cmp.Compare(x.Child.Project, y.Child.Project), cmp.Compare(x.Child.Item, y.Child.Item))
	})
	return slices.Compact(out)
}

func holds(cs []model.ClaimRef, ref model.ItemRef) bool {
	for _, c := range cs {
		if c.Item == ref {
			return true
		}
	}
	return false
}

// mineClaims 는 표지의 요청자 쪽 재료다: live 에서 요청자 카드(self)와 같은 대화(sameConversation)의 카드가 지금 쥔 선점에, 이번 호출이
// 집는 항목(inCall - pick 의 선두 · 구성원, 추천의 묶음)을 더한다. 쥐지 않은 채 고치는 항목(amend)은 inCall 로 넣지 않는다 - 요청자의
// 가상 선점은 표지를 세우지 않는다.
func mineClaims(live []LiveSession, self, selfCC string, inCall []model.Item) []model.ClaimRef {
	var out []model.ClaimRef
	for _, s := range live {
		if s.ID == self || sameConversation(selfCC, s.CCSessionID) {
			out = append(out, s.Claims...)
		}
	}
	for _, it := range inCall {
		out = append(out, model.ClaimRef{Item: model.ItemRef{Project: it.Project, Item: it.ID}, Parent: it.Parent})
	}
	return out
}
