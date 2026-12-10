//go:build unix

package gitreader

import (
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

// 원격 끝(RemoteTip) · 뿌리 커밋(RootCommits)을 실물 git 으로 잰다. reflog 시각은 GIT_COMMITTER_DATE 로 정해 둔다 - 그래야 「다른 ref
// 만 받은 fetch」의 시각이 이 ref 의 시각과 초 단위로 갈린다.

// runGitAt 은 커미터 시각을 sec(유닉스 초)로 고정해 준비용 git 을 부른다(reflog 항목의 시각이 이 값이다).
func runGitAt(t *testing.T, sec int64, dir string, args ...string) {
	t.Helper()
	full := append([]string{"-C", dir, "-c", "user.name=fd test", "-c", "user.email=fd@test.invalid", "-c", "commit.gpgsign=false"}, args...)
	cmd := exec.Command("git", full...)
	date := time.Unix(sec, 0).UTC().Format(time.RFC3339)
	cmd.Env = append(os.Environ(), "GIT_COMMITTER_DATE="+date, "GIT_AUTHOR_DATE="+date)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("준비용 git %v 실패: %v\n%s", args, err, out)
	}
}

func revParse(t *testing.T, repo, rev string) string {
	t.Helper()
	return strings.TrimSpace(runGit(t, repo, "rev-parse", rev))
}

// remoteFixture 는 원격 저장소(main · trunk 가 서로 다른 커밋)와 그 클론을 만든다. 클론 직후에는 원격 추적 ref 의 reflog 가 없다 -
// 원격에 커밋을 하나씩 더하고 t0 시각에 fetch 해 main · trunk 의 reflog 를 만든다.
const t0 = int64(1_700_000_000)

func remoteFixture(t *testing.T) (up, clone string) {
	t.Helper()
	up = newRepo(t)
	write(t, up, "a.txt", "a\n")
	commit(t, up, "뿌리")
	runGit(t, up, "branch", "trunk")
	write(t, up, "m.txt", "m\n")
	commit(t, up, "main 만")
	clone = filepath.Join(filepath.Dir(up), "clone")
	runGit(t, filepath.Dir(up), "clone", "-q", up, clone)
	write(t, up, "m2.txt", "m\n")
	commit(t, up, "main 둘")
	runGit(t, up, "checkout", "-q", "trunk")
	write(t, up, "t.txt", "t\n")
	commit(t, up, "trunk 만")
	runGit(t, up, "checkout", "-q", "main")
	runGitAt(t, t0, clone, "fetch", "-q", "origin")
	return up, clone
}

func remoteTip(t *testing.T, repo, branch string) (RemoteTip, bool) {
	t.Helper()
	deviceHome(t)
	tip, ok, err := New(repo, WithDevicePolicy()).RemoteTip(ctxT(t), branch)
	if err != nil {
		t.Fatalf("RemoteTip(%s): %v", branch, err)
	}
	return tip, ok
}

func TestRemoteTipProvesTheTrackingRefWithItsReflog(t *testing.T) {
	t.Run("upstream 설정 없음 - origin/<같은 이름>", func(t *testing.T) {
		_, clone := remoteFixture(t)
		runGit(t, clone, "branch", "--unset-upstream", "main")
		tip, ok := remoteTip(t, clone, "main")
		if !ok || tip.Remote != "origin" || tip.Ref != "refs/remotes/origin/main" || tip.SHA != revParse(t, clone, "refs/remotes/origin/main") ||
			!tip.FetchedAt.Equal(time.Unix(t0, 0)) {
			t.Fatalf("%+v %v", tip, ok)
		}
	})
	t.Run("다른 원격", func(t *testing.T) {
		up, clone := remoteFixture(t)
		second := filepath.Join(filepath.Dir(up), "second")
		runGit(t, filepath.Dir(up), "clone", "-q", "--bare", up, second)
		runGit(t, clone, "remote", "add", "second", second)
		runGitAt(t, t0+7, clone, "fetch", "-q", "second")
		runGit(t, clone, "config", "branch.main.remote", "second")
		tip, ok := remoteTip(t, clone, "main")
		if !ok || tip.Remote != "second" || tip.Ref != "refs/remotes/second/main" || !tip.FetchedAt.Equal(time.Unix(t0+7, 0)) {
			t.Fatalf("%+v %v", tip, ok)
		}
	})
	t.Run("로컬과 다른 이름의 upstream", func(t *testing.T) {
		_, clone := remoteFixture(t)
		runGit(t, clone, "config", "branch.main.merge", "refs/heads/trunk")
		tip, ok := remoteTip(t, clone, "main")
		trunk := revParse(t, clone, "refs/remotes/origin/trunk")
		if trunk == revParse(t, clone, "refs/remotes/origin/main") {
			t.Fatal("준비: trunk 와 main 끝이 같으면 이 시험이 아무것도 못 가른다")
		}
		if !ok || tip.Ref != "refs/remotes/origin/trunk" || tip.SHA != trunk {
			t.Fatalf("upstream 의 merge 이름(trunk)을 읽어야 한다: %+v %v", tip, ok)
		}
	})
	t.Run("다른 ref 만 받은 fetch 는 이 ref 의 시각을 안 바꾼다", func(t *testing.T) {
		up, clone := remoteFixture(t)
		runGit(t, up, "checkout", "-q", "trunk")
		write(t, up, "t2.txt", "t\n")
		commit(t, up, "trunk 둘")
		runGitAt(t, t0+500, clone, "fetch", "-q", "origin", "trunk")
		tip, ok := remoteTip(t, clone, "main")
		if !ok || !tip.FetchedAt.Equal(time.Unix(t0, 0)) {
			t.Fatalf("main 의 시각은 main 을 받은 때(t0)다: %+v %v", tip, ok)
		}
		if fi, err := os.Stat(filepath.Join(clone, ".git", "FETCH_HEAD")); err != nil || !fi.ModTime().After(time.Unix(t0+500, 0)) {
			t.Fatalf("준비: FETCH_HEAD 는 나중 fetch 의 것이어야 한다(%v)", err)
		}
	})
}

