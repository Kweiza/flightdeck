package api

import (
	"net/http"
	"strings"
	"testing"
)

// TestAssignRoute 는 POST /api/v1/items/{id}/assign 의 표면을 두 엔진에서 잰다: 관리자는 바꾸고 응답에 전후값이 실리며, 회원 · 공용
// 토큰은 403, 없는 로그인은 404 이고 거절은 원장을 안 바꾼다.
func TestAssignRoute(t *testing.T) {
	for _, eng := range nulEngines {
		t.Run(string(eng), func(t *testing.T) {
			e := newEnvOn(t, eng, func(o *Options) { o.Token = sharedToken })
			admin := e.bootstrapOn("admin").AccountID
			e.rawExec("INSERT INTO account(id, login, display_name, role, created_at) VALUES (" +
				sqlLit("bob", "bob", "bob", "member", "2026-01-01T00:00:00.000000Z") + ")")
			adm := bearer(e.device("m-a", admin))
			mem := bearer(e.device("m-b", "bob"))
			e.openSessionWith("cc-a", nil, adm) // 프로젝트를 등록한다
			e.okBody(t, e.write(http.MethodPost, "/api/v1/items", map[string]any{
				"project": testProject, "id": "card", "title": "t", "body": "b"}, adm), "항목")

			path := "/api/v1/items/card/assign"
			got := e.okBody(t, e.write(http.MethodPost, path, map[string]any{"project": testProject, "login": "bob"}, adm), "assign")
			if got["before"] != "" || got["after"] != "bob" {
				t.Fatalf("응답 = %v", got)
			}
			if a := e.rawCell("SELECT assignee FROM item WHERE id = 'card'"); a != "bob" {
				t.Fatalf("담당자 칸 = %q", a)
			}
			e.assertRefusedUnchanged(t, "공용 토큰", http.StatusForbidden, "assign_forbidden", func() *httpResult {
				return resultOf(e.write(http.MethodPost, path, map[string]any{"project": testProject, "login": "admin"}, bearer(sharedToken)))
			})
			// bob 은 지금 담당자라 넘길 수 있다 - 그 뒤 bob 은 남의 카드라 못 가져온다
			e.okBody(t, e.write(http.MethodPost, path, map[string]any{"project": testProject, "login": "admin"}, mem), "넘기기")
			e.assertRefusedUnchanged(t, "회원", http.StatusForbidden, "assign_forbidden", func() *httpResult {
				return resultOf(e.write(http.MethodPost, path, map[string]any{"project": testProject, "login": "bob"}, mem))
			})
			e.assertRefusedUnchanged(t, "없는 로그인", http.StatusNotFound, "", func() *httpResult {
				return resultOf(e.write(http.MethodPost, path, map[string]any{"project": testProject, "login": "nobody"}, adm))
			})
		})
	}
}

// TestAssignHandoffReplays 는 넘기기의 멱등 재생이 넘긴 사람에게 저장된 성공을 내주는지 잰다 - 처음 처리로 담당자가 바뀌었어도
// 재판정은 그 처리가 본 담당자(응답의 before)로 한다(받은 사람 쪽 갈래는 service 의 TestAuthorizeAssignJudgesTheRecordedHandoff).
func TestAssignHandoffReplays(t *testing.T) {
	for _, eng := range nulEngines {
		t.Run(string(eng), func(t *testing.T) {
			e := newEnvOn(t, eng, func(o *Options) { o.Token = sharedToken })
			admin := e.bootstrapOn("admin").AccountID
			e.rawExec("INSERT INTO account(id, login, display_name, role, created_at) VALUES (" +
				sqlLit("bob", "bob", "bob", "member", "2026-01-01T00:00:00.000000Z") + "), (" +
				sqlLit("carol", "carol", "carol", "member", "2026-01-01T00:00:00.000000Z") + ")")
			adm := bearer(e.device("m-a", admin))
			bob := bearer(e.device("m-b", "bob"))
			e.openSessionWith("cc-a", nil, adm) // 프로젝트를 등록한다
			e.okBody(t, e.write(http.MethodPost, "/api/v1/items", map[string]any{
				"project": testProject, "id": "card", "title": "t", "body": "b"}, adm), "항목")
			path := "/api/v1/items/card/assign"
			e.okBody(t, e.write(http.MethodPost, path, map[string]any{"project": testProject, "login": "bob"}, adm), "맡기기")
			body := map[string]any{"project": testProject, "login": "carol"}
			if w := e.do(http.MethodPost, path, body, bob, withKey("as:1")); w.Code != http.StatusOK {
				t.Fatalf("넘기기 = %d %s", w.Code, w.Body.String())
			}
			w := e.do(http.MethodPost, path, body, bob, withKey("as:1"))
			if w.Code != http.StatusOK || w.Header().Get("Idempotency-Replayed") != "true" || !strings.Contains(w.Body.String(), `"before":"bob"`) {
				t.Fatalf("넘긴 사람의 재생 = %d replayed=%q %s", w.Code, w.Header().Get("Idempotency-Replayed"), w.Body.String())
			}
			if a := e.rawCell("SELECT assignee FROM item WHERE id = 'card'"); a != "carol" {
				t.Fatalf("담당자 칸 = %q", a)
			}
		})
	}
}

