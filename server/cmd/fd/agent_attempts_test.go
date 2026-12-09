//go:build unix

package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/kweiza/flightdeck/internal/model"
)

// fd agent 의 차지 · 두 조회 · 시도 처리(논리 키 · 임대 · 기록 뒤 보고) · 보고 응답 · 연결 세대 취소.

// seedState 는 이 서버의 상태 파일을 미리 쓴다(실제 출처 · 계정 · 기기에 묶인다).
func (r *agentRig) seedState(gen int64, rang ...rangRecord) {
	r.t.Helper()
	origin, _ := OriginOf(r.f.srv.URL)
	if rang == nil {
		rang = []rangRecord{}
	}
	st := agentState{V: agentStateVersion, Origin: origin, Account: agentTestAccount, Machine: agentTestMachine, Gen: gen, Rang: rang}
	if err := saveAgentState(r.stateH(), agentTestServer, st); err != nil {
		r.t.Fatal(err)
	}
}

// recordOf 는 시도 a 를 outcome 으로 울렸다는 기록이다.
func recordOf(a model.DeviceAttempt, outcome, why, reported string) rangRecord {
	return rangRecord{Attempt: a.ID, CreatedAt: a.CreatedAt, Notification: a.Notification, Round: a.Round, Session: a.Session,
		Gen: a.Gen, Lease: a.Lease, Outcome: outcome, Why: why, RangAt: "2026-12-01T00:00:00.000000Z", Reported: reported}
}

func putJSON(p model.DeviceSessionsPut) string {
	b, _ := json.Marshal(p)
	return string(b)
}

// 차지(gen 0, prev_gen = 상태 파일 gen)는 실행의 첫 PUT 과 409 agent_superseded 뒤에만이다. 응답 없는 차지는 같은 요청 그대로 다시
// 보내고, 다시 붙기는 지금 gen 의 seq + 1 이며, agent_conflict 는 retry_after_s 뒤 같은 prev_gen 으로 다시 한다.
func TestAgentChargeOnlyStartAndSuperseded(t *testing.T) {
	r := newAgentRig(t)
	r.k.APITimeout = 300 * time.Millisecond
	var supersedeNext, conflictNext atomic.Bool
	r.f.set(func() {
		r.f.putFn = func(n int, p model.DeviceSessionsPut) *fakeReply {
			switch {
			case n == 1: // 응답이 기한 뒤에 온다 - agent 는 결과를 모른다
				rep := jsonReply(http.StatusOK, model.DeviceSessionsResult{Gen: 99})
				rep.delay = 600 * time.Millisecond
				return rep
			case p.Gen != 0 && supersedeNext.CompareAndSwap(true, false):
				return fdErrReply(http.StatusConflict, model.CodeAgentSuperseded, nil)
			case p.Gen == 0 && conflictNext.CompareAndSwap(true, false):
				return fdErrReply(http.StatusConflict, model.CodeAgentConflict, model.AgentConflictDetail{RetryAfterS: 1})
			}
			return nil
		}
	})
	r.start()
	c1 := r.f.nextConn(t)
	waitFor(t, "응답 없는 차지의 재전송", func() bool { return len(r.f.putsCopy()) >= 2 })
	puts := r.f.putsCopy()
	if puts[0].Gen != 0 || puts[0].PrevGen == nil || *puts[0].PrevGen != 0 {
		t.Fatalf("첫 PUT = %s, 차지(gen 0 · prev_gen 0)여야 한다", putJSON(puts[0]))
	}
	if putJSON(puts[0]) != putJSON(puts[1]) {
		t.Fatalf("응답 없는 차지를 다른 본문으로 보냈다:\n%s\n%s", putJSON(puts[0]), putJSON(puts[1]))
	}
	if keys := r.f.keysCopy("PUT /api/v1/devices/self/sessions"); len(keys) < 2 || keys[0] == "" || keys[0] != keys[1] {
		t.Fatalf("응답 없는 차지의 재전송 멱등 키 %q - 같은 요청은 같은 키여야 서버가 같은 세대로 재생한다", keys)
	}
	waitFor(t, "차지 세대 저장", func() bool { return r.state().Gen == 1 })
	supersedeNext.Store(true)
	mark := len(r.f.putsCopy())
	c1.close()
	waitFor(t, "밀려난 뒤 다시 차지한 세대 저장", func() bool { return r.state().Gen == 2 })
	puts = r.f.putsCopy()
	if len(puts) < mark+2 {
		t.Fatalf("다시 붙은 뒤 PUT 이 %d 개뿐이다", len(puts)-mark)
	}
	if p, prev := puts[mark], puts[mark-1]; p.Gen != 1 || p.PrevGen != nil || p.Seq != prev.Seq+1 {
		t.Fatalf("다시 붙은 뒤 PUT = %s, gen 1 · seq + 1 이어야 한다(차지가 아니다)", putJSON(p))
	}
	if keys := r.f.keysCopy("PUT /api/v1/devices/self/sessions"); keys[mark] == keys[mark-1] {
		t.Fatalf("다음 번호의 PUT 이 앞 PUT 의 멱등 키 %q 를 다시 썼다 - 서버가 앞 응답을 재생한다", keys[mark])
	}
	if p := puts[mark+1]; p.Gen != 0 || p.PrevGen == nil || *p.PrevGen != 1 || p.Run != puts[0].Run {
		t.Fatalf("agent_superseded 뒤 PUT = %s, 차지(gen 0 · prev_gen 1 · 같은 run)여야 한다", putJSON(p))
	}
	run1 := puts[0].Run
	r.stop()
	charges := 0
	for i, p := range r.f.putsCopy() {
		if p.Gen == 0 && i != 0 && i != 1 && i != mark+1 {
			t.Fatalf("PUT %d 이 차지다(%s) - 첫 PUT · 재전송 · 밀려난 뒤에만이어야 한다", i, putJSON(p))
		}
		if p.Gen == 0 {
			charges++
		}
	}
	if charges != 3 {
		t.Fatalf("첫 실행의 차지 %d 번, 셋이어야 한다", charges)
	}

	conflictNext.Store(true)
	r.start()
	var run2 []model.DeviceSessionsPut
	runOf := func() []model.DeviceSessionsPut {
		var out []model.DeviceSessionsPut
		for _, p := range r.f.putsCopy() {
			if p.Run != run1 {
				out = append(out, p)
			}
		}
		return out
	}
	waitFor(t, "다음 실행의 첫 차지", func() bool { return len(runOf()) >= 1 })
	t0 := time.Now()
	waitFor(t, "agent_conflict 뒤 다시 차지", func() bool { return len(runOf()) >= 2 })
	if d := time.Since(t0); d < 900*time.Millisecond {
		t.Fatalf("agent_conflict(retry_after_s 1) 뒤 %s 만에 다시 차지했다", d)
	}
	run2 = runOf()
	for i, p := range run2[:2] {
		if p.Gen != 0 || p.PrevGen == nil || *p.PrevGen != 2 {
			t.Fatalf("다음 실행의 PUT %d = %s, 새 run 의 차지(prev_gen 2)여야 한다", i, putJSON(p))
		}
	}
	// 차지에 성공하면 「다른 agent 가 쥐고 있다」 경고가 status 에서 걷힌다 - 세대를 쓰는 바로 그 상태 쓰기에서(다시 붙기의 ready 가
	// 경고를 걷는 것을 기다리지 않는다).
	var st agentState
	waitFor(t, "다음 실행의 차지 세대 저장", func() bool { st = r.state(); return st.Gen == 3 })
	if st.Live.Warn != "" {
		t.Fatalf("차지한 세대 3 을 쓴 상태에 경고 %q 가 남았다 - 차지 성공이 충돌 경고를 걷어야 한다", st.Live.Warn)
	}
}

