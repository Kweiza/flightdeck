package api

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/kweiza/flightdeck/internal/auth"
	"github.com/kweiza/flightdeck/internal/model"
)

// GET /api/v1/inbox?item= 의 전선 계약(service.Doorbell):
//   - item 이 없으면 옛 길 그대로 - 응답 바이트가 item 을 모르던 판과 같다(빈 · 찬 · legacy · 정렬 · []).
//   - item 이 빈 값 · 공백뿐 · 두 번이면 400 bad_item(생략과 같게 보지 않는다). 카드가 없으면 404 not_found.
//   - 원장 소유자 계정의 기기만 읽는다. 비소유자 기기는 카드 유무와 무관하게 같은 403 route_forbidden(카드 조회 전).
//   - 화면 쿠키는 REST 에서 안 통한다(401). 전환 단계 공용 토큰 · 허용된 무인증은 쿼리 machine 으로 지금 규칙.

func inboxPath(q url.Values) string { return "/api/v1/inbox?" + q.Encode() }

// coordOn 은 사람이 연 claude 세션을 열고(opts 의 주체로) 받는 곳을 적는다. 세션 id 를 낸다.
func (e *env) coordOn(t *testing.T, cc, machine, rel, sock string, opts ...reqOpt) string {
	t.Helper()
	sess := e.openSessionWith(cc, map[string]any{"harness": "claude", "machine_id": machine}, opts...)
	// 관측은 받는 곳 적기가 소켓과 함께 싣는다(세션 열기는 저장하지 않는다).
	body := map[string]any{"socket": sock, "mode": "default", "launch_observed": true, "attended": true, "launch_rel": rel}
	if w := e.write(http.MethodPut, "/api/v1/sessions/"+sess+"/inbox", body, opts...); w.Code != http.StatusOK {
		t.Fatalf("받는 곳 적기 %d %s", w.Code, w.Body.String())
	}
	return sess
}

func (e *env) cardIn(t *testing.T, project, id, dispatcher string) {
	t.Helper()
	if err := e.st.AddItem(context.Background(), model.Item{Project: project, ID: id, Title: "t", Body: "b", CreatedAt: time.Now(),
		Paths: []string{"x.go"}, DispatchedBy: dispatcher}); err != nil {
		t.Fatal(err)
	}
}

// withoutRequestID 는 오류 본문에서 요청마다 다른 request_id 를 뺀다.
func withoutRequestID(body string) string {
	return regexp.MustCompile(`"request_id":"[^"]*"`).ReplaceAllString(body, `"request_id":""`)
}

