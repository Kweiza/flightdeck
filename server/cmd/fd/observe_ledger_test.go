//go:build unix

package main

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"go/ast"
	"go/parser"
	"go/token"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/kweiza/flightdeck/internal/judge"
	"github.com/kweiza/flightdeck/internal/model"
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
		if l.Trig != "cmd:pick" || l.RK != observe.LedgerRepoKey(cd) || l.Scope != judge.DeviceScopeOps {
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
	s := agg.Finish()
	if ops := s.Scopes[judge.DeviceScopeOps]; s.Unledgered != 0 || s.Mixed != 0 || s.Bad != 0 || s.ReadFailed != 0 || ops == nil || ops.SyncN != 2 ||
		int(s.Lines) != len(ls) {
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
		if l.K == observe.LedgerSend && (l.RK != observe.LedgerRepoKey(cd) || l.WaitMS < 0 || !strings.HasPrefix(l.Trig, "agent:") ||
			l.Scope != judge.DeviceScopeOps) {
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
// 건너뜀(obsLedgerSkip)도 부른다 - Once 밖에서 끝나는 관측 갈래가 장부를 건너뛸 자리가 없다. 장부 쓰기는 obsLedgerAppend 한 자리를 지난다
// (observe.AppendLedger 를 바로 부르는 함수 0). 요청 전 관측은 부모 기한이 모자라도 같은 몸통(syncObserve)을 한 번 돌리고, 그 몸통은 읽은
// 뒤 기한을 보고 그냥 돌아가지 않으며(기한 빠짐은 Once 가 적는다), 기다림을 접은 쪽과 claim 하나를 다툰다.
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
		if m["observe.AppendLedger"] > 0 {
			t.Errorf("%s 가 장부를 obsLedgerAppend 밖에서 쓴다", fn)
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
	if calls["obsTryIO"]["obsLedgerSkip"] == 0 || calls["gateObs"]["obsLedgerSkip"] == 0 || calls["obsTryIO"]["obsLedgerAppend"] == 0 {
		t.Fatalf("장부 자리 %v %v", calls["obsTryIO"], calls["gateObs"])
	}
	// G3: 몸통은 한 자리에서만 돌고 기한을 보고 먼저 돌아가지 않는다. 미확인 한 줄과 몸통의 줄은 claim 하나를 다툰다(중복 없음).
	if ob, so := calls["observeBefore"], calls["syncObserve"]; ob[".syncObserve"] != 1 || ob[".obsLedgerUnconfirmed"] != 1 ||
		ob[".CompareAndSwap"] != 1 || so[".CompareAndSwap"] != 1 || so[".Err"] != 0 {
		t.Fatalf("요청 전 관측의 기한 갈래 %v %v", ob, so)
	}
}

// T-C4: --tally 는 읽기만 한다 - 관측 뿌리가 없으면 만들지 않고, 장부가 있으면 파일 목록 · 내용이 그대로다. 판정 불가는 0 이 아닌 종료 코드다.
func TestObserveTallyCreatesNothing(t *testing.T) {
	a := newObsFake(t)
	e := newObsEnv(t)
	e.server("a", a, tokA)
	if code, out, _ := e.runFD("", e.env, "observe", "--tally", "--days", "1"); code != obsTallyUndecided || !strings.Contains(out, "기기 관측 장부") ||
		!strings.Contains(out, "판정 불가") {
		t.Fatalf("--tally: %d %q", code, out)
	}
	if _, err := os.Stat(e.root()); err == nil {
		t.Fatal("--tally 가 관측 뿌리를 만들었다")
	}
	// 줄 시각은 창 끝(--tally 의 지금)보다 확실히 앞이다 - 같은 밀리초면 창 끝 경계에 걸려 흔들린다.
	if err := observe.AppendLedger(e.root(), observe.DestKey(a.dest()), observe.SkipLine(observe.KindHook, "hook:stop", "", "p1", observe.SkipBusy,
		time.Now().Add(-time.Minute))); err != nil {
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
	if code != obsTallyUndecided || json.Unmarshal([]byte(strings.TrimSpace(out)), &got) != nil || got.Server != "a" ||
		got.Sum.Skips[string(observe.SkipBusy)] != 1 || got.Sum.Verdict != judge.VerdictUndecided {
		t.Fatalf("--tally --json: %d %q", code, out)
	}
	if after := snap(); after != before {
		t.Fatalf("--tally 가 파일을 바꿨다\n%s\n%s", before, after)
	}
	for _, days := range []string{"-1", strconv.Itoa(judge.ShadowReadDaysMax + 1)} {
		if code, _, _ := e.runFD("", e.env, "observe", "--tally", "--days", days); code != obsTallyUsage {
			t.Fatalf("--days %s 는 사용법 오류여야 한다(%d)", days, code)
		}
	}
	if code, _, _ := e.runFD("", e.env, "observe", "--tally", "--days", strconv.Itoa(judge.ShadowReadDaysMax)); code == obsTallyUsage {
		t.Fatal("14일 창은 받아야 한다")
	}
}

// G2: 장부 파일 하나를 못 읽으면(권한) 읽은 몫만으로 판정하지 않는다 - 모든 줄 판정 불가(ledger_read) · JSON 판정 불가 · 종료 3.
// 설정을 못 읽으면 서버 항목 없음(판정 불가)으로 덮지 않고 종료 4.
func TestObserveTallyReadFailures(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root 는 권한 000 을 읽는다")
	}
	a := newObsFake(t)
	e := newObsEnv(t)
	e.server("a", a, tokA)
	dk := observe.DestKey(a.dest())
	at := time.Now().Add(-time.Hour)
	if err := observe.AppendLedger(e.root(), dk, observe.SkipLine(observe.KindHook, "hook:stop", "", "p1", observe.SkipBusy, at)); err != nil {
		t.Fatal(err)
	}
	ents, err := os.ReadDir(observe.LedgerDir(e.root(), dk))
	if err != nil || len(ents) != 1 {
		t.Fatalf("장부 파일 %v %v", ents, err)
	}
	file := filepath.Join(observe.LedgerDir(e.root(), dk), ents[0].Name())
	if err := os.Chmod(file, 0); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.Chmod(file, 0o600) })
	code, out, _ := e.runFD("", e.env, "observe", "--tally", "--json")
	var got obsTallyOut
	if code != obsTallyUndecided || json.Unmarshal([]byte(strings.TrimSpace(out)), &got) != nil || got.Error == "" ||
		got.Sum.Verdict != judge.VerdictUndecided || got.Sum.Why == "" || got.Sum.ReadFailed != 1 {
		t.Fatalf("못 읽은 장부: %d %q", code, out)
	}
	for _, r := range got.Sum.Rows {
		if r.Verdict != judge.VerdictUndecided || r.Why != judge.CritLedgerRead {
			t.Fatalf("못 읽은 장부의 줄 %+v", r)
		}
	}
	if code, out, _ := e.runFD("", e.env, "observe", "--tally"); code != obsTallyUndecided || !strings.Contains(out, "장부 못 읽음") ||
		!strings.Contains(out, "모든 줄 판정 불가") {
		t.Fatalf("못 읽은 장부 렌더: %d %q", code, out)
	}
	if err := os.WriteFile(e.cfgPath(), []byte("{깨진"), 0o600); err != nil {
		t.Fatal(err)
	}
	if code, out, _ := e.runFD("", e.env, "observe", "--tally"); code != obsTallyConfig || !strings.Contains(out, "설정을 못 읽었다") {
		t.Fatalf("깨진 설정: %d %q", code, out)
	}
}

// 렌더(골든): 머리 줄에 창 · 덮음 / 필요 6일, 범위(ops · lab)마다 분모 · 측정 불가 까닭, 기본값 근거가 기기 · ops 줄뿐임이 보인다.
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
	ops, lab := judge.DeviceScopeOps, judge.DeviceScopeLab
	add(observe.LedgerLine{K: observe.LedgerTry, Kind: "agent", Scope: ops, Out: observe.OutLoaded, Load: observe.LoadAccepted, Status: 200, Git: 25},
		from.Add(time.Hour))
	add(observe.LedgerLine{K: observe.LedgerSend, Kind: "agent", Scope: ops, Active: true, WaitMS: 1500}, from.Add(time.Hour))
	add(observe.LedgerLine{K: observe.LedgerSkip, Kind: "sync", Scope: ops, Skip: string(observe.SkipBusy)}, from.Add(2*time.Hour))
	add(observe.LedgerLine{K: observe.LedgerSkip, Kind: "sync", Scope: ops, Skip: string(observe.SkipFresh)}, from.Add(2*time.Hour))
	add(observe.LedgerLine{K: observe.LedgerTry, Kind: "sync", Scope: lab, Out: observe.OutSeqReused, Code: observe.CodeSeqReused, Status: 409},
		from.Add(3*time.Hour))
	got := strings.Join(obsTallyLines(obsTallyOut{Server: "a", Dest: "https://fd.example", Sum: ag.Finish()}), "\n")
	want := `■ 기기 관측 장부  서버 a · https://fd.example · 12-01 00:00 ~ 12-02 00:00 UTC · 창 1일 0시간 · 덮음 1일 0시간 / 필요 6일 0시간
  줄 292 · agent 시작 0 · 상한 걸린 날 0 · 잃은 줄 0 · 못 읽은 줄 0 · 모르는 판 줄 0 · 장부에 없는 상태 기록 0 · 옛 판 기록 0
  시도(계기별): agent 1 · sync 1
  건너뜀(사유별): busy 1 · fresh 1
  git: 합 25 · git 이 돈 분 1 · 분당 p95 25 · 최대 25 · 20 넘는 분 100.00%
  agent cpu 표본 287 · 긴 구간(잠듦 · 멈춤)이라 덮음 · CPU 에서 뺀 표본 0
  [ops] agent 올림 1 · 활동 대상 1
  [ops] 요청 전 관측 2: busy 1 · fresh 1 · 신선함 뺀 빠짐 100.00% (분모 1, 보고만)
  [ops] 순번을 잰 답 1 · stale_seq 0 · obs_seq_reused 0 · 순번 판정 없는 답 0 · 결과 모름 0
  [lab] agent 올림 0 · 활동 대상 0
  [lab] 요청 전 관측 1: seq_reused 1 · 신선함 뺀 빠짐 0.00% (분모 1, 보고만)
  [lab] 순번을 잰 답 1 · stale_seq 0 · obs_seq_reused 1 · 순번 판정 없는 답 0 · 결과 모름 0
  기준 - 기본값 근거는 기기 · ops 줄(lab 줄은 보고만)
  D1  기기   기기 분당 git p95          25회 (분모 1분)                        ≤60회    판정 불가(덮음 모자람)
  D5  기기   agent 평균 CPU           0.00% (cpu 줄 287)                  <1%     판정 불가(덮음 모자람)
  D2  ops  활동 대상 대기 p95           1.5초 (분모 1)                        ≤60초    판정 불가(최솟값 미달)
  D3  ops  요청 전 관측 빠짐             50.00% · 1건 (분모 2)                 ≤5%     판정 불가(최솟값 미달)
  D4  ops  stale_seq · seq_reused 0건 (분모 1)                          =0      판정 불가(덮음 모자람)
  D2  lab  활동 대상 대기 p95           - (분모 0)                           ≤60초    판정 불가(분모 0)
  D3  lab  요청 전 관측 빠짐             0.00% · 0건 (분모 1)                  ≤5%     판정 불가(최솟값 미달)
  D4  lab  stale_seq · seq_reused 1건 (분모 1)                          =0      판정 불가(덮음 모자람)
  판정(기기 · ops): 판정 불가(` + judge.DevRowGit + `)`
	if got != want {
		t.Fatalf("렌더가 다르다\n--- got\n%s\n--- want\n%s", got, want)
	}
}

