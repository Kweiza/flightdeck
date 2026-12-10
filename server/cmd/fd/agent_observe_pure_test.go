//go:build unix

package main

import (
	"strings"
	"testing"
	"time"

	"github.com/kweiza/flightdeck/internal/lang"
	"github.com/kweiza/flightdeck/internal/model"
	"github.com/kweiza/flightdeck/internal/observe"
)

// fd agent 관측 루프의 순수 조각: 다음 시도 가능 시각 · 사건 지우기 · 맥박 고르기 · 보이는 줄.

var pureMono = time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
var pureWall = time.Date(2026, 12, 1, 9, 0, 0, 0, time.UTC)

// 시도 조건 표: 기대값은 표에 고정한다(시험 대상 함수에서 가져오지 않는다).
func TestObsNextTable(t *testing.T) {
	const retry = 5 * time.Second
	after := observe.GateInput{Kind: observe.KindAgent, Now: pureWall}
	recent := after
	recent.Repo.AttemptAt = pureWall.Add(-9 * time.Second)
	back := after
	back.Server.BackoffUntil = pureWall.Add(2 * time.Minute)
	un := after
	un.Server.Unreach = observe.Retry{Until: pureWall.Add(45 * time.Second)}
	for _, c := range []struct {
		name     string
		r        observe.Result
		after    observe.GateInput
		hasAfter bool
		floor    time.Duration // 0 = 하한 없음
		lift     bool
		due, off bool
	}{
		{"recent_attempt 는 마지막 시도 + 10초", observe.Result{Skip: observe.SkipRecentAttempt}, recent, true, time.Second, false, false, false},
		{"busy", observe.Result{Skip: observe.SkipBusy}, after, true, 5 * time.Second, false, false, false},
		{"budget", observe.Result{Skip: observe.SkipBudget}, after, true, 5 * time.Second, false, false, false},
		{"git_budget", observe.Result{Skip: observe.SkipGitBudget}, after, true, 5 * time.Second, false, false, false},
		{"deadline", observe.Result{Skip: observe.SkipDeadline}, after, true, 5 * time.Second, false, false, false},
		{"서버 물러섬은 그 끝까지(풀 수 없음)", observe.Result{Outcome: observe.OutBackoff}, back, true, 2 * time.Minute, true, false, true},
		{"미도달은 그 끝까지", observe.Result{Outcome: observe.OutUnreachable}, un, true, 45 * time.Second, true, false, true},
		{"다른 서버 항목", observe.Result{Skip: skipNotThisAgent}, after, false, 0, false, true, true},
		{"같은 좌표 주장", observe.Result{Skip: observe.SkipClaimedTwice}, after, true, 0, false, true, false},
		{"버림", observe.Result{Outcome: observe.ResDiscarded}, after, true, 0, false, true, false},
		{"대상 바뀜", observe.Result{Skip: observe.SkipTargetChanged}, after, true, 0, false, true, false},
	} {
		nx := obsNext(c.r, c.after, c.hasAfter, pureMono, retry)
		wantFloor := time.Time{}
		if c.floor > 0 {
			wantFloor = pureMono.Add(c.floor)
		}
		if !nx.floor.Equal(wantFloor) || nx.lift != c.lift || nx.due != c.due || nx.off != c.off {
			t.Fatalf("%s: %+v (하한 %v)", c.name, nx, nx.floor.Sub(pureMono))
		}
	}
}

