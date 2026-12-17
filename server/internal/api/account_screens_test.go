package api

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"go/ast"
	"go/token"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/kweiza/flightdeck/internal/auth"
	"github.com/kweiza/flightdeck/internal/authzaudit"
	"github.com/kweiza/flightdeck/internal/model"
	"github.com/kweiza/flightdeck/internal/screen"
	"github.com/kweiza/flightdeck/internal/store"
)

// 계정 화면(초대 가입 · 암호 정하기 · 기기 승인 · 관리)의 HTTP 시험. 화면은 viewScreens 로 값을 JSON 으로 받아 잰다 - 템플릿은 web 의
// 시험이 잰다.

// accountEnv 는 계정 단계 서버 한 벌과 관리자 화면 세션이다.
type accountEnv struct {
	*env
	admin       BootstrapGrant
	adminCookie string
}

func newAccountEnv(t *testing.T, opts ...func(*Options)) *accountEnv {
	t.Helper()
	e := newEnv(t, func(o *Options) {
		o.Token = sharedToken
		o.AuthMode = auth.ModeAccounts
		o.Screens = viewScreens()
		for _, opt := range opts {
			opt(o)
		}
	})
	g := e.bootstrapOn("admin")
	return &accountEnv{env: e, admin: g, adminCookie: e.exchange(g.LoginCode)}
}

// stoppedClock 은 api 시계를 지금 한 점에 세운다. 시도 한도의 버킷 수를 세는 시험이 쓴다 - 흐르는 시계면 시도 사이(암호 해시가 한 번에
// 수십 ms, 부하에서 수백 ms)에 버킷이 다시 차서, 한도에 닿는 시도 수가 기계의 빠르기에 따라 갈린다.
func stoppedClock(o *Options) {
	at := time.Now().UTC()
	o.Clock = func() time.Time { return at }
}

// form 은 화면 폼 하나를 쿠키(빈 글이면 없이)로 낸다. 브라우저처럼 HTML 을 받는다.
func (e *accountEnv) form(path string, form url.Values, cookie string, opts ...reqOpt) *httptest.ResponseRecorder {
	e.t.Helper()
	opts = append([]reqOpt{withHeader("Accept", "text/html")}, opts...)
	if cookie != "" {
		opts = append(opts, withCookie(SessionCookieName, cookie))
	}
	return e.screenForm(testMount+path, form, opts...)
}

// page 는 화면 GET 하나다.
func (e *accountEnv) page(path, cookie string, opts ...reqOpt) *httptest.ResponseRecorder {
	e.t.Helper()
	opts = append([]reqOpt{withHeader("Accept", "text/html")}, opts...)
	if cookie != "" {
		opts = append(opts, withCookie(SessionCookieName, cookie))
	}
	return e.do(http.MethodGet, testMount+path, nil, opts...)
}

// linkForm 은 초대 · 재설정 폼 제출이다: 탑재 안의 한 마디 경로(invitePostPath · resetPostPath)에 토큰을 숨은 칸으로 싣는다(화면 폼과 같은 꼴).
func (e *accountEnv) linkForm(path, token string, form url.Values) *httptest.ResponseRecorder {
	e.t.Helper()
	f := url.Values{"token": {token}}
	for k, v := range form {
		f[k] = v
	}
	return e.form(path, f, "")
}

// view 는 viewScreens 가 쓴 화면 값을 읽는다. 화면 꼴이 want 가 아니면 시험을 세운다.
func view[V screen.View](t *testing.T, w *httptest.ResponseRecorder) V {
	t.Helper()
	var v V
	if got, want := w.Header().Get("X-Screen"), screenName(v); got != want {
		t.Fatalf("화면이 %q 다 - %q 여야 한다(상태 %d): %s", got, want, w.Code, w.Body.String())
	}
	if err := json.Unmarshal(w.Body.Bytes(), &v); err != nil {
		t.Fatalf("화면 값 해석: %v", err)
	}
	return v
}

// secretOf 는 결과 화면 링크의 마지막 조각(토큰)이다.
func secretOf(t *testing.T, r screen.Result, prefix string) string {
	t.Helper()
	i := strings.LastIndex(r.Link, "/")
	if r.Link == "" || i < 0 || !strings.HasPrefix(r.Link[i+1:], prefix) {
		t.Fatalf("결과 링크 %q 에 %s 토큰이 없다", r.Link, prefix)
	}
	return r.Link[i+1:]
}

func assertSecretHeaders(t *testing.T, w *httptest.ResponseRecorder, what string) {
	t.Helper()
	if cc, rp := w.Header().Get("Cache-Control"), w.Header().Get("Referrer-Policy"); cc != "no-store" || rp != "strict-origin" {
		t.Errorf("%s 의 머리 Cache-Control=%q Referrer-Policy=%q", what, cc, rp)
	}
}

func cookieOf(t *testing.T, w *httptest.ResponseRecorder) string {
	t.Helper()
	for _, c := range w.Result().Cookies() {
		if c.Name == SessionCookieName && c.Value != "" {
			return c.Value
		}
	}
	t.Fatalf("세션 쿠키를 안 구웠다(상태 %d): %s", w.Code, w.Body.String())
	return ""
}

// invite 는 관리 화면에서 초대 하나를 내고 그 토큰을 돌려준다.
func (e *accountEnv) invite(role string) string {
	e.t.Helper()
	w := e.form(adminInvitePath, url.Values{"role": {role}}, e.adminCookie)
	if w.Code != http.StatusOK {
		e.t.Fatalf("초대 %d %s", w.Code, w.Body.String())
	}
	assertSecretHeaders(e.t, w, "초대 응답")
	return secretOf(e.t, view[screen.Result](e.t, w), string(auth.InviteToken))
}

// signup 은 초대로 가입하고 새 계정의 화면 쿠키를 돌려준다.
func (e *accountEnv) signup(token, login, device string) (string, screen.Result) {
	e.t.Helper()
	w := e.linkForm(invitePostPath, token, url.Values{"login": {login}, "password": {"correct horse battery"},
		"password2": {"correct horse battery"}, "device": {device}})
	if w.Code != http.StatusOK {
		e.t.Fatalf("가입 %d %s", w.Code, w.Body.String())
	}
	assertSecretHeaders(e.t, w, "가입 응답")
	return cookieOf(e.t, w), view[screen.Result](e.t, w)
}

func (e *accountEnv) accountID(login string) string {
	e.t.Helper()
	return e.rawCell("SELECT id FROM account WHERE login = '" + login + "'")
}

// TestInviteSignupApproveWhoamiRehearsal 은 초대 → 가입(고른 기기 함께 승인) → 기기 토큰 교환 → whoami 한 바퀴를 돈다.
func TestInviteSignupApproveWhoamiRehearsal(t *testing.T) {
	e := newAccountEnv(t)
	token := e.invite(auth.RoleMember)

	code := e.do(http.MethodPost, DeviceCodePath, map[string]any{"name": "laptop", "invite": token})
	if code.Code != http.StatusOK && code.Code != http.StatusCreated {
		t.Fatalf("기기 코드 %d %s", code.Code, code.Body.String())
	}
	var dc struct {
		DeviceCode  string `json:"device_code"`
		UserCode    string `json:"user_code"`
		InviteBound bool   `json:"invite_bound"`
	}
	if err := json.Unmarshal(code.Body.Bytes(), &dc); err != nil || !dc.InviteBound {
		t.Fatalf("초대에 묶인 기기 코드 %+v, %v", dc, err)
	}
	form := e.page(InvitePathPrefix+token, "")
	assertSecretHeaders(t, form, "가입 화면")
	sv := view[screen.Signup](t, form)
	if len(sv.Devices) != 1 || sv.Devices[0].UserCode != dc.UserCode {
		t.Fatalf("가입 화면의 기기 %+v", sv.Devices)
	}
	cookie, res := e.signup(token, "park", dc.UserCode)
	if !strings.Contains(res.Message, dc.UserCode) {
		t.Fatalf("가입 결과가 함께 승인한 기기를 말하지 않는다: %q", res.Message)
	}
	tok := e.do(http.MethodPost, DeviceTokenPath, map[string]any{"device_code": dc.DeviceCode})
	if tok.Code != http.StatusOK {
		t.Fatalf("기기 토큰 교환 %d %s", tok.Code, tok.Body.String())
	}
	var dl struct {
		Token string `json:"token"`
		Login string `json:"login"`
	}
	if err := json.Unmarshal(tok.Body.Bytes(), &dl); err != nil || dl.Login != "park" {
		t.Fatalf("교환 %+v, %v", dl, err)
	}
	who := e.do(http.MethodGet, "/api/v1/whoami", nil, bearer(dl.Token))
	if who.Code != http.StatusOK || !strings.Contains(who.Body.String(), `"login":"park"`) {
		t.Fatalf("whoami %d %s", who.Code, who.Body.String())
	}
	// 새 계정의 화면 세션으로 기기 승인 화면이 열린다(관리 화면은 아니다).
	if w := e.page(DeviceVerifyPath, cookie); w.Code != http.StatusOK {
		t.Fatalf("가입한 계정의 기기 승인 화면 %d", w.Code)
	}
	if w := e.page(AdminPath, cookie); w.Code != http.StatusForbidden {
		t.Fatalf("멤버의 관리 화면 %d", w.Code)
	}
	// 같은 초대로 두 번째 가입은 404 한 문장이다.
	again := e.linkForm(invitePostPath, token, url.Values{"login": {"park2"}, "password": {"correct horse battery"},
		"password2": {"correct horse battery"}})
	if again.Code != http.StatusNotFound {
		t.Fatalf("쓴 초대로 두 번째 가입 %d %s", again.Code, again.Body.String())
	}
	assertSecretHeaders(t, again, "쓴 초대의 거절")
	e.assertNoSecretInLogs(token, dl.Token, cookie)
}

// assertNoSecretInLogs 는 로그 · 멱등 표 · 이벤트에 비밀 원값(접두 뒤 본문)이 없는지 본다.
func (e *env) assertNoSecretInLogs(secrets ...string) {
	e.t.Helper()
	logs := e.logs.String()
	for _, s := range secrets {
		body := s[4:]
		if strings.Contains(logs, body) {
			e.t.Errorf("로그에 비밀 원값이 남았다(%s…)", s[:4])
		}
		if n := e.rawCell("SELECT count(*) FROM event WHERE payload LIKE '%" + body + "%'"); n != "0" {
			e.t.Errorf("이벤트에 비밀 원값이 남았다(%s…)", s[:4])
		}
	}
}

