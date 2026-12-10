package gitreader

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"

	"github.com/kweiza/flightdeck/internal/judge"
	"github.com/kweiza/flightdeck/internal/model"
)

// 나무 사실 - 서브 프로젝트 낡음 판정의 재료(model.TreeFacts · model.Renames)를 **마운트한 저장소에서** 읽는다.
//
// 신뢰 경계(저장소 내용과 커밋 · 경로 인자는 우리가 쓴 것이 아니다):
//
//   - 실행 자리는 Reader 의 저장소 경로 하나다(runCapped). 세션이 댄 워크트리 경로를 -C 로 열지 않는다.
//   - 커밋은 저장소 개체 형식에 맞는 전체 OID 만 받고, 그 개체가 정말 커밋인지 잰다(태그 · 나무 OID 를 커밋으로 안 받는다).
//     브랜치 끝은 refs/heads/<이름> 을 **정확히** 맞춘 ref 에서만 읽는다(BranchTip) - 짧은 이름은 같은 이름의 태그로 풀린다.
//   - 이 저장소를 여는 새 읽기 입구(BranchTip · TreeFacts · RenamedPaths · BoundedWorktrees · BoundedAncestry · BoundedMergeBase)는 모두
//     읽기 git 을 띄우기 전에 같은 경계 검사(boundary)를 지난다: gitdir · 공통 디렉토리 · 개체 저장소(alternates 를 따라간 곳까지)가
//     저장소 경로 안인지 심볼릭 링크를 푼 실경로로 잰다. 경로는 git 과 같은 순서로 푼다(성분을 이은 뒤 실경로 - 정리 먼저 금지).
//     나무 안 심볼릭 링크를 안 따라가는 것(개체 DB 만 읽는다)과는 다른 축이다. 검사와 실행 사이 바꿔치기는 저장소 쓰기 권한이 전제라
//     막지 않는다(DESIGN 한계).
//   - 바꿈 개체(refs/replace)와 부분 클론의 원격 가져오기는 끈다(gitEnv). 끌 줄 모르는 옛 git(2.45 전)이면 부분 클론 설정이 하나라도
//     있을 때 원격 접근 전에 거절한다.
//   - 출력은 흐름마다 읽는 즉시 바이트로 묶고(runCapped), 이름 · 쌍 수도 묶는다. 넘치면 자르지 않고 거절한다.
//   - 경로는 -z 로 읽고 --literal-pathspecs · -- 로 묻는다. 맞대기는 원바이트로 한다 - UTF-8 치환값(TreeName.Lossy)은 표시용만이다.
//
// 실패는 늘 *model.TreeError(사유 코드)다. 부르는 쪽은 그 코드만 판정 · 응답에 싣는다.

// BranchTip 은 브랜치 refs/heads/<name> 이 가리키는 커밋의 전체 OID 다. 그 ref 가 없으면 no_ref 다.
//
// ★ for-each-ref 로 읽고 ref 이름이 정확히 같은 레코드만 받는다. rev-parse · log 에 `refs/heads/x` 를 주면 그 ref 가 없을 때
// `refs/tags/refs/heads/x` 같은 다른 ref 로 풀릴 수 있다. 개체는 안 읽는다(커밋인지는 TreeFacts 가 잰다).
//
// ★ 그 ref 가 git 심볼릭 ref(내용 `ref: refs/heads/x`)면 따라가지 않고 invalid_input 이다. git 은 대상 ref 를 읽어 그 OID 를 내는데,
// 경계 검사(refsWithin)는 물은 ref 파일만 잰다 - 대상 파일이 밖을 가리키는 링크면 남의 OID 가 영속 기준(ack)이 된다.
func (r *Reader) BranchTip(ctx context.Context, name string) (string, error) {
	if err := validBranchName(name); err != nil {
		return "", r.treeFail(ctx, "브랜치 끝", name, treeErr(model.TreeErrInvalid, err))
	}
	ref := "refs/heads/" + name
	if _, err := r.boundary(ctx, ref); err != nil {
		return "", r.treeFail(ctx, "브랜치 끝", name, err)
	}
	out, _, err := r.runCapped(ctx, smallStdoutMax, "for-each-ref", "--format=%(refname)%00%(symref)%00%(objectname)%00", ref)
	if err != nil {
		return "", r.treeFail(ctx, "브랜치 끝", name, treeErr(model.TreeErrGit, err))
	}
	oid, found, err := parseBranchTip(out, ref)
	switch {
	case errors.Is(err, errSymbolicRef):
		return "", r.treeFail(ctx, "브랜치 끝", name, treeErr(model.TreeErrInvalid, err))
	case err != nil:
		return "", r.treeFail(ctx, "브랜치 끝", name, treeErr(model.TreeErrGit, err))
	case !found:
		return "", r.treeFail(ctx, "브랜치 끝", name, treeErr(model.TreeErrNoRef, fmt.Errorf("%s 가 없다", ref)))
	}
	return oid, nil
}

