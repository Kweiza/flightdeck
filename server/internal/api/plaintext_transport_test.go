package api

import (
	"bufio"
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"regexp"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/kweiza/flightdeck/internal/auth"
)

// plainPolicy 는 시험의 plaintext-private 정책이다. httptest 의 기본 Host(example.com)를 적어 둔 이름으로 둬서 이 패키지의 요청 도우미가
// 그대로 지나게 한다 - Host 를 재는 시험은 r.Host 를 직접 덮는다.
var plainPolicy = auth.TLSPolicy{Mode: auth.TLSPlainPrivate, Hosts: []string{"example.com"}}

// countGate 는 불린 횟수만 세고 거절하는 게이트다 - 전송 관문이 막아야 할 요청이 게이트에 닿았는지를 센다.
type countGate struct{ n atomic.Int64 }

func (g *countGate) Authenticate(context.Context, auth.Request) auth.Decision {
	g.n.Add(1)
	return auth.Decision{Reason: "시험 게이트"}
}

// routeParam 은 라우트 패턴의 자리표시({id} · {token} · {name...})다. {$} 는 빈 글로 접는다.
var routeParam = regexp.MustCompile(`\{[^}]*\}`)

func concretePath(pattern string) string {
	return routeParam.ReplaceAllStringFunc(pattern, func(m string) string {
		if m == "{$}" {
			return ""
		}
		return "x"
	})
}

