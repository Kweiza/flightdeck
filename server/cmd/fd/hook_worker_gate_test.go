package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/kweiza/flightdeck/internal/judge"
	"github.com/kweiza/flightdeck/internal/service"
	"github.com/kweiza/flightdeck/internal/store"
)

// 작업자 훅이 물은 차례 관문(409 asker_only)을 받는 쪽: 카드 훅은 이번 호출이 단 running 만 되돌리고, 닫기 훅은 처음 거절된 단계(진단)와
// finish 거절의 코드 · 차례를 묶음에 남기며, 다시 태우기는 「아직 준비 안 됨」 거절을 고치지 않아도 다시 보내되 차례 조건(expect_turn)은
// 관문 표지가 있는 서버에만 싣는다. asker_only 는 replaySpy 가 경로마다 지어 낸다 - 실물 관문의 판정은 service 시험이 잰다.

// 카드 훅: 카드 셋 가운데 셋째가 거절되면 작업자를 안 띄우고(deny, 서버 문구를 싣는다), 이번 호출이 실제로 단 running(첫째)만 뗀다 - 이미
// running 이던 둘째(남의 띄우기)는 그대로고, 그 카드의 띄운 대화(dispatched_by · dispatched_cc)도 남의 것 그대로다.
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
	dispatched := func() string {
		var by, cc *string
		if err := h.st.DB().QueryRow(`SELECT dispatched_by, dispatched_cc FROM item WHERE id = 'wg-pre'`).Scan(&by, &cc); err != nil {
			t.Fatal(err)
		}
		if by == nil || cc == nil {
			return ""
		}
		return *by + " · " + *cc
	}
	pre := dispatched()
	if !strings.HasSuffix(pre, " · cc-other-dispatch") {
		t.Fatalf("전제: 띄운 대화 %q", pre)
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
	if got := dispatched(); got != pre {
		t.Fatalf("이미 running 이던 카드의 띄운 대화가 바뀌었다: %q(want %q)", got, pre)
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

// 닫기 훅의 묶음은 처음 확정 거절된 단계를 싣는다: 남이 쥔 카드면 pick(그 뒤 떼기 · finish 도 이어 간다), 규약 거절이면 finish. 코드는
// finish 의 거절이다(남이 쥔 카드의 finish 도 claim_held).
func TestWorkerCloseBundleRecordsTheFirstRefusedStep(t *testing.T) {
	h := newHarness(t)
	repo := fdRepo(t, true)
	h.addItem("wg-cl")
	tu := h.launch(repo, "fd:wg-cl 하라")
	other := maps.Clone(h.env)
	other[claudeSessionEnv] = "cc-other-claim" // 다른 대화의 창이다(--cc-session 은 그 창의 세션 환경과 같아야 한다)
	if code, o := h.runEnv(other, "", "pick", "wg-cl", "--cc-session", "cc-other-claim"); code != 0 {
		t.Fatalf("전제 pick rc=%d:\n%s", code, o)
	}
	_, out := h.run(closePayload(t, repo, "agent-step1234", tu, "FD_FINISH wg-cl\n본문\nFD_END\n"), "hook", "worker-close")
	if sm := systemMessageOf(t, out); !strings.Contains(sm, "finish done 실패") {
		t.Fatalf("전제: %s", sm)
	}
	replay := replayPath(t, h)
	if _, b := readReplay(t, replay); b.Step != workerStepPick || b.Code != "claim_held" || b.Turn != 0 || !b.Definite {
		t.Fatalf("남이 쥔 카드의 묶음 step=%q code=%q turn=%d definite=%v(want pick · claim_held · 0 · 참)", b.Step, b.Code, b.Turn, b.Definite)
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

// 사람 차례 돌림(FD_OWNER) · 막힘(FD_BLOCKED)의 꼬리표 쓰기가 물은 차례 관문에 거절되면(409 asker_only) 원보고와 묶음(step owner ·
// blocked, 그 코드 · 차례)을 남긴다. 다시 태우기는 그 묶음을 자동으로 보내지 않고 인계 글만 낸다. 관문과 무관한 실패(담당자를 못 정하는
// 409 · 없는 카드 404)는 결과 줄만 내고 묶음을 안 남긴다 - 다시 할 일이 없는 복구 파일이 셈만 늘린다.
func TestWorkerCloseOwnerAndBlockedRefusalsLeaveAHandoff(t *testing.T) {
	h := newHarness(t)
	spy := &replaySpy{}
	h.down()
	h.wrap = spy.wrap
	h.up()
	repo := fdRepo(t, true)
	h.addItem("wg-o")
	tu := h.launch(repo, "fd:wg-o 하라") // 계정이 없는 원장이라 사람 차례의 담당자를 못 정한다(409 - 관문과 무관)
	_, out := h.run(closePayload(t, repo, "agent-own12345", tu, "FD_OWNER wg-o\n"), "hook", "worker-close")
	sm := systemMessageOf(t, out)
	mustContain(t, "결과 줄", sm, "wg-o: 사람 차례로 실패")
	h.recordCard("tu-ghost", "wg-ghost")
	_, out = h.run(closePayload(t, repo, "agent-blk12345", "tu-ghost", "FD_BLOCKED wg-ghost 서버가 없다\n"), "hook", "worker-close")
	if sm2 := systemMessageOf(t, out); strings.Contains(sm+sm2, "원보고를 남겼다") {
		t.Fatalf("관문과 무관한 실패에 인계 묶음을 남겼다:\n%s\n%s", sm, sm2)
	}
	if _, names := recoveryFiles(t, h); len(names) != 0 {
		t.Fatalf("관문과 무관한 실패의 복구 파일: %v", names)
	}

	h.addItem("wg-o2")
	tu = h.launch(repo, "fd:wg-o2 하라")
	spy.refuseAt("wg-o2/label", 31)
	_, out = h.run(closePayload(t, repo, "agent-own67890", tu, "FD_OWNER wg-o2\n"), "hook", "worker-close")
	mustContain(t, "결과 줄", systemMessageOf(t, out), "wg-o2: 사람 차례로 실패", "원보고를 남겼다", "자동으로 다시 보내지 않는다", ".report.txt")
	replay := replayPath(t, h)
	w, b := readReplay(t, replay)
	if b.Step != workerStepOwner || b.Code != service.CodeAskerOnly || b.Turn != 31 || !b.Definite || b.Item != "wg-o2" || w.Outcome != "" {
		t.Fatalf("사람 차례 돌림 묶음 %+v · 요청 %+v", b, w)
	}
	spy.take()
	code, o := h.run("", "hook", "worker-replay", replay)
	if code != 1 || !strings.Contains(o, "자동으로 다시 보내지 않는다") || !strings.Contains(o, strings.TrimSuffix(replay, ".replay.json")+".report.txt") ||
		spy.posts() != 0 {
		t.Fatalf("사람 차례 돌림 묶음의 다시 태우기 rc=%d 쓰기 POST %d:\n%s", code, spy.posts(), o)
	}
	for _, f := range []string{replay, strings.TrimSuffix(replay, ".replay.json") + ".bind.json", strings.TrimSuffix(replay, ".replay.json") + ".report.txt"} {
		if err := os.Remove(f); err != nil {
			t.Fatal(err)
		}
	}

	h.addItem("wg-b")
	tu = h.launch(repo, "fd:wg-b 하라")
	spy.refuseAt("wg-b/label", 32)
	_, out = h.run(closePayload(t, repo, "agent-blk67890", tu, "FD_BLOCKED wg-b 물은 세션이 답할 일\n"), "hook", "worker-close")
	mustContain(t, "결과 줄", systemMessageOf(t, out), "원보고를 남겼다")
	if w, b := readReplay(t, replayPath(t, h)); b.Step != workerStepBlocked || b.Code != service.CodeAskerOnly || b.Turn != 32 ||
		w.Body != "물은 세션이 답할 일" {
		t.Fatalf("막힘 묶음 step=%q code=%q turn=%d 본문=%q", b.Step, b.Code, b.Turn, w.Body)
	}
}

// 다시 태우기의 판단 재료(코드 · 차례)는 finish 의 거절이다 - 처음 거절된 단계(진단)가 아니다. 남이 선점을 쥐어 pick 이 claim_held 로 먼저
// 거절돼도 finish 가 asker_only(차례 42)면 묶음은 그 코드 · 차례이고, 다시 태우기는 고치지 않은 요청을 관문 표지가 있는 서버에 expect_turn 42
// 로 보낸다. 거꾸로 pick 이 asker_only 이고 finish 가 규약 거절(400)이면 묶음은 card_convention 이라 고치지 않은 요청을 막는다.
func TestWorkerCloseBundleTakesTheFinishRefusal(t *testing.T) {
	h := newHarness(t)
	spy := &replaySpy{}
	h.down()
	h.wrap = spy.wrap
	h.up()
	repo := fdRepo(t, true)
	h.addItem("wg-i1")
	tu := h.launch(repo, "fd:wg-i1 하라")
	other := maps.Clone(h.env)
	other[claudeSessionEnv] = "cc-other-claim" // 다른 대화의 창이다
	if code, o := h.runEnv(other, "", "pick", "wg-i1", "--cc-session", "cc-other-claim"); code != 0 {
		t.Fatalf("전제 pick rc=%d:\n%s", code, o)
	}
	spy.refuseAt("wg-i1/finish", 42)
	h.run(closePayload(t, repo, "agent-i1i1i1i1", tu, "FD_FINISH wg-i1\n본문\nFD_END\n"), "hook", "worker-close")
	replay := replayPath(t, h)
	if _, b := readReplay(t, replay); b.Step != workerStepPick || b.Code != service.CodeAskerOnly || b.Turn != 42 || !b.Definite {
		t.Fatalf("pick 거절 · finish asker_only 의 묶음 step=%q code=%q turn=%d definite=%v(want pick · asker_only · 42 · 참)", b.Step, b.Code,
			b.Turn, b.Definite)
	}
	spy.take()
	spy.marker.Store(true)
	h.run("", "hook", "worker-replay", replay)
	if got := spy.take(); len(got) != 1 || got[0] != 42 {
		t.Fatalf("finish 의 차례로 다시 보내지 않았다: %v", got)
	}
	for _, f := range []string{replay, strings.TrimSuffix(replay, ".replay.json") + ".bind.json", strings.TrimSuffix(replay, ".replay.json") + ".report.txt"} {
		if err := os.Remove(f); err != nil {
			t.Fatal(err)
		}
	}

	spy.refuseAt("wg-i2/claim", 7)
	rejectOne(t, h, repo, "wg-i2", "agent-i2i2i2i2")
	replay = replayPath(t, h)
	if _, b := readReplay(t, replay); b.Step != workerStepPick || b.Code != "card_convention" || b.Turn != 0 {
		t.Fatalf("pick asker_only · finish 규약 거절의 묶음 step=%q code=%q turn=%d(want pick · card_convention · 0)", b.Step, b.Code, b.Turn)
	}
	spy.take()
	if code, o := h.run("", "hook", "worker-replay", replay); code != 1 || !strings.Contains(o, "고치지 않은 요청") || len(spy.take()) != 0 {
		t.Fatalf("finish 의 확정 거절인데 고치지 않은 요청을 보냈다 rc=%d:\n%s", code, o)
	}
}

// replaySpy 는 다시 태우기가 부르는 서버를 꾸민다: 관문 표지(/healthz 의 asker_gate)를 marker 대로, 넘기기 표지(asker_handoff)를 handoff
// 대로 싣거나 지우고(지우면 표지 없는 옛 판 - 둘 다 거짓이 기본이라 handoff 를 안 켠 시험은 0.103 서버다), finish 요청의 expect_turn ·
// expect_mark 를 받아 두고, 원하면 finish 에 409 turn_changed · receiver_changed 를 내고, 고른 항목 경로(「<항목>/claim · label · finish」)에
// 409 거절(asker_only · handed_off, current.turn · mark)을 낸다.
type replaySpy struct {
	marker, handoff, turnChanged, receiverChanged atomic.Bool
	mu                                            sync.Mutex
	finishes                                      []int64 // finish 요청마다 expect_turn
	marks                                         []int64 // finish 요청마다 expect_mark
	refuse                                        map[string]spyRefusal
	writes                                        int // 항목 경로의 POST 수(take 가 비운다)
}

// spyRefusal 은 꾸민 409 하나다(코드 · current 의 차례 · 세대 - 세대 0 이면 칸을 안 싣는다).
type spyRefusal struct {
	code       string
	turn, mark int64
}

// refuseAt 은 항목 경로 at(「<항목>/<동사>」)에 차례 turn 의 409 asker_only 를 낸다(세대 없음 - 넘기기 앞 서버의 꼴).
func (s *replaySpy) refuseAt(at string, turn int64) { s.refuseWith(at, service.CodeAskerOnly, turn, 0) }

// refuseWith 는 항목 경로 at 에 코드 code · 차례 turn · 세대 mark 의 409 를 낸다.
func (s *replaySpy) refuseWith(at, code string, turn, mark int64) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.refuse == nil {
		s.refuse = map[string]spyRefusal{}
	}
	s.refuse[at] = spyRefusal{code: code, turn: turn, mark: mark}
}

func (s *replaySpy) posts() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.writes
}

func (s *replaySpy) wrap(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodGet && r.URL.Path == healthzPath:
			rec := httptest.NewRecorder()
			next.ServeHTTP(rec, r)
			var body map[string]any
			if json.Unmarshal(rec.Body.Bytes(), &body) != nil {
				http.Error(w, "healthz", http.StatusInternalServerError)
				return
			}
			if s.marker.Load() {
				body["asker_gate"] = true
			} else {
				delete(body, "asker_gate")
			}
			if s.handoff.Load() {
				body["asker_handoff"] = true
			} else {
				delete(body, "asker_handoff")
			}
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(rec.Code)
			_ = json.NewEncoder(w).Encode(body)
			return
		case r.Method == http.MethodPost && strings.HasPrefix(r.URL.Path, "/api/v1/items/"):
			at := strings.TrimPrefix(r.URL.Path, "/api/v1/items/")
			s.mu.Lock()
			s.writes++
			ref, refused := s.refuse[at]
			if strings.HasSuffix(at, "/finish") {
				raw, _ := io.ReadAll(r.Body)
				r.Body = io.NopCloser(bytes.NewReader(raw))
				var req finishReq
				_ = json.Unmarshal(raw, &req)
				s.finishes = append(s.finishes, req.ExpectTurn)
				s.marks = append(s.marks, req.ExpectMark)
			}
			s.mu.Unlock()
			conflict := func(code, msg, current string) {
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusConflict)
				_, _ = fmt.Fprintf(w, `{"error":{"code":%q,"message":%q,"request_id":"r"%s}}`, code, msg, current)
			}
			switch {
			case refused:
				cur := fmt.Sprintf(`,"current":{"turn":%d}`, ref.turn)
				if ref.mark > 0 {
					cur = fmt.Sprintf(`,"current":{"turn":%d,"mark":%d}`, ref.turn, ref.mark)
				}
				conflict(ref.code, "물은 세션의 몫이다", cur)
				return
			case s.turnChanged.Load() && strings.HasSuffix(at, "/finish"):
				conflict(service.CodeTurnChanged, "차례가 바뀌었다", "")
				return
			case s.receiverChanged.Load() && strings.HasSuffix(at, "/finish"):
				conflict(service.CodeReceiverChanged, "받을 대화가 바뀌었다", "")
				return
			}
		}
		next.ServeHTTP(w, r)
	})
}

