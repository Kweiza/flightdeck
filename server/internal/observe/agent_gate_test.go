package observe

import (
	"testing"
	"time"
)

// fd agent 의 계기 둘(KindAgent · KindResync)과 넘기기 판정(JudgeHand). 겹마다 따로 - 앞 겹이 먼저 막지 않게 재료를 손으로 세운다.

var gateNow = time.Date(2026, 12, 1, 9, 0, 0, 0, time.UTC)

// gateIn 은 아무것도 막지 않는 재료다(능력 양성 · 버킷 가득).
func gateIn(k Kind) GateInput {
	return GateInput{Kind: k, Now: gateNow,
		Server: ServerState{CapKnown: true, Observations: true, CapAt: gateNow.Add(-time.Minute), Budget: Bucket{Tokens: budgetBurst, At: gateNow}}}
}

// 최근 시도: agent 갈래 10초, 훅 60초 · 동기(올림 신선) 30초 문턱은 그대로.
func TestGateAgentAttemptGap(t *testing.T) {
	for _, k := range []Kind{KindAgent, KindResync} {
		in := gateIn(k)
		in.Repo.AttemptAt = gateNow.Add(-9 * time.Second)
		if s := Gate(in); s != SkipRecentAttempt {
			t.Fatalf("%d: 9초 = %q, recent_attempt 여야 한다", k, s)
		}
		in.Repo.AttemptAt = gateNow.Add(-11 * time.Second)
		if s := Gate(in); s != "" {
			t.Fatalf("%d: 11초 = %q, 통과여야 한다", k, s)
		}
	}
	in := gateIn(KindHook)
	in.Repo.AttemptAt = gateNow.Add(-59 * time.Second)
	if s := Gate(in); s != SkipRecentAttempt {
		t.Fatalf("훅 59초 = %q", s)
	}
	in = gateIn(KindSync)
	in.Repo.SentAt = gateNow.Add(-29 * time.Second)
	if s := Gate(in); s != SkipFresh {
		t.Fatalf("동기 29초 = %q", s)
	}
}

// 다시 붙음이 푸는 것은 허용 목록 둘(미도달 · 결과 모름)뿐이다. 음성 능력은 RecheckCap 일 때만 넘는다.
func TestGateResyncLiftsOnlyReachBackoffs(t *testing.T) {
	future := gateNow.Add(time.Minute)
	in := gateIn(KindResync)
	in.Server.Unreach = Retry{Until: future, Step: retryFirst, Why: OutUnreachable}
	if s := Gate(in); s != "" {
		t.Fatalf("미도달 중 다시 붙음 = %q, 통과여야 한다", s)
	}
	ag := in
	ag.Kind = KindAgent
	if s := Gate(ag); s != SkipUnreachable {
		t.Fatalf("미도달 중 agent = %q, unreachable 이어야 한다", s)
	}
	in = gateIn(KindResync)
	in.Repo.Retry = Retry{Until: future, Step: retryFirst, Why: OutResultLost}
	if s := Gate(in); s != "" {
		t.Fatalf("결과 모름 물러섬 중 다시 붙음 = %q, 통과여야 한다", s)
	}
	for _, why := range []string{OutPathCollision, string(SkipCollectFailed), ResBug, OutBug} {
		in := gateIn(KindResync)
		in.Repo.Retry = Retry{Until: future, Step: retryFirst, Why: why}
		if s := Gate(in); s != SkipRetry {
			t.Fatalf("%s 물러섬 중 다시 붙음 = %q, retry_backoff 여야 한다", why, s)
		}
	}
	checks := []struct {
		name string
		mut  func(*GateInput)
		want Skip
	}{
		{"서버 물러섬", func(in *GateInput) { in.Server.BackoffUntil = future }, SkipBackoff},
		{"자격 물러섬", func(in *GateInput) { in.Server.Cred = CredBack{CredFP: in.Repo.CredFP, Until: future} }, SkipCredBackoff},
		{"없는 프로젝트", func(in *GateInput) { in.Repo.NoProjectUntil = future }, SkipNoProject},
	}
	for _, c := range checks {
		in := gateIn(KindResync)
		in.RecheckCap = true
		c.mut(&in)
		if s := Gate(in); s != c.want {
			t.Fatalf("%s: 다시 붙음 = %q, %q 여야 한다", c.name, s, c.want)
		}
		if lift := BackoffLift(in); !lift.Equal(future) {
			t.Fatalf("%s: 풀리는 시각 %v", c.name, lift)
		}
	}
	in = gateIn(KindResync)
	in.Server.Observations = false
	if s := Gate(in); s != SkipNoCapability {
		t.Fatalf("음성 기억 · 재확인 없음 = %q", s)
	}
	in.RecheckCap = true
	if s := Gate(in); s != "" {
		t.Fatalf("음성 기억 · 재확인 = %q, 통과여야 한다", s)
	}
}

