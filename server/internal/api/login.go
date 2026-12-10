package api

import (
	"errors"
	"net/http"
	"strings"
	"time"

	"github.com/kweiza/flightdeck/internal/auth"
	"github.com/kweiza/flightdeck/internal/judge"
	"github.com/kweiza/flightdeck/internal/store"
)

// 화면 로그인 — 브라우저가 자격증명을 내놓는 유일한 길이다(설계 「REST `/api/v1/` — 정본」).
//
// ★ 이 파일이 존재하는 이유. 게이트는 Authorization 헤더를 읽는데 브라우저는 최초
// 요청에 임의 헤더를 못 싣는다. 응답이 WWW-Authenticate: Bearer 라 로그인 팝업도 안 뜬다
// (브라우저는 Basic 에만 띄운다). 그래서 폼으로 받은 값을 쿠키로 바꾼다.
//
// 폼이 받는 값은 둘이다.
//   - 로그인 코드(`fdl_`, 부트스트랩 · fd admin recover 가 낸다): 한 번 바꿔 화면 세션 쿠키(fd_session, 14일)를 굽는다.
//   - FD_TOKEN: **전환 단계에서만.** 옛 쿠키(fd_token)를 굽는다. 계정 단계에서는 거절한다 - FD_TOKEN 은 부트스트랩 전용이다.
//
// ★ 화면을 게이트 사슬 밖으로 빼는 처방은 기각이다. 그 사슬은 무인증 POST 로 항목이
// 실제 폐기된 사고의 처방이고 여전히 옳다(api.go 의 Fallback 주석).

// loginCookieMaxAge 는 옛 로그인 쿠키(FD_TOKEN)의 수명(초)이다 — 10년. 전환 단계의 옛 동작 그대로다 - 그 쿠키는 FD_TOKEN 을
// 바꾸면 죽고, 계정 단계에서는 인정되지 않는다.
const loginCookieMaxAge = 10 * 365 * 24 * 60 * 60

// cookieMaxAge 는 로그인 쿠키 이름의 수명(초)이다: 세션 쿠키는 세션 수명(auth.SessionTTL), 옛 쿠키는 loginCookieMaxAge. 굽는 자리
// (로그인 갈래 · 탑재 옮기기)가 이 한 표를 본다.
func cookieMaxAge(name string) int {
	if name == SessionCookieName {
		return int(auth.SessionTTL / time.Second)
	}
	return loginCookieMaxAge
}

// LoginCookie 는 쿠키 한 벌을 만든다. 순수 함수다. path 가 비면 Path 속성을 안 쓴다 - 브라우저가 요청 경로의 디렉터리(default-path)를
// 쓰고, 탑재의 한 마디 경로에서 구우면 그것이 탑재 경로다(mount.go, cookieScoped). 옛 쿠키(Path=/)를 지울 때만 path 를 적는다.
//
// ★ 속성이 넷 다 필요하다. 범위가 탑재 경로가 아니면 같은 호스트의 다른 포트 서버가 이 쿠키를 받거나(Path=/) /events 와 /actions
// 중 한쪽이 안 닿고, HttpOnly 가 없으면 XSS 하나로 토큰이 새고, SameSite=Strict 가 없으면 크로스사이트 요청에 쿠키가 실린다. 시험이
// 넷을 개별로 단정하는 이유가 이것이다 — 하나가 빠져도 로그인은 멀쩡히 되므로 왕복 시험만으로는 안 잡힌다.
func LoginCookie(name, value string, maxAge int, secure bool, path string) *http.Cookie {
	return &http.Cookie{
		Name:     name,
		Value:    value,
		Path:     path,
		HttpOnly: true,
		SameSite: http.SameSiteStrictMode,
		MaxAge:   maxAge,
		Secure:   secure,
	}
}

// legacyCookiePath 는 탑재 전 판이 구운 쿠키의 Path 다. 이 범위의 쿠키는 같은 호스트의 모든 포트 · 경로로 실리므로 굽지 않고
// 보이는 대로 지운다(grantCookie · dropCookie).
const legacyCookiePath = "/"

