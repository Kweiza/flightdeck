package service

import (
	"context"
	"path/filepath"
	"sort"
	"strings"

	"github.com/kweiza/flightdeck/internal/gitreader"
	"github.com/kweiza/flightdeck/internal/judge"
	"github.com/kweiza/flightdeck/internal/model"
	"github.com/kweiza/flightdeck/internal/store"
)

// 서버 git 읽기 방식(설계 「마운트 제거」). 서버가 저장소를 마운트해 git 으로 읽던 마운트 리더는 깃발(FD_GIT_READER) 뒤에 남는다:
//
//   - mount(기본 · 빈 값): 지금 운영 그대로 - 마운트 주인 길의 기기와 프로젝트 단위 읽기는 서버 마운트로 읽는다.
//   - observed: 관측이 있으면 관측, 없으면 마운트(물음마다 물러난다).
//   - observed-only: 서버는 git 을 **한 번도** 안 부른다 - 모든 읽기가 기기 관측이다. 마운트를 뗀 배치(compose.observed.yaml)가 이 값이다.
//
// 소유자 밖 계정의 기기는 세 값 모두에서 그 기기의 관측만 읽는다(JudgeGitRoute). 마운트 리더와 project.path 를 지우는 것은 마운트를 뗀
// 배치가 일주일 안정한 뒤 따로 한다(뒤늦은 작업) - 그동안 mount 로 되돌릴 수 있다.

// GitReadMode 는 서버가 git 사실을 어디서 읽나다(fd serve 의 FD_GIT_READER).
type GitReadMode int

const (
	// GitReadMount 는 지금 운영 그대로다(기본).
	GitReadMount GitReadMode = iota
	// GitReadObserved 는 관측이 있으면 관측, 없으면 마운트다.
	GitReadObserved
	// GitReadObservedOnly 는 관측만이다 - 서버 마운트를 안 읽는다(마운트 리더를 짓지 않는다).
	GitReadObservedOnly
)

// String 은 깃발 글자다(/healthz 의 git_reader 칸 · 로그).
func (m GitReadMode) String() string {
	switch m {
	case GitReadObserved:
		return "observed"
	case GitReadObservedOnly:
		return "observed-only"
	}
	return "mount"
}

// ParseGitReadMode 는 깃발 글자를 읽는다. 빈 값 · mount 는 기본이다. 모르는 글자는 (기본, 거짓)이다 - 틀린 글자가 지금 운영의 읽는 길을
// 바꾸지 않게 부르는 쪽이 기본으로 두고 경고한다.
func ParseGitReadMode(v string) (GitReadMode, bool) {
	switch strings.ToLower(strings.TrimSpace(v)) {
	case "", "mount":
		return GitReadMount, true
	case "observed":
		return GitReadObserved, true
	case "observed-only":
		return GitReadObservedOnly, true
	}
	return GitReadMount, false
}

// WithGitReadMode 는 서버 git 읽기 방식을 정한다(fd serve 의 FD_GIT_READER). 기본은 GitReadMount.
func WithGitReadMode(m GitReadMode) Option {
	return func(s *Service) { s.gitMode = m }
}

// GitReadMode 는 이 서버의 git 읽기 방식이다.
func (s *Service) GitReadMode() GitReadMode { return s.gitMode }

// mountOn 은 저장소 경로 path 를 서버 마운트로 읽을 수 있는가다: 깃발이 observed-only 가 아니고 경로가 있다.
func (s *Service) mountOn(path string) bool {
	return s.gitMode != GitReadObservedOnly && strings.TrimSpace(path) != ""
}

// projectGit 은 프로젝트 단위 읽기(기본 브랜치 끝 · 명부 · 서브 프로젝트 낡음 · finish 선행 후보 · 조상 판정 · 진단)의 리더다 - mode 의
// 자리에 선다. 깃발대로 고른다:
//
//   - mount: 프로젝트 마운트 경로가 있으면 마운트(지금 운영 그대로), 없으면 관측.
//   - observed: 관측이 있으면 물음마다 관측 먼저, 관측 없음이면 마운트(fallbackReader).
//   - observed-only: 관측만 - 서버는 git 을 안 부른다.
//
// 읽을 곳이 없으면(마운트도 관측도 없다) nil 이다 - 부르는 쪽의 옛 「경로 없음」 갈래로 간다.
func (s *Service) projectGit(ctx context.Context, proj model.Project, mode readMode) GitReader {
	mount := s.mountOn(proj.Path)
	if mount && s.gitMode == GitReadMount {
		return s.gitIn(proj.Path, mode)
	}
	obs := s.projectObs(ctx, proj)
	switch {
	case obs != nil && mount:
		return fallbackReader{obs: obs, mount: s.gitIn(proj.Path, mode)}
	case obs != nil:
		return obs
	case mount:
		return s.gitIn(proj.Path, mode)
	}
	return nil
}

