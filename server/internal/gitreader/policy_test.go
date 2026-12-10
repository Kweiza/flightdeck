package gitreader

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/kweiza/flightdeck/internal/model"
)

// 정책의 순수 핵(환경 허용 목록 · 인자 · 사유 코드)을 표로 잰다. 실물 git 으로 재는 것은 policy_unix_test.go 다.

func TestDeviceEnvKeepsOnlyTheAllowList(t *testing.T) {
	parent := []string{"PATH=/bin", "HOME=/h", "LANG=C", "LC_ALL=C", "TZ=UTC", "TMPDIR=/t",
		"FD_TOKEN=fdd_x", "FD_URL=https://x", "AWS_SECRET_ACCESS_KEY=s", "GITHUB_TOKEN=g", "SSH_AUTH_SOCK=/s",
		"GIT_DIR=/elsewhere", "GIT_CONFIG_COUNT=1", "GIT_CONFIG_KEY_0=core.fsmonitor", "GIT_CONFIG_VALUE_0=/x", "GIT_OPTIONAL_LOCKS=1",
		"LCX=1", "NOEQUALS", "USERPROFILE=C:\\Users\\u", "HOMEDRIVE=C:", "HOMEPATH=\\Users\\u", "APPDATA=x"}
	got := deviceEnv(parent)
	want := append([]string{"PATH=/bin", "HOME=/h", "LANG=C", "LC_ALL=C", "TZ=UTC", "TMPDIR=/t",
		"USERPROFILE=C:\\Users\\u", "HOMEDRIVE=C:", "HOMEPATH=\\Users\\u"}, deviceForcedEnv...)
	if !slices.Equal(got, want) {
		t.Fatalf("정책 환경\n got %v\nwant %v", got, want)
	}
	for _, f := range []string{"GIT_OPTIONAL_LOCKS=0", "GIT_CONFIG_NOSYSTEM=1", "GIT_TERMINAL_PROMPT=0", "GIT_NO_LAZY_FETCH=1", "GIT_NO_REPLACE_OBJECTS=1"} {
		if !slices.Contains(deviceForcedEnv, f) {
			t.Errorf("정책 환경이 %s 를 안 건다", f)
		}
	}
}

func TestDevicePolicyArgs(t *testing.T) {
	cfg := strings.Join(deviceConfigArgs, " ")
	for _, tc := range []struct{ in, want string }{
		{"status --porcelain -z", cfg + " status --untracked-files=all --ignore-submodules=dirty --porcelain -z"},
		{"diff --numstat -z HEAD --", cfg + " diff --no-ext-diff --no-textconv --ignore-submodules=dirty --numstat -z HEAD --"},
		{"diff-index HEAD", cfg + " diff-index --no-ext-diff --no-textconv --ignore-submodules=dirty HEAD"},
		{"diff-files -p", cfg + " diff-files --no-ext-diff --no-textconv --ignore-submodules=dirty -p"},
		{"show --no-textconv HEAD:a", cfg + " show --no-ext-diff --no-textconv --no-textconv HEAD:a"},
		{"log -g -1 x --", cfg + " log --no-ext-diff --no-textconv -g -1 x --"},
		{"diff-tree -r a b", cfg + " diff-tree --no-ext-diff --no-textconv -r a b"},
		{"-c a=b diff x", cfg + " -c a=b diff --no-ext-diff --no-textconv --ignore-submodules=dirty x"},
		{"rev-list --max-parents=0 HEAD --", cfg + " rev-list --max-parents=0 HEAD --"},
		{"-c core.fsmonitor=false check-ignore -q -- ./diff", cfg + " -c core.fsmonitor=false check-ignore -q -- ./diff"},
		// 앞의 전역 옵션은 `-c` · `-C` 말고도 건너뛴다 - 하위 명령을 놓치면 정책 인자가 안 붙는다.
		{"--literal-pathspecs diff a b", cfg + " --literal-pathspecs diff --no-ext-diff --no-textconv --ignore-submodules=dirty a b"},
		{"--no-pager log -1", cfg + " --no-pager log --no-ext-diff --no-textconv -1"},
		{"--git-dir x diff a", cfg + " --git-dir x diff --no-ext-diff --no-textconv --ignore-submodules=dirty a"},
		{"--git-dir=x -C d status", cfg + " --git-dir=x -C d status --untracked-files=all --ignore-submodules=dirty"},
		{"--literal-pathspecs ls-tree -z c -- diff", cfg + " --literal-pathspecs ls-tree -z c -- diff"},
	} {
		if got := strings.Join(devicePolicyArgs(strings.Fields(tc.in)), " "); got != tc.want {
			t.Errorf("%q\n got %s\nwant %s", tc.in, got, tc.want)
		}
	}
	for _, c := range []string{"core.fsmonitor=false", "core.hooksPath=/dev/null", "core.untrackedCache=false", "diff.autoRefreshIndex=false",
		"log.showSignature=false"} {
		if !slices.Contains(deviceConfigArgs, c) {
			t.Errorf("정책 인자에 %s 가 없다", c)
		}
	}
	if subcommandOf([]string{"-C", "/x", "-c", "a=b", "status"}) != "status" || subcommandOf([]string{"-c", "a=b"}) != "-" ||
		subcommandOf([]string{"--literal-pathspecs", "ls-tree"}) != "ls-tree" || subcommandOf([]string{"-c"}) != "-" {
		t.Error("하위 명령 이름을 못 찾는다")
	}
}