// 응답을 잃은 차지는 다음 훑기(60초)를 기다리지 않고 첫 retry 뒤 같은 요청 · 같은 키로 다시 나간다 - 그동안 이 기기는 시도를 회수하지 못한다.
func TestAgentChargeRetrySoon(t *testing.T) {
	r := newAgentRig(t)
	r.k.Rescan = time.Hour
	r.k.APITimeout = 300 * time.Millisecond
	r.k.FirstRetry = 400 * time.Millisecond
	r.f.set(func() {
		r.f.putFn = func(n int, p model.DeviceSessionsPut) *fakeReply {
			if n == 1 {
				rep := jsonReply(http.StatusOK, model.DeviceSessionsResult{Gen: 1})
				rep.delay = 600 * time.Millisecond
				return rep
			}
			return nil
		}
	})
	r.start()
	waitFor(t, "응답 없는 차지의 빠른 재전송", func() bool { return len(r.f.putsCopy()) >= 2 })
	puts, keys := r.f.putsCopy(), r.f.keysCopy("PUT /api/v1/devices/self/sessions")
	if putJSON(puts[0]) != putJSON(puts[1]) || keys[0] != keys[1] {
		t.Fatalf("재전송이 같은 요청 · 같은 키가 아니다:\n%s %q\n%s %q", putJSON(puts[0]), keys[0], putJSON(puts[1]), keys[1])
	}
}

// 미확인 맞추기는 PUT 결과(충돌 · 장애)와 무관하게 모든 ready(v1 포함) · resync 곧 돈다 - next 가 빌 때까지. 시도 회수는 유효한 PUT 이 없으면 안 한다.
func TestAgentUnackedWithoutPut(t *testing.T) {
	cases := []struct {
		name  string
		v     int
		reply *fakeReply
	}{
		{"put409", model.DeviceStreamV, fdErrReply(http.StatusConflict, model.CodeAgentConflict, model.AgentConflictDetail{RetryAfterS: 60})},
		{"put5xx", model.DeviceStreamV, &fakeReply{status: http.StatusInternalServerError, ctype: "text/plain", body: "boom"}},
		{"readyV1", 1, nil},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			r := newAgentRig(t)
			r.f.set(func() {
				r.f.putFn = func(int, model.DeviceSessionsPut) *fakeReply { return tc.reply }
				r.f.readyFn = func(int, string) string { return readyText(tc.v, 0, 20) }
				r.f.unackedFn = func(q url.Values) *fakeReply {
					if q.Get("before") == "" {
						return jsonReply(http.StatusOK, map[string]any{"notifications": []map[string]any{
							{"id": 60, "kind": "comment", "ring_by": "ledger", "delivery": map[string]any{"state": "ringing", "rounds": 1}}},
							"unacked": 2, "more": true, "next": 60})
					}
					return jsonReply(http.StatusOK, map[string]any{"notifications": []map[string]any{{"id": 50, "kind": "done"}},
						"unacked": 2, "more": false, "next": 0})
				}
			})
			r.start()
			c := r.f.nextConn(t)
			waitFor(t, "ready 곧 미확인 두 쪽", func() bool { return r.f.unackedCount() >= 2 })
			r.f.mu.Lock()
			q1, q2 := r.f.unackeds[0], r.f.unackeds[1]
			r.f.mu.Unlock()
			if q1.Get("state") != "unacked" || q1.Get("before") != "" || q2.Get("before") != "60" || q2.Get("limit") == "" {
				t.Fatalf("미확인 조회 = %v · %v, state=unacked 로 next(60)를 before 로 넘겨야 한다", q1, q2)
			}
			waitFor(t, "미확인 수 저장", func() bool {
				st := r.state()
				return st.Unacked.Count == 2 && len(st.Unacked.Recent) == 2 && st.Unacked.Recent[0].Delivery != nil
			})
			n := r.f.unackedCount()
			c.write(resyncText(9, "backlog"))
			waitFor(t, "resync 곧 미확인", func() bool { return r.f.unackedCount() >= n+2 })
			hold(t, 200*time.Millisecond, "유효한 PUT 없이는 시도를 안 읽는다", func() bool { return r.f.fetchCount() == 0 })
			if tc.v < model.DeviceStreamV && len(r.f.putsCopy()) != 0 {
				t.Fatal("ready v1 에 PUT 을 했다")
			}
		})
	}
}

// 시도 회수는 유효한 PUT(200) 뒤 곧 after = 0 부터 more = false 까지, 그 뒤 plan · notify(ledger) 프레임마다 다시. notify(outside)는 무시한다.
// 쓰기(PUT · POST)는 Fd-Ring: ledger 를 싣고 GET 은 싣지 않는다.
func TestAgentAttemptsAfterValidPut(t *testing.T) {
	r := newAgentRig(t)
	r.k.Rescan = time.Hour // 유효한 PUT 마다 회수가 깨므로 주기 PUT 을 멈춰 notify 의 깨움만 잰다(250ms 주기가 hold 창에 들면 바퀴가 는다)
	s := r.sock("a.sock")
	r.register("cc-a", "sess-a", s)
	var fetchesAtPut atomic.Int32
	fetchesAtPut.Store(-1)
	a1, a2 := testAttempt(1, 100, "sess-a", "cc-a", "card-1"), testAttempt(2, 101, "sess-a", "cc-a", "card-2")
	r.f.set(func() {
		r.f.putFn = func(n int, _ model.DeviceSessionsPut) *fakeReply {
			if n == 1 {
				fetchesAtPut.Store(int32(r.f.fetchCount()))
			}
			return nil
		}
		r.f.attemptsFn = func(q url.Values) *fakeReply {
			r.f.mu.Lock()
			done1, done2 := r.f.settled[1], r.f.settled[2]
			r.f.mu.Unlock()
			if q.Get("after") == "0" && !done1 {
				return jsonReply(http.StatusOK, model.DeviceAttemptsPage{Attempts: []model.DeviceAttempt{a1}, More: true})
			}
			if !done2 {
				return jsonReply(http.StatusOK, model.DeviceAttemptsPage{Attempts: []model.DeviceAttempt{a2}})
			}
			return jsonReply(http.StatusOK, model.DeviceAttemptsPage{Attempts: []model.DeviceAttempt{}})
		}
	})
	r.start()
	c := r.f.nextConn(t)
	waitFor(t, "두 쪽 회수 뒤 보고", func() bool { return len(r.f.reported()) == 2 })
	if got := fetchesAtPut.Load(); got != 0 {
		t.Fatalf("PUT 전에 시도를 %d 번 읽었다", got)
	}
	f := r.f.fetchesCopy()
	if len(f) < 2 || f[0].Get("after") != "0" || f[1].Get("after") != "1" || f[0].Get("gen") != "1" || f[0].Get("limit") != strconv.Itoa(model.AttemptsPageMax) ||
		f[0].Get("agent") == "" {
		t.Fatalf("시도 조회 = %v, agent · gen 1 · after 0 → 1 · limit %d 여야 한다", f, model.AttemptsPageMax)
	}
	rounds := func() int {
		n := 0
		for _, q := range r.f.fetchesCopy() {
			if q.Get("after") == "0" {
				n++
			}
		}
		return n
	}
	base := rounds()
	c.write(planText)
	waitFor(t, "plan 뒤 다시 회수", func() bool { return rounds() >= base+1 })
	c.write(notifyText(5, model.RingLedger))
	waitFor(t, "notify(ledger) 뒤 다시 회수", func() bool { return rounds() >= base+2 })
	c.write(notifyText(6, model.RingOutside))
	hold(t, 200*time.Millisecond, "notify(outside) 는 회수를 안 깨운다", func() bool { return rounds() == base+2 })

	r.f.mu.Lock()
	rings := map[string]string{}
	for k, v := range r.f.rings {
		rings[k] = v
	}
	r.f.mu.Unlock()
	for k, v := range rings {
		write := strings.HasPrefix(k, "PUT ") || strings.HasPrefix(k, "POST ")
		if write && v != model.RingLedger || !write && v != "" {
			t.Fatalf("%s 의 Fd-Ring = %q - 쓰기는 ledger, 읽기는 없음이어야 한다", k, v)
		}
	}
	if len(s.lines()) != 2 {
		t.Fatalf("받은 줄 %d, 둘이어야 한다", len(s.lines()))
	}
}

