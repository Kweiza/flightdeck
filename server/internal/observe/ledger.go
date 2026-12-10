package observe

import (
	"bufio"
	"encoding/json"
	"errors"
	"io/fs"
	"math"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/kweiza/flightdeck/internal/judge"
)

// 기기 관측 장부(설계 「관측 그림자」 8절 · B5). 관측 경로(Once · 요청 전 미리 보기 · 훅 예약 · agent 대상 재판정 · agent 올림 · agent CPU)가
// 모두 AppendLedger 한 자리로 한 줄씩 붙인다. 상태 파일(RepoState)은 바꾸지 않는다 - 옛 판이 상태를 다시 써도 장부 칸을 잃지 않는다.
//
//	<destKey>/ledger/YYYYMMDD.jsonl   하루(UTC) 한 파일, append-only, 한 줄 ≤ 512 바이트(O_APPEND 한 번 쓰기 - 여러 프로세스가 잠금 없이
//	                                  붙여도 줄이 안 섞인다), 하루 8 MiB 상한(넘으면 cap 한 줄 뒤 그날 멈춤 - 빈틈으로 보인다), 10일 보관
//
// 줄 종류(닫힌 목록): try(git · 네트워크를 쓴 관측 하나) · skip(건너뜀 - 잠금 busy · 예산 · Gate · 대상 재판정 포함) · send(agent 올림 -
// 활동 여부 · 고를 수 있게 된 뒤 올림까지 대기) · cpu(agent 의 getrusage 표본) · boot(agent 관측 시작) · cap(하루 상한). 경로 · 원문은 싣지
// 않는다 - 저장소는 열쇠 해시 앞 16 hex, 나머지는 닫힌 사유 코드 · 수다.

// LedgerV 는 장부 줄의 꼴 판이다. 다른 값의 줄은 읽는 쪽이 「모르는 판」으로 센다(측정 불가).
const LedgerV = 1

const (
	ledgerDirName  = "ledger"
	ledgerSuffix   = ".jsonl"
	ledgerLineMax  = 512     // 줄 하나의 상한(줄바꿈 포함)
	ledgerDayMax   = 8 << 20 // 하루 파일 상한
	LedgerKeepDays = 10      // 보관 일수 - 읽기 창의 상한이기도 하다
	ledgerFieldMax = 40      // 글 칸 하나의 상한(닫힌 코드라 넉넉하다)
	ledgerRKHex    = 16
)

// 줄 종류.
const (
	LedgerTry  = "try"
	LedgerSkip = "skip"
	LedgerSend = "send"
	LedgerCPU  = "cpu"
	LedgerBoot = "boot"
	LedgerCap  = "cap"
)

// LedgerLine 은 장부 한 줄이다. At 은 벽 시각 unix ms 다.
type LedgerLine struct {
	V      int    `json:"v"`
	K      string `json:"k"`
	At     int64  `json:"at"`
	Kind   string `json:"kind,omitempty"` // manual · hook · sync · agent · resync
	Trig   string `json:"tr,omitempty"`
	RK     string `json:"rk,omitempty"`
	Out    string `json:"out,omitempty"`
	Skip   string `json:"skip,omitempty"`
	Load   string `json:"load,omitempty"`
	Code   string `json:"code,omitempty"`
	Why    string `json:"why,omitempty"`
	Status int    `json:"st,omitempty"`
	Git    int64  `json:"git,omitempty"`
	Active bool   `json:"act,omitempty"`
	WaitMS int64  `json:"wait_ms,omitempty"`
	UserMS int64  `json:"user_ms,omitempty"`
	SysMS  int64  `json:"sys_ms,omitempty"`
	UpMS   int64  `json:"up_ms,omitempty"`   // 직전 표본(또는 시작) 뒤 단조 경과
	WallMS int64  `json:"wall_ms,omitempty"` // 직전 표본(또는 시작) 뒤 벽 경과
	PID    int    `json:"pid,omitempty"`
	Build  string `json:"fd,omitempty"`
	Pad    string `json:"pad,omitempty"` // cap 줄이 하루 상한을 채우는 자리
}

