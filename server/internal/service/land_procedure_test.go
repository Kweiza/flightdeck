package service

import (
	"path/filepath"
	"testing"

	"github.com/kweiza/flightdeck/internal/judge"
)

// land 차례의 원격 절차 칸(설계 4.11)을 실물 저장소로 잰다: 서버에서 저장소와 세션 워크트리가 보이면 칸이 없고(지금처럼), 워크트리가
// 안 보이면(다른 기기) 원격 · 기본 브랜치를 실은 칸이 온다. 대기 응답에는 칸이 없다.
func TestLandTurnCarriesRemoteProcedureOnlyForSessionsTheServerCannotSee(t *testing.T) {
	s, _ := newSvc(t)
	repo, wt := newRepoWithConventionWorktree(t, "feat")
	here := openSession(t, s, "p", repo, wt, "cc-here", "")
	elsewhere := openSession(t, s, "p", repo, filepath.Join(tmpBase(t), "other-device", "wt"), "cc-elsewhere", "")

	turn, err := s.Land(ctx(), LandInput{Project: "p", SessionID: here.Session.ID})
	if err != nil || turn.State != "turn" {
		t.Fatalf("첫 land (%+v, %v) - 차례여야 한다", turn, err)
	}
	if turn.Procedure != nil {
		t.Fatalf("서버가 보는 워크트리인데 원격 절차 %+v 를 냈다 - 지금처럼이어야 한다", *turn.Procedure)
	}
	wait, err := s.Land(ctx(), LandInput{Project: "p", SessionID: elsewhere.Session.ID})
	if err != nil || wait.State != "waiting" || wait.Procedure != nil {
		t.Fatalf("대기 (%+v, %v) - 대기에는 절차 칸이 없어야 한다", wait, err)
	}
	if _, err := s.LandReport(ctx(), LandReportInput{Project: "p", SessionID: here.Session.ID, Kind: "ok"}); err != nil {
		t.Fatalf("보고 실패: %v", err)
	}
	turn2, err := s.Land(ctx(), LandInput{Project: "p", SessionID: elsewhere.Session.ID})
	if err != nil || turn2.State != "turn" {
		t.Fatalf("둘째 land (%+v, %v) - 차례여야 한다", turn2, err)
	}
	p := turn2.Procedure
	if p == nil || p.Remote != LandRemote || p.Branch != "main" || p.Why == "" {
		t.Fatalf("서버가 못 보는 워크트리인데 절차가 %+v 다 - origin/main 원격 절차여야 한다", p)
	}
}

// observed-only 서버(FD_GIT_READER=observed-only)는 저장소와 워크트리가 제 파일시스템에 보여도 마운트를 안 읽으니 차례에 원격 절차를 싣는다.
func TestLandTurnCarriesRemoteProcedureWhenServerReadsNoMount(t *testing.T) {
	s, _ := newSvc(t, WithGitReadMode(GitReadObservedOnly))
	repo, wt := newRepoWithConventionWorktree(t, "feat")
	here := openSession(t, s, "p", repo, wt, "cc-here", "")
	turn, err := s.Land(ctx(), LandInput{Project: "p", SessionID: here.Session.ID})
	if err != nil || turn.State != "turn" {
		t.Fatalf("land (%+v, %v) - 차례여야 한다", turn, err)
	}
	if p := turn.Procedure; p == nil || p.Remote != LandRemote || p.Why == "" {
		t.Fatalf("observed-only 서버인데 절차가 %+v 다 - 원격 절차여야 한다", p)
	}
}

// 원장의 기본 브랜치가 git 은 받지만 셸이 달리 읽는 이름이면(judge.LandRefRefusal) 절차 칸의 브랜치를 비운다 - 사람이 붙여넣는 명령에
// 주입되지 않게. fd land --push 는 빈 브랜치를 거절한다.
func TestLandProcedureBlanksUnsafeDefaultBranch(t *testing.T) {
	s, st := newSvc(t)
	repo, _ := newRepoWithConventionWorktree(t, "feat")
	elsewhere := openSession(t, s, "p", repo, filepath.Join(tmpBase(t), "other-device", "wt"), "cc-elsewhere", "")
	rawExec(t, st, `UPDATE project SET default_branch = 'main;rm${IFS}-rf${IFS}~' WHERE id = 'p'`)
	turn, err := s.Land(ctx(), LandInput{Project: "p", SessionID: elsewhere.Session.ID})
	if err != nil || turn.State != "turn" {
		t.Fatalf("land (%+v, %v) - 차례여야 한다", turn, err)
	}
	if p := turn.Procedure; p == nil || p.Branch != "" {
		t.Fatalf("위험한 기본 브랜치인데 절차가 %+v 다 - 원격 절차이되 브랜치는 비어야 한다", p)
	}
}

