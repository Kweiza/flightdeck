package main

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/kweiza/flightdeck/internal/gitreader"
	"github.com/kweiza/flightdeck/internal/judge"
	"github.com/kweiza/flightdeck/internal/model"
	"github.com/kweiza/flightdeck/internal/service"
)

// 세션이 받는 곳: 보드 초인종의 배달 주소(board/README 「세션에 알림」).
//
// SessionStart · UserPromptSubmit 훅이 세션을 연 김에 그 세션의 cross-session messaging 소켓과 권한 모드를
// 원장에 적는다(PUT /api/v1/sessions/{id}/inbox). 보드는 그 프로젝트 · 그 기계의 것을 읽어 보낸다.
// 예전에는 보드 폴더에 따로 적고(board/session_inbox.py hook) 폴더 접두로 프로젝트를 다시 판정했다.
// 세션의 프로젝트는 이 원장이 git-common-dir 로 이미 정해 두었으므로 그 둘째 장부 · 둘째 판정을 없앴다.
//
// ★ CLAUDE_CODE_MESSAGING_TOKEN 은 읽지도 보내지도 않는다. 그 토큰은 「이 세션의 자식 프로세스」를 증명하는
//   값이고 macOS · Linux 에서는 연결에 없어도 되며, 자식이 아닌 보드가 내밀어도 쓸모가 없다(실측 2.1.330).
//   보내지 않으면 원장 · 로그 · 응답 어디에도 샐 것이 없다.
// ★ 사람이 연 세션만 적는다. -p · SDK 작업자는 보드 알림을 받을 사람이 없다(attended).
// ★ Claude Code 하네스로 선언된 훅만 적는다. 소켓 환경 변수는 그 Claude Code 프로세스의 것인데 자식 프로세스에
//   그대로 물려간다: 조정 세션이 띄운 codex 의 훅이 부모 소켓(과 ATTENDED=1)을 보고 자기 카드의 받는 곳으로 적자,
//   보드가 부모 소켓에 codex 세션 id 를 실어 보내 부모는 버렸고(id 불일치), 같은 소켓의 맞는 등록까지 밀려났다.
//   미상(빈 값)도 적지 않는다: 하네스는 환경으로 못 가른다(app.go 의 harness).
// ★ 보드를 깔지 않은 기계(보드 설정 폴더가 없음)에서는 아무것도 안 보낸다: 그 기계의 받는 곳은 읽을 보드가 없다.
// ★ 실패는 훅을 막지 않는다(hook.go 머리말). 옛 서버(018 이전)는 이 경로를 몰라 404 · 405 를 내고,
//   그때는 다음 프롬프트가 다시 적으므로 서버가 올라간 뒤 저절로 채워진다.

// EnvMessagingSocket 은 Claude Code 가 훅 환경에 주는 그 세션의 inbox 소켓이다.
const EnvMessagingSocket = "CLAUDE_CODE_MESSAGING_SOCKET"

// boardConfigDir 는 보드 설정 폴더다(홈 아래). board/README 「설정」의 BOARD_AUTH · BOARD_WATCH 가 사는 자리.
const boardConfigDir = ".config/flightdeck-board"

// sessionAttended 는 사람이 연 세션인가다. -p · SDK 작업자는 CLAUDE_CODE_SESSION_ATTENDED=0, 터미널 세션은 1
// (없으면 entrypoint 가 cli 인지로 본다).
func sessionAttended(get func(string) (string, bool)) bool {
	if v, ok := get("CLAUDE_CODE_SESSION_ATTENDED"); ok {
		return strings.TrimSpace(v) == "1"
	}
	v, _ := get("CLAUDE_CODE_ENTRYPOINT")
	return strings.TrimSpace(v) == "cli"
}

// modeFromArgs 는 claude 명령줄에서 권한 모드다. 못 정하면 "". 순수 함수다.
func modeFromArgs(args string) string {
	words := strings.Fields(args)
	for _, w := range words { // 권한 확인을 건너뛰는 플래그는 자리와 상관없이 이긴다(claude 가 그렇게 푼다)
		if w == "--dangerously-skip-permissions" {
			return "bypassPermissions"
		}
	}
	for i, w := range words {
		switch {
		case w == "--permission-mode" && i+1 < len(words):
			return words[i+1]
		case strings.HasPrefix(w, "--permission-mode="):
			return strings.TrimPrefix(w, "--permission-mode=")
		}
	}
	return ""
}

