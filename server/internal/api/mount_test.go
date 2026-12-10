package api

import (
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/kweiza/flightdeck/internal/auth"
	"github.com/kweiza/flightdeck/internal/screen"
	"github.com/kweiza/flightdeck/internal/store"
)

// 화면 탑재 경로(mount.go) - 로그인 쿠키가 같은 호스트의 다른 포트로 가지 않게 하는 자리의 시험.

// testMountName 은 testMount 의 이름(앞 / 없음)이다.
const testMountName = "fd-80-" + testMountKey

func TestMountName(t *testing.T) {
	const k = testMountKey
	for _, c := range []struct{ host, scheme, want string }{
		{"box.example:37430", "https", "fd-37430-" + k},
		{"127.0.0.1:7420", "http", "fd-7420-" + k},
		{"[::1]:7420", "http", "fd-7420-" + k},
		{"box.example", "https", "fd-443-" + k},
		{"box.example", "http", "fd-80-" + k},
		{"[::1]", "http", "fd-80-" + k},
		{"box.example:0", "https", "fd-443-" + k},     // 꼴이 아닌 포트는 스킴 기본
		{"box.example:65536", "http", "fd-80-" + k},   // 범위 밖
		{"box.example:080", "http", "fd-80-" + k},     // 앞자리 0 - 같은 포트의 다른 철자가 다른 이름이 되지 않게
		{"box.example:+80", "http", "fd-80-" + k},     // 부호
		{"box.example:8080", "https", "fd-8080-" + k}, // 스킴은 포트가 없을 때만 본다
		{"", "http", "fd-80-" + k},
	} {
		if got := MountName(c.host, c.scheme, k); got != c.want {
			t.Errorf("MountName(%q, %q) = %q - %q 여야 한다", c.host, c.scheme, got, c.want)
		}
	}
	// 꼬리는 설치마다다 - 같은 Host 라도 꼬리가 다르면 이름이 다르다(Host 만으로는 못 짓는다).
	if MountName("box.example:37430", "https", "a") == MountName("box.example:37430", "https", "b") {
		t.Error("꼬리가 다른데 탑재 이름이 같다")
	}
}

// TestEphemeralMountKeyIsUnguessable 은 원장 값을 못 받은 서버의 꼬리가 프로세스마다 무작위(32자 16진)라는 것이다 - 고정값으로 떨어지면
// 탑재 이름을 짐작할 수 있다. 시험은 TestMain 이 바꾼 것을 잠깐 되돌려 잰다.
func TestEphemeralMountKeyIsUnguessable(t *testing.T) {
	keep := ephemeralMountKey
	t.Cleanup(func() { ephemeralMountKey = keep })
	ephemeralMountKey = defaultEphemeralMountKey
	a, b := Options{}.withDefaults().Mount, Options{}.withDefaults().Mount
	if len(a.Key) != 32 || strings.Trim(a.Key, "0123456789abcdef") != "" || a.Key == b.Key || !a.Since.IsZero() {
		t.Fatalf("빈 옵션의 꼬리가 %+v · %+v 다 - 32자 16진 무작위, 선 시각 영값(옛 쿠키를 안 옮긴다)이어야 한다", a, b)
	}
	given := store.BoardMountKey{Key: strings.Repeat("ab", 16), Since: time.Unix(1, 0)}
	if got := (Options{Mount: given}).withDefaults().Mount; got != given {
		t.Fatalf("원장 꼬리를 준 옵션이 %+v 로 바뀌었다", got)
	}
}

func TestJudgeMount(t *testing.T) {
	const m = testMountName
	for _, c := range []struct {
		escaped, rest string
		mounted       bool
	}{
		{"/" + m + "/", "/", true},
		{"/" + m + "/login", "/login", true},
		{"/" + m + "/projects/a%2Fb/subprojects", "/projects/a%2Fb/subprojects", true},
		{"/" + m + "//login", "//login", true},
		{"/" + m, "", false}, // 끝 / 없음 - JudgeMountSlash 가 받는다
		{"/fd-80/", "", false},
		{"/" + m + "0/x", "", false},
		{"/fd-8-" + testMountKey + "/x", "", false},
		{"/x/" + m + "/", "", false},
		{"/", "", false},
	} {
		rest, ok := JudgeMount(c.escaped, m)
		if rest != c.rest || ok != c.mounted {
			t.Errorf("JudgeMount(%q) = %q, %v - %q, %v 여야 한다", c.escaped, rest, ok, c.rest, c.mounted)
		}
	}
}

func TestJudgeMountSlash(t *testing.T) {
	const m = testMountName
	for _, c := range []struct {
		method, escaped string
		want            bool
	}{
		{"GET", "/" + m, true},
		{"HEAD", "/" + m, true},
		{"POST", "/" + m, false},
		{"GET", "/" + m + "/", false},
		{"GET", "/fd-80", false}, // 꼬리 없는 이름은 아무것도 아니다
		{"GET", "/" + m + "0", false},
	} {
		if got := JudgeMountSlash(c.method, c.escaped, m); got != c.want {
			t.Errorf("JudgeMountSlash(%s %s) = %v - %v 여야 한다", c.method, c.escaped, got, c.want)
		}
	}
}

