package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/kweiza/flightdeck/internal/api"
	"github.com/kweiza/flightdeck/internal/judge"
	"github.com/kweiza/flightdeck/internal/model"
	"github.com/kweiza/flightdeck/internal/service"
)

// fd land --push - 원격 랜딩(설계 4.11 「머신 사이 랜딩」)의 셸 손잡이.
//
// 순서: 차례를 쥔다(land acquire, 재진입이면 그대로) → git fetch → 원격 기본 브랜치가 HEAD 의 조상인가(아니면 rebase 하라고 하고
// 레인은 쥔 채 멈춘다) → git push <원격> HEAD:<기본>(강제 없음 - 원격에서 ff 가 아니면 거절) → git ls-remote 로 원격 확인 → 주 트리가
// 깨끗하고 그 브랜치면 ff → land ok 보고. push 가 거절되면 land fail 로 보고하고 다시 줄 서라고 한다.
//
// ★ 지금 이 기기의 절차(주 트리에서 merge --ff-only → push → land ok)는 그대로다 - 이 명령은 그것을 대신하지 않고 곁에 선다. 원격
// 절차는 저장소를 가진 어느 기기에서나 맞아서, 마운트가 있는 기기에서 불러도 결과가 같다.
//
// ★ rebase · 검증은 하지 않는다. 충돌을 푸는 것과 검증 관문은 세션의 일이다(4.11 2) - 이 명령이 rebase 하면 검증 안 된 커밋을
// push 한다.

// landPushTimeout 은 fetch · push · ls-remote 를 다 합친 기한이다. 네트워크 git 이라 훅의 gitOutTimeout(3초)으로는 모자란다.
var landPushTimeout = 5 * time.Minute

// landPushOutcome 은 git 쪽 결말이다.
type landPushOutcome string

const (
	pushNeedRebase landPushOutcome = "need-rebase" // 원격 끝이 HEAD 의 조상이 아니다 - push 안 했다
	pushNothing    landPushOutcome = "nothing"     // 원격 끝이 이미 HEAD 다 - push 안 했다
	pushRejected   landPushOutcome = "rejected"    // push 가 실패했고 원격도 HEAD 가 아니다
	pushPushed     landPushOutcome = "pushed"      // 원격이 HEAD 를 받았다
)

// landPushResult 는 landPush 의 결과다.
type landPushResult struct {
	Outcome   landPushOutcome
	Head      string // 이 워크트리의 HEAD
	Tip       string // fetch 뒤 원격 추적 끝(push 앞)
	Remote    string // push 뒤 ls-remote 가 본 원격 끝(못 읽었으면 빈 글)
	Confirmed bool   // Remote == Head
	Detail    string // 거절 까닭(push 의 git 오류 원문 - 로컬 단말에만 찍는다, 서버 보고에는 landRejectDetail 의 고정 사유만)
	ExitCode  int    // push 의 git 종료 코드(못 읽었으면 -1)
	MainTree  string // 주 트리 ff 의 결말 한 줄
}