// TestOldBoardLabelsLandOnTheNewNames 는 옛 보드(공용 토큰, 옛 이름)의 세 동작을 새 서버에 보낸다: 세션이 사람 차례로 돌리고(FD_OWNER),
// 사람이 「선택」(owner 빼기 + owner-done 더하기), 보드의 「대기」 이동(owner-ask 더하기). 원장에는 새 이름 하나씩만 남고 사람
// 차례에는 담당자(소유자 계정)가 있다.
func TestOldBoardLabelsLandOnTheNewNames(t *testing.T) {
	for _, eng := range nulEngines {
		t.Run(string(eng), func(t *testing.T) {
			e := newEnvOn(t, eng, func(o *Options) { o.Token = sharedToken })
			owner := e.bootstrapOn("admin").AccountID
			shared := bearer(sharedToken)
			e.openSessionWith("cc-a", nil, shared) // 프로젝트를 등록한다
			e.okBody(t, e.write(http.MethodPost, "/api/v1/items", map[string]any{
				"project": testProject, "id": "card", "title": "t", "body": "b"}, shared), "항목")
			label := func(add, rm []string) {
				t.Helper()
				e.okBody(t, e.write(http.MethodPost, "/api/v1/items/card/label", map[string]any{
					"project": testProject, "add": add, "rm": rm}, shared), "꼬리표")
			}
			row := func() string {
				return e.rawCell("SELECT labels || '/' || COALESCE(assignee, '-') FROM item WHERE id = 'card'")
			}
			label([]string{"status:owner"}, []string{"status:running"})
			if got := row(); got != `["status:human"]/`+owner {
				t.Fatalf("사람 차례 = %s", got)
			}
			label([]string{"status:owner-done"}, []string{"status:owner"})
			if got := row(); got != `["status:human-done"]/`+owner {
				t.Fatalf("선택 = %s", got)
			}
			label([]string{"status:owner-ask"}, nil)
			if got := row(); got != `["status:human-ask"]/`+owner {
				t.Fatalf("대기 = %s", got)
			}
		})
	}
}