func TestJudgeMountRedirect(t *testing.T) {
	cookie := auth.Principal{Kind: auth.KindWeb}
	head := auth.Principal{Kind: auth.KindDevice, Bearer: true}
	att := "/att/" + strings.Repeat("a", 64)
	for _, c := range []struct {
		method, escaped string
		authed          bool
		p               auth.Principal
		want            bool
	}{
		{"GET", "/", true, cookie, true},
		{"HEAD", "/", true, cookie, true},
		{"GET", screen.DashboardPath, true, cookie, true},
		{"GET", screen.BoardBookmarkPath, true, cookie, true}, // 걷은 로컬 보드의 책갈피(알림 글 · 옛 링크)
		{"GET", DeviceVerifyPath, true, cookie, true},
		{"GET", AdminPath, true, cookie, true},
		{"GET", "/projects/a%2Fb/subprojects", true, cookie, true},
		{"GET", att, true, cookie, true},                                   // 브라우저의 첨부 링크 - 탑재 안의 같은 첨부로
		{"GET", "/", true, auth.Principal{Kind: auth.KindAnonymous}, true}, // 무인증 단계의 루프백도 통과한 요청자다
		{"GET", "/", false, auth.Principal{}, false},                       // ★ 자격증명 없으면 이름을 알리지 않는다
		{"GET", att, false, auth.Principal{}, false},
		{"GET", "/", true, head, false}, // 머리로 온 요청은 화면으로 안 보낸다
		{"GET", att, true, head, false}, // Bearer 의 직접 내려받기는 그대로
		{"POST", "/", true, cookie, false},
		{"POST", AdminPath, true, cookie, false},
		{"GET", "/ui/board.json", true, cookie, false}, // 데이터는 옛 탭이 탑재 밖에서 부른다
		{"GET", "/events", true, cookie, false},
		{"GET", "/login", true, cookie, false},
		{"GET", InvitePathPrefix + "fdi_x", true, cookie, false}, // Location 에 토큰을 싣지 않는다
		{"GET", ResetPathPrefix + "fdr_x", true, cookie, false},
		{"GET", "/api/v1/whoami", true, cookie, false},
		{"GET", "/healthz", true, cookie, false},
	} {
		if got := JudgeMountRedirect(c.method, c.escaped, c.authed, c.p); got != c.want {
			t.Errorf("JudgeMountRedirect(%s %s authed=%v %s bearer=%v) = %v - %v 여야 한다", c.method, c.escaped, c.authed, c.p.Kind, c.p.Bearer, got, c.want)
		}
	}
}

func TestJudgeLandingTarget(t *testing.T) {
	att := "/att/" + strings.Repeat("b", 64)
	for _, c := range []struct {
		method, escaped, target string
		post, ok                bool
	}{
		{"GET", "/", "/", false, true},
		{"GET", DeviceVerifyPath, DeviceVerifyPath, false, true},
		{"GET", screen.BoardBookmarkPath, screen.BoardBookmarkPath, false, true},
		{"HEAD", AdminPath, AdminPath, false, true},
		{"GET", att, att, false, true},
		{"POST", "/login", "/", false, true},
		{"POST", "/logout", "/logout", true, true},
		{"POST", "/", "", false, false},
		{"GET", "/ui/board.json", "", false, false},
		{"GET", InvitePathPrefix + "fdi_x", "", false, false},
		{"GET", "/login", "", false, false},
	} {
		target, post, ok := JudgeLandingTarget(c.method, c.escaped)
		if target != c.target || post != c.post || ok != c.ok {
			t.Errorf("JudgeLandingTarget(%s %s) = %q, %v, %v - %q, %v, %v 여야 한다", c.method, c.escaped, target, post, ok, c.target, c.post, c.ok)
		}
	}
}

func TestCookieScoped(t *testing.T) {
	const m = testMountName
	for _, c := range []struct {
		mount, escaped string
		want           bool
	}{
		{m, "/", true},
		{m, "/login", true},
		{m, "/invite", true},
		{m, "/a%2Fb", true},         // 이스케이프된 / 는 브라우저에게 마디가 아니다
		{"", "/login", false},       // 탑재 밖 - default-path 가 바깥 접두(흔히 /)다
		{m, "/invite/fdi_x", false}, // 두 마디 - default-path 가 …/invite 다
		{m, "//login", false},
		{m, "/ui/board.json", false},
		{m, "", false},
	} {
		if got := cookieScoped(c.mount, c.escaped); got != c.want {
			t.Errorf("cookieScoped(%q, %q) = %v - %v 여야 한다", c.mount, c.escaped, got, c.want)
		}
	}
}

func TestJudgeCookieRescope(t *testing.T) {
	since := time.Date(2026, 6, 1, 0, 0, 0, 0, time.UTC)
	before := auth.Principal{Kind: auth.KindWeb, ExpiresAt: since.Add(auth.SessionTTL - time.Second)} // 꼬리가 서기 1초 전에 구운 세션
	after := auth.Principal{Kind: auth.KindWeb, ExpiresAt: since.Add(auth.SessionTTL)}                // 꼬리가 선 그 순간 이후
	shared := auth.Principal{Kind: auth.KindShared}
	const m = testMountName
	for _, c := range []struct {
		method, mount, escaped string
		p                      auth.Principal
		name                   string
		ok                     bool
	}{
		{"GET", m, "/", before, SessionCookieName, true},
		{"GET", m, "/", after, "", false},                              // ★ 탑재 뒤 세션은 옛 판이 구운 것일 수 없다 - 남이 심은 것을 고정하지 않는다
		{"GET", m, "/", auth.Principal{Kind: auth.KindWeb}, "", false}, // 만료 시각을 모르면 안 옮긴다
		{"GET", m, "/", shared, LoginCookieName, true},
		{"GET", m, "/", auth.Principal{Kind: auth.KindShared, Bearer: true}, "", false}, // 머리로 온 FD_TOKEN 은 쿠키가 아니다
		{"GET", m, "/", auth.Principal{Kind: auth.KindDevice, Bearer: true}, "", false},
		{"GET", m, "/", auth.Principal{Kind: auth.KindAnonymous}, "", false},
		{"GET", "", "/", before, "", false},     // 탑재 밖 - 구우면 Path=/ 에 앉는다
		{"GET", m, "/admin", before, "", false}, // 보드 뿌리만
		{"HEAD", m, "/", before, "", false},
		{"POST", m, "/", before, "", false},
	} {
		name, ok := JudgeCookieRescope(c.method, c.mount, c.escaped, c.p, since)
		if name != c.name || ok != c.ok {
			t.Errorf("JudgeCookieRescope(%s %q %q %s %v) = %q, %v - %q, %v 여야 한다", c.method, c.mount, c.escaped, c.p.Kind, c.p.ExpiresAt, name, ok, c.name, c.ok)
		}
	}
}