// item 없는 읽기의 응답 바이트는 옛 판과 같다: 칸 이름 · 순서 · 빈 배열 · 시각 꼴까지 손으로 지은 기대 바이트와 맞댄다.
func TestInboxWithoutItemKeepsTheOldBytes(t *testing.T) {
	e := newEnv(t, nil)
	q := url.Values{"project": {testProject}, "machine": {"m1"}}
	get := func(q url.Values) string {
		t.Helper()
		w := e.do(http.MethodGet, inboxPath(q), nil)
		if w.Code != http.StatusOK {
			t.Fatalf("GET %d %s", w.Code, w.Body.String())
		}
		return w.Body.String()
	}
	if got := get(q); got != `{"inbox":[],"legacy":[]}` { // 프로젝트가 없어도(빈 원장) 빈 배열 둘
		t.Fatalf("빈 응답 = %s", got)
	}
	b := e.coordOn(t, "cc-b", "m1", "", "/tmp/fd-test/b.sock")
	a := e.coordOn(t, "cc-a", "m1", "", "/tmp/fd-test/a.sock")
	e.cardIn(t, testProject, "card", a)
	entries, err := e.st.ListInbox(context.Background(), testProject, "m1")
	if err != nil || len(entries) != 2 {
		t.Fatalf("받는 곳 %v, %v", entries, err)
	}
	var want []string
	for _, x := range entries { // ListInbox 는 세션 id 순이다 - 응답도 그 순서여야 한다
		cc := map[string]string{a: "cc-a", b: "cc-b"}[x.SessionID]
		sock := map[string]string{a: "/tmp/fd-test/a.sock", b: "/tmp/fd-test/b.sock"}[x.SessionID]
		want = append(want, fmt.Sprintf(`{"session_id":%q,"cc_session_id":%q,"socket":%q,"mode":"default","seen_at":%q}`,
			x.SessionID, cc, sock, x.SeenAt.UTC().Format(model.StampLayout))) // 관측 세대는 저장 표기 그대로(6자리 고정)
	}
	if entries[0].SessionID != b || !(b < a) { // 먼저 연 b 가 앞 - 응답 순서는 세션 id 순(받는 곳을 적은 순서가 아니다)
		t.Fatalf("세션 id 순이 아니다: %v", entries)
	}
	full := `{"inbox":[` + strings.Join(want, ",") + `],"legacy":[]}`
	if got := get(q); got != full {
		t.Fatalf("찬 응답 =\n%s\n기대\n%s", got, full)
	}
	q.Add("legacy", "cc-b:"+e.repo)
	q.Add("legacy", "cc-a:"+e.repo+"/sub")
	q.Add("legacy", "cc-none:"+e.repo)
	if got, w := get(q), `{"inbox":[`+strings.Join(want, ",")+`],"legacy":["cc-a","cc-b"]}`; got != w {
		t.Fatalf("legacy 응답 =\n%s\n기대\n%s", got, w)
	}
	if got := get(q); strings.Contains(got, "route") {
		t.Fatalf("item 없는 응답에 route 가 섞였다: %s", got)
	}
}