// TreeFacts 는 커밋 commit 의 최상위 항목과, paths 의 경로마다 그 자리에 항목이 있는가를 읽는다(model.TreeFacts 의 계약).
//
//   - 최상위는 한 번의 ls-tree 다. 항목이 model.TreeTopMaxNames 를 넘거나 출력이 treeStdoutMax 를 넘으면 too_large 다.
//   - 경로는 정렬 · 중복 제거하고 treePathsMax 를 넘으면 invalid_input 이다. treePathOK 를 못 지나는 경로는 키를 뺀다(미확인).
//   - 성분 하나인 경로는 최상위 원목록에서 답한다(git 을 더 안 부른다). 둘 이상은 조상 · 자손이 섞이지 않는 층마다, 인자 바이트
//     묶음마다 `--literal-pathspecs ls-tree --full-tree <c> -- 경로…` 로 묻는다. 묶음 하나라도 실패하면 전체가 오류다 - 일부 경로만
//     「없음」으로 남기지 않는다.
//   - 재귀 열거를 하지 않는다. 비용은 물은 경로의 조상 나무에 비례하고 저장소 크기와 무관하다.
func (r *Reader) TreeFacts(ctx context.Context, commit string, paths []string) (model.TreeFacts, error) {
	asked, err := treeQuery(paths)
	if err != nil {
		return model.TreeFacts{}, r.treeFail(ctx, "나무 사실", commit, treeErr(model.TreeErrInvalid, err))
	}
	if err := r.readable(ctx, commit); err != nil {
		return model.TreeFacts{}, r.treeFail(ctx, "나무 사실", commit, err)
	}
	entries, err := r.lsTree(ctx, commit, nil)
	if err != nil {
		return model.TreeFacts{}, r.treeFail(ctx, "나무 사실", commit, err)
	}
	if len(entries) > model.TreeTopMaxNames {
		return model.TreeFacts{}, r.treeFail(ctx, "나무 사실", commit, treeErr(model.TreeErrTooLarge,
			fmt.Errorf("최상위 항목이 %d 개다 - 상한 %d 개(자르면 뒤쪽 이름이 새 최상위로 읽힌다)", len(entries), model.TreeTopMaxNames)))
	}
	f := model.TreeFacts{Commit: commit, Source: model.TreeSourceMount, Top: topNames(entries), Present: map[string]bool{}}
	top := make(map[string]bool, len(entries))
	for _, e := range entries {
		top[e.Name] = true
	}
	var deep []string
	for _, p := range asked {
		switch {
		case !treePathOK(p):
			// 키를 안 만든다 - 미확인이다(없음이 아니다).
		case !strings.Contains(p, "/"):
			f.Present[p] = top[p]
		default:
			deep = append(deep, p)
		}
	}
	for _, layer := range ancestryLayers(deep) {
		for _, chunk := range argvChunks(layer, argvChunkBytes) {
			entries, err := r.lsTree(ctx, commit, chunk)
			if err != nil {
				return model.TreeFacts{}, r.treeFail(ctx, "나무 사실", commit, err)
			}
			got, err := matchAsked(entries, chunk)
			if err != nil {
				return model.TreeFacts{}, r.treeFail(ctx, "나무 사실", commit, treeErr(model.TreeErrGit, err))
			}
			maps.Copy(f.Present, got)
		}
	}
	return f, nil
}

// lsTree 는 커밋의 루트(asked 가 비면) 또는 물은 경로들의 자리 항목을 읽는다. 경로는 글자 그대로 묻는다(--literal-pathspecs: `*` ·
// `:(top)` 을 풀지 않는다, `--`: `-` 로 시작하는 경로가 옵션이 안 된다).
func (r *Reader) lsTree(ctx context.Context, commit string, asked []string) ([]lsTreeEntry, error) {
	args := []string{"--literal-pathspecs", "ls-tree", "-z", "--full-tree", commit}
	if len(asked) > 0 {
		args = append(append(args, "--"), asked...)
	}
	out, _, err := r.runCapped(ctx, treeStdoutMax, args...)
	if err != nil {
		return nil, treeErr(model.TreeErrGit, err)
	}
	entries, err := parseLsTreeZ(out)
	if err != nil {
		return nil, treeErr(model.TreeErrGit, err)
	}
	return entries, nil
}