// TestAccountScreensRefuseDeviceBearerAndMembers 는 관리 화면 · 기기 승인 화면이 화면 세션 계정만 받는지 본다 - 관리자 계정의 기기
// 토큰은 403(초대 0건), 멤버의 관리 쓰기는 403, 자격증명 없음은 401 로그인 폼이다.
func TestAccountScreensRefuseDeviceBearerAndMembers(t *testing.T) {
	e := newAccountEnv(t)
	dev := bearer(e.device("m-admin", e.admin.AccountID))
	for _, path := range []string{AdminPath, DeviceVerifyPath} {
		if w := e.page(path, "", dev); w.Code != http.StatusForbidden {
			t.Errorf("관리자 기기 토큰의 %s %d", path, w.Code)
		}
		w := e.page(path, "")
		if w.Code != http.StatusUnauthorized {
			t.Errorf("자격증명 없는 %s %d", path, w.Code)
		}
		view[screen.Login](t, w)
		if w := e.page(path, "", bearer(sharedToken)); w.Code != http.StatusUnauthorized {
			t.Errorf("FD_TOKEN 의 %s %d - 계정 화면은 계정으로만 연다", path, w.Code)
		}
	}
	for _, path := range []string{adminInvitePath, adminResetLinkPath, "/actions/admin/account-role", devicePreviewPath} {
		if w := e.form(path, url.Values{"role": {"member"}, "id": {e.admin.AccountID}}, "", dev); w.Code != http.StatusForbidden {
			t.Errorf("관리자 기기 토큰의 %s %d %s", path, w.Code, w.Body.String())
		}
	}
	if n := e.rawCell("SELECT count(*) FROM invite"); n != "0" {
		t.Fatalf("기기 토큰이 초대 %s 건을 냈다", n)
	}
	token := e.invite(auth.RoleMember)
	member, _ := e.signup(token, "kim", "")
	if w := e.form(adminInvitePath, url.Values{"role": {"admin"}}, member); w.Code != http.StatusForbidden {
		t.Fatalf("멤버의 초대 %d", w.Code)
	}
	if n := e.rawCell("SELECT count(*) FROM invite"); n != "1" {
		t.Fatalf("멤버가 초대를 냈다(%s 건)", n)
	}
}

// TestAdminReplayAfterDemotionIsRefused 는 관리자일 때 받은 성공을 강등 뒤 같은 키로 재생하지 못하는지, 강등 뒤 새 쓰기도 0건인지 본다.
func TestAdminReplayAfterDemotionIsRefused(t *testing.T) {
	e := newAccountEnv(t)
	deputyCookie, _ := e.signup(e.invite(auth.RoleAdmin), "deputy", "")
	kimCookie, _ := e.signup(e.invite(auth.RoleMember), "kim", "")
	_ = kimCookie
	kim, deputy := e.accountID("kim"), e.accountID("deputy")

	key := withKey("admin:replay-1")
	role := url.Values{"id": {kim}, "role": {"admin"}}
	first := e.form("/actions/admin/account-role", role, e.adminCookie, key)
	if first.Code != http.StatusSeeOther {
		t.Fatalf("역할 바꾸기 %d %s", first.Code, first.Body.String())
	}
	if e.rawCell("SELECT role FROM account WHERE id = '"+kim+"'") != auth.RoleAdmin {
		t.Fatal("역할이 안 바뀌었다")
	}
	// 재생은 관리자인 동안에는 된다(대조군). 목적지도 처음 응답과 같다 - 멱등 기록이 Location 을 담는다(RecordedResponse).
	if first.Header().Get("Location") == "" {
		t.Fatal("처음 응답에 Location 이 없다")
	}
	if w := e.form("/actions/admin/account-role", role, e.adminCookie, key); w.Code != http.StatusSeeOther || w.Header().Get("Idempotency-Replayed") != "true" ||
		w.Header().Get("Location") != first.Header().Get("Location") {
		t.Fatalf("관리자의 재생 %d %q Location=%q (처음 %q)", w.Code, w.Header().Get("Idempotency-Replayed"), w.Header().Get("Location"), first.Header().Get("Location"))
	}
	// deputy 가 admin 을 내린다.
	if w := e.form("/actions/admin/account-role", url.Values{"id": {e.admin.AccountID}, "role": {"member"}}, deputyCookie); w.Code != http.StatusSeeOther {
		t.Fatalf("강등 %d %s", w.Code, w.Body.String())
	}
	events := e.rawCell("SELECT count(*) FROM event")
	w := e.form("/actions/admin/account-role", role, e.adminCookie, key)
	if w.Code != http.StatusForbidden || w.Header().Get("Idempotency-Replayed") == "true" {
		t.Fatalf("강등 뒤 재생 %d replayed=%q", w.Code, w.Header().Get("Idempotency-Replayed"))
	}
	for _, write := range []struct {
		path string
		form url.Values
	}{
		{adminInvitePath, url.Values{"role": {"admin"}}},
		{adminResetLinkPath, url.Values{"id": {deputy}}},
		{"/actions/admin/account-disable", url.Values{"id": {deputy}, "disabled": {"1"}}},
		{"/actions/admin/account-role", url.Values{"id": {e.admin.AccountID}, "role": {"admin"}}},
	} {
		if w := e.form(write.path, write.form, e.adminCookie); w.Code != http.StatusForbidden {
			t.Errorf("강등 뒤 %s %d", write.path, w.Code)
		}
	}
	if got := e.rawCell("SELECT count(*) FROM event"); got != events {
		t.Fatalf("강등 뒤 관리자 쓰기가 이벤트를 남겼다: %s → %s", events, got)
	}
	if n := e.rawCell("SELECT count(*) FROM password_reset"); n != "0" {
		t.Fatal("강등 뒤 재설정 링크가 섰다")
	}
}

// TestResetLinkFlowEndsOtherSessionsAndIsNotALoginCode 는 재설정 링크가 한 번 쓰이고, 앞선 화면 세션과 그 계정의 기기 토큰을 끝내고(다른
// 계정의 기기는 그대로), /login 의 토큰 칸에서는 안 듣는지(옛 판의 /login 도 그 꼴을 모른다 - 표가 다르다) 본다.
func TestResetLinkFlowEndsOtherSessionsAndIsNotALoginCode(t *testing.T) {
	e := newAccountEnv(t)
	kimCookie, _ := e.signup(e.invite(auth.RoleMember), "kim", "")
	kim := e.accountID("kim")
	kimTok, adminTok := e.device("m-kim", kim), e.device("m-admin", e.admin.AccountID)
	for _, tok := range []string{kimTok, adminTok} {
		if w := e.do(http.MethodGet, dash, nil, bearer(tok)); w.Code != http.StatusOK {
			t.Fatalf("재설정 전 기기 토큰 %d", w.Code)
		}
	}
	w := e.form(adminResetLinkPath, url.Values{"id": {kim}}, e.adminCookie)
	if w.Code != http.StatusOK {
		t.Fatalf("재설정 링크 %d %s", w.Code, w.Body.String())
	}
	assertSecretHeaders(t, w, "재설정 링크 응답")
	reset := secretOf(t, view[screen.Result](t, w), string(auth.ResetToken))

	// 재설정 토큰은 로그인 코드가 아니다.
	rec := httptest.NewRecorder()
	e.h.ServeHTTP(rec, loginPost(t, testMount+"/login", url.Values{"token": {reset}, "next": {"/"}}))
	if rec.Code != http.StatusUnauthorized || grantedSession(rec) != "" {
		t.Fatalf("재설정 토큰으로 /login %d", rec.Code)
	}
	if n := e.rawCell("SELECT count(*) FROM password_reset"); n != "1" {
		t.Fatal("/login 이 재설정 링크를 썼다")
	}

	if res := view[screen.Result](t, w); !strings.Contains(res.Message, screen.ResetEnds) {
		t.Fatalf("재설정 링크 결과가 정하면 끊기는 것을 안 알린다: %q", res.Message)
	}
	if f := view[screen.Reset](t, e.page(ResetPathPrefix+reset, "")); f.Login != "kim" || f.LiveDevices != 1 {
		t.Fatalf("암호 정하기 화면(살아 있는 기기 1 대여야 한다) %+v", f)
	}
	if w := e.linkForm(resetPostPath, reset, url.Values{"password": {"new horse battery"}, "password2": {"other"}}); w.Code != http.StatusBadRequest {
		t.Fatalf("두 칸이 다른 암호 %d", w.Code)
	}
	w = e.linkForm(resetPostPath, reset, url.Values{"password": {"new horse battery"}, "password2": {"new horse battery"}})
	if w.Code != http.StatusOK {
		t.Fatalf("암호 정하기 %d %s", w.Code, w.Body.String())
	}
	if res := view[screen.Result](t, w); !strings.Contains(res.Message, "기기 1 대") || !strings.Contains(res.Message, "fd login") {
		t.Fatalf("재설정 결과가 끊긴 기기와 다시 묶는 법을 안 알린다: %q", res.Message)
	}
	fresh := cookieOf(t, w)
	if w := e.page(DeviceVerifyPath, kimCookie); w.Code != http.StatusUnauthorized {
		t.Fatalf("재설정 뒤 옛 세션 %d", w.Code)
	}
	// 그 계정의 기기 토큰은 기기 철회와 같은 401 이고, 다른 계정의 기기는 그대로다.
	if w := e.do(http.MethodGet, dash, nil, bearer(kimTok)); w.Code != http.StatusUnauthorized || errorOf(t, w)["code"] != auth.CodeCredentialRevoked {
		t.Fatalf("재설정 뒤 그 계정의 기기 토큰 %d %s", w.Code, w.Body.String())
	}
	if w := e.do(http.MethodGet, dash, nil, bearer(adminTok)); w.Code != http.StatusOK {
		t.Fatalf("kim 의 재설정 뒤 관리자 기기 토큰 %d", w.Code)
	}
	if w := e.page(DeviceVerifyPath, fresh); w.Code != http.StatusOK {
		t.Fatalf("재설정 뒤 새 세션 %d", w.Code)
	}
	if w := e.linkForm(resetPostPath, reset, url.Values{"password": {"x horse battery"}, "password2": {"x horse battery"}}); w.Code != http.StatusNotFound {
		t.Fatalf("쓴 재설정 링크 %d", w.Code)
	}
	// 새 암호로 로그인한다(옛 암호는 아니다).
	for pw, want := range map[string]int{"correct horse battery": http.StatusUnauthorized, "new horse battery": http.StatusSeeOther} {
		rec := httptest.NewRecorder()
		e.h.ServeHTTP(rec, loginPost(t, testMount+"/login", url.Values{"login": {"kim"}, "password": {pw}, "next": {"/"}}))
		if rec.Code != want {
			t.Errorf("암호 %q 로그인 %d - %d 여야 한다", pw, rec.Code, want)
		}
	}
	e.assertNoSecretInLogs(reset, fresh, kimCookie, kimTok, adminTok)
}

