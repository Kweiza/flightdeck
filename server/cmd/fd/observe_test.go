package main

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/kweiza/flightdeck/internal/model"
	"github.com/kweiza/flightdeck/internal/observe"
)

// ── 두 서버 비노출 ──────────────────────────────────────────────────────────────────────────────────────────────────
//
// 설정에 서버 A · B 를 둘 다 두고 저장소를 A 에 묶는다. 환경 덮어쓰기(FD_URL=B · FD_TOKEN · 둘 다)가 있으면 관측은 아무 데도 안 가고,
// --all 은 저장소마다 자기 서버로만, 자기 서버의 저장 토큰으로만 간다. healthz 에는 자격이 없다.
func TestObserveNeverLeaksToTheOtherServer(t *testing.T) {
	a, b := newObsFake(t), newObsFake(t)
	e := newObsEnv(t)
	e.on() // 덮어쓰기가 막는 것을 잰다 - 꺼짐이 먼저 막지 않게
	e.server("a", a, tokA)
	e.server("b", b, tokB)
	repo1, cd1 := obsGitRepo(t)
	repo2, cd2 := obsGitRepo(t)
	e.bind(cd1, repo1, "a", a, "p1")
	e.bind(cd2, repo2, "b", b, "p2")

	for _, tc := range []struct {
		name string
		env  map[string]string
	}{
		{"FD_URL=B", e.with("FD_URL", b.srv.URL)},
		{"FD_TOKEN", e.with("FD_TOKEN", "fdd_envtoken")},
		{"FD_URL=B+FD_TOKEN", e.with("FD_URL", b.srv.URL, "FD_TOKEN", "fdd_envtoken")},
	} {
		code, out, _ := e.runFD(repo1, tc.env, "observe")
		if code != 3 || !strings.Contains(out, "덮어쓰기") {
			t.Fatalf("%s: 덮어쓰기면 건너뛰어야 한다(3): %d %q", tc.name, code, out)
		}
		// 덮어쓰기 아래의 요청 전 관측도 같다: pick 은 FD_URL 의 서버로 가지만 관측은 어디로도 안 간다.
		app := e.app(repo1, tc.env)
		if _, err := app.cli.Write(context.Background(), "pick", "/api/v1/items/x/claim", claimReq{Project: "p1"}); err != nil {
			t.Fatalf("%s: pick: %v", tc.name, err)
		}
	}
	for name, f := range map[string]*obsFake{"A": a, "B": b} {
		if n := f.count(model.ObservationsPath) + f.count("/healthz"); n != 0 {
			t.Fatalf("덮어쓰기 아래에서 서버 %s 가 관측 요청 %d 건을 받았다", name, n)
		}
	}

	code, out, _ := e.runFD(repo1, e.env, "observe", "--all")
	if code != 0 {
		t.Fatalf("--all 은 둘 다 올려야 한다: %d %q", code, out)
	}
	for name, c := range map[string]struct {
		f       *obsFake
		tok     string
		project string
	}{"A": {a, tokA, "p1"}, "B": {b, tokB, "p2"}} {
		if got := putProjects(t, c.f.requests()); !slices.Equal(got, []string{c.project}) {
			t.Fatalf("서버 %s 가 받은 관측 = %v, 자기 저장소(%s) 하나여야 한다", name, got, c.project)
		}
		for _, r := range c.f.requests() {
			switch {
			case r.Path == "/healthz" && r.Auth != "":
				t.Fatalf("서버 %s 의 healthz 에 자격이 실렸다", name)
			case r.Path == model.ObservationsPath && r.Auth != "Bearer "+c.tok:
				t.Fatalf("서버 %s 의 관측에 다른 자격이 실렸다: %q", name, r.Auth)
			}
		}
	}
}

