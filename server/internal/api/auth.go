package api

import (
	"net/http"
	"net/url"
	"slices"
	"strings"

	"github.com/kweiza/flightdeck/internal/auth"
	"github.com/kweiza/flightdeck/internal/judge"
	"github.com/kweiza/flightdeck/internal/screen"
)

// 인증 게이트의 표면 쪽 판정 — 경로의 뜻(화면인가 · 세션 이전인가 · 비밀을 내는가)과 쿠키 이름. 자격증명 → 주체의 판정은
// internal/auth 의 Authenticator 가 한다(설계 「REST `/api/v1/` — 정본」).
//
// ★ 이 파일의 판정은 전부 순수 함수다. 미들웨어 본문에 조건을 흩어 놓으면
// 시험이 그 조건의 **사본**을 단정하게 되고, 그러면 변이가 조용히 샌다.
//
// ★ 루프백 면제는 없다. 앞선 판은 루프백에서 온 요청을 토큰 없이 통과시켰는데, 같은 호스트의 리버스 프록시를 거친 요청 전부가
// 루프백으로 보여 그 면제를 받았고, 컨테이너에서는 반대로 아무도 못 받았다. 이제 루프백도 자격증명이 필요하다.

// authRequest 는 요청에서 판정에 필요한 사실을 뽑는다. 쿠키는 값만 읽는다 - 인정할지는 auth 가 경로 판정(ScreenPath)으로 정한다.
func authRequest(r *http.Request) auth.Request {
	session, c1 := cookieValues(r, SessionCookieName)
	shared, c2 := cookieValues(r, LoginCookieName)
	return auth.Request{
		Authorization:  r.Header.Get("Authorization"),
		SessionCookie:  firstOf(session),
		SharedCookie:   firstOf(shared),
		CookieConflict: c1 || c2,
		ScreenPath:     JudgeScreenPath(r.URL.EscapedPath()),
		BootstrapPath:  r.URL.Path == BootstrapPath,
		RemoteAddr:     r.RemoteAddr,
		Header:         r.Header,
	}
}

// cookieValues 는 이 이름의 쿠키 값들(빈 값을 뺀, 겹치지 않는 것, 온 순서)과, 값이 다르게 둘 이상인가다. 브라우저는 경로가 긴 쿠키를 먼저
// 보내지만 그 순서로 하나를 고르면 같은 호스트의 다른 서버가 Path=/ 로 심은 같은 이름 쿠키와 섞일 때 어느 계정인지가 순서에 달린다 - 그래서
// 둘 이상이면 인증은 거절하고(auth.Request.CookieConflict) 로그아웃은 전부 끝낸다.
func cookieValues(r *http.Request, name string) (values []string, conflict bool) {
	for _, c := range r.CookiesNamed(name) {
		if c.Value != "" && !slices.Contains(values, c.Value) {
			values = append(values, c.Value)
		}
	}
	return values, len(values) > 1
}

// firstOf 는 값들의 첫째다(없으면 빈 글).
func firstOf(values []string) string {
	if len(values) == 0 {
		return ""
	}
	return values[0]
}

// BootstrapPath 는 첫 관리자를 만드는 경로다 - 계정 단계에서 FD_TOKEN 이 통하는 유일한 자리다(auth.Request.BootstrapPath).
const BootstrapPath = "/admin/bootstrap"

// JudgeSecretResponse 는 이 경로의 응답이 비밀(로그인 코드 원값)을 싣는가다. 순수 함수다. 참이면 멱등 표에 안 들어간다 - 멱등
// 기록은 응답 본문을 원장(idempotency 표)에 남기므로, 거기 실리면 한 번만 보인다던 코드가 원장에 평문으로 산다.
//
// 관리 화면의 초대 · 재설정 링크 내기(응답이 그 링크를 한 번 보인다)와 기기 승인 화면의 두 쓰기(응답이 대기 중인 사람 코드를 싣는다 -
// 승인 전의 그 값은 남의 기기를 자기 계정으로 들이는 열쇠다)도 같은 까닭으로 참이다.
func JudgeSecretResponse(path string) bool {
	switch path {
	case BootstrapPath, adminInvitePath, adminResetLinkPath, devicePreviewPath, deviceApprovePath:
		return true
	}
	return false
}

