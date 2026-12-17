package web

import (
	"fmt"
	"html/template"
	"net/http"
	"strings"
	"time"

	"github.com/kweiza/flightdeck/internal/judge"
	"github.com/kweiza/flightdeck/internal/screen"
)

// 계정 화면(로그인 · 가입 · 암호 정하기 · 기기 승인 · 결과 · 관리 · 프로젝트 지우기 확인)의 렌더러다.
//
// ★ **이 패키지는 자격증명을 모른다.** 대조 · 쿠키 · 시도 제한 · 상태 코드 · 보안 머리(Cache-Control 말고는 Referrer-Policy · CSP)는
// api 의 일이고, 여기 있는 것은 값(screen.View)을 문서로 옮기는 일뿐이다. 토큰이 두 자리에 살면 상수시간 비교와 대소문자 규칙이 두
// 벌이 되고, 그 둘은 반드시 표류한다.
//
// ★ **api 를 import 하지 않는다.** 두 꾸러미가 함께 아는 값 꼴은 internal/screen 에 있다 - 화면 패키지가 REST 표면을 알기 시작하면
// 그 방향은 되돌리기 어렵다.

// LoginView 는 로그인 폼을 그리는 데 필요한 것 전부다(screen.Login 과 같은 꼴 하나다 - 두 벌로 두면 필드가 표류한다).
type LoginView = screen.Login

// Screens 는 계정 화면 렌더러를 만든다. 옵션은 보드(New)의 것과 같다 - 배선(cmd/fd/serve.go)이 **같은 한 벌**을 둘에 넘겨
// 언어(WithLang) · 로거가 화면마다 안 갈린다.
//
// ★ 상태 코드는 받은 값 그대로다. 401 · 404 · 429 를 고르는 축은 api 에 있다 - 여기서 화면 꼴로 상태를 정하면 로그인 실패가
// /metrics 의 unauthorized 축에서 사라지는 것 같은 어긋남이 렌더러 쪽에서 생긴다.
//
// ★ 버퍼 · 캐시 금지 · 언어 경계는 화면마다 같은 길(writePage)이다. 화면마다 번역 길을 따로 두지 않는다 - 사유(Error)도 렌더된
// 문서의 텍스트 노드라 같은 표로 옮겨진다(표에 없는 문장은 한국어로 남는다).
func Screens(opts ...Option) screen.Renderer {
	h := newHandler(nil, opts)
	return screen.RendererFunc(h.renderScreen)
}

func (h *handler) renderScreen(w http.ResponseWriter, r *http.Request, status int, v screen.View) {
	route := RouteLabel(r.Method, r.Pattern)
	page, ok := screenPages[h.plaintext].of(v)
	if !ok {
		// ★ 값을 로그에 싣지 않는다(%T 는 꼴 이름뿐이다) - Result.Link 처럼 비밀을 든 값이 있다.
		h.log.ErrorContext(r.Context(), "모르는 계정 화면 꼴", "route", route, "view", fmt.Sprintf("%T", v))
		http.Error(w, "이 화면을 그리지 못했다. 서버 로그의 원인 전문을 보라.", http.StatusInternalServerError)
		return
	}
	// ★ 계정 화면의 스크립트는 결과 화면과 탑재 밖 안내 화면의 인라인 한 줄씩뿐이다 - 그 해시만 허용해 주입된 스크립트가 돌지 못하게 한다. api 가 단
	//   정책(frame-ancestors)에 덧붙인다. 해시는 이 패키지의 템플릿이 정하므로 여기서 싣는다(api 가 템플릿을 모른다).
	//   글꼴은 이 서버의 화면 글꼴(screen.FontPath)뿐이다 - 보드와 같은 font-src 'self'.
	csp := "script-src " + resultScriptCSP + " " + landingScriptCSP + "; object-src 'none'; base-uri 'none'; form-action 'self'; font-src 'self'"
	if prev := w.Header().Get("Content-Security-Policy"); prev != "" {
		csp = prev + "; " + csp
	}
	w.Header().Set("Content-Security-Policy", csp)
	h.writePage(r, w, page.tpl, screenDoc{View: v, Font: judge.RelativeFrom(r.URL, screen.FontPath)}, status, route, page.what)
}

