package api

import (
	"errors"
	"fmt"
	"net/http"
	"strings"

	"github.com/kweiza/flightdeck/internal/auth"
	"github.com/kweiza/flightdeck/internal/board"
	"github.com/kweiza/flightdeck/internal/judge"
	"github.com/kweiza/flightdeck/internal/model"
	"github.com/kweiza/flightdeck/internal/service"
	"github.com/kweiza/flightdeck/internal/store"
)

// 오류 표면 — **원인 전문은 로그로, 고칠 거리는 응답으로.**
//
// ★ 이 파일의 규율 하나: 응답 문구를 err.Error() 에서 만들지 않는다.
// 오류 문자열에는 SQL·파일 경로·드라이버 이름·Go 타입명이 섞여 들어오고,
// 그것을 그대로 내보내면 무인증으로 열려 있는 표면에서 서버 내부가 새어 나간다.
// 대신 **타입이 이미 들고 있는 도메인 필드**로 문구를 조립한다 — 그러면 새는 것이
// 검사로 막히는 것이 아니라 구조적으로 불가능해진다.
//
// 도메인 식별자(프로젝트·항목·세션 id)는 뺄 수 없다. 점유자를 못 내면
// "누구에게 물어야 하나"에 답이 없어지고, 그것이 이 제품이 없애려는 바로 그 추측이다.

// ErrorBody 는 오류 응답 본문이다.
type ErrorBody struct {
	Error ErrorDetail `json:"error"`
}

// ErrorDetail 은 소비자가 읽는 오류 하나다.
//
// RequestID 가 여기 있는 이유: 응답과 서버 로그를 잇는 유일한 열쇠다.
// 원인 전문을 응답에서 뺀 대가로 반드시 있어야 하는 축이다.
type ErrorDetail struct {
	Code      string `json:"code"`
	Message   string `json:"message"`
	Guidance  string `json:"guidance,omitempty"`
	RequestID string `json:"request_id"`
	// Current 는 낡은 기대값 거절(사람 동작의 409)이 싣는 지금 표지다. 화면이 그것으로 다시 그린 뒤 사람에게 다시 묻는다.
	// 인가를 지난 거절에만 실린다(service.HumanActConflictError).
	Current any `json:"current,omitempty"`
	// Problems 는 카드 규약 거절(400 card_convention)의 곳마다 하위 코드 · 자리 · 까닭 · 고친 꼴이다(글은 가린 뒤).
	Problems []board.Problem `json:"problems,omitempty"`
}

// Classified 는 오류 하나의 분류 결과다.
//
// Internal=true 면 원인 전문을 응답에 싣지 않고 로그로만 낸다.
// 이 축을 불리언 하나로 두는 이유는, "설명해도 되는 실패"와 "설명하면 새는 실패"가
// 상태코드와 1:1 이 아니기 때문이다(400 인데 내부 문자열이 섞인 오류가 존재한다).
type Classified struct {
	Status   int
	Code     string
	Message  string
	Guidance string
	Internal bool
	// Current 는 응답 본문의 current 다(ErrorDetail.Current). nil 이면 안 싣는다.
	Current any
	// Problems 는 응답 본문의 problems 다(ErrorDetail.Problems - 카드 규약 거절).
	Problems []board.Problem
	// RetryAfter 는 Retry-After 머리(초)다. 0 이면 안 싣는다. 다시 보내면 설 수 있는 일시 거절(503 · 429)이 싣고, 머리는 writeError 한
	// 자리가 단다 - 거절을 짓는 쪽마다 머리를 따로 달지 않는다.
	RetryAfter int
}

// ledgerRetryAfterS 는 원장 트랜잭션의 일시 실패(잠금 못 얻음 · 직렬화 실패) 503 의 Retry-After(초)다.
const ledgerRetryAfterS = 2

// classifyTxFault 는 트랜잭션 결함(*store.TxFault) 하나를 응답으로 옮긴다. 순수 함수다.
//
// 다시 보내면 풀리는 둘만 503 + Retry-After 다 - 잠금을 lock_timeout 안에 못 얻었다(55P03 · SQLite BUSY), 본 스냅숏이 그새 낡았다
// (40001). 그 요청의 트랜잭션은 롤백됐고 5xx 는 멱등 기록에 안 남으므로, 같은 요청(같은 멱등 키)을 다시 보내면 처음부터 다시 판정된다.
// 교착(40P01)은 잠금 순서의 결함이고 버려진 트랜잭션(25P02)은 서버 결함이라 다시 보내라는 처방이 아니다 - 공통 500 으로 남긴다.
//
// 둘 다 Internal 이다: 문구는 고정이라 새는 것이 없고, 원인(SQLSTATE)은 로그로 남아 잦은 몰림을 운영이 본다.
func classifyTxFault(err error) (Classified, bool) {
	var fault *store.TxFault
	if !errors.As(err, &fault) {
		return Classified{}, false
	}
	switch fault.Kind {
	case store.FaultLockUnavailable:
		return Classified{Status: http.StatusServiceUnavailable, Code: "ledger_busy",
			Message:  "원장 잠금을 기한 안에 못 받았다(다른 쓰기가 몰렸다)",
			Guidance: "Retry-After 뒤 같은 요청(같은 멱등 키)을 다시 보낸다.", Internal: true, RetryAfter: ledgerRetryAfterS}, true
	case store.FaultSerialization:
		return Classified{Status: http.StatusServiceUnavailable, Code: "ledger_serialization",
			Message:  "원장의 다른 트랜잭션과 엇갈려 이 요청의 트랜잭션을 끝내지 못했다",
			Guidance: "Retry-After 뒤 같은 요청(같은 멱등 키)을 다시 보낸다.", Internal: true, RetryAfter: ledgerRetryAfterS}, true
	}
	return Classified{}, false
}

// PeriodGuidance 는 400 bad_period(기간 from · to 를 못 읽음 · 원장 단위로 못 옮김)의 처방이다. 질의 문자열의 `+` 는 공백으로 읽히므로
// 시간대 오프셋은 %2B 로 보내야 한다(화면은 Z 순간을 퍼센트 인코딩해 보낸다).
const PeriodGuidance = "예: 2026-01-31T15:00:00Z(시간대를 붙인 순간 · 소수부는 마이크로초까지 · 0000~9999년). 시간대 오프셋의 + 는 %2B 로 " +
	"보내라(그대로 보내면 공백이 된다). 날짜만 고르려면 그 지역 자정의 순간을 보내라."

