package service

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"time"

	"github.com/kweiza/flightdeck/internal/gitreader"
	"github.com/kweiza/flightdeck/internal/judge"
	"github.com/kweiza/flightdeck/internal/model"
	"github.com/kweiza/flightdeck/internal/store"
)

// 관측 리더(U-REG - 설계 「관측 리더」). 기기가 올린 관측(observation_repo · observation_worktree)으로 GitReader 를 답한다. 서버가 저장소를
// 마운트해 git 으로 읽던 자리(마운트 리더 *gitreader.Reader)를 (프로젝트, 기기)마다 바꿔 끼운다 - 판정 코드는 이미 「git 을 못 읽음」
// 갈래를 갖고 있어 관측에 없는 것은 그 갈래(model.ErrNotObserved)로 흐른다.
//
// 어느 리더가 답하나는 기기마다 JudgeGitRoute 하나가 정한다:
//   - 소유자 밖 계정의 기기: **그 기기의 관측만**. 서버 마운트는 소유자 홈의 저장소라, 소유자 밖 기기의 세션을 그것으로 읽으면 소유자의
//     워크트리 · HEAD 가 남의 카드에 실린다. 관측이 없으면 미확인이지 마운트로 물러나지 않는다.
//   - 마운트 주인 길(소유자 계정의 기기 · 계정 없는 옛 머신): 깃발(FD_GIT_READER=observed)이 켜졌으면 관측이 있을 때 관측, 없으면 마운트.
//     깃발이 mount(기본)면 지금처럼 마운트다 - 마운트가 없는 프로젝트(등록으로 만든 것)는 관측으로 읽는다(안 읽던 자리다).
//     observed-only 면 마운트가 없는 것과 같다(project_reader.go 의 mountOn) - 관측만 읽는다.
//
// 관측이 낡았으면(120초 넘음) 기기 몫 상태(judge.ObsDeviceState)로 가른다: 조용함(그 뒤 그 기기 활동 0)은 마지막 관측을 기준으로 쓰고
// 그 기준을 함께 말하며(Derived.ObsDevices), 그 밖은 미확인 - 낡은 사실을 지금 사실로 쓰지 않는다.

// GitRoute 는 기기 하나의 git 사실을 어디서 읽나다.
type GitRoute int

const (
	// RouteNone 은 읽을 곳이 없다(관측 없음 · 마운트를 못 쓴다) - 그 기기 몫은 미확인이다.
	RouteNone GitRoute = iota
	// RouteMount 는 서버 마운트(*gitreader.Reader)다.
	RouteMount
	// RouteObserved 는 그 기기의 관측이다(obsReader).
	RouteObserved
)

// JudgeGitRoute 는 기기 하나의 읽는 길이다. 순수 함수다. observedOn 은 관측 리더 깃발, ownerPath 는 그 기기가 마운트 주인 길인가
// (machineMountHost), hasMount 는 프로젝트에 서버 마운트 경로가 있는가, hasObs 는 그 기기의 지금 자격 관측 행이 있는가다.
//
// ★ 소유자 밖 기기는 마운트로 **절대** 안 간다(깃발 · 관측 유무와 무관) - 자동 보안 검토의 지적(소유자 밖 세션이 소유자 마운트로 git
// 파생을 받는다)을 닫는 갈래가 이 첫 줄이다.
func JudgeGitRoute(observedOn, ownerPath, hasMount, hasObs bool) GitRoute {
	switch {
	case !ownerPath && hasObs:
		return RouteObserved
	case !ownerPath:
		return RouteNone
	case observedOn && hasObs:
		return RouteObserved
	case hasMount:
		return RouteMount
	case hasObs:
		return RouteObserved
	}
	return RouteNone
}

// ObsNotObservedError 는 관측 리더가 물음에 답할 관측이 없다는 것이다(errors.Is(err, model.ErrNotObserved)). 화면 · 꼬리는 기기와 나이를
// 그대로 말한다(「관측 N초 전」 · 「관측 없음」) - 「0」 이나 빈 목록으로 접지 않는다.
type ObsNotObservedError struct {
	Machine string
	HasRow  bool          // 그 기기의 관측 행이 있나(거짓이면 관측 없음)
	Age     time.Duration // 마지막 관측 나이(HasRow 일 때만 뜻이 있다)
	What    string        // 무엇을 물었나 - 짧은 사유(원문 경로 · sha 는 안 싣는다)
}

func (e *ObsNotObservedError) Error() string {
	if !e.HasRow {
		return fmt.Sprintf("관측 없음(기기 %s): %s", clip(e.Machine, 64), e.What)
	}
	return fmt.Sprintf("관측에 없다(기기 %s, 관측 %s 전): %s", clip(e.Machine, 64), e.Age.Round(time.Second), e.What)
}

