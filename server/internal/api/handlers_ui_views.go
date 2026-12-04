package api

import (
	"encoding/json"
	"net/http"

	"github.com/kweiza/flightdeck/internal/service"
)

// 서버 보드의 저장된 보기 · 탭 자리(스펙 「서버 보드」 4.14.3 의 4): 목록 GET /ui/views.json, 보기 쓰기 POST /ui/views, 탭 쓰기
// POST /ui/view-prefs. 쓰기 둘은 다른 화면 쓰기와 같은 문(withScreenWrite 같은 출처 · JudgeScreenWriter 화면 주체 · no-store)을 지나고,
// 멱등은 업무 트랜잭션이 정본이다(ReplayRule 의 replayUIView - 기록은 보드 이름 공간 BoardIdemKey). 본 상태(expected_rev ·
// expected_prefs)가 필수다 - 화면이 본 것과 지금이 다르면 쓰지 않는다(409).

// handleUIViews 는 보기 목록이다(?project=<id> - 공용 + 내 개인, 탭 순서).
func (s *server) handleUIViews(w http.ResponseWriter, r *http.Request) {
	project, ok := s.requireQuery(w, r, "project", "어느 프로젝트의 보기인지 없이는 좌표가 없다.")
	if !ok {
		return
	}
	view, err := s.svc.Views(r.Context(), project)
	if err != nil {
		s.fail(w, r, err)
		return
	}
	s.writeJSON(w, r, http.StatusOK, view)
}

// uiViewRequest 는 보기 쓰기다(op create · update · delete). personal 은 만들기에만 있다(service.ViewInput).
type uiViewRequest struct {
	Op          string          `json:"op"`
	Project     string          `json:"project"`
	ID          string          `json:"id"`
	Name        string          `json:"name"`
	Kind        string          `json:"kind"`
	Spec        json.RawMessage `json:"spec"`
	Personal    *bool           `json:"personal"`
	ExpectedRev *int64          `json:"expected_rev"`
}

// handleUIReviseView 는 보기 하나를 만들거나 고치거나 지운다(service.ReviseView). 고치기 · 지우기는 본 개정 번호가 필수다.
func (s *server) handleUIReviseView(w http.ResponseWriter, r *http.Request) {
	var req uiViewRequest
	if !s.decode(w, r, &req) {
		return
	}
	if req.Op != service.ViewCreate && !s.uiRecoverExpected(w, r, req.ExpectedRev != nil, "expected_rev", refrainView) {
		return
	}
	out, err := s.svc.ReviseView(r.Context(), service.ViewInput{Op: req.Op, Project: req.Project, ID: req.ID, Name: req.Name,
		Kind: req.Kind, Spec: req.Spec, Personal: req.Personal, ExpectedRev: req.ExpectedRev, Idem: s.uiTxIdem(r, BoardIdemKey)})
	writeTxOutcome(s, w, r, out, err)
}

// uiViewPrefsRequest 는 탭 쓰기다: order 의 자리가 탭 순서, hidden 은 그중 숨길 보기, expected_prefs 는 목록이 준 prefs_rev 다. order · hidden 은
// 안 보냄 · null 과 빈 목록을 가른다(포인터 - 안 보냄은 서비스가 400 으로 거절, [] 만 비움).
type uiViewPrefsRequest struct {
	Project       string    `json:"project"`
	Order         *[]string `json:"order"`
	Hidden        *[]string `json:"hidden"`
	ExpectedPrefs *string   `json:"expected_prefs"`
}

// handleUIViewPrefs 는 보는 사람의 탭 순서 · 숨김을 갈아 끼운다(service.SetViewPrefs).
func (s *server) handleUIViewPrefs(w http.ResponseWriter, r *http.Request) {
	var req uiViewPrefsRequest
	if !s.decode(w, r, &req) {
		return
	}
	if !s.uiRecoverExpected(w, r, req.ExpectedPrefs != nil, "expected_prefs", refrainViewPrefs) {
		return
	}
	out, err := s.svc.SetViewPrefs(r.Context(), service.ViewPrefsInput{Project: req.Project, Order: req.Order, Hidden: req.Hidden,
		ExpectedPrefs: *req.ExpectedPrefs, Idem: s.uiTxIdem(r, BoardIdemKey)})
	writeTxOutcome(s, w, r, out, err)
}

// writeTxOutcome 은 업무 트랜잭션 멱등 쓰기의 응답이다: 거절이면 그 오류, 재생이면 Idempotency-Replayed 머리와 기록의 상태 · 바이트 그대로.
func writeTxOutcome[R any](s *server, w http.ResponseWriter, r *http.Request, out service.TxOutcome[R], err error) {
	if err != nil {
		s.fail(w, r, err)
		return
	}
	if out.Replayed {
		w.Header().Set("Idempotency-Replayed", "true")
	}
	s.writeBody(w, r, out.Status, out.ContentType, out.Body)
}
