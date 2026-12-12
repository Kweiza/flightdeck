package main

import (
	"context"
	"encoding/json"
	"errors"
	"io"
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

// 세션이 받는 곳: 보드 알림의 배달 주소(board/README 「세션에 알림」).
//
// SessionStart · UserPromptSubmit 훅이 세션을 연 김에 그 세션의 cross-session messaging 소켓과 권한 모드를 **이 기기의 상태 폴더**에
// 적는다(아래 「로컬 받는 곳」). 서버 원장이 알림을 짓고 그 계정의 fd agent 가 시도를 받아 이 기록으로 세션 소켓에 잇는다. 0.103 까지는
// 원장에도 적었다(PUT /api/v1/sessions/{id}/inbox - 옛 Python 보드가 읽었다) - 0.104 에서 그 표와 경로를 걷었다.
//
// ★ CLAUDE_CODE_MESSAGING_TOKEN 은 읽지도 보내지도 않는다. 그 토큰은 「이 세션의 자식 프로세스」를 증명하는
//   값이고 macOS · Linux 에서는 연결에 없어도 되며, 자식이 아닌 보내는 쪽이 내밀어도 쓸모가 없다(실측 2.1.330).
// ★ 사람이 연 세션만 적는다. -p · SDK 작업자는 보드 알림을 받을 사람이 없다(attended).
// ★ Claude Code 하네스로 선언된 훅만 적는다. 소켓 환경 변수는 그 Claude Code 프로세스의 것인데 자식 프로세스에
//   그대로 물려간다: 조정 세션이 띄운 codex 의 훅이 부모 소켓(과 ATTENDED=1)을 보고 자기 카드의 받는 곳으로 적으면 알림이 부모
//   소켓에 codex 세션 id 를 싣고 간다. 미상(빈 값)도 적지 않는다: 하네스는 환경으로 못 가른다(app.go 의 harness).
// ★ 실패는 훅을 막지 않는다(hook.go 머리말).

// EnvMessagingSocket 은 Claude Code 가 훅 환경에 주는 그 세션의 inbox 소켓이다.
const EnvMessagingSocket = "CLAUDE_CODE_MESSAGING_SOCKET"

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

// coordinatorSkip 은 이 세션을 조정 세션(사람이 띄운 claude 세션 - 받는 소켓이 있다)으로 치지 않을 까닭이다(칠 것이면 ""). 소켓도
// 함께 낸다. 로컬 받는 곳 적기(receiverTurn)와 배너 첫 줄의 꼬리(조정 역할)가 같이 쓴다. 판정은 judge.CoordinatorWhy 하나다 - 여기는
// 이 프로세스의 관측을 로컬 관측(CoordLocal)으로 옮기는 겉이다(서버의 사다리 후보와 같은 함수). 사람이 연 세션인가는 사람 손 판정의
// 라우팅 값이다(a.routingAttended - 훅당 한 번 잰 값, 모름은 옛 규칙). claude 가 아닌 하네스는 재지 않는다(하네스 검사가 먼저 거절한다).
func (a *App) coordinatorSkip() (socket, why string) {
	var attended *bool
	if a.harness == model.HarnessClaude {
		v := a.routingAttended()
		attended = &v
	}
	sock, _ := a.env(EnvMessagingSocket)
	sock = strings.TrimSpace(sock)
	v := judge.CoordinatorWhy(judge.CoordinatorInput{
		Source: judge.CoordLocal, Harness: a.harness, Attended: attended, HasSocket: sock != "",
	})
	if !v.OK() {
		return "", v.Why
	}
	return sock, ""
}

// launchObs 는 이 프로세스(훅을 쏜 Claude Code)의 로컬 관측이다: 띄운 자리(그 폴더의 저장소 뿌리 기준 상대 경로) · 사람이 연
// 세션인가. 세션 열기(SessionStart - 배너 갈래 · 띄움 기록)와 로컬 받는 곳 적기(SessionStart · UserPromptSubmit - 소켓과 함께 저장,
// fd agent 가 기기 세션 관측으로 서버에 올린다)가 같은 값을 싣는다. Observed 는 이 프로세스가 쟀다는 것이다(선언 claude): 그때 nil 칸은
// 관측 실패이고 명시적 「모른다」로 적힌다 - 생략과 가르지 않으면 앞 프로세스의 값이 이 소켓에 붙는다.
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

// launchObservation 은 이 프로세스의 로컬 관측을 한 번 재어 둔다(훅 하나 안에서 세션 열기와 로컬 받는 곳 적기가 같은 값을 쓴다).
//
// ★ 선언 하네스가 claude 일 때만 잰다. codex 훅은 부모의 CLAUDE_PROJECT_DIR · ATTENDED=1 을 물려받으므로 재면 남의 관측이다 - 둘 다
// 생략이다. 미상도 생략이다(하네스는 환경으로 못 가른다).
// ★ 받는 곳을 옮길 때도 이 값이 함께 간다: 프롬프트를 다른 워크트리에서 치면 3중키가 다른 세션 행이 열리고 받는 곳이 그 행으로
// 옮는데, 이 관측을 소켓과 한 기록에 실어 같이 덮는다(registerReceiver). 다시 재는 것은 **같은 프로세스**의 환경이라 같은 cc 의 다른
// --resume 프로세스 · 다른 저장소의 값을 복사하지 않는다.
func (a *App) launchObservation(ctx context.Context) launchObs {
	if a.launch != nil {
		return *a.launch
	}
	var o launchObs
	if a.harness == model.HarnessClaude {
		// 사람 손 판정의 원장 값이다: 모름이면 nil - 세션 열기가 띄움 기록(MarkLaunched)을 건너뛰어 앞 값을 덮지 않는다.
		o.Observed, o.Attended = true, a.human().Verdict.Attended()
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

// coordinatorBannerTail 은 조정 세션 배너 첫 줄의 역할 꼬리다. 순수 함수다. 부르는 쪽이 이 프로세스가 조정 세션인지(coordinatorSkip) ·
// 응답이 캐시가 아닌지를 먼저 가린다. place 는 이번 세션 열기의 띄운 자리 갈래(서버가 낸 자리 - 역할이 아니다), recv 는 로컬 받는 곳
// 적기의 결과다(registerReceiver).
//
// ★ 「조정 역할」과 「알림 받는 곳」을 가른다: 받는 곳을 못 적어도 역할은 참이다. 등록됨은 이 기기의 fd agent 가 읽을 자리에 적었다는
// 것이지 울림 확인이 아니다(울림은 fd agent 가 돌아야 한다 - fd agent status).
// ★ 자리를 모르면(옛 서버 · 띄운 자리 관측 실패 · 갈래 재료를 못 읽음) 침묵한다 - 「모른다」를 「프로젝트 조정」으로 지어내지 않는다.
// ★ 서브 프로젝트 이름은 정의의 이름 꼴을 지난 것만 싣는다(배너는 세션이 읽는 글이다).
func coordinatorBannerTail(place *service.LaunchPlace, recv string) string {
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
	what := "보드 알림 받는 곳 등록 못 함"
	switch recv {
	case recvRegistered:
		what = "보드 알림 받는 곳 등록됨"
	case recvSkipped:
		what = "보드 알림 받는 곳 건너뜀"
	}
	return " · 이 세션: " + role + "(" + what + ")"
}

// ── 로컬 받는 곳(fd agent 가 읽는다) ──
//
// 훅은 이 기기의 상태 폴더에 그 세션의 받는 곳을 적는다: <상태>/sessions/<서버 이름>/<cc>.json(agent_files.go). fd agent 가 그 파일로
// 시도의 세션을 소켓에 잇는다. 조정 세션(coordinatorSkip 을 지난 세션)만 적는다.
//
// ★ 차례(.tick)는 stdin 을 읽은 직후 · 네트워크 전에 받고(receiverTurn), 쓰기는 세션 좌표를 받은 뒤 다시 잠금을 잡고 한다(registerReceiver)
// - 네트워크가 느린 훅의 늦은 쓰기가 그 사이 같은 소켓에 등록한 새 세션을 덮지 않게 차례로 가른다(regApply).
// ★ 잠금을 못 잡으면 그 훅은 받는 곳을 안 고친다(잠금 없이 덮지 않는다 - 한 줄 기록). 훅은 fail-open 이다.

// 로컬 받는 곳 적기의 결과(registerReceiver)다. 배너가 이 세션이 fd agent 의 울림을 받을 자리에 적혔는지를 말한다.
const (
	recvRegistered = "registered" // 이 세션의 받는 곳을 적었다(regWritten · regReplaced · 끝 표지 regEnded)
	recvSkipped    = "skipped"    // 적을 세션이 아니다(fd agent 를 못 도는 OS · 조정 세션 아님 · cc 꼴 · 서버 이름 없음 · 세션 좌표 없음) · 더 늦은 차례가 이미 적었다
	recvFailed     = "failed"     // 적으려 했는데 못 했다(폴더 · 차례 · 잠금 · 쓰기 실패, 소켓 객체를 못 잼, 같은 소켓의 산 등록을 못 밂)
)

// receiverTurn 은 이 훅의 받는 곳 차례다. 적을 세션이 아니면(조정 세션 아님 · cc 꼴 · 서버 항목 없음) 빈 값이고, 적을 세션인데 폴더 ·
// 차례를 못 받았으면 failed 만 참이다. dir 은 차례를 받은 받는 곳 폴더의 핸들이다(고치기도 그 폴더에 한다) - 훅이 끝날 때 close 한다.
type receiverTurn struct {
	dir        *privDir
	cc, socket string
	k          int64
	failed     bool
}

func (t receiverTurn) close() { t.dir.close() }

func (a *App) receiverTurn(p HookPayload) receiverTurn {
	if !agentSupported {
		return receiverTurn{}
	}
	sock, why := a.coordinatorSkip()
	cc := a.ccSessionID(p.SessionID)
	server := a.cli.Endpoint.Server
	if !ccShape.MatchString(cc) || server == "" {
		return receiverTurn{}
	}
	if why != "" {
		a.retireReceiver(why, cc, server)
		return receiverTurn{}
	}
	dir, err := regFolder(agentRoot(a.env, homeDir(a.env)), server)
	if err != nil {
		a.log.Warn("받는 곳 폴더를 못 쓴다 - 이 훅은 받는 곳을 안 고친다", "error", err.Error())
		return receiverTurn{failed: true}
	}
	k, err := regTakeTick(dir)
	if err != nil {
		dir.close()
		a.log.Warn("받는 곳 차례를 못 받았다 - 이 훅은 받는 곳을 안 고친다", "error", err.Error())
		return receiverTurn{failed: true}
	}
	return receiverTurn{dir: dir, cc: cc, socket: sock, k: k}
}

// retireReceiver 는 조정 세션이 아닌 훅(why)이 **자기** 산 받는 곳을 끝 표지로 내린다: 사람 손 판정이 확정된 아니오(끄는 손잡이 · -p ·
// 옛 규칙의 아니오)이고, 이 cc 의 산 등록이 이 프로세스의 받는 소켓(그 경로의 소켓 객체)에 묶여 있을 때만이다.
//
// ★ 등록은 fd agent 가 다시 판정하지 않고 서버 사다리 후보로 올린다(scanSessions) - 판정이 바뀐 세션(래퍼 세션을 등록한 뒤 끄는 손잡이를
// 켬)의 등록을 두면 소켓이 살아 있는 동안 옛 attended=참이 계속 올라간다. 그래서 다음 훅이 내린다.
// ★ 같은 cc 를 다른 프로세스가 쓸 수 있다(`claude -p -r <cc>` 는 그 대화 id 를 다시 쓴다). 그 프로세스의 아니오가 산 조정 세션의 등록을
// 지우지 않게, 등록의 소켓이 이 프로세스의 것일 때만 내린다.
// ★ 모름은 내리지 않는다 - 관측이 한 번 늦거나 실패했다고 산 조정 세션의 받는 곳을 지우지 않는다(원장의 모름 규율과 같다).
// ★ 등록이 없으면 폴더를 만들지도 차례를 받지도 않는다 - 조정 세션이 아닌 훅(-p 작업자)마다 파일을 남기지 않는다.
// ★ 차례를 받은 그 자리에서 내린다(서버 응답을 기다리지 않는다) - 끝 표지에는 원장 세션 좌표가 필요 없고, 서버가 느리면 등록이 남는다.
func (a *App) retireReceiver(why, cc, server string) {
	if why != judge.CoordUnattended || a.harness != model.HarnessClaude || a.human().Verdict.Verdict == judge.HumanUnknown {
		return
	}
	sock, _ := a.env(EnvMessagingSocket)
	sock = strings.TrimSpace(sock)
	if sock == "" || JudgeServerName(server) != nil {
		return
	}
	dir, err := openPrivDirExisting(agentRoot(a.env, homeDir(a.env)), sessionsDirName, server)
	if err != nil {
		return
	}
	defer dir.close()
	r, err := readReg(dir, cc)
	if err != nil || r.ended() {
		return
	}
	if id, ok := sockIDAt(sock); !ok || !sameSockID(r.SockID, &id) {
		return
	}
	k, err := regTakeTick(dir)
	if err == nil {
		_, err = regApply(dir, regEventEnd, k, sessionReg{CC: cc}, a.now())
	}
	if err != nil {
		a.log.Warn("판정이 바뀐 세션의 받는 곳을 못 내렸다", "error", err.Error())
		return
	}
	a.log.Debug("받는 곳을 내렸다(사람 손 판정이 아니오로 바뀜)", "tick", k, "via", a.human().Verdict.Via)
}

// registerReceiver 는 차례 t 로 받는 곳을 고치고 결과(recv…)를 낸다(event: regEventStart · regEventPrompt · regEventEnd). fdSession 은 원장
// 세션 id, mode 는 권한 모드를 한 번만 재는 자리다(끝 표지는 둘 다 안 쓴다). 소켓 객체를 못 재면 등록하지 않는다.
func (a *App) registerReceiver(ctx context.Context, t receiverTurn, event, fdSession string, mode func() string) string {
	switch {
	case t.failed:
		return recvFailed
	case t.k == 0:
		return recvSkipped
	}
	reg := sessionReg{CC: t.cc}
	if event != regEventEnd {
		if fdSession == "" {
			a.log.Debug("받는 곳을 등록하지 않는다", "why", "no_session")
			return recvSkipped
		}
		id, ok := sockIDAt(t.socket)
		if !ok {
			a.log.Debug("받는 곳을 등록하지 않는다", "why", "no_socket")
			return recvFailed
		}
		obs := a.launchObservation(ctx)
		// ★ 받는 곳의 attended 는 라우팅 값이다(띄움 관측의 원장 값이 아니다): 이 기록은 coordinatorSkip 을 지난 세션만 쓰고, fd agent 가
		// 그대로 서버 사다리 후보로 올린다(scanSessions 는 다시 판정하지 않는다). 모름을 nil 로 실으면 서버가 옛 등록 호환(legacy_row)으로
		// 읽어 판정이 로컬과 갈린다.
		attended := a.routingAttended()
		reg = sessionReg{CC: t.cc, FdSession: fdSession, Socket: t.socket, SockID: &id, Mode: mode(), Project: a.proj.ID,
			Worktree: a.proj.Worktree, LaunchObserved: obs.Observed, LaunchRel: obs.Rel, Attended: &attended}
	}
	res, err := regApply(t.dir, event, t.k, reg, a.now())
	if err != nil {
		a.log.Warn("받는 곳을 못 고쳤다", "error", err.Error())
		return recvFailed
	}
	a.log.Debug("받는 곳", "result", res, "tick", t.k)
	return recvOf(res)
}

// recvOf 는 regApply 의 결과를 배너의 셋으로 접는다. 순수 함수다.
func recvOf(res string) string {
	switch res {
	case regWritten, regReplaced, regEnded:
		return recvRegistered
	case regLate:
		return recvSkipped
	}
	return recvFailed // regYield - 같은 소켓의 산 등록을 못 밀었다(이 세션은 그 소켓의 받는 곳이 아니다)
}

// modeOnce 는 이 훅의 권한 모드를 한 번만 잰다(재지 않을 훅에서는 ps 를 안 돌린다).
func (a *App) modeOnce(ctx context.Context, p HookPayload) func() string {
	return sync.OnceValue(func() string { return a.inboxMode(ctx, p) })
}
