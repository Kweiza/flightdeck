package api

import (
	"encoding/json"
	"net/http"
	"net/url"
	"strings"

	"github.com/kweiza/flightdeck/internal/auth"
	"github.com/kweiza/flightdeck/internal/screen"
	"github.com/kweiza/flightdeck/internal/service"
	"github.com/kweiza/flightdeck/internal/store"
)

// 멱등 재생의 두 몫 - 내주기 전에 인가를 지금 주체로 다시 재는 것(ReplayRule · replayAuthorized)과, 기록에 담고 되살리는 응답의 꼴
// (RecordedResponse · ReplayedResponse).

// replayRule 은 재생 앞에서 지금 주체로 다시 잴 인가의 종류다.
type replayRule int

const (
	// replayAsIs 는 따로 잴 것이 없다(자격증명 · 화면 판정 · 세션 쓰기 재인가는 이 앞뒤에서 늘 잰다).
	replayAsIs replayRule = iota
	// replayNeedsAdmin 은 처음 처리가 관리자를 요구한 쓰기다(auth.RequireAdmin).
	replayNeedsAdmin
	// replayNeedsProjectAdmin 은 프로젝트 지우기 · 보관이다 - 처음 처리의 쓰기 Tx 와 같은 판정(auth.RequireProjectAdmin: 인증 단계와
	// 상관없이 관리자의 브라우저 로그인만)을 지금 주체로 다시 잰다. 프로젝트 행을 지우거나 그 표시 축을 바꾸는 라우트는 전부 이 갈래다
	// (TestProjectWritesAllPassTheProjectAdminJudgment 가 호출 그래프로 잰다).
	replayNeedsProjectAdmin
	// replayNeedsDeviceOwner 는 기기 철회다 - 관리자는 누구의 기기든, 계정은 자기 기기만(JudgeRevokeDevice).
	replayNeedsDeviceOwner
	// replayNeedsAssign 은 담당자 바꾸기다 - 소유자 · 관리자 · 지금 담당자만(service.CanAssign). 사람 동작과 같은 업무 트랜잭션 멱등이다
	// (txLedgerRule - 담당자 · 알림 · 응답이 한 Tx) - 같은 키의 재시도는 서비스가 지금 주체를 처음 처리가 본 담당자로 다시 잰 뒤(authorizeAssignReplay)
	// 첫 응답 바이트를 낸다.
	replayNeedsAssign
	// replayNeedsHumanAct 는 사람 동작이다(REST /act · 화면 /ui/act). 카드 부모와 같은 업무 트랜잭션 멱등이다(txLedgerRule) - 같은 키의
	// 재시도는 서비스가 지금 주체 · 지금 담당자 관문(authorizeHumanAct)을 지난 뒤 첫 응답 바이트를 낸다.
	replayNeedsHumanAct
	// replaySubprojectWrite 는 서브 프로젝트 쓰기다(REST 와 갈래 관리 화면의 /ui/subprojects - 같은 ReviseSubprojects). 미들웨어의 멱등 표는 이 라우트의 응답을 아무것도 남기지 않는다(KeepIdemResponse) -
	// 멱등은 개정 행이 정본이고, 같은 키의 재시도는 서비스가 처음부터 다시 지나 지금 주체로 인가를 다시 잰 뒤 그 개정을 재생한다.
	replaySubprojectWrite
	// replaySubprojectPin 은 카드의 서브 프로젝트 고정이다. 미들웨어의 멱등 표는 이 라우트의 응답을 아무것도 남기지 않는다
	// (KeepIdemResponse) - 첫 응답 바이트는 서비스가 고정과 같은 트랜잭션에서 공통 표에 남기고, 같은 키의 재시도는 서비스가 지금 인가 ·
	// 세션 · 명부 관문을 지난 뒤 그 바이트를 낸다.
	replaySubprojectPin
	// replayItemParent 는 카드의 부모 바꾸기다. 고정과 같은 업무 트랜잭션 멱등이다(txLedgerRule) - 같은 키의 재시도는 서비스가 지금
	// 계정 · 세션 관문을 지난 뒤 첫 응답 바이트를 낸다.
	replayItemParent
	// replayItemAdd 는 REST 등록이다(POST /api/v1/items). 보드의 새 카드와 같은 업무 트랜잭션 멱등이다(txLedgerRule, service.AddAsk) -
	// 같은 키의 재시도는 서비스가 지금 주체 · 세션 관문을 지난 뒤 첫 응답 바이트를 낸다.
	replayItemAdd
	// replayUIAdd 는 서버 보드의 새 카드다(/ui/add). 업무 트랜잭션 멱등이다(txLedgerRule) - 같은 키의 재시도는 서비스가 지금 주체 관문
	// (requireWriterAs)을 지난 뒤 첫 응답 바이트를 낸다.
	replayUIAdd
	// replayUIRecover 는 서버 보드의 회수 셋이다(/ui/reclaim · /ui/lane-release · /ui/drop). 업무 트랜잭션 멱등이다(txLedgerRule) - 같은
	// 키의 재시도는 서비스가 첫 응답의 대상 세션으로 회수 판정(AuthorizeReclaim)을 지금 주체로 다시 잰 뒤 첫 응답 바이트를 낸다.
	replayUIRecover
	// replayUIParent 는 서버 보드의 부모 묶기 · 떼기다(/ui/parent). 카드 부모와 같은 서비스(SetItemParent)의 업무 트랜잭션 멱등이다
	// (txLedgerRule) - 같은 키의 재시도는 서비스가 지금 계정 관문을 지난 뒤 첫 응답 바이트를 낸다. 기록은 보드 이름 공간이다(BoardIdemKey).
	replayUIParent
	// replayUIView 는 서버 보드의 저장된 보기 · 탭 자리 쓰기다(/ui/views · /ui/view-prefs). 업무 트랜잭션 멱등이다(txLedgerRule) - 같은 키의
	// 재시도는 서비스가 지금 계정 관문(RequireActor · permitView)을 지난 뒤 첫 응답 바이트를 낸다. 기록은 보드 이름 공간이다(BoardIdemKey).
	replayUIView
	// replayHandoff 는 물은 세션 넘기기다(/api/v1/handoffs · /ui/handoff). 업무 트랜잭션 멱등이다(txLedgerRule) - 같은 키의 재시도는 서비스가
	// 첫 응답의 카드마다 지금 주체로 사람 동작 인가와(쥠을 풀었던 카드면) 회수 인가를 다시 잰 뒤 첫 응답 바이트를 낸다. 기록은 보드 이름
	// 공간이다(BoardIdemKey).
	replayHandoff
	// replayDeviceAPI 는 기기 API 의 쓰기 둘이다(세션 목록 PUT · 시도 결과 보고). 미들웨어의 멱등 표는 이 라우트의 응답을 아무것도 남기지
	// 않는다(KeepIdemResponse) - 멱등은 업무가 정본이다(같은 번호 · 같은 본문 → unchanged, 같은 임대 · 같은 끝값 → unchanged). 같은 키의
	// 재시도는 처음부터 다시 지나 지금 자격 · 소유권 · 점유(보고의 ①~③)를 다시 잰다.
	replayDeviceAPI
	// replayDelivery 는 보드 답의 전달 보고 둘이다(/api/v1/deliveries/{id}/emitted · /received). 사람 동작과 같은 업무 트랜잭션 멱등이다
	// (txLedgerRule) - 같은 키의 재시도는 서비스가 지금 대화 증명 · 받을 대화(deliveryOfMine)를 다시 잰 뒤 첫 응답 바이트를 낸다.
	replayDelivery
)