// 같은 시도 · 같은 논리 키 · 같은 임대면 안 울리고 기록 값을 다시 보고한다(delivered · unknown · failed 셋 다).
func TestAgentSameLeaseReportOnly(t *testing.T) {
	r := newAgentRig(t)
	s := r.sock("a.sock")
	r.register("cc-a", "sess-a", s)
	a1, a2, a3 := testAttempt(1, 100, "sess-a", "cc-a", "card-1"), testAttempt(2, 101, "sess-a", "cc-a", "card-2"), testAttempt(3, 102, "sess-a", "cc-a", "card-3")
	r.seedState(0,
		recordOf(a1, model.OutcomeDelivered, "", reportedYes),
		recordOf(a2, model.OutcomeUnknown, model.WhyWriteBroken, reportedYes),
		recordOf(a3, model.OutcomeFailed, model.WhyDeadRefused, reportedYes))
	r.f.setAttempts(a1, a2, a3)
	r.start()
	waitFor(t, "기록 값 셋의 보고", func() bool { return len(r.f.reported()) == 3 })
	got := r.f.reported()
	want := map[int64][2]string{1: {model.OutcomeDelivered, ""}, 2: {model.OutcomeUnknown, model.WhyWriteBroken}, 3: {model.OutcomeFailed, model.WhyDeadRefused}}
	for id, w := range want {
		if it := got[id]; it.Outcome != w[0] || it.Why != w[1] || it.Lease != 1 {
			t.Fatalf("시도 %d 의 보고 = %+v, 기록 값 %v(임대 1)이어야 한다", id, it, w)
		}
	}
	hold(t, 150*time.Millisecond, "같은 임대의 재생은 안 울린다", func() bool { return len(s.lines()) == 0 })
}

// 같은 논리 키에 새 임대: failed 면 다시 울리고, delivered · unknown 이면 안 울리고 그 값을 새 임대로 보고한다.
func TestAgentNewLeaseFailedRerings(t *testing.T) {
	r := newAgentRig(t)
	s := r.sock("a.sock")
	r.register("cc-a", "sess-a", s)
	a1, a2, a3 := testAttempt(1, 100, "sess-a", "cc-a", "card-1"), testAttempt(2, 101, "sess-a", "cc-a", "card-2"), testAttempt(3, 102, "sess-a", "cc-a", "card-3")
	r.seedState(0,
		recordOf(a1, model.OutcomeFailed, model.WhyDeadRefused, reportedYes),
		recordOf(a2, model.OutcomeDelivered, "", reportedYes),
		recordOf(a3, model.OutcomeUnknown, model.WhyWriteTimeout, reportedYes))
	for _, a := range []*model.DeviceAttempt{&a1, &a2, &a3} {
		a.Lease = 2
	}
	r.f.setAttempts(a1, a2, a3)
	r.start()
	waitFor(t, "새 임대 셋의 보고", func() bool { return len(r.f.reported()) == 3 })
	got := r.f.reported()
	if it := got[1]; it.Outcome != model.OutcomeDelivered || it.Lease != 2 {
		t.Fatalf("failed 의 새 임대 보고 = %+v, 다시 울린 delivered(임대 2)여야 한다", it)
	}
	if it := got[2]; it.Outcome != model.OutcomeDelivered || it.Lease != 2 {
		t.Fatalf("delivered 의 새 임대 보고 = %+v, 기록 값 delivered(임대 2)여야 한다", it)
	}
	if it := got[3]; it.Outcome != model.OutcomeUnknown || it.Why != model.WhyWriteTimeout || it.Lease != 2 {
		t.Fatalf("unknown 의 새 임대 보고 = %+v, 기록 값 unknown(임대 2)이어야 한다", it)
	}
	heads := s.heads(t)
	if len(heads) != 1 || !strings.Contains(heads[0], "card-1") {
		t.Fatalf("받은 줄 = %q, card-1 하나여야 한다", heads)
	}
}

// 다음 회차(round 2)의 시도는 새 논리 키라 울리고, 글에 「 - 다시 알림」이 붙는다.
func TestAgentNextRoundRings(t *testing.T) {
	r := newAgentRig(t)
	s := r.sock("a.sock")
	r.register("cc-a", "sess-a", s)
	a1 := testAttempt(1, 100, "sess-a", "cc-a", "card-1")
	r.seedState(0, recordOf(a1, model.OutcomeDelivered, "", reportedYes))
	a2 := a1
	a2.ID, a2.Round, a2.CreatedAt = 2, 2, testAttempt(2, 0, "", "", "").CreatedAt
	r.f.setAttempts(a2)
	r.start()
	waitFor(t, "둘째 회차 보고", func() bool { return r.f.reported()[2].Outcome == model.OutcomeDelivered })
	heads := s.heads(t)
	if len(heads) != 1 || !strings.HasSuffix(heads[0], " - 다시 알림") {
		t.Fatalf("받은 줄 = %q, 「 - 다시 알림」이 붙은 줄 하나여야 한다", heads)
	}
}

// 같은 세션의 다음 묶음은 앞 묶음 끝에서 BatchGap 뒤다 - 회수분이 달라도(계획기가 쌍마다 따로 커밋해 시도가 두 번에 나뉘어 와도) 같은 규칙이다.
func TestAgentBatchGapAcrossFetches(t *testing.T) {
	r := newAgentRig(t)
	r.k.BatchGap = 700 * time.Millisecond
	s := r.sock("a.sock")
	r.register("cc-a", "sess-a", s)
	a1, a2 := testAttempt(1, 100, "sess-a", "cc-a", "card-1"), testAttempt(2, 101, "sess-a", "cc-a", "card-2")
	r.f.setAttempts(a1)
	r.start()
	c := r.f.nextConn(t)
	waitFor(t, "첫 회수분 보고", func() bool { return r.f.reported()[1].Outcome == model.OutcomeDelivered })
	r.f.set(func() { r.f.attempts = append(r.f.attempts, a2) })
	c.write(planText)
	waitFor(t, "둘째 회수분 보고", func() bool { return r.f.reported()[2].Outcome == model.OutcomeDelivered })
	at := r.sentLines(t, s)
	if len(at) != 2 {
		t.Fatalf("받은 줄 %d 개, 둘이어야 한다: %q", len(at), s.lines())
	}
	if gap := at[1].Sub(at[0]); gap < r.k.BatchGap-50*time.Millisecond {
		t.Fatalf("같은 세션의 둘째 묶음이 첫 묶음 %v 뒤에 왔다 - %v 뒤여야 한다", gap, r.k.BatchGap)
	}
}

