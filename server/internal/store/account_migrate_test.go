package store

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/kweiza/flightdeck/internal/store/pg"
)

// 증분 020 의 옛 행 귀속을 Postgres 원장에서 잰다: 판 19 원장에 행을 심고 20 으로 올리면 소유자 계정이 생기고 행위자 칸이 모두
// 채워지며(판단의 갈래는 세션 · 보드 노트 · 그 밖으로 갈린다), 추가 전용 트리거는 다시 문다. 빈 원장에는 계정을 만들지 않는다.
// 바꾼 행 수가 표의 행 수와 다르면 증분 전체가 되감긴다.

// attributionSeed 는 판 19 모양의 행이다. 판단 넷이 갈래 셋을 모두 지난다: 세션이 있는 판단(session), 세션 없이 제목 머리가
// `[fdboard]` 인 판단(web), 세션 없이 제목이 없거나 `[fdboard]` 가 머리에 없는 판단(cli). 가장 이른 시각은 첫 표가 아닌 판단
// j3 의 것이다(attributionSeedEarliest) - 소유자 계정의 만든 때가 그것이어야 한다.
var attributionSeed = []string{
	`INSERT INTO project(id, path, default_branch, created_at) VALUES ('p', '/r/p', 'main', '2026-01-01T00:00:00.000000Z')`,
	`INSERT INTO machine(id, hostname, first_seen, last_seen) VALUES ('m', 'host-a', '2026-01-01T00:00:00.000000Z', '2026-01-01T00:00:00.000000Z')`,
	`INSERT INTO session(id, project, machine_id, worktree, cc_session_id, state, opened_at)
	 VALUES ('s1', 'p', 'm', '/w1', 'c1', 'active', '2026-01-01T00:00:00.000000Z')`,
	`INSERT INTO item(project, id, title, body, paths, labels, state, created_at) VALUES
	 ('p', 'i1', 't', 'b', '[]', '[]', 'open', '2026-01-01T00:00:00.000000Z'),
	 ('p', 'i2', 't', 'b', '[]', '[]', 'open', '2026-01-01T00:00:00.000000Z')`,
	`INSERT INTO judgment(id, project, session_id, at, kind, title, body) VALUES
	 ('j1', 'p', 's1', '2026-01-01T00:00:00.000000Z', 'decision', '[fdboard] 세션이 남긴 것', 'b'),
	 ('j2', 'p', NULL, '2026-01-01T00:00:00.000000Z', 'decision', '[fdboard] 소유자 노트', 'b'),
	 ('j3', NULL, NULL, '2025-12-31T23:59:59.000001Z', 'decision', NULL, 'b'),
	 ('j4', 'p', NULL, '2026-01-01T00:00:00.000000Z', 'decision', '머리가 아닌 [fdboard]', 'b')`,
	`INSERT INTO item_revision(project, item_id, rev, at, session_id, title, body, paths, reason) VALUES
	 ('p', 'i1', 1, '2026-01-01T00:00:00.000000Z', 's1', 't', 'b', '[]', 'r'),
	 ('p', 'i1', 2, '2026-01-01T00:00:00.000000Z', NULL, 't', 'b2', '[]', 'r2')`,
}

const attributionSeedEarliest = "2025-12-31T23:59:59.000001Z"

func seedAttribution(t *testing.T, s *Store) {
	t.Helper()
	for _, q := range attributionSeed {
		if _, err := s.db.ExecContext(context.Background(), q); err != nil {
			t.Fatalf("판 19 행 심기 실패(%s): %v", q, err)
		}
	}
}

func scanStrings(t *testing.T, s *Store, q string, args ...any) []string {
	t.Helper()
	rows, err := s.db.QueryContext(context.Background(), q, args...)
	if err != nil {
		t.Fatalf("%s: %v", q, err)
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var v string
		if err := rows.Scan(&v); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
		out = append(out, v)
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("%s: %v", q, err)
	}
	return out
}

func TestMigration020AttributesOldRowsToTheOwner(t *testing.T) {
	ctx := context.Background()
	path, s := ledgerAtVersion(t, 19)
	seedAttribution(t, s)
	if err := raiseLedger(t, path, 20, nil); err != nil {
		t.Fatalf("19→20: %v", err)
	}

	// 소유자 계정 하나: admin, 암호 · 메일 · 사용 중지 없음, 만든 때는 원장의 시각 꼴이다.
	var n int
	var login, display, role, created string
	var email, password, disabled *string
	if err := s.db.QueryRowContext(ctx, `SELECT count(*) FROM account`).Scan(&n); err != nil || n != 1 {
		t.Fatalf("계정이 %d 개다(기대 1): %v", n, err)
	}
	if err := s.db.QueryRowContext(ctx, `SELECT login, display_name, email, role, password_hash, created_at, disabled_at
		FROM account WHERE id = ?`, OwnerAccountID).Scan(&login, &display, &email, &role, &password, &created, &disabled); err != nil {
		t.Fatalf("소유자 계정 읽기: %v", err)
	}
	if login != OwnerAccountID || display != OwnerAccountID || role != "admin" || email != nil || password != nil || disabled != nil {
		t.Errorf("소유자 계정이 %q · %q · %q · 메일 %v · 암호 %v · 사용 중지 %v 다", login, display, role, email, password, disabled)
	}
	// 만든 때는 옛 행 시각의 최솟값이다 - 지금 시각이면 같은 원장을 따로 올린 둘이 대조에서 갈린다.
	if created != attributionSeedEarliest {
		t.Errorf("소유자 계정의 만든 때가 %q 다(기대: 옛 행 시각의 최솟값 %q)", created, attributionSeedEarliest)
	}

	// 행위자 칸: 모두 소유자다. 기기 이름은 hostname 이고, 토큰은 없다. 항목의 만든 세션은 채우지 않는다.
	for q, want := range map[string][]string{
		`SELECT account_id || '/' || name || '/' || coalesce(token_hash, '-') FROM machine`: {"owner/host-a/-"},
		`SELECT account_id FROM session`: {"owner"},
		`SELECT created_by || '/' || coalesce(created_session, '-') FROM item ORDER BY id`: {"owner/-", "owner/-"},
		`SELECT id || '/' || author || '/' || via FROM judgment ORDER BY id`: {
			"j1/owner/session", "j2/owner/web", "j3/owner/cli", "j4/owner/cli"},
		`SELECT author FROM item_revision ORDER BY rev`: {"owner", "owner"},
	} {
		if got := scanStrings(t, s, q); !slices.Equal(got, want) {
			t.Errorf("%s = %v, 기대 %v", q, got, want)
		}
	}

	a, err := readAttribution(ctx, s.db)
	if err != nil {
		t.Fatal(err)
	}
	if !a.Owner || a.Unattributed() != 0 || len(a.Columns) != len(actorColumns) ||
		!slices.Equal(a.Via, []ViaCount{{"cli", 2}, {"session", 1}, {"web", 1}}) {
		t.Errorf("귀속 축이 %+v 다", a)
	}

	// 끄고(지우고) 다시 켠(만든) 트리거가 문다. 개정의 갱신 금지 칸에 author 가 들었다.
	for _, q := range []string{
		`UPDATE judgment SET author = NULL WHERE id = 'j1'`,
		`UPDATE judgment SET body = 'x' WHERE id = 'j1'`,
		`UPDATE item_revision SET author = NULL WHERE rev = 1`,
		`UPDATE item_revision SET title = 'x' WHERE rev = 1`,
		`DELETE FROM judgment WHERE id = 'j3'`,
	} {
		if _, err := s.db.ExecContext(ctx, q); err == nil || !strings.Contains(err.Error(), "추가 전용") && !strings.Contains(err.Error(), "삭제할 수 없다") {
			t.Errorf("%s 가 추가 전용 트리거에 안 걸렸다: %v", q, err)
		}
	}
}