// A 가 관측 PUT 에 같은 origin 의 다른 경로로 307 을 내면 따라가지 않는다(그 경로 요청 0).
func TestObservePutRefusesEveryRedirect(t *testing.T) {
	a := newObsFake(t)
	a.set(func(f *obsFake) {
		f.put = func(w http.ResponseWriter, r *http.Request) {
			http.Redirect(w, r, "/elsewhere/api/v1/observations", http.StatusTemporaryRedirect)
		}
	})
	e := newObsEnv(t)
	e.server("a", a, tokA)
	repo, cd := obsGitRepo(t)
	e.bind(cd, repo, "a", a, "p1")
	code, out, _ := e.runFD(repo, e.env, "observe")
	if code != 1 {
		t.Fatalf("리다이렉트는 못 올림(1)이어야 한다: %d %q", code, out)
	}
	if n := a.count("/elsewhere/api/v1/observations"); n != 0 {
		t.Fatalf("리다이렉트를 따라갔다(%d)", n)
	}
}

// ── 요청 전 동기 관측 ────────────────────────────────────────────────────────────────────────────────────────────────

// syncFixture 는 저장소 하나가 서버 a 에 묶인 App 이다(프로젝트 p1).
func syncFixture(t *testing.T) (*obsEnv, *obsFake, *App) {
	a := newObsFake(t)
	e := newObsEnv(t)
	e.on()
	e.server("a", a, tokA)
	repo, cd := obsGitRepo(t)
	e.bind(cd, repo, "a", a, "p1")
	return e, a, e.app(repo, e.env)
}

func firstAt(reqs []obsSeen, path string) (time.Time, bool) {
	for _, r := range reqs {
		if r.Path == path {
			return r.At, true
		}
	}
	return time.Time{}, false
}

// 부모 기한 2초면 관측을 안 하고(healthz · PUT 0) 원래 요청은 도착한다. 9초면 관측은 3초 하위 기한이라 PUT 이 멈춰도 claim 은 그 뒤
// 곧바로 도착한다. 부모 기한이 없으면 관측이 503 이거나 healthz 에 못 닿아도 claim 결과는 그대로다.
func TestSyncObserveKeepsTheParentDeadline(t *testing.T) {
	const claim = "/api/v1/items/x/claim"
	t.Run("2초", func(t *testing.T) {
		_, a, app := syncFixture(t)
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		res, err := app.cli.Write(ctx, "pick", claim, claimReq{Project: "p1"})
		if err != nil || !res.Sent {
			t.Fatalf("claim 이 실패했다: %v %+v", err, res)
		}
		if n := a.count("/healthz") + a.count(model.ObservationsPath); n != 0 {
			t.Fatalf("짧은 부모 기한에서 관측했다(%d)", n)
		}
	})
	t.Run("9초 · PUT 멈춤", func(t *testing.T) {
		_, a, app := syncFixture(t)
		release := make(chan struct{})
		defer close(release)
		a.set(func(f *obsFake) {
			f.put = func(w http.ResponseWriter, r *http.Request) {
				select {
				case <-release:
				case <-time.After(10 * time.Second):
				}
			}
		})
		ctx, cancel := context.WithTimeout(context.Background(), 9*time.Second)
		defer cancel()
		start := time.Now()
		res, err := app.cli.Write(ctx, "pick", claim, claimReq{Project: "p1"})
		if err != nil || !res.Sent {
			t.Fatalf("claim 이 실패했다: %v %+v", err, res)
		}
		at, ok := firstAt(a.requests(), claim)
		if !ok || a.count(model.ObservationsPath) != 1 {
			t.Fatalf("관측 PUT 1 · claim 도착이어야 한다: %v %d", ok, a.count(model.ObservationsPath))
		}
		if d := at.Sub(start); d > 4*time.Second+500*time.Millisecond {
			t.Fatalf("claim 이 %s 뒤에 도착했다 - 관측이 3초 하위 기한을 넘겼다", d)
		}
	})
	t.Run("기한 없음 · 503 · 미도달", func(t *testing.T) {
		for name, set := range map[string]func(*obsFake){
			"503": func(f *obsFake) {
				f.put = func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(http.StatusServiceUnavailable) }
			},
			"미도달": func(f *obsFake) {
				f.hz = func(w http.ResponseWriter, r *http.Request) {
					if hj, ok := w.(http.Hijacker); ok {
						c, _, _ := hj.Hijack()
						c.Close()
					}
				}
			},
		} {
			_, a, app := syncFixture(t)
			a.set(set)
			res, err := app.cli.Write(context.Background(), "pick", claim, claimReq{Project: "p1"})
			if err != nil || !res.Sent || string(res.Body) != "{}" {
				t.Fatalf("%s: claim 결과가 바뀌었다: %v %+v", name, err, res)
			}
		}
	})
}

