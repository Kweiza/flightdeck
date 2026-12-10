package judge

import (
	"encoding/json"
	"mime"
	"net/http"
	"time"

	"github.com/kweiza/flightdeck/internal/model"
)

// fd agent 의 순수 판정 셋: 서버 응답 갈래(AgentVerdict), 다시 붙기 전 기다림(Backoff), 바이트 없는 연결을 끊는 기한(NoByteTimeout).
// 부작용(요청 · 기다림 · 끊기)은 cmd/fd 의 agent 가 한다 - 여기는 값을 받아 갈래 하나를 낸다.

// 응답 본문의 꼴(AgentVerdict 의 bodyKind). 부르는 쪽이 AgentBodyKind 로 가른다.
const (
	BodyFdError       = "fd_error"        // fd 오류 꼴 JSON({"error":{"code":…}}) - code 가 함께 온다
	BodyPlainNotFound = "plain_not_found" // fd serve 화면 fallback 의 평문 404 고정 글(WebNotFoundText)
	BodyOther         = "other"           // 그 밖(프록시 · 게이트웨이 글 · 빈 본문 · 모르는 JSON)
)

// WebNotFoundText 는 fd serve 의 화면 fallback(internal/web)이 모르는 경로에 내는 text/plain 404 본문 그대로다(http.Error 가 끝 줄바꿈을
// 붙인다). 옛 서버의 스트림 경로는 이 글로 404 가 난다 - 시험이 실제 web 처리기의 응답을 재어 이 값과 맞댄다.
const WebNotFoundText = "flightdeck 화면에 그런 경로가 없다.\n보드는 / 다(진행 · 레인은 보드 머리의 「진행」).\n"

// NoRouteCode 는 api 의 라우트 없음 404 코드다(fallback 이 없는 조립).
const NoRouteCode = "no_route"

// AgentBodyKind 는 응답 본문의 꼴과 fd 오류 코드다. 순수 함수다. fd 오류 꼴은 code 가 빈 글이 아닌 것만이다 - 코드 없는 JSON 은 그 밖이다.
// 평문 404 는 Content-Type 이 text/plain 이고 본문이 고정 글과 바이트까지 같을 때만이다(같은 상태의 프록시 글과 가른다).
func AgentBodyKind(status int, contentType string, body []byte) (kind, code string) {
	var e struct {
		Error struct {
			Code string `json:"code"`
		} `json:"error"`
	}
	if json.Unmarshal(body, &e) == nil && e.Error.Code != "" {
		return BodyFdError, e.Error.Code
	}
	if status == http.StatusNotFound && string(body) == WebNotFoundText {
		if mt, _, err := mime.ParseMediaType(contentType); err == nil && mt == "text/plain" {
			return BodyPlainNotFound, ""
		}
	}
	return BodyOther, ""
}

// AgentHealthz 는 스트림 경로가 404 일 때 같은 서버의 /healthz 를 읽은 것이다. Product 는 정상 제품 응답(200 · JSON · api_version 있음)을
// 읽었다는 것이고, 거짓이면 판별 불가다. HasStreamV 는 그 응답에 device_stream_v 칸이 있는가다(능력 표지 - 새 서버는 늘 낸다).
type AgentHealthz struct {
	Product    bool
	HasStreamV bool
	StreamV    int
}

