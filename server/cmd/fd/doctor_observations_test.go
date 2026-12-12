package main

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/kweiza/flightdeck/internal/judge"
)

// fd doctor --observations(설계 T-B4): 렌더는 순수 함수(골든 - 통과 · 미달 · 판정 불가 · n/a · 분모 표시), --resolve 는 지문을 이 기기에서만
// 맞추고 서버에 원문을 안 보낸다.

// README 두 벌의 관측 그림자 판(「`shadow_v`, 지금 N」 · 「`shadow_v`, now N」)은 손으로 맞춘 값이다 - judge.ShadowVersion 을 올리고 README 를
// 잊으면 빨갛다(구가 없거나 둘이어도 빨갛다).
func TestREADMEShadowVersionIsCurrent(t *testing.T) {
	root := pluginRoot(t)
	want := strconv.Itoa(judge.ShadowVersion)
	for _, c := range []struct{ readme, phrase string }{{"README.ko.md", "(`shadow_v`, 지금 "}, {"README.md", "(`shadow_v`, now "}} {
		raw, err := os.ReadFile(filepath.Join(root, c.readme))
		if err != nil {
			t.Fatal(err)
		}
		if n := strings.Count(string(raw), c.phrase); n != 1 {
			t.Errorf("%s 에 %q 가 %d 번 - 한 번이어야 한다", c.readme, c.phrase, n)
			continue
		}
		_, rest, _ := strings.Cut(string(raw), c.phrase)
		if got, _, _ := strings.Cut(rest, ")"); got != want {
			t.Errorf("%s 의 관측 그림자 판 %q - judge.ShadowVersion(%s)이어야 한다", c.readme, got, want)
		}
	}
}

// shadowDoctorSummary 는 서버가 낼 응답을 judge 의 같은 합산으로 짓는다(서버와 같은 꼴 - 손으로 지은 JSON 이 아니다).
func shadowDoctorSummary(project string, recent []judge.ShadowRecent) judge.ShadowSummary {
	t := judge.NewShadowTally()
	set := func(a string, planned, equal, differ, moved int64) {
		c := t.Axis(a)
		c.Planned, c.Equal, c.Differ, c.Moved = planned, equal, differ, moved
	}
	set(judge.AxisWorktrees, 600, 600, 0, 0)
	set(judge.AxisHead, 1000, 990, 10, 4)
	set(judge.AxisBranch, 1200, 1200, 0, 0)
	set(judge.AxisUncommitted, 1100, 1000, 0, 0)
	t.Axis(judge.AxisUncommitted).Skip(judge.NotRunLate, 60)
	t.MountPositiveComparable = 7
	t.FootprintPositive = 3
	p := t.PickOf("mount", "active")
	p.Devices, p.Fresh = 12, 12
	p.Age.Observe(3)
	line, _ := json.Marshal(judge.ShadowTallyLine{V: 2, ShadowV: judge.ShadowVersion, Boot: "b", Batch: 1, AliveS: 7 * 86400, Server: "0.100.0",
		Scope: judge.ShadowScope(project), MountFP: "aaaaaaaaaaaa", ShadowTally: t})
	lock := judge.ShadowWait{Buckets: make([]uint64, 11), Count: 40}
	lock.Buckets[2] = 40
	h := judge.ShadowHist{}
	for i := 0; i < 1000; i++ {
		h.Observe(0.5)
	}
	srv, _ := json.Marshal(judge.ShadowServerLine{V: 2, ShadowV: judge.ShadowVersion, Boot: "b", Batch: 1, AliveS: 7 * 86400, Server: "0.100.0",
		Locks: map[string]judge.ShadowWait{"global": lock}, AgeAtLoad: map[string]judge.ShadowHist{"mount": h}, PoolWaits: 4, PoolWaitS: 0.008})
	a := judge.NewShadowAgg(project)
	a.Add(project, line)
	a.Add("", srv)
	until := time.Date(2026, 12, 20, 0, 0, 0, 0, time.UTC)
	from, to, _ := judge.ShadowReadWindow(7, until, until)
	return a.Finish(from, to, 7, true, false, []float64{0.001, 0.005, 0.01, 0.025, 0.05, 0.1, 0.2, 0.5, 1, 2.5, 5}, recent)
}

