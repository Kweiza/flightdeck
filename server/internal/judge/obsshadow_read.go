package judge

import (
	"encoding/json"
	"fmt"
	"math"
	"slices"
	"strconv"
	"strings"
	"time"
)

// 관측 그림자 읽기(설계 「관측 그림자」 - 읽는 도구): 원장의 obs.shadow.tally 배치 줄을 합산하고 기준(S1~S8 · 공통 C)을 판정하는 순수 함수가
// 모두 여기 한 자리에 있다. 서버(GET /api/v1/observations/shadow)가 이것으로 합산 · 판정하고, fd doctor --observations 는 그 결과를 표로만
// 그린다 - 판정을 클라이언트에서 다시 하지 않는다.
//
// ★ 판정 불가(undecided)는 통과도 미달도 아니다. 0/0 · 최솟값 미달 · 예정 ≠ 합 · 제외 > 5% · 덮음 모자람 · 줄 상한 넘침(truncated) ·
// 해석 못 한 줄은 모두 판정 불가로 간다. 「측정 못 함」을 「0 건」으로 접지 않는다.

// 읽기 상한과 기준 숫자. 기준은 이 한 자리다(설계 12.1 표).
const (
	ShadowReadVersion     = 1      // 응답 꼴의 판
	ShadowReadDaysMax     = 14     // 창 상한(일)
	ShadowReadDaysDefault = 7      // 창 기본(일)
	ShadowReadLinesMax    = 20_000 // 읽는 배치 줄 상한 - 넘으면 truncated(모든 줄 판정 불가)
	ShadowReadRecentMax   = 20     // 응답에 싣는 최근 obs.disagree 수

	ShadowStateRateMin    = 0.995 // S1 상태 축 일치율
	ShadowStateMinN       = 1000  // S1 비교 최솟값(head · 브랜치)
	ShadowStateMinNSmall  = 500   // S1 비교 최솟값(워크트리 집합 · 기본 로컬 끝 - 관측 하나 단위)
	ShadowUncRateMin      = 0.99  // S2 미커밋(마운트 해상도) 일치율
	ShadowUncMinN         = 1000  // S2 비교 최솟값
	ShadowPreciseRateMin  = 0.99  // S2 정밀 표본 일치율
	ShadowPreciseMinN     = 200   // S2 정밀 표본 비교 최솟값
	ShadowPureMinN        = 1000  // S3 순수 축(fork · changed · ahead) 물은 수 최솟값
	ShadowDeltaRateMin    = 0.995 // S3 changed_delta 일치율
	ShadowDeltaMinN       = 1000  // S3 changed_delta 비교 최솟값
	ShadowPickMinN        = 20    // S4 비교 가능한 마운트 양성 최솟값
	ShadowAgedRateMax     = 0.02  // S4b aged 율 상한
	ShadowOtherUnknownMax = 0.10  // S5 other 기기 몫 미확인 상한
	ShadowOtherMinN       = 300   // S5 · S6 기기 몫 최솟값
	ShadowOtherAgeP95Max  = 30.0  // S6 other active 관측 나이 p95 상한(초)
	ShadowLoadAgeP95Max   = 5.0   // S7 수신 나이 p95 상한(초)
	ShadowLoadMinN        = 1000  // S7 표본 최솟값(역할마다)
	ShadowLockP95Max      = 0.2   // S8 전역 잠금 대기 p95 상한(초 - BEGIN 왕복이 섞인 위 경계)
	ShadowExcludedMax     = 0.05  // C: 축마다 (실패 + 미실행 + 유실) / 예정 상한
	ShadowPickExcludedMax = 0.01  // C: superseded / 그 줄이 쓰는 기기 몫 상한
	ShadowQuantile        = 0.95
)

