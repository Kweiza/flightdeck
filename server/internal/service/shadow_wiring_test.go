package service

import (
	"context"
	"encoding/json"
	"path/filepath"
	"regexp"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/kweiza/flightdeck/internal/gitreader"
	"github.com/kweiza/flightdeck/internal/judge"
	"github.com/kweiza/flightdeck/internal/model"
)

// 관측 그림자의 배선 시험: pick 이 붙잡는 자리(단독 · 묶음 · 카드 몫), 본 버전 가르기(커밋 번호), S4 분모, 해상도 증거 시차, 나무 예정,
// 종료 예산, 배치 직렬화와 PUT 의 잠금, 맥박의 패닉. 판정 순수 함수는 judge 시험이 잰다 - 여기는 서비스가 그 재료를 제대로 넘기는가다.

// pickSum 은 역할 role 의 기기 몫을 시간대 전부 더한다.
func pickSum(tl *judge.ShadowTally, role string) judge.ShadowPickCount {
	var out judge.ShadowPickCount
	for k, c := range tl.Pick {
		if strings.HasPrefix(k, role+"/") && c != nil {
			out.Merge(*c)
		}
	}
	return out
}

// realShadow 는 실 git 리더 팩토리다(감싸기 wrap 이 있으면 그것으로 감싼다).
func realShadow(wrap func(ShadowReader) ShadowReader) ShadowReaderFactory {
	return func(r string) ShadowReader {
		var g ShadowReader = gitreader.New(r)
		if wrap != nil {
			g = wrap(g)
		}
		return g
	}
}

// S1-B1 · T-A12: pick 이 본 관측은 커밋 번호로 가른다 - 요청 전 관측처럼 pick 바로 앞(0 · 100ms · 900ms)에 커밋된 관측도 본 것이다(시계
// 창으로 빼지 않는다). 그 기기 몫은 신선 · 비교 가능 양성 1 이고, 마운트만 본 고침은 그 나이로 놓침이 된다.
func TestShadowPickSeesAnObservationCommittedJustBefore(t *testing.T) {
	for _, gap := range []time.Duration{0, 100 * time.Millisecond, 900 * time.Millisecond} {
		t.Run(gap.String(), func(t *testing.T) {
			repo, wt := newRepoWithWorktree(t, "feat")
			writeFile(t, repo, "pipeline/run.py", "v1\n")
			runGit(t, repo, "add", "-A")
			runGit(t, repo, "commit", "-q", "-m", "run")
			f := newShadowFix(t, "m1", repo, realShadow(nil))
			head := strings.TrimSpace(runGit(t, repo, "rev-parse", "HEAD"))
			f.put(t, f.dev, 1, 0, head, shWT(repo, head, "main"))
			writeFile(t, repo, "pipeline/run.py", "v2\n") // 관측 뒤에 고쳤다 - 마운트만 본다
			f.clk.step(gap)
			me := openSession(t, f.s, "p", repo, wt, "cc-1", "나")
			addItem(t, f.s, "p", "x", []string{"pipeline/run.py"}, nil)
			if _, err := f.s.Pick(ctx(), PickInput{Project: "p", SessionID: me.Session.ID, ItemID: "x"}); err != nil {
				t.Fatal(err)
			}
			f.sh.idle.Wait()
			tl := f.metrics(t)
			pc := pickSum(tl, "mount")
			if pc.Devices != 1 || pc.Fresh != 1 || pc.Superseded != 0 || tl.MountPositiveComparable != 1 || tl.Missed[judge.MissWrong] != 1 {
				t.Fatalf("간격 %s: 기기 몫 %+v · 비교 가능 %d · 놓침 %v - 신선 1 · 비교 가능 1 · wrong 1 이어야 한다", gap, pc,
					tl.MountPositiveComparable, tl.Missed)
			}
		})
	}
}

