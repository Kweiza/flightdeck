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
// 바깥 GIT_* 가 그 안에 있다. 그리고 저장소 설정이 정한 외부 도우미(fsmonitor 훅 · 외부 diff · textconv · filter 드라이버 · 서명 검증
// 프로그램)는 git 이 띄우는 **임의 프로그램**이라, 읽기만 하려던 관측이 그 프로그램을 그 환경으로 돌리게 된다. 그래서 정책 Reader 는
// 모든 실행에:
//
//   - 환경을 허용 목록으로 짓는다(deviceEnv). 이름이 목록에 있는 것만 넘기고, GIT_* 는 하나도 안 넘긴 뒤 우리 값만 건다.
//   - 인자 앞에 deviceConfigArgs(fsmonitor · 훅 · untracked 캐시 · index 새로 쓰기 · 서명 보이기 끄기)를, 하위 명령마다
//     deviceSubcommandArgs 를 바로 뒤에 붙인다(devicePolicyArgs). 읽기가 index 를 다시 쓰지 않게 하는 것은 둘이다: status 는
//     GIT_OPTIONAL_LOCKS=0 을 듣지만, 작업 트리와 견주는 `git diff`(UncommittedDelta)는 그 변수를 안 듣고 stat 만 바뀐 파일을 보면
//     index 를 잠가 다시 쓴다(diff.autoRefreshIndex) - 그 잠금이 사람의 `git add` 를 index.lock 으로 실패시킨다. 끄면 그 diff 는 stat 만
//     바뀐 파일을 내용으로 견주고(같으면 numstat 에 안 나온다) index 를 안 쓴다.
//   - log.showSignature 를 끈다 - 켜져 있으면 `log` 가 서명된 커밋마다 gpg.program(ssh 서명이면 gpg.ssh.program)을 띄우고 그 출력이
//     우리 꼴(Ref · RemoteTip)을 깬다.
//   - 워크트리를 읽는 status · diff 에는 `--ignore-submodules=dirty` 를 단다 - 서브모듈의 「더러움」을 재려고 git 은 서브모듈 안에서 git
//     을 또 띄우고, 그 자식은 **서브모듈의 설정**(filter 드라이버 등)을 읽는다. 우리 관문(아래)은 그 설정을 못 본다. 서브모듈이 가리키는
//     커밋이 바뀐 것은 그대로 나온다(자식 없이 ref 만 읽는다). 서브모듈 워크트리 안의 미커밋은 그 서브모듈 저장소의 관측 몫이다.
//   - filter 드라이버(clean · process)가 하나라도 설정된 워크트리는 미커밋 축(UncommittedPaths · UncommittedDelta)을 **읽지 않고**
//     ErrFilterDriver(filter_driver)다(refuseFilterDrivers). 드라이버는 stat 만 바뀐 파일을 견줄 때마다 뜬다. 드라이버를 끄고 읽으면
//     LFS · git-crypt 파일이 「바뀜」으로 잘못 나온다 - 틀린 축을 정상으로 보내지 않고 미확인으로 둔다.
//   - 상한이 없던 흐름에도 상한을 건다. stdout(deviceStdoutMax)은 읽는 도중 자르고 넘치면 출력을 하나도 안 내는 **닫힌 실패**다.
//     stderr(stderrMax)는 상한까지만 담고 나머지는 읽어 버린다 - 넘침이 실패가 아니다(capWriter.drop). stderr 는 결과가 아니고, 파일마다
//     경고를 내는 설정(core.autocrlf)의 큰 저장소에서 축이 영구 실패하지 않게 한다. 잘려도 비지 않으니 「경고가 있으면 불완전」으로 읽는
//     자리(RenamedPaths)의 판정은 그대로다.
//   - 미추적 디렉토리를 디렉토리 하나가 아니라 그 안의 파일로 낸다(status `--untracked-files=all` - 저장소 설정
//     status.showUntrackedFiles=no 가 목록을 조용히 비우지 못하게도 한다). 마운트 리더의 status 계약(`새 폴더/`)은 그대로다.
//   - 로그에 명령 이름 · 종료 코드 · 사유 코드만 남긴다(redactHandler). git 실패(CommandError)의 오류 문구도 명령 이름 · 종료 코드 ·
//     사유 코드뿐이다. ★ 그 밖의 오류 문구(FileAt 의 `ref:경로`, 나무 사실 실패의 감싼 문구, 경계 검사의 실경로)는 경로를 싣는다 - 부르는
//     쪽은 오류 문구를 밖(서버 · 로그 파일)으로 내지 말고 ReasonCode 만 쓴다.
//
// 이 모든 것은 exec 한 자리에서 걸린다 - 메서드마다 흩으면 새 메서드 하나가 정책 밖으로 샌다. 예외는 filter 관문 하나다: 그것은 「이
// 워크트리를 읽어도 되나」를 git 을 한 번 더 불러 묻는 판정이라 워크트리를 읽는 메서드 앞에 선다.

