package api

import (
	"net/http"
	"net/url"
	"strings"

	"github.com/kweiza/flightdeck/internal/service"
)

// 물은 세션 넘기기의 두 경로(DESIGN 「넘기기와 대기열」) - 스크립트 · 다른 클라이언트의 REST 와 서버 보드의 화면 쓰기가 같은 처리
// (serveHandoff)와 같은 서비스(service.Handoff)를 지난다. 두 경로 모두 업무 트랜잭션 멱등(replayHandoff - txLedgerRule)이고 기록은 보드
// 이름 공간이다(BoardIdemKey).

// 넘기기 · 넘길 후보 경로다.
const (
	handoffPath     = "/api/v1/handoffs"
	uiHandoffPath   = "/ui/handoff"
	receiversPath   = "/api/v1/receivers"
	uiReceiversPath = "/ui/receivers.json"
)

// 멱등 재생의 재판정(ReplayRule)이 고르는 넘기기 패턴이다. 등록 글자(routes)와 같아야 한다(TestReplayRuleNamesRegisteredRoutes).
const (
	handoffPattern   = "POST " + handoffPath
	uiHandoffPattern = "POST " + uiHandoffPath
)

// handoffRequest 는 두 경로의 본문이다: 받을 대상(세션 행 id · 화면이 그린 cc)과 넘길 카드들(기대 차례 · 세대 · 풀 쥠).
type handoffRequest struct {
	To    service.HandoffTo     `json:"to"`
	Cards []service.HandoffCard `json:"cards"`
}

// serveHandoff 는 넘기기 하나다. 본문 크기 상한은 파싱 앞(decode), 요청 꼴은 서비스의 Tx 앞(400)이다.
func (s *server) serveHandoff(w http.ResponseWriter, r *http.Request) {
	var req handoffRequest
	if !s.decode(w, r, &req) {
		return
	}
	out, err := s.svc.Handoff(r.Context(), service.HandoffInput{To: req.To, Cards: req.Cards, Idem: s.uiTxIdem(r, BoardIdemKey)})
	writeTxOutcome(s, w, r, out, err)
}

// receiversGuide 는 넘길 후보 읽기의 질의 처방이다.
const receiversGuide = "예: ?project=<프로젝트>&item=<카드 id> - 값은 퍼센트 인코딩하고 키마다 하나만 적는다."

// serveReceivers 는 카드 하나의 넘길 후보 읽기다(GET /api/v1/receivers · /ui/receivers.json - 같은 처리 · 같은 서비스 service.Receivers). 질의
// 원문을 먼저 해석한다: 깨진 쌍 · 되풀이 · 빈 값은 400 이다(해석 못 한 인자를 빼고 다른 카드를 읽지 않는다). 없는 카드는 404 다.
func (s *server) serveReceivers(w http.ResponseWriter, r *http.Request) {
	q, err := url.ParseQuery(r.URL.RawQuery)
	if err != nil {
		s.writeError(w, r, badRequest("bad_query", "질의 문자열을 해석할 수 없다(깨진 퍼센트 인코딩 · ';' 등)", receiversGuide))
		return
	}
	var args [2]string
	for i, k := range []string{"project", "item"} {
		vals := q[k]
		switch {
		case len(vals) > 1:
			s.writeError(w, r, badRequest("bad_query", "질의 인자 "+k+" 가 둘 이상이다", receiversGuide))
			return
		case len(vals) == 0 || strings.TrimSpace(vals[0]) == "":
			s.writeError(w, r, badRequest("missing_"+k, "질의 인자 "+k+" 가 없다", receiversGuide))
			return
		}
		args[i] = vals[0]
	}
	if !s.viewable(w, r, args[0]) {
		return
	}
	view, err := s.svc.Receivers(r.Context(), args[0], args[1])
	if err != nil {
		s.fail(w, r, err)
		return
	}
	s.writeJSON(w, r, http.StatusOK, view)
}
