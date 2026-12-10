package observe

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/kweiza/flightdeck/internal/gitreader"
	"github.com/kweiza/flightdeck/internal/model"
)

// filter 드라이버 때문에 안 읽은 미커밋 축은 git_failed 가 아니라 filter_driver 로 서버에 간다.
func TestFilterDriverAxisTravelsAsItsOwnReason(t *testing.T) {
	o, g, s, _ := newObs(t)
	g.uncErr = gitreader.ErrFilterDriver
	if r := once(o, Options{}); !r.Sent() {
		t.Fatal(r)
	}
	for _, w := range s.last(t).Worktrees.V {
		if w.Uncommitted.Set || w.Errors["uncommitted"] != ErrFilterDriver {
			t.Fatalf("미커밋 축 %+v errors %v", w.Uncommitted, w.Errors)
		}
	}
}

// 워크트리 수는 목록 직후에 잰다: 상한을 넘으면 워크트리마다 git 을 돌지 않는다(목록 한 번뿐).
func TestTooManyWorktreesStopsRightAfterTheList(t *testing.T) {
	o, g, s, _ := newObs(t)
	g.wts = nil
	for i := range model.ObsWorktreesMax + 1 {
		g.wts = append(g.wts, gitreader.Worktree{Path: "/w/" + sha(i)[:8], HEAD: sha(1)})
	}
	r := once(o, Options{})
	if r.Skip != SkipTooManyWorktrees || r.GitExecs != 1 || s.puts() != 0 {
		t.Fatalf("%+v put %d", r, s.puts())
	}
}

// 같은 경로에 다른 저장소를 다시 클론했다: 지금 읽은 뿌리 커밋이 묶기의 지문 · 지난 관측의 지문과 겹치지 않으면 워크트리 채집 전에 멈추고
// PUT 0. 겹마다 따로 잰다.
func TestRecloneAtTheSamePathSendsNothing(t *testing.T) {
	t.Run("묶기 지문", func(t *testing.T) {
		o, g, s, _ := newObs(t)
		tg := testTarget()
		tg.Fingerprint = []string{sha(999)}
		r := o.Once(context.Background(), tg, "cmd:observe", Options{})
		if r.Skip != SkipRepoChanged || s.puts() != 0 || g.Execs() != 3 {
			t.Fatalf("%+v put %d git %d", r, s.puts(), g.Execs())
		}
	})
	t.Run("지난 관측 지문", func(t *testing.T) {
		o, g, s, _ := newObs(t)
		putState(t, o, func(rs *RepoState) { rs.Fingerprint = []string{sha(999)} })
		r := once(o, Options{})
		if r.Skip != SkipRepoChanged || s.puts() != 0 || g.Execs() != 3 {
			t.Fatalf("%+v put %d git %d", r, s.puts(), g.Execs())
		}
	})
	t.Run("겹치면 지금 뿌리를 싣는다", func(t *testing.T) {
		o, g, s, _ := newObs(t)
		g.roots = []string{sha(100), sha(101)}
		tg := testTarget()
		tg.Fingerprint = []string{sha(100)}
		if r := o.Once(context.Background(), tg, "cmd:observe", Options{}); !r.Sent() {
			t.Fatal(r)
		}
		if fp := s.last(t).RepoFingerprint; !slices.Equal(fp, []string{sha(100), sha(101)}) {
			t.Fatalf("보낸 지문 %v", fp)
		}
	})
}

// 원격 끝 증명은 한 술어(ProvenRemote): 인코딩이 원격 셋을 빼면 기본 브랜치 나무도 로컬 끝에서 읽는다.
func TestProvenRemoteIsOnePredicate(t *testing.T) {
	o, g, s, _ := newObs(t)
	s.reply = func([]byte) Reply {
		return okReply(model.ObservationResult{Accepted: true, Want: &model.ObsWantOut{TreePaths: []string{"web"}}})
	}
	once(o, Options{})
	g.remote = &gitreader.RemoteTip{Remote: "origin", SHA: sha(7)} // 시각을 증명하지 못했다
	if r := once(o, Options{}); !r.Sent() {
		t.Fatal(r)
	}
	b := s.last(t).DefaultBranch.V
	if b.Remote != nil || !b.Tree.Has() || b.Tree.V.Commit != sha(1) {
		t.Fatalf("원격 %+v 나무 커밋 %s", b.Remote, b.Tree.V.Commit)
	}
}

// 인코딩도 채집 기한 안이다: 끝난 ctx 면 내림 되풀이를 시작하지 않는다.
func TestEncodeStopsWhenTheBudgetIsGone(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := Encode(ctx, EncodeInput{Target: testTarget(), Trigger: "cmd:observe", Facts: baseFacts()}); err == nil {
		t.Fatal("끝난 기한에서 인코딩했다")
	}
}

// 쓰기 경로의 단서 읽기는 이 저장소의 단서와 같은 프로젝트의 단서만이다(다른 프로젝트 단서를 열지 않는다). 다시 쓰면 같은 저장소의
// 옛 프로젝트 단서는 지워진다.
func TestTargetHintsReadOnlyTheSameProject(t *testing.T) {
	root, repos := t.TempDir(), t.TempDir()
	repos, _ = filepath.EvalSymlinks(repos)
	dest, now := "https://a.test/x", time.Now()
	mk := func(n, project string) string {
		d := filepath.Join(repos, n, ".git")
		os.MkdirAll(d, 0o700)
		if err := WriteHint(root, Hint{Dest: dest, CommonDir: d, Project: project, DefaultBranch: "main", At: now}); err != nil {
			t.Fatal(err)
		}
		return d
	}
	a, b := mk("a", "p"), mk("b", "p")
	mk("c", "q")
	got := LoadTargetHints(root, dest, a)
	var reals []string
	for _, h := range got {
		reals = append(reals, h.Real)
	}
	slices.Sort(reals)
	if !slices.Equal(reals, []string{a, b}) {
		t.Fatalf("읽은 단서 %v", reals)
	}
	if err := WriteHint(root, Hint{Dest: dest, CommonDir: a, Project: "q", DefaultBranch: "main", At: now}); err != nil {
		t.Fatal(err)
	}
	if hs := LoadProjectHints(root, dest, "p"); len(hs) != 1 || hs[0].Real != b {
		t.Fatalf("옛 프로젝트 단서가 남았다 %+v", hs)
	}
}

// Clock 이 nil 인 Observer 를 여러 고루틴이 함께 써도 필드를 고쳐 쓰지 않는다.
func TestNilClockIsNotWrittenBack(t *testing.T) {
	o, _, _, _ := newObs(t)
	o.Clock = nil
	once(o, Options{})
	if o.Clock != nil {
		t.Fatal("Once 가 Clock 필드를 썼다")
	}
}