// modeFromSettings 는 설정 파일의 permissions.defaultMode 다, 이기는 순서(local > project > user).
// 없으면 "default". read 는 파일 읽기(시험이 바꾼다).
func modeFromSettings(read func(string) ([]byte, error), projectDir, home string) string {
	var paths []string
	if projectDir != "" {
		paths = append(paths, filepath.Join(projectDir, ".claude", "settings.local.json"),
			filepath.Join(projectDir, ".claude", "settings.json"))
	}
	if home != "" {
		paths = append(paths, filepath.Join(home, ".claude", "settings.json"))
	}
	for _, p := range paths {
		raw, err := read(p)
		if err != nil {
			continue
		}
		var cfg struct {
			Permissions struct {
				DefaultMode string `json:"defaultMode"`
			} `json:"permissions"`
		}
		if json.Unmarshal(raw, &cfg) == nil && cfg.Permissions.DefaultMode != "" {
			return cfg.Permissions.DefaultMode
		}
	}
	return "default"
}

// inboxMode 는 받는 세션의 권한 모드다. UserPromptSubmit 페이로드는 permission_mode 를 싣고(shift+tab 으로 바꾼
// 것까지), SessionStart 페이로드는 안 싣는다: 새로 뜬 세션(startup)이면 명령줄 다음 설정 파일로 짐작하고 첫 프롬프트가
// 바로잡는다. 이어지는 세션(resume · clear · compact · fork)이면 ""(모름)을 보내 프롬프트가 고쳐 둔 값을 짐작으로 덮지 않는다.
func (a *App) inboxMode(ctx context.Context, p HookPayload) string {
	if m := strings.TrimSpace(p.PermissionMode); m != "" {
		return m
	}
	if p.HookEventName == "SessionStart" && p.Source != "" && p.Source != "startup" {
		return ""
	}
	if pid, _ := a.env("CLAUDE_PID"); strings.TrimSpace(pid) != "" {
		ctx, cancel := context.WithTimeout(ctx, 2*time.Second) // 훅 기한 안에서
		out, err := exec.CommandContext(ctx, "ps", "-o", "args=", "-p", strings.TrimSpace(pid)).Output()
		cancel()
		if err == nil {
			if m := modeFromArgs(string(out)); m != "" {
				return m
			}
		}
	}
	project, _ := a.env("CLAUDE_PROJECT_DIR")
	if strings.TrimSpace(project) == "" {
		project = p.CWD
	}
	return modeFromSettings(os.ReadFile, strings.TrimSpace(project), homeDir(a.env))
}

// inboxSkip 은 이 세션의 받는 곳을 적지 않을 까닭이다(적을 것이면 ""). 소켓도 함께 낸다.
func (a *App) inboxSkip() (socket, why string) {
	home := homeDir(a.env)
	if home == "" {
		return "", "no_home"
	}
	if st, err := os.Stat(filepath.Join(home, boardConfigDir)); err != nil || !st.IsDir() {
		return "", "no_board"
	}
	return coordinatorSkip(a.env, a.harness)
}

// coordinatorSkip 은 이 세션을 조정 세션(사람이 띄운 claude 세션 - 받는 소켓이 있다)으로 치지 않을 까닭이다(칠 것이면 ""). 소켓도
// 함께 낸다. 받는 곳 적기(inboxSkip)와 배너 첫 줄의 꼬리(조정 역할 · 서브 프로젝트 낡음)가 같이 쓴다. 판정은 judge.CoordinatorWhy
// 하나다 - 여기는 이 프로세스의 환경을 로컬 관측(CoordLocal)으로 옮기는 겉이다(서버의 받는 곳 문 · 사다리 후보와 같은 함수).
func coordinatorSkip(env func(string) (string, bool), harness string) (socket, why string) {
	attended := sessionAttended(env)
	sock, _ := env(EnvMessagingSocket)
	sock = strings.TrimSpace(sock)
	v := judge.CoordinatorWhy(judge.CoordinatorInput{
		Source: judge.CoordLocal, Harness: harness, Attended: &attended, HasSocket: sock != "",
	})
	if !v.OK() {
		return "", v.Why
	}
	return sock, ""
}

