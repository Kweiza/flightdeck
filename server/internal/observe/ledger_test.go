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
		l := SkipLine(KindHook, fmt.Sprintf("p%d:%d", p, i), "0123456789abcdef", "proj", SkipBusy, at)
		if err := AppendLedger(f[0], f[1], l); err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
	}
}

// 줄 꼴: 글 칸 · 수 칸이 모두 가장 길어도 512 바이트 안이고(장부를 모르는 판의 기록 · 잃은 줄 칸 포함), 원문(경로 · 공백 · 역슬래시)은
// 닫힌 코드 "other" 로 접힌다. cap 줄은 가장 큰 남은 몫을 채워도 줄 상한 안이다.
func TestLedgerLineBoundAndNoRaw(t *testing.T) {
	long := strings.Repeat("a", ledgerFieldMax)
	at := time.UnixMilli(1 << 50)
	big := time.Duration(1 << 62)
	r := Result{Outcome: long, Skip: Skip(long), Load: long, Code: long, Reason: long, Status: 599, GitExecs: 1 << 62, tried: true,
		mix: ledgerMix{n: stateBytesMax, from: at, to: at}} // 섞인 기록 수는 상태 파일 상한 안의 기록 수를 못 넘는다
	lines := []LedgerLine{ResultLine(Kind(99), long, long, ShadowLabProjectForTest, r, at), SkipLine(Kind(99), long, long, long, Skip(long), at),
		SendLine(long, long, long, true, -big, at), CPULine(-big, -big, -big, -big, 1<<62, long, at), BootLine(1<<62, long, at)}
	for _, l := range lines {
		l.Lost = 1 << 62
		if b := encodeLedger(l); len(b) > ledgerLineMax {
			t.Fatalf("가장 긴 %s 줄 %d 바이트", l.K, len(b))
		}
	}
	if b := capLine(at, ledgerLineMax); len(b) != ledgerLineMax {
		t.Fatalf("가장 큰 cap 줄 %d 바이트", len(b))
	}
	raws := []string{"/home/someone/repo", `C:\repo`, `\\srv\share`, "feature/x", "a b", strings.Repeat("a", ledgerFieldMax+1)}
	for _, raw := range raws {
		b := string(encodeLedger(LedgerLine{V: LedgerV, K: LedgerSkip, Trig: raw, Why: raw, Code: raw}))
		if strings.Contains(b, raw) || !strings.Contains(b, `"tr":"other"`) {
			t.Fatalf("원문 %q 이 줄에 남았다: %s", raw, b)
		}
	}
}

// ShadowLabProjectForTest 는 실험실 범위의 프로젝트 이름이다(장부 줄의 sc 칸).
const ShadowLabProjectForTest = judge.ShadowLabProject

// appendAt 은 장부에 줄 하나를 붙인다 - 보관의 「실제 지금」을 줄 시각으로 둔다(시험이 실제 날짜에 기대지 않게).
func appendAt(t *testing.T, root, dk string, l LedgerLine) {
	t.Helper()
	if err := appendLedger(root, dk, l, time.UnixMilli(l.At)); err != nil {
		t.Fatal(err)
	}
}

// fillTo 는 장부 날 파일을 size 바이트의 빈 줄로 채운다(읽는 쪽은 빈 줄을 건너뛴다 - 상한 시험의 크기만).
func fillTo(t *testing.T, root, dk string, at time.Time, size int64) string {
	t.Helper()
	if err := os.MkdirAll(LedgerDir(root, dk), 0o700); err != nil {
		t.Fatal(err)
	}
	name := filepath.Join(LedgerDir(root, dk), ledgerDay(at)+ledgerSuffix)
	if err := os.WriteFile(name, []byte(strings.Repeat("\n", int(size))), 0o600); err != nil {
		t.Fatal(err)
	}
	return name
}

func lastLine(t *testing.T, name string) (LedgerLine, int) {
	t.Helper()
	b, _ := os.ReadFile(name)
	ls := strings.Split(strings.TrimSuffix(string(b), "\n"), "\n")
	var l LedgerLine
	if last := ls[len(ls)-1]; json.Unmarshal([]byte(last), &l) != nil {
		t.Fatalf("끝 줄 %q", last[:min(len(last), 200)])
	}
	return l, len(ls)
}

// T-C5 하루 상한: 상한 앞 cap 자리에 닿을 줄은 cap 줄 하나로 바뀌어 파일이 cap 자리에 닿고, 그 뒤는 아무것도 안 붙는다(빈틈으로 보인다).
// 정확히 cap 자리를 채우는 마지막 보통 줄도 cap 줄로 바뀐다(표식 없이 멎지 않는다).
func TestLedgerDayCap(t *testing.T) {
	at := time.Date(2026, 12, 1, 9, 0, 0, 0, time.UTC)
	line := SkipLine(KindHook, "hook:stop", strings.Repeat("a", 16), "proj", SkipBusy, at)
	n := int64(len(encodeLedger(line)))
	for name, start := range map[string]int64{"100 남음": ledgerCapAt - 100, "정확히 채움": ledgerCapAt - n} {
		root, dk := t.TempDir(), "dest"
		file := fillTo(t, root, dk, at, start)
		for range 3 {
			appendAt(t, root, dk, line)
		}
		fi, _ := os.Stat(file)
		l, _ := lastLine(t, file)
		if fi.Size() != ledgerCapAt || l.K != LedgerCap {
			t.Fatalf("%s: 상한 뒤 크기 %d(%d 이어야 한다) · 끝 줄 %+v", name, fi.Size(), ledgerCapAt, l)
		}
	}
	// 요약: cap 이 있으면 장부 줄(D1 · D2~D4)은 측정 불가(장부 하루 상한) - 같은 창의 옛 판 섞임보다 cap 이 먼저다.
	a := NewLedgerAgg(t0, t0.Add(7*24*time.Hour))
	cpuFill(a, t0, t0.Add(7*24*time.Hour), 1)
	a.Expect("rk", t0.Add(time.Hour), true)
	a.Add(lineAt(LedgerLine{K: LedgerCap}, t0.Add(2*time.Hour)))
	s := a.Finish()
	if s.Caps != 1 || rowOf(s, judge.DevRowGit, "device").Why != judge.CritLedgerCap ||
		rowOf(s, judge.DevRowSync, "ops").Why != judge.CritLedgerCap || rowOf(s, judge.DevRowCPU, "device").Verdict != judge.VerdictPass {
		t.Fatalf("cap 요약 %+v", s.Rows)
	}
}

