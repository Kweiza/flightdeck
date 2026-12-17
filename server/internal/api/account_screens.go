package api

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"path"
	"strconv"
	"strings"
	"time"

	"github.com/kweiza/flightdeck/internal/auth"
	"github.com/kweiza/flightdeck/internal/blob"
	"github.com/kweiza/flightdeck/internal/judge"
	"github.com/kweiza/flightdeck/internal/mail"
	"github.com/kweiza/flightdeck/internal/screen"
	"github.com/kweiza/flightdeck/internal/service"
	"github.com/kweiza/flightdeck/internal/store"
)

// 계정 화면 - 초대 가입 · 암호 정하기 · 기기 승인 · 관리(설계 「관리자 화면」).
//
// ★ 이 표면이 api 에 있는 까닭. 화면마다 자격증명(초대 · 재설정 토큰 · 세션 쿠키) · 시도 한도 · 쿠키 굽기 · 원장 쓰기가 붙는다 - 그것들을
// 아는 자리가 여기다. web 은 그리기만 한다(Options.Screens, 값 꼴은 internal/screen).
//
// ★ 주체 판정은 두 번이고 같은 함수다(auth.JudgeAccountScreen). 요청 앞에서 빨리 거르고(requireScreen), 쓰기 Tx 안에서 지금 주체로
// 다시 잰다(store.Actor 의 Permit = auth.RequireScreen) - 그사이 강등 · 로그아웃이 커밋되면 쓰기는 아무것도 안 바꾼다. 멱등 재생도 같은
// 판정을 지금 주체로 다시 지난다(withIdempotency 의 AccountScreenWrite).
//
// ★ 비밀(초대 · 재설정 링크, 대기 중인 사람 코드)을 싣는 응답과 그 경로의 오류는 캐시 · Referer 로 새지 않는다(secretPageHeaders). 경로에
// 토큰이 있는 화면(/invite/<토큰> · /reset/<토큰>)은 로그 · 지표에 라우트 패턴만 남는다(resolveRoute) - 원 경로를 싣지 않는다.

// secretPageHeaders 는 계정 화면 응답의 머리다. 비밀을 싣는 응답(링크 · 코드)이 공유 캐시 · 브라우저 기록 · 다른 사이트의 Referer · 남의
// 틀(frame)로 새지 않게 한다. 오류 응답에도 같은 머리를 단다 - 그 경로 자체가 토큰을 싣는다.
//
// ★ Referrer-Policy 는 strict-origin 이다 - no-referrer 가 아니다. Referer 에는 출처만 실리므로(경로 · 쿼리 없음) 경로의 토큰은 안
// 샌다. no-referrer 면 브라우저가 이 문서의 폼 POST 에 `Origin: null` 을 싣는다(Fetch 규격 「append a request Origin header」 - GET ·
// HEAD 가 아닌 요청의 Origin 은 문서의 Referrer-Policy 를 따른다). 그러면 같은 출처 대조(JudgeScreenOrigin)가 그 화면의 모든 폼(로그인 ·
// 가입 · 암호 정하기 · 기기 승인 · 관리)을 403 으로 막는다. strict-origin 이 Origin 을 null 로 접는 것은 https 문서가 http 로 보낼
// 때뿐이다(그때 막히는 것이 맞다).
func secretPageHeaders(h http.Header) {
	h.Set("Cache-Control", "no-store")
	h.Set("Referrer-Policy", "strict-origin")
	h.Set("X-Frame-Options", "DENY")
	h.Set("Content-Security-Policy", "frame-ancestors 'none'")
}

// ★ 탑재 이름 마디(`/fd-<포트>-<꼬리>/…`, 겹쳐 여럿이어도)를 앞에 둔 꼴도 비밀이다(dropMountSegment): 정규화하면 탑재 아래 비밀 경로가 되는 꼴(`/x/../fd-80/invite/…`)은
// 탑재 층(withMount)이 정규 꼴만 벗기므로 여기 탑재 이름을 단 채로 오고, 그대로 두면 mux 의 301 이 Location 에 토큰을 다시 싣는다.
//
// JudgeSecretPath 는 이 경로가 토큰을 싣는 계정 화면 경로인가(secret)와, 그렇다면 정규화된 꼴인가(canonical)다. 순수 함수다.
// decoded 는 푼 경로(r.URL.Path), escaped 는 이스케이프된 경로(r.URL.EscapedPath)다. 뿌리의 `/invite/` · `/reset/` 이거나, 정규화하면
// 그리 되는 꼴이 비밀이다. 정규화는 두 눈으로 잰다: 푼 경로를 정리한 것(`//invite/…` · `/x/../reset/…`)과, mux 처럼 이스케이프된
// 경로를 먼저 정리한 뒤 푼 것이다 - mux 는 `%2F` 를 품은 마디를 한 마디로 보고 `..` 로 걷어 내므로(`/x%2Fy/../invite/…` 의 301 은
// `/invite/…` 로 간다) 푼 경로를 정리한 값(`/x/invite/…`)만 보면 그 리다이렉트를 놓친다. 경로 가운데의 같은 이름 마디
// (`/api/v1/counters/reset/…`)는 어느 눈으로도 뿌리가 안 되므로 그 라우트를 건드리지 않는다.
func JudgeSecretPath(decoded, escaped string) (secret, canonical bool) {
	return judgePathUnder(decoded, escaped, func(q string) bool {
		q = dropMountSegment(q)
		return strings.HasPrefix(q, InvitePathPrefix) || strings.HasPrefix(q, ResetPathPrefix)
	})
}

// judgePathUnder 는 경로가 rooted 가 고르는 뿌리 아래이거나 정리하면 그리 되는 꼴인가(under)와, 그렇다면 정리할 것이 없는 꼴인가
// (canonical)다. 순수 함수다. 비밀 경로(JudgeSecretPath)와 화면 경로(JudgeScreenPathShape)가 같은 두 눈으로 잰다 - 푼 경로를 정리한 것과,
// mux 처럼 이스케이프된 경로를 먼저 정리한 뒤 푼 것이다(mux 는 `%2F` 를 품은 마디를 한 마디로 보고 `..` 로 걷어 낸다).
func judgePathUnder(decoded, escaped string, rooted func(string) bool) (under, canonical bool) {
	muxView, err := url.PathUnescape(path.Clean(escaped))
	if err != nil {
		return true, false // 풀 수 없는 꼴은 뿌리 아래로 보고 끊는다 - 어느 라우트로 갈지 이 판정이 모른다
	}
	if !rooted(decoded) && !rooted(path.Clean(decoded)) && !rooted(muxView) {
		return false, true
	}
	// 정규화 여부는 푼 경로로 잰다: 이스케이프된 경로의 날 `.` · `..` · `//` 는 풀어도 그대로 남으므로, mux 가 정리할 꼴이면 푼 경로도 정리된다.
	// 끝 `/` 도 정리할 거리다(path.Clean 이 걷는다) - 두 뿌리 아래 라우트에는 `/` 로 끝나는 것이 없다.
	return true, path.Clean(decoded) == decoded
}

