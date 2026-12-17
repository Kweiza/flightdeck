// Package model 은 flightdeck 의 도메인 타입을 담는다.
//
// 이 패키지는 다른 어떤 내부 패키지도 import 하지 않는다 — store·gitreader·api·mcpsrv 가
// 전부 여기에만 의존하므로, 여기가 순환을 만들면 전부가 엉킨다.
//
// 열거값은 상수로 둔다. 스키마의 CHECK 가 같은 값을 강제하므로 둘이 어긋나면 삽입이 실패한다 —
// 즉 이 파일과 schema.sql 은 **서로를 검사한다**. 한쪽만 고치면 시험이 빨간불을 낸다.
package model

import (
	"slices"
	"strings"
	"time"
)

// ─────────────────────────────────────────────────────────────────────────────
// 열거값 — schema.sql 의 CHECK 와 문자열이 정확히 일치해야 한다
// ─────────────────────────────────────────────────────────────────────────────

// SessionState 는 세션의 상태다.
//
// active 는 파생이고(최근 신호가 있으면 active), paused·blocked 만 사람이 쓴다 —
// "생각 중인 세션"과 "막힌 세션"은 관측상 구분되지 않기 때문이다.
// done 은 finish 호출이 만든다.
type SessionState string

const (
	SessionActive  SessionState = "active"
	SessionPaused  SessionState = "paused"
	SessionBlocked SessionState = "blocked" // blocked_why 필수 (스키마 CHECK)
	SessionDone    SessionState = "done"
)

// Closed 는 닫힌 카드인가다(done - 사람 · /clear 훅이 「끝났다」고 적은 관측이다, 나이 · 무응답에서 추론하지 않는다). 닫힌 카드는 선점을
// 새로 쥐지 않는다(pick) - 그 전에 쥔 선점이 남은 것은 옛 원장의 흔적이고, 그 세션이 그것을 놓으러 오지 않는다(마무리 꼬리의 HolderEnded).
func (s SessionState) Closed() bool { return s == SessionDone }

// SignalKind 는 생존 '사실'의 종류다. 판정이 아니다.
//
// 넷을 나란히 두고 합치지 않는다. 하나만 보면 반드시 오판한다 —
// 에이전트가 긴 도구를 돌리는 동안 Prompt 는 안 오지만 Tool 은 오고,
// 사람이 읽기만 하는 동안은 Prompt 만 온다.
// Commit·Push 는 서버의 git 리더가 직접 관측하는 유일한 신호다(클라이언트를 안 믿는다).
//
// ★ MCP 는 **도구 호출**이다 — 그 이상도 이하도 아니다. 세션을 여는 것과 상태를
// 바꾸는 것은 여기 안 들어간다(그렇게 찍던 두 자리를 지웠다). 다만 조회 전용 도구도,
// 판단 저장(service.Note — REST 로 열려 있어 PreCompact 훅의 자동 초안이 들어온다)도
// 이 신호를 찍는다. 그래서 MCP 는 "살아 있다"이지 "일하고 있다"가 아니다.
type SignalKind string

const (
	SignalPrompt SignalKind = "prompt"
	SignalTool   SignalKind = "tool"
	SignalMCP    SignalKind = "mcp"
	SignalCommit SignalKind = "commit"
	SignalPush   SignalKind = "push"
)

// FootprintOrigin 은 그 경로를 어떻게 알게 됐는지다.
//
// 뭉개지 않는다. 뭉개면 "선언했으나 안 건드림"과 "선언 없이 건드림"이 구분되지 않고,
// 그러면 "겹침 없음"과 "이 축을 안 본다"도 구분되지 않는다.
type FootprintOrigin string

const (
	OriginObserved FootprintOrigin = "observed" // PostToolUse 훅이 실제 편집을 봤다 — service.Beat
	OriginDeclared FootprintOrigin = "declared" // 세션이 집을 때 선언했다 — ★ 지금 생산자가 없다(아래)
	OriginClaimed  FootprintOrigin = "claimed"  // 항목이 선언한 경로 — service.Pick
)

// ★ OriginDeclared 를 만드는 자리가 지금 **하나도 없다.**
//
// 유일한 생산자였던 POST /api/v1/footprints 를 2026-08-05 에 지웠다 — 그 표면을 치는
// 클라이언트가 0건이었고, 그래서 `declared` 행도 DB 에 **0건**이었다(observed 592 ·
// claimed 140 실측). 지운 근거 전문은 api/handlers_session.go 의 그 자리에 있다.
//
// 열거에서는 **안 뺐다.** 스키마 CHECK(footprint.origin)와 PK 가 셋을 전제하고 있어
// 빼면 마이그레이션이 되고, 그것은 이 축의 문제가 아니다. 그리고 이 값의 뜻("세션이
// 집을 때 선언했다")은 여전히 유효하다 — 되살릴 자리가 생기면 그때 생산자를 만들면 된다.
// 다만 **지금 이 값을 근거로 무엇을 판정하지 마라.** 항상 0건이다.

// ItemState 는 큐 항목의 상태다.
type ItemState string

const (
	ItemOpen    ItemState = "open"
	ItemClaimed ItemState = "claimed"
	ItemDone    ItemState = "done"
	ItemDropped ItemState = "dropped" // close_reason 필수 (스키마 CHECK)
)

// ClosedItemStates 는 닫힌 상태 집합이다(done · dropped). 보드의 닫힘 열(board.Column)과 show 가족 셈의 닫힘이 이 한 집합을 쓴다 -
// 원장 문장(store 의 자식 셈)도 이 목록을 인자로 싣는다.
var ClosedItemStates = []ItemState{ItemDone, ItemDropped}

// Closed 는 닫힌 상태인가다(ClosedItemStates).
func (s ItemState) Closed() bool { return slices.Contains(ClosedItemStates, s) }

// JudgmentKind 는 사람이 남기는 판단의 종류다. 이것만이 원리적으로 파생 불가한 자산이다.
type JudgmentKind string

const (
	JudgmentHandoff  JudgmentKind = "handoff"  // 랜딩된 것·검증 방법·일부러 안 한 것·후속
	JudgmentDecision JudgmentKind = "decision" // 되돌리기 비싼 결정과 근거
	JudgmentBlocked  JudgmentKind = "blocked"
	JudgmentAsk      JudgmentKind = "ask" // 남이 건드리면 곤란한 것 — 커밋 전 의도의 유일한 축
	JudgmentNow      JudgmentKind = "now"
	JudgmentRejected JudgmentKind = "rejected" // 검토했으나 기각한 후보
	JudgmentNotDone  JudgmentKind = "not-done" // 일부러 안 한 것
	JudgmentVerified JudgmentKind = "verified" // 확인했으나 "문제 없음"이었던 조사
	JudgmentDraft    JudgmentKind = "draft"    // PreCompact 자동 초안
)

