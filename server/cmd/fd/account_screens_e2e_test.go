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

// TestAccountScreensRenderEndToEnd 는 조립 서버(serveAPIOptions · buildHandler)와 실제 템플릿으로, 접두를 벗기는 프록시 뒤에서 관리
// 화면 → 초대 내기 → 한 번 보이는 링크 → 가입 화면 → 가입 한 바퀴를 돈다. 폼 action · 링크가 상대경로라 접두 안에 착지하는지, 비밀
// 화면의 머리(캐시 · Referer · CSP)와 로그(경로의 토큰이 안 남는다)를 잰다.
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

	newClient := func() *http.Client {
		jar, err := cookiejar.New(nil)
		if err != nil {
			t.Fatal(err)
		}
		return &http.Client{Jar: jar}
	}
	send := func(c *http.Client, method, target string, form url.Values, hdr map[string]string) (*http.Response, string) {
		t.Helper()
		var body io.Reader
		if form != nil {
			body = strings.NewReader(form.Encode())
		}
		req, err := http.NewRequest(method, target, body)
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Accept", "text/html")
		if form != nil {
			req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
			req.Header.Set("Sec-Fetch-Site", "same-origin")
		}
		for k, v := range hdr {
			req.Header.Set(k, v)
		}
		resp, err := c.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		raw, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		return resp, string(raw)
	}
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
	secretHeaders := func(resp *http.Response, what string) {
		t.Helper()
		h := resp.Header
		if h.Get("Cache-Control") != "no-store" || h.Get("Referrer-Policy") != "no-referrer" ||
			!strings.Contains(h.Get("Content-Security-Policy"), "frame-ancestors 'none'") ||
			!strings.Contains(h.Get("Content-Security-Policy"), "script-src "+web.ResultScriptCSP()) {
			t.Errorf("%s 의 머리 Cache-Control=%q Referrer-Policy=%q CSP=%q", what, h.Get("Cache-Control"),
				h.Get("Referrer-Policy"), h.Get("Content-Security-Policy"))
		}
	}

	// 첫 관리자와 그 로그인 코드(부트스트랩) → 화면 로그인.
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
	admin := newClient()
	if resp, body := send(admin, http.MethodPost, root+"login", url.Values{"token": {grant.LoginCode}, "next": {"/"}}, nil); resp.StatusCode != http.StatusOK {
		t.Fatalf("로그인 %d %s", resp.StatusCode, body)
	}

	// 관리 화면 - 초대 폼의 action 은 접두 안이고 폼마다 멱등 키가 있다.
	resp, page := send(admin, http.MethodGet, root+"admin", nil, nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("관리 화면 %d %s", resp.StatusCode, page)
	}
	secretHeaders(resp, "관리 화면")
	m := regexp.MustCompile(`action="([^"]*actions/admin/invite\?key=[^"]+)"`).FindStringSubmatch(page)
	if m == nil {
		t.Fatalf("관리 화면에 초대 폼이 없다:\n%s", page)
	}
	if !strings.Contains(page, "미적용") {
		t.Error("관리 화면의 설정 표에 첨부 상한 「미적용」이 없다")
	}
	inviteAt := resolve(root+"admin", m[1])
	resp, result := send(admin, http.MethodPost, inviteAt, url.Values{"role": {"member"}}, nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("초대 %d %s", resp.StatusCode, result)
	}
	secretHeaders(resp, "초대 결과")
	lm := regexp.MustCompile(`id="once-link"[^>]*value="([^"]+)"`).FindStringSubmatch(result)
	if lm == nil {
		t.Fatalf("결과 화면에 한 번 보이는 링크가 없다:\n%s", result)
	}
	if strings.Contains(result, `href="`+lm[1]) {
		t.Error("한 번 보이는 링크를 <a href> 로 걸었다 - 관리자가 눌러 써 버린다")
	}
	link := resolve(inviteAt, lm[1])
	inviteToken := link[strings.LastIndex(link, "/")+1:]
	if !strings.HasPrefix(inviteToken, string(auth.InviteToken)) {
		t.Fatalf("링크 %q 가 초대 토큰으로 끝나지 않는다", link)
	}

	// 가입 화면 → 가입(새 브라우저).
	park := newClient()
	resp, signup := send(park, http.MethodGet, link, nil, nil)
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
	resp, done := send(park, http.MethodPost, link, url.Values{"login": {"park"}, "password": {"correct horse battery"},
		"password2": {"correct horse battery"}, "device": {""}}, nil)
	if resp.StatusCode != http.StatusOK || !strings.Contains(done, "park") {
		t.Fatalf("가입 %d %s", resp.StatusCode, done)
	}
	if resp, _ := send(park, http.MethodGet, root+"device", nil, nil); resp.StatusCode != http.StatusOK {
		t.Fatalf("가입한 계정의 기기 승인 화면 %d", resp.StatusCode)
	}
	if strings.Contains(logs.String(), inviteToken[4:]) {
		t.Fatal("로그에 초대 토큰이 남았다(경로를 원문으로 실었다)")
	}
}
