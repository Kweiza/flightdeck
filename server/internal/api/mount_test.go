package api

import (
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"github.com/kweiza/flightdeck/internal/auth"
	"github.com/kweiza/flightdeck/internal/screen"
)

// 화면 탑재 경로(mount.go) - 로그인 쿠키가 같은 호스트의 다른 포트로 가지 않게 하는 자리의 시험.

func TestMountName(t *testing.T) {
	for _, c := range []struct{ host, scheme, want string }{
		{"box.example:37430", "https", "fd-37430"},
		{"127.0.0.1:7420", "http", "fd-7420"},
		{"[::1]:7420", "http", "fd-7420"},
		{"box.example", "https", "fd-443"},
		{"box.example", "http", "fd-80"},
		{"[::1]", "http", "fd-80"},
		{"box.example:0", "https", "fd-443"},     // 꼴이 아닌 포트는 스킴 기본
		{"box.example:65536", "http", "fd-80"},   // 범위 밖
		{"box.example:080", "http", "fd-80"},     // 앞자리 0 - 같은 포트의 다른 철자가 다른 이름이 되지 않게
		{"box.example:+80", "http", "fd-80"},     // 부호
		{"box.example:8080", "https", "fd-8080"}, // 스킴은 포트가 없을 때만 본다
		{"", "http", "fd-80"},
	} {
		if got := MountName(c.host, c.scheme); got != c.want {
			t.Errorf("MountName(%q, %q) = %q - %q 여야 한다", c.host, c.scheme, got, c.want)
		}
	}
}

func TestJudgeMount(t *testing.T) {
	for _, c := range []struct {
		escaped, rest string
		mounted       bool
	}{
		{"/fd-80/", "/", true},
		{"/fd-80/login", "/login", true},
		{"/fd-80/projects/a%2Fb/subprojects", "/projects/a%2Fb/subprojects", true},
		{"/fd-80//login", "//login", true},
		{"/fd-80", "", false}, // 끝 / 없음 - 리다이렉트가 받는다
		{"/fd-800/x", "", false},
		{"/fd-8/x", "", false},
		{"/x/fd-80/", "", false},
		{"/", "", false},
	} {
		rest, ok := JudgeMount(c.escaped, "fd-80")
		if rest != c.rest || ok != c.mounted {
			t.Errorf("JudgeMount(%q) = %q, %v - %q, %v 여야 한다", c.escaped, rest, ok, c.rest, c.mounted)
		}
	}
}

func TestJudgeMountRedirect(t *testing.T) {
	const m = "fd-80"
	for _, c := range []struct {
		method, escaped string
		want            bool
	}{
		{"GET", "/", true},
		{"HEAD", "/", true},
		{"GET", screen.DashboardPath, true},
		{"GET", DeviceVerifyPath, true},
		{"GET", AdminPath, true},
		{"GET", "/projects/a%2Fb/subprojects", true},
		{"GET", "/fd-80", true},
		{"POST", "/", false}, // 쓰기는 보내지 않는다(303 이 GET 으로 바꾼다)
		{"POST", AdminPath, false},
		{"GET", "/ui/board.json", false}, // 데이터는 옛 탭이 탑재 밖에서 부른다
		{"GET", "/att/" + strings.Repeat("a", 64), false},
		{"GET", "/events", false},
		{"GET", "/login", false},                   // 자기 303 이 있다(뿌리로 - 거기서 탑재로)
		{"GET", InvitePathPrefix + "fdi_x", false}, // Location 에 토큰을 싣지 않는다
		{"GET", ResetPathPrefix + "fdr_x", false},
		{"GET", "/api/v1/whoami", false},
		{"GET", "/healthz", false},
		{"GET", "/fd-800", false},
	} {
		if got := JudgeMountRedirect(c.method, c.escaped, m); got != c.want {
			t.Errorf("JudgeMountRedirect(%s %s) = %v - %v 여야 한다", c.method, c.escaped, got, c.want)
		}
	}
}

