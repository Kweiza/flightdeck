package store

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/kweiza/flightdeck/internal/model"
)

// 서브 프로젝트 건강 재료(readHealth)를 잰다: 정의 · 머리와 한 시점, 단계마다 실패가 건강 축에만 갇힘(앞 축은 그대로), 기준 조회의
// 색인, ack 없음과 ack 기준의 구별.

// healthLedger 는 정의 board(rev 1 set) · ack(rev 2) · 살아 있는 선점 하나가 있는 원장이다.
func healthLedger(t *testing.T, s *Store) model.Session {
	t.Helper()
	seed(t, s, "p")
	subprojectAccount(t, s, "a1")
	r := ackRevision()
	r.Op, r.Name, r.BaseSHA, r.BaseTop = model.SubprojectSet, "board", "c1", nil
	reviseSubproject(t, s, "p", r, []string{"board"})
	reviseSubproject(t, s, "p", ackRevision(), nil)
	mustItem(t, s, "p", "it")
	sess := mustSession(t, s, "p", "cc-a")
	if _, err := s.ClaimItem(context.Background(), "p", "it", sess.ID, time.Now()); err != nil {
		t.Fatal(err)
	}
	return sess
}

// 건강 재료는 정의 · 머리와 같은 시점이다: 정의를 읽은 뒤 다른 연결이 set · ack · 선점을 커밋해도 건강 재료(머리 · 기준 · 선점 ·
// 마지막 set)에 섞이지 않는다 - 섞이면 칠 명령의 --rev 와 기준이 본 적 없는 정의에 맞춰진다. 다음 읽기는 다 본다.
func TestHealthIsOneMomentWithDefinitions(t *testing.T) {
	onLedger(t, func(t *testing.T, s *Store) {
		ctx := context.Background()
		sess := healthLedger(t, s)
		fired := false
		s.snapshotGap = func() {
			if fired {
				return
			}
			fired = true
			r := ackRevision()
			r.Op, r.Name, r.BaseSHA, r.BaseTop = model.SubprojectSet, "board", "c3", nil
			reviseSubproject(t, s, "p", r, []string{"web/board"})
			a := ackRevision()
			a.BaseTop = []string{"server", "web"}
			reviseSubproject(t, s, "p", a, nil)
			mustItem(t, s, "p", "it2")
			other := mustSession(t, s, "p", "cc-b")
			if _, err := s.ClaimItem(ctx, "p", "it2", other.ID, time.Now()); err != nil {
				t.Error(err)
			}
		}
		snap, err := s.SubprojectSnapshot(ctx, "p", 0, false, time.Time{})
		s.snapshotGap = nil
		if err != nil || !fired || snap.Health == nil {
			t.Fatalf("스냅숏 = %v (끼움 %v) %+v", err, fired, snap.Health)
		}
		h := *snap.Health
		if h.Err != nil || h.Rev != 2 || snap.Rev != 2 || !h.BaseKnown || h.BaseRev != 2 || !slices.Equal(h.BaseTop, []string{"server"}) ||
			len(h.Heads) != 1 || h.Heads[0].Session != sess.ID || h.Heads[0].Worktree != "/w/cc-a" || h.LastSet["board"] != "c1" {
			t.Fatalf("끼움 뒤 커밋이 건강 재료에 섞였다: %+v", h)
		}
		next, err := s.SubprojectSnapshot(ctx, "p", 0, false, time.Time{})
		if err != nil || next.Health.Rev != 4 || next.Health.BaseRev != 4 || len(next.Health.Heads) != 2 || next.Health.LastSet["board"] != "c3" {
			t.Fatalf("다음 읽기가 끼움을 못 봤다: %+v %v", next.Health, err)
		}
	})
}

