package api

import (
	"net/http"
	"net/url"
	"strings"

	"github.com/kweiza/flightdeck/internal/service"
)

// 수신함(GET /api/v1/inbox)은 주체 계정의 알림 원장 읽기다(service.InboxNotify). 받는 곳 조회(세션 소켓 · 카드별 받는 세션 사다리)는
// 0.104 에서 걷었다 - 알림은 서버 원장이 짓고 그 계정의 fd agent 가 울린다(board/README 「조정자가 읽는 곳」).
//
// 계약(요청 → 답, 위에서 아래로 먼저 걸린 것):
//   - 알림 표면 인가 거절(계정 없는 주체 등): 403 notification_forbidden. **모든** /api/v1/inbox 요청에 질의 해석보다 먼저다
//     (withNotifyGate · NotifySurface) - 못 쓰는 주체는 400 · 410 으로 무엇도 가늠하지 못한다.
//   - 깨진 질의(퍼센트 인코딩 · ';'): 400 bad_query.
//   - 옛 받는 곳 조회의 인자(item · machine · legacy)가 하나라도 있음(view 와 섞여도): 410 inbox_gone.
//   - view 가 둘 이상이거나 notifications 가 아님: 400 bad_view.
//   - project 가 없음 · 빈 값 · 둘 이상 · 앞뒤 공백: 400 bad_project.
//   - for_cc(부른 대화)가 둘 이상 · 빈 값 · 앞뒤 공백: 400 bad_query. 그 대화가 원장에 없으면 404(service.InboxNotify).
//   - queue 가 hide 하나가 아니거나 for_cc 없이 실림: 400 bad_query. hide 는 클라이언트가 대기열 숨김을 알아듣는다는 표지다(가른 읽기의
//     「받을 세션 없음」 몫을 숨기고 scope.queued 로 센다 - service.InboxQuery.HideQueue).
//   - project=P: 200, view=notifications 를 실은 것과 같은 응답이다. for_cc 가 있으면 그 대화의 몫으로 가른다.
//
// ★ 이벤트(publish)를 내지 않는다. 읽기다.

// InboxViewNotifications 는 수신함의 보기 표지다(GET /api/v1/inbox?project=P&view=notifications). 표지가 없어도 같은 응답이다 - 0.103 까지
// 표지 없는 요청은 옛 받는 곳 목록이었고, 표지는 그 둘을 가르던 이름이다(새 클라이언트는 계속 싣는다 - 옛 서버가 표지를 보고 옛 꼴을 안 낸다).
const InboxViewNotifications = "notifications"

// InboxQueueHide 는 대기열 숨김 표지의 값이다(GET /api/v1/inbox?…&for_cc=…&queue=hide).
const InboxQueueHide = "hide"

// inboxGoneKeys 는 0.103 까지의 받는 곳 조회 인자다. 실리면 410 이다 - 버리고 알림 원장을 읽으면 옛 보드 · 훅이 받는 곳 목록 대신
// 알림 꼴을 받아 「받는 곳 없음」으로 잘못 읽는다.
var inboxGoneKeys = []string{"item", "machine", "legacy"}

// handleInbox 는 수신함을 읽는다.
//
// ★ 쿼리는 원문(RawQuery)을 먼저 해석한다. r.URL.Query() 는 해석 못 한 쌍(깨진 퍼센트 인코딩 · ';')을 조용히 버리므로, 옛 인자만 깨진
// 요청이 410 대신 200 을 받는다. 해석 실패는 어느 키든 400 bad_query 다.
// ★ project 는 다듬지 않는다 - 정확히 그 값으로 찾는다(다듬으면 `P ` 를 물었는데 `P` 의 알림이 나간다).
func (s *server) handleInbox(w http.ResponseWriter, r *http.Request) {
	if !s.requireNotifications(w, r) { // 게이트(withNotifyGate)가 이미 걸었다 - 같은 판정의 둘째 방어이고, 질의 해석보다 먼저다
		return
	}
	query, err := url.ParseQuery(r.URL.RawQuery)
	if err != nil {
		s.writeError(w, r, badRequest("bad_query", "질의 문자열을 해석할 수 없다(깨진 퍼센트 인코딩 · ';' 등)",
			"값을 퍼센트 인코딩해 다시 보내라. 해석 못 한 인자를 빼고 읽지 않는다."))
		return
	}
	for _, k := range inboxGoneKeys {
		if query.Has(k) {
			s.writeError(w, r, Classified{Status: http.StatusGone, Code: "inbox_gone",
				Message:  "받는 곳 조회(질의 인자 " + k + ")는 없어졌다 - 수신함은 계정의 알림 원장이다",
				Guidance: "알림은 서버 원장이 짓고 그 계정의 fd agent 가 세션에 울린다. 읽기는 fd inbox(GET /api/v1/inbox?project=P)다."})
			return
		}
	}
	if v, ok := query["view"]; ok && (len(v) != 1 || v[0] != InboxViewNotifications) {
		s.writeError(w, r, badRequest("bad_view", "view 는 notifications 하나만 받는다",
			"수신함은 view=notifications 로(또는 view 없이) 읽는다."))
		return
	}
	projects := query["project"]
	if len(projects) != 1 || projects[0] == "" || strings.TrimSpace(projects[0]) != projects[0] {
		s.writeError(w, r, badRequest("bad_project", "질의 인자 project 는 앞뒤 공백 없는 값 하나여야 한다",
			"프로젝트 id 를 그대로 한 번 적어라. 수신함은 값을 다듬지 않는다."))
		return
	}
	if !s.viewable(w, r, projects[0]) {
		return
	}
	in := service.InboxQuery{Project: projects[0]}
	if query.Has("for_cc") {
		// ★ 부른 대화(for_cc)는 원값 그대로다 - 두 번 · 빈 값 · 앞뒤 공백은 400(다듬으면 다른 대화의 몫을 읽는다). 기계는 토큰의 기계다.
		cc := query["for_cc"]
		if len(cc) != 1 || cc[0] == "" || strings.TrimSpace(cc[0]) != cc[0] {
			s.writeError(w, r, badRequest("bad_query", "질의 인자 for_cc 는 앞뒤 공백 없는 값 하나여야 한다",
				"부른 대화의 cc(세션 환경의 대화 id)를 그대로 한 번 적어라. 가르지 않고 읽으려면 for_cc 를 빼라."))
			return
		}
		in.ForCC = cc[0]
	}
	if query.Has("queue") {
		// ★ 숨김은 표지를 밝힌 요청에만 켠다 - 모르는 값 · 두 번 · 가르지 않은 읽기(for_cc 없음)에 실린 표지는 400 이다(말없이 무시하면 숨김을
		//   기대한 클라이언트가 묶음을 모르고 읽는다).
		if v := query["queue"]; len(v) != 1 || v[0] != InboxQueueHide || in.ForCC == "" {
			s.writeError(w, r, badRequest("bad_query", "질의 인자 queue 는 hide 하나이고 for_cc 와 함께만 싣는다",
				"대기열(받을 세션 없음) 카드를 숨기려면 부른 대화(for_cc)와 queue=hide 를 함께 적어라. 묶음으로 받으려면 queue 를 빼라."))
			return
		}
		in.HideQueue = true
	}
	out, err := s.svc.InboxNotify(r.Context(), in)
	if err != nil {
		s.fail(w, r, err)
		return
	}
	s.writeJSON(w, r, http.StatusOK, out)
}