// 재생 앞에서 다시 잴 라우트의 패턴이다. 등록 글자(routes)와 같아야 한다 - TestReplayRuleNamesRegisteredRoutes 가 mux 로 잰다.
const (
	projectRemovePattern = "POST /api/v1/projects/{id}/remove"
	// adminProjectRemovePattern 은 관리 화면의 프로젝트 지우기다(replayNeedsProjectAdmin - 화면 판정 AccountScreenWrite 도 따로 잰다).
	adminProjectRemovePattern = "POST " + adminProjectRemovePath
	// adminAttachmentPurgePattern 은 관리 화면의 첨부 지우기다 - 되돌릴 수 없는 지우기라 프로젝트 지우기와 같은 판정(replayNeedsProjectAdmin)을
	// 다시 잰다(service.Attachments.Purge 의 첫머리 · 쓰기 Tx 와 같은 auth.RequireProjectAdmin).
	adminAttachmentPurgePattern = "POST " + adminAttachmentPurgePath
	accountPatchPattern         = "PATCH /api/v1/admin/accounts/{id}"
	deviceRevokePattern         = "POST /api/v1/devices/{id}/revoke"
	// subprojectWritePattern 은 서브 프로젝트 쓰기 라우트다(replaySubprojectWrite).
	subprojectWritePattern = "POST /api/v1/projects/{id}/subprojects"
	// subprojectPinPattern 은 카드 고정 라우트다(replaySubprojectPin).
	subprojectPinPattern = "POST /api/v1/items/{id}/subproject"
	// itemAddPattern 은 REST 등록 라우트다(replayItemAdd).
	itemAddPattern = "POST /api/v1/items"
	// itemAddCardPattern 은 카드 칸이 있는 REST 등록 라우트다(replayItemAdd - 같은 업무 트랜잭션 멱등).
	itemAddCardPattern = "POST /api/v1/items/card"
	// itemParentPattern 은 카드 부모 라우트다(replayItemParent).
	itemParentPattern = "POST /api/v1/items/{id}/parent"
)

