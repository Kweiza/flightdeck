package api

import (
	"fmt"
	"net/http"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/kweiza/flightdeck/internal/model"
	"github.com/kweiza/flightdeck/internal/service"
	"github.com/kweiza/flightdeck/internal/store"
)

// 세션 표면 — D 계층(파생).
//
// ★ 이 파일의 요청 타입 어디에도 branch·head·sha·updated 필드가 **없다**.
// 설계 §5 의 "쓰기 API 에서 삭제된 필드" 목록이 곧 이 부재다 —
// 검사가 아니라 부재로 강제한다. 우회할 필드가 없으면 검사할 것도 우회할 것도 없다.

type openSessionRequest struct {
	Project     string `json:"project"`
	ProjectPath string `json:"project_path"`
	// Fingerprint 는 기기가 그 저장소에서 읽은 루트 커밋이다 - 등록 요청(POST /api/v1/projects)의 fingerprint 와 같은 이름 · 꼴이다.
	// 있는 프로젝트의 지문과 맞대고(service.OpenSessionInput.Roots), 옛 클라이언트는 안 싣는다.
	Fingerprint   []string `json:"fingerprint"`
	DefaultBranch string   `json:"default_branch"`
	MachineID     string   `json:"machine_id"`
	Hostname      string   `json:"hostname" nul:"text"`
	Worktree      string   `json:"worktree"`
	CCSessionID   string   `json:"cc_session_id"`
	Label         string   `json:"label" nul:"text"`
	// ★ 옛 클라이언트는 이 필드를 안 싣는다 — 그때 빈 문자열이고 「미상」이다.
	// 없는 것을 claude 로 접지 않는 규율이 여기서도 그대로다.
	Harness string `json:"harness"`
	// LaunchRel · Attended 는 띄운 자리 · 사람이 연 세션인가의 로컬 관측이다(증분 026). 세션 열기는 세션 행에 **저장하지 않는다** -
	// LaunchRel 은 응답의 launch(배너 갈래) 계산에, Attended 는 띄움 기록(증분 030)에만 쓴다. 세션 행의 두 칸은 0.104 에서 쓰는 자리(옛 받는
	// 곳 적기)를 걷어 굳은 값이고, 사다리의 관측은 fd agent 가 올리는 기기 세션 관측이다. 경로 좌표라 자유 글 표지가
	// 없다 - NUL · 깨진 UTF-8 은 풀기가 400 으로 거절하고, 경로 의미 검사에 걸리면 서비스가 생략으로 접는다.
	LaunchRel *string `json:"launch_rel"`
	Attended  *bool   `json:"attended"`
	// Launched 는 이 열기가 띄움(SessionStart 훅)이라는 표시다 - 사람 손 판정(attended)과 따로 싣는다(service.OpenSessionInput.Launched).
	// 옛 클라이언트는 안 싣는다 - 그때는 attended 를 실은 열기만 띄움이다.
	Launched bool `json:"launched"`
	// Window · WindowCred 는 띄운 창의 식별과 그 창의 증표다(증분 046 - 띄움인 기기 토큰 열기에서만 쓴다). 옛 클라이언트는 안 싣는다 - 그
	// 띄움은 창을 증명하지 못한 방문으로 적힌다. 꼴이 틀려도 거절하지 않는다(서비스가 증명 못 한 띄움으로 접는다).
	Window     string `json:"window"`
	WindowCred string `json:"window_cred"`
}

// ClientTimeoutHeader 는 클라이언트가 이 요청에 건 HTTP 기한(밀리초 정수)을 싣는 요청 머리다. fd CLI 가 모든 요청에 싣고, 서버는
// 세션 열기의 부가 표시(배너 갈래)와 pick(추천 · 선점)의 판정 자리 git 하위 기한에만 쓴다(clientDeadlineOf) - 본 응답이 클라이언트 기한
// 안에 돌아가게.
const ClientTimeoutHeader = "FD-Client-Timeout-Ms"

