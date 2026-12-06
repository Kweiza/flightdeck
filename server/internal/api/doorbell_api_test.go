package api

import (
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"net/http"
	"net/http/httptest"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/kweiza/flightdeck/internal/auth"
	"github.com/kweiza/flightdeck/internal/judge"
	"github.com/kweiza/flightdeck/internal/model"
	"github.com/kweiza/flightdeck/internal/service"
	"github.com/kweiza/flightdeck/internal/store"
)

// 원장 초인종의 기기 API(PUT /devices/self/sessions · GET /devices/self/attempts · POST /notifications/{id}/delivered)와 스트림 v2 의 plan
// 프레임 · 알림 목록의 전달 칸 · 서버 보드의 보낸 쪽 칩을 조립 서버로 잰다. 시도 행은 SQL 로 심는다(계획기는 service 시험이 잰다).

const (
	bellAgent = "a0a0a0a0a0a0a0a0a0a0a0a0a0a0a0a0"
	bellRun1  = "b1b1b1b1b1b1b1b1b1b1b1b1b1b1b1b1"
	bellRun2  = "b2b2b2b2b2b2b2b2b2b2b2b2b2b2b2b2"
	bellReg   = "0123456789abcdef"
)

// bellFixture 는 기기 스트림 고정물(admin · kim 기기 둘 · lee)에 kim 의 세션 둘(기기 m-kim)을 더한 것이다.
type bellFixture struct {
	*streamFixture
	sk1, sk2 string
}

func newBellFixture(t *testing.T, tune func(*Options), prep func(*env)) *bellFixture {
	t.Helper()
	f := &bellFixture{streamFixture: newStreamFixture(t, tune, prep), sk1: "sess-k1", sk2: "sess-k2"}
	// 등록 단계 전에는 소유자 기기만 세션을 연다 - kim 의 세션은 행으로 심는다(기기 m-kim · 계정은 기기에서).
	f.e.rawExec(`INSERT INTO session(id, project, machine_id, worktree, cc_session_id, state, opened_at, harness, attended)
		SELECT id, ` + sqlLit(testProject) + `, 'm-kim', '/w/' || id, 'cc-' || id, 'active', ` +
		sqlLit(time.Now().UTC().Format(model.StampLayout)) + `, 'claude', true FROM unnest(ARRAY['sess-k1', 'sess-k2']) AS id`)
	return f
}

func ringLedger() reqOpt { return withHeader(model.HeaderRing, model.RingLedger) }

// note 는 tok 의 계정이 세션 없이 카드 item 을 만든다 - 그 계정이 받는 알림 하나(ledger 면 원장 발송)의 번호를 낸다.
func (f *bellFixture) note(t *testing.T, tok, item string, ledger bool) int64 {
	t.Helper()
	opts := []reqOpt{bearer(tok)}
	if ledger {
		opts = append(opts, ringLedger())
	}
	body := f.e.okBody(t, f.e.write(http.MethodPost, "/api/v1/items", map[string]any{
		"project": testProject, "id": item, "title": "t", "body": "b"}, opts...), "새 카드 "+item)
	n, _ := body["notification"].(map[string]any)
	id, ok := n["id"].(float64)
	if !ok {
		t.Fatalf("새 카드 %s 가 알림을 안 실었다: %v", item, body)
	}
	return int64(id)
}

// sessionsBody 는 세션 목록 PUT 본문이다(gen 0 이면 prev 를 앞 세대로 싣는 차지).
func sessionsBody(run string, gen, prev, seq int64, sessions ...string) map[string]any {
	ss := []map[string]any{}
	for _, s := range sessions {
		ss = append(ss, map[string]any{"id": s, "reg": bellReg, "obs": 1})
	}
	b := map[string]any{"agent": bellAgent, "run": run, "gen": gen, "seq": seq, "sessions": ss}
	if gen == 0 {
		b["prev_gen"] = prev
	}
	return b
}

func (f *bellFixture) put(tok string, body map[string]any, opts ...reqOpt) *httptest.ResponseRecorder {
	return f.e.write(http.MethodPut, "/api/v1/devices/self/sessions", body, append([]reqOpt{bearer(tok), ringLedger()}, opts...)...)
}

func (f *bellFixture) mustPut(t *testing.T, tok string, body map[string]any) map[string]any {
	t.Helper()
	return f.e.okBody(t, f.put(tok, body), "세션 목록 PUT")
}

// report 는 tok 기기의 시도 결과 보고다. 논리 키(created_at · round · session)를 안 실은 항목에는 원장 행의 것을 싣는다 - 기기가 GET
// attempts 가 준 값을 되싣는 것과 같다. 원장에 없는 id 에는 꼴만 맞는 자리 값을 싣는다(그 항목은 행 없음으로 갈린다).
func (f *bellFixture) report(tok string, n int64, gen int64, items []map[string]any, opts ...reqOpt) *httptest.ResponseRecorder {
	keyed := make([]map[string]any, len(items))
	for i, it := range items {
		keyed[i] = maps.Clone(it)
		if _, ok := it["created_at"]; ok {
			continue
		}
		row := f.e.rawCell(fmt.Sprintf(`SELECT coalesce((SELECT n.created_at || ' ' || a.round || ' ' || a.session_id FROM notification_attempt a
			JOIN notification n ON n.id = a.notification_id WHERE a.id = %d), '')`, it["id"]))
		created, round, sess := time.Now().UTC().Format(model.StampLayout), "1", "s-none"
		if parts := strings.Fields(row); len(parts) == 3 {
			created, round, sess = parts[0], parts[1], parts[2]
		}
		r, _ := strconv.Atoi(round)
		keyed[i]["created_at"], keyed[i]["round"], keyed[i]["session"] = created, r, sess
	}
	return f.e.write(http.MethodPost, "/api/v1/notifications/"+strconv.FormatInt(n, 10)+"/delivered",
		map[string]any{"agent": bellAgent, "gen": gen, "attempts": keyed}, append([]reqOpt{bearer(tok), ringLedger()}, opts...)...)
}

