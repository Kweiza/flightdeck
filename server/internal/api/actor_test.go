package api

import (
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"sort"
	"strings"
	"testing"

	"github.com/kweiza/flightdeck/internal/auth"
	"github.com/kweiza/flightdeck/internal/web"
)

// 행위자는 토큰에서 - 쓰기의 「누가」는 인증 관문이 ctx 에 실은 주체 하나에서 오고, 요청 본문 · 쿼리의 자칭 이름(actor ·
// machine_id · hostname · machine)은 자기 신고로만 남아 주체를 덮지 못한다. 전환 단계(FD_TOKEN)의 지금 배포는 그대로 쓰인다.

// withScreen 은 이 서버에 화면(web.New)을 폴백으로 끼운다 - 조립 서버(cmd/fd 의 buildHandler)처럼 화면 쓰기도 같은 게이트 사슬을
// 탄다. 사슬을 다시 짓는다(routes 가 Fallback 을 그때 읽는다).
func (e *env) withScreen() {
	e.t.Helper()
	e.srv.opt.Fallback = web.New(e.svc, web.WithLogger(slog.New(slog.NewTextHandler(io.Discard, nil))))
	e.h = e.srv.handler()
}

// cellOrNull 은 칸 하나를 읽는다. NULL 은 "<null>" 이다. q 가 **정확히 한 행**을 내지 않으면 시험을 멈춘다 - 스칼라 부분 질의는 행이
// 없을 때도 NULL 이라, 행 수를 안 재면 「행이 안 생겼다」 가 「칸이 NULL 이다」 와 같은 "<null>" 로 보여 저장을 건너뛴 구현이 NULL
// 단정을 통과한다.
func (e *env) cellOrNull(q string) string {
	e.t.Helper()
	if n := e.rawCell("SELECT count(*) FROM (" + q + ") AS one_row"); n != "1" {
		e.t.Fatalf("%s: 행이 %s개다 - 정확히 1개여야 칸을 읽는다", q, n)
	}
	return e.rawCell("SELECT coalesce((" + q + "), '<null>')")
}

