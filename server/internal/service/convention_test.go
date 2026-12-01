package service

import (
	"context"
	"errors"
	"reflect"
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
		{"사람 상태가 아닌 중복은 그대로", []string{"m", "m", "status:owner"}, "bob", []string{"m", "m", judge.StatusHuman}, "bob", true},
		{"사람 상태 없는 카드의 중복도 그대로", []string{"m", "m"}, "", []string{"m", "m"}, "", false},
	}
	for _, c := range cases {
		l, a, ch, err := PlanConvention(c.labels, c.assignee, "owner")
		if err != nil || !slices.Equal(l, c.wantLabels) || a != c.wantAssignee || ch != c.wantChanged {
			t.Errorf("%s: %v / %q / %v / %v", c.name, l, a, ch, err)
		}
	}
	// 서로 다른 사람 상태가 둘이면(옛 · 새 철자를 섞어도) 거절이다 - 어느 것을 남길지 이관이 정할 수 없다.
	for _, labels := range [][]string{{"status:owner", "status:owner-done"}, {judge.StatusHuman, "status:owner-ask"}, {"status:owner", judge.StatusHuman, judge.StatusHumanDone}} {
		var hc *judge.HumanConflictError
		if _, _, _, err := PlanConvention(labels, "", "owner"); !errors.As(err, &hc) || len(hc.States) != 2 {
			t.Errorf("%v: err = %v, want 사람 상태 둘의 거절", labels, err)
		}
	}
}

// TestApplyConventionRefusesTwoHumanStates 는 사람 상태가 둘인 열린 옛 카드가 하나라도 있으면 이관이 그 카드의 좌표를 내며 거절되고,
// 다른 카드도 안 바뀌는지 잰다(미리 보기도 같은 거절).
func TestApplyConventionRefusesTwoHumanStates(t *testing.T) {
	for _, e := range bothLedgers() {
		t.Run(e.name, func(t *testing.T) {
			f := newHumanFixture(t, e, true)
			rawExec(t, f.st,
				`INSERT INTO item(project, id, title, body, paths, labels, state, created_at) VALUES
				 ('p', 'a', 't', 'b', '[]', '["status:owner-done"]', 'open', '2026-01-01T00:00:00.000000Z'),
				 ('p', 'both', 't', 'b', '[]', '["status:owner","status:owner-done"]', 'open', '2026-01-01T00:00:00.000000Z')`)
			for _, dry := range []bool{true, false} {
				_, err := f.s.ApplyConvention(context.Background(), false, dry, "시험")
				var refused *ConventionRefusedError
				if !errors.As(err, &refused) || !slices.Equal(refused.Cards, []string{"p/both [status:human status:human-done]"}) {
					t.Fatalf("dry=%v: err = %v, want 좌표를 낸 거절", dry, err)
				}
			}
			if it := f.item(t, "a"); !slices.Equal(it.Labels, []string{"status:owner-done"}) {
				t.Errorf("거절됐는데 다른 카드가 바뀌었다: %v", it.Labels)
			}
			if got := f.events(t, store.EventItemConvention); got != 0 {
				t.Errorf("기록 %d 건", got)
			}
		})
	}
}