// grantedSession 은 응답이 구운 세션 쿠키 값이다(없거나 지우기면 빈 글).
func grantedSession(w *httptest.ResponseRecorder) string {
	for _, c := range w.Result().Cookies() {
		if c.Name == SessionCookieName {
			return c.Value
		}
	}
	return ""
}

// TestDeviceApproveScreen 은 계정 화면 세션이 사람 코드를 보고(미리보기) 승인하는지, 없는 코드는 같은 화면의 거절인지 본다.
func TestDeviceApproveScreen(t *testing.T) {
	e := newAccountEnv(t)
	kimCookie, _ := e.signup(e.invite(auth.RoleMember), "kim", "")
	code := e.do(http.MethodPost, DeviceCodePath, map[string]any{"name": "desk"})
	var dc struct {
		DeviceCode string `json:"device_code"`
		UserCode   string `json:"user_code"`
	}
	if err := json.Unmarshal(code.Body.Bytes(), &dc); err != nil || dc.UserCode == "" {
		t.Fatalf("기기 코드 %s", code.Body.String())
	}
	w := e.form(devicePreviewPath, url.Values{"user_code": {strings.ToLower(dc.UserCode)}}, kimCookie)
	assertSecretHeaders(t, w, "미리보기")
	pv := view[screen.Device](t, w)
	if pv.Preview == nil || pv.Preview.UserCode != dc.UserCode || pv.Preview.Name != "desk" {
		t.Fatalf("미리보기 %+v", pv)
	}
	if by := e.cellOrNull("SELECT approved_by FROM device_code WHERE user_code = '" + dc.UserCode + "'"); by != "<null>" {
		t.Fatal("미리보기가 승인했다")
	}
	if w := e.form(deviceApprovePath, url.Values{"user_code": {"ZZZZ-ZZZZ"}}, kimCookie); w.Code == http.StatusOK {
		t.Fatal("없는 코드가 승인됐다")
	} else if v := view[screen.Device](t, w); v.Error == "" {
		t.Fatal("없는 코드의 거절에 사유가 없다")
	}
	key := withKey("device:approve-1")
	w = e.form(deviceApprovePath, url.Values{"user_code": {dc.UserCode}}, kimCookie, key)
	if w.Code != http.StatusOK {
		t.Fatalf("승인 %d %s", w.Code, w.Body.String())
	}
	if by := e.cellOrNull("SELECT approved_by FROM device_code WHERE user_code = '" + dc.UserCode + "'"); by != e.accountID("kim") {
		t.Fatalf("승인한 계정 %q", by)
	}
	// 비밀(사람 코드)을 싣는 응답은 멱등 기록에 안 남는다 - 같은 키의 두 번째는 재생이 아니라 다시 판정된 거절이다.
	if w := e.form(deviceApprovePath, url.Values{"user_code": {dc.UserCode}}, kimCookie, key); w.Header().Get("Idempotency-Replayed") == "true" || w.Code == http.StatusOK {
		t.Fatalf("승인 응답이 재생됐다 %d", w.Code)
	}
}

// TestAdminRevokeInviteIsNotFoundOrIdempotent 는 없는 초대 거두기는 404, 두 번째 거두기는 아무것도 안 바꾸는 성공인지 본다.
func TestAdminRevokeInviteIsNotFoundOrIdempotent(t *testing.T) {
	e := newAccountEnv(t)
	if w := e.form("/actions/admin/invite-revoke", url.Values{"id": {"nope"}}, e.adminCookie); w.Code != http.StatusNotFound {
		t.Fatalf("없는 초대 거두기 %d %s", w.Code, w.Body.String())
	}
	e.invite(auth.RoleMember)
	id := e.rawCell("SELECT id FROM invite")
	for _, want := range []string{"invite-revoked", "invite-unchanged"} {
		w := e.form("/actions/admin/invite-revoke", url.Values{"id": {id}}, e.adminCookie)
		if w.Code != http.StatusSeeOther || !strings.Contains(w.Header().Get("Location"), "notice="+want) {
			t.Fatalf("거두기 %d %q - %s 여야 한다", w.Code, w.Header().Get("Location"), want)
		}
	}
	adm := view[screen.Admin](t, e.page(AdminPath+"?notice=invite-unchanged&item=x", e.adminCookie))
	if adm.Notice == "" || len(adm.Invites) != 1 || adm.Invites[0].State != "revoked" || adm.SelfID != e.admin.AccountID {
		t.Fatalf("관리 화면 %+v", adm)
	}
	if v := view[screen.Admin](t, e.page(AdminPath+"?notice=<script>", e.adminCookie)); v.Notice != "" {
		t.Fatalf("목록 밖 notice 가 화면에 실렸다: %q", v.Notice)
	}
	var cap screen.AdminSetting
	for _, s := range adm.Settings {
		if s.Name == "첨부 상한" {
			cap = s
		}
	}
	if cap.Value != "그림 20 MiB · 영상 200 MiB · 파일 10 MiB · 전체 20 GiB" || !strings.Contains(cap.Note, "첨부가 꺼져 있다") {
		t.Fatalf("첨부 상한 설정 %+v - 첨부 자리 없는 서버는 기본 상한과 「꺼져 있다」를 보여야 한다", cap)
	}
}

// TestPasswordAttemptLimitsPerRequesterAndTarget 는 암호 시도가 요청자마다, 그리고 주소를 바꿔도 대상(로그인 이름)마다 막히는지 본다.
// 대상 버킷은 선착순이 아니다 - 한 주소가 남의 로그인 이름으로 버킷을 다 비워도 주인의 다른 주소는 몫으로 통과하고, 몫 전체가 바닥나면
// 그때 막힌다(fairPool).
func TestPasswordAttemptLimitsPerRequesterAndTarget(t *testing.T) {
	e := newAccountEnv(t, stoppedClock)
	try := func(remote, login string) int {
		r := loginPost(t, testMount+"/login", url.Values{"login": {login}, "password": {"wrong password!"}, "next": {"/"}})
		r.RemoteAddr = remote
		rec := httptest.NewRecorder()
		e.h.ServeHTTP(rec, r)
		return rec.Code
	}
	for i := 0; i < attemptBurst; i++ {
		if c := try("203.0.113.50:1", "nobody"+itoa(i)); c != http.StatusUnauthorized {
			t.Fatalf("한도 안 시도 %d 가 %d", i, c)
		}
	}
	if c := try("203.0.113.50:1", "fresh"); c != http.StatusTooManyRequests {
		t.Fatalf("요청자 한도 넘은 시도 %d", c)
	}
	// 공격 주소 하나가 관리자 로그인 이름으로 대상 버킷을 다 비운다(요청자 한도와 같은 수다).
	for i := 0; i < attemptTargetBurst; i++ {
		if c := try("198.51.100.1:1", "Admin "); c != http.StatusUnauthorized {
			t.Fatalf("대상 한도 안 시도 %d 가 %d", i, c)
		}
	}
	// 주인의 다른 망의 주소는 그 대상을 여전히 시도한다(몫) - 앞선 판은 여기서 429 였다(남의 로그인을 막는 지렛대).
	if c := try("198.51.9.2:1", "admin"); c != http.StatusUnauthorized {
		t.Fatalf("공격 주소가 대상 버킷을 비운 뒤 주인의 주소 %d - 한 주소가 남의 로그인을 막는다", c)
	}
	// 망을 바꿔 가며 같은 대상을 두드려도 몫 전체(대상마다)를 넘지 못한다 - 위의 주인이 몫 하나를 썼다.
	passed := 1
	for i := 0; i < attemptTargetShareTotalBurst*2; i++ {
		if try("198.51."+itoa(i+10)+".1:1", "ADMIN") == http.StatusUnauthorized {
			passed++
		}
	}
	if passed != attemptTargetShareTotalBurst {
		t.Fatalf("대상 버킷이 바닥난 뒤 몫으로 지난 수 %d - 몫 전체의 상한 %d 여야 한다", passed, attemptTargetShareTotalBurst)
	}
	if c := try("198.51.200.1:1", "ADMIN"); c != http.StatusTooManyRequests {
		t.Fatalf("주소를 바꿔 같은 대상(대소문자만 다름) 시도 %d", c)
	}
	// 다른 대상 · 다른 주소는 막히지 않는다.
	if c := try("198.51.201.1:1", "other"); c != http.StatusUnauthorized {
		t.Fatalf("다른 대상 %d", c)
	}
}