// seeOther 는 303 과 함께 **상대 참조**를 Location 에 싣는다.
//
// ★ **http.Redirect 를 안 쓴다.** 그 함수는 상대 URL 을 받아도 요청 경로 기준으로
// 절대화해서 내보낸다(net/http server.go 의 olddir+url → path.Clean). 그래서 `./` 를
// 줘도 `/` 가 나가고, 접두를 벗기는 리버스 프록시 뒤에서 그 값은 접두 **밖**으로
// 떨어진다 — 로그인은 성공했는데 화면을 못 보는 그 결함이다.
//
// ★ **to 는 절대경로로 준다.** 상대화는 여기서 한 번만 한다. 호출자가 `../` 를 손으로
// 박으면 새 라우트가 깊이를 바꿀 때 조용히 틀리고, 그 값이 http.Redirect 를 지나며
// 절대화되면 틀린 사실조차 안 보인다(web/actions.go 가 정확히 그 모양이었다).
//
// ★ 본문을 안 쓴다. http.Redirect 는 GET 에 <a href> 한 줄을 붙이는데, 303 을 못 따르는
// 옛 클라이언트를 위한 것이고 이 화면의 대상이 아니다.
func (s *server) seeOther(w http.ResponseWriter, r *http.Request, to string) {
	w.Header().Set("Location", judge.RelativeFrom(r.URL, to))
	w.WriteHeader(http.StatusSeeOther)
}

// handleLogin 은 폼 값을 받아 쿠키를 굽는다(이 파일 머리말의 두 갈래).
//
// GET 은 "/" 로 보낸다 — 사용자가 주소창에 칠 수 있는 URL 이라, 없으면 화면의
// 404("대시보드는 / 한 장이다")가 나와 혼란스럽다. 인증이 안 됐으면 거기서 폼을 만난다.
func (s *server) handleLogin(w http.ResponseWriter, r *http.Request) {
	if r.Method == http.MethodGet {
		s.seeOther(w, r, "/")
		return
	}
	if s.refusedCrossSite(w, r, "로그인", "로그인 화면의 폼에서 제출해라.") {
		return
	}
	// ★ 탑재 밖에서 온 제출(갱신 전에 연 탭의 폼)은 자격증명을 보기 전에 거절한다 - 여기서 로그인 코드를 바꾸면 그 한 번짜리 코드가 쿠키
	//   없이 사라진다(grantLoginCookie). 탑재 안으로 303 하지 않는다: 이 요청자는 아직 자격증명이 없어 탑재 이름을 알려 줄 수 없다 - 탑재
	//   밖의 거절 화면은 이름 없는 안내다(loginForm → landing, 그 스크립트가 이 브라우저가 아는 이름으로 탑재 보드에 넘어간다).
	if !cookieScopedRequest(r) {
		s.loginRefused(w, r, "이 주소에서는 로그인하지 않는다 - 보드 주소에서 다시 로그인해라", "/")
		return
	}
	// ★ 시도 한도의 요청자 겹이 본문 읽기 앞이다 - 잘못된 본문(파싱 실패 · 상한 초과)을 쏟는 쪽도 한도에 걸린다. 대상(로그인 이름)은
	//   본문에 있으므로 대상 · 서버 전체 겹은 파싱 뒤다(attemptGate).
	if !s.requesterAllowed(w, r, func(status int, why string) { s.loginRefusedStatus(w, r, status, why, "/") }) {
		return
	}
	// ★ 본문 상한을 **손으로** 건다. 이 경로는 세션 이전이라 withIdempotency 를 통째로
	// 건너뛰는데(멱등 키를 만들 세션이 없다) MaxBodyBytes 를 거는 자리가 거기뿐이다.
	// 안 걸면 ParseForm 의 기본값 10MiB 가 서고, 그러면 **아무나 칠 수 있는 무인증
	// 표면 하나가 인증을 통과한 REST 쓰기 전부의 10배**를 받는다 — 방향이 거꾸로다.
	r.Body = http.MaxBytesReader(w, r.Body, s.opt.MaxBodyBytes)
	if err := r.ParseForm(); err != nil {
		// 상한 초과도 여기로 온다. 사유를 나누지 않는 이유: 이 응답을 받는 것은 브라우저이고
		// 처방이 "다시 제출해라"로 같다. 크기 축은 /metrics 의 unauthorized 로 센다.
		s.loginRefused(w, r, "폼을 읽을 수 없다", "/")
		return
	}
	next := JudgeNext(r.PostFormValue("next"))
	login := strings.TrimSpace(r.PostFormValue("login"))
	// ★ 시도 한도가 모든 갈래(서버 토큰 · 로그인 코드 · 암호) 앞이다 - 어느 값이든 추측하는 쪽이 원장 조회 · 암호 해시를 이 속도 넘게
	//   못 돌린다. 암호 갈래는 로그인 이름도 대상 한도로 잰다(attemptGate).
	if !s.targetAllowed(w, r, AttemptTarget(login, ""), func(status int, why string) { s.loginRefusedStatus(w, r, status, why, next) }) {
		return
	}
	if login != "" {
		s.passwordLogin(w, r, login, r.PostFormValue("password"), next)
		return
	}
	got := strings.TrimSpace(r.PostFormValue("token"))
	// ★ FD_TOKEN 과 정확히 같은 값을 꼴보다 먼저 가른다(auth.SecretOf - 헤더의 pick 과 같은 한 자리). 예약 접두(fdl_)로 시작하는
	// 옛 FD_TOKEN 을 꼴로 먼저 보면 로그인 코드 교환으로 빠져 401 이다 - 헤더로는 통하는 같은 값이 폼에서만 막힌다.
	switch k := auth.SecretOf(s.opt.Token, got); {
	case k == auth.SharedSecret && s.opt.AuthMode != auth.ModeAccounts:
		s.grantLoginCookie(w, r, LoginCookieName, s.opt.Token)
		s.seeOther(w, r, next)
		return
	case k == auth.LoginCode:
		s.exchangeLoginCode(w, r, got, next)
		return
	}
	if s.opt.AuthMode == auth.ModeAccounts {
		if got == "" {
			s.loginRefused(w, r, "로그인 이름 · 암호나 로그인 코드를 적어라", next)
			return
		}
		s.loginRefused(w, r, "로그인 코드가 아니다 - 관리자에게 로그인 코드를 받아라. FD_TOKEN 은 화면 로그인에 못 쓴다(부트스트랩 전용)", next)
		return
	}
	// ★ 토큰이 없는 전환 단계 서버는 쿠키를 굽지 않는다. 구우면 나중에 토큰을 켰을 때 그 쿠키가
	// **틀린 자격증명**이 되어, 브라우저가 폼이 아니라 거절을 만난다.
	if s.opt.Token == "" {
		s.seeOther(w, r, next)
		return
	}
	if got == "" {
		s.loginRefused(w, r, "토큰이나 로그인 코드를 적어라", next)
		return
	}
	s.loginRefused(w, r, "토큰이 일치하지 않는다", next)
}

