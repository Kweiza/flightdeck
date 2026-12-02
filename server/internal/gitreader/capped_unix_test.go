//go:build unix

package gitreader

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/kweiza/flightdeck/internal/judge"
	"github.com/kweiza/flightdeck/internal/model"
)

// 상한 있는 실행과 원격 가져오기 관문을 **가짜 git** 으로 잰다. 가짜는 받은 인자를 기록하고, 정한 하위 명령만 대신 답하며 나머지는
// 진짜 git 에 넘긴다 - 저장소 배치 · 커밋 확인은 진짜로 돌고 폭주 · 늦음 · 옛 판만 꾸민다.

// fakeGit 은 cases(하위 명령 → 셸 본문)를 가로채는 git 대역의 경로와 인자 기록 파일을 낸다. 본문은 exit 나 exec 로 끝나야 한다.
func fakeGit(t *testing.T, cases map[string]string) (bin, logPath string) {
	t.Helper()
	real, err := exec.LookPath("git")
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	logPath = filepath.Join(dir, "args.log")
	var sb strings.Builder
	fmt.Fprintf(&sb, "#!/bin/sh\nprintf '%%s\\n' \"$*\" >> '%s'\nfor a in \"$@\"; do\n  case \"$a\" in\n", logPath)
	for sub, body := range cases {
		fmt.Fprintf(&sb, "    %s) %s ;;\n", sub, body)
	}
	fmt.Fprintf(&sb, "  esac\ndone\nexec '%s' \"$@\"\n", real)
	bin = filepath.Join(dir, "git")
	if err := os.WriteFile(bin, []byte(sb.String()), 0o755); err != nil {
		t.Fatal(err)
	}
	return bin, logPath
}

func readLog(t *testing.T, p string) string {
	t.Helper()
	b, err := os.ReadFile(p)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		t.Fatal(err)
	}
	return string(b)
}

// payload 는 n 바이트 파일을 쓰고 그 경로를 낸다.
func payload(t *testing.T, n int) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), "payload")
	if err := os.WriteFile(p, bytes.Repeat([]byte("a"), n), 0o644); err != nil {
		t.Fatal(err)
	}
	return p
}

// 상한과 같은 크기는 온전히 받고, 한 바이트라도 넘으면 출력을 하나도 안 내고 흐름별 표식으로 실패한다(stdout · stderr 각각).
func TestCappedRunKeepsExactlyTheLimitAndRefusesOneByteMore(t *testing.T) {
	repo := newRepo(t)
	ctx := ctxT(t)
	for _, tc := range []struct {
		name   string
		body   func(p string) string
		limit  int
		marker error
		pick   func(out, errOut []byte) []byte
	}{
		{"stdout", func(p string) string { return "cat '" + p + "'; exit 0" }, smallStdoutMax, ErrStdoutOverflow,
			func(out, _ []byte) []byte { return out }},
		{"stderr", func(p string) string { return "cat '" + p + "' >&2; exit 0" }, stderrMax, ErrStderrOverflow,
			func(_, errOut []byte) []byte { return errOut }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			bin, _ := fakeGit(t, map[string]string{"version": tc.body(payload(t, tc.limit))})
			out, errOut, err := New(repo, WithGitBinary(bin)).runCapped(ctx, smallStdoutMax, "version")
			if err != nil {
				t.Fatalf("상한과 같은 크기: %v", err)
			}
			if got := tc.pick(out, errOut); len(got) != tc.limit {
				t.Fatalf("상한과 같은 크기를 %d 바이트로 받았다, 기대 %d", len(got), tc.limit)
			}

			bin, _ = fakeGit(t, map[string]string{"version": tc.body(payload(t, tc.limit+1))})
			out, errOut, err = New(repo, WithGitBinary(bin)).runCapped(ctx, smallStdoutMax, "version")
			if !errors.Is(err, tc.marker) {
				t.Fatalf("상한 + 1 바이트: 표식 %v 여야 한다, %v", tc.marker, err)
			}
			if out != nil || errOut != nil {
				t.Fatalf("넘친 실행이 출력을 냈다(stdout %d · stderr %d 바이트) - 잘린 출력은 내지 않는다", len(out), len(errOut))
			}
		})
	}
}

