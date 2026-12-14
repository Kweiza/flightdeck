package api

import (
	"context"
	"net/http"

	"github.com/kweiza/flightdeck/internal/service"
)

// 보드 답의 전달 보고(service 의 delivery.go). 받을 대화의 훅(분리 자식)이 그 대화의 session · session_cc 로 보낸다.
//   - POST /api/v1/deliveries/{id}/emitted  {"session_id", "session_cc"}: 출력 시도 하나(열린 줄 → emitted). 끝난 줄이면 unchanged.
//   - POST /api/v1/deliveries/{id}/received {"session_id", "session_cc", "receipt"}: 수령(received · 묻기 카드면 같은 Tx 에서 닫고 closed).
//     같은 수령의 되풀이는 unchanged, 덮인 줄은 409 delivery_superseded.
// ★ 대화 증명이 안 서면 403 delivery_forbidden, 없는 줄 · 남의 대화 몫 줄은 둘 다 404 not_found 다. 칸은 원값 그대로 쓴다(다듬지 않는다).
// ★ 멱등은 업무 트랜잭션이 정본이다(replayDelivery - txLedgerRule, 사람 동작 /act 와 같은 꼴): 미들웨어가 넘긴 키 · 지문으로 서비스가 같은
//   트랜잭션에서 인가를 다시 잰 뒤 첫 응답 바이트를 재생하거나, 상태 바꾸기와 함께 응답을 봉인한다. 응답은 서비스가 지은 바이트 그대로다.

// deliveryRequest 는 전달 보고의 본문이다.
type deliveryRequest struct {
	SessionID string `json:"session_id"`
	SessionCC string `json:"session_cc"`
	Receipt   string `json:"receipt"`
}

// 전달 보고의 라우트 패턴이다. 멱등 재생의 재판정(ReplayRule)이 같은 글자로 고른다(TestReplayRuleNamesRegisteredRoutes).
const (
	deliveryEmittedPattern  = "POST /api/v1/deliveries/{id}/emitted"
	deliveryReceivedPattern = "POST /api/v1/deliveries/{id}/received"
)

func (s *server) handleDeliveryEmitted(w http.ResponseWriter, r *http.Request) {
	s.serveDelivery(w, r, s.svc.DeliveryEmitted)
}

func (s *server) handleDeliveryReceived(w http.ResponseWriter, r *http.Request) {
	s.serveDelivery(w, r, s.svc.DeliveryReceived)
}

// serveDelivery 는 두 보고의 같은 몸이다(본문 읽기 → 서비스 → 응답).
func (s *server) serveDelivery(w http.ResponseWriter, r *http.Request,
	call func(context.Context, service.DeliveryInput) (service.TxOutcome[service.DeliveryResult], error)) {
	var body deliveryRequest
	if !s.decode(w, r, &body) {
		return
	}
	key, fp := idemTxCallOf(r.Context())
	out, err := call(r.Context(), service.DeliveryInput{ID: r.PathValue("id"), Session: body.SessionID, SessionCC: body.SessionCC,
		Receipt: body.Receipt, Reporter: reporterCC(r), Idem: service.TxIdem{Key: key, FP: fp, ContentType: contentTypeJSON, TTL: s.idem.ttl, Max: s.idem.max}})
	if err != nil {
		s.fail(w, r, err)
		return
	}
	if out.Replayed {
		w.Header().Set("Idempotency-Replayed", "true")
	}
	s.writeBody(w, r, out.Status, out.ContentType, out.Body)
}