// TestWritesTakeTheActorFromTheDeviceToken 은 기기 토큰으로 온 쓰기 다섯(세션 열기 · 항목 · 판단 · 개정 · 선점 회수)이 행위자 칸을
// 그 토큰의 계정 · 기기로 채우고, 본문이 적은 다른 기기 · 이름이 그것을 못 덮는지 잰다.
func TestWritesTakeTheActorFromTheDeviceToken(t *testing.T) {
	e := newEnv(t, func(o *Options) { o.Token = sharedToken })
	owner := e.bootstrapOn("admin").AccountID // 등록 단계 전에는 소유자 계정의 기기만 세션을 연다
	kim := bearer(e.device("m-kim", owner))

	// ① 세션 열기: 본문의 machine_id · hostname 은 자칭이다. 기기는 토큰의 것, 이름은 기기 행의 것이다.
	w := e.write(http.MethodPost, "/api/v1/sessions", map[string]any{
		"project": testProject, "project_path": e.repo, "machine_id": "m-forged", "hostname": "forged-host",
		"worktree": e.repo, "cc_session_id": "cc-kim",
	}, kim)
	if w.Code != http.StatusCreated {
		t.Fatalf("세션 열기 %d %s", w.Code, w.Body.String())
	}
	sess := decodeBody(t, w)["session"].(map[string]any)["ID"].(string)
	if got := e.cellOrNull("SELECT machine_id FROM session WHERE id = '" + sess + "'"); got != "m-kim" {
		t.Errorf("세션의 기기가 %q 다 - 본문의 m-forged 가 아니라 토큰의 m-kim 이어야 한다", got)
	}
	if got := e.cellOrNull("SELECT account_id FROM session WHERE id = '" + sess + "'"); got != owner {
		t.Errorf("session.account_id 가 %q 다 - 토큰의 계정이어야 한다", got)
	}
	if n := e.rawCell("SELECT count(*) FROM machine WHERE id = 'm-forged'"); n != "0" {
		t.Errorf("본문이 적은 기기 m-forged 의 행이 생겼다(%s행)", n)
	}
	if got := e.cellOrNull("SELECT hostname FROM machine WHERE id = 'm-kim'"); got != "m-kim" {
		t.Errorf("기기 행의 이름이 %q 로 바뀌었다 - 이름은 기기 행이 정본이다", got)
	}
	var opened map[string]any
	if err := json.Unmarshal([]byte(e.rawCell(
		"SELECT payload FROM event WHERE kind = 'session.open' ORDER BY id DESC LIMIT 1")), &opened); err != nil {
		t.Fatal(err)
	}
	if opened["machine"] != "m-kim" || opened["claimed_machine"] != "m-forged" {
		t.Errorf("session.open payload %v - machine 은 토큰의 기기, 자칭은 claimed_machine 이어야 한다", opened)
	}

	// ② 세션 찾기: 쿼리의 machine 도 자칭이다 - 남의 기기 이름을 적어도 토큰의 기기로 찾는다.
	if w := e.do(http.MethodGet, "/api/v1/sessions?machine=m-forged&worktree="+e.repo+"&cc=cc-kim", nil, kim); w.Code != http.StatusOK {
		t.Errorf("자칭 machine 쿼리로 자기 세션을 못 찾았다 %d %s", w.Code, w.Body.String())
	}

	// ③ 항목 · ④ 판단 · ⑤ 개정.
	e.okBody(t, e.write(http.MethodPost, "/api/v1/items", map[string]any{
		"project": testProject, "session_id": sess, "id": "act-1", "title": "t", "body": "b",
	}, kim), "항목")
	if got := e.cellOrNull("SELECT created_by FROM item WHERE id = 'act-1'"); got != owner {
		t.Errorf("item.created_by 가 %q 다", got)
	}
	if got := e.cellOrNull("SELECT created_session FROM item WHERE id = 'act-1'"); got != sess {
		t.Errorf("item.created_session 이 %q 다 - 만든 세션 %q 여야 한다", got, sess)
	}
	if w := e.write(http.MethodPost, "/api/v1/judgments", map[string]any{
		"project": testProject, "session_id": sess, "kind": "decision", "title": "act", "body": "행위자 칸",
		"item_id": "act-1",
	}, kim); w.Code != http.StatusCreated && w.Code != http.StatusOK {
		t.Fatalf("판단 %d %s", w.Code, w.Body.String())
	}
	if got := e.cellOrNull("SELECT author || ' ' || via FROM judgment WHERE title = 'act'"); got != owner+" session" {
		t.Errorf("judgment.author · via 가 %q 다 - 소유자 session 이어야 한다", got)
	}
	e.okBody(t, e.write(http.MethodPost, "/api/v1/items/act-1/amend", map[string]any{
		"project": testProject, "session_id": sess, "title": "고친 제목", "reason": "오타",
	}, kim), "개정")
	if got := e.cellOrNull("SELECT author FROM item_revision WHERE item_id = 'act-1'"); got != owner {
		t.Errorf("item_revision.author 가 %q 다", got)
	}

	// ⑥ 선점 회수: 본문 actor 가 남의 계정 꼴이어도 행위자는 주체다. 판단 본문 · 이벤트 모두.
	e.okBody(t, e.write(http.MethodPost, "/api/v1/items/act-1/claim",
		map[string]any{"project": testProject, "session_id": sess}, kim), "선점")
	e.okBody(t, e.write(http.MethodPost, "/api/v1/items/act-1/claim/release", map[string]any{
		"project": testProject, "actor": "account:admin", "reason": "시험 회수",
	}, kim), "회수")
	body := e.rawCell("SELECT body FROM judgment WHERE title = '선점 회수: act-1'")
	for _, want := range []string{"행위자: account:" + owner + " machine:m-kim.", "자기 신고: account:admin"} {
		if !strings.Contains(body, want) {
			t.Errorf("회수 판단 본문에 %q 가 없다:\n%s", want, body)
		}
	}
	if got := e.cellOrNull("SELECT author || ' ' || via FROM judgment WHERE title = '선점 회수: act-1'"); got != owner+" cli" {
		t.Errorf("회수 판단의 author · via 가 %q 다 - 소유자 cli 여야 한다", got)
	}
	var ev map[string]any
	if err := json.Unmarshal([]byte(e.rawCell(
		"SELECT payload FROM event WHERE kind = 'claim.reclaim' ORDER BY id DESC LIMIT 1")), &ev); err != nil {
		t.Fatal(err)
	}
	if ev["actor"] != "account:"+owner+" machine:m-kim" || ev["claimed_actor"] != "account:admin" {
		t.Errorf("claim.reclaim payload %v - actor 는 주체, 본문은 claimed_actor 여야 한다", ev)
	}
}

