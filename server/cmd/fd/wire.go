package main

import (
	"fmt"
	"strings"

	"github.com/kweiza/flightdeck/internal/board"
	"github.com/kweiza/flightdeck/internal/mcpsrv"
	"github.com/kweiza/flightdeck/internal/service"
)

// REST 본문 타입 — **internal/api 의 요청 구조체와 필드 이름이 1:1 이어야 한다.**
//
// 그쪽 타입은 비공개라 여기서 다시 선언한다. 그래서 위험이 하나 생긴다:
// 이름이 갈라지면 서버가 조용히 0값을 받는다(빠진 필드는 오류가 아니다).
// 그 위험을 시험이 막는다 — wire_test.go 가 실제 서버에 붙여 왕복시킨다.
// 구조체를 눈으로 대조하는 시험은 쓰지 않는다: 사본을 단정하는 시험은 아무것도 지키지 못한다.

// afterWire 는 선행 조건이다. 셋 중 **정확히 하나**만 채운다.
// model.After 를 그대로 쓰지 않는 이유: 그 타입에는 json 태그가 없어
// 필드 이름이 "Item"·"SHA" 로 나가는데 서버는 "item"·"sha" 를 읽는다.
type afterWire struct {
	Item string `json:"item,omitempty"`
	Job  string `json:"job,omitempty"`
	SHA  string `json:"sha,omitempty"`
	// Project 는 선행 항목이 사는 프로젝트다(증분 015). 비면 이 항목과 같은 프로젝트라
	// `omitempty` 로 키째 빠진다 — 옛 서버가 받아도 지금까지와 같은 요청이다.
	Project string `json:"project,omitempty"`
}

// linkWire 는 판단 링크다. 위와 같은 이유로 따로 있다.
type linkWire struct {
	TargetKind string `json:"target_kind"`
	TargetID   string `json:"target_id"`
}

type openReq struct {
	Project       string `json:"project"`
	ProjectPath   string `json:"project_path"`
	DefaultBranch string `json:"default_branch"`
	MachineID     string `json:"machine_id"`
	Hostname      string `json:"hostname"`
	Worktree      string `json:"worktree"`
	CCSessionID   string `json:"cc_session_id"`
	Label         string `json:"label"`
	// Harness 는 **선언된** 하네스다(--harness). 빈 값은 「미상」이고 서버는 그것을
	// NULL 로 둔다 — 옆 버전 서버(013 이전)는 이 필드를 그냥 무시한다.
	Harness string `json:"harness,omitempty"`
	// LaunchRel · Attended 는 이 프로세스의 로컬 관측이다(launchObservation, 증분 026). 서버는 응답의 launch(배너 갈래)를 짓고, attended 가
	// 실리면 이 열기를 띄움으로 보고 띄움 기록(증분 030 - 사람이 맡긴 새 일의 받는 계정 근거)에 적는다. 사다리의 띄운 자리는 이 값이
	// 아니라 fd agent 가 올린 기기 세션 관측이다. SessionStart 훅만 싣는다. 옛 서버는 모르는 칸을 버린다.
	LaunchRel *string `json:"launch_rel,omitempty"`
	Attended  *bool   `json:"attended,omitempty"`
	// Launched 는 이 열기가 띄움(SessionStart 훅)이라는 표시다 - 사람 손 판정(Attended)과 따로 싣는다. 사람 손을 못 가려 Attended 를 빼도
	// 서버는 그 띄움의 방문을 적는다. SessionStart 훅만 싣는다(MCP · CLI 의 일반 열기는 띄움이 아니다). 옛 서버는 모르는 칸을 버린다.
	Launched bool `json:"launched,omitempty"`
	// Window · WindowCred 는 이 창(하네스 프로세스)의 식별과 그 창의 증표 파일에 든 증표다(wcred.go - windowProof). 띄움(Launched)을 싣는
	// SessionStart 훅만 싣는다. 옛 서버는 모르는 칸을 버린다(증표를 안 내니 파일도 안 생긴다).
	Window     string `json:"window,omitempty"`
	WindowCred string `json:"window_cred,omitempty"`
	// Roots 는 이 저장소(ProjectPath)의 HEAD 뿌리 커밋이다(칸 이름은 등록 요청과 같은 fingerprint. 등록 요청의 지문과 같은 읽기 - readRepoRoots, 같은 꼴 - 정렬 · 중복 없는
	// 전체 OID). 서버는 키의 저장 지문과 맞대 이름만 같은 다른 저장소의 세션을 거절한다. 못 읽었으면 싣지 않는다. 옛 서버는 모르는 칸을 버린다.
	Roots []string `json:"fingerprint,omitempty"`
}

