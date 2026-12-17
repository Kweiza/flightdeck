package api

import (
	"net/http"
	"net/http/httptest"
	"net/url"
	"path"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/kweiza/flightdeck/internal/board"
	"github.com/kweiza/flightdeck/internal/model"
	"github.com/kweiza/flightdeck/internal/screen"
	"github.com/kweiza/flightdeck/internal/service"
	"github.com/kweiza/flightdeck/internal/store"
)

// 서버 보드의 대시보드(/ui/stats.json - service.Dashboard)를 잰다.

// statsOf 는 GET /ui/stats.json 의 본문이다(200 이 아니면 실패).
func (u uiEnv) statsOf(t *testing.T, project, query string) map[string]any {
	t.Helper()
	return u.okBody(t, u.do(http.MethodGet, "/ui/stats.json?project="+project+query, nil, u.aliceWeb), "stats.json"+query)
}

// statsTilesMatch 는 대시보드 vs 의 타일 수가 같은 거르기의 표 카드 집합 vw(query.json, done=500 - 마지막 판단 칸을 싣는다)에서 센 수와 같은지,
// 그리고 타일의 질의로 표(query.json)를 열면 그 수의 카드가 나오는지 잰다(막힘은 열린 카드 중 마지막 판단이 blocked 인 것).
func (u uiEnv) statsTilesMatch(t *testing.T, name string, vs, vw map[string]any) {
	t.Helper()
	blocked := func(c map[string]any) bool {
		j, _ := c["last_judgment"].(map[string]any)
		return c["column"] != board.ColumnDone && j != nil && j["kind"] == string(model.JudgmentBlocked)
	}
	hit := map[string]func(map[string]any) bool{
		service.TileOpen:    func(c map[string]any) bool { return c["column"] != board.ColumnDone },
		service.TileRunning: func(c map[string]any) bool { return c["column"] == board.ColumnRunning },
		service.TileHuman:   func(c map[string]any) bool { return c["column"] == board.ColumnHuman },
		service.TileBlocked: blocked,
	}
	tiles := rows(vs, "tiles")
	if len(tiles) != len(hit) {
		t.Fatalf("%s: 타일 %d 개 - %d 개여야 한다: %v", name, len(tiles), len(hit), tiles)
	}
	for _, tl := range tiles {
		key := tl["key"].(string)
		want := 0
		for _, c := range rows(vw, "cards") {
			if hit[key](c) {
				want++
			}
		}
		if tl["count"] != float64(want) {
			t.Errorf("%s: 타일 %s 수 %v - 표 카드 집합에서 센 수 %d 여야 한다", name, key, tl["count"], want)
		}
		q, _ := tl["query"].(string)
		if q == "" {
			if want != 0 {
				t.Errorf("%s: 타일 %s 에 표 질의가 없는데 수가 %d 다", name, key, want)
			}
			continue
		}
		_, vt := u.queryIDs(t, "/ui/query.json?"+q+"&done=500", u.aliceWeb)
		n := 0
		for _, c := range rows(vt, "cards") {
			if key != service.TileBlocked || blocked(c) {
				n++
			}
		}
		if n != want {
			t.Errorf("%s: 타일 %s 의 질의 %q 로 연 표의 카드 %d 장 - 타일 수 %d 와 같아야 한다", name, key, q, n, want)
		}
	}
}