// item 은 보고 항목 하나다(failed 는 까닭이 있어야 한다 - 소켓 없음으로 싣는다).
func item(id, gen, lease int64, outcome string) map[string]any {
	m := map[string]any{"id": id, "gen": gen, "lease": lease, "outcome": outcome}
	if outcome == model.OutcomeFailed {
		m["why"] = model.WhyDeadNoSocket
	}
	return m
}

// plantAttempt 는 (알림 n, 계정) 쌍의 시도 하나를 심는다 - outcome 이 비면 planned(기한 90초), 아니면 지금 끝난 행이다.
func (f *bellFixture) plantAttempt(t *testing.T, n int64, account, session, machine string, round, rung int, gen, lease int64,
	outcome string) int64 {
	t.Helper()
	now := time.Now().UTC()
	at, exp := now.Format(model.StampLayout), now.Add(90*time.Second).Format(model.StampLayout)
	settled := "NULL"
	if outcome != "" {
		settled = sqlLit(at)
	}
	out := "NULL"
	if outcome != "" {
		out = sqlLit(outcome)
	}
	id, err := strconv.ParseInt(f.e.rawCell(fmt.Sprintf(`INSERT INTO notification_attempt(notification_id, account_id, round, rung, session_id,
		machine_id, chosen_at, lease, holder_gen, leased_at, expires_at, outcome, settled_at) VALUES (%d, %s, %d, %d, %s, %s, %s, %d, %d, %s, %s, %s, %s)
		RETURNING id::text`, n, sqlLit(account), round, rung, sqlLit(session), sqlLit(machine), sqlLit(at), lease, gen, sqlLit(at), sqlLit(exp),
		out, settled)), 10, 64)
	if err != nil {
		t.Fatal(err)
	}
	return id
}

// attemptRows 는 시도 행마다 「id 임대 끝값 까닭 끝난때있음」 이다(id 순) - 거절 앞뒤 대조와 바뀐 행 수 셈의 재료.
func (f *bellFixture) attemptRows() []string {
	raw := f.e.rawCell(`SELECT coalesce(string_agg(id || ' ' || lease || ' ' || coalesce(outcome, '-') || ' ' || coalesce(why, '-') || ' ' ||
		(settled_at IS NOT NULL)::text, '|' ORDER BY id), '') FROM notification_attempt`)
	if raw == "" {
		return nil
	}
	return strings.Split(raw, "|")
}

// changedRows 는 두 대조 사이 바뀐 행 수다.
func changedRows(before, after []string) int {
	n := 0
	for i := range after {
		if i >= len(before) || before[i] != after[i] {
			n++
		}
	}
	return n
}

