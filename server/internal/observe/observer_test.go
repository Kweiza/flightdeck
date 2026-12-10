package observe

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/kweiza/flightdeck/internal/model"
)

func once(o *Observer, opt Options) Result {
	return o.Once(context.Background(), testTarget(), "cmd:observe", opt)
}

// 첫 관측은 나무 없이 올라가고, 응답의 tree_paths 를 받은 다음 관측부터 나무를 싣는다. 계측은 가짜 git 이 센 수와 같다.
func TestOnceFirstPutThenTreePaths(t *testing.T) {
	o, g, s, _ := newObs(t)
	s.reply = func([]byte) Reply {
		return okReply(model.ObservationResult{Accepted: true, Want: &model.ObsWantOut{TreePaths: []string{"web"}}, NextAfterS: 30})
	}
	before := g.Execs()
	r := once(o, Options{})
	if !r.Sent() || r.Seq < 1 || r.GitExecs != g.Execs()-before || r.GitExecs == 0 {
		t.Fatalf("첫 관측 %+v (git %d)", r, g.Execs()-before)
	}
	if p := s.last(t); p.DefaultBranch.V.Tree.Set || p.Worktrees.V[0].Tree.Set {
		t.Fatal("tree_paths 를 모르는데 나무를 실었다")
	}
	st := LoadRepoState(o.Root, testTarget())
	if st.TreePaths == nil || fmt.Sprint(*st.TreePaths) != "[web]" || st.Last == nil || st.Last.Seq != r.Seq {
		t.Fatalf("상태 %+v", st)
	}
	r2 := once(o, Options{})
	p := s.last(t)
	if !r2.Sent() || r2.Seq <= r.Seq || !p.DefaultBranch.V.Tree.Has() || !p.Worktrees.V[0].Tree.Has() {
		t.Fatalf("둘째 관측 %+v", r2)
	}
	if v := p.Worktrees.V[0].Tree.V.Present["web"]; v == nil || !*v {
		t.Fatalf("present %v", p.Worktrees.V[0].Tree.V.Present)
	}
}

// 켜기 스위치(기본 꺼짐): 켜기 파일이 없으면 자동 계기(훅 · 요청 전)는 git · healthz · PUT 0 이고 상태 파일도 안 쓴다. 사람 관측은 꺼져
// 있어도 돈다. 켜기 파일 · FD_OBSERVE=1 이면 자동도 돌고, FD_OBSERVE=0 은 켜기 파일을 이긴다.
func TestAutoIsOffByDefaultManualRuns(t *testing.T) {
	o, g, s, c := newObs(t)
	for _, k := range []Kind{KindHook, KindSync} {
		if r := once(o, Options{Kind: k}); r.Skip != SkipOff {
			t.Fatalf("기본 꺼짐인데 자동 %d 가 %+v", k, r)
		}
	}
	if g.Execs() != 0 || s.capCalls != 0 || s.puts() != 0 {
		t.Fatalf("꺼진 자동이 git %d healthz %d PUT %d", g.Execs(), s.capCalls, s.puts())
	}
	if ents, _ := os.ReadDir(filepath.Join(o.Root, testTarget().DestKey)); slices.ContainsFunc(ents, func(e os.DirEntry) bool {
		return strings.HasSuffix(e.Name(), stateSuffix) || e.Name() == serverName
	}) {
		t.Fatal("꺼진 자동이 상태를 썼다")
	}
	if r := once(o, Options{}); !r.Sent() {
		t.Fatalf("사람 관측은 꺼져 있어도 돈다: %+v", r)
	}
	os.WriteFile(OnPath(o.Root), nil, 0o600)
	c.step(2*time.Minute, 2*time.Minute)
	if r := once(o, Options{Kind: KindHook}); !r.Sent() {
		t.Fatalf("켠 뒤 훅 %+v", r)
	}
	o.Getenv = func(k string) string { return map[string]string{"FD_OBSERVE": "0"}[k] }
	if r := once(o, Options{Kind: KindSync}); r.Skip != SkipOff {
		t.Fatalf("FD_OBSERVE=0 은 켜기 파일을 이긴다: %+v", r)
	}
	os.Remove(OnPath(o.Root))
	o.Getenv = func(k string) string { return map[string]string{"FD_OBSERVE": "1"}[k] }
	c.step(2*time.Minute, 2*time.Minute)
	if r := once(o, Options{Kind: KindSync}); !r.Sent() {
		t.Fatalf("FD_OBSERVE=1 이면 파일 없이도 켜진다: %+v", r)
	}
}