// ReplayRule 은 재생할 쓰기가 처음 처리에서 지난 인가가 무엇인가다. 순수 함수다. pattern 은 mux 가 이 요청에 실제로 고른 라우트
// 패턴이다(mux.Handler) - 경로를 따로 쪼개 가르면 `%2F` 를 품은 id 같은 꼴에서 라우터가 고른 동작과 어긋나 재검사가 빠진다.
// web 의 라우트는 api mux 의 Fallback("/") 뒤라 패턴이 "/" 이므로 그 갈래만 경로로 가른다(web 의 mux 도 그 경로를 그대로 맞춘다).
func ReplayRule(method, pattern, urlPath string) replayRule {
	switch pattern {
	case projectRemovePattern, adminProjectRemovePattern, adminAttachmentPurgePattern, uiProjectViewPattern:
		return replayNeedsProjectAdmin
	case accountPatchPattern:
		return replayNeedsAdmin
	case deviceRevokePattern:
		return replayNeedsDeviceOwner
	case itemAssignPattern, uiAssignPattern:
		return replayNeedsAssign
	case itemActPattern, uiActPattern:
		return replayNeedsHumanAct
	case uiAddPattern:
		return replayUIAdd
	case itemAddPattern, itemAddCardPattern:
		return replayItemAdd
	case uiReclaimPattern, uiLaneReleasePattern, uiDropPattern:
		return replayUIRecover
	case uiParentPattern:
		return replayUIParent
	case handoffPattern, uiHandoffPattern:
		return replayHandoff
	case uiViewsPattern, uiViewPrefsPattern:
		return replayUIView
	case subprojectWritePattern, uiSubprojectsPattern:
		return replaySubprojectWrite
	case subprojectPinPattern:
		return replaySubprojectPin
	case itemParentPattern:
		return replayItemParent
	case deviceSessionsPattern, attemptReportPattern:
		return replayDeviceAPI
	case deliveryEmittedPattern, deliveryReceivedPattern:
		return replayDelivery
	case "/":
		if method == http.MethodPost && urlPath == screen.ProjectViewPath {
			return replayNeedsProjectAdmin // 서버 보드의 /ui/project-view 와 같은 쓰기 - service.SetProjectView
		}
	}
	return replayAsIs
}

