package api

import (
	"fmt"
	"net/http"
	"net/http/httptest"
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

// TestUITransitionPrincipalsWrite 는 전환 단계 주체 - 공용 토큰 로그인 쿠키, 토큰도 계정도 없는 서버의 무인증 - 의 화면 사람 동작이
// 서는지 잰다: 판단은 via=web · 작성자 없음(누구인지 모른다)이다. 공용 쿠키는 결정 꼴 아닌 선택: 줄 카드의 고르기와 댓글을, 무인증
// 서버는 댓글을 낸다(계정이 없으면 사람 차례 카드를 만들 담당자가 없다 - no_assignee_account). 거절 시험의 양성 대조는 웹 세션 갈래만
// 재서, 전환 갈래가 화면 문에서 막혀도 초록이던 빈자리다.
func TestUITransitionPrincipalsWrite(t *testing.T) {
	const body = "고를 것\n선택: 예 | 아니오" // 질문 · 보기 묶음 없는 선택: 줄만
	add := func(t *testing.T, e *env, labels []string, who ...reqOpt) {
		t.Helper()
		e.okBody(t, e.write(http.MethodPost, "/api/v1/items", map[string]any{"project": testProject, "id": "c1", "title": "c1", "body": "고를 것",
			"labels": labels}, who...), "항목")
		e.rawExec("UPDATE item SET body = " + sqlLit(body) + " WHERE id = 'c1'") // 옛 꼴(결정 없는 선택: 줄)은 원장에 직접 둔다
	}
	note := map[string]any{"project": testProject, "id": "c1", "action": "note", "text": "전환 댓글"}
	notes := func(e *env) string {
		return e.rawCell("SELECT string_agg(coalesce(j.author, '<null>') || ' ' || j.via, ',' ORDER BY j.title) FROM " + itemNotes("c1"))
	}
	t.Run("공용 토큰 로그인 쿠키", func(t *testing.T) {
		u := newUIEnv(t)
		add(t, u.env, []string{"status:human"}, u.adm)
		who := uiOpt(withCookie(LoginCookieName, sharedToken))
		d := u.okBody(t, u.do(http.MethodGet, "/ui/item.json?project="+testProject+"&id=c1", nil, who...), "item.json")
		if card := d["card"].(map[string]any); card["decision"] != nil || fmt.Sprint(card["choices"]) != "[예 아니오]" {
			t.Fatalf("선택: 줄 카드의 decision · choices = %v · %v", card["decision"], card["choices"])
		}
		got := u.okBody(t, u.write(http.MethodPost, "/ui/act", uiChoose("c1", d["view"].(map[string]any), "예"), who...), "고르기")
		if after := got["view"].(map[string]any); after["chosen"] != "예" {
			t.Errorf("고르기 응답 view = %v", after)
		}
		u.okBody(t, u.write(http.MethodPost, "/ui/act", note, who...), "댓글")
		if got := notes(u.env); got != "<null> web,<null> web" {
			t.Errorf("고르기 · 댓글 판단의 author · via = %q - 둘 다 작성자 없음 · web 이어야 한다", got)
		}
	})
	t.Run("무인증 서버", func(t *testing.T) {
		e := newEnv(t, nil)
		e.openSessionWith("cc-open", nil)
		add(t, e, nil)
		e.okBody(t, e.write(http.MethodPost, "/ui/act", note, screenOrigin()), "댓글")
		if got := notes(e); got != "<null> web" {
			t.Errorf("댓글 판단의 author · via = %q - 작성자 없음 · web 이어야 한다", got)
		}
	})
}

// TestUIWritesRefuseForeignOriginsAndBearers 는 다섯 쓰기(부모 묶기 포함) 모두 다른 출처 · Origin 없음 · 다른 사이트 시작 · 기기 Bearer · 공용 Bearer ·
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
		"/ui/parent": {"project": testProject, "id": "h2", "parent": map[string]any{"item": "r1"}, "expected_parent": nil,
			"expected_rev": u.uiView(t, "h2")["rev"]},
	}
	refusals := []struct {
		name   string
		opts   []reqOpt
		status int
		code   string
	}{
		{"다른 출처", []reqOpt{admWeb, withHeader("Origin", "http://evil.example")}, 403, "cross_site_write_refused"},
		{"Origin 없음", []reqOpt{admWeb}, 403, "cross_site_write_refused"},
		{"같은 호스트 · 다른 스킴(Sec-Fetch-Site 없음)", []reqOpt{admWeb, withHeader("Origin", "https://example.com")}, 403, "cross_site_write_refused"},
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
// 보기를 동시에 고르면 200 chosen 1 · 200 conflict 1(이긴 보기를 지키고 엇갈림만 적음) · 고르기 판단 1 이다. 여러 회, 매번 새 카드.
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
		// 같은 차례의 두 고르기는 둘 다 200 이다 - 먼저 커밋된 쪽이 chosen, 뒤 쪽은 먼저 값을 지키는 conflict(엇갈림 기록만)다.
		if res[0].Code != http.StatusOK || res[1].Code != http.StatusOK {
			t.Fatalf("%s: 상태 %d · %d - 둘 다 200 이어야 한다: %s | %s", id, res[0].Code, res[1].Code, res[0].Body.String(), res[1].Body.String())
		}
		won, lost := decodeBody(t, res[0]), decodeBody(t, res[1])
		if won["outcome"] != service.OutcomeChosen {
			won, lost = lost, won
		}
		chosen := won["view"].(map[string]any)["chosen"]
		if won["outcome"] != service.OutcomeChosen || lost["outcome"] != service.OutcomeConflict ||
			lost["view"].(map[string]any)["chosen"] != chosen || lost["judgment"] != nil {
			t.Fatalf("%s: 결과 %v · %v - chosen 하나와 이긴 보기(%v)를 지킨 conflict 하나여야 한다", id, won["outcome"], lost["outcome"], chosen)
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
		"/ui/parent": {"project": testProject, "id": "o1", "parent": map[string]any{"item": "w1"}, "expected_parent": nil, "expected_rev": 1},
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

// TestUIRoutesAreNoStore 는 등록된 /ui/ 라우트 전부(소스에서 훑는다 - 하나 빠지면 빨갛다)와 보드 페이지의 응답 머리를 잰다. 처리기의 성공 ·
// 거절만이 아니라 처리기를 안 타는 응답(무인증 401 · 다른 출처 403 · 같은 키 재생)까지 no-store · nosniff 이고, 보드 페이지("/" - 200 과
// 로그인 폼 401)는 COOP · COEP 도 있다. 머리는 사슬 맨 앞(withScreenHeaders) 한 자리다.
func TestUIRoutesAreNoStore(t *testing.T) {
	u := newUIEnv(t)
	check := func(what string, w *httptest.ResponseRecorder, page bool) {
		t.Helper()
		want := map[string]string{"Cache-Control": "no-store", "X-Content-Type-Options": "nosniff"}
		if page {
			want["Cross-Origin-Opener-Policy"], want["Cross-Origin-Embedder-Policy"] = "same-origin", "require-corp"
		}
		for k, v := range want {
			if got := w.Header().Get(k); got != v {
				t.Errorf("%s = %d, %s %q - %q 여야 한다", what, w.Code, k, got, v)
			}
		}
	}
	note := map[string]any{"project": testProject, "id": "h1", "action": "note", "text": "x"}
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
				w = u.write(method, path, note, uiOpt(u.aliceWeb)...)
			}
			check(method+" "+target, w, false)
		}
		check(method+" "+path+" 무인증", u.do(method, ok, nil), false)
		if method == http.MethodPost {
			check(method+" "+path+" 다른 출처", u.write(method, path, note, u.aliceWeb, withHeader("Origin", "http://evil.example")), false)
		}
	}
	if n != 24 {
		t.Fatalf("/ui/ 라우트 %d 개 - 스물넷(읽기 열둘 · 쓰기 열둘)여야 한다", n)
	}
	key := withKey("ui-nostore-replay")
	u.do(http.MethodPost, uiActPath, note, append(uiOpt(u.aliceWeb), key)...)
	again := u.do(http.MethodPost, uiActPath, note, append(uiOpt(u.aliceWeb), key)...)
	if again.Header().Get("Idempotency-Replayed") != "true" {
		t.Fatalf("같은 키 재시도가 재생이 아니다: %d %s", again.Code, again.Body.String())
	}
	check("POST /ui/act 재생", again, false)
	check("GET / 무인증(로그인 폼)", u.do(http.MethodGet, testMount+"/", nil), true)
	if pv := ScreenHeaders("/dashboard"); pv != nil {
		t.Errorf("옛 대시보드에 보드 머리를 단다: %v", pv)
	}
}