// CoverageMinS 는 덮음 하한이다(12.1 C · D1 · D4 · D5): 서버 그림자 배치와 기기 장부가 같은 규칙 하나를 쓴다 - 창 길이와 무관한 절대 6일.
// 창 비율로 두면 맥이 자는 운영(하루 16시간 덮음)에서 어느 창 길이로도 판정이 안 난다. 7일 창이 모자라면 창을 넓혀(최대 14일) 6일을
// 채운다. 첫 시간 확인(--days 1)은 덮음 미달로 판정 불가다 - 그 확인은 판정 줄이 아니라 줄이 쌓이고 빈틈 · 섞임이 없는지를 본다.
const CoverageMinS int64 = 6 * 24 * 3600

// Covered 는 덮음이 하한을 채웠는가다.
func Covered(coverageS int64) bool { return coverageS >= CoverageMinS }

// 판정 값.
const (
	VerdictPass      = "pass"
	VerdictFail      = "fail"
	VerdictUndecided = "undecided"
	VerdictNA        = "n/a"
)

// 판정 까닭 코드(닫힌 목록 - doctor 가 낱말로 옮긴다).
const (
	CritScope        = "scope"         // 이 범위의 줄이 아니다(n/a)
	CritNoTree       = "no_tree"       // 나무를 물을 서브 프로젝트 정의가 없다(n/a)
	CritTruncated    = "truncated"     // 줄 상한을 넘었다
	CritBadLine      = "bad_line"      // 해석 못 한 줄이 있다
	CritCoverage     = "coverage"      // 덮음이 모자란다
	CritZero         = "zero"          // 분모 0
	CritMin          = "min"           // 최솟값 미달
	CritBalance      = "balance"       // 예정 = 결말 + 유실이 안 맞는다(결말이 예정보다 많다)
	CritExcluded     = "excluded"      // 제외(실패 + 미실행 + 유실) 비율이 상한을 넘었다
	CritPickExcluded = "pick_excluded" // 그 줄이 쓰는 기기 몫의 superseded 비율이 상한을 넘었다
	CritOverBuckets  = "over_buckets"  // 분위수가 히스토그램 마지막 칸 밖이다
	CritBelow        = "below"         // 기준 미달(fail)
)

// ShadowReadWindow 는 읽기 창이다: days 는 1~ShadowReadDaysMax(0 이면 기본), until 이 영값이면 now. 순수 함수다.
func ShadowReadWindow(days int, until, now time.Time) (from, to time.Time, err error) {
	if days == 0 {
		days = ShadowReadDaysDefault
	}
	if days < 1 || days > ShadowReadDaysMax {
		return time.Time{}, time.Time{}, fmt.Errorf("days 는 1~%d 이다(%d)", ShadowReadDaysMax, days)
	}
	to = until
	if to.IsZero() {
		to = now
	}
	to = to.UTC()
	return to.Add(-time.Duration(days) * 24 * time.Hour), to, nil
}

// ShadowServerSum 은 서버 줄(scope 없음)의 합이다.
type ShadowServerSum struct {
	Locks     map[string]ShadowWait `json:"locks"`
	PoolWaits int64                 `json:"pool_waits"`
	PoolWaitS float64               `json:"pool_wait_s"`
	ObsPut    map[string]int64      `json:"obs_put"`
	AgeAtLoad map[string]ShadowHist `json:"age_at_load"`
	Batches   map[string]int64      `json:"batches"`
	Events    map[string]int64      `json:"events"`
}

// ShadowRow 는 기준 줄 하나의 판정이다. Num/Den 은 그 줄의 분자 · 분모(비율 줄), Value 는 비율 또는 분위수(초), Over 는 분위수가 칸 밖이다.
type ShadowRow struct {
	ID      string  `json:"id"`
	Scope   string  `json:"scope"` // ops · lab · server
	Kind    string  `json:"kind"`  // rate_min(비율 ≥) · rate_max(비율 ≤) · zero(0 건) · p95(초 ≤)
	Num     int64   `json:"num"`
	Den     int64   `json:"den"`
	Value   float64 `json:"value"`
	Over    bool    `json:"over,omitempty"`
	Bound   float64 `json:"bound"`
	MinN    int64   `json:"min_n"`
	Planned int64   `json:"planned,omitempty"`
	Excl    int64   `json:"excluded,omitempty"`
	Verdict string  `json:"verdict"`
	Why     string  `json:"why,omitempty"`
}