// deviceStdoutMax 는 정책 Reader 에서 상한을 정하지 않은 실행의 stdout 상한이다(시험이 낮춘다).
var deviceStdoutMax int64 = 16 << 20

// deviceEnvAllow 는 정책 Reader 가 git 자식에게 넘기는 부모 환경 이름이다(LC_* 는 접두로). 그 밖은 하나도 안 넘긴다.
// 윈도우의 USERPROFILE · HOMEDRIVE · HOMEPATH 는 Git for Windows 가 HOME 이 없을 때 전역 설정(safe.directory 포함)을 찾는 자리다 - 빼면
// 전역 설정을 못 읽어 dubious ownership 거절이 난다.
var deviceEnvAllow = []string{"PATH", "HOME", "USER", "LOGNAME", "LANG", "TMPDIR", "TZ", "SYSTEMROOT", "XDG_CONFIG_HOME",
	"USERPROFILE", "HOMEDRIVE", "HOMEPATH"}

// deviceForcedEnv 는 정책 Reader 가 반드시 거는 값이다: 마운트 리더와 같은 것(forcedGitEnv - 프롬프트 · optional lock · 바꿈 개체 ·
// 원격 가져오기 끄기)에 시스템 설정을 안 읽기를 더한다.
var deviceForcedEnv = append(append([]string(nil), forcedGitEnv...), "GIT_CONFIG_NOSYSTEM=1")

// deviceConfigArgs 는 정책 Reader 가 모든 실행의 하위 명령 앞에 다는 설정이다.
var deviceConfigArgs = []string{"-c", "core.fsmonitor=false", "-c", "core.hooksPath=/dev/null", "-c", "core.untrackedCache=false",
	"-c", "diff.autoRefreshIndex=false", "-c", "log.showSignature=false"}

// deviceSubcommandArgs 는 정책 Reader 가 하위 명령 이름 바로 뒤에 다는 인자다(뒤에 오는 부르는 쪽 인자가 이긴다):
//
//   - 외부 diff · textconv 를 부를 수 있는 diff 류: `--no-ext-diff --no-textconv`.
//   - 그 가운데 워크트리와 견줄 수 있는 것(diff · diff-index · diff-files)과 status: `--ignore-submodules=dirty`(머리말 - 서브모듈 안에서
//     git 을 또 띄우지 않는다).
//   - status: `--untracked-files=all`(미추적 디렉토리를 파일로).
var deviceSubcommandArgs = map[string][]string{
	"diff":       {"--no-ext-diff", "--no-textconv", "--ignore-submodules=dirty"},
	"diff-index": {"--no-ext-diff", "--no-textconv", "--ignore-submodules=dirty"},
	"diff-files": {"--no-ext-diff", "--no-textconv", "--ignore-submodules=dirty"},
	"diff-tree":  {"--no-ext-diff", "--no-textconv"},
	"show":       {"--no-ext-diff", "--no-textconv"},
	"log":        {"--no-ext-diff", "--no-textconv"},
	"status":     {"--untracked-files=all", "--ignore-submodules=dirty"},
}

// deviceLogKeys 는 정책 Reader 의 로그가 남기는 속성 이름이다. 모두 우리 상수 · 사유 코드 · 숫자다 - 그 밖(경로 · ref · 오류 문구)은 뺀다.
var deviceLogKeys = map[string]bool{"component": true, "cmd": true, "exit_code": true, "reason": true, "code": true, "dropped": true, "count": true}