// replayAuthorized 는 재생 앞에서 그 쓰기의 인가를 지금 주체로 다시 잰다 - 처음 처리의 쓰기 Tx 가 쓰는 것과 같은 판정이다
// (auth.RequireAdmin · RequireProjectAdmin · JudgeRevokeDevice). 강등 · 끄기 뒤의 같은 키가 옛 성공을 받지 못하게. 거절이면 그 응답을 쓰고 거짓이다.
//
// status 는 저장된 응답의 상태다. 업무 트랜잭션 멱등 라우트(assign · 사람 동작 · 고정 …)는 여기 닿지 않고, 닿으면 닫히는 쪽이다
// (assign 은 성공 재생을 거절한다 - 재생 판정은 서비스의 업무 트랜잭션 한 벌이다).
//
// rule 은 이 요청의 라우트 종류다(routeRule - 멱등 저장 판정 KeepIdemResponse 와 같은 값).
func (s *server) replayAuthorized(w http.ResponseWriter, r *http.Request, rule replayRule, p auth.Principal, body []byte, status int) bool {
	switch rule {
	case replayNeedsAdmin:
		if err := auth.RequireAdmin(p); err != nil {
			s.fail(w, r, err)
			return false
		}
	case replayNeedsProjectAdmin:
		if err := auth.RequireProjectAdmin(p); err != nil {
			s.fail(w, r, err)
			return false
		}
	case replayNeedsDeviceOwner:
		if s.st == nil {
			s.writeError(w, r, noLedger)
			return false
		}
		id, ok := PatternValue(deviceRevokePattern, r.URL.EscapedPath(), "id")
		if !ok {
			s.writeError(w, r, revokeForbidden)
			return false
		}
		owner, err := s.st.MachineOwner(r.Context(), id)
		if err != nil {
			s.fail(w, r, err)
			return false
		}
		if !JudgeRevokeDevice(p, owner) {
			s.writeError(w, r, revokeForbidden)
			return false
		}
	case replayNeedsAssign:
		// 이 라우트의 응답은 멱등 표에 안 남아(업무 트랜잭션 멱등 - 재생 판정은 service.authorizeAssignReplay 한 벌) 여기 닿지 않는다. 닿으면
		// (판정이 바뀐 판) 성공의 재생을 거절한다 - 닫히는 쪽이다. 재생 판정을 두 벌 두지 않는다.
		if status < 200 || status >= 300 {
			return true
		}
		s.fail(w, r, &service.AssignForbiddenError{Reason: "담당자 바꾸기의 재생은 업무 트랜잭션이 한다 - 미들웨어 기록의 성공은 내주지 않는다"})
		return false
	case replayItemAdd:
		// 이 라우트의 응답은 멱등 표에 안 남아(업무 트랜잭션 멱등) 여기 닿지 않는다. 닿으면(판정이 바뀐 판) 성공의 재생을 거절한다 - 닫히는 쪽이다.
		if status < 200 || status >= 300 {
			return true
		}
		s.writeError(w, r, Classified{Status: http.StatusConflict, Code: "idempotency_conflict",
			Message:  "등록의 재생은 업무 트랜잭션이 한다 - 미들웨어 기록의 성공은 내주지 않는다",
			Guidance: "새 키로 다시 등록하기 전에 fd show 로 카드가 있는지 봐라."})
		return false
	case replayHandoff:
		// 이 라우트의 응답은 멱등 표에 안 남아(업무 트랜잭션 멱등 - 재생 판정은 service.reauthorizeHandoff 한 벌) 여기 닿지 않는다. 닿으면
		// (판정이 바뀐 판) 성공의 재생을 거절한다 - 닫히는 쪽이다. 재생 판정을 두 벌 두지 않는다.
		if status < 200 || status >= 300 {
			return true
		}
		s.fail(w, r, &service.HumanActForbiddenError{Action: "handoff", Reason: "넘기기의 재생은 업무 트랜잭션이 한다 - 미들웨어 기록의 성공은 내주지 않는다"})
		return false
	case replayDelivery:
		// 이 라우트의 응답은 멱등 표에 안 남아(업무 트랜잭션 멱등 - 재생 판정은 서비스의 deliveryOfMine 한 벌) 여기 닿지 않는다. 닿으면
		// (판정이 바뀐 판) 성공의 재생을 거절한다 - 닫히는 쪽이다. 재생 판정을 두 벌 두지 않는다.
		if status < 200 || status >= 300 {
			return true
		}
		s.fail(w, r, &service.DeliveryRefusedError{Status: http.StatusForbidden, Code: service.CodeDeliveryForbidden,
			Reason: "전달 보고의 재생은 업무 트랜잭션이 한다 - 미들웨어 기록의 성공은 내주지 않는다"})
		return false
	case replayNeedsHumanAct:
		// 이 라우트의 응답은 멱등 표에 안 남아(KeepIdemResponse - 업무 트랜잭션 멱등) 여기 닿지 않는다. 닿으면(판정이 바뀐 판) 처음 처리와
		// 같은 인가를 지금 주체 · 지금 담당자로 다시 잰다 - 닫히는 쪽이다.
		if status < 200 || status >= 300 {
			return true // 거절의 재생은 쓰기가 아니다
		}
		in, ok := replayActInput(r, body) // 못 읽는 본문은 처음 처리 때 400 이었다 - 모르는 동작은 판정이 거절한다
		if !ok {
			s.fail(w, r, &service.HumanActForbiddenError{Action: in.Action, Reason: "재생할 항목을 경로에서 못 읽었다"})
			return false
		}
		if err := s.svc.AuthorizeHumanAct(r.Context(), in); err != nil {
			s.fail(w, r, err)
			return false
		}
	case replaySubprojectWrite, replaySubprojectPin:
		// 이 라우트의 응답은 멱등 표에 안 남아(KeepIdemResponse) 여기 닿지 않는다. 닿으면(판정이 바뀐 판) 처음 처리와 같은 인가를 지금
		// 주체로 다시 잰다 - 닫히는 쪽이다.
		if v := service.CanReviseSubprojects(p); !v.OK {
			s.fail(w, r, &service.SubprojectForbiddenError{Reason: v.Reason})
			return false
		}
	case replayItemParent, replayUIParent:
		// 고정과 같다 - 닿지 않는 갈래이고, 닿으면 처음 처리와 같은 계정 주체 판정을 지금 주체로 다시 잰다(닫히는 쪽).
		if v := service.CanSetItemParent(p); !v.OK {
			s.fail(w, r, &store.ParentGateError{Code: store.CodeParentForbidden, Reason: v.Reason})
			return false
		}
	case replayUIView:
		// 고정과 같다 - 닿지 않는 갈래이고, 닿으면 처음 처리와 같은 계정 주체 판정을 지금 주체로 다시 잰다(닫히는 쪽).
		if err := service.PermitView(p); err != nil {
			s.fail(w, r, err)
			return false
		}
	}
	return true
}

