package api

import (
	"net/http"
	"strings"
	"testing"

	"github.com/kweiza/flightdeck/internal/auth"
	"github.com/kweiza/flightdeck/internal/model"
)

// 서버 보드의 구조 축(갈래 · 가족 · 조정 세션 · 낡음)과 부모 묶기(/ui/parent)를 실제 라우터(게이트 사슬 전부)로 잰다. 판정 자체(갈래 붙이기 ·
// 사다리 · 부모 판정 표)는 judge · service 시험이 잰다 - 여기는 칸이 실리는가 · 열람 범위 · 소켓이 안 나가는가 · 화면 쓰기의 문 · 409 ·
// 멱등 이름 공간 · 원장 변화 0 이다.

const structSock = "/tmp/fd-test/struct-web.sock"

// coordOn 은 사람이 연 claude 세션을 열고(opts 의 주체 - 계정 기기 토큰, 띄운 자리 rel · attended 를 실은 열기는 띄움 기록 - 새 일의 받는
// 계정 근거) 그 기기의 fd agent 가 맡긴 관측(띄운 자리 · 사람이 연 세션)을 세션 목록 PUT 으로 올린다 - 사다리 후보는 그 관측뿐이다. 받는 곳
// 소켓은 기기 밖으로 안 나간다. 세션 id 를 낸다. 한 env 에 한 번만 부른다(세션 목록 첫 차지).
func (e *env) coordOn(t *testing.T, cc, machine, rel string, opts ...reqOpt) string {
	t.Helper()
	sess := e.openSessionWith(cc, map[string]any{"harness": "claude", "machine_id": machine, "attended": true, "launch_rel": rel}, opts...)
	body := map[string]any{"agent": bellAgent, "run": bellRun1, "gen": 0, "prev_gen": 0, "seq": 1, "sessions": []map[string]any{
		{"id": sess, "reg": bellReg, "obs": 1, "launch_rel": rel, "attended": true}}}
	if w := e.write(http.MethodPut, "/api/v1/devices/self/sessions", body, append(opts, withHeader(model.HeaderRing, model.RingLedger))...); w.Code != http.StatusOK {
		t.Fatalf("세션 목록 PUT %d %s", w.Code, w.Body.String())
	}
	return sess
}

// coordAccount 는 조정 세션 줄(받는 계정마다)의 계정 하나뿐인 칸이다(계정이 하나가 아니면 nil).
func coordAccount(line map[string]any) map[string]any {
	if line == nil {
		return nil
	}
	accts, _ := line["accounts"].([]any)
	if len(accts) != 1 {
		return nil
	}
	a, _ := accts[0].(map[string]any)
	return a
}

// newStructEnv 는 uiEnv 에 정의 web(경로 web) · web 안 카드 wc · 부모 par 와 자식 k1(열림) · k2(끝남) · 묶을 카드 loose · web 범위에서
// 띄운 조정 세션 하나를 더한다.
func newStructEnv(t *testing.T) (uiEnv, string) {
	t.Helper()
	u := newUIEnv(t)
	if w := u.do(http.MethodPost, "/api/v1/projects/"+testProject+"/subprojects",
		map[string]any{"op": "set", "name": "web", "paths": []string{"web"}, "reason": "나눈다"}, withKey("struct:def"), u.adm); w.Code != http.StatusOK {
		t.Fatalf("정의 %d: %s", w.Code, w.Body.String())
	}
	for _, c := range []struct {
		id    string
		paths []string
	}{{"wc", []string{"web/a.go"}}, {"par", []string{"x.go"}}, {"k1", []string{"x.go"}}, {"k2", []string{"x.go"}}, {"loose", []string{"x.go"}}} {
		u.okBody(t, u.write(http.MethodPost, "/api/v1/items", map[string]any{"project": testProject, "id": c.id, "title": c.id + " 제목",
			"body": "본문", "paths": c.paths}, u.adm), "항목 "+c.id)
	}
	u.rawExec("UPDATE item SET parent_id = 'par' WHERE project = " + sqlLit(testProject) + " AND id IN ('k1', 'k2')")
	u.rawExec("UPDATE item SET state = 'done', close_reason = '끝', closed_at = created_at WHERE project = " + sqlLit(testProject) + " AND id = 'k2'")
	coord := u.coordOn(t, "cc-web", "m-a", "web", u.adm)
	return u, coord
}