func (s *replaySpy) take() []int64 {
	turns, _ := s.takeBoth()
	return turns
}

// takeBoth 는 받아 둔 finish 마다의 expect_turn · expect_mark 를 내고 비운다(쓰기 POST 수도).
func (s *replaySpy) takeBoth() (turns, marks []int64) {
	s.mu.Lock()
	defer s.mu.Unlock()
	turns, marks = s.finishes, s.marks
	s.finishes, s.marks, s.writes = nil, nil, 0
	return turns, marks
}

// 다시 태우기: 확정 거절이어도 「아직 준비 안 됨」 코드(api.IsNotReadyCode - asker_only)의 묶음은 고치지 않은 요청을 다시 보낸다(다른 확정
// 거절 · 코드 없는 옛 묶음은 지금처럼 막는다). 단 asker_only 인데 차례가 없는 묶음은 어느 차례의 보고인지 몰라 관문 표지가 있어도 보내지
// 않고 인계로 멈춘다. 차례가 실린 묶음은 관문 표지가 없는 서버면 보내지 않고 인계로 멈추고, 표지가 있으면 expect_turn 을 실어 보낸다.
// 서버가 turn_changed 면 「차례가 바뀌었다」 인계로 멈춘다.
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
	spy.marker.Store(true)
	code, o := h.run("", "hook", "worker-replay", replay)
	if posts := spy.posts(); code != 1 || posts != 0 || len(spy.take()) != 0 ||
		!strings.Contains(o, "어느 차례의 보고인지 모르는 묶음이라 자동으로 다시 보내지 않는다 - 인계: 보고는 "+report) {
		t.Fatalf("asker_only 묶음(차례 없음)을 보냈거나 인계하지 않았다 rc=%d 쓰기 POST %d:\n%s", code, posts, o)
	}
	spy.marker.Store(false)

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

