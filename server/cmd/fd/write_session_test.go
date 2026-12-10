package main

import (
	"bytes"
	"encoding/json"
	"io"
	"maps"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
)

// labelSpy 는 서버가 받은 꼬리표 쓰기(POST …/label)의 session_id 와 세션 열기(POST /api/v1/sessions) 수를 센다.
type labelSpy struct {
	mu     sync.Mutex
	labels []string // 받은 꼬리표 쓰기마다 session_id
	opens  int
}

func (s *labelSpy) wrap(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodPost && strings.HasPrefix(r.URL.Path, "/api/v1/items/") && strings.HasSuffix(r.URL.Path, "/label"):
			raw, _ := io.ReadAll(r.Body)
			r.Body = io.NopCloser(bytes.NewReader(raw))
			var req labelReq
			_ = json.Unmarshal(raw, &req)
			s.mu.Lock()
			s.labels = append(s.labels, req.SessionID)
			s.mu.Unlock()
		case r.Method == http.MethodPost && r.URL.Path == "/api/v1/sessions":
			s.mu.Lock()
			s.opens++
			s.mu.Unlock()
		}
		next.ServeHTTP(w, r)
	})
}

// take 는 지금까지 받은 꼬리표 쓰기의 세션 칸들과 세션 열기 수를 내고 비운다.
func (s *labelSpy) take() ([]string, int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	l, o := s.labels, s.opens
	s.labels, s.opens = nil, 0
	return l, o
}