// landPush 는 dir 의 워크트리에서 git 절차를 돈다. 오류는 push **앞에서** 멈춘 것이다(fetch · rev-parse 실패) - 원격은 그대로다.
func landPush(ctx context.Context, dir, remote, branch string) (landPushResult, error) {
	var r landPushResult
	// 원격 · 브랜치는 서버 응답에서 올 수 있다 - git 위치 인자로 넣기 전에 렌더와 같은 판정(judge.LandRefRefusal)으로 재고(앞 `-` 의
	// 선택지 · URL · 셸 글자를 막는다), git 이 받는 자리에는 --end-of-options 를 넣는다.
	if judge.LandRefRefusal(remote) != "" || judge.LandRefRefusal(branch) != "" {
		return r, fmt.Errorf("원격 %q · 브랜치 %q 가 받을 수 있는 이름이 아니다", clip(remote, 64), clip(branch, 120))
	}
	top, err := gitOutCtx(ctx, dir, "rev-parse", "--show-toplevel")
	if err != nil {
		return r, err
	}
	// 원격은 이 저장소에 이미 있는 이름일 때만 쓴다 - 서버가 준 이름으로 모르는 곳에 push 하지 않는다.
	if err := localRemote(ctx, top, remote); err != nil {
		return r, err
	}
	if r.Head, err = gitOutCtx(ctx, top, "rev-parse", "--verify", "HEAD^{commit}"); err != nil {
		return r, err
	}
	tracking := "refs/remotes/" + remote + "/" + branch
	if _, err = gitOutCtx(ctx, top, "fetch", "--quiet", "--end-of-options", remote, "+refs/heads/"+branch+":"+tracking); err != nil {
		return r, err
	}
	if r.Tip, err = gitOutCtx(ctx, top, "rev-parse", "--verify", "--end-of-options", tracking+"^{commit}"); err != nil {
		return r, err
	}
	if r.Tip == r.Head {
		r.Outcome = pushNothing
		return r, nil
	}
	if _, err = gitOutCtx(ctx, top, "merge-base", "--is-ancestor", r.Tip, r.Head); err != nil {
		var ee *exec.ExitError
		if errors.As(err, &ee) && ee.ExitCode() == 1 {
			r.Outcome = pushNeedRebase
			return r, nil
		}
		return r, err
	}
	_, perr := gitOutCtx(ctx, top, "push", "--quiet", "--end-of-options", remote, "HEAD:refs/heads/"+branch)
	// 원격 확인은 push 의 답과 따로 잰다 - push 가 오류를 냈어도(연결이 끝에서 끊김) 원격이 받았을 수 있고, 그때 fail 로 보고하면
	// 랜딩된 브랜치를 다시 줄 세운다.
	if out, lerr := gitOutCtx(ctx, top, "ls-remote", "--end-of-options", remote, "refs/heads/"+branch); lerr == nil {
		if f := strings.Fields(out); len(f) > 0 {
			r.Remote = f[0]
		}
	}
	r.Confirmed = r.Remote == r.Head
	switch {
	case r.Confirmed:
		r.Outcome = pushPushed
	case perr != nil:
		r.Outcome, r.Detail, r.ExitCode = pushRejected, perr.Error(), -1
		var ee *exec.ExitError
		if errors.As(perr, &ee) {
			r.ExitCode = ee.ExitCode()
		}
		return r, nil
	default:
		// push 는 성공이라 했는데 ls-remote 가 다른 값(또는 못 읽음)이다 - 그 사이 남이 올렸거나 원격을 못 읽었다. 받은 것은 git 이
		// 확인했으므로 pushed 이되 원격 확인은 안 됐다고 적는다.
		r.Outcome = pushPushed
	}
	r.MainTree = ffMainTree(ctx, top, tracking, branch)
	return r, nil
}

// ffMainTree 는 주 트리가 깨끗하고 그 브랜치에 있으면 원격 추적 끝으로 ff 하고, 결말을 한 줄로 낸다. 실패는 랜딩을 되돌리지 않는다 -
// 원격이 정본이고 주 트리는 다음 fetch 로 따라온다.
func ffMainTree(ctx context.Context, top, tracking, branch string) string {
	list, err := gitOutCtx(ctx, top, "worktree", "list", "--porcelain")
	if err != nil {
		return "주 트리를 못 찾았다: " + clip(err.Error(), 160)
	}
	first, _, _ := strings.Cut(list, "\n")
	mainTree, ok := strings.CutPrefix(first, "worktree ")
	if !ok || mainTree == "" {
		return "주 트리를 못 찾았다"
	}
	if cur, err := gitOutCtx(ctx, mainTree, "symbolic-ref", "--quiet", "--short", "HEAD"); err != nil || cur != branch {
		return "주 트리가 " + branch + " 가 아니라 ff 를 건너뛰었다"
	}
	if st, err := gitOutCtx(ctx, mainTree, "status", "--porcelain", "--untracked-files=no"); err != nil || st != "" {
		return "주 트리가 깨끗하지 않아 ff 를 건너뛰었다 - git -C <주 트리> merge --ff-only " + tracking
	}
	if _, err := gitOutCtx(ctx, mainTree, "merge", "--ff-only", "--quiet", tracking); err != nil {
		return "주 트리 ff 실패: " + clip(err.Error(), 160)
	}
	return "주 트리를 ff 했다"
}

