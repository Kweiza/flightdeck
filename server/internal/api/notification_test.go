package api

import (
	"fmt"
	"net/http"
	"strings"
	"testing"
)

// TestNotificationRoutes 는 알림 표면(GET/POST /api/v1/notifications · 새 수신함 view=notifications)을 잰다: 계정 기기 토큰만 받고
// (공용 토큰은 질의 · 경로를 보기 전에 403 notification_forbidden), 내 계정의 알림만 보이며(남의 알림 · 꼴이 틀린 번호는 404), 손 확인은
// 두 번째부터 unchanged, 수신함 표지는 옛 축과 안 섞인다.
func TestNotificationRoutes(t *testing.T) {
	e := newEnv(t, func(o *Options) { o.Token = sharedToken })
	admin := e.bootstrapOn("admin").AccountID
	e.rawExec("INSERT INTO account(id, login, display_name, role, created_at) VALUES (" +
		sqlLit("bob", "bob", "bob", "member", "2026-01-01T00:00:00.000000Z") + ")")
	adm := bearer(e.device("m-a", admin))
	bob := bearer(e.device("m-b", "bob"))
	shared := bearer(sharedToken)
	e.openSessionWith("cc-a", nil, adm) // 프로젝트를 등록한다
	// 세션 없는 새 카드는 사람 동작이다 - 만든 계정(admin)이 받는다.
	added := e.okBody(t, e.write(http.MethodPost, "/api/v1/items", map[string]any{
		"project": testProject, "id": "card", "title": "t", "body": "b"}, adm), "항목")
	id := e.rawCell("SELECT id::text FROM notification")
	if n, _ := added["notification"].(map[string]any); n == nil || n["targets"] != float64(1) || fmt.Sprint(n["id"]) != id {
		t.Fatalf("새 카드 응답이 같은 Tx 의 알림을 안 실었다: %v", added["notification"])
	}
	if id == "" || e.rawCell("SELECT kind || ' ' || rule || ' ' || account_id FROM notification n JOIN notification_target t ON t.notification_id = n.id") !=
		"add creator "+admin {
		t.Fatalf("새 카드의 알림이 없다(%q)", id)
	}

	// 공용 토큰 거절은 등록된 알림 라우트 전부에 건다 - 아래 목록이 소스의 mux 등록(registeredRoutes)과 어긋나면(새 알림 라우트를 이 표에
	// 안 실었으면) 그 자리에서 빨갛다.
	shared403 := []struct {
		route, method, path string
	}{
		{"GET /notifications", http.MethodGet, "/api/v1/notifications?state=nope&limit=x"},
		{"GET /notifications/{id}", http.MethodGet, "/api/v1/notifications/" + id},
		{"GET /notifications/{id}", http.MethodGet, "/api/v1/notifications/abc"},
		{"POST /notifications/{id}/ack", http.MethodPost, "/api/v1/notifications/" + id + "/ack"},
		{"GET /inbox", http.MethodGet, "/api/v1/inbox?project=" + testProject + "&view=notifications"},
	}
	covered := map[string]bool{}
	for _, c := range shared403 {
		covered[c.route] = true
	}
	for route := range registeredRoutes(t) {
		if _, path, _ := strings.Cut(route, " "); strings.HasPrefix(path, "/notifications") && !covered[route] {
			t.Errorf("알림 라우트 %s 가 공용 토큰 403 표에 없다 - 인가(requireNotifications)를 지나는지 여기서 재라", route)
		}
	}
	for _, c := range shared403 {
		w := e.do(c.method, c.path, map[string]any{}, shared, withKey("k-shared-"+c.method+c.path))
		if w.Code != http.StatusForbidden || !strings.Contains(w.Body.String(), "notification_forbidden") {
			t.Fatalf("공용 토큰 %s %s = %d %s", c.method, c.path, w.Code, w.Body.String())
		}
	}

	list := e.okBody(t, e.do(http.MethodGet, "/api/v1/notifications?project="+testProject, nil, adm), "목록")
	if countOf(t, list, "notifications") != 1 || list["unacked"] != float64(1) || list["more"] != false {
		t.Fatalf("목록 = %v", list)
	}
	if w := e.do(http.MethodGet, "/api/v1/notifications", nil, bob); w.Code != http.StatusOK ||
		!strings.Contains(w.Body.String(), `"notifications":[]`) {
		t.Fatalf("bob 의 빈 목록 = %d %s", w.Code, w.Body.String())
	}
	for _, q := range []string{"state=open", "limit=x", "limit=201", "before=-1"} {
		if w := e.do(http.MethodGet, "/api/v1/notifications?"+q, nil, adm); w.Code != http.StatusBadRequest ||
			!strings.Contains(w.Body.String(), "bad_query") {
			t.Fatalf("%s = %d %s", q, w.Code, w.Body.String())
		}
	}
	for _, p := range []string{"/api/v1/notifications/" + id, "/api/v1/notifications/abc", "/api/v1/notifications/0"} {
		if w := e.do(http.MethodGet, p, nil, bob); w.Code != http.StatusNotFound {
			t.Fatalf("bob %s = %d %s", p, w.Code, w.Body.String())
		}
	}
	one := e.okBody(t, e.do(http.MethodGet, "/api/v1/notifications/"+id, nil, adm), "하나")
	if n, _ := one["notification"].(map[string]any); n == nil || n["item"] != "card" || n["kind"] != "add" {
		t.Fatalf("하나 = %v", one)
	}
	if w := e.write(http.MethodPost, "/api/v1/notifications/"+id+"/ack", map[string]any{}, bob); w.Code != http.StatusNotFound {
		t.Fatalf("bob 의 손 확인 = %d %s", w.Code, w.Body.String())
	}
	ack := e.okBody(t, e.write(http.MethodPost, "/api/v1/notifications/"+id+"/ack", map[string]any{}, adm), "손 확인")
	if ack["unchanged"] != false {
		t.Fatalf("손 확인 = %v", ack)
	}
	ack = e.okBody(t, e.write(http.MethodPost, "/api/v1/notifications/"+id+"/ack", map[string]any{}, adm), "두 번째 손 확인")
	if ack["unchanged"] != true {
		t.Fatalf("두 번째 손 확인 = %v", ack)
	}

	// 꼬리의 재료(/notices)는 새 왕복 없이 미확인 셈을 싣는다 - 계정 기기 토큰만(공용 토큰은 칸째 없다 - 옛 바이트 그대로).
	if w := e.do(http.MethodGet, "/api/v1/notices?project="+testProject, nil, adm); w.Code != http.StatusOK ||
		!strings.Contains(w.Body.String(), `"notify":{"unacked":0}`) {
		t.Fatalf("계정 기기의 /notices = %d %s", w.Code, w.Body.String())
	}
	if w := e.do(http.MethodGet, "/api/v1/notices?project="+testProject, nil, shared); w.Code != http.StatusOK ||
		strings.Contains(w.Body.String(), "notify") {
		t.Fatalf("공용 토큰의 /notices = %d %s", w.Code, w.Body.String())
	}

	inbox := e.okBody(t, e.do(http.MethodGet, "/api/v1/inbox?project="+testProject+"&view=notifications", nil, adm), "새 수신함")
	if inbox["version"] != float64(2) || inbox["account"] != "admin" {
		t.Fatalf("새 수신함 = %v", inbox)
	}
	for _, q := range []string{"view=other", "view=notifications&machine=m-a", "view=notifications&item=card",
		"view=notifications&legacy=x", "view=notifications&view=notifications"} {
		if w := e.do(http.MethodGet, "/api/v1/inbox?project="+testProject+"&"+q, nil, adm); w.Code != http.StatusBadRequest ||
			!strings.Contains(w.Body.String(), "bad_view") {
			t.Fatalf("%s = %d %s", q, w.Code, w.Body.String())
		}
	}
}