// withSecretPaths 는 사슬의 가장 바깥이다. 토큰을 싣는 경로의 응답은 어느 층이 내든(전송 관문 · 한도 · 인증 · mux 의 정규화) 캐시 ·
// Referer · 틀 금지 머리를 단다 - 핸들러 안에서만 달면 앞 층의 거절과 mux 의 경로 정규화 리다이렉트가 그 머리 없이 나간다. 꼴 판정(404)은
// 이 층이 아니라 전송 관문 바로 안(withSecretPathShape)이다.
func (s *server) withSecretPaths(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if secret, _ := JudgeSecretPath(r.URL.Path, r.URL.EscapedPath()); secret {
			secretPageHeaders(w.Header())
		}
		next.ServeHTTP(w, r)
	})
}

// withSecretPathShape 는 토큰을 싣는 경로의 정규화되지 않은 꼴을 404 로 끊는다: mux 의 301 은 Location 에 그 토큰을 다시 싣는다. 토큰 한
// 마디가 아닌 깊이(`/invite/<토큰>/x`)도 404 다(isSecretTokenPath) - 그 경로는 세션 이전이 아니라 인증 게이트의 401 로그인 폼에 닿고,
// 폼의 next · 로그인 뒤 303 Location 이 그 토큰을 되비춘다.
//
// ★ 전송 관문(withTransport) **안쪽**이다 - 바깥이면 범위 밖 피어 · 받지 않는 Host 의 비정규 비밀 경로가 403 transport_refused 대신
// 404 를 받고 전송 거절 계수 · 인계철선에서 빠진다(「모든 경로가 관문을 지난다」가 틀린 말이 된다). 한도 · 인증보다는 바깥이다.
func (s *server) withSecretPathShape(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		secret, canonical := JudgeSecretPath(r.URL.Path, r.URL.EscapedPath())
		if secret && (!canonical || !isSecretTokenPath(r.URL.Path)) {
			http.NotFound(w, r)
			return
		}
		next.ServeHTTP(w, r)
	})
}

// AccountScreenWrite 는 이 요청이 계정 화면의 쓰기인가와 그 화면이 요구하는 주체다. 순수 함수다. 멱등 재생이 이것으로 화면 판정을
// 다시 잰다 - 핸들러 앞의 판정(requireScreen)과 같은 경로 집합이다.
func AccountScreenWrite(method, path string) (auth.ScreenNeed, bool) {
	if method != http.MethodPost {
		return 0, false
	}
	switch {
	case path == devicePreviewPath || path == deviceApprovePath:
		return auth.NeedAccount, true
	case strings.HasPrefix(path, adminActionPrefix):
		return auth.NeedAdmin, true
	}
	return 0, false
}

// invitePostPath · resetPostPath 는 초대 · 재설정 폼이 제출되는 탑재 안의 한 마디 경로다(linkForm - 토큰은 숨은 칸).
const (
	invitePostPath = "/invite"
	resetPostPath  = "/reset"
)

// linkResubmit 은 쿠키를 굽지 못하는 자리(갱신 전에 그린 폼)로 온 초대 · 재설정 제출의 사유다. 링크를 쓰지 않고 폼을 탑재 안으로 다시 그린다.
const linkResubmit = "이 폼은 갱신 전에 그려져 로그인을 이어 줄 수 없다 - 링크는 아직 쓰지 않았다. 다시 제출해라"

// adminActionPrefix 는 관리 화면 쓰기의 뿌리다.
const adminActionPrefix = "/actions/admin/"

// adminProjectRemovePath 는 관리 화면의 프로젝트 지우기다(세기 → 확인 두 단계).
const adminProjectRemovePath = "/actions/admin/project-remove"

// adminAttachmentPurgePath 는 관리 화면의 첨부 지우기다(세기 → 확인 두 단계).
const adminAttachmentPurgePath = "/actions/admin/attachment-purge"

// render 는 계정 화면 하나를 그 상태 코드로 그린다. 렌더러가 없으면 JSON 오류로 접는다.
func (s *server) render(w http.ResponseWriter, r *http.Request, status int, v screen.View) {
	secretPageHeaders(w.Header())
	if s.opt.Screens == nil {
		if status < http.StatusBadRequest {
			status = http.StatusNotFound
		}
		s.writeError(w, r, Classified{Status: status, Code: "no_screen", Message: "이 서버는 계정 화면이 없다(화면 렌더러가 배선되지 않았다)"})
		return
	}
	s.opt.Screens.Render(w, r, status, v)
}

// rel 은 이 문서에서 to(서버 안 절대경로)로 가는 상대경로다(프록시 접두 뒤에서도 맞다).
func rel(r *http.Request, to string) string { return judge.RelativeFrom(r.URL, to) }

// renderResult 는 결과 한 장이다.
func (s *server) renderResult(w http.ResponseWriter, r *http.Request, status int, title, msg, back, backLabel string) {
	s.render(w, r, status, screen.Result{Title: title, Message: msg, Back: rel(r, back), BackLabel: backLabel})
}

// screenFail 은 하류 오류를 결과 한 장으로 옮긴다. 내부 오류는 원인 전문을 로그에만 남긴다(fail 과 같은 규율).
func (s *server) screenFail(w http.ResponseWriter, r *http.Request, err error, back, backLabel string) {
	c := ClassifyError(err)
	if c.Internal {
		s.logInternal(r, "계정 화면 처리 실패", err)
	}
	s.renderResult(w, r, c.Status, "하지 못했다", c.Message, back, backLabel)
}

// screenRefused 는 계정 화면 판정의 거절을 낸다. 로그인하면 풀리는 거절은 로그인 폼(401)이다.
func (s *server) screenRefused(w http.ResponseWriter, r *http.Request, v auth.ScreenVerdict) {
	if v.Login {
		s.met.incUnauthorized()
		if s.loginForm(w, r, http.StatusUnauthorized, v.Reason, JudgeNextFrom(r.Method, r.URL.RequestURI())) {
			return
		}
	}
	s.fail(w, r, &auth.ScreenRefusedError{Verdict: v})
}

