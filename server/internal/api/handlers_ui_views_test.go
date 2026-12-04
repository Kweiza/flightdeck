package api

import (
	"bytes"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/kweiza/flightdeck/internal/auth"
	"github.com/kweiza/flightdeck/internal/service"
)

// 서버 보드의 저장된 보기 · 탭 자리(/ui/views.json · /ui/views · /ui/view-prefs)를 잰다.

// viewSpec 은 시험의 보기 spec 이다.
var viewSpec = map[string]any{"filter": map[string]any{"label": []string{"bug"}}, "group": []string{"column"}, "columns": []string{"title"},
	"sort": nil}

// reviseView 는 보기 쓰기 한 건이다(새 키, 화면 출처).
func (u uiEnv) reviseView(who reqOpt, body map[string]any, opts ...reqOpt) *httptest.ResponseRecorder {
	return u.write(http.MethodPost, uiViewsPath, body, append(uiOpt(who), opts...)...)
}

// views 는 보기 목록을 읽는다.
func (u uiEnv) views(t *testing.T, who reqOpt) map[string]any {
	t.Helper()
	return u.okBody(t, u.do(http.MethodGet, uiViewsJSONPath+"?project="+testProject, nil, who), "views.json")
}

// viewOf 는 쓰기 응답의 보기다.
func viewOf(t *testing.T, w *httptest.ResponseRecorder, want int) map[string]any {
	t.Helper()
	if w.Code != want {
		t.Fatalf("보기 쓰기 = %d %s - %d 여야 한다", w.Code, w.Body.String(), want)
	}
	v := decodeBody(t, w)
	view, _ := v["view"].(map[string]any)
	return view
}

// viewIDs 는 목록의 보기 id 를 순서대로 낸다.
func viewIDs(list map[string]any) []string {
	var out []string
	for _, x := range list["views"].([]any) {
		out = append(out, x.(map[string]any)["id"].(string))
	}
	return out
}