// TestNoAssigneeAccountIsNotReplayed 는 「아직 준비 안 됨」 409(no_assignee_account)가 멱등 기록에 안 남는 것이다: 계정 없는 원장에서
// 공용 토큰의 사람 차례 쓰기가 409 를 받고, 첫 관리자를 만든 뒤 같은 키로 다시 보내면 재생이 아니라 새로 처리되어 선다. 원장의 멱등
// 표에도 그 409 의 행이 없다.
func TestNoAssigneeAccountIsNotReplayed(t *testing.T) {
	for _, eng := range nulEngines {
		t.Run(string(eng), func(t *testing.T) {
			e := newEnvOn(t, eng, func(o *Options) { o.Token = sharedToken })
			shared := bearer(sharedToken)
			e.openSessionWith("cc-a", nil, shared) // 프로젝트를 등록한다
			e.okBody(t, e.write(http.MethodPost, "/api/v1/items", map[string]any{
				"project": testProject, "id": "card", "title": "t", "body": "b"}, shared), "항목")
			body := map[string]any{"project": testProject, "add": []string{"status:human"}}
			before := e.rawCount("idempotency")
			w := e.do(http.MethodPost, "/api/v1/items/card/label", body, shared, withKey("hook:1"))
			if w.Code != http.StatusConflict || !strings.Contains(w.Body.String(), "no_assignee_account") {
				t.Fatalf("계정 없는 원장 = %d %s", w.Code, w.Body.String())
			}
			if after := e.rawCount("idempotency"); after != before {
				t.Fatalf("준비 안 됨 409 가 원장 멱등 표에 %d행을 남겼다", after-before)
			}
			owner := e.bootstrapOn("admin").AccountID
			w = e.do(http.MethodPost, "/api/v1/items/card/label", body, shared, withKey("hook:1"))
			if w.Code != http.StatusOK || w.Header().Get("Idempotency-Replayed") != "" {
				t.Fatalf("부트스트랩 뒤 같은 키 = %d replayed=%q %s", w.Code, w.Header().Get("Idempotency-Replayed"), w.Body.String())
			}
			if got := e.rawCell("SELECT labels || '/' || COALESCE(assignee, '-') FROM item WHERE id = 'card'"); got != `["status:human"]/`+owner {
				t.Fatalf("재시도 뒤 = %s", got)
			}
		})
	}
	for _, c := range []struct {
		status int
		code   string
		keep   bool
	}{{409, "no_assignee_account", false}, {409, "assignee_disabled", false}, {409, "item_closed", true},
		{200, "no_assignee_account", true}, {400, "", true}} {
		if KeepIdemResponse(c.status, c.code) != c.keep {
			t.Errorf("KeepIdemResponse(%d, %q) = %v", c.status, c.code, !c.keep)
		}
	}
	if got := RecordedErrorCode([]byte(`{"error":{"code":"no_assignee_account","message":"m"}}`)); got != "no_assignee_account" {
		t.Errorf("RecordedErrorCode = %q", got)
	}
}

// TestDisabledOwnerIsNotReplayedFromMemory 는 꺼진 소유자 계정 때문에 선 사람 차례 쓰기(409 assignee_disabled)도 「아직 준비 안 됨」이라
// **메모리 멱등 표**에 안 남는 것이다: 소유자 계정을 다시 켠 뒤 같은 키(훅의 고정 키)로 보내면 재생이 아니라 새로 처리되어 선다.
// /label 은 원장 멱등 대상이 아니라(JudgePersistIdempotency) 이 재시도가 볼 수 있는 옛 기록은 메모리 표뿐이다 - 원장 층은
// TestDisabledOwnerIsNotReplayedFromLedger(POST /api/v1/items)가 잰다.
func TestDisabledOwnerIsNotReplayedFromMemory(t *testing.T) {
	for _, eng := range nulEngines {
		t.Run(string(eng), func(t *testing.T) {
			e := newEnvOn(t, eng, func(o *Options) { o.Token = sharedToken })
			const path = "/api/v1/items/card/label"
			if JudgePersistIdempotency(http.MethodPost, path).Persist {
				t.Fatal("전제가 깨졌다 - /label 이 원장 멱등 대상이 됐다. 이 시험은 메모리 층만 잰다(원장 층 시험을 함께 고쳐라)")
			}
			owner := e.bootstrapOn("admin").AccountID
			shared := bearer(sharedToken)
			e.openSessionWith("cc-a", nil, shared) // 프로젝트를 등록한다
			e.okBody(t, e.write(http.MethodPost, "/api/v1/items", map[string]any{
				"project": testProject, "id": "card", "title": "t", "body": "b"}, shared), "항목")
			e.rawExec("UPDATE account SET disabled_at = '2026-01-02T00:00:00.000000Z' WHERE id = " + sqlLit(owner))
			body := map[string]any{"project": testProject, "add": []string{"status:human"}}
			w := e.do(http.MethodPost, path, body, shared, withKey("hook:2"))
			if w.Code != http.StatusConflict || !strings.Contains(w.Body.String(), "assignee_disabled") {
				t.Fatalf("꺼진 소유자 = %d %s", w.Code, w.Body.String())
			}
			if got := e.rawCell("SELECT labels || '/' || COALESCE(assignee, '-') FROM item WHERE id = 'card'"); got != `[]/-` {
				t.Fatalf("거절 뒤 = %s", got)
			}
			e.rawExec("UPDATE account SET disabled_at = NULL WHERE id = " + sqlLit(owner))
			w = e.do(http.MethodPost, path, body, shared, withKey("hook:2"))
			if w.Code != http.StatusOK || w.Header().Get("Idempotency-Replayed") != "" {
				t.Fatalf("소유자를 켠 뒤 같은 키 = %d replayed=%q %s", w.Code, w.Header().Get("Idempotency-Replayed"), w.Body.String())
			}
			if got := e.rawCell("SELECT labels || '/' || COALESCE(assignee, '-') FROM item WHERE id = 'card'"); got != `["status:human"]/`+owner {
				t.Fatalf("재시도 뒤 = %s", got)
			}
		})
	}
}