// SnapshotMethod 는 그 수치가 어떻게 나왔는지다.
// Manual 이면 evidence 가 필수다(스키마 CHECK) — 근거 없는 숫자를 못 넣게 한다.
type SnapshotMethod string

const (
	SnapshotCommand SnapshotMethod = "command"
	SnapshotManual  SnapshotMethod = "manual"
)

// ─────────────────────────────────────────────────────────────────────────────
// 엔티티
// ─────────────────────────────────────────────────────────────────────────────

type Project struct {
	ID            string
	Path          string
	RemoteURL     string // 비어 있어도 Tier A 는 완전히 돈다
	DefaultBranch string
	Config        string // .flightdeck.yaml 캐시(JSON). 정본은 레포 안의 파일
	ConfigFromSHA string
	CreatedAt     time.Time
	// PinnedAt·ArchivedAt 는 **표시 축**이다. 제로값이 "아님"이고, 둘 다 사람이 화면에서
	// 정한다. 판정 경로(겹침·처방·추천)는 이 둘을 안 읽는다 — 읽는 순간 접어 둔 프로젝트가
	// 조용히 조율에서 빠진다.
	PinnedAt   time.Time
	ArchivedAt time.Time
}

// RepoFingerprint 는 프로젝트 키가 가리키는 저장소의 지문이다(project_repo, 증분 048). Roots 는 루트 커밋 sha(소문자 hex) 집합,
// Remotes 는 정규화한 원격 주소(judge.NormalizeRemote) 집합이다. 둘 다 정렬 · 중복 없음이다(judge.CanonicalFingerprint).
type RepoFingerprint struct {
	Roots   []string `json:"roots"`
	Remotes []string `json:"remotes"`
}

// Empty 는 지문이 하나도 없는가다 - 세션 열기의 자동 등록으로 생긴 옛 프로젝트가 그렇다.
func (f RepoFingerprint) Empty() bool { return len(f.Roots) == 0 && len(f.Remotes) == 0 }

// SeenWorktree 는 한 기기의 세션이 열렸던 워크트리 하나다(`fd project register --suggest` - GET /api/v1/worktrees/seen). Worktree 는
// 그 기기 안에서만 뜻이 있는 절대경로이고, Project 는 그 워크트리의 가장 최근 세션의 프로젝트 키다.
type SeenWorktree struct {
	Worktree   string    `json:"worktree"`
	Project    string    `json:"project"`
	LastOpened time.Time `json:"last_opened"`
}

// WorkspaceMember 는 루트 프로젝트가 선언한 멤버 레포 하나다(증분 014).
//
// ★ 이 타입이 model 에 사는 이유는 **세 계층이 같은 값을 나르기 때문**이다:
// judge 가 커밋된 `.flightdeck.yaml` 에서 뜯고(ParseWorkspace), store 가 캐시 표에
// 넣고, service 가 절대경로로 풀어 git 을 읽는다. 계층마다 제 타입을 두면 그 사이
// 변환이 세 벌 생기고, 변환은 필드를 하나 빠뜨려도 컴파일이 통과한다.
//
// Path 는 **루트 상대**다 — 절대경로를 담지 않는 근거는 증분 014 의 머리말에 있다.
type WorkspaceMember struct {
	// Project 는 멤버 레포의 프로젝트 id 다. 파일에서 비어 오면 Path 의 마지막 마디로
	// 채워지는데, 그 채움은 **judge.MemberProjectID 한 자리**에서만 일어난다 —
	// 이 구조체가 store 에 닿을 때는 이미 채워져 있다(빈 값은 저장하지 않는다).
	Project string
	Path    string
}

type Machine struct {
	ID        string
	Hostname  string
	FirstSeen time.Time
	LastSeen  time.Time
}

// Session 은 한 Claude Code 세션이다.
//
// 정체는 (MachineID, Worktree, CCSessionID) 3중키다. 워크트리 경로만으로는 안 된다 —
// 경로는 규율상 재사용되고(지우고 다시 만든다), 그러면 옛 세션 행과 합쳐진다.
// 그리고 이 타입 어디에도 접두 일치가 없으므로 조상 트리의 등록을 물려받는 것이 불가능하다.
//
// Ended 필드가 없다. 세션 종료를 신뢰성 있게 감지할 수단이 없으므로
// 채웠다면 반드시 거짓으로 채워졌을 것이다.
// PID 필드도 없다 — pid 死를 근거로 살아 있는 세션을 죽었다고 판정한 사고가 실재한다.
type Session struct {
	ID          string // 서버 발급 ULID
	Project     string
	MachineID   string
	Worktree    string
	CCSessionID string
	Label       string // 표시 전용. 어떤 필터의 축도 아니다
	State       SessionState
	BlockedWhy  string
	OpenedAt    time.Time

	// Harness 는 이 카드를 연 도구다(claude·codex). **선언에서만 온다**(--harness).
	//
	// ★ 빈 값이 「미상」이고, 그것을 claude 로 접지 않는다 — 환경으로는 못 가르기
	// 때문이다(중첩 실행이 양방향으로 거짓말한다). 원장에서는 NULL 로 산다.
	//
	// ★ **3중키에 안 들어간다.** 좌표가 아니라 속성이다 — 키에 넣으면 표기 하나가
	// 바뀔 때 같은 세션이 다른 카드가 된다.
	Harness string

	// LaunchRel 은 이 Claude Code 세션을 띄운 폴더를 그 폴더의 저장소 뿌리 기준으로 적은 상대 경로다(증분 026). nil 이 「모른다」
	// (옛 클라이언트 · 옛 행 · 관측 실패), "" 가 뿌리다. Attended 는 사람이 연 세션인가의 관측이다(nil = 모른다).
	//
	// ★ 둘 다 fd 훅이 세션을 열 때 싣는 **로컬 관측**이다 - 권한 근거가 아니다(같은 기기 자격을 나눠 쓰는 프로세스 사이에는 사람 ·
	// 프로세스별 인증이 없다). 세션 열기가 실었을 때만 덮고, 생략은 있던 관측을 안 지운다(Harness 와 같은 규율). omitempty 라 값이
	// 없는 행의 응답 바이트는 이 칸이 생기기 전과 같다.
	//
	// ★ 증분 038(옛 받는 곳 적기를 걷음) 뒤로는 세션을 연 그 순간의 값이고 그 뒤로 갱신되지 않는다 - 받는 세션 사다리 · 화면의
	// 띄운 자리 · attended 표시는 이 칸이 아니라 기기 관측(device_session - fd agent 가 맡긴 목록)만 쓴다. 이 칸을 지금 관측으로 읽지 마라.
	LaunchRel *string `json:",omitempty"`
	Attended  *bool   `json:",omitempty"`
}

