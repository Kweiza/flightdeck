package api

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/kweiza/flightdeck/internal/auth"
	"github.com/kweiza/flightdeck/internal/judge"
	"github.com/kweiza/flightdeck/internal/screen"
)

// 화면 탑재 경로 - 로그인 쿠키가 같은 호스트의 다른 포트로 가지 않게 하는 자리.
//
// ★ 이 파일이 있는 까닭. 쿠키는 포트를 가리지 않는다(RFC 6265 - Domain 도 SameSite 도 `__Host-` 도 포트를 모른다, 실제 브라우저로 잰
// 사실이다). 같은 호스트의 다른 포트에서 도는 미리보기 · 개발 서버는 Path=/ 쿠키를 모든 요청에 받는다. 브라우저가 쿠키를 가르는 축은
// 호스트와 **경로**뿐이다 - 그래서 화면을 탑재 경로 /fd-<포트>-<꼬리>/ 아래에 두고 쿠키를 그 경로로 묶는다.
//
// ★ 꼬리는 설치마다 짐작할 수 없는 값이다(원장의 server_secret - store.BoardMount). 포트만으로는 같은 호스트의 다른 서버(또는 그 페이지의
// fetch · 리다이렉트)가 일부러 그 경로를 부르면 쿠키가 실린다. 그래서 그 이름을 **자격증명 없는 요청자에게 알려 주지 않는다**:
//   - 탑재 밖의 화면 요청은 인증된 요청자(옛 Path=/ 쿠키 · 무인증 단계의 루프백)에게만 303 으로 탑재 안을 알린다(withMountRedirect).
//     자격증명이 없으면 로그인 폼이 아니라 이름 없는 안내(screen.Landing)다 - 로그인 폼은 탑재 안에서만 선다(loginForm).
//   - 사람은 이름을 fd 의 인증된 길(`fd whoami` 의 「보드」, GET /api/v1/whoami 의 board), 북마크, 보드가 이 출처의 localStorage 에
//     적어 둔 값(안내 화면의 스크립트가 쓴다), 유효한 초대 · 재설정 링크의 화면(폼이 탑재 안으로 제출된다)에서 얻는다.
//   - 탑재 응답은 Referrer-Policy: same-origin 이다(withMount) - 미리보기 틀 · 새 탭 링크로 가는 Referer 에 경로가 안 실린다. 접근 로그는
//     벗긴 경로를 적는다(탑재 이름이 로그에 없다).
// 남는 노출: 같은 호스트의 다른 서버는 쿠키를 **심을** 수 있다(Path=/) - 같은 이름이 값이 다르게 둘이면 인증을 거절해 다시 로그인하게
// 하고(auth.Request.CookieConflict), 로그인이 옛 범위의 것을 지운다. 탑재 이름을 아는 사람(그 보드의 사용자)이 일부러 부르는 것은 못 막는다.
//
// ★ 탑재는 맨 바깥 층(withMount)에서 벗긴다. 그 아래의 모든 판정(화면 경로 · 비밀 경로 · 라우트 · 상대 Location)은 지금처럼 탑재 없는
// 경로를 본다 - 경로 접두를 벗기는 리버스 프록시 뒤에 선 것과 같은 꼴이고, 화면은 처음부터 상대 주소로만 지어져 그 꼴에서 맞는다.
//
// ★ 쿠키는 Path 를 빼고 굽는다(cookieScoped). 브라우저는 그때 요청 경로의 디렉터리(RFC 6265 §5.1.4 default-path)를 쓴다 -
// 탑재의 한 마디 경로(/fd-…/login)에서 구우면 그것이 <바깥 접두>/fd-… 다. 서버는 바깥 접두를 모르므로(프록시가 벗긴다) 값을 적어서는
// 못 맞춘다.

// mountPrefix 는 탑재 이름의 머리다. 뒤에 포트와 꼬리가 붙는다(MountName).
const mountPrefix = "fd-"

// MountName 은 이 요청의 화면 탑재 이름(`fd-<포트>-<꼬리>`)이다. 순수 함수다. 포트는 Host 의 포트이고, 없거나 꼴이 아니면 바깥 스킴의
// 기본 포트다(https 443 · http 80). key 는 설치의 꼬리다(Options.Mount). Host 는 요청자가 적는 값이지만 이름의 포트 자리를 고르는 데만
// 쓴다 - 꼬리는 Host 와 무관하므로 남의 Host 를 적어도 꼬리를 모르면 이름을 못 짓는다.
func MountName(host, scheme, key string) string {
	port := "80"
	if scheme == "https" {
		port = "443"
	}
	if _, p, err := net.SplitHostPort(host); err == nil {
		if n, err := strconv.Atoi(p); err == nil && n > 0 && n <= 65535 && strconv.Itoa(n) == p {
			port = p
		}
	}
	return mountPrefix + port + "-" + key
}