func sendLines(t *testing.T, root, dest string) []observe.LedgerLine {
	var out []observe.LedgerLine
	for _, l := range ledgerLines(t, root, dest) {
		if l.K == observe.LedgerSend {
			out = append(out, l)
		}
	}
	return out
}

// G12: send 줄의 대기는 고를 수 있게 된 단조 시각부터 올림까지(시도 직전에 민 7초가 든다), 활동은 고른 순간의 대상 모습이다 - 첫 올림은
// 쉼, 서버가 30초 활동 신호를 준 뒤의 올림은 활동.
func TestAgentSendLineWaitAndActive(t *testing.T) {
	o := newObsRig(t)
	o.f.set(func() {
		o.f.obsPutFn = func(obsReq) *fakeReply {
			return &fakeReply{status: 200, ctype: "application/json", hdr: http.Header{model.HeaderObservations: {"1"}},
				body: `{"accepted":true,"want":{"ancestry":[],"files":[]},"want_unknown":false,"next_after_s":30}`}
		}
	})
	o.repo("p1", "")
	o.setBefore(func(string, string) { o.advance(7 * time.Second) })
	o.startHeld(t)
	o.advance(31 * time.Second)
	o.waitPut(t, 2, "31초 주기")
	var ls []observe.LedgerLine
	waitFor(t, "send 줄 둘", func() bool { ls = sendLines(t, o.obsRoot(), o.dest()); return len(ls) >= 2 })
	for i, l := range ls[:2] {
		if l.WaitMS < 7000 || l.WaitMS >= 9000 || l.Active != (i == 1) {
			t.Fatalf("send 줄 %d %+v", i, l)
		}
	}
}

