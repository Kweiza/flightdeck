//go:build unix

package main

import (
	"bufio"
	"context"
	"encoding/json"
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/kweiza/flightdeck/internal/judge"
	"github.com/kweiza/flightdeck/internal/observe"
)

// 기기 관측 장부(observe.AppendLedger): 관측 경로마다 줄이 남는지(빠지는 경로 없음), agent 의 boot · send · cpu 줄, --tally 의 읽기 전용 ·
// 렌더를 잰다.

func ledgerLines(t *testing.T, root, dest string) []observe.LedgerLine {
	t.Helper()
	dir := observe.LedgerDir(root, observe.DestKey(dest))
	ents, _ := os.ReadDir(dir)
	var out []observe.LedgerLine
	for _, e := range ents {
		f, err := os.Open(filepath.Join(dir, e.Name()))
		if err != nil {
			t.Fatal(err)
		}
		sc := bufio.NewScanner(f)
		for sc.Scan() {
			var l observe.LedgerLine
			if err := json.Unmarshal(sc.Bytes(), &l); err != nil {
				t.Fatalf("깨진 장부 줄 %q", sc.Text())
			}
			out = append(out, l)
		}
		f.Close()
	}
	return out
}

func countLines(ls []observe.LedgerLine, k, kind, skip string) int {
	n := 0
	for _, l := range ls {
		if l.K == k && (kind == "" || l.Kind == kind) && (skip == "" || l.Skip == skip) {
			n++
		}
	}
	return n
}

// 빠지는 경로 없음: 요청 전 관측(Once · 미리 보기), 사람 fd observe, 훅 예약, 훅 자식이 모두 그 목적지 장부에 한 줄씩 남긴다.
func TestObsLedgerEveryPath(t *testing.T) {
	if !obsAutoPlatform {
		t.Skip("이 플랫폼은 자동 관측을 안 한다")
	}
	e, a, app := syncFixture(t)
	cd := app.cliRepo
	repo := filepath.Dir(cd)
	ctx := context.Background()
	lines := func() []observe.LedgerLine { return ledgerLines(t, e.root(), a.dest()) }

	// 요청 전 관측: 첫 쓰기는 Once(try), 둘째는 미리 보기의 신선함(skip) - 둘 다 sync.
	for _, item := range []string{"x", "y"} {
		if _, err := app.cli.Write(ctx, "pick", "/api/v1/items/"+item+"/claim", claimReq{Project: "p1"}); err != nil {
			t.Fatal(err)
		}
	}
	ls := lines()
	if countLines(ls, observe.LedgerTry, "sync", "") != 1 || countLines(ls, observe.LedgerSkip, "sync", string(observe.SkipFresh)) != 1 {
		t.Fatalf("요청 전 관측 장부 %+v", ls)
	}
	for _, l := range ls {
		if l.Trig != "cmd:pick" || l.RK != observe.LedgerRepoKey(cd) {
			t.Fatalf("요청 전 줄 %+v", l)
		}
	}
	// 사람 fd observe: try(manual).
	if code, _, _ := e.runFD(repo, e.env, "observe"); code != 0 {
		t.Fatalf("fd observe %d", code)
	}
	if n := countLines(lines(), observe.LedgerTry, "manual", ""); n != 1 {
		t.Fatalf("사람 관측 줄 %d", n)
	}
	// 훅 예약: 방금 시도한 저장소라 Gate(최근 시도)에서 빠진다 - 자식 없이 skip(hook) 한 줄.
	hook := e.app(repo, e.env)
	spawned := 0
	hook.obsSpawn = func([]string) error { spawned++; return nil }
	hook.pokeObserve("hook:post-tool")
	ls = lines()
	if spawned != 0 || countLines(ls, observe.LedgerSkip, "hook", "") != 1 {
		t.Fatalf("훅 예약 장부 (자식 %d) %+v", spawned, ls)
	}
	// 훅 자식: Once 안의 Gate(최근 시도) - skip(hook) 한 줄 더.
	if code, _, _ := e.runFD("", e.env, "observe", "--background", "--trigger", "hook:stop", "--common-dir", cd, "--deadline", "5s"); code != 3 {
		t.Fatalf("훅 자식 %d", code)
	}
	ls = lines()
	if countLines(ls, observe.LedgerSkip, "hook", string(observe.SkipRecentAttempt)) != 2 {
		t.Fatalf("훅 자식 장부 %+v", ls)
	}
	// 같은 창의 요약: 상태 기록마다 장부 줄이 있다(옛 판 섞임 0), 못 읽은 줄 0.
	agg := observe.NewLedgerAgg(time.Now().Add(-time.Hour), time.Now().Add(2*time.Minute))
	if err := observe.ReadLedger(e.root(), observe.DestKey(a.dest()), agg); err != nil {
		t.Fatal(err)
	}
	if s := agg.Finish(); s.Unledgered != 0 || s.Bad != 0 || s.SyncN != 2 || int(s.Lines) != len(ls) {
		t.Fatalf("요약 %+v", s)
	}
}