// grantLoginCookie 는 로그인 성공이 굽는 쿠키 한 벌이다: 고른 쿠키를 굽고 다른 하나를 지운다. 로그인 갈래(FD_TOKEN · 로그인 코드 ·
// 암호 · 초대 · 재설정)가 이 한 자리를 쓴다. 탑재의 한 마디 경로가 아니면 굽지 않는다(grantCookie) - 그래서 자격증명을 쓰는 처리기는
// 쓰기 **앞에서** 그 자리인지 먼저 잰다(cookieScopedRequest, 아니면 탑재 안의 폼으로 되돌린다). 로그인 코드 · 초대 · 재설정 링크를
// 써 버린 뒤 쿠키를 못 구우면 그 한 번짜리 값이 헛되이 사라진다.
//
// ★ 둘 다 남기지 않는다. auth.pick 은 세션 쿠키를 옛 쿠키보다 먼저 집으므로, 낡은(철회 · 만료된) 세션 쿠키가 남은 브라우저는
// FD_TOKEN 으로 로그인해도 그 세션 쿠키에 가려 303 뒤 다시 401 이다. 반대로 세션 로그인 뒤 남은 옛 쿠키는 FD_TOKEN 원값을
// 브라우저에 둔 채다.
func (s *server) grantLoginCookie(w http.ResponseWriter, r *http.Request, name, value string) {
	other := SessionCookieName
	if name == SessionCookieName {
		other = LoginCookieName
	}
	s.grantCookie(w, r, name, value, cookieMaxAge(name))
	s.dropCookie(w, r, other)
}

