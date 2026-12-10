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
	"slices"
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

	// 연결 워크트리의 .git 파일을 그대로 복사한 디렉토리 - gitdir · commondir 은 맞지만 되가리킴(<gd>/gitdir)은 원래 워크트리다.
	copied := filepath.Join(t.TempDir(), "copied")
	if err := os.MkdirAll(copied, 0o755); err != nil {
		t.Fatal(err)
	}
	b, err := os.ReadFile(filepath.Join(wt, ".git"))
	if err != nil {
		t.Fatal(err)
	}
	writeFile(t, filepath.Join(copied, ".git"), string(b))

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
		{"연결 워크트리의 .git 파일을 복사한 디렉토리", copied, false},
	} {
		got, err := WorktreeInRepo(tc.wt, common)
		if err != nil || got != tc.want {
			t.Errorf("%s: %v %v, 기대 %v", tc.name, got, err, tc.want)
		}
	}
}

// separate-git-dir 의 주 워크트리와 서브모듈 체크아웃은 .git 이 gitfile 이고 그 gitdir 이 공통 디렉토리 자신이다 - 딸린 것이다.
func TestWorktreeInRepoAcceptsAGitfileThatPointsAtTheCommonDir(t *testing.T) {
	base := realTemp(t)
	wt, gd := filepath.Join(base, "wt"), filepath.Join(base, "store.git")
	runGit(t, base, "init", "-q", "-b", "main", "--separate-git-dir", gd, wt)
	write(t, wt, "a.txt", "a\n")
	commit(t, wt, "첫")
	if got, err := WorktreeInRepo(wt, gd); err != nil || !got {
		t.Errorf("separate-git-dir 주 워크트리: %v %v", got, err)
	}

	sub := newRepo(t)
	write(t, sub, "s.txt", "s\n")
	commit(t, sub, "서브")
	sup := newRepo(t)
	write(t, sup, "y.txt", "y\n")
	commit(t, sup, "상위")
	runGit(t, sup, "-c", "protocol.file.allow=always", "submodule", "add", "-q", sub, "sub")
	common := strings.TrimSpace(runGit(t, filepath.Join(sup, "sub"), "rev-parse", "--path-format=absolute", "--git-common-dir"))
	if got, err := WorktreeInRepo(filepath.Join(sup, "sub"), common); err != nil || !got {
		t.Errorf("서브모듈 체크아웃(%s): %v %v", common, got, err)
	}
	// 그 서브모듈의 gitdir 은 상위 저장소의 것이 아니다.
	if got, err := WorktreeInRepo(filepath.Join(sup, "sub"), filepath.Join(sup, ".git")); err != nil || got {
		t.Errorf("서브모듈 체크아웃이 상위 저장소 소속으로 나왔다: %v %v", got, err)
	}
}

// filterRepo 는 *.txt 에 filter=evil 을 걸고 그 드라이버의 clean · process 를 표식 스크립트로 둔 저장소다(process 는 표식만 남기고 끝나
// git 이 실패로 본다). 추적 파일 하나는 stat 만 바뀌어 status · diff 가 내용을 견주려 한다. 표식 디렉토리를 낸다.
func filterRepo(t *testing.T, keys ...string) (repo, marks string) {
	t.Helper()
	repo = newRepo(t)
	marks = t.TempDir()
	write(t, repo, ".gitattributes", "*.txt filter=evil\n")
	write(t, repo, "a.txt", "a\n")
	commit(t, repo, "첫")
	tools := t.TempDir()
	for _, k := range keys {
		runGit(t, repo, "config", "filter.evil."+k, helperScript(t, tools, k, filepath.Join(marks, k), "cat"))
	}
	future := time.Now().Add(time.Minute)
	if err := os.Chtimes(filepath.Join(repo, "a.txt"), future, future); err != nil {
		t.Fatal(err)
	}
	return repo, marks
}