// resolve 는 문서 경로 doc 에서 Location 을 브라우저처럼 푼 경로 · 질의다. 스킴 · 호스트 · 포트가 문서와 같아야 한다 - 상대 주소가 다른
// 출처로 새면(`//evil` · 절대 주소) 경로가 같아도 빨갛다.
func resolve(t *testing.T, doc, loc string) string {
	t.Helper()
	const origin = "http://example.com:8080"
	base, _ := url.Parse(origin + doc)
	ref, err := url.Parse(loc)
	if err != nil {
		t.Fatalf("Location %q: %v", loc, err)
	}
	u := base.ResolveReference(ref)
	if u.Scheme+"://"+u.Host != origin {
		t.Fatalf("Location %q 가 문서 %s 에서 다른 출처 %s://%s 로 간다", loc, doc, u.Scheme, u.Host)
	}
	return u.RequestURI()
}

// assertNoMountKey 는 응답의 머리 · 본문 어디에도 탑재 꼬리가 없다는 것이다.
func assertNoMountKey(t *testing.T, w *httptest.ResponseRecorder, what string) {
	t.Helper()
	for k, vs := range w.Header() {
		for _, v := range vs {
			if strings.Contains(v, testMountKey) {
				t.Errorf("%s 의 %s 머리에 탑재 꼬리가 실렸다: %q", what, k, v)
			}
		}
	}
	if strings.Contains(w.Body.String(), testMountKey) {
		t.Errorf("%s 의 본문에 탑재 꼬리가 실렸다", what)
	}
}

// TestAuthenticatedUnmountedPagesRedirectIntoTheMount 는 탑재 밖의 화면 페이지 · 첨부 링크가 **인증된** 요청(옛 Path=/ 쿠키)이면 탑재 안의
// 같은 자리(질의 그대로)로 303 이고, 그 응답에 쿠키가 없다는 것이다. 바깥 경로 접두 뒤에서도 상대 주소라 접두 안에 착지한다(같은 출처 -
// resolve 가 잰다).
func TestAuthenticatedUnmountedPagesRedirectIntoTheMount(t *testing.T) {
	h := NewServer(nil, Options{Token: "s3cret"})
	att := "/att/" + strings.Repeat("c", 64)
	for _, c := range []struct{ method, doc, want string }{
		{"GET", "/?project=Kweiza&card=x", testMount + "/?project=Kweiza&card=x"},
		{"HEAD", "/", testMount + "/"},
		{"GET", AdminPath, testMount + AdminPath},
		{"GET", DeviceVerifyPath + "?code=ABCD-EFGH", testMount + DeviceVerifyPath + "?code=ABCD-EFGH"},
		{"GET", screen.DashboardPath, testMount + screen.DashboardPath},
		{"GET", screen.BoardBookmarkPath + "?project=p&item=c", testMount + screen.BoardBookmarkPath + "?project=p&item=c"},
		{"GET", "/projects/a%2Fb/subprojects", testMount + "/projects/a%2Fb/subprojects"},
		{"GET", att, testMount + att},
		{"GET", testMount, testMount + "/"},
	} {
		for _, prefix := range []string{"", "/pre"} {
			req := httptest.NewRequest(c.method, c.doc, nil)
			req.RemoteAddr = "203.0.113.9:1"
			req.Header.Set("Accept", "text/html")
			req.AddCookie(&http.Cookie{Name: LoginCookieName, Value: "s3cret"})
			rec := httptest.NewRecorder()
			h.ServeHTTP(rec, req)
			if rec.Code != http.StatusSeeOther {
				t.Fatalf("%s %s = %d - 탑재 안으로 303 이어야 한다", c.method, c.doc, rec.Code)
			}
			if got := resolve(t, prefix+c.doc, rec.Header().Get("Location")); got != prefix+c.want {
				t.Errorf("%s %s[%s] 303 이 %s 로 간다 - %s 여야 한다", c.method, c.doc, prefix, got, prefix+c.want)
			}
			if sc := rec.Header().Values("Set-Cookie"); len(sc) != 0 {
				t.Errorf("%s %s 리다이렉트가 쿠키를 실었다: %v", c.method, c.doc, sc)
			}
			if cc := rec.Header().Get("Cache-Control"); cc != "no-store" {
				t.Errorf("%s %s 리다이렉트의 Cache-Control 이 %q 다 - 공유 캐시가 이름을 남에게 재생하지 않게 no-store", c.method, c.doc, cc)
			}
		}
	}
	// 탑재 안의 같은 자리는 보내지 않는다(옛 쿠키로 인증된 보드).
	rec := httptest.NewRecorder()
	req := httptest.NewRequest("GET", testMount+"/", nil)
	req.RemoteAddr = "203.0.113.9:1"
	req.AddCookie(&http.Cookie{Name: LoginCookieName, Value: "s3cret"})
	h.ServeHTTP(rec, req)
	if rec.Code == http.StatusSeeOther {
		t.Fatalf("탑재 안의 보드가 다시 303 이다: %s", rec.Header().Get("Location"))
	}
	// Bearer 의 직접 첨부 내려받기는 탑재로 안 보낸다(그 자리에서 답한다).
	rec = httptest.NewRecorder()
	req = httptest.NewRequest("GET", att, nil)
	req.RemoteAddr = "203.0.113.9:1"
	req.Header.Set("Authorization", "Bearer s3cret")
	h.ServeHTTP(rec, req)
	if rec.Code == http.StatusSeeOther {
		t.Fatalf("Bearer 첨부 내려받기가 303 이다: %s", rec.Header().Get("Location"))
	}
}

