package api

import (
	"net/http"
	"net/url"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/kweiza/flightdeck/internal/store"
)

// 서버 보드의 타임라인(/ui/timeline.json - service.Timeline)을 잰다.

// timelineOf 는 GET /ui/timeline.json 의 본문이다(200 이 아니면 실패).
func (u uiEnv) timelineOf(t *testing.T, query string, who reqOpt) map[string]any {
	t.Helper()
	return u.okBody(t, u.do(http.MethodGet, "/ui/timeline.json?project="+testProject+query, nil, who), "timeline.json"+query)
}

// rows 는 응답의 칸 k(객체 배열)다.
func rows(v map[string]any, k string) []map[string]any {
	var out []map[string]any
	xs, _ := v[k].([]any)
	for _, x := range xs {
		out = append(out, x.(map[string]any))
	}
	return out
}

// 같은 거르기면 타임라인의 카드 집합은 질의 한 장(query.json, 끝남 500 장)과 같다 - 같은 함수(buildBoardQuery)다. 기간 안 선점 막대(r1 은
// 열림, d1 은 마무리로 닫힘) · 마무리 판단 점 · 화면 댓글(사람 동작) · 랜딩 점이 그 카드에 걸리고, 가리킨 세션 칸이 실린다. 랜딩 점은 ok 로
// 닫힌 줄 행에서 온다(줄 행 없는 mode ok 보고 이벤트는 점이 아니다). 실시간(end 없음)이면 live 이고 기간은 [지금 - 7일, 지금)이다.
func TestUITimelineReadsTheSameCardsAsTheQuery(t *testing.T) {
	u := newUIEnv(t)
	u.okBody(t, u.write(http.MethodPost, uiActPath, map[string]any{"project": testProject, "id": "h1", "action": "note", "text": "화면 댓글"},
		uiOpt(u.aliceWeb)...), "댓글")
	// 랜딩: r1 을 쥔 세션이 실제 길(줄 서기 → ok 보고)로 랜딩한다. 선점 앞(1시간 전)에 ok 로 닫힌 같은 세션의 줄 행은 그때 쥔 카드가 없어
	// 「안 걸린 랜딩」이다. 줄 행 없이 원장에 든 mode ok 보고 이벤트는 랜딩이 아니다(회수당한 세션의 보고가 그 꼴이다).
	stamp := func(d time.Duration) string {
		return sqlLit(time.Now().UTC().Add(d).Format("2006-01-02T15:04:05.000000Z"))
	}
	u.rawExec("INSERT INTO landing_queue (project, session_id, enqueued_at, left_at, left_kind) VALUES (" + sqlLit(testProject) + ", " +
		sqlLit(u.admSess) + ", " + stamp(-2*time.Hour) + ", " + stamp(-time.Hour) + ", 'ok')")
	u.rawExec("INSERT INTO event (at, project, session_id, kind, payload) VALUES (" + stamp(-time.Minute) + ", " + sqlLit(testProject) + ", " +
		sqlLit(u.admSess) + ", 'lane.report', '{\"mode\":\"ok\"}')")
	for _, mode := range []map[string]any{{"mode": "acquire"}, {"mode": "report", "kind": "ok"}} {
		body := map[string]any{"project": testProject, "session_id": u.admSess}
		for k, v := range mode {
			body[k] = v
		}
		u.okBody(t, u.write(http.MethodPost, "/api/v1/landing", body, u.adm), "랜딩 "+mode["mode"].(string))
	}

	for _, f := range []string{"", "&column=done", "&column=running", "&q=" + url.QueryEscape("도는"), "&assignee=@me"} {
		want, _ := u.queryIDs(t, "/ui/query.json?project="+testProject+"&done=500"+f, u.aliceWeb)
		got, _ := u.queryIDs(t, "/ui/timeline.json?project="+testProject+f, u.aliceWeb)
		if !slices.Equal(got, want) {
			t.Errorf("거르기 %q: 타임라인 카드 %v - 질의 %v 와 같아야 한다", f, got, want)
		}
	}

	v := u.timelineOf(t, "", u.aliceWeb)
	start, _ := time.Parse(time.RFC3339, v["start"].(string))
	end, _ := time.Parse(time.RFC3339, v["end"].(string))
	if v["live"] != true || v["span"] != "7d" || end.Sub(start) != 7*24*time.Hour || time.Since(end) > time.Minute {
		t.Fatalf("기간 %v~%v · live %v · span %v", v["start"], v["end"], v["live"], v["span"])
	}
	var spans []string
	for _, s := range rows(v, "spans") {
		spans = append(spans, s["item"].(string)+" "+s["end_kind"].(string)+" "+map[bool]string{true: "열림", false: "닫힘"}[s["end"] == nil])
		if s["session"] != u.admSess {
			t.Errorf("막대 %v 의 세션이 %v 다(기대 %s)", s["item"], s["session"], u.admSess)
		}
	}
	slices.Sort(spans)
	if want := []string{"d1 item.finish 닫힘", "r1  열림"}; !slices.Equal(spans, want) {
		t.Fatalf("막대 %q(기대 %q)", spans, want)
	}
	kinds := map[string][]string{}
	for _, p := range rows(v, "points") {
		items, _ := p["items"].([]any)
		var ids []string
		for _, x := range items {
			ids = append(ids, x.(string))
		}
		kinds[p["kind"].(string)] = append(kinds[p["kind"].(string)], strings.Join(ids, ",")+" "+p["line"].(string))
		if _, ok := p["body"]; ok {
			t.Errorf("점에 본문이 실렸다: %v", p)
		}
	}
	if j := kinds["judgment"]; len(j) != 1 || !strings.HasPrefix(j[0], "d1 ") {
		t.Errorf("판단 점 %q - d1 의 마무리 하나여야 한다", j)
	}
	if h := kinds["human"]; len(h) != 1 || !strings.HasPrefix(h[0], "h1 ") {
		t.Errorf("사람 동작 점 %q - h1 의 댓글 하나여야 한다", h)
	}
	if l := kinds["landing"]; len(l) != 1 || !strings.HasPrefix(l[0], "r1 ") {
		t.Errorf("랜딩 점 %q - r1(그 세션이 쥔 카드) 하나여야 한다", l)
	}
	for _, p := range rows(v, "points") {
		if p["kind"] == "landing" && !strings.HasPrefix(p["key"].(string), "landing:") {
			t.Errorf("랜딩 점 열쇠 %v - landing:<줄 행 id> 여야 한다", p["key"])
		}
	}
	sess := rows(v, "sessions")
	if len(sess) != 1 || sess[0]["id"] != u.admSess || sess[0]["found"] != true || sess[0]["machine"] == "" || sess[0]["account"] != u.adminID {
		t.Fatalf("세션 칸 %v", sess)
	}
	people := rows(v, "people")
	if !slices.ContainsFunc(people, func(p map[string]any) bool { return p["id"] == u.adminID }) {
		t.Errorf("사람 칸에 세션의 계정이 없다: %v", people)
	}
	if o, _ := v["omitted"].(map[string]any); o["spans"] != float64(0) || o["points"] != float64(0) || o["point_cards"] != float64(0) ||
		o["landings_unmatched"] != float64(1) || o["outside_read"] != float64(0) {
		t.Errorf("생략 %v", o)
	}

	// 거른 카드에 안 걸린 것은 안 싣는다: 끝남만 거르면 r1 막대 · 랜딩은 빠지고 그 랜딩도 「안 걸린 랜딩」으로 센다.
	v = u.timelineOf(t, "&column=done", u.aliceWeb)
	if s := rows(v, "spans"); len(s) != 1 || s[0]["item"] != "d1" {
		t.Errorf("끝남만 거른 막대 %v", s)
	}
	if o, _ := v["omitted"].(map[string]any); o["landings_unmatched"] != float64(2) {
		t.Errorf("끝남만 거른 생략 %v - 안 걸린 랜딩 2", o)
	}

	// 지난 기간(end 를 준 창)은 실시간이 아니고, 창 앞에서 끝난 일은 없다.
	v = u.timelineOf(t, "&span=6h&end="+url.QueryEscape("2020-01-01T09:00:00+09:00"), u.aliceWeb)
	if v["live"] != false || v["span"] != "6h" || v["end"] != "2020-01-01T00:00:00Z" || len(rows(v, "spans")) != 0 || len(rows(v, "points")) != 0 {
		t.Fatalf("지난 기간: live %v · span %v · end %v · 막대 %d · 점 %d", v["live"], v["span"], v["end"], len(rows(v, "spans")), len(rows(v, "points")))
	}
}

