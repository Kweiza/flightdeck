package api

import (
	"bytes"
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"testing"
)

// 칸반을 거르기 · 질의 함수(service.BoardQuery) 위로 옮긴 뒤에도 거르기 없는 칸반 응답이 옮기기 전과 같은지를 잰다. 기준은 옮기기 전 판이
// 같은 고정 자료(newStructEnv - 대기 · 할 일 · 돌아간 것 · 진행 중 · 끝남 카드, 갈래 정의 · 부모 · 자식 · 조정 세션)에서 낸 응답을 정규화해
// 남긴 파일이다(testdata/board_before_query_*.json). 옮긴 판이 새로 더한 칸(contrastNewKeys)만 빼고 바이트로 맞댄다.
//
// ★ 정규화는 실행마다 바뀌는 값만 걷는다: 시각(RFC 3339 글) · 세션 id · 서버 시각. 카드 순서 · 열 · 표지 · 사람 축 · 갈래 · 가족 · 머리는 그대로다.
// ★ 기준 파일을 다시 쓰려면 FD_UPDATE_GOLDEN=1 - 옮기기 전 판에서 한 번 쓴 것이 대조의 뜻이다. 칸반 응답을 일부러 바꾸는 카드만 다시 쓴다.

// contrastNewKeys 는 옮긴 판이 칸반 응답에 더한 칸이다(머리 · 카드). 옮기기 전 판에는 없으니 맞대기 전에 뺀다.
var contrastNewKeys = struct{ top, card []string }{
	top:  []string{"filter", "matched", "done_read", "labels", "unresolved"},
	card: []string{"after", "blocks", "last_judgment"},
}

var contrastTime = regexp.MustCompile(`^\d{4}-\d{2}-\d{2}T\d{2}:\d{2}:\d{2}(\.\d+)?(Z|[+-]\d{2}:\d{2})$`)

// normalizeBoard 는 칸반 응답 body 의 실행마다 바뀌는 값을 걷고(시각 → <time>, ids 의 값 → 그 이름) 새 칸을 뺀 정렬 JSON 이다.
func normalizeBoard(t *testing.T, body []byte, ids map[string]string) []byte {
	t.Helper()
	var v map[string]any
	if err := json.Unmarshal(body, &v); err != nil {
		t.Fatalf("칸반 응답을 못 읽었다: %v\n%s", err, body)
	}
	for _, k := range contrastNewKeys.top {
		if _, ok := v[k]; !ok {
			t.Errorf("옮긴 판의 새 머리 칸 %q 가 없다", k)
		}
		delete(v, k)
	}
	if cards, ok := v["cards"].([]any); ok {
		for _, c := range cards {
			for _, k := range contrastNewKeys.card {
				m := c.(map[string]any)
				if _, ok := m[k]; !ok {
					t.Errorf("옮긴 판의 새 카드 칸 %q 가 카드 %v 에 없다", k, m["id"])
				}
				delete(m, k)
			}
		}
	}
	// 파생 실패의 글(detail)은 git 판 · 임시 디렉토리를 품는다 - 축 이름만 맞댄다.
	if fs, ok := v["failures"].([]any); ok {
		for _, f := range fs {
			if m, ok := f.(map[string]any); ok {
				m["detail"] = "<detail>"
			}
		}
	}
	var walk func(any) any
	walk = func(x any) any {
		switch y := x.(type) {
		case map[string]any:
			for k, e := range y {
				y[k] = walk(e)
			}
		case []any:
			for i, e := range y {
				y[i] = walk(e)
			}
		case string:
			if name, ok := ids[y]; ok {
				return name
			}
			if contrastTime.MatchString(y) {
				return "<time>"
			}
			for id, name := range ids {
				y = strings.ReplaceAll(y, id, name)
			}
			return y
		}
		return x
	}
	var out bytes.Buffer
	enc := json.NewEncoder(&out)
	enc.SetEscapeHTML(false)
	enc.SetIndent("", " ")
	if err := enc.Encode(walk(v)); err != nil {
		t.Fatal(err)
	}
	return out.Bytes()
}

// TestUIBoardSameAfterQueryMove 는 거르기 없는 칸반(웹 세션 alice · 계정 없는 공용 토큰 둘)이 옮기기 전 판의 응답과 같은지 잰다.
func TestUIBoardSameAfterQueryMove(t *testing.T) {
	u, coord := newStructEnv(t)
	ids := map[string]string{coord: "<coord-session>", u.admSess: "<admin-session>", u.adminID: "<admin-account>"}
	var others []string
	for _, row := range strings.Split(u.rawCell("SELECT coalesce(string_agg(id, ',' ORDER BY id), '') FROM session"), ",") {
		if _, ok := ids[row]; !ok && row != "" {
			others = append(others, row)
		}
	}
	sort.Strings(others)
	for i, s := range others {
		ids[s] = "<session-" + string(rune('a'+i)) + ">"
	}
	for _, c := range []struct {
		name string
		who  reqOpt
	}{{"alice", u.aliceWeb}, {"shared", bearer(sharedToken)}} {
		w := u.do(http.MethodGet, "/ui/board.json?project="+testProject, nil, c.who)
		if w.Code != http.StatusOK {
			t.Fatalf("%s: board.json = %d: %s", c.name, w.Code, w.Body.String())
		}
		got := normalizeBoard(t, w.Body.Bytes(), ids)
		path := filepath.Join("testdata", "board_before_query_"+c.name+".json")
		if os.Getenv("FD_UPDATE_GOLDEN") == "1" {
			if err := os.WriteFile(path, got, 0o644); err != nil {
				t.Fatal(err)
			}
			continue
		}
		want, err := os.ReadFile(path)
		if err != nil {
			t.Fatalf("기준 파일을 못 읽었다: %v", err)
		}
		if !bytes.Equal(got, want) {
			t.Errorf("%s: 거르기 없는 칸반이 옮기기 전과 다르다.\n--- 지금\n%s\n--- 기준(%s)\n%s", c.name, got, path, want)
		}
	}
}
