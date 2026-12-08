package api

import (
	"encoding/json"
	"net/http"
	"net/url"
	"slices"
	"sort"
	"strings"
	"testing"

	"github.com/kweiza/flightdeck/internal/service"
)

// 서버 보드의 거르기 · 질의(board.json · query.json - service.BoardQuery 하나)를 잰다.

// queryIDs 는 GET path 의 카드 id 를 정렬해 낸다(200 이 아니면 실패).
func (u uiEnv) queryIDs(t *testing.T, path string, who reqOpt) ([]string, map[string]any) {
	t.Helper()
	v := u.okBody(t, u.do(http.MethodGet, path, nil, who), path)
	var ids []string
	for _, c := range v["cards"].([]any) {
		ids = append(ids, c.(map[string]any)["id"].(string))
	}
	sort.Strings(ids)
	return ids, v
}

// oldJSMatch 는 옮기기 전 화면 JS 의 거르기 뜻이다(matchCard · matchBranch · groupCards 의 mine) - 서버 거르기가 같은 카드를 내는지
// 맞대는 기준이다. 검색 글은 JS cardText 와 같은 칸(제목 · id · 요약 · 커밋 sha · 꼬리표 · 열 꼬리표 · 사람: 줄)이다.
func oldJSMatch(c map[string]any, q, label, branch string, mine bool) bool {
	strs := func(k string) []string {
		var out []string
		xs, _ := c[k].([]any)
		for _, x := range xs {
			if s, ok := x.(string); ok {
				out = append(out, s)
			}
		}
		return out
	}
	if label != "" && !slices.Contains(strs("labels"), label) {
		return false
	}
	parts := []string{c["title"].(string), c["id"].(string), c["summary"].(string)}
	commits, _ := c["commits"].([]any)
	for _, x := range commits {
		parts = append(parts, x.(map[string]any)["sha"].(string))
	}
	parts = append(append(append(parts, strs("labels")...), strs("status_labels")...), strs("owner")...)
	if q = strings.ToLower(strings.TrimSpace(q)); q != "" && !strings.Contains(strings.ToLower(strings.Join(parts, "\n")), q) {
		return false
	}
	if branch != "" {
		key := ""
		if a, ok := c["subproject"].(map[string]any); ok {
			key = "share"
			if b, ok := a["branch"].(map[string]any); ok {
				key = b["kind"].(string) + ":" + b["name"].(string)
			}
		}
		if key != branch {
			return false
		}
	}
	return !mine || c["my_turn"] == "todo" || c["my_turn"] == "back"
}

