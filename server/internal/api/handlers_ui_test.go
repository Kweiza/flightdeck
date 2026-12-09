package api

import (
	"encoding/json"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/kweiza/flightdeck/internal/board"
)

// 서버 보드의 화면 데이터(/ui/projects.json · /ui/board.json · /ui/item.json)를 실제 라우터(게이트 사슬 전부)로 잰다.

// uiEnv 는 계정 셋(관리자 · alice · bob)과 카드 다섯(대기 · 할 일 · 돌아간 것 · 진행 중 · 끝남), 다른 프로젝트의 카드 하나다.
type uiEnv struct {
	actEnv
	aliceWeb reqOpt
	adminID  string
	admSess  string
}

const uiOther = "op"

func newUIEnv(t *testing.T) uiEnv {
	t.Helper()
	a := newActEnv(t)
	u := uiEnv{actEnv: a, aliceWeb: a.webSession("alice"), adminID: a.rawCell("SELECT id FROM account WHERE login = 'admin'")}
	add := func(id, body string, labels []string, who reqOpt) {
		t.Helper()
		a.okBody(t, a.write(http.MethodPost, "/api/v1/items", map[string]any{
			"project": testProject, "id": id, "title": id + " 제목", "body": body, "labels": labels}, who), "항목 "+id)
	}
	add("w1", "기다리는 일", nil, a.alice)
	a.card(t, "h1") // 관리자가 만들고 alice 가 맡은 사람 차례 결정 카드
	add("h2", "돌아간 일", []string{"status:human-done"}, a.alice)
	add("r1", "도는 일", nil, a.adm)
	add("d1", "끝난 일", nil, a.adm)
	// 등록 단계 전에는 소유자 기기만 세션을 연다 - 작업 중 축은 관리자 기기(m-a)의 세션이다.
	admSess := a.openSessionWith("cc-adm", map[string]any{"machine_id": "m-a"}, a.adm)
	a.okBody(t, a.write(http.MethodPost, "/api/v1/items/r1/claim", map[string]any{"project": testProject, "session_id": admSess}, a.adm), "선점")
	if w := a.write(http.MethodPost, "/api/v1/sessions/"+admSess+"/signals", map[string]any{"kind": "prompt"}, a.adm); w.Code != http.StatusAccepted {
		t.Fatalf("신호 = %d: %s", w.Code, w.Body.String())
	}
	a.okBody(t, a.write(http.MethodPost, "/api/v1/items/d1/claim", map[string]any{"project": testProject, "session_id": admSess}, a.adm), "선점 d1")
	a.okBody(t, a.write(http.MethodPost, "/api/v1/items/d1/finish", map[string]any{"project": testProject, "session_id": admSess,
		"outcome": "done", "title": "닫음", "body": "닫는다. 기각한 것 없음, 안 한 것 없음"}, a.adm), "마무리 d1")
	// 다른 프로젝트의 카드 - 칸반 · 상세가 섞지 않아야 한다.
	a.okBody(t, a.write(http.MethodPost, "/api/v1/sessions", map[string]any{"project": uiOther, "project_path": a.repo, "machine_id": "m-a",
		"hostname": "host1", "worktree": a.repo, "cc_session_id": "cc-other", "label": "남"}, a.adm), "다른 프로젝트")
	a.okBody(t, a.write(http.MethodPost, "/api/v1/items", map[string]any{"project": uiOther, "id": "o1", "title": "남의 카드", "body": "남의 일"}, a.adm), "남의 카드")
	u.admSess = admSess
	return u
}

func (u uiEnv) board(t *testing.T, opts ...reqOpt) map[string]any {
	t.Helper()
	return u.okBody(t, u.do(http.MethodGet, "/ui/board.json?project="+testProject, nil, opts...), "board.json")
}

// cardsByID 는 칸반 카드를 id 로 편다.
func cardsByID(t *testing.T, v map[string]any) map[string]map[string]any {
	t.Helper()
	out := map[string]map[string]any{}
	for _, x := range v["cards"].([]any) {
		c := x.(map[string]any)
		out[c["id"].(string)] = c
	}
	return out
}

func personID(v any) string {
	if m, ok := v.(map[string]any); ok {
		s, _ := m["id"].(string)
		return s
	}
	return ""
}

func unfilledOf(c map[string]any) []string {
	var out []string
	for _, x := range c["people"].(map[string]any)["unfilled"].([]any) {
		out = append(out, x.(string))
	}
	return out
}