// RenamedPaths 는 커밋 from → to 의 옮김 쌍과 (옮김이 아닌) 지움이다(model.Renames). 경로 제한을 걸지 않는다 - 걸면 목적지가 제한 밖에
// 있는 옮김이 지움으로 읽힌다.
//
//   - 옮김 탐지는 renameLimit 로 묶는다. git 이 탐지를 건너뛰었거나 경고를 냈으면(성공해도 stderr 가 있으면) renames_incomplete 다 -
//     빠진 옮김이 있는 목록을 전부로 읽지 않는다.
//   - 추가(A)를 숨기지 않고 blob OID 와 함께 읽는다(--raw --no-abbrev). 옮긴 쪽 blob 과 같은 blob 을 가진 목적지(추가 · 다른 옮김의
//     목적지)가 그 쌍의 목적지 말고도 있으면 git 이 고른 짝은 여럿 가운데 하나라 그 쌍은 Ambiguous 다(model.Rename). 유사도 옮김
//     (R100 아래)도 Ambiguous 다 - 내용이 바뀐 짝은 옛 OID 로 다른 후보를 셀 수 없다.
//   - 서브모듈 자리(gitlink)의 지움 · 옮김을 숨기지 않는다(--ignore-submodules=none - 저장소 설정 diff.ignoreSubmodules 를 이긴다).
//   - 옮김 · 지움 레코드가 renameRecordsMax 를 넘거나 출력이 treeStdoutMax 를 넘으면 too_large 다.
//   - 바깥 diff · textconv · 색 · 상대 경로 설정을 끈다(저장소 설정이 출력 꼴을 바꾸지 못하게).
func (r *Reader) RenamedPaths(ctx context.Context, from, to string) (model.Renames, error) {
	what := from + ".." + to
	if err := r.readable(ctx, from, to); err != nil {
		return model.Renames{}, r.treeFail(ctx, "옮김", what, err)
	}
	out, stderr, err := r.runCapped(ctx, treeStdoutMax,
		"-c", "diff.renameLimit="+strconv.Itoa(renameLimit), "-c", "diff.renames=true",
		"diff", "-z", "--raw", "--no-abbrev", "--no-color", "--no-ext-diff", "--no-textconv", "--no-relative",
		"--ignore-submodules=none", "-M", from, to, "--")
	if err != nil {
		return model.Renames{}, r.treeFail(ctx, "옮김", what, treeErr(model.TreeErrGit, err))
	}
	if len(bytes.TrimSpace(stderr)) > 0 {
		return model.Renames{}, r.treeFail(ctx, "옮김", what, treeErr(model.TreeErrIncomplete,
			fmt.Errorf("git 이 경고를 냈다(옮김 목록이 전부가 아닐 수 있다): %s", sanitizeExcerpt(stderr, stderrExcerptRunes))))
	}
	pairs, deleted, err := parseRawRenamesZ(out)
	if err != nil {
		return model.Renames{}, r.treeFail(ctx, "옮김", what, treeErr(model.TreeErrGit, err))
	}
	if n := len(pairs) + len(deleted); n > renameRecordsMax {
		return model.Renames{}, r.treeFail(ctx, "옮김", what, treeErr(model.TreeErrTooLarge,
			fmt.Errorf("옮김 · 지움이 %d 건이다 - 상한 %d 건", n, renameRecordsMax)))
	}
	return model.Renames{From: from, To: to, Source: model.TreeSourceMount, Pairs: pairs, Deleted: deleted}, nil
}

// BoundedWorktrees 는 Worktrees 와 같은 목록을 신뢰 경계(boundary)를 지난 뒤 출력 상한(worktreeListMax) 안에서 읽는다. 넘치면 자른
// 목록을 내지 않고 too_large 다 - 잘린 목록에서 「그 워크트리가 없다」를 읽으면 안 된다. 실패는 *model.TreeError 다.
//
// ★ Worktrees 와 따로 선 까닭: 그쪽은 카드 파생의 옛 길이라 상한 없이 다 읽는다. 서브 프로젝트 낡음(새 길)은 이것만 쓴다.
func (r *Reader) BoundedWorktrees(ctx context.Context) ([]Worktree, error) {
	if _, err := r.boundary(ctx); err != nil {
		return nil, r.treeFail(ctx, "워크트리 목록", r.repoPath, err)
	}
	out, _, err := r.runCapped(ctx, worktreeListMax, "worktree", "list", "--porcelain", "-z")
	if err != nil {
		return nil, r.treeFail(ctx, "워크트리 목록", r.repoPath, treeErr(model.TreeErrGit, err))
	}
	wts, err := parseWorktreeList(out)
	if err != nil {
		return nil, r.treeFail(ctx, "워크트리 목록", r.repoPath, treeErr(model.TreeErrGit, err))
	}
	return wts, nil
}

