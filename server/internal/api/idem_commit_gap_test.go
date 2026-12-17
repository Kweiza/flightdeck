package api

import (
	"context"
	"net/http"
	"testing"

	"github.com/kweiza/flightdeck/internal/model"
	"github.com/kweiza/flightdeck/internal/store"
)

// 업무 커밋과 미들웨어의 멱등 기록 사이 틈.
//
// 미들웨어는 Persist 라우트(마무리 · 판단 · 발번)의 응답을 업무 커밋 **뒤에** 따로 커밋한다. 두 커밋 사이에 서버가 멈추면 업무만 남는다 -
// 여기서는 그 상태를 미들웨어의 저장을 고장 내(faultyBacking.put) 만든다: 업무는 커밋되고 미들웨어의 기록은 안 남는다. 그 뒤 재기동한
// 서버에 같은 키로 다시 보내면 서비스가 업무와 같은 Tx 에 남긴 기록이 재생돼야 한다.

// dieBetweenCommits 는 이 서버의 미들웨어 저장을 고장 낸다 - 업무 커밋 뒤 · 미들웨어 기록 전에 멈춘 것과 같은 상태가 남는다.
func (e *env) dieBetweenCommits() {
	e.t.Helper()
	e.srv.idem.db = faultyBacking{inner: e.srv.idem.db, put: errBrokenBacking}
}

// 판단: 같은 키의 재시도가 판단을 하나 더 남기지 않고 첫 201 의 판단(같은 id)을 받는다. 커밋 뒤에 재는 받을 세션은 「못 쟀다」로 말한다.
func TestJudgmentSurvivesDeathBetweenCommits(t *testing.T) {
	e := newEnv(t, nil)
	sess := e.openSession("cc-1")
	body := map[string]any{"project": testProject, "session_id": sess, "kind": "decision", "body": "되돌릴 수 없는 판단"}

	e.dieBetweenCommits()
	first := e.do(http.MethodPost, "/api/v1/judgments", body, withKey("cc-1:gap"))
	if first.Code != http.StatusCreated {
		t.Fatalf("첫 판단이 %d 다: %s", first.Code, first.Body.String())
	}
	if e.warnedWithError("멱등 기록 저장 실패") == 0 {
		t.Fatal("전제가 깨졌다 - 미들웨어 저장이 고장 나지 않았다")
	}
	e.restart()

	second := e.do(http.MethodPost, "/api/v1/judgments", body, withKey("cc-1:gap"))
	if second.Code != http.StatusCreated || second.Header().Get("Idempotency-Replayed") != "true" {
		t.Fatalf("재기동 뒤 같은 키가 %d replayed=%q - 업무 Tx 의 기록을 재생해야 한다: %s", second.Code,
			second.Header().Get("Idempotency-Replayed"), second.Body.String())
	}
	if got := e.judgmentCount(model.JudgmentDecision); got != 1 {
		t.Fatalf("두 커밋 사이에 멈춘 뒤 같은 키의 재시도로 판단이 %d 건이 됐다", got)
	}
	fj := decodeBody(t, first)["judgment"].(map[string]any)
	sb := decodeBody(t, second)
	if sj := sb["judgment"].(map[string]any); sj["id"] != fj["id"] {
		t.Fatalf("재생한 판단 id 가 %v 다 - 첫 응답은 %v", sj["id"], fj["id"])
	}
	if !failedAxis(sb, "recipients") {
		t.Fatalf("재생 응답이 받을 세션을 못 쟀다고 말하지 않는다 - 빈 목록이 「없다」로 읽힌다: %s", second.Body.String())
	}

	// 대조: 다른 키는 새로 처리된다(재기동 뒤 쓰기가 막힌 것이 아니다).
	if w := e.do(http.MethodPost, "/api/v1/judgments", body, withKey("cc-1:gap2")); w.Code != http.StatusCreated ||
		w.Header().Get("Idempotency-Replayed") != "" {
		t.Fatalf("다른 키가 %d replayed=%q: %s", w.Code, w.Header().Get("Idempotency-Replayed"), w.Body.String())
	}
	if got := e.judgmentCount(model.JudgmentDecision); got != 2 {
		t.Fatalf("다른 키인데 판단이 %d 건이다", got)
	}
}