// 건강 질의가 단계 하나에서 실패하면(진짜 질의 실패 - 트랜잭션이 버려진다) 스냅숏은 서고 앞 축(정의 · 이력 · 갈래 · 열린 항목)은
// 그대로이며, 건강 축만 Stage · Err 를 싣고 앞 단계 칸은 남는다. 정의가 없으면 건강 질의를 아예 안 한다.
func TestHealthFaultStaysOnHealthAxis(t *testing.T) {
	onLedger(t, func(t *testing.T, s *Store) {
		ctx := context.Background()
		healthLedger(t, s)
		for _, stage := range []string{HealthStageProject, HealthStageHeads, HealthStageMoves, HealthStageBase} {
			s.healthFault = func(st string) bool { return st == stage }
			snap, err := s.SubprojectSnapshot(ctx, "p", SubprojectHistoryMax, true, time.Time{})
			if err != nil || snap.Health == nil || len(snap.Defs) != 1 || len(snap.History) != 2 || snap.Rev != 2 {
				t.Fatalf("%s: 앞 축이 죽었다: %v %+v", stage, err, snap)
			}
			h := snap.Health
			if h.Stage != stage || h.Err == nil {
				t.Fatalf("%s: 건강 축에 안 실렸다: %+v", stage, h)
			}
			if h.BaseKnown || h.BaseTop != nil || h.BaseRev != 0 {
				t.Errorf("%s: 못 읽은 기준이 남았다: %+v", stage, h)
			}
			if stage == HealthStageBase && (len(h.Heads) != 1 || h.LastSet["board"] != "c1") {
				t.Errorf("기준만 실패: 앞 단계(선점 · 옮김 기준)가 남아야 한다: %+v", h)
			}
			if stage == HealthStageMoves && len(h.Heads) != 1 {
				t.Errorf("옮김 기준 실패: 선점이 남아야 한다: %+v", h)
			}

			open, err := s.OpenSnapshot(ctx, "p", time.Time{})
			if err != nil || len(open.Branch.Cards) != 1 || open.Branch.Err != nil || len(open.Branch.Source.Defs) != 1 || open.Health == nil {
				t.Fatalf("%s: 보드 스냅숏 앞 축이 죽었다: %v %+v", stage, err, open)
			}
			if stage == HealthStageMoves { // 보드는 옮김 기준을 안 묻는다 - 그 단계의 끼움은 다음(기준) 질의 전에 걸린다
				if open.Health.Stage != HealthStageMoves {
					t.Errorf("보드 옮김 단계: %+v", open.Health)
				}
			} else if open.Health.Stage != stage || open.Health.LastSet != nil {
				t.Errorf("%s: 보드 건강 축: %+v", stage, open.Health)
			}
		}
		s.healthFault = nil
		pgExec(t, s, `DELETE FROM project_subproject`)
		var asked []string
		s.healthFault = func(st string) bool { asked = append(asked, st); return false }
		snap, err := s.SubprojectSnapshot(ctx, "p", 0, false, time.Time{})
		open, err2 := s.OpenSnapshot(ctx, "p", time.Time{})
		s.healthFault = nil
		if err != nil || err2 != nil || snap.Health != nil || open.Health != nil || len(asked) != 0 {
			t.Fatalf("정의 0 인데 건강 질의를 했다: %v %v %+v %+v %v", err, err2, snap.Health, open.Health, asked)
		}
	})
}

// ack 가 없으면 기준을 모른다(오류가 아니다), 있으면 그 개정의 base_top 이다 - 빈 목록 [] 도 아는 기준이다.
func TestHealthBaseKnownOnlyWithAck(t *testing.T) {
	onLedger(t, func(t *testing.T, s *Store) {
		ctx := context.Background()
		seed(t, s, "p")
		subprojectAccount(t, s, "a1")
		r := ackRevision()
		r.Op, r.Name, r.BaseSHA, r.BaseTop = model.SubprojectSet, "board", "", nil
		reviseSubproject(t, s, "p", r, []string{"board"})
		snap, err := s.SubprojectSnapshot(ctx, "p", 0, false, time.Time{})
		if err != nil || snap.Health == nil || snap.Health.Err != nil || snap.Health.BaseKnown || snap.Health.LastSet["board"] != "" {
			t.Fatalf("ack 없음: %v %+v", err, snap.Health)
		}
		if _, ok := snap.Health.LastSet["board"]; !ok {
			t.Fatalf("기준 없이 쓴 set 도 이름은 실린다: %+v", snap.Health.LastSet)
		}
		a := ackRevision()
		a.BaseTop = []string{}
		reviseSubproject(t, s, "p", a, nil)
		snap, err = s.SubprojectSnapshot(ctx, "p", 0, false, time.Time{})
		if err != nil || !snap.Health.BaseKnown || snap.Health.BaseRev != 2 || snap.Health.BaseTop == nil || len(snap.Health.BaseTop) != 0 {
			t.Fatalf("빈 기준: %v %+v", err, snap.Health)
		}
	})
}