// TestAttemptShareIsPerNetworkNotPer64 는 바닥난 예산의 몫이 /64 마다가 아니라 망(IPv6 /48 · IPv4 /24) 상한 안의 요청자마다라는 것이다.
// 막음: 앞선 판은 /64 마다 몫이라 /56 · /48 회선 하나가 가진 /64 수백 개로 서버 전체의 몫을 채워 모든 로그인을 1분 429 로 만들었고,
// /64 여섯 개로 한 계정을 막았다. 한 /48 안의 /64 를 아무리 바꿔도 망 상한만 지나고, 다른 망의 첫 로그인은 통과한다.
func TestAttemptShareIsPerNetworkNotPer64(t *testing.T) {
	e := newAccountEnv(t, stoppedClock)
	try := func(remote, login string) int {
		r := loginPost(t, testMount+"/login", url.Values{"login": {login}, "password": {"wrong password!"}, "next": {"/"}})
		r.RemoteAddr = remote
		rec := httptest.NewRecorder()
		e.h.ServeHTTP(rec, r)
		return rec.Code
	}
	sixtyFour := func(i int) string { return "[2001:db8:1:" + itoa(i+1) + "::1]:1" } // 모두 2001:db8:1::/48 안의 다른 /64
	// 대상 겹: 한 /48 의 /64 들이 대상 버킷을 비우고 몫을 두드린다. 버킷 + 망 하나의 상한만 지난다.
	passed := 0
	for i := 0; i < attemptTargetBurst+attemptTargetShareTotalBurst*2; i++ {
		if try(sixtyFour(i), "boss") == http.StatusUnauthorized {
			passed++
		}
	}
	if passed != attemptTargetBurst+attemptTargetShareBurst*fairNetShares {
		t.Fatalf("한 /48 의 /64 들이 한 대상에 지난 수 %d - 버킷 %d + 망 하나의 상한 %d 여야 한다(/64 마다 몫이면 한 회선이 계정을 막는다)",
			passed, attemptTargetBurst, attemptTargetShareBurst*fairNetShares)
	}
	if c := try("[2001:db8:2::1]:1", "boss"); c != http.StatusUnauthorized {
		t.Fatalf("한 /48 이 대상을 두드린 뒤 다른 망의 주인 %d - 회선 하나가 남의 계정을 막는다", c)
	}
	// IPv4 는 주소 하나가 요청자 하나다 - 한 주소가 제 몫을 다 써도 같은 /24 의 이웃 주소(소유자일 수 있다)의 첫 시도는 지난다.
	if c := try("192.0.2.1:1", "boss"); c != http.StatusUnauthorized {
		t.Fatalf("새 IPv4 망의 첫 시도 %d", c)
	}
	for i := 1; i < attemptTargetShareBurst; i++ {
		try("192.0.2.1:2", "boss")
	}
	if c := try("192.0.2.1:3", "boss"); c != http.StatusTooManyRequests {
		t.Fatalf("한 IPv4 주소가 몫을 넘긴 시도 %d - 429 여야 한다", c)
	}
	if c := try("192.0.2.4:1", "boss"); c != http.StatusUnauthorized {
		t.Fatalf("같은 /24 이웃 주소의 첫 시도 %d - IPv4 몫은 /24 상한 안에서 주소마다라 401 이어야 한다(이웃이 소유자 몫을 쓰지 않는다)", c)
	}
}

// TestAttemptGlobalShareNeedsManyNetworks 는 서버 전체 겹의 몫이 망마다라 회선 하나로는 몫 전체를 못 채운다는 것을 순수하게 잰다.
// 막음: 주소(/64) 몫 전체 / 몫 개로 서버 전체 로그인을 1분 막았다. 이제 그 수의 망이 있어야 하고, 그 수는 몫 전체를 키워 늘렸다.
func TestAttemptGlobalShareNeedsManyNetworks(t *testing.T) {
	now := time.Date(2026, 11, 1, 0, 0, 0, 0, time.UTC)
	g := newAttemptGate(func() time.Time { return now })
	for i := 0; i < attemptGlobalBurst; i++ {
		if !g.allowTarget(rq("drain-"+itoa(i)), "") {
			t.Fatalf("전역 예산 안 %d 번째가 막혔다", i)
		}
	}
	// 한 망 안의 요청자 키(/64)를 몫 전체의 두 배만큼 바꿔도 망 하나의 상한만 지난다.
	passed := 0
	for i := 0; i < attemptReserveTotalBurst*2; i++ {
		if g.allowTarget(requester{key: "2001:db8:1:" + itoa(i) + "::/64", net: "2001:db8:1::/48"}, "") {
			passed++
		}
	}
	if passed != attemptReserveBurst*fairNetShares {
		t.Fatalf("한 /48 의 /64 들이 바닥난 전역 예산에서 지난 수 %d - 망 하나의 상한 %d 여야 한다", passed, attemptReserveBurst*fairNetShares)
	}
	if !g.allowTarget(requester{key: "2001:db8:2::/64", net: "2001:db8:2::/48"}, "") {
		t.Fatal("한 /48 이 몫을 두드린 뒤 다른 망의 첫 로그인이 막혔다 - 회선 하나가 서버 전체 로그인을 막는다")
	}
	// 몫 전체를 채우는 데 드는 망 수가 이 겹을 막는 값이다 - 앞선 판(600/2 = 300)보다 크게 잡는다.
	if n := attemptReserveTotalPerMinute / (attemptReservePerMinute * fairNetShares); n < 1000 {
		t.Fatalf("서버 전체 로그인을 막는 데 드는 망 수 %d - 몫 전체를 다시 줄였다", n)
	}
}

// TestLimiterNeverRefillsTheSameSpanTwice 는 늦은 시각(뒤집힌 처리 순서 · 되돌린 시계)이 버킷의 「여기까지 채웠다」를 뒤로 당겨 같은
// 구간을 두 번 채우지 않는지 본다 - 당기면 다음 요청이 이미 채운 구간을 다시 받아 한도의 합을 넘는다.
func TestLimiterNeverRefillsTheSameSpanTwice(t *testing.T) {
	t0 := time.Date(2026, 11, 1, 0, 0, 10, 0, time.UTC)
	clock, n := []time.Time{t0, t0.Add(-time.Second), t0}, 0
	l := newLimiter(60, 1, func() time.Time { c := clock[n]; n++; return c })
	if !l.allow("k") {
		t.Fatal("첫 시도가 막혔다")
	}
	if l.allow("k") {
		t.Fatal("버킷이 빈 뒤 늦은 시각의 시도가 통했다")
	}
	if l.allow("k") {
		t.Fatal("이미 채운 구간을 다시 채웠다 - 늦은 시각이 last 를 뒤로 당겼다")
	}
}

// TestAttemptGateGlobalBudgetAndBuckets 는 서버 전체의 비용 예산(시도 속도 · 해시 자리 · 버킷 수)을 순수하게 잰다.
func TestAttemptGateGlobalBudgetAndBuckets(t *testing.T) {
	now := time.Date(2026, 11, 1, 0, 0, 0, 0, time.UTC)
	g := newAttemptGate(func() time.Time { return now })
	for i := 0; i < attemptGlobalBurst; i++ {
		if !g.allow(rq("r"+itoa(i)), "t"+itoa(i)) {
			t.Fatalf("전역 예산 안 %d 번째가 막혔다", i)
		}
	}
	// 예산이 바닥나도 선착순으로 모두를 막지 않는다 - 처음 온 요청자는 몫(reserve)으로 통과하고, 몫을 다 쓴 요청자만 막힌다.
	for i := 0; i < attemptReserveBurst; i++ {
		if !g.allow(rq("r-new"), "t-new"+itoa(i)) {
			t.Fatalf("예산이 바닥난 뒤 처음 온 요청자의 %d 번째 시도가 막혔다 - 쏟는 쪽이 남의 첫 로그인을 막는다", i)
		}
	}
	if g.allow(rq("r-new"), "t-new-last") {
		t.Fatal("예산이 바닥났는데 몫을 다 쓴 요청자가 또 통했다")
	}
	if !g.allow(rq("r-other"), "t-other") {
		t.Fatal("한 요청자가 몫을 다 쓴 것이 다른 요청자를 막았다")
	}
	// 몫도 서버 상한 안이다: 주소를 아주 많이 바꿔도 예산이 바닥난 뒤 통과는 몫 전체의 상한(reserveTotal)을 못 넘는다.
	passed := attemptReserveBurst + 1 // 위에서 몫으로 지난 수
	for i := 0; i < attemptReserveTotalBurst*2; i++ {
		if g.allow(rq("many-"+itoa(i)), "t-many"+itoa(i)) {
			passed++
		}
	}
	if passed != attemptReserveTotalBurst {
		t.Fatalf("예산이 바닥난 뒤 몫으로 지난 수 %d - 몫 전체의 상한 %d 와 달라야 할 까닭이 없다(상한 없이 주소 수만큼 는다)", passed, attemptReserveTotalBurst)
	}
	if g.allow(rq("late-newcomer"), "t-late") {
		t.Fatal("몫 전체가 바닥났는데 새 요청자가 또 통했다 - 서버 전체 조회에 상한이 없다")
	}

	// 버킷 수 상한: 넘치면 새 키를 거절하지 않고 가장 덜 쓴 버킷을 내보낸다 - 많이 쓴 버킷(쏟는 쪽)의 기록은 남는다.
	l := newLimiter(1, 2, func() time.Time { return now }).withMax(2)
	if !l.allow("light") || !l.allow("heavy") || !l.allow("heavy") {
		t.Fatal("버킷 상한 안의 키가 막혔다")
	}
	if !l.allow("new") {
		t.Fatal("버킷 상한을 채운 쪽이 새 요청자를 막았다")
	}
	if len(l.buckets) != 2 {
		t.Fatalf("버킷 수 %d - 상한 2 를 넘었다", len(l.buckets))
	}
	if l.allow("heavy") {
		t.Fatal("상한에서 많이 쓴 버킷을 내보냈다 - 쏟는 쪽이 새 키로 자기 한도를 지운다")
	}

	// 해시 자리: 자리가 다 차고 기다리는 수가 상한이면 곧장 바쁘다.
	//
	// ★ 「곧장」은 걸린 시간으로 재지 않는다(부하에서 늦음만으로 졌다). 이미 끝난 ctx 로 부르면 자리를 기다리는 순간 ctx 의 끝이 먼저
	// 잡히므로(자리는 다 찼고 기한 타이머는 아직이다) 기다렸다면 errHashBusy 가 아니라 ctx 의 오류가 돌아온다. 자리가 다 찬 것은 fn 안에
	// 든 수로 세어 확인한다 - 덜 찬 채로 넘어가면 기다림 없이 자리를 얻어 단정이 아무것도 안 잰다.
	h := newAttemptGate(func() time.Time { return now })
	release, entered := make(chan struct{}), make(chan struct{}, attemptHashSlots)
	var wg sync.WaitGroup
	for i := 0; i < attemptHashSlots; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_ = h.hash(context.Background(), func() { entered <- struct{}{}; <-release })
		}()
	}
	ceiling := time.After(10 * time.Second)
	for i := 0; i < attemptHashSlots; i++ {
		select {
		case <-entered:
		case <-ceiling:
			t.Fatalf("해시 자리 %d 개 중 %d 개만 찼다", attemptHashSlots, i)
		}
	}
	h.waiters.Store(attemptHashWaiters)
	done, cancel := context.WithCancel(context.Background())
	cancel()
	if err := h.hash(done, func() {}); !errors.Is(err, errHashBusy) {
		t.Fatalf("기다리는 수가 상한인 해시 %v - 곧장 errHashBusy 여야 한다(ctx 오류면 자리를 기다렸다)", err)
	}
	if n := h.waiters.Load(); n != attemptHashWaiters {
		t.Fatalf("곧장 바쁘다고 돌아선 해시가 기다리는 수를 %d 로 남겼다 - %d 그대로여야 한다", n, attemptHashWaiters)
	}
	h.waiters.Store(0)
	close(release)
	wg.Wait()
}