// 끝없이 쏟는 git 은 상한에 닿는 즉시 죽고(시간 상한까지 기다리지 않는다), 프로세스가 남지 않고, 복사 고루틴도 돌아온다.
// 사유는 흐름별이다: stdout 폭주는 too_large, stderr 폭주는 stderr_overflow.
func TestTreeFactsKillsAFloodingGitAndLeavesNothingBehind(t *testing.T) {
	repo := newRepo(t)
	c := commitTree(t, repo, gitStdin(t, repo, "", "mktree", "-z"))
	for _, tc := range []struct {
		name, flood, code string
		marker            error
	}{
		{"stdout", "exec yes flood", model.TreeErrTooLarge, ErrStdoutOverflow},
		{"stderr", "exec yes flood >&2", model.TreeErrNoisy, ErrStderrOverflow},
		// 파이프가 닫혀도 안 죽는 git(SIGPIPE · EPIPE 를 넘긴다) - 읽기를 멈추는 것만으로는 안 끝나고 죽여야 끝난다.
		{"SIGPIPE 를 넘기는 stdout", "s=$(head -c 65536 /dev/zero | tr '\\0' a); trap '' PIPE; while :; do printf %s \"$s\" 2>/dev/null; done", model.TreeErrTooLarge, ErrStdoutOverflow},
	} {
		t.Run(tc.name, func(t *testing.T) {
			pidFile := filepath.Join(t.TempDir(), "pid")
			bin, _ := fakeGit(t, map[string]string{"ls-tree": "echo $$ > '" + pidFile + "'; " + tc.flood})
			before := runtime.NumGoroutine()
			start := time.Now()
			_, err := New(repo, WithGitBinary(bin), WithTimeout(30*time.Second)).TreeFacts(ctxT(t), c, nil)
			elapsed := time.Since(start)
			wantTreeErr(t, err, tc.code, tc.name+" 폭주")
			if !errors.Is(err, tc.marker) {
				t.Fatalf("원인 표식 %v 가 체인에 없다: %v", tc.marker, err)
			}
			if elapsed > 10*time.Second {
				t.Fatalf("폭주를 %v 만에 멈췄다 - 상한에 닿는 즉시 죽여야 한다", elapsed)
			}
			b, err := os.ReadFile(pidFile)
			if err != nil {
				t.Fatal(err)
			}
			pid, err := strconv.Atoi(strings.TrimSpace(string(b)))
			if err != nil {
				t.Fatal(err)
			}
			if err := syscall.Kill(pid, 0); !errors.Is(err, syscall.ESRCH) {
				t.Fatalf("폭주한 git(pid %d)이 남았다: %v", pid, err)
			}
			deadline := time.Now().Add(2 * time.Second)
			for runtime.NumGoroutine() > before && time.Now().Before(deadline) {
				runtime.Gosched()
			}
			if n := runtime.NumGoroutine(); n > before {
				t.Fatalf("고루틴이 %d → %d 로 남았다", before, n)
			}
		})
	}
}

// 늦는 git 은 시간 상한에서 끊기고 사유는 timeout 이다(git_failed 로 뭉개지지 않는다).
func TestTreeFactsReportsATimeoutAsTimeout(t *testing.T) {
	repo := newRepo(t)
	c := commitTree(t, repo, gitStdin(t, repo, "", "mktree", "-z"))
	bin, _ := fakeGit(t, map[string]string{"ls-tree": "exec sleep 30"})
	start := time.Now()
	_, err := New(repo, WithGitBinary(bin), WithTimeout(time.Second)).TreeFacts(ctxT(t), c, nil)
	wantTreeErr(t, err, model.TreeErrTimeout, "늦는 git")
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("원인에 시간 초과가 없다: %v", err)
	}
	if d := time.Since(start); d > 10*time.Second {
		t.Fatalf("시간 상한 1초에 %v 걸렸다", d)
	}
}

