package gitreader

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"runtime"
	"strings"

	"github.com/kweiza/flightdeck/internal/model"
)

// 기기 관측용 제한 실행 정책 - 서버가 마운트한 저장소가 아니라 **사람의 기기**에서 그 사람의 저장소를 자동으로(훅 · 요청 전) 읽을 때의 규율이다.
//
// ★ 서버의 마운트 리더와 무엇이 다른가. 기기의 git 자식은 그 사람의 셸 환경을 물려받는다 - 서비스 토큰(FD_TOKEN) · 클라우드 자격 ·
// 바깥 GIT_* 가 그 안에 있다. 그리고 저장소 설정이 정한 외부 도우미(fsmonitor 훅 · 외부 diff · textconv)는 git 이 띄우는 **임의 프로그램**
// 이라, 읽기만 하려던 관측이 그 프로그램을 그 환경으로 돌리게 된다. 그래서 정책 Reader 는 모든 실행에:
//
//   - 환경을 허용 목록으로 짓는다(deviceEnv). 이름이 목록에 있는 것만 넘기고, GIT_* 는 하나도 안 넘긴 뒤 우리 값만 건다.
//   - 인자 앞에 `-c core.fsmonitor=false -c core.hooksPath=/dev/null -c core.untrackedCache=false -c diff.autoRefreshIndex=false` 를,
//     diff 류에는 `--no-ext-diff --no-textconv` 를 붙인다(devicePolicyArgs). 읽기가 index 를 다시 쓰지 않게 하는 것은 둘이다: status 는
//     GIT_OPTIONAL_LOCKS=0 을 듣지만, 작업 트리와 견주는 `git diff`(UncommittedDelta)는 그 변수를 안 듣고 stat 만 바뀐 파일을 보면
//     index 를 잠가 다시 쓴다(diff.autoRefreshIndex) - 그 잠금이 사람의 `git add` 를 index.lock 으로 실패시킨다. 끄면 그 diff 는 stat 만
//     바뀐 파일을 내용으로 견주고(같으면 numstat 에 안 나온다) index 를 안 쓴다.
//   - 상한이 없던 흐름에도 상한을 건다(stdout deviceStdoutMax · stderr stderrMax) - 읽는 도중 자르고 넘치면 출력을 하나도 안 낸다.
//   - 로그에 명령 이름 · 종료 코드 · 사유 코드만 남긴다(redactHandler). stderr 발췌 · 경로 · 인자는 로그로도 오류 문구로도 안 나간다.
//
// 이 모든 것은 exec 한 자리에서 걸린다 - 메서드마다 흩으면 새 메서드 하나가 정책 밖으로 샌다.

// deviceStdoutMax 는 정책 Reader 에서 상한을 정하지 않은 실행의 stdout 상한이다(시험이 낮춘다).
var deviceStdoutMax int64 = 16 << 20

// deviceEnvAllow 는 정책 Reader 가 git 자식에게 넘기는 부모 환경 이름이다(LC_* 는 접두로). 그 밖은 하나도 안 넘긴다.
var deviceEnvAllow = []string{"PATH", "HOME", "USER", "LOGNAME", "LANG", "TMPDIR", "TZ", "SYSTEMROOT", "XDG_CONFIG_HOME"}

// deviceForcedEnv 는 정책 Reader 가 반드시 거는 값이다: 마운트 리더와 같은 것(forcedGitEnv - 프롬프트 · optional lock · 바꿈 개체 ·
// 원격 가져오기 끄기)에 시스템 설정을 안 읽기를 더한다.
var deviceForcedEnv = append(append([]string(nil), forcedGitEnv...), "GIT_CONFIG_NOSYSTEM=1")

// deviceConfigArgs 는 정책 Reader 가 모든 실행의 하위 명령 앞에 다는 설정이다.
var deviceConfigArgs = []string{"-c", "core.fsmonitor=false", "-c", "core.hooksPath=/dev/null", "-c", "core.untrackedCache=false",
	"-c", "diff.autoRefreshIndex=false"}

// diffFamily 는 외부 diff · textconv 를 부를 수 있는 하위 명령이다. 이것들에 `--no-ext-diff --no-textconv` 를 단다.
var diffFamily = map[string]bool{"diff": true, "diff-tree": true, "diff-index": true, "diff-files": true, "show": true, "log": true}

// deviceLogKeys 는 정책 Reader 의 로그가 남기는 속성 이름이다. 모두 우리 상수 · 사유 코드 · 숫자다 - 그 밖(경로 · ref · 오류 문구)은 뺀다.
var deviceLogKeys = map[string]bool{"component": true, "cmd": true, "exit_code": true, "reason": true, "code": true, "dropped": true, "count": true}

// WithDevicePolicy 는 이 Reader 의 모든 git 실행에 기기 관측용 제한 정책을 건다(이 파일 머리말).
func WithDevicePolicy() Option {
	return func(r *Reader) { r.device = true }
}

