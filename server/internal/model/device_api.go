package model

import (
	"bytes"
	"context"
	"encoding/json"
)

// 원장 초인종의 와이어 계약(증분 031 · 기기 API · 스트림 v2). 서버(api · service · store)와 fd agent(cmd/fd)가 이 꼴 하나를 같이 쓴다 -
// 한쪽이 칸 이름 · 코드 글을 따로 적어 어긋나지 않게.
//
//   - 원장 발송 표지: `/ui/` 쓰기와 `/api/v1` 쓰기(머리 `Fd-Ring` 이 `ledger` 거나 없음)가 낸 알림은 ring_by ledger(원장이 계획하고 fd agent
//     가 울린다), outside 는 서버 안 호출과 0.104 전에 적힌 행(옛 Python 보드가 자기 동작을 곧바로 울던 길)뿐이다. 값은 미들웨어 한 자리가 정해 문맥에 싣고(WithRing) 알림을 쓰는
//     한 자리(store 의 Tx.Notify)가 읽는다(RingOf).
//   - 기기 API 는 셋이다: 세션 목록 PUT(생존 · 관측 · 점유), 미완료 시도 GET, 시도 결과 보고 POST(.../delivered). 모두 계정 기기 토큰만.
//   - 시각은 서버 시계 하나다. 기기 시계는 서버로 안 간다(agent 는 expires_in_ms · age_s 와 자기 단조 시계만 쓴다).

// HeaderRing 은 /api/v1 쓰기가 원장 발송을 고르는 요청 머리다. 값은 RingLedger 하나만 받는다(그 밖 값은 400 bad_ring).
const HeaderRing = "Fd-Ring"

// 알림의 ring_by - 누가 울리나다(notification.ring_by CHECK 와 같은 글).
const (
	RingOutside = "outside"
	RingLedger  = "ledger"
)

type ringKey struct{}

// WithRing 은 이 요청이 낼 알림의 ring_by 를 문맥에 싣는다(API 미들웨어 한 자리).
func WithRing(ctx context.Context, v string) context.Context {
	return context.WithValue(ctx, ringKey{}, v)
}

// RingOf 는 문맥의 ring_by 다. 없거나 모르는 값이면 outside 다 - 표지 없는 길(옛 fd · 서버 안 호출)은 원장이 울리지 않는다.
func RingOf(ctx context.Context) string {
	if ctx != nil {
		if v, _ := ctx.Value(ringKey{}).(string); v == RingLedger {
			return RingLedger
		}
	}
	return RingOutside
}

// 기기 API 한도와 시간 상수(서버 판정과 agent 가 같은 값을 본다).
const (
	DeviceSessionsMax   = 64  // PUT 한 번의 세션 수 상한(넘으면 400 too_many_sessions, 부분 갈음 없음)
	AttemptReportMax    = 16  // 보고 한 번의 시도 수 상한
	AttemptsPageMax     = 100 // GET attempts 한 쪽의 상한
	DeviceAliveSeconds  = 120 // 관측 생존 창(observed_at + 120초)
	AttemptLeaseSeconds = 90  // 시도 임대 기한
	ChargeHoldSeconds   = 120 // 다른 실행의 차지를 거절하는 창(지금 점유가 이만큼 안에 보고했으면 409 agent_conflict)
	// DeviceUnheardSeconds 는 기기 스트림의 끊기 문턱이다: 그 기기 토큰으로 인가를 지난 요청이 이만큼 넘게 없으면 서버가 그 기기의 스트림을
	// 다음 재인가에서 `bye unheard` 로 끊는다. 보장에서 끌어낸 값이 아니라 고른 값이다 - 살아 있는 agent 의 세션 목록 PUT(60초 주기, 409 한 번이면
	// 약 2분)을 넷 못 들은 것이고 관측 생존 창의 두 배다. REST 가 인증 입구에 못 닿는 동안은 살아 있는 기기도 끊길 수 있다(다시 붙으면 된다).
	DeviceUnheardSeconds = 240
)

