package main

import (
	"bytes"
	"context"
	"encoding/json"
	"html"
	"io"
	"log/slog"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"testing"

	"github.com/kweiza/flightdeck/internal/auth"
	"github.com/kweiza/flightdeck/internal/service"
	"github.com/kweiza/flightdeck/internal/store"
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
}

// browserTab 은 시험의 브라우저 탭 하나다: 쿠키 상자와, 지금 띄운 문서의 URL · 그 응답의 Referrer-Policy. 폼 제출은 그 문서에서 낸
// 것으로 Origin · Sec-Fetch-Site 를 정한다(browserOrigin) - 시험이 머리를 손으로 넣지 않는다.
type browserTab struct {
	t      *testing.T
	c      *http.Client
	doc    *url.URL
	policy string
}

func newBrowserTab(t *testing.T) *browserTab {
	t.Helper()
	jar, err := cookiejar.New(nil)
	if err != nil {
		t.Fatal(err)
	}
	return &browserTab{t: t, c: &http.Client{Jar: jar}}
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
	return resp, string(raw)
}

// open 은 주소창에 target 을 친 것이다.
func (b *browserTab) open(target string) (*http.Response, string) {
	b.t.Helper()
	req, err := http.NewRequest(http.MethodGet, target, nil)
	if err != nil {
		b.t.Fatal(err)
	}
	req.Header.Set("Sec-Fetch-Site", "none")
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
	site := "cross-site"
	if b.doc.Scheme == req.URL.Scheme && strings.EqualFold(b.doc.Host, req.URL.Host) {
		site = "same-origin"
	}
	req.Header.Set("Sec-Fetch-Site", site)
	return b.do(req)
}