// G6: 커밋 고리가 지워져도(그 열쇠가 15분 넘게 조용해 다른 열쇠의 PUT 이 고리를 거뒀다 - 계획된 90분 정지) DB 에 유효한 행이 있으면 본 것이다.
// 「버전 없음」 · superseded 로 빼지 않고 그 나이로 기기 몫 상태를 가른다(정상 정지가 S5 결함으로 세지 않게).
func TestShadowPickAfterALongStopUsesTheRow(t *testing.T) {
	repo, wt := newRepoWithWorktree(t, "feat")
	f := newShadowFix(t, "m1", repo, realShadow(nil))
	head := strings.TrimSpace(runGit(t, repo, "rev-parse", "HEAD"))
	f.put(t, f.dev, 1, 0, head, shWT(repo, head, "main"))
	f.clk.step(90 * time.Minute)
	f.sh.noteCommit("m9", "q", judge.ShadowCommit{At: f.s.Now()}) // 다른 기기의 PUT - 조용한 열쇠의 고리를 거둔다
	f.sh.mu.Lock()
	_, kept := f.sh.rings[shadowKey{"m1", "p"}]
	f.sh.mu.Unlock()
	if kept {
		t.Fatal("90분 조용한 열쇠의 고리가 남아 있다 - 이 시험이 그 갈래를 못 잰다")
	}
	me := openSession(t, f.s, "p", repo, wt, "cc-1", "나")
	addItem(t, f.s, "p", "x", []string{"a.go"}, nil)
	if _, err := f.s.Pick(ctx(), PickInput{Project: "p", SessionID: me.Session.ID, ItemID: "x"}); err != nil {
		t.Fatal(err)
	}
	f.sh.idle.Wait()
	pc := pickSum(f.metrics(t), "mount")
	if pc.Devices != 1 || pc.Superseded != 0 || pc.Age.Count != 1 {
		t.Fatalf("고리 만료 뒤 pick: 기기 몫 %+v - 행으로 판정해야 한다(superseded 0 · 나이 표본 1)", pc)
	}
}

// S1-I4: 발자국만으로 겹친 마운트 양성은 S4 분모(git 몫이 있어야 양성)에 안 들고 footprint_positive 로 따로 센다 - 두 판정이 어긋날 수
// 없는 쌍이 분모를 묽히지 않게.
func TestShadowFootprintOnlyPositiveIsNotComparable(t *testing.T) {
	repo, wt := newRepoWithWorktree(t, "feat")
	f := newShadowFix(t, "m1", repo, realShadow(nil))
	head := strings.TrimSpace(runGit(t, repo, "rev-parse", "HEAD"))
	other := openSession(t, f.s, "p", repo, repo, "cc-2", "남")
	if err := f.s.Beat(ctx(), other.Session.ID, model.SignalTool, []string{filepath.Join(repo, "pipeline", "run.py")}); err != nil {
		t.Fatal(err)
	}
	f.put(t, f.dev, 1, 0, head, shWT(repo, head, "main"))
	me := openSession(t, f.s, "p", repo, wt, "cc-1", "나")
	addItem(t, f.s, "p", "x", []string{"pipeline/"}, nil)
	res, err := f.s.Pick(ctx(), PickInput{Project: "p", SessionID: me.Session.ID, ItemID: "x"})
	if err != nil || len(res.Overlaps) != 1 {
		t.Fatalf("발자국 겹침이 안 났다: %+v err=%v", res.Overlaps, err)
	}
	f.sh.idle.Wait()
	tl := f.metrics(t)
	if tl.FootprintPositive != 1 || tl.MountPositiveComparable != 0 || tl.Overlap["overlap/overlap"] != 1 {
		t.Fatalf("발자국만 양성 %d · 비교 가능 %d · 겹침 %v - 1 · 0 · overlap/overlap 1 이어야 한다", tl.FootprintPositive,
			tl.MountPositiveComparable, tl.Overlap)
	}
}