// exchangeLoginCode 는 로그인 코드를 화면 세션으로 바꾼다. 옛 쿠키는 지운다(grantLoginCookie).
func (s *server) exchangeLoginCode(w http.ResponseWriter, r *http.Request, code, next string) {
	if s.st == nil {
		s.loginRefused(w, r, "이 서버는 계정 원장이 없어 로그인 코드를 못 바꾼다", next)
		return
	}
	got, err := s.st.ExchangeLoginCode(r.Context(), code, r.UserAgent(), s.now)
	if errors.Is(err, store.ErrLoginCodeRefused) {
		s.loginRefused(w, r, store.ErrLoginCodeRefused.Error(), next)
		return
	}
	if err != nil {
		s.fail(w, r, err)
		return
	}
	s.grantLoginCookie(w, r, SessionCookieName, got.Cookie)
	s.seeOther(w, r, next)
}

// passwordLogin 은 로그인 이름 · 암호로 화면 세션을 연다. 옛 쿠키는 지운다(grantLoginCookie).
//
// ★ 없는 계정 · 암호 없는 계정 · 꺼진 계정도 같은 비용의 해시를 돈다(auth.VerifyPasswordOrDummy) - 응답 시간이 계정의 있고 없음을
// 말하지 않게. 거절 문장도 하나다(store.ErrPasswordRefused). 암호를 잰 해시가 잠금 안에서 그대로일 때만 세션이 선다
// (store.PasswordLogin) - 그사이 재설정 · 끄기가 커밋됐으면 옛 암호로는 안 열린다.
func (s *server) passwordLogin(w http.ResponseWriter, r *http.Request, login, password, next string) {
	if s.st == nil {
		s.loginRefused(w, r, "이 서버는 계정 원장이 없어 암호로 로그인할 수 없다", next)
		return
	}
	c, err := s.st.PasswordCandidate(r.Context(), login)
	if err != nil {
		s.fail(w, r, err)
		return
	}
	ok, err := s.verifyPassword(r.Context(), c.Hash, password)
	if err != nil {
		cl := ClassifyError(err)
		s.loginRefusedStatus(w, r, cl.Status, cl.Message, next)
		return
	}
	if !ok {
		s.loginRefused(w, r, store.ErrPasswordRefused.Error(), next)
		return
	}
	got, err := s.st.PasswordLogin(r.Context(), c, r.UserAgent(), s.now)
	if errors.Is(err, store.ErrPasswordRefused) {
		s.loginRefused(w, r, store.ErrPasswordRefused.Error(), next)
		return
	}
	if err != nil {
		s.fail(w, r, err)
		return
	}
	s.grantLoginCookie(w, r, SessionCookieName, got.Cookie)
	s.seeOther(w, r, next)
}

// refusedCrossSite 는 출처를 대조하고, 아니면 403 을 내고 **참**을 돌려준다.
//
// ★ 출처 대조를 **직접** 부르는 이유. withScreenWrite 는 게이트 사슬에서 withAuth
// 안쪽이라 이 두 경로(게이트 **앞**에서 갈라진다)에는 안 걸린다.
//
// ★ 헬퍼로 접은 이유. 로그인과 로그아웃이 문구 둘만 다른 같은 블록을 각자 갖고 있었다.
// 사본이 둘이면 한쪽만 고쳐지고, CSRF 방어가 한쪽만 열린 상태는 "잠겨 있다"고 믿게
// 만들어서 안 잠근 것보다 나쁘다(api.go 의 Fallback 주석이 세운 그 규율).
func (s *server) refusedCrossSite(w http.ResponseWriter, r *http.Request, what, guidance string) bool {
	v := s.screenOrigin(r)
	if v.OK {
		return false
	}
	s.writeError(w, r, Classified{
		Status: http.StatusForbidden, Code: "cross_site_write_refused",
		Message:  what + "의 출처가 이 화면이 아니다 — " + v.Reason,
		Guidance: guidance,
	})
	return true
}

