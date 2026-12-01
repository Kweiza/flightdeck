package service

import (
	"context"
	"errors"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/kweiza/flightdeck/internal/gitreader"
	"github.com/kweiza/flightdeck/internal/model"
	"github.com/kweiza/flightdeck/internal/store"
)

// closeOnWorktreesReader 는 선점의 잠금 밖 파생(카드 · 겹침이 워크트리 목록을 읽는 자리)에서 **한 번** close 를 부른다 - 선점이
// 파생을 읽는 사이 닫기가 먼저 커밋되는 경합을 그대로 만든다.
type closeOnWorktreesReader struct {
	GitReader
	armed *atomic.Bool // 선점 직전에 켠다 - 세션 열기 · 항목 등록도 목록을 읽는다
	once  *sync.Once
	close func()
}

func (r closeOnWorktreesReader) Worktrees(ctx context.Context) ([]gitreader.Worktree, error) {
	if r.armed.Load() {
		r.once.Do(r.close)
	}
	return r.GitReader.Worktrees(ctx)
}

// TestPickRefusesACardClosedBeforeItsTransaction 은 고침 3 의 막음 1 이다: 선점의 파생(잠금 밖)이 도는 사이 그 카드의 닫기
// (SetState done)가 먼저 커밋되면, 앞 판의 선점 트랜잭션은 세션을 다시 읽고도 done 을 안 봐 닫힌 카드가 새 선점을 쥐었다 - 닫힌
// 카드는 ListLive 에서 빠져 그 항목은 아무도 못 집는데 누가 잡았는지도 안 보인다. 이제 같은 트랜잭션에서 다시 읽은 세션이 done 이면
// 409 claim_refused(store.ClaimRefusedError)로 거절하고 선점 · 발자국 표는 그대로다.
func TestPickRefusesACardClosedBeforeItsTransaction(t *testing.T) {
	var s *Service
	var sessID string
	var closeErr error
	once, armed := &sync.Once{}, &atomic.Bool{}
	s, st := newSvc(t, WithGitFactory(func(repoPath string) GitReader {
		return closeOnWorktreesReader{GitReader: gitreader.New(repoPath), armed: armed, once: once, close: func() {
			closeErr = s.SetState(ctx(), sessID, model.SessionDone, "선점이 파생을 읽는 사이 닫는다")
		}}
	}))
	repo := newRepo(t)
	sessID = openSession(t, s, "p", repo, repo, "cc-race", "경합").Session.ID
	addItem(t, s, "p", "it-race", []string{"a.go"}, nil)
	touched := countRows(t, st, `SELECT COUNT(*) FROM footprint`)

	armed.Store(true)
	_, err := s.Pick(ctx(), PickInput{Project: "p", SessionID: sessID, ItemID: "it-race"})
	if closeErr != nil {
		t.Fatalf("전제가 깨졌다 - 경합 자리의 닫기가 실패했다: %v", closeErr)
	}
	if got := sessionState(t, st, sessID); got.State != model.SessionDone {
		t.Fatalf("전제가 깨졌다 - 경합 자리의 닫기가 안 닿았다(상태 %s)", got.State)
	}
	var refused *store.ClaimRefusedError
	if !errors.As(err, &refused) || !strings.Contains(refused.Reason, "닫힌 카드") {
		t.Fatalf("닫힌 카드의 선점이 %v 다 - claim_refused(닫힌 카드)로 거절해야 한다", err)
	}
	if n := countRows(t, st, `SELECT COUNT(*) FROM claim WHERE item_id = $1`, "it-race"); n != 0 {
		t.Fatalf("거절했는데 선점 행이 %d건이다", n)
	}
	if it, gerr := s.st.GetItem(ctx(), "p", "it-race"); gerr != nil || it.State != model.ItemOpen {
		t.Fatalf("거절했는데 항목이 %s 다(%v)", it.State, gerr)
	}
	if n := countRows(t, st, `SELECT COUNT(*) FROM footprint`); n != touched {
		t.Fatalf("거절했는데 발자국이 %d → %d 다", touched, n)
	}

	// 카드를 다시 열면(훅 · fd 명령) 살아나고 그때는 집힌다 - 거절이 항목을 막지 않는다.
	openSession(t, s, "p", repo, repo, "cc-race", "경합")
	if _, err := s.Pick(ctx(), PickInput{Project: "p", SessionID: sessID, ItemID: "it-race"}); err != nil {
		t.Fatalf("다시 연 카드의 선점이 실패했다: %v", err)
	}
}
