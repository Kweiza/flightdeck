package api

import (
	"context"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/kweiza/flightdeck/internal/auth"
	"github.com/kweiza/flightdeck/internal/model"
	"github.com/kweiza/flightdeck/internal/service"
	"github.com/kweiza/flightdeck/internal/store"
)

// 갈래 관리 화면(GET /ui/subprojects.json · POST /ui/subprojects)을 실제 라우터(게이트 사슬 전부)로 잰다. 정의 쓰기의 판정 자체(충돌 ·
// 실제 변화분 · 기준)는 서비스 · REST 시험이 잰다 - 여기는 칸이 실리는가 · 열람 범위 · 화면 쓰기의 문 · 본 개정 번호 409 · 개정 행 멱등의
// 이름 공간 · 되돌리기 · 원장 변화 0 이다.

// uiSubs 는 갈래 관리 화면 한 장이다(웹 세션).
func (u uiEnv) uiSubs(t *testing.T, project string) map[string]any {
	t.Helper()
	return u.okBody(t, u.do(http.MethodGet, "/ui/subprojects.json?project="+project, nil, u.aliceWeb), "subprojects.json "+project)
}

// subBody 는 화면이 그린 개정 번호(rev)를 실은 정의 쓰기 본문이다.
func subBody(op string, rev any, kv ...any) map[string]any {
	b := map[string]any{"project": testProject, "op": op, "expected_rev": rev}
	for i := 0; i+1 < len(kv); i += 2 {
		b[kv[i].(string)] = kv[i+1]
	}
	return b
}

// TestUISubprojectsRead 는 갈래 관리 화면 한 장의 칸을 잰다: 정의 · 개정 머리 · 갈래마다 열린 수와 조정 세션(그 범위에서 띄운 세션) ·
// 낡음(한 줄과 건마다의 글) · 이력(누가 · 어디서 · 사유). 다른 프로젝트 한 장에는 이 프로젝트 정의가 안 섞이고, 없는 프로젝트는 404,
// 무인증은 401, 응답 어디에도 받는 곳 소켓이 없고, 읽기는 원장을 안 바꾼다.
func TestUISubprojectsRead(t *testing.T) {
	u, coord := newStructEnv(t)
	before := u.ledgerPrint()
	w := u.do(http.MethodGet, "/ui/subprojects.json?project="+testProject, nil, u.aliceWeb)
	if w.Code != http.StatusOK || strings.Contains(w.Body.String(), structSock) || strings.Contains(w.Body.String(), "socket") {
		t.Fatalf("갈래 화면 = %d - 받는 곳 소켓이 응답에 실렸거나 실패했다: %s", w.Code, clip(w.Body.String(), 300))
	}
	v := decodeBody(t, w)
	if v["project"] != testProject || v["rev"] != float64(1) {
		t.Errorf("머리 = %v %v - 개정 1 이어야 한다", v["project"], v["rev"])
	}
	defs := v["subprojects"].([]any)
	if len(defs) != 1 || defs[0].(map[string]any)["name"] != "web" {
		t.Fatalf("정의 = %v", defs)
	}
	b := v["branches"].(map[string]any)
	var web map[string]any
	for _, x := range b["branches"].([]any) {
		if m := x.(map[string]any); m["kind"] == "subproject" && m["name"] == "web" {
			web = m
		}
	}
	if web == nil || web["open"] != float64(1) || web["text"] != "서브 프로젝트 web" || web["coordinator"] == nil {
		t.Fatalf("web 갈래 줄 = %v - 열린 1(wc) · 조정 세션 자리가 있어야 한다", web)
	}
	line := b["coordinators"].([]any)[int(web["coordinator"].(float64))].(map[string]any)
	if a := coordAccount(line); a == nil || len(a["sessions"].([]any)) != 1 || a["sessions"].([]any)[0].(map[string]any)["id"] != coord || a["rung"] != float64(2) {
		t.Errorf("web 조정 세션 줄 = %v - 받는 계정 하나에 그 범위에서 띄운 세션(②) %s 여야 한다", line, coord)
	}
	h, ok := v["health"].(map[string]any)
	if !ok || h["line"] == "" {
		t.Fatalf("낡음 = %v - 정의가 있으면 한 줄이 있다", v["health"])
	}
	if items, texts := h["items"].([]any), h["texts"].([]any); len(items) != len(texts) {
		t.Errorf("낡음 건 %d · 글 %d - 같은 자리여야 한다", len(items), len(texts))
	}
	hist := v["history"].([]any)
	if len(hist) != 1 {
		t.Fatalf("이력 = %v", hist)
	}
	if r := hist[0].(map[string]any); r["rev"] != float64(1) || r["op"] != "set" || r["name"] != "web" || r["via"] != "cli" ||
		r["author_login"] != "admin" || r["machine"] != "m-a" || r["reason"] != "나눈다" || r["before"] != nil {
		t.Errorf("이력 줄 = %v - 누가 · 어디서 · 사유 · 앞 값이 실려야 한다", r)
	}
	if fs, _ := v["failures"].([]any); len(fs) != 0 {
		t.Errorf("못 읽은 축 %v", fs)
	}

	other := u.uiSubs(t, uiOther)
	if other["rev"] != float64(0) || len(other["subprojects"].([]any)) != 0 || len(other["history"].([]any)) != 0 || other["health"] != nil ||
		strings.Contains(fmt.Sprint(other), "web") {
		t.Errorf("다른 프로젝트 한 장 = %v - 이 프로젝트 정의 · 이력이 섞였다", other)
	}
	for _, c := range []struct {
		path   string
		opts   []reqOpt
		status int
	}{
		{"/ui/subprojects.json?project=nope", []reqOpt{u.aliceWeb}, http.StatusNotFound},
		{"/ui/subprojects.json", []reqOpt{u.aliceWeb}, http.StatusBadRequest},
		{"/ui/subprojects.json?project=" + testProject, nil, http.StatusUnauthorized},
	} {
		if w := u.do(http.MethodGet, c.path, nil, c.opts...); w.Code != c.status {
			t.Errorf("GET %s = %d - %d 여야 한다", c.path, w.Code, c.status)
		}
	}
	if ch := businessChange(before, u.ledgerPrint()); len(ch) != 0 {
		t.Errorf("읽기가 바꾼 표 %v", ch)
	}
}

