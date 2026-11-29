package web

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/kweiza/flightdeck/internal/lang"
)

// renderLogin 은 로그인 화면 한 장을 401 로 그린다(api 가 게이트에서 그리는 모양 그대로).
func renderLogin(v LoginView, opts ...Option) *httptest.ResponseRecorder {
	rec := httptest.NewRecorder()
	Screens(opts...).Render(rec, httptest.NewRequest("GET", "/", nil), http.StatusUnauthorized, v)
	return rec
}

func TestLoginScreenRendersForm(t *testing.T) {
	rec := renderLogin(LoginView{Error: "토큰이 일치하지 않는다", Next: "/?project=Kweiza", Action: "./login"})

	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("상태가 %d 다 — 401 이어야 한다", rec.Code)
	}
	if ct := rec.Header().Get("Content-Type"); !strings.Contains(ct, "text/html") {
		t.Fatalf("Content-Type 이 %q 다", ct)
	}
	if cc := rec.Header().Get("Cache-Control"); cc != "no-store" {
		t.Fatalf("Cache-Control 이 %q 다 — 로그인 화면이 캐시되면 안 된다", cc)
	}
	body := rec.Body.String()
	for _, want := range []string{
		`method="post"`,
		`action="./login"`, // 상대경로다 — 프록시 접두 뒤에서도 맞는 자리를 가리킨다
		`type="password"`,  // 어깨너머로 안 보인다
		`name="token"`,
		`name="next"`,
		"토큰이 일치하지 않는다",
		`value="/?project=Kweiza"`,
	} {
		if !strings.Contains(body, want) {
			t.Errorf("본문에 %q 가 없다", want)
		}
	}
}

// TestLoginScreenEscapes 는 사유와 next 가 HTML 로 새지 않는지 본다.
func TestLoginScreenEscapes(t *testing.T) {
	rec := renderLogin(LoginView{Error: `<script>alert(1)</script>`, Next: `/"><script>x</script>`})

	body := rec.Body.String()
	if strings.Contains(body, "<script>alert(1)</script>") {
		t.Fatal("사유가 이스케이프 없이 나갔다")
	}
	if strings.Contains(body, `"><script>x</script>`) {
		t.Fatal("next 가 속성 밖으로 샜다")
	}
}

// TestLoginScreenFirstVisitHasNoError 는 첫 방문에 빈 오류 자리가 안 뜨는지 본다.
func TestLoginScreenFirstVisitHasNoError(t *testing.T) {
	rec := renderLogin(LoginView{Next: "/", Action: "login"})
	if strings.Contains(rec.Body.String(), `class="err"`) {
		t.Fatal("사유가 없는데 오류 자리가 떴다")
	}
}

// TestLoginScreenUsesGivenAction 은 폼 action 이 **주어진 값**인지 본다.
//
// ★ 이 패키지가 깊이를 세면 안 된다. 값을 박아 두면 뿌리가 아닌 자리에서 뜬 폼이
// /actions/login 처럼 없는 곳을 가리키고, 그 자리도 세션 이전 경로가 아니라 다시 401 이
// 난다 — 사람은 토큰을 정확히 쳐도 같은 폼을 무한히 다시 본다.
// 값을 만드는 자리는 api 의 JudgeLoginAction 이고, 그 값과 로그인 라우트를 잇는 왕복
// 시험은 api/login_test.go 의 TestLoginFormActionReachesLoginRoute 다.
func TestLoginScreenUsesGivenAction(t *testing.T) {
	for _, action := range []string{"./login", "../login", "../../../login"} {
		for _, password := range []bool{false, true} {
			body := renderLogin(LoginView{Next: "/", Action: action, Password: password}).Body.String()
			// ★ 폼마다 센다 - 암호 폼과 접힌 토큰 폼이 둘 다 같은 값이어야 한다. 하나만 맞아도 Contains 는 초록이다.
			forms := formsOf(body)
			if len(forms) == 0 {
				t.Fatalf("Password=%v: 폼이 없다", password)
			}
			for _, f := range forms {
				// 여는 태그의 머리는 cmd/fd 의 프록시 접두 왕복 시험(formAction)이 action 을 꺼내는 표식이다.
				if want := `<form method="post" action="` + action + `"`; !strings.HasPrefix(openTag(f), want) {
					t.Errorf("Password=%v: 폼 %s 에 %q 가 없다 — 템플릿이 준 값을 안 쓴다", password, openTag(f), want)
				}
			}
		}
	}
}

