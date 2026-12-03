package judge

import (
	"github.com/kweiza/flightdeck/internal/model"
)

// ParentTurnCommands 는 마지막 자식을 닫은 마무리의 꼬리(model.ParentTurn)가 실을 칠 명령이다. 순수 함수다.
//
// ★ 부모를 아무도 안 쥐었을 때만 부모 pick 명령 하나를 낸다(쥔 쪽이 이 세션이면 이미 쥐었고, 다른 세션이면 그 세션이 닫는다 - 그
// 세션이 닫힌 카드여도(HolderEnded) 선점이 살아 있어 pick 은 claim_held 로 거절되므로 내지 않는다, 회수가 먼저다). 그 뒤의
// finish 는 판단 본문(무엇을 왜 닫는가)이 있어야 해서 틀 명령으로 내지 않는다 - 자리표시 본문이 그대로 붙여 넣어지면 빈말 판단으로
// 부모가 닫힌다. 범위 밖 · 못 읽음이면 명령이 없다.
// ★ 명령은 대상 프로젝트를 늘 싣는다(--project - 명령을 칠 세션의 기본 프로젝트에 기대지 않는다, OpenChildrenRejection 과 같은 꼴).
// 명령은 PickCommand 하나로 짓고, 파서에 그대로 서지 않는 값(PickArg)이면 명령을 내지 않는다.
func ParentTurnCommands(t model.ParentTurn) []string {
	if t.OutOfScope || t.Unread || t.Holder != model.ParentHolderNone {
		return nil
	}
	if cmd, ok := PickCommand(t.Parent); ok {
		return []string{cmd}
	}
	return nil
}