// TestUIViewsReviseTable 은 보기 쓰기의 판정 표를 잰다: 공용 · 개인 만들기(201), 남의 개인은 목록 · 고치기 · 지우기 모두 없음(404 - 관리자도),
// 본 개정이 다르면 409(current rev), 공용 지우기는 만든 사람 · 관리자만(403), 같은 값 고치기는 unchanged, 꼴 거절 400, 상한 409. 거절은
// 원장 변화 0 이다.
func TestUIViewsReviseTable(t *testing.T) {
	u := newUIEnv(t)
	bobWeb, adminWeb := u.webSession("bob"), u.webSession(u.adminID)

	pub := viewOf(t, u.reviseView(u.aliceWeb, map[string]any{"op": "create", "project": testProject, "name": "버그 표", "kind": "table",
		"spec": viewSpec}), http.StatusCreated)
	mine := viewOf(t, u.reviseView(u.aliceWeb, map[string]any{"op": "create", "project": testProject, "name": "내 칸반", "kind": "kanban",
		"spec": map[string]any{}, "personal": true}), http.StatusCreated)
	if pub["personal"] != false || mine["personal"] != true || pub["rev"] != float64(1) || pub["can_delete"] != true ||
		pub["query"] != "project="+testProject+"&label=bug" || !strings.HasPrefix(pub["id"].(string), "v") {
		t.Fatalf("만든 보기 = %v · %v", pub, mine)
	}
	if got := viewIDs(u.views(t, u.aliceWeb)); len(got) != 2 || got[0] != pub["id"] || got[1] != mine["id"] {
		t.Fatalf("alice 의 목록 = %v", got)
	}
	bobList := u.views(t, bobWeb)
	if got := viewIDs(bobList); len(got) != 1 || got[0] != pub["id"] {
		t.Fatalf("bob 의 목록에 남의 개인 보기가 보이거나 공용이 없다: %v", got)
	}
	if v := bobList["views"].([]any)[0].(map[string]any); v["can_delete"] != false {
		t.Errorf("bob 이 alice 의 공용 보기를 지울 수 있다고 한다: %v", v)
	}
	if got := viewIDs(u.views(t, bearer(sharedToken))); len(got) != 1 {
		t.Errorf("계정 없는 주체의 목록 = %v - 공용 하나여야 한다", got)
	}

	before := u.ledgerPrint()
	refused := []struct {
		name   string
		who    reqOpt
		body   map[string]any
		status int
		code   string
	}{
		{"bob 이 alice 의 개인을 고친다", bobWeb, map[string]any{"op": "update", "project": testProject, "id": mine["id"], "expected_rev": 1,
			"name": "x", "kind": "table", "spec": map[string]any{}}, http.StatusNotFound, service.CodeViewNotFound},
		{"관리자가 alice 의 개인을 지운다", adminWeb, map[string]any{"op": "delete", "project": testProject, "id": mine["id"], "expected_rev": 1},
			http.StatusNotFound, service.CodeViewNotFound},
		{"다른 프로젝트 좌표", u.aliceWeb, map[string]any{"op": "delete", "project": uiOther, "id": pub["id"], "expected_rev": 1},
			http.StatusNotFound, service.CodeViewNotFound},
		{"bob 이 공용을 지운다", bobWeb, map[string]any{"op": "delete", "project": testProject, "id": pub["id"], "expected_rev": 1},
			http.StatusForbidden, service.CodeViewDeleteForbidden},
		{"본 개정이 다르다", u.aliceWeb, map[string]any{"op": "update", "project": testProject, "id": pub["id"], "expected_rev": 7,
			"name": "x", "kind": "table", "spec": map[string]any{}}, http.StatusConflict, service.CodeViewRevMismatch},
		{"본 개정 없음", u.aliceWeb, map[string]any{"op": "delete", "project": testProject, "id": pub["id"]},
			http.StatusBadRequest, service.CodeExpectedMissing},
		{"고치기에 personal", u.aliceWeb, map[string]any{"op": "update", "project": testProject, "id": pub["id"], "expected_rev": 1,
			"name": "x", "kind": "table", "spec": map[string]any{}, "personal": true}, http.StatusBadRequest, "bad_view"},
		{"모르는 spec 칸", u.aliceWeb, map[string]any{"op": "create", "project": testProject, "name": "x", "kind": "table",
			"spec": map[string]any{"colour": "red"}}, http.StatusBadRequest, "bad_view"},
		{"모르는 거르기 키", u.aliceWeb, map[string]any{"op": "create", "project": testProject, "name": "x", "kind": "table",
			"spec": map[string]any{"filter": map[string]any{"lable": "bug"}}}, http.StatusBadRequest, "filter_unknown_key"},
		{"거르기에 project", u.aliceWeb, map[string]any{"op": "create", "project": testProject, "name": "x", "kind": "table",
			"spec": map[string]any{"filter": map[string]any{"project": "op"}}}, http.StatusBadRequest, ""},
		{"모르는 종류", u.aliceWeb, map[string]any{"op": "create", "project": testProject, "name": "x", "kind": "gantt",
			"spec": map[string]any{}}, http.StatusBadRequest, "bad_view"},
		{"이름 앞뒤 공백", u.aliceWeb, map[string]any{"op": "create", "project": testProject, "name": " x", "kind": "table",
			"spec": map[string]any{}}, http.StatusBadRequest, "bad_view"},
		{"모르는 op", u.aliceWeb, map[string]any{"op": "rename", "project": testProject, "id": pub["id"], "expected_rev": 1},
			http.StatusBadRequest, "bad_view"},
		{"공용 토큰", bearer(sharedToken), map[string]any{"op": "create", "project": testProject, "name": "x", "kind": "table",
			"spec": map[string]any{}}, http.StatusForbidden, "account_screen_only"},
		{"기기 토큰", u.alice, map[string]any{"op": "create", "project": testProject, "name": "x", "kind": "table",
			"spec": map[string]any{}}, http.StatusForbidden, "account_screen_only"},
	}
	for _, c := range refused {
		w := u.reviseView(c.who, c.body)
		if w.Code != c.status || (c.code != "" && errorOf(t, w)["code"] != c.code) {
			t.Errorf("%s = %d %s - %d %s 여야 한다", c.name, w.Code, clip(w.Body.String(), 200), c.status, c.code)
		}
		if c.code == service.CodeViewRevMismatch {
			if cur, _ := errorOf(t, w)["current"].(map[string]any); cur["rev"] != float64(1) {
				t.Errorf("409 의 current = %v", errorOf(t, w)["current"])
			}
		}
	}
	if w := u.do(http.MethodPost, uiViewsPath, map[string]any{"op": "create", "project": testProject, "name": "x", "kind": "table",
		"spec": map[string]any{}}, withKey("v-noauth"), screenOrigin()); w.Code != http.StatusUnauthorized {
		t.Errorf("무인증 = %d", w.Code)
	}
	if w := u.write(http.MethodPost, uiViewsPath, map[string]any{"op": "create", "project": testProject, "name": "x", "kind": "table",
		"spec": map[string]any{}}, u.aliceWeb, withHeader("Origin", "http://evil.example")); w.Code != http.StatusForbidden {
		t.Errorf("다른 출처 = %d", w.Code)
	}
	if ch := changedTables(before, u.ledgerPrint()); len(ch) != 0 {
		t.Fatalf("거절인데 원장이 바뀌었다: %v", ch)
	}

	// 고치기: 같은 값이면 unchanged(개정 그대로), 바꾸면 개정이 오르고 그 뒤 옛 개정의 고치기는 409 다.
	same := viewOf(t, u.reviseView(u.aliceWeb, map[string]any{"op": "update", "project": testProject, "id": pub["id"], "expected_rev": 1,
		"name": "버그 표", "kind": "table", "spec": viewSpec}), http.StatusOK)
	if same["rev"] != float64(1) {
		t.Fatalf("같은 값 고치기가 개정을 올렸다: %v", same)
	}
	upd := viewOf(t, u.reviseView(bobWeb, map[string]any{"op": "update", "project": testProject, "id": pub["id"], "expected_rev": 1,
		"name": "버그 표 2", "kind": "timeline", "spec": viewSpec}), http.StatusOK)
	if upd["rev"] != float64(2) || upd["name"] != "버그 표 2" || upd["updated_by"] != "bob" || upd["created_by"] != "alice" {
		t.Fatalf("bob 의 공용 고치기 = %v", upd)
	}
	// 지우기: 공용은 관리자도 지운다, 개인은 주인이.
	if w := u.reviseView(adminWeb, map[string]any{"op": "delete", "project": testProject, "id": pub["id"], "expected_rev": 2}); w.Code != http.StatusOK ||
		decodeBody(t, w)["view"] != nil {
		t.Fatalf("관리자의 공용 지우기 = %d %s", w.Code, w.Body.String())
	}
	if w := u.reviseView(u.aliceWeb, map[string]any{"op": "delete", "project": testProject, "id": mine["id"], "expected_rev": 1}); w.Code != http.StatusOK {
		t.Fatalf("주인의 개인 지우기 = %d %s", w.Code, w.Body.String())
	}
	if n := u.rawCell("SELECT count(*) FROM board_view"); n != "0" {
		t.Fatalf("다 지웠는데 보기 %s 개", n)
	}

	// 상한: 공용 100 이면 만들기가 409 view_limit 이고 원장이 그대로다(개인은 따로 센다).
	u.rawExec(`INSERT INTO board_view(id, project, owner, name, kind, spec, rev, created_by, created_at, updated_by, updated_at)
		SELECT 'v' || lpad(to_hex(g), 16, '0'), ` + sqlLit(testProject) + `, NULL, 'n' || g, 'table', '{}', 1, 'alice', '2026-01-01T00:00:00.000000Z',
		'alice', '2026-01-01T00:00:00.000000Z' FROM generate_series(1, 100) g`)
	if w := u.reviseView(u.aliceWeb, map[string]any{"op": "create", "project": testProject, "name": "하나 더", "kind": "table",
		"spec": map[string]any{}}); w.Code != http.StatusConflict || errorOf(t, w)["code"] != service.CodeViewLimit {
		t.Fatalf("상한 넘는 만들기 = %d %s", w.Code, w.Body.String())
	}
	viewOf(t, u.reviseView(u.aliceWeb, map[string]any{"op": "create", "project": testProject, "name": "개인은 따로", "kind": "table",
		"spec": map[string]any{}, "personal": true}), http.StatusCreated)
}