// 관측 ctx 는 부모의 자식이다: 관측 PUT 이 서버에 **들어간 것을 확인한 뒤** 부모를 취소하면 멈춘 관측도 곧바로 그친다(제 기한 3초를
// 다 쓰지 않는다).
func TestSyncObserveFollowsParentCancel(t *testing.T) {
	_, a, app := syncFixture(t)
	release, entered := make(chan struct{}), make(chan struct{})
	defer close(release)
	a.set(func(f *obsFake) {
		f.put = func(w http.ResponseWriter, r *http.Request) {
			close(entered)
			select {
			case <-release:
			case <-r.Context().Done():
			}
		}
	})
	ctx, cancel := context.WithCancel(context.Background())
	var canceledAt time.Time
	go func() {
		select {
		case <-entered:
		case <-time.After(10 * time.Second):
		}
		canceledAt = time.Now()
		cancel()
	}()
	_, _ = app.cli.Write(ctx, "pick", "/api/v1/items/x/claim", claimReq{Project: "p1"})
	if a.count(model.ObservationsPath) != 1 || canceledAt.IsZero() {
		t.Fatalf("관측 PUT 이 서버에 들어가지 않았다(%d) - 취소를 재지 못했다", a.count(model.ObservationsPath))
	}
	if d := time.Since(canceledAt); d > time.Second {
		t.Fatalf("부모 취소 뒤에도 관측이 %s 붙들었다", d)
	}
}

// 재료 읽기(단서 · 설정)가 멈춰도 원래 요청은 관측의 절대 종료 시각(입구 + 3초)에 간다 - 관측이 어디서 멈췄든.
func TestSyncObserveSlowPlanStillLetsTheRequestThrough(t *testing.T) {
	_, a, app := syncFixture(t)
	stuck := make(chan struct{})
	defer close(stuck)
	app.obsLoadPlan = func(get func(string) (string, bool), home, cd string, now time.Time, k observe.Kind) obsPlan {
		select {
		case <-stuck:
		case <-time.After(20 * time.Second):
		}
		return loadObsPlan(get, home, cd, now, k)
	}
	for name, mk := range map[string]func() (context.Context, context.CancelFunc){
		"부모 기한 없음": func() (context.Context, context.CancelFunc) { return context.WithCancel(context.Background()) },
		"부모 9초": func() (context.Context, context.CancelFunc) {
			return context.WithTimeout(context.Background(), 9*time.Second)
		},
	} {
		ctx, cancel := mk()
		start := time.Now()
		res, err := app.cli.Write(ctx, "pick", "/api/v1/items/"+name+"/claim", claimReq{Project: "p1"})
		cancel()
		if err != nil || !res.Sent {
			t.Fatalf("%s: claim 이 실패했다: %v %+v", name, err, res)
		}
		at, ok := firstAt(a.requests(), "/api/v1/items/"+name+"/claim")
		if !ok || at.Sub(start) > syncObsMax+time.Second {
			t.Fatalf("%s: claim 이 %s 뒤에 도착했다(도착 %v)", name, at.Sub(start), ok)
		}
	}
	if n := a.count(model.ObservationsPath) + a.count("/healthz"); n != 0 {
		t.Fatalf("멈춘 관측이 기한 뒤에 서버를 불렀다(%d)", n)
	}
}

// 같은 대상은 마지막 올림 뒤 30초에 한 번이다 - 프로세스 메모가 아니라 관측 상태 파일로 잰다. 닫기 훅이 항목 둘을 pick → finish 로
// 닫아도, 사람 CLI 가 명령마다 새 프로세스여도 관측 PUT 은 1, 쓰기는 모두 도착한다.
func TestSyncObserveFreshAcrossProcesses(t *testing.T) {
	e, a, app := syncFixture(t)
	repo := filepath.Dir(app.cliRepo)
	ctx := context.Background()
	for i, item := range []string{"x", "y"} {
		if i == 1 {
			app = e.app(repo, e.env) // 다른 프로세스
		}
		if _, err := app.cli.Write(ctx, "pick", "/api/v1/items/"+item+"/claim", claimReq{Project: "p1"}); err != nil {
			t.Fatal(err)
		}
		if _, err := app.cli.Write(ctx, "finish", "/api/v1/items/"+item+"/finish", finishReq{Project: "p1"}); err != nil {
			t.Fatal(err)
		}
	}
	if n := a.count(model.ObservationsPath); n != 1 {
		t.Fatalf("관측 PUT = %d, 1 이어야 한다", n)
	}
	for _, p := range []string{"/api/v1/items/x/claim", "/api/v1/items/x/finish", "/api/v1/items/y/claim", "/api/v1/items/y/finish"} {
		if a.count(p) != 1 {
			t.Fatalf("%s 가 도착하지 않았다", p)
		}
	}
}