// fd agent 의 응답 갈래(AgentVerdict 의 값).
const (
	AgentOK          = "ok"           // 2xx
	AgentStop        = "stop"         // 자격증명 철회 · 모름: 그 서버를 멈춘다(fd login 한 줄, 토큰 파일 · 설정이 바뀌면 다시)
	AgentDisabled    = "disabled"     // 계정 꺼짐: 10분마다 다시 묻는다
	AgentForbidden   = "forbidden"    // 알림 표면 403: 멈춘다(토큰 파일 · 설정이 바뀌면 다시)
	AgentWarnBackoff = "warn_backoff" // 제품 코드 없는 401 · 모르는 403: 한 번 경고하고 백오프
	AgentBackoff     = "backoff"      // 5xx · 끊김 · 그 밖: 백오프
	AgentRetryAfter  = "retry_after"  // 429 · 503 에 Retry-After: 서버가 정한 만큼 + 지터
	AgentDropCursor  = "drop_cursor"  // 400 bad_last_event_id: 커서를 버리고 다시 붙는다
	AgentConflict    = "conflict"     // 409 agent_conflict: retry_after_s 뒤 같은 직전 세대로 다시 차지
	AgentRecharge    = "recharge"     // 409 agent_superseded: 손의 시도를 버리고 진행 중 쓰기를 취소한 뒤 다시 차지
	AgentNoStream    = "no_stream"    // 옛 서버: 스트림 없음(미확인 맞추기만 5분마다)
	AgentPathWarn    = "path_warn"    // 스트림을 아는 서버인데 경로가 404: 경로 · 프록시 경고 + 백오프
)

// 응답 갈래를 가르는 제품 코드(서버 auth · service 의 글 그대로 - judge 는 그 꾸러미를 못 부르므로 적어 두고, cmd/fd 시험이 그 상수와 맞댄다).
const (
	agentCodeRevoked   = "credential_revoked"
	agentCodeUnknown   = "credential_unknown"
	agentCodeDisabled  = "account_disabled"
	agentCodeForbidden = "notification_forbidden"
	agentCodeBadCursor = "bad_last_event_id"
)

// AgentVerdict 는 fd agent 가 받은 응답 하나의 갈래다. 순수 함수다. status 0 은 상태를 못 받은 것(끊김 · 미도달)이다. code 는 fd 오류
// 꼴의 error.code(bodyKind 가 BodyFdError 일 때만 뜻이 있다), retryAfter 는 Retry-After 머리가 해석되는가, hz 는 404 때 읽은 /healthz 다.
//
// ★ 멈춤은 제품 코드에만 한다: 코드 없는 401 은 앞단(프록시 · 게이트웨이)의 것일 수 있어 백오프다.
// ★ 옛 서버(스트림 없음)는 양성 근거 둘이 함께일 때만이다 - 정상 제품 /healthz 에 device_stream_v 가 없고 스트림 경로가 제품 404
// (평문 fallback 고정 글 · JSON no_route)일 때. 제품 꼴 아닌 404 는 서버가 스트림을 알면 경로 · 프록시 경고, 모르거나 판별 불가면 백오프다.
func AgentVerdict(status int, code, bodyKind string, retryAfter bool, hz AgentHealthz) string {
	fd := bodyKind == BodyFdError
	switch {
	case status >= 200 && status < 300:
		return AgentOK
	case status == http.StatusUnauthorized:
		switch {
		case fd && (code == agentCodeRevoked || code == agentCodeUnknown):
			return AgentStop
		case fd && code == agentCodeDisabled:
			return AgentDisabled
		}
		return AgentWarnBackoff
	case status == http.StatusForbidden:
		if fd && code == agentCodeForbidden {
			return AgentForbidden
		}
		return AgentWarnBackoff
	case status == http.StatusBadRequest && fd && code == agentCodeBadCursor:
		return AgentDropCursor
	case status == http.StatusConflict && fd && code == model.CodeAgentConflict:
		return AgentConflict
	case status == http.StatusConflict && fd && code == model.CodeAgentSuperseded:
		return AgentRecharge
	case status == http.StatusTooManyRequests || status == http.StatusServiceUnavailable:
		if retryAfter {
			return AgentRetryAfter
		}
		return AgentBackoff
	case status == http.StatusNotFound:
		product := bodyKind == BodyPlainNotFound || (fd && code == NoRouteCode)
		switch {
		case hz.HasStreamV:
			return AgentPathWarn
		case product && hz.Product:
			return AgentNoStream
		}
		return AgentBackoff
	}
	return AgentBackoff
}