// S3 minor 1: 서버 물러섬(503 Retry-After)으로 못 올린 동안은 대기가 쌓이지 않는다 - 물러섬이 풀린 뒤 올린 send 줄의 대기는 그 뒤 고른
// 시각부터다(물러섬 60초가 들지 않는다).
func TestAgentSendWaitRestartsAfterBackoff(t *testing.T) {
	o := newObsRig(t)
	var n atomic.Int32
	o.f.set(func() {
		o.f.obsPutFn = func(obsReq) *fakeReply {
			if n.Add(1) > 1 {
				return nil
			}
			r := fdErrReply(http.StatusServiceUnavailable, "unavailable", nil)
			r.hdr = http.Header{"Retry-After": {"60"}}
			return r
		}
	})
	o.repo("p1", "")
	o.setBefore(func(string, string) { o.advance(7 * time.Second) })
	if p := o.startHeld(t); p.Project != "p1" {
		t.Fatalf("첫 시도 %+v", p)
	}
	if tr := o.triesCopy(); tr[len(tr)-1].R.Outcome != observe.OutBackoff {
		t.Fatalf("물러섬이 아니다 %+v", tr[len(tr)-1].R)
	}
	o.advance(61 * time.Second)
	o.waitPut(t, 2, "물러섬 뒤 올림")
	var ls []observe.LedgerLine
	waitFor(t, "send 줄", func() bool { ls = sendLines(t, o.obsRoot(), o.dest()); return len(ls) >= 1 })
	if ls[0].WaitMS < 7000 || ls[0].WaitMS >= 9000 {
		t.Fatalf("물러섬 뒤 대기 %+v", ls[0])
	}
}