// grantCookie 는 쿠키 하나를 탑재 범위로 굽고 같은 이름의 옛(Path=/) 쿠키를 지운다. 이 요청이 탑재의 한 마디 경로가 아니면
// 아무것도 안 한다(cookieScoped) - Path 없이 구운 쿠키가 다른 범위(Path=/ 이거나 /invite 같은 엉뚱한 디렉터리)에 앉으면
// 같은 호스트의 다른 포트로 실린다. 닫힌 쪽이다: 못 구우면 다시 로그인한다.
//
// ★ Secure 판정과 쿠키 꼴은 굽기 · 지우기가 한 함수(writeCookie)를 쓴다 - 두 자리에 살면 한쪽만 고쳐지고, 그러면 로그아웃이 로그인과
// **다른 속성**의 쿠키를 내 브라우저가 원본을 안 지운다.
func (s *server) grantCookie(w http.ResponseWriter, r *http.Request, name, value string, maxAge int) {
	if !cookieScopedRequest(r) {
		return
	}
	s.writeCookie(w, r, name, value, maxAge, "")
	s.writeCookie(w, r, name, "", -1, legacyCookiePath)
}

// dropCookie 는 이 이름의 쿠키를 지운다: 옛(Path=/) 것은 늘, 탑재 범위의 것은 이 요청이 그 범위를 가리킬 때(cookieScoped). MaxAge<0
// 이 삭제다. 값도 비운다 — 둘 중 하나만 하면 브라우저에 따라 남는다.
func (s *server) dropCookie(w http.ResponseWriter, r *http.Request, name string) {
	s.writeCookie(w, r, name, "", -1, legacyCookiePath)
	if cookieScopedRequest(r) {
		s.writeCookie(w, r, name, "", -1, "")
	}
}

// writeCookie 는 이 요청의 전송에 맞는 쿠키 한 줄을 싣는다.
//
// ★ 쿠키를 싣는 응답은 캐시에 남기지 않는다(Cache-Control: no-store). 공유 캐시 · 프록시가 Set-Cookie 를 실은 303 을 담아 두면
// 다른 사람이 같은 응답(자격증명)을 받거나, 지우는 응답 대신 옛 응답이 재생된다. 부트스트랩 응답과 같은 규율이다.
func (s *server) writeCookie(w http.ResponseWriter, r *http.Request, name, value string, maxAge int, path string) {
	w.Header().Set("Cache-Control", "no-store")
	http.SetCookie(w, LoginCookie(name, value, maxAge,
		auth.CookieSecure(s.opt.TLS, r.TLS != nil, r.Header.Get("X-Forwarded-Proto")), path))
}

// handleLogout 은 화면 세션을 끝내고 쿠키를 지운다.
//
// ★ 세션 쿠키면 원장의 행을 지우고(다음 요청부터 401), 커밋 뒤 신호가 그 세션의 열린 스트림(/events)을 끊는다. 옛 쿠키(FD_TOKEN)는
// 이 브라우저의 쿠키만 지운다 - FD_TOKEN 자체는 유효한 채로 남는다(바꾸는 길은 FD_TOKEN 을 바꾸고 서버를 다시 띄우는 것).
// ★ 같은 이름의 세션 쿠키가 값이 다르게 여럿 오면(탑재 것과 옛 Path=/ 것) **모두** 끝낸다 - 하나만 끝내면 남은 것으로 같은 계정이 돌아온다.
// ★ 탑재 밖에서 온 로그아웃(갱신 전에 연 탭)은 그 요청에 실린 옛 쿠키의 세션을 끝내고 옛 쿠키를 지운 뒤, 탑재 안의 로그아웃으로 잇는
// 안내 화면을 낸다(landing - 스크립트가 탑재 안으로 POST 한다). 탑재 쿠키는 이 요청에 안 실리고 여기서 지울 수도 없다 - 탑재 이름을 이
// 요청자에게 알려 주지 않으므로 303 으로 잇지 않는다.
func (s *server) handleLogout(w http.ResponseWriter, r *http.Request) {
	if s.refusedCrossSite(w, r, "로그아웃", "서버 보드 머리의 로그아웃 단추를 눌러라.") {
		return
	}
	if sessions, _ := cookieValues(r, SessionCookieName); s.st != nil {
		for _, v := range sessions {
			if k, ok := auth.KindOf(v); ok && k == auth.SessionToken {
				if _, _, err := s.st.EndWebSession(r.Context(), auth.Hash(v)); err != nil {
					// 원장이 세션을 못 지웠는데 쿠키만 지우면 「로그아웃했다」고 믿게 된다 - 그 세션 값은 아직 통한다.
					s.fail(w, r, err)
					return
				}
			}
		}
	}
	s.dropCookie(w, r, SessionCookieName)
	s.dropCookie(w, r, LoginCookieName)
	if mountOf(r) == "" && s.opt.Screens != nil && JudgeLoginScreen(r.Header.Get("Accept")) {
		s.landing(w, r, http.StatusOK)
		return
	}
	s.seeOther(w, r, "/")
}

