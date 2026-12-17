package service

import (
	"context"
	"errors"
	"maps"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/kweiza/flightdeck/internal/auth"
	"github.com/kweiza/flightdeck/internal/gitreader"
	"github.com/kweiza/flightdeck/internal/judge"
	"github.com/kweiza/flightdeck/internal/model"
	"github.com/kweiza/flightdeck/internal/store"
	"github.com/kweiza/flightdeck/internal/store/storetest/freshstore"
)

// 관측 리더(obs_reader.go)의 시험: 읽는 길 판정(순수), 관측 스냅숏으로 답하는 GitReader, 관측 → 마운트 물러나기, 카드 몫의 기기 상태,
// 그리고 서비스 배선 - 소유자 밖 기기의 세션 · 카드가 소유자 마운트를 한 번도 안 읽는가.

func TestJudgeGitRoute(t *testing.T) {
	cases := []struct {
		on, owner, mount, obs bool
		want                  GitRoute
	}{
		// 소유자 밖 기기: 관측만 - 깃발 · 마운트와 무관하게 마운트로 안 간다.
		{false, false, true, false, RouteNone},
		{true, false, true, false, RouteNone},
		{false, false, true, true, RouteObserved},
		{true, false, false, true, RouteObserved},
		// 마운트 주인 길: 깃발 끔 - 마운트가 있으면 마운트(지금 운영), 없으면 관측.
		{false, true, true, true, RouteMount},
		{false, true, true, false, RouteMount},
		{false, true, false, true, RouteObserved},
		{false, true, false, false, RouteNone},
		// 깃발 켬 - 관측이 있으면 관측, 없으면 마운트.
		{true, true, true, true, RouteObserved},
		{true, true, true, false, RouteMount},
		{true, true, false, false, RouteNone},
	}
	for _, c := range cases {
		if got := JudgeGitRoute(c.on, c.owner, c.mount, c.obs); got != c.want {
			t.Errorf("JudgeGitRoute(깃발 %v, 주인 %v, 마운트 %v, 관측 %v) = %v, 기대 %v", c.on, c.owner, c.mount, c.obs, got, c.want)
		}
	}
	if !machineMountHost("m0", "", false, "owner", "") || !machineMountHost("m", "owner", true, "owner", "m") ||
		!machineMountHost("m-legacy", "owner", false, "owner", "m") || machineMountHost("m2", "owner", true, "owner", "m") ||
		machineMountHost("m", "owner", true, "owner", "") || machineMountHost("m", "a1", true, "owner", "m") ||
		machineMountHost("m", "a1", false, "owner", "m") || machineMountHost("m", "a1", true, "", "m") {
		t.Fatal("machineMountHost: 계정 없는 옛 머신 · 소유자 계정의 토큰 없는 옛 행 · 소유자 계정의 마운트 기기만 주인 길이고, 같은 계정의 다른 토큰 기기 · 다른 계정 · 소유자를 모르는 계정 기기는 주인 길이 아니다")
	}
}

func sha(n byte) string { return strings.Repeat(string('a'+n), 40) }

func sp(v string) *string { return &v }

// obsRow 는 기본 브랜치 끝 sha(0) 위의 워크트리 둘(feat: head sha(1) · fork sha(2), 메인)의 관측 행이다.
func obsRow(now time.Time, age time.Duration) store.ObsShadowRepo {
	ahead := int64(3)
	return store.ObsShadowRepo{Machine: "m2", ReceivedAt: now.Add(-age), ObservedAt: now.Add(-age), LastSeen: now.Add(-age),
		DefaultName: "main", DefaultLocalSHA: sp(sha(0)),
		DefaultTree: sp(`{"commit":"` + sha(0) + `","top":["a","b"],"top_truncated":false,"present":{"web/":true,"gone/":false}}`),
		Worktrees: []judge.ObsWorktree{
			{Path: "/w/main", IsMain: true, HeadSHA: sp(sha(0)), Branch: sp("main"), Uncommitted: sp(`{"paths":[],"delta":{},"truncated":false}`)},
			{Path: "/w/feat", HeadSHA: sp(sha(1)), Branch: sp("feat"), ForkSHA: sp(sha(2)), Ahead: &ahead,
				Changed:     sp(`{"paths":["a.go","b.go"],"delta":{"a.go":{"add":3,"del":1}},"truncated":false}`),
				Uncommitted: sp(`{"paths":["c.go"],"delta":{},"truncated":true}`)},
			{Path: "/w/broken", HeadSHA: sp(sha(3)), Branch: sp("broken"), Errors: `{"uncommitted":"git_failed"}`},
		}}
}