// ShadowRecent 는 최근 불일치 하나다(원문 없음 - 지문 · 개수 · 코드뿐).
type ShadowRecent struct {
	At string `json:"at"`
	ShadowDisagree
}

// ShadowSummary 는 GET /api/v1/observations/shadow 의 응답이다.
type ShadowSummary struct {
	V          int              `json:"v"`
	Project    string           `json:"project"`
	Scope      string           `json:"scope"`
	From       string           `json:"from"`
	Until      string           `json:"until"`
	Days       int              `json:"days"`
	WindowS    int64            `json:"window_s"`
	CoverageS  int64            `json:"coverage_s"` // 서버 줄 alive_s 합(맥박이 실제로 뛴 초 - 잠든 · 내려간 시간이 빠진다)
	Enabled    bool             `json:"enabled"`    // 지금 서버의 그림자가 켜졌나(창의 줄과는 별개)
	Lines      int64            `json:"lines"`      // 읽은 줄(중복 · 다른 판 포함)
	Batches    int64            `json:"batches"`    // 합산한 배치(중복 제거 뒤 서버 줄)
	Duplicates int64            `json:"duplicates"` // 같은 (boot, batch, scope) 로 다시 쓰인 줄
	BadLines   int64            `json:"bad_lines"`
	Truncated  bool             `json:"truncated"`
	OtherV     map[string]int64 `json:"other_shadow_v"` // shadow_v 가 다른 줄 수(합산 밖)
	Servers    []string         `json:"servers"`
	MountFPs   []string         `json:"mount_fps"`
	Tally      *ShadowTally     `json:"tally"`
	Server     ShadowServerSum  `json:"server"`
	Rows       []ShadowRow      `json:"rows"`
	Verdict    string           `json:"verdict"`
	Why        string           `json:"why,omitempty"` // 첫 미달 · 판정 불가 줄 id
	Recent     []ShadowRecent   `json:"recent"`
}

// ShadowAgg 는 배치 줄을 하나씩 받아 합산하는 누산기다(흘려 읽기 - 줄 원문을 쥐지 않는다). 순수 상태다.
type ShadowAgg struct {
	project string
	seen    map[string]bool
	sum     ShadowSummary
	servers map[string]bool
	mounts  map[string]bool
}

// NewShadowAgg 는 프로젝트 project 의 누산기다.
func NewShadowAgg(project string) *ShadowAgg {
	return &ShadowAgg{project: project, seen: map[string]bool{}, servers: map[string]bool{}, mounts: map[string]bool{},
		sum: ShadowSummary{V: ShadowReadVersion, Project: project, Scope: ShadowScope(project), OtherV: map[string]int64{},
			Tally: NewShadowTally(), Server: ShadowServerSum{Locks: map[string]ShadowWait{}, ObsPut: map[string]int64{},
				AgeAtLoad: map[string]ShadowHist{}, Batches: map[string]int64{}, Events: map[string]int64{}}}}
}

// shadowLineHead 는 두 줄 꼴(프로젝트 · 서버)의 공통 머리다.
type shadowLineHead struct {
	ShadowV *int   `json:"shadow_v"`
	Boot    string `json:"boot"`
	Batch   *int64 `json:"batch"`
	Scope   string `json:"scope"`
	Server  string `json:"server"`
}