// 기기 API 의 오류 코드(error.code). not_found · 401 · 403 notification_forbidden 은 이미 나간 계약 그대로다.
const (
	CodeBadRing          = "bad_ring"
	CodeTooManySessions  = "too_many_sessions"
	CodeBadSessions      = "bad_sessions"
	CodeSessionForbidden = "session_forbidden"
	CodeAgentConflict    = "agent_conflict"   // error.current = AgentConflictDetail
	CodeAgentSuperseded  = "agent_superseded" // (agent, gen) 이 지금 점유가 아니다
	CodeSeqConflict      = "seq_conflict"
	CodeAttemptForbidden = "attempt_forbidden" // error.current = AttemptsDetail
	CodeAttemptSettled   = "attempt_settled"   // error.current = AttemptsDetail
	CodeDupAttempt       = "dup_attempt"
	CodeBadWhy           = "bad_why"
	CodeBadReport        = "bad_report" // 꼴 틀림(agent · gen · attempts 비거나 상한 넘음 · outcome 밖)
)

// AgentConflictDetail 은 409 agent_conflict 의 error.current 다.
type AgentConflictDetail struct {
	RetryAfterS int64 `json:"retry_after_s"`
}

// AttemptsDetail 은 403 attempt_forbidden · 409 attempt_settled 의 error.current 다. 자기 계정 시도의 id 만 싣는다(오라클 아님).
type AttemptsDetail struct {
	Attempts []int64 `json:"attempts"`
}

// SessionsDetail 은 403 session_forbidden · 400 bad_sessions 의 error.current 다. 요청이 실은 세션 id 가운데 거절의 까닭이 된 것만,
// 자기 계정 범위에서 싣는다(남의 계정 세션은 원장에 없는 세션처럼 다룬다 - 있음을 알리지 않는다). 목록 전체의 꼴이 틀린 거절(agent · run ·
// gen 따위)에는 없다. agent 는 짚인 세션만 빼고 곧 다시 보낸다.
type SessionsDetail struct {
	Sessions []string `json:"sessions"`
}

// 시도의 끝값(notification_attempt.outcome CHECK 와 같은 글). planned 는 끝값이 없는 상태(NULL)다.
const (
	OutcomeDelivered = "delivered" // 줄을 끝까지 썼다(수신 확인은 아니다)
	OutcomeUnknown   = "unknown"   // 쓰다 끊겼다(전달 불명)
	OutcomeFailed    = "failed"    // 한 바이트도 안 갔다
	OutcomeExpired   = "expired"   // 서버가 끝냈다(기한 · 철회 · 생존 끊김 · 점유 바뀜 · 대상 닫힘 · 넘김)
	OutcomeSkipped   = "skipped"   // 고른 칸 후보가 행동한 세션뿐이었다
)

// 끝값의 까닭(why) - 끝값마다 허용 목록이 다르다(judge.RingWhy 가 판정한다).
const (
	WhyDeadNoSocket      = "dead_no_socket"     // failed: 소켓이 없다
	WhyDeadRefused       = "dead_refused"       // failed: 연결 거절
	WhyTimeout           = "timeout"            // failed: 연결 · 쓰기 전 기한
	WhyStaleRegistration = "stale_registration" // failed: 등록의 소켓 객체가 바뀌었다
	WhyNotLocal          = "not_local"          // failed: 이 기기에 그 세션의 등록이 없다
	WhyCCMismatch        = "cc_mismatch"        // failed: 등록의 cc 가 시도의 cc 와 다르다
	WhyWriteTimeout      = "write_timeout"      // unknown: 쓰다 기한
	WhyWriteBroken       = "write_broken"       // unknown: 쓰다 끊김
	WhyLease             = "lease"              // expired: 임대 기한
	WhyWithdrawn         = "withdrawn"          // expired: 세션이 목록에서 빠졌다
	WhyLapsed            = "lapsed"             // expired: 관측이 120초 넘게 끊겼다
	WhySuperseded        = "superseded"         // expired: 점유(agent 실행)가 바뀌었다
	WhyClosed            = "closed"             // expired: 대상이 닫혔다(확인 · 처리됨)
	WhyTurnEnded         = "turn_ended"         // expired: 알림이 난 물은 차례가 끝났다(다시 물음 · 진행 중 · 사람 차례 밖)
	WhyReassigned        = "reassigned"         // expired: 물은 세션이 다른 대화로 넘어갔다(넘기기 · 대기열) - 늦은 결과를 받지 않는다
	WhyActor             = "actor"              // skipped: 행동한 세션뿐
)