// GIT_NO_LAZY_FETCH 를 못 듣는 git(2.45 전 - 꾸민 판은 경계 바로 아래 2.44.0)에서 부분 클론이면 **개체를 하나도 읽기 전에** 거절한다.
// 부분 클론 설정은 셋 가운데 어느 것 하나만 있어도 센다(partialclonefilter 만 있는 원격 포함). 부분 클론이 아니면 옛 git 도 읽는다.
// 그 변수를 듣는 git 은 설정을 묻지도 않는다.
func TestTreeFactsRefusesAPartialCloneOnAGitThatCannotStopLazyFetch(t *testing.T) {
	oldGit := map[string]string{"version": "echo 'git version 2.44.0'; exit 0"}
	for _, tc := range []struct {
		name   string
		config [][2]string
		fake   map[string]string
		want   string // "" 이면 읽어야 한다
		asks   bool   // 부분 클론 설정을 물었나
	}{
		{"옛 git + promisor 원격", [][2]string{{"remote.origin.promisor", "true"}}, oldGit, model.TreeErrLazyFetch, true},
		{"옛 git + partialclone 확장", [][2]string{{"extensions.partialclone", "origin"}}, oldGit, model.TreeErrLazyFetch, true},
		{"옛 git + partialclonefilter 만 있는 원격", [][2]string{{"remote.origin.partialclonefilter", "blob:none"}}, oldGit,
			model.TreeErrLazyFetch, true},
		{"옛 git + 보통 저장소", nil, oldGit, "", true},
		{"새 git + promisor 원격", [][2]string{{"remote.origin.promisor", "true"}}, map[string]string{}, "", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			repo := newRepo(t)
			if _, overridden := tc.fake["version"]; !overridden {
				if maj, min, ok := parseGitVersion(runGit(t, repo, "version")); !lazyFetchGuarded(maj, min, ok) {
					t.Skipf("이 기계의 git(%d.%d)은 GIT_NO_LAZY_FETCH 를 못 듣는다", maj, min)
				}
			}
			c := commitTree(t, repo, gitStdin(t, repo, treeLine("100644", "blob", blobOf(t, repo, "x"), "a"), "mktree", "-z"))
			for _, kv := range tc.config {
				runGit(t, repo, "config", kv[0], kv[1])
			}
			bin, logPath := fakeGit(t, tc.fake)
			f, err := New(repo, WithGitBinary(bin)).TreeFacts(ctxT(t), c, []string{"a"})
			log := readLog(t, logPath)
			if tc.want != "" {
				wantTreeErr(t, err, tc.want, tc.name)
				for _, read := range []string{"ls-tree", "--verify"} {
					if strings.Contains(log, read) {
						t.Fatalf("거절 전에 개체를 읽었다(%s):\n%s", read, log)
					}
				}
			} else if err != nil || !f.Present["a"] {
				t.Fatalf("읽어야 한다: %+v %v", f, err)
			}
			if asked := strings.Contains(log, "config --get-regexp"); asked != tc.asks {
				t.Fatalf("부분 클론 설정을 물었나 = %v, 기대 %v:\n%s", asked, tc.asks, log)
			}
		})
	}
}

// 문맥이 끝나거나(요청 취소 · 시간 상한) 출력이 넘쳐 끊긴 git 은 그것이 띄운 손자까지 함께 죽는다(프로세스 그룹). 손자가 파이프를 쥔 채
// 남으면 Wait 가 WaitDelay 까지 서고, 그 뒤에도 손자는 살아 자리 · 파이프를 쥔다. 끊긴 뒤 곧 돌아오고, 손자 pid 가 사라지고, 복사
// 고루틴도 돌아온다. 끊는 때는 손자 pid 가 기록된 뒤다(시간으로 맞추지 않는다).
func TestCutGitTakesItsGrandchildrenDown(t *testing.T) {
	repo := newRepo(t)
	for _, tc := range []struct {
		name, tail string
		cancel     bool // 손자 pid 가 기록되면 문맥을 끊는다
		marker     error
	}{
		{"문맥 끝", "exec sleep 300", true, context.Canceled},
		{"stdout 넘침", "exec yes flood", false, ErrStdoutOverflow},
	} {
		t.Run(tc.name, func(t *testing.T) {
			pidFile := filepath.Join(t.TempDir(), "pid")
			// 손자(백그라운드 sleep)는 stdout · stderr 를 물려받아 쥔다. pid 는 임시 파일에 쓰고 옮겨 반쯤 쓴 파일을 읽지 않게 한다.
			body := "sleep 300 & echo $! > '" + pidFile + ".tmp'; mv '" + pidFile + ".tmp' '" + pidFile + "'; " + tc.tail
			bin, _ := fakeGit(t, map[string]string{"version": body})
			before := runtime.NumGoroutine()
			ctx, cancel := context.WithCancel(ctxT(t))
			defer cancel()
			type result struct {
				err error
				at  time.Time
			}
			done := make(chan result, 1)
			start := time.Now()
			go func() {
				_, _, err := New(repo, WithGitBinary(bin), WithTimeout(30*time.Second)).runCapped(ctx, smallStdoutMax, "version")
				done <- result{err, time.Now()}
			}()
			var pid int
			deadline := time.Now().Add(20 * time.Second)
			for pid == 0 && time.Now().Before(deadline) {
				if b, err := os.ReadFile(pidFile); err == nil {
					pid, _ = strconv.Atoi(strings.TrimSpace(string(b)))
				}
				runtime.Gosched()
			}
			if pid == 0 {
				t.Fatal("가짜 git 이 손자 pid 를 안 남겼다")
			}
			t.Cleanup(func() { _ = syscall.Kill(pid, syscall.SIGKILL) }) // 실패해도 손자를 남기지 않는다
			cut := start                                                 // 넘침은 스스로 끊긴다 - 시작부터 잰다
			if tc.cancel {
				cut = time.Now()
				cancel()
			}
			r := <-done
			if !errors.Is(r.err, tc.marker) {
				t.Fatalf("원인 %v 여야 한다: %v", tc.marker, r.err)
			}
			if d := r.at.Sub(cut); d >= waitDelay {
				t.Fatalf("끊긴 뒤 %v 만에 돌아왔다 - 손자가 파이프를 쥐어 WaitDelay(%v)까지 섰다", d, waitDelay)
			}
			for syscall.Kill(pid, 0) == nil && time.Now().Before(deadline) {
				runtime.Gosched()
			}
			if err := syscall.Kill(pid, 0); !errors.Is(err, syscall.ESRCH) {
				t.Fatalf("손자(pid %d)가 남았다: %v", pid, err)
			}
			for runtime.NumGoroutine() > before && time.Now().Before(deadline) {
				runtime.Gosched()
			}
			if n := runtime.NumGoroutine(); n > before {
				t.Fatalf("고루틴이 %d → %d 로 남았다", before, n)
			}
		})
	}
}