// String 은 계기의 장부 이름이다.
func (k Kind) String() string {
	switch k {
	case KindManual:
		return "manual"
	case KindHook:
		return "hook"
	case KindSync:
		return "sync"
	case KindAgent:
		return "agent"
	case KindResync:
		return "resync"
	}
	return "other"
}

// ledgerCode 는 글 칸을 닫힌 코드 꼴로 접는다(허용 글자 밖 · 너무 긴 것은 "other"). 순수 함수다.
func ledgerCode(s string) string {
	if len(s) > ledgerFieldMax {
		return "other"
	}
	for _, c := range s {
		ok := c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || strings.ContainsRune("_:.-", c)
		if !ok {
			return "other"
		}
	}
	return s
}

// LedgerRepoKey 는 장부의 저장소 열쇠다(RepoKey 앞 16 hex).
func LedgerRepoKey(commonDir string) string { return LedgerRK(RepoKey(commonDir)) }

// LedgerRK 는 저장소 열쇠(RepoKey)의 장부 꼴이다(앞 16 hex).
func LedgerRK(repoKey string) string { return repoKey[:min(len(repoKey), ledgerRKHex)] }

// ResultLine 은 관측 결과 하나의 줄이다(시도면 try, 아니면 skip). 순수 함수다.
func ResultLine(kind Kind, trigger, rk string, r Result, at time.Time) LedgerLine {
	k := LedgerSkip
	if r.tried {
		k = LedgerTry
	}
	return LedgerLine{V: LedgerV, K: k, At: at.UnixMilli(), Kind: kind.String(), Trig: trigger, RK: rk, Out: r.Outcome, Skip: string(r.Skip),
		Load: r.Load, Code: r.Code, Why: r.Reason, Status: r.Status, Git: r.GitExecs}
}

// SkipLine 은 Once 밖에서 끝난 건너뜀(미리 보기 · 훅 예약 · agent 대상 재판정)의 줄이다. 순수 함수다.
func SkipLine(kind Kind, trigger, rk string, s Skip, at time.Time) LedgerLine {
	return LedgerLine{V: LedgerV, K: LedgerSkip, At: at.UnixMilli(), Kind: kind.String(), Trig: trigger, RK: rk, Out: ResSkipped, Skip: string(s)}
}

// SendLine 은 agent 올림 하나의 줄이다(활동 여부 · 고를 수 있게 된 뒤 올림까지 대기). 순수 함수다.
func SendLine(trigger, rk string, active bool, wait time.Duration, at time.Time) LedgerLine {
	return LedgerLine{V: LedgerV, K: LedgerSend, At: at.UnixMilli(), Kind: KindAgent.String(), Trig: trigger, RK: rk, Active: active,
		WaitMS: max(0, wait.Milliseconds())}
}

// CPULine 은 agent 의 CPU 표본 하나다(직전 표본 뒤의 차분). 순수 함수다.
func CPULine(user, sys, up, wall time.Duration, pid int, build string, at time.Time) LedgerLine {
	return LedgerLine{V: LedgerV, K: LedgerCPU, At: at.UnixMilli(), UserMS: max(0, user.Milliseconds()), SysMS: max(0, sys.Milliseconds()),
		UpMS: up.Milliseconds(), WallMS: wall.Milliseconds(), PID: pid, Build: build}
}

// BootLine 은 agent 관측 시작의 줄이다. 순수 함수다.
func BootLine(pid int, build string, at time.Time) LedgerLine {
	return LedgerLine{V: LedgerV, K: LedgerBoot, At: at.UnixMilli(), PID: pid, Build: build}
}

// encodeLedger 는 줄 하나의 바이트다(줄바꿈 포함). 글 칸은 닫힌 코드로 접는다. 순수 함수다.
func encodeLedger(l LedgerLine) []byte {
	for _, p := range []*string{&l.K, &l.Kind, &l.Trig, &l.RK, &l.Out, &l.Skip, &l.Load, &l.Code, &l.Why, &l.Build} {
		*p = ledgerCode(*p)
	}
	return append(marshal(l), '\n')
}