// replayActInput 은 재생할 사람 동작의 입력이다 - 처음 처리와 같은 자리 · 같은 함수로 짓는다: REST(/api/v1/items/{id}/act)는 경로의
// id 와 actRequest.input, 화면(/ui/act)은 본문의 id 와 uiActRequest.input. 갈래는 경로 글자로 가른다 - 이 함수는 ReplayRule 이
// replayNeedsHumanAct 를 고른 요청에서만 불리고, 그 둘 중 /ui/act 패턴이 맞는 요청의 푼 경로는 정확히 uiActPath 다.
func replayActInput(r *http.Request, body []byte) (service.HumanActInput, bool) {
	var b uiActRequest
	_ = json.Unmarshal(body, &b)
	if r.URL.Path == uiActPath {
		return b.input(), true
	}
	id, ok := PatternValue(itemActPattern, r.URL.EscapedPath(), "id")
	return b.actRequest.input(id), ok
}

// routeRule 은 mux 가 이 요청에 실제로 고른 라우트의 종류다(ReplayRule). 멱등 미들웨어가 한 번 재서 재생의 재인가(replayAuthorized)와
// 저장 판정(KeepIdemResponse)에 같은 값을 넘긴다.
func (s *server) routeRule(r *http.Request) replayRule {
	pattern := ""
	if s.mux != nil {
		_, pattern = s.mux.Handler(r)
	}
	return ReplayRule(r.Method, pattern, r.URL.Path)
}