// TestUnauthenticatedRequestersNeverLearnTheMount 는 자격증명 없는 요청자(같은 호스트의 다른 서버 · 그 페이지의 fetch)가 탑재 밖의 어떤
// 자리를 불러도 응답의 머리(Location 포함) · 본문 어디에서도 탑재 이름을 못 얻는다는 것이다. 화면을 읽는 요청자에게는 이름 없는 안내
// (screen.Landing)가 가고, 그 안내의 넘어갈 자리는 이름 자리(screen.LandingSlot)다.
func TestUnauthenticatedRequestersNeverLearnTheMount(t *testing.T) {
	for _, mode := range []auth.Mode{auth.ModeTransition, auth.ModeAccounts} {
		e := newEnv(t, func(o *Options) { o.Token = sharedToken; o.AuthMode = mode; o.Screens = viewScreens() })
		att := "/att/" + strings.Repeat("d", 64)
		for _, c := range []struct {
			method, path, accept, landing string
			post                          bool
		}{
			{"GET", "/?project=x", "text/html", "/?project=x", false},
			{"HEAD", "/", "text/html", "", false},
			{"GET", DeviceVerifyPath, "text/html", DeviceVerifyPath, false},
			{"GET", AdminPath, "text/html", AdminPath, false},
			{"GET", screen.DashboardPath, "text/html", screen.DashboardPath, false},
			{"GET", att, "text/html", att, false},
			{"POST", "/login", "text/html", "/", false},
			{"POST", "/logout", "text/html", "/logout", true},
			{"GET", "/login", "text/html", "", false},
			{"GET", "/", "application/json", "", false},
			{"GET", "/api/v1/whoami", "application/json", "", false},
			{"GET", "/healthz", "application/json", "", false},
			{"GET", "/fd-80", "text/html", "", false},
			{"GET", "/fd-80/", "text/html", "", false},
			{"GET", InvitePathPrefix + "fdi_" + strings.Repeat("x", 40), "text/html", "", false},
			{"GET", ResetPathPrefix + "fdr_" + strings.Repeat("x", 40), "text/html", "", false},
			{"GET", "/ui/board.json", "text/html", "", false},
			{"GET", "/events", "text/event-stream", "", false},
		} {
			var body string
			if c.method == "POST" {
				body = "token=nope"
			}
			req := httptest.NewRequest(c.method, c.path, strings.NewReader(body))
			req.RemoteAddr = "203.0.113.9:1" // 루프백이 아니다 - 무인증 단계의 루프백 통과를 받지 않는다
			req.Header.Set("Accept", c.accept)
			req.Header.Set("Origin", "http://example.com")
			req.Header.Set("Sec-Fetch-Site", "same-origin")
			if c.method == "POST" {
				req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
			}
			w := httptest.NewRecorder()
			e.h.ServeHTTP(w, req)
			what := string(mode) + " " + c.method + " " + c.path
			assertNoMountKey(t, w, what)
			if w.Code == http.StatusSeeOther {
				if loc := w.Header().Get("Location"); strings.Contains(loc, "fd-80") {
					t.Errorf("%s 가 탑재 쪽으로 303 이다: %q", what, loc)
				}
			}
			if c.landing == "" {
				continue
			}
			v := view[screen.Landing](t, w)
			if got := resolve(t, c.path, v.Target); got != "/"+screen.LandingSlot+c.landing || v.Post != c.post {
				t.Errorf("%s 의 안내가 %q(POST %v) 로 넘어간다 - /%s%s(POST %v) 여야 한다", what, got, v.Post, screen.LandingSlot, c.landing, c.post)
			}
			if cc := w.Header().Get("Cache-Control"); cc != "no-store" {
				t.Errorf("%s 의 안내 Cache-Control %q", what, cc)
			}
		}
	}
}

// TestMountedResponsesSendNoReferrerCrossOrigin 은 탑재 응답이 Referrer-Policy 로 다른 출처(같은 호스트 다른 포트의 미리보기 틀 · 링크 · 그림)에
// 경로(탑재 이름)를 안 싣는다는 것이다: 보드 · 데이터 · 401 폼은 same-origin, 비밀 경로 화면은 더 좁은 strict-origin(출처만).
func TestMountedResponsesSendNoReferrerCrossOrigin(t *testing.T) {
	e := newAccountEnv(t)
	for path, want := range map[string]string{
		"/":                    mountReferrerPolicy,
		"/ui/projects.json":    mountReferrerPolicy,
		AdminPath:              "strict-origin",
		InvitePathPrefix + "x": "strict-origin",
	} {
		w := e.page(path, e.adminCookie)
		if got := w.Header().Get("Referrer-Policy"); got != want {
			t.Errorf("탑재 %s 의 Referrer-Policy 가 %q 다 - %q 여야 한다", path, got, want)
		}
	}
	// 로그인 폼은 계정 화면이라 strict-origin(출처만)으로 덮인다 - 그것도 경로를 안 싣는다.
	if w := e.page("/", ""); w.Code != http.StatusUnauthorized || w.Header().Get("Referrer-Policy") != "strict-origin" {
		t.Errorf("탑재 로그인 폼 %d Referrer-Policy %q", w.Code, w.Header().Get("Referrer-Policy"))
	}
	if mountReferrerPolicy != "same-origin" {
		t.Fatalf("탑재 Referrer-Policy 가 %q 다 - 다른 출처로 경로도 출처도 안 싣는 same-origin 이어야 한다(no-referrer 는 같은 출처 폼의 Origin 을 null 로 만든다)", mountReferrerPolicy)
	}
}