// Add 는 줄 하나를 더한다. rowProject 는 그 줄의 event.project 다(서버 줄은 빈 글). 같은 (boot, batch, scope) 는 한 번만 더한다(결과 모름
// 재시도가 같은 배치를 다시 쓴다). shadow_v 가 다르면 합산 밖에 따로 센다. 해석 못 하면 BadLines 다(모든 줄 판정 불가).
func (a *ShadowAgg) Add(rowProject string, payload []byte) {
	a.sum.Lines++
	var h shadowLineHead
	if err := json.Unmarshal(payload, &h); err != nil || h.ShadowV == nil || h.Batch == nil || h.Boot == "" {
		a.sum.BadLines++
		return
	}
	server := rowProject == ""
	if !server && (rowProject != a.project || h.Scope != ShadowScope(a.project)) {
		a.sum.BadLines++
		return
	}
	if *h.ShadowV != ShadowVersion {
		a.sum.OtherV[strconv.Itoa(*h.ShadowV)]++
		return
	}
	scope := h.Scope
	if server {
		scope = "server"
	}
	key := h.Boot + "\x00" + strconv.FormatInt(*h.Batch, 10) + "\x00" + scope
	if a.seen[key] {
		a.sum.Duplicates++
		return
	}
	if server {
		var l ShadowServerLine
		if err := json.Unmarshal(payload, &l); err != nil {
			a.sum.BadLines++
			return
		}
		a.seen[key] = true
		a.addServer(l)
		return
	}
	var l ShadowTallyLine
	if err := json.Unmarshal(payload, &l); err != nil || l.ShadowTally == nil {
		a.sum.BadLines++
		return
	}
	a.seen[key] = true
	a.sum.Tally.Merge(l.ShadowTally)
	if l.MountFP != "" {
		a.mounts[l.MountFP] = true
	}
	if l.Server != "" {
		a.servers[l.Server] = true
	}
}

func (a *ShadowAgg) addServer(l ShadowServerLine) {
	s := &a.sum.Server
	a.sum.Batches++
	if l.AliveS > 0 {
		a.sum.CoverageS += l.AliveS
	}
	if l.Server != "" {
		a.servers[l.Server] = true
	}
	for sp, w := range l.Locks {
		cur := s.Locks[sp]
		if len(cur.Buckets) < len(w.Buckets) {
			cur.Buckets = append(cur.Buckets, make([]uint64, len(w.Buckets)-len(cur.Buckets))...)
		}
		for i, b := range w.Buckets {
			cur.Buckets[i] += b
		}
		cur.Count += w.Count
		cur.Sum += w.Sum
		cur.NotAcquired += w.NotAcquired
		s.Locks[sp] = cur
	}
	s.PoolWaits += l.PoolWaits
	s.PoolWaitS += l.PoolWaitS
	for k, v := range l.ObsPut {
		s.ObsPut[k] += v
	}
	for r, hh := range l.AgeAtLoad {
		cur := s.AgeAtLoad[r]
		cur.merge(hh)
		s.AgeAtLoad[r] = cur
	}
	for k, v := range l.Batches {
		s.Batches[k] += v
	}
	for k, v := range l.EventsSent {
		s.Events[k] += v
	}
}

// ShadowFinish 는 누산을 닫고 판정한다. lockBounds 는 잠금 대기 칸 상한(store.LockWaitBuckets - judge 는 store 를 모른다).
func (a *ShadowAgg) Finish(from, until time.Time, days int, enabled, truncated bool, lockBounds []float64, recent []ShadowRecent) ShadowSummary {
	s := a.sum
	s.From, s.Until, s.Days = from.UTC().Format(time.RFC3339), until.UTC().Format(time.RFC3339), days
	s.WindowS = int64(until.Sub(from) / time.Second)
	s.Enabled, s.Truncated = enabled, truncated
	s.Servers = sortedKeys(a.servers)
	s.MountFPs = sortedKeys(a.mounts)
	s.Recent = recent
	if s.Recent == nil {
		s.Recent = []ShadowRecent{}
	}
	s.Rows = ShadowCriteria(&s, lockBounds)
	s.Verdict, s.Why = ShadowOverall(s.Rows)
	return s
}

func sortedKeys(m map[string]bool) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	slices.Sort(out)
	return out
}

// ShadowHistUpper 는 칸별(누적 아님) 히스토그램의 q 분위수 위 경계다. count 가 0 이면 ok 거짓, 마지막 칸 밖이면 over 참. 순수 함수다.
func ShadowHistUpper(bounds []float64, buckets []int64, count int64, q float64) (upper float64, over, ok bool) {
	if count <= 0 {
		return 0, false, false
	}
	target := int64(math.Ceil(q * float64(count)))
	var cum int64
	for i, b := range buckets {
		if i >= len(bounds) {
			break
		}
		cum += b
		if cum >= target {
			return bounds[i], false, true
		}
	}
	return math.Inf(1), true, true
}