// item 의 꼴 거절 · 없는 카드 · (project, item) 정확 일치 · 응답 꼴.
func TestInboxItemShapeAndNotFound(t *testing.T) {
	e := newEnv(t, nil)
	a := e.coordOn(t, "cc-a", "m1", "", "/tmp/fd-test/a.sock")
	e.cardIn(t, testProject, "card", a)
	before := e.ledgerPrint()
	for _, raw := range []string{"item=", "item=%20", "item=card&item=card"} {
		w := e.do(http.MethodGet, "/api/v1/inbox?project="+testProject+"&machine=m1&"+raw, nil)
		if w.Code != http.StatusBadRequest || errorOf(t, w)["code"] != "bad_item" {
			t.Fatalf("%s = %d %s, 400 bad_item 이어야 한다", raw, w.Code, w.Body.String())
		}
	}
	for _, item := range []string{"nope", "card ", "CARD"} {
		w := e.do(http.MethodGet, inboxPath(url.Values{"project": {testProject}, "machine": {"m1"}, "item": {item}}), nil)
		if w.Code != http.StatusNotFound || errorOf(t, w)["code"] != "not_found" {
			t.Fatalf("카드 %q = %d %s, 404 not_found 여야 한다", item, w.Code, w.Body.String())
		}
	}
	// 다른 프로젝트의 같은 이름 카드는 다른 카드다.
	w := e.do(http.MethodGet, inboxPath(url.Values{"project": {"other"}, "machine": {"m1"}, "item": {"card"}}), nil)
	if w.Code != http.StatusNotFound {
		t.Fatalf("다른 프로젝트의 같은 이름 = %d %s, 404 여야 한다", w.Code, w.Body.String())
	}
	w = e.do(http.MethodGet, inboxPath(url.Values{"project": {testProject}, "machine": {"m1"}, "item": {"card"}}), nil)
	if w.Code != http.StatusOK {
		t.Fatalf("GET %d %s", w.Code, w.Body.String())
	}
	var got struct {
		Inbox  []map[string]any `json:"inbox"`
		Legacy []string         `json:"legacy"`
		Route  struct {
			Project, Item, Attach string
			DeleteGeneration      *bool `json:"delete_generation"`
			Rungs                 []struct {
				Rung     int              `json:"rung"`
				Name     string           `json:"name"`
				Sessions []map[string]any `json:"sessions"`
			} `json:"rungs"`
		} `json:"route"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &got); err != nil {
		t.Fatal(err)
	}
	if got.Route.Project != testProject || got.Route.Item != "card" || got.Route.Attach != "none" || len(got.Route.Rungs) != 1 ||
		got.Route.Rungs[0].Rung != 1 || got.Route.Rungs[0].Name != "card" || len(got.Inbox) != 1 || got.Inbox[0]["session_id"] != a ||
		got.Legacy == nil {
		t.Fatalf("응답 = %s", w.Body.String())
	}
	// 세대 조건 지우기의 능력 표지: 보드는 이 표지가 있을 때만 죽은 주소를 지운다(옛 서버는 seen_at 을 버리고 소켓만으로 지운다).
	if got.Route.DeleteGeneration == nil || !*got.Route.DeleteGeneration {
		t.Fatalf("route 에 delete_generation: true 가 없다: %s", w.Body.String())
	}
	if seen, _ := got.Inbox[0]["seen_at"].(string); len(seen) != len(model.StampLayout) {
		t.Fatalf("seen_at %q 이 저장 표기(%s) 꼴이 아니다", seen, model.StampLayout)
	}
	if strings.Contains(w.Body.String(), `"degraded"`) {
		t.Fatalf("재료를 읽었는데 degraded 가 있다: %s", w.Body.String())
	}
	if ch := changedTables(before, e.ledgerPrint()); len(ch) != 0 {
		t.Fatalf("읽기가 원장을 바꿨다: %v", ch)
	}
	// 후보가 하나도 없는 카드는 확정된 빈 사다리다(rungs [] · inbox []).
	e.cardIn(t, testProject, "lonely", "")
	w = e.do(http.MethodGet, inboxPath(url.Values{"project": {testProject}, "machine": {"m-empty"}, "item": {"lonely"}}), nil)
	if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), `"inbox":[],"legacy":[],"route":{`) ||
		!strings.Contains(w.Body.String(), `"rungs":[]`) {
		t.Fatalf("빈 사다리 = %d %s", w.Code, w.Body.String())
	}
}

// accounts: 소유자의 두 기기는 각자 자기 기계의 사다리, 비소유자 기기는 카드 유무와 무관하게 같은 403, 화면 쿠키는 REST 에서 401.
func TestInboxItemOwnerDevicesOnly(t *testing.T) {
	e := newEnv(t, func(o *Options) { o.Token = sharedToken; o.AuthMode = auth.ModeAccounts })
	owner := e.bootstrapOn("admin").AccountID
	devA, devB := bearer(e.device("m-a", owner)), bearer(e.device("m-b", owner))
	sa := e.coordOn(t, "cc-a", "", "", "/tmp/fd-test/a.sock", devA)
	sb := e.coordOn(t, "cc-b", "", "", "/tmp/fd-test/b.sock", devB)
	e.cardIn(t, testProject, "card", sa)
	e.member("kim")
	kim := bearer(e.device("m-kim", "kim"))

	read := func(item string, opts ...reqOpt) (int, string) {
		w := e.do(http.MethodGet, inboxPath(url.Values{"project": {testProject}, "item": {item}, "machine": {"m-a"}}), nil, opts...)
		return w.Code, w.Body.String()
	}
	for dev, want := range map[*reqOpt]string{&devA: `"rung":1,"name":"card","sessions":[{"session_id":"` + sa,
		&devB: `"rung":3,"name":"project","sessions":[{"session_id":"` + sb} {
		code, body := read("card", *dev)
		if code != http.StatusOK || !strings.Contains(body, want) || strings.Count(body, `"session_id"`) != 2 { // inbox 하나 + 칸 하나
			t.Fatalf("소유자 기기 = %d %s, %s 만 있어야 한다", code, body, want)
		}
	}
	cookie := e.webSession(owner)
	before := e.ledgerPrint()
	c1, b1 := read("card", kim)
	c2, b2 := read("nope", kim)
	if c1 != http.StatusForbidden || !strings.Contains(b1, `"code":"route_forbidden"`) || c2 != c1 ||
		withoutRequestID(b1) != withoutRequestID(b2) || strings.Contains(b1, "card") {
		t.Fatalf("비소유자 기기: 있는 카드 %d %s / 없는 카드 %d %s - 같은 403 이어야 한다", c1, b1, c2, b2)
	}
	if c, b := read("card", cookie); c != http.StatusUnauthorized {
		t.Fatalf("화면 쿠키 = %d %s, REST 는 401 이어야 한다", c, b)
	}
	if ch := changedTables(before, e.ledgerPrint()); len(ch) != 0 {
		t.Fatalf("거절이 원장을 바꿨다: %v", ch)
	}
}

// 전환 단계: 공용 토큰 · 허용된 무인증은 쿼리 machine 으로 지금 규칙이다(없으면 400).
func TestInboxItemTransitionPrincipals(t *testing.T) {
	for name, tune := range map[string]func(*Options){"공용 토큰": func(o *Options) { o.Token = sharedToken }, "무인증": nil} {
		t.Run(name, func(t *testing.T) {
			e := newEnv(t, tune)
			var opts []reqOpt
			if tune != nil {
				opts = append(opts, bearer(sharedToken))
			}
			s := e.coordOn(t, "cc-a", "m1", "", "/tmp/fd-test/a.sock", opts...)
			e.cardIn(t, testProject, "card", s)
			w := e.do(http.MethodGet, inboxPath(url.Values{"project": {testProject}, "item": {"card"}}), nil, opts...)
			if w.Code != http.StatusBadRequest {
				t.Fatalf("machine 없음 = %d %s, 400 이어야 한다", w.Code, w.Body.String())
			}
			w = e.do(http.MethodGet, inboxPath(url.Values{"project": {testProject}, "item": {"card"}, "machine": {"m1"}}), nil, opts...)
			if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), `"rung":1,"name":"card"`) {
				t.Fatalf("쿼리 machine = %d %s", w.Code, w.Body.String())
			}
		})
	}
}

// 해석 못 한 쿼리는 어느 키든 400 bad_query 다 - r.URL.Query() 처럼 깨진 쌍을 버리면 item 만 깨진 요청이 route 없는 옛 200 이 된다.
// 카드별 길은 project 를 다듬지 않는다(`P ` 의 카드는 P 의 카드가 아니다) - 앞뒤 공백 · 두 번은 400 bad_project. item 없는 옛 길의
// project 는 지금처럼 다듬는다.
func TestInboxItemRefusesUnparsedQueryAndUntrimmedProject(t *testing.T) {
	e := newEnv(t, nil)
	a := e.coordOn(t, "cc-a", "m1", "", "/tmp/fd-test/a.sock")
	e.cardIn(t, testProject, "card", a)
	before := e.ledgerPrint()
	for _, raw := range []string{
		"project=" + testProject + "&machine=m1&item=%zz",
		"project=" + testProject + "&machine=%zz&item=card",
		"project=" + testProject + "&machine=m1&legacy=%zz",
		"project=" + testProject + "&machine=m1&legacy=%zz&nothing=1", // item 없는 요청도 해석이 되어야 옛 길이다
		"project=" + testProject + ";machine=m1&item=card",
	} {
		w := e.do(http.MethodGet, "/api/v1/inbox?"+raw, nil)
		if w.Code != http.StatusBadRequest || errorOf(t, w)["code"] != "bad_query" || strings.Contains(w.Body.String(), `"route"`) {
			t.Fatalf("%s = %d %s, 400 bad_query 여야 한다", raw, w.Code, w.Body.String())
		}
	}
	for _, q := range []url.Values{
		{"project": {testProject + " "}, "machine": {"m1"}, "item": {"card"}},
		{"project": {" " + testProject}, "machine": {"m1"}, "item": {"card"}},
		{"project": {testProject, testProject}, "machine": {"m1"}, "item": {"card"}},
	} {
		w := e.do(http.MethodGet, inboxPath(q), nil)
		if w.Code != http.StatusBadRequest || errorOf(t, w)["code"] != "bad_project" {
			t.Fatalf("%v = %d %s, 400 bad_project 여야 한다", q, w.Code, w.Body.String())
		}
	}
	w := e.do(http.MethodGet, inboxPath(url.Values{"project": {testProject + " "}, "machine": {"m1"}}), nil)
	if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), `"session_id":"`+a) {
		t.Fatalf("item 없는 옛 길은 project 를 다듬는다: %d %s", w.Code, w.Body.String())
	}
	if ch := changedTables(before, e.ledgerPrint()); len(ch) != 0 {
		t.Fatalf("거절이 원장을 바꿨다: %v", ch)
	}
}

