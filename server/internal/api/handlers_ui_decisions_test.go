package api

import (
	"encoding/json"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"testing"
)

// 서버 보드의 결정 화면(/ui/decisions.json)을 실제 라우터(게이트 사슬 전부)로 잰다: 읽기 범위(남의 프로젝트 0건) · 거르기 · 해석 거절 ·
// 「명시했지만 없음」 404 · 무인증 · 원장 무변화. 목록 질의 자체(거르기 갈래 · 순위 · 쪽)는 store 의 judgment_list_test 가 원장으로 잰다.

// decisionsEnv 는 uiEnv 에 결정 셋(cp: w1 에 건 것 · 걸지 않은 것, op: 남의 결정)을 더한 것이다.
func decisionsEnv(t *testing.T) uiEnv {
	t.Helper()
	u := newUIEnv(t)
	note := func(project, sess, title, body, item string) {
		t.Helper()
		u.okBody(t, u.write(http.MethodPost, "/api/v1/judgments", map[string]any{"project": project, "session_id": sess, "kind": "decision",
			"title": title, "body": body, "item_id": item}, u.adm), "결정 "+title)
	}
	note(testProject, u.admSess, "출시 창 결정", "출시는 목요일", "w1")
	note(testProject, u.admSess, "로그 보관 결정", "로그는 30일", "")
	other := u.rawCell("SELECT id FROM session WHERE project = '" + uiOther + "'")
	note(uiOther, other, "남의 결정", "남의 출시", "o1")
	return u
}

func (u uiEnv) decisions(t *testing.T, query string) (int, map[string]any, string) {
	t.Helper()
	w := u.do(http.MethodGet, "/ui/decisions.json?project="+testProject+query, nil, u.aliceWeb)
	var v map[string]any
	_ = json.Unmarshal(w.Body.Bytes(), &v)
	return w.Code, v, w.Body.String()
}

func decisionTitles(v map[string]any) []string {
	out := []string{}
	rs, _ := v["results"].([]any)
	for _, r := range rs {
		out = append(out, r.(map[string]any)["Title"].(string))
	}
	return out
}

func TestUIDecisionsReadScopeAndFilters(t *testing.T) {
	u := decisionsEnv(t)
	admin := u.adminID
	before := u.ledgerPrint()
	code, all, body := u.decisions(t, "")
	if code != http.StatusOK {
		t.Fatalf("decisions.json = %d %s", code, body)
	}
	if got := decisionTitles(all); !slices.Equal(got, []string{"로그 보관 결정", "출시 창 결정"}) || all["total"] != float64(2) {
		t.Fatalf("결정 목록 %v 총수 %v - cp 의 결정 둘(최신 순)", got, all["total"])
	}
	for _, bad := range []string{"남의 결정", "남의 출시", `"o1"`} {
		if strings.Contains(body, bad) {
			t.Errorf("결정 화면에 다른 프로젝트의 %q 가 실렸다", bad)
		}
	}
	authors, _ := all["authors"].([]any)
	if len(authors) != 1 || authors[0].(map[string]any)["id"] != admin || authors[0].(map[string]any)["count"] != float64(2) {
		t.Errorf("쓴 사람 보기 %v - 관리자 2", authors)
	}
	row := all["results"].([]any)[1].(map[string]any)
	cards, _ := row["cards"].([]any)
	if len(cards) != 1 || cards[0].(map[string]any)["id"] != "w1" || cards[0].(map[string]any)["here"] != true ||
		cards[0].(map[string]any)["title"] != "w1 제목" {
		t.Errorf("출시 창 결정의 카드 %v - 이 프로젝트의 w1(제목 실음)", cards)
	}
	if personID(row["author"]) != admin || row["via"] == "" {
		t.Errorf("쓴 사람 %v 표면 %v", row["author"], row["via"])
	}
	for _, c := range []struct {
		name, query string
		want        []string
	}{
		{"검색", "&q=" + url.QueryEscape("목요일"), []string{"출시 창 결정"}},
		{"남의 프로젝트 글로 검색", "&q=" + url.QueryEscape("남의"), []string{}},
		{"카드", "&item=w1", []string{"출시 창 결정"}},
		{"쓴 계정", "&author=" + url.QueryEscape(admin), []string{"로그 보관 결정", "출시 창 결정"}},
		{"계정 없음", "&no_author=1", []string{}},
		{"기간 - 앞", "&to=2000-01-01T00:00:00Z", []string{}},
		{"기간 - 넓게", "&from=2000-01-01T00:00:00Z&to=2999-01-01T00:00:00%2B09:00", []string{"로그 보관 결정", "출시 창 결정"}},
		{"기간 - 끝이 영 시각(유무는 값과 따로 - 조건이 사라지지 않는다)", "&to=0001-01-01T00:00:00Z", []string{}},
		{"기간 - 시작이 영 시각", "&from=0001-01-01T00:00:00Z", []string{"로그 보관 결정", "출시 창 결정"}},
		{"쪽", "&offset=1", []string{"출시 창 결정"}},
		{"빈 거르기는 거르기 없음", "&q=&item=&author=&from=&to=&offset=", []string{"로그 보관 결정", "출시 창 결정"}},
	} {
		code, v, body := u.decisions(t, c.query)
		if code != http.StatusOK {
			t.Errorf("%s = %d %s", c.name, code, clip(body, 200))
			continue
		}
		if got := decisionTitles(v); !slices.Equal(got, c.want) {
			t.Errorf("%s: 목록 %v, 기대 %v", c.name, got, c.want)
		}
	}
	// 쪽 단추는 응답의 쪽 크기 · offset 상한으로만 짓는다(화면이 따로 들지 않는다).
	if all["limit"] != float64(30) || all["offset_max"] != float64(100000) || all["offset"] != float64(0) {
		t.Errorf("쪽 칸 limit=%v offset_max=%v offset=%v - 30 · 100000 · 0", all["limit"], all["offset_max"], all["offset"])
	}
	allowed := map[string]bool{"ref_state": true, "change_set": true, "web_session": true, "machine": true}
	for _, tb := range changedTables(before, u.ledgerPrint()) {
		if !allowed[tb] {
			t.Errorf("결정 화면 읽기가 원장 표 %s 를 바꿨다", tb)
		}
	}
}