// PUT /api/v1/devices/self/sessions 의 요청이다.
//   - Agent: 상태 폴더의 agent id(32 hex), Run: 이 실행의 차지 키(32 hex, 파일에 안 쓴다).
//   - Gen 0 은 차지(그 서버에 대한 실행의 첫 PUT 과 409 agent_superseded 뒤에만)이고 그때 PrevGen(상태 파일의 gen, 없으면 0)이 필수다.
//     Gen > 0 이면 PrevGen 은 없어야 한다.
//   - Seq: 같은 세대 안에서 오르는 번호(≥ 1). 같은 Seq 의 재전송은 같은 본문이어야 한다.
type DeviceSessionsPut struct {
	Agent    string             `json:"agent"`
	Run      string             `json:"run"`
	Gen      int64              `json:"gen"`
	PrevGen  *int64             `json:"prev_gen,omitempty"`
	Seq      int64              `json:"seq"`
	Sessions []DeviceSessionObs `json:"sessions"`
}

// DeviceSessionObs 는 세션 하나의 관측이다. ID 는 원장 세션 id(등록의 fd_session), Reg 는 등록 지문(기기 소금으로 감은 cc · 소켓 객체,
// 16 hex), Obs 는 이 실행 안에서 그 세션의 실제 관측(무쓰기 connect 성공)마다 오르는 번호다 - 캐시 재전송은 같은 Obs 를 싣는다.
// LaunchRel · Attended 는 세 갈래다: 생략(같은 Reg 면 있던 값) · null(NULL) · 값. 소켓 · 모드 칸은 일부러 없다.
type DeviceSessionObs struct {
	ID        string    `json:"id"`
	Reg       string    `json:"reg"`
	Obs       int64     `json:"obs"`
	LaunchRel OptString `json:"launch_rel,omitzero"`
	Attended  OptBool   `json:"attended,omitzero"`
}

// DeviceSessionsResult 는 PUT 의 200 응답이다. Accepted 는 적은 세션 수, Unknown 은 원장에 없는 세션 id(안 적었다). Stale 은 옛 Seq(쓰기 0),
// Unchanged 는 같은 Seq · 같은 본문의 재생(쓰기 0)이다.
type DeviceSessionsResult struct {
	Gen       int64    `json:"gen"`
	Accepted  int      `json:"accepted"`
	Unknown   []string `json:"unknown"`
	AliveS    int64    `json:"alive_s"`
	Stale     bool     `json:"stale"`
	Unchanged bool     `json:"unchanged"`
}