// capLine 은 하루 상한 줄이다: 남은 몫 room 을 채워(못 채우면 넘겨) 그 뒤 쓰기가 모두 상한에 걸리게 한다. 순수 함수다.
func capLine(at time.Time, room int64) []byte {
	l := LedgerLine{V: LedgerV, K: LedgerCap, At: at.UnixMilli()}
	b := append(marshal(l), '\n')
	if pad := room - int64(len(b)) - int64(len(`,"pad":""`)); pad > 0 {
		l.Pad = strings.Repeat(" ", int(pad))
		b = append(marshal(l), '\n')
	}
	return b
}

func ledgerDay(at time.Time) string { return at.UTC().Format("20060102") }

// LedgerDir 는 목적지의 장부 디렉토리다.
func LedgerDir(root, destKey string) string {
	return filepath.Join(destDir(root, destKey), ledgerDirName)
}

// AppendLedger 는 장부의 유일한 쓰기다: 그날 파일에 줄 하나를 O_APPEND 한 번으로 붙인다. 그날 파일이 처음이면 보관 일수 밖 파일을
// 지운다. 하루 상한을 넘을 줄이면 cap 줄 하나로 바꾸고, 이미 넘었으면 아무것도 안 쓴다(그 뒤는 빈틈).
func AppendLedger(root, destKey string, l LedgerLine) error {
	b := encodeLedger(l)
	if len(b) > ledgerLineMax {
		return errors.New("장부 줄이 상한을 넘었다")
	}
	at := time.UnixMilli(l.At)
	dir, err := privateDir(LedgerDir(root, destKey))
	if err != nil {
		return err
	}
	name := filepath.Join(dir, ledgerDay(at)+ledgerSuffix)
	var size int64
	switch fi, err := os.Lstat(name); {
	case errors.Is(err, fs.ErrNotExist):
		pruneLedger(dir, at)
	case err != nil:
		return err
	case !fi.Mode().IsRegular():
		return errors.New("장부 파일이 일반 파일이 아니다")
	default:
		size = fi.Size()
	}
	if size >= ledgerDayMax {
		return nil
	}
	if size+int64(len(b)) > ledgerDayMax {
		b = capLine(at, ledgerDayMax-size)
	}
	f, err := os.OpenFile(name, os.O_WRONLY|os.O_APPEND|os.O_CREATE, 0o600)
	if err != nil {
		return err
	}
	_, werr := f.Write(b)
	if cerr := f.Close(); werr == nil {
		werr = cerr
	}
	return werr
}

// ledgerFileDay 는 장부 파일 이름의 날짜다(꼴 밖이면 ok 거짓).
func ledgerFileDay(name string) (time.Time, bool) {
	d, ok := strings.CutSuffix(name, ledgerSuffix)
	if !ok || len(d) != 8 {
		return time.Time{}, false
	}
	t, err := time.Parse("20060102", d)
	return t, err == nil
}

// pruneLedger 는 보관 일수 밖의 장부 파일을 지운다(장부 꼴 이름만).
func pruneLedger(dir string, now time.Time) {
	ents, err := os.ReadDir(dir)
	if err != nil {
		return
	}
	cut := now.UTC().Truncate(24*time.Hour).AddDate(0, 0, -LedgerKeepDays)
	for _, e := range ents {
		if d, ok := ledgerFileDay(e.Name()); ok && d.Before(cut) && e.Type().IsRegular() {
			_ = os.Remove(filepath.Join(dir, e.Name()))
		}
	}
}

// ── 읽기 · 요약 ──────────────────────────────────────────────────────────────────────────────────────────────────