// ErrFilterDriver 는 정책 Reader 가 filter 드라이버(clean · process)가 설정된 워크트리의 미커밋 축을 읽지 않았다는 표식이다(errors.Is,
// 사유 코드 filter_driver). 읽기 실패가 아니라 「이 기기에서는 프로그램을 안 띄우고는 못 잰다」다 - 부르는 쪽은 그 축을 미확인으로 둔다.
var ErrFilterDriver = errors.New("filter 드라이버가 설정된 워크트리라 미커밋 축을 읽지 않았다")

// filterDriverPattern 은 filter 드라이버의 clean · process 열쇠만 맞추는 `config --get-regexp` 패턴이다. smudge 는 맞추지 않는다 - 읽기
// (status · diff)는 꺼내기를 안 해서 smudge 를 안 띄운다.
const filterDriverPattern = `^filter\..+\.(clean|process)$`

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

// devicePolicyArgs 는 하위 명령 인자 args 앞에 deviceConfigArgs 를 달고, 하위 명령 바로 뒤에 deviceSubcommandArgs 를 단 사본이다. args
// 앞의 전역 옵션(subcommandIndex)은 하위 명령으로 안 센다. 순수 함수다.
func devicePolicyArgs(args []string) []string {
	out := append(make([]string, 0, len(deviceConfigArgs)+len(args)+3), deviceConfigArgs...)
	i := subcommandIndex(args)
	if i < len(args) {
		if extra := deviceSubcommandArgs[args[i]]; len(extra) > 0 {
			out = append(out, args[:i+1]...)
			out = append(out, extra...)
			return append(out, args[i+1:]...)
		}
	}
	return append(out, args...)
}

// globalOptsWithValue 는 값을 다음 인자로 받는 git 전역 옵션이다(`--git-dir x`). `--git-dir=x` 꼴은 한 인자다.
var globalOptsWithValue = map[string]bool{"-c": true, "-C": true, "--git-dir": true, "--work-tree": true, "--namespace": true,
	"--config-env": true, "--super-prefix": true, "--attr-source": true}