// TestTxIdemSurvivesTheCommitGap 는 사람 동작(REST /act · 화면 /ui/act)과 보드의 새 카드(/ui/add)의 멱등 기록이 업무 쓰기와 **같은
// 트랜잭션**에 남는지 잰다. 미들웨어의 커밋 뒤 저장을 고장 내(그 틈에 재기동이 낀 것과 같다) 첫 처리를 내고, 메모리 표가 빈 새 서버에 같은
// 키를 보낸다 - 첫 응답 바이트가 재생되고 판단 · 카드는 하나다. 미들웨어가 저장하는 길로 돌리면(옛 판) 재기동 뒤 재시도가 하나 더 쓴다.
// 재생도 지금 관문 뒤다: 카드를 넘긴 뒤의 같은 키는 403 이다.
func TestTxIdemSurvivesTheCommitGap(t *testing.T) {
	u := newUIEnv(t)
	cases := []struct {
		name, path string
		body       map[string]any
		who        []reqOpt
		status     int
		count      string // 한 번만 남아야 하는 행 수
	}{
		{"REST 댓글", actPath("h1"), map[string]any{"project": testProject, "action": "note", "text": "틈 시험 REST"}, []reqOpt{u.alice},
			http.StatusOK, "SELECT count(*) FROM " + itemNotes("h1") + " AND j.body LIKE '%틈 시험 REST%'"},
		{"화면 댓글", uiActPath, map[string]any{"project": testProject, "id": "h1", "action": "note", "text": "틈 시험 화면"}, uiOpt(u.aliceWeb),
			http.StatusOK, "SELECT count(*) FROM " + itemNotes("h1") + " AND j.body LIKE '%틈 시험 화면%'"},
		{"화면 새 카드", uiAddPath, map[string]any{"project": testProject, "title": "틈 시험 카드"}, uiOpt(u.aliceWeb),
			http.StatusCreated, "SELECT count(*) FROM item WHERE title = '틈 시험 카드'"},
	}
	for i, c := range cases {
		key := withKey(fmt.Sprintf("ui-gap-%d", i))
		real := u.srv.idem.db
		u.srv.idem.db = faultyBacking{inner: real, put: errBrokenBacking}
		reached := false
		u.srv.idem.seam = func(p idemSeam) {
			if p == seamBeforePersist {
				reached = true
			}
		}
		first := u.do(http.MethodPost, c.path, c.body, append(c.who, key)...)
		u.srv.idem.seam = nil
		if first.Code != c.status || reached {
			t.Fatalf("[%s] 첫 처리 = %d (미들웨어 저장 자리에 닿음 %v) %s", c.name, first.Code, reached, first.Body.String())
		}
		u.restart()
		again := u.do(http.MethodPost, c.path, c.body, append(c.who, key)...)
		if again.Code != c.status || again.Header().Get("Idempotency-Replayed") != "true" || again.Body.String() != first.Body.String() {
			t.Fatalf("[%s] 재기동 뒤 같은 키 = %d replayed=%q\n처음 %s\n재생 %s", c.name, again.Code,
				again.Header().Get("Idempotency-Replayed"), first.Body.String(), again.Body.String())
		}
		if n := u.rawCell(c.count); n != "1" {
			t.Fatalf("[%s] 재기동 뒤 재시도가 %s 개를 남겼다 - 하나여야 한다", c.name, n)
		}
	}
	// 재생도 지금 관문 뒤다 - 고른 뒤 재기동하고 카드를 bob 에게 넘기면 alice 의 같은 키는 403 이고 원장 그대로다.
	ck := withKey("ui-gap-choose")
	b := uiChoose("h1", u.uiView(t, "h1"), "A")
	if w := u.do(http.MethodPost, uiActPath, b, append(uiOpt(u.aliceWeb), ck)...); w.Code != http.StatusOK {
		t.Fatalf("고르기 = %d %s", w.Code, w.Body.String())
	}
	u.restart()
	u.rawExec("UPDATE item SET assignee = 'bob' WHERE id = 'h1'")
	before := u.ledgerPrint()
	if w := u.do(http.MethodPost, uiActPath, b, append(uiOpt(u.aliceWeb), ck)...); w.Code != http.StatusForbidden {
		t.Errorf("카드를 넘긴 뒤 같은 키 = %d %s - 재생 앞 지금 관문의 403 이어야 한다", w.Code, w.Body.String())
	}
	if ch := businessChange(before, u.ledgerPrint()); len(ch) != 0 {
		t.Errorf("거절된 재생이 바꾼 표 %v", ch)
	}
}
