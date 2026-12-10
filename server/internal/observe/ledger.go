package observe

import (
	"bufio"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"math"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/kweiza/flightdeck/internal/judge"
)

// 기기 관측 장부(설계 「관측 그림자」 8절 · B5). 관측 경로(Once · 요청 전 미리 보기 · 훅 예약 · agent 대상 재판정 · agent 올림 · agent CPU)가
// 모두 AppendLedger 한 자리로 한 줄씩 붙인다. 상태 파일(RepoState)은 바꾸지 않는다 - 옛 판이 상태를 다시 써도 장부 칸을 잃지 않는다.
//
//	<destKey>/ledger/YYYYMMDD.jsonl   하루(UTC) 한 파일, append-only, 한 줄 ≤ 512 바이트(O_APPEND 한 번 쓰기 - 여러 프로세스가 잠금 없이
//	                                  붙여도 줄이 안 섞인다), 하루 8 MiB 상한(cap 줄 자리를 남겨 두고 넘으면 cap 한 줄 뒤 그날 멈춤 - 빈틈으로
//	                                  보인다), 오늘 + 지난 14일 보관
//	<destKey>/<proj>.ledgered         이 판이 장부에 남긴 마지막 상태 기록 시각(unix ms) - 장부를 모르는 옛 판은 이 파일을 안 고친다
//
// 줄 종류(닫힌 목록): try(git · 네트워크를 쓴 관측 하나) · skip(건너뜀 - 잠금 busy · 예산 · Gate · 기한 · 대상 재판정 포함) · send(agent
// 올림 - 활동 여부 · 고를 수 있게 된 뒤 올림까지 대기) · cpu(agent 의 getrusage 표본) · boot(agent 관측 시작) · cap(하루 상한). 경로 · 원문은
// 싣지 않는다 - 저장소는 열쇠 해시 앞 16 hex, 범위(ops · lab)는 프로젝트에서, 나머지는 닫힌 사유 코드 · 수다.
//
// 꺼짐(SkipOff) · 환경 덮어쓰기(SkipEnvOverride)는 적지 않는다(LedgeredSkip) - 관측을 쓰지 않는 사람의 obs/ 에 아무것도 남지 않는다.

// LedgerV 는 장부 줄의 꼴 판이다. 다른 값의 줄은 읽는 쪽이 「모르는 판」으로 센다(측정 불가).
const LedgerV = 1