// G12: cpu 줄은 기준과 표본 사이 누적 CPU 의 차분이다(부호 · 누적값이 아니다) - 주입한 누적 CPU 가 부를 때마다 사용자 1.5초 · 시스템
// 0.25초씩 오른다.
func TestAgentCPULineIsTheDifference(t *testing.T) {
	var calls atomic.Int64
	old := agentProcessCPU
	agentProcessCPU = func() (time.Duration, time.Duration, bool) {
		n := time.Duration(calls.Add(1))
		return 10*time.Second + n*1500*time.Millisecond, 20*time.Second + n*250*time.Millisecond, true
	}
	t.Cleanup(func() { agentProcessCPU = old })
	o := newObsRig(t)
	o.k.ObsCPUEvery = 5 * time.Minute
	o.start()
	waitFor(t, "boot 줄", func() bool { return countLines(ledgerLines(t, o.obsRoot(), o.dest()), observe.LedgerBoot, "", "") == 1 })
	o.advance(6 * time.Minute)
	var cpu []observe.LedgerLine
	waitFor(t, "cpu 줄", func() bool {
		cpu = cpu[:0]
		for _, l := range ledgerLines(t, o.obsRoot(), o.dest()) {
			if l.K == observe.LedgerCPU {
				cpu = append(cpu, l)
			}
		}
		return len(cpu) >= 1
	})
	if l := cpu[0]; l.UserMS != 1500 || l.SysMS != 250 || l.UpMS < (6*time.Minute).Milliseconds() {
		t.Fatalf("cpu 줄 %+v", l)
	}
}