// everyRoute 는 등록된 라우트 전부다: internal/api 와 화면 표면(internal/web - Fallback 뒤)의 소스에서 찾은 METHOD 경로, 그리고 둘에
// 안 맞는 요청이 떨어지는 Fallback 한 자리.
func everyRoute(t *testing.T) []string {
	t.Helper()
	seen := map[string]bool{"GET /zz-unmatched": true}
	for _, dir := range []string{apiSourceDir(t), webSourceDir(t)} {
		for _, site := range routeSitesIn(t, dir) {
			seen[site.method+" "+concretePath(site.path)] = true
		}
	}
	out := make([]string, 0, len(seen))
	for k := range seen {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

// TestPlaintextTransportGuardsEveryRoute 는 전송 관문이 모든 라우트(보드 · /ui · REST · SSE · /healthz · 로그인 · 기기 승인 · 계정 화면 ·
// Fallback)의 앞이라는 것이다: 범위 밖 피어 · 못 읽은 피어 · 전달 머리 · 받지 않는 Host 로 치면 403 transport_refused 이고 게이트 ·
// Fallback · 액세스 로그 · 401 · 429 계수에 하나도 안 닿는다. 같은 라우트를 사설 피어 + 사설 Host 로 치면 관문을 지난다(시험이 둘을
// 가를 수 있다는 증거). 라우트는 소스에서 찾는다 - 손 목록이 아니다.
func TestPlaintextTransportGuardsEveryRoute(t *testing.T) {
	routes := everyRoute(t)
	for _, must := range []string{"GET /", "GET /healthz", "GET /events", "GET /api/v1/events", "POST /login", "GET /login",
		"GET /device", "POST /actions/device/approve", "POST /api/v1/device/code", "POST /api/v1/device/token", "GET /ui/board.json",
		"POST /ui/act", "GET /invite/x", "POST /admin/bootstrap", "GET /metrics", "POST /api/v1/items/x/claim", "GET /zz-unmatched"} {
		found := false
		for _, r := range routes {
			found = found || r == must
		}
		if !found {
			t.Fatalf("라우트 %s 를 못 찾았다(훑기가 줄었다): %v", must, routes)
		}
	}
	t.Logf("라우트 %d 개", len(routes))
	// 비정규 · 깊은 비밀 경로(withSecretPathShape 가 404 로 끊는 꼴)도 관문 앞을 못 지난다 - 그 404 가 관문 바깥이면 범위 밖 피어가
	// 403 대신 404 를 받고 거절 계수에서 빠진다(1/4 m1).
	routes = append(routes, "GET /invite/x/y", "GET //invite/x", "GET /x/../reset/x", "GET /reset/x/")

	type variant struct {
		name string
		code string
		set  func(*http.Request)
	}
	private := func(r *http.Request) { r.RemoteAddr, r.Host = "192.168.1.20:5555", "192.168.1.10:7420" }
	variants := []variant{
		{"공인 피어", auth.TransportPeerOutside, func(r *http.Request) { private(r); r.RemoteAddr = "203.0.113.9:1234" }},
		{"공인 IPv6 피어", auth.TransportPeerOutside, func(r *http.Request) { private(r); r.RemoteAddr = "[2001:db8::1]:1" }},
		{"사상된 공인 피어", auth.TransportPeerOutside, func(r *http.Request) { private(r); r.RemoteAddr = "[::ffff:8.8.8.8]:1" }},
		{"못 읽은 피어", auth.TransportPeerUnreadable, func(r *http.Request) { private(r); r.RemoteAddr = "garbage" }},
	}
	for _, h := range []string{"X-Forwarded-For", "X-Forwarded-Proto", "X-Forwarded-Host", "Forwarded", "X-Real-IP", "Tailscale-User-Login",
		"Via", "X-Client-IP", "True-Client-IP", "CF-Connecting-IP", "Fastly-Client-IP", "X-Cluster-Client-IP", "X-Original-Forwarded-For",
		"X-Original-Host", "X-Host"} {
		h := h
		variants = append(variants, variant{"전달 머리 " + h, auth.TransportRelayHeader, func(r *http.Request) {
			private(r)
			r.Header.Set(h, "https")
		}})
	}
	variants = append(variants, variant{"소문자 전달 머리(손 지도)", auth.TransportRelayHeader, func(r *http.Request) {
		private(r)
		r.Header["x-forwarded-for"] = []string{"10.0.0.1"}
	}})
	for _, host := range []string{"evil.example", "rebind.attacker.example:7420", "203.0.113.9:7420", "", "0x7f.1:7420"} {
		host := host
		variants = append(variants, variant{"Host " + host, auth.TransportHost, func(r *http.Request) { private(r); r.Host = host }})
	}

	gate := &countGate{}
	var fallback atomic.Int64
	srv := newServer(nil, Options{AuthMode: auth.ModeAccounts, TLS: plainPolicy, Authenticator: gate,
		Fallback: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { fallback.Add(1); w.WriteHeader(299) })})
	h := srv.handler()
	sent := 0
	for _, route := range routes {
		method, path, _ := strings.Cut(route, " ")
		for _, v := range variants {
			r := httptest.NewRequest(method, path, strings.NewReader("{}"))
			r.Header.Set("Content-Type", contentTypeJSON)
			r.Header.Set("Authorization", "Bearer fdd_not-looked-at")
			v.set(r)
			w := httptest.NewRecorder()
			h.ServeHTTP(w, r)
			sent++
			if w.Code != http.StatusForbidden || !strings.Contains(w.Body.String(), `"code":"transport_refused"`) {
				t.Fatalf("%s · %s: %d %s - 전송 관문이 막아야 한다", route, v.name, w.Code, w.Body.String())
			}
		}
	}
	if gate.n.Load() != 0 || fallback.Load() != 0 {
		t.Fatalf("막힌 요청이 게이트에 %d 번 · Fallback 에 %d 번 닿았다", gate.n.Load(), fallback.Load())
	}
	snap := srv.met.snapshot(0, 0)
	if snap.Unauthorized != 0 || snap.RateLimited != 0 || len(snap.Requests) != 0 {
		t.Fatalf("막힌 요청이 게이트 뒤 계수에 닿았다: 401 %d · 429 %d · 요청 %v", snap.Unauthorized, snap.RateLimited, snap.Requests)
	}
	var refused uint64
	byCode := map[string]uint64{}
	for code, n := range snap.TransportRefused {
		refused += n
		byCode[code] = n
	}
	if refused != uint64(sent) {
		t.Fatalf("전송 거절 계수 %d, 보낸 요청 %d", refused, sent)
	}
	for _, v := range variants {
		if byCode[v.code] == 0 {
			t.Errorf("이유 %s 가 계수에 없다: %v", v.code, byCode)
		}
	}

	// 대조: 같은 라우트를 사설 피어 + 사설 Host 로 치면 관문을 지난다(게이트 · 처리기 · Fallback 중 어딘가에 닿는다).
	before := snap.TransportRefused
	for _, route := range routes {
		method, path, _ := strings.Cut(route, " ")
		r := httptest.NewRequest(method, path, strings.NewReader("{}"))
		private(r)
		w := httptest.NewRecorder()
		func() {
			defer func() { _ = recover() }() // 원장 없는 조립이라 처리기는 패닉할 수 있다(recover 층이 500 으로 접는다)
			h.ServeHTTP(w, r)
		}()
		if strings.Contains(w.Body.String(), `"code":"transport_refused"`) {
			t.Fatalf("%s: 사설 피어 + 사설 Host 가 전송 관문에서 막혔다: %s", route, w.Body.String())
		}
	}
	// 게이트 앞 경로(헬스체크 · 로그인 · 기기 코드 · 초대 · 재설정)를 뺀 라우트는 모두 게이트에 닿는다(Fallback 도 게이트 뒤다).
	after := srv.met.snapshot(0, 0).TransportRefused
	var a, b uint64
	for _, n := range after {
		a += n
	}
	for _, n := range before {
		b += n
	}
	if a != b || gate.n.Load() < int64(len(routes))/2 {
		t.Fatalf("대조 요청이 관문을 못 지났다: 게이트 %d / 라우트 %d · 거절 계수 %d → %d", gate.n.Load(), len(routes), b, a)
	}
}

// TestPlaintextPrivateLoginRoundTrip 은 새 값 + accounts 의 실제 흐름이다: 부트스트랩 → 로그인 코드 교환 → 쿠키(Secure 없음 · HttpOnly ·
// SameSite=Strict) → 다음 요청 200. 평문 출처의 브라우저는 Sec-Fetch-Site 를 안 싣는다 - 출처 대조가 Origin 의 스킴(http)으로 서고,
// 같은 호스트의 https 출처는 다른 출처로 거절한다. 사설 피어가 X-Forwarded-Proto: https 를 실어 「TLS 뒤」를 지어 내면 쿠키를 굽기
// 전에 전송 관문이 막는다.
func TestPlaintextPrivateLoginRoundTrip(t *testing.T) {
	e := newEnv(t, func(o *Options) { o.Token, o.AuthMode, o.TLS = sharedToken, auth.ModeAccounts, plainPolicy })
	g := e.bootstrapOn("admin")

	login := func(extra func(*http.Request)) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodPost, testMount+"/login", strings.NewReader(url.Values{"token": {g.LoginCode}, "next": {"/"}}.Encode()))
		req.RemoteAddr = "192.168.1.20:4000"
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		req.Header.Set("Accept", "text/html")
		req.Header.Set("Origin", "http://example.com")
		if extra != nil {
			extra(req)
		}
		rec := httptest.NewRecorder()
		e.h.ServeHTTP(rec, req)
		return rec
	}
	if rec := login(func(r *http.Request) { r.Header.Set("X-Forwarded-Proto", "https") }); rec.Code != http.StatusForbidden ||
		len(rec.Result().Cookies()) != 0 {
		t.Fatalf("X-Forwarded-Proto 를 지어 낸 로그인이 %d 이고 쿠키 %v 를 받았다", rec.Code, rec.Result().Cookies())
	}
	if rec := login(func(r *http.Request) { r.Header.Set("Origin", "https://example.com") }); rec.Code != http.StatusForbidden {
		t.Fatalf("같은 호스트의 https 출처 로그인이 %d 다 - 평문 서버의 출처는 http 다: %s", rec.Code, rec.Body.String())
	}
	rec := login(nil)
	if rec.Code != http.StatusSeeOther {
		t.Fatalf("Sec-Fetch-Site 없는 http 출처 로그인이 %d 다: %s", rec.Code, rec.Body.String())
	}
	var cookie string
	for _, c := range rec.Result().Cookies() {
		if c.Name == SessionCookieName && c.Value != "" {
			if c.Secure || !c.HttpOnly || c.SameSite != http.SameSiteStrictMode || c.Path != "" {
				t.Fatalf("평문 사설망 세션 쿠키 속성 %+v - Secure 없이 HttpOnly · SameSite=Strict · Path 없음(탑재 경로로 묶인다)이어야 한다", c)
			}
			cookie = c.Value
		}
	}
	if cookie == "" {
		t.Fatalf("세션 쿠키를 안 구웠다: %v", rec.Result().Cookies())
	}
	if w := e.do(http.MethodGet, "/ui/projects.json", nil, withRemote("192.168.1.20:4001"), withCookie(SessionCookieName, cookie)); w.Code != http.StatusOK {
		t.Fatalf("로그인 뒤 다음 요청이 %d 다: %s", w.Code, w.Body.String())
	}
	// 같은 쿠키라도 받지 않는 Host 로 오면 쿠키를 보기 전에 막는다(DNS 리바인딩).
	if w := e.do(http.MethodGet, "/ui/projects.json", nil, withRemote("192.168.1.20:4001"), withCookie(SessionCookieName, cookie),
		func(r *http.Request) { r.Host = "rebind.attacker.example" }); w.Code != http.StatusForbidden {
		t.Fatalf("받지 않는 Host 의 쿠키 요청이 %d 다", w.Code)
	}
}

