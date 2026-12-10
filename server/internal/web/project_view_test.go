package web

import (
	"context"
	"net/http"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/kweiza/flightdeck/internal/auth"
	"github.com/kweiza/flightdeck/internal/screen"
	"github.com/kweiza/flightdeck/internal/store"
)

// TestParseProjectAxis 는 버튼 값의 해석이다. 순수 함수라 표로 본다.
func TestParseProjectAxis(t *testing.T) {
	for _, c := range []struct {
		raw, axis, target string
	}{
		{"pin:kweiza-cc-plugins", "pin", "kweiza-cc-plugins"},
		{"unpin:a", "unpin", "a"},
		{"archive:proj-r", "archive", "proj-r"},
		{"unarchive:x", "unarchive", "x"},
		// 프로젝트 id 에 콜론이 들어와도 축은 첫 콜론에서만 갈린다.
		{"pin:a:b", "pin", "a:b"},
		{"", "", ""},
		{"pin", "", ""},
		{":x", "", ""},
		{"pin:", "", ""},
	} {
		axis, target := ParseProjectAxis(c.raw)
		if axis != c.axis || target != c.target {
			t.Fatalf("ParseProjectAxis(%q) = (%q,%q), 기대 (%q,%q)", c.raw, axis, target, c.axis, c.target)
		}
	}
}

// TestJudgeProjectViewFillsReason 은 **거절 사유가 항상 다르다**는 단정이다.
//
// ★ 불리언으로 접으면 "그런 프로젝트가 없다"와 "축이 이상하다"와 "빈 값이다"가 같은 실패가
// 되고, 화면은 세 경우에 똑같은 말을 한다. ActionVerdict 가 사유를 담는 이유와 같다.
func TestJudgeProjectViewFillsReason(t *testing.T) {
	known := []string{"a", "b"}
	seen := map[string]string{}
	for name, in := range map[string]ProjectViewInput{
		"빈 축":       {Project: "a", Target: "a", Axis: ""},
		"모르는 축":     {Project: "a", Target: "a", Axis: "delete"},
		"빈 대상":      {Project: "a", Target: "", Axis: "pin"},
		"없는 대상":     {Project: "a", Target: "없다", Axis: "pin"},
		"빈 현재 프로젝트": {Project: "", Target: "a", Axis: "pin"},
	} {
		v := JudgeProjectView(in, known)
		if v.OK {
			t.Fatalf("%s: 통과했다 — 거절해야 한다", name)
		}
		if strings.TrimSpace(v.Reason) == "" {
			t.Fatalf("%s: 사유가 비었다 — 사유 없는 거절은 화면에서 원인이 안 보인다", name)
		}
		if prev, dup := seen[v.Reason]; dup {
			t.Fatalf("%s 와 %s 가 같은 사유를 낸다(%q) — 세 경우가 한 실패로 접혔다", name, prev, v.Reason)
		}
		seen[v.Reason] = name
	}

	for _, in := range []ProjectViewInput{
		{Project: "a", Target: "a", Axis: "pin"},
		{Project: "a", Target: "b", Axis: "unpin"},
		{Project: "a", Target: "b", Axis: "archive"},
		{Project: "a", Target: "b", Axis: "unarchive"},
	} {
		if v := JudgeProjectView(in, known); !v.OK {
			t.Fatalf("%+v 가 거절됐다: %s", in, v.Reason)
		}
	}
}

