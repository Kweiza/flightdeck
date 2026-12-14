package main

import (
	"bytes"
	"context"
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/kweiza/flightdeck/internal/judge"
)

// 대화의 끝 보고 클라이언트 몫: SessionEnd 훅이 이 창의 증표 · 그 대화의 방문을 실어 끝을 알린다(사유 무관). 아웃박스에 안 넣는다. 옛 서버의
// 평문 404 와 서버의 conversation_unknown 을 로그에서 가른다.

// sessionEnd 는 이 창의 SessionEnd 훅 한 번이다.
func sessionEnd(t *testing.T, h *harness, env map[string]string, cc, reason string) {
	t.Helper()
	cwd, _ := os.Getwd()
	payload, _ := json.Marshal(map[string]string{"session_id": cc, "cwd": cwd, "hook_event_name": "SessionEnd", "reason": reason})
	if code, out := h.runEnv(env, string(payload), "hook", "session-end", "--harness", "claude"); code != 0 {
		t.Fatalf("session-end(%s): %d %s", cc, code, out)
	}
}

// 실제 훅 → 시험 PG 서버: 종료 훅이 그 대화의 방문에 끝 표지 하나를 적는다(사유 그대로). 같은 끝을 다시 알려도 한 행이고, /clear 뒤 앞 대화의
// 끝(clear)도 그 방문의 같은 표지다. 끝은 방문을 닫지 않고 선점을 풀지 않는다.
func TestSessionEndReportsTheVisitEnd(t *testing.T) {
	h, env, _ := newTakeRig(t)
	launch(t, h, env, "cc-first", "startup")
	if code, out := h.runEnv(as(env, "cc-first", ""), "", "add", "--id", "end-1", "--title", "t", "--body", "b"); code != 0 {
		t.Fatalf("add: %s", out)
	}
	if code, out := h.runEnv(as(env, "cc-first", ""), "", "pick", "end-1"); code != 0 {
		t.Fatalf("pick: %s", out)
	}
	db := h.st.DB()
	count := func(q string) int {
		t.Helper()
		var n int
		if err := db.QueryRow(q).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	sessionEnd(t, h, env, "cc-first", "prompt_input_exit")
	if n := count(`SELECT count(*) FROM conversation_end e JOIN conversation_visit v USING (machine_id, entered_seq)
		WHERE v.cc_session_id = 'cc-first' AND e.how = 'session_end' AND e.reason = 'prompt_input_exit'`); n != 1 {
		t.Fatalf("끝 표지 %d 행", n)
	}
	sessionEnd(t, h, env, "cc-first", "prompt_input_exit")
	launch(t, h, env, "cc-after-clear", "clear")
	sessionEnd(t, h, env, "cc-first", "clear")
	if n := count(`SELECT count(*) FROM conversation_end`); n != 1 {
		t.Fatalf("되풀이 뒤 표지 %d 행", n)
	}
	if n := count(`SELECT count(*) FROM event WHERE kind = 'conversation.ended'`); n != 1 {
		t.Fatalf("끝 사건 %d", n)
	}
	if n := count(`SELECT count(*) FROM claim c JOIN session s ON s.id = c.session_id WHERE c.item_id = 'end-1' AND c.released_at IS NULL
		AND s.cc_session_id = 'cc-first'`); n != 1 {
		t.Fatal("끝 보고가 선점을 풀었다")
	}
}

// 옛 서버(끝 보고 경로가 평문 404)면 조용히 끝이다(훅 0 · 원장 변화 0 · 아웃박스 0 · 로그는 「경로 없음」). 서버가 그 창을 증명 못 하면
// (conversation_unknown) 다른 로그다. 서버에 안 닿아도 아웃박스에 안 쌓는다.
func TestSessionEndOnAnOldServerIsQuietAndNeverQueued(t *testing.T) {
	h, env, k := newTakeRig(t)
	launch(t, h, env, "cc-first", "startup")
	target, _ := url.Parse(h.srv.URL)
	proxy := httputil.NewSingleHostReverseProxy(target)
	var hits atomic.Int64
	old := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == conversationEndedPath {
			hits.Add(1)
			http.NotFound(w, r)
			return
		}
		proxy.ServeHTTP(w, r)
	}))
	t.Cleanup(old.Close)
	// 증표 범위는 서버 주소에 묶인다 - 같은 증표를 옛 서버 주소의 범위로 옮겨 적는다(증명이 서는 보고가 옛 서버에 닿게).
	path := filepath.Join(h.state, wcredDirName, k.FileName())
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var f wcredFile
	if err := json.Unmarshal(raw, &f); err != nil {
		t.Fatal(err)
	}
	rescope := func(u string) {
		t.Helper()
		f.Scope = credScope(u)
		raw, _ := json.Marshal(f)
		if err := os.WriteFile(path, raw, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	rescope(old.URL)
	oldEnv := as(env, "cc-first", "")
	oldEnv["FD_URL"] = old.URL

	report := func(e map[string]string) (string, bool) {
		t.Helper()
		var buf bytes.Buffer
		cwd, _ := os.Getwd()
		a := newApp(envOf(e), slog.New(slog.NewTextHandler(&buf, &slog.HandlerOptions{Level: slog.LevelDebug})), cwd, nil)
		sent := a.reportConversationEnd(context.Background(), k, "cc-first", judge.EndSessionEnd, "exit", convEndBudget)
		if n, err := a.cli.Outbox.List(); err != nil || len(n) != 0 {
			t.Fatalf("아웃박스 %d 줄(%v)", len(n), err)
		}
		return buf.String(), sent
	}
	logged, sent := report(oldEnv)
	if !sent || hits.Load() != 1 || !strings.Contains(logged, "no_route") || strings.Contains(logged, "conversation_unknown") {
		t.Fatalf("옛 서버: 보냄 %v · 경로 %d · 로그:\n%s", sent, hits.Load(), logged)
	}
	sessionEnd(t, h, oldEnv, "cc-first", "exit")
	if hits.Load() != 2 {
		t.Fatalf("훅이 옛 서버에 보낸 수 %d", hits.Load())
	}
	var n int
	if err := h.st.DB().QueryRow(`SELECT (SELECT count(*) FROM conversation_end) + (SELECT count(*) FROM event WHERE kind = 'conversation.ended')`).
		Scan(&n); err != nil || n != 0 {
		t.Fatalf("옛 서버의 끝 보고가 원장에 %d 행(%v)", n, err)
	}

	// 새 서버가 그 창을 증명 못 함(증표를 다른 창 것으로 바꿈) - conversation_unknown 로그.
	rescope(h.srv.URL)
	f.Cred = "fdw_" + strings.Repeat("A", 43)
	rescope(h.srv.URL)
	if logged, sent := report(as(env, "cc-first", "")); !sent || !strings.Contains(logged, "conversation_unknown") || strings.Contains(logged, "no_route") {
		t.Fatalf("증명 못 한 창: 보냄 %v · 로그:\n%s", sent, logged)
	}

	// 서버에 안 닿음 - 아웃박스에 안 쌓는다(report 가 잰다).
	old.Close()
	rescope(old.URL)
	if _, sent := report(oldEnv); !sent {
		t.Fatal("닿지 않는 서버에도 한 번 보내 봐야 한다")
	}
}

// 기기 토큰이 아닌 주체 · 증표가 없는 창(파일 없음)은 보내지 않는다. 같은 창 · 같은 증표의 기기 토큰은 보낸다(위 둘이 다른 까닭으로 막힌 게
// 아니다).
func TestSessionEndWithoutProofSendsNothing(t *testing.T) {
	var hits atomic.Int64
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		http.NotFound(w, r)
	}))
	t.Cleanup(srv.Close)
	h, env, k := newTakeRig(t)
	launch(t, h, env, "cc-first", "startup")
	path := filepath.Join(h.state, wcredDirName, k.FileName())
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var f wcredFile
	if err := json.Unmarshal(raw, &f); err != nil {
		t.Fatal(err)
	}
	f.Scope = credScope(srv.URL)
	raw, _ = json.Marshal(f)
	if err := os.WriteFile(path, raw, 0o600); err != nil {
		t.Fatal(err)
	}
	e := as(env, "cc-first", "")
	e["FD_URL"] = srv.URL
	cwd, _ := os.Getwd()
	send := func(e map[string]string) bool {
		return newApp(envOf(e), quietLogger(), cwd, nil).reportConversationEnd(context.Background(), k, "cc-first", judge.EndSessionEnd, "", convEndBudget)
	}
	shared := as(e, "cc-first", "")
	shared["FD_TOKEN"] = "shared-token-not-a-device-token"
	if send(shared) || hits.Load() != 0 {
		t.Fatalf("기기 토큰이 아닌 주체가 보냈다(%d)", hits.Load())
	}
	if !send(e) || hits.Load() != 1 {
		t.Fatalf("기기 토큰 · 증표가 있는 창이 안 보냈다(%d)", hits.Load())
	}
	// 훅의 남은 기한이 없으면 보내지 않는다(훅 기한을 넘겨 잘리는 대신).
	if newApp(envOf(e), quietLogger(), cwd, nil).reportConversationEnd(context.Background(), k, "cc-first", judge.EndSessionEnd, "", 0) || hits.Load() != 1 {
		t.Fatalf("남은 기한 0 에 보냈다(%d)", hits.Load())
	}
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	if send(e) || hits.Load() != 1 {
		t.Fatalf("증표 없는 창이 보냈다(%d)", hits.Load())
	}
}

