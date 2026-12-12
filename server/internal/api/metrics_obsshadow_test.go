package api

import (
	"regexp"
	"strconv"
	"strings"
	"testing"

	"github.com/kweiza/flightdeck/internal/judge"
	"github.com/kweiza/flightdeck/internal/service"
)

// T-A16: 그림자 지표는 이름 · 라벨이 닫힌 목록이다 - 줄 수가 데이터에 따라 안 변하고(꺼짐 · 빈 계수 · 찬 계수가 같은 줄), 라벨 값에
// 프로젝트 · 기기 · 경로 문자열이 안 실린다.
func TestRenderObsShadowMetricsIsClosed(t *testing.T) {
	full := judge.NewShadowTally()
	full.Axis(judge.AxisUncommitted).Planned = 3
	full.Axis(judge.AxisUncommitted).Equal = 2
	full.Axis(judge.AxisUncommitted).Skip(judge.NotRunLate, 1)
	full.PickOf("mount", "active").Fresh = 1
	full.PickOf("other", "idle").Unknown = map[string]int64{"stale": 2, "secret-project": 9}
	full.Overlap["overlap/none"] = 1
	full.Missed[judge.MissWrong] = 1
	full.PickJobs["done"] = 4
	full.ShadowGit = 7
	snaps := map[string]service.ObsShadowMetrics{
		"off":   {},
		"empty": {Enabled: true},
		"full": {Enabled: true, ByScope: map[string]*judge.ShadowTally{"ops": full, "secret-project": full},
			AgeByRole: map[string]judge.ShadowHist{"mount": {Buckets: make([]int64, len(judge.ShadowAgeBuckets)), Count: 1, Sum: 2}},
			Events:    map[string]int64{"sent": 1}, Batches: map[string]int64{"written": 1}},
	}
	names := []string{"flightdeck_obs_shadow_enabled", "flightdeck_obs_shadow_pairs_total", "flightdeck_obs_shadow_not_run_total",
		"flightdeck_obs_pick_device_total", "flightdeck_obs_pick_age_seconds_bucket", "flightdeck_obs_pick_overlap_total",
		"flightdeck_obs_pick_missed_total", "flightdeck_obs_pick_jobs_total", "flightdeck_obs_age_at_load_by_role_seconds_bucket",
		"flightdeck_obs_shadow_git_total", "flightdeck_obs_shadow_events_total", "flightdeck_obs_shadow_batches_total",
		"flightdeck_obs_pick_positive_total"}
	label := regexp.MustCompile(`(\w+)="([^"]*)"`)
	closed := map[string]bool{}
	for _, v := range append(append(append(append(append([]string{}, judge.ShadowAxes...), judge.ShadowNotRunReasons...),
		judge.ShadowUnknownWhys...), judge.ShadowMissClasses...), "precise", "planned", "equal", "differ", "moved", "unresolved", "fail_obs",
		"fail_mount", "not_run", "ops", "lab", "mount", "other", "fresh", "quiet", "superseded", "unknown", "",
		"active", "idle", "overlap", "none", "none_quiet", "mount_partial", "obs_only", "done", "busy", "read_failed", "cancelled", "sent", "suppressed",
		"failed", "written", "dropped", "git", "footprint", "+Inf") {
		closed[v] = true
	}
	for _, le := range judge.ShadowAgeBuckets {
		closed[strconv.FormatFloat(le, 'g', -1, 64)] = true
	}
	counts := map[string]int{}
	for k, m := range snaps {
		out := RenderMetrics(MetricsSnapshot{ObsShadow: m})
		var lines []string
		for _, l := range strings.Split(out, "\n") {
			if strings.HasPrefix(l, "flightdeck_obs_shadow_") || strings.HasPrefix(l, "flightdeck_obs_pick_") ||
				strings.HasPrefix(l, "flightdeck_obs_age_at_load_by_role_") {
				lines = append(lines, l)
			}
		}
		counts[k] = len(lines)
		for _, n := range names {
			if !strings.Contains(out, "\n"+n) {
				t.Errorf("%s: 지표 %s 가 없다", k, n)
			}
		}
		for _, l := range lines {
			for _, mm := range label.FindAllStringSubmatch(l, -1) {
				if !closed[mm[2]] {
					t.Errorf("%s: 닫힌 목록 밖 라벨 값 %s=%q: %s", k, mm[1], mm[2], l)
				}
			}
		}
		if strings.Contains(out, "secret-project") {
			t.Errorf("%s: 범위 밖 문자열이 지표에 실렸다", k)
		}
		want := "flightdeck_obs_shadow_enabled 0"
		if m.Enabled {
			want = "flightdeck_obs_shadow_enabled 1"
		}
		if !strings.Contains(out, want) {
			t.Errorf("%s: %s 가 없다", k, want)
		}
	}
	if counts["off"] != counts["empty"] || counts["off"] != counts["full"] || counts["off"] == 0 {
		t.Fatalf("그림자 지표 줄 수가 데이터에 따라 변한다: %v", counts)
	}
	out := RenderMetrics(MetricsSnapshot{ObsShadow: snaps["full"]})
	for _, want := range []string{`flightdeck_obs_shadow_pairs_total{axis="uncommitted",result="equal"} 2`,
		`flightdeck_obs_shadow_not_run_total{why="late"} 1`, `flightdeck_obs_pick_missed_total{class="wrong"} 1`,
		`flightdeck_obs_shadow_git_total 7`, `flightdeck_obs_pick_device_total{role="other",scope="ops",state="unknown",why="stale"} 2`} {
		if !strings.Contains(out, want) {
			t.Errorf("값 줄 %s 가 없다", want)
		}
	}
}
