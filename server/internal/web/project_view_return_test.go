package web

import (
	"net/http"
	"net/url"
	"testing"

	"github.com/kweiza/flightdeck/internal/screen"
)

// 표시 축 폼(관리 화면의 보관 · 되살리기)이 쓰기 뒤 돌아갈 자리 - back=admin 만 관리 화면, 그 밖은 보드 뿌리다(열린 리다이렉트 없음).

func TestProjectViewReturn(t *testing.T) {
	in := ProjectViewInput{Project: "cur", Target: "alpha", Axis: "archive"}
	if got := ProjectViewReturn("admin", in); got != "/admin?item=alpha&notice=archive" {
		t.Errorf("back=admin: %q", got)
	}
	// 화이트리스트 밖은 전부 보드 뿌리다 - 폼 값이 목적지를 고르지 못한다.
	for _, back := range []string{"", "Admin", "admin ", "/admin", "https://evil.example/", "//evil.example", "../admin"} {
		if got := ProjectViewReturn(back, in); got != "/?project=cur" {
			t.Errorf("back=%q: %q - 보드 뿌리여야 한다", back, got)
		}
	}
}

// TestProjectViewBackToAdmin 은 관리 화면의 보관 폼(back=admin)이 쓰기 뒤 관리 화면으로 돌아오는지 본다(상대 Location).
func TestProjectViewBackToAdmin(t *testing.T) {
	f := newFixture(t)
	f.addProject(testProject)
	rec := f.postAs(f.browserAdmin(), screen.ProjectViewPath, url.Values{
		"project": {testProject}, "axis": {"archive:" + testProject}, "back": {"admin"},
	})
	if rec.Code != http.StatusSeeOther {
		t.Fatalf("응답 %d, 기대 303", rec.Code)
	}
	landed := resolveFrom(t, screen.ProjectViewPath, rec.Header().Get("Location"))
	if landed.Path != "/dcp-dev-board/admin" || landed.Query().Get("notice") != "archive" || landed.Query().Get("item") != testProject {
		t.Fatalf("Location 이 %s 에 착지한다 - 접두 안의 /admin?notice=archive&item=%s 여야 한다", landed, testProject)
	}
	// 화이트리스트 밖이면 보드 뿌리다(접두 안).
	rec = f.postAs(f.browserAdmin(), screen.ProjectViewPath, url.Values{
		"project": {testProject}, "axis": {"unarchive:" + testProject}, "back": {"https://evil.example/"},
	})
	if landed := resolveFrom(t, screen.ProjectViewPath, rec.Header().Get("Location")); landed.Path != "/dcp-dev-board/" ||
		landed.Query().Get("project") != testProject {
		t.Fatalf("back 이 화이트리스트 밖인데 %s 에 착지한다", landed)
	}
}
