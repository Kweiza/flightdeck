//go:build unix

package main

import (
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/kweiza/flightdeck/internal/model"
	"github.com/kweiza/flightdeck/internal/observe"
)

// fd agent 의 관측 루프를 가짜 기기 서버(관측 경로는 Bearer · 멱등 키 검사 앞에서 가른다) · 가짜 시계(Wall · Mono 를 함께 민다) · 실제 git
// 저장소로 잰다. 모든 시험 끝에 「관측 PUT 은 그 서버 항목의 기기 토큰 Bearer · 멱등 키 없음, healthz 는 자격 없음」을 공통으로 잰다.

// obsTry 기록 하나(ObsAfterTry).
type obsTried struct {
	Server, Key, Trig string
	R                 observe.Result
}

type obsRig struct {
	*agentRig
	mu     sync.Mutex
	tries  []obsTried
	trace  []string
	before func(server, key string)
	after  func(obsTried)
	git    func(server, key string) // Once 의 채집이 git 을 짓는 순간(ObsGit)
	io     func(op string)          // 떼어 낸 파일 작업의 시작(ObsIO)
	tokens []string                 // 관측 PUT 이 실어도 되는 Bearer 토큰
}

// newObsRig 는 관측 루프를 켠 agent 받침이다(켜기 파일 · 짧은 틱, 대상은 아직 없다).
func newObsRig(t *testing.T) *obsRig {
	return newObsRigOn(t, newAgentRig(t))
}

func newObsRigOn(t *testing.T, r *agentRig) *obsRig {
	o := &obsRig{agentRig: r, tokens: []string{agentTestToken}}
	r.k.ObsPlatform = true
	r.k.ObsTick, r.k.ObsBeat = 20*time.Millisecond, 20*time.Millisecond
	r.k.ObsRetarget, r.k.ObsLive, r.k.ObsIdle, r.k.ObsRetry, r.k.ObsOnce = 30*time.Second, 30*time.Second, 5*time.Minute, 5*time.Second, 15*time.Second
	r.k.ObsBeforeTry = func(server, key string) {
		o.mu.Lock()
		fn := o.before
		o.mu.Unlock()
		if fn != nil {
			fn(server, key)
		}
	}
	r.k.ObsAfterTry = func(server, key, trig string, res observe.Result) {
		tr := obsTried{server, key, trig, res}
		o.mu.Lock()
		o.tries = append(o.tries, tr)
		fn := o.after
		o.mu.Unlock()
		if fn != nil {
			fn(tr)
		}
	}
	r.k.ObsTrace = func(op string) {
		o.mu.Lock()
		o.trace = append(o.trace, op)
		o.mu.Unlock()
	}
	r.k.ObsGit = func(server, key string) {
		o.mu.Lock()
		fn := o.git
		o.mu.Unlock()
		if fn != nil {
			fn(server, key)
		}
	}
	r.k.ObsIO = func(op string) {
		o.mu.Lock()
		fn := o.io
		o.mu.Unlock()
		if fn != nil {
			fn(op)
		}
	}
	o.on(true)
	t.Cleanup(func() { o.assertObsClean(t) })
	return o
}

func (o *obsRig) obsRoot() string { return obsRoot(envOf(o.env), o.home) }

func (o *obsRig) on(on bool) {
	o.t.Helper()
	if err := setAutoObserve(o.obsRoot(), on); err != nil {
		o.t.Fatal(err)
	}
}

func (o *obsRig) dest() string {
	d, ok := AttachDest(o.f.srv.URL)
	if !ok {
		o.t.Fatal("목적지")
	}
	return d
}

// repo 는 실제 저장소 하나와 그 서버 주소(url - 비면 가짜 서버 주소)로 세션을 연 단서다.
func (o *obsRig) repo(project, url string) (repo, cd string) {
	o.t.Helper()
	repo, cd = obsGitRepo(o.t)
	o.hint(cd, repo, project, url)
	return repo, cd
}

func (o *obsRig) hint(cd, repo, project, url string) {
	o.t.Helper()
	if url == "" {
		url = o.f.srv.URL
	}
	dest, _ := AttachDest(url)
	if err := observe.WriteHint(o.obsRoot(), observe.Hint{Dest: dest, CommonDir: cd, DirID: observe.DirIdentity(cd), Project: project,
		DefaultBranch: "main", MainPath: repo, At: time.Now()}); err != nil {
		o.t.Fatal(err)
	}
}

func (o *obsRig) triesCopy() []obsTried {
	o.mu.Lock()
	defer o.mu.Unlock()
	return append([]obsTried(nil), o.tries...)
}

func (o *obsRig) traceCopy() []string {
	o.mu.Lock()
	defer o.mu.Unlock()
	return append([]string(nil), o.trace...)
}

func (o *obsRig) setBefore(fn func(server, key string)) { o.mu.Lock(); o.before = fn; o.mu.Unlock() }
func (o *obsRig) setAfter(fn func(obsTried))            { o.mu.Lock(); o.after = fn; o.mu.Unlock() }

// advance 는 가짜 시계의 벽 · 단조를 함께 민다.
func (o *obsRig) advance(d time.Duration) {
	o.clock.wall.Add(int64(d))
	o.clock.mono.Add(int64(d))
}

// waitPut 는 관측 PUT 이 n 개가 되고 agent 가 그 올림 n 개를 반영할 때까지(시계를 밀기 전에) 기다리고 n 번째 PUT 을 낸다.
func (o *obsRig) waitPut(t *testing.T, n int, what string) obsReq {
	t.Helper()
	return o.waitPutWithin(t, n, agentWait, what)
}