const (
	ledgerDirName  = "ledger"
	ledgerSuffix   = ".jsonl"
	ledgerLineMax  = 512     // 줄 하나의 상한(줄바꿈 포함)
	ledgerDayMax   = 8 << 20 // 하루 파일 상한
	ledgerFieldMax = 40      // 글 칸 하나의 상한(닫힌 코드라 넉넉하다)
	ledgerRKHex    = 16
	// ledgerCapAt 은 보통 줄이 넘지 못하는 크기다 - 상한 앞 한 줄 몫을 cap 줄 자리로 남긴다. 이 크기에 닿는 쓰기는 보통 줄 대신(또는 동시
	// 작성자와 함께 넘었으면 그 뒤에) cap 줄을 남긴다. 읽는 쪽은 이 크기에 닿은 파일을 cap 줄이 없어도 불완전으로 본다.
	ledgerCapAt = ledgerDayMax - ledgerLineMax
	// ledgerKeepFiles 는 남기는 날 파일 수다: 가장 긴 창(judge.ShadowReadDaysMax = 14일)은 UTC 날짜 경계 때문에 창 첫날 조각 · 오늘 조각을
	// 포함해 15 개 날 파일에 걸친다 - 14 개만 남기면 14일 창의 첫 몇 시간이 늘 빠져 덮음이 모자란다.
	ledgerKeepFiles = judge.ShadowReadDaysMax + 1
	// ledgerQueueMax 는 막지 않는 쓰기(LedgerWriter)의 대기열 상한이다 - 넘치면 그 줄을 잃은 것으로 센다(lost).
	ledgerQueueMax = 64
	ledgeredSuffix = ".ledgered"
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
	Scope  string `json:"sc,omitempty"` // ops · lab(프로젝트로 - judge.ShadowScope). 대상을 모르는 건너뜀은 비어 있다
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
	// Mix 는 이 관측이 잠금 안에서 찾은, 장부를 모르는 판이 남긴 상태 기록 수다(옆 파일의 시각보다 뒤인 기록 - 상태 파일 상한 안이라
	// 일곱 자리를 넘지 않는다). MixFrom · MixTo 는 그 기록들의 시각 범위(unix ms) - 읽는 쪽은 그 범위가 창에 걸치면 섞임으로 센다.
	Mix     int64 `json:"mix,omitempty"`
	MixFrom int64 `json:"mxf,omitempty"`
	MixTo   int64 `json:"mxt,omitempty"`
	// Lost 는 이 프로세스가 이 목적지 장부에서 앞서 잃은 줄 수다(쓰기 대기열 넘침 · 쓰기 실패).
	Lost int64  `json:"lost,omitempty"`
	Pad  string `json:"pad,omitempty"` // cap 줄이 cap 자리를 채우는 몫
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

// lineScope 는 프로젝트의 장부 범위다(모르면 빈 글). 순수 함수다.
func lineScope(project string) string {
	if project == "" {
		return ""
	}
	return judge.ShadowScope(project)
}

// LedgeredSkip 은 이 건너뜀을 장부에 적는가다 - 꺼짐 · 환경 덮어쓰기는 적지 않는다(관측을 쓰지 않는 사람의 obs/ 쓰기 0). Once 와 Once 밖
// 갈래(cmd/fd 의 obsLedgerSkip)가 같은 술어를 쓴다. 순수 함수다.
func LedgeredSkip(s Skip) bool { return s != SkipOff && s != SkipEnvOverride }

// ResultLine 은 관측 결과 하나의 줄이다(시도면 try, 아니면 skip). 순수 함수다.
func ResultLine(kind Kind, trigger, rk, project string, r Result, at time.Time) LedgerLine {
	k := LedgerSkip
	if r.tried {
		k = LedgerTry
	}
	l := LedgerLine{V: LedgerV, K: k, At: at.UnixMilli(), Kind: kind.String(), Trig: trigger, RK: rk, Scope: lineScope(project), Out: r.Outcome,
		Skip: string(r.Skip), Load: r.Load, Code: r.Code, Why: r.Reason, Status: r.Status, Git: r.GitExecs}
	if r.mix.n > 0 {
		l.Mix, l.MixFrom, l.MixTo = r.mix.n, r.mix.from.UnixMilli(), r.mix.to.UnixMilli()
	}
	return l
}

// SkipLine 은 Once 밖에서 끝난 건너뜀(미리 보기 · 훅 예약 · agent 대상 재판정)의 줄이다(대상을 모르면 project 는 빈 글). 순수 함수다.
func SkipLine(kind Kind, trigger, rk, project string, s Skip, at time.Time) LedgerLine {
	return LedgerLine{V: LedgerV, K: LedgerSkip, At: at.UnixMilli(), Kind: kind.String(), Trig: trigger, RK: rk, Scope: lineScope(project),
		Out: ResSkipped, Skip: string(s)}
}

// SendLine 은 agent 올림 하나의 줄이다(활동 여부 · 고를 수 있게 된 뒤 올림까지 대기). 음수 대기는 0 으로 접지 않는다 - 읽는 쪽이 못 쓸
// 줄로 세어 판정 불가로 보낸다(정상 경로에서는 나오지 않는 결함이다). 순수 함수다.
func SendLine(trigger, rk, project string, active bool, wait time.Duration, at time.Time) LedgerLine {
	return LedgerLine{V: LedgerV, K: LedgerSend, At: at.UnixMilli(), Kind: KindAgent.String(), Trig: trigger, RK: rk, Scope: lineScope(project),
		Active: active, WaitMS: wait.Milliseconds()}
}

// CPULine 은 agent 의 CPU 표본 하나다(직전 표본 뒤의 차분). 음수 차분도 그대로 싣는다(SendLine 과 같은 까닭). 순수 함수다.
func CPULine(user, sys, up, wall time.Duration, pid int, build string, at time.Time) LedgerLine {
	return LedgerLine{V: LedgerV, K: LedgerCPU, At: at.UnixMilli(), UserMS: user.Milliseconds(), SysMS: sys.Milliseconds(),
		UpMS: up.Milliseconds(), WallMS: wall.Milliseconds(), PID: pid, Build: build}
}

// BootLine 은 agent 관측 시작의 줄이다. 순수 함수다.
func BootLine(pid int, build string, at time.Time) LedgerLine {
	return LedgerLine{V: LedgerV, K: LedgerBoot, At: at.UnixMilli(), PID: pid, Build: build}
}

// encodeLedger 는 줄 하나의 바이트다(줄바꿈 포함). 글 칸은 닫힌 코드로 접고, 저장소 열쇠는 장부 꼴(앞 16 hex)로 자른다. 순수 함수다.
func encodeLedger(l LedgerLine) []byte {
	for _, p := range []*string{&l.K, &l.Kind, &l.Trig, &l.RK, &l.Scope, &l.Out, &l.Skip, &l.Load, &l.Code, &l.Why, &l.Build} {
		*p = ledgerCode(*p)
	}
	l.RK = LedgerRK(l.RK)
	return append(marshal(l), '\n')
}

// capLine 은 하루 상한 줄이다: 남은 몫 room 을 채워(못 채우면 넘겨) 파일이 ledgerCapAt 에 닿게 한다. room 은 보통 줄 하나보다 작아
// 줄 상한 안이다. 순수 함수다.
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

// ── 쓰기 ─────────────────────────────────────────────────────────────────────────────────────────────────────────

// ledgerLost 는 이 프로세스가 목적지 장부마다 잃은 줄 수다(쓰기 실패 · 막지 않는 쓰기의 대기열 넘침). 그 목적지에 다음으로 붙는 줄의
// lost 칸에 실려 장부로 간다 - 장부 파일 체계가 멎어 못 쓴 몫이 조용히 0 이 되지 않게.
var ledgerLost = struct {
	sync.Mutex
	n map[string]int64
}{n: map[string]int64{}}

func lostKey(root, destKey string) string { return root + "\x00" + destKey }

func noteLedgerLost(root, destKey string, n int64) {
	if n <= 0 {
		return
	}
	ledgerLost.Lock()
	ledgerLost.n[lostKey(root, destKey)] += n
	ledgerLost.Unlock()
}

func takeLedgerLost(root, destKey string) int64 {
	ledgerLost.Lock()
	defer ledgerLost.Unlock()
	k := lostKey(root, destKey)
	n := ledgerLost.n[k]
	delete(ledgerLost.n, k)
	return n
}

// ledgerBeforeWrite 는 시험의 끼움 자리다(운영은 nil): 크기를 잰 뒤 쓰기 직전 - 같은 남은 크기를 본 동시 작성자를 흉내 낸다.
var ledgerBeforeWrite func(path string)

// AppendLedger 는 장부의 유일한 쓰기다: 그날 파일에 줄 하나를 O_APPEND 한 번으로 붙인다. 앞서 잃은 줄 수를 lost 칸에 싣고, 못 쓰면 이
// 줄까지 잃은 것으로 센다. 그날 파일이 처음이면 보관 밖 파일을 지운다. 하루 상한(cap 자리)에 닿을 줄이면 cap 줄 하나로 바꾸고, 이미
// 닿았으면 아무것도 안 쓴다(그 뒤는 빈틈).
func AppendLedger(root, destKey string, l LedgerLine) error {
	l.Lost += takeLedgerLost(root, destKey)
	err := appendLedger(root, destKey, l, time.Now())
	if err != nil {
		noteLedgerLost(root, destKey, l.Lost+1)
	}
	return err
}

// appendLedger 는 AppendLedger 의 몸통이다. now 는 실제 지금이다 - 보관(prune)은 줄 시각과 실제 지금 가운데 이른 쪽으로 잰다(벽시계가
// 앞으로 크게 튄 줄 하나가 진짜 장부 파일을 지우지 않게).
func appendLedger(root, destKey string, l LedgerLine, now time.Time) error {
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
		pruneLedger(dir, minTime(at, now))
	case err != nil:
		return err
	case !fi.Mode().IsRegular():
		return errors.New("장부 파일이 일반 파일이 아니다")
	default:
		size = fi.Size()
	}
	if size >= ledgerCapAt {
		return nil // 그날은 상한에 닿았다 - cap 줄은 경계를 넘긴 쓰기가 남겼다
	}
	capped := size+int64(len(b)) >= ledgerCapAt
	if capped {
		b = capLine(at, ledgerCapAt-size)
	}
	if ledgerBeforeWrite != nil {
		ledgerBeforeWrite(name)
	}
	f, err := os.OpenFile(name, os.O_WRONLY|os.O_APPEND|os.O_CREATE, 0o600)
	if err != nil {
		return err
	}
	_, werr := f.Write(b)
	// 쓰기 뒤 크기: 같은 남은 크기를 본 동시 작성자들이 함께 경계를 넘었으면(각자는 안 넘는다고 봤다) 넘긴 쪽이 cap 줄을 더한다 - 상한에
	// 닿은 날에는 cap 줄이 반드시 남는다(둘 이상 남아도 읽는 쪽은 같다).
	if fi, serr := f.Stat(); werr == nil && !capped && serr == nil && fi.Size() >= ledgerCapAt {
		_, werr = f.Write(capLine(at, 0))
	}
	if cerr := f.Close(); werr == nil {
		werr = cerr
	}
	return werr
}

