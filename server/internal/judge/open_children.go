package judge

import (
	"fmt"
	"strings"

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
// 늘 싣는다(--project - 명령을 칠 세션의 기본 프로젝트에 기대지 않는다). 명령은 PickCommand 하나로 짓고, 파서에 그대로 서지 않는 값이면
// 그 자식의 명령을 내지 않는다(수에는 남는다).
func OpenChildrenRejection(c Candidate) (model.Rejection, bool) {
	oc := c.OpenChildren
	if oc.Total <= 0 {
		return model.Rejection{}, false
	}
	r := model.Rejection{Item: c.Item.ID, Reason: RejectOpenChildren}
	for _, ch := range oc.Listed {
		if cmd, ok := PickCommand(model.ItemRef{Project: ch.Project, Item: ch.Item}); ok {
			r.Commands = append(r.Commands, cmd)
		}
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

// PickArg 는 fd pick 명령에 끼울 값(항목 id · 프로젝트)이 셸 인용(shellq.Word) 뒤 CLI 파서에 **받은 글자 그대로** 서는가다: 비어 있지
// 않고, 제어 문자가 없고(shellq.Plain - 한 줄 명령이 여러 줄로 보인다), `-` 로 시작하지 않고(따옴표를 붙여도 파서가 옵션으로 읽는다 -
// 위치 인자 떼기는 `-` 에서 멈춘다), 앞뒤 공백이 없다(--project 는 다듬어 읽고, 묶음 id 는 서버가 다듬는다 - 다른 카드 · 프로젝트를
// 가리키게 된다). 인용과 별개의 판정이다 - 인용은 셸 몫만 막는다.
func PickArg(s string) bool {
	return s != "" && s[0] != '-' && strings.TrimSpace(s) == s && shellq.Plain(s)
}

// PickCommand 는 항목 ref 를 집는 칠 명령이다(대상 프로젝트를 늘 싣는다). 끼울 값 하나라도 PickArg 가 아니면 명령을 내지 않는다(거짓).
// 열린 자식 거절 · 마지막 자식의 닫을 차례 꼬리 · 섞인 판의 반납 안내가 이 하나로 짓는다.
func PickCommand(ref model.ItemRef, extra ...string) (string, bool) {
	if !PickArg(ref.Item) || !PickArg(ref.Project) {
		return "", false
	}
	return strings.Join(append([]string{"fd pick", shellq.Word(ref.Item), "--project", shellq.Word(ref.Project)}, extra...), " "), true
}