// TestTransitionSharedTokenWritesKeepTheirShape 는 기존 배포 비파괴다: 기본 단계(transition)에서 FD_TOKEN 으로 붙은 쓰기는
// 지금처럼 본문의 기기 · 이름으로 세션을 열고(그 배포에서는 그것이 기기를 아는 유일한 길이다), 계정이 없는 주체라 계정 칸은
// 비고, 판단의 via 는 지금 규칙(세션 · [fdboard] · cli) 그대로다.
func TestTransitionSharedTokenWritesKeepTheirShape(t *testing.T) {
	e := newEnv(t, func(o *Options) { o.Token = sharedToken })
	shared := bearer(sharedToken)
	w := e.write(http.MethodPost, "/api/v1/sessions", map[string]any{
		"project": testProject, "project_path": e.repo, "machine_id": "m1", "hostname": "host1",
		"worktree": e.repo, "cc_session_id": "cc-shared",
	}, shared)
	if w.Code != http.StatusCreated {
		t.Fatalf("공용 토큰의 세션 열기 %d %s", w.Code, w.Body.String())
	}
	sess := decodeBody(t, w)["session"].(map[string]any)["ID"].(string)
	if got := e.cellOrNull("SELECT machine_id || ' ' || coalesce(account_id, '<null>') FROM session WHERE id = '" + sess + "'"); got != "m1 <null>" {
		t.Errorf("공용 토큰 세션의 기기 · 계정이 %q 다 - 본문 기기 m1 · 계정 NULL 이어야 한다", got)
	}
	if got := e.cellOrNull("SELECT hostname FROM machine WHERE id = 'm1'"); got != "host1" {
		t.Errorf("공용 토큰의 기기 행 이름이 %q 다", got)
	}
	if w := e.do(http.MethodGet, "/api/v1/sessions?machine=m1&worktree="+e.repo+"&cc=cc-shared", nil, shared); w.Code != http.StatusOK {
		t.Errorf("공용 토큰이 machine 쿼리로 세션을 못 찾았다 %d %s", w.Code, w.Body.String())
	}
	e.okBody(t, e.write(http.MethodPost, "/api/v1/items", map[string]any{
		"project": testProject, "session_id": sess, "id": "sh-1", "title": "t", "body": "b",
	}, shared), "항목")
	if got := e.cellOrNull("SELECT created_by FROM item WHERE id = 'sh-1'"); got != "<null>" {
		t.Errorf("공용 토큰 항목의 created_by 가 %q 다 - 계정이 없는 주체라 NULL 이어야 한다", got)
	}
	for _, c := range []struct{ title, session, via string }{
		{"with-session", sess, "session"},
		{"[fdboard] 소유자 선택: A", "", "web"},
		{"plain", "", "cli"},
	} {
		req := map[string]any{"project": testProject, "kind": "decision", "title": c.title, "body": "b", "item_id": "sh-1"}
		if c.session != "" {
			req["session_id"] = c.session
		}
		if w := e.write(http.MethodPost, "/api/v1/judgments", req, shared); w.Code != http.StatusCreated && w.Code != http.StatusOK {
			t.Fatalf("판단(%s) %d %s", c.title, w.Code, w.Body.String())
		}
		if got := e.cellOrNull("SELECT coalesce(author, '<null>') || ' ' || via FROM judgment WHERE title = '" + c.title + "'"); got != "<null> "+c.via {
			t.Errorf("판단 %q 의 author · via 가 %q 다 - NULL %s 여야 한다", c.title, got, c.via)
		}
	}
}