func TestCookieScoped(t *testing.T) {
	for _, c := range []struct {
		mount, escaped string
		want           bool
	}{
		{"fd-80", "/", true},
		{"fd-80", "/login", true},
		{"fd-80", "/invite", true},
		{"fd-80", "/a%2Fb", true},         // 이스케이프된 / 는 브라우저에게 마디가 아니다
		{"", "/login", false},             // 탑재 밖 - default-path 가 바깥 접두(흔히 /)다
		{"fd-80", "/invite/fdi_x", false}, // 두 마디 - default-path 가 …/invite 다
		{"fd-80", "//login", false},
		{"fd-80", "/ui/board.json", false},
		{"fd-80", "", false},
	} {
		if got := cookieScoped(c.mount, c.escaped); got != c.want {
			t.Errorf("cookieScoped(%q, %q) = %v - %v 여야 한다", c.mount, c.escaped, got, c.want)
		}
	}
}

func TestJudgeCookieRescope(t *testing.T) {
	web := auth.Principal{Kind: auth.KindWeb}
	shared := auth.Principal{Kind: auth.KindShared}
	for _, c := range []struct {
		method, mount, escaped string
		p                      auth.Principal
		name                   string
		ok                     bool
	}{
		{"GET", "fd-80", "/", web, SessionCookieName, true},
		{"GET", "fd-80", "/", shared, LoginCookieName, true},
		{"GET", "fd-80", "/", auth.Principal{Kind: auth.KindShared, Bearer: true}, "", false}, // 머리로 온 FD_TOKEN 은 쿠키가 아니다
		{"GET", "fd-80", "/", auth.Principal{Kind: auth.KindDevice, Bearer: true}, "", false},
		{"GET", "fd-80", "/", auth.Principal{Kind: auth.KindAnonymous}, "", false},
		{"GET", "", "/", web, "", false},           // 탑재 밖 - 구우면 Path=/ 에 앉는다
		{"GET", "fd-80", "/admin", web, "", false}, // 보드 뿌리만
		{"HEAD", "fd-80", "/", web, "", false},
		{"POST", "fd-80", "/", web, "", false},
	} {
		name, ok := JudgeCookieRescope(c.method, c.mount, c.escaped, c.p)
		if name != c.name || ok != c.ok {
			t.Errorf("JudgeCookieRescope(%s %q %q %s) = %q, %v - %q, %v 여야 한다", c.method, c.mount, c.escaped, c.p.Kind, name, ok, c.name, c.ok)
		}
	}
}

// resolve 는 문서 경로 doc 에서 Location 을 브라우저처럼 푼 경로 · 질의다.
func resolve(t *testing.T, doc, loc string) string {
	t.Helper()
	base, _ := url.Parse("http://example.com" + doc)
	ref, err := url.Parse(loc)
	if err != nil {
		t.Fatalf("Location %q: %v", loc, err)
	}
	u := base.ResolveReference(ref)
	return u.RequestURI()
}

