package web

import (
	"bytes"
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"html"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/kweiza/flightdeck/internal/screen"
)

// ── 시험 도구 ──────────────────────────────────────────────────────────────

var (
	formRe     = regexp.MustCompile(`(?s)<form\b.*?</form>`)
	tagRe      = regexp.MustCompile(`(?s)<[^>]*>`)
	scriptRe   = regexp.MustCompile(`(?is)<(script|style)\b.*?</(script|style)>`)
	visAttrRe  = regexp.MustCompile(`\s(?:placeholder|title|aria-label|alt)="([^"]*)"`)
	actionAttr = regexp.MustCompile(`\saction="([^"]*)"`)
)

// formsOf 는 문서의 <form>…</form> 전부다(이 화면들의 폼은 겹치지 않는다).
func formsOf(doc string) []string { return formRe.FindAllString(doc, -1) }

// openTag 는 폼의 여는 태그다.
func openTag(form string) string {
	tag, _, _ := strings.Cut(form, ">")
	return tag + ">"
}

// actionOf 는 여는 태그의 action 값(이스케이프를 푼 것)이다. 속성이 없으면 ok 가 거짓이다.
func actionOf(form string) (string, bool) {
	m := actionAttr.FindStringSubmatch(openTag(form))
	if m == nil {
		return "", false
	}
	return html.UnescapeString(m[1]), true
}

// visibleLines 는 사람이 보는 글(텍스트 노드 · 보이는 속성)이다. <script> · <style> 은 뺀다.
func visibleLines(doc string) []string {
	doc = scriptRe.ReplaceAllString(doc, "")
	var out []string
	for _, m := range visAttrRe.FindAllStringSubmatch(doc, -1) {
		out = append(out, html.UnescapeString(m[1]))
	}
	for _, l := range strings.Split(html.UnescapeString(tagRe.ReplaceAllString(doc, "\n")), "\n") {
		if s := strings.TrimSpace(l); s != "" {
			out = append(out, s)
		}
	}
	return out
}

// render 는 화면 하나를 그 상태로 그린다. pattern 은 묶인 라우트 패턴이다(빈 글이면 게이트가 그린 화면).
func render(t *testing.T, v screen.View, status int, opts ...Option) *httptest.ResponseRecorder {
	t.Helper()
	rec := httptest.NewRecorder()
	Screens(opts...).Render(rec, httptest.NewRequest(http.MethodGet, "/", nil), status, v)
	return rec
}

func body(t *testing.T, v screen.View) string {
	t.Helper()
	rec := render(t, v, http.StatusOK)
	if rec.Code != http.StatusOK {
		t.Fatalf("%T 가 %d 로 나왔다:\n%s", v, rec.Code, rec.Body.String())
	}
	return rec.Body.String()
}

var at0 = time.Date(2026, 11, 29, 3, 4, 5, 0, time.UTC)

// evil 은 escaping 을 재는 값이다. 그대로 나가면 태그가 열리고, 속성 안이면 따옴표를 깨고 나간다.
const evil = `"><script>alert(1)</script>`

func mustNotLeak(t *testing.T, doc string) {
	t.Helper()
	if strings.Contains(doc, "<script>alert(1)</script>") || strings.Contains(doc, `"><script>`) {
		t.Fatal("값이 이스케이프 없이 문서로 샜다")
	}
}

// ── 공통: 상태 · 머리 · 로그 ───────────────────────────────────────────────

// allViews 는 화면 꼴 하나씩이다 - 꼴이 늘면 여기도 는다(TestScreensKeepGivenStatus 가 전수를 돈다).
var allViews = []screen.View{
	screen.Login{Action: "./login"},
	screen.Signup{Role: "member", ExpiresAt: at0},
	screen.Reset{Login: "kim", ExpiresAt: at0},
	screen.Device{PreviewAction: "actions/device/preview", ApproveAction: "actions/device/approve"},
	screen.Result{Title: "끝", Message: "됐다"},
	screen.Admin{Base: "./", Key: "k"},
	screen.RemoveProject{Project: "p", Action: "project-remove", Key: "k"},
	screen.PurgeAttachment{SHA: "ab", Action: "attachment-purge", Key: "k"},
	screen.Landing{Target: "./" + screen.LandingSlot + "/device"},
}

// TestScreensKeepGivenStatus 는 상태 코드가 받은 값 그대로인지 본다 - 화면 꼴이 상태를 고르지 않는다.
func TestScreensKeepGivenStatus(t *testing.T) {
	for _, v := range allViews {
		for _, status := range []int{http.StatusOK, http.StatusBadRequest, http.StatusUnauthorized, http.StatusNotFound,
			http.StatusConflict, http.StatusTooManyRequests} {
			rec := render(t, v, status)
			if rec.Code != status {
				t.Errorf("%T: 상태 %d 를 줬는데 %d 가 나갔다", v, status, rec.Code)
			}
			if ct := rec.Header().Get("Content-Type"); ct != "text/html; charset=utf-8" {
				t.Errorf("%T: Content-Type 이 %q 다", v, ct)
			}
			if cc := rec.Header().Get("Cache-Control"); cc != "no-store" {
				t.Errorf("%T: Cache-Control 이 %q 다 - 계정 화면이 캐시되면 뒤로 가기로 낡은 폼 · 링크가 되살아난다", v, cc)
			}
			if !strings.HasPrefix(rec.Body.String(), "<!doctype html>") || !strings.Contains(rec.Body.String(), "</html>") {
				t.Errorf("%T: 문서가 온전하지 않다", v)
			}
		}
	}
}