// ClassifyError 는 하류 오류를 소비자가 읽을 응답으로 옮긴다. 순수 함수다.
//
// 아는 타입만 문구를 만들고 **나머지는 전부 500 + 고정 문구**다.
// 화이트리스트가 아니라 블랙리스트로 두면(= 아는 것만 가리고 나머지는 통과)
// 새 오류 타입이 생기는 날 조용히 새기 시작한다.
func ClassifyError(err error) Classified {
	if err == nil {
		return Classified{Status: http.StatusOK, Code: "ok", Message: "오류가 없다"}
	}

	// 트랜잭션 결함 - 다른 타입이 감쌌어도 그 요청의 트랜잭션은 커밋되지 않았다. 다시 보내면 풀리는 것은 503 + Retry-After.
	if c, ok := classifyTxFault(err); ok {
		return c
	}

	// 첨부 표면의 확정 거절(service.AttachmentError) - 상태 · 코드 · Retry-After 를 그대로 옮긴다.
	var att *service.AttachmentError
	if errors.As(err, &att) {
		return Classified{Status: att.Status, Code: att.Code, Message: att.Message, Current: att.Current, RetryAfter: att.RetryAfter}
	}

	// 관측 올리기(PUT /api/v1/observations)의 거절. 꼴 · 답 묶음 거절은 코드와 칸 이름 · 사유만 싣는다(경로 원문 · 자격 지문을 안 싣는다).
	var obsForbidden *service.ObsForbiddenError
	if errors.As(err, &obsForbidden) || errors.Is(err, store.ErrObsPrincipal) {
		reason := "관측은 계정 기기 토큰 주체가 자기 기기 좌표로만 한다"
		if obsForbidden != nil {
			reason = obsForbidden.Reason
		}
		return Classified{Status: http.StatusForbidden, Code: "observation_forbidden", Message: reason,
			Guidance: "관측은 계정에 묶인 기기 토큰(Authorization: Bearer)으로 올린다: fd login."}
	}
	var obsRefused *judge.ObsRefusal
	if errors.As(err, &obsRefused) {
		return Classified{Status: http.StatusBadRequest, Code: obsRefused.Code, Message: obsRefused.Detail,
			Guidance: "아무것도 안 적었다. 그 칸을 고쳐 새 seq 로 다시 채집해 보낸다."}
	}
	var obsSeq *service.ObsSeqReusedError
	if errors.As(err, &obsSeq) {
		return Classified{Status: http.StatusConflict, Code: "obs_seq_reused", Message: obsSeq.Error(),
			Guidance: "seq 카운터를 되감았다. 카운터를 잃었으면 fd login 으로 토큰을 다시 받는다(새 세대)."}
	}
	var obsSchema *store.ObsSchemaError
	if errors.As(err, &obsSchema) {
		return Classified{Status: http.StatusServiceUnavailable, Code: "obs_schema_mismatch",
			Message: "원장 판이 이 서버의 판과 달라 관측을 적재하지 않았다(판올림 · 내림 중)", Guidance: "다음 계기에 새로 채집해 보낸다."}
	}

	// 검색어가 상한보다 길다. 질의를 돌리기 전에 거절한 입력 오류라 400 이다.
	var longSearch *store.SearchQueryTooLongError
	if errors.As(err, &longSearch) {
		return Classified{
			Status:   http.StatusBadRequest,
			Code:     "search_query_too_long",
			Message:  longSearch.Error(),
			Guidance: "검색어를 줄여 다시 보내라.",
		}
	}

	// 기간의 한 끝이 원장 표기(마이크로초 · 4자리 해)로 손실 없이 옮겨지지 않는다. 질의를 돌리기 전에 거절한 입력 오류라 400 이다
	// (화면 경로가 RFC 3339 를 못 읽은 것과 같은 코드 - 고칠 것이 같은 자리다).
	var bound *store.PeriodBoundError
	if errors.As(err, &bound) {
		return Classified{
			Status:   http.StatusBadRequest,
			Code:     "bad_period",
			Message:  bound.Error(),
			Guidance: PeriodGuidance,
		}
	}

	// 입력 규칙(nulesc.Input · Fields)이나 원장 칸 관문(store.CellRefusal)이 거절한 글 하나. 쓰기 전에 거절한 입력 오류라 400 이다.
	// 문구는 거절 갈래와 글의 자리(칸 이름 · 번호, 요청이 보낸 JSON 의 키, 원장 칸과 행 좌표)로만 만든다.
	if c, ok := classifyRefusal(err); ok {
		return c
	}

	// project · kind 가 이벤트 인덱스의 키 상한보다, 새로 쓸 세션의 cc_session_id 가 세션 행 cc 의 상한보다 길다. 쓰기 전에 거절한 입력 오류라
	// 400 이다(store.eventKeyRefusal · sessionCCRefusal).
	var longKey *store.KeyTooLongError
	if errors.As(err, &longKey) {
		return Classified{
			Status:   http.StatusBadRequest,
			Code:     "key_too_long",
			Message:  longKey.Error(),
			Guidance: "그 값을 줄여 다시 보내라(project 는 저장소 디렉토리 이름, cc_session_id 는 하네스의 대화 id 다).",
		}
	}

	// 세션 몫의 쓰기를 남의 기기 토큰이 부른 것이다(service.CanActOnSession). 아무것도 쓰기 전의 거절이다.
	var forbidden *service.SessionForbiddenError
	if errors.As(err, &forbidden) {
		return Classified{
			Status:   http.StatusForbidden,
			Code:     "session_not_yours",
			Message:  forbidden.Error(),
			Guidance: forbidden.Guidance(),
		}
	}

	// 회수 표면(선점 · 줄 행 회수)을 다른 계정의 주체가 불렀다(service.CanReclaim). 아무것도 쓰기 전의 거절이다.
	var reclaim *service.ReclaimForbiddenError
	if errors.As(err, &reclaim) {
		return Classified{
			Status:   http.StatusForbidden,
			Code:     "reclaim_forbidden",
			Message:  reclaim.Error(),
			Guidance: "회수는 서버 소유자 · 관리자, 또는 그 세션과 같은 계정이 한다. 그 계정의 사람이나 관리자에게 맡겨라.",
		}
	}

	// 알림 표면을 이 주체가 못 쓴다(service.CanUseNotifications). 알림 · 카드를 읽기 전의 거절이라 아무것도 안 싣는다.
	var notifyForbidden *service.NotificationForbiddenError
	if errors.As(err, &notifyForbidden) {
		return Classified{
			Status:   http.StatusForbidden,
			Code:     service.CodeNotificationForbidden,
			Message:  notifyForbidden.Error(),
			Guidance: "알림은 계정의 것이다. 계정 기기 토큰(fd login)으로 읽고 친다 - 공용 토큰 · 무인증 · 화면 쿠키로는 못 읽는다.",
		}
	}

	// 원장 초인종의 거절(judge.DeviceRefusal - 원장 발송 표지 · 기기 API 의 꼴 · 소유권 · 점유 · 번호 · 보고). 코드 하나에 상태 하나이고
	// (judge.DeviceStatus), 판정이 실은 지금 표지(agent_conflict 의 retry_after_s · attempt_forbidden · attempt_settled 의 시도 id ·
	// session_forbidden · bad_sessions 의 세션 id)를 error.current 로 낸다. 늘 쓰기 0 이다.
	var device *judge.DeviceRefusal
	if errors.As(err, &device) {
		c := Classified{Status: device.Status(), Code: device.Code, Message: device.Reason, Guidance: deviceGuidance[device.Code]}
		if device.Current != nil {
			c.Current = device.Current
		}
		return c
	}

	// 기기 시도 목록 물음이 틀렸다(agent · gen · after · limit). 읽기 전의 거절이다.
	var deviceQuery *service.DeviceQueryError
	if errors.As(err, &deviceQuery) {
		return badRequest("bad_query", deviceQuery.Error(), "agent 는 상태 폴더의 id, gen 은 세션 목록 PUT 이 준 세대, after 는 앞 쪽의 마지막 id, "+
			"limit 은 1 이상 100 이하다. 인자마다 한 번 실어라.")
	}

	// 알림 목록 물음이 틀렸다(state · limit · before). 읽기 전의 거절이다.
	var notifyQuery *service.NotifyQueryError
	if errors.As(err, &notifyQuery) {
		return badRequest("bad_query", notifyQuery.Error(), "state=unacked|all, limit 은 1 이상 200 이하, before 는 받은 next 값을 그대로 실어라.")
	}

	// 담당자를 바꿀 수 없는 주체다(service.CanAssign). 아무것도 쓰기 전의 거절이다.
	var assignForbidden *service.AssignForbiddenError
	if errors.As(err, &assignForbidden) {
		return Classified{
			Status:   http.StatusForbidden,
			Code:     "assign_forbidden",
			Message:  assignForbidden.Error(),
			Guidance: "담당자는 서버 소유자 · 관리자, 또는 그 카드의 지금 담당자가 바꾼다. 공용 토큰이면 fd login 으로 기기 토큰을 받아라.",
		}
	}

	// 담당자 쓰기가 지금 원장 상태 때문에 설 수 없다(닫힌 항목 · 꺼진 대상 계정 · 담당자로 정할 계정 없음). 쓰기 전의 거절이다.
	var assignRefused *service.AssignRefusedError
	if errors.As(err, &assignRefused) {
		return Classified{
			Status:   http.StatusConflict,
			Code:     assignRefused.Code,
			Message:  assignRefused.Error(),
			Guidance: assignRefused.Guidance,
		}
	}

	// 조건부 개정(expected_body_sha256 · expected_open)이 지금 원장과 안 맞았다. 아무것도 쓰기 전의 거절이다.
	var amendCond *store.AmendConditionError
	if errors.As(err, &amendCond) {
		return Classified{Status: http.StatusConflict, Code: amendCond.Code, Message: amendCond.Error(),
			Guidance: "지금 본문을 다시 읽고 다시 판단해라 - 남이 고친 본문 · 닫힌 항목을 덮지 않는다."}
	}

	// 사람 동작(service.HumanAct)의 거절 셋. 모두 아무것도 쓰기 전이다. 코드는 서비스가 정한 것 그대로다(service.Code*).
	var actBad *service.HumanActBadRequestError
	if errors.As(err, &actBad) {
		return Classified{Status: http.StatusBadRequest, Code: actBad.Code, Message: actBad.Error(), Guidance: actBad.Guidance}
	}
	var actForbidden *service.HumanActForbiddenError
	if errors.As(err, &actForbidden) {
		return Classified{
			Status:   http.StatusForbidden,
			Code:     "human_act_forbidden",
			Message:  actForbidden.Error(),
			Guidance: "고르기 · 했어 · 옮기기는 그 카드의 담당자 · 서버 소유자 · 관리자가 한다. 댓글은 누구나 남긴다.",
		}
	}
	var actConflict *service.HumanActConflictError
	if errors.As(err, &actConflict) {
		c := Classified{Status: http.StatusConflict, Code: actConflict.Code, Message: actConflict.Error(), Guidance: actConflict.Guidance}
		if actConflict.Current != nil { // nil 포인터를 any 에 담으면 omitempty 가 못 거른다(「current": null)
			c.Current = actConflict.Current
		}
		return c
	}

	// 보드 답 전달 보고(service.DeliveryEmitted · DeliveryReceived)의 거절. 모두 아무것도 쓰기 전이다. 상태 · 코드는 서비스가 정한 것 그대로다.
	// 대화 표지 쓰기(service.RecordSessionMark)의 거절 - 꼴 400 · 대화 바뀜 409. 모두 아무것도 쓰기 전이다.
	var markRefused *service.SessionMarkRefusedError
	if errors.As(err, &markRefused) {
		return Classified{Status: markRefused.Status, Code: markRefused.Code, Message: markRefused.Error(), Guidance: markRefused.Guidance}
	}

	// 끝 보고의 거절(service.ConversationEnded - 400 꼴 · 403 기기 토큰 아님 · 404 그 기기에서 증명 못 한 창 · 방문). 늘 쓰기 0 이다.
	var convEnd *service.ConversationEndError
	if errors.As(err, &convEnd) {
		return Classified{Status: convEnd.Status, Code: convEnd.Code, Message: convEnd.Error(), Guidance: convEnd.Guidance}
	}

	var delivery *service.DeliveryRefusedError
	if errors.As(err, &delivery) {
		return Classified{Status: delivery.Status, Code: delivery.Code, Message: delivery.Error(), Guidance: delivery.Guidance}
	}

	// 회수 셋(service.Reclaim · ReleaseLane · DropItem)의 꼴 거절 · 낡은 화면 거절. 둘 다 아무것도 쓰기 전이다.
	var recoverBad *service.RecoverBadRequestError
	if errors.As(err, &recoverBad) {
		return Classified{Status: http.StatusBadRequest, Code: recoverBad.Code, Message: recoverBad.Error(), Guidance: recoverBad.Guidance}
	}
	var recoverConflict *service.RecoverConflictError
	if errors.As(err, &recoverConflict) {
		return Classified{Status: http.StatusConflict, Code: recoverConflict.Code, Message: recoverConflict.Error(),
			Guidance: recoverConflict.Guidance, Current: recoverConflict.Current}
	}

	// 프로젝트 표시 축(service.SetProjectView)의 모르는 축 - 원장을 읽기 전이다.
	var viewAxis *service.ProjectViewAxisError
	if errors.As(err, &viewAxis) {
		return badRequest("bad_axis", viewAxis.Error(), "axis 는 "+strings.Join(service.ProjectViewAxes, " · ")+" 중 하나다.")
	}

	// 서브 프로젝트 쓰기(service.ReviseSubprojects)의 거절 셋. 모두 아무것도 쓰기 전이다. 코드는 서비스가 정한 것 그대로다.
	var subBad *service.SubprojectBadRequestError
	if errors.As(err, &subBad) {
		return Classified{Status: http.StatusBadRequest, Code: subBad.Code, Message: subBad.Error(), Guidance: subBad.Guidance}
	}
	var subForbidden *service.SubprojectForbiddenError
	if errors.As(err, &subForbidden) {
		return Classified{
			Status:   http.StatusForbidden,
			Code:     "subproject_forbidden",
			Message:  subForbidden.Error(),
			Guidance: "fd login 으로 기기 토큰을 받아라.",
		}
	}
	var subConflict *service.SubprojectConflictError
	if errors.As(err, &subConflict) {
		c := Classified{Status: http.StatusConflict, Code: subConflict.Code, Message: subConflict.Error(), Guidance: subConflict.Guidance}
		if subConflict.NotFound {
			c.Status = http.StatusNotFound
		}
		if subConflict.Current != nil { // nil 포인터를 any 에 담으면 omitempty 가 못 거른다
			c.Current = subConflict.Current
		}
		return c
	}

	// 서버 보드의 거르기 · 보기 꼴 거절(board.FilterError · ViewSpecError - 원장을 읽기 전)과 보기 · 탭 쓰기 거절(service.ViewError -
	// 쓰기 전). 코드는 그 타입이 정한 것 그대로다.
	var filterBad *board.FilterError
	if errors.As(err, &filterBad) {
		return badRequest(filterBad.Code, filterBad.Error(), "거르기 키는 "+strings.Join(board.FilterKeys, " · ")+" 이다(값의 꼴은 DESIGN 「서버 보드 거르기 · 질의」).")
	}
	var viewBad *board.ViewSpecError
	if errors.As(err, &viewBad) {
		return badRequest(board.CodeBadView, viewBad.Error(), "보기는 이름(1~80자) · 종류(kanban · table · timeline) · spec(filter · group · columns · sort)이다.")
	}
	var viewErr *service.ViewError
	if errors.As(err, &viewErr) {
		c := Classified{Status: viewErr.Status, Code: viewErr.Code, Message: viewErr.Error(), Guidance: viewErr.Guidance}
		if viewErr.Current != nil {
			c.Current = viewErr.Current
		}
		return c
	}

	// 세션을 열 수 없는 주체(화면 세션 · 부트스트랩 · 모르는 갈래)의 세션 열기다(service.JudgeSessionOpener).
	var opener *service.SessionOpenerError
	if errors.As(err, &opener) {
		return Classified{Status: http.StatusForbidden, Code: "session_opener_forbidden", Message: opener.Error(),
			Guidance: "세션은 기기 토큰(`fd login`)으로 연다."}
	}
	// 미등록 프로젝트의 세션 열기다(자동 등록은 마운트 주인 길 · 깃발일 때만). 등록하면 같은 요청이 선다(notReadyCodes).
	var unregistered *service.UnregisteredProjectError
	if errors.As(err, &unregistered) {
		return Classified{Status: http.StatusConflict, Code: service.CodeProjectUnregistered, Message: unregistered.Error(),
			Guidance: "저장소 안에서 `fd project register` 로 이 저장소를 서버에 등록한 뒤 다시 연다."}
	}
	// 세션 열기가 실은 저장소(루트 커밋)가 그 키의 프로젝트 지문과 맞지 않는다(judge.JudgeSessionRepo). 등록 거절과 같은 코드다.
	var repoMismatch *service.SessionRepoMismatchError
	if errors.As(err, &repoMismatch) {
		return Classified{Status: http.StatusConflict, Code: judge.RegCodeFingerprintMismatch, Message: repoMismatch.Error(),
			Guidance: "이 저장소는 그 키에 묶인 저장소가 아니다 - `fd project register --as <다른 키>` 로 다른 키에 등록한다."}
	}
	// 프로젝트 등록의 거절 - 주체(403)와 업무(지문이 다른 저장소 409, 꼴 400).
	var regForbidden *service.RegisterForbiddenError
	if errors.As(err, &regForbidden) {
		return Classified{Status: http.StatusForbidden, Code: "register_forbidden", Message: regForbidden.Error(),
			Guidance: "등록은 저장소가 있는 기기의 토큰(`fd login`)으로 한다."}
	}
	var suggestForbidden *service.SuggestForbiddenError
	if errors.As(err, &suggestForbidden) {
		return Classified{Status: http.StatusForbidden, Code: "suggest_forbidden", Message: suggestForbidden.Error(),
			Guidance: "제안은 저장소가 있는 기기의 토큰(`fd login`)으로 읽는다."}
	}
	var regRefused *service.ProjectRegisterError
	if errors.As(err, &regRefused) {
		c := Classified{Status: http.StatusBadRequest, Code: regRefused.Code, Message: regRefused.Error()}
		switch regRefused.Code {
		case judge.RegCodeFingerprintMismatch:
			c.Status = http.StatusConflict
			c.Guidance = "같은 키가 다른 저장소에 묶여 있다 - `fd project register --as <다른 키>` 로 다른 키를 쓴다."
		case judge.RegCodeAdoptForbidden:
			c.Status = http.StatusForbidden
			c.Guidance = "지문 없는 옛 프로젝트는 소유자 · 관리자 기기가 먼저 `fd project register` 한다 - 그 뒤에는 같은 저장소의 기기 누구나 등록이 맞는다."
		}
		return c
	}

	// 부모 관계 판정의 업무 거절(judge.PlanParent · PlanMoveParents · 자식 있는 항목 지우기 · 부모를 선행으로 거는 추가)과 부모 쓰기의
	// 쓰는 쪽 관문 거절(store.ParentGateError). 둘 다 아무것도 쓰기 전이다. 코드 · 상태는 판정 표 그대로다(judge.ParentStatus).
	var parentRefused *judge.ParentRefusal
	if errors.As(err, &parentRefused) {
		return Classified{Status: parentRefused.Status(), Code: parentRefused.Code, Message: parentRefused.Reason, Guidance: parentRefused.Guidance}
	}
	var parentGate *store.ParentGateError
	if errors.As(err, &parentGate) {
		return Classified{Status: parentGate.Status(), Code: parentGate.Code, Message: parentGate.Reason, Guidance: parentGate.Guidance}
	}

	// 이동의 자리 판정 거절(store.JudgeMove - 대상 비었음 · 항목 없음 · 이미 그 프로젝트 · 대상 없음 · id 충돌 · 선점 중). 아무것도 쓰기
	// 전이다. 코드 · 상태는 거절 표 그대로다(store.MoveRefusedError.Status). 문구는 호출자가 보낸 좌표와 판정 사유뿐이다.
	var moveRefused *store.MoveRefusedError
	if errors.As(err, &moveRefused) {
		return Classified{Status: moveRefused.Status(), Code: moveRefused.Code, Message: moveRefused.Error()}
	}

	// 카드 규약(service/card_convention.go). 입력 어긋남은 400 card_convention(곳마다 problems), 서버가 지은 본문의 다시 읽기 어긋남은
	// 500 card_compose_failed(서버 결함 - 고정 문구, 로그엔 자리 이름뿐), 조건부 개정의 첨부 밖 바꿈은 400 backfill_not_media_only.
	var cardBad *service.CardConventionError
	if errors.As(err, &cardBad) {
		return classifyCardConvention(cardBad)
	}
	var cardCompose *service.CardComposeError
	if errors.As(err, &cardCompose) {
		return Classified{Status: http.StatusInternalServerError, Code: "card_compose_failed", Internal: true,
			Message: "서버가 지은 카드 본문이 다시 읽기와 어긋나 쓰지 않았다 - 서버 결함이다"}
	}
	var backfill *service.BackfillNotMediaOnlyError
	if errors.As(err, &backfill) {
		return badRequest(service.CodeBackfillNotMediaOnly, backfill.Error(),
			"조건부 개정은 fd attach --backfill 전용이다 - 본문을 고치려면 POST /api/v1/items/{id}/amend 로.")
	}

	var refused *service.RefusedError
	if errors.As(err, &refused) {
		return Classified{
			Status:   http.StatusBadRequest,
			Code:     "refused",
			Message:  fmt.Sprintf("%s 거절: %s", refused.What, refused.ResponseReason()), // 응답 전용 덧말(Note)까지 - 이 응답에만 간다
			Guidance: refused.Guidance,
		}
	}

	var held *store.ClaimHeldError
	if errors.As(err, &held) {
		// 지금 쥔 쪽 · 그 끝 관측 · 넘겨받기 한 줄(Takeable)을 싣는 거절이라 멱등 표에 안 남긴다(KeepIdemResponse - codeClaimHeld).
		// 응답 글 · 처방은 store 의 한 자리다(같은 프로세스 MCP 와 같은 글) - 쥔 카드의 워크트리는 응답 전용 칸이라 메시지에만 있다.
		message, guidance := held.Message(), held.Guidance()
		return Classified{
			Status:   http.StatusConflict,
			Code:     codeClaimHeld,
			Message:  message,
			Guidance: guidance,
		}
	}

	// 넘겨받기 거절(service.Take - 409 take_refused · nothing_to_take). 아무것도 안 쓴 거절이고(Tx 되감김) 상태가 바뀌면 같은 요청이 선다 -
	// 멱등 표에 안 남긴다(service.TakeRefusalCodes). current 는 사유 코드다.
	var take *service.TakeRefusedError
	if errors.As(err, &take) {
		return Classified{Status: http.StatusConflict, Code: take.Code(), Message: take.Message(), Guidance: take.Guidance(), Current: take.Current()}
	}

	// 선점을 든 카드를 닫으려 했다(service.SetState). 아무것도 쓰기 전의 거절이다.
	var holds *store.SessionHoldsClaimsError
	if errors.As(err, &holds) {
		return Classified{
			Status:   http.StatusConflict,
			Code:     store.CodeSessionHoldsClaims,
			Message:  holds.Error(),
			Guidance: "선점을 먼저 풀어라 - 그 세션이면 fd finish <항목> 이나 fd pick --leave " + judge.ReasonPlaceholder + ", 끝난 남의 세션이면 사유를 달아 회수(" + judge.ReclaimCommand("", "") + ")한 뒤 닫아라.",
		}
	}

	// 레인 · 줄 행을 든 카드를 비었을 때만 닫기로 닫으려 했다(service.CloseIdle - 잠금 안 보유물 셈). 아무것도 쓰기 전의 거절이고 카드는 열린 채
	// 점유자로 보인다 - 보유물을 풀면 같은 요청이 선다(notReadyCodes).
	var idleWork *store.SessionHoldsWorkError
	if errors.As(err, &idleWork) {
		return Classified{
			Status:   http.StatusConflict,
			Code:     store.CodeSessionHoldsWork,
			Message:  idleWork.Error(),
			Guidance: "이 카드는 레인 · 랜딩 줄을 든 채라 열어 둔다 - 그 세션이 land 를 끝내거나(land result) 사람이 fd lane release --row <행> --reason \"…\" 로 푼 뒤에 닫힌다.",
		}
	}

	// 늦게 닿은 종료 훅의 비었을 때만 닫기가 그 사이 다른 대화로 옮겨진 카드를 가리켰다(service.CloseIdle - 잠금 안 대조). 아무것도 쓰기 전의
	// 거절이다. 카드는 이제 다른 대화의 것이라 이 요청은 다시 보내도 서지 않는다(멱등 제외 목록에 안 둔다 - 훅은 새 키로 보낸다).
	var moved *service.SessionConversationMovedError
	if errors.As(err, &moved) {
		return Classified{
			Status:   http.StatusConflict,
			Code:     service.CodeSessionConversationMoved,
			Message:  moved.Error(),
			Guidance: "할 것이 없다 - 그 카드는 지금 대화의 것이라 열어 둔다.",
		}
	}

	// 무언가 든 카드를 rekey 하려 했다(service.Rekey - 잠금 안 보유물 셈). 아무것도 쓰기 전의 거절이고, 보유물을 풀면 같은 요청이 선다 -
	// 멱등 표에 안 남긴다(notReadyCodes). 옛 훅은 이 거절을 경고로 삼키고 새 cc 로 새 카드를 연다.
	var holdsWork *store.CardHoldsWorkError
	if errors.As(err, &holdsWork) {
		return Classified{
			Status:   http.StatusConflict,
			Code:     store.CodeRekeyHoldsWork,
			Message:  holdsWork.Error(),
			Guidance: "/clear 뒤의 새 대화는 새 카드로 연다 - 옛 카드의 선점 · 레인 · 줄 행은 옛 카드에 남는다. 풀려면 선점은 사유를 달아 회수(" + judge.ReclaimCommand("", "") + "), 레인 · 줄 행은 fd lane release.",
		}
	}

	// 부분 성공 묶음 선점의 응답을 멱등 기록에 남기지 못해 내보내지 않았다(service.sealPartialClaim). 구성원 선점은 이미 커밋됐을 수 있다 -
	// 5xx 라 멱등 표(메모리 · 영속)에 안 남고, 같은 키의 재시도는 지금 상태로 다시 판정된다(이미 쥔 구성원은 재개). 원문은 로그에만.
	var unsealed *service.PartialClaimUnsealedError
	if errors.As(err, &unsealed) {
		return Classified{
			Status:   http.StatusInternalServerError,
			Code:     service.CodePartialClaimUnsealed,
			Message:  "묶음 선점의 응답을 멱등 기록에 남기지 못해 내보내지 않았다 — 일부 구성원은 이미 선점됐을 수 있다",
			Guidance: "같은 요청을 같은 키로 다시 불러라 - 지금 상태로 다시 판정한다(이미 쥔 구성원은 재개로 나온다). 원인은 request_id 로 서버 로그에서 찾아라.",
			Internal: true,
		}
	}

	// 열린 자식이 있는 부모를 새로 집으려 했다(service.pickExplicit 의 잠금 안 판정). 아무것도 안 쓴 거절이고 자식이 다 닫히면 같은 요청이
	// 선다 - 멱등 표에 안 남긴다(notReadyCodes). 자식 명령은 Guidance 에 줄마다 통째로 싣는다(범위 밖 자식은 수로만 - 판정이 이미 가렸다).
	var children *service.OpenChildrenError
	if errors.As(err, &children) {
		return Classified{
			Status:   http.StatusConflict,
			Code:     service.CodeOpenChildren,
			Message:  children.Message(),
			Guidance: children.Guidance(),
		}
	}

	// 물은 대화가 살아 있는 카드를 남이 처리하려 했다(service.askerGate - 쓰기 잠금 안 판정). 아무것도 안 쓴 거절이고 물은 대화가 조용해지면
	// 같은 요청이 선다 - 멱등 표에 안 남긴다(asker_only 는 notReadyCodes, 넘겨받은 물은 세션의 handed_off 는 HandoffCurrentCodes). current 는
	// 차례 · 세대 · 물은 대화(앞 8자) · 살아 있는 끝이다.
	var askerOnly *service.AskerOnlyError
	if errors.As(err, &askerOnly) {
		return Classified{
			Status:   http.StatusConflict,
			Code:     askerOnly.Code(),
			Message:  askerOnly.Message(),
			Guidance: askerOnly.Guidance(),
			Current:  askerOnly.Current(),
		}
	}

	// pick 대기열이 받을 대화를 정하지 못했다(service.pickQueue - 선점 앞). 아무것도 안 쓴 거절이고 받을 대화가 서면 같은 요청이 선다 - 멱등
	// 표에 안 남긴다(notReadyCodes).
	var unfit *service.AskerUnfitError
	if errors.As(err, &unfit) {
		return Classified{
			Status:   http.StatusConflict,
			Code:     service.CodeAskerUnfit,
			Message:  unfit.Message(),
			Guidance: unfit.Guidance(),
			Current:  unfit.Current(),
		}
	}

	// 차례 조건(expect_turn)을 실은 finish 가 끝났거나 새로 물은 차례를 만났다(service.askerGate). 아무것도 안 쓴 확정 거절이다 - 같은
	// 요청은 다시 서지 않으므로 멱등 표에 남아도 된다(옛 보고로 새 차례를 닫지 않는다).
	var turnChanged *service.TurnChangedError
	if errors.As(err, &turnChanged) {
		return Classified{
			Status:   http.StatusConflict,
			Code:     service.CodeTurnChanged,
			Message:  turnChanged.Message(),
			Guidance: turnChanged.Guidance(),
		}
	}

	// 세대 조건(expect_mark)을 실은 finish 가 넘겨졌거나 옮겨진 물은 세션을 만났다(service.askerGate). 아무것도 안 쓴 확정 거절이고 지금
	// 세대를 싣는다 - 멱등 표에 안 남긴다(HandoffCurrentCodes - 되넘긴 뒤 같은 요청이 선다).
	var receiverChanged *service.ReceiverChangedError
	if errors.As(err, &receiverChanged) {
		return Classified{
			Status:   http.StatusConflict,
			Code:     service.CodeReceiverChanged,
			Message:  receiverChanged.Message(),
			Guidance: receiverChanged.Guidance(),
			Current:  receiverChanged.Current(),
		}
	}

	var claimRefused *store.ClaimRefusedError
	if errors.As(err, &claimRefused) {
		return Classified{
			Status:  http.StatusConflict,
			Code:    "claim_refused",
			Message: fmt.Sprintf("항목 %s 를 선점할 수 없다: %s", claimRefused.ItemID, claimRefused.Reason),
		}
	}

	// 종료된 항목을 되돌리려 한 것이다. 500 으로 접지 않는 이유가 이 자리의 전부다 —
	// store 의 상태 가드는 판정 회귀를 **드러내려고** 서 있는데, 응답이 "서버 내부 오류"면
	// 정확히 그 회귀가 일어난 날 아무것도 안 보인다.
	// 실리는 값은 호출자가 보낸 항목 id 와 스키마 열거값 둘뿐이라 내부가 새지 않는다.
	var closed *store.ItemClosedError
	if errors.As(err, &closed) && closed.Reclose() {
		// 이미 닫힌 항목을 다시 닫으려 했다(다른 키의 finish · 웹 폐기 뒤 finish). 첫 종료(판단 · 사유 · 닫힌 시각)가 정본이라 덮지
		// 않는다 - 이 요청은 아무것도 안 썼다.
		return Classified{
			Status: http.StatusConflict,
			Code:   "item_closed",
			Message: fmt.Sprintf("항목 %s 는 이미 %s 다 — %s 로 다시 닫지 않는다",
				closed.ItemID, closed.State, closed.Want),
			Guidance: "첫 종료가 정본이다(판단 · 종료 사유가 그대로 남는다). 덧붙일 것이 있으면 note 로 남기거나 후속 항목을 새로 만들어라.",
		}
	}
	if errors.As(err, &closed) {
		return Classified{
			Status: http.StatusConflict,
			Code:   "item_closed",
			Message: fmt.Sprintf("항목 %s 는 이미 %s 다 — %s 로 되돌릴 수 없다",
				closed.ItemID, closed.State, closed.Want),
			Guidance: "종료는 되돌리지 않는다. 이어서 할 일이 있으면 후속 항목을 새로 만들어라.",
		}
	}

	var resHeld *store.ResourceHeldError
	if errors.As(err, &resHeld) {
		return Classified{
			Status: http.StatusConflict,
			Code:   "resource_held",
			Message: fmt.Sprintf("자원 %s 는 %s 가 쥐고 있다(%s부터)",
				resHeld.Resource, resHeld.Holder.String(), resHeld.AcquiredAt.UTC().Format("2006-01-02 15:04Z")),
			Guidance: "점유자에게 물어라 — 이 서버는 자동 회수를 하지 않는다.",
		}
	}

	// ★ store.ConflictError(아래) 와 같은 자리에 안 둔 이유가 store.RemovalBlockedError
	// 의 타입 주석에 있다 — conflictOf/ConflictAdvice 는 INSERT 방향("가리키는 좌표가
	// 없다")만을 위해 지어졌고, 이 오류는 DELETE 방향("아직 이 좌표를 가리키는 행이
	// 있다")이라 그 고정 문구를 그대로 쓰면 "세션 등록 실패"처럼 실제로 한 일과 반대로
	// 말하는 문장이 나간다. Reason 은 store 층이 이미 사람이 읽을 한국어로 지어 뒀다.
	var blocked *store.RemovalBlockedError
	if errors.As(err, &blocked) {
		return Classified{
			Status:  http.StatusConflict,
			Code:    "removal_blocked",
			Message: blocked.Reason,
			Guidance: "관리 화면(/admin)의 「프로젝트 지우기」로 다시 세어 무엇이 남았는지 다시 확인하라 — " +
				"미리 세지 않는 넷(claim·resource_hold·job·landing_queue) 중 하나가 " +
				"이 명령 이전부터 이 프로젝트의 세션을 가리키고 있었을 수 있다.",
		}
	}

	var conflict *store.ConflictError
	if errors.As(err, &conflict) {
		return ConflictAdvice(conflict)
	}

	// 계정 화면 · 관리자 쓰기의 주체 판정 거절(auth.JudgeAccountScreen · RequireAdmin - 쓰기 Tx 안의 재판정도 이것을 낸다). 로그인하면
	// 풀리는 거절은 401, 그 밖은 403 이다.
	var screenRefused *auth.ScreenRefusedError
	if errors.As(err, &screenRefused) {
		status := http.StatusForbidden
		if screenRefused.Verdict.Login {
			status = http.StatusUnauthorized
		}
		return Classified{Status: status, Code: screenRefused.Verdict.Code, Message: screenRefused.Verdict.Reason}
	}
	// 요청을 받은 뒤 그 주체의 자격증명이 사라졌다(로그아웃 · 재설정 · 철회 · 끄기가 먼저 커밋됐다). 쓰기는 아무것도 안 바꿨다.
	if errors.Is(err, auth.ErrActorGone) {
		return Classified{Status: http.StatusUnauthorized, Code: "actor_gone", Message: auth.ErrActorGone.Error()}
	}
	// 초대 · 재설정 링크를 못 쓴다. 없음 · 만료 · 이미 씀 · 거둠을 가르지 않는다(store 의 그 두 오류).
	if errors.Is(err, store.ErrInviteRefused) {
		return Classified{Status: http.StatusNotFound, Code: "invite_refused", Message: store.ErrInviteRefused.Error()}
	}
	if errors.Is(err, store.ErrResetRefused) {
		return Classified{Status: http.StatusNotFound, Code: "reset_refused", Message: store.ErrResetRefused.Error()}
	}
	if errors.Is(err, errHashBusy) {
		return Classified{Status: http.StatusServiceUnavailable, Code: "attempt_busy", Message: attemptBusy}
	}

	// 계정 쓰기의 원장 거절(부트스트랩이 닫혔다 · 마지막 관리자 · 토큰 없는 기기 …). 사유는 store 가 사람이 읽을 문장으로
	// 지었고 비밀을 안 싣는다.
	var accountRefused *store.AccountRefusedError
	if errors.As(err, &accountRefused) {
		return Classified{Status: http.StatusConflict, Code: accountRefused.Code, Message: accountRefused.Reason}
	}

	var missing *store.NotFoundError
	if errors.As(err, &missing) {
		return NotFoundAdvice(missing)
	}

	if errors.Is(err, store.ErrNotFound) {
		// 좌표를 안 들고 오는 없음이다(하류가 아직 문자열로만 만든 경우).
		// **일반 문구로 접는 것은 마지막 수단이다** — 여기로 오는 오류가 늘면
		// 404 가 다시 사유를 하나로 합류시키므로, 새 없음은 store.NotFoundError 로 만든다.
		return Classified{
			Status:   http.StatusNotFound,
			Code:     "not_found",
			Message:  "요청한 대상이 없다 — 좌표(프로젝트·항목·세션 id)를 확인해라",
			Guidance: "무엇이 없었는지가 이 응답에 없다. request_id 로 서버 로그를 봐라.",
		}
	}

	return Classified{
		Status:   http.StatusInternalServerError,
		Code:     "internal",
		Message:  "서버 내부 오류다. 원인 전문은 서버 로그에 있다",
		Guidance: "이 응답의 request_id 로 로그를 찾아라 — 응답에는 내부 좌표를 싣지 않는다.",
		Internal: true,
	}
}

