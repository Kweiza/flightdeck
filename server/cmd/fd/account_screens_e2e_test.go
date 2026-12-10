package main

import (
	"bytes"
	"context"
	"encoding/json"
	"html"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"net/netip"
	"net/url"
	"regexp"
	"strings"
	"sync"
	"testing"

	"github.com/kweiza/flightdeck/internal/auth"
	"github.com/kweiza/flightdeck/internal/service"
	"github.com/kweiza/flightdeck/internal/store/storetest/freshstore"
	"github.com/kweiza/flightdeck/internal/web"
)

// lockedBuffer 는 로그를 모으는 동시 안전 버퍼다.
type lockedBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (l *lockedBuffer) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.Write(p)
}

func (l *lockedBuffer) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.String()
}

// browserOrigin 은 브라우저가 문서 doc(그 응답의 Referrer-Policy 가 policy)의 폼을 target 으로 POST 할 때 싣는 Origin 머리다. Fetch 규격
// 「append a request Origin header」의 GET · HEAD 아닌 요청, cors 아닌 모드(폼 내비게이션) 갈래를 그대로 옮겼다 - 시험이 머리를 손으로
// 넣으면 서버가 낸 Referrer-Policy 가 폼을 막는지 못 잰다(no-referrer 면 null 이라 같은 출처 대조가 403 이던 결함이 그 모양이다).
// 정책 목록은 마지막으로 아는 값이 이긴다. 비면 기본값(strict-origin-when-cross-origin)이다.
func browserOrigin(doc, target *url.URL, policy string) string {
	effective := "strict-origin-when-cross-origin"
	for _, p := range strings.Split(policy, ",") {
		switch p = strings.ToLower(strings.TrimSpace(p)); p {
		case "no-referrer", "no-referrer-when-downgrade", "same-origin", "origin", "strict-origin",
			"origin-when-cross-origin", "strict-origin-when-cross-origin", "unsafe-url":
			effective = p
		}
	}
	sameOrigin := doc.Scheme == target.Scheme && strings.EqualFold(doc.Host, target.Host)
	switch effective {
	case "no-referrer":
		return "null"
	case "no-referrer-when-downgrade", "strict-origin", "strict-origin-when-cross-origin":
		if doc.Scheme == "https" && target.Scheme != "https" {
			return "null"
		}
	case "same-origin":
		if !sameOrigin {
			return "null"
		}
	}
	return doc.Scheme + "://" + doc.Host
}

// TestBrowserOriginFollowsTheFetchRule 는 시험의 브라우저 모형이 규격의 갈래대로인지 본다 - 모형이 틀리면 위의 왕복이 아무것도 못 잰다.
func TestBrowserOriginFollowsTheFetchRule(t *testing.T) {
	https, _ := url.Parse("https://fd.example.internal/fd-board/invite/x")
	http1, _ := url.Parse("http://fd.example.internal/login")
	other, _ := url.Parse("https://elsewhere.example/login")
	for _, c := range []struct {
		doc    *url.URL
		target *url.URL
		policy string
		want   string
	}{
		{https, https, "no-referrer", "null"},
		{https, https, "strict-origin", "https://fd.example.internal"},
		{https, https, "", "https://fd.example.internal"},
		{https, http1, "strict-origin", "null"},
		{https, other, "same-origin", "null"},
		{https, https, "same-origin", "https://fd.example.internal"},
		{https, https, "no-referrer, strict-origin", "https://fd.example.internal"},
		{https, https, "strict-origin, bogus", "https://fd.example.internal"},
		{http1, http1, "strict-origin", "http://fd.example.internal"},
	} {
		if got := browserOrigin(c.doc, c.target, c.policy); got != c.want {
			t.Errorf("%s → %s (%q) Origin %q - %q 여야 한다", c.doc, c.target, c.policy, got, c.want)
		}
	}
	for raw, want := range map[string]bool{
		"https://fd.example.internal/": true, "http://127.0.0.1:7420/": true, "http://127.9.9.9/": true, "http://[::1]:7420/": true,
		"http://localhost:7420/": true, "http://app.localhost/": true,
		"http://fd.example.internal/": false, "http://10.9.8.7:7420/": false, "http://192.168.1.5/": false, "http://[fd00::1]/": false,
	} {
		u, _ := url.Parse(raw)
		if got := trustworthyURL(u); got != want {
			t.Errorf("trustworthyURL(%s) = %v - %v 여야 한다", raw, got, want)
		}
	}
}