// 발번: 같은 키의 재시도가 번호를 하나 더 태우지 않는다.
func TestCounterSurvivesDeathBetweenCommits(t *testing.T) {
	e := newEnv(t, nil)
	e.openSession("cc-1") // 프로젝트를 만든다
	body := map[string]any{"project": testProject}

	e.dieBetweenCommits()
	first := e.do(http.MethodPost, "/api/v1/counters/rev/next", body, withKey("cc-1:alloc"))
	if first.Code != http.StatusOK || decodeBody(t, first)["value"] != float64(1) {
		t.Fatalf("첫 발번이 %d 다: %s", first.Code, first.Body.String())
	}
	e.restart()

	second := e.do(http.MethodPost, "/api/v1/counters/rev/next", body, withKey("cc-1:alloc"))
	if second.Code != http.StatusOK || second.Header().Get("Idempotency-Replayed") != "true" ||
		decodeBody(t, second)["value"] != float64(1) {
		t.Fatalf("재기동 뒤 같은 키가 %d replayed=%q - 첫 번호 1 을 재생해야 한다: %s", second.Code,
			second.Header().Get("Idempotency-Replayed"), second.Body.String())
	}
	if n, err := e.st.PeekCounter(context.Background(), testProject, "rev"); err != nil || n != 1 {
		t.Fatalf("같은 키의 재시도가 번호를 태웠다: 지금 값 %d (%v)", n, err)
	}
}

// 마무리: 같은 키의 재시도가 판단을 하나 더 남기거나 닫힌 항목 거절을 받지 않고 첫 200 을 받는다. 커밋 뒤의 되읽기 축은 「못 쟀다」다.
func TestFinishSurvivesDeathBetweenCommits(t *testing.T) {
	e := newEnv(t, nil)
	sess := e.openSession("cc-1")
	if w := e.write(http.MethodPost, "/api/v1/items", map[string]any{
		"project": testProject, "session_id": sess, "id": "gap-fin", "title": "제목", "body": "본문",
	}); w.Code != http.StatusCreated {
		t.Fatalf("등록이 %d 다: %s", w.Code, w.Body.String())
	}
	if w := e.write(http.MethodPost, "/api/v1/items/gap-fin/claim", map[string]any{
		"project": testProject, "session_id": sess,
	}); w.Code != http.StatusOK {
		t.Fatalf("선점이 %d 다: %s", w.Code, w.Body.String())
	}
	fin := map[string]any{"project": testProject, "session_id": sess, "outcome": "done", "title": "마무리", "body": "끝냈다"}

	e.dieBetweenCommits()
	first := e.do(http.MethodPost, "/api/v1/items/gap-fin/finish", fin, withKey("cc-1:fin"))
	if first.Code != http.StatusOK {
		t.Fatalf("첫 마무리가 %d 다: %s", first.Code, first.Body.String())
	}
	before := e.judgmentCount(model.JudgmentHandoff)
	e.restart()

	second := e.do(http.MethodPost, "/api/v1/items/gap-fin/finish", fin, withKey("cc-1:fin"))
	if second.Code != http.StatusOK || second.Header().Get("Idempotency-Replayed") != "true" {
		t.Fatalf("재기동 뒤 같은 키가 %d replayed=%q - 업무 Tx 의 기록을 재생해야 한다: %s", second.Code,
			second.Header().Get("Idempotency-Replayed"), second.Body.String())
	}
	if got := e.judgmentCount(model.JudgmentHandoff); got != before || before != 1 {
		t.Fatalf("핸드오프 판단이 재시도 전 %d · 뒤 %d 건이다 - 1 · 1 이어야 한다", before, got)
	}
	sb := decodeBody(t, second)
	if fj, sj := decodeBody(t, first)["judgment"].(map[string]any), sb["judgment"].(map[string]any); fj["id"] != sj["id"] {
		t.Fatalf("재생한 판단 id 가 %v 다 - 첫 응답은 %v", sj["id"], fj["id"])
	}
	if item := sb["item"].(map[string]any); item["State"] != "done" || item["ID"] != "gap-fin" {
		t.Fatalf("재생한 항목이 커밋한 사실이 아니다: %v", item)
	}
	if !failedAxis(sb, "item") {
		t.Fatalf("재생 응답이 항목 되읽기를 못 했다고 말하지 않는다: %s", second.Body.String())
	}
	if _, ok := sb["still_held"]; ok {
		t.Fatalf("재생 응답이 커밋 뒤에 재는 남은 선점을 단정한다: %v", sb["still_held"])
	}
}