// projectObs 는 프로젝트 proj 의 프로젝트 단위 관측 리더다(mergeProjectObs). 관측이 하나도 없거나 못 읽으면 nil 이다 - 못 읽은 것은
// 로그에 남기고 관측 없음으로 간다(부르는 쪽은 「모름」이지 「0」이 아니다).
//
// ★ 프로젝트 단위 사실에는 기기 몫 낡음(judge.ObsDeviceState)을 안 건다 - 기본 브랜치 끝 · 나무 사실은 카드의 미커밋처럼 그 기기 세션의
// 지금 의도가 아니라 커밋된 사실이라, 마지막 관측의 값이 「그때의 사실」로 참이다. 나이는 관측 없음 오류가 함께 말한다.
func (s *Service) projectObs(ctx context.Context, proj model.Project) *obsReader {
	if proj.ID == "" {
		return nil
	}
	warn := func(what string, err error) {
		s.log.WarnContext(ctx, "프로젝트 관측을 못 읽었다 - 관측 없음으로 간다", "project", clip(proj.ID, 64), "what", what, "error", err.Error())
	}
	var ms []string
	if err := s.st.ReadTx(ctx, func(q store.Reader) error {
		var err error
		ms, err = store.ObsProjectMachines(ctx, q, proj.ID)
		return err
	}); err != nil {
		warn("observations", err)
		return nil
	}
	// ★ 프로젝트 단위 사실(기본 브랜치 끝 · 나무 사실 · 프로젝트 워크트리 목록)은 마운트 주인 길의 기기(소유자 계정의 마운트 기기 · 계정 없는 옛 머신) 관측만
	// 고른다 - 소유자 밖 계정 기기의 관측이 프로젝트 사실을 정하거나 그 기기 워크트리가 프로젝트 목록에 섞이지 않게(카드의 읽는 길과 같은
	// 규칙, machineMountHosts). 소유자 밖 기기의 몫은 제 카드에만 실린다(routeMachines).
	op := s.machineMountHosts(ctx, ms, warn)
	owned := ms[:0:0]
	for _, m := range ms {
		if op[m] {
			owned = append(owned, m)
		}
	}
	if len(owned) == 0 {
		return nil
	}
	var data store.ObsShadowData
	if err := s.st.ReadTx(ctx, func(q store.Reader) error {
		var err error
		data, err = store.ObsShadowView(ctx, q, proj.ID, owned)
		return err
	}); err != nil {
		warn("observations", err)
		return nil
	}
	row, ok := mergeProjectObs(data.Repos)
	if !ok {
		return nil
	}
	def := proj.DefaultBranch
	if def == "" {
		def = row.DefaultName
	}
	return newObsReader(row.Machine, def, row, true, s.now())
}

// mergeProjectObs 는 기기별 관측 행을 프로젝트 단위 스냅숏 하나로 접는다. 순수 함수다. 기본 브랜치 · 나무 축 · 나이 · 기기는 마지막
// 관측이 가장 새로운 행(같으면 기기 id 가 작은 것)의 것이고, 워크트리는 모든 행의 합이다 - 그 행의 워크트리가 먼저(메인 워크트리의 HEAD 가
// 그 기기 것), 다른 행은 관측이 새로운 차례로 잇고, 같은 경로는 앞의 것만 둔다. 행이 없으면 거짓이다.
func mergeProjectObs(rows map[string]store.ObsShadowRepo) (store.ObsShadowRepo, bool) {
	if len(rows) == 0 {
		return store.ObsShadowRepo{}, false
	}
	order := make([]store.ObsShadowRepo, 0, len(rows))
	for _, r := range rows {
		order = append(order, r)
	}
	sort.Slice(order, func(i, j int) bool {
		if !order[i].ObservedAt.Equal(order[j].ObservedAt) {
			return order[i].ObservedAt.After(order[j].ObservedAt)
		}
		return order[i].Machine < order[j].Machine
	})
	out := order[0]
	out.Worktrees = nil
	seen := map[string]bool{}
	for _, r := range order {
		for _, w := range r.Worktrees {
			p := filepath.Clean(w.Path)
			if seen[p] {
				continue
			}
			seen[p] = true
			out.Worktrees = append(out.Worktrees, w)
		}
	}
	return out, true
}

