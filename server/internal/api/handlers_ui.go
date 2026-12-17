package api

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/kweiza/flightdeck/internal/auth"
	"github.com/kweiza/flightdeck/internal/board"
	"github.com/kweiza/flightdeck/internal/model"
	"github.com/kweiza/flightdeck/internal/service"
	"github.com/kweiza/flightdeck/internal/store"
)

// 서버 보드(GET / 의 index.html)의 화면 경로다 - /ui/ 아래(JudgeScreenPath 가 쿠키를 인정하고, 쓰기면 withScreenWrite 가 출처 ·
// 화면 주체를 잰다 - 접두 목록 screenPathPrefixes 하나). 읽기 일곱(projects · board · item · progress · judgments · decisions · subprojects.json)은 세션 ·
// 항목 · 이벤트를 안 쓰고, 쓰기 아홉(act · assign · add · project-view · reclaim · lane-release · drop · parent · subprojects)은 **새 쓰기 길이
// 아니다** - REST 와 같은 서비스(HumanAct · Assign · AddItem · SetProjectView · Reclaim · ReleaseLane · SetItemParent · ReviseSubprojects)를
// 같은 처리 함수(serveHumanAct · serveAssign · serveReclaim · serveLaneRelease · serveItemParent · serveReviseSubprojects)로 부른다. 폐기(DropItem)는 옛 대시보드의 폐기를 서비스로 옮긴 것이다
// (REST 길은 없다).
//
// ★ 데이터는 service 의 칸반 · 카드 상세 그대로다 - 화면이 판정을 새로 짓지 않게, 열 · 표지 · 사람 축 · 내 차례를 서버가 정해 싣는다.
// ★ 오류 분류 · 액세스 로그 · 계측은 REST 와 한 길(s.fail · writeJSON)이다 - 화면 데이터라고 다른 오류 꼴을 두지 않는다.
// ★ 카드 좌표는 본문(쓰기) · 질의(읽기)의 project · id 다 - 항목 id 에 / 가 들 수 있다.
// ★ 모든 /ui/ 응답과 보드 페이지는 Cache-Control: no-store 다 - 사람 · 카드 상태라 공유 캐시 · 브라우저 캐시에 남기지 않는다. 머리는
//   처리기가 아니라 사슬 맨 앞(withScreenHeaders)이 단다 - 처리기를 안 타는 응답(멱등 재생 · 401 · 출처 403 · 전송 거절)에도 실린다.
//   시험은 등록된 /ui/ 라우트 전부를 소스에서 훑어 잰다(하나 빠지면 빨갛다).

// 화면 경로다. 라우트 표(routes)에는 글자 그대로 적는다.
const (
	uiProjectsPath    = "/ui/projects.json"
	uiBoardPath       = "/ui/board.json"
	uiItemPath        = "/ui/item.json"
	uiActPath         = "/ui/act"
	uiAssignPath      = "/ui/assign"
	uiAddPath         = "/ui/add"
	uiProjectViewPath = "/ui/project-view"
	uiProgressPath    = "/ui/progress.json"
	uiJudgmentsPath   = "/ui/judgments.json"
	uiDecisionsPath   = "/ui/decisions.json"
	uiReclaimPath     = "/ui/reclaim"
	uiLaneReleasePath = "/ui/lane-release"
	uiDropPath        = "/ui/drop"
	uiParentPath      = "/ui/parent"
	// 갈래 관리 화면(page=subprojects)의 읽기 · 쓰기다.
	uiSubprojectsJSONPath = "/ui/subprojects.json"
	uiSubprojectsPath     = "/ui/subprojects"
	// 거르기 · 질의 한 장과 저장된 보기 · 탭 자리(page 의 보기 탭 줄 - 표 · 타임라인 · 대시보드가 같은 질의를 읽는다)다.
	uiQueryPath     = "/ui/query.json"
	uiTimelinePath  = "/ui/timeline.json"
	uiStatsPath     = "/ui/stats.json"
	uiViewsJSONPath = "/ui/views.json"
	uiViewsPath     = "/ui/views"
	uiViewPrefsPath = "/ui/view-prefs"
)

// 멱등 재생의 재판정(ReplayRule)이 고르는 화면 쓰기 패턴이다. 등록 글자(routes)와 같아야 한다(TestReplayRuleNamesRegisteredRoutes).
const (
	uiActPattern         = "POST " + uiActPath
	uiAssignPattern      = "POST " + uiAssignPath
	uiAddPattern         = "POST " + uiAddPath
	uiProjectViewPattern = "POST " + uiProjectViewPath
	uiReclaimPattern     = "POST " + uiReclaimPath
	uiLaneReleasePattern = "POST " + uiLaneReleasePath
	uiDropPattern        = "POST " + uiDropPath
	uiParentPattern      = "POST " + uiParentPath
	uiSubprojectsPattern = "POST " + uiSubprojectsPath
	uiViewsPattern       = "POST " + uiViewsPath
	uiViewPrefsPattern   = "POST " + uiViewPrefsPath
)

// ScreenHeaders 는 경로 path(푼 꼴)의 응답에 사슬 맨 앞에서 달 머리다. 순수 함수다. /ui/* 와 보드 페이지("/" - 로그인 폼 401 도 같은
// 자리다)는 no-store · nosniff, 보드 페이지는 교차 출처 격리(COOP same-origin · COEP require-corp - 스펙 「서버 보드」 4.7)를 더한다.
// 그 밖의 경로는 nil 이다(각 화면 · REST 가 정한다).
func ScreenHeaders(path string) http.Header {
	if path != "/" && !strings.HasPrefix(path, uiPathPrefix) {
		return nil
	}
	h := http.Header{}
	h.Set("Cache-Control", "no-store")
	h.Set("X-Content-Type-Options", "nosniff")
	if path == "/" {
		h.Set("Cross-Origin-Opener-Policy", "same-origin")
		h.Set("Cross-Origin-Embedder-Policy", "require-corp")
	}
	return h
}