// TestAccountScreensRenderEndToEnd 는 조립 서버(serveAPIOptions · buildHandler)와 실제 템플릿으로, 접두를 벗기는 프록시 뒤에서 관리
// 화면의 401 로그인 폼 → 로그인 → 초대 내기 → 한 번 보이는 링크 → 가입 → 기기 승인(미리보기 · 승인) → 재설정 링크 → 암호 정하기 →
// 암호 로그인 한 바퀴를 돈다. 폼 제출은 브라우저 모형(browserTab)이 그 문서의 Referrer-Policy 로 Origin 을 정한다 - 비밀 화면의 폼이
// 같은 출처 대조를 지나는지가 여기서 잰다. 폼 action · 링크가 상대경로라 접두 안에 착지하는지, 비밀 화면의 머리(캐시 · Referer ·
// CSP)와 로그(경로의 토큰이 안 남는다)도 잰다.
func TestAccountScreensRenderEndToEnd(t *testing.T) {
	const prefix = "/fd-board"
	const token = "s3cret-e2e-token"
	logs := &lockedBuffer{}
	log := slog.New(slog.NewJSONHandler(logs, &slog.HandlerOptions{Level: slog.LevelInfo}))
	dbp := filepath.Join(t.TempDir(), "fd.db")
	if err := store.Migrate(context.Background(), dbp, nil); err != nil {
		t.Fatal(err)
	}
	st, err := store.Open(dbp)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	svc := service.New(st, log)
	opt := serveAPIOptions(token, 0, log, authConfig{Mode: auth.ModeAccounts}, nil, nil, nil)
	upstream := httptest.NewServer(buildHandler(svc, web.New(svc, web.WithLogger(log)), opt))
	t.Cleanup(upstream.Close)
	proxy := httptest.NewServer(prefixStripper(t, prefix, upstream.URL))
	t.Cleanup(proxy.Close)
	root := proxy.URL + prefix + "/"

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
		if !strings.HasPrefix(got.Path, prefix+"/") {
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

	// 첫 관리자와 그 로그인 코드(부트스트랩).
	breq, _ := http.NewRequest(http.MethodPost, proxy.URL+prefix+"/admin/bootstrap", strings.NewReader(`{"login":"admin"}`))
	breq.Header.Set("Authorization", "Bearer "+token)
	breq.Header.Set("Content-Type", "application/json")
	bresp, err := http.DefaultClient.Do(breq)
	if err != nil {
		t.Fatal(err)
	}
	var grant struct {
		LoginCode string `json:"login_code"`
	}
	if err := json.NewDecoder(bresp.Body).Decode(&grant); err != nil || grant.LoginCode == "" {
		t.Fatalf("부트스트랩 %d, %v", bresp.StatusCode, err)
	}
	bresp.Body.Close()

	// 관리 화면을 열면 401 로그인 폼이다 - 비밀 화면의 머리(Referrer-Policy)를 단 문서다. 그 폼으로 로그인 코드를 낸다. 정책의 값은
	// 여기서 안 맞댄다(secretHeaders 가 잰다) - 이 폼 제출이 그 정책 아래에서 같은 출처 대조를 지나는지가 이 자리의 단정이다.
	admin := newBrowserTab(t)
	resp, page := admin.open(root + "admin")
	if resp.StatusCode != http.StatusUnauthorized || admin.policy == "" {
		t.Fatalf("로그인 전 관리 화면 %d Referrer-Policy=%q", resp.StatusCode, admin.policy)
	}
	resp, page = admin.submit(formTo(admin, page, `[^"]*login`), url.Values{"token": {grant.LoginCode}, "next": {hidden(page, "next")}})
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("관리 화면의 401 폼으로 로그인 %d %s", resp.StatusCode, page)
	}

	// 관리 화면 - 초대 폼의 action 은 접두 안이고 폼마다 멱등 키가 있다.
	resp, page = admin.open(root + "admin")
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("관리 화면 %d %s", resp.StatusCode, page)
	}
	secretHeaders(resp, "관리 화면")
	if !strings.Contains(page, "미적용") {
		t.Error("관리 화면의 설정 표에 첨부 상한 「미적용」이 없다")
	}
	resp, result := admin.submit(formTo(admin, page, `[^"]*actions/admin/invite\?key=[^"]+`), url.Values{"role": {"member"}})
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("초대 %d %s", resp.StatusCode, result)
	}
	secretHeaders(resp, "초대 결과")
	link := onceLink(admin, result, auth.InviteToken)
	inviteToken := link[strings.LastIndex(link, "/")+1:]

	// 가입 화면 → 가입(새 브라우저).
	park := newBrowserTab(t)
	resp, signup := park.open(link)
	if resp.StatusCode != http.StatusOK || !strings.Contains(signup, `name="password2"`) {
		t.Fatalf("가입 화면 %d %s", resp.StatusCode, signup)
	}
	secretHeaders(resp, "가입 화면")
	// 가입 폼은 action 이 없다 - 문서 URL(경로의 토큰)로 제출된다. api 가 토큰을 화면에 다시 박지 않는다.
	if !strings.Contains(signup, `<form method="post" class="stack">`) {
		t.Fatalf("가입 폼이 문서 URL 로 제출되지 않는다:\n%s", signup)
	}
	if strings.Contains(signup, inviteToken[4:]) {
		t.Error("가입 화면 본문에 초대 토큰이 실렸다")
	}
	resp, done := park.submit(park.doc.String(), url.Values{"login": {"park"}, "password": {"correct horse battery"},
		"password2": {"correct horse battery"}, "device": {""}})
	if resp.StatusCode != http.StatusOK || !strings.Contains(done, "park") {
		t.Fatalf("가입 %d %s", resp.StatusCode, done)
	}

	// 기기 승인 - 터미널이 낸 코드를 미리보기 → 승인한다(두 폼 다 비밀 화면의 문서에서 낸다).
	creq, _ := http.NewRequest(http.MethodPost, proxy.URL+prefix+"/api/v1/device/code", strings.NewReader(`{"name":"laptop"}`))
	creq.Header.Set("Content-Type", "application/json")
	cresp, err := http.DefaultClient.Do(creq)
	if err != nil {
		t.Fatal(err)
	}
	var code struct {
		UserCode string `json:"user_code"`
	}
	if err := json.NewDecoder(cresp.Body).Decode(&code); err != nil || code.UserCode == "" {
		t.Fatalf("기기 코드 %d, %v", cresp.StatusCode, err)
	}
	cresp.Body.Close()
	resp, page = park.open(root + "device")
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("가입한 계정의 기기 승인 화면 %d", resp.StatusCode)
	}
	resp, page = park.submit(formTo(park, page, `[^"]*actions/device/preview`), url.Values{"user_code": {code.UserCode}})
	if resp.StatusCode != http.StatusOK || !strings.Contains(page, "laptop") {
		t.Fatalf("기기 미리보기 %d %s", resp.StatusCode, page)
	}
	resp, page = park.submit(formTo(park, page, `[^"]*actions/device/approve`), url.Values{"user_code": {hidden(page, "user_code")}})
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("기기 승인 %d %s", resp.StatusCode, page)
	}

	// 재설정 링크(관리 화면의 폼) → 암호 정하기(새 브라우저) → 그 암호로 로그인(또 새 브라우저, 기기 승인 화면의 401 폼).
	resp, page = admin.open(root + "admin")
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
	reset := onceLink(admin, result, auth.ResetToken)
	fresh := newBrowserTab(t)
	if resp, page = fresh.open(reset); resp.StatusCode != http.StatusOK || !strings.Contains(page, "park") {
		t.Fatalf("암호 정하기 화면 %d %s", resp.StatusCode, page)
	}
	resp, page = fresh.submit(fresh.doc.String(), url.Values{"password": {"another horse battery"}, "password2": {"another horse battery"}})
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("암호 정하기 %d %s", resp.StatusCode, page)
	}
	third := newBrowserTab(t)
	resp, page = third.open(root + "device")
	if resp.StatusCode != http.StatusUnauthorized || third.policy == "" {
		t.Fatalf("로그인 전 기기 승인 화면 %d Referrer-Policy=%q", resp.StatusCode, third.policy)
	}
	resp, page = third.submit(formTo(third, page, `[^"]*login`), url.Values{"login": {"park"}, "password": {"another horse battery"},
		"next": {hidden(page, "next")}})
	if resp.StatusCode != http.StatusOK || !strings.Contains(page, "기기 승인") {
		t.Fatalf("재설정한 암호로 로그인 %d %s", resp.StatusCode, clipForTest(page))
	}
	if strings.Contains(logs.String(), inviteToken[4:]) || strings.Contains(logs.String(), reset[strings.LastIndex(reset, "/")+5:]) {
		t.Fatal("로그에 초대 · 재설정 토큰이 남았다(경로를 원문으로 실었다)")
	}
}