// 행이 하나도 없는 원장에는 소유자 계정을 만들지 않는다 - 이관의 빈 대상이 원본의 계정 행을 그대로 받는다.
func TestMigration020LeavesAnEmptyLedgerWithoutAccounts(t *testing.T) {
	ctx := context.Background()
	path, s := ledgerAtVersion(t, 19)
	if err := raiseLedger(t, path, 20, nil); err != nil {
		t.Fatalf("19→20: %v", err)
	}
	a, err := readAttribution(ctx, s.db)
	if err != nil {
		t.Fatal(err)
	}
	var n int
	if err := s.db.QueryRowContext(ctx, `SELECT count(*) FROM account`).Scan(&n); err != nil || n != 0 || a.Owner {
		t.Fatalf("빈 원장에 계정이 %d 개 생겼다(소유자 %v): %v", n, a.Owner, err)
	}
}

// 바꾼 행 수가 표의 행 수와 다르면 증분 전체가 되감긴다: 판은 19 그대로이고 계정 표도 행위자 칸도 없으며, 꺼 둔(지운) 트리거가
// 제자리다. 마지막 귀속 UPDATE(item_revision, 그 표의 트리거를 끈 뒤다)가 한 행을 건너뛰게 증분의 글을 바꿔 잰다. 앞 자리를 바꾸면 트리거를 끄기 전에 서서 「꺼 둔 것이 돌아온다」를 못 잰다.
func TestMigration020RollsBackWhenACountDisagrees(t *testing.T) {
	ctx := context.Background()
	const full = "UPDATE item_revision SET author = 'owner' WHERE author IS NULL"
	skipOne := func(steps []Migration) []Migration {
		out := slices.Clone(steps)
		for i := range out {
			if out[i].To != 20 {
				continue
			}
			if strings.Count(out[i].SQL, full) != 1 {
				t.Fatalf("증분 020 에 %q 가 한 번 있어야 한다 - 이 시험의 좌표가 틀렸다", full)
			}
			out[i].SQL = strings.Replace(out[i].SQL, full, full+" AND rev <> 2", 1)
		}
		return out
	}
	path, s := ledgerAtVersion(t, 19)
	seedAttribution(t, s)
	err := raiseLedger(t, path, 20, skipOne)
	why := "옛 행 귀속: item_revision 행 2개 중 1개만 바뀌었다"
	if err == nil || !strings.Contains(err.Error(), why) {
		t.Fatalf("한 행을 건너뛴 귀속이 섰어야 한다(기대 %q): %v", why, err)
	}
	if v, _, _, _ := downFacts(t, s, 19, "event_by_project_kind"); v != 19 {
		t.Fatalf("되감기지 않았다: 판 %d", v)
	}
	cat := `SELECT count(*) FROM pg_class WHERE relname = 'account'`
	var n int
	if err := s.db.QueryRowContext(ctx, cat).Scan(&n); err != nil || n != 0 {
		t.Fatalf("되감긴 증분의 account 표가 남았다(%d): %v", n, err)
	}
	if _, err := s.db.ExecContext(ctx, `UPDATE judgment SET body = 'x' WHERE id = 'j1'`); err == nil ||
		!strings.Contains(err.Error(), "추가 전용") {
		t.Fatalf("되감긴 뒤 judgment 의 추가 전용 트리거가 안 문다: %v", err)
	}
	if _, err := s.db.ExecContext(ctx, `UPDATE item_revision SET body = 'x' WHERE rev = 1`); err == nil ||
		!strings.Contains(err.Error(), "추가 전용") {
		t.Fatalf("되감긴 뒤 item_revision 의 추가 전용 트리거가 안 문다: %v", err)
	}
	// 고친 증분 없이 다시 올리면 선다.
	if err := raiseLedger(t, path, 20, nil); err != nil {
		t.Fatalf("되감긴 뒤 다시 올리기: %v", err)
	}
}