type beatReq struct {
	Kind  string   `json:"kind"`
	Paths []string `json:"paths,omitempty"`
	// Head · Seq 는 prompt 신호의 사람 프롬프트 앞부분(가린 뒤 자른 조각)과 접수 순번이다 - 서버 표지 chat_answers 가 있을 때만 싣는다.
	Head string `json:"prompt_head,omitempty"`
	Seq  int64  `json:"seq,omitempty"`
	// SessionCC 는 신호를 낸 대화다(MCP 의 도구 호출 신호만 싣는다 - 그 호출이 시작 때 확정한 대화). 비면 키째 빠진다(훅 신호 · 옛 본문 그대로).
	SessionCC string `json:"session_cc,omitempty"`
}

type addReq struct {
	Project   string      `json:"project"`
	SessionID string      `json:"session_id"`
	ID        string      `json:"id"`
	Title     string      `json:"title"`
	Body      string      `json:"body"`
	Paths     []string    `json:"paths,omitempty"`
	Labels    []string    `json:"labels,omitempty"`
	After     []afterWire `json:"after,omitempty"`
	// Parent 는 부모다(addparent.go). 비면 키째 빠진다 - 부모 없는 등록의 본문(곧 멱등 키)이 이 칸 전과 같다.
	Parent *parentWire `json:"parent,omitempty"`
	// Decision · Lines 는 카드 칸이다(cardwire.go). 하나라도 있으면 Client.Write 가 전용 경로(…/card)로 보낸다. 비면 키째 빠진다 - 칸 없는
	// 등록의 본문(곧 멱등 키)이 이 칸 전과 같다.
	Decision *board.DecisionInput `json:"decision,omitempty"`
	Lines    *board.LinesInput    `json:"lines,omitempty"`
}

type claimReq struct {
	Project   string `json:"project"`
	SessionID string `json:"session_id"`
	// SessionCC 는 이 요청을 만든 대화다(요청을 만들 때 서버에서 방금 읽은 그 세션 행의 cc). 비면 키째 빠진다 - 옛 서버 · 옛 멱등 지문과
	// 같은 본문이다. 물은 차례 관문이 이 값으로 /clear 전 대화의 늦은 요청을 가른다(internal/api 의 checkSessionCC).
	SessionCC string `json:"session_cc,omitempty"`
	// ItemIDs 는 묶음 선점이다. internal/api 의 claimRequest.ItemIDs 와 이름이 같아야 한다 —
	// 어긋나면 서버가 조용히 0값을 받아 단독 선점으로 접힌다.
	ItemIDs []string `json:"item_ids,omitempty"`
	// Window · WindowCred · Visit 은 이 창의 좌표 · 증표 · 그 대화의 지금 방문 순번이다(창 증표 파일이 이 서버 기준 URL 의 것일 때만 -
	// claimProof). 표시 전용이다: 남의 선점 거절이 이 창의 앞 대화가 쥔 선점이면 서버가 처방에 `--take` 한 줄을 붙인다. 옛 서버는 이 칸을
	// 버린다(줄이 없을 뿐). 비면 키째 빠진다.
	Window     string `json:"window,omitempty"`
	WindowCred string `json:"window_cred,omitempty"`
	Visit      int64  `json:"visit,omitempty"`
}

