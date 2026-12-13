package api

import (
	"net/http"
	"strings"
	"testing"
)

// 대화 표지는 세션 신호 경로의 표지 kind 와 mark 짝이다(칸 이름은 cmd/fd 의 markBody 와 같다 - TestMarkBodyWire 가 그쪽을 잠근다): 맞는 짝은
// 202 이고 사건 하나, 짝이 어긋나거나 신호 칸이 섞이면 400 bad_mark, 세션 행의 지금 대화가 아니면 409 cc_changed, 모두 쓰기 0 이다.
func TestSignalsCarryConversationMarks(t *testing.T) {
	e := newEnv(t, nil)
	sess := e.openSession("cc-1")
	path := "/api/v1/sessions/" + sess + "/signals"
	marks := func() int {
		var n int
		if err := e.st.DB().QueryRow(`SELECT count(*) FROM event WHERE session_id = $1 AND kind IN ('session.ask_mark', 'session.unlinked', 'session.human')`,
			sess).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	for _, c := range []struct {
		name string
		body map[string]any
		code int
		err  string
	}{
		{"표지 kind 에 mark 없음", map[string]any{"kind": "ask_mark"}, http.StatusBadRequest, "bad_mark"},
		{"신호 kind 에 mark", map[string]any{"kind": "prompt", "mark": map[string]any{"cc": "cc-1", "shape": "yesno"}}, http.StatusBadRequest, "bad_mark"},
		{"표지에 신호 칸", map[string]any{"kind": "ask_mark", "paths": []string{"a.go"}, "mark": map[string]any{"cc": "cc-1", "shape": "yesno"}},
			http.StatusBadRequest, "bad_mark"},
		{"표지에 prompt_head", map[string]any{"kind": "ask_mark", "prompt_head": "x", "mark": map[string]any{"cc": "cc-1", "shape": "yesno"}},
			http.StatusBadRequest, "bad_mark"},
		{"모르는 꼴", map[string]any{"kind": "ask_mark", "mark": map[string]any{"cc": "cc-1", "shape": "maybe"}}, http.StatusBadRequest, "bad_mark"},
		{"다른 대화", map[string]any{"kind": "ask_mark", "mark": map[string]any{"cc": "cc-0", "shape": "yesno", "text": "옛 질문"}},
			http.StatusConflict, "cc_changed"},
	} {
		w := e.write(http.MethodPost, path, c.body)
		if w.Code != c.code || !strings.Contains(w.Body.String(), `"code":"`+c.err+`"`) {
			t.Errorf("%s: %d %s, want %d %s", c.name, w.Code, w.Body.String(), c.code, c.err)
		}
	}
	if n := marks(); n != 0 {
		t.Fatalf("거절이 표지를 남겼다: %d", n)
	}
	for _, body := range []map[string]any{
		{"kind": "ask_mark", "mark": map[string]any{"cc": "cc-1", "seq": 17, "shape": "yesno", "text": "배포할까?"}},
		{"kind": "unlinked", "mark": map[string]any{"cc": "cc-1", "seq": 18, "text": "A로 해", "why": "bare_named"}},
		{"kind": "human", "mark": map[string]any{"cc": "cc-1", "verdict": "yes", "basis": "wrapper"}},
	} {
		if w := e.write(http.MethodPost, path, body); w.Code != http.StatusAccepted {
			t.Fatalf("%v: %d %s", body["kind"], w.Code, w.Body.String())
		}
	}
	if n := marks(); n != 3 {
		t.Fatalf("표지 %d, want 3", n)
	}
	var n int
	if err := e.st.DB().QueryRow(`SELECT count(*) FROM event WHERE kind = 'session.ask_mark' AND (payload::json ->> 'cc') = 'cc-1'
		AND (payload::json ->> 'seq') = '17' AND (payload::json ->> 'shape') = 'yesno' AND (payload::json ->> 'head') = '배포할까?'`).Scan(&n); err != nil || n != 1 {
		t.Fatalf("질문 표지 사건이 칸을 싣지 않았다: %d %v", n, err)
	}
}

// healthz 는 표지 능력(session_marks)을 낸다 - 클라이언트가 옛 서버면 표지를 올리지 않는 근거다.
func TestHealthzSaysSessionMarks(t *testing.T) {
	e := newEnv(t, nil)
	if w := e.do(http.MethodGet, "/healthz", nil); !strings.Contains(w.Body.String(), `"session_marks":true`) {
		t.Fatalf("healthz 에 session_marks 가 없다: %s", w.Body.String())
	}
}