// withScreenHeaders 는 ScreenHeaders 를 응답 머리에 단다. 사슬 맨 앞(withSecretPaths 다음)이라 인증 · 출처 · 멱등 재생 · 전송 거절보다 먼저다.
func (s *server) withScreenHeaders(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		for k, v := range ScreenHeaders(r.URL.Path) {
			w.Header()[k] = v
		}
		next.ServeHTTP(w, r)
	})
}

// JudgeScreenPathShape 는 이 경로가 서버 보드의 화면 경로(/ui/ 아래)이거나 정리하면 그리 되는 꼴인가(screen)와, 그렇다면 정리할 것이 없는
// 꼴인가(canonical)다. 순수 함수다. decoded 는 푼 경로(r.URL.Path), escaped 는 이스케이프된 경로(r.URL.EscapedPath)다. 판정은
// JudgeSecretPath 와 같은 한 길(judgePathUnder)이다. 뿌리는 /ui/ 하나다 - 그 밖(/actions/ · 보드 뿌리 `//`)의 mux 정규화 리다이렉트는
// withRelativeLocation 이 상대화해 접두 안에 착지시키는 계약이고(TestMuxRedirectLocationIsRelative), /ui/ 는 그 리다이렉트가 쓸 데가
// 없는 자리다(문서가 아니라 데이터 · 파일이고, 보드 스크립트는 정리된 경로만 문다).
func JudgeScreenPathShape(decoded, escaped string) (screen, canonical bool) {
	return judgePathUnder(decoded, escaped, func(q string) bool { return strings.HasPrefix(q, uiPathPrefix) })
}

// uiPathPrefix 는 서버 보드 화면 경로(데이터 · 쓰기 · 그림 · 글꼴)의 뿌리다 - screenPathPrefixes 의 한 원소와 같은 값이다.
const uiPathPrefix = "/ui/"

// withScreenPathShape 는 정리되지 않은 /ui/ 경로(`/ui/font//x.woff2` · `/ui/./img/x.png` · `/ui/x/../font/…` · 끝 `/`)를 고정 본문 404 로 끊는다.
// 그냥 두면 mux 가 정리한 경로로 301 을 내며 그 경로를 Location · 본문에 되비춘다 - 화면 404(web 의 notFound · handleUnmatched)가 경로를
// 되비추지 않는 규율이 그 갈래에서만 깨진다. no-store 를 여기서도 단다: 정리하면 /ui/ 가 되는 꼴(`/x/../ui/…`)은 푼 경로가 /ui/ 로 시작하지 않아 ScreenHeaders 가 안 단다.
//
// ★ 인증(withAuth) **안쪽**이다 - 무인증 요청은 꼴과 무관하게 401 이고, 경로 꼴로 그 앞의 판정을 앞지르지 않는다.
func (s *server) withScreenPathShape(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if screen, canonical := JudgeScreenPathShape(r.URL.Path, r.URL.EscapedPath()); screen && !canonical {
			w.Header().Set("Cache-Control", "no-store")
			s.writeError(w, r, Classified{Status: http.StatusNotFound, Code: "no_route", Message: "그런 화면 경로가 없다(정리된 경로만 받는다)"})
			return
		}
		next.ServeHTTP(w, r)
	})
}

// uiActRequest 는 화면의 사람 동작이다 - REST 의 actRequest 에 카드 id 를 본문으로 더한 것이다(칸 이름 · 기대값은 그대로).
type uiActRequest struct {
	actRequest
	ID string `json:"id"`
}

// input 은 처음 처리(handleUIAct)와 멱등 재생의 재인가(replayAuthorized)가 함께 쓰는 입력이다.
func (req uiActRequest) input() service.HumanActInput { return req.actRequest.input(req.ID) }

// uiAssignRequest 는 화면의 담당자 바꾸기다 - REST 의 assignRequest 에 카드 id 를 더한 것이다.
type uiAssignRequest struct {
	assignRequest
	ID string `json:"id"`
}

// uiAddRequest 는 보드에서 맡기는 새 카드다. id · 꼬리표는 서버가 짓는다(board.AskCard).
type uiAddRequest struct {
	Project string `json:"project"`
	Title   string `json:"title" nul:"text"`
	Body    string `json:"body" nul:"text"`
}

// uiProjectViewRequest 는 프로젝트 표시 축 하나다(service.ProjectViewAxes).
type uiProjectViewRequest struct {
	Project string `json:"project"`
	Axis    string `json:"axis"`
}

// handleUIAct 는 사람 동작(고르기 · 했어 · 옮기기 · 댓글)이다 - REST /act 와 같은 serveHumanAct.
func (s *server) handleUIAct(w http.ResponseWriter, r *http.Request) {
	var req uiActRequest
	if !s.decode(w, r, &req) {
		return
	}
	s.serveHumanAct(w, r, req.input())
}

// handleUIAssign 은 담당자 바꾸기다 - REST /assign 과 같은 serveAssign.
func (s *server) handleUIAssign(w http.ResponseWriter, r *http.Request) {
	var req uiAssignRequest
	if !s.decode(w, r, &req) {
		return
	}
	s.serveAssign(w, r, req.input(req.ID))
}