func u64s(b []uint64) []int64 {
	out := make([]int64, len(b))
	for i, v := range b {
		out[i] = int64(v)
	}
	return out
}

// rowGate 는 모든 줄에 앞서 보는 공통 조건(C)이다: 범위 → 줄 상한 → 해석 못 한 줄 → 덮음. 걸리면 그 판정 · 까닭.
func rowGate(s *ShadowSummary, scope string) (string, string, bool) {
	switch {
	case scope != "server" && scope != s.Scope:
		return VerdictNA, CritScope, true
	case s.Truncated:
		return VerdictUndecided, CritTruncated, true
	case s.BadLines > 0:
		return VerdictUndecided, CritBadLine, true
	case !Covered(s.CoverageS):
		return VerdictUndecided, CritCoverage, true
	}
	return "", "", false
}

// axisGate 는 축 하나의 분모 보존(C)이다: 예정 = 결말 + 유실, 예정 > 0, 제외 ≤ 5%. 걸리면 까닭.
func axisGate(c ShadowAxisCount) (excl int64, why string) {
	lost, ok := c.Balance()
	if !ok {
		return 0, CritBalance
	}
	if c.Planned == 0 {
		return 0, CritZero
	}
	excl = c.FailObs + c.FailMount + lost
	for _, v := range c.NotRun {
		excl += v
	}
	if float64(excl) > ShadowExcludedMax*float64(c.Planned) {
		return excl, CritExcluded
	}
	return excl, ""
}

func (s *ShadowSummary) axis(a string) ShadowAxisCount {
	if s.Tally != nil {
		if c, ok := s.Tally.Pairs[a]; ok && c != nil {
			return *c
		}
	}
	return ShadowAxisCount{}
}

// rateRow 는 「비율 ≥ 기준」 줄이다(축 하나).
func rateRow(s *ShadowSummary, id, scope string, c ShadowAxisCount, bound float64, minN int64) ShadowRow {
	r := ShadowRow{ID: id, Scope: scope, Kind: "rate_min", Num: c.Equal, Den: c.Equal + c.Differ, Bound: bound, MinN: minN, Planned: c.Planned}
	if r.Den > 0 {
		r.Value = float64(r.Num) / float64(r.Den)
	}
	excl, why := axisGate(c)
	r.Excl = excl
	return decide(s, r, why, func() bool { return r.Value >= bound })
}

// decide 는 공통 조건 → 축 조건 → 최솟값 → 기준 순으로 판정을 채운다.
func decide(s *ShadowSummary, r ShadowRow, axisWhy string, pass func() bool) ShadowRow {
	if v, why, hit := rowGate(s, r.Scope); hit {
		r.Verdict, r.Why = v, why
		return r
	}
	switch {
	case axisWhy != "":
		r.Verdict, r.Why = VerdictUndecided, axisWhy
	case r.Den == 0:
		r.Verdict, r.Why = VerdictUndecided, CritZero
	case r.Den < r.MinN:
		r.Verdict, r.Why = VerdictUndecided, CritMin
	case r.Over && r.Kind == "p95":
		r.Verdict, r.Why = VerdictFail, CritOverBuckets
	case pass():
		r.Verdict = VerdictPass
	default:
		r.Verdict, r.Why = VerdictFail, CritBelow
	}
	return r
}

// pickCounts 는 역할 role 의 기기 몫을 시간대 전부 더한 것이다(role 이 비면 역할 전부, phase 가 비지 않으면 그 시간대만).
func pickCounts(t *ShadowTally, role, phase string) ShadowPickCount {
	var out ShadowPickCount
	if t == nil {
		return out
	}
	for k, c := range t.Pick {
		r, p, _ := strings.Cut(k, "/")
		if (role == "" || r == role) && (phase == "" || p == phase) && c != nil {
			out.Merge(*c)
		}
	}
	return out
}