// ownerRoots 는 판 19 의 뿌리 표다(다른 표를 NOT NULL FK 로 안 가리킨다). 증분 020 은 이 여섯 가운데 하나에라도 행이 있으면
// 소유자 계정을 만들고, 만든 때를 그 시각 칸의 최솟값으로 한다. 행마다 시각을 달리 심어 어느 표의 값이 골렸는지 보인다.
var ownerRoots = []struct{ table, insert, at string }{
	{"project", `INSERT INTO project(id, path, default_branch, created_at) VALUES ('p', '/r/p', 'main', '%s')`, "2026-02-01T00:00:00.000000Z"},
	{"machine", `INSERT INTO machine(id, hostname, first_seen, last_seen) VALUES ('m', 'h', '%s', '2026-09-09T00:00:00.000000Z')`, "2026-02-02T00:00:00.000000Z"},
	{"judgment", `INSERT INTO judgment(id, project, session_id, at, kind, title, body) VALUES ('j', NULL, NULL, '%s', 'decision', NULL, 'b')`, "2026-02-03T00:00:00.000000Z"},
	{"pick_eval", `INSERT INTO pick_eval(project, session_id, at, rejected) VALUES ('p', 's', '%s', '[]')`, "2026-02-04T00:00:00.000000Z"},
	{"event", `INSERT INTO event(at, kind) VALUES ('%s', 'project.add')`, "2026-02-05T00:00:00.000000Z"},
	{"idempotency", `INSERT INTO idempotency(key, fingerprint, status, ctype, body, at) VALUES ('k', 'f', 200, 'application/json', '', '%s')`, "2026-02-06T00:00:00.000000Z"},
}

// 업무 행이 한 표에만 있어도(project 한 행, event 한 행 …) 소유자 계정이 생기고, 만든 때는 그 행의 시각이다. 완전히 빈 원장과는
// TestMigration020LeavesAnEmptyLedgerWithoutAccounts 가 가른다.
func TestMigration020CreatesTheOwnerForAnyBusinessRow(t *testing.T) {
	ctx := context.Background()
	for _, r := range ownerRoots {
		t.Run(r.table, func(t *testing.T) {
			path, s := ledgerAtVersion(t, 19)
			if _, err := s.db.ExecContext(ctx, fmt.Sprintf(r.insert, r.at)); err != nil {
				t.Fatalf("%s 한 행 심기: %v", r.table, err)
			}
			if err := raiseLedger(t, path, 20, nil); err != nil {
				t.Fatalf("19→20: %v", err)
			}
			if got := scanStrings(t, s, `SELECT id || '/' || created_at FROM account`); !slices.Equal(got, []string{OwnerAccountID + "/" + r.at}) {
				t.Errorf("%s 한 행뿐인 원장의 계정이 %v 다(기대: 소유자 하나, 만든 때 %s)", r.table, got, r.at)
			}
		})
	}
}

// 소유자 계정의 만든 때는 업무 행의 시각 가운데 가장 이른 것이다 - 표 사이(판단의 1월 · 프로젝트의 2월)에서도 한 표 안(사건 두
// 행)에서도. 옮긴 원장의 시각 칸은 글이다(이관이 SQLite 의 BLOB 시각도 글로 옮긴다).
func TestMigration020OwnerTimeIsTheEarliestRowTime(t *testing.T) {
	ctx := context.Background()
	const jan, feb = "2026-01-05T00:00:00.000000Z", "2026-02-01T00:00:00.000000Z"
	for _, c := range []struct {
		name string
		seed []string
	}{
		{"표 사이", []string{
			`INSERT INTO project(id, path, default_branch, created_at) VALUES ('p', '/r/p', 'main', '` + feb + `')`,
			`INSERT INTO judgment(id, project, session_id, at, kind, title, body) VALUES ('j', NULL, NULL, '` + jan + `', 'decision', NULL, 'b')`,
		}},
		{"한 표 안", []string{
			`INSERT INTO event(at, kind) VALUES ('` + feb + `', 'project.add')`,
			`INSERT INTO event(at, kind) VALUES ('` + jan + `', 'project.add')`,
		}},
	} {
		t.Run(c.name, func(t *testing.T) {
			path, s := ledgerAtVersion(t, 19)
			for _, q := range c.seed {
				if _, err := s.db.ExecContext(ctx, q); err != nil {
					t.Fatalf("심기(%s): %v", q, err)
				}
			}
			if err := raiseLedger(t, path, 20, nil); err != nil {
				t.Fatalf("19→20: %v", err)
			}
			if got := scanStrings(t, s, `SELECT id || '/' || created_at FROM account`); !slices.Equal(got, []string{OwnerAccountID + "/" + jan}) {
				t.Errorf("소유자 계정이 %v 다(기대: 만든 때 %s - 가장 이른 시각)", got, jan)
			}
		})
	}
}

// ownerRoots 밖의 판 19 표는 모두 NOT NULL FK 칸을 가진다 - 그 행이 있으면 FK 가 가리키는 행도 있으므로, 뿌리 여섯만 보아도
// 「업무 행이 하나라도 있다」를 놓치지 않는다. 판 19 에 뿌리 표가 늘면 여기서 선다(020 의 조건에도 그 표를 더해야 한다).
func TestMigration020OwnerRootsHoldEveryOtherTable(t *testing.T) {
	ctx := context.Background()
	_, s := ledgerAtVersion(t, 19)
	roots := map[string]bool{"schema_version": true}
	for _, r := range ownerRoots {
		roots[r.table] = true
	}
	tables := liveTables(t, s)
	if len(tables) < len(roots) {
		t.Fatalf("판 19 의 표가 %d 개뿐이다: %v", len(tables), tables)
	}
	for _, table := range tables {
		var held int
		if err := s.db.QueryRowContext(ctx, `SELECT count(*) FROM pg_constraint f
			JOIN pg_attribute c ON c.attrelid = f.conrelid AND c.attnum = ANY(f.conkey)
			WHERE f.contype = 'f' AND f.conrelid = to_regclass(?) AND c.attnotnull`, table).Scan(&held); err != nil {
			t.Fatal(err)
		}
		if roots[table] == (held > 0) {
			t.Errorf("%s: 뿌리 표 %v 인데 NOT NULL FK 칸이 %d 개다", table, roots[table], held)
		}
	}
}

