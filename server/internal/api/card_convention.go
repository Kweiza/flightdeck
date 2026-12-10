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

// hasCardFields 는 칸이 실제로 하나라도 있나다(키 없는 `lines: {}` 는 없음 - board.CardFields.Empty).
func hasCardFields(d *board.DecisionInput, l *board.LinesInput) bool {
	cf := cardFieldsOf(d, l)
	return cf != nil && !cf.Empty()
}

// refuseCardFieldsRoute 는 경로와 칸이 안 맞는 요청을 거절한다(응답까지 낸다). 거절했으면 true 다.
//
//   - 옛 경로에 칸: 400 card_fields_route(버리지 않는다).
//   - 전용 경로에 칸 0개: 400 card_fields_missing - 전용 경로는 「칸을 아는 서버만 쓴다」는 약속의 표면이라, 칸이 빠진(오타로 버려진)
//     요청이 결정 없는 카드로 성공하면 그 약속이 깨진다.
func (s *server) refuseCardFieldsRoute(w http.ResponseWriter, r *http.Request, card bool, has bool, route string) bool {
	switch {
	case card && !has:
		s.writeError(w, r, badRequest("card_fields_missing", "이 경로는 decision · lines 칸이 하나 이상 있는 쓰기만 받는다 - 아무것도 쓰지 않았다",
			"칸이 없으면 옛 경로(전용 경로에서 /card 를 뺀 것)로 보내라. 칸을 보냈다면 키 이름을 확인하라(decision · lines, 그 안의 키)."))
		return true
	case !card && has:
		s.writeError(w, r, badRequest("card_fields_route", "decision · lines 칸은 이 경로에서 받지 않는다 - 버리지 않고 거절한다",
			"칸 있는 쓰기는 "+route+" 로 보내라(fd 플러그인을 올리면 클라이언트가 고른다: /fd-update)."))
		return true
	}
	return false
}

// classifyCardConvention 은 카드 규약 거절을 400 card_convention 으로 옮긴다. 문구 · 처방 · problems 는 service 가 짓는다(같은 프로세스 MCP 와
// 한 자리) - 메아리는 모두 토큰 꼴을 가리고 제어 문자를 걷은 것이다(CardConventionError.Echoed).
func classifyCardConvention(e *service.CardConventionError) Classified {
	return Classified{Status: http.StatusBadRequest, Code: "card_convention", Message: e.Message(), Guidance: e.Guidance(), Problems: e.Echoed()}
}