// requireScreen 은 계정 화면의 표면 판정이다. 통과하지 못하면 응답까지 내고 거짓이다.
func (s *server) requireScreen(w http.ResponseWriter, r *http.Request, need auth.ScreenNeed) (auth.Principal, bool) {
	secretPageHeaders(w.Header())
	p := principal(r)
	if v := auth.JudgeAccountScreen(p, need); !v.OK {
		s.screenRefused(w, r, v)
		return p, false
	}
	if s.st == nil {
		s.writeError(w, r, noLedger)
		return p, false
	}
	return p, true
}

// screenActor 는 계정 화면 쓰기의 주체다 - 쓰기 Tx 안에서 같은 화면 판정을 지금 주체로 다시 지난다.
func screenActor(p auth.Principal, need auth.ScreenNeed) store.Actor {
	return store.Actor{Principal: p, Permit: auth.RequireScreen(need)}
}

// readForm 은 화면 폼을 읽는다(본문 상한을 건다 - 세션 이전 경로는 멱등 게이트의 상한을 안 탄다). 못 읽으면 응답까지 내고 거짓이다.
func (s *server) readForm(w http.ResponseWriter, r *http.Request, back, backLabel string) bool {
	r.Body = http.MaxBytesReader(w, r.Body, s.opt.MaxBodyBytes)
	if err := r.ParseForm(); err != nil {
		s.renderResult(w, r, http.StatusBadRequest, "폼을 읽을 수 없다", "다시 제출해라.", back, backLabel)
		return false
	}
	return true
}

// ─────────────────────────────────────────────────────────────────────────────
// 초대 가입 - GET /invite/{token} · POST /invite (자격증명 이전)
// ─────────────────────────────────────────────────────────────────────────────

func (s *server) handleInviteForm(w http.ResponseWriter, r *http.Request) {
	secretPageHeaders(w.Header())
	if s.st == nil {
		s.writeError(w, r, noLedger)
		return
	}
	if !s.attemptAllowed(w, r, LinkTarget(r.PathValue("token")), s.attemptResult(w, r)) {
		return
	}
	s.renderSignup(w, r, r.PathValue("token"), http.StatusOK, "", "", "")
}

// linkForm 은 초대 · 재설정 폼 제출의 앞단이다: 시도 한도 · 폼 읽기 · 링크 토큰. 거절이면 응답까지 내고 거짓이다.
//
// ★ 폼은 탑재 안의 한 마디 경로(POST /invite · /reset)로 오고 토큰은 숨은 칸(token)에 있다 - 그 경로에서 구운 쿠키만 탑재 범위에
// 앉는다(cookieScoped). 경로에 토큰을 실은 옛 꼴(POST /invite/{token} - 갱신 전에 그린 폼)도 받지만, 그 자리는 쿠키를 굽지 못하므로
// 부르는 쪽이 링크를 쓰기 전에 폼을 탑재 안으로 다시 그린다(scoped 거짓).
//
// ★ 시도 한도: 토큰이 경로에 있으면 본문 읽기 앞에서 세 겹을 다 잰다. 숨은 칸이면 요청자 겹을 본문 앞에서, 대상 · 서버 전체 겹을 파싱
// 뒤에 잰다(로그인과 같은 꼴) - 어느 쪽이든 잘못된 본문도 시도로 센다.
func (s *server) linkForm(w http.ResponseWriter, r *http.Request) (token string, scoped, ok bool) {
	token = r.PathValue("token")
	if token != "" {
		if !s.attemptAllowed(w, r, LinkTarget(token), s.attemptResult(w, r)) {
			return "", false, false
		}
	} else if !s.requesterAllowed(w, r, s.attemptResult(w, r)) {
		return "", false, false
	}
	if !s.readForm(w, r, "/", "처음으로") {
		return "", false, false
	}
	if r.PathValue("token") == "" {
		token = r.PostFormValue("token")
		if !s.targetAllowed(w, r, LinkTarget(token), s.attemptResult(w, r)) {
			return "", false, false
		}
	}
	return token, cookieScopedRequest(r), true
}

// attemptResult 는 시도 한도 거절을 결과 한 장으로 그린다.
func (s *server) attemptResult(w http.ResponseWriter, r *http.Request) func(int, string) {
	return func(status int, why string) { s.renderResult(w, r, status, "잠시 뒤에", why, "/", "처음으로") }
}

// renderSignup 은 가입 폼을 그린다. 초대를 못 쓰면 그 사유 한 장(404)이다 - 못 쓰는 까닭을 가르지 않는다(store.ErrInviteRefused).
func (s *server) renderSignup(w http.ResponseWriter, r *http.Request, token string, status int, why, login, display string) {
	f, err := s.st.InviteView(r.Context(), token, s.now())
	if err != nil {
		s.screenFail(w, r, err, "/", "처음으로")
		return
	}
	v := screen.Signup{Error: why, Action: s.screenAt(r, invitePostPath), Token: token, Role: f.Role, ExpiresAt: f.ExpiresAt, Login: login, DisplayName: display}
	for _, d := range f.Devices {
		v.Devices = append(v.Devices, screen.PendingDevice{UserCode: d.UserCode, Name: d.Name, IP: d.IP, RequestedAt: d.RequestedAt})
	}
	s.render(w, r, status, v)
}

// handleInviteAccept 는 초대로 계정을 만들고 그 계정으로 로그인한다. 가입 화면에서 사람이 고른 기기 하나만 함께 승인한다
// (store.AcceptInvite 의 ★).
func (s *server) handleInviteAccept(w http.ResponseWriter, r *http.Request) {
	secretPageHeaders(w.Header())
	if s.refusedCrossSite(w, r, "가입", "받은 초대 링크의 화면에서 제출해라.") {
		return
	}
	if s.st == nil {
		s.writeError(w, r, noLedger)
		return
	}
	token, scoped, ok := s.linkForm(w, r)
	if !ok {
		return
	}
	login := strings.TrimSpace(r.PostFormValue("login"))
	display := strings.TrimSpace(r.PostFormValue("display_name"))
	again := func(status int, why string) { s.renderSignup(w, r, token, status, why, login, display) }
	if !scoped {
		again(http.StatusConflict, linkResubmit)
		return
	}
	pw, ok := s.newPassword(r, again)
	if !ok {
		return
	}
	if err := auth.JudgeLogin(login); err != nil {
		again(http.StatusBadRequest, err.Error())
		return
	}
	// ★ 못 쓰는 초대는 해시(argon2) 앞에서 읽기로 거른다 - 틀린 토큰이 해시 자리 · 쓰기 잠금을 쓰지 못하게.
	if _, err := s.st.InviteView(r.Context(), token, s.now()); err != nil {
		s.screenFail(w, r, err, "/", "처음으로")
		return
	}
	hash, err := s.hashPassword(r.Context(), pw)
	if err != nil {
		s.screenFail(w, r, err, "/", "처음으로")
		return
	}
	got, err := s.st.AcceptInvite(r.Context(), store.SignupRequest{
		Token: token, Login: login, DisplayName: display, PasswordHash: hash,
		UserCode: r.PostFormValue("device"), UserAgent: r.UserAgent(),
	}, s.now)
	var refused *store.AccountRefusedError
	switch {
	case errors.As(err, &refused):
		again(http.StatusConflict, refused.Reason)
		return
	case err != nil:
		s.screenFail(w, r, err, "/", "처음으로")
		return
	}
	s.grantLoginCookie(w, r, SessionCookieName, got.Cookie)
	msg := fmt.Sprintf("%s 계정(%s)을 만들고 로그인했다.", got.Login, got.Role)
	switch {
	case got.Device.Approved:
		msg += fmt.Sprintf(" 기기 %s(%s)를 함께 승인했다 - 터미널의 fd login 이 곧 끝난다.", got.Device.Name, got.Device.UserCode)
	case got.DeviceRefusal != "":
		msg += " 고른 기기는 승인하지 못했다(" + got.DeviceRefusal + ") - 기기 승인 화면에서 터미널의 코드를 다시 쳐라."
	}
	s.renderResult(w, r, http.StatusOK, "가입했다", msg, "/", "보드")
}