// 사건은 올림으로만 지우고, 시도 직전 붙잡은 값까지만 지운다 - 시도 중 온 깨움 · 세대는 남는다. 건너뜀은 사건을 지우지 않는다. 주기는 고를
// 때의 주기로 다시 잰다(유휴 5분에 올렸어도 활동 30초가 되면 30초 뒤). 새 사건은 주기 기준만 지우고 재시도 하한은 못 지운다.
func TestObsSlotSettleKeepsLateEvents(t *testing.T) {
	const period = 30 * time.Second
	w1 := pureWall
	sl := &obsSlot{freshGen: 1, reachGen: 3, wakeNow: w1}
	tr := sl.capture()
	sl.wakeNow, sl.reachGen = w1.Add(time.Second), 4 // 시도 중 새 깨움 · 새 연결 세대
	sl.settle(tr, pureMono)
	if sl.doneFresh != 1 || sl.doneReach != 3 || !sl.wakeSeen.Equal(w1) {
		t.Fatalf("붙잡은 값만 지워야 한다: %+v", sl)
	}
	sl.nudge() // 시도 뒤 관측 루프가 늦은 사건을 보고 주기 기준을 지운다
	if ev := sl.event(pureMono.Add(time.Second), period); ev != evReach {
		t.Fatalf("남은 세대 사건 %d", ev)
	}
	sl.doneReach = 4
	if ev := sl.event(pureMono.Add(time.Second), period); ev != evWake {
		t.Fatalf("남은 깨움 사건 %d", ev)
	}
	idle := &obsSlot{dueBase: pureMono}
	if ev := idle.event(pureMono.Add(period-time.Millisecond), period); ev != evNone {
		t.Fatalf("주기 전 %d", ev)
	}
	if ev := idle.event(pureMono.Add(period), period); ev != evTick {
		t.Fatalf("주기 %d", ev)
	}
	if ev := idle.event(pureMono.Add(31*time.Second), 5*time.Minute); ev != evNone {
		t.Fatalf("유휴 주기 안 %d", ev)
	}
	if ev := idle.event(pureMono.Add(31*time.Second), period); ev != evTick {
		t.Fatalf("유휴에서 활동으로 바뀌면 활동 주기로 다시 잰다 %d", ev)
	}
	floored := &obsSlot{dueBase: pureMono, retryFloor: pureMono.Add(5 * time.Second), wakeNow: w1}
	floored.nudge()
	if !floored.retryFloor.Equal(pureMono.Add(5*time.Second)) || !floored.dueBase.IsZero() {
		t.Fatalf("새 사건은 주기 기준만 지운다: %+v", floored)
	}
}

func TestBeatFor(t *testing.T) {
	const fresh = 20 * time.Second
	for _, c := range []struct {
		state  string
		on     bool
		own    ownState
		stuck  bool
		age    time.Duration
		st     observe.BeatState
		write  bool
		remove bool
	}{
		{obsStEnvOverride, true, ownHeld, false, 0, "", false, true},
		{obsStPlatform, true, ownHeld, false, 0, "", false, true},
		{obsStRelayFailed, true, ownHeld, false, 0, "", false, true},
		{obsStStopped, true, ownElsewhere, false, 0, "", false, true},
		{obsStOff, false, ownHeld, false, 0, observe.BeatOff, true, false},
		{obsStOff, false, ownElsewhere, false, 0, observe.BeatElsewhere, true, false},
		{obsStNoTargets, true, ownElsewhere, false, time.Hour, observe.BeatElsewhere, true, false},
		{obsStNoTargets, true, ownPending, false, time.Hour, observe.BeatPending, true, false},
		{obsStPending, true, ownPending, false, time.Hour, observe.BeatPending, true, false},
		{obsStStuck, true, ownPending, true, time.Hour, observe.BeatStuck, true, false},
		{obsStServing, true, ownHeld, false, fresh, observe.BeatServing, true, false},
		{obsStNoTargets, true, ownHeld, false, 0, observe.BeatServing, true, false},
		{obsStServing, true, ownHeld, false, fresh + time.Millisecond, "", false, false},
	} {
		st, w, r := beatFor(c.state, c.on, c.own, c.stuck, c.age, fresh)
		if st != c.st || w != c.write || r != c.remove {
			t.Fatalf("%+v → %q %v %v", c, st, w, r)
		}
	}
}

