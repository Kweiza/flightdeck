package api

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/kweiza/flightdeck/internal/auth"
)

// 서버 보드의 진행 화면(/ui/progress.json · /ui/judgments.json)과 회수 셋(/ui/reclaim · /ui/lane-release · /ui/drop)을 실제 라우터(게이트
// 사슬 전부)로 잰다. 회수 셋의 본 상태 대조 · 업무 Tx 멱등 자체는 service 의 recover_test 가 원장으로 잰다 - 여기서는 화면 문(출처 ·
// 화면 주체) · 꼴 거절 · 응답 꼴 · 재생 머리 · 읽기 범위다.

// recoverEnv 는 uiEnv 에 레인 줄 행 하나(관리자 세션의 점유)를 더한 것이다. r1 은 관리자 세션이 선점했고 w1 은 열린 카드다.
type recoverEnv struct {
	uiEnv
	row int
}

// dropSeen 은 카드 상세(item.json)가 낸 본 상태다 - 화면의 [폐기]가 싣는 expected_state · expected_holder · expected_since 그대로(선점이
// 없으면 holder 는 빈 글 · since 는 안 싣는다). 표지와 같은 스냅숏이다.
func dropSeen(t *testing.T, e *env, project, id string, opts ...reqOpt) map[string]any {
	t.Helper()
	d := e.okBody(t, e.do(http.MethodGet, "/ui/item.json?project="+project+"&id="+id, nil, opts...), "item.json "+id)
	out := map[string]any{"expected_state": d["item"].(map[string]any)["State"], "expected_holder": ""}
	if c, ok := d["claim"].(map[string]any); ok {
		out["expected_holder"], out["expected_since"] = c["holder"], c["since"]
	}
	return out
}

func newRecoverEnv(t *testing.T) recoverEnv {
	t.Helper()
	u := newUIEnv(t)
	row := intOf(t, u.okBody(t, u.write(http.MethodPost, "/api/v1/landing", map[string]any{
		"project": testProject, "session_id": u.admSess, "mode": LandModeAcquire}, u.adm), "land acquire"), "row_id")
	return recoverEnv{uiEnv: u, row: row}
}

// progress 는 그 주체로 읽은 진행 화면이다.
func (u recoverEnv) progress(t *testing.T, who reqOpt) map[string]any {
	t.Helper()
	return u.okBody(t, u.do(http.MethodGet, "/ui/progress.json?project="+testProject, nil, who), "progress.json")
}

// bodies 는 화면이 본 그대로의 회수 셋 본문이다(진행 화면 · 카드 상세가 낸 값).
func (u recoverEnv) bodies(t *testing.T) map[string]map[string]any {
	t.Helper()
	var since any
	for _, c := range u.progress(t, u.aliceWeb)["claims"].([]any) {
		if m := c.(map[string]any); m["item"] == "r1" {
			since = m["since"]
		}
	}
	if since == nil {
		t.Fatal("진행 화면에 r1 의 선점이 없다")
	}
	return map[string]map[string]any{
		"/ui/reclaim": {"project": testProject, "id": "r1", "reason": "신호가 끊긴 지 오래다", "expected_holder": u.admSess,
			"expected_since": since},
		"/ui/lane-release": {"project": testProject, "row": u.row, "reason": "레인이 안 풀린다", "expected_session": u.admSess,
			"expected_held": true},
		"/ui/drop": {"project": testProject, "id": "w1", "reason": "필요 없어졌다", "expected_state": "open", "expected_holder": ""},
	}
}