// S1-I2: pick 쪽 붙잡는 자리를 배선 그대로 잠근다 - 묶음 pick 도 인자를 붙잡고(작업이 돈다), 기본 브랜치 카드에는 관측 브랜치 경로를 안
// 더하며(마운트가 안 더했다), 서버에서 사라진 워크트리 카드는 obs_only, 마운트 git 축이 실패한 카드는 mount_partial 로 센다.
func TestShadowPickCaptureWiring(t *testing.T) {
	repo, wt := newRepoWithWorktree(t, "feat")
	f := newShadowFix(t, "m1", repo, realShadow(nil))
	head := strings.TrimSpace(runGit(t, repo, "rev-parse", "HEAD"))

	// 사라진 워크트리의 카드.
	goneWT := filepath.Join(repo, ".flightdeck", "worktrees", "gone") // 서버가 「사라짐」을 판정하는 자리(그 프로젝트의 워크트리 집)
	runGit(t, repo, "worktree", "add", "-q", "-b", "gone", goneWT)
	openSession(t, f.s, "p", repo, goneWT, "cc-3", "사라짐")
	runGit(t, repo, "worktree", "remove", "--force", goneWT)
	// 갈래 지점을 못 구하는 브랜치(공통 조상 없음)의 카드 - 마운트의 브랜치 축이 실패한다.
	loneWT := filepath.Join(filepath.Dir(repo), "wt-lone")
	runGit(t, repo, "worktree", "add", "-q", "-b", "lone-base", loneWT)
	runGit(t, loneWT, "checkout", "-q", "--orphan", "lone")
	runGit(t, loneWT, "rm", "-rq", "--cached", ".")
	runGit(t, loneWT, "commit", "-q", "--allow-empty", "-m", "lone")
	openSession(t, f.s, "p", repo, loneWT, "cc-4", "외톨이")

	// 기준 세션(cc-0)은 기본 브랜치 main 의 워크트리다. 관측은 그 워크트리의 changed 에 대상 경로를 싣는다 - 마운트는 기본 브랜치 카드에
	// 브랜치 경로를 안 더하므로 관측 판정도 안 더해야 none 이다.
	w := shWT(repo, head, "main")
	w["changed"] = map[string]any{"paths": []string{"pipeline/run.py"}}
	f.put(t, f.dev, 1, 0, head, w)

	me := openSession(t, f.s, "p", repo, wt, "cc-1", "나")
	addItem(t, f.s, "p", "x", []string{"pipeline/run.py"}, nil)
	addItem(t, f.s, "p", "y", []string{"docs/y.md"}, nil)
	if _, err := f.s.Pick(ctx(), PickInput{Project: "p", SessionID: me.Session.ID, ItemIDs: []string{"x", "y"}}); err != nil {
		t.Fatal(err)
	}
	f.sh.idle.Wait()
	tl := f.metrics(t)
	if tl.PickJobs["done"] != 1 {
		t.Fatalf("묶음 pick 이 판정 인자를 안 붙잡았다: pick 작업 %v", tl.PickJobs)
	}
	sum := func(prefix string) int64 {
		var n int64
		for k, v := range tl.Overlap {
			if strings.HasPrefix(k, prefix) {
				n += v
			}
		}
		return n
	}
	if tl.Overlap["none/none"] != 1 || tl.Overlap["none/overlap"] != 0 {
		t.Errorf("기본 브랜치 카드: 겹침 %v - none/none 1 이어야 한다(관측 브랜치 경로를 더하면 none/overlap)", tl.Overlap)
	}
	if sum("obs_only/") != 1 {
		t.Errorf("사라진 워크트리 카드: 겹침 %v - obs_only 1 이어야 한다", tl.Overlap)
	}
	if sum("mount_partial/") != 1 {
		t.Errorf("갈래 지점 실패 카드: 겹침 %v - mount_partial 1 이어야 한다", tl.Overlap)
	}
}

var createdAt = regexp.MustCompile(`"CreatedAt":"[^"]*"`)

// T-A13: 붙잡기는 응답을 안 바꾼다 - 켬 · 끔 · 자리 참의 pick 응답 JSON 이 바이트로 같다(실행마다 다른 경로 · 세션 id 만 자리표로 갈아).
func TestShadowPickResponseBytesAreTheSame(t *testing.T) {
	run := func(machine string, prefill bool) string {
		repo, wt := newRepoWithWorktree(t, "feat")
		f := newShadowFix(t, machine, repo, realShadow(nil))
		other := openSession(t, f.s, "p", repo, repo, "cc-2", "남")
		if err := f.s.Beat(ctx(), other.Session.ID, model.SignalTool, []string{filepath.Join(repo, "pipeline", "run.py")}); err != nil {
			t.Fatal(err)
		}
		me := openSession(t, f.s, "p", repo, wt, "cc-1", "나")
		addItem(t, f.s, "p", "x", []string{"pipeline/"}, nil)
		if prefill {
			f.sh.pickSem <- struct{}{}
		}
		res, err := f.s.Pick(ctx(), PickInput{Project: "p", SessionID: me.Session.ID, ItemID: "x"})
		if err != nil {
			t.Fatal(err)
		}
		if prefill {
			<-f.sh.pickSem
		}
		if f.sh != nil {
			f.sh.idle.Wait()
		}
		raw, err := json.Marshal(res)
		if err != nil {
			t.Fatal(err)
		}
		out := createdAt.ReplaceAllString(string(raw), `"CreatedAt":"<T>"`) // 항목 행의 생성 시각은 서비스 시계가 아니라 원장 시각이다
		for k, v := range map[string]string{wt: "<WT>", repo: "<REPO>", other.Session.ID: "<OTHER>", me.Session.ID: "<ME>"} {
			out = strings.ReplaceAll(out, k, v)
		}
		return out
	}
	off := run("", false)
	for _, c := range []struct {
		name    string
		prefill bool
	}{{"켬", false}, {"자리 참", true}, {"켬 다시", false}} {
		if got := run("m1", c.prefill); got != off {
			t.Fatalf("%s: 그림자가 응답을 바꿨다\n끔 %s\n%s %s", c.name, off, c.name, got)
		}
	}
}