// DeviceAttempt 는 GET /api/v1/devices/self/attempts?agent&gen&after&limit 의 항목 하나다(이 기기 · 지금 세대 · 기한 안 · 대상 열림 ·
// ledger 의 planned 시도, id 오름). Gen · Lease 는 임대(보고에 그대로 되싣는다), CreatedAt · Notification · Round · Session 은 로컬 논리 키다.
// AgeS 는 알림이 난 뒤 지난 초(서버 시계), ExpiresInMS 는 임대 기한까지 남은 밀리초(서버 시계)다.
type DeviceAttempt struct {
	ID           int64  `json:"id"`
	Gen          int64  `json:"gen"`
	Lease        int64  `json:"lease"`
	Notification int64  `json:"notification"`
	CreatedAt    string `json:"created_at"` // StampLayout 그대로
	AgeS         int64  `json:"age_s"`
	Round        int    `json:"round"`
	Rung         int    `json:"rung"`
	Session      string `json:"session"`
	CC           string `json:"cc"`
	Kind         string `json:"kind"`
	Project      string `json:"project"`
	Item         string `json:"item"`
	ExpiresInMS  int64  `json:"expires_in_ms"`
}

// DeviceAttemptsPage 는 GET attempts 의 응답이다. More 가 참이면 마지막 id 를 after 로 다음 쪽을 읽는다.
type DeviceAttemptsPage struct {
	Attempts []DeviceAttempt `json:"attempts"`
	More     bool            `json:"more"`
}

// AttemptReport 는 POST /api/v1/notifications/{id}/delivered 의 요청이다(시도 결과 보고 - 수신 확인이 아니다). Attempts 는 그 알림의 시도들,
// 1~16개, 같은 id 두 번은 400 dup_attempt.
type AttemptReport struct {
	Agent    string              `json:"agent"`
	Gen      int64               `json:"gen"`
	Attempts []AttemptReportItem `json:"attempts"`
}

// AttemptReportItem 은 시도 하나의 결과다. Gen · Lease 는 GET attempts 가 준 임대 그대로, Outcome 은 delivered · unknown · failed 하나.
// CreatedAt · Round · Session 은 그 시도의 논리 키(GET attempts 가 준 알림 created_at · 회차 · 세션 그대로)다 - 서버는 같은 쓰기 Tx 에서
// 지금 행과 맞대고, 어긋나면 그 항목을 stale 로 돌려준다(쓰기 0). 덤프 복원 뒤 번호가 다시 쓰여도 옛 결과가 새 행을 닫지 못하게 한다.
type AttemptReportItem struct {
	ID        int64  `json:"id"`
	Gen       int64  `json:"gen"`
	Lease     int64  `json:"lease"`
	CreatedAt string `json:"created_at"` // StampLayout 그대로
	Round     int    `json:"round"`
	Session   string `json:"session"`
	Outcome   string `json:"outcome"`
	Why       string `json:"why,omitempty"`
}

// 보고 항목 하나의 결과(AttemptReportResult.Result).
const (
	ReportSettled   = "settled"   // 이번에 끝값을 적었다
	ReportUnchanged = "unchanged" // 같은 임대 · 같은 끝값이 이미 있다(쓰기 0)
	ReportStale     = "stale"     // 임대(gen, lease) 또는 논리 키(created_at · round · session)가 지금 행과 다르다(쓰기 0)
)

// AttemptReportResults 는 보고의 200 응답이다.
type AttemptReportResults struct {
	Results []AttemptReportResult `json:"results"`
}

// AttemptReportResult 는 보고 항목 하나의 결과다.
type AttemptReportResult struct {
	ID     int64  `json:"id"`
	Result string `json:"result"`
}

// 기기 스트림 v2: ready.v = 2 · /healthz device_stream_v = 2. 새 프레임 `data: {"kind":"plan"}` 는 `id:` 줄이 없다 - 알림 커서를 안
// 움직이는 「계획 다시 읽기」 신호다(시도는 재임대로 되돌아가 단조 커서가 놓친다 - 미완료 시도 목록이 정본, 신호는 힌트).
const (
	DeviceStreamV     = 2
	StreamFrameReady  = "ready"
	StreamFrameNotify = "notify"
	StreamFrameResync = "resync"
	StreamFramePlan   = "plan"
)

