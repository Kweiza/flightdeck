package store

import (
	"context"
	"encoding/json"
	"slices"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5"

	"github.com/kweiza/flightdeck/internal/auth"
	"github.com/kweiza/flightdeck/internal/store/pg"
)

// seenRow 는 대화 관측 행 하나를 바로 심는다(내림 시험의 재료 - 서버 길은 지금 판에서만 쓴다).
func seenRow(t *testing.T, s *Store, machine, cc string) {
	t.Helper()
	pgExec(t, s, `INSERT INTO conversation_seen(machine_id, cc_session_id, signal_at, device_at) VALUES (?, ?, ?, NULL)`,
		machine, cc, "2026-01-01T00:00:00.000000Z")
}

// 35→37→35→37: 올린 판은 갓 깐 판과 같고, 37→36 은 색인만 걷어 관측 행이 남으며, 행이 있어도 36→35 는 표를 비우고 내린다(생존 표 -
// 비면 관문이 열린 쪽이다). 내린 원장은 갓 깐 판 35 와 모양이 같고 판 행이 정확히 35 라 판 35 바이너리(0.102)의 열기 판정이 「이미
// 맞다」다. 다시 올리면 빈 표 · 같은 색인이다.
func TestMigrate036And037WithData(t *testing.T) {
	ctx := context.Background()
	want := map[int][]string{}
	for _, v := range []int{35, 36, 37} {
		_, fresh := ledgerAtVersion(t, v)
		want[v] = catalogSnapshot(t, fresh)
	}
	if slices.Equal(want[35], want[36]) || slices.Equal(want[36], want[37]) {
		t.Fatal("판 35 · 36 · 37 의 카탈로그가 같다 - 맞대기의 좌표가 틀렸다")
	}
	path, s := ledgerAtVersion(t, 35)
	for _, v := range []int{36, 37} {
		if err := raiseLedger(t, path, v, nil); err != nil {
			t.Fatalf("→%d: %v", v, err)
		}
		if got := catalogSnapshot(t, s); !slices.Equal(got, want[v]) {
			added, removed := catalogDiff(want[v], got)
			t.Fatalf("올린 판 %d 가 갓 깐 판과 다르다: 더함 %q 지움 %q", v, added, removed)
		}
	}
	addAccount(t, s, "a", auth.RoleMember)
	addDevice(t, s, "m-a", "a", true)
	seenRow(t, s, "m-a", "cc-1")

	if err := MigrateTo(ctx, path, 36, quietLog()); err != nil {
		t.Fatalf("37→36: %v", err)
	}
	if v, r, idx, _ := downFacts(t, s, 37, "session_by_conversation"); v != 36 || r != 0 || idx {
		t.Fatalf("37→36 뒤: 판 %d · 판 37 행 %d · 색인 %v(기대 36 · 0 · false)", v, r, idx)
	}
	if n := pgCount(t, s, `SELECT count(*) FROM conversation_seen`); n != 1 {
		t.Fatalf("색인만 걷는 37→36 이 관측 행을 지웠다(%d)", n)
	}
	if got := catalogSnapshot(t, s); !slices.Equal(got, want[36]) {
		added, removed := catalogDiff(want[36], got)
		t.Fatalf("내린 판 36 이 갓 깐 판과 다르다: 더함 %q 지움 %q", added, removed)
	}

	if err := raiseLedger(t, path, 37, nil); err != nil {
		t.Fatalf("36→37: %v", err)
	}
	if err := MigrateTo(ctx, path, 35, quietLog()); err != nil {
		t.Fatalf("행이 있는 37→35: %v", err)
	}
	if got := catalogSnapshot(t, s); !slices.Equal(got, want[35]) {
		added, removed := catalogDiff(want[35], got)
		t.Fatalf("내린 판 35 가 갓 깐 판과 다르다: 더함 %q 지움 %q", added, removed)
	}
	has, dbv, objects, err := readMigrationState(ctx, s.db)
	if err != nil {
		t.Fatal(err)
	}
	if plan := PlanMigration(has, dbv, objects, 35); dbv != 35 || plan.Action != MigrateNone {
		t.Fatalf("내린 원장(판 %d)을 판 35 바이너리가 못 연다: %+v", dbv, plan)
	}

	if err := raiseLedger(t, path, 37, nil); err != nil {
		t.Fatalf("다시 올리기: %v", err)
	}
	if got := catalogSnapshot(t, s); !slices.Equal(got, want[37]) {
		t.Fatal("다시 올린 판 37 이 갓 깐 판과 다르다")
	}
	if n := pgCount(t, s, `SELECT count(*) FROM conversation_seen`); n != 0 {
		t.Fatalf("다시 올린 표에 옛 행 %d", n)
	}
}

