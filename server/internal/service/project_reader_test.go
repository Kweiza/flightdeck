package service

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/kweiza/flightdeck/internal/auth"
	"github.com/kweiza/flightdeck/internal/judge"
	"github.com/kweiza/flightdeck/internal/model"
	"github.com/kweiza/flightdeck/internal/store"
)

// 서버 git 읽기 방식(project_reader.go)의 시험: 깃발 글자, 프로젝트 단위 관측 접기(순수), observed-only 서버가 마운트 리더를 한 번도 안
// 짓고 카드 · pick · 진단 · 프로젝트 단위 읽기를 관측으로 하는가.

func TestParseGitReadMode(t *testing.T) {
	for _, c := range []struct {
		in   string
		want GitReadMode
		ok   bool
	}{
		{"", GitReadMount, true}, {"mount", GitReadMount, true}, {" Observed ", GitReadObserved, true},
		{"observed-only", GitReadObservedOnly, true}, {"observed_only", GitReadMount, false}, {"none", GitReadMount, false},
	} {
		if got, ok := ParseGitReadMode(c.in); got != c.want || ok != c.ok {
			t.Errorf("ParseGitReadMode(%q) = %v %v, 기대 %v %v", c.in, got, ok, c.want, c.ok)
		}
		if m, _ := ParseGitReadMode(c.want.String()); m != c.want {
			t.Errorf("%v 의 글자 %q 가 되읽히지 않는다", c.want, c.want.String())
		}
	}
}

func TestMergeProjectObs(t *testing.T) {
	if _, ok := mergeProjectObs(nil); ok {
		t.Fatal("행이 없으면 거짓이어야 한다")
	}
	now := time.Date(2026, 12, 1, 9, 0, 0, 0, time.UTC)
	old := obsRow(now, time.Minute)
	old.Machine, old.DefaultLocalSHA = "m-old", sp(sha(5))
	old.Worktrees = append(old.Worktrees, judge.ObsWorktree{Path: "/w/only-old", HeadSHA: sp(sha(6))})
	fresh := obsRow(now, time.Second)
	fresh.Machine = "m-new"
	got, ok := mergeProjectObs(map[string]store.ObsShadowRepo{"m-old": old, "m-new": fresh})
	if !ok || got.Machine != "m-new" || *got.DefaultLocalSHA != sha(0) {
		t.Fatalf("기본 브랜치는 가장 새 관측의 것이어야 한다: %s %v", got.Machine, got.DefaultLocalSHA)
	}
	var paths []string
	for _, w := range got.Worktrees {
		paths = append(paths, w.Path)
	}
	if strings.Join(paths, ",") != "/w/main,/w/feat,/w/broken,/w/only-old" {
		t.Fatalf("워크트리 합 %v - 새 관측 것 먼저, 같은 경로는 한 번", paths)
	}
}