// TestScreensRefuseUnknownView 는 모르는 꼴(포인터 · nil)을 엉뚱한 화면으로 떨구지 않고 500 으로 내는지 본다.
func TestScreensRefuseUnknownView(t *testing.T) {
	for _, v := range []screen.View{nil, &screen.Login{}, &screen.Result{Link: "x"}} {
		rec := render(t, v, http.StatusOK)
		if rec.Code != http.StatusInternalServerError {
			t.Errorf("%T 가 %d 로 나갔다 - 500 이어야 한다", v, rec.Code)
		}
		if strings.Contains(rec.Body.String(), "<form") {
			t.Errorf("%T 에 폼이 나갔다", v)
		}
	}
}

func TestRouteLabelNeverCarriesPath(t *testing.T) {
	cases := []struct{ method, pattern, want string }{
		{"GET", "GET /invite/{token}", "GET /invite/{token}"},
		{"POST", "POST /reset/{token}", "POST /reset/{token}"},
		{"GET", "", "GET (gate)"},
		{"POST", "", "POST (gate)"},
	}
	for _, c := range cases {
		if got := RouteLabel(c.method, c.pattern); got != c.want {
			t.Errorf("RouteLabel(%q, %q) = %q, 기대 %q", c.method, c.pattern, got, c.want)
		}
	}
}

// failingWriter 는 본문 쓰기가 실패하는 응답이다(클라이언트가 끊은 경우) - writePage 가 route 를 로그에 싣는 갈래다.
type failingWriter struct{ h http.Header }

func (f *failingWriter) Header() http.Header       { return f.h }
func (f *failingWriter) WriteHeader(int)           {}
func (f *failingWriter) Write([]byte) (int, error) { return 0, errors.New("끊겼다") }

// TestScreensLogRouteWithoutPath 는 화면 로그의 route 에 요청 경로(비밀)가 안 실리는지 본다 - 전송 실패 · 모르는 꼴 두 갈래 다.
func TestScreensLogRouteWithoutPath(t *testing.T) {
	const secret = "s3cr3t-invite-token"
	for _, tc := range []struct {
		pattern, want string
		v             screen.View
		w             http.ResponseWriter
	}{
		// 전송 실패 갈래(writePage 의 WARN)
		{"GET /invite/{token}", "GET /invite/{token}", screen.Signup{}, &failingWriter{h: http.Header{}}},
		{"", "GET (gate)", screen.Login{}, &failingWriter{h: http.Header{}}},
		// 모르는 꼴 갈래(renderScreen 의 ERROR)
		{"GET /reset/{token}", "GET /reset/{token}", &screen.Reset{}, httptest.NewRecorder()},
	} {
		var logs bytes.Buffer
		r := httptest.NewRequest(http.MethodGet, "/invite/"+secret+"?t="+secret, nil)
		r.Pattern = tc.pattern
		w := tc.w
		Screens(WithLogger(slog.New(slog.NewTextHandler(&logs, nil)))).Render(w, r, http.StatusOK, tc.v)
		got := logs.String()
		if got == "" {
			t.Fatalf("%T: 로그가 없다 - 이 시험이 아무것도 안 잰다", tc.v)
		}
		if strings.Contains(got, secret) {
			t.Errorf("%T: 로그에 경로의 비밀이 실렸다:\n%s", tc.v, got)
		}
		if !strings.Contains(got, `route="`+tc.want+`"`) {
			t.Errorf("%T: 로그의 route 가 %q 가 아니다:\n%s", tc.v, tc.want, got)
		}
	}
}

// ── 가입 ──────────────────────────────────────────────────────────────────

func TestSignupForm(t *testing.T) {
	v := screen.Signup{
		Role: "admin", ExpiresAt: at0,
		Login: "kim", DisplayName: "김", Token: "fdi_tok",
		Devices: []screen.PendingDevice{
			{UserCode: "ABCD-EFGH", Name: "laptop", IP: "192.0.2.7", RequestedAt: at0},
			{UserCode: "WXYZ-1234", Name: "desk", IP: "192.0.2.8", RequestedAt: at0.Add(time.Minute)},
		},
	}
	doc := body(t, v)
	forms := formsOf(doc)
	if len(forms) != 1 {
		t.Fatalf("폼이 %d개다", len(forms))
	}
	f := forms[0]
	if !strings.Contains(openTag(f), `method="post"`) {
		t.Error("POST 가 아니다")
	}
	// 링크 토큰은 숨은 칸으로 실린다 - 폼은 탑재 안의 한 마디 경로(POST /invite)로 제출된다(api 가 Action 을 준다).
	if !strings.Contains(f, `<input type="hidden" name="token" value="fdi_tok">`) {
		t.Error("가입 폼에 링크 토큰의 숨은 칸이 없다")
	}
	// Action 이 비면 action 속성이 아예 없다.
	if a, ok := actionOf(f); ok {
		t.Errorf("Action 이 빈데 action=%q 가 있다", a)
	}
	for _, want := range []string{
		`name="login" value="kim"`, `name="display_name" value="김"`,
		`type="password" name="password"`, `type="password" name="password2"`,
		`value="ABCD-EFGH"`, `value="WXYZ-1234"`,
	} {
		if !strings.Contains(f, want) {
			t.Errorf("가입 폼에 %q 가 없다", want)
		}
	}
	// 암호는 다시 채우지 않는다 - 암호 칸에 value 가 없다.
	for _, m := range regexp.MustCompile(`<input[^>]*type="password"[^>]*>`).FindAllString(f, -1) {
		if strings.Contains(m, "value=") {
			t.Errorf("암호 칸에 값이 있다: %s", m)
		}
	}
	// 「승인하지 않는다」(빈 값)가 기본이고, 그것 하나만 골라져 있다.
	radios := regexp.MustCompile(`<input[^>]*type="radio"[^>]*>`).FindAllString(f, -1)
	if len(radios) != 3 {
		t.Fatalf("라디오가 %d개다 - 「승인하지 않는다」+ 기기 둘이어야 한다", len(radios))
	}
	if !strings.Contains(radios[0], `name="device" value=""`) || !strings.Contains(radios[0], "checked") {
		t.Errorf("첫 라디오가 「승인하지 않는다」(빈 값, 기본 선택)가 아니다: %s", radios[0])
	}
	for _, r := range radios[1:] {
		if strings.Contains(r, "checked") {
			t.Errorf("기기가 미리 골라져 있다: %s", r)
		}
	}
	for _, want := range []string{"승인하지 않는다", "터미널에 뜬 코드와 같은 것만 고른다", "laptop", "192.0.2.7",
		"2026-11-29 03:04 UTC", "관리자", "초대 만료"} {
		if !strings.Contains(doc, want) {
			t.Errorf("가입 화면에 %q 가 없다", want)
		}
	}
}