func TestUIDecisionsRefusals(t *testing.T) {
	u := decisionsEnv(t)
	for _, c := range []struct {
		name, path string
		opts       []reqOpt
		status     int
		code       string
	}{
		{"무인증", "/ui/decisions.json?project=" + testProject, nil, http.StatusUnauthorized, ""},
		{"프로젝트 없음", "/ui/decisions.json", []reqOpt{u.aliceWeb}, http.StatusBadRequest, "missing_project"},
		{"없는 프로젝트", "/ui/decisions.json?project=nope", []reqOpt{u.aliceWeb}, http.StatusNotFound, ""},
		{"깨진 퍼센트 인코딩", "/ui/decisions.json?project=" + testProject + "&item=%zz", []reqOpt{u.aliceWeb}, http.StatusBadRequest, "bad_query"},
		{"세미콜론", "/ui/decisions.json?project=" + testProject + "&item=w1;x", []reqOpt{u.aliceWeb}, http.StatusBadRequest, "bad_query"},
		{"남의 프로젝트 카드", "/ui/decisions.json?project=" + testProject + "&item=o1", []reqOpt{u.aliceWeb}, http.StatusNotFound, ""},
		{"없는 카드", "/ui/decisions.json?project=" + testProject + "&item=nope", []reqOpt{u.aliceWeb}, http.StatusNotFound, ""},
		{"없는 계정", "/ui/decisions.json?project=" + testProject + "&author=nobody", []reqOpt{u.aliceWeb}, http.StatusNotFound, ""},
		{"계정과 계정 없음 함께", "/ui/decisions.json?project=" + testProject + "&author=x&no_author=1", []reqOpt{u.aliceWeb}, http.StatusBadRequest, "bad_author"},
		{"계정 없음 해석 실패", "/ui/decisions.json?project=" + testProject + "&no_author=yes", []reqOpt{u.aliceWeb}, http.StatusBadRequest, "bad_author"},
		{"시각 해석 실패", "/ui/decisions.json?project=" + testProject + "&from=2026-01-01", []reqOpt{u.aliceWeb}, http.StatusBadRequest, "bad_period"},
		{"끝 해석 실패", "/ui/decisions.json?project=" + testProject + "&to=어제", []reqOpt{u.aliceWeb}, http.StatusBadRequest, "bad_period"},
		{"시작이 끝과 같다", "/ui/decisions.json?project=" + testProject + "&from=2026-01-01T00:00:00Z&to=2026-01-01T09:00:00%2B09:00", []reqOpt{u.aliceWeb}, http.StatusBadRequest, "bad_period"},
		{"끝이 영 시각이라 시작보다 앞", "/ui/decisions.json?project=" + testProject + "&from=2026-01-01T00:00:00Z&to=0001-01-01T00:00:00Z", []reqOpt{u.aliceWeb}, http.StatusBadRequest, "bad_period"},
		{"끝이 마이크로초보다 잘다", "/ui/decisions.json?project=" + testProject + "&to=2026-01-01T00:00:00.1234565Z", []reqOpt{u.aliceWeb}, http.StatusBadRequest, "bad_period"},
		{"시작이 마이크로초보다 잘다", "/ui/decisions.json?project=" + testProject + "&from=2026-01-01T00:00:00.000000001Z", []reqOpt{u.aliceWeb}, http.StatusBadRequest, "bad_period"},
		{"끝이 UTC 로 5자리 해", "/ui/decisions.json?project=" + testProject + "&to=9999-12-31T23:59:59-01:00", []reqOpt{u.aliceWeb}, http.StatusBadRequest, "bad_period"},
		{"음수 offset", "/ui/decisions.json?project=" + testProject + "&offset=-1", []reqOpt{u.aliceWeb}, http.StatusBadRequest, "bad_offset"},
		{"큰 offset", "/ui/decisions.json?project=" + testProject + "&offset=100001", []reqOpt{u.aliceWeb}, http.StatusBadRequest, "bad_offset"},
		{"글 offset", "/ui/decisions.json?project=" + testProject + "&offset=x", []reqOpt{u.aliceWeb}, http.StatusBadRequest, "bad_offset"},
		{"긴 검색어", "/ui/decisions.json?project=" + testProject + "&q=" + strings.Repeat("a", 4097), []reqOpt{u.aliceWeb}, http.StatusBadRequest, "search_query_too_long"},
	} {
		w := u.do(http.MethodGet, c.path, nil, c.opts...)
		if w.Code != c.status {
			t.Errorf("%s = %d %s - 기대 %d", c.name, w.Code, clip(w.Body.String(), 200), c.status)
			continue
		}
		if c.code != "" && !strings.Contains(w.Body.String(), `"code":"`+c.code+`"`) {
			t.Errorf("%s: 코드가 %s 가 아니다: %s", c.name, c.code, clip(w.Body.String(), 200))
		}
	}
	if code, _, _ := u.decisions(t, "&offset=100000"); code != http.StatusOK {
		t.Errorf("offset 상한 그대로 = %d - 받아야 한다", code)
	}
	if code, _, _ := u.decisions(t, "&to=2026-01-01T00:00:00.123456Z"); code != http.StatusOK {
		t.Errorf("마이크로초까지의 끝 = %d - 받아야 한다(원장 표기 그대로)", code)
	}
	// 시간대 오프셋의 + 를 인코딩하지 않으면 공백이 되어 못 읽는다 - 안내가 %2B 를 말한다.
	if code, _, body := u.decisions(t, "&from=2026-01-01T00:00:00+09:00"); code != http.StatusBadRequest || !strings.Contains(body, "%2B") {
		t.Errorf("인코딩 안 한 + = %d %s - 400 과 %%2B 안내", code, clip(body, 300))
	}
}