// ephemeralMountKey 는 원장 값을 받지 못한 서버(Options.Mount 가 빈 조립 - 시험)의 프로세스마다 새 꼬리다. 이 패키지의 시험만 바꾼다.
var ephemeralMountKey = defaultEphemeralMountKey

// defaultEphemeralMountKey 는 16 바이트 무작위의 16진이다(store.BoardMount 와 같은 꼴).
func defaultEphemeralMountKey() string {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		panic("화면 탑재 꼬리를 만들 무작위를 못 읽었다: " + err.Error())
	}
	return hex.EncodeToString(b[:])
}

// JudgeMount 는 이스케이프된 경로가 탑재 아래인가와, 그렇다면 탑재를 벗긴 경로(이스케이프된 꼴, `/` 로 시작)다. 순수 함수다.
// 탑재 이름만 있고 끝 `/` 가 없는 꼴(`/fd-…`)은 탑재 아래가 아니다 - 그 꼴은 탑재 뿌리로 보내는 리다이렉트(JudgeMountSlash)가 받는다.
func JudgeMount(escaped, mount string) (rest string, mounted bool) {
	rest, ok := strings.CutPrefix(escaped, "/"+mount+"/")
	if !ok {
		return "", false
	}
	return "/" + rest, true
}

type mountKey struct{}

// mountOf 는 이 요청이 탑재로 왔다면 그 이름이다(withMount 가 적는다). 비면 탑재 밖이다.
func mountOf(r *http.Request) string {
	m, _ := r.Context().Value(mountKey{}).(string)
	return m
}

// mountFor 는 이 요청이 고를 탑재 이름이다(탑재로 왔든 아니든). 이름 판정은 MountName 하나다.
func (s *server) mountFor(r *http.Request) string {
	return MountName(r.Host, auth.ExternalScheme(s.opt.TLS, r.TLS != nil, r.Header.Get("X-Forwarded-Proto")), s.opt.Mount.Key)
}

// mountReferrerPolicy 는 탑재 응답의 Referrer-Policy 다. 다른 출처(같은 호스트의 다른 포트 - 미리보기 틀 · 새 탭 링크 · 그림)로 가는
// 요청에 Referer 를 싣지 않는다 - 탑재 이름이 실린 경로가 그 서버로 가지 않게. 같은 출처는 그대로라 폼 · fetch 의 Origin 대조가 안 깨진다
// (no-referrer 는 같은 출처 폼 POST 도 Origin: null 로 만든다). 비밀 경로 화면(secretPageHeaders)은 더 좁은 strict-origin 으로 덮는다 -
// 그것도 경로를 안 싣는다.
const mountReferrerPolicy = "same-origin"

// withMount 는 사슬의 가장 바깥이다. 탑재 아래 요청이면 탑재를 벗긴 URL 로 바꾸고 문맥에 탑재 이름을 적고, 응답에 Referrer-Policy 를
// 단다. 그 밖의 응답은 안 낸다 - 거절 · 리다이렉트는 전송 관문 안쪽의 층이 한다(「모든 경로가 관문을 지난다」).
func (s *server) withMount(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		m := s.mountFor(r)
		rest, ok := JudgeMount(r.URL.EscapedPath(), m)
		if !ok {
			next.ServeHTTP(w, r)
			return
		}
		decoded, err := url.PathUnescape(rest)
		if err != nil {
			// 풀 수 없는 꼴은 탑재로 보지 않는다 - 그대로 넘기면 아래 판정이 그 경로를 모르는 경로로 404 낸다.
			next.ServeHTTP(w, r)
			return
		}
		u := *r.URL
		u.Path, u.RawPath = decoded, ""
		if u.EscapedPath() != rest {
			u.RawPath = rest
		}
		w.Header().Set("Referrer-Policy", mountReferrerPolicy)
		r2 := r.WithContext(context.WithValue(r.Context(), mountKey{}, m))
		r2.URL = &u
		next.ServeHTTP(w, r2)
	})
}

