package main

import (
	"bytes"
	"encoding/json"
	"io"
	"maps"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/kweiza/flightdeck/internal/service"
)

// 작업자 훅이 물은 차례 관문(409 asker_only)을 받는 쪽: 카드 훅은 이번 호출이 단 running 만 되돌리고, 닫기 훅은 처음 거절된 단계 · 코드 ·
// 차례를 묶음에 남기며, 다시 태우기는 「아직 준비 안 됨」 거절을 고치지 않아도 다시 보내되 차례 조건(expect_turn)은 관문 표지가 있는
// 서버에만 싣는다. 이 판의 서버는 관문을 그림자로만 돌리므로(409 를 안 낸다) 거절은 다른 확정 거절로 만들고 묶음의 코드를 바꿔 잰다.

// 카드 훅: 카드 셋 가운데 셋째가 거절되면 작업자를 안 띄우고(deny, 서버 문구를 싣는다), 이번 호출이 실제로 단 running(첫째)만 뗀다 - 이미
// running 이던 둘째(남의 띄우기)는 그대로다.
func TestWorkerCardUndoesOnlyTheRunningItAdded(t *testing.T) {
	h := newHarness(t)
	repo := fdRepo(t, true)
	h.addItem("wg-a")
	h.addItem("wg-pre")
	other := maps.Clone(h.env)
	other["CLAUDE_CODE_SESSION_ID"] = "cc-other-dispatch"
	if code, out := h.runEnv(other, "", "label", "wg-pre", "--add", "status:running"); code != 0 {
		t.Fatalf("전제 rc=%d:\n%s", code, out)
	}
	_, out := h.run(cardPayload(t, repo, "tu-undo", map[string]any{"prompt": "fd:wg-a fd:wg-pre fd:wg-missing 하라"}), "hook", "worker-card")
	o := parsePreTool(t, out)
	why := o.HookSpecificOutput.PermissionDecisionReason
	if o.HookSpecificOutput.PermissionDecision != "deny" {
		t.Fatalf("셋째가 거절됐는데 띄웠다: %+v", o.HookSpecificOutput)
	}
	mustContain(t, "거절 사유", why, "fd label wg-missing 실패:", "404", "먼저 단 status:running 을 뗐다: wg-a")
	if strings.Contains(why, "wg-pre") {
		t.Fatalf("이미 running 이던 카드를 되돌렸다고 한다: %s", why)
	}
	if hasLabel(h.item("wg-a"), "status:running") {
		t.Fatalf("이번 호출이 단 running 이 남았다: %v", h.item("wg-a").Labels)
	}
	if !hasLabel(h.item("wg-pre"), "status:running") {
		t.Fatalf("남이 단 running 을 뗐다: %v", h.item("wg-pre").Labels)
	}
}