// G10(S4): 해상도 산물 면제는 같은 시점의 증거로만 - `d/` 요약 마운트 양성의 미추적 목록을 T_cap 뒤 5초 안에 읽었으면 산물, 그보다 늦게
// 읽었으면(그 사이 대상 파일이 지워졌을 수 있다) 면제하지 않고 나이로 가른다.
func TestShadowArtifactNeedsTimelyEvidence(t *testing.T) {
	for _, c := range []struct {
		lag  time.Duration
		want string
	}{{0, judge.MissResolution}, {judge.ShadowArtifactLagMax + time.Second, judge.MissWrong}} {
		t.Run(c.want, func(t *testing.T) {
			repo, wt := newRepoWithWorktree(t, "feat")
			var f *shadowFix
			var armed atomic.Bool // 관측 쌍 작업의 정밀 표본이 아니라 pick 의 목록만 늦춘다
			f = newShadowFix(t, "m1", repo, realShadow(func(g ShadowReader) ShadowReader {
				return lateUntracked{ShadowReader: g, step: func() {
					if armed.Load() {
						f.clk.step(c.lag)
					}
				}}
			}))
			head := strings.TrimSpace(runGit(t, repo, "rev-parse", "HEAD"))
			writeFile(t, repo, "d/a", "x\n") // 미추적 디렉토리 - 마운트는 `d/` 로 요약한다
			f.put(t, f.dev, 1, 0, head, shWT(repo, head, "main", "d/a"))
			armed.Store(true)
			me := openSession(t, f.s, "p", repo, wt, "cc-1", "나")
			addItem(t, f.s, "p", "x", []string{"d/b"}, nil)
			res, err := f.s.Pick(ctx(), PickInput{Project: "p", SessionID: me.Session.ID, ItemID: "x"})
			if err != nil || len(res.Overlaps) != 1 {
				t.Fatalf("`d/` 요약 겹침이 안 났다: %+v err=%v", res.Overlaps, err)
			}
			f.sh.idle.Wait()
			if tl := f.metrics(t); tl.Missed[c.want] != 1 || len(tl.Missed) != 1 {
				t.Fatalf("증거 시차 %s: 놓침 %v - %s 1 이어야 한다", c.lag, tl.Missed, c.want)
			}
		})
	}
}

// lateUntracked 는 미추적 목록을 돌려주기 전에 시계를 민다(목록을 늦게 읽었다).
type lateUntracked struct {
	ShadowReader
	step func()
}

func (l lateUntracked) UntrackedUnder(ctx context.Context, wt, dir string, max int) ([]string, error) {
	files, err := l.ShadowReader.UntrackedUnder(ctx, wt, dir, max)
	l.step()
	return files, err
}

// G10(S3): 나무는 발급한 tree_paths 로 예정이 선다 - 관측 답에 나무가 없어도 예정이고, 빠진 것은 fail_obs 다(「측정 안 한 성공」이 아니다).
func TestShadowTreeIsPlannedFromTheIssuedPaths(t *testing.T) {
	var g *fakeShadowGit
	f := newShadowFix(t, "m1", "", func(string) ShadowReader { return g })
	g = baseGit(f.repo)
	at := "'2026-11-01T00:00:00.000000Z'"
	rawExec(t, f.st, `INSERT INTO project_subproject(project, name, paths, created_at, updated_at) VALUES ('p', 'board', '["board"]', `+at+`, `+at+`)`)
	f.put(t, f.dev, 1, 0, shSHA(1), shWT(f.repo, shSHA(2), "main"))
	checkAxis(t, f.metrics(t), judge.AxisTree, axisWant{planned: 1, failObs: 1})
}