// 정책 Reader 는 filter 드라이버(clean · process)가 설정된 워크트리에서 status · diff 를 띄우지 않고 filter_driver 다 - 드라이버 프로그램은
// 한 번도 안 뜬다. 정책 없는 Reader 로 같은 읽기를 해 드라이버가 이 저장소에서 실제로 뜨는 것을 먼저 잰다.
func TestDevicePolicyRefusesWorktreesWithFilterDrivers(t *testing.T) {
	for _, key := range []string{"clean", "process"} {
		t.Run(key, func(t *testing.T) {
			deviceHome(t)
			repo, marks := filterRepo(t, key)
			plain := New(repo)
			plain.UncommittedPaths(ctxT(t), repo)
			plain.UncommittedDelta(ctxT(t), repo)
			if got := marksIn(t, marks); len(got) == 0 {
				t.Fatal("시험 준비가 닿지 않았다 - 정책 없는 Reader 의 status · diff 가 드라이버를 안 띄웠다")
			}
			clearMarks(t, marks)

			bin, calls := fakeGit(t, map[string]string{})
			r := New(repo, WithGitBinary(bin), WithDevicePolicy())
			paths, err := r.UncommittedPaths(ctxT(t), repo)
			if !errors.Is(err, ErrFilterDriver) || ReasonCode(err) != "filter_driver" || paths != nil {
				t.Fatalf("미커밋 경로: filter_driver 여야 한다, %v %v (%s)", paths, err, ReasonCode(err))
			}
			delta, err := r.UncommittedDelta(ctxT(t), repo)
			if !errors.Is(err, ErrFilterDriver) || delta != nil {
				t.Fatalf("미커밋 규모: filter_driver 여야 한다, %v %v", delta, err)
			}
			if got := marksIn(t, marks); len(got) != 0 {
				t.Fatalf("정책 Reader 가 filter 드라이버를 띄웠다: %v", got)
			}
			log := readLog(t, calls)
			if strings.Contains(log, " status ") || strings.Contains(log, " diff ") || strings.Count(log, "\n") != 2 {
				t.Fatalf("관문이 막았으면 git 은 설정 물음 둘만 떠야 한다:\n%s", log)
			}
			if strings.Contains(err.Error(), repo) {
				t.Errorf("오류 문구에 경로가 있다: %v", err)
			}
		})
	}
}

// 드라이버의 실효 값은 git 의 층 규칙(나중 층이 이긴다)으로 정한다: 전역 설정의 드라이버(git-lfs 설치 꼴)도 거절하고, 저장소가 그것을 빈
// 값으로 끄면 읽는다 - 그때 status 는 드라이버를 안 띄운다.
func TestDeviceFilterGuardFollowsConfigLayers(t *testing.T) {
	deviceHome(t)
	repo, marks := filterRepo(t)
	tools := t.TempDir()
	global := fmt.Sprintf("[filter \"evil\"]\n\tclean = %s\n", helperScript(t, tools, "gclean", filepath.Join(marks, "global-clean"), "cat"))
	if err := os.WriteFile(filepath.Join(os.Getenv("HOME"), ".gitconfig"), []byte(global), 0o644); err != nil {
		t.Fatal(err)
	}
	r := New(repo, WithDevicePolicy())
	if _, err := r.UncommittedPaths(ctxT(t), repo); !errors.Is(err, ErrFilterDriver) {
		t.Fatalf("전역 설정의 드라이버: filter_driver 여야 한다, %v", err)
	}
	runGit(t, repo, "config", "filter.evil.clean", "")
	if _, err := r.UncommittedPaths(ctxT(t), repo); err != nil {
		t.Fatalf("저장소가 빈 값으로 끈 드라이버: 읽어야 한다, %v", err)
	}
	if _, err := r.UncommittedDelta(ctxT(t), repo); err != nil {
		t.Fatalf("저장소가 빈 값으로 끈 드라이버(규모): 읽어야 한다, %v", err)
	}
	if got := marksIn(t, marks); len(got) != 0 {
		t.Fatalf("끈 드라이버가 떴다: %v", got)
	}
	// 정책 없는 Reader 는 관문이 없다(마운트 리더 동작 그대로) - 저장소에 실효 드라이버가 있어도 읽는다.
	runGit(t, repo, "config", "filter.evil.clean", helperScript(t, tools, "rclean", filepath.Join(marks, "repo-clean"), "cat"))
	if _, err := New(repo).UncommittedPaths(ctxT(t), repo); err != nil {
		t.Fatalf("정책 없는 Reader: %v", err)
	}
}