// TestUIQueryFiltersMatchTheOldScreen 은 칸반 화면에만 있던 거르기(검색 · 꼬리표 · 갈래 · 내 차례)를 서버로 옮긴 뒤에도 같은 카드가 나오는지
// 잰다: 기대 카드는 거르지 않은 칸반에 옛 JS 뜻을 입혀 짓고, board.json · query.json 이 같은 거르기로 같은 카드 집합을 낸다(네 보기가 같은
// 함수). 머리 수 · 꼬리표 보기 · 읽은 끝남 장 수는 거르기 전 값 그대로다.
func TestUIQueryFiltersMatchTheOldScreen(t *testing.T) {
	u, _ := newStructEnv(t)
	u.okBody(t, u.write(http.MethodPost, "/api/v1/items", map[string]any{"project": testProject, "id": "lb", "title": "꼬리표 카드 Needle",
		"body": "본문", "labels": []string{"bug", "ui"}, "paths": []string{"web/b.go"}}, u.alice), "꼬리표 카드")
	_, all := u.queryIDs(t, "/ui/board.json?project="+testProject, u.aliceWeb)
	base := "?project=" + testProject
	for _, c := range []struct {
		name, q, label, branch string
		mine                   bool
		atLeast                []string // 옛 뜻이 비지 않았다는 양성 대조(기대 집합에 있어야 하는 카드)
	}{
		{name: "거르기 없음", atLeast: []string{"w1", "h1", "d1", "k2"}},
		{name: "검색 대소문자 · 공백", q: "  needle ", atLeast: []string{"lb"}},
		{name: "검색 id", q: "k1", atLeast: []string{"k1"}},
		{name: "검색 열 꼬리표", q: "status:human", atLeast: []string{"h1"}},
		{name: "꼬리표", label: "bug", atLeast: []string{"lb"}},
		{name: "갈래 web", branch: "subproject:web", atLeast: []string{"wc", "lb"}},
		{name: "프로젝트 몫", branch: "share", atLeast: []string{"w1", "k2"}},
		{name: "내 차례", mine: true, atLeast: []string{"h1"}},
		{name: "내 차례 + 검색", mine: true, q: "h1", atLeast: []string{"h1"}},
		{name: "꼬리표 + 갈래", label: "ui", branch: "subproject:web", atLeast: []string{"lb"}},
		{name: "맞는 것 없음", q: "zzz-없는-글"},
	} {
		var want []string
		for _, x := range all["cards"].([]any) {
			if card := x.(map[string]any); oldJSMatch(card, c.q, c.label, c.branch, c.mine) {
				want = append(want, card["id"].(string))
			}
		}
		sort.Strings(want)
		for _, id := range c.atLeast {
			if !slices.Contains(want, id) {
				t.Fatalf("%s: 옛 뜻의 기대에 %s 가 없다 - 고정 자료가 맞대기를 못 받친다(%v)", c.name, id, want)
			}
		}
		q := url.Values{}
		if c.q != "" {
			q.Set("q", c.q)
		}
		if c.label != "" {
			q.Set("label", c.label)
		}
		if c.branch != "" {
			q.Set("branch", c.branch)
		}
		if c.mine {
			q.Set("turn", "mine")
		}
		suffix := ""
		if len(q) > 0 {
			suffix = "&" + q.Encode()
		}
		gotBoard, vb := u.queryIDs(t, "/ui/board.json"+base+suffix, u.aliceWeb)
		gotQuery, vq := u.queryIDs(t, "/ui/query.json"+base+suffix, u.aliceWeb)
		if !slices.Equal(gotBoard, want) || !slices.Equal(gotQuery, want) {
			t.Errorf("%s: board.json %v · query.json %v - 옛 화면 뜻 %v", c.name, gotBoard, gotQuery, want)
		}
		// 네 보기(칸반 · 표 · 타임라인 · 대시보드)가 같은 거르기로 같은 카드 집합을 낸다 - 타임라인 · 대시보드는 끝남을 500 장까지 읽으므로 표도
		// 그만큼(done=500)으로 맞댄다. 대시보드의 타일 수는 그 집합에서 센 수다(statsTilesMatch).
		wide, vw := u.queryIDs(t, "/ui/query.json"+base+"&done=500"+suffix, u.aliceWeb)
		gotTimeline, _ := u.queryIDs(t, "/ui/timeline.json"+base+suffix, u.aliceWeb)
		gotStats, vs := u.queryIDs(t, "/ui/stats.json"+base+suffix, u.aliceWeb)
		if !slices.Equal(wide, want) || !slices.Equal(gotTimeline, want) || !slices.Equal(gotStats, want) {
			t.Errorf("%s: query.json(done=500) %v · timeline.json %v · stats.json %v - 옛 화면 뜻 %v", c.name, wide, gotTimeline, gotStats, want)
		}
		u.statsTilesMatch(t, c.name, vs, vw)
		// counts.blocked · mine · answered 는 칸반 한 장만 싣는다(한눈 - service.boardShape.glance) - 질의 한 장의 counts 는 그 키들을 뺀 같은 값이다.
		glanceCounts := []string{service.CountBlocked, service.CountMine, service.CountAnswered}
		allCounts := map[string]any{}
		for k, n := range all["counts"].(map[string]any) {
			if !slices.Contains(glanceCounts, k) {
				allCounts[k] = n
			}
		}
		for _, k := range glanceCounts {
			if _, ok := vb["counts"].(map[string]any)[k]; !ok {
				t.Errorf("%s: board.json counts 에 %s 가 없다", c.name, k)
			}
		}
		// 한눈(glance)도 칸반 한 장만이다 - query.json 에는 키 자체가 없다(null 이 아니다).
		if _, ok := vq["glance"]; ok {
			t.Errorf("%s: query.json 에 glance 키가 실렸다", c.name)
		}
		if _, ok := vb["glance"].(map[string]any); !ok {
			t.Errorf("%s: board.json 의 glance = %v - 한눈 목록이어야 한다", c.name, vb["glance"])
		}
		for _, k := range []string{"counts", "labels", "done_read"} {
			wantQ := all[k]
			if k == "counts" {
				wantQ = allCounts
			}
			if !jsonEqual(vb[k], all[k]) || !jsonEqual(vq[k], wantQ) {
				t.Errorf("%s: 거르기 전 값 %s 가 바뀌었다: %v · %v - %v · %v", c.name, k, vb[k], vq[k], all[k], wantQ)
			}
		}
		// query.json 은 칸반 머리(낡음 건강 · 조정 세션 줄)를 안 읽는다 - 갈래 집계(거르기 보기 · 묶음 이름)만 board.json 과 같고, 조정 세션
		// 자리는 늘 null 이다(안 읽음).
		if _, ok := vq["subproject_health"]; ok {
			t.Errorf("%s: query.json 에 칸반 머리(subproject_health)가 실렸다", c.name)
		}
		qb, _ := vq["branches"].(map[string]any)
		bb, _ := vb["branches"].(map[string]any)
		if qb == nil || bb == nil || qb["coordinators"] != nil || qb["project_coordinator"] != nil ||
			!jsonEqual(qb["project_share_open"], bb["project_share_open"]) || !jsonEqual(qb["notes"], bb["notes"]) {
			t.Errorf("%s: query.json 갈래 집계 = %v - board.json %v 와 같은 집계에 조정 세션 자리 null 이어야 한다", c.name, qb, bb)
		} else {
			qs, _ := qb["branches"].([]any)
			bs, _ := bb["branches"].([]any)
			if len(qs) == 0 || len(qs) != len(bs) {
				t.Errorf("%s: query.json 갈래 %d 개 · board.json %d 개", c.name, len(qs), len(bs))
			}
			for i := range qs {
				q, b := qs[i].(map[string]any), bs[i].(map[string]any)
				if q["coordinator"] != nil || q["kind"] != b["kind"] || q["name"] != b["name"] || q["text"] != b["text"] || !jsonEqual(q["open"], b["open"]) {
					t.Errorf("%s: query.json 갈래 %v · board.json %v", c.name, q, b)
				}
			}
		}
	}
}

