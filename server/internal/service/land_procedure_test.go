package service

import (
	"path/filepath"
	"testing"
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