// waitPutWithin 은 waitPut 을 실제 시간 d 안으로 묶는다. 가짜 시계는 실제 시계 + 밀어 둔 몫이라 물러섬도 실제 시간으로 풀린다 - 「물러섬을
// 넘는다」는 그 물러섬이 스스로 풀리기 전에 올렸는지로 잰다.
func (o *obsRig) waitPutWithin(t *testing.T, n int, d time.Duration, what string) obsReq {
	t.Helper()
	end := time.Now().Add(d)
	waitFor(t, what, func() bool {
		if time.Now().After(end) {
			t.Fatalf("%s - %s 안에 안 됐다", what, d)
		}
		sent := 0
		for _, tr := range o.triesCopy() {
			if tr.R.Status != 0 { // 서버 답을 받아 반영까지 끝낸 시도(받음 · 거절 모두)
				sent++
			}
		}
		return len(o.f.obsPutsCopy()) >= n && sent >= n
	})
	return o.f.obsPutsCopy()[n-1]
}

// noPut 은 d 동안 관측 PUT 이 n 개에 머무는지 잰다.
func (o *obsRig) noPut(t *testing.T, d time.Duration, n int, what string) {
	t.Helper()
	hold(t, d, what, func() bool { return len(o.f.obsPutsCopy()) == n })
}

func (o *obsRig) beat(server string) (observe.AgentBeat, bool) {
	return readBeat(o.root, o.dest(), server)
}

func (o *obsRig) obsState() *agentObsLive { return o.state().Live.Obs }

// assertObsClean 은 공통 단정이다: 관측 PUT 은 허용 토큰의 Bearer 를 싣고 멱등 키가 없다. healthz 는 자격 없이만 온다(가짜 서버는 healthz 를
// 헤더로 가르기 전에 모두 적는다 - 관측 시험의 agent 는 스트림이 404 가 아니라 자기 healthz 를 안 부른다).
func (o *obsRig) assertObsClean(t *testing.T) {
	for _, h := range o.f.obsHzCopy() {
		if h.Auth != "" {
			t.Errorf("healthz 에 Authorization 이 실렸다")
		}
	}
	for _, p := range o.f.obsPutsCopy() {
		if p.Idem != "" {
			t.Errorf("관측 PUT 에 멱등 키가 실렸다")
		}
		if !slices.ContainsFunc(o.tokens, func(tok string) bool { return p.Auth == "Bearer "+tok }) {
			t.Errorf("관측 PUT 의 자격이 허용 토큰이 아니다")
		}
	}
}

// startHeld 는 agent 를 띄우고 첫 관측 PUT 을 기다린다.
func (o *obsRig) startHeld(t *testing.T) obsReq {
	t.Helper()
	o.start()
	return o.waitPut(t, 1, "첫 관측 PUT")
}

// 11. 켜기 + 단서 하나 + 차지 → agent 갈래 PUT 하나 이상, 맥박 serving.
func TestAgentObservesAfterCharge(t *testing.T) {
	o := newObsRig(t)
	_, cd := o.repo("p1", "")
	p := o.startHeld(t)
	if p.Trigger != "agent:fresh" && p.Trigger != "agent:resync" || p.Project != "p1" {
		t.Fatalf("첫 관측 %+v", p)
	}
	waitFor(t, "맥박 serving", func() bool {
		b, ok := o.beat(agentTestServer)
		return ok && b.State == observe.BeatServing && slices.Contains(b.Repos, observe.RepoKey(cd))
	})
	waitFor(t, "상태 줄 serving", func() bool { s := o.obsState(); return s != nil && s.State == obsStServing && s.Targets == 1 })
}

// 12. 꺼짐: PUT 0 · git 장부 없음 · 맥박은 off(훅은 자식 갈래 - 진단이 agent 의 실효 상태를 읽는다). 켜면 다음 틱 안에 agent:fresh.
func TestAgentObserveOffThenOn(t *testing.T) {
	o := newObsRig(t)
	o.on(false)
	o.repo("p1", "")
	o.start()
	waitFor(t, "상태 off", func() bool { s := o.obsState(); return s != nil && s.State == obsStOff })
	o.noPut(t, 300*time.Millisecond, 0, "꺼진 동안 PUT 0")
	if _, err := os.Stat(filepath.Join(o.obsRoot(), "git-v1.json")); err == nil {
		t.Fatal("꺼진 동안 git 장부가 생겼다")
	}
	if b, ok := o.beat(agentTestServer); !ok || b.State != observe.BeatOff || b.On || b.OnBy != observe.AutoByFile {
		t.Fatalf("꺼진 동안 맥박 %+v %v", b, ok)
	}
	o.on(true)
	if p := o.waitPut(t, 1, "켠 뒤 PUT"); p.Trigger != "agent:fresh" && p.Trigger != "agent:resync" {
		t.Fatalf("켠 뒤 %+v", p)
	}
}