func TestSignupWithoutDevicesHasNoRadio(t *testing.T) {
	doc := body(t, screen.Signup{Role: "member", Action: "./accept"})
	if strings.Contains(doc, `type="radio"`) || strings.Contains(doc, "<fieldset") {
		t.Error("대기 기기가 없는데 기기 고르기가 나왔다")
	}
	if a, ok := actionOf(formsOf(doc)[0]); !ok || a != "./accept" {
		t.Errorf("Action 을 줬는데 action 이 %q(%v) 다", a, ok)
	}
}

func TestSignupEscapes(t *testing.T) {
	mustNotLeak(t, body(t, screen.Signup{
		Error: evil, Role: evil, Login: evil, DisplayName: evil, Action: evil, Token: evil,
		Devices: []screen.PendingDevice{{UserCode: evil, Name: evil, IP: evil}},
	}))
}

// ── 암호 정하기 ────────────────────────────────────────────────────────────

func TestResetForm(t *testing.T) {
	doc := body(t, screen.Reset{Login: "kim", ExpiresAt: at0, Error: "두 암호가 다르다", LiveDevices: 3, Token: "fdr_tok"})
	f := formsOf(doc)
	if len(f) != 1 {
		t.Fatalf("폼이 %d개다", len(f))
	}
	if a, ok := actionOf(f[0]); ok {
		t.Errorf("Action 이 빈데 action=%q 가 있다", a)
	}
	for _, want := range []string{`type="password" name="password"`, `type="password" name="password2"`, `method="post"`} {
		if !strings.Contains(f[0], want) {
			t.Errorf("폼에 %q 가 없다", want)
		}
	}
	// 값을 싣는 칸은 링크 토큰의 숨은 칸 하나다(POST /reset - 탑재 안의 한 마디 경로로 제출된다). 암호는 되비추지 않는다.
	if !strings.Contains(f[0], `<input type="hidden" name="token" value="fdr_tok">`) {
		t.Error("암호 정하기 폼에 링크 토큰의 숨은 칸이 없다")
	}
	if strings.Count(f[0], "value=") != 1 {
		t.Error("암호 정하기 폼에 되비춘 값이 있다")
	}
	for _, want := range []string{"kim", "2026-11-29 03:04 UTC", `<p class="err">두 암호가 다르다</p>`, "살아 있는 기기 토큰: 3 개"} {
		if !strings.Contains(doc, want) {
			t.Errorf("화면에 %q 가 없다", want)
		}
	}
	// 무엇이 끝나는지는 제출 단추 **앞**에 있다 - 누른 뒤에야 알면 안 된다.
	if notice, button := strings.Index(f[0], `<p class="warn">`+screen.ResetEnds+`</p>`), strings.Index(f[0], `<button type="submit">`); notice < 0 ||
		button < 0 || notice > button {
		t.Errorf("제출 단추 앞에 끊기는 것의 안내가 없다(안내 %d · 단추 %d)", notice, button)
	}
	if a, ok := actionOf(formsOf(body(t, screen.Reset{Action: "../reset/x"}))[0]); !ok || a != "../reset/x" {
		t.Errorf("Action 을 줬는데 action 이 %q(%v) 다", a, ok)
	}
	mustNotLeak(t, body(t, screen.Reset{Error: evil, Login: evil, Action: evil, Token: evil}))
}

// ── 기기 승인 ──────────────────────────────────────────────────────────────

func TestDeviceCodeStep(t *testing.T) {
	doc := body(t, screen.Device{PreviewAction: "actions/device/preview", ApproveAction: "actions/device/approve"})
	f := formsOf(doc)
	if len(f) != 1 {
		t.Fatalf("코드 단계의 폼이 %d개다 - 입력 폼 하나여야 한다", len(f))
	}
	if a, _ := actionOf(f[0]); a != "actions/device/preview" {
		t.Errorf("입력 폼 action 이 %q 다", a)
	}
	if !strings.Contains(f[0], `name="user_code"`) || strings.Contains(f[0], `type="hidden"`) {
		t.Error("입력 폼에 user_code 칸이 없거나 숨은 칸이다")
	}
	if strings.Contains(doc, "승인한다") || strings.Contains(doc, "actions/device/approve") {
		t.Error("미리보기 전에 승인 단추가 나왔다 - 코드만 친 손이 기기를 안 보고 승인한다")
	}
}

