package observe

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/kweiza/flightdeck/internal/judge"
)

// readLines 는 목적지의 장부 줄 전부다(못 읽은 줄이 있으면 실패).
func readLines(t *testing.T, root, destKey string) []LedgerLine {
	t.Helper()
	var out []LedgerLine
	ents, _ := os.ReadDir(LedgerDir(root, destKey))
	for _, e := range ents {
		f, err := os.Open(filepath.Join(LedgerDir(root, destKey), e.Name()))
		if err != nil {
			t.Fatal(err)
		}
		sc := bufio.NewScanner(f)
		for sc.Scan() {
			var l LedgerLine
			if err := json.Unmarshal(sc.Bytes(), &l); err != nil {
				f.Close()
				t.Fatalf("깨진 줄 %q", sc.Text())
			}
			out = append(out, l)
		}
		f.Close()
	}
	return out
}

// T-C1: 프로세스 8 개가 잠금 없이 1,000 줄씩 붙여도 깨진 줄 0 · 줄 수 8,000 · 프로세스마다 순번이 빠짐없다.
func TestLedgerConcurrentAppendFromProcesses(t *testing.T) {
	root, dk := t.TempDir(), "dest"
	const procs, each = 8, 1000
	var cmds []*exec.Cmd
	for p := range procs {
		c := exec.Command(os.Args[0], "-test.run=^TestLedgerHelperProcess$")
		c.Env = append(os.Environ(), fmt.Sprintf("FD_LEDGER_HELPER=%s|%s|%d|%d", root, dk, p, each))
		if err := c.Start(); err != nil {
			t.Fatal(err)
		}
		cmds = append(cmds, c)
	}
	for _, c := range cmds {
		if err := c.Wait(); err != nil {
			t.Fatal(err)
		}
	}
	lines := readLines(t, root, dk)
	if len(lines) != procs*each {
		t.Fatalf("줄 %d, %d 이어야 한다", len(lines), procs*each)
	}
	seen := map[string]bool{}
	for _, l := range lines {
		seen[l.Trig] = true
	}
	for p := range procs {
		for i := range each {
			if !seen[fmt.Sprintf("p%d:%d", p, i)] {
				t.Fatalf("p%d 의 %d 번째 줄이 없다", p, i)
			}
		}
	}
}

// TestLedgerHelperProcess 는 위 시험의 자식이다.
func TestLedgerHelperProcess(t *testing.T) {
	v := os.Getenv("FD_LEDGER_HELPER")
	if v == "" {
		return
	}
	f := strings.Split(v, "|")
	p, _ := strconv.Atoi(f[2])
	n, _ := strconv.Atoi(f[3])
	at := time.Date(2026, 12, 1, 9, 0, 0, 0, time.UTC)
	for i := range n {
		l := SkipLine(KindHook, fmt.Sprintf("p%d:%d", p, i), "0123456789abcdef", SkipBusy, at)
		if err := AppendLedger(f[0], f[1], l); err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
	}
}

// 줄 꼴: 글 칸이 모두 가장 길어도 512 바이트 안이고, 원문(경로 · 공백 · 역슬래시)은 닫힌 코드 "other" 로 접힌다.
func TestLedgerLineBoundAndNoRaw(t *testing.T) {
	long := strings.Repeat("a", ledgerFieldMax)
	at := time.UnixMilli(1 << 50)
	big := time.Duration(1 << 62)
	r := Result{Outcome: long, Skip: Skip(long), Load: long, Code: long, Reason: long, Status: 599, GitExecs: 1 << 62, tried: true}
	for _, l := range []LedgerLine{ResultLine(Kind(99), long, long, r, at), SkipLine(Kind(99), long, long, Skip(long), at),
		SendLine(long, long, true, big, at), CPULine(big, big, big, big, 1<<62, long, at), BootLine(1<<62, long, at)} {
		if b := encodeLedger(l); len(b) > ledgerLineMax {
			t.Fatalf("가장 긴 %s 줄 %d 바이트", l.K, len(b))
		}
	}
	raws := []string{"/home/someone/repo", `C:\repo`, `\\srv\share`, "feature/x", "a b", strings.Repeat("a", ledgerFieldMax+1)}
	for _, raw := range raws {
		b := string(encodeLedger(LedgerLine{V: LedgerV, K: LedgerSkip, Trig: raw, Why: raw, Code: raw}))
		if strings.Contains(b, raw) || !strings.Contains(b, `"tr":"other"`) {
			t.Fatalf("원문 %q 이 줄에 남았다: %s", raw, b)
		}
	}
}

