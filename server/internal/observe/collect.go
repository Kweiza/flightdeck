package observe

import (
	"context"
	"encoding/base64"
	"errors"
	"slices"
	"sync"
	"time"

	"github.com/kweiza/flightdeck/internal/gitreader"
	"github.com/kweiza/flightdeck/internal/judge"
	"github.com/kweiza/flightdeck/internal/model"
)

// Git 은 채집이 쓰는 git 읽기다 - *gitreader.Reader(기기 정책 WithDevicePolicy, 주 저장소 경로로 지은 것)의 부분집합. 시험은 가짜로 바꾼다.
type Git interface {
	BoundedWorktrees(ctx context.Context) ([]gitreader.Worktree, error)
	BranchTip(ctx context.Context, name string) (string, error)
	RemoteTip(ctx context.Context, branch string) (gitreader.RemoteTip, bool, error)
	BoundedMergeBase(ctx context.Context, a, b string) (string, error)
	ChangedPaths(ctx context.Context, base, head string) ([]string, map[string]model.LineDelta, error)
	AheadBehind(ctx context.Context, ref, base string) (ahead, behind int, err error)
	UncommittedPaths(ctx context.Context, worktree string) ([]string, error)
	UncommittedDelta(ctx context.Context, worktree string) (map[string]model.LineDelta, error)
	TreeFacts(ctx context.Context, commit string, paths []string) (model.TreeFacts, error)
	BoundedAncestry(ctx context.Context, sha, tip string) (judge.AncestryResult, error)
	FileAt(ctx context.Context, ref, path string) ([]byte, error)
	RootCommits(ctx context.Context, rev string) ([]string, error)
	Execs() int64
}

var _ Git = (*gitreader.Reader)(nil)

// worktreeParallel 은 워크트리를 동시에 읽는 수다.
const worktreeParallel = 4

// Collector 는 저장소 하나를 채집한다. InRepo 는 워크트리가 대상 공통 디렉토리 소속인가(git 없이 파일만 - gitreader.WorktreeInRepo).
type Collector struct {
	Git    Git
	InRepo func(worktree, commonDir string) (bool, error)
}

// axisCode 는 git 실패를 서버로 가는 사유 코드로 접는다(원문 · 경로 없음 - gitreader.ReasonCode 만 본다). 서버의 errors 값은 1~200 자
// 글이면 받으므로 filter_driver 를 따로 싣는다 - git_failed 로 접으면 「git 이 깨졌다」와 「외부 프로그램을 안 띄우려고 안 읽었다」가
// 같아진다.
func axisCode(err error) string {
	switch gitreader.ReasonCode(err) {
	case "timeout", "canceled":
		return ErrTimeout
	case "output_too_large":
		return ErrOutputTooLarge
	case model.TreeErrTooLarge:
		return ErrTooLarge
	case "filter_driver":
		return ErrFilterDriver
	}
	return ErrGitFailed
}

