package main

import (
	"bytes"
	"encoding/json"
	"io"
	"maps"
	"net/http"
	"strings"
	"sync"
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
// 둘이 같은 세션이면 그 세션이다. 둘이 다른 세션 · 없는 FD_SESSION · 미도달(캐시뿐)이면 오류이고 꼬리표 쓰기를 **보내지 않는다** - 빈
// 세션으로 보내면 서버는 사람의 쓰기로 보고 물은 차례 관문을 연다.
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