// BoundedAncestry 는 커밋 sha 가 커밋 tip 의 조상인가다(둘 다 전체 OID, 신뢰 경계 · 커밋 확인을 지난다). 값은 셋 가운데 하나다:
// AncestryYes · AncestryNo(조상이 아니고 그것을 품은 브랜치가 있다) · AncestryOrphan(조상이 아니고 로컬 · 원격 어느 브랜치도 안 품는다 -
// 재생 랜딩 뒤의 원래 sha). 그 밖은 오류(*model.TreeError)다 - 그런 커밋 없음은 not_commit, 브랜치 포함 조회 실패도 오류다(「아직」으로
// 접지 않는다).
//
// ★ Ancestry 와 따로 선 까닭: 그쪽은 `branch -a --contains` 의 출력을 다 읽는다(품은 브랜치 수에 비례). 여기는 첫 하나만 묻는다
// (for-each-ref --count=1) - 답이 「있다 · 없다」뿐이라 출력이 한 줄로 묶인다.
func (r *Reader) BoundedAncestry(ctx context.Context, sha, tip string) (judge.AncestryResult, error) {
	what := sha + " → " + tip
	if err := r.readable(ctx, sha, tip); err != nil {
		return judge.AncestryUnknown, r.treeFail(ctx, "조상 판정", what, err)
	}
	_, _, err := r.runCapped(ctx, smallStdoutMax, "merge-base", "--is-ancestor", sha, tip)
	var ce *CommandError
	switch {
	case err == nil:
		return judge.AncestryYes, nil
	case !errors.As(err, &ce) || ce.ExitCode != 1 || ce.Err != nil:
		return judge.AncestryUnknown, r.treeFail(ctx, "조상 판정", what, treeErr(model.TreeErrGit, err))
	}
	out, _, err := r.runCapped(ctx, smallStdoutMax, "for-each-ref", "--count=1", "--contains", sha, "--format=%(refname)",
		"refs/heads/", "refs/remotes/")
	if err != nil {
		return judge.AncestryUnknown, r.treeFail(ctx, "조상 판정(품은 브랜치)", what, treeErr(model.TreeErrGit, err))
	}
	if len(bytes.TrimSpace(out)) == 0 {
		return judge.AncestryOrphan, nil
	}
	return judge.AncestryNo, nil
}

// BoundedMergeBase 는 두 커밋(전체 OID)의 갈래 지점이다(신뢰 경계 · 커밋 확인을 지난다). 공통 조상이 없으면 no_merge_base 다(두 점으로
// 되돌아가지 않는다 - MergeBase 주석). 그 밖의 실패는 *model.TreeError 다.
func (r *Reader) BoundedMergeBase(ctx context.Context, a, b string) (string, error) {
	what := a + " · " + b
	if err := r.readable(ctx, a, b); err != nil {
		return "", r.treeFail(ctx, "갈래 지점", what, err)
	}
	out, _, err := r.runCapped(ctx, smallStdoutMax, "merge-base", a, b, "--")
	var ce *CommandError
	switch {
	case errors.As(err, &ce) && ce.ExitCode == 1 && ce.Err == nil && len(bytes.TrimSpace(out)) == 0:
		return "", r.treeFail(ctx, "갈래 지점", what, treeErr(model.TreeErrNoMergeBase, fmt.Errorf("%s 와 %s 는 공통 조상이 없다", a, b)))
	case err != nil:
		return "", r.treeFail(ctx, "갈래 지점", what, treeErr(model.TreeErrGit, err))
	}
	sha := strings.TrimSpace(string(out))
	if err := checkOIDShape(sha); err != nil {
		return "", r.treeFail(ctx, "갈래 지점", what, treeErr(model.TreeErrGit, err))
	}
	return sha, nil
}

// boundary 는 이 저장소를 여는 새 읽기 입구가 ref · 개체 · 워크트리를 읽는 git 을 띄우기 **전에** 모두 지나는 하나의 신뢰 경계 검사다:
// 저장소 배치(개체를 안 읽는 rev-parse) → gitdir · 공통 디렉토리 · 개체 저장소 · alternates · ref 저장소(refsWithin - refs 에 그 입구가
// 읽을 느슨한 ref 를 더한다)가 저장소 경로 안 → 원격 가져오기를 끌 수 있나. 배치를 낸다(개체 형식의 OID 길이를 재는 데 쓴다).
func (r *Reader) boundary(ctx context.Context, refs ...string) (repoLayout, error) {
	out, _, err := r.runCapped(ctx, smallStdoutMax, "rev-parse", "--git-dir", "--git-common-dir", "--git-path", "objects", "--show-object-format")
	if err != nil {
		return repoLayout{}, treeErr(model.TreeErrGit, err)
	}
	lay, err := parseRepoLayout(out)
	if err != nil {
		return repoLayout{}, treeErr(model.TreeErrGit, err)
	}
	if err := r.contained(ctx, lay, refs); err != nil {
		return repoLayout{}, treeErr(model.TreeErrOutside, err)
	}
	if err := r.lazyFetchGuard(ctx); err != nil {
		return repoLayout{}, err
	}
	return lay, nil
}

