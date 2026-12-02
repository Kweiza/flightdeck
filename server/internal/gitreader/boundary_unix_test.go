//go:build unix

package gitreader

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/kweiza/flightdeck/internal/model"
)

// 신뢰 경계(boundary)를 이 저장소를 여는 **모든 새 읽기 입구**에서 잰다: 저장소 밖을 가리키는 꼴마다 입구 여섯이 모두 repo_outside 로
// 거절하고, 거절 전에 띄운 git 은 배치를 묻는 rev-parse 뿐이다(ref · 개체 · 워크트리를 읽는 git 을 안 띄운다). 원격 가져오기는 실제
// 부분 클론(빠진 개체가 있는 file:// 클론)에서 원격 쪽 흔적(upload-pack 호출 기록)으로 잰다.

// newEntry 는 입구 하나를 부르는 함수다. c 는 그 저장소 형식의 전체 OID 다(밖을 가리키는 저장소면 거절이 먼저라 실재하지 않아도 된다).
type newEntry struct {
	name string
	call func(ctx context.Context, r *Reader, c string) error
}

var newEntries = []newEntry{
	{"BranchTip", func(ctx context.Context, r *Reader, _ string) error { _, err := r.BranchTip(ctx, "main"); return err }},
	{"TreeFacts", func(ctx context.Context, r *Reader, c string) error {
		_, err := r.TreeFacts(ctx, c, []string{"a/b"})
		return err
	}},
	{"RenamedPaths", func(ctx context.Context, r *Reader, c string) error { _, err := r.RenamedPaths(ctx, c, c); return err }},
	{"BoundedWorktrees", func(ctx context.Context, r *Reader, _ string) error { _, err := r.BoundedWorktrees(ctx); return err }},
	{"BoundedAncestry", func(ctx context.Context, r *Reader, c string) error {
		_, err := r.BoundedAncestry(ctx, c, c)
		return err
	}},
	{"BoundedMergeBase", func(ctx context.Context, r *Reader, c string) error {
		_, err := r.BoundedMergeBase(ctx, c, c)
		return err
	}},
}

// realTemp 는 심볼릭 링크를 푼 임시 디렉토리다(macOS 의 /tmp 는 링크다).
func realTemp(t *testing.T) string {
	t.Helper()
	d, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	return d
}

func mkdirs(t *testing.T, ps ...string) {
	t.Helper()
	for _, p := range ps {
		if err := os.MkdirAll(p, 0o755); err != nil {
			t.Fatal(err)
		}
	}
}