// launchObs 는 이 프로세스(훅을 쏜 Claude Code)의 로컬 관측이다: 띄운 자리(그 폴더의 저장소 뿌리 기준 상대 경로) · 사람이 연
// 세션인가. 세션 열기(SessionStart - 배너 갈래 계산에만)와 받는 곳 적기(SessionStart · UserPromptSubmit - 소켓과 함께 저장)가 같은
// 값을 싣는다. Observed 는 이 프로세스가 쟀다는 것이다(선언 claude): 그때 nil 칸은 관측 실패이고 받는 곳 적기가 그것을 명시적
// 「모른다」로 실어 서버가 NULL 로 적는다 - 생략(옛 훅)과 가르지 않으면 앞 프로세스의 값이 이 소켓에 붙는다(store.LaunchObs).
type launchObs struct {
	Observed bool
	Rel      *string
	Attended *bool
}

// launchGitBudget 은 띄운 자리 재기 한 번(세션 워크트리 · 띄운 폴더의 git 두 번)의 합계 상한이다(훅 예산 안 - user-prompt 4초 ·
// session-start 10초).
const launchGitBudget = 2 * time.Second

// launchGitWaitDelay 는 그 git 이 끝나거나 죽은 뒤 출력 파이프가 닫히기를 기다리는 상한이다(exec.Cmd.WaitDelay). git 래퍼의 자손이
// 파이프를 쥐고 있으면 Run 이 기한 뒤에도 안 돌아온다 - 이만큼만 더 기다리고 관측 실패로 친다.
const launchGitWaitDelay = 200 * time.Millisecond

// launchGitOutMax 는 그 git 출력 하나의 바이트 상한이다(두 줄 - 공통 디렉토리와 prefix). 넘으면 관측 실패다.
const launchGitOutMax = 4 << 10

// launchObservation 은 이 프로세스의 로컬 관측을 한 번 재어 둔다(훅 하나 안에서 세션 열기와 받는 곳 적기가 같은 값을 쓴다).
//
// ★ 선언 하네스가 claude 일 때만 잰다. codex 훅은 부모의 CLAUDE_PROJECT_DIR · ATTENDED=1 을 물려받으므로 재면 남의 관측이다 - 둘 다
// 생략이다. 미상도 생략이다(하네스는 환경으로 못 가른다).
// ★ 받는 곳을 옮길 때도 이 값이 함께 간다: 프롬프트를 다른 워크트리에서 치면 3중키가 다른 세션 행이 열리고 받는 곳이 그 행으로
// 옮는데, 이 관측을 소켓과 한 요청에 실어 같은 Tx 에서 덮는다(store.PutInbox). 다시 재는 것은 **같은 프로세스**의 환경이라 같은
// cc 의 다른 --resume 프로세스 · 다른 저장소의 값을 복사하지 않는다.
func (a *App) launchObservation(ctx context.Context) launchObs {
	if a.launch != nil {
		return *a.launch
	}
	var o launchObs
	if a.harness == model.HarnessClaude {
		attended := sessionAttended(a.env)
		o.Observed, o.Attended = true, &attended
		o.Rel = a.launchRel(ctx)
	}
	a.launch = &o
	return o
}

// launchRel 은 CLAUDE_PROJECT_DIR(이 Claude Code 를 띄운 폴더)의 띄운 자리를 잰다(measureLaunchRel - 세션 워크트리와 띄운 폴더를 같은
// git 실행기 launchGitOut 으로). 못 재면 nil 이고(관측 실패) 사유는 Debug 로만 남긴다 - 원문 경로는 로그에 싣지 않는다. 기한은
// launchGitBudget 이다(launchRelWithin).
func (a *App) launchRel(ctx context.Context) *string { return a.launchRelWithin(ctx, launchGitBudget) }

