package api

import (
	"context"
	"net/http"
	"testing"
	"time"

	"github.com/kweiza/flightdeck/internal/model"
	"github.com/kweiza/flightdeck/internal/service"
	"github.com/kweiza/flightdeck/internal/store"
)

// rekey 표면 — 아무것도 안 든 카드의 cc 를 옮기는 경로다. 지금 훅은 부르지 않고(/clear 는 언제나 새 카드), 남은 호출자는 옛 linux 훅이다.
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

// ★ 비었을 때만 닫기(POST /sessions/{id}/close-idle - /clear 의 SessionEnd 훅): 레인을 든 카드는 409 session_holds_work 이고 열린 채다. 그
// 거절은 멱등 표에 남지 않는다 - 레인을 푼 뒤 같은 키의 재시도는 옛 409 를 재생하지 않고 닫는다.
func TestCloseIdleOfACardHoldingALaneIs409AndNotReplayed(t *testing.T) {
	e := newEnv(t, nil)
	ctx := context.Background()
	sess := e.openSession("cc-idle")
	if _, err := e.st.AcquireResource(ctx, testProject, "lane", store.Holder{SessionID: sess}, time.Now()); err != nil {
		t.Fatal(err)
	}
	res := e.write(http.MethodPost, "/api/v1/sessions/"+sess+"/close-idle", map[string]any{"why": "/clear"}, withKey("ci-key-1"))
	if res.Code != http.StatusConflict {
		t.Fatalf("status = %d, want 409\n%s", res.Code, res.Body.String())
	}
	if got := errorOf(t, res)["code"]; got != store.CodeSessionHoldsWork {
		t.Fatalf("code = %v, want %s", got, store.CodeSessionHoldsWork)
	}
	if got, _ := e.st.GetSession(ctx, sess); got.State == model.SessionDone {
		t.Fatal("거절인데 카드가 닫혔다")
	}

	if err := e.st.ReleaseResource(ctx, testProject, "lane", store.Holder{SessionID: sess}); err != nil {
		t.Fatal(err)
	}
	res = e.write(http.MethodPost, "/api/v1/sessions/"+sess+"/close-idle", map[string]any{"why": "/clear"}, withKey("ci-key-1"))
	if res.Code != http.StatusOK {
		t.Fatalf("레인을 푼 뒤 같은 키의 재시도 = %d, want 200(옛 409 재생 금지)\n%s", res.Code, res.Body.String())
	}
	if got, _ := e.st.GetSession(ctx, sess); got.State != model.SessionDone {
		t.Fatalf("빈 카드가 %q 다 - 닫혀야 한다", got.State)
	}
}

// ★ 이미 닫힌 카드의 비었을 때만 닫기는 원장에 아무것도 안 쓰고(service.CloseIdle 의 changed 거짓), SSE 상태 알림도 다시 내지 않는다 - 같은
// /clear 의 SessionEnd 가 두 번 와도 다른 세션의 화면은 한 번만 깨운다. 응답은 그대로 200 과 그 카드다.
func TestCloseIdleOfAClosedCardPublishesNothing(t *testing.T) {
	e := newEnv(t, nil)
	sess := e.openSession("cc-idle-twice")
	sub := e.srv.hub.Subscribe(testProject, StreamOwner{})
	defer e.srv.hub.Unsubscribe(sub)

	e.okBody(t, e.write(http.MethodPost, "/api/v1/sessions/"+sess+"/close-idle", map[string]any{"why": "/clear"}, withKey("ci-twice-1")), "첫 닫기")
	if ev := nextEvent(t, sub); ev.Kind != "session.state" || ev.SessionID != sess {
		t.Fatalf("첫 닫기의 알림 = %+v", ev)
	}
	body := e.okBody(t, e.write(http.MethodPost, "/api/v1/sessions/"+sess+"/close-idle", map[string]any{"why": "/clear"}, withKey("ci-twice-2")), "둘째 닫기")
	noEvent(t, sub, "이미 닫힌 카드의 둘째 닫기")
	if got, _ := body["session"].(map[string]any); got == nil || got["ID"] != sess {
		t.Fatalf("둘째 닫기의 응답에 그 카드가 없다: %v", body)
	}
}

// ★ 종료 훅이 본 대화(session_cc)가 카드의 지금 대화가 아니면 409 session_conversation_moved 이고 열린 채다 - 늦게 닿은 옛 대화의 종료 훅이
// 그 사이 다른 대화로 옮겨진 카드를 닫지 않는다. 같은 대화의 닫기는 그대로 닫는다.
func TestCloseIdleOfAMovedCardIs409(t *testing.T) {
	e := newEnv(t, nil)
	ctx := context.Background()
	sess := e.openSession("cc-idle-old")
	res := e.write(http.MethodPost, "/api/v1/sessions/"+sess+"/close-idle", map[string]any{"why": "/clear", "session_cc": "cc-somebody-else"},
		withKey("ci-moved-1"))
	if res.Code != http.StatusConflict || errorOf(t, res)["code"] != service.CodeSessionConversationMoved {
		t.Fatalf("다른 대화의 종료 훅 = %d %s", res.Code, res.Body.String())
	}
	if got, _ := e.st.GetSession(ctx, sess); got.State == model.SessionDone {
		t.Fatal("거절인데 카드가 닫혔다")
	}
	e.okBody(t, e.write(http.MethodPost, "/api/v1/sessions/"+sess+"/close-idle", map[string]any{"why": "/clear", "session_cc": "cc-idle-old"},
		withKey("ci-moved-2")), "같은 대화의 닫기")
	if got, _ := e.st.GetSession(ctx, sess); got.State != model.SessionDone {
		t.Fatalf("같은 대화의 닫기 뒤 카드가 %q 다", got.State)
	}
}