// runLandPush 는 fd land --push 다. 종료코드는 LandExitCode 와 같은 질문(「지금 랜딩이 끝났나」)에 답한다 - 보고까지 가서 반납했을
// 때만 0 이다.
func (a *App) runLandPush(ctx context.Context, project, sess string, out io.Writer) int {
	dir, err := os.Getwd()
	if err != nil {
		fmt.Fprintf(out, "push 하지 않았다 — 지금 디렉토리를 못 읽었다: %v\n", err)
		return 1
	}
	// 레인을 잡을 프로젝트와 push 할 저장소가 같은가를 차례 앞에서 잰다 - 다르면 B 의 레인으로 A 를 push 하고 B 에 성공을 보고한다. 다르면
	// 이미 쥔 자리도 놓는다(leave 는 줄에 없어도 성립한다).
	if why := LandPushRepoRefusal(a.landPushRepo(dir, project)); why != "" {
		fmt.Fprintf(out, "push 하지 않았다 — %s. 그 프로젝트의 저장소(워크트리)에서 fd land --push 해라.\n", why)
		a.landWrite(ctx, CmdLandLeave, landReq{Project: project, SessionID: sess, Mode: api.LandModeLeave, Detail: landPushRepoLeave}, out)
		return 1
	}
	lr, sent := a.landWrite(ctx, CmdLandAcquire, landReq{Project: project, SessionID: sess, Mode: api.LandModeAcquire}, out)
	if !sent {
		return 1
	}
	if lr.State != "turn" {
		fmt.Fprintln(out, "차례가 아니라 push 하지 않았다 — 차례가 오면 다시 fd land --push (기다리기는 fd lane wait).")
		return 1
	}
	remote, branch, err := landPushTarget(lr.Procedure)
	if err != nil {
		fmt.Fprintf(out, "push 하지 않았다 — %v. 레인은 쥔 채다(그만두려면 fd land --leave \"<사유>\").\n", err)
		return 1
	}
	pctx, cancel := context.WithTimeout(ctx, landPushTimeout)
	res, err := landPush(pctx, dir, remote, branch)
	cancel()
	tip := remote + "/" + branch
	if err != nil {
		fmt.Fprintf(out, "push 하지 않았다 — %s. 원격은 그대로이고 레인은 쥔 채다: 고친 뒤 다시 fd land --push, 그만두려면 fd land --leave \"<사유>\".\n",
			clip(err.Error(), 300))
		return 1
	}
	switch res.Outcome {
	case pushNeedRebase:
		fmt.Fprintf(out, "push 하지 않았다 — %s(%s)가 HEAD 의 조상이 아니다. git rebase %s 하고 검증한 뒤 다시 fd land --push (레인은 쥔 채다).\n",
			tip, shortSHA(res.Tip), tip)
		return 1
	case pushNothing:
		fmt.Fprintf(out, "push 하지 않았다 — %s 가 이미 HEAD(%s)다. 이미 올렸으면 fd land --ok 로 보고해라.\n", tip, shortSHA(res.Head))
		return 1
	case pushRejected:
		// git 오류 원문(원격 주소의 사용자 정보 · 토큰이 섞일 수 있다)은 이 단말에만 찍고, 서버 원장에는 고정 사유만 보낸다.
		fmt.Fprintf(out, "원격이 push 를 거절했다 — %s\n", clip(res.Detail, 300))
		_, sent = a.landWrite(ctx, CmdLandReport, landReq{Project: project, SessionID: sess, Mode: api.LandModeReport,
			Kind: string(model.LandingLeftFail), Detail: landRejectDetail(tip, res.ExitCode)}, out)
		if sent {
			fmt.Fprintf(out, "다시 줄 서라: fd land → 차례에 git fetch · git rebase %s · 검증 → fd land --push\n", tip)
		}
		return 1
	}
	fmt.Fprintln(out, landPushLine(res, tip))
	lr, sent = a.landWrite(ctx, CmdLandReport, landReq{Project: project, SessionID: sess, Mode: api.LandModeReport,
		Kind: string(model.LandingLeftOK), Detail: landPushDetail(res, tip)}, out)
	if !sent {
		fmt.Fprintln(out, "push 는 끝났는데 보고를 못 했다 — fd land --ok 로 다시 보고해라.")
		return 1
	}
	return LandExitCode(lr.State)
}

