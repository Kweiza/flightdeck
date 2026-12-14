package api

import (
	"fmt"
	"net/http"
	"testing"
)

// 세션 열기의 창 증표는 영속 멱등 기록에 안 남지만, 같은 주체의 같은 키 재시도는 메모리 재생으로 첫 응답(같은 증표)을 받는다. 응답을 놓친
// 훅의 재시도가 새 열기로 서면 창 행이 이미 있으니 증표 없는 띄움이 되어 그 창을 폐기한다 - 재생이 그 길을 막는다(창 행 하나 · 폐기 0 ·
// 방문 하나).
func TestOpenSessionReplayKeepsWindowCred(t *testing.T) {
	e := newEnv(t, func(o *Options) { o.Token = sharedToken })
	tok := e.device("m-a", e.bootstrapOn("owner").AccountID)
	body := map[string]any{"project": testProject, "project_path": e.repo, "machine_id": "m-a", "hostname": "h", "worktree": e.repo,
		"cc_session_id": "cc-h", "harness": "claude", "attended": true, "window": "w00000000000000aa"}
	cred := func() string {
		t.Helper()
		w := e.do(http.MethodPost, "/api/v1/sessions", body, bearer(tok), withKey("cc-h:1"))
		if w.Code != http.StatusCreated && w.Code != http.StatusOK {
			t.Fatalf("세션 열기 %d %s", w.Code, w.Body.String())
		}
		v, _ := decodeBody(t, w)["window_cred"].(string)
		return v
	}
	first := cred()
	if first == "" {
		t.Fatal("첫 띄움에 증표가 없다")
	}
	if again := cred(); again != first {
		t.Fatalf("같은 키 재시도의 증표 %q - 첫 응답의 증표여야 한다", again)
	}
	var revoked, visits int64
	if err := e.st.DB().QueryRow(`SELECT (SELECT count(*) FROM conversation_window WHERE revoked_seq IS NOT NULL),
		(SELECT count(*) FROM conversation_visit)`).Scan(&revoked, &visits); err != nil {
		t.Fatal(err)
	}
	if e.rawCount("conversation_window") != 1 || revoked != 0 || visits != 1 {
		t.Fatalf("재시도 뒤 창 %d · 폐기 %d · 방문 %d - 하나 · 0 · 하나여야 한다", e.rawCount("conversation_window"), revoked, visits)
	}
}

// /clear 뒤 배너 칸(predecessor_claims)도 재시도에서 그대로다: 응답을 잃은 훅의 같은 키 재문의는 첫 응답의 재생이라 같은 칸을 받는다(방문은
// 하나 그대로). 다른 키로 같은 대화를 다시 열면 방문을 잇는 열기(compact 와 같다)라 칸이 없다 - 띄움 하나에 배너 하나다.
func TestOpenSessionReplayKeepsPredecessorClaims(t *testing.T) {
	e := newEnv(t, func(o *Options) { o.Token = sharedToken })
	dev := bearer(e.device("m-a", e.bootstrapOn("owner").AccountID))
	const win = "w00000000000000ab"
	open := func(cc, cred, key string) map[string]any {
		t.Helper()
		w := e.do(http.MethodPost, "/api/v1/sessions", map[string]any{"project": testProject, "project_path": e.repo, "machine_id": "m-a",
			"hostname": "h", "worktree": e.repo, "cc_session_id": cc, "harness": "claude", "attended": true, "window": win, "window_cred": cred},
			dev, withKey(key))
		if w.Code != http.StatusCreated && w.Code != http.StatusOK {
			t.Fatalf("세션 열기 %d %s", w.Code, w.Body.String())
		}
		return decodeBody(t, w)
	}
	h := open("cc-h", "", "cc-h:1")
	cred, _ := h["window_cred"].(string)
	hid := h["session"].(map[string]any)["ID"].(string)
	if w := e.write(http.MethodPost, "/api/v1/items", map[string]any{"project": testProject, "id": "tk", "title": "tk", "body": "b"}, dev); w.Code != http.StatusCreated {
		t.Fatalf("항목: %d %s", w.Code, w.Body.String())
	}
	if w := e.write(http.MethodPost, "/api/v1/items/tk/claim", map[string]any{"project": testProject, "session_id": hid, "session_cc": "cc-h"}, dev); w.Code != http.StatusOK {
		t.Fatalf("H 선점 %d %s", w.Code, w.Body.String())
	}
	first := open("cc-r", cred, "cc-r:1")
	preds, _ := first["predecessor_claims"].([]any)
	if len(preds) != 1 || preds[0].(map[string]any)["item"] != "tk" {
		t.Fatalf("/clear 뒤 칸 = %v", first["predecessor_claims"])
	}
	again := open("cc-r", cred, "cc-r:1")
	if fmt.Sprint(again["predecessor_claims"]) != fmt.Sprint(first["predecessor_claims"]) || again["visit"] != first["visit"] {
		t.Fatalf("같은 키 재문의 = 칸 %v · 방문 %v - 첫 응답 %v · %v 여야 한다", again["predecessor_claims"], again["visit"],
			first["predecessor_claims"], first["visit"])
	}
	if visits := e.rawCount("conversation_visit"); visits != 2 {
		t.Fatalf("재문의 뒤 방문 %d - 둘(H · R)이어야 한다", visits)
	}
	if other := open("cc-r", cred, "cc-r:2"); other["predecessor_claims"] != nil || other["visit"] != first["visit"] {
		t.Fatalf("다른 키의 다시 열기 = 칸 %v · 방문 %v", other["predecessor_claims"], other["visit"])
	}
}