// TestProjectViewWritePinsAndRedirects 는 실제 쓰기 한 바퀴다.
func TestProjectViewWritePinsAndRedirects(t *testing.T) {
	f := newFixture(t).withRepo("feat")
	// ★ 브리프 원문은 이 줄이 없었다 — testProject 를 원장에 등록하지 않은 채 그것을
	// pin 대상으로 썼다. withRepo 는 git 저장소만 만들 뿐 프로젝트 행을 안 넣으므로
	// (project_nav_test.go 의 addProject 주석과 같은 사실) 그 상태로 돌리면 JudgeProjectView 가
	// "등록돼 있지 않다"로 400 을 냈다(실측). 판정·핸들러가 아니라 시험 픽스처의 누락이라
	// 여기서 등록을 보탠다.
	f.addProject(testProject)
	f.addProject("dead")

	rec := f.postAs(f.browserAdmin(), screen.ProjectViewPath, url.Values{
		"project": {testProject},
		"axis":    {"pin:" + testProject},
	})
	if rec.Code != 303 {
		t.Fatalf("응답 %d, 기대 303 — 쓰기는 리다이렉트로 돌아온다(더블 제출 방지)", rec.Code)
	}
	// ★ 이 단정이 없으면 이 자리의 되돌림 수정에 회귀 방어가 하나도 없다. 실측:
	// h.seeOther 를 옛 http.Redirect 로 되돌려도 전 스위트가 초록이었다 —
	// back() 이 낳는 시험 둘만 Location 을 보고 있었고 이 갈래는 아무도 안 봤다.
	if landed := resolveFrom(t, screen.ProjectViewPath, rec.Header().Get("Location")); landed.Path != "/dcp-dev-board/" {
		t.Fatalf("Location 이 %q 에 착지한다 — 접두 안의 보드 뿌리여야 한다", landed.Path)
	}
	for id, pinned := range map[string]bool{testProject: true, "dead": false} {
		p, err := f.st.GetProject(context.Background(), id)
		if err != nil || p.PinnedAt.IsZero() == pinned {
			t.Fatalf("%s 의 핀 = %v %v, 바라는 것 %v", id, p.PinnedAt, err, pinned)
		}
	}
}

// TestProjectViewIsAdminOnly 는 핀 · 보관이 관리자의 브라우저 로그인만의 일인가다(인증 단계와 상관없이 - 기기 토큰 · 공용 토큰 · 무인증도
// 거절이고 거절 문구가 그 사유를 말한다). 프로젝트 행은 모든 계정의 프로젝트 줄이 함께 읽으므로 회원의 클릭이
// 남의 화면에서 프로젝트를 빼거나 되살리면 안 된다. 핀이 보관을 풀므로 네 축 모두 막혀야 한다(보관만 막으면 핀이 뒷문이다).
func TestProjectViewIsAdminOnly(t *testing.T) {
	f := newFixture(t).withRepo("feat")
	f.addProject(testProject)
	if rec := f.postAs(f.browserAdmin(), screen.ProjectViewPath, url.Values{"project": {testProject}, "axis": {"archive:" + testProject}}); rec.Code != 303 {
		t.Fatalf("관리자의 보관이 %d 다", rec.Code)
	}
	ctx := context.Background()
	before, err := f.st.GetProject(ctx, testProject)
	if err != nil {
		t.Fatal(err)
	}
	// 거절 문구는 그 판정의 사유다(auth.JudgeProjectAdmin) - 관리자가 아님 · 기기 토큰 · 계정 없는 전권 주체는 처방이 다르다.
	for _, c := range []struct {
		who  auth.Principal
		says string
	}{
		{auth.Principal{Kind: auth.KindDevice, AccountID: "a-member", Role: auth.RoleMember, MachineID: "m1"}, "관리자만"},
		{auth.Principal{Kind: auth.KindDevice, AccountID: "a-admin", Role: auth.RoleAdmin, MachineID: "m2"}, "기기 토큰"},
		{auth.Principal{Kind: auth.KindShared, Role: auth.RoleAdmin, Screen: true}, "fd admin bootstrap"},
		{auth.Principal{Kind: auth.KindAnonymous, Role: auth.RoleAdmin, Screen: true}, "fd admin bootstrap"},
		{auth.Principal{}, "관리자만"},
	} {
		for _, axis := range []string{"pin", "unpin", "archive", "unarchive"} {
			rec := f.postAs(c.who, screen.ProjectViewPath, url.Values{"project": {testProject}, "axis": {axis + ":" + testProject}})
			if rec.Code != http.StatusForbidden || !strings.Contains(rec.Body.String(), c.says) {
				t.Errorf("%+v 의 %s 가 %d %q 다 - 403 과 사유(%s)여야 한다", c.who, axis, rec.Code, rec.Body.String(), c.says)
			}
		}
	}
	after, err := f.st.GetProject(ctx, testProject)
	if err != nil {
		t.Fatal(err)
	}
	if !after.ArchivedAt.Equal(before.ArchivedAt) || !after.PinnedAt.Equal(before.PinnedAt) {
		t.Fatalf("거절했는데 표시 축이 바뀌었다: %+v → %+v", before, after)
	}
}