// 세션이 적은 워크트리가 프로젝트 마운트 밖이면 서버는 stat 하지 않고 원격 절차를 내며, 까닭은 그 경로가 서버에 있든 없든 같은 고정
// 문구다 - land 차례가 서버 파일시스템의 경로 존재를 묻는 신탁이 되지 않게.
func TestLandProcedureDoesNotProbePathsOutsideTheMount(t *testing.T) {
	s, _ := newSvc(t)
	repo, _ := newRepoWithConventionWorktree(t, "feat")
	exists := tmpBase(t) // 서버에 실제로 있는 디렉토리(마운트 밖)
	whys := map[string]string{}
	for i, wt := range []string{exists, filepath.Join(exists, "no-such-dir"), filepath.Join(repo, "..", filepath.Base(exists))} {
		sess := openSession(t, s, "p", repo, wt, "cc-out-"+string(rune('a'+i)), "")
		turn, err := s.Land(ctx(), LandInput{Project: "p", SessionID: sess.Session.ID})
		if err != nil || turn.State != "turn" {
			t.Fatalf("land %s (%+v, %v) - 차례여야 한다", wt, turn, err)
		}
		if turn.Procedure == nil || turn.Procedure.Why != judge.LandTreeUnseenWhy {
			t.Fatalf("마운트 밖 워크트리 %s 의 절차 %+v - 고정 까닭의 원격 절차여야 한다", wt, turn.Procedure)
		}
		whys[wt] = turn.Procedure.Why
		if _, err := s.LandReport(ctx(), LandReportInput{Project: "p", SessionID: sess.Session.ID, Kind: "ok"}); err != nil {
			t.Fatal(err)
		}
	}
	if len(whys) != 3 {
		t.Fatalf("까닭 %v", whys)
	}
}

func TestPathInside(t *testing.T) {
	for _, c := range []struct {
		root, p string
		want    bool
	}{
		{"/srv/repo", "/srv/repo", true}, {"/srv/repo", "/srv/repo/.flightdeck/worktrees/x", true}, {"/srv/repo/", "/srv/repo/a", true},
		{"/srv/repo", "/srv/repo2", false}, {"/srv/repo", "/srv/repo/../etc", false}, {"/srv/repo", "/etc", false},
		{"/srv/repo", "repo/a", false}, {"", "/srv/repo", false}, {"/srv/repo", "", false},
	} {
		if got := pathInside(c.root, c.p); got != c.want {
			t.Errorf("pathInside(%q, %q) = %v - %v 여야 한다", c.root, c.p, got, c.want)
		}
	}
}

// 소유자 밖 계정 기기의 세션은 워크트리가 소유자 마운트 안 경로라고 적어도 서버가 stat 하지 않는다 - 원격 절차 · 고정 까닭이다.
func TestLandProcedureOutsideDeviceNeverProbesTheMount(t *testing.T) {
	f := newObsFix(t)
	res, err := f.s.OpenSession(f.other, OpenSessionInput{Project: "p", Roots: f.roots, MachineID: "m2", Worktree: f.repo, CCSessionID: "cc-out", Label: "남"})
	if err != nil {
		t.Fatal(err)
	}
	turn, err := f.s.Land(f.other, LandInput{Project: "p", SessionID: res.Session.ID})
	if err != nil || turn.State != "turn" {
		t.Fatalf("land (%+v, %v) - 차례여야 한다", turn, err)
	}
	if turn.Procedure == nil || turn.Procedure.Why != judge.LandTreeUnseenWhy {
		t.Fatalf("소유자 밖 기기 세션의 절차 %+v - 고정 까닭의 원격 절차여야 한다", turn.Procedure)
	}
}