// TestUIBoardColumnsPeopleAndMyTurn 은 칸반 한 장의 열 · 표지 · 사람 축 · 「미확인」 · 결정 칩 · 내 차례를 웹 세션(alice)으로 잰다.
func TestUIBoardColumnsPeopleAndMyTurn(t *testing.T) {
	u := newUIEnv(t)
	v := u.board(t, u.aliceWeb)
	if v["project"] != testProject {
		t.Fatalf("project = %v", v["project"])
	}
	cards := cardsByID(t, v)
	want := map[string][2]string{"w1": {"waiting", ""}, "h1": {"owner", "todo"}, "h2": {"owner", "back"}, "r1": {"running", ""},
		"d1": {"done", ""}}
	if len(cards) != len(want) {
		t.Fatalf("카드 %d장, 기대 %d장: %v", len(cards), len(want), v["cards"])
	}
	for id, w := range want {
		c := cards[id]
		if c == nil {
			t.Fatalf("카드 %s 가 없다", id)
		}
		mark := c["mark"].(map[string]any)
		if c["column"] != w[0] || mark["column"] != w[0] || mark["rev"] == nil || c["project"] != testProject {
			t.Errorf("%s: 열 %v · 표지 %v · 프로젝트 %v, 기대 열 %s", id, c["column"], mark, c["project"], w[0])
		}
		if c["my_turn"] != w[1] {
			t.Errorf("%s: 내 차례 = %v, 기대 %q (보는 사람 alice)", id, c["my_turn"], w[1])
		}
	}
	counts := v["counts"].(map[string]any)
	if counts["waiting"] != 1.0 || counts["owner"] != 2.0 || counts["running"] != 1.0 || counts["done"] != 1.0 {
		t.Errorf("열 수 = %v", counts)
	}
	// 사람 축: 작성자는 쓰기 때의 인증 주체다(본문이 아니다).
	if got := personID(cards["w1"]["people"].(map[string]any)["author"]); got != "alice" {
		t.Errorf("w1 작성자 = %q, 기대 alice", got)
	}
	h1 := cards["h1"]["people"].(map[string]any)
	if personID(h1["assignee"]) != "alice" || personID(h1["author"]) == "" {
		t.Errorf("h1 사람 축 = %v", h1)
	}
	// 진행 중: 선점 세션의 계정 · 기기는 원장에서, 브랜치는 git 파생에서 - 이 시험 저장소는 git 이 아니라 브랜치가 「미확인」이다.
	w := cards["r1"]["people"].(map[string]any)["worker"].(map[string]any)
	if personID(w["account"]) != u.adminID || w["machine"] != "m-a" || w["signal_at"] == nil || w["dispatched"] == true {
		t.Errorf("r1 작업 중 = %v", w)
	}
	if un := unfilledOf(cards["r1"]); !slices.Equal(un, []string{"worker_branch"}) {
		t.Errorf("r1 못 채움 = %v, 기대 [worker_branch]", un)
	}
	if cards["d1"]["people"].(map[string]any)["worker"] != nil {
		t.Errorf("끝난 카드에 작업 중 축이 있다")
	}
	// 결정 카드: 질문 첫 줄이 요약이고 보기 둘이 펴진다.
	h1c := cards["h1"]
	d := h1c["decision"].(map[string]any)
	if h1c["summary"] != "무엇으로 할까?" || len(d["options"].([]any)) != 2 || len(h1c["choices"].([]any)) != 2 {
		t.Errorf("h1 결정 = 요약 %v · %v", h1c["summary"], d)
	}
	// 보는 사람: 웹 세션의 계정이다.
	if personID(v["viewer"].(map[string]any)["account"]) != "alice" {
		t.Errorf("viewer = %v", v["viewer"])
	}
	// 보는 사람이 바뀌면 내 차례도 바뀐다(bob 은 h1 담당도 h2 작성자도 아니다).
	for _, c := range cardsByID(t, u.board(t, u.bob)) {
		if c["my_turn"] != "" {
			t.Errorf("bob 에게 %s 가 내 차례(%v)다", c["id"], c["my_turn"])
		}
	}
	// 계정 없는 주체(전환 단계의 공용 토큰)는 사람으로 못 거르니 사람 차례 카드가 모두 그 묶음 그대로 내 차례다.
	shared := u.board(t, bearer(sharedToken))
	if acct := shared["viewer"].(map[string]any)["account"]; acct != nil {
		t.Errorf("공용 토큰의 보는 사람 계정 = %v, 기대 없음", acct)
	}
	sc := cardsByID(t, shared)
	if sc["h1"]["my_turn"] != "todo" || sc["h2"]["my_turn"] != "back" || sc["w1"]["my_turn"] != "" || sc["r1"]["my_turn"] != "" {
		t.Errorf("공용 토큰의 내 차례 = h1 %v · h2 %v · w1 %v · r1 %v", sc["h1"]["my_turn"], sc["h2"]["my_turn"], sc["w1"]["my_turn"], sc["r1"]["my_turn"])
	}
	// 채웠어야 하는 미확인을 /metrics 가 게이지로 낸다(작업 중 사용자 축마다 한 줄 - 0 인 축도 낸다). 렌더 수만큼 쌓지 않는다: 칸반을 몇 번
	// 그려도 지금 못 채운 수(진행 중 r1 의 브랜치 하나 - 시험 원장의 세션 워크트리는 git 이 아니다)다. 작성자 · 담당자는 이 계측의 축이 아니다.
	for i := 0; i < 2; i++ {
		u.board(t, u.aliceWeb)
		met := u.do(http.MethodGet, "/metrics", nil, u.adm).Body.String()
		for _, axis := range []string{"worker_account", "worker_machine", "worker_branch", "worker_age"} {
			if !strings.Contains(met, `flightdeck_board_people_unfilled{axis="`+axis+`"} `) {
				t.Errorf("/metrics 에 사람 축 %s 줄이 없다", axis)
			}
		}
		if strings.Contains(met, `axis="author"`) || !strings.Contains(met, `flightdeck_board_people_unfilled{axis="worker_branch"} 1`+"\n") ||
			!strings.Contains(met, "# TYPE flightdeck_board_people_unfilled gauge") {
			t.Errorf("%d번째: /metrics 의 못 채움이 진행 중 r1 의 브랜치 하나(게이지)가 아니다:\n%s", i+1, grepLines(met, "board_people"))
		}
	}
}

