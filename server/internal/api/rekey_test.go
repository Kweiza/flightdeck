package api

import (
	"context"
	"net/http"
	"testing"
	"time"

	"github.com/kweiza/flightdeck/internal/store"
)

// rekey 표면 — 훅이 /clear·compact 로 갈린 대화의 새 cc 를 카드에 반영하는 경로다.
//
// ★ 소비자 좌표계로만 단정한다: HTTP 상태코드·응답 본문, 그리고 저장소를 직접 쳐서
// "정말 옮겨졌는가"를 본다(렌더된 문자열이 아니라).

func TestRekeyMovesTheCardAndReturnsIt(t *testing.T) {
	e := newEnv(t, nil)
	sess := e.openSession("cc-old")

	res := e.write(http.MethodPost, "/api/v1/sessions/"+sess+"/rekey",
		map[string]any{"cc_session_id": "cc-new"})
	if res.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200\n%s", res.Code, res.Body.String())
	}
	body := decodeBody(t, res)
	if got, _ := body["CCSessionID"].(string); got != "cc-new" {
		t.Errorf("응답의 cc = %q, want %q — %s", got, "cc-new", res.Body.String())
	}

	// ★ 저장소를 직접 쳐서 단정한다 — 응답이 옳아도 실제로 안 옮겨졌을 수 있다.
	again, err := e.st.GetSession(context.Background(), sess)
	if err != nil {
		t.Fatalf("GetSession: %v", err)
	}
	if again.CCSessionID != "cc-new" {
		t.Fatalf("저장소의 cc = %q, want %q", again.CCSessionID, "cc-new")
	}
}

// ★ 같은 env 안의 openSession 호출은 machine_id·worktree 를 공유한다(helper_test.go 의
// openSession 이 e.repo 를 worktree 로 고정한다) — 그래서 cc 만 다른 두 세션을 열면
// UNIQUE(machine_id, worktree, cc_session_id) 충돌이 그대로 재현된다.
func TestRekeyToATakenCCIs409(t *testing.T) {
	e := newEnv(t, nil)
	a := e.openSession("cc-a")
	_ = e.openSession("cc-b")

	res := e.write(http.MethodPost, "/api/v1/sessions/"+a+"/rekey",
		map[string]any{"cc_session_id": "cc-b"})
	if res.Code != http.StatusConflict {
		t.Fatalf("status = %d, want 409 — 훅이 폴백 사유를 구분 못 한다\n%s", res.Code, res.Body.String())
	}
}

func TestRekeyOnAMissingCardIs404(t *testing.T) {
	e := newEnv(t, nil)
	res := e.write(http.MethodPost, "/api/v1/sessions/no-such/rekey",
		map[string]any{"cc_session_id": "cc-new"})
	if res.Code != http.StatusNotFound {
		t.Fatalf("status = %d, want 404\n%s", res.Code, res.Body.String())
	}
	if got := errorOf(t, res)["code"]; got != "not_found" {
		t.Errorf("code = %v, want not_found", got)
	}
}

// ★ 빈 cc 는 스토어 계층에서 fmt.Errorf 로 나온다(store.ConflictError·NotFoundError 가
// 아니다) — ClassifyError 의 화이트리스트에 안 걸리면 폴백은 500 이다. 훅에게는
// 4xx(재시도해도 안 바뀜)와 500(서버 결함, 재시도 대상)이 다른 이야기이므로 이 시험이 막는다.
func TestRekeyWithAnEmptyCCIs4xx(t *testing.T) {
	e := newEnv(t, nil)
	sess := e.openSession("cc-old")
	res := e.write(http.MethodPost, "/api/v1/sessions/"+sess+"/rekey",
		map[string]any{"cc_session_id": ""})
	if res.Code < 400 || res.Code >= 500 {
		t.Fatalf("status = %d, want 4xx\n%s", res.Code, res.Body.String())
	}
}

// ★ 무언가 든 카드의 rekey 는 409 rekey_holds_work 다(fd 꼴 JSON 오류 본문 - 옛 훅은 이것을 경고로 삼키고 새 cc 로 새 카드를 연다). 원장의
// cc 는 그대로다. 그리고 그 거절은 멱등 표에 남지 않는다 - 보유물을 푼 뒤 같은 키의 재시도는 옛 409 를 재생하지 않고 다시 판정해 선다.
func TestRekeyOfACardHoldingWorkIs409AndNotReplayed(t *testing.T) {
	e := newEnv(t, nil)
	ctx := context.Background()
	sess := e.openSession("cc-old")
	e.addItems(sess, "rk-held")
	if _, err := e.st.ClaimItem(ctx, testProject, "rk-held", sess, time.Time{}); err != nil {
		t.Fatal(err)
	}
	res := e.write(http.MethodPost, "/api/v1/sessions/"+sess+"/rekey",
		map[string]any{"cc_session_id": "cc-new"}, withKey("rk-key-1"))
	if res.Code != http.StatusConflict {
		t.Fatalf("status = %d, want 409\n%s", res.Code, res.Body.String())
	}
	if got := errorOf(t, res)["code"]; got != store.CodeRekeyHoldsWork {
		t.Fatalf("code = %v, want %s", got, store.CodeRekeyHoldsWork)
	}
	if got, _ := e.st.GetSession(ctx, sess); got.CCSessionID != "cc-old" {
		t.Fatalf("거절인데 저장소의 cc 가 %q 다", got.CCSessionID)
	}

	if err := e.st.ReleaseClaim(ctx, testProject, "rk-held", sess); err != nil {
		t.Fatal(err)
	}
	res = e.write(http.MethodPost, "/api/v1/sessions/"+sess+"/rekey",
		map[string]any{"cc_session_id": "cc-new"}, withKey("rk-key-1"))
	if res.Code != http.StatusOK {
		t.Fatalf("보유물을 푼 뒤 같은 키의 재시도 = %d, want 200(옛 409 재생 금지)\n%s", res.Code, res.Body.String())
	}
	if got, _ := e.st.GetSession(ctx, sess); got.CCSessionID != "cc-new" {
		t.Fatalf("저장소의 cc = %q, want cc-new", got.CCSessionID)
	}
}