// sideEffectGETs 는 GET 인데 원장에 쓰는 경로다(키는 registeredRoutes 의 꼴 - /api/v1 을 벗긴 것). 게이트 감사는 이것도 쓰기로
// 본다. 늘리려면 그 쓰기를 재는 단정을 TestEveryWriteRouteSitsBehindTheGate 에 함께 낸다.
var sideEffectGETs = map[string]string{
	"GET /items/next": "추천 평가(pick_eval)를 남긴다(service.pickRecommend 의 RecordPickEval)",
}

// unmatched 는 응답이 「그런 라우트가 없다」(api 의 no_route 또는 화면의 notFound)인가다. 게이트 감사의 양성 대조가 이것으로
// 등록된 라우트에 닿았는지를 가른다.
func unmatched(w *httptest.ResponseRecorder) bool {
	if w.Code != http.StatusNotFound {
		return false
	}
	b := w.Body.String()
	return strings.Contains(b, `"no_route"`) || strings.Contains(b, "그런 경로가 없다")
}

// screenOrigin 은 화면 쓰기의 출처 대조(withScreenWrite)를 지나는 머리다 - httptest 의 요청 호스트가 example.com 이다.
func screenOrigin() reqOpt { return withHeader("Origin", "http://example.com") }

// screenWriteRoutes 는 등록된 화면 쓰기(/actions/* · /ui/* 의 쓰기 - internal/api 의 계정 화면 · 서버 보드와 internal/web 의 표시 축 폼)를
// 전부 모은다. 판정은 **등록된 그대로의 경로**로 한다 - /api/v1 을 벗긴 라우트 키로 재면 REST 의 같은 꼬리(POST /api/v1/projects/{id}/subprojects)가
// 갈래 관리 화면 주소(/projects/{key}/subprojects)로 보인다.
func screenWriteRoutes(t *testing.T) []string {
	t.Helper()
	seen := map[string]bool{}
	for _, dir := range []string{apiSourceDir(t), webSourceDir(t)} {
		for _, site := range routeSitesIn(t, dir) {
			if JudgeScreenWrite(site.method, site.path).Screen {
				seen[site.method+" "+site.path] = true
			}
		}
	}
	out := make([]string, 0, len(seen))
	for route := range seen {
		out = append(out, route)
	}
	sort.Strings(out)
	return out
}