// subcommandIndex 는 args 에서 하위 명령의 자리다. 앞의 전역 옵션(`-` 로 시작하는 인자 - `--literal-pathspecs` · `--no-pager` 같은 것)을
// 모두 건너뛰고, 값을 따로 받는 것(globalOptsWithValue)은 그 값도 건너뛴다. 없으면 len(args) 다.
//
// ★ `-c` · `-C` 만 건너뛰면 `--literal-pathspecs diff …` 에서 하위 명령을 못 찾아 그 diff 에 정책 인자가 안 붙는다 - 새 메서드 하나가
// 외부 diff 를 띄운다.
func subcommandIndex(args []string) int {
	i := 0
	for i < len(args) && strings.HasPrefix(args[i], "-") {
		if globalOptsWithValue[args[i]] {
			i++
		}
		i++
	}
	return min(i, len(args))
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
//   - stdout 넘침 output_too_large · stderr 넘침 stderr_too_large(정책 Reader 에서는 안 난다 - 버린다) · 커밋된 파일 상한 too_large ·
//     경로 없음 not_in_ref · filter 드라이버가 있어 안 읽음 filter_driver.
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
	case errors.Is(err, ErrFilterDriver):
		return "filter_driver"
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

// refuseFilterDrivers 는 정책 Reader 가 워크트리 worktree(비면 저장소 경로)를 읽어도 되나다: 그 자리에서 실효인 filter 드라이버(clean ·
// process 열쇠의 **마지막** 값이 비지 않은 것 - git 의 단일 값 규칙, 빈 값은 그 드라이버를 끈다)가 하나라도 있으면 ErrFilterDriver 다.
// 정책 없는 Reader(마운트 리더)는 nil 이다(동작 그대로).
//
//   - 그 워크트리 자리에서 묻는다 - 워크트리별 설정(extensions.worktreeConfig)이 다를 수 있다. 설정 층은 status 가 읽는 층과 같다(같은
//     환경 - 전역 · 저장소 · 워크트리, 시스템은 GIT_CONFIG_NOSYSTEM 으로 둘 다 안 읽는다). include · includeIf 도 git 이 같이 푼다.
//   - .gitattributes 가 그 드라이버를 쓰는지는 안 본다 - 속성은 디렉토리마다 · info/attributes · core.attributesFile 에 흩어져 있어 다 재려면
//     파일 수만큼 일이 든다. 드라이버가 있으면 쓰일 수 있다고 보고 안 읽는다(전역 git-lfs 설치도 그렇다 - 그 기기의 미커밋 축은 미확인).
//   - `git config` 는 프로그램을 안 띄운다. 이 물음이 실패하면 그 오류다(「드라이버 없음」으로 접지 않는다).
func (r *Reader) refuseFilterDrivers(ctx context.Context, worktree string) error {
	if !r.device {
		return nil
	}
	out, _, err := r.exec(ctx, worktree, limits{stdout: smallStdoutMax, stderr: stderrMax}, "config", "-z", "--get-regexp", filterDriverPattern)
	var ce *CommandError
	switch {
	case errors.As(err, &ce) && ce.ExitCode == 1 && ce.Err == nil:
		return nil // 맞는 열쇠가 없다
	case err != nil:
		return fmt.Errorf("filter 드라이버 설정을 못 읽었다: %w", err)
	}
	if n := activeFilterDrivers(out); n > 0 {
		r.log.InfoContext(ctx, "filter 드라이버가 설정된 워크트리 - 미커밋 축을 읽지 않는다", "reason", "filter_driver", "count", n)
		return ErrFilterDriver
	}
	return nil
}

// activeFilterDrivers 는 `config -z --get-regexp` 출력(열쇠\n값\0 …)에서 실효인 filter 드라이버 열쇠의 수다: 열쇠마다 마지막 값이 공백뿐이
// 아니면 실효다. 값 없는 열쇠(`열쇠\0` - 불리언 꼴)는 git 이 명령으로 쓰지 못하는 값이라 실효로 안 센다. 순수 함수다.
func activeFilterDrivers(out []byte) int {
	last := map[string]string{}
	for _, rec := range strings.Split(string(out), "\x00") {
		if rec == "" {
			continue
		}
		key, val, _ := strings.Cut(rec, "\n")
		last[key] = val
	}
	n := 0
	for _, v := range last {
		if strings.TrimSpace(v) != "" {
			n++
		}
	}
	return n
}

// WorktreeInRepo 는 워크트리 worktree 가 공통 디렉토리 commonDir 의 저장소에 딸렸는가다. git 을 부르지 않고 파일만 읽는다:
//
//   - `<worktree>/.git` 이 디렉토리면(주 워크트리) 그 실경로가 commonDir 의 실경로와 같아야 한다.
//   - 일반 파일(gitfile)이면 `gitdir: <자리>` 를 푼다(상대면 worktree 기준):
//   - 그 자리가 commonDir 자신이면 참이다 - `git init --separate-git-dir` 의 주 워크트리와 서브모듈 체크아웃(`.git` →
//     `<상위>/.git/modules/<이름>`)이 이 꼴이다.
//   - 아니면 연결 워크트리다: 그 자리가 `<commonDir>/worktrees/<이름>` 이고, 그 자리의 `commondir` 을 풀어(상대면 그 자리 기준)
//     commonDir 과 같고, 그 자리의 되가리킴 `gitdir`(이 워크트리의 `.git` 파일 경로 - 상대면 그 자리 기준)을 푼 실경로가
//     `<worktree>/.git` 의 실경로와 같아야 한다. 되가리킴을 안 재면 다른 워크트리의 `.git` 파일을 복사한 디렉토리도 소속으로 통과한다.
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
	if gd == want {
		return true, nil
	}
	if filepath.Dir(gd) != filepath.Join(want, "worktrees") {
		return false, nil
	}
	if same, err := pointsAt(gd, "commondir", want); err != nil || !same {
		return false, err
	}
	self, err := realUnder("", dotgit)
	if err != nil {
		return false, fmt.Errorf("워크트리의 .git 을 못 푼다: %w", err)
	}
	return pointsAt(gd, "gitdir", self)
}

// pointsAt 은 git 디렉토리 gd 안의 경로 파일 name(commondir · gitdir)이 가리키는 자리(상대면 gd 기준)의 실경로가 want 인가다. 파일이 없거나
// 비었거나 가리키는 자리가 없으면 거짓이다. 파일 · 경로를 못 읽은 실패는 오류다.
func pointsAt(gd, name, want string) (bool, error) {
	p, ok, err := readPointer(filepath.Join(gd, name), "")
	if err != nil || !ok {
		return false, err
	}
	got, err := realUnder(gd, p)
	if errors.Is(err, fs.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("%s 를 못 푼다: %w", name, err)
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
