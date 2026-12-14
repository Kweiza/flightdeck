package observe

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/kweiza/flightdeck/internal/gitreader"
)

// 「최근 시도」 · 물러섬 · git 예산은 잠금 안 상태 하나(Gate)로 잰다. 시험은 겹마다 따로 - 앞 겹이 먼저 막지 않게 상태를 손으로 세운다.

// 훅: 저장소의 마지막 **시도**(실패도) 뒤 60초 안이면 잠금 안에서 건너뛴다(git 0). 61초 뒤에는 돈다.
func TestHookWaitsAMinuteAfterAnyAttempt(t *testing.T) {
	o, g, s, c := newObs(t)
	turnOn(t, o.Root)
	g.wtErr = errors.New("git 이 깨졌다")
	if r := once(o, Options{}); r.Skip != SkipCollectFailed {
		t.Fatalf("실패한 시도 %+v", r)
	}
	g.wtErr = nil
	putState(t, o, func(rs *RepoState) { rs.Retry = Retry{} }) // 다시 시도 물러섬 겹을 비운다 - 최근 시도 겹만 잰다
	c.step(59*time.Second, 59*time.Second)
	before := g.Execs()
	if r := once(o, Options{Kind: KindHook}); r.Skip != SkipRecentAttempt || g.Execs() != before {
		t.Fatalf("60초 안 훅 %+v (git %d)", r, g.Execs()-before)
	}
	c.step(2*time.Second, 2*time.Second)
	if r := once(o, Options{Kind: KindHook}); !r.Sent() || s.puts() != 1 {
		t.Fatalf("61초 뒤 훅 %+v", r)
	}
}

// 요청 전 동기: 다른 프로세스가 30초 안에 올렸으면(상태 파일 기준) git · PUT 0. 31초 뒤에는 돈다.
func TestSyncSkipsWhenFreshAcrossProcesses(t *testing.T) {
	o, g, s, c := newObs(t)
	turnOn(t, o.Root)
	if r := once(o, Options{}); !r.Sent() {
		t.Fatal(r)
	}
	o2 := &Observer{Root: o.Root, Clock: c, Git: o.Git, Sender: s, InRepo: o.InRepo} // 다른 프로세스 - 메모리 공유 없음
	c.step(29*time.Second, 29*time.Second)
	before := g.Execs()
	if r := o2.Once(context.Background(), testTarget(), "cmd:pick", Options{Kind: KindSync}); r.Skip != SkipFresh || g.Execs() != before ||
		s.puts() != 1 {
		t.Fatalf("30초 안 동기 %+v", r)
	}
	c.step(2*time.Second, 2*time.Second)
	if r := o2.Once(context.Background(), testTarget(), "cmd:pick", Options{Kind: KindSync}); !r.Sent() {
		t.Fatalf("31초 뒤 동기 %+v", r)
	}
}

// 미도달은 목적지의 지수 물러섬(30초 → 60초 …): 그 안의 자동 관측은 건너뛰고, 사람 관측은 넘는다.
func TestUnreachableBacksOffExponentially(t *testing.T) {
	o, _, s, c := newObs(t)
	turnOn(t, o.Root)
	s.capErr = errors.New("닿지 않는다")
	if r := once(o, Options{}); r.Outcome != OutUnreachable {
		t.Fatal(r)
	}
	c.step(29*time.Second, 29*time.Second)
	if r := once(o, Options{Kind: KindSync}); r.Skip != SkipUnreachable {
		t.Fatalf("30초 안 %+v", r)
	}
	calls := s.capCalls
	if r := once(o, Options{}); r.Outcome != OutUnreachable || s.capCalls != calls+1 {
		t.Fatalf("사람 관측은 물러섬을 넘는다 %+v", r)
	}
	c.step(59*time.Second, 59*time.Second)
	if r := once(o, Options{Kind: KindSync}); r.Skip != SkipUnreachable {
		t.Fatalf("둘째 물러섬(60초) 안 %+v", r)
	}
	c.step(2*time.Second, 2*time.Second)
	s.capErr = nil
	if r := once(o, Options{Kind: KindSync}); !r.Sent() {
		t.Fatalf("물러섬 뒤 %+v", r)
	}
	if sv := loadServer(o.Root, testTarget()); !sv.Unreach.Until.IsZero() {
		t.Fatalf("닿은 뒤에도 미도달 물러섬 %+v", sv.Unreach)
	}
}

