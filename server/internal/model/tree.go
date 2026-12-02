package model

import (
	"context"
	"errors"
	"maps"
	"slices"
)

// 나무 사실: 커밋 하나의 나무에서 읽은 최상위 이름과, 물은 경로마다 그 자리에 항목이 있는가(서브 프로젝트 낡음 판정의 재료).
//
// 지금은 서버가 마운트한 저장소를 git 으로 읽는 리더(gitreader)가 답한다. 관측 리더(U-OBS · U-REG 뒤)도 같은 꼴로 답한다 - 판정은 누가
// 답했는지 모르고 Source · TopTruncated · 키 없음 · 오류 코드만 본다. 그래서 이 꼴은 judge 가 부를 수 있는 model 에 둔다.

// 나무 사실을 답한 쪽이다.
const (
	// TreeSourceMount 는 서버가 마운트한 저장소의 git 이 답했다는 뜻이다. 커밋은 내용 주소이고 리더가 바꿈 개체(refs/replace)를 끄므로
	// 같은 입력이면 늘 같은 답이다 - 오래 기억해도 된다(Immutable).
	TreeSourceMount = "mount"
	// TreeSourceObserved 는 관측 리더가 답했다는 뜻이다. 같은 커밋이라도 다음 관측 세대(Generation)에서 빠졌던 키가 채워질 수 있어
	// 오래 기억하지 않는다.
	TreeSourceObserved = "observed"
)

// TreeTopMaxNames 는 최상위 이름 수의 상한이다. 마운트 리더는 넘으면 자르지 않고 거절한다(TreeErrTooLarge) - 잘린 목록을 기준으로
// 삼으면 잘린 뒤 이름이 모두 「새 최상위」로 읽힌다. 관측 리더는 잘랐으면 TopTruncated 를 단다.
const TreeTopMaxNames = 4096

// TreeName 은 최상위 항목 하나다.
type TreeName struct {
	// Name 은 이름을 UTF-8 로 정규화한 것이다(깨진 바이트 묶음 하나가 U+FFFD 하나). 저장 · 응답 · 재생이 같은 글을 쓰게 읽는 자리
	// 한 곳에서 정규화한다.
	Name string `json:"name"`
	// Gitlink 는 그 자리가 서브모듈 자리(160000 commit)라는 뜻이다. 새 최상위 판정에서는 빼고, 경로 있음에서는 있음으로 본다.
	Gitlink bool `json:"gitlink,omitempty"`
	// Lossy 는 원래 이름이 UTF-8 이 아니라 Name 이 치환값이라는 뜻이다. **표시용만이다** - 서로 다른 이름 둘이 같은 Name 이 될 수
	// 있어 경로 정체성 · 쓰기(set) 목적지로 쓰지 않는다.
	Lossy bool `json:"lossy,omitempty"`
}

// TreeFacts 는 커밋 하나의 나무 사실이다.
type TreeFacts struct {
	Commit string `json:"commit"` // 읽은 커밋(저장소 개체 형식의 전체 OID)
	Source string `json:"source"` // TreeSourceMount | TreeSourceObserved. 비면 출처를 모른다(기억하지 않는다)
	// Generation 은 관측 리더의 관측 세대다(마운트 리더는 0). 같은 커밋의 답이라도 세대가 다르면 다른 관측이다.
	Generation int64 `json:"generation,omitempty"`
	// Top 은 루트 나무의 항목 전부다(gitlink 포함, git 의 나무 순서 그대로). 빈 나무면 빈 목록이다.
	Top []TreeName `json:"top"`
	// TopTruncated 는 관측 리더가 Top 을 잘랐다는 뜻이다. 마운트 리더는 늘 false 다(넘치면 오류).
	TopTruncated bool `json:"top_truncated,omitempty"`
	// Present 는 물은 경로마다 그 커밋 나무의 그 자리에 항목이 있는가다(종류를 가리지 않는다: 파일 · 디렉토리 · 심볼릭 링크 ·
	// gitlink). **키가 없으면 미확인이다**(리더가 그 경로를 거절했거나 못 물었다) - false(없음 확정)와 다르다.
	Present map[string]bool `json:"present"`
}