func TestUIRecoverWritesRefuseForeignOriginsAndBearers(t *testing.T) {
	u := newRecoverEnv(t)
	admWeb := u.webSession(u.adminID)
	bodies := u.bodies(t)
	refusals := []struct {
		name   string
		opts   []reqOpt
		status int
		code   string
	}{
		{"다른 출처", []reqOpt{admWeb, withHeader("Origin", "http://evil.example")}, 403, "cross_site_write_refused"},
		{"Origin 없음", []reqOpt{admWeb}, 403, "cross_site_write_refused"},
		{"같은 호스트 · 다른 스킴", []reqOpt{admWeb, withHeader("Origin", "https://example.com")}, 403, "cross_site_write_refused"},
		{"기기 Bearer", []reqOpt{u.adm, screenOrigin()}, 403, auth.CodeAccountScreenOnly},
		{"공용 Bearer", []reqOpt{bearer(sharedToken), screenOrigin()}, 403, auth.CodeAccountScreenOnly},
		{"웹 쿠키 위에 기기 Bearer", []reqOpt{admWeb, u.adm, screenOrigin()}, 403, auth.CodeAccountScreenOnly},
		{"무인증", []reqOpt{screenOrigin()}, 401, ""},
		// 다른 계정의 회원은 남의 세션을 회수하지 못한다(회수 판정 - REST 와 같은 함수). 폐기 w1 은 선점이 없어 판정할 대상이 없다.
		{"남의 세션(회원)", []reqOpt{u.aliceWeb, screenOrigin()}, 403, "reclaim_forbidden"},
	}
	before := u.ledgerPrint()
	for path, body := range bodies {
		for _, c := range refusals {
			if path == "/ui/drop" && c.code == "reclaim_forbidden" {
				continue
			}
			w := u.write(http.MethodPost, path, body, c.opts...)
			if w.Code != c.status || (c.code != "" && errorOf(t, w)["code"] != c.code) {
				t.Errorf("%s · %s = %d %s - 기대 %d %s", path, c.name, w.Code, clip(w.Body.String(), 200), c.status, c.code)
			}
		}
	}
	if ch := businessChange(before, u.ledgerPrint()); len(ch) != 0 {
		t.Fatalf("거절 뒤 바뀐 표 %v - 화면 문 앞 · 회수 판정의 거절이 원장에 닿았다", ch)
	}
	for _, path := range []string{"/ui/reclaim", "/ui/lane-release", "/ui/drop"} {
		w := u.write(http.MethodPost, path, bodies[path], uiOpt(admWeb)...)
		if w.Code != http.StatusOK {
			t.Fatalf("양성 대조 %s = %d %s - 같은 본문이 웹 세션 + 같은 출처로 서야 한다", path, w.Code, w.Body.String())
		}
		if ct := w.Header().Get("Cache-Control"); ct != "no-store" {
			t.Errorf("%s 응답 Cache-Control = %q", path, ct)
		}
	}
	if got := u.rawCell("SELECT state FROM item WHERE project = '" + testProject + "' AND id = 'w1'"); got != "dropped" {
		t.Errorf("폐기한 w1 = %s", got)
	}
	if got := u.rawCell("SELECT count(*) FROM claim WHERE item_id = 'r1' AND released_at IS NULL"); got != "0" {
		t.Errorf("회수한 r1 의 살아 있는 선점 %s", got)
	}
}

func TestUIRecoverRefusesWhatTheScreenDidNotSee(t *testing.T) {
	u := newRecoverEnv(t)
	admWeb := u.webSession(u.adminID)
	bodies := u.bodies(t)
	stale := map[string]struct {
		patch map[string]any
		code  string
	}{
		"/ui/reclaim":      {map[string]any{"expected_since": "2000-01-01T00:00:00Z"}, "claim_changed"},
		"/ui/lane-release": {map[string]any{"expected_held": false}, "lane_row_changed"},
		"/ui/drop":         {map[string]any{"id": "r1", "expected_state": "open", "expected_holder": ""}, "item_changed"},
	}
	before := u.ledgerPrint()
	for path, c := range stale {
		body := map[string]any{}
		for k, v := range bodies[path] {
			body[k] = v
		}
		for k, v := range c.patch {
			body[k] = v
		}
		w := u.write(http.MethodPost, path, body, uiOpt(admWeb)...)
		e := errorOf(t, w)
		if w.Code != http.StatusConflict || e["code"] != c.code || e["current"] == nil {
			t.Errorf("%s = %d %s - 기대 409 %s 와 지금 상태(current)", path, w.Code, clip(w.Body.String(), 300), c.code)
		}
	}
	if ch := businessChange(before, u.ledgerPrint()); len(ch) != 0 {
		t.Fatalf("낡은 화면의 거절 뒤 바뀐 표 %v", ch)
	}
}

