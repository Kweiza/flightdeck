package gitreader

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/kweiza/flightdeck/internal/model"
)

// 원격 끝 · 뿌리 커밋 - 기기 관측이 기본 브랜치의 원격 끝과 저장소 지문을 읽는 자리다.

// RemoteTip 은 브랜치의 원격 추적 ref 끝과 **그 끝으로 바뀐 시각**이다.
type RemoteTip struct {
	Remote string // 원격 이름(upstream 의 원격, upstream 설정이 없으면 origin)
	Ref    string // 추적 ref 전체 이름(upstream 이 있으면 git 이 낸 그것 - 사용자 fetch refspec 을 따른다, 없으면 refs/remotes/origin/<b>)
	SHA    string // 추적 ref 가 가리키는 커밋(전체 OID)
	// FetchedAt 은 추적 ref 가 **SHA 로 바뀐** reflog 항목의 시각(UTC)이다 - 그 항목이 SHA 를 가리키고 원격에서 받은 갱신(fetch · pull ·
	// clone · push)일 때만 이 값이 있다. 바뀜 없는 fetch 는 reflog 를 안 늘리므로 「마지막으로 받은 시각」이 아니라 그보다 이를 수 있다
	// (낡아 보이는 쪽 - 보수적이다).
	FetchedAt time.Time
}

// 원격 끝을 증명하지 못한 까닭(로그의 reason). RemoteTip 은 이것들에 ok=false · 오류 없음을 낸다 - 저장소의 성질이지 읽기 실패가 아니다.
const (
	remoteNotTracking = "not_tracking"     // upstream 설정은 있는데 git 이 낸 upstream 이 refs/remotes/ 밖 · 비었다(원격 `.` · URL · 맞는 refspec 없음)
	remoteNoRef       = "no_tracking_ref"  // 추적 ref 가 없다(받은 적 없음)
	remoteSymbolic    = "symbolic_ref"     // 추적 ref 가 심볼릭 ref 다 - 대상 파일은 경계 검사가 잰 자리가 아니다
	remoteNoReflog    = "no_reflog"        // 추적 ref 의 reflog 가 없다(꺼 둠 · 클론 직후)
	remoteReflogStale = "reflog_mismatch"  // reflog 마지막 항목이 지금 끝을 안 가리킨다 - 그 시각은 이 끝의 시각이 아니다
	remoteNotFetched  = "reflog_not_fetch" // reflog 마지막 항목이 원격에서 받은 갱신이 아니다(update-ref · 손으로 옮김)
)