// TestScreenWritesRefuseDeviceBearers 는 화면 쓰기 전부가 브라우저 주체만 받는지 잰다(auth.JudgeScreenWriter 한 판정): 관리자 계정의
// 기기 토큰이 출처 머리를 지어 실어도 403 account_screen_only 이고 원장이 그대로다. 출처 대조는 브라우저 밖의 요청을 못 거른다 -
// 지어 낸 Origin 이 그대로 맞기 때문이다. 같은 경로를 화면 세션이 내면 그 거절이 아니다(양성 대조, 도달은 게이트 감사가 잰다).
func TestScreenWritesRefuseDeviceBearers(t *testing.T) {
	e := newEnv(t, func(o *Options) { o.Token = sharedToken; o.AuthMode = auth.ModeAccounts })
	e.withScreen()
	admin := e.bootstrapOn("admin")
	dev := bearer(e.device("m-admin", admin.AccountID))
	e.openSessionWith("cc-admin", nil, dev) // 프로젝트를 등록한다 - 표시 축 쓰기가 받을 대상이다
	routes := screenWriteRoutes(t)
	if len(routes) != 23 {
		t.Fatalf("화면 쓰기 %d 개: %v - 등록 훑기가 무너졌거나 화면 쓰기가 늘었다(늘었으면 이 수를 고쳐라)", len(routes), routes)
	}
	// 리뷰가 짚은 자리(/actions/project-view)는 받으면 실제로 쓰는 폼이다 - 거절이 「폼이 틀렸다」 에 가려지지 않게.
	form := url.Values{"project": {testProject}, "id": {testProject}, "axis": {"pin:" + testProject}, "item": {"x"}, "reason": {"r"}, "confirm": {"1"}}.Encode()
	send := func(route string, cred reqOpt) *httptest.ResponseRecorder {
		method, path, _ := strings.Cut(route, " ")
		return e.write(method, path, form, withHeader("Content-Type", "application/x-www-form-urlencoded"), cred, screenOrigin())
	}
	before := e.rawCount("event")
	for _, route := range routes {
		if w := send(route, dev); w.Code != http.StatusForbidden || !strings.Contains(w.Body.String(), auth.CodeAccountScreenOnly) {
			t.Errorf("관리자 기기 토큰의 %s 가 %d 다 - 403 %s 여야 한다: %s", route, w.Code, auth.CodeAccountScreenOnly, strings.TrimSpace(w.Body.String()))
		}
	}
	if after := e.rawCount("event"); after != before {
		t.Errorf("기기 토큰의 화면 쓰기 뒤 이벤트 %d → %d - 거절이 원장에 닿았다", before, after)
	}
	// 양성 대조: 같은 요청을 화면 세션이 내면 화면 전용 거절이 아니다.
	web := e.webSession(admin.AccountID)
	for _, route := range routes {
		if w := send(route, web); strings.Contains(w.Body.String(), auth.CodeAccountScreenOnly) {
			t.Errorf("화면 세션의 %s 가 화면 전용 거절이다(%d) - 판정이 브라우저 주체를 막는다", route, w.Code)
		}
	}
}

// TestScreenWritesRefuseSharedBearer 는 전환 단계의 공용 토큰(FD_TOKEN)을 Authorization 머리로 실은 화면 쓰기가 전부 403
// account_screen_only 이고 원장(업무 표 · 멱등 표)이 그대로인지 잰다 - 공용 토큰은 로그인 쿠키로도 머리로도 같은 KindShared 라, 종류만
// 보는 판정은 머리로 온 자동화를 화면 사람 동작(via=web)으로 받았다(auth.Principal.Bearer). 같은 값을 로그인 쿠키로 실은 화면 주체는
// 그 거절이 아니다(옛 동작 - 양성 대조).
func TestScreenWritesRefuseSharedBearer(t *testing.T) {
	e := newEnv(t, func(o *Options) { o.Token = sharedToken })
	e.withScreen()
	shared := bearer(sharedToken)
	e.openSessionWith("cc-shared", nil, shared)
	routes := screenWriteRoutes(t)
	if len(routes) != 23 {
		t.Fatalf("화면 쓰기 %d 개: %v", len(routes), routes)
	}
	form := url.Values{"project": {testProject}, "id": {testProject}, "axis": {"pin:" + testProject}, "item": {"x"}, "reason": {"r"}, "confirm": {"1"}}.Encode()
	send := func(route string, cred reqOpt) *httptest.ResponseRecorder {
		method, path, _ := strings.Cut(route, " ")
		return e.write(method, path, form, withHeader("Content-Type", "application/x-www-form-urlencoded"), cred, screenOrigin())
	}
	before := e.ledgerPrint()
	for _, route := range routes {
		if w := send(route, shared); w.Code != http.StatusForbidden || !strings.Contains(w.Body.String(), auth.CodeAccountScreenOnly) {
			t.Errorf("공용 토큰 Bearer 의 %s 가 %d 다 - 403 %s 여야 한다: %s", route, w.Code, auth.CodeAccountScreenOnly, strings.TrimSpace(w.Body.String()))
		}
	}
	if ch := changedTables(before, e.ledgerPrint()); len(ch) != 0 {
		t.Errorf("공용 토큰 Bearer 의 화면 쓰기 뒤 바뀐 표 %v - 거절이 원장에 닿았다", ch)
	}
	cookie := withCookie(LoginCookieName, sharedToken)
	for _, route := range routes {
		if w := send(route, cookie); strings.Contains(w.Body.String(), auth.CodeAccountScreenOnly) {
			t.Errorf("공용 토큰 로그인 쿠키의 %s 가 화면 전용 거절이다(%d) - 쿠키로 온 전환 주체는 옛 동작대로 받아야 한다", route, w.Code)
		}
	}
}

