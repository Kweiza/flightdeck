package api

import (
	"net/http"
	"strings"
	"testing"

	"github.com/kweiza/flightdeck/internal/auth"
)

// metricLine 은 /metrics 본문에서 이 이름 · 라벨의 줄 하나다(없으면 빈 글).
func metricLine(body, prefix string) string {
	for _, l := range strings.Split(body, "\n") {
		if strings.HasPrefix(l, prefix+" ") {
			return l
		}
	}
	return ""
}

// TestMetricsCountRequestsByPrincipal 은 게이트를 지난 요청이 주체 갈래별로 세진다는 것이다(결정 D3 의 보조 축 - 계정 단계로 좁히기
// 전에 공용 토큰 · 무인증 요청이 남았나를 서버 쪽에서 본다). 거절된 요청은 안 센다. 안 온 갈래도 0 으로 늘 쓴다. 라벨에 토큰 값이 없다.
func TestMetricsCountRequestsByPrincipal(t *testing.T) {
	e := newEnv(t, func(o *Options) { o.Token = sharedToken })
	for i := 0; i < 2; i++ {
		if w := e.do(http.MethodGet, "/api/v1/whoami", nil, loopback(), bearer(sharedToken)); w.Code != http.StatusOK {
			t.Fatalf("전제: 공용 토큰 whoami %d", w.Code)
		}
	}
	if w := e.do(http.MethodGet, "/api/v1/whoami", nil, loopback(), bearer("wrong-token")); w.Code != http.StatusUnauthorized {
		t.Fatalf("전제: 틀린 토큰 %d", w.Code)
	}
	w := e.do(http.MethodGet, "/metrics", nil, loopback(), bearer(sharedToken))
	if w.Code != http.StatusOK {
		t.Fatalf("/metrics %d", w.Code)
	}
	body := w.Body.String()
	// whoami 두 번 + 지금 이 /metrics 한 번이 공용 토큰이다. 틀린 토큰은 안 센다.
	if got := metricLine(body, `flightdeck_principal_requests_total{kind="shared"}`); !strings.HasSuffix(got, " 3") {
		t.Fatalf("공용 토큰 요청 수 줄 = %q (3)\n%s", got, body)
	}
	for _, k := range []auth.Kind{auth.KindDevice, auth.KindWeb, auth.KindAnonymous, auth.KindBootstrap} {
		if got := metricLine(body, `flightdeck_principal_requests_total{kind="`+string(k)+`"}`); !strings.HasSuffix(got, " 0") {
			t.Errorf("안 온 갈래 %s 의 줄 = %q (0 으로 늘 쓴다)", k, got)
		}
	}
	if strings.Contains(body, sharedToken) {
		t.Fatal("/metrics 에 토큰 값이 나왔다")
	}
}

// TestMetricsCountAnonymousRequests 는 토큰 없는 전환 서버의 무인증 통과가 anonymous 로 세진다는 것이다.
func TestMetricsCountAnonymousRequests(t *testing.T) {
	e := newEnv(t, nil)
	if w := e.do(http.MethodGet, "/api/v1/whoami", nil, loopback()); w.Code != http.StatusOK {
		t.Fatalf("전제: 무인증 whoami %d", w.Code)
	}
	body := e.do(http.MethodGet, "/metrics", nil, loopback()).Body.String()
	if got := metricLine(body, `flightdeck_principal_requests_total{kind="anonymous"}`); !strings.HasSuffix(got, " 2") {
		t.Fatalf("무인증 요청 수 줄 = %q (2)\n%s", got, body)
	}
}