// takeReq 는 넘겨받기(POST /api/v1/items/{id}/take)의 본문이다. internal/api 의 takeRequest 와 칸 이름이 같아야 한다. 항목은 경로의 하나뿐이라
// 본문에 싣지 않는다(Item 은 경로 · 칠 명령을 지을 몫). 묶음 · 반납 · 회수 사유 칸이 없다 - 넘겨받기는 항목 하나를 지목해서만이다.
type takeReq struct {
	Item       string `json:"-"`
	Project    string `json:"project"`
	SessionID  string `json:"session_id"`
	SessionCC  string `json:"session_cc,omitempty"`
	Window     string `json:"window"`
	WindowCred string `json:"window_cred"`
	// Visit 은 호출을 시작할 때 이 창의 증표 파일에서 읽은 그 대화의 방문 순번이다(필수 - 서버가 잠금 안에서 그 창의 지금 방문과 맞댄다).
	Visit int64 `json:"visit"`
}

type followupReq struct {
	ID     string      `json:"id"`
	Title  string      `json:"title"`
	Body   string      `json:"body"`
	Paths  []string    `json:"paths,omitempty"`
	Labels []string    `json:"labels,omitempty"`
	After  []afterWire `json:"after,omitempty"`
	// Project 는 이 후속이 만들어질 프로젝트다. 비면 키째 빠진다 — 옛 서버가 받아도
	// 지금까지와 같은 요청이다(afterWire.Project 와 같은 규율).
	Project string `json:"project,omitempty"`
	// Decision · Lines 는 이 후속의 카드 칸이다. 후속 하나라도 있으면 마무리 전체가 전용 경로(…/finish/card)로 간다(cardwire.go).
	Decision *board.DecisionInput `json:"decision,omitempty"`
	Lines    *board.LinesInput    `json:"lines,omitempty"`
}

type finishReq struct {
	Project   string `json:"project"`
	SessionID string `json:"session_id"`
	// SessionCC 는 이 요청을 만든 대화다(요청을 만들 때 서버에서 방금 읽은 그 세션 행의 cc). 비면 키째 빠진다 - 옛 서버 · 옛 멱등 지문과
	// 같은 본문이다. 물은 차례 관문이 이 값으로 /clear 전 대화의 늦은 요청을 가른다(internal/api 의 checkSessionCC).
	SessionCC   string        `json:"session_cc,omitempty"`
	Outcome     string        `json:"outcome"`
	Title       string        `json:"title,omitempty"`
	Body        string        `json:"body"`
	CloseReason string        `json:"close_reason,omitempty"`
	Followups   []followupReq `json:"followups,omitempty"`
	Links       []linkWire    `json:"links,omitempty"`
	// ExpectTurn 은 그 카드의 물은 차례(처음 진입 id)가 이것일 때만 닫으라는 조건이다(0 이면 없음). 작업자 닫기의 다시 태우기만 싣는다 -
	// 물은 차례 관문(409 asker_only)에 막혔던 finish 를 유예 뒤 다시 보낼 때, 그 사이 차례가 바뀌었으면 서버가 409 turn_changed 로
	// 거절한다. 관문 표지(/healthz 의 asker_gate)가 있는 서버에만 보낸다 - 옛 서버는 모르는 조건을 버리고 닫는다.
	ExpectTurn int64 `json:"expect_turn,omitempty"`
	// ExpectMark 는 그 카드의 물은 세션 세대(물은 세션을 정한 기록 id)가 이것일 때만 닫으라는 조건이다(0 이면 없음). 다시 태우기만 싣는다 -
	// 그 사이 넘겨졌거나 옮겨졌으면 서버가 409 receiver_changed 로 거절한다. 넘기기 표지(/healthz 의 asker_handoff)가 있는 서버에만 보낸다.
	ExpectMark int64 `json:"expect_mark,omitempty"`
}