// JudgeMountSlash 는 끝 `/` 없는 탑재 이름(`/fd-…`)의 GET · HEAD 인가다 - 탑재 뿌리로 303. 순수 함수다. 이름을 이미 아는 요청자에게
// 이름을 돌려줄 뿐이라 인증 앞이다(withMountSlash).
func JudgeMountSlash(method, escaped, mount string) bool {
	return (method == http.MethodGet || method == http.MethodHead) && escaped == "/"+mount
}

// withMountSlash 는 JudgeMountSlash 가 참이면 탑재 뿌리로 303 을 낸다. 전송 관문 · 비밀 경로 꼴 판정 안쪽, 시도 한도 · 인증 바깥이다.
func (s *server) withMountSlash(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		esc := r.URL.EscapedPath()
		if mountOf(r) != "" || !JudgeMountSlash(r.Method, esc, s.mountFor(r)) {
			next.ServeHTTP(w, r)
			return
		}
		s.seeMount(w, r, esc+"/")
	})
}

// mountPage 는 사람이 주소 줄 · 북마크 · 링크로 여는 화면 **페이지**인가다(이스케이프된 경로): 보드 뿌리(/), 옛 대시보드, 걷은 로컬 보드의
// 책갈피(/index.html - 알림 글 · 옛 링크), 기기 승인, 관리, 갈래 관리 화면. 순수 함수다. 탑재 밖에서 온 그 요청을 탑재 안으로 보내는
// 두 길(303 - JudgeMountRedirect, 안내 화면의 스크립트 - JudgeLandingTarget)이 이 한 목록을 쓴다.
func mountPage(escaped string) bool {
	path, err := url.PathUnescape(escaped)
	if err != nil {
		return false
	}
	switch path {
	case "/", screen.DashboardPath, screen.BoardBookmarkPath, DeviceVerifyPath, AdminPath:
		return true
	}
	return screen.IsSubprojectsPath(escaped)
}

// attPathPrefix 는 첨부 내려받기(GET /att/{sha})의 뿌리다. 문서가 「화면 로그인으로 여는 주소」로 알린 자리라, 머리 없는(브라우저) 요청은
// 탑재 안의 같은 첨부로 보낸다. Bearer 머리의 직접 내려받기는 그대로 받는다.
const attPathPrefix = "/att/"

// mountTarget 은 탑재 밖에서 온 이 GET · HEAD 를 탑재 안의 같은 자리로 보낼 것인가다(머리 없는 요청 - bearer 거짓). 순수 함수다. 화면 페이지
// (mountPage)와, 머리 없는 첨부 내려받기다.
//
// 화면 데이터(/ui · /events · /actions)는 안 보낸다 - 갱신 전에 연 탭이 탑재 밖에서 그것들을 부르며 옛(Path=/) 쿠키로 계속 돈다. 초대 ·
// 재설정(경로에 토큰)도 안 보낸다 - Location 에 토큰을 다시 싣게 된다. 그 두 화면은 폼을 탑재 안의 한 마디 경로로 보낸다(screenAt).
func mountTarget(method, escaped string, bearer bool) bool {
	if (method != http.MethodGet && method != http.MethodHead) || bearer {
		return false
	}
	if mountPage(escaped) {
		return true
	}
	path, err := url.PathUnescape(escaped)
	return err == nil && strings.HasPrefix(path, attPathPrefix)
}

// JudgeMountRedirect 는 탑재 밖에서 온 이 요청을 303 으로 탑재 안으로 보낼 것인가다. 순수 함수다. authed 는 게이트가 이 요청을 통과시켰는가다
// (문맥에 주체가 있다).
//
// ★ 통과한 요청에만 보낸다 - Location 이 탑재 이름을 알리기 때문이다. 자격증명 없는 요청자(같은 호스트의 다른 서버 포함)는 게이트의 401
// 자리에서 이름 없는 안내 화면을 받는다(loginForm). 통과한 요청자는 이미 이 서버의 자격증명을 쥔 쪽이다: 옛(Path=/) 쿠키를 가진
// 브라우저, 무인증 단계의 루프백. 머리(Bearer)로 온 요청은 화면으로 안 보낸다(mountTarget).
func JudgeMountRedirect(method, escaped string, authed bool, p auth.Principal) bool {
	return authed && mountTarget(method, escaped, p.Bearer)
}

// withMountRedirect 는 탑재 밖의 화면 요청을 303 상대 주소로 탑재 안의 같은 자리로 보낸다(질의는 그대로). 인증 게이트 바로 안이다 - 이름을
// 알려 줘도 되는 요청자인지 게이트가 먼저 잰다.
func (s *server) withMountRedirect(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		p, authed := auth.FromContext(r.Context())
		esc := r.URL.EscapedPath()
		if mountOf(r) != "" || !JudgeMountRedirect(r.Method, esc, authed, p) {
			next.ServeHTTP(w, r)
			return
		}
		to := "/" + s.mountFor(r) + esc
		if r.URL.RawQuery != "" {
			to += "?" + r.URL.RawQuery
		}
		s.seeMount(w, r, to)
	})
}