// LedgerSum 은 장부 요약이다(fd observe --tally). 판정은 Rows(judge.DeviceCriteria).
type LedgerSum struct {
	From       string `json:"from"`
	To         string `json:"to"`
	WindowS    int64  `json:"window_s"`
	CoverageS  int64  `json:"coverage_s"`
	Lines      int64  `json:"lines"`
	Bad        int64  `json:"bad"`
	Foreign    int64  `json:"foreign"`
	Unledgered int64  `json:"unledgered"`
	Caps       int64  `json:"caps"`
	Boots      int64  `json:"boots"`

	Tries map[string]int64 `json:"tries"` // 계기별 시도
	Skips map[string]int64 `json:"skips"` // 사유별 건너뜀(모든 계기)

	GitTotal   int64 `json:"git_total"`
	GitMinutes int64 `json:"git_minutes"` // git 이 돈 분
	GitP95     int64 `json:"git_p95"`
	GitMax     int64 `json:"git_max"`
	GitHot     int64 `json:"git_hot"` // DeviceGitHot 을 넘는 분

	Sends    int64   `json:"sends"`
	WaitN    int64   `json:"wait_n"` // send(active)
	WaitP95S float64 `json:"wait_p95_s"`

	Sync       map[string]int64 `json:"sync"` // 요청 전 관측의 결과별(올림 = 적재 결과, 그 밖은 사유 코드)
	SyncN      int64            `json:"sync_n"`
	SyncMissed int64            `json:"sync_missed"`

	Reached   int64 `json:"reached"` // 서버 답을 받은 시도
	StaleSeq  int64 `json:"stale_seq"`
	SeqReused int64 `json:"seq_reused"`

	CPULines int64 `json:"cpu_lines"`
	CPUMS    int64 `json:"cpu_ms"`
	CPUUpMS  int64 `json:"cpu_up_ms"`

	Rows    []judge.ShadowRow `json:"rows"`
	Verdict string            `json:"verdict"`
	Why     string            `json:"why,omitempty"`
}

// syncMissed 는 요청 전 관측이 예산 · 잠금 · busy 로 빠진 줄인가다(D3 의 분자). 순수 함수다.
func syncMissed(l LedgerLine) bool {
	switch Skip(l.Skip) {
	case SkipBusy, SkipBudget, SkipGitBudget, SkipNoLock:
		return true
	}
	return l.Out == ResLocal && l.Why == "lock_failed"
}

type ledgerSpan struct{ from, to int64 }

// LedgerAgg 는 장부 요약의 누적기다. 순수하다(I/O 없음 - ReadLedger 가 줄을 넣는다). 상태 기록(Expect)을 줄보다 먼저 넣는다.
type LedgerAgg struct {
	from, to int64 // unix ms, [from, to)
	sum      LedgerSum
	minutes  map[int64]int64
	waits    []float64
	spans    []ledgerSpan
	expect   map[string]bool // 상태 기록 열쇠(k · at) → 장부 줄을 봤나
}

// NewLedgerAgg 는 창 [from, to) 의 누적기다.
func NewLedgerAgg(from, to time.Time) *LedgerAgg {
	return &LedgerAgg{from: from.UnixMilli(), to: to.UnixMilli(), minutes: map[int64]int64{}, expect: map[string]bool{},
		sum: LedgerSum{From: from.UTC().Format(time.RFC3339), To: to.UTC().Format(time.RFC3339), Tries: map[string]int64{},
			Skips: map[string]int64{}, Sync: map[string]int64{}}}
}

func expectKey(k string, atMS int64) string {
	return k + "@" + time.UnixMilli(atMS).UTC().Format(time.RFC3339Nano)
}

// Expect 는 상태 파일에 남은 기록 하나(시도면 tried)다 - 창 안이고 창 끝 DeviceLedgerSettle 앞이면 같은 시각의 장부 줄이 있어야 한다.
// 없으면 옛 판(장부를 모르는 판)이 낸 관측이거나 장부 쓰기가 실패한 것이다(측정 불가).
func (a *LedgerAgg) Expect(at time.Time, tried bool) {
	ms := at.UnixMilli()
	if ms < a.from || ms >= a.to-judge.DeviceLedgerSettle.Milliseconds() {
		return
	}
	k := LedgerSkip
	if tried {
		k = LedgerTry
	}
	if _, ok := a.expect[expectKey(k, ms)]; !ok {
		a.expect[expectKey(k, ms)] = false
	}
}