// RemoteTip 은 브랜치 branch 의 원격 추적 ref 끝과 그 끝으로 바뀐 시각을 읽는다. 셋(원격 · 끝 · 시각)이 다 증명될 때만 ok 다.
//
//   - 추적 ref 는 upstream 설정(`branch.<b>.remote` · `branch.<b>.merge`)이 하나라도 있으면 **git 이 낸 upstream**(`for-each-ref
//     %(upstream)`)이다 - 원격의 fetch refspec 이 정하는 실제 자리(`+refs/heads/*:refs/remotes/mirror/*` 면 refs/remotes/mirror/<b>)라
//     손으로 짓지 않는다. refs/remotes/ 밖(원격 `.` 의 로컬 브랜치) · 빔(URL 원격 · 맞는 refspec 없음)은 추적 ref 가 없다. 설정이 아예
//     없으면 refs/remotes/origin/<b> 다.
//   - 그 ref 의 sha 와 reflog 마지막 항목(새 sha · 시각 · 제목)을 읽어 **reflog 의 새 sha == 지금 sha** 이고 그 항목이 원격에서 받은
//     갱신(fetchedReflogSubject - fetch · pull · clone · push)일 때만 그 시각을 낸다. update-ref · 도구가 옮긴 ref 는 시각을 증명하지
//     않는다. 다른 ref 만 받은 fetch 는 이 ref 의 reflog 에 안 남는다 - 그래서 FETCH_HEAD 의 시각을 빌리지 않는다(그 시각은 다른 끝의
//     것일 수 있다).
//   - 추적 ref 없음, 심볼릭 ref, reflog 없음 · 어긋남 · 받은 갱신 아님은 ok=false · 오류 없음이다(로그에 사유 코드).
//   - 추적 ref 를 읽는 git 을 띄우기 전에 브랜치 · 원격 이름 꼴과 신뢰 경계(boundary - 추적 ref 와 그 reflog 파일 자리까지)를 지난다.
//     upstream 을 묻는 for-each-ref 는 refs/heads/<b> 의 **이름**과 설정만 쓴다(그 ref 의 OID 는 안 쓴다).
//
// git 실패 · 경계 밖은 오류(*model.TreeError)다.
func (r *Reader) RemoteTip(ctx context.Context, branch string) (RemoteTip, bool, error) {
	if err := validBranchName(branch); err != nil {
		return RemoteTip{}, false, r.treeFail(ctx, "원격 끝", branch, treeErr(model.TreeErrInvalid, err))
	}
	out, _, err := r.runCapped(ctx, smallStdoutMax, "config", "-z", "--get-regexp", upstreamConfigPattern(branch))
	var ce *CommandError
	if err != nil && !(errors.As(err, &ce) && ce.ExitCode == 1 && ce.Err == nil) { // 종료 1 = 맞는 설정이 없다
		return RemoteTip{}, false, r.treeFail(ctx, "원격 끝(설정)", branch, treeErr(model.TreeErrGit, err))
	}
	remote, ref := "origin", "refs/remotes/origin/"+branch
	if upstreamConfigured(branch, out) {
		local := "refs/heads/" + branch
		out, _, err = r.runCapped(ctx, smallStdoutMax, "for-each-ref", "--format=%(refname)%00%(upstream)%00%(upstream:remotename)%00", local)
		if err != nil {
			return RemoteTip{}, false, r.treeFail(ctx, "원격 끝(upstream)", branch, treeErr(model.TreeErrGit, err))
		}
		var why string
		if remote, ref, why = parseUpstream(out, local); why != "" {
			return r.unproven(ctx, why)
		}
	}
	// reflog 자리(logs/<ref>)도 경계 안이어야 한다 - git 은 그 파일을 열어 읽는다(files 저장소).
	if _, err := r.boundary(ctx, ref, "logs/"+ref); err != nil {
		return RemoteTip{}, false, r.treeFail(ctx, "원격 끝", branch, err)
	}
	out, _, err = r.runCapped(ctx, smallStdoutMax, "for-each-ref", "--format=%(refname)%00%(symref)%00%(objectname)%00", ref)
	if err != nil {
		return RemoteTip{}, false, r.treeFail(ctx, "원격 끝", branch, treeErr(model.TreeErrGit, err))
	}
	sha, found, err := parseBranchTip(out, ref)
	switch {
	case errors.Is(err, errSymbolicRef):
		return r.unproven(ctx, remoteSymbolic)
	case err != nil:
		return RemoteTip{}, false, r.treeFail(ctx, "원격 끝", branch, treeErr(model.TreeErrGit, err))
	case !found:
		return r.unproven(ctx, remoteNoRef)
	}
	out, _, err = r.runCapped(ctx, smallStdoutMax, "log", "-g", "-1", "--date=unix", "--format=%H%x00%gd%x00%gs%x00", ref, "--")
	if err != nil {
		return RemoteTip{}, false, r.treeFail(ctx, "원격 끝(reflog)", branch, treeErr(model.TreeErrGit, err))
	}
	newSHA, at, subject, found, err := parseReflogTip(out)
	switch {
	case err != nil:
		return RemoteTip{}, false, r.treeFail(ctx, "원격 끝(reflog)", branch, treeErr(model.TreeErrGit, err))
	case !found:
		return r.unproven(ctx, remoteNoReflog)
	case newSHA != sha:
		return r.unproven(ctx, remoteReflogStale)
	case !fetchedReflogSubject(subject):
		return r.unproven(ctx, remoteNotFetched)
	}
	return RemoteTip{Remote: remote, Ref: ref, SHA: sha, FetchedAt: at}, true, nil
}