// fd finish --expect-turn 은 그 조건을 아는 서버(관문 표지)에만 보낸다 - 표지가 없으면 옛 서버가 칸을 버리고 조건 없이 닫으므로 보내지 않고
// rc 1(쓰기 0), 음수는 인자 거절 rc 2, 표지가 있으면 실어 보내고 서버가 그 조건으로 판정한다(물은 차례 없는 카드에 차례 5 - turn_changed).
func TestFinishExpectTurnNeedsTheGateMarker(t *testing.T) {
	h := newHarness(t)
	spy := &replaySpy{}
	h.down()
	h.wrap = spy.wrap
	h.up()
	h.addItem("wg-et")
	spy.take()
	if code, o := h.run("", "finish", "wg-et", "--body", "끝", "--expect-turn", "-1"); code != 2 || spy.posts() != 0 {
		t.Fatalf("음수 차례 rc=%d 쓰기 %d:\n%s", code, spy.posts(), o)
	}
	code, o := h.run("", "finish", "wg-et", "--body", "끝", "--expect-turn", "5")
	if code != 1 || !strings.Contains(o, "마무리하지 않았다(쓰기 0)") || !strings.Contains(o, "관문 표지 없음") || spy.posts() != 0 {
		t.Fatalf("관문 표지 없는 서버 rc=%d 쓰기 %d:\n%s", code, spy.posts(), o)
	}
	spy.marker.Store(true)
	if code, o := h.run("", "finish", "wg-et", "--body", "끝", "--expect-turn", "5"); code != 1 || !strings.Contains(o, "물은 차례가 바뀌었다") {
		t.Fatalf("관문 표지 있는 서버 rc=%d:\n%s", code, o)
	}
	if got := spy.take(); len(got) != 1 || got[0] != 5 {
		t.Fatalf("관문 표지 있는 서버의 finish expect_turn %v(want [5])", got)
	}
}