// 접기가 요약 예산을 넘겨 다음 묶음으로 넘긴 몫은 버리지 않고 BatchGap 뒤 다시 회수해 울린다 - 묶음마다 앞 묶음 끝에서 BatchGap 뒤.
//
// ★ 「간격이 끝나면 곧」은 걸린 시간의 위 문턱으로 재지 않는다(부하에서 늦음만으로 졌다). 훑기를 한 시간으로 미뤄 두면 남은 몫을 다시
// 회수할 깨움은 간격 끝의 다시 깨움 하나뿐이라, 모든 시도가 천장(agentWait) 안에 보고된 것 자체가 그 깨움이 돌았다는 것이다.
func TestAgentFoldCarryNextBatch(t *testing.T) {
	r := newAgentRig(t)
	r.k.BatchGap = 600 * time.Millisecond
	r.k.Rescan = time.Hour
	s := r.sock("a.sock")
	r.register("cc-a", "sess-a", s)
	const n = 80
	var as []model.DeviceAttempt
	for i := int64(1); i <= n; i++ {
		a := testAttempt(i, 100+i, "sess-a", "cc-a", fmt.Sprintf("card-with-a-fairly-long-name-%02d", i))
		a.AgeS = 1000 // 오래된 것 - 모두 요약 몫이라 한 요약 줄 예산(2,048 바이트)을 넘는다
		as = append(as, a)
	}
	r.f.setAttempts(as...)
	r.start()
	waitFor(t, "모든 시도의 보고", func() bool {
		rep := r.f.reported()
		for i := int64(1); i <= n; i++ {
			if rep[i].Outcome != model.OutcomeDelivered {
				return false
			}
		}
		return true
	})
	at := r.sentLines(t, s)
	if len(at) < 2 {
		t.Fatalf("받은 줄 %d 개 - 예산을 넘긴 요약은 다음 묶음 줄로 이어져야 한다: %q", len(at), s.lines())
	}
	for i := 1; i < len(at); i++ {
		if gap := at[i].Sub(at[i-1]); gap < r.k.BatchGap-50*time.Millisecond {
			t.Fatalf("요약 묶음 %d 이 앞 묶음 %v 뒤에 왔다 - %v 뒤여야 한다", i+1, gap, r.k.BatchGap)
		}
	}
	joined := strings.Join(s.heads(t), "\n")
	for i := int64(1); i <= n; i++ {
		if c := strings.Count(joined, fmt.Sprintf("name-%02d", i)); c != 1 {
			t.Fatalf("card %d 를 받은 줄이 %d 번 지목했다 - 한 번이어야 한다", i, c)
		}
	}
}

// 한 세션의 묶음 간격은 그 세션만 늦춘다: 같은 회수분에 든 다른 세션 시도는 곧 울리고, 미룬 세션은 그 회수분에서 안 울리다가 간격 끝의
// 다시 깨움에 다시 회수해 울린다.
//
// ★ 걸린 시간의 위 문턱(「b 가 간격의 절반 안」)은 부하에서 b 의 울림이 늦은 것만으로 졌다. 그래서 두 갈래로 나눠 천장과 아래 문턱만 둔다:
//   - 간격을 천장(agentWait)으로 두면 a 의 둘째 묶음은 시험 안에 못 오므로 b 가 울린 것 자체가 「a 의 간격을 안 기다렸다」이다.
//   - 간격을 짧게 · 훑기를 한 시간으로 두면 미룬 a 를 다시 회수할 깨움은 간격 끝의 다시 깨움 하나뿐이라, a 의 둘째가 천장 안에 온 것이
//     그 깨움이 돌았다는 것이다(훑기가 잦으면 훑기의 회수가 그 깨움을 가린다). 간격 전에 안 왔는지는 아래 문턱으로.
func TestAgentBatchGapOtherSession(t *testing.T) {
	// mixed 는 a 의 첫 묶음을 울린 뒤 a 의 둘째와 b 의 첫 시도를 한 회수분에 싣고, b 가 울려 보고될 때까지 기다린다.
	mixed := func(t *testing.T, gap time.Duration) (*agentRig, *fakeSock, *fakeSock) {
		t.Helper()
		r := newAgentRig(t)
		r.k.BatchGap = gap
		r.k.Rescan = time.Hour
		sa, sb := r.sock("a.sock"), r.sock("b.sock")
		r.register("cc-a", "sess-a", sa)
		r.register("cc-b", "sess-b", sb)
		a1, a2 := testAttempt(1, 100, "sess-a", "cc-a", "card-1"), testAttempt(2, 101, "sess-a", "cc-a", "card-2")
		b1 := testAttempt(3, 102, "sess-b", "cc-b", "card-3")
		r.f.setAttempts(a1)
		r.start()
		c := r.f.nextConn(t)
		waitFor(t, "a 의 첫 묶음 보고", func() bool { return r.f.reported()[1].Outcome == model.OutcomeDelivered })
		r.f.set(func() { r.f.attempts = append(r.f.attempts, a2, b1) })
		c.write(planText)
		waitFor(t, "b 의 울림 · 보고", func() bool { return len(sb.lines()) == 1 && r.f.reported()[3].Outcome == model.OutcomeDelivered })
		return r, sa, sb
	}
	t.Run("다른 세션은 그 간격을 안 기다린다", func(t *testing.T) {
		r, sa, _ := mixed(t, agentWait)
		if n := len(r.sentLines(t, sa)); n != 1 {
			t.Fatalf("a 가 묶음 간격(%v) 안에 줄 %d 개를 받았다 - 첫 묶음 하나여야 한다: %q", r.k.BatchGap, n, sa.lines())
		}
		if _, ok := r.f.reported()[2]; ok {
			t.Fatalf("a 의 간격 안에 a 의 둘째 시도를 보고했다: %+v", r.f.reported()[2])
		}
	})
	t.Run("미룬 세션은 간격 끝에 다시 회수한다", func(t *testing.T) {
		r, sa, _ := mixed(t, 600*time.Millisecond)
		waitFor(t, "a 의 둘째 묶음 보고", func() bool { return r.f.reported()[2].Outcome == model.OutcomeDelivered })
		at := r.sentLines(t, sa)
		if len(at) != 2 {
			t.Fatalf("a 가 받은 줄 %d 개, 둘이어야 한다: %q", len(at), sa.lines())
		}
		if gap := at[1].Sub(at[0]); gap < r.k.BatchGap-50*time.Millisecond {
			t.Fatalf("a 의 둘째 묶음이 첫 묶음 %v 뒤에 왔다 - %v 뒤여야 한다", gap, r.k.BatchGap)
		}
	})
}

// 같은 시도 id 라도 논리 키(created_at · round · session)가 다르면 울린다(덤프 복원 - 중복 허용, 유실 없음). 같으면 안 운다.
func TestAgentLogicalKey(t *testing.T) {
	r := newAgentRig(t)
	sa, sb := r.sock("a.sock"), r.sock("b.sock")
	r.register("cc-a", "sess-a", sa)
	r.register("cc-b", "sess-b", sb)
	a1, a2, a3, a4 := testAttempt(1, 100, "sess-a", "cc-a", "card-1"), testAttempt(2, 101, "sess-a", "cc-a", "card-2"),
		testAttempt(3, 102, "sess-a", "cc-a", "card-3"), testAttempt(4, 103, "sess-a", "cc-a", "card-4")
	r.seedState(0,
		recordOf(a1, model.OutcomeDelivered, "", reportedYes), recordOf(a2, model.OutcomeDelivered, "", reportedYes),
		recordOf(a3, model.OutcomeDelivered, "", reportedYes), recordOf(a4, model.OutcomeDelivered, "", reportedYes))
	a1.CreatedAt = "2026-12-02T00:00:00.000000Z"
	a2.Round = 2
	a3.Session, a3.CC = "sess-b", "cc-b"
	r.f.setAttempts(a1, a2, a3, a4)
	r.start()
	waitFor(t, "넷의 보고", func() bool { return len(r.f.reported()) == 4 })
	heads := append(sa.heads(t), sb.heads(t)...)
	joined := strings.Join(heads, "\n")
	for _, card := range []string{"card-1", "card-2", "card-3"} {
		if !strings.Contains(joined, card) {
			t.Fatalf("논리 키가 다른 %s 를 안 울렸다: %q", card, heads)
		}
	}
	if strings.Contains(joined, "card-4") {
		t.Fatalf("논리 키 · 임대가 같은 card-4 를 울렸다: %q", heads)
	}
	if hb := sb.heads(t); len(hb) != 1 || !strings.Contains(hb[0], "card-3") {
		t.Fatalf("세션이 바뀐 시도는 그 세션 소켓(b)에 울려야 한다: %q", hb)
	}
}

