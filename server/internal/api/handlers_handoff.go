package api

import (
	"net/http"

	"github.com/kweiza/flightdeck/internal/service"
)

// 물은 세션 넘기기의 두 경로(DESIGN 「넘기기와 대기열」) - 스크립트 · 다른 클라이언트의 REST 와 서버 보드의 화면 쓰기가 같은 처리
// (serveHandoff)와 같은 서비스(service.Handoff)를 지난다. 두 경로 모두 업무 트랜잭션 멱등(replayHandoff - txLedgerRule)이고 기록은 보드
// 이름 공간이다(BoardIdemKey).

// 넘기기 경로다.
const (
	handoffPath   = "/api/v1/handoffs"
	uiHandoffPath = "/ui/handoff"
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