// TestEveryWriteRouteSitsBehindTheGate 는 경로 감사다: 등록된 쓰기 전부(REST 의 GET · HEAD 밖, 원장에 쓰는 GET, 화면의 POST)가
// 주체 없이는 401 이고, **같은 경로가 주체를 들면 등록된 라우트에 닿는다**(그런 라우트가 없다는 404 가 아니다). 앞 단정만으로는
// 아무것도 증명하지 못한다 - 게이트가 mux 전체를 감싸서 등록 안 된 경로도 주체 없이는 401 이다(아래 대조가 그것을 잰다).
// 면제는 세션 이전 경로(JudgePreSessionPath) 둘뿐이다. 인증을 지난 요청이 저장한 행위자 값은 TestWritesTakeTheActorFromTheDeviceToken
// (REST) · TestScreenWritesRecordThePrincipal(화면)이 잰다. 개수를 따로 찍고 고정한다(줄면 등록 훑기가 무너진 것이다).
func TestEveryWriteRouteSitsBehindTheGate(t *testing.T) {
	e := newEnv(t, func(o *Options) { o.Token = sharedToken; o.AuthMode = auth.ModeAccounts })
	e.withScreen()
	admin := e.bootstrapOn("admin")
	dev := bearer(e.device("m-audit", admin.AccountID))
	// 화면 쓰기(/actions/* · /ui/*)는 브라우저 주체만 받는다(auth.JudgeScreenWriter) - 그 경로는 관리자의 화면 세션으로 든다. 갈래는
	// 출처 대조가 보는 판정(JudgeScreenWrite) 그대로다 - 접두를 여기 따로 적으면 새 화면 접두가 기기 토큰의 403 에 가려진다.
	web := e.webSession(admin.AccountID)
	credFor := func(path string) reqOpt {
		if JudgeScreenWrite(http.MethodPost, path).Screen {
			return web
		}
		return dev
	}

	// 대조: 등록 안 된 경로도 주체 없이는 401 이다 - 401 은 등록을 증명하지 않는다. 주체를 들면 「그런 라우트가 없다」 다.
	for _, path := range []string{"/api/v1/no-such-route", "/actions/no-such-action"} {
		if w := e.write(http.MethodPost, path, map[string]any{}); w.Code != http.StatusUnauthorized {
			t.Fatalf("등록 안 된 %s 가 주체 없이 %d 다 - 이 감사의 전제(게이트가 mux 전체를 감싼다)가 바뀌었다", path, w.Code)
		}
		if w := e.write(http.MethodPost, path, map[string]any{}, credFor(path), screenOrigin()); !unmatched(w) {
			t.Fatalf("등록 안 된 %s 가 주체를 들고 %d 다 - 양성 대조가 「없는 라우트」를 못 가른다: %s", path, w.Code, w.Body.String())
		}
	}

	type target struct{ route, method, path string }
	var targets []target
	rest, sideGETs, screen, exempt := 0, 0, 0, 0
	for route, site := range registeredRoutes(t) {
		method, _, _ := strings.Cut(route, " ")
		if method == http.MethodGet || method == http.MethodHead {
			if _, ok := sideEffectGETs[route]; !ok {
				continue
			}
			sideGETs++
		} else {
			if JudgePreSessionPath(site.path) {
				exempt++
				continue
			}
			rest++
		}
		targets = append(targets, target{route, method, site.path})
	}
	for route, site := range routesIn(t, webSourceDir(t)) {
		method, _, _ := strings.Cut(route, " ")
		if method == http.MethodGet || method == http.MethodHead {
			continue
		}
		screen++
		targets = append(targets, target{"화면 " + route, method, site.path})
	}
	for k := range sideEffectGETs {
		if _, ok := registeredRoutes(t)[k]; !ok {
			t.Errorf("원장에 쓰는 GET 표의 %s 가 등록돼 있지 않다 - 지워진 라우트면 표에서도 지워라", k)
		}
	}

	for _, tg := range targets {
		concrete := strings.NewReplacer("{id}", "x", "{name}", "x", "{key}", "x", "{sha}", "x").Replace(tg.path)
		if strings.ContainsAny(concrete, "{}") {
			t.Fatalf("%s 의 경로 자리를 못 채웠다 - 감사 시험의 치환표에 그 이름을 더해라", tg.route)
		}
		if w := e.write(tg.method, concrete, map[string]any{}, screenOrigin()); w.Code != http.StatusUnauthorized {
			t.Errorf("%s 가 주체 없이 %d 다 - 게이트 뒤가 아니다", tg.route, w.Code)
		}
		if w := e.write(tg.method, concrete, map[string]any{}, credFor(concrete), screenOrigin()); w.Code == http.StatusUnauthorized || unmatched(w) {
			t.Errorf("%s 가 주체를 들고 %d 다 - 등록된 라우트에 안 닿았다(경로 · 메서드가 등록과 어긋났다): %s",
				tg.route, w.Code, strings.TrimSpace(w.Body.String()))
		}
	}
	t.Logf("감사한 쓰기 %d개: REST %d · 원장에 쓰는 GET %d · 화면 %d · 세션 이전 면제 %d", len(targets), rest, sideGETs, screen, exempt)
	// 면제 여덟: 화면 로그인 · 로그아웃, 기기 코드 흐름의 둘(코드 내기 · 교환 - 아직 토큰이 없는 기기가 부른다), 초대 가입 · 암호
	// 정하기의 두 꼴씩(경로에 토큰 - 갱신 전에 그린 폼, 숨은 칸에 토큰 - 탑재 안의 한 마디 경로. 링크의 토큰이 자격증명이다 - 아직
	// 세션이 없는 사람이 부른다, JudgePreSessionPath).
	// 화면(web 라우터)의 쓰기는 관리 화면의 표시 축 폼 하나다 - 서버 보드의 쓰기(/ui/*)는 api 라우트라 REST 쪽에 센다.
	if rest < 26 || sideGETs != 1 || screen != 1 || exempt != 8 {
		t.Fatalf("REST %d · GET %d · 화면 %d · 면제 %d - 등록 훑기가 무너졌거나 면제가 늘었다", rest, sideGETs, screen, exempt)
	}

	// 원장에 쓰는 GET 은 정말 쓴다(표가 거짓이 아니다): 주체를 든 추천 한 번이 pick_eval 을 한 행 늘린다.
	// 그래서 그 라우트는 표에 있어야 한다 - 표에서 빠지면 위 감사가 그 쓰기를 안 잰다.
	if _, ok := sideEffectGETs["GET /items/next"]; !ok {
		t.Errorf("pick_eval 을 쓰는 GET /items/next 가 원장에 쓰는 GET 표에 없다 - 게이트 감사 밖으로 빠졌다")
	}
	sess := e.openSessionWith("cc-audit", nil, dev)
	before := e.rawCount("pick_eval")
	if w := e.do(http.MethodGet, "/api/v1/items/next?project="+testProject+"&session_id="+sess, nil, dev); w.Code != http.StatusOK {
		t.Fatalf("추천 %d %s", w.Code, w.Body.String())
	}
	if after := e.rawCount("pick_eval"); after != before+1 {
		t.Errorf("GET /items/next 뒤 pick_eval 이 %d → %d 다 - 원장에 쓰는 GET 표가 낡았다", before, after)
	}
}