// T-C5 하루 상한: 상한 바로 앞의 파일에 붙이면 cap 줄 하나가 상한을 채우고, 그 뒤는 아무것도 안 붙는다(빈틈으로 보인다).
func TestLedgerDayCap(t *testing.T) {
	root, dk := t.TempDir(), "dest"
	at := time.Date(2026, 12, 1, 9, 0, 0, 0, time.UTC)
	if err := AppendLedger(root, dk, SkipLine(KindHook, "hook:stop", "", SkipBusy, at)); err != nil {
		t.Fatal(err)
	}
	name := filepath.Join(LedgerDir(root, dk), "20261201.jsonl")
	if err := os.Truncate(name, ledgerDayMax-100); err != nil {
		t.Fatal(err)
	}
	line := SkipLine(KindHook, "hook:stop", strings.Repeat("a", 16), SkipBusy, at)
	for range 3 {
		if err := AppendLedger(root, dk, line); err != nil {
			t.Fatal(err)
		}
	}
	fi, _ := os.Stat(name)
	if fi.Size() != ledgerDayMax {
		t.Fatalf("상한 뒤 크기 %d, %d 이어야 한다", fi.Size(), ledgerDayMax)
	}
	b, _ := os.ReadFile(name)
	tail := b[ledgerDayMax-100:]
	var l LedgerLine
	if err := json.Unmarshal(tail[:len(tail)-1], &l); err != nil || l.K != LedgerCap || strings.Count(string(tail), "\n") != 1 {
		t.Fatalf("상한 줄 %q", tail)
	}
	// 요약: cap 이 있으면 D1~D4 는 측정 불가(장부 하루 상한).
	a := NewLedgerAgg(at.Add(-time.Hour), at.Add(time.Hour))
	a.Add(tail[:len(tail)-1])
	s := a.Finish()
	if s.Caps != 1 || s.Rows[0].Why != judge.CritLedgerCap || s.Rows[2].Why != judge.CritLedgerCap {
		t.Fatalf("cap 요약 %+v", s.Rows)
	}
}

// 보관: 새 날 파일을 처음 쓸 때 10일 밖 장부 파일만 지운다(10일 앞날 · 장부 꼴이 아닌 이름은 남는다).
func TestLedgerRetention(t *testing.T) {
	root, dk := t.TempDir(), "dest"
	dir := LedgerDir(root, dk)
	os.MkdirAll(dir, 0o700)
	for _, n := range []string{"20261120.jsonl", "20261121.jsonl", "20261122.jsonl", "notes.txt", "2026112.jsonl"} {
		os.WriteFile(filepath.Join(dir, n), []byte("{}\n"), 0o600)
	}
	if err := AppendLedger(root, dk, SkipLine(KindHook, "hook:stop", "", SkipBusy, time.Date(2026, 12, 1, 0, 30, 0, 0, time.UTC))); err != nil {
		t.Fatal(err)
	}
	var names []string
	ents, _ := os.ReadDir(dir)
	for _, e := range ents {
		names = append(names, e.Name())
	}
	want := []string{"2026112.jsonl", "20261121.jsonl", "20261122.jsonl", "20261201.jsonl", "notes.txt"}
	if !slices.Equal(names, want) {
		t.Fatalf("보관 뒤 %v, %v 이어야 한다", names, want)
	}
}

