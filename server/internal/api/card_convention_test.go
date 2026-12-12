package api

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"testing"

	"github.com/kweiza/flightdeck/internal/auth"
	"github.com/kweiza/flightdeck/internal/service"
)

// 카드 칸의 REST 표면 시험이다: 전용 경로 · 옛 경로 거절 · 400 card_convention 응답 꼴 · 메아리 가림 · 500 고정 문구 · healthz.

func cardDecision() map[string]any {
	return map[string]any{
		"question": "어느 쪽?", "background": "둘이 있다.",
		"options":   []map[string]any{{"name": "가", "body": "가 설명"}, {"name": "나", "body": "나 설명"}},
		"recommend": map[string]any{"name": "나", "why": "나가 낫다."},
		"judges":    []map[string]any{{"judge": "Opus", "pick": "나", "why": "싸다"}},
	}
}

const cardDecisionBody = "### 질문\n어느 쪽?\n### 배경\n둘이 있다.\n### 보기: 가\n가 설명\n### 보기: 나 (추천)\n나 설명\n### 추천\n→ 나\n나가 낫다.\n" +
	"Opus: 나 - 싸다\n선택: 가 | 나 (추천)"

type cardErrBody struct {
	Error struct {
		Code     string `json:"code"`
		Message  string `json:"message"`
		Guidance string `json:"guidance"`
		Problems []struct {
			Code  string `json:"code"`
			Where string `json:"where"`
			Text  string `json:"text"`
		} `json:"problems"`
	} `json:"error"`
}

func decodeCardErr(t *testing.T, raw string) cardErrBody {
	t.Helper()
	var b cardErrBody
	if err := json.Unmarshal([]byte(raw), &b); err != nil {
		t.Fatalf("응답이 JSON 이 아니다: %v %s", err, raw)
	}
	return b
}

func TestCardRoutes(t *testing.T) {
	e := newEnv(t, nil)
	cardOwner(e)
	sess := e.openSession("cc-1")
	t.Run("POST /items - 결정 칸 없는 등록은 turn 칸째 빠진다(사람 차례 꼬리표를 줘도)", func(t *testing.T) {
		w := e.write(http.MethodPost, "/api/v1/items", map[string]any{"project": testProject, "session_id": sess, "id": "plain-human",
			"title": "t", "body": "b", "labels": []string{"status:human"}})
		if w.Code != http.StatusCreated || strings.Contains(w.Body.String(), `"turn"`) {
			t.Fatalf("%d %s", w.Code, w.Body.String())
		}
	})
	t.Run("POST /items/card - body 없이 decision 만", func(t *testing.T) {
		w := e.write(http.MethodPost, "/api/v1/items/card", map[string]any{"project": testProject, "session_id": sess, "id": "dec",
			"title": "고를 일", "decision": cardDecision()})
		if w.Code != http.StatusCreated {
			t.Fatalf("%d %s", w.Code, w.Body.String())
		}
		// 결정 칸 카드는 서버가 사람 차례로 들인다 - 응답의 turn 칸이 그것을 말한다.
		if !strings.Contains(w.Body.String(), `"turn":"entered"`) {
			t.Fatalf("응답에 turn 이 없다: %s", w.Body.String())
		}
		if it, err := e.st.GetItem(context.Background(), testProject, "dec"); err != nil || it.Body != cardDecisionBody {
			t.Fatalf("저장 본문 %q %v", it.Body, err)
		}
	})
	t.Run("옛 경로에 칸 - 400 card_fields_route · 쓰기 0", func(t *testing.T) {
		for _, c := range []struct{ path, id string }{
			{"/api/v1/items", "old-route"},
			{"/api/v1/items/dec/amend", "dec"},
		} {
			w := e.write(http.MethodPost, c.path, map[string]any{"project": testProject, "session_id": sess, "id": c.id,
				"title": "t", "body": "b", "reason": "r", "lines": map[string]any{"human": []string{"본다"}}})
			if w.Code != http.StatusBadRequest || decodeCardErr(t, w.Body.String()).Error.Code != "card_fields_route" {
				t.Fatalf("%s → %d %s", c.path, w.Code, w.Body.String())
			}
		}
		if n := countRowsAPI(t, e, `SELECT count(*) FROM item WHERE id = 'old-route'`); n != 0 {
			t.Fatalf("항목 %d", n)
		}
		if it, _ := e.st.GetItem(context.Background(), testProject, "dec"); it.Body != cardDecisionBody {
			t.Fatalf("개정됐다: %q", it.Body)
		}
	})
	t.Run("POST /items/{id}/amend/card - lines 만", func(t *testing.T) {
		w := e.write(http.MethodPost, "/api/v1/items/dec/amend/card", map[string]any{"project": testProject, "session_id": sess,
			"reason": "r", "lines": map[string]any{"human": []string{"본다"}}})
		if w.Code != http.StatusOK {
			t.Fatalf("%d %s", w.Code, w.Body.String())
		}
		if it, _ := e.st.GetItem(context.Background(), testProject, "dec"); it.Body != cardDecisionBody+"\n\n사람: 본다" {
			t.Fatalf("%q", it.Body)
		}
	})
	t.Run("400 card_convention - problems · suggest · 토큰 가림 · 줄 끝 걷기", func(t *testing.T) {
		tok, _ := auth.NewToken(auth.DeviceToken)
		// 결정 덩이는 첫 줄 한 곳으로 알리므로, 글을 되비치는 줄(전각 콜론 사람 줄 - near_miss)에 토큰을 둔다.
		body := "사람： " + tok + " 확인\n\n### 질문\n" + tok + " 어느 쪽?\n### 보기: 가\n하나\n### 보기: 나\n둘\n선택: 가 / 나"
		w := e.write(http.MethodPost, "/api/v1/items", map[string]any{"project": testProject, "session_id": sess, "id": "hand",
			"title": "t", "body": body})
		raw := w.Body.String()
		if w.Code != http.StatusBadRequest {
			t.Fatalf("%d %s", w.Code, raw)
		}
		b := decodeCardErr(t, raw)
		if b.Error.Code != "card_convention" || len(b.Error.Problems) == 0 || b.Error.Problems[0].Code != "decision_handwritten" {
			t.Fatalf("%+v", b.Error)
		}
		if !strings.Contains(b.Error.Guidance, "서버가 읽은 결정") || !strings.Contains(b.Error.Guidance, `"question"`) {
			t.Fatalf("suggest 가 없다: %s", b.Error.Guidance)
		}
		if strings.Contains(raw, strings.TrimPrefix(tok, string(auth.DeviceToken))) {
			t.Fatalf("토큰 본문이 응답에 되비쳤다")
		}
		if len(b.Error.Problems) != 2 || b.Error.Problems[1].Code != "line_near_miss" || !strings.Contains(b.Error.Problems[1].Text, "확인") {
			t.Fatalf("토큰 줄의 문제가 없다: %+v", b.Error.Problems)
		}
		for _, p := range b.Error.Problems {
			if strings.ContainsAny(p.Where+p.Text, "\n\r") {
				t.Fatalf("줄 끝이 남았다: %+v", p)
			}
		}
		if n := countRowsAPI(t, e, `SELECT count(*) FROM item WHERE id = 'hand'`); n != 0 {
			t.Fatalf("항목 %d", n)
		}
	})
	t.Run("healthz card_fields", func(t *testing.T) {
		if w := e.do(http.MethodGet, "/healthz", nil); !strings.Contains(w.Body.String(), `"card_fields":true`) {
			t.Fatalf("%s", w.Body.String())
		}
	})
}

