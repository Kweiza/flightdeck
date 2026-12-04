package api

import (
	"net/http"
	"strconv"

	"github.com/kweiza/flightdeck/internal/auth"
	"github.com/kweiza/flightdeck/internal/service"
	"github.com/kweiza/flightdeck/internal/store"
)

// handleListProjects 는 프로젝트 요약 전부를 낸다.
//
// ★ 읽기 전용이라 화면 쓰기 사슬을 안 탄다. 이 경로가 내는 것은 등록된 프로젝트와 그 실적뿐이고,
// 그것을 읽을 자격은 이미 게이트가 판정했다.
func (s *server) handleListProjects(w http.ResponseWriter, r *http.Request) {
	list, err := s.svc.ListProjectSummaries(r.Context())
	if err != nil {
		s.fail(w, r, err)
		return
	}
	s.writeJSON(w, r, http.StatusOK, map[string]any{"projects": list})
}

// handleRemoveProject 는 프로젝트를 지운다. **되돌릴 수 없다.** 사유가 필수고, confirm 이
// 없으면 세기만 한다 — 그 두 안전판은 service.RemoveProject 가 지킨다(여기서 다시 판정하지
// 않는다. 두 벌이 되면 반드시 표류한다).
//
// ★ 관리자만 한다. 프로젝트는 모든 계정이 함께 보는 원장 행이라 한 회원의 기기 토큰이 남의 판단 · 항목째 지우게 두지 않는다.
// 행위자는 본문이 아니라 인증 주체에서 고른다(서비스가 ctx 에서). 본문의 actor 는 자기 신고로 따로 남는다(claimed_actor) - 공유 토큰 ·
// 무인증이 적은 이름도 행위자 칸에 안 섞인다.
func (s *server) handleRemoveProject(w http.ResponseWriter, r *http.Request) {
	p := principal(r)
	if !p.Admin() {
		s.writeError(w, r, forbidden("admin_only", "프로젝트 지우기는 관리자만 한다", "관리자 계정으로 다시 해라."))
		return
	}
	var req struct {
		Actor   string `json:"actor" nul:"text"`
		Reason  string `json:"reason" nul:"text"`
		Confirm bool   `json:"confirm"`
	}
	if !s.decode(w, r, &req) {
		return
	}
	res, err := s.svc.RemoveProject(r.Context(), r.PathValue("id"), req.Actor, req.Reason, req.Confirm, auth.RequireAdmin)
	if err != nil {
		s.fail(w, r, err)
		return
	}
	s.writeJSON(w, r, http.StatusOK, res)
}

// handleListSubprojects 는 프로젝트 하나의 서브 프로젝트 정의 · 개정 머리 · 명부를 낸다. `history=1` 이면 최근 개정(`limit`, 기본 ·
// 상한 store.SubprojectHistoryMax)과 복원한 이력을 싣는다 - 이력 줄이 바이트 상한(service.SubprojectHistoryMaxBytes)에 닿으면 거기서
// 끊고 history_more 를 켠다. ack 줄의 최상위 이름(base_top)은 `base_top=1` 일 때만 싣는다(크다). 읽기만 한다(세션 · 이벤트도 안 쓴다).
func (s *server) handleListSubprojects(w http.ResponseWriter, r *http.Request) {
	history, err := queryBool(r, "history", false)
	if err != nil {
		s.writeError(w, r, badRequest("bad_history", "history 가 참 · 거짓이 아니다", "예: history=1"))
		return
	}
	limit, err := queryInt(r, "limit", store.SubprojectHistoryMax)
	if err != nil || limit <= 0 || limit > store.SubprojectHistoryMax {
		s.writeError(w, r, badRequest("bad_limit", "limit 이 1 부터 상한까지의 정수가 아니다",
			"예: limit=50 (상한은 "+strconv.Itoa(store.SubprojectHistoryMax)+")"))
		return
	}
	baseTop, err := queryBool(r, "base_top", false)
	if err != nil {
		s.writeError(w, r, badRequest("bad_base_top", "base_top 이 참 · 거짓이 아니다", "예: base_top=1 (이력의 ack 줄에 최상위 이름을 싣는다)"))
		return
	}
	if !history {
		limit = 0
	}
	page, err := s.svc.Subprojects(r.Context(), r.PathValue("id"), service.SubprojectsQuery{HistoryLimit: limit, BaseTop: baseTop})
	if err != nil {
		s.fail(w, r, err)
		return
	}
	s.writeJSON(w, r, http.StatusOK, page)
}

// subprojectWrite 는 서브 프로젝트 쓰기 한 건의 칸이다 - REST 본문(subprojectRequest)과 갈래 관리 화면 본문(uiSubprojectsRequest)이 함께
// 품는다(같은 칸 · 같은 뜻). 작성자 · 기기 · via 는 받지 않는다 - 서버가 주체와 세션에서 정한다.
type subprojectWrite struct {
	Op          string   `json:"op"`
	Name        string   `json:"name"`
	Paths       []string `json:"paths"`
	Reason      string   `json:"reason" nul:"text"`
	ExpectedRev *int64   `json:"expected_rev"`
	// Revert 는 op revert 의 되돌릴 개정 번호다(그 개정의 앞 값은 서버가 쓰기 트랜잭션 안에서 원장 행으로 읽는다).
	Revert int64 `json:"revert"`
}

