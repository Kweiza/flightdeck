package judge

import (
	"fmt"
	"slices"
	"testing"
	"time"

	"github.com/kweiza/flightdeck/internal/model"
)

var tipT0 = time.Date(2026, 12, 1, 9, 0, 0, 0, time.UTC)

// remoteCand 는 origin/main 원격 끝 sha 를 fetchedAgo 전에 받은 기기 m 의 보고다(받은 시각 tipT0).
func remoteCand(m, sha string, fetchedAgo time.Duration) TipCand {
	return TipCand{Machine: m, Name: "main", Remote: strp("origin"), RemoteSHA: strp(sha),
		FetchedAt: strp(tipT0.Add(-fetchedAgo).Format(time.RFC3339Nano)), Received: tipT0}
}

func anc(m, a, b, r string) TipAnswer {
	return TipAnswer{Machine: m, Key: ObsKey{ObsKindAncestry, a, b}, Result: r}
}

func TestPickDefaultTip(t *testing.T) {
	localNew := TipCand{Machine: "m3", Name: "main", LocalSHA: strp(shaD), Received: tipT0.Add(time.Hour)}
	cases := []struct {
		name    string
		cands   []TipCand
		answers []TipAnswer
		sha     string
		status  string
		from    string
		ask     int
	}{
		{"후보 없음", nil, nil, "", TipNone, "", 0},
		{"원격이 더 새 로컬을 이긴다", []TipCand{remoteCand("m1", shaA, time.Hour), localNew}, nil, shaA, TipOK, TipFromRemote, 0},
		{"원격이 없을 때만 로컬", []TipCand{localNew, {Machine: "m1", Name: "main", Remote: strp("origin"), RemoteSHA: strp(shaA)}},
			nil, shaD, TipOK, TipFromLocal, 0},
		{"미래 fetched_at 은 받은 시각으로 묶인다(묶지 않으면 b 가 앞선다)", []TipCand{remoteCand("m1", shaB, -time.Hour), remoteCand("m2", shaA, 0)},
			[]TipAnswer{}, shaA, TipUnknown, TipFromRemote, 2},
		{"동률은 sha 사전순", []TipCand{remoteCand("m2", shaB, 0), remoteCand("m1", shaA, 0)}, nil, shaA, TipUnknown, TipFromRemote, 2},
		{"다른 원격 이름은 비교하지 않는다", []TipCand{remoteCand("m1", shaA, 0),
			{Machine: "m2", Name: "main", Remote: strp("upstream"), RemoteSHA: strp(shaB), FetchedAt: strp(tipT0.Add(-time.Hour).Format(time.RFC3339)), Received: tipT0}},
			nil, shaA, TipOK, TipFromRemote, 0},
		{"뒤 값이 자손이면 그것", []TipCand{remoteCand("m1", shaA, 0), remoteCand("m2", shaB, time.Minute)},
			[]TipAnswer{anc("m1", shaA, shaB, model.ObsAncestor)}, shaB, TipOK, TipFromRemote, 0},
		{"두 방향 모두 아니면 diverged", []TipCand{remoteCand("m1", shaA, 0), remoteCand("m2", shaB, time.Minute)},
			[]TipAnswer{anc("m1", shaA, shaB, model.ObsNotAncestor), anc("m2", shaB, shaA, model.ObsNotAncestor)}, shaA, TipDiverged, TipFromRemote, 0},
		{"한 방향만 not-ancestor 면 unknown", []TipCand{remoteCand("m1", shaA, 0), remoteCand("m2", shaB, time.Minute)},
			[]TipAnswer{anc("m1", shaA, shaB, model.ObsNotAncestor)}, shaA, TipUnknown, TipFromRemote, 1},
		{"무리 밖 기기의 답은 안 쓴다", []TipCand{remoteCand("m1", shaA, 0), remoteCand("m2", shaB, time.Minute)},
			[]TipAnswer{anc("m9", shaA, shaB, model.ObsAncestor)}, shaA, TipUnknown, TipFromRemote, 2},
		{"엇갈린 답은 모름 - 다시 묻지 않는다(접지 않으면 뒤 답 ancestor 로 b 가 선다)", []TipCand{remoteCand("m1", shaA, 0), remoteCand("m2", shaB, time.Minute)},
			[]TipAnswer{anc("m2", shaA, shaB, model.ObsNotAncestor), anc("m1", shaA, shaB, model.ObsAncestor)}, shaA, TipUnknown, TipFromRemote, 1},
		{"셋: 사슬 끝이 자손", []TipCand{remoteCand("m1", shaA, 0), remoteCand("m2", shaB, time.Minute), remoteCand("m3", shaC, 2*time.Minute)},
			[]TipAnswer{anc("m1", shaA, shaC, model.ObsAncestor), anc("m2", shaB, shaC, model.ObsAncestor)}, shaC, TipOK, TipFromRemote, 0},
		{"셋: 모자라면 빈 방향을 다 묻는다", []TipCand{remoteCand("m1", shaA, 0), remoteCand("m2", shaB, time.Minute), remoteCand("m3", shaC, 2*time.Minute)},
			nil, shaA, TipUnknown, TipFromRemote, 6},
		{"셋: A · B 가 서로 조상이 아니어도 C 가 둘을 합쳤을 수 있으면 unknown - C 쪽만 묻는다",
			[]TipCand{remoteCand("m1", shaA, 0), remoteCand("m2", shaB, time.Minute), remoteCand("m3", shaC, 2*time.Minute)},
			[]TipAnswer{anc("m1", shaA, shaB, model.ObsNotAncestor), anc("m2", shaB, shaA, model.ObsNotAncestor)}, shaA, TipUnknown, TipFromRemote, 2},
		{"셋: 어느 값도 공통 자손일 수 없으면 diverged",
			[]TipCand{remoteCand("m1", shaA, 0), remoteCand("m2", shaB, time.Minute), remoteCand("m3", shaC, 2*time.Minute)},
			[]TipAnswer{anc("m1", shaA, shaB, model.ObsNotAncestor), anc("m2", shaB, shaA, model.ObsNotAncestor),
				anc("m3", shaA, shaC, model.ObsNotAncestor)}, shaA, TipDiverged, TipFromRemote, 0},
		{"빠른 시계의 fetched_at 은 서버 시계로 옮겨 잰다(안 옮기면 받은 시각으로 묶여 a 가 앞선다)",
			[]TipCand{skewed(remoteCand("m1", shaA, -90*time.Minute), 2*time.Hour), remoteCand("m2", shaB, 10*time.Minute)},
			nil, shaB, TipUnknown, TipFromRemote, 2},
		{"느린 시계의 fetched_at 도 서버 시계로 옮겨 잰다(안 옮기면 b 가 앞선다)",
			[]TipCand{skewed(remoteCand("m1", shaA, 2*time.Hour+5*time.Minute), -2*time.Hour), remoteCand("m2", shaB, 10*time.Minute)},
			nil, shaA, TipUnknown, TipFromRemote, 2},
	}
	for _, c := range cases {
		got := PickDefaultTip(c.cands, c.answers)
		if got.SHA != c.sha || got.Status != c.status || got.From != c.from || len(got.Ask) != c.ask {
			t.Errorf("%s: %+v (want sha %.6s status %s from %s ask %d)", c.name, got, c.sha, c.status, c.from, c.ask)
		}
	}
	// 같은 입력은 순서와 무관하게 같은 결과다.
	in := []TipCand{remoteCand("m3", shaC, 0), remoteCand("m1", shaA, 0), remoteCand("m2", shaB, 0)}
	a := PickDefaultTip(in, nil)
	slices.Reverse(in)
	if b := PickDefaultTip(in, nil); fmt.Sprint(a) != fmt.Sprint(b) {
		t.Errorf("입력 순서가 결과를 바꿨다: %+v / %+v", a, b)
	}
	// 고른 값의 시각은 그 값을 보고한 가장 늦은 시각이다(맨 앞 후보의 시각이 아니다).
	if got := PickDefaultTip([]TipCand{remoteCand("m1", shaA, 0), remoteCand("m2", shaB, time.Minute), remoteCand("m3", shaB, 3*time.Minute)},
		[]TipAnswer{anc("m1", shaA, shaB, model.ObsAncestor)}); got.SHA != shaB || !got.At.Equal(tipT0.Add(-time.Minute)) {
		t.Errorf("자손을 고른 시각 %+v", got)
	}
	if got := PickDefaultTip([]TipCand{remoteCand("m1", shaA, 0)}, nil); !got.At.Equal(tipT0) {
		t.Errorf("값 하나의 시각 %+v", got)
	}
}

