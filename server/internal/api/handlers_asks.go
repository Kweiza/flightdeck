package api

import (
	"net/http"
	"net/url"
	"strings"

	"github.com/kweiza/flightdeck/internal/service"
)

// 옛 대화 몫 물음(GET /api/v1/asks?for_cc=<옛 cc>) - SessionStart(clear) 훅이 「이 창의 /clear 전 대화가 물은 카드」를 세는 읽기다
// (service.PastAsks).
//
// 계약(요청 → 답, 위에서 아래로 먼저 걸린 것):
//   - 깨진 질의(퍼센트 인코딩 · ';'): 400 bad_query. r.URL.Query() 는 깨진 쌍을 조용히 버려 for_cc 를 「생략」으로 바꾼다.
//   - for_cc 가 없음 · 둘 이상 · 빈 값 · 앞뒤 공백: 400 bad_query(다듬으면 다른 대화의 몫을 읽는다).
//   - 기기 토큰이 아님: 200 {for_cc: refused, refused: no_device}. 그 기계의 대화가 아님(다른 기계 · 원장에 없음): 200 {for_cc: refused,
//     refused: unproven} - 둘을 가르지 않는다.
//   - 그 밖: 200 {for_cc: ok, projects: [{project, cards}], truncated} - 배너가 쓰는 수뿐이다(카드 내용은 싣지 않는다).
//
// ★ 읽기다. 세션 · 항목 · 이벤트를 쓰지 않는다. 옛 서버에는 이 경로가 없다(404 no_route) - 훅은 그때 배너를 안 낸다.
func (s *server) handlePastAsks(w http.ResponseWriter, r *http.Request) {
	query, err := url.ParseQuery(r.URL.RawQuery)
	if err != nil {
		s.writeError(w, r, badRequest("bad_query", "질의 문자열을 해석할 수 없다(깨진 퍼센트 인코딩 · ';' 등)",
			"값을 퍼센트 인코딩해 다시 보내라. 해석 못 한 인자를 빼고 읽지 않는다."))
		return
	}
	cc := query["for_cc"]
	if len(cc) != 1 || cc[0] == "" || strings.TrimSpace(cc[0]) != cc[0] {
		s.writeError(w, r, badRequest("bad_query", "질의 인자 for_cc 는 앞뒤 공백 없는 값 하나여야 한다",
			"옛 대화의 cc 를 그대로 한 번 적어라."))
		return
	}
	out, err := s.svc.PastAsks(r.Context(), cc[0])
	if err != nil {
		s.fail(w, r, err)
		return
	}
	out.Projects = visibleOnly(r, out.Projects, func(p service.PastAskProject) string { return p.Project })
	s.writeJSON(w, r, http.StatusOK, out)
}