// want 허용: 명부 밖 경로 · 짧은 sha · 9 번째 파일은 읽지도(FileAt 0) 올리지도 않는다. 되읽은 물음도 같고, 자격이 바뀌면 버린다.
func TestWantFilesOutsideTheAllowListAreNeverRead(t *testing.T) {
	o, g, s, _ := newObs(t)
	files := []model.ObsWantFile{{Commit: sha(1), Path: "../.ssh/id_rsa"}, {Commit: sha(1), Path: "README.md"}, {Commit: "abc1234", Path: model.ObsWorkspaceDoc}}
	for i := range 9 {
		files = append(files, model.ObsWantFile{Commit: sha(50 + i), Path: model.ObsWorkspaceDoc})
	}
	g.files[sha(50)+":"+model.ObsWorkspaceDoc] = []byte("subprojects: {}\n")
	s.reply = func([]byte) Reply {
		return okReply(model.ObservationResult{Accepted: true, Want: &model.ObsWantOut{Files: files,
			Ancestry: []model.ObsWantAncestry{{SHA: sha(2), TipSHA: sha(1)}, {SHA: "short", TipSHA: sha(1)}}}})
	}
	once(o, Options{})
	if len(g.fileCalls) != 0 {
		t.Fatalf("물음 전 파일 읽기 %v", g.fileCalls)
	}
	once(o, Options{})
	for _, c := range g.fileCalls {
		if !strings.HasSuffix(c, ":"+model.ObsWorkspaceDoc) || strings.HasPrefix(c, "abc1234") {
			t.Fatalf("허용 밖 읽기 %s", c)
		}
	}
	if len(g.fileCalls) != 8 || g.ancCalls != 1 {
		t.Fatalf("파일 읽기 %d · 조상 %d", len(g.fileCalls), g.ancCalls)
	}
	p := s.last(t)
	if len(p.Answers.V.Files) != 8 || len(p.Answers.V.Ancestry) != 1 || p.Answers.V.Ancestry[0].Result != model.ObsAncestor {
		t.Fatalf("답 %+v", p.Answers.V)
	}
	// 답한 조상은 다음엔 git 없이 다시 싣는다.
	once(o, Options{})
	if g.ancCalls != 1 || len(s.last(t).Answers.V.Ancestry) != 1 {
		t.Fatalf("답 캐시 %d", g.ancCalls)
	}
	// 자격이 바뀌면 되읽은 물음을 버린다(상태 통째로 모름).
	g.fileCalls = nil
	tg := testTarget()
	tg.CredFP = CredFP("other")
	o.Once(context.Background(), tg, "cmd:observe", Options{})
	if len(g.fileCalls) != 0 {
		t.Fatalf("자격이 바뀐 뒤 옛 물음을 읽었다 %v", g.fileCalls)
	}
}

// 나이: 검사 · seq 쓰기를 끝낸 뒤 시계가 한 시간 뛰면 한 번만 다시 채집해 보낸다(observed_at = 둘째 채집). 두 번 다 뛰면 PUT 0.
func TestStaleAgeRecollectsOnceThenDiscards(t *testing.T) {
	o, _, s, c := newObs(t)
	jumps := 1
	o.afterSeq = func() {
		if jumps > 0 {
			jumps--
			c.step(time.Hour, time.Hour)
		}
	}
	first := c.Now().Wall
	r := once(o, Options{})
	if !r.Sent() || s.puts() != 1 {
		t.Fatalf("다시 채집 %+v puts %d", r, s.puts())
	}
	if got := s.last(t).ObservedAt; got == first.Format(time.RFC3339Nano) || got != first.Add(time.Hour).Format(time.RFC3339Nano) {
		t.Fatalf("observed_at %s", got)
	}
	jumps = 2
	r = once(o, Options{})
	if r.Outcome != ResDiscarded || r.Reason != DiscardTooOld || s.puts() != 1 {
		t.Fatalf("두 번 만료 %+v puts %d", r, s.puts())
	}
	// 벽만 뛰고 단조는 0.1초(시계 맞춤) - 뜀 검사만 잡는다.
	o.afterSeq = func() { c.step(3*time.Second, 100*time.Millisecond) }
	if r = once(o, Options{}); r.Outcome != ResDiscarded || r.Reason != DiscardClockJump || s.puts() != 1 {
		t.Fatalf("뜀 %+v", r)
	}
}