func TestRemoteTipRefusesWhatItCannotProve(t *testing.T) {
	t.Run("reflog 끔", func(t *testing.T) {
		up := newRepo(t)
		write(t, up, "a.txt", "a\n")
		commit(t, up, "뿌리")
		clone := filepath.Join(filepath.Dir(up), "clone")
		runGit(t, filepath.Dir(up), "clone", "-q", up, clone)
		runGit(t, clone, "config", "core.logAllRefUpdates", "false")
		write(t, up, "b.txt", "b\n")
		commit(t, up, "둘")
		runGit(t, clone, "fetch", "-q")
		if tip, ok := remoteTip(t, clone, "main"); ok {
			t.Fatalf("reflog 가 없는데 시각을 냈다: %+v", tip)
		}
	})
	t.Run("reflog 의 새 sha 가 지금 끝이 아님", func(t *testing.T) {
		_, clone := remoteFixture(t)
		if _, ok := remoteTip(t, clone, "main"); !ok {
			t.Fatal("준비: 손대기 전에는 증명돼야 한다")
		}
		old := revParse(t, clone, "refs/remotes/origin/main~1")
		writeFile(t, filepath.Join(clone, ".git", "refs", "remotes", "origin", "main"), old+"\n") // reflog 없이 ref 만 옮긴다
		if tip, ok := remoteTip(t, clone, "main"); ok {
			t.Fatalf("reflog 가 다른 끝을 가리키는데 시각을 냈다: %+v", tip)
		}
	})
	for _, tc := range []struct{ name, key, val string }{
		{"추적 ref 가 심볼릭", "branch.main.merge", "refs/heads/HEAD"},
		{"추적 ref 없음", "branch.main.merge", "refs/heads/nosuch"},
		{"원격이 .", "branch.main.remote", "."},
		{"원격이 URL", "branch.main.remote", "https://example.invalid/x.git"},
		{"merge 가 refs/heads 밖", "branch.main.merge", "refs/tags/v1"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, clone := remoteFixture(t)
			runGit(t, clone, "config", tc.key, tc.val)
			if tip, ok := remoteTip(t, clone, "main"); ok {
				t.Fatalf("증명 못 하는데 ok: %+v", tip)
			}
		})
	}
	t.Run("브랜치 이름 꼴 밖은 git 전에 거절", func(t *testing.T) {
		_, clone := remoteFixture(t)
		r := New(clone, WithDevicePolicy())
		if _, _, err := r.RemoteTip(ctxT(t), "ma*n"); err == nil || ReasonCode(err) != "invalid_input" || r.Execs() != 0 {
			t.Fatalf("%v (%s), Execs %d", err, ReasonCode(err), r.Execs())
		}
	})
}