// 건강 질의의 일반 계획: 기준(ack)은 이름 색인 (project, name, rev) 의 name IS NULL 범위를 정렬 없이 한 칸, 마지막 set 은 정의마다
// 같은 색인의 한 칸이다 - PK (project, rev) 로 읽고 이름을 사후에 거르면 ack 없는 긴 이력을 다 훑는다.
func TestHealthQueriesUseKeys(t *testing.T) {
	onLedger(t, func(t *testing.T, s *Store) {
		ctx := context.Background()
		c, err := s.DB().Conn(ctx)
		if err != nil {
			t.Fatal(err)
		}
		defer c.Close()
		simple := pgx.QueryExecModeSimpleProtocol
		for _, set := range []string{"SET enable_seqscan = off", "SET plan_cache_mode = force_generic_plan"} {
			if _, err := c.ExecContext(ctx, set, simple); err != nil {
				t.Fatal(err)
			}
		}
		defer c.ExecContext(ctx, "RESET ALL", simple)
		for i, q := range []struct{ name, sql, args, key, cond string }{
			{"ack 기준", healthBaseSQL, "'p'", "project_subproject_revision_by_name", "name IS NULL"},
			{"마지막 set", healthLastSetSQL, "'p'", "project_subproject_revision_by_name", "name = d.name"},
		} {
			bound, err := enginePG.bind(q.sql)
			if err != nil {
				t.Fatal(err)
			}
			name := "hp" + strconv.Itoa(i)
			if _, err := c.ExecContext(ctx, "PREPARE "+name+" AS "+bound, simple); err != nil {
				t.Fatalf("%s PREPARE: %v", q.name, err)
			}
			var raw string
			if err := c.QueryRowContext(ctx, "EXPLAIN (FORMAT JSON) EXECUTE "+name+"("+q.args+")", simple).Scan(&raw); err != nil {
				t.Fatalf("%s EXPLAIN: %v", q.name, err)
			}
			var plans []struct {
				Plan planNode `json:"Plan"`
			}
			if err := json.Unmarshal([]byte(raw), &plans); err != nil || len(plans) != 1 {
				t.Fatalf("%s 계획을 못 읽었다(%v): %s", q.name, err, raw)
			}
			hit, sorted := false, false
			plans[0].Plan.walk(func(n planNode) {
				hit = hit || (n.Index == q.key && strings.Contains(n.IndexCond, q.cond))
				sorted = sorted || n.Type == "Sort" || n.Type == "Incremental Sort"
			})
			if !hit || sorted {
				t.Errorf("%s 의 일반 계획이 %s 범위(%s)를 정렬 없이 안 탄다(정렬 %v):\n%s", q.name, q.key, q.cond, sorted, raw)
			}
		}
	})
}

// land · finish 꼬리의 재료(DriftSnapshot): 정의를 먼저 읽고 없으면 끝낸다(세션 · 건강 질의 0 - 없는 세션 id 도 묻지 않는다). 있으면 같은
// 스냅숏에서 세션과 건강 재료(옮김 기준은 안 읽는다)를 싣고, 건강 질의가 실패해도 그 축(Stage)만이다.
func TestDriftSnapshotReadsDefinitionsFirst(t *testing.T) {
	onLedger(t, func(t *testing.T, s *Store) {
		ctx := context.Background()
		sess := healthLedger(t, s)
		d, err := s.DriftSnapshot(ctx, "p", sess.ID, nil)
		if err != nil || d.Health == nil || d.Health.Stage != "" || d.Session.ID != sess.ID || d.Session.Worktree != "/w/cc-a" ||
			len(d.Branch.Defs) != 1 || d.Health.LastSet != nil || d.Health.Rev != 2 || !d.Health.BaseKnown || len(d.Health.Heads) != 1 {
			t.Fatalf("정의 있음: %v %+v", err, d)
		}
		s.healthFault = func(st string) bool { return st == HealthStageHeads }
		d, err = s.DriftSnapshot(ctx, "p", sess.ID, nil)
		s.healthFault = nil
		if err != nil || d.Health == nil || d.Health.Stage != HealthStageHeads || d.Session.ID != sess.ID {
			t.Fatalf("건강 질의 실패는 그 축만: %v %+v", err, d)
		}
		if _, err := s.DriftSnapshot(ctx, "p", "no-such", nil); err == nil {
			t.Fatal("정의가 있으면 세션을 읽는다 - 없는 세션은 오류다")
		}

		pgExec(t, s, `DELETE FROM project_subproject`)
		var asked []string
		s.healthFault = func(st string) bool { asked = append(asked, st); return false }
		d, err = s.DriftSnapshot(ctx, "p", "no-such", nil)
		s.healthFault = nil
		if err != nil || d.Health != nil || d.Session.ID != "" || len(asked) != 0 {
			t.Fatalf("정의 0 인데 더 물었다: %v %+v %v", err, d, asked)
		}
	})
}