// newPassword 는 폼의 두 암호 칸을 잰다. 거절이면 again 으로 폼을 다시 그리고 거짓이다.
func (s *server) newPassword(r *http.Request, again func(int, string)) (string, bool) {
	pw, pw2 := r.PostFormValue("password"), r.PostFormValue("password2")
	if pw != pw2 {
		again(http.StatusBadRequest, "두 암호 칸이 다르다")
		return "", false
	}
	if err := auth.JudgePassword(pw); err != nil {
		again(http.StatusBadRequest, err.Error())
		return "", false
	}
	return pw, true
}

// resetDoneMessage 는 재설정 결과 화면의 글이다. 순수 함수다. 끊은 기기 토큰과 지운 승인 대기 기기 요청을 따로 알린다 - 승인만 해 두고
// 아직 토큰을 안 받은 fd login 은 기기 토큰이 없어도 다시 해야 한다.
func resetDoneMessage(got store.ResetResult) string {
	msg := fmt.Sprintf("%s 계정의 암호를 바꾸고 로그인했다. 다른 브라우저의 로그인은 모두 끝났다.", got.Login)
	if got.RevokedDevices > 0 {
		msg += fmt.Sprintf(" 이 계정의 기기 %d 대도 끊었다 - 계속 쓸 기기에서 fd login 을 다시 해라.", got.RevokedDevices)
	}
	if got.DroppedCodes > 0 {
		msg += fmt.Sprintf(" 승인해 두고 아직 토큰을 안 받은 기기 요청 %d 개도 지웠다 - 그 기기에서 fd login 을 처음부터 다시 해라.", got.DroppedCodes)
	}
	return msg
}

// ─────────────────────────────────────────────────────────────────────────────
// 암호 정하기 - GET /reset/{token} · POST /reset (자격증명 이전)
// ─────────────────────────────────────────────────────────────────────────────

func (s *server) handleResetForm(w http.ResponseWriter, r *http.Request) {
	secretPageHeaders(w.Header())
	if s.st == nil {
		s.writeError(w, r, noLedger)
		return
	}
	if !s.attemptAllowed(w, r, LinkTarget(r.PathValue("token")), s.attemptResult(w, r)) {
		return
	}
	s.renderReset(w, r, r.PathValue("token"), http.StatusOK, "")
}

func (s *server) renderReset(w http.ResponseWriter, r *http.Request, token string, status int, why string) {
	f, err := s.st.ResetView(r.Context(), token, s.now())
	if err != nil {
		s.screenFail(w, r, err, "/", "처음으로")
		return
	}
	s.render(w, r, status, screen.Reset{Error: why, Action: s.screenAt(r, resetPostPath), Token: token, Login: f.Login, ExpiresAt: f.ExpiresAt, LiveDevices: f.LiveDevices})
}

// handleResetConsume 은 재설정 링크로 암호를 정하고, 그 계정의 앞선 화면 세션과 기기 토큰을 모두 끝내고(열린 스트림도 끊는다), 새
// 세션으로 로그인한다.
func (s *server) handleResetConsume(w http.ResponseWriter, r *http.Request) {
	secretPageHeaders(w.Header())
	if s.refusedCrossSite(w, r, "암호 정하기", "받은 재설정 링크의 화면에서 제출해라.") {
		return
	}
	if s.st == nil {
		s.writeError(w, r, noLedger)
		return
	}
	token, scoped, ok := s.linkForm(w, r)
	if !ok {
		return
	}
	again := func(status int, why string) { s.renderReset(w, r, token, status, why) }
	if !scoped {
		again(http.StatusConflict, linkResubmit)
		return
	}
	pw, ok := s.newPassword(r, again)
	if !ok {
		return
	}
	if _, err := s.st.ResetView(r.Context(), token, s.now()); err != nil {
		s.screenFail(w, r, err, "/", "처음으로")
		return
	}
	hash, err := s.hashPassword(r.Context(), pw)
	if err != nil {
		s.screenFail(w, r, err, "/", "처음으로")
		return
	}
	got, err := s.st.ConsumeReset(r.Context(), token, hash, r.UserAgent(), s.now)
	if err != nil {
		s.screenFail(w, r, err, "/", "처음으로")
		return
	}
	s.grantLoginCookie(w, r, SessionCookieName, got.Cookie)
	s.renderResult(w, r, http.StatusOK, "암호를 정했다", resetDoneMessage(got), "/", "보드")
}

// ─────────────────────────────────────────────────────────────────────────────
// 기기 승인 - GET /device · POST /actions/device/{preview,approve} (계정 세션)
// ─────────────────────────────────────────────────────────────────────────────

func (s *server) deviceView(r *http.Request, why string, d *store.DeviceRequest) screen.Device {
	v := screen.Device{Error: why, PreviewAction: rel(r, devicePreviewPath), ApproveAction: rel(r, deviceApprovePath)}
	if d != nil {
		v.Preview = &screen.DevicePreview{UserCode: d.UserCode, Name: d.Name, IP: d.IP, RequestedAt: d.RequestedAt,
			ExpiresAt: d.ExpiresAt, Target: DescribeDeviceTarget(d.Target)}
	}
	return v
}

// DescribeDeviceTarget 은 승인하면 토큰이 달릴 기기를 사람 말로 적는다. 순수 함수다.
func DescribeDeviceTarget(t store.DeviceTarget) string {
	switch {
	case t.MachineID == "":
		return "새 기기로 들인다(" + t.Reason + ")"
	case t.Replaces:
		return "기존 기기 " + t.MachineID + " 의 토큰을 갈아 끼운다(" + t.Reason + ")"
	}
	return "기존 기기 " + t.MachineID + " 에 토큰을 단다(" + t.Reason + ")"
}