// deviceGuidance 는 원장 초인종 거절 코드마다의 처방이다(judge.DeviceCodes 전부 - 시험이 전수를 맞댄다).
var deviceGuidance = map[string]string{
	model.CodeBadRing:          "Fd-Ring 머리는 ledger 하나만 싣는다. 머리를 빼도 원장이 울린다 - 울리지 않게 하는 값은 없다.",
	model.CodeTooManySessions:  "세션 목록은 한 번에 64 개까지다. 최근에 쓴 등록 64 개만 싣고 나머지는 다음 PUT 에 돌린다.",
	model.CodeBadSessions:      "agent · run(32자리 16진수) · gen · prev_gen · seq · 세션마다 id · reg · obs 꼴을 고쳐 보낸다. 관측 번호는 같은 세대에서 되감지 않는다. 세션이 까닭이면 error.current.sessions 가 그 세션을 짚는다 - 그것만 빼고 다시 보낸다.",
	model.CodeSessionForbidden: "세션 목록에는 이 기기에서 연 세션만 싣는다. error.current.sessions 의 세션은 같은 계정 다른 기기의 것이다 - 빼고 다시 보낸다(그 등록은 그 기기의 fd agent 가 맡는다).",
	model.CodeAgentConflict:    "같은 기기를 다른 fd agent 실행이 맡고 있다. error.current.retry_after_s 뒤 같은 prev_gen 으로 다시 차지한다.",
	model.CodeAgentSuperseded:  "이 (agent, gen) 은 지금 점유가 아니다. 손에 든 시도를 버리고 gen 0 · prev_gen 으로 다시 차지한다.",
	model.CodeSeqConflict:      "같은 seq 에 다른 목록이 이미 적혔다. seq 를 올려 보낸다.",
	model.CodeAttemptForbidden: "error.current.attempts 의 시도는 다른 기기의 것이다. 그 시도는 보고하지 않는다.",
	model.CodeAttemptSettled:   "error.current.attempts 의 시도는 같은 임대에 다른 끝값이 이미 적혔다. 그 시도는 끝으로 친다.",
	model.CodeDupAttempt:       "보고 묶음에 같은 시도 id 가 두 번 있다. 시도마다 한 번만 싣는다.",
	model.CodeBadWhy:           "끝값마다 받는 까닭(why) 목록 안의 값만 싣는다. delivered 는 why 를 싣지 않는다.",
	model.CodeBadReport:        "agent(32자리 16진수) · gen · attempts(1~16 개, 시도마다 id · gen · lease · created_at · round · session · outcome)를 고쳐 보낸다. created_at · round · session 은 GET attempts 가 준 값 그대로 싣는다.",
}