// TestAttemptTargetShareKeepsTheOwnerIn 은 대상 겹이 선착순이 아닌지 순수하게 잰다 - 한 요청자가 대상 버킷과 제 몫을 다 써도 다른
// 요청자의 같은 대상 시도는 통과한다. 공격자는 제 몫 뒤에서 막힌다.
func TestAttemptTargetShareKeepsTheOwnerIn(t *testing.T) {
	now := time.Date(2026, 11, 1, 0, 0, 0, 0, time.UTC)
	g := newAttemptGate(func() time.Time { return now })
	target := AttemptTarget("boss", "")
	for i := 0; i < attemptTargetBurst; i++ {
		if !g.allowTarget(rq("attacker"), target) {
			t.Fatalf("대상 버킷 안 %d 번째가 막혔다", i)
		}
	}
	if !g.allowTarget(rq("owner"), target) {
		t.Fatal("공격자가 대상 버킷을 비운 뒤 주인의 첫 시도가 막혔다 - 한 요청자가 남의 로그인을 막는다")
	}
	for i := 0; i < attemptTargetShareBurst; i++ {
		if !g.allowTarget(rq("attacker"), target) {
			t.Fatalf("대상 버킷이 바닥난 뒤 공격자의 몫 %d 번째가 막혔다", i)
		}
	}
	if g.allowTarget(rq("attacker"), target) {
		t.Fatal("대상 버킷과 제 몫을 다 쓴 공격자가 또 통했다")
	}
	if !g.allowTarget(rq("owner"), target) {
		t.Fatal("공격자가 제 몫까지 다 쓴 뒤 주인의 두 번째 시도가 막혔다")
	}
	if !g.allowTarget(rq("attacker"), AttemptTarget("other", "")) {
		t.Fatal("한 대상의 몫이 다른 대상의 버킷을 깎았다")
	}
}

// TestLoginCountsMalformedBodiesBeforeParsing 은 로그인의 요청자 한도가 본문을 읽기 전이라는 것이다 - 깨진 본문(파싱 실패)을 쏟는
// 쪽도 한도를 쓰고, 그 뒤의 멀쩡한 시도는 429 다. 앞선 판은 파싱이 먼저라 깨진 본문이 한도에 안 걸렸다. 본문 상한(MaxBodyBytes)을
// 넘은 폼도 「폼을 못 읽었다」 거절이고 같은 한도를 쓴다.
func TestLoginCountsMalformedBodiesBeforeParsing(t *testing.T) {
	e := newAccountEnv(t, stoppedClock)
	post := func(body string) int {
		r := loginPost(t, testMount+"/login", nil)
		r.Body = io.NopCloser(strings.NewReader(body))
		r.ContentLength = int64(len(body))
		r.RemoteAddr = "203.0.113.70:1"
		rec := httptest.NewRecorder()
		e.h.ServeHTTP(rec, r)
		return rec.Code
	}
	for i := 0; i < attemptBurst-1; i++ {
		if c := post("login=%zz"); c != http.StatusUnauthorized {
			t.Fatalf("깨진 본문 %d 번째 %d - 폼을 못 읽었다는 거절이어야 한다", i, c)
		}
	}
	if c := post("password=" + strings.Repeat("x", 2<<20)); c != http.StatusUnauthorized {
		t.Fatalf("본문 상한을 넘은 폼 %d - 폼을 못 읽었다는 거절이어야 한다", c)
	}
	if c := post(url.Values{"login": {"boss"}, "password": {"wrong password!"}}.Encode()); c != http.StatusTooManyRequests {
		t.Fatalf("깨진 본문으로 요청자 한도를 다 쓴 뒤의 시도 %d - 깨진 본문이 한도 밖이다", c)
	}
}

// TestAccountScreenRoutesUseTheirConstants 는 라우트 표의 글자와 판정 상수가 같은 글자인지 본다 - 갈리면 화면 판정(쿠키 · 출처 · 비밀
// 응답)이 그 라우트를 놓친다.
func TestAccountScreenRoutesUseTheirConstants(t *testing.T) {
	routes := registeredRoutes(t)
	for _, want := range []string{
		"GET " + InvitePathPrefix + "{token}", "POST " + InvitePathPrefix + "{token}",
		"GET " + ResetPathPrefix + "{token}", "POST " + ResetPathPrefix + "{token}", "POST " + invitePostPath, "POST " + resetPostPath,
		"GET " + DeviceVerifyPath, "POST " + devicePreviewPath, "POST " + deviceApprovePath,
		"GET " + AdminPath, "POST " + adminInvitePath, "POST " + adminResetLinkPath, "POST " + adminProjectRemovePath,
		"POST " + adminAttachLimitsPath,
	} {
		if _, ok := routes[want]; !ok {
			t.Errorf("라우트 %s 가 등록돼 있지 않다", want)
		}
	}
	for route := range routes {
		method, path, _ := strings.Cut(route, " ")
		if strings.HasPrefix(path, adminActionPrefix) {
			if _, ok := AccountScreenWrite(method, path); !ok {
				t.Errorf("%s 가 계정 화면 쓰기 판정 밖이다", route)
			}
			if !JudgeScreenPath(path) || !JudgeScreenWrite(method, path).Screen {
				t.Errorf("%s 가 화면 경로 판정 밖이다", route)
			}
		}
	}
}

// secretFields 는 응답에 실리면 비밀인 값의 칸 이름이다: 로그인 코드(LoginCode), 기기 승인을 기다리는 사람 코드(UserCode), 초대 ·
// 재설정 링크의 토큰(Token), 기기 코드(DeviceCode).
var secretFields = map[string]bool{"LoginCode": true, "UserCode": true, "Token": true, "DeviceCode": true}

// secretSinks 는 함수 몸에서 그 칸을 읽거나(x.UserCode) 채우는(UserCode: …) 자리다. 부르는 자리의 선택자(dec.Token() 같은 메서드)는
// 칸이 아니라 세지 않는다.
func secretSinks(f *authzaudit.Func) []token.Pos {
	var out []token.Pos
	called := map[*ast.SelectorExpr]bool{}
	ast.Inspect(f.Decl.Body, func(n ast.Node) bool {
		if c, ok := n.(*ast.CallExpr); ok {
			if sel, ok := c.Fun.(*ast.SelectorExpr); ok {
				called[sel] = true
			}
		}
		return true
	})
	ast.Inspect(f.Decl.Body, func(n ast.Node) bool {
		switch x := n.(type) {
		case *ast.SelectorExpr:
			if secretFields[x.Sel.Name] && !called[x] {
				out = append(out, x.Pos())
			}
		case *ast.KeyValueExpr:
			if id, ok := x.Key.(*ast.Ident); ok && secretFields[id.Name] {
				out = append(out, x.Pos())
			}
		}
		return true
	})
	return out
}

// TestSecretResponsesAreFoundFromSource 는 비밀 응답 판정(JudgeSecretResponse - 참이면 멱등 표가 응답 본문을 원장에 남기지 않는다)을
// 손 목록이 아니라 소스로 잰다: 등록된 쓰기 처리기마다 비밀 칸(secretFields)에 닿는 길(api · service 호출 그래프, authzaudit)을 찾아
// 그 판정과 양쪽으로 맞댄다. 새 쓰기가 비밀을 응답에 실으면 빨개지고, 판정에만 남은 경로도 빨개진다. 세션 이전 경로는 멱등 표를 아예 안
// 타므로(withIdempotency) 뺀다.
func TestSecretResponsesAreFoundFromSource(t *testing.T) {
	g := apiGraph(t)
	routes, err := g.RouteHandlers("s.routes")
	if err != nil {
		t.Fatal(err)
	}
	writes, secret := 0, 0
	for pat, h := range routes {
		method, path, ok := strings.Cut(pat, " ")
		if !ok || !isWrite(method) || JudgePreSessionPath(path) {
			continue
		}
		writes++
		reach := g.Reaches(h, secretSinks)
		if reach != nil {
			secret++
		}
		switch judged := JudgeSecretResponse(path); {
		case reach != nil && !judged:
			t.Errorf("%s 의 응답이 비밀 칸에 닿는데(%s) JudgeSecretResponse 가 거짓이다 - 멱등 표가 그 비밀을 원장에 남긴다",
				pat, strings.Join(reach, " → "))
		case reach == nil && judged:
			t.Errorf("%s 가 JudgeSecretResponse 참인데 비밀 칸에 안 닿는다 - 판정에서 지워라", pat)
		}
	}
	t.Logf("쓰기 %d개 중 비밀 응답 %d개", writes, secret)
	if writes < 30 || secret != 5 {
		t.Fatalf("쓰기 %d · 비밀 응답 %d - 훑기가 무너졌거나 비밀 응답이 늘었다(늘었으면 이 수를 고쳐라)", writes, secret)
	}
}