// agent: 시작하면 boot, 올리면 send(대기 · 활동), ObsCPUEvery 가 지나면 cpu, git 입장 문턱에서 빠진 미리 보기는 skip(agent).
func TestAgentObserveLedger(t *testing.T) {
	o := newObsRig(t)
	o.k.ObsCPUEvery = 5 * time.Minute
	_, cd := o.repo("p1", "")
	o.startHeld(t)
	root, dest := o.obsRoot(), o.dest()
	waitFor(t, "send 줄", func() bool { return countLines(ledgerLines(t, root, dest), observe.LedgerSend, "agent", "") >= 1 })
	ls := ledgerLines(t, root, dest)
	if countLines(ls, observe.LedgerBoot, "", "") != 1 || countLines(ls, observe.LedgerCPU, "", "") != 0 {
		t.Fatalf("시작 장부 %+v", ls)
	}
	for _, l := range ls {
		if l.K == observe.LedgerSend && (l.RK != observe.LedgerRepoKey(cd) || l.WaitMS < 0 || !strings.HasPrefix(l.Trig, "agent:")) {
			t.Fatalf("send 줄 %+v", l)
		}
	}
	// git 장부를 문턱 위로 두고 시계를 민다 - cpu 줄(5분 표본)과 git_budget 건너뜀(agent 미리 보기)이 함께 온다.
	raw, _ := json.Marshal(observe.GitLedger{Schema: 1, Events: []observe.GitEvent{{At: o.k.Wall().Add(6 * time.Minute), N: 60}}})
	if err := os.WriteFile(filepath.Join(root, "git-v1.json"), raw, 0o600); err != nil {
		t.Fatal(err)
	}
	o.advance(6 * time.Minute)
	waitFor(t, "cpu · git_budget 줄", func() bool {
		ls = ledgerLines(t, root, dest)
		return countLines(ls, observe.LedgerCPU, "", "") >= 1 && countLines(ls, observe.LedgerSkip, "agent", string(observe.SkipGitBudget)) >= 1
	})
	for _, l := range ls {
		if l.K == observe.LedgerCPU && (l.UpMS < (5*time.Minute).Milliseconds() || l.WallMS < (5*time.Minute).Milliseconds() || l.PID != os.Getpid()) {
			t.Fatalf("cpu 줄 %+v", l)
		}
	}
}

// 감사: cmd/fd 에서 observe.Gate 는 gateObs 에서만 부르고, 훅 예약(pokeObs) · agent 대상 재판정(obsTargetNow)을 부르는 함수는 장부
// 건너뜀(obsLedgerSkip)도 부른다 - Once 밖에서 끝나는 관측 갈래가 장부를 건너뛸 자리가 없다.
func TestObsLedgerSeamAudit(t *testing.T) {
	fset := token.NewFileSet()
	pkgs, err := parser.ParseDir(fset, ".", func(fi os.FileInfo) bool { return !strings.HasSuffix(fi.Name(), "_test.go") }, 0)
	if err != nil {
		t.Fatal(err)
	}
	calls := map[string]map[string]int{} // 함수 → 부른 이름 → 수
	for _, f := range pkgs["main"].Files {
		for _, d := range f.Decls {
			fd, ok := d.(*ast.FuncDecl)
			if !ok || fd.Body == nil {
				continue
			}
			m := map[string]int{}
			ast.Inspect(fd.Body, func(n ast.Node) bool {
				ce, ok := n.(*ast.CallExpr)
				if !ok {
					return true
				}
				switch fn := ce.Fun.(type) {
				case *ast.SelectorExpr:
					if x, ok := fn.X.(*ast.Ident); ok && x.Name == "observe" {
						m["observe."+fn.Sel.Name]++
					} else {
						m["."+fn.Sel.Name]++
					}
				case *ast.Ident:
					m[fn.Name]++
				}
				return true
			})
			calls[fd.Name.Name] = m
		}
	}
	var gates, seams []string
	for fn, m := range calls {
		if m["observe.Gate"] > 0 {
			gates = append(gates, fn)
		}
		if m["pokeObs"] > 0 || m[".obsTargetNow"] > 0 || m["gateObs"] > 0 {
			seams = append(seams, fn)
			if m["obsLedgerSkip"] == 0 && fn != "obsTryIO" && fn != "syncObserve" {
				t.Errorf("%s 가 Once 밖 갈래를 부르면서 장부에 안 적는다", fn)
			}
		}
	}
	slices.Sort(gates)
	slices.Sort(seams)
	if !slices.Equal(gates, []string{"gateObs"}) {
		t.Fatalf("observe.Gate 를 부르는 자리 %v - gateObs 하나여야 한다", gates)
	}
	if !slices.Equal(seams, []string{"obsTryIO", "pokeObserve", "syncObserve"}) {
		t.Fatalf("Once 밖 갈래 자리 %v", seams)
	}
	// obsTryIO 는 대상 재판정 건너뜀을 직접 적고(obsLedgerSkip), 미리 보기는 gateObs 가 적는다. syncObserve 는 gateObs 만 부른다.
	if calls["obsTryIO"]["obsLedgerSkip"] == 0 || calls["gateObs"]["obsLedgerSkip"] == 0 || calls["obsTryIO"]["observe.AppendLedger"] == 0 {
		t.Fatalf("장부 자리 %v %v", calls["obsTryIO"], calls["gateObs"])
	}
}

