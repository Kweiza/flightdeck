package api

import (
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/kweiza/flightdeck/internal/auth"
	"github.com/kweiza/flightdeck/internal/service"
	"github.com/kweiza/flightdeck/internal/store"
)

// 서버 보드의 화면 쓰기(/ui/act · /ui/assign · /ui/add · /ui/project-view)를 실제 라우터(게이트 사슬 전부)로 잰다. 판정 자체(표지 대조 ·
// 인가 · 경합)는 서비스 시험이 잰다 - 여기는 화면 문(출처 · 주체) · 같은 서비스에 닿는가 · 멱등 · 409 의 current 다.

// uiOpt 는 화면 쓰기의 같은 출처 머리와 주체다.
func uiOpt(who reqOpt) []reqOpt { return []reqOpt{who, screenOrigin()} }

// uiView 는 화면이 본 카드 상세의 표지(item.json 의 view)다 - 쓰기의 기대값으로 그대로 돌려보낸다.
func (u uiEnv) uiView(t *testing.T, id string) map[string]any {
	t.Helper()
	d := u.okBody(t, u.do(http.MethodGet, "/ui/item.json?project="+testProject+"&id="+id, nil, u.aliceWeb), "item.json "+id)
	v, ok := d["view"].(map[string]any)
	if !ok {
		t.Fatalf("item.json 에 view 가 없다: %v", d)
	}
	return v
}

// uiChoose 는 표지 v 를 그대로 실은 화면의 고르기 본문이다.
func uiChoose(id string, v map[string]any, choice string) map[string]any {
	b := choose(v, choice)
	b["id"] = id
	return b
}

// businessChange 는 인증의 마지막 본 때(web_session · machine) 밖에서 바뀐 표다 - 거절의 「원장 변화 0」 을 잰다.
func businessChange(before, after map[string]string) []string {
	var out []string
	for _, tb := range changedTables(before, after) {
		if tb != "web_session" && tb != "machine" {
			out = append(out, tb)
		}
	}
	return out
}

// itemNotes 는 카드 id 에 걸린 판단의 FROM · WHERE 머리다(판단은 링크 표로 카드에 걸린다).
func itemNotes(id string) string {
	return "judgment j JOIN judgment_link jl ON jl.judgment_id = j.id WHERE jl.target_kind = 'item' AND jl.target_id = " + sqlLit(id)
}

// choiceNotes 는 그 카드의 고르기 노트 수다.
func (u uiEnv) choiceNotes(id string) string {
	return u.rawCell("SELECT count(*) FROM " + itemNotes(id) + " AND j.title LIKE '%소유자 선택:%'")
}