// 13. 주기 · 활동.
func TestAgentObservePeriodFollowsActivity(t *testing.T) {
	t.Run("서버 30초 신호", func(t *testing.T) {
		o := newObsRig(t)
		o.f.set(func() {
			o.f.obsPutFn = func(obsReq) *fakeReply {
				return &fakeReply{status: 200, ctype: "application/json", hdr: http.Header{model.HeaderObservations: {"1"}},
					body: `{"accepted":true,"want":{"ancestry":[],"files":[]},"want_unknown":false,"next_after_s":30}`}
			}
		})
		o.repo("p1", "")
		o.startHeld(t)
		o.noPut(t, 200*time.Millisecond, 1, "주기 전")
		o.advance(31 * time.Second)
		if p := o.waitPut(t, 2, "31초 주기"); p.Trigger != "agent:tick" {
			t.Fatalf("주기 %+v", p)
		}
	})
	t.Run("소켓 없는 세션의 깨움만", func(t *testing.T) {
		o := newObsRig(t)
		repo, cd := o.repo("p1", "")
		o.startHeld(t)
		o.advance(11 * time.Second)
		tg := observe.Target{Dest: o.dest(), CommonDir: cd}
		if err := writeWake(o.root, tg, time.Now()); err != nil {
			t.Fatal(err)
		}
		if p := o.waitPut(t, 2, "깨움"); p.Trigger != "agent:wake" {
			t.Fatalf("깨움 %+v", p)
		}
		_ = repo
		o.advance(31 * time.Second)
		if p := o.waitPut(t, 3, "깨움 10분 안 = 활동 - 31초 주기"); p.Trigger != "agent:tick" {
			t.Fatalf("주기 %+v", p)
		}
	})
	t.Run("끝 표지 없이 죽은 등록은 활동이 아니다", func(t *testing.T) {
		o := newObsRig(t)
		o.repo("p1", "")
		s := o.sock("dead.sock")
		dir := o.regDir()
		k, err := regTakeTick(dir)
		if err != nil {
			t.Fatal(err)
		}
		id, _ := sockIDAt(s.path)
		if _, err := regApply(dir, regEventStart, k, sessionReg{CC: "cc-dead", FdSession: "s-dead", Socket: s.path, SockID: &id,
			Mode: "bypassPermissions", Project: "p1"}, time.Now()); err != nil {
			t.Fatal(err)
		}
		s.ln.Close() // 소켓 파일은 남고 듣는 이는 없다 - 연결 실패
		o.startHeld(t)
		o.advance(31 * time.Second)
		o.noPut(t, 400*time.Millisecond, 1, "죽은 등록만 - 31초에 0")
		o.advance(4*time.Minute + 30*time.Second)
		if p := o.waitPut(t, 2, "5분 1초 주기"); p.Trigger != "agent:tick" {
			t.Fatalf("주기 %+v", p)
		}
	})
}

// 14. 깨움: 마지막 올림 9초 뒤 Stop 깨움은 recent_attempt 뒤 10초에 올린다(주기가 아니다). 모르는 열쇠의 깨움은 대상을 다시 짓고 올린다.
func TestAgentObserveWake(t *testing.T) {
	o := newObsRig(t)
	_, cd := o.repo("p1", "")
	o.startHeld(t)
	o.advance(9 * time.Second)
	if err := writeWake(o.root, observe.Target{Dest: o.dest(), CommonDir: cd}, time.Now()); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "깨움이 recent_attempt 로 미뤄진다", func() bool {
		return slices.ContainsFunc(o.triesCopy(), func(tr obsTried) bool { return tr.R.Skip == observe.SkipRecentAttempt })
	})
	o.noPut(t, 200*time.Millisecond, 1, "10초 전")
	o.advance(2 * time.Second)
	if p := o.waitPut(t, 2, "10초 뒤 깨움"); p.Trigger != "agent:wake" {
		t.Fatalf("깨움 %+v", p)
	}
	_, cd2 := o.repo("p2", "")
	o.advance(11 * time.Second)
	if err := writeWake(o.root, observe.Target{Dest: o.dest(), CommonDir: cd2}, time.Now()); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "모르는 열쇠의 깨움 → p2 PUT", func() bool {
		return slices.ContainsFunc(o.f.obsPutsCopy(), func(p obsReq) bool { return p.Project == "p2" })
	})
}

// 15. 시계 뜀(스트림 틱을 멈춰 스트림 쪽 뜀 감지를 뗀다): 벽만 10분 → agent:fresh, observed_at 은 뜀 뒤.
func TestAgentObserveClockJump(t *testing.T) {
	r := newAgentRig(t)
	r.k.Tick = time.Hour // 스트림 · supervise 의 틱 - 관측 루프의 뜀만 잰다
	o := newObsRigOn(t, r)
	o.repo("p1", "")
	o.startHeld(t)
	o.noPut(t, 200*time.Millisecond, 1, "뜀 전")
	o.clock.wall.Add(int64(10 * time.Minute))
	jumped := o.k.Wall()
	p := o.waitPut(t, 2, "뜀 뒤")
	var b struct {
		ObservedAt string `json:"observed_at"`
	}
	_ = json.Unmarshal(p.Body, &b)
	at, err := time.Parse(time.RFC3339Nano, b.ObservedAt)
	if p.Trigger != "agent:fresh" || err != nil || at.Before(jumped.Add(-time.Second)) {
		t.Fatalf("뜀 뒤 %s %s %v (뜀 %s)", p.Trigger, b.ObservedAt, err, jumped)
	}
}