// handleUIAdd 는 보드에서 맡기는 새 카드다 - REST 등록과 같은 판정 · 쓰기(service.AddAsk - 세션 없음, 꼬리표 status:human-ask, id 는 서버가
// 짓는다)에 업무 트랜잭션 멱등을 더한다: 같은 키의 재시도는 서버가 새로 지은 id 와 무관하게 첫 응답 바이트를 받는다. 재생은 알림 0 이다.
func (s *server) handleUIAdd(w http.ResponseWriter, r *http.Request) {
	var req uiAddRequest
	if !s.decode(w, r, &req) {
		return
	}
	nonce := make([]byte, 3)
	if _, err := rand.Read(nonce); err != nil {
		s.fail(w, r, err)
		return
	}
	id, title, body, labels := board.AskCard(req.Title, req.Body, s.now(), hex.EncodeToString(nonce))
	out, err := s.svc.AddAsk(r.Context(), service.AddItemInput{Project: req.Project, ID: id, Title: title, Body: body, Labels: labels},
		s.uiTxIdem(r, nil))
	if err != nil {
		s.fail(w, r, err)
		return
	}
	if out.Replayed {
		w.Header().Set("Idempotency-Replayed", "true")
	} else {
		s.publishAdd(r, out.Result.Item, "")
	}
	s.writeBody(w, r, out.Status, out.ContentType, out.Body)
}

// handleUIProjectView 는 프로젝트 핀 · 보관이다 - 옛 대시보드의 /actions/project-view 와 같은 service.SetProjectView(관리자의 브라우저
// 로그인만). 판정(auth.JudgeProjectAdmin)은 본문을 풀기 전이다 - 권한 없는 요청은 모르는 축의 400 이 아니라 403 을 받는다(서비스 첫머리 ·
// 쓰기 Tx 도 같은 판정을 다시 잰다).
func (s *server) handleUIProjectView(w http.ResponseWriter, r *http.Request) {
	if v := auth.JudgeProjectAdmin(principal(r)); !v.OK {
		s.fail(w, r, &auth.ScreenRefusedError{Verdict: v})
		return
	}
	var req uiProjectViewRequest
	if !s.decode(w, r, &req) {
		return
	}
	res, err := s.svc.SetProjectView(r.Context(), strings.TrimSpace(req.Project), strings.TrimSpace(req.Axis))
	if err != nil {
		s.fail(w, r, err)
		return
	}
	s.writeJSON(w, r, http.StatusOK, map[string]any{"project": res})
}

// ── 회수 셋(진행 화면 · 카드 상세) ─────────────────────────────────────────────────────────────────────────────────────────────
//
// ★ 화면이 그 줄을 그릴 때 본 상태(expected_*)를 싣는다 - 없으면 400 expected_missing 이다(REST · CLI 는 기대값 없이 같은 서비스를
//   부른다). 잠금 안의 지금과 다르면 409(claim_changed · lane_row_changed · item_changed)와 지금 상태(current)이고 원장 변화는 0 이다.
// ★ 멱등은 업무 트랜잭션이 정본이다(replayUIRecover - txLedgerRule): 회수의 둘째 호출은 「이미 없다」로 거절되므로, 결과 모름 뒤 같은
//   키의 재시도는 서비스가 지금 주체 · 첫 응답의 대상으로 회수 판정을 다시 잰 뒤 첫 응답 바이트를 받아야 한다. 재생은 알림 0 이다. 기록
//   키는 BoardIdemKey 의 이름 공간이다(옛 판이 라우팅 전에 재인가 없이 재생하지 않게).
// ★ 사유 규칙(4~2000 룬 · 원문 바이트 상한 · 앞뒤 공백)은 서비스 입구 한 자리에서 잰다(service.normalizeRecoverReason · CheckRecoverReason).

// uiReclaimRequest 는 선점 회수다. expected_since 는 화면이 받은 선점 시각 그대로다(RFC 3339 - 잠금 안에서 같은 순간인지 잰다).
type uiReclaimRequest struct {
	Project        string     `json:"project"`
	ID             string     `json:"id"`
	Reason         string     `json:"reason" nul:"text"`
	ExpectedHolder *string    `json:"expected_holder"`
	ExpectedSince  *time.Time `json:"expected_since"`
}

// uiLaneReleaseRequest 는 줄 행 회수다.
type uiLaneReleaseRequest struct {
	Project         string  `json:"project"`
	Row             int64   `json:"row"`
	Reason          string  `json:"reason" nul:"text"`
	ExpectedSession *string `json:"expected_session"`
	ExpectedHeld    *bool   `json:"expected_held"`
}

// uiDropRequest 는 항목 폐기다. expected_holder 의 빈 글은 「선점 없음을 봤다」다(칸이 없는 것과 가른다). expected_since 는 본 선점의 시각이고
// 선점을 봤을 때만 싣는다(holder 와 짝 - 같은 세션이 놓았다 다시 잡은 선점을 가른다).
type uiDropRequest struct {
	Project        string     `json:"project"`
	ID             string     `json:"id"`
	Reason         string     `json:"reason" nul:"text"`
	ExpectedState  string     `json:"expected_state"`
	ExpectedHolder *string    `json:"expected_holder"`
	ExpectedSince  *time.Time `json:"expected_since"`
}