// T-C2(실행): Once 의 모든 반환 갈래가 장부에 정확히 한 줄(시도는 try, 아니면 skip)을 남기고, 꺼짐 · 기한 끝 · 마른 실행은 0 줄 ·
// 장부 디렉토리도 안 만든다. 상태 기록마다 같은 시각의 장부 줄이 있다(대조에서 Unledgered 0).
func TestOnceLedgersEveryReturn(t *testing.T) {
	o, g, s, c := newObs(t)
	tg := testTarget()
	count := func() int { return len(readLines(t, o.Root, tg.DestKey)) }

	// 꺼짐 · 기한 끝 · 마른 실행: 0 줄, 장부 디렉토리 없음.
	if r := once(o, Options{Kind: KindHook}); r.Skip != SkipOff {
		t.Fatalf("꺼짐 %+v", r)
	}
	dead, cancel := context.WithCancel(context.Background())
	cancel()
	if r := o.Once(dead, tg, "cmd:observe", Options{}); r.Skip != SkipDeadline {
		t.Fatalf("기한 %+v", r)
	}
	if r := once(o, Options{DryRun: true}); r.Outcome != ResDryRun {
		t.Fatalf("마른 실행 %+v", r)
	}
	if _, err := os.Stat(LedgerDir(o.Root, tg.DestKey)); err == nil {
		t.Fatal("꺼짐 · 기한 · 마른 실행이 장부를 만들었다")
	}
	turnOn(t, o.Root)

	type step struct {
		name     string
		prep     func()
		opt      Options
		k, skip  string
		out      string
		wantGit  bool
		undoPrep func()
	}
	var hold func()
	steps := []step{
		{name: "올림", k: LedgerTry, out: OutLoaded, wantGit: true},
		{name: "요청 전 신선함(Gate)", opt: Options{Kind: KindSync}, k: LedgerSkip, skip: string(SkipFresh)},
		{name: "잠금 busy", prep: func() {
			rel, _, err := lockFile(o.Root, tg.DestKey, 0)
			if err != nil {
				t.Fatal(err)
			}
			hold = rel
		}, opt: Options{Kind: KindHook}, k: LedgerSkip, skip: string(SkipBusy), undoPrep: func() { hold() }},
		{name: "목적지 다름", prep: func() { s.origin, s.cred = "https://other.test", tg.CredFP }, k: LedgerSkip,
			skip: string(SkipSenderMismatch), undoPrep: func() { s.origin = "" }},
		{name: "채집 실패", prep: func() { g.wtErr = fmt.Errorf("boom") }, k: LedgerTry, skip: string(SkipCollectFailed), wantGit: true,
			undoPrep: func() { g.wtErr = nil }},
		{name: "능력 음성", prep: func() {
			s.cap = Capability{}
			putServer(t, o, func(sv *ServerState) { sv.CapKnown = false })
		}, k: LedgerTry, skip: string(SkipNoCapability), undoPrep: func() { s.cap = Capability{Observations: true} }},
		{name: "서버 결함 400", prep: func() {
			putServer(t, o, func(sv *ServerState) { sv.CapKnown = false })
			s.reply = func([]byte) Reply { return errReply(400, "obs_bad_field", true) }
		}, k: LedgerTry, out: OutBug, wantGit: true, undoPrep: func() { s.reply = nil }},
	}
	for _, st := range steps {
		c.step(time.Second, time.Second)
		if st.prep != nil {
			st.prep()
		}
		before := count()
		r := once(o, st.opt)
		if st.undoPrep != nil {
			st.undoPrep()
		}
		ls := readLines(t, o.Root, tg.DestKey)
		if len(ls) != before+1 {
			t.Fatalf("%s: 장부 줄 %d → %d (결과 %+v)", st.name, before, len(ls), r)
		}
		l := ls[len(ls)-1]
		if l.K != st.k || l.Skip != st.skip || st.out != "" && l.Out != st.out || l.Trig != "cmd:observe" || l.RK != LedgerRepoKey(tg.CommonDir) ||
			l.Git != r.GitExecs || st.wantGit != (l.Git > 0) {
			t.Fatalf("%s: 줄 %+v (결과 %+v)", st.name, l, r)
		}
	}
	// 대조: 상태에 남은 기록마다 같은 시각 · 같은 종류의 장부 줄이 있다.
	a := NewLedgerAgg(c.Now().Wall.Add(-24*time.Hour), c.Now().Wall.Add(2*time.Minute))
	if err := ReadLedger(o.Root, tg.DestKey, a); err != nil {
		t.Fatal(err)
	}
	if sum := a.Finish(); sum.Unledgered != 0 || int(sum.Lines) != count() {
		t.Fatalf("대조 Unledgered %d · 줄 %d/%d", sum.Unledgered, sum.Lines, count())
	}
}

