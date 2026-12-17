package judge

import (
	"encoding/json"
	"strconv"
	"testing"
	"time"
)

// 관측 그림자 읽기의 합산 · 기준 판정(설계 T-B2): 중복 배치 제거 · shadow_v 분리 · alive_s 덮음 · 칸 경계 p95 · 최솟값 미달 · 0/0 · 예정 ≠ 합 ·
// 제외 > 5% · truncated · 해석 못 한 줄 · 범위. 기대값은 표로 고정한다.

var testLockBounds = []float64{0.001, 0.005, 0.01, 0.025, 0.05, 0.1, 0.2, 0.5, 1, 2.5, 5}

// shadowFixture 는 모든 기준을 넘는 한 배치(운영 범위)다. 시험은 이것을 하나씩 고쳐 한 줄만 움직인다.
type shadowFixture struct {
	days    int // 읽기 창(0 이면 7일)
	project string
	tally   *ShadowTally
	srv     ShadowServerLine
	extra   [][2]string // (행 프로젝트, payload) - 덧붙이는 줄
	trunc   bool
}

func histAt(bucket int, n int64) ShadowHist {
	h := ShadowHist{Buckets: make([]int64, len(ShadowAgeBuckets)), Count: n}
	if bucket >= 0 {
		h.Buckets[bucket] = n
	}
	return h
}

func goodFixture(project string) *shadowFixture {
	t := NewShadowTally()
	set := func(a string, planned, equal, differ int64) {
		c := t.Axis(a)
		c.Planned, c.Equal, c.Differ = planned, equal, differ
	}
	for _, a := range []string{AxisWorktrees, AxisHead, AxisBranch, AxisDefaultTip, AxisChangedDelta} {
		set(a, 1000, 1000, 0)
	}
	set(AxisUncommitted, 1000, 995, 5)
	for _, a := range []string{AxisFork, AxisChanged, AxisAhead} {
		set(a, 400, 400, 0)
	}
	t.Precise = ShadowAxisCount{Planned: 200, Equal: 200}
	t.MountPositiveComparable = 20
	m := t.PickOf("mount", "active")
	m.Devices, m.Fresh = 100, 100
	o := t.PickOf("other", "active")
	o.Devices, o.Fresh = 300, 300
	o.Age = histAt(4, 300) // ≤ 20초
	lock := ShadowWait{Buckets: make([]uint64, len(testLockBounds)), Count: 100}
	lock.Buckets[0] = 100
	return &shadowFixture{project: project, tally: t, srv: ShadowServerLine{V: 2, ShadowV: ShadowVersion, Boot: "b", Batch: 1, AliveS: 7 * 86400,
		Server: "0.100.0", Locks: map[string]ShadowWait{"global": lock, "obs": {Buckets: make([]uint64, len(testLockBounds))}},
		AgeAtLoad: map[string]ShadowHist{"mount": histAt(0, 1000), "other": histAt(0, 1000)}}}
}

func (f *shadowFixture) lines() [][2]string {
	tl, _ := json.Marshal(ShadowTallyLine{V: 2, ShadowV: ShadowVersion, Boot: "b", Batch: 1, AliveS: 86400, Server: "0.100.0",
		Scope: ShadowScope(f.project), MountFP: "aaaaaaaaaaaa", ShadowTally: f.tally})
	sl, _ := json.Marshal(f.srv)
	return append([][2]string{{f.project, string(tl)}, {"", string(sl)}}, f.extra...)
}

func (f *shadowFixture) sum() ShadowSummary {
	until := time.Date(2026, 12, 20, 0, 0, 0, 0, time.UTC)
	days := f.days
	if days == 0 {
		days = 7
	}
	from, to, _ := ShadowReadWindow(days, until, until)
	a := NewShadowAgg(f.project)
	for _, l := range f.lines() {
		a.Add(l[0], []byte(l[1]))
	}
	return a.Finish(from, to, days, true, f.trunc, testLockBounds, nil)
}

func verdicts(s ShadowSummary) map[string]string {
	out := map[string]string{}
	for _, r := range s.Rows {
		out[r.ID] = r.Verdict
		if r.Why != "" {
			out[r.ID] += ":" + r.Why
		}
	}
	return out
}