// trustworthyURL 은 브라우저가 이 URL 을 「잠재적으로 믿을 만한」 출처로 보는가다(Secure Contexts 규격: https, 루프백 IP, localhost ·
// .localhost). 브라우저는 그런 출처에만 Sec-Fetch-* 를 싣는다(Fetch Metadata) - 평문 사설망 주소(http://10.x)로 붙은 폼은 Origin 한 줄로만
// 출처를 밝힌다. 시험이 이 갈래를 손으로 안 고르게 모형이 URL 로 정한다.
func trustworthyURL(u *url.URL) bool {
	if u.Scheme == "https" {
		return true
	}
	host := strings.ToLower(u.Hostname())
	if host == "localhost" || strings.HasSuffix(host, ".localhost") {
		return true
	}
	a, err := netip.ParseAddr(host)
	return err == nil && a.Unmap().IsLoopback()
}

// browserTab 은 시험의 브라우저 탭 하나다: 쿠키 상자와, 지금 띄운 문서의 URL · 그 응답의 Referrer-Policy. 폼 제출은 그 문서에서 낸
// 것으로 Origin · Sec-Fetch-Site 를 정한다(browserOrigin · trustworthyURL) - 시험이 머리를 손으로 넣지 않는다. 받은 HTML 문서는 seen 이
// 다 받는다(화면마다의 단정 - 평문 띠).
type browserTab struct {
	t      *testing.T
	c      *http.Client
	doc    *url.URL
	policy string
	seen   func(what *url.URL, status int, page string)
}

func newBrowserTab(t *testing.T, rig *e2eRig) *browserTab {
	t.Helper()
	jar, err := cookiejar.New(nil)
	if err != nil {
		t.Fatal(err)
	}
	return &browserTab{t: t, c: &http.Client{Jar: jar, Transport: rig.transport}, seen: rig.sawPage}
}

// do 는 요청 하나를 내고(리다이렉트는 따른다) 그 응답을 지금 문서로 삼는다.
func (b *browserTab) do(req *http.Request) (*http.Response, string) {
	b.t.Helper()
	req.Header.Set("Accept", "text/html")
	resp, err := b.c.Do(req)
	if err != nil {
		b.t.Fatal(err)
	}
	raw, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	b.doc, b.policy = resp.Request.URL, resp.Header.Get("Referrer-Policy")
	if strings.HasPrefix(resp.Header.Get("Content-Type"), "text/html") && b.seen != nil {
		b.seen(b.doc, resp.StatusCode, string(raw))
	}
	return resp, string(raw)
}

// open 은 주소창에 target 을 친 것이다.
func (b *browserTab) open(target string) (*http.Response, string) {
	b.t.Helper()
	req, err := http.NewRequest(http.MethodGet, target, nil)
	if err != nil {
		b.t.Fatal(err)
	}
	if trustworthyURL(req.URL) {
		req.Header.Set("Sec-Fetch-Site", "none")
	}
	return b.do(req)
}