// 증분 036 · 037 의 올림과 내림은 원장 스키마(public)의 객체만 가리킨다 - search_path 에서 public 보다 앞선 스키마(shadow)에 같은 이름의
// 표 conversation_seen(행 있음) · session 과 그 위 색인 session_by_conversation 을 두고 35→37→35 를 돌려도, public 쪽만 갓 깐 판과
// 같아지고 shadow 의 객체 · 행은 그대로다. 이름만 쓰면 올림은 「이미 있다」로 서거나 shadow 에 기대고, 내림은 shadow 를 지운다.
func TestMigrate036And037StayInTheLedgerSchema(t *testing.T) {
	ctx := context.Background()
	_, fresh35 := ledgerAtVersion(t, 35)
	want35 := catalogSnapshot(t, fresh35)
	_, fresh37 := ledgerAtVersion(t, 37)
	want37 := catalogSnapshot(t, fresh37)

	path, s := ledgerAtVersion(t, 35)
	for _, q := range []string{
		`CREATE SCHEMA shadow AUTHORIZATION ` + pg.OwnerRole,
		`CREATE TABLE shadow.conversation_seen (machine_id text, cc_session_id text)`,
		`INSERT INTO shadow.conversation_seen VALUES ('m', 'cc')`,
		`CREATE TABLE shadow.session (machine_id text, cc_session_id text)`,
		`CREATE INDEX session_by_conversation ON shadow.session (machine_id, cc_session_id)`,
		`ALTER TABLE shadow.conversation_seen OWNER TO ` + pg.OwnerRole,
		`ALTER TABLE shadow.session OWNER TO ` + pg.OwnerRole,
		`DO $$ BEGIN EXECUTE format('ALTER DATABASE %I SET search_path = shadow, public', current_database()); END $$`,
	} {
		pgExec(t, s, q)
	}
	shadow := func() []string {
		return catalogNames(t, s, "shadow 카탈로그", `
			SELECT 'rel ' || c.relname || ' ' || c.relkind::text FROM pg_class c JOIN pg_namespace n ON n.oid = c.relnamespace
			  WHERE n.nspname = 'shadow'
			UNION ALL SELECT 'col ' || table_name || '.' || column_name FROM information_schema.columns WHERE table_schema = 'shadow'
			UNION ALL SELECT 'row ' || machine_id || '/' || cc_session_id FROM shadow.conversation_seen
			ORDER BY 1`)
	}
	before := shadow()
	if !slices.Contains(before, "rel session_by_conversation i") || !slices.Contains(before, "row m/cc") {
		t.Fatalf("전제가 깨졌다 - shadow 에 같은 이름 색인 · 행이 없다: %q", before)
	}
	reset := func() {
		pgExec(t, s, `DROP SCHEMA IF EXISTS shadow CASCADE`)
		pgExec(t, s, `DO $$ BEGIN EXECUTE format('ALTER DATABASE %I RESET search_path', current_database()); END $$`)
	}
	defer reset()

	if err := raiseLedger(t, path, 37, nil); err != nil {
		t.Fatalf("search_path 앞에 같은 이름 객체가 있는 35→37: %v", err)
	}
	if got := shadow(); !slices.Equal(got, before) {
		added, removed := catalogDiff(before, got)
		t.Fatalf("올림이 shadow 를 바꿨다: 더함 %q 지움 %q", added, removed)
	}
	addAccount(t, s, "a", auth.RoleMember)
	addDevice(t, s, "m-a", "a", true)
	pgExec(t, s, `INSERT INTO public.conversation_seen(machine_id, cc_session_id, signal_at) VALUES ('m-a', 'cc-1', '2026-01-01T00:00:00.000000Z')`)
	if err := MigrateTo(ctx, path, 35, quietLog()); err != nil {
		t.Fatalf("search_path 앞에 같은 이름 객체가 있는 37→35: %v", err)
	}
	if got := shadow(); !slices.Equal(got, before) {
		added, removed := catalogDiff(before, got)
		t.Fatalf("내림이 shadow 를 바꿨다: 더함 %q 지움 %q", added, removed)
	}
	reset()
	pgExec(t, s, `DELETE FROM machine`)
	pgExec(t, s, `DELETE FROM account`)
	if got := catalogSnapshot(t, s); !slices.Equal(got, want35) {
		added, removed := catalogDiff(want35, got)
		t.Fatalf("37→35 내린 public 이 갓 깐 판 35 와 다르다: 더함 %q 지움 %q", added, removed)
	}
	if err := raiseLedger(t, path, 37, nil); err != nil {
		t.Fatal(err)
	}
	if got := catalogSnapshot(t, s); !slices.Equal(got, want37) {
		added, removed := catalogDiff(want37, got)
		t.Fatalf("다시 올린 판 37 이 갓 깐 판과 다르다: 더함 %q 지움 %q", added, removed)
	}
}