func TestDevicePreviewStep(t *testing.T) {
	doc := body(t, screen.Device{
		PreviewAction: "preview", ApproveAction: "approve",
		Preview: &screen.DevicePreview{UserCode: "ABCD-EFGH", Name: "laptop", IP: "192.0.2.7",
			RequestedAt: at0, ExpiresAt: at0.Add(10 * time.Minute), Target: "새 기기"},
	})
	f := formsOf(doc)
	if len(f) != 2 {
		t.Fatalf("미리보기 단계의 폼이 %d개다 - 승인 + 다른 코드 둘이어야 한다", len(f))
	}
	approve := f[0]
	if a, _ := actionOf(approve); a != "approve" {
		t.Errorf("승인 폼 action 이 %q 다", a)
	}
	if !strings.Contains(approve, `type="hidden" name="user_code" value="ABCD-EFGH"`) || !strings.Contains(approve, "승인한다") {
		t.Errorf("승인 폼에 숨은 user_code · 승인 단추가 없다:\n%s", approve)
	}
	if a, _ := actionOf(f[1]); a != "preview" || !strings.Contains(doc, "다른 코드") {
		t.Errorf("「다른 코드」 입력 폼이 PreviewAction 으로 가지 않는다(%q)", a)
	}
	for _, want := range []string{"laptop", "192.0.2.7", "2026-11-29 03:04 UTC", "2026-11-29 03:14 UTC", "새 기기"} {
		if !strings.Contains(doc, want) {
			t.Errorf("미리보기에 %q 가 없다", want)
		}
	}
	mustNotLeak(t, body(t, screen.Device{Error: evil, PreviewAction: evil, ApproveAction: evil,
		Preview: &screen.DevicePreview{UserCode: evil, Name: evil, IP: evil, Target: evil}}))
}

// ── 결과 ──────────────────────────────────────────────────────────────────

func TestResultShowsLinkOnceWithoutHref(t *testing.T) {
	const link = "../invite/tok-123"
	doc := body(t, screen.Result{Title: "초대를 만들었다", Message: "링크를 전하라", Link: link,
		LinkNote: "7일 뒤 만료된다", Back: "../admin", BackLabel: "관리로"})
	if !regexp.MustCompile(`<input id="once-link"[^>]*value="\.\./invite/tok-123"[^>]*readonly`).MatchString(doc) {
		t.Errorf("한 번 보이는 링크가 읽기 전용 칸에 없다:\n%s", doc)
	}
	// ★ 링크를 <a href> 로 걸지 않는다 - 관리자가 눌러서 써 버린다.
	for _, m := range regexp.MustCompile(`href="([^"]*)"`).FindAllStringSubmatch(doc, -1) {
		if strings.Contains(m[1], "tok-123") {
			t.Errorf("비밀 링크가 href 로 걸렸다: %s", m[0])
		}
	}
	if !strings.Contains(doc, `<a href="../admin">관리로</a>`) {
		t.Error("돌아가기 링크가 없다")
	}
	for _, want := range []string{"7일 뒤 만료된다", "초대를 만들었다", "링크를 전하라", "new URL(i.value, location.href).href"} {
		if !strings.Contains(doc, want) {
			t.Errorf("결과 화면에 %q 가 없다", want)
		}
	}
	// 스크립트는 값을 품지 않는다 - 늘 같은 글이라 CSP 해시가 렌더 결과와 같다.
	scripts := regexp.MustCompile(`(?s)<script>(.*?)</script>`).FindAllStringSubmatch(doc, -1)
	if len(scripts) != 1 {
		t.Fatalf("스크립트가 %d개다", len(scripts))
	}
	sum := sha256.Sum256([]byte(scripts[0][1]))
	if got := "'sha256-" + base64.StdEncoding.EncodeToString(sum[:]) + "'"; got != ResultScriptCSP() {
		t.Errorf("렌더된 스크립트의 해시 %s 가 ResultScriptCSP %s 와 다르다 - CSP 가 그 스크립트를 막는다", got, ResultScriptCSP())
	}
	if strings.Contains(scripts[0][1], "tok-123") {
		t.Error("스크립트 안에 링크 값이 있다")
	}
}

// TestLandingScript 는 탑재 밖 안내 화면이다: 탑재 이름을 품지 않고(넘어갈 자리는 이름 자리 screen.LandingSlot), 스크립트는 값을 품지 않아
// CSP 해시(LandingScriptCSP)가 렌더 결과와 같으며, localStorage 의 fd.mount 를 탑재 이름의 꼴로 잰 뒤에만 넘어간다. 값은 escaping 된다.
func TestLandingScript(t *testing.T) {
	for _, v := range []screen.Landing{{Target: "../" + screen.LandingSlot + "/device?code=A"}, {Target: "./" + screen.LandingSlot + "/logout", Post: true}, {}} {
		doc := body(t, v)
		scripts := regexp.MustCompile(`(?s)<script>(.*?)</script>`).FindAllStringSubmatch(doc, -1)
		if len(scripts) != 1 {
			t.Fatalf("스크립트가 %d개다", len(scripts))
		}
		sum := sha256.Sum256([]byte(scripts[0][1]))
		if got := "'sha256-" + base64.StdEncoding.EncodeToString(sum[:]) + "'"; got != LandingScriptCSP() {
			t.Errorf("렌더된 스크립트의 해시 %s 가 LandingScriptCSP %s 와 다르다", got, LandingScriptCSP())
		}
		for _, want := range []string{`localStorage.getItem("fd.mount")`, `/^fd-[0-9]{1,5}-[0-9a-f]{32}$/.test(m)`, `split("` + screen.LandingSlot + `")`} {
			if !strings.Contains(scripts[0][1], want) {
				t.Errorf("안내 스크립트에 %q 가 없다", want)
			}
		}
		post := `data-post=""`
		if v.Post {
			post = `data-post="1"`
		}
		if !strings.Contains(doc, `data-target="`+strings.ReplaceAll(v.Target, "&", "&amp;")+`"`) && v.Target != "" || !strings.Contains(doc, post) {
			t.Errorf("안내의 data- 속성이 %+v 와 다르다", v)
		}
		if !strings.Contains(doc, "fd whoami") {
			t.Error("안내에 보드 주소를 얻는 길(fd whoami)이 없다")
		}
	}
	mustNotLeak(t, body(t, screen.Landing{Target: evil}))
	rec := render(t, screen.Landing{}, http.StatusUnauthorized)
	if csp := rec.Header().Get("Content-Security-Policy"); !strings.Contains(csp, LandingScriptCSP()) || !strings.Contains(csp, ResultScriptCSP()) {
		t.Errorf("계정 화면 CSP %q 에 두 스크립트 해시가 다 있어야 한다", csp)
	}
}

