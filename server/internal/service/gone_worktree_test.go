package service

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/kweiza/flightdeck/internal/auth"

	"github.com/kweiza/flightdeck/internal/gitreader"
	"github.com/kweiza/flightdeck/internal/model"
	"github.com/kweiza/flightdeck/internal/store"
)

// 워크트리가 서버에서 사라진 카드를 서버가 **표시만** 한다 - **실물 저장소**로 잰다(설계 §4 셋째 경로, 고침 2 의 막음 1).
//
// ★ 조건 하나씩의 잠금은 judge/gone_worktree_test.go 에 있다. 여기서는 **배선과 결말**을 잰다 - 어느 주체의 조회도 카드를 안
// 닫고 세션 · 항목 · 선점 · 이벤트를 안 쓰나(파생 캐시 ref_state · change_set 만 채운다) · 사라진 카드만 표시되나 · 그 카드의 미커밋
// 축이 못 읽은 축으로 세지나.

// newRepoWithConventionWorktree 는 저장소 하나와 **관례 자리**의 워크트리 하나를 만든다.
//
// ★ newRepoWithWorktree(board_test.go)를 쓰면 안 된다 — 그 헬퍼는 저장소 밖 `wt-<브랜치>` 를
// 만들어 관례 자리가 아니고, 그러면 이 파일의 시험이 "근거가 없어 안 닫는다" 갈래만 재면서
// 초록이 난다. flightdeck 이 실제로 워크트리를 두는 자리가 `.flightdeck/worktrees/<항목 id>` 다.
func newRepoWithConventionWorktree(t *testing.T, name string) (repo, wt string) {
	t.Helper()
	repo = newRepo(t)
	// 주 트리의 status 에 미추적으로 안 뜨게 한다 — 주 카드의 미커밋 축이 흐려지지 않게.
	writeFile(t, repo, filepath.Join(".git", "info", "exclude"), ".flightdeck/\n")
	wt = filepath.Join(repo, ".flightdeck", "worktrees", name)
	runGit(t, repo, "worktree", "add", "-q", "-b", name, wt)
	return repo, wt
}

// removeWorktree 는 랜딩 뒤 정리를 그대로 흉내 낸다 — 디렉토리와 git 기록이 **함께** 사라진다.
func removeWorktree(t *testing.T, repo, wt string) {
	t.Helper()
	runGit(t, repo, "worktree", "remove", "--force", wt)
	if _, err := os.Lstat(wt); !os.IsNotExist(err) {
		t.Fatalf("전제가 깨졌다 — 워크트리 디렉토리가 남아 있다: %v", err)
	}
}

func sessionState(t *testing.T, st *store.Store, id string) model.Session {
	t.Helper()
	got, err := st.GetSession(ctx(), id)
	if err != nil {
		t.Fatalf("세션 조회 실패(%s): %v", id, err)
	}
	return got
}

func cardIDs(v BoardView) []string {
	ids := make([]string, 0, len(v.Sessions))
	for _, c := range v.Sessions {
		ids = append(ids, c.View.Session.ID)
	}
	return ids
}

// gone 은 가장 흔한 배치다: 주 트리 카드 하나 + 워크트리 카드 하나, 그리고 워크트리를 지운다.
func gone(t *testing.T) (s *Service, st *store.Store, repo, wt, mainID, ghostID string) {
	t.Helper()
	s, st = newSvc(t)
	repo, wt = newRepoWithConventionWorktree(t, "fd-x")
	mainID = openSession(t, s, "p", repo, repo, "cc-main", "주 트리").Session.ID
	ghostID = openSession(t, s, "p", repo, wt, "cc-wt", "워크트리").Session.ID
	removeWorktree(t, repo, wt)
	return
}

