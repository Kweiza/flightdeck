package store

import (
	"context"
	"errors"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// 스키마 키 시험: 관측 적재(ObsTx)는 스키마 키를 공유로, 이전 실행기는 배타로 잡는다. 관측 적재는 그 키를 받은 뒤 판을 재고,
// 프로젝트 행을 FOR KEY SHARE 로 잡는다. 지우기(RemoveProject)는 셈 앞에 그 행을 FOR UPDATE 로 잡는다.

// advisoryWait 는 권고 잠금을 기다리는(또는 쥔) 백엔드 하나의 좌표다.
type advisoryWait struct {
	pid   int64
	key   int64 // bigint 한 개 공간이면 그 키, int4 두 개 공간이면 (첫 키 << 32 | 둘째 키)
	sub   int64 // objsubid - 1 = bigint 한 개 공간, 2 = int4 두 개 공간
	mode  string
	query string
}

// advisoryLocks 는 이 DB 의 권고 잠금 가운데 granted 가 맞는 것들이다(다른 백엔드만).
func advisoryLocks(t *testing.T, s *Store, granted bool) []advisoryWait {
	t.Helper()
	rows, err := s.db.QueryContext(context.Background(), `SELECT l.pid::bigint, (l.classid::bigint << 32) | l.objid::bigint,
			l.objsubid::bigint, l.mode, COALESCE(a.query, '')
		FROM pg_catalog.pg_locks l JOIN pg_catalog.pg_database d ON d.oid = l.database
		LEFT JOIN pg_catalog.pg_stat_activity a ON a.pid = l.pid
		WHERE l.locktype = 'advisory' AND l.granted = ? AND d.datname = current_database() AND l.pid <> pg_backend_pid()
		ORDER BY l.pid, l.mode`, granted)
	if err != nil {
		t.Fatalf("권고 잠금 읽기: %v", err)
	}
	defer rows.Close()
	var out []advisoryWait
	for rows.Next() {
		var w advisoryWait
		if err := rows.Scan(&w.pid, &w.key, &w.sub, &w.mode, &w.query); err != nil {
			t.Fatalf("권고 잠금 읽기: %v", err)
		}
		out = append(out, w)
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("권고 잠금 읽기: %v", err)
	}
	return out
}

// lockWaitQueries 는 이 DB 에서 잠금(행 · 권고 어느 쪽이든)을 기다리는 다른 백엔드들의 지금 문장이다.
func lockWaitQueries(t *testing.T, s *Store) []string {
	t.Helper()
	return scanStrings(t, s, `SELECT query FROM pg_catalog.pg_stat_activity
		WHERE datname = current_database() AND wait_event_type = 'Lock' AND pid <> pg_backend_pid() ORDER BY pid`)
}

// countingObs 는 부른 횟수를 세는 관측 적재 클로저다 - 관문(obsGate)을 지났는가를 잰다.
func countingObs(n *atomic.Int64) func(*ObsTx) error {
	return func(*ObsTx) error { n.Add(1); return nil }
}

func addProjectRow(t *testing.T, s *Store, id string) {
	t.Helper()
	pgExec(t, s, `INSERT INTO project(id, path, created_at) VALUES (?, ?, 't')`, id, "/"+id)
}

// TestPGObsTxWaitsOnTheRunnersSchemaLock 는 실행기가 세 키를 쥔 동안 관측 적재가 **스키마 키 · 공유 모드 · 자기 PID** 로
// 기다리고, 실행기가 놓으면 커밋하는지 잰다. 실행기는 그 키를 배타로 쥔다.
func TestPGObsTxWaitsOnTheRunnersSchemaLock(t *testing.T) {
	ctx := context.Background()
	s := newPGStore(t, lockTimeout)
	addProjectRow(t, s, "p1")
	sess, err := s.openMigrateSession(ctx)
	if err != nil {
		t.Fatalf("실행기 세션: %v", err)
	}
	released := false
	defer func() {
		if !released {
			sess.release()
		}
	}()
	var runner int64
	if err := sess.QueryRowContext(ctx, `SELECT pg_backend_pid()`).Scan(&runner); err != nil {
		t.Fatal(err)
	}
	var holders []advisoryWait
	for _, l := range advisoryLocks(t, s, true) {
		if l.sub == 1 && l.key == schemaLockKey {
			holders = append(holders, l)
		}
	}
	if len(holders) != 1 || holders[0].pid != runner || holders[0].mode != "ExclusiveLock" {
		t.Fatalf("스키마 키를 실행기(pid %d)가 배타로 쥐지 않았다: %+v", runner, holders)
	}

	var calls atomic.Int64
	done := make(chan error, 1)
	go func() { done <- s.ObsTx(ctx, "d1", "p1", countingObs(&calls)) }()
	if finished, err := finishedOr(t, "관측 적재가 잠금에서 선다", done, lockWaiter(t, s)); finished {
		t.Fatalf("실행기가 세 키를 쥔 동안 관측 적재가 끝났다: %v", err)
	}
	w := advisoryLocks(t, s, false)
	if len(w) != 1 || w[0].sub != 1 || w[0].key != schemaLockKey || w[0].mode != "ShareLock" || w[0].pid == runner ||
		!strings.Contains(w[0].query, "pg_advisory_xact_lock_shared") {
		t.Fatalf("관측 적재가 스키마 키 · 공유 모드 · 자기 문장으로 기다리지 않는다(스키마 키 %x, 실행기 pid %d): %+v",
			schemaLockKey, runner, w)
	}
	if calls.Load() != 0 {
		t.Fatal("기다리는 관측 적재가 관문을 지났다")
	}

	sess.release()
	released = true
	if err := <-done; err != nil {
		t.Fatalf("실행기가 놓은 뒤 관측 적재: %v", err)
	}
	if calls.Load() != 1 {
		t.Fatalf("관측 적재 클로저가 %d번 불렸다(기대 1)", calls.Load())
	}
}

// TestPGObsTxRechecksTheVersionAfterTheLock 은 실행기를 기다리던 관측 적재가 그사이 판이 바뀌었으면 아무것도 안 쓰고 닫힌 실패로
// 끝나는지 잰다(판을 잠금 뒤에 읽는다). 내림 뒤 사라진 표, 올림 뒤 옛 서버가 모르는 표를 쓰지 않는다.
func TestPGObsTxRechecksTheVersionAfterTheLock(t *testing.T) {
	ctx := context.Background()
	s := newPGStore(t, lockTimeout)
	addProjectRow(t, s, "p1")
	sess, err := s.openMigrateSession(ctx)
	if err != nil {
		t.Fatalf("실행기 세션: %v", err)
	}
	defer sess.release()
	var calls atomic.Int64
	done := make(chan error, 1)
	go func() { done <- s.ObsTx(ctx, "d1", "p1", countingObs(&calls)) }()
	if finished, err := finishedOr(t, "관측 적재가 잠금에서 선다", done, lockWaiter(t, s)); finished {
		t.Fatalf("실행기가 쥔 동안 관측 적재가 끝났다: %v", err)
	}
	if _, err := sess.ExecContext(ctx, `INSERT INTO schema_version(version, applied_at) VALUES (?, ?)`,
		SchemaVersion+1, fmtTime(time.Now())); err != nil {
		t.Fatal(err)
	}
	sess.release()
	var se *ObsSchemaError
	if err := <-done; !errors.As(err, &se) || se.Ledger != SchemaVersion+1 || se.Binary != SchemaVersion {
		t.Fatalf("판이 바뀐 뒤 관측 적재: %v", err)
	}
	if calls.Load() != 0 {
		t.Fatal("판이 다른 원장에서 관측 적재 클로저가 불렸다")
	}
}

// TestPGObsTxRefusesAnotherVersion 은 원장 판이 이 바이너리의 판과 다르면(높음 · 낮음 · 판 행 없음) 관측 적재가 클로저 전에
// *ObsSchemaError 로 끝나는지 잰다.
func TestPGObsTxRefusesAnotherVersion(t *testing.T) {
	for _, c := range []struct {
		name    string
		version int // 0 이면 판 행을 안 넣는다
	}{
		{"높은 판", SchemaVersion + 1},
		{"낮은 판", SchemaVersion - 1},
		{"판 행 없음", 0},
	} {
		t.Run(c.name, func(t *testing.T) {
			s := newPGStore(t, lockTimeout)
			addProjectRow(t, s, "p1")
			pgExec(t, s, `DELETE FROM schema_version`)
			if c.version != 0 {
				stamp(t, s, c.version)
			}
			var calls atomic.Int64
			var se *ObsSchemaError
			if err := s.ObsTx(context.Background(), "d1", "p1", countingObs(&calls)); !errors.As(err, &se) ||
				se.Ledger != c.version || se.Binary != SchemaVersion {
				t.Fatalf("판 %d 원장의 관측 적재: %v", c.version, err)
			}
			if calls.Load() != 0 {
				t.Fatal("판이 다른 원장에서 관측 적재 클로저가 불렸다")
			}
		})
	}
}

// TestPGRunnerHeldNeedsTheSchemaKeyExclusive 는 실행기의 held(덤프 봉인 판정)가 스키마 키를 **배타로** 쥐었는지까지 재는지 잰다.
// 공유로만 쥔 스키마 키는 관측 적재를 막지 못하므로 쥔 것이 아니다.
func TestPGRunnerHeldNeedsTheSchemaKeyExclusive(t *testing.T) {
	ctx := context.Background()
	s := newPGStore(t, lockTimeout)
	sess, err := s.openMigrateSession(ctx)
	if err != nil {
		t.Fatalf("실행기 세션: %v", err)
	}
	defer sess.release()
	if err := sealDump(ctx, sess); err != nil {
		t.Fatalf("세 키를 쥔 실행기: %v", err)
	}
	for _, q := range []string{`SELECT pg_advisory_unlock(?)`, `SELECT pg_advisory_lock_shared(?)`} {
		if _, err := sess.ExecContext(ctx, q, schemaLockKey); err != nil {
			t.Fatal(err)
		}
	}
	if err := sealDump(ctx, sess); err == nil || !strings.Contains(err.Error(), "잠금을 잃었다") {
		t.Fatalf("스키마 키를 공유로만 쥔 실행기의 덤프를 봉인했다: %v", err)
	}
	// 공유로 쥔 동안 관측 적재는 지난다 - 위 거절이 막으려는 것이 바로 이것이다.
	addProjectRow(t, s, "p1")
	if err := s.ObsTx(ctx, "d1", "p1", obsNoop); err != nil {
		t.Fatalf("공유 스키마 키 아래 관측 적재: %v", err)
	}
}

// TestPGRemoveProjectWaitsForAnEarlierObsTx 는 관측 적재가 먼저 프로젝트 행을 잡았으면 지우기가 **셈 앞의 FOR UPDATE** 에서
// 기다렸다가, 관측이 커밋한 뒤 지우는지 잰다(관측 선행 → 관측 성공 · 지우기 성공). 문장 자리만이 아니라 효과로도 잰다: 쥐고 있던
// 관측 트랜잭션이 쓴 자식 행(observation_repo)이 지우기의 셈에 1 로 잡히고 그 행이 사라진다 - 행 잠금을 셈 뒤로 옮기면 셈이 그 행을 못
// 본다(커밋 전 스냅숏).
func TestPGRemoveProjectWaitsForAnEarlierObsTx(t *testing.T) {
	ctx := context.Background()
	s := newStore(t)
	seed(t, s, "p")
	obs := hold(t, func(ctx context.Context, fn func(*ObsTx) error) error { return s.ObsTx(ctx, "m1", "p", fn) }, func(o *ObsTx) error {
		_, err := o.tx.ExecContext(o.ctx, `INSERT INTO observation_repo(machine_id, project, cred, seq, body_sha, received_at, observed_at,
				age_ms, device_at, trigger, fingerprint, default_name)
			VALUES ('m1', 'p', 'c', 1, ?, 't', 't', 0, 't', 'agent:tick', '[]', 'main')`, strings.Repeat("a", 64))
		return err
	})
	var removed map[string]int
	done := make(chan error, 1)
	go func() {
		var err error
		removed, err = s.RemoveProject(ctx, "p", Actor{}, At(time.Now()))
		done <- err
	}()
	if finished, err := finishedOr(t, "지우기가 프로젝트 행에서 선다", done, lockWaiter(t, s)); finished {
		t.Fatalf("관측 적재가 프로젝트 행을 쥔 동안 지우기가 끝났다: %v", err)
	}
	if q := lockWaitQueries(t, s); len(q) != 1 || !strings.Contains(q[0], "FROM project WHERE id") ||
		!strings.Contains(q[0], "FOR UPDATE") {
		t.Fatalf("지우기가 셈 앞의 프로젝트 행 FOR UPDATE 가 아닌 자리에서 기다린다: %q", q)
	}
	obs.finish(t)
	if err := <-done; err != nil {
		t.Fatalf("관측 적재가 끝난 뒤 지우기: %v", err)
	}
	if n := pgCount(t, s, `SELECT count(*) FROM project WHERE id = 'p'`); n != 0 {
		t.Fatalf("지운 프로젝트 행이 %d개 남았다", n)
	}
	if removed["observation_repo"] != 1 || pgCount(t, s, `SELECT count(*) FROM observation_repo`) != 0 {
		t.Fatalf("지우기의 셈이 먼저 선 관측의 행을 못 봤다(셈 %d)", removed["observation_repo"])
	}
}

// TestPGObsTxAfterRemovalWritesNothing 는 지우기가 먼저 프로젝트 행을 잡았으면 관측 적재가 그 행에서 기다렸다가 없음으로
// 끝나는지(클로저 0번), 지운 뒤에 온 관측 적재도 없음인지 잰다(지우기 선행 → 404 · 쓰기 0).
func TestPGObsTxAfterRemovalWritesNothing(t *testing.T) {
	ctx := context.Background()
	s := newStore(t)
	seed(t, s, "p")
	seed(t, s, "q")
	rm := hold(t, s.Tx, func(x *Tx) error {
		if _, err := s.lockProjectRow(x.ctx, x.tx, "p", projectRowRemove); err != nil {
			return err
		}
		_, err := x.tx.ExecContext(x.ctx, `DELETE FROM project WHERE id = ?`, "p")
		return err
	})
	var calls atomic.Int64
	done := make(chan error, 1)
	go func() { done <- s.ObsTx(ctx, "d1", "p", countingObs(&calls)) }()
	if finished, err := finishedOr(t, "관측 적재가 프로젝트 행에서 선다", done, lockWaiter(t, s)); finished {
		t.Fatalf("지우기가 프로젝트 행을 쥔 동안 관측 적재가 끝났다: %v", err)
	}
	if q := lockWaitQueries(t, s); len(q) != 1 || !strings.Contains(q[0], "FOR KEY SHARE") {
		t.Fatalf("관측 적재가 프로젝트 행 FOR KEY SHARE 가 아닌 자리에서 기다린다: %q", q)
	}
	rm.finish(t)
	var nf *NotFoundError
	if err := <-done; !errors.As(err, &nf) {
		t.Fatalf("지운 프로젝트의 관측 적재: %v", err)
	}

	if _, err := s.RemoveProject(ctx, "q", Actor{}, At(time.Now())); err != nil {
		t.Fatalf("지우기: %v", err)
	}
	if err := s.ObsTx(ctx, "d1", "q", countingObs(&calls)); !errors.As(err, &nf) {
		t.Fatalf("지운 뒤 온 관측 적재: %v", err)
	}
	if calls.Load() != 0 {
		t.Fatalf("없는 프로젝트의 관측 적재 클로저가 %d번 불렸다", calls.Load())
	}
}
