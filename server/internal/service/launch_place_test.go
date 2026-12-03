package service

import (
	"context"
	"testing"
	"time"
)

// 세션 열기 응답의 배너 갈래(launchPlace)와 띄운 자리 관측의 쓰는 자리를 실제 원장에서 잰다.

// launchProjects 는 프로젝트 p(서브 프로젝트 board = board/) · q(서브 프로젝트 other = board/)를 둔 서비스다 - 같은 띄운 자리가
// 어느 프로젝트의 정의로 재느냐에 따라 다른 이름이 된다.
func launchProjects(t *testing.T) (*Service, string) {
	t.Helper()
	s, st := newSvc(t)
	repo := t.TempDir()
	for _, p := range []string{"p", "q"} {
		if _, err := s.OpenSession(context.Background(), OpenSessionInput{
			Project: p, ProjectPath: repo + "/" + p, MachineID: "m", Hostname: "m", Worktree: "/w/setup-" + p, CCSessionID: "cc-setup-" + p,
		}); err != nil {
			t.Fatal(err)
		}
	}
	at := "'2026-01-01T00:00:00.000000Z'"
	rawExec(t, st,
		`INSERT INTO project_subproject(project, name, paths, created_at, updated_at) VALUES ('p', 'board', '["board"]', `+at+`, `+at+`)`,
		`INSERT INTO project_subproject(project, name, paths, created_at, updated_at) VALUES ('q', 'other', '["board"]', `+at+`, `+at+`)`)
	return s, repo
}

// 3중키 재개가 요청 프로젝트 q 가 아니라 앞서 연 p 의 행을 이으면, 배너 갈래도 실제 행의 프로젝트 p 의 정의로 잰다 - 받는 곳은 그
// 행의 프로젝트에서 조회되기 때문이다. 세션 열기는 실린 관측을 저장하지 않는다(쓰는 자리는 받는 곳 적기 하나).
func TestLaunchPlaceIsMeasuredOnTheSessionRowsProject(t *testing.T) {
	s, repo := launchProjects(t)
	c := context.Background()
	in := OpenSessionInput{Project: "p", ProjectPath: repo + "/p", MachineID: "m", Hostname: "m", Worktree: "/w/a", CCSessionID: "cc-a",
		Harness: "claude"}
	if _, err := s.OpenSession(c, in); err != nil {
		t.Fatal(err)
	}
	yes := true
	in.Project, in.ProjectPath, in.LaunchRel, in.Attended = "q", repo+"/q", strp("board/src"), &yes
	res, err := s.OpenSession(c, in)
	if err != nil {
		t.Fatal(err)
	}
	if res.Session.Project != "p" {
		t.Fatalf("전제가 깨졌다 - 3중키 재개가 %q 행을 이었다(p 여야 한다)", res.Session.Project)
	}
	if res.Launch == nil || res.Launch.Subproject != "board" {
		t.Fatalf("배너 갈래 = %+v, p 의 정의로 잰 board 여야 한다(q 의 other 가 아니다)", res.Launch)
	}
	if res.Session.LaunchRel != nil || res.Session.Attended != nil {
		t.Fatalf("세션 열기가 관측을 저장했다: rel %v attended %v", res.Session.LaunchRel, res.Session.Attended)
	}
	if n := countRows(t, s.st, `SELECT count(*) FROM session WHERE launch_rel IS NOT NULL OR attended IS NOT NULL`); n != 0 {
		t.Fatalf("세션 열기 뒤 관측이 적힌 행 %d 개 - 0 이어야 한다", n)
	}
}

