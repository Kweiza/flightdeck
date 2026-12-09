package judge

import (
	"errors"
	"slices"
	"testing"
	"time"
)

func TestObsSeqComparesOnlyWithinOneCred(t *testing.T) {
	prev := &ObsSeqPrev{Cred: "c1", Seq: 90, BodySHA: "x"}
	for _, c := range []struct {
		name string
		prev *ObsSeqPrev
		cred string
		seq  int64
		sha  string
		want ObsSeqVerdict
	}{
		{"행 없음", nil, "c1", 1, "x", ObsSeqVerdict{Kind: SeqApply, NewGen: true}},
		{"다른 자격은 낮은 번호여도 새 세대", prev, "c2", 1, "y", ObsSeqVerdict{Kind: SeqApply, NewGen: true}},
		{"같은 자격 큰 번호", prev, "c1", 91, "y", ObsSeqVerdict{Kind: SeqApply}},
		{"같은 자격 작은 번호", prev, "c1", 89, "y", ObsSeqVerdict{Kind: SeqStale}},
		{"같은 번호 같은 지문", prev, "c1", 90, "x", ObsSeqVerdict{Kind: SeqUnchanged}},
		{"같은 번호 다른 지문", prev, "c1", 90, "y", ObsSeqVerdict{Kind: SeqConflict}},
	} {
		if got := ObsSeq(c.prev, c.cred, c.seq, c.sha); got != c.want {
			t.Errorf("%s: %+v(기대 %+v)", c.name, got, c.want)
		}
	}
}

func TestObsObservedAtSubtractsTheSendDelay(t *testing.T) {
	recv := time.Date(2026, 12, 1, 9, 0, 0, 0, time.UTC)
	if got := ObsObservedAt(recv, 1500); !got.Equal(recv.Add(-1500 * time.Millisecond)) {
		t.Fatalf("%v", got)
	}
}

func refusalCode(t *testing.T, err error) string {
	t.Helper()
	var r *ObsRefusal
	if !errors.As(err, &r) {
		t.Fatalf("관측 거절이 아니다: %v", err)
	}
	return r.Code
}

func TestObsWorktreePlan(t *testing.T) {
	a, b, c := ObsWorktree{Path: "/w/a"}, ObsWorktree{Path: "/w/b", IsMain: true}, ObsWorktree{Path: "/w/c"}
	have := []ObsWorktreeHave{
		{PathSHA: ObsPathSHA(a.Path), Path: a.Path, ContentSHA: ObsWorktreeSHA(a)}, // 그대로
		{PathSHA: ObsPathSHA(b.Path), Path: b.Path, ContentSHA: "old"},             // 내용 바뀜
		{PathSHA: ObsPathSHA("/w/gone"), Path: "/w/gone", ContentSHA: "old"},       // 빠짐
	}
	steps, kept, err := ObsWorktreePlan(have, []ObsWorktree{c, b, a})
	if err != nil || kept != 1 {
		t.Fatalf("kept %d, %v", kept, err)
	}
	ops := map[string]ObsOp{}
	var keys []string
	for _, s := range steps {
		ops[s.PathSHA] = s.Op
		keys = append(keys, s.PathSHA)
	}
	if !slices.IsSorted(keys) || len(steps) != 3 || ops[ObsPathSHA(b.Path)] != ObsUpdate || ops[ObsPathSHA(c.Path)] != ObsInsert ||
		ops[ObsPathSHA("/w/gone")] != ObsDelete {
		t.Fatalf("계획 %+v", steps)
	}
	if _, _, err := ObsWorktreePlan(nil, []ObsWorktree{a, {Path: "/w/a", Locked: true}}); refusalCode(t, err) != ObsPathDuplicate {
		t.Fatal(err)
	}
	clash := []ObsWorktreeHave{{PathSHA: ObsPathSHA(a.Path), Path: "/다른/경로", ContentSHA: "x"}}
	if _, _, err := ObsWorktreePlan(clash, []ObsWorktree{a}); refusalCode(t, err) != ObsPathCollision {
		t.Fatal(err)
	}
}