// TestUIBoardCarriesNoRawRemote 는 등록의 원격 주소에 토큰이 든 프로젝트에서 칸반 · 카드 상세 · 결정 화면 응답이 원문을 싣지 않고, 커밋
// 링크는 호스트와 경로로 다시 지은 주소인지 잰다.
func TestUIBoardCarriesNoRawRemote(t *testing.T) {
	u := decisionsEnv(t)
	u.rawExec("UPDATE project SET remote_url = 'https://x-access-token:tok-SECRET-9@github.com/o/r.git' WHERE id = '" + testProject + "'")
	u.okBody(t, u.write(http.MethodPost, "/api/v1/items", map[string]any{"project": testProject, "id": "k1", "title": "커밋 카드",
		"body": "커밋: abc1234"}, u.adm), "커밋 카드")
	board := u.do(http.MethodGet, "/ui/board.json?project="+testProject, nil, u.aliceWeb)
	item := u.do(http.MethodGet, "/ui/item.json?project="+testProject+"&id=k1", nil, u.aliceWeb)
	_, _, dec := u.decisions(t, "")
	for name, b := range map[string]string{"board": board.Body.String(), "item": item.Body.String(), "decisions": dec} {
		for _, leak := range []string{"tok-SECRET-9", "x-access-token"} {
			if strings.Contains(b, leak) {
				t.Errorf("%s 응답에 원격 주소 원문 조각 %q 가 실렸다", name, leak)
			}
		}
	}
	for name, b := range map[string]string{"board": board.Body.String(), "item": item.Body.String()} {
		if !strings.Contains(b, `"url":"https://github.com/o/r/commit/abc1234"`) {
			t.Errorf("%s 응답에 다시 지은 커밋 링크가 없다: %s", name, clip(b, 300))
		}
	}
}
