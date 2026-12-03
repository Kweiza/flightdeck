package judge

import (
	"fmt"

	"github.com/kweiza/flightdeck/internal/model"
	"github.com/kweiza/flightdeck/internal/shellq"
)

// OpenChildrenRejection 은 열린 자식이 있는 부모의 새 선점 거절이다. 순수 함수다. 열린 자식이 없으면 거짓이다.
//
// ★ 판정은 이 하나다: 추천(rejectionsFor 의 ④b)과 명시 · 묶음 선점(service.pickExplicit - 쓰기 잠금 안에서 다시 읽은 재료로, 실제
// 새 선점일 때만)이 같은 함수를 부른다. 이미 쥔 부모(재개)와 종료 · 남의 선점은 이 축에 안 닿는다 - 앞 축(store.JudgeClaim)이 끝낸다.
//
// ★ 범위 밖 열린 자식도 부모를 막는다(Total 은 범위와 무관한 수). 좌표는 범위 안(Listed)만 싣고, 범위 밖은 수(Hidden)로만 말한다.
//
// ★ 명령은 Detail 이 아니라 Commands 에 싣는다(화면이 Detail 을 자른다 - model.Rejection.Commands). 명령은 자식마다 대상 프로젝트를
// 늘 싣는다(--project - 명령을 칠 세션의 기본 프로젝트에 기대지 않는다). 끼운 값은 shellq 하나로 감싸고, 제어 문자가 든 값이면 그
// 자식의 명령을 내지 않는다(수에는 남는다).
func OpenChildrenRejection(c Candidate) (model.Rejection, bool) {
	oc := c.OpenChildren
	if oc.Total <= 0 {
		return model.Rejection{}, false
	}
	r := model.Rejection{Item: c.Item.ID, Reason: RejectOpenChildren}
	for _, ch := range oc.Listed {
		if !shellq.Plain(ch.Item) || !shellq.Plain(ch.Project) {
			continue
		}
		r.Commands = append(r.Commands, "fd pick "+shellq.Word(ch.Item)+" --project "+shellq.Word(ch.Project))
	}
	r.Detail = fmt.Sprintf("열린 자식 %d건 - 자식이 다 닫혀야 이 부모(마무리 일)를 새로 집는다", oc.Total)
	var rest []string
	if n := oc.Total - oc.Hidden - len(r.Commands); n > 0 {
		rest = append(rest, fmt.Sprintf("명령 없는 범위 안 %d건", n))
	}
	if oc.Hidden > 0 {
		rest = append(rest, fmt.Sprintf("범위 밖 %d건", oc.Hidden))
	}
	for i, s := range rest {
		if i == 0 {
			r.Detail += " (" + s
		} else {
			r.Detail += " · " + s
		}
		if i == len(rest)-1 {
			r.Detail += ")"
		}
	}
	return r, true
}