// seeMount 는 탑재 이름이 실린 자리 to(이스케이프된 절대 경로 · 질의)로 303 상대 주소를 낸다. 캐시에 남기지 않는다 - 공유 캐시가 그
// Location 을 다른 요청자에게 재생하면 이름이 샌다.
func (s *server) seeMount(w http.ResponseWriter, r *http.Request, to string) {
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Location", judge.RelativeFrom(r.URL, to))
	w.WriteHeader(http.StatusSeeOther)
}

// JudgeLandingTarget 은 탑재 밖 안내 화면(screen.Landing)의 스크립트가 넘어갈 탑재 안의 자리(탑재 없는 이스케이프된 경로)와, 그 자리로
// POST 하는가다. 순수 함수다. ok 거짓이면 넘어가지 않는다(안내 글만).
//   - 화면 페이지 · 머리 없는 첨부의 GET · HEAD(mountTarget) → 같은 자리 GET
//   - 갱신 전 폼의 POST /login → 탑재 보드 뿌리 GET(거기서 다시 로그인한다 - 자격증명은 안 옮긴다)
//   - 갱신 전 탭의 POST /logout → 탑재 안의 POST /logout(그 브라우저의 탑재 세션도 끝낸다)
func JudgeLandingTarget(method, escaped string) (target string, post, ok bool) {
	switch {
	case mountTarget(method, escaped, false):
		return escaped, false, true
	case method == http.MethodPost && escaped == "/login":
		return "/", false, true
	case method == http.MethodPost && escaped == "/logout":
		return "/logout", true, true
	}
	return "", false, false
}

// landing 은 탑재 밖 안내 화면을 그 상태 코드로 그린다. 탑재 이름을 싣지 않는다 - Target 의 이름 자리는 screen.LandingSlot 이다.
func (s *server) landing(w http.ResponseWriter, r *http.Request, status int) {
	v := screen.Landing{}
	if p, post, ok := JudgeLandingTarget(r.Method, r.URL.EscapedPath()); ok {
		v.Target, v.Post = judge.RelativeFrom(r.URL, "/"+screen.LandingSlot+p), post
		if !post && r.URL.RawQuery != "" {
			v.Target += "?" + r.URL.RawQuery
		}
	}
	w.Header().Set("Cache-Control", "no-store")
	s.render(w, r, status, v)
}

// screenAt 은 화면 안의 자리 p(탑재 없는 절대 경로)를 이 요청에서 가리킬 상대 주소다. 탑재로 온 요청이면 같은 탑재 안의 p, 탑재 밖이면
// 이 서버의 탑재 안의 p 다 - 쿠키를 굽는 폼(초대 · 재설정)이 늘 탑재 안의 한 마디 경로로 제출되게 한다.
//
// ★ 탑재 밖에서 이것을 부르는 자리는 유효한 초대 · 재설정 링크를 확인한 뒤의 폼뿐이다(renderSignup · renderReset 이 링크를 먼저 읽는다) -
// 그 링크를 쥔 사람은 곧 이 서버의 계정이므로 탑재 이름을 알려도 된다.
func (s *server) screenAt(r *http.Request, p string) string {
	if mountOf(r) == "" {
		p = "/" + s.mountFor(r) + p
	}
	return judge.RelativeFrom(r.URL, p)
}

// cookieScoped 는 이 요청의 응답이 Path 없이 구운 쿠키가 탑재 범위(<바깥 접두>/fd-…)에 앉는가다. 순수 함수다. mount 는 이 요청이
// 탑재로 왔을 때의 이름(mountOf), escaped 는 탑재를 벗긴 이스케이프된 경로다. 탑재로 왔고 벗긴 경로가 한 마디(`/` · `/login` ·
// `/invite`)일 때만 참이다 - 브라우저의 default-path 는 요청 경로의 마지막 `/` 앞이므로 그때 탑재 경로가 된다. 브라우저가 마디를 가르는
// 것은 이스케이프된 꼴의 `/` 이므로 이스케이프된 경로로 잰다(`%2F` 는 마디가 아니다).
func cookieScoped(mount, escaped string) bool {
	return mount != "" && strings.HasPrefix(escaped, "/") && strings.LastIndex(escaped, "/") == 0
}