// ReporterCCHeader 는 이 요청을 보낸 실행의 대화(cc)를 싣는 요청 머리다. fd 정산 자식이 전달 보고 · 채팅 답 · 대화 표지에 싣는다(그 자식을
// 띄운 훅 입력의 cc - 대화 없는 기기 훑기는 안 싣는다). 서버는 그것이 쓰기의 대화와 같을 때만 그 쓰기를 떠난 뒤 쓰기로 센다
// (service.reportedBySelf). 본문이 아니라 머리인 까닭: 같은 기록을 다른 실행(그 대화의 자식 · 기기 훑기)이 같은 멱등 키 · 같은 본문 바이트로
// 다시 보낸다 - 멱등 지문은 본문을 덮으므로 본문에 실으면 다른 실행의 재시도가 idempotency_conflict 가 되거나, 처음 실행의 대화를 그대로
// 실어 거짓으로 센다. 재생은 쓰기를 다시 하지 않으므로 머리가 달라도 셈은 처음 처리 하나다.
const ReporterCCHeader = "Fd-Reporter-Cc"

// reporterCC 는 요청의 ReporterCCHeader 값이다. 세션 행 cc 상한을 넘으면 빈 글이다(모름 - 세지 않는 쪽). 꼴은 따로 재지 않는다 - 쓰는
// 자리는 쓰기의 대화(검증된 cc)와 글자 그대로 같은가만 본다(공백 · 다른 꼴은 같지 않아 안 센다).
func reporterCC(r *http.Request) string {
	if v := r.Header.Get(ReporterCCHeader); len(v) <= store.SessionCCMaxBytes {
		return v
	}
	return ""
}

// clientTimeoutMax 는 ClientTimeoutHeader 로 받는 값의 상한이다. 넘으면 꼴이 틀린 값으로 친다.
const clientTimeoutMax = time.Hour

// ParseClientTimeout 은 ClientTimeoutHeader 값을 기한으로 읽는다. 순수 함수다. 10진 숫자만(부호 · 공백 · 단위 없음), 1 이상
// clientTimeoutMax 이하일 때만 ok 다 - 없거나 꼴이 틀리면 ok 가 거짓이고, 부르는 자리는 지금 규칙(하위 기한 1초)으로 간다.
func ParseClientTimeout(v string) (time.Duration, bool) {
	if v == "" || len(v) > 10 || strings.Trim(v, "0123456789") != "" {
		return 0, false
	}
	ms, err := strconv.ParseInt(v, 10, 64)
	if err != nil || ms < 1 || time.Duration(ms)*time.Millisecond > clientTimeoutMax {
		return 0, false
	}
	return time.Duration(ms) * time.Millisecond, true
}

// clientDeadlineOf 는 요청의 클라이언트 기한이다(ClientTimeoutHeader - 없거나 꼴이 틀리면 0값, 모름). 요청이 핸들러에 닿은 때부터 잰다:
// 핸들러 첫머리에서 부른다(본문 풀기 · 서비스 호출에 쓴 시간도 그 기한을 먹는다).
func clientDeadlineOf(r *http.Request) time.Time {
	if d, ok := ParseClientTimeout(r.Header.Get(ClientTimeoutHeader)); ok {
		return time.Now().Add(d)
	}
	return time.Time{}
}

// handleOpenSession 은 세션을 열거나(신규) 그대로 돌려준다(재개).
func (s *server) handleOpenSession(w http.ResponseWriter, r *http.Request) {
	clientDeadline := clientDeadlineOf(r)
	var req openSessionRequest
	if !s.decode(w, r, &req) {
		return
	}
	res, err := s.svc.OpenSession(r.Context(), service.OpenSessionInput{
		Project:        req.Project,
		ProjectPath:    req.ProjectPath,
		Roots:          req.Fingerprint,
		DefaultBranch:  req.DefaultBranch,
		MachineID:      req.MachineID,
		Hostname:       req.Hostname,
		Worktree:       req.Worktree,
		CCSessionID:    req.CCSessionID,
		Label:          req.Label,
		Harness:        req.Harness,
		LaunchRel:      req.LaunchRel,
		Attended:       req.Attended,
		Launched:       req.Launched,
		Window:         req.Window,
		WindowCred:     req.WindowCred,
		ClientDeadline: clientDeadline,
	})
	if err != nil {
		s.fail(w, r, err)
		return
	}
	infoFrom(r.Context()).setSession(res.Session.ID)
	s.publish(r, "session.open", res.Project.ID, res.Session.ID, map[string]any{
		"created": res.Created, "label": clip(res.Session.Label, 120),
	})
	status := http.StatusOK
	if res.Created {
		status = http.StatusCreated
	}
	s.writeJSON(w, r, status, res)
}