// T-C2(감사): Once 의 반환은 하나이고 그 앞에서 장부를 쓴다. once · attempt 는 Once 만 부른다 - 새 갈래가 장부를 건너뛸 자리가 없다.
func TestOnceLedgerAudit(t *testing.T) {
	fset := token.NewFileSet()
	files, err := parser.ParseDir(fset, ".", func(fi os.FileInfo) bool { return !strings.HasSuffix(fi.Name(), "_test.go") }, 0)
	if err != nil {
		t.Fatal(err)
	}
	callers := map[string][]string{}
	var onceBody *ast.BlockStmt
	appends := map[string]int{}
	for _, f := range files["observe"].Files {
		for _, d := range f.Decls {
			fd, ok := d.(*ast.FuncDecl)
			if !ok || fd.Body == nil {
				continue
			}
			if fd.Name.Name == "Once" && fd.Recv != nil {
				onceBody = fd.Body
			}
			ast.Inspect(fd.Body, func(n ast.Node) bool {
				if ce, ok := n.(*ast.CallExpr); ok {
					switch fn := ce.Fun.(type) {
					case *ast.SelectorExpr:
						callers[fn.Sel.Name] = append(callers[fn.Sel.Name], fd.Name.Name)
					case *ast.Ident:
						if fn.Name == "AppendLedger" {
							appends[fd.Name.Name]++
						}
					}
				}
				return true
			})
		}
	}
	if onceBody == nil {
		t.Fatal("Once 가 없다")
	}
	returns := 0
	ast.Inspect(onceBody, func(n ast.Node) bool {
		if _, ok := n.(*ast.FuncLit); ok {
			return false
		}
		if _, ok := n.(*ast.ReturnStmt); ok {
			returns++
		}
		return true
	})
	if returns != 1 || appends["Once"] != 1 {
		t.Fatalf("Once 의 반환 %d · 장부 쓰기 %d - 둘 다 1 이어야 한다", returns, appends["Once"])
	}
	for _, m := range []string{"once", "attempt"} {
		want := map[string]string{"once": "Once", "attempt": "once"}[m]
		if got := callers[m]; len(got) != 1 || got[0] != want {
			t.Fatalf("%s 를 부르는 자리 %v - %s 하나여야 한다", m, got, want)
		}
	}
	// 장부 쓰기 자리는 Once 와 AppendLedger 를 감싼 갈래 함수가 아니라, observe 안에서는 Once 하나다.
	delete(appends, "Once")
	if len(appends) != 0 {
		t.Fatalf("observe 안의 다른 장부 쓰기 자리 %v", appends)
	}
}

// ── 요약(T-C3) ──

var t0 = time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)

func lineAt(l LedgerLine, at time.Time) []byte {
	l.V, l.At = LedgerV, at.UnixMilli()
	b, _ := json.Marshal(l)
	return b
}

// cpuFill 은 [from, to) 를 5분 cpu 표본으로 덮는다(CPU 는 표본마다 ms).
func cpuFill(a *LedgerAgg, from, to time.Time, ms int64) {
	for at := from.Add(5 * time.Minute); !at.After(to); at = at.Add(5 * time.Minute) {
		a.Add(lineAt(LedgerLine{K: LedgerCPU, UserMS: ms, UpMS: 300_000, WallMS: 300_000}, at))
	}
}

func rowsOf(s LedgerSum) map[string]judge.ShadowRow {
	m := map[string]judge.ShadowRow{}
	for _, r := range s.Rows {
		m[r.ID] = r
	}
	return m
}