type noteReq struct {
	Project     string     `json:"project"`
	SessionID   string     `json:"session_id"`
	Kind        string     `json:"kind"`
	Title       string     `json:"title,omitempty"`
	Body        string     `json:"body"`
	ItemID      string     `json:"item_id,omitempty"`
	ItemProject string     `json:"item_project,omitempty"`
	Supersedes  string     `json:"supersedes,omitempty"`
	Links       []linkWire `json:"links,omitempty"`
}

type counterReq struct {
	Project string `json:"project"`
}

type allocResp struct {
	Project string `json:"project"`
	Counter string `json:"counter"`
	Value   int64  `json:"value"`
}

// projectsResp 는 GET /api/v1/projects 의 응답 껍데기다.
//
// allocResp 와 같은 이유로 있다 — handleListProjects 가 내는 것은 service.ProjectSummary
// 를 감싼 map[string]any 라, 그 껍데기(키 "projects")를 벗길 타입이 필요하다. 안의 항목은
// service.ProjectSummary 를 그대로 다시 쓴다 — 그 타입에 이미 json 태그가 있고, 이 파일
// 머리의 규율(요청 본문은 internal/api 의 비공개 타입과 이름을 맞추려 사본을 둔다)은
// **쓰기** 요청에 대한 것이다. 이건 읽기 응답이고 원본이 이미 공개(exported)라 사본을
// 새로 정의할 이유가 없다.
type projectsResp struct {
	Projects []service.ProjectSummary `json:"projects"`
}

// projectRemoveReq 는 프로젝트 삭제 요청이다. 필드 이름이 internal/api 의 handleRemoveProject
// 요청 구조체와 어긋나면 서버가 조용히 0값을 받는다 — confirm 이 빈 채 닿으면 되돌릴 수 없는
// 삭제가 "확인 없음"으로 항상 접혀서(안전한 방향이라 시끄럽지 않다), --yes 를 줘도 아무 일도
// 안 일어나는 조용한 실패가 된다.
type projectRemoveReq struct {
	Actor   string `json:"actor"`
	Reason  string `json:"reason"`
	Confirm bool   `json:"confirm"`
}

// errBody 는 서버의 오류 응답이다(internal/api.ErrorBody 와 같은 모양).
// request_id 를 그대로 사람에게 보여준다 — 응답과 서버 로그를 잇는 유일한 열쇠다.
type errBody struct {
	Error struct {
		Code      string `json:"code"`
		Message   string `json:"message"`
		Guidance  string `json:"guidance"`
		RequestID string `json:"request_id"`
	} `json:"error"`
}

// ─────────────────────────────────────────────────────────────────────────────
// 랜딩 레인
// ─────────────────────────────────────────────────────────────────────────────

// landingPath 는 land 세 갈래가 **공유하는 한 경로**다.
//
// ★ 상수로 두는 이유: 이 경로를 부르는 자리가 둘이다(cmds.go 의 runLand · mcpbackend.go 의
// Land·LandReport·LandLeave). 리터럴로 두 벌 적으면 한쪽만 고쳐진 날 MCP 는 404 를 받고
// CLI 는 멀쩡한데, 그 비대칭은 "MCP 가 고장났다"로만 보여 원인에 못 닿는다.
const landingPath = "/api/v1/landing"

// landingQueuePath 는 줄 전체의 읽기 전용 조회다(Task 7) — `fd lane wait` 의 폴링이 이것을
// 캐시 없이 친다(Client.ReadFresh). 취득의 정본은 여전히 landingPath(POST) 하나이고,
// 이 GET 은 "차례로 보이는가"의 힌트일 뿐이다(internal/api/handlers_landing.go 머리 주석).
const landingQueuePath = "/api/v1/landing/queue"

// laneReleasePath 는 줄 행 하나의 회수 표면이다. **대상이 세션이 아니라 줄 행 번호다** —
// 죽은 세션 명의로는 아무 호출도 못 하므로(세션 정체가 3중키다) 번호가 유일한 손잡이다.
func laneReleasePath(rowID int64) string {
	return fmt.Sprintf("/api/v1/landing/rows/%d/release", rowID)
}