// 종료 사유는 원장의 칸에 맞을 때만 싣는다.
func TestEndReasonFitsTheLedger(t *testing.T) {
	for raw, want := range map[string]string{
		" clear ":                 "clear",
		"":                        "",
		"a\nb":                    "",
		strings.Repeat("x", 64):   strings.Repeat("x", 64),
		strings.Repeat("x", 65):   "",
		string([]byte{0xff, 'a'}): "",
	} {
		if got := endReason(raw); got != want {
			t.Fatalf("endReason(%q) = %q, want %q", raw, got, want)
		}
	}
}

// /clear 의 종료 훅은 떠난 빈 카드를 닫은 **뒤에** 끝 보고를 보내고, 끝 보고는 짧은 하위 기한(convEndBudget)을 갖는다 - 서버가 끝 보고에서
// 멈춰도 카드 닫기는 이미 나갔고 훅은 기한 안에 끝난다(표시 · 계측 전용 호출이 기존 업무의 훅 기한을 먹지 않는다).
func TestSessionEndClosesTheCardBeforeAStuckEndReport(t *testing.T) {
	h, env, k := newTakeRig(t)
	launch(t, h, env, "cc-first", "startup")
	target, _ := url.Parse(h.srv.URL)
	proxy := httputil.NewSingleHostReverseProxy(target)
	var closed, endHits, endAfterClose atomic.Int64
	stuck := make(chan struct{})
	front := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == conversationEndedPath:
			endHits.Add(1)
			if closed.Load() > 0 {
				endAfterClose.Add(1)
			}
			select { // 서버가 끝 보고에서 멈춘다(클라이언트가 끊거나 시험이 끝날 때까지)
			case <-r.Context().Done():
			case <-stuck:
			}
			return
		case strings.HasSuffix(r.URL.Path, "/close-idle"):
			proxy.ServeHTTP(w, r)
			closed.Add(1)
			return
		}
		proxy.ServeHTTP(w, r)
	}))
	t.Cleanup(front.Close)
	t.Cleanup(func() { close(stuck) }) // 앞 줄보다 먼저 돈다(뒤에 단 정리가 먼저) - 멈춘 처리기를 풀어야 서버가 닫힌다
	path := filepath.Join(h.state, wcredDirName, k.FileName())
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var f wcredFile
	if err := json.Unmarshal(raw, &f); err != nil {
		t.Fatal(err)
	}
	f.Scope = credScope(front.URL)
	raw, _ = json.Marshal(f)
	if err := os.WriteFile(path, raw, 0o600); err != nil {
		t.Fatal(err)
	}
	e := as(env, "cc-first", "")
	e["FD_URL"] = front.URL

	start := time.Now()
	sessionEnd(t, h, e, "cc-first", "clear")
	took := time.Since(start)
	if closed.Load() != 1 || endHits.Load() != 1 || endAfterClose.Load() != 1 {
		t.Fatalf("닫기 %d · 끝 보고 %d · 닫은 뒤 끝 보고 %d", closed.Load(), endHits.Load(), endAfterClose.Load())
	}
	if took > convEndBudget+2*time.Second {
		t.Fatalf("멈춘 끝 보고가 훅을 %s 붙들었다(하위 기한 %s)", took, convEndBudget)
	}
	var state string
	if err := h.st.DB().QueryRow(`SELECT state FROM session WHERE cc_session_id = 'cc-first'`).Scan(&state); err != nil || state != "done" {
		t.Fatalf("떠난 빈 카드 = %q %v", state, err)
	}
}