// TestUIBoardStructureFields 는 칸반 · 상세의 구조 축 칸을 잰다: 카드의 갈래(정의 안 경로 · 프로젝트 몫) · 가족(부모 요약 · 자식 n/m · 닫을
// 차례), 머리의 갈래 집계 · 갈래마다 조정 세션(받는 계정마다 - ② 그 범위에서 띄운 세션) · 낡음 한 줄, 상세의 자식 목록 · 알림이 갈 칸(만든
// 계정의 첫 칸). 다른 프로젝트의 칸반은 갈래 · 카드가 안 섞이고, 응답 어디에도 받는 곳 소켓이 없다.
func TestUIBoardStructureFields(t *testing.T) {
	u, coord := newStructEnv(t)
	w := u.do(http.MethodGet, "/ui/board.json?project="+testProject, nil, u.aliceWeb)
	if w.Code != http.StatusOK || strings.Contains(w.Body.String(), structSock) || strings.Contains(w.Body.String(), "socket") {
		t.Fatalf("칸반 = %d - 받는 곳 소켓이 응답에 실렸거나 실패했다: %s", w.Code, clip(w.Body.String(), 300))
	}
	v := decodeBody(t, w)
	cards := cardsByID(t, v)
	sub := func(id string) map[string]any { return cards[id]["subproject"].(map[string]any) }
	if b, _ := sub("wc")["branch"].(map[string]any); b["kind"] != "subproject" || b["name"] != "web" || sub("wc")["text"] != "서브 프로젝트 web" {
		t.Errorf("web 안 카드의 갈래 = %v", sub("wc"))
	}
	if _, ok := sub("w1")["branch"]; ok || !strings.HasPrefix(sub("w1")["text"].(string), "프로젝트 몫") {
		t.Errorf("정의 밖 카드에 갈래가 붙었거나 글이 없다: %v", sub("w1"))
	}
	fam := func(id string) map[string]any { return cards[id]["family"].(map[string]any) }
	if p, _ := fam("k1")["parent"].(map[string]any); p["item"] != "par" || p["title"] != "par 제목" || p["state"] != "open" {
		t.Errorf("자식의 부모 요약 = %v", fam("k1"))
	}
	if c, _ := fam("par")["children"].(map[string]any); c["open"] != float64(1) || c["total"] != float64(2) || fam("par")["close_turn"] != false {
		t.Errorf("부모의 자식 셈 = %v", fam("par"))
	}
	if fam("w1")["children"] != nil || fam("w1")["parent"] != nil || fam("w1")["close_turn"] != false {
		t.Errorf("가족 없는 카드 = %v", fam("w1"))
	}
	br := v["branches"].(map[string]any)
	list := br["branches"].([]any)
	if len(list) != 1 {
		t.Fatalf("갈래 = %v", br)
	}
	web := list[0].(map[string]any)
	// 조정 세션 줄은 표(coordinators) 하나에 같은 결과를 한 번 싣고 갈래 · 프로젝트 몫은 자리 번호로 가리킨다.
	table, _ := br["coordinators"].([]any)
	at := func(ref any) map[string]any {
		n, ok := ref.(float64)
		if !ok || int(n) < 0 || int(n) >= len(table) {
			return nil
		}
		m, _ := table[int(n)].(map[string]any)
		return m
	}
	line := at(web["coordinator"])
	co := coordAccount(line)
	if web["name"] != "web" || web["text"] != "서브 프로젝트 web" || web["open"] != float64(1) || co == nil || line["rule"] != "coordinators_sub" ||
		co["account_id"] != u.adminID || co["rung"] != float64(2) || co["subproject"] != "web" {
		t.Fatalf("갈래 web 줄 = %v · 표 %v", web, line)
	}
	ss := co["sessions"].([]any)
	if len(ss) != 1 || ss[0].(map[string]any)["id"] != coord || ss[0].(map[string]any)["found"] != true || ss[0].(map[string]any)["launch_rel"] != "web" ||
		ss[0].(map[string]any)["in_span"] != nil {
		t.Errorf("갈래 web 조정 세션 = %v", ss)
	}
	if notes, ok := br["notes"].([]any); !ok || len(notes) != 0 {
		t.Errorf("가려진 정의 · 잃은 고정이 없는데 notes = %v - 빈 목록이어야 한다", br["notes"])
	}
	if pc := coordAccount(at(br["project_coordinator"])); pc == nil || pc["rung"] != float64(5) || len(table) != 2 {
		t.Errorf("프로젝트 몫 줄 = %v - web 범위 세션뿐이라 ⑤ 로 올림이어야 한다", br["project_coordinator"])
	}
	h, _ := v["subproject_health"].(map[string]any)
	if h == nil || h["line"] == "" || !strings.HasPrefix(h["line"].(string), "서브 프로젝트 낡음") {
		t.Errorf("낡음 한 줄 = %v", v["subproject_health"])
	}

	// 마지막 열린 자식을 닫으면 닫을 차례다.
	u.rawExec("UPDATE item SET state = 'done', close_reason = '끝', closed_at = created_at WHERE project = " + sqlLit(testProject) + " AND id = 'k1'")
	if f := cardsByID(t, u.board(t, u.aliceWeb))["par"]["family"].(map[string]any); f["close_turn"] != true {
		t.Errorf("자식이 다 닫힌 부모 = %v - 닫을 차례여야 한다", f)
	}

	// 상세: 카드 머리의 가족 · 갈래 칸이 칸반과 같은 꼴이고, 상세 family 에 자식 목록이 있으며, 알림이 갈 칸이 실린다.
	d := u.do(http.MethodGet, "/ui/item.json?project="+testProject+"&id=par", nil, u.aliceWeb)
	if d.Code != http.StatusOK || strings.Contains(d.Body.String(), structSock) {
		t.Fatalf("상세 = %d - 소켓이 실렸거나 실패했다: %s", d.Code, clip(d.Body.String(), 300))
	}
	dv := decodeBody(t, d)
	if f := dv["card"].(map[string]any)["family"].(map[string]any); f["close_turn"] != true {
		t.Errorf("상세 카드의 가족 = %v", f)
	}
	if a, _ := dv["card"].(map[string]any)["subproject"].(map[string]any); a == nil || a["text"] != cards["par"]["subproject"].(map[string]any)["text"] {
		t.Errorf("상세 카드의 갈래 = %v - 칸반과 같은 글이어야 한다", a)
	}
	kids := dv["family"].(map[string]any)["children"].([]any)
	if len(kids) != 2 || kids[0].(map[string]any)["item"] != "k1" || kids[1].(map[string]any)["state"] != "done" {
		t.Errorf("상세의 자식 목록 = %v", kids)
	}
	if r, _ := dv["route"].(map[string]any); r == nil || r["rule"] != "creator" || coordAccount(r) == nil || coordAccount(r)["rung"] != float64(5) {
		t.Errorf("par 의 알림이 갈 칸 = %v", dv["route"])
	}
	wc := decodeBody(t, u.do(http.MethodGet, "/ui/item.json?project="+testProject+"&id=wc", nil, u.aliceWeb))
	if r, _ := wc["route"].(map[string]any); coordAccount(r) == nil || coordAccount(r)["rung"] != float64(2) {
		t.Errorf("web 카드의 알림이 갈 칸 = %v - ② 여야 한다", wc["route"])
	}

	// 정의에 없는 이름에 고정된 카드: 그 카드의 칩 글과 머리의 한 줄(CLI 와 같은 글)이 실린다.
	u.rawExec("UPDATE item SET subproject_pin = 'old' WHERE project = " + sqlLit(testProject) + " AND id = 'loose'")
	pv := u.board(t, u.aliceWeb)
	if a := cardsByID(t, pv)["loose"]["subproject"].(map[string]any); a["pin_lost_text"] != "고정한 서브 프로젝트 old 가 정의에 없다(지웠다) - 자동으로 읽는다" {
		t.Errorf("잃은 고정 카드의 갈래 = %v", a)
	}
	if n := pv["branches"].(map[string]any)["notes"].([]any); len(n) != 1 || n[0] != "고정한 이름 old 가 정의에 없다(지웠다) - 열린 카드 1 장을 자동으로 읽는다" {
		t.Errorf("잃은 고정 줄 = %v", n)
	}
	// 정의를 다 지워도(갈래 0 - 거르기 · 조정 줄 없음) 지운 이름에 고정된 카드의 줄은 남는다 - 화면은 notes 가 있으면 머리를 그린다.
	u.rawExec("DELETE FROM project_subproject WHERE project = " + sqlLit(testProject))
	gone := u.board(t, u.aliceWeb)["branches"].(map[string]any)
	if n, _ := gone["notes"].([]any); len(gone["branches"].([]any)) != 0 || len(n) != 1 || n[0] != "고정한 이름 old 가 정의에 없다(지웠다) - 열린 카드 1 장을 자동으로 읽는다" {
		t.Errorf("정의를 다 지운 뒤 갈래 머리 = %v - 갈래 0 이어도 잃은 고정 줄이 있어야 한다", gone)
	}

	// 다른 프로젝트: 정의가 없어 갈래가 빈 목록이고 줄을 안 짓는다, 남의 카드 · 정의가 안 섞인다.
	other := decodeBody(t, u.do(http.MethodGet, "/ui/board.json?project="+uiOther, nil, u.aliceWeb))
	ob := other["branches"].(map[string]any)
	if len(ob["branches"].([]any)) != 0 || ob["project_coordinator"] != nil || other["subproject_health"] != nil {
		t.Errorf("op 칸반의 갈래 = %v · 건강 %v", ob, other["subproject_health"])
	}
	if ids := cardsByID(t, other); len(ids) != 1 || ids["o1"] == nil {
		t.Errorf("op 칸반 = %v", other["cards"])
	}
}