// 16. 다시 붙음.
func TestAgentObserveResync(t *testing.T) {
	t.Run("미도달 중 ready → resync", func(t *testing.T) {
		o := newObsRig(t)
		var mu sync.Mutex
		badHz := true
		o.f.set(func() { o.f.obsHzBad = func() bool { mu.Lock(); defer mu.Unlock(); return badHz } })
		o.repo("p1", "")
		o.start()
		root, dest := o.obsRoot(), o.dest()
		tg := observe.Target{Dest: dest, DestKey: observe.DestKey(dest)}
		waitFor(t, "미도달 물러섬", func() bool { return observe.LoadServerState(root, tg).Unreach.Until.After(o.k.Wall()) })
		mu.Lock()
		badHz = false
		mu.Unlock()
		o.advance(11 * time.Second) // 최근 시도 10초 겹만 비운다(미도달 30초 안)
		o.noPut(t, 200*time.Millisecond, 0, "미도달 물러섬 안")
		(<-o.f.conns).close()
		if p := o.waitPutWithin(t, 1, 5*time.Second, "ready 뒤(미도달 물러섬이 스스로 풀리기 전)"); p.Trigger != "agent:resync" {
			t.Fatalf("다시 붙음 %+v", p)
		}
	})
	t.Run("경로 충돌은 ready 세 번에도 지킨다", func(t *testing.T) {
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
		waitFor(t, "충돌 반영", func() bool {
			return slices.ContainsFunc(o.triesCopy(), func(tr obsTried) bool { return tr.R.Outcome == observe.OutPathCollision })
		})
		resyncs := func() int {
			n := 0
			for _, tr := range o.triesCopy() {
				if tr.Trig == "agent:resync" && tr.R.Skip != observe.SkipRecentAttempt {
					n++
				}
			}
			return n
		}
		for range 3 {
			o.advance(11 * time.Second)
			before := resyncs()
			(<-o.f.conns).close()
			waitFor(t, "다시 붙음 시도", func() bool { return resyncs() > before }) // ready 사건이 실제로 시도까지 갔다
		}
		o.noPut(t, 300*time.Millisecond, 1, "충돌 물러섬 안 다시 붙음")
	})
	t.Run("음성 능력 · 대상 다섯 · ready 두 번 → healthz 정확히 2", func(t *testing.T) {
		o := newObsRig(t)
		o.f.set(func() { o.f.obsCap = false })
		for i := range 5 {
			o.repo("p"+string(rune('a'+i)), "")
		}
		o.start()
		waitFor(t, "음성 능력 기억", func() bool { return o.f.obsHzCount() >= 1 })
		waitFor(t, "대상 다섯 모두 한 번씩", func() bool {
			seen := map[string]bool{}
			for _, tr := range o.triesCopy() {
				seen[tr.Key] = true
			}
			return len(seen) == 5
		})
		base := o.f.obsHzCount()
		for range 2 {
			o.advance(11 * time.Second)
			n := len(o.triesCopy())
			(<-o.f.conns).close()
			waitFor(t, "다시 붙음 시도", func() bool { return len(o.triesCopy()) >= n+5 })
		}
		time.Sleep(200 * time.Millisecond)
		if d := o.f.obsHzCount() - base; d != 2 {
			t.Fatalf("ready 두 번에 healthz %d, 정확히 2 여야 한다", d)
		}
	})
	t.Run("ready 직전 올림 · 직후 ready → 세대 뒤 하나 더", func(t *testing.T) {
		o := newObsRig(t)
		o.repo("p1", "")
		o.startHeld(t)
		(<-o.f.conns).close()
		o.advance(11 * time.Second)
		if p := o.waitPut(t, 2, "세대 뒤"); p.Trigger != "agent:resync" {
			t.Fatalf("세대 뒤 %+v", p)
		}
	})
	t.Run("물러선 A 는 notBefore 로 비키고 B 가 5초 안에 올린다", func(t *testing.T) {
		o := newObsRig(t)
		o.f.set(func() {
			o.f.obsPutFn = func(q obsReq) *fakeReply {
				if q.Project != "pa" {
					return nil
				}
				r := fdErrReply(http.StatusConflict, "obs_path_collision", nil)
				r.hdr = http.Header{model.HeaderObservations: {"1"}}
				return r
			}
		})
		o.repo("pa", "")
		o.startHeld(t)
		_, cdB := o.repo("pb", "")
		if err := writeWake(o.root, observe.Target{Dest: o.dest(), CommonDir: cdB}, time.Now()); err != nil {
			t.Fatal(err)
		}
		end := time.Now().Add(5 * time.Second)
		for !slices.ContainsFunc(o.f.obsPutsCopy(), func(p obsReq) bool { return p.Project == "pb" }) {
			if time.Now().After(end) {
				t.Fatal("B 가 5초 안에 못 올렸다")
			}
			time.Sleep(5 * time.Millisecond)
		}
	})
}

// multiServerConfig 는 servers(이름 · 주소 · 토큰)와 묶기(저장소 → 서버 · 프로젝트)로 설정을 쓴다. 같은 주소의 항목 둘은 등록이 거절하므로
// 손으로 고친 설정처럼 servers.json 을 직접 쓴다(LoadConfig 는 경고만 하고 읽는다 - 손으로 고친 설정도 agent 가 돌린다). 세션 목록 PUT 은
// 모두 받아 준다(같은 기기 id 의 서버 agent 여럿이 서로를 밀어내지 않게).
func multiServerConfig(t *testing.T, o *obsRig, servers [][3]string, binds map[string][2]string) {
	t.Helper()
	path, _ := ConfigPath(envOf(o.env), o.home)
	if err := SaveConfig(path, Config{Servers: []ServerEntry{{Name: servers[0][0], URL: servers[0][1], Account: agentTestAccount}}}); err != nil {
		t.Fatal(err)
	}
	patchServers(t, o, func(sf *serversFile) {
		sf.Servers = nil
		for _, s := range servers {
			sf.Servers = append(sf.Servers, ServerEntry{Name: s[0], URL: s[1], Account: agentTestAccount})
		}
		for cd, b := range binds {
			sf.Repos = append(sf.Repos, RepoBinding{CommonDir: cd, Server: b[0], Project: b[1]})
		}
	})
	for _, s := range servers {
		st, _ := storedTokenAt(s[1], s[2], agentTestMachine) // fd login 이 남기는 꼴 - 받은 주소의 기준 경로까지 묶는다
		if err := SaveToken(path, s[0], st); err != nil {
			t.Fatal(err)
		}
	}
	o.f.set(func() {
		o.f.putFn = func(_ int, p model.DeviceSessionsPut) *fakeReply {
			gen := p.Gen
			if gen == 0 {
				gen = 1
			}
			return jsonReply(http.StatusOK, model.DeviceSessionsResult{Gen: gen, Accepted: len(p.Sessions), Unknown: []string{},
				AliveS: model.DeviceAliveSeconds})
		}
	})
}