// handleFindSession 은 3중키로 세션을 찾는다. **만들지 않는다.**
//
// 이 자리가 없어서 복구 갈래가 upsert 를 조회로 쓰고 있었고, 그것이 빈 카드를 낳았다.
// ★ **id 가 오면 좌표 해석을 아예 끈다.** 이 갈래를 새 라우트로 가르지 않은 이유는
// 대체재다(설계 §6 이 `POST /footprints` 를 지우고 `/workspaces` 를 남긴 그 기준) —
// 여기가 이미 "세션 하나를 찾는다"는 표면이고, 갈리는 것은 **무엇으로 지목하느냐**뿐이다.
// cc 축은 rekey 를 못 견디므로(service.SessionByID 주석) id 축이 그 대체가 아니라 짝이다.
func (s *server) handleFindSession(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	if id := strings.TrimSpace(q.Get("id")); id != "" {
		sess, claims, err := s.svc.SessionByID(r.Context(), id)
		if err != nil {
			s.fail(w, r, err) // 없으면 notFound 가 404 로 나간다
			return
		}
		if !s.viewableAs(w, r, sess.Project, &store.NotFoundError{Kind: store.NFSession, ID: id}) {
			return
		}
		infoFrom(r.Context()).setSession(sess.ID)
		// ★ claims 에 omitempty 를 **안 붙인다.** 붙이면 "선점 0건"과 "이 서버는 선점을
		// 안 센다"가 같은 응답이 되고, 그 둘을 구분 못 하는 클라이언트는 낡은 서버를 만난 날
		// 선점을 든 카드를 조용히 닫는다. 빈 배열은 **센 결과**다.
		if claims == nil {
			claims = []string{}
		}
		s.writeJSON(w, r, http.StatusOK, map[string]any{"session": sess, "claims": claims})
		return
	}
	sess, err := s.svc.FindSession(r.Context(),
		strings.TrimSpace(q.Get("machine")),
		strings.TrimSpace(q.Get("worktree")),
		strings.TrimSpace(q.Get("cc")))
	if err != nil {
		s.fail(w, r, err) // 없으면 notFound 가 404 로 나간다
		return
	}
	if !s.viewableAs(w, r, sess.Project, &store.NotFoundError{Kind: store.NFSession, Note: "3중키에 해당하는"}) {
		return
	}
	infoFrom(r.Context()).setSession(sess.ID)
	s.writeJSON(w, r, http.StatusOK, map[string]any{"session": sess})
}

type patchSessionRequest struct {
	State string `json:"state"`
	Why   string `json:"why" nul:"text"`
}

// handlePatchSession 은 세션 상태를 바꾼다.
//
// active 는 파생이라 여기서 못 쓴다 — 그 판정은 store.ValidateSessionState 가 하고
// 이 계층은 흉내 내지 않는다(흉내 내면 두 벌이 되고 두 벌은 표류한다).
func (s *server) handlePatchSession(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	infoFrom(r.Context()).setSession(id)
	var req patchSessionRequest
	if !s.decode(w, r, &req) {
		return
	}
	if err := s.svc.SetState(r.Context(), id, model.SessionState(req.State), req.Why); err != nil {
		s.fail(w, r, err)
		return
	}
	s.respondSessionState(w, r, id, req.State, true)
}

type closeIdleRequest struct {
	Why string `json:"why" nul:"text"`
	// SessionCC 는 그 종료 훅이 본 끝난 대화다(선택 - 비면 옛 클라이언트, 대조 없음). 서버는 잠금 안에서 카드 행의 지금 cc 와 맞대 다르면 닫지
	// 않는다(409 session_conversation_moved). 옛 서버는 이 칸을 버린다(대조 없이 지금대로 닫는다).
	SessionCC string `json:"session_cc"`
}

