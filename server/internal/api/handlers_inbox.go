package api

import (
	"encoding/json"
	"net/http"
	"net/url"
	"strings"

	"github.com/kweiza/flightdeck/internal/service"
	"github.com/kweiza/flightdeck/internal/store"
)

// 세션이 받는 곳(board/README 「세션에 알림」). 훅이 PUT 으로 적고, 보드가 GET 으로 읽고 죽은 소켓을 DELETE 한다.
//
// ★ 이벤트(publish)를 내지 않는다. 훅이 프롬프트마다 적는 배달 주소라 SSE · 이벤트 표에 실으면 그대로 소음이다.
// ★ 응답 · 로그에 토큰이 없다: 토큰은 원장에 칸이 없고 요청에도 안 실린다(migrations/018).

type inboxRequest struct {
	Socket string `json:"socket"`
	Mode   string `json:"mode"`
	// LaunchRel · Attended 는 받는 곳을 적는 프로세스의 로컬 관측이고 소켓과 한 Tx 에 적힌다(store.PutInbox - 관측을 쓰는 유일한
	// 자리). LaunchObserved 는 「이 요청이 관측을 실었다」이다: 참이면 빈 칸(칸 없음 · null)은 관측 실패(NULL 로 적힘)이고, 아니면
	// 생략(옛 훅 - 같은 소켓 다시 적기만 있던 값을 둔다)이다. 표지 없이 값만 실은 요청도 관측으로 친다(값이 곧 관측이다). DELETE 는 안
	// 읽는다.
	LaunchObserved bool    `json:"launch_observed"`
	LaunchRel      *string `json:"launch_rel"`
	Attended       *bool   `json:"attended"`
}

// dropInboxRequest 는 지우기 요청이다. SeenAt 은 보드가 읽은 그 행의 seen_at(관측 세대)이고, 실리면 세대까지 같을 때만 지운다
// (store.DropInbox). 생략(옛 보드)만 소켓만 맞댄다 - 원문으로 받아 「칸 없음」과 명시적 null 을 가른다(*string 은 둘 다 nil 이 된다).
type dropInboxRequest struct {
	Socket string          `json:"socket"`
	SeenAt json.RawMessage `json:"seen_at"`
}

// seenAt 은 실린 seen_at 이다. 칸이 없으면 nil(옛 보드). 실렸는데 JSON 글이 아니면(null · 수 · 객체) 빈 글로 넘겨 서비스가 거절한다
// (service.DropInbox - 거절 판정은 그 한 자리다).
func (r dropInboxRequest) seenAt() *string {
	if r.SeenAt == nil {
		return nil
	}
	var v string
	if json.Unmarshal(r.SeenAt, &v) != nil {
		v = ""
	}
	return &v
}

// handlePutInbox 는 세션의 받는 곳을 적는다(있으면 고친다).
func (s *server) handlePutInbox(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	infoFrom(r.Context()).setSession(id)
	var req inboxRequest
	if !s.decode(w, r, &req) {
		return
	}
	obs := store.LaunchObs{Observed: req.LaunchObserved || req.LaunchRel != nil || req.Attended != nil, Rel: req.LaunchRel, Attended: req.Attended}
	out, err := s.svc.PutInbox(r.Context(), id, req.Socket, req.Mode, obs)
	if err != nil {
		s.fail(w, r, err)
		return
	}
	s.writeJSON(w, r, http.StatusOK, map[string]any{"inbox": out})
}

// handleDropInbox 는 소켓(실렸으면 관측 세대까지)이 같을 때만 받는 곳을 지운다(보드가 연결이 안 되는 소켓을 봤을 때).
func (s *server) handleDropInbox(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	infoFrom(r.Context()).setSession(id)
	var req dropInboxRequest
	if !s.decode(w, r, &req) {
		return
	}
	n, err := s.svc.DropInbox(r.Context(), id, req.Socket, req.seenAt())
	if err != nil {
		s.fail(w, r, err)
		return
	}
	s.writeJSON(w, r, http.StatusOK, map[string]any{"dropped": n})
}