// T-C4: --tally 는 읽기만 한다 - 관측 뿌리가 없으면 만들지 않고, 장부가 있으면 파일 목록 · 내용이 그대로다.
func TestObserveTallyCreatesNothing(t *testing.T) {
	a := newObsFake(t)
	e := newObsEnv(t)
	e.server("a", a, tokA)
	if code, out, _ := e.runFD("", e.env, "observe", "--tally", "--days", "1"); code != 0 || !strings.Contains(out, "기기 관측 장부") ||
		!strings.Contains(out, "판정 불가") {
		t.Fatalf("--tally: %d %q", code, out)
	}
	if _, err := os.Stat(e.root()); err == nil {
		t.Fatal("--tally 가 관측 뿌리를 만들었다")
	}
	if err := observe.AppendLedger(e.root(), observe.DestKey(a.dest()), observe.SkipLine(observe.KindHook, "hook:stop", "", observe.SkipBusy,
		time.Now())); err != nil {
		t.Fatal(err)
	}
	snap := func() string {
		var b strings.Builder
		filepath.WalkDir(e.root(), func(p string, d os.DirEntry, _ error) error {
			fi, _ := d.Info()
			b.WriteString(p + " " + fi.Mode().String() + " " + fi.ModTime().String() + "\n")
			return nil
		})
		return b.String()
	}
	before := snap()
	code, out, _ := e.runFD("", e.env, "observe", "--tally", "--json")
	var got obsTallyOut
	if code != 0 || json.Unmarshal([]byte(strings.TrimSpace(out)), &got) != nil || got.Server != "a" || got.Sum.Skips[string(observe.SkipBusy)] != 1 {
		t.Fatalf("--tally --json: %d %q", code, out)
	}
	if after := snap(); after != before {
		t.Fatalf("--tally 가 파일을 바꿨다\n%s\n%s", before, after)
	}
	if code, _, _ := e.runFD("", e.env, "observe", "--tally", "--days", "11"); code != 2 {
		t.Fatal("보관 일수를 넘는 창은 사용법 오류여야 한다")
	}
}

// 렌더(골든): 분모 · 측정 불가 까닭이 줄마다 보인다.
func TestObsTallyLinesGolden(t *testing.T) {
	from := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	ag := observe.NewLedgerAgg(from, from.Add(24*time.Hour))
	add := func(l observe.LedgerLine, at time.Time) {
		l.V, l.At = observe.LedgerV, at.UnixMilli()
		b, _ := json.Marshal(l)
		ag.Add(b)
	}
	for at := from.Add(5 * time.Minute); !at.After(from.Add(24 * time.Hour)); at = at.Add(5 * time.Minute) {
		add(observe.LedgerLine{K: observe.LedgerCPU, UserMS: 3, UpMS: 300_000, WallMS: 300_000}, at)
	}
	add(observe.LedgerLine{K: observe.LedgerTry, Kind: "agent", Out: observe.OutLoaded, Load: observe.LoadAccepted, Status: 200, Git: 25}, from.Add(time.Hour))
	add(observe.LedgerLine{K: observe.LedgerSend, Kind: "agent", Active: true, WaitMS: 1500}, from.Add(time.Hour))
	add(observe.LedgerLine{K: observe.LedgerSkip, Kind: "sync", Skip: string(observe.SkipBusy)}, from.Add(2*time.Hour))
	got := strings.Join(obsTallyLines(obsTallyOut{Server: "a", Dest: "https://fd.example", Sum: ag.Finish()}), "\n")
	want := `■ 기기 관측 장부  서버 a · https://fd.example · 12-01 00:00 ~ 12-02 00:00 UTC · 덮음 1일 0시간 / 1일 0시간 (100.00%)
  줄 290 · agent 시작 0 · 상한 줄 0 · 못 읽은 줄 0 · 모르는 판 줄 0 · 장부에 없는 상태 기록 0
  시도(계기별): agent 1
  건너뜀(사유별): busy 1
  git: 합 25 · git 이 돈 분 1 · 분당 p95 25 · 최대 25 · 20 넘는 분 100.00%
  agent 올림 1 · 활동 대상 1
  요청 전 관측 1: busy 1
  서버 답 받은 시도 1 · stale_seq 0 · obs_seq_reused 0
  기준
  D1  기기 분당 git p95          25회 (분모 1분)                        ≤60회    통과
  D2  활동 대상 대기 p95           1.5초 (분모 1)                        ≤60초    판정 불가(최솟값 미달)
  D3  요청 전 관측 빠짐             100.00% · 1건 (분모 1)                ≤5%     판정 불가(최솟값 미달)
  D4  stale_seq · seq_reused 0건 (분모 1)                          =0      통과
  D5  agent 평균 CPU           0.00% (cpu 줄 287)                  <1%     통과
  판정: 판정 불가(` + judge.DevRowWait + `)`
	if got != want {
		t.Fatalf("렌더가 다르다\n--- got\n%s\n--- want\n%s", got, want)
	}
}