func TestObsReaderAnswersFromTheSnapshot(t *testing.T) {
	now := time.Date(2026, 12, 1, 9, 0, 0, 0, time.UTC)
	r := newObsReader("m2", "main", obsRow(now, 10*time.Second), true, now)
	bg := context.Background()

	if tip, err := r.BranchTip(bg, "main"); err != nil || tip != sha(0) {
		t.Fatalf("기본 브랜치 끝 %q err=%v", tip, err)
	}
	if tip, err := r.BranchTip(bg, "feat"); err != nil || tip != sha(1) {
		t.Fatalf("워크트리 브랜치 끝 %q err=%v", tip, err)
	}
	wts, err := r.Worktrees(bg)
	if err != nil || len(wts) != 3 || wts[1].ShortBranch() != "feat" || wts[1].HEAD != sha(1) {
		t.Fatalf("워크트리 목록 %+v err=%v", wts, err)
	}
	if fork, err := r.MergeBase(bg, sha(0), sha(1)); err != nil || fork != sha(2) {
		t.Fatalf("갈래 지점 %q err=%v", fork, err)
	}
	if fork, err := r.MergeBase(bg, sha(1), sha(0)); err != nil || fork != sha(2) {
		t.Fatalf("갈래 지점(순서 바꿈) %q err=%v", fork, err)
	}
	paths, delta, err := r.ChangedPaths(bg, sha(2), sha(1))
	if err != nil || !slices.Equal(paths, []string{"a.go", "b.go"}) || delta["a.go"] != (model.LineDelta{Added: 3, Removed: 1}) {
		t.Fatalf("변경 경로 %v %v err=%v", paths, delta, err)
	}
	if a, _, err := r.AheadBehind(bg, sha(1), sha(0)); err != nil || a != 3 {
		t.Fatalf("ahead %d err=%v", a, err)
	}
	// 잘린 축: 목록과 함께 잘림 오류 - 「없음」으로 접지 않는다.
	unc, err := r.UncommittedPaths(bg, "/w/feat/")
	if !obsTruncated(err) || !slices.Equal(unc, []string{"c.go"}) {
		t.Fatalf("잘린 미커밋 %v err=%v - 목록 + 잘림 오류여야 한다", unc, err)
	}
	// 축 오류: 기기가 올린 사유 코드.
	var ae *ObsAxisError
	if _, err := r.UncommittedPaths(bg, "/w/broken"); !errors.As(err, &ae) || ae.Code != "git_failed" {
		t.Fatalf("축 오류 err=%v", err)
	}
	// 나무 사실: 물은 경로 가운데 관측이 답한 것만 - 키 없음은 미확인.
	tf, err := r.TreeFacts(bg, sha(0), []string{"web/", "gone/", "new/"})
	if err != nil || tf.Source != model.TreeSourceObserved || tf.Immutable() || len(tf.Top) != 2 {
		t.Fatalf("나무 사실 %+v err=%v", tf, err)
	}
	if v, ok := tf.Present["web/"]; !ok || !v {
		t.Fatalf("있음 답 %v", tf.Present)
	}
	if v, ok := tf.Present["gone/"]; !ok || v {
		t.Fatalf("없음 답 %v", tf.Present)
	}
	if _, ok := tf.Present["new/"]; ok {
		t.Fatal("관측이 안 답한 경로가 Present 에 실렸다 - 키 없음(미확인)이어야 한다")
	}

	// 관측에 없는 물음은 모두 관측 없음(model.ErrNotObserved)이고 나이를 말한다.
	misses := []error{}
	_, err = r.MergeBase(bg, sha(0), sha(9))
	misses = append(misses, err)
	_, _, err = r.ChangedPaths(bg, sha(0), sha(1))
	misses = append(misses, err)
	_, err = r.UncommittedPaths(bg, "/w/elsewhere")
	misses = append(misses, err)
	_, err = r.FileAt(bg, "main", ".flightdeck.yaml")
	misses = append(misses, err)
	_, err = r.Ancestry(bg, sha(1), sha(0))
	misses = append(misses, err)
	for i, err := range misses {
		var ne *ObsNotObservedError
		if !errors.Is(err, model.ErrNotObserved) || !errors.As(err, &ne) || !ne.HasRow || ne.Age != 10*time.Second {
			t.Errorf("%d번째 물음: 관측 없음(나이 10초)이어야 한다: %v", i, err)
		}
	}
	for _, err := range []error{
		func() error { _, err := r.TreeFacts(bg, sha(5), nil); return err }(),
		func() error { _, err := r.RenamedPaths(bg, sha(0), sha(1)); return err }(),
		func() error { _, err := r.BoundedMergeBase(bg, sha(0), sha(9)); return err }(),
	} {
		if model.TreeErrCode(err) != model.TreeErrNotObserved {
			t.Errorf("나무 쪽 물음의 사유 코드가 not_observed 가 아니다: %v", err)
		}
	}
	// 행 없는 리더: 모든 물음이 「관측 없음」(HasRow 거짓).
	empty := newObsReader("m3", "main", store.ObsShadowRepo{}, false, now)
	var ne *ObsNotObservedError
	if _, err := empty.Refs(bg); !errors.As(err, &ne) || ne.HasRow || !strings.Contains(err.Error(), "관측 없음") {
		t.Fatalf("행 없는 리더 %v", err)
	}
}