// Add 는 장부 줄 하나를 넣는다(줄바꿈 없이).
func (a *LedgerAgg) Add(raw []byte) {
	var l LedgerLine
	if err := json.Unmarshal(raw, &l); err != nil || l.K == "" {
		a.sum.Bad++
		return
	}
	if l.At < a.from || l.At >= a.to {
		if l.V == LedgerV && l.K == LedgerCPU { // 창 끝 뒤 표본의 구간이 창 안으로 걸치는 몫
			a.span(l)
		}
		return
	}
	a.sum.Lines++
	if l.V != LedgerV {
		a.sum.Foreign++
		return
	}
	switch l.K {
	case LedgerTry, LedgerSkip:
		if _, ok := a.expect[expectKey(l.K, l.At)]; ok {
			a.expect[expectKey(l.K, l.At)] = true
		}
		if l.K == LedgerTry {
			a.sum.Tries[l.Kind]++
			if l.Git > 0 {
				a.minutes[l.At/60_000] += l.Git
				a.sum.GitTotal += l.Git
			}
			if l.Status != 0 {
				a.sum.Reached++
			}
			if l.Load == LoadStale {
				a.sum.StaleSeq++
			}
			if l.Out == OutSeqReused {
				a.sum.SeqReused++
			}
		} else {
			a.sum.Skips[l.Skip]++
		}
		if l.Kind == KindSync.String() {
			a.sum.SyncN++
			res := l.Skip
			switch {
			case res == "" && l.Load != "":
				res = l.Load
			case res == "":
				res = l.Out
			}
			a.sum.Sync[res]++
			if syncMissed(l) {
				a.sum.SyncMissed++
			}
		}
	case LedgerSend:
		a.sum.Sends++
		if l.Active {
			a.waits = append(a.waits, float64(l.WaitMS)/1000)
		}
	case LedgerCPU:
		a.sum.CPULines++
		a.sum.CPUMS += l.UserMS + l.SysMS
		a.sum.CPUUpMS += max(0, l.UpMS)
		a.span(l)
	case LedgerBoot:
		a.sum.Boots++
	case LedgerCap:
		a.sum.Caps++
	default:
		a.sum.Foreign++
	}
}

// span 은 cpu 표본 하나가 덮는 구간이다: 벽 · 단조 경과가 둘 다 0 이상 DeviceCPUGapMax 이하일 때만(잠듦 · 멈춤 · 시계 뜀이면 안 덮는다).
func (a *LedgerAgg) span(l LedgerLine) {
	gap := judge.DeviceCPUGapMax.Milliseconds()
	if l.UpMS < 0 || l.WallMS < 0 || l.UpMS > gap || l.WallMS > gap {
		return
	}
	a.spans = append(a.spans, ledgerSpan{max(a.from, l.At-l.UpMS), min(a.to, l.At)})
}

// coverage 는 덮는 구간들의 합집합 길이(ms)다.
func coverage(spans []ledgerSpan) int64 {
	sort.Slice(spans, func(i, j int) bool { return spans[i].from < spans[j].from })
	var total, curF, curT int64
	open := false
	for _, s := range spans {
		if s.to <= s.from {
			continue
		}
		switch {
		case !open:
			curF, curT, open = s.from, s.to, true
		case s.from <= curT:
			curT = max(curT, s.to)
		default:
			total += curT - curF
			curF, curT = s.from, s.to
		}
	}
	if open {
		total += curT - curF
	}
	return total
}