// askedTurn 은 카드의 지금 물은 차례(처음 진입 id - 닫혔으면 0)다(관문 · 흔적과 같은 읽기).
func (h *harness) askedTurn(id string) int64 {
	h.t.Helper()
	var open judge.AskedOpen
	if err := h.st.Tx(context.Background(), func(tx *store.Tx) (err error) { open, err = tx.AskedTurn(h.project, id); return err }); err != nil {
		h.t.Fatal(err)
	}
	return open.Turn
}

// cardTrace 는 카드의 상태 · 꼬리표 · 선점 행 · 알림 몫(계정마다 확인 · 처리)을 한 줄로 낸다 - 쓰기 앞뒤를 견준다.
func (h *harness) cardTrace(id string) string {
	h.t.Helper()
	var out string
	if err := h.st.DB().QueryRow(`SELECT i.state || ' ' || i.labels
		|| ' claim=' || COALESCE((SELECT c.session_id || '/' || COALESCE(c.released_at, '') FROM claim c WHERE c.project = i.project AND c.item_id = i.id), '')
		|| ' targets=' || COALESCE((SELECT string_agg(t.account_id || ':' || COALESCE(t.acked_at, '') || ':' || COALESCE(t.handled_at, ''), ',' ORDER BY t.account_id)
			FROM notification_target t WHERE t.project = i.project AND t.item_id = i.id), '')
		FROM item i WHERE i.project = $1 AND i.id = $2`, h.project, id).Scan(&out); err != nil {
		h.t.Fatal(err)
	}
	return out
}