// 새 표 넷의 기본키는 NULL 을 거절한다(23502).
func TestMigration020KeysRefuseNull(t *testing.T) {
	ctx := context.Background()
	const at = "2026-01-01T00:00:00.000000Z"
	_, s := ledgerAtVersion(t, 20)
	if _, err := s.db.ExecContext(ctx, `INSERT INTO account(id, login, display_name, role, created_at)
		VALUES ('a', 'a', 'a', 'admin', '`+at+`')`); err != nil {
		t.Fatal(err)
	}
	for _, q := range []string{
		`INSERT INTO account(login, display_name, role, created_at) VALUES ('b', 'b', 'member', '` + at + `')`,
		`INSERT INTO invite(token_hash, created_by, role, created_at, expires_at) VALUES ('t', 'a', 'member', '` + at + `', '` + at + `')`,
		`INSERT INTO web_session(account_id, created_at, expires_at, last_seen_at) VALUES ('a', '` + at + `', '` + at + `', '` + at + `')`,
		`INSERT INTO device_code(user_code, requested_name, requested_ip, requested_at, expires_at)
		 VALUES ('u', 'n', '127.0.0.1', '` + at + `', '` + at + `')`,
	} {
		_, err := s.db.ExecContext(ctx, q)
		if c := driverCodeOf(err); c.state != "23502" {
			t.Errorf("키를 뺀 %s 가 NOT NULL 로 거절되지 않았다(%v): %v", q, c, err)
		}
	}
}

// ── 증분 047: 계정 단계로 좁힌 원장의 빈 행위자 칸 귀속 · NOT NULL 잠금 ──────────────────────────────────────────

const lockAt = "2026-03-01T00:00:00.000000Z"

// lockSeed 는 판 46 원장에 전환 단계 쓰기의 꼴(행위자 칸이 빈 행)과 이미 계정이 있는 행을 섞어 심는다. 빈 행: 기기 m0(이름도 없다) ·
// 세션 s0 · 항목 i0 · 판단 셋(세션 · `[fdboard]` 머리 · 그 밖 - via 는 전환 단계도 채우므로 하나만 비운다) · 개정 rev 1. 계정 kim 의
// 행(기기 mk · 세션 sk · 항목 ik · 판단 jk · 개정 rev 2)은 그대로여야 한다.
func lockSeed(t *testing.T, s *Store, extra ...string) {
	t.Helper()
	at := "'" + lockAt + "'"
	for _, q := range append([]string{
		`INSERT INTO account(id, login, display_name, role, created_at) VALUES ('kim', 'kim', 'kim', 'member', ` + at + `)`,
		`INSERT INTO project(id, path, default_branch, created_at) VALUES ('p', '/r/p', 'main', ` + at + `)`,
		`INSERT INTO machine(id, hostname, first_seen, last_seen) VALUES ('m0', 'host-0', ` + at + `, ` + at + `)`,
		`INSERT INTO machine(id, hostname, first_seen, last_seen, account_id, name) VALUES ('mk', 'host-k', ` + at + `, ` + at + `, 'kim', 'kim-mac')`,
		`INSERT INTO session(id, project, machine_id, worktree, cc_session_id, state, opened_at) VALUES ('s0', 'p', 'm0', '/w0', 'c0', 'active', ` + at + `)`,
		`INSERT INTO session(id, project, machine_id, worktree, cc_session_id, state, opened_at, account_id) VALUES ('sk', 'p', 'mk', '/wk', 'ck', 'active', ` + at + `, 'kim')`,
		`INSERT INTO item(project, id, title, body, paths, labels, state, created_at) VALUES ('p', 'i0', 't', 'b', '[]', '[]', 'open', ` + at + `)`,
		`INSERT INTO item(project, id, title, body, paths, labels, state, created_at, created_by) VALUES ('p', 'ik', 't', 'b', '[]', '[]', 'open', ` + at + `, 'kim')`,
		`INSERT INTO judgment(id, project, session_id, at, kind, title, body, via) VALUES
		 ('j0s', 'p', 's0', ` + at + `, 'decision', 'with-session', 'b', 'session'),
		 ('j0w', 'p', NULL, ` + at + `, 'decision', '[fdboard] 소유자 노트', 'b', 'web')`,
		`INSERT INTO judgment(id, project, session_id, at, kind, title, body) VALUES ('j0c', 'p', NULL, ` + at + `, 'decision', 'plain', 'b')`,
		`INSERT INTO judgment(id, project, session_id, at, kind, title, body, author, via) VALUES ('jk', 'p', 'sk', ` + at + `, 'decision', 'k', 'b', 'kim', 'session')`,
		`INSERT INTO item_revision(project, item_id, rev, at, session_id, title, body, paths, reason) VALUES ('p', 'i0', 1, ` + at + `, 's0', 't', 'b', '[]', 'r')`,
		`INSERT INTO item_revision(project, item_id, rev, at, session_id, title, body, paths, reason, author) VALUES ('p', 'i0', 2, ` + at + `, 'sk', 't', 'b2', '[]', 'r2', 'kim')`,
	}, extra...) {
		if _, err := s.db.ExecContext(context.Background(), q); err != nil {
			t.Fatalf("판 46 행 심기 실패(%s): %v", q, err)
		}
	}
}

// authMarker 는 원장의 인증 단계 표지 한 행이다(store 의 NoteAuthMode 가 쓰는 꼴).
func authMarker(payload string) string {
	return `INSERT INTO event(at, kind, payload) VALUES ('` + lockAt + `', '` + eventServerAuthMode + `', '` + payload + `')`
}

const lockOwnerRow = `INSERT INTO account(id, login, display_name, role, created_at) VALUES ('owner', 'owner', 'owner', 'admin', '` + lockAt + `')`

// actorNotNull 은 actorColumns 마다 NOT NULL 인가다(칸 이름 → 참 · 거짓).
func actorNotNull(t *testing.T, s *Store) map[string]bool {
	t.Helper()
	out := map[string]bool{}
	for _, c := range actorColumns {
		var nn bool
		if err := s.db.QueryRowContext(context.Background(), `SELECT attnotnull FROM pg_attribute
			WHERE attrelid = to_regclass(?) AND attname = ? AND NOT attisdropped`, c.table, c.column).Scan(&nn); err != nil {
			t.Fatalf("%s.%s 의 NOT NULL 읽기: %v", c.table, c.column, err)
		}
		out[c.table+"."+c.column] = nn
	}
	return out
}

// actorSnapshot 은 귀속을 잴 칸 값이다(빈 칸은 '-').
var actorSnapshot = []string{
	`SELECT id || '/' || coalesce(account_id, '-') || '/' || coalesce(name, '-') FROM machine ORDER BY id`,
	`SELECT id || '/' || coalesce(account_id, '-') FROM session ORDER BY id`,
	`SELECT id || '/' || coalesce(created_by, '-') FROM item ORDER BY id`,
	`SELECT id || '/' || coalesce(author, '-') || '/' || coalesce(via, '-') FROM judgment ORDER BY id`,
	`SELECT rev || '/' || coalesce(author, '-') FROM item_revision ORDER BY rev`,
}