// mountTally 은 부른 횟수를 세는 마운트 리더다(세는 두 물음만 답한다).
type mountTally struct {
	GitReader // 부르지 않는 물음은 nil(부르면 시험이 터진다)
	n         *int
}

func (c mountTally) Refs(ctx context.Context) ([]model.RefState, error) {
	*c.n++
	return []model.RefState{{Ref: "main", SHA: sha(7)}}, nil
}

func (c mountTally) UncommittedPaths(ctx context.Context, wt string) ([]string, error) {
	*c.n++
	return []string{"mount.go"}, nil
}

func TestFallbackReaderAsksTheMountOnlyWhenNotObserved(t *testing.T) {
	now := time.Date(2026, 12, 1, 9, 0, 0, 0, time.UTC)
	n := 0
	f := fallbackReader{obs: newObsReader("m2", "main", obsRow(now, 0), true, now), mount: mountTally{n: &n}}
	bg := context.Background()
	if refs, err := f.Refs(bg); err != nil || refs[0].SHA != sha(0) || n != 0 {
		t.Fatalf("관측이 답하면 마운트를 안 부른다: %v err=%v 마운트 %d회", refs, err, n)
	}
	if p, err := f.UncommittedPaths(bg, "/w/elsewhere"); err != nil || !slices.Equal(p, []string{"mount.go"}) || n != 1 {
		t.Fatalf("관측 없음이면 마운트: %v err=%v 마운트 %d회", p, err, n)
	}
	// 잘림 · 축 오류는 관측의 사실이다 - 마운트로 덮지 않는다.
	if _, err := f.UncommittedPaths(bg, "/w/feat"); !obsTruncated(err) || n != 1 {
		t.Fatalf("잘림을 마운트로 덮었다: err=%v 마운트 %d회", err, n)
	}
	if _, err := f.UncommittedPaths(bg, "/w/broken"); err == nil || n != 1 {
		t.Fatalf("축 오류를 마운트로 덮었다: err=%v 마운트 %d회", err, n)
	}
}