func TestTrackingRef(t *testing.T) {
	rec := func(kv ...string) []byte {
		var b strings.Builder
		for i := 0; i < len(kv); i += 2 {
			b.WriteString(kv[i] + "\n" + kv[i+1] + "\x00")
		}
		return []byte(b.String())
	}
	for _, tc := range []struct {
		name, branch     string
		out              []byte
		remote, ref, why string
	}{
		{"설정 없음", "main", nil, "origin", "refs/remotes/origin/main", ""},
		{"다른 이름", "main", rec("branch.main.remote", "up", "branch.main.merge", "refs/heads/trunk"), "up", "refs/remotes/up/trunk", ""},
		{"원격은 마지막 · merge 는 첫 값", "main", rec("branch.main.remote", "a", "branch.main.merge", "refs/heads/x", "branch.main.merge", "refs/heads/y", "branch.main.remote", "b"),
			"b", "refs/remotes/b/x", ""},
		{"다른 브랜치의 열쇠는 안 본다", "main", rec("branch.main.x.remote", "evil"), "origin", "refs/remotes/origin/main", ""},
		{"원격 .", "main", rec("branch.main.remote", "."), "", "", remoteNotTracking},
		{"원격 URL", "main", rec("branch.main.remote", "git@host:x.git"), "", "", remoteNotTracking},
		{"merge 가 태그", "main", rec("branch.main.merge", "refs/tags/v1"), "", "", remoteNotTracking},
		{"merge 이름에 글롭", "main", rec("branch.main.merge", "refs/heads/a*"), "", "", remoteNotTracking},
	} {
		remote, ref, why := trackingRef(tc.branch, tc.out)
		if remote != tc.remote || ref != tc.ref || why != tc.why {
			t.Errorf("%s: (%q %q %q), 기대 (%q %q %q)", tc.name, remote, ref, why, tc.remote, tc.ref, tc.why)
		}
	}
	if p := upstreamConfigPattern("a.b+c"); p != `^branch\.a\.b\+c\.(remote|merge)$` {
		t.Errorf("패턴이 이름의 메타 문자를 이스케이프하지 않았다: %s", p)
	}
}

func TestParseReflogTip(t *testing.T) {
	sha := strings.Repeat("a", 40)
	if s, at, found, err := parseReflogTip([]byte(sha + "\x00origin/main@{1700000000}\x00\n")); err != nil || !found || s != sha || !at.Equal(time.Unix(1_700_000_000, 0)) {
		t.Fatalf("정상: %s %v %v %v", s, at, found, err)
	}
	if _, _, found, err := parseReflogTip(nil); found || err != nil {
		t.Fatalf("빈 출력은 reflog 없음: %v %v", found, err)
	}
	for _, bad := range []string{sha + "\x00origin/main@{0}\x00", sha + "\x00origin/main\x00", "abc\x00x@{1}\x00", sha + "\x00x@{1}\x00extra\x00"} {
		if _, _, _, err := parseReflogTip([]byte(bad)); err == nil {
			t.Errorf("꼴이 다른 출력 %q 를 받았다", bad)
		}
	}
}

func TestRootCommits(t *testing.T) {
	deviceHome(t)
	repo := newRepo(t)
	r := New(repo, WithDevicePolicy())
	got, err := r.RootCommits(ctxT(t), "HEAD")
	if err != nil || got == nil || len(got) != 0 {
		t.Fatalf("커밋 없는 저장소: 빈 목록이어야 한다, %v %v", got, err)
	}

	write(t, repo, "a.txt", "a\n")
	one := commit(t, repo, "뿌리 하나")
	runGit(t, repo, "checkout", "-q", "--orphan", "other")
	runGit(t, repo, "rm", "-q", "-rf", ".")
	write(t, repo, "b.txt", "b\n")
	two := commit(t, repo, "뿌리 둘")
	runGit(t, repo, "checkout", "-q", "main")
	runGit(t, repo, "merge", "-q", "--allow-unrelated-histories", "-m", "합침", "other")

	got, err = r.RootCommits(ctxT(t), "HEAD")
	want := []string{one, two}
	slices.Sort(want)
	if err != nil || !slices.Equal(got, want) {
		t.Fatalf("뿌리 둘: %v %v, 기대 %v", got, err, want)
	}
	raw := strings.Fields(runGit(t, repo, "rev-list", "--max-parents=0", "HEAD"))
	slices.Sort(raw)
	if !slices.Equal(got, raw) {
		t.Fatalf("rev-list 의 답 %v 과 다르다: %v", raw, got)
	}
	if got, err := r.RootCommits(ctxT(t), one); err != nil || !slices.Equal(got, []string{one}) {
		t.Fatalf("한쪽 뿌리에서: %v %v", got, err)
	}

	if got, err := parseRootCommits([]byte("b\n\n" + strings.Repeat("b", 40) + "\n")); err == nil {
		t.Fatalf("전체 OID 가 아닌 줄을 받았다: %v", got)
	}
	a, b := strings.Repeat("a", 40), strings.Repeat("b", 40)
	if got, err := parseRootCommits([]byte(b + "\n\n" + a + "\n" + b + "\n")); err != nil || !slices.Equal(got, []string{a, b}) {
		t.Fatalf("정렬 · 중복 제거: %v %v", got, err)
	}
}