// TopNames 는 최상위 이름 전부(gitlink 포함)를 git 의 나무 순서로 낸다 - ack 의 기준(base_top)이 이 꼴로 남는다(0.68.0 의 TopNames 와
// 같은 목록). 빈 나무면 빈 목록이지 nil 이 아니다: ack 는 nil 을 「기준을 못 읽었다」로 읽는다.
func (f TreeFacts) TopNames() []string {
	out := make([]string, 0, len(f.Top))
	for _, n := range f.Top {
		out = append(out, n.Name)
	}
	return out
}

// Immutable 은 이 답을 오래 기억해도 되는가다: 마운트 리더가 잘리지 않은 목록으로 답했을 때만 참이다. 관측 답 · 출처 모름 · 잘린 답은
// 다음 읽기에서 달라질 수 있다.
func (f TreeFacts) Immutable() bool { return f.Source == TreeSourceMount && !f.TopTruncated }

// Clone 은 목록 · 맵을 새로 뜬 사본이다. 메모가 쥔 값을 부르는 쪽이 고쳐도 메모가 안 바뀌게 한다.
func (f TreeFacts) Clone() TreeFacts {
	f.Top = slices.Clone(f.Top)
	f.Present = maps.Clone(f.Present)
	return f
}

// memoStringCost 는 메모 바이트 셈에서 글 하나에 더하는 머리 값이다(문자열 머리 · 맵 칸). 정확한 메모리가 아니라 상한을 지키는 셈이다.
const memoStringCost = 32

// MemoBytes 는 메모가 이 값을 쥘 때 세는 바이트다(글 바이트 + 글마다 memoStringCost).
func (f TreeFacts) MemoBytes() int64 {
	n := int64(len(f.Commit)+len(f.Source)) + 2*memoStringCost
	for _, t := range f.Top {
		n += int64(len(t.Name)) + memoStringCost
	}
	for p := range f.Present {
		n += int64(len(p)) + memoStringCost
	}
	return n
}

// Rename 은 옮김 한 쌍이다(From 은 옛 커밋의 경로, To 는 새 커밋의 경로). 이름은 UTF-8 로 정규화했다.
type Rename struct {
	From string `json:"from"`
	To   string `json:"to"`
	// Lossy 는 From · To 가운데 하나라도 원래 바이트가 UTF-8 이 아니었다는 뜻이다. 이런 쌍은 옮김의 증거로 쓰지 않는다 - 다른 이름
	// 둘이 같은 치환값이 되어 「같은 꼬리」로 읽힐 수 있다.
	Lossy bool `json:"lossy,omitempty"`
	// Ambiguous 는 옛 경로의 내용(blob)과 같은 내용의 목적지가 To 말고도 있거나, 내용이 같은 옮김(R100)이 아니라 유사도로 고른 짝이라는
	// 뜻이다 - git 이 고른 짝은 후보 가운데 하나일 뿐이라 이런 쌍도 옮김의 증거로 쓰지 않는다(구체 명령을 짓지 않는다).
	Ambiguous bool `json:"ambiguous,omitempty"`
}

// Renames 는 두 커밋 사이의 옮김과 지움이다(옮김 제안의 재료).
type Renames struct {
	From   string   `json:"from"`
	To     string   `json:"to"`
	Source string   `json:"source"`
	Pairs  []Rename `json:"pairs"`
	// Deleted 는 옮김으로 짝지어지지 않고 사라진 경로다. 폴더 하나가 통째로 옮겨졌는지(부분 옮김이 아닌지)를 가르는 재료다.
	Deleted []string `json:"deleted"`
}

// Immutable 은 이 답을 오래 기억해도 되는가다(마운트 리더의 답만).
func (r Renames) Immutable() bool { return r.Source == TreeSourceMount }

// Clone 은 목록을 새로 뜬 사본이다.
func (r Renames) Clone() Renames {
	r.Pairs = slices.Clone(r.Pairs)
	r.Deleted = slices.Clone(r.Deleted)
	return r
}