// screenDoc 은 계정 화면 틀(screen_base.gohtml)이 받는 값이다: 화면 값(View - 화면마다의 title · body 가 받는다)과 이 문서에서 화면 글꼴로 가는
// 상대경로(Font). 글꼴 자리는 문서 깊이(/login · /invite/<토큰> · 뿌리 아닌 자리의 401 폼)마다 달라 요청에서 센다 - 화면 값 꼴(internal/screen)에
// 칸을 더하면 api 가 화면마다 같은 셈을 다시 진다.
type screenDoc struct {
	View screen.View
	Font string
}

// RouteLabel 은 계정 화면 로그의 route 값이다. 순수 함수다.
//
// ★ 요청 경로를 싣지 않는다 - /invite/<토큰> · /reset/<토큰> 은 경로 자체가 자격증명이다. 묶인 패턴(http.Request.Pattern)은
// `GET /invite/{token}` 꼴이라 비밀이 없다. 패턴이 비면(인증 게이트가 mux 앞에서 그린 화면) 메서드만 남긴다.
func RouteLabel(method, pattern string) string {
	if pattern != "" {
		return pattern
	}
	return method + " (gate)"
}

// screenPage 는 화면 꼴 하나의 템플릿과 로그 이름이다.
type screenPage struct {
	tpl  *template.Template
	what surface
}

// of 는 값 꼴로 화면을 고른다. 모르는 꼴(포인터 · nil 포함)은 거짓이다 - 엉뚱한 화면으로 떨어지지 않는다.
func (s *screenPageSet) of(v screen.View) (screenPage, bool) {
	switch v.(type) {
	case screen.Login:
		return s.login, true
	case screen.Signup:
		return s.signup, true
	case screen.Reset:
		return s.reset, true
	case screen.Device:
		return s.device, true
	case screen.Result:
		return s.result, true
	case screen.Admin:
		return s.admin, true
	case screen.RemoveProject:
		return s.removeProject, true
	case screen.PurgeAttachment:
		return s.purgeAttachment, true
	case screen.Landing:
		return s.landing, true
	}
	return screenPage{}, false
}

// screenFuncs 는 계정 화면 템플릿의 함수다(전송 정책의 plaintext 는 transportFuncs 가 더한다).
//
// ★ **이스케이프를 끄는 함수(template.HTML · template.URL 반환)를 들이지 않는다.**
var screenFuncs = template.FuncMap{"at": FormatAt}

// transportFuncs 는 화면 템플릿(계정 화면 · 보드)이 「평문 전송 중인가」를 묻는 함수 plaintext 다. 값이 둘뿐이라 템플릿을 두 벌(켜짐 ·
// 꺼짐) 기동 때 미리 짓는다(screenPages · boardTpls) - 원본은 한 벌이고 함수 값만 다르다. 처리기는 WithPlaintextNotice 가 정한 쪽을 고른다.
//
// ★ 처리기마다 복제해 함수를 덮지 않는다 - 파싱 실패가 요청 때가 아니라 기동 한 자리에서 나야 하고, 덮기를 빠뜨린 복제본이 조용히 띠
// 없이 나가는 길도 없어야 한다. html/template 의 이스케이프(문맥 판정)는 파싱이 아니라 첫 Execute 때 돈다 - 보드는 기동 때(New) 렌더하니
// 기동 때 나지만, 계정 화면은 그 꼴의 첫 요청에서 난다. 그래서 두 벌 · 모든 꼴을 렌더하는 시험(transport_test.go)이 그 자리를 잡는다.
func transportFuncs(plaintext bool) template.FuncMap {
	return template.FuncMap{"plaintext": func() bool { return plaintext }}
}

// FormatAt 은 화면에 찍는 시각이다(UTC, 분까지). 영값은 「-」다 - 「0001-01-01」은 사실처럼 읽힌다. 순수 함수다.
func FormatAt(t time.Time) string {
	if t.IsZero() {
		return "-"
	}
	return t.UTC().Format("2006-01-02 15:04 UTC")
}