func TestCardFinishRoute(t *testing.T) {
	e := newEnv(t, nil)
	cardOwner(e)
	sess := e.openSession("cc-1")
	e.addItemIn(t, testProject, sess, "w", nil)
	if w := e.write(http.MethodPost, "/api/v1/items/w/claim", map[string]any{"project": testProject, "session_id": sess}); w.Code/100 != 2 {
		t.Fatalf("선점 %d %s", w.Code, w.Body.String())
	}
	fin := func(path string, fu map[string]any) *http.Response {
		w := e.write(http.MethodPost, path, map[string]any{"project": testProject, "session_id": sess, "outcome": "done",
			"body": "판단 본문", "followups": []map[string]any{fu}})
		return w.Result()
	}
	if r := fin("/api/v1/items/w/finish", map[string]any{"id": "f1", "title": "t", "decision": cardDecision()}); r.StatusCode != http.StatusBadRequest {
		t.Fatalf("옛 finish 경로의 칸: %d", r.StatusCode)
	}
	if r := fin("/api/v1/items/w/finish/card", map[string]any{"id": "f1", "title": "t", "decision": cardDecision()}); r.StatusCode != http.StatusOK {
		t.Fatalf("finish/card: %d", r.StatusCode)
	}
	if it, err := e.st.GetItem(context.Background(), testProject, "f1"); err != nil || it.Body != cardDecisionBody {
		t.Fatalf("후속 본문 %q %v", it.Body, err)
	}
}

func TestCardComposeFailedIsFixed500(t *testing.T) {
	c := ClassifyError(&service.CardComposeError{What: "add", Codes: []string{"verify_mismatch"}})
	if c.Status != http.StatusInternalServerError || c.Code != "card_compose_failed" || !c.Internal ||
		strings.Contains(c.Message, "verify_mismatch") {
		t.Fatalf("%+v", c)
	}
	// 감싼 오류도 같은 분류다.
	if c := ClassifyError(errors.Join(errors.New("x"), &service.CardComposeError{What: "amend"})); c.Code != "card_compose_failed" {
		t.Fatalf("%+v", c)
	}
}