// 결과 모름 · 채집 실패는 이 저장소의 다시 시도 물러섬이다(자동만).
func TestResultUnknownAndCollectFailureBackOff(t *testing.T) {
	for name, set := range map[string]func(*fakeGit, *fakeSender){
		"결과 모름": func(_ *fakeGit, s *fakeSender) {
			s.reply = func([]byte) Reply { return Reply{Err: errors.New("끊김")} }
		},
		"채집 실패": func(g *fakeGit, _ *fakeSender) { g.wtErr = errors.New("x") },
	} {
		o, g, s, c := newObs(t)
		turnOn(t, o.Root)
		set(g, s)
		once(o, Options{})
		g.wtErr, s.reply = nil, nil
		c.step(10*time.Second, 10*time.Second)
		before := g.Execs()
		if r := once(o, Options{Kind: KindSync}); r.Skip != SkipRetry || g.Execs() != before {
			t.Fatalf("%s: 물러섬 안 %+v", name, r)
		}
		if rs := LoadRepoState(o.Root, testTarget()); rs.Retry.Step != retryFirst {
			t.Fatalf("%s: 물러섬 %+v", name, rs.Retry)
		}
	}
}

// git 예산: 기기 전체의 지난 1분 git 이 60 이상이면 자동은 git 0 으로 건너뛰고, 사람은 돈다. PUT 없이 끝난 채집도 장부에 든다.
func TestGitBudgetCountsUnsentCollects(t *testing.T) {
	o, g, s, c := newObs(t)
	turnOn(t, o.Root)
	g.wtErr = errors.New("x")
	r := once(o, Options{})
	if r.Skip != SkipCollectFailed || r.GitExecs == 0 {
		t.Fatal(r)
	}
	if n := LoadGitLedger(o.Root).LastMinute(c.Now().Wall); n != r.GitExecs {
		t.Fatalf("PUT 없는 채집의 git %d 가 장부에 %d", r.GitExecs, n)
	}
	g.wtErr = nil
	if err := addGitExecs(o.Root, c.Now().Wall, GitPerMinute); err != nil {
		t.Fatal(err)
	}
	putState(t, o, func(rs *RepoState) { rs.Retry = Retry{} })
	before := g.Execs()
	if r := once(o, Options{Kind: KindSync}); r.Skip != SkipGitBudget || g.Execs() != before {
		t.Fatalf("예산 넘은 자동 %+v", r)
	}
	if r := once(o, Options{}); !r.Sent() || s.puts() != 1 {
		t.Fatalf("사람은 예산과 무관 %+v", r)
	}
	c.step(61*time.Second, 61*time.Second)
	if r := once(o, Options{Kind: KindSync}); !r.Sent() {
		t.Fatalf("1분 뒤 %+v", r)
	}
}

// 모든 반환이 잠금 안에서 기록된다: 결함 · 버림 · 채집 실패 · 로컬 실패도 Last 에 결과 · 사유 · git 수가, 시도 없는 건너뜀은
// LastSkip 에만 남는다(마지막 시도 기록을 덮지 않는다).
func TestEveryReturnIsRecorded(t *testing.T) {
	o, g, s, c := newObs(t)
	tg := testTarget()
	g.wts = []gitreader.Worktree{{Path: "relative/path", HEAD: sha(1)}} // 인코딩이 보낼 수 없는 경로 - 건너뜀(시도)
	if r := once(o, Options{}); r.Skip != SkipWorktreePath {
		t.Fatal(r)
	}
	if l := LoadRepoState(o.Root, tg).Last; l == nil || l.Skip != string(SkipWorktreePath) || l.GitExecs == 0 {
		t.Fatalf("건너뜀 시도 기록 %+v", l)
	}
	g.wts = newFakeGit().wts
	o.afterSeq = func() { c.step(time.Hour, time.Hour) }
	if r := once(o, Options{}); r.Outcome != ResDiscarded {
		t.Fatal(r)
	}
	o.afterSeq = nil
	if l := LoadRepoState(o.Root, tg).Last; l == nil || l.Outcome != ResDiscarded || l.Reason != DiscardTooOld || l.GitExecs == 0 {
		t.Fatalf("버림 기록 %+v", l)
	}
	o.WriteFile = func(p string, b []byte) error {
		if filepath.Ext(p) == seqSuffix {
			return errors.New("disk full")
		}
		return os.WriteFile(p, b, 0o600)
	}
	if r := once(o, Options{}); r.Outcome != ResLocal {
		t.Fatal(r)
	}
	o.WriteFile = nil
	if l := LoadRepoState(o.Root, tg).Last; l == nil || l.Outcome != ResLocal || l.Reason != "seq_write_failed" {
		t.Fatalf("로컬 실패 기록 %+v", l)
	}
	s.reply = func([]byte) Reply { return errReply(400, "obs_bad_field", true) }
	if r := once(o, Options{}); r.Outcome != OutBug {
		t.Fatal(r)
	}
	last := LoadRepoState(o.Root, tg)
	if last.Last == nil || last.Last.Outcome != OutBug || last.Last.Code != "obs_bad_field" || last.Retry.Step != retryFirst {
		t.Fatalf("400 결함 기록 %+v", last)
	}
	turnOn(t, o.Root)
	if r := once(o, Options{Kind: KindHook}); r.Skip != SkipRetry {
		t.Fatal(r)
	}
	rs := LoadRepoState(o.Root, tg)
	if rs.LastSkip == nil || rs.LastSkip.Skip != string(SkipRetry) || rs.Last.Outcome != OutBug || len(rs.History) != 4 {
		t.Fatalf("건너뜀이 시도 기록을 덮었다 %+v", rs)
	}
}