// uiRecoverExpected 는 화면 쓰기(회수 셋 · 부모 묶기 · 갈래 정의)의 본 상태가 실렸는가다. 거절이면 응답까지 내고 false 다(원장을 읽기
// 전). refrain 은 본 것과 지금이 다를 때 그 쓰기가 안 하는 일이다(「회수하지 않는다」 · 「묶거나 떼지 않는다」 - 쓰기마다 제 동사로 안내한다).
func (s *server) uiRecoverExpected(w http.ResponseWriter, r *http.Request, expected bool, want, refrain string) bool {
	if !expected {
		s.fail(w, r, &service.RecoverBadRequestError{Code: service.CodeExpectedMissing, Reason: "본 상태(" + want + ")가 없다",
			Guidance: "화면이 그릴 때 본 값을 실어라 - 본 것과 지금이 다르면 " + refrain + "."})
		return false
	}
	return true
}

// 본 상태가 지금과 다를 때 화면 쓰기가 안 하는 일이다(uiRecoverExpected 의 안내).
const (
	refrainReclaim    = "회수하지 않는다"
	refrainDrop       = "폐기하지 않는다"
	refrainParent     = "묶거나 떼지 않는다"
	refrainSubproject = "정의를 고치지 않는다"
	refrainView       = "보기를 고치거나 지우지 않는다"
	refrainViewPrefs  = "탭 순서를 바꾸지 않는다"
)

// sealIdem 은 미들웨어가 커밋 뒤에 응답을 남기는 쓰기(마무리 · 판단 · 발번 - JudgePersistIdempotency 의 Persist)의 업무 Tx 멱등
// 입력이다 - 서비스가 업무와 같은 Tx 에 그 키의 기록을 먼저 남긴다(service 의 sealCommitted). 키는 주체 범위 키 그대로다(미들웨어가
// 커밋 뒤 같은 지문으로 갈아 끼운다).
func (s *server) sealIdem(r *http.Request) service.TxIdem { return s.uiTxIdem(r, nil) }

// uiTxIdem 은 보드의 새 카드 · 회수 셋 · 부모 묶기의 업무 트랜잭션 멱등 입력이다(미들웨어가 ctx 에 실은 키 · 지문). ns 가 있으면 키를 그
// 이름 공간에 둔다(회수 셋 · 부모 묶기 - BoardIdemKey), nil 이면 주체 범위 키 그대로다(새 카드). 미들웨어를 안 지난 호출(키 없음)은 빈 키 그대로다.
func (s *server) uiTxIdem(r *http.Request, ns func(string) string) service.TxIdem {
	key, fp := idemTxCallOf(r.Context())
	if key != "" && ns != nil {
		key = ns(key)
	}
	return service.TxIdem{Key: key, FP: fp, ContentType: contentTypeJSON, TTL: s.idem.ttl, Max: s.idem.max}
}

// handleUIReclaim 은 선점 회수다 - REST 회수와 같은 serveReclaim(service.Reclaim)에 본 선점과 업무 Tx 멱등을 더한다.
func (s *server) handleUIReclaim(w http.ResponseWriter, r *http.Request) {
	var req uiReclaimRequest
	if !s.decode(w, r, &req) {
		return
	}
	if !s.uiRecoverExpected(w, r, req.ExpectedHolder != nil && req.ExpectedSince != nil, "expected_holder · expected_since", refrainReclaim) {
		return
	}
	s.serveReclaim(w, r, service.ReclaimInput{Project: req.Project, ItemID: strings.TrimSpace(req.ID), Reason: req.Reason,
		ExpectedHolder: req.ExpectedHolder, ExpectedSince: req.ExpectedSince, Idem: s.uiTxIdem(r, BoardIdemKey)})
}

// handleUILaneRelease 는 줄 행 회수다 - REST 와 같은 serveLaneRelease(service.ReleaseLane)에 본 줄 행과 업무 Tx 멱등을 더한다.
func (s *server) handleUILaneRelease(w http.ResponseWriter, r *http.Request) {
	var req uiLaneReleaseRequest
	if !s.decode(w, r, &req) {
		return
	}
	if req.Row <= 0 {
		s.writeError(w, r, badRequest("bad_row", "row 가 양의 정수가 아니다", "진행 화면 레인 절의 줄 행 번호를 실어라."))
		return
	}
	if !s.uiRecoverExpected(w, r, req.ExpectedSession != nil && req.ExpectedHeld != nil, "expected_session · expected_held", refrainReclaim) {
		return
	}
	s.serveLaneRelease(w, r, service.LaneReleaseInput{Project: req.Project, RowID: req.Row, Reason: req.Reason,
		ExpectedSession: req.ExpectedSession, ExpectedHeld: req.ExpectedHeld, Idem: s.uiTxIdem(r, BoardIdemKey)})
}

// handleUIDrop 은 항목 폐기다(service.DropItem - 옛 대시보드 폐기의 Tx 를 서비스로 옮긴 것). 재생은 알림 0 이다.
func (s *server) handleUIDrop(w http.ResponseWriter, r *http.Request) {
	var req uiDropRequest
	if !s.decode(w, r, &req) {
		return
	}
	if !s.uiRecoverExpected(w, r, req.ExpectedState != "" && req.ExpectedHolder != nil, "expected_state · expected_holder", refrainDrop) {
		return
	}
	out, err := s.svc.DropItem(r.Context(), service.DropInput{Project: req.Project, ItemID: strings.TrimSpace(req.ID), Reason: req.Reason,
		ExpectedState: req.ExpectedState, ExpectedHolder: *req.ExpectedHolder, ExpectedSince: req.ExpectedSince, Idem: s.uiTxIdem(r, BoardIdemKey)})
	if err != nil {
		s.fail(w, r, err)
		return
	}
	infoFrom(r.Context()).setSession(out.Result.Holder)
	if out.Replayed {
		w.Header().Set("Idempotency-Replayed", "true")
	} else {
		s.publish(r, "item.drop", req.Project, out.Result.Holder, store.ActorPayload(principal(r), "", map[string]any{
			"item": clip(out.Result.Item, 100),
		}))
	}
	s.writeBody(w, r, out.Status, out.ContentType, out.Body)
}