const shadowDoctorGolden = `  flightdeck(ops) · 12-13 00:00 ~ 12-20 00:00 UTC · 덮음 7일 0시간 / 필요 6일 0시간(창 7일 0시간) · 판 0.100.0
  배치 1 · 읽은 줄 2 · 다시 쓰인 줄 0(한 번만 셈)
  축                        예정       일치    다름(moved)     실패     미실행    유실  일치율(분모)
  worktrees               600      600         0(0)      0       0     0  100.00% (600)
  head                  1,000      990        10(4)      0       0     0  99.00% (1,000)
  branch                1,200    1,200         0(0)      0       0     0  100.00% (1,200)
  default_tip               0        0         0(0)      0       0     0  -
  uncommitted           1,100    1,000         0(0)      0      60    40  100.00% (1,000)
  fork                      0        0         0(0)      0       0     0  -
  changed                   0        0         0(0)      0       0     0  -
  changed_delta             0        0         0(0)      0       0     0  -
  ahead                     0        0         0(0)      0       0     0  -
  tree                      0        0         0(0)      0       0     0  -
  precise                   0        0         0(0)      0       0     0  -
  pick 기기 몫 mount/active: 12 · 신선 12 · 조용함 0 · 미확인 0(unseen 0) · 덮인 버전 0 · 나이 p95 ≤ 5초 (분모 1)
  pick 마운트 양성 비교 가능(git 몫) 7 · 발자국만 3(분모 밖) · 놓침 wrong 0 · aged 0 · 해상도 0
  풀 대기 4번 · 평균 2ms(보고 전용)
  기준
`

func TestDoctorObservationsGolden(t *testing.T) {
	s := shadowDoctorSummary("flightdeck", nil)
	got := strings.Join(obsShadowLines(s), "\n") + "\n"
	if !strings.HasPrefix(got, shadowDoctorGolden) {
		t.Fatalf("머리 · 축 표가 골든과 다르다:\n%s\n--- 기대 ---\n%s", got, shadowDoctorGolden)
	}
	// 기준 줄: 판정마다 분모 · 기준 · 까닭을 함께 찍는다.
	for _, want := range []string{
		"S1   워크트리 집합                    100.00% · 600건 (분모 600)            ≥99.5%   통과",
		"S1   head                       99.00% · 990건 (분모 1,000)           ≥99.5%   미달",
		"S1   기본 로컬 끝                    - (분모 0)                           ≥99.5%   판정 불가(분모 0)",
		"S2   미커밋 ≤30초                   100.00% · 1,000건 (분모 1,000)        ≥99%     판정 불가(제외 > 5%)",
		"S3   나무 다름 · n/a(서브 프로젝트 정의 0)",
		"S4a  pick 놓침 wrong              0건 (분모 7)                          =0       판정 불가(최솟값 미달)",
		"S5   other 기기 몫 미확인 · n/a(범위 밖)",
		"S7   수신 나이 p95 mount            ≤ 1초 (분모 1,000)                    ≤5초      통과",
		"S8   전역 잠금 대기 p95               ≤ 10ms (분모 40)                     ≤200ms   통과",
		"  판정: 미달(S1/head)",
	} {
		if !strings.Contains(got, want+"\n") {
			t.Errorf("기준 줄 %q 가 없다:\n%s", want, got)
		}
	}
	// 판정 불가 · n/a 는 통과로 접히지 않는다: 미달이 없으면 종합은 판정 불가다.
	s.Tally.Pairs[judge.AxisHead].Equal, s.Tally.Pairs[judge.AxisHead].Differ = 1000, 0
	s.Rows = judge.ShadowCriteria(&s, []float64{0.001, 0.005, 0.01, 0.025, 0.05, 0.1, 0.2, 0.5, 1, 2.5, 5})
	s.Verdict, s.Why = judge.ShadowOverall(s.Rows)
	if got := strings.Join(obsShadowLines(s), "\n"); !strings.Contains(got, "판정: 판정 불가(S1/default_tip)") {
		t.Errorf("미달 없는 판정 불가가 그렇게 안 찍힌다:\n%s", got)
	}
	// 머리 경고: 꺼짐 · 잘림 · 못 읽은 줄 · 다른 판.
	s.Enabled, s.Truncated, s.BadLines, s.OtherV = false, true, 2, map[string]int64{"3": 5}
	got = strings.Join(obsShadowLines(s), "\n")
	for _, want := range []string{"그림자가 꺼져 있다", "상한(20,000)을 넘었다 - 모든 줄이 판정 불가", "못 읽은 줄 2", "shadow_v 3 5줄"} {
		if !strings.Contains(got, want) {
			t.Errorf("경고 %q 가 없다:\n%s", want, got)
		}
	}
}