// 울린 뒤 기록하고(디스크), 기록한 뒤 보고한다. 보고 전에 죽으면 다음 실행은 안 울리고 기록 값을 보고하고, 기록 전에 죽었다면 다시 운다.
func TestAgentRecordThenCrash(t *testing.T) {
	r := newAgentRig(t)
	s := r.sock("a.sock")
	r.register("cc-a", "sess-a", s)
	a1 := testAttempt(1, 100, "sess-a", "cc-a", "card-1")
	r.f.setAttempts(a1)
	type seen struct {
		rec rangRecord
		ok  bool
	}
	atReport := make(chan seen, 1)
	r.f.set(func() {
		r.f.reportFn = func(n int, _ fakeReport) *fakeReply {
			if n == 1 {
				rec, ok := r.record(1)
				atReport <- seen{rec, ok}
			}
			return &fakeReply{status: http.StatusServiceUnavailable, ctype: "text/plain", body: "down"}
		}
	})
	r.start()
	got := waitChan(t, atReport, "첫 보고")
	if !got.ok || got.rec.Outcome != model.OutcomeDelivered || got.rec.Reported != reportedNo {
		t.Fatalf("보고가 닿을 때 디스크의 기록 = %+v (있음 %v), delivered · 미보고여야 한다(기록 뒤 보고)", got.rec, got.ok)
	}
	r.stop() // 보고를 못 받은 채 끝난다
	r.f.set(func() { r.f.reportFn = nil })
	n0 := len(r.f.reportsCopy())
	r.start()
	waitFor(t, "다음 실행의 보고", func() bool {
		reps := r.f.reportsCopy()
		return len(reps) > n0 && len(reps[len(reps)-1].Body.Attempts) == 1 && reps[len(reps)-1].Body.Attempts[0].Outcome == model.OutcomeDelivered
	})
	waitFor(t, "기록이 보고됨으로", func() bool {
		rec, _ := r.record(1)
		return rec.Reported == reportedYes
	})
	if n := len(s.lines()); n != 1 {
		t.Fatalf("기록이 있는데 다시 울렸다(받은 줄 %d)", n)
	}
	r.stop()

	// 울리고 기록 전에 죽었다면(기록 없음) 다음 실행은 다시 운다 - 최소 한 번.
	st := r.state()
	st.Rang = []rangRecord{}
	if err := saveAgentState(r.stateH(), agentTestServer, st); err != nil {
		t.Fatal(err)
	}
	r.f.setAttempts(a1)
	r.start()
	waitFor(t, "기록 없는 시도는 다시 운다", func() bool { return len(s.lines()) == 2 })
}

// 미보고 기록이 발송 용량에 닿으면 새 울림을 멈추고 보고부터 한다(status 경고). 보고가 되면 나머지를 울린다.
func TestAgentUnreportedCap(t *testing.T) {
	r := newAgentRig(t)
	r.k.UnreportedCap = 3
	s := r.sock("a.sock")
	r.register("cc-a", "sess-a", s)
	var as []model.DeviceAttempt
	for i := int64(1); i <= 5; i++ {
		as = append(as, testAttempt(i, 100+i, "sess-a", "cc-a", fmt.Sprintf("card-%d", i)))
	}
	r.f.setAttempts(as...)
	var fail atomic.Bool
	fail.Store(true)
	r.f.set(func() {
		r.f.reportFn = func(int, fakeReport) *fakeReply {
			if fail.Load() {
				return &fakeReply{status: http.StatusServiceUnavailable, ctype: "text/plain", body: "down"}
			}
			return nil
		}
	})
	r.start()
	c := r.f.nextConn(t)
	waitFor(t, "용량까지 울림", func() bool { return len(s.lines()) == 3 })
	hold(t, 300*time.Millisecond, "용량에서 멈춤", func() bool { return len(s.lines()) == 3 })
	waitFor(t, "용량 경고", func() bool { return strings.Contains(r.state().Live.Warn, "미보고") })
	unrep := 0
	for _, rec := range r.state().Rang {
		if rec.Reported == reportedNo {
			unrep++
		}
	}
	if unrep != 3 {
		t.Fatalf("미보고 기록 %d, 셋이어야 한다", unrep)
	}
	fail.Store(false)
	c.write(planText)
	waitFor(t, "밀린 보고", func() bool {
		yes := 0
		for _, rec := range r.state().Rang {
			if rec.Reported == reportedYes {
				yes++
			}
		}
		return yes >= 3 // 밀린 셋이 보고되면 곧 나머지도 울려 보고될 수 있다
	})
	c.write(planText)
	waitFor(t, "나머지 울림", func() bool { return len(s.lines()) == 5 })
}

// 404 not_found 보고: 묶음이면 하나씩 다시 보내 가르고, 하나짜리는 같은 토큰의 알림 조회로 확인한다 - 제품 404 · 200 이면 영구 소멸.
func TestAgentGoneConfirmed(t *testing.T) {
	r := newAgentRig(t)
	s := r.sock("a.sock")
	r.register("cc-a", "sess-a", s)
	a1, a2, a3 := testAttempt(1, 100, "sess-a", "cc-a", "card-1"), testAttempt(2, 100, "sess-a", "cc-a", "card-1"), testAttempt(3, 200, "sess-a", "cc-a", "card-3")
	r.f.setAttempts(a1, a2, a3)
	var batches [][]int64
	r.f.set(func() {
		r.f.reportFn = func(_ int, rep fakeReport) *fakeReply {
			var ids []int64
			for _, it := range rep.Body.Attempts {
				ids = append(ids, it.ID)
			}
			r.f.mu.Lock()
			batches = append(batches, ids)
			r.f.mu.Unlock()
			if rep.Note == 200 || len(ids) > 1 || ids[0] == 1 {
				return fdErrReply(http.StatusNotFound, "not_found", nil)
			}
			return nil
		}
		r.f.noteFn = func(id int64) *fakeReply {
			if id == 200 { // 알림은 있고 그 시도는 내 것이 아니다
				return jsonReply(http.StatusOK, map[string]any{"notification": map[string]any{"id": 200, "kind": "comment"}})
			}
			return fdErrReply(http.StatusNotFound, "not_found", nil) // 알림이 사라졌다
		}
	})
	r.start()
	waitFor(t, "영구 소멸 둘 · 보고 하나", func() bool {
		r1, _ := r.record(1)
		r2, _ := r.record(2)
		r3, _ := r.record(3)
		return r1.Reported == reportedGone && r2.Reported == reportedYes && r3.Reported == reportedGone
	})
	if r1, _ := r.record(1); r1.GoneAt == "" {
		t.Fatal("영구 소멸에 gone_at 이 없다")
	}
	r.f.mu.Lock()
	gets := append([]int64(nil), r.f.noteGets...)
	b := append([][]int64(nil), batches...)
	r.f.mu.Unlock()
	sort.Slice(gets, func(i, j int) bool { return gets[i] < gets[j] })
	if fmt.Sprint(gets) != "[100 200]" {
		t.Fatalf("알림 조회 = %v, 하나짜리 404 둘(100 · 200)만 확인해야 한다", gets)
	}
	if fmt.Sprint(b[0]) != "[1 2]" || fmt.Sprint(b[1]) != "[1]" || fmt.Sprint(b[2]) != "[2]" {
		t.Fatalf("보고 묶음 = %v, [1 2] 404 뒤 [1] · [2] 로 갈라야 한다", b)
	}
	if line := agentStatusLine(agentTestServer, r.state()); !strings.Contains(line, "영구 소멸 2") {
		t.Fatalf("status 줄 %q 에 영구 소멸 2 가 없다", line)
	}
}