// TestRedactTokensMasksEveryKind 는 로그로 가는 글의 토큰 꼴이 접두만 남는지 본다.
func TestRedactTokensMasksEveryKind(t *testing.T) {
	inv, _ := auth.NewToken(auth.InviteToken)
	rst, _ := auth.NewToken(auth.ResetToken)
	poll, _ := auth.NewToken(auth.DeviceCode)
	got := auth.RedactTokens("smtp: 550 link https://x.example/invite/" + inv + "?a=1 and /reset/" + rst + " poll " + poll)
	if strings.Contains(got, inv[4:]) || strings.Contains(got, rst[4:]) || strings.Contains(got, poll[4:]) ||
		!strings.Contains(got, "/invite/fdi_…?a=1") || !strings.Contains(got, "poll fdc_…") {
		t.Fatalf("가린 글 %q", got)
	}
}

// TestAdminWriteReplayRechecksTheAdmin 는 화면 밖의 관리자 쓰기(REST 계정 끄기)와 남의 기기 철회도 강등 뒤 같은 키의 재생이 옛 성공을
// 못 받는지 본다(ReplayRule · replayAuthorized).
func TestAdminWriteReplayRechecksTheAdmin(t *testing.T) {
	e := newAccountEnv(t)
	deputyCookie, _ := e.signup(e.invite(auth.RoleAdmin), "deputy", "")
	e.signup(e.invite(auth.RoleMember), "kim", "")
	kim := e.accountID("kim")
	dev := bearer(e.device("m-admin", e.admin.AccountID))
	e.device("m-kim", kim)
	key, key2 := withKey("rest-admin-1"), withKey("rest-revoke-1")
	if w := e.do(http.MethodPatch, "/api/v1/admin/accounts/"+kim, map[string]any{"disabled": true}, dev, key); w.Code != http.StatusOK {
		t.Fatalf("REST 계정 끄기 %d %s", w.Code, w.Body.String())
	}
	// 관리자는 남의 기기도 철회한다(대조군: 강등 전의 재생은 된다).
	if w := e.do(http.MethodPost, "/api/v1/devices/m-kim/revoke", nil, dev, key2); w.Code != http.StatusOK {
		t.Fatalf("관리자의 기기 철회 %d %s", w.Code, w.Body.String())
	}
	if w := e.do(http.MethodPost, "/api/v1/devices/m-kim/revoke", nil, dev, key2); w.Code != http.StatusOK || w.Header().Get("Idempotency-Replayed") != "true" {
		t.Fatalf("강등 전 기기 철회 재생 %d replayed=%q", w.Code, w.Header().Get("Idempotency-Replayed"))
	}
	if w := e.form("/actions/admin/account-role", url.Values{"id": {e.admin.AccountID}, "role": {"member"}}, deputyCookie); w.Code != http.StatusSeeOther {
		t.Fatalf("강등 %d %s", w.Code, w.Body.String())
	}
	w := e.do(http.MethodPatch, "/api/v1/admin/accounts/"+kim, map[string]any{"disabled": true}, dev, key)
	if w.Code != http.StatusForbidden || w.Header().Get("Idempotency-Replayed") == "true" {
		t.Fatalf("강등 뒤 REST 재생 %d replayed=%q", w.Code, w.Header().Get("Idempotency-Replayed"))
	}
	// 기기 철회: 같은 키를 강등 뒤에 다시 내면 지금 주체(회원 · 남의 기기)로 403 이다.
	w = e.do(http.MethodPost, "/api/v1/devices/m-kim/revoke", nil, dev, key2)
	if w.Code != http.StatusForbidden || w.Header().Get("Idempotency-Replayed") == "true" {
		t.Fatalf("강등 뒤 기기 철회 재생 %d replayed=%q %s", w.Code, w.Header().Get("Idempotency-Replayed"), w.Body.String())
	}
	// 같은 키 · 같은 본문을 다른 표기의 경로로 내도 옛 성공은 안 나간다. 푼 경로는 같지만(`admin%2Faccounts` → `admin/accounts`)
	// mux 가 고르는 라우트가 다르다 - 지문이 푼 경로로 지어지면 재생 판정이 재시도의 라우트(관리자 쓰기가 아님)로 갈려 그대로 나간다.
	// 메서드의 대소문자도 같다 - mux 는 `patch` 를 `PATCH` 라우트로 고르지 않는다.
	for _, c := range []struct{ method, target string }{
		{http.MethodPatch, "/api/v1/admin%2Faccounts/" + kim},
		{"patch", "/api/v1/admin/accounts/" + kim},
	} {
		w = e.do(c.method, c.target, map[string]any{"disabled": true}, dev, key)
		if w.Code == http.StatusOK || w.Header().Get("Idempotency-Replayed") == "true" {
			t.Fatalf("다른 표기(%s %s)의 강등 뒤 재생 %d replayed=%q %s", c.method, c.target, w.Code, w.Header().Get("Idempotency-Replayed"), w.Body.String())
		}
	}
}

// TestDeviceOwnerReplayReadsTheIDLikeTheMux 는 자기 기기 철회의 재생이 고정 마디가 이스케이프된 경로에서도 mux 가 준 그 id 로 주인을
// 재는지 본다 - 접두 글자로 잘라 내면 엉뚱한 id 로 주인이 비어 자기 기기의 재시도가 403 이 된다.
func TestDeviceOwnerReplayReadsTheIDLikeTheMux(t *testing.T) {
	e := newAccountEnv(t)
	e.signup(e.invite(auth.RoleMember), "kim", "")
	kim := e.accountID("kim")
	dev := bearer(e.device("m-kim", kim))
	e.device("m-kim-2", kim)
	const target = "/api/v1/devic%65s/m-kim-2/revoke"
	key := withKey("own-revoke-1")
	if w := e.do(http.MethodPost, target, nil, dev, key); w.Code != http.StatusOK {
		t.Fatalf("자기 기기 철회 %d %s", w.Code, w.Body.String())
	}
	if w := e.do(http.MethodPost, target, nil, dev, key); w.Code != http.StatusOK || w.Header().Get("Idempotency-Replayed") != "true" {
		t.Fatalf("자기 기기 철회의 재생 %d replayed=%q %s", w.Code, w.Header().Get("Idempotency-Replayed"), w.Body.String())
	}
	for _, c := range []struct {
		escaped, want string
		ok            bool
	}{
		{"/api/v1/devices/m1/revoke", "m1", true},
		{"/api/v1/devic%65s/m1/revoke", "m1", true},
		{"/api/v1/devices/m%2F1/revoke", "m/1", true},
		{"/api/v1/devices/m1/x/revoke", "", false},
		{"/api/v1/devices/m%zz/revoke", "", false},
	} {
		if got, ok := PatternValue(deviceRevokePattern, c.escaped, "id"); got != c.want || ok != c.ok {
			t.Errorf("PatternValue(%q) = (%q, %v), 기대 (%q, %v)", c.escaped, got, ok, c.want, c.ok)
		}
	}
}

// TestReplayRuleNamesRegisteredRoutes 는 재생의 인가 갈래가 mux 가 실제로 고르는 패턴으로 갈리는지 본다 - 패턴 글자가 등록 글자와
// 어긋나면 그 쓰기의 재검사가 조용히 빠진다. %2F 를 품은 id 도 라우터가 고른 동작 그대로 갈린다.
func TestReplayRuleNamesRegisteredRoutes(t *testing.T) {
	e := newAccountEnv(t)
	for _, c := range []struct {
		method, target string
		want           replayRule
	}{
		{http.MethodPost, "/api/v1/projects/p1/remove", replayNeedsProjectAdmin},
		{http.MethodPost, "/api/v1/projects/a%2Fb/remove", replayNeedsProjectAdmin},
		{http.MethodPatch, "/api/v1/admin/accounts/a1", replayNeedsAdmin},
		{http.MethodPost, "/api/v1/devices/m1/revoke", replayNeedsDeviceOwner},
		{http.MethodPost, "/api/v1/devices/m%2F1/revoke", replayNeedsDeviceOwner},
		{http.MethodPost, screen.ProjectViewPath, replayNeedsProjectAdmin},
		{http.MethodPost, adminProjectRemovePath, replayNeedsProjectAdmin},
		{http.MethodGet, screen.ProjectViewPath, replayAsIs},
		{http.MethodPost, "/api/v1/projects/p1", replayAsIs},
		{http.MethodPost, "/api/v1/sessions", replayAsIs},
		{http.MethodPost, "/api/v1/items/x/assign", replayNeedsAssign},
		{http.MethodPost, "/api/v1/items/x/label", replayAsIs},
		{http.MethodPost, "/api/v1/projects/p1/subprojects", replaySubprojectWrite},
		{http.MethodPost, "/api/v1/projects/a%2Fb/subprojects", replaySubprojectWrite},
		{http.MethodGet, "/api/v1/projects/p1/subprojects", replayAsIs},
		{http.MethodPost, "/api/v1/items/x/subproject", replaySubprojectPin},
		{http.MethodPost, "/api/v1/items/a%2Fb/subproject", replaySubprojectPin},
		{http.MethodPost, "/api/v1/items/x/subprojects", replayAsIs},
		{http.MethodPost, "/api/v1/items/x/parent", replayItemParent},
		{http.MethodPost, "/api/v1/items/a%2Fb/parent", replayItemParent},
		{http.MethodGet, "/api/v1/items/x/parent", replayAsIs},
		{http.MethodPost, "/api/v1/items/x/parents", replayAsIs},
		// 서버 보드의 화면 쓰기 - 카드 id 는 본문에 있어 경로에 없다(재인가가 본문 id 로 짓는다, replayActInput).
		{http.MethodPost, uiActPath, replayNeedsHumanAct},
		{http.MethodPost, uiAssignPath, replayNeedsAssign},
		{http.MethodPost, uiProjectViewPath, replayNeedsProjectAdmin},
		{http.MethodPost, uiAddPath, replayUIAdd},
		// 회수 셋은 업무 트랜잭션 멱등이다(txLedgerRule - 미들웨어가 재생하지 않고, 기록은 rc 이름 공간 아래).
		{http.MethodPost, uiReclaimPath, replayUIRecover},
		{http.MethodPost, uiLaneReleasePath, replayUIRecover},
		{http.MethodPost, uiDropPath, replayUIRecover},
		// 부모 묶기도 업무 트랜잭션 멱등이고 기록은 같은 보드 이름 공간이다(BoardIdemKey).
		{http.MethodPost, uiParentPath, replayUIParent},
		// 저장된 보기 · 탭 자리도 업무 트랜잭션 멱등이고 기록은 보드 이름 공간이다. 읽기 둘은 그대로 재생(GET 은 멱등 키를 안 탄다).
		{http.MethodPost, uiViewsPath, replayUIView},
		{http.MethodPost, uiViewPrefsPath, replayUIView},
		{http.MethodGet, uiViewsJSONPath, replayAsIs},
		{http.MethodGet, uiQueryPath, replayAsIs},
		{http.MethodGet, uiTimelinePath, replayAsIs},
		{http.MethodGet, uiStatsPath, replayAsIs},
		{http.MethodGet, "/ui/progress.json", replayAsIs},
		{http.MethodGet, "/ui/board.json", replayAsIs},
		// 기기 API 의 쓰기 둘은 업무가 멱등 정본이다(미들웨어가 아무 응답도 안 남긴다). 시도 목록 GET 은 멱등 키를 안 탄다.
		{http.MethodPut, "/api/v1/devices/self/sessions", replayDeviceAPI},
		{http.MethodPost, "/api/v1/notifications/7/delivered", replayDeviceAPI},
		{http.MethodPost, "/api/v1/notifications/7/ack", replayAsIs},
		{http.MethodGet, "/api/v1/devices/self/attempts", replayAsIs},
		// 보드 답의 전달 보고 둘은 업무 트랜잭션 멱등이다(txLedgerRule - 미들웨어가 재생하지 않고, 서비스가 대화 증명을 다시 잰 뒤 재생한다).
		{http.MethodPost, "/api/v1/deliveries/0123456789ab/emitted", replayDelivery},
		{http.MethodPost, "/api/v1/deliveries/0123456789ab/received", replayDelivery},
	} {
		r := httptest.NewRequest(c.method, c.target, nil)
		_, pattern := e.srv.mux.Handler(r)
		if got := ReplayRule(r.Method, pattern, r.URL.Path); got != c.want {
			t.Errorf("%s %s (패턴 %q) → %v, 기대 %v", c.method, c.target, pattern, got, c.want)
		}
	}
}

