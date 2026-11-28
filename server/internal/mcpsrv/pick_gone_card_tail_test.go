package mcpsrv

import (
	"context"
	"path/filepath"
	"strings"
	"testing"

	"github.com/kweiza/flightdeck/internal/judge"
	"github.com/kweiza/flightdeck/internal/service"
)

// TestPickTailWarnsInsteadOfNoOverlapWhenACardIsGoneOnServer 는 고침 3 의 막음 2 를 도구 끝에서 잰다: 서버에서 안 보이는 카드
// (관례 자리 워크트리가 목록 · 디스크에 없다)는 미커밋 경로를 못 읽는다 - 그 기기에서 같은 파일을 고치고 있어도 원장에 발자국이 없으면
// 겹침에 안 들어간다. 앞 판의 pick 은 낡음 없이 꼬리에 「겹침: 없음」을 냈다. 이제 본문이 낡음 · 못 읽은 축을 내고, 꼬리는 「없음」
// 대신 경로를 못 읽은 카드가 있다고 말한다.
func TestPickTailWarnsInsteadOfNoOverlapWhenACardIsGoneOnServer(t *testing.T) {
	repo := newRepo(t)
	svc, _ := newSvc(t)
	ctx := context.Background()
	open := func(wt, cc string) {
		t.Helper()
		if _, err := svc.OpenSession(ctx, service.OpenSessionInput{
			Project: "repo", ProjectPath: repo, MachineID: "m1", Hostname: "h", Worktree: wt, CCSessionID: cc,
		}); err != nil {
			t.Fatalf("세션 열기 실패(%s): %v", cc, err)
		}
	}
	open(repo, "cc-seed")
	// 다른 기기의 체크아웃처럼 서버에 없는 관례 자리 - git 목록에도 디스크에도 없다.
	open(filepath.Join(repo, ".flightdeck", "worktrees", "fd-elsewhere"), "cc-elsewhere")
	if _, err := svc.AddItem(ctx, service.AddItemInput{
		Project: "repo", ID: "it1", Title: "제목", Body: "본문", Paths: []string{"shared/x.go"},
	}); err != nil {
		t.Fatalf("항목 등록 실패: %v", err)
	}

	srv := newServer(t, svc, repo, fullEnv(repo))
	body, isErr := toolText(t, serve(t, srv, call("pick", map[string]any{"item_id": "it1"}))[0])
	if isErr {
		t.Fatalf("pick 이 실패했다:\n%s", body)
	}
	if strings.Contains(body, "겹침: 없음") {
		t.Errorf("서버에서 안 보이는 카드가 있는데 「겹침: 없음」을 말한다:\n%s", body)
	}
	if !strings.Contains(body, "0건이지만 없음이 아니다") {
		t.Errorf("꼬리가 경로를 못 읽은 카드가 있다고 안 말한다:\n%s", body)
	}
	if !strings.Contains(body, "낡음") || !strings.Contains(body, "uncommitted:") {
		t.Errorf("본문이 낡음 · 못 읽은 미커밋 축을 안 낸다:\n%s", body)
	}
}

// TestRenderTailUnreadCardPaths 는 꼬리의 넷째 상태를 순수 함수로 잠근다: 경로를 못 읽은 카드가 있으면 0건은 「없음」이 아니고, N건은
// 목록을 그대로 내고 같은 경고를 덧붙인다. 판정(cardPathsUnread)은 경로 집합을 짧게 만드는 축만 센다.
func TestRenderTailUnreadCardPaths(t *testing.T) {
	zero := RenderTail(TailInput{OverlapsObserved: true, OverlapsUnread: true})
	if strings.Contains(zero, "겹침: 없음") || !strings.Contains(zero, "0건이지만 없음이 아니다") {
		t.Fatalf("0건 · 못 읽은 카드:\n%s", zero)
	}
	some := RenderTail(TailInput{OverlapsObserved: true, OverlapsUnread: true, Overlaps: []judge.Overlap{{SessionID: "s-other"}}})
	if !strings.Contains(some, "겹침 1건") || !strings.Contains(some, "겹침: "+overlapsUnreadNote) {
		t.Fatalf("N건 · 못 읽은 카드는 목록과 경고를 함께 낸다:\n%s", some)
	}
	if got := RenderTail(TailInput{OverlapsObserved: true}); !strings.Contains(got, "겹침: 없음") {
		t.Fatalf("다 읽은 0건은 그대로 「없음」이어야 한다:\n%s", got)
	}
	for axis, want := range map[string]bool{
		"uncommitted:s1": true, "changed-paths:b": true, "merge-base:b": true, "worktrees": true, "project-path": true,
		"uncommitted-delta:s1": false, "ahead-behind:b": false, "workspace": false, "setup:it": false, "ref:main": false,
	} {
		if got := cardPathsUnread([]service.DerivedFailure{{Axis: axis}}); got != want {
			t.Errorf("cardPathsUnread(%s) = %v, want %v", axis, got, want)
		}
	}
}