func TestUIRecoverFormChecksComeFirst(t *testing.T) {
	u := newRecoverEnv(t)
	admWeb := u.webSession(u.adminID)
	bodies := u.bodies(t)
	with := func(path string, patch map[string]any, drop ...string) map[string]any {
		b := map[string]any{}
		for k, v := range bodies[path] {
			b[k] = v
		}
		for k, v := range patch {
			b[k] = v
		}
		for _, k := range drop {
			delete(b, k)
		}
		return b
	}
	cases := []struct {
		name, path string
		body       map[string]any
		code       string
	}{
		{"빈 사유", "/ui/reclaim", with("/ui/reclaim", map[string]any{"reason": "  "}), "reason_empty"},
		{"짧은 사유", "/ui/drop", with("/ui/drop", map[string]any{"reason": "짧다"}), "reason_short"},
		{"긴 사유", "/ui/lane-release", with("/ui/lane-release", map[string]any{"reason": strings.Repeat("가", 2001)}), "reason_long"},
		{"본 선점 없음", "/ui/reclaim", with("/ui/reclaim", nil, "expected_since"), "expected_missing"},
		{"본 줄 행 없음", "/ui/lane-release", with("/ui/lane-release", nil, "expected_held"), "expected_missing"},
		{"본 점유자 칸 없음", "/ui/drop", with("/ui/drop", nil, "expected_holder"), "expected_missing"},
		{"줄 행 번호 없음", "/ui/lane-release", with("/ui/lane-release", nil, "row"), "bad_row"},
		{"닫힌 상태를 봤다", "/ui/drop", with("/ui/drop", map[string]any{"expected_state": "done"}), "bad_state"},
	}
	before := u.ledgerPrint()
	for _, c := range cases {
		w := u.write(http.MethodPost, c.path, c.body, uiOpt(admWeb)...)
		if w.Code != http.StatusBadRequest || errorOf(t, w)["code"] != c.code {
			t.Errorf("%s: %d %s - 기대 400 %s", c.name, w.Code, clip(w.Body.String(), 200), c.code)
		}
	}
	if ch := businessChange(before, u.ledgerPrint()); len(ch) != 0 {
		t.Fatalf("꼴 거절 뒤 바뀐 표 %v", ch)
	}
}

// TestUIRecoverReplaysAndRechecks 는 결과 모름 뒤의 같은 키 재시도가 「이미 없다」가 아니라 첫 응답 바이트(Idempotency-Replayed)를
// 받고 원장이 그대로인지, 그리고 그 사이 관리자에서 내려온 주체는 재생도 못 받는지(회수 판정을 지금 주체로 다시 잰다) 잰다.
func TestUIRecoverReplaysAndRechecks(t *testing.T) {
	u := newRecoverEnv(t)
	u.rawExec("INSERT INTO account(id, login, display_name, role, created_at) VALUES (" +
		sqlLit("adm2", "adm2", "adm2", "admin", time.Now().UTC().Format("2006-01-02T15:04:05.000000Z")) + ")")
	adm2 := u.webSession("adm2")
	bodies := u.bodies(t)
	for _, path := range []string{"/ui/reclaim", "/ui/lane-release"} {
		key := withKey("recover-replay" + path)
		first := u.do(http.MethodPost, path, bodies[path], append(uiOpt(adm2), key)...)
		if first.Code != http.StatusOK {
			t.Fatalf("%s 첫 처리 = %d %s", path, first.Code, first.Body.String())
		}
		before := u.ledgerPrint()
		again := u.do(http.MethodPost, path, bodies[path], append(uiOpt(adm2), key)...)
		if again.Code != http.StatusOK || again.Header().Get("Idempotency-Replayed") != "true" || again.Body.String() != first.Body.String() {
			t.Fatalf("%s 같은 키 재시도 = %d %s(재생 %q) - 첫 응답 재생이어야 한다", path, again.Code, again.Body.String(),
				again.Header().Get("Idempotency-Replayed"))
		}
		if ch := businessChange(before, u.ledgerPrint()); len(ch) != 0 {
			t.Errorf("%s 재생이 바꾼 표 %v", path, ch)
		}
	}
	// 강등 뒤 같은 키 - 남의 세션(관리자 기기)을 회수할 수 없는 주체다.
	u.rawExec("UPDATE account SET role = 'member' WHERE id = 'adm2'")
	before := u.ledgerPrint()
	w := u.do(http.MethodPost, "/ui/reclaim", bodies["/ui/reclaim"], append(uiOpt(adm2), withKey("recover-replay/ui/reclaim"))...)
	if w.Code != http.StatusForbidden || errorOf(t, w)["code"] != "reclaim_forbidden" {
		t.Fatalf("강등 뒤 재생 = %d %s - 403 reclaim_forbidden 이어야 한다", w.Code, w.Body.String())
	}
	if ch := businessChange(before, u.ledgerPrint()); len(ch) != 0 {
		t.Errorf("강등 뒤 재생 거절이 바꾼 표 %v", ch)
	}
}