func (e *ObsNotObservedError) Unwrap() error { return model.ErrNotObserved }

// ObsAxisError 는 기기가 그 축을 못 읽었다고 올린 것이다(관측의 errors 칸 - 사유 코드). 미확인이다.
type ObsAxisError struct {
	Machine, Axis, Code string
}

func (e *ObsAxisError) Error() string {
	return fmt.Sprintf("기기 %s 가 %s 축을 못 읽었다(%s)", clip(e.Machine, 64), e.Axis, clip(e.Code, 64))
}

// ObsTruncatedError 는 관측 축이 잘렸다는 것이다(경로 5,000개). 잘린 목록은 함께 돌려준다 - 그 안의 겹침은 사실이고(겹친다), 겹침이 안
// 보이면 「없음」이 아니라 미확인이다(설계 「겹침 미확인」).
type ObsTruncatedError struct {
	Machine, Axis string
}

func (e *ObsTruncatedError) Error() string {
	return fmt.Sprintf("기기 %s 의 %s 축이 경로 %d개에서 잘렸다", clip(e.Machine, 64), e.Axis, model.ObsAxisPathsMax)
}

// obsTruncated 는 err 가 잘린 축인가다 - 그때는 같이 돌려받은 목록을 쓴다.
func obsTruncated(err error) bool {
	var te *ObsTruncatedError
	return errors.As(err, &te)
}

// obsReader 는 기기 하나 · 프로젝트 하나의 관측 스냅숏(한 읽기 Tx 에서 뜬 store.ObsShadowRepo)으로 답하는 GitReader 다. git 을 안 부르고
// 원장도 다시 안 읽는다 - 동시에 불려도 안전하다(읽기만).
type obsReader struct {
	machine   string
	defBranch string
	has       bool
	row       store.ObsShadowRepo
	now       time.Time
}

var _ GitReader = (*obsReader)(nil)

// newObsReader 는 관측 스냅숏 하나의 리더다. has 가 거짓이면 모든 물음이 「관측 없음」이다.
func newObsReader(machine, defBranch string, row store.ObsShadowRepo, has bool, now time.Time) *obsReader {
	return &obsReader{machine: machine, defBranch: defBranch, has: has, row: row, now: now}
}

// age 는 마지막 관측의 나이다(서버 시계 - 받은 시각에서 기기가 잰 송신 전 대기를 뺀 관측 시각 기준).
func (r *obsReader) age() time.Duration { return r.now.Sub(r.row.ObservedAt) }

func (r *obsReader) miss(what string) error {
	return &ObsNotObservedError{Machine: r.machine, HasRow: r.has, Age: r.age(), What: what}
}

// local 은 그 기기의 기본 브랜치 로컬 끝이다.
func (r *obsReader) local() string {
	if !r.has || r.row.DefaultLocalSHA == nil {
		return ""
	}
	return *r.row.DefaultLocalSHA
}

func (r *obsReader) worktree(path string) (judge.ObsWorktree, bool) {
	if !r.has {
		return judge.ObsWorktree{}, false
	}
	want := filepath.Clean(path)
	for _, w := range r.row.Worktrees {
		if filepath.Clean(w.Path) == want {
			return w, true
		}
	}
	return judge.ObsWorktree{}, false
}

// axisErr 는 워크트리의 오류 칸에 axis 가 있으면 그 오류다.
func (r *obsReader) axisErr(w judge.ObsWorktree, axis string) error {
	if code := judge.DecodeObsErrors(w.Errors)[axis]; code != "" {
		return &ObsAxisError{Machine: r.machine, Axis: axis, Code: code}
	}
	return nil
}

// readAxis 는 경로 축(changed · uncommitted) 하나를 푼다. 잘렸으면 목록과 함께 *ObsTruncatedError 다.
func (r *obsReader) readAxis(w judge.ObsWorktree, axis string, raw *string) ([]string, map[string]model.LineDelta, error) {
	if err := r.axisErr(w, axis); err != nil {
		return nil, nil, err
	}
	a, ok := judge.DecodeObsAxis(raw)
	if !ok {
		return nil, nil, r.miss(axis + " 축이 관측에 없다")
	}
	delta := make(map[string]model.LineDelta, len(a.Delta))
	for p, d := range a.Delta {
		delta[p] = model.LineDelta{Added: int(d.Add), Removed: int(d.Del)}
	}
	paths := append([]string{}, a.Paths...)
	if a.Truncated {
		return paths, delta, &ObsTruncatedError{Machine: r.machine, Axis: axis}
	}
	return paths, delta, nil
}

func (r *obsReader) Refs(ctx context.Context) ([]model.RefState, error) {
	l := r.local()
	if l == "" {
		return nil, r.miss("기본 브랜치 끝")
	}
	return []model.RefState{{Ref: r.defBranch, SHA: l, At: r.row.ObservedAt}}, nil
}