// 끝 보고의 기한은 1.5초와 SessionEnd 훅의 남은 몫(기한 - 끝 몫 - 지난 시간) 가운데 짧은 것이다. 남은 몫이 없으면 0(보내지 않는다).
func TestConvEndBudgetFollowsTheHookDeadline(t *testing.T) {
	room := sessionEndHookTimeout - sessionEndTail
	for _, tc := range []struct {
		elapsed, want time.Duration
	}{
		{0, convEndBudget},
		{room - convEndBudget, convEndBudget},
		{room - 300*time.Millisecond, 300 * time.Millisecond},
		{room, 0},
		{sessionEndHookTimeout, 0},
	} {
		if got := convEndBudgetAt(tc.elapsed); got != tc.want {
			t.Errorf("convEndBudgetAt(%v) = %v, want %v", tc.elapsed, got, tc.want)
		}
	}
}

// 기한 상수는 hooks.json 의 SessionEnd 훅 기한과 같다.
func TestSessionEndHookTimeoutMatchesHooksJSON(t *testing.T) {
	raw, err := os.ReadFile(filepath.Join(pluginRoot(t), "hooks", "hooks.json"))
	if err != nil {
		t.Fatal(err)
	}
	var hf hooksFile
	if err := json.Unmarshal(raw, &hf); err != nil {
		t.Fatal(err)
	}
	groups := hf.Hooks["SessionEnd"]
	if len(groups) != 1 || len(groups[0].Hooks) != 1 || time.Duration(groups[0].Hooks[0].Timeout)*time.Second != sessionEndHookTimeout {
		t.Fatalf("SessionEnd 훅 기한이 %v 와 다르다: %+v", sessionEndHookTimeout, groups)
	}
}