// TestUIRecoverRecordLivesInItsOwnNamespace - 화면 회수 셋의 멱등 기록은 rc 이름 공간(RecoverIdemKey) 아래에만 있다: 주체 범위 키
// 그대로에는 기록이 없다. 옛 판의 미들웨어는 그 키만 찾아 라우팅 전에 재인가 없이 재생한다 - 판을 내렸다 올린 섞인 창에서 강등된
// 주체가 같은 키로 옛 회수 성공을 받지 않게. 같은 원문 키를 다른 쓰기에 쓰면 두 이름 공간을 서로 보고 409 다(어느 쪽이 먼저든).
func TestUIRecoverRecordLivesInItsOwnNamespace(t *testing.T) {
	u := newRecoverEnv(t)
	adm := u.webSession(u.adminID)
	bodies := u.bodies(t)
	first := u.do(http.MethodPost, "/ui/reclaim", bodies["/ui/reclaim"], append(uiOpt(adm), withKey("ns-1"))...)
	if first.Code != http.StatusOK {
		t.Fatalf("회수 = %d %s", first.Code, first.Body.String())
	}
	keys := u.rawCell("SELECT string_agg(key, '|') FROM idempotency WHERE key LIKE '% ns-1'") // 픽스처의 다른 쓰기 기록은 뺀다
	if !strings.HasPrefix(keys, "rc w ") || !strings.HasSuffix(keys, " ns-1") || strings.Contains(keys, "|") {
		t.Fatalf("멱등 기록 키 = %q, 바라는 것 rc 이름 공간 아래 하나(주체 범위 키 그대로에는 없음)", keys)
	}
	// 같은 원문 키 · 다른 쓰기(카드 댓글) - rc 기록을 보고 409, 원장 변화 0.
	before := u.ledgerPrint()
	w := u.do(http.MethodPost, uiActPath, map[string]any{"project": testProject, "id": "r1", "action": "note", "text": "같은 키"},
		append(uiOpt(adm), withKey("ns-1"))...)
	if w.Code != http.StatusConflict {
		t.Fatalf("회수 키를 쓴 댓글 = %d %s, 바라는 것 409", w.Code, w.Body.String())
	}
	if ch := businessChange(before, u.ledgerPrint()); len(ch) != 0 {
		t.Errorf("키 충돌이 바꾼 표 %v", ch)
	}
	// 거꾸로: 댓글이 먼저 쓴 키를 회수에 쓰면 주체 범위 키의 기록과 지문이 달라 409 다.
	if w := u.do(http.MethodPost, uiActPath, map[string]any{"project": testProject, "id": "w1", "action": "note", "text": "먼저 쓴 키"},
		append(uiOpt(adm), withKey("ns-2"))...); w.Code != http.StatusOK {
		t.Fatalf("댓글 = %d %s", w.Code, w.Body.String())
	}
	before = u.ledgerPrint()
	w = u.do(http.MethodPost, "/ui/lane-release", bodies["/ui/lane-release"], append(uiOpt(adm), withKey("ns-2"))...)
	if w.Code != http.StatusConflict {
		t.Fatalf("댓글 키를 쓴 줄 회수 = %d %s, 바라는 것 409", w.Code, w.Body.String())
	}
	if ch := businessChange(before, u.ledgerPrint()); len(ch) != 0 {
		t.Errorf("키 충돌이 바꾼 표 %v", ch)
	}
}