// 대시보드의 차트를 원장에 바로 세운 값으로 잰다(기간 3일 · 서울 날 경계, 모든 시각은 「어제」 안 - 자정 언저리에 돌아도 같은 날이다):
//
//   - V1: w1 진입 T1 → 「사람 차례로 옮김」 노트(T1 - 진입 자신의 자취, 안 센다) · 댓글 T1+10분(600초), h2 진입 T2 → 댓글 T2+60분(3600초), w1 다시
//     진입 T3 → 세션 노트 T3+30초(사람 아님) · 댓글 T3+1분(60초), h1 진입 T2+1시간 → 답 없음. 답한 셋 [60, 600, 3600] 의 p50 = 600 ·
//     p90 = 600 + 0.8·3000 = 3000 (스펙 V1 정의를 손으로 센 값). 다른 프로젝트의 같은 이름 카드(w1) 진입 · 응답은 0 이다. 카드는 기간 시작
//     전에 만든 것으로 둔다(생성 시각 앞의 진입은 그 카드의 차례가 아니다 - P1). h1 은 지금 사람 차례 열이라 그 마지막 진입(고정 자료가 만들 때
//     남긴 것)은 「지금 기다림」이고 앞 진입은 「답 없이 끝남」이다.
//   - 랜딩: 오늘 r1 을 쥔 세션의 ok 줄 행 하나(r1 에 걸림), 어제 쥔 것 없던 때의 ok 줄 행 하나(안 걸림), 남의 프로젝트 줄 행은 안 셈.
//   - 판단(어제): 사람 동작 4(옮김 1 · 댓글 3), decision 1(세션 노트), blocked 1(h2 - 마지막 판단이라 막힘 타일 1).
func TestUIStatsV1AndCharts(t *testing.T) {
	u := newUIEnv(t)
	seoul, err := time.LoadLocation("Asia/Seoul")
	if err != nil {
		t.Fatal(err)
	}
	b := service.StatsDayBounds(time.Now(), 3, seoul)
	t1, t2, t3 := b[1].Add(time.Hour), b[1].Add(3*time.Hour), b[1].Add(5*time.Hour)
	stamp := func(at time.Time) string { return sqlLit(at.UTC().Format("2006-01-02T15:04:05.000000Z")) }
	enter := func(project, item string, at time.Time) {
		u.rawExec("INSERT INTO event (at, project, kind, payload) VALUES (" + stamp(at) + ", " + sqlLit(project) +
			", 'item.human_turn', " + sqlLit(`{"item":"`+item+`","tx":"committed"}`) + ")")
	}
	n := 0
	judge := func(project, item string, kind model.JudgmentKind, title, body, session string, at time.Time) {
		n++
		if _, err := u.st.AddJudgment(t.Context(), model.Judgment{ID: "jt" + strconv.Itoa(n), Project: project, Kind: kind, Title: title,
			Body: body, SessionID: session, At: at, Links: []model.JudgmentLink{{TargetKind: "item", TargetID: item}}}); err != nil {
			t.Fatal(err)
		}
	}
	comment := func(project, item string, at time.Time) {
		judge(project, item, model.JudgmentDecision, board.NoteTitle(board.CommentTitle), "봤다", "", at)
	}
	realEntries, _ := strconv.Atoi(u.rawCell("SELECT count(*) FROM event WHERE project = " + sqlLit(testProject) +
		" AND kind = 'item.human_turn' AND at >= " + stamp(b[0])))
	if realEntries < 1 {
		t.Fatalf("고정 자료에 사람 차례 카드(h1)의 진입이 없다")
	}
	into := board.MovePrefix + board.ColumnNames[board.ColumnHuman]
	enter(testProject, "w1", t1)
	judge(testProject, "w1", model.JudgmentDecision, board.NoteTitle(into), into, "", t1)
	comment(testProject, "w1", t1.Add(10*time.Minute))
	enter(testProject, "h2", t2)
	comment(testProject, "h2", t2.Add(time.Hour))
	enter(testProject, "w1", t3)
	judge(testProject, "w1", model.JudgmentDecision, "세션이 정함", "세션 노트", u.admSess, t3.Add(30*time.Second))
	comment(testProject, "w1", t3.Add(time.Minute))
	enter(testProject, "h1", t2.Add(time.Hour))
	judge(testProject, "h2", model.JudgmentBlocked, "막힘", "기다린다", "", t2.Add(2*time.Hour))
	// 남의 프로젝트의 같은 이름 카드 - 이 프로젝트의 셈에 안 든다.
	u.okBody(t, u.write(http.MethodPost, "/api/v1/items", map[string]any{"project": uiOther, "id": "w1", "title": "남의 w1", "body": "남의 일"},
		u.adm), "남의 w1")
	enter(uiOther, "w1", t1.Add(time.Minute))
	comment(uiOther, "w1", t1.Add(2*time.Minute))
	u.rawExec("UPDATE item SET created_at = " + stamp(b[0].Add(-time.Hour)) + " WHERE id IN ('w1', 'h1', 'h2')") // 기간 앞에 만든 카드
	judge(uiOther, "w1", model.JudgmentBlocked, "남의 막힘", "남", "", t1.Add(3*time.Minute))
	u.rawExec("INSERT INTO landing_queue (project, session_id, enqueued_at, left_at, left_kind) VALUES (" + sqlLit(testProject) + ", " +
		sqlLit(u.admSess) + ", " + stamp(t1) + ", " + stamp(t1.Add(time.Second)) + ", 'ok')")
	u.rawExec("INSERT INTO landing_queue (project, session_id, enqueued_at, left_at, left_kind) VALUES (" + sqlLit(testProject) + ", " +
		sqlLit(u.admSess) + ", " + stamp(time.Now().Add(-time.Millisecond)) + ", " + stamp(time.Now()) + ", 'ok')") // r1 선점(고정 자료) 뒤
	u.rawExec("INSERT INTO landing_queue (project, session_id, enqueued_at, left_at, left_kind) VALUES (" + sqlLit(uiOther) + ", " +
		sqlLit(u.admSess) + ", " + stamp(t1) + ", " + stamp(t1.Add(time.Second)) + ", 'ok')")

	v := u.statsOf(t, testProject, "&days=3&tz="+url.QueryEscape("Asia/Seoul"))
	if fs, _ := v["failures"].([]any); len(fs) != 0 {
		t.Fatalf("실패 줄 %v", fs)
	}
	w, _ := v["period"].(map[string]any)
	if w["days"] != float64(3) || w["tz"] != "Asia/Seoul" || !jsonEqual(w["day_starts"], []any{b[0].Format(time.DateOnly), b[1].Format(time.DateOnly),
		b[2].Format(time.DateOnly)}) {
		t.Fatalf("기간 %v", w)
	}
	turns, _ := v["turns"].(map[string]any)
	if turns["answered"] != float64(3) || turns["p50"] != float64(600) || turns["p90"] != float64(3000) ||
		turns["entries"] != float64(4+realEntries) || turns["waiting"] != float64(1) || turns["unanswered"] != float64(realEntries) {
		t.Fatalf("V1 %v - 답 3 · p50 600 · p90 3000 · 진입 %d · 기다림 1(h1) · 끝남 %d 여야 한다", turns, 4+realEntries, realEntries)
	}
	if v["outside_read"] != float64(0) {
		t.Errorf("끝남이 안 잘린 프로젝트의 읽은 장 밖 %v - 0 이어야 한다", v["outside_read"])
	}
	days, _ := turns["days"].([]any)
	if y := days[1].(map[string]any); y["n"] != float64(3) || y["p90"] != float64(3000) {
		t.Errorf("어제 V1 %v", y)
	}
	l, _ := v["landings"].(map[string]any)
	if !jsonEqual(l["days"], []any{0.0, 0.0, 1.0}) || l["unmatched"] != float64(1) {
		t.Errorf("랜딩 %v - 오늘 1 · 안 걸림 1", l)
	}
	j, _ := v["judgments"].(map[string]any)
	if !jsonEqual(j["series"], []any{"decision", "handoff", "blocked", "ask", "human", "other"}) {
		t.Fatalf("판단 계열 %v", j["series"])
	}
	if y := j["days"].([]any)[1]; !jsonEqual(y, []any{1.0, 0.0, 1.0, 0.0, 4.0, 0.0}) {
		t.Errorf("어제 판단 %v - decision 1 · blocked 1 · 사람 4", y)
	}
	bl, _ := v["blocked"].(map[string]any)
	if cards := rows(bl, "cards"); len(cards) != 1 || cards[0]["id"] != "h2" {
		t.Errorf("막힌 카드 %v", bl)
	}
	m, _ := v["machines"].(map[string]any)
	if m["threshold_s"] != float64(120) || m["fresh"].(float64)+m["stale"].(float64)+m["unknown"].(float64) != 1 {
		t.Errorf("기기 %v - r1 을 쥔 기기 하나", m)
	}
	if v["subprojects"] == nil {
		t.Errorf("서브 프로젝트 칸이 null - 정의 없음은 defined 거짓이어야 한다")
	}
	_, vw := u.queryIDs(t, "/ui/query.json?project="+testProject+"&done=500", u.aliceWeb)
	u.statsTilesMatch(t, "V1 고정 자료", v, vw)

	// 남의 프로젝트: 그 프로젝트 진입 하나 · 응답 하나(1분 뒤), 랜딩은 거른 카드(o1 · w1)를 쥔 세션이 없어 안 걸림, 이 프로젝트의 것은 0.
	o := u.statsOf(t, uiOther, "&days=3&tz=Asia%2FSeoul")
	ot, _ := o["turns"].(map[string]any)
	if ot["entries"] != float64(1) || ot["answered"] != float64(1) || ot["p90"] != float64(60) {
		t.Errorf("남의 프로젝트 V1 %v", ot)
	}
	if ids, _ := u.queryIDs(t, "/ui/stats.json?project="+uiOther, u.aliceWeb); !slices.Equal(ids, []string{"o1", "w1"}) {
		t.Errorf("남의 프로젝트 카드 %v", ids)
	}

	// 진입 축 상한: 넘으면 V1 만 null + 실패 줄(dashboard_turns), 나머지 차트는 선다.
	was := store.DashboardTurnRows
	store.DashboardTurnRows = 1
	defer func() { store.DashboardTurnRows = was }()
	c := u.statsOf(t, testProject, "&days=3")
	fs, _ := c["failures"].([]any)
	if c["turns"] != nil || c["landings"] == nil || c["judgments"] == nil || len(fs) != 1 ||
		fs[0].(map[string]any)["axis"] != store.AxisDashboardTurns {
		t.Errorf("진입 상한 1: V1 %v · 실패 %v - V1 만 null 이어야 한다", c["turns"], fs)
	}
}

