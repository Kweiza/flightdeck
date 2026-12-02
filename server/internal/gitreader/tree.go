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
	"strconv"
	"strings"
	"sync"

	"github.com/kweiza/flightdeck/internal/model"
)

// 나무 사실 - 서브 프로젝트 낡음 판정의 재료(model.TreeFacts · model.Renames)를 **마운트한 저장소에서** 읽는다.
//
// 신뢰 경계(저장소 내용과 커밋 · 경로 인자는 우리가 쓴 것이 아니다):
//
//   - 실행 자리는 Reader 의 저장소 경로 하나다(runCapped). 세션이 댄 워크트리 경로를 -C 로 열지 않는다.
//   - 커밋은 저장소 개체 형식에 맞는 전체 OID 만 받고, 그 개체가 정말 커밋인지 잰다(태그 · 나무 OID 를 커밋으로 안 받는다).
//     브랜치 끝은 refs/heads/<이름> 을 **정확히** 맞춘 ref 에서만 읽는다(BranchTip) - 짧은 이름은 같은 이름의 태그로 풀린다.
//   - gitdir · 공통 디렉토리 · 개체 저장소(alternates 를 따라간 곳까지)가 저장소 경로 안인지 심볼릭 링크를 푼 실경로로 잰다.
//     나무 안 심볼릭 링크를 안 따라가는 것(개체 DB 만 읽는다)과는 다른 축이다.
//   - 바꿈 개체(refs/replace)와 부분 클론의 원격 가져오기는 끈다(gitEnv). 끌 줄 모르는 옛 git 이면 부분 클론에서 원격 접근 전에 거절한다.
//   - 출력은 흐름마다 읽는 즉시 바이트로 묶고(runCapped), 이름 · 쌍 수도 묶는다. 넘치면 자르지 않고 거절한다.
//   - 경로는 -z 로 읽고 --literal-pathspecs · -- 로 묻는다. 맞대기는 원바이트로 한다 - UTF-8 치환값(TreeName.Lossy)은 표시용만이다.
//
// 실패는 늘 *model.TreeError(사유 코드)다. 부르는 쪽은 그 코드만 판정 · 응답에 싣는다.