// readable 은 커밋들의 개체를 읽기 전에 이 순서로 잰다: 전체 OID 꼴 → 신뢰 경계(boundary) → 개체 형식에 맞는 길이 → 정말 커밋인가.
// 원격 접근이 날 수 있는 첫 읽기(커밋 확인)가 가장 뒤다.
func (r *Reader) readable(ctx context.Context, commits ...string) error {
	for _, c := range commits {
		if err := checkOIDShape(c); err != nil {
			return treeErr(model.TreeErrInvalid, err)
		}
	}
	lay, err := r.boundary(ctx)
	if err != nil {
		return err
	}
	n, _ := oidLen(lay.Format)
	for _, c := range commits {
		if len(c) != n {
			return treeErr(model.TreeErrInvalid, fmt.Errorf("커밋 %s 는 이 저장소의 개체 형식(%s, %d 자)과 길이가 다르다", c, lay.Format, n))
		}
	}
	for _, c := range commits {
		if err := r.isCommit(ctx, c); err != nil {
			return err
		}
	}
	return nil
}

// isCommit 은 c 가 이 저장소의 커밋 개체 자신인가다. `rev-parse --verify --quiet c^{commit}` 은 없거나 커밋으로 못 벗기면 종료코드
// 1 이고(stderr 문구에 기대지 않는다), 태그면 그 태그가 가리키는 커밋을 낸다 - 낸 값이 c 와 같아야 커밋 자신이다.
func (r *Reader) isCommit(ctx context.Context, c string) error {
	out, _, err := r.runCapped(ctx, smallStdoutMax, "rev-parse", "--verify", "--quiet", c+"^{commit}")
	var ce *CommandError
	switch {
	case errors.As(err, &ce) && ce.ExitCode == 1 && ce.Err == nil:
		return treeErr(model.TreeErrNotCommit, fmt.Errorf("%s 는 이 저장소에 없거나 커밋이 아니다", c))
	case err != nil:
		return treeErr(model.TreeErrGit, err)
	case strings.TrimSpace(string(out)) != c:
		return treeErr(model.TreeErrNotCommit, fmt.Errorf("%s 는 커밋 자신이 아니다(커밋을 가리키는 다른 개체다)", c))
	}
	return nil
}

// contained 는 gitdir · 공통 디렉토리 · 개체 저장소와 alternates 가 가리키는 개체 저장소가 모두 저장소 경로 안이고, git 이 ref 를 읽는
// 파일이 gitdir · 공통 디렉토리 안인가다(refsWithin, 심볼릭 링크를 푼 실경로로 잰다). 상대 경로는 -C 자리(저장소 경로) 기준이고 git 과
// 같은 순서로 푼다(realUnder). 상한 · 취소로 못 다 잰 실패는 *model.TreeError(too_large · timeout)로 낸다 - 「밖」이 아니다.
func (r *Reader) contained(ctx context.Context, lay repoLayout, refs []string) error {
	root, err := realUnder("", r.repoPath)
	if err != nil {
		return fmt.Errorf("저장소 경로를 못 푼다: %w", err)
	}
	var real [3]string // gitdir · 공통 디렉토리 · 개체 저장소
	for i, d := range []string{lay.GitDir, lay.CommonDir, lay.Objects} {
		if real[i], err = realUnder(r.repoPath, d); err != nil {
			return fmt.Errorf("git 디렉토리를 못 푼다: %w", err)
		}
		if !within(root, real[i]) {
			return fmt.Errorf("git 디렉토리 %s 가 저장소 경로 %s 밖이다", real[i], root)
		}
	}
	if err := refsWithin(real[0], real[1], refs); err != nil {
		return err
	}
	w := altWalk{root: root, seen: map[string]bool{}}
	return w.walk(ctx, real[2], 0)
}

// refsWithin 은 git 이 ref 를 읽는 자리(공통 디렉토리의 packed-refs · refs · refs/heads · reftable 과 그 파일들, 그리고 부르는 쪽이 읽을
// 느슨한 ref refs - 예 refs/heads/<이름>)가 gitdir · 공통 디렉토리 안인가다. 없는 자리는 통과다(git 도 못 읽는다). 있으면 심볼릭 링크를
// 푼 실경로가 둘 가운데 하나 안이고 종류가 맞아야 한다(디렉토리 자리는 디렉토리, 파일 자리는 일반 파일 - FIFO · 장치는 git 의 열기 ·
// 읽기를 세운다).
//
// ★ 왜 디렉토리만으로 모자라나. 공통 디렉토리가 안이어도 그 안의 packed-refs 가 다른 저장소의 packed-refs 를 가리키는 심볼릭 링크면 git
// 은 그 파일을 열어 읽고, BranchTip 이 거기서 읽은 OID 가 영속 기준(ack)이 된다. reftable 저장소(extensions.refstorage=reftable)는
// reftable/ 의 tables.list 와 표 파일들이 같은 자리다.
func refsWithin(gitDir, commonDir string, refs []string) error {
	roots := []string{gitDir, commonDir}
	at := func(p string) string { return filepath.Join(commonDir, filepath.FromSlash(p)) }
	// reftable 저장소의 refs · refs/heads 는 옛 도구를 위한 자리표시 파일이다 - 파일도 받는다(밖을 가리키는 링크 · 특수 파일만 거절).
	for _, d := range []string{"refs", "refs/heads"} {
		if err := refPathWithin(roots, at(d), refDir|refFile); err != nil {
			return err
		}
	}
	if err := refPathWithin(roots, at("reftable"), refDir); err != nil {
		return err
	}
	if err := refPathWithin(roots, at("packed-refs"), refFile); err != nil {
		return err
	}
	for _, ref := range refs {
		// 느슨한 ref 자리는 디렉토리일 수도 있다(그 이름을 접두로 둔 다른 브랜치 - 이 ref 는 없다).
		if err := refPathWithin(roots, at(ref), refFile|refDir); err != nil {
			return err
		}
	}
	return reftableWithin(roots, at("reftable"))
}

