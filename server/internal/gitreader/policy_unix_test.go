//go:build unix

package gitreader

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// 기기 관측용 제한 실행 정책(policy.go)을 실물 git · 가짜 git 으로 잰다. 정책 Reader 는 부모의 GIT_CONFIG_GLOBAL(TestMain)을 안 넘기므로
// 시험마다 HOME · XDG_CONFIG_HOME 을 빈 자리로 세운다 - 시험이 이 기기의 전역 git 설정에 기대지 않게.

// deviceHome 은 HOME · XDG_CONFIG_HOME 을 빈 임시 자리로 세운다.
func deviceHome(t *testing.T) {
	t.Helper()
	h := t.TempDir()
	t.Setenv("HOME", h)
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(h, ".config"))
}

// envDumpGit 은 받은 환경을 dump 에 덧붙인 뒤 진짜 git 으로 넘기는 대역이다.
func envDumpGit(t *testing.T) (bin, dump string) {
	t.Helper()
	real, err := exec.LookPath("git")
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	dump = filepath.Join(dir, "env.dump")
	bin = filepath.Join(dir, "git")
	script := fmt.Sprintf("#!/bin/sh\nenv >> '%s'\necho '---' >> '%s'\nexec '%s' \"$@\"\n", dump, dump, real)
	if err := os.WriteFile(bin, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	return bin, dump
}

// helperScript 는 실행되면 표식 파일 mark 를 만드는 셸 스크립트를 쓴다. tail 은 그 뒤 본문이다.
func helperScript(t *testing.T, dir, name, mark, tail string) string {
	t.Helper()
	p := filepath.Join(dir, name)
	if err := os.WriteFile(p, []byte(fmt.Sprintf("#!/bin/sh\ntouch '%s'\n%s\n", mark, tail)), 0o755); err != nil {
		t.Fatal(err)
	}
	return p
}

// helperRepo 는 fsmonitor 훅 · 외부 diff · textconv 를 건 저장소다. 추적 파일 하나는 내용이 바뀌었고(diff 거리), 하나는 내용은 같고
// stat 만 바뀌어 status 가 index 를 새로 쓰고 싶어 한다. 표식 디렉토리와 두 커밋을 낸다.
func helperRepo(t *testing.T) (repo, marks, first, second string) {
	t.Helper()
	repo = newRepo(t)
	marks = t.TempDir()
	write(t, repo, ".gitattributes", "*.txt diff=conv\n")
	write(t, repo, "a.txt", "a\n")
	write(t, repo, "c.txt", "c\n")
	first = commit(t, repo, "첫")
	write(t, repo, "a.txt", "a2\n")
	second = commit(t, repo, "둘")
	tools := t.TempDir()
	runGit(t, repo, "config", "core.fsmonitor", helperScript(t, tools, "fsmon", filepath.Join(marks, "fsmonitor"), "exit 1"))
	runGit(t, repo, "config", "diff.external", helperScript(t, tools, "ext", filepath.Join(marks, "external"), "exit 0"))
	runGit(t, repo, "config", "diff.conv.textconv", helperScript(t, tools, "conv", filepath.Join(marks, "textconv"), `cat "$1"`))
	write(t, repo, "a.txt", "a3\n")
	old := time.Now().Add(-time.Hour)
	if err := os.Chtimes(filepath.Join(repo, "c.txt"), time.Now(), time.Now().Add(time.Minute)); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(filepath.Join(repo, ".git", "index"), old, old); err != nil {
		t.Fatal(err)
	}
	return repo, marks, first, second
}

func marksIn(t *testing.T, dir string) []string {
	t.Helper()
	ents, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, e := range ents {
		names = append(names, e.Name())
	}
	return names
}

func clearMarks(t *testing.T, dir string) {
	t.Helper()
	for _, n := range marksIn(t, dir) {
		if err := os.Remove(filepath.Join(dir, n)); err != nil {
			t.Fatal(err)
		}
	}
}

// readAll 은 정책이 지켜야 할 읽기를 한 번씩 부른다 - 미커밋 경로 · 규모, 커밋 사이 diff, 커밋된 파일, 그리고 외부 diff 가 실제로 뜨는
// 패치 diff(exec 한 자리에 거는 인자가 diff 류에 닿는지 재는 자리 - 공개 메서드는 numstat 만 써서 외부 diff 가 안 뜬다).
func readAll(t *testing.T, r *Reader, repo, first, second string) {
	t.Helper()
	ctx := ctxT(t)
	if _, err := r.UncommittedPaths(ctx, repo); err != nil {
		t.Fatalf("미커밋 경로: %v", err)
	}
	if _, err := r.UncommittedDelta(ctx, repo); err != nil {
		t.Fatalf("미커밋 규모: %v", err)
	}
	if _, _, err := r.ChangedPaths(ctx, first, second); err != nil {
		t.Fatalf("변경 경로: %v", err)
	}
	if _, err := r.FileAt(ctx, "HEAD", "a.txt"); err != nil {
		t.Fatalf("커밋된 파일: %v", err)
	}
	if _, err := r.run(ctx, "", "diff", first, second, "--"); err != nil {
		t.Fatalf("패치 diff: %v", err)
	}
}

// 정책 Reader 는 부모 환경의 비밀 · GIT_* 를 git 자식에 안 넘기고, 저장소가 건 fsmonitor 훅 · 외부 diff · textconv 를 띄우지 않으며,
// status 가 index 를 다시 쓰지 않는다. 정책 없는 Reader 로 같은 읽기를 해 그 길들이 이 저장소에서 실제로 열려 있음을 먼저 잰다.
func TestDevicePolicyKeepsSecretsAndRepoHelpersAway(t *testing.T) {
	deviceHome(t)
	repo, marks, first, second := helperRepo(t)
	index := filepath.Join(repo, ".git", "index")
	before, err := os.Stat(index)
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("FD_TOKEN", "fdd_SECRETMARK")
	t.Setenv("AWS_SECRET_ACCESS_KEY", "awsSECRETMARK")
	t.Setenv("GIT_DIR", "/elsewhere")

	// 닿음: 정책 없는 Reader 는 fsmonitor 훅과 외부 diff 를 띄우고, 부모 비밀을 넘긴다.
	bin, dump := envDumpGit(t)
	readAll(t, New(repo, WithGitBinary(bin)), repo, first, second)
	got := marksIn(t, marks)
	if !strings.Contains(strings.Join(got, ","), "fsmonitor") || !strings.Contains(strings.Join(got, ","), "external") {
		t.Fatalf("시험 준비가 닿지 않았다 - 정책 없는 Reader 가 띄운 도우미 %v (fsmonitor · external 이어야 한다)", got)
	}
	if d := readLog(t, dump); !strings.Contains(d, "fdd_SECRETMARK") {
		t.Fatal("시험 준비가 닿지 않았다 - 정책 없는 Reader 의 git 환경에 부모 비밀이 없다")
	}
	// 닿음: GIT_OPTIONAL_LOCKS 없이 부르는 status 는 이 저장소의 index 를 다시 쓴다.
	raw := exec.Command("git", "-C", repo, "-c", "core.fsmonitor=false", "status", "--porcelain")
	raw.Env = withoutGitVars(os.Environ())
	if out, err := raw.CombinedOutput(); err != nil {
		t.Fatalf("준비 status: %v %s", err, out)
	}
	if fi, _ := os.Stat(index); fi.ModTime().Equal(before.ModTime()) {
		t.Fatal("시험 준비가 닿지 않았다 - 잠금 있는 status 가 index 를 안 썼다")
	}
	old := time.Now().Add(-time.Hour)
	if err := os.Chtimes(filepath.Join(repo, "c.txt"), time.Now(), time.Now().Add(2*time.Minute)); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(index, old, old); err != nil {
		t.Fatal(err)
	}
	before, _ = os.Stat(index)
	clearMarks(t, marks)

	bin, dump = envDumpGit(t)
	readAll(t, New(repo, WithGitBinary(bin), WithDevicePolicy()), repo, first, second)
	if got := marksIn(t, marks); len(got) != 0 {
		t.Fatalf("정책 Reader 가 저장소의 도우미를 띄웠다: %v", got)
	}
	d := readLog(t, dump)
	if d == "" {
		t.Fatal("가짜 git 이 불리지 않았다")
	}
	for _, leak := range []string{"fdd_SECRETMARK", "awsSECRETMARK", "GIT_DIR=", "GIT_CONFIG_GLOBAL="} {
		if strings.Contains(d, leak) {
			t.Errorf("정책 Reader 의 git 환경에 %q 가 샜다", leak)
		}
	}
	for _, want := range []string{"GIT_OPTIONAL_LOCKS=0", "GIT_CONFIG_NOSYSTEM=1", "GIT_TERMINAL_PROMPT=0", "GIT_NO_LAZY_FETCH=1"} {
		if strings.Count(d, want+"\n") != strings.Count(d, "---") {
			t.Errorf("정책 Reader 의 실행마다 %q 가 걸려야 한다", want)
		}
	}
	after, err := os.Stat(index)
	if err != nil {
		t.Fatal(err)
	}
	if !after.ModTime().Equal(before.ModTime()) {
		t.Fatalf("정책 Reader 의 읽기가 index 를 다시 썼다(%v → %v)", before.ModTime(), after.ModTime())
	}
}

// 정책 Reader 의 커밋된 파일 읽기는 상한을 **읽는 도중** 건다: 상한을 넘는 blob 은 too_large 이고, 끝없이 쏟는 git 도 시간 상한까지
// 기다리지 않고 상한에서 끊는다(다 받은 뒤 재면 이 시험은 시간 초과로 끝난다).
func TestDeviceFileAtStopsReadingAtTheCap(t *testing.T) {
	deviceHome(t)
	repo := newRepo(t)
	write(t, repo, ".flightdeck.yaml", strings.Repeat("a", 300<<10))
	commit(t, repo, "큰 파일")
	ctx := ctxT(t)
	if _, err := New(repo, WithDevicePolicy()).FileAt(ctx, "HEAD", ".flightdeck.yaml"); !errors.Is(err, ErrFileTooLarge) || ReasonCode(err) != "too_large" {
		t.Fatalf("300 KiB blob: too_large 여야 한다, %v (%s)", err, ReasonCode(err))
	}

	// 끝없는 출력: 정책 없는 Reader 도 상한에서 끊는다(다 받은 뒤 재면 시간 상한까지 선다).
	bin, _ := fakeGit(t, map[string]string{"show": "exec yes flood"})
	start := time.Now()
	_, err := New(repo, WithGitBinary(bin), WithTimeout(20*time.Second)).FileAt(ctx, "HEAD", ".flightdeck.yaml")
	if !errors.Is(err, ErrFileTooLarge) {
		t.Fatalf("끝없는 출력: too_large 여야 한다, %v", err)
	}
	if el := time.Since(start); el > 10*time.Second {
		t.Fatalf("끝없는 출력을 상한에서 끊지 않고 %v 기다렸다", el)
	}

	// 읽은 양: 가짜 git 이 4 KiB 조각을 1024 번(4 MiB) 쓰며 쓴 조각 수를 적는다(옮겨 쓰기 - 죽는 순간 빈 파일이 남지 않게). 상한(256 KiB)에서 끊으면 상한 + 파이프 버퍼 몫 뒤에
	// 쓰기가 멈춘다 - 정책 Reader 의 일반 상한(16 MiB)까지 다 받으면 1024 조각이 다 나간다.
	cnt := filepath.Join(t.TempDir(), "chunks")
	body := fmt.Sprintf(`c=$(head -c 4096 /dev/zero | tr '\000' a); i=0; while [ $i -lt 1024 ]; do printf %%s "$c" || exit 1; i=$((i+1)); echo $i > '%s.tmp' && mv '%s.tmp' '%s'; done; exit 0`, cnt, cnt, cnt)
	bin, _ = fakeGit(t, map[string]string{"show": body})
	_, err = New(repo, WithGitBinary(bin), WithDevicePolicy()).FileAt(ctx, "HEAD", ".flightdeck.yaml")
	if !errors.Is(err, ErrFileTooLarge) {
		t.Fatalf("4 MiB 출력: too_large 여야 한다, %v", err)
	}
	b, _ := os.ReadFile(cnt)
	var n int
	fmt.Sscan(strings.TrimSpace(string(b)), &n)
	if limit := (maxFileBytes + 256<<10) / 4096; n == 0 || n > limit {
		t.Fatalf("가짜 git 이 조각 %d 개를 썼다 - 상한에서 끊었다면 %d 개 이하다", n, limit)
	}
}

// 정책 Reader 는 상한을 정하지 않은 읽기(status)에도 stdout 상한을 건다. 넘치면 부분 목록을 내지 않고 output_too_large 다.
func TestDeviceStatusRefusesAnOversizedListing(t *testing.T) {
	deviceHome(t)
	repo, _, _ := twoCommitRepo(t)
	for i := range 3000 {
		write(t, repo, fmt.Sprintf("untracked-%05d.txt", i), "x")
	}
	defer func(v int64) { deviceStdoutMax = v }(deviceStdoutMax)
	deviceStdoutMax = 16 << 10

	paths, err := New(repo).UncommittedPaths(ctxT(t), repo)
	if err != nil || len(paths) != 3000 {
		t.Fatalf("정책 없는 Reader 는 다 읽는다(마운트 리더 동작 그대로): %d %v", len(paths), err)
	}
	paths, err = New(repo, WithDevicePolicy()).UncommittedPaths(ctxT(t), repo)
	if !errors.Is(err, ErrStdoutOverflow) || ReasonCode(err) != "output_too_large" {
		t.Fatalf("상한을 넘는 status: output_too_large 여야 한다, %v (%s)", err, ReasonCode(err))
	}
	if paths != nil {
		t.Fatalf("넘친 status 가 부분 목록 %d 개를 냈다", len(paths))
	}
}

// 정책 Reader 의 실패 로그 · 오류 문구에는 명령 이름 · 종료 코드 · 사유 코드만 있다 - git 이 stderr 로 되비친 내용과 경로는 없다.
func TestDeviceFailureLogsReasonCodesOnly(t *testing.T) {
	deviceHome(t)
	repo, _, _ := twoCommitRepo(t)
	bin, _ := fakeGit(t, map[string]string{"status": "echo 'fatal: LEAKMARK /secret/place' >&2; exit 128"})

	var plain bytes.Buffer
	_, err := New(repo, WithGitBinary(bin), WithLogger(slog.New(slog.NewJSONHandler(&plain, nil)))).UncommittedPaths(ctxT(t), repo)
	if err == nil || !strings.Contains(plain.String(), "LEAKMARK") {
		t.Fatalf("시험 준비가 닿지 않았다 - 정책 없는 Reader 의 로그에 stderr 가 없다: %v %s", err, plain.String())
	}

	var buf bytes.Buffer
	logger := slog.New(slog.NewJSONHandler(&buf, &slog.HandlerOptions{Level: slog.LevelDebug}))
	_, err = New(repo, WithGitBinary(bin), WithDevicePolicy(), WithLogger(logger)).UncommittedPaths(ctxT(t), repo)
	if err == nil {
		t.Fatal("실패해야 한다")
	}
	log := buf.String()
	for _, leak := range []string{"LEAKMARK", "/secret/place", repo} {
		if strings.Contains(log, leak) {
			t.Errorf("정책 Reader 의 로그에 %q 가 있다: %s", leak, log)
		}
	}
	if strings.Contains(err.Error(), "LEAKMARK") {
		t.Errorf("정책 Reader 의 오류 문구에 stderr 가 있다: %v", err)
	}
	for _, want := range []string{`"cmd":"status"`, `"exit_code":128`, `"reason":"exit_status"`} {
		if !strings.Contains(log, want) {
			t.Errorf("정책 Reader 의 로그에 %s 가 없다: %s", want, log)
		}
	}
	if ReasonCode(err) != "exit_status" {
		t.Errorf("사유 코드 %q, 기대 exit_status", ReasonCode(err))
	}
}

// Execs 는 실제로 띄운 git 수다 - Bounded 읽기 하나가 경계 검사(rev-parse · 판 · 설정)로 더 띄운 것까지 가짜 git 이 불린 수와 같다.
func TestExecsCountsEverySpawnedGit(t *testing.T) {
	deviceHome(t)
	repo, _, _ := twoCommitRepo(t)
	bin, calls := fakeGit(t, map[string]string{})
	for _, r := range []*Reader{New(repo, WithGitBinary(bin)), New(repo, WithGitBinary(bin), WithDevicePolicy())} {
		before := strings.Count(readLog(t, calls), "\n")
		if _, err := r.BoundedWorktrees(ctxT(t)); err != nil {
			t.Fatal(err)
		}
		if _, err := r.UncommittedPaths(ctxT(t), repo); err != nil {
			t.Fatal(err)
		}
		spawned := int64(strings.Count(readLog(t, calls), "\n") - before)
		if spawned < 3 || r.Execs() != spawned {
			t.Fatalf("Execs %d, 가짜 git 이 불린 수 %d (경계 검사 몫을 포함해 3 이상)", r.Execs(), spawned)
		}
	}
	// 인자 검사에서 막힌 읽기는 띄우지 않았으니 안 센다.
	r := New(repo, WithGitBinary(bin))
	if _, err := r.FileAt(context.Background(), "-bad", "a"); err == nil || r.Execs() != 0 {
		t.Fatalf("인자 검사에서 막힌 읽기: %v, Execs %d", err, r.Execs())
	}
}

// 워크트리 소속은 git 없이 파일로 잰다: 주 워크트리 · 이 저장소의 연결 워크트리는 참, 다른 저장소의 워크트리 · gitfile 이 남의 자리를
// 가리킴 · .git 이 심볼릭 링크 · 없음은 거짓이다.
func TestWorktreeInRepo(t *testing.T) {
	repo, first, _ := twoCommitRepo(t)
	common := filepath.Join(repo, ".git")
	wt := filepath.Join(filepath.Dir(repo), "wt")
	runGit(t, repo, "worktree", "add", "-q", "-b", "side", wt, first)

	other := newRepo(t)
	write(t, other, "o.txt", "o\n")
	commit(t, other, "다른")
	owt := filepath.Join(filepath.Dir(other), "owt")
	runGit(t, other, "worktree", "add", "-q", "-b", "side", owt)

	// 이 저장소의 워크트리 이름을 대지만 commondir 이 다른 저장소를 가리키는 위조 gitdir.
	forged := filepath.Join(t.TempDir(), "forged")
	if err := os.MkdirAll(filepath.Join(common, "worktrees", "fake"), 0o755); err != nil {
		t.Fatal(err)
	}
	writeFile(t, filepath.Join(common, "worktrees", "fake", "commondir"), filepath.Join(other, ".git")+"\n")
	if err := os.MkdirAll(forged, 0o755); err != nil {
		t.Fatal(err)
	}
	writeFile(t, filepath.Join(forged, ".git"), "gitdir: "+filepath.Join(common, "worktrees", "fake")+"\n")

	linked := filepath.Join(t.TempDir(), "linked")
	if err := os.MkdirAll(linked, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(common, filepath.Join(linked, ".git")); err != nil {
		t.Fatal(err)
	}

	for _, tc := range []struct {
		name string
		wt   string
		want bool
	}{
		{"주 워크트리", repo, true},
		{"연결 워크트리", wt, true},
		{"다른 저장소의 주 워크트리", other, false},
		{"다른 저장소의 연결 워크트리", owt, false},
		{"commondir 이 남을 가리키는 gitdir", forged, false},
		{".git 이 심볼릭 링크", linked, false},
		{"없음", filepath.Join(t.TempDir(), "gone"), false},
	} {
		got, err := WorktreeInRepo(tc.wt, common)
		if err != nil || got != tc.want {
			t.Errorf("%s: %v %v, 기대 %v", tc.name, got, err, tc.want)
		}
	}
}