// Collect 는 대상 t 를 계획 p 대로 채집한다. at 은 채집을 시작한 순간이다(부르는 쪽이 읽어 넘긴다). known 은 이 저장소라고 알려진
// 지문들(묶기 · 지난 관측)이다.
//
// 순서가 비용 순이다: 워크트리 목록 → 수가 상한을 넘으면 곧바로 SkipError(워크트리마다 git 을 돌기 전에) → 기본 브랜치 끝 → 지금
// 저장소의 뿌리 커밋(지문) → known 의 어느 것과도 겹치지 않으면 SkipError(repo_changed - 같은 경로에 다른 저장소를 다시 클론했다, 그
// 저장소의 무엇도 옛 좌표로 안 읽는다) → 원격 끝 · 나무 · 워크트리 · 답. 보내는 지문은 늘 지금 읽은 뿌리 커밋이다.
//
// 워크트리 목록 · 기본 브랜치 끝을 못 읽으면 오류다(전체 포기). 축 하나의 실패는 그 축의 사유로 남고 채집은 이어진다. ctx 의 기한이
// 지나면 남은 축은 timeout 이다.
func (c Collector) Collect(ctx context.Context, t Target, p Plan, known [][]string, at Stamp) (RepoFacts, error) {
	f := RepoFacts{At: at, Branch: t.DefaultBranch}
	wts, err := c.Git.BoundedWorktrees(ctx)
	if err != nil {
		return f, err
	}
	if nonBare(wts) > model.ObsWorktreesMax {
		return f, &SkipError{SkipTooManyWorktrees}
	}
	if tip, err := c.Git.BranchTip(ctx, t.DefaultBranch); err == nil && judge.ObsIsSHA(tip) {
		f.LocalSHA = tip
	} else if ctx.Err() != nil {
		return f, ctx.Err()
	}
	if rev := rootRev(f.LocalSHA, wts); rev != "" {
		if roots, err := c.Git.RootCommits(ctx, rev); err == nil {
			f.Fingerprint = roots
		} else if ctx.Err() != nil {
			return f, ctx.Err()
		}
	}
	if len(f.Fingerprint) == 0 {
		return f, &SkipError{SkipNoFingerprint}
	}
	for _, k := range known {
		if len(k) > 0 && !overlaps(k, f.Fingerprint) {
			return f, &SkipError{SkipRepoChanged}
		}
	}
	if rt, ok, err := c.Git.RemoteTip(ctx, t.DefaultBranch); err == nil && ok {
		f.Remote = &rt
	}
	if tip := defaultTreeCommit(f); tip != "" && len(p.TreePaths) > 0 {
		r := c.tree(ctx, tip, p.TreePaths)
		f.DefaultTree = &r
	}
	f.Worktrees = c.worktrees(ctx, t, p, f.LocalSHA, wts)
	f.Answers = c.answers(ctx, p)
	return f, nil
}

func nonBare(wts []gitreader.Worktree) int {
	n := 0
	for _, w := range wts {
		if !w.Bare {
			n++
		}
	}
	return n
}

// rootRev 는 뿌리 커밋을 읽을 커밋이다: 기본 브랜치의 로컬 끝, 없으면 주 워크트리의 HEAD.
func rootRev(local string, wts []gitreader.Worktree) string {
	if local != "" {
		return local
	}
	if len(wts) > 0 && !wts[0].Bare && judge.ObsIsSHA(wts[0].HEAD) {
		return wts[0].HEAD
	}
	return ""
}

// overlaps 는 두 뿌리 커밋 목록이 하나라도 겹치는가다. 순수 함수다(같은 저장소는 뿌리를 나눈다 - 관계없는 역사를 합쳐 뿌리가 늘어도
// 옛 뿌리는 남는다).
func overlaps(a, b []string) bool {
	for _, x := range a {
		if slices.Contains(b, x) {
			return true
		}
	}
	return false
}

// defaultTreeCommit 는 기본 브랜치 나무를 읽을 커밋이다: 증명된 원격 끝(ProvenRemote - 인코딩이 원격 셋을 싣는 것과 같은 술어), 없으면
// 로컬 끝(서버의 끝 고르기가 원격을 먼저 본다).
func defaultTreeCommit(f RepoFacts) string {
	if ProvenRemote(f.Remote) {
		return f.Remote.SHA
	}
	return f.LocalSHA
}

func (c Collector) tree(ctx context.Context, commit string, paths []string) TreeRead {
	tf, err := c.Git.TreeFacts(ctx, commit, paths)
	if err != nil {
		return TreeRead{Err: axisCode(err)}
	}
	return TreeRead{Facts: tf, Asked: paths}
}

func (c Collector) worktrees(ctx context.Context, t Target, p Plan, base string, wts []gitreader.Worktree) []WorktreeFacts {
	var list []gitreader.Worktree
	for _, w := range wts {
		if !w.Bare {
			list = append(list, w)
		}
	}
	out := make([]WorktreeFacts, len(list))
	sem := make(chan struct{}, worktreeParallel)
	var wg sync.WaitGroup
	for i, w := range list {
		wg.Add(1)
		sem <- struct{}{}
		go func() {
			defer func() { <-sem; wg.Done() }()
			out[i] = c.worktree(ctx, t, p, base, w, i == 0 && len(wts) > 0 && !wts[0].Bare)
		}()
	}
	wg.Wait()
	return out
}