// S1-I3: 종료는 예산 안에 끝난다 - 그림자 리더가 기한을 무시하고 멈춰 있어도 Service.Close 가 기다리지 않는다(기존 뒤 읽기 종료를 밀지
// 않는다).
func TestShadowCloseKeepsTheBudget(t *testing.T) {
	var g *fakeShadowGit
	f := newShadowFix(t, "m1", "", func(string) ShadowReader { return g })
	g = baseGit(f.repo)
	stuck, entered := make(chan struct{}), make(chan struct{}, 1)
	t.Cleanup(func() { close(stuck) })
	g.set(func(g *fakeShadowGit) {
		g.hook = func(ctx context.Context, call string) error {
			if call == "Worktrees" {
				entered <- struct{}{}
				<-stuck // 기한을 무시하는 멈춘 git
			}
			return nil
		}
	})
	f.putNoWait(t, f.dev, 1, 0, shSHA(1), shWT(f.repo, shSHA(2), "main"))
	<-entered
	closed := make(chan struct{})
	go func() { defer close(closed); f.s.Close(300 * time.Millisecond) }()
	select {
	case <-closed:
	case <-time.After(3 * time.Second):
		t.Fatal("종료가 예산(300ms)을 넘겨 3초 안에 안 끝났다 - 멈춘 그림자 일꾼을 기다린다")
	}
	if !strings.Contains(f.logText(), "close_budget") {
		t.Fatalf("예산을 넘긴 종료를 경고하지 않았다:\n%s", f.logText())
	}
}

// G8: 배치 직렬화 · DB 통계는 그림자 뮤텍스 밖이다 - 직렬화가 멈춰 있어도 운영 PUT(noteCommit 이 같은 뮤텍스를 쓴다)이 끝난다.
func TestShadowBatchSerializationDoesNotHoldPuts(t *testing.T) {
	var g *fakeShadowGit
	gate, entered := make(chan struct{}), make(chan struct{}, 1)
	f := newShadowFix(t, "m1", "", func(string) ShadowReader { return g }, withShadowTune(func(sh *obsShadow) {
		sh.cutHook = func() {
			select {
			case entered <- struct{}{}:
			default:
			}
			<-gate
		}
	}))
	g = baseGit(f.repo)
	f.put(t, f.dev, 1, 0, shSHA(1), shWT(f.repo, shSHA(2), "main"))
	f.clk.step(11 * time.Minute)
	beat := make(chan struct{})
	go func() { defer close(beat); f.sh.beat() }()
	<-entered
	put := make(chan struct{})
	go func() { defer close(put); f.putNoWait(t, f.dev, 2, 0, shSHA(1), shWT(f.repo, shSHA(2), "main")) }()
	select {
	case <-put:
	case <-time.After(5 * time.Second):
		close(gate)
		t.Fatal("배치 직렬화가 멈춘 동안 PUT 이 끝나지 않았다 - 직렬화가 그림자 뮤텍스 안이다")
	}
	close(gate)
	<-beat
	f.sh.idle.Wait()
}

// S1 minor 1: 맥박은 guard 안에서 돈다 - 맥박이 패닉해도 서버가 안 죽고, 잠금이 쥔 채 남지 않아 다음 PUT 이 끝난다.
func TestShadowBeatPanicIsContained(t *testing.T) {
	var g *fakeShadowGit
	var panicked atomic.Bool
	f := newShadowFix(t, "m1", "", func(string) ShadowReader { return g }, withShadowTune(func(sh *obsShadow) {
		sh.beatEvery = 5 * time.Millisecond
		sh.cutHook = func() {
			if panicked.CompareAndSwap(false, true) {
				panic("배치 직렬화 패닉")
			}
		}
	}))
	g = baseGit(f.repo)
	f.put(t, f.dev, 1, 0, shSHA(1), shWT(f.repo, shSHA(2), "main"))
	f.clk.step(11 * time.Minute)
	deadline := time.Now().Add(5 * time.Second)
	for !strings.Contains(f.logText(), `"reason":"panic"`) {
		if time.Now().After(deadline) {
			t.Fatal("맥박 패닉이 거둬지지 않았다(또는 맥박이 안 돌았다)")
		}
		time.Sleep(5 * time.Millisecond)
	}
	done := make(chan struct{})
	go func() { defer close(done); f.putNoWait(t, f.dev, 2, 0, shSHA(1), shWT(f.repo, shSHA(2), "main")) }()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("맥박 패닉 뒤 PUT 이 끝나지 않았다 - 잠금이 쥔 채 남았다")
	}
	f.sh.idle.Wait()
}