// launchRelWithin 은 launchRel 의 몸이다 - 기한 budget 만 인자다. 운영은 launchRel 하나로만 부르고, 시험은 기한이 아닌 것(환경)을 잴 때
// 기한을 길게 주어 같은 길을 탄다.
func (a *App) launchRelWithin(ctx context.Context, budget time.Duration) *string {
	dir, _ := a.env("CLAUDE_PROJECT_DIR")
	if strings.TrimSpace(dir) == "" || strings.TrimSpace(a.proj.Worktree) == "" {
		a.log.Debug("띄운 자리를 못 쟀다", "why", "no_launch_dir_or_session_worktree")
		return nil
	}
	ctx, cancel := context.WithTimeout(ctx, budget)
	defer cancel()
	rel, why := measureLaunchRel(ctx, launchGitOut, a.proj.Worktree, dir, filepath.EvalSymlinks)
	if why != "" {
		a.log.Debug("띄운 자리를 못 쟀다", "why", why)
	}
	return rel
}

// launchGitOut 은 띄운 자리 재기의 git 한 번이다: dir 에서 `git rev-parse --path-format=absolute --git-common-dir --show-prefix` 의
// 다듬지 않은 출력. 실패 · 상한 넘김이면 ok 가 거짓이다.
//
// ★ git 은 훅 환경의 저장소 지정(GIT_DIR · GIT_WORK_TREE · GIT_COMMON_DIR · 개체 자리 · 탐색 천장 등)을 지운 환경으로 부른다
// (gitreader.Env) - 물려받으면 dir 과 무관한 저장소를 잰다. 기한 뒤 파이프 대기는 launchGitWaitDelay 까지다.
func launchGitOut(ctx context.Context, dir string) (string, bool) {
	cmd := exec.CommandContext(ctx, "git", "rev-parse", "--path-format=absolute", "--git-common-dir", "--show-prefix")
	cmd.Dir = dir
	cmd.Env = gitreader.Env(os.Environ())
	cmd.WaitDelay = launchGitWaitDelay
	out := &capWriter{max: launchGitOutMax}
	cmd.Stdout, cmd.Stderr = out, io.Discard
	if err := cmd.Run(); err != nil || out.over {
		return "", false
	}
	return out.b.String(), true
}

// measureLaunchRel 은 세션 워크트리 sessionDir 와 띄운 폴더 launchDir 를 **같은 git 실행기 git 하나로** 재어 launchRelOf 로 맞댄다.
//
// ★ 두 쪽의 공통 디렉토리는 반드시 같은 실행기 · 같은 환경에서 온다. 세션 쪽을 세션 좌표(resolveProject - 훅 환경을 물려받는 git)
// 에서 꺼내 쓰면 훅 환경의 GIT_COMMON_DIR 이 세션 쪽에만 먹어, 같은 워크트리의 board/ 에서 띄워도 「확인된 다른 저장소」("")로
// 확정된다 - 서브 프로젝트 받는 곳이 프로젝트 받는 곳으로 잘못 분류된다. 실행기를 인자 하나로 받아 한쪽만 다른 환경을 쓸 길을 없앤다.
func measureLaunchRel(ctx context.Context, git func(context.Context, string) (string, bool), sessionDir, launchDir string,
	real func(string) (string, error)) (*string, string) {
	session, ok := git(ctx, sessionDir)
	if !ok {
		return nil, "git"
	}
	launched, ok := git(ctx, launchDir)
	if !ok {
		return nil, "git"
	}
	return launchRelOf(launched, session, real)
}

// launchGitLines 는 launchGitOut 출력 하나를 공통 디렉토리 줄과 prefix 줄로 가른다. 순수 함수다. 끝 줄바꿈 하나만 떼고 줄을
// TrimSpace 하지 않으며 경로를 Clean 하지 않는다. 끝 줄바꿈이 없거나 줄이 정확히 둘이 아니거나(이름의 개행) 공통 디렉토리가 비면
// ok 가 거짓이다.
func launchGitLines(out string) (common, prefix string, ok bool) {
	body, ok := strings.CutSuffix(out, "\n")
	if !ok {
		return "", "", false
	}
	lines := strings.Split(body, "\n")
	if len(lines) != 2 || lines[0] == "" {
		return "", "", false
	}
	return lines[0], lines[1], true
}