// subprojectRequest 는 REST 서브 프로젝트 쓰기의 본문이다. session_id 는 본문 최상위다(세션 쓰기 재인가 · 소유 감사가 그 자리를 읽는다).
type subprojectRequest struct {
	subprojectWrite
	SessionID string `json:"session_id"`
}

// handleReviseSubprojects 는 서브 프로젝트 정의를 고친다(set · rm · ack · revert).
func (s *server) handleReviseSubprojects(w http.ResponseWriter, r *http.Request) {
	var req subprojectRequest
	if !s.decode(w, r, &req) {
		return
	}
	s.serveReviseSubprojects(w, r, r.PathValue("id"), req.SessionID, req.subprojectWrite)
}

// serveReviseSubprojects 는 서브 프로젝트 쓰기 한 건이다 - REST 와 화면(/ui/subprojects - 세션 없음)이 이 하나로 ReviseSubprojects 를
// 부른다. 멱등은 개정 행이 정본이다 - 미들웨어가 넘긴 이 요청의 키 · 지문(idemCallOf)을 개정과 같은 트랜잭션에 싣고, 같은 키의 재시도는
// 서비스가 그 개정을 찾아 같은 결과를 낸다. 지문은 경로를 품어 REST 와 화면의 같은 키는 서로 충돌(409)이다.
func (s *server) serveReviseSubprojects(w http.ResponseWriter, r *http.Request, project, sessionID string, req subprojectWrite) {
	infoFrom(r.Context()).setSession(sessionID)
	key, fp := idemCallOf(r.Context())
	res, err := s.svc.ReviseSubprojects(r.Context(), service.SubprojectInput{
		Project: project, Op: req.Op, Name: req.Name, Paths: req.Paths, Reason: req.Reason,
		ExpectedRev: req.ExpectedRev, SessionID: sessionID, Revert: req.Revert, IdemKey: key, IdemFP: fp,
	})
	if err != nil {
		s.fail(w, r, err)
		return
	}
	if res.Replayed {
		w.Header().Set("Idempotency-Replayed", "true")
	}
	s.writeJSON(w, r, http.StatusOK, res)
}

// subprojectPinRequest 는 카드 고정 쓰기의 본문이다(POST /api/v1/items/{id}/subproject). 행위자 칸은 없다 - 서버가 주체와 세션에서
// 정한다. name 과 auto 는 둘 중 하나다. expected_* 는 포인터라 「안 보냄」과 빈 글(자동) · 0 을 가른다. session_id 는 본문 최상위다
// (세션 쓰기 재인가 · 소유 감사가 그 자리를 읽는다).
type subprojectPinRequest struct {
	Project        string  `json:"project"`
	Name           string  `json:"name"`
	Auto           bool    `json:"auto"`
	ExpectedPin    *string `json:"expected_pin"`
	ExpectedDefRev *int64  `json:"expected_def_rev"`
	SessionID      string  `json:"session_id"`
}

// handleSubprojectPin 은 카드의 서브 프로젝트 고정을 바꾼다. 멱등은 업무 트랜잭션이 정본이다 - 미들웨어가 넘긴 키 · 지문
// (idemTxCallOf)으로 서비스가 같은 트랜잭션에서 기록을 읽어 재생하거나 첫 응답 바이트를 남긴다. 응답은 서비스가 지은 바이트 그대로다.
func (s *server) handleSubprojectPin(w http.ResponseWriter, r *http.Request) {
	var req subprojectPinRequest
	if !s.decode(w, r, &req) {
		return
	}
	infoFrom(r.Context()).setSession(req.SessionID)
	key, fp := idemTxCallOf(r.Context())
	out, err := s.svc.PinSubproject(r.Context(), service.PinInput{
		Project: req.Project, ItemID: r.PathValue("id"), Name: req.Name, Auto: req.Auto,
		ExpectedPin: req.ExpectedPin, ExpectedDefRev: req.ExpectedDefRev, SessionID: req.SessionID,
		Idem: service.TxIdem{Key: key, FP: fp, ContentType: contentTypeJSON, TTL: s.idem.ttl, Max: s.idem.max},
	})
	if err != nil {
		s.fail(w, r, err)
		return
	}
	switch {
	case out.Replayed:
		w.Header().Set("Idempotency-Replayed", "true")
	case !out.Result.Unchanged:
		// SSE 알림용이다(커밋 뒤). 원장 행(item.subproject_pin)은 store 가 고정과 같은 트랜잭션에서 남겼다.
		s.publish(r, store.EventItemSubprojectPin, out.Result.Project, out.Result.SessionID, map[string]any{
			"item": clip(out.Result.Item, 100), "before": out.Result.Before, "after": out.Result.After,
		})
	}
	s.writeBody(w, r, out.Status, out.ContentType, out.Body) // 재생이면 기록의 상태 그대로다
}