// skewed 는 기기 시계가 서버보다 ahead 만큼 빠른 기기의 보고로 바꾼다 - fetched_at · 기기 채집 시각이 둘 다 그만큼 빠르다.
func skewed(c TipCand, ahead time.Duration) TipCand {
	c.Observed = tipT0
	c.DeviceAt = tipT0.Add(ahead)
	return c
}

// 셋 이상 연속: A · B 가 서로 조상이 아니라고 답한 뒤에도 C 를 묻고, C 쪽 답이 오면 ok(C) 다.
func TestPickDefaultTipAsksTheMergeCandidateThenSettles(t *testing.T) {
	cands := []TipCand{remoteCand("m1", shaA, 0), remoteCand("m2", shaB, time.Minute), remoteCand("m3", shaC, 2*time.Minute)}
	answers := []TipAnswer{anc("m1", shaA, shaB, model.ObsNotAncestor), anc("m2", shaB, shaA, model.ObsNotAncestor)}
	first := PickDefaultTip(cands, answers)
	want := []ObsKey{{ObsKindAncestry, shaA, shaC}, {ObsKindAncestry, shaB, shaC}}
	if first.Status != TipUnknown || !slices.Equal(first.Ask, want) {
		t.Fatalf("첫 회차 %+v(물을 것 %v)", first, want)
	}
	plan := ObsWants(ObsWantInput{Machine: "m3", Tip: first})
	if len(plan.Out.Ancestry) != 2 || plan.Out.Ancestry[0].SHA != shaA || plan.Out.Ancestry[0].TipSHA != shaC {
		t.Fatalf("C 를 묻는 want %+v", plan.Out.Ancestry)
	}
	answers = append(answers, anc("m3", shaA, shaC, model.ObsAncestor), anc("m3", shaB, shaC, model.ObsAncestor))
	if got := PickDefaultTip(cands, answers); got.Status != TipOK || got.SHA != shaC || len(got.Ask) != 0 ||
		!got.At.Equal(tipT0.Add(-2*time.Minute)) {
		t.Fatalf("C 답 뒤 %+v", got)
	}
}