// 전용 경로는 칸이 하나 이상인 쓰기만 받는다 - 칸 키 오타(서버 decode 는 모르는 키를 버린다)나 `lines: {}` 가 결정 없는 카드로 성공하지 않는다.
// 부모는 열린 채 · 후속 0 · 항목 0.
func TestCardRouteRefusesZeroFields(t *testing.T) {
	e := newEnv(t, nil)
	sess := e.openSession("cc-1")
	e.addItemIn(t, testProject, sess, "w", nil)
	if w := e.write(http.MethodPost, "/api/v1/items/w/claim", map[string]any{"project": testProject, "session_id": sess}); w.Code/100 != 2 {
		t.Fatalf("선점 %d %s", w.Code, w.Body.String())
	}
	for _, c := range []struct {
		path string
		body map[string]any
	}{
		{"/api/v1/items/card", map[string]any{"id": "zero", "title": "t", "body": "b", "decisions": cardDecision()}},
		{"/api/v1/items/card", map[string]any{"id": "zero", "title": "t", "body": "b", "lines": map[string]any{}}},
		{"/api/v1/items/w/amend/card", map[string]any{"reason": "r", "lines": map[string]any{}}},
		{"/api/v1/items/w/finish/card", map[string]any{"outcome": "done", "body": "판단",
			"followups": []map[string]any{{"id": "w-fu", "title": "t", "body": "b", "decisions": cardDecision()}}}},
	} {
		c.body["project"], c.body["session_id"] = testProject, sess
		w := e.write(http.MethodPost, c.path, c.body)
		if w.Code != http.StatusBadRequest || decodeCardErr(t, w.Body.String()).Error.Code != "card_fields_missing" {
			t.Fatalf("%s → %d %s", c.path, w.Code, w.Body.String())
		}
	}
	if n := countRowsAPI(t, e, `SELECT count(*) FROM item WHERE id IN ('zero', 'w-fu')`); n != 0 {
		t.Fatalf("항목 %d", n)
	}
	if it, _ := e.st.GetItem(context.Background(), testProject, "w"); it.State != "claimed" {
		t.Fatalf("부모가 닫혔다: %s", it.State)
	}
	if n := countRowsAPI(t, e, `SELECT count(*) FROM item_revision WHERE item_id = 'w'`); n != 0 {
		t.Fatalf("부모 개정 %d", n)
	}
}

// 카드 칸 마무리의 성공 응답은 재기동을 넘는다(옛 /finish 와 같은 영속 정책): 응답을 잃고 재기동한 뒤 같은 키로 다시 보내면 첫 200 과
// 같은 본문이 재생되고 판단 · 후속은 한 벌이다.
func TestCardFinishReplaysAcrossRestart(t *testing.T) {
	e := newEnv(t, nil)
	cardOwner(e)
	sess := e.openSession("cc-1")
	e.addItemIn(t, testProject, sess, "w", nil)
	if w := e.write(http.MethodPost, "/api/v1/items/w/claim", map[string]any{"project": testProject, "session_id": sess}); w.Code/100 != 2 {
		t.Fatalf("선점 %d %s", w.Code, w.Body.String())
	}
	body := map[string]any{"project": testProject, "session_id": sess, "outcome": "done", "body": "판단 본문",
		"followups": []map[string]any{{"id": "w-ask", "title": "고르기", "decision": cardDecision()}}}
	first := e.do(http.MethodPost, "/api/v1/items/w/finish/card", body, withKey("cc-1:fin"))
	if first.Code != http.StatusOK {
		t.Fatalf("첫 마무리 %d %s", first.Code, first.Body.String())
	}
	e.restart()
	second := e.do(http.MethodPost, "/api/v1/items/w/finish/card", body, withKey("cc-1:fin"))
	if second.Code != http.StatusOK || second.Header().Get("Idempotency-Replayed") != "true" || second.Body.String() != first.Body.String() {
		t.Fatalf("재기동 뒤 재시도 %d replayed=%q\n%s", second.Code, second.Header().Get("Idempotency-Replayed"), second.Body.String())
	}
	if n := countRowsAPI(t, e, `SELECT count(*) FROM item WHERE id = 'w-ask'`); n != 1 {
		t.Fatalf("후속 %d", n)
	}
	if n := countRowsAPI(t, e, `SELECT count(*) FROM judgment j JOIN judgment_link l ON l.judgment_id = j.id
		WHERE l.target_kind = 'item' AND l.target_id = 'w' AND j.kind = 'handoff'`); n != 1 {
		t.Fatalf("판단 %d", n)
	}
}

// cardOwner 는 원장에 소유자 계정을 둔다 - 결정 칸 카드(서버가 사람 차례로 들인다)의 담당자 기본값이다.
func cardOwner(e *env) {
	e.rawExec("INSERT INTO account(id, login, display_name, role, created_at) VALUES (" +
		sqlLit("owner", "owner", "owner", "admin", "2026-01-01T00:00:00.000000Z") + ")")
}
