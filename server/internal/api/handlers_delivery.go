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

// deliveryRequest 는 전달 보고의 본문이다.
type deliveryRequest struct {
	SessionID string `json:"session_id"`
	SessionCC string `json:"session_cc"`
	Receipt   string `json:"receipt"`
}

func (s *server) handleDeliveryEmitted(w http.ResponseWriter, r *http.Request) {
	s.serveDelivery(w, r, s.svc.DeliveryEmitted)
}

func (s *server) handleDeliveryReceived(w http.ResponseWriter, r *http.Request) {
	s.serveDelivery(w, r, s.svc.DeliveryReceived)
}

// serveDelivery 는 두 보고의 같은 몸이다(본문 읽기 → 서비스 → 응답).
func (s *server) serveDelivery(w http.ResponseWriter, r *http.Request,
	call func(context.Context, service.DeliveryInput) (service.DeliveryResult, error)) {
	var body deliveryRequest
	if !s.decode(w, r, &body) {
		return
	}
	out, err := call(r.Context(), service.DeliveryInput{ID: r.PathValue("id"), Session: body.SessionID, SessionCC: body.SessionCC,
		Receipt: body.Receipt})
	if err != nil {
		s.fail(w, r, err)
		return
	}
	s.writeJSON(w, r, http.StatusOK, out)
}