// screenPageSet 은 계정 화면 꼴마다의 템플릿 한 벌이다(전송 정책 함수 값 하나에 묶인 것).
type screenPageSet struct {
	login, signup, reset, device, result, admin, removeProject, purgeAttachment, landing screenPage
}

// newScreenPageSet 은 계정 화면의 틀(screen_base.gohtml - 머리 · 스타일 · 공통 조각, 색 토큰, 평문 알림 조각)을 짓고 화면마다 그것을
// 복제해 그 화면의 title · body 를 얹는다 - 머리와 스타일을 화면마다 복사하지 않는다.
//
// ★ 기동 시 한 번 파싱한다(screenPages). 파싱 실패는 요청 시각이 아니라 **여기서** 죽어야 한다.
// ★ 화면마다 따로 파싱한다 - 한 벌로 묶으면 한 화면이 다른 화면의 필드를 실수로 참조해도 파싱이 통과한다.
func newScreenPageSet(plaintext bool) *screenPageSet {
	base := template.Must(template.New("screen_base.gohtml").Funcs(screenFuncs).Funcs(transportFuncs(plaintext)).
		ParseFS(files, "screen_base.gohtml", "palette.gohtml", "transport.gohtml"))
	page := func(file, name, object string) screenPage {
		return screenPage{template.Must(template.Must(base.Clone()).ParseFS(files, file)), surface{name, object}}
	}
	return &screenPageSet{
		login:           page("login.gohtml", "로그인 화면", "로그인 화면을"),
		signup:          page("signup.gohtml", "가입 화면", "가입 화면을"),
		reset:           page("reset.gohtml", "암호 정하기 화면", "암호 정하기 화면을"),
		device:          page("device.gohtml", "기기 승인 화면", "기기 승인 화면을"),
		result:          page("result.gohtml", "결과 화면", "결과 화면을"),
		admin:           page("admin.gohtml", "관리 화면", "관리 화면을"),
		removeProject:   page("remove_project.gohtml", "프로젝트 지우기 확인 화면", "프로젝트 지우기 확인 화면을"),
		landing:         page("landing.gohtml", "보드 주소 안내 화면", "보드 주소 안내 화면을"),
		purgeAttachment: page("purge_attachment.gohtml", "첨부 지우기 확인 화면", "첨부 지우기 확인 화면을"),
	}
}

// screenPages 는 평문 알림이 꺼진 벌(false)과 켜진 벌(true)이다(transportFuncs).
var screenPages = map[bool]*screenPageSet{false: newScreenPageSet(false), true: newScreenPageSet(true)}

// ResultScriptCSP 는 결과 화면의 인라인 스크립트(한 번 보이는 링크를 브라우저 주소로 절대화한다)의 CSP 원천값(`'sha256-…'`)이다.
// 계정 화면 렌더러(renderScreen)가 Content-Security-Policy 의 `script-src` 로 싣는다. 스크립트가 막혀도 화면은 성립한다(상대경로가
// 그대로 보인다).
//
// ★ 템플릿 원문에서 센다 - 값을 손으로 적어 두면 스크립트를 고친 날 CSP 가 조용히 그것을 막는다. 스크립트 안에 템플릿 동작이 없어야
// 원문과 렌더 결과가 같다(screens_test.go 가 렌더 결과로 다시 잰다).
func ResultScriptCSP() string { return resultScriptCSP }

var resultScriptCSP = inlineScriptCSP("result.gohtml")

// LandingScriptCSP 는 탑재 밖 안내 화면(landing.gohtml)의 인라인 스크립트의 CSP 원천값이다(ResultScriptCSP 와 같은 규칙).
func LandingScriptCSP() string { return landingScriptCSP }

var landingScriptCSP = inlineScriptCSP("landing.gohtml")

func inlineScriptCSP(file string) string {
	src, err := files.ReadFile(file)
	if err != nil {
		panic(err)
	}
	body, ok := inlineBlock(string(src), "script")
	if !ok || strings.Contains(body, "{{") {
		panic(file + " 의 인라인 스크립트를 못 찾았거나 그 안에 템플릿 동작이 있다 - CSP 해시가 렌더 결과와 갈린다")
	}
	return cspSource(body)
}