// patchServers 는 servers.json 을 손으로 고친다(판정 없이 - 손 편집과 같다).
func patchServers(t *testing.T, o *obsRig, mut func(*serversFile)) {
	t.Helper()
	path, _ := ConfigPath(envOf(o.env), o.home)
	raw, err := os.ReadFile(ServersPath(path))
	if err != nil {
		t.Fatal(err)
	}
	var sf serversFile
	if err := json.Unmarshal(raw, &sf); err != nil {
		t.Fatal(err)
	}
	mut(&sf)
	out, _ := json.Marshal(sf)
	if err := os.WriteFile(ServersPath(path), out, 0o600); err != nil {
		t.Fatal(err)
	}
}

// armOnce 는 server 가 key 를 고른 다음 한 번 mutate 를 부르고, 그 시도의 결과를 낸다. 고르게 하려고 깨움(dest, cd)을 하나 쓴다.
func (o *obsRig) armOnce(t *testing.T, server, dest, cd string, mutate func()) obsTried {
	key := observe.RepoKey(cd)
	t.Helper()
	var once sync.Once
	got := make(chan obsTried, 1)
	armed := false
	var mu sync.Mutex
	o.setBefore(func(s, k string) {
		if s == server && k == key {
			once.Do(func() {
				mutate()
				mu.Lock()
				armed = true
				mu.Unlock()
			})
		}
	})
	o.setAfter(func(tr obsTried) {
		mu.Lock()
		a := armed
		if a && tr.Server == server && tr.Key == key {
			armed = false
		}
		mu.Unlock()
		if a && tr.Server == server && tr.Key == key {
			got <- tr
		}
	})
	if err := writeWake(o.root, observe.Target{Dest: dest, CommonDir: cd}, time.Now()); err != nil {
		t.Fatal(err)
	}
	select {
	case tr := <-got:
		o.setBefore(nil)
		o.setAfter(nil)
		return tr
	case <-time.After(agentWait):
		t.Fatal("끼움 자리의 시도가 안 왔다")
		return obsTried{}
	}
}

// 17. 분배와 B1 장벽: 같은 주소 · 다른 이름 서버 둘은 각자 묶인 저장소만 올린다. 고른 뒤 Once 앞에서 묶기 · 기준 경로 · 토큰이 바뀌면 그
// 차례는 아무것도 보내지 않는다(healthz 도 0).
func TestAgentObserveBarrier(t *testing.T) {
	setup := func(t *testing.T) (*obsRig, string, string, string, string) {
		r := newAgentRig(t)
		r.k.Tick = time.Hour // supervise 가 설정 바뀜으로 서버 agent 를 다시 띄우지 않게 - 장벽만 잰다
		o := newObsRigOn(t, r)
		repoA, cdA := obsGitRepo(t)
		repoB, cdB := obsGitRepo(t)
		multiServerConfig(t, o, [][3]string{{"sa", o.f.srv.URL, agentTestToken}, {"sb", o.f.srv.URL, agentTestToken}},
			map[string][2]string{cdA: {"sa", "pa"}, cdB: {"sb", "pb"}})
		o.hint(cdA, repoA, "pa", "")
		o.hint(cdB, repoB, "pb", "")
		return o, cdA, cdB, repoA, repoB
	}
	t.Run("분배", func(t *testing.T) {
		o, cdA, cdB, _, _ := setup(t)
		o.start()
		waitFor(t, "둘 다 올림", func() bool {
			ok := map[string]bool{}
			for _, tr := range o.triesCopy() {
				if tr.R.Sent() {
					ok[tr.Server+tr.Key] = true
				}
			}
			return ok["sa"+observe.RepoKey(cdA)] && ok["sb"+observe.RepoKey(cdB)]
		})
		for _, tr := range o.triesCopy() {
			own := tr.Server == "sa" && tr.Key == observe.RepoKey(cdA) || tr.Server == "sb" && tr.Key == observe.RepoKey(cdB)
			if !own && tr.R.Skip != skipNotThisAgent {
				t.Fatalf("남의 저장소를 시도했다: %+v", tr)
			}
		}
	})
	check := func(t *testing.T, o *obsRig, tr obsTried, puts, hz int) {
		t.Helper()
		if tr.R.Skip != skipNotThisAgent || len(o.f.obsPutsCopy()) != puts || o.f.obsHzCount() != hz {
			t.Fatalf("장벽: %+v PUT %d→%d healthz %d→%d", tr.R, puts, len(o.f.obsPutsCopy()), hz, o.f.obsHzCount())
		}
	}
	t.Run("다시 묶기", func(t *testing.T) {
		o, cdA, _, _, _ := setup(t)
		o.start()
		waitFor(t, "A 가 a 를 올림", func() bool {
			return slices.ContainsFunc(o.triesCopy(), func(tr obsTried) bool { return tr.Server == "sa" && tr.R.Sent() })
		})
		o.advance(11 * time.Second)
		var puts, hz int
		tr := o.armOnce(t, "sa", o.dest(), cdA, func() {
			puts, hz = len(o.f.obsPutsCopy()), o.f.obsHzCount()
			patchServers(t, o, func(sf *serversFile) {
				for i := range sf.Repos {
					if sf.Repos[i].CommonDir == cdA {
						sf.Repos[i].Server = "sb"
					}
				}
			})
		})
		if tr.R.Skip != skipNotThisAgent { // B 가 그사이 a 를 올리는 것은 맞다(묶기가 B 로 갔다) - A 의 그 차례만 잰다
			t.Fatalf("다시 묶은 뒤 A 의 차례 %+v (PUT %d · healthz %d 에서)", tr.R, puts, hz)
		}
	})
	t.Run("기준 경로", func(t *testing.T) {
		r := newAgentRig(t)
		r.k.Tick = time.Hour
		o := newObsRigOn(t, r)
		o.f.set(func() { o.f.prefixes = []string{"/a", "/b"} })
		repoA, cdA := obsGitRepo(t)
		multiServerConfig(t, o, [][3]string{{"sa", o.f.srv.URL + "/a", agentTestToken}}, nil)
		o.hint(cdA, repoA, "pa", o.f.srv.URL+"/a")
		destA, _ := AttachDest(o.f.srv.URL + "/a")
		o.hint(cdA, repoA, "pa", o.f.srv.URL+"/b")
		o.start()
		waitFor(t, "A 가 /a 로 올림", func() bool {
			return slices.ContainsFunc(o.f.obsPutsCopy(), func(p obsReq) bool { return p.Prefix == "/a" })
		})
		o.advance(11 * time.Second)
		var puts, hz int
		tr := o.armOnce(t, "sa", destA, cdA, func() {
			puts, hz = len(o.f.obsPutsCopy()), o.f.obsHzCount()
			path, _ := ConfigPath(envOf(o.env), o.home) // 첫 항목의 주소는 config.json 에 있다 - 정식 쓰기로 바꾼다
			if _, err := UpdateConfig(path, func(c *Config) error { c.Servers[0].URL = o.f.srv.URL + "/b"; return nil }); err != nil {
				t.Error(err)
			}
		})
		// 토큰은 /a 에 묶였으므로 /b 로 바뀐 항목에는 저장 기기 토큰이 없다 - 장벽은 그 사유로 선다(PUT · healthz 0).
		if tr.R.Skip != observe.SkipNoDeviceToken || len(o.f.obsPutsCopy()) != puts || o.f.obsHzCount() != hz {
			t.Fatalf("장벽: %+v PUT %d→%d healthz %d→%d", tr.R, puts, len(o.f.obsPutsCopy()), hz, o.f.obsHzCount())
		}
		if slices.ContainsFunc(o.f.obsPutsCopy(), func(p obsReq) bool { return p.Prefix == "/b" }) {
			t.Fatal("옛 서버 agent 가 /b 로 보냈다")
		}
	})
	t.Run("토큰 교체", func(t *testing.T) {
		r := newAgentRig(t)
		r.k.Tick = time.Hour
		o := newObsRigOn(t, r)
		repoA, cdA := obsGitRepo(t)
		multiServerConfig(t, o, [][3]string{{"sa", o.f.srv.URL, agentTestToken}}, nil)
		o.hint(cdA, repoA, "pa", "")
		o.start()
		o.waitPut(t, 1, "첫 PUT")
		o.advance(11 * time.Second)
		tok2 := "fdd_" + strings.Repeat("U", 43)
		var puts, hz int
		tr := o.armOnce(t, "sa", o.dest(), cdA, func() {
			puts, hz = len(o.f.obsPutsCopy()), o.f.obsHzCount()
			path, _ := ConfigPath(envOf(o.env), o.home)
			origin, _ := OriginOf(o.f.srv.URL)
			if err := SaveToken(path, "sa", StoredToken{Origin: origin, Token: tok2, DeviceID: agentTestMachine}); err != nil {
				t.Error(err)
			}
		})
		check(t, o, tr, puts, hz)
	})
}