// errBody 는 오류 본문의 code 와 current 다.
func errBody(t *testing.T, w *httptest.ResponseRecorder) (string, map[string]any) {
	t.Helper()
	var b struct {
		Error struct {
			Code    string         `json:"code"`
			Current map[string]any `json:"current"`
		} `json:"error"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &b); err != nil {
		t.Fatalf("오류 본문을 못 읽었다(%d): %s", w.Code, w.Body.String())
	}
	return b.Error.Code, b.Error.Current
}

func wantErr(t *testing.T, what string, w *httptest.ResponseRecorder, status int, code string) map[string]any {
	t.Helper()
	got, cur := errBody(t, w)
	if w.Code != status || got != code {
		t.Fatalf("%s = %d %s, want %d %s", what, w.Code, w.Body.String(), status, code)
	}
	return cur
}

func idsOf(cur map[string]any) []int64 {
	var out []int64
	xs, _ := cur["attempts"].([]any)
	for _, x := range xs {
		if v, ok := x.(float64); ok {
			out = append(out, int64(v))
		}
	}
	return out
}

func results(t *testing.T, w *httptest.ResponseRecorder) []string {
	t.Helper()
	if w.Code != http.StatusOK {
		t.Fatalf("보고 = %d %s", w.Code, w.Body.String())
	}
	var b model.AttemptReportResults
	if err := json.Unmarshal(w.Body.Bytes(), &b); err != nil {
		t.Fatal(err)
	}
	var out []string
	for _, r := range b.Results {
		out = append(out, r.Result)
	}
	return out
}

// 기기 API 셋은 계정 기기 토큰만이다: 공용 토큰 · 화면 쿠키는 403, 남의 계정 알림은 404, 같은 계정의 다른 기기 시도는 403, 점유가 아닌
// (agent, gen) 은 409, 묶음 안 같은 시도는 400.
func TestDeviceRoutesAuth(t *testing.T) {
	f := newBellFixture(t, nil, nil)
	n := f.note(t, f.kim, "c1", true)
	f.mustPut(t, f.kim, sessionsBody(bellRun1, 0, 0, 1, f.sk1))
	a := f.plantAttempt(t, n, "kim", f.sk1, "m-kim", 1, 1, 1, 1, "")
	ok := []map[string]any{item(a, 1, 1, model.OutcomeDelivered)}
	attempts := "/api/v1/devices/self/attempts?agent=" + bellAgent + "&gen=1"

	// 공용 토큰은 알림 인가(403), 화면 쿠키는 /api/v1 이 쿠키를 안 받는 게이트(401) - 둘 다 처리기 전이다.
	for _, who := range []struct {
		name   string
		opt    reqOpt
		status int
		code   string
	}{{"공용 토큰", bearer(sharedToken), http.StatusForbidden, service.CodeNotificationForbidden},
		{"화면 쿠키", f.e.webSession("kim"), http.StatusUnauthorized, "unauthorized"}} {
		for _, w := range []*httptest.ResponseRecorder{
			f.e.write(http.MethodPut, "/api/v1/devices/self/sessions", sessionsBody(bellRun1, 1, 0, 2, f.sk1), who.opt),
			f.e.do(http.MethodGet, attempts, nil, who.opt),
			f.e.write(http.MethodPost, "/api/v1/notifications/"+strconv.FormatInt(n, 10)+"/delivered",
				map[string]any{"agent": bellAgent, "gen": 1, "attempts": ok}, who.opt),
		} {
			wantErr(t, who.name, w, who.status, who.code)
		}
	}
	before := f.attemptRows()
	wantErr(t, "다른 계정", f.report(f.lee, n, 1, ok), http.StatusNotFound, "not_found")
	if cur := wantErr(t, "같은 계정 다른 기기", f.report(f.kim2, n, 1, ok), http.StatusForbidden, model.CodeAttemptForbidden); !slices.Equal(idsOf(cur),
		[]int64{a}) {
		t.Fatalf("다른 기기 403 의 시도 %v", cur)
	}
	wantErr(t, "점유 아님(보고)", f.report(f.kim, n, 7, ok), http.StatusConflict, model.CodeAgentSuperseded)
	wantErr(t, "점유 아님(목록)", f.e.do(http.MethodGet, "/api/v1/devices/self/attempts?agent="+bellAgent+"&gen=7", nil, bearer(f.kim)),
		http.StatusConflict, model.CodeAgentSuperseded)
	wantErr(t, "묶음 중복", f.report(f.kim, n, 1, []map[string]any{ok[0], ok[0]}), http.StatusBadRequest, model.CodeDupAttempt)
	unkeyed := item(a, 1, 1, model.OutcomeDelivered)
	unkeyed["created_at"], unkeyed["round"], unkeyed["session"] = "", 1, f.sk1
	wantErr(t, "논리 키 없음", f.report(f.kim, n, 1, []map[string]any{unkeyed}), http.StatusBadRequest, model.CodeBadReport)
	if got := f.attemptRows(); !slices.Equal(got, before) {
		t.Fatalf("거절이 시도 행을 바꿨다: %v → %v", before, got)
	}

	page := f.e.okBody(t, f.e.do(http.MethodGet, attempts, nil, bearer(f.kim)), "시도 목록")
	if xs, _ := page["attempts"].([]any); len(xs) != 1 || xs[0].(map[string]any)["id"] != float64(a) {
		t.Fatalf("시도 목록 %v", page)
	}
	if got := results(t, f.report(f.kim, n, 1, ok)); !slices.Equal(got, []string{model.ReportSettled}) {
		t.Fatalf("보고 결과 %v", got)
	}
}

// 세션 목록 PUT 의 거절은 까닭이 된 세션을 error.current.sessions 로 짚는다(agent 가 그것만 빼고 곧 다시 보낸다): 403 은 같은 계정 다른
// 기기의 세션, 400 은 꼴이 틀리거나 관측이 되감긴 세션(긴 id 는 judge.SessionRef 로 잘라). 남의 계정 세션은 짚지 않고 200 unknown 이다
// (원장에 없는 세션처럼 - 있음을 알리지 않는다). 목록 전체의 꼴(run 따위)은 짚을 세션이 없다. 거절은 모두 쓰기 0 이다.
func TestPutSessionsNamesSessions(t *testing.T) {
	f := newBellFixture(t, nil, nil)
	f.e.rawExec(`INSERT INTO session(id, project, machine_id, worktree, cc_session_id, state, opened_at, harness, attended)
		VALUES ('sess-k9', ` + sqlLit(testProject) + `, 'm-kim2', '/w/k9', 'cc-k9', 'active', ` + sqlLit(time.Now().UTC().Format(model.StampLayout)) +
		`, 'claude', true), ('sess-l1', ` + sqlLit(testProject) + `, 'm-lee', '/w/l1', 'cc-l1', 'active', ` +
		sqlLit(time.Now().UTC().Format(model.StampLayout)) + `, 'claude', true)`)
	sessionsOf := func(cur map[string]any) []string {
		var out []string
		xs, _ := cur["sessions"].([]any)
		for _, x := range xs {
			v, _ := x.(string)
			out = append(out, v)
		}
		return out
	}
	rows := func() string {
		return f.e.rawCell(`SELECT (SELECT count(*) FROM device_report) || '/' || (SELECT count(*) FROM device_session)`)
	}

	cur := wantErr(t, "다른 기기 세션", f.put(f.kim, sessionsBody(bellRun1, 0, 0, 1, f.sk1, "sess-k9", "sess-l1")), http.StatusForbidden,
		model.CodeSessionForbidden)
	if got := sessionsOf(cur); !slices.Equal(got, []string{"sess-k9"}) {
		t.Fatalf("403 이 짚은 세션 %v, want [sess-k9]", got)
	}
	if got := rows(); got != "0/0" {
		t.Fatalf("403 인데 행 %s", got)
	}

	body := f.mustPut(t, f.kim, sessionsBody(bellRun1, 0, 0, 1, f.sk1, "sess-l1"))
	if xs, _ := body["unknown"].([]any); len(xs) != 1 || xs[0] != "sess-l1" || body["accepted"] != float64(1) {
		t.Fatalf("남의 계정 세션 PUT %v(기대 unknown [sess-l1] · accepted 1)", body)
	}
	if got := rows(); got != "1/1" {
		t.Fatalf("남의 계정 세션을 적었다: 행 %s", got)
	}

	long := strings.Repeat("x", 300)
	bad := sessionsBody(bellRun1, 1, 0, 2, f.sk1, f.sk2, "bad id", long)
	bad["sessions"].([]map[string]any)[1]["reg"] = "x"
	cur = wantErr(t, "세션 꼴", f.put(f.kim, bad), http.StatusBadRequest, model.CodeBadSessions)
	if got, want := sessionsOf(cur), []string{f.sk2, "bad id", judge.SessionRef(long)}; !slices.Equal(got, want) || len(got[2]) >= len(long) {
		t.Fatalf("400 이 짚은 세션 %q, want %q", got, want)
	}
	whole := sessionsBody(bellRun1, 1, 0, 2, f.sk1)
	whole["run"] = "x"
	if cur = wantErr(t, "목록 꼴", f.put(f.kim, whole), http.StatusBadRequest, model.CodeBadSessions); cur != nil {
		t.Fatalf("목록 전체의 꼴이 세션을 짚었다: %v", cur)
	}

	obs := func(seq int64, n int) map[string]any {
		b := sessionsBody(bellRun1, 1, 0, seq, f.sk1, f.sk2)
		for _, s := range b["sessions"].([]map[string]any) {
			if s["id"] == f.sk2 {
				s["obs"] = n
			}
		}
		return b
	}
	f.mustPut(t, f.kim, obs(3, 5))
	before := f.e.rawCell(`SELECT string_agg(session_id || ' ' || obs || ' ' || observed_at, '|' ORDER BY session_id) FROM device_session`)
	cur = wantErr(t, "관측 되감김", f.put(f.kim, obs(4, 2)), http.StatusBadRequest, model.CodeBadSessions)
	if got := sessionsOf(cur); !slices.Equal(got, []string{f.sk2}) {
		t.Fatalf("되감김이 짚은 세션 %v, want [%s]", got, f.sk2)
	}
	if after := f.e.rawCell(`SELECT string_agg(session_id || ' ' || obs || ' ' || observed_at, '|' ORDER BY session_id) FROM device_session`); after != before {
		t.Fatalf("400 인데 관측 행이 바뀌었다: %s → %s", before, after)
	}
}

// 코드마다 바뀐 행 수: 200 은 받은 항목만(stale 섞임은 유효 항목만), 403 · 404 · 409 는 묶음 전부 0행이다.
func TestReportRowsChanged(t *testing.T) {
	f := newBellFixture(t, nil, nil)
	n := f.note(t, f.kim, "c1", true)
	nLee := f.note(t, f.lee, "c2", true)
	f.mustPut(t, f.kim, sessionsBody(bellRun1, 0, 0, 1, f.sk1, f.sk2))
	a1 := f.plantAttempt(t, n, "kim", f.sk1, "m-kim", 1, 1, 1, 1, "")
	a2 := f.plantAttempt(t, n, "kim", f.sk2, "m-kim", 1, 1, 1, 1, "")
	done := f.plantAttempt(t, n, "kim", "s-done", "m-kim", 1, 5, 1, 1, model.OutcomeDelivered)
	other := f.plantAttempt(t, n, "kim", "s-other", "m-kim2", 1, 5, 1, 1, "")
	leeA := f.plantAttempt(t, nLee, "lee", "s-lee", "m-lee", 1, 1, 1, 1, "")

	for _, c := range []struct {
		name   string
		items  []map[string]any
		status int
		code   string
	}{
		{"남의 계정 시도가 섞임", []map[string]any{item(a1, 1, 1, "delivered"), item(leeA, 1, 1, "delivered")}, http.StatusNotFound, "not_found"},
		{"다른 기기 시도가 섞임", []map[string]any{item(a1, 1, 1, "delivered"), item(other, 1, 1, "delivered")}, http.StatusForbidden,
			model.CodeAttemptForbidden},
		{"다른 끝값이 섞임", []map[string]any{item(a1, 1, 1, "delivered"), item(done, 1, 1, "failed")}, http.StatusConflict,
			model.CodeAttemptSettled},
	} {
		before := f.attemptRows()
		wantErr(t, c.name, f.report(f.kim, n, 1, c.items), c.status, c.code)
		if got := changedRows(before, f.attemptRows()); got != 0 {
			t.Fatalf("%s: %d 행이 바뀌었다", c.name, got)
		}
	}
	before := f.attemptRows()
	wantErr(t, "점유 아님", f.report(f.kim, n, 2, []map[string]any{item(a1, 1, 1, "delivered")}), http.StatusConflict, model.CodeAgentSuperseded)
	if got := changedRows(before, f.attemptRows()); got != 0 {
		t.Fatalf("409 점유 아님: %d 행", got)
	}
	got := results(t, f.report(f.kim, n, 1, []map[string]any{item(a1, 1, 9, "delivered"), item(a2, 1, 1, "failed"), item(done, 1, 1, "delivered")}))
	if !slices.Equal(got, []string{model.ReportStale, model.ReportSettled, model.ReportUnchanged}) {
		t.Fatalf("섞인 묶음 결과 %v", got)
	}
	if got := changedRows(before, f.attemptRows()); got != 1 {
		t.Fatalf("200 의 바뀐 행 %d(유효 항목 하나)", got)
	}
}

// 같은 키의 재시도는 저장한 응답의 재생이 아니다 - ①~③ 을 지금 다시 잰다: 그대로면 업무 멱등(unchanged), 점유가 바뀌면 409, 토큰이
// 철회되면 401. 어느 쪽도 행을 안 바꾼다.
func TestReportReplayReauth(t *testing.T) {
	f := newBellFixture(t, nil, nil)
	n := f.note(t, f.kim, "c1", true)
	f.mustPut(t, f.kim, sessionsBody(bellRun1, 0, 0, 1, f.sk1))
	a := f.plantAttempt(t, n, "kim", f.sk1, "m-kim", 1, 1, 1, 1, "")
	items := []map[string]any{item(a, 1, 1, model.OutcomeDelivered)}
	key := withKey("replay-report")
	if got := results(t, f.report(f.kim, n, 1, items, key)); !slices.Equal(got, []string{model.ReportSettled}) {
		t.Fatalf("첫 보고 %v", got)
	}
	if got := results(t, f.report(f.kim, n, 1, items, key)); !slices.Equal(got, []string{model.ReportUnchanged}) {
		t.Fatalf("같은 키 재시도 %v(저장한 settled 의 재생이 아니라 지금 다시 잰 unchanged)", got)
	}
	f.mustPut(t, f.kim, sessionsBody(bellRun2, 0, 1, 1, f.sk1))
	before := f.attemptRows()
	wantErr(t, "점유 바뀐 뒤 같은 키", f.report(f.kim, n, 1, items, key), http.StatusConflict, model.CodeAgentSuperseded)
	f.e.rawExec("UPDATE machine SET revoked_at = " + sqlLit(time.Now().UTC().Format(model.StampLayout)) + " WHERE id = 'm-kim'")
	if w := f.report(f.kim, n, 1, items, key); w.Code != http.StatusUnauthorized {
		t.Fatalf("철회 뒤 같은 키 = %d %s", w.Code, w.Body.String())
	}
	if got := f.attemptRows(); !slices.Equal(got, before) {
		t.Fatalf("재시도 거절이 행을 바꿨다: %v → %v", before, got)
	}
}

// 보고가 전역 쓰기 잠금을 기다리는 사이 주체의 사실이 바뀌면(문 앞 게이트는 옛 사실로 지났다) 잠금 안의 재판정이 지금 사실로 가른다:
// 토큰 교체 · 계정 끄기는 401 이고 행은 그대로다. 역할 바꾸기는 알림 인가(service.CanUseNotifications - 계정 기기 토큰인가만 본다)를
// 바꾸지 않으므로 보고가 선다 - 잠금 안의 재판정은 다시 읽은 주체(역할만 새로 읽는다)로 같은 인가를 다시 잰다.
func TestReportFactsChangeInLock(t *testing.T) {
	for _, c := range []struct {
		name   string
		change func(f *bellFixture) string
		want   int
	}{
		{"토큰 교체", func(f *bellFixture) string {
			fresh, err := auth.NewToken(auth.DeviceToken)
			if err != nil {
				t.Fatal(err)
			}
			return "UPDATE machine SET token_hash = " + sqlLit(auth.Hash(fresh)) + " WHERE id = 'm-kim'"
		}, http.StatusUnauthorized},
		{"계정 끄기", func(*bellFixture) string {
			return "UPDATE account SET disabled_at = " + sqlLit(time.Now().UTC().Format(model.StampLayout)) + " WHERE id = 'kim'"
		}, http.StatusUnauthorized},
		{"역할 바꾸기", func(*bellFixture) string {
			return "UPDATE account SET role = " + sqlLit(auth.RoleAdmin) + " WHERE id = 'kim'"
		}, http.StatusOK},
	} {
		t.Run(c.name, func(t *testing.T) {
			f := newBellFixture(t, nil, nil)
			n := f.note(t, f.kim, "c1", true)
			f.mustPut(t, f.kim, sessionsBody(bellRun1, 0, 0, 1, f.sk1))
			a := f.plantAttempt(t, n, "kim", f.sk1, "m-kim", 1, 1, 1, 1, "")
			before := f.attemptRows()

			held, release, txDone := make(chan struct{}), make(chan struct{}), make(chan error, 1)
			go func() {
				txDone <- f.e.st.Tx(context.Background(), func(*store.Tx) error {
					close(held)
					<-release
					return nil
				})
			}()
			<-held
			got := make(chan *httptest.ResponseRecorder, 1)
			go func() { got <- f.report(f.kim, n, 1, []map[string]any{item(a, 1, 1, model.OutcomeDelivered)}) }()
			deadline := time.Now().Add(10 * time.Second)
			for f.e.rawCell(`SELECT count(*) FROM pg_locks WHERE locktype = 'advisory' AND NOT granted`) == "0" {
				if time.Now().After(deadline) {
					close(release)
					t.Fatal("보고가 전역 잠금을 기다리지 않았다")
				}
				time.Sleep(5 * time.Millisecond)
			}
			f.e.rawExec(c.change(f))
			close(release)
			if err := <-txDone; err != nil {
				t.Fatal(err)
			}
			w := <-got
			if w.Code != c.want {
				t.Fatalf("잠금 안 %s 뒤 보고 = %d %s(기대 %d)", c.name, w.Code, w.Body.String(), c.want)
			}
			if rows := f.attemptRows(); (c.want == http.StatusOK) == slices.Equal(rows, before) {
				t.Fatalf("%d 인데 행: %v → %v", w.Code, before, rows)
			}
		})
	}
}

// 403 · 409 본문의 시도 id 는 계정 단계(①)를 지난 자기 계정 시도뿐이다 - 남의 계정 시도가 섞인 묶음은 404 이고 어떤 id 도 안 싣는다(오라클 아님).
func TestReportBodiesNameAttempts(t *testing.T) {
	f := newBellFixture(t, nil, nil)
	n := f.note(t, f.kim, "c1", true)
	nLee := f.note(t, f.lee, "c2", true)
	f.mustPut(t, f.kim, sessionsBody(bellRun1, 0, 0, 1, f.sk1))
	f.mustPut(t, f.kim2, sessionsBody(bellRun1, 0, 0, 1))
	mine := f.plantAttempt(t, n, "kim", f.sk1, "m-kim", 1, 1, 1, 1, "")
	done := f.plantAttempt(t, n, "kim", f.sk2, "m-kim", 1, 1, 1, 1, model.OutcomeDelivered)
	leeA := f.plantAttempt(t, nLee, "lee", "s-lee", "m-lee", 1, 1, 1, 1, "")

	cur := wantErr(t, "다른 기기", f.report(f.kim2, n, 1, []map[string]any{item(mine, 1, 1, "delivered")}), http.StatusForbidden,
		model.CodeAttemptForbidden)
	if got := idsOf(cur); !slices.Equal(got, []int64{mine}) {
		t.Fatalf("403 의 시도 %v, want [%d]", got, mine)
	}
	cur = wantErr(t, "다른 끝값", f.report(f.kim, n, 1, []map[string]any{item(mine, 1, 1, "delivered"), item(done, 1, 1, "failed")}),
		http.StatusConflict, model.CodeAttemptSettled)
	if got := idsOf(cur); !slices.Equal(got, []int64{done}) {
		t.Fatalf("409 의 시도 %v, want [%d]", got, done)
	}
	w := f.report(f.kim, n, 1, []map[string]any{item(done, 1, 1, "failed"), item(leeA, 1, 1, "delivered")})
	cur = wantErr(t, "남의 계정 시도 섞임", w, http.StatusNotFound, "not_found")
	// 요청 번호(request_id)는 글자 · 숫자가 섞인 임의 값이라 빼고, 사람이 읽는 칸에서 시도 번호를 낱말로 찾는다.
	var eb struct {
		Error struct{ Message, Guidance string } `json:"error"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &eb); err != nil {
		t.Fatal(err)
	}
	for _, id := range []int64{done, leeA} {
		if cur != nil || regexp.MustCompile(`(^|\D)`+strconv.FormatInt(id, 10)+`(\D|$)`).MatchString(eb.Error.Message+" "+eb.Error.Guidance) {
			t.Fatalf("404 본문이 시도 %d 를 싣는다: %s", id, w.Body.String())
		}
	}
}