func snapshotActors(t *testing.T, s *Store) [][]string {
	t.Helper()
	out := make([][]string, len(actorSnapshot))
	for i, q := range actorSnapshot {
		out[i] = scanStrings(t, s, q)
	}
	return out
}

// 표지가 「올렸다」(accounts)인 원장은 47 로 오르며 빈 행위자 칸을 모두 소유자에게 귀속하고(기기 이름은 hostname, 판단 via 는 020 규칙),
// 계정이 있던 행은 그대로 두고, 여섯 칸을 NOT NULL 로 잠근다. 잠근 뒤 계정 없는 쓰기(빈 칸)는 23502 로 서고, 끄고 켠 추가 전용 트리거는
// 다시 문다.
func TestMigration047AttributesTransitionRowsAndLocksARaisedLedger(t *testing.T) {
	ctx := context.Background()
	path, s := ledgerAtVersion(t, 46)
	lockSeed(t, s, lockOwnerRow, authMarker(`{"mode":"transition"}`), authMarker(`{"mode":"accounts"}`))
	if err := raiseLedger(t, path, 47, nil); err != nil {
		t.Fatalf("46→47: %v", err)
	}
	want := [][]string{
		{"m0/owner/host-0", "mk/kim/kim-mac"},
		{"s0/owner", "sk/kim"},
		{"i0/owner", "ik/kim"},
		{"j0c/owner/cli", "j0s/owner/session", "j0w/owner/web", "jk/kim/session"},
		{"1/owner", "2/kim"},
	}
	if got := snapshotActors(t, s); !slices.EqualFunc(got, want, slices.Equal[[]string]) {
		t.Errorf("귀속 뒤 칸이 %v 다(기대 %v)", got, want)
	}
	for col, nn := range actorNotNull(t, s) {
		if !nn {
			t.Errorf("%s 가 NOT NULL 로 안 잠겼다", col)
		}
	}
	a, err := readAttribution(ctx, s.db)
	if err != nil || a.Unattributed() != 0 {
		t.Errorf("귀속 축의 빈 칸이 %d 다: %v", a.Unattributed(), err)
	}
	at := "'" + lockAt + "'"
	for _, q := range []string{
		`INSERT INTO machine(id, hostname, first_seen, last_seen) VALUES ('m9', 'h', ` + at + `, ` + at + `)`,
		`INSERT INTO session(id, project, machine_id, worktree, cc_session_id, state, opened_at) VALUES ('s9', 'p', 'mk', '/w9', 'c9', 'active', ` + at + `)`,
		`INSERT INTO item(project, id, title, body, paths, labels, state, created_at) VALUES ('p', 'i9', 't', 'b', '[]', '[]', 'open', ` + at + `)`,
		`INSERT INTO judgment(id, project, at, kind, body, via) VALUES ('j9', 'p', ` + at + `, 'decision', 'b', 'cli')`,
		`INSERT INTO judgment(id, project, at, kind, body, author) VALUES ('j8', 'p', ` + at + `, 'decision', 'b', 'kim')`,
		`INSERT INTO item_revision(project, item_id, rev, at, title, body, paths, reason) VALUES ('p', 'ik', 1, ` + at + `, 't', 'b', '[]', 'r')`,
	} {
		_, err := s.db.ExecContext(ctx, q)
		if c := driverCodeOf(err); c.state != "23502" {
			t.Errorf("잠근 칸을 비운 %s 가 NOT NULL 로 거절되지 않았다(%v): %v", q, c, err)
		}
	}
	for _, q := range []string{
		`UPDATE judgment SET body = 'x' WHERE id = 'j0c'`,
		`UPDATE item_revision SET title = 'x' WHERE rev = 1`,
	} {
		if _, err := s.db.ExecContext(ctx, q); err == nil || !strings.Contains(err.Error(), "추가 전용") {
			t.Errorf("%s 가 추가 전용 트리거에 안 걸렸다: %v", q, err)
		}
	}
}

// 표지가 「올렸다」가 아닌 원장(표지 없음 · 마지막 표지가 transition - 명시한 되돌리기)은 47 로 올라도 아무것도 안 바뀐다: 빈 칸은 빈
// 채로, 칸은 NULL 을 받는다 - 그 원장의 공용 토큰 쓰기가 계정 없이 서야 하므로. 「올렸다」 쪽의 대조로 accounts 하나와 못 읽은 표지
// (JSON 이 아님 · mode 가 문자열이 아님 · 첫 mode 가 transition 이 아님)는 잠긴다 - auth.JudgeLedgerMode 처럼 모르는 것을 transition
// 으로 접지 않는다. 중복 키는 첫 값이다(store 의 payloadTopString).
func TestMigration047FollowsTheLastAuthModeMarker(t *testing.T) {
	ctx := context.Background()
	for _, c := range []struct {
		name    string
		markers []string
		locked  bool
	}{
		{"표지 없음", nil, false},
		{"되돌린 transition", []string{`{"mode":"accounts"}`, `{"mode":"transition"}`}, false},
		{"공백 둘린 transition", []string{`{"mode":" transition\n"}`}, false},
		{"accounts", []string{`{"mode":"accounts"}`}, true},
		{"JSON 이 아님", []string{`not json`}, true},
		{"mode 가 수", []string{`{"mode":1}`}, true},
		{"중복 키의 첫 값", []string{`{"mode":"accounts","mode":"transition"}`}, true},
	} {
		t.Run(c.name, func(t *testing.T) {
			path, s := ledgerAtVersion(t, 46)
			extra := []string{lockOwnerRow}
			for _, m := range c.markers {
				extra = append(extra, authMarker(m))
			}
			lockSeed(t, s, extra...)
			// 서버의 기동 판정이 읽는 표지와 같은 값인지 먼저 잰다(빈 글 · transition 이 「안 올렸다」).
			last, err := s.LastAuthMode(ctx)
			if err != nil {
				t.Fatal(err)
			}
			if raised := last != "" && last != "transition"; raised != c.locked {
				t.Fatalf("서버 판정의 표지가 %q 다 - 이 사례의 기대(잠김 %v)와 어긋난다", last, c.locked)
			}
			before := snapshotActors(t, s)
			if err := raiseLedger(t, path, 47, nil); err != nil {
				t.Fatalf("46→47: %v", err)
			}
			for col, nn := range actorNotNull(t, s) {
				if nn != c.locked {
					t.Errorf("%s 의 NOT NULL 이 %v 다(기대 %v)", col, nn, c.locked)
				}
			}
			if after := snapshotActors(t, s); !c.locked && !slices.EqualFunc(after, before, slices.Equal[[]string]) {
				t.Errorf("안 올린 원장의 칸이 바뀌었다: %v → %v", before, after)
			}
		})
	}
}