func (c Collector) worktree(ctx context.Context, t Target, p Plan, base string, w gitreader.Worktree, isMain bool) WorktreeFacts {
	wf := WorktreeFacts{Path: w.Path, IsMain: isMain, Detached: w.Detached, Locked: w.Locked, Prunable: w.Prunable,
		Head: w.HEAD, Branch: w.ShortBranch(), Errors: map[string]string{}}
	fail := func(code string, axes ...string) {
		for _, a := range axes {
			wf.Errors[a] = code
		}
	}
	if w.Prunable {
		fail(ErrPrunable, "changed", "uncommitted", "tree")
		return wf
	}
	if in, err := c.InRepo(w.Path, t.CommonDir); err != nil || !in {
		fail(ErrNotInRepo, "changed", "uncommitted", "tree")
		return wf
	}
	head := w.HEAD
	switch {
	case !judge.ObsIsSHA(head):
		wf.Head = ""
		fail(ErrGitFailed, "head", "fork", "ahead", "changed", "tree")
	case base == "":
		fail(ErrNoBase, "fork", "ahead", "changed")
	default:
		if fork, err := c.Git.BoundedMergeBase(ctx, base, head); err != nil {
			fail(axisCode(err), "fork", "changed")
		} else {
			wf.Fork = fork
			if paths, delta, err := c.Git.ChangedPaths(ctx, fork, head); err != nil {
				fail(axisCode(err), "changed")
			} else {
				wf.Changed = &AxisRead{Paths: paths, Delta: delta}
			}
		}
		if ahead, _, err := c.Git.AheadBehind(ctx, head, base); err != nil {
			fail(axisCode(err), "ahead")
		} else {
			n := int64(ahead)
			wf.Ahead = &n
		}
	}
	if paths, err := c.Git.UncommittedPaths(ctx, w.Path); err != nil {
		fail(axisCode(err), "uncommitted")
	} else {
		ax := &AxisRead{Paths: paths}
		if d, err := c.Git.UncommittedDelta(ctx, w.Path); err == nil {
			ax.Delta = d
		}
		wf.Uncommitted = ax
	}
	if judge.ObsIsSHA(head) && len(p.TreePaths) > 0 {
		r := c.tree(ctx, head, p.TreePaths)
		wf.Tree = &r
	}
	return wf
}

// answers 는 허용 판정(PlanFrom)을 지난 물음에만 답한다. git 이 답을 못 내면(그 밖 오류) 이번엔 그 물음을 빼고 간다.
func (c Collector) answers(ctx context.Context, p Plan) AnswerSet {
	var out AnswerSet
	out.Ancestry = append(out.Ancestry, p.Cached...)
	for _, a := range p.Ancestry {
		r, err := c.Git.BoundedAncestry(ctx, a.SHA, a.TipSHA)
		var res string
		switch {
		case err == nil && r == judge.AncestryYes:
			res = model.ObsAncestor
		case err == nil && r == judge.AncestryNo:
			res = model.ObsNotAncestor
		case err == nil && r == judge.AncestryOrphan:
			res = model.ObsOrphan
		case err == nil && r == judge.AncestryBadRef, isNotCommit(err):
			res = model.ObsBadRef
		default:
			continue
		}
		out.Ancestry = append(out.Ancestry, model.ObsAncestryAnswer{SHA: a.SHA, TipSHA: a.TipSHA, Result: res})
	}
	for _, q := range p.Files {
		raw, err := c.Git.FileAt(ctx, q.Commit, q.Path)
		ans := model.ObsFileAnswer{Commit: q.Commit, Path: q.Path}
		switch {
		case err == nil:
			s := base64.StdEncoding.EncodeToString(raw)
			ans.ContentB64 = &s
		case errors.Is(err, gitreader.ErrFileNotInRef):
			e := model.ObsNotInRef
			ans.Error = &e
		case errors.Is(err, gitreader.ErrFileTooLarge):
			e := model.ObsTooLarge
			ans.Error = &e
		default:
			continue
		}
		out.Files = append(out.Files, ans)
	}
	return out
}

func isNotCommit(err error) bool {
	var te *model.TreeError
	return errors.As(err, &te) && te.Code == model.TreeErrNotCommit
}

// collectBudget 은 채집 기한의 기본값이다(동기 관측은 부르는 쪽이 더 짧게 준다).
const collectBudget = 3500 * time.Millisecond