// uiParentRequest 는 부모 묶기 · 떼기다(카드 상세의 「부모로 묶기」 절). parent · expected_parent 는 REST(itemParentRequest)와 같은 원문
// 칸이다(안 보냄 · null · 좌표를 가른다 - parentWire). 화면 쓰기라 세 기대값(expected_parent · expected_rev)이 다 필수다: 화면이 본 카드와
// 지금이 다르면 묶지 않는다(409). 세션 칸은 없다 - 화면 주체다.
type uiParentRequest struct {
	Project        string          `json:"project"`
	ID             string          `json:"id"`
	Parent         json.RawMessage `json:"parent"`
	ExpectedParent json.RawMessage `json:"expected_parent"`
	ExpectedRev    *int64          `json:"expected_rev"`
}

// handleUIParent 는 부모 묶기 · 떼기다 - REST 부모 쓰기와 같은 서비스(SetItemParent)에 화면이 본 부모 · 개정 번호와 보드 이름 공간의 업무 Tx
// 멱등을 더한다. 카드 id 는 다듬지 않는다(서비스의 shapeItemParent 가 원문으로 잰다 - 관문이 허가한 값이 쓰는 값이다). 바꾼 첫 처리만 알림이다.
func (s *server) handleUIParent(w http.ResponseWriter, r *http.Request) {
	var req uiParentRequest
	if !s.decode(w, r, &req) {
		return
	}
	sentParent, parent, err := parentWire(req.Parent, "parent")
	if err != nil {
		s.fail(w, r, err)
		return
	}
	sentExpected, expected, err := parentWire(req.ExpectedParent, "expected_parent")
	if err != nil {
		s.fail(w, r, err)
		return
	}
	if !s.uiRecoverExpected(w, r, sentExpected && req.ExpectedRev != nil, "expected_parent · expected_rev", refrainParent) {
		return
	}
	s.serveItemParent(w, r, service.ItemParentInput{Project: req.Project, ItemID: req.ID, Parent: parent, Detach: sentParent && parent == nil,
		Expected: &service.ParentExpect{Parent: expected}, ExpectedRev: req.ExpectedRev, Idem: s.uiTxIdem(r, BoardIdemKey)})
}

// uiSubprojectsRequest 는 갈래 관리 화면의 서브 프로젝트 쓰기다 - REST 본문(subprojectRequest - op set · rm · ack · revert · session_id)에
// 프로젝트를 더한 것이다. 화면 쓰기라 본 개정 번호(expected_rev)가 필수다: 화면이 본 정의와 지금이 다르면 쓰지 않는다(409).
//
// ★ session_id 도 받는다 - 화면 주체에게 세션은 없지만, 실려 온 것을 디코더가 조용히 버리면 요청한 작성 경위(그 세션 몫)가 말없이
// 「세션 없는 웹 개정」으로 바뀐다. 받아서 서비스의 공통 관문(subprojectWriteGate - 화면 주체 + 세션은 400 subproject_session)이 거절한다.
type uiSubprojectsRequest struct {
	subprojectRequest
	Project string `json:"project"`
}

// handleUIReviseSubprojects 는 갈래 관리 화면의 정의 쓰기다 - REST 와 같은 serveReviseSubprojects(ReviseSubprojects 하나)에 본 개정 번호를
// 더한다. 멱등 정본은 개정 행이다(ReplayRule 이 replaySubprojectWrite 를 고른다 - REST 와 같다). 알림(SSE)은 없다(REST 와 같다 - 쓴 화면이
// 다시 읽고, 다른 화면은 expected_rev 409 가 지킨다).
func (s *server) handleUIReviseSubprojects(w http.ResponseWriter, r *http.Request) {
	var req uiSubprojectsRequest
	if !s.decode(w, r, &req) {
		return
	}
	if !s.uiRecoverExpected(w, r, req.ExpectedRev != nil, "expected_rev", refrainSubproject) {
		return
	}
	s.serveReviseSubprojects(w, r, req.Project, req.subprojectRequest)
}

// handleUISubprojects 는 갈래 관리 화면 한 장이다(?project=<id>) - service.SubprojectsBoard 그대로(열린 수 · 낡음 · 조정 세션은 서버가 정해
// 싣는다).
func (s *server) handleUISubprojects(w http.ResponseWriter, r *http.Request) {
	project, ok := s.viewQuery(w, r, "어느 프로젝트의 갈래인지 없이는 좌표가 없다.")
	if !ok {
		return
	}
	view, err := s.svc.SubprojectsBoard(r.Context(), project)
	if err != nil {
		s.fail(w, r, err)
		return
	}
	s.writeJSON(w, r, http.StatusOK, view)
}

// handleUIProgress 는 진행 화면 한 장이다(?project=<id>) - service.Progress 그대로(묶음 · 판정은 서버가 정해 싣는다).
func (s *server) handleUIProgress(w http.ResponseWriter, r *http.Request) {
	project, ok := s.viewQuery(w, r, "어느 프로젝트의 진행인지 없이는 좌표가 없다.")
	if !ok {
		return
	}
	view, err := s.svc.Progress(r.Context(), project)
	if err != nil {
		s.fail(w, r, err)
		return
	}
	s.writeJSON(w, r, http.StatusOK, view)
}