// rewriteBind 는 복구 묶음(.bind.json)을 고쳐 쓴다(0600 그대로).
func rewriteBind(t *testing.T, replay string, edit func(*workerBind)) {
	t.Helper()
	_, b := readReplay(t, replay)
	edit(&b)
	raw, err := json.MarshalIndent(b, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(strings.TrimSuffix(replay, ".replay.json")+".bind.json", append(raw, '\n'), 0o600); err != nil {
		t.Fatal(err)
	}
}

// 닫기 훅의 묶음은 처음 확정 거절된 단계를 싣는다: 남이 쥔 카드면 pick(그 뒤 떼기 · finish 도 이어 간다), 규약 거절이면 finish.
func TestWorkerCloseBundleRecordsTheFirstRefusedStep(t *testing.T) {
	h := newHarness(t)
	repo := fdRepo(t, true)
	h.addItem("wg-cl")
	tu := h.launch(repo, "fd:wg-cl 하라")
	other := maps.Clone(h.env)
	if code, o := h.runEnv(other, "", "pick", "wg-cl", "--cc-session", "cc-other-claim"); code != 0 {
		t.Fatalf("전제 pick rc=%d:\n%s", code, o)
	}
	_, out := h.run(closePayload(t, repo, "agent-step1234", tu, "FD_FINISH wg-cl\n본문\nFD_END\n"), "hook", "worker-close")
	if sm := systemMessageOf(t, out); !strings.Contains(sm, "finish done 실패") {
		t.Fatalf("전제: %s", sm)
	}
	replay := replayPath(t, h)
	if _, b := readReplay(t, replay); b.Step != workerStepPick || b.Code == "" || b.Turn != 0 || !b.Definite {
		t.Fatalf("남이 쥔 카드의 묶음 step=%q code=%q turn=%d definite=%v(want pick · 코드 · 0 · 참)", b.Step, b.Code, b.Turn, b.Definite)
	}
	if err := os.RemoveAll(strings.TrimSuffix(replay, ".replay.json") + ".bind.json"); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(replay); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(strings.TrimSuffix(replay, ".replay.json") + ".report.txt"); err != nil {
		t.Fatal(err)
	}

	rejectOne(t, h, repo, "wg-conv", "agent-step5678")
	if _, b := readReplay(t, replayPath(t, h)); b.Step != workerStepFinish || b.Code != "card_convention" {
		t.Fatalf("규약 거절의 묶음 step=%q code=%q(want finish · card_convention)", b.Step, b.Code)
	}
}

// 사람 차례 돌림(FD_OWNER) · 막힘(FD_BLOCKED)의 꼬리표 쓰기가 거절되면 원보고와 묶음(step owner · blocked)을 남긴다. 다시 태우기는 그 묶음을
// 자동으로 보내지 않고 인계 글만 낸다.
func TestWorkerCloseOwnerAndBlockedRefusalsLeaveAHandoff(t *testing.T) {
	h, cnt := countingHarness(t)
	repo := fdRepo(t, true)
	h.addItem("wg-o")
	tu := h.launch(repo, "fd:wg-o 하라") // 계정이 없는 원장이라 사람 차례의 담당자를 못 정한다(409)
	_, out := h.run(closePayload(t, repo, "agent-own12345", tu, "FD_OWNER wg-o\n"), "hook", "worker-close")
	sm := systemMessageOf(t, out)
	mustContain(t, "결과 줄", sm, "wg-o: 사람 차례로 실패", "원보고를 남겼다", "자동으로 다시 보내지 않는다", ".report.txt")
	replay := replayPath(t, h)
	w, b := readReplay(t, replay)
	if b.Step != workerStepOwner || b.Code == "" || !b.Definite || b.Item != "wg-o" || w.Outcome != "" {
		t.Fatalf("사람 차례 돌림 묶음 %+v · 요청 %+v", b, w)
	}
	cnt.reset()
	code, o := h.run("", "hook", "worker-replay", replay)
	if code != 1 || !strings.Contains(o, "자동으로 다시 보내지 않는다") || !strings.Contains(o, strings.TrimSuffix(replay, ".replay.json")+".report.txt") ||
		cnt.total() != 0 {
		t.Fatalf("사람 차례 돌림 묶음의 다시 태우기 rc=%d 쓰기 POST %d:\n%s", code, cnt.total(), o)
	}

	for _, f := range []string{replay, strings.TrimSuffix(replay, ".replay.json") + ".bind.json", strings.TrimSuffix(replay, ".replay.json") + ".report.txt"} {
		if err := os.Remove(f); err != nil {
			t.Fatal(err)
		}
	}
	h.recordCard("tu-ghost", "wg-ghost")
	_, out = h.run(closePayload(t, repo, "agent-blk12345", "tu-ghost", "FD_BLOCKED wg-ghost 서버가 없다\n"), "hook", "worker-close")
	mustContain(t, "결과 줄", systemMessageOf(t, out), "원보고를 남겼다")
	if w, b := readReplay(t, replayPath(t, h)); b.Step != workerStepBlocked || w.Body != "서버가 없다" {
		t.Fatalf("막힘 묶음 step=%q 본문=%q", b.Step, w.Body)
	}
}

// replaySpy 는 다시 태우기가 부르는 서버를 꾸민다: 관문 표지(/healthz 의 asker_gate)를 붙이고, finish 요청의 expect_turn 을 받아 두고,
// 원하면 finish 에 409 turn_changed 를 낸다.
type replaySpy struct {
	marker, turnChanged atomic.Bool
	mu                  sync.Mutex
	finishes            []int64 // finish 요청마다 expect_turn
}

func (s *replaySpy) wrap(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodGet && r.URL.Path == healthzPath && s.marker.Load():
			rec := httptest.NewRecorder()
			next.ServeHTTP(rec, r)
			var body map[string]any
			if json.Unmarshal(rec.Body.Bytes(), &body) != nil {
				http.Error(w, "healthz", http.StatusInternalServerError)
				return
			}
			body["asker_gate"] = true
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(rec.Code)
			_ = json.NewEncoder(w).Encode(body)
			return
		case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/finish"):
			raw, _ := io.ReadAll(r.Body)
			r.Body = io.NopCloser(bytes.NewReader(raw))
			var req finishReq
			_ = json.Unmarshal(raw, &req)
			s.mu.Lock()
			s.finishes = append(s.finishes, req.ExpectTurn)
			s.mu.Unlock()
			if s.turnChanged.Load() {
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusConflict)
				_, _ = w.Write([]byte(`{"error":{"code":"` + service.CodeTurnChanged + `","message":"차례가 바뀌었다","request_id":"r"}}`))
				return
			}
		}
		next.ServeHTTP(w, r)
	})
}