// ─────────────────────────────────────────────────────────────────────────────
// 없음(404) → 소비자가 읽는 문구
// ─────────────────────────────────────────────────────────────────────────────

// notFoundGuidance 는 종류별 처방이다.
//
// ★ 좌표만 싣고 처방을 하나로 두면 개선이 절반만 산다. 404 가 합류시키는 사유는
// **오타 난 항목 id · 프로젝트 미등록 · 이미 반납된 선점** 셋이고, 셋의 고칠 거리가 전부 다르다.
// 문구가 갈라져야 사유가 갈라진다.
//
// ★ 시험이 store.NotFoundKinds() 로 **전수** 확인한다(conflictWordTable 과 같은 규율).
// 종류를 하나 늘리고 여기를 안 채우면 그 하나만 처방 없이 새어 나간다.
var notFoundGuidance = map[store.NotFoundKind]string{
	store.NFProject: "프로젝트가 아직 등록되지 않았다 — 세션을 한 번 열면 등록된다(fd open). " +
		"훅이 도는지, project 인자의 철자가 맞는지 확인해라.",
	store.NFMachine: "머신이 등록돼 있지 않다 — 세션을 열면 함께 등록된다(fd open).",
	store.NFAccount: "그 계정이 없다 — 로그인 이름 · 계정 id 철자를 확인해라.",
	store.NFInvite:  "그 초대가 없다 — 관리 화면의 초대 목록에서 id 를 확인해라.",
	store.NFItem: "항목 id 오타이거나 아직 큐에 없는 항목이다 — fd next 로 목록을 보고, " +
		"없으면 fd add 로 넣어라. 이미 끝난 항목이면 409(claim_refused)로 온다.",
	store.NFClaim: "그 항목에 선점 행이 아예 없다 — 아직 아무도 집지 않았다는 뜻이다(fd pick <id>).",
	store.NFLiveClaim: "살아 있는 선점이 없다 — 이미 반납됐거나 남이 끝낸 것이다. " +
		"지금 누가 무엇을 쥐고 있는지는 board 가 낸다.",
	store.NFSession: "세션이 등록돼 있지 않다 — fd open 으로 열어라(3중키라 재호출은 새 세션이 아니라 재개다).",
	store.NFJudgment: "그 id 의 판단이 없다 — 판단은 추가 전용이라 id 를 지어내면 가리킬 것이 없다. " +
		"검색은 GET /api/v1/judgments?q= 다.",
	store.NFSnapshot:     "그 키의 스냅숏이 아직 없다 — PUT 으로 먼저 넣어라. 키 철자도 확인해라.",
	store.NFResourceHold: "그 자원에 살아 있는 점유가 없다 — 이미 반납됐다는 뜻이다.",
	store.NFIdempotency:  "그 멱등 키의 기록이 없다 — 보존 구간이 지났거나 처음 보는 키다.",
	store.NFRefState: "그 ref 의 관측 기록이 아직 없다 — 보드를 한 번 부르면 서버가 git 에서 읽어 남긴다. " +
		"프로젝트 경로가 비어 있으면 파생 자체가 안 돈다(fd doctor).",
	store.NFChangeSet: "그 두 커밋 사이의 변경집합이 보관돼 있지 않다 — 보드 파생이 아직 그 구간을 안 읽었다.",
	// ★ 주어를 붙이지 않는다 — 이 종류는 여러 자리에서 나고 **그중 하나는 주어가 내 행이 아니다**:
	//   내 살아 있는 행 · 내 마지막 행(닫힌 것 포함) · **줄의 맨 앞**(아무도 안 섰으면 여기서 난다) ·
	//   행 id 단위 닫기 — 실측으로 store/landing.go 의 네 자리다(그 수를 잠그는 시험은 없다).
	//   "네 행이 없다"로 쓰면 남의 행이나 빈 줄을 찾다 온 경로에서 거짓말이 된다.
	//   구체 좌표는 NotFoundError 의 Note 가 나르므로 처방은 일반형으로 둔다.
	// ★ 형제 NFLiveClaim 과 같은 모양이다 — "왜 없어졌나" + "지금 상태는 어디서 보나".
	//   뒤 문장이 없으면 현재 줄 상태를 볼 화면을 못 찾아 land 를 다시 부르는 것으로 조회한다.
	//   앞 문장의 넷은 종류 다섯(ok·fail·leave·finish·force)을 묶은 것이다 — 그 다섯은
	//   store 의 ValidateLandingLeave 와 TestValidateLandingLeave 가 잠근다.
	store.NFLiveLandingRow: "줄에 선 적이 없거나 이미 빠졌다 — 빠졌다면 보고·이탈·마무리·회수 " +
		"어느 쪽으로든 닫힌 것이다. 지금 누가 레인을 쥐고 줄이 어떻게 서 있는지는 " +
		"board 의 랜딩 레인 절이 내고, 다시 서려면 land 다.",
	// ★ 처방이 **어느 축을 틀렸나**로 갈린다. 끊으라는 선행 셋(item·job·sha)은 서로 다른 칸이라,
	//   dep 이름은 맞는데 축을 틀리게 준 경우가 "그런 선행이 없다"의 가장 흔한 모양이다.
	//   현재 걸린 선행을 어디서 보는지 안 적으면 사람은 dep 이름만 계속 고쳐 본다.
	store.NFItemAfter: "그 선행이 이 항목에 안 걸려 있다 — dep 이름이 틀렸거나 축(item·job·sha)을 " +
		"잘못 골랐다. 지금 걸린 선행 전부는 pick <id> 의 항목 절이 낸다.",
}