// TestUIProgressReadScope 는 진행 화면 · 판단 목록이 고른 프로젝트만 싣고(남의 프로젝트 행 0), 좌표 없는 읽기 · 없는 프로젝트 ·
// 무인증을 거절하며, 업무 표를 안 바꾸고 자격증명 조각을 안 싣는지 잰다.
func TestUIProgressReadScope(t *testing.T) {
	u := newRecoverEnv(t)
	// 다른 프로젝트에 선점 · 판단을 하나씩 둔다 - 진행 화면에 섞이면 안 된다.
	other := u.rawCell("SELECT id FROM session WHERE project = '" + uiOther + "'")
	u.okBody(t, u.write(http.MethodPost, "/api/v1/items/o1/claim", map[string]any{"project": uiOther, "session_id": other}, u.adm), "남의 선점")
	u.okBody(t, u.write(http.MethodPost, "/api/v1/judgments", map[string]any{"project": uiOther, "session_id": other, "kind": "decision",
		"title": "남의 판단", "body": "남의 일"}, u.adm), "남의 판단")
	before := u.ledgerPrint()
	prog := u.do(http.MethodGet, "/ui/progress.json?project="+testProject, nil, u.aliceWeb)
	judg := u.do(http.MethodGet, "/ui/judgments.json?project="+testProject, nil, u.aliceWeb)
	found := u.do(http.MethodGet, "/ui/judgments.json?project="+testProject+"&q="+"닫음", nil, u.aliceWeb)
	for _, w := range []struct {
		name string
		code int
		body string
	}{{"진행", prog.Code, prog.Body.String()}, {"판단", judg.Code, judg.Body.String()}, {"판단 검색", found.Code, found.Body.String()}} {
		if w.code != http.StatusOK {
			t.Fatalf("%s = %d %s", w.name, w.code, w.body)
		}
		for _, bad := range []string{`"o1"`, "남의 카드", "남의 판단", other} {
			if strings.Contains(w.body, bad) {
				t.Errorf("%s 에 다른 프로젝트의 %q 가 실렸다", w.name, bad)
			}
		}
	}
	var pv struct {
		Project string           `json:"project"`
		Claims  []map[string]any `json:"claims"`
		People  []map[string]any `json:"people"`
	}
	if err := json.Unmarshal(prog.Body.Bytes(), &pv); err != nil || pv.Project != testProject || len(pv.Claims) != 1 || len(pv.People) == 0 {
		t.Fatalf("진행 = %+v %v - cp 의 선점 하나(r1)와 사람 묶음이어야 한다", pv, err)
	}
	var fv struct {
		Results []map[string]any `json:"results"`
	}
	if err := json.Unmarshal(found.Body.Bytes(), &fv); err != nil || len(fv.Results) == 0 {
		t.Errorf("판단 검색 「닫음」 = %s - d1 의 마무리 판단이 나와야 한다", clip(found.Body.String(), 300))
	}
	allowed := map[string]bool{"ref_state": true, "change_set": true, "web_session": true, "machine": true}
	for _, tb := range changedTables(before, u.ledgerPrint()) {
		if !allowed[tb] {
			t.Errorf("진행 화면 읽기가 원장 표 %s 를 바꿨다", tb)
		}
	}
	secrets := []string{"token_hash", "id_hash", "password", "fdd_", "fds_", "fdt_", "email", u.rawCell("SELECT token_prefix FROM machine WHERE id = 'm-a'")}
	for _, b := range []string{prog.Body.String(), judg.Body.String()} {
		for _, s := range secrets {
			if s != "" && strings.Contains(b, s) {
				t.Errorf("진행 화면 데이터에 자격증명 조각 %q 가 실렸다", s)
			}
		}
	}
	for _, c := range []struct {
		name, path string
		opts       []reqOpt
		status     int
	}{
		{"무인증 진행", "/ui/progress.json?project=" + testProject, nil, http.StatusUnauthorized},
		{"무인증 판단", "/ui/judgments.json?project=" + testProject, nil, http.StatusUnauthorized},
		{"프로젝트 없는 진행", "/ui/progress.json", []reqOpt{u.aliceWeb}, http.StatusBadRequest},
		{"프로젝트 없는 판단", "/ui/judgments.json", []reqOpt{u.aliceWeb}, http.StatusBadRequest},
		{"없는 프로젝트 진행", "/ui/progress.json?project=nope", []reqOpt{u.aliceWeb}, http.StatusNotFound},
		{"없는 프로젝트 판단", "/ui/judgments.json?project=nope", []reqOpt{u.aliceWeb}, http.StatusNotFound},
	} {
		if w := u.do(http.MethodGet, c.path, nil, c.opts...); w.Code != c.status {
			t.Errorf("%s = %d %s - 기대 %d", c.name, w.Code, clip(w.Body.String(), 200), c.status)
		}
	}
}

