package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"github.com/kweiza/flightdeck/internal/lang"
)

// 주 트리 막기(스펙 4.2.5) - PreToolUse(Edit|Write|NotebookEdit) 의 `fd hook main-tree-guard`.
//
// ★ 이 훅은 이 기기의 **모든** Claude Code 세션의 편집마다 동기로 돈다. 그래서:
//   - 막는 것은 「이 기기에 묶인(fd project register) 저장소의 **주 워크트리** 안, git 이 무시하지 않는 파일」 하나뿐이다. 묶기 없는
//     저장소 · 링크된 워크트리 · 하위 저장소(.git 파일 · 디렉토리를 가진 하위 트리) · `.git` 안 · 무시 파일은 그대로 지난다.
//   - 판정에 네트워크를 안 쓴다(설정 파일 · 파일시스템 · git check-ignore 하나). 묶기가 하나도 없으면 git 도 안 띄운다.
//   - 판정이 실패하면(설정을 못 읽음 · git 실패 · 패닉) **허용**한다(fail-open). git 실패는 systemMessage 로 사람에게 알린다.
//   - FD_MAIN_TREE_GUARD=off(0 · false · no) 면 아무것도 안 한다.
//
// Bash 로 고치는 것은 못 막는다 - Stop 처방이 그 기기의 관측(주 트리 미커밋 · 선점 없이 앞선 브랜치)으로 알린다(judge 의 main-dirty ·
// stray-branch).

// mainTreeGuardEnv 는 주 트리 막기를 끄는 깃발이다.
const mainTreeGuardEnv = "FD_MAIN_TREE_GUARD"

// mainTreeGuardBudget 은 막기 판정의 git 기한이다 - 하네스 제한(hooks.json 5초) 안, 편집마다 사람이 기다리는 시간이라 짧게 끊는다.
var mainTreeGuardBudget = 2 * time.Second

// mainTreeGuardOff 는 깃발이 막기를 껐는가다. 순수 함수다.
func mainTreeGuardOff(get func(string) (string, bool)) bool {
	v, _ := get(mainTreeGuardEnv)
	switch strings.ToLower(strings.TrimSpace(v)) {
	case "off", "0", "false", "no":
		return true
	}
	return false
}

// mainTreeGuardTools 는 막기가 보는 도구다(hooks.json matcher 와 같은 셋 - 다른 이름이 오면 지난다).
var mainTreeGuardTools = map[string]bool{"Edit": true, "Write": true, "NotebookEdit": true}

// runMainTreeGuard 는 `fd hook main-tree-guard` 의 이른 진입이다(main.go - newApp 의 git · 설정 · 클라이언트 초기화 전). 늘 0 이다.
func runMainTreeGuard(env func(string) (string, bool), stdin io.Reader, out io.Writer, log *slog.Logger) int {
	raw, err := io.ReadAll(io.LimitReader(stdin, 4<<20))
	if err != nil {
		log.Warn("주 트리 막기: stdin 읽기 실패 - 허용한다", "error", err.Error())
		return 0
	}
	guardMainTree(env, raw, out, log)
	return 0
}

// guardMainTree 는 페이로드 하나를 판정해 막으면 deny 를, 판정이 실패하면 systemMessage 를 낸다. 패닉도 허용이다.
func guardMainTree(env func(string) (string, bool), raw []byte, out io.Writer, log *slog.Logger) {
	defer func() {
		if v := recover(); v != nil {
			log.Error("주 트리 막기가 패닉으로 멈췄다 - 허용한다", "reason", "panic", "error", clip(fmt.Sprint(v), 200))
		}
	}()
	if mainTreeGuardOff(env) {
		return
	}
	p, err := ParseHookPayload(raw)
	if err != nil {
		log.Warn("주 트리 막기: 페이로드 해석 실패 - 허용한다", "error", err.Error())
		return
	}
	if !mainTreeGuardTools[p.ToolName] {
		return
	}
	paths := EditedPaths(p.ToolInput, p.CWD)
	if len(paths) == 0 {
		return
	}
	cfgPath, _ := ConfigPath(env, homeDir(env))
	cfg, _, _ := LoadConfig(cfgPath)
	if len(cfg.Repos) == 0 {
		return // 묶인 저장소가 없다 - git 도 안 띄운다
	}
	ctx, cancel := context.WithTimeout(context.Background(), mainTreeGuardBudget)
	defer cancel()
	v := JudgeMainTreeEdit(ctx, cfg.Repos, paths, checkIgnored)
	switch {
	case v.Deny != "":
		emitPreToolUse(out, map[string]any{"permissionDecision": "deny", "permissionDecisionReason": lang.FromEnv(env).Text(v.Deny)})
	case v.Warn != "":
		log.Warn("주 트리 막기: 판정 실패 - 허용한다", "error", v.Warn)
		emitJSONLine(out, map[string]string{"systemMessage": lang.FromEnv(env).Text("fd 주 트리 막기: 판정을 못 해 편집을 허용했다(" + v.Warn + ")")})
	}
}

// MainTreeVerdict 는 막기 판정이다. Deny 가 있으면 막고(그 글이 까닭), Warn 만 있으면 허용하되 알린다, 둘 다 비면 그냥 지난다.
type MainTreeVerdict struct{ Deny, Warn string }

// ignoreCheck 는 저장소 뿌리 root 에서 path 가 git 무시 파일인가다(오류면 판정 못 함).
type ignoreCheck func(ctx context.Context, root, path string) (bool, error)