// handleUIJudgments 는 판단 최근 · 검색이다(?project=<id>&q=<검색어> - 검색어가 없으면 최근 handoff · decision).
func (s *server) handleUIJudgments(w http.ResponseWriter, r *http.Request) {
	project, ok := s.viewQuery(w, r, "어느 프로젝트의 판단인지 없이는 좌표가 없다.")
	if !ok {
		return
	}
	view, err := s.svc.Judgments(r.Context(), project, r.URL.Query().Get("q"))
	if err != nil {
		s.fail(w, r, err)
		return
	}
	s.writeJSON(w, r, http.StatusOK, view)
}

// handleUIDecisions 는 결정 화면 한 쪽이다(service.Decisions). 거르기: q(검색어) · item(걸린 카드) · author(쓴 계정) · no_author(쓴 사람 칸이
// 빈 결정만, 참 · 거짓) · from · to(RFC 3339 순간, [from, to)) · offset(0..service.DecisionOffsetMax). 쪽 크기는 서버가 정한다.
//
// ★ 쿼리는 원문(RawQuery)을 먼저 해석한다(handleInbox 와 같은 까닭). r.URL.Query() 는 해석 못 한 쌍을 조용히 버려, 깨진 거르기 하나가
// 「거르기 없음」(전체 목록)으로 읽힌다. 해석 실패는 400 bad_query 다.
//
// ★ 「없음」과 「해석 실패」를 가른다: 빈 값은 거르기 없음, 값이 있는데 못 읽으면 400 이다(기본값으로 접지 않는다). item · author 는
// 다듬지 않고 그대로 맞댄다 - 「명시했지만 없음」은 서비스의 404 다.
func (s *server) handleUIDecisions(w http.ResponseWriter, r *http.Request) {
	query, err := url.ParseQuery(r.URL.RawQuery)
	if err != nil {
		s.writeError(w, r, badRequest("bad_query", "질의 문자열을 해석할 수 없다(깨진 퍼센트 인코딩 · ';' 등)",
			"값을 퍼센트 인코딩해 다시 보내라. 해석 못 한 거르기를 빼고 읽지 않는다 - 거르기가 빠진 전체 목록이 된다."))
		return
	}
	project, ok := s.viewQuery(w, r, "어느 프로젝트의 결정인지 없이는 좌표가 없다.")
	if !ok {
		return
	}
	in := service.DecisionQuery{Project: project, Text: query.Get("q"), Item: query.Get("item"), Author: query.Get("author")}
	if in.NoAuthor, err = queryBool(r, "no_author", false); err != nil {
		s.writeError(w, r, badRequest("bad_author", "no_author 는 참 · 거짓이다", "no_author=1 이나 빼고 보내라."))
		return
	}
	if in.Author != "" && in.NoAuthor {
		s.writeError(w, r, badRequest("bad_author", "author 와 no_author 를 함께 걸 수 없다", "쓴 계정 하나나 「계정 없음」 하나만 골라라."))
		return
	}
	for _, f := range []struct {
		name string
		dst  **time.Time
	}{{"from", &in.From}, {"to", &in.To}} {
		raw := strings.TrimSpace(query.Get(f.name))
		if raw == "" {
			continue // 그 끝은 안 막는다(nil) - 값과 유무를 따로 든다(영 시각 0001-01-01T00:00:00Z 도 끝이다)
		}
		at, err := time.Parse(time.RFC3339, raw)
		if err != nil {
			s.writeError(w, r, badRequest("bad_period", f.name+" 를 RFC 3339 시각으로 읽을 수 없다", PeriodGuidance))
			return
		}
		*f.dst = &at
	}
	if in.From != nil && in.To != nil && !in.From.Before(*in.To) {
		s.writeError(w, r, badRequest("bad_period", "from 이 to 보다 앞이 아니다", "기간은 [from, to) 다 - 끝은 시작보다 늦어야 한다."))
		return
	}
	if in.Offset, err = queryInt(r, "offset", 0); err != nil || in.Offset < 0 || in.Offset > service.DecisionOffsetMax {
		s.writeError(w, r, badRequest("bad_offset", "offset 은 0 이상 "+strconv.Itoa(service.DecisionOffsetMax)+" 이하의 정수다",
			"앞 쪽부터 다시 읽어라(offset 을 빼면 0)."))
		return
	}
	view, err := s.svc.Decisions(r.Context(), in)
	if err != nil {
		s.fail(w, r, err)
		return
	}
	s.writeJSON(w, r, http.StatusOK, view)
}

// uiProject 는 보드 머리의 프로젝트 고르기 한 칸이다. 핀이 먼저, 보관은 접는다(표시 축 - 판정은 안 읽는다).
type uiProject struct {
	ID       string `json:"id"`
	Pinned   bool   `json:"pinned"`
	Archived bool   `json:"archived"`
}

// uiLinks 는 보드 머리의 계정 화면 링크다 - 그 화면 자신의 판정(auth.JudgeAccountScreen)으로 고른다(링크는 보이는데 누르면 거절로 갈리지 않게).
type uiLinks struct {
	Device bool `json:"device"`
	Admin  bool `json:"admin"`
}