// handleInbox 는 한 프로젝트 · 한 기계의 받는 곳을 읽는다. legacy 는 옛 등록 하나마다 「cc:띄운 폴더」 값 하나(되풀이,
// 옮겨 가는 동안만). item 이 실렸으면 그 카드의 받는 세션 사다리다(handleInboxRoute).
//
// ★ 쿼리는 먼저 원문(RawQuery)을 해석한다. r.URL.Query() 는 해석 못 한 쌍(깨진 퍼센트 인코딩 · ';')을 조용히 버리므로, item 값만
// 깨진 요청이 「item 생략」으로 읽혀 카드별 인가 · 검증 대신 옛 전체 응답(route 없는 200 - 새 보드가 옛 서버로 읽는 꼴)을 받는다.
// 해석 실패는 어느 키든 400 bad_query 이고, 해석이 되고 item 키가 없을 때만 옛 길이다.
// ★ item 이 **없으면** 이 함수의 옛 길 그대로다 - 응답 꼴(InboxListing)과 바이트가 item 을 모르던 판과 같다(옛 보드).
func (s *server) handleInbox(w http.ResponseWriter, r *http.Request) {
	query, err := url.ParseQuery(r.URL.RawQuery)
	if err != nil {
		s.writeError(w, r, badRequest("bad_query", "질의 문자열을 해석할 수 없다(깨진 퍼센트 인코딩 · ';' 등)",
			"값을 퍼센트 인코딩해 다시 보내라. 해석 못 한 인자를 빼고 읽지 않는다 - item 이 빠진 전체 읽기로 바뀐다."))
		return
	}
	if query.Has("view") {
		s.handleInboxView(w, r, query)
		return
	}
	project, ok := s.requireQuery(w, r, "project", "어느 프로젝트의 세션인지 적어라.")
	if !ok {
		return
	}
	// ★ machine 은 여기서 요구하지 않는다. 기기 토큰이면 기기는 토큰의 것이라 쿼리가 없어도 정해지고(service 의 machineOf), 쿼리가
	//   있어도 자기 신고로 버린다. 기기를 모르는 주체(공용 토큰 · 무인증)만 쿼리가 필요하고, 그 판정은 서비스 한 자리가 한다 -
	//   여기서 먼저 400 을 내면 기기 토큰이 쿼리 없이는 자기 수신함을 못 읽는다.
	machine := strings.TrimSpace(r.URL.Query().Get("machine")) // 해석이 된 쿼리라 query 와 같다(자기 신고 감사가 이 꼴을 읽는다)
	legacy := legacyAsks(r)
	if query.Has("item") {
		s.handleInboxRoute(w, r, query, machine, legacy)
		return
	}
	out, err := s.svc.Inbox(r.Context(), project, machine, legacy)
	if err != nil {
		s.fail(w, r, err)
		return
	}
	s.writeJSON(w, r, http.StatusOK, out)
}

// legacyAsks 는 쿼리의 옛 등록 물음이다.
func legacyAsks(r *http.Request) []store.LegacyAsk {
	var legacy []store.LegacyAsk
	for _, v := range r.URL.Query()["legacy"] {
		// cc 에는 ':' 가 없다(보드가 꼴을 검사한 cc). 폴더가 없는 값(0.46.0 보드의 cc 만 이은 꼴)은 버린다:
		// 폴더 없이 cc 만으로 답하면 남의 프로젝트 초인종이 그 세션에 간다(store.LiveSessionsOf).
		if cc, dir, ok := strings.Cut(v, ":"); ok && cc != "" && dir != "" {
			legacy = append(legacy, store.LegacyAsk{CC: cc, Dir: dir})
		}
	}
	return legacy
}

