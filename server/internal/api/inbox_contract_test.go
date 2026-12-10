package api

import (
	"net/http"
	"reflect"
	"strings"
	"testing"

	"github.com/kweiza/flightdeck/internal/auth"
	"github.com/kweiza/flightdeck/internal/screen"
)

// 수신함(GET /api/v1/inbox)의 질의 계약(handlers_inbox.go 머리말)을 실제 라우터로 잰다: 인가가 먼저, 그다음 깨진 질의 400 · 옛 받는 곳
// 인자 410 · 보기 400 · 프로젝트 400 · 200. 표지 없는 project=P 는 view=notifications 와 같은 응답이다. 옛 받는 곳 적기 · 지우기
// (PUT · DELETE /api/v1/sessions/{id}/inbox)는 라우트가 없다(404 no_route).
func TestInboxContract(t *testing.T) {
	e := newEnv(t, func(o *Options) { o.Token = sharedToken })
	admin := e.bootstrapOn("admin").AccountID
	adm := bearer(e.device("m-a", admin))
	sess := e.openSessionWith("cc-a", nil, adm) // 프로젝트를 등록한다
	e.okBody(t, e.write(http.MethodPost, "/api/v1/items", map[string]any{"project": testProject, "id": "card", "title": "t", "body": "b"}, adm), "항목")

	// 표지 없는 읽기와 표지 있는 읽기는 같은 응답이다(읽은 시각 at 만 다르다).
	read := func(q string) map[string]any {
		t.Helper()
		body := e.okBody(t, e.do(http.MethodGet, "/api/v1/inbox?"+q, nil, adm), "수신함 "+q)
		delete(body, "at")
		return body
	}
	plain, viewed := read("project="+testProject), read("project="+testProject+"&view=notifications")
	if !reflect.DeepEqual(plain, viewed) || plain["version"] != float64(2) || plain["account"] != "admin" {
		t.Fatalf("표지 없는 수신함 = %v - 표지 있는 것(%v)과 같아야 한다", plain, viewed)
	}
	if n, _ := plain["notifications"].(map[string]any); n == nil || n["unacked"] != float64(1) {
		t.Fatalf("수신함의 알림 칸 = %v - 새 카드 알림 하나", plain["notifications"])
	}

	for _, c := range []struct {
		q      string
		status int
		code   string
	}{
		// 해석이 먼저다 - 깨진 질의는 옛 인자가 섞여도 400 bad_query.
		{"project=%zz", http.StatusBadRequest, "bad_query"},
		{"project=" + testProject + ";x=1", http.StatusBadRequest, "bad_query"},
		{"project=%zz&item=card", http.StatusBadRequest, "bad_query"},
		// 옛 받는 곳 조회의 인자는 view 와 섞여도 · 보기가 틀려도 · project 가 없어도 410 이다(버리고 알림 꼴을 내지 않는다).
		{"project=" + testProject + "&machine=m-a", http.StatusGone, "inbox_gone"},
		{"project=" + testProject + "&item=card", http.StatusGone, "inbox_gone"},
		{"project=" + testProject + "&legacy=cc:%2Fw", http.StatusGone, "inbox_gone"},
		{"project=" + testProject + "&view=notifications&item=card", http.StatusGone, "inbox_gone"},
		{"view=other&machine=m-a", http.StatusGone, "inbox_gone"},
		{"item=", http.StatusGone, "inbox_gone"},
		// 보기는 notifications 하나뿐이다.
		{"project=" + testProject + "&view=other", http.StatusBadRequest, "bad_view"},
		{"project=" + testProject + "&view=notifications&view=notifications", http.StatusBadRequest, "bad_view"},
		{"project=" + testProject + "&view=", http.StatusBadRequest, "bad_view"},
		// project 는 앞뒤 공백 없는 값 하나다(다듬지 않는다).
		{"", http.StatusBadRequest, "bad_project"},
		{"view=notifications", http.StatusBadRequest, "bad_project"},
		{"project=", http.StatusBadRequest, "bad_project"},
		{"project=" + testProject + "&project=" + testProject, http.StatusBadRequest, "bad_project"},
		{"project=%20" + testProject, http.StatusBadRequest, "bad_project"},
		{"project=" + testProject + "%09", http.StatusBadRequest, "bad_project"},
	} {
		w := e.do(http.MethodGet, "/api/v1/inbox?"+c.q, nil, adm)
		if w.Code != c.status || errorOf(t, w)["code"] != c.code {
			t.Errorf("GET /api/v1/inbox?%s = %d %s - %d %s 여야 한다", c.q, w.Code, clipBody(w.Body.String()), c.status, c.code)
		}
	}
	// 옛 받는 곳 적기 · 지우기는 라우트가 없다 - 원장에 아무것도 안 남는다.
	for _, m := range []string{http.MethodPut, http.MethodDelete} {
		w := e.write(m, "/api/v1/sessions/"+sess+"/inbox", map[string]any{"socket": "/tmp/fd-test/old.sock", "mode": "default"}, adm)
		if w.Code != http.StatusNotFound || errorOf(t, w)["code"] != "no_route" || strings.Contains(w.Body.String(), "old.sock") {
			t.Errorf("%s 옛 받는 곳 = %d %s - 404 no_route 여야 한다", m, w.Code, clipBody(w.Body.String()))
		}
	}
	if n := e.rawCell("SELECT count(*) FROM information_schema.tables WHERE table_name = 'session_inbox'"); n != "0" {
		t.Errorf("session_inbox 표가 %s 개 있다 - 038 뒤에는 없어야 한다", n)
	}
}

// TestBoardBookmarkTakesTheScreenCookie 는 걷은 로컬 보드의 책갈피(screen.BoardBookmarkPath)가 화면이라 계정 단계의 화면 쿠키로 탑재 안의
// 보드(web, 여기서는 Fallback)에 닿는가다 - 옛 링크를 여는 것은 브라우저다. 쿠키로 /index.html 이 401 이면 로그인 뒤에도 같은 자리로 돌아와
// 넘김이 영영 안 일어난다. 탑재 밖의 같은 책갈피는 탑재 안으로 보낸다(mountPage - TestJudgeMountRedirect · TestJudgeLandingTarget).
// 같은 쿠키로 REST(/api/v1)는 여전히 Fallback 에 안 닿는다.
func TestBoardBookmarkTakesTheScreenCookie(t *testing.T) {
	reached := ""
	fallback := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		reached = r.Method + " " + r.URL.Path
		w.WriteHeader(299)
	})
	e := newEnv(t, func(o *Options) { o.Token, o.AuthMode, o.Fallback = sharedToken, auth.ModeAccounts, fallback })
	cookie := withCookie(SessionCookieName, e.exchange(e.bootstrapOn("admin").LoginCode))
	for _, path := range []string{screen.BoardBookmarkPath + "?project=" + testProject + "&item=card", screen.DashboardPath} {
		reached = ""
		if w := e.do(http.MethodGet, testMount+path, nil, cookie); w.Code != 299 || reached == "" {
			t.Errorf("화면 쿠키로 GET %s = %d(Fallback %q) - 보드에 닿아야 한다: %s", path, w.Code, reached, w.Body.String())
		}
	}
	reached = ""
	if w := e.do(http.MethodGet, "/api/v1/inbox?project="+testProject, nil, cookie); w.Code != http.StatusUnauthorized || reached != "" {
		t.Errorf("화면 쿠키로 REST 를 읽었다: %d(Fallback %q)", w.Code, reached)
	}
}