// TestUIViewsIdempotent 는 보기 쓰기의 업무 Tx 멱등을 잰다: 같은 키의 재시도는 첫 응답 바이트(201)를 다시 내고 보기는 하나다, 같은 키의 다른
// 요청은 409 다, 기록은 보드 이름 공간(rc) 아래다 - 이 경로를 모르는 옛 판이 재인가 없이 재생하지 못한다. 목록 읽기는 원장에 쓰지 않는다.
func TestUIViewsIdempotent(t *testing.T) {
	u := newUIEnv(t)
	body := map[string]any{"op": "create", "project": testProject, "name": "멱등", "kind": "table", "spec": viewSpec}
	key := withKey("view-idem-1")
	first := u.do(http.MethodPost, uiViewsPath, body, append(uiOpt(u.aliceWeb), key)...)
	again := u.do(http.MethodPost, uiViewsPath, body, append(uiOpt(u.aliceWeb), key)...)
	if first.Code != http.StatusCreated || again.Code != http.StatusCreated || again.Header().Get("Idempotency-Replayed") != "true" ||
		!bytes.Equal(first.Body.Bytes(), again.Body.Bytes()) {
		t.Fatalf("재시도 = %d %s / %d %s", first.Code, first.Body.String(), again.Code, again.Body.String())
	}
	if n := u.rawCell("SELECT count(*) FROM board_view"); n != "1" {
		t.Fatalf("같은 키 둘에 보기 %s 개", n)
	}
	other := map[string]any{"op": "create", "project": testProject, "name": "다른 요청", "kind": "table", "spec": viewSpec}
	if w := u.do(http.MethodPost, uiViewsPath, other, append(uiOpt(u.aliceWeb), key)...); w.Code != http.StatusConflict ||
		errorOf(t, w)["code"] != "idempotency_conflict" {
		t.Fatalf("같은 키의 다른 요청 = %d %s", w.Code, w.Body.String())
	}
	if n := u.rawCell("SELECT count(*) FROM idempotency WHERE key LIKE 'rc %'"); n != "1" {
		t.Fatalf("보드 이름 공간의 기록이 %s 개다", n)
	}
	before := u.ledgerPrint()
	u.views(t, u.aliceWeb)
	if ch := changedTables(before, u.ledgerPrint()); len(ch) != 0 {
		t.Fatalf("보기 목록 읽기가 원장을 바꿨다: %v", ch)
	}
}