// TestAccountsModeWritesLeaveNoActorNull 은 계정 단계(FD_AUTH=accounts)의 쓰기가 행위자 칸을 하나도 안 비우는지 잰다 - 증분 047 이 그
// 단계의 원장을 NOT NULL 로 잠그므로, 여기서 빈 칸을 남기는 쓰기 길이 있으면 잠근 원장에서 그 쓰기가 선다. 쓰기 길: 세션 열기 · 항목 ·
// 세션 있는 판단 · 세션 없는 판단 · 개정 · 선점 · 선점 회수(서버가 쓰는 판단). 표마다 행이 있는지(없는 행과 NULL 인 행을 가른다)와 빈 칸
// 수를 함께 본다.
func TestAccountsModeWritesLeaveNoActorNull(t *testing.T) {
	e := newEnv(t, func(o *Options) { o.Token = sharedToken; o.AuthMode = auth.ModeAccounts })
	owner := e.bootstrapOn("admin").AccountID
	dev := bearer(e.device("m-owner", owner))
	w := e.write(http.MethodPost, "/api/v1/sessions", map[string]any{
		"project": testProject, "project_path": e.repo, "machine_id": "m-owner", "hostname": "h",
		"worktree": e.repo, "cc_session_id": "cc-acc",
	}, dev)
	if w.Code != http.StatusCreated {
		t.Fatalf("세션 열기 %d %s", w.Code, w.Body.String())
	}
	sess := decodeBody(t, w)["session"].(map[string]any)["ID"].(string)
	e.okBody(t, e.write(http.MethodPost, "/api/v1/items", map[string]any{
		"project": testProject, "session_id": sess, "id": "acc-1", "title": "t", "body": "b",
	}, dev), "항목")
	for _, req := range []map[string]any{
		{"project": testProject, "session_id": sess, "kind": "decision", "title": "with-session", "body": "b", "item_id": "acc-1"},
		{"project": testProject, "kind": "decision", "title": "[fdboard] 세션 없음", "body": "b", "item_id": "acc-1"},
	} {
		if w := e.write(http.MethodPost, "/api/v1/judgments", req, dev); w.Code != http.StatusCreated && w.Code != http.StatusOK {
			t.Fatalf("판단 %v: %d %s", req["title"], w.Code, w.Body.String())
		}
	}
	e.okBody(t, e.write(http.MethodPost, "/api/v1/items/acc-1/amend", map[string]any{
		"project": testProject, "session_id": sess, "title": "고친 제목", "reason": "오타",
	}, dev), "개정")
	e.okBody(t, e.write(http.MethodPost, "/api/v1/items/acc-1/claim",
		map[string]any{"project": testProject, "session_id": sess}, dev), "선점")
	e.okBody(t, e.write(http.MethodPost, "/api/v1/items/acc-1/claim/release", map[string]any{
		"project": testProject, "reason": "시험 회수",
	}, dev), "회수")

	for _, c := range []struct{ table, column string }{
		{"machine", "account_id"}, {"session", "account_id"}, {"item", "created_by"},
		{"judgment", "author"}, {"judgment", "via"}, {"item_revision", "author"},
	} {
		rows := e.rawCell("SELECT count(*) FROM " + c.table)
		empty := e.rawCell("SELECT count(*) FROM " + c.table + " WHERE " + c.column + " IS NULL")
		if rows == "0" || empty != "0" {
			t.Errorf("%s.%s: 행 %s개 가운데 빈 칸 %s개 - 계정 단계 쓰기는 행이 있고 빈 칸이 0 이어야 한다", c.table, c.column, rows, empty)
		}
	}
	if n := e.rawCell("SELECT count(*) FROM judgment"); n != "3" {
		t.Errorf("판단이 %s개다 - 둘 + 회수 판단 하나여야 한다", n)
	}
}