// 기간 값 거절(원장을 읽기 전 400 bad_period)과 열람 범위: 되풀이 · 빈 값 · 범위 밖 · 서버 시간대(Local) · 모르는 시간대는 400, 모르는 키 · 꼴
// 밖 거르기는 거르기의 400(대시보드 칸 days · tz 를 표 질의 키로 쓰면 그쪽에서 거절), project 없음 400 · 없는 프로젝트 404 · 무인증 401.
// 거른 카드가 0 장이면 차트는 0(모름 아님)이고 원장의 기간 읽기를 돌리지 않는다.
func TestUIStatsRefusalsAndScope(t *testing.T) {
	u := newUIEnv(t)
	for _, c := range []struct{ query, code string }{
		{"&days=0", "bad_period"},
		{"&days=91", "bad_period"},
		{"&days=-1", "bad_period"},
		{"&days=1.5", "bad_period"},
		{"&days=7d", "bad_period"},
		{"&days=%207", "bad_period"},
		{"&days=7&days=14", "bad_period"},
		{"&days=", "bad_period"},
		{"&tz=Local", "bad_period"},
		{"&tz=Mars%2FOlympus", "bad_period"},
		{"&tz=", "bad_period"},
		{"&tz=UTC&tz=Asia%2FSeoul", "bad_period"},
		{"&tz=..%2F..%2Fetc%2Fpasswd", "bad_period"},
		{"&span=7d", "filter_unknown_key"},
		{"&done=30", "filter_unknown_key"},
		{"&blocked=1", "filter_unknown_key"},
		{"&column=bogus", "bad_filter"},
	} {
		w := u.do(http.MethodGet, "/ui/stats.json?project="+testProject+c.query, nil, u.aliceWeb)
		if w.Code != http.StatusBadRequest || errorOf(t, w)["code"] != c.code {
			t.Errorf("%s = %d %s - 400 %s 여야 한다", c.query, w.Code, clip(w.Body.String(), 200), c.code)
		}
	}
	for _, c := range []string{"&days=1", "&days=90", "&tz=UTC", "&tz=America%2FNew_York", "&days=7&tz=Asia%2FSeoul&column=owner"} {
		u.statsOf(t, testProject, c)
	}
	if w := u.do(http.MethodGet, "/ui/query.json?project="+testProject+"&days=7", nil, u.aliceWeb); w.Code != http.StatusBadRequest {
		t.Errorf("표 질의가 대시보드 칸 days 를 받았다: %d", w.Code)
	}
	if w := u.do(http.MethodGet, "/ui/stats.json?days=7", nil, u.aliceWeb); w.Code != http.StatusBadRequest || errorOf(t, w)["code"] != "missing_project" {
		t.Errorf("project 없는 대시보드 = %d %s", w.Code, w.Body.String())
	}
	if w := u.do(http.MethodGet, "/ui/stats.json?project=nope-project", nil, u.aliceWeb); w.Code != http.StatusNotFound {
		t.Errorf("없는 프로젝트 대시보드 = %d %s", w.Code, w.Body.String())
	}
	if w := u.do(http.MethodGet, "/ui/stats.json?project="+testProject, nil); w.Code != http.StatusUnauthorized {
		t.Errorf("무인증 대시보드 = %d", w.Code)
	}
	v := u.statsOf(t, testProject, "")
	if w, _ := v["period"].(map[string]any); w["days"] != float64(service.StatsDaysDefault) || w["tz"] != "UTC" {
		t.Errorf("기본 기간 %v", w)
	}

	was := store.TimelineWindowRows
	store.TimelineWindowRows = 1
	defer func() { store.TimelineWindowRows = was }()
	e := u.statsOf(t, testProject, "&q="+url.QueryEscape("없는 낱말"))
	turns, _ := e["turns"].(map[string]any)
	if fs, _ := e["failures"].([]any); len(rows(e, "cards")) != 0 || len(fs) != 0 || e["landings"] == nil || e["judgments"] == nil ||
		turns == nil || turns["entries"] != float64(0) {
		t.Fatalf("0 장 거르기 = 카드 %v · 실패 %v · 랜딩 %v · 판단 %v · V1 %v - 0 이고 원장을 안 읽어야 한다",
			e["cards"], e["failures"], e["landings"], e["judgments"], e["turns"])
	}
	for _, tl := range rows(e, "tiles") {
		if tl["count"] != float64(0) {
			t.Errorf("0 장 거르기 타일 %v", tl)
		}
	}
	// P3: 기간 안 ok 랜딩 행이 0 이면(끝남도 안 잘림) 선점 이력을 접지 않는다 - 창 안 선점 이력이 상한(1)을 넘어도 랜딩은 0 이고 실패 줄이 없다.
	if f := u.statsOf(t, testProject, ""); !jsonEqual(f["landings"], map[string]any{"days": zeros(service.StatsDaysDefault), "unmatched": 0.0}) ||
		f["failures"] != nil {
		t.Fatalf("랜딩 0 · 상한 1 = 랜딩 %v · 실패 %v - 접지 않고 0 이어야 한다", f["landings"], f["failures"])
	}
	// 랜딩 행이 있으면 접어야 하고(카드에 잡는다) 상한에서 그 축이 실패한다 - 잡을 수 없는 랜딩을 0 으로 세지 않는다.
	u.rawExec("INSERT INTO landing_queue (project, session_id, enqueued_at, left_at, left_kind) VALUES (" + sqlLit(testProject) + ", " +
		sqlLit(u.admSess) + ", " + sqlLit(time.Now().Add(-time.Minute).UTC().Format("2006-01-02T15:04:05.000000Z")) + ", " +
		sqlLit(time.Now().Add(-time.Second).UTC().Format("2006-01-02T15:04:05.000000Z")) + ", 'ok')")
	f := u.statsOf(t, testProject, "")
	if fs, _ := f["failures"].([]any); f["landings"] != nil || len(fs) != 1 || fs[0].(map[string]any)["axis"] != store.AxisTimelineSpans {
		t.Fatalf("랜딩 하나 · 상한 1 = 랜딩 %v · 실패 %v - 랜딩 null + 구간 축 실패여야 한다", f["landings"], f["failures"])
	}
}