// plan 프레임은 id 줄이 없고(알림 커서를 안 움직인다), 그 기기의 구독만 받으며, notify 깨움과 따로 온다 - notify 와 같은 프레임마다의 재인가
// 관문을 지난다(인가가 낡은 동안 깨워도 다음 성공 재인가 뒤에야 나간다).
func TestStreamPlanFrame(t *testing.T) {
	g := &stepGate{}
	f := newStreamFixture(t, func(o *Options) { o.Heartbeat = time.Second; o.Authenticator = g }, func(e *env) {
		g.inner = auth.NewGate(auth.ModeTransition, sharedToken, e.st, nil)
	})
	kim, _ := f.open(t, f.kim)
	kim2, _ := f.open(t, f.kim2)

	f.e.srv.hub.WakePlan([]string{"m-kim"})
	fr := kim.next(t, "plan", 2*time.Second)
	if fr.kind() != model.StreamFramePlan || fr.id != "" || strings.Contains(fr.raw, "id:") || fr.raw != "data: {\"kind\":\"plan\"}\n" {
		t.Fatalf("plan 프레임 %q", fr.raw)
	}
	kim2.quiet(t, "다른 기기의 plan", 300*time.Millisecond)
	kim.quiet(t, "plan 은 notify 를 안 부른다", 300*time.Millisecond)
	n := f.ring(t, f.kim2, "c-notify")
	for _, d := range []*devStream{kim, kim2} {
		if fr := d.next(t, "notify", 2*time.Second); fr.kind() != model.StreamFrameNotify || fr.id != strconv.FormatInt(n, 10) {
			t.Fatalf("notify 깨움의 프레임 %q", fr.raw)
		}
	}
	kim.quiet(t, "notify 는 plan 을 안 부른다", 300*time.Millisecond)

	failed, release := make(chan struct{}), make(chan struct{})
	var state atomic.Int32
	state.Store(1)
	g.set(func(req auth.Request) {
		if req.Authorization == "Bearer "+f.kim && state.CompareAndSwap(2, 0) {
			<-release
		}
	}, func(req auth.Request, dd auth.Decision) auth.Decision {
		if req.Authorization == "Bearer "+f.kim && state.CompareAndSwap(1, 2) {
			close(failed)
			return auth.Decision{Unavailable: true, Reason: "시험이 꾸민 원장 장애"}
		}
		return dd
	})
	recv(t, "박자 재인가 실패", failed, 3*time.Second)
	f.e.srv.hub.WakePlan([]string{"m-kim"})
	kim.quiet(t, "인가가 낡은 동안의 plan", 300*time.Millisecond)
	close(release)
	if fr := kim.next(t, "재인가 성공 뒤 plan", 3*time.Second); fr.kind() != model.StreamFramePlan {
		t.Fatalf("재인가 뒤 프레임 %q", fr.raw)
	}
}