// goodVerdicts 는 goodFixture(운영)의 판정 표다.
var goodVerdicts = map[string]string{
	"S1/worktrees": "pass", "S1/head": "pass", "S1/branch": "pass", "S1/default_tip": "pass",
	"S2/uncommitted": "pass", "S2/precise": "pass",
	"S3/pure": "pass", "S3/tree": "n/a:no_tree", "S3/changed_delta": "pass",
	"S4a/wrong": "pass", "S4b/aged": "pass",
	"S5/other_unknown": "n/a:scope", "S6/other_active_age": "n/a:scope",
	"S7/age_at_load_mount": "pass", "S7/age_at_load_other": "pass",
	"S8/global_lock_p95": "pass", "S8/not_acquired": "pass",
}

func checkVerdicts(t *testing.T, name string, s ShadowSummary, want map[string]string) {
	t.Helper()
	got := verdicts(s)
	if len(got) != len(goodVerdicts) {
		t.Fatalf("%s: 줄 %d 개 - %d 개여야 한다(%v)", name, len(got), len(goodVerdicts), got)
	}
	for id := range goodVerdicts {
		w, ok := want[id]
		if !ok {
			w = goodVerdicts[id]
		}
		if got[id] != w {
			t.Errorf("%s: %s = %q - %q 여야 한다", name, id, got[id], w)
		}
	}
}

func TestShadowSummaryGoodBatchPasses(t *testing.T) {
	f := goodFixture("flightdeck")
	s := f.sum()
	checkVerdicts(t, "기준 배치", s, nil)
	if s.Verdict != VerdictPass || s.Why != "" {
		t.Fatalf("종합 %s(%s) - pass 여야 한다", s.Verdict, s.Why)
	}
	if s.CoverageS != 7*86400 || s.Batches != 1 || s.Lines != 2 || s.Scope != "ops" || len(s.Servers) != 1 || len(s.MountFPs) != 1 {
		t.Fatalf("머리: 덮음 %d · 배치 %d · 줄 %d · 범위 %s · 판 %v · 마운트 %v", s.CoverageS, s.Batches, s.Lines, s.Scope, s.Servers, s.MountFPs)
	}
}

// TestShadowSummaryDedupAndVersions 는 같은 (boot, batch, scope) 의 다시 쓴 줄을 한 번만 더하고, shadow_v 가 다른 줄은 합산 밖에 따로 센다.
func TestShadowSummaryDedupAndVersions(t *testing.T) {
	f := goodFixture("flightdeck")
	f.extra = f.lines() // 결과 모름 재시도 - 프로젝트 줄 · 서버 줄이 같은 배치 열쇠로 한 번 더
	old := NewShadowTally()
	old.Axis(AxisHead).Planned, old.Axis(AxisHead).Differ = 5000, 5000
	ov, _ := json.Marshal(ShadowTallyLine{V: 2, ShadowV: ShadowVersion + 1, Boot: "x", Batch: 9, Scope: "ops", ShadowTally: old})
	f.extra = append(f.extra, [2]string{"flightdeck", string(ov)})
	s := f.sum()
	if s.Duplicates != 2 || s.Tally.Pairs[AxisHead].Equal != 1000 || s.CoverageS != 7*86400 || s.Batches != 1 {
		t.Fatalf("중복: 중복 %d · head 일치 %d · 덮음 %d · 배치 %d - 2 · 1000 · 604800 · 1 이어야 한다", s.Duplicates,
			s.Tally.Pairs[AxisHead].Equal, s.CoverageS, s.Batches)
	}
	if s.OtherV[strconv.Itoa(ShadowVersion+1)] != 1 || s.Tally.Pairs[AxisHead].Differ != 0 {
		t.Fatalf("다른 판: %v · head 다름 %d - 따로 1 · 합산 0 이어야 한다", s.OtherV, s.Tally.Pairs[AxisHead].Differ)
	}
	checkVerdicts(t, "중복 · 다른 판", s, nil)
}

