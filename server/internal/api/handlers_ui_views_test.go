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
	// 관리자 권한에만 기댄 지우기는 응답(= 멱등 기록)에 근거를 싣는다 - 재생이 지금도 관리자인지 다시 잰다(TestUIViewDeleteReplayAfterDemotion).
	if w := u.reviseView(adminWeb, map[string]any{"op": "delete", "project": testProject, "id": pub["id"], "expected_rev": 2}); w.Code != http.StatusOK ||
		decodeBody(t, w)["view"] != nil || decodeBody(t, w)["authority"] != service.ViewAuthorityAdmin {
		t.Fatalf("관리자의 공용 지우기 = %d %s", w.Code, w.Body.String())
	}
	if w := u.reviseView(u.aliceWeb, map[string]any{"op": "delete", "project": testProject, "id": mine["id"], "expected_rev": 1}); w.Code != http.StatusOK ||
		decodeBody(t, w)["authority"] != nil {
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
		b := map[string]any{"project": testProject, "order": nonNilIDs(order), "hidden": nonNilIDs(hidden)}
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
	// order · hidden 을 안 보냄 · null 은 「비움」이 아니다(400) - 옛 판 · 빠뜨린 화면의 한 칸이 탭 자리를 통째로 지우지 않게.
	for name, tail := range map[string]string{
		"order 없음":    `"hidden":[]`,
		"order null":  `"order":null,"hidden":[]`,
		"hidden 없음":   `"order":[]`,
		"hidden null": `"order":[],"hidden":null`,
	} {
		w := u.write(http.MethodPost, uiViewPrefsPath, `{"project":"`+testProject+`","expected_prefs":"`+r1+`",`+tail+`}`, uiOpt(u.aliceWeb)...)
		if w.Code != http.StatusBadRequest || errorOf(t, w)["code"] != "bad_view" {
			t.Errorf("%s = %d %s - 400 bad_view 여야 한다", name, w.Code, clip(w.Body.String(), 200))
		}
	}
	if ch := changedTables(before, u.ledgerPrint()); len(ch) != 0 {
		t.Fatalf("거절인데 원장이 바뀌었다: %v", ch)
	}
	if w := prefs(u.aliceWeb, []string{mine, pub}, []string{pub}, r1); w.Code != http.StatusOK || decodeBody(t, w)["unchanged"] != true {
		t.Fatalf("같은 값 탭 쓰기 = %d %s", w.Code, w.Body.String())
	}
	// 명시한 빈 목록만 비운다: 목록이 처음 차례(만든 차례)로 돌아오고 숨김이 없다.
	if w := u.write(http.MethodPost, uiViewPrefsPath, `{"project":"`+testProject+`","expected_prefs":"`+r1+`","order":[],"hidden":[]}`,
		uiOpt(u.aliceWeb)...); w.Code != http.StatusOK || decodeBody(t, w)["unchanged"] != false {
		t.Fatalf("빈 목록 탭 쓰기 = %d %s", w.Code, w.Body.String())
	}
	cleared := u.views(t, u.aliceWeb)
	if got := viewIDs(cleared); len(got) != 2 || got[0] != pub || got[1] != mine || cleared["prefs_rev"] != r0 {
		t.Fatalf("비운 뒤 탭 = %v (지문 %v, 처음 %s)", got, cleared["prefs_rev"], r0)
	}
	if v := cleared["views"].([]any)[0].(map[string]any); v["hidden"] != false || v["position"] != nil {
		t.Fatalf("비운 뒤 공용 보기 = %v", v)
	}
	if w := prefs(u.aliceWeb, []string{mine, pub}, []string{pub}, r0); w.Code != http.StatusOK {
		t.Fatalf("다시 탭 쓰기 = %d %s", w.Code, w.Body.String())
	}
	viewOf(t, u.reviseView(u.aliceWeb, map[string]any{"op": "delete", "project": testProject, "id": pub, "expected_rev": 1}), http.StatusOK)
	if n := u.rawCell("SELECT count(*) FROM board_view_pref WHERE view_id = " + sqlLit(pub)); n != "0" {
		t.Fatalf("지운 보기의 탭 자리가 %s 행 남았다", n)
	}
	if r2 := u.views(t, u.aliceWeb)["prefs_rev"].(string); r2 == r1 {
		t.Error("보기를 지웠는데 탭 지문이 그대로다")
	}
}

