//go:build unix

package main

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/kweiza/flightdeck/internal/filelock"
	"github.com/kweiza/flightdeck/internal/model"
	"github.com/kweiza/flightdeck/internal/observe"
)

// fd agent 관측 루프의 송신 경계 · 점유 증명 · 맥박 틈 · 시도 조건 · 깨움 폴더 · 멎는 파일 I/O · 상태 쓰기 · 단조 진척을 잰다. 시간에 기대는
// 단정은 실제 시간 상한과 함께 쓴다(가짜 시계는 실제 시계 + 밀어 둔 몫이라, 자연히 풀리는 물러섬 · 기한이 결함을 덮지 않게).

// within 은 실제 시간 d 안에 cond 가 참이 되는지 잰다.
func within(t *testing.T, d time.Duration, what string, cond func() bool) {
	t.Helper()
	end := time.Now().Add(d)
	for !cond() {
		if time.Now().After(end) {
			t.Fatalf("%s - 실제 %s 안에 안 됐다", what, d)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func (o *obsRig) traceCount(op string) int {
	n := 0
	for _, x := range o.traceCopy() {
		if x == op {
			n++
		}
	}
	return n
}

func (o *obsRig) setGit(fn func(server, key string)) { o.mu.Lock(); o.git = fn; o.mu.Unlock() }
func (o *obsRig) setIO(fn func(op string))           { o.mu.Lock(); o.io = fn; o.mu.Unlock() }

// holdSendLock 는 목적지 dest 의 send.lock 을 실제로 쥔다(다른 관측 실행처럼). 놓는 함수를 낸다.
func holdSendLock(t *testing.T, root, dest string) func() {
	t.Helper()
	dir := filepath.Join(root, observe.DestKey(dest))
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	f, err := os.OpenFile(filepath.Join(dir, "send.lock"), os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	if ok, err := filelock.Acquire(f, time.Second, 5*time.Millisecond); !ok || err != nil {
		t.Fatalf("send.lock 을 못 쥐었다 %v %v", ok, err)
	}
	var once sync.Once
	release := func() { once.Do(func() { filelock.Unlock(f); f.Close() }) }
	t.Cleanup(release)
	return release
}

// armGit 은 server 가 key 를 시도하는 Once 의 채집이 git 을 지을 때 mutate 를 한 번 부르고, 그 시도의 결과를 낸다(깨움으로 고르게 한다).
func (o *obsRig) armGit(t *testing.T, server, dest, cd string, mutate func()) obsTried {
	t.Helper()
	key := observe.RepoKey(cd)
	var once sync.Once
	var armed atomic.Bool
	got := make(chan obsTried, 1)
	o.setGit(func(s, k string) {
		if s == server && k == key {
			once.Do(func() { mutate(); armed.Store(true) })
		}
	})
	o.setAfter(func(tr obsTried) {
		if tr.Server == server && tr.Key == key && armed.CompareAndSwap(true, false) {
			got <- tr
		}
	})
	if err := writeWake(o.root, observe.Target{Dest: dest, CommonDir: cd}, time.Now()); err != nil {
		t.Fatal(err)
	}
	defer func() { o.setGit(nil); o.setAfter(nil) }()
	select {
	case tr := <-got:
		return tr
	case <-time.After(agentWait):
		t.Fatal("채집 중 끼움 자리의 시도가 안 왔다")
		return obsTried{}
	}
}

func putHasSeq(ps []obsReq, seq int64) bool {
	return slices.ContainsFunc(ps, func(p obsReq) bool {
		var b struct {
			Seq int64 `json:"seq"`
		}
		return json.Unmarshal(p.Body, &b) == nil && b.Seq == seq
	})
}

// E1. 송신 경계: 채집이 시작된 **뒤**(git 을 짓는 순간) 묶기 · 기준 경로 · 토큰이 바뀌면 그 시도는 PUT 을 내지 않고 target_changed 로 끝난다.
func TestAgentObserveBarrierDuringCollect(t *testing.T) {
	t.Run("다시 묶기", func(t *testing.T) {
		r := newAgentRig(t)
		r.k.Tick = time.Hour
		o := newObsRigOn(t, r)
		repoA, cdA := obsGitRepo(t)
		multiServerConfig(t, o, [][3]string{{"sa", o.f.srv.URL, agentTestToken}, {"sb", o.f.srv.URL, agentTestToken}},
			map[string][2]string{cdA: {"sa", "pa"}})
		o.hint(cdA, repoA, "pa", "")
		o.start()
		waitFor(t, "sa 가 a 를 올림", func() bool {
			return slices.ContainsFunc(o.triesCopy(), func(tr obsTried) bool { return tr.Server == "sa" && tr.R.Sent() })
		})
		o.advance(11 * time.Second)
		tr := o.armGit(t, "sa", o.dest(), cdA, func() {
			patchServers(t, o, func(sf *serversFile) {
				for i := range sf.Repos {
					if sf.Repos[i].CommonDir == cdA {
						sf.Repos[i].Server = "sb"
					}
				}
			})
		})
		// sb 는 그 뒤 a 를 제 것으로 올려도 맞다 - sa 의 그 차례가 낸 순번의 PUT 만 없어야 한다.
		if tr.R.Skip != observe.SkipTargetChanged || tr.R.Seq == 0 || putHasSeq(o.f.obsPutsCopy(), tr.R.Seq) {
			t.Fatalf("채집 중 다시 묶은 뒤 sa 의 차례 %+v", tr.R)
		}
	})
	// single 은 서버 항목 하나(가짜 서버 주소 + suffix)와 저장소 하나로 agent 를 띄워 첫 PUT 을 본 뒤 최근 시도 하한을 넘긴 rig 다.
	single := func(t *testing.T, suffix string) (*obsRig, string, string) {
		r := newAgentRig(t)
		r.k.Tick = time.Hour
		o := newObsRigOn(t, r)
		o.f.set(func() { o.f.prefixes = []string{"/a", "/b"} })
		url := o.f.srv.URL + suffix
		repoA, cdA := obsGitRepo(t)
		multiServerConfig(t, o, [][3]string{{"sa", url, agentTestToken}}, nil)
		o.hint(cdA, repoA, "pa", url)
		o.hint(cdA, repoA, "pa", o.f.srv.URL+"/b")
		o.start()
		o.waitPut(t, 1, "첫 PUT")
		o.advance(11 * time.Second)
		dest, _ := AttachDest(url)
		return o, cdA, dest
	}
	t.Run("기준 경로", func(t *testing.T) {
		o, cd, destA := single(t, "/a")
		puts, hz := len(o.f.obsPutsCopy()), o.f.obsHzCount()
		tr := o.armGit(t, "sa", destA, cd, func() {
			path, _ := ConfigPath(envOf(o.env), o.home)
			if _, err := UpdateConfig(path, func(c *Config) error { c.Servers[0].URL = o.f.srv.URL + "/b"; return nil }); err != nil {
				t.Error(err)
			}
		})
		// 토큰은 /a 에 묶였으므로 다시 읽은 /b 항목에는 저장 기기 토큰이 없다 - 장벽은 그 사유로 선다(PUT · healthz 0).
		if tr.R.Skip != observe.SkipNoDeviceToken || len(o.f.obsPutsCopy()) != puts || o.f.obsHzCount() != hz {
			t.Fatalf("채집 중 기준 경로 바뀜 %+v PUT %d→%d healthz %d→%d", tr.R, puts, len(o.f.obsPutsCopy()), hz, o.f.obsHzCount())
		}
	})
	t.Run("토큰 교체", func(t *testing.T) {
		o, cd, dest := single(t, "")
		puts, hz := len(o.f.obsPutsCopy()), o.f.obsHzCount()
		tok2 := "fdd_" + strings.Repeat("V", 43)
		tr := o.armGit(t, "sa", dest, cd, func() {
			path, _ := ConfigPath(envOf(o.env), o.home)
			origin, _ := OriginOf(o.f.srv.URL)
			if err := SaveToken(path, "sa", StoredToken{Origin: origin, Token: tok2, DeviceID: agentTestMachine}); err != nil {
				t.Error(err)
			}
		})
		if tr.R.Skip != observe.SkipTargetChanged || len(o.f.obsPutsCopy()) != puts || o.f.obsHzCount() != hz {
			t.Fatalf("채집 중 토큰 교체 %+v PUT %d→%d healthz %d→%d", tr.R, puts, len(o.f.obsPutsCopy()), hz, o.f.obsHzCount())
		}
	})
}

// E1. 사람 fd observe 도 같은 송신 경계를 지난다: healthz 를 받는 사이 토큰이 바뀌면 PUT 0 · target_changed.
func TestObserveManualRecheckBeforePut(t *testing.T) {
	a := newObsFake(t)
	e := newObsEnv(t)
	e.server("a", a, tokA)
	repo, cd := obsGitRepo(t)
	e.bind(cd, repo, "a", a, "p1")
	a.set(func(f *obsFake) {
		f.hz = func(w http.ResponseWriter, r *http.Request) {
			if err := SaveToken(e.cfgPath(), "a", StoredToken{Origin: a.origin(), Token: tokB}); err != nil {
				t.Error(err)
			}
			w.Write([]byte(`{"ok":true,"api_version":"t","observations":true}`))
		}
	})
	p := loadObsPlan(envOf(e.env), e.env["HOME"], cd, time.Now(), observe.KindManual)
	_, r := observeWith(context.Background(), p, envOf(e.env), "cmd:observe", observe.Options{Kind: observe.KindManual, LockWait: time.Second},
		quietLogger(), obsHow{})
	if r.Skip != observe.SkipTargetChanged || a.count(model.ObservationsPath) != 0 || a.count("/healthz") != 1 {
		t.Fatalf("healthz 중 토큰 교체 %+v PUT %d healthz %d", r, a.count(model.ObservationsPath), a.count("/healthz"))
	}
}

// E3. 이미 뜬 훅 자식도 송신 경계에서 맥박을 다시 읽는다: 그 저장소를 덮는 serving 맥박이 있으면 healthz · PUT 0(종료 3), healthz 를
// 받는 사이 맥박이 서면 PUT 0. 맥박이 없으면 올린다(대조).
func TestHookChildYieldsToAgentAtSend(t *testing.T) {
	run := func(t *testing.T, setup func(e *obsEnv, f *obsFake, tg observe.Target)) (int, *obsFake) {
		e, tg, _, _ := relayFixture(t)
		f := newObsFake(t)
		e.server("b", f, tokB) // 다른 서버 항목 - 아래에서 이 저장소의 묶기를 그리로 옮긴다
		cfg := e.cfgPath()
		if _, err := UpdateConfig(cfg, func(c *Config) error {
			for i := range c.Repos {
				c.Repos[i].Server = "b"
			}
			return nil
		}); err != nil {
			t.Fatal(err)
		}
		e.hint(tg.CommonDir, filepath.Dir(tg.CommonDir), f, "p1")
		p := loadObsPlan(envOf(e.env), e.env["HOME"], tg.CommonDir, time.Now(), observe.KindHook)
		t2, skip, _ := observe.JudgeTarget(p.In)
		if skip != "" {
			t.Fatalf("대상 %s", skip)
		}
		setup(e, f, t2)
		code := runObserveBackground([]string{"--background", "--trigger", "hook:post-tool", "--common-dir", tg.CommonDir},
			envOf(e.env), e.env["HOME"], quietLogger())
		return code, f
	}
	t.Run("맥박 없음 - 올린다", func(t *testing.T) {
		code, f := run(t, func(*obsEnv, *obsFake, observe.Target) {})
		if code != 0 || f.count(model.ObservationsPath) != 1 {
			t.Fatalf("종료 %d PUT %d", code, f.count(model.ObservationsPath))
		}
	})
	t.Run("serving 맥박 - healthz · PUT 0", func(t *testing.T) {
		code, f := run(t, func(e *obsEnv, _ *obsFake, tg observe.Target) { putBeat(t, e, servingBeat(tg, time.Second)) })
		if code != 3 || f.count(model.ObservationsPath) != 0 || f.count("/healthz") != 0 {
			t.Fatalf("종료 %d PUT %d healthz %d", code, f.count(model.ObservationsPath), f.count("/healthz"))
		}
	})
	t.Run("healthz 사이 pending 맥박 - PUT 0", func(t *testing.T) {
		code, f := run(t, func(e *obsEnv, f *obsFake, tg observe.Target) {
			f.set(func(f *obsFake) {
				f.hz = func(w http.ResponseWriter, r *http.Request) {
					b := servingBeat(tg, 0)
					b.State, b.Repos = observe.BeatPending, []string{}
					putBeat(t, e, b)
					w.Write([]byte(`{"ok":true,"api_version":"t","observations":true}`))
				}
			})
		})
		if code != 3 || f.count(model.ObservationsPath) != 0 || f.count("/healthz") != 1 {
			t.Fatalf("종료 %d PUT %d healthz %d", code, f.count(model.ObservationsPath), f.count("/healthz"))
		}
	})
}

// E2. 세대 0 인 세션 목록 응답(빈 {})은 점유 증명이 아니다: 관측 PUT 0 · 맥박 pending. pending 이 기한을 넘으면 stuck 이고 훅은 자식을 띄운다.
func TestAgentObserveEmptySessionReplyIsNotOwnership(t *testing.T) {
	o := newObsRig(t)
	o.k.ObsPending = 700 * time.Millisecond
	o.f.set(func() {
		o.f.putFn = func(int, model.DeviceSessionsPut) *fakeReply { return jsonReply(http.StatusOK, map[string]any{}) }
	})
	repo, _ := o.repo("p1", "")
	o.start()
	waitFor(t, "맥박 pending", func() bool { b, ok := o.beat(agentTestServer); return ok && b.State == observe.BeatPending })
	o.noPut(t, 400*time.Millisecond, 0, "세대 0 응답으로는 관측 PUT 0")
	within(t, 3*time.Second, "기한을 넘은 pending 은 stuck", func() bool {
		b, ok := o.beat(agentTestServer)
		return ok && b.State == observe.BeatStuck
	})
	if s := o.obsState(); s == nil || s.State != obsStStuck {
		waitFor(t, "상태 줄 stuck", func() bool { s := o.obsState(); return s != nil && s.State == obsStStuck })
	}
	var spawned int32
	hookApp(t, o.env, repo, &spawned, &sync.Mutex{}).pokeObserve("hook:post-tool")
	if spawned != 1 {
		t.Fatalf("stuck 맥박에 훅 자식 %d, 1 이어야 한다", spawned)
	}
	if len(o.f.obsPutsCopy()) != 0 {
		t.Fatal("점유 증명 없이 관측했다")
	}
}

// E2. 점유 확인이 만료되면(세션 목록이 ObsHeldFor 넘게 안 받아짐) 진행 중 PUT 을 끊고 멈춘다 - 그 뒤 다른 상태 폴더가 차지해 올린다(실제
// 인계). 끊김은 자연 기한(10분)이 아니라 만료 때문이다(실제 시간 상한).
func TestAgentObserveHeldExpiresAndHandsOver(t *testing.T) {
	a := newObsRig(t)
	a.k.ObsHeldFor, a.k.ObsOnce = time.Second, 10*time.Minute
	b := newObsRigOn(t, newAgentRigOn(t, a.f))
	repo, cd := obsGitRepo(t)
	a.hint(cd, repo, "p1", "")
	b.hint(cd, repo, "p1", "")
	idOf := func(o *obsRig) string {
		raw, _ := os.ReadFile(filepath.Join(o.root, agentDirName, "id"))
		return strings.TrimSpace(string(raw))
	}
	var failA atomic.Bool
	a.f.set(func() {
		a.f.putFn = func(_ int, p model.DeviceSessionsPut) *fakeReply {
			gen := p.Gen
			switch {
			case p.Agent == idOf(a) && failA.Load():
				return &fakeReply{status: http.StatusServiceUnavailable, ctype: "text/plain", body: "down"}
			case p.Agent == idOf(a) && gen == 0:
				gen = 7
			case p.Agent == idOf(b) && !failA.Load():
				return fdErrReply(http.StatusConflict, model.CodeAgentConflict, model.AgentConflictDetail{RetryAfterS: 1})
			case p.Agent == idOf(b) && gen == 0:
				gen = 8
			}
			return jsonReply(http.StatusOK, model.DeviceSessionsResult{Gen: gen, Accepted: len(p.Sessions), Unknown: []string{},
				AliveS: model.DeviceAliveSeconds})
		}
	})
	a.startHeld(t)
	held := make(chan struct{}, 1)
	a.f.set(func() {
		a.f.obsHold = func(r *http.Request) {
			select {
			case held <- struct{}{}:
			default:
			}
			<-r.Context().Done()
		}
	})
	a.advance(11 * time.Second)
	if err := writeWake(a.root, observe.Target{Dest: a.dest(), CommonDir: cd}, time.Now()); err != nil {
		t.Fatal(err)
	}
	select {
	case <-held:
	case <-time.After(agentWait):
		t.Fatal("A 의 관측 PUT 이 안 왔다")
	}
	flip := time.Now()
	failA.Store(true)
	within(t, 5*time.Second, "확인 만료로 진행 중 PUT 이 끊긴다", func() bool {
		ps := a.f.obsPutsCopy()
		return len(ps) >= 2 && ps[len(ps)-1].Canceled
	})
	if d := time.Since(flip); d < 500*time.Millisecond {
		t.Fatalf("만료(1초) 전 %s 에 끊겼다 - 다른 까닭이다", d)
	}
	waitFor(t, "A 맥박 pending", func() bool { bt, ok := a.beat(agentTestServer); return ok && bt.State == observe.BeatPending })
	a.f.set(func() { a.f.obsHold = nil })
	aSent := len(slices.DeleteFunc(a.triesCopy(), func(tr obsTried) bool { return !tr.R.Sent() }))
	b.start()
	waitFor(t, "B 가 차지해 올림", func() bool {
		return slices.ContainsFunc(b.triesCopy(), func(tr obsTried) bool { return tr.R.Sent() })
	})
	if n := len(slices.DeleteFunc(a.triesCopy(), func(tr obsTried) bool { return !tr.R.Sent() })); n != aSent {
		t.Fatalf("만료 뒤 A 가 또 올렸다 %d → %d", aSent, n)
	}
}

// E3. 첫 세션 목록 PUT 전에 맥박 pending 이 이미 있다(맥박 writer 의 주기를 멈춰 시작 때 한 번 쓴 것만 잰다). 대상이 0 개여도 그렇고, 그
// 사이 새 저장소의 훅은 자식 대신 깨움을 쓴다.
func TestAgentObserveBeatBeforeFirstCharge(t *testing.T) {
	o := newObsRig(t)
	o.k.ObsBeat = time.Hour
	release := make(chan struct{})
	var relOnce sync.Once
	open := func() { relOnce.Do(func() { close(release) }) }
	t.Cleanup(open)
	var sawBeat atomic.Int32 // 0 모름 · 1 pending 있음 · 2 없음
	o.f.set(func() {
		o.f.putFn = func(_ int, p model.DeviceSessionsPut) *fakeReply {
			if sawBeat.Load() == 0 {
				if b, ok := o.beat(agentTestServer); ok && b.State == observe.BeatPending {
					sawBeat.Store(1)
				} else {
					sawBeat.Store(2)
				}
			}
			<-release
			return nil
		}
	})
	o.start()
	waitFor(t, "첫 세션 목록 PUT", func() bool { return sawBeat.Load() != 0 })
	if sawBeat.Load() != 1 {
		t.Fatal("첫 세션 목록 PUT 때 맥박 pending 이 없다")
	}
	// 아래 훅 갈래는 그 동기 맥박이 신선한 동안만 뜻이 있다(ObsBeat 1시간 - 다시 안 쓴다). 부하로 첫 PUT 이 늦어 맥박이 낡을 만큼 지났으면
	// 훅은 맞게 자식으로 간다 - 그때는 이 단정을 건너뛴다(pending 넘김 자체는 TestJudgeHand · 점유 시험이 잰다).
	if b, ok := o.beat(agentTestServer); !ok || time.Since(b.At) > observe.BeatFresh-3*time.Second {
		t.Logf("동기 맥박이 이미 낡아 간다(%v) - 훅 갈래 단정은 건너뛴다", ok)
		open()
		return
	}
	repo, _ := o.repo("p1", "") // 대상 목록이 다시 지어지기 전의 새 저장소
	var spawned int32
	hookApp(t, o.env, repo, &spawned, &sync.Mutex{}).pokeObserve("hook:post-tool")
	ents, _ := os.ReadDir(filepath.Join(o.root, agentDirName, relayDirName, wakeDirName))
	if spawned != 0 || len(ents) != 1 {
		t.Fatalf("점유 확인 전 새 저장소의 훅: 자식 %d 깨움 %d", spawned, len(ents))
	}
	open()
}

// E3. 진 상태 폴더의 elsewhere 맥박은 대상이 0 개여도 남고, 그 폴더의 훅은 새 저장소에도 자식 · 깨움 0 이다.
func TestAgentObserveElsewhereWithoutTargets(t *testing.T) {
	a := newObsRig(t)
	b := newObsRigOn(t, newAgentRigOn(t, a.f))
	idOf := func(o *obsRig) string {
		raw, _ := os.ReadFile(filepath.Join(o.root, agentDirName, "id"))
		return strings.TrimSpace(string(raw))
	}
	a.f.set(func() {
		a.f.putFn = func(_ int, p model.DeviceSessionsPut) *fakeReply {
			if p.Agent == idOf(b) {
				return fdErrReply(http.StatusConflict, model.CodeAgentConflict, model.AgentConflictDetail{RetryAfterS: 1})
			}
			return nil
		}
	})
	b.start()
	waitFor(t, "B 맥박 elsewhere", func() bool { bt, ok := b.beat(agentTestServer); return ok && bt.State == observe.BeatElsewhere })
	hold(t, 400*time.Millisecond, "대상 0 개여도 elsewhere 가 남는다", func() bool {
		bt, ok := b.beat(agentTestServer)
		return ok && bt.State == observe.BeatElsewhere
	})
	repo, _ := b.repo("p1", "")
	var spawned int32
	hookApp(t, b.env, repo, &spawned, &sync.Mutex{}).pokeObserve("hook:post-tool")
	if ents, _ := os.ReadDir(filepath.Join(b.root, agentDirName, relayDirName, wakeDirName)); spawned != 0 || len(ents) != 0 {
		t.Fatalf("진 폴더 훅: 자식 %d 깨움 %d", spawned, len(ents))
	}
}

// E4. 음성 능력 기억에서 다시 붙음의 재확인은 실제 healthz 가 소비한다: 잠금이 바빠 빠진 시도는 소비하지 않고, 잠금이 풀린 뒤 정확히 한 번.
func TestAgentObserveRecheckAfterBusy(t *testing.T) {
	o := newObsRig(t)
	o.f.set(func() { o.f.obsCap = false })
	for i := range 3 {
		o.repo("p"+string(rune('a'+i)), "")
	}
	o.start()
	waitFor(t, "대상 셋 모두 음성 능력", func() bool {
		seen := map[string]bool{}
		for _, tr := range o.triesCopy() {
			if tr.R.Skip == observe.SkipNoCapability {
				seen[tr.Key] = true
			}
		}
		return len(seen) == 3
	})
	base := o.f.obsHzCount()
	release := holdSendLock(t, o.obsRoot(), o.dest())
	o.advance(11 * time.Second)
	(<-o.f.conns).close()
	waitFor(t, "다시 붙음 시도가 잠금에 막힌다", func() bool {
		return slices.ContainsFunc(o.triesCopy(), func(tr obsTried) bool { return tr.Trig == "agent:resync" && tr.R.Skip == observe.SkipBusy })
	})
	if d := o.f.obsHzCount() - base; d != 0 {
		t.Fatalf("잠금에 막힌 동안 healthz %d", d)
	}
	release()
	o.advance(6 * time.Second) // 잠금 하한(5초)
	waitFor(t, "잠금이 풀린 뒤 재확인", func() bool { return o.f.obsHzCount()-base >= 1 })
	time.Sleep(300 * time.Millisecond)
	if d := o.f.obsHzCount() - base; d != 1 {
		t.Fatalf("잠금이 풀린 뒤 healthz %d, 정확히 1 이어야 한다", d)
	}
}

// E4. 다시 붙음의 도달 증거가 반증되면(그 세대의 healthz 가 실패) 같은 세대의 다른 대상은 미도달 물러섬을 지킨다 - healthz 정확히 1.
func TestAgentObserveUnreachableResyncOnce(t *testing.T) {
	o := newObsRig(t)
	o.f.set(func() { o.f.obsHzBad = func() bool { return true } })
	for i := range 4 {
		o.repo("p"+string(rune('a'+i)), "")
	}
	o.start()
	root, dest := o.obsRoot(), o.dest()
	tg := observe.Target{Dest: dest, DestKey: observe.DestKey(dest)}
	waitFor(t, "미도달 물러섬", func() bool { return observe.LoadServerState(root, tg).Unreach.Until.After(o.k.Wall()) })
	waitFor(t, "대상 넷 모두 시도", func() bool {
		seen := map[string]bool{}
		for _, tr := range o.triesCopy() {
			seen[tr.Key] = true
		}
		return len(seen) == 4
	})
	time.Sleep(100 * time.Millisecond)
	base, n := o.f.obsHzCount(), len(o.triesCopy())
	o.advance(11 * time.Second)
	(<-o.f.conns).close()
	waitFor(t, "다시 붙음 시도 넷", func() bool { return len(o.triesCopy()) >= n+4 })
	time.Sleep(200 * time.Millisecond)
	if d := o.f.obsHzCount() - base; d != 1 {
		t.Fatalf("반증된 연결 세대에 healthz %d, 정확히 1 이어야 한다", d)
	}
}

// E5. 재시도 하한은 깨움이 못 지운다: 실제 send.lock 을 쥔 동안 깨움이 쏟아져도 시도는 5초 하한마다 하나다(가짜 시계를 안 민다).
func TestAgentObserveBusyWakesKeepFloor(t *testing.T) {
	o := newObsRig(t)
	_, cd := o.repo("p1", "")
	o.startHeld(t)
	release := holdSendLock(t, o.obsRoot(), o.dest())
	defer release()
	o.advance(11 * time.Second)
	busy := func() int {
		n := 0
		for _, tr := range o.triesCopy() {
			if tr.R.Skip == observe.SkipBusy {
				n++
			}
		}
		return n
	}
	tg := observe.Target{Dest: o.dest(), CommonDir: cd}
	if err := writeWake(o.root, tg, time.Now()); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "잠금에 막힌 첫 시도", func() bool { return busy() == 1 })
	for i := range 30 {
		if err := writeWake(o.root, tg, time.Now().Add(time.Duration(i+1)*time.Millisecond)); err != nil {
			t.Fatal(err)
		}
		time.Sleep(50 * time.Millisecond)
	}
	if n := busy(); n != 1 {
		t.Fatalf("하한 안 깨움 30번에 잠금 시도 %d, 1 이어야 한다", n)
	}
}

// E5. 유휴로 올린 대상이 활동(소켓으로 산 세션의 프로젝트)이 되면 주기는 활동 30초로 다시 잰다 - 유휴 5분을 기다리지 않는다.
func TestAgentObserveIdleToActive(t *testing.T) {
	o := newObsRig(t)
	o.repo("p1", "")
	o.startHeld(t)
	s := o.sock("live.sock")
	dir := o.regDir()
	k, err := regTakeTick(dir)
	if err != nil {
		t.Fatal(err)
	}
	id, _ := sockIDAt(s.path)
	if _, err := regApply(dir, regEventStart, k, sessionReg{CC: "cc-live", FdSession: "s-live", Socket: s.path, SockID: &id,
		Mode: "bypassPermissions", Project: "p1"}, time.Now()); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "소켓으로 산 세션 → 활동", func() bool { st := o.obsState(); return st != nil && st.Active == 1 })
	o.advance(31 * time.Second)
	p := o.waitPutWithin(t, 2, 5*time.Second, "활동 주기 31초")
	if p.Trigger != "agent:tick" {
		t.Fatalf("주기 %+v", p)
	}
}

// E6. 깨움 폴더가 실행 중 같은 사용자의 다른 0700 폴더로 바뀌어도 agent 는 다시 열어 새 폴더의 깨움을 읽는다.
func TestAgentObserveWakeDirReplaced(t *testing.T) {
	o := newObsRig(t)
	_, cd := o.repo("p1", "")
	o.startHeld(t)
	o.advance(11 * time.Second)
	wake := filepath.Join(o.root, agentDirName, relayDirName, wakeDirName)
	if err := os.Rename(wake, wake+".old"); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(wake, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := writeWake(o.root, observe.Target{Dest: o.dest(), CommonDir: cd}, time.Now()); err != nil {
		t.Fatal(err)
	}
	if p := o.waitPutWithin(t, 2, 3*time.Second, "바뀐 폴더의 깨움"); p.Trigger != "agent:wake" {
		t.Fatalf("깨움 %+v", p)
	}
}

// E6. 대상 밖 열쇠의 옛 깨움 하나가 있어도 아는 저장소의 깨움 20번은 대상 다시 짓기를 더 부르지 않는다(그 깨움은 한 번만 처리).
func TestAgentObserveStaleUnknownWake(t *testing.T) {
	o := newObsRig(t)
	_, cd := o.repo("p1", "")
	o.startHeld(t)
	before := o.traceCount("retarget")
	if err := writeWake(o.root, observe.Target{Dest: o.dest(), CommonDir: "/nowhere/.git"}, time.Now()); err != nil {
		t.Fatal(err)
	}
	within(t, 3*time.Second, "모르는 깨움의 첫 처리", func() bool { return o.traceCount("retarget") == before+1 })
	base := o.traceCount("retarget")
	for i := range 20 {
		if err := writeWake(o.root, observe.Target{Dest: o.dest(), CommonDir: cd}, time.Now().Add(time.Duration(i+1)*time.Millisecond)); err != nil {
			t.Fatal(err)
		}
		time.Sleep(30 * time.Millisecond)
	}
	time.Sleep(100 * time.Millisecond)
	if d := o.traceCount("retarget") - base; d != 0 {
		t.Fatalf("깨움 20번에 대상 다시 짓기 %d", d)
	}
}

// E6. 깨움 폴더를 못 읽은 스캔은 처리한 것으로 치지 않는다: 읽을 수 없던 사이 쓰인 깨움을 폴더가 다시 읽히면 올린다.
func TestAgentObserveWakeScanFailureRetries(t *testing.T) {
	o := newObsRig(t)
	_, cd := o.repo("p1", "")
	o.startHeld(t)
	o.advance(11 * time.Second)
	wake := filepath.Join(o.root, agentDirName, relayDirName, wakeDirName)
	if err := os.Chmod(wake, 0o300); err != nil { // 쓰기 · 지나기만 - 목록 읽기 실패
		t.Fatal(err)
	}
	t.Cleanup(func() { os.Chmod(wake, 0o700) })
	raw, _ := json.Marshal(observe.Wake{Schema: observe.BeatSchema, At: time.Now()})
	if err := os.WriteFile(filepath.Join(wake, observe.WakeName(o.dest(), observe.RepoKey(cd))), raw, 0o600); err != nil {
		t.Fatal(err)
	}
	time.Sleep(300 * time.Millisecond) // 관측 루프가 읽기에 실패하는 틱 여럿
	if err := os.Chmod(wake, 0o700); err != nil {
		t.Fatal(err)
	}
	if p := o.waitPutWithin(t, 2, 3*time.Second, "다시 읽힌 깨움"); p.Trigger != "agent:wake" {
		t.Fatalf("깨움 %+v", p)
	}
}

// E7. 대상 재판정(파일 I/O)이 멎어도 설정 바뀜에 서버 agent 가 끝나고(관측 루프 끝 → 맥박 삭제) 새 서버 agent 가 다시 올린다.
func TestAgentObserveStalledIODoesNotBlockStop(t *testing.T) {
	o := newObsRig(t)
	o.k.ObsIOWait = 500 * time.Millisecond // 끝에서 떼어 낸 작업을 기다리는 상한 - 아래 3초 안에 든다
	o.repo("p1", "")
	entered := make(chan struct{})
	release := make(chan struct{})
	var once, relOnce sync.Once
	t.Cleanup(func() { relOnce.Do(func() { close(release) }) })
	o.setIO(func(op string) {
		if op == "try" {
			blocked := false
			once.Do(func() { blocked = true; close(entered) })
			if blocked {
				<-release
			}
		}
	})
	o.start()
	select {
	case <-entered:
	case <-time.After(agentWait):
		t.Fatal("시도가 안 왔다")
	}
	o.saveConfig("acct-2")
	within(t, 3*time.Second, "멎은 작업을 두고 관측 루프가 끝나고 맥박을 지운다", func() bool {
		return o.traceCount("obs_end") >= 1 && o.traceCount("beat_remove") >= 1
	})
	if o.traceCount("io_abandoned") != 1 {
		t.Fatalf("멎은 작업을 두고 간 기록 %d", o.traceCount("io_abandoned"))
	}
	o.waitPut(t, 1, "새 서버 agent 의 PUT")
}

// E8. 상태 파일은 내용이 바뀔 때만 쓴다: 서버 물러섬(경로 충돌 10분)에 걸린 대상 하나가 있어도 2.5초 동안 상태 쓰기 0.
func TestAgentObserveStateWritesOnlyOnChange(t *testing.T) {
	o := newObsRig(t)
	o.f.set(func() {
		o.f.obsPutFn = func(obsReq) *fakeReply {
			r := fdErrReply(http.StatusConflict, "obs_path_collision", nil)
			r.hdr = http.Header{model.HeaderObservations: {"1"}}
			return r
		}
	})
	o.repo("p1", "")
	o.startHeld(t)
	time.Sleep(300 * time.Millisecond)
	base := o.traceCount("obs_state")
	time.Sleep(2500 * time.Millisecond)
	if d := o.traceCount("obs_state") - base; d != 0 {
		t.Fatalf("같은 모습에 상태 쓰기 %d", d)
	}
	if s := o.obsState(); s == nil || s.WaitSince != "" {
		t.Fatalf("서버 물러섬은 최장 대기에 안 든다 %+v", s)
	}
}

// E8. 최장 대기는 이 agent 가 보낼 수 있는 대상만: 같은 주소 다른 이름 서버 둘에서 각자 제 저장소를 올렸으면 남의 저장소(NotThis)가 있어도
// 기다림이 없다.
func TestAgentObserveWaitExcludesOtherServer(t *testing.T) {
	r := newAgentRig(t)
	r.k.Tick = time.Hour
	o := newObsRigOn(t, r)
	repoA, cdA := obsGitRepo(t)
	repoB, cdB := obsGitRepo(t)
	multiServerConfig(t, o, [][3]string{{"sa", o.f.srv.URL, agentTestToken}, {"sb", o.f.srv.URL, agentTestToken}},
		map[string][2]string{cdA: {"sa", "pa"}, cdB: {"sb", "pb"}})
	o.hint(cdA, repoA, "pa", "")
	o.hint(cdB, repoB, "pb", "")
	o.start()
	stateOf := func(name string) *agentObsLive {
		var st agentState
		if b, err := os.ReadFile(agentStatePath(o.stateDir(), name)); err == nil {
			_ = json.Unmarshal(b, &st)
		}
		return st.Live.Obs
	}
	waitFor(t, "sa 가 제 것을 올리고 남의 것을 건너뜀", func() bool {
		s := stateOf("sa")
		return s != nil && s.LastAt != "" && s.NotThis > 0
	})
	waitFor(t, "sa 의 기다림 없음", func() bool { s := stateOf("sa"); return s != nil && s.WaitSince == "" })
	hold(t, 400*time.Millisecond, "남의 저장소로 기다림이 안 선다", func() bool { s := stateOf("sa"); return s != nil && s.WaitSince == "" })
}

// E9. 맥박은 agent 프로세스가 본 스위치와 그 자리를 싣는다: agent 환경의 FD_OBSERVE=0 은 켜기 파일이 있어도 off · 자리 env.
func TestAgentObserveBeatCarriesSwitch(t *testing.T) {
	o := newObsRig(t)
	o.env["FD_OBSERVE"] = "0"
	o.repo("p1", "")
	o.start()
	waitFor(t, "맥박 off(env)", func() bool {
		b, ok := o.beat(agentTestServer)
		return ok && b.State == observe.BeatOff && !b.On && b.OnBy == observe.AutoByEnv
	})
	lines := obsDoctorLines(true, observe.AutoByFile, true, readBeats(o.root), time.Now())
	if len(lines) != 2 || !strings.Contains(lines[0], "agent 환경의 FD_OBSERVE=0") {
		t.Fatalf("doctor %q", lines)
	}
	on := newObsRig(t) // 대조: 켜짐도 맥박에 실린다(빠진 칸의 영값 false 와 가른다)
	on.env["FD_OBSERVE"] = "1"
	on.repo("p1", "")
	on.start()
	waitFor(t, "맥박 켜짐(env)", func() bool {
		b, ok := on.beat(agentTestServer)
		return ok && b.State != observe.BeatOff && b.On && b.OnBy == observe.AutoByEnv
	})
}

// E11. 맥박 진척 나이는 프로세스 단조 경과다: 관측 루프가 멎은 사이 노브 시계가 1시간 뒤로 가도 serving 맥박을 더 쓰지 않는다.
func TestAgentObserveBeatProgressIsMonotonic(t *testing.T) {
	o := newObsRig(t)
	o.k.ObsOnce, o.k.ObsIOWait = 2*time.Second, time.Minute // 첫 관측(git 채집)이 기한 안에 끝날 만큼
	_, cd := o.repo("p1", "")
	o.startHeld(t)
	entered := make(chan struct{})
	release := make(chan struct{})
	var once, relOnce sync.Once
	t.Cleanup(func() { relOnce.Do(func() { close(release) }) })
	o.setIO(func(op string) {
		if op == "try" {
			blocked := false
			once.Do(func() { blocked = true; close(entered) })
			if blocked {
				<-release
			}
		}
	})
	o.advance(11 * time.Second)
	if err := writeWake(o.root, observe.Target{Dest: o.dest(), CommonDir: cd}, time.Now()); err != nil {
		t.Fatal(err)
	}
	<-entered
	o.clock.mono.Add(-int64(time.Hour))
	time.Sleep(2500 * time.Millisecond) // 진척 창(ObsOnce + ObsBeat)을 실제 시간으로 넘긴다
	b1, _ := o.beat(agentTestServer)
	time.Sleep(time.Second)
	b2, _ := o.beat(agentTestServer)
	if !b2.At.Equal(b1.At) {
		t.Fatalf("멎은 관측 루프인데 맥박이 계속 쓰였다(%s → %s, %s)", b1.At, b2.At, b2.State)
	}
	relOnce.Do(func() { close(release) })
}

// 다시 붙음은 물러섬에서 온 하한만 지운다 - 잠금 · 예산 · 최근 시도 하한은 그대로다.
func TestObsReachClearsOnlyLiftFloors(t *testing.T) {
	floor := pureMono.Add(time.Minute)
	ls := &obsLoopState{slots: map[string]*obsSlot{"lift": {retryFloor: floor, floorLift: true}, "busy": {retryFloor: floor}}}
	(&serverAgent{}).noteReach(ls, 1)
	if !ls.slots["lift"].retryFloor.IsZero() || !ls.slots["busy"].retryFloor.Equal(floor) {
		t.Fatalf("물러섬 하한 %v · 잠금 하한 %v", ls.slots["lift"].retryFloor, ls.slots["busy"].retryFloor)
	}
	if ls.slots["lift"].reachGen != 1 || ls.slots["busy"].reachGen != 1 {
		t.Fatal(fmt.Sprint("세대 사건", ls.slots))
	}
}
