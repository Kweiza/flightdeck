package service

import (
	"context"
	"testing"
	"time"

	"github.com/kweiza/flightdeck/internal/auth"
	"github.com/kweiza/flightdeck/internal/model"
	"github.com/kweiza/flightdeck/internal/store"
)

// TestListProjectSummariesCounts 는 요약의 수치가 실제 행 수와 맞는지 본다.
// 지우기 전에 무엇이 있는지 보는 유일한 길이라, 이 수가 틀리면 사람이 틀린 판단을 한다.
func TestListProjectSummariesCounts(t *testing.T) {
	ctx := context.Background()
	svc, st := newSvc(t)

	for _, id := range []string{"live", "empty"} {
		if err := st.UpsertProject(ctx, model.Project{
			ID: id, Path: "/tmp/" + id, DefaultBranch: "main",
		}); err != nil {
			t.Fatalf("프로젝트 등록 실패(%s): %v", id, err)
		}
	}
	// live 에만 항목 둘을 붙인다.
	for _, itemID := range []string{"a", "b"} {
		if err := st.Tx(ctx, func(tx *store.Tx) error {
			return tx.AddItem(model.Item{
				Project: "live", ID: itemID, Title: itemID, Body: "본문",
				State: "open", CreatedAt: time.Now().UTC(),
			})
		}); err != nil {
			t.Fatalf("항목 등록 실패(%s): %v", itemID, err)
		}
	}
	if err := st.SetProjectView(ctx, "empty", time.Time{}, time.Now().UTC()); err != nil {
		t.Fatalf("보관 실패: %v", err)
	}

	list, err := svc.ListProjectSummaries(ctx)
	if err != nil {
		t.Fatalf("요약 실패: %v", err)
	}
	by := map[string]ProjectSummary{}
	for _, p := range list {
		by[p.ID] = p
	}
	if by["live"].Items != 2 {
		t.Fatalf("live 의 항목이 %d건, 기대 2건 — 이 수를 보고 사람이 지울지 정한다", by["live"].Items)
	}
	if by["empty"].Items != 0 {
		t.Fatalf("empty 의 항목이 %d건, 기대 0건", by["empty"].Items)
	}
	if !by["empty"].Archived {
		t.Fatal("empty 가 보관으로 안 나온다")
	}
	if by["live"].Archived || by["live"].Pinned {
		t.Fatal("live 는 핀도 보관도 아니어야 한다")
	}
}

// TestRemoveProjectReportsWhatItsTxCleared 는 지우기의 성공 응답 · project.removed 의 셈이 지우기 Tx 가 실제로 비운 수인지 본다(실제 두
// Tx): 서비스가 Tx 앞에서 고아 부모 칸 2 건을 센 뒤, 잠금을 쥔 다른 Tx 가 그중 하나를 떼고 커밋한다. 지우기 Tx 는 잠금 뒤 1 건만
// 비우므로 응답 · 기록 모두 1 이어야 한다 - Tx 앞의 2 를 내면 이번 지우기가 한 일과 다르다.
func TestRemoveProjectReportsWhatItsTxCleared(t *testing.T) {
	svc, st := newSvc(t)
	ctx := auth.WithPrincipal(context.Background(), auth.Principal{Kind: auth.KindShared, Role: auth.RoleAdmin})
	for _, id := range []string{"q", "b"} {
		if err := st.UpsertProject(ctx, model.Project{ID: id, Path: "/repo/" + id}); err != nil {
			t.Fatal(err)
		}
	}
	for _, id := range []string{"k1", "k2"} {
		if err := st.Tx(ctx, func(tx *store.Tx) error {
			return tx.AddItem(model.Item{Project: "b", ID: id, Title: id, Body: "본문", State: "open", CreatedAt: time.Now().UTC()})
		}); err != nil {
			t.Fatal(err)
		}
	}
	// 항목 0 건 프로젝트 q 를 부모 프로젝트로 명시한 이미 고아인 칸 둘(배포 전 꼴 - 손으로).
	if _, err := st.DB().ExecContext(ctx, `UPDATE item SET parent_project = 'q', parent_id = 'gone' WHERE project = 'b'`); err != nil {
		t.Fatal(err)
	}
	held, release, holder := make(chan struct{}), make(chan struct{}), make(chan error, 1)
	go func() {
		holder <- st.Tx(context.Background(), func(tx *store.Tx) error {
			if _, err := tx.SetParent(store.ParentWrite{Child: model.ItemRef{Project: "b", Item: "k2"}, Via: "cli"}); err != nil {
				return err
			}
			close(held)
			<-release
			return nil
		})
	}()
	select {
	case <-held:
	case err := <-holder:
		t.Fatalf("떼기 Tx 가 쥐기 전에 끝났다: %v", err)
	}
	done := make(chan error, 1)
	var res ProjectRemoval
	go func() {
		var err error
		res, err = svc.RemoveProject(ctx, "q", "", "정리", true, auth.RequireAdmin)
		done <- err
	}()
	// 지우기 Tx 가 잠금을 기다리기 시작하면(서비스의 앞 셈은 이미 2 건을 봤다) 떼기를 커밋한다.
	for deadline := time.Now().Add(5 * time.Second); ; {
		if countRows(t, st, `SELECT count(*) FROM pg_stat_activity
			WHERE datname = current_database() AND wait_event_type = 'Lock' AND wait_event = 'advisory'`) == 1 {
			break
		}
		if time.Now().After(deadline) {
			close(release)
			t.Fatal("지우기가 쓰기 잠금을 기다리지 않는다")
		}
		time.Sleep(10 * time.Millisecond)
	}
	close(release)
	if err := <-holder; err != nil {
		t.Fatal(err)
	}
	if err := <-done; err != nil || !res.Removed {
		t.Fatalf("지우기: %v %+v", err, res)
	}
	if got := res.Counts["item_parent_foreign"]; got != 1 {
		t.Fatalf("응답의 비운 수 %d - 지우기 Tx 가 비운 수(1)여야 한다", got)
	}
	if n := countRows(t, st, `SELECT count(*) FROM event WHERE kind = 'item.parent' AND payload LIKE '%"via":"project_remove"%'`); n != 1 {
		t.Fatalf("비우기 기록 %d", n)
	}
	if n := countRows(t, st, `SELECT count(*) FROM event WHERE kind = 'project.removed' AND project = 'q'
		AND payload::jsonb -> 'counts' ->> 'item_parent_foreign' = '1'`); n != 1 {
		t.Fatalf("project.removed 의 셈이 1 이 아니다(%d 건)", n)
	}
}
