package api

import (
	"net/http"
	"testing"
)

// 받는 곳 적기 문의 전선 계약(store.PutInbox · judge.CoordinatorWhy):
//
//   - 조정 세션이 아니면 409 not_coordinator(꼴 거절 400 refused 와 가른다), 원장 전체가 그대로다(session.inbox.fail 이벤트도 없다).
//   - 거절은 멱등 표에 안 남는다: 세션의 관측이 바뀐 뒤 같은 키의 재시도가 다시 판정돼 선다.
//   - 문은 인가를 대신하지 않는다: 남의 기기는 조정 세션이 아닌 세션에도 403 이다(409 로 그 세션의 하네스를 알려 주지 않는다).
//   - 판정은 요청 값이다: attended=false 를 실은 적기는 거절이고, 세션 열기가 실은 attended 는 판정 재료가 아니다(저장하지 않는다).
//   - 옛 플러그인(attended 를 안 싣는 claude 세션)의 첫 PUT 은 호환 예외로 서고, 그 생략은 관측을 안 만든다.
func TestPutInboxDoorContract(t *testing.T) {
	e := newEnv(t, nil)
	put := func(sess string, body map[string]any, opts ...reqOpt) *http.Response {
		t.Helper()
		return e.write(http.MethodPut, "/api/v1/sessions/"+sess+"/inbox", body, opts...).Result()
	}

	worker := e.openSessionWith("cc-worker", map[string]any{"harness": "claude", "attended": false})
	before := e.ledgerPrint()
	w := e.write(http.MethodPut, "/api/v1/sessions/"+worker+"/inbox",
		map[string]any{"socket": "/tmp/fd-test/w.sock", "mode": "default", "launch_observed": true, "attended": false}, withKey("door-key-1"))
	if w.Code != http.StatusConflict || errorOf(t, w)["code"] != "not_coordinator" {
		t.Fatalf("attended=false 세션의 받는 곳 적기 = %d %s, 409 not_coordinator 여야 한다", w.Code, w.Body.String())
	}
	if ch := changedTables(before, e.ledgerPrint()); len(ch) != 0 {
		t.Fatalf("예상된 거절 뒤 원장이 바뀌었다: %v", ch)
	}
	// 같은 세션이 사람이 연 세션으로 관측되면 같은 키의 재시도가 다시 판정돼 선다(옛 409 를 재생하지 않는다 - 멱등 표에 없다).
	w = e.write(http.MethodPut, "/api/v1/sessions/"+worker+"/inbox",
		map[string]any{"socket": "/tmp/fd-test/w.sock", "mode": "default", "launch_observed": true, "attended": true}, withKey("door-key-1"))
	if w.Code != http.StatusOK {
		t.Fatalf("관측이 바뀐 뒤 같은 키 재시도 = %d %s, 200 이어야 한다", w.Code, w.Body.String())
	}
	if got := e.rawCell(`SELECT COALESCE(attended::text, 'NULL') FROM session WHERE id = '` + worker + `'`); got != "true" {
		t.Fatalf("선 적기의 관측 attended = %s, true 여야 한다", got)
	}

	codex := e.openSessionWith("cc-codex", map[string]any{"harness": "codex"})
	if r := put(codex, map[string]any{"socket": "/tmp/fd-test/c.sock", "attended": true}); r.StatusCode != http.StatusConflict {
		t.Fatalf("codex 세션이 attended=true 를 실어도 = %d, 409 여야 한다", r.StatusCode)
	}
	// 꼴 거절은 지금처럼 400 refused 다(문보다 앞).
	if w := e.write(http.MethodPut, "/api/v1/sessions/"+codex+"/inbox", map[string]any{"socket": "rel.sock"}); w.Code != http.StatusBadRequest ||
		errorOf(t, w)["code"] != "refused" {
		t.Fatalf("상대 경로 소켓 = %d %s, 400 refused 여야 한다", w.Code, w.Body.String())
	}

	old := e.openSessionWith("cc-old-plugin", map[string]any{"harness": "claude"})
	if r := put(old, map[string]any{"socket": "/tmp/fd-test/o.sock", "mode": "default"}); r.StatusCode != http.StatusOK {
		t.Fatalf("옛 플러그인의 첫 PUT = %d, 200 이어야 한다", r.StatusCode)
	}
	if n := e.rawCell(`SELECT COUNT(*) FROM session WHERE id = '` + old + `' AND launch_rel IS NULL AND attended IS NULL`); n != "1" {
		t.Fatalf("옛 PUT 의 생략이 관측을 만들었다(NULL 행 %s)", n)
	}
	if n := e.rawCell(`SELECT COUNT(*) FROM event WHERE kind = 'session.inbox.fail'`); n != "0" {
		t.Fatalf("예상된 거절이 실패 이벤트 %s 건을 남겼다", n)
	}
}

// 문은 인가 뒤다: 남의 기기 토큰은 조정 세션이 아닌 세션에도 403 session_not_yours 이고 원장이 그대로다.
func TestPutInboxDoorRunsAfterAuthorization(t *testing.T) {
	e := newEnv(t, func(o *Options) { o.Token = sharedToken })
	owner := e.bootstrapOn("admin").AccountID
	victim := bearer(e.device("m-victim", owner))
	other := bearer(e.device("m-other", owner))
	codex := e.openSessionWith("cc-codex", map[string]any{"harness": "codex"}, victim)
	before := e.ledgerPrint()
	w := e.write(http.MethodPut, "/api/v1/sessions/"+codex+"/inbox", map[string]any{"socket": "/tmp/fd-test/x.sock"}, other)
	if w.Code != http.StatusForbidden || errorOf(t, w)["code"] != "session_not_yours" {
		t.Fatalf("남의 기기 = %d %s, 403 session_not_yours 여야 한다", w.Code, w.Body.String())
	}
	if ch := changedTables(before, e.ledgerPrint()); len(ch) != 0 {
		t.Fatalf("거절 뒤 원장이 바뀌었다: %v", ch)
	}
	if w := e.write(http.MethodPut, "/api/v1/sessions/"+codex+"/inbox", map[string]any{"socket": "/tmp/fd-test/x.sock"}, victim); w.Code != http.StatusConflict {
		t.Fatalf("그 세션의 기기 = %d %s, 409 not_coordinator 여야 한다", w.Code, w.Body.String())
	}
}