func (s *replaySpy) take() []int64 {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := s.finishes
	s.finishes = nil
	return out
}

// 다시 태우기: 확정 거절이어도 「아직 준비 안 됨」 코드(api.IsNotReadyCode - asker_only)의 묶음은 고치지 않은 요청을 다시 보낸다(다른 확정
// 거절 · 코드 없는 옛 묶음은 지금처럼 막는다). 차례가 실린 묶음은 관문 표지가 없는 서버면 보내지 않고 인계로 멈추고, 표지가 있으면
// expect_turn 을 실어 보낸다. 서버가 turn_changed 면 「차례가 바뀌었다」 인계로 멈춘다.
func TestWorkerReplayResendsANotReadyRefusalUnderTheTurn(t *testing.T) {
	h := newHarness(t)
	spy := &replaySpy{}
	h.down()
	h.wrap = spy.wrap
	h.up()
	repo := fdRepo(t, true)
	rejectOne(t, h, repo, "wg-rp", "agent-rp123456")
	replay := replayPath(t, h)
	report := strings.TrimSuffix(replay, ".replay.json") + ".report.txt"
	spy.take()

	rewriteBind(t, replay, func(b *workerBind) { b.Code = "claim_conflict" })
	if code, o := h.run("", "hook", "worker-replay", replay); code != 1 || !strings.Contains(o, "고치지 않은 요청") || len(spy.take()) != 0 {
		t.Fatalf("다른 확정 거절의 고치지 않은 요청을 보냈다 rc=%d:\n%s", code, o)
	}

	rewriteBind(t, replay, func(b *workerBind) { b.Code = service.CodeAskerOnly })
	code, o := h.run("", "hook", "worker-replay", replay)
	if got := spy.take(); code != 1 || len(got) != 1 || got[0] != 0 || !strings.Contains(o, "다시 보냈으나 닫지 못했다") {
		t.Fatalf("asker_only 묶음(차례 없음)을 안 보냈다 rc=%d finish %v:\n%s", code, got, o)
	}

	rewriteBind(t, replay, func(b *workerBind) { b.Turn = 42 })
	code, o = h.run("", "hook", "worker-replay", replay)
	if got := spy.take(); code != 2 || len(got) != 0 || !strings.Contains(o, "관문 표지 없음") || !strings.Contains(o, report) {
		t.Fatalf("관문 표지 없는 서버에 차례 조건을 보냈다 rc=%d finish %v:\n%s", code, got, o)
	}

	spy.marker.Store(true)
	h.run("", "hook", "worker-replay", replay)
	if got := spy.take(); len(got) != 1 || got[0] != 42 {
		t.Fatalf("관문 표지 있는 서버에 expect_turn 을 안 실었다: %v", got)
	}

	spy.turnChanged.Store(true)
	code, o = h.run("", "hook", "worker-replay", replay)
	if got := spy.take(); code != 1 || len(got) != 1 || !strings.Contains(o, "차례가 바뀌었다 - 인계: 보고는 "+report) {
		t.Fatalf("turn_changed rc=%d finish %v:\n%s", code, got, o)
	}
}