// 'owner' 행이 없는 원장(빈 원장에서 부트스트랩으로 시작한 서버)은 서버의 소유자 판정(ownerAccount)과 같은 계정 - 커밋된 첫 부트스트랩
// 기록의 계정 - 에 귀속한다. 커밋 표시가 없거나 계정 행이 없거나 JSON 이 아닌 기록은 건너뛴다.
func TestMigration047AttributesToTheBootstrapOwner(t *testing.T) {
	ctx := context.Background()
	path, s := ledgerAtVersion(t, 46)
	at := "'" + lockAt + "'"
	lockSeed(t, s,
		`INSERT INTO account(id, login, display_name, role, created_at) VALUES ('boot', 'boot', 'boot', 'admin', `+at+`), ('late', 'late', 'late', 'admin', `+at+`)`,
		`INSERT INTO event(at, kind, payload) VALUES
		 (`+at+`, 'account.bootstrap', 'not json'),
		 (`+at+`, 'account.bootstrap', '{"account_id":"late","tx":"rolled_back"}'),
		 (`+at+`, 'account.bootstrap', '{"account_id":"gone","tx":"committed"}'),
		 (`+at+`, 'account.bootstrap', '{"account_id":"boot","tx":"committed"}'),
		 (`+at+`, 'account.bootstrap', '{"account_id":"late","tx":"committed"}')`,
		authMarker(`{"mode":"accounts"}`))
	owner, err := s.OwnerAccount(ctx)
	if err != nil || owner != "boot" {
		t.Fatalf("서버 판정 = %q, %v", owner, err)
	}
	if err := raiseLedger(t, path, 47, nil); err != nil {
		t.Fatalf("46→47: %v", err)
	}
	got := snapshotActors(t, s)
	if !slices.Equal(got[1], []string{"s0/boot", "sk/kim"}) || !slices.Equal(got[4], []string{"1/boot", "2/kim"}) {
		t.Errorf("부트스트랩 소유자에게 귀속하지 않았다: %v", got)
	}
}

// 빈 칸이 있는데 소유자를 확정할 기록이 없으면 귀속도 잠금도 안 한다(일부만 잠그거나 판올림을 세우지 않는다). 빈 칸이 없으면 소유자
// 없이도 잠근다.
func TestMigration047WithoutAnOwnerLocksOnlyAFullLedger(t *testing.T) {
	t.Run("빈 칸 있음", func(t *testing.T) {
		path, s := ledgerAtVersion(t, 46)
		lockSeed(t, s, authMarker(`{"mode":"accounts"}`))
		before := snapshotActors(t, s)
		if err := raiseLedger(t, path, 47, nil); err != nil {
			t.Fatalf("46→47: %v", err)
		}
		for col, nn := range actorNotNull(t, s) {
			if nn {
				t.Errorf("소유자 없이 빈 칸이 있는 원장의 %s 가 잠겼다", col)
			}
		}
		if after := snapshotActors(t, s); !slices.EqualFunc(after, before, slices.Equal[[]string]) {
			t.Errorf("소유자 없는 원장의 칸이 바뀌었다: %v → %v", before, after)
		}
	})
	t.Run("빈 칸 없음", func(t *testing.T) {
		path, s := ledgerAtVersion(t, 46)
		at := "'" + lockAt + "'"
		for _, q := range []string{
			`INSERT INTO account(id, login, display_name, role, created_at) VALUES ('kim', 'kim', 'kim', 'member', ` + at + `)`,
			`INSERT INTO judgment(id, at, kind, body, author, via) VALUES ('jk', ` + at + `, 'decision', 'b', 'kim', 'cli')`,
			authMarker(`{"mode":"accounts"}`),
		} {
			if _, err := s.db.ExecContext(context.Background(), q); err != nil {
				t.Fatalf("%s: %v", q, err)
			}
		}
		if err := raiseLedger(t, path, 47, nil); err != nil {
			t.Fatalf("46→47: %v", err)
		}
		for col, nn := range actorNotNull(t, s) {
			if !nn {
				t.Errorf("빈 칸 없는 원장의 %s 가 안 잠겼다", col)
			}
		}
	})
}