func (r *obsReader) Ref(ctx context.Context, ref string) (model.RefState, error) {
	switch ref {
	case r.defBranch, "refs/heads/" + r.defBranch:
		if l := r.local(); l != "" {
			return model.RefState{Ref: r.defBranch, SHA: l, At: r.row.ObservedAt}, nil
		}
	case "HEAD":
		for _, w := range r.row.Worktrees {
			if w.IsMain && w.HeadSHA != nil {
				return model.RefState{Ref: "HEAD", SHA: *w.HeadSHA, At: r.row.ObservedAt}, nil
			}
		}
	}
	return model.RefState{}, r.miss("ref " + clip(ref, 64))
}

func (r *obsReader) BranchTip(ctx context.Context, branch string) (string, error) {
	if branch == r.defBranch {
		if l := r.local(); l != "" {
			return l, nil
		}
	}
	for _, w := range r.row.Worktrees {
		if !w.Detached && w.Branch != nil && *w.Branch == branch && w.HeadSHA != nil {
			return *w.HeadSHA, nil
		}
	}
	return "", &model.TreeError{Code: model.TreeErrNotObserved, Err: r.miss("브랜치 끝 " + clip(branch, 64))}
}

func (r *obsReader) Worktrees(ctx context.Context) ([]gitreader.Worktree, error) {
	if !r.has {
		return nil, r.miss("워크트리 목록")
	}
	out := make([]gitreader.Worktree, 0, len(r.row.Worktrees))
	for _, w := range r.row.Worktrees {
		g := gitreader.Worktree{Path: w.Path, Detached: w.Detached, Locked: w.Locked, Prunable: w.Prunable, HEAD: deref(w.HeadSHA)}
		if !w.Detached && w.Branch != nil && *w.Branch != "" {
			g.Branch = "refs/heads/" + *w.Branch
		}
		out = append(out, g)
	}
	return out, nil
}

func (r *obsReader) BoundedWorktrees(ctx context.Context) ([]gitreader.Worktree, error) {
	return r.Worktrees(ctx)
}

// forkOf 는 (기본 브랜치 끝, head) 쌍의 갈래 지점이다 - 관측은 워크트리마다 기본 브랜치 로컬 끝과의 merge-base 를 싣는다.
func (r *obsReader) forkOf(a, b string) (string, bool) {
	l := r.local()
	if l == "" {
		return "", false
	}
	var head string
	switch l {
	case a:
		head = b
	case b:
		head = a
	default:
		return "", false
	}
	for _, w := range r.row.Worktrees {
		if w.HeadSHA != nil && *w.HeadSHA == head && w.ForkSHA != nil && r.axisErr(w, "fork") == nil {
			return *w.ForkSHA, true
		}
	}
	return "", false
}

func (r *obsReader) MergeBase(ctx context.Context, a, b string) (string, error) {
	if f, ok := r.forkOf(a, b); ok {
		return f, nil
	}
	return "", r.miss("갈래 지점")
}

func (r *obsReader) BoundedMergeBase(ctx context.Context, a, b string) (string, error) {
	if f, ok := r.forkOf(a, b); ok {
		return f, nil
	}
	return "", &model.TreeError{Code: model.TreeErrNotObserved, Err: r.miss("갈래 지점")}
}

func (r *obsReader) ChangedPaths(ctx context.Context, base, head string) ([]string, map[string]model.LineDelta, error) {
	for _, w := range r.row.Worktrees {
		if w.HeadSHA != nil && *w.HeadSHA == head && w.ForkSHA != nil && *w.ForkSHA == base {
			return r.readAxis(w, "changed", w.Changed)
		}
	}
	return nil, nil, r.miss("변경 경로")
}

// AheadBehind 는 ahead 만 관측에서 낸다(워크트리 head 의 기본 브랜치 로컬 끝 대비). behind 는 관측이 안 나르므로 늘 0 이다 - 부르는 자리
// (카드 파생 · 그림자)는 behind 를 안 쓴다.
func (r *obsReader) AheadBehind(ctx context.Context, ref, base string) (int, int, error) {
	if l := r.local(); l != "" && l == base {
		for _, w := range r.row.Worktrees {
			if w.HeadSHA != nil && *w.HeadSHA == ref && w.Ahead != nil {
				if err := r.axisErr(w, "ahead"); err != nil {
					return 0, 0, err
				}
				return int(*w.Ahead), 0, nil
			}
		}
	}
	return 0, 0, r.miss("ahead")
}

func (r *obsReader) UncommittedPaths(ctx context.Context, worktree string) ([]string, error) {
	w, ok := r.worktree(worktree)
	if !ok {
		return nil, r.miss("워크트리가 그 기기 관측에 없다")
	}
	paths, _, err := r.readAxis(w, "uncommitted", w.Uncommitted)
	return paths, err
}

