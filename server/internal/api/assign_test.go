package api

import (
	"net/http"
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