// samePath 는 관측 워크트리 목록의 경로 맞대기다 - 경로를 정리(Clean)만 한다. 서버 파일 시스템의 실경로 풀이(realPath)는 마운트 목록에만
// 뜻이 있다 - 마운트가 없는 서버에서 풀면 모든 경로가 못 풀려 미확인이 된다.
func samePath(p string) (string, bool) {
	if strings.TrimSpace(p) == "" {
		return "", false
	}
	return filepath.Clean(p), true
}

// mountOffError 는 observed-only 서버의 마운트 읽기다 - 마운트 리더 자리에 서서 git 을 안 부르고 관측 없음(model.ErrNotObserved)으로 답한다.
type mountOffError struct{}

func (mountOffError) Error() string {
	return "서버 마운트를 안 읽는다(FD_GIT_READER=observed-only) - 서버는 git 을 안 부르고 기기 관측으로만 읽는다"
}

func (mountOffError) Unwrap() error { return model.ErrNotObserved }

var errMountOff error = mountOffError{}

// mountOffReader 는 observed-only 서버의 git 팩토리가 내는 리더다(New). 경로로 마운트를 여는 남은 자리(워크스페이스 멤버 경로 같은)가
// 있어도 git 프로세스가 안 뜨고 미확인으로 흐른다.
type mountOffReader struct{}

var _ GitReader = mountOffReader{}

func (mountOffReader) Refs(context.Context) ([]model.RefState, error) { return nil, errMountOff }
func (mountOffReader) Ref(context.Context, string) (model.RefState, error) {
	return model.RefState{}, errMountOff
}
func (mountOffReader) Worktrees(context.Context) ([]gitreader.Worktree, error) {
	return nil, errMountOff
}
func (mountOffReader) BoundedWorktrees(context.Context) ([]gitreader.Worktree, error) {
	return nil, errMountOff
}
func (mountOffReader) ChangedPaths(context.Context, string, string) ([]string, map[string]model.LineDelta, error) {
	return nil, nil, errMountOff
}
func (mountOffReader) MergeBase(context.Context, string, string) (string, error) {
	return "", errMountOff
}
func (mountOffReader) BoundedMergeBase(context.Context, string, string) (string, error) {
	return "", errMountOff
}
func (mountOffReader) UncommittedPaths(context.Context, string) ([]string, error) {
	return nil, errMountOff
}
func (mountOffReader) UncommittedDelta(context.Context, string) (map[string]model.LineDelta, error) {
	return nil, errMountOff
}
func (mountOffReader) AheadBehind(context.Context, string, string) (int, int, error) {
	return 0, 0, errMountOff
}
func (mountOffReader) Ancestry(context.Context, string, string) (judge.AncestryResult, error) {
	return judge.AncestryUnknown, errMountOff
}
func (mountOffReader) BoundedAncestry(context.Context, string, string) (judge.AncestryResult, error) {
	return judge.AncestryUnknown, errMountOff
}
func (mountOffReader) FileAt(context.Context, string, string) ([]byte, error) {
	return nil, errMountOff
}
func (mountOffReader) BranchTip(context.Context, string) (string, error) { return "", errMountOff }
func (mountOffReader) TreeFacts(context.Context, string, []string) (model.TreeFacts, error) {
	return model.TreeFacts{}, errMountOff
}
func (mountOffReader) RenamedPaths(context.Context, string, string) (model.Renames, error) {
	return model.Renames{}, errMountOff
}

// 진단(ProjectAxis.Source)이 말하는 읽은 곳.
const (
	gitSourceMount    = "mount"
	gitSourceObserved = "observed"
	gitSourceBoth     = "mount+observed"
)

// gitSourceOf 는 projectGit 이 낸 리더가 무엇으로 읽나다.
func gitSourceOf(g GitReader) string {
	switch g.(type) {
	case *obsReader:
		return gitSourceObserved
	case fallbackReader:
		return gitSourceBoth
	}
	return gitSourceMount
}