// T-C5 동시 작성자: 둘이 같은 남은 크기를 보고 각자는 cap 자리 앞이라 여겨 함께 경계를 넘으면, 쓰기 뒤 크기를 잰 쪽이 cap 줄을 더한다 -
// 상한에 닿은 날에는 cap 줄이 반드시 남는다. 읽는 쪽은 cap 자리에 닿은 파일을 cap 줄이 없어도 상한에 걸린 날로 센다.
func TestLedgerDayCapConcurrentWriters(t *testing.T) {
	root, dk := t.TempDir(), "dest"
	at := time.Date(2026, 12, 1, 9, 0, 0, 0, time.UTC)
	line := SkipLine(KindHook, "hook:stop", strings.Repeat("a", 16), "proj", SkipBusy, at)
	n := int64(len(encodeLedger(line)))
	file := fillTo(t, root, dk, at, ledgerCapAt-n-n/2) // 한 줄은 들어가고 두 줄은 넘는다
	other := true
	ledgerBeforeWrite = func(path string) { // 다른 작성자가 같은 크기를 보고 먼저 붙였다
		if other {
			other = false
			f, _ := os.OpenFile(path, os.O_WRONLY|os.O_APPEND, 0o600)
			f.Write(encodeLedger(line))
			f.Close()
		}
	}
	t.Cleanup(func() { ledgerBeforeWrite = nil })
	appendAt(t, root, dk, line)
	ledgerBeforeWrite = nil
	if l, _ := lastLine(t, file); l.K != LedgerCap {
		t.Fatalf("함께 넘은 뒤 끝 줄 %+v - cap 줄이 남아야 한다", l)
	}
	// 읽는 쪽: cap 줄 없이 cap 자리에 닿은 파일도 상한에 걸린 날이다.
	root2 := t.TempDir()
	file2 := fillTo(t, root2, dk, at, 0)
	if err := os.WriteFile(file2, []byte(strings.Repeat(string(encodeLedger(line)), int(ledgerCapAt/n)+1)), 0o600); err != nil {
		t.Fatal(err)
	}
	a := NewLedgerAgg(at.Add(-time.Hour), at.Add(time.Hour))
	if err := ReadLedger(root2, dk, a); err != nil {
		t.Fatal(err)
	}
	if s := a.Finish(); s.Caps != 1 || s.Bad != 0 || rowOf(s, judge.DevRowSync, "ops").Why != judge.CritLedgerCap {
		t.Fatalf("cap 줄 없는 꽉 찬 파일 caps %d · bad %d · %+v", s.Caps, s.Bad, s.Rows)
	}
}

// 보관: 새 날 파일을 처음 쓸 때 오늘 + 지난 14일(15 개 날 파일 - 14일 창이 걸치는 날 수) 밖 장부 파일만 지운다(장부 꼴이 아닌 이름은
// 남는다). 보관은 줄 시각과 실제 지금 가운데 이른 쪽으로 잰다 - 벽시계가 앞으로 튄 줄 하나가 진짜 장부를 지우지 않는다.
func TestLedgerRetention(t *testing.T) {
	root, dk := t.TempDir(), "dest"
	dir := LedgerDir(root, dk)
	os.MkdirAll(dir, 0o700)
	for _, n := range []string{"20261115.jsonl", "20261116.jsonl", "20261117.jsonl", "notes.txt", "2026111.jsonl"} {
		os.WriteFile(filepath.Join(dir, n), []byte("{}\n"), 0o600)
	}
	names := func() []string {
		var out []string
		ents, _ := os.ReadDir(dir)
		for _, e := range ents {
			out = append(out, e.Name())
		}
		return out
	}
	// 실제 지금이 11-20 인데 줄 시각이 한 달 뒤로 튀었다 - 이른 쪽(11-20)으로 재어 아무것도 안 지운다.
	now := time.Date(2026, 11, 20, 0, 30, 0, 0, time.UTC)
	if err := appendLedger(root, dk, SkipLine(KindHook, "hook:stop", "", "proj", SkipBusy, now.AddDate(0, 1, 0)), now); err != nil {
		t.Fatal(err)
	}
	if got := names(); !slices.Contains(got, "20261115.jsonl") {
		t.Fatalf("앞으로 튄 줄이 보관 안 파일을 지웠다 %v", got)
	}
	// 12-01 첫 줄: 오늘(12-01)과 지난 14일(11-17 ~ 11-30)만 남는다.
	appendAt(t, root, dk, SkipLine(KindHook, "hook:stop", "", "proj", SkipBusy, time.Date(2026, 12, 1, 0, 30, 0, 0, time.UTC)))
	want := []string{"2026111.jsonl", "20261117.jsonl", "20261201.jsonl", "20261220.jsonl", "notes.txt"}
	if got := names(); !slices.Equal(got, want) {
		t.Fatalf("보관 뒤 %v, %v 이어야 한다", got, want)
	}
}

// 14일 창은 15 개 날 파일을 읽어야 덮음이 창 전체다(창 첫날 조각) - 보관이 그 날을 남긴다.
func TestLedgerKeepsFourteenDayWindow(t *testing.T) {
	root, dk := t.TempDir(), "dest"
	to := time.Date(2026, 12, 15, 12, 0, 0, 0, time.UTC)
	from := to.Add(-14 * 24 * time.Hour)
	for at := from.Add(5 * time.Minute); !at.After(to); at = at.Add(5 * time.Minute) {
		appendAt(t, root, dk, CPULine(time.Millisecond, 0, 5*time.Minute, 5*time.Minute, 1, "x", at))
	}
	a := NewLedgerAgg(from, to)
	if err := ReadLedger(root, dk, a); err != nil {
		t.Fatal(err)
	}
	if s := a.Finish(); s.CoverageS != s.WindowS {
		t.Fatalf("14일 창 덮음 %d/%d - 창 첫날 파일이 지워졌다", s.CoverageS, s.WindowS)
	}
}

