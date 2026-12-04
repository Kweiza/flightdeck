package web

import (
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"github.com/kweiza/flightdeck/internal/auth"
	"github.com/kweiza/flightdeck/internal/lang"
	"github.com/kweiza/flightdeck/internal/screen"
)

var (
	webAdmin  = auth.Principal{Kind: auth.KindWeb, AccountID: "a-1", Role: auth.RoleAdmin, Screen: true}
	webMember = auth.Principal{Kind: auth.KindWeb, AccountID: "a-2", Role: auth.RoleMember, Screen: true}
	shared    = auth.Principal{Kind: auth.KindShared, Role: auth.RoleAdmin, Screen: true}
)

func TestAccountLinksFor(t *testing.T) {
	cases := []struct {
		name string
		p    auth.Principal
		ok   bool
		want AccountLinks
	}{
		{"관리자 계정의 화면 세션", webAdmin, true, AccountLinks{Device: true, Admin: true}},
		{"회원 계정의 화면 세션", webMember, true, AccountLinks{Device: true}},
		// 공유 토큰 · 무인증은 Role 이 admin(전권)이어도 계정 화면을 못 연다 - 링크를 걸면 누르는 순간 거절이다.
		{"공유 토큰", shared, true, AccountLinks{}},
		{"무인증", auth.Principal{Kind: auth.KindAnonymous, Role: auth.RoleAdmin}, true, AccountLinks{}},
		{"기기 토큰", auth.Principal{Kind: auth.KindDevice, AccountID: "a-1", Role: auth.RoleAdmin, MachineID: "m"}, true, AccountLinks{}},
		{"계정 없는 화면 세션", auth.Principal{Kind: auth.KindWeb, Role: auth.RoleAdmin}, true, AccountLinks{}},
		{"게이트를 안 지난 요청", auth.Principal{}, false, AccountLinks{}},
	}
	for _, c := range cases {
		if got := AccountLinksFor(c.p, c.ok); got != c.want {
			t.Errorf("%s: %+v, 기대 %+v", c.name, got, c.want)
		}
	}
}

// getAs 는 그 주체로 대시보드 한 장을 받는다. 영값 주체는 게이트를 안 지난 요청이다.
func (f *fixture) getAs(p auth.Principal, query string) string {
	f.t.Helper()
	req := httptest.NewRequest(http.MethodGet, screen.DashboardPath+query, nil)
	if p != (auth.Principal{}) {
		req = req.WithContext(auth.WithPrincipal(req.Context(), p))
	}
	rec := httptest.NewRecorder()
	f.h.ServeHTTP(rec, req)
	return rec.Body.String()
}

// TestDashboardHeaderAccountLinks 는 대시보드 머리의 계정 화면 링크가 요청 주체대로 나오는지 본다(상대경로 - 대시보드는 뿌리 한 장이다).
func TestDashboardHeaderAccountLinks(t *testing.T) {
	f := newFixture(t)
	f.addProject(testProject)
	const device, admin = `<a href="./device">기기 승인</a>`, `<a href="./admin">관리</a>`
	for _, c := range []struct {
		name          string
		p             auth.Principal
		device, admin bool
	}{
		{"관리자 화면 세션", webAdmin, true, true},
		{"회원 화면 세션", webMember, true, false},
		{"공유 토큰", shared, false, false},
		{"주체 없음", auth.Principal{}, false, false},
	} {
		html := f.getAs(c.p, "")
		header, _, ok := strings.Cut(html, "</header>")
		if !ok {
			t.Fatalf("%s: </header> 가 없다", c.name)
		}
		if got := strings.Contains(header, device); got != c.device {
			t.Errorf("%s: 기기 승인 링크 %v, 기대 %v", c.name, got, c.device)
		}
		if got := strings.Contains(header, admin); got != c.admin {
			t.Errorf("%s: 관리 링크 %v, 기대 %v", c.name, got, c.admin)
		}
		// 로그아웃은 누구에게나 그대로다(TestDashboardHasLogout 의 여는 태그).
		mustContain(t, header, logoutFormOpen, c.name+": 로그아웃 폼이 사라졌다")
	}
}

// TestDashboardHeaderLinksAreEnglish 는 FD_LANG=en 에서 머리 링크가 영어인지 본다 - 대시보드는 영어 표면이다.
func TestDashboardHeaderLinksAreEnglish(t *testing.T) {
	f := newFixture(t)
	f.addProject(testProject)
	f.h = New(f.svc, WithLang(lang.English))
	header, _, _ := strings.Cut(f.getAs(webAdmin, ""), "</header>")
	for _, want := range []string{`<a href="./device">Approve a device</a>`, `<a href="./admin">Admin</a>`} {
		mustContain(t, header, want, "머리 링크가 영어로 안 옮겨졌다")
	}
}

func TestProjectViewReturn(t *testing.T) {
	in := ProjectViewInput{Project: "cur", Target: "alpha", Axis: "archive"}
	if got := ProjectViewReturn("admin", in); got != "/admin?item=alpha&notice=archive" {
		t.Errorf("back=admin: %q", got)
	}
	// 화이트리스트 밖은 전부 대시보드다 - 폼 값이 목적지를 고르지 못한다.
	for _, back := range []string{"", "Admin", "admin ", "/admin", "https://evil.example/", "//evil.example", "../admin"} {
		if got := ProjectViewReturn(back, in); got != screen.DashboardPath+"?item=alpha&notice=archive&project=cur" {
			t.Errorf("back=%q: %q - 대시보드여야 한다", back, got)
		}
	}
}

// TestProjectViewBackToAdmin 은 관리 화면의 보관 폼(back=admin)이 쓰기 뒤 관리 화면으로 돌아오는지 본다(상대 Location).
func TestProjectViewBackToAdmin(t *testing.T) {
	f := newFixture(t)
	f.addProject(testProject)
	rec := f.post(screen.ProjectViewPath, url.Values{
		"project": {testProject}, "axis": {"archive:" + testProject}, "back": {"admin"},
	})
	if rec.Code != http.StatusSeeOther {
		t.Fatalf("응답 %d, 기대 303", rec.Code)
	}
	landed := resolveFrom(t, screen.ProjectViewPath, rec.Header().Get("Location"))
	if landed.Path != "/dcp-dev-board/admin" || landed.Query().Get("notice") != "archive" || landed.Query().Get("item") != testProject {
		t.Fatalf("Location 이 %s 에 착지한다 - 접두 안의 /admin?notice=archive&item=%s 여야 한다", landed, testProject)
	}
	// 화이트리스트 밖이면 지금처럼 대시보드다.
	rec = f.post(screen.ProjectViewPath, url.Values{
		"project": {testProject}, "axis": {"unarchive:" + testProject}, "back": {"https://evil.example/"},
	})
	if landed := resolveFrom(t, screen.ProjectViewPath, rec.Header().Get("Location")); landed.Path != "/dcp-dev-board"+screen.DashboardPath {
		t.Fatalf("back 이 화이트리스트 밖인데 %s 에 착지한다", landed)
	}
}