// 보이는 줄: agentObsLine 의 갈래 전부 · 옛 판(nil), doctor(셸 값과 agent 맥박의 실효 상태가 다를 때 포함), --status.
func TestObsVisibleLines(t *testing.T) {
	now := pureWall
	// 모든 보이는 줄은 FD_LANG=en 에서 한글이 남지 않는다(표 internal/lang/catalog.go).
	english := func(where, got string) {
		t.Helper()
		if en := lang.English.Text(got); lang.HasHangul(en) {
			t.Errorf("%s: 영어 출력에 한글이 남았다 %q", where, en)
		}
	}
	last := now.Add(-12 * time.Second).UTC().Format(model.StampLayout)
	for _, c := range []struct {
		o    *agentObsLive
		want string
	}{
		{nil, "이 agent 판은 관측을 안 한다"},
		{&agentObsLive{State: obsStServing, Targets: 3, Active: 1, LastAt: last, LastTrig: "agent:tick", Deferred: 4,
			WaitSince: now.Add(-95 * time.Second).UTC().Format(model.StampLayout)},
			"관측: 맡음 · 대상 3(활동 1) · 마지막 올림 12s 전(agent:tick) · 미룸 4 · 최장 대기 1m35s"},
		{&agentObsLive{State: obsStServing}, " · 미룸 0 · 기다리는 저장소 없음"},
		{&agentObsLive{State: obsStStuck}, "관측: 점유를 확인 못 함"},
		{&agentObsLive{State: obsStRelayFailed}, "넘기기 폴더(agent/relay)를 못 열었다"},
		{&agentObsLive{State: obsStPending}, "관측: 점유 확인 중"},
		{&agentObsLive{State: obsStElsewhere}, "다른 fd agent 가 이 기기를 쥐었다"},
		{&agentObsLive{State: obsStOff}, "관측: 꺼짐 - fd observe --on"},
		{&agentObsLive{State: obsStEnvOverride}, "FD_URL · FD_TOKEN 덮어쓰기"},
		{&agentObsLive{State: obsStPlatform}, "linux · darwin 만"},
		{&agentObsLive{State: obsStNoTargets}, "관측: 대상 없음"},
		{&agentObsLive{State: obsStStopped}, "관측: 멈춤"},
		{&agentObsLive{State: obsStServing, NotThis: 2}, "다른 서버 항목으로 묶인 저장소를 건너뜀 2회(10분)"},
		{&agentObsLive{State: obsStServing, LastWhy: "retry_backoff"}, " · 마지막 결과 retry_backoff"},
		{&agentObsLive{}, "관측: 시작 중"},
	} {
		got := agentObsLine(c.o, now)
		if !strings.Contains(got, c.want) {
			t.Fatalf("%+v → %q, %q 를 담아야 한다", c.o, got, c.want)
		}
		english("agent status", got)
	}
	beat := func(st observe.BeatState, age time.Duration) observe.AgentBeat {
		return observe.AgentBeat{Schema: observe.BeatSchema, Dest: "https://d.test", Server: "s", State: st, At: now.Add(-age),
			Repos: []string{"a", "b"}, On: st != observe.BeatOff, OnBy: observe.AutoByFile}
	}
	offEnv := beat(observe.BeatOff, time.Second)
	offEnv.OnBy = observe.AutoByEnv
	onEnv := beat(observe.BeatServing, time.Second)
	onEnv.OnBy = observe.AutoByEnv
	file, env := observe.AutoByFile, observe.AutoByEnv
	for _, c := range []struct {
		on    bool
		by    string
		plat  bool
		beats []observe.AgentBeat
		want  []string
	}{
		{true, file, false, nil, []string{"자동 관측: 이 플랫폼은 없다"}},
		{false, file, true, nil, []string{"자동 관측: 꺼짐(켜려면 fd observe --on)"}},
		{true, file, true, []observe.AgentBeat{beat(observe.BeatServing, time.Second)}, []string{"자동 관측: 켜짐 · fd agent 가 서버 1 개를 맡음"}},
		{true, file, true, []observe.AgentBeat{beat(observe.BeatElsewhere, time.Second)}, []string{"! 자동 관측: 켜짐 · fd agent 가 다른 실행에 밀림"}},
		{true, file, true, []observe.AgentBeat{beat(observe.BeatPending, time.Second)}, []string{"자동 관측: 켜짐 · fd agent 가 점유 확인 중"}},
		{true, file, true, []observe.AgentBeat{beat(observe.BeatStuck, time.Second)}, []string{"! 자동 관측: 켜짐 · fd agent 가 점유를 확인 못 함"}},
		{true, file, true, []observe.AgentBeat{beat(observe.BeatServing, time.Minute)}, []string{"! 자동 관측: 켜짐 · fd agent 가 안 맡음"}},
		// 셸 FD_OBSERVE=0 · agent 는 켜기 파일로 맡음 - 「꺼짐」이라고 하지 않고 agent 의 실효 상태와 차이를 말한다.
		{false, env, true, []observe.AgentBeat{beat(observe.BeatServing, time.Second)},
			[]string{"자동 관측: 켜짐 · fd agent 가 서버 1 개를 맡음", "! 이 셸의 FD_OBSERVE=0 은 fd agent 에 안 닿는다 - agent 의 자동 관측을 끄려면 fd observe --off"}},
		{true, env, true, []observe.AgentBeat{beat(observe.BeatOff, time.Second)},
			[]string{"자동 관측: fd agent 는 꺼짐(켜려면 fd observe --on)", "! 이 셸의 FD_OBSERVE=1 은 fd agent 에 안 닿는다"}},
		{true, file, true, []observe.AgentBeat{offEnv},
			[]string{"자동 관측: fd agent 는 꺼짐(agent 환경의 FD_OBSERVE=0)", "! fd agent 환경의 FD_OBSERVE 가 켜기 파일을 이긴다"}},
		{false, file, true, []observe.AgentBeat{onEnv}, []string{"자동 관측: 켜짐 · fd agent 가 서버 1 개를 맡음", "! fd agent 환경의 FD_OBSERVE 가 켜기 파일을 이긴다"}},
		{true, file, true, []observe.AgentBeat{onEnv}, []string{"자동 관측: 켜짐 · fd agent 가 서버 1 개를 맡음"}},
	} {
		got := obsDoctorLines(c.on, c.by, c.plat, c.beats, now)
		if len(got) != len(c.want) {
			t.Fatalf("doctor %+v → %q", c, got)
		}
		for i := range got {
			if !strings.Contains(got[i], c.want[i]) {
				t.Fatalf("doctor %+v → %q", c, got)
			}
			english("doctor", got[i])
		}
	}
	for _, c := range []struct {
		b    observe.AgentBeat
		ok   bool
		want string
	}{
		{beat(observe.BeatServing, 5*time.Second), true, "fd agent: 맡음(5s 전 · 저장소 2)"},
		{beat(observe.BeatPending, time.Second), true, "fd agent: 점유 확인 중"},
		{beat(observe.BeatStuck, time.Second), true, "fd agent: 점유를 확인 못 함(훅 자식이 대신 돈다)"},
		{beat(observe.BeatOff, time.Second), true, "fd agent: 자동 관측 꺼짐"},
		{beat(observe.BeatElsewhere, time.Second), true, "fd agent: 밀림"},
		{beat(observe.BeatServing, time.Minute), true, "fd agent: 없음"},
		{observe.AgentBeat{}, false, "fd agent: 없음"},
	} {
		got := obsStatusAgentLine(c.b, c.ok, "https://d.test", "s", now)
		if got != c.want {
			t.Fatalf("--status %+v → %q, %q 여야 한다", c.b.State, got, c.want)
		}
		english("observe --status", got)
	}
}

// writer 스냅숏은 관측 모습을 값으로 복사한다 - 뜬 뒤 s.obsLive 를 바꿔도 저장된 값은 그대로다.
func TestObsLiveSnapshotIsACopy(t *testing.T) {
	r := newAgentRig(t)
	runner := &agentRunner{get: envOf(r.env), home: r.home, root: r.root, dir: r.stateH(), log: quietLogger(), k: r.k}
	s := newServerAgent(runner, serverSpec{Name: agentTestServer, Origin: "o"}, func() {})
	s.obsLive = agentObsLive{State: obsStServing, Targets: 1}
	done := make(chan struct{})
	go func() { defer close(done); s.writer() }()
	if err := s.persist(true); err != nil {
		t.Fatal(err)
	}
	s.mu.Lock()
	s.obsLive.Targets = 9
	s.mu.Unlock()
	close(s.saveCh)
	<-done
	if o := r.state().Live.Obs; o == nil || o.Targets != 1 || o.State != obsStServing {
		t.Fatalf("저장된 관측 모습 %+v", o)
	}
}