// seq 를 못 쓰면 보내지 않는다.
func TestSeqWriteFailureSendsNothing(t *testing.T) {
	o, _, s, _ := newObs(t)
	o.WriteFile = func(p string, b []byte) error {
		if strings.HasSuffix(p, seqSuffix) {
			return errors.New("disk full")
		}
		return os.WriteFile(p, b, 0o600)
	}
	if r := once(o, Options{}); r.Outcome != ResLocal || r.Reason != "seq_write_failed" || s.puts() != 0 {
		t.Fatalf("%+v puts %d", r, s.puts())
	}
}

// 같은 origin 의 Once 둘이 동시에: PUT 은 한 줄(동시 최대 1), seq 는 엄격히 오르고, 409 가 없다.
func TestConcurrentOnceSerializesPuts(t *testing.T) {
	o, _, s, c := newObs(t)
	s.hold = 30 * time.Millisecond
	var mu sync.Mutex
	var seqs []int64
	s.reply = func(body []byte) Reply {
		p, _ := decodeSeq(body)
		mu.Lock()
		seqs = append(seqs, p)
		mu.Unlock()
		return okReply(model.ObservationResult{Accepted: true, Want: &model.ObsWantOut{}})
	}
	var wg sync.WaitGroup
	for range 4 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			c.step(time.Millisecond, time.Millisecond)
			if r := once(o, Options{LockWait: 10 * time.Second}); !r.Sent() {
				t.Errorf("%+v", r)
			}
		}()
	}
	wg.Wait()
	if s.maxFlight.Load() != 1 || len(seqs) != 4 {
		t.Fatalf("동시 PUT %d · 보냄 %d", s.maxFlight.Load(), len(seqs))
	}
	for i := 1; i < len(seqs); i++ {
		if seqs[i] <= seqs[i-1] {
			t.Fatalf("seq 가 안 오른다 %v", seqs)
		}
	}
}

func decodeSeq(body []byte) (int64, error) {
	s := string(body)
	i := strings.Index(s, `"seq":`)
	j := strings.Index(s[i+6:], ",")
	return strconv.ParseInt(s[i+6:i+6+j], 10, 64)
}

// 상태 잠금: A 가 429 를 받고 반영하기 직전에 B 가 들어오려 하면 B 는 잠금 뒤에서 A 가 적은 물러섬을 보고 건너뛴다(PUT 1).
func TestApplyHappensInsideTheLock(t *testing.T) {
	o, _, s, _ := newObs(t)
	s.reply = func([]byte) Reply { return errReply(429, "obs_rate_limited", true, "Retry-After", "60") }
	paused, resume := make(chan struct{}), make(chan struct{})
	o.beforeApply = func() { close(paused); <-resume }
	var ra Result
	done := make(chan struct{})
	go func() { ra = once(o, Options{}); close(done) }()
	waitOrFail(t, paused, done, "A 가 응답 반영 전에 끝났다")
	o.beforeApply = nil
	bdone := make(chan Result)
	go func() { bdone <- once(o, Options{LockWait: 10 * time.Second}) }()
	time.Sleep(50 * time.Millisecond)
	close(resume)
	<-done
	var rb Result
	select {
	case rb = <-bdone:
	case <-time.After(15 * time.Second):
		t.Fatal("B 가 끝나지 않았다")
	}
	if ra.Outcome != OutBackoff || rb.Skip != SkipBackoff || s.puts() != 1 {
		t.Fatalf("A %+v B %+v puts %d", ra, rb, s.puts())
	}
}