// 요청의 대상 프로젝트가 관측 대상과 다르면 관측하지 않는다(쓰기는 도착).
func TestSyncObserveOnlyForTheSameProject(t *testing.T) {
	_, a, app := syncFixture(t)
	ctx := context.Background()
	if _, err := app.cli.Write(ctx, CmdProjectSub, subprojectsPath("other"), struct{}{}); err != nil {
		t.Fatal(err)
	}
	if _, err := app.cli.Write(ctx, "pick", "/api/v1/items/x/claim", claimReq{Project: "other"}); err != nil {
		t.Fatal(err)
	}
	if n := a.count(model.ObservationsPath) + a.count("/healthz"); n != 0 {
		t.Fatalf("다른 프로젝트의 쓰기에 관측했다(%d)", n)
	}
	if a.count(subprojectsPath("other")) != 1 || a.count("/api/v1/items/x/claim") != 1 {
		t.Fatal("쓰기가 도착하지 않았다")
	}
	if _, err := app.cli.Write(ctx, CmdProjectSub, subprojectsPath("p1"), struct{}{}); err != nil {
		t.Fatal(err)
	}
	if n := a.count(model.ObservationsPath); n != 1 {
		t.Fatalf("같은 프로젝트의 project-sub 에 관측 PUT = %d", n)
	}
}

// 표에 든 쓰기는 관측 PUT 이 원래 요청보다 먼저다. 표 밖(note) · WithoutSync 는 PUT 0.
func TestSyncObserveOrderAndOptOut(t *testing.T) {
	_, a, app := syncFixture(t)
	ctx := context.Background()
	if _, err := app.cli.Write(ctx, "note", "/api/v1/judgments", noteReq{Project: "p1"}); err != nil {
		t.Fatal(err)
	}
	if _, err := app.cli.Write(WithoutSync(ctx), CmdLandAcquire, landingPath, landReq{Project: "p1"}); err != nil {
		t.Fatal(err)
	}
	if n := a.count(model.ObservationsPath); n != 0 {
		t.Fatalf("표 밖 · WithoutSync 쓰기에 관측했다(%d)", n)
	}
	if _, err := app.cli.Write(ctx, CmdLandAcquire, landingPath, landReq{Project: "p1"}); err != nil {
		t.Fatal(err)
	}
	reqs := a.requests()
	put := slices.IndexFunc(reqs, func(r obsSeen) bool { return r.Path == model.ObservationsPath })
	land := slices.IndexFunc(reqs[2:], func(r obsSeen) bool { return r.Path == landingPath })
	if put < 0 || land < 0 || put > land+2 {
		t.Fatalf("관측 PUT(%d)이 land(%d)보다 먼저여야 한다", put, land+2)
	}
}

// 표 감사: 소스의 모든 Client.Write 명령이 관측 표에 「관측함/안 함」으로 정해졌고(표에만 있는 유령도 없다), 모든 계기가 서버의 trigger
// 꼴을 지난다.
func TestWriteObserveTableCoversEveryWrite(t *testing.T) {
	facts := extractCmdFacts(t)
	var src, table []string
	for c := range facts.write {
		src = append(src, c)
	}
	for c := range writeObserveTrigger {
		table = append(table, c)
	}
	slices.Sort(src)
	slices.Sort(table)
	if !slices.Equal(src, table) {
		t.Fatalf("관측 표 %v 가 소스의 쓰기 명령 %v 와 다르다", table, src)
	}
	re := regexp.MustCompile(`^[a-z]{1,16}:[a-z-]{1,24}$`) // judge 의 obsTriggerRE 와 같은 꼴
	trig := append([]string{"cmd:observe"}, obsHookTriggers...)
	for _, v := range writeObserveTrigger {
		if v != "" {
			trig = append(trig, v)
		}
	}
	for _, v := range trig {
		if !re.MatchString(v) {
			t.Fatalf("계기 %q 가 서버 꼴 밖이다", v)
		}
	}
}