func grepLines(s, sub string) string {
	var out []string
	for _, l := range strings.Split(s, "\n") {
		if strings.Contains(l, sub) {
			out = append(out, l)
		}
	}
	return strings.Join(out, "\n")
}

// TestUIItemDetailRead 는 카드 상세의 표지(view) · 판단 전문 · 개정 이력 · 사람 축을 잰다.
func TestUIItemDetailRead(t *testing.T) {
	u := newUIEnv(t)
	u.okBody(t, u.write(http.MethodPost, "/api/v1/items/h1/amend", map[string]any{"project": testProject, "session_id": u.admSess,
		"title": "고친 제목", "reason": "제목을 다듬는다"}, u.adm), "고치기")
	v := u.okBody(t, u.do(http.MethodGet, "/ui/item.json?project="+testProject+"&id=h1", nil, u.aliceWeb), "item.json")
	view := v["view"].(map[string]any)
	for _, k := range []string{"rev", "column", "human_state", "turn", "acted", "chosen"} {
		if _, ok := view[k]; !ok {
			t.Errorf("view 에 2차 기대값 칸 %q 가 없다: %v", k, view)
		}
	}
	card := v["card"].(map[string]any)
	if view["column"] != "owner" || card["column"] != "owner" || card["mark"].(map[string]any)["rev"] != view["rev"] {
		t.Errorf("상세 표지 = %v, 카드 열 %v · 표지 %v", view, card["column"], card["mark"])
	}
	if card["my_turn"] != "todo" || personID(card["people"].(map[string]any)["assignee"]) != "alice" {
		t.Errorf("상세 사람 축 · 내 차례 = %v · %v", card["people"], card["my_turn"])
	}
	revs := v["revisions"].([]any)
	if len(revs) != 1 || personID(revs[0].(map[string]any)["author"]) != u.adminID || revs[0].(map[string]any)["Reason"] != "제목을 다듬는다" {
		t.Errorf("개정 이력 = %v", revs)
	}
	if v["item"].(map[string]any)["Body"] == "" {
		t.Errorf("상세에 본문이 없다")
	}
	d1 := u.okBody(t, u.do(http.MethodGet, "/ui/item.json?project="+testProject+"&id=d1", nil, u.aliceWeb), "item.json d1")
	js := d1["judgments"].([]any)
	if len(js) == 0 {
		t.Fatal("끝난 카드에 마무리 판단이 없다")
	}
	j := js[len(js)-1].(map[string]any)
	if j["Body"] == "" || personID(j["author"]) == "" || j["via"] == "" {
		t.Errorf("판단 전문 = %v", j)
	}
}