// TestRecordedResponseKeepsTheRedirect 는 멱등 기록이 리다이렉트의 목적지를 담았다가 그대로 돌려주는지, 그 밖의 응답은 손대지 않는지 본다.
func TestRecordedResponseKeepsTheRedirect(t *testing.T) {
	h := http.Header{}
	h.Set("Location", "../admin?notice=role")
	h.Set("Content-Type", "text/html")
	ct, b := RecordedResponse(http.StatusSeeOther, h, nil)
	if loc, _, body := ReplayedResponse(http.StatusSeeOther, ct, b); loc != "../admin?notice=role" || len(body) != 0 {
		t.Fatalf("303 의 재생 Location=%q 본문=%q", loc, body)
	}
	h2 := http.Header{}
	h2.Set("Content-Type", "application/json")
	ct, b = RecordedResponse(http.StatusOK, h2, []byte(`{"ok":true}`))
	if loc, outType, body := ReplayedResponse(http.StatusOK, ct, b); loc != "" || outType != "application/json" || string(body) != `{"ok":true}` {
		t.Fatalf("200 의 재생 %q %q %q", loc, outType, body)
	}
	// 3xx 가 아닌 응답이 우연히 그 꼴을 달고 와도 Location 으로 읽지 않는다.
	if loc, _, _ := ReplayedResponse(http.StatusOK, replayLocationType, []byte("/x")); loc != "" {
		t.Fatalf("200 을 리다이렉트로 읽었다: %q", loc)
	}
}

// TestSecretPathsAreGuardedOutermost 는 토큰을 싣는 경로의 응답이 앞 층의 거절에도 비밀 머리를 달고, 정규화 안 된 꼴은 mux 의
// 리다이렉트(Location 에 토큰) 대신 404 인지, 세션 이전 경로가 토큰 한 마디뿐인지 본다.
func TestSecretPathsAreGuardedOutermost(t *testing.T) {
	e := newAccountEnv(t)
	tok := e.invite(auth.RoleMember)
	// 토큰 한 마디보다 깊은 꼴(`/invite/<토큰>/x`)도 404 다 - 그 경로는 인증 게이트의 401 로그인 폼에 닿고, 폼의 next 와 로그인 뒤
	// 303 Location 이 토큰을 되비춘다. 본문에도 토큰이 없어야 한다.
	for _, p := range []string{"/x/../invite/" + tok, "//invite/" + tok, "/invite/" + tok + "/", "/reset//" + tok, "/x%2Fy/../invite/" + tok,
		"/invite/" + tok + "/x", "/reset/" + tok + "/x", "/invite/" + tok + "/x/y"} {
		w := e.page(p, "")
		if w.Code != http.StatusNotFound || strings.Contains(w.Header().Get("Location"), tok[4:]) || strings.Contains(w.Body.String(), tok[4:]) {
			t.Errorf("정규화 안 된 %q → %d Location=%q 본문에 토큰 %v", p, w.Code, w.Header().Get("Location"), strings.Contains(w.Body.String(), tok[4:]))
		}
		assertSecretHeaders(t, w, p)
	}
	// 앞 층(URL 관문)의 거절도 머리를 단다.
	w := e.page("/invite/"+tok+"%00", "")
	if w.Code == http.StatusOK {
		t.Fatalf("NUL 을 실은 초대 경로가 통했다")
	}
	assertSecretHeaders(t, w, "URL 관문의 거절")

	for p, want := range map[string]bool{
		"/invite/" + tok: true, "/reset/fdr_x": true, "/invite/": false, "/invite/a/b": false, "/reset/a/": false,
	} {
		if got := JudgePreSessionPath(p); got != want {
			t.Errorf("JudgePreSessionPath(%q) = %v, 기대 %v", p, got, want)
		}
	}
	// 경로 가운데의 같은 이름 마디는 비밀 경로가 아니다(이름이 reset 인 카운터 같은 정상 라우트를 404 로 끊지 않는다). 키는 요청에
	// 실리는 이스케이프된 꼴이다 - `%2F` 를 품은 마디를 mux 처럼 정리하면 뿌리가 되는 꼴도 비밀이다.
	for p, want := range map[string][2]bool{
		"/invite/x": {true, true}, "/reset/x": {true, true}, "//invite/x": {true, false}, "/a/../reset/x": {true, false},
		"/reset//x": {true, false}, "/invite/x/": {true, false}, "/api/v1/counters/reset/next": {false, true},
		"/api/v1/projects/p/invite/x": {false, true}, "/healthz": {false, true},
		"/x%2Fy/../invite/x": {true, false}, "/x%2Fy/../%69nvite/x": {true, false}, "/%69nvite/x": {true, true},
		"/api/v1/counters%2Freset/next": {false, true},
	} {
		u, err := url.ParseRequestURI(p) // 요청 줄과 같은 해석: `//invite/x` 는 호스트가 아니라 경로다
		if err != nil {
			t.Fatal(err)
		}
		if s, c := JudgeSecretPath(u.Path, u.EscapedPath()); s != want[0] || c != want[1] {
			t.Errorf("JudgeSecretPath(%q) = (%v, %v), 기대 %v", p, s, c, want)
		}
	}
}

// TestAdminDisableNeedsAnExplicitValue 는 끄기 폼에 값이 없거나 다른 값이면 켜기로 읽지 않고 거절하는지 본다.
func TestAdminDisableNeedsAnExplicitValue(t *testing.T) {
	e := newAccountEnv(t)
	e.signup(e.invite(auth.RoleMember), "kim", "")
	kim := e.accountID("kim")
	if w := e.form("/actions/admin/account-disable", url.Values{"id": {kim}, "disabled": {"1"}}, e.adminCookie); w.Code != http.StatusSeeOther {
		t.Fatalf("끄기 %d %s", w.Code, w.Body.String())
	}
	for _, v := range []url.Values{{"id": {kim}}, {"id": {kim}, "disabled": {"true"}}, {"id": {kim}, "disabled": {""}}} {
		if w := e.form("/actions/admin/account-disable", v, e.adminCookie); w.Code != http.StatusBadRequest {
			t.Errorf("값 %v 의 끄기 폼 %d", v, w.Code)
		}
	}
	if e.rawCell("SELECT count(*) FROM account WHERE id = '"+kim+"' AND disabled_at IS NOT NULL") != "1" {
		t.Fatal("값 없는 폼이 꺼 둔 계정을 켰다")
	}
}

// TestInviteLinkHasItsOwnAttemptLimit 는 같은 링크를 주소를 바꿔 가며 두드려도 링크마다 한도가 서는지 본다(LinkTarget). 대상 겹은
// 선착순이 아니라 버킷이 바닥나면 망마다 몫이 있다 - 링크 하나의 통과는 버킷 + 몫 전체를 못 넘는다.
func TestInviteLinkHasItsOwnAttemptLimit(t *testing.T) {
	e := newAccountEnv(t, stoppedClock)
	tok := e.invite(auth.RoleMember)
	refused, tries := 0, attemptTargetBurst+attemptTargetShareTotalBurst+1
	for i := 0; i < tries; i++ {
		if w := e.page("/invite/"+tok, "", withRemote("198.51."+itoa(i+1)+".1:4000")); w.Code == http.StatusTooManyRequests {
			refused++
		}
	}
	if refused != 1 {
		t.Fatalf("망마다 다른 요청 %d 번 중 링크 한도에 막힌 것이 %d 번이다(기대 1)", tries, refused)
	}
	if LinkTarget(tok) == "" || strings.Contains(LinkTarget(tok), tok[4:]) || LinkTarget("") != "" {
		t.Fatalf("링크 대상 키 %q", LinkTarget(tok))
	}
}

// TestAdminProjectsCarryTheSubprojectsLink 는 관리 화면의 프로젝트 행이 그 프로젝트 갈래 관리 화면 주소를 관리 화면 기준 상대로 싣는지 잰다
// (screen.SubprojectsPath - 경로 접두 뒤에서도 맞는 상대 참조).
func TestAdminProjectsCarryTheSubprojectsLink(t *testing.T) {
	e := newAccountEnv(t)
	e.openSessionWith("cc-adm", nil, bearer(e.device("m-adm", e.admin.AccountID))) // 프로젝트를 등록한다
	adm := view[screen.Admin](t, e.page(AdminPath, e.adminCookie))
	if len(adm.Projects) != 1 || adm.Projects[0].Subprojects != "./projects/"+testProject+"/subprojects" {
		t.Fatalf("관리 화면 프로젝트 행 = %+v - 갈래 관리 화면 상대 주소를 실어야 한다", adm.Projects)
	}
}