// 비밀을 싣는 화면 쓰기 경로다(JudgeSecretResponse).
const (
	adminInvitePath    = "/actions/admin/invite"
	adminResetLinkPath = "/actions/admin/reset-link"
	devicePreviewPath  = "/actions/device/preview"
	deviceApprovePath  = "/actions/device/approve"
)

// JudgeScreenPath 는 이 경로가 화면인가다 — **쿠키를 인정하는 유일한 조건**이다. 순수 함수다.
//
// ★ 이 함수가 /api/v1 에 대해 거짓을 내는 것이 화면 로그인 설계 전체의 안전을 지탱한다.
// REST 쓰기는 withScreenWrite 의 출처 대조를 **안 탄다**(JudgeScreenWrite 가 화면 경로만
// Screen=true 로 본다). 그래서 여기서 REST 를 참으로 내는 순간 REST 쓰기 전체의 CSRF 방어가
// 쿠키의 SameSite 하나로 줄어든다 — 그 방어는 브라우저 구현에 전적으로 기대는 것이다.
//
// ★ /events 가 참인 이유. 화면이 무는 짧은 별칭이고(api.go 의 그 라우트), EventSource 는
// 임의 헤더를 못 싣는다. 이 경로가 쿠키를 안 받으면 화면은 멀쩡히 뜨는데 영원히 안 갱신된다.
// /api/v1/events 는 REST 쪽이라 거짓이다.
//
// ★ 기기 승인(DeviceVerifyPath)과 관리(AdminPath)도 화면이다 - 사람이 브라우저로 여는 쪽이고 쿠키로만 열린다(그 안의 판정은
// auth.JudgeAccountScreen 이 계정 세션만 받는다).
//
// ★ 갈래 관리 화면 주소(screen.IsSubprojectsPath - `/projects/{key}/subprojects`)도 화면이다 - 보드의 갈래 화면으로 넘기는 GET 하나이고
// (web), REST(/api/v1/projects/…)와 겹치지 않는다.
//
// ★ 옛 대시보드(screen.DashboardPath)도 화면이다 - 새 보드(GET /)가 그 자리를 받는 동안 옮겨 둔 자리다(ui-progress 가 걷는다).
// 걷은 로컬 보드의 책갈피(screen.BoardBookmarkPath)도 같다 - 브라우저가 여는 옛 링크를 보드로 넘기는 GET 하나다.
//
// ★ 입력은 **이스케이프된** 경로(r.URL.EscapedPath()) 하나다. 정확 목록 · 접두는 푼 꼴로, 갈래 주소는 라우터처럼 이스케이프된 꼴의
// 마디로 잰다(screenRoute) - 두 꼴을 부르는 쪽이 따로 넘기면 짝이 어긋날 자리가 생긴다. 못 푸는 경로는 화면이 아니다(쿠키 0).
func JudgeScreenPath(escaped string) bool {
	path, err := url.PathUnescape(escaped)
	if err != nil {
		return false
	}
	switch path {
	case "/", "/events", screen.DashboardPath, screen.BoardBookmarkPath, DeviceVerifyPath, AdminPath:
		return true
	}
	return screenRoute(path, escaped)
}

// screenRoute 는 화면 **라우트**인가다: 화면 쓰기 접두(screenPathPrefixes - 푼 꼴 path) 아래이거나 갈래 관리 화면 주소(이스케이프된
// 꼴 escaped - screen.IsSubprojectsPath)다. 순수 함수다. JudgeScreenPath(쿠키 인정) · JudgeScreenWrite(출처 대조)가 이것 하나를 본다 -
// 쿠키를 받는 라우트의 쓰기는 모두 출처 대조를 탄다(지금 그 주소에 쓰기 라우트가 없어도, 누가 하나 걸면 CSRF 방어가 SameSite 하나로
// 줄지 않게). 정확 목록(/ · /events · …)은 페이지라 여기 없다 - 그 자리의 쓰기 라우트는 없다(TestJudgeScreenWrite 의 POST /).
func screenRoute(path, escaped string) bool {
	return hasScreenPrefix(path) || screen.IsSubprojectsPath(escaped)
}