// 버킷 양보: 남은 3 이면 agent 갈래는 budget, 동기 · 사람은 통과.
func TestGateAgentYieldsTheBucket(t *testing.T) {
	for k, want := range map[Kind]Skip{KindAgent: SkipBudget, KindResync: SkipBudget, KindHook: SkipBudget, KindSync: "", KindManual: ""} {
		in := gateIn(k)
		in.Server.Budget = Bucket{Tokens: 3, At: gateNow}
		got := Gate(in)
		if got != want {
			t.Fatalf("%d: 남은 3 = %q, %q 여야 한다", k, got, want)
		}
	}
}

// git 입장: 45 에서 agent 갈래는 git_budget, 동기는 통과, 60 이면 동기도.
func TestGateAgentGitFloor(t *testing.T) {
	for _, c := range []struct {
		k    Kind
		last int64
		want Skip
	}{
		{KindAgent, 44, ""}, {KindAgent, 45, SkipGitBudget}, {KindResync, 45, SkipGitBudget},
		{KindSync, 45, ""}, {KindSync, 60, SkipGitBudget}, {KindHook, 59, ""},
	} {
		in := gateIn(c.k)
		in.GitLast = c.last
		if s := Gate(in); s != c.want {
			t.Fatalf("%d git %d = %q, %q 여야 한다", c.k, c.last, s, c.want)
		}
	}
}

// 넘기기 판정: 살아 있는 serving 이 이 저장소를 맡았으면 깨움, pending 은 저장소와 무관하게 깨움(점유가 정해지기 전 진 폴더가 될 수 있다),
// elsewhere 는 저장소와 무관하게 아무것도 안 함, stuck · off · 그 밖은 자식.
func TestJudgeHand(t *testing.T) {
	tg := testTarget()
	mk := func(st BeatState, age time.Duration, repos ...string) AgentBeat {
		return AgentBeat{Schema: BeatSchema, Dest: tg.Dest, Server: tg.ServerName, State: st, At: gateNow.Add(-age), Repos: repos}
	}
	mine := RepoKey(tg.CommonDir)
	cases := []struct {
		name string
		b    AgentBeat
		ok   bool
		want HandVerdict
	}{
		{"맥박 없음", AgentBeat{}, false, HandChild},
		{"serving · 맡음", mk(BeatServing, time.Second, mine), true, HandWake},
		{"serving · 안 맡음", mk(BeatServing, time.Second, RepoKey("/other/.git")), true, HandChild},
		{"pending · 맡음", mk(BeatPending, time.Second, mine), true, HandWake},
		{"pending · 대상 0 개", mk(BeatPending, time.Second), true, HandWake},
		{"pending · 안 맡음", mk(BeatPending, time.Second, RepoKey("/other/.git")), true, HandWake},
		{"stuck · 맡음", mk(BeatStuck, time.Second, mine), true, HandChild},
		{"off", mk(BeatOff, time.Second), true, HandChild},
		{"16초 pending", mk(BeatPending, 16*time.Second), true, HandChild},
		{"elsewhere · 저장소 무관", mk(BeatElsewhere, time.Second), true, HandNone},
		{"14초", mk(BeatServing, 14*time.Second, mine), true, HandWake},
		{"16초", mk(BeatServing, 16*time.Second, mine), true, HandChild},
		{"16초 elsewhere", mk(BeatElsewhere, 16*time.Second), true, HandChild},
		{"미래", mk(BeatServing, -time.Second, mine), true, HandChild},
		{"서버 이름 다름", func() AgentBeat { b := mk(BeatServing, time.Second, mine); b.Server = "other"; return b }(), true, HandChild},
		{"목적지 다름", func() AgentBeat { b := mk(BeatServing, time.Second, mine); b.Dest = "https://x.test"; return b }(), true, HandChild},
		{"schema 2", func() AgentBeat { b := mk(BeatServing, time.Second, mine); b.Schema = 2; return b }(), true, HandChild},
		{"모르는 상태", mk("busy", time.Second, mine), true, HandChild},
	}
	for _, c := range cases {
		if got := JudgeHand(c.b, c.ok, tg, gateNow); got != c.want {
			t.Fatalf("%s: %d, %d 여야 한다", c.name, got, c.want)
		}
	}
}