// nonNilIDs 는 nil 을 빈 목록으로 편다(JSON [] - 탭 쓰기는 order · hidden 의 null 을 안 받는다).
func nonNilIDs(ids []string) []string {
	if ids == nil {
		return []string{}
	}
	return ids
}

// ampQ 는 & 로 채운 낱말 n 개의 보기 spec 원문이다(& 는 한 바이트 그대로 - 화면 JSON.stringify 가 보내는 꼴). 정규 바이트에서는 & 하나가
// 여섯 바이트(\u0026)라 원문보다 여섯 배쯤 길다.
func ampQ(n int) string {
	var q []string
	for i := range n {
		q = append(q, `"`+strings.Repeat("&", 199)+string(rune('a'+i))+`"`)
	}
	return `{"filter":{"q":[` + strings.Join(q, ",") + `]}}`
}

// TestUIViewsSpecCanonRoundTrip 은 만들기 · 고치기가 받은 보기를 다시 읽을 수 있는가다: & 가 많은 검색어 보기를 저장하면 응답과 목록이 같은
// 보기를 읽음(unreadable 없음 · query 있음)으로 내고, 원문은 상한 안이어도 정규 바이트가 상한을 넘는 spec 은 만들기 · 고치기 모두 400
// 이고 원장이 그대로다(받았다면 목록에서 「못 읽음」이 된다). 만든 응답의 시각은 다시 읽은 목록의 시각과 같다(원장 해상도로 낸다).
func TestUIViewsSpecCanonRoundTrip(t *testing.T) {
	u := newUIEnv(t)
	body := func(op, extra, spec string) string {
		return `{"op":"` + op + `","project":"` + testProject + `","name":"& 검색","kind":"table",` + extra + `"spec":` + spec + `}`
	}
	fits, over := ampQ(6), ampQ(7) // 정규 바이트 약 7.2 KB · 8.4 KB(상한 8 KB), 원문은 둘 다 1.5 KB 아래
	if len(over) > 2000 {
		t.Fatalf("원문이 %d 바이트다 - 정규 바이트 상한을 재는 시험이 아니다", len(over))
	}
	w := u.write(http.MethodPost, uiViewsPath, body("create", "", fits), uiOpt(u.aliceWeb)...)
	made := viewOf(t, w, http.StatusCreated)
	if made["unreadable"] != nil || !strings.Contains(made["query"].(string), "q=%26%26") {
		t.Fatalf("& 많은 보기의 만들기 응답 = %v", clip(w.Body.String(), 300))
	}
	list := u.views(t, u.aliceWeb)
	row := list["views"].([]any)[0].(map[string]any)
	if row["unreadable"] != nil || row["query"] != made["query"] || row["created_at"] != made["created_at"] || row["updated_at"] != made["updated_at"] {
		t.Fatalf("다시 읽은 보기 = %v · 만든 응답 = %v", clip(jsonText(t, row), 300), clip(jsonText(t, made), 300))
	}
	before := u.ledgerPrint()
	for name, b := range map[string]string{
		"만들기": body("create", "", over),
		"고치기": body("update", `"id":"`+made["id"].(string)+`","expected_rev":1,`, over),
	} {
		w := u.write(http.MethodPost, uiViewsPath, b, uiOpt(u.aliceWeb)...)
		if w.Code != http.StatusBadRequest || errorOf(t, w)["code"] != "bad_view" || !strings.Contains(w.Body.String(), "정규 spec") {
			t.Errorf("정규 바이트가 넘는 %s = %d %s - 400 bad_view 여야 한다", name, w.Code, clip(w.Body.String(), 200))
		}
	}
	if ch := changedTables(before, u.ledgerPrint()); len(ch) != 0 {
		t.Fatalf("거절인데 원장이 바뀌었다: %v", ch)
	}
	upd := viewOf(t, u.write(http.MethodPost, uiViewsPath, body("update", `"id":"`+made["id"].(string)+`","expected_rev":1,`, ampQ(5)),
		uiOpt(u.aliceWeb)...), http.StatusOK)
	row = u.views(t, u.aliceWeb)["views"].([]any)[0].(map[string]any)
	if upd["rev"] != float64(2) || row["unreadable"] != nil || row["query"] != upd["query"] || row["updated_at"] != upd["updated_at"] {
		t.Fatalf("고친 보기 = %v · 다시 읽음 = %v", clip(jsonText(t, upd), 300), clip(jsonText(t, row), 300))
	}
}