// AgentOutcomeUnknown 은 상태를 받은 기기 API 쓰기 응답이 「결과 불명」인가다 - 참이면 서버(앱)가 그 요청을 적용했는지 모르니 같은 본문 ·
// 같은 멱등 키로 다시 보낸다(서버가 같은 결과로 재생한다). 순수 함수다. 앞단(프록시 · 게이트웨이)이 낸 5xx 만 불명이다. fd 오류 꼴은 앱이
// 내린 판정(쓰기 0)이라 5xx 라도 확정이고, 2xx · 4xx 도 확정이다 - 다음 요청은 지금 상태로 새로 짓는다. 상태를 못 받은 것(끊김 · 기한)은
// 부르는 쪽이 이미 불명으로 안다.
func AgentOutcomeUnknown(status int, bodyKind string) bool {
	return status >= 500 && bodyKind != BodyFdError
}

// 백오프 · 무바이트 상수.
const (
	AgentFirstRetry     = 2 * time.Second  // 첫 ready 전의 retry(서버 ready 의 retry_ms 가 오면 그것)
	AgentBackoffCeiling = 60 * time.Second // 지터 폭 b 의 상한 기준(b = min(60초 − retry, 1초 · 2^n))
	AgentLongLived      = 60 * time.Second // ready 뒤 이보다 오래 산 연결이 끝나면 n = 0 으로 센다
	AgentNoByteFloor    = 45 * time.Second // 무바이트 기한의 아래 경계
	AgentClockJump      = 5 * time.Second  // 5초 틱에서 벽시계 경과 − 단조 경과가 이보다 크면 잠자기 · 시계 뜀이다
)

// ClockJumped 는 앞 읽기(prevW · prevM)와 지금(w · m) 사이에 벽시계가 단조 시계보다 AgentClockJump 넘게 앞서 갔는가다(잠자기 · 시계
// 맞춤). 순수 함수다. 벽시계가 뒤로 간 것은 뜀으로 치지 않는다. 스트림 틱과 fd agent 의 관측 루프가 이 한 벌을 쓴다.
func ClockJumped(prevW, prevM, w, m time.Time) bool {
	return w.Sub(prevW)-m.Sub(prevM) > AgentClockJump
}

// BackoffIn 은 다시 붙기 전 기다림의 재료다. Retry 는 서버가 준 retry(첫 ready 전이면 AgentFirstRetry)이고 기다림의 최솟값이다. Fails 는
// 잇단 실패 수 n, Lived 는 끝난 연결이 ready 뒤 산 시간(AgentLongLived 를 넘으면 n = 0), RetryAfter 는 429 · 503 의 Retry-After(0 이면 없음)다.
type BackoffIn struct {
	Retry      time.Duration
	Fails      int
	Lived      time.Duration
	RetryAfter time.Duration
}

// Backoff 는 다시 붙기 전 기다림이다. 순수 함수다(u 는 [0, 1) 의 난수 - 부르는 쪽이 주입한다). 지연 = retry + U(0, b),
// b = min(60초 − retry, 1초 · 2^n). Retry-After 가 있으면 Retry-After + U(0, b) - 지터로 줄이지 않고, 60초를 넘어도 서버 지시가 이긴다.
func Backoff(in BackoffIn, u float64) time.Duration {
	retry := in.Retry
	if retry <= 0 {
		retry = AgentFirstRetry
	}
	n := in.Fails
	if in.Lived > AgentLongLived || n < 0 {
		n = 0
	}
	b := AgentBackoffCeiling - retry
	if n < 7 { // 1초 · 2^7 은 이미 60초를 넘는다 - 밀기 넘침을 막는다
		if step := time.Second << n; step < b {
			b = step
		}
	}
	if b < 0 {
		b = 0
	}
	if u < 0 || u >= 1 {
		u = 0
	}
	jitter := time.Duration(u * float64(b))
	if in.RetryAfter > 0 {
		return in.RetryAfter + jitter
	}
	return retry + jitter
}

// NoByteTimeout 은 한 바이트도 안 온 연결을 끊는 기한이다. 순수 함수다. max(45초, 2 · ping_s + 5초) - ready 전(ping_s 모름 · 0)은 45초다.
func NoByteTimeout(pingS int64) time.Duration {
	d := time.Duration(2*pingS+5) * time.Second
	if pingS <= 0 || d < AgentNoByteFloor {
		return AgentNoByteFloor
	}
	return d
}