// 배너 갈래 읽기는 짧은 하위 기한으로 읽는다: 정의 표가 잠겨 넘으면 배너만 생략하고, 이미 커밋한 세션 열기는 성공으로 돌려준다.
func TestLaunchPlaceGivesUpBeforeTheReplyBudget(t *testing.T) {
	s, repo := launchProjects(t)
	s.launchBudget = 300 * time.Millisecond
	c := context.Background()

	// 끼움 자리: 다른 연결이 정의 표를 ACCESS EXCLUSIVE 로 쥔다 - 갈래 읽기는 그 잠금을 기다린다.
	lock, err := s.st.DB().BeginTx(c, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = lock.Rollback() }()
	if _, err := lock.ExecContext(c, `LOCK TABLE project_subproject IN ACCESS EXCLUSIVE MODE`); err != nil {
		t.Fatal(err)
	}

	start := time.Now()
	res, err := s.OpenSession(c, OpenSessionInput{Project: "p", ProjectPath: repo + "/p", MachineID: "m", Hostname: "m",
		Worktree: "/w/b", CCSessionID: "cc-b", Harness: "claude", LaunchRel: strp("board")})
	if err != nil {
		t.Fatalf("갈래 읽기가 막혀도 세션 열기는 성공이어야 한다: %v", err)
	}
	// 하위 기한(300ms)에서 끊겨야 한다 - 연결의 잠금 대기 상한(5초)이나 요청 기한까지 기다리면 클라이언트 기한(5초)을 넘긴다.
	if took := time.Since(start); took > 2*time.Second {
		t.Fatalf("막힌 갈래 읽기를 %v 기다렸다 - 하위 기한에서 끊어야 한다", took)
	}
	if res.Launch != nil {
		t.Fatalf("기한을 넘긴 갈래 읽기가 배너 갈래 %+v 를 냈다 - 생략이어야 한다", res.Launch)
	}
	if res.Session.ID == "" {
		t.Fatal("본 응답에 세션이 없다")
	}
	_ = lock.Rollback()

	// 대조: 잠금이 풀리면 같은 열기가 갈래를 낸다(위 생략이 잠금 때문이었다).
	res, err = s.OpenSession(c, OpenSessionInput{Project: "p", ProjectPath: repo + "/p", MachineID: "m", Hostname: "m",
		Worktree: "/w/b", CCSessionID: "cc-b", Harness: "claude", LaunchRel: strp("board")})
	if err != nil || res.Launch == nil || res.Launch.Subproject != "board" {
		t.Fatalf("잠금 뒤 대조 = %+v, %v - board 여야 한다", res.Launch, err)
	}
}

func TestLaunchReadBudget(t *testing.T) {
	now := time.Unix(1_000_000, 0)
	at := func(d time.Duration) time.Time { return now.Add(d) }
	for _, c := range []struct {
		name string
		dls  []time.Time
		want time.Duration
	}{
		{"없음", nil, time.Second},
		{"모름(제로값)", []time.Time{{}, {}}, time.Second},
		{"먼 기한", []time.Time{at(10 * time.Second)}, time.Second},
		{"클라이언트 500ms", []time.Time{{}, at(500 * time.Millisecond)}, 250 * time.Millisecond},
		{"요청 ctx 가 더 짧다", []time.Time{at(300 * time.Millisecond), at(500 * time.Millisecond)}, 150 * time.Millisecond},
		{"클라이언트가 더 짧다", []time.Time{at(800 * time.Millisecond), at(200 * time.Millisecond)}, 100 * time.Millisecond},
		{"지난 기한", []time.Time{{}, at(-time.Second)}, -500 * time.Millisecond},
	} {
		if got := launchReadBudget(time.Second, now, c.dls...); got != c.want {
			t.Errorf("%s: launchReadBudget = %v, 기대 %v", c.name, got, c.want)
		}
	}
}

// 클라이언트 기한(요청 머리로 받은 것)이 1초보다 짧으면 배너 갈래 읽기는 그 남은 몫의 절반 안에서 끊긴다 - 세션 열기는 성공이다.
func TestLaunchPlaceRespectsTheClientDeadline(t *testing.T) {
	s, repo := launchProjects(t)
	c := context.Background()
	lock, err := s.st.DB().BeginTx(c, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = lock.Rollback() }()
	if _, err := lock.ExecContext(c, `LOCK TABLE project_subproject IN ACCESS EXCLUSIVE MODE`); err != nil {
		t.Fatal(err)
	}
	const client = 600 * time.Millisecond
	start := time.Now()
	res, err := s.OpenSession(c, OpenSessionInput{Project: "p", ProjectPath: repo + "/p", MachineID: "m", Hostname: "m",
		Worktree: "/w/cd", CCSessionID: "cc-cd", Harness: "claude", LaunchRel: strp("board"), ClientDeadline: start.Add(client)})
	if err != nil {
		t.Fatalf("갈래 읽기가 막혀도 세션 열기는 성공이어야 한다: %v", err)
	}
	if took := time.Since(start); took >= client {
		t.Fatalf("세션 열기가 %v 걸렸다 - 클라이언트 기한(%v) 안에 돌아와야 한다(하위 기한 1초 그대로면 넘는다)", took, client)
	}
	if res.Launch != nil || res.Session.ID == "" {
		t.Fatalf("응답 = launch %+v session %q - 배너 생략 · 세션 있음이어야 한다", res.Launch, res.Session.ID)
	}
}