// /healthz 의 device_stream_v 와 스트림 ready.v 가 둘 다 2 다(agent 가 이 판에서만 세션 목록을 보낸다).
func TestHealthzStreamV2(t *testing.T) {
	f := newStreamFixture(t, nil, nil)
	if v := decodeBody(t, f.e.do(http.MethodGet, "/healthz", nil))["device_stream_v"]; v != float64(2) {
		t.Fatalf("healthz device_stream_v = %v", v)
	}
	_, ready := f.open(t, f.kim)
	if ready.data["v"] != float64(2) {
		t.Fatalf("ready.v = %v", ready.data["v"])
	}
}

// 알림 목록 · 하나 · 미확인 목록의 항목은 받는 계정 자기 몫의 전달 칸을 싣는다: ring_by · delivery(밖 발송이면 null) · delivered_at ·
// delivered_rung(전달 없으면 null).
func TestNotificationDeliveryFields(t *testing.T) {
	f := newBellFixture(t, nil, nil)
	nDel := f.note(t, f.kim, "c-del", true)
	nWait := f.note(t, f.kim, "c-wait", true)
	nOut := f.note(t, f.kim, "c-out", false)
	nOld := f.note(t, f.kim, "c-old", true)
	f.e.rawExec(fmt.Sprintf(`UPDATE notification SET created_at = %s WHERE id = %d`,
		sqlLit(time.Now().UTC().Add(-20*time.Minute).Format(model.StampLayout)), nOld))
	f.plantAttempt(t, nDel, "kim", f.sk1, "m-kim", 1, 3, 1, 1, model.OutcomeDelivered)
	f.plantAttempt(t, nOld, "kim", f.sk1, "m-kim", 1, 5, 1, 1, model.OutcomeDelivered)
	settled := f.e.rawCell(fmt.Sprintf(`SELECT settled_at FROM notification_attempt WHERE notification_id = %d`, nDel))

	byID := map[int64]map[string]any{}
	list := f.e.okBody(t, f.e.do(http.MethodGet, "/api/v1/notifications?state=unacked", nil, bearer(f.kim)), "미확인 목록")
	for _, x := range list["notifications"].([]any) {
		m := x.(map[string]any)
		byID[int64(m["id"].(float64))] = m
	}
	state := func(n int64) any {
		d, _ := byID[n]["delivery"].(map[string]any)
		if d == nil {
			return nil
		}
		return d["state"]
	}
	// delivered_at 은 시각(RFC 3339)이라 소수부 끝 0 을 떼어 낸다 - 글이 아니라 순간을 맞댄다.
	sameInstant := func(v any, stamp string) bool {
		s, _ := v.(string)
		a, errA := time.Parse(time.RFC3339Nano, s)
		b, errB := time.Parse(model.StampLayout, stamp)
		return errA == nil && errB == nil && a.Equal(b)
	}
	if m := byID[nDel]; m["ring_by"] != model.RingLedger || state(nDel) != model.DeliveryDelivered || !sameInstant(m["delivered_at"], settled) ||
		m["delivered_rung"] != float64(3) {
		t.Fatalf("전달된 항목 %v (settled %s)", m, settled)
	}
	if m := byID[nWait]; state(nWait) != model.DeliveryWaiting || m["delivered_at"] != nil || m["delivered_rung"] != nil {
		t.Fatalf("전달 대기 항목 %v", m)
	}
	if m := byID[nOut]; m["ring_by"] != model.RingOutside || m["delivery"] != nil || m["delivered_at"] != nil || m["delivered_rung"] != nil {
		t.Fatalf("밖 발송 항목 %v", m)
	}
	if d, _ := byID[nOld]["delivery"].(map[string]any); d == nil || d["state"] != model.DeliveryUnread || d["minutes"] != float64(20) {
		t.Fatalf("안 읽힘 항목 %v", byID[nOld])
	}
	one := f.e.okBody(t, f.e.do(http.MethodGet, "/api/v1/notifications/"+strconv.FormatInt(nDel, 10), nil, bearer(f.kim)), "하나")
	if m, _ := one["notification"].(map[string]any); m == nil || m["delivered_rung"] != float64(3) || m["ring_by"] != model.RingLedger {
		t.Fatalf("하나 = %v", one)
	}
}