func TestSyncObserveBudget(t *testing.T) {
	now := time.Now()
	bg := context.Background()
	if d, ok := syncObsBudget(bg, now); !ok || d != 3*time.Second {
		t.Fatalf("기한 없음 = %s %v", d, ok)
	}
	for left, want := range map[time.Duration]time.Duration{7900 * time.Millisecond: 0, 8 * time.Second: 3 * time.Second,
		7*time.Second + 999*time.Millisecond: 0, 60 * time.Second: 3 * time.Second} {
		ctx, cancel := context.WithDeadline(bg, now.Add(left))
		d, ok := syncObsBudget(ctx, now)
		cancel()
		if d != want || ok != (want > 0) {
			t.Fatalf("남은 %s → %s %v, %s 여야 한다", left, d, ok, want)
		}
	}
}

// ── 훅 찌르기 ────────────────────────────────────────────────────────────────────────────────────────────────────────

// hookFixture 는 훅 App(자식 띄우기를 세는 가짜)이다.
func hookFixture(t *testing.T) (*obsEnv, *obsFake, string, func() *App, *atomic.Int32) {
	a := newObsFake(t)
	e := newObsEnv(t)
	e.on()
	e.server("a", a, tokA)
	repo, cd := obsGitRepo(t)
	e.bind(cd, repo, "a", a, "p1")
	var spawned atomic.Int32
	mk := func() *App {
		app := e.app(repo, e.env)
		app.obsSpawn = func(args []string) error {
			if !slices.Contains(args, "--background") || !slices.Contains(args, cd) {
				t.Errorf("자식 인자가 틀렸다: %v", args)
			}
			spawned.Add(1)
			return nil
		}
		return app
	}
	return e, a, repo, mk, &spawned
}

// 훅은 git · HTTP 를 부르지 않고 관측 상태 파일을 쓰지 않는다. 2초 안 두 번이면 자식 1, 두 훅이 동시에 찔러도 1.
func TestHookPokeTouchesNoGitNoNetworkNoState(t *testing.T) {
	if !obsAutoPlatform {
		t.Skip("이 플랫폼은 자동 관측을 안 한다")
	}
	e, a, _, mk, spawned := hookFixture(t)
	app1, app2 := mk(), mk()
	// 관측 상태 파일을 미리 둔다(바이트 불변을 잰다).
	dir := filepath.Join(e.root(), observe.DestKey(a.dest()))
	os.MkdirAll(dir, 0o700)
	srvState := filepath.Join(dir, "server-v1.json")
	os.WriteFile(srvState, []byte(`{"schema":1,"dest":"`+a.dest()+`"}`), 0o600)
	before, _ := os.ReadFile(srvState)
	marker := fakeGitMarker(t)
	n0 := len(a.requests())

	var wg sync.WaitGroup
	for _, app := range []*App{app1, app2} {
		wg.Add(1)
		go func() { defer wg.Done(); app.pokeObserve("hook:post-tool") }()
	}
	wg.Wait()
	app1.pokeObserve("hook:post-tool")
	if n := spawned.Load(); n != 1 {
		t.Fatalf("자식 = %d, 1 이어야 한다", n)
	}
	if _, err := os.Stat(marker); err == nil {
		t.Fatal("훅이 git 을 불렀다")
	}
	if len(a.requests()) != n0 {
		t.Fatal("훅이 서버를 불렀다")
	}
	if after, _ := os.ReadFile(srvState); string(after) != string(before) {
		t.Fatal("훅이 관측 서버 상태를 썼다")
	}
	if ents, _ := os.ReadDir(dir); slices.ContainsFunc(ents, func(d os.DirEntry) bool { return strings.HasSuffix(d.Name(), ".state-v1.json") }) {
		t.Fatal("훅이 관측 저장소 상태를 썼다")
	}
}