// screenPathPrefixes 는 화면 경로의 뿌리다: 대시보드 쓰기 라우트(/actions/ - web 패키지의 라우트와 같은 값)와 서버 보드의 화면
// 데이터 · 쓰기(/ui/ - handlers_ui.go). 접두어로 보는 이유는 api 가 web 패키지를 import 하지 않기 때문이다
// (api → web 은 의존 방향이 거꾸로다. Fallback 은 인터페이스로만 온다).
//
// ★ **목록이 하나다.** 앞선 판은 JudgeScreenPath 와 JudgeScreenWrite 가 같은 사실을
// 리터럴로 따로 적었다. 그 둘이 갈리면 "쿠키를 인정하는 경로"와 "출처를 대조하는 경로"가
// 어긋나고, 그 틈은 **쿠키는 통하는데 CSRF 대조는 안 하는 경로**라 정확히 이 설계가
// 막으려던 구멍이다. 한 자리에 두면 갈릴 수가 없다 - 새 화면 접두(/ui/)도 여기 하나에 더해 두 판정이 함께 받는다.
//
// ★ /att/ 는 첨부 내려받기(GET /att/{sha} - 보드가 그림 · 영상으로 문다)다. 쿠키로 읽어야 하므로 여기 있다 - 그 아래 쓰기 라우트는 없고,
// 생기면 출처 대조를 자동으로 탄다.
var screenPathPrefixes = []string{"/actions/", uiPathPrefix, "/att/"}

// hasScreenPrefix 는 경로가 화면 경로 뿌리 아래인가다. 순수 함수다. screenRoute 하나가 본다(JudgeScreenPath · JudgeScreenWrite).
func hasScreenPrefix(path string) bool {
	for _, p := range screenPathPrefixes {
		if strings.HasPrefix(path, p) {
			return true
		}
	}
	return false
}

// JudgeLoginScreen 은 이 401 에 HTML 폼을 낼 것인가다. 순수 함수다.
//
// ★ **메서드를 안 본다.** 걸러야 하는 것은 "쓰기"가 아니라 **HTML 을 못 읽는 소비자**이고,
// 그 축은 Accept 하나로 갈린다 — fd CLI 는 application/json, EventSource 는
// text/event-stream 을 보낸다. 메서드를 조건에 넣으면 쿠키 없이 화면 폼을 제출한 사람이
// 브라우저 앞에 앉아 JSON 401 을 들여다보게 된다. 그 사람은 폼을 읽을 수 있다.
//
// ★ */* 를 거짓으로 두는 이유. curl 의 기본값이라 참으로 두면 CLI 소비자가 HTML 을 받는다.
// 브라우저는 언제나 text/html 을 명시한다.
func JudgeLoginScreen(accept string) bool {
	return strings.Contains(strings.ToLower(accept), "text/html")
}

// LoginCookieName 은 옛 화면 로그인 쿠키(FD_TOKEN 을 담는다)의 이름이다. 전환 단계에서만 인정한다.
//
// ★ 이름을 내보내는 이유: 굽는 자리(handleLogin)와 읽는 자리(withAuth)와 지우는
// 자리(handleLogout)가 셋인데, 리터럴로 두면 오타 하나가 "로그인은 되는데 다음 요청에서
// 다시 폼"이라는 모양으로 나타난다 — 원인이 이름이라는 것이 그 증상에서 안 보인다.
const LoginCookieName = "fd_token"

// SessionCookieName 은 화면 세션 쿠키(auth.SessionToken)의 이름이다. 로그인 코드를 바꿔 굽는다(login.go).
const SessionCookieName = "fd_session"