// 건강 질의는 부르는 쪽 예산(스냅숏 앞에서 잰 기한)의 남은 몫으로 묶인다: 다른 연결이 선점 축의 표(session)를 잠그고 있어도 스냅숏은
// 연결의 lock_timeout(5초)이 아니라 그 남은 몫에 서고, 앞 축(정의 · 이력 · 갈래 · 열린 항목)은 살며 건강 축만 그 단계의 실패다. 기한이
// 이미 지났으면 건강 질의를 하지 않는다. 기한이 없으면(꼬리 - ctx 가 묶는다) 묶지 않는다.
func TestHealthWaitsOnlyWithinTheBudget(t *testing.T) {
	onLedger(t, func(t *testing.T, s *Store) {
		ctx := context.Background()
		healthLedger(t, s)
		c, err := s.DB().Conn(ctx)
		if err != nil {
			t.Fatal(err)
		}
		defer c.Close()
		lock, err := c.BeginTx(ctx, nil)
		if err != nil {
			t.Fatal(err)
		}
		defer lock.Rollback()
		if _, err := lock.ExecContext(ctx, `LOCK TABLE session IN ACCESS EXCLUSIVE MODE`); err != nil {
			t.Fatal(err)
		}
		start := time.Now()
		snap, err := s.SubprojectSnapshot(ctx, "p", SubprojectHistoryMax, true, time.Now().Add(300*time.Millisecond))
		if el := time.Since(start); err != nil || el > 2*time.Second || len(snap.Defs) != 1 || len(snap.History) != 2 || snap.Health == nil ||
			snap.Health.Stage != HealthStageHeads || snap.Health.Err == nil {
			t.Fatalf("GET 스냅숏(%v): %v %+v", el, err, snap.Health)
		}
		start = time.Now()
		open, err := s.OpenSnapshot(ctx, "p", time.Now().Add(300*time.Millisecond))
		if el := time.Since(start); err != nil || el > 2*time.Second || len(open.Branch.Cards) != 1 || open.Health == nil ||
			open.Health.Stage != HealthStageHeads {
			t.Fatalf("보드 스냅숏(%v): %v %+v", el, err, open.Health)
		}
		if err := lock.Rollback(); err != nil {
			t.Fatal(err)
		}

		var asked []string
		s.healthFault = func(st string) bool { asked = append(asked, st); return false }
		snap, err = s.SubprojectSnapshot(ctx, "p", 0, false, time.Now().Add(-time.Second))
		s.healthFault = nil
		if err != nil || len(snap.Defs) != 1 || snap.Health == nil || snap.Health.Stage != HealthStageProject || len(asked) != 0 ||
			!errors.Is(snap.Health.Err, context.DeadlineExceeded) {
			t.Fatalf("지난 기한: %v %+v · 물은 단계 %v", err, snap.Health, asked)
		}
		if snap, err = s.SubprojectSnapshot(ctx, "p", 0, false, time.Time{}); err != nil || snap.Health == nil || snap.Health.Err != nil {
			t.Fatalf("기한 없음: %v %+v", err, snap.Health)
		}
	})
}

// statement_timeout 은 문장마다 새로 재는 상한이라 한 번 건 값은 합계 예산이 아니다: 건강 문장 둘이 각각 예산보다 짧게 기다려도(선점 ·
// ack 기준 단계 앞에 끼운 pg_sleep) 스냅숏은 예산 안에서 돌아오고, 남은 몫을 넘긴 둘째 단계만 실패다(문장마다 남은 몫을 다시 건다).
func TestHealthStatementsShareOneBudget(t *testing.T) {
	onLedger(t, func(t *testing.T, s *Store) {
		ctx := context.Background()
		healthLedger(t, s)
		const budget, wait = 1500 * time.Millisecond, time.Second
		var slept []string
		s.healthSlow = func(st string) time.Duration {
			if st == HealthStageHeads || st == HealthStageBase {
				slept = append(slept, st)
				return wait
			}
			return 0
		}
		defer func() { s.healthSlow = nil }()
		start := time.Now()
		snap, err := s.SubprojectSnapshot(ctx, "p", 0, false, start.Add(budget))
		el := time.Since(start)
		if err != nil || snap.Health == nil || !slices.Equal(slept, []string{HealthStageHeads, HealthStageBase}) {
			t.Fatalf("스냅숏: %v %+v · 끼운 단계 %v", err, snap.Health, slept)
		}
		if el > budget+300*time.Millisecond {
			t.Fatalf("건강 문장 합계가 예산(%v)을 넘었다: %v", budget, el)
		}
		if h := snap.Health; h.Stage != HealthStageBase || len(h.Heads) != 1 || h.BaseKnown || len(snap.Defs) != 1 {
			t.Fatalf("남은 몫을 넘긴 둘째 단계만 실패여야 한다: %+v", h)
		}
	})
}