// TestUIViewPrefs 는 탭 자리 · 숨김 쓰기를 잰다: 본 지문으로 갈아 끼우고(목록이 그 순서 · 숨김으로 나온다), 낡은 지문은 409(current
// prefs_rev), 같은 값은 unchanged, 남의 개인 보기는 404, 숨김은 자리 안의 것만(400), 지문이 없으면 400. 보기를 지우면 그 자리가 함께 간다.
func TestUIViewPrefs(t *testing.T) {
	u := newUIEnv(t)
	bobWeb := u.webSession("bob")
	mk := func(who reqOpt, name string, personal bool) string {
		return viewOf(t, u.reviseView(who, map[string]any{"op": "create", "project": testProject, "name": name, "kind": "table",
			"spec": map[string]any{}, "personal": personal}), http.StatusCreated)["id"].(string)
	}
	pub, mine, bobs := mk(u.aliceWeb, "공용", false), mk(u.aliceWeb, "내 것", true), mk(bobWeb, "bob 것", true)
	r0 := u.views(t, u.aliceWeb)["prefs_rev"].(string)
	prefs := func(who reqOpt, order, hidden []string, expected any) *httptest.ResponseRecorder {
		b := map[string]any{"project": testProject, "order": order, "hidden": hidden}
		if expected != nil {
			b["expected_prefs"] = expected
		}
		return u.write(http.MethodPost, uiViewPrefsPath, b, uiOpt(who)...)
	}
	w := prefs(u.aliceWeb, []string{mine, pub}, []string{pub}, r0)
	if w.Code != http.StatusOK || decodeBody(t, w)["unchanged"] != false {
		t.Fatalf("탭 쓰기 = %d %s", w.Code, w.Body.String())
	}
	list := u.views(t, u.aliceWeb)
	r1 := list["prefs_rev"].(string)
	if got := viewIDs(list); len(got) != 2 || got[0] != mine || got[1] != pub || r1 == r0 {
		t.Fatalf("탭 순서 = %v (지문 %s → %s)", got, r0, r1)
	}
	if v := list["views"].([]any)[1].(map[string]any); v["hidden"] != true || v["position"] != float64(1) {
		t.Fatalf("숨긴 공용 보기 = %v", v)
	}
	if got := viewIDs(u.views(t, bobWeb)); len(got) != 2 || got[0] != pub {
		t.Errorf("alice 의 탭 순서가 bob 의 목록을 바꿨다: %v", got)
	}

	before := u.ledgerPrint()
	for _, c := range []struct {
		name          string
		who           reqOpt
		order, hidden []string
		expected      any
		status        int
		code          string
	}{
		{"낡은 지문(다른 탭)", u.aliceWeb, []string{pub}, nil, r0, http.StatusConflict, service.CodeViewPrefsMismatch},
		{"남의 개인 보기", u.aliceWeb, []string{bobs}, nil, r1, http.StatusNotFound, service.CodeViewNotFound},
		{"숨김이 자리 밖", u.aliceWeb, []string{mine}, []string{pub}, r1, http.StatusBadRequest, "bad_view"},
		{"자리 겹침", u.aliceWeb, []string{mine, mine}, nil, r1, http.StatusBadRequest, "bad_view"},
		{"지문 없음", u.aliceWeb, []string{mine}, nil, nil, http.StatusBadRequest, service.CodeExpectedMissing},
		{"공용 토큰", bearer(sharedToken), []string{pub}, nil, r0, http.StatusForbidden, "account_screen_only"},
	} {
		w := prefs(c.who, c.order, c.hidden, c.expected)
		if w.Code != c.status || errorOf(t, w)["code"] != c.code {
			t.Errorf("%s = %d %s - %d %s 여야 한다", c.name, w.Code, clip(w.Body.String(), 200), c.status, c.code)
		}
		if g, _ := errorOf(t, w)["guidance"].(string); c.code == "bad_view" && !strings.HasPrefix(g, "탭 자리는") {
			t.Errorf("%s 의 안내가 탭 자리 꼴이 아니다: %q", c.name, g)
		}
		if c.code == service.CodeViewPrefsMismatch {
			if cur, _ := errorOf(t, w)["current"].(map[string]any); cur["prefs_rev"] != r1 {
				t.Errorf("409 의 current = %v", errorOf(t, w)["current"])
			}
		}
	}
	if ch := changedTables(before, u.ledgerPrint()); len(ch) != 0 {
		t.Fatalf("거절인데 원장이 바뀌었다: %v", ch)
	}
	if w := prefs(u.aliceWeb, []string{mine, pub}, []string{pub}, r1); w.Code != http.StatusOK || decodeBody(t, w)["unchanged"] != true {
		t.Fatalf("같은 값 탭 쓰기 = %d %s", w.Code, w.Body.String())
	}
	viewOf(t, u.reviseView(u.aliceWeb, map[string]any{"op": "delete", "project": testProject, "id": pub, "expected_rev": 1}), http.StatusOK)
	if n := u.rawCell("SELECT count(*) FROM board_view_pref WHERE view_id = " + sqlLit(pub)); n != "0" {
		t.Fatalf("지운 보기의 탭 자리가 %s 행 남았다", n)
	}
	if r2 := u.views(t, u.aliceWeb)["prefs_rev"].(string); r2 == r1 {
		t.Error("보기를 지웠는데 탭 지문이 그대로다")
	}
}