// JudgePreSessionPath 는 이 경로가 **세션이 생기기 전**인가다. 순수 함수다.
//
// ★ 두 게이트가 이것을 함께 본다 — 인증(withAuth)과 멱등(withIdempotency). 그 둘이 같은
// 경로 집합을 면제하는 것은 우연이 아니라 **같은 한 가지 이유**다: 세션이 없으니 대조할
// 자격증명도 없고 `<session>:<seq>` 형식의 멱등 키도 만들 수 없다.
//
// ★ 로그인 경로가 인증 게이트 뒤에 있으면 **로그인하려면 이미 로그인돼 있어야 한다.**
//
// ★ **메서드를 안 본다.** GET /login 도 세션 이전이다.
//
// ★ 기기 코드 흐름의 두 경로(코드 내기 · 토큰 교환)도 같은 이유로 여기 있다: 그것을 부르는 기기는 아직 토큰이 없다(fd login 이 그
// 토큰을 받는 길이다). 교환 응답은 기기 토큰 원값이라 멱등 표에 들어가면 원장에 평문으로 산다 - 멱등 밖인 이유가 하나 더 있다.
//
// ★ /healthz 는 여기 **없다.** 그것은 읽기 하나이고 멱등과 무관하다 - 인증 게이트만 그 경로를 따로 앞에서 보낸다.
//
// ★ 초대 · 재설정 화면(InvitePathPrefix · ResetPathPrefix)도 여기 있다: 그 링크를 받은 사람은 아직 계정이 없거나 암호를 모른다 -
// 경로의 토큰이 곧 자격증명이고, 판정은 핸들러가 원장에서 한다(account_screens.go). 응답이 새 세션 쿠키를 구우므로 멱등 밖이다.
func JudgePreSessionPath(path string) bool {
	switch path {
	case "/login", "/logout", DeviceCodePath, DeviceTokenPath, invitePostPath, resetPostPath:
		return true
	}
	// 토큰 한 마디(`/invite/{token}` · `/reset/{token}`)만 세션 이전이다 - 그 아래 깊이까지 접두로 열면 등록되지 않은 경로가 URL 관문 ·
	// 멱등 표를 건너뛴다.
	return isSecretTokenPath(path)
}

// isSecretTokenPath 는 경로가 비밀 접두 아래 토큰 한 마디(`/invite/{token}` · `/reset/{token}`)인가다. 순수 함수다. 세션 이전 판정
// (JudgePreSessionPath)과 비밀 경로 관문(withSecretPaths - 그 밖의 깊이는 404)이 이 한 판정을 본다.
func isSecretTokenPath(path string) bool {
	for _, prefix := range []string{InvitePathPrefix, ResetPathPrefix} {
		if rest, ok := strings.CutPrefix(path, prefix); ok {
			return rest != "" && !strings.Contains(rest, "/")
		}
	}
	return false
}

// 계정 화면 경로(account_screens.go). 라우트 표에는 글자 그대로 적고, 같은 글자인지는 TestAccountScreenRoutesUseTheirConstants 가 잰다.
const (
	InvitePathPrefix = "/invite/"
	ResetPathPrefix  = "/reset/"
	AdminPath        = "/admin"
)