func (s *server) handleDeviceScreen(w http.ResponseWriter, r *http.Request) {
	if _, ok := s.requireScreen(w, r, auth.NeedAccount); !ok {
		return
	}
	s.render(w, r, http.StatusOK, s.deviceView(r, "", nil))
}

// deviceForm 은 기기 승인 두 쓰기의 앞부분이다(판정 · 폼 · 시도 한도). 사람 코드를 추측하는 계정이 원장 조회를 이 속도 넘게 못 돈다.
func (s *server) deviceForm(w http.ResponseWriter, r *http.Request) (auth.Principal, string, bool) {
	p, ok := s.requireScreen(w, r, auth.NeedAccount)
	if !ok {
		return p, "", false
	}
	// ★ 시도 한도가 본문 읽기 앞이다 - 대상(계정)이 주체에서 정해지므로 세 겹을 다 잰다.
	if !s.attemptAllowed(w, r, AttemptTarget("", p.AccountID), func(status int, why string) {
		s.render(w, r, status, s.deviceView(r, why, nil))
	}) {
		return p, "", false
	}
	if !s.readForm(w, r, DeviceVerifyPath, "기기 승인") {
		return p, "", false
	}
	return p, r.PostFormValue("user_code"), true
}

// deviceRefused 는 기기 승인의 거절을 코드 입력 단계로 되돌린다(원장의 거절 문장은 비밀을 안 싣는다).
func (s *server) deviceRefused(w http.ResponseWriter, r *http.Request, err error) {
	var refused *store.AccountRefusedError
	if !errors.As(err, &refused) {
		s.screenFail(w, r, err, DeviceVerifyPath, "기기 승인")
		return
	}
	s.render(w, r, ClassifyError(err).Status, s.deviceView(r, refused.Reason, nil))
}

func (s *server) handleDevicePreview(w http.ResponseWriter, r *http.Request) {
	p, code, ok := s.deviceForm(w, r)
	if !ok {
		return
	}
	d, err := s.st.PreviewDeviceCode(r.Context(), code, p.AccountID, s.now())
	if err != nil {
		s.deviceRefused(w, r, err)
		return
	}
	s.render(w, r, http.StatusOK, s.deviceView(r, "", &d))
}

func (s *server) handleDeviceApprove(w http.ResponseWriter, r *http.Request) {
	p, code, ok := s.deviceForm(w, r)
	if !ok {
		return
	}
	d, err := s.st.ApproveDeviceCode(r.Context(), code, screenActor(p, auth.NeedAccount), s.now)
	if err != nil {
		s.deviceRefused(w, r, err)
		return
	}
	s.renderResult(w, r, http.StatusOK, "승인했다",
		fmt.Sprintf("기기 %s(%s)를 내 기기로 승인했다 - 터미널의 fd login 이 곧 끝난다.", d.Name, d.UserCode), "/", "보드")
}

// ─────────────────────────────────────────────────────────────────────────────
// 관리 - GET /admin · POST /actions/admin/* (관리자 계정 세션)
// ─────────────────────────────────────────────────────────────────────────────

// adminNotices 는 관리 화면이 받는 notice 코드 → 문장이다. 목록 밖의 코드는 아무것도 안 보인다(쿼리로 아무 글이나 화면에 싣지 않는다).
var adminNotices = map[string]string{
	"invite-revoked":    "초대를 거뒀다",
	"invite-unchanged":  "이미 거둔 초대다",
	"role":              "역할을 바꿨다 - 그 계정의 열린 화면은 다시 로그인한다(관리자에서 내렸으면 그 계정이 낸 안 쓴 링크도 끝났다)",
	"role-unchanged":    "이미 그 역할이다",
	"disabled":          "계정을 껐다 - 그 계정의 열린 화면 · 기기 스트림을 끊고, 그 계정이 내거나 받은 안 쓴 링크를 끝냈다",
	"enabled":           "계정을 켰다",
	"disable-unchanged": "이미 그 상태다",
	"device-revoked":    "기기 토큰을 철회했다 - 그 기기의 열린 스트림을 끊었다",
	"device-unchanged":  "이미 철회된 기기다",
	"project-removed":   "프로젝트를 지웠다",
	"attachment-purged": "첨부를 지웠다 - 원장 행 · 참조 · 바이트를 모두 지웠고 그 사실은 event 에 남았다",
	"pin":               "프로젝트를 고정했다",
	"unpin":             "프로젝트 고정을 풀었다",
	"archive":           "프로젝트를 보관했다",
	"unarchive":         "프로젝트를 되살렸다",
	// 첨부 상한(admin_attach_limits.go)
	"attach-limits":       "첨부 상한을 바꿨다 - 다음 올리기부터 이 값으로 잰다",
	"attach-limits-reset": "첨부 상한을 기동 환경값으로 되돌렸다",
}

// AdminNotice 는 notice · item 쿼리를 화면 한 줄로 옮긴다. 순수 함수다.
func AdminNotice(code, item string) string {
	n, ok := adminNotices[code]
	if !ok {
		return ""
	}
	if item = strings.TrimSpace(item); item != "" {
		n += " (" + clipRunes(item, 64) + ")"
	}
	return n
}

func clipRunes(s string, n int) string {
	r := []rune(s)
	if len(r) > n {
		return string(r[:n]) + "…"
	}
	return s
}

// adminKey 는 이 렌더의 멱등 키 접두다(screen.Admin.Key).
func (s *server) adminKey() string { return "admin:" + strconv.FormatInt(s.now().UnixNano(), 36) }

func (s *server) handleAdminScreen(w http.ResponseWriter, r *http.Request) {
	p, ok := s.requireScreen(w, r, auth.NeedAdmin)
	if !ok {
		return
	}
	v, err := s.adminView(r, p)
	if err != nil {
		s.screenFail(w, r, err, "/", "보드")
		return
	}
	q := r.URL.Query()
	v.Notice = AdminNotice(q.Get("notice"), q.Get("item"))
	s.render(w, r, http.StatusOK, v)
}