// handleCloseIdle 은 카드를 아무것도 안 들었을 때만 닫는다(service.CloseIdle - 보유물 셈과 닫기가 한 쓰기 잠금 안). /clear 의 SessionEnd 훅이
// 부른다. 전용 경로라 옛 서버에서는 404 다 - 옛 서버가 모르는 조건 칸을 버리고 조건 없이 닫는 길이 없다.
func (s *server) handleCloseIdle(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	infoFrom(r.Context()).setSession(id)
	var req closeIdleRequest
	if !s.decode(w, r, &req) {
		return
	}
	if strings.TrimSpace(req.SessionCC) != req.SessionCC {
		s.writeError(w, r, badRequest("bad_session_cc", "session_cc 는 앞뒤 공백 없는 값이다", "종료 훅이 본 대화 id 를 그대로 싣는다."))
		return
	}
	changed, err := s.svc.CloseIdle(r.Context(), id, req.SessionCC, req.Why)
	if err != nil {
		s.fail(w, r, err)
		return
	}
	// 이미 닫혀 있었으면(쓰기 0) 상태 알림을 다시 내지 않는다 - 같은 /clear 의 SessionEnd 가 두 번 와도 SSE 는 한 번이다.
	s.respondSessionState(w, r, id, string(model.SessionDone), changed)
}

// respondSessionState 는 상태를 바꾼 뒤의 응답이다(PATCH · close-idle 공통) - 바뀐 행을 다시 읽어 낸다. notify 면 바뀜을 SSE 로 알린다
// (원장에 쓴 바뀜이 없으면 거짓 - close-idle 의 이미 닫힌 카드).
func (s *server) respondSessionState(w http.ResponseWriter, r *http.Request, id, state string, notify bool) {
	// ★ **못 읽어도 5xx 를 내지 않는다**(DESIGN §5「쓰기 뒤 조회가 실패하면」). 상태 변경은
	// 부른 쪽의 쓰기(SetState · CloseIdle)에서 이미 원장에 남았다 — 여기서 실패로 응답하면 호출자는 안 바뀐 줄 알고
	// 다시 부르고, SSE 알림도 안 나가 다른 세션이 그 변경을 영영 못 본다.
	// 바로 아래 handleSignal 이 **같은 조회를 같은 자리에서** 무르게 하고 그 근거까지 적어
	// 뒀다 — 한 파일 안에 정반대의 실패 정책 둘이 있던 자리다.
	//
	// ★ 응답은 **아는 사실만** 낸다. 세션 행 전체를 못 읽었으므로 id·state 만 채우고,
	// 그것이 부분 응답이라는 사실을 partial 로 말한다 — 빈 세션 객체를 내면 "필드가 전부
	// 빈 세션"이라는 없는 사실을 만든다.
	sess, err := s.st.GetSession(r.Context(), id)
	if err != nil {
		s.log.WarnContext(r.Context(), "세션 상태 변경 뒤 조회 실패 — 변경은 원장에 남았다",
			"session_id", clip(id, 64), "state", clip(state, 32), "error", err.Error())
		if notify {
			s.publish(r, "session.state", "", id, map[string]any{"state": state})
		}
		s.writeJSON(w, r, http.StatusOK, map[string]any{
			"session": map[string]any{"id": id, "state": state},
			"partial": "세션 행을 못 읽었다 — 상태 변경은 원장에 남았다. 이 응답의 session 은 " +
				"요청으로 아는 두 값뿐이다",
		})
		return
	}
	if notify {
		s.publish(r, "session.state", sess.Project, id, map[string]any{"state": state})
	}
	s.writeJSON(w, r, http.StatusOK, map[string]any{"session": sess})
}

type rekeyRequest struct {
	CCSessionID string `json:"cc_session_id"`
}

// handleRekey 는 아무것도 안 든 카드의 cc 를 옮긴다(service.Rekey - 무언가 든 카드는 409 rekey_holds_work).
//
// ★ 지금 훅은 이걸 부르지 않는다(/clear 는 언제나 새 카드다). 남은 호출자는 옛 linux 훅이고, 옛 클라이언트 호환으로 남는다.
func (s *server) handleRekey(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	infoFrom(r.Context()).setSession(id)
	var req rekeyRequest
	if !s.decode(w, r, &req) {
		return
	}
	out, err := s.svc.Rekey(r.Context(), id, req.CCSessionID)
	if err != nil {
		s.fail(w, r, err)
		return
	}
	s.publish(r, "session.rekey", out.Project, out.ID, map[string]any{"cc_session_id": out.CCSessionID})
	s.writeJSON(w, r, http.StatusOK, out)
}