func TestResultWithoutLinkHasNoLinkBox(t *testing.T) {
	doc := body(t, screen.Result{Title: "철회했다", Back: "./admin"})
	if strings.Contains(doc, "once-link") || strings.Contains(doc, "<script") {
		t.Error("링크가 없는데 링크 칸 · 스크립트가 나왔다")
	}
	if !strings.Contains(doc, `<a href="./admin">돌아간다</a>`) {
		t.Error("BackLabel 이 비면 「돌아간다」로 나와야 한다")
	}
	mustNotLeak(t, body(t, screen.Result{Title: evil, Message: evil, Link: evil, LinkNote: evil, Back: evil, BackLabel: evil}))
}

// ── 관리 ──────────────────────────────────────────────────────────────────

func adminFixture() screen.Admin {
	return screen.Admin{
		Notice: "초대를 거뒀다", Base: "../", Key: "web:admin:42", SelfID: "a-self",
		Accounts: []screen.AdminAccount{
			{ID: "a-self", Login: "boss", Role: "admin", HasPassword: true, LiveDevices: 1, CreatedAt: at0},
			{ID: "a-m", Login: "kim", DisplayName: "김", Email: "kim@example.invalid", Role: "member", LiveDevices: 2},
			{ID: "a-off", Login: "lee", Role: "member", Disabled: true},
		},
		Invites: []screen.AdminInvite{
			{ID: "i-live", Role: "member", State: "live", ExpiresAt: at0},
			{ID: "i-live2", Role: "admin", State: "live", ExpiresAt: at0},
			{ID: "i-used", Role: "admin", State: "used", UsedBy: "kim"},
			{ID: "i-rev", Role: "member", State: "revoked"},
			{ID: "i-exp", Role: "member", State: "expired"},
		},
		Devices: []screen.AdminDevice{
			{ID: "d-live", Account: "kim", Name: "laptop", TokenPrefix: "fdd_abcd", Live: true, IssuedAt: at0},
			{ID: "d-live2", Account: "lee", Name: "desk", TokenPrefix: "fdd_efgh", Live: true},
			{ID: "d-dead", Account: "kim", Name: "old", TokenPrefix: "fdd_0000", RevokedAt: at0},
		},
		Projects: []screen.AdminProject{{ID: "alpha", Pinned: true, Subprojects: "../projects/alpha/subprojects"},
			{ID: "beta", Archived: true, Subprojects: "../projects/beta/subprojects"}},
		Settings: []screen.AdminSetting{{Name: "FD_AUTH", Value: "accounts", Note: "계정 단계"}},
	}
}

// TestAdminProjectsLinkToSubprojects 는 프로젝트 절의 행마다 그 프로젝트 갈래 관리 화면으로 가는 링크(api 가 지은 상대 주소)가 있는지 잰다.
func TestAdminProjectsLinkToSubprojects(t *testing.T) {
	doc := body(t, adminFixture())
	for _, id := range []string{"alpha", "beta"} {
		mustContain(t, doc, `<a href="../projects/`+id+`/subprojects">갈래 관리</a>`, "프로젝트 절에 갈래 관리 링크가 없다")
	}
}

// adminForms 는 관리 화면의 폼을 action(쿼리 앞)과 key 로 가른다.
type adminForm struct{ path, key, body string }

func adminFormsOf(t *testing.T, doc string) []adminForm {
	t.Helper()
	var out []adminForm
	for _, f := range formsOf(doc) {
		if !strings.Contains(openTag(f), `method="post"`) {
			t.Errorf("POST 가 아닌 폼이 있다: %s", openTag(f))
		}
		a, ok := actionOf(f)
		if !ok {
			t.Fatalf("action 이 없는 폼: %s", openTag(f))
		}
		path, q, _ := strings.Cut(a, "?")
		key := strings.TrimPrefix(q, "key=")
		out = append(out, adminForm{path: path, key: key, body: f})
	}
	return out
}