// TestUIViewDeleteReplayAfterDemotion 은 관리자 권한에만 기댄 지우기(남이 만든 공용 보기)의 재생이 지금 주체로 다시 재지는가다: 같은 키를
// 관리자에서 내려온 뒤 다시 보내면 403 view_delete_forbidden 이고(첫 응답 바이트를 내지 않는다), 다시 올리면 첫 응답을 그대로 재생한다.
// 관리자 권한에 안 기댄 쓰기(자기가 만든 보기)의 재생은 강등 뒤에도 그대로다.
func TestUIViewDeleteReplayAfterDemotion(t *testing.T) {
	u := newUIEnv(t)
	adminWeb := u.webSession(u.adminID)
	pub := viewOf(t, u.reviseView(u.aliceWeb, map[string]any{"op": "create", "project": testProject, "name": "alice 공용", "kind": "table",
		"spec": viewSpec}), http.StatusCreated)
	del := map[string]any{"op": "delete", "project": testProject, "id": pub["id"], "expected_rev": 1}
	own := map[string]any{"op": "create", "project": testProject, "name": "관리자 공용", "kind": "table", "spec": viewSpec}
	delKey, ownKey := withKey("view-del-admin"), withKey("view-own-admin")
	first := u.do(http.MethodPost, uiViewsPath, del, append(uiOpt(adminWeb), delKey)...)
	if first.Code != http.StatusOK || decodeBody(t, first)["authority"] != service.ViewAuthorityAdmin {
		t.Fatalf("관리자의 지우기 = %d %s", first.Code, first.Body.String())
	}
	made := u.do(http.MethodPost, uiViewsPath, own, append(uiOpt(adminWeb), ownKey)...)
	if made.Code != http.StatusCreated {
		t.Fatalf("관리자의 만들기 = %d %s", made.Code, made.Body.String())
	}

	u.rawExec(`UPDATE account SET role = 'member' WHERE id = ` + sqlLit(u.adminID))
	before := u.ledgerPrint()
	w := u.do(http.MethodPost, uiViewsPath, del, append(uiOpt(adminWeb), delKey)...)
	if w.Code != http.StatusForbidden || errorOf(t, w)["code"] != service.CodeViewDeleteForbidden || w.Header().Get("Idempotency-Replayed") != "" {
		t.Fatalf("강등 뒤 지우기 재생 = %d %s (재생 머리 %q) - 403 view_delete_forbidden 여야 한다", w.Code, w.Body.String(),
			w.Header().Get("Idempotency-Replayed"))
	}
	if ch := changedTables(before, u.ledgerPrint()); len(ch) != 0 {
		t.Fatalf("거절인데 원장이 바뀌었다: %v", ch)
	}
	if w := u.do(http.MethodPost, uiViewsPath, own, append(uiOpt(adminWeb), ownKey)...); w.Code != http.StatusCreated ||
		w.Header().Get("Idempotency-Replayed") != "true" || !bytes.Equal(w.Body.Bytes(), made.Body.Bytes()) {
		t.Fatalf("강등 뒤 자기 만들기 재생 = %d %s", w.Code, w.Body.String())
	}

	u.rawExec(`UPDATE account SET role = 'admin' WHERE id = ` + sqlLit(u.adminID))
	if w := u.do(http.MethodPost, uiViewsPath, del, append(uiOpt(adminWeb), delKey)...); w.Code != http.StatusOK ||
		w.Header().Get("Idempotency-Replayed") != "true" || !bytes.Equal(w.Body.Bytes(), first.Body.Bytes()) {
		t.Fatalf("다시 올린 뒤 지우기 재생 = %d %s", w.Code, w.Body.String())
	}
}