// TestUIWritesReachTheSameServices 는 웹 세션 + 같은 출처의 네 쓰기가 REST 와 같은 서비스에 닿는지 잰다: 고르기(판단 via=web · 작성자 =
// 그 계정 · 꼬리표), 담당자, 새 카드(서버가 지은 id · human-ask · 만든 계정), 핀(관리자) - 회원의 핀은 403 이다.
func TestUIWritesReachTheSameServices(t *testing.T) {
	u := newUIEnv(t)
	v := u.uiView(t, "h1")
	got := u.okBody(t, u.write(http.MethodPost, "/ui/act", uiChoose("h1", v, "A"), uiOpt(u.aliceWeb)...), "고르기")
	if after := got["view"].(map[string]any); after["chosen"] != "A" || after["acted"] != true {
		t.Fatalf("고르기 응답 view = %v", after)
	}
	if lb := u.rawCell("SELECT labels FROM item WHERE id = 'h1'"); lb != `["status:human-done"]` {
		t.Errorf("꼬리표 = %s", lb)
	}
	if who := u.rawCell("SELECT j.author || ' ' || j.via FROM " + itemNotes("h1") + " AND j.title LIKE '%소유자 선택: A%'"); who != "alice web" {
		t.Errorf("고르기 판단의 author · via = %q - alice web 이어야 한다(행위자는 주체, 표면은 화면)", who)
	}

	admWeb := u.webSession(u.adminID)
	as := u.okBody(t, u.write(http.MethodPost, "/ui/assign", map[string]any{"project": testProject, "id": "w1", "login": "bob"}, uiOpt(admWeb)...), "담당자")
	if as["after"] != "bob" || u.rawCell("SELECT assignee FROM item WHERE id = 'w1'") != "bob" {
		t.Errorf("담당자 응답 %v", as)
	}

	w := u.write(http.MethodPost, "/ui/add", map[string]any{"project": testProject, "title": "보드에서 맡김", "body": ""}, uiOpt(u.aliceWeb)...)
	if w.Code != http.StatusCreated {
		t.Fatalf("새 카드 = %d %s", w.Code, w.Body.String())
	}
	item := decodeBody(t, w)["item"].(map[string]any)
	id, _ := item["ID"].(string)
	if !strings.HasPrefix(id, "ask-") || service.ValidateItemID(id) != nil {
		t.Fatalf("새 카드 id = %q - 서버가 지은 ask- 꼴이고 항목 id 규칙을 지나야 한다", id)
	}
	if row := u.rawCell("SELECT labels || ' ' || created_by || ' ' || body FROM item WHERE id = " + sqlLit(id)); row != `["status:human-ask"] alice 보드에서 맡김` {
		t.Errorf("새 카드 행 = %q", row)
	}

	pv := u.okBody(t, u.write(http.MethodPost, "/ui/project-view", map[string]any{"project": uiOther, "axis": "pin"}, uiOpt(admWeb)...), "핀")
	if p := pv["project"].(map[string]any); p["id"] != uiOther || p["pinned"] != true || p["archived"] != false {
		t.Errorf("핀 응답 %v", pv)
	}
	if ev := u.eventPayload("web.project.view"); ev["axis"] != "pin" {
		t.Errorf("web.project.view = %v - 대시보드의 핀과 같은 사건이어야 한다", ev)
	}
	before := u.ledgerPrint()
	if w := u.write(http.MethodPost, "/ui/project-view", map[string]any{"project": uiOther, "axis": "archive"}, uiOpt(u.aliceWeb)...); w.Code != http.StatusForbidden || errorOf(t, w)["code"] != auth.CodeAdminOnly {
		t.Errorf("회원의 보관 = %d %s - 403 admin_only 여야 한다", w.Code, w.Body.String())
	}
	if w := u.write(http.MethodPost, "/ui/project-view", map[string]any{"project": uiOther, "axis": "flip"}, uiOpt(admWeb)...); w.Code != http.StatusBadRequest || errorOf(t, w)["code"] != "bad_axis" {
		t.Errorf("모르는 축 = %d %s", w.Code, w.Body.String())
	}
	if ch := businessChange(before, u.ledgerPrint()); len(ch) > 1 || (len(ch) == 1 && ch[0] != "idempotency") {
		t.Errorf("거절 뒤 바뀐 표 %v", ch)
	}
}