func TestAdminFormsActionsAndKeys(t *testing.T) {
	doc := body(t, adminFixture())
	forms := adminFormsOf(t, doc)
	count := map[string]int{}
	keys := map[string]bool{}
	for _, f := range forms {
		if !strings.HasPrefix(f.path, "../") {
			t.Errorf("action %q 가 Base(../) 로 시작하지 않는다 - 상대경로 규칙이 깨졌다", f.path)
		}
		count[strings.TrimPrefix(f.path, "../")]++
		if !strings.HasPrefix(f.key, "web%3aadmin%3a42-") && !strings.HasPrefix(f.key, "web:admin:42-") {
			t.Errorf("폼 %s 의 키 %q 가 Key 접두로 시작하지 않는다", f.path, f.key)
		}
		if keys[f.key] {
			t.Errorf("키 %q 가 두 폼에 나온다 - 다른 행의 단추가 같은 키 · 다른 본문으로 409 가 된다", f.key)
		}
		keys[f.key] = true
	}
	want := map[string]int{
		"actions/admin/account-role":     2, // 자기 행 빼고
		"actions/admin/account-disable":  2, // 자기 행 빼고
		"actions/admin/reset-link":       3, // 자기 행도
		"actions/admin/invite":           1,
		"actions/admin/invite-revoke":    2, // live 만
		"actions/admin/device-revoke":    2, // Live 만
		"actions/project-view":           2,
		"actions/admin/project-remove":   2,
		"actions/admin/attachment-purge": 1,
	}
	for path, n := range want {
		if count[path] != n {
			t.Errorf("%s 폼이 %d개다, 기대 %d", path, count[path], n)
		}
	}
	if len(forms) != 17 {
		t.Errorf("폼이 %d개다, 기대 17", len(forms))
	}
	for _, f := range forms {
		switch strings.TrimPrefix(f.path, "../") {
		case "actions/admin/account-role":
			if strings.Contains(f.body, `value="a-self"`) {
				t.Error("자기 행에 역할 바꾸기가 있다")
			}
			if !strings.Contains(f.body, `name="id"`) || !strings.Contains(f.body, `<select name="role"`) {
				t.Errorf("역할 폼에 id · role 이 없다:\n%s", f.body)
			}
		case "actions/admin/account-disable":
			if strings.Contains(f.body, `value="a-self"`) {
				t.Error("자기 행에 끄기가 있다")
			}
			switch {
			case strings.Contains(f.body, `value="a-off"`):
				if !strings.Contains(f.body, `name="disabled" value="0"`) || !strings.Contains(f.key, "enable-a-off") {
					t.Errorf("꺼진 계정의 폼이 켜기(0)가 아니다:\n%s", f.body)
				}
			case strings.Contains(f.body, `value="a-m"`):
				if !strings.Contains(f.body, `name="disabled" value="1"`) || !strings.Contains(f.key, "disable-a-m") {
					t.Errorf("켜진 계정의 폼이 끄기(1)가 아니다:\n%s", f.body)
				}
			}
		case "actions/admin/invite":
			for _, w := range []string{`name="role"`, `<option value="member" selected>`, `<option value="admin">`, `name="email"`} {
				if !strings.Contains(f.body, w) {
					t.Errorf("초대 폼에 %q 가 없다", w)
				}
			}
		case "actions/admin/invite-revoke":
			if !strings.Contains(f.body, `name="id" value="i-live"`) && !strings.Contains(f.body, `name="id" value="i-live2"`) {
				t.Errorf("거두기가 live 초대가 아닌 것에 붙었다:\n%s", f.body)
			}
		case "actions/admin/device-revoke":
			if !strings.Contains(f.body, `name="id" value="d-live"`) && !strings.Contains(f.body, `name="id" value="d-live2"`) {
				t.Errorf("철회가 살아 있는 기기가 아닌 것에 붙었다:\n%s", f.body)
			}
		case "actions/project-view":
			if !strings.Contains(f.body, `name="back" value="admin"`) {
				t.Errorf("표시 축 폼에 back=admin 이 없다 - 대시보드로 떨어진다:\n%s", f.body)
			}
			switch {
			case strings.Contains(f.body, `name="project" value="alpha"`):
				if !strings.Contains(f.body, `name="axis" value="archive:alpha"`) {
					t.Errorf("보관 안 된 프로젝트의 축이 archive 가 아니다:\n%s", f.body)
				}
			case strings.Contains(f.body, `name="project" value="beta"`):
				if !strings.Contains(f.body, `name="axis" value="unarchive:beta"`) || !strings.Contains(f.body, "되살리기") {
					t.Errorf("보관된 프로젝트의 축이 unarchive 가 아니다:\n%s", f.body)
				}
			default:
				t.Errorf("표시 축 폼의 project 가 없다:\n%s", f.body)
			}
		case "actions/admin/project-remove":
			if !strings.Contains(f.body, `name="id"`) || !strings.Contains(f.body, `name="reason" required`) {
				t.Errorf("지우기 폼에 id · 필수 reason 이 없다:\n%s", f.body)
			}
		case "actions/admin/attachment-purge":
			if !strings.Contains(f.body, `name="sha256" required`) || !strings.Contains(f.body, `name="reason" required`) ||
				strings.Contains(f.body, `name="confirm"`) {
				t.Errorf("첨부 지우기 폼은 필수 sha256 · reason 의 세기여야 한다:\n%s", f.body)
			}
		}
	}
	// 자기 행에도 재설정 링크는 있다(자기 암호를 다시 정하는 길).
	self := 0
	for _, f := range forms {
		if strings.HasSuffix(f.path, "reset-link") && strings.Contains(f.body, `value="a-self"`) {
			self++
		}
	}
	if self != 1 {
		t.Errorf("자기 행의 재설정 링크 폼이 %d개다", self)
	}
}