// 하네스 이름 — 정체가 **어느 도구**에서 왔는가(DESIGN 「14. 하네스 축」).
//
// ★ 자리가 여기인 이유: 소비자가 세 패키지다 — mcpsrv(환경 축을 고른다) · judge(처방
// 문법을 고른다) · store/render(화면에 찍는다). judge 는 mcpsrv 를 import 할 수 없고
// (역방향 의존이다) model 은 아무것도 import 하지 않으므로, 셋이 함께 볼 수 있는 자리는
// 여기 하나뿐이다. 값을 두 벌로 두면 한쪽만 고쳐진 날 그 어긋남이 조용하다.
const (
	HarnessClaude = "claude"
	HarnessCodex  = "codex"
)

// HarnessLabel 은 화면에 찍을 하네스 이름이다. 선언이 없으면 「미상」이다.
//
// ★ 문자열이 mcpsrv 의 Identity.HarnessLabel 과 **같아야 한다.** 한쪽은 관측 직후의
// 배너가, 다른 쪽은 원장을 읽은 보드가 쓰는데 두 화면이 같은 상태를 다르게 부르면
// 사람이 그것을 두 가지 일로 읽는다.
func (s Session) HarnessLabel() string {
	if strings.TrimSpace(s.Harness) == "" {
		return "미상"
	}
	return s.Harness
}

type Workspace struct {
	SessionID string
	Project   string
	Path      string
	IsPrimary bool
}

type Signal struct {
	SessionID string
	Kind      SignalKind
	At        time.Time
}

type Footprint struct {
	SessionID string
	Path      string
	Origin    FootprintOrigin
	FirstAt   time.Time
	LastAt    time.Time
}

type RefState struct {
	Project string
	Ref     string
	SHA     string
	Subject string
	At      time.Time // 관측 시각. UI 가 신선도를 이걸로 표시한다
}

// ChangeSet 은 두 커밋 사이의 변경 경로다.
// 변경 시점에 계산해 불변으로 보관한다 — 브랜치가 지워져도 남는다.
type ChangeSet struct {
	Project    string
	BaseSHA    string
	HeadSHA    string
	Paths      []string
	ComputedAt time.Time
}

type Item struct {
	Project     string
	ID          string // 브랜치 이름으로도 쓰이므로 전역 유일해야 한다
	Title       string
	Body        string
	Paths       []string
	Labels      []string // 표시 전용
	State       ItemState
	CloseReason string
	LandedRef   string // 러너가 실제로 fast-forward 한 sha 만
	CreatedAt   time.Time
	ClosedAt    *time.Time
	After       []After
	// CreatedSession 은 이 항목을 만든 세션이다(item.created_session, 쓰기만 - 읽기는 안 채운다). 비면 세션 없이 만든 것이다. 원장에
	// 없는 세션 id 면 저장 계층이 칸을 비운다(store 의 AddItem) - 출처 칸 하나가 등록을 깨지 않게.
	// 만든 계정(item.created_by)은 칸이 없다 - 저장 계층이 쓰기 ctx 의 주체에서 채운다.
	CreatedSession string
	// Assignee 는 이 카드의 담당자 계정 id 다(item.assignee, 증분 022). 사람 차례(status:human)에는 늘 있다(V3 - 서버가 쓰기 Tx 안에서
	// 기본값을 채우고, 스키마 트리거가 마지막으로 막는다). 비면 담당자가 없다.
	Assignee string
	// DispatchedBy 는 이 카드에 status:running 을 단 세션이다(item.dispatched_by, 증분 022). 요청 본문이 아니라 그 쓰기를 부른
	// 세션(원장에 있을 때만)에서 서버가 채운다. 비면 띄운 세션을 모른다.
	DispatchedBy string
	// InheritedBy · InheritedCC 는 후속 카드가 원래 카드에서 물려받은 띄운 대화다(item.inherited_by · inherited_cc, 증분 040 - 쓰기만,
	// 읽기는 안 채운다). 사람 차례 진입 사다리의 띄운 대화 칸이 그 카드 자신의 띄운 세션이 없을 때 쓴다. DispatchedBy(status:running 을
	// 단 세션)와 따로다 - 띄우지 않은 후속은 진행 현황 · 칸반의 작업 중 사용자에 안 오른다. service 의 Finish 만 싣는다.
	InheritedBy string `json:"-"`
	InheritedCC string `json:"-"`
	// SubprojectPin 은 사람이 이 카드에 고른 서브 프로젝트 이름이다(item.subproject_pin, 증분 025). 비면 자동이다(읽을 때 경로로
	// 계산한다 - 저장하지 않는다). 원장의 NULL 이 빈 글이다 - 이름 꼴(정의와 같다)이 빈 글을 안 받으므로 둘이 섞이지 않는다.
	// ★ JSON 에서 비면 칸째 빠진다(omitempty) - 고정 없는 카드의 응답 바이트가 이 칸 전과 같다.
	SubprojectPin string `json:",omitempty"`
	// Parent 는 이 카드의 부모 좌표다(item.parent_project · item.parent_id, 증분 027). nil 이면 부모가 없다. 원장의 「NULL = 같은
	// 프로젝트」 관례를 읽는 쪽이 몰라도 되게 늘 채운 좌표({project, item})로 낸다(store 의 scanItem). 가리키는 항목이 원장에 없을
	// 수 있다(지워진 프로젝트 · 옛 판의 이동) - 읽기는 그 좌표를 그대로 낸다.
	// ★ JSON 에서 비면 칸째 빠진다(omitempty) - 부모 없는 카드의 응답 바이트가 이 칸 전과 같다.
	Parent *ItemRef `json:",omitempty"`
}

// ItemRef 는 항목 하나의 전체 좌표다(프로젝트 · id). 부모 칸 · item.parent 이벤트 · API 가 이 한 꼴({project, item})로 싣는다 -
// 항목 id 에 `/` 가 들어갈 수 있어 「프로젝트/id」 한 글로는 못 가른다.
type ItemRef struct {
	Project string `json:"project"`
	Item    string `json:"item"`
}