// TestUIWritesRefuseForeignOriginsAndBearers 는 네 쓰기 모두 다른 출처 · Origin 없음 · 다른 사이트 시작 · 기기 Bearer · 공용 Bearer ·
// 무인증을 거절하고 원장(업무 표 · 멱등 표)이 그대로인지 잰다. 같은 본문을 웹 세션 + 같은 출처로 보내면 선다(양성 대조, 마지막에).
func TestUIWritesRefuseForeignOriginsAndBearers(t *testing.T) {
	u := newUIEnv(t)
	admWeb := u.webSession(u.adminID)
	v := u.uiView(t, "h1")
	bodies := map[string]map[string]any{
		"/ui/act":          uiChoose("h1", v, "A"),
		"/ui/assign":       {"project": testProject, "id": "w1", "login": "bob"},
		"/ui/add":          {"project": testProject, "title": "t"},
		"/ui/project-view": {"project": uiOther, "axis": "pin"},
	}
	refusals := []struct {
		name   string
		opts   []reqOpt
		status int
		code   string
	}{
		{"다른 출처", []reqOpt{admWeb, withHeader("Origin", "http://evil.example")}, 403, "cross_site_write_refused"},
		{"Origin 없음", []reqOpt{admWeb}, 403, "cross_site_write_refused"},
		{"다른 사이트 시작", []reqOpt{admWeb, withHeader("Sec-Fetch-Site", "cross-site")}, 403, "cross_site_write_refused"},
		{"Origin 은 맞고 Sec-Fetch-Site 가 다른 사이트", []reqOpt{admWeb, screenOrigin(), withHeader("Sec-Fetch-Site", "same-site")}, 403, "cross_site_write_refused"},
		{"기기 Bearer", []reqOpt{u.adm, screenOrigin()}, 403, auth.CodeAccountScreenOnly},
		{"공용 Bearer", []reqOpt{bearer(sharedToken), screenOrigin()}, 403, auth.CodeAccountScreenOnly},
		{"웹 쿠키 위에 기기 Bearer", []reqOpt{admWeb, u.adm, screenOrigin()}, 403, auth.CodeAccountScreenOnly},
		{"무인증", []reqOpt{screenOrigin()}, 401, ""},
	}
	before := u.ledgerPrint()
	for path, body := range bodies {
		for _, c := range refusals {
			w := u.write(http.MethodPost, path, body, c.opts...)
			if w.Code != c.status || (c.code != "" && errorOf(t, w)["code"] != c.code) {
				t.Errorf("%s · %s = %d %s - 기대 %d %s", path, c.name, w.Code, clip(w.Body.String(), 200), c.status, c.code)
			}
		}
	}
	if ch := businessChange(before, u.ledgerPrint()); len(ch) != 0 {
		t.Fatalf("거절 뒤 바뀐 표 %v - 화면 문 앞의 거절이 원장에 닿았다", ch)
	}
	for path, body := range bodies {
		if w := u.write(http.MethodPost, path, body, uiOpt(admWeb)...); w.Code != http.StatusOK && w.Code != http.StatusCreated {
			t.Errorf("양성 대조 %s = %d %s - 같은 본문이 웹 세션 + 같은 출처로 서야 한다", path, w.Code, w.Body.String())
		}
	}
}

// TestUIConcurrentChooseOneWins 는 성공 기준을 화면 길로 잰다: 두 계정(담당자 · 관리자)의 웹 세션이 같은 결정 카드에 같은 표지로 다른
// 보기를 동시에 고르면 성공 1 · 409 1(already_chosen, current 에 이긴 보기) · 고르기 판단 1 이다. 여러 회, 매번 새 카드.
func TestUIConcurrentChooseOneWins(t *testing.T) {
	u := newUIEnv(t)
	admWeb := u.webSession(u.adminID)
	for i := range 8 {
		id := "race-" + itoa(i)
		u.card(t, id)
		v := u.uiView(t, id)
		var wg sync.WaitGroup
		res := make([]*httptest.ResponseRecorder, 2)
		for k, c := range []struct {
			who    reqOpt
			choice string
		}{{u.aliceWeb, "A"}, {admWeb, "B"}} {
			wg.Add(1)
			go func() {
				defer wg.Done()
				res[k] = u.write(http.MethodPost, "/ui/act", uiChoose(id, v, c.choice), uiOpt(c.who)...)
			}()
		}
		wg.Wait()
		codes := []int{res[0].Code, res[1].Code}
		slices.Sort(codes)
		if !slices.Equal(codes, []int{http.StatusOK, http.StatusConflict}) {
			t.Fatalf("%s: 상태 %v - 성공 1 · 409 1 이어야 한다: %s | %s", id, codes, res[0].Body.String(), res[1].Body.String())
		}
		won, lost := res[0], res[1]
		if won.Code != http.StatusOK {
			won, lost = lost, won
		}
		er := errorOf(t, lost)
		chosen := decodeBody(t, won)["view"].(map[string]any)["chosen"]
		cur, _ := er["current"].(map[string]any)
		if er["code"] != service.CodeAlreadyChosen || cur == nil || cur["chosen"] != chosen {
			t.Fatalf("%s: 진 쪽 = %v - already_chosen 과 이긴 보기(%v)의 current 여야 한다", id, er, chosen)
		}
		if n := u.choiceNotes(id); n != "1" {
			t.Fatalf("%s: 고르기 판단 %s 개 - 하나여야 한다", id, n)
		}
	}
}