func TestAdminShowsTablesAndNotice(t *testing.T) {
	doc := body(t, adminFixture())
	for _, want := range []string{
		`<p class="notice">초대를 거뒀다</p>`, "(나)", "kim@example.invalid", "꺼짐", "fdd_abcd", "철회됨",
		"살아 있음", "쓰임", "거둠", "만료", "FD_AUTH", "accounts", "계정 단계", "보관됨", "핀",
		`<a href="../">보드로</a>`,
	} {
		if !strings.Contains(doc, want) {
			t.Errorf("관리 화면에 %q 가 없다", want)
		}
	}
	if strings.Contains(doc, `class="err"`) {
		t.Error("Error 가 빈데 오류 자리가 떴다")
	}
	if doc := body(t, screen.Admin{Base: "./", Key: "k", Error: "못 했다"}); !strings.Contains(doc, `<p class="err">못 했다</p>`) {
		t.Error("Error 가 안 보인다")
	}
}

func TestAdminEscapes(t *testing.T) {
	v := screen.Admin{
		Notice: evil, Error: evil, Base: evil, Key: evil, SelfID: "x",
		Accounts: []screen.AdminAccount{{ID: evil, Login: evil, DisplayName: evil, Email: evil, Role: evil}},
		Invites:  []screen.AdminInvite{{ID: evil, Role: evil, Email: evil, CreatedBy: evil, UsedBy: evil, State: "live"}},
		Devices:  []screen.AdminDevice{{ID: evil, Account: evil, Name: evil, TokenPrefix: evil, Live: true}},
		Projects: []screen.AdminProject{{ID: evil, Subprojects: evil}},
		Settings: []screen.AdminSetting{{Name: evil, Value: evil, Note: evil}},
	}
	mustNotLeak(t, body(t, v))
}

// ── 프로젝트 지우기 확인 ────────────────────────────────────────────────────

func TestRemoveProjectConfirm(t *testing.T) {
	doc := body(t, screen.RemoveProject{
		Project: "alpha", Deleted: map[string]int{"session": 12, "claim": 3}, Kept: map[string]int{"event": 40}, Reason: "옮겼다",
		Action: "project-remove", Key: "web:rm:1", Back: "../admin",
	})
	f := formsOf(doc)
	if len(f) != 1 {
		t.Fatalf("확인 폼이 %d개다", len(f))
	}
	if a, _ := actionOf(f[0]); a != "project-remove?key=web%3arm%3a1" && a != "project-remove?key=web:rm:1" {
		t.Errorf("확인 폼 action 이 %q 다", a)
	}
	for _, want := range []string{`type="hidden" name="id" value="alpha"`, `type="hidden" name="reason" value="옮겼다"`,
		`type="hidden" name="confirm" value="1"`, `method="post"`} {
		if !strings.Contains(f[0], want) {
			t.Errorf("확인 폼에 %q 가 없다", want)
		}
	}
	for _, want := range []string{"<td class=\"mono\">session</td><td>12</td>", "<td class=\"mono\">claim</td><td>3</td>",
		"지우지 않고 남기는 기록", "<td class=\"mono\">event</td><td>40</td>", `<a href="../admin">돌아간다</a>`} {
		if !strings.Contains(doc, want) {
			t.Errorf("확인 화면에 %q 가 없다", want)
		}
	}
	// 남기는 event 는 「함께 지워질 행」 표에 없다.
	del := doc[strings.Index(doc, "지우면 함께 지워질 행"):strings.Index(doc, "지우지 않고 남기는 기록")]
	if strings.Contains(del, "event") {
		t.Errorf("남기는 event 가 지울 행 표에 있다:\n%s", del)
	}
	if strings.Contains(doc, "지우기를 막는 것") {
		t.Error("막는 셈이 없는데 그 표가 나왔다")
	}
}

func TestRemoveProjectRefusalHasNoForm(t *testing.T) {
	doc := body(t, screen.RemoveProject{Project: "alpha", Deleted: map[string]int{"session": 1}, Blocking: map[string]int{"item": 2},
		Refusal: "살아 있는 세션이 있다", Action: "project-remove", Key: "k", Back: "../admin"})
	if strings.Contains(doc, "<form") {
		t.Error("거절인데 확인 폼이 나왔다")
	}
	for _, want := range []string{`<p class="err">살아 있는 세션이 있다</p>`, `<a href="../admin">돌아간다</a>`, "session",
		"지우기를 막는 것", "<td class=\"mono\">item</td><td>2</td>"} {
		if !strings.Contains(doc, want) {
			t.Errorf("거절 화면에 %q 가 없다", want)
		}
	}
	// 칸만 비우는 남의 행: 거절 화면은 「관계 보존」, 「이미 고아」는 지울 수 있는 확인 화면에만.
	cleared := map[string]int{"item_parent_foreign": 2}
	refusedDoc := body(t, screen.RemoveProject{Project: "alpha", Blocking: map[string]int{"item": 1}, Cleared: cleared, Refusal: "항목이 있다",
		Back: "../admin"})
	if !strings.Contains(refusedDoc, "보존") || strings.Contains(refusedDoc, "고아") {
		t.Errorf("거절 화면의 칸 비우기 설명:\n%s", refusedDoc)
	}
	confirmDoc := body(t, screen.RemoveProject{Project: "alpha", Cleared: cleared, Action: "project-remove", Key: "k", Back: "../admin"})
	if !strings.Contains(confirmDoc, "이미 고아") || strings.Contains(confirmDoc, "보존") {
		t.Errorf("확인 화면의 칸 비우기 설명:\n%s", confirmDoc)
	}
	mustNotLeak(t, body(t, screen.RemoveProject{Project: evil, Deleted: map[string]int{evil: 1}, Kept: map[string]int{evil: 1},
		Blocking: map[string]int{evil: 1}, Reason: evil,
		Action: evil, Key: evil, Back: evil}))
	mustNotLeak(t, body(t, screen.RemoveProject{Project: evil, Refusal: evil, Back: evil}))
}