// parentBody 는 화면이 그린 상세의 기대값(부모 · 개정 번호)을 실은 부모 묶기 본문이다.
func parentBody(id string, parent, expected any, rev any) map[string]any {
	return map[string]any{"project": testProject, "id": id, "parent": parent, "expected_parent": expected, "expected_rev": rev}
}

// TestUIParentWrite 는 부모 묶기 · 떼기가 REST 와 같은 서비스에 닿는지와 화면 쓰기의 계약을 잰다: 웹 세션 + 같은 출처면 묶고 떼며, 본
// 부모 · 본 개정 번호가 지금과 다르면 409(원장 변화 0), 기대값 칸이 없으면 400 expected_missing, 이미 원하는 끝 상태면 기대값을 안 보고
// unchanged, 같은 키는 재생이고 기록은 보드 이름 공간(rc) 아래다. 다른 출처 · Origin 없음 · 기기 · 공용 Bearer · 무인증은 원장에 닿지 않는다.
func TestUIParentWrite(t *testing.T) {
	u, _ := newStructEnv(t)
	parentOf := func(id string) string {
		return u.rawCell("SELECT COALESCE(parent_id, '') FROM item WHERE project = " + sqlLit(testProject) + " AND id = " + sqlLit(id))
	}
	rev := func(id string) any { return u.uiView(t, id)["rev"] }
	par := map[string]any{"item": "par"}

	before := u.ledgerPrint()
	refusals := []struct {
		name   string
		body   map[string]any
		opts   []reqOpt
		status int
		code   string
	}{
		{"본 부모가 다르다", parentBody("loose", par, par, rev("loose")), uiOpt(u.aliceWeb), 409, "parent_mismatch"},
		{"본 개정 번호가 다르다", parentBody("loose", par, nil, float64(7)), uiOpt(u.aliceWeb), 409, "rev_mismatch"},
		{"본 개정 번호 없음", map[string]any{"project": testProject, "id": "loose", "parent": par, "expected_parent": nil}, uiOpt(u.aliceWeb), 400, "expected_missing"},
		{"본 부모 칸 없음", map[string]any{"project": testProject, "id": "loose", "parent": par, "expected_rev": 0}, uiOpt(u.aliceWeb), 400, "expected_missing"},
		{"부모 칸 꼴", parentBody("loose", "par", nil, 0), uiOpt(u.aliceWeb), 400, "refused"},
		{"자식이 있는 카드를 묶는다", parentBody("par", map[string]any{"item": "loose"}, nil, rev("par")), uiOpt(u.aliceWeb), 409, "child_has_children"},
		{"다른 출처", parentBody("loose", par, nil, rev("loose")), []reqOpt{u.aliceWeb, withHeader("Origin", "http://evil.example")}, 403, "cross_site_write_refused"},
		{"Origin 없음", parentBody("loose", par, nil, rev("loose")), []reqOpt{u.aliceWeb}, 403, "cross_site_write_refused"},
		{"기기 Bearer", parentBody("loose", par, nil, rev("loose")), []reqOpt{u.alice, screenOrigin()}, 403, auth.CodeAccountScreenOnly},
		{"공용 Bearer", parentBody("loose", par, nil, rev("loose")), []reqOpt{bearer(sharedToken), screenOrigin()}, 403, auth.CodeAccountScreenOnly},
		{"무인증", parentBody("loose", par, nil, rev("loose")), []reqOpt{screenOrigin()}, 401, ""},
	}
	for _, c := range refusals {
		w := u.write(http.MethodPost, uiParentPath, c.body, c.opts...)
		if w.Code != c.status || (c.code != "" && errorOf(t, w)["code"] != c.code) {
			t.Errorf("%s = %d %s - 기대 %d %s", c.name, w.Code, clip(w.Body.String(), 240), c.status, c.code)
		}
		// 화면이 알림 줄에 그대로 싣는 문구다 - 지금 부모가 없을 때도 문장이 선다.
		if c.code == "parent_mismatch" {
			if msg, _ := errorOf(t, w)["message"].(string); !strings.HasPrefix(msg, "기대한 부모: cp/par, 지금 부모: 없음 - ") || strings.Contains(msg, "사람 동작") {
				t.Errorf("부모 어긋남 문구 = %q", msg)
			}
		}
	}
	if ch := businessChange(before, u.ledgerPrint()); len(ch) != 0 || parentOf("loose") != "" {
		t.Fatalf("거절 뒤 바뀐 표 %v · loose 의 부모 %q - 거절은 원장에 닿지 않는다", ch, parentOf("loose"))
	}

	// 묶기: 같은 키 두 번은 재생이다(두 번째는 기록 · 알림 0), 기록은 rc 이름 공간 아래 하나다.
	body := parentBody("loose", par, nil, rev("loose"))
	first := u.do(http.MethodPost, uiParentPath, body, append(uiOpt(u.aliceWeb), withKey("ui-parent-1"))...)
	if first.Code != http.StatusOK || parentOf("loose") != "par" {
		t.Fatalf("묶기 = %d %s · 부모 %q", first.Code, first.Body.String(), parentOf("loose"))
	}
	res := decodeBody(t, first)
	if a, _ := res["after"].(map[string]any); a["item"] != "par" || res["via"] != "web" || res["unchanged"] != false {
		t.Errorf("묶기 응답 = %v", res)
	}
	mid := u.ledgerPrint()
	again := u.do(http.MethodPost, uiParentPath, body, append(uiOpt(u.aliceWeb), withKey("ui-parent-1"))...)
	if again.Code != http.StatusOK || again.Header().Get("Idempotency-Replayed") != "true" || again.Body.String() != first.Body.String() {
		t.Fatalf("같은 키 재시도 = %d %q %s - 첫 응답 바이트의 재생이어야 한다", again.Code, again.Header().Get("Idempotency-Replayed"), again.Body.String())
	}
	if ch := businessChange(mid, u.ledgerPrint()); len(ch) != 0 {
		t.Errorf("재생이 바꾼 표 %v", ch)
	}
	if keys := u.rawCell("SELECT string_agg(key, '|') FROM idempotency WHERE key LIKE '% ui-parent-1'"); !strings.HasPrefix(keys, "rc w ") ||
		strings.Contains(keys, "|") {
		t.Errorf("멱등 기록 키 = %q - rc 이름 공간 아래 하나여야 한다", keys)
	}
	if n := u.rawCell("SELECT count(*) FROM event WHERE kind = 'item.parent' AND project = " + sqlLit(testProject)); n != "1" {
		t.Errorf("item.parent 기록 %s 건 - 바꾼 첫 처리 하나여야 한다", n)
	}
	// 같은 키를 다른 라우트가 쓰면 409 다 - 보드 이름 공간의 남(폐기)도, 이름 공간 밖(사람 동작)도. 원장 변화 0.
	mid = u.ledgerPrint()
	for _, x := range []struct {
		path string
		body map[string]any
	}{
		{"/ui/drop", map[string]any{"project": testProject, "id": "loose", "reason": "같은 키를 다른 쓰기에", "expected_state": "open", "expected_holder": ""}},
		{"/ui/act", map[string]any{"project": testProject, "id": "loose", "action": "note", "text": "같은 키"}},
	} {
		if w := u.do(http.MethodPost, x.path, x.body, append(uiOpt(u.aliceWeb), withKey("ui-parent-1"))...); w.Code != http.StatusConflict {
			t.Errorf("%s 가 부모 묶기의 키를 다시 쓴 것 = %d %s - 409 여야 한다", x.path, w.Code, w.Body.String())
		}
	}
	if ch := businessChange(mid, u.ledgerPrint()); len(ch) != 0 || parentOf("loose") != "par" {
		t.Errorf("키 재사용 거절이 바꾼 표 %v", ch)
	}

	// 이미 원하는 끝 상태면 기대값을 안 본다(낡은 개정 번호여도 unchanged - 부모 칸 · 기록 변화 0).
	mid = u.ledgerPrint()
	w := u.write(http.MethodPost, uiParentPath, parentBody("loose", par, nil, float64(99)), uiOpt(u.aliceWeb)...)
	if w.Code != http.StatusOK || decodeBody(t, w)["unchanged"] != true {
		t.Errorf("같은 부모 다시 묶기 = %d %s - unchanged 여야 한다", w.Code, w.Body.String())
	}
	if ch := businessChange(mid, u.ledgerPrint()); len(ch) != 1 || ch[0] != "idempotency" {
		t.Errorf("unchanged 가 바꾼 표 %v - 그 응답의 멱등 기록 하나뿐이어야 한다(부모 칸 · item.parent 0)", ch)
	}

	// 떼기: 본 부모 par · 지금 개정 번호.
	w = u.write(http.MethodPost, uiParentPath, parentBody("loose", nil, par, rev("loose")), uiOpt(u.aliceWeb)...)
	if w.Code != http.StatusOK || parentOf("loose") != "" || decodeBody(t, w)["after"] != nil {
		t.Errorf("떼기 = %d %s · 부모 %q", w.Code, w.Body.String(), parentOf("loose"))
	}
	// 본문을 고친 뒤 옛 개정 번호로 묶으면 409 rev_mismatch 다.
	old := rev("loose")
	u.okBody(t, u.write(http.MethodPost, "/api/v1/items/loose/amend", map[string]any{"project": testProject, "session_id": u.admSess,
		"title": "고친 제목", "reason": "다듬는다"}, u.adm), "고치기")
	w = u.write(http.MethodPost, uiParentPath, parentBody("loose", par, nil, old), uiOpt(u.aliceWeb)...)
	if w.Code != http.StatusConflict || errorOf(t, w)["code"] != "rev_mismatch" || parentOf("loose") != "" {
		t.Errorf("고친 뒤 옛 개정으로 묶기 = %d %s", w.Code, w.Body.String())
	}
}
