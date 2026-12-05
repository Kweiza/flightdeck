package api

import (
	"net/http"
	"strconv"
	"strings"

	"github.com/kweiza/flightdeck/internal/service"
)

// 알림 원장의 REST 표면(service 의 notify.go). 셋 다 계정 기기 토큰만 받는다(service.CanUseNotifications - 403 notification_forbidden).
//   - GET  /api/v1/notifications?project&state=unacked|all&limit&before: 주체 계정의 알림 한 쪽(번호 내림, before 는 배타 경계).
//   - GET  /api/v1/notifications/{id}: 하나. 남의 알림 · 없는 알림은 둘 다 404 다.
//   - POST /api/v1/notifications/{id}/ack: 손 확인(어느 기기든 - 계정의 것이다). 이미 확인 · 처리됨이면 unchanged.
// ★ 인가가 질의 · 경로 해석보다 먼저다(requireNotifications) - 못 쓰는 주체는 늘 403 을 받아 400 · 404 로 무엇도 가늠하지 못한다.

// requireNotifications 는 알림 표면의 인가다. 거절이면 응답을 쓰고 거짓이다.
func (s *server) requireNotifications(w http.ResponseWriter, r *http.Request) bool {
	if v := service.CanUseNotifications(principal(r)); !v.OK {
		s.fail(w, r, &service.NotificationForbiddenError{Reason: v.Reason})
		return false
	}
	return true
}

func (s *server) handleListNotifications(w http.ResponseWriter, r *http.Request) {
	if !s.requireNotifications(w, r) {
		return
	}
	q := r.URL.Query()
	in := service.NotifyListQuery{Project: q.Get("project"), State: q.Get("state")}
	limit, ok := s.intQuery(w, r, "limit")
	if !ok {
		return
	}
	if in.Before, ok = s.intQuery(w, r, "before"); !ok {
		return
	}
	in.Limit = int(min(max(limit, -1), service.NotifyListMax+1)) // 범위 판정은 서비스가 한다(넘친 값을 접지 않고 거절)
	out, err := s.svc.ListNotifications(r.Context(), in)
	if err != nil {
		s.fail(w, r, err)
		return
	}
	s.writeJSON(w, r, http.StatusOK, out)
}

// intQuery 는 정수 질의 인자 하나다(없으면 0). 정수가 아니면 400 bad_query 를 쓰고 거짓이다.
func (s *server) intQuery(w http.ResponseWriter, r *http.Request, name string) (int64, bool) {
	raw := strings.TrimSpace(r.URL.Query().Get(name))
	if raw == "" {
		return 0, true
	}
	v, err := strconv.ParseInt(raw, 10, 64)
	if err != nil {
		s.writeError(w, r, badRequest("bad_query", "질의 인자 "+name+" 가 정수가 아니다",
			"limit 은 1 이상 200 이하, before 는 받은 next 값을 그대로 실어라."))
		return 0, false
	}
	return v, true
}

// notificationID 는 경로의 알림 번호다. 정수가 아니면 없는 알림과 같은 404 다(번호 꼴로 존재를 가르지 않는다).
func (s *server) notificationID(w http.ResponseWriter, r *http.Request) (int64, bool) {
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil || id <= 0 {
		s.writeError(w, r, Classified{Status: http.StatusNotFound, Code: "not_found", Message: "그런 알림이 없다",
			Guidance: "fd inbox 가 낸 번호(#n)를 그대로 써라."})
		return 0, false
	}
	return id, true
}

func (s *server) handleGetNotification(w http.ResponseWriter, r *http.Request) {
	if !s.requireNotifications(w, r) {
		return
	}
	id, ok := s.notificationID(w, r)
	if !ok {
		return
	}
	n, err := s.svc.GetNotification(r.Context(), id)
	if err != nil {
		s.fail(w, r, err)
		return
	}
	s.writeJSON(w, r, http.StatusOK, map[string]any{"notification": n})
}

func (s *server) handleAckNotification(w http.ResponseWriter, r *http.Request) {
	if !s.requireNotifications(w, r) {
		return
	}
	id, ok := s.notificationID(w, r)
	if !ok {
		return
	}
	out, err := s.svc.AckNotification(r.Context(), id)
	if err != nil {
		s.fail(w, r, err)
		return
	}
	s.writeJSON(w, r, http.StatusOK, out)
}