// launchRelOf 는 띄운 폴더 · 세션 워크트리에서 **같은 명령**(launchGitOut)으로 낸 두 출력 out · sessionOut 으로 띄운 자리를 낸다.
// 순수 함수다(실경로 풀기 real 은 시험이 바꾼다). 두 출력은 같은 규칙(launchGitLines)으로 가른다. 셋을 가른다:
//
// - 두 공통 디렉토리의 실경로가 **정확히** 같다(같은 저장소의 어느 워크트리든) → 띄운 쪽 prefix 에서 끝 `/` 하나를 뗀 값(뿌리면 "").
// - 둘 다 풀렸는데 다르다(확인된 다른 저장소) → ""(그 세션의 프로젝트에서는 뿌리, 트리 밖은 뿌리).
// - 출력 꼴이 어긋남 · 실경로를 못 풂 · 정규형 검사(judge.CanonicalLaunchRel)에 걸림 → nil(관측 실패, why 에 사유 코드).
//
// ★ 다듬지 않는다: 공백 · 개행이 든 이름이 다른 경로로 접히지 않게 git 이 낸 그대로 실경로를 풀어 맞댄다(끝 공백만 다른 두 git
// 디렉토리는 다른 저장소다).
func launchRelOf(out, sessionOut string, real func(string) (string, error)) (rel *string, why string) {
	launched, prefix, ok := launchGitLines(out)
	if !ok {
		return nil, "shape"
	}
	session, _, ok := launchGitLines(sessionOut)
	if !ok {
		return nil, "shape"
	}
	mine, err := real(launched)
	if err != nil {
		return nil, "realpath"
	}
	theirs, err := real(session)
	if err != nil {
		return nil, "realpath"
	}
	v := ""
	if mine == theirs && prefix != "" {
		if v, ok = strings.CutSuffix(prefix, "/"); !ok {
			return nil, "shape"
		}
	}
	if _, err := judge.CanonicalLaunchRel(v); err != nil {
		var le *judge.LaunchRelError
		if errors.As(err, &le) {
			return nil, le.Code
		}
		return nil, "canonical"
	}
	return &v, ""
}

// capWriter 는 바이트 상한을 넘으면 더 받지 않고 넘었다는 표지만 남기는 쓰기 자리다(바깥 프로세스 출력을 다 담은 뒤 자르지 않는다).
type capWriter struct {
	b    strings.Builder
	max  int
	over bool
}

func (w *capWriter) Write(p []byte) (int, error) {
	if w.b.Len()+len(p) > w.max {
		w.over = true
		return len(p), nil
	}
	w.b.Write(p)
	return len(p), nil
}

type inboxReq struct {
	Socket string `json:"socket"`
	Mode   string `json:"mode"`
	// LaunchObserved · LaunchRel · Attended 는 이 프로세스의 로컬 관측이다(launchObservation). LaunchObserved 가 참이면 빈 칸은 관측
	// 실패(서버가 NULL 로 적는다)다. 옛 서버는 모르는 칸을 버린다.
	LaunchObserved bool    `json:"launch_observed,omitempty"`
	LaunchRel      *string `json:"launch_rel,omitempty"`
	Attended       *bool   `json:"attended,omitempty"`
}

// 받는 곳 적기의 결과(tellInbox)다. 배너가 「조정 역할」과 「이 보드에서 지금 받음」을 가르는 데 쓴다.
const (
	inboxRegistered  = "registered"  // 원장에 적었다(서버가 받았다 - 수신 확인은 아니다)
	inboxNoBoard     = "no_board"    // 이 기계에 보드 설정 폴더(또는 홈)가 없어 적지 않았다
	inboxSkipped     = "skipped"     // 조정 세션이 아니거나 세션이 없어 적지 않았다
	inboxRefused     = "refused"     // 서버의 조정 세션 문이 거절했다(409 not_coordinator)
	inboxFailed      = "failed"      // 안 적힌 것이 확정인 실패(서버가 상태로 거절 · 옛 서버 · 보내기 전 미도달)
	inboxUnconfirmed = "unconfirmed" // 요청은 나갔는데 응답을 잃었다(전송 오류 · 시간 초과 - ErrOutcomeUnknown): 적혔을 수 있다
)