// 기대값 표: 하루 창, 덮음 100%, git 분 100 개(1..100회 - p95 = 95, 20 넘는 분 80), send(active) 500 개(1..500 초 - p95 = 475 초),
// 요청 전 100 개(busy 2 · budget 1 · git_budget 1 · lock_failed 1 · fresh 45 · loaded 50 - 빠짐 5 = 5% 통과), 서버 답 50 · stale 0,
// CPU 표본 287 개(창 끝 표본 하나는 창 밖) × 1ms / 300초.
func TestLedgerSummaryTable(t *testing.T) {
	from, to := t0, t0.Add(24*time.Hour)
	a := NewLedgerAgg(from, to)
	cpuFill(a, from, to, 1)
	for i := 1; i <= 100; i++ {
		a.Add(lineAt(LedgerLine{K: LedgerTry, Kind: "agent", Out: OutLoaded, Git: int64(i)}, t0.Add(time.Duration(i)*time.Minute)))
	}
	for i := 1; i <= 500; i++ {
		a.Add(lineAt(LedgerLine{K: LedgerSend, Kind: "agent", Active: true, WaitMS: int64(i) * 1000}, t0.Add(time.Hour)))
	}
	a.Add(lineAt(LedgerLine{K: LedgerSend, Kind: "agent", WaitMS: 9_999_000}, t0.Add(time.Hour))) // 활동 아님 - 대기에 안 든다
	sync := func(n int, l LedgerLine) {
		for range n {
			l.Kind = "sync"
			a.Add(lineAt(l, t0.Add(2*time.Hour)))
		}
	}
	sync(2, LedgerLine{K: LedgerSkip, Skip: string(SkipBusy)})
	sync(1, LedgerLine{K: LedgerSkip, Skip: string(SkipBudget)})
	sync(1, LedgerLine{K: LedgerSkip, Skip: string(SkipGitBudget)})
	sync(1, LedgerLine{K: LedgerSkip, Out: ResLocal, Why: "lock_failed"})
	sync(45, LedgerLine{K: LedgerSkip, Skip: string(SkipFresh)})
	sync(50, LedgerLine{K: LedgerTry, Out: OutLoaded, Load: LoadAccepted, Status: 200})
	s := a.Finish()
	r := rowsOf(s)
	want := []struct {
		id      string
		num     int64
		den     int64
		value   float64
		verdict string
	}{
		{judge.DevRowGit, 0, 100, 95, judge.VerdictFail},
		{judge.DevRowWait, 0, 500, 475, judge.VerdictFail},
		{judge.DevRowSync, 5, 100, 0.05, judge.VerdictPass},
		{judge.DevRowStale, 0, 50, 0, judge.VerdictPass},
		{judge.DevRowCPU, 287, 287, 287.0 / (287 * 300_000), judge.VerdictPass}, // 창 끝(=to)의 표본은 덮음에만 든다
	}
	for _, w := range want {
		g := r[w.id]
		if g.Num != w.num || g.Den != w.den || g.Value != w.value || g.Verdict != w.verdict {
			t.Errorf("%s: %+v, 기대 num %d den %d value %v %s", w.id, g, w.num, w.den, w.value, w.verdict)
		}
	}
	if s.CoverageS != s.WindowS || s.GitHot != 80 || s.GitMax != 100 || s.Sync[string(SkipFresh)] != 45 || s.Sync[LoadAccepted] != 50 ||
		s.Tries["agent"] != 100 || s.Sends != 501 {
		t.Fatalf("요약 %+v", s)
	}
}