// TestUISubprojectsWrite 는 정의 쓰기가 REST 와 같은 서비스(ReviseSubprojects)에 닿는지와 화면 쓰기의 계약을 잰다: 웹 세션 + 같은 출처면
// 더하고 지우며(개정의 via 는 web · 기기 없음 · 작성자는 화면 계정), 본 개정 번호가 지금과 다르면 409 와 지금 정의(원장 변화 0), 본 개정
// 칸이 없으면 400 expected_missing(정의 쓰기의 안내), 경로 검증은 서버가 한다(앞뒤 공백도 REST 와 같은 거절), 화면 주체가 실은 session_id 는
// 조용히 버리지 않고 400 subproject_session 이다. 같은 키는 첫 응답 바이트의 재생이고, 같은 웹 세션의 다른 화면 쓰기가 그 키를 쓰면 409
// idempotency_conflict 다. 키 공간은 자격증명마다 따로라 기기 토큰의 REST 는 같은 원문 키로도 제 개정을 남긴다. 다른 출처 · Origin 없음 ·
// 기기 · 공용 Bearer · 무인증은 원장에 닿지 않는다.
func TestUISubprojectsWrite(t *testing.T) {
	u, _ := newStructEnv(t)
	head := func() string {
		return u.rawCell("SELECT COALESCE(max(rev), 0) FROM project_subproject_revision WHERE project = " + sqlLit(testProject))
	}
	add := subBody("set", 1, "name", "api", "paths", []string{"api"}, "reason", "api 를 나눈다")

	before := u.ledgerPrint()
	refusals := []struct {
		name   string
		body   map[string]any
		opts   []reqOpt
		status int
		code   string
	}{
		{"본 개정 번호가 다르다", subBody("set", 7, "name", "api", "paths", []string{"api"}, "reason", "r"), uiOpt(u.aliceWeb), 409, service.CodeSubprojectRevMismatch},
		{"본 개정 번호 없음", map[string]any{"project": testProject, "op": "set", "name": "api", "paths": []string{"api"}, "reason": "r"}, uiOpt(u.aliceWeb), 400, "expected_missing"},
		{"경로가 저장소 밖", subBody("set", 1, "name", "api", "paths", []string{"../api"}, "reason", "r"), uiOpt(u.aliceWeb), 400, service.CodeSubprojectPaths},
		// 화면은 범위 줄을 다듬지 않고 원문 그대로 보낸다 - 앞뒤 공백은 REST 와 같은 거절이다(CanonicalScope).
		{"앞뒤 공백 경로", subBody("set", 1, "name", "api", "paths", []string{" api "}, "reason", "r"), uiOpt(u.aliceWeb), 400, service.CodeSubprojectPaths},
		// 화면 주체에게 세션은 없다 - 실려 온 session_id 를 버리고 세션 없는 웹 개정으로 쓰지 않는다(서비스 공통 관문).
		{"화면 주체의 session_id", subBody("set", 1, "name", "api", "paths", []string{"api"}, "reason", "r", "session_id", "s-any"), uiOpt(u.aliceWeb), 400,
			service.CodeSubprojectSession},
		{"사유 없음", subBody("set", 1, "name", "api", "paths", []string{"api"}), uiOpt(u.aliceWeb), 400, service.CodeEmptyReason},
		{"없는 개정 되돌리기", subBody("revert", 1, "revert", 99, "reason", "r"), uiOpt(u.aliceWeb), 404, service.CodeSubprojectRevisionNotFound},
		{"되돌리기에 이름", subBody("revert", 1, "revert", 1, "name", "web", "reason", "r"), uiOpt(u.aliceWeb), 400, service.CodeSubprojectRevert},
		{"ack 기준 모름(저장소 아님)", subBody("ack", 1, "reason", "r"), uiOpt(u.aliceWeb), 409, service.CodeSubprojectBaseUnknown},
		{"다른 출처", add, []reqOpt{u.aliceWeb, withHeader("Origin", "http://evil.example")}, 403, "cross_site_write_refused"},
		{"Origin 없음", add, []reqOpt{u.aliceWeb}, 403, "cross_site_write_refused"},
		{"기기 Bearer", add, []reqOpt{u.alice, screenOrigin()}, 403, auth.CodeAccountScreenOnly},
		{"공용 Bearer", add, []reqOpt{bearer(sharedToken), screenOrigin()}, 403, auth.CodeAccountScreenOnly},
		{"무인증", add, []reqOpt{screenOrigin()}, 401, ""},
	}
	for _, c := range refusals {
		w := u.write(http.MethodPost, uiSubprojectsPath, c.body, c.opts...)
		if w.Code != c.status || (c.code != "" && errorOf(t, w)["code"] != c.code) {
			t.Errorf("%s = %d %s - 기대 %d %s", c.name, w.Code, clip(w.Body.String(), 240), c.status, c.code)
		}
		if c.code == "expected_missing" { // 안내는 그 쓰기의 동사다 - 회수 셋의 글(「회수하지 않는다」)이 아니다
			if g, _ := errorOf(t, w)["guidance"].(string); !strings.Contains(g, "정의를 고치지 않는다") || strings.Contains(g, "회수") {
				t.Errorf("본 개정 번호 없음의 안내 = %q - 정의 쓰기의 말이어야 한다", g)
			}
		}
		if c.code == service.CodeSubprojectRevMismatch { // 화면이 다시 그릴 지금 정의를 싣는다(인가를 지난 뒤에만)
			cur, _ := errorOf(t, w)["current"].(map[string]any)
			if cur["rev"] != float64(1) || len(cur["subprojects"].([]any)) != 1 {
				t.Errorf("409 의 current = %v", cur)
			}
		}
	}
	if ch := businessChange(before, u.ledgerPrint()); len(ch) != 0 || head() != "1" {
		t.Fatalf("거절 뒤 바뀐 표 %v · 개정 머리 %s - 거절은 원장에 닿지 않는다", ch, head())
	}

	// 더하기: 같은 키 두 번은 재생이다(두 번째는 개정 0). 개정은 화면 계정 · via web · 기기 없음.
	first := u.do(http.MethodPost, uiSubprojectsPath, add, append(uiOpt(u.aliceWeb), withKey("ui-sub-1"))...)
	if first.Code != http.StatusOK || head() != "2" {
		t.Fatalf("더하기 = %d %s · 머리 %s", first.Code, first.Body.String(), head())
	}
	res := decodeBody(t, first)
	if ch, _ := res["change"].(map[string]any); res["rev"] != float64(2) || res["via"] != "web" || ch["name"] != "api" || ch["before"] != nil ||
		fmt.Sprint(ch["after"]) != "[api]" {
		t.Errorf("더하기 응답 = %v", res)
	}
	if row := u.rawCell("SELECT author || '|' || via || '|' || COALESCE(machine, '-') || '|' || COALESCE(session_id, '-') FROM project_subproject_revision WHERE project = " +
		sqlLit(testProject) + " AND rev = 2"); row != "alice|web|-|-" {
		t.Errorf("개정 행 = %q - 화면 계정 · web · 기기 · 세션 없음이어야 한다", row)
	}
	mid := u.ledgerPrint()
	again := u.do(http.MethodPost, uiSubprojectsPath, add, append(uiOpt(u.aliceWeb), withKey("ui-sub-1"))...)
	if again.Code != http.StatusOK || again.Header().Get("Idempotency-Replayed") != "true" || again.Body.String() != first.Body.String() {
		t.Fatalf("같은 키 재시도 = %d %q %s - 첫 응답 바이트의 재생이어야 한다", again.Code, again.Header().Get("Idempotency-Replayed"), again.Body.String())
	}
	if ch := businessChange(mid, u.ledgerPrint()); len(ch) != 0 {
		t.Errorf("재생이 바꾼 표 %v", ch)
	}
	// 재기동 뒤(메모리 멱등 표가 빈 새 서버)에도 같은 키는 개정 행에서 재생된다 - 미들웨어는 이 라우트의 응답을 어느 표에도 안 남긴다(REST 와
	// 같은 판정 · 같은 재생 규칙).
	if got, rest := JudgePersistIdempotency(http.MethodPost, uiSubprojectsPath),
		JudgePersistIdempotency(http.MethodPost, "/api/v1/projects/"+testProject+"/subprojects"); got != rest {
		t.Errorf("화면 쓰기의 영속 판정 %+v 가 REST %+v 와 다르다 - 개정 행이 정본인 같은 갈래여야 한다", got, rest)
	}
	u.restart()
	if w := u.do(http.MethodPost, uiSubprojectsPath, add, append(uiOpt(u.aliceWeb), withKey("ui-sub-1"))...); w.Code != http.StatusOK ||
		w.Header().Get("Idempotency-Replayed") != "true" || w.Body.String() != first.Body.String() {
		t.Fatalf("재기동 뒤 같은 키 = %d %q %s - 개정 행에서 첫 응답 바이트를 재생해야 한다", w.Code, w.Header().Get("Idempotency-Replayed"),
			clip(w.Body.String(), 240))
	}
	if ch := businessChange(mid, u.ledgerPrint()); len(ch) != 0 || head() != "2" {
		t.Errorf("재기동 뒤 재생이 바꾼 표 %v · 머리 %s", ch, head())
	}
	// 같은 웹 세션이 같은 키를 다른 쓰기에 쓰면 409 idempotency_conflict 다 - 사람 동작(공통 원장), 부모 묶기(보드 이름 공간). 거꾸로 부모
	// 묶기가 먼저 쓴 키를 정의 쓰기가 쓰면 409 다. 코드로 가른다(본 개정 번호 409 와 섞이지 않게 - 아래 둘은 개정 번호가 지금이다). 원장 변화 0.
	u.okBody(t, u.do(http.MethodPost, uiParentPath, parentBody("loose", map[string]any{"item": "par"}, nil, u.uiView(t, "loose")["rev"]),
		append(uiOpt(u.aliceWeb), withKey("ui-sub-parent"))...), "부모 묶기")
	mid = u.ledgerPrint()
	for _, x := range []struct {
		path string
		body map[string]any
		opts []reqOpt
	}{
		{"/ui/act", map[string]any{"project": testProject, "id": "loose", "action": "note", "text": "같은 키"}, append(uiOpt(u.aliceWeb), withKey("ui-sub-1"))},
		{"/ui/parent", parentBody("wc", map[string]any{"item": "par"}, nil, 0), append(uiOpt(u.aliceWeb), withKey("ui-sub-1"))},
		{uiSubprojectsPath, subBody("set", 2, "name", "api", "paths", []string{"api2"}, "reason", "r"), append(uiOpt(u.aliceWeb), withKey("ui-sub-parent"))},
	} {
		if w := u.do(http.MethodPost, x.path, x.body, x.opts...); w.Code != http.StatusConflict || errorOf(t, w)["code"] != "idempotency_conflict" {
			t.Errorf("%s 가 남의 키를 다시 쓴 것 = %d %s - 409 idempotency_conflict 여야 한다", x.path, w.Code, clip(w.Body.String(), 240))
		}
	}
	if ch := businessChange(mid, u.ledgerPrint()); len(ch) != 0 || head() != "2" {
		t.Errorf("키 재사용 거절이 바꾼 표 %v · 머리 %s", ch, head())
	}

	// 지우기 · 범위 고치기 - 본 개정 번호는 그때의 머리다.
	u.okBody(t, u.write(http.MethodPost, uiSubprojectsPath, subBody("rm", 2, "name", "api", "reason", "도로 합친다"), uiOpt(u.aliceWeb)...), "지우기")
	u.okBody(t, u.write(http.MethodPost, uiSubprojectsPath, subBody("set", 3, "name", "web", "paths", []string{"web", "site"}, "reason", "넓힌다"),
		uiOpt(u.aliceWeb)...), "고치기")
	if n := u.rawCell("SELECT count(*) FROM project_subproject WHERE project = " + sqlLit(testProject)); n != "1" || head() != "4" {
		t.Fatalf("지우기 · 고치기 뒤 정의 %s 개 · 머리 %s", n, head())
	}

	// 키 공간은 자격증명마다 따로다(ScopeIdempotencyKey - 기기 토큰과 웹 세션) - 기기의 REST 가 같은 원문 키를 지금 개정 번호로 보내면
	// 충돌도 재생도 아니라 제 개정을 남긴다. 같은 원문 키라도 낡은 개정 번호면 409 subproject_rev_mismatch 다(멱등 충돌과 코드로 가른다).
	rest := "/api/v1/projects/" + testProject + "/subprojects"
	if w := u.do(http.MethodPost, rest, map[string]any{"op": "set", "name": "api", "paths": []string{"api"}, "reason": "기기에서", "expected_rev": 1},
		u.alice, withKey("ui-sub-1")); w.Code != http.StatusConflict || errorOf(t, w)["code"] != service.CodeSubprojectRevMismatch {
		t.Fatalf("기기 REST · 같은 원문 키 · 낡은 개정 = %d %s - 409 subproject_rev_mismatch 여야 한다", w.Code, clip(w.Body.String(), 240))
	}
	got := u.okBody(t, u.do(http.MethodPost, rest, map[string]any{"op": "set", "name": "api", "paths": []string{"api"}, "reason": "기기에서", "expected_rev": 4},
		u.alice, withKey("ui-sub-1")), "기기 REST · 같은 원문 키 · 지금 개정")
	if got["rev"] != float64(5) || got["via"] == "web" || head() != "5" {
		t.Errorf("기기 REST = %v · 머리 %s - 같은 원문 키라도 다른 자격증명의 새 개정(5)이어야 한다", got, head())
	}
	// 웹 세션의 그 키는 그대로 제 첫 응답을 재생한다(기기의 쓰기가 웹 키를 쓰지 않았다).
	if w := u.do(http.MethodPost, uiSubprojectsPath, add, append(uiOpt(u.aliceWeb), withKey("ui-sub-1"))...); w.Code != http.StatusOK ||
		w.Header().Get("Idempotency-Replayed") != "true" || w.Body.String() != first.Body.String() || head() != "5" {
		t.Errorf("기기 쓰기 뒤 웹 같은 키 = %d %q · 머리 %s - 웹 첫 응답의 재생이어야 한다", w.Code, w.Header().Get("Idempotency-Replayed"), head())
	}
}