// 차례 조건을 실은 다시 태우기는 finish 하나만 보낸다: 물은 차례 T 에 막힌 보고 뒤 물은 대화가 running 을 달아 T 를 끝내고 선점을 놓았으면,
// 옛 보고의 다시 태우기는 turn_changed 인계로 멈추고 카드의 상태 · 꼬리표 · 선점 · 알림 몫이 모두 그대로다. pick · running 떼기를 먼저
// 보내면 떼기가 끝난 T 를 (새 진입 기록 없이) 되살리고, 뒤의 finish 가 같은 차례로 지나 카드를 닫는다.
func TestWorkerReplayUnderATurnSendsTheFinishAlone(t *testing.T) {
	h := newHarness(t)
	spy := &replaySpy{}
	h.down()
	h.wrap = spy.wrap
	h.up()
	h.seedOwner()
	repo := fdRepo(t, true)
	h.addItem("wg-t1")
	if code, out := h.run("", "label", "wg-t1", "--add", "status:human"); code != 0 {
		t.Fatalf("전제 사람 차례 rc=%d:\n%s", code, out)
	}
	turn := h.askedTurn("wg-t1")
	if turn <= 0 {
		t.Fatalf("전제: 물은 차례가 안 열렸다(%d)", turn)
	}
	at := time.Now().UTC().Format("2006-01-02T15:04:05.000000Z")
	var nid int64
	if err := h.st.DB().QueryRow(`INSERT INTO notification(project, item_id, kind, rule, ring_by, created_at, turn)
		VALUES ($1, 'wg-t1', 'comment', 'creator', 'outside', $2, $3) RETURNING id`, h.project, at, turn).Scan(&nid); err != nil {
		t.Fatal(err)
	}
	if _, err := h.st.DB().Exec(`INSERT INTO notification_target(notification_id, account_id, project, item_id) VALUES ($1, 'owner', $2, 'wg-t1')`,
		nid, h.project); err != nil {
		t.Fatal(err)
	}
	tu := h.launch(repo, "fd:wg-t1 하라")
	spy.refuseAt("wg-t1/finish", turn)
	h.run(closePayload(t, repo, "agent-t1t1t1t1", tu, "FD_FINISH wg-t1\n옛 보고\nFD_END\n"), "hook", "worker-close")
	replay := replayPath(t, h)
	report := strings.TrimSuffix(replay, ".replay.json") + ".report.txt"
	if _, b := readReplay(t, replay); b.Code != service.CodeAskerOnly || b.Turn != turn {
		t.Fatalf("전제 묶음 code=%q turn=%d(want asker_only · %d)", b.Code, b.Turn, turn)
	}
	// 그 답은 처리됐다: running 이 달린 채(닫기 훅이 되달았다) 선점이 풀린다 - 차례 T 는 끝났다
	if code, out := h.run("", "claim", "release", "--item", "wg-t1", "--reason", "물은 대화가 처리했다"); code != 0 {
		t.Fatalf("전제 선점 풀기 rc=%d:\n%s", code, out)
	}
	if it := h.item("wg-t1"); !hasLabel(it, "status:running") || h.askedTurn("wg-t1") != 0 {
		t.Fatalf("전제: 차례가 안 끝났다 %v", it.Labels)
	}
	before := h.cardTrace("wg-t1")

	spy.mu.Lock()
	spy.refuse = nil
	spy.mu.Unlock()
	spy.take()
	spy.marker.Store(true)
	code, o := h.run("", "hook", "worker-replay", replay)
	posts := spy.posts()
	if got := spy.take(); code != 1 || posts != 1 || len(got) != 1 || got[0] != turn || !strings.Contains(o, "차례가 바뀌었다 - 인계: 보고는 "+report) {
		t.Fatalf("끝난 차례의 다시 태우기 rc=%d 쓰기 POST %d finish %v(want finish 하나 · expect_turn %d):\n%s", code, posts, got, turn, o)
	}
	if after := h.cardTrace("wg-t1"); after != before {
		t.Fatalf("끝난 차례의 다시 태우기가 카드를 바꿨다\n앞 %s\n뒤 %s", before, after)
	}
}