// unproven 은 원격 끝을 증명하지 못한 까닭을 사유 코드로만 남기고 ok=false 를 낸다.
func (r *Reader) unproven(ctx context.Context, why string) (RemoteTip, bool, error) {
	r.log.InfoContext(ctx, "원격 끝을 증명하지 못했다 - 원격 끝 · 시각을 싣지 않는다", "reason", why)
	return RemoteTip{}, false, nil
}

// upstreamConfigPattern 은 branch 의 remote · merge 설정 두 열쇠만 맞추는 `config --get-regexp` 패턴이다. 브랜치 이름은
// validBranchName 을 지난 값이고 정규식 메타 문자는 이스케이프한다(이름의 `.` · `+` · `(` 가 패턴으로 안 읽힌다).
func upstreamConfigPattern(branch string) string {
	return `^branch\.` + regexp.QuoteMeta(branch) + `\.(remote|merge)$`
}

// upstreamConfigured 는 `config -z --get-regexp` 출력(열쇠\n값\0 …)에 branch 의 upstream 설정(remote · merge 열쇠)이 하나라도 있는가다.
// 다른 브랜치(이름이 branch 로 시작하는 `main.x`)의 열쇠는 안 센다. 순수 함수다.
func upstreamConfigured(branch string, out []byte) bool {
	want := "branch." + branch + "."
	for _, rec := range strings.Split(string(out), "\x00") {
		key, _, ok := strings.Cut(rec, "\n")
		if !ok {
			key = rec // 값 없는 열쇠(`branch.main.merge` 만 있는 불리언 꼴)도 설정이다
		}
		if rest, ok := strings.CutPrefix(key, want); ok {
			if k := strings.ToLower(rest); k == "remote" || k == "merge" {
				return true
			}
		}
	}
	return false
}

// parseUpstream 은 `for-each-ref --format=%(refname)%00%(upstream)%00%(upstream:remotename)%00 <local>` 출력에서 이름이 정확히 local 인
// 레코드의 원격 이름과 upstream ref 를 낸다(for-each-ref 의 패턴은 접두라 `<local>/x` 레코드도 올 수 있다). 레코드가 없거나 upstream 이
// refs/remotes/ 밖 · 비었거나 원격 이름 · ref 이름이 꼴 밖이면 why 가 remoteNotTracking 이다. 꼴이 깨진 레코드도 그렇다. 순수 함수다.
func parseUpstream(out []byte, local string) (remote, ref, why string) {
	for _, line := range strings.Split(string(out), "\n") {
		f := strings.Split(line, "\x00")
		if len(f) != 4 || f[0] != local || f[3] != "" {
			continue
		}
		ref, remote = f[1], f[2]
		name, ok := strings.CutPrefix(ref, "refs/remotes/")
		if !ok || validBranchName(name) != nil || validBranchName(remote) != nil {
			return "", "", remoteNotTracking
		}
		return remote, ref, ""
	}
	return "", "", remoteNotTracking
}

// fetchedReflogSubject 는 reflog 항목 제목 s 가 원격에서 받은 갱신인가다: 첫 낱말이 `fetch` · `pull`(그 뒤 공백 · `:` - git 은 제목을
// 「<명령과 인자>: <무엇>」으로 쓴다, `remote update` 는 `fetch --multiple`), `clone: `, 또는 `update by push`(push 가 자기 원격 추적 ref 를
// 옮긴 것 - 원격이 그 끝을 받았다). 순수 함수다.
func fetchedReflogSubject(s string) bool {
	if s == "update by push" || strings.HasPrefix(s, "clone: ") {
		return true
	}
	for _, cmd := range []string{"fetch", "pull"} {
		if rest, ok := strings.CutPrefix(s, cmd); ok && (strings.HasPrefix(rest, " ") || strings.HasPrefix(rest, ":")) {
			return true
		}
	}
	return false
}

