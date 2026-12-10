package observe

import (
	"unicode/utf8"

	"github.com/kweiza/flightdeck/internal/gitreader"
	"github.com/kweiza/flightdeck/internal/judge"
	"github.com/kweiza/flightdeck/internal/model"
)

// 채집의 날값 - Collector 가 git 으로 채우고 Encode 가 송신 꼴로 옮긴다. 오류는 사유 코드(axisCode)만 담는다(stderr · 경로 원문 없음).

// 축 오류 사유 코드(서버로 가는 errors 의 값).
const (
	ErrGitFailed      = "git_failed"
	ErrTimeout        = "timeout"
	ErrPrunable       = "prunable"
	ErrNotInRepo      = "not_in_repo"
	ErrUnrepPath      = "unrepresentable_path"
	ErrTooLarge       = "too_large"
	ErrBodyTooLarge   = "body_too_large"
	ErrOutputTooLarge = "output_too_large"
	ErrNoBase         = "no_base"       // 기본 브랜치의 로컬 끝이 없어 갈래 · 앞섬 · 바뀐 경로를 잴 기준이 없다
	ErrFilterDriver   = "filter_driver" // filter 드라이버(clean · process)가 설정된 워크트리라 미커밋 축을 읽지 않았다(외부 프로그램 실행 0)
)

// AxisRead 는 경로 축 하나(changed · uncommitted)의 채집이다. Err 가 있으면 축이 실패한 것이다.
type AxisRead struct {
	Paths []string
	Delta map[string]model.LineDelta
	Err   string
}

// TreeRead 는 커밋 하나의 나무 사실이다. Asked 는 물은 범위 경로(서버의 tree_paths)다.
type TreeRead struct {
	Facts model.TreeFacts
	Asked []string
	Err   string
}

// WorktreeFacts 는 워크트리 하나의 채집이다. Errors 는 축 이름 → 사유 코드(축 객체가 없는 축만).
type WorktreeFacts struct {
	Path                               string
	IsMain, Detached, Locked, Prunable bool
	Head, Branch, Fork                 string
	Ahead                              *int64
	Changed, Uncommitted               *AxisRead
	Tree                               *TreeRead
	Errors                             map[string]string
}

// AnswerSet 은 이번 관측에 싣는 want 의 답이다.
type AnswerSet struct {
	Ancestry []model.ObsAncestryAnswer
	Files    []model.ObsFileAnswer
}

// RepoFacts 는 저장소 하나의 채집이다. At 은 채집을 **시작한** 순간이다(나이의 기준점).
type RepoFacts struct {
	At          Stamp
	Branch      string
	LocalSHA    string
	Remote      *gitreader.RemoteTip // gitreader 가 증명했다고 낸 것 - 싣고 나무를 읽는 판정은 ProvenRemote 하나다
	DefaultTree *TreeRead
	Worktrees   []WorktreeFacts
	Fingerprint []string
	Answers     AnswerSet
}

// ProvenRemote 는 원격 끝을 기본 브랜치의 끝으로 써도 되는가다 - 셋(원격 이름 · 끝 · 시각)이 모두 서버 꼴로 증명됐다. 순수 함수다.
// 채집(기본 브랜치 나무를 읽을 커밋)과 인코딩(원격 셋을 싣는가)이 이 술어 하나를 지난다 - 둘이 갈리면 서버는 로컬 끝을 고르는데 나무는
// 원격 커밋 것이 실린다.
func ProvenRemote(r *gitreader.RemoteTip) bool {
	return r != nil && judge.ObsIsSHA(r.SHA) && judge.ObsRefName(r.Remote) && utf8.ValidString(r.Remote) && !r.FetchedAt.IsZero()
}