// TestUIDropReplaysAndRechecks - 폐기도 같은 키면 첫 응답을 재생하고(원장 변화 0), 재생은 첫 처리가 함께 닫은 선점의 점유자로 인가를
// 다시 잰다(강등된 주체가 같은 키로 옛 성공을 못 받는다).
func TestUIDropReplaysAndRechecks(t *testing.T) {
	u := newRecoverEnv(t)
	u.rawExec("INSERT INTO account(id, login, display_name, role, created_at) VALUES (" +
		sqlLit("adm2", "adm2", "adm2", "admin", time.Now().UTC().Format("2006-01-02T15:04:05.000000Z")) + ")")
	adm2 := u.webSession("adm2")
	body := map[string]any{"project": testProject, "id": "r1", "reason": "선점째 필요 없어졌다"}
	for k, v := range dropSeen(t, u.env, testProject, "r1", u.aliceWeb) {
		body[k] = v
	}
	if body["expected_holder"] != u.admSess || body["expected_since"] == nil {
		t.Fatalf("카드 상세의 본 선점 = %v, 바라는 것 %s 의 선점과 그 시각", body, u.admSess)
	}
	key := withKey("drop-replay")
	first := u.do(http.MethodPost, "/ui/drop", body, append(uiOpt(adm2), key)...)
	if first.Code != http.StatusOK {
		t.Fatalf("첫 폐기 = %d %s", first.Code, first.Body.String())
	}
	before := u.ledgerPrint()
	again := u.do(http.MethodPost, "/ui/drop", body, append(uiOpt(adm2), key)...)
	if again.Code != http.StatusOK || again.Header().Get("Idempotency-Replayed") != "true" || again.Body.String() != first.Body.String() {
		t.Fatalf("같은 키 재시도 = %d %s(재생 %q) - 첫 응답 재생이어야 한다", again.Code, again.Body.String(), again.Header().Get("Idempotency-Replayed"))
	}
	if ch := businessChange(before, u.ledgerPrint()); len(ch) != 0 {
		t.Errorf("재생이 바꾼 표 %v", ch)
	}
	u.rawExec("UPDATE account SET role = 'member' WHERE id = 'adm2'")
	before = u.ledgerPrint()
	w := u.do(http.MethodPost, "/ui/drop", body, append(uiOpt(adm2), key)...)
	if w.Code != http.StatusForbidden || errorOf(t, w)["code"] != "reclaim_forbidden" {
		t.Fatalf("강등 뒤 재생 = %d %s - 403 reclaim_forbidden 이어야 한다", w.Code, w.Body.String())
	}
	if ch := businessChange(before, u.ledgerPrint()); len(ch) != 0 {
		t.Errorf("강등 뒤 재생 거절이 바꾼 표 %v", ch)
	}
}
