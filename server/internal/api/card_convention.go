package api

import (
	"net/http"

	"github.com/kweiza/flightdeck/internal/board"
	"github.com/kweiza/flightdeck/internal/service"
)

// 카드 칸(decision · lines)의 REST 표면이다. 구조화 쓰기는 **전용 경로**로만 받는다(POST /api/v1/items/card · …/{id}/amend/card ·
// …/{id}/finish/card): 이 경로를 모르는 옛 서버에 닿은 쓰기는 404(no_route) = 쓰기 0 이다 - 옛 경로에 칸을 얹으면 옛 서버가 모르는 칸을
// 조용히 버리고 결정 없는 카드를 쓴다(조건부 개정이 전용 경로를 쓴 것과 같은 까닭). 그래서 이 판의 옛 경로도 칸이 오면 버리지 않고
// 400 card_fields_route 로 거절한다.

// cardFieldsOf 는 요청의 두 칸을 묶는다(둘 다 없으면 nil - 칸 없는 쓰기).
func cardFieldsOf(d *board.DecisionInput, l *board.LinesInput) *board.CardFields {
	if d == nil && l == nil {
		return nil
	}
	return &board.CardFields{Decision: d, Lines: l}
}

// refuseCardFieldsRoute 는 옛 경로에 칸이 실린 요청을 거절한다(응답까지 낸다). 거절했으면 true 다.
func (s *server) refuseCardFieldsRoute(w http.ResponseWriter, r *http.Request, card bool, has bool, route string) bool {
	if card || !has {
		return false
	}
	s.writeError(w, r, badRequest("card_fields_route", "decision · lines 칸은 이 경로에서 받지 않는다 - 버리지 않고 거절한다",
		"칸 있는 쓰기는 "+route+" 로 보내라(fd 플러그인을 올리면 클라이언트가 고른다: /fd-update)."))
	return true
}

// classifyCardConvention 은 카드 규약 거절을 400 card_convention 으로 옮긴다. 문구 · 처방 · problems 는 service 가 짓는다(같은 프로세스 MCP 와
// 한 자리) - 메아리는 모두 토큰 꼴을 가리고 제어 문자를 걷은 것이다(CardConventionError.Echoed).
func classifyCardConvention(e *service.CardConventionError) Classified {
	return Classified{Status: http.StatusBadRequest, Code: "card_convention", Message: e.Message(), Guidance: e.Guidance(), Problems: e.Echoed()}
}
