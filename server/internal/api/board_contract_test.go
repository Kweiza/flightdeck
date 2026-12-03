package api

import (
	"net/http"
	"net/url"
	"strings"
	"testing"

	"github.com/kweiza/flightdeck/internal/auth"
)

// TestBoardReadsTheseFields 는 칸반 보드(board/board.py)가 읽는 응답 꼴을 잠근다.
//
// 보드는 이 저장소의 REST 소비자인데 파이썬이라 Go 컴파일러가 안 본다. 실제로 두 번 깨졌다:
// 세션 view 의 Claims 가 {ItemID} 객체에서 id 문자열로 바뀌자 보드가 AttributeError 로 502 를 냈고,
// 선점된 항목이 dashboard.json 의 open_items 에서 빠지자 진행 중 열이 비었다. 여기 적힌 키를
// 바꾸거나 지우면 이 시험이 빨개진다. 그때 board.py 의 같은 이름을 함께 고쳐라.
func TestBoardReadsTheseFields(t *testing.T) {
	e := newEnv(t, nil)
	sess := e.openSession("cc-board")
	// 사람 차례에는 담당자가 있어야 한다(V3) - 계정 없는 주체(보드의 공용 토큰 · 무인증)의 기본 담당자는 소유자 계정이다.
	e.rawExec("INSERT INTO account(id, login, display_name, role, created_at) VALUES (" +
		sqlLit("owner", "owner", "owner", "admin", "2026-01-01T00:00:00.000000Z") + ")")
	e.addItemIn(t, testProject, sess, "bd-open", map[string]any{"labels": []string{"status:owner"}})
	e.addItemIn(t, testProject, sess, "bd-claimed", nil)
	e.addItemIn(t, testProject, sess, "bd-closed", nil)

	has := func(what string, m map[string]any, keys ...string) {
		t.Helper()
		for _, k := range keys {
			if _, ok := m[k]; !ok {
				t.Fatalf("%s 에 보드가 읽는 키 %q 가 없다: %v", what, k, m)
			}
		}
	}
	obj := func(what string, v any) map[string]any {
		t.Helper()
		m, ok := v.(map[string]any)
		if !ok {
			t.Fatalf("%s 가 객체가 아니다: %#v", what, v)
		}
		return m
	}
	list := func(what string, v any) []any {
		t.Helper()
		l, ok := v.([]any)
		if !ok {
			t.Fatalf("%s 가 목록이 아니다: %#v", what, v)
		}
		return l
	}

	// 선점: 보드의 claimed_ids 는 sessions[].view.Claims 의 원소가 id 문자열이거나 {ItemID, ReleasedAt} 이길 바란다.
	e.okBody(t, e.write(http.MethodPost, "/api/v1/items/bd-claimed/claim", map[string]any{
		"project": testProject, "session_id": sess,
	}), "선점")
	finishOne := func(id string) {
		t.Helper()
		e.okBody(t, e.write(http.MethodPost, "/api/v1/items/"+id+"/claim", map[string]any{
			"project": testProject, "session_id": sess,
		}), "선점("+id+")")
		e.okBody(t, e.write(http.MethodPost, "/api/v1/items/"+id+"/finish", map[string]any{
			"project": testProject, "session_id": sess, "outcome": "done", "title": "닫음",
			"body": "닫는다. 기각한 것 없음, 안 한 것 없음",
		}), "마무리("+id+")")
	}
	finishOne("bd-closed")

	dash := e.okBody(t, e.do(http.MethodGet, "/api/v1/dashboard.json?project="+testProject, nil), "dashboard.json")
	has("dashboard.json", dash, "at", "open_items", "open_marks", "sessions")
	// 끌어 옮기기의 표지(board.py 의 mark_of_view · board_of): open_marks[항목 id] 의 rev · column.
	has("open_marks[bd-open]", obj("open_marks[bd-open]", obj("open_marks", dash["open_marks"])["bd-open"]), "rev", "column")
	var openIDs []string
	for _, x := range list("open_items", dash["open_items"]) {
		it := obj("open_items[]", x)
		has("open_items[]", it, "ID", "Title", "Body", "Labels", "State", "CreatedAt")
		openIDs = append(openIDs, it["ID"].(string))
	}
	if len(openIDs) == 0 {
		t.Fatalf("open_items 가 비었다: bd-open 이 있어야 한다")
	}
	claimed := map[string]bool{}
	for _, x := range list("sessions", dash["sessions"]) {
		view := obj("sessions[].view", obj("sessions[]", x)["view"])
		cl, _ := view["Claims"].([]any)
		for _, c := range cl {
			switch v := c.(type) {
			case string:
				claimed[v] = true
			case map[string]any:
				if id, _ := v["ItemID"].(string); id != "" && v["ReleasedAt"] == nil {
					claimed[id] = true
				}
			default:
				t.Fatalf("Claims 원소가 문자열도 {ItemID} 도 아니다: %#v, board.py claimed_ids 를 함께 고쳐라", c)
			}
		}
	}
	if !claimed["bd-claimed"] {
		t.Fatalf("sessions[].view.Claims 에서 bd-claimed 선점을 못 읽었다: %v", dash["sessions"])
	}

	// 소유자 동작: 세션 없는 판단 노트([fdboard]) · 꼬리표 바꾸기.
	w := e.write(http.MethodPost, "/api/v1/judgments", map[string]any{
		"project": testProject, "kind": "decision", "item_id": "bd-open",
		"title": "[fdboard] 소유자 선택: A", "body": "소유자 선택: A",
	})
	if w.Code != http.StatusCreated && w.Code != http.StatusOK {
		t.Fatalf("보드의 세션 없는 판단 노트가 %d 다: %s", w.Code, w.Body.String())
	}
	e.okBody(t, e.write(http.MethodPost, "/api/v1/items/bd-open/label", map[string]any{
		"project": testProject, "add": []string{"status:owner-done"}, "rm": []string{"status:owner"},
	}), "꼬리표")

	detail := e.okBody(t, e.do(http.MethodGet, "/api/v1/items/bd-open?project="+testProject, nil), "items/{id}")
	item := obj("item", detail["item"])
	has("item", item, "ID", "Title", "Body", "Labels", "State", "CreatedAt")
	if labels := list("item.Labels", item["Labels"]); len(labels) != 1 || labels[0] != "status:human-done" {
		t.Fatalf("꼬리표가 %v 다: 옛 보드의 「선택」(owner 빼기 + owner-done 더하기)은 새 이름 status:human-done 하나여야 한다", labels)
	}
	js := list("judgments", detail["judgments"])
	if len(js) == 0 {
		t.Fatal("items/{id} 의 judgments 에 보드 노트가 없다")
	}
	j := obj("judgments[]", js[0])
	has("judgments[]", j, "Title", "Body", "At", "Links")
	link := obj("judgments[].Links[]", list("Links", j["Links"])[0])
	has("judgments[].Links[]", link, "TargetKind", "TargetID")

	// 상세의 표지(board.py 의 item_card · 화면의 seenTurn): view 의 여섯 칸. 옛 길의 고르기 노트도 고른 보기로 읽히고 그 차례를 닫는다.
	view := obj("view", detail["view"])
	has("view", view, "rev", "column", "human_state", "turn", "acted", "chosen")
	if view["chosen"] != "A" || view["acted"] != true {
		t.Fatalf("view = %v: 옛 길의 고르기(제목 · 본문)가 고른 보기 A 이고 이 차례를 닫아야 한다", view)
	}
	// 사람 동작(board.py 의 act_server): 응답의 unchanged · view, 낡은 표지 409 의 error.code · message · current.
	acted := e.okBody(t, e.write(http.MethodPost, "/api/v1/items/bd-open/act", map[string]any{
		"project": testProject, "action": "note", "text": "보드 댓글"}), "act")
	has("act", acted, "unchanged", "view", "item", "judgment")
	stale := e.write(http.MethodPost, "/api/v1/items/bd-open/act", map[string]any{
		"project": testProject, "action": "move", "to": "running", "expected_rev": 99, "expected_column": view["column"]})
	if stale.Code != http.StatusConflict {
		t.Fatalf("낡은 표지의 옮기기가 %d 다: %s", stale.Code, stale.Body.String())
	}
	er := errorOf(t, stale)
	has("act 409 error", er, "code", "message", "current")
	has("act 409 current", obj("current", er["current"]), "rev", "column", "human_state", "turn", "acted", "chosen")

	found := e.okBody(t, e.do(http.MethodGet, "/api/v1/judgments?q=fdboard&limit=200&project="+testProject, nil), "judgments?q")
	if len(list("judgments?q", found["judgments"])) == 0 {
		t.Fatal("judgments?q=fdboard 가 보드 노트를 못 찾았다(/api/inbox 가 이 낱말로 찾는다)")
	}

	closed := e.okBody(t, e.do(http.MethodGet, "/api/v1/items?project="+testProject+"&state=closed&limit=30", nil), "닫힌 목록")
	cl := list("items", closed["items"])
	if len(cl) != 1 {
		t.Fatalf("닫힌 목록이 %d건이다: bd-closed 하나여야 한다", len(cl))
	}
	has("닫힌 items[]", obj("items[]", cl[0]), "ID", "Title", "Body", "Labels", "State", "ClosedAt")

	projects := e.okBody(t, e.do(http.MethodGet, "/api/v1/projects", nil), "projects")
	ps := list("projects", projects["projects"])
	if len(ps) == 0 {
		t.Fatal("projects 가 비었다")
	}
	has("projects[]", obj("projects[]", ps[0]), "id", "path", "items")

	// 세션 알림(board/session_inbox.py): 훅이 적은 받는 곳을 그 프로젝트 · 그 기계로 읽고, 죽은 소켓을 지운다.
	e.okBody(t, e.write(http.MethodPut, "/api/v1/sessions/"+sess+"/inbox", map[string]any{
		"socket": "/tmp/fd-test/inbox.sock", "mode": "bypassPermissions",
	}), "받는 곳 적기")
	// legacy 는 옛 등록 하나마다 「cc:띄운 폴더」 하나다. 폴더 없는 값(cc 만)은 답하지 않는다(store.LiveSessionsOf).
	ib := e.okBody(t, e.do(http.MethodGet, "/api/v1/inbox?project="+testProject+"&machine=m1&"+url.Values{
		"legacy": {"cc-board:" + e.repo, "cc-none:" + e.repo, "cc-board"}}.Encode(), nil), "inbox")
	has("inbox", ib, "inbox", "legacy")
	rows := list("inbox.inbox", ib["inbox"])
	if len(rows) != 1 {
		t.Fatalf("inbox 가 %d건이다: 적은 하나여야 한다", len(rows))
	}
	row := obj("inbox[]", rows[0])
	has("inbox[]", row, "session_id", "cc_session_id", "socket", "mode", "seen_at")
	if row["cc_session_id"] != "cc-board" || row["socket"] != "/tmp/fd-test/inbox.sock" || row["mode"] != "bypassPermissions" {
		t.Fatalf("inbox[] 값이 어긋났다: %v", row)
	}
	if lg := list("inbox.legacy", ib["legacy"]); len(lg) != 1 || lg[0] != "cc-board" {
		t.Fatalf("legacy 가 %v 다: 물은 것 중 이 프로젝트 · 기계의 cc-board 하나여야 한다", lg)
	}
	other := e.okBody(t, e.do(http.MethodGet, "/api/v1/inbox?project="+testProject+"&machine=m-other", nil), "다른 기계 inbox")
	if n := len(list("다른 기계 inbox", other["inbox"])); n != 0 {
		t.Fatalf("다른 기계로 물었는데 받는 곳이 %d건 나왔다", n)
	}
	// 관측 세대(seen_at): 보드는 읽은 행의 seen_at 을 그대로 실어, 그 사이 다시 적힌 받는 곳(같은 경로의 새 등록)을 안 지운다.
	// seen_at 은 서버가 낸 꼴 그대로(마이크로초 6자리 고정)만 받는다: 명시적 null · 빈 글 · 글이 아닌 값 · 다른 자리 수 · 못 읽는 값은
	// 400 이다(소켓만 맞대는 옛 길로 접지 않는다, 파싱 중 잘라 다른 세대를 지우지 않는다). 칸 생략만 옛 보드(소켓만)다.
	seen, _ := row["seen_at"].(string)
	if len(seen) != len("2006-01-02T15:04:05.000000Z") || !strings.HasSuffix(seen, "Z") {
		t.Fatalf("응답의 seen_at %q 이 저장 표기(마이크로초 6자리 고정) 꼴이 아니다", seen)
	}
	for _, bad := range []any{"어제", nil, "", 7, strings.TrimSuffix(seen, "Z") + "0001Z", seen[:len(seen)-2] + "Z",
		strings.Replace(seen, "Z", "+00:00", 1)} {
		if w := e.write(http.MethodDelete, "/api/v1/sessions/"+sess+"/inbox", map[string]any{
			"socket": "/tmp/fd-test/inbox.sock", "seen_at": bad,
		}); w.Code != http.StatusBadRequest {
			t.Fatalf("seen_at %#v 의 지우기가 %d 다: 400 이어야 한다(%s)", bad, w.Code, w.Body.String())
		}
	}
	oldGen := e.okBody(t, e.write(http.MethodDelete, "/api/v1/sessions/"+sess+"/inbox", map[string]any{
		"socket": "/tmp/fd-test/inbox.sock", "seen_at": "2000-01-01T00:00:00.000000Z",
	}), "옛 세대로 지우기")
	if oldGen["dropped"] != float64(0) {
		t.Fatalf("다른 세대로 지운 행이 %v 다: 0 이어야 한다", oldGen["dropped"])
	}
	gone := e.okBody(t, e.write(http.MethodDelete, "/api/v1/sessions/"+sess+"/inbox", map[string]any{
		"socket": "/tmp/fd-test/inbox.sock", "seen_at": seen,
	}), "받는 곳 지우기")
	if gone["dropped"] != float64(1) {
		t.Fatalf("지운 행이 %v 다: 1 이어야 한다", gone["dropped"])
	}

	// 보드가 fd 를 누구로 읽나(board.py 의 principal_of · auth_mode_of): whoami 의 kind, /healthz 의 auth_mode.
	// 값의 갈래는 cmd/fd 의 TestBoardKnowsEveryPrincipalKind 가 board.py 의 목록과 맞춘다.
	who := e.okBody(t, e.do(http.MethodGet, "/api/v1/whoami", nil), "whoami")
	has("whoami", who, "kind")
	if who["kind"] != string(auth.KindAnonymous) {
		t.Fatalf("토큰 없는 transition 서버에 물은 whoami 의 kind 가 %v 다: anonymous 여야 한다", who["kind"])
	}
	hz := e.okBody(t, e.do(http.MethodGet, "/healthz", nil), "healthz")
	has("healthz", hz, "auth_mode", "human_act")
	if hz["human_act"] != true {
		t.Fatalf("/healthz 의 human_act 가 %v 다: 참이어야 보드가 /act 로 간다(board.py act_route)", hz["human_act"])
	}
	if hz["auth_mode"] != "transition" {
		t.Fatalf("/healthz 의 auth_mode 가 %v 다: transition 이어야 한다", hz["auth_mode"])
	}
}

