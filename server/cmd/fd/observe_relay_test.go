//go:build unix

package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/kweiza/flightdeck/internal/observe"
)

// 훅 → fd agent 넘기기(observe_seam.go 의 pokeObserve). 맥박은 손으로 둔다 - agent 없이 훅만 잰다.

// relayFixture 는 훅 받침(hookFixture)과 그 대상, 그 상태 폴더의 relay 폴더 둘(agent 가 만드는 것과 같은 잰 폴더)이다.
func relayFixture(t *testing.T) (e *obsEnv, tg observe.Target, mk func() *App, spawned *atomic.Int32) {
	t.Helper()
	if !obsAutoPlatform {
		t.Skip("이 플랫폼은 자동 관측을 안 한다")
	}
	e, a, repo, mk, spawned := hookFixture(t)
	p := loadObsPlan(envOf(e.env), e.env["HOME"], filepath.Join(repo, ".git"), time.Now(), observe.KindHook)
	tg, skip, _ := observe.JudgeTarget(p.In)
	if skip != "" {
		t.Fatalf("대상 %s", skip)
	}
	_ = a
	for _, sub := range []string{beatDirName, wakeDirName} {
		if _, err := privateDir(e.state, agentDirName, relayDirName, sub); err != nil {
			t.Fatal(err)
		}
	}
	return e, tg, mk, spawned
}

func putBeat(t *testing.T, e *obsEnv, b observe.AgentBeat) string {
	t.Helper()
	d, err := openPrivDir(e.state, agentDirName, relayDirName, beatDirName)
	if err != nil {
		t.Fatal(err)
	}
	defer d.close()
	raw, _ := json.Marshal(b)
	if err := d.writeAtomic(observe.BeatName(b.Dest, b.Server), raw); err != nil {
		t.Fatal(err)
	}
	return filepath.Join(d.path, observe.BeatName(b.Dest, b.Server))
}

func servingBeat(tg observe.Target, age time.Duration) observe.AgentBeat {
	return observe.AgentBeat{Schema: observe.BeatSchema, Dest: tg.Dest, Server: tg.ServerName, State: observe.BeatServing, PID: 1,
		At: time.Now().Add(-age), Repos: []string{observe.RepoKey(tg.CommonDir)}}
}

func wakePath(e *obsEnv, tg observe.Target) string {
	return filepath.Join(e.state, agentDirName, relayDirName, wakeDirName, observe.WakeName(tg.Dest, observe.RepoKey(tg.CommonDir)))
}

// countSeams 는 이 시험 동안 훅 예약 · Gate 재료 읽기의 부름 수를 센다.
func countSeams(t *testing.T) (pokes, peeks *atomic.Int32) {
	pokes, peeks = &atomic.Int32{}, &atomic.Int32{}
	op, ok := pokeObs, peekObs
	pokeObs = func(root string, t observe.Target, now time.Time) (observe.Skip, error) {
		pokes.Add(1)
		return op(root, t, now)
	}
	peekObs = func(root string, t observe.Target, k observe.Kind, re bool, now time.Time) observe.GateInput {
		peeks.Add(1)
		return ok(root, t, k, re, now)
	}
	t.Cleanup(func() { pokeObs, peekObs = op, ok })
	return pokes, peeks
}

// 6 · 23. serving 맥박이 이 저장소를 맡았으면: 자식 0 · 깨움 파일 바뀜 · 훅 예약 · Gate 재료 읽기 0 · poke-v1.json 바이트 그대로.
func TestHookHandsOffToServingAgent(t *testing.T) {
	e, tg, mk, spawned := relayFixture(t)
	pokes, peeks := countSeams(t)
	putBeat(t, e, servingBeat(tg, time.Second))
	pokeFile := filepath.Join(e.root(), tg.DestKey, "poke-v1.json")
	os.MkdirAll(filepath.Dir(pokeFile), 0o700)
	os.WriteFile(pokeFile, []byte(`{"schema":1,"dest":"x","repos":{}}`), 0o600)
	before, _ := os.ReadFile(pokeFile)
	mk().pokeObserve("hook:post-tool")
	if spawned.Load() != 0 || pokes.Load() != 0 || peeks.Load() != 0 {
		t.Fatalf("넘김 갈래: 자식 %d · 예약 %d · Gate 읽기 %d", spawned.Load(), pokes.Load(), peeks.Load())
	}
	if after, _ := os.ReadFile(pokeFile); string(after) != string(before) {
		t.Fatal("넘김 갈래가 poke-v1.json 을 바꿨다")
	}
	d, _ := openPrivDir(e.state, agentDirName, relayDirName, wakeDirName)
	defer d.close()
	w, ok := readWakeIn(d, observe.WakeName(tg.Dest, observe.RepoKey(tg.CommonDir)))
	if !ok || time.Since(w.At) > time.Minute {
		t.Fatalf("깨움 파일 %+v %v", w, ok)
	}
}