// fakeGitMarker 는 PATH 맨 앞에 불리면 표식을 남기는 가짜 git 을 둔다(이 시험 동안 - 병렬이 아니다).
func fakeGitMarker(t *testing.T) string {
	dir := t.TempDir()
	marker := filepath.Join(dir, "called")
	if err := os.WriteFile(filepath.Join(dir, "git"), []byte("#!/bin/sh\necho \"$@\" >> "+marker+"\nexit 1\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	return marker
}

// Stop 의 재진입 · 대기 갈래는 좌표를 확인하지 않았으므로 찌르지 않는다.
func TestHookStopWaitingBranchesDoNotPoke(t *testing.T) {
	_, _, repo, mk, spawned := hookFixture(t)
	app := mk()
	ctx := context.Background()
	app.hookStop(ctx, HookPayload{CWD: repo, StopHookActive: true}, nil, &strings.Builder{})
	app.hookStop(ctx, HookPayload{CWD: repo, BackgroundTasks: []hookLiveWork{{}}}, nil, &strings.Builder{})
	if n := spawned.Load(); n != 0 {
		t.Fatalf("대기 갈래가 찔렀다(%d)", n)
	}
}

// 자동 관측은 기본 꺼짐이다: 켜기 전에는 훅 자식 0 · 요청 전 관측 0(healthz · PUT 0). 사람 fd observe 는 꺼져 있어도 돈다. --on 뒤에는
// 훅 · 요청 전이 돌고, --off 뒤에는 다시 쉰다. FD_OBSERVE=0 이면 --on 해도 꺼졌다고 알린다.
func TestAutoObserveIsOptIn(t *testing.T) {
	if !obsAutoPlatform {
		t.Skip("이 플랫폼은 자동 관측을 안 한다")
	}
	e, a, repo, mk, spawned := hookFixture(t)
	if code, out, _ := e.runFD("", e.env, "observe", "--off"); code != 0 {
		t.Fatalf("--off: %d %q", code, out)
	}
	app := mk()
	app.pokeObserve("hook:session-start")
	if _, err := app.cli.Write(context.Background(), "pick", "/api/v1/items/x/claim", claimReq{Project: "p1"}); err != nil {
		t.Fatal(err)
	}
	if spawned.Load() != 0 || a.count("/healthz")+a.count(model.ObservationsPath) != 0 {
		t.Fatalf("꺼졌는데 자동 관측이 돌았다: 자식 %d · 요청 %d", spawned.Load(), a.count("/healthz")+a.count(model.ObservationsPath))
	}
	if code, out, _ := e.runFD("", e.env, "observe", "--on"); code != 0 || !strings.Contains(out, "켰다") {
		t.Fatalf("--on: %d %q", code, out)
	}
	mk().pokeObserve("hook:session-start")
	if spawned.Load() != 1 {
		t.Fatal("--on 뒤에 훅이 찌르지 않았다")
	}
	if _, err := mk().cli.Write(context.Background(), "pick", "/api/v1/items/x/claim", claimReq{Project: "p1"}); err != nil {
		t.Fatal(err)
	}
	if a.count(model.ObservationsPath) != 1 {
		t.Fatal("--on 뒤에 요청 전 관측이 돌지 않았다")
	}
	if code, _, _ := e.runFD("", e.env, "observe", "--off"); code != 0 {
		t.Fatal("--off 실패")
	}
	for _, k := range []observe.Kind{observe.KindHook, observe.KindSync} {
		if p := loadObsPlan(envOf(e.env), e.env["HOME"], filepath.Join(repo, ".git"), time.Now(), k); !p.In.Off {
			t.Fatalf("--off 뒤 자동 %d 가 켜져 있다", k)
		}
	}
	// 사람 관측은 꺼져 있어도 돈다(켜기 전에 한 저장소로 확인하는 길).
	if code, out, _ := e.runFD(repo, e.env, "observe"); code != 0 || a.count(model.ObservationsPath) != 2 {
		t.Fatalf("꺼진 채 사람 관측: %d %q PUT %d", code, out, a.count(model.ObservationsPath))
	}
	if code, out, _ := e.runFD("", e.with("FD_OBSERVE", "0"), "observe", "--on"); code != 1 || !strings.Contains(out, "FD_OBSERVE=0") {
		t.Fatalf("FD_OBSERVE=0 이면 --on 뒤에도 꺼졌다고 알려야 한다: %d %q", code, out)
	}
}

// --status 는 일반 초기화 전에 갈린다(git 0). 서버가 되비춘 message · 토큰은 상태에도 결과 줄에도 없다.
func TestObserveStatusNeedsNoGitAndEchoesNothing(t *testing.T) {
	a := newObsFake(t)
	a.set(func(f *obsFake) {
		f.put = func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set(model.HeaderObservations, "1")
			w.WriteHeader(http.StatusBadRequest)
			w.Write([]byte(`{"code":"obs_bad_field","message":"SERVERMSG fdd_echoedsecret"}`))
		}
	})
	e := newObsEnv(t)
	e.server("a", a, tokA)
	repo, cd := obsGitRepo(t)
	e.bind(cd, repo, "a", a, "p1")
	code, out, errOut := e.runFD(repo, e.env, "observe")
	if code != 1 || strings.Contains(out+errOut, "SERVERMSG") || strings.Contains(out+errOut, "fdd_") {
		t.Fatalf("못 올림 줄이 서버 글을 되비쳤다: %d %q %q", code, out, errOut)
	}
	marker := fakeGitMarker(t)
	code, out, _ = e.runFD(repo, e.env, "observe", "--status")
	if code != 0 || !strings.Contains(out, "p1") {
		t.Fatalf("--status: %d %q", code, out)
	}
	if _, err := os.Stat(marker); err == nil {
		t.Fatal("--status 가 git 을 불렀다")
	}
	if strings.Contains(out, "SERVERMSG") || strings.Contains(out, "fdd_") {
		t.Fatalf("--status 가 서버 글 · 토큰을 냈다: %q", out)
	}
}

// 백그라운드 자식도 일반 초기화 전에 갈린다 - 저장소를 git 으로 다시 풀지 않는다(좌표는 인자로만).
func TestObserveBackgroundSkipsGeneralInit(t *testing.T) {
	e := newObsEnv(t)
	_, cd := obsGitRepo(t)
	marker := fakeGitMarker(t)
	code, _, _ := e.runFD("", e.with("FD_OBSERVE", "1"), "observe", "--background", "--trigger", "hook:post-tool", "--common-dir", cd, "--deadline", "2s")
	if code != 3 {
		t.Fatalf("서버 없는 자식은 건너뜀(3)이어야 한다: %d", code)
	}
	if b, err := os.ReadFile(marker); err == nil {
		t.Fatalf("백그라운드 자식이 git 을 불렀다: %s", b)
	}
	if code, _, _ := e.runFD("", e.env, "observe", "--background", "--trigger", "cmd:pick", "--common-dir", cd); code != 2 {
		t.Fatal("훅 계기가 아니면 사용법 오류여야 한다")
	}
}

// 세션 단서: 서버에서 새로 받은 세션 응답이면 단서를 쓰고(기본 브랜치는 응답의 것), 캐시 갈래는 안 쓴다.
func TestSessionHintOnlyFromFreshResponse(t *testing.T) {
	a := newObsFake(t)
	a.set(func(f *obsFake) {
		f.other = func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/api/v1/sessions" {
				w.Write([]byte(`{"session":{"ID":"s1"},"project":{"ID":"p1","DefaultBranch":"trunk"}}`))
				return
			}
			w.Write([]byte(`{}`))
		}
	})
	e := newObsEnv(t)
	e.server("a", a, tokA)
	repo, cd := obsGitRepo(t)
	app := e.app(repo, e.env)
	if _, stale, err := app.OpenSession(context.Background(), "cc1", ""); err != nil || stale {
		t.Fatalf("세션 열기: %v %v", err, stale)
	}
	hs := observe.LoadHints(e.root(), a.dest())
	if len(hs) != 1 || hs[0].Project != "p1" || hs[0].DefaultBranch != "trunk" || hs[0].Real != cd || hs[0].MainPath != repo ||
		hs[0].DirID == "" || hs[0].DirID != observe.DirIdentity(cd) {
		t.Fatalf("단서 = %+v", hs)
	}
	os.RemoveAll(filepath.Join(e.root(), observe.DestKey(a.dest())))
	a.srv.Close()
	if _, stale, err := app.OpenSession(context.Background(), "cc1", ""); err != nil || !stale {
		t.Fatalf("캐시 갈래여야 한다: %v %v", err, stale)
	}
	if hs := observe.LoadHints(e.root(), a.dest()); len(hs) != 0 {
		t.Fatalf("캐시 갈래가 단서를 썼다: %+v", hs)
	}
}