// adminView 는 관리 화면 한 장의 값이다(읽기만).
func (s *server) adminView(r *http.Request, p auth.Principal) (screen.Admin, error) {
	ctx := r.Context()
	v := screen.Admin{Base: rel(r, "/"), Key: s.adminKey(), SelfID: p.AccountID, Settings: s.adminSettings(r.Context()),
		AttachLimits: AdminAttachLimitsView(s.attachments().LimitsState())}
	accounts, err := s.st.ListAccounts(ctx)
	if err != nil {
		return v, err
	}
	logins := map[string]string{}
	for _, a := range accounts {
		logins[a.ID] = a.Login
		v.Accounts = append(v.Accounts, screen.AdminAccount{ID: a.ID, Login: a.Login, DisplayName: a.DisplayName, Email: a.Email,
			Role: a.Role, Disabled: !a.DisabledAt.IsZero(), HasPassword: a.HasPassword, LiveDevices: a.LiveDevices, CreatedAt: a.CreatedAt})
	}
	invites, err := s.st.ListInvites(ctx, s.now())
	if err != nil {
		return v, err
	}
	for _, i := range invites {
		v.Invites = append(v.Invites, screen.AdminInvite{ID: i.ID, Role: i.Role, Email: i.Email, CreatedBy: i.CreatedByLogin,
			UsedBy: i.UsedByLogin, State: string(i.State), CreatedAt: i.CreatedAt, ExpiresAt: i.ExpiresAt})
	}
	devices, err := s.st.ListDevices(ctx, "")
	if err != nil {
		return v, err
	}
	for _, d := range devices {
		if !d.HasToken {
			continue // 훅이 등록한 옛 머신 - 철회할 토큰이 없다
		}
		v.Devices = append(v.Devices, screen.AdminDevice{ID: d.ID, Account: logins[d.AccountID], Name: d.Name, TokenPrefix: d.TokenPrefix,
			Live: d.RevokedAt.IsZero(), IssuedAt: d.IssuedAt, LastSeen: d.LastSeen, RevokedAt: d.RevokedAt})
	}
	projects, err := s.st.ListProjects(ctx)
	if err != nil {
		return v, err
	}
	for _, pr := range projects {
		v.Projects = append(v.Projects, screen.AdminProject{ID: pr.ID, Pinned: !pr.PinnedAt.IsZero(), Archived: !pr.ArchivedAt.IsZero(),
			Subprojects: rel(r, screen.SubprojectsPath(pr.ID))})
	}
	return v, nil
}

// adminSettings 는 서버 설정의 읽기 전용 표다. 값은 서버를 띄운 환경이 정한다 - 첨부 상한만 표 아래 폼으로 고친다(admin_attach_limits.go).
func (s *server) adminSettings(ctx context.Context) []screen.AdminSetting {
	mailer := "화면에 보이기(메일을 안 보낸다 - 링크를 관리자가 직접 전한다)"
	if _, ok := s.opt.Mailer.(mail.Screen); !ok {
		mailer = "메일로 보낸다(실패하면 화면에 보인다)"
	}
	out := []screen.AdminSetting{
		{Name: "인증 단계", Value: string(s.opt.AuthMode), Note: "FD_AUTH"},
		{Name: "가입", Value: "초대만", Note: "관리자가 낸 초대 링크로만 계정을 만든다"},
	}
	out = append(out, transportSettings(s.opt.TLS, s.met.transportRefused())...)
	return append(out,
		screen.AdminSetting{Name: "링크 전하기", Value: mailer},
		attachmentSetting(s.attachments().Limits(), s.attachments().Health()),
		attachmentUsageSetting(s.attachments().Usage(ctx)),
		screen.AdminSetting{Name: "요청 본문 상한", Value: strconv.FormatInt(s.opt.MaxBodyBytes, 10) + " 바이트"},
		screen.AdminSetting{Name: "시도 한도", Value: fmt.Sprintf("요청자마다 분당 %d회 · 계정마다 분당 %d회", attemptPerMinute, attemptTargetPerMinute)},
	)
}

// attachmentSetting 은 관리 화면 설정 표의 첨부 줄이다(지금 쓰는 값 - 근원 · 고치기는 표 아래 폼). 순수 함수다.
func attachmentSetting(l blob.Limits, h service.AttachmentHealth) screen.AdminSetting {
	v := fmt.Sprintf("그림 %s · 영상 %s · 파일 %s · 전체 %s", sizeText(l.Image), sizeText(l.Video), sizeText(l.File), sizeText(l.Total))
	note := "FD_ATTACH_IMAGE_MAX · FD_ATTACH_VIDEO_MAX · FD_ATTACH_FILE_MAX · FD_ATTACH_QUOTA"
	switch {
	case h.Code == service.CodeAttachmentsOff:
		note = "첨부가 꺼져 있다(FD_ATTACH_DIR 이 없거나 FD_ATTACH_QUOTA=0) - " + note
	case !h.OK:
		note = "첨부가 멈췄다(" + h.Code + ") - " + note
	}
	return screen.AdminSetting{Name: "첨부 상한", Value: v, Note: note}
}

// attachmentUsageSetting 은 관리 화면 설정 표의 첨부 사용량 줄이다(서로 다른 바이트의 합 - 전체 상한 FD_ATTACH_QUOTA 와 맞대는 값). 순수 함수다.
func attachmentUsageSetting(used int64, err error) screen.AdminSetting {
	if err != nil {
		return screen.AdminSetting{Name: "첨부 사용량", Value: "못 읽었다", Note: "원장을 읽지 못했다 - 서버 로그를 본다"}
	}
	v := strconv.FormatInt(used, 10) + " 바이트"
	if used >= blob.MiB {
		v += fmt.Sprintf(" (%.1f MiB)", float64(used)/float64(blob.MiB))
	}
	return screen.AdminSetting{Name: "첨부 사용량", Value: v, Note: "서로 다른 첨부 바이트의 합 - 전체 상한(FD_ATTACH_QUOTA)과 맞댄다"}
}

// sizeText 는 바이트 수를 MiB · GiB 로 보인다(나누어떨어지지 않으면 바이트).
func sizeText(n int64) string {
	switch {
	case n > 0 && n%blob.GiB == 0:
		return strconv.FormatInt(n/blob.GiB, 10) + " GiB"
	case n > 0 && n%blob.MiB == 0:
		return strconv.FormatInt(n/blob.MiB, 10) + " MiB"
	}
	return strconv.FormatInt(n, 10) + " 바이트"
}