// 직접 자식(git)은 바로 끝나고 손자만 파이프를 쥔 채 남는 길: 문맥이 안 끝났으니 Cancel 은 안 불린다. 리더가 끝나면 거두기 **전에**
// 그룹을 죽이므로 파이프가 곧 닫혀 WaitDelay 를 기다리지 않고, 결과는 리더의 종료 그대로다(0 이면 성공). 그룹 kill 은 리더가 아직
// 안 거둬졌을 때(좀비가 그룹 id 를 쥘 때)만 나간다 - 거둔 뒤의 kill 은 번호가 다시 쓰인 무관한 그룹을 칠 수 있다.
func TestExitedGitLeavesNoGrandchild(t *testing.T) {
	repo := newRepo(t)
	for _, tc := range []struct {
		tail string
		code int // 0 이면 성공
	}{{"exit 0", 0}, {"exit 3", 3}} {
		t.Run(tc.tail, func(t *testing.T) {
			pidFile := filepath.Join(t.TempDir(), "pid")
			body := "sleep 300 & echo $! > '" + pidFile + ".tmp'; mv '" + pidFile + ".tmp' '" + pidFile + "'; " + tc.tail
			bin, _ := fakeGit(t, map[string]string{"version": body})
			var kills []error // 그룹 kill 마다 그 순간 리더에 kill(pid, 0) 한 결과 - 거뒀으면 ESRCH 다
			groupKillHook = func(pid int) { kills = append(kills, syscall.Kill(pid, 0)) }
			defer func() { groupKillHook = nil }()
			start := time.Now()
			_, _, err := New(repo, WithGitBinary(bin), WithTimeout(30*time.Second)).runCapped(ctxT(t), smallStdoutMax, "version")
			if d := time.Since(start); d >= waitDelay {
				t.Fatalf("%v 만에 돌아왔다 - 손자가 파이프를 쥐어 WaitDelay(%v)까지 섰다", d, waitDelay)
			}
			var ce *CommandError
			switch {
			case tc.code == 0 && err != nil:
				t.Fatalf("리더가 0 으로 끝났는데 실패다: %v", err)
			case tc.code != 0 && (!errors.As(err, &ce) || ce.ExitCode != tc.code || ce.Err != nil):
				t.Fatalf("종료코드 %d 그대로여야 한다: %v", tc.code, err)
			}
			if len(kills) != 1 || kills[0] != nil {
				t.Fatalf("그룹 kill 이 리더를 거두기 전에 한 번이어야 한다: %v", kills)
			}
			b, err := os.ReadFile(pidFile)
			if err != nil {
				t.Fatalf("가짜 git 이 손자 pid 를 안 남겼다: %v", err)
			}
			pid, _ := strconv.Atoi(strings.TrimSpace(string(b)))
			if pid <= 0 {
				t.Fatalf("손자 pid %q", b)
			}
			t.Cleanup(func() { _ = syscall.Kill(pid, syscall.SIGKILL) })
			deadline := time.Now().Add(10 * time.Second)
			for syscall.Kill(pid, 0) == nil && time.Now().Before(deadline) {
				runtime.Gosched()
			}
			if err := syscall.Kill(pid, 0); !errors.Is(err, syscall.ESRCH) {
				t.Fatalf("직접 자식이 끝난 뒤 손자(pid %d)가 남았다: %v", pid, err)
			}
		})
	}
}