// 하나짜리 404 의 확인이 일시 실패(5xx · 코드 없는 401 · 제품 꼴 아닌 404 · 끊김)면 기록을 그대로 두고 백오프한다.
func TestAgentTransient404Kept(t *testing.T) {
	cases := []struct {
		name  string
		reply *fakeReply
	}{
		{"503", fdErrReply(http.StatusServiceUnavailable, "unavailable", nil)},
		{"401", &fakeReply{status: http.StatusUnauthorized, ctype: "text/plain", body: "Unauthorized"}},
		{"proxy404", &fakeReply{status: http.StatusNotFound, ctype: "text/html", body: "<html>404</html>"}},
		{"cut", &fakeReply{status: http.StatusOK, ctype: "application/json", body: "{}", delay: 600 * time.Millisecond}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			r := newAgentRig(t)
			r.k.APITimeout = 300 * time.Millisecond
			s := r.sock("a.sock")
			r.register("cc-a", "sess-a", s)
			r.f.setAttempts(testAttempt(1, 100, "sess-a", "cc-a", "card-1"))
			var confirmed atomic.Bool
			r.f.set(func() {
				r.f.reportFn = func(int, fakeReport) *fakeReply { return fdErrReply(http.StatusNotFound, "not_found", nil) }
				r.f.noteFn = func(int64) *fakeReply {
					if confirmed.Load() {
						return fdErrReply(http.StatusNotFound, "not_found", nil)
					}
					return tc.reply
				}
			})
			r.start()
			c := r.f.nextConn(t)
			waitFor(t, "확인 조회", func() bool {
				r.f.mu.Lock()
				defer r.f.mu.Unlock()
				return len(r.f.noteGets) >= 1
			})
			time.Sleep(tc.reply.delay + 100*time.Millisecond)
			if rec, ok := r.record(1); !ok || rec.Reported != reportedNo || rec.GoneAt != "" {
				t.Fatalf("일시 실패 뒤 기록 = %+v (있음 %v), 미보고로 남아야 한다", rec, ok)
			}
			confirmed.Store(true)
			c.write(planText)
			waitFor(t, "확인 뒤 영구 소멸", func() bool {
				rec, _ := r.record(1)
				return rec.Reported == reportedGone
			})
		})
	}
}

func (r *agentRig) failedWith(id int64, why string) func() bool {
	return func() bool {
		it, ok := r.f.reported()[id]
		return ok && it.Outcome == model.OutcomeFailed && it.Why == why
	}
}

// 등록이 없는 세션의 시도는 failed not_local 이고, failed 뒤에는 곧 다시 훑고 PUT 한다.
func TestAgentNotLocal(t *testing.T) {
	r := newAgentRig(t)
	r.f.setAttempts(testAttempt(1, 100, "sess-missing", "cc-x", "card-1"))
	r.start()
	waitFor(t, "not_local 보고", r.failedWith(1, model.WhyNotLocal))
	waitFor(t, "failed 뒤 다시 PUT", func() bool { return len(r.f.putsCopy()) >= 2 })
}

// 등록의 cc 가 시도의 cc 와 다르면 cc_mismatch - 그 소켓에 안 쓴다.
func TestAgentCcMismatch(t *testing.T) {
	r := newAgentRig(t)
	s := r.sock("a.sock")
	r.register("cc-a", "sess-a", s)
	r.f.setAttempts(testAttempt(1, 100, "sess-a", "cc-other", "card-1"))
	r.start()
	waitFor(t, "cc_mismatch 보고", r.failedWith(1, model.WhyCCMismatch))
	if n := len(s.lines()); n != 0 {
		t.Fatalf("cc 가 다른데 그 소켓에 %d 줄 썼다", n)
	}
}

// 그 경로의 소켓 객체가 등록(sock_id)과 다르면 stale_registration - 새 소켓에 안 쓴다.
func TestAgentStaleRegistration(t *testing.T) {
	r := newAgentRig(t)
	s := r.sock("a.sock")
	r.register("cc-a", "sess-a", s)
	old, _ := sockIDAt(s.path)
	s.ln.Close()
	s2 := newFakeSock(t, s.path)
	if now, _ := sockIDAt(s2.path); now == old {
		t.Skip("이 파일 시스템이 같은 inode 를 다시 줬다 - 객체 바뀜을 못 만든다")
	}
	r.f.setAttempts(testAttempt(1, 100, "sess-a", "cc-a", "card-1"))
	r.start()
	waitFor(t, "stale_registration 보고", r.failedWith(1, model.WhyStaleRegistration))
	if n := len(s2.lines()); n != 0 {
		t.Fatalf("등록과 다른 소켓 객체에 %d 줄 썼다", n)
	}
}

// resync 는 미확인 맞추기만 깨운다 - 시도 회수 · 울림은 없다(미확인 목록에 원장 알림이 있어도).
func TestAgentResyncRingsNothing(t *testing.T) {
	r := newAgentRig(t)
	r.k.Rescan = time.Hour // 유효한 PUT 마다 회수가 깨므로 주기 PUT 을 멈춰 resync 만 잰다
	s := r.sock("a.sock")
	r.register("cc-a", "sess-a", s)
	r.f.set(func() {
		r.f.unackedFn = func(url.Values) *fakeReply {
			return jsonReply(http.StatusOK, map[string]any{"notifications": []map[string]any{{"id": 5, "kind": "comment", "ring_by": "ledger"}},
				"unacked": 1, "more": false, "next": 0})
		}
	})
	r.start()
	c := r.f.nextConn(t)
	waitFor(t, "유효한 PUT 뒤 첫 회수", func() bool { return r.f.fetchCount() >= 1 })
	time.Sleep(100 * time.Millisecond)
	f0, u0 := r.f.fetchCount(), r.f.unackedCount()
	c.write(resyncText(9, "cursor_ahead"))
	waitFor(t, "resync 뒤 미확인 맞추기", func() bool { return r.f.unackedCount() > u0 })
	hold(t, 200*time.Millisecond, "resync 는 시도를 안 읽는다", func() bool { return r.f.fetchCount() == f0 })
	if len(s.lines()) != 0 || len(r.f.reportsCopy()) != 0 {
		t.Fatalf("resync 뒤 울림 %d · 보고 %d - 없어야 한다", len(s.lines()), len(r.f.reportsCopy()))
	}
}