// TestUIReadScope 는 열람 범위다: 칸반 · 상세가 다른 프로젝트의 카드를 안 섞고, 무인증은 401(JSON), 질의가 모자라면 400, 없는 프로젝트는
// 404 다. 기기 Bearer 도 읽는다(REST 의 dashboard.json · items/{id} 가 이미 내는 정보다 - 쓰기만 화면 주체).
func TestUIReadScope(t *testing.T) {
	u := newUIEnv(t)
	u.withScreen() // 화면 문서(GET /)는 폴백(web)이 낸다 - 조립 서버처럼 같은 게이트 사슬 뒤에 끼운다
	for _, c := range u.board(t, u.aliceWeb)["cards"].([]any) {
		if c.(map[string]any)["id"] == "o1" {
			t.Fatal("cp 칸반에 다른 프로젝트의 카드가 섞였다")
		}
	}
	other := u.okBody(t, u.do(http.MethodGet, "/ui/board.json?project="+uiOther, nil, u.aliceWeb), "op 칸반")
	if ids := cardsByID(t, other); len(ids) != 1 || ids["o1"] == nil {
		t.Errorf("op 칸반 = %v", other["cards"])
	}
	if w := u.do(http.MethodGet, "/ui/item.json?project="+testProject+"&id=o1", nil, u.aliceWeb); w.Code != http.StatusNotFound {
		t.Errorf("cp 좌표로 남의 카드 = %d, 기대 404: %s", w.Code, w.Body.String())
	}
	u.okBody(t, u.do(http.MethodGet, "/ui/board.json?project="+testProject, nil, u.alice), "기기 Bearer 칸반")
	cases := []struct {
		name, path string
		opts       []reqOpt
		status     int
	}{
		{"무인증 칸반", "/ui/board.json?project=" + testProject, nil, http.StatusUnauthorized},
		{"무인증 상세", "/ui/item.json?project=" + testProject + "&id=h1", nil, http.StatusUnauthorized},
		{"무인증 프로젝트 목록", "/ui/projects.json", nil, http.StatusUnauthorized},
		{"틀린 쿠키", "/ui/board.json?project=" + testProject, []reqOpt{withCookie(SessionCookieName, "fds_nope")}, http.StatusUnauthorized},
		{"프로젝트 없음", "/ui/board.json", []reqOpt{u.aliceWeb}, http.StatusBadRequest},
		{"끝남 장 수가 정수가 아님", "/ui/board.json?project=" + testProject + "&done=x", []reqOpt{u.aliceWeb}, http.StatusBadRequest},
		{"카드 id 없음", "/ui/item.json?project=" + testProject, []reqOpt{u.aliceWeb}, http.StatusBadRequest},
		{"없는 프로젝트", "/ui/board.json?project=nope", []reqOpt{u.aliceWeb}, http.StatusNotFound},
		{"없는 카드", "/ui/item.json?project=" + testProject + "&id=nope", []reqOpt{u.aliceWeb}, http.StatusNotFound},
	}
	for _, c := range cases {
		w := u.do(http.MethodGet, c.path, nil, c.opts...)
		var body map[string]any
		if w.Code != c.status || json.Unmarshal(w.Body.Bytes(), &body) != nil || body["error"] == nil {
			t.Errorf("%s: %d %s - 기대 %d 의 JSON 오류", c.name, w.Code, clip(w.Body.String(), 200), c.status)
		}
	}
	// 화면 문서(GET /)는 무인증이면 보드가 아니라 로그인 폼이다(401 그대로).
	w := u.do(http.MethodGet, testMount+"/", nil, withHeader("Accept", "text/html"))
	if w.Code != http.StatusUnauthorized || strings.Contains(w.Body.String(), `"fd:pure:start";`) {
		t.Errorf("무인증 GET / = %d - 로그인 폼이어야 한다", w.Code)
	}
	w = u.do(http.MethodGet, testMount+"/", nil, u.aliceWeb)
	if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), `"fd:pure:start";`) {
		t.Errorf("웹 세션 GET / = %d - 보드여야 한다", w.Code)
	}
}