// TestUISubprojectsRevert 는 되돌리기가 개정 하나 앞 값으로 **새 개정**을 남기는지 잰다: 지운 개정을 되돌리면 그 범위로 되살리고(set),
// 만든 개정을 되돌리면 지우고(rm), 범위를 바꾼 개정을 되돌리면 앞 범위로 돌린다. 개정 행의 op 는 set · rm 이고 사유는 「개정 N 되돌리기:
// <사유>」 로 남아 이력에 실린다. ack 개정은 되돌릴 앞 값이 없어 409, 앞 값이 지금 범위 규칙을 못 지나면(그 뒤 규칙이 좁아졌다) 500 이 아니라
// 409 subproject_revert_unreadable(화면은 결과 모름이 아니라 확정 거절로 본다), 본 개정 번호가 낡았으면 409 다(원장 변화 0). 같은 키는 재생이다.
func TestUISubprojectsRevert(t *testing.T) {
	u, _ := newStructEnv(t)
	send := func(body map[string]any, opts ...reqOpt) map[string]any {
		t.Helper()
		return u.okBody(t, u.do(http.MethodPost, uiSubprojectsPath, body, append(uiOpt(u.aliceWeb), opts...)...), fmt.Sprint(body))
	}
	paths := func(name string) string {
		return u.rawCell("SELECT COALESCE((SELECT paths FROM project_subproject WHERE project = " + sqlLit(testProject) + " AND name = " + sqlLit(name) + "), '-')")
	}
	send(subBody("set", 1, "name", "web", "paths", []string{"web", "site"}, "reason", "넓힌다"), withKey("rv-1")) // 개정 2
	send(subBody("rm", 2, "name", "web", "reason", "합친다"), withKey("rv-2"))                                    // 개정 3
	if paths("web") != "-" {
		t.Fatalf("지운 뒤 web = %s", paths("web"))
	}

	// 지운 개정 3 을 되돌린다 → 그 앞 범위(web · site)로 set.
	res := send(subBody("revert", 3, "revert", 3, "reason", "지운 것이 잘못"), withKey("rv-3"))
	if ch, _ := res["change"].(map[string]any); res["op"] != "set" || res["rev"] != float64(4) || ch["name"] != "web" || fmt.Sprint(ch["after"]) != "[site web]" {
		t.Errorf("지우기 되돌리기 = %v - 앞 범위로 set 이어야 한다", res)
	}
	if !strings.Contains(paths("web"), "site") {
		t.Errorf("되살린 web = %s", paths("web"))
	}
	// 범위를 넓힌 개정 2 를 되돌린다 → 그 앞 범위(web)로.
	send(subBody("revert", 4, "revert", 2, "reason", "넓힌 것을 거둔다"), withKey("rv-4")) // 개정 5
	if p := paths("web"); strings.Contains(p, "site") || !strings.Contains(p, "web") {
		t.Errorf("넓히기 되돌린 web = %s - [web] 이어야 한다", p)
	}
	// 만든 개정 1 을 되돌린다 → 없던 이름이라 rm.
	if res := send(subBody("revert", 5, "revert", 1, "reason", "나누지 않는다"), withKey("rv-5")); res["op"] != "rm" || res["rev"] != float64(6) {
		t.Errorf("만들기 되돌리기 = %v - rm 이어야 한다", res)
	}
	if paths("web") != "-" {
		t.Errorf("만들기 되돌린 뒤 web = %s", paths("web"))
	}
	// 이력: 되돌리기 개정은 op set · rm, 사유 머리에 되돌린 개정 번호.
	hist := u.uiSubs(t, testProject)["history"].([]any)
	want := map[float64][2]string{4: {"set", service.SubprojectRevertReason(3, "지운 것이 잘못")},
		5: {"set", service.SubprojectRevertReason(2, "넓힌 것을 거둔다")}, 6: {"rm", service.SubprojectRevertReason(1, "나누지 않는다")}}
	for _, x := range hist {
		r := x.(map[string]any)
		if w, ok := want[r["rev"].(float64)]; ok {
			if r["op"] != w[0] || r["reason"] != w[1] || r["via"] != "web" {
				t.Errorf("이력 개정 %v = %v - %s · %q · web 이어야 한다", r["rev"], r, w[0], w[1])
			}
			delete(want, r["rev"].(float64))
		}
	}
	if len(want) != 0 {
		t.Errorf("이력에 없는 되돌리기 개정 %v", want)
	}
	if got := service.SubprojectRevertReason(3, "x"); got != "개정 3 되돌리기: x" {
		t.Errorf("되돌리기 사유 머리 = %q", got)
	}
	// 같은 키 재시도는 재생이다(개정 0).
	mid := u.ledgerPrint()
	if w := u.do(http.MethodPost, uiSubprojectsPath, subBody("revert", 5, "revert", 1, "reason", "나누지 않는다"),
		append(uiOpt(u.aliceWeb), withKey("rv-5"))...); w.Code != http.StatusOK || w.Header().Get("Idempotency-Replayed") != "true" {
		t.Errorf("되돌리기 같은 키 = %d %q", w.Code, w.Header().Get("Idempotency-Replayed"))
	}
	if ch := businessChange(mid, u.ledgerPrint()); len(ch) != 0 {
		t.Errorf("되돌리기 재생이 바꾼 표 %v", ch)
	}

	// ack 개정(원장에 바로 넣는다 - 이 환경의 프로젝트는 git 저장소가 아니다)은 되돌릴 앞 값이 없다 → 409. 앞 값이 지금 범위 규칙 밖인 개정
	// (규칙이 좁아지기 전에 남은 꼴 - 끝 공백 경로를 원장에 바로 넣는다) → 409 subproject_revert_unreadable. 낡은 본 개정 번호 → 409.
	if err := u.st.Tx(context.Background(), func(x *store.Tx) error {
		if _, err := x.ReviseSubproject(testProject, model.SubprojectRevision{Rev: 7, At: time.Now(), Op: model.SubprojectAck, Reason: "이대로",
			Author: u.adminID, Machine: "m-a", Via: "cli", BaseSHA: "abc", BaseTop: []string{"web"}}, nil, false); err != nil {
			return err
		}
		_, err := x.ReviseSubproject(testProject, model.SubprojectRevision{Rev: 8, At: time.Now(), Op: model.SubprojectSet, Name: "web",
			Before: []string{"web "}, Reason: "옛 규칙", Author: u.adminID, Machine: "m-a", Via: "cli"}, []string{"web"}, false)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	mid = u.ledgerPrint()
	for _, c := range []struct {
		name string
		body map[string]any
		code string
	}{
		{"ack 되돌리기", subBody("revert", 8, "revert", 7, "reason", "r"), service.CodeSubprojectRevertAck},
		{"앞 값이 지금 규칙 밖", subBody("revert", 8, "revert", 8, "reason", "r"), service.CodeSubprojectRevertUnreadable},
		{"낡은 본 개정", subBody("revert", 6, "revert", 3, "reason", "r"), service.CodeSubprojectRevMismatch},
	} {
		w := u.write(http.MethodPost, uiSubprojectsPath, c.body, uiOpt(u.aliceWeb)...)
		if w.Code != http.StatusConflict || errorOf(t, w)["code"] != c.code {
			t.Errorf("%s = %d %s - 409 %s 여야 한다", c.name, w.Code, clip(w.Body.String(), 240), c.code)
		}
		if msg, _ := errorOf(t, w)["message"].(string); c.code == service.CodeSubprojectRevertUnreadable && !strings.Contains(msg, "개정 8") {
			t.Errorf("규칙 밖 앞 값의 사유 = %q - 어느 개정의 앞 값인지 실어야 한다", msg)
		}
	}
	if ch := businessChange(mid, u.ledgerPrint()); len(ch) != 0 {
		t.Errorf("되돌리기 거절이 바꾼 표 %v", ch)
	}
}

// TestUISubprojectsRevertRecreated 는 같은 이름을 만들고(1) 지우고(2) 다시 만든(3) 뒤의 되돌리기를 잰다: 지운 개정 2 를 되돌리면 다시 만든
// 판(z)이 옛 범위로 덮이고, 만든 개정 1 을 되돌리면 지금 판을 지운다(rm - 앞 값이 없던 이름). 화면 확인 칸(P.revertPlan)이 기대는 이력 칸 -
// 다시 만든 개정은 앞 값이 없는 set - 도 같은 응답에 실린다.
func TestUISubprojectsRevertRecreated(t *testing.T) {
	u, _ := newStructEnv(t) // 개정 1: set web [web]
	send := func(body map[string]any) map[string]any {
		t.Helper()
		return u.okBody(t, u.write(http.MethodPost, uiSubprojectsPath, body, uiOpt(u.aliceWeb)...), fmt.Sprint(body))
	}
	paths := func() string {
		return u.rawCell("SELECT COALESCE((SELECT paths FROM project_subproject WHERE project = " + sqlLit(testProject) + " AND name = 'web'), '-')")
	}
	send(subBody("rm", 1, "name", "web", "reason", "합친다"))                             // 개정 2
	send(subBody("set", 2, "name", "web", "paths", []string{"z"}, "reason", "다시 나눈다")) // 개정 3 - 다시 만든 판
	hist := u.uiSubs(t, testProject)["history"].([]any)
	if r := hist[0].(map[string]any); r["rev"] != float64(3) || r["op"] != "set" || r["name"] != "web" || r["before"] != nil || fmt.Sprint(r["after"]) != "[z]" {
		t.Fatalf("이력 머리 = %v - 다시 만든 개정은 앞 값 없는 set 이다(화면 확인 칸의 재료)", r)
	}

	// 지운 개정 2 를 되돌린다 → 지금 판 z 가 그 앞 범위 web 으로 덮인다(개정 4).
	res := send(subBody("revert", 3, "revert", 2, "reason", "지운 것이 잘못"))
	if ch, _ := res["change"].(map[string]any); res["op"] != "set" || fmt.Sprint(ch["before"]) != "[z]" || fmt.Sprint(ch["after"]) != "[web]" {
		t.Errorf("개정 2 되돌리기 = %v - 지금 z 를 web 으로 덮는 set 이어야 한다", res)
	}
	// 만든 개정 1 을 되돌린다 → 개정 1 앞에는 없던 이름이라 지금 판을 지운다(개정 5).
	res = send(subBody("revert", 4, "revert", 1, "reason", "나누지 않는다"))
	if ch, _ := res["change"].(map[string]any); res["op"] != "rm" || res["rev"] != float64(5) || fmt.Sprint(ch["before"]) != "[web]" || ch["after"] != nil {
		t.Errorf("개정 1 되돌리기 = %v - 지금 판을 지우는 rm 이어야 한다", res)
	}
	if p := paths(); p != "-" {
		t.Errorf("개정 1 되돌린 뒤 web = %s - 지워져야 한다", p)
	}
}

// TestUISubprojectsAck 는 화면의 확인(ack)이 기준(기본 브랜치 머리 · 최상위 이름)과 함께 개정을 남기는지 잰다(git 저장소를 배관으로 짓는다).
func TestUISubprojectsAck(t *testing.T) {
	u, _ := newStructEnv(t)
	repo := filepath.Join(t.TempDir(), "acked")
	if err := os.MkdirAll(repo, 0o755); err != nil {
		t.Fatal(err)
	}
	gitPlumb(t, repo, "", "init", "-q")
	blob := gitPlumb(t, repo, "x\n", "hash-object", "-w", "--stdin")
	tree := gitPlumb(t, repo, "100644 blob "+blob+"\tweb\x00"+"100644 blob "+blob+"\tnew\x00", "mktree", "-z")
	gitPlumb(t, repo, "", "update-ref", "refs/heads/main", gitPlumb(t, repo, "", "commit-tree", tree, "-m", "c"))
	u.rawExec(fmt.Sprintf(`UPDATE project SET path = '%s', default_branch = 'main' WHERE id = '%s'`, repo, testProject))
	res := u.okBody(t, u.write(http.MethodPost, uiSubprojectsPath, subBody("ack", 1, "reason", "새 최상위를 안다"), uiOpt(u.aliceWeb)...), "ack")
	if base, _ := res["base"].(map[string]any); res["op"] != "ack" || res["via"] != "web" || res["change"] != nil || fmt.Sprint(base["top"]) != "[new web]" {
		t.Errorf("ack 응답 = %v", res)
	}
	if h, _ := u.uiSubs(t, testProject)["health"].(map[string]any); h == nil || h["base_rev"] != float64(2) {
		t.Errorf("ack 뒤 낡음 = %v - 기준 개정 2 여야 한다", h)
	}
}

// TestUISubprojectsReadsAtScreenSite 는 화면 읽기가 칸반 건강과 같은 화면 자리라는 것을 잰다: 범위가 기본 브랜치 끝에서 사라졌을 때 세션
// 자리(REST GET)는 마지막 set 기준 → 끝의 옮김을 읽어 새 범위를 제안하지만, 화면은 옮김 diff 를 읽지 않아(예산 2초) 제안이 늘 틀이다.
func TestUISubprojectsReadsAtScreenSite(t *testing.T) {
	u, _ := newStructEnv(t)
	repo := filepath.Join(t.TempDir(), "moved")
	if err := os.MkdirAll(repo, 0o755); err != nil {
		t.Fatal(err)
	}
	gitPlumb(t, repo, "", "init", "-q")
	blob := gitPlumb(t, repo, "package web\n", "hash-object", "-w", "--stdin")
	c1 := gitPlumb(t, repo, "", "commit-tree", gitPlumb(t, repo, "100644 blob "+blob+"\tweb\x00", "mktree", "-z"), "-m", "c1")
	gitPlumb(t, repo, "", "update-ref", "refs/heads/main", c1)
	u.rawExec(fmt.Sprintf(`UPDATE project SET path = '%s', default_branch = 'main' WHERE id = '%s'`, repo, testProject))
	// 살아 있는 선점이 없어야 「끝에 없음」이 확정이다(있으면 그 HEAD 를 못 읽어 미확인 - 두 자리 모두 제안이 없다).
	u.rawExec(`UPDATE claim SET released_at = '2026-01-01T00:00:00Z' WHERE project = ` + sqlLit(testProject) + ` AND released_at IS NULL`)
	// 마지막 set 의 기준이 c1 이 되게 web 을 다시 정한다(범위 그대로 - 개정은 남는다). 그 뒤 끝에서 web 이 site 로 옮겨 간다.
	u.okBody(t, u.write(http.MethodPost, uiSubprojectsPath, subBody("set", 1, "name", "web", "paths", []string{"web"}, "reason", "기준을 남긴다"),
		uiOpt(u.aliceWeb)...), "set")
	c2 := gitPlumb(t, repo, "", "commit-tree", gitPlumb(t, repo, "100644 blob "+blob+"\tsite\x00", "mktree", "-z"), "-p", c1, "-m", "c2")
	gitPlumb(t, repo, "", "update-ref", "refs/heads/main", c2)
	fixOf := func(page map[string]any) map[string]any {
		h, _ := page["health"].(map[string]any)
		items, _ := h["items"].([]any)
		for _, x := range items {
			if it, _ := x.(map[string]any); it["subproject"] == "web" {
				f, _ := it["fix"].(map[string]any)
				return f
			}
		}
		return nil
	}
	ui := u.uiSubs(t, testProject)
	rest := u.okBody(t, u.do(http.MethodGet, "/api/v1/projects/"+testProject+"/subprojects", nil, u.alice), "REST GET")
	if f := fixOf(rest); f == nil || f["template"] == true || fmt.Sprint(f["paths"]) != "[site]" {
		t.Fatalf("세션 자리의 제안 = %v - 옮김(web → site)을 읽은 칠 명령이어야 한다(전제)\nREST %v\nUI %v", f, rest["health"], ui["health"])
	}
	if f := fixOf(ui); f == nil || f["template"] != true {
		t.Errorf("화면 자리의 제안 = %v - 옮김 diff 를 안 읽어 틀이어야 한다(칸반 건강과 같은 자리)", f)
	}
}