func TestReadObsCardStates(t *testing.T) {
	now := time.Date(2026, 12, 1, 9, 0, 0, 0, time.UTC)
	bg := context.Background()
	// 신선: 축을 그대로 쓰고, 잘린 미커밋은 unknown/truncated 다.
	c := readObsCard(bg, newObsReader("m2", "main", obsRow(now, 30*time.Second), true, now), "/w/feat", true, nil)
	if !c.known || c.branch != "feat" || !c.hasBranch || c.f.pathsErr != nil || !slices.Equal(c.f.paths, []string{"a.go", "b.go"}) {
		t.Fatalf("신선 카드 %+v", c)
	}
	if c.fresh.State != judge.DevUnknown || c.fresh.Why != judge.WhyTruncated || c.fresh.AgeS == nil || *c.fresh.AgeS != 30 {
		t.Fatalf("잘린 축의 기기 몫 %+v - unknown/truncated(30초)여야 한다", c.fresh)
	}
	if !obsTruncated(c.sn.pathsErr) || !slices.Equal(c.sn.paths, []string{"c.go"}) {
		t.Fatalf("잘린 축의 목록을 버렸다 %+v", c.sn)
	}
	// 깨끗한 메인 워크트리는 신선이다.
	if m := readObsCard(bg, newObsReader("m2", "main", obsRow(now, 30*time.Second), true, now), "/w/main", true, nil); m.fresh.State != judge.DevFresh {
		t.Fatalf("메인 워크트리 %+v - 신선이어야 한다", m.fresh)
	}
	// 낡음 + 그 뒤 기기 말 없음 + 허브가 그 뒤 연결을 못 봄 → 조용함: 마지막 관측을 기준으로 쓴다.
	hub := &judge.HubStreams{Born: now.Add(-24 * time.Hour)}
	q := readObsCard(bg, newObsReader("m2", "main", obsRow(now, 6*time.Hour), true, now), "/w/main", false, hub)
	if q.fresh.State != judge.DevQuiet || q.sn.pathsErr != nil {
		t.Fatalf("조용한 기기 %+v %+v - quiet 이고 축은 그대로여야 한다", q.fresh, q.sn)
	}
	// 낡음 + 허브를 모름 → 미확인: 낡은 축을 지금 사실로 안 쓴다.
	u := readObsCard(bg, newObsReader("m2", "main", obsRow(now, 6*time.Minute), true, now), "/w/feat", true, nil)
	if u.fresh.State != judge.DevUnknown || u.fresh.Why != judge.WhyUnseen || !errors.Is(u.sn.pathsErr, model.ErrNotObserved) ||
		!errors.Is(u.f.pathsErr, model.ErrNotObserved) || u.f.paths != nil {
		t.Fatalf("낡은 기기 %+v · 축 %+v %+v - 미확인이고 축은 관측 없음이어야 한다", u.fresh, u.sn, u.f)
	}
	// 관측에 없는 워크트리: 미확인(축 오류) - 경로 축은 관측 없음.
	g := readObsCard(bg, newObsReader("m2", "main", obsRow(now, time.Second), true, now), "/w/elsewhere", true, nil)
	if g.known || g.fresh.State != judge.DevUnknown || !errors.Is(g.sn.pathsErr, model.ErrNotObserved) {
		t.Fatalf("관측에 없는 워크트리 %+v", g)
	}
}

// obsFix 는 서비스 배선 시험 한 벌이다: 실 저장소 repo(브랜치 feat 의 워크트리 wt)를 마운트로 둔 프로젝트 p, 소유자 밖 계정의 기기 m2.
// 마운트 리더는 부른 저장소 경로를 센다.
type obsFix struct {
	s        *Service
	st       *store.Store
	clk      *shadowClock
	repo, wt string
	bootWT   string          // 기기 m2 의 행을 만든 옛 열기의 워크트리(그 세션도 창 안에 있다)
	other    context.Context // 소유자 밖 계정(member)의 기기 m2
	roots    []string        // 프로젝트 p 의 지문(저장소의 루트 커밋) - 소유자 밖 기기의 열기가 싣는다(judge.JudgeSessionRepo)
	mounts   *int
}

func newObsFix(t *testing.T, opts ...Option) *obsFix {
	t.Helper()
	repo, wt := newRepoWithWorktree(t, "feat")
	st, _ := freshstore.OpenOn(t, freshstore.Postgres, nil)
	clk := &shadowClock{}
	clk.at.Store(time.Date(2026, 12, 1, 9, 0, 0, 0, time.UTC).UnixNano())
	n := 0
	factory := func(r string) GitReader { n++; return gitreader.New(r) }
	s := New(st, nil, append([]Option{WithClock(clk.now), WithGitFactory(factory)}, opts...)...)
	openSession(t, s, "p", repo, repo, "cc-0", "소유자") // 마운트 주인 길(계정 없는 옛 머신 m1)이 프로젝트를 만든다
	// 소유자를 확정하고(소유자 계정 행), 기기 m2 를 소유자 밖 계정에 묶는다. 기기 행은 다른 워크트리의 옛 열기로 먼저 만든다.
	rawExec(t, st, `INSERT INTO account(id, login, display_name, role, created_at) VALUES ('`+store.OwnerAccountID+`', 'owner', 'o', 'admin',
		'2026-11-01T00:00:00.000000Z') ON CONFLICT DO NOTHING`)
	bootWT := filepath.Join(tmpBase(t), "x")
	if _, err := s.OpenSession(context.Background(), OpenSessionInput{Project: "p", MachineID: "m2", Worktree: bootWT,
		CCSessionID: "cc-boot", Label: "기기 행"}); err != nil {
		t.Fatal(err)
	}
	other := accountDevice(t, st, "m2", "acc-member", auth.RoleMember)
	// 소유자 밖 기기는 지문 있는 프로젝트에만 연다 - 소유자 길이 옛 프로젝트 p 에 저장소의 루트를 지문으로 단다(입양).
	roots := strings.Fields(runGit(t, repo, "rev-list", "--max-parents=0", "HEAD"))
	if _, err := s.RegisterProject(context.Background(), RegisterProjectInput{Key: "p", Roots: roots}); err != nil {
		t.Fatal(err)
	}
	return &obsFix{s: s, st: st, clk: clk, repo: repo, wt: wt, bootWT: bootWT, other: other, roots: roots, mounts: &n}
}