func TestDoctorObservationsRowValues(t *testing.T) {
	cases := []struct {
		r          judge.ShadowRow
		val, bound string
	}{
		{judge.ShadowRow{Kind: "rate_max", Num: 1, Den: 50, Value: 0.02, Bound: 0.02}, "2.00% · 1건 (분모 50)", "≤2%"},
		{judge.ShadowRow{Kind: "rate_min", Num: 0, Den: 0, Bound: 0.995}, "- (분모 0)", "≥99.5%"},
		{judge.ShadowRow{Kind: "p95", Den: 300, Over: true, Bound: 30}, "마지막 칸 밖 (분모 300)", "≤30초"},
		{judge.ShadowRow{Kind: "zero", Num: 2, Den: 1200}, "2건 (분모 1,200)", "=0"},
	}
	for _, c := range cases {
		if v, b := obsRowValue(c.r); v != c.val || b != c.bound {
			t.Errorf("%+v → %q %q", c.r, v, b)
		}
	}
}

// TestDoctorObservationsResolveStaysLocal 는 --resolve 가 서버에 GET 하나만 보내고(원문 · 지문 없음) 이 기기 저장소의 원문으로 지문을 맞추는지 잰다.
func TestDoctorObservationsResolveStaysLocal(t *testing.T) {
	repo := filepath.Join(t.TempDir(), "secret-repo-x")
	for _, args := range [][]string{{"init", "-q", "-b", "main", repo}, {"-C", repo, "checkout", "-q", "-b", "feature-zeta"}} {
		if out, err := exec.Command("git", args...).CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v %s", args, err, out)
		}
	}
	if err := os.MkdirAll(filepath.Join(repo, "dir-omega"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repo, "dir-omega", "hidden-name.go"), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	real, _ := filepath.EvalSymlinks(repo)
	const project = "proj-r"
	recent := []judge.ShadowRecent{{At: "2026-12-19T10:00:00Z", ShadowDisagree: judge.ShadowDisagree{Axis: "changed", Class: "differ", Role: "mount",
		WorktreeFP: judge.ShadowFP(project, real), NOnlyObs: 2, OnlyObsFP: []string{judge.ShadowFP(project, "dir-omega/hidden-name.go"),
			judge.ShadowFP(project, "dir-omega/")}, OnlyMountFP: []string{judge.ShadowFP(project, "elsewhere.go")}}}}
	body, _ := json.Marshal(shadowDoctorSummary(project, recent))
	var mu sync.Mutex
	var seen []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		mu.Lock()
		seen = append(seen, r.Method+" "+r.URL.String()+" "+string(b))
		for k, v := range r.Header {
			seen = append(seen, k+": "+strings.Join(v, ","))
		}
		mu.Unlock()
		if r.URL.Path == "/api/v1/observations/shadow" {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write(body)
			return
		}
		http.NotFound(w, r)
	}))
	defer srv.Close()
	dir := t.TempDir()
	env := map[string]string{"FD_URL": srv.URL, "FD_STATE_DIR": filepath.Join(dir, "state"), "HOME": filepath.Join(dir, "home"),
		"FD_PROJECT": project, "FD_LOG": "error", "FD_TIMEOUT": "10s"}
	t.Chdir(repo)
	var out, errb bytes.Buffer
	code := run([]string{"doctor", "--observations", "--days", "3", "--resolve"}, envOf(env), strings.NewReader(""), &out, &errb)
	if code != 0 {
		t.Fatalf("종료 %d: %s %s", code, out.String(), errb.String())
	}
	got := out.String()
	for _, want := range []string{`워크트리 "` + real + `"`, `관측에만 ["dir-omega/hidden-name.go", "dir-omega/"]`,
		"마운트에만 [" + judge.ShadowFP(project, "elsewhere.go") + "]", "워크트리 맞춤 1/1"} {
		if !strings.Contains(got, want) {
			t.Errorf("되짚기에 %q 가 없다:\n%s", want, got)
		}
	}
	mu.Lock()
	defer mu.Unlock()
	var shadowGets int
	for _, s := range seen {
		if strings.HasPrefix(s, "GET /api/v1/observations/shadow?") {
			shadowGets++
			if !strings.Contains(s, "project=proj-r") || !strings.Contains(s, "days=3") {
				t.Errorf("질의가 다르다: %s", s)
			}
		}
		for _, raw := range []string{"secret-repo-x", "feature-zeta", "dir-omega", "hidden-name", judge.ShadowFP(project, real)} {
			if strings.Contains(s, raw) {
				t.Errorf("서버로 간 요청에 원문 · 지문 %q 가 실렸다: %s", raw, s)
			}
		}
	}
	if shadowGets != 1 {
		t.Fatalf("그림자 GET %d 번 - 1 번이어야 한다: %v", shadowGets, seen)
	}
}