// MemoBytes 는 메모가 이 값을 쥘 때 세는 바이트다.
func (r Renames) MemoBytes() int64 {
	n := int64(len(r.From)+len(r.To)+len(r.Source)) + 3*memoStringCost
	for _, p := range r.Pairs {
		n += int64(len(p.From)+len(p.To)) + 2*memoStringCost
	}
	for _, d := range r.Deleted {
		n += int64(len(d)) + memoStringCost
	}
	return n
}

// 나무 사실을 못 읽은 사유 코드다. 판정(judge)은 이 코드만 받는다 - git stderr 원문은 응답에 싣지 않는다.
const (
	TreeErrInvalid     = "invalid_input"        // 입력이 계약 밖이다: 저장소 개체 형식의 전체 OID 가 아니다 · 브랜치 이름 꼴이 아니다 · 경로가 상한을 넘는다
	TreeErrNoRef       = "no_ref"               // 그 브랜치(refs/heads/<이름>)가 없다
	TreeErrNotCommit   = "not_commit"           // 그 OID 의 개체가 없거나 커밋이 아니다(태그 · 나무 OID 를 커밋으로 안 받는다)
	TreeErrTooLarge    = "too_large"            // 출력 바이트 · 이름 수 · 쌍 수가 상한을 넘었다. 자르지 않고 거절한다
	TreeErrNoisy       = "stderr_overflow"      // git 이 stderr 를 상한 넘게 냈다
	TreeErrOutside     = "repo_outside"         // gitdir · 공통 디렉토리 · 개체 저장소(alternates 포함)가 저장소 경로 밖이다
	TreeErrLazyFetch   = "lazy_fetch_unguarded" // 부분 클론인데 이 git 은 빠진 개체 가져오기(원격 접근)를 끌 줄 모른다
	TreeErrIncomplete  = "renames_incomplete"   // git 이 옮김 탐지를 끝까지 하지 않았다(renameLimit 등) - 옮김 목록이 전부가 아니다
	TreeErrBudget      = "diff_budget"          // 이 요청이 띄울 수 있는 diff 수를 다 썼다
	TreeErrNoMergeBase = "no_merge_base"        // 두 커밋에 공통 조상이 없다(갈래 지점이 없다)
	TreeErrTimeout     = "timeout"              // 시간 안에 못 읽었다(요청 예산 · git 한 번의 상한 · 자리 · 같은 읽기 기다림)
	TreeErrNotObserved = "not_observed"         // 관측 리더가 그 커밋 · 경로를 관측하지 않았다
	TreeErrGit         = "git_failed"           // 그 밖의 git 실패
)

// ErrNotObserved 는 관측 리더가 그 커밋을 관측하지 않았다는 표식이다(errors.Is). 마운트 리더는 내지 않는다.
var ErrNotObserved = errors.New("관측되지 않았다")

// TreeError 는 나무 사실 읽기의 실패다. Code 는 위 사유 코드 하나다.
type TreeError struct {
	Code string
	Err  error
}

func (e *TreeError) Error() string {
	if e.Err == nil {
		return "나무 사실 " + e.Code
	}
	return "나무 사실 " + e.Code + ": " + e.Err.Error()
}

func (e *TreeError) Unwrap() error { return e.Err }

// TreeErrCode 는 err 의 사유 코드다. nil 이면 빈 글(읽었다)이다. 리더가 코드를 단 실패는 그 코드, 관측 안 됨은 not_observed, 문맥
// 마감 · 취소(자리 · 같은 읽기 기다림 포함)는 timeout, 나머지는 git_failed 다 - 모르는 실패를 「없음」으로 읽지 않게 늘 코드가 있다.
func TreeErrCode(err error) string {
	var te *TreeError
	switch {
	case err == nil:
		return ""
	case errors.As(err, &te) && te.Code != "":
		return te.Code
	case errors.Is(err, ErrNotObserved):
		return TreeErrNotObserved
	case errors.Is(err, context.DeadlineExceeded), errors.Is(err, context.Canceled):
		return TreeErrTimeout
	default:
		return TreeErrGit
	}
}