// JudgeMainTreeEdit 는 편집 대상 paths(절대경로) 가운데 묶인 저장소(repos)의 주 워크트리 안 · 무시되지 않는 파일이 있으면 막는다.
// 파일시스템만 읽고 git 은 막기 후보가 있을 때만 ignored 로 부른다.
func JudgeMainTreeEdit(ctx context.Context, repos []RepoBinding, paths []string, ignored ignoreCheck) MainTreeVerdict {
	var warn string
	for _, raw := range paths {
		if !filepath.IsAbs(raw) {
			continue // 좌표를 모르는 상대경로는 지어내지 않는다
		}
		path := realPathOf(raw)
		top, gitDirKind := worktreeTopOf(path)
		if top == "" || gitDirKind != gitEntryDir {
			continue // git 트리 밖이거나 링크된 워크트리 · 하위 모듈(.git 파일)이다
		}
		r, ok := boundMainRoot(repos, top)
		if !ok {
			continue // 이 기기에 묶이지 않은 저장소다
		}
		if pathWithin(path, filepath.Join(top, ".git")) {
			continue // git 내부(.git/info/exclude 따위)는 트리 편집이 아니다
		}
		ign, err := ignored(ctx, top, path)
		if err != nil {
			warn = clip(err.Error(), 200)
			continue
		}
		if ign {
			continue
		}
		return MainTreeVerdict{Deny: mainTreeDenyText(raw, r.Project, top)}
	}
	return MainTreeVerdict{Warn: warn}
}

// mainTreeDenyText 는 막을 때 모델에게 주는 글이다 - 무엇을 왜 막았고 어디서 고치면 되는지(pick 명령)와 끄는 법.
func mainTreeDenyText(path, project, root string) string {
	return fmt.Sprintf("fd 주 트리 막기: %s 는 fd 에 등록된 저장소(프로젝트 %s)의 주 트리 %s 안이다 - 주 트리는 고치지 않는다.\n"+
		"  → fd pick <항목 id> 로 항목을 선점하고 그 응답이 주는 워크트리(.flightdeck/worktrees/<항목 id>)에서 고쳐라. 항목이 없으면 fd add 로 먼저 세운다.\n"+
		"  → git 이 무시하는 파일과 링크된 워크트리는 막지 않는다. 이 막기를 끄려면 환경 변수 %s=off.",
		clip(path, 300), clip(orDash(project), 64), clip(root, 300), mainTreeGuardEnv)
}

// realPathOf 는 path 의 가장 깊은 있는 조상의 심볼릭 링크를 풀고 나머지를 붙인 경로다(없는 파일 · 디렉토리도 된다). 못 풀면 Clean 만 한다.
func realPathOf(path string) string {
	path = filepath.Clean(path)
	rest := ""
	for d := path; ; {
		if r, err := filepath.EvalSymlinks(d); err == nil {
			return filepath.Join(r, rest)
		}
		parent := filepath.Dir(d)
		if parent == d {
			return path
		}
		rest = filepath.Join(filepath.Base(d), rest)
		d = parent
	}
}

type gitEntry int

const (
	gitEntryNone gitEntry = iota
	gitEntryDir           // .git 디렉토리 - 주 워크트리 또는 독립 저장소
	gitEntryFile          // .git 파일 - 링크된 워크트리 또는 하위 모듈
)

// worktreeTopOf 는 path 에서 위로 올라가며 처음 만난 `.git` 을 가진 디렉토리와 그 `.git` 의 꼴이다(git rev-parse --show-toplevel 의
// 파일시스템 판 - 프로세스를 안 띄운다). 없으면 빈 글이다.
func worktreeTopOf(path string) (string, gitEntry) {
	for d := filepath.Dir(path); ; {
		if fi, err := os.Lstat(filepath.Join(d, ".git")); err == nil {
			if fi.IsDir() {
				return d, gitEntryDir
			}
			return d, gitEntryFile
		}
		parent := filepath.Dir(d)
		if parent == d {
			return "", gitEntryNone
		}
		d = parent
	}
}

// boundMainRoot 는 top 이 묶인 저장소의 주 워크트리 뿌리면 그 묶기다. 묶기의 공통 디렉토리도 심볼릭 링크를 풀어 맞댄다.
func boundMainRoot(repos []RepoBinding, top string) (RepoBinding, bool) {
	for _, r := range repos {
		root := MainRepoRoot(r.CommonDir)
		if root == "" {
			continue
		}
		if root == top || realPathOf(root) == top {
			return r, true
		}
	}
	return RepoBinding{}, false
}

// pathWithin 은 path 가 dir 이거나 그 아래인가다. 순수 함수다.
func pathWithin(path, dir string) bool {
	rel, err := filepath.Rel(dir, path)
	return err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))
}

// checkIgnored 는 `git check-ignore -q` 다 - 0 이면 무시 파일, 1 이면 아님, 그 밖은 오류다. 추적 중인 파일은 무시 규칙에 맞아도 「아님」이다
// (--no-index 를 안 쓴다 - 추적 파일의 편집은 막는다).
func checkIgnored(ctx context.Context, root, path string) (bool, error) {
	_, err := gitOutCtx(ctx, root, "check-ignore", "-q", "--", path)
	if err == nil {
		return true, nil
	}
	var ee *exec.ExitError
	if errors.As(err, &ee) && ee.ExitCode() == 1 {
		return false, nil
	}
	return false, err
}