// ledgerRows 는 보드 조회가 쓰면 안 되는 표(세션 · 항목 · 선점 · 이벤트)의 행 수와 상태를 한 값으로 접는다 - 조회 전후가 같아야
// 한다. 파생 캐시(ref_state · change_set)는 뺀다 - git 에서 다시 읽을 수 있는 값이고, 보드 파생이 처음 읽은 커밋 쌍을 채운다.
func ledgerRows(t *testing.T, st *store.Store) string {
	t.Helper()
	q := func(sql string) string {
		var n int
		if err := st.DB().QueryRow(sql).Scan(&n); err != nil {
			t.Fatalf("%s: %v", sql, err)
		}
		return fmt.Sprint(n)
	}
	return strings.Join([]string{
		"event=" + q(`SELECT count(*) FROM event`),
		"session=" + q(`SELECT count(*) FROM session`),
		"닫힘=" + q(`SELECT count(*) FROM session WHERE state <> 'active'`),
		"item=" + q(`SELECT count(*) FROM item`),
		"item-open=" + q(`SELECT count(*) FROM item WHERE state = 'open'`),
		"claim=" + q(`SELECT count(*) FROM claim`),
		"claim-live=" + q(`SELECT count(*) FROM claim WHERE released_at IS NULL`),
	}, " ")
}

func goneMark(view BoardView, id string) (string, bool) {
	for _, c := range view.Sessions {
		if c.View.Session.ID == id {
			return c.WorktreeGoneOnServer, true
		}
	}
	return "", false
}

// TestBoardNeverClosesAGoneWorktreeCardFromAnyReader 는 막음 1 의 재현이다: 보드 GET 이 서버 디스크를 보고 카드를 닫았다(그 카드의
// 기기가 보낸 조회여도 근거는 서버 디스크다). 이제 **어느 주체의 조회도**(그 카드의 기기 · 같은 계정 다른 기기 · 다른 계정 · 화면 ·
// 주체 없는 서버 안 호출) 카드를 닫지 않고 세션 · 항목 · 선점 · 이벤트를 안 쓰며(ledgerRows), 카드는 「서버에서 안 보임」 표시를
// 달고 나간다. pick 의 카드 파생(겹침 꼬리)도 같은 길이라 함께 잰다.
func TestBoardNeverClosesAGoneWorktreeCardFromAnyReader(t *testing.T) {
	s, st, _, wt, mainID, ghostID := gone(t)
	addItem(t, s, "p", "it-next", nil, nil)
	readers := map[string]context.Context{
		"그 카드의 기기":    auth.WithPrincipal(ctx(), auth.Principal{Kind: auth.KindDevice, AccountID: "a", MachineID: "m1"}),
		"같은 계정 다른 기기": auth.WithPrincipal(ctx(), auth.Principal{Kind: auth.KindDevice, AccountID: "a", MachineID: "m-other"}),
		"다른 계정 기기":    auth.WithPrincipal(ctx(), auth.Principal{Kind: auth.KindDevice, AccountID: "b", MachineID: "m-b"}),
		"화면 세션":       auth.WithPrincipal(ctx(), auth.Principal{Kind: auth.KindWeb, AccountID: "a", Role: auth.RoleAdmin, WebSession: "h", Screen: true}),
		"주체 없음":       ctx(),
	}
	for name, c := range readers {
		before := ledgerRows(t, st)
		view, err := s.Board(c, "p", BoardOptions{Self: mainID})
		if err != nil {
			t.Fatalf("%s: 보드 실패: %v", name, err)
		}
		if after := ledgerRows(t, st); after != before {
			t.Fatalf("%s 의 보드 조회가 세션 · 항목 · 선점 · 이벤트를 바꿨다: %s → %s", name, before, after)
		}
		if got := sessionState(t, st, ghostID); got.State != model.SessionActive {
			t.Fatalf("%s 의 보드 조회가 카드를 %q 로 바꿨다 - 조회는 닫지 않는다", name, got.State)
		}
		why, ok := goneMark(view, ghostID)
		if !ok || !strings.Contains(why, "git worktree list 에 없고") || !strings.Contains(why, filepath.Base(wt)) {
			t.Fatalf("%s: 사라진 카드가 보드에 없거나 표시가 근거를 안 말한다: ok=%v 표시=%q", name, ok, why)
		}
		if why, _ := goneMark(view, mainID); why != "" {
			t.Fatalf("%s: 살아 있는 주 트리 카드를 사라졌다고 표시했다: %q", name, why)
		}
	}
	before := ledgerRows(t, st)
	if _, err := s.Pick(ctx(), PickInput{Project: "p", SessionID: mainID, ItemID: "it-next"}); err != nil {
		t.Fatalf("선점 실패: %v", err)
	}
	if got := sessionState(t, st, ghostID); got.State != model.SessionActive {
		t.Fatalf("pick 의 카드 파생이 사라진 카드를 %q 로 바꿨다", got.State)
	}
	if n := countRows(t, st, `SELECT COUNT(*) FROM event WHERE kind = $1`, store.EventSessionCloseWorktreeGone); n != 0 {
		t.Fatalf("자동 닫기 이벤트가 %d건이다(%s 이전) - 조회 길은 닫지 않는다", n, before)
	}
}