// TestReplayAuthorizedClosesViewWrites 는 보기 쓰기의 재생 재인가 갈래를 잰다: 업무 트랜잭션 멱등이라 미들웨어의 응답 재생에는 안 남고
// (KeepIdemResponse 거짓 - 재생은 서비스가 쓰기 트랜잭션 안에서 RequireActor 를 지난 뒤 한다), 닿으면 처음 처리와 같은 주체 판정을
// 지금 주체로 다시 재 계정 없는 주체를 403 view_forbidden 으로 닫는다.
func TestReplayAuthorizedClosesViewWrites(t *testing.T) {
	u := newUIEnv(t)
	for _, path := range []string{uiViewsPath, uiViewPrefsPath} {
		if KeepIdemResponse(replayUIView, http.StatusCreated, "") || KeepIdemResponse(replayUIView, http.StatusOK, "") {
			t.Fatalf("%s 의 응답을 미들웨어 멱등 표에 남긴다", path)
		}
		w := httptest.NewRecorder()
		r := httptest.NewRequest(http.MethodPost, path, nil)
		if u.srv.replayAuthorized(w, r, replayUIView, auth.Principal{Kind: auth.KindShared}, nil, http.StatusCreated, nil) {
			t.Fatalf("%s: 계정 없는 주체의 재생을 열었다", path)
		}
		if w.Code != http.StatusForbidden || errorOf(t, w)["code"] != service.CodeViewForbidden {
			t.Errorf("%s: 재생 재인가 거절 = %d %s - 403 view_forbidden 여야 한다", path, w.Code, w.Body.String())
		}
	}
}