// cookieScopedRequest 는 이 요청의 응답이 탑재 범위로 쿠키를 구울 수 있는가다(cookieScoped 를 이 요청의 사실로).
func cookieScopedRequest(r *http.Request) bool { return cookieScoped(mountOf(r), r.URL.EscapedPath()) }

// JudgeCookieRescope 는 이 요청에서 로그인 쿠키를 탑재 범위로 다시 굽고 옛(Path=/) 쿠키를 지울 것인가와, 다시 구울 쿠키 이름이다.
// 순수 함수다. 탑재 보드 뿌리(벗긴 경로 `/`)의 GET 이고 쿠키로 인증된 화면 주체일 때만이다: 세션(KindWeb)은 그 세션이 탑재 꼬리가
// 서기(since) **전에** 구워졌을 때만, 전환 단계의 FD_TOKEN 쿠키(머리가 아닌 KindShared)는 늘(값이 설치 하나의 FD_TOKEN 이라 남이 심어도
// 같은 주체다).
//
// ★ 이것이 옮기기의 자리다. 탑재 전 판이 구운 Path=/ 쿠키는 탑재 경로에도 실리므로(경로 `/` 는 모든 경로의 접두다) 갱신 뒤 처음 연
// 보드가 그 쿠키로 인증된다 - 그 값을 탑재 범위로 굽고 Path=/ 것을 지우면 다시 로그인하지 않고 옮겨 간다.
// ★ 「꼬리가 서기 전」이 세션 고정을 막는다. 같은 호스트의 다른 서버가 Path=/ 로 자기 계정의 세션을 심으면 그 값도 탑재 경로에 실린다 -
// 탑재 뒤에 연 세션은 옛 판이 구운 것일 수 없으므로 옮기지 않는다(그 요청은 그대로 통과하되 굽지 않는다). 같은 이름이 둘이면 게이트가
// 이미 거절했다(CookieConflict). 탑재 앞에 연 남의 세션은 그 수명(auth.SessionTTL) 안에서만 옮겨질 수 있다.
func JudgeCookieRescope(method, mount, escaped string, p auth.Principal, since time.Time) (name string, ok bool) {
	if method != http.MethodGet || mount == "" || escaped != "/" || p.Bearer {
		return "", false
	}
	switch p.Kind {
	case auth.KindWeb:
		if p.ExpiresAt.IsZero() || !p.ExpiresAt.Add(-auth.SessionTTL).Before(since) {
			return "", false
		}
		return SessionCookieName, true
	case auth.KindShared:
		return LoginCookieName, true
	}
	return "", false
}

// withCookieRescope 는 JudgeCookieRescope 가 참이면 인증한 그 쿠키 값을 탑재 범위로 다시 굽는다(grantCookie - 같은 이름의 Path=/ 것은
// 지운다). 인증 게이트 안이다 - 주체를 알아야 한다. 값은 게이트가 인증한 그 하나다(같은 이름이 값이 다르게 둘이면 게이트가 거절했다).
func (s *server) withCookieRescope(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		p, _ := auth.FromContext(r.Context())
		if name, ok := JudgeCookieRescope(r.Method, mountOf(r), r.URL.EscapedPath(), p, s.opt.Mount.Since); ok {
			if vs, conflict := cookieValues(r, name); !conflict && len(vs) == 1 {
				s.grantCookie(w, r, name, vs[0], cookieMaxAge(name))
			}
		}
		next.ServeHTTP(w, r)
	})
}

// dropMountSegment 는 경로 q 의 앞 마디가 탑재 이름 꼴(`fd-…`)이면 그 마디를 **이어진 만큼 모두** 걷은 나머지다. 순수 함수다. 정규화하면
// 탑재 아래가 되는 꼴(`/x/../fd-…/invite/…`)과 다른 이름 뒤에 이름이 또 붙은 꼴(`/fd-A/fd-B/invite/…` - 탑재 층은 맨 바깥 하나만 벗기고, 그것도
// 지금 이름일 때만이다)을 비밀 경로 판정(JudgeSecretPath)이 놓치지 않게 한다 - 어느 이름이든 걷는다(판정은 이름을 모른다, 걷어 봐야 더
// 넓게 404 일 뿐이다).
func dropMountSegment(q string) string {
	for {
		rest, ok := strings.CutPrefix(q, "/"+mountPrefix)
		if !ok {
			return q
		}
		i := strings.IndexByte(rest, '/')
		if i < 0 {
			return q
		}
		q = rest[i:]
	}
}
