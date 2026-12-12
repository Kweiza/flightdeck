package store

import (
	"context"
	"encoding/json"
	"maps"
	"slices"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/kweiza/flightdeck/internal/auth"
	"github.com/kweiza/flightdeck/internal/judge"
	"github.com/kweiza/flightdeck/internal/model"
)

// 증분 040(카드를 만든 대화 · 후속이 물려받은 띄운 대화): 판 39 원장의 카드는 올린 뒤 만든 대화 칸이 NULL 이고(소급 없음), 올린 뒤의 등록은 만든 세션 행의 지금 cc 를
// 고정한다(세션 없는 등록 · 원장에 없는 세션은 NULL). 값이 있어도 40→39 는 그 칸을 비우고 내리며(쓸 때 정한 묶음 - 39 는 읽지 않는다), 내린
// 원장은 갓 깐 39 와 같고 다시 올리면 갓 깐 40 과 같다.
func TestMigrate040ItemCreatedCC(t *testing.T) {
	ctx := context.Background()
	want := map[int][]string{}
	for _, v := range []int{39, 40} {
		_, fresh := ledgerAtVersion(t, v)
		want[v] = catalogSnapshot(t, fresh)
	}
	path, s := ledgerAtVersion(t, 39)
	addProjectRow(t, s, "p")
	pgExec(t, s, `INSERT INTO machine(id, hostname, first_seen, last_seen) VALUES ('m', 'm', 't', 't')`)
	pgExec(t, s, `INSERT INTO item(project, id, title, body, paths, labels, state, created_at) VALUES ('p', 'old', 't', 'b', '[]', '[]', 'open', ?)`,
		fmtTime(time.Now()))
	if err := raiseLedger(t, path, 40, nil); err != nil {
		t.Fatalf("39→40: %v", err)
	}
	if got := catalogSnapshot(t, s); !slices.Equal(got, want[40]) {
		added, removed := catalogDiff(want[40], got)
		t.Fatalf("올린 판 40 이 갓 깐 판과 다르다: 더함 %q 지움 %q", added, removed)
	}
	sess, _, err := s.OpenSessionAs(ctx, "p", "m", "/w/a", "cc-a", "", model.HarnessClaude, time.Time{})
	if err != nil {
		t.Fatal(err)
	}
	for _, it := range []model.Item{
		{Project: "p", ID: "made", CreatedSession: sess.ID, InheritedBy: sess.ID, InheritedCC: "cc-up"},
		{Project: "p", ID: "none"},
		{Project: "p", ID: "unknown", CreatedSession: "01NOPE00000000000000000000"},
	} {
		it.Title, it.Body, it.CreatedAt = "t", "b", time.Now()
		if err := s.AddItem(ctx, it); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := s.Rekey(ctx, sess.ID, "cc-a2"); err != nil { // 만든 뒤 /clear - 칸은 만든 순간의 cc 다
		t.Fatal(err)
	}
	got := map[string]string{}
	for _, id := range []string{"old", "made", "none", "unknown"} {
		var cc *string
		if err := s.db.QueryRowContext(ctx, `SELECT created_cc FROM item WHERE project = 'p' AND id = ?`, id).Scan(&cc); err != nil {
			t.Fatal(err)
		}
		if cc != nil {
			got[id] = *cc
		} else {
			got[id] = "NULL"
		}
	}
	if w := map[string]string{"old": "NULL", "made": "cc-a", "none": "NULL", "unknown": "NULL"}; !maps.Equal(got, w) {
		t.Fatalf("만든 대화 칸 %v, want %v", got, w)
	}
	if n := pgCount(t, s, `SELECT count(*) FROM item WHERE inherited_by = ? AND inherited_cc = 'cc-up'`, sess.ID); n != 1 {
		t.Fatalf("물려받은 띄운 대화가 받은 값 그대로가 아니다: %d", n)
	}
	if err := MigrateTo(ctx, path, 39, quietLog()); err != nil {
		t.Fatalf("값이 있는 40→39: %v", err)
	}
	if got := catalogSnapshot(t, s); !slices.Equal(got, want[39]) {
		added, removed := catalogDiff(want[39], got)
		t.Fatalf("내린 판 39 가 갓 깐 판과 다르다: 더함 %q 지움 %q", added, removed)
	}
	if n := pgCount(t, s, `SELECT count(*) FROM item WHERE project = 'p'`); n != 4 {
		t.Fatalf("내림이 카드를 잃었다: %d", n)
	}
	if err := raiseLedger(t, path, 40, nil); err != nil {
		t.Fatalf("다시 39→40: %v", err)
	}
	if got := catalogSnapshot(t, s); !slices.Equal(got, want[40]) {
		added, removed := catalogDiff(want[40], got)
		t.Fatalf("다시 올린 판 40 이 갓 깐 판과 다르다: 더함 %q 지움 %q", added, removed)
	}
}

// launchedOf 는 세션 행 id 를 묶은 cc(빈 글이면 그 행의 지금 cc)로 짓는 물은 대화 재료의 띄움 관측이다 - 「모름」 · 「참」 · 「거짓」에 관측
// 하네스를 붙인다(참 · 거짓일 때).
func launchedOf(t *testing.T, s *Store, id, cc string) string {
	t.Helper()
	var out string
	if err := s.Tx(context.Background(), func(tx *Tx) error {
		ts, err := tx.turnSession(id, cc)
		switch {
		case err != nil:
			return err
		case ts.Launched == nil:
			out = "모름"
		case *ts.Launched:
			out = "참/" + ts.Harness
		default:
			out = "거짓/" + ts.Harness
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	return out
}

// markLaunched 는 세션 행 id 의 띄움 관측(세션 열기 길의 MarkLaunched)이다.
func markLaunched(t *testing.T, s *Store, id string, attended bool) {
	t.Helper()
	if err := s.Tx(context.Background(), func(tx *Tx) error { return tx.MarkLaunched(id, nil, attended, time.Now()) }); err != nil {
		t.Fatal(err)
	}
}

// 물은 대화의 자격은 그 대화(기계, cc)의 띄움 관측(증분 041 의 conversation_launch)으로만 잰다:
//   - 이 판 앞의 띄움 칸(관측 없음)은 어느 cc 의 것인지 증명할 수 없어 모름이다 - 그 행을 관측 없이 rekey 해도 새 cc 를 옛 칸으로 인정하지 않는다.
//   - 관측은 남긴 순간의 cc 에 고정돼 rekey 뒤에도 옛 cc 를 그 관측으로, 새 cc 는 제 관측으로(없으면 모름) 판정한다.
//   - 관측을 남긴 행이 /clear 로 다른 cc 가 돼도, 같은 대화의 다른 행(같은 기계 · cc 의 다른 워크트리)은 그 관측으로 판정한다.
//   - 하네스는 관측 순간의 값이다 - 뒤의 세션 열기가 그 행의 하네스만 바꿔도 과거 자격이 뒤집히지 않는다.
func TestTurnSessionReadsTheObservationOfThatConversation(t *testing.T) {
	ctx := context.Background()
	s := newPGStore(t, lockTimeout)
	addProjectRow(t, s, "p")
	pgExec(t, s, `INSERT INTO machine(id, hostname, first_seen, last_seen) VALUES ('m', 'm', 't', 't')`)
	r, _, err := s.OpenSessionAs(ctx, "p", "m", "/w/a", "cc-a", "", model.HarnessClaude, time.Time{})
	if err != nil {
		t.Fatal(err)
	}
	pgExec(t, s, `UPDATE session SET launched_at = ?, launched_attended = true WHERE id = ?`, fmtTime(time.Now()), r.ID) // 이 판 앞의 띄움
	var b model.Session
	steps := []struct {
		name string
		do   func()
		want map[[2]string]string // (행, 묶은 cc) → 관측
	}{
		{"관측 없는 옛 띄움 칸은 모름", func() {}, map[[2]string]string{{"a", ""}: "모름", {"a", "cc-a"}: "모름"}},
		{"옛 칸만 있는 행을 관측 없이 rekey - 새 cc 를 옛 칸으로 인정하지 않는다", func() {
			if _, err := s.Rekey(ctx, r.ID, "cc-b"); err != nil {
				t.Fatal(err)
			}
		}, map[[2]string]string{{"a", ""}: "모름", {"a", "cc-b"}: "모름", {"a", "cc-a"}: "모름"}},
		{"새 cc 의 관측(거짓)", func() { markLaunched(t, s, r.ID, false) },
			map[[2]string]string{{"a", ""}: "거짓/claude", {"a", "cc-b"}: "거짓/claude", {"a", "cc-a"}: "모름"}},
		{"다시 rekey 뒤 새 cc 의 관측(참) - 옛 cc 는 그 cc 의 관측으로", func() {
			if _, err := s.Rekey(ctx, r.ID, "cc-c"); err != nil {
				t.Fatal(err)
			}
			markLaunched(t, s, r.ID, true)
		}, map[[2]string]string{{"a", ""}: "참/claude", {"a", "cc-c"}: "참/claude", {"a", "cc-b"}: "거짓/claude"}},
		{"관측을 남긴 행이 /clear 로 떠나도 같은 대화의 다른 행은 그 관측으로", func() {
			if b, _, err = s.OpenSessionAs(ctx, "p", "m", "/w/b", "cc-c", "", model.HarnessClaude, time.Time{}); err != nil {
				t.Fatal(err)
			}
			if _, err := s.Rekey(ctx, r.ID, "cc-d"); err != nil {
				t.Fatal(err)
			}
		}, map[[2]string]string{{"a", ""}: "모름", {"a", "cc-d"}: "모름", {"a", "cc-c"}: "참/claude", {"b", ""}: "참/claude"}},
		{"그 행의 하네스만 바뀌어도 관측 순간의 하네스로", func() {
			if _, _, err := s.OpenSessionAs(ctx, "p", "m", "/w/b", "cc-c", "", "codex", time.Time{}); err != nil {
				t.Fatal(err)
			}
		}, map[[2]string]string{{"b", ""}: "참/claude", {"a", "cc-c"}: "참/claude"}},
	}
	for _, st := range steps {
		st.do()
		for k, want := range st.want {
			id := r.ID
			if k[0] == "b" {
				id = b.ID
			}
			if got := launchedOf(t, s, id, k[1]); got != want {
				t.Errorf("%s: 행 %s · cc %q 의 관측 = %s, want %s", st.name, k[0], k[1], got, want)
			}
		}
	}
	if h := pgCount(t, s, `SELECT count(*) FROM session WHERE id = ? AND harness = 'codex'`, b.ID); h != 1 {
		t.Fatalf("전제: 행 b 의 지금 하네스가 codex 가 아니다")
	}
	if n := pgCount(t, s, `SELECT count(*) FROM conversation_launch WHERE machine_id = 'm'`); n != 2 {
		t.Fatalf("대화의 띄움 관측 %d 행, want 2(cc-b · cc-c - 같은 대화의 다음 관측은 덮는다)", n)
	}
}

// 증분 041(대화의 띄움 관측): 올린 · 내린 · 다시 올린 원장이 갓 깐 판과 같고, 행이 있어도 41→39 는 그 표를 비우고 내린다(생존 표). 그래서
// 41 에서 참으로 관측한 대화를 39 가 칸에만 거짓으로 다시 띄운 뒤 다시 올리면 그 대화는 모름이다 - 낡은 참 관측이 최신 거짓을 가리지 않는다.
func TestMigrate041RoundTripForgetsTheObservations(t *testing.T) {
	ctx := context.Background()
	want := map[int][]string{}
	for _, v := range []int{39, 41} {
		_, fresh := ledgerAtVersion(t, v)
		want[v] = catalogSnapshot(t, fresh)
	}
	path, s := ledgerAtVersion(t, 41)
	addProjectRow(t, s, "p")
	pgExec(t, s, `INSERT INTO machine(id, hostname, first_seen, last_seen) VALUES ('m', 'm', 't', 't')`)
	r, _, err := s.OpenSessionAs(ctx, "p", "m", "/w/a", "cc-a", "", model.HarnessClaude, time.Time{})
	if err != nil {
		t.Fatal(err)
	}
	markLaunched(t, s, r.ID, true)
	if got := launchedOf(t, s, r.ID, ""); got != "참/claude" {
		t.Fatalf("전제: 41 의 관측 = %s", got)
	}
	if err := MigrateTo(ctx, path, 39, quietLog()); err != nil {
		t.Fatalf("관측이 있는 41→39: %v", err)
	}
	if got := catalogSnapshot(t, s); !slices.Equal(got, want[39]) {
		added, removed := catalogDiff(want[39], got)
		t.Fatalf("내린 판 39 가 갓 깐 판과 다르다: 더함 %q 지움 %q", added, removed)
	}
	pgExec(t, s, `UPDATE session SET launched_at = ?, launched_attended = false WHERE id = ?`, fmtTime(time.Now()), r.ID) // 39 의 띄움(거짓)
	if err := raiseLedger(t, path, 41, nil); err != nil {
		t.Fatalf("다시 39→41: %v", err)
	}
	if got := catalogSnapshot(t, s); !slices.Equal(got, want[41]) {
		added, removed := catalogDiff(want[41], got)
		t.Fatalf("다시 올린 판 41 이 갓 깐 판과 다르다: 더함 %q 지움 %q", added, removed)
	}
	if got := launchedOf(t, s, r.ID, ""); got != "모름" {
		t.Fatalf("왕복 뒤 관측 = %s, want 모름(39 의 거짓 띄움을 낡은 참 관측으로 가리지 않는다)", got)
	}
	markLaunched(t, s, r.ID, false)
	if got := launchedOf(t, s, r.ID, ""); got != "거짓/claude" {
		t.Fatalf("다시 올린 뒤 다음 SessionStart 의 관측 = %s, want 거짓/claude", got)
	}
}

// 적격 작성자가 있는 진입은 사다리의 뒤 칸을 안 읽는다(judge.AskerSettled): 앞 차례 기록(event)과 띄운 · 만든 대화의 관측을 읽지 않고 쓴
// 대화의 관측 한 번으로 끝난다. 쓴 대화가 조정 대화가 아니면 같은 카드에서 앞 차례 기록과 아래 칸의 관측까지 내려간다(시험이 그 읽기에
// 닿는다). 읽은 수는 같은 연결의 지금 트랜잭션 통계(pg_stat_xact_user_tables)로 잰다.
func TestEntryLadderStopsAtTheFirstFitRung(t *testing.T) {
	ctx := context.Background()
	s := newPGStore(t, lockTimeout)
	addProjectRow(t, s, "p")
	pgExec(t, s, `INSERT INTO machine(id, hostname, first_seen, last_seen) VALUES ('m', 'm', 't', 't')`)
	open := func(wt, cc string, attended *bool) string {
		r, _, err := s.OpenSessionAs(ctx, "p", "m", wt, cc, "", model.HarnessClaude, time.Time{})
		if err != nil {
			t.Fatal(err)
		}
		if attended != nil {
			markLaunched(t, s, r.ID, *attended)
		}
		return r.ID
	}
	yes, no := true, false
	coord, disp, maker := open("/w/c", "cc-c", &yes), open("/w/d", "cc-d", &no), open("/w/k", "cc-k", &no)
	worker := open("/w/w", "cc-w", &no)
	if err := s.AddItem(ctx, model.Item{Project: "p", ID: "c", Title: "t", Body: "b", CreatedSession: maker, DispatchedBy: disp,
		CreatedAt: time.Now()}); err != nil {
		t.Fatal(err)
	}
	asker := model.TurnAsker{Session: coord, Machine: "m", CC: "cc-c"}
	var mark string
	if err := s.db.QueryRowContext(ctx, `SELECT dispatched_mark FROM item WHERE project = 'p' AND id = 'c'`).Scan(&mark); err != nil || mark == "" {
		t.Fatalf("전제: 띄운 카드의 띄움 표지 %q(%v)", mark, err)
	}
	if err := s.Tx(ctx, func(tx *Tx) error {
		return tx.insertHumanTurnEntry("p", "c", "", turnMark{known: true, asker: &asker, dispatch: &mark})
	}); err != nil {
		t.Fatal(err)
	}
	reads := func(writer string) (event, launch int64, got string) {
		t.Helper()
		scans := func(tx *Tx, table string) int64 {
			var n int64
			if err := tx.tx.QueryRowContext(ctx, `SELECT COALESCE(seq_scan, 0) + COALESCE(idx_scan, 0) FROM pg_stat_xact_user_tables
				WHERE relname = ?`, table).Scan(&n); err != nil {
				t.Fatal(err)
			}
			return n
		}
		if err := s.Tx(ctx, func(tx *Tx) error {
			e0, l0 := scans(tx, "event"), scans(tx, "conversation_launch")
			m, _, err := tx.askerMaterial("p", "c", writer, judge.LadderEntry)
			if err != nil {
				return err
			}
			event, launch = scans(tx, "event")-e0, scans(tx, "conversation_launch")-l0
			if a := judge.AskerOf(m, judge.LadderEntry); a != nil {
				got = a.ID
			}
			return nil
		}); err != nil {
			t.Fatal(err)
		}
		return event, launch, got
	}
	if e, l, got := reads(coord); e != 0 || l != 1 || got != coord {
		t.Fatalf("적격 작성자: event 읽기 %d · 관측 읽기 %d · 물은 대화 %q, want 0 · 1 · 쓴 대화", e, l, got)
	}
	if e, l, got := reads(worker); e == 0 || l != 2 || got != coord {
		t.Fatalf("무인 작업자: event 읽기 %d · 관측 읽기 %d · 물은 대화 %q, want 앞 차례 기록을 읽고 · 쓴 · 앞 차례 대화 2(띄운 · 만든 대화는 안 읽는다) · 앞 차례 대화",
			e, l, got)
	}
}

// 대화의 띄움 관측 읽기(전역 쓰기 잠금 안의 turnSession)는 conversation_launch 의 기본 키 한 번이다: 한 세션에 기록을 몰아 넣고(세션 기록
// 수만 줄) 관측 행도 많이 심은 원장에서, 관측이 있는 대화와 없는 대화 둘 다 실제로 읽은 행 ≤ 1 · 버퍼 몇 개이고 event 를 안 읽는다. 일반
// 계획(Tx 안 질의가 받는 계획)으로 잰다.
func TestLaunchLookupReadsOnlyTheConversationRow(t *testing.T) {
	ctx := context.Background()
	s := newPGStore(t, lockTimeout)
	addProjectRow(t, s, "p")
	addAccount(t, s, "a", auth.RoleMember)
	addDevice(t, s, "m-a", "a", true)
	pgExec(t, s, `INSERT INTO session(id, project, machine_id, worktree, cc_session_id, opened_at) VALUES ('hot', 'p', 'm-a', '/w', 'cc-hot',
		'2026-01-01T00:00:00.000000Z')`)
	pgExec(t, s, `INSERT INTO event(at, project, session_id, kind, payload)
		SELECT '2026-01-01T00:00:00.000000Z', 'p', 'hot', CASE WHEN i % 2 = 0 THEN 'session.beat' ELSE 'session.launched' END,
		       json_build_object('cc', 'cc-hot', 'attended', true)::text
		FROM generate_series(1, 20000) AS i`)
	pgExec(t, s, `INSERT INTO conversation_launch(machine_id, cc_session_id, harness, attended, launched_at)
		SELECT 'm-a', 'cc-' || i, 'claude', i % 2 = 0, '2026-01-01T00:00:00.000000Z' FROM generate_series(1, 5000) AS i`)
	pgExec(t, s, `ANALYZE event`)
	pgExec(t, s, `ANALYZE conversation_launch`)
	c, err := s.db.raw.Conn(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	simple := pgx.QueryExecModeSimpleProtocol
	if _, err := c.ExecContext(ctx, `SET plan_cache_mode = force_generic_plan`, simple); err != nil {
		t.Fatal(err)
	}
	bound, err := enginePG.bind(turnLaunchedQuery)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := c.ExecContext(ctx, "PREPARE launched AS "+bound, simple); err != nil {
		t.Fatalf("PREPARE: %v", err)
	}
	for _, cc := range []string{"cc-12", "cc-hot", "cc-none"} {
		var raw string
		if err := c.QueryRowContext(ctx, "EXPLAIN (ANALYZE, BUFFERS, FORMAT JSON) EXECUTE launched('m-a', '"+cc+"')", simple).Scan(&raw); err != nil {
			t.Fatalf("EXPLAIN: %v", err)
		}
		var plans []struct {
			Plan planNode `json:"Plan"`
		}
		if err := json.Unmarshal([]byte(raw), &plans); err != nil || len(plans) != 1 {
			t.Fatalf("계획을 못 읽었다(%v): %s", err, raw)
		}
		top := plans[0].Plan
		plans[0].Plan.walk(func(n planNode) {
			if n.Relation != "" && n.Relation != "conversation_launch" {
				t.Errorf("%s: 관측 읽기가 %s 를 읽는다:\n%s", cc, n.Relation, raw)
			}
			if n.Type == "Seq Scan" || n.ActualRows > 1 || n.Filtered > 0 {
				t.Errorf("%s: 마디 %s 가 %v 행을 내고 %v 행을 버린다 - 기본 키 한 번이 아니다:\n%s", cc, n.Type, n.ActualRows, n.Filtered, raw)
			}
		})
		if top.Index != "conversation_launch_pkey" || top.SharedHit+top.SharedRead > 4 {
			t.Errorf("%s: 색인 %q · 버퍼 %v, want 기본 키 · 4 이하:\n%s", cc, top.Index, top.SharedHit+top.SharedRead, raw)
		}
	}
}