// card 는 보드에서 세션 id 의 카드다.
func (f *obsFix) card(t *testing.T, id string) SessionCard {
	t.Helper()
	view, err := f.s.Board(ctx(), "p", BoardOptions{})
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range view.Sessions {
		if c.View.Session.ID == id {
			return c
		}
	}
	t.Fatalf("카드 %s 가 없다", id)
	return SessionCard{}
}

// 자동 보안 검토의 지적: 소유자 밖 기기의 세션 열기 · 카드가 소유자 마운트로 git 파생을 받으면 소유자의 워크트리 · HEAD 가 그 카드에
// 실린다. 관측이 없으면 미확인이고(마운트를 한 번도 안 부른다), 그 기기가 관측을 올리면 그 관측으로 읽는다.
func TestOutsideDeviceNeverReadsTheOwnerMount(t *testing.T) {
	f := newObsFix(t)
	before := *f.mounts
	// 소유자 마운트에 실제로 있는 워크트리 wt(브랜치 feat)를 소유자 밖 기기가 자기 워크트리라고 댄다.
	res, err := f.s.OpenSession(f.other, OpenSessionInput{Project: "p", Roots: f.roots, ProjectPath: f.repo, MachineID: "m2", Worktree: f.wt,
		CCSessionID: "cc-out", Label: "남"})
	if err != nil {
		t.Fatal(err)
	}
	if res.Branch != "" || res.HeadSHA != "" {
		t.Fatalf("소유자 밖 세션이 소유자 마운트의 브랜치 · HEAD(%q %q)를 받았다", res.Branch, res.HeadSHA)
	}
	if *f.mounts != before {
		t.Fatalf("소유자 밖 세션 열기가 마운트 리더를 %d번 지었다 - 0 이어야 한다", *f.mounts-before)
	}
	c := f.card(t, res.Session.ID)
	if c.BranchKnown || c.View.Branch == "feat" || !strings.Contains(c.DeriveError, "관측 없음") || c.Obs != nil {
		t.Fatalf("관측 없는 소유자 밖 카드 %+v - 브랜치 모름 · 「관측 없음」이어야 한다", c)
	}
	view, err := f.s.Board(ctx(), "p", BoardOptions{})
	if err != nil {
		t.Fatal(err)
	}
	axes := []string{}
	for _, fl := range view.Failures {
		axes = append(axes, fl.Axis)
	}
	if !slices.Contains(axes, "uncommitted:"+res.Session.ID) {
		t.Fatalf("관측 없는 카드의 경로 축이 미확인으로 안 셌다: %v", axes)
	}

	// 그 기기가 관측을 올리면 그 관측으로 읽는다(브랜치 · 미커밋 · 기기 몫 상태).
	putObservation(t, f.s, f.other, 1, 0, sha(0), map[string]any{"path": f.wt, "head_sha": sha(1), "branch": "obs-br", "fork_sha": sha(2),
		"ahead": 1, "changed": map[string]any{"paths": []string{"ch.go"}}, "uncommitted": map[string]any{"paths": []string{"un.go"}}})
	f.clk.step(10 * time.Second)
	c = f.card(t, res.Session.ID)
	if !c.BranchKnown || c.View.Branch != "obs-br" || !slices.Contains(c.View.Paths, "un.go") || !slices.Contains(c.View.Paths, "ch.go") ||
		c.Obs == nil || c.Obs.State != judge.DevFresh || c.Obs.AgeS == nil || *c.Obs.AgeS != 10 {
		t.Fatalf("관측으로 읽은 카드 %+v obs=%+v", c.View, c.Obs)
	}
	// 소유자 밖 기기 몫은 깃발이 꺼져 있어도 관측이고, 관측이 낡으면(그 기기가 그 뒤에도 말했다 - 세션 열기) 미확인이다.
	f.clk.step(10 * time.Minute)
	if _, err := f.s.OpenSession(f.other, OpenSessionInput{Project: "p", Roots: f.roots, MachineID: "m2", Worktree: f.wt, CCSessionID: "cc-out", Label: "남"}); err != nil {
		t.Fatal(err)
	}
	c = f.card(t, res.Session.ID)
	if c.Obs == nil || c.Obs.State != judge.DevUnknown || slices.Contains(c.View.Paths, "un.go") {
		t.Fatalf("낡은 관측 카드 %+v obs=%+v - 미확인이고 낡은 경로를 안 써야 한다", c.View, c.Obs)
	}
}