// TestGoneCardCountsAsAnUnreadAxisSoPickDoesNotSayNoOverlap 는 고침 3 의 막음 2 다: 표시한 카드는 미커밋 두 축을 안 읽는다(사라진
// 워크트리의 status 는 반드시 실패한다). 앞 판은 그 결손을 파생 실패로 안 세 - 서버에서 안 보이는 카드의 기기가 같은 파일을 미커밋으로
// 고치고 있어도 - pick 이 낡음 없이 겹침 0건을 냈다(꼬리 「겹침: 없음」). 이제 그 카드의 미커밋 경로 축(uncommitted:<세션>)이
// 못 읽은 파생 축으로 세져 보드 · pick 이 낡음을 낸다. 규모 축(uncommitted-delta)은 세지 않는다 - 결손은 하나다.
func TestGoneCardCountsAsAnUnreadAxisSoPickDoesNotSayNoOverlap(t *testing.T) {
	s, _, _, _, mainID, ghostID := gone(t)
	addItem(t, s, "p", "it-next", []string{"shared/x.go"}, nil)
	axis := "uncommitted:" + ghostID
	countAxis := func(fs []DerivedFailure) (n, delta int) {
		for _, f := range fs {
			switch f.Axis {
			case axis:
				n++
				if !strings.Contains(f.Detail, "서버에서 안 보여") || !strings.Contains(f.Detail, "git worktree list 에 없고") {
					t.Errorf("못 읽은 축의 사유가 원인 · 근거를 안 말한다: %q", f.Detail)
				}
			case "uncommitted-delta:" + ghostID:
				delta++
			}
		}
		return
	}

	view, err := s.Board(ctx(), "p", BoardOptions{Self: mainID})
	if err != nil {
		t.Fatalf("보드 실패: %v", err)
	}
	if n, delta := countAxis(view.Failures); n != 1 || delta != 0 {
		t.Fatalf("보드: 표시한 카드의 미커밋 축 %d건 · 규모 축 %d건이다 - 1 · 0 이어야 한다: %+v", n, delta, view.Failures)
	}
	if !view.Freshness.Stale {
		t.Fatalf("보드: 서버에서 안 보이는 카드가 있는데 낡음이 아니다: %+v", view.Freshness)
	}
	for _, c := range view.Sessions {
		if c.View.Session.ID == ghostID && !strings.Contains(c.DeriveError, "fd close") {
			t.Fatalf("표시한 카드의 사유가 할 일을 안 말한다: %q", c.DeriveError)
		}
	}

	res, err := s.Pick(ctx(), PickInput{Project: "p", SessionID: mainID, ItemID: "it-next"})
	if err != nil {
		t.Fatalf("선점 실패: %v", err)
	}
	if n, _ := countAxis(res.Derived.Failures); n != 1 || !res.Derived.Freshness.Stale {
		t.Fatalf("pick: 표시한 카드의 미커밋 축 %d건 · 낡음 %v 다 - 겹침 0건(%d)을 신선한 사실로 낸다: %+v",
			n, res.Derived.Freshness.Stale, len(res.Overlaps), res.Derived.Failures)
	}
}