// BranchTip 은 브랜치 refs/heads/<name> 이 가리키는 커밋의 전체 OID 다. 그 ref 가 없으면 no_ref 다.
//
// ★ for-each-ref 로 읽고 ref 이름이 정확히 같은 레코드만 받는다. rev-parse · log 에 `refs/heads/x` 를 주면 그 ref 가 없을 때
// `refs/tags/refs/heads/x` 같은 다른 ref 로 풀릴 수 있다. 개체는 안 읽는다(커밋인지는 TreeFacts 가 잰다).
func (r *Reader) BranchTip(ctx context.Context, name string) (string, error) {
	if err := validBranchName(name); err != nil {
		return "", r.treeFail(ctx, "브랜치 끝", name, treeErr(model.TreeErrInvalid, err))
	}
	ref := "refs/heads/" + name
	out, _, err := r.runCapped(ctx, smallStdoutMax, "for-each-ref", "--format=%(refname)%00%(objectname)%00", ref)
	if err != nil {
		return "", r.treeFail(ctx, "브랜치 끝", name, treeErr(model.TreeErrGit, err))
	}
	oid, found, err := parseBranchTip(out, ref)
	switch {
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
//   - 레코드가 renameRecordsMax 를 넘거나 출력이 treeStdoutMax 를 넘으면 too_large 다.
//   - 바깥 diff · textconv · 색 · 상대 경로 설정을 끈다(저장소 설정이 출력 꼴을 바꾸지 못하게).
func (r *Reader) RenamedPaths(ctx context.Context, from, to string) (model.Renames, error) {
	what := from + ".." + to
	if err := r.readable(ctx, from, to); err != nil {
		return model.Renames{}, r.treeFail(ctx, "옮김", what, err)
	}
	out, stderr, err := r.runCapped(ctx, treeStdoutMax,
		"-c", "diff.renameLimit="+strconv.Itoa(renameLimit), "-c", "diff.renames=true",
		"diff", "-z", "--no-color", "--no-ext-diff", "--no-textconv", "--no-relative",
		"--name-status", "-M", "--diff-filter=DR", from, to, "--")
	if err != nil {
		return model.Renames{}, r.treeFail(ctx, "옮김", what, treeErr(model.TreeErrGit, err))
	}
	if len(bytes.TrimSpace(stderr)) > 0 {
		return model.Renames{}, r.treeFail(ctx, "옮김", what, treeErr(model.TreeErrIncomplete,
			fmt.Errorf("git 이 경고를 냈다(옮김 목록이 전부가 아닐 수 있다): %s", sanitizeExcerpt(stderr, stderrExcerptRunes))))
	}
	pairs, deleted, err := parseRenamesZ(out)
	if err != nil {
		return model.Renames{}, r.treeFail(ctx, "옮김", what, treeErr(model.TreeErrGit, err))
	}
	if n := len(pairs) + len(deleted); n > renameRecordsMax {
		return model.Renames{}, r.treeFail(ctx, "옮김", what, treeErr(model.TreeErrTooLarge,
			fmt.Errorf("옮김 · 지움이 %d 건이다 - 상한 %d 건", n, renameRecordsMax)))
	}
	return model.Renames{From: from, To: to, Source: model.TreeSourceMount, Pairs: pairs, Deleted: deleted}, nil
}

// readable 은 커밋들의 개체를 읽기 전에 신뢰 경계를 이 순서로 잰다: 전체 OID 꼴 → 저장소 배치(개체를 안 읽는 rev-parse) → 개체 형식에
// 맞는 길이 → gitdir · 공통 디렉토리 · 개체 저장소 · alternates 가 저장소 경로 안 → 원격 가져오기를 끌 수 있나 → 정말 커밋인가.
// 원격 접근이 날 수 있는 첫 읽기(커밋 확인)가 가장 뒤다.
func (r *Reader) readable(ctx context.Context, commits ...string) error {
	for _, c := range commits {
		if err := checkOIDShape(c); err != nil {
			return treeErr(model.TreeErrInvalid, err)
		}
	}
	out, _, err := r.runCapped(ctx, smallStdoutMax, "rev-parse", "--git-dir", "--git-common-dir", "--git-path", "objects", "--show-object-format")
	if err != nil {
		return treeErr(model.TreeErrGit, err)
	}
	lay, err := parseRepoLayout(out)
	if err != nil {
		return treeErr(model.TreeErrGit, err)
	}
	n, _ := oidLen(lay.Format)
	for _, c := range commits {
		if len(c) != n {
			return treeErr(model.TreeErrInvalid, fmt.Errorf("커밋 %s 는 이 저장소의 개체 형식(%s, %d 자)과 길이가 다르다", c, lay.Format, n))
		}
	}
	if err := r.contained(lay); err != nil {
		return treeErr(model.TreeErrOutside, err)
	}
	if err := r.lazyFetchGuard(ctx); err != nil {
		return err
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

// contained 는 gitdir · 공통 디렉토리 · 개체 저장소와 alternates 가 가리키는 개체 저장소가 모두 저장소 경로 안인가다(심볼릭 링크를 푼
// 실경로로 잰다). 상대 경로는 -C 자리(저장소 경로) 기준이다.
func (r *Reader) contained(lay repoLayout) error {
	root, err := filepath.EvalSymlinks(r.repoPath)
	if err != nil {
		return fmt.Errorf("저장소 경로를 못 푼다: %w", err)
	}
	if root, err = filepath.Abs(root); err != nil {
		return err
	}
	var objects string
	for _, d := range []string{lay.GitDir, lay.CommonDir, lay.Objects} {
		if !filepath.IsAbs(d) {
			d = filepath.Join(r.repoPath, d)
		}
		real, err := filepath.EvalSymlinks(d)
		if err != nil {
			return fmt.Errorf("git 디렉토리를 못 푼다: %w", err)
		}
		if !within(root, real) {
			return fmt.Errorf("git 디렉토리 %s 가 저장소 경로 %s 밖이다", real, root)
		}
		objects = real // 마지막이 개체 저장소다
	}
	return alternatesWithin(root, objects, 0)
}

// alternatesWithin 은 개체 저장소 objects 의 info/alternates 가 가리키는 곳(과 그곳의 alternates)이 root 안인가다. 파일이 없으면 통과다.
func alternatesWithin(root, objects string, depth int) error {
	f, err := os.Open(filepath.Join(objects, "info", "alternates"))
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("alternates 를 못 읽는다: %w", err)
	}
	defer f.Close()
	b, err := io.ReadAll(io.LimitReader(f, alternatesMaxBytes+1))
	if err != nil {
		return fmt.Errorf("alternates 를 못 읽는다: %w", err)
	}
	if len(b) > alternatesMaxBytes {
		return fmt.Errorf("alternates 가 %d 바이트를 넘는다", alternatesMaxBytes)
	}
	alts, err := parseAlternates(b)
	if err != nil {
		return err
	}
	if len(alts) > 0 && depth >= alternatesMaxDepth {
		return fmt.Errorf("alternates 가 %d 단을 넘게 이어진다", alternatesMaxDepth)
	}
	for _, a := range alts {
		if !filepath.IsAbs(a) {
			a = filepath.Join(objects, a)
		}
		real, err := filepath.EvalSymlinks(a)
		if err != nil {
			return fmt.Errorf("alternates 의 개체 저장소를 못 푼다: %w", err)
		}
		if !within(root, real) {
			return fmt.Errorf("alternates 의 개체 저장소 %s 가 저장소 경로 %s 밖이다", real, root)
		}
		if err := alternatesWithin(root, real, depth+1); err != nil {
			return err
		}
	}
	return nil
}

// gitVersions 는 git 실행 파일마다 한 번 읽은 판이다(프로세스 수명 동안). 못 읽었으면 남기지 않는다.
var gitVersions sync.Map // gitBin → gitVersion

type gitVersion struct {
	major, minor int
	ok           bool
}

// lazyFetchGuard 는 원격 가져오기를 끌 수 있는가다. git 이 GIT_NO_LAZY_FETCH 를 들으면 통과다. 못 들으면(2.44 전 · 판을 못 읽음)
// 부분 클론 설정(extensions.partialclone · remote.*.promisor)이 하나라도 있으면 개체를 읽기 **전에** lazy_fetch_unguarded 로
// 거절한다 - 시간 상한은 이미 시작한 원격 접근을 무르지 못한다.
func (r *Reader) lazyFetchGuard(ctx context.Context) error {
	v, err := r.version(ctx)
	if err != nil {
		return treeErr(model.TreeErrGit, err)
	}
	if lazyFetchGuarded(v.major, v.minor, v.ok) {
		return nil
	}
	_, _, err = r.runCapped(ctx, smallStdoutMax, "config", "--get-regexp", `^(extensions\.partialclone|remote\..*\.promisor)$`)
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
