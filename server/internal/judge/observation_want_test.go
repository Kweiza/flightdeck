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
	// 물을 자리는 상한이 있다.
	var many []TipCand
	for i := range 6 {
		many = append(many, remoteCand(fmt.Sprintf("m%d", i), fmt.Sprintf("%040x", i+1), 0))
	}
	if got := PickDefaultTip(many, nil); len(got.Ask) != model.ObsWantTipSlots {
		t.Errorf("여섯 후보의 물음 %d 개", len(got.Ask))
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

// tree_paths 는 정의 전부(가려진 것 포함)의 합집합이고, 정의가 없으면 칸이 없다. 끝이 없으면 조상 · 파일 물음이 없다.
func TestObsWantsTreePathsAndNoTip(t *testing.T) {
	plan := ObsWants(ObsWantInput{Machine: "me", Tip: TipPick{Status: TipNone}, Heads: []string{shaC},
		Scopes: [][]string{{"server", "docs"}, {"docs", "board"}}})
	if fmt.Sprint(plan.Out.TreePaths) != "[board docs server]" || len(plan.Out.Ancestry) != 0 || len(plan.Out.Files) != 0 || len(plan.Keys) != 0 {
		t.Errorf("%+v", plan)
	}
}