func (r *obsReader) UncommittedDelta(ctx context.Context, worktree string) (map[string]model.LineDelta, error) {
	w, ok := r.worktree(worktree)
	if !ok {
		return nil, r.miss("워크트리가 그 기기 관측에 없다")
	}
	_, delta, err := r.readAxis(w, "uncommitted", w.Uncommitted)
	return delta, err
}

// Ancestry · FileAt 은 관측 리더가 아직 답하지 않는다(want/answers 로 쌓는 ancestry_fact 를 읽는 자리는 뒤 작업) - 관측 없음이다.
func (r *obsReader) Ancestry(ctx context.Context, sha, tip string) (judge.AncestryResult, error) {
	return judge.AncestryUnknown, r.miss("조상 판정")
}

func (r *obsReader) BoundedAncestry(ctx context.Context, sha, tip string) (judge.AncestryResult, error) {
	return judge.AncestryUnknown, &model.TreeError{Code: model.TreeErrNotObserved, Err: r.miss("조상 판정")}
}

func (r *obsReader) FileAt(ctx context.Context, ref, path string) ([]byte, error) {
	return nil, r.miss("커밋된 파일")
}

// TreeFacts 는 관측의 나무 축(기본 브랜치 나무 · 워크트리마다의 나무)에서 커밋이 commit 인 것을 낸다. 물은 경로 가운데 그 관측이 답한
// 것만 Present 에 싣는다 - 키 없음은 미확인이다(model.TreeFacts). 그 커밋의 나무가 관측에 없으면 not_observed 다.
func (r *obsReader) TreeFacts(ctx context.Context, commit string, paths []string) (model.TreeFacts, error) {
	if r.has {
		trees := make([]*string, 0, len(r.row.Worktrees)+1)
		trees = append(trees, r.row.DefaultTree)
		for _, w := range r.row.Worktrees {
			trees = append(trees, w.Tree)
		}
		for _, raw := range trees {
			t, ok := judge.DecodeObsTree(raw)
			if !ok || t.Commit != commit {
				continue
			}
			f := model.TreeFacts{Commit: commit, Source: model.TreeSourceObserved, Generation: r.row.Seq, TopTruncated: t.TopTruncated,
				Top: make([]model.TreeName, 0, len(t.Top)), Present: map[string]bool{}}
			for _, n := range t.Top {
				f.Top = append(f.Top, model.TreeName{Name: n})
			}
			for _, p := range paths {
				if v, ok := t.Present[p]; ok {
					f.Present[p] = v
				}
			}
			return f, nil
		}
	}
	return model.TreeFacts{}, &model.TreeError{Code: model.TreeErrNotObserved, Err: r.miss("나무 사실")}
}

func (r *obsReader) RenamedPaths(ctx context.Context, from, to string) (model.Renames, error) {
	return model.Renames{}, &model.TreeError{Code: model.TreeErrNotObserved, Err: r.miss("옮김")}
}

// fallbackReader 는 「관측이 있으면 관측, 없으면 마운트」다: 물음마다 관측 리더에 먼저 묻고 관측 없음(model.ErrNotObserved)일 때만 마운트에
// 묻는다. 축 오류 · 잘림은 관측의 사실이라 마운트로 덮지 않는다. 마운트 주인 길의 기기에만 쓴다(JudgeGitRoute).
type fallbackReader struct {
	obs, mount GitReader
}

var _ GitReader = fallbackReader{}

func retry[T any](v T, err error, again func() (T, error)) (T, error) {
	if errors.Is(err, model.ErrNotObserved) {
		return again()
	}
	return v, err
}

func (f fallbackReader) Refs(ctx context.Context) ([]model.RefState, error) {
	v, err := f.obs.Refs(ctx)
	return retry(v, err, func() ([]model.RefState, error) { return f.mount.Refs(ctx) })
}

func (f fallbackReader) Ref(ctx context.Context, ref string) (model.RefState, error) {
	v, err := f.obs.Ref(ctx, ref)
	return retry(v, err, func() (model.RefState, error) { return f.mount.Ref(ctx, ref) })
}

func (f fallbackReader) Worktrees(ctx context.Context) ([]gitreader.Worktree, error) {
	v, err := f.obs.Worktrees(ctx)
	return retry(v, err, func() ([]gitreader.Worktree, error) { return f.mount.Worktrees(ctx) })
}

func (f fallbackReader) BoundedWorktrees(ctx context.Context) ([]gitreader.Worktree, error) {
	v, err := f.obs.BoundedWorktrees(ctx)
	return retry(v, err, func() ([]gitreader.Worktree, error) { return f.mount.BoundedWorktrees(ctx) })
}

type pathsDelta struct {
	paths []string
	delta map[string]model.LineDelta
}