// 대화(기계, cc)로 세션을 찾는 질의(전역 쓰기 잠금 안의 turnSession · 수신함 for_cc 의 대화 확인)는 색인 session_by_conversation 을 탄다 - 한 기계에 세션 수천 행(오래 쓴 기계에
// 쌓이는 규모)을 심고 일반 계획(매개변수 값을 모르는 계획 - Tx 안 질의가 받는 계획)을 잰다. 3중키 UNIQUE(machine_id, worktree,
// cc_session_id)는 worktree 를 건너뛰지 못해(PG 17 에 skip scan 이 없다) 기계의 행을 다 훑는다.
func TestConversationQueriesUseTheConversationIndex(t *testing.T) {
	ctx := context.Background()
	s := newPGStore(t, lockTimeout)
	addProjectRow(t, s, "p")
	addAccount(t, s, "a", auth.RoleMember)
	addDevice(t, s, "m-a", "a", true)
	addDevice(t, s, "m-b", "a", true)
	pgExec(t, s, `INSERT INTO session(id, project, machine_id, worktree, cc_session_id, opened_at, launched_at)
		SELECT 's' || i, 'p', CASE WHEN i % 10 = 0 THEN 'm-b' ELSE 'm-a' END, '/w/' || (i / 7000), 'cc-' || (i % 7000),
		       '2026-01-01T00:00:00.000000Z', CASE WHEN i % 3 = 0 THEN '2026-01-01T00:00:00.000000Z' END
		FROM generate_series(1, 10000) AS i`)
	// 띄움 관측 기록(띄운 행마다 하나)과 그보다 많은 다른 세션 기록(행마다 다섯) - 기록은 세션 색인(event_by_session)으로 찾아야 한다.
	pgExec(t, s, `INSERT INTO event(at, project, session_id, kind, payload)
		SELECT '2026-01-01T00:00:00.000000Z', 'p', 's' || i, 'session.launched',
		       json_build_object('cc', 'cc-' || (i % 7000), 'attended', true, 'tx', 'committed')::text
		FROM generate_series(1, 10000) AS i WHERE i % 3 = 0`)
	pgExec(t, s, `INSERT INTO event(at, project, session_id, kind, payload)
		SELECT '2026-01-01T00:00:00.000000Z', 'p', 's' || i, 'session.beat', '{}'
		FROM generate_series(1, 10000) AS i, generate_series(1, 5) AS k`)
	pgExec(t, s, `ANALYZE session`)
	pgExec(t, s, `ANALYZE event`)

	c, err := s.db.raw.Conn(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	simple := pgx.QueryExecModeSimpleProtocol
	if _, err := c.ExecContext(ctx, `SET plan_cache_mode = force_generic_plan`, simple); err != nil {
		t.Fatal(err)
	}
	for i, st := range []struct{ name, sql, args string }{
		{"turnSession 의 띄움 관측 기록", turnLaunchedQuery, "'m-a', 'cc-12', 's12', 'cc-12'"},
		{"turnSession 의 옛 띄움 칸", turnLaunchedLegacyQuery, "'m-a', 'cc-12'"},
		{"수신함 for_cc 의 대화 확인", conversationKnownQuery, "'m-a', 'cc-12'"},
	} {
		t.Run(st.name, func(t *testing.T) {
			bound, err := enginePG.bind(st.sql)
			if err != nil {
				t.Fatal(err)
			}
			name := "conv" + string(rune('0'+i))
			if _, err := c.ExecContext(ctx, "PREPARE "+name+" AS "+bound, simple); err != nil {
				t.Fatalf("PREPARE: %v", err)
			}
			var raw string
			if err := c.QueryRowContext(ctx, "EXPLAIN (FORMAT JSON) EXECUTE "+name+"("+st.args+")", simple).Scan(&raw); err != nil {
				t.Fatalf("EXPLAIN: %v", err)
			}
			var plans []struct {
				Plan planNode `json:"Plan"`
			}
			if err := json.Unmarshal([]byte(raw), &plans); err != nil || len(plans) != 1 {
				t.Fatalf("계획을 못 읽었다(%v): %s", err, raw)
			}
			var used []string
			plans[0].Plan.walk(func(n planNode) {
				if n.Relation == "session" || strings.HasPrefix(n.Index, "session") {
					used = append(used, n.Type+" "+n.Index)
				}
			})
			if !slices.ContainsFunc(used, func(u string) bool {
				return slices.Contains([]string{"Index Scan", "Index Only Scan", "Bitmap Index Scan"}, strings.TrimSuffix(u, " session_by_conversation")) &&
					strings.HasSuffix(u, " session_by_conversation")
			}) {
				t.Fatalf("session 을 대화 색인으로 안 읽는다(%q):\n%s", used, raw)
			}
			for _, u := range used {
				if strings.HasPrefix(u, "Seq Scan") {
					t.Fatalf("session 을 Seq Scan 으로 읽는다(%q):\n%s", used, raw)
				}
			}
			plans[0].Plan.walk(func(n planNode) {
				if n.Relation == "event" && n.Type == "Seq Scan" {
					t.Fatalf("event 를 Seq Scan 으로 읽는다:\n%s", raw)
				}
			})
		})
	}
}

// 생존 표는 내림이 그 증분이 만든 꼴일 때만 비운다: 증분 036 의 표를 다른 이름으로 옮겨 두고(행 있음) 같은 스키마 같은 이름에 다른 정의의
// 표(행 있음)를 만들면 37→35 는 거절하고, 두 표의 행과 판 37 이 그대로다. 이름만 보면 남의 표를 비우고 지운다(뒤의 행 세기는 빈 표를 본다).
func TestMigrate036DownKeepsAReplacedTable(t *testing.T) {
	ctx := context.Background()
	path, s := ledgerAtVersion(t, 37)
	addAccount(t, s, "a", auth.RoleMember)
	addDevice(t, s, "m-a", "a", true)
	seenRow(t, s, "m-a", "cc-1")
	for _, q := range []string{
		`ALTER TABLE public.conversation_seen RENAME TO conversation_seen_kept`,
		`CREATE TABLE public.conversation_seen (machine_id text, cc_session_id text, note text)`,
		`ALTER TABLE public.conversation_seen OWNER TO ` + pg.OwnerRole,
		`INSERT INTO public.conversation_seen VALUES ('m-x', 'cc-x', '남의 행')`,
	} {
		pgExec(t, s, q)
	}
	err := MigrateTo(ctx, path, 35, quietLog())
	if err == nil || !strings.Contains(err.Error(), "그 증분이 만든 꼴이 아니다") {
		t.Fatalf("다른 정의의 같은 이름 표가 있는데 37→35 가 %v(want 꼴 거절)", err)
	}
	if _, v, _, rerr := readMigrationState(ctx, s.db); rerr != nil || v != 37 {
		t.Fatalf("거절된 내림 뒤 판 %d(%v), want 37", v, rerr)
	}
	if n := pgCount(t, s, `SELECT count(*) FROM public.conversation_seen WHERE note = '남의 행'`); n != 1 {
		t.Fatalf("같은 이름의 남의 표 행 %d(want 1 그대로)", n)
	}
	if n := pgCount(t, s, `SELECT count(*) FROM public.conversation_seen_kept`); n != 1 {
		t.Fatalf("옮겨 둔 036 표의 행 %d(want 1 그대로)", n)
	}
}

// 생존 표의 꼴 표(downVolatileShapes)는 생존 표마다 하나씩 있고, 그 표를 만든 증분까지 갓 올린 원장의 꼴(내림 Tx 와 같이 원장 스키마에
// 묶고 잰 것)과 같다 - 다르면 멀쩡한 원장의 내림이 거절된다. 맨 위 판의 꼴도 같다: 여러 판의 내림은 위 판을 지우기 전에 모든 단을 재므로,
// 뒤의 증분이 생존 표를 고치면 그 내림이 제 표를 남의 표로 보고 거절한다(그때는 꼴 표를 판마다로 넓힌다).
func TestDownVolatileShapesMatchTheirIncrement(t *testing.T) {
	ctx := context.Background()
	shapeIn := func(s *Store, table string) string {
		t.Helper()
		c, err := s.db.raw.Conn(ctx)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = c.Close() }()
		tx, err := c.BeginTx(ctx, nil)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = tx.Rollback() }()
		if _, err := tx.ExecContext(ctx, enginePG.ledgerPin()); err != nil {
			t.Fatal(err)
		}
		q, err := enginePG.bind(volatileShapeQuery)
		if err != nil {
			t.Fatal(err)
		}
		var got string
		if err := tx.QueryRowContext(ctx, q, ledgerSchema, table).Scan(&got); err != nil {
			t.Fatalf("%s 의 꼴: %v", table, err)
		}
		return got
	}
	seen := map[string]bool{}
	for _, m := range pgMigrations {
		add, ok := downShape(m)
		if !ok {
			continue
		}
		for _, table := range add.Tables {
			if _, ok := downVolatileTables[table]; !ok {
				continue
			}
			seen[table] = true
			_, s := ledgerAtVersion(t, m.To)
			if got, want := shapeIn(s, table), downVolatileShapes[table]; got != want {
				t.Errorf("증분 %d 의 생존 표 %s 꼴이 표와 다르다:\n지금 %q\n  표 %q", m.To, table, got, want)
			}
		}
	}
	for table := range downVolatileTables {
		if !seen[table] {
			t.Errorf("생존 표 %s 를 만든 증분을 못 찾았다", table)
		}
	}
	for table := range downVolatileShapes {
		if _, ok := downVolatileTables[table]; !ok {
			t.Errorf("꼴 표의 %s 가 생존 표가 아니다", table)
		}
	}
	top := pgMigrations[len(pgMigrations)-1].To
	_, latest := ledgerAtVersion(t, top)
	for table, want := range downVolatileShapes {
		if got := shapeIn(latest, table); got != want {
			t.Errorf("맨 위 판 %d 의 생존 표 %s 꼴이 그 증분의 꼴과 다르다 - 뒤의 증분이 고친 표다:\n지금 %q\n  표 %q", top, table, got, want)
		}
	}
}