// TestUIChooseOnEditedCardIsRefused 는 화면이 본 뒤 본문이 고쳐진 카드(rev 다름)의 고르기가 409 rev_mismatch(current 에 지금 rev)이고
// 원장이 그대로인지(멱등 표 포함 - 지금 표지를 싣는 409 는 안 남는다) 잰다. 남의 프로젝트 카드 좌표의 쓰기는 404 다.
func TestUIChooseOnEditedCardIsRefused(t *testing.T) {
	u := newUIEnv(t)
	v := u.uiView(t, "h1")
	body := actCardBody + "\n덧붙임"
	if err := u.st.Tx(t.Context(), func(x *store.Tx) error {
		_, err := x.AmendItem(testProject, "h1", store.AmendPatch{Body: &body, Reason: "고침"}, "")
		return err
	}); err != nil {
		t.Fatal(err)
	}
	before := u.ledgerPrint()
	w := u.write(http.MethodPost, "/ui/act", uiChoose("h1", v, "A"), uiOpt(u.aliceWeb)...)
	er := errorOf(t, w)
	cur, _ := er["current"].(map[string]any)
	if w.Code != http.StatusConflict || er["code"] != service.CodeRevMismatch || cur == nil || cur["rev"] == v["rev"] {
		t.Fatalf("고친 카드의 고르기 = %d %v - 409 rev_mismatch 와 지금 rev 의 current 여야 한다", w.Code, er)
	}
	if ch := businessChange(before, u.ledgerPrint()); len(ch) != 0 {
		t.Fatalf("rev 거절 뒤 바뀐 표 %v", ch)
	}

	// 남의 프로젝트 카드(op 의 o1)를 cp 좌표로 - 없는 카드다(404). 멱등 표 밖의 업무 표는 그대로다.
	before = u.ledgerPrint()
	for path, b := range map[string]map[string]any{
		"/ui/act":    {"project": testProject, "id": "o1", "action": "note", "text": "남의 카드"},
		"/ui/assign": {"project": testProject, "id": "o1", "login": "bob"},
	} {
		if w := u.write(http.MethodPost, path, b, uiOpt(u.webSession(u.adminID))...); w.Code != http.StatusNotFound {
			t.Errorf("%s 남의 프로젝트 카드 = %d %s - 404 여야 한다", path, w.Code, w.Body.String())
		}
	}
	if ch := businessChange(before, u.ledgerPrint()); len(ch) > 1 || (len(ch) == 1 && ch[0] != "idempotency") {
		t.Errorf("남의 카드 쓰기 뒤 바뀐 표 %v", ch)
	}
	if n := u.rawCell("SELECT count(*) FROM " + itemNotes("o1")); n != "0" {
		t.Errorf("남의 카드에 판단 %s 개", n)
	}
}