// T-C2(실행): Once 의 모든 반환 갈래가 장부에 정확히 한 줄(시도는 try, 아니면 skip)을 남긴다. 기한 끝은 상태를 안 쓰지만 장부에 빠짐
// 한 줄(deadline)을 남기고, 꺼짐 · 마른 실행은 0 줄 · 장부 디렉토리도 안 만든다. 상태 기록마다 같은 시각의 장부 줄이 있다(대조에서
// Unledgered 0).
func TestOnceLedgersEveryReturn(t *testing.T) {
	o, g, s, c := newObs(t)
	tg := testTarget()
	count := func() int { return len(readLines(t, o.Root, tg.DestKey)) }

	// 꺼짐 · 마른 실행: 0 줄, 장부 디렉토리 없음.
	if r := once(o, Options{Kind: KindHook}); r.Skip != SkipOff {
		t.Fatalf("꺼짐 %+v", r)
	}
	if r := once(o, Options{DryRun: true}); r.Outcome != ResDryRun {
		t.Fatalf("마른 실행 %+v", r)
	}
	if _, err := os.Stat(LedgerDir(o.Root, tg.DestKey)); err == nil {
		t.Fatal("꺼짐 · 마른 실행이 장부를 만들었다")
	}
	turnOn(t, o.Root)
	// 기한 끝: 장부 한 줄(skip deadline) · 상태 없음.
	dead, cancel := context.WithCancel(context.Background())
	cancel()
	if r := o.Once(dead, tg, "cmd:observe", Options{Kind: KindSync}); r.Skip != SkipDeadline {
		t.Fatalf("기한 %+v", r)
	}
	if ls := readLines(t, o.Root, tg.DestKey); len(ls) != 1 || ls[0].Skip != string(SkipDeadline) || ls[0].Kind != "sync" || ls[0].Scope != "ops" {
		t.Fatalf("기한 끝 장부 %+v", ls)
	}
	if _, err := os.Stat(statePath(o.Root, tg)); err == nil {
		t.Fatal("기한 끝이 상태를 썼다")
	}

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
			l.Scope != "ops" || l.Git != r.GitExecs || st.wantGit != (l.Git > 0) || l.Mix != 0 {
			t.Fatalf("%s: 줄 %+v (결과 %+v)", st.name, l, r)
		}
	}
	// 대조: 상태에 남은 기록마다 같은 저장소 · 같은 시각 · 같은 종류의 장부 줄이 있고, 이 판의 기록은 섞임이 아니다.
	a := NewLedgerAgg(c.Now().Wall.Add(-24*time.Hour), c.Now().Wall.Add(2*time.Minute))
	if err := ReadLedger(o.Root, tg.DestKey, a); err != nil {
		t.Fatal(err)
	}
	if sum := a.Finish(); sum.Unledgered != 0 || sum.Mixed != 0 || int(sum.Lines) != count() {
		t.Fatalf("대조 Unledgered %d · Mixed %d · 줄 %d/%d", sum.Unledgered, sum.Mixed, sum.Lines, count())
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

// 꺼짐 · 환경 덮어쓰기만 장부에 안 적는다(Once 와 Once 밖 갈래가 같은 술어).
func TestLedgeredSkip(t *testing.T) {
	for _, s := range []Skip{SkipOff, SkipEnvOverride} {
		if LedgeredSkip(s) {
			t.Fatalf("%s 를 적는다", s)
		}
	}
	for _, s := range []Skip{"", SkipBusy, SkipDeadline, SkipFresh, SkipNoSessionHint, SkipBudget} {
		if !LedgeredSkip(s) {
			t.Fatalf("%q 를 안 적는다", s)
		}
	}
}

// 범위: 줄의 sc 칸은 프로젝트로 정한다(실험실 프로젝트면 lab, 그 밖 ops, 프로젝트를 모르면 빈 칸) - 모든 줄 짓기가 같은 규칙.
func TestLedgerLineScope(t *testing.T) {
	at := time.UnixMilli(1 << 40)
	for project, want := range map[string]string{ShadowLabProjectForTest: judge.DeviceScopeLab, "p1": judge.DeviceScopeOps, "": ""} {
		for _, l := range []LedgerLine{ResultLine(KindSync, "cmd:pick", "", project, Result{tried: true}, at),
			SkipLine(KindHook, "hook:stop", "", project, SkipBusy, at), SendLine("agent:tick", "", project, true, time.Second, at)} {
			if l.Scope != want {
				t.Fatalf("%q 의 %s 줄 범위 %q", project, l.K, l.Scope)
			}
		}
	}
}

// ── 옛 판 섞임(G2) ──

// oldRecord 는 장부를 모르는 판이 상태에 남긴 시도 하나를 흉내 낸다(옆 파일은 안 고친다).
func oldRecord(t *testing.T, o *Observer, at time.Time) {
	t.Helper()
	putState(t, o, func(rs *RepoState) {
		*rs = LoadRepoState(o.Root, testTarget())
		rs.History = append(rs.History, Record{At: at, Outcome: OutLoaded, Load: LoadAccepted, Trigger: "cmd:pick"})
		rs.AttemptAt = at
	})
}

// 옛 판 기록 하나를 상태에 끼운 뒤 새 판이 12 번 관측해 최근 10건에서 밀어내도, 첫 관측이 옆 파일과 맞대 그 기록을 장부에 mix 로 남겨
// 창 전체가 옛 판 섞임(판정 불가)이다. 옆 파일이 없던 첫 판올림 앞 기록은 그 시각이 창 밖이면 섞임이 아니다.
func TestOnceMixedSurvivesHistoryRollover(t *testing.T) {
	o, _, _, c := newObs(t)
	tg := testTarget()
	turnOn(t, o.Root)
	upgrade := c.Now().Wall
	oldRecord(t, o, upgrade.Add(-48*time.Hour)) // 판올림 앞 옛 판 기록(창 밖)
	c.step(time.Minute, time.Minute)
	once(o, Options{})
	window := func() LedgerSum {
		a := NewLedgerAgg(upgrade.Add(-time.Hour), c.Now().Wall.Add(time.Hour))
		if err := ReadLedger(o.Root, tg.DestKey, a); err != nil {
			t.Fatal(err)
		}
		return a.Finish()
	}
	if s := window(); s.Mixed != 0 || s.Unledgered != 0 {
		t.Fatalf("창 밖 옛 판 기록이 섞임으로 셌다 %+v", s)
	}
	c.step(time.Minute, time.Minute)
	oldRecord(t, o, c.Now().Wall) // 창 안 옛 판 기록 - 옆 파일은 이 판의 마지막 기록에 머문다
	for range 12 {
		c.step(time.Minute, time.Minute)
		if r := once(o, Options{}); !r.Sent() {
			t.Fatalf("관측 %+v", r)
		}
	}
	if h := LoadRepoState(o.Root, tg).History; len(h) != historyMax || h[0].Trigger == "cmd:pick" {
		t.Fatalf("옛 판 기록이 최근 10건에서 안 밀렸다 %+v", h)
	}
	s := window()
	if s.Mixed != 1 || s.Unledgered != 0 || rowOf(s, judge.DevRowGit, "device").Why != judge.CritMixed ||
		rowOf(s, judge.DevRowStale, "ops").Why != judge.CritMixed {
		t.Fatalf("밀린 옛 판 기록 mixed %d unledgered %d %+v", s.Mixed, s.Unledgered, s.Rows)
	}
}

// 옆 파일은 밀리초, 상태 기록은 나노초다: 이 판이 같은 밀리초에 남긴 기록은 섞임이 아니고, 다음 밀리초의 기록은 섞임이다.
// 옆 파일이 없으면(판올림 앞) 모든 기록이 후보다.
func TestUnledgeredSinceMillisecond(t *testing.T) {
	since := time.UnixMilli(1_800_000_000_000)
	rs := RepoState{History: []Record{{At: since.Add(999 * time.Microsecond)}}, LastSkip: &SkipRecord{At: since.Add(-time.Second)}}
	if m := unledgeredSince(rs, since); m.n != 0 {
		t.Fatalf("같은 밀리초 기록을 섞임으로 셌다 %+v", m)
	}
	rs.History = append(rs.History, Record{At: since.Add(time.Millisecond)}, Record{At: since.Add(3 * time.Millisecond)})
	if m := unledgeredSince(rs, since); m.n != 2 || !m.from.Equal(since.Add(time.Millisecond)) || !m.to.Equal(since.Add(3*time.Millisecond)) {
		t.Fatalf("다음 밀리초 기록 %+v", m)
	}
	if m := unledgeredSince(rs, time.Time{}); m.n != 4 {
		t.Fatalf("옆 파일 없음 %+v", m)
	}
}

// 상태 대조(둘째 그물)는 저장소마다 잰다: 다른 저장소의 같은 밀리초 장부 줄이 장부에 없는 기록을 가리지 않는다(실제 읽기 경로).
func TestReadLedgerExpectPerRepo(t *testing.T) {
	root := t.TempDir()
	tA, tB := testTarget(), testTarget()
	tB.Project, tB.CommonDir = "other", "/w/other/.git"
	at := time.Date(2026, 12, 1, 9, 0, 0, 0, time.UTC)
	for _, tg := range []Target{tA, tB} {
		rs := freshRepoState(tg)
		rs.History = []Record{{At: at, Outcome: OutLoaded}}
		os.MkdirAll(destDir(root, tg.DestKey), 0o700)
		if err := os.WriteFile(statePath(root, tg), marshal(rs), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	appendAt(t, root, tA.DestKey, ResultLine(KindManual, "cmd:observe", LedgerRepoKey(tA.CommonDir), tA.Project,
		Result{Outcome: OutLoaded, Load: LoadAccepted, Status: 200, tried: true}, at))
	a := NewLedgerAgg(at.Add(-time.Hour), at.Add(time.Hour))
	if err := ReadLedger(root, tA.DestKey, a); err != nil {
		t.Fatal(err)
	}
	if s := a.Finish(); s.Unledgered != 1 {
		t.Fatalf("다른 저장소의 같은 밀리초 기록 Unledgered %d, 1 이어야 한다", s.Unledgered)
	}
}

// 측정 불가 정직(G2): 장부 날 파일 하나 · 상태 파일 하나를 못 읽으면 읽은 몫이 덮음 · 분모를 채워도 모든 줄이 판정 불가(ledger_read)다.
func TestReadLedgerUnreadableIsUndecided(t *testing.T) {
	if os.Getuid() == 0 {
		t.Skip("root 는 권한 0 파일도 읽는다")
	}
	to := time.Date(2026, 12, 8, 0, 0, 0, 0, time.UTC)
	from := to.Add(-7 * 24 * time.Hour)
	build := func(t *testing.T) (string, string) {
		root, dk := t.TempDir(), "dest"
		for at := from.Add(5 * time.Minute); !at.After(to); at = at.Add(5 * time.Minute) {
			appendAt(t, root, dk, CPULine(time.Millisecond, 0, 5*time.Minute, 5*time.Minute, 1, "x", at))
		}
		appendAt(t, root, dk, ResultLine(KindAgent, "agent:tick", "rk", "proj", Result{Outcome: OutLoaded, Load: LoadAccepted, Status: 200,
			GitExecs: 3, tried: true}, to.Add(-time.Hour)))
		return root, dk
	}
	t.Run("오늘 파일 0000", func(t *testing.T) {
		root, dk := build(t)
		today := filepath.Join(LedgerDir(root, dk), ledgerDay(to.Add(-time.Minute))+ledgerSuffix)
		if err := os.Chmod(today, 0); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { os.Chmod(today, 0o600) })
		a := NewLedgerAgg(from, to)
		err := ReadLedger(root, dk, a)
		s := a.Finish()
		if err == nil || s.ReadFailed != 1 || s.Verdict != judge.VerdictUndecided {
			t.Fatalf("못 읽은 파일 err %v · ReadFailed %d · 판정 %s", err, s.ReadFailed, s.Verdict)
		}
		for _, r := range s.Rows {
			if r.Verdict != judge.VerdictUndecided || r.Why != judge.CritLedgerRead {
				t.Fatalf("%s(%s) %s(%s) - 모든 줄이 ledger_read 판정 불가여야 한다", r.ID, r.Scope, r.Verdict, r.Why)
			}
		}
	})
	t.Run("상태 파일 해석 실패", func(t *testing.T) {
		root, dk := build(t)
		if err := os.WriteFile(filepath.Join(destDir(root, dk), "x"+stateSuffix), []byte("{"), 0o600); err != nil {
			t.Fatal(err)
		}
		a := NewLedgerAgg(from, to)
		err := ReadLedger(root, dk, a)
		if s := a.Finish(); err == nil || s.ReadFailed != 1 || rowOf(s, judge.DevRowCPU, "device").Why != judge.CritLedgerRead {
			t.Fatalf("깨진 상태 파일 err %v · %+v", err, s.Rows)
		}
	})
	t.Run("다 읽음 - 기준선", func(t *testing.T) {
		root, dk := build(t)
		a := NewLedgerAgg(from, to)
		if err := ReadLedger(root, dk, a); err != nil {
			t.Fatal(err)
		}
		if s := a.Finish(); s.ReadFailed != 0 || rowOf(s, judge.DevRowGit, "device").Verdict != judge.VerdictPass {
			t.Fatalf("기준선 %+v", s.Rows)
		}
	})
}

// 가장 새 날 파일의 줄바꿈 없는 꼬리는 「쓰는 중」이라 건너뛰고, 지난 날 파일의 줄바꿈 없는 꼬리는 못 읽은 줄이다.
func TestReadLedgerPartialTail(t *testing.T) {
	root, dk := t.TempDir(), "dest"
	d1, d2 := time.Date(2026, 12, 1, 9, 0, 0, 0, time.UTC), time.Date(2026, 12, 2, 9, 0, 0, 0, time.UTC)
	for _, at := range []time.Time{d1, d2} {
		appendAt(t, root, dk, SkipLine(KindHook, "hook:stop", "rk", "proj", SkipBusy, at))
	}
	tail := func(at time.Time) {
		f, _ := os.OpenFile(filepath.Join(LedgerDir(root, dk), ledgerDay(at)+ledgerSuffix), os.O_WRONLY|os.O_APPEND, 0o600)
		f.Write([]byte(`{"v":1,"k":"sk`))
		f.Close()
	}
	read := func() LedgerSum {
		a := NewLedgerAgg(d1.Add(-time.Hour), d2.Add(time.Hour))
		if err := ReadLedger(root, dk, a); err != nil {
			t.Fatal(err)
		}
		return a.Finish()
	}
	tail(d2)
	if s := read(); s.Bad != 0 || s.Lines != 2 {
		t.Fatalf("쓰는 중 꼬리 bad %d · 줄 %d", s.Bad, s.Lines)
	}
	tail(d1)
	if s := read(); s.Bad != 1 {
		t.Fatalf("지난 날 꼬리 bad %d, 1 이어야 한다", s.Bad)
	}
}

// ── 막지 않는 쓰기(G7) ──

// 쓰기가 멎어도 Put 은 기다리지 않고, 넘친 줄은 잃은 것으로 세어 그 목적지의 다음 줄 lost 칸에 실린다. Close 는 상한까지만 기다린다.
func TestLedgerWriterNeverBlocks(t *testing.T) {
	root, dk := t.TempDir(), "dest"
	release := make(chan struct{})
	stuck := func(string, string, LedgerLine) error { <-release; return nil }
	w := NewLedgerWriter(root, dk, stuck)
	at := time.Date(2026, 12, 1, 9, 0, 0, 0, time.UTC)
	put := make(chan struct{})
	go func() { // 대기열(64)을 넘겨 맡긴다 - 넘친 줄은 기다리지 않고 잃은 것으로 센다
		defer close(put)
		for range ledgerQueueMax + 10 {
			w.Put(BootLine(1, "x", at))
		}
	}()
	select {
	case <-put:
	case <-time.After(time.Second):
		t.Fatal("멎은 쓰기에 Put 이 섰다(대기열이 찬 뒤)")
	}
	start := time.Now()
	if w.Close(50*time.Millisecond) || time.Since(start) > time.Second {
		t.Fatal("멎은 쓰기를 Close 가 상한 넘게 기다렸다(또는 다 썼다고 했다)")
	}
	w.Put(BootLine(1, "x", at)) // 닫은 뒤 맡긴 줄도 잃은 것으로 센다
	close(release)
	if err := AppendLedger(root, dk, BootLine(1, "x", at)); err != nil {
		t.Fatal(err)
	}
	ls := readLines(t, root, dk)
	if len(ls) != 1 || ls[0].Lost < 10 {
		t.Fatalf("잃은 줄이 다음 줄에 안 실렸다 %+v", ls)
	}
	a := NewLedgerAgg(at.Add(-time.Hour), at.Add(time.Hour))
	a.Add(encodeLedger(ls[0])[:len(encodeLedger(ls[0]))-1])
	if s := a.Finish(); s.Lost != ls[0].Lost || rowOf(s, judge.DevRowSync, "ops").Why != judge.CritLedgerLost {
		t.Fatalf("잃은 줄 요약 %d %+v", s.Lost, s.Rows)
	}
}

// 쓰기 실패도 잃은 줄이다(그 줄 + 앞서 실렸던 수가 다음 줄로 넘어간다).
func TestAppendLedgerFailureCarriesLost(t *testing.T) {
	root, dk := t.TempDir(), "dest"
	at := time.Date(2026, 12, 1, 9, 0, 0, 0, time.UTC)
	os.MkdirAll(LedgerDir(root, dk), 0o700)
	bad := filepath.Join(LedgerDir(root, dk), ledgerDay(at)+ledgerSuffix)
	if err := os.Mkdir(bad, 0o700); err != nil { // 날 파일 자리에 디렉토리 - 쓰기 실패
		t.Fatal(err)
	}
	if err := AppendLedger(root, dk, BootLine(1, "x", at)); err == nil {
		t.Fatal("일반 파일이 아닌 자리에 썼다")
	}
	os.Remove(bad)
	if err := AppendLedger(root, dk, BootLine(1, "x", at)); err != nil {
		t.Fatal(err)
	}
	if ls := readLines(t, root, dk); len(ls) != 1 || ls[0].Lost != 1 {
		t.Fatalf("실패한 줄 수 %+v", ls)
	}
}

// ── 요약(T-C3) ──

var t0 = time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)

func lineAt(l LedgerLine, at time.Time) []byte {
	l.V, l.At = LedgerV, at.UnixMilli()
	if l.Scope == "" && (l.K == LedgerTry || l.K == LedgerSend || l.Kind == "sync") {
		l.Scope = "ops"
	}
	b, _ := json.Marshal(l)
	return b
}

// cpuFill 은 [from, to) 를 5분 cpu 표본으로 덮는다(CPU 는 표본마다 ms).
func cpuFill(a *LedgerAgg, from, to time.Time, ms int64) {
	for at := from.Add(5 * time.Minute); !at.After(to); at = at.Add(5 * time.Minute) {
		a.Add(lineAt(LedgerLine{K: LedgerCPU, UserMS: ms, UpMS: 300_000, WallMS: 300_000}, at))
	}
}

// rowOf 는 범위 scope 의 줄 id 다.
func rowOf(s LedgerSum, id, scope string) judge.ShadowRow {
	for _, r := range s.Rows {
		if r.ID == id && r.Scope == scope {
			return r
		}
	}
	return judge.ShadowRow{}
}

// 기대값 표: 7일 창, 덮음 100%, git 분 100 개(1..100회 - p95 = 95, 20 넘는 분 80), send(active) 500 개(1..500 초 - p95 = 475 초),
// 요청 전 100 개(busy 2 · budget 1 · git_budget 1 · deadline 1 · fresh 45 · loaded 50 - 빠짐 5 = 5% 통과, 신선함 뺀 분모 55),
// 순번을 잰 답 150(agent 100 + 요청 전 50) · stale 0(+ 순번 판정 없는 401 · 코드 없는 409 · 결과 모름은 분모 밖), CPU 표본 2015 개(창 끝 표본 하나는 창 밖) × 1ms / 300초.
func TestLedgerSummaryTable(t *testing.T) {
	from, to := t0, t0.Add(7*24*time.Hour)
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
	sync(1, LedgerLine{K: LedgerSkip, Skip: string(SkipBusy)})
	sync(1, LedgerLine{K: LedgerSkip, Skip: string(SkipUnconfirmed)}) // 대상 미확인 기한 빠짐도 빠짐이다
	sync(1, LedgerLine{K: LedgerSkip, Skip: string(SkipBudget)})
	sync(1, LedgerLine{K: LedgerSkip, Skip: string(SkipGitBudget)})
	sync(1, LedgerLine{K: LedgerSkip, Skip: string(SkipDeadline)})
	sync(45, LedgerLine{K: LedgerSkip, Skip: string(SkipFresh)})
	sync(50, LedgerLine{K: LedgerTry, Out: OutLoaded, Load: LoadAccepted, Status: 200})
	a.Add(lineAt(LedgerLine{K: LedgerTry, Kind: "agent", Out: OutCredRefused, Status: 401}, t0.Add(3*time.Hour)))
	a.Add(lineAt(LedgerLine{K: LedgerTry, Kind: "agent", Out: OutSeqReused, Status: 409}, t0.Add(3*time.Hour)))
	a.Add(lineAt(LedgerLine{K: LedgerTry, Kind: "agent", Out: OutResultLost, Status: 200, Why: WhyReplyBadJSON}, t0.Add(3*time.Hour)))
	s := a.Finish()
	want := []struct {
		id, scope string
		num, den  int64
		value     float64
		verdict   string
	}{
		{judge.DevRowGit, "device", 0, 100, 95, judge.VerdictFail},
		{judge.DevRowCPU, "device", 2015, 2015, 2015.0 / (2015 * 300_000), judge.VerdictPass}, // 창 끝(=to)의 표본은 덮음에만 든다
		{judge.DevRowWait, "ops", 0, 500, 475, judge.VerdictFail},
		{judge.DevRowSync, "ops", 5, 100, 0.05, judge.VerdictPass},
		{judge.DevRowStale, "ops", 0, 150, 0, judge.VerdictPass},
		{judge.DevRowWait, "lab", 0, 0, 0, judge.VerdictUndecided},
	}
	for _, w := range want {
		g := rowOf(s, w.id, w.scope)
		if g.Num != w.num || g.Den != w.den || g.Value != w.value || g.Verdict != w.verdict {
			t.Errorf("%s(%s): %+v, 기대 num %d den %d value %v %s", w.id, w.scope, g, w.num, w.den, w.value, w.verdict)
		}
	}
	ops := s.Scopes["ops"]
	if s.CoverageS != s.WindowS || s.GitHot != 80 || s.GitMax != 100 || ops.Sync[string(SkipFresh)] != 45 || ops.Sync[LoadAccepted] != 50 || ops.Sync[string(SkipUnconfirmed)] != 1 ||
		ops.SyncFresh != 45 || s.Tries["agent"] != 103 || s.Sends != 501 || ops.SeqOther != 2 || ops.SeqUnknown != 1 || s.Verdict != judge.VerdictFail {
		t.Fatalf("요약 %+v · ops %+v", s, ops)
	}
}

// D4 분모(G4): 서버가 순번을 실제로 잰 답만 분모, 충돌은 stale_seq · obs_seq_reused 만. 인증 오류만 있는 창은 분모 0(판정 불가), 코드 없는
// 409 는 충돌이 아니다.
func TestLedgerSeqDenominator(t *testing.T) {
	from, to := t0, t0.Add(7*24*time.Hour)
	run := func(ls ...LedgerLine) judge.ShadowRow {
		a := NewLedgerAgg(from, to)
		cpuFill(a, from, to, 1)
		for _, l := range ls {
			l.K, l.Kind = LedgerTry, "agent"
			a.Add(lineAt(l, t0.Add(time.Hour)))
		}
		return rowOf(a.Finish(), judge.DevRowStale, "ops")
	}
	cred := LedgerLine{Out: OutCredRefused, Status: 401}
	busy := LedgerLine{Out: OutBackoff, Status: 503}
	if r := run(cred, cred, busy); r.Den != 0 || r.Why != judge.CritZero {
		t.Fatalf("인증 오류 · 503 만 %+v", r)
	}
	if r := run(LedgerLine{Out: OutSeqReused, Status: 409}, LedgerLine{Out: OutLoaded, Load: LoadAccepted, Status: 200}); r.Num != 0 ||
		r.Den != 1 || r.Verdict != judge.VerdictPass {
		t.Fatalf("코드 없는 409 %+v", r)
	}
	if r := run(LedgerLine{Out: OutSeqReused, Status: 409, Code: CodeSeqReused}); r.Num != 1 || r.Den != 1 || r.Verdict != judge.VerdictFail {
		t.Fatalf("obs_seq_reused %+v", r)
	}
	if r := run(LedgerLine{Out: OutLoaded, Load: LoadStale, Status: 200}); r.Num != 1 || r.Verdict != judge.VerdictFail {
		t.Fatalf("stale_seq %+v", r)
	}
	if r := run(LedgerLine{Out: OutResultLost, Why: WhyReplyLost}); r.Den != 0 {
		t.Fatalf("결과 모름이 분모에 들었다 %+v", r)
	}
}

// 범위 분리(G5): 같은 목적지에서 ops 100 회 가운데 10 회가 빠지고 lab 900 회가 성공하면 ops D3 는 10% 미달이다(lab 이 묽히지 않는다).
// 기본값 근거(전체 판정)는 기기 · ops 줄뿐이다 - lab 만 미달이면 전체는 미달이 아니다.
func TestLedgerScopesSplit(t *testing.T) {
	from, to := t0, t0.Add(7*24*time.Hour)
	fill := func(a *LedgerAgg, scope string, n int, l LedgerLine) {
		for range n {
			l.Kind, l.Scope = "sync", scope
			a.Add(lineAt(l, t0.Add(time.Hour)))
		}
	}
	ok := LedgerLine{K: LedgerTry, Out: OutLoaded, Load: LoadAccepted, Status: 200}
	busy := LedgerLine{K: LedgerSkip, Skip: string(SkipBusy)}
	a := NewLedgerAgg(from, to)
	cpuFill(a, from, to, 1)
	fill(a, "ops", 90, ok)
	fill(a, "ops", 10, busy)
	fill(a, "lab", 900, ok)
	s := a.Finish()
	if r := rowOf(s, judge.DevRowSync, "ops"); r.Num != 10 || r.Den != 100 || r.Verdict != judge.VerdictFail {
		t.Fatalf("ops D3 %+v", r)
	}
	if r := rowOf(s, judge.DevRowSync, "lab"); r.Num != 0 || r.Den != 900 || r.Verdict != judge.VerdictPass {
		t.Fatalf("lab D3 %+v", r)
	}
	if s.Verdict != judge.VerdictFail || s.Why != judge.DevRowSync {
		t.Fatalf("전체 %s(%s)", s.Verdict, s.Why)
	}
	b := NewLedgerAgg(from, to)
	cpuFill(b, from, to, 1)
	fill(b, "ops", 100, ok)
	fill(b, "lab", 90, ok)
	fill(b, "lab", 10, busy)
	if s := b.Finish(); rowOf(s, judge.DevRowSync, "lab").Verdict != judge.VerdictFail || s.Verdict == judge.VerdictFail {
		t.Fatalf("lab 만 미달인데 전체 %s(%s)", s.Verdict, s.Why)
	}
}

// D5 와 덮음은 같은 표본 집합이다(G9): 창 시작 직후 8시간 멈춘 표본(긴 구간)은 덮음에서도 CPU 평균에서도 빠진다 - 1.05% 인 agent 가 긴
// 유휴 구간으로 1% 아래로 묽어지지 않는다.
func TestLedgerCPUSharesCoverageSpans(t *testing.T) {
	from, to := t0, t0.Add(7*24*time.Hour)
	a := NewLedgerAgg(from, to)
	a.Add(lineAt(LedgerLine{K: LedgerCPU, UserMS: 1, UpMS: 8 * 3_600_000, WallMS: 8 * 3_600_000}, from.Add(8*time.Hour)))
	cpuFill(a, from.Add(8*time.Hour), to, 3150) // 3150ms / 300초 = 1.05%
	s := a.Finish()
	r := rowOf(s, judge.DevRowCPU, "device")
	if s.CPUGaps != 1 || r.Den != s.CPULines || r.Value != 0.0105 || r.Verdict != judge.VerdictFail {
		t.Fatalf("긴 구간이 CPU 평균을 묽혔다: gaps %d · %+v", s.CPUGaps, r)
	}
}

// 측정 불가와 0 건: 빈틈 · 옛 판 · 못 읽은 줄 · 음수 차분 · 음수 대기 · 범위 없는 대상 줄 · 분모 0 · 최솟값 미달은 모두 판정 불가이고, 같은
// 0 이라도 분모가 서면 0 건(통과)이다. 덮음 문턱은 절대 6일이다(창 비율이 아니다).
func TestLedgerSummaryUndecidedIsNotZero(t *testing.T) {
	week := 7 * 24 * time.Hour
	base := func(a *LedgerAgg) {
		a.Add(lineAt(LedgerLine{K: LedgerTry, Kind: "agent", Out: OutLoaded, Load: LoadUnchanged, Status: 200, Git: 3}, t0.Add(time.Hour)))
	}
	cases := []struct {
		name   string
		window time.Duration
		fill   func(a *LedgerAgg)
		id     string
		scope  string
		why    string
	}{
		{"장부 없음(분모 0 · 덮음 0)", week, func(*LedgerAgg) {}, judge.DevRowStale, "ops", judge.CritCoverage},
		{"7일 창 덮음 5.9일", week, func(a *LedgerAgg) { cpuFill(a, t0, t0.Add(5*24*time.Hour+21*time.Hour+36*time.Minute), 1); base(a) },
			judge.DevRowGit, "device", judge.CritCoverage},
		{"14일 창 덮음 6.5일", 2 * week, func(a *LedgerAgg) { cpuFill(a, t0, t0.Add(6*24*time.Hour+12*time.Hour), 1); base(a) },
			judge.DevRowGit, "device", ""},
		{"하루 창 덮음 100%", 24 * time.Hour, func(a *LedgerAgg) { cpuFill(a, t0, t0.Add(24*time.Hour), 1); base(a) },
			judge.DevRowGit, "device", judge.CritCoverage},
		{"멎은 표본(8시간 한 줄)은 안 덮는다", week, func(a *LedgerAgg) {
			cpuFill(a, t0, t0.Add(week-28*time.Hour), 1)
			a.Add(lineAt(LedgerLine{K: LedgerCPU, UpMS: 28 * 3_600_000, WallMS: 28 * 3_600_000}, t0.Add(week)))
			base(a)
		}, judge.DevRowGit, "device", judge.CritCoverage},
		{"덮음 100% · 0 건", week, func(a *LedgerAgg) { cpuFill(a, t0, t0.Add(week), 1); base(a) }, judge.DevRowStale, "ops", ""},
		{"덮음 100% · 서버 답 0", week, func(a *LedgerAgg) { cpuFill(a, t0, t0.Add(week), 1) }, judge.DevRowStale, "ops", judge.CritZero},
		{"모르는 판 줄", week, func(a *LedgerAgg) {
			cpuFill(a, t0, t0.Add(week), 1)
			base(a)
			a.Add([]byte(fmt.Sprintf(`{"v":2,"k":"try","at":%d}`, t0.Add(time.Hour).UnixMilli())))
		}, judge.DevRowStale, "ops", judge.CritMixed},
		{"장부에 없는 상태 기록(옛 판)", week, func(a *LedgerAgg) {
			a.Expect("rk", t0.Add(3*time.Hour), true)
			cpuFill(a, t0, t0.Add(week), 1)
			base(a)
		}, judge.DevRowGit, "device", judge.CritMixed},
		{"못 읽은 줄", week, func(a *LedgerAgg) { cpuFill(a, t0, t0.Add(week), 1); base(a); a.Add([]byte(`{"v":1,`)) }, judge.DevRowCPU,
			"device", judge.CritBadLine},
		{"음수 CPU 차분", week, func(a *LedgerAgg) {
			cpuFill(a, t0, t0.Add(week), 1)
			base(a)
			a.Add(lineAt(LedgerLine{K: LedgerCPU, UserMS: -1500, UpMS: 300_000, WallMS: 300_000}, t0.Add(time.Hour)))
		}, judge.DevRowCPU, "device", judge.CritBadLine},
		{"음수 대기", week, func(a *LedgerAgg) {
			cpuFill(a, t0, t0.Add(week), 1)
			base(a)
			a.Add(lineAt(LedgerLine{K: LedgerSend, Kind: "agent", Active: true, WaitMS: -1}, t0.Add(time.Hour)))
		}, judge.DevRowWait, "ops", judge.CritBadLine},
		{"범위 없는 시도 줄", week, func(a *LedgerAgg) {
			cpuFill(a, t0, t0.Add(week), 1)
			a.Add([]byte(fmt.Sprintf(`{"v":1,"k":"try","kind":"agent","out":"loaded","at":%d}`, t0.Add(time.Hour).UnixMilli())))
		}, judge.DevRowStale, "ops", judge.CritBadLine},
		{"요청 전 99 개(최솟값 미달)", week, func(a *LedgerAgg) {
			for range 99 {
				a.Add(lineAt(LedgerLine{K: LedgerSkip, Kind: "sync", Skip: string(SkipFresh)}, t0.Add(time.Hour)))
			}
		}, judge.DevRowSync, "ops", judge.CritMin},
	}
	for _, c := range cases {
		a := NewLedgerAgg(t0, t0.Add(c.window))
		c.fill(a)
		s := a.Finish()
		g := rowOf(s, c.id, c.scope)
		wantV := judge.VerdictUndecided
		if c.why == "" {
			wantV = judge.VerdictPass
		}
		if g.Verdict != wantV || g.Why != c.why {
			t.Errorf("%s: %s(%s) %+v, 기대 %s(%s)", c.name, c.id, c.scope, g, wantV, c.why)
		}
	}
	// 상태 기록과 같은 저장소 · 같은 시각의 장부 줄이 있으면 섞임이 아니다(창 끝 1분 안 기록은 대조에서 뺀다).
	a := NewLedgerAgg(t0, t0.Add(week))
	a.Expect("", t0.Add(time.Hour), true)
	a.Expect("", t0.Add(week).Add(-30*time.Second), false)
	cpuFill(a, t0, t0.Add(week), 1)
	base(a)
	if s := a.Finish(); s.Unledgered != 0 || rowOf(s, judge.DevRowGit, "device").Verdict != judge.VerdictPass {
		t.Fatalf("맞는 기록 %+v", s.Rows)
	}
}

// 창 끝 뒤 표본(다음 날 파일)의 구간도 창 안을 덮고(ReadLedger 가 그 날 파일을 읽는다), 창 밖 줄은 세지 않는다.
func TestReadLedgerWindowEdges(t *testing.T) {
	root, dk := t.TempDir(), "dest"
	from, to := t0.Add(-50*time.Minute), t0.Add(-time.Minute) // 11-30 23:10 ~ 23:59, 끝을 덮는 표본은 12-01 00:00 파일
	for at := t0.Add(-2 * time.Hour); !at.After(t0.Add(time.Hour)); at = at.Add(5 * time.Minute) {
		appendAt(t, root, dk, CPULine(time.Millisecond, 0, 5*time.Minute, 5*time.Minute, 1, "x", at))
	}
	a := NewLedgerAgg(from, to)
	if err := ReadLedger(root, dk, a); err != nil {
		t.Fatal(err)
	}
	if s := a.Finish(); s.CoverageS != s.WindowS || s.CPULines != 10 {
		t.Fatalf("창 끝 덮음 %d/%d · cpu 줄 %d", s.CoverageS, s.WindowS, s.CPULines)
	}
}