// 바꾼 행 수가 빈 행 수와 다르면 증분 전체가 되감긴다: 판은 46 그대로, 칸은 비고 NULL 을 받으며, 꺼 둔 트리거가 다시 문다. 마지막 귀속
// UPDATE(item_revision - 두 트리거를 끈 뒤다)가 한 행을 건너뛰게 증분의 글을 바꿔 잰다.
func TestMigration047RollsBackWhenACountDisagrees(t *testing.T) {
	ctx := context.Background()
	const full = "UPDATE item_revision SET author = owner_id WHERE author IS NULL"
	skipOne := func(steps []Migration) []Migration {
		out := slices.Clone(steps)
		for i := range out {
			if out[i].To != 47 {
				continue
			}
			if strings.Count(out[i].SQL, full) != 1 {
				t.Fatalf("증분 047 에 %q 가 한 번 있어야 한다 - 이 시험의 좌표가 틀렸다", full)
			}
			out[i].SQL = strings.Replace(out[i].SQL, full, full+" AND rev <> 1", 1)
		}
		return out
	}
	path, s := ledgerAtVersion(t, 46)
	lockSeed(t, s, lockOwnerRow, authMarker(`{"mode":"accounts"}`))
	before := snapshotActors(t, s)
	err := raiseLedger(t, path, 47, skipOne)
	why := "전환 단계 행 귀속: item_revision 행 1개 중 0개만 바뀌었다"
	if err == nil || !strings.Contains(err.Error(), why) {
		t.Fatalf("한 행을 건너뛴 귀속이 섰어야 한다(기대 %q): %v", why, err)
	}
	if v, _, _, _ := downFacts(t, s, 46, "claim_live_by_session"); v != 46 {
		t.Fatalf("되감기지 않았다: 판 %d", v)
	}
	if after := snapshotActors(t, s); !slices.EqualFunc(after, before, slices.Equal[[]string]) {
		t.Errorf("되감긴 증분의 귀속이 남았다: %v → %v", before, after)
	}
	for col, nn := range actorNotNull(t, s) {
		if nn {
			t.Errorf("되감긴 증분의 잠금이 %s 에 남았다", col)
		}
	}
	for _, q := range []string{`UPDATE judgment SET body = 'x' WHERE id = 'j0c'`, `UPDATE item_revision SET body = 'x' WHERE rev = 1`} {
		if _, err := s.db.ExecContext(ctx, q); err == nil || !strings.Contains(err.Error(), "추가 전용") {
			t.Fatalf("되감긴 뒤 %s 가 추가 전용 트리거에 안 걸렸다: %v", q, err)
		}
	}
	if err := raiseLedger(t, path, 47, nil); err != nil {
		t.Fatalf("되감긴 뒤 다시 올리기: %v", err)
	}
}

// 명시 잠금 규칙의 증분(pg.LockOf)은 빈 원장(이관 대상의 꼴 - 표지도 행도 없다)에서 카탈로그도 행도 안 바꾼다: 판 범위의 위쪽
// (pg.ImportCeiling)이 그 판을 건너는 근거다. 판 행 하나만 는다.
func TestLockStepsLeaveAnEmptyLedger(t *testing.T) {
	var found []int
	for _, st := range pg.Steps {
		if _, ok := pg.LockOf(st); !ok {
			continue
		}
		found = append(found, st.To)
		t.Run(fmt.Sprint(st.To), func(t *testing.T) {
			path, s := ledgerAtVersion(t, st.To-1)
			before := catalogSnapshot(t, s)
			if err := raiseLedger(t, path, st.To, nil); err != nil {
				t.Fatalf("%d→%d: %v", st.To-1, st.To, err)
			}
			if got := catalogSnapshot(t, s); !slices.Equal(got, before) {
				added, removed := catalogDiff(before, got)
				t.Errorf("빈 원장의 카탈로그가 바뀌었다: 더함 %q 지움 %q", added, removed)
			}
			var rows int
			if err := s.db.QueryRowContext(context.Background(), `SELECT (SELECT count(*) FROM account) + (SELECT count(*) FROM event)
				+ (SELECT count(*) FROM machine)`).Scan(&rows); err != nil || rows != 0 {
				t.Errorf("빈 원장에 행이 %d 개 생겼다: %v", rows, err)
			}
		})
	}
	if !slices.Equal(found, []int{47}) {
		t.Fatalf("명시 잠금 규칙의 증분이 %v 다(기대 [47]) - 규칙과 증분의 잠금 줄이 어긋났다", found)
	}
}

// 잠근 판 47 원장을 46 으로 내리면 여섯 칸의 NOT NULL 만 걷히고 채운 값은 그대로다(기록을 잃지 않는다). 다시 올리면 빈 칸이 없어 귀속 없이
// 다시 잠근다.
func TestMigration047LowersByLiftingNotNull(t *testing.T) {
	ctx := context.Background()
	path, s := ledgerAtVersion(t, 46)
	lockSeed(t, s, lockOwnerRow, authMarker(`{"mode":"accounts"}`))
	if err := raiseLedger(t, path, 47, nil); err != nil {
		t.Fatalf("46→47: %v", err)
	}
	filled := snapshotActors(t, s)
	if err := MigrateTo(ctx, path, 46, quietLog()); err != nil {
		t.Fatalf("47→46 내림: %v", err)
	}
	if v, _, _, _ := downFacts(t, s, 47, "claim_live_by_session"); v != 46 {
		t.Fatalf("내린 판이 %d 다", v)
	}
	for col, nn := range actorNotNull(t, s) {
		if nn {
			t.Errorf("내린 원장의 %s 가 아직 NOT NULL 이다", col)
		}
	}
	if got := snapshotActors(t, s); !slices.EqualFunc(got, filled, slices.Equal[[]string]) {
		t.Errorf("내림이 채운 값을 바꿨다: %v → %v", filled, got)
	}
	if err := raiseLedger(t, path, 47, nil); err != nil {
		t.Fatalf("다시 46→47: %v", err)
	}
	for col, nn := range actorNotNull(t, s) {
		if !nn {
			t.Errorf("다시 올린 원장의 %s 가 안 잠겼다", col)
		}
	}
}