// G7: 장부 쓰기가 돌아오지 않아도(멎은 파일 체계) agent 의 기동 · 맥박 · 종료와 훅 반환이 기한 안에 끝난다 - boot · cpu 줄은 맡기기만 하고,
// 종료는 ObsIOWait 까지만 기다리고, 훅의 장부 한 줄은 obsLedgerWait 까지만 기다린다.
func TestLedgerStallBlocksNothing(t *testing.T) {
	block := make(chan struct{})
	old := obsLedgerAppend
	obsLedgerAppend = func(string, string, observe.LedgerLine) error { <-block; return errors.New("멎음") }
	t.Cleanup(func() { close(block); obsLedgerAppend = old })

	o := newObsRig(t)
	o.k.ObsIOWait, o.k.ObsCPUEvery = 300*time.Millisecond, 5*time.Minute
	o.start()
	waitFor(t, "첫 맥박", func() bool { _, ok := o.beat(agentTestServer); return ok })
	o.advance(6 * time.Minute) // cpu 줄을 맡긴다 - 맥박은 계속 쓰인다(맥박 시각은 실제 시계)
	waitFor(t, "cpu 줄 맡김", func() bool { return slices.Contains(o.traceCopy(), "cpu") })
	mark := time.Now()
	waitFor(t, "맥박이 이어진다", func() bool { b, ok := o.beat(agentTestServer); return ok && b.At.After(mark) })
	start := time.Now()
	o.stop()
	if d := time.Since(start); d > o.k.ObsIOWait+2*time.Second {
		t.Fatalf("멎은 장부 쓰기가 종료를 %s 붙들었다", d)
	}
	if !slices.Contains(o.traceCopy(), "ledger_abandoned") {
		t.Fatalf("남은 줄을 두고 간 흔적이 없다 %v", o.traceCopy())
	}

	_, _, app := syncFixture(t)
	oldPoke := pokeObs
	pokeObs = func(string, observe.Target, time.Time) (observe.Skip, error) { return observe.SkipBusy, nil }
	t.Cleanup(func() { pokeObs = oldPoke })
	spawned := 0
	app.obsSpawn = func([]string) error { spawned++; return nil }
	start = time.Now()
	app.pokeObserve("hook:stop")
	if d := time.Since(start); d > obsLedgerWait+time.Second || spawned != 0 {
		t.Fatalf("훅이 멎은 장부 쓰기에 %s 섰다(자식 %d)", d, spawned)
	}
}

// G14: 꺼짐은 장부에 적지 않는다 - 대상을 고른 직후 끄면 요청 전 관측은 장부를 만들지 않고, agent 는 boot 줄 밖에 아무 줄도 더하지 않는다.
func TestObsLedgerOffAfterPick(t *testing.T) {
	e, a, app := syncFixture(t)
	app.obsLoadPlan = func(get func(string) (string, bool), home, cd string, now time.Time, k observe.Kind) obsPlan {
		p := loadObsPlan(get, home, cd, now, k)
		if err := setAutoObserve(e.root(), false); err != nil {
			t.Error(err)
		}
		return p
	}
	if res, err := app.cli.Write(context.Background(), "pick", "/api/v1/items/x/claim", claimReq{Project: "p1"}); err != nil || !res.Sent {
		t.Fatalf("claim %v %+v", err, res)
	}
	if _, err := os.Stat(observe.LedgerDir(e.root(), observe.DestKey(a.dest()))); !os.IsNotExist(err) {
		t.Fatalf("꺼진 뒤 장부가 생겼다 %v %+v", err, ledgerLines(t, e.root(), a.dest()))
	}

	o := newObsRig(t)
	o.repo("p1", "")
	var once sync.Once
	o.setBefore(func(string, string) { once.Do(func() { o.on(false) }) })
	o.start()
	waitFor(t, "꺼진 시도", func() bool {
		return slices.ContainsFunc(o.triesCopy(), func(tr obsTried) bool { return tr.R.Skip == observe.SkipOff })
	})
	hold(t, 200*time.Millisecond, "boot 줄뿐", func() bool {
		ls := ledgerLines(t, o.obsRoot(), o.dest())
		return len(ls) == countLines(ls, observe.LedgerBoot, "", "")
	})
}

