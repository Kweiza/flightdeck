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
	sess := e.openSession("cc-1")
	t.Run("POST /items/card - body 없이 decision 만", func(t *testing.T) {
		w := e.write(http.MethodPost, "/api/v1/items/card", map[string]any{"project": testProject, "session_id": sess, "id": "dec",
			"title": "고를 일", "decision": cardDecision()})
		if w.Code != http.StatusCreated {
			t.Fatalf("%d %s", w.Code, w.Body.String())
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
		body := "### 질문\n" + tok + " 어느 쪽?\n### 보기\n- 가: 하나\n- 나: 둘\n선택: 가 / 나"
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