// fd label 의 세션 몫(writeSession): 단서가 없으면 세션 없는 쓰기, 하네스의 세션 변수만이면 그 대화의 세션을 열어 싣고, FD_SESSION 만 ·
// 둘이 같은 세션이면 그 세션이다. 둘이 다른 세션 · 없는 FD_SESSION · 하네스 환경이 부딪힘(선언 없이 둘이 참) · 미도달(캐시뿐)이면 오류이고
// 꼬리표 쓰기를 **보내지 않는다** - 빈 세션으로 보내면 서버는 사람의 쓰기로 보고 물은 차례 관문을 연다.
func TestLabelSendsOnlyAFoundSession(t *testing.T) {
	h := newHarness(t)
	spy := &labelSpy{}
	h.down()
	h.wrap = spy.wrap
	h.up()
	h.addItem("ws-a")
	label := func(env map[string]string, tag string) (int, string) {
		return h.runEnv(env, "", "label", "ws-a", "--add", tag)
	}
	noCue := maps.Clone(h.env)
	delete(noCue, "CLAUDE_CODE_SESSION_ID")

	spy.take()
	if code, out := label(noCue, "t0"); code != 0 {
		t.Fatalf("단서 없음 rc=%d:\n%s", code, out)
	}
	if got, opens := spy.take(); len(got) != 1 || got[0] != "" || opens != 0 {
		t.Fatalf("단서 없음: 꼬리표 쓰기 세션 %q · 세션 열기 %d(want [\"\"] · 0)", got, opens)
	}

	if code, out := label(h.env, "t1"); code != 0 {
		t.Fatalf("cc 만 rc=%d:\n%s", code, out)
	}
	got, opens := spy.take()
	if len(got) != 1 || got[0] == "" || opens != 1 {
		t.Fatalf("cc 만: 꼬리표 쓰기 세션 %q · 세션 열기 %d(want 세션 하나 · 1)", got, opens)
	}
	mine := got[0]

	byID := maps.Clone(noCue)
	byID["FD_SESSION"] = mine
	both := maps.Clone(h.env)
	both["FD_SESSION"] = mine
	for name, env := range map[string]map[string]string{"FD_SESSION 만": byID, "둘이 같은 세션": both} {
		if code, out := label(env, "t2"); code != 0 {
			t.Fatalf("%s rc=%d:\n%s", name, code, out)
		}
		if got, opens := spy.take(); len(got) != 1 || got[0] != mine || opens != 0 {
			t.Fatalf("%s: 꼬리표 쓰기 세션 %q · 세션 열기 %d(want [%s] · 0)", name, got, opens, mine)
		}
	}

	other := maps.Clone(h.env)
	other["CLAUDE_CODE_SESSION_ID"] = "cc-other-session"
	if code, out := label(other, "t3"); code != 0 {
		t.Fatalf("다른 대화 rc=%d:\n%s", code, out)
	}
	theirs, _ := spy.take()
	if len(theirs) != 1 || theirs[0] == "" || theirs[0] == mine {
		t.Fatalf("전제: 다른 대화의 세션 %q", theirs)
	}
	clash := maps.Clone(h.env)
	clash["FD_SESSION"] = theirs[0]
	ghost := maps.Clone(noCue)
	ghost["FD_SESSION"] = "s-ghost"
	for name, c := range map[string]struct {
		env  map[string]string
		want string
	}{
		"둘이 다른 세션":      {clash, "세션 환경 둘이 다른 세션을 가리킨다"},
		"없는 FD_SESSION": {ghost, "세션 환경(FD_SESSION)의 세션"},
		"하네스가 부딪힌다":     {nestedEnv(h, nil), "하네스가 부딪힌다"},
	} {
		code, out := label(c.env, "t4")
		if code != 1 || !strings.Contains(out, "꼬리표를 고치지 않았다(쓰기 0)") || !strings.Contains(out, c.want) {
			t.Fatalf("%s rc=%d(want 1 · %q):\n%s", name, code, c.want, out)
		}
		if got, _ := spy.take(); len(got) != 0 {
			t.Fatalf("%s: 꼬리표 쓰기가 %d 번 나갔다(0 이어야 한다)", name, len(got))
		}
	}

	// 미도달: 세션 열기가 캐시(앞 열기의 응답)로 답해도 그 값은 안 쓴다 - 꼬리표 쓰기도 아웃박스에 안 쌓는다.
	h.down()
	code, out := label(h.env, "t5")
	h.up()
	if code != 1 || !strings.Contains(out, "꼬리표를 고치지 않았다(쓰기 0)") || !strings.Contains(out, "미도달 - 캐시 값은 안 쓴다") {
		t.Fatalf("미도달 rc=%d:\n%s", code, out)
	}
	if pend, err := newOutbox(envOf(h.env), h.home).List(); err != nil || len(pend) != 0 {
		t.Fatalf("미도달의 꼬리표 쓰기가 아웃박스에 %d 건(err=%v) 쌓였다", len(pend), err)
	}
	if got, _ := spy.take(); len(got) != 0 {
		t.Fatalf("미도달 뒤 꼬리표 쓰기가 %d 번 나갔다", len(got))
	}
	for _, l := range []string{"t0", "t1", "t2", "t3"} {
		if !hasLabel(h.item("ws-a"), l) {
			t.Fatalf("보낸 쓰기 %s 가 안 섰다: %v", l, h.item("ws-a").Labels)
		}
	}
	if it := h.item("ws-a"); hasLabel(it, "t4") || hasLabel(it, "t5") {
		t.Fatalf("보내지 않은 쓰기가 섰다: %v", it.Labels)
	}
}

// writeSession 의 다른 사용자도 같은 규칙이다: fd parent 는 하네스 환경이 부딪히면 부모 쓰기를 보내지 않는다(공용 도우미의 두 사용자).
func TestParentSendsNothingWhenTheHarnessClashes(t *testing.T) {
	h := newHarness(t)
	var parents atomic.Int64
	h.down()
	h.wrap = func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/parent") {
				parents.Add(1)
			}
			next.ServeHTTP(w, r)
		})
	}
	h.up()
	h.addItem("ws-kid")
	h.addItem("ws-mom")
	code, out := h.runEnv(nestedEnv(h, nil), "", "parent", "ws-kid", "ws-mom")
	if code != 1 || !strings.Contains(out, "바꾸지 않았다(쓰기 0)") || !strings.Contains(out, "하네스가 부딪힌다") {
		t.Fatalf("부딪힌 하네스의 fd parent rc=%d:\n%s", code, out)
	}
	if n := parents.Load(); n != 0 {
		t.Fatalf("부딪힌 하네스의 fd parent 가 부모 쓰기 POST %d 번을 보냈다", n)
	}
	// 대조: 선언을 실으면 같은 요청이 나간다(위 0 이 「경로를 못 셌다」가 아니다 - 계정 없는 이 원장의 답은 403 이라 rc 는 안 본다).
	if _, out := h.runEnv(nestedEnv(h, nil), "", "--harness", "claude", "parent", "ws-kid", "ws-mom"); parents.Load() != 1 {
		t.Fatalf("선언한 fd parent 의 부모 쓰기 POST %d(want 1):\n%s", parents.Load(), out)
	}
}