// reftableWithin 은 reftable/ 의 항목(tables.list · 표 파일)마다 refPathWithin 이다. 항목이 reftableEntriesMax 를 넘으면 too_large 다(다
// 재지 못한 자리를 「안」이라 하지 않는다). 디렉토리가 없으면 통과다.
func reftableWithin(roots []string, dir string) error {
	f, err := os.Open(dir)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("reftable 을 못 읽는다: %w", err)
	}
	defer f.Close()
	ents, err := f.ReadDir(reftableEntriesMax + 1)
	if err != nil && !errors.Is(err, io.EOF) {
		return fmt.Errorf("reftable 을 못 읽는다: %w", err)
	}
	if len(ents) > reftableEntriesMax {
		return treeErr(model.TreeErrTooLarge, fmt.Errorf("reftable 항목이 %d 개를 넘는다", reftableEntriesMax))
	}
	for _, e := range ents {
		if err := refPathWithin(roots, filepath.Join(dir, e.Name()), refFile); err != nil {
			return err
		}
	}
	return nil
}

// refKind 는 ref 자리에 받는 종류다(겹쳐 쓴다).
type refKind int

const (
	refFile refKind = 1 << iota // 일반 파일
	refDir                      // 디렉토리
)

// refPathWithin 은 ref 자리 p 가 없거나, 있으면 실경로가 roots 가운데 하나 안이고 종류가 kind 가운데 하나인가다. 중간 성분의 심볼릭
// 링크도 실경로 풀이가 따라간다. 풀리지 않는 링크(가리키는 곳이 없다)는 거절이다.
func refPathWithin(roots []string, p string, kind refKind) error {
	if _, err := os.Lstat(p); errors.Is(err, fs.ErrNotExist) || errors.Is(err, syscall.ENOTDIR) {
		return nil // 없다 - 중간 성분이 파일(reftable 의 자리표시 refs/heads)이어도 그 아래는 없다
	} else if err != nil {
		return fmt.Errorf("ref 자리 %s 를 못 잰다: %w", p, err)
	}
	real, err := realUnder("", p)
	if err != nil {
		return fmt.Errorf("ref 자리 %s 를 못 푼다: %w", p, err)
	}
	if !slices.ContainsFunc(roots, func(root string) bool { return within(root, real) }) {
		return fmt.Errorf("ref 자리 %s 가 git 디렉토리 밖(%s)이다", p, real)
	}
	fi, err := os.Stat(real)
	switch {
	case err != nil:
		return fmt.Errorf("ref 자리 %s 를 못 잰다: %w", p, err)
	case kind&refDir != 0 && fi.IsDir(), kind&refFile != 0 && fi.Mode().IsRegular():
		return nil
	}
	return fmt.Errorf("ref 자리 %s 가 받는 종류(일반 파일 · 디렉토리)가 아니다(%s)", p, fi.Mode().Type())
}

// realUnder 는 경로 p 를 git 이 푸는 순서로 실경로로 만든다: 상대면 base 에 **성분 그대로 이은 뒤**(filepath.Join 은 `..` 를 글자로
// 먼저 지운다 - 심볼릭 링크 뒤의 `..` 는 링크 대상의 부모다) 심볼릭 링크를 풀고(EvalSymlinks 는 `..` 를 앞서 푼 실경로 위에서 처리한다)
// 절대경로로 만든다. git 의 alternates 풀이(link_alt_odb_entry: 「기준/항목」 을 잇고 strbuf_realpath)와 같다.
func realUnder(base, p string) (string, error) {
	if base != "" && !filepath.IsAbs(p) {
		p = base + string(filepath.Separator) + p
	}
	real, err := filepath.EvalSymlinks(p)
	if err != nil {
		return "", err
	}
	return filepath.Abs(real)
}