func (f fallbackReader) ChangedPaths(ctx context.Context, base, head string) ([]string, map[string]model.LineDelta, error) {
	p, d, err := f.obs.ChangedPaths(ctx, base, head)
	v, err := retry(pathsDelta{p, d}, err, func() (pathsDelta, error) {
		p, d, err := f.mount.ChangedPaths(ctx, base, head)
		return pathsDelta{p, d}, err
	})
	return v.paths, v.delta, err
}

func (f fallbackReader) MergeBase(ctx context.Context, a, b string) (string, error) {
	v, err := f.obs.MergeBase(ctx, a, b)
	return retry(v, err, func() (string, error) { return f.mount.MergeBase(ctx, a, b) })
}

func (f fallbackReader) BoundedMergeBase(ctx context.Context, a, b string) (string, error) {
	v, err := f.obs.BoundedMergeBase(ctx, a, b)
	return retry(v, err, func() (string, error) { return f.mount.BoundedMergeBase(ctx, a, b) })
}

func (f fallbackReader) UncommittedPaths(ctx context.Context, worktree string) ([]string, error) {
	v, err := f.obs.UncommittedPaths(ctx, worktree)
	return retry(v, err, func() ([]string, error) { return f.mount.UncommittedPaths(ctx, worktree) })
}

func (f fallbackReader) UncommittedDelta(ctx context.Context, worktree string) (map[string]model.LineDelta, error) {
	v, err := f.obs.UncommittedDelta(ctx, worktree)
	return retry(v, err, func() (map[string]model.LineDelta, error) { return f.mount.UncommittedDelta(ctx, worktree) })
}

func (f fallbackReader) AheadBehind(ctx context.Context, ref, base string) (int, int, error) {
	a, b, err := f.obs.AheadBehind(ctx, ref, base)
	v, err := retry([2]int{a, b}, err, func() ([2]int, error) {
		a, b, err := f.mount.AheadBehind(ctx, ref, base)
		return [2]int{a, b}, err
	})
	return v[0], v[1], err
}

func (f fallbackReader) Ancestry(ctx context.Context, sha, tip string) (judge.AncestryResult, error) {
	v, err := f.obs.Ancestry(ctx, sha, tip)
	return retry(v, err, func() (judge.AncestryResult, error) { return f.mount.Ancestry(ctx, sha, tip) })
}

func (f fallbackReader) BoundedAncestry(ctx context.Context, sha, tip string) (judge.AncestryResult, error) {
	v, err := f.obs.BoundedAncestry(ctx, sha, tip)
	return retry(v, err, func() (judge.AncestryResult, error) { return f.mount.BoundedAncestry(ctx, sha, tip) })
}

func (f fallbackReader) FileAt(ctx context.Context, ref, path string) ([]byte, error) {
	v, err := f.obs.FileAt(ctx, ref, path)
	return retry(v, err, func() ([]byte, error) { return f.mount.FileAt(ctx, ref, path) })
}

func (f fallbackReader) BranchTip(ctx context.Context, branch string) (string, error) {
	v, err := f.obs.BranchTip(ctx, branch)
	return retry(v, err, func() (string, error) { return f.mount.BranchTip(ctx, branch) })
}

func (f fallbackReader) TreeFacts(ctx context.Context, commit string, paths []string) (model.TreeFacts, error) {
	v, err := f.obs.TreeFacts(ctx, commit, paths)
	return retry(v, err, func() (model.TreeFacts, error) { return f.mount.TreeFacts(ctx, commit, paths) })
}

func (f fallbackReader) RenamedPaths(ctx context.Context, from, to string) (model.Renames, error) {
	v, err := f.obs.RenamedPaths(ctx, from, to)
	return retry(v, err, func() (model.Renames, error) { return f.mount.RenamedPaths(ctx, from, to) })
}

// ─────────────────────────────────────────────────────────────────────────────
// 기기별 읽는 길 - 파생 한 번(카드 파생 · 세션 열기)의 기기마다 리더
// ─────────────────────────────────────────────────────────────────────────────

// gitRoutes 는 파생 한 번의 기기별 읽는 길과 관측 리더다. 관측은 한 읽기 Tx 에서 뜬 스냅숏이다.
type gitRoutes struct {
	route map[string]GitRoute
	obs   map[string]*obsReader
	// noneWhy 는 소유자 밖 기기의 RouteNone 사유다(관측 없음). 마운트 주인 길의 없음은 칸이 없다(옛 「프로젝트 경로 없음」 갈래).
	noneWhy map[string]string
}

func (g gitRoutes) of(machine string) GitRoute { return g.route[machine] }