// 끄기 재확인 ①: 잠금을 기다리는 사이 꺼지면 잠금을 잡은 뒤 git · PUT · 상태 쓰기 0 이다.
func TestOffWhileWaitingForTheLock(t *testing.T) {
	o, g, s, _ := newObs(t)
	turnOn(t, o.Root)
	paused, resume := make(chan struct{}), make(chan struct{})
	o.afterLock = func() { o.afterLock = nil; close(paused); <-resume }
	done := make(chan struct{})
	go func() { once(o, Options{DryRun: true}); close(done) }() // 마른 실행은 상태를 안 남긴다 - 다른 겹이 B 를 막지 않게
	waitOrFail(t, paused, done, "A 가 잠금에 들지 않았다")
	bres := make(chan Result)
	go func() { bres <- once(o, Options{Kind: KindSync, LockWait: 10 * time.Second}) }()
	time.Sleep(50 * time.Millisecond)
	if err := os.Remove(OnPath(o.Root)); err != nil {
		t.Fatal(err)
	}
	close(resume)
	<-done
	before := g.Execs()
	select {
	case r := <-bres:
		if r.Skip != SkipOff || s.puts() != 0 || g.Execs() != before {
			t.Fatalf("B %+v put %d git %d", r, s.puts(), g.Execs()-before)
		}
	case <-time.After(15 * time.Second):
		t.Fatal("B 가 끝나지 않았다")
	}
	if _, err := os.Stat(statePath(o.Root, testTarget())); err == nil {
		t.Fatal("꺼진 뒤 상태를 썼다")
	}
}

// 끄기 재확인 ②: 채집 · seq 쓰기를 끝낸 뒤(PUT 직전) 꺼지면 보내지 않는다.
func TestOffJustBeforeThePut(t *testing.T) {
	o, _, s, _ := newObs(t)
	turnOn(t, o.Root)
	o.afterSeq = func() { os.Remove(OnPath(o.Root)) }
	if r := once(o, Options{Kind: KindHook}); r.Skip != SkipOff || s.puts() != 0 {
		t.Fatalf("%+v put %d", r, s.puts())
	}
}

// 나이는 송신 어댑터의 마지막 로컬 I/O 뒤에 잰다: 그 자리에서 6초를 쓰면 두 번 다 버리고 PUT 0.
func TestAgeIsJudgedAfterTheLastLocalIO(t *testing.T) {
	o, _, s, c := newObs(t)
	s.beforePrepare = func() { c.step(6*time.Second, 6*time.Second) }
	if r := once(o, Options{}); r.Outcome != ResDiscarded || r.Reason != DiscardTooOld || s.puts() != 0 {
		t.Fatalf("%+v put %d", r, s.puts())
	}
}

// 훅 예약: 이미 아는 건너뜀(프로젝트 없음 · 미도달 물러섬 · 음성 능력)은 자식을 띄우기 전에 본다. 예약 간격(60초) 안이면 재지도 않는다.
func TestPokeSeesKnownSkipsBeforeSpawning(t *testing.T) {
	now := newFakeClock().Now().Wall
	for name, c := range map[string]struct {
		srv  func(*ServerState)
		repo func(*RepoState)
		want Skip
	}{
		"프로젝트 없음": {nil, func(rs *RepoState) { rs.NoProjectUntil = now.Add(time.Minute) }, SkipNoProject},
		"미도달":     {func(sv *ServerState) { sv.Unreach = Retry{Until: now.Add(time.Minute)} }, nil, SkipUnreachable},
		"음성 능력":   {func(sv *ServerState) { sv.CapKnown, sv.Observations, sv.CapAt = true, false, now }, nil, SkipNoCapability},
		"다시 시도":   {nil, func(rs *RepoState) { rs.Retry = Retry{Until: now.Add(time.Minute)} }, SkipRetry},
		"통과":      {nil, nil, ""},
	} {
		o, _, _, _ := newObs(t)
		if c.srv != nil {
			putServer(t, o, c.srv)
		}
		if c.repo != nil {
			putState(t, o, c.repo)
		}
		got, err := Poke(o.Root, testTarget(), now)
		if err != nil || got != c.want {
			t.Fatalf("%s: %q %v, 바람 %q", name, got, err, c.want)
		}
		if got, _ := Poke(o.Root, testTarget(), now.Add(59*time.Second)); got != SkipRecentPoke {
			t.Fatalf("%s: 59초 뒤 %q", name, got)
		}
	}
}