// TestUIViewsMissingProject 는 원장에 없는 프로젝트의 보기 목록 · 만들기 · 고치기 · 지우기 · 탭 쓰기가 모두 404 not_found 하나인가다(빈 목록 ·
// 500 · 보기 없음 404 가 아니다). 목록은 읽기 스냅숏 안에서, 쓰기는 업무 트랜잭션 안에서 잰다. 원장은 그대로다.
func TestUIViewsMissingProject(t *testing.T) {
	u := newUIEnv(t)
	const nope = "nope-project"
	before := u.ledgerPrint()
	if w := u.do(http.MethodGet, uiViewsJSONPath+"?project="+nope, nil, u.aliceWeb); w.Code != http.StatusNotFound || errorOf(t, w)["code"] != "not_found" {
		t.Errorf("없는 프로젝트의 보기 목록 = %d %s", w.Code, clip(w.Body.String(), 200))
	}
	for name, c := range map[string]struct {
		path string
		body map[string]any
	}{
		"만들기": {uiViewsPath, map[string]any{"op": "create", "project": nope, "name": "x", "kind": "table", "spec": map[string]any{}}},
		"고치기": {uiViewsPath, map[string]any{"op": "update", "project": nope, "id": "v0000000000000001", "expected_rev": 1, "name": "x",
			"kind": "table", "spec": map[string]any{}}},
		"지우기":  {uiViewsPath, map[string]any{"op": "delete", "project": nope, "id": "v0000000000000001", "expected_rev": 1}},
		"탭 쓰기": {uiViewPrefsPath, map[string]any{"project": nope, "order": []string{}, "hidden": []string{}, "expected_prefs": "x"}},
	} {
		w := u.write(http.MethodPost, c.path, c.body, uiOpt(u.aliceWeb)...)
		if w.Code != http.StatusNotFound || errorOf(t, w)["code"] != "not_found" {
			t.Errorf("없는 프로젝트의 %s = %d %s - 404 not_found 여야 한다", name, w.Code, clip(w.Body.String(), 200))
		}
	}
	if ch := changedTables(before, u.ledgerPrint()); len(ch) != 0 {
		t.Fatalf("거절인데 원장이 바뀌었다: %v", ch)
	}
}

// TestUIViewsWriteFlagsFollowTheScreenGate 는 목록의 쓰기 표시(can_write · can_delete)가 화면 쓰기 문을 지나는 주체에게만 참인가다: 기기
// 토큰은 계정이 있어도 /ui/views 가 403 이라 둘 다 거짓이다(단추를 그리면 누를 때 403). 계정 화면은 자기 보기에 참이다.
func TestUIViewsWriteFlagsFollowTheScreenGate(t *testing.T) {
	u := newUIEnv(t)
	viewOf(t, u.reviseView(u.aliceWeb, map[string]any{"op": "create", "project": testProject, "name": "공용", "kind": "table",
		"spec": viewSpec}), http.StatusCreated)
	for name, c := range map[string]struct {
		who   reqOpt
		write bool
	}{
		"계정 화면": {u.aliceWeb, true},
		"기기 토큰": {u.alice, false},
		"공용 토큰": {bearer(sharedToken), false},
	} {
		list := u.views(t, c.who)
		row := list["views"].([]any)[0].(map[string]any)
		if list["can_write"] != c.write || row["can_delete"] != c.write {
			t.Errorf("%s: can_write %v · can_delete %v - 둘 다 %v 여야 한다", name, list["can_write"], row["can_delete"], c.write)
		}
		if !c.write {
			w := u.reviseView(c.who, map[string]any{"op": "delete", "project": testProject, "id": row["id"], "expected_rev": 1})
			if w.Code != http.StatusForbidden {
				t.Errorf("%s: 거짓 표시인데 지우기 = %d - 403 이어야 한다(표시와 문이 같은 판정)", name, w.Code)
			}
		}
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