// 서브모듈의 설정(그 안의 filter 드라이버)은 상위 저장소의 관문이 못 본다 - 정책 Reader 의 status · diff 는 서브모듈 안에서 git 을 또
// 띄우지 않는다(--ignore-submodules=dirty). 서브모듈이 가리키는 커밋이 바뀐 것은 그대로 나온다.
func TestDevicePolicyDoesNotDescendIntoSubmodules(t *testing.T) {
	deviceHome(t)
	sub, _ := filterRepo(t)
	sup := newRepo(t)
	write(t, sup, "y.txt", "y\n")
	commit(t, sup, "상위")
	runGit(t, sup, "-c", "protocol.file.allow=always", "submodule", "add", "-q", sub, "sub")
	commit(t, sup, "서브모듈")
	marks, tools := t.TempDir(), t.TempDir()
	checkout := filepath.Join(sup, "sub")
	runGit(t, checkout, "config", "filter.evil.clean", helperScript(t, tools, "clean", filepath.Join(marks, "clean"), "cat"))
	touch := func() {
		future := time.Now().Add(2 * time.Minute)
		if err := os.Chtimes(filepath.Join(checkout, "a.txt"), future, future); err != nil {
			t.Fatal(err)
		}
	}
	touch()
	New(sup).UncommittedPaths(ctxT(t), sup)
	if got := marksIn(t, marks); len(got) == 0 {
		t.Fatal("시험 준비가 닿지 않았다 - 정책 없는 Reader 의 status 가 서브모듈의 드라이버를 안 띄웠다")
	}
	clearMarks(t, marks)
	touch()

	r := New(sup, WithDevicePolicy())
	if _, err := r.UncommittedPaths(ctxT(t), sup); err != nil {
		t.Fatal(err)
	}
	if _, err := r.UncommittedDelta(ctxT(t), sup); err != nil {
		t.Fatal(err)
	}
	if got := marksIn(t, marks); len(got) != 0 {
		t.Fatalf("정책 Reader 가 서브모듈 안의 드라이버를 띄웠다: %v", got)
	}
	// 서브모듈이 가리키는 커밋이 바뀌면 미커밋으로 나온다.
	write(t, checkout, "b.md", "b\n")
	commit(t, checkout, "서브 둘")
	paths, err := r.UncommittedPaths(ctxT(t), sup)
	if err != nil || !slices.Contains(paths, "sub") {
		t.Fatalf("서브모듈 커밋 바뀜이 빠졌다: %v %v", paths, err)
	}
}

