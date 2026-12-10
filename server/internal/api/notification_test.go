package api

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/kweiza/flightdeck/internal/auth"
	"github.com/kweiza/flightdeck/internal/model"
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
	sessA := e.openSessionWith("cc-a", nil, adm) // 프로젝트를 등록한다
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
		{"GET /stream", http.MethodGet, "/api/v1/stream"},
		{"PUT /devices/self/sessions", http.MethodPut, "/api/v1/devices/self/sessions"},
		{"GET /devices/self/attempts", http.MethodGet, "/api/v1/devices/self/attempts?agent=x&gen=nope"},
		{"POST /notifications/{id}/delivered", http.MethodPost, "/api/v1/notifications/" + id + "/delivered"},
	}
	covered := map[string]bool{}
	for _, c := range shared403 {
		covered[c.route] = true
	}
	for route := range registeredRoutes(t) {
		// 고르기는 인가 미들웨어와 같은 판정(NotifySurface) 하나다 - 접두를 따로 적으면 새 표면(기기 스트림 등)이 감사에서 빠진다.
		if _, path, _ := strings.Cut(route, " "); NotifySurface("/api/v1"+path, "") && !covered[route] {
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

	// 꼬리의 재료(/notices)는 새 왕복 없이 미확인 셈을 싣는다 - 계정 기기 토큰이 밝힌 세션이 사람이 띄운 조정 세션(claude · attended 참)일
	// 때만이다. 세션을 안 밝히거나 작업자(띄움 기록 없음) 세션이거나 공용 토큰이면 칸째 없다(옛 바이트 그대로).
	notices := func(q string, tok reqOpt) string {
		t.Helper()
		w := e.do(http.MethodGet, "/api/v1/notices?project="+testProject+q, nil, tok)
		if w.Code != http.StatusOK {
			t.Fatalf("/notices%s = %d %s", q, w.Code, w.Body.String())
		}
		return w.Body.String()
	}
	for _, q := range []string{"", "&session=" + sessA, "&session=nope"} {
		if body := notices(q, adm); strings.Contains(body, "notify") {
			t.Fatalf("계정 기기의 /notices%s(조정 세션 아님) = %s", q, body)
		}
	}
	e.rawExec("UPDATE session SET harness = 'claude', launched_at = '2026-01-01T00:00:00.000000Z', launched_attended = true WHERE id = " +
		sqlLit(sessA))
	if body := notices("&session="+sessA, adm); !strings.Contains(body, `"notify":{"unacked":0}`) {
		t.Fatalf("조정 세션의 /notices = %s", body)
	}
	if body := notices("&session="+sessA, shared); strings.Contains(body, "notify") {
		t.Fatalf("공용 토큰의 /notices = %s", body)
	}
	// 보드(대시보드 JSON)도 같은 규칙이다: self 가 조정 세션일 때만 notify 칸이 있다.
	for self, want := range map[string]bool{sessA: true, "": false, "nope": false} {
		w := e.do(http.MethodGet, "/api/v1/dashboard.json?project="+testProject+"&notes=true&self="+self, nil, adm)
		if w.Code != http.StatusOK || strings.Contains(w.Body.String(), `"notify":{"unacked":0}`) != want {
			t.Fatalf("보드 self=%q notify 기대 %v: %d %s", self, want, w.Code, clipBody(w.Body.String()))
		}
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

// 알림 표면의 인가는 멱등 · 본문 · 세부 질의 검사보다 먼저다(P6): 계정 없는 주체(공용 토큰)는 키 없는 쓰기 · 상한 넘는 본문 · 섞인 view ·
// 깨진 질의에도 400 · 413 이 아니라 403 notification_forbidden 을 받는다(무엇이 틀렸는지보다 「이 표면은 너의 것이 아니다」가 먼저).
// 표지 없는 /api/v1/inbox 는 옛 수신함 그대로 그 인가를 안 탄다. 계정 기기의 같은 깨진 질의는 400 bad_query 다(P12 - 엄격 해석).
func TestNotificationGateComesFirst(t *testing.T) {
	e := newEnv(t, func(o *Options) { o.Token = sharedToken })
	admin := e.bootstrapOn("admin").AccountID
	adm := bearer(e.device("m-a", admin))
	shared := bearer(sharedToken)
	e.openSessionWith("cc-a", nil, adm)
	big := strings.Repeat("x", int(e.srv.opt.MaxBodyBytes)+16)
	for _, c := range []struct {
		name, method, path string
		body               any
		opts               []reqOpt
	}{
		{"키 없는 손 확인", http.MethodPost, "/api/v1/notifications/1/ack", map[string]any{}, nil},
		{"상한 넘는 본문", http.MethodPost, "/api/v1/notifications/1/ack", big, []reqOpt{withKey("k-big")}},
		{"섞인 view", http.MethodGet, "/api/v1/inbox?project=" + testProject + "&view=notifications&machine=m-a", nil, nil},
		{"모르는 view", http.MethodGet, "/api/v1/inbox?project=" + testProject + "&view=other", nil, nil},
		{"이스케이프한 view 키", http.MethodGet, "/api/v1/inbox?project=" + testProject + "&%76iew=notifications", nil, nil},
		{"깨진 질의", http.MethodGet, "/api/v1/notifications?project=%zz", nil, nil},
		{"겹친 질의", http.MethodGet, "/api/v1/notifications?before=1&before=2", nil, nil},
		{"이스케이프한 경로", http.MethodGet, "/api/v1/%6Eotifications", nil, nil},
	} {
		w := e.do(c.method, c.path, c.body, append([]reqOpt{shared}, c.opts...)...)
		if w.Code != http.StatusForbidden || !strings.Contains(w.Body.String(), "notification_forbidden") {
			t.Errorf("공용 토큰 %s(%s %s) = %d %s", c.name, c.method, c.path, w.Code, clipBody(w.Body.String()))
		}
	}
	if w := e.do(http.MethodGet, "/api/v1/inbox?project="+testProject+"&machine=m1", nil, shared); w.Code != http.StatusOK {
		t.Fatalf("표지 없는 옛 수신함 = %d %s", w.Code, w.Body.String())
	}
	for _, q := range []string{"project=%zz", "before=1&before=2", "project=a&project=b", "before=x", "limit=1&limit=2"} {
		if w := e.do(http.MethodGet, "/api/v1/notifications?"+q, nil, adm); w.Code != http.StatusBadRequest ||
			!strings.Contains(w.Body.String(), "bad_query") {
			t.Errorf("계정 기기 %s = %d %s", q, w.Code, w.Body.String())
		}
	}
}

func clipBody(s string) string {
	if len(s) > 200 {
		return s[:200] + "…"
	}
	return s
}

// 세션 없는 REST 등록도 첫 응답을 카드 · 알림과 같은 트랜잭션에 봉인한다(P5): 재기동 뒤 같은 키의 재시도는 (project,id) 중복 409 가 아니라
// 첫 201 의 재생이고, 그사이 카드를 다른 프로젝트로 옮겼어도 옛 좌표에 카드 · 알림이 다시 서지 않는다.
func TestRESTAddSealsTheFirstResponse(t *testing.T) {
	e := newEnv(t, func(o *Options) { o.Token = sharedToken })
	admin := e.bootstrapOn("admin").AccountID
	adm := bearer(e.device("m-a", admin))
	sess := e.openSessionWith("cc-a", nil, adm)
	add := func(id, key string) *httptest.ResponseRecorder {
		t.Helper()
		return e.do(http.MethodPost, "/api/v1/items", map[string]any{"project": testProject, "id": id, "title": "t", "body": "b"}, adm,
			withKey(key))
	}
	first := add("card", "add:1")
	if first.Code != http.StatusCreated {
		t.Fatalf("첫 등록 = %d %s", first.Code, first.Body.String())
	}
	e.restart()
	again := add("card", "add:1")
	if again.Code != http.StatusCreated || again.Header().Get("Idempotency-Replayed") != "true" || again.Body.String() != first.Body.String() {
		t.Fatalf("재기동 뒤 같은 키 = %d replayed=%q %s", again.Code, again.Header().Get("Idempotency-Replayed"), again.Body.String())
	}
	if n := e.rawCount("notification"); n != 1 {
		t.Fatalf("알림 %d건, want 1", n)
	}

	if w := add("mv", "add:2"); w.Code != http.StatusCreated {
		t.Fatalf("옮길 카드 등록 = %d %s", w.Code, w.Body.String())
	}
	if err := e.st.UpsertProject(context.Background(), model.Project{ID: "q", Path: "/q", DefaultBranch: "main"}); err != nil {
		t.Fatal(err)
	}
	if w := e.do(http.MethodPost, "/api/v1/items/mv/move", map[string]any{"project": testProject, "session_id": sess, "to": "q"}, adm,
		withKey("mv:1")); w.Code != http.StatusOK {
		t.Fatalf("옮기기 = %d %s", w.Code, w.Body.String())
	}
	notes := e.rawCount("notification")
	e.restart()
	if w := add("mv", "add:2"); w.Code != http.StatusCreated || w.Header().Get("Idempotency-Replayed") != "true" {
		t.Fatalf("옮긴 뒤 같은 키 = %d replayed=%q %s", w.Code, w.Header().Get("Idempotency-Replayed"), w.Body.String())
	}
	if got := e.rawCell("SELECT string_agg(project, ',') FROM item WHERE id = 'mv'"); got != "q" {
		t.Fatalf("옛 좌표에 카드가 다시 섰다: mv 의 프로젝트 %q", got)
	}
	if n := e.rawCount("notification"); n != notes {
		t.Fatalf("재생이 알림을 썼다: %d → %d", notes, n)
	}
}

// 업무 트랜잭션 멱등 라우트(담당자 · REST 등록)의 성공은 미들웨어 재생에 안 닿는다(P19). 닿으면 닫히는 쪽이다 - 재생 판정은 서비스 한 벌.
func TestReplayAuthorizedClosesTxLedgerSuccess(t *testing.T) {
	e := newEnv(t, nil)
	for _, c := range []struct {
		rule replayRule
		path string
		code string
	}{{replayNeedsAssign, "/api/v1/items/x/assign", "assign_forbidden"}, {replayItemAdd, "/api/v1/items", "idempotency_conflict"}} {
		if KeepIdemResponse(c.rule, http.StatusOK, "") || KeepIdemResponse(c.rule, http.StatusCreated, "") {
			t.Fatalf("%s 의 성공을 미들웨어가 남긴다", c.path)
		}
		w := httptest.NewRecorder()
		r := httptest.NewRequest(http.MethodPost, c.path, nil)
		if e.srv.replayAuthorized(w, r, c.rule, auth.Principal{Kind: auth.KindWeb, AccountID: "a", Role: auth.RoleAdmin}, nil, http.StatusOK) {
			t.Fatalf("%s: 미들웨어 기록의 성공 재생을 열었다", c.path)
		}
		if errorOf(t, w)["code"] != c.code {
			t.Errorf("%s: 거절 = %d %s", c.path, w.Code, w.Body.String())
		}
		if !e.srv.replayAuthorized(httptest.NewRecorder(), r, c.rule, auth.Principal{}, nil, http.StatusConflict) {
			t.Errorf("%s: 거절의 재생은 쓰기가 아니라 통과다", c.path)
		}
	}
}

// NotifySurface 는 알림 관문이 걸 표면이다(P6): /api/v1/notifications 아래 전부(이스케이프한 마디도 mux 와 같이 푼다)와 view 키가 있는
// /api/v1/inbox(키를 이스케이프해도 · 깨진 질의여도 찾는다). 표지 없는 수신함과 이웃 경로는 아니다.
func TestNotifySurface(t *testing.T) {
	for _, c := range []struct {
		path, query string
		want        bool
	}{
		{"/api/v1/notifications", "", true},
		{"/api/v1/notifications/12/ack", "", true},
		{"/api/v1/%6Eotifications", "", true},
		{"/api/v1/inbox", "project=p&view=notifications", true},
		{"/api/v1/inbox", "project=p&%76iew=notifications", true},
		{"/api/v1/inbox", "project=%zz&view", true},
		{"/api/v1/inbox", "project=p;view=x", true},
		{"/api/v1/inbox", "project=p&machine=m", false},
		{"/api/v1/inbox", "views=1&preview=2", false},
		{"/api/v1/inboxes", "view=notifications", false},
		{"/api/v1/notificationsX", "", false},
		{"/api/v2/notifications", "", false},
		{"/api/v1/stream", "", true},
		{"/api/v1/%73tream", "", true},
		{"/api/v1/stream/x", "", false},
		{"/api/v1/streams", "", false},
	} {
		if got := NotifySurface(c.path, c.query); got != c.want {
			t.Errorf("NotifySurface(%q, %q) = %v, want %v", c.path, c.query, got, c.want)
		}
	}
}

// 손 확인의 본문은 선택이다: {"session_id"} 를 실으면 세션 몫의 쓰기라 그 세션을 연 기기만 한다(같은 계정의 다른 기기 403, 없는 세션
// 404) - 확인한 세션은 acked_session 에 남는다. 빈 본문 · {} 는 세션 없는 손 확인이고, 깨진 JSON 은 400 이다. 같은 키의 재생도 지금
// 세션 인가를 다시 잰다(ReplaySessionWrite) - 세션의 기기가 바뀐 뒤의 재생은 옛 200 이 아니라 403 이다.
func TestNotificationAckCarriesTheSession(t *testing.T) {
	e := newEnv(t, func(o *Options) { o.Token = sharedToken })
	admin := e.bootstrapOn("admin").AccountID
	adm := bearer(e.device("m-a", admin))
	other := bearer(e.device("m-o", admin))
	sess := e.openSessionWith("cc-a", nil, adm)
	ids := map[string]string{}
	for _, c := range []string{"c1", "c2", "c3", "c4"} {
		e.okBody(t, e.write(http.MethodPost, "/api/v1/items", map[string]any{"project": testProject, "id": c, "title": "t", "body": "b"}, adm), c)
		ids[c] = e.rawCell("SELECT id::text FROM notification WHERE item_id = '" + c + "'")
	}
	path := func(c string) string { return "/api/v1/notifications/" + ids[c] + "/ack" }
	acked := func(c string) string {
		return e.rawCell("SELECT coalesce(ack_via, 'open') || ' ' || coalesce(acked_session, '-') FROM notification_target WHERE notification_id = " +
			ids[c])
	}
	refuse := func(name string, w *httptest.ResponseRecorder, status int, code string) {
		t.Helper()
		if w.Code != status {
			t.Fatalf("%s = %d %s", name, w.Code, w.Body.String())
		}
		if got, _ := errorOf(t, w)["code"].(string); got != code {
			t.Fatalf("%s 코드 = %s, want %s", name, got, code)
		}
		if got := acked("c1"); got != "open -" {
			t.Fatalf("%s 뒤 c1 = %s", name, got)
		}
	}
	refuse("같은 계정 다른 기기의 세션", e.write(http.MethodPost, path("c1"), map[string]any{"session_id": sess}, other), http.StatusForbidden,
		"session_not_yours")
	refuse("없는 세션", e.write(http.MethodPost, path("c1"), map[string]any{"session_id": "no-such"}, adm), http.StatusNotFound, "not_found")
	refuse("깨진 JSON", e.write(http.MethodPost, path("c1"), `{"session_id":`, adm), http.StatusBadRequest, "bad_json")

	e.okBody(t, e.write(http.MethodPost, path("c1"), "", adm), "빈 본문")
	e.okBody(t, e.write(http.MethodPost, path("c2"), map[string]any{}, adm), "빈 객체")
	e.okBody(t, e.write(http.MethodPost, path("c3"), map[string]any{"session_id": sess}, adm), "세션의 확인")
	for c, want := range map[string]string{"c1": "manual -", "c2": "manual -", "c3": "manual " + sess} {
		if got := acked(c); got != want {
			t.Errorf("%s = %s, want %s", c, got, want)
		}
	}

	key := withKey("k-ack-replay")
	if w := e.do(http.MethodPost, path("c4"), map[string]any{"session_id": sess}, adm, key); w.Code != http.StatusOK {
		t.Fatalf("첫 확인 = %d %s", w.Code, w.Body.String())
	}
	e.rawExec("UPDATE session SET machine_id = 'm-o' WHERE id = " + sqlLit(sess))
	w := e.do(http.MethodPost, path("c4"), map[string]any{"session_id": sess}, adm, key)
	if w.Code != http.StatusForbidden || w.Header().Get("Idempotency-Replayed") != "" {
		t.Fatalf("세션 기기가 바뀐 뒤의 재생 = %d %s (재생 %q)", w.Code, w.Body.String(), w.Header().Get("Idempotency-Replayed"))
	}
}