// ClaimRef 는 세션이 지금 쥔 선점 하나의 항목 좌표와 그 항목의 원장 부모 좌표다(같은 일의 갈래 표지 - judge.SameWorkNote 의 재료).
type ClaimRef struct {
	Item   ItemRef  `json:"item"`
	Parent *ItemRef `json:"parent,omitempty"`
}

// OpenChildren 은 부모 하나의 열린(닫히지 않은 - ClosedItemStates 밖) 자식이다. 부모 pick 판정(judge.OpenChildrenRejection)의 재료다.
// Total 은 읽기 범위와 무관하게 센 수다(범위 밖 열린 자식도 부모를 막는다). Hidden 은 그중 읽기 범위 밖 수이고 좌표를 싣지 않는다.
// Listed 는 범위 안 열린 자식의 앞 몇 개(만든 시각 · 프로젝트 · id 순)다 - 범위 밖을 가린 **뒤**에 고른다.
type OpenChildren struct {
	Total  int       `json:"total"`
	Hidden int       `json:"hidden"`
	Listed []ItemRef `json:"listed,omitempty"`
}

// OpenChildListLimit 은 부모 pick 거절이 명령과 함께 싣는 열린 자식의 수다(나머지는 수로만).
const OpenChildListLimit = 3

// ParentTurn 은 마지막 자식을 닫은 마무리(finish)가 응답 꼬리에 싣는 부모의 「닫을 차례」다: 이 마무리로 부모 Parent 의 자식 Total 개가
// 다 닫혔다(store 의 item.children_closed 와 같은 전이 - 같은 트랜잭션에서 읽었다). 부모는 자동으로 닫히지 않는다.
//
// ★ 읽기 범위: 부모 프로젝트가 요청 세션의 읽기 범위 밖이면 OutOfScope 이고 Holder · HolderSession · Commands 가 없다(좌표 Parent 는
// 마무리한 항목 자기 행의 부모 칸과 같은 값이라 싣는다 - show 와 같은 규칙). Unread 면 범위 · 쥔 세션을 못 읽었다(전이 자체는 섰다).
type ParentTurn struct {
	Parent     ItemRef `json:"parent"`
	Total      int     `json:"total"`
	OutOfScope bool    `json:"out_of_scope,omitempty"`
	Unread     bool    `json:"unread,omitempty"`
	// Holder 는 부모를 지금 쥔 쪽이다: ParentHolderSelf(이 마무리의 세션) · ParentHolderOther(다른 세션 - HolderSession) ·
	// ParentHolderNone(아무도). 범위 밖이거나 못 읽었으면 빈 글이다.
	Holder        string `json:"holder,omitempty"`
	HolderSession string `json:"holder_session,omitempty"`
	// HolderEnded 는 부모를 쥔 다른 세션(ParentHolderOther)이 닫힌 카드라는 것이다(SessionState.Closed): 그 세션은 부모를 닫으러 오지
	// 않는데 선점은 남아 있어, 누구의 pick 도 서지 않는다(남의 살아 있는 선점 - store.JudgeClaim). 사람이 사유를 달아 회수해야 다음
	// 세션이 집는다 - 그래서 쥔 쪽을 「없음」으로 접지 않고 pick 명령도 내지 않는다(그 명령은 claim_held 로 거절된다).
	HolderEnded bool `json:"holder_ended,omitempty"`
	// Commands 는 이 세션이 칠 명령이다(쥔 쪽이 없을 때 부모 pick - 끼운 값은 인용됐다). 그 뒤의 finish 는 판단 본문이 있어야 해서
	// 틀 명령으로 내지 않는다.
	Commands []string `json:"commands,omitempty"`
}

// ParentTurn.Holder 의 값.
const (
	ParentHolderSelf  = "self"
	ParentHolderOther = "other"
	ParentHolderNone  = "none"
)

// ChildCount 는 항목 하나를 가리키는 자식 셈이다(Open 은 닫히지 않은 수, Total 은 상태 무관 전부 - ItemFamily 의 셈과 같은 뜻). 보드의
// 「닫을 차례」 칩(열린 부모 && Total > 0 && Open == 0)의 재료다 - 칩 판정은 board.ChildrenClosed 한 규칙이고(Go 판이 정본), 그 답은
// 표 하나(internal/board/testdata/cards.json)가 잠근다.
type ChildCount struct {
	Open  int `json:"open"`
	Total int `json:"total"`
}

// FamilyChildLimit 은 show 가족 칸이 싣는 자식 목록의 상한이다. 셈(Open · Total)은 상한 없이 전부 센다 - 목록만 자른다.
const FamilyChildLimit = 50

// FamilyTitleLimit 은 가족 칸의 부모 · 자식 제목을 서버가 자르는 룬 수다. 목록 상한(FamilyChildLimit)과 짝이라 가족 칸의 응답 크기가
// 목록 수 × 이 상한으로 묶인다 - 제목 전문을 실으면 긴 제목 자식 몇 개로 클라이언트의 응답 읽기 상한을 넘겨 본문까지 못 읽는다.
const FamilyTitleLimit = 200

// ItemBrief 는 가족 칸의 항목 요약이다: 좌표({project, item})와 제목 · 상태. 원장에 없는 부모는 좌표만 찬다(ItemFamily.ParentMissing).
// 제목은 FamilyTitleLimit 룬까지이고, 잘렸으면 TitleTruncated 다(전문은 그 카드의 show).
type ItemBrief struct {
	ItemRef
	Title          string    `json:"title,omitempty"`
	TitleTruncated bool      `json:"title_truncated,omitempty"`
	State          ItemState `json:"state,omitempty"`
}