// 서명 보이기(log.showSignature)가 켜진 저장소에서 정책 Reader 의 log(Ref · RemoteTip 의 reflog)는 서명 검증 프로그램(gpg.program)을 안
// 띄운다. 정책 없는 Reader 로 그 프로그램이 이 저장소에서 실제로 뜨는 것을 먼저 잰다.
func TestDevicePolicyDoesNotVerifySignatures(t *testing.T) {
	deviceHome(t)
	_, clone := remoteFixture(t)
	marks, tools := t.TempDir(), t.TempDir()
	// 원격 추적 ref 를 서명 머리를 단 커밋으로 옮긴다(받은 갱신 제목으로 - RemoteTip 이 증명까지 가게).
	raw := runGit(t, clone, "cat-file", "commit", "refs/remotes/origin/main")
	head, body, _ := strings.Cut(raw, "\n\n")
	signed := head + "\ngpgsig -----BEGIN PGP SIGNATURE-----\n \n iQ==\n -----END PGP SIGNATURE-----\n\n" + body
	cmd := exec.Command("git", "-C", clone, "hash-object", "-t", "commit", "-w", "--stdin")
	cmd.Stdin = strings.NewReader(signed)
	out, err := cmd.Output()
	if err != nil {
		t.Fatal(err)
	}
	sha := strings.TrimSpace(string(out))
	runGit(t, clone, "update-ref", "-m", "fetch origin: forced-update", "refs/remotes/origin/main", sha)
	runGit(t, clone, "update-ref", "refs/heads/main", sha)
	runGit(t, clone, "config", "log.showSignature", "true")
	runGit(t, clone, "config", "gpg.program", helperScript(t, tools, "gpg", filepath.Join(marks, "gpg"), "echo '[GNUPG:] GOODSIG X'; exit 0"))

	New(clone).Ref(ctxT(t), "main")
	if got := marksIn(t, marks); len(got) == 0 {
		t.Fatal("시험 준비가 닿지 않았다 - 정책 없는 Reader 의 log 가 서명 검증 프로그램을 안 띄웠다")
	}
	clearMarks(t, marks)

	r := New(clone, WithDevicePolicy())
	ref, err := r.Ref(ctxT(t), "main")
	if err != nil || ref.SHA != sha {
		t.Fatalf("Ref: %+v %v", ref, err)
	}
	tip, ok, err := r.RemoteTip(ctxT(t), "main")
	if err != nil || !ok || tip.SHA != sha {
		t.Fatalf("RemoteTip: %+v %v %v", tip, ok, err)
	}
	if got := marksIn(t, marks); len(got) != 0 {
		t.Fatalf("정책 Reader 가 서명 검증 프로그램을 띄웠다: %v", got)
	}
}

// 정책 Reader 의 stderr 는 상한을 넘어도 실패가 아니다 - 상한까지만 담고 나머지는 읽어 버리며(git 이 꽉 찬 파이프에 서지 않는다) stdout
// 결과를 그대로 낸다. 마운트 리더의 상한 있는 실행은 같은 넘침을 닫힌 실패로 둔다(동작 그대로).
func TestDeviceStderrFloodIsDroppedNotFailed(t *testing.T) {
	deviceHome(t)
	repo, _, _ := twoCommitRepo(t)
	write(t, repo, "new.txt", "n\n")
	real, err := exec.LookPath("git")
	if err != nil {
		t.Fatal(err)
	}
	// 1 MiB 의 경고를 stderr 로 쏟은 뒤 진짜 git 으로 넘긴다(파이프 버퍼보다 훨씬 크다 - 안 읽으면 여기서 선다).
	flood := fmt.Sprintf(`head -c 1048576 /dev/zero | tr '\000' w >&2; exec '%s' "$@"`, real)
	bin, _ := fakeGit(t, map[string]string{"status": flood, "rev-parse": flood})

	if _, _, err := New(repo, WithGitBinary(bin)).runCapped(ctxT(t), smallStdoutMax, "rev-parse", "HEAD"); !errors.Is(err, ErrStderrOverflow) {
		t.Fatalf("시험 준비가 닿지 않았다 - 마운트 리더의 상한 있는 실행은 stderr 넘침으로 실패해야 한다, %v", err)
	}

	r := New(repo, WithGitBinary(bin), WithDevicePolicy(), WithTimeout(20*time.Second))
	start := time.Now()
	paths, err := r.UncommittedPaths(ctxT(t), repo)
	if err != nil || !slices.Equal(paths, []string{"new.txt"}) {
		t.Fatalf("stderr 가 넘친 status: 결과를 내야 한다, %v %v", paths, err)
	}
	if el := time.Since(start); el > 10*time.Second {
		t.Fatalf("stderr 를 읽어 버리지 않고 %v 섰다", el)
	}
	out, stderr, err := r.runCapped(ctxT(t), smallStdoutMax, "rev-parse", "HEAD")
	if err != nil || len(strings.TrimSpace(string(out))) != 40 || len(stderr) != stderrMax {
		t.Fatalf("정책 Reader 의 상한 있는 실행: stdout %q, stderr %d 바이트(기대 %d), %v", out, len(stderr), stderrMax, err)
	}
}