// 남은 몫은 SET 마다 보내기 직전에 재고, 두 SET 을 보낸 뒤 문장 직전에 한 번 더 잰다: SET 응답을 기다리는 동안 기한이 지났으면(시계 끼움
// 자리 - 문장 직전에만 기한 뒤) 그 문장을 안 부르고 timeout 이다. 앞에서 잰 몫으로 문장을 부르면 지난 기한에 문장이 선다.
func TestHealthBudgetRechecksAfterTheSets(t *testing.T) {
	onLedger(t, func(t *testing.T, s *Store) {
		ctx := context.Background()
		healthLedger(t, s)
		by := time.Now().Add(time.Hour)
		var at []string
		s.healthClock = func(p string) time.Time {
			at = append(at, p)
			if p == healthClockStatement {
				return by.Add(time.Millisecond) // SET 들의 응답이 늦어 기한이 지났다
			}
			return time.Now()
		}
		var asked []string
		s.healthSlow = func(st string) time.Duration { asked = append(asked, st); return 0 }
		defer func() { s.healthClock, s.healthSlow = nil, nil }()
		snap, err := s.SubprojectSnapshot(ctx, "p", 0, false, by)
		if err != nil || snap.Health == nil || len(snap.Defs) != 1 || snap.Health.Stage != HealthStageProject ||
			!errors.Is(snap.Health.Err, context.DeadlineExceeded) || len(asked) != 0 {
			t.Fatalf("SET 뒤 지난 기한: %v %+v · 부른 문장 %v", err, snap.Health, asked)
		}
		if want := []string{"statement_timeout", "lock_timeout", healthClockStatement}; !slices.Equal(at, want) {
			t.Fatalf("남은 몫을 잰 자리 %v, 기대 %v", at, want)
		}

		// 기한 안이면 단계마다 같은 세 자리를 재고 다 읽는다.
		at = nil
		s.healthClock = func(p string) time.Time { at = append(at, p); return time.Now() }
		if snap, err = s.SubprojectSnapshot(ctx, "p", 0, false, by); err != nil || snap.Health == nil || snap.Health.Err != nil ||
			len(at) == 0 || len(at)%3 != 0 {
			t.Fatalf("기한 안: %v %+v · 잰 자리 %v", err, snap.Health, at)
		}
	})
}

// TestBoardSnapshotHealthOnlyWhenAsked 는 칸반 스냅숏의 건강 축이 물을 때만 읽히는가다(BoardAxes.Health): 구조 축만 묻는 질의 한 장
// (/ui/query.json - 머리가 없다)은 정의가 있어도 건강 질의를 안 하고(끼움이 한 번도 안 불린다) Health 가 nil 이다. 칸반은 묻고 읽는다.
func TestBoardSnapshotHealthOnlyWhenAsked(t *testing.T) {
	onLedger(t, func(t *testing.T, s *Store) {
		ctx := context.Background()
		healthLedger(t, s)
		var asked []string
		s.healthFault = func(st string) bool { asked = append(asked, st); return false }
		t.Cleanup(func() { s.healthFault = nil })
		off, err := s.BoardSnapshot(ctx, "p", 30, BoardAxes{Structure: true})
		if err != nil || off.Structure == nil || off.Structure.Health != nil || len(asked) != 0 || len(off.Structure.Branch.Source.Defs) != 1 {
			t.Fatalf("건강을 안 물은 스냅숏 = %v, 건강 %+v, 질의 %v", err, off.Structure, asked)
		}
		on, err := s.BoardSnapshot(ctx, "p", 30, BoardAxes{Structure: true, Health: true})
		if err != nil || on.Structure == nil || on.Structure.Health == nil || len(asked) == 0 {
			t.Fatalf("건강을 물은 스냅숏 = %v, 건강 %+v, 질의 %v", err, on.Structure, asked)
		}
	})
}
