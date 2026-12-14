package api

import (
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
