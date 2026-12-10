package main

import (
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"strings"
	"testing"

	"github.com/kweiza/flightdeck/internal/api"
	"github.com/kweiza/flightdeck/internal/service"
	"github.com/kweiza/flightdeck/internal/store/storetest/freshstore"
	"github.com/kweiza/flightdeck/internal/web"
)

// prefixStripper 는 경로 접두를 벗겨 뒤 서버로 넘긴다. nginx 의 그 배포를 본뜬다.
//
// ★ **Location 을 고쳐 쓰지 않는다.** nginx 가 경로만 있는 Location 을 안 고치는 것이
// 이 결함의 전제다 — 시험의 프록시가 그 일을 대신하면 재려는 것이 사라진다.
func prefixStripper(t *testing.T, prefix, upstreamURL string) http.Handler {
	t.Helper()
	target, err := url.Parse(upstreamURL)
	if err != nil {
		t.Fatalf("업스트림 URL 파싱 실패(%q): %v", upstreamURL, err)
	}
	rp := httputil.NewSingleHostReverseProxy(target)
	inner := rp.Director
	rp.Director = func(req *http.Request) {
		inner(req)
		req.URL.Path = strings.TrimPrefix(req.URL.Path, prefix)
		if req.URL.Path == "" {
			req.URL.Path = "/"
		}
	}
	return rp
}

// formAction 은 로그인 폼의 action 값을 꺼낸다. 템플릿의 그 한 줄(login.gohtml)이다.
func formAction(t *testing.T, html string) string {
	t.Helper()
	const marker = `<form method="post" action="`
	i := strings.Index(html, marker)
	if i < 0 {
		t.Fatalf("로그인 폼이 없다 — 본문 앞머리:\n%s", clipForTest(html))
	}
	rest := html[i+len(marker):]
	j := strings.Index(rest, `"`)
	if j < 0 {
		t.Fatalf("action 이 안 닫혔다 — 본문 앞머리:\n%s", clipForTest(html))
	}
	return rest[:j]
}

func clipForTest(s string) string {
	if len(s) > 400 {
		return s[:400] + "…"
	}
	return s
}