// 깨움 파일 이름은 목적지 머리 + 저장소 열쇠이고, 다른 목적지 · 꼴의 이름은 열쇠로 읽지 않는다.
func TestWakeNames(t *testing.T) {
	tg := testTarget()
	k := RepoKey(tg.CommonDir)
	if got, ok := WakeKey(tg.Dest, WakeName(tg.Dest, k)); !ok || got != k {
		t.Fatalf("왕복 %q %v", got, ok)
	}
	for _, n := range []string{WakeName("https://x.test", k), WakePrefix(tg.Dest) + "zz.json", WakePrefix(tg.Dest) + k + ".tmp",
		"." + WakeName(tg.Dest, k) + ".tmp-1"} {
		if _, ok := WakeKey(tg.Dest, n); ok {
			t.Fatalf("%q 를 열쇠로 읽었다", n)
		}
	}
}

// Once: 다시 붙음의 RecheckCap 은 음성 기억에서도 healthz 를 한 번 다시 잰다. agent 계기(재확인 없음)는 음성 기억에서 healthz 0.
func TestOnceRecheckCap(t *testing.T) {
	o, _, s, c := newObs(t)
	turnOn(t, o.Root)
	s.cap = Capability{Observations: false}
	if r := once(o, Options{Kind: KindAgent}); r.Skip != SkipNoCapability || s.capCalls != 1 {
		t.Fatalf("첫 관측 %+v healthz %d", r, s.capCalls)
	}
	if r := once(o, Options{Kind: KindAgent}); r.Skip != SkipNoCapability || s.capCalls != 1 {
		t.Fatalf("agent 는 음성 기억을 믿는다 %+v healthz %d", r, s.capCalls)
	}
	if r := once(o, Options{Kind: KindResync}); r.Skip != SkipNoCapability || s.capCalls != 1 {
		t.Fatalf("재확인 없는 다시 붙음 %+v healthz %d", r, s.capCalls)
	}
	s.cap = Capability{Observations: true}
	c.step(11*time.Second, 11*time.Second) // agent 갈래의 최근 시도 10초 겹을 비운다
	if r := once(o, Options{Kind: KindResync, RecheckCap: true}); !r.Sent() || s.capCalls != 2 || !r.Healthz {
		t.Fatalf("재확인 다시 붙음 %+v healthz %d", r, s.capCalls)
	}
	c.step(11*time.Second, 11*time.Second)
	if r := once(o, Options{Kind: KindAgent}); !r.Sent() || r.Healthz || s.capCalls != 2 {
		t.Fatalf("능력 기억이 신선하면 healthz 0 이고 Healthz 칸도 거짓 %+v healthz %d", r, s.capCalls)
	}
}

// E1 송신 경계: Recheck 는 healthz 직전과 PUT 직전에 한 번씩 불린다. healthz 직전에 막히면 healthz · PUT 0(시도 아님), PUT 직전에 막히면
// healthz 는 갔어도 PUT 0 이고 사유는 Recheck 가 낸 것이다. 막지 않으면 두 번 불리고 올린다.
func TestOnceRecheckAtSendBoundaries(t *testing.T) {
	for _, c := range []struct {
		name       string
		failAt     int // 몇 번째 부름에서 막나(0 = 안 막음)
		calls, hz  int
		puts       int
		wantSkip   Skip
		wantRecord bool // 시도 기록(AttemptAt)이 남는가
	}{
		{"안 막음", 0, 2, 1, 1, "", true},
		{"healthz 직전", 1, 1, 0, 0, SkipTargetChanged, false},
		{"PUT 직전", 2, 2, 1, 0, SkipTargetChanged, true},
	} {
		t.Run(c.name, func(t *testing.T) {
			o, _, s, _ := newObs(t)
			turnOn(t, o.Root)
			s.cap = Capability{Observations: true}
			n := 0
			r := once(o, Options{Kind: KindAgent, Recheck: func() Skip {
				n++
				if n == c.failAt {
					return SkipTargetChanged
				}
				return ""
			}})
			if n != c.calls || s.capCalls != c.hz || s.puts() != c.puts || r.Skip != c.wantSkip {
				t.Fatalf("부름 %d healthz %d PUT %d 결과 %+v", n, s.capCalls, s.puts(), r)
			}
			if got := !LoadRepoState(o.Root, testTarget()).AttemptAt.IsZero(); got != c.wantRecord {
				t.Fatalf("시도 기록 %v, %v 여야 한다", got, c.wantRecord)
			}
		})
	}
}