// 실효 filter 드라이버는 열쇠마다 **마지막** 값이 빈 값이 아닌 것이다(전역에 건 드라이버를 저장소가 빈 값으로 끄면 실효가 아니다).
func TestActiveFilterDrivers(t *testing.T) {
	rec := func(kv ...string) []byte {
		var b strings.Builder
		for i := 0; i < len(kv); i += 2 {
			b.WriteString(kv[i] + "\n" + kv[i+1] + "\x00")
		}
		return []byte(b.String())
	}
	for _, tc := range []struct {
		name string
		out  []byte
		want int
	}{
		{"없음", nil, 0},
		{"clean 하나", rec("filter.lfs.clean", "git-lfs clean -- %f"), 1},
		{"process 하나", rec("filter.lfs.process", "git-lfs filter-process"), 1},
		{"둘", rec("filter.lfs.clean", "x", "filter.crypt.process", "y"), 2},
		{"전역에 있고 저장소가 빈 값으로 끔", rec("filter.lfs.clean", "git-lfs clean", "filter.lfs.clean", ""), 0},
		{"전역이 비고 저장소가 켬", rec("filter.lfs.clean", "", "filter.lfs.clean", "git-lfs clean"), 1},
		{"공백뿐", rec("filter.x.clean", "  "), 0},
		{"값 없는 열쇠", []byte("filter.x.clean\x00"), 0},
	} {
		if got := activeFilterDrivers(tc.out); got != tc.want {
			t.Errorf("%s: %d, 기대 %d", tc.name, got, tc.want)
		}
	}
}

func TestReasonCode(t *testing.T) {
	for _, tc := range []struct {
		err  error
		want string
	}{
		{nil, ""},
		{&model.TreeError{Code: model.TreeErrNoRef, Err: errors.New("x")}, model.TreeErrNoRef},
		{fmt.Errorf("w: %w", &CommandError{ExitCode: -1, Err: fmt.Errorf("%w(1)", ErrStdoutOverflow)}), "output_too_large"},
		{&CommandError{ExitCode: -1, Err: ErrStderrOverflow}, "stderr_too_large"},
		{fmt.Errorf("a: %w", ErrFileTooLarge), "too_large"},
		{fmt.Errorf("a: %w", ErrFileNotInRef), "not_in_ref"},
		{fmt.Errorf("a: %w", ErrFilterDriver), "filter_driver"},
		{&CommandError{ExitCode: -1, Err: errors.Join(errors.New("killed"), context.DeadlineExceeded)}, "timeout"},
		{&CommandError{ExitCode: -1, Err: context.Canceled}, "canceled"},
		{&CommandError{ExitCode: 128}, "exit_status"},
		{&CommandError{ExitCode: -1, Err: errors.New("no git")}, "spawn_failed"},
		{errors.New("인자"), "failed"},
	} {
		if got := ReasonCode(tc.err); got != tc.want {
			t.Errorf("%v: %q, 기대 %q", tc.err, got, tc.want)
		}
	}
	// 가린 오류 문구는 인자 · stderr 를 안 싣는다.
	ce := &CommandError{Args: []string{"-C", "/home/x/repo", "status"}, ExitCode: 128, Stderr: "fatal: SECRET", redacted: true}
	if s := ce.Error(); s != "git status: status 128: exit_status" {
		t.Errorf("가린 오류 문구: %q", s)
	}
}