func writeFile(t *testing.T, p, content string) {
	t.Helper()
	if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

// wantRefusedByEveryEntry 는 입구마다 code 로 거절하는지, 그 전에 띄운 git 이 배치 rev-parse 뿐인지 잰다.
func wantRefusedByEveryEntry(t *testing.T, repo, c, code string) {
	t.Helper()
	for _, e := range newEntries {
		bin, logPath := fakeGit(t, nil)
		err := e.call(ctxT(t), New(repo, WithGitBinary(bin)), c)
		wantTreeErr(t, err, code, e.name)
		for _, line := range strings.Split(strings.TrimSpace(readLog(t, logPath)), "\n") {
			if !strings.Contains(line, "rev-parse --git-dir") {
				t.Fatalf("%s: 거절 전에 다른 git 을 띄웠다: %q", e.name, line)
			}
		}
	}
}

// 저장소 밖을 가리키는 꼴마다 새 입구 여섯이 모두 거절한다. 같은 꼴이라도 안을 가리키면 읽는다(전부 거절하는 검사가 아니다).
func TestEveryNewEntryRefusesARepoThatReachesOutside(t *testing.T) {
	other, oc, _ := twoCommitRepo(t)
	otherObjects := filepath.Join(other, ".git", "objects")
	fresh := func(t *testing.T) (repo, c, objects string) {
		repo = newRepo(t)
		write(t, repo, "a/b", "x\n")
		c = commit(t, repo, "첫")
		return repo, c, filepath.Join(repo, ".git", "objects")
	}
	alternates := func(t *testing.T, objects, content string) {
		writeFile(t, filepath.Join(objects, "info", "alternates"), content)
	}

	t.Run("절대경로 alternates", func(t *testing.T) {
		repo, c, objects := fresh(t)
		alternates(t, objects, otherObjects+"\n")
		wantRefusedByEveryEntry(t, repo, oc, model.TreeErrOutside)
		wantRefusedByEveryEntry(t, repo, c, model.TreeErrOutside)
	})
	t.Run("상대 alternates", func(t *testing.T) {
		repo, c, objects := fresh(t)
		rel, err := filepath.Rel(objects, otherObjects)
		if err != nil || !strings.HasPrefix(rel, "..") {
			t.Fatalf("상대 경로 %q %v", rel, err)
		}
		alternates(t, objects, rel+"\n")
		wantRefusedByEveryEntry(t, repo, c, model.TreeErrOutside)
		// 안을 가리키는 상대 alternates 는 읽는다.
		mkdirs(t, filepath.Join(repo, ".git", "extra-objects"))
		alternates(t, objects, "../extra-objects\n")
		if _, err := New(repo).TreeFacts(ctxT(t), c, nil); err != nil {
			t.Fatalf("안을 가리키는 상대 alternates: %v", err)
		}
	})
	t.Run("심볼릭 링크 뒤의 ..", func(t *testing.T) {
		// 글자로 먼저 정리하면 objects/lnk/../objs = objects/objs(안)이지만, git 은 이어 붙인 뒤 실경로를 푼다 - lnk 가 가리키는 곳의
		// 부모(밖)의 objs 를 읽는다.
		repo, c, objects := fresh(t)
		outside := realTemp(t)
		mkdirs(t, filepath.Join(outside, "a", "b"), filepath.Join(outside, "a", "objs"), filepath.Join(objects, "objs"))
		if err := os.Symlink(filepath.Join(outside, "a", "b"), filepath.Join(objects, "lnk")); err != nil {
			t.Fatal(err)
		}
		alternates(t, objects, "lnk/../objs\n")
		wantRefusedByEveryEntry(t, repo, c, model.TreeErrOutside)
	})
	t.Run("alternates 의 alternates", func(t *testing.T) {
		repo, c, objects := fresh(t)
		inner := filepath.Join(repo, ".git", "inner-objects")
		mkdirs(t, filepath.Join(inner, "info"))
		alternates(t, objects, inner+"\n")
		alternates(t, inner, otherObjects+"\n")
		wantRefusedByEveryEntry(t, repo, c, model.TreeErrOutside)
	})
	t.Run(".git 파일이 밖의 gitdir", func(t *testing.T) {
		repo := filepath.Join(realTemp(t), "wt")
		mkdirs(t, repo)
		writeFile(t, filepath.Join(repo, ".git"), "gitdir: "+filepath.Join(other, ".git")+"\n")
		wantRefusedByEveryEntry(t, repo, oc, model.TreeErrOutside)
	})
	t.Run("공통 디렉토리가 밖", func(t *testing.T) {
		// 링크된 워크트리의 gitdir 은 안(wt/gd)에 두고 commondir 만 밖의 저장소를 가리킨다.
		wt := filepath.Join(realTemp(t), "wt")
		runGit(t, other, "worktree", "add", "-q", "--detach", wt, oc)
		gd := filepath.Join(wt, "gd")
		if err := os.Rename(filepath.Join(other, ".git", "worktrees", "wt"), gd); err != nil {
			t.Fatal(err)
		}
		writeFile(t, filepath.Join(wt, ".git"), "gitdir: "+gd+"\n")
		writeFile(t, filepath.Join(gd, "commondir"), filepath.Join(other, ".git")+"\n")
		if got := strings.TrimSpace(runGit(t, wt, "rev-parse", "--git-dir")); got != gd {
			t.Fatalf("고정물: gitdir %q - %q 여야 한다", got, gd)
		}
		wantRefusedByEveryEntry(t, wt, oc, model.TreeErrOutside)
	})
	t.Run("FIFO alternates", func(t *testing.T) {
		// 쓰는 쪽 없는 FIFO 는 그냥 열면 영영 선다 - 열기 전에 거절하고 멈추지 않는다.
		repo, c, objects := fresh(t)
		if err := syscall.Mkfifo(filepath.Join(objects, "info", "alternates"), 0o644); err != nil {
			t.Fatal(err)
		}
		done := make(chan error, 1)
		go func() { _, err := New(repo).TreeFacts(ctxT(t), c, nil); done <- err }()
		select {
		case err := <-done:
			wantTreeErr(t, err, model.TreeErrOutside, "FIFO alternates")
			if !strings.Contains(err.Error(), "일반 파일이 아니다") {
				t.Fatalf("열기 전(Lstat)에 거절하지 않았다: %v", err)
			}
		case <-time.After(10 * time.Second):
			t.Fatal("FIFO alternates 에서 섰다")
		}
		wantRefusedByEveryEntry(t, repo, c, model.TreeErrOutside)
	})
	t.Run("FIFO 열기는 막히지 않는다", func(t *testing.T) {
		// Lstat 과 열기 사이에 FIFO 로 바뀌어도 열기가 서지 않는다(둘째 겹) - 연 뒤의 재기(fstat)가 거절한다.
		p := filepath.Join(realTemp(t), "fifo")
		if err := syscall.Mkfifo(p, 0o644); err != nil {
			t.Fatal(err)
		}
		done := make(chan error, 1)
		go func() {
			f, err := openNonBlocking(p)
			if err == nil {
				f.Close()
			}
			done <- err
		}()
		select {
		case err := <-done:
			if err != nil {
				t.Fatalf("막히지 않는 열기: %v", err)
			}
		case <-time.After(10 * time.Second):
			t.Fatal("쓰는 쪽 없는 FIFO 열기에서 섰다")
		}
	})
	t.Run("심볼릭 링크 alternates 파일", func(t *testing.T) {
		repo, c, objects := fresh(t)
		target := filepath.Join(realTemp(t), "alts")
		writeFile(t, target, "# 비었다\n")
		if err := os.Symlink(target, filepath.Join(objects, "info", "alternates")); err != nil {
			t.Fatal(err)
		}
		wantRefusedByEveryEntry(t, repo, c, model.TreeErrOutside)
	})
}

// 빠진 개체가 있는 진짜 부분 클론(file:// 원격, 나무를 안 받은 클론)에서 새 입구는 원격 접속을 시작하지 않는다. 원격 접속은 원격
// upload-pack 대역이 남기는 기록으로 센다 - 끝에 막지 않은 git 으로 같은 개체를 읽어 그 기록이 실제로 남는지(고정물이 닿는지)도 잰다.
// GIT_NO_LAZY_FETCH 를 안 듣는 판(2.44)으로 꾸민 git 은 개체를 읽기 전에 lazy_fetch_unguarded 다.
func TestNewEntriesNeverStartARemoteFetchOnAPartialClone(t *testing.T) {
	if maj, min, ok := parseGitVersion(runGit(t, t.TempDir(), "version")); !lazyFetchGuarded(maj, min, ok) {
		t.Skipf("이 기계의 git(%d.%d)은 GIT_NO_LAZY_FETCH 를 못 듣는다", maj, min)
	}
	base := realTemp(t)
	src := filepath.Join(base, "src")
	mkdirs(t, src)
	runGit(t, src, "init", "-q", "-b", "main", ".")
	write(t, src, "d/a", "a\n")
	commit(t, src, "첫")
	runGit(t, src, "config", "uploadpack.allowFilter", "true")
	clone := filepath.Join(base, "clone.git")
	runGit(t, base, "clone", "-q", "--bare", "--filter=tree:0", "file://"+src, clone)
	hits := filepath.Join(base, "hits")
	trace := filepath.Join(base, "upload-pack")
	if err := os.WriteFile(trace, []byte("#!/bin/sh\necho hit >> '"+hits+"'\nexec git upload-pack \"$@\"\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	runGit(t, clone, "config", "remote.origin.uploadpack", trace)
	c := strings.TrimSpace(runGit(t, clone, "rev-parse", "HEAD"))
	contacted := func() bool {
		_, err := os.Stat(hits)
		return err == nil
	}

	if _, err := New(clone).TreeFacts(ctxT(t), c, []string{"d/a"}); err == nil {
		t.Fatal("나무가 빠진 커밋을 읽었다 - 원격에서 가져왔다는 뜻이다")
	}
	if tip, err := New(clone).BranchTip(ctxT(t), "main"); err != nil || tip != c {
		t.Fatalf("BranchTip: %q %v", tip, err)
	}
	if contacted() {
		t.Fatal("새 입구가 원격 접속을 시작했다")
	}

	oldGit, _ := fakeGit(t, map[string]string{"version": "echo 'git version 2.44.0'; exit 0"})
	for _, e := range newEntries {
		wantTreeErr(t, e.call(ctxT(t), New(clone, WithGitBinary(oldGit)), c), model.TreeErrLazyFetch, "2.44 + 부분 클론 "+e.name)
	}
	if contacted() {
		t.Fatal("옛 판 git 으로 원격 접속을 시작했다")
	}

	// 고정물이 닿는가: 막지 않은 git 은 같은 나무를 원격에서 가져온다.
	cmd := exec.Command("git", "-C", clone, "ls-tree", c)
	if out, err := cmd.CombinedOutput(); err != nil || !contacted() {
		t.Fatalf("막지 않은 읽기가 원격에 닿지 않았다(고정물이 빠진 개체를 안 만든다): %v\n%s", err, out)
	}
}