// deviceEnv 는 부모 환경에서 허용 목록의 이름만 남기고 deviceForcedEnv 를 건 환경이다. 순수 함수다.
func deviceEnv(parent []string) []string {
	allow := make(map[string]bool, len(deviceEnvAllow))
	for _, k := range deviceEnvAllow {
		allow[k] = true
	}
	out := make([]string, 0, len(deviceEnvAllow)+len(deviceForcedEnv))
	for _, kv := range parent {
		name, _, ok := strings.Cut(kv, "=")
		if !ok {
			continue
		}
		if runtime.GOOS == "windows" {
			name = strings.ToUpper(name) // 윈도우의 환경 이름은 대소문자를 안 가린다(Path)
		}
		if allow[name] || strings.HasPrefix(name, "LC_") {
			out = append(out, kv)
		}
	}
	return append(out, deviceForcedEnv...)
}

// devicePolicyArgs 는 하위 명령 인자 args 앞에 deviceConfigArgs 를 달고, 하위 명령이 diff 류면 그 바로 뒤에 `--no-ext-diff
// --no-textconv` 를 단 사본이다. args 앞의 `-c 값` 짝은 하위 명령으로 안 센다. 순수 함수다.
func devicePolicyArgs(args []string) []string {
	out := append(make([]string, 0, len(deviceConfigArgs)+len(args)+2), deviceConfigArgs...)
	i := subcommandIndex(args)
	if i < len(args) && diffFamily[args[i]] {
		out = append(out, args[:i+1]...)
		out = append(out, "--no-ext-diff", "--no-textconv")
		return append(out, args[i+1:]...)
	}
	return append(out, args...)
}

// subcommandIndex 는 args 에서 하위 명령의 자리다(앞의 `-C 값` · `-c 값` 짝을 건너뛴다). 없으면 len(args) 다.
func subcommandIndex(args []string) int {
	i := 0
	for i+1 < len(args) && (args[i] == "-c" || args[i] == "-C") {
		i += 2
	}
	return i
}

// subcommandOf 는 args 의 하위 명령 이름이다(로그 · 가린 오류 문구용 - 우리 상수다). 없으면 "-" 다.
func subcommandOf(args []string) string {
	if i := subcommandIndex(args); i < len(args) {
		return args[i]
	}
	return "-"
}

// withDeviceDefaults 는 상한이 0 인(다 읽는) 흐름에 정책 상한을 건 사본이다.
func (l limits) withDeviceDefaults() limits {
	if l.stdout == 0 {
		l.stdout = deviceStdoutMax
	}
	if l.stderr == 0 {
		l.stderr = stderrMax
	}
	return l
}

// ReasonCode 는 이 패키지의 실패를 로그 · 계측에 실어도 되는 사유 코드 하나로 접는다(원문 · 경로를 나르지 않는다). nil 이면 "" 다.
//
//   - 나무 사실 실패(*model.TreeError)는 그 코드다.
//   - stdout 넘침 output_too_large · stderr 넘침 stderr_too_large · 커밋된 파일 상한 too_large · 경로 없음 not_in_ref.
//   - 기한 timeout · 취소 canceled.
//   - 종료 코드로 끝난 git exit_status(코드는 CommandError.ExitCode 로 따로) · 못 띄움 · 시그널 spawn_failed.
//   - 그 밖(인자 검사 등) invalid_input 이 아니면 failed.
func ReasonCode(err error) string {
	var te *model.TreeError
	var ce *CommandError
	switch {
	case err == nil:
		return ""
	case errors.As(err, &te):
		return te.Code
	case errors.Is(err, ErrStdoutOverflow):
		return "output_too_large"
	case errors.Is(err, ErrStderrOverflow):
		return "stderr_too_large"
	case errors.Is(err, ErrFileTooLarge):
		return "too_large"
	case errors.Is(err, ErrFileNotInRef):
		return "not_in_ref"
	case errors.Is(err, context.DeadlineExceeded):
		return "timeout"
	case errors.Is(err, context.Canceled):
		return "canceled"
	case errors.As(err, &ce) && ce.ExitCode >= 0 && ce.Err == nil:
		return "exit_status"
	case errors.As(err, &ce):
		return "spawn_failed"
	}
	return "failed"
}

// redactHandler 는 정책 Reader 의 로그에서 deviceLogKeys 밖의 속성을 빼는 slog 처리기다. 메시지는 우리 상수라 그대로 둔다.
//
// ★ 왜 메서드의 로그 호출을 고치지 않고 처리기로 거르나. 메서드들은 마운트 리더(서버)에서 경로 · stderr 원문을 진단으로 남겨야 한다.
// 기기에서는 같은 호출이 사람의 경로와 git 이 되비친 내용(설정 값 · 파일 이름)을 로그 파일로 옮긴다. 거르는 자리를 하나로 두어야 새 메서드도
// 저절로 따른다.
type redactHandler struct{ inner slog.Handler }

func (h redactHandler) Enabled(ctx context.Context, l slog.Level) bool {
	return h.inner.Enabled(ctx, l)
}

func (h redactHandler) Handle(ctx context.Context, rec slog.Record) error {
	out := slog.NewRecord(rec.Time, rec.Level, rec.Message, rec.PC)
	rec.Attrs(func(a slog.Attr) bool {
		if deviceLogKeys[a.Key] {
			out.AddAttrs(a)
		}
		return true
	})
	return h.inner.Handle(ctx, out)
}