// landPushTarget 은 push 할 원격 · 브랜치다. 서버가 원격 절차를 냈으면 그 값, 아니면(지금처럼 · 옛 서버) 이 저장소의 origin/HEAD 다.
func landPushTarget(p *service.LandProcedure) (remote, branch string, err error) {
	if p != nil {
		if p.Branch == "" {
			return "", "", errors.New("서버가 이 프로젝트의 기본 브랜치를 모른다")
		}
		return p.Remote, p.Branch, nil
	}
	head, err := gitOut("", "symbolic-ref", "--quiet", "--short", "refs/remotes/"+service.LandRemote+"/HEAD")
	if err != nil || head == "" {
		return "", "", errors.New(service.LandRemote + "/HEAD 를 못 읽어 기본 브랜치를 모른다(git remote set-head " + service.LandRemote + " --auto)")
	}
	return service.LandRemote, strings.TrimPrefix(head, service.LandRemote+"/"), nil
}

// localRemote 는 name 이 저장소 top 의 `git remote` 목록에 있는가다(없으면 오류).
func localRemote(ctx context.Context, top, name string) error {
	out, err := gitOutCtx(ctx, top, "remote")
	if err != nil {
		return err
	}
	for _, r := range strings.Split(out, "\n") {
		if strings.TrimSpace(r) == name {
			return nil
		}
	}
	return fmt.Errorf("원격 %q 가 이 저장소의 git remote 에 없다 - 이 저장소에 있는 원격으로만 push 한다", clip(name, 64))
}

// landRejectDetail 은 push 거절의 fail 보고에 싣는 고정 사유다(줄 행 left_detail). 순수 함수다. git 오류 원문은 싣지 않는다 - 원격 주소의
// 사용자 정보 · 토큰이 섞일 수 있어 서버 원장에 남기지 않는다. tip 은 judge.LandRefRefusal 를 지난 이름이다.
func landRejectDetail(tip string, exitCode int) string {
	return fmt.Sprintf("원격 랜딩 push 거절(%s) - ff 아님 또는 원격 거절(git 종료 코드 %d)", tip, exitCode)
}

// landPushLine 은 push 결말 한 줄이다. 순수 함수다.
func landPushLine(r landPushResult, tip string) string {
	s := fmt.Sprintf("push 했다 — %s ← %s", tip, shortSHA(r.Head))
	if r.Confirmed {
		s += " · 원격 확인: " + tip + " = " + shortSHA(r.Remote)
	} else {
		s += " · 원격에서 아직 못 봄(ls-remote " + orDash(shortSHA(r.Remote)) + ")"
	}
	return s + " · " + r.MainTree
}

// landPushDetail 은 ok 보고에 싣는 한 줄이다(줄 행 left_detail). 순수 함수다. 꼴은 서버가 원격 확인에 다시 읽으므로 judge 한 곳에 있다
// (judge.LandPushDetail · judge.ParseLandPushDetail).
func landPushDetail(r landPushResult, tip string) string {
	return judge.LandPushDetail(judge.LandPushReport{Tip: tip, SHA: r.Head, Confirmed: r.Confirmed})
}