// 정책 Reader 의 status 는 미추적 디렉토리를 그 안의 파일로 낸다 - 저장소가 status.showUntrackedFiles=no 여도 그렇다. 추적 파일 수정과
// 함께 나온다. 마운트 리더의 계약(디렉토리 하나 `새 폴더/`)은 그대로다.
func TestDeviceStatusListsUntrackedFilesNotDirectories(t *testing.T) {
	deviceHome(t)
	repo, _, _ := twoCommitRepo(t)
	write(t, repo, "a.txt", "a2\n")
	write(t, repo, "새 폴더/x.txt", "x\n")
	write(t, repo, "새 폴더/깊이/y.txt", "y\n")

	plain, err := New(repo).UncommittedPaths(ctxT(t), repo)
	if err != nil || !slices.Equal(plain, []string{"a.txt", "새 폴더/"}) {
		t.Fatalf("마운트 리더: %v %v", plain, err)
	}
	want := []string{"a.txt", "새 폴더/x.txt", "새 폴더/깊이/y.txt"}
	got, err := New(repo, WithDevicePolicy()).UncommittedPaths(ctxT(t), repo)
	slices.Sort(got)
	if err != nil || !slices.Equal(got, want) {
		t.Fatalf("정책 Reader: %v %v, 기대 %v", got, err, want)
	}
	runGit(t, repo, "config", "status.showUntrackedFiles", "no")
	got, err = New(repo, WithDevicePolicy()).UncommittedPaths(ctxT(t), repo)
	slices.Sort(got)
	if err != nil || !slices.Equal(got, want) {
		t.Fatalf("status.showUntrackedFiles=no 인 저장소: %v %v, 기대 %v", got, err, want)
	}
}

// 정책 Reader 의 diff 는 textconv 를 띄우지 않는다(외부 diff 없이 textconv 만 건 저장소 - 외부 diff 가 먼저 뜨면 textconv 는 안 닿는다).
func TestDevicePolicyDoesNotRunTextconv(t *testing.T) {
	deviceHome(t)
	repo := newRepo(t)
	marks, tools := t.TempDir(), t.TempDir()
	write(t, repo, ".gitattributes", "*.txt diff=conv\n")
	write(t, repo, "a.txt", "a\n")
	first := commit(t, repo, "첫")
	write(t, repo, "a.txt", "a2\n")
	second := commit(t, repo, "둘")
	runGit(t, repo, "config", "diff.conv.textconv", helperScript(t, tools, "conv", filepath.Join(marks, "textconv"), `cat "$1"`))
	if _, err := New(repo).run(ctxT(t), "", "diff", first, second, "--"); err != nil || len(marksIn(t, marks)) == 0 {
		t.Fatalf("시험 준비가 닿지 않았다 - 정책 없는 Reader 의 패치 diff 가 textconv 를 안 띄웠다(%v)", err)
	}
	clearMarks(t, marks)
	if _, err := New(repo, WithDevicePolicy()).run(ctxT(t), "", "diff", first, second, "--"); err != nil {
		t.Fatal(err)
	}
	if got := marksIn(t, marks); len(got) != 0 {
		t.Fatalf("정책 Reader 가 textconv 를 띄웠다: %v", got)
	}
}
