package api

import (
	"context"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"

	"github.com/kweiza/flightdeck/internal/auth"
	"github.com/kweiza/flightdeck/internal/judge"
	"github.com/kweiza/flightdeck/internal/screen"
)

// 화면 탑재 경로 - 로그인 쿠키가 같은 호스트의 다른 포트로 가지 않게 하는 자리.
//
// ★ 이 파일이 있는 까닭. 쿠키는 포트를 가리지 않는다(RFC 6265 - Domain 도 SameSite 도 `__Host-` 도 포트를 모른다, 실제 브라우저로 잰
// 사실이다). 같은 호스트의 다른 포트에서 도는 미리보기 · 개발 서버는 Path=/ 쿠키를 모든 요청에 받는다. 브라우저가 쿠키를 가르는 축은
// 호스트와 **경로**뿐이다 - 그래서 화면을 포트에 묶인 경로 /fd-<포트>/ 아래에 두고 쿠키를 그 경로로 묶는다. 다른 포트의 서버는 그 경로를
// 부를 일이 없고(이름에 이 서버의 포트가 들어 있다 - 같은 호스트 다른 포트의 fd 개발 서버도 다른 이름이다), 그 밖의 경로에는 쿠키가 안 실린다.
//
// ★ 탑재는 맨 바깥 층(withMount)에서 벗긴다. 그 아래의 모든 판정(화면 경로 · 비밀 경로 · 라우트 · 상대 Location)은 지금처럼 탑재 없는
// 경로를 본다 - 경로 접두를 벗기는 리버스 프록시 뒤에 선 것과 같은 꼴이고, 화면은 처음부터 상대 주소로만 지어져 그 꼴에서 맞는다.
//
// ★ 쿠키는 Path 를 빼고 굽는다(cookieScoped). 브라우저는 그때 요청 경로의 디렉터리(RFC 6265 §5.1.4 default-path)를 쓴다 -
// 탑재의 한 마디 경로(/fd-<포트>/login)에서 구우면 그것이 <바깥 접두>/fd-<포트> 다. 서버는 바깥 접두를 모르므로(프록시가 벗긴다)
// 값을 적어서는 못 맞춘다.

// mountPrefix 는 탑재 이름의 머리다. 뒤에 포트가 붙는다(MountName).
const mountPrefix = "fd-"

// MountName 은 이 요청의 화면 탑재 이름(`fd-<포트>`)이다. 순수 함수다. 포트는 Host 의 포트이고, 없거나 꼴이 아니면 바깥 스킴의
// 기본 포트다(https 443 · http 80). Host 는 요청자가 적는 값이지만 이름을 고르는 데만 쓴다 - 남의 Host 를 적어 봐야 그 브라우저의
// 쿠키 범위가 바뀔 뿐이다(그 쿠키도 그 브라우저가 이 서버에서 받은 것이다).
func MountName(host, scheme string) string {
	port := "80"
	if scheme == "https" {
		port = "443"
	}
	if _, p, err := net.SplitHostPort(host); err == nil {
		if n, err := strconv.Atoi(p); err == nil && n > 0 && n <= 65535 && strconv.Itoa(n) == p {
			port = p
		}
	}
	return mountPrefix + port
}

// JudgeMount 는 이스케이프된 경로가 탑재 아래인가와, 그렇다면 탑재를 벗긴 경로(이스케이프된 꼴, `/` 로 시작)다. 순수 함수다.
// 탑재 이름만 있고 끝 `/` 가 없는 꼴(`/fd-<포트>`)은 탑재 아래가 아니다 - 그 꼴은 탑재 뿌리로 보내는 리다이렉트(JudgeMountRedirect)가 받는다.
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
	return MountName(r.Host, auth.ExternalScheme(s.opt.TLS, r.TLS != nil, r.Header.Get("X-Forwarded-Proto")))
}

// withMount 는 사슬의 가장 바깥이다. 탑재 아래 요청이면 탑재를 벗긴 URL 로 바꾸고 문맥에 탑재 이름을 적는다. 응답은 안 낸다 - 거절 ·
// 리다이렉트는 전송 관문 안쪽의 층이 한다(「모든 경로가 관문을 지난다」).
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
		r2 := r.WithContext(context.WithValue(r.Context(), mountKey{}, m))
		r2.URL = &u
		next.ServeHTTP(w, r2)
	})
}