// TestPlaintextHealthzHasNoExemption 은 /healthz 도 세 판정을 탄다는 것과, 컨테이너 헬스체크 꼴(루프백 피어 · 루프백 리터럴 Host)이 그대로
// 지난다는 것이다. /healthz 는 전송 값과 평문 안내를 낸다.
func TestPlaintextHealthzHasNoExemption(t *testing.T) {
	e := newEnv(t, func(o *Options) {
		o.Token, o.AuthMode, o.TLS = sharedToken, auth.ModeAccounts, auth.TLSPolicy{Mode: auth.TLSPlainPrivate}
	})
	probe := func(r *http.Request) { r.Host = "127.0.0.1:7420" }
	w := e.do(http.MethodGet, HealthPath, nil, probe)
	if w.Code != http.StatusOK {
		t.Fatalf("컨테이너 헬스체크 꼴이 %d 다: %s", w.Code, w.Body.String())
	}
	var body HealthzBody
	if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}
	if body.TLS != "plaintext-private" || !strings.Contains(body.Auth.Notice, "FD_TLS=plaintext-private") {
		t.Fatalf("/healthz 가 전송 값 · 평문 안내를 안 낸다: tls=%q notice=%q", body.TLS, body.Auth.Notice)
	}
	for name, opt := range map[string]reqOpt{
		"적지 않은 이름 Host": func(*http.Request) {}, // httptest 기본 example.com
		"공인 피어":         func(r *http.Request) { probe(r); r.RemoteAddr = "203.0.113.9:1" },
		"전달 머리":         func(r *http.Request) { probe(r); r.Header.Set("X-Forwarded-For", "203.0.113.9") },
	} {
		if w := e.do(http.MethodGet, HealthPath, nil, opt); w.Code != http.StatusForbidden {
			t.Errorf("%s 의 /healthz 가 %d 다 - 예외 없이 막아야 한다", name, w.Code)
		}
	}
}