// 18. supervise 다시 띄우기: 관측 PUT 을 막아 둔 채 설정을 바꾸면 그 서버 agent 가 끝나고(막힌 PUT 은 끊긴다), 맥박 삭제는 관측 루프가 끝난
// 뒤의 마지막 쓰기이고, 새 서버 agent 가 다시 올린다.
func TestAgentObserveRestartOrder(t *testing.T) {
	o := newObsRig(t)
	o.k.ObsOnce = 10 * time.Minute // Once 의 자연 기한 · 송신 상한(10초)보다 훨씬 먼저 끊겨야 한다 - 끊김이 신호 때문인지 잰다
	o.repo("p1", "")
	held := make(chan struct{}, 1)
	var first sync.Once
	o.f.set(func() {
		o.f.obsHold = func(r *http.Request) {
			blocked := false
			first.Do(func() { blocked = true })
			if blocked {
				held <- struct{}{}
				<-r.Context().Done()
			}
		}
	})
	var slow sync.Once
	o.setAfter(func(tr obsTried) {
		if !tr.R.Sent() {
			slow.Do(func() { time.Sleep(200 * time.Millisecond) }) // 끊긴 시도 뒤 관측 루프가 늦게 끝나도 맥박 삭제는 그 뒤다
		}
	})
	o.start()
	select {
	case <-held:
	case <-time.After(agentWait):
		t.Fatal("관측 PUT 이 안 왔다")
	}
	waitFor(t, "맥박 serving", func() bool { b, ok := o.beat(agentTestServer); return ok && b.State == observe.BeatServing })
	signal := time.Now()
	o.saveConfig("acct-2") // 서버 항목이 바뀌었다 - supervise 가 다시 띄운다
	waitFor(t, "막힌 관측 PUT 이 끊긴다", func() bool { return len(o.f.obsPutsCopy()) >= 1 })
	if d := time.Since(signal); d > 5*time.Second {
		t.Fatalf("설정 바뀜 뒤 %s 에야 끊겼다 - 취소가 아니라 자연 기한이다", d)
	}
	waitFor(t, "새 서버 agent 의 PUT", func() bool { return len(o.f.obsPutsCopy()) >= 2 })
	puts := o.f.obsPutsCopy()
	if !puts[0].Canceled {
		t.Fatal("막힌 관측 PUT 이 끊기지 않았다")
	}
	if tg := puts[1].Trigger; tg != "agent:fresh" && tg != "agent:resync" {
		t.Fatalf("새 서버 agent 의 계기 %s", tg)
	}
	tr := o.traceCopy()
	end := slices.Index(tr, "obs_end")
	rm := slices.Index(tr, "beat_remove")
	if end < 0 || rm < 0 || rm < end {
		t.Fatalf("맥박 삭제가 관측 루프 끝 뒤가 아니다: %v", tr)
	}
	for _, op := range tr[end:rm] {
		if strings.HasPrefix(op, "beat:") {
			t.Fatalf("관측 루프 끝과 삭제 사이에 맥박 쓰기 %v", tr)
		}
	}
}

