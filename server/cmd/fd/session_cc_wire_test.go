package main

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/kweiza/flightdeck/internal/service"
)

// ccSpy 는 관문이 걸리는 쓰기(선점 · 마무리 · 꼬리표)와 선점 놓기의 본문, 추천 질의가 실은 대화 증명(session_cc)을 경로 끝말("claim" ·
// "finish" · "label" · "leave" · "next")마다 받아 둔다.
type ccSpy struct {
	mu  sync.Mutex
	got map[string][]string
}

func (s *ccSpy) wrap(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasPrefix(r.URL.Path, "/api/v1/items/") || r.URL.Path == claimLeavePath() {
			verb := r.URL.Path[strings.LastIndex(r.URL.Path, "/")+1:]
			cc, seen := "", false
			switch {
			case r.Method == http.MethodGet && verb == "next":
				cc, seen = r.URL.Query().Get("session_cc"), true
			case r.Method == http.MethodPost && (verb == "claim" || verb == "finish" || verb == "label" || verb == "leave"):
				raw, _ := io.ReadAll(r.Body)
				r.Body = io.NopCloser(bytes.NewReader(raw))
				var body struct {
					SessionCC string `json:"session_cc"`
				}
				_ = json.Unmarshal(raw, &body)
				cc, seen = body.SessionCC, true
			}
			if seen {
				s.mu.Lock()
				if s.got == nil {
					s.got = map[string][]string{}
				}
				s.got[verb] = append(s.got[verb], cc)
				s.mu.Unlock()
			}
		}
		next.ServeHTTP(w, r)
	})
}

func (s *ccSpy) take() map[string][]string {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := s.got
	s.got = nil
	return out
}

// 쓰기마다 그 요청을 만든 대화(session_cc)를 싣는다: MCP 는 그 도구 호출이 시작 때 확정한 (카드, cc) 의 cc(입력의 SessionCC)를 그대로 싣고 -
// 쓰기 때 세션 행을 다시 읽어 바꾸지 않는다 - fd 는 쓰기마다 정한 세션 행의 cc 를 싣는다. 그래서 호출 사이에 옛 훅이 행을 rekey(/clear)해도
// MCP 의 쓰기는 호출을 만든 대화 그대로 가고, 서버가 그것을 지난 대화(Past)로 잰다.
func TestWritesCarryTheConversationThatMadeThem(t *testing.T) {
	h := newHarness(t)
	spy := &ccSpy{}
	h.down()
	h.wrap = spy.wrap
	h.up()
	ctx := context.Background()
	for _, id := range []string{"cc-w1", "cc-w2", "cc-w3"} {
		if code, out := h.run("", "add", "--id", id, "--title", id, "--body", id+" 본문"); code != 0 {
			t.Fatalf("등록 %s(%d):\n%s", id, code, out)
		}
	}
	app := newApp(envOf(h.env), quietLogger(), t.TempDir(), strings.NewReader(""))
	opened, _, err := app.OpenSession(ctx, "cc-mcp-call", "")
	if err != nil {
		t.Fatal(err)
	}
	sess := opened.Session.ID
	spy.take()
	be := newMCPBackend(app)
	const call = "cc-mcp-call" // 도구 호출이 시작 때 확정한 cc
	if _, err := be.Pick(ctx, service.PickInput{Project: h.project, SessionID: sess, SessionCC: call}); err != nil {
		t.Fatalf("MCP 추천: %v", err)
	}
	if _, err := be.Pick(ctx, service.PickInput{Project: h.project, SessionID: sess, SessionCC: call, ItemID: "cc-w1"}); err != nil {
		t.Fatalf("MCP 선점: %v", err)
	}
	if _, err := be.SetLabels(ctx, service.LabelInput{Project: h.project, SessionID: sess, SessionCC: call, ItemID: "cc-w1", Add: []string{"x"}}); err != nil {
		t.Fatalf("MCP 꼬리표: %v", err)
	}
	if _, err := be.Pick(ctx, service.PickInput{Project: h.project, SessionID: sess, SessionCC: call, ItemID: "cc-w3"}); err != nil {
		t.Fatalf("MCP 선점(놓을 것): %v", err)
	}
	if _, err := be.LeaveClaim(ctx, service.LeaveInput{Project: h.project, SessionID: sess, SessionCC: call, ItemID: "cc-w3", Reason: "놓는다"}); err != nil {
		t.Fatalf("MCP 놓기: %v", err)
	}
	// 호출 사이에 옛 훅이 행을 다른 대화로 rekey 했다. 이 호출(마무리)은 그 전에 확정한 cc 를 그대로 싣고, 서버는 지난 대화의 쓰기로 거절한다 -
	// 행을 다시 읽어 새 cc 를 실으면 옛 대화의 요청이 새 대화의 쓰기로 통과한다.
	if _, err := h.st.Rekey(ctx, sess, "cc-mcp-rekeyed"); err != nil {
		t.Fatal(err)
	}
	if _, err := be.Finish(ctx, service.FinishInput{Project: h.project, SessionID: sess, SessionCC: call, ItemID: "cc-w1", Outcome: "done", Title: "t",
		Body: "끝"}); err == nil {
		t.Error("rekey 뒤 옛 대화가 확정한 cc 로 낸 마무리가 통과했다 - 지난 대화의 쓰기로 거절돼야 한다")
	}
	want := map[string][]string{"next": {call}, "claim": {call, call}, "label": {call}, "finish": {call}, "leave": {call}}
	if got := spy.take(); !sameCC(got, want) {
		t.Fatalf("MCP 쓰기의 session_cc %v, want %v", got, want)
	}

	for _, args := range [][]string{
		{"pick", "cc-w2"},
		{"label", "cc-w2", "--add", "x"},
		{"finish", "cc-w2", "--body", "끝"},
		{"pick", "cc-w3"},
		{"pick", "cc-w3", "--leave", "놓는다"},
	} {
		if code, out := h.runAs("cc-cli-a", args...); code != 0 {
			t.Fatalf("fd %v(%d):\n%s", args, code, out)
		}
	}
	want = map[string][]string{"claim": {"cc-cli-a", "cc-cli-a"}, "label": {"cc-cli-a"}, "finish": {"cc-cli-a"}, "leave": {"cc-cli-a"}}
	if got := spy.take(); !sameCC(got, want) {
		t.Fatalf("fd 쓰기의 session_cc %v, want %v", got, want)
	}
}

func sameCC(a, b map[string][]string) bool {
	if len(a) != len(b) {
		return false
	}
	for k, v := range a {
		if !slices.Equal(v, b[k]) {
			return false
		}
	}
	return true
}