// loginRefused 는 거절을 폼으로 되돌린다.
//
// ★ 상태코드는 401 이다. 200 으로 내면 "로그인 실패"가 성공과 같은 코드로 보이고,
// /metrics 의 unauthorized 축과 어긋난다.
//
// ★ **시도한 토큰 값을 안 싣는다.** LoginView 에 그 필드가 없는 것이 그 규율의 자리다.
//
// ★ Action 을 여기서도 계산한다. 이 자리의 요청 경로는 폼이 제출된 경로이므로 언제나
// 라우트 그대로인 `/login` 이고(다른 자리로 간 제출은 이 핸들러에 아예 안 닿는다 —
// 세션 이전 경로가 아니라 withAuth 가 먼저 401 을 낸다), JudgeLoginAction 이 거기서
// 깊이 0 을 내 `./login` 을 돌려준다. 즉 재시도 폼도 같은 자리를 가리킨다.
// 상수로 박지 않는 이유는 같은 계산이 두 벌이 되지 않게 하기 위해서다.
func (s *server) loginRefused(w http.ResponseWriter, r *http.Request, why, next string) {
	s.loginRefusedStatus(w, r, http.StatusUnauthorized, why, next)
}

// loginRefusedStatus 는 loginRefused 와 같고 상태 코드만 고른다(시도 한도의 429 · 해시 자리의 503 도 같은 폼으로 되돌린다). 401 만
// unauthorized 로 센다 - 429 는 부른 쪽이 rate_limited 로 셌다.
func (s *server) loginRefusedStatus(w http.ResponseWriter, r *http.Request, status int, why, next string) {
	if status == http.StatusUnauthorized {
		s.met.incUnauthorized()
	}
	if s.loginForm(w, r, status, why, next) {
		return
	}
	code := "unauthorized"
	switch status {
	case http.StatusUnauthorized:
		w.Header().Set("WWW-Authenticate", `Bearer realm="flightdeck"`)
	case http.StatusTooManyRequests:
		code = "attempt_rate_limited"
	default:
		code = "attempt_busy"
	}
	s.writeError(w, r, Classified{
		Status: status, Code: code,
		Message:  why,
		Guidance: UnauthorizedGuidance(s.opt.AuthMode),
	})
}

// loginForm 은 로그인 폼을 그 상태 코드로 그린다. 화면 렌더러가 없거나 소비자가 HTML 을 안 받으면(JudgeLoginScreen) 거짓이다 -
// 부르는 쪽이 JSON 을 낸다. 게이트의 401(refuseAuth)과 로그인 거절(loginRefused)이 이 한 자리를 쓴다.
//
// ★ Action 은 여기서 계산한다(JudgeLoginAction). 이 폼은 뿌리가 아닌 경로에서도 뜨므로 문서 URL 의 깊이만큼 거슬러 올라가야
// 한다 - 박아 두면 /actions/login 같은 없는 자리를 가리키고 그 자리도 다시 401 이다.
//
// ★ 원장이 있는 서버는 로그인 이름 · 암호 폼을 먼저 보인다(Password) - 로그인 코드 · 서버 토큰 칸은 접혀 있다.
func (s *server) loginForm(w http.ResponseWriter, r *http.Request, status int, why, next string) bool {
	if s.opt.Screens == nil || !JudgeLoginScreen(r.Header.Get("Accept")) {
		return false
	}
	// ★ 로그인 폼은 탑재 안에서만 선다 - 탑재 밖에서 구운 쿠키는 탑재 범위에 앉지 못하고, 폼을 탑재 안으로 제출하게 하면 그 action 이 자격증명
	//   없는 요청자에게 탑재 이름을 알린다. 탑재 밖은 이름 없는 안내다(landing). 상태 코드는 그대로다(401 이 지표에 남는다).
	if mountOf(r) == "" {
		s.landing(w, r, status)
		return true
	}
	s.render(w, r, status, LoginView{Error: why, Next: next, Action: JudgeLoginAction(r.URL.EscapedPath()), Password: s.st != nil})
	return true
}