// ── 첨부 지우기 확인 ────────────────────────────────────────────────────────

func TestPurgeAttachmentConfirm(t *testing.T) {
	sha := strings.Repeat("ab", 32)
	doc := body(t, screen.PurgeAttachment{SHA: sha, Reason: "실수", Rows: 2, Refs: 3, Items: 2, Judgments: 1, ProjectCount: 2,
		Projects: []string{"", "alpha"}, Size: "5000 바이트", Mime: "image/png", Placed: true, Orphans: 1, Held: true,
		Action: "attachment-purge", Key: "web:purge:1", Back: "../admin"})
	f := formsOf(doc)
	if len(f) != 1 {
		t.Fatalf("확인 폼이 %d개다", len(f))
	}
	if a, _ := actionOf(f[0]); a != "attachment-purge?key=web%3apurge%3a1" && a != "attachment-purge?key=web:purge:1" {
		t.Errorf("확인 폼 action 이 %q 다", a)
	}
	for _, want := range []string{`type="hidden" name="sha256" value="` + sha + `"`, `type="hidden" name="reason" value="실수"`,
		`type="hidden" name="rows" value="2"`, `type="hidden" name="refs" value="3"`, `type="hidden" name="confirm" value="1"`} {
		if !strings.Contains(f[0], want) {
			t.Errorf("확인 폼에 %q 가 없다", want)
		}
	}
	for _, want := range []string{`<td class="mono">attachment</td><td>2</td>`, `<td class="mono">attachment_ref</td><td>3</td>`,
		"(프로젝트 없음)", "alpha", "image/png · 5000 바이트", `<a href="../admin">돌아간다</a>`} {
		if !strings.Contains(doc, want) {
			t.Errorf("확인 화면에 %q 가 없다", want)
		}
	}
	if strings.Contains(doc, `class="err"`) {
		t.Error("첫 확인인데 바뀜 문장이 나왔다")
	}
	changed := body(t, screen.PurgeAttachment{SHA: sha, Reason: "실수", Changed: "셈이 바뀌었다", Action: "attachment-purge", Key: "k"})
	if !strings.Contains(changed, `<p class="err">셈이 바뀌었다</p>`) || len(formsOf(changed)) != 1 {
		t.Errorf("바뀐 셈 화면은 문장과 새 확인 폼을 보여야 한다:\n%s", changed)
	}
	mustNotLeak(t, body(t, screen.PurgeAttachment{SHA: evil, Reason: evil, Projects: []string{evil}, Mime: evil, Size: evil,
		Changed: evil, Action: evil, Key: evil, Back: evil}))
}

// ── 공통 조각 ──────────────────────────────────────────────────────────────

func TestFormatAt(t *testing.T) {
	if got := FormatAt(time.Time{}); got != "-" {
		t.Errorf("영값이 %q 다", got)
	}
	kst := time.FixedZone("KST", 9*3600)
	if got := FormatAt(time.Date(2026, 11, 29, 12, 4, 0, 0, kst)); got != "2026-11-29 03:04 UTC" {
		t.Errorf("UTC 로 안 옮겼다: %q", got)
	}
}

// TestAdminAttachLimitsForm 는 첨부 상한 절이 고칠 수 있을 때만 저장 폼(네 칸 · 지금 값)을 보이고, 화면에서 정한 값이 있을 때만 되돌리기
// 폼을 보이며(키가 서로 다르다), 고칠 수 없으면 폼 없이 까닭만 보이는지 잰다.
func TestAdminAttachLimitsForm(t *testing.T) {
	v := adminFixture()
	v.AttachLimits = screen.AdminAttachLimits{Image: "20MiB", Video: "200MiB", File: "10MiB", Total: "20GiB", Source: "근원 한 줄",
		Saved: true, Editable: true}
	count := map[string][]string{}
	for _, f := range adminFormsOf(t, body(t, v)) {
		if f.path == "../actions/admin/attach-limits" {
			count[f.key] = append(count[f.key], f.body)
		}
	}
	if len(count) != 2 {
		t.Fatalf("상한 폼이 키 %d개다 - 저장 · 되돌리기 둘이어야 한다: %v", len(count), count)
	}
	var save, reset string
	for _, b := range count {
		if strings.Contains(b[0], `name="reset" value="1"`) {
			reset = b[0]
		} else {
			save = b[0]
		}
	}
	for _, want := range []string{`name="image" value="20MiB"`, `name="video" value="200MiB"`, `name="file" value="10MiB"`, `name="total" value="20GiB"`} {
		if !strings.Contains(save, want) {
			t.Errorf("저장 폼에 %s 가 없다:\n%s", want, save)
		}
	}
	if reset == "" {
		t.Error("되돌리기 폼이 없다")
	}

	v.AttachLimits.Saved = false
	n := 0
	for _, f := range adminFormsOf(t, body(t, v)) {
		if f.path == "../actions/admin/attach-limits" {
			n++
		}
	}
	if n != 1 {
		t.Errorf("화면에서 정한 값이 없는데 상한 폼이 %d개다 - 저장 하나여야 한다", n)
	}

	v.AttachLimits.Editable = false
	doc := body(t, v)
	if strings.Contains(doc, "actions/admin/attach-limits") {
		t.Error("고칠 수 없는데 상한 폼이 있다")
	}
	mustContain(t, doc, "첨부 자리가 열려 있지 않아 고칠 수 없다", "고칠 수 없는 까닭이 없다")
}