func minTime(a, b time.Time) time.Time {
	if b.Before(a) {
		return b
	}
	return a
}

// LedgerWriter 는 막지 않는 장부 쓰기다(설계 「관측 그림자」 8절 - 훅 반환 · agent 기동 · 맥박이 장부 파일 체계를 기다리지 않게): Put 은
// 기다리지 않고 유한 대기열에 넣고(차 있으면 그 줄을 잃은 것으로 센다 - 다음 줄의 lost), 고루틴 하나가 차례로 쓴다. Close 는 남은 줄을
// d 까지만 기다린다 - 멎은 파일 체계면 두고 간다(그 고루틴은 쓰기가 풀리면 남은 줄을 마저 쓰고 끝난다).
type LedgerWriter struct {
	root, destKey string
	write         func(root, destKey string, l LedgerLine) error
	q             chan LedgerLine
	done          chan struct{}
	mu            sync.Mutex
	closed        bool
}

// NewLedgerWriter 는 목적지 destKey 의 막지 않는 쓰기다. write 가 nil 이면 AppendLedger(시험은 멎는 writer 를 넣는다).
func NewLedgerWriter(root, destKey string, write func(root, destKey string, l LedgerLine) error) *LedgerWriter {
	if write == nil {
		write = AppendLedger
	}
	w := &LedgerWriter{root: root, destKey: destKey, write: write, q: make(chan LedgerLine, ledgerQueueMax), done: make(chan struct{})}
	go func() {
		defer close(w.done)
		for l := range w.q {
			_ = w.write(w.root, w.destKey, l) // 실패는 AppendLedger 가 잃은 줄로 센다
		}
	}()
	return w
}

