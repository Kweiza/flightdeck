package service

import (
	"context"
	"errors"
	"slices"
	"testing"

	"github.com/kweiza/flightdeck/internal/judge"
	"github.com/kweiza/flightdeck/internal/store"
)

func TestPlanConvention(t *testing.T) {
	cases := []struct {
		name         string
		labels       []string
		assignee     string
		wantLabels   []string
		wantAssignee string
		wantChanged  bool
	}{
		{"옛 사람 차례 → 새 이름 + 소유자", []string{"m", "status:owner"}, "", []string{"m", judge.StatusHuman}, "owner", true},
		{"담당자가 있으면 그대로", []string{"status:owner"}, "bob", []string{judge.StatusHuman}, "bob", true},
		{"done · ask 는 담당자를 안 채운다", []string{"status:owner-done"}, "", []string{judge.StatusHumanDone}, "", true},
		{"두 철자는 하나로", []string{"status:owner", judge.StatusHuman}, "bob", []string{judge.StatusHuman}, "bob", true},
		{"새 이름 · 담당자 없음도 채운다", []string{judge.StatusHuman}, "", []string{judge.StatusHuman}, "owner", true},
		{"바꿀 것 없음", []string{"m", judge.StatusHuman}, "bob", []string{"m", judge.StatusHuman}, "bob", false},
	}
	for _, c := range cases {
		l, a, ch := PlanConvention(c.labels, c.assignee, "owner")
		if !slices.Equal(l, c.wantLabels) || a != c.wantAssignee || ch != c.wantChanged {
			t.Errorf("%s: %v / %q / %v", c.name, l, a, ch)
		}
	}
}

// TestApplyConventionMovesOpenLegacyCardsAndRestores 는 전용 이관의 한 바퀴를 두 엔진에서 잰다: 열린 옛 카드만 바뀌고(닫힌 카드는
// 그대로) 전후값 · 사유가 남으며, 다시 돌리면 변화 0, 되돌리기는 전후값을 되놓고, 다시 되돌려도 변화 0, 그사이 바뀐 카드는 건너뛴다.
func TestApplyConventionMovesOpenLegacyCardsAndRestores(t *testing.T) {
	for _, e := range bothLedgers() {
		t.Run(e.name, func(t *testing.T) {
			f := newHumanFixture(t, e, true)
			ctx := context.Background()
			rawExec(t, f.st,
				`UPDATE item SET labels = '["m","status:owner"]' WHERE id = 'x'`,
				`INSERT INTO item(project, id, title, body, paths, labels, state, created_at) VALUES
				 ('p', 'ask', 't', 'b', '[]', '["status:owner-ask"]', 'open', '2026-01-01T00:00:00.000000Z'),
				 ('p', 'shut', 't', 'b', '[]', '["status:owner"]', 'done', '2026-01-01T00:00:00.000000Z'),
				 ('p', 'moved', 't', 'b', '[]', '["status:owner-done"]', 'open', '2026-01-01T00:00:00.000000Z')`)

			// 미리 보기는 아무것도 안 쓴다
			res, err := f.s.ApplyConvention(ctx, false, true, "시험")
			if err != nil || len(res.Changes) != 3 {
				t.Fatalf("미리 보기 = %+v, %v", res, err)
			}
			if got := f.events(t, store.EventItemConvention); got != 0 {
				t.Fatalf("미리 보기가 기록 %d 건을 남겼다", got)
			}

			res, err = f.s.ApplyConvention(ctx, false, false, "시험")
			if err != nil {
				t.Fatal(err)
			}
			if len(res.Changes) != 3 || res.Legacy != 0 || res.Unassigned != 0 {
				t.Fatalf("이관 = %+v", res)
			}
			if it := f.item(t, "x"); !slices.Equal(it.Labels, []string{"m", judge.StatusHuman}) || it.Assignee != "owner" {
				t.Errorf("x = %v / %q", it.Labels, it.Assignee)
			}
			if it := f.item(t, "ask"); !slices.Equal(it.Labels, []string{judge.StatusHumanAsk}) || it.Assignee != "" {
				t.Errorf("ask = %v / %q", it.Labels, it.Assignee)
			}
			if it := f.item(t, "shut"); !slices.Equal(it.Labels, []string{"status:owner"}) || it.Assignee != "" {
				t.Errorf("닫힌 카드가 바뀌었다: %v / %q", it.Labels, it.Assignee)
			}
			if got := f.events(t, store.EventItemConvention); got != 3 {
				t.Errorf("기록 = %d, want 3", got)
			}

			// 다시 돌리면 변화 0
			if res, err = f.s.ApplyConvention(ctx, false, false, "시험"); err != nil || len(res.Changes) != 0 {
				t.Fatalf("재실행 = %+v, %v", res, err)
			}
			if got := f.events(t, store.EventItemConvention); got != 3 {
				t.Errorf("재실행이 기록을 늘렸다: %d", got)
			}

			// 이관 뒤 다른 쓰기로 바뀐 카드는 되돌리기가 덮지 않는다
			rawExec(t, f.st, `UPDATE item SET labels = '["status:human"]', assignee = 'bob' WHERE id = 'moved'`)
			res, err = f.s.ApplyConvention(ctx, true, false, "시험")
			if err != nil {
				t.Fatal(err)
			}
			if len(res.Changes) != 2 || !slices.Equal(res.Skipped, []string{"p/moved"}) {
				t.Fatalf("되돌리기 = %+v", res)
			}
			if it := f.item(t, "x"); !slices.Equal(it.Labels, []string{"m", "status:owner"}) || it.Assignee != "" {
				t.Errorf("되돌린 x = %v / %q", it.Labels, it.Assignee)
			}
			if it := f.item(t, "moved"); it.Assignee != "bob" {
				t.Errorf("바뀐 카드를 덮었다: %v / %q", it.Labels, it.Assignee)
			}
			// 다시 되돌려도 변화 0
			if res, err = f.s.ApplyConvention(ctx, true, false, "시험"); err != nil || len(res.Changes) != 0 {
				t.Fatalf("되돌리기 재실행 = %+v, %v", res, err)
			}
		})
	}
}

// TestApplyConventionWithoutOwnerChangesNothing 은 소유자 계정이 없는 원장에서 이관이 거절되고 아무것도 안 바뀌는지 잰다(한 Tx).
func TestApplyConventionWithoutOwnerChangesNothing(t *testing.T) {
	for _, e := range bothLedgers() {
		t.Run(e.name, func(t *testing.T) {
			f := newHumanFixture(t, e, false)
			rawExec(t, f.st,
				`INSERT INTO item(project, id, title, body, paths, labels, state, created_at) VALUES
				 ('p', 'a', 't', 'b', '[]', '["status:owner-done"]', 'open', '2026-01-01T00:00:00.000000Z'),
				 ('p', 'b', 't', 'b', '[]', '["status:owner"]', 'open', '2026-01-01T00:00:00.000000Z')`)
			_, err := f.s.ApplyConvention(context.Background(), false, false, "시험")
			var refused *AssignRefusedError
			if !errors.As(err, &refused) {
				t.Fatalf("err = %v, want AssignRefusedError", err)
			}
			if it := f.item(t, "a"); !slices.Equal(it.Labels, []string{"status:owner-done"}) {
				t.Errorf("거절됐는데 앞 카드가 바뀌었다: %v", it.Labels)
			}
			if got := f.events(t, store.EventItemConvention); got != 0 {
				t.Errorf("기록 %d 건", got)
			}
		})
	}
}