// 19. git 입장: 장부 45 이상이면 agent 갈래는 새로 들어가지 않고(git 0), 같은 목적지 요청 전 관측은 git_budget 이 아니다. 44 에서 다른 목적지
// 서버 agent 둘과 함께 들어간 실제 git 실행 수는 잰 값으로 남긴다(보장을 단정하지 않는다).
func TestAgentObserveGitAdmission(t *testing.T) {
	o := newObsRig(t)
	o.f.set(func() { o.f.prefixes = []string{"/x", "/y"} })
	repo, cd := obsGitRepo(t)
	repoX, cdX := obsGitRepo(t)
	repoY, cdY := obsGitRepo(t)
	multiServerConfig(t, o, [][3]string{{"main", o.f.srv.URL, agentTestToken}, {"sx", o.f.srv.URL + "/x", agentTestToken},
		{"sy", o.f.srv.URL + "/y", agentTestToken}}, map[string][2]string{cd: {"main", "p"}, cdX: {"sx", "px"}, cdY: {"sy", "py"}})
	o.hint(cd, repo, "p", "")
	o.hint(cdX, repoX, "px", o.f.srv.URL+"/x")
	o.hint(cdY, repoY, "py", o.f.srv.URL+"/y")
	ledger := func(n int64) {
		raw, _ := json.Marshal(observe.GitLedger{Schema: 1, Events: []observe.GitEvent{{At: o.k.Wall(), N: n}}})
		if err := os.WriteFile(filepath.Join(o.obsRoot(), "git-v1.json"), raw, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	ledger(45)
	o.start()
	waitFor(t, "장부 45 에서 agent 셋이 건너뜀", func() bool {
		n := 0
		for _, tr := range o.triesCopy() {
			if tr.R.Skip == observe.SkipGitBudget {
				n++
			}
		}
		return n >= 3
	})
	for _, tr := range o.triesCopy() {
		if tr.R.GitExecs != 0 || tr.R.Sent() {
			t.Fatalf("장부 45 에서 agent 가 들어갔다: %+v", tr)
		}
	}
	o.advance(6 * time.Second) // 미룬 대상의 다음 시도(ObsRetry 5초)
	ledger(44)
	var execs int64
	waitFor(t, "44 에서 셋 다 올리고 반영", func() bool {
		execs = 0
		sent := 0
		for _, tr := range o.triesCopy() {
			execs += tr.R.GitExecs
			if tr.R.Sent() {
				sent++
			}
		}
		return len(o.f.obsPutsCopy()) >= 3 && sent >= 3
	})
	t.Logf("44 에서 함께 들어간 agent 셋의 git 실행 합 %d, 장부 %d", execs, observe.LoadGitLedger(o.obsRoot()).LastMinute(o.k.Wall()))
	// 장부 45 에서 같은 목적지의 실제 요청 전 동기 관측(Client.Write 앞의 몸통)은 git_budget 이 아니고 올린다(그 문턱은 60).
	ledger(45)
	app := hookApp(t, o.env, repo, new(int32), &sync.Mutex{})
	app.cliRepo = cd
	said := app.syncObserve(t.Context(), time.Now(), "cmd:pick", "p", o.dest(), new(atomic.Bool))
	if said.r.Skip == observe.SkipGitBudget || !said.r.Sent() {
		t.Fatalf("장부 45 에서 요청 전 관측 %+v", said.r)
	}
	if ps := o.f.obsPutsCopy(); ps[len(ps)-1].Trigger != "cmd:pick" {
		t.Fatalf("요청 전 관측 PUT %+v", ps[len(ps)-1])
	}
}

// hookApp 은 상태 폴더 root 의 훅 App 이다(자식 띄우기를 센다).
func hookApp(t *testing.T, env map[string]string, repo string, spawned *int32, mu *sync.Mutex) *App {
	t.Helper()
	e := cloneEnv(env)
	e["FD_WORKTREE"] = repo
	e["PATH"] = os.Getenv("PATH")
	app := newApp(envOf(e), quietLogger(), repo, strings.NewReader(""))
	app.obsSpawn = func([]string) error { mu.Lock(); *spawned++; mu.Unlock(); return nil }
	return app
}

// 20. 점유(두 실제 상태 폴더 · 같은 토큰): 첫 세션 PUT 응답을 늦춘 동안 관측 PUT 0 · 맥박 pending · 그 사이 훅은 깨움만. 409 agent_conflict 를
// 받은 폴더는 맥박 elsewhere · 그 폴더 훅은 자식 0 · 깨움 0. 진행 중 Once 가 있을 때 재차지 신호면 그 PUT 이 끊긴다.
func TestAgentObserveOwnership(t *testing.T) {
	a := newObsRig(t)
	a.k.ObsOnce = 10 * time.Minute // 끊김이 재차지 신호 때문인지 잰다(자연 기한 · 송신 상한 10초보다 훨씬 먼저)
	b := newObsRigOn(t, newAgentRigOn(t, a.f))
	repo, cd := obsGitRepo(t)
	a.hint(cd, repo, "p1", "")
	b.hint(cd, repo, "p1", "")
	release := make(chan struct{})
	var releaseOnce sync.Once
	open := func() { releaseOnce.Do(func() { close(release) }) }
	t.Cleanup(open) // 단정이 먼저 무너져도 붙잡힌 세션 PUT 을 풀어 agent 가 내려가게(뒤에 건 정리가 먼저 돈다)
	var mu sync.Mutex
	supersedeA := false
	idOf := func(o *obsRig) string {
		raw, _ := os.ReadFile(filepath.Join(o.root, agentDirName, "id"))
		return strings.TrimSpace(string(raw))
	}
	a.f.set(func() {
		a.f.putFn = func(_ int, p model.DeviceSessionsPut) *fakeReply {
			switch p.Agent {
			case idOf(b):
				return fdErrReply(http.StatusConflict, model.CodeAgentConflict, model.AgentConflictDetail{RetryAfterS: 1})
			case idOf(a):
				<-release
				mu.Lock()
				sup := supersedeA && p.Gen != 0
				supersedeA = supersedeA && !sup
				mu.Unlock()
				if sup {
					return fdErrReply(http.StatusConflict, model.CodeAgentSuperseded, nil)
				}
				gen := p.Gen
				if gen == 0 {
					gen = 7
				}
				return jsonReply(http.StatusOK, model.DeviceSessionsResult{Gen: gen, Accepted: len(p.Sessions), Unknown: []string{},
					AliveS: model.DeviceAliveSeconds})
			}
			return nil
		}
	})
	var pendingTries atomic.Int32 // 점유 확인 전 시작한 시도 - 가짜 서버가 세션 PUT 을 붙잡은 동안 관측 요청도 줄을 서므로 PUT 수만으로는 못 잰다
	a.setIO(func(op string) {
		if op == "try" {
			pendingTries.Add(1)
		}
	})
	a.start()
	waitFor(t, "A 맥박 pending", func() bool { bt, ok := a.beat(agentTestServer); return ok && bt.State == observe.BeatPending })
	var spawned int32
	var smu sync.Mutex
	hookApp(t, a.env, repo, &spawned, &smu).pokeObserve("hook:post-tool")
	wakeDir := filepath.Join(a.root, agentDirName, relayDirName, wakeDirName)
	if ents, _ := os.ReadDir(wakeDir); len(ents) != 1 || spawned != 0 {
		t.Fatalf("pending 동안 훅: 깨움 %d 자식 %d", len(ents), spawned)
	}
	a.noPut(t, 200*time.Millisecond, 0, "점유 확인 전 관측 PUT 0")
	if n := pendingTries.Load(); n != 0 {
		t.Fatalf("점유 확인 전 관측 시도 %d, 0 이어야 한다", n)
	}
	a.setIO(nil)
	open()
	a.waitPut(t, 1, "점유 뒤 관측")

	b.start()
	waitFor(t, "B 맥박 elsewhere", func() bool { bt, ok := b.beat(agentTestServer); return ok && bt.State == observe.BeatElsewhere })
	hookApp(t, b.env, repo, &spawned, &smu).pokeObserve("hook:post-tool")
	if ents, _ := os.ReadDir(filepath.Join(b.root, agentDirName, relayDirName, wakeDirName)); len(ents) != 0 || spawned != 0 {
		t.Fatalf("진 폴더 훅: 깨움 %d 자식 %d", len(ents), spawned)
	}
	if len(b.triesCopy()) != 0 {
		t.Fatalf("진 폴더가 관측을 시도했다: %+v", b.triesCopy())
	}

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
	mu.Lock()
	supersedeA = true
	mu.Unlock()
	signal := time.Now()
	waitFor(t, "재차지 신호로 진행 중 PUT 이 끊긴다", func() bool {
		ps := a.f.obsPutsCopy()
		return len(ps) >= 2 && ps[len(ps)-1].Canceled
	})
	if d := time.Since(signal); d > 5*time.Second {
		t.Fatalf("재차지 신호 뒤 %s 에야 끊겼다 - 취소가 아니라 자연 기한이다", d)
	}
	a.f.set(func() { a.f.obsHold = nil })
}

// 21. 플랫폼 노브 거짓 → 루프 안 뜸 · platform · 맥박 · PUT 0.
func TestAgentObserveOffPlatform(t *testing.T) {
	o := newObsRig(t)
	o.k.ObsPlatform = false
	o.repo("p1", "")
	o.start()
	waitFor(t, "상태 platform", func() bool { s := o.obsState(); return s != nil && s.State == obsStPlatform })
	o.noPut(t, 300*time.Millisecond, 0, "PUT 0")
	if _, ok := o.beat(agentTestServer); ok {
		t.Fatal("맥박이 있다")
	}
}

// 22. agent 환경의 FD_URL 덮어쓰기 → env_override · PUT 0.
func TestAgentObserveEnvOverride(t *testing.T) {
	o := newObsRig(t)
	o.env["FD_URL"] = o.f.srv.URL
	o.repo("p1", "")
	o.start()
	waitFor(t, "상태 env_override", func() bool { s := o.obsState(); return s != nil && s.State == obsStEnvOverride })
	o.noPut(t, 300*time.Millisecond, 0, "PUT 0")
	if _, ok := o.beat(agentTestServer); ok {
		t.Fatal("맥박이 있다")
	}
}

// 24. 대상 재탐색은 30초(단조)에 한 번이다 - Once 의 상태 · seq 쓰기가 단서 폴더 시각을 바꿔도 더 훑지 않는다.
func TestAgentObserveRetargetCadence(t *testing.T) {
	o := newObsRig(t)
	_, cd := o.repo("p1", "")
	o.startHeld(t)
	count := func() int {
		n := 0
		for _, op := range o.traceCopy() {
			if op == "retarget" {
				n++
			}
		}
		return n
	}
	base := count()
	for i := range 2 {
		o.advance(11 * time.Second)
		if err := writeWake(o.root, observe.Target{Dest: o.dest(), CommonDir: cd}, time.Now().Add(time.Duration(i)*time.Millisecond)); err != nil {
			t.Fatal(err)
		}
		o.waitPut(t, i+2, "깨움 올림")
	}
	if n := count(); n != base {
		t.Fatalf("30초 안 재탐색 %d → %d", base, n)
	}
	o.advance(9 * time.Second)
	waitFor(t, "30초 뒤 재탐색", func() bool { return count() == base+1 })
}