// TestUIQueryNewKeys 는 칸반 화면에 없던 거르기 키(담당자 · 만든 계정 · 작업자 · 기기 · 열 · 부모 · 기간)를 잰다. 기대 카드는 거르지 않은
// 칸반의 사람 축 · 열 · 가족 칸에서 짓는다(같은 응답의 다른 칸 - 서버가 판정한 사실).
func TestUIQueryNewKeys(t *testing.T) {
	u, _ := newStructEnv(t)
	_, all := u.queryIDs(t, "/ui/board.json?project="+testProject, u.aliceWeb)
	cards := cardsByID(t, all)
	where := func(pred func(c map[string]any) bool) []string {
		var out []string
		for id, c := range cards {
			if pred(c) {
				out = append(out, id)
			}
		}
		sort.Strings(out)
		return out
	}
	person := func(c map[string]any, axis string) string {
		p, _ := c["people"].(map[string]any)
		return personID(p[axis])
	}
	worker := func(c map[string]any) map[string]any {
		p, _ := c["people"].(map[string]any)
		w, _ := p["worker"].(map[string]any)
		return w
	}
	r1 := worker(cards["r1"])
	if r1 == nil || personID(r1["account"]) != u.adminID || r1["machine"] == "" {
		t.Fatalf("고정 자료의 작업 중 카드 r1 의 작업자 = %v", r1)
	}
	parentOf := func(c map[string]any) string {
		f, _ := c["family"].(map[string]any)
		p, _ := f["parent"].(map[string]any)
		s, _ := p["item"].(string)
		return s
	}
	for _, c := range []struct {
		query string
		want  []string
	}{
		{"assignee=@me", where(func(c map[string]any) bool { return person(c, "assignee") == "alice" })},
		{"assignee=@none", where(func(c map[string]any) bool { return person(c, "assignee") == "" })},
		{"assignee=alice&assignee=bob", where(func(c map[string]any) bool { return person(c, "assignee") == "alice" })},
		{"author=alice", where(func(c map[string]any) bool { return person(c, "author") == "alice" })},
		{"worker=" + url.QueryEscape(u.adminID), []string{"r1"}},
		{"worker=@none", where(func(c map[string]any) bool { return c["id"] != "r1" })},
		{"machine=" + url.QueryEscape(r1["machine"].(string)), []string{"r1"}},
		{"column=done", where(func(c map[string]any) bool { return c["column"] == "done" })},
		{"column=owner&column=running", where(func(c map[string]any) bool { return c["column"] == "owner" || c["column"] == "running" })},
		{"parent=par", []string{"k1", "k2"}},
		{"parent=@any", []string{"k1", "k2"}},
		{"parent=@none", where(func(c map[string]any) bool { return parentOf(c) == "" })},
		{"from=2999-01-01T00:00:00Z", nil},
		{"to=2999-01-01T00:00:00Z", where(func(map[string]any) bool { return true })},
		{"assignee=@me&column=owner&turn=mine", where(func(c map[string]any) bool {
			return person(c, "assignee") == "alice" && c["column"] == "owner" && c["my_turn"] != ""
		})},
	} {
		if len(c.want) == 0 && !strings.HasPrefix(c.query, "from=") {
			t.Fatalf("%s: 기대가 비었다 - 고정 자료가 맞대기를 못 받친다", c.query)
		}
		got, v := u.queryIDs(t, "/ui/query.json?project="+testProject+"&"+c.query, u.aliceWeb)
		if !slices.Equal(got, c.want) {
			t.Errorf("%s: %v - %v 여야 한다", c.query, got, c.want)
		}
		if f, _ := v["filter"].(map[string]any); f["project"] != testProject {
			t.Errorf("%s: 응답 filter = %v", c.query, v["filter"])
		}
	}
}