// TestShadowSummaryKeepsRetiredVersionsOut 는 옛 판 배치가 지금 판 합산 · 덮음에 안 섞이는지다. 기기 몫(other/idle)의 같은 칸이 판마다 다른
// 재료로 셌다 - 같은 칸을 지금 판과 더하면 S5 의 미확인이 부푼다.
//   - 3판은 관측 뒤 떨어진 스트림도 허브가 봤음으로 세어 quiet 가 늘 0 이었다(정지 구간이 slow_cadence · stale 로 갔다).
//   - 4판은 허브가 안 들리는 기기의 스트림을 안 끊어, 앞단 프록시 뒤에서 잠든 기기가 끊길 때까지 「지금 붙어 있음」 - slow_cadence · stale 였다.
//   - 5판은 machine.last_seen 이 세션 열기 때만 올라, 스트림이 끊긴 뒤 REST 만 치던 기기가 quiet 였다.
//
// 판 번호는 옛 판의 번호 그대로다(ShadowVersion 에서 빼서 지으면 판을 안 올린 변이가 산다).
func TestShadowSummaryKeepsRetiredVersionsOut(t *testing.T) {
	for _, v := range []int{3, 4, 5} {
		f := goodFixture(ShadowLabProject)
		old := NewShadowTally()
		o := old.PickOf("other", "idle")
		o.Devices, o.Unknown = 50, map[string]int64{WhySlowCadence: 50}
		boot := "v" + strconv.Itoa(v)
		tl, _ := json.Marshal(ShadowTallyLine{V: 2, ShadowV: v, Boot: boot, Batch: 1, AliveS: 600, Scope: "lab", ShadowTally: old})
		sl, _ := json.Marshal(ShadowServerLine{V: 2, ShadowV: v, Boot: boot, Batch: 1, AliveS: 600})
		f.extra = [][2]string{{ShadowLabProject, string(tl)}, {"", string(sl)}}
		s := f.sum()
		if s.OtherV[strconv.Itoa(v)] != 2 || s.Tally.Pick["other/idle"] != nil || s.CoverageS != 7*86400 || s.Batches != 1 {
			t.Fatalf("%d판 배치: 다른 판 %v · other/idle %v · 덮음 %d · 배치 %d - 따로 2 · 없음 · 604800 · 1 이어야 한다", v, s.OtherV,
				s.Tally.Pick["other/idle"], s.CoverageS, s.Batches)
		}
	}
}

func allUndecided(why string) map[string]string {
	out := map[string]string{}
	for id, v := range goodVerdicts {
		if v == "n/a:scope" {
			continue
		}
		out[id] = "undecided:" + why
	}
	return out
}