// landPushRepoLeave 는 대상이 지금 저장소와 달라 줄에서 빠질 때의 고정 사유다.
const landPushRepoLeave = "원격 랜딩 대상 프로젝트가 지금 저장소와 달라 push 하지 않았다"

// landPushRepo 는 원격 랜딩의 대상과 지금 저장소를 맞댈 재료다.
type landPushRepo struct {
	Target      string   // 레인을 잡을 프로젝트(--project 또는 이 세션의 것)
	LocalKey    string   // 이 실행의 프로젝트 키(FD_PROJECT · 묶기 · 주 저장소 이름 - 세션이 연 키)
	LocalCommon string   // 이 실행의 저장소(git 공통 디렉토리)
	DirCommon   string   // push 할 디렉토리의 저장소(못 읽었으면 빈 글)
	Bound       []string // 이 저장소 묶기의 지문(뿌리 커밋 - 묶기가 없거나 지문이 없으면 빈다)
	DirRoots    []string // push 할 디렉토리의 뿌리 커밋(Bound 가 있을 때만 잰다, 못 읽었으면 빈다)
}

// landPushRepo 는 dir 에서 push 할 때의 맞댐 재료를 읽는다.
func (a *App) landPushRepo(dir, target string) landPushRepo {
	r := landPushRepo{Target: target, LocalKey: a.proj.ID, LocalCommon: a.proj.CommonDir}
	if out, err := gitOut(dir, "rev-parse", "--path-format=absolute", "--git-common-dir"); err == nil {
		r.DirCommon = strings.TrimSpace(out)
	}
	path, _ := ConfigPath(a.env, homeDir(a.env))
	cfg, _, _ := LoadConfig(path)
	if i := cfg.Repo(r.LocalCommon); i >= 0 && len(cfg.Repos[i].Fingerprint) > 0 {
		r.Bound = cfg.Repos[i].Fingerprint
		if top, err := gitOut(dir, "rev-parse", "--show-toplevel"); err == nil {
			r.DirRoots, _ = readRepoRoots(top)
		}
	}
	return r
}

// LandPushRepoRefusal 은 원격 랜딩을 하지 않을 까닭이다(빈 글이면 한다). 순수 함수다. push 는 지금 디렉토리의 origin · HEAD 로 하므로
// 레인의 프로젝트가 그 저장소의 것이어야 한다: 지금 디렉토리가 이 실행의 저장소이고, 대상이 이 실행의 프로젝트 키이고, 묶기 지문이
// 있으면 지금 저장소의 뿌리 커밋이 그것과 겹쳐야 한다. 뿌리를 못 읽은 것(얕은 클론)은 어긋남으로 보지 않는다 - 등록도 원격으로만 맞댄다.
func LandPushRepoRefusal(r landPushRepo) string {
	if strings.TrimSpace(r.DirCommon) == "" || strings.TrimSpace(r.LocalCommon) == "" ||
		filepath.Clean(r.DirCommon) != filepath.Clean(r.LocalCommon) {
		return "지금 디렉토리의 저장소가 이 실행의 저장소(" + clip(orDash(r.LocalKey), 64) + ")가 아니다"
	}
	if strings.TrimSpace(r.Target) != strings.TrimSpace(r.LocalKey) {
		return "대상 프로젝트 " + clip(orDash(r.Target), 64) + " 는 지금 저장소의 프로젝트 " + clip(orDash(r.LocalKey), 64) + " 가 아니다"
	}
	if len(r.Bound) > 0 && len(r.DirRoots) > 0 && !slices.ContainsFunc(r.DirRoots, func(x string) bool { return slices.Contains(r.Bound, x) }) {
		return "지금 저장소의 뿌리 커밋이 이 저장소 묶기의 지문과 겹치지 않는다"
	}
	return ""
}