// NotFoundAdvice 는 없음 하나를 소비자가 읽을 응답으로 옮긴다. 순수 함수다.
//
// ★ 좌표를 응답에 싣는다. 실을 수 있는 이유는 그 값이 **호출자가 방금 보낸 것**이라서다 —
// 프로젝트·항목·세션 id 는 내부 이름(구조체명·SQL·파일 경로)이 아니다.
// 좌표를 빼면 오타 난 항목 id 와 프로젝트 미등록과 이미 반납된 선점이 같은 화면이 되고,
// 그러면 조사가 사용자 신고 충실도에 의존한다.
//
// ★ 그래도 **외부에서 온 값이라 자르고 제어문자를 걷어낸 뒤에** 싣는다. 저장 계층이 이미
// 한 번 자르지만 여기서 또 한다 — 가드는 소비 계층에 있어야 하고, 그 결선이 끊기는
// 회귀는 실재한다.
func NotFoundAdvice(e *store.NotFoundError) Classified {
	if e == nil {
		return Classified{Status: http.StatusOK, Code: "ok", Message: "오류가 없다"}
	}
	g, ok := notFoundGuidance[e.Kind]
	if !ok {
		// 종류가 늘었는데 처방이 안 붙은 것이다. 좌표는 그대로 내고 그 사실을 말한다 —
		// 조용히 빈 처방으로 두면 "처방이 없는 종류"와 "처방이 필요 없는 종류"가 구분되지 않는다.
		g = "이 종류의 처방이 아직 표에 없다 — 좌표는 위에 있다. request_id 로 서버 로그를 봐라."
	}
	return Classified{
		Status:   http.StatusNotFound,
		Code:     "not_found",
		Message:  clip(e.What(), 200) + " 가 없다",
		Guidance: g,
	}
}

