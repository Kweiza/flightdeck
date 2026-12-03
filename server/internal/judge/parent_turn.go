package judge

import (
	"github.com/kweiza/flightdeck/internal/model"
	"github.com/kweiza/flightdeck/internal/shellq"
)

// ParentTurnCommands 는 마지막 자식을 닫은 마무리의 꼬리(model.ParentTurn)가 실을 칠 명령이다. 순수 함수다.
//
// ★ 부모를 아무도 안 쥐었을 때만 부모 pick 명령 하나를 낸다(쥔 쪽이 이 세션이면 이미 쥐었고, 다른 세션이면 그 세션이 닫는다). 그 뒤의
// finish 는 판단 본문(무엇을 왜 닫는가)이 있어야 해서 틀 명령으로 내지 않는다 - 자리표시 본문이 그대로 붙여 넣어지면 빈말 판단으로
// 부모가 닫힌다. 범위 밖 · 못 읽음이면 명령이 없다.
// ★ 명령은 대상 프로젝트를 늘 싣는다(--project - 명령을 칠 세션의 기본 프로젝트에 기대지 않는다, OpenChildrenRejection 과 같은 꼴).
// 끼운 값은 shellq 하나로 감싸고, 제어 문자가 든 값이면 명령을 내지 않는다.
func ParentTurnCommands(t model.ParentTurn) []string {
	if t.OutOfScope || t.Unread || t.Holder != model.ParentHolderNone {
		return nil
	}
	if !shellq.Plain(t.Parent.Item) || !shellq.Plain(t.Parent.Project) {
		return nil
	}
	return []string{"fd pick " + shellq.Word(t.Parent.Item) + " --project " + shellq.Word(t.Parent.Project)}
}