// ItemFamily 는 항목 하나의 가족이다(show - 같은 스냅숏에서 읽는다): 부모 요약과 자식 셈 · 자식 목록.
//
// ★ 셈과 목록은 별개다: Total 은 이 항목을 가리키는 자식 전부(상태 무관)이고 Open 은 그중 닫히지 않은 것(open · claimed)이다. 닫힘은
// Total-Open(Closed)이다. Children 은 created_at · project · id 순 앞 FamilyChildLimit 개뿐이라 Total 보다 적을 수 있다(Unlisted).
// 부모도 자식도 없으면 빈 값이다 - 「가족을 못 읽었다」는 이 값이 아니라 칸이 없는 것(nil)과 파생 실패로 말한다.
//
// ★ 읽기 범위: 부모 · 자식 좌표의 프로젝트가 호출자의 읽기 범위 밖이면(show 가 요청 카드에 쓰는 워크스페이스 관문과 같은 판정) 좌표 ·
// 제목 · 상태를 싣지 않는다. 범위 밖 자식은 Open · Total 에는 들고 OutOfScope 한 수로만 드러나며 목록에 없다. 범위 밖 부모는
// ParentOutOfScope 이고 Parent 가 없다(ParentMissing 이 아니다 - 원장에 없다고 말하지 않는다).
type ItemFamily struct {
	// Parent 는 이 항목의 부모 요약이다(부모가 없거나 범위 밖이면 nil). 좌표는 항목의 Parent 그대로다.
	Parent *ItemBrief `json:"parent,omitempty"`
	// ParentMissing 은 부모 좌표가 원장의 어느 항목도 가리키지 않는다는 뜻이다(지워진 프로젝트 · 옛 판의 이동) - 그때 Parent 는 좌표만 찬다.
	ParentMissing bool `json:"parent_missing,omitempty"`
	// ParentOutOfScope 는 부모가 호출자의 읽기 범위 밖 프로젝트라 요약을 싣지 않았다는 뜻이다.
	ParentOutOfScope bool `json:"parent_out_of_scope,omitempty"`
	Open             int  `json:"open"`
	Total            int  `json:"total"`
	// OutOfScope 는 Total 중 읽기 범위 밖 프로젝트의 자식 수다(목록에 없다).
	OutOfScope int         `json:"out_of_scope,omitempty"`
	Children   []ItemBrief `json:"children,omitempty"`
	// Truncated 는 목록이 범위 안 자식을 다 싣지 못했다는 뜻이다(상한 FamilyChildLimit) - Unlisted() > 0 과 같다. JSON 소비자는 이것으로
	// 목록의 끝을 판단한다(셈과 목록 길이를 맞대지 않아도 된다).
	Truncated bool `json:"truncated"`
}

// Closed 는 닫힌 자식 수다(Total-Open).
func (f ItemFamily) Closed() int { return f.Total - f.Open }

// Unlisted 는 범위 안인데 목록 상한 밖이라 Children 에 안 실린 자식 수다(범위 밖 수 OutOfScope 는 따로다).
func (f ItemFamily) Unlisted() int { return f.Total - f.OutOfScope - len(f.Children) }

// SameRef 는 두 좌표가 같은 항목을 가리키는가다(둘 다 nil 이면 참 - 「부모 없음」끼리).
func SameRef(a, b *ItemRef) bool {
	if a == nil || b == nil {
		return a == nil && b == nil
	}
	return *a == *b
}

// HumanTurn 은 항목 하나의 사람 차례 세대다(store 가 원장의 진입 · 사람 동작 기록에서 파생한다 - store 의 humanturn.go).
type HumanTurn struct {
	// Turn 은 가장 늦은 사람 차례 진입 기록의 id 다. 한 번도 안 들어갔으면(또는 그 기록 이전에 들어갔으면) 0 이다. 사람 차례에 다시
	// 들어갈 때마다 커진다 - 했어 뒤 다시 묻기처럼 꼬리표 · 본문 · 노트가 모두 원래대로여도 갈린다.
	Turn int64
	// Acted 는 그 진입 뒤에 남은 가장 늦은 사람 동작 기록의 동작 이름이다(고르기 choose · 했어 done, 이름을 못 읽은 기록은
	// HumanActCarried), 없으면 빈 글. 비지 않으면 이 차례의 고르기 · 했어가 이미 남았다(옛 보드가 노트만 쓰고 꼬리표에서 실패한
	// 반쪽도 여기 걸린다). 배포 전 카드(Turn 0, 동작 기록 없음)에 세션 없는 고르기 노트가 있으면 고르기다(store 의 humanTurnOf).
	Acted string
	// Note 는 그 동작이 남긴 노트다(동작 기록이 저장한 판단 id 로 읽는다 - 배포 전 카드는 그 고르기 노트). 고른 보기는 이 노트에서
	// 읽는다(board.ViewOf). 동작이 없거나 기록에 노트가 없으면 nil 이다.
	Note *Judgment
	// Via 는 그 동작이 들어온 출처다(HumanActVia - 동작 기록 payload 의 via). 동작이 없으면 빈 글이다. 출처를 적지 않은 기록(이 칸 앞의
	// 보드 동작 · 이동이 이어 남긴 기록)과 모르는 값은 보드다. ViaCC 는 채팅 출처일 때 그 답을 쓴 대화의 cc(payload 의 cc)다 - 같은
	// 대화의 채팅끼리만 「나중 말이 이긴다」를 가르는 재료다. 채팅이 아니면 빈 글이다.
	Via   string
	ViaCC string
	// ViaMachine · ViaSeq 는 채팅 출처일 때 그 답을 쓴 대화의 기계와 그 대화 안의 순번이다(payload 의 machine · seq - 없으면 빈 글 · 0).
	// 같은 대화(기계, cc)의 뒤 답만 앞 답을 정정한다(service 의 judgeChoose).
	ViaMachine string
	ViaSeq     int64
}

// 사람 동작의 출처(HumanTurn.Via)다.
const (
	HumanActViaBoard = "board" // 보드(화면 · /act) - 출처를 적지 않은 기록도 여기다
	HumanActViaChat  = "chat"  // 채팅 답(그 답을 쓴 대화의 정산)
)

// HumanActVia 는 동작 기록 payload 의 via 원문 raw(없으면 빈 글)를 출처로 읽는다. 순수 함수다. 채팅만 채팅이고 나머지(빈 글 · 모르는 값)는
// 보드다 - 출처를 모르는 고름을 「같은 대화의 채팅」으로 읽지 않는 쪽(정정이 아니라 엇갈림으로 접는 쪽)이다.
func HumanActVia(raw string) string {
	if raw == HumanActViaChat {
		return HumanActViaChat
	}
	return HumanActViaBoard
}

// TurnAsker 는 사람 차례 진입 기록(payload 의 asker)에 싣는 물은 세션이다: 원장 세션 id 와 그 대화의 열쇠(기계 · cc - 묻는 순간의 값,
// 작업자가 물었으면 띄운 순간의 부모 대화). 같은 대화는 (기계, cc) 로 맞댄다(judge.DoorbellLadder 의 askerLadder). 셋 다 비지 않는다.
type TurnAsker struct {
	Session string `json:"session"`
	Machine string `json:"machine"`
	CC      string `json:"cc"`
}

// HumanActCarried 는 이름을 모르는 사람 동작 기록의 동작 이름이다(옮긴 카드가 옛 프로젝트의 기록을 이을 때 그 이름을 못 읽은 경우).
const HumanActCarried = "carried"