// 판 47 을 전환 단계(표지 transition)로 지난 원장은 귀속도 잠금도 안 된 채 최신 판에 닿는다. 그 뒤 accounts 로 옮기면(표지) 늦은 잠금
// (LockActorColumns)이 증분 047 과 같은 귀속 · 잠금을 한다: 빈 칸은 소유자에게(기기 이름 hostname, 판단 via 는 020 규칙), 계정이 있던
// 행은 그대로, 여섯 칸 NOT NULL. 두 번째는 아무것도 안 한다(Already, 칸 값 그대로).
func TestLockActorColumnsLocksALedgerRaisedAfter47(t *testing.T) {
	ctx := context.Background()
	path, s := ledgerAtVersion(t, 46)
	lockSeed(t, s, lockOwnerRow, authMarker(`{"mode":"transition"}`))
	if err := raiseLedger(t, path, SchemaVersion, nil); err != nil {
		t.Fatalf("46→%d: %v", SchemaVersion, err)
	}
	for col, nn := range actorNotNull(t, s) {
		if nn {
			t.Fatalf("전환 단계로 지난 47 이 %s 를 잠갔다 - 이 시험의 전제가 틀렸다", col)
		}
	}
	before := snapshotActors(t, s)
	var dumps []int // 귀속 전 덤프를 뜬 판
	backup := func(_ context.Context, _ *migrateSession, from int) (string, error) {
		dumps = append(dumps, from)
		return "시험 덤프", nil
	}
	rep, err := s.lockActorColumns(ctx, backup)
	if err != nil || rep.Locked || rep.Already || rep.Raised() || len(dumps) != 0 {
		t.Fatalf("transition 표지에서 늦은 잠금이 %+v · %v 다(기대: 안 잠금)", rep, err)
	}
	if after := snapshotActors(t, s); !slices.EqualFunc(after, before, slices.Equal[[]string]) {
		t.Fatalf("transition 원장의 칸이 바뀌었다: %v → %v", before, after)
	}

	if _, err := s.db.ExecContext(ctx, authMarker(`{"mode":"accounts"}`)); err != nil {
		t.Fatal(err)
	}
	pending, err := readAttribution(ctx, s.db)
	if err != nil || pending.Unattributed() == 0 {
		t.Fatalf("빈 칸이 %d 다(%v) - 이 시험의 씨앗이 틀렸다", pending.Unattributed(), err)
	}
	// 귀속 전 덤프가 서면 아무것도 안 바꾼다.
	if _, err := s.lockActorColumns(ctx, func(context.Context, *migrateSession, int) (string, error) {
		return "", errors.New("덤프 자리 없음")
	}); err == nil || !strings.Contains(err.Error(), "귀속 전 덤프") {
		t.Fatalf("덤프가 섰는데 늦은 잠금이 %v 다", err)
	}
	if after := snapshotActors(t, s); !slices.EqualFunc(after, before, slices.Equal[[]string]) {
		t.Fatalf("덤프가 섰는데 칸이 바뀌었다: %v → %v", before, after)
	}
	rep, err = s.lockActorColumns(ctx, backup)
	if err != nil || !rep.Locked || rep.Already || rep.Owner != OwnerAccountID || rep.Filled != pending.Unattributed() ||
		rep.Dump != "시험 덤프" || !slices.Equal(dumps, []int{SchemaVersion}) {
		t.Fatalf("늦은 잠금이 %+v · %v · 덤프 %v 다(기대: 판 %d 덤프 뒤 잠금, 소유자 %s, 채움 %d)", rep, err, dumps, SchemaVersion,
			OwnerAccountID, pending.Unattributed())
	}
	want := [][]string{
		{"m0/owner/host-0", "mk/kim/kim-mac"},
		{"s0/owner", "sk/kim"},
		{"i0/owner", "ik/kim"},
		{"j0c/owner/cli", "j0s/owner/session", "j0w/owner/web", "jk/kim/session"},
		{"1/owner", "2/kim"},
	}
	if got := snapshotActors(t, s); !slices.EqualFunc(got, want, slices.Equal[[]string]) {
		t.Errorf("늦은 귀속 뒤 칸이 %v 다(기대 %v)", got, want)
	}
	for col, nn := range actorNotNull(t, s) {
		if !nn {
			t.Errorf("%s 가 NOT NULL 로 안 잠겼다", col)
		}
	}
	if _, err := s.db.ExecContext(ctx, `UPDATE judgment SET body = 'x' WHERE id = 'j0c'`); err == nil || !strings.Contains(err.Error(), "추가 전용") {
		t.Errorf("늦은 귀속 뒤 추가 전용 트리거가 안 문다: %v", err)
	}

	// 이미 잠긴 원장은 실행기 잠금 없이 읽어 끝낸다 - 다른 실행기가 잠금을 쥐고 있어도 기다리지 않고 「이미 잠겼다」다.
	held, err := s.openMigrateSession(ctx)
	if err != nil {
		t.Fatal(err)
	}
	rep, err = s.lockActorColumns(ctx, backup)
	held.release()
	if err != nil || !rep.Already || !rep.Locked || rep.Filled != 0 || len(dumps) != 1 {
		t.Fatalf("두 번째 늦은 잠금이 %+v · %v 다(기대: 잠금 없이 이미 잠김, 덤프 없음)", rep, err)
	}
	if got := snapshotActors(t, s); !slices.EqualFunc(got, want, slices.Equal[[]string]) {
		t.Errorf("두 번째 늦은 잠금이 칸을 바꿨다: %v", got)
	}
}

// 판 47 아래 원장에는 늦은 잠금을 돌지 않는다(그 판의 서버는 칸이 비는 쓰기를 한다) - 표지가 accounts 여도 거절하고 아무것도 안 바꾼다.
// 47 이상이어도 이 바이너리의 판이 아니면 거절한다(귀속 SQL 이 그 판의 규칙이 아닐 수 있다). 거절은 덤프보다 먼저다.
func TestLockActorColumnsRefusesBelow47(t *testing.T) {
	noDump := func(context.Context, *migrateSession, int) (string, error) {
		t.Fatal("거절할 원장에서 덤프를 떴다")
		return "", nil
	}
	if SchemaVersion > pg.ActorLockVersion {
		_, s := ledgerAtVersion(t, pg.ActorLockVersion)
		lockSeed(t, s, lockOwnerRow, authMarker(`{"mode":"accounts"}`))
		if _, err := s.lockActorColumns(context.Background(), noDump); err == nil || !strings.Contains(err.Error(), fmt.Sprintf("%d판인데", pg.ActorLockVersion)) {
			t.Fatalf("판 %d 원장(바이너리 %d)의 늦은 잠금이 거절되지 않았다: %v", pg.ActorLockVersion, SchemaVersion, err)
		}
	}
	_, s := ledgerAtVersion(t, 46)
	lockSeed(t, s, lockOwnerRow, authMarker(`{"mode":"accounts"}`))
	before := snapshotActors(t, s)
	if _, err := s.lockActorColumns(context.Background(), noDump); err == nil || !strings.Contains(err.Error(), "46판") {
		t.Fatalf("판 46 원장의 늦은 잠금이 거절되지 않았다: %v", err)
	}
	if after := snapshotActors(t, s); !slices.EqualFunc(after, before, slices.Equal[[]string]) {
		t.Fatalf("판 46 원장의 칸이 바뀌었다: %v → %v", before, after)
	}
	for col, nn := range actorNotNull(t, s) {
		if nn {
			t.Errorf("판 46 원장의 %s 가 잠겼다", col)
		}
	}
}