// TestProjectViewWriteRefusesUnknownTarget 은 없는 프로젝트를 400 으로 거절한다는 단정이다.
func TestProjectViewWriteRefusesUnknownTarget(t *testing.T) {
	f := newFixture(t).withRepo("feat")
	rec := f.postAs(f.browserAdmin(), screen.ProjectViewPath, url.Values{
		"project": {testProject},
		"axis":    {"pin:없는프로젝트"},
	})
	if rec.Code != 400 {
		t.Fatalf("응답 %d, 기대 400", rec.Code)
	}
}

// TestProjectViewArchiveThenUnarchive 는 되돌리는 길이 실제로 도는지 본다.
// 보관에 사유를 안 받는 근거가 "클릭 하나로 돌아온다"이므로 그 문장을 시험이 든다.
func TestProjectViewArchiveThenUnarchive(t *testing.T) {
	f := newFixture(t).withRepo("feat")
	// ★ 같은 누락(위 TestProjectViewWritePinsAndRedirects 주석 참고) — f.pin 이
	// SetProjectView 를 직접 부르는데 testProject 가 원장에 없으면 그 자리에서 바로
	// t.Fatalf 로 죽는다(실측: "핀 실패(cp): 프로젝트 cp 가 없다").
	f.addProject(testProject)
	f.addProject("junk")
	f.pin(testProject)

	if rec := f.postAs(f.browserAdmin(), screen.ProjectViewPath, url.Values{
		"project": {testProject}, "axis": {"archive:junk"},
	}); rec.Code != 303 {
		t.Fatalf("보관 응답 %d, 기대 303", rec.Code)
	}
	if p, err := f.st.GetProject(context.Background(), "junk"); err != nil || p.ArchivedAt.IsZero() {
		t.Fatalf("보관 뒤 junk = %+v %v, 바라는 것 보관", p, err)
	}

	if rec := f.postAs(f.browserAdmin(), screen.ProjectViewPath, url.Values{
		"project": {testProject}, "axis": {"unarchive:junk"},
	}); rec.Code != 303 {
		t.Fatalf("되돌리기 응답 %d, 기대 303", rec.Code)
	}
	if p, err := f.st.GetProject(context.Background(), "junk"); err != nil || !p.ArchivedAt.IsZero() || !p.PinnedAt.IsZero() {
		t.Fatalf("되돌린 뒤 junk = %+v %v, 바라는 것 보통(핀 · 보관 없음)", p, err)
	}
}