// handleUIProjects 는 프로젝트 목록 · 보는 사람 · 계정 화면 링크를 낸다.
func (s *server) handleUIProjects(w http.ResponseWriter, r *http.Request) {
	list, err := s.st.ListProjects(r.Context())
	if err != nil {
		s.fail(w, r, err)
		return
	}
	list = visibleOnly(r, list, func(p model.Project) string { return p.ID })
	out := make([]uiProject, 0, len(list))
	for _, p := range list {
		out = append(out, uiProject{ID: p.ID, Pinned: !p.PinnedAt.IsZero(), Archived: !p.ArchivedAt.IsZero()})
	}
	// 핀 먼저, 그다음 id 순(보관은 화면이 접는다). 순서를 화면 · 맵 순회에 맡기지 않는다.
	slices.SortStableFunc(out, func(a, b uiProject) int {
		if a.Pinned != b.Pinned {
			if a.Pinned {
				return -1
			}
			return 1
		}
		return strings.Compare(a.ID, b.ID)
	})
	p := principal(r)
	viewer, accounts, err := s.svc.BoardViewer(r.Context())
	if err != nil {
		s.fail(w, r, err)
		return
	}
	s.writeJSON(w, r, http.StatusOK, map[string]any{
		"projects": out,
		"viewer":   viewer,
		"accounts": accounts, // 담당자 고르기의 보기(켜진 계정) - 해도 되는지는 쓰기가 다시 잰다
		// 거르기 키 표(board.FilterKeys) - 화면은 주소의 거르기 키를 이것으로 가려 칸반 질의에 싣는다(키 표를 화면에 두 벌 두지 않는다).
		"filter_keys": board.FilterKeys,
		// 보기 spec 의 키 표(board.FilterSingleKeys · ViewColumnKeys · ViewGroupKeys) - 표 화면의 열 · 묶기 보기와 보기 저장(거르기 쌍 → spec
		// filter 의 글 · 목록)이 이것을 읽는다(키 표를 화면에 두 벌 두지 않는다 - 화면은 키마다 값 읽는 법만 둔다).
		"filter_single": board.FilterSingleKeys(),
		"view_columns":  board.ViewColumnKeys,
		"view_groups":   board.ViewGroupKeys,
		"links": uiLinks{Device: auth.JudgeAccountScreen(p, auth.NeedAccount).OK,
			Admin: auth.JudgeAccountScreen(p, auth.NeedAdmin).OK},
	})
}

// handleUIBoard 는 칸반 한 장이다(?project=<id>&done=<끝남 장 수>&<거르기> - boardQueryOf). 거르기가 없으면 거르지 않은 칸반이다.
func (s *server) handleUIBoard(w http.ResponseWriter, r *http.Request) {
	in, ok := s.boardQueryOf(w, r, "칸반")
	if !ok {
		return
	}
	view, err := s.svc.KanbanQuery(r.Context(), in)
	if err != nil {
		s.fail(w, r, err)
		return
	}
	s.writeJSON(w, r, http.StatusOK, view)
}

// handleUIQuery 는 거른 카드 집합 한 장이다(/ui/query.json - 칸반과 같은 질의 · 같은 함수, 칸반 머리 없이).
func (s *server) handleUIQuery(w http.ResponseWriter, r *http.Request) {
	in, ok := s.boardQueryOf(w, r, "질의")
	if !ok {
		return
	}
	view, err := s.svc.BoardQuery(r.Context(), in)
	if err != nil {
		s.fail(w, r, err)
		return
	}
	s.writeJSON(w, r, http.StatusOK, view)
}

// boardQueryOf 는 칸반 · 질의 경로의 질의 문자열을 읽는다: 원문 · project(boardRawQuery) · done(400 bad_done) 뒤 나머지 키는 모두
// 거르기다(boardFilterOf). 원장을 읽기 전이다.
func (s *server) boardQueryOf(w http.ResponseWriter, r *http.Request, what string) (service.BoardQueryInput, bool) {
	query, ok := s.boardRawQuery(w, r, what)
	if !ok {
		return service.BoardQueryInput{}, false
	}
	done, err := queryInt(r, "done", 0)
	if err != nil {
		s.writeError(w, r, badRequest("bad_done", "done 이 정수가 아니다", "예: done=30"))
		return service.BoardQueryInput{}, false
	}
	f, ok := s.boardFilterOf(w, r, query, "done")
	return service.BoardQueryInput{Filter: f, Done: done}, ok
}

// boardRawQuery 는 거르기를 받는 보드 경로(칸반 · 질의 · 타임라인)의 질의 원문을 해석한다: 깨진 쌍은 400 bad_query(해석 못 한 거르기를
// 빼고 읽지 않는다), project 가 없으면 400 missing_project.
func (s *server) boardRawQuery(w http.ResponseWriter, r *http.Request, what string) (url.Values, bool) {
	query, err := url.ParseQuery(r.URL.RawQuery)
	if err != nil {
		s.writeError(w, r, badRequest("bad_query", "질의 문자열을 해석할 수 없다(깨진 퍼센트 인코딩 · ';' 등)",
			"값을 퍼센트 인코딩해 다시 보내라. 해석 못 한 거르기를 빼고 읽지 않는다 - 거르기가 빠진 전체 카드가 된다."))
		return nil, false
	}
	if _, ok := s.viewQuery(w, r, "어느 프로젝트의 "+what+"인지 없이는 좌표가 없다."); !ok {
		return nil, false
	}
	return query, true
}

// boardFilterOf 는 질의에서 그 경로가 따로 쓰는 칸(reserved)을 뺀 나머지 키를 모두 거르기로 읽는다(board.ParseFilterQuery - 모르는 키
// 400 filter_unknown_key, 꼴 밖 값 400 bad_filter).
func (s *server) boardFilterOf(w http.ResponseWriter, r *http.Request, query url.Values, reserved ...string) (board.Filter, bool) {
	f, err := board.ParseFilterQuery(query, reserved...)
	if err != nil {
		s.fail(w, r, err)
		return board.Filter{}, false
	}
	return f, true
}