// TestUIQueryRefusalsAndScope 는 거르기 거절(원장을 읽기 전 400)과 열람 범위를 잰다: 모르는 키 · 꼴 밖 값 · 깨진 질의 · 계정 없는 주체의
// @me, 다른 프로젝트의 질의에 이 프로젝트 카드가 섞이지 않음 · 없는 프로젝트 404, 갈래가 없는 프로젝트의 갈래 거르기는 거르지 않고
// unresolved 로 말한다.
func TestUIQueryRefusalsAndScope(t *testing.T) {
	u := newUIEnv(t)
	for _, c := range []struct {
		query, code string
		who         reqOpt
	}{
		{"&foo=1", "filter_unknown_key", u.aliceWeb},
		{"&id=h1", "filter_unknown_key", u.aliceWeb},
		{"&column=bogus", "bad_filter", u.aliceWeb},
		{"&q=%20%20", "bad_filter", u.aliceWeb},
		{"&turn=mine&turn=mine", "bad_filter", u.aliceWeb},
		{"&from=2026-01-02T00:00:00Z&to=2026-01-01T00:00:00Z", "bad_filter", u.aliceWeb},
		{"&assignee=%20alice", "bad_filter", u.aliceWeb},
		{"&branch=nope", "bad_filter", u.aliceWeb},
		{"&q=%zz", "bad_query", u.aliceWeb},
		{"&assignee=@me", "filter_needs_account", bearer(sharedToken)},
	} {
		for _, path := range []string{"/ui/board.json", "/ui/query.json"} {
			w := u.do(http.MethodGet, path+"?project="+testProject+c.query, nil, c.who)
			if w.Code != http.StatusBadRequest || errorOf(t, w)["code"] != c.code {
				t.Errorf("%s%s = %d %s - 400 %s 여야 한다", path, c.query, w.Code, clip(w.Body.String(), 200), c.code)
			}
		}
	}
	if w := u.do(http.MethodGet, "/ui/query.json?q=x", nil, u.aliceWeb); w.Code != http.StatusBadRequest || errorOf(t, w)["code"] != "missing_project" {
		t.Errorf("project 없는 질의 = %d %s", w.Code, w.Body.String())
	}
	if w := u.do(http.MethodGet, "/ui/query.json?project=nope-project", nil, u.aliceWeb); w.Code != http.StatusNotFound {
		t.Errorf("없는 프로젝트 질의 = %d %s", w.Code, w.Body.String())
	}
	// 갈래 없는 프로젝트에서는 어느 갈래 값이든(그 프로젝트에 없는 서브 프로젝트도) 거르지 않는다 - 옛 화면의 「갈래 거르기 꺼짐」과 같다.
	for _, branch := range []string{"share", "subproject:nope"} {
		got, v := u.queryIDs(t, "/ui/query.json?project="+uiOther+"&branch="+branch, u.aliceWeb)
		if !slices.Equal(got, []string{"o1"}) {
			t.Errorf("다른 프로젝트의 질의(branch=%s) = %v - o1 만이어야 한다", branch, got)
		}
		if un, _ := v["unresolved"].([]any); len(un) != 1 || un[0] != "branch" {
			t.Errorf("갈래 없는 프로젝트의 갈래 거르기(branch=%s) unresolved = %v", branch, v["unresolved"])
		}
	}
	// 계정 없는 주체도 @me 아닌 거르기 · 내 차례는 읽는다(내 차례는 사람으로 거르지 않는다 - board.MyTurn).
	if _, v := u.queryIDs(t, "/ui/query.json?project="+testProject+"&turn=mine", bearer(sharedToken)); len(v["cards"].([]any)) == 0 {
		t.Error("계정 없는 주체의 내 차례가 비었다")
	}
}

