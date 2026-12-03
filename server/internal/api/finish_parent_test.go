package api

import (
	"bytes"
	"net/http"
	"testing"
)

// finish 의 후속 기본 부모가 REST 응답(followup_parents)에 실리고, 같은 키의 재전송은 첫 응답 바이트를 그대로 재생하며 부모 기록
// (item.parent)을 더 남기지 않는다. 뿌리 마무리의 after=부모 후속은 after_is_parent 로 부모만 건너뛴다.
func TestFinishFollowupParentsInResponseAndReplay(t *testing.T) {
	e := newEnv(t, nil)
	sess := e.openSession("cc-1")
	e.okBody(t, e.write(http.MethodPost, "/api/v1/items", addBody("mom", nil)), "부모 만들기")
	if w := e.write(http.MethodPost, "/api/v1/items/mom/claim", map[string]any{"project": testProject, "session_id": sess}); w.Code != http.StatusOK {
		t.Fatalf("선점: %d %s", w.Code, w.Body.String())
	}
	body := map[string]any{
		"project": testProject, "session_id": sess, "outcome": "done", "title": "끝", "body": "판단 본문",
		"followups": []map[string]any{
			{"id": "kid", "title": "후속", "body": "본문"},
			{"id": "waits", "title": "후속2", "body": "본문2", "after": []map[string]any{{"item": "mom"}}},
		},
	}
	first := e.do(http.MethodPost, "/api/v1/items/mom/finish", body, withKey("fin-mom"))
	fb := e.okBody(t, first, "마무리")
	fp, _ := fb["followup_parents"].(map[string]any)
	parent, _ := fp["parent"].(map[string]any)
	if fp == nil || fp["changed"] != float64(1) || parent["item"] != "mom" || parent["project"] != testProject {
		t.Fatalf("followup_parents = %v", fb["followup_parents"])
	}
	skipped, _ := fp["skipped"].([]any)
	if len(skipped) != 1 || skipped[0].(map[string]any)["code"] != "after_is_parent" {
		t.Fatalf("skipped = %v", fp["skipped"])
	}
	var n int
	count := func() int {
		if err := e.st.DB().QueryRow(`SELECT count(*) FROM event WHERE kind = 'item.parent'`).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	before := count()
	again := e.do(http.MethodPost, "/api/v1/items/mom/finish", body, withKey("fin-mom"))
	if again.Code != first.Code || again.Header().Get("Idempotency-Replayed") != "true" || !bytes.Equal(again.Body.Bytes(), first.Body.Bytes()) {
		t.Fatalf("같은 키 재전송이 첫 응답의 재생이 아니다: %d replayed=%q", again.Code, again.Header().Get("Idempotency-Replayed"))
	}
	if got := count(); got != before || got != 1 {
		t.Fatalf("item.parent %d → %d, want 1 그대로", before, got)
	}
}