// TestLoginRoundTripBehindPathPrefix 는 접두를 벗기는 프록시 뒤에서 로그인 왕복이
// **접두 안에** 착지하는지 본다.
//
// ★ 이 층이 재는 것은 값이 아니라 **왕복**이다. 폼 action 과 리다이렉트 Location 이
// 각각 맞아도 둘을 이어 붙였을 때 깨질 수 있다 — 앞선 판이 정확히 그렇게 깨졌다
// (폼은 떴는데 제출이 없는 자리로 가서 토큰을 정확히 쳐도 같은 폼이 무한히 떴다).
//
// ★ 배선을 재현하지 않고 serveAPIOptions 를 그대로 부른다. api.Options 를 손으로
// 만들면 LoginScreen 이 nil 이라 폼 대신 JSON 401 이 오고, 이 시험은 그 차이를
// "폼이 없다"로만 보게 된다.
func TestLoginRoundTripBehindPathPrefix(t *testing.T) {
	const prefix = "/dcp-dev-board"
	const token = "s3cret"

	quiet := slog.New(slog.NewTextHandler(io.Discard, &slog.HandlerOptions{Level: slog.LevelError}))
	st := freshstore.Open(t)
	svc := service.New(st, quiet)

	opt := serveAPIOptions(token, 0, quiet, authConfig{}, nil, nil, nil, testBoardMount)
	// ★ httptest 서버는 언제나 127.0.0.1 이고 프록시도 같은 머신이다. 루프백 면제가 없어졌으므로 그대로 첫 방문이 401 이다 -
	// 앞선 판은 여기서 면제를 손으로 꺼야 했다(안 끄면 로그인을 한 번도 안 거치고 초록이 됐다).
	upstream := httptest.NewServer(buildHandler(svc, web.New(svc, web.WithLogger(quiet)), opt))
	t.Cleanup(upstream.Close)

	proxy := httptest.NewServer(prefixStripper(t, prefix, upstream.URL))
	t.Cleanup(proxy.Close)

	jar, err := cookiejar.New(nil)
	if err != nil {
		t.Fatalf("쿠키 자를 못 만들었다: %v", err)
	}
	client := &http.Client{Jar: jar}

	// ① 접두 뒤 첫 방문 — 자격증명이 없으니 로그인 폼이 아니라 탑재 이름 없는 안내(401)다. 이름은 이 응답의 어디에도 없다.
	//
	// ★ Accept 를 손으로 싣는다. 브라우저는 언제나 보내고, 이 서버는 그 헤더로
	// HTML 화면과 JSON 401 을 가른다(JudgeLoginScreen). Go 의 http.Client 는
	// Accept 를 자동으로 안 붙이므로 브라우저를 흉내내려면 이 줄이 필요하다.
	get := func(u string, auth string) (*http.Response, string) {
		t.Helper()
		req, err := http.NewRequest(http.MethodGet, u, nil)
		if err != nil {
			t.Fatalf("요청을 못 만들었다: %v", err)
		}
		req.Header.Set("Accept", "text/html")
		if auth != "" {
			req.Header.Set("Authorization", "Bearer "+auth)
		}
		resp, err := client.Do(req)
		if err != nil {
			t.Fatalf("%s 실패: %v", u, err)
		}
		body, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		return resp, string(body)
	}
	resp, body := get(proxy.URL+prefix+"/", "")
	if resp.StatusCode != http.StatusUnauthorized || resp.Request.URL.Path != prefix+"/" {
		t.Fatalf("첫 방문이 %d %s 다 — 그 자리의 401 안내여야 한다(토큰을 켠 서버다)", resp.StatusCode, resp.Request.URL.Path)
	}
	if strings.Contains(body, testBoardMount.Key) || strings.Contains(body, `name="token"`) {
		t.Fatalf("자격증명 없는 첫 방문이 탑재 꼬리나 로그인 폼을 실었다:\n%s", clipForTest(body))
	}

	// ①′ 탑재 이름은 인증된 길(whoami 의 board)로 얻는다. 이름의 포트 자리는 브라우저가 연 **바깥**(프록시) 포트다 - 프록시가 Host 를
	// 그대로 넘기므로 업스트림의 포트가 아니다.
	who, raw := get(proxy.URL+prefix+"/api/v1/whoami", token)
	var me struct {
		Board string `json:"board"`
	}
	if err := json.Unmarshal([]byte(raw), &me); err != nil || who.StatusCode != http.StatusOK {
		t.Fatalf("whoami %d %s (%v)", who.StatusCode, clipForTest(raw), err)
	}
	pu, _ := url.Parse(proxy.URL)
	if want := "fd-" + pu.Port() + "-" + testBoardMount.Key; me.Board != want {
		t.Fatalf("whoami 의 board 가 %q 다 — 바깥 포트와 원장 꼬리로 지은 %q 여야 한다", me.Board, want)
	}
	mount := "/" + me.Board + "/"
	if got := BoardURL(proxy.URL+prefix, me.Board); got != proxy.URL+prefix+mount {
		t.Fatalf("BoardURL = %q", got)
	}
	resp, body = get(proxy.URL+prefix+mount, "")
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("탑재 보드 첫 방문이 %d 다 — 로그인 폼(401)이어야 한다", resp.StatusCode)
	}
	action := formAction(t, body)
	base := resp.Request.URL

	// ② 폼 action 을 문서 URL 기준으로 푼다. 브라우저가 하는 계산이다.
	ref, err := url.Parse(action)
	if err != nil {
		t.Fatalf("action %q 파싱 실패: %v", action, err)
	}
	submitURL := base.ResolveReference(ref)
	if !strings.HasPrefix(submitURL.Path, prefix+"/") {
		t.Fatalf("폼 action %q 가 %q 를 가리킨다 — 접두 %q 밖이다", action, submitURL.Path, prefix)
	}

	// ③ 거기에 토큰을 제출한다. 브라우저는 same-origin POST 에 Origin 을 싣는다.
	form := url.Values{"token": {token}, "next": {"/"}}
	req, err := http.NewRequest(http.MethodPost, submitURL.String(), strings.NewReader(form.Encode()))
	if err != nil {
		t.Fatalf("제출 요청을 못 만들었다: %v", err)
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Accept", "text/html")
	req.Header.Set("Origin", proxy.URL)
	req.Header.Set("Sec-Fetch-Site", "same-origin")

	resp2, err := client.Do(req)
	if err != nil {
		t.Fatalf("제출 실패: %v", err)
	}
	body2, _ := io.ReadAll(resp2.Body)
	resp2.Body.Close()

	// ④ 클라이언트가 303 을 따라간 **최종 자리**가 접두 안이어야 한다.
	if resp2.StatusCode != http.StatusOK {
		t.Fatalf("최종 상태가 %d 다 — 200 이어야 한다\n%s", resp2.StatusCode, clipForTest(string(body2)))
	}
	final := resp2.Request.URL
	if final.Path != prefix+mount {
		t.Fatalf("최종 착지가 %q 다 — %q 여야 한다. 접두 밖이면 로그인은 됐는데 화면을 못 본다",
			final.Path, prefix+mount)
	}
	if !strings.Contains(string(body2), "<form") {
		t.Fatalf("착지한 화면에 폼이 하나도 없다 — 대시보드가 아니다\n%s", clipForTest(string(body2)))
	}
	if strings.Contains(string(body2), `name="token"`) {
		t.Fatalf("착지한 화면이 로그인 폼이다 — 쿠키가 안 실렸거나 되돌아왔다\n%s", clipForTest(string(body2)))
	}

	// ⑤ 쿠키가 프록시 오리진의 접두 안 탑재 경로에만 남았는가 - 그 밖(뿌리 · 접두 뿌리)은 같은 호스트 다른 포트 서버가 받는 경로다.
	has := func(p string) bool {
		u, _ := url.Parse(proxy.URL + p)
		for _, c := range jar.Cookies(u) {
			if c.Name == api.LoginCookieName {
				return true
			}
		}
		return false
	}
	if !has(prefix + mount) {
		t.Fatal("로그인 쿠키가 탑재 경로의 자에 없다 — 다음 요청이 다시 401 이 된다")
	}
	for _, p := range []string{"/", prefix + "/", mount} {
		if has(p) {
			t.Fatalf("로그인 쿠키가 탑재 밖 %q 에도 실린다 — 같은 호스트 다른 포트 서버가 받는다", p)
		}
	}
}
