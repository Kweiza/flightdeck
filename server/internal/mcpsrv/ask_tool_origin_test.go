package mcpsrv

import (
	"testing"

	"github.com/kweiza/flightdeck/internal/board"
)

// MCP 도구 인자의 결정 출처 꼴(origin)은 버린다 - 질문 도구 꼴(추천 없음)은 질문 도구 훅 몫이라 모델이 실어도 보통 결정(추천 필수)이다.
// 버리기는 사본에 한다(인자 값을 고치지 않는다).
func TestCardOfDropsTheDecisionOrigin(t *testing.T) {
	d := &board.DecisionInput{Origin: board.DecisionOriginTool, Question: "q"}
	c := cardOf(d, nil)
	if c == nil || c.Decision == nil || c.Decision.Origin != "" || c.Decision.Question != "q" || d.Origin != board.DecisionOriginTool {
		t.Fatalf("cardOf = %+v (인자 %+v)", c, d)
	}
}