// 기간 · 거르기 거절(원장을 읽기 전 400)과 열람 범위: 못 읽은 span · end 는 400 bad_period(기본값으로 접지 않는다), 모르는 키 · 꼴 밖 거르기는
// 거르기의 400, project 없음 400 · 없는 프로젝트 404 · 무인증 401. 다른 프로젝트의 타임라인에는 이 프로젝트 카드 · 막대 · 점 · 세션이 없다.
func TestUITimelineRefusalsAndScope(t *testing.T) {
	u := newUIEnv(t)
	for _, c := range []struct{ query, code string }{
		{"&span=0h", "bad_period"},
		{"&span=91d", "bad_period"},
		{"&span=2161h", "bad_period"},
		{"&span=1w", "bad_period"},
		{"&span=-1d", "bad_period"},
		{"&span=%2B5d", "bad_period"},
		{"&span=1.5d", "bad_period"},
		{"&span=d", "bad_period"},
		{"&span=99999999999999999999d", "bad_period"},
		{"&end=어제", "bad_period"},
		{"&end=2026-01-01", "bad_period"},
		{"&end=2026-01-01T00:00:00.0000001Z", "bad_period"},
		{"&end=2026-01-01T00:00:00.0000000001Z", "bad_period"}, // time.Parse 가 정각으로 읽는 꼴 - 파싱 전에 거절한다
		// 거르기 키의 한 값 규칙과 같다: 되풀이 · 빈 값은 거절이고 원값을 다듬지 않는다.
		{"&span=1d&span=7d", "bad_period"},
		{"&span=", "bad_period"},
		{"&span=%201d", "bad_period"},
		{"&span=1d%20", "bad_period"},
		{"&end=2026-01-01T00:00:00Z&end=2026-01-02T00:00:00Z", "bad_period"},
		{"&end=", "bad_period"},
		{"&end=%202026-01-01T00:00:00Z", "bad_period"},
		{"&foo=1", "filter_unknown_key"},
		{"&done=30", "filter_unknown_key"},
		{"&column=bogus", "bad_filter"},
		{"&q=%zz", "bad_query"},
	} {
		w := u.do(http.MethodGet, "/ui/timeline.json?project="+testProject+c.query, nil, u.aliceWeb)
		if w.Code != http.StatusBadRequest || errorOf(t, w)["code"] != c.code {
			t.Errorf("%s = %d %s - 400 %s 여야 한다", c.query, w.Code, clip(w.Body.String(), 200), c.code)
		}
	}
	for _, ok := range []string{"&span=1h", "&span=90d", "&span=2160h", "&span=7d&end=2026-01-01T00:00:00Z", "&from=2026-01-01T00:00:00Z",
		"&end=2026-01-01T00:00:00.123456000Z"} {
		u.timelineOf(t, ok, u.aliceWeb)
	}
	if w := u.do(http.MethodGet, "/ui/timeline.json?span=7d", nil, u.aliceWeb); w.Code != http.StatusBadRequest || errorOf(t, w)["code"] != "missing_project" {
		t.Errorf("project 없는 타임라인 = %d %s", w.Code, w.Body.String())
	}
	if w := u.do(http.MethodGet, "/ui/timeline.json?project=nope-project", nil, u.aliceWeb); w.Code != http.StatusNotFound {
		t.Errorf("없는 프로젝트 타임라인 = %d %s", w.Code, w.Body.String())
	}
	if w := u.do(http.MethodGet, "/ui/timeline.json?project="+testProject, nil); w.Code != http.StatusUnauthorized {
		t.Errorf("무인증 타임라인 = %d", w.Code)
	}
	v := u.okBody(t, u.do(http.MethodGet, "/ui/timeline.json?project="+uiOther, nil, u.aliceWeb), "다른 프로젝트")
	if ids, _ := u.queryIDs(t, "/ui/timeline.json?project="+uiOther, u.aliceWeb); !slices.Equal(ids, []string{"o1"}) {
		t.Errorf("다른 프로젝트 카드 %v - o1 만이어야 한다", ids)
	}
	if len(rows(v, "spans")) != 0 || len(rows(v, "points")) != 0 || len(rows(v, "sessions")) != 0 {
		t.Errorf("다른 프로젝트 타임라인에 이 프로젝트의 것이 섞였다: 막대 %v · 점 %v · 세션 %v", v["spans"], v["points"], v["sessions"])
	}
}