// 서버 보드의 보낸 쪽 칩: 보는 계정이 사람으로 보낸 원장 알림만, 카드마다 나쁜 쪽 하나, 머리는 카드 장 수, 받은 기기 · 세션은 안 싣는다.
// 작업자 세션이 낸 알림(actor_session 있음 - 닫을 차례 등) · 밖 발송은 빠진다.
func TestBoardChipsSender(t *testing.T) {
	u := newUIEnv(t)
	alice := u.rawCell("SELECT id FROM account WHERE login = 'alice'")
	old := time.Now().UTC().Add(-20 * time.Minute).Format(model.StampLayout)
	plant := func(item, ring, actorSession string, created string, accounts ...string) int64 {
		as := "NULL"
		if actorSession != "" {
			as = sqlLit(actorSession)
		}
		id, err := strconv.ParseInt(u.rawCell(fmt.Sprintf(`INSERT INTO notification(project, item_id, kind, rule, actor, actor_session, ring_by, created_at)
			VALUES (%s, %s, 'comment', 'creator', %s, %s, %s, %s) RETURNING id::text`, sqlLit(testProject), sqlLit(item), sqlLit(alice), as,
			sqlLit(ring), sqlLit(created))), 10, 64)
		if err != nil {
			t.Fatal(err)
		}
		for _, a := range accounts {
			u.rawExec(fmt.Sprintf(`INSERT INTO notification_target(notification_id, account_id, project, item_id) VALUES (%d, %s, %s, %s)`,
				id, sqlLit(a), sqlLit(testProject), sqlLit(item)))
		}
		return id
	}
	delivered := func(n int64, account string) {
		at := time.Now().UTC().Format(model.StampLayout)
		u.rawExec(fmt.Sprintf(`INSERT INTO notification_attempt(notification_id, account_id, round, rung, session_id, machine_id, chosen_at, lease,
			holder_gen, leased_at, expires_at, outcome, settled_at) VALUES (%d, %s, 1, 1, 'sess-hidden', 'm-hidden', %s, 1, 1, %s, %s, 'delivered', %s)`,
			n, sqlLit(account), sqlLit(at), sqlLit(at), sqlLit(at), sqlLit(at)))
	}
	both := plant("w1", model.RingLedger, "", old, u.adminID, alice) // 한 카드 대상 둘 - 둘 다 안 읽힘
	delivered(both, u.adminID)
	delivered(both, alice)
	plant("h2", model.RingLedger, "", old, u.adminID)               // 전달 대기
	plant("h1", model.RingLedger, "worker-session", old, u.adminID) // 작업자 세션이 낸 것 - 빠진다
	plant("r1", model.RingOutside, "", old, u.adminID)              // 밖 발송 - 빠진다

	w := u.do(http.MethodGet, "/ui/board.json?project="+testProject, nil, u.aliceWeb)
	if w.Code != http.StatusOK {
		t.Fatalf("board.json = %d %s", w.Code, w.Body.String())
	}
	var v struct {
		Sent json.RawMessage `json:"sent"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &v); err != nil {
		t.Fatal(err)
	}
	var sent struct {
		Unread  int               `json:"unread"`
		Waiting int               `json:"waiting"`
		Cards   map[string]string `json:"cards"`
		Clipped bool              `json:"clipped"`
	}
	if err := json.Unmarshal(v.Sent, &sent); err != nil {
		t.Fatalf("sent = %s: %v", v.Sent, err)
	}
	keys := make([]string, 0, len(sent.Cards))
	for k := range sent.Cards {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	if sent.Unread != 1 || sent.Waiting != 1 || sent.Clipped || !slices.Equal(keys, []string{"h2", "w1"}) ||
		sent.Cards["w1"] != model.DeliveryUnread || sent.Cards["h2"] != model.DeliveryWaiting {
		t.Fatalf("보낸 쪽 집계 %s", v.Sent)
	}
	for _, leak := range []string{"sess-hidden", "m-hidden", "worker-session"} {
		if strings.Contains(w.Body.String(), leak) {
			t.Fatalf("보드가 받은 쪽 기기 · 세션(%s)을 낸다", leak)
		}
	}
	if b := u.okBody(t, u.do(http.MethodGet, "/ui/board.json?project="+testProject, nil, u.adm), "공용 기기 칸반"); b["sent"] == nil {
		// 관리자 기기도 계정이 있다 - 보낸 것이 없을 뿐 null 이 아니다
		t.Fatalf("계정 있는 주체의 sent 가 null 이다: %v", b["sent"])
	}
}

// 기기 API 응답에는 소켓 · 모드 칸이 없다(받는 곳은 기기 안의 일이다).
func TestDeviceAPINoSocketKeys(t *testing.T) {
	f := newBellFixture(t, nil, nil)
	n := f.note(t, f.kim, "c1", true)
	put := f.put(f.kim, sessionsBody(bellRun1, 0, 0, 1, f.sk1))
	a := f.plantAttempt(t, n, "kim", f.sk1, "m-kim", 1, 1, 1, 1, "")
	list := f.e.do(http.MethodGet, "/api/v1/devices/self/attempts?agent="+bellAgent+"&gen=1", nil, bearer(f.kim))
	rep := f.report(f.kim, n, 1, []map[string]any{item(a, 1, 1, model.OutcomeDelivered)})
	for what, w := range map[string]*httptest.ResponseRecorder{"PUT sessions": put, "GET attempts": list, "POST delivered": rep} {
		if w.Code != http.StatusOK {
			t.Fatalf("%s = %d %s", what, w.Code, w.Body.String())
		}
		var v any
		if err := json.Unmarshal(w.Body.Bytes(), &v); err != nil {
			t.Fatal(err)
		}
		keys := map[string]bool{}
		var walk func(any)
		walk = func(x any) {
			switch y := x.(type) {
			case map[string]any:
				for k, e := range y {
					keys[k] = true
					walk(e)
				}
			case []any:
				for _, e := range y {
					walk(e)
				}
			}
		}
		walk(v)
		if len(keys) == 0 {
			t.Fatalf("%s 응답에 칸이 없다: %s", what, w.Body.String())
		}
		for _, k := range []string{"socket", "mode", "sock_id", "seen_at"} {
			if keys[k] {
				t.Fatalf("%s 응답에 %q 칸이 있다: %s", what, k, w.Body.String())
			}
		}
	}
}

// 옛 받는 곳 PUT(/sessions/{id}/inbox - 옛 훅 · Python 보드의 길)은 기기 세션 목록과 함께 그대로 산다(걷기는 뒤 카드).
func TestLegacyInboxPutKept(t *testing.T) {
	f := newBellFixture(t, nil, nil)
	f.mustPut(t, f.kim, sessionsBody(bellRun1, 0, 0, 1, f.sk1))
	f.e.okBody(t, f.e.write(http.MethodPut, "/api/v1/sessions/"+f.sk1+"/inbox", map[string]any{
		"socket": "/tmp/fd-test/inbox.sock", "mode": "bypassPermissions"}, bearer(f.kim)), "옛 받는 곳 적기")
	ib := f.e.okBody(t, f.e.do(http.MethodGet, "/api/v1/inbox?project="+testProject, nil, bearer(f.kim)), "옛 받는 곳 읽기")
	rows, _ := ib["inbox"].([]any)
	if len(rows) != 1 || rows[0].(map[string]any)["session_id"] != f.sk1 {
		t.Fatalf("옛 받는 곳 = %v", ib)
	}
	if n := f.e.rawCell("SELECT count(*) FROM device_session WHERE session_id = " + sqlLit(f.sk1)); n != "1" {
		t.Fatalf("기기 세션 목록 행 %s", n)
	}
}