// zeros 는 JSON 으로 읽은 0 n 개다.
func zeros(n int) []any {
	out := make([]any, n)
	for i := range out {
		out[i] = 0.0
	}
	return out
}

// P1: 카드를 다른 프로젝트로 옮기고 같은 id 로 새로 만들면 옛 카드의 진입은 이 프로젝트 원장에 남는다 - 새 카드의 첫 댓글과 짝이 되면 새 카드가
// 사람 차례에 든 적 없이 V1 표본이 생긴다. 새 카드의 생성 시각 앞 진입은 짝에서 빠진다(진입 · 답 수가 고정 자료 그대로).
func TestUIStatsReusedIDDoesNotPairTheOldTurn(t *testing.T) {
	u := newUIEnv(t)
	stamp := func(at time.Time) string { return sqlLit(at.UTC().Format("2006-01-02T15:04:05.000000Z")) }
	before := u.statsOf(t, testProject, "&days=3")["turns"].(map[string]any)
	u.okBody(t, u.write(http.MethodPost, "/api/v1/items", map[string]any{"project": testProject, "id": "re1", "title": "옛 re1", "body": "옛 일"},
		u.adm), "옛 re1")
	u.rawExec("INSERT INTO event (at, project, kind, payload) VALUES (" + stamp(time.Now().Add(-time.Hour)) + ", " + sqlLit(testProject) +
		", 'item.human_turn', " + sqlLit(`{"item":"re1","tx":"committed"}`) + ")")
	u.rawExec("UPDATE item SET created_at = " + stamp(time.Now().Add(-2*time.Hour)) + " WHERE project = " + sqlLit(testProject) + " AND id = 're1'")
	u.okBody(t, u.write(http.MethodPost, "/api/v1/items/re1/move", map[string]any{"project": testProject, "session_id": u.admSess, "to": uiOther},
		u.adm), "옮기기")
	u.okBody(t, u.write(http.MethodPost, "/api/v1/items", map[string]any{"project": testProject, "id": "re1", "title": "새 re1", "body": "새 일"},
		u.adm), "새 re1")
	if _, err := u.st.AddJudgment(t.Context(), model.Judgment{ID: "jre1", Project: testProject, Kind: model.JudgmentDecision,
		Title: board.NoteTitle(board.CommentTitle), Body: "새 카드에 단 댓글", At: time.Now(),
		Links: []model.JudgmentLink{{TargetKind: "item", TargetID: "re1"}}}); err != nil {
		t.Fatal(err)
	}
	after := u.statsOf(t, testProject, "&days=3")["turns"].(map[string]any)
	if after["entries"] != before["entries"] || after["answered"] != before["answered"] || after["p90"] != before["p90"] {
		t.Fatalf("같은 id 를 다시 만든 뒤 V1 %v - 옛 카드의 진입이 새 카드의 댓글과 짝이 됐다(앞 %v)", after, before)
	}
}