// TestSubprojectsLinkLandsOnBoardThroughTheGate 는 관리 화면의 「갈래 관리」 링크를 조립한 라우터 전체(게이트 사슬 + 화면 폴백)로 따라간다:
// 웹 쿠키로 링크 → 303 → 보드(200 HTML)에 그 프로젝트의 갈래 화면 질의로 도착하고, 리버스 프록시 경로 접두 아래에서도 각 걸음이 접두 안에
// 착지한다. 키에 `/`(a/b - 인증 관문이 라우터와 같은 이스케이프된 마디로 쿠키를 받아야 한다)와 `..`(lib..v2 - 상대 참조가 질의 · 마디 안의
// 점을 점 마디로 접으면 안 된다)가 든 프로젝트로 잰다. 쿠키 없이는 401 이고, 그 주소의 쓰기는 출처 대조를 탄다(다른 출처 403, 원장 0).
func TestSubprojectsLinkLandsOnBoardThroughTheGate(t *testing.T) {
	e := newAccountEnv(t)
	e.withScreen()
	keys := []string{"a/b", "lib..v2"}
	for _, id := range keys {
		if err := e.st.UpsertProject(t.Context(), model.Project{ID: id, Path: "/nope/" + strings.ReplaceAll(id, "/", "-")}); err != nil {
			t.Fatal(err)
		}
	}
	adm := view[screen.Admin](t, e.page(AdminPath, e.adminCookie))
	links := map[string]string{}
	for _, p := range adm.Projects {
		links[p.ID] = p.Subprojects
	}
	follow := func(prefix string, from *url.URL, ref string) (*url.URL, string) {
		t.Helper()
		r, err := url.Parse(ref)
		if err != nil {
			t.Fatalf("%q 를 못 읽었다: %v", ref, err)
		}
		u := from.ResolveReference(r)
		path, ok := strings.CutPrefix(u.EscapedPath(), prefix+"/")
		if !ok {
			t.Fatalf("%s 에서 %q 를 따라가면 %s - 경로 접두 %q 밖에 착지했다", from, ref, u, prefix)
		}
		target := "/" + path
		if u.RawQuery != "" {
			target += "?" + u.RawQuery
		}
		return u, target
	}
	for _, id := range keys {
		if want := "./projects/" + url.PathEscape(id) + "/subprojects"; links[id] != want {
			t.Fatalf("%s 의 갈래 관리 링크 = %q - %q 여야 한다(점 마디가 아닌 `..` 를 뿌리로 접지 않는다)", id, links[id], want)
		}
		for _, prefix := range []string{"", "/dcp-dev-board"} {
			admin, _ := url.Parse("http://example.com" + prefix + testMount + AdminPath)
			at, target := follow(prefix+testMount, admin, links[id])
			w := e.page(target, e.adminCookie)
			if w.Code != http.StatusSeeOther {
				t.Fatalf("%s[%s] 링크 %s = %d %s - 쿠키로 303 이어야 한다(인증 관문이 라우터와 같은 마디로 화면 주소를 알아야 한다)", id, prefix, target, w.Code,
					clip(w.Body.String(), 200))
			}
			board, target := follow(prefix+testMount, at, w.Header().Get("Location"))
			if q := board.Query(); board.EscapedPath() != prefix+testMount+"/" || q.Get("page") != "subprojects" || q.Get("project") != id {
				t.Errorf("%s[%s] 303 = %s - 보드 뿌리의 갈래 화면(project=%s)이어야 한다", id, prefix, board, id)
			}
			if w := e.page(target, e.adminCookie); w.Code != http.StatusOK || !strings.Contains(w.Header().Get("Content-Type"), "text/html") {
				t.Errorf("%s[%s] 보드 %s = %d %s - 보드 문서가 와야 한다", id, prefix, target, w.Code, w.Header().Get("Content-Type"))
			}
		}
		// 탑재 밖의 그 주소는 인증된 요청(옛 Path=/ 쿠키)이면 탑재 안으로 보낸다(JudgeMountRedirect) - 쿠키 없이는 이름 없는 안내(401)이고,
		// 탑재 안에서 쿠키 없이도 401 이다.
		if w := e.do(http.MethodGet, screen.SubprojectsPath(id), nil, withHeader("Accept", "text/html")); w.Code != http.StatusUnauthorized ||
			w.Header().Get("Location") != "" {
			t.Errorf("%s 탑재 밖 쿠키 없이 = %d %q - 이름 없는 안내(401)여야 한다", id, w.Code, w.Header().Get("Location"))
		}
		if w := e.do(http.MethodGet, screen.SubprojectsPath(id), nil, withCookie(SessionCookieName, e.adminCookie)); w.Code != http.StatusSeeOther {
			t.Errorf("%s 탑재 밖 = %d - 탑재 안으로 303 이어야 한다", id, w.Code)
		} else if out, _ := url.Parse("http://example.com" + screen.SubprojectsPath(id)); true {
			if at, _ := follow("", out, w.Header().Get("Location")); at.EscapedPath() != testMount+screen.SubprojectsPath(id) {
				t.Errorf("%s 탑재 밖 303 이 %s 로 간다 - %s 여야 한다", id, at, testMount+screen.SubprojectsPath(id))
			}
		}
		if w := e.do(http.MethodGet, testMount+screen.SubprojectsPath(id), nil); w.Code != http.StatusUnauthorized {
			t.Errorf("%s 쿠키 없이 = %d - 401 이어야 한다", id, w.Code)
		}
		// 쿠키 없이 연 브라우저는 그 자리에서 로그인 폼을 본다 - 폼 action 도 접두 안의 /login 에 닿아야 한다(기준은 이스케이프된 경로).
		for _, prefix := range []string{"", "/dcp-dev-board"} {
			w := e.page(screen.SubprojectsPath(id), "")
			if w.Code != http.StatusUnauthorized {
				t.Fatalf("%s[%s] 쿠키 없이 화면 = %d - 401 로그인 폼이어야 한다", id, prefix, w.Code)
			}
			doc, _ := url.Parse("http://example.com" + prefix + testMount + screen.SubprojectsPath(id))
			if at, _ := follow(prefix+testMount, doc, view[screen.Login](t, w).Action); at.EscapedPath() != prefix+testMount+"/login" {
				t.Errorf("%s[%s] 로그인 폼 action 이 %s 로 풀린다 - %s%s/login 이어야 한다", id, prefix, at, prefix, testMount)
			}
		}
		// 쿠키를 받는 주소의 쓰기는 출처 대조를 탄다 - 지금 그 주소에 쓰기 라우트는 없지만 다른 출처는 라우트에 닿기 전에 403 이다.
		before := e.ledgerPrint()
		cookie := withCookie(SessionCookieName, e.adminCookie)
		if w := e.write(http.MethodPost, screen.SubprojectsPath(id), map[string]any{}, cookie, withHeader("Origin", "http://evil.example")); w.Code != http.StatusForbidden ||
			errorOf(t, w)["code"] != "cross_site_write_refused" {
			t.Errorf("%s 다른 출처 POST = %d %s - 403 cross_site_write_refused 여야 한다", id, w.Code, clip(w.Body.String(), 200))
		}
		if w := e.write(http.MethodPost, screen.SubprojectsPath(id), map[string]any{}, cookie, screenOrigin()); w.Code < 400 {
			t.Errorf("%s 같은 출처 POST = %d - 쓰기 라우트가 없다", id, w.Code)
		}
		if ch := businessChange(before, e.ledgerPrint()); len(ch) != 0 {
			t.Errorf("%s 의 POST 가 바꾼 표 %v", id, ch)
		}
	}
}

// TestResetDoneMessage 는 재설정 결과의 글이 끊은 기기 토큰과 지운 승인 대기 기기 요청을 따로 알리는지 본다 - 기기 토큰 없이 승인 대기만
// 있던 계정도 진행 중이던 fd login 을 다시 해야 한다는 것을 듣는다.
func TestResetDoneMessage(t *testing.T) {
	for _, c := range []struct {
		devices      int
		codes        int64
		devNote, cde bool
	}{{0, 0, false, false}, {2, 0, true, false}, {0, 1, false, true}, {1, 3, true, true}} {
		msg := resetDoneMessage(store.ResetResult{Login: "kim", RevokedDevices: c.devices, DroppedCodes: c.codes})
		if got := strings.Contains(msg, fmt.Sprintf("기기 %d 대도 끊었다", c.devices)); got != c.devNote {
			t.Errorf("기기 %d · 코드 %d: 기기 안내 %v - %v 여야 한다 %q", c.devices, c.codes, got, c.devNote, msg)
		}
		if got := strings.Contains(msg, fmt.Sprintf("기기 요청 %d 개도 지웠다", c.codes)); got != c.cde {
			t.Errorf("기기 %d · 코드 %d: 요청 안내 %v - %v 여야 한다 %q", c.devices, c.codes, got, c.cde, msg)
		}
		if (c.devNote || c.cde) != strings.Contains(msg, "fd login") {
			t.Errorf("기기 %d · 코드 %d: fd login 안내가 맞지 않다 %q", c.devices, c.codes, msg)
		}
	}
}

// TestDeliveryReportsAreTxLedgerRoutes 는 전달 보고가 업무 트랜잭션 멱등 라우트인가다: 미들웨어가 응답을 안 남기고(KeepIdemResponse) 같은
// 지문 기록도 재생하지 않고 핸들러로 넘긴다(idemRoute.txLedger) - 재생은 서비스가 대화 증명을 다시 잰 뒤에만 한다.
func TestDeliveryReportsAreTxLedgerRoutes(t *testing.T) {
	if !txLedgerRule(replayDelivery) || KeepIdemResponse(replayDelivery, http.StatusOK, "") ||
		!idemRouteOf(PersistVerdict{Persist: true}, replayDelivery).txLedger {
		t.Fatal("전달 보고가 업무 트랜잭션 멱등 라우트가 아니다 - 미들웨어 재생이 대화 증명을 건너뛴다")
	}
}