// parseReflogTip 은 `log -g -1 --date=unix --format=%H%x00%gd%x00%gs%x00` 출력에서 reflog 마지막 항목의 새 sha · 시각 · 제목을 낸다.
// 출력이 비면 found=false(reflog 없음)다. 꼴이 다르면 오류다. 순수 함수다.
func parseReflogTip(out []byte) (sha string, at time.Time, subject string, found bool, err error) {
	s := strings.TrimLeft(string(out), "\n")
	if strings.TrimSpace(s) == "" {
		return "", time.Time{}, "", false, nil
	}
	toks := strings.Split(s, "\x00")
	if len(toks) != 4 || strings.TrimSpace(toks[3]) != "" {
		return "", time.Time{}, "", false, fmt.Errorf("reflog 출력이 필드 3 개로 안 떨어진다: %q", sanitizeExcerpt(out, 120))
	}
	if err := checkOIDShape(toks[0]); err != nil {
		return "", time.Time{}, "", false, fmt.Errorf("reflog: %w", err)
	}
	sel := toks[1]
	i := strings.LastIndex(sel, "@{")
	if i < 0 || !strings.HasSuffix(sel, "}") {
		return "", time.Time{}, "", false, fmt.Errorf("reflog 선택자에 시각이 없다: %q", sanitizeExcerpt([]byte(sel), 120))
	}
	sec, perr := strconv.ParseInt(sel[i+2:len(sel)-1], 10, 64)
	if perr != nil || sec <= 0 {
		return "", time.Time{}, "", false, fmt.Errorf("reflog 시각이 유닉스 초가 아니다: %q", sanitizeExcerpt([]byte(sel), 120))
	}
	return toks[0], time.Unix(sec, 0).UTC(), toks[2], true, nil
}

// RootCommits 는 커밋 rev 에서 닿는 뿌리 커밋(부모 없는 커밋)들이다 - 저장소 지문. 정렬 · 중복 제거해 낸다. rev 가 없으면(커밋이 없는
// 저장소의 HEAD) 빈 목록이다. 출력은 읽는 도중 smallStdoutMax 에서 끊는다(넘치면 오류 - 자른 지문을 내지 않는다).
func (r *Reader) RootCommits(ctx context.Context, rev string) ([]string, error) {
	if err := validateRev("rev", rev); err != nil {
		return nil, err
	}
	out, _, err := r.runCapped(ctx, smallStdoutMax, "rev-list", "--ignore-missing", "--max-parents=0", rev, "--")
	if err != nil {
		r.log.WarnContext(ctx, "뿌리 커밋 읽기 실패", "rev", rev, "error", err.Error())
		return nil, fmt.Errorf("뿌리 커밋 읽기 실패(%s): %w", rev, err)
	}
	return parseRootCommits(out)
}

// parseRootCommits 는 `rev-list --max-parents=0` 출력을 정렬 · 중복 제거한 전체 OID 목록으로 접는다(빈 줄은 버린다). 전체 OID 꼴이
// 아닌 줄이 있으면 오류다. 순수 함수다.
func parseRootCommits(out []byte) ([]string, error) {
	shas := []string{}
	for _, l := range strings.Split(string(out), "\n") {
		if l = strings.TrimSpace(l); l == "" {
			continue
		}
		if err := checkOIDShape(l); err != nil {
			return nil, fmt.Errorf("뿌리 커밋: %w", err)
		}
		shas = append(shas, l)
	}
	slices.Sort(shas)
	return slices.Compact(shas), nil
}