// ─────────────────────────────────────────────────────────────────────────────
// 제약 위반 → 소비자가 읽는 문구
// ─────────────────────────────────────────────────────────────────────────────

// conflictWords 는 대상 하나의 사람용 이름과 처방이다.
//
// 저장 계층은 기계가 읽는 좌표(ConflictTarget)만 올린다. 한국어 문구를 그쪽에 두면
// 같은 문구가 표면마다 두 벌이 되고, 두 벌은 반드시 표류한다.
type conflictWords struct {
	Name string // "항목"·"판단"…
	Dup  string // 중복일 때의 처방
	Ref  string // 가리킨 것이 없을 때의 처방
}

// conflictWordTable 은 대상 전부의 문구다.
//
// ★ 시험이 store.ConflictTargets() 로 **전수** 확인한다. 대상을 하나 늘리고 여기를
// 안 채우면 그 하나만 기본 문구로 새어 나가는데, 기본 문구는 무엇을 고칠지 말하지 못한다.
var conflictWordTable = map[store.ConflictTarget]conflictWords{
	store.TargetItem: {
		Name: "항목",
		Dup:  "다른 id 를 쓰거나, 이미 있는 그것을 집어라(pick <id>). 항목 id 는 브랜치 이름이라 전역 유일해야 한다.",
		Ref:  "프로젝트를 먼저 등록해라 — 세션을 한 번 열면 등록된다(fd open).",
	},
	store.TargetItemAfter: {
		Name: "선행 조건",
		Dup:  "같은 선행 조건이 이미 걸려 있다 — 더 걸 것이 없다.",
		Ref:  "선행 조건을 걸 항목이 먼저 있어야 한다.",
	},
	store.TargetClaim: {
		Name: "선점",
		Dup:  "이미 선점 행이 있다 — 반납했다면 다시 집을 수 있다.",
		Ref:  "세션과 항목이 먼저 등록돼 있어야 한다 — fd open 으로 세션을 열어라.",
	},
	store.TargetJudgment: {
		Name: "판단",
		Dup:  "판단 id 가 이미 있다 — 판단은 추가 전용이라 덮어쓰지 않는다. 정정은 새 판단 + supersedes 다.",
		Ref:  "판단이 가리키는 프로젝트·세션·supersedes 중 등록되지 않은 것이 있다 — 세션을 먼저 열어라(fd open).",
	},
	store.TargetJudgmentLink: {
		Name: "판단 링크",
		Dup:  "같은 링크가 이미 걸려 있다.",
		Ref:  "링크를 걸 판단이 먼저 있어야 한다.",
	},
	store.TargetSnapshot: {
		Name: "스냅숏",
		Dup:  "같은 키의 스냅숏이 이미 있다.",
		Ref:  "프로젝트를 먼저 등록해라 — 세션을 한 번 열면 등록된다(fd open).",
	},
	store.TargetSession: {
		Name: "세션",
		Dup:  "같은 3중키(머신·워크트리·cc 세션)의 세션이 이미 있다 — 그것이 재개 경로다.",
		Ref:  "프로젝트와 머신이 먼저 등록돼 있어야 한다.",
	},
	store.TargetSessionWorkspace: {
		Name: "세션 워크스페이스",
		Dup:  "같은 경로가 이미 붙어 있다.",
		Ref:  "세션과 프로젝트가 먼저 등록돼 있어야 한다.",
	},
	store.TargetSignal: {
		Name: "신호",
		Dup:  "같은 종류의 신호가 이미 있다.",
		Ref:  "세션이 먼저 등록돼 있어야 한다 — fd open 으로 열어라.",
	},
	store.TargetFootprint: {
		Name: "발자국",
		Dup:  "같은 경로·출처의 발자국이 이미 있다.",
		Ref:  "세션이 먼저 등록돼 있어야 한다 — fd open 으로 열어라.",
	},
	store.TargetResourceHold: {
		Name: "자원 점유",
		Dup:  "그 자원은 이미 누가 쥐고 있다 — 점유자에게 물어라.",
		Ref:  "프로젝트와 점유자(세션)가 먼저 등록돼 있어야 한다.",
	},
	store.TargetCounter: {
		Name: "카운터",
		Dup:  "같은 이름의 카운터가 이미 있다.",
		Ref:  "프로젝트를 먼저 등록해라 — 세션을 한 번 열면 등록된다(fd open).",
	},
	store.TargetRefState: {
		Name: "ref 관측",
		Dup:  "같은 ref 의 관측이 이미 있다.",
		Ref:  "프로젝트를 먼저 등록해라.",
	},
	store.TargetChangeSet: {
		Name: "변경집합",
		Dup:  "같은 두 커밋 사이의 변경집합이 이미 있다.",
		Ref:  "프로젝트를 먼저 등록해라.",
	},
	store.TargetIdempotency: {
		Name: "멱등 기록",
		Dup:  "같은 키의 기록이 이미 있다.",
		Ref:  "가리키는 좌표가 없다.",
	},
	store.TargetLandingQueue: {
		Name: "랜딩 줄",
		Dup:  "이미 살아 있는 줄 행이 있다 — 한 세션은 한 자리만 선다.",
		Ref:  "프로젝트와 세션이 먼저 등록돼 있어야 한다 — fd open 으로 세션을 열어라.",
	},
}