// 측정 불가와 0 건: 빈틈 · 옛 판 · 못 읽은 줄 · 분모 0 · 최솟값 미달은 모두 판정 불가이고, 같은 0 이라도 분모가 서면 0 건(통과)이다.
func TestLedgerSummaryUndecidedIsNotZero(t *testing.T) {
	from, to := t0, t0.Add(24*time.Hour)
	base := func(a *LedgerAgg) {
		a.Add(lineAt(LedgerLine{K: LedgerTry, Kind: "agent", Out: OutLoaded, Load: LoadUnchanged, Status: 200, Git: 3}, t0.Add(time.Hour)))
	}
	cases := []struct {
		name string
		fill func(a *LedgerAgg)
		id   string
		why  string
	}{
		{"장부 없음(분모 0 · 덮음 0)", func(*LedgerAgg) {}, judge.DevRowStale, judge.CritCoverage},
		{"덮음 90%", func(a *LedgerAgg) { cpuFill(a, from.Add(144*time.Minute), to, 1); base(a) }, judge.DevRowStale, judge.CritCoverage},
		{"멎은 표본(8시간 한 줄)은 안 덮는다", func(a *LedgerAgg) {
			cpuFill(a, from, to.Add(-8*time.Hour), 1)
			a.Add(lineAt(LedgerLine{K: LedgerCPU, UpMS: 8 * 3_600_000, WallMS: 8 * 3_600_000}, to))
			base(a)
		}, judge.DevRowGit, judge.CritCoverage},
		{"덮음 100% · 0 건", func(a *LedgerAgg) { cpuFill(a, from, to, 1); base(a) }, judge.DevRowStale, ""},
		{"덮음 100% · 서버 답 0", func(a *LedgerAgg) { cpuFill(a, from, to, 1) }, judge.DevRowStale, judge.CritZero},
		{"모르는 판 줄", func(a *LedgerAgg) {
			cpuFill(a, from, to, 1)
			base(a)
			a.Add([]byte(fmt.Sprintf(`{"v":2,"k":"try","at":%d}`, t0.Add(time.Hour).UnixMilli())))
		}, judge.DevRowStale, judge.CritMixed},
		{"장부에 없는 상태 기록(옛 판)", func(a *LedgerAgg) {
			a.Expect(t0.Add(3*time.Hour), true)
			cpuFill(a, from, to, 1)
			base(a)
		}, judge.DevRowGit, judge.CritMixed},
		{"못 읽은 줄", func(a *LedgerAgg) { cpuFill(a, from, to, 1); base(a); a.Add([]byte(`{"v":1,`)) }, judge.DevRowCPU, judge.CritBadLine},
		{"요청 전 99 개(최솟값 미달)", func(a *LedgerAgg) {
			for range 99 {
				a.Add(lineAt(LedgerLine{K: LedgerSkip, Kind: "sync", Skip: string(SkipFresh)}, t0.Add(time.Hour)))
			}
		}, judge.DevRowSync, judge.CritMin},
	}
	for _, c := range cases {
		a := NewLedgerAgg(from, to)
		c.fill(a)
		s := a.Finish()
		g := rowsOf(s)[c.id]
		wantV := judge.VerdictUndecided
		if c.why == "" {
			wantV = judge.VerdictPass
		}
		if g.Verdict != wantV || g.Why != c.why {
			t.Errorf("%s: %s %+v, 기대 %s(%s)", c.name, c.id, g, wantV, c.why)
		}
	}
	// 상태 기록과 같은 시각의 장부 줄이 있으면 섞임이 아니다(창 끝 1분 안 기록은 대조에서 뺀다).
	a := NewLedgerAgg(from, to)
	a.Expect(t0.Add(time.Hour), true)
	a.Expect(to.Add(-30*time.Second), false)
	cpuFill(a, from, to, 1)
	base(a)
	if s := a.Finish(); s.Unledgered != 0 || rowsOf(s)[judge.DevRowGit].Verdict != judge.VerdictPass {
		t.Fatalf("맞는 기록 %+v", s.Rows)
	}
}

// 창 끝 뒤 표본(다음 날 파일)의 구간도 창 안을 덮고(ReadLedger 가 그 날 파일을 읽는다), 창 밖 줄은 세지 않는다.
func TestReadLedgerWindowEdges(t *testing.T) {
	root, dk := t.TempDir(), "dest"
	from, to := t0.Add(-50*time.Minute), t0.Add(-time.Minute) // 11-30 23:10 ~ 23:59, 끝을 덮는 표본은 12-01 00:00 파일
	for at := t0.Add(-2 * time.Hour); !at.After(t0.Add(time.Hour)); at = at.Add(5 * time.Minute) {
		if err := AppendLedger(root, dk, CPULine(time.Millisecond, 0, 5*time.Minute, 5*time.Minute, 1, "x", at)); err != nil {
			t.Fatal(err)
		}
	}
	a := NewLedgerAgg(from, to)
	if err := ReadLedger(root, dk, a); err != nil {
		t.Fatal(err)
	}
	if s := a.Finish(); s.CoverageS != s.WindowS || s.CPULines != 10 {
		t.Fatalf("창 끝 덮음 %d/%d · cpu 줄 %d", s.CoverageS, s.WindowS, s.CPULines)
	}
}