// machineMountHost 는 기기 machine 이 마운트 주인 길인가다: 계정 없는 옛 머신, 토큰 없는 소유자 계정의 옛 기기 행(계정 단계 전의 열기 -
// 증분 020 · 047 이 소유자에게 귀속했다), 또는 소유자 계정의 마운트 기기(store.MountMachine). JudgeSessionOpener 의 MountHost 와 같은 규칙을
// 세션 행의 기기로 잰다 - 소유자를 확정한 기록이 없으면 계정 있는 기기는 주인 길이 아니고, 소유자 계정이라도 마운트 기기가 아닌 토큰 기기는
// 자기 관측만 쓴다(같은 절대경로가 다른 체크아웃일 수 있다). 못 읽으면 주인 길이 아니다(마운트로 물러나지 않는 쪽으로 넘어진다).
func machineMountHost(machine, account string, tokened bool, owner, mountMachine string) bool {
	if account == "" {
		return true
	}
	return owner != "" && account == owner && (!tokened || (machine != "" && machine == mountMachine))
}

// routeMachines 는 프로젝트 proj 의 기기들 machines 의 읽는 길을 정하고 관측 리더를 짓는다. 관측은 관측으로 갈 수 있는 기기만 한 읽기 Tx 에서
// 읽는다(store.ObsShadowView - 지금 자격의 행만). 실패는 d 에 축으로 남기고 그 기기들은 관측 없음으로 간다.
func (s *Service) routeMachines(ctx context.Context, proj model.Project, machines []string, d *derive) gitRoutes {
	out := gitRoutes{route: map[string]GitRoute{}, obs: map[string]*obsReader{}, noneWhy: map[string]string{}}
	if len(machines) == 0 {
		return out
	}
	hasMount := s.mountOn(proj.Path)
	observedOn := s.gitMode != GitReadMount
	ownerPath := s.machineMountHosts(ctx, machines, d.fail)
	var want []string
	for m, op := range ownerPath {
		if !op || observedOn || !hasMount {
			want = append(want, m)
		}
	}
	var data store.ObsShadowData
	if len(want) > 0 {
		if err := s.st.ReadTx(ctx, func(q store.Reader) error {
			var err error
			data, err = store.ObsShadowView(ctx, q, proj.ID, want)
			return err
		}); err != nil {
			d.fail("observations", err)
			data = store.ObsShadowData{}
		}
	}
	now := s.now()
	for m, op := range ownerPath {
		row, has := data.Repos[m]
		rt := JudgeGitRoute(observedOn, op, hasMount, has)
		out.route[m] = rt
		switch rt {
		case RouteObserved:
			out.obs[m] = newObsReader(m, proj.DefaultBranch, row, true, now)
		case RouteNone:
			// 마운트 주인 길의 없음(프로젝트 경로도 관측도 없다)은 옛 갈래 그대로 「프로젝트 경로 없음」이다(project-path 축이 이미 센다).
			// observed-only 서버의 주인 길은 경로가 있어도 마운트를 안 읽으니 소유자 밖 기기와 같이 관측 없음이다.
			switch {
			case !op:
				out.noneWhy[m] = "관측 없음 - 소유자 밖 기기라 서버 마운트로 안 읽고, 그 기기의 관측이 아직 없다(그 기기의 미커밋 · 변경 경로는 겹침 판정에 안 들어간다)"
			case s.gitMode == GitReadObservedOnly:
				out.noneWhy[m] = "관측 없음 - 서버가 마운트를 안 읽고(FD_GIT_READER=observed-only) 그 기기의 관측이 아직 없다(그 기기의 미커밋 · 변경 경로는 겹침 판정에 안 들어간다)"
			}
		}
	}
	return out
}