// pickGate 는 pick 줄 하나의 공통 조건(C: superseded / 기기 몫 ≤ 1%)이다. 줄마다 **그 줄이 쓰는 기기 몫**으로 잰다 - S4 는 그 범위의
// 몫 전부, S5 는 other 역할, S6 는 other 의 active 만. 역할을 합치면 마운트 쪽 superseded 가 실험실의 other 줄을, 그 반대가 운영 줄을
// 막는다.
func pickGate(c ShadowPickCount) string {
	if c.Devices > 0 && float64(c.Superseded) > ShadowPickExcludedMax*float64(c.Devices) {
		return CritPickExcluded
	}
	return ""
}

// p95Row 는 「분위수 ≤ 기준(초)」 줄이다.
func p95Row(s *ShadowSummary, id, scope string, bounds []float64, buckets []int64, count int64, bound float64, minN int64, why string) ShadowRow {
	r := ShadowRow{ID: id, Scope: scope, Kind: "p95", Den: count, Bound: bound, MinN: minN}
	if up, over, ok := ShadowHistUpper(bounds, buckets, count, ShadowQuantile); ok {
		r.Over = over
		if !over {
			r.Value = up
		}
	}
	return decide(s, r, why, func() bool { return r.Value <= bound })
}

// ShadowCriteria 는 기준 줄 전부를 판정한다(설계 12.1). 순서가 표의 순서다. 순수 함수다.
func ShadowCriteria(s *ShadowSummary, lockBounds []float64) []ShadowRow {
	t := s.Tally
	if t == nil {
		t = NewShadowTally()
	}
	var rows []ShadowRow
	// S1 상태 축.
	for _, ax := range []struct {
		axis string
		minN int64
	}{{AxisWorktrees, ShadowStateMinNSmall}, {AxisHead, ShadowStateMinN}, {AxisBranch, ShadowStateMinN}, {AxisDefaultTip, ShadowStateMinNSmall}} {
		rows = append(rows, rateRow(s, "S1/"+ax.axis, "ops", s.axis(ax.axis), ShadowStateRateMin, ax.minN))
	}
	// S2 미커밋 두 층.
	rows = append(rows, rateRow(s, "S2/"+AxisUncommitted, "ops", s.axis(AxisUncommitted), ShadowUncRateMin, ShadowUncMinN))
	rows = append(rows, rateRow(s, "S2/precise", "ops", t.Precise, ShadowPreciseRateMin, ShadowPreciseMinN))
	// S3 순수 축: fork · changed · ahead 다름 0(물은 수를 합쳐 최솟값), 나무(정의 0 이면 n/a), changed_delta 비율.
	pure := ShadowRow{ID: "S3/pure", Scope: "ops", Kind: "zero", MinN: ShadowPureMinN}
	var pureWhy string
	for _, a := range []string{AxisFork, AxisChanged, AxisAhead} {
		c := s.axis(a)
		pure.Num += c.Differ
		pure.Den += c.Equal + c.Differ
		pure.Planned += c.Planned
		excl, why := axisGate(c)
		pure.Excl += excl
		if pureWhy == "" {
			pureWhy = why
		}
	}
	rows = append(rows, decide(s, pure, pureWhy, func() bool { return pure.Num == 0 }))
	tree := s.axis(AxisTree)
	tr := ShadowRow{ID: "S3/" + AxisTree, Scope: "ops", Kind: "zero", Num: tree.Differ, Den: tree.Equal + tree.Differ, Planned: tree.Planned}
	if tree.Planned == 0 && tree.Done() == 0 {
		// 줄이 없다는 것은 공통 조건(범위 · 상한 · 덮음)을 지났을 때만 「정의 없음」이다 - 잘린 창에서는 줄이 빠졌을 수 있다.
		if v, why, hit := rowGate(s, tr.Scope); hit {
			tr.Verdict, tr.Why = v, why
		} else {
			tr.Verdict, tr.Why = VerdictNA, CritNoTree
		}
		rows = append(rows, tr)
	} else {
		excl, why := axisGate(tree)
		tr.Excl = excl
		rows = append(rows, decide(s, tr, why, func() bool { return tr.Num == 0 }))
	}
	rows = append(rows, rateRow(s, "S3/"+AxisChangedDelta, "ops", s.axis(AxisChangedDelta), ShadowDeltaRateMin, ShadowDeltaMinN))
	// S4 pick 놓침(분모 = 비교 가능하고 git 몫이 있어야 양성인 마운트 양성 - 발자국만 양성은 footprint_positive 로 따로).
	pw := pickGate(pickCounts(t, "", ""))
	wrong := ShadowRow{ID: "S4a/wrong", Scope: "ops", Kind: "zero", Num: t.Missed[MissWrong], Den: t.MountPositiveComparable, MinN: ShadowPickMinN}
	rows = append(rows, decide(s, wrong, pw, func() bool { return wrong.Num == 0 }))
	aged := ShadowRow{ID: "S4b/aged", Scope: "ops", Kind: "rate_max", Num: t.Missed[MissAged], Den: t.MountPositiveComparable, Bound: ShadowAgedRateMax,
		MinN: ShadowPickMinN}
	if aged.Den > 0 {
		aged.Value = float64(aged.Num) / float64(aged.Den)
	}
	rows = append(rows, decide(s, aged, pw, func() bool { return aged.Value <= ShadowAgedRateMax }))
	// S5 other 기기 몫 미확인(lab). 분모 = 버전이 맞은 몫(superseded 는 C 에서 따로), 분자 = unknown 전부(unseen 포함).
	other := pickCounts(t, "other", "")
	unk := ShadowRow{ID: "S5/other_unknown", Scope: "lab", Kind: "rate_max", Den: other.Devices - other.Superseded,
		Bound: ShadowOtherUnknownMax, MinN: ShadowOtherMinN}
	for _, v := range other.Unknown {
		unk.Num += v
	}
	if unk.Den > 0 {
		unk.Value = float64(unk.Num) / float64(unk.Den)
	}
	rows = append(rows, decide(s, unk, pickGate(other), func() bool { return unk.Value <= ShadowOtherUnknownMax }))
	// S6 other active 관측 나이 p95(lab).
	act := pickCounts(t, "other", "active")
	rows = append(rows, p95Row(s, "S6/other_active_age", "lab", ShadowAgeBuckets, act.Age.Buckets, act.Age.Count, ShadowOtherAgeP95Max,
		ShadowOtherMinN, pickGate(act)))
	// S7 수신 나이 p95 역할별(서버 줄 - 범위 무관).
	for _, role := range []string{"mount", "other"} {
		h := s.Server.AgeAtLoad[role]
		rows = append(rows, p95Row(s, "S7/age_at_load_"+role, "server", ShadowAgeBuckets, h.Buckets, h.Count, ShadowLoadAgeP95Max, ShadowLoadMinN, ""))
	}
	// S8 전역 잠금 대기 p95 · 못 얻음 0(서버 줄, 최솟값은 덮음뿐).
	g := s.Server.Locks["global"]
	rows = append(rows, p95Row(s, "S8/global_lock_p95", "server", lockBounds, u64s(g.Buckets), int64(g.Count), ShadowLockP95Max, 1, ""))
	var notAcq, lockN int64
	for _, w := range s.Server.Locks {
		notAcq += int64(w.NotAcquired)
		lockN += int64(w.Count + w.NotAcquired)
	}
	na := ShadowRow{ID: "S8/not_acquired", Scope: "server", Kind: "zero", Num: notAcq, Den: lockN, MinN: 1}
	rows = append(rows, decide(s, na, "", func() bool { return na.Num == 0 }))
	return rows
}

// ShadowOverall 은 줄 판정을 하나로 접는다: 미달이 하나라도 있으면 fail, 아니면 판정 불가가 있으면 undecided, 아니면 pass(n/a 는 안 본다).
// why 는 첫 미달(없으면 첫 판정 불가) 줄의 id 다.
func ShadowOverall(rows []ShadowRow) (verdict, why string) {
	for _, r := range rows {
		if r.Verdict == VerdictFail {
			return VerdictFail, r.ID
		}
	}
	for _, r := range rows {
		if r.Verdict == VerdictUndecided {
			return VerdictUndecided, r.ID
		}
	}
	return VerdictPass, ""
}