// 지운 카드(마지막 자식)의 알림은 스트림이 다시 내도(초기 재생 · 깨움) 시도 목록에 없으면 안 울린다. 시도 목록이 실제로 낸 시도는 한 번
// 울고, 같은 임대로 다시 내면(보고를 받고도 서버가 아직 낸다) 안 울리고 보고만 하며, 카드를 지운 뒤 다시 붙어 스트림이 그 알림을 다시 내도
// 울림은 그대로 하나다. 다시 붙을 때 회수는 첫 쪽부터다. 「없음」은 시간이 아니라 시도 루프의 다음 바퀴 신호(settle)로 잰다.
func TestAgentDeletedLastCardNoRering(t *testing.T) {
	r := newAgentRig(t)
	s := r.sock("a.sock")
	r.register("cc-a", "sess-a", s)
	r.f.setAttempts(testAttempt(1, 4, "sess-a", "cc-a", "card"))
	r.f.set(func() {
		r.f.readyFn = func(n int, last string) string {
			return readyText(model.DeviceStreamV, 4, 20) + notifyText(3, model.RingLedger) + notifyText(4, model.RingLedger)
		}
		r.f.reportFn = func(_ int, rep fakeReport) *fakeReply { // 받았다고 답하지만 시도는 계속 낸다(같은 임대)
			var res model.AttemptReportResults
			for _, it := range rep.Body.Attempts {
				res.Results = append(res.Results, model.AttemptReportResult{ID: it.ID, Result: model.ReportUnchanged})
			}
			return jsonReply(http.StatusOK, res)
		}
	})
	r.start()
	c := r.f.nextConn(t)
	waitFor(t, "실제 시도의 울림 · 보고", func() bool { return len(s.lines()) == 1 && len(r.f.reportsCopy()) >= 1 })
	n := len(r.f.reportsCopy())
	r.settle(c)
	r.settle(c)
	if got := len(s.lines()); got != 1 || len(r.f.reportsCopy()) <= n {
		t.Fatalf("같은 임대로 다시 낸 시도: 받은 줄 %d · 보고 %d → %d - 안 울리고(한 줄) 다시 보고만 해야 한다", got, n, len(r.f.reportsCopy()))
	}
	r.f.setAttempts() // 카드를 지웠다 - 시도 목록에서 빠진다
	c.write(notifyText(5, model.RingLedger))
	r.settle(c)
	c.close()
	c2 := r.f.nextConn(t)
	r.settle(c2)
	if got := len(s.lines()); got != 1 {
		t.Fatalf("지운 카드를 스트림이 다시 낸 뒤 받은 줄 %d - 처음 한 줄 그대로여야 한다: %q", got, s.heads(t))
	}
	for _, q := range r.f.fetchesCopy() {
		if q.Get("after") != "0" {
			t.Fatalf("회수가 첫 쪽부터가 아니다: %v", q)
		}
	}
}

// 409 agent_superseded 는 손에 든 시도를 버리고 진행 중 connect 를 곧 취소한 뒤 다시 차지한다(버린 임대는 보고하지 않는다).
func TestAgentSupersededCancelsWrite(t *testing.T) {
	r := newAgentRig(t)
	s := r.sock("a.sock")
	r.register("cc-a", "sess-a", s)
	r.f.setAttempts(testAttempt(1, 100, "sess-a", "cc-a", "card-1"))
	var armed atomic.Bool
	entered, returned := make(chan struct{}, 1), make(chan error, 1)
	r.f.set(func() {
		r.f.putFn = func(n int, _ model.DeviceSessionsPut) *fakeReply {
			switch n {
			case 1:
				armed.Store(true)
			case 2:
				return fdErrReply(http.StatusConflict, model.CodeAgentSuperseded, nil)
			}
			return nil
		}
	})
	r.setDial(blockOnce(&armed, entered, returned))
	r.start()
	waitChan(t, entered, "울리기 connect 가 막혔다")
	a := testAttempt(1, 100, "sess-a", "cc-a", "card-1")
	a.Gen, a.Lease = 2, 2
	r.f.setAttempts(a)
	if err := waitChan(t, returned, "밀려난 뒤 막힌 connect 가 끝난다"); !errors.Is(err, context.Canceled) {
		t.Fatalf("막힌 connect 가 %v 로 끝났다, 취소여야 한다", err)
	}
	waitFor(t, "다시 차지한 뒤 새 임대 보고", func() bool {
		it, ok := r.f.reported()[1]
		return ok && it.Lease == 2 && it.Outcome == model.OutcomeDelivered
	})
	puts := r.f.putsCopy()
	if len(puts) < 3 || puts[1].Gen != 1 || puts[2].Gen != 0 || puts[2].PrevGen == nil || *puts[2].PrevGen != 1 {
		t.Fatalf("PUT = %+v, 둘째(gen 1)가 밀려난 뒤 셋째는 prev_gen 1 의 차지여야 한다", puts)
	}
	for _, rep := range r.f.reportsCopy() {
		for _, it := range rep.Body.Attempts {
			if it.Lease == 1 {
				t.Fatalf("버린 임대(1)를 보고했다: %+v", it)
			}
		}
	}
	if n := len(s.lines()); n != 1 {
		t.Fatalf("받은 줄 %d, 하나여야 한다", n)
	}
}

// 로컬 기한은 요청 시작 시각 + expires_in − 여유다 - 느린 GET 의 응답이 그 기한 뒤에 오면 울리지 않는다(보고도 없다).
func TestAgentSlowGetDeadline(t *testing.T) {
	for _, tc := range []struct {
		name      string
		expiresMS int64
		delay     time.Duration
		ring      bool
	}{
		{"slow", 300, 400 * time.Millisecond, false},
		{"fast", 2000, 0, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := newAgentRig(t)
			r.k.RingMargin = 100 * time.Millisecond
			s := r.sock("a.sock")
			r.register("cc-a", "sess-a", s)
			a := testAttempt(1, 100, "sess-a", "cc-a", "card-1")
			a.ExpiresInMS = tc.expiresMS
			r.f.set(func() {
				r.f.attemptsFn = func(url.Values) *fakeReply {
					r.f.mu.Lock()
					done := r.f.settled[1]
					r.f.mu.Unlock()
					list := []model.DeviceAttempt{}
					if !done {
						list = append(list, a)
					}
					rep := jsonReply(http.StatusOK, model.DeviceAttemptsPage{Attempts: list})
					rep.delay = tc.delay
					return rep
				}
			})
			r.start()
			if tc.ring {
				waitFor(t, "기한 안 시도의 울림", func() bool { return len(s.lines()) == 1 })
				return
			}
			waitFor(t, "느린 회수", func() bool { return r.f.fetchCount() >= 1 })
			hold(t, 700*time.Millisecond, "기한 지난 시도는 안 울린다", func() bool { return len(s.lines()) == 0 && len(r.f.reportsCopy()) == 0 })
		})
	}
}