// 끝 비교 물음은 고르는 자리에서 자르지 않는다 - 이 기기가 이번에 bad-ref 라 답한 쌍을 뒤로 민 **뒤에** 예약 자리 상한(8)을 건다. 앞 열쇠
// 여덟이 다 뒤로 밀려도 나머지 쌍이 그 자리에 들고, 뒤로 민 것은 다음 회차에 다시 나온다.
func TestTipAsksAreCappedAfterFiltering(t *testing.T) {
	var many []TipCand
	for i := range 6 {
		many = append(many, remoteCand(fmt.Sprintf("m%d", i), fmt.Sprintf("%040x", i+1), 0))
	}
	tip := PickDefaultTip(many, nil)
	if len(tip.Ask) != 30 || !slices.IsSortedFunc(tip.Ask, CompareObsKey) {
		t.Fatalf("여섯 후보의 물음 %d 개(기대 30, 열쇠 순)", len(tip.Ask))
	}
	back := map[ObsKey]bool{}
	for _, k := range tip.Ask[:model.ObsWantTipSlots] {
		back[k] = true
	}
	plan := ObsWants(ObsWantInput{Machine: "m0", Tip: tip, Unstored: back})
	if len(plan.Out.Ancestry) != model.ObsWantTipSlots {
		t.Fatalf("끝 비교 자리 %d 개", len(plan.Out.Ancestry))
	}
	for _, w := range plan.Out.Ancestry {
		if back[ObsKey{ObsKindAncestry, w.SHA, w.TipSHA}] {
			t.Errorf("뒤로 민 쌍이 자리를 차지했다(거르기 앞에서 잘랐다): %+v", w)
		}
	}
}