func (h redactHandler) WithAttrs(as []slog.Attr) slog.Handler {
	kept := make([]slog.Attr, 0, len(as))
	for _, a := range as {
		if deviceLogKeys[a.Key] {
			kept = append(kept, a)
		}
	}
	return redactHandler{inner: h.inner.WithAttrs(kept)}
}

func (h redactHandler) WithGroup(name string) slog.Handler {
	return redactHandler{inner: h.inner.WithGroup(name)}
}

// logDeviceFailure 는 정책 Reader 의 git 실패 한 번을 명령 이름 · 종료 코드 · 사유 코드로만 남긴다. 종료 코드 1 은 여러 명령의 「아니다」
// 답(merge-base --is-ancestor · check-ignore · config --get · rev-parse --verify --quiet)이라 Debug 다.
func (r *Reader) logDeviceFailure(ctx context.Context, ce *CommandError) {
	lvl := slog.LevelWarn
	if ce.ExitCode == 1 && ce.Err == nil {
		lvl = slog.LevelDebug
	}
	r.log.Log(ctx, lvl, "git 실행 실패", "cmd", subcommandOf(ce.Args), "exit_code", ce.ExitCode, "reason", ReasonCode(ce))
}

// WorktreeInRepo 는 워크트리 worktree 가 공통 디렉토리 commonDir 의 저장소에 딸렸는가다. git 을 부르지 않고 파일만 읽는다:
//
//   - `<worktree>/.git` 이 디렉토리면(주 워크트리) 그 실경로가 commonDir 의 실경로와 같아야 한다.
//   - 일반 파일(gitfile)이면 `gitdir: <자리>` 를 풀어(상대면 worktree 기준) 그 자리가 `<commonDir>/worktrees/<이름>` 이고, 그 자리의
//     `commondir` 을 풀어(상대면 그 자리 기준) commonDir 과 같아야 한다.
//   - 심볼릭 링크 · 그 밖의 종류 · 없음은 거짓이다(따라가지 않는다).
//
// ★ 왜 git 에 안 묻나. `worktree list` 가 낸 경로라도 그 자리의 `.git` 이 지금 다른 저장소를 가리킬 수 있다(지우고 같은 이름으로 다른
// 저장소를 클론). 그 워크트리에서 status 를 부르면 남의 저장소 미커밋 경로가 이 저장소의 관측으로 실린다. 부르기 전에 소속을 잰다.
// 파일을 못 읽은 실패(권한 · 상한)는 오류다 - 「딸리지 않았다」로 접지 않는다.
func WorktreeInRepo(worktree, commonDir string) (bool, error) {
	want, err := realUnder("", commonDir)
	if err != nil {
		return false, fmt.Errorf("공통 디렉토리를 못 푼다: %w", err)
	}
	dotgit := filepath.Join(worktree, ".git")
	fi, err := os.Lstat(dotgit)
	switch {
	case errors.Is(err, fs.ErrNotExist):
		return false, nil
	case err != nil:
		return false, fmt.Errorf("워크트리의 .git 을 못 잰다: %w", err)
	case fi.IsDir():
		got, err := realUnder("", dotgit)
		if err != nil {
			return false, fmt.Errorf("워크트리의 .git 을 못 푼다: %w", err)
		}
		return got == want, nil
	case !fi.Mode().IsRegular():
		return false, nil
	}
	gitdir, ok, err := readPointer(dotgit, "gitdir: ")
	if err != nil || !ok {
		return false, err
	}
	gd, err := realUnder(worktree, gitdir)
	if errors.Is(err, fs.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("gitdir 을 못 푼다: %w", err)
	}
	if filepath.Dir(gd) != filepath.Join(want, "worktrees") {
		return false, nil
	}
	common, ok, err := readPointer(filepath.Join(gd, "commondir"), "")
	if err != nil || !ok {
		return false, err
	}
	got, err := realUnder(gd, common)
	if errors.Is(err, fs.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("commondir 을 못 푼다: %w", err)
	}
	return got == want, nil
}

// pointerMaxBytes 는 gitfile · commondir 한 파일의 상한이다(경로 한 줄).
const pointerMaxBytes = 4 << 10

// readPointer 는 경로 한 줄을 담은 git 파일(gitfile · commondir)을 읽어 머리 prefix 를 뗀 값을 낸다. 없거나 머리가 다르거나 비면
// ok=false 다. 일반 파일만 상한까지 읽는다(readRegularFile).
func readPointer(p, prefix string) (string, bool, error) {
	b, err := readRegularFile(p, pointerMaxBytes, "git 경로 파일")
	if err != nil || b == nil {
		return "", false, err
	}
	line, _, _ := strings.Cut(string(b), "\n")
	line = strings.TrimSuffix(line, "\r")
	v, ok := strings.CutPrefix(line, prefix)
	if !ok || strings.TrimSpace(v) == "" {
		return "", false, nil
	}
	return v, true, nil
}