// PatternValue 는 mux 가 pattern 으로 맞춘 경로에서 {name} 마디의 값이다. 순수 함수다. 재생은 라우팅 앞이라 r.PathValue 가 아직
// 비어 있어, mux 와 같은 방식으로 구한다: 이스케이프된 경로를 `/` 로 나눠 패턴과 같은 자리의 마디를 그 마디만 푼다. 접두 · 접미 글자로
// 잘라 내면 고정 마디가 이스케이프된 꼴(`/api/v1/devic%65s/…`)에서 mux 가 준 값과 어긋난다. 마디 수가 다르거나 풀 수 없으면 거짓이다.
func PatternValue(pattern, escapedPath, name string) (string, bool) {
	if _, p, ok := strings.Cut(pattern, " "); ok {
		pattern = p
	}
	want, got := strings.Split(pattern, "/"), strings.Split(escapedPath, "/")
	if len(want) != len(got) {
		return "", false
	}
	for i, seg := range want {
		if seg == "{"+name+"}" {
			v, err := url.PathUnescape(got[i])
			return v, err == nil
		}
	}
	return "", false
}

// replayLocationType 은 리다이렉트 응답을 멱등 기록에 담을 때의 꼴이다. 기록 표에는 Location 칸이 없어(상태 · 꼴 · 본문뿐) 목적지를
// 본문 자리에 싣고 이 꼴로 표시한다 - 칸을 더하면 스키마가 오른다. 이 꼴을 모르는 옛 판이 재생하면 Location 없는 3xx 와 목적지
// 글이 나간다(이 판 전의 재생과 같은 모양이라 새로 깨지는 것은 없다).
const replayLocationType = "application/x-fd-replay-location"

// RecordedResponse 는 멱등 기록에 담을 꼴과 본문이다. 순수 함수다. 3xx 에 Location 이 있으면 그 목적지를 담는다 - 화면 폼의 처음
// 응답은 303 이라, 목적지 없이 담으면 재생이 브라우저를 아무 데로도 못 돌려보낸다. 폼 POST 의 리다이렉트 본문은 비어 있어 버릴 것이 없다.
func RecordedResponse(status int, h http.Header, body []byte) (ctype string, recorded []byte) {
	if loc := h.Get("Location"); status >= 300 && status < 400 && loc != "" {
		return replayLocationType, []byte(loc)
	}
	return h.Get("Content-Type"), body
}

// ReplayedResponse 는 기록에서 되살린 응답이다. 순수 함수다. RecordedResponse 가 목적지를 담았으면 그것을 Location 으로 돌려준다.
func ReplayedResponse(status int, ctype string, body []byte) (location, outType string, out []byte) {
	if ctype == replayLocationType && status >= 300 && status < 400 {
		return string(body), "text/plain; charset=utf-8", nil
	}
	return "", ctype, body
}