// landReq 는 POST /api/v1/landing 의 본문이다.
//
// ★ Mode 값은 지어내지 않고 **정본 표면의 상수**(api.LandModeAcquire 계열)를 쓴다.
// 필드 이름은 그렇게 못 한다(그쪽 구조체가 비공개다) — 그 축은 land_seam_test.go 가
// 실물 서버 왕복으로 잠근다. 이름이 어긋나면 서버가 오류 없이 0값을 받는데,
// mode 는 서버가 필수로 두어 그 0값이 400 으로 드러난다.
type landReq struct {
	Project   string `json:"project"`
	SessionID string `json:"session_id"`
	Mode      string `json:"mode"`
	Kind      string `json:"kind,omitempty"`
	Detail    string `json:"detail,omitempty"`
	// Resources 는 mode=acquire 일 때만 쓴다 — internal/api 의 landRequest.Resources 와
	// 이름을 맞춰야 한다(그 구조체는 비공개라 공유 상수로 못 묶는다 — land_seam_test.go 가
	// 실물 왕복으로 이 축을 잠근다). ★ 실측 정정(리뷰 Critical, 2026-08-12) — 이 필드가
	// 없어 mcpBackend.Land()가 in.Resources 를 실을 자리 자체가 없었다: 실배포 경로
	// (fd mcp → mcpBackend)에서 MCP 의 land(resources:[...]) 가 조용히 ["landing"]으로
	// 정규화됐다 — 인자를 받되 버리는 표면이었다.
	Resources []string `json:"resources,omitempty"`
}

// laneReleaseReq 는 회수 본문이다. session_id 가 없는 이유는 위 laneReleasePath 주석에 있다.
type laneReleaseReq struct {
	Project string `json:"project"`
	Actor   string `json:"actor,omitempty"`
	Reason  string `json:"reason"`
}

// claimLeavePath 는 **자기** 선점 반납 표면이다. 항목 id 가 경로에 없다 —
// 비면 세션이 쥔 전부가 대상이라 손잡이가 항목이 아니라 세션이기 때문이다.
func claimLeavePath() string { return "/api/v1/claims/leave" }

// claimLeaveReq 는 자기 반납 본문이다. 필드 이름이 internal/api 의 claimLeaveRequest 와
// 어긋나면 서버가 조용히 0값을 받는다 — session_id 가 빈 채 닿으면 service 가 거절하므로
// 그 어긋남은 시끄럽게 드러난다(회수의 actor 와 달리 조용히 묻히지 않는다).
type claimLeaveReq struct {
	Project   string `json:"project"`
	SessionID string `json:"session_id"`
	// SessionCC 는 이 놓기를 만든 대화다(그 세션 행을 방금 읽은 cc - writerRef). 같은 대화의 다른 카드가 쥔 선점을 지목해 놓는 갈래는
	// 서버가 이것을 밝힌 요청에만 연다. 옛 서버는 모르는 칸을 버린다(카드 id 만 - 옛 동작).
	SessionCC string `json:"session_cc,omitempty"`
	ItemID    string `json:"item_id,omitempty"`
	Reason    string `json:"reason"`
}

// claimReleasePath 는 선점 하나의 회수 표면이다. 레인 회수와 같은 판정으로
// **세션이 아니라 항목 id 가 손잡이다** — 죽은 세션 명의로는 아무 호출도 못 한다.
func claimReleasePath(itemID string) string {
	return "/api/v1/items/" + urlPath(itemID) + "/claim/release"
}

// claimReleaseReq 는 선점 회수 본문이다. 필드 이름이 internal/api 의
// claimReleaseRequest 와 어긋나면 서버가 조용히 0값을 받는다 — actor 는 행위자가 아니라 자기 신고(claimed_actor)라,
// 빈 채 닿으면 판단 본문의 「자기 신고」 가 조용히 사라진다(행위자는 토큰의 주체다 - service.ActorLine, 이음매 시험이 잠근다).
type claimReleaseReq struct {
	Project string `json:"project"`
	Actor   string `json:"actor,omitempty"`
	Reason  string `json:"reason"`
}