// Subproject 는 프로젝트 하나 안의 이름 붙은 경로 범위(서브 프로젝트 정의) 한 줄이다(project_subproject, 증분 024). 현재값의
// 정본이다 - 개정 이력(SubprojectRevision)에서 다시 계산하지 않는다.
type Subproject struct {
	Name      string
	Paths     []string // 정리된 범위(judge.CanonicalScope - 성분 정리 · 정렬 · 중복 없음, 서로 품는 경로 없음). 비지 않는다
	CreatedAt time.Time
	UpdatedAt time.Time
}

// 서브 프로젝트 개정의 종류(project_subproject_revision.op).
const (
	SubprojectSet = "set" // 이름 하나의 범위를 정하거나 바꾼다
	SubprojectRm  = "rm"  // 이름 하나를 지운다
	SubprojectAck = "ack" // 정의는 그대로 두고 「지금 저장소 모양을 보고 이대로 둔다」를 기준(base)과 함께 남긴다
)

// SubprojectRevision 은 서브 프로젝트 정의의 개정 한 줄이다(project_subproject_revision, 추가 전용). 프로젝트마다 Rev 가 1 부터
// 빈칸 없이 오른다.
//
// ★ Before 는 **고치기 직전의 값**이다(ItemRevision 과 같은 결). nil 이면 그 이름이 없었다(set 의 새 이름). 고친 뒤 값은 다음
// 개정의 Before(없으면 지금 정의)에서 읽는다 - judge.SubprojectHistory.
type SubprojectRevision struct {
	Rev         int64
	At          time.Time
	Op          string
	Name        string   // ack 면 빈 글
	Before      []string // nil 이면 그 이름이 없었다
	Reason      string
	Author      string   // 계정 id
	AuthorLogin string   // 읽을 때 account 에서 붙인다(계정이 사라졌으면 빈 글)
	Machine     string   // 화면(via=web)이면 빈 글
	SessionID   string   // via=session 일 때만
	Via         string   // session · web · cli
	BaseSHA     string   // 쓸 때의 기본 브랜치 머리(못 읽었으면 빈 글, ack 는 늘 있다)
	BaseTop     []string // ack 가 읽은 저장소 최상위 이름(그 밖은 nil)
	IdemKey     string   // 이 개정을 만든 요청의 멱등 키(주체 범위 키의 sha256 hex). 서버 안 호출이면 빈 글
	IdemFP      string   // 그 요청의 지문(멱등 키가 있을 때만)
	// Pinned 는 rm 개정이 정의를 지우기 직전에 센 그 이름의 카드 고정 수다(project_subproject_revision.pinned_open · pinned_closed,
	// 증분 025). 저장 계층이 rm 의 지우기와 같은 트랜잭션에서 세어 채운다 - 부르는 쪽이 채운 값은 쓰지 않는다. set · ack 와 판 25
	// 전에 남은 rm 은 nil 이다(세지 않았다). JSON 에서 nil 이면 칸째 빠진다.
	Pinned *SubprojectPinned `json:",omitempty"`
}

// SubprojectPinned 는 서브 프로젝트 이름 하나에 고정된 카드 수다. Open 은 열린 카드(open · claimed), Closed 는 닫힌 카드(done ·
// dropped)다.
type SubprojectPinned struct {
	Open, Closed int64
}

// ItemRevision 은 항목 본문의 개정 이력 한 행이다(증분 016, 추가 전용).
//
// ★ 여기 든 Title·Body·Paths 는 **고치기 직전의 값**이지 새 값이 아니다
// (migrations/016_item_revision.sql 머리말 — 현재 값은 item 한 곳에만 있어서
// 두 표가 어긋날 자리가 원리적으로 없다).
type ItemRevision struct {
	Rev int
	At  time.Time
	// SessionID 는 누가 고쳤나다. **빈 문자열일 수 있다** — 세션을 못 얻어도 개정은
	// 남긴다(증분 016 의 컬럼 주석). 0값을 "세션 0번"으로 읽으면 안 된다.
	SessionID string
	Title     string // ★ 고치기 직전의 값
	Body      string
	Paths     []string
	Reason    string
	// Changed 는 **이 개정이 실제로 바꾼 축**이다. 표에는 없고 사슬로 복원한다 —
	// 이 행의 옛 값과 다음 행의 옛 값(마지막 행이면 지금 값)을 비교한 결과다.
	// 채우는 것은 store.MarkItemRevisionChanges 이고, 안 채우면 nil 이다.
	Changed []string
}

// After 는 선행 조건이다. 셋 중 **정확히 하나**만 채운다(스키마 CHECK).
// 브랜치 이름을 담을 자리가 없다 — 랜딩이 끝나면 브랜치가 지워져
// 조건이 충족되는 바로 그 순간 판정이 해석 불가가 되기 때문이다.
type After struct {
	Item string
	Job  string
	SHA  string
	// Project 는 **Item 이 어느 프로젝트의 것인가**다(증분 015). 비면 이 항목과 같은
	// 프로젝트이고, 증분 이전의 모든 선행이 그 상태다 — 그래서 빈 값이 곧 기존 동작이다.
	//
	// ★ Job·SHA 에는 안 쓴다. sha 는 전역 유일하고(커밋 해시), 잡은 Tier B 라 아직
	// 프로젝트를 넘는 형태가 없다. 세 축에 다 붙이면 안 쓰는 두 축이 「채워도 되나」라는
	// 질문을 만들고, 그 질문의 답이 코드 어디에도 없게 된다.
	Project string
}

type Claim struct {
	Project     string
	ItemID      string
	SessionID   string
	At          time.Time
	ReleasedAt  *time.Time
	ForceReason string
}

// PickEval 은 추천 1건과 탈락 사유 전부다.
// 사유가 없으면 큐는 블랙박스가 되고, 블랙박스는 두 번째 세션부터 무시된다.
type PickEval struct {
	Project   string
	SessionID string
	At        time.Time
	Picked    string // 묶음 **선두**의 항목 id. 빈 문자열이면 적격 0건
	// PickedWith 는 선두를 뺀 나머지다. 비면 단독이었다는 뜻이고,
	// 저장에서 NULL 이 된다 — 빈 배열로 쓰지 않는다.
	PickedWith []string
	Rejected   []Rejection
}

type Rejection struct {
	Item   string `json:"item"`
	Reason string `json:"reason_code"`
	Detail string `json:"detail"`
	// Commands 는 이 탈락을 풀려고 칠 명령이다(열린 자식 거절의 자식 pick 명령 - judge.OpenChildrenRejection). Detail 과 따로 싣는다:
	// 화면은 Detail 을 줄 예산(추천 120 · 묶음 160 룬)에서 자르는데, 명령이 그 안에 섞이면 잘린 명령이 남는다. 명령은 줄마다 통째로 낸다.
	Commands []string `json:"commands,omitempty"`
}