// TestDisabledOwnerIsNotReplayedFromLedger 는 같은 409 assignee_disabled 가 **원장 멱등 표**에도 안 남는 것이다. 원장 멱등 대상인
// POST /api/v1/items(JudgePersistIdempotency)에서 꺼진 소유자로 사람 차례 항목을 만들다 409 를 받고, 서버를 다시 세워(메모리 표가
// 빈다) 소유자를 켠 뒤 같은 키로 보내면 원장이 옛 409 를 재생하지 않고 새로 처리해 선다. 원장 표의 행 수로도 잰다.
// 대조: 그 성공은 원장 표에 한 행으로 남고, 다시 세운 뒤 같은 키는 원장에서 재생된다 - 이 시험이 원장 층을 실제로 본다.
func TestDisabledOwnerIsNotReplayedFromLedger(t *testing.T) {
	for _, eng := range nulEngines {
		t.Run(string(eng), func(t *testing.T) {
			e := newEnvOn(t, eng, func(o *Options) { o.Token = sharedToken })
			const path = "/api/v1/items"
			if !JudgePersistIdempotency(http.MethodPost, path).Persist {
				t.Fatal("전제가 깨졌다 - 항목 추가가 원장 멱등 대상이 아니다")
			}
			owner := e.bootstrapOn("admin").AccountID
			shared := bearer(sharedToken)
			e.openSessionWith("cc-a", nil, shared) // 프로젝트를 등록한다
			e.rawExec("UPDATE account SET disabled_at = '2026-01-02T00:00:00.000000Z' WHERE id = " + sqlLit(owner))
			body := map[string]any{"project": testProject, "id": "card", "title": "t", "body": "b", "labels": []string{"status:human"}}
			items, before := e.rawCount("item"), e.rawCount("idempotency")
			w := e.do(http.MethodPost, path, body, shared, withKey("hook:3"))
			if w.Code != http.StatusConflict || !strings.Contains(w.Body.String(), "assignee_disabled") {
				t.Fatalf("꺼진 소유자 = %d %s", w.Code, w.Body.String())
			}
			if n, m := e.rawCount("item"), e.rawCount("idempotency"); n != items || m != before {
				t.Fatalf("꺼진 소유자 409 가 원장에 남았다: item %d→%d · idempotency %d→%d", items, n, before, m)
			}
			e.restart() // 메모리 표를 비운다 - 아래 재시도가 볼 수 있는 옛 기록은 원장 표뿐이다
			e.rawExec("UPDATE account SET disabled_at = NULL WHERE id = " + sqlLit(owner))
			w = e.do(http.MethodPost, path, body, shared, withKey("hook:3"))
			if w.Code != http.StatusCreated || w.Header().Get("Idempotency-Replayed") != "" {
				t.Fatalf("소유자를 켠 뒤 같은 키 = %d replayed=%q %s", w.Code, w.Header().Get("Idempotency-Replayed"), w.Body.String())
			}
			if got := e.rawCell("SELECT labels || '/' || COALESCE(assignee, '-') FROM item WHERE id = 'card'"); got != `["status:human"]/`+owner {
				t.Fatalf("재시도 뒤 = %s", got)
			}
			if m := e.rawCount("idempotency"); m != before+1 {
				t.Fatalf("성공이 원장 멱등 표에 %d행 - 1행이어야 한다(아니면 이 시험이 원장 층을 못 본다)", m-before)
			}
			e.restart()
			w = e.do(http.MethodPost, path, body, shared, withKey("hook:3"))
			if w.Code != http.StatusCreated || w.Header().Get("Idempotency-Replayed") != "true" {
				t.Fatalf("대조 - 다시 세운 뒤 같은 키 = %d replayed=%q %s", w.Code, w.Header().Get("Idempotency-Replayed"), w.Body.String())
			}
		})
	}
}