// 후보가 상한을 넘으면 500 too_many_candidates(코드 있는 읽기 실패)이지 빈 사다리 200 이 아니다.
func TestInboxItemTooManyCandidates(t *testing.T) {
	e := newEnv(t, nil)
	a := e.coordOn(t, "cc-a", "m1", "", "/tmp/fd-test/a.sock")
	e.cardIn(t, testProject, "card", a)
	at := "'2026-01-01T00:00:00.000000Z'"
	e.rawExec(`INSERT INTO session(id, project, machine_id, worktree, cc_session_id, state, opened_at, harness, attended)
		SELECT 'n-' || lpad(g::text, 4, '0'), ` + sqlLit(testProject) + `, 'm1', '/w/n' || g, 'cc-n' || g, 'active', ` + at + `, 'claude', true
		  FROM generate_series(1, 256) g`)
	e.rawExec(`INSERT INTO session_inbox(session_id, machine_id, socket, mode, seen_at)
		SELECT id, 'm1', '/s/' || id, 'default', ` + at + ` FROM session WHERE id LIKE 'n-%'`)
	w := e.do(http.MethodGet, inboxPath(url.Values{"project": {testProject}, "machine": {"m1"}, "item": {"card"}}), nil)
	if w.Code != http.StatusInternalServerError || errorOf(t, w)["code"] != "too_many_candidates" {
		t.Fatalf("상한 넘은 후보 = %d %s, 500 too_many_candidates 여야 한다", w.Code, w.Body.String())
	}
}

// 전환 단계의 회원 기기는 item 없는 읽기와 같은 규칙(토큰의 기계)으로 카드별 사다리를 읽는다 - 공용 토큰보다 좁아지지 않는다.
func TestInboxItemTransitionMemberDevice(t *testing.T) {
	e := newEnv(t, func(o *Options) { o.Token = sharedToken })
	e.member("kim")
	kim := bearer(e.device("m-kim", "kim"))
	// 회원 기기는 등록 단계 전에 세션을 못 연다 - 그 기계의 세션은 공용 토큰으로 연다(전환 단계의 다른 클라이언트).
	s := e.coordOn(t, "cc-k", "m-kim", "", "/tmp/fd-test/k.sock", bearer(sharedToken))
	e.cardIn(t, testProject, "card", s)
	w := e.do(http.MethodGet, inboxPath(url.Values{"project": {testProject}, "item": {"card"}, "machine": {"m-other"}}), nil, kim)
	if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), `"rung":1,"name":"card","sessions":[{"session_id":"`+s) {
		t.Fatalf("전환 단계 회원 기기 = %d %s, 토큰의 기계 사다리 200 이어야 한다", w.Code, w.Body.String())
	}
}