// transportSettings 는 관리 화면 설정 표의 전송 세 줄이다: 전송 모드(FD_TLS) · 받는 Host 이름(FD_ALLOWED_HOSTS) · 이유별 전송 거절 수.
// 순수 함수다. refused 는 지표의 전송 거절 계수 사본이다(metrics.transportRefused).
//
// ★ 모드로 줄을 가르지 않는다 - 「평문인가」의 판정은 auth.PlaintextOnScreens 한 자리이고(띠 · 자리 문장), 이 표는 값을 있는 그대로
// 보인다. 다른 모드의 허용 이름은 기동 판정(auth.ParseTLS)이 막으므로 늘 비어 있다.
// ★ 거절 수는 이유 코드를 늘 다 싣는다(0 포함, /metrics 와 같은 순서 transportCodesOf) - 빠진 이유가 「0 건」인지 「안 잰다」인지 섞이지
// 않게. 주소 · Host 값은 계수에 없다.
func transportSettings(p auth.TLSPolicy, refused map[string]uint64) []screen.AdminSetting {
	mode := string(p.Mode)
	if mode == "" {
		mode = string(auth.TLSOff)
	}
	// 빈 목록을 「없음」으로 쓰면 값 칸이 먼저 읽혀 「아무 Host 도 안 받는다」로 보인다 - 적은 이름이 없다는 것만 말한다(받는 범위는 줄 설명).
	hosts := "적은 이름 없음"
	if len(p.Hosts) > 0 {
		hosts = strings.Join(p.Hosts, " · ")
	}
	counts := make([]string, 0, len(auth.TransportCodes()))
	for _, code := range transportCodesOf(refused) {
		counts = append(counts, code+" "+strconv.FormatUint(refused[code], 10))
	}
	return []screen.AdminSetting{
		{Name: "전송 모드", Value: mode, Note: "FD_TLS"},
		{Name: "받는 Host 이름", Value: hosts,
			Note: "FD_ALLOWED_HOSTS - plaintext-private 에서 받는 Host 이름이다(사설 IP · localhost 는 적지 않아도 받는다). 다른 모드는 Host 를 보지 않는다"},
		{Name: "전송 거절", Value: strings.Join(counts, " · "),
			Note: "이 프로세스가 뜬 뒤 전송 정책이 자격증명을 보기 전에 거절한 요청 수다(/metrics 의 flightdeck_transport_refused_total). " +
				"peer_outside 가 늘면 받는 범위 밖에서 이 포트에 닿는 길이 있다"},
	}
}

// adminForm 은 관리 쓰기의 앞부분이다(판정 · 폼). 통과하면 지금 요청의 주체를 돌려준다.
func (s *server) adminForm(w http.ResponseWriter, r *http.Request) (auth.Principal, bool) {
	p, ok := s.requireScreen(w, r, auth.NeedAdmin)
	if !ok || !s.readForm(w, r, AdminPath, "관리") {
		return p, false
	}
	return p, true
}

// adminDone 은 비밀이 없는 관리 쓰기의 끝이다 - 관리 화면으로 303(notice 코드).
func (s *server) adminDone(w http.ResponseWriter, r *http.Request, notice, item string) {
	q := url.Values{}
	q.Set("notice", notice)
	if item != "" {
		q.Set("item", item)
	}
	s.seeOther(w, r, AdminPath+"?"+q.Encode())
}

// pick 은 참 · 거짓에 따라 두 notice 코드 중 하나다.
func pick(changed bool, yes, no string) string {
	if changed {
		return yes
	}
	return no
}

func (s *server) handleAdminInvite(w http.ResponseWriter, r *http.Request) {
	p, ok := s.adminForm(w, r)
	if !ok {
		return
	}
	g, err := s.st.CreateInvite(r.Context(), screenActor(p, auth.NeedAdmin), r.PostFormValue("role"), r.PostFormValue("email"), s.now)
	if err != nil {
		s.screenFail(w, r, err, AdminPath, "관리")
		return
	}
	s.deliverLink(w, r, mail.Message{Kind: mail.KindInvite, To: g.Email, Path: InvitePathPrefix + g.Token, ExpiresAt: g.ExpiresAt},
		"초대를 만들었다", fmt.Sprintf("%s 역할의 초대다. %s 까지 한 번 쓴다.", g.Role, g.ExpiresAt.Format(time.RFC3339)))
}

func (s *server) handleAdminResetLink(w http.ResponseWriter, r *http.Request) {
	p, ok := s.adminForm(w, r)
	if !ok {
		return
	}
	g, err := s.st.IssueResetLink(r.Context(), r.PostFormValue("id"), screenActor(p, auth.NeedAdmin), s.now)
	if err != nil {
		s.screenFail(w, r, err, AdminPath, "관리")
		return
	}
	s.deliverLink(w, r, mail.Message{Kind: mail.KindPasswordReset, To: g.Email, Login: g.Login, Path: ResetPathPrefix + g.Token,
		ExpiresAt: g.ExpiresAt},
		"재설정 링크를 냈다", fmt.Sprintf("%s 계정의 암호를 정하는 링크다. %s 까지 한 번 쓴다. 앞서 낸 링크는 이제 안 통한다. %s",
			g.Login, g.ExpiresAt.Format(time.RFC3339), screen.ResetEnds))
}

// deliverLink 는 초대 · 재설정 링크를 Mailer 로 전하고 결과 한 장을 그린다. Mailer 가 실패하면 링크를 화면에 보인다(잃지 않는다).
//
// ★ 링크는 상대경로로만 싣는다 - 서버가 Host 머리로 절대 주소를 짓지 않는다(머리는 요청자가 고른다). 화면이 브라우저의 지금 주소로
// 절대 주소를 채운다. 로그에는 링크를 싣지 않는다(실패 사유도 토큰 꼴을 가린다 - auth.RedactTokens).
func (s *server) deliverLink(w http.ResponseWriter, r *http.Request, m mail.Message, title, msg string) {
	rc, err := s.opt.Mailer.Deliver(r.Context(), m)
	if err != nil {
		s.log.WarnContext(r.Context(), "링크를 메일로 못 보냈다 - 화면에 보인다",
			"kind", string(m.Kind), "error", auth.RedactTokens(err.Error()))
		rc = mail.Receipt{ShowLink: true, Note: mail.FailedNote}
	}
	v := screen.Result{Title: title, Message: msg, LinkNote: rc.Note, Back: rel(r, AdminPath), BackLabel: "관리"}
	if rc.ShowLink {
		v.Link = rel(r, m.Path)
	}
	s.render(w, r, http.StatusOK, v)
}

func (s *server) handleAdminInviteRevoke(w http.ResponseWriter, r *http.Request) {
	p, ok := s.adminForm(w, r)
	if !ok {
		return
	}
	id := r.PostFormValue("id")
	changed, err := s.st.RevokeInvite(r.Context(), id, screenActor(p, auth.NeedAdmin), s.now)
	if err != nil {
		s.screenFail(w, r, err, AdminPath, "관리")
		return
	}
	s.adminDone(w, r, pick(changed, "invite-revoked", "invite-unchanged"), "")
}