// TestTransportAlarmLogsOncePerReasonPerInterval 은 거절 인계철선이다: 이유마다 처음 한 번 줄을 내고, 같은 이유는 한 시간 안에 다시 안
// 내며, 한 시간 뒤의 줄은 그 사이 거절 수를 싣는다. 줄에는 피어 주소 · Host 값이 없다.
func TestTransportAlarmLogsOncePerReasonPerInterval(t *testing.T) {
	var mu sync.Mutex
	now := time.Date(2026, 12, 4, 9, 0, 0, 0, time.UTC)
	clock := func() time.Time { mu.Lock(); defer mu.Unlock(); return now }
	var buf syncBuffer
	srv := newServer(nil, Options{AuthMode: auth.ModeAccounts, TLS: plainPolicy, Clock: clock,
		Log: slog.New(slog.NewJSONHandler(&buf, nil))})
	h := srv.handler()
	hit := func(remote, host string) {
		r := httptest.NewRequest(http.MethodGet, "/api/v1/projects", nil)
		r.RemoteAddr, r.Host = remote, host
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		if w.Code != http.StatusForbidden {
			t.Fatalf("거절이어야 한다: %d", w.Code)
		}
	}
	lines := func() []map[string]any {
		var out []map[string]any
		for _, rec := range buf.records(t) {
			if rec["msg"] == "전송 정책이 연결을 거절했다" {
				out = append(out, rec)
			}
		}
		return out
	}
	for i := 0; i < 3; i++ {
		hit("203.0.113.77:1", "192.168.1.10:7420")
	}
	hit("192.168.1.20:1", "secret-name.example")
	got := lines()
	if len(got) != 2 || got[0]["reason_code"] != auth.TransportPeerOutside || got[0]["refused_since_last"] != float64(1) ||
		got[1]["reason_code"] != auth.TransportHost {
		t.Fatalf("이유마다 첫 줄 하나여야 한다: %v", got)
	}
	mu.Lock()
	now = now.Add(59 * time.Minute)
	mu.Unlock()
	hit("203.0.113.77:1", "192.168.1.10:7420")
	if n := len(lines()); n != 2 {
		t.Fatalf("한 시간 안에 같은 이유 줄을 또 냈다: %d", n)
	}
	mu.Lock()
	now = now.Add(2 * time.Minute)
	mu.Unlock()
	hit("203.0.113.77:1", "192.168.1.10:7420")
	got = lines()
	if len(got) != 3 || got[2]["reason_code"] != auth.TransportPeerOutside || got[2]["refused_since_last"] != float64(4) {
		t.Fatalf("한 시간 뒤 줄이 그 사이 거절 수(앞 줄 뒤 3 + 이번 1)를 싣지 않는다: %v", got)
	}
	if s := buf.String(); strings.Contains(s, "203.0.113.77") || strings.Contains(s, "secret-name") {
		t.Fatalf("거절 로그에 피어 주소 · Host 값이 실렸다: %s", s)
	}
}