// handleUITimeline 은 타임라인 한 장이다(/ui/timeline.json - 칸반 · 표와 같은 거르기 · 같은 카드 집합). 거르기 밖 칸은 기간 둘이다: span
// (기간 길이 `<정수>h` · `<정수>d`, 1h~90d, 없으면 7d)과 end(기간 끝 RFC 3339 - 소수부는 마이크로초까지, 없으면 서버의 지금 - 실시간). 기간은
// [end - span, end) 다. 못 읽은 기간 값은 400 bad_period 다(기본값으로 접지 않는다 - 화면도 주소의 원문을 그대로 보내 이 길을 탄다). 거르기 키
// from · to(카드가 바뀐 때)와 다른 칸이다.
func (s *server) handleUITimeline(w http.ResponseWriter, r *http.Request) {
	query, ok := s.boardRawQuery(w, r, "타임라인")
	if !ok {
		return
	}
	rawSpan, spanGiven, err := timelinePeriodValue(query, "span")
	span := service.TimelineSpanDefault
	if err == nil && spanGiven {
		span, err = service.ParseTimelineSpan(rawSpan)
	}
	if err != nil {
		s.writeError(w, r, badRequest("bad_period", err.Error(), "예: span=6h · span=7d · span=90d"))
		return
	}
	rawEnd, endGiven, err := timelinePeriodValue(query, "end")
	if err != nil {
		s.writeError(w, r, badRequest("bad_period", err.Error(), PeriodGuidance))
		return
	}
	var end *time.Time
	if endGiven {
		at, err := service.ParseTimelineEnd(rawEnd)
		if err != nil {
			s.writeError(w, r, badRequest("bad_period", err.Error(), PeriodGuidance))
			return
		}
		end = &at
	}
	f, ok := s.boardFilterOf(w, r, query, "span", "end")
	if !ok {
		return
	}
	view, err := s.svc.Timeline(r.Context(), service.TimelineInput{Filter: f, Span: span, End: end})
	if err != nil {
		s.fail(w, r, err)
		return
	}
	s.writeJSON(w, r, http.StatusOK, view)
}

// handleUIStats 는 대시보드 한 장이다(/ui/stats.json - 칸반 · 표 · 타임라인과 같은 거르기 · 같은 카드 집합). 거르기 밖 칸은 둘이다: days(기간
// 날 수 1~90, 없으면 14)와 tz(날 경계의 IANA 시간대, 없으면 UTC). 기간은 tz 의 (오늘 - (days-1)) 날 자정부터 지금까지다. 못 읽은 값은 400
// bad_period 다(기본값으로 접지 않는다 - 타임라인 기간과 같은 한 값 규칙).
func (s *server) handleUIStats(w http.ResponseWriter, r *http.Request) {
	query, ok := s.boardRawQuery(w, r, "대시보드")
	if !ok {
		return
	}
	rawDays, _, err := timelinePeriodValue(query, "days")
	days := 0
	if err == nil {
		days, err = service.ParseStatsDays(rawDays)
	}
	if err != nil {
		s.writeError(w, r, badRequest("bad_period", err.Error(), "예: days=7 · days=14 · days=90"))
		return
	}
	rawZone, _, err := timelinePeriodValue(query, "tz")
	var zone *time.Location
	if err == nil {
		zone, err = service.ParseStatsZone(rawZone)
	}
	if err != nil {
		s.writeError(w, r, badRequest("bad_period", err.Error(), "예: tz=Asia/Seoul · tz=UTC · tz=America/New_York"))
		return
	}
	f, ok := s.boardFilterOf(w, r, query, "days", "tz")
	if !ok {
		return
	}
	view, err := s.svc.Dashboard(r.Context(), service.DashboardInput{Filter: f, Days: days, Zone: zone})
	if err != nil {
		s.fail(w, r, err)
		return
	}
	s.writeJSON(w, r, http.StatusOK, view)
}

// timelinePeriodValue 는 기간 칸 key 의 원값과 적었는가다. 거르기 키의 한 값 규칙(board.Filter 의 set)과 같다: 되풀이 · 빈 값은 거절이고
// (첫 값만 골라 조용히 다른 창을 읽거나 기본값으로 접지 않는다), 값은 다듬지 않는다(앞뒤 공백도 꼴 밖이다).
func timelinePeriodValue(query url.Values, key string) (string, bool, error) {
	vals, given := query[key]
	switch {
	case !given:
		return "", false, nil
	case len(vals) != 1:
		return "", true, fmt.Errorf("%s 를 되풀이했다 - 하나만 적어라", key)
	case vals[0] == "":
		return "", true, fmt.Errorf("%s 가 비었다 - 기본값을 쓰려면 키를 빼라", key)
	}
	return vals[0], true, nil
}

// handleUIItem 은 카드 상세다(?project=<id>&id=<항목 id> - 항목 id 에 / 가 들 수 있어 경로가 아니라 질의로 받는다).
func (s *server) handleUIItem(w http.ResponseWriter, r *http.Request) {
	project, ok := s.viewQuery(w, r, "어느 프로젝트의 카드인지 없이는 좌표가 없다.")
	if !ok {
		return
	}
	id, ok := s.requireQuery(w, r, "id", "읽을 카드 id 를 줘라.")
	if !ok {
		return
	}
	view, err := s.svc.KanbanItem(r.Context(), project, id)
	if err != nil {
		s.fail(w, r, err)
		return
	}
	s.writeJSON(w, r, http.StatusOK, view)
}