// 끝 비교 자리는 먼저 잡는다 - 선행 sha 가 100 개여도 끝 쌍이 나온다. 이미 답한 것은 안 묻고, 이번 bad-ref 는 뒤로 민다.
func TestObsWantsReservesTipSlots(t *testing.T) {
	tip := PickDefaultTip([]TipCand{remoteCand("me", shaA, 0), remoteCand("m2", shaB, time.Minute)}, nil)
	var deps []string
	for i := range 100 {
		deps = append(deps, fmt.Sprintf("%040x", i+16))
	}
	answered := ObsKey{ObsKindAncestry, deps[0], shaA}
	back := ObsKey{ObsKindAncestry, deps[1], shaA}
	plan := ObsWants(ObsWantInput{Machine: "me", Tip: tip, Deps: deps, Heads: []string{shaC},
		Answered: map[ObsKey]bool{answered: true}, Unstored: map[ObsKey]bool{back: true}})
	got := plan.Out.Ancestry
	if len(got) != model.ObsAncestryMax {
		t.Fatalf("ancestry %d 개", len(got))
	}
	if got[0].SHA != shaA || got[0].TipSHA != shaB || got[1].SHA != shaB || got[1].TipSHA != shaA {
		t.Errorf("끝 비교 쌍이 앞에 없다: %+v", got[:2])
	}
	if got[2].SHA != shaC || got[2].Tip != "origin/main" {
		t.Errorf("워크트리 head 가 둘째 자리가 아니다: %+v", got[2])
	}
	for _, w := range got {
		if w.SHA == answered.A || w.SHA == back.A {
			t.Errorf("답한 물음이나 뒤로 민 물음이 앞 64 자리에 들었다: %+v", w)
		}
	}
	if len(plan.Out.Files) != 1 || plan.Out.Files[0].Commit != shaA || plan.Out.TreePaths != nil {
		t.Errorf("files %+v tree_paths %v", plan.Out.Files, plan.Out.TreePaths)
	}
	if !slices.IsSortedFunc(plan.Keys, CompareObsKey) || len(plan.Keys) != model.ObsAncestryMax+1 {
		t.Errorf("발급 열쇠 %d 개", len(plan.Keys))
	}
	// 비교 무리 밖 기기에는 끝 쌍을 묻지 않는다(그 답은 쓰지 않는다).
	if other := ObsWants(ObsWantInput{Machine: "m9", Tip: tip}); len(other.Out.Ancestry) != 0 {
		t.Errorf("무리 밖 기기에 끝 쌍 %+v", other.Out.Ancestry)
	}
	// 끝 쌍은 이번 요청에서 뒤로 밀렸어도 예약 자리 안에 남아, 다른 물음 64 개에 밀려 굶지 않는다.
	tipBack := ObsWants(ObsWantInput{Machine: "me", Tip: tip, Deps: deps,
		Unstored: map[ObsKey]bool{{ObsKindAncestry, shaA, shaB}: true}})
	if a := tipBack.Out.Ancestry; len(a) != model.ObsAncestryMax || a[0].SHA != shaB || a[1].SHA != shaA || a[1].TipSHA != shaB {
		t.Errorf("뒤로 민 끝 쌍이 예약 자리에서 빠졌다: %+v", a[:2])
	}
	// 뒤로 민 것은 자리가 남으면 나온다.
	few := ObsWants(ObsWantInput{Machine: "x", Tip: tip, Deps: deps[:3], Unstored: map[ObsKey]bool{back: true}})
	if n := len(few.Out.Ancestry); n != 3 || few.Out.Ancestry[2].SHA != back.A {
		t.Errorf("뒤로 민 물음 %+v", few.Out.Ancestry)
	}
}