// 거두기를 시작한 뒤의 kill(늦게 온 문맥 취소 - Cancel)은 아무것도 안 보낸다: 리더를 거둔 뒤에는 그룹 번호가 다시 쓰일 수 있다.
func TestGroupKillAfterReapSendsNothing(t *testing.T) {
	cmd := exec.CommandContext(ctxT(t), "true")
	g := ownGroup(cmd)
	if err := g.run(); err != nil {
		t.Fatal(err)
	}
	called := 0
	groupKillHook = func(int) { called++ }
	defer func() { groupKillHook = nil }()
	if err := g.kill(); !errors.Is(err, os.ErrProcessDone) || called != 0 {
		t.Fatalf("거둔 뒤 kill: %v · 보냄 %d", err, called)
	}
}

// BoundedWorktrees 는 출력 상한(worktreeListMax)에서 끊고 자른 목록 대신 too_large 다. 상한 안이면 Worktrees 와 같은 목록이다.
func TestBoundedWorktreesCutsAnOversizedList(t *testing.T) {
	repo, first, _ := twoCommitRepo(t)
	wt := filepath.Join(filepath.Dir(repo), "wt")
	runGit(t, repo, "worktree", "add", "-q", "-b", "side", wt, first)
	want, err := New(repo).Worktrees(ctxT(t))
	if err != nil {
		t.Fatal(err)
	}
	got, err := New(repo).BoundedWorktrees(ctxT(t))
	if err != nil || len(got) != 2 || fmt.Sprint(got) != fmt.Sprint(want) {
		t.Fatalf("상한 안: %+v %v - Worktrees %+v 와 같아야 한다", got, err, want)
	}

	bin, _ := fakeGit(t, map[string]string{"worktree": "cat '" + payload(t, worktreeListMax) + "'; exit 0"})
	if _, err := New(repo, WithGitBinary(bin)).BoundedWorktrees(ctxT(t)); errors.Is(err, ErrStdoutOverflow) {
		t.Fatalf("상한과 같은 크기를 넘침으로 읽었다: %v", err)
	}
	bin, _ = fakeGit(t, map[string]string{"worktree": "exec yes flood"})
	_, err = New(repo, WithGitBinary(bin)).BoundedWorktrees(ctxT(t))
	wantTreeErr(t, err, model.TreeErrTooLarge, "목록 폭주")
	if !errors.Is(err, ErrStdoutOverflow) {
		t.Fatalf("넘침이 stdout 상한에서 나지 않았다: %v", err)
	}
}

// 브랜치 포함 조회가 실패하면 BoundedAncestry 는 오류다 - 「아직(No)」으로 접지 않는다(새 길은 그 축을 미확인으로 둔다).
func TestBoundedAncestryDoesNotFoldAFailedContainsQuery(t *testing.T) {
	repo, first, second := twoCommitRepo(t)
	runGit(t, repo, "checkout", "-q", "-b", "side", first)
	write(t, repo, "s.txt", "s\n")
	side := commit(t, repo, "곁")
	if got, err := New(repo).BoundedAncestry(ctxT(t), side, second); err != nil || got != judge.AncestryNo {
		t.Fatalf("진짜 git: %v %v - No 여야 한다", got, err)
	}
	bin, _ := fakeGit(t, map[string]string{"--contains": "exit 2"})
	got, err := New(repo, WithGitBinary(bin)).BoundedAncestry(ctxT(t), side, second)
	wantTreeErr(t, err, model.TreeErrGit, "포함 조회 실패")
	if got != judge.AncestryUnknown {
		t.Fatalf("실패한 판정이 %v 를 냈다 - AncestryUnknown 이어야 한다", got)
	}
}