// moveReq 는 POST /api/v1/items/{id}/move 의 본문이다.
// 필드 이름이 internal/api 의 moveRequest 와 어긋나면 서버가 조용히 0값을 받는다.
type moveReq struct {
	Project   string `json:"project"`
	SessionID string `json:"session_id"`
	To        string `json:"to"`
}

// afterCutPath 는 선행 하나를 끊는 표면이다.
func afterCutPath(itemID string) string {
	return "/api/v1/items/" + urlPath(itemID) + "/after/cut"
}

// afterCutReq 는 POST /api/v1/items/{id}/after/cut 의 본문이다.
//
// 필드 이름이 internal/api 의 cutAfterRequest 와 어긋나면 서버가 조용히 0값을 받는다 —
// 그리고 이 명령에서 그 실패는 특히 나쁘다. dep 이 빈 채 닿으면 서버는 "정확히 하나여야
// 한다"로 거절하는데, 사람은 자기가 방금 준 `--item` 을 다시 들여다본다. 이음매 시험이 잠근다.
//
// dep 은 **하나**다(add·finish 의 after 는 배열이다) — 이 동사는 한 번에 하나씩 끊는다.
// 여럿을 한 호출로 받으면 "셋 중 둘만 끊겼다"가 표현 불가능한 결과가 되고,
// 그때 사람이 무엇을 다시 시도해야 하는지 응답이 말할 수 없다.
type afterCutReq struct {
	Project   string    `json:"project"`
	SessionID string    `json:"session_id"`
	Dep       afterWire `json:"dep"`
}

// patchStateReq 는 PATCH /api/v1/sessions/{id} 의 본문이다.
// 필드 이름이 internal/api 의 patchSessionRequest 와 어긋나면 서버가 조용히 0값을 받고,
// 상태는 안 바뀐 채 200 이 돌아온다 — 그 실패는 어느 화면에도 안 뜬다.
type patchStateReq struct {
	State string `json:"state"`
	Why   string `json:"why"`
}

// closeIdleReq 는 POST /api/v1/sessions/{id}/close-idle 의 본문이다(internal/api 의 closeIdleRequest 와 같은 칸). SessionCC 는 그 종료 훅이
// 본 끝난 대화다 - 서버가 잠금 안에서 카드 행의 지금 cc 와 맞대 다르면(그 사이 다른 대화로 옮겨짐) 닫지 않는다. 비면 키째 빠진다.
type closeIdleReq struct {
	Why       string `json:"why"`
	SessionCC string `json:"session_cc,omitempty"`
}

// labelPath 는 항목의 꼬리표를 고치는 표면이다.
func labelPath(itemID string) string {
	return "/api/v1/items/" + urlPath(itemID) + "/label"
}

// labelReq 는 POST /api/v1/items/{id}/label 의 본문이다.
// 필드 이름이 internal/api 의 labelRequest 와 어긋나면 서버가 조용히 0값을 받는다
// (label_seam_test.go 가 잠근다).
type labelReq struct {
	Project   string `json:"project"`
	SessionID string `json:"session_id"`
	// SessionCC 는 이 요청을 만든 대화다(요청을 만들 때 서버에서 방금 읽은 그 세션 행의 cc). 비면 키째 빠진다 - 옛 서버 · 옛 멱등 지문과
	// 같은 본문이다. 물은 차례 관문이 이 값으로 /clear 전 대화의 늦은 요청을 가른다(internal/api 의 checkSessionCC).
	SessionCC string   `json:"session_cc,omitempty"`
	Add       []string `json:"add"`
	Rm        []string `json:"rm"`
}

// amendPath 는 POST /api/v1/items/{id}/amend 의 경로다.
func amendPath(itemID string) string {
	return "/api/v1/items/" + urlPath(itemID) + "/amend"
}