// tellInbox 는 그 카드의 받는 곳을 원장에 적고 결과를 낸다. 실패는 로그로만 남긴다(훅을 막지 않는다).
//
// ★ 아웃박스에 싣지 않는다(a.cli.Write 가 아니라 do). 서버가 닿지 않을 때 줄 세워 뒀다가 나중에 재생하면
// 그 사이 끝난 세션의 소켓이 되살아난다. 다음 프롬프트가 지금 값을 다시 적는 것이 맞다.
// ★ 이 프로세스의 로컬 관측(launchObservation)을 소켓과 함께 싣는다 - 받는 곳이 다른 세션 행으로 옮겨 가면 띄운 자리도 같이 간다.
func (a *App) tellInbox(ctx context.Context, sessionID string, mode func() string) string {
	sock, why := a.inboxSkip()
	switch {
	case why == "no_home" || why == "no_board":
		a.log.Debug("받는 곳을 적지 않는다", "why", why)
		return inboxNoBoard
	case why != "":
		a.log.Debug("받는 곳을 적지 않는다", "why", why)
		return inboxSkipped
	case sessionID == "":
		return inboxSkipped
	}
	obs := a.launchObservation(ctx)
	_, _, err := a.cli.do(ctx, http.MethodPut, "/api/v1/sessions/"+urlPath(sessionID)+"/inbox",
		inboxReq{Socket: sock, Mode: mode(), LaunchObserved: obs.Observed, LaunchRel: obs.Rel, Attended: obs.Attended},
		FreshKey(a.cli.Session))
	if err == nil {
		return inboxRegistered
	}
	var ae *APIError
	switch {
	case errors.Is(err, ErrOutcomeUnknown):
		// 결과 모름은 「못 함」이 아니다 - 서버가 이미 적었을 수 있다. 다시 보내지 않는다(다음 프롬프트가 지금 값을 다시 적는다).
		a.log.Warn("받는 곳 적기: 요청은 나갔는데 응답을 잃었다(적혔는지 모른다)", "error", err.Error())
		return inboxUnconfirmed
	case errors.As(err, &ae) && ae.Status == http.StatusConflict && ae.Code == service.CodeNotCoordinator:
		a.log.Info("받는 곳 적기: 서버가 조정 세션이 아니라고 거절했다", "status", ae.Status)
		return inboxRefused
	case errors.As(err, &ae) && (ae.Status == http.StatusNotFound || ae.Status == http.StatusMethodNotAllowed):
		// 옛 서버(018 이전)이거나 그 카드가 사라졌다. 프롬프트마다 경고를 쌓지 않는다.
		a.log.Debug("받는 곳 적기: 서버가 이 경로를 모른다", "status", ae.Status)
	default:
		a.log.Warn("받는 곳 적기 실패", "error", err.Error())
	}
	return inboxFailed
}

// coordinatorBannerTail 은 조정 세션 배너 첫 줄의 역할 꼬리다. 순수 함수다. 부르는 쪽이 이 프로세스가 조정 세션인지(coordinatorSkip) ·
// 응답이 캐시가 아닌지를 먼저 가린다. place 는 이번 세션 열기의 띄운 자리 갈래(서버가 낸 자리 - 역할이 아니다), told 는 받는 곳 적기의
// 결과다(tellInbox).
//
// ★ 「조정 역할」과 「이 보드에서 지금 받음」을 가른다: 보드 설정이 없는 기계에서 적기를 건너뛰어도 역할은 참이다. 받음은 서버가
// 받는 곳을 받았다는 것이지 수신 확인이 아니다.
// ★ 자리를 모르면(옛 서버 · 띄운 자리 관측 실패 · 갈래 재료를 못 읽음) 침묵한다 - 「모른다」를 「프로젝트 조정」으로 지어내지 않는다.
// ★ 서브 프로젝트 이름은 정의의 이름 꼴을 지난 것만 싣는다(배너는 세션이 읽는 글이다).
func coordinatorBannerTail(place *service.LaunchPlace, told string) string {
	if place == nil {
		return ""
	}
	role := "프로젝트 조정"
	if place.Subproject != "" {
		if !judge.ValidSubprojectName(place.Subproject) {
			return ""
		}
		role = "서브 프로젝트 " + place.Subproject + " 조정"
	}
	recv := "보드 알림 등록 못 함"
	switch told {
	case inboxRegistered:
		recv = "보드 알림 받음"
	case inboxUnconfirmed:
		recv = "보드 알림 등록 미확인"
	case inboxNoBoard:
		recv = "이 기계에 보드 없음"
	}
	return " · 이 세션: " + role + "(" + recv + ")"
}