// TestApplyConventionRollsBackOnResidualViolation 은 계정 없는 원장에 담당자 없는 새 이름 사람 차례(022 이전에 들어온 행)와 옮길 수
// 있는 옛 카드가 함께 있으면, 이관이 옛 카드만 옮긴 채 커밋하지 않고 잔여 위반으로 전부 되감는지 잰다.
func TestApplyConventionRollsBackOnResidualViolation(t *testing.T) {
	for _, e := range bothLedgers() {
		t.Run(e.name, func(t *testing.T) {
			f := newHumanFixture(t, e, false)
			drop := `DROP TRIGGER item_human_needs_assignee_insert`
			if e.name == "postgres" {
				drop += ` ON item`
			}
			// 022 이전에 들어온 행을 흉내 낸다 - 트리거가 생기기 전의 행이다.
			rawExec(t, f.st, drop,
				`INSERT INTO item(project, id, title, body, paths, labels, state, created_at) VALUES
				 ('p', 'h', 't', 'b', '[]', '["status:human"]', 'open', '2026-01-01T00:00:00.000000Z'),
				 ('p', 'd', 't', 'b', '[]', '["status:owner-done"]', 'open', '2026-01-01T00:00:00.000000Z')`)
			res, err := f.s.ApplyConvention(context.Background(), false, false, "시험")
			var refused *ConventionRefusedError
			if !errors.As(err, &refused) {
				t.Fatalf("err = %v (%+v), want 잔여 위반 거절", err, res)
			}
			if !bootstrapGuided(refused.Reason) { // 계정이 없는 원장 - 첫 관리자를 만드는 길이다
				t.Errorf("잔여 위반 안내 = %q", refused.Reason)
			}
			if it := f.item(t, "d"); !slices.Equal(it.Labels, []string{"status:owner-done"}) {
				t.Errorf("되감겨야 하는데 옛 카드가 바뀌었다: %v", it.Labels)
			}
			if got := f.events(t, store.EventItemConvention); got != 0 {
				t.Errorf("기록 %d 건", got)
			}
			// 미리 보기는 거절 없이 남은 수를 보인다
			res, err = f.s.ApplyConvention(context.Background(), false, true, "시험")
			if err != nil || res.Unassigned != 1 || len(res.Changes) != 1 {
				t.Errorf("미리 보기 = %+v, %v", res, err)
			}
		})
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
			if !errors.As(err, &refused) || refused.Code != CodeNoAssigneeAccount || !bootstrapGuided(refused.Guidance) {
				t.Fatalf("err = %v, want 부트스트랩 안내의 no_assignee_account", err)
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

// TestConventionReportsTheWholeLedgerBeforeChanging 은 board-convention 이 바꾸기 **전** 원장 전체(닫힌 카드 포함)의 담당자 없는 사람
// 차례 행 수를 내는지 두 엔진에서 잰다 - Postgres 이관 전 확인(README)이 이 수를 본다. 미리 보기의 Unassigned 는 가상 적용 뒤 열린
// 카드라 0 이어도 원장에는 그 행들이 남아 이관의 INSERT 트리거에 걸린다. 판정은 트리거와 같다: 배열 원소 글자 그대로(이스케이프를 푼
// 값), 비슷한 글자 · 배열이 아닌 문서는 세지 않는다.
func TestConventionReportsTheWholeLedgerBeforeChanging(t *testing.T) {
	for _, e := range bothLedgers() {
		t.Run(e.name, func(t *testing.T) {
			f := newHumanFixture(t, e, true)
			drop := `DROP TRIGGER item_human_needs_assignee_insert`
			if e.name == "postgres" {
				drop += ` ON item`
			}
			rawExec(t, f.st, drop,
				`INSERT INTO item(project, id, title, body, paths, labels, state, created_at) VALUES
				 ('p', 'h', 't', 'b', '[]', '["status:human"]', 'open', '2026-01-01T00:00:00.000000Z'),
				 ('p', 'c', 't', 'b', '[]', '["status:human"]', 'done', '2026-01-01T00:00:00.000000Z'),
				 ('p', 'esc', 't', 'b', '[]', '["\u0073tatus:human"]', 'done', '2026-01-01T00:00:00.000000Z'),
				 ('p', 'sub', 't', 'b', '[]', '["x\"status:human"]', 'done', '2026-01-01T00:00:00.000000Z'),
				 ('p', 'obj', 't', 'b', '[]', '{"k":"status:human"}', 'done', '2026-01-01T00:00:00.000000Z'),
				 ('p', 'hd', 't', 'b', '[]', '["status:human-done"]', 'done', '2026-01-01T00:00:00.000000Z')`)
			res, err := f.s.ApplyConvention(context.Background(), false, true, "시험")
			if err != nil || res.Unassigned != 0 || res.LedgerUnassigned != 3 {
				t.Fatalf("미리 보기 = 열린 %d · 원장 %d, %v - 0 · 3 이어야 한다", res.Unassigned, res.LedgerUnassigned, err)
			}
			if res, err = f.s.ApplyConvention(context.Background(), false, false, "시험"); err != nil || res.LedgerUnassigned != 3 {
				t.Fatalf("적용 = 원장 %d, %v - 바꾸기 전 3 이어야 한다", res.LedgerUnassigned, err)
			}
			// 열린 카드만 채워졌다 - 닫힌 두 행은 남는다(이관 전 확인이 0 이 아니면 멈추고 묻는다, README)
			if res, err = f.s.ApplyConvention(context.Background(), false, true, "시험"); err != nil || res.LedgerUnassigned != 2 {
				t.Fatalf("다시 미리 보기 = 원장 %d, %v - 2 여야 한다", res.LedgerUnassigned, err)
			}
		})
	}
}

// TestApplyConventionKeepsTheLedgerCountOnRefusal 은 이관이 담당자 거절(꺼진 소유자)로 서도 - 미리 보기 · 적용 둘 다 - 결과에 바꾸기 전
// 원장 수(LedgerUnassigned · LedgerCounted)가 남고, 되감긴 쓰기의 계획(Changes · 남은 수)은 버려지는지 두 엔진에서 잰다. 거절 앞에
// 옮길 수 있는 카드(a)를 두어 버려지는 계획이 실제로 생기게 한다. CLI 가 거절에도 이관 전 확인의 끝 줄을 내는 바탕이다.
func TestApplyConventionKeepsTheLedgerCountOnRefusal(t *testing.T) {
	for _, e := range bothLedgers() {
		t.Run(e.name, func(t *testing.T) {
			f := newHumanFixture(t, e, true)
			drop := `DROP TRIGGER item_human_needs_assignee_insert`
			if e.name == "postgres" {
				drop += ` ON item`
			}
			rawExec(t, f.st, `UPDATE account SET disabled_at = '2026-01-02T00:00:00.000000Z' WHERE id = 'owner'`, drop,
				`INSERT INTO item(project, id, title, body, paths, labels, state, created_at) VALUES
				 ('p', 'a', 't', 'b', '[]', '["status:owner-done"]', 'open', '2026-01-01T00:00:00.000000Z'),
				 ('p', 'b', 't', 'b', '[]', '["status:owner"]', 'open', '2026-01-01T00:00:00.000000Z'),
				 ('p', 'c', 't', 'b', '[]', '["status:human"]', 'done', '2026-01-01T00:00:00.000000Z')`)
			for _, dry := range []bool{true, false} {
				res, err := f.s.ApplyConvention(context.Background(), false, dry, "시험")
				assignRefusal(t, err, CodeAssigneeDisabled)
				if want := (ConventionResult{LedgerUnassigned: 1, LedgerCounted: true}); !reflect.DeepEqual(res, want) {
					t.Errorf("dry=%v: 결과 = %+v, want %+v", dry, res, want)
				}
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