// 전달 상태(Delivery.State) - 받는 계정 자기 몫의 「안 읽힘」 · 「전달 대기」 판정(judge.Delivery).
const (
	DeliveryRinging   = "ringing"   // 기한 안 planned 시도가 있다
	DeliveryDelivered = "delivered" // 전달됨(난 뒤 15분 안)
	DeliveryUnread    = "unread"    // 전달됐는데 15분 넘게 확인이 없다(안 읽힘 N분)
	DeliveryUnknown   = "unknown"   // 전달 불명(delivered 없이 unknown 뿐)
	DeliveryWaiting   = "waiting"   // 전달 대기(받을 세션이 없거나 다 실패 · 쉼)
	DeliveryAcked     = "acked"     // 확인됨
	DeliveryHandled   = "handled"   // 처리됨
	DeliveryNone      = "none"      // 고른 칸 후보가 행동한 세션뿐이라 울리지 않았다
)

// Delivery 는 알림 목록 항목의 전달 상태다(ring_by outside 면 항목의 delivery 가 null). Minutes 는 unread 일 때 created_at 부터 지난 분,
// Rounds 는 지금까지 연 회차 수다.
type Delivery struct {
	State   string `json:"state"`
	Minutes int64  `json:"minutes,omitempty"`
	Rounds  int    `json:"rounds"`
	// Reassigned 는 그 쌍의 시도 가운데 넘기기가 다른 대화로 옮겨 끝낸 것(expired · reassigned)이 있다는 것이다 - 화면 글 「넘겨짐」. 상태는
	// 그대로 재고(옮긴 뒤의 시도가 정한다) 이 표지가 「못 받음」과 「넘겨짐」을 가른다.
	Reassigned bool `json:"reassigned,omitempty"`
}

// OptString 은 세 갈래 칸이다: 생략(Set 거짓) · null(Set 참 · Null 참) · 값(Set 참 · V). `omitzero` 와 함께 쓴다.
type OptString struct {
	Set, Null bool
	V         string
}

// IsZero 는 생략인가다(omitzero).
func (o OptString) IsZero() bool { return !o.Set }

// MarshalJSON 은 null 또는 글을 낸다.
func (o OptString) MarshalJSON() ([]byte, error) {
	if o.Null {
		return []byte("null"), nil
	}
	return json.Marshal(o.V)
}

// UnmarshalJSON 은 칸이 있을 때만 불린다(null 포함) - 생략은 Set 거짓 그대로다.
func (o *OptString) UnmarshalJSON(b []byte) error {
	o.Set = true
	if bytes.Equal(bytes.TrimSpace(b), []byte("null")) {
		o.Null, o.V = true, ""
		return nil
	}
	o.Null = false
	return json.Unmarshal(b, &o.V)
}

// Ptr 은 값이면 그 글, 생략 · null 이면 nil 이다.
func (o OptString) Ptr() *string {
	if !o.Set || o.Null {
		return nil
	}
	v := o.V
	return &v
}

// OptBool 은 OptString 과 같은 세 갈래 참거짓이다.
type OptBool struct {
	Set, Null bool
	V         bool
}

// IsZero 는 생략인가다(omitzero).
func (o OptBool) IsZero() bool { return !o.Set }

// MarshalJSON 은 null 또는 참거짓을 낸다.
func (o OptBool) MarshalJSON() ([]byte, error) {
	if o.Null {
		return []byte("null"), nil
	}
	return json.Marshal(o.V)
}

// UnmarshalJSON 은 칸이 있을 때만 불린다(null 포함).
func (o *OptBool) UnmarshalJSON(b []byte) error {
	o.Set = true
	if bytes.Equal(bytes.TrimSpace(b), []byte("null")) {
		o.Null, o.V = true, false
		return nil
	}
	o.Null = false
	return json.Unmarshal(b, &o.V)
}

// Ptr 은 값이면 그 참거짓, 생략 · null 이면 nil 이다.
func (o OptBool) Ptr() *bool {
	if !o.Set || o.Null {
		return nil
	}
	v := o.V
	return &v
}