// showPath 는 GET /api/v1/items/{id} 의 경로다 — 질의 인자까지 포함한다.
//
// ★ **한 자리에 둔다.** 소비자가 둘(runShow · mcpBackend.ShowItem)이고, 읽기 경로는
// 이 문자열이 그대로 **캐시 키**다(Client.Read 가 path 로 캐시한다) — 두 벌이 갈리면
// 같은 조회가 캐시를 공유하지 않아 오프라인에서 한쪽만 답한다.
//
// ★★ 몸통은 **mcpsrv.ShowRESTPath** 다. 화면(RenderShow 의 절단 줄)이 "전문은 이 경로가
// 낸다"고 주는 문자열과 이 클라이언트가 실제로 치는 문자열이 두 벌이면 반드시 갈리고,
// 갈린 날 화면은 사람이 못 쓰는 경로를 준다(리뷰 Minor: 그쪽이 이스케이프를 안 하고 있었다).
//
// ★ session_id 는 비면 안 싣는다. 서버가 이 축을 선택으로 받고(워크스페이스 관문에만
// 쓴다) 빈 값을 실으면 캐시 키가 갈려 세션이 있을 때와 없을 때가 다른 항목이 된다.
// 화면은 이 인자를 안 낸다 — 되짚는 사람에게 남의 세션 id 는 좌표가 아니다.
func showPath(itemID, project, sessionID string) string {
	p := mcpsrv.ShowRESTPath(project, itemID)
	if strings.TrimSpace(sessionID) != "" {
		p += "&session_id=" + urlValue(sessionID)
	}
	return p
}

// amendReq 는 그 본문이다.
// 필드 이름이 internal/api 의 amendRequest 와 어긋나면 서버가 조용히 0값을 받는다
// (amend_seam_test.go 가 잠근다).
//
// ★ 포인터 셋은 **생략과 빈 값을 가르기 위한 것**이다. omitempty 를 붙이지 마라 —
// 빈 문자열을 가리키는 포인터가 통째로 사라져 "본문을 비워라"가 원리적으로 불가능해진다.
type amendReq struct {
	Project   string    `json:"project"`
	SessionID string    `json:"session_id"`
	Title     *string   `json:"title"`
	Body      *string   `json:"body"`
	Paths     *[]string `json:"paths"`
	Reason    string    `json:"reason"`
	// Decision · Lines 는 카드 칸이다(전용 경로 …/amend/card). 이 둘은 위 셋과 달리 omitempty 다 - 「칸 없음」이 곧 옛 경로의 요청이고,
	// 「줄 지움」은 Lines 안의 키 포인터(빈 배열)가 나른다.
	Decision *board.DecisionInput `json:"decision,omitempty"`
	Lines    *board.LinesInput    `json:"lines,omitempty"`
}

// conditionalAmendPath 는 POST /api/v1/items/{id}/amend/conditional 의 경로다(조건부 개정 - fd attach --backfill 전용). 이 경로를 모르는 옛
// 서버는 404 로 거절한다(조건 칸을 버리고 덮는 길이 없다).
func conditionalAmendPath(itemID string) string {
	return amendPath(itemID) + "/conditional"
}

// backfillAmendReq 는 조건부 개정의 본문이다: 지금 본문의 store.BodyDigest 가 ExpectedBodySHA256 일 때만 Body 로 바꾼다(열린 · 선점된 항목만).
// ★ attachBodied 가 아니라 attachSettled 다 - Body 는 backfill 이 그 실행의 --root 로만 판정 · 올리기를 마친 값이다. 보내는 길에 자동 첨부가
// 남은 경로 줄을 평소 허용(세션 스크래치 · attach_roots)으로 다시 판정하면 --root 밖 파일이 나간다(그사이 본문이 바뀌어 409 가 나도 바이트는
// 이미 서버에 있다).
type backfillAmendReq struct {
	Project            string `json:"project"`
	SessionID          string `json:"session_id"`
	Body               string `json:"body"`
	Reason             string `json:"reason"`
	ExpectedBodySHA256 string `json:"expected_body_sha256"`
}

func (backfillAmendReq) attachSettled() {}