type Judgment struct {
	ID         string
	Project    string
	SessionID  string
	At         time.Time
	Kind       JudgmentKind
	Title      string
	Body       string
	Supersedes string
	Links      []JudgmentLink
}

type JudgmentLink struct {
	TargetKind string // item | job | commit | session
	TargetID   string

	// TargetProject 는 이 링크가 가리키는 것이 **어느 프로젝트의** 것인가다.
	//
	// ★ 빈 값은 "모른다"가 아니라 **판단 자신의 프로젝트**다. 읽는 쪽이
	// COALESCE(target_project, judgment.project) 로 해석하므로, 증분 이전에 쌓인
	// 링크 4240건은 컬럼이 NULL 인 채로 지금까지와 똑같이 읽힌다 — 백필이 필요 없다.
	// 그 무해함이 이 필드를 NOT NULL 로 안 만든 이유다.
	//
	// ★ 채워지는 것은 **교차 프로젝트 링크뿐**이다. A 프로젝트 세션이 B 프로젝트
	// 항목에 판단을 걸면 여기에 B 가 실리고, 그래야 B 를 집는 세션이 그 판단을 본다.
	// 이 필드가 없던 동안 그런 링크 10건이 원장에 들어갔고 한 번도 안 읽혔다.
	TargetProject string
}

type Snapshot struct {
	Project     string
	Key         string
	Value       string
	Method      SnapshotMethod
	Evidence    string // Method=Manual 이면 필수
	InputDigest string // 현재 트리와 다르면 UI 가 "낡음"을 붙인다
	ComputedAt  time.Time
}

type ResourceHold struct {
	ID          int64
	Project     string
	Resource    string
	SessionID   string
	JobID       string
	AcquiredAt  time.Time
	ReleasedAt  *time.Time
	ForceReason string
}

// LandingLeftKind 는 랜딩 줄에서 빠진 종류다. schema 의 CHECK 와 문자열이 정확히 일치해야 한다.
//
// 종류를 사유와 한 컬럼에 뭉개지 않는다 — `force:<사유>` 접두 파싱은
// api/idempotency.go 가 이미 기각한 방식이다. 종류는 CHECK 로, 사유는 별도 컬럼으로 둔다.
type LandingLeftKind string

const (
	// LandingLeftOK 는 **"랜딩됐다"가 아니다.** 세션이 ok 로 보고하고 레인을 놓았다는 뜻뿐이다.
	// 랜딩 sha 의 출처는 러너가 실제로 fast-forward 한 sha 하나이고(설계 §5),
	// 클라이언트 자기 보고를 그 자리에 넣으면 "남의 커밋이 이 항목의 랜딩 sha 로 박힌"
	// 결함(3회 관측)이 이름만 바꿔 부활한다. Item.LandedRef 를 이 값으로 채우지 마라.
	LandingLeftOK LandingLeftKind = "ok"

	LandingLeftFail   LandingLeftKind = "fail"   // 검증 실패. left_detail 필수(스키마 CHECK)
	LandingLeftLeave  LandingLeftKind = "leave"  // 줄 서 놓고 스스로 빠졌다. left_detail 필수
	LandingLeftFinish LandingLeftKind = "finish" // 세션이 마무리하며 함께 닫혔다
	LandingLeftForce  LandingLeftKind = "force"  // 사람이 회수했다. left_detail 필수
)

// LandingRow 는 랜딩 레인 줄의 한 자리다. **ID 가 곧 순번이다.**
// GrantedAt 이 없다 — "쥐었나"는 resource_hold 의 부분 유니크 인덱스가 정본이다.
type LandingRow struct {
	ID         int64
	Project    string
	SessionID  string
	EnqueuedAt time.Time
	LeftAt     *time.Time // nil 이면 아직 줄에 있다
	LeftKind   LandingLeftKind
	LeftDetail string
	Resources  []string // 이 행이 줄 선 자원들(정렬). 008 이전 행은 마이그레이션이 'landing' 을 백필했다
}

type Event struct {
	ID        int64
	At        time.Time
	Project   string
	SessionID string
	Kind      string
	Payload   string // JSON
}

// CloseDeclaration 은 이 항목을 닫으려다 롤백된 선언이다.
//
// ★ 뜻은 "일이 끝났다"가 아니라 **"이 항목은 닫혀야 한다는 판단이 본문과 함께 내려졌다"**이다.
// 원장의 item.finish 는 트랜잭션 첫 문장에서 예약되고 롤백 갈래에서도 흘러가므로, 그 이벤트가
// 있는데 항목이 아직 열려 있다면 그 시도는 죽은 것이다 — 그리고 그때 쓰인 판단 본문도 함께
// 죽었다(실측 10300·5421·5060·3032 바이트).
//
// ★ 이 타입이 **model 에 있는 이유.** store 도 judge 도 이것을 손에 쥐는데 둘 사이에는 의존이
// 없다(store 는 judge 를 import 하지 않고, judge 의 import 는 model 하나뿐이다). 어느 한쪽에
// 두면 없던 방향의 의존이 새로 생긴다. Rejection 이 같은 모양의 선례다 — judge 가 만들고
// store 가 저장한다.
//
// ★ Done 과 Dropped 을 **합쳐 담지 않는다.** 처방이 갈린다 — done 은 "이미 랜딩됐을 수 있다",
// dropped 는 "이미 버리기로 판정됐을 수 있다"이고, 실측 384건 중 dropped 가 76건(20%)이다.
type CloseDeclaration struct {
	Done        int       // mode=done 인 선언 수
	Dropped     int       // mode=dropped 인 선언 수
	Last        time.Time // 마지막 선언 시각
	LastSession string    // 마지막 선언을 한 세션 id
	LastMode    string    // 마지막 선언의 mode ("done" | "dropped")
}

// Count 는 mode 를 가리지 않은 선언 수다. "몇 번 선언됐나"는 합이다.
func (d CloseDeclaration) Count() int { return d.Done + d.Dropped }

// ─────────────────────────────────────────────────────────────────────────────
// 조회 결과 — 화면과 도구가 쓰는 조립 타입
// ─────────────────────────────────────────────────────────────────────────────

