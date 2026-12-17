package store

import (
	"context"
	"database/sql"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/kweiza/flightdeck/internal/model"
	"github.com/kweiza/flightdeck/internal/store/storetest"
)

// displayPair 는 같은 원장에 업무 Store 와 표시 원장(Display)을 따로 연다. dsn 도 낸다(밖의 연결이 표를 잠그는 시험).
func displayPair(t *testing.T) (*Store, *Display, string) {
	t.Helper()
	dsn := storetest.New(t)
	s, err := openPG(ParseTarget(dsn), quietLog(), lockTimeout)
	if err != nil {
		t.Fatalf("openPG: %v", err)
	}
	t.Cleanup(func() { _ = s.Close() })
	stamp(t, s, SchemaVersion)
	d, err := OpenDisplay(dsn, quietLog())
	if err != nil {
		t.Fatalf("OpenDisplay: %v", err)
	}
	t.Cleanup(func() { _ = d.Close() })
	seed(t, s, "p")
	for _, id := range []string{"a", "b"} {
		if err := s.AddItem(context.Background(), model.Item{Project: "p", ID: id, Title: id, Body: id}); err != nil {
			t.Fatalf("항목 %s: %v", id, err)
		}
	}
	return s, d, dsn
}

func scalar(t *testing.T, s *Store, q string) int64 {
	t.Helper()
	var n sql.NullInt64
	if err := s.db.QueryRowContext(context.Background(), q).Scan(&n); err != nil {
		t.Fatalf("%s: %v", q, err)
	}
	return n.Int64
}

// TestDisplayRunStartEndOwnNumberSpace 는 시작 · 끝 · 읽기와, 그 사이 업무 번호(event.id · 대화 순번)가 그대로인지 잰다.
func TestDisplayRunStartEndOwnNumberSpace(t *testing.T) {
	ctx := context.Background()
	s, d, _ := displayPair(t)
	s.LogEvent(ctx, "k", "p", "", nil)
	evBefore, clockBefore := scalar(t, s, `SELECT max(id) FROM event`), scalar(t, s, `SELECT count(*) FROM conversation_clock`)
	now := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)

	res, err := d.RunStart(ctx, RunStart{Machine: "m1", Account: "acc", ToolUse: "toolu_1", CC: "cc1", Project: "p", Items: []string{"a", "nope", "b"}, Now: now})
	if err != nil {
		t.Fatal(err)
	}
	if got := []RunCardResult{{"a", RunStarted}, {"nope", RunUnknown}, {"b", RunStarted}}; len(res) != 3 || res[0] != got[0] || res[1] != got[1] || res[2] != got[2] {
		t.Fatalf("시작 결과 %v(기대 %v)", res, got)
	}
	if res, _ := d.RunStart(ctx, RunStart{Machine: "m1", Account: "acc", ToolUse: "toolu_1", CC: "cc1", Project: "p", Items: []string{"a"}, Now: now}); res[0].Result != RunDuplicate {
		t.Fatalf("같은 시작 다시: %v", res)
	}
	// 남의 기계는 끝내지 못한다(없음과 같은 0)
	if n, err := d.RunEnd(ctx, RunEnd{Machine: "m2", ToolUse: "toolu_1", Now: now}); err != nil || n != 0 {
		t.Fatalf("남의 기계 끝: %d %v", n, err)
	}
	if n, err := d.RunEnd(ctx, RunEnd{Machine: "m1", ToolUse: "toolu_1", AgentID: "ag1", Now: now.Add(time.Minute)}); err != nil || n != 2 {
		t.Fatalf("끝: %d %v(기대 카드 둘)", n, err)
	}
	if n, _ := d.RunEnd(ctx, RunEnd{Machine: "m1", ToolUse: "toolu_1", Now: now.Add(2 * time.Minute)}); n != 0 {
		t.Fatalf("이미 끝난 run 을 다시 끝냈다: %d", n)
	}
	runs, err := d.RunsOf(ctx, "p")
	if err != nil || len(runs) != 2 {
		t.Fatalf("읽기: %v %v", runs, err)
	}
	for _, r := range runs {
		if !r.EndedAt.Equal(now.Add(time.Minute)) || !r.StartedAt.Equal(now) {
			t.Errorf("행 %+v", r)
		}
	}
	if got := scalar(t, s, `SELECT max(id) FROM event`); got != evBefore {
		t.Errorf("표시가 업무 event 번호를 썼다: %d → %d", evBefore, got)
	}
	if got := scalar(t, s, `SELECT count(*) FROM conversation_clock`); got != clockBefore {
		t.Errorf("표시가 대화 순번 행을 썼다: %d → %d", clockBefore, got)
	}
	// 업무 event 의 다음 번호는 표시가 없던 것처럼 바로 다음이다
	s.LogEvent(ctx, "k", "p", "", nil)
	if got := scalar(t, s, `SELECT max(id) FROM event`); got != evBefore+1 {
		t.Errorf("다음 event 번호 %d(기대 %d)", got, evBefore+1)
	}
	// 오래된 행은 다음 시작 보고가 지운다
	if _, err := d.RunStart(ctx, RunStart{Machine: "m1", Account: "acc", ToolUse: "toolu_2", CC: "cc1", Project: "p", Items: []string{"a"}, Now: now.Add(RunKeep + time.Hour)}); err != nil {
		t.Fatal(err)
	}
	if runs, _ := d.RunsOf(ctx, "p"); len(runs) != 1 || runs[0].ToolUse != "toolu_2" {
		t.Errorf("정리 뒤 %v(기대 toolu_2 하나)", runs)
	}
}