func TestObsWorktreeSHAFollowsEveryContentField(t *testing.T) {
	s := func(v string) *string { return &v }
	n := int64(1)
	base := ObsWorktree{Path: "/w", Errors: "{}"}
	seen := map[string]bool{ObsWorktreeSHA(base): true}
	for _, w := range []ObsWorktree{
		{Path: "/w2", Errors: "{}"}, {Path: "/w", IsMain: true, Errors: "{}"}, {Path: "/w", Detached: true, Errors: "{}"},
		{Path: "/w", Locked: true, Errors: "{}"}, {Path: "/w", Prunable: true, Errors: "{}"}, {Path: "/w", HeadSHA: s("h"), Errors: "{}"},
		{Path: "/w", Branch: s("b"), Errors: "{}"}, {Path: "/w", ForkSHA: s("f"), Errors: "{}"}, {Path: "/w", Ahead: &n, Errors: "{}"},
		{Path: "/w", Changed: s("{}"), Errors: "{}"}, {Path: "/w", Uncommitted: s("{}"), Errors: "{}"}, {Path: "/w", Tree: s("{}"), Errors: "{}"},
		{Path: "/w", Errors: "{\"x\":1}"}, {Path: "/w", Branch: s(""), Errors: "{}"}, // 빈 글과 NULL 은 다르다
	} {
		k := ObsWorktreeSHA(w)
		if seen[k] {
			t.Fatalf("다른 내용이 같은 지문: %+v", w)
		}
		seen[k] = true
	}
	if ObsWorktreeSHA(base) != ObsWorktreeSHA(ObsWorktree{Path: "/w", Errors: "{}"}) {
		t.Fatal("같은 내용이 다른 지문")
	}
}

func TestObsAnswerSet(t *testing.T) {
	s := func(v string) *string { return &v }
	x := ObsKey{Kind: ObsKindAncestry, A: "aa", B: "bb"}
	y := ObsKey{Kind: ObsKindFile, A: "aa", B: ".flightdeck.yaml"}
	got, err := ObsAnswerSet([]ObsAnswer{{ObsKey: y, Error: s("too_large")}, {ObsKey: x, Result: s("ancestor")}, {ObsKey: x, Result: s("ancestor")}})
	if err != nil || len(got) != 2 || got[0].ObsKey != x || got[1].ObsKey != y {
		t.Fatalf("%+v %v", got, err)
	}
	if _, err := ObsAnswerSet([]ObsAnswer{{ObsKey: x, Result: s("ancestor")}, {ObsKey: x, Result: s("not-ancestor")}}); refusalCode(t, err) != ObsAnswerConflict {
		t.Fatal(err)
	}
	if _, err := ObsAnswerSet([]ObsAnswer{{ObsKey: y, ContentB64: s("YQ==")}, {ObsKey: y, Error: s("not_in_ref")}}); refusalCode(t, err) != ObsAnswerConflict {
		t.Fatal(err)
	}
	for _, bad := range []ObsAnswer{{ObsKey: x}, {ObsKey: x, Result: s("ancestor"), Error: s("too_large")}, {ObsKey: x, Error: s("too_large")},
		{ObsKey: y, Result: s("ancestor")}} {
		if _, err := ObsAnswerSet([]ObsAnswer{bad}); refusalCode(t, err) != ObsAnswerShape {
			t.Fatalf("%+v: %v", bad, err)
		}
	}
}

func TestObsAnswersIssuedKeepsOnlyLiveWants(t *testing.T) {
	s := func(v string) *string { return &v }
	now := time.Date(2026, 12, 1, 9, 0, 0, 0, time.UTC)
	live := ObsKey{Kind: ObsKindAncestry, A: "a1", B: "b"}
	edge := ObsKey{Kind: ObsKindAncestry, A: "a2", B: "b"}
	old := ObsKey{Kind: ObsKindAncestry, A: "a3", B: "b"}
	none := ObsKey{Kind: ObsKindAncestry, A: "a4", B: "b"}
	wants := []ObsWant{{ObsKey: live, ExpiresAt: now.Add(time.Second)}, {ObsKey: edge, ExpiresAt: now}, {ObsKey: old, ExpiresAt: now.Add(-time.Minute)}}
	var in []ObsAnswer
	for _, k := range []ObsKey{live, edge, old, none} {
		in = append(in, ObsAnswer{ObsKey: k, Result: s("ancestor")})
	}
	kept, dropped := ObsAnswersIssued(in, wants, now)
	if len(kept) != 1 || kept[0].ObsKey != live || dropped[ObsDropExpired] != 2 || dropped[ObsDropNotIssued] != 1 {
		t.Fatalf("남김 %+v 버림 %v", kept, dropped)
	}
}