// JudgeLoginAction 은 이 경로에서 뜬 폼의 action 이 가리켜야 할 **상대경로**다. 순수 함수다. escaped 는 **이스케이프된** 요청
// 경로(r.URL.EscapedPath - 브라우저가 보는 문서 URL)다 - 푼 경로면 키의 `%2F` 가 마디로 더 세어져 접두 밖을 가리킨다(judge.RelativeFrom).
//
// ★ 절대경로(`/login`)로 두면 리버스 프록시의 경로 접두 뒤에서 브라우저가 원점의 /login 을
// 찾아가고 프록시는 그 경로를 모른다. 그런데 상대경로는 **문서 URL 의 깊이**에 붙으므로
// 뿌리가 아닌 자리에서 뜬 폼은 /actions/login 같은 없는 곳으로 간다. 그 자리도 세션 이전
// 경로가 아니라 다시 401 이 나고, 사람은 토큰을 정확히 쳐도 같은 폼을 무한히 다시 본다.
// 401 폼은 POST /actions/* 에서도 뜨므로(JudgeLoginScreen 이 메서드를 안 본다) 이것은
// 가설이 아니라 그 설계가 명시로 든 시나리오다.
//
// ★ **깊이 셈은 여기 없다.** judge.RelativeTo 한 벌이 그것을 진다 — 같은 셈이 폼 action 과
// 리다이렉트 Location 양쪽에 필요한데, 두 벌이 되면 반드시 표류하고 그 표류의 증상이
// 바로 위 문단의 무한 폼이다. 이 함수가 남아 있는 이유는 이름이 의도를 말하고
// `"/login"` 이 한 자리에 있기 때문이다 — 없애면 그 리터럴이 호출자 둘로 흩어진다.
func JudgeLoginAction(escaped string) string {
	// 라우트 등록(api.go 의 "POST /login")의 경로다.
	return judge.RelativeTo(escaped, "/login")
}

// JudgeNextFrom 은 **401 을 맞은 요청 자체**를 로그인 뒤 돌아갈 자리로 쓸 수 있는지 본다.
// 순수 함수다.
//
// ★ 로그인 성공은 303 이고 303 은 **언제나 GET 으로 재생된다.** 그래서 GET 이 아닌 요청의
// URI 를 그대로 실으면 토큰이 맞아도 405/404 에 착지한다 — POST 전용인 /actions/* 가
// 정확히 그 자리다. 로그인은 됐는데 화면이 깨진 것처럼 보이고, 원인이 Next 라는 것이
// 그 증상에서 안 보인다. 그래서 GET 이 아니면 뿌리로 접는다.
//
// ★ HEAD 도 접는다. 303 이 재생하는 것은 GET 하나뿐이라 "같은 요청으로 되돌아간다"가
// 참인 메서드도 GET 하나다.
//
// ★ 값 자체의 안전(오픈 리다이렉트)은 여전히 JudgeNext 가 본다. 이 함수는 그 앞에
// **메서드 축 하나**를 더할 뿐이고, 두 축을 한 함수로 접지 않는 이유는 폼이 제출한 next
// 를 검증하는 자리(handleLogin)에는 메서드 축이 없기 때문이다 — 거기는 언제나 POST 다.
func JudgeNextFrom(method, requestURI string) string {
	if !strings.EqualFold(strings.TrimSpace(method), "GET") {
		return "/"
	}
	return JudgeNext(requestURI)
}

// JudgeNext 는 로그인 뒤 돌아갈 자리를 고른다. 순수 함수다.
//
// ★ **이 서버 안의 경로만 남긴다.** 스킴이 있거나 // 로 시작하면 브라우저가 다른 호스트로
// 나가고, 그 순간 이 로그인 폼이 오픈 리다이렉트가 된다 — 공격자가 만든 주소로 사람을
// 보내면서 출발지가 이 대시보드였다는 사실을 이용한다.
//
// ★ 못 읽은 것은 통과시키지 않는다. 파싱 실패도 "/" 로 접는다.
//
// ★ 비밀 경로(JudgeSecretPath - 초대 · 재설정 링크)도 "/" 로 접는다. next 는 폼의 숨은 칸 · 303 Location 으로 되비치므로, 그 경로를
// 실으면 경로의 토큰이 기록 · 프록시 로그 · Referer 로 샌다.
func JudgeNext(next string) string {
	next = strings.TrimSpace(next)
	// 역슬래시는 일부 브라우저가 / 로 정규화한다. \\evil.com 이 //evil.com 이 되는 길을 막는다.
	if next == "" || !strings.HasPrefix(next, "/") ||
		strings.HasPrefix(next, "//") || strings.Contains(next, `\`) {
		return "/"
	}
	u, err := url.Parse(next)
	if err != nil || u.Scheme != "" || u.Host != "" {
		return "/"
	}
	if secret, _ := JudgeSecretPath(u.Path, u.EscapedPath()); secret {
		return "/"
	}
	return u.RequestURI()
}