// handleInboxRoute 는 카드 하나의 받는 세션 사다리를 읽는다(service.Doorbell). project · item 은 다듬지 않고 정확히 그 값으로 찾는다 -
// (project, item) 정확 일치라, 다듬으면 `P ` 의 카드 X 를 물었는데 `P` 의 X 가 나간다. project 가 한 번 · 앞뒤 공백 없는 값이 아니면
// 400 bad_project, item 이 빈 값 · 공백뿐 · 두 번 이상이면 400 bad_item 이다(생략과 같게 보지 않는다 - 생략은 옛 길이다).
func (s *server) handleInboxRoute(w http.ResponseWriter, r *http.Request, query url.Values, machine string, legacy []store.LegacyAsk) {
	projects := query["project"]
	if len(projects) != 1 || projects[0] == "" || strings.TrimSpace(projects[0]) != projects[0] {
		s.writeError(w, r, badRequest("bad_project", "카드별 읽기의 질의 인자 project 는 앞뒤 공백 없는 값 하나여야 한다",
			"프로젝트 id 를 그대로 한 번 적어라. 카드별 읽기는 값을 다듬지 않는다 - 다듬으면 다른 프로젝트의 같은 이름 카드를 읽는다."))
		return
	}
	items := query["item"]
	if len(items) != 1 || strings.TrimSpace(items[0]) == "" {
		s.writeError(w, r, badRequest("bad_item", "질의 인자 item 은 비지 않은 값 하나여야 한다",
			"카드 하나의 id 를 item 에 한 번 적어라. 카드 없이 그 프로젝트의 받는 곳 전부를 읽으려면 item 을 빼라."))
		return
	}
	out, err := s.svc.Doorbell(r.Context(), service.DoorbellQuery{Project: projects[0], Item: items[0], Machine: machine, Legacy: legacy})
	if err != nil {
		s.fail(w, r, err)
		return
	}
	s.writeJSON(w, r, http.StatusOK, out)
}

// InboxViewNotifications 는 새 수신함(알림 원장)의 명시 표지다(GET /api/v1/inbox?project=P&view=notifications).
//
// ★ 함께 도는 동안의 길 가름: 새 뜻은 이 표지가 있을 때만이다. 표지 없는 요청은 옛 응답(InboxListing · 카드별 사다리) 그대로다 - 기기
// 토큰 + project 만의 옛 조회가 이미 유효한 요청이라 키 있음으로 가르면 옛 보드 · 훅의 응답이 바뀐다. 옛 서버는 view 를 모르고 버려
// InboxListing 을 낸다 - 새 fd 는 그 꼴(version 없음, inbox · legacy 배열)을 보고 옛 판으로 안다. 기본값 전환은 Python 보드를 걷는 판의 몫이다.
const InboxViewNotifications = "notifications"

// handleInboxView 는 표지 있는 수신함 읽기다. 표지가 하나가 아니거나 다른 값이면, 옛 읽기의 인자(machine · item · legacy)와 섞이면 400
// bad_view 다 - 어느 뜻으로 읽을지 짐작하지 않는다.
func (s *server) handleInboxView(w http.ResponseWriter, r *http.Request, query url.Values) {
	if !s.requireNotifications(w, r) { // 게이트(withNotifyGate)가 이미 걸었다 - 같은 판정의 둘째 방어이고, 표지 · 인자 꼴 검사보다 먼저다
		return
	}
	if v := query["view"]; len(v) != 1 || v[0] != InboxViewNotifications {
		s.writeError(w, r, badRequest("bad_view", "view 는 notifications 하나만 받는다",
			"새 수신함은 view=notifications 로 읽는다. 옛 수신함은 view 없이 읽는다."))
		return
	}
	for _, k := range []string{"machine", "item", "legacy"} {
		if query.Has(k) {
			s.writeError(w, r, badRequest("bad_view", "view=notifications 에 옛 수신함 인자 "+k+" 를 섞었다",
				"새 수신함은 project 와 for_cc(부른 대화)만 받는다(받는 계정은 토큰의 계정이다). 옛 읽기는 view 를 빼고 보내라."))
			return
		}
	}
	in := service.InboxQuery{Project: query.Get("project")}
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
	out, err := s.svc.InboxNotify(r.Context(), in)
	if err != nil {
		s.fail(w, r, err)
		return
	}
	s.writeJSON(w, r, http.StatusOK, out)
}