// G1 · minor: 정밀 표본도 미커밋처럼 늦게 읽으면(마운트 읽기 − 관측 > 30초) late 미실행이다 - 늦게 읽고 「다름」을 내지 않는다.
func TestShadowPreciseSampleIsLateToo(t *testing.T) {
	var g *fakeShadowGit
	f := newShadowFix(t, "m1", "", func(string) ShadowReader { return g })
	g = baseGit(f.repo)
	g.set(func(g *fakeShadowGit) {
		g.unc = map[string][]string{f.repo: {"new/"}}
		g.untracked = []string{"new/a", "new/b"}
		g.hook = func(ctx context.Context, call string) error {
			if strings.HasPrefix(call, "AheadBehind") { // 미커밋은 제때 읽고, 그 뒤 순수 축에서 40초가 흘렀다
				f.clk.step(40 * time.Second)
			}
			return nil
		}
	})
	f.put(t, f.dev, 1, 0, shSHA(1), shWT(f.repo, shSHA(2), "main", "new/a"))
	tl := f.metrics(t)
	if p := tl.Precise; p.Planned != 1 || p.NotRun[judge.NotRunLate] != 1 || p.Differ != 0 {
		t.Fatalf("늦은 정밀 표본: %+v - 예정 1 · late 1 · 다름 0 이어야 한다", p)
	}
}

// S2-I2: pick 작업은 관측 쌍 작업 뒤에 서지 않는다 - 관측 쌍 일꾼이 멈춘 git 에 걸려 있어도 pick 의 배경 읽기는 곧 돈다(버전 대조가 작업
// 기한만큼 밀리면 그 사이 들어온 관측으로 superseded 가 쌓인다).
func TestShadowPickDoesNotWaitBehindAPairJob(t *testing.T) {
	repo, wt := newRepoWithWorktree(t, "feat")
	stuck, entered := make(chan struct{}), make(chan struct{}, 1)
	var armed atomic.Bool
	f := newShadowFix(t, "m1", repo, realShadow(func(g ShadowReader) ShadowReader {
		return stallWorktrees{ShadowReader: g, stall: func() {
			if armed.CompareAndSwap(true, false) {
				entered <- struct{}{}
				<-stuck
			}
		}}
	}))
	t.Cleanup(func() { close(stuck) }) // 그림자 닫기(픽스처의 정리)보다 먼저 돈다 - 정리는 거꾸로 돈다
	head := strings.TrimSpace(runGit(t, repo, "rev-parse", "HEAD"))
	armed.Store(true)
	f.putNoWait(t, f.dev, 1, 0, head, shWT(repo, head, "main"))
	<-entered // 관측 쌍 일꾼이 멈췄다
	me := openSession(t, f.s, "p", repo, wt, "cc-1", "나")
	addItem(t, f.s, "p", "x", []string{"a.go"}, nil)
	if _, err := f.s.Pick(ctx(), PickInput{Project: "p", SessionID: me.Session.ID, ItemID: "x"}); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(5 * time.Second)
	for {
		if tl := f.metrics(t); tl.PickJobs["done"] == 1 {
			if pc := pickSum(tl, "mount"); pc.Devices != 1 || pc.Superseded != 0 {
				t.Fatalf("pick 기기 몫 %+v - 1 · superseded 0 이어야 한다", pc)
			}
			return
		}
		if time.Now().After(deadline) {
			t.Fatal("관측 쌍 작업이 멈춘 동안 pick 작업이 돌지 않았다 - 같은 일꾼 뒤에 섰다")
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// stallWorktrees 는 워크트리 목록을 읽기 전에 stall 을 부른다(관측 쌍 작업만 이 질문으로 시작한다).
type stallWorktrees struct {
	ShadowReader
	stall func()
}

func (s stallWorktrees) Worktrees(ctx context.Context) ([]gitreader.Worktree, error) {
	s.stall()
	return s.ShadowReader.Worktrees(ctx)
}