// 지금 운영(깃발 끔)의 소유자 카드는 관측이 있어도 마운트로 읽는다. 깃발을 켜면 관측이 있을 때 관측이다.
func TestOwnerCardsFollowTheFlag(t *testing.T) {
	for _, on := range []bool{false, true} {
		mode := GitReadMount
		if on {
			mode = GitReadObserved
		}
		f := newObsFix(t, WithGitReadMode(mode))
		owner := accountDevice(t, f.st, "m1", store.OwnerAccountID, auth.RoleAdmin)
		me, err := f.s.OpenSession(owner, OpenSessionInput{Project: "p", ProjectPath: f.repo, MachineID: "m1", Worktree: f.wt,
			CCSessionID: "cc-me", Label: "나"})
		if err != nil {
			t.Fatal(err)
		}
		putObservation(t, f.s, owner, 1, 0, sha(0), map[string]any{"path": f.wt, "head_sha": sha(1), "branch": "obs-br", "fork_sha": sha(2),
			"ahead": 1, "changed": map[string]any{"paths": []string{}}, "uncommitted": map[string]any{"paths": []string{}}})
		c := f.card(t, me.Session.ID)
		if on && (c.View.Branch != "obs-br" || c.Obs == nil) {
			t.Fatalf("깃발 켬: 관측으로 읽어야 한다 %+v", c)
		}
		if !on && (c.View.Branch != "feat" || c.Obs != nil) {
			t.Fatalf("깃발 끔: 지금처럼 마운트로 읽어야 한다 %+v", c)
		}
	}
}

// pick 의 겹침 꼬리 재료: 관측 리더로 읽은 기기 몫 상태가 Derived.ObsDevices 로 나간다(미확인이면 경로 축 실패도 함께).
func TestPickCarriesObsDevices(t *testing.T) {
	f := newObsFix(t)
	if _, err := f.s.OpenSession(f.other, OpenSessionInput{Project: "p", Roots: f.roots, MachineID: "m2", Worktree: f.wt, CCSessionID: "cc-out", Label: "남"}); err != nil {
		t.Fatal(err)
	}
	me := openSession(t, f.s, "p", f.repo, f.repo, "cc-me", "나")
	addItem(t, f.s, "p", "x", []string{"a.go"}, nil)
	res, err := f.s.Pick(ctx(), PickInput{Project: "p", SessionID: me.Session.ID, ItemID: "x"})
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Derived.ObsDevices) != 0 {
		t.Fatalf("관측 없는 소유자 밖 기기는 관측 리더를 안 탄다(RouteNone) - ObsDevices %+v", res.Derived.ObsDevices)
	}
	putObservation(t, f.s, f.other, 1, 0, sha(0), map[string]any{"path": f.wt, "head_sha": sha(1), "branch": "obs-br", "fork_sha": sha(2),
		"ahead": 1, "changed": map[string]any{"paths": []string{}}, "uncommitted": map[string]any{"paths": []string{}}},
		map[string]any{"path": f.bootWT, "head_sha": sha(0), "branch": "main", "fork_sha": sha(0), "ahead": 0, "changed": map[string]any{"paths": []string{}}, "uncommitted": map[string]any{"paths": []string{}}})
	addItem(t, f.s, "p", "y", []string{"b.go"}, nil)
	res, err = f.s.Pick(ctx(), PickInput{Project: "p", SessionID: me.Session.ID, ItemID: "y"})
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Derived.ObsDevices) != 1 || res.Derived.ObsDevices[0].Machine != "m2" || res.Derived.ObsDevices[0].State != judge.DevFresh {
		t.Fatalf("ObsDevices %+v - 기기 m2 신선 하나여야 한다", res.Derived.ObsDevices)
	}
}