// P7: 끝남이 500 장에서 잘린 프로젝트에서 잘린 카드(가장 옛 끝남)가 기간 안에 선점 구간을 가졌으면 그 수를 outside_read 로 싣는다 - 타임라인의
// omitted.outside_read 와 같은 수(같은 함수)다. 끝남이 잘리지 않은 프로젝트는 0 이다(TestUIStatsV1AndCharts).
func TestUIStatsCountsCardsOutsideTheDoneRead(t *testing.T) {
	u := newUIEnv(t)
	stamp := func(at time.Time) string { return sqlLit(at.UTC().Format("2006-01-02T15:04:05.000000Z")) }
	old := time.Now().Add(-30 * 24 * time.Hour)
	u.rawExec("INSERT INTO item (project, id, title, body, state, created_at, closed_at) SELECT " + sqlLit(testProject) +
		", 'old' || i, '옛 일 ' || i, '본문', 'done', " + stamp(old) + ", to_char((" + stamp(old) + "::timestamptz + i * interval '1 minute') AT TIME ZONE 'UTC', " +
		`'YYYY-MM-DD"T"HH24:MI:SS.US"Z"') FROM generate_series(1, 501) AS i`)
	// 가장 옛 끝남 old1 은 읽은 장(끝남 최근 500 장) 밖이다 - 어제 그 카드를 쥔 선점 구간 하나
	yesterday := time.Now().Add(-20 * time.Hour)
	u.rawExec("INSERT INTO event (at, project, session_id, kind, payload) VALUES (" + stamp(yesterday) + ", " + sqlLit(testProject) + ", " +
		sqlLit(u.admSess) + ", 'item.claim', " + sqlLit(`{"item":"old1"}`) + ")")
	u.rawExec("INSERT INTO event (at, project, session_id, kind, payload) VALUES (" + stamp(yesterday.Add(time.Hour)) + ", " + sqlLit(testProject) + ", " +
		sqlLit(u.admSess) + ", 'item.finish', " + sqlLit(`{"item":"old1"}`) + ")")
	v := u.statsOf(t, testProject, "&days=3")
	tl := u.okBody(t, u.do(http.MethodGet, "/ui/timeline.json?project="+testProject+"&span=3d", nil, u.aliceWeb), "timeline")
	om, _ := tl["omitted"].(map[string]any)
	if v["outside_read"] != float64(1) || om["outside_read"] != v["outside_read"] {
		t.Fatalf("읽은 장 밖 대시보드 %v · 타임라인 %v - 둘 다 1 이어야 한다(old1)", v["outside_read"], om["outside_read"])
	}
	if fs, _ := v["failures"].([]any); len(fs) != 0 {
		t.Errorf("실패 줄 %v", fs)
	}
	// 끝남이 잘렸으면 랜딩이 0 이어도 접는다(밖 카드를 세려면) - 그 접기가 상한에 걸리면 밖 수는 null(모름)이고 랜딩 0 은 0 이다.
	was := store.TimelineWindowRows
	store.TimelineWindowRows = 1
	defer func() { store.TimelineWindowRows = was }()
	c := u.statsOf(t, testProject, "&days=3")
	if fs, _ := c["failures"].([]any); c["outside_read"] != nil || c["landings"] == nil || len(fs) != 1 ||
		fs[0].(map[string]any)["axis"] != store.AxisTimelineSpans {
		t.Fatalf("접기 상한 = 밖 %v · 랜딩 %v · 실패 %v - 밖 null · 랜딩 0 · 구간 축 실패여야 한다", c["outside_read"], c["landings"], fs)
	}
}

