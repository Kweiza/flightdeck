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

func TestUpstreamConfigured(t *testing.T) {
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
		want bool
	}{
		{"설정 없음", nil, false},
		{"remote", rec("branch.main.remote", "up"), true},
		{"merge", rec("branch.main.merge", "refs/heads/trunk"), true},
		{"대소문자", rec("branch.main.Remote", "up"), true},
		{"값 없는 열쇠", []byte("branch.main.merge\x00"), true},
		{"다른 브랜치의 열쇠는 안 본다", rec("branch.main.x.remote", "evil"), false},
	} {
		if got := upstreamConfigured("main", tc.out); got != tc.want {
			t.Errorf("%s: %v, 기대 %v", tc.name, got, tc.want)
		}
	}
	if p := upstreamConfigPattern("a.b+c"); p != `^branch\.a\.b\+c\.(remote|merge)$` {
		t.Errorf("패턴이 이름의 메타 문자를 이스케이프하지 않았다: %s", p)
	}
}

func TestParseUpstream(t *testing.T) {
	line := func(f ...string) string { return strings.Join(f, "\x00") + "\x00\n" }
	for _, tc := range []struct {
		name, out        string
		remote, ref, why string
	}{
		{"정상", line("refs/heads/main", "refs/remotes/origin/main", "origin"), "origin", "refs/remotes/origin/main", ""},
		{"사용자 refspec", line("refs/heads/main", "refs/remotes/mirror/trunk", "up"), "up", "refs/remotes/mirror/trunk", ""},
		{"접두가 같은 다른 브랜치 레코드는 건너뛴다", line("refs/heads/main/x", "refs/remotes/evil/x", "evil") + line("refs/heads/main", "refs/remotes/origin/main", "origin"),
			"origin", "refs/remotes/origin/main", ""},
		{"레코드 없음", "", "", "", remoteNotTracking},
		{"원격 . (로컬 브랜치)", line("refs/heads/main", "refs/heads/main", "."), "", "", remoteNotTracking},
		{"refspec 이 refs/heads 로 받음", line("refs/heads/main", "refs/heads/upstream-main", "origin"), "", "", remoteNotTracking},
		{"upstream 빔(URL 원격)", line("refs/heads/main", "", ""), "", "", remoteNotTracking},
		{"원격 이름 빔", line("refs/heads/main", "refs/remotes/x/main", ""), "", "", remoteNotTracking},
		{"이름 꼴 밖", line("refs/heads/main", "refs/remotes/a*/main", "a"), "", "", remoteNotTracking},
		{"필드 수가 다름", "refs/heads/main\x00refs/remotes/origin/main\x00\n", "", "", remoteNotTracking},
	} {
		remote, ref, why := parseUpstream([]byte(tc.out), "refs/heads/main")
		if remote != tc.remote || ref != tc.ref || why != tc.why {
			t.Errorf("%s: (%q %q %q), 기대 (%q %q %q)", tc.name, remote, ref, why, tc.remote, tc.ref, tc.why)
		}
	}
}

// 원격에서 받은 갱신의 제목만 시각을 증명한다 - 아래 「받음」 쪽은 이 기기의 git 이 실제로 쓴 제목들이다.
func TestFetchedReflogSubject(t *testing.T) {
	for _, s := range []string{"fetch: fast-forward", "fetch -q: fast-forward", "fetch origin main: forced-update", "fetch --multiple --all: storing head",
		"pull: fast-forward", "pull -q --rebase: fast-forward", "clone: from /x", "update by push"} {
		if !fetchedReflogSubject(s) {
			t.Errorf("받은 갱신 %q 를 거절했다", s)
		}
	}
	for _, s := range []string{"", "update-ref", "branch: Created from HEAD", "fetcher: x", "pulled", "clone", "reset: moving to HEAD~1", "update by push x"} {
		if fetchedReflogSubject(s) {
			t.Errorf("받은 갱신이 아닌 %q 를 받았다", s)
		}
	}
}