// TestMountHostIsTheOwnersEarliestDevice 는 마운트 기기 판정이다(store.MountMachine · machineMountHosts · JudgeSessionOpener): 소유자
// 계정의 산 토큰 기기 가운데 first_seen 이 가장 이른 기기와 옛 머신(계정 없음 · 소유자에게 귀속된 토큰 없는 행)만 마운트 주인 길이다. 같은 소유자 계정의 뒤 기기는 소유자 쪽이지만
// 마운트 사실을 안 받고(같은 절대경로가 다른 체크아웃일 수 있다) 자기 관측만 쓴다. 소유자 기기가 하나뿐인 지금 운영은 그 기기가 마운트 기기다.
func TestMountHostIsTheOwnersEarliestDevice(t *testing.T) {
	s, st := newSvc(t)
	at := func(day int) string { return "'2026-11-0" + string(rune('0'+day)) + "T00:00:00.000000Z'" }
	rawExec(t, st, `INSERT INTO machine(id, hostname, first_seen, last_seen) VALUES
		('m-laptop', 'l', `+at(3)+`, `+at(3)+`), ('m-host', 'h', `+at(2)+`, `+at(2)+`), ('m-kim', 'k', `+at(1)+`, `+at(1)+`),
		('m-old', 'o', `+at(1)+`, `+at(1)+`), ('m-legacy', 'g', `+at(1)+`, `+at(1)+`), ('m-revoked', 'r', `+at(1)+`, `+at(1)+`)`)
	host := accountDevice(t, st, "m-host", store.OwnerAccountID, auth.RoleAdmin)
	// 소유자에게 귀속된 토큰 없는 옛 행 · 철회된 토큰 기기는 더 일러도 마운트 기기 후보가 아니다(옛 행은 옛 머신으로 주인 길이다).
	accountDevice(t, st, "m-revoked", store.OwnerAccountID, auth.RoleAdmin)
	rawExec(t, st, `UPDATE machine SET account_id = '`+store.OwnerAccountID+`' WHERE id = 'm-legacy'`,
		`UPDATE machine SET revoked_at = `+at(4)+` WHERE id = 'm-revoked'`)
	if got, err := st.MountMachine(context.Background(), store.OwnerAccountID); err != nil || got != "m-host" {
		t.Fatalf("소유자 토큰 기기 하나일 때 마운트 기기가 %q(%v) 다 - m-host 여야 한다", got, err)
	}
	laptop := accountDevice(t, st, "m-laptop", store.OwnerAccountID, auth.RoleAdmin)
	accountDevice(t, st, "m-kim", "kim", auth.RoleMember) // 더 이른 기기라도 다른 계정이면 마운트 기기가 아니다

	got := s.machineMountHosts(context.Background(), []string{"m-host", "m-laptop", "m-kim", "m-old", "m-legacy", "m-revoked"},
		func(axis string, err error) { t.Fatalf("%s: %v", axis, err) })
	if want := map[string]bool{"m-host": true, "m-laptop": false, "m-kim": false, "m-old": true, "m-legacy": true, "m-revoked": false}; !maps.Equal(got, want) {
		t.Fatalf("마운트 주인 길이 %v 다 - %v 여야 한다", got, want)
	}
	routes := s.routeMachines(context.Background(), model.Project{ID: "p", Path: "/srv/repos/p", DefaultBranch: "main"},
		[]string{"m-host", "m-laptop"}, &derive{})
	if routes.of("m-host") != RouteMount || routes.of("m-laptop") == RouteMount {
		t.Fatalf("읽는 길이 마운트 기기 %v · 다른 기기 %v 다 - 마운트 기기만 마운트여야 한다", routes.of("m-host"), routes.of("m-laptop"))
	}
	for name, c := range map[string]struct {
		ctx          context.Context
		owner, mount bool
	}{"마운트 기기": {host, true, true}, "같은 계정의 다른 기기": {laptop, true, false}} {
		v, err := s.openerVerdict(c.ctx)
		if err != nil || !v.OK || v.OwnerPath != c.owner || v.MountHost != c.mount {
			t.Errorf("%s: %+v(%v) - OwnerPath=%v MountHost=%v 여야 한다", name, v, err, c.owner, c.mount)
		}
	}
}