// TestProjectViewOnlyTouchesTheAxisItChanges 는 한 축을 바꿀 때 다른 축을 지우지 않는다는
// 단정이다(리뷰 Important-3).
//
// ★ 왜 필요한가: projectView 핸들러는 GetProject 로 현재 값을 먼저 읽어 바꿀 축 하나만
// 갈아 끼운다(actions.go). 누가 그 GetProject 호출을 지우고
// SetProjectView(ctx, target, time.Time{}, time.Time{}) 로 줄여도, 이 시험이 없으면
// **현재 시험 전건이 그대로 통과한다** — unpin 을 부르는 시험이 없고, 기존
// TestProjectViewArchiveThenUnarchive 의 unarchive 대상("junk")은 애초에 핀이 아니라
// 지울 값이 없다. store/project.go 의 SetProjectView 주석("핀 토글 처리기가
// SetProjectView(ctx, id, time.Now(), time.Time{}) 라고만 쓰면 보관이 날아간다")이 이
// 회귀를 이름까지 붙여 예고해 둔 자리다.
//
// 핸들러는 pin/archive 를 상호배타로 만들지만 원장(SetProjectView) 자체는 그 조합을
// 막지 않는다(옛 값·수동 UPDATE·경합으로 생길 수 있다) — 그 조합을 store 를 직접 불러
// 만든 뒤 한 축만 바꿔서, 다른 축이 살아남는지를 원장에서 직접 잰다.
func TestProjectViewOnlyTouchesTheAxisItChanges(t *testing.T) {
	f := newFixture(t).withRepo("feat")
	f.addProject(testProject)
	f.addProject("both")
	if _, err := f.st.SetProjectView(context.Background(), "both", store.Actor{}, time.Now, store.ProjectViewTo(time.Now().UTC(), time.Now().UTC())); err != nil {
		t.Fatalf("표시 축 직접 설정 실패: %v", err)
	}

	if rec := f.postAs(f.browserAdmin(), screen.ProjectViewPath, url.Values{
		"project": {testProject}, "axis": {"unarchive:both"},
	}); rec.Code != 303 {
		t.Fatalf("되돌리기 응답 %d, 기대 303", rec.Code)
	}

	p, err := f.st.GetProject(context.Background(), "both")
	if err != nil {
		t.Fatalf("프로젝트 조회 실패: %v", err)
	}
	if p.PinnedAt.IsZero() {
		t.Fatal("unarchive 가 핀도 함께 지웠다 — 바뀐 축(archived) 하나만 갈아 끼워야 한다")
	}
	if !p.ArchivedAt.IsZero() {
		t.Fatal("unarchive 인데 보관이 안 풀렸다")
	}
}

// projectViewFormOpen 은 표시 축 폼의 여는 태그 통째다.
// ★ 클래스만 세면 이 폼이 GET 으로 바뀌어도 하나로 세어져, render_test.go 의 POST 뺄셈이
// 하나 어긋나 **이 폼과 무관한 자리에서** 빨개진다(로그아웃이 같은 함정을 겪었다).
const projectViewFormOpen = `<form class="pview" method="post" action="actions/project-view`

// TestProjectViewRechecksTheAdminInsideTheWrite 는 요청 때 관리자였던 주체가 쓰기 Tx 에 들어설 때는 관리자가 아니면(그사이 강등이
// 커밋됐다) 표시 축이 안 바뀌는지 본다 - 요청 앞의 판정만으로는 그 강등을 못 본다.
func TestProjectViewRechecksTheAdminInsideTheWrite(t *testing.T) {
	f := newFixture(t).withRepo("feat")
	f.addProject(testProject)
	if _, err := f.st.DB().Exec(`INSERT INTO account(id, login, display_name, role, created_at) VALUES ('a-demoted', 'demoted', 'd', 'member', '2026-11-01T00:00:00.000000Z')`); err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	before, err := f.st.GetProject(ctx, testProject)
	if err != nil {
		t.Fatal(err)
	}
	stale := auth.Principal{Kind: auth.KindWeb, AccountID: "a-demoted", Role: auth.RoleAdmin, Screen: true}
	rec := f.postAs(stale, screen.ProjectViewPath, url.Values{"project": {testProject}, "axis": {"archive:" + testProject}})
	if rec.Code != http.StatusForbidden {
		t.Fatalf("강등된 관리자의 보관이 %d 다 - 403 이어야 한다", rec.Code)
	}
	after, err := f.st.GetProject(ctx, testProject)
	if err != nil {
		t.Fatal(err)
	}
	if !after.ArchivedAt.Equal(before.ArchivedAt) {
		t.Fatalf("강등된 관리자의 보관이 원장을 바꿨다: %v → %v", before.ArchivedAt, after.ArchivedAt)
	}
}