// 연속 시나리오: 옛 서버(능력 없음) → 새 서버 → DB 만 내림(503 판 다름, 능력은 참) → 복구. 머리 없는 404 는 15분 음성이 아니라 5분 불명.
func TestCapabilityAcrossUpgradeAndDowngrade(t *testing.T) {
	o, _, s, c := newObs(t)
	s.cap = Capability{Observations: false}
	if r := once(o, Options{}); r.Skip != SkipNoCapability || s.puts() != 0 {
		t.Fatalf("옛 서버 %+v", r)
	}
	s.cap = Capability{Observations: true}
	c.step(10*time.Minute, 10*time.Minute)
	os.WriteFile(OnPath(o.Root), nil, 0o600)
	caps := s.capCalls
	for _, k := range []Kind{KindHook, KindSync} {
		if r := once(o, Options{Kind: k}); r.Skip != SkipNoCapability || s.capCalls != caps {
			t.Fatalf("자동 %d: 음성 기억 15분 안 %+v (healthz %d→%d)", k, r, caps, s.capCalls)
		}
	}
	// 사람 관측은 음성 기억을 믿지 않고 다시 잰다(서버를 올린 뒤 한 번이면 자동도 풀린다).
	if r := once(o, Options{}); !r.Sent() || s.capCalls != caps+1 {
		t.Fatalf("새 서버 %+v (healthz %d→%d)", r, caps, s.capCalls)
	}
	s.reply = func([]byte) Reply { return errReply(503, "obs_schema_mismatch", true, "Retry-After", "2") }
	if r := once(o, Options{}); r.Outcome != OutBackoff {
		t.Fatalf("DB 내림 %+v", r)
	}
	if r := once(o, Options{}); r.Skip != SkipBackoff {
		t.Fatalf("물러섬 안 %+v", r)
	}
	c.step(3*time.Second, 3*time.Second)
	s.reply = nil
	caps = s.capCalls
	if r := once(o, Options{}); !r.Sent() || s.capCalls != caps {
		t.Fatalf("복구 %+v (503 이 능력을 바꿨다: healthz %d→%d)", r, caps, s.capCalls)
	}
	s.reply = func([]byte) Reply { return errReply(404, "not_found", false) }
	once(o, Options{})
	s.reply = nil
	c.step(4*time.Minute, 4*time.Minute)
	if r := once(o, Options{}); r.Skip != SkipBackoff {
		t.Fatalf("불명 5분 안 %+v", r)
	}
	c.step(2*time.Minute, 2*time.Minute)
	if r := once(o, Options{}); !r.Sent() {
		t.Fatalf("불명 뒤 %+v (머리 없는 404 를 음성 능력으로 읽었다)", r)
	}
	// 머리 있는 404 는 이 프로젝트만 10분.
	s.reply = func([]byte) Reply { return errReply(404, "not_found", true) }
	once(o, Options{})
	if r := once(o, Options{}); r.Skip != SkipNoProject {
		t.Fatalf("없는 프로젝트 %+v", r)
	}
}

// isLedgerFile 은 장부 파일 이름인가다(장부는 결과 줄만 - 본문 · 쌓아 둔 송신이 아니다).
func isLedgerFile(n string) bool { _, ok := ledgerFileDay(n); return ok }

// 재전송 없음: 실패마다 Once 하나의 PUT 은 많아야 1 이고, 아웃박스 같은 쌓아 둔 파일이 없다.
func TestNoOutboxNoResend(t *testing.T) {
	for _, rep := range []Reply{{Err: errors.New("x")}, {Err: errors.New("x"), Unreached: true}, errReply(500, "internal", true),
		errReply(400, "obs_bad_field", true), errReply(409, "obs_seq_reused", true)} {
		o, _, s, _ := newObs(t)
		s.reply = func([]byte) Reply { return rep }
		once(o, Options{})
		if s.puts() != 1 {
			t.Fatalf("%+v: PUT %d", rep, s.puts())
		}
		var names []string
		filepath.WalkDir(o.Root, func(p string, d os.DirEntry, _ error) error {
			if !d.IsDir() {
				names = append(names, d.Name())
			}
			return nil
		})
		for _, n := range names {
			if n != sendLockName && n != serverName && n != gitLockName && n != gitLedgerName && !strings.HasSuffix(n, seqSuffix) &&
				!strings.HasSuffix(n, stateSuffix) && !strings.HasSuffix(n, ledgeredSuffix) && !isLedgerFile(n) {
				t.Fatalf("모르는 파일 %s", n)
			}
		}
	}
}