// ★★ 가장 중요한 갈래다. 목록을 못 읽었으면 워크트리가 **정말로 지워졌어도** 사라졌다고 표시하지 않는다 - 서버 쪽에서 "못 읽었다"와
// "지워졌다"는 구별되지 않고, 컨테이너 서버의 마운트 밖 · 권한 · 일시 오류가 전부 앞의 모양이다.
func TestBoardDoesNotMarkWhenTheListIsUnreadable(t *testing.T) {
	t.Run("리더가 목록을 못 읽는다", func(t *testing.T) {
		_, st, _, _, mainID, ghostID := gone(t)
		broken := New(st, nil, WithGitFactory(func(repoPath string) GitReader {
			return worktreesFailReader{GitReader: gitreader.New(repoPath)}
		}))
		view, err := broken.Board(ctx(), "p", BoardOptions{Self: mainID})
		if err != nil {
			t.Fatalf("보드 실패: %v", err)
		}
		assertNotMarked(t, view, ghostID, "목록을 못 읽었다")
		if !hasFailure(view, "worktrees") {
			t.Fatalf("목록을 못 읽었다는 사실이 파생 실패에 없다: %+v", view.Failures)
		}
	})
	t.Run("실물 git 이 저장소를 못 연다", func(t *testing.T) {
		s, _, repo, _, mainID, ghostID := gone(t)
		if err := os.Rename(filepath.Join(repo, ".git"), filepath.Join(repo, ".git-away")); err != nil {
			t.Fatalf(".git 치우기 실패: %v", err)
		}
		view, err := s.Board(ctx(), "p", BoardOptions{Self: mainID})
		if err != nil {
			t.Fatalf("보드 실패: %v", err)
		}
		assertNotMarked(t, view, ghostID, "저장소를 못 열었다")
	})
}

func assertNotMarked(t *testing.T, view BoardView, id, what string) {
	t.Helper()
	why, ok := goneMark(view, id)
	if !ok {
		t.Fatalf("%s: 카드가 보드에서 빠졌다: %v", what, cardIDs(view))
	}
	if why != "" {
		t.Fatalf("%s: 그런데 서버에서 사라졌다고 표시했다: %q", what, why)
	}
}

// 주 체크아웃의 카드는 표시하지 않는다 - 주 트리 자체도, **그 하위 디렉토리에 선 카드도.** 하위 디렉토리 카드는 MCP 의 cwd 폴백이
// 만들고, 브랜치 전환 · git rm 한 번에 그 디렉토리가 사라질 수 있다. 그 카드는 살아서 주 체크아웃에 있다.
func TestBoardNeverMarksMainCheckoutCards(t *testing.T) {
	s, _ := newSvc(t)
	repo := newRepo(t)
	sub := filepath.Join(repo, "docs", "notes")
	if err := os.MkdirAll(sub, 0o755); err != nil {
		t.Fatalf("하위 디렉토리 생성 실패: %v", err)
	}
	mainID := openSession(t, s, "p", repo, repo, "cc-main", "주 트리").Session.ID
	subID := openSession(t, s, "p", repo, sub, "cc-sub", "주 트리 하위").Session.ID
	if err := os.RemoveAll(filepath.Join(repo, "docs")); err != nil {
		t.Fatalf("하위 디렉토리 지우기 실패: %v", err)
	}
	view, err := s.Board(ctx(), "p", BoardOptions{})
	if err != nil {
		t.Fatalf("보드 실패: %v", err)
	}
	assertNotMarked(t, view, mainID, "주 트리")
	assertNotMarked(t, view, subID, "주 트리 하위 디렉토리(지워짐)")
}

// 경로 꼴이 달라도 같은 살아 있는 워크트리면 표시하지 않는다.
//
// ★ 판정 순서상 **목록 비교가 먼저** 막는다(Clean + 대소문자 무시). lstat 은 그 뒤의 층이라, 목록 비교만 망가뜨리면 이 시험은
// 초록이고(macOS 에서는 대소문자만 다른 꼴도 lstat 이 "있다"로 본다) 두 층을 함께 꺼야 빨갛다 - 층 하나씩은 judge 시험과 아래
// lstat · prunable 시험이 잠근다.
func TestBoardDoesNotMarkALiveWorktreeSpelledDifferently(t *testing.T) {
	s, _ := newSvc(t)
	repo, wt := newRepoWithConventionWorktree(t, "fd-x")
	mainID := openSession(t, s, "p", repo, repo, "cc-main", "주 트리").Session.ID
	spelled := map[string]string{
		"끝 슬래시": wt + "/",
		"점 성분":  filepath.Join(repo, ".flightdeck", "worktrees") + "/./fd-x",
		"대소문자":  filepath.Join(repo, ".flightdeck", "worktrees", "FD-X"),
	}
	ids := map[string]string{}
	for what, p := range spelled {
		ids[what] = openSession(t, s, "p", repo, p, "cc-"+what, what).Session.ID
	}
	view, err := s.Board(ctx(), "p", BoardOptions{Self: mainID})
	if err != nil {
		t.Fatalf("보드 실패: %v", err)
	}
	for what, id := range ids {
		assertNotMarked(t, view, id, what+" 꼴("+spelled[what]+")")
	}
}

