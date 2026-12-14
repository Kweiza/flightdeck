package store

import (
	"context"
	"encoding/json"
	"slices"
	"testing"

	"github.com/jackc/pgx/v5"

	"github.com/kweiza/flightdeck/internal/model"
)

// rekey 의 보유물 셈(CardHolds)은 전역 쓰기 잠금 안의 질의다. 레인 · 줄 행 질의는 살아 있는 행만 담는 부분 색인을 타야 한다 - 쌓인
// 이력(놓은 점유 · 빠진 줄 행)에 비례해 훑으면 잠금을 쥔 시간이 이력과 함께 자란다. 놓은 행 수만 행과 살아 있는 행 몇을 심고 일반
// 계획(매개변수 값을 모르는 계획 - Tx 안 질의가 받는 계획)을 잰다.
//
// 선점 질의는 살아 있는 선점의 세션 색인(claim_live_by_session - 증분 046)을 탄다 - TestWindowQueriesUseIndexes 가 잰다.
func TestCardHoldsLaneAndQueueQueriesUseTheLiveIndexes(t *testing.T) {
	ctx := context.Background()
	s := newPGStore(t, lockTimeout)
	addProjectRow(t, s, "p")
	if err := s.UpsertMachine(ctx, model.Machine{ID: "m", Hostname: "m"}); err != nil {
		t.Fatal(err)
	}
	const ts = `'2026-01-01T00:00:00.000000Z'`
	pgExec(t, s, `INSERT INTO session(id, project, machine_id, worktree, cc_session_id, opened_at)
		SELECT 's' || i, 'p', 'm', '/w', 'cc-' || i, `+ts+` FROM generate_series(1, 200) AS i`)
	pgExec(t, s, `INSERT INTO resource_hold(project, resource, session_id, acquired_at, released_at)
		SELECT 'p', 'r' || (i % 50), 's' || (i % 200 + 1), `+ts+`, `+ts+` FROM generate_series(1, 20000) AS i`)
	pgExec(t, s, `INSERT INTO resource_hold(project, resource, session_id, acquired_at) VALUES ('p', 'live', 's1', `+ts+`)`)
	pgExec(t, s, `INSERT INTO landing_queue(project, session_id, enqueued_at, left_at, left_kind)
		SELECT 'p', 's' || (i % 200 + 1), `+ts+`, `+ts+`, 'ok' FROM generate_series(1, 20000) AS i`)
	pgExec(t, s, `INSERT INTO landing_queue(project, session_id, enqueued_at) VALUES ('p', 's1', `+ts+`)`)
	pgExec(t, s, `ANALYZE resource_hold`)
	pgExec(t, s, `ANALYZE landing_queue`)

	c, err := s.db.raw.Conn(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	simple := pgx.QueryExecModeSimpleProtocol
	if _, err := c.ExecContext(ctx, `SET plan_cache_mode = force_generic_plan`, simple); err != nil {
		t.Fatal(err)
	}
	for i, st := range []struct {
		name, sql, rel string
		indexes        []string // 살아 있는 행만 담는 부분 색인(WHERE … IS NULL)
	}{
		{"레인", cardLanesQuery, "resource_hold", []string{"resource_one_holder"}},
		{"줄 행", cardQueueQuery, "landing_queue", []string{"landing_queue_one_live_per_session", "landing_queue_waiting"}},
	} {
		t.Run(st.name, func(t *testing.T) {
			bound, err := enginePG.bind(st.sql)
			if err != nil {
				t.Fatal(err)
			}
			name := "holds" + string(rune('0'+i))
			if _, err := c.ExecContext(ctx, "PREPARE "+name+" AS "+bound, simple); err != nil {
				t.Fatalf("PREPARE: %v", err)
			}
			var raw string
			if err := c.QueryRowContext(ctx, "EXPLAIN (FORMAT JSON) EXECUTE "+name+"('s1')", simple).Scan(&raw); err != nil {
				t.Fatalf("EXPLAIN: %v", err)
			}
			var plans []struct {
				Plan planNode `json:"Plan"`
			}
			if err := json.Unmarshal([]byte(raw), &plans); err != nil || len(plans) != 1 {
				t.Fatalf("계획을 못 읽었다(%v): %s", err, raw)
			}
			usesIndex := false
			plans[0].Plan.walk(func(n planNode) {
				if n.Type == "Seq Scan" && n.Relation == st.rel {
					t.Fatalf("%s 를 Seq Scan 으로 읽는다:\n%s", st.rel, raw)
				}
				if slices.Contains(st.indexes, n.Index) {
					usesIndex = true
				}
			})
			if !usesIndex {
				t.Fatalf("%s 를 살아 있는 행 색인 %v 로 안 읽는다:\n%s", st.rel, st.indexes, raw)
			}
		})
	}

	// 셈이 실제로 살아 있는 것만 센다(놓은 행 · 빠진 줄 행은 안 센다).
	var h CardHolds
	if err := s.Tx(ctx, func(tx *Tx) error {
		var err error
		h, err = tx.CardHolds("s1")
		return err
	}); err != nil {
		t.Fatal(err)
	}
	if len(h.Claims) != 0 || len(h.Lanes) != 1 || h.Lanes[0].Item != "live" || len(h.Queue) != 1 {
		t.Fatalf("s1 의 보유물 = %+v, want 레인 live 하나 · 줄 행 하나", h)
	}
}