// altWalk 는 alternates 순회 한 번이다: 개체 저장소(실경로)마다 한 번만 들르고(방문 집합 - 서로 가리키는 저장소 · 한 곳으로 모이는
// 다이아몬드), 들르는 수(alternatesFilesMax)와 읽은 바이트 합(alternatesTotalMax)을 묶고, 들르기 전마다 ctx 를 잰다. 깊이 상한
// (alternatesMaxDepth)은 git 과 같다. 넘치면 too_large, 취소 · 기한이면 timeout 이다 - 다 재지 못한 순회를 「안」이라 하지 않는다.
//
// ★ 파일당 상한과 깊이만으로는 총 작업량이 묶이지 않는다: 단마다 둘로 갈라져 같은 아래로 모이면 깊이 5 에서도 같은 목록을 수십 번 되읽고,
// 취소를 안 보면 요청이 끝난 뒤에도 판정 자리를 쥔다.
//
// ★ 취소 확인은 건너뛰기(방문 집합)보다 **먼저**, 그리고 줄마다 실경로 풀이 앞에서 한다(follow). 이미 들른 곳을 되풀이하는 목록은 들름
// 수를 안 늘리므로, 확인이 건너뛰기 뒤에 있으면 취소된 뒤에도 줄마다 경로를 다시 푼다.
type altWalk struct {
	root         string
	seen         map[string]bool
	files, bytes int
	// resolve 는 alternates 줄의 실경로 풀이다(nil 이면 realUnder - 시험이 부른 수를 센다).
	resolve func(base, p string) (string, error)
}

// walk 는 개체 저장소 objects(실경로)의 info/alternates 가 가리키는 곳(과 그곳의 alternates)이 root 안인가다. 파일이 없으면 통과다.
func (w *altWalk) walk(ctx context.Context, objects string, depth int) error {
	if err := ctx.Err(); err != nil {
		return treeErr(model.TreeErrTimeout, err)
	}
	if w.seen[objects] {
		return nil
	}
	w.seen[objects] = true
	if w.files++; w.files > alternatesFilesMax {
		return treeErr(model.TreeErrTooLarge, fmt.Errorf("alternates 순회가 개체 저장소 %d 곳을 넘는다", alternatesFilesMax))
	}
	b, err := readAlternates(filepath.Join(objects, "info", "alternates"))
	if err != nil || b == nil {
		return err
	}
	if w.bytes += len(b); w.bytes > alternatesTotalMax {
		return treeErr(model.TreeErrTooLarge, fmt.Errorf("alternates 를 합쳐 %d 바이트를 넘게 읽는다", alternatesTotalMax))
	}
	alts, err := parseAlternates(b)
	if err != nil {
		return err
	}
	if len(alts) > 0 && depth >= alternatesMaxDepth {
		return fmt.Errorf("alternates 가 %d 단을 넘게 이어진다", alternatesMaxDepth)
	}
	return w.follow(ctx, objects, alts, depth)
}

// follow 는 objects 의 alternates 줄 alts 를 차례로 풀어 root 안인지 재고 들른다. 줄마다 풀이 **앞에서** 문맥을 잰다.
func (w *altWalk) follow(ctx context.Context, objects string, alts []string, depth int) error {
	resolve := w.resolve
	if resolve == nil {
		resolve = realUnder
	}
	for _, a := range alts {
		if err := ctx.Err(); err != nil {
			return treeErr(model.TreeErrTimeout, err)
		}
		real, err := resolve(objects, a)
		if err != nil {
			return fmt.Errorf("alternates 의 개체 저장소를 못 푼다: %w", err)
		}
		if !within(w.root, real) {
			return fmt.Errorf("alternates 의 개체 저장소 %s 가 저장소 경로 %s 밖이다", real, w.root)
		}
		if err := w.walk(ctx, real, depth+1); err != nil {
			return err
		}
	}
	return nil
}

// readAlternates 는 alternates 파일을 alternatesMaxBytes 까지 읽는다(readRegularFile). 없으면 (nil, nil) 이다.
func readAlternates(p string) ([]byte, error) {
	return readRegularFile(p, alternatesMaxBytes, "alternates")
}