// TestShadowSummaryCriteriaTable 은 한 곳만 고친 배치마다 판정 표다.
func TestShadowSummaryCriteriaTable(t *testing.T) {
	cases := []struct {
		name string
		edit func(f *shadowFixture)
		want map[string]string
	}{
		{"덮음 모자람(맥박이 뛴 초만 - 7일 창 5.9일)", func(f *shadowFixture) { f.srv.AliveS = 590 * 864 }, allUndecided(CritCoverage)},
		{"덮음 경계(절대 6일)", func(f *shadowFixture) { f.srv.AliveS = CoverageMinS }, nil},
		{"덮음 경계 1초 모자람", func(f *shadowFixture) { f.srv.AliveS = CoverageMinS - 1 }, allUndecided(CritCoverage)},
		{"14일 창 · 덮음 6.5일(맥이 자는 운영의 연장) - 덮음 통과", func(f *shadowFixture) { f.days, f.srv.AliveS = 14, 650*864 }, nil},
		{"하루 창(첫 시간 확인) - 덮음 미달로 판정 불가", func(f *shadowFixture) { f.days, f.srv.AliveS = 1, 86400 }, allUndecided(CritCoverage)},
		{"줄 상한 넘침", func(f *shadowFixture) { f.trunc = true }, allUndecided(CritTruncated)},
		{"해석 못 한 줄", func(f *shadowFixture) { f.extra = [][2]string{{"flightdeck", "{"}} }, allUndecided(CritBadLine)},
		{"최솟값 미달", func(f *shadowFixture) { c := f.tally.Axis(AxisHead); c.Planned, c.Equal = 999, 999 },
			map[string]string{"S1/head": "undecided:min"}},
		{"0/0", func(f *shadowFixture) { f.tally.Precise = ShadowAxisCount{} }, map[string]string{"S2/precise": "undecided:zero"}},
		{"예정 < 결말", func(f *shadowFixture) { f.tally.Axis(AxisHead).Planned = 900 }, map[string]string{"S1/head": "undecided:balance"}},
		{"제외 > 5%", func(f *shadowFixture) { c := f.tally.Axis(AxisHead); c.Planned = 1100; c.Skip(NotRunLate, 100) },
			map[string]string{"S1/head": "undecided:excluded"}},
		{"유실도 제외", func(f *shadowFixture) { f.tally.Axis(AxisHead).Planned = 1100 }, map[string]string{"S1/head": "undecided:excluded"}},
		{"제외 ≤ 5%", func(f *shadowFixture) { c := f.tally.Axis(AxisHead); c.Planned = 1050; c.Skip(NotRunDeadline, 50) }, nil},
		{"일치율 미달", func(f *shadowFixture) { c := f.tally.Axis(AxisHead); c.Equal, c.Differ = 990, 10 },
			map[string]string{"S1/head": "fail:below"}},
		{"순수 축 다름 하나", func(f *shadowFixture) { c := f.tally.Axis(AxisAhead); c.Equal, c.Differ = 399, 1 },
			map[string]string{"S3/pure": "fail:below"}},
		{"순수 축 물은 수 미달", func(f *shadowFixture) { c := f.tally.Axis(AxisFork); c.Planned, c.Equal = 100, 100 },
			map[string]string{"S3/pure": "undecided:min"}},
		{"나무 정의 있음", func(f *shadowFixture) { c := f.tally.Axis(AxisTree); c.Planned, c.Equal = 5, 5 }, map[string]string{"S3/tree": "pass"}},
		{"S4a wrong", func(f *shadowFixture) { f.tally.Missed[MissWrong] = 1 }, map[string]string{"S4a/wrong": "fail:below"}},
		{"S4b aged 2% 경계", func(f *shadowFixture) { f.tally.MountPositiveComparable = 50; f.tally.Missed[MissAged] = 1 }, nil},
		{"S4b aged 5%", func(f *shadowFixture) { f.tally.Missed[MissAged] = 1 }, map[string]string{"S4b/aged": "fail:below"}},
		{"S4 양성 미달", func(f *shadowFixture) { f.tally.MountPositiveComparable = 19 },
			map[string]string{"S4a/wrong": "undecided:min", "S4b/aged": "undecided:min"}},
		{"superseded > 1%(범위의 몫 전부 400 가운데 5)", func(f *shadowFixture) { p := f.tally.PickOf("mount", "active"); p.Superseded = 5 },
			map[string]string{"S4a/wrong": "undecided:pick_excluded", "S4b/aged": "undecided:pick_excluded"}},
		{"superseded 정확히 1%(경계 통과)", func(f *shadowFixture) { p := f.tally.PickOf("mount", "active"); p.Superseded = 4 }, nil},
		{"S3 순수 축 제외 > 5%(예정 1,100 · 비교 1,000)", func(f *shadowFixture) {
			c := f.tally.Axis(AxisFork)
			c.Planned, c.Equal = 1100, 1000
			c.Skip(NotRunDeadline, 100)
		}, map[string]string{"S3/pure": "undecided:excluded"}},
		{"수신 나이 p95 칸 경계 5초", func(f *shadowFixture) {
			h := histAt(2, 950)
			h.Buckets[3], h.Count = 50, 1000
			f.srv.AgeAtLoad["mount"] = h
		}, nil},
		{"수신 나이 p95 10초", func(f *shadowFixture) {
			h := histAt(2, 949)
			h.Buckets[3], h.Count = 51, 1000
			f.srv.AgeAtLoad["mount"] = h
		}, map[string]string{"S7/age_at_load_mount": "fail:below"}},
		{"수신 나이 칸 밖", func(f *shadowFixture) { f.srv.AgeAtLoad["other"] = histAt(-1, 1000) },
			map[string]string{"S7/age_at_load_other": "fail:over_buckets"}},
		{"수신 나이 표본 미달", func(f *shadowFixture) { f.srv.AgeAtLoad["other"] = histAt(0, 999) },
			map[string]string{"S7/age_at_load_other": "undecided:min"}},
		{"전역 잠금 p95 0.5초", func(f *shadowFixture) {
			w := f.srv.Locks["global"]
			w.Buckets = make([]uint64, len(testLockBounds))
			w.Buckets[7] = 100
			f.srv.Locks["global"] = w
		}, map[string]string{"S8/global_lock_p95": "fail:below"}},
		{"잠금 못 얻음 하나", func(f *shadowFixture) { w := f.srv.Locks["obs"]; w.NotAcquired = 1; f.srv.Locks["obs"] = w },
			map[string]string{"S8/not_acquired": "fail:below"}},
	}
	for _, c := range cases {
		f := goodFixture("flightdeck")
		c.edit(f)
		checkVerdicts(t, c.name, f.sum(), c.want)
	}
}