// 종료 훅의 배선: 끝 보고의 기한은 훅이 시작한 때(began)부터 보낼 때까지 지난 몫으로 잰 convEndBudgetAt 이다. 훅 안에서 시계가 훅 기한만큼
// 흘렀으면(앞 업무가 기한을 다 먹었다) 보내지 않고, 흐르지 않았으면 보낸다 - 같은 훅 · 같은 창 · 같은 대화에서 시계만 다르다.
func TestSessionEndSkipsTheReportWhenTheHookBudgetIsSpent(t *testing.T) {
	h, env, _ := newTakeRig(t)
	launch(t, h, env, "cc-first", "startup")
	cwd, _ := os.Getwd()
	marks := func() int {
		t.Helper()
		var n int
		if err := h.st.DB().QueryRow(`SELECT count(*) FROM conversation_end`).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	hook := func(spent time.Duration) {
		t.Helper()
		a := newApp(envOf(as(env, "cc-first", "")), quietLogger(), cwd, nil)
		t0 := time.Now()
		var calls atomic.Int64
		a.now = func() time.Time { // 첫 부름(훅 시작)만 t0, 그 뒤는 spent 가 흐른 시각
			if calls.Add(1) == 1 {
				return t0
			}
			return t0.Add(spent)
		}
		a.hookSessionEnd(t.Context(), HookPayload{SessionID: "cc-first", CWD: cwd, HookEventName: "SessionEnd", Reason: "prompt_input_exit"})
	}
	hook(sessionEndHookTimeout)
	if n := marks(); n != 0 {
		t.Fatalf("훅 기한을 다 쓴 뒤에 끝 보고를 보냈다(표지 %d 행)", n)
	}
	hook(0)
	if n := marks(); n != 1 {
		t.Fatalf("기한이 남았는데 끝 보고가 안 갔다(표지 %d 행)", n)
	}
}