// pick · finish 는 꼬리표 · 손 확인과 같은 세션 단서 대조를 지난다: 같은 기기의 다른 대화(B)가 A 의 FD_SESSION 을 물려받으면 /claim ·
// /finish 를 보내지 않는다(rc 1, 쓰기 0). 단서가 하나도 없으면 세션 없는 pick · finish 는 없다(rc 1, 쓰기 0).
func TestPickFinishRefuseAnInheritedSession(t *testing.T) {
	h := newHarness(t)
	spy := &replaySpy{}
	h.down()
	h.wrap = spy.wrap
	h.up()
	h.addItem("wg-s1")
	if code, out := h.run("", "open"); code != 0 {
		t.Fatalf("A 열기 rc=%d:\n%s", code, out)
	}
	var a string
	if err := h.st.DB().QueryRow(`SELECT id FROM session WHERE cc_session_id = 'cc-session-uuid-1'`).Scan(&a); err != nil {
		t.Fatal(err)
	}
	b := maps.Clone(h.env)
	b["CLAUDE_CODE_SESSION_ID"] = "cc-other-conversation"
	if code, out := h.runEnv(b, "", "open"); code != 0 {
		t.Fatalf("B 열기 rc=%d:\n%s", code, out)
	}
	inherited := maps.Clone(b)
	inherited["FD_SESSION"] = a
	noCue := maps.Clone(h.env)
	delete(noCue, "CLAUDE_CODE_SESSION_ID")
	spy.take()
	for _, c := range []struct {
		name string
		env  map[string]string
		want string
	}{
		{"물려받은 FD_SESSION", inherited, "세션 환경 둘이 다른 세션을 가리킨다"},
		{"단서 없음", noCue, "를 못 읽었다"},
	} {
		for _, args := range [][]string{{"pick", "wg-s1"}, {"finish", "wg-s1", "--body", "끝"}} {
			code, out := h.runEnv(c.env, "", args...)
			if code != 1 || !strings.Contains(out, c.want) || spy.posts() != 0 {
				t.Fatalf("%s fd %s rc=%d 쓰기 POST %d:\n%s", c.name, args[0], code, spy.posts(), out)
			}
		}
	}
	if code, out := h.runEnv(b, "", "pick", "wg-s1"); code != 0 || spy.posts() != 1 {
		t.Fatalf("B 자신의 pick rc=%d 쓰기 POST %d:\n%s", code, spy.posts(), out)
	}
}