// 받는 곳의 꼴이 어긋나면 거절한다(상대 경로 · 제어 문자 · 낱말이 아닌 모드), 기계를 안 밝힌 읽기도 거절한다.
func TestInboxRefusesMalformed(t *testing.T) {
	e := newEnv(t, nil)
	sess := e.openSession("cc-inbox-bad")
	for _, body := range []map[string]any{
		{"socket": "rel/inbox.sock", "mode": "default"},
		{"socket": "/tmp/a\nb.sock", "mode": "default"},
		{"socket": "/tmp/a.sock", "mode": "bypass Permissions"},
		{"socket": "", "mode": ""},
	} {
		if w := e.write(http.MethodPut, "/api/v1/sessions/"+sess+"/inbox", body); w.Code < 400 || w.Code >= 500 {
			t.Errorf("꼴이 어긋난 받는 곳 %v 가 %d 로 들어갔다: %s", body, w.Code, w.Body.String())
		}
	}
	if w := e.do(http.MethodGet, "/api/v1/inbox?project="+testProject, nil); w.Code != http.StatusBadRequest {
		t.Errorf("machine 없는 읽기가 %d 다: 400 이어야 한다", w.Code)
	}
	if w := e.write(http.MethodPut, "/api/v1/sessions/nope/inbox", map[string]any{"socket": "/tmp/a.sock"}); w.Code != http.StatusNotFound {
		t.Errorf("없는 세션에 받는 곳 적기가 %d 다: 404 여야 한다", w.Code)
	}
}