// TestUIReadsWriteNoBusinessRows 는 화면 데이터 읽기가 업무 표(항목 · 판단 · 선점 · 개정 · 사건 · 세션)를 안 바꾸는지, 응답에 자격증명
// 조각이 안 실리는지 잰다. 관측 표(ref_state · 변경집합 - 보드 파생의 기억)와 인증의 마지막 본 때는 읽기의 몫이라 뺀다.
func TestUIReadsWriteNoBusinessRows(t *testing.T) {
	u := newUIEnv(t)
	before := u.ledgerPrint()
	var bodies []string
	for _, p := range []string{"/ui/projects.json", "/ui/board.json?project=" + testProject + "&done=500",
		"/ui/item.json?project=" + testProject + "&id=" + url.QueryEscape("r1"), "/ui/item.json?project=" + testProject + "&id=d1"} {
		w := u.do(http.MethodGet, p, nil, u.aliceWeb)
		if w.Code != http.StatusOK {
			t.Fatalf("%s = %d: %s", p, w.Code, w.Body.String())
		}
		bodies = append(bodies, w.Body.String())
	}
	allowed := map[string]bool{"ref_state": true, "change_set": true, "web_session": true, "machine": true}
	for _, tb := range changedTables(before, u.ledgerPrint()) {
		if !allowed[tb] {
			t.Errorf("화면 데이터 읽기가 원장 표 %s 를 바꿨다", tb)
		}
	}
	secrets := []string{"token_hash", "id_hash", "password", "fdd_", "fds_", "fdt_", u.rawCell("SELECT token_prefix FROM machine WHERE id = 'm-a'")}
	for _, b := range bodies {
		for _, s := range secrets {
			if s != "" && strings.Contains(b, s) {
				t.Errorf("화면 데이터에 자격증명 조각 %q 가 실렸다", s)
			}
		}
	}
}

// TestUIProjectsHeader 는 머리의 프로젝트 목록(핀 먼저) · 보는 사람 · 계정 화면 링크를 잰다.
func TestUIProjectsHeader(t *testing.T) {
	u := newUIEnv(t)
	u.rawExec("UPDATE project SET pinned_at = " + sqlLit(time.Now().UTC().Format("2006-01-02T15:04:05.000000Z")) + " WHERE id = " + sqlLit(uiOther))
	v := u.okBody(t, u.do(http.MethodGet, "/ui/projects.json", nil, u.aliceWeb), "projects.json")
	var ids []string
	for _, p := range v["projects"].([]any) {
		ids = append(ids, p.(map[string]any)["id"].(string))
	}
	if len(ids) < 2 || ids[0] != uiOther || !slices.Contains(ids, testProject) {
		t.Errorf("프로젝트 순서 = %v - 핀이 먼저여야 한다", ids)
	}
	links := v["links"].(map[string]any)
	if personID(v["viewer"].(map[string]any)["account"]) != "alice" || links["device"] != true || links["admin"] != false {
		t.Errorf("보는 사람 · 링크 = %v · %v", v["viewer"], links)
	}
	// 화면이 주소 · 저장된 보기를 읽는 키 표는 board 의 닫힌 목록 그대로다(화면에 두 벌 두지 않는다 - 거르기 · 한 값 키 · 표 열 · 묶기).
	for k, want := range map[string][]string{"filter_keys": board.FilterKeys, "filter_single": board.FilterSingleKeys(),
		"view_columns": board.ViewColumnKeys, "view_groups": board.ViewGroupKeys} {
		var got []string
		for _, x := range v[k].([]any) {
			got = append(got, x.(string))
		}
		if !slices.Equal(got, want) || len(want) == 0 {
			t.Errorf("projects.json %s = %v, 서버 목록 %v", k, got, want)
		}
	}

	// 담당자 고르기의 보기: 켜진 계정만 · 로그인 순. 꺼진 계정은 빠진다(고를 수 없는 사람을 보이지 않는다 - 쓰기가 다시 잰다).
	logins := func(v map[string]any) []string {
		var out []string
		for _, a := range v["accounts"].([]any) {
			out = append(out, a.(map[string]any)["login"].(string))
		}
		return out
	}
	if got := logins(v); !slices.Equal(got, []string{"admin", "alice", "bob"}) {
		t.Errorf("accounts = %v - 켜진 계정 셋이 로그인 순이어야 한다", got)
	}
	u.rawExec("UPDATE account SET disabled_at = now() WHERE login = 'bob'")
	w := u.do(http.MethodGet, "/ui/projects.json", nil, u.aliceWeb)
	if got := logins(u.okBody(t, w, "projects.json 꺼진 뒤")); !slices.Equal(got, []string{"admin", "alice"}) {
		t.Errorf("꺼진 계정을 뺀 accounts = %v", got)
	}
	// 계정 칸은 보이는 이름뿐이다 - 자격증명 · 비밀 칸 이름이 바이트에 없다.
	for _, bad := range []string{"password", "hash", "token", "secret", "session"} {
		if strings.Contains(strings.ToLower(w.Body.String()), bad) {
			t.Errorf("projects.json 에 %q 가 있다: %s", bad, w.Body.String())
		}
	}
}