// TestUnmountedPagesRedirectIntoTheMount 는 탑재 밖의 화면 페이지가 로그인 전에도 탑재 안의 같은 자리(질의 그대로)로 303 이고, 그 응답에
// 쿠키가 없다는 것이다. 바깥 경로 접두 뒤에서도 상대 주소라 접두 안에 착지한다.
func TestUnmountedPagesRedirectIntoTheMount(t *testing.T) {
	h := NewServer(nil, Options{Token: "s3cret"})
	for _, c := range []struct{ method, doc, want string }{
		{"GET", "/?project=Kweiza&card=x", testMount + "/?project=Kweiza&card=x"},
		{"HEAD", "/", testMount + "/"},
		{"GET", AdminPath, testMount + AdminPath},
		{"GET", DeviceVerifyPath + "?code=ABCD-EFGH", testMount + DeviceVerifyPath + "?code=ABCD-EFGH"},
		{"GET", screen.DashboardPath, testMount + screen.DashboardPath},
		{"GET", "/projects/a%2Fb/subprojects", testMount + "/projects/a%2Fb/subprojects"},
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
}

// TestCookiesLandOnTheMountPathOnly 는 브라우저 쿠키 단지(cookiejar - 브라우저처럼 포트를 가리지 않는다)로 「다른 포트 · 다른 경로에 쿠키가
// 실리나」를 잰다: 탑재에서 로그인한 쿠키는 탑재 아래에만 실리고, 같은 호스트의 뿌리 · 다른 경로(= 다른 포트의 미리보기 서버가 받는
// 요청)에는 안 실린다. 바깥 경로 접두 뒤에서도 그 접두 안의 탑재에 묶인다.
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
			testMount + "0/":                      false, // fd-800 은 fd-80 아래가 아니다
			prefix + "/":                          false,
			prefix + "/" + MountName("example.com:5173", "http") + "/": false, // 다른 포트 fd 서버의 탑재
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

// TestUnmountedLoginBakesNothingAndKeepsTheCode 는 탑재 밖(갱신 전에 연 탭)의 로그인 제출이 자격증명을 보기 전에 탑재 안으로 303 이고,
// 쿠키를 굽지 않으며, 한 번짜리 로그인 코드를 쓰지 않는다는 것이다 - 그 코드는 탑재 안에서 그대로 통한다.
func TestUnmountedLoginBakesNothingAndKeepsTheCode(t *testing.T) {
	e := newEnv(t, func(o *Options) { o.Token = sharedToken; o.AuthMode = auth.ModeAccounts })
	g := e.bootstrapOn("admin")
	rec := httptest.NewRecorder()
	e.h.ServeHTTP(rec, loginPost(t, "/login", url.Values{"token": {g.LoginCode}, "next": {"/"}}))
	if rec.Code != http.StatusSeeOther || resolve(t, "/login", rec.Header().Get("Location")) != testMount+"/" {
		t.Fatalf("탑재 밖 로그인 = %d %q - 탑재 보드로 303 이어야 한다", rec.Code, rec.Header().Get("Location"))
	}
	if sc := rec.Header().Values("Set-Cookie"); len(sc) != 0 {
		t.Fatalf("탑재 밖 로그인이 쿠키를 실었다: %v", sc)
	}
	if e.exchange(g.LoginCode) == "" { // exchange 는 탑재 안에서 바꾸고 세션 쿠키를 잰다
		t.Fatal("로그인 코드가 탑재 밖 제출에 쓰였다")
	}
}

// TestBoardRootRescopesTheLegacyCookie 는 옮기기다: 탑재 보드 뿌리를 옛(Path=/) 세션 쿠키로 열면 같은 값을 탑재 범위(Path 없음)로 굽고
// Path=/ 것을 지운다. 머리(Bearer)로 온 요청 · 탑재 안의 다른 화면은 쿠키를 안 건드린다.
func TestBoardRootRescopesTheLegacyCookie(t *testing.T) {
	e := newEnv(t, func(o *Options) { o.Token = sharedToken; o.AuthMode = auth.ModeAccounts })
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

// TestLinkFormsSubmitIntoTheMount 는 초대 · 재설정 화면의 폼이 탑재 안의 한 마디 경로를 가리키고(탑재 밖에서 연 링크도), 쿠키를 굽지 못하는
// 자리(경로에 토큰을 실은 옛 꼴 · 탑재 밖)로 온 제출은 링크를 쓰지 않고 폼을 다시 그린다는 것이다.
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

// TestNonCanonicalMountedSecretPathsAre404 는 정규화하면 탑재 아래 비밀 경로가 되는 꼴이 mux 의 301(Location 에 토큰)이 아니라 404 라는 것이다.
func TestNonCanonicalMountedSecretPathsAre404(t *testing.T) {
	e := newAccountEnv(t)
	tok := e.invite(auth.RoleMember)
	for _, p := range []string{"/x/.." + testMount + InvitePathPrefix + tok, "/" + testMount + InvitePathPrefix + tok,
		testMount + "/x/.." + InvitePathPrefix + tok, "/fd-1/.." + testMount + ResetPathPrefix + "fdr_x"} {
		w := e.do(http.MethodGet, p, nil, withHeader("Accept", "text/html"))
		if w.Code != http.StatusNotFound || w.Header().Get("Location") != "" {
			t.Errorf("%s = %d Location=%q - 404 여야 한다(토큰을 되싣지 않는다)", p, w.Code, w.Header().Get("Location"))
		}
		assertSecretHeaders(t, w, p)
	}
	for q, want := range map[string]string{"/fd-80/invite/x": "/invite/x", "/fd-/x": "/x", "/fd-80": "/fd-80", "/invite/x": "/invite/x", "/xfd-80/a": "/xfd-80/a"} {
		if got := dropMountSegment(q); got != want {
			t.Errorf("dropMountSegment(%q) = %q - %q 여야 한다", q, got, want)
		}
	}
}