// TestRenderMetricsTransportRefusedAlwaysListsEveryReason 은 전송 거절 계수가 다섯 이유를 늘 다 그린다는 것이다(0 과 「안 잰다」를 섞지 않는다).
func TestRenderMetricsTransportRefusedAlwaysListsEveryReason(t *testing.T) {
	out := RenderMetrics(MetricsSnapshot{TransportRefused: map[string]uint64{auth.TransportHost: 2}})
	if !strings.Contains(out, "# TYPE flightdeck_transport_refused_total counter") {
		t.Fatalf("계수 머리가 없다:\n%s", out)
	}
	for _, code := range auth.TransportCodes() {
		want := `flightdeck_transport_refused_total{reason="` + code + `"} 0`
		if code == auth.TransportHost {
			want = `flightdeck_transport_refused_total{reason="host"} 2`
		}
		if !strings.Contains(out, want) {
			t.Errorf("%q 가 없다", want)
		}
	}
	if len(auth.TransportCodes()) != 5 {
		t.Fatalf("이유 코드 %d 개 - 계수 · 문서와 같이 고쳐라", len(auth.TransportCodes()))
	}
}

// TestAuthNoticeSaysPlaintextPrivate 는 /healthz 안내가 새 값을 말하고 옛 값의 문장은 그대로라는 것이다.
func TestAuthNoticeSaysPlaintextPrivate(t *testing.T) {
	n := AuthNotice(true, auth.ModeAccounts, auth.TLSPlainPrivate)
	for _, w := range []string{"FD_TLS=plaintext-private", "평문", "같은 망"} {
		if !strings.Contains(n, w) {
			t.Errorf("새 값 안내가 %q 를 안 말한다: %s", w, n)
		}
	}
	if off := AuthNotice(true, auth.ModeAccounts, auth.TLSOff); !strings.Contains(off, "FD_TLS 꺼짐") || strings.Contains(off, "plaintext") {
		t.Errorf("off 안내가 바뀌었다: %s", off)
	}
	for _, m := range []auth.TLSMode{auth.TLSFiles, auth.TLSProxy} {
		if s := AuthNotice(true, auth.ModeAccounts, m); strings.Contains(s, "평문") {
			t.Errorf("%s 안내가 평문을 말한다: %s", m, s)
		}
	}
}