// LineDelta 는 경로 하나의 증감이다.
//
// ★ **이것을 나르는 맵에서 키가 없는 것은 0 이 아니라 "못 읽었다"** 다. 둘을 뭉개면
// "안 만졌다"와 "못 쟀다"가 같은 화면이 되고, 그것이 이 축이 없애려는 오탐의 거울상이다.
// 바로 아래 SessionView.Signals 가 같은 관용을 쓴다("없는 종류는 키가 없다").
//
// 규모를 못 재는 자리가 넷 있고 넷 다 키 부재로 접힌다 — 이진 파일(numstat 이 `-`/`-` 를 낸다) ·
// 미추적 파일(numstat 에 아예 안 나온다) · footprint 에만 있는 경로 · git 파생 실패.
type LineDelta struct {
	Added   int
	Removed int
}

// SessionView 는 board 가 세션 하나에 대해 보여주는 전부다.
//
// "죽었다"는 필드가 없다. 신호 넷의 나이를 숫자로만 낸다 —
// 불리언을 만드는 순간 그것이 회수·회피·탈락 셋의 상류가 되고,
// 그 판정은 실측에서 두 번 틀렸다.
type SessionView struct {
	Session Session
	Signals map[SignalKind]time.Time // 없는 종류는 키가 없다. 0값과 부재를 가른다
	Paths   []string                 // footprint ∪ change_set
	// PathDelta 는 Paths 중 규모를 잰 것의 증감이다(커밋 구간 + 미커밋 구간의 **합**).
	//
	// ★ **없는 키는 0 이 아니라 "못 읽었다"** 다 — 바로 위 Signals 와 같은 관용이다.
	// 이진 파일 · 미추적 파일 · footprint 에만 있는 경로 · git 파생 실패가 그 자리다.
	// Paths 와 합치지 않는 이유가 이것이다: 합치면 "바뀌었는데 못 쟀다"를 표현할 수 없다.
	//
	// 두 구간(`forkSHA..branch` 와 `HEAD..worktree`)은 **서로소**라 더하면 갈래 지점
	// 이후 전부가 정확히 나온다. 어느 쪽이 이기는 규칙이 필요 없다.
	PathDelta    map[string]LineDelta
	HasFootprint bool     // false 면 "발자국 없음"을 명시한다. 침묵하지 않는다
	Claims       []string // 선점한 항목 id
	LastNote     *Judgment
	Branch       string
	BranchSHA    string
	AheadMain    int
}

// Freshness 는 파생값이 언제 관측된 것인지다.
// 모든 패널에 붙는다 — 서버가 죽었을 때 마지막 상태가 현재 사실인 척하는 것을 구조로 막는다.
type Freshness struct {
	Source     string // "git" | "cache" | "db"
	ObservedAt time.Time
	Stale      bool
}

// StampLayout 은 원장이 시각을 저장하는 표기다(UTC · 마이크로초 6자리 고정, store 의 timeLayout 이 이 값이다).
const StampLayout = "2006-01-02T15:04:05.000000Z"

// BoardView 는 서버 보드의 저장된 보기 하나다(board_view, 증분 028). Owner 가 비면 프로젝트 공용, 아니면 그 계정만 보는 개인 보기다
// (원장 CHECK - 개인 보기의 주인은 만든 사람). Spec 은 board.ParseViewSpec 이 다시 지은 정규 JSON 글이다(원장은 해석하지 않는다).
// Rev 는 고칠 때마다 오르는 개정 번호다(화면이 본 번호로 맞댄다 - 409).
type BoardView struct {
	ID, Project, Owner, Name, Kind, Spec string
	Rev                                  int64
	CreatedBy                            string
	CreatedAt                            time.Time
	UpdatedBy                            string
	UpdatedAt                            time.Time
}

// BoardViewPref 는 사람 하나의 보기 탭 자리(Position - 작은 것이 앞) · 숨김이다(board_view_pref, 증분 028). 보기를 지우면 함께 지워진다.
type BoardViewPref struct {
	ViewID   string `json:"view_id"`
	Position int64  `json:"position"`
	Hidden   bool   `json:"hidden"`
}

// Notification 은 알림 원장(증분 029)의 알림 하나를 **받는 계정 하나의 눈으로** 본 것이다(그 계정의 대상 행과 알림 행을 이은 것).
//   - Title 은 카드의 지금 제목이고(읽을 때 잇는다), Actor 는 동작한 계정의 로그인이다(전환 주체면 빈 글).
//   - RingBy 는 누가 울리나다(RingLedger · RingOutside). 전달 칸(DeliveredAt · DeliveredRung · Delivery)은 받는 계정 자기 몫의 시도
//     행에서 판정이 낸다(judge.Delivery): DeliveredAt 은 그 계정 몫 delivered 가운데 가장 이른 끝난 때(서버 시각), DeliveredRung 은 그
//     시도의 칸이다 - 둘 다 delivered 가 없으면 null 이다(unknown 은 「전달 불명」이라 안 채운다). Delivery 는 전달 상태이고 ring_by
//     outside 면 null 이다(원장이 울리지 않아 **재지 않는다** - 「전달 대기」로도 「전달됨」으로도 읽지 않는다).
//   - 확인(acked_*)은 받는 계정의 처리 흔적 · 손 확인, 처리됨(handled_*)은 다른 계정의 선점 · 누군가의 닫기다. 미확인은 둘 다 빈 것이다.
type Notification struct {
	ID          int64      `json:"id"`
	Project     string     `json:"project"`
	Item        string     `json:"item"`
	Title       string     `json:"title"`
	Kind        string     `json:"kind"`
	Rule        string     `json:"rule"`
	Actor       string     `json:"actor"`
	CreatedAt   time.Time  `json:"created_at"`
	JudgmentID  string     `json:"judgment_id"`
	RingBy      string     `json:"ring_by"`
	DeliveredAt *time.Time `json:"delivered_at"`
	// DeliveredRung · Delivery 는 위 RingBy 설명의 전달 칸이다.
	DeliveredRung *int       `json:"delivered_rung"`
	Delivery      *Delivery  `json:"delivery"`
	AckedAt       *time.Time `json:"acked_at"`
	AckVia        string     `json:"ack_via"`
	HandledAt     *time.Time `json:"handled_at"`
	HandledVia    string     `json:"handled_via"`
	// HandledSession 은 처리됨을 친 쓰기의 세션이다(세션 없는 닫기 - 화면 폐기 · 서버 닫기면 빈 글). 「닫힘」을 누가 했는지 가른다.
	HandledSession string `json:"handled_session,omitempty"`
}

// Unacked 는 확인도 처리됨도 아닌가다(미확인 수 · 꼬리 줄이 세는 것).
func (n Notification) Unacked() bool { return n.AckedAt == nil && n.HandledAt == nil }