// 연결 세대가 끝나면(스트림 끊김) 진행 중 connect 는 곧 취소되고(보고 없음), 쓰는 중이면 연결을 닫아 unknown write_broken 이다.
func TestAgentPendingWriteCancel(t *testing.T) {
	t.Run("connect", func(t *testing.T) {
		r := newAgentRig(t)
		s := r.sock("a.sock")
		r.register("cc-a", "sess-a", s)
		r.f.setAttempts(testAttempt(1, 100, "sess-a", "cc-a", "card-1"))
		var armed atomic.Bool
		entered, returned := make(chan struct{}, 1), make(chan error, 1)
		r.f.set(func() {
			r.f.putFn = func(n int, _ model.DeviceSessionsPut) *fakeReply {
				if n == 1 {
					armed.Store(true)
				}
				return nil
			}
		})
		r.setDial(blockOnce(&armed, entered, returned))
		r.start()
		c := r.f.nextConn(t)
		waitChan(t, entered, "울리기 connect 가 막혔다")
		a := testAttempt(1, 100, "sess-a", "cc-a", "card-1")
		a.Lease = 2
		r.f.setAttempts(a)
		c.close()
		// 「곧」은 시간 문턱이 아니라 끝난 까닭으로 잰다: 세대가 끝나 취소되면 Canceled 이고, 세대에 안 묶였으면 connect 는 제 기한(걸음 상한
		// ringStepCap · 줄의 로컬 기한)에 DeadlineExceeded 로 끝난다. 시간으로 재면 부하에서 취소 전달이 늦은 것만으로 졌다.
		if err := waitChan(t, returned, "끊긴 뒤 막힌 connect 가 끝난다"); !errors.Is(err, context.Canceled) {
			t.Fatalf("막힌 connect 가 %v 로 끝났다, 연결 세대의 취소여야 한다", err)
		}
		waitFor(t, "다시 붙은 뒤 새 임대 보고", func() bool { return r.f.reported()[1].Lease == 2 })
		for _, rep := range r.f.reportsCopy() {
			for _, it := range rep.Body.Attempts {
				if it.Lease == 1 {
					t.Fatalf("한 바이트도 안 쓴 임대(1)를 보고했다: %+v", it)
				}
			}
		}
	})
	t.Run("write", func(t *testing.T) {
		r := newAgentRig(t)
		s := r.sock("a.sock")
		r.register("cc-a", "sess-a", s)
		r.f.setAttempts(testAttempt(1, 100, "sess-a", "cc-a", "card-1"))
		var armed atomic.Bool
		writing := make(chan struct{}, 1)
		r.f.set(func() {
			r.f.putFn = func(n int, _ model.DeviceSessionsPut) *fakeReply {
				if n == 1 {
					armed.Store(true)
				}
				return nil
			}
		})
		r.setDial(func(ctx context.Context, path string) (net.Conn, error) {
			if armed.CompareAndSwap(true, false) {
				client, server := net.Pipe() // 아무도 안 읽는다 - 쓰기가 막힌다
				t.Cleanup(func() { server.Close() })
				writing <- struct{}{}
				return client, nil
			}
			return dialUnix(ctx, path)
		})
		r.start()
		c := r.f.nextConn(t)
		waitChan(t, writing, "울리기 연결")
		time.Sleep(50 * time.Millisecond)
		c.close()
		waitFor(t, "쓰다 끊김 보고", func() bool {
			it, ok := r.f.reported()[1]
			return ok && it.Outcome == model.OutcomeUnknown && it.Why == model.WhyWriteBroken
		})
	})
}

// 카드 20장 · 시도 20: 받은 줄(실제 소켓에 쓴 글)이 20건 각각을 정확히 한 번 지목하고, 줄마다 번호 · 프로젝트 · 카드가 그 시도의 것과
// 맞는다 - 요약 줄은 「#<알림> 댓글 <p>/<카드>」(좌표를 못 실으면 「#<알림> 댓글」), 낱줄은 「댓글 <카드> (프로젝트 <p>)」(좌표를 못 실으면
// 「#<알림>」을 남긴다). 제품이 받는 대문자 · 81~100자 카드 id 는 그대로 싣는다. 보고는 시도 20 모두 delivered 다.
func TestAgentBacklog20Named(t *testing.T) {
	r := newAgentRig(t)
	s := r.sock("a.sock")
	r.register("cc-a", "sess-a", s)
	long := "card-05-" + strings.Repeat("x", 82) // 90자 - 제품은 100자까지 받는다
	cards := map[int64]string{3: "Card-03-UPPER", 5: long, 7: "bad card 07", 17: "bad card 17", 18: "CARD-18"}
	projects := map[int64]string{9: "Proj X", 19: "Proj 19"}
	byNote := map[int64]model.DeviceAttempt{}
	var as []model.DeviceAttempt
	for i := int64(1); i <= 20; i++ {
		card := fmt.Sprintf("card-%02d", i)
		if c, ok := cards[i]; ok {
			card = c
		}
		a := testAttempt(i, 500+i, "sess-a", "cc-a", card)
		if p, ok := projects[i]; ok {
			a.Project = p
		}
		if i <= 14 {
			a.AgeS = 1000 // 오래된 것 14 - 요약 몫
		}
		as = append(as, a)
		byNote[a.Notification] = a
	}
	r.f.setAttempts(as...)
	r.start()
	waitFor(t, "시도 20 의 보고", func() bool { return len(r.f.reported()) == 20 })
	for id, it := range r.f.reported() {
		if it.Outcome != model.OutcomeDelivered {
			t.Fatalf("시도 %d 의 보고 = %+v, delivered 여야 한다", id, it)
		}
	}
	heads := s.heads(t)
	if len(heads) != 6 {
		t.Fatalf("받은 줄 %d, 요약 하나 + 낱줄 다섯이어야 한다: %q", len(heads), heads)
	}
	shown := func(a model.DeviceAttempt) bool {
		return !strings.Contains(a.Item, " ") && !strings.Contains(a.Project, " ")
	}
	named := map[int64]int{}
	const plain, sumHead = "[fd 보드 알림] 보드에 변경 있음: ", "[fd 보드 알림] 기다리던 보드 알림 "
	for _, h := range heads {
		if rest, ok := strings.CutPrefix(h, sumHead); ok {
			_, items, _ := strings.Cut(rest, "건: ")
			for _, it := range strings.Split(items, ", ") {
				var n int64
				if _, err := fmt.Sscanf(it, "#%d", &n); err != nil {
					t.Fatalf("요약 항목 %q 에 #번호가 없다", it)
				}
				a, ok := byNote[n]
				if !ok {
					t.Fatalf("요약 항목 %q 의 번호가 시도에 없다", it)
				}
				want := fmt.Sprintf("#%d 댓글", n)
				if shown(a) {
					want += " " + a.Project + "/" + a.Item
				}
				if it != want {
					t.Fatalf("요약 항목 = %q, 시도 %d(프로젝트 %q · 카드 %q)의 것은 %q 여야 한다", it, a.ID, a.Project, a.Item, want)
				}
				named[n]++
			}
			continue
		}
		var a model.DeviceAttempt
		for _, c := range byNote {
			if want := plain + "댓글 " + c.Item + " (프로젝트 " + c.Project + ")"; shown(c) && h == want ||
				!shown(c) && strings.Contains(h, fmt.Sprintf("#%d", c.Notification)) {
				a = c
			}
		}
		if a.ID == 0 {
			t.Fatalf("낱줄 %q 가 어느 시도도 지목하지 않는다", h)
		}
		want := plain + "댓글 " + a.Item + " (프로젝트 " + a.Project + ")"
		switch {
		case strings.Contains(a.Item, " "):
			want = fmt.Sprintf("%s댓글 #%d (프로젝트 %s)", plain, a.Notification, a.Project)
		case !shown(a):
			want = fmt.Sprintf("%s댓글 %s #%d", plain, a.Item, a.Notification)
		}
		if h != want {
			t.Fatalf("낱줄 = %q, 시도 %d(프로젝트 %q · 카드 %q)의 것은 %q 여야 한다", h, a.ID, a.Project, a.Item, want)
		}
		named[a.Notification]++
	}
	for i := int64(1); i <= 20; i++ {
		if named[500+i] != 1 {
			t.Fatalf("시도 %d 가 받은 줄에서 %d 번 지목됐다, 한 번이어야 한다: %q", i, named[500+i], heads)
		}
	}
}