// TestDisplayPoolCannotStarveBusiness 는 표시 원장이 막혀 표시 요청이 표시 풀을 다 쥐고 기다리는 동안, 업무 쓰기 · 읽기가 업무 풀에서
// 곧바로 도는지 잰다(표시 풀 상한 · 문장 상한).
func TestDisplayPoolCannotStarveBusiness(t *testing.T) {
	ctx := context.Background()
	s, d, dsn := displayPair(t)
	// 업무 풀 밖의 연결 하나가 worker_run 을 배타로 잠근다 - 표시 읽기 · 쓰기가 모두 그 잠금에서 선다.
	raw, err := sql.Open("pgx", dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer raw.Close()
	tx, err := raw.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	if _, err := tx.ExecContext(ctx, `LOCK TABLE worker_run IN ACCESS EXCLUSIVE MODE`); err != nil {
		t.Fatal(err)
	}
	const readers = 8
	var wg sync.WaitGroup
	errs := make(chan error, readers)
	for i := 0; i < readers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, err := d.RunsOf(ctx, "p")
			errs <- err
		}()
	}
	// 표시 연결이 다 잡혀 기다리기 시작할 때까지
	deadline := time.Now().Add(3 * time.Second)
	for d.s.db.raw.Stats().InUse < displayPoolMax && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	if got := d.s.db.raw.Stats().InUse; got != displayPoolMax {
		t.Fatalf("표시 풀 사용 %d(기대 상한 %d 가 다 찼다)", got, displayPoolMax)
	}
	start := time.Now()
	if err := s.AddItem(ctx, model.Item{Project: "p", ID: "c", Title: "c", Body: "c"}); err != nil {
		t.Fatalf("표시가 막힌 동안 업무 쓰기가 실패했다: %v", err)
	}
	if _, err := s.GetItem(ctx, "p", "c"); err != nil {
		t.Fatalf("표시가 막힌 동안 업무 읽기가 실패했다: %v", err)
	}
	if el := time.Since(start); el > 500*time.Millisecond {
		t.Errorf("업무가 표시 대기에 묶였다: %v", el)
	}
	if got := s.db.raw.Stats().WaitCount; got != 0 {
		t.Errorf("업무 풀이 연결을 기다렸다: %d", got)
	}
	wg.Wait()
	close(errs)
	failed := 0
	for err := range errs {
		if err != nil {
			failed++
		}
	}
	if failed == 0 {
		t.Error("표시 읽기가 하나도 잠금에서 안 막혔다 - 시험이 교란을 못 만들었다")
	}
}

// TestMigrate049DownClearsRunRows 는 표시 행이 있는 원장도 49→48 로 내려가는지 잰다 - worker_run 은 버려도 되는 표시 데이터라(생존 표)
// 내림이 비우고 내린다. 행이 있다고 거절하면 표시 하나가 배포 되돌리기를 막는다. 다시 올리면 갓 깐 판 49 와 같다.
func TestMigrate049DownClearsRunRows(t *testing.T) {
	ctx := context.Background()
	_, fresh48 := ledgerAtVersion(t, 48)
	want48 := catalogSnapshot(t, fresh48)
	_, fresh49 := ledgerAtVersion(t, 49)
	want49 := catalogSnapshot(t, fresh49)

	path, s := ledgerAtVersion(t, 49)
	if _, err := s.db.ExecContext(ctx, `INSERT INTO worker_run(machine_id, account_id, tool_use_id, project, item_id, cc_session_id, started_at)
		VALUES ('m', 'a', 'toolu_1', 'p', 'a', 'cc', '2026-01-01T00:00:00.000000Z')`); err != nil {
		t.Fatalf("run 행: %v", err)
	}
	if err := MigrateTo(ctx, path, 48, quietLog()); err != nil {
		t.Fatalf("run 행이 있는 49→48 내림: %v", err)
	}
	if got := catalogSnapshot(t, s); !slices.Equal(got, want48) {
		t.Fatalf("49→48 내린 원장이 갓 깐 판 48 과 다르다:\n받음 %v\n기대 %v", got, want48)
	}
	if err := raiseLedger(t, path, 49, nil); err != nil {
		t.Fatalf("48→49 다시 올리기: %v", err)
	}
	if got := catalogSnapshot(t, s); !slices.Equal(got, want49) {
		t.Fatalf("다시 올린 판 49 가 갓 깐 판 49 와 다르다:\n받음 %v\n기대 %v", got, want49)
	}
	if n := scalar(t, s, `SELECT count(*) FROM worker_run`); n != 0 {
		t.Fatalf("다시 올린 worker_run 에 행 %d", n)
	}
}