// 커밋 뒤 미들웨어의 저장은 업무 Tx 의 기록을 다 지은 응답으로 갈아 끼운다 - 멈추지 않은 흔한 길의 재생은 첫 응답 바이트 그대로다.
func TestMiddlewareReplacesTheSealedRecordWithTheFullResponse(t *testing.T) {
	e := newEnv(t, nil)
	sess := e.openSession("cc-1")
	body := map[string]any{"project": testProject, "session_id": sess, "kind": "decision", "body": "본문"}
	first := e.do(http.MethodPost, "/api/v1/judgments", body, withKey("cc-1:full"))
	if first.Code != http.StatusCreated {
		t.Fatalf("첫 판단이 %d 다: %s", first.Code, first.Body.String())
	}
	rec, err := e.st.GetIdemRecord(context.Background(), "cc-1:full")
	if err != nil {
		t.Fatalf("멱등 기록을 못 읽었다: %v", err)
	}
	if string(rec.Body) != first.Body.String() {
		t.Fatalf("남은 기록이 첫 응답이 아니다(업무 Tx 의 기록이 안 갈렸다):\n%s\n%s", rec.Body, first.Body.String())
	}
}

// 지금 판정이 재생하지 않는 같은 지문의 옛 기록(예: 옛 판이 남긴 거절)이 있으면 업무 Tx 의 기록이 그것을 덮는다 - 덮지 못하고 되감으면
// 그 키의 재시도가 매번 5xx 다.
func TestSealedRecordReplacesAnUnreplayedRecordOfTheSameRequest(t *testing.T) {
	e := newEnv(t, nil)
	sess := e.openSession("cc-1")
	raw := `{"project":"` + testProject + `","session_id":"` + sess + `","kind":"decision","body":"본문"}`
	if err := e.st.PutIdemRecord(context.Background(), store.IdemRecord{Key: "cc-1:old",
		Fingerprint: Fingerprint(http.MethodPost, "/api/v1/judgments", []byte(raw)), Status: http.StatusForbidden,
		ContentType: contentTypeJSON, Body: []byte(`{"error":{"code":"forbidden"}}`)}, 0, 0); err != nil {
		t.Fatalf("옛 기록을 못 남겼다: %v", err)
	}
	w := e.do(http.MethodPost, "/api/v1/judgments", raw, withKey("cc-1:old"))
	if w.Code != http.StatusCreated || w.Header().Get("Idempotency-Replayed") != "" {
		t.Fatalf("옛 거절 기록이 있는 같은 요청이 %d replayed=%q - 새로 처리돼야 한다: %s", w.Code,
			w.Header().Get("Idempotency-Replayed"), w.Body.String())
	}
	if got := e.judgmentCount(model.JudgmentDecision); got != 1 {
		t.Fatalf("판단이 %d 건이다", got)
	}
}

// failedAxis 는 응답의 파생 신선도(failures)에 그 축이 있는가다.
func failedAxis(b map[string]any, axis string) bool {
	fs, _ := b["failures"].([]any)
	for _, f := range fs {
		if m, _ := f.(map[string]any); m["axis"] == axis {
			return true
		}
	}
	return false
}