// observed-only 서버는 git 을 한 번도 안 부른다: 마운트 경로가 있는 프로젝트 · 마운트 주인 길 기기라도 마운트 리더를 짓지 않고, 관측이
// 없으면 미확인(관측 없음)이며, 관측을 올리면 카드 · pick · 진단 · 프로젝트 단위 읽기가 그 관측으로 돈다.
func TestObservedOnlyNeverBuildsTheMountReader(t *testing.T) {
	f := newObsFix(t, WithGitReadMode(GitReadObservedOnly))
	owner := accountDevice(t, f.st, "m1", store.OwnerAccountID, auth.RoleAdmin)
	me, err := f.s.OpenSession(owner, OpenSessionInput{Project: "p", ProjectPath: f.repo, MachineID: "m1", Worktree: f.wt,
		CCSessionID: "cc-me", Label: "나"})
	if err != nil {
		t.Fatal(err)
	}
	if me.Branch != "" {
		t.Fatalf("관측 없는 열기가 브랜치 %q 를 받았다 - 마운트를 읽었다", me.Branch)
	}
	c := f.card(t, me.Session.ID)
	if c.BranchKnown || !strings.Contains(c.DeriveError, "observed-only") {
		t.Fatalf("관측 없는 소유자 카드 %+v - 브랜치 모름 · observed-only 사유여야 한다", c)
	}
	if g := f.s.projectGit(ctx(), model.Project{ID: "p", Path: f.repo, DefaultBranch: "main"}, readNow); g != nil {
		t.Fatalf("관측 없는 프로젝트의 프로젝트 리더 %T - nil 이어야 한다(마운트로 안 간다)", g)
	}

	putObservation(t, f.s, owner, 1, 0, sha(0), map[string]any{"path": f.wt, "head_sha": sha(1), "branch": "obs-br", "fork_sha": sha(2),
		"ahead": 1, "changed": map[string]any{"paths": []string{"ch.go"}}, "uncommitted": map[string]any{"paths": []string{"un.go"}}})
	f.clk.step(10 * time.Second)
	c = f.card(t, me.Session.ID)
	if c.View.Branch != "obs-br" || c.Obs == nil || c.Obs.State != judge.DevFresh {
		t.Fatalf("관측을 올린 소유자 카드 %+v obs=%+v - 관측으로 읽어야 한다", c.View, c.Obs)
	}
	addItem(t, f.s, "p", "x", []string{"a.go"}, nil)
	if _, err := f.s.Pick(ctx(), PickInput{Project: "p", SessionID: me.Session.ID, ItemID: "x"}); err != nil {
		t.Fatal(err)
	}

	g := f.s.projectGit(ctx(), model.Project{ID: "p", Path: f.repo, DefaultBranch: "main"}, readNow)
	if _, ok := g.(*obsReader); !ok {
		t.Fatalf("프로젝트 리더 %T - 관측 리더여야 한다", g)
	}
	if tip, err := g.BranchTip(ctx(), "main"); err != nil || tip != sha(0) {
		t.Fatalf("프로젝트 기본 브랜치 끝 %q err=%v - 관측의 로컬 끝이어야 한다", tip, err)
	}
	if _, err := g.Ancestry(ctx(), sha(1), "main"); !errors.Is(err, model.ErrNotObserved) {
		t.Fatalf("관측 리더의 조상 판정 err=%v - 관측 없음(미확인)이어야 한다", err)
	}

	rep := f.s.Doctor(ctx())
	if rep.GitReader != "observed-only" {
		t.Fatalf("진단의 git 읽기 %q", rep.GitReader)
	}
	for _, p := range rep.Projects {
		if p.Project == "p" && (p.Source != gitSourceObserved || p.Worktrees != 1) {
			t.Fatalf("진단의 프로젝트 축 %+v - 관측으로 읽어야 한다", p)
		}
	}
	// 남은 경로 읽기(워크스페이스 멤버 같은)도 git 을 안 띄운다 - 팩토리 자리가 관측 없음으로 답한다.
	if _, err := f.s.git(f.repo).Refs(context.Background()); !errors.Is(err, model.ErrNotObserved) {
		t.Fatalf("observed-only 의 마운트 팩토리 err=%v", err)
	}
	if *f.mounts != 0 {
		t.Fatalf("observed-only 서버가 마운트 리더를 %d번 지었다 - 0 이어야 한다", *f.mounts)
	}
}

// 프로젝트 단위 사실(기본 브랜치 끝 · 워크트리 목록)은 마운트 주인 길 기기의 관측만 고른다: 소유자 밖 계정 기기가 더 새 관측을 올려도
// 프로젝트 끝을 정하지 못하고 그 기기 워크트리가 프로젝트 목록에 섞이지 않는다. 소유자 밖 기기 관측뿐이면 프로젝트 리더는 없다.
func TestProjectObsIgnoresOutsideDevices(t *testing.T) {
	f := newObsFix(t, WithGitReadMode(GitReadObservedOnly))
	proj := model.Project{ID: "p", Path: f.repo, DefaultBranch: "main"}

	putObservation(t, f.s, f.other, 1, 0, sha(4), shWT("/elsewhere/kim", sha(3), "kim-br"))
	if g := f.s.projectGit(ctx(), proj, readNow); g != nil {
		t.Fatalf("소유자 밖 기기 관측뿐인데 프로젝트 리더 %T 가 섰다 - nil 이어야 한다", g)
	}

	owner := accountDevice(t, f.st, "m1", store.OwnerAccountID, auth.RoleAdmin)
	putObservation(t, f.s, owner, 1, 0, sha(0), shWT(f.wt, sha(1), "obs-br"))
	f.clk.step(10 * time.Second)
	putObservation(t, f.s, f.other, 2, 0, sha(5), shWT("/elsewhere/kim", sha(3), "kim-br"))

	g := f.s.projectGit(ctx(), proj, readNow)
	if tip, err := g.BranchTip(ctx(), "main"); err != nil || tip != sha(0) {
		t.Fatalf("프로젝트 기본 브랜치 끝 %q err=%v - 소유자 기기 관측(%s)이어야 한다", tip, err, sha(0))
	}
	wts, err := g.Worktrees(ctx())
	if err != nil {
		t.Fatal(err)
	}
	for _, w := range wts {
		if strings.Contains(w.Path, "elsewhere") {
			t.Fatalf("프로젝트 워크트리 목록에 소유자 밖 기기 워크트리 %q 가 섞였다", w.Path)
		}
	}
}