// G3: 기한 때문에 못 한 요청 전 관측도 장부에 빠짐 한 줄로 남는다 - 부모 기한이 모자라 관측을 안 한 요청은 대상 판정 뒤 기한 끝(deadline),
// 대상을 읽는 중 기한 · 유예가 끝난 요청은 대상 미확인(deadline_unconfirmed). 원래 요청은 오래 기다리지 않고, 늦게 풀린 몸통은 줄을 더하지
// 않으며(한 요청에 줄 하나), 꺼졌으면 미확인 줄도 안 적는다.
func TestSyncObserveDeadlineIsLedgered(t *testing.T) {
	skips := func(t *testing.T, e *obsEnv, a *obsFake) []observe.LedgerLine {
		var out []observe.LedgerLine
		for _, l := range ledgerLines(t, e.root(), a.dest()) {
			if l.K != observe.LedgerSkip || l.Kind != "sync" || l.Scope != judge.DeviceScopeOps {
				t.Fatalf("요청 전 기한 줄 꼴 %+v", l)
			}
			out = append(out, l)
		}
		return out
	}
	stalled := func(app *App) chan struct{} {
		release := make(chan struct{})
		app.obsLoadPlan = func(get func(string) (string, bool), home, cd string, now time.Time, k observe.Kind) obsPlan {
			<-release
			return loadObsPlan(get, home, cd, now, k)
		}
		return release
	}
	claim := func(t *testing.T, app *App, ctx context.Context) {
		t.Helper()
		if res, err := app.cli.Write(ctx, "pick", "/api/v1/items/x/claim", claimReq{Project: "p1"}); err != nil || !res.Sent {
			t.Fatalf("claim %v %+v", err, res)
		}
	}
	t.Run("부모 2초", func(t *testing.T) {
		e, a, app := syncFixture(t)
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		start := time.Now()
		claim(t, app, ctx)
		if d := time.Since(start); d > time.Second {
			t.Fatalf("원래 요청이 %s 기다렸다", d)
		}
		if ls := skips(t, e, a); len(ls) != 1 || ls[0].Skip != string(observe.SkipDeadline) || ls[0].Trig != "cmd:pick" {
			t.Fatalf("부모 기한 빠짐 %+v", ls)
		}
		if c := a.count("/healthz") + a.count(model.ObservationsPath); c != 0 {
			t.Fatalf("기한 빠짐이 서버를 불렀다(%d)", c)
		}
	})
	t.Run("대상을 읽는 중 기한", func(t *testing.T) {
		e, a, app := syncFixture(t)
		release := stalled(app)
		start := time.Now()
		claim(t, app, context.Background())
		if d := time.Since(start); d > syncObsMax+syncObsGrace+obsLedgerWait+time.Second {
			close(release)
			t.Fatalf("원래 요청이 %s 기다렸다", d)
		}
		if ls := skips(t, e, a); len(ls) != 1 || ls[0].Skip != string(observe.SkipUnconfirmed) ||
			ls[0].RK != observe.LedgerRepoKey(app.cliRepo) {
			close(release)
			t.Fatalf("대상 미확인 줄 %+v", ls)
		}
		close(release) // 늦게 풀린 몸통은 claim 을 못 잡아 아무것도 쓰지 않는다
		hold(t, 300*time.Millisecond, "줄 하나", func() bool { return len(skips(t, e, a)) == 1 })
		if c := a.count("/healthz") + a.count(model.ObservationsPath); c != 0 {
			t.Fatalf("늦게 풀린 몸통이 서버를 불렀다(%d)", c)
		}
	})
	t.Run("꺼졌으면 미확인도 안 적음", func(t *testing.T) {
		e, a, app := syncFixture(t)
		if err := setAutoObserve(e.root(), false); err != nil {
			t.Fatal(err)
		}
		release := stalled(app)
		defer close(release)
		claim(t, app, context.Background())
		if _, err := os.Stat(observe.LedgerDir(e.root(), observe.DestKey(a.dest()))); !os.IsNotExist(err) {
			t.Fatalf("꺼진 동안 장부가 생겼다 %v", err)
		}
	})
}