// machineMountHosts 는 기기들 machines 마다 마운트 주인 길인가다(machineMountHost - 기기 행의 계정 · 토큰 유무, 소유자 계정, 그 계정의 마운트 기기로
// 잰다). 못 읽은 것은 fail 에 축으로 알리고 주인 길이 아닌 쪽으로 넘어진다(마운트 · 프로젝트 단위 사실로 물러나지 않는다). 카드 파생의 읽는
// 길(routeMachines)과 프로젝트 단위 관측의 후보(projectObs)가 이 하나로 같은 규칙을 쓴다.
func (s *Service) machineMountHosts(ctx context.Context, machines []string, fail func(axis string, err error)) map[string]bool {
	// 기기의 계정을 먼저 읽고, 계정 있는 기기가 있을 때만 소유자를, 소유자 계정의 토큰 기기가 있을 때만 마운트 기기를 읽는다 - 계정 없는 옛
	// 머신뿐인 원장(전환 단계)은 소유자 기록을 안 읽는다.
	accounts := map[string]string{}
	tokened := map[string]bool{}
	readable := map[string]bool{}
	anyAccount := false
	for _, m := range machines {
		if _, seen := accounts[m]; seen {
			continue
		}
		acct, tok, err := s.st.MachineAccountToken(ctx, m)
		accounts[m], tokened[m] = acct, tok
		if err != nil {
			fail("machine-owner:"+clip(m, 64), err)
			continue
		}
		readable[m] = true
		anyAccount = anyAccount || acct != ""
	}
	owner, ownerKnown := "", true
	if anyAccount {
		var err error
		if owner, err = s.st.OwnerAccount(ctx); err != nil {
			ownerKnown = false
			fail("owner-account", err)
		}
	}
	mount, mountKnown := "", true
	if owner != "" {
		for m, acct := range accounts {
			if readable[m] && acct == owner && tokened[m] {
				var err error
				if mount, err = s.st.MountMachine(ctx, owner); err != nil {
					mountKnown = false
					fail("mount-machine", err)
				}
				break
			}
		}
	}
	out := make(map[string]bool, len(accounts))
	for m, acct := range accounts {
		// 못 읽은 것은 주인 길이 아니다 - 마운트로 물러나지 않는 쪽으로 넘어진다(마운트 기기를 못 읽으면 소유자 계정의 토큰 기기도 아니다).
		out[m] = readable[m] && (acct == "" || ownerKnown) && (!tokened[m] || mountKnown) && machineMountHost(m, acct, tokened[m], owner, mount)
	}
	return out
}

// machineGit 은 프로젝트 proj 에서 기기 machine 하나의 리더다(routeMachines 의 그 기기 길 - mode 의 자리에 선다). 읽을 곳이 없으면
// nil 이고 사유를 d 에 남긴다. 세션 하나의 워크트리 사실(finish 선행 후보)이 프로젝트 마운트나 남의 기기 관측이 아니라 그 세션 기기의
// 길로 읽게 한다.
func (s *Service) machineGit(ctx context.Context, proj model.Project, machine string, mode readMode, d *derive) GitReader {
	routes := s.routeMachines(ctx, proj, []string{machine}, d)
	switch routes.of(machine) {
	case RouteMount:
		return s.gitIn(proj.Path, mode)
	case RouteObserved:
		return routes.obs[machine]
	}
	why := routes.noneWhy[machine]
	if why == "" {
		why = "프로젝트 경로를 모르고 그 기기의 관측도 없다"
	}
	d.note("project-path", why)
	return nil
}

// sessionReader 는 세션 열기 하나(기기 machine · 프로젝트 proj)의 리더다. 마운트 주인 길이면 repo(클라이언트가 실은 경로 또는 프로젝트
// 경로)가 마운트다. 소유자 밖 기기(ownerPath 거짓)는 그 기기의 관측만이다 - 관측이 없으면 모든 물음이 관측 없음이다(nil 이 아니다).
// nil 이면 읽을 곳이 아예 없다(마운트 주인 길인데 경로도 관측도 없다).
func (s *Service) sessionReader(ctx context.Context, proj model.Project, machine, repo string, ownerPath bool, d *derive) GitReader {
	hasMount := ownerPath && s.mountOn(repo)
	observedOn := s.gitMode != GitReadMount
	var row store.ObsShadowRepo
	has := false
	if !ownerPath || observedOn || !hasMount {
		if proj.ID != "" {
			var data store.ObsShadowData
			if err := s.st.ReadTx(ctx, func(q store.Reader) error {
				var err error
				data, err = store.ObsShadowView(ctx, q, proj.ID, []string{machine})
				return err
			}); err != nil {
				d.fail("observations", err)
			} else {
				row, has = data.Repos[machine]
			}
		}
	}
	defBranch := proj.DefaultBranch
	if defBranch == "" {
		defBranch = row.DefaultName
	}
	obs := newObsReader(machine, defBranch, row, has, s.now())
	switch JudgeGitRoute(observedOn, ownerPath, hasMount, has) {
	case RouteObserved:
		if hasMount {
			return fallbackReader{obs: obs, mount: s.gitIn(repo, readSession)}
		}
		return obs
	case RouteMount:
		return s.gitIn(repo, readSession)
	}
	if !ownerPath || s.gitMode == GitReadObservedOnly {
		return obs // 관측 없음 - 물음마다 그 사실을 말한다(마운트로 안 간다)
	}
	return nil
}

// ─────────────────────────────────────────────────────────────────────────────
// 카드 파생의 관측 몫
// ─────────────────────────────────────────────────────────────────────────────

// obsCard 는 관측으로 읽은 카드 하나의 git 몫이다.
type obsCard struct {
	branch, head string
	known        bool // 워크트리가 그 기기 관측에 있다
	f            branchFacts
	hasBranch    bool // 기본 브랜치가 아닌 브랜치라 커밋 축을 읽었다
	sn           wtSnap
	fresh        model.ObsFreshness
}