// ── 로컬 받는 곳(fd agent 가 읽는다) ──
//
// 훅은 원장 PUT inbox(옛 Python 보드 몫 - 위)와 따로, 이 기기의 상태 폴더에 그 세션의 받는 곳을 적는다:
// <상태>/sessions/<서버 이름>/<cc>.json(agent_files.go). fd agent 가 그 파일로 시도의 세션을 소켓에 잇는다. 보드 설정 폴더 유무와 무관하고,
// 조정 세션(coordinatorSkip 을 지난 세션)만 적는다.
//
// ★ 차례(.tick)는 stdin 을 읽은 직후 · 네트워크 전에 받고(receiverTurn), 쓰기는 세션 좌표를 받은 뒤 다시 잠금을 잡고 한다(registerReceiver)
// - 네트워크가 느린 훅의 늦은 쓰기가 그 사이 같은 소켓에 등록한 새 세션을 덮지 않게 차례로 가른다(regApply).
// ★ 잠금을 못 잡으면 그 훅은 받는 곳을 안 고친다(잠금 없이 덮지 않는다 - 한 줄 기록). 훅은 fail-open 이다.

// receiverTurn 은 이 훅의 받는 곳 차례다. 적을 세션이 아니면(조정 세션 아님 · cc 꼴 · 서버 항목 없음 · 잠금 실패) 빈 값이다. dir 은
// 차례를 받은 받는 곳 폴더의 핸들이다(고치기도 그 폴더에 한다) - 훅이 끝날 때 close 한다.
type receiverTurn struct {
	dir        *privDir
	cc, socket string
	k          int64
}

func (t receiverTurn) close() { t.dir.close() }

func (a *App) receiverTurn(p HookPayload) receiverTurn {
	if !agentSupported {
		return receiverTurn{}
	}
	sock, why := coordinatorSkip(a.env, a.harness)
	cc := a.ccSessionID(p.SessionID)
	server := a.cli.Endpoint.Server
	if why != "" || !ccShape.MatchString(cc) || server == "" {
		return receiverTurn{}
	}
	dir, err := regFolder(agentRoot(a.env, homeDir(a.env)), server)
	if err != nil {
		a.log.Warn("받는 곳 폴더를 못 쓴다 - 이 훅은 받는 곳을 안 고친다", "error", err.Error())
		return receiverTurn{}
	}
	k, err := regTakeTick(dir)
	if err != nil {
		dir.close()
		a.log.Warn("받는 곳 차례를 못 받았다 - 이 훅은 받는 곳을 안 고친다", "error", err.Error())
		return receiverTurn{}
	}
	return receiverTurn{dir: dir, cc: cc, socket: sock, k: k}
}

// registerReceiver 는 차례 t 로 받는 곳을 고친다(event: regEventStart · regEventPrompt · regEventEnd). fdSession 은 원장 세션 id, mode 는
// 권한 모드를 한 번만 재는 자리다(끝 표지는 둘 다 안 쓴다). 소켓 객체를 못 재면 등록하지 않는다.
func (a *App) registerReceiver(ctx context.Context, t receiverTurn, event, fdSession string, mode func() string) {
	if t.k == 0 {
		return
	}
	reg := sessionReg{CC: t.cc}
	if event != regEventEnd {
		id, ok := sockIDAt(t.socket)
		if !ok || fdSession == "" {
			a.log.Debug("받는 곳을 등록하지 않는다", "why", "no_socket_or_session")
			return
		}
		obs := a.launchObservation(ctx)
		reg = sessionReg{CC: t.cc, FdSession: fdSession, Socket: t.socket, SockID: &id, Mode: mode(), Project: a.proj.ID,
			Worktree: a.proj.Worktree, LaunchObserved: obs.Observed, LaunchRel: obs.Rel, Attended: obs.Attended}
	}
	res, err := regApply(t.dir, event, t.k, reg, a.now())
	if err != nil {
		a.log.Warn("받는 곳을 못 고쳤다", "error", err.Error())
		return
	}
	a.log.Debug("받는 곳", "result", res, "tick", t.k)
}

// modeOnce 는 이 훅의 권한 모드를 한 번만 재는 자리다(원장 받는 곳과 로컬 받는 곳이 같은 값을 쓴다 - ps 를 두 번 돌리지 않는다).
func (a *App) modeOnce(ctx context.Context, p HookPayload) func() string {
	return sync.OnceValue(func() string { return a.inboxMode(ctx, p) })
}