// TestUIQueryRawLabels 는 꼬리표 · 낱말 거르기가 원장의 원문을 맞대는가다: `@ops` 꼬리표(특수 값 머리)는 꼬리표 보기에 실리고 고르면 그 카드를
// 낸다(400 이 아니다), 낱말의 탭은 공백으로 펴 맞대고, 낱말 상한은 바이트다(한글 67자 = 201 바이트는 400), 탭 · 줄바꿈 밖의 제어 문자는 400.
func TestUIQueryRawLabels(t *testing.T) {
	u := newUIEnv(t)
	u.okBody(t, u.write(http.MethodPost, "/api/v1/items", map[string]any{"project": testProject, "id": "l1", "title": "운영 카드", "body": "운영 일",
		"labels": []string{"@ops"}}, u.alice), "항목 l1")
	got, v := u.queryIDs(t, "/ui/board.json?project="+testProject+"&label="+url.QueryEscape("@ops"), u.aliceWeb)
	if !slices.Equal(got, []string{"l1"}) {
		t.Errorf("label=@ops = %v - l1 이어야 한다", got)
	}
	labels, _ := v["labels"].([]any)
	if !slices.ContainsFunc(labels, func(x any) bool { return x == "@ops" }) {
		t.Errorf("꼬리표 보기 = %v - @ops 가 실려야 한다(보인 값은 고르면 거른다)", labels)
	}
	if got, _ := u.queryIDs(t, "/ui/query.json?project="+testProject+"&q="+url.QueryEscape("운영\t카드"), u.aliceWeb); !slices.Equal(got, []string{"l1"}) {
		t.Errorf("탭 든 낱말 = %v - 공백으로 펴 l1 을 내야 한다", got)
	}
	if got, _ := u.queryIDs(t, "/ui/query.json?project="+testProject+"&q="+url.QueryEscape(strings.Repeat("가", 66)), u.aliceWeb); len(got) != 0 {
		t.Errorf("198 바이트 낱말 = %v - 받고 맞는 카드가 없어야 한다", got)
	}
	for _, q := range []string{strings.Repeat("가", 67), "a\x01b"} {
		w := u.do(http.MethodGet, "/ui/board.json?project="+testProject+"&q="+url.QueryEscape(q), nil, u.aliceWeb)
		if w.Code != http.StatusBadRequest || errorOf(t, w)["code"] != "bad_filter" {
			t.Errorf("낱말 %q = %d %s - 400 bad_filter 여야 한다", clip(q, 20), w.Code, clip(w.Body.String(), 200))
		}
	}
}

// jsonEqual 은 JSON 에서 읽은 두 값이 같은가다.
func jsonEqual(a, b any) bool {
	x, err1 := json.Marshal(a)
	y, err2 := json.Marshal(b)
	return err1 == nil && err2 == nil && string(x) == string(y)
}
