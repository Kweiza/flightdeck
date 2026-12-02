package api

import (
	"encoding/json"
	"net/http"
	"testing"

	"github.com/kweiza/flightdeck/internal/service"
)

// subprojectRows 는 서브 프로젝트 쓰기가 닿을 수 있는 원장 자리의 행 수다.
type subprojectRows struct{ revisions, defs, idem, events int }

func (e *env) subprojectLedger() subprojectRows {
	e.t.Helper()
	var r subprojectRows
	if err := e.st.DB().QueryRow(`SELECT (SELECT count(*) FROM project_subproject_revision), (SELECT count(*) FROM project_subproject),
		(SELECT count(*) FROM idempotency), (SELECT count(*) FROM event)`).Scan(&r.revisions, &r.defs, &r.idem, &r.events); err != nil {
		e.t.Fatalf("원장 행 세기 실패: %v", err)
	}
	return r
}

func subprojectResultOf(t *testing.T, w interface{ Bytes() []byte }) service.SubprojectResult {
	t.Helper()
	var r service.SubprojectResult
	if err := json.Unmarshal(w.Bytes(), &r); err != nil {
		t.Fatalf("서브 프로젝트 응답을 못 읽었다: %v\n%s", err, w.Bytes())
	}
	return r
}

// 서브 프로젝트 쓰기의 멱등은 개정 행이 정본이다: 같은 키의 재전송은 재기동 뒤에도 재생 표식과 같은 개정을 받고 개정은 하나뿐이며,
// 미들웨어는 이 라우트의 응답을 메모리 표에도 원장 멱등 표에도 남기지 않는다. 같은 키에 다른 본문은 409, 다른 키는 새 개정이다.
// 읽기(GET)는 원장에 아무것도 안 쓴다.
func TestSubprojectWriteReplaysFromTheRevisionRow(t *testing.T) {
	e := newEnv(t, func(o *Options) { o.Token = sharedToken })
	dev := bearer(e.device("m-sp", e.bootstrapOn("admin").AccountID))
	sess := e.openSessionWith("cc-1", nil, dev)
	path := "/api/v1/projects/" + testProject + "/subprojects"
	body := map[string]any{"op": "set", "name": "board", "paths": []string{"board"}, "reason": "보드를 나눈다", "session_id": sess}

	before := e.subprojectLedger()
	e.srv.idem.mu.Lock()
	memBefore := len(e.srv.idem.entries)
	e.srv.idem.mu.Unlock()

	first := e.do(http.MethodPost, path, body, withKey("cc-1:sp"), dev)
	if first.Code != http.StatusOK || first.Header().Get("Idempotency-Replayed") != "" {
		t.Fatalf("첫 쓰기 %d replayed=%q: %s", first.Code, first.Header().Get("Idempotency-Replayed"), first.Body.String())
	}
	got := subprojectResultOf(t, first.Body)
	if got.Rev != 1 || got.Via != "session" || got.SessionID != sess || got.Replayed {
		t.Fatalf("첫 쓰기 결과: %+v", got)
	}
	afterFirst := e.subprojectLedger()
	e.srv.idem.mu.Lock()
	memAfter := len(e.srv.idem.entries)
	e.srv.idem.mu.Unlock()
	if memAfter != memBefore {
		t.Fatalf("이 라우트의 응답이 메모리 멱등 표에 남았다(%d → %d)", memBefore, memAfter)
	}

	e.restart()
	again := e.do(http.MethodPost, path, body, withKey("cc-1:sp"), dev)
	if again.Code != http.StatusOK || again.Header().Get("Idempotency-Replayed") != "true" {
		t.Fatalf("재기동 뒤 같은 키 %d replayed=%q: %s", again.Code, again.Header().Get("Idempotency-Replayed"), again.Body.String())
	}
	if r := subprojectResultOf(t, again.Body); r.Rev != got.Rev || !r.Replayed || r.Via != got.Via {
		t.Fatalf("재생 결과: %+v(처음 %+v)", r, got)
	}
	if now := e.subprojectLedger(); now != afterFirst {
		t.Fatalf("재생이 원장을 바꿨다 %+v → %+v", afterFirst, now)
	}
	// 개정 · 정의가 하나씩 늘고, 멱등 표와 이벤트는 처음 그대로다.
	if want := (subprojectRows{before.revisions + 1, before.defs + 1, before.idem, before.events}); afterFirst != want {
		t.Fatalf("첫 쓰기 뒤 원장 %+v, %+v 여야 한다", afterFirst, want)
	}

	other := map[string]any{"op": "set", "name": "board", "paths": []string{"board/ui"}, "reason": "보드를 나눈다", "session_id": sess}
	if w := e.do(http.MethodPost, path, other, withKey("cc-1:sp"), dev); w.Code != http.StatusConflict ||
		errorOf(t, w)["code"] != service.CodeIdempotencyConflict || w.Header().Get("Idempotency-Replayed") != "" {
		t.Fatalf("같은 키에 다른 본문 %d: %s", w.Code, w.Body.String())
	}
	if now := e.subprojectLedger(); now != afterFirst {
		t.Fatalf("멱등 충돌이 원장을 바꿨다 %+v → %+v", afterFirst, now)
	}

	if w := e.do(http.MethodPost, path, body, withKey("cc-1:sp2"), dev); w.Code != http.StatusOK || subprojectResultOf(t, w.Body).Rev != 2 {
		t.Fatalf("다른 키는 새 개정이어야 한다 %d: %s", w.Code, w.Body.String())
	}

	mid := e.subprojectLedger()
	if w := e.do(http.MethodGet, path, nil, dev); w.Code != http.StatusOK {
		t.Fatalf("읽기 %d: %s", w.Code, w.Body.String())
	}
	if now := e.subprojectLedger(); now != mid {
		t.Fatalf("읽기가 원장을 바꿨다 %+v → %+v", mid, now)
	}
}