// 훅 계기는 예산이 양보 문턱(4) 아래면 양보하고, 사람이 부른 관측은 바닥까지 쓴다.
func TestHookYieldsTheBudget(t *testing.T) {
	o, _, s, c := newObs(t)
	os.WriteFile(OnPath(o.Root), nil, 0o600)
	tg := testTarget()
	os.MkdirAll(filepath.Join(o.Root, tg.DestKey), 0o700)
	sv := ServerState{Schema: stateSchema, Dest: tg.Dest, Budget: Bucket{Tokens: budgetHookFloor - 0.5, At: c.Now().Wall}}
	os.WriteFile(serverPath(o.Root, tg.DestKey), marshal(sv), 0o600)
	if r := once(o, Options{Kind: KindHook}); r.Skip != SkipBudget || s.puts() != 0 {
		t.Fatalf("훅이 양보하지 않았다 %+v", r)
	}
	m := 0
	for once(o, Options{}).Sent() {
		m++
	}
	if m != budgetHookFloor-1 || s.puts() != m {
		t.Fatalf("사람 몫 %d, 합 %d", m, s.puts())
	}
}

// 다른 클론 둘이 같은 project 를 주장하면 두 별도 프로세스 모두 보내지 않는다.
func TestTwoClonesClaimingOneProjectSendNothing(t *testing.T) {
	if os.Getenv("FD_OBS_HELPER") != "" {
		return
	}
	root, repos := t.TempDir(), t.TempDir()
	repos, _ = filepath.EvalSymlinks(repos)
	origin := "https://fd.test"
	var dirs []string
	for _, n := range []string{"a", "b"} {
		d := filepath.Join(repos, n, ".git")
		os.MkdirAll(d, 0o700)
		dirs = append(dirs, d)
		if err := WriteHint(root, Hint{Dest: origin, CommonDir: d, Project: "proj", DefaultBranch: "main", At: time.Now()}); err != nil {
			t.Fatal(err)
		}
	}
	var wg sync.WaitGroup
	outs := make([]string, 2)
	for i, d := range dirs {
		wg.Add(1)
		go func() {
			defer wg.Done()
			cmd := exec.Command(os.Args[0], "-test.run=^TestObsHelperProcess$")
			cmd.Env = append(os.Environ(), "FD_OBS_HELPER="+root+"|"+d)
			out, _ := cmd.CombinedOutput()
			outs[i] = string(out)
		}()
	}
	wg.Wait()
	for i, out := range outs {
		if !strings.Contains(out, "RESULT skip="+string(SkipClaimedTwice)+" puts=0") {
			t.Fatalf("클론 %d: %s", i, out)
		}
	}
}

// TestObsHelperProcess 는 위 시험의 자식이다: 파일의 단서로 대상을 판정하고, 통과면 Once 를 부른다.
func TestObsHelperProcess(t *testing.T) {
	v := os.Getenv("FD_OBS_HELPER")
	if v == "" {
		return
	}
	root, cd, _ := strings.Cut(v, "|")
	origin := "https://fd.test"
	tg, skip, _ := JudgeTarget(TargetInput{CommonDir: cd, Server: &ServerEntry{Name: "s", Dest: origin}, Token: "tok",
		Hints: LoadHints(root, origin), Now: time.Now()})
	s := &fakeSender{cap: Capability{Observations: true}}
	if skip == "" {
		g := newFakeGit()
		o := &Observer{Root: root, Git: func(Target) Git { return g }, Sender: s, InRepo: func(string, string) (bool, error) { return true, nil }}
		skip = o.Once(context.Background(), tg, "cmd:observe", Options{LockWait: 5 * time.Second}).Skip
	}
	fmt.Printf("RESULT skip=%s puts=%d\n", skip, s.puts())
}

// 송신의 목적지 · 자격이 대상과 다르면(배선 결함) git · 능력 · PUT 0 으로 건너뛴다 - 잠금 · 순번을 고른 대상과 다른 서버로 가지 않는다.
func TestOnceRefusesASenderBoundElsewhere(t *testing.T) {
	for name, bind := range map[string][2]string{"다른 origin": {"https://other.test", CredFP("tok")}, "다른 자격": {"https://fd.test", CredFP("x")}} {
		o, g, s, _ := newObs(t)
		s.origin, s.cred = bind[0], bind[1]
		r := o.Once(context.Background(), testTarget(), "cmd:observe", Options{})
		if r.Skip != SkipSenderMismatch || g.execs.Load() != 0 || s.puts() != 0 || s.capCalls != 0 {
			t.Fatalf("%s: %+v git %d put %d cap %d", name, r, g.execs.Load(), s.puts(), s.capCalls)
		}
	}
}