// TestShadowSummaryLabScope 는 실험실 범위에서 운영 줄이 n/a 이고 S5 · S6 가 판정됨을 잰다(unseen · none 은 미확인으로 센다).
func TestShadowSummaryLabScope(t *testing.T) {
	f := goodFixture(ShadowLabProject)
	o := f.tally.PickOf("other", "idle")
	o.Devices, o.Quiet = 40, 10
	o.Unknown = map[string]int64{WhyUnseen: 15, WhyStale: 5, WhyNone: 10}
	s := f.sum()
	want := map[string]string{}
	for id, v := range goodVerdicts {
		switch id[:2] {
		case "S7", "S8":
			want[id] = v
		default:
			want[id] = "n/a:scope"
		}
	}
	want["S5/other_unknown"], want["S6/other_active_age"] = "pass", "pass"
	checkVerdicts(t, "실험실", s, want)
	for _, r := range s.Rows {
		if r.ID == "S5/other_unknown" && (r.Num != 30 || r.Den != 340) {
			t.Fatalf("S5 분자 · 분모 %d/%d - 30/340 이어야 한다(unseen · stale · none 이 미확인, quiet 는 아님)", r.Num, r.Den)
		}
	}
	o.Unknown[WhyUnseen] = 25 // 40/340 = 11.8%
	checkVerdicts(t, "실험실 미확인 초과", f.sum(), mergeWant(want, map[string]string{"S5/other_unknown": "fail:below"}))
	f.tally.PickOf("other", "active").Age = histAt(6, 300) // ≤ 60초 칸
	checkVerdicts(t, "실험실 나이 초과", f.sum(), mergeWant(want, map[string]string{"S5/other_unknown": "fail:below",
		"S6/other_active_age": "fail:below"}))
}

func mergeWant(a, b map[string]string) map[string]string {
	out := map[string]string{}
	for k, v := range a {
		out[k] = v
	}
	for k, v := range b {
		out[k] = v
	}
	return out
}

func TestShadowOverallPicksFailBeforeUndecided(t *testing.T) {
	rows := []ShadowRow{{ID: "a", Verdict: VerdictUndecided}, {ID: "b", Verdict: VerdictFail}, {ID: "c", Verdict: VerdictNA}}
	if v, why := ShadowOverall(rows); v != VerdictFail || why != "b" {
		t.Fatalf("%s %s", v, why)
	}
	if v, why := ShadowOverall(rows[:1]); v != VerdictUndecided || why != "a" {
		t.Fatalf("%s %s", v, why)
	}
	if v, _ := ShadowOverall(rows[2:]); v != VerdictPass {
		t.Fatalf("%s", v)
	}
}

func TestShadowReadWindow(t *testing.T) {
	now := time.Date(2026, 12, 20, 0, 0, 0, 0, time.UTC)
	if from, to, err := ShadowReadWindow(0, time.Time{}, now); err != nil || !to.Equal(now) || to.Sub(from) != 7*24*time.Hour {
		t.Fatalf("기본 창 %v %v %v", from, to, err)
	}
	for _, d := range []int{-1, 15} {
		if _, _, err := ShadowReadWindow(d, time.Time{}, now); err == nil {
			t.Fatalf("days %d 를 받았다", d)
		}
	}
	if _, _, err := ShadowReadWindow(14, time.Time{}, now); err != nil {
		t.Fatal(err)
	}
}

func TestShadowHistUpper(t *testing.T) {
	b := []float64{1, 2, 5}
	cases := []struct {
		buckets []int64
		count   int64
		up      float64
		over    bool
		ok      bool
	}{
		{[]int64{95, 5, 0}, 100, 1, false, true},
		{[]int64{94, 6, 0}, 100, 2, false, true},
		{[]int64{0, 0, 94}, 100, 0, true, true},
		{nil, 0, 0, false, false},
	}
	for _, c := range cases {
		up, over, ok := ShadowHistUpper(b, c.buckets, c.count, ShadowQuantile)
		if ok != c.ok || over != c.over || (!over && up != c.up) {
			t.Errorf("%v/%d → %v %v %v", c.buckets, c.count, up, over, ok)
		}
	}
}