// 겹친 두 훅: 부르는 쪽은 잠금 **전에** 시각을 잡으므로 늦게 잠금을 얻은 훅의 now 가 먼저 적힌 예약보다 이를 수 있다. 그 훅도 예약 간격
// 안으로 읽어야 한다(자식 하나). 먼 미래 기록(시계가 튄 것)은 예약을 막지 않는다.
func TestPokeReservationHoldsForAnEarlierClockReading(t *testing.T) {
	now := newFakeClock().Now().Wall
	o, _, _, _ := newObs(t)
	if got, err := Poke(o.Root, testTarget(), now); err != nil || got != "" {
		t.Fatalf("첫 예약 %q %v", got, err)
	}
	if got, _ := Poke(o.Root, testTarget(), now.Add(-time.Millisecond)); got != SkipRecentPoke {
		t.Fatalf("먼저 적힌 예약보다 이른 시각의 훅이 %q - 예약 간격 안이어야 한다(자식이 둘 뜬다)", got)
	}
	o2, _, _, _ := newObs(t)
	if got, err := Poke(o2.Root, testTarget(), now.Add(24*time.Hour)); err != nil || got != "" {
		t.Fatalf("미래 예약 %q %v", got, err)
	}
	if got, _ := Poke(o2.Root, testTarget(), now); got != "" {
		t.Fatalf("먼 미래 기록이 지금 예약을 막았다: %q", got)
	}
}

// 상태 잠금 안의 같은 좌표 재판정(두 겹 가운데 안 겹): 대상 판정을 지난 뒤 다른 클론이 같은 프로젝트의 단서를 남기면 PUT 0.
func TestClaimRecheckedInsideTheLock(t *testing.T) {
	o, g, s, _ := newObs(t)
	repos, _ := filepath.EvalSymlinks(t.TempDir())
	tg := testTarget()
	for _, n := range []string{"a", "b"} {
		d := filepath.Join(repos, n, ".git")
		os.MkdirAll(d, 0o700)
		if err := WriteHint(o.Root, Hint{Dest: tg.Dest, CommonDir: d, Project: tg.Project, DefaultBranch: "main", At: time.Now()}); err != nil {
			t.Fatal(err)
		}
	}
	r := o.Once(context.Background(), tg, "cmd:observe", Options{})
	if r.Skip != SkipClaimedTwice || len(r.Claimed) != 2 || s.puts() != 0 || g.Execs() != 0 {
		t.Fatalf("%+v put %d git %d", r, s.puts(), g.Execs())
	}
}

func waitOrFail(t *testing.T, ch, done <-chan struct{}, msg string) {
	t.Helper()
	select {
	case <-ch:
	case <-done:
		t.Fatal(msg)
	case <-time.After(10 * time.Second):
		t.Fatal(msg)
	}
}

// 409 obs_path_collision 은 같은 본문이 되풀이되므로 이 저장소를 10분 물러선다(자동만).
func TestPathCollisionBacksOffTheRepo(t *testing.T) {
	o, g, s, c := newObs(t)
	turnOn(t, o.Root)
	s.reply = func([]byte) Reply { return errReply(409, "obs_path_collision", true) }
	if r := once(o, Options{}); r.Outcome != OutPathCollision {
		t.Fatal(r)
	}
	c.step(9*time.Minute, 9*time.Minute)
	before := g.Execs()
	if r := once(o, Options{Kind: KindSync}); r.Skip != SkipRetry || g.Execs() != before {
		t.Fatalf("9분 뒤 %+v", r)
	}
	c.step(2*time.Minute, 2*time.Minute)
	s.reply = nil
	if r := once(o, Options{Kind: KindSync}); !r.Sent() {
		t.Fatalf("11분 뒤 %+v", r)
	}
}
