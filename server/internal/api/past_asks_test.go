package api

import (
	"net/http"
	"testing"
)

// 옛 대화 역조회(GET /api/v1/asks?for_cc=)는 for_cc 원값 하나만 받는다(생략 · 두 번 · 빈 값 · 앞뒤 공백 · 해석 못 한 질의는 400 bad_query).
// 기기 토큰이 아닌 주체(여기는 무인증)는 거절 표지 no_device 와 빈 프로젝트 목록 · 잘림 표지다.
func TestPastAsksRouteReadsOneRawConversation(t *testing.T) {
	e := newEnv(t, nil)
	e.openSession("cc-past-1")
	w := e.do(http.MethodGet, "/api/v1/asks?for_cc=cc-past-1", nil)
	if w.Code != http.StatusOK {
		t.Fatalf("역조회가 %d 다: %s", w.Code, w.Body.String())
	}
	body := decodeBody(t, w)
	if body["for_cc"] != "refused" || body["refused"] != "no_device" || body["truncated"] != false {
		t.Fatalf("무인증 주체의 역조회: %s", w.Body.String())
	}
	if v, ok := body["projects"].([]any); !ok || len(v) != 0 {
		t.Errorf("거절된 역조회의 projects 가 빈 배열이 아니다: %s", w.Body.String())
	}
	for _, k := range []string{"open", "deliveries"} { // 카드 내용은 싣지 않는다(배너는 수만 쓴다)
		if _, ok := body[k]; ok {
			t.Errorf("역조회가 %s 를 실었다: %s", k, w.Body.String())
		}
	}
	for _, bad := range []string{"", "?for_cc=", "?for_cc=%20cc-past-1", "?for_cc=cc-past-1&for_cc=cc-past-1", "?for_cc=cc-past-1&x=%zz", "?cc=cc-past-1"} {
		w := e.do(http.MethodGet, "/api/v1/asks"+bad, nil)
		if ev, _ := decodeBody(t, w)["error"].(map[string]any); w.Code != http.StatusBadRequest || ev["code"] != "bad_query" {
			t.Errorf("%q: %d %s, want 400 bad_query", bad, w.Code, w.Body.String())
		}
	}
}
