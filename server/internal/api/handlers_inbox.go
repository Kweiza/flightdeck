package api

import (
	"net/http"
	"strings"

	"github.com/kweiza/flightdeck/internal/store"
)

// 세션이 받는 곳(board/README 「세션에 알림」). 훅이 PUT 으로 적고, 보드가 GET 으로 읽고 죽은 소켓을 DELETE 한다.
//
// ★ 이벤트(publish)를 내지 않는다. 훅이 프롬프트마다 적는 배달 주소라 SSE · 이벤트 표에 실으면 그대로 소음이다.
// ★ 응답 · 로그에 토큰이 없다: 토큰은 원장에 칸이 없고 요청에도 안 실린다(migrations/018).

type inboxRequest struct {
	Socket string `json:"socket"`
	Mode   string `json:"mode"`
	// LaunchRel · Attended 는 받는 곳을 적는 프로세스의 로컬 관측이다(세션 열기의 같은 칸과 같은 꼴 · 같은 생략 규칙). 소켓과 한 Tx 에
	// 덮여 수신처가 다른 세션 행으로 옮겨 갈 때 관측이 함께 간다(store.PutInbox). DELETE 는 안 읽는다. 옛 훅은 안 싣는다.
	LaunchRel *string `json:"launch_rel"`
	Attended  *bool   `json:"attended"`
}

// handlePutInbox 는 세션의 받는 곳을 적는다(있으면 고친다).
func (s *server) handlePutInbox(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	infoFrom(r.Context()).setSession(id)
	var req inboxRequest
	if !s.decode(w, r, &req) {
		return
	}
	out, err := s.svc.PutInbox(r.Context(), id, req.Socket, req.Mode, store.LaunchObs{Rel: req.LaunchRel, Attended: req.Attended})
	if err != nil {
		s.fail(w, r, err)
		return
	}
	s.writeJSON(w, r, http.StatusOK, map[string]any{"inbox": out})
}

// handleDropInbox 는 소켓이 같을 때만 받는 곳을 지운다(보드가 연결이 안 되는 소켓을 봤을 때).
func (s *server) handleDropInbox(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	infoFrom(r.Context()).setSession(id)
	var req inboxRequest
	if !s.decode(w, r, &req) {
		return
	}
	n, err := s.svc.DropInbox(r.Context(), id, req.Socket)
	if err != nil {
		s.fail(w, r, err)
		return
	}
	s.writeJSON(w, r, http.StatusOK, map[string]any{"dropped": n})
}

// handleInbox 는 한 프로젝트 · 한 기계의 받는 곳을 읽는다. legacy 는 옛 등록 하나마다 「cc:띄운 폴더」 값 하나(되풀이,
// 옮겨 가는 동안만).
func (s *server) handleInbox(w http.ResponseWriter, r *http.Request) {
	project, ok := s.requireQuery(w, r, "project", "어느 프로젝트의 세션인지 적어라.")
	if !ok {
		return
	}
	// ★ machine 은 여기서 요구하지 않는다. 기기 토큰이면 기기는 토큰의 것이라 쿼리가 없어도 정해지고(service 의 machineOf), 쿼리가
	//   있어도 자기 신고로 버린다. 기기를 모르는 주체(공용 토큰 · 무인증)만 쿼리가 필요하고, 그 판정은 서비스 한 자리가 한다 -
	//   여기서 먼저 400 을 내면 기기 토큰이 쿼리 없이는 자기 수신함을 못 읽는다.
	machine := strings.TrimSpace(r.URL.Query().Get("machine"))
	var legacy []store.LegacyAsk
	for _, v := range r.URL.Query()["legacy"] {
		// cc 에는 ':' 가 없다(보드가 꼴을 검사한 cc). 폴더가 없는 값(0.46.0 보드의 cc 만 이은 꼴)은 버린다:
		// 폴더 없이 cc 만으로 답하면 남의 프로젝트 초인종이 그 세션에 간다(store.LiveSessionsOf).
		if cc, dir, ok := strings.Cut(v, ":"); ok && cc != "" && dir != "" {
			legacy = append(legacy, store.LegacyAsk{CC: cc, Dir: dir})
		}
	}
	out, err := s.svc.Inbox(r.Context(), project, machine, legacy)
	if err != nil {
		s.fail(w, r, err)
		return
	}
	s.writeJSON(w, r, http.StatusOK, out)
}