// P15: 보드 그림(/ui/img/) · 글꼴(/ui/font/)만 200 · 304 에 하루 캐시(private, max-age=86400 - 이름이 고정이고 ETag 가 내용에서 나온다)를
// 싣는다. 무인증 401 과 없는 파일 404 는 화면 머리의 no-store 그대로다(로그인 전 401 을 하루 캐시하지 않는다). 그 밖의 화면 읽기도 no-store 그대로다.
func TestUIAssetsAreCachedOnlyWhenServed(t *testing.T) {
	u := newUIEnv(t)
	u.withScreen() // 그림 · 글꼴은 화면(web)이 낸다 - 조립 서버처럼 같은 게이트 사슬 뒤 폴백
	type miss struct {
		name string
		w    *httptest.ResponseRecorder
		code int
	}
	var misses []miss
	for _, a := range []struct{ path, missing, contentType string }{
		{"/ui/img/empty.png", "/ui/img/nope.png", "image/png"},
		{"/ui/font/WantedSansVariable.woff2", "/ui/font/nope.woff2", "font/woff2"},
	} {
		ok := u.do(http.MethodGet, a.path, nil, u.aliceWeb)
		if ok.Code != http.StatusOK || ok.Header().Get("Cache-Control") != "private, max-age=86400" || ok.Header().Get("ETag") == "" ||
			ok.Header().Get("X-Content-Type-Options") != "nosniff" || ok.Header().Get("Content-Type") != a.contentType {
			t.Fatalf("%s = %d %v", a.path, ok.Code, ok.Header())
		}
		again := u.do(http.MethodGet, a.path, nil, u.aliceWeb, withHeader("If-None-Match", ok.Header().Get("ETag")))
		if again.Code != http.StatusNotModified || again.Header().Get("Cache-Control") != "private, max-age=86400" {
			t.Errorf("%s 같은 ETag = %d %q - 304 · 하루 캐시여야 한다", a.path, again.Code, again.Header().Get("Cache-Control"))
		}
		// 화면 글꼴은 세션 전 화면(로그인 · 가입)도 부르므로 자격증명 없이 받는다(JudgeScreenFont) - 같은 하루 캐시다. 다른 자산은 401 · no-store.
		if anon := u.do(http.MethodGet, a.path, nil); a.path == screen.FontPath {
			if anon.Code != http.StatusOK || anon.Header().Get("Cache-Control") != "private, max-age=86400" {
				t.Errorf("무인증 %s = %d %q - 화면 글꼴은 200 · 하루 캐시여야 한다", a.path, anon.Code, anon.Header().Get("Cache-Control"))
			}
		} else {
			misses = append(misses, miss{"무인증 " + a.path, anon, http.StatusUnauthorized})
		}
		misses = append(misses,
			miss{"없는 파일 " + a.missing, u.do(http.MethodGet, a.missing, nil, u.aliceWeb), http.StatusNotFound},
			miss{"If-Match 불일치 " + a.path, u.do(http.MethodGet, a.path, nil, u.aliceWeb, withHeader("If-Match", `"0000"`)), http.StatusPreconditionFailed},
			miss{"못 맞추는 Range " + a.path, u.do(http.MethodGet, a.path, nil, u.aliceWeb, withHeader("Range", "bytes=99999999-")),
				http.StatusRequestedRangeNotSatisfiable})
		// 정리되지 않은 자산 경로: mux 의 정규화 301 이 정리한 경로를 Location · 본문에 되비추기 전에 고정 본문 404 로 끊는다(인증 뒤).
		dir, file := path.Split(a.path)
		for _, bad := range []string{
			dir + "/" + file, dir + "/missing" + path.Ext(file), dir + "./" + file, dir + "x/../" + file, a.path + "/",
			dir + "%2e%2e/" + path.Base(dir) + "/" + file, dir + "x%2F..%2F" + file,
		} {
			w := u.do(http.MethodGet, bad, nil, u.aliceWeb)
			if w.Code != http.StatusNotFound || w.Header().Get("Location") != "" || w.Header().Get("Cache-Control") != "no-store" ||
				strings.Contains(w.Body.String(), file) || strings.Contains(w.Body.String(), "missing") {
				t.Errorf("비정규 %s = %d Location %q 캐시 %q 본문 %.120q - 고정 본문 404 · Location 없음 · no-store 여야 한다", bad, w.Code,
					w.Header().Get("Location"), w.Header().Get("Cache-Control"), w.Body.String())
			}
			misses = append(misses, miss{"무인증 비정규 " + bad, u.do(http.MethodGet, bad, nil), http.StatusUnauthorized})
		}
		// 뿌리 앞 `//` 는 화면 경로가 아니라 쿠키를 안 받는다(401) - 그 판정이 mux 보다 앞이라 역시 Location 이 없다.
		if w := u.do(http.MethodGet, "/"+a.path, nil, u.aliceWeb); w.Code != http.StatusUnauthorized || w.Header().Get("Location") != "" {
			t.Errorf("/%s = %d Location %q - 401 · Location 없음이어야 한다", a.path, w.Code, w.Header().Get("Location"))
		}
	}
	misses = append(misses, miss{"대시보드 읽기", u.do(http.MethodGet, "/ui/stats.json?project="+testProject, nil, u.aliceWeb), http.StatusOK})
	for _, c := range misses {
		if c.w.Code != c.code || c.w.Header().Get("Cache-Control") != "no-store" {
			t.Errorf("%s = %d %q - %d · no-store 여야 한다", c.name, c.w.Code, c.w.Header().Get("Cache-Control"), c.code)
		}
	}
}
