package service

import (
	"context"

	"github.com/kweiza/flightdeck/internal/judge"
	"github.com/kweiza/flightdeck/internal/model"
	"github.com/kweiza/flightdeck/internal/store"
)

// parentTurnTail 은 마무리 Tx 안에서 전이 turn(store 의 CloseTurn - 이미 기록됐다)의 꼬리 칸을 짓는다. 범위 · 쥔 세션은 직렬화 **전에**
// 요청 세션의 읽기 범위(readScope - 세션 없음은 범위 밖)로 거른다. 그 읽기는 표시용이라 저장점에 가둔다: 흡수할 수 있는 실패(범위
// 판정의 오류처럼 드라이버 오류가 아닌 것)면 전이 · 판단은 그대로 두고 꼬리를 「못 읽었다」(Unread)로 낸다. 드라이버 오류
// (store.Unabsorbable - SQLSTATE 가 있는 질의 실패 · 문장 시한 · 연결 · 트랜잭션 실패)는 흡수하지 않고 올린다 - 마무리 전체(판단 · 종료 ·
// 기록)가 함께 되감긴다.
func (s *Service) parentTurnTail(ctx context.Context, t *store.Tx, turn store.CloseTurn, sessionID string) (*model.ParentTurn, error) {
	scope := s.scoped(readScope(sessionID))
	pt, err := store.SavepointValue(t, func(sp *store.Tx) (model.ParentTurn, error) {
		return sp.ParentTurnOf(turn, scope, sessionID)
	})
	if err != nil {
		if store.Unabsorbable(err) {
			return nil, err
		}
		s.log.WarnContext(ctx, "마무리 꼬리: 부모의 범위 · 쥔 세션을 못 읽었다 - 닫을 차례 기록은 그대로다",
			"project", clip(turn.Parent.Project, 64), "item", clip(turn.Parent.Item, 64), "error", err.Error())
		return &model.ParentTurn{Parent: turn.Parent, Total: turn.Total, Unread: true}, nil
	}
	pt.Commands = judge.ParentTurnCommands(pt)
	return &pt, nil
}