// ★ **목록에는 없는데 디렉토리는 살아 있는** 워크트리의 카드를 표시하지 않는다. 이 모양에서 막는 층은 서버의 lstat 하나뿐이다. git 은
// gitdir 를 못 읽는 워크트리를 목록에서 조용히 빼고 0으로 끝난다. 여기서는 관리 디렉토리만 치운다.
func TestBoardDoesNotMarkALiveWorktreeGitStoppedListing(t *testing.T) {
	s, _ := newSvc(t)
	repo, wt := newRepoWithConventionWorktree(t, "fd-x")
	mainID := openSession(t, s, "p", repo, repo, "cc-main", "주 트리").Session.ID
	liveID := openSession(t, s, "p", repo, wt, "cc-live", "살아 있는 워크트리").Session.ID
	if err := os.RemoveAll(filepath.Join(repo, ".git", "worktrees", "fd-x")); err != nil {
		t.Fatalf("관리 디렉토리 치우기 실패: %v", err)
	}
	wts, err := gitreader.New(repo).Worktrees(ctx())
	if err != nil {
		t.Fatalf("목록 읽기 실패: %v", err)
	}
	for _, w := range wts {
		if filepath.Clean(w.Path) == wt {
			t.Fatalf("전제가 깨졌다 - git 이 아직 %s 를 목록에 낸다: %+v", wt, w)
		}
	}
	if _, err := os.Lstat(wt); err != nil {
		t.Fatalf("전제가 깨졌다 - 워크트리 디렉토리가 없다: %v", err)
	}
	view, err := s.Board(ctx(), "p", BoardOptions{Self: mainID})
	if err != nil {
		t.Fatalf("보드 실패: %v", err)
	}
	assertNotMarked(t, view, liveID, "디렉토리가 살아 있는 워크트리")
}

// git 목록에 prunable 로 남은 워크트리는 **있는 것**이다 - 디렉토리가 없어도 표시하지 않는다. 컨테이너 서버에서 마운트 밖 워크트리가
// 정확히 이 모양이다. 여기서는 `git worktree remove` 없이 디렉토리만 지워 같은 목록을 만든다.
func TestBoardDoesNotMarkAWorktreeGitStillListsAsPrunable(t *testing.T) {
	s, _ := newSvc(t)
	repo, wt := newRepoWithConventionWorktree(t, "fd-x")
	mainID := openSession(t, s, "p", repo, repo, "cc-main", "주 트리").Session.ID
	ghostID := openSession(t, s, "p", repo, wt, "cc-prunable", "prunable").Session.ID
	if err := os.RemoveAll(wt); err != nil {
		t.Fatalf("워크트리 디렉토리 지우기 실패: %v", err)
	}
	wts, err := gitreader.New(repo).Worktrees(ctx())
	if err != nil {
		t.Fatalf("목록 읽기 실패: %v", err)
	}
	prunable := false
	for _, w := range wts {
		if filepath.Clean(w.Path) == wt && w.Prunable {
			prunable = true
		}
	}
	if !prunable {
		t.Fatalf("전제가 깨졌다 - git 이 %s 를 prunable 로 안 낸다: %+v", wt, wts)
	}
	view, err := s.Board(ctx(), "p", BoardOptions{Self: mainID})
	if err != nil {
		t.Fatalf("보드 실패: %v", err)
	}
	assertNotMarked(t, view, ghostID, "prunable 워크트리")
}
