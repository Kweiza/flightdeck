package api

import (
	"fmt"
	"net/http"
	"testing"

	"github.com/kweiza/flightdeck/internal/model"
)

// REST show 의 family.truncated 는 목록이 자식을 다 싣지 못했는지다: 자식 50 이면 거짓(목록 50 = 전체), 51 이면 참(목록 50 < 전체 51).
// JSON 소비자는 셈과 목록 길이를 맞대지 않고 이 칸으로 목록의 끝을 안다(Go 메서드 Unlisted 는 JSON 에 안 실린다).
func TestShowFamilyTruncatedOverREST(t *testing.T) {
	e := newEnv(t, nil)
	e.openSession("cc-1")
	e.okBody(t, e.write(http.MethodPost, "/api/v1/items", addBody("mom", nil)), "부모 만들기")
	family := func() map[string]any {
		t.Helper()
		body := e.okBody(t, e.do(http.MethodGet, "/api/v1/items/mom?project="+testProject, nil), "show")
		f, _ := body["family"].(map[string]any)
		if f == nil {
			t.Fatalf("show 응답에 family 가 없다: %v", body)
		}
		return f
	}
	for i := 0; i < model.FamilyChildLimit+1; i++ {
		e.okBody(t, e.write(http.MethodPost, "/api/v1/items", addBody(fmt.Sprintf("k%02d", i), map[string]any{"item": "mom"})), "자식 만들기")
		if i < model.FamilyChildLimit-1 {
			continue
		}
		f := family()
		kids, _ := f["children"].([]any)
		trunc, ok := f["truncated"].(bool)
		want := i+1 > model.FamilyChildLimit
		if !ok || trunc != want || f["total"] != float64(i+1) || len(kids) != model.FamilyChildLimit {
			t.Fatalf("자식 %d: truncated=%v(있음 %v) total=%v 목록 %d, 원하는 것 truncated=%v total=%d 목록 %d",
				i+1, f["truncated"], ok, f["total"], len(kids), want, i+1, model.FamilyChildLimit)
		}
	}
}