// readRegularFile 은 git 이 읽는 작은 파일(alternates · gitfile · commondir) 하나를 max 바이트까지 읽는다. 없으면 (nil, nil) 이고, 비었으면
// 빈 조각이다. 일반 파일만 받는다 - FIFO · 장치 · 심볼릭 링크는 열기 전에(Lstat) 거절하고, 열기는 막히지 않게(openNonBlocking) 한 뒤 연
// 것이 잰 그 파일인지 다시 잰다. 취소 경로가 없는 열기 · 읽기가 FIFO 에서 서면 그 읽기를 부른 요청의 자리가 영영 안 풀린다. what 은 오류
// 문구의 이름이다.
func readRegularFile(p string, max int, what string) ([]byte, error) {
	fi, err := os.Lstat(p)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("%s 를 못 읽는다: %w", what, err)
	}
	if !fi.Mode().IsRegular() {
		return nil, fmt.Errorf("%s 가 일반 파일이 아니다(%s)", what, fi.Mode().Type())
	}
	f, err := openNonBlocking(p)
	if err != nil {
		return nil, fmt.Errorf("%s 를 못 읽는다: %w", what, err)
	}
	defer f.Close()
	if got, err := f.Stat(); err != nil || !got.Mode().IsRegular() || !os.SameFile(fi, got) {
		return nil, fmt.Errorf("%s 가 잰 뒤에 바뀌었다", what)
	}
	b, err := io.ReadAll(io.LimitReader(f, int64(max)+1))
	if err != nil {
		return nil, fmt.Errorf("%s 를 못 읽는다: %w", what, err)
	}
	if len(b) > max {
		return nil, fmt.Errorf("%s 가 %d 바이트를 넘는다", what, max)
	}
	if b == nil {
		b = []byte{}
	}
	return b, nil
}

// gitVersions 는 git 실행 파일마다 한 번 읽은 판이다(프로세스 수명 동안). 못 읽었으면 남기지 않는다.
var gitVersions sync.Map // gitBin → gitVersion

type gitVersion struct {
	major, minor int
	ok           bool
}

// lazyFetchGuard 는 원격 가져오기를 끌 수 있는가다. git 이 GIT_NO_LAZY_FETCH 를 들으면(2.45 부터 - 상류 promisor-remote.c 가 그 판에서
// 처음 읽는다) 통과다. 못 들으면(2.45 전 · 판을 못 읽음) 부분 클론 설정(extensions.partialclone · remote.*.promisor ·
// remote.*.partialclonefilter - git 은 셋 가운데 어느 것으로도 원격을 promisor 로 본다)이 설정 어느 층(시스템 · 전역 · 저장소 · 명령줄)에든
// 하나라도 있으면 개체를 읽기 **전에** lazy_fetch_unguarded 로 거절한다 - 시간 상한은 이미 시작한 원격 접근을 무르지 못한다.
func (r *Reader) lazyFetchGuard(ctx context.Context) error {
	v, err := r.version(ctx)
	if err != nil {
		return treeErr(model.TreeErrGit, err)
	}
	if lazyFetchGuarded(v.major, v.minor, v.ok) {
		return nil
	}
	_, _, err = r.runCapped(ctx, smallStdoutMax, "config", "--get-regexp", `^(extensions\.partialclone|remote\..*\.(promisor|partialclonefilter))$`)
	var ce *CommandError
	switch {
	case err == nil:
		return treeErr(model.TreeErrLazyFetch, fmt.Errorf("부분 클론인데 이 git(%d.%d)은 원격 가져오기를 끌 줄 모른다(%d.%d 부터)",
			v.major, v.minor, lazyFetchSince[0], lazyFetchSince[1]))
	case errors.As(err, &ce) && ce.ExitCode == 1 && ce.Err == nil:
		return nil // 맞는 설정이 없다 - 부분 클론이 아니다
	default:
		return treeErr(model.TreeErrGit, err)
	}
}

// version 은 이 Reader 의 git 판이다(실행 파일마다 한 번 읽는다).
func (r *Reader) version(ctx context.Context) (gitVersion, error) {
	if v, ok := gitVersions.Load(r.gitBin); ok {
		return v.(gitVersion), nil
	}
	out, _, err := r.runCapped(ctx, smallStdoutMax, "version")
	if err != nil {
		return gitVersion{}, err
	}
	var v gitVersion
	v.major, v.minor, v.ok = parseGitVersion(string(out))
	gitVersions.Store(r.gitBin, v)
	return v, nil
}

// treeErr 는 실패에 사유 코드를 단다. 넘침 · 시간 초과는 부른 자리의 code 보다 먼저 가린다(그 원인이 더 정확하다).
func treeErr(code string, err error) error {
	var te *model.TreeError
	switch {
	case errors.As(err, &te):
		return err
	case errors.Is(err, ErrStdoutOverflow):
		code = model.TreeErrTooLarge
	case errors.Is(err, ErrStderrOverflow):
		code = model.TreeErrNoisy
	case errors.Is(err, context.DeadlineExceeded), errors.Is(err, context.Canceled):
		code = model.TreeErrTimeout
	}
	return &model.TreeError{Code: code, Err: err}
}

// treeFail 은 나무 사실 실패를 사유 코드 · 대상 앞부분만 남겨 로그에 적고 그대로 낸다.
func (r *Reader) treeFail(ctx context.Context, what, target string, err error) error {
	r.log.WarnContext(ctx, what+" 읽기 실패", "target", sanitizeExcerpt([]byte(target), 90),
		"code", model.TreeErrCode(err), "error", sanitizeExcerpt([]byte(err.Error()), stderrExcerptRunes))
	return err
}