// 실제 서버 e2e: 설정의 저장 토큰(계정 기기 토큰)으로 연 세션이 단서를 남기고, `fd observe` 한 번이 이 판의 서버에 200 으로 적재된다.
func TestObserveCLIAgainstTheRealServer(t *testing.T) {
	h, dev := newSubprojectOwnerHarness(t)
	e := &obsEnv{t: t, env: cloneEnv(h.env), state: h.state}
	delete(e.env, "FD_URL")
	delete(e.env, "FD_TOKEN")
	srv := &obsFake{t: t, srv: h.srv}
	if _, err := UpdateConfig(e.cfgPath(), func(c *Config) error {
		c.Servers = append(c.Servers, ServerEntry{Name: "h", URL: h.srv.URL})
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if err := SaveToken(e.cfgPath(), "h", StoredToken{Origin: srv.origin(), Token: dev}); err != nil {
		t.Fatal(err)
	}
	repo, _ := obsGitRepo(t)
	if code, out, errOut := e.runFD(repo, e.env, "open"); code != 0 {
		t.Fatalf("fd open: %d %q %q", code, out, errOut)
	}
	if hs := observe.LoadHints(e.root(), srv.dest()); len(hs) != 1 || hs[0].Project != h.project {
		t.Fatalf("세션 단서 = %+v", hs)
	}
	code, out, errOut := e.runFD(repo, e.env, "observe")
	if code != 0 || !strings.Contains(out, "관측 올림") {
		t.Fatalf("fd observe: %d %q %q", code, out, errOut)
	}
	var n int
	if err := h.st.DB().QueryRow(`SELECT count(*) FROM observation_repo WHERE project = $1`, h.project).Scan(&n); err != nil || n != 1 {
		t.Fatalf("적재 행 %d %v", n, err)
	}
	// 64 KiB 를 넘는 정상 want: 서브 프로젝트 정의 100 개 × 범위 경로 32 개면 응답의 tree_paths 가 100 KiB 쯤이다. 송신은 성공 응답을 오류
	// 상한(64 KiB)으로 자르지 않고 풀어 「관측 올림」이고, 나무 경로를 다 받는다.
	at := time.Now().UTC().Format("2006-01-02T15:04:05.000000Z")
	for i := range 100 {
		var paths []string
		for j := range 32 {
			paths = append(paths, fmt.Sprintf(`"svc-%03d/component-%02d/long-enough-dir"`, i, j))
		}
		if _, err := h.st.DB().Exec(`INSERT INTO project_subproject(project, name, paths, created_at, updated_at) VALUES ($1, $2, $3, $4, $4)`,
			h.project, fmt.Sprintf("sub-%03d", i), "["+strings.Join(paths, ",")+"]", at); err != nil {
			t.Fatalf("정의 넣기: %v", err)
		}
	}
	code, out, errOut = e.runFD(repo, e.env, "observe")
	if code != 0 || !strings.Contains(out, "관측 올림") {
		t.Fatalf("큰 want: %d %q %q", code, out, errOut)
	}
	tg := observe.Target{Dest: srv.dest(), DestKey: observe.DestKey(srv.dest()), Project: h.project}
	ents, _ := os.ReadDir(filepath.Join(e.root(), tg.DestKey))
	var st observe.RepoState
	for _, d := range ents {
		if strings.HasSuffix(d.Name(), ".state-v1.json") {
			raw, _ := os.ReadFile(filepath.Join(e.root(), tg.DestKey, d.Name()))
			if err := json.Unmarshal(raw, &st); err != nil {
				t.Fatal(err)
			}
		}
	}
	if st.TreePaths == nil || len(*st.TreePaths) != 3200 {
		t.Fatalf("받은 나무 경로 %v", st.TreePaths != nil)
	}
}