// nearestRank 는 오름차순 정렬한 xs 의 q 분위수(가장 가까운 순위)다. 비면 0.
func nearestRank[T int64 | float64](xs []T, q float64) T {
	if len(xs) == 0 {
		return 0
	}
	slices.Sort(xs)
	i := int(math.Ceil(q*float64(len(xs)))) - 1
	return xs[max(0, min(i, len(xs)-1))]
}

// Finish 는 요약과 판정이다.
func (a *LedgerAgg) Finish() LedgerSum {
	s := a.sum
	s.WindowS = (a.to - a.from) / 1000
	s.CoverageS = coverage(a.spans) / 1000
	for _, seen := range a.expect {
		if !seen {
			s.Unledgered++
		}
	}
	per := make([]int64, 0, len(a.minutes))
	for _, n := range a.minutes {
		per = append(per, n)
		s.GitMax = max(s.GitMax, n)
		if n > judge.DeviceGitHot {
			s.GitHot++
		}
	}
	s.GitMinutes = int64(len(per))
	s.GitP95 = nearestRank(per, judge.DeviceQuantile)
	s.WaitN = int64(len(a.waits))
	s.WaitP95S = nearestRank(a.waits, judge.DeviceQuantile)
	s.Rows = judge.DeviceCriteria(judge.DeviceIn{WindowS: s.WindowS, CoverageS: s.CoverageS, Bad: s.Bad, Foreign: s.Foreign,
		Unledgered: s.Unledgered, Caps: s.Caps, GitMinutes: s.GitMinutes, GitP95: s.GitP95, WaitN: s.WaitN, WaitP95S: s.WaitP95S,
		SyncN: s.SyncN, SyncMissed: s.SyncMissed, Reached: s.Reached, Stale: s.StaleSeq + s.SeqReused, CPULines: s.CPULines,
		CPUMS: s.CPUMS, CPUUpMS: s.CPUUpMS})
	s.Verdict, s.Why = judge.ShadowOverall(s.Rows)
	return s
}

// ReadLedger 는 목적지 destKey 의 장부와 상태 기록을 a 에 넣는다. 읽기만 한다 - 디렉토리 · 파일 · 잠금을 만들지 않는다. 장부 디렉토리가
// 없으면 아무 줄도 없다(측정 불가로 보인다).
func ReadLedger(root, destKey string, a *LedgerAgg) error {
	dir := destDir(root, destKey)
	if ents, err := os.ReadDir(dir); err == nil {
		for _, e := range ents {
			if !strings.HasSuffix(e.Name(), stateSuffix) || !e.Type().IsRegular() {
				continue
			}
			var rs RepoState
			if !readJSON(filepath.Join(dir, e.Name()), stateBytesMax, &rs) || rs.Schema != stateSchema {
				continue
			}
			for _, r := range rs.History {
				a.Expect(r.At, true)
			}
			if rs.LastSkip != nil {
				a.Expect(rs.LastSkip.At, false)
			}
		}
	}
	ents, err := os.ReadDir(filepath.Join(dir, ledgerDirName))
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	// 창 첫날부터, 창 끝 뒤 표본(그 표본의 구간이 창 끝 앞을 덮는다)이 있을 수 있는 날까지.
	first := time.UnixMilli(a.from).UTC().Truncate(24 * time.Hour)
	last := time.UnixMilli(a.to).Add(judge.DeviceCPUGapMax)
	for _, e := range ents {
		d, ok := ledgerFileDay(e.Name())
		if !ok || !e.Type().IsRegular() || d.Before(first) || d.After(last) {
			continue
		}
		if err := readLedgerFile(filepath.Join(dir, ledgerDirName, e.Name()), a); err != nil {
			return err
		}
	}
	return nil
}

func readLedgerFile(path string, a *LedgerAgg) error {
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	defer f.Close()
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 0, 4096), 4*ledgerLineMax)
	for sc.Scan() {
		if len(sc.Bytes()) > 0 {
			a.Add(sc.Bytes())
		}
	}
	if errors.Is(sc.Err(), bufio.ErrTooLong) {
		a.sum.Bad++
		return nil
	}
	return sc.Err()
}