type signalRequest struct {
	Kind  string   `json:"kind"`
	Paths []string `json:"paths"`
	// Head · Seq 는 prompt 신호의 사람 프롬프트 앞부분과 그 대화의 접수 순번이다(service.PromptHead - 능력 표지 chat_answers). 비면 신호만이다.
	Head string `json:"prompt_head" nul:"text"`
	Seq  int64  `json:"seq"`
	// Mark 는 대화 표지 kind(ask_mark · unlinked · human - service.IsMarkKind)의 몸이다. 표지 kind 면 반드시 싣고, 신호 kind 면 싣지 않는다.
	Mark *markRequest `json:"mark"`
	// SessionCC 는 신호를 낸 대화다(MCP 의 도구 호출 신호 - 그 호출이 시작 때 확정한 대화). 비면 카드 행의 지금 cc 다(훅 · 옛 클라이언트).
	// 대화 관측 · 방문 쪽 기록만 이 대화로 적는다(service.BeatPrompt). 옛 서버는 이 칸을 버린다.
	SessionCC string `json:"session_cc"`
}

// markRequest 는 대화 표지 하나다(service.SessionMarkInput - 꼴 검사는 서비스의 checkSessionMark). 글은 text(질문 · 프롬프트 앞부분),
// 사람 손 판정의 근거 낱말은 basis 다 - 관측 · 행위자 칸 이름(head · via)을 쓰기 본문에 두지 않는다(actor_field_audit_test).
type markRequest struct {
	CC      string `json:"cc"`
	Seq     int64  `json:"seq"`
	Shape   string `json:"shape"`
	Text    string `json:"text" nul:"text"`
	Why     string `json:"why"`
	Verdict string `json:"verdict"`
	Basis   string `json:"basis"`
}

// handleSignal 은 생존 신호 하나와(있으면) 미커밋 발자국을 기록한다.
//
// 신호는 **사실**이지 판정이 아니다. 넷을 나란히 쌓고 합치지 않는다.
func (s *server) handleSignal(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	infoFrom(r.Context()).setSession(id)
	var req signalRequest
	if !s.decode(w, r, &req) {
		return
	}
	if service.IsMarkKind(req.Kind) || req.Mark != nil {
		s.serveMark(w, r, id, req)
		return
	}
	var head *service.PromptHead
	if req.Head != "" || req.Seq != 0 {
		head = &service.PromptHead{Seq: req.Seq, Head: req.Head}
	}
	if !s.checkSessionCC(w, r, id, req.SessionCC) {
		return
	}
	if err := s.svc.BeatPrompt(r.Context(), id, req.SessionCC, model.SignalKind(req.Kind), req.Paths, head); err != nil {
		s.fail(w, r, err)
		return
	}
	project := ""
	if sess, err := s.st.GetSession(r.Context(), id); err == nil {
		project = sess.Project
	} else {
		// 신호는 이미 기록됐다. 프로젝트를 못 읽은 것은 알림의 라우팅에만 영향을 준다.
		s.log.WarnContext(r.Context(), "신호 기록 뒤 세션 조회 실패",
			"session_id", clip(id, 64), "error", err.Error())
	}
	s.publish(r, "session.signal", project, id, map[string]any{
		"kind": clip(req.Kind, 32), "count": len(req.Paths),
	})
	s.writeJSON(w, r, http.StatusAccepted, map[string]any{
		"session_id": id, "kind": req.Kind, "count": len(req.Paths),
	})
}