// TestUIReplayRechecksWithTheBodyID 는 화면 쓰기의 멱등이 REST 와 같은지 잰다: 같은 키 · 같은 본문은 재생(쓰기 0), 그 사이 카드를 잃은
// 주체의 같은 키는 재생 앞의 재인가가 **본문의 카드 id** 로 잰 403 이다. 사람 동작 · 새 카드의 기록은 원장 멱등 표에 남는다. 강등된
// 관리자의 핀 키도 재생 앞에서 403 이다.
func TestUIReplayRechecksWithTheBodyID(t *testing.T) {
	u := newUIEnv(t)
	v := u.uiView(t, "h1")
	key := withKey("ui-replay-1")
	b := uiChoose("h1", v, "A")
	persisted := u.rawCount("idempotency")
	first := u.do(http.MethodPost, "/ui/act", b, append(uiOpt(u.aliceWeb), key)...)
	if first.Code != http.StatusOK {
		t.Fatalf("첫 고르기 %d %s", first.Code, first.Body.String())
	}
	again := u.do(http.MethodPost, "/ui/act", b, append(uiOpt(u.aliceWeb), key)...)
	if again.Code != http.StatusOK || again.Header().Get("Idempotency-Replayed") != "true" || u.choiceNotes("h1") != "1" {
		t.Fatalf("같은 키 재시도 = %d 재생 %q 판단 %s", again.Code, again.Header().Get("Idempotency-Replayed"), u.choiceNotes("h1"))
	}
	if u.rawCount("idempotency") != persisted+1 {
		t.Errorf("화면 사람 동작의 멱등 기록이 원장에 안 남았다(%d → %d)", persisted, u.rawCount("idempotency"))
	}
	u.rawExec("UPDATE item SET assignee = 'bob' WHERE id = 'h1'")
	if w := u.do(http.MethodPost, "/ui/act", b, append(uiOpt(u.aliceWeb), key)...); w.Code != http.StatusForbidden {
		t.Errorf("카드를 잃은 뒤 같은 키 = %d %s - 재생 앞 재인가가 본문 id 로 잰 403 이어야 한다", w.Code, w.Body.String())
	}

	add := map[string]any{"project": testProject, "title": "한 번만"}
	k2 := withKey("ui-replay-2")
	w1 := u.do(http.MethodPost, "/ui/add", add, append(uiOpt(u.aliceWeb), k2)...)
	w2 := u.do(http.MethodPost, "/ui/add", add, append(uiOpt(u.aliceWeb), k2)...)
	if w1.Code != http.StatusCreated || w2.Body.String() != w1.Body.String() || u.rawCell("SELECT count(*) FROM item WHERE title = '한 번만'") != "1" {
		t.Errorf("새 카드 같은 키 = %d · %d, 카드 %s 장 - 같은 응답 · 한 장이어야 한다", w1.Code, w2.Code,
			u.rawCell("SELECT count(*) FROM item WHERE title = '한 번만'"))
	}
	// 새 카드의 기록도 원장 멱등 표에 남는다 - 메모리 표면 재기동 뒤의 같은 키가 서버가 새로 지은 id 로 카드를 하나 더 만든다.
	if u.rawCount("idempotency") != persisted+2 {
		t.Errorf("새 카드의 멱등 기록이 원장에 안 남았다(%d → %d)", persisted+1, u.rawCount("idempotency"))
	}

	// 핀 · 보관: 관리자였을 때 낸 키를 강등된 뒤 다시 보내면 재생 앞 재인가(관리자)가 403 이다 - 옛 응답을 그대로 내지 않는다.
	u.rawExec("UPDATE account SET role = 'admin' WHERE login = 'alice'")
	pin := map[string]any{"project": uiOther, "axis": "pin"}
	k3 := withKey("ui-replay-3")
	if w := u.do(http.MethodPost, "/ui/project-view", pin, append(uiOpt(u.aliceWeb), k3)...); w.Code != http.StatusOK {
		t.Fatalf("관리자 alice 의 핀 = %d %s", w.Code, w.Body.String())
	}
	u.rawExec("UPDATE account SET role = 'member' WHERE login = 'alice'")
	if w := u.do(http.MethodPost, "/ui/project-view", pin, append(uiOpt(u.aliceWeb), k3)...); w.Code != http.StatusForbidden || errorOf(t, w)["code"] != auth.CodeAdminOnly {
		t.Errorf("강등 뒤 같은 키 = %d %s - 재생 앞 재인가의 403 admin_only 여야 한다", w.Code, w.Body.String())
	}
}

// TestUIRoutesAreNoStore 는 등록된 /ui/ 라우트 전부(소스에서 훑는다 - 하나 빠지면 빨갛다)의 응답이 Cache-Control: no-store 인지 잰다.
// 성공 · 처리기 안의 거절 둘 다다.
func TestUIRoutesAreNoStore(t *testing.T) {
	u := newUIEnv(t)
	n := 0
	for route := range registeredRoutes(t) {
		method, path, _ := strings.Cut(route, " ")
		if !strings.HasPrefix(path, "/ui/") {
			continue
		}
		n++
		ok := path + "?project=" + testProject + "&id=h1"
		for _, target := range []string{ok, path} { // 질의 없는 쪽은 읽기의 400 · 쓰기의 본문 거절이다
			var w *httptest.ResponseRecorder
			if method == http.MethodGet {
				w = u.do(method, target, nil, u.aliceWeb)
			} else {
				w = u.write(method, path, map[string]any{"project": testProject, "id": "h1", "action": "note", "text": "x"}, uiOpt(u.aliceWeb)...)
			}
			if got := w.Header().Get("Cache-Control"); got != "no-store" {
				t.Errorf("%s %s = %d, Cache-Control %q - no-store 여야 한다", method, target, w.Code, got)
			}
		}
	}
	if n != 7 {
		t.Fatalf("/ui/ 라우트 %d 개 - 일곱(읽기 셋 · 쓰기 넷)이어야 한다", n)
	}
}
