package api

import (
	"net/http"
	"testing"
)

// 이동의 자리 판정 거절(store.MoveRefusedError)은 갈래마다 제 코드 · 상태로 나간다 - 500 internal 로 접히지 않는다. 대상 비었음 400,
// 항목 없음 · 대상 프로젝트 없음 404, 이미 그 프로젝트 · id 충돌 · 선점 중 409. 거절된 항목은 제자리다.
func TestMoveRefusalsAreClassifiedPerReason(t *testing.T) {
	e := newEnv(t, nil)
	sess := e.openSession("cc-mv1")
	other := e.openIn(t, "mv-other", "cc-mv2")
	e.addItemIn(t, testProject, sess, "mv-dup", nil)
	e.addItemIn(t, "mv-other", other, "mv-dup", nil)
	e.addItemIn(t, testProject, sess, "mv-held", nil)
	e.okBody(t, e.write(http.MethodPost, "/api/v1/items/mv-held/claim", map[string]any{
		"project": testProject, "session_id": sess,
	}), "선점")
	for _, c := range []struct {
		name, item, to, code string
		status               int
	}{
		{"대상 비었음", "mv-dup", "", "move_target_empty", http.StatusBadRequest},
		{"항목 없음", "mv-nope", "mv-other", "move_item_missing", http.StatusNotFound},
		{"이미 그 프로젝트", "mv-dup", testProject, "move_same_project", http.StatusConflict},
		{"대상 프로젝트 없음", "mv-dup", "mv-no-such", "move_target_missing", http.StatusNotFound},
		{"id 충돌", "mv-dup", "mv-other", "move_id_taken", http.StatusConflict},
		{"선점 중", "mv-held", "mv-other", "move_claimed", http.StatusConflict},
	} {
		t.Run(c.name, func(t *testing.T) {
			w := e.write(http.MethodPost, "/api/v1/items/"+c.item+"/move", map[string]any{
				"project": testProject, "session_id": sess, "to": c.to,
			})
			if w.Code != c.status {
				t.Fatalf("상태 %d, 기대 %d: %s", w.Code, c.status, w.Body.String())
			}
			if code, _ := errorOf(t, w)["code"].(string); code != c.code {
				t.Fatalf("코드 %q, 기대 %q: %s", code, c.code, w.Body.String())
			}
		})
	}
	if got := e.rawCell("SELECT count(*) FROM item WHERE project = '" + testProject + "' AND id IN ('mv-dup', 'mv-held')"); got != "2" {
		t.Fatalf("거절된 이동이 항목을 옮겼다: 제자리 %s", got)
	}
}