// JudgeMountRedirect 는 탑재 밖에서 온 이 요청을 탑재 안으로 보낼 것인가다. 순수 함수다. escaped 는 이스케이프된 경로다.
//
// 보내는 것은 사람이 주소 줄 · 북마크 · 링크로 여는 화면 **페이지**의 GET · HEAD 다: 보드 뿌리(/), 옛 대시보드, 기기 승인, 관리, 갈래
// 관리 화면, 그리고 끝 `/` 없는 탑재 이름. 화면 데이터(/ui · /att · /events · /actions)는 안 보낸다 - 갱신 전에 연 탭이 탑재 밖에서
// 그것들을 부르며 옛(Path=/) 쿠키로 계속 돈다. 초대 · 재설정(경로에 토큰)도 안 보낸다 - Location 에 토큰을 다시 싣게 된다. 그 두 화면은
// 폼을 탑재 안의 한 마디 경로로 보낸다(handleInviteAccept).
func JudgeMountRedirect(method, escaped, mount string) bool {
	if method != http.MethodGet && method != http.MethodHead {
		return false
	}
	if escaped == "/"+mount {
		return true
	}
	path, err := url.PathUnescape(escaped)
	if err != nil {
		return false
	}
	switch path {
	case "/", screen.DashboardPath, DeviceVerifyPath, AdminPath:
		return true
	}
	return screen.IsSubprojectsPath(escaped)
}

// withMountRedirect 는 탑재 밖의 화면 페이지 요청을 303 상대 주소로 탑재 안의 같은 자리로 보낸다(질의는 그대로). 전송 관문과 비밀 경로
// 꼴 판정 안쪽, 시도 한도 · 인증 바깥이다 - 로그인 전의 사람도 탑재 안에서 로그인해야 쿠키가 그 경로로 묶인다.
func (s *server) withMountRedirect(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if mountOf(r) != "" {
			next.ServeHTTP(w, r)
			return
		}
		m := s.mountFor(r)
		esc := r.URL.EscapedPath()
		if !JudgeMountRedirect(r.Method, esc, m) {
			next.ServeHTTP(w, r)
			return
		}
		to := "/" + m + esc
		if esc == "/"+m {
			to = esc + "/"
		}
		if r.URL.RawQuery != "" {
			to += "?" + r.URL.RawQuery
		}
		w.Header().Set("Cache-Control", "no-store")
		w.Header().Set("Location", judge.RelativeFrom(r.URL, to))
		w.WriteHeader(http.StatusSeeOther)
	})
}

// screenAt 은 화면 안의 자리 p(탑재 없는 절대 경로)를 이 요청에서 가리킬 상대 주소다. 탑재로 온 요청이면 같은 탑재 안의 p, 탑재 밖이면
// 이 서버의 탑재 안의 p 다 - 쿠키를 굽는 폼(초대 · 재설정)이 늘 탑재 안의 한 마디 경로로 제출되게 한다.
func (s *server) screenAt(r *http.Request, p string) string {
	if mountOf(r) == "" {
		p = "/" + s.mountFor(r) + p
	}
	return judge.RelativeFrom(r.URL, p)
}

// cookieScoped 는 이 요청의 응답이 Path 없이 구운 쿠키가 탑재 범위(<바깥 접두>/fd-<포트>)에 앉는가다. 순수 함수다. mount 는 이 요청이
// 탑재로 왔을 때의 이름(mountOf), escaped 는 탑재를 벗긴 이스케이프된 경로다. 탑재로 왔고 벗긴 경로가 한 마디(`/` · `/login` ·
// `/invite`)일 때만 참이다 - 브라우저의 default-path 는 요청 경로의 마지막 `/` 앞이므로 그때 탑재 경로가 된다. 브라우저가 마디를 가르는
// 것은 이스케이프된 꼴의 `/` 이므로 이스케이프된 경로로 잰다(`%2F` 는 마디가 아니다).
func cookieScoped(mount, escaped string) bool {
	return mount != "" && strings.HasPrefix(escaped, "/") && strings.LastIndex(escaped, "/") == 0
}