// serveMark 는 신호 길의 대화 표지 갈래다: 표지 kind 와 그 몸(mark)이 짝으로 와야 하고, 신호 칸(paths · prompt_head · seq)은 싣지 않는다.
// 신호 시각은 안 건드린다(service.RecordSessionMark). 표지 사건은 원장 행이고 SSE 알림은 세션 신호와 같은 이름(session.signal)이다.
func (s *server) serveMark(w http.ResponseWriter, r *http.Request, id string, req signalRequest) {
	if !service.IsMarkKind(req.Kind) || req.Mark == nil || len(req.Paths) > 0 || req.Head != "" || req.Seq != 0 {
		s.writeError(w, r, badRequest(service.CodeBadMark, "대화 표지는 표지 kind(ask_mark · unlinked · human)와 mark 를 짝으로 싣고 신호 칸은 싣지 않는다",
			"표지면 kind 와 mark 만, 신호면 mark 없이 보내라."))
		return
	}
	m := req.Mark
	err := s.svc.RecordSessionMark(r.Context(), id, service.SessionMarkInput{Kind: req.Kind, CC: m.CC, Seq: m.Seq, Shape: m.Shape, Head: m.Text,
		Why: m.Why, Verdict: m.Verdict, Via: m.Basis, Reporter: reporterCC(r)})
	if err != nil {
		s.fail(w, r, err)
		return
	}
	project := ""
	if sess, err := s.st.GetSession(r.Context(), id); err == nil {
		project = sess.Project
	}
	s.publish(r, "session.signal", project, id, map[string]any{"kind": req.Kind, "count": 0})
	s.writeJSON(w, r, http.StatusAccepted, map[string]any{"session_id": id, "kind": req.Kind})
}

type workspaceRequest struct {
	Project   string `json:"project"`
	Path      string `json:"path"`
	IsPrimary bool   `json:"is_primary"`
}

// ValidateWorkspacePath 는 작업 트리 경로가 성립하는지 본다. 순수 함수다.
//
// 절대경로가 아니면 거절한다 — 서버와 세션이 서로 다른 곳을 가리키게 되고,
// 그러면 경로 겹침 축이 조용히 죽는다(상대경로는 아무것과도 안 겹친다).
func ValidateWorkspacePath(p string) error {
	q := strings.TrimSpace(p)
	switch {
	case q == "":
		return fmt.Errorf("작업 트리 경로가 비었다")
	case !filepath.IsAbs(q):
		return fmt.Errorf("작업 트리 경로 %q 가 절대경로가 아니다", clip(q, 200))
	}
	return nil
}

// handleWorkspace 는 세션에 작업 트리를 하나 더 붙인다.
//
// 한 세션이 코드 레포와 문서 레포를 함께 만지는 실무가 있다 — 단수 project 필드로는
// 담기지 않아서 별도 표면이 있는 것이다(설계 §3 의 session_workspace).
// handleWorkspace 는 세션에 작업 트리 하나를 붙인다.
//
// ★ **이 표면을 치는 클라이언트가 하나도 없다**(2026-08-04 실측 — cmd/fd 에도 mcpsrv 에도
// "workspaces" 를 치는 코드가 0건). 그래서 session_workspace 에 실제로 들어가는 것은
// OpenSession 이 넣는 primary 하나뿐이고, 그 값은 session.worktree 와 같다.
// 이 사실이 왜 중요한지(그리고 이 표를 무엇의 근거로 쓰면 안 되는지)는
// store/session.go 의 AddWorkspace 주석에 있다.
func (s *server) handleWorkspace(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	infoFrom(r.Context()).setSession(id)
	var req workspaceRequest
	if !s.decode(w, r, &req) {
		return
	}
	if err := ValidateWorkspacePath(req.Path); err != nil {
		s.writeError(w, r, badRequest("bad_workspace_path", err.Error(),
			"MCP 서버의 cwd 나 워크트리의 절대경로를 보내라."))
		return
	}
	if strings.TrimSpace(req.Project) == "" {
		s.writeError(w, r, badRequest("missing_project", "project 가 비었다",
			"어느 프로젝트의 작업 트리인지 없이는 좌표가 없다."))
		return
	}
	ws := model.Workspace{SessionID: id, Project: req.Project, Path: req.Path, IsPrimary: req.IsPrimary}
	if err := s.svc.AddWorkspace(r.Context(), ws); err != nil {
		s.fail(w, r, err)
		return
	}
	s.publish(r, "session.workspace", req.Project, id, map[string]any{"is_primary": req.IsPrimary})
	s.writeJSON(w, r, http.StatusCreated, map[string]any{"workspace": ws})
}