// 23. 넘기지 않는 갈래: 16초 낡은 맥박 · 맥박 없이 agent 잠금만(옛 agent) · 맥박 폴더가 심볼릭 · 남에게 열린 맥박 파일 → 자식 하나.
func TestHookFallsBackToChild(t *testing.T) {
	cases := map[string]func(t *testing.T, e *obsEnv, tg observe.Target){
		"16초 낡은 맥박": func(t *testing.T, e *obsEnv, tg observe.Target) { putBeat(t, e, servingBeat(tg, 16*time.Second)) },
		"맥박 없이 agent 잠금만": func(t *testing.T, e *obsEnv, tg observe.Target) {
			os.RemoveAll(filepath.Join(e.state, agentDirName, relayDirName))
			if err := os.WriteFile(filepath.Join(e.state, agentDirName, "lock"), nil, 0o600); err != nil {
				t.Fatal(err)
			}
		},
		"맥박 폴더가 심볼릭": func(t *testing.T, e *obsEnv, tg observe.Target) {
			real := t.TempDir()
			os.Chmod(real, 0o700)
			raw, _ := json.Marshal(servingBeat(tg, time.Second))
			os.WriteFile(filepath.Join(real, observe.BeatName(tg.Dest, tg.ServerName)), raw, 0o600)
			dir := filepath.Join(e.state, agentDirName, relayDirName, beatDirName)
			os.RemoveAll(dir)
			if err := os.Symlink(real, dir); err != nil {
				t.Fatal(err)
			}
		},
		"남에게 열린 맥박 파일": func(t *testing.T, e *obsEnv, tg observe.Target) {
			p := putBeat(t, e, servingBeat(tg, time.Second))
			if err := os.Chmod(p, 0o644); err != nil {
				t.Fatal(err)
			}
		},
	}
	for name, setup := range cases {
		t.Run(name, func(t *testing.T) {
			e, tg, mk, spawned := relayFixture(t)
			setup(t, e, tg)
			mk().pokeObserve("hook:post-tool")
			if n := spawned.Load(); n != 1 {
				t.Fatalf("자식 %d, 1 이어야 한다", n)
			}
			if _, err := os.Stat(wakePath(e, tg)); err == nil {
				t.Fatal("넘기지 않는 갈래가 깨움을 썼다")
			}
		})
	}
}

// 20 · 5. elsewhere 맥박: 자식 0 · 깨움 0.
func TestHookSilentWhenAgentIsElsewhere(t *testing.T) {
	e, tg, mk, spawned := relayFixture(t)
	b := servingBeat(tg, time.Second)
	b.State, b.Repos = observe.BeatElsewhere, []string{}
	putBeat(t, e, b)
	mk().pokeObserve("hook:post-tool")
	if _, err := os.Stat(wakePath(e, tg)); spawned.Load() != 0 || err == nil {
		t.Fatalf("elsewhere: 자식 %d · 깨움 있음 %v", spawned.Load(), err == nil)
	}
}

// 7. 깨움 기록: 서로 다른 저장소 둘을 동시에 쓰면 둘 다 남는다 · 0.98 꼴로 poke-v1.json 을 다시 써도 깨움 파일 그대로 · 깨움 폴더에 못 쓰면
// 자식 갈래.
func TestWakeWritesAreIndependent(t *testing.T) {
	e, tg, mk, spawned := relayFixture(t)
	other := tg
	other.CommonDir = "/elsewhere/.git"
	var wg sync.WaitGroup
	for _, x := range []observe.Target{tg, other} {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if err := writeWake(e.state, x, time.Now()); err != nil {
				t.Error(err)
			}
		}()
	}
	wg.Wait()
	d, _ := openPrivDir(e.state, agentDirName, relayDirName, wakeDirName)
	if !slicesHave(d, observe.WakeName(tg.Dest, observe.RepoKey(tg.CommonDir)), observe.WakeName(tg.Dest, observe.RepoKey(other.CommonDir))) {
		t.Fatal("동시에 쓴 깨움 둘이 다 남지 않았다")
	}
	before, _ := os.ReadFile(wakePath(e, tg))
	if _, err := observe.Poke(e.root(), tg, time.Now()); err != nil { // 0.98 훅의 예약(poke-v1.json 을 다시 쓴다)
		t.Fatal(err)
	}
	if after, _ := os.ReadFile(wakePath(e, tg)); string(after) != string(before) {
		t.Fatal("poke-v1.json 쓰기가 깨움을 바꿨다")
	}
	d.close()
	// 깨움 폴더에 못 쓴다 → 자식(새 받침 - 위 예약이 60초 간격을 먹었다).
	e2, tg2, mk2, spawned2 := relayFixture(t)
	putBeat(t, e2, servingBeat(tg2, time.Second))
	wd := filepath.Join(e2.state, agentDirName, relayDirName, wakeDirName)
	if err := os.Chmod(wd, 0); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.Chmod(wd, 0o700) })
	mk2().pokeObserve("hook:post-tool")
	if spawned2.Load() != 1 {
		t.Fatalf("깨움을 못 쓰면 자식이어야 한다: %d", spawned2.Load())
	}
	_, _ = mk, spawned
}

func slicesHave(d *privDir, names ...string) bool {
	got, err := d.names()
	if err != nil {
		return false
	}
	for _, n := range names {
		found := false
		for _, g := range got {
			found = found || g == n
		}
		if !found {
			return false
		}
	}
	return true
}