// cookieScopedRequest 는 이 요청의 응답이 탑재 범위로 쿠키를 구울 수 있는가다(cookieScoped 를 이 요청의 사실로).
func cookieScopedRequest(r *http.Request) bool { return cookieScoped(mountOf(r), r.URL.EscapedPath()) }

// toMount 는 탑재 안의 자리 p(탑재 없는 절대 경로)로 303 을 낸다. 쿠키를 굽는 폼이 탑재 밖 · 두 마디 경로로 제출됐을 때(갱신 전에 연
// 탭) 자격증명을 쓰기 전에 탑재 안의 폼으로 되돌리는 길이다.
func (s *server) toMount(w http.ResponseWriter, r *http.Request, p string) {
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Location", s.screenAt(r, p))
	w.WriteHeader(http.StatusSeeOther)
}

// JudgeCookieRescope 는 이 요청에서 로그인 쿠키를 탑재 범위로 다시 굽고 옛(Path=/) 쿠키를 지울 것인가와, 다시 구울 쿠키 이름이다.
// 순수 함수다. 탑재 보드 뿌리(벗긴 경로 `/`)의 GET 이고 쿠키로 인증된 화면 주체(세션 - KindWeb, 전환 단계의 FD_TOKEN 쿠키 -
// 머리가 아닌 KindShared)일 때만이다.
//
// ★ 이것이 옮기기의 자리다. 탑재 전 판이 구운 Path=/ 쿠키는 탑재 경로에도 실리므로(경로 `/` 는 모든 경로의 접두다) 갱신 뒤 처음 연
// 보드가 그 쿠키로 인증된다 - 그 값을 탑재 범위로 굽고 Path=/ 것을 지우면 다시 로그인하지 않고 옮겨 간다. 보드를 열 때마다 하므로
// 갱신 뒤 남의 서버가 Path=/ 로 심은 같은 이름의 쿠키도 그때 걷힌다. 다른 화면(관리 · 기기 승인)은 보드에서 링크로 가므로 여기 하나로 족하다.
func JudgeCookieRescope(method, mount, escaped string, p auth.Principal) (name string, ok bool) {
	if method != http.MethodGet || mount == "" || escaped != "/" || p.Bearer {
		return "", false
	}
	switch p.Kind {
	case auth.KindWeb:
		return SessionCookieName, true
	case auth.KindShared:
		return LoginCookieName, true
	}
	return "", false
}

// withCookieRescope 는 JudgeCookieRescope 가 참이면 인증한 그 쿠키 값(auth.pick 이 집은 것과 같은 첫 값 - cookieValue)을 탑재 범위로
// 다시 굽는다(grantCookie - 같은 이름의 Path=/ 것은 지운다). 인증 게이트 바로 안이다 - 주체를 알아야 한다.
func (s *server) withCookieRescope(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		p, _ := auth.FromContext(r.Context())
		if name, ok := JudgeCookieRescope(r.Method, mountOf(r), r.URL.EscapedPath(), p); ok {
			if v := cookieValue(r, name); v != "" {
				s.grantCookie(w, r, name, v, cookieMaxAge(name))
			}
		}
		next.ServeHTTP(w, r)
	})
}

// dropMountSegment 는 경로 q 의 첫 마디가 탑재 이름 꼴(`fd-…`)이면 그 마디를 걷은 나머지다. 순수 함수다. 정규화하면 탑재 아래가 되는 꼴을
// 비밀 경로 판정(JudgeSecretPath)이 놓치지 않게 한다 - 어느 포트의 이름이든 걷는다(판정은 이름을 모른다, 걷어 봐야 더 넓게 404 일 뿐이다).
func dropMountSegment(q string) string {
	rest, ok := strings.CutPrefix(q, "/"+mountPrefix)
	if !ok {
		return q
	}
	if i := strings.IndexByte(rest, '/'); i >= 0 {
		return rest[i:]
	}
	return q
}