// 원격 랜딩 보고 물음(④ - 표시 재료)은 업무 물음(끝 비교 · head · 선행 - 뒤로 민 것까지)이 자리를 다 쓴 뒤 남은 자리만 쓴다. 사전순으로
// 앞선 랜딩 sha 도 선행을 밀어내지 않고, 자리가 남으면 끝에 붙는다.
func TestObsWantsLandedOnlyTakesLeftoverSlots(t *testing.T) {
	tip := PickDefaultTip([]TipCand{remoteCand("me", shaA, 0)}, nil)
	landed := []string{fmt.Sprintf("%040x", 1), fmt.Sprintf("%040x", 2)} // 어떤 선행보다 사전순으로 앞선다
	var deps []string
	for i := range model.ObsAncestryMax {
		deps = append(deps, fmt.Sprintf("%040x", i+16))
	}
	back := ObsKey{ObsKindAncestry, deps[0], shaA}
	full := ObsWants(ObsWantInput{Machine: "me", Tip: tip, Deps: deps, Landed: landed, Unstored: map[ObsKey]bool{back: true}})
	if a := full.Out.Ancestry; len(a) != model.ObsAncestryMax || a[len(a)-1].SHA != back.A {
		t.Fatalf("선행이 상한에 닿았는데 자리가 %d 개 · 끝 %+v", len(a), a[len(a)-1])
	}
	for _, w := range full.Out.Ancestry {
		if slices.Contains(landed, w.SHA) {
			t.Errorf("랜딩 물음이 업무 물음을 밀어냈다: %+v", w)
		}
	}
	few := ObsWants(ObsWantInput{Machine: "me", Tip: tip, Deps: deps[:2], Landed: append(landed, deps[0])})
	if a := few.Out.Ancestry; len(a) != 4 || a[0].SHA != deps[0] || a[1].SHA != deps[1] || a[2].SHA != landed[0] || a[3].SHA != landed[1] ||
		a[3].TipSHA != shaA || a[3].Tip != "origin/main" {
		t.Errorf("자리가 남을 때 랜딩 물음 = %+v(기대: 선행 둘 뒤에 랜딩 둘, 선행과 겹친 것은 한 번)", a)
	}
}

// tree_paths 는 정의 전부(가려진 것 포함)의 합집합이고, 정의가 없으면 칸이 없다. 끝이 없으면 조상 · 파일 물음이 없다.
func TestObsWantsTreePathsAndNoTip(t *testing.T) {
	plan := ObsWants(ObsWantInput{Machine: "me", Tip: TipPick{Status: TipNone}, Heads: []string{shaC},
		Scopes: [][]string{{"server", "docs"}, {"docs", "board"}}})
	if fmt.Sprint(plan.Out.TreePaths) != "[board docs server]" || len(plan.Out.Ancestry) != 0 || len(plan.Out.Files) != 0 || len(plan.Keys) != 0 {
		t.Errorf("%+v", plan)
	}
	// 다음 관측 간격은 두 갈래다(살아 있는 세션 여부는 store 의 TestObsWantSourcesAndOrder 가 원장으로 잰다).
	if ObsNextAfter(true) != model.ObsNextActiveS || ObsNextAfter(false) != model.ObsNextIdleS || model.ObsNextActiveS == model.ObsNextIdleS {
		t.Errorf("next_after_s %d / %d", ObsNextAfter(true), ObsNextAfter(false))
	}
}
