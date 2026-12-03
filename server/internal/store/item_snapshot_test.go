package store

import (
	"context"
	"testing"
	"time"

	"github.com/kweiza/flightdeck/internal/model"
)

// TestItemSnapshotIsOneMoment 는 상세(ItemSnapshot)가 항목을 읽은 뒤 다른 연결이 개정 · 판단 · 선점을 커밋해도 그것이 이 스냅숏에
// 섞이지 않는지 잰다 - 사람 동작(/act)이 이 값을 기대값으로 그대로 돌려보내므로, 축마다 다른 시점이면 본 적 없는 조합이 된다.
// 다음 읽기는 셋을 다 본다(끼움이 실제로 커밋됐다는 확인).
func TestItemSnapshotIsOneMoment(t *testing.T) {
	onLedger(t, func(t *testing.T, s *Store) {
		ctx := context.Background()
		seed(t, s, "p")
		mustItem(t, s, "p", "it")
		sess := mustSession(t, s, "p", "cc-a")
		fired := false
		s.snapshotGap = func() {
			if fired {
				return
			}
			fired = true
			body := "고친 본문"
			if err := s.Tx(ctx, func(x *Tx) error {
				if _, err := x.AmendItem("p", "it", AmendPatch{Body: &body, Reason: "고침"}, ""); err != nil {
					return err
				}
				_, err := x.AddJudgment(model.Judgment{Project: "p", At: time.Now(), Kind: model.JudgmentDecision,
					Title: "[fdboard] 소유자: 했어", Body: "소유자: 했어", Links: []model.JudgmentLink{{TargetKind: "item", TargetID: "it"}}})
				return err
			}); err != nil {
				t.Errorf("끼움 쓰기 실패: %v", err)
			}
			if _, err := s.ClaimItem(ctx, "p", "it", sess.ID, time.Now()); err != nil {
				t.Errorf("끼움 선점 실패: %v", err)
			}
		}
		snap, err := s.ItemSnapshot(ctx, "p", "it", nil)
		s.snapshotGap = nil
		if err != nil || !fired {
			t.Fatalf("스냅숏 = %v (끼움 %v)", err, fired)
		}
		if snap.Item.Body != "본문" || snap.Rev != 0 || len(snap.Revisions) != 0 || len(snap.Judgments) != 0 || snap.Claimed {
			t.Fatalf("끼움 뒤 커밋이 스냅숏에 섞였다: body %q rev %d 개정 %d 판단 %d 선점 %v",
				snap.Item.Body, snap.Rev, len(snap.Revisions), len(snap.Judgments), snap.Claimed)
		}
		next, err := s.ItemSnapshot(ctx, "p", "it", nil)
		if err != nil {
			t.Fatal(err)
		}
		if next.Item.Body != "고친 본문" || next.Rev != 1 || len(next.Revisions) != 1 || len(next.Judgments) != 1 || !next.Claimed {
			t.Fatalf("다음 스냅숏이 끼움을 못 본다: body %q rev %d 개정 %d 판단 %d 선점 %v",
				next.Item.Body, next.Rev, len(next.Revisions), len(next.Judgments), next.Claimed)
		}
	})
}