// TestLoginPasswordModeShowsAccountFormFirstAndFoldsToken 은 원장이 있는 서버의 로그인 화면이 로그인 이름 · 암호를 먼저 보이고
// 로그인 코드 · 서버 토큰을 <details> 로 접는지 본다. 두 폼 다 next 를 싣는다 - 한쪽이 빠지면 그 길로 들어온 사람만 뿌리로 떨어진다.
func TestLoginPasswordModeShowsAccountFormFirstAndFoldsToken(t *testing.T) {
	rec := renderLogin(LoginView{Next: "/?project=x", Action: "./login", Password: true})
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("상태가 %d 다 — 받은 401 그대로여야 한다", rec.Code)
	}
	body := rec.Body.String()
	forms := formsOf(body)
	if len(forms) != 2 {
		t.Fatalf("폼이 %d개다 - 암호 폼 + 접힌 토큰 폼 둘이어야 한다", len(forms))
	}
	account, token := forms[0], forms[1]
	for _, want := range []string{`name="login"`, `type="password" name="password"`, `name="next" value="/?project=x"`} {
		if !strings.Contains(account, want) {
			t.Errorf("첫 폼(로그인 이름 · 암호)에 %q 가 없다:\n%s", want, account)
		}
	}
	if strings.Contains(account, `name="token"`) {
		t.Error("암호 폼에 토큰 칸이 섞였다")
	}
	for _, want := range []string{`name="token"`, `name="next" value="/?project=x"`} {
		if !strings.Contains(token, want) {
			t.Errorf("둘째 폼(토큰)에 %q 가 없다:\n%s", want, token)
		}
	}
	// 토큰 폼은 <details> 안에 있다 - 펴진 채로 나란히 있으면 어느 칸을 쳐야 하는지가 흐려진다.
	_, afterDetails, ok := strings.Cut(body, "<details")
	if !ok || !strings.Contains(afterDetails, `name="token"`) || strings.Contains(strings.SplitN(body, "<details", 2)[0], `name="token"`) {
		t.Fatal("토큰 칸이 <details> 안에 접혀 있지 않다")
	}
	if strings.Contains(body, "<details open") {
		t.Error("토큰 칸이 펴진 채로 나간다")
	}
	// 첫 칸에 초점이 간다 - 접힌 칸에 autofocus 가 있으면 브라우저가 그 칸을 못 잡거나 엉뚱한 칸을 연다.
	if strings.Count(body, "autofocus") != 1 || !strings.Contains(account, "autofocus") {
		t.Errorf("autofocus 가 로그인 이름 칸 하나에만 있어야 한다(%d개)", strings.Count(body, "autofocus"))
	}
}

// TestLoginTokenModeIsTheOldScreen 은 Password 가 거짓이면 옛 화면(토큰 폼 하나)인지 본다.
func TestLoginTokenModeIsTheOldScreen(t *testing.T) {
	body := renderLogin(LoginView{Next: "/", Action: "./login"}).Body.String()
	if n := len(formsOf(body)); n != 1 {
		t.Fatalf("폼이 %d개다 - 토큰 폼 하나여야 한다", n)
	}
	for _, bad := range []string{`name="login"`, `name="password"`, "<details"} {
		if strings.Contains(body, bad) {
			t.Errorf("토큰 모드에 %q 가 있다 - 원장이 없는 서버에 암호 칸을 보이면 쳐도 안 되는 칸이다", bad)
		}
	}
	for _, want := range []string{"이 서버는 토큰이 켜져 있다.", "<title>flightdeck — 토큰</title>", `name="token"`} {
		if !strings.Contains(body, want) {
			t.Errorf("옛 화면의 %q 가 없다", want)
		}
	}
}

// TestLoginScreenIsEnglishInBothModes 는 FD_LANG=en 에서 로그인 화면의 보이는 글에 한글이 안 남는지 본다(두 모드 다).
// ★ 사유(Error)는 api 가 싣는 문장이라 그 전수는 cmd/fd 의 영어 표면 시험이 잰다. 여기는 화면 틀의 글이다.
func TestLoginScreenIsEnglishInBothModes(t *testing.T) {
	for _, password := range []bool{false, true} {
		body := renderLogin(LoginView{Next: "/", Action: "./login", Password: password}, WithLang(lang.English)).Body.String()
		if !strings.Contains(body, `<html lang="en">`) {
			t.Fatalf("Password=%v: 영어 문서가 아니다", password)
		}
		for _, line := range visibleLines(body) {
			if lang.HasHangul(line) {
				t.Errorf("Password=%v: 한글이 남았다 - internal/lang/catalog.go 에 넣어라: %q", password, line)
			}
		}
	}
}

// logoutFormOpen 은 헤더 로그아웃 폼의 **여는 태그 통째**다.
//
// ★ 축을 따로따로 세면 아무것도 안 재게 된다. 앞선 판은 `method="post"` 가 본문 어딘가에
// 있는지만 봤는데, 대시보드에는 파생물 쓰기 폼이 이미 셋 있어서 **로그아웃을 GET 으로
// 바꿔도 초록**이었다(실측). 태그를 통째로 보면 세 축(클래스·메서드·목적지)이 한 문자열에
// 묶여 어느 하나가 어긋나도 빨개진다.
//
// ★ render_test.go 의 로그아웃 **제외** 셈도 같은 문자열을 쓴다. 그쪽이 `<form class="logout"`
// 만 보면 로그아웃이 GET 으로 바뀌었을 때 "폼 하나를 뺐는데 POST 수가 안 맞는다"는
// 엉뚱한 자리에서 빨개지고, 원인이 로그아웃이라는 것이 그 메시지에서 안 보인다.
const logoutFormOpen = `<form class="logout" method="post" action="logout"`

// TestDashboardHasLogout 은 대시보드에 쿠키를 지울 길이 있는지 본다.
//
// ★ 로그아웃이 없으면 쿠키를 버릴 수단이 브라우저 설정뿐이다. 수명이 10년이라 그 길이
// 없으면 남의 머신에서 한 번 본 것이 사실상 영구히 남는다.
//
// ★ POST 여야 한다 — GET 이면 링크 프리페치·크롤러가 사람을 대신 로그아웃시킨다.
// action 은 상대경로여야 한다(프록시 경로 접두 뒤에서도 맞는 자리를 가리킨다).
func TestDashboardHasLogout(t *testing.T) {
	src, err := files.ReadFile("dashboard.gohtml")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(src), logoutFormOpen) {
		t.Errorf("로그아웃 폼의 여는 태그가 %s 가 아니다 — "+
			"클래스·POST·상대경로 action 셋이 그대로여야 한다", logoutFormOpen)
	}
}