// TestWhoAmIGivesTheBoardToAuthenticatedCallersOnly 는 탑재 이름을 얻는 인증된 길이다: whoami 가 이 Host 의 탑재 이름을 싣고, 자격증명 없는
// whoami 는 401 이며 이름이 없다.
func TestWhoAmIGivesTheBoardToAuthenticatedCallersOnly(t *testing.T) {
	e := newAccountEnv(t)
	w := e.do(http.MethodGet, "/api/v1/whoami", nil, bearer(sharedToken), withRemote("203.0.113.9:1"))
	if w.Code == http.StatusOK {
		t.Fatalf("계정 단계의 FD_TOKEN whoami 가 통과했다 - 부트스트랩 전용이어야 한다")
	}
	assertNoMountKey(t, w, "부트스트랩 토큰 whoami")
	tok := e.device("m-1", e.accountID("admin"))
	w = e.do(http.MethodGet, "/api/v1/whoami", nil, bearer(tok), withRemote("203.0.113.9:1"))
	if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), `"board":"`+testMountName+`"`) {
		t.Fatalf("기기 토큰 whoami %d %s - board 에 %s 가 있어야 한다", w.Code, w.Body.String(), testMountName)
	}
	w = e.do(http.MethodGet, "/api/v1/whoami", nil, withRemote("203.0.113.9:1"))
	if w.Code != http.StatusUnauthorized {
		t.Fatalf("자격증명 없는 whoami %d", w.Code)
	}
	assertNoMountKey(t, w, "자격증명 없는 whoami")

	// 전환 단계의 FD_TOKEN(계정 없는 주체)도 같은 칸을 받는다.
	h := NewServer(nil, Options{Token: "s3cret"})
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/api/v1/whoami", nil)
	req.Header.Set("Authorization", "Bearer s3cret")
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"board":"`+testMountName+`"`) {
		t.Fatalf("전환 단계 FD_TOKEN whoami %d %s - board 에 %s 가 있어야 한다", rec.Code, rec.Body.String(), testMountName)
	}
}

// TestCookiesLandOnTheMountPathOnly 는 브라우저 쿠키 단지(cookiejar - 브라우저처럼 포트를 가리지 않는다)로 「다른 포트 · 다른 경로에 쿠키가
// 실리나」를 잰다: 탑재에서 로그인한 쿠키는 탑재 아래에만 실리고, 같은 호스트의 뿌리 · 다른 경로 · 꼬리 없는 포트 이름(= 다른 포트의
// 미리보기 서버가 짐작해 부를 수 있는 자리)에는 안 실린다. 바깥 경로 접두 뒤에서도 그 접두 안의 탑재에 묶인다.
func TestCookiesLandOnTheMountPathOnly(t *testing.T) {
	h := NewServer(nil, Options{Token: "s3cret"})
	for _, prefix := range []string{"", "/pre"} {
		jar, err := cookiejar.New(nil)
		if err != nil {
			t.Fatal(err)
		}
		loginAt, _ := url.Parse("http://example.com" + prefix + testMount + "/login")
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, loginPost(t, testMount+"/login", url.Values{"token": {"s3cret"}}))
		if rec.Code != http.StatusSeeOther {
			t.Fatalf("로그인 %d", rec.Code)
		}
		jar.SetCookies(loginAt, rec.Result().Cookies())
		for path, want := range map[string]bool{
			prefix + testMount + "/":              true,
			prefix + testMount + "/ui/board.json": true,
			prefix + testMount + "/events":        true,
			prefix + testMount + "/att/abc":       true,
			"/":                                   false,
			"/index.html":                         false,
			"/api/x":                              false,
			"/fd-80/":                             false, // 포트만으로 짐작한 이름
			"/fd-80":                              false,
			testMount + "0/":                      false,
			prefix + "/":                          false,
			prefix + "/" + MountName("example.com:5173", "http", testMountKey) + "/": false, // 다른 포트 fd 서버의 탑재
		} {
			u, _ := url.Parse("http://example.com:5173" + path) // 다른 포트 - 단지는 포트를 안 본다
			got := false
			for _, c := range jar.Cookies(u) {
				if c.Name == LoginCookieName && c.Value == "s3cret" {
					got = true
				}
			}
			if got != want {
				t.Errorf("[%s] %s 에 로그인 쿠키가 실림 = %v - %v 여야 한다", prefix, path, got, want)
			}
		}
	}
}

// TestUnmountedLoginBakesNothingAndKeepsTheCode 는 탑재 밖(갱신 전에 연 탭)의 로그인 제출이 자격증명을 보기 전에 이름 없는 안내(401)이고,
// 쿠키를 굽지 않으며, 한 번짜리 로그인 코드를 쓰지 않는다는 것이다 - 그 코드는 탑재 안에서 그대로 통한다.
func TestUnmountedLoginBakesNothingAndKeepsTheCode(t *testing.T) {
	e := newEnv(t, func(o *Options) { o.Token = sharedToken; o.AuthMode = auth.ModeAccounts; o.Screens = viewScreens() })
	g := e.bootstrapOn("admin")
	rec := httptest.NewRecorder()
	req := loginPost(t, "/login", url.Values{"token": {g.LoginCode}, "next": {"/"}})
	req.Header.Set("Accept", "text/html")
	e.h.ServeHTTP(rec, req)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("탑재 밖 로그인 = %d %q - 이름 없는 안내(401)여야 한다", rec.Code, rec.Header().Get("Location"))
	}
	view[screen.Landing](t, rec)
	assertNoMountKey(t, rec, "탑재 밖 로그인")
	if sc := rec.Header().Values("Set-Cookie"); len(sc) != 0 {
		t.Fatalf("탑재 밖 로그인이 쿠키를 실었다: %v", sc)
	}
	if e.exchange(g.LoginCode) == "" { // exchange 는 탑재 안에서 바꾸고 세션 쿠키를 잰다
		t.Fatal("로그인 코드가 탑재 밖 제출에 쓰였다")
	}
}

// TestBoardRootRescopesTheLegacyCookie 는 옮기기다: 탑재 보드 뿌리를 옛(Path=/) 세션 쿠키로 열면 같은 값을 탑재 범위(Path 없음)로 굽고
// Path=/ 것을 지운다 - 그 세션이 탑재 꼬리가 서기 **전에** 구운 것일 때만. 머리(Bearer)로 온 요청 · 탑재 안의 다른 화면은 쿠키를 안 건드린다.
func TestBoardRootRescopesTheLegacyCookie(t *testing.T) {
	future := store.BoardMountKey{Key: testMountKey, Since: time.Now().Add(time.Hour)} // 지금 연 세션은 꼬리보다 먼저다(옛 판이 구운 것)
	e := newEnv(t, func(o *Options) { o.Token = sharedToken; o.AuthMode = auth.ModeAccounts; o.Mount = future })
	cookie := e.exchange(e.bootstrapOn("admin").LoginCode)
	w := e.do(http.MethodGet, testMount+"/", nil, withCookie(SessionCookieName, cookie), withHeader("Accept", "text/html"))
	if w.Code == http.StatusUnauthorized || w.Code == http.StatusSeeOther {
		t.Fatalf("옛 쿠키로 연 탑재 보드 %d", w.Code)
	}
	var scoped, dropped bool
	for _, c := range w.Result().Cookies() {
		switch {
		case c.Name == SessionCookieName && c.Value == cookie && c.Path == "" && c.MaxAge == cookieMaxAge(SessionCookieName) && c.HttpOnly:
			scoped = true
		case c.Name == SessionCookieName && c.Value == "" && c.Path == "/" && c.MaxAge < 0:
			dropped = true
		default:
			t.Errorf("뜻밖의 쿠키 %+v", c)
		}
	}
	if !scoped || !dropped {
		t.Fatalf("옮기기가 탑재 범위로 굽기(%v) · Path=/ 지우기(%v)를 둘 다 해야 한다: %v", scoped, dropped, w.Header().Values("Set-Cookie"))
	}
	if cc := w.Header().Get("Cache-Control"); cc != "no-store" {
		t.Errorf("쿠키를 실은 보드 응답의 Cache-Control 이 %q 다", cc)
	}
	for _, other := range []*httptest.ResponseRecorder{
		e.do(http.MethodGet, testMount+AdminPath, nil, withCookie(SessionCookieName, cookie), withHeader("Accept", "text/html")),
		e.do(http.MethodGet, testMount+"/ui/projects.json", nil, withCookie(SessionCookieName, cookie)),
	} {
		if sc := other.Header().Values("Set-Cookie"); len(sc) != 0 {
			t.Errorf("보드 뿌리 밖이 쿠키를 건드렸다: %v", sc)
		}
	}
}

// TestBoardRootDoesNotFixateASessionIssuedAfterTheMount 는 세션 고정 막기다: 같은 호스트의 다른 서버가 Path=/ 로 심은 세션(탑재 꼬리가 선
// 뒤에 연 것)은 탑재 보드를 열어도 탑재 범위로 옮겨 굽지 않는다.
func TestBoardRootDoesNotFixateASessionIssuedAfterTheMount(t *testing.T) {
	past := store.BoardMountKey{Key: testMountKey, Since: time.Now().Add(-time.Hour)}
	e := newEnv(t, func(o *Options) { o.Token = sharedToken; o.AuthMode = auth.ModeAccounts; o.Mount = past })
	planted := e.exchange(e.bootstrapOn("admin").LoginCode)
	w := e.do(http.MethodGet, testMount+"/", nil, withCookie(SessionCookieName, planted), withHeader("Accept", "text/html"))
	if w.Code == http.StatusUnauthorized {
		t.Fatalf("탑재 보드 %d", w.Code)
	}
	if sc := w.Header().Values("Set-Cookie"); len(sc) != 0 {
		t.Fatalf("꼬리가 선 뒤에 연 세션을 옮겨 구웠다(세션 고정): %v", sc)
	}
}

// TestConflictingCookiesAreRefusedNotPicked 는 같은 이름의 로그인 쿠키가 값이 다르게 둘 오면(탑재 것 + 남이 Path=/ 로 심은 것) 순서로 하나를
// 고르지 않고 401(다시 로그인)이며 옮겨 굽지도 않는다는 것이다. 값이 같은 두 벌은 하나로 본다.
func TestConflictingCookiesAreRefusedNotPicked(t *testing.T) {
	future := store.BoardMountKey{Key: testMountKey, Since: time.Now().Add(time.Hour)}
	e := newEnv(t, func(o *Options) {
		o.Token = sharedToken
		o.AuthMode = auth.ModeAccounts
		o.Mount = future
		o.Screens = viewScreens()
	})
	g := e.bootstrapOn("admin")
	mine := e.exchange(g.LoginCode)
	e.member("theirs")
	theirs := e.rawSession("theirs") // 같은 호스트의 다른 서버를 쥔 사람의 계정 세션
	_ = g
	for _, path := range []string{"/", "/ui/projects.json", AdminPath} {
		w := e.do(http.MethodGet, testMount+path, nil, withCookie(SessionCookieName, mine), withCookie(SessionCookieName, theirs),
			withHeader("Accept", "text/html"))
		if w.Code != http.StatusUnauthorized {
			t.Fatalf("값이 다른 두 세션 쿠키로 %s = %d - 401 이어야 한다", path, w.Code)
		}
		if v := view[screen.Login](t, w); v.Error != auth.CookieConflictReason {
			t.Errorf("%s 의 거절 사유 %q", path, v.Error)
		}
		if sc := w.Header().Values("Set-Cookie"); len(sc) != 0 {
			t.Errorf("%s 의 거절이 쿠키를 실었다: %v", path, sc)
		}
	}
	// 세션 하나 + 옛 FD_TOKEN 쿠키 둘(값이 다르다)도 거절이다 - 이름마다 잰다.
	if w := e.do(http.MethodGet, testMount+"/", nil, withCookie(SessionCookieName, mine), withCookie(LoginCookieName, "a"),
		withCookie(LoginCookieName, "b")); w.Code != http.StatusUnauthorized {
		t.Fatalf("값이 다른 두 옛 쿠키 %d", w.Code)
	}
	if w := e.do(http.MethodGet, testMount+"/", nil, withCookie(SessionCookieName, mine), withCookie(SessionCookieName, mine),
		withHeader("Accept", "text/html")); w.Code == http.StatusUnauthorized {
		t.Fatalf("값이 같은 두 벌을 거절했다")
	}
}

// TestLogoutEndsEverySessionAndOldTabsContinueInsideTheMount 는 로그아웃이 그 요청에 실린 세션을 값마다 모두 끝내고, 탑재 밖(갱신 전 탭)의
// 로그아웃은 옛 세션을 끝낸 뒤 탑재 안의 로그아웃으로 잇는 안내(POST)를 낸다는 것이다 - 그 안내에도 탑재 이름은 없다.
func TestLogoutEndsEverySessionAndOldTabsContinueInsideTheMount(t *testing.T) {
	e := newEnv(t, func(o *Options) { o.Token = sharedToken; o.AuthMode = auth.ModeAccounts; o.Screens = viewScreens() })
	g := e.bootstrapOn("admin")
	a := e.exchange(g.LoginCode)
	e.member("m2")
	b := e.rawSession("m2")
	alive := func(c string) bool {
		return e.do(http.MethodGet, testMount+"/ui/projects.json", nil, withCookie(SessionCookieName, c)).Code != http.StatusUnauthorized
	}
	// 탑재 밖의 옛 탭: 실린 옛 세션(b)만 이 요청에서 끝낼 수 있다 - 탑재 세션(a)은 안내가 잇는 탑재 안 로그아웃이 끝낸다.
	req := loginPost(t, "/logout", url.Values{})
	req.Header.Set("Accept", "text/html")
	req.AddCookie(&http.Cookie{Name: SessionCookieName, Value: b})
	rec := httptest.NewRecorder()
	e.h.ServeHTTP(rec, req)
	v := view[screen.Landing](t, rec)
	if !v.Post || resolve(t, "/logout", v.Target) != "/"+screen.LandingSlot+"/logout" {
		t.Fatalf("탑재 밖 로그아웃의 안내 %+v - 탑재 안 /logout 으로 POST 해야 한다", v)
	}
	assertNoMountKey(t, rec, "탑재 밖 로그아웃")
	if alive(b) || !alive(a) {
		t.Fatalf("탑재 밖 로그아웃 뒤 옛 세션 살아 있음=%v · 탑재 세션 살아 있음=%v - 옛 것만 끝나야 한다", alive(b), alive(a))
	}
	// 탑재 안: 같은 이름이 값이 다르게 둘이면 둘 다 끝낸다.
	c := e.rawSession("m2")
	req = loginPost(t, testMount+"/logout", url.Values{})
	req.AddCookie(&http.Cookie{Name: SessionCookieName, Value: a})
	req.AddCookie(&http.Cookie{Name: SessionCookieName, Value: c})
	rec = httptest.NewRecorder()
	e.h.ServeHTTP(rec, req)
	if rec.Code != http.StatusSeeOther {
		t.Fatalf("탑재 로그아웃 %d", rec.Code)
	}
	if alive(a) || alive(c) {
		t.Fatalf("탑재 로그아웃 뒤 살아 있음 a=%v c=%v - 실린 세션을 모두 끝내야 한다", alive(a), alive(c))
	}
}

// TestLinkFormsSubmitIntoTheMount 는 초대 · 재설정 화면의 폼이 탑재 안의 한 마디 경로를 가리키고(탑재 밖에서 연 링크도), 쿠키를 굽지 못하는
// 자리(경로에 토큰을 실은 옛 꼴 · 탑재 밖)로 온 제출은 링크를 쓰지 않고 폼을 다시 그린다는 것이다. 못 쓰는 링크의 화면에는 탑재 이름이 없다.
func TestLinkFormsSubmitIntoTheMount(t *testing.T) {
	e := newAccountEnv(t)
	token := e.invite(auth.RoleMember)
	for _, doc := range []string{InvitePathPrefix + token, testMount + InvitePathPrefix + token} {
		v := view[screen.Signup](t, e.do(http.MethodGet, doc, nil, withHeader("Accept", "text/html")))
		if got := resolve(t, doc, v.Action); got != testMount+invitePostPath {
			t.Errorf("%s 의 폼이 %s 로 간다 - %s 여야 한다", doc, got, testMount+invitePostPath)
		}
		if v.Token != token {
			t.Errorf("%s 의 숨은 칸 토큰이 %q 다", doc, v.Token)
		}
	}
	for _, bad := range []string{InvitePathPrefix + "fdi_" + strings.Repeat("z", 40), ResetPathPrefix + "fdr_" + strings.Repeat("z", 40)} {
		assertNoMountKey(t, e.do(http.MethodGet, bad, nil, withHeader("Accept", "text/html"), withRemote("203.0.113.9:1")), "못 쓰는 링크 "+bad)
	}
	form := url.Values{"token": {token}, "login": {"park"}, "password": {"correct horse battery"}, "password2": {"correct horse battery"}}
	for _, path := range []string{testMount + InvitePathPrefix + token, InvitePathPrefix + token, invitePostPath} {
		w := e.screenForm(path, form, withHeader("Accept", "text/html"))
		if w.Code != http.StatusConflict {
			t.Fatalf("쿠키를 못 굽는 자리 %s 의 가입 = %d - 409 로 폼을 다시 그려야 한다: %s", path, w.Code, w.Body.String())
		}
		if v := view[screen.Signup](t, w); v.Error != linkResubmit || resolve(t, path, v.Action) != testMount+invitePostPath {
			t.Errorf("%s 의 다시 그린 폼 %+v", path, v)
		}
		if sc := w.Header().Values("Set-Cookie"); len(sc) != 0 {
			t.Errorf("%s 가 쿠키를 실었다: %v", path, sc)
		}
		assertSecretHeaders(t, w, path+" 의 다시 그린 폼")
	}
	if n := e.rawCell("SELECT count(*) FROM account WHERE login = 'park'"); n != "0" {
		t.Fatalf("쿠키를 못 굽는 자리의 제출이 계정을 만들었다(%s)", n)
	}
	cookie, _ := e.signup(token, "park", "") // 초대는 그대로 쓸 수 있다
	if cookie == "" {
		t.Fatal("다시 그린 폼 뒤 가입이 쿠키를 안 구웠다")
	}

	// 재설정도 같다: 쿠키를 못 굽는 자리의 제출은 링크를 쓰지 않고(행이 남는다) 폼을 탑재 안으로 다시 그린다.
	w := e.form(adminResetLinkPath, url.Values{"id": {e.accountID("park")}}, e.adminCookie)
	reset := secretOf(t, view[screen.Result](t, w), string(auth.ResetToken))
	pw := url.Values{"token": {reset}, "password": {"new horse battery"}, "password2": {"new horse battery"}}
	for _, path := range []string{testMount + ResetPathPrefix + reset, ResetPathPrefix + reset, resetPostPath} {
		w := e.screenForm(path, pw, withHeader("Accept", "text/html"))
		if w.Code != http.StatusConflict {
			t.Fatalf("쿠키를 못 굽는 자리 %s 의 암호 정하기 = %d - 409 여야 한다", path, w.Code)
		}
		if v := view[screen.Reset](t, w); v.Error != linkResubmit || resolve(t, path, v.Action) != testMount+resetPostPath || v.Token != reset {
			t.Errorf("%s 의 다시 그린 폼 %+v", path, v)
		}
	}
	if n := e.rawCell("SELECT count(*) FROM password_reset"); n != "1" {
		t.Fatalf("쿠키를 못 굽는 자리의 제출이 재설정 링크를 썼다(%s)", n)
	}
	if w := e.linkForm(resetPostPath, reset, pw); w.Code != http.StatusOK || cookieOf(t, w) == "" {
		t.Fatalf("탑재 안의 암호 정하기 %d", w.Code)
	}
}

// TestNonCanonicalMountedSecretPathsAre404 는 정규화하면 탑재 아래 비밀 경로가 되는 꼴과, 다른 이름 뒤에 이름이 또 붙은 중첩 꼴이 mux 의
// 301(Location 에 토큰) · 401 폼의 next(토큰)가 아니라 404 라는 것이다.
func TestNonCanonicalMountedSecretPathsAre404(t *testing.T) {
	e := newAccountEnv(t)
	tok := e.invite(auth.RoleMember)
	for _, p := range []string{"/x/.." + testMount + InvitePathPrefix + tok, "/" + testMount + InvitePathPrefix + tok,
		testMount + "/x/.." + InvitePathPrefix + tok, "/fd-1/.." + testMount + ResetPathPrefix + "fdr_x",
		"/fd-1-zz" + testMount + InvitePathPrefix + tok, "/fd-1/fd-2" + testMount + InvitePathPrefix + tok,
		testMount + "/fd-1" + InvitePathPrefix + tok} {
		w := e.do(http.MethodGet, p, nil, withHeader("Accept", "text/html"))
		if w.Code != http.StatusNotFound || w.Header().Get("Location") != "" || strings.Contains(w.Body.String(), tok) {
			t.Errorf("%s = %d Location=%q - 404 이고 본문에 토큰이 없어야 한다", p, w.Code, w.Header().Get("Location"))
		}
		assertSecretHeaders(t, w, p)
	}
	for q, want := range map[string]string{
		"/fd-80/invite/x":               "/invite/x",
		"/fd-/x":                        "/x",
		"/fd-80":                        "/fd-80",
		"/invite/x":                     "/invite/x",
		"/xfd-80/a":                     "/xfd-80/a",
		"/fd-1/fd-2/invite/x":           "/invite/x", // 이어진 이름은 모두 걷는다
		"/fd-1/" + testMountName + "/r": "/r",
		"/fd-1/x/fd-2/invite/y":         "/x/fd-2/invite/y", // 이어지지 않은 마디는 그대로
	} {
		if got := dropMountSegment(q); got != want {
			t.Errorf("dropMountSegment(%q) = %q - %q 여야 한다", q, got, want)
		}
	}
}