// Put 은 줄 하나를 기다리지 않고 맡긴다(nil 이면 아무것도 안 한다 - 목적지가 없는 agent).
func (w *LedgerWriter) Put(l LedgerLine) {
	if w == nil {
		return
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	if !w.closed {
		select {
		case w.q <- l:
			return
		default:
		}
	}
	noteLedgerLost(w.root, w.destKey, 1)
}

// Close 는 더 받지 않고, 맡은 줄을 다 쓰기를 d 까지 기다린다(다 썼으면 참 - nil 이면 참).
func (w *LedgerWriter) Close(d time.Duration) bool {
	if w == nil {
		return true
	}
	w.mu.Lock()
	if !w.closed {
		w.closed = true
		close(w.q)
	}
	w.mu.Unlock()
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-w.done:
		return true
	case <-t.C:
		return false
	}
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

// pruneLedger 는 보관 밖(오늘 + 지난 ledgerKeepFiles-1 일 앞)의 장부 파일을 지운다(장부 꼴 이름만).
func pruneLedger(dir string, now time.Time) {
	ents, err := os.ReadDir(dir)
	if err != nil {
		return
	}
	cut := now.UTC().Truncate(24*time.Hour).AddDate(0, 0, -(ledgerKeepFiles - 1))
	for _, e := range ents {
		if d, ok := ledgerFileDay(e.Name()); ok && d.Before(cut) && e.Type().IsRegular() {
			_ = os.Remove(filepath.Join(dir, e.Name()))
		}
	}
}

// ── 옛 판 섞임의 증거(옆 파일) ────────────────────────────────────────────────────────────────────────────────────

// ledgerMix 는 잠금 안에서 찾은, 장부를 모르는 판이 남긴 상태 기록이다(수 · 시각 범위).
type ledgerMix struct {
	n        int64
	from, to time.Time
}

func ledgeredPath(root string, t Target) string {
	return filepath.Join(destDir(root, t.DestKey), projKey(t.Project)+ledgeredSuffix)
}

// readLedgered 는 옆 파일의 시각이다(없음 · 깨짐이면 영값 - 상태의 모든 기록이 장부 밖으로 보인다).
func readLedgered(root string, t Target) time.Time {
	raw, err := os.ReadFile(ledgeredPath(root, t))
	if err != nil {
		return time.Time{}
	}
	var ms int64
	if _, err := fmt.Sscanf(strings.TrimSpace(string(raw)), "%d", &ms); err != nil {
		return time.Time{}
	}
	return time.UnixMilli(ms)
}

// unledgeredSince 는 상태 rs 의 기록(최근 시도 · 마지막 건너뜀) 가운데 since 보다 뒤인 것 - 이 판이 장부에 남긴 마지막 기록 뒤에 다른
// 누가(장부를 모르는 옛 판) 남긴 것이다. 순수 함수다. 최근 10건이 모두 옛 판 기록이어도 「since 보다 뒤」라 잡힌다. 견주기는 밀리초다 -
// 옆 파일은 밀리초로 적히고 상태 기록은 나노초까지라, 이 판이 같은 순간에 남긴 기록이 밀리초 아래 몫 때문에 섞임으로 잡히면 안 된다.
func unledgeredSince(rs RepoState, since time.Time) ledgerMix {
	var m ledgerMix
	cut := since.UnixMilli()
	note := func(at time.Time) {
		if at.UnixMilli() <= cut {
			return
		}
		if m.n == 0 || at.Before(m.from) {
			m.from = at
		}
		if m.n == 0 || at.After(m.to) {
			m.to = at
		}
		m.n++
	}
	for _, r := range rs.History {
		note(r.At)
	}
	if rs.LastSkip != nil {
		note(rs.LastSkip.At)
	}
	return m
}

// ── 읽기 · 요약 ──────────────────────────────────────────────────────────────────────────────────────────────────

// LedgerScopeSum 은 범위 하나(ops · lab)의 대상별 요약이다.
type LedgerScopeSum struct {
	Sends    int64   `json:"sends"`
	WaitN    int64   `json:"wait_n"` // send(active)
	WaitP95S float64 `json:"wait_p95_s"`

	Sync       map[string]int64 `json:"sync"` // 요청 전 관측의 결과별(올림 = 적재 결과, 그 밖은 사유 코드)
	SyncN      int64            `json:"sync_n"`
	SyncMissed int64            `json:"sync_missed"`
	SyncFresh  int64            `json:"sync_fresh"` // 신선함 건너뜀(보고 전용 - 「신선함 뺀 빠짐 비율」의 분모에서 뺀다)

	SeqChecked int64 `json:"seq_checked"` // 서버가 순번을 실제로 잰 답(D4 분모)
	StaleSeq   int64 `json:"stale_seq"`
	SeqReused  int64 `json:"seq_reused"`
	SeqOther   int64 `json:"seq_other"`   // 순번 판정 없는 답(401 · 403 · 429 · 503 · 일반 409 …) - 분모 밖, 보고만
	SeqUnknown int64 `json:"seq_unknown"` // 결과 모름(답을 잃었거나 못 풂) - 분모 밖, 보고만

	waits []float64
}

// LedgerSum 은 장부 요약이다(fd observe --tally). 판정은 Rows(judge.DeviceCriteria), 전체 판정은 기본값 근거 줄만(judge.DeviceOverall).
type LedgerSum struct {
	From       string `json:"from"`
	To         string `json:"to"`
	WindowS    int64  `json:"window_s"`
	CoverageS  int64  `json:"coverage_s"`
	Lines      int64  `json:"lines"`
	ReadFailed int64  `json:"read_failed"`
	Bad        int64  `json:"bad"`
	Foreign    int64  `json:"foreign"`
	Unledgered int64  `json:"unledgered"`
	Mixed      int64  `json:"mixed"`
	Caps       int64  `json:"caps"`
	Lost       int64  `json:"lost"`
	Boots      int64  `json:"boots"`

	Tries map[string]int64 `json:"tries"` // 계기별 시도
	Skips map[string]int64 `json:"skips"` // 사유별 건너뜀(모든 계기)

	GitTotal   int64 `json:"git_total"`
	GitMinutes int64 `json:"git_minutes"` // git 이 돈 분
	GitP95     int64 `json:"git_p95"`
	GitMax     int64 `json:"git_max"`
	GitHot     int64 `json:"git_hot"` // DeviceGitHot 을 넘는 분

	Sends int64 `json:"sends"`

	CPULines int64 `json:"cpu_lines"` // 덮음 · CPU 평균에 든 표본
	CPUGaps  int64 `json:"cpu_gaps"`  // 긴 구간(잠듦 · 멈춤 · 시계 뜀)이라 둘 다에서 뺀 표본
	CPUMS    int64 `json:"cpu_ms"`
	CPUUpMS  int64 `json:"cpu_up_ms"`

	Scopes map[string]*LedgerScopeSum `json:"scopes"` // ops · lab

	Rows    []judge.ShadowRow `json:"rows"`
	Verdict string            `json:"verdict"`
	Why     string            `json:"why,omitempty"`
}

// SkipUnconfirmed 는 장부 전용 사유다(Once 의 사유가 아니다): 요청 전 관측이 대상을 정하기 전에 기한 · 유예가 끝났다(재료 읽기가 멎었다).
// 대상인지 모르지만 D3 에는 빠짐으로 센다 - 모르는 몫을 통과 쪽으로 접지 않는다(요청 전 관측의 결과별 수에 따로 보인다).
const SkipUnconfirmed Skip = "deadline_unconfirmed"

// syncMissed 는 요청 전 관측이 예산 · 잠금 · busy · 기한으로 빠진 줄인가다(D3 의 분자). 순수 함수다.
func syncMissed(l LedgerLine) bool {
	switch Skip(l.Skip) {
	case SkipBusy, SkipBudget, SkipGitBudget, SkipNoLock, SkipDeadline, SkipUnconfirmed:
		return true
	}
	return l.Out == ResLocal && l.Why == "lock_failed"
}

// seqResult 는 try 줄의 순번 판정이다(D4). 순수 함수다.
//
//	checked  서버가 순번을 실제로 잰 답 - 200 적재 결과(accepted · unchanged · stale_seq) · 409 obs_seq_reused
//	conflict 그 가운데 stale_seq · obs_seq_reused
//	unknown  결과 모름(보낸 뒤 답을 잃었거나 못 풂)
//
// 그 밖의 서버 답(401 · 403 · 429 · 503 · 코드 없는 409 …)은 순번을 재지 않은 답이다 - 분모에도 충돌에도 안 든다.
func seqResult(l LedgerLine) (checked, conflict, unknown bool) {
	switch {
	case l.Out == OutLoaded:
		return true, l.Load == LoadStale, false
	case l.Out == OutSeqReused && l.Code == CodeSeqReused:
		return true, true, false
	case l.Out == OutResultLost:
		return false, false, true
	}
	return false, false, false
}

type ledgerSpan struct{ from, to int64 }

// LedgerAgg 는 장부 요약의 누적기다. 순수하다(I/O 없음 - ReadLedger 가 줄을 넣는다). 상태 기록(Expect)을 줄보다 먼저 넣는다.
type LedgerAgg struct {
	from, to int64 // unix ms, [from, to)
	sum      LedgerSum
	minutes  map[int64]int64
	spans    []ledgerSpan
	expect   map[string]bool // 상태 기록 열쇠(k · 저장소 · at) → 장부 줄을 봤나
}

// NewLedgerAgg 는 창 [from, to) 의 누적기다.
func NewLedgerAgg(from, to time.Time) *LedgerAgg {
	a := &LedgerAgg{from: from.UnixMilli(), to: to.UnixMilli(), minutes: map[int64]int64{}, expect: map[string]bool{},
		sum: LedgerSum{From: from.UTC().Format(time.RFC3339), To: to.UTC().Format(time.RFC3339), Tries: map[string]int64{},
			Skips: map[string]int64{}, Scopes: map[string]*LedgerScopeSum{}}}
	for _, sc := range judge.DeviceScopes {
		a.sum.Scopes[sc] = &LedgerScopeSum{Sync: map[string]int64{}}
	}
	return a
}

// expectKey 는 상태 기록 대조의 열쇠다 - 저장소(rk)까지 넣는다(다른 저장소의 같은 밀리초 줄이 장부에 없는 기록을 가리지 않게).
func expectKey(k, rk string, atMS int64) string {
	return k + "@" + rk + "@" + time.UnixMilli(atMS).UTC().Format(time.RFC3339Nano)
}

// Expect 는 상태 파일에 남은 기록 하나(시도면 tried, 저장소 열쇠 rk)다 - 창 안이고 창 끝 DeviceLedgerSettle 앞이면 같은 저장소 · 같은
// 시각의 장부 줄이 있어야 한다. 없으면 옛 판(장부를 모르는 판)이 낸 관측이거나 장부 쓰기가 실패한 것이다(측정 불가).
func (a *LedgerAgg) Expect(rk string, at time.Time, tried bool) {
	ms := at.UnixMilli()
	if ms < a.from || ms >= a.to-judge.DeviceLedgerSettle.Milliseconds() {
		return
	}
	k := LedgerSkip
	if tried {
		k = LedgerTry
	}
	if _, ok := a.expect[expectKey(k, rk, ms)]; !ok {
		a.expect[expectKey(k, rk, ms)] = false
	}
}

// Fail 은 장부 · 상태 파일 하나를 못 읽은 것이다(모든 줄이 판정 불가 - 읽은 몫만으로 판정하지 않는다).
func (a *LedgerAgg) Fail() { a.sum.ReadFailed++ }

// Add 는 장부 줄 하나를 넣는다(줄바꿈 없이).
func (a *LedgerAgg) Add(raw []byte) {
	var l LedgerLine
	if err := json.Unmarshal(raw, &l); err != nil || l.K == "" {
		a.sum.Bad++
		return
	}
	if l.V == LedgerV && l.Mix > 0 && l.MixTo >= a.from && l.MixFrom < a.to { // 장부를 모르는 판의 기록이 창에 걸친다(줄 시각과 무관)
		a.sum.Mixed += l.Mix
	}
	if l.At < a.from || l.At >= a.to {
		if l.V == LedgerV && l.K == LedgerCPU { // 창 끝 뒤 표본의 구간이 창 안으로 걸치는 몫
			a.cpu(l, false)
		}
		return
	}
	a.sum.Lines++
	if l.V != LedgerV {
		a.sum.Foreign++
		return
	}
	a.sum.Lost += max(0, l.Lost)
	sc := a.sum.Scopes[l.Scope]
	switch l.K {
	case LedgerTry, LedgerSkip:
		sync := l.Kind == KindSync.String()
		if (l.K == LedgerTry || sync) && sc == nil { // 시도 · 요청 전 줄은 대상이 있다 - 범위가 없으면 꼴이 틀린 줄이다
			a.sum.Bad++
			return
		}
		if _, ok := a.expect[expectKey(l.K, l.RK, l.At)]; ok {
			a.expect[expectKey(l.K, l.RK, l.At)] = true
		}
		if l.K == LedgerTry {
			a.sum.Tries[l.Kind]++
			if l.Git > 0 {
				a.minutes[l.At/60_000] += l.Git
				a.sum.GitTotal += l.Git
			}
			switch checked, conflict, unknown := seqResult(l); {
			case checked:
				sc.SeqChecked++
				if conflict && l.Load == LoadStale {
					sc.StaleSeq++
				} else if conflict {
					sc.SeqReused++
				}
			case unknown:
				sc.SeqUnknown++
			case l.Status != 0:
				sc.SeqOther++
			}
		} else {
			a.sum.Skips[l.Skip]++
		}
		if sync {
			sc.SyncN++
			res := l.Skip
			switch {
			case res == "" && l.Load != "":
				res = l.Load
			case res == "":
				res = l.Out
			}
			sc.Sync[res]++
			if syncMissed(l) {
				sc.SyncMissed++
			}
			if Skip(l.Skip) == SkipFresh {
				sc.SyncFresh++
			}
		}
	case LedgerSend:
		if sc == nil || l.WaitMS < 0 { // 올림은 대상이 있고, 대기는 음수일 수 없다(기준점 결함)
			a.sum.Bad++
			return
		}
		a.sum.Sends++
		sc.Sends++
		if l.Active {
			sc.waits = append(sc.waits, float64(l.WaitMS)/1000)
		}
	case LedgerCPU:
		if l.UserMS < 0 || l.SysMS < 0 { // CPU 차분은 음수일 수 없다(차분 부호 · 기준점 결함)
			a.sum.Bad++
			return
		}
		a.cpu(l, true)
	case LedgerBoot:
		a.sum.Boots++
	case LedgerCap:
		a.sum.Caps++
	default:
		a.sum.Foreign++
	}
}

// cpu 는 cpu 표본 하나를 넣는다: 벽 · 단조 경과가 둘 다 0 이상 DeviceCPUGapMax 이하인 표본만 덮음과 CPU 평균에 **함께** 든다(같은 유효
// 구간 집합 - 잠듦 · 멈춤 · 시계 뜀의 긴 구간이 덮음에서 빠지면서 CPU 평균의 분모만 늘려 평균을 묽히지 않게). inWindow 가 거짓이면(창 끝
// 뒤 표본) 창 안으로 걸치는 덮음 몫만 더한다.
func (a *LedgerAgg) cpu(l LedgerLine, inWindow bool) {
	gap := judge.DeviceCPUGapMax.Milliseconds()
	if l.UpMS < 0 || l.WallMS < 0 || l.UpMS > gap || l.WallMS > gap {
		if inWindow {
			a.sum.CPUGaps++
		}
		return
	}
	a.spans = append(a.spans, ledgerSpan{max(a.from, l.At-l.UpMS), min(a.to, l.At)})
	if inWindow {
		a.sum.CPULines++
		a.sum.CPUMS += l.UserMS + l.SysMS
		a.sum.CPUUpMS += l.UpMS
	}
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
	in := judge.DeviceIn{CoverageS: s.CoverageS, ReadFailed: s.ReadFailed, Bad: s.Bad, Foreign: s.Foreign, Unledgered: s.Unledgered,
		Mixed: s.Mixed, Caps: s.Caps, Lost: s.Lost, GitMinutes: s.GitMinutes, GitP95: s.GitP95, CPULines: s.CPULines, CPUMS: s.CPUMS,
		CPUUpMS: s.CPUUpMS, Scopes: map[string]judge.DeviceScopeIn{}}
	s.Scopes = map[string]*LedgerScopeSum{}
	for name, sc := range a.sum.Scopes {
		c := *sc
		c.Sync = maps.Clone(sc.Sync)
		c.WaitN = int64(len(sc.waits))
		c.WaitP95S = nearestRank(slices.Clone(sc.waits), judge.DeviceQuantile)
		c.waits = nil
		s.Scopes[name] = &c
		in.Scopes[name] = judge.DeviceScopeIn{WaitN: c.WaitN, WaitP95S: c.WaitP95S, SyncN: c.SyncN, SyncMissed: c.SyncMissed,
			SeqChecked: c.SeqChecked, SeqConflict: c.StaleSeq + c.SeqReused}
	}
	s.Rows = judge.DeviceCriteria(in)
	s.Verdict, s.Why = judge.DeviceOverall(s.Rows)
	return s
}

// readStateFile 은 상태 파일 하나를 푼다 - 있는데 못 읽거나 · 못 풀거나 · 꼴 판이 다르면 오류다(조용히 건너뛰지 않는다).
func readStateFile(path string) (RepoState, error) {
	var rs RepoState
	fi, err := os.Lstat(path)
	switch {
	case err != nil:
		return rs, err
	case !fi.Mode().IsRegular():
		return rs, errors.New("상태 파일이 일반 파일이 아니다")
	case fi.Size() > stateBytesMax:
		return rs, errors.New("상태 파일이 상한을 넘었다")
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		return rs, err
	}
	if err := json.Unmarshal(raw, &rs); err != nil {
		return rs, err
	}
	if rs.Schema != stateSchema {
		return rs, errors.New("상태 파일의 꼴 판이 다르다")
	}
	return rs, nil
}

// ReadLedger 는 목적지 destKey 의 장부와 상태 기록을 a 에 넣는다. 읽기만 한다 - 디렉토리 · 파일 · 잠금을 만들지 않는다. 장부 디렉토리가
// 없으면 아무 줄도 없다(측정 불가로 보인다). 못 읽은 파일(권한 · I/O · 해석 실패)은 a 에 적고(Fail - 모든 줄이 판정 불가) 나머지를 계속
// 읽는다 - 첫 오류를 낸다.
func ReadLedger(root, destKey string, a *LedgerAgg) error {
	var first error
	fail := func(err error) {
		a.Fail()
		if first == nil {
			first = err
		}
	}
	dir := destDir(root, destKey)
	ents, err := os.ReadDir(dir)
	switch {
	case errors.Is(err, fs.ErrNotExist):
		return nil
	case err != nil:
		fail(err)
	}
	for _, e := range ents {
		if !strings.HasSuffix(e.Name(), stateSuffix) {
			continue
		}
		rs, err := readStateFile(filepath.Join(dir, e.Name()))
		if err != nil {
			fail(err)
			continue
		}
		rk := LedgerRepoKey(rs.CommonDir)
		for _, r := range rs.History {
			a.Expect(rk, r.At, true)
		}
		if rs.LastSkip != nil {
			a.Expect(rk, rs.LastSkip.At, false)
		}
	}
	lents, err := os.ReadDir(filepath.Join(dir, ledgerDirName))
	switch {
	case errors.Is(err, fs.ErrNotExist):
		return first
	case err != nil:
		fail(err)
		return first
	}
	// 가장 새 날 파일은 지금 붙는 중일 수 있다 - 줄바꿈 없는 꼬리는 「쓰는 중」으로 건너뛴다.
	newest := ""
	for _, e := range lents {
		if _, ok := ledgerFileDay(e.Name()); ok && e.Name() > newest {
			newest = e.Name()
		}
	}
	// 창 첫날부터, 창 끝 뒤 표본(그 표본의 구간이 창 끝 앞을 덮는다)이 있을 수 있는 날까지.
	firstDay := time.UnixMilli(a.from).UTC().Truncate(24 * time.Hour)
	last := time.UnixMilli(a.to).Add(judge.DeviceCPUGapMax)
	for _, e := range lents {
		d, ok := ledgerFileDay(e.Name())
		if !ok || d.Before(firstDay) || d.After(last) {
			continue
		}
		if !e.Type().IsRegular() {
			fail(errors.New("장부 파일이 일반 파일이 아니다"))
			continue
		}
		if err := readLedgerFile(filepath.Join(dir, ledgerDirName, e.Name()), a, e.Name() == newest); err != nil {
			fail(err)
		}
	}
	return first
}

// readLedgerFile 은 날 파일 하나를 읽는다. 줄 상한의 네 배를 넘는 줄은 못 읽은 줄이고, 그 파일이 cap 자리에 닿았으면 cap 줄이 없어도
// 상한에 걸린 날로 센다. writing 이면(가장 새 파일) 줄바꿈 없는 꼬리를 건너뛴다.
func readLedgerFile(path string, a *LedgerAgg, writing bool) error {
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	defer f.Close()
	fi, err := f.Stat()
	if err != nil {
		return err
	}
	capsBefore := a.sum.Caps
	r := bufio.NewReaderSize(f, 4*ledgerLineMax)
	long := false
	for {
		line, err := r.ReadSlice('\n')
		switch {
		case errors.Is(err, bufio.ErrBufferFull):
			long = true
			continue
		case err == nil && long:
			a.sum.Bad++
			long = false
		case err == nil:
			if b := line[:len(line)-1]; len(b) > 0 {
				a.Add(b)
			}
		case errors.Is(err, io.EOF):
			switch {
			case long:
				a.sum.Bad++
			case len(line) > 0 && !writing:
				a.Add(line)
			}
			if fi.Size() >= ledgerCapAt && a.sum.Caps == capsBefore {
				a.sum.Caps++
			}
			return nil
		default:
			return err
		}
	}
}