// 거른 카드가 0 장이면 원장의 기간 읽기(선점 이력 접기 · 랜딩 · 판단)를 돌리지 않는다: 창 안 행 상한을 1 로 줄여도 0 장 거르기는 실패 줄이
// 없고, 카드가 있는 거르기는 같은 상한에서 구간 축이 실패한다(읽기가 실제로 상한을 넘는 꼴이다).
func TestUITimelineSkipsTheLedgerReadForNoCards(t *testing.T) {
	u := newUIEnv(t)
	was := store.TimelineWindowRows
	store.TimelineWindowRows = 1
	defer func() { store.TimelineWindowRows = was }()
	failed := func(v map[string]any) bool {
		fs, _ := v["failures"].([]any)
		for _, f := range fs {
			if f.(map[string]any)["axis"] == store.AxisTimelineSpans {
				return true
			}
		}
		return false
	}
	if v := u.timelineOf(t, "&q="+url.QueryEscape("없는 낱말"), u.aliceWeb); len(rows(v, "cards")) != 0 || failed(v) {
		t.Fatalf("0 장 거르기가 원장을 읽었다: 카드 %d · 실패 %v", len(rows(v, "cards")), v["failures"])
	}
	if v := u.timelineOf(t, "", u.aliceWeb); !failed(v) {
		t.Fatalf("카드가 있는 거르기가 상한 1 에서 구간 축을 안 넘었다 - 대조가 비었다: %v", v["failures"])
	}
}