// ─────────────────────────────────────────────────────────────────────────────
// POST /api/v1/footprints 는 **지웠다**(2026-08-05) — 그 자리의 기록
// ─────────────────────────────────────────────────────────────────────────────
//
// 여기 있던 것: footprintRequest · ValidateOrigin · NormalizeFootprints ·
// handleFootprints. 신호 없이 발자국만 남기는 표면이었고 origin=declared|claimed 를
// 받을 수 있어 Beat(observed 고정)와 표현력이 달랐다.
//
// 지운 근거는 그 표현력 차이가 **쓰이는 자리가 없다**는 실측 셋이다:
//
//	코드 전수    이 표면을 치는 클라이언트 0건(cmd/fd·hooks·mcpsrv·웹 자산 전부)
//	DB origin    observed 592 · claimed 140 · declared **0** (2026-08-05 실측)
//	Touch 호출부 이 핸들러 · service.Pick(claimed) · service.Beat(observed)
//
// claimed 는 Pick 이 선점 트랜잭션에서 직접 넣는다. declared 는 **생산자가 이 표면뿐**
// 이었고 그 표면을 아무도 안 쳤다 — 그래서 그 값의 행이 한 건도 없다. 즉 차이는
// 실재했으나 그 차이가 만든 데이터가 없었다.
//
// ★ 같은 "호출자 0건"인데 바로 위 handleWorkspace 는 **남겼다.** 기준은 대체재다 —
// 발자국은 이 표면이 없어도 두 문(Beat·Pick)으로 들어오지만, 부 워크스페이스를 넣을
// 문은 그것 하나뿐이다. 자세한 것은 store/session.go 의 AddWorkspace 주석에 있다.
//
// ★ 되살리려면 관문부터 붙여라. 이 핸들러의 NormalizeFootprints 는 좌표계 축만 태우고
// **포함 축을 안 봤다**(항목 fd-containment-gate-only-on-one-of-three-doors). 지금
// 살아 있는 두 문은 둘 다 RelPathWithin 을 태우며, 그 개수를 service 의
// TestFootprintDoorsAreExactlyTwo 가 전수로 잠근다.

// handlePrescriptions 는 이 세션이 지금 받아야 할 처방을 내고 발화를 기록한다.
//
// ★ POST 인 이유는 **부작용이 있어서**다 — 낸 것이 event 에 남는다.
// GET 으로 두면 프록시·재시도가 조용히 처방을 소모한다.
//
// ★ 본문 인자가 없다. 필요한 것은 전부 세션 id 로부터 파생된다 —
// 파생 가능한 사실에는 쓰기 파라미터를 만들지 않는다(설계 §1 원칙 ①).
func (s *server) handlePrescriptions(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	infoFrom(r.Context()).setSession(id)
	res, err := s.svc.Prescriptions(r.Context(), id)
	if err != nil {
		s.fail(w, r, err)
		return
	}
	s.writeJSON(w, r, http.StatusOK, res)
}

// conversationEndedRequest 는 POST /api/v1/conversations/ended 의 본문이다(service.ConversationEndInput 과 같은 칸).
type conversationEndedRequest struct {
	SessionCC  string `json:"session_cc"`
	Window     string `json:"window"`
	WindowCred string `json:"window_cred"`
	Visit      int64  `json:"visit"`
	How        string `json:"how"`
	Reason     string `json:"reason"`
}

// handleConversationEnded 는 기기가 본 대화의 끝을 적는다(service.ConversationEnded - 표시 · 계측 전용). 기기 토큰만이고, 그 기기의 창 · 방문만
// 적는다(아니면 404 conversation_unknown).
func (s *server) handleConversationEnded(w http.ResponseWriter, r *http.Request) {
	var req conversationEndedRequest
	if !s.decode(w, r, &req) {
		return
	}
	res, err := s.svc.ConversationEnded(r.Context(), service.ConversationEndInput{SessionCC: req.SessionCC, Window: req.Window,
		WindowCred: req.WindowCred, Visit: req.Visit, How: req.How, Reason: req.Reason})
	if err != nil {
		s.fail(w, r, err)
		return
	}
	s.writeJSON(w, r, http.StatusOK, res)
}