// submit 은 지금 문서의 폼을 target 으로 제출한 것이다.
func (b *browserTab) submit(target string, form url.Values) (*http.Response, string) {
	b.t.Helper()
	if b.doc == nil {
		b.t.Fatal("띄운 문서 없이 폼을 제출했다")
	}
	req, err := http.NewRequest(http.MethodPost, target, strings.NewReader(form.Encode()))
	if err != nil {
		b.t.Fatal(err)
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Origin", browserOrigin(b.doc, req.URL, b.policy))
	if trustworthyURL(req.URL) {
		site := "cross-site"
		if b.doc.Scheme == req.URL.Scheme && strings.EqualFold(b.doc.Host, req.URL.Host) {
			site = "same-origin"
		}
		req.Header.Set("Sec-Fetch-Site", site)
	}
	return b.do(req)
}

// 평문 알림 글(web/transport.gohtml). 시험이 글자로 잰다 - 조각이 빠지거나 문장이 바뀌면 여기서 빨개진다.
const (
	plainBand     = `<p class="plain" role="note"><strong>평문 전송 중</strong>`
	plainPassword = "이 암호는 암호화 없이 망을 지난다. 다른 곳에서 쓰는 암호를 쓰지 마라."
	plainDevice   = "승인하면 이 기기의 토큰이 암호화 없이 내려간다."
	plainLink     = "초대 · 재설정 링크의 토큰은 요청 줄에 그대로 실린다."
	plainMark     = `id="plaintext"`
)

// e2eRig 는 계정 화면 왕복을 돌릴 서버 한 벌이다: 브라우저가 치는 뿌리(끝 /) · 그 경로 접두 · 연결 · 평문 알림을 기대하는가. 조립은
// runServe 와 같은 함수들이다(readAuthConfig · serveScreenOptions · serveAPIOptions · buildHandler).
type e2eRig struct {
	t            *testing.T
	root, prefix string
	transport    http.RoundTripper
	plaintext    bool
	logs         *lockedBuffer
	pages        int
}

// newE2ERig 는 env 로 기동 판정을 지나 서버를 띄운다. 연결(transport)은 부르는 쪽이 정한다.
func newE2ERig(t *testing.T, env map[string]string) (*e2eRig, *httptest.Server) {
	t.Helper()
	rig := &e2eRig{t: t, logs: &lockedBuffer{}}
	log := slog.New(slog.NewJSONHandler(rig.logs, &slog.HandlerOptions{Level: slog.LevelInfo}))
	ac, err := readAuthConfig(envMap(env), "127.0.0.1:7420")
	if err != nil {
		t.Fatal(err)
	}
	rig.plaintext = ac.TLS.Mode == auth.TLSPlainPrivate
	st := freshstore.Open(t)
	svc := service.New(st, log)
	screenOpts := serveScreenOptions(log, envMap(env), ac)
	upstream := httptest.NewServer(buildHandler(svc, web.New(svc, screenOpts...), serveAPIOptions(env["FD_TOKEN"], 0, log, ac, nil, nil, screenOpts, testBoardMount)))
	t.Cleanup(upstream.Close)
	return rig, upstream
}

const e2eToken = "s3cret-e2e-token"

// behindPrefixProxy 는 전송 정책이 꺼진 서버를 접두를 벗기는 프록시 뒤에 둔다(지금 배포의 꼴 - TLS 는 앞에서 끝난다).
func behindPrefixProxy(t *testing.T) *e2eRig {
	rig, upstream := newE2ERig(t, map[string]string{"FD_AUTH": "accounts", "FD_TOKEN": e2eToken})
	rig.prefix = "/fd-board"
	proxy := httptest.NewServer(prefixStripper(t, rig.prefix, upstream.URL))
	t.Cleanup(proxy.Close)
	rig.root, rig.transport = proxy.URL+rig.prefix+"/", http.DefaultTransport
	return rig
}

// plaintextPrivate 는 FD_TLS=plaintext-private 서버에 사설 IP 리터럴 주소로 곧장 붙는다(프록시는 없다 - 전달 머리는 이 모드가 거절한다).
// 연결은 시험 리스너(루프백 - 받는 피어다)로 가지만 브라우저의 주소 · Host 는 사설 IP 라, 브라우저 모형이 그 출처를 믿을 만한 출처로 보지
// 않아 Sec-Fetch-Site 를 안 싣는다 - 폼마다 출처 대조가 Origin 한 줄(스킴 http)로 서는지가 여기서 잰다.
func plaintextPrivate(t *testing.T) *e2eRig {
	rig, upstream := newE2ERig(t, map[string]string{"FD_AUTH": "accounts", "FD_TLS": "plaintext-private", "FD_TOKEN": e2eToken})
	listener := upstream.Listener.Addr().String()
	_, port, _ := net.SplitHostPort(listener)
	rig.root = "http://10.9.8.7:" + port + "/"
	rig.transport = &http.Transport{DialContext: func(ctx context.Context, network, _ string) (net.Conn, error) {
		var d net.Dialer
		return d.DialContext(ctx, network, listener)
	}}
	return rig
}

// sawPage 는 브라우저가 받은 HTML 문서 하나다: 평문 서버면 모든 문서에 띠가 있고, 아니면 어느 평문 알림도 없다.
func (rig *e2eRig) sawPage(at *url.URL, status int, page string) {
	rig.t.Helper()
	rig.pages++
	if rig.plaintext {
		if !strings.Contains(page, plainBand) && !strings.Contains(page, plainMark) {
			rig.t.Errorf("평문 서버의 문서 %s(%d)에 「평문 전송 중」 띠 · 표지가 없다:\n%s", at.Path, status, clipForTest(page))
		}
		return
	}
	for _, m := range []string{"평문 전송 중", plainPassword, plainDevice, plainLink, plainMark} {
		if strings.Contains(page, m) {
			rig.t.Errorf("평문이 아닌 서버의 문서 %s(%d)에 평문 알림 %q 가 있다", at.Path, status, m)
		}
	}
}

// expectPlain 은 이 문서에 그 자리의 평문 문장(wants)이 있는가다 - 평문 서버에서만 있고, 아니면 sawPage 가 없음을 잰다.
func (rig *e2eRig) expectPlain(what, page string, wants ...string) {
	rig.t.Helper()
	if !rig.plaintext {
		return
	}
	for _, w := range wants {
		if strings.Count(page, w) != 1 {
			rig.t.Errorf("평문 서버의 %s 에 %q 가 한 번 있어야 하는데 %d 번이다", what, w, strings.Count(page, w))
		}
	}
}

// TestAccountScreensRenderEndToEnd 는 조립 서버(runServe 와 같은 조립 함수)와 실제 템플릿으로, 관리 화면의 401 로그인 폼 → 로그인 → 초대
// 내기 → 한 번 보이는 링크 → 가입 → 기기 승인(미리보기 · 승인) → 재설정 링크 → 암호 정하기 → 암호 로그인 → 보드 → 로그아웃 한 바퀴를
// 두 배치에서 돈다: 접두를 벗기는 프록시 뒤(전송 정책 꺼짐)와 평문 사설망(FD_TLS=plaintext-private, 사설 IP 리터럴로 곧장).
//
// 폼 제출은 브라우저 모형(browserTab)이 그 문서의 Referrer-Policy 로 Origin 을 정하고, 믿을 만한 출처에서만 Sec-Fetch-Site 를 싣는다 -
// 비밀 화면의 폼이 같은 출처 대조를 지나는지(평문이면 Origin 한 줄로), 폼 action · 링크가 접두 안에 착지하는지, 비밀 화면의 머리(캐시 ·
// Referer · CSP)와 로그(경로의 토큰이 안 남는다)를 잰다. 평문 서버는 모든 문서에 「평문 전송 중」 띠, 암호 칸 · 기기 승인 · 링크 자리에
// 그 문장, 관리 화면 설정 표에 전송 모드 · 거절 수가 있고, 다른 배치에는 어느 것도 없다.
func TestAccountScreensRenderEndToEnd(t *testing.T) {
	t.Run("프록시 접두 뒤", func(t *testing.T) { runAccountScreensE2E(t, behindPrefixProxy(t)) })
	t.Run("평문 사설망", func(t *testing.T) { runAccountScreensE2E(t, plaintextPrivate(t)) })
}

func runAccountScreensE2E(t *testing.T, rig *e2eRig) {
	root, logs := rig.root, rig.logs
	api := &http.Client{Transport: rig.transport}

	resolve := func(from, ref string) string {
		t.Helper()
		b, err := url.Parse(from)
		if err != nil {
			t.Fatal(err)
		}
		r, err := url.Parse(html.UnescapeString(ref))
		if err != nil {
			t.Fatal(err)
		}
		got := b.ResolveReference(r)
		if !strings.HasPrefix(got.Path, rig.prefix+"/") {
			t.Fatalf("%q 를 %q 에서 풀면 %q 다 - 접두 밖이다", ref, from, got.Path)
		}
		return got.String()
	}
	// formTo 는 지금 문서에서 action 이 pattern 에 맞는 폼의 제출 주소다.
	formTo := func(b *browserTab, page, pattern string) string {
		t.Helper()
		m := regexp.MustCompile(`<form[^>]*action="(` + pattern + `)"`).FindStringSubmatch(page)
		if m == nil {
			t.Fatalf("%s 에 %s 폼이 없다:\n%s", b.doc, pattern, clipForTest(page))
		}
		return resolve(b.doc.String(), m[1])
	}
	hidden := func(page, name string) string {
		t.Helper()
		m := regexp.MustCompile(`name="` + name + `" value="([^"]*)"`).FindStringSubmatch(page)
		if m == nil {
			t.Fatalf("숨은 칸 %s 가 없다:\n%s", name, clipForTest(page))
		}
		return html.UnescapeString(m[1])
	}
	secretHeaders := func(resp *http.Response, what string) {
		t.Helper()
		h := resp.Header
		if h.Get("Cache-Control") != "no-store" || h.Get("Referrer-Policy") != "strict-origin" ||
			!strings.Contains(h.Get("Content-Security-Policy"), "frame-ancestors 'none'") ||
			!strings.Contains(h.Get("Content-Security-Policy"), "script-src "+web.ResultScriptCSP()) {
			t.Errorf("%s 의 머리 Cache-Control=%q Referrer-Policy=%q CSP=%q", what, h.Get("Cache-Control"),
				h.Get("Referrer-Policy"), h.Get("Content-Security-Policy"))
		}
	}
	// onceLink 는 결과 화면의 한 번 보이는 링크다(그 토큰 접두로 끝나야 한다).
	onceLink := func(b *browserTab, result string, kind auth.TokenKind) string {
		t.Helper()
		lm := regexp.MustCompile(`id="once-link"[^>]*value="([^"]+)"`).FindStringSubmatch(result)
		if lm == nil {
			t.Fatalf("결과 화면에 한 번 보이는 링크가 없다:\n%s", result)
		}
		if strings.Contains(result, `href="`+lm[1]) {
			t.Error("한 번 보이는 링크를 <a href> 로 걸었다 - 관리자가 눌러 써 버린다")
		}
		link := resolve(b.doc.String(), lm[1])
		if !strings.HasPrefix(link[strings.LastIndex(link, "/")+1:], string(kind)) {
			t.Fatalf("링크 %q 가 %s 토큰으로 끝나지 않는다", link, kind)
		}
		return link
	}
	// postJSON 은 브라우저 밖(터미널 · fd)의 요청이다.
	postJSON := func(path, body string, h map[string]string) *http.Response {
		t.Helper()
		req, _ := http.NewRequest(http.MethodPost, root+path, strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		for k, v := range h {
			req.Header.Set(k, v)
		}
		resp, err := api.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		return resp
	}

	// 첫 관리자와 그 로그인 코드(부트스트랩).
	bresp := postJSON("admin/bootstrap", `{"login":"admin"}`, map[string]string{"Authorization": "Bearer " + e2eToken})
	var grant struct {
		LoginCode string `json:"login_code"`
		Board     string `json:"board"`
	}
	if err := json.NewDecoder(bresp.Body).Decode(&grant); err != nil || grant.LoginCode == "" {
		t.Fatalf("부트스트랩 %d, %v", bresp.StatusCode, err)
	}
	bresp.Body.Close()
	// 보드 주소(탑재 이름)는 FD_TOKEN 으로 부른 부트스트랩 응답이 준다 - 자격증명 없는 브라우저는 탑재 밖에서 이름 없는 안내만 받는다.
	board := BoardURL(strings.TrimSuffix(root, "/"), grant.Board)
	if board == "" || !strings.HasSuffix(grant.Board, "-"+testBoardMount.Key) {
		t.Fatalf("부트스트랩의 board %q 가 원장 꼬리로 지은 탑재 이름이 아니다", grant.Board)
	}
	if resp, page := newBrowserTab(t, rig).open(root + "admin"); resp.StatusCode != http.StatusUnauthorized ||
		strings.Contains(page, testBoardMount.Key) || strings.Contains(page, `name="password"`) || !strings.Contains(page, "fd whoami") {
		t.Fatalf("자격증명 없는 탑재 밖 관리 화면 %d - 이름 없는 안내(401)여야 한다:\n%s", resp.StatusCode, clipForTest(page))
	}

	// 관리 화면을 열면 401 로그인 폼이다 - 비밀 화면의 머리(Referrer-Policy)를 단 문서다. 그 폼으로 로그인 코드를 낸다. 정책의 값은
	// 여기서 안 맞댄다(secretHeaders 가 잰다) - 이 폼 제출이 그 정책 아래에서 같은 출처 대조를 지나는지가 이 자리의 단정이다.
	admin := newBrowserTab(t, rig)
	resp, page := admin.open(board + "admin")
	if resp.StatusCode != http.StatusUnauthorized || admin.policy == "" {
		t.Fatalf("로그인 전 관리 화면 %d Referrer-Policy=%q", resp.StatusCode, admin.policy)
	}
	rig.expectPlain("관리 화면의 401 로그인 폼", page, plainPassword)
	resp, page = admin.submit(formTo(admin, page, `[^"]*login`), url.Values{"token": {grant.LoginCode}, "next": {hidden(page, "next")}})
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("관리 화면의 401 폼으로 로그인 %d %s", resp.StatusCode, page)
	}

	// 전송 관문이 거절한 요청 하나(전달 머리) - 평문 서버면 관리 화면의 거절 수에 실린다. 프록시 뒤(전송 정책 꺼짐)는 전달 머리를 안 본다.
	fwd, _ := http.NewRequest(http.MethodGet, root+"healthz", nil)
	fwd.Header.Set("X-Forwarded-For", "10.1.1.1")
	if fresp, err := api.Do(fwd); err != nil {
		t.Fatal(err)
	} else if fresp.Body.Close(); rig.plaintext != (fresp.StatusCode == http.StatusForbidden) {
		t.Fatalf("전달 머리를 실은 요청이 %d 다(평문 서버=%v)", fresp.StatusCode, rig.plaintext)
	}

	// 관리 화면 - 초대 폼의 action 은 접두 안이고 폼마다 멱등 키가 있다. 설정 표가 전송 모드와 이유별 거절 수를 싣는다.
	resp, page = admin.open(board + "admin")
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("관리 화면 %d %s", resp.StatusCode, page)
	}
	secretHeaders(resp, "관리 화면")
	if !strings.Contains(page, "그림 20 MiB · 영상 200 MiB · 파일 10 MiB · 전체 20 GiB") || !strings.Contains(page, "첨부가 꺼져 있다") {
		t.Error("관리 화면의 설정 표에 첨부 상한(기본값 · 꺼짐)이 없다")
	}
	mode, relay := "off", "relay_header 0"
	if rig.plaintext {
		mode, relay = "plaintext-private", "relay_header 1"
	}
	for _, want := range []string{`<td class="mono">전송 모드</td><td class="mono">` + mode + `</td>`, `<td class="mono">전송 거절</td>`, relay} {
		if !strings.Contains(page, want) {
			t.Errorf("관리 화면의 설정 표에 %q 가 없다", want)
		}
	}
	rig.expectPlain("관리 화면", page, plainLink)
	resp, result := admin.submit(formTo(admin, page, `[^"]*actions/admin/invite\?key=[^"]+`), url.Values{"role": {"member"}})
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("초대 %d %s", resp.StatusCode, result)
	}
	secretHeaders(resp, "초대 결과")
	rig.expectPlain("초대 결과", result, plainLink)
	link := onceLink(admin, result, auth.InviteToken)
	inviteToken := link[strings.LastIndex(link, "/")+1:]

	// 가입 화면 → 가입(새 브라우저).
	park := newBrowserTab(t, rig)
	resp, signup := park.open(link)
	if resp.StatusCode != http.StatusOK || !strings.Contains(signup, `name="password2"`) {
		t.Fatalf("가입 화면 %d %s", resp.StatusCode, signup)
	}
	secretHeaders(resp, "가입 화면")
	rig.expectPlain("가입 화면", signup, plainPassword)
	// 가입 폼은 화면 탑재 안의 한 마디 경로(POST <탑재>/invite)로 제출되고 토큰은 숨은 칸 하나에만 실린다 - 그 자리에서 구운 로그인
	// 쿠키만 탑재 경로에 앉는다(api 의 mount.go).
	signupAt := formTo(park, signup, `[^"]*invite`)
	if u, _ := url.Parse(signupAt); u.Path != rig.prefix+"/"+grant.Board+"/invite" {
		t.Fatalf("가입 폼이 %s 로 제출된다 - %s/%s/invite 여야 한다", u.Path, rig.prefix, grant.Board)
	}
	if hidden(signup, "token") != inviteToken || strings.Count(signup, inviteToken[4:]) != 1 {
		t.Error("가입 화면 본문의 초대 토큰이 숨은 칸 하나가 아니다")
	}
	resp, done := park.submit(signupAt, url.Values{"token": {inviteToken}, "login": {"park"}, "password": {"correct horse battery"},
		"password2": {"correct horse battery"}, "device": {""}})
	if resp.StatusCode != http.StatusOK || !strings.Contains(done, "park") {
		t.Fatalf("가입 %d %s", resp.StatusCode, done)
	}

	// 기기 승인 - 터미널이 낸 코드를 미리보기 → 승인한다(두 폼 다 비밀 화면의 문서에서 낸다).
	cresp := postJSON("api/v1/device/code", `{"name":"laptop"}`, nil)
	var code struct {
		UserCode string `json:"user_code"`
	}
	if err := json.NewDecoder(cresp.Body).Decode(&code); err != nil || code.UserCode == "" {
		t.Fatalf("기기 코드 %d, %v", cresp.StatusCode, err)
	}
	cresp.Body.Close()
	resp, page = park.open(board + "device")
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("가입한 계정의 기기 승인 화면 %d", resp.StatusCode)
	}
	resp, page = park.submit(formTo(park, page, `[^"]*actions/device/preview`), url.Values{"user_code": {code.UserCode}})
	if resp.StatusCode != http.StatusOK || !strings.Contains(page, "laptop") {
		t.Fatalf("기기 미리보기 %d %s", resp.StatusCode, page)
	}
	rig.expectPlain("기기 미리보기", page, plainDevice)
	resp, page = park.submit(formTo(park, page, `[^"]*actions/device/approve`), url.Values{"user_code": {hidden(page, "user_code")}})
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("기기 승인 %d %s", resp.StatusCode, page)
	}

	// 재설정 링크(관리 화면의 폼) → 암호 정하기(새 브라우저) → 그 암호로 로그인(또 새 브라우저, 기기 승인 화면의 401 폼).
	resp, page = admin.open(board + "admin")
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("관리 화면 %d %s", resp.StatusCode, page)
	}
	rm := regexp.MustCompile(`(?s)<td class="mono">park</td>.*?action="([^"]*actions/admin/reset-link\?key=[^"]*)">\s*<input type="hidden" name="id" value="([^"]+)"`).FindStringSubmatch(page)
	if rm == nil {
		t.Fatalf("관리 화면에 park 의 재설정 폼이 없다:\n%s", clipForTest(page))
	}
	resetAt, resetID := resolve(admin.doc.String(), rm[1]), rm[2]
	resp, result = admin.submit(resetAt, url.Values{"id": {resetID}})
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("재설정 링크 %d %s", resp.StatusCode, result)
	}
	secretHeaders(resp, "재설정 링크 결과")
	rig.expectPlain("재설정 링크 결과", result, plainLink)
	reset := onceLink(admin, result, auth.ResetToken)
	fresh := newBrowserTab(t, rig)
	if resp, page = fresh.open(reset); resp.StatusCode != http.StatusOK || !strings.Contains(page, "park") {
		t.Fatalf("암호 정하기 화면 %d %s", resp.StatusCode, page)
	}
	rig.expectPlain("암호 정하기 화면", page, plainPassword)
	resp, page = fresh.submit(formTo(fresh, page, `[^"]*reset`), url.Values{"token": {hidden(page, "token")},
		"password": {"another horse battery"}, "password2": {"another horse battery"}})
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("암호 정하기 %d %s", resp.StatusCode, page)
	}
	third := newBrowserTab(t, rig)
	resp, page = third.open(board + "device")
	if resp.StatusCode != http.StatusUnauthorized || third.policy == "" {
		t.Fatalf("로그인 전 기기 승인 화면 %d Referrer-Policy=%q", resp.StatusCode, third.policy)
	}
	resp, page = third.submit(formTo(third, page, `[^"]*login`), url.Values{"login": {"park"}, "password": {"another horse battery"},
		"next": {hidden(page, "next")}})
	if resp.StatusCode != http.StatusOK || !strings.Contains(page, "기기 승인") {
		t.Fatalf("재설정한 암호로 로그인 %d %s", resp.StatusCode, clipForTest(page))
	}

	// 보드(머리 표지) → 보드 머리의 로그아웃 폼. 보드 문서는 Referrer-Policy: same-origin(탑재 응답)이다 - 같은 출처라 평문이면 그 폼도
	// Origin 한 줄로 출처 대조를 지난다. 로그아웃 뒤의 보드는 다시 401 로그인 폼이다.
	resp, page = third.open(board)
	if rp := resp.Header.Get("Referrer-Policy"); rp != "same-origin" {
		t.Errorf("보드 문서의 Referrer-Policy 가 %q 다 - same-origin 이어야 한다(미리보기 서버로 탑재 이름이 실린 Referer 가 안 가게)", rp)
	}
	if resp.StatusCode != http.StatusOK || strings.Contains(page, plainMark) != rig.plaintext {
		t.Fatalf("보드 %d · 평문 표지 %v(평문 서버=%v)", resp.StatusCode, strings.Contains(page, plainMark), rig.plaintext)
	}
	resp, page = third.submit(formTo(third, page, `logout`), nil)
	if resp.StatusCode != http.StatusUnauthorized || !strings.Contains(page, `name="password"`) {
		t.Fatalf("보드의 로그아웃 %d %s", resp.StatusCode, clipForTest(page))
	}
	if rig.pages < 12 {
		t.Fatalf("브라우저가 받은 HTML 문서가 %d 장이다 - 화면마다의 단정(sawPage)이 덜 돌았다", rig.pages)
	}

	if strings.Contains(logs.String(), testBoardMount.Key) {
		t.Fatal("로그에 화면 탑재 꼬리가 남았다")
	}
	if strings.Contains(logs.String(), inviteToken[4:]) || strings.Contains(logs.String(), reset[strings.LastIndex(reset, "/")+5:]) {
		t.Fatal("로그에 초대 · 재설정 토큰이 남았다(경로를 원문으로 실었다)")
	}
}
