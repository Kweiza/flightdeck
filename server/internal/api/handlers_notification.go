package api

import (
	"net/http"
	"net/url"
	"strconv"
	"strings"

	"github.com/kweiza/flightdeck/internal/service"
	"github.com/kweiza/flightdeck/internal/store"
)

// 알림 원장의 REST 표면(service 의 notify.go). 셋 다 계정 기기 토큰만 받는다(service.CanUseNotifications - 403 notification_forbidden).
//   - GET  /api/v1/notifications?project&state=unacked|all&limit&before: 주체 계정의 알림 한 쪽(번호 내림, before 는 배타 경계).
//   - GET  /api/v1/notifications/{id}: 하나. 남의 알림 · 없는 알림은 둘 다 404 다.
//   - POST /api/v1/notifications/{id}/ack: 손 확인(어느 기기든 - 계정의 것이다). 이미 확인 · 처리됨이면 unchanged. 본문은 선택이다:
//     {"session_id": 확인한 세션} - 실으면 세션 몫의 쓰기라 그 세션을 연 기기만 한다(403 session_not_yours, 없는 세션 404).
//     싣지 않으면(빈 본문 · {}) 세션 없는 손 확인이다.
// ★ 인가가 멱등 · 본문 · 질의 · 경로 해석보다 먼저다(withNotifyGate - 게이트 바로 뒤의 미들웨어) - 못 쓰는 주체는 늘 403 을 받아
// 400 · 413 · 404 로 무엇도 가늠하지 못한다. 핸들러의 requireNotifications 는 같은 판정의 둘째 방어다.

// withNotifyGate 는 알림 원장의 새 표면(NotifySurface)에 공통 인가(service.CanUseNotifications)를 건다 - 멱등 키 · 본문 상한 · URL ·
// 질의 · 경로 검사보다 먼저다.
func (s *server) withNotifyGate(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if NotifySurface(r.URL.EscapedPath()) && !s.requireNotifications(w, r) {
			return
		}
		next.ServeHTTP(w, r)
	})
}

// NotifySurface 는 요청이 알림 원장의 새 표면인가다: /api/v1/notifications 아래 전부(시도 결과 보고 포함), 기기 SSE /api/v1/stream,
// 기기 API /api/v1/devices/self 아래 전부, 그리고 수신함 /api/v1/inbox(질의와 무관하게 - 깨진 질의의 400 · 옛 인자의 410 이 인가 앞에
// 나가지 않게). 순수 함수다. 기기 목록 · 철회(/api/v1/devices · /api/v1/devices/{id}/revoke)는 알림 표면이 아니다(관리자 · 계정의 기기 관리).
// 경로는 mux 와 같이 이스케이프된 꼴을 마디로 나눠 마디만 푼다(pathSegments).
func NotifySurface(escapedPath string) bool {
	seg := pathSegments(escapedPath)
	switch {
	case len(seg) >= 3 && seg[0] == "api" && seg[1] == "v1" && seg[2] == "notifications":
		return true
	case len(seg) == 3 && seg[0] == "api" && seg[1] == "v1" && seg[2] == "stream":
		return true
	case len(seg) >= 4 && seg[0] == "api" && seg[1] == "v1" && seg[2] == "devices" && seg[3] == "self":
		return true
	case len(seg) == 3 && seg[0] == "api" && seg[1] == "v1" && seg[2] == "inbox":
		return true
	}
	return false
}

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
	// ★ 질의는 엄격히 읽는다(새 수신함과 같은 꼴) - r.URL.Query() 는 깨진 쌍을 말없이 버려, 깨진 project 가 「모든 프로젝트」로, 깨진
	//   before 가 첫 쪽으로 바뀐다. 해석 못 한 질의 · 같은 인자 둘은 400 bad_query 다.
	q, err := url.ParseQuery(r.URL.RawQuery)
	if err != nil {
		s.writeError(w, r, badRequest("bad_query", "질의 문자열을 해석할 수 없다(깨진 퍼센트 인코딩 · ';' 등)", notifyQueryGuide))
		return
	}
	for _, k := range []string{"project", "state", "limit", "before"} {
		if len(q[k]) > 1 {
			s.writeError(w, r, badRequest("bad_query", "질의 인자 "+k+" 가 둘 이상이다", notifyQueryGuide))
			return
		}
	}
	in := service.NotifyListQuery{Project: q.Get("project"), State: q.Get("state")}
	if !s.viewable(w, r, in.Project) {
		return
	}
	limit, ok := s.intQuery(w, r, q, "limit")
	if !ok {
		return
	}
	if in.Before, ok = s.intQuery(w, r, q, "before"); !ok {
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

const notifyQueryGuide = "state=unacked|all, limit 은 1 이상 200 이하, before 는 받은 next 값을 그대로 실어라. 인자마다 한 번, 퍼센트 인코딩해 보내라."

// intQuery 는 해석한 질의 q 의 정수 인자 하나다(없으면 0). 정수가 아니면 400 bad_query 를 쓰고 거짓이다.
func (s *server) intQuery(w http.ResponseWriter, r *http.Request, q url.Values, name string) (int64, bool) {
	raw := strings.TrimSpace(q.Get(name))
	if raw == "" {
		return 0, true
	}
	v, err := strconv.ParseInt(raw, 10, 64)
	if err != nil {
		s.writeError(w, r, badRequest("bad_query", "질의 인자 "+name+" 가 정수가 아니다", notifyQueryGuide))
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
	if !s.viewableAs(w, r, n.Project, &store.NotFoundError{Kind: store.NFNotification, ID: strconv.FormatInt(id, 10)}) {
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
	var body struct {
		SessionID string `json:"session_id"`
		SessionCC string `json:"session_cc"`
	}
	if !s.decodeOptional(w, r, &body) || !s.checkSessionCC(w, r, body.SessionID, body.SessionCC) {
		return
	}
	out, err := s.svc.AckNotification(r.Context(), service.NotifyAckInput{ID: id, SessionID: body.SessionID, SessionCC: body.SessionCC})
	if err != nil {
		s.fail(w, r, err)
		return
	}
	s.writeJSON(w, r, http.StatusOK, out)
}