// TestShadowSummaryLabPickGates 는 실험실 S5 · S6 의 분모 · 시간대 · 게이트를 잠근다(줄마다 그 줄의 기기 몫으로): S5 분모는 superseded 를
// 뺀 몫, S6 는 active 나이만(조용한 밤의 긴 나이가 섞이지 않는다), 게이트는 other 몫만 본다(마운트 몫의 superseded 가 실험실 줄을 막지
// 않고, other 의 superseded 는 막는다).
func TestShadowSummaryLabPickGates(t *testing.T) {
	base := func() *shadowFixture {
		f := goodFixture(ShadowLabProject)
		o := f.tally.PickOf("other", "active")
		o.Devices, o.Fresh, o.Unknown = 400, 360, map[string]int64{WhyStale: 40} // 40/400 = 10% - 경계 통과
		return f
	}
	row := func(s ShadowSummary, id string) ShadowRow {
		for _, r := range s.Rows {
			if r.ID == id {
				return r
			}
		}
		t.Fatalf("줄 %s 없음", id)
		return ShadowRow{}
	}
	f := base()
	if r := row(f.sum(), "S5/other_unknown"); r.Verdict != VerdictPass || r.Num != 40 || r.Den != 400 {
		t.Fatalf("기준: S5 %s %d/%d", r.Verdict, r.Num, r.Den)
	}
	// superseded 넷(1% - 게이트 경계 안)은 분모에서 빠진다: 40/396 = 10.1% - 미달. 빼지 않으면 40/400 = 10% 로 통과한다.
	f = base()
	f.tally.PickOf("other", "active").Superseded = 4
	if r := row(f.sum(), "S5/other_unknown"); r.Verdict != VerdictFail || r.Den != 396 {
		t.Fatalf("superseded 4: S5 %s(%s) 분모 %d - 396 으로 미달이어야 한다", r.Verdict, r.Why, r.Den)
	}
	// 마운트 몫 superseded 10% 는 실험실 줄을 막지 않는다(역할을 합친 게이트면 막는다).
	f = base()
	m := f.tally.PickOf("mount", "active")
	m.Devices, m.Superseded = 100, 10 // 마운트 몫 10% · 역할을 합치면 10/500 = 2%
	s := f.sum()
	if r := row(s, "S5/other_unknown"); r.Verdict != VerdictPass {
		t.Fatalf("마운트 superseded 가 S5 를 막았다: %s(%s)", r.Verdict, r.Why)
	}
	if r := row(s, "S6/other_active_age"); r.Verdict != VerdictPass {
		t.Fatalf("마운트 superseded 가 S6 를 막았다: %s(%s)", r.Verdict, r.Why)
	}
	// other 몫 superseded 2%(> 1%)는 S5 · S6 를 판정 불가로.
	f = base()
	f.tally.PickOf("other", "active").Superseded = 8
	s = f.sum()
	for _, id := range []string{"S5/other_unknown", "S6/other_active_age"} {
		if r := row(s, id); r.Verdict != VerdictUndecided || r.Why != CritPickExcluded {
			t.Fatalf("other superseded 2%%: %s %s(%s) - pick_excluded 여야 한다", id, r.Verdict, r.Why)
		}
	}
	// S6 는 active 만: idle 몫에 1시간 나이 300 을 섞어도 통과.
	f = base()
	idle := f.tally.PickOf("other", "idle")
	idle.Devices, idle.Fresh, idle.Age = 300, 300, histAt(10, 300)
	if r := row(f.sum(), "S6/other_active_age"); r.Verdict != VerdictPass || r.Den != 300 {
		t.Fatalf("idle 나이가 S6 에 섞였다: %s(%s) 분모 %d", r.Verdict, r.Why, r.Den)
	}
}

// TestShadowSummaryDedupKeyHasBoot 는 중복 제거 열쇠에 boot 가 있음을 잠근다: 배치 번호는 기동마다 1 부터라 boot 가 빠지면 재기동 뒤
// 배치가 앞 기동 것과 겹쳐 조용히 버려진다.
func TestShadowSummaryDedupKeyHasBoot(t *testing.T) {
	f := goodFixture("flightdeck")
	tl, _ := json.Marshal(ShadowTallyLine{V: 2, ShadowV: ShadowVersion, Boot: "b2", Batch: 1, AliveS: 86400, Scope: "ops", MountFP: "aaaaaaaaaaaa",
		ShadowTally: f.tally})
	srv := f.srv
	srv.Boot = "b2"
	sl, _ := json.Marshal(srv)
	f.extra = [][2]string{{"flightdeck", string(tl)}, {"", string(sl)}}
	s := f.sum()
	if s.Batches != 2 || s.Duplicates != 0 || s.CoverageS != 2*7*86400 || s.Tally.Pairs[AxisHead].Equal != 2000 {
		t.Fatalf("boot 둘 · 같은 배치 번호: 배치 %d · 중복 %d · 덮음 %d · head 일치 %d - 2 · 0 · 합 · 2000 이어야 한다", s.Batches, s.Duplicates,
			s.CoverageS, s.Tally.Pairs[AxisHead].Equal)
	}
}