// TestOptionsStarPassesTheTransportGateOnARealListener 는 astra minor · 1/4 m2 다: net/http 는 `OPTIONS *` 를 처리기 없이 빈 200 으로
// 답한다(Server.DisableGeneralOptionsHandler 가 거짓일 때). plaintext-private 의 약속(모든 요청이 전송 관문을 지난다)을 지키려면
// 그 요청도 처리기 사슬로 가야 한다 - 실제 리스너(Listen · Serve)에서 받지 않는 Host 의 OPTIONS * 가 403 이고 거절 계수 1 이다. 다른
// 모드는 옛 동작(빈 200) 그대로다(대조).
func TestOptionsStarPassesTheTransportGateOnARealListener(t *testing.T) {
	for _, c := range []struct {
		name   string
		tls    auth.TLSPolicy
		status string
		count  uint64
	}{
		{"plaintext-private", plainPolicy, "403", 1},
		{"off(대조)", auth.TLSPolicy{}, "200", 0},
	} {
		s := newServer(nil, Options{AuthMode: auth.ModeAccounts, TLS: c.tls, Authenticator: &countGate{}})
		h := surface{Handler: s.handler(), srv: s}
		ctx, cancel := context.WithCancel(context.Background())
		ln, err := Listen(ctx, "127.0.0.1:0", slog.New(slog.DiscardHandler))
		if err != nil {
			cancel()
			t.Fatal(err)
		}
		done := make(chan error, 1)
		go func() { done <- Serve(ctx, ln, h, slog.New(slog.DiscardHandler)) }()
		conn, err := net.Dial("tcp", ln.Addr().String())
		if err != nil {
			cancel()
			t.Fatal(err)
		}
		_ = conn.SetDeadline(time.Now().Add(5 * time.Second))
		_, _ = io.WriteString(conn, "OPTIONS * HTTP/1.1\r\nHost: evil.example\r\nConnection: close\r\n\r\n")
		line, rerr := bufio.NewReader(conn).ReadString('\n')
		_ = conn.Close()
		cancel()
		if err := <-done; err != nil {
			t.Fatalf("%s: Serve 가 오류로 끝났다: %v", c.name, err)
		}
		if rerr != nil || !strings.HasPrefix(line, "HTTP/1.1 "+c.status) {
			t.Fatalf("%s: OPTIONS * 의 답이 %s 가 아니다: %q %v", c.name, c.status, line, rerr)
		}
		if got := s.met.snapshot(0, 0).TransportRefused[auth.TransportHost]; got != c.count {
			t.Fatalf("%s: 받지 않는 Host 의 거절 계수 %d, 기대 %d", c.name, got, c.count)
		}
	}
}

// TestTransportRefusedCountsAreCopies 는 2/4 의 지표 사본이다: 관리 화면(transportRefused)과 /metrics(snapshot)가 받은 지도를 고쳐도
// 계수는 그대로다 - 같은 맵을 내주면 읽는 쪽의 쓰기가 잠금 밖에서 계수를 바꾼다.
func TestTransportRefusedCountsAreCopies(t *testing.T) {
	m := newMetrics()
	m.incTransportRefused(auth.TransportHost)
	m.transportRefused()[auth.TransportHost] = 99
	m.snapshot(0, 0).TransportRefused[auth.TransportHost] = 77
	if got := m.transportRefused()[auth.TransportHost]; got != 1 {
		t.Fatalf("돌려준 지도를 고치자 계수가 %d 가 됐다", got)
	}
}
