package judge

import (
	"testing"
	"time"
)

// fd agent 응답 갈래: 제품 401 셋 · 코드 없는 401 · 403 · 409 둘 · 400 · 429/503 Retry-After 유무 · 옛 서버 셋.
func TestAgentVerdict(t *testing.T) {
	noHz := AgentHealthz{}
	oldHz := AgentHealthz{Product: true}
	newHz := AgentHealthz{Product: true, HasStreamV: true, StreamV: 2}
	fd := BodyFdError
	cases := []struct {
		name       string
		status     int
		code, kind string
		retryAfter bool
		hz         AgentHealthz
		want       string
	}{
		{"200", 200, "", BodyOther, false, noHz, AgentOK},
		{"401 철회", 401, "credential_revoked", fd, false, noHz, AgentStop},
		{"401 모르는 자격증명", 401, "credential_unknown", fd, false, noHz, AgentStop},
		{"401 계정 꺼짐", 401, "account_disabled", fd, false, noHz, AgentDisabled},
		{"401 코드 없음", 401, "", BodyOther, false, noHz, AgentWarnBackoff},
		{"401 모르는 코드", 401, "unauthorized", fd, false, noHz, AgentWarnBackoff},
		{"401 코드 글이 프록시 본문", 401, "credential_revoked", BodyOther, false, noHz, AgentWarnBackoff},
		{"403 알림 표면", 403, "notification_forbidden", fd, false, noHz, AgentForbidden},
		{"403 모르는 코드", 403, "", BodyOther, false, noHz, AgentWarnBackoff},
		{"409 충돌", 409, "agent_conflict", fd, false, noHz, AgentConflict},
		{"409 밀려남", 409, "agent_superseded", fd, false, noHz, AgentRecharge},
		{"409 모르는 코드", 409, "seq_conflict", fd, false, noHz, AgentBackoff},
		{"400 커서", 400, "bad_last_event_id", fd, false, noHz, AgentDropCursor},
		{"400 그 밖", 400, "bad_ring", fd, false, noHz, AgentBackoff},
		{"429 Retry-After", 429, "", BodyOther, true, noHz, AgentRetryAfter},
		{"429 없음", 429, "", BodyOther, false, noHz, AgentBackoff},
		{"503 Retry-After", 503, "server_draining", fd, true, noHz, AgentRetryAfter},
		{"503 없음", 503, "", BodyOther, false, noHz, AgentBackoff},
		{"502", 502, "", BodyOther, false, noHz, AgentBackoff},
		{"상태 없음", 0, "", BodyOther, false, noHz, AgentBackoff},
		// 옛 서버 셋: 제품 평문 404 · JSON no_route 는 정상 healthz 에 device_stream_v 가 없을 때만 「스트림 없음」.
		{"옛 서버 평문 404", 404, "", BodyPlainNotFound, false, oldHz, AgentNoStream},
		{"옛 서버 no_route", 404, "no_route", fd, false, oldHz, AgentNoStream},
		{"제품 404 판별 불가", 404, "", BodyPlainNotFound, false, noHz, AgentBackoff},
		{"프록시 404 · 스트림 아는 서버", 404, "", BodyOther, false, newHz, AgentPathWarn},
		{"프록시 404 · 옛 healthz", 404, "", BodyOther, false, oldHz, AgentBackoff},
		{"프록시 404 · 판별 불가", 404, "", BodyOther, false, noHz, AgentBackoff},
		{"제품 404 · 스트림 아는 서버", 404, "no_route", fd, false, newHz, AgentPathWarn},
		{"JSON 404 다른 코드", 404, "not_found", fd, false, oldHz, AgentBackoff},
	}
	for _, c := range cases {
		if got := AgentVerdict(c.status, c.code, c.kind, c.retryAfter, c.hz); got != c.want {
			t.Errorf("%s: AgentVerdict = %s, %s 여야 한다", c.name, got, c.want)
		}
	}

	// 본문 꼴: 고정 글과 바이트까지 같고 text/plain 일 때만 평문 404, 코드 있는 JSON 만 fd 오류 꼴.
	if k, _ := AgentBodyKind(404, "text/plain; charset=utf-8", []byte(WebNotFoundText)); k != BodyPlainNotFound {
		t.Errorf("평문 fallback 글 = %s", k)
	}
	if k, _ := AgentBodyKind(404, "text/html", []byte(WebNotFoundText)); k != BodyOther {
		t.Errorf("HTML 꼴의 같은 글 = %s, 그 밖이어야 한다", k)
	}
	if k, _ := AgentBodyKind(404, "text/plain", []byte("404 page not found\n")); k != BodyOther {
		t.Errorf("Go 기본 404 = %s, 그 밖이어야 한다", k)
	}
	if k, c := AgentBodyKind(404, "application/json", []byte(`{"error":{"code":"no_route"}}`)); k != BodyFdError || c != NoRouteCode {
		t.Errorf("JSON no_route = %s %s", k, c)
	}
	if k, _ := AgentBodyKind(404, "application/json", []byte(`{"error":{}}`)); k != BodyOther {
		t.Errorf("코드 없는 JSON = %s, 그 밖이어야 한다", k)
	}
}

