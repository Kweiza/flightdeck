package service

import (
	"context"
	"encoding/json"
	"errors"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/kweiza/flightdeck/internal/judge"
	"github.com/kweiza/flightdeck/internal/store"
)

// 관측 그림자 읽기(설계 T-B2 · T-B3): 원장에 실제로 쓰인 배치를 흘려 읽어 기동 뒤 누계와 같은 합을 내고(결과 모름 재시도로 두 번 쓰인 배치는
// 한 번), 줄 상한을 넘으면 truncated 로 모든 줄이 판정 불가다. 응답에 원문이 없다.

func TestObsShadowSummaryMatchesTheLiveTally(t *testing.T) {
	var g *fakeShadowGit
	var f *shadowFix
	f = newShadowFix(t, "m1", "", func(string) ShadowReader { return g }, withShadowTune(func(sh *obsShadow) {
		sh.writeBatch = func(ctx context.Context, lines []store.EventLine) error {
			// 첫 쓰기는 커밋됐는데 응답을 잃었다 - 같은 배치를 다시 쓴다.
			if err := f.st.LogEventBatch(ctx, lines); err != nil {
				return err
			}
			return f.st.LogEventBatch(ctx, lines)
		}
	}))
	g = baseGit(f.repo)
	f.put(t, f.dev, 1, 0, shSHA(1), shWT(f.repo, shSHA(2), "main", "a.go"))
	f.clk.step(11 * time.Minute)
	f.sh.beat()
	live := f.metrics(t)
	sum, err := f.s.ObsShadowSummary(ctx(), ObsShadowQuery{Project: "p", Days: 1, Until: time.Now().Add(time.Minute)})
	if err != nil {
		t.Fatal(err)
	}
	if sum.Duplicates != 2 || sum.Batches != 1 || !sum.Enabled || sum.Truncated || sum.BadLines != 0 {
		t.Fatalf("머리: 중복 %d · 배치 %d · 켬 %v · 잘림 %v · 못 읽음 %d", sum.Duplicates, sum.Batches, sum.Enabled, sum.Truncated, sum.BadLines)
	}
	for _, a := range judge.ShadowAxes {
		got, want := sum.Tally.Pairs[a], live.Pairs[a]
		if got.Planned != want.Planned || got.Equal != want.Equal || got.Differ != want.Differ || got.Done() != want.Done() {
			t.Errorf("축 %s: 읽은 합 %+v · 기동 뒤 누계 %+v", a, *got, *want)
		}
	}
	if live.Pairs[judge.AxisHead].Equal != 1 {
		t.Fatalf("전제: head 일치 %d - 1 이어야 한다", live.Pairs[judge.AxisHead].Equal)
	}
	raw, _ := json.Marshal(sum)
	noRaw(t, "그림자 응답", []string{string(raw)}, f.repo, "a.go", `"main"`)
	if sum.Verdict != judge.VerdictUndecided {
		t.Fatalf("표본 하나 · 덮음 0 인 창이 %s 다 - 판정 불가여야 한다", sum.Verdict)
	}
	if _, err := f.s.ObsShadowSummary(ctx(), ObsShadowQuery{Project: "p", Days: 15}); !errors.Is(err, ErrObsShadowQuery) {
		t.Fatalf("days 15 가 %v", err)
	}
	if _, err := f.s.ObsShadowSummary(ctx(), ObsShadowQuery{}); !errors.Is(err, ErrObsShadowQuery) {
		t.Fatalf("빈 project 가 %v", err)
	}
}

// TestObsShadowSummaryTruncatesPastTheLineCap 는 줄 상한(20,000)에서 잘림을 가른다: 정확히 상한이면 잘림이 아니고, 하나 더면 잘림 · 모든 줄
// 판정 불가다(통과를 낼 수 없다).
func TestObsShadowSummaryTruncatesPastTheLineCap(t *testing.T) {
	s, st := newSvc(t)
	at := time.Now().UTC().Add(-time.Hour).Format("2006-01-02T15:04:05.000000Z")
	insert := func(from, to int) {
		rawExec(t, st, `INSERT INTO event(at, project, kind, payload)
			SELECT '`+at+`', NULL, '`+judge.EventObsShadowTally+`', '{"v":2,"shadow_v":`+strconv.Itoa(judge.ShadowVersion)+`,"boot":"b","batch":' || i || ',"alive_s":30}'
			FROM generate_series(`+strconv.Itoa(from)+`, `+strconv.Itoa(to)+`) AS i`)
	}
	insert(1, judge.ShadowReadLinesMax)
	q := ObsShadowQuery{Project: "p", Days: 1, Until: time.Now().Add(time.Minute)}
	sum, err := s.ObsShadowSummary(ctx(), q)
	if err != nil {
		t.Fatal(err)
	}
	if sum.Truncated || sum.Lines != judge.ShadowReadLinesMax || sum.Batches != judge.ShadowReadLinesMax {
		t.Fatalf("상한 정확히: 잘림 %v · 줄 %d · 배치 %d", sum.Truncated, sum.Lines, sum.Batches)
	}
	insert(judge.ShadowReadLinesMax+1, judge.ShadowReadLinesMax+1)
	sum, err = s.ObsShadowSummary(ctx(), q)
	if err != nil {
		t.Fatal(err)
	}
	if !sum.Truncated || sum.Lines != judge.ShadowReadLinesMax || sum.Verdict != judge.VerdictUndecided {
		t.Fatalf("상한 + 1: 잘림 %v · 줄 %d · 종합 %s", sum.Truncated, sum.Lines, sum.Verdict)
	}
	for _, r := range sum.Rows {
		if r.Verdict != judge.VerdictNA && (r.Verdict != judge.VerdictUndecided || r.Why != judge.CritTruncated) {
			t.Errorf("잘린 창의 %s 가 %s(%s) 다", r.ID, r.Verdict, r.Why)
		}
	}
}

// TestObsShadowSummaryRecentIsTheCurrentVersion 은 최근 불일치가 지금 판만이라는 것이다: 배포 직후 창에는 옛 판(합산 밖)의 obs.disagree 가 섞여
// 있다 - 그 사례를 지금 판의 사례로 읽지 않게 응답의 recent 에 싣지 않는다. 못 읽는 본문도 싣지 않는다.
func TestObsShadowSummaryRecentIsTheCurrentVersion(t *testing.T) {
	s, st := newSvc(t)
	base := time.Now().UTC().Add(-time.Hour)
	for i, v := range []int{judge.ShadowVersion - 1, judge.ShadowVersion, judge.ShadowVersion - 1, judge.ShadowVersion} {
		at := base.Add(time.Duration(i) * time.Minute).Format("2006-01-02T15:04:05.000000Z")
		rawExec(t, st, `INSERT INTO event(at, project, kind, payload) VALUES ('`+at+`', 'p', '`+judge.EventObsDisagree+`', '{"v":1,"shadow_v":`+
			strconv.Itoa(v)+`,"axis":"head","class":"c`+strconv.Itoa(i)+`"}')`)
	}
	sum, err := s.ObsShadowSummary(ctx(), ObsShadowQuery{Project: "p", Days: 1, Until: time.Now().Add(time.Minute)})
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, r := range sum.Recent {
		if r.ShadowV != judge.ShadowVersion {
			t.Errorf("최근 불일치에 판 %d 사례 %+v", r.ShadowV, r)
		}
		got = append(got, r.Class)
	}
	if strings.Join(got, ",") != "c3,c1" {
		t.Fatalf("최근 불일치 %v - 지금 판 둘(새것부터 c3 · c1)이어야 한다", got)
	}
}