func (s *server) handleAdminAccountRole(w http.ResponseWriter, r *http.Request) {
	p, ok := s.adminForm(w, r)
	if !ok {
		return
	}
	id := r.PostFormValue("id")
	res, err := s.st.SetAccountRole(r.Context(), id, r.PostFormValue("role"), screenActor(p, auth.NeedAdmin), s.now)
	if err != nil {
		s.screenFail(w, r, err, AdminPath, "관리")
		return
	}
	s.adminDone(w, r, pick(res.Changed, "role", "role-unchanged"), "")
}

func (s *server) handleAdminAccountDisable(w http.ResponseWriter, r *http.Request) {
	p, ok := s.adminForm(w, r)
	if !ok {
		return
	}
	id := r.PostFormValue("id")
	// ★ "1"(끄기) · "0"(켜기)만 받는다 - 칸이 없거나 다른 값을 켜기로 읽으면 낡은 폼 · 손으로 만든 요청이 꺼 둔 계정을 조용히 켠다.
	var disable bool
	switch r.PostFormValue("disabled") {
	case "1":
		disable = true
	case "0":
	default:
		s.renderResult(w, r, http.StatusBadRequest, "하지 못했다", "끄기 · 켜기 값이 없다 - 관리 화면의 단추로 다시 해라", AdminPath, "관리")
		return
	}
	res, err := s.st.SetAccountDisabled(r.Context(), id, disable, screenActor(p, auth.NeedAdmin), s.now)
	if err != nil {
		s.screenFail(w, r, err, AdminPath, "관리")
		return
	}
	s.adminDone(w, r, pick(!res.Changed, "disable-unchanged", pick(disable, "disabled", "enabled")), "")
}

func (s *server) handleAdminDeviceRevoke(w http.ResponseWriter, r *http.Request) {
	p, ok := s.adminForm(w, r)
	if !ok {
		return
	}
	id := r.PostFormValue("id")
	admin := auth.RequireScreen(auth.NeedAdmin)
	res, err := s.st.RevokeMachine(r.Context(), id, p, func(now auth.Principal, _ string) error { return admin(now) }, s.now)
	if err != nil {
		s.screenFail(w, r, err, AdminPath, "관리")
		return
	}
	s.adminDone(w, r, pick(res.Changed, "device-revoked", "device-unchanged"), "")
}

// handleAdminProjectRemove 는 프로젝트 지우기의 두 단계다: confirm 이 없으면 세어 확인 한 장을 보이고(새 멱등 키), 있으면 지운다.
// 세기 · 판정 · 지우기는 REST 의 지우기와 같은 함수다(service.RemoveProject - 쓰기 Tx 안에서 주체를 다시 잰다).
func (s *server) handleAdminProjectRemove(w http.ResponseWriter, r *http.Request) {
	if _, ok := s.adminForm(w, r); !ok {
		return
	}
	id, reason := r.PostFormValue("id"), strings.TrimSpace(r.PostFormValue("reason"))
	// ★ 쓰기 Tx 안의 재판정은 프로젝트 지우기 · 보관의 한 판정(auth.RequireProjectAdmin)이다 - 관리자 계정의 기기 토큰은 Tx 에서도 못
	//   지난다. 이 화면의 앞 판정(adminForm 의 requireScreen(NeedAdmin) - 관리자의 화면 세션)은 그보다 좁다.
	res, err := s.svc.RemoveProject(r.Context(), id, "", reason, r.PostFormValue("confirm") == "1")
	if err != nil {
		s.screenFail(w, r, err, AdminPath, "관리")
		return
	}
	if res.Removed {
		s.adminDone(w, r, "project-removed", id)
		return
	}
	plan := store.PlanProjectRemoval(res.Counts)
	v := screen.RemoveProject{Project: id, Deleted: plan.Deleted, Kept: plan.Kept, Blocking: plan.Blocking, Cleared: plan.Cleared, Reason: reason,
		Action: rel(r, adminProjectRemovePath), Key: s.adminKey() + "-remove-" + id, Back: rel(r, AdminPath)}
	if ok, why := store.JudgeProjectRemoval(res.Counts); !ok {
		v.Refusal = why
	}
	s.render(w, r, http.StatusOK, v)
}

// handleAdminAttachmentPurge 는 관리자 첨부 지우기의 두 단계다: confirm 이 없으면 세어 확인 한 장을 보이고(새 멱등 키), 있으면 본 셈
// (rows · refs)으로 지운다. 판정 · 세기 · 지우기는 service.Attachments.Purge 하나다(쓰기 Tx 안에서 주체와 셈을 다시 잰다).
func (s *server) handleAdminAttachmentPurge(w http.ResponseWriter, r *http.Request) {
	if _, ok := s.adminForm(w, r); !ok {
		return
	}
	sha, reason := strings.TrimSpace(r.PostFormValue("sha256")), strings.TrimSpace(r.PostFormValue("reason"))
	var seen *store.AttachmentPurgeCounts
	if r.PostFormValue("confirm") == "1" {
		rows, rerr := strconv.Atoi(r.PostFormValue("rows"))
		refs, ferr := strconv.Atoi(r.PostFormValue("refs"))
		if rerr != nil || ferr != nil || rows < 0 || refs < 0 {
			s.renderResult(w, r, http.StatusBadRequest, "하지 못했다", "확인한 셈이 없다 - 관리 화면에서 다시 세어라", AdminPath, "관리")
			return
		}
		seen = &store.AttachmentPurgeCounts{Rows: rows, Refs: refs}
	}
	res, err := s.attachments().Purge(r.Context(), sha, reason, seen)
	if err != nil {
		s.screenFail(w, r, err, AdminPath, "관리")
		return
	}
	if res.Purged {
		s.adminDone(w, r, "attachment-purged", sha[:12])
		return
	}
	s.render(w, r, http.StatusOK, PurgeAttachmentView(res, reason, rel(r, adminAttachmentPurgePath), s.adminKey()+"-purge-"+sha[:12], rel(r, AdminPath)))
}

// PurgeAttachmentView 는 첨부 지우기 결과(세기)를 확인 화면 값으로 옮긴다. 순수 함수다.
func PurgeAttachmentView(res service.AttachmentPurgeResult, reason, action, key, back string) screen.PurgeAttachment {
	c := res.Counts
	v := screen.PurgeAttachment{SHA: res.SHA, Reason: reason, Rows: c.Rows, Refs: c.Refs, Items: c.Items, Judgments: c.Judgments,
		ProjectCount: c.ProjectCount, Projects: c.Projects, Mime: c.Mime, Placed: res.Bytes.Placed, Orphans: res.Bytes.Orphans,
		Held: res.Bytes.Held, Changed: res.Refusal, Action: action, Key: key, Back: back}
	if c.Mime != "" {
		v.Size = sizeText(c.Size)
	}
	return v
}