// ConflictAdvice 는 제약 위반 하나를 소비자가 읽을 응답으로 옮긴다. 순수 함수다.
//
// ★ 상태코드는 둘 다 409 다. 요청 자체는 잘 만들어졌고 라우트도 있다 — 충돌하는 것은
// **DB 의 현재 상태**이고 그것이 409 의 정의다. 404 로 나누지 않는 이유: 그러면
// "그런 표면이 없다"와 "가리킨 프로젝트가 없다"가 같은 코드로 접혀, 소비자가
// 경로를 의심하러 간다. 대신 code 와 처방으로 두 갈래를 가른다.
//
// ★ 500 이 아닌 것이 이 함수의 존재 이유다. 500 은 ① 조사를 서버 쪽으로 돌리고
// ② 멱등 표에 저장되지 않아 재시도가 계속 하류로 들어간다.
func ConflictAdvice(e *store.ConflictError) Classified {
	if e == nil {
		return Classified{Status: http.StatusOK, Code: "ok", Message: "오류가 없다"}
	}
	w, ok := conflictWordTable[e.Target]
	if !ok {
		// 대상이 늘었는데 문구가 안 붙은 것이다. 조용히 500 으로 접지 않는다 —
		// 그러면 이 결함이 "서버 고장"으로 분류돼 안 고쳐진다.
		w = conflictWords{
			Name: string(e.Target),
			Dup:  "같은 좌표가 이미 있다 — 다른 id 를 쓰거나 이미 있는 것을 써라.",
			Ref:  "가리킨 좌표 중 등록되지 않은 것이 있다 — 먼저 등록해라.",
		}
	}
	// 문구에 조사(을/를·이/가)를 붙이지 않는다 — 대상 이름과 id 가 둘 다 가변이라
	// 어느 조사가 맞는지 조립 시점에 알 수 없고, 틀린 조사는 매 응답에 남는다.
	switch e.Kind {
	case store.ConflictDuplicate:
		return Classified{
			Status:   http.StatusConflict,
			Code:     "duplicate",
			Message:  fmt.Sprintf("%s 중복: %s (이미 등록돼 있다)", w.Name, clip(e.ID, 100)),
			Guidance: w.Dup,
		}
	case store.ConflictMissingRef:
		return Classified{
			Status:  http.StatusConflict,
			Code:    "missing_ref",
			Message: fmt.Sprintf("%s 등록 실패 — 가리키는 좌표(%s) 중 등록되지 않은 것이 있다", w.Name, clip(e.RefHint, 200)),
			// 무엇을 가리켰는지는 RefHint 가 이미 담고 있다. 어느 FK 였는지는 드라이버가
			// 코드로 말해 주지 않으므로 **지어내지 않는다** — 지어내면 그것이 새 거짓이 된다.
			Guidance: w.Ref,
		}
	default:
		// 접기로 판정한 종류가 늘었는데 여기가 안 늘었다. 사실대로 500 이다.
		return Classified{
			Status:   http.StatusInternalServerError,
			Code:     "internal",
			Message:  "서버 내부 오류다. 원인 전문은 서버 로그에 있다",
			Guidance: "이 응답의 request_id 로 로그를 찾아라.",
			Internal: true,
		}
	}
}

// badRequest 는 표면 계층이 스스로 만든 거절이다(디코딩·필수 인자 누락).
// 문구는 전부 이 계층이 쓴 것이라 하류 문자열이 섞이지 않는다.
func badRequest(code, msg, guidance string) Classified {
	return Classified{Status: http.StatusBadRequest, Code: code, Message: msg, Guidance: guidance}
}