// 백오프: 지연 = retry + U(0, b), b = min(60초 − retry, 1초 · 2^n), 60초 넘게 산 연결은 n = 0, Retry-After 는 지터로 안 줄이고 60초를 넘어도 이긴다.
func TestBackoff(t *testing.T) {
	s := time.Second
	cases := []struct {
		name string
		in   BackoffIn
		u    float64
		want time.Duration
	}{
		{"첫 ready 전 기본 2초 · 지터 0", BackoffIn{}, 0, 2 * s},
		{"n 0 지터 끝", BackoffIn{Retry: 2 * s}, 0.5, 2*s + 500*time.Millisecond},
		{"n 3", BackoffIn{Retry: 2 * s, Fails: 3}, 0.5, 2*s + 4*s},
		{"n 10 은 60초 − retry 로 묶인다", BackoffIn{Retry: 2 * s, Fails: 10}, 0.5, 2*s + 29*s},
		{"n 100 넘침 없음", BackoffIn{Retry: 2 * s, Fails: 100}, 0.5, 2*s + 29*s},
		{"오래 산 연결은 n = 0", BackoffIn{Retry: 2 * s, Fails: 5, Lived: 61 * s}, 0.5, 2*s + 500*time.Millisecond},
		{"딱 60초는 오래 산 것이 아니다", BackoffIn{Retry: 2 * s, Fails: 2, Lived: 60 * s}, 0.5, 2*s + 2*s},
		{"서버 retry 가 최솟값", BackoffIn{Retry: 5 * s, Fails: 0}, 0, 5 * s},
		{"Retry-After 는 줄지 않는다", BackoffIn{Retry: 2 * s, RetryAfter: 10 * s}, 0, 10 * s},
		{"Retry-After + 지터", BackoffIn{Retry: 2 * s, Fails: 1, RetryAfter: 10 * s}, 0.5, 10*s + s},
		{"Retry-After 는 60초를 넘어도 이긴다", BackoffIn{Retry: 2 * s, RetryAfter: 120 * s}, 0, 120 * s},
		{"retry 가 60초 이상이면 지터 0", BackoffIn{Retry: 70 * s, Fails: 3}, 0.9, 70 * s},
		{"잘못된 난수는 0", BackoffIn{Retry: 2 * s, Fails: 3}, 1.5, 2 * s},
	}
	for _, c := range cases {
		if got := Backoff(c.in, c.u); got != c.want {
			t.Errorf("%s: Backoff = %s, %s 여야 한다", c.name, got, c.want)
		}
	}
	// 무바이트 기한: max(45초, 2 · ping_s + 5초).
	for _, c := range []struct {
		ping int64
		want time.Duration
	}{{0, 45 * s}, {-1, 45 * s}, {20, 45 * s}, {21, 47 * s}, {30, 65 * s}} {
		if got := NoByteTimeout(c.ping); got != c.want {
			t.Errorf("NoByteTimeout(%d) = %s, %s 여야 한다", c.ping, got, c.want)
		}
	}
}

// 결과 불명은 앞단의 5xx 뿐이다: fd 오류 꼴은 5xx 라도 앱의 확정 판정, 2xx · 4xx(앞단의 것 포함)도 확정이다.
func TestAgentOutcomeUnknown(t *testing.T) {
	cases := []struct {
		status int
		kind   string
		want   bool
	}{
		{502, BodyOther, true},
		{504, BodyOther, true},
		{500, BodyOther, true},
		{503, BodyOther, true},
		{503, BodyFdError, false},
		{500, BodyFdError, false},
		{499, BodyOther, false},
		{429, BodyOther, false},
		{403, BodyFdError, false},
		{400, BodyFdError, false},
		{409, BodyFdError, false},
		{404, BodyPlainNotFound, false},
		{200, BodyOther, false},
	}
	for _, c := range cases {
		if got := AgentOutcomeUnknown(c.status, c.kind); got != c.want {
			t.Errorf("AgentOutcomeUnknown(%d, %s) = %v, %v 여야 한다", c.status, c.kind, got, c.want)
		}
	}
}

// 시계 뜀: 벽시계가 단조보다 5초 넘게 앞서야 뜀이다(5초 그대로는 아니다). 뒤로 간 벽시계는 뜀이 아니다.
func TestClockJumped(t *testing.T) {
	w, m := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC), time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	for _, c := range []struct {
		d    time.Duration
		want bool
	}{{AgentClockJump, false}, {AgentClockJump + time.Millisecond, true}, {-time.Hour, false}, {0, false}} {
		if got := ClockJumped(w, m, w.Add(time.Second+c.d), m.Add(time.Second)); got != c.want {
			t.Fatalf("벽 − 단조 %s: %v, %v 여야 한다", c.d, got, c.want)
		}
	}
}