func TestParseReflogTip(t *testing.T) {
	sha := strings.Repeat("a", 40)
	if s, at, subj, found, err := parseReflogTip([]byte(sha + "\x00origin/main@{1700000000}\x00fetch: fast-forward\x00\n")); err != nil || !found || s != sha ||
		!at.Equal(time.Unix(1_700_000_000, 0)) || subj != "fetch: fast-forward" {
		t.Fatalf("정상: %s %v %q %v %v", s, at, subj, found, err)
	}
	if _, _, _, found, err := parseReflogTip(nil); found || err != nil {
		t.Fatalf("빈 출력은 reflog 없음: %v %v", found, err)
	}
	for _, bad := range []string{sha + "\x00origin/main@{0}\x00x\x00", sha + "\x00origin/main\x00x\x00", "abc\x00x@{1}\x00x\x00",
		sha + "\x00x@{1}\x00x\x00extra\x00", sha + "\x00x@{1}\x00"} {
		if _, _, _, _, err := parseReflogTip([]byte(bad)); err == nil {
			t.Errorf("꼴이 다른 출력 %q 를 받았다", bad)
		}
	}
}

// upstream 이 있으면 추적 ref 는 git 이 낸 upstream 이다 - 원격의 fetch refspec 이 정한 자리(refs/remotes/mirror/…)를 손으로 짓지 않는다.
func TestRemoteTipFollowsTheUpstreamGitReports(t *testing.T) {
	up, clone := remoteFixture(t)
	runGit(t, clone, "config", "--replace-all", "remote.origin.fetch", "+refs/heads/*:refs/remotes/mirror/*")
	write(t, up, "m3.txt", "m\n")
	commit(t, up, "main 셋")
	runGitAt(t, t0+30, clone, "fetch", "-q", "origin")
	mirror := revParse(t, clone, "refs/remotes/mirror/main")
	if mirror == revParse(t, clone, "refs/remotes/origin/main") {
		t.Fatal("준비: mirror 와 origin 끝이 같으면 이 시험이 아무것도 못 가른다")
	}
	tip, ok := remoteTip(t, clone, "main")
	if !ok || tip.Remote != "origin" || tip.Ref != "refs/remotes/mirror/main" || tip.SHA != mirror || !tip.FetchedAt.Equal(time.Unix(t0+30, 0)) {
		t.Fatalf("upstream(refs/remotes/mirror/main)을 읽어야 한다: %+v %v", tip, ok)
	}
}

// reflog 항목이 지금 끝을 가리켜도 원격에서 받은 갱신이 아니면(update-ref) 시각을 증명하지 않는다. push 가 옮긴 것은 증명한다.
func TestRemoteTipProvesOnlyFetchedUpdates(t *testing.T) {
	t.Run("update-ref 로 옮김", func(t *testing.T) {
		_, clone := remoteFixture(t)
		old := revParse(t, clone, "refs/remotes/origin/main~1")
		runGit(t, clone, "update-ref", "-m", "손으로", "refs/remotes/origin/main", old)
		if tip, ok := remoteTip(t, clone, "main"); ok {
			t.Fatalf("update-ref 가 옮긴 끝을 증명했다: %+v", tip)
		}
	})
	t.Run("push", func(t *testing.T) {
		up, clone := remoteFixture(t)
		runGit(t, up, "config", "receive.denyCurrentBranch", "ignore")
		runGit(t, clone, "merge", "-q", "--ff-only", "origin/main")
		write(t, clone, "p.txt", "p\n")
		pushed := commit(t, clone, "push")
		runGitAt(t, t0+90, clone, "push", "-q", "origin", "main")
		tip, ok := remoteTip(t, clone, "main")
		if !ok || tip.SHA != pushed || !tip.FetchedAt.Equal(time.Unix(t0+90, 0)) {
			t.Fatalf("push 가 옮긴 끝: %+v %v", tip, ok)
		}
	})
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
