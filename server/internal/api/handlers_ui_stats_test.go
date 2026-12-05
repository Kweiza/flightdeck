package api

import (
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"testing"
	"time"

	"github.com/kweiza/flightdeck/internal/board"
	"github.com/kweiza/flightdeck/internal/model"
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
//     p90 = 600 + 0.8·3000 = 3000 (스펙 V1 정의를 손으로 센 값). 다른 프로젝트의 같은 이름 카드(w1) 진입 · 응답은 0 이다.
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
		turns["entries"] != float64(4+realEntries) || turns["unanswered"] != float64(1+realEntries) {
		t.Fatalf("V1 %v - 답 3 · p50 600 · p90 3000 · 진입 %d 여야 한다", turns, 4+realEntries)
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
	if f := u.statsOf(t, testProject, ""); f["landings"] != nil {
		t.Fatalf("카드가 있는 거르기가 상한 1 에서 구간 축을 안 넘었다 - 대조가 비었다: %v", f["failures"])
	}
}