// ackSpy 는 서버가 받은 손 확인(POST /api/v1/notifications/{id}/ack)의 본문을 받아 두고 200 을 낸다(이 시험의 원장은 계정이 없어
// 알림 표면이 403 이다 - 클라이언트가 무엇을 싣는가만 잰다).
type ackSpy struct {
	mu     sync.Mutex
	bodies []string
}

func (s *ackSpy) wrap(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost && strings.HasPrefix(r.URL.Path, "/api/v1/notifications/") && strings.HasSuffix(r.URL.Path, "/ack") {
			raw, _ := io.ReadAll(r.Body)
			s.mu.Lock()
			s.bodies = append(s.bodies, string(raw))
			s.mu.Unlock()
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"notification":{"id":9,"project":"p","item":"c","kind":"comment","title":"t","created_at":"2026-01-01T00:00:00.000000Z","ack_via":"manual"},"unchanged":false}`))
			return
		}
		next.ServeHTTP(w, r)
	})
}

func (s *ackSpy) take() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := s.bodies
	s.bodies = nil
	return out
}

// fd inbox ack 는 세션 단서가 있으면 그 세션을 찾아 확인한 세션으로 싣는다(물은 차례의 답은 물은 대화의 확인이다). 단서가 없으면 빈
// 객체(세션 없는 손 확인), 하네스가 부딪히거나 FD_SESSION 이 없는 세션이면 보내지 않는다(쓰기 0, rc 1).
func TestInboxAckCarriesTheFoundSession(t *testing.T) {
	h := newHarness(t)
	spy := &ackSpy{}
	h.down()
	h.wrap = spy.wrap
	h.up()
	noCue := maps.Clone(h.env)
	delete(noCue, "CLAUDE_CODE_SESSION_ID")

	if code, out := h.runEnv(noCue, "", "inbox", "ack", "9"); code != 0 {
		t.Fatalf("단서 없음 rc=%d:\n%s", code, out)
	}
	if got := spy.take(); len(got) != 1 || strings.TrimSpace(got[0]) != "{}" {
		t.Fatalf("단서 없음의 본문 %q(want {})", got)
	}
	if code, out := h.runEnv(h.env, "", "inbox", "ack", "9"); code != 0 {
		t.Fatalf("cc 단서 rc=%d:\n%s", code, out)
	}
	got := spy.take()
	var body struct {
		SessionID string `json:"session_id"`
	}
	if len(got) != 1 || json.Unmarshal([]byte(got[0]), &body) != nil || body.SessionID == "" {
		t.Fatalf("cc 단서의 본문 %q(want 그 세션)", got)
	}
	mine := body.SessionID
	byID := maps.Clone(noCue)
	byID["FD_SESSION"] = mine
	if code, out := h.runEnv(byID, "", "inbox", "ack", "9"); code != 0 {
		t.Fatalf("FD_SESSION rc=%d:\n%s", code, out)
	}
	if got := spy.take(); len(got) != 1 || !strings.Contains(got[0], mine) {
		t.Fatalf("FD_SESSION 의 본문 %q(want %s)", got, mine)
	}

	ghost := maps.Clone(noCue)
	ghost["FD_SESSION"] = "s-ghost"
	for name, env := range map[string]map[string]string{"하네스가 부딪힌다": nestedEnv(h, nil), "없는 FD_SESSION": ghost} {
		code, out := h.runEnv(env, "", "inbox", "ack", "9")
		if code != 1 || !strings.Contains(out, "알림을 확인으로 치지 않았다(쓰기 0)") {
			t.Fatalf("%s rc=%d:\n%s", name, code, out)
		}
		if got := spy.take(); len(got) != 0 {
			t.Fatalf("%s: 손 확인이 %d 번 나갔다", name, len(got))
		}
	}
}
