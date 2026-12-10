package web

import (
	"context"
	"net/http"
	"net/url"
	"strings"
	"testing"

	"github.com/kweiza/flightdeck/internal/screen"
)

// 남은 화면 폼(표시 축)도 api 의 요청 풀기와 같은 입력 규칙(nulesc.Fields)을 탄다: 이름 칸(프로젝트 · 축 대상)의 NUL 과 어느 칸이든
// 깨진 UTF-8 은 400 이고 그때 아무것도 안 바뀐다. 회수 · 폐기의 사유 규칙은 서버 보드의 화면 쓰기(api /ui/*)가 진다.
func TestFormsTakeTheWritePathInputRule(t *testing.T) {
	f := newFixture(t)
	f.addProject(testProject)
	ctx := context.Background()

	for name, form := range map[string]struct {
		want string
		v    url.Values
	}{
		"표시 축 대상":        {"NUL", url.Values{"project": {testProject}, "axis": {"pin:" + testProject + "\x00"}}},
		"돌아갈 프로젝트":       {"NUL", url.Values{"project": {testProject + "\x00"}, "axis": {"pin:" + testProject}}},
		"축의 깨진 UTF-8":    {"UTF-8", url.Values{"project": {testProject}, "axis": {"pin:" + testProject + "\xc3"}}},
		"프로젝트의 깨진 UTF-8": {"UTF-8", url.Values{"project": {testProject + "\xff"}, "axis": {"pin:" + testProject}}},
	} {
		rec := f.postAs(f.browserAdmin(), screen.ProjectViewPath, form.v)
		if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), form.want) {
			t.Errorf("%s: %d %s, 바라는 것 400 · %q", name, rec.Code, rec.Body.String(), form.want)
		}
	}
	if p, err := f.st.GetProject(ctx, testProject); err != nil || !p.PinnedAt.IsZero() {
		t.Fatalf("거절했는데 표시 축이 바뀌었다: %+v %v", p, err)
	}
}