// readObsCard 는 관측 리더 r 로 워크트리 wt 의 카드 몫을 읽는다(git 0 - 메모리 안 스냅숏). active 는 그 카드 세션의 마지막 신호가
// judge.ShadowActiveSignal 안인가, hub 는 기기 스트림 허브의 지금 사실(nil 이면 모름)이다. 기기 몫 상태가 미확인(낡음 · 관측 없음)이면
// 축을 모두 관측 없음으로 바꾼다 - 낡은 관측을 지금 사실로 안 쓴다. 조용함은 마지막 관측을 기준으로 쓴다.
func readObsCard(ctx context.Context, r *obsReader, wt string, active bool, hub *judge.HubStreams) obsCard {
	var c obsCard
	if w, ok := r.worktree(wt); ok {
		c.known = true
		c.head = deref(w.HeadSHA)
		if !w.Detached {
			c.branch = deref(w.Branch)
		}
	}
	local := r.local()
	if c.known && c.branch != "" && c.branch != r.defBranch {
		c.hasBranch = true
		if local == "" || c.head == "" {
			e := r.miss("기본 브랜치 끝 · HEAD")
			c.f = branchFacts{forkErr: e, pathsErr: e, aheadErr: e}
		} else {
			if c.f.fork, c.f.forkErr = r.MergeBase(ctx, local, c.head); c.f.forkErr == nil {
				c.f.paths, c.f.delta, c.f.pathsErr = r.ChangedPaths(ctx, c.f.fork, c.head)
			}
			c.f.ahead, _, c.f.aheadErr = r.AheadBehind(ctx, c.head, local)
		}
	}
	c.sn.at = r.row.ObservedAt
	c.sn.paths, c.sn.pathsErr = r.UncommittedPaths(ctx, wt)
	c.sn.delta, c.sn.deltaErr = r.UncommittedDelta(ctx, wt)

	in := judge.ShadowDeviceIn{HasRow: r.has, Age: r.age(), LastSeen: r.row.LastSeen, ReceivedAt: r.row.ReceivedAt, Active: active}
	if hub != nil {
		in.HubSeen, in.HubKnown = hub.Seen(r.machine, r.row.ReceivedAt)
	}
	for _, err := range []error{c.sn.pathsErr, c.f.pathsErr} {
		var ae *ObsAxisError
		switch {
		case obsTruncated(err):
			in.Truncated = true
		case errors.As(err, &ae):
			in.AxisError = true
		}
	}
	if !c.known && r.has {
		in.AxisError = true // 그 기기 관측에 워크트리가 없다 - 그 카드 몫은 못 읽었다
	}
	state, why := judge.ObsDeviceState(in)
	c.fresh = obsFreshness(r, state, why)
	if state == judge.DevUnknown && (why == judge.WhyNone || why == judge.WhyUnseen || why == judge.WhyStale || why == judge.WhySlowCadence) {
		e := r.miss("관측이 낡았다 - 미확인")
		c.f = branchFacts{forkErr: e, pathsErr: e, aheadErr: e}
		c.sn = wtSnap{pathsErr: e, deltaErr: e}
	}
	return c
}

// obsFreshness 는 기기 몫 상태 하나의 표시 값이다.
func obsFreshness(r *obsReader, state, why string) model.ObsFreshness {
	f := model.ObsFreshness{Machine: r.machine, State: state, Why: why}
	if r.has {
		age := int64(r.age().Seconds())
		f.AgeS = &age
	}
	return f
}

// obsDevice 는 파생 한 번에 쓴 기기 몫 상태 하나를 센다 - 같은 기기는 나쁜 쪽(judge.WorseDeviceState)이 남는다.
func (d *derive) obsDevice(f model.ObsFreshness) {
	for i, cur := range d.obs {
		if cur.Machine == f.Machine {
			st, why := judge.WorseDeviceState(cur.State, cur.Why, f.State, f.Why)
			if st != cur.State || why != cur.Why {
				f.State, f.Why = st, why
				d.obs[i] = f
			}
			return
		}
	}
	d.obs = append(d.obs, f)
}

// hubNow 는 기기 스트림 허브의 지금 사실이다(허브가 안 걸렸으면 nil - 조용함을 확인 못 한다).
func (s *Service) hubNow() *judge.HubStreams {
	f := s.streams.Load()
	if f == nil || *f == nil {
		return nil
	}
	h := (*f)()
	return &h
}

// signalActive 는 세션의 마지막 신호가 judge.ShadowActiveSignal 안인가다(기기 몫 상태의 「활동 중」 - 낡음을 stale 과 slow_cadence 로 가른다).
func signalActive(sig map[model.SignalKind]time.Time, now time.Time) bool {
	var last time.Time
	for _, at := range sig {
		if at.After(last) {
			last = at
		}
	}
	return judge.ShadowPhase(last, now) == "active"
}
