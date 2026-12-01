package pg_test

// 기준선(과 그 위 증분)이 막아야 할 쓰기를 문장으로 민다 - 받을 쓰기는 받고, 막을 쓰기는 그 축(유니크 · FK · CHECK · 추가 전용 ·
// NOT NULL)으로 막는다. CHECK 는 수만으로는 내용이 바뀐 것을 못 잡으므로 CHECK 마다 허용 값 **전부**와 경계 양쪽을 민다(값 하나를
// 빠뜨린 증분이 여기서 빨개진다).
//
// ★ SQLite 원장과 나란히 돌던 시험(두 엔진이 같은 문장을 같은 축으로 거절하는가)에서 SQLite 쪽만 걷어 낸 것이다 - SQLite 실행 경로가
// 빠진 뒤로는 이 문장들이 기준선의 정본 단정이다.

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"slices"
	"testing"

	"github.com/jackc/pgx/v5/pgconn"
)

// 결과의 축. pgKind 가 오류를 이 말로 접는다.
const (
	okay       = ""
	unique     = "유니크"
	foreignKey = "FK"
	check      = "CHECK"
	appendOnly = "추가 전용"
	notNull    = "NOT NULL"
)

func pgKind(err error) string {
	if err == nil {
		return okay
	}
	var pe *pgconn.PgError
	if errors.As(err, &pe) {
		switch pe.Code {
		case "23505":
			return unique
		case "23503":
			return foreignKey
		case "23514":
			return check
		case "23000":
			return appendOnly
		case "23502":
			return notNull
		}
	}
	return "모르는 오류: " + err.Error()
}

// step 은 문장 하나와 기대다. count 가 있으면 그 질의의 수가 n 이어야 한다.
type step struct {
	sql   string
	want  string
	count string
	n     int
}

// each 는 tmpl 의 %[1]s 자리에 vals 를 하나씩 넣은 걸음들이다. 모두 want 로 끝나야 한다.
func each(want, tmpl string, vals ...string) []step {
	var out []step
	for _, v := range vals {
		out = append(out, step{sql: fmt.Sprintf(tmpl, v), want: want})
	}
	return out
}

func pass(q string) step           { return step{sql: q, want: okay} }
func reject(kind, q string) step   { return step{sql: q, want: kind} }
func counted(q string, n int) step { return step{count: q, n: n} }

// run 은 steps 를 차례로 돌려 기대와 다른 걸음을 모두 적는다.
func run(t *testing.T, db *sql.DB, steps []step) {
	t.Helper()
	for i, s := range steps {
		if s.count != "" {
			if got := count(t, db, s.count); got != s.n {
				t.Errorf("%d번 %s = %d, 기대 %d", i, s.count, got, s.n)
			}
			continue
		}
		_, err := db.ExecContext(context.Background(), s.sql)
		if got := pgKind(err); got != s.want {
			t.Errorf("%d번 %s\n  결과 %q, 기대 %q", i, s.sql, got, s.want)
		}
	}
}

// TestBaselineRefusesTheWritesItMust 는 기준선과 그 위 증분이 받을 쓰기는 받고 막을 쓰기는 그 축(성공 · 유니크 · FK · CHECK ·
// 추가 전용 · NOT NULL)으로 막는지 문장으로 민다. 부분 유니크 인덱스가 막는 이중 보유 · 이중 줄 서기가 핵심이다.
func TestBaselineRefusesTheWritesItMust(t *testing.T) {
	for _, sc := range []struct {
		name  string
		steps []step
	}{
		// 실제 선점 문장(upsert)으로 잰다. 살아 있는 남의 선점을 덮는 upsert 의 거절은 TestClaimUpsertCannotTakeALiveClaim 이다.
		{"선점은 항목마다 한 행(ClaimItem 의 upsert)", []step{
			pass(claimUpsert("i1", "s1")),
			pass(claimUpsert("i1", "s1")),
			reject(unique, "INSERT INTO claim(project, item_id, session_id, at) VALUES ('p', 'i1', 's2', "+at+")"),
			pass(forceRelease),
			pass(claimUpsert("i1", "s2")),
			pass(claimUpsert("i2", "s1")),
			counted("SELECT count(*) FROM claim WHERE item_id = 'i1'", 1),
			counted("SELECT count(*) FROM claim WHERE item_id = 'i1' AND session_id = 's2' AND released_at IS NULL", 1),
		}},
		{"살아 있는 보유는 자원마다 하나(resource_one_holder)", []step{
			pass("INSERT INTO resource_hold(project, resource, session_id, acquired_at) VALUES ('p', 'landing', 's1', " + at + ")"),
			reject(unique, "INSERT INTO resource_hold(project, resource, session_id, acquired_at) VALUES ('p', 'landing', 's2', "+at+")"),
			reject(unique, "INSERT INTO resource_hold(project, resource, job_id, acquired_at) VALUES ('p', 'landing', 'jb', "+at+")"),
			pass("INSERT INTO resource_hold(project, resource, session_id, acquired_at) VALUES ('p', 'x', 's2', " + at + ")"),
			pass("INSERT INTO resource_hold(project, resource, session_id, acquired_at) VALUES ('p2', 'landing', 's2', " + at + ")"),
			pass("UPDATE resource_hold SET released_at = " + at + " WHERE project = 'p' AND resource = 'landing'"),
			pass("INSERT INTO resource_hold(project, resource, session_id, acquired_at) VALUES ('p', 'landing', 's2', " + at + ")"),
			reject(unique, "INSERT INTO resource_hold(project, resource, session_id, acquired_at) VALUES ('p', 'landing', 's1', "+at+")"),
			counted("SELECT count(*) FROM resource_hold WHERE project = 'p' AND resource = 'landing' AND released_at IS NULL", 1),
		}},
		{"세션은 살아 있는 줄 행 하나(landing_queue_one_live_per_session)", []step{
			pass("INSERT INTO landing_queue(project, session_id, enqueued_at) VALUES ('p', 's1', " + at + ")"),
			reject(unique, "INSERT INTO landing_queue(project, session_id, enqueued_at) VALUES ('p', 's1', "+at+")"),
			pass("INSERT INTO landing_queue(project, session_id, enqueued_at) VALUES ('p', 's2', " + at + ")"),
			pass("UPDATE landing_queue SET left_at = " + at + ", left_kind = 'ok' WHERE session_id = 's1'"),
			pass("INSERT INTO landing_queue(project, session_id, enqueued_at) VALUES ('p', 's1', " + at + ")"),
			counted("SELECT count(*) FROM landing_queue WHERE session_id = 's1' AND left_at IS NULL", 1),
		}},
		{"그 밖의 유니크(세션 3중키 · 받는 곳 소켓)", []step{
			reject(unique, "INSERT INTO session(id, project, machine_id, worktree, cc_session_id, opened_at) VALUES ('s3', 'p', 'm', '/w1', 'c1', "+at+")"),
			pass("INSERT INTO session_inbox(session_id, machine_id, socket, mode, seen_at) VALUES ('s1', 'm', '/sock', '', " + at + ")"),
			reject(unique, "INSERT INTO session_inbox(session_id, machine_id, socket, mode, seen_at) VALUES ('s2', 'm', '/sock', '', "+at+")"),
		}},
		{"셋 · 둘 중 정확히 하나(num_nonnulls)", []step{
			pass("INSERT INTO item_after(project, item_id, dep_item) VALUES ('p', 'i1', 'i2')"),
			pass("INSERT INTO item_after(project, item_id, dep_job) VALUES ('p', 'i1', 'jb')"),
			reject(check, "INSERT INTO item_after(project, item_id) VALUES ('p', 'i1')"),
			reject(check, "INSERT INTO item_after(project, item_id, dep_item, dep_sha) VALUES ('p', 'i1', 'i2', 'abc')"),
			reject(check, "INSERT INTO item_after(project, item_id, dep_item, dep_job, dep_sha) VALUES ('p', 'i1', 'i2', 'jb', 'abc')"),
			pass("INSERT INTO resource_hold(project, resource, job_id, acquired_at) VALUES ('p', 'r1', 'jb', " + at + ")"),
			reject(check, "INSERT INTO resource_hold(project, resource, acquired_at) VALUES ('p', 'r2', "+at+")"),
			reject(check, "INSERT INTO resource_hold(project, resource, session_id, job_id, acquired_at) VALUES ('p', 'r3', 's1', 'jb', "+at+")"),
		}},
		{"줄 행이 빠지는 법(landing_queue CHECK 셋 · 줄 행의 자원)", slices.Concat(
			[]step{
				reject(check, "INSERT INTO landing_queue(project, session_id, enqueued_at, left_at) VALUES ('p', 's1', "+at+", "+at+")"),
				reject(check, "INSERT INTO landing_queue(project, session_id, enqueued_at, left_kind) VALUES ('p', 's1', "+at+", 'ok')"),
				reject(check, "INSERT INTO landing_queue(project, session_id, enqueued_at, left_at, left_kind, left_detail) VALUES ('p', 's1', "+at+", "+at+", 'bogus', 'd')"),
			},
			// ok · finish 는 사유가 없어도 되고, 나머지 셋은 빈 사유도 안 된다.
			each(okay, "INSERT INTO landing_queue(project, session_id, enqueued_at, left_at, left_kind) VALUES ('p', 's1', "+at+", "+at+", '%[1]s')", "ok", "finish"),
			each(check, "INSERT INTO landing_queue(project, session_id, enqueued_at, left_at, left_kind) VALUES ('p', 's1', "+at+", "+at+", '%[1]s')", "fail", "leave", "force"),
			each(check, "INSERT INTO landing_queue(project, session_id, enqueued_at, left_at, left_kind, left_detail) VALUES ('p', 's1', "+at+", "+at+", '%[1]s', '')", "fail", "leave", "force"),
			each(okay, "INSERT INTO landing_queue(project, session_id, enqueued_at, left_at, left_kind, left_detail) VALUES ('p', 's1', "+at+", "+at+", '%[1]s', 'd')", "fail", "leave", "force"),
			[]step{
				reject(check, "INSERT INTO landing_queue_resource(row_id, resource) VALUES ((SELECT max(id) FROM landing_queue), '')"),
				pass("INSERT INTO landing_queue_resource(row_id, resource) VALUES ((SELECT max(id) FROM landing_queue), 'landing')"),
			},
		)},
		// CHECK 하나마다 경계 양쪽을 민다: 목록 CHECK 는 허용 값 **전부**가 지나고 목록 밖 하나가 걸린다(값 하나를
		// 빠뜨린 옮김이 여기서 빨개진다). 「빈 값 금지」는 NULL · '' 가 걸리고 값이 지난다. 범위는 양 끝을 민다.
		{"CHECK 의 경계", slices.Concat(
			each(okay, "UPDATE session SET state = '%[1]s' WHERE id = 's2'", "active", "paused", "done"),
			[]step{
				reject(check, "UPDATE session SET state = 'gone' WHERE id = 's2'"),
				reject(check, "UPDATE session SET state = 'blocked' WHERE id = 's1'"),
				reject(check, "UPDATE session SET state = 'blocked', blocked_why = '' WHERE id = 's1'"),
				pass("UPDATE session SET state = 'blocked', blocked_why = 'w' WHERE id = 's1'"),
			},
			each(okay, "INSERT INTO signal(session_id, kind, at) VALUES ('s1', '%[1]s', "+at+")", "prompt", "tool", "mcp", "commit", "push"),
			each(check, "INSERT INTO signal(session_id, kind, at) VALUES ('s2', '%[1]s', "+at+")", "bogus"),
			each(okay, "INSERT INTO footprint(session_id, path, origin, first_at, last_at) VALUES ('s1', 'a', '%[1]s', "+at+", "+at+")", "observed", "declared", "claimed"),
			each(check, "INSERT INTO footprint(session_id, path, origin, first_at, last_at) VALUES ('s1', 'a', '%[1]s', "+at+", "+at+")", "bogus"),
			each(okay, "UPDATE item SET state = '%[1]s' WHERE id = 'i2'", "open", "claimed", "done"),
			[]step{
				reject(check, "UPDATE item SET state = 'gone' WHERE id = 'i2'"),
				reject(check, "UPDATE item SET state = 'dropped' WHERE id = 'i1'"),
				reject(check, "UPDATE item SET state = 'dropped', close_reason = '' WHERE id = 'i1'"),
				pass("UPDATE item SET state = 'dropped', close_reason = 'r' WHERE id = 'i1'"),
			},
			each(okay, "INSERT INTO judgment(id, at, kind, body) VALUES ('j-%[1]s', "+at+", '%[1]s', 'b')",
				"handoff", "decision", "blocked", "ask", "now", "rejected", "not-done", "verified", "draft"),
			[]step{
				reject(check, "INSERT INTO judgment(id, at, kind, body) VALUES ('j2', "+at+", 'bogus', 'b')"),
				reject(check, "INSERT INTO judgment(id, at, kind, body) VALUES ('j3', "+at+", 'decision', '')"),
			},
			each(okay, "INSERT INTO judgment_link(judgment_id, target_kind, target_id) VALUES ('j1', '%[1]s', 'x')", "item", "job", "commit", "session"),
			each(check, "INSERT INTO judgment_link(judgment_id, target_kind, target_id) VALUES ('j1', '%[1]s', 'x')", "bogus"),
			[]step{
				pass("INSERT INTO snapshot(project, key, value, method, computed_at) VALUES ('p', 'k1', 'v', 'command', " + at + ")"),
				pass("INSERT INTO snapshot(project, key, value, method, evidence, computed_at) VALUES ('p', 'k2', 'v', 'manual', 'e', " + at + ")"),
				reject(check, "INSERT INTO snapshot(project, key, value, method, computed_at) VALUES ('p', 'k3', 'v', 'manual', "+at+")"),
				reject(check, "INSERT INTO snapshot(project, key, value, method, evidence, computed_at) VALUES ('p', 'k3', 'v', 'manual', '', "+at+")"),
				reject(check, "INSERT INTO snapshot(project, key, value, method, computed_at) VALUES ('p', 'k3', 'v', 'bogus', "+at+")"),
			},
			each(okay, "INSERT INTO job(id, project, kind, queued_at) VALUES ('k-%[1]s', 'p', '%[1]s', "+at+")", "land", "exec"),
			each(check, "INSERT INTO job(id, project, kind, queued_at) VALUES ('k-%[1]s', 'p', '%[1]s', "+at+")", "bogus"),
			each(okay, "INSERT INTO job(id, project, kind, state, queued_at) VALUES ('s-%[1]s', 'p', 'land', '%[1]s', "+at+")",
				"queued", "running", "ok", "fail", "stalled", "bypassed"),
			each(check, "INSERT INTO job(id, project, kind, state, queued_at) VALUES ('s-%[1]s', 'p', 'land', '%[1]s', "+at+")", "bogus"),
			each(okay, "INSERT INTO job(id, project, kind, fail_kind, queued_at) VALUES ('f-%[1]s', 'p', 'land', '%[1]s', "+at+")",
				"conflict", "verify", "seed", "raced", "infra", "timeout", "admission", "push"),
			each(check, "INSERT INTO job(id, project, kind, fail_kind, queued_at) VALUES ('f-%[1]s', 'p', 'land', '%[1]s', "+at+")", "bogus"),
			each(okay, "INSERT INTO idempotency(key, fingerprint, status, ctype, body, at) VALUES ('k%[1]s', 'f', %[1]s, 'c', 'x', "+at+")", "100", "200", "499"),
			each(check, "INSERT INTO idempotency(key, fingerprint, status, ctype, body, at) VALUES ('k%[1]s', 'f', %[1]s, 'c', 'x', "+at+")", "99", "500", "503"),
			[]step{
				reject(check, "INSERT INTO item_revision(project, item_id, rev, at, title, body, paths, reason) VALUES ('p', 'i1', 2, "+at+", 't', 'b', '[]', '')"),
				pass("INSERT INTO item_revision(project, item_id, rev, at, title, body, paths, reason) VALUES ('p', 'i1', 2, " + at + ", 't', 'b', '[]', 'r')"),
				reject(check, "INSERT INTO session_inbox(session_id, machine_id, socket, mode, seen_at) VALUES ('s1', 'm', '', '', "+at+")"),
				pass("INSERT INTO session_inbox(session_id, machine_id, socket, mode, seen_at) VALUES ('s1', 'm', 's', '', " + at + ")"),
			},
		)},
		// 키에 길이 제한이 없다. PG 는 키의 지문을 기본키로 두어 B-tree 항목 상한을 비켜 간다.
		{"snapshot 의 긴 키", []step{
			pass("INSERT INTO snapshot(project, key, value, method, computed_at) VALUES ('p', '" + longKey + "', 'v', 'command', " + at + ")"),
			reject(unique, "INSERT INTO snapshot(project, key, value, method, computed_at) VALUES ('p', '"+longKey+"', 'v', 'command', "+at+")"),
			pass("INSERT INTO snapshot(project, key, value, method, computed_at) VALUES ('p', '" + longKey + "x', 'v', 'command', " + at + ")"),
			pass("INSERT INTO snapshot(project, key, value, method, computed_at) VALUES ('p2', '" + longKey + "', 'v', 'command', " + at + ")"),
			counted("SELECT count(*) FROM snapshot", 3),
		}},
		{"추가 전용", []step{
			reject(appendOnly, "UPDATE judgment SET body = 'x'"),
			reject(appendOnly, "DELETE FROM judgment"),
			reject(appendOnly, "UPDATE event SET kind = 'x'"),
			reject(appendOnly, "DELETE FROM event"),
			reject(appendOnly, "UPDATE item_revision SET title = 'x'"),
			reject(appendOnly, "DELETE FROM item_revision"),
			// project 는 좌표라 트리거를 지나고, 옮긴 곳에 항목이 없어 FK 에 걸린다(증분 017).
			reject(foreignKey, "UPDATE item_revision SET project = 'p2'"),
			// 행위자 칸도 내용이다(증분 020): 판단은 칸을 가리지 않고, 개정은 갱신 금지 칸에 author 가 들었다.
			reject(appendOnly, "UPDATE judgment SET author = NULL"),
			reject(appendOnly, "UPDATE judgment SET via = 'cli'"),
			reject(appendOnly, "UPDATE item_revision SET author = NULL"),
			counted("SELECT count(*) FROM judgment", 1),
			counted("SELECT count(*) FROM event", 1),
			counted("SELECT count(*) FROM item_revision", 1),
		}},
		{"계정 · 초대 · 기기 코드 · 기기 토큰(증분 020)", slices.Concat(
			[]step{
				pass("INSERT INTO account(id, login, display_name, role, created_at) VALUES ('a1', 'alice', '앨리스', 'admin', " + at + ")"),
				reject(unique, "INSERT INTO account(id, login, display_name, role, created_at) VALUES ('a2', 'alice', 'b', 'member', "+at+")"),
				reject(check, "INSERT INTO account(id, login, display_name, role, created_at) VALUES ('a2', '', 'b', 'member', "+at+")"),
				reject(notNull, "INSERT INTO account(id, display_name, role, created_at) VALUES ('a2', 'b', 'member', "+at+")"),
				pass("INSERT INTO account(id, login, display_name, role, created_at) VALUES ('a2', 'bob', 'b', 'member', " + at + ")"),
				reject(foreignKey, "INSERT INTO web_session(id_hash, account_id, created_at, expires_at, last_seen_at) VALUES ('w1', 'nope', "+at+", "+at+", "+at+")"),
				pass("INSERT INTO web_session(id_hash, account_id, created_at, expires_at, last_seen_at) VALUES ('w1', 'a1', " + at + ", " + at + ", " + at + ")"),
			},
			each(check, "INSERT INTO account(id, login, display_name, role, created_at) VALUES ('a9', 'x', 'x', '%[1]s', "+at+")", "owner", "Admin", ""),
			[]step{
				pass("INSERT INTO invite(id, token_hash, created_by, role, created_at, expires_at) VALUES ('v1', 'th1', 'a1', 'member', " + at + ", " + at + ")"),
				reject(unique, "INSERT INTO invite(id, token_hash, created_by, role, created_at, expires_at) VALUES ('v2', 'th1', 'a1', 'member', "+at+", "+at+")"),
				reject(check, "INSERT INTO invite(id, token_hash, created_by, role, created_at, expires_at) VALUES ('v2', 'th2', 'a1', 'owner', "+at+", "+at+")"),
				reject(foreignKey, "INSERT INTO invite(id, token_hash, created_by, role, created_at, expires_at) VALUES ('v2', 'th2', 'nope', 'member', "+at+", "+at+")"),
				// 쓴 때와 쓴 계정은 함께 있거나 함께 없다. 쓴 초대는 철회하지 않는다.
				reject(check, "UPDATE invite SET used_at = "+at+" WHERE id = 'v1'"),
				reject(check, "UPDATE invite SET used_by = 'a2' WHERE id = 'v1'"),
				pass("UPDATE invite SET used_at = " + at + ", used_by = 'a2' WHERE id = 'v1'"),
				reject(check, "UPDATE invite SET revoked_at = "+at+" WHERE id = 'v1'"),
				pass("INSERT INTO invite(id, token_hash, created_by, role, created_at, expires_at, revoked_at) VALUES ('v2', 'th2', 'a1', 'admin', " + at + ", " + at + ", " + at + ")"),

				pass("INSERT INTO device_code(code_hash, user_code, requested_name, requested_ip, requested_at, expires_at) VALUES ('d1', 'ABCD-EFGH', 'h', '192.0.2.1', " + at + ", " + at + ")"),
				reject(unique, "INSERT INTO device_code(code_hash, user_code, requested_name, requested_ip, requested_at, expires_at) VALUES ('d2', 'ABCD-EFGH', 'h', '192.0.2.1', "+at+", "+at+")"),
				// 승인한 계정과 승인한 때는 함께 있거나 함께 없다. 낸 기기는 승인 뒤에만 있다.
				reject(check, "UPDATE device_code SET approved_by = 'a1' WHERE code_hash = 'd1'"),
				reject(check, "UPDATE device_code SET approved_at = "+at+" WHERE code_hash = 'd1'"),
				reject(check, "UPDATE device_code SET issued_machine = 'm' WHERE code_hash = 'd1'"),
				reject(foreignKey, "UPDATE device_code SET invite_id = 'nope' WHERE code_hash = 'd1'"),
				pass("UPDATE device_code SET approved_by = 'a1', approved_at = " + at + ", issued_machine = 'm', invite_id = 'v1' WHERE code_hash = 'd1'"),
				// machine_hint 는 FK 가 없다 - 클라이언트가 보낸 옛 id 라 없는 기기를 가리킬 수 있다.
				pass("INSERT INTO device_code(code_hash, user_code, machine_hint, requested_name, requested_ip, requested_at, expires_at) VALUES ('d2', 'IJKL-MNOP', 'nope', 'h', '192.0.2.2', " + at + ", " + at + ")"),

				// 토큰 지문은 기기마다 하나이고, 토큰 없는 기기(NULL)는 몇이든 된다.
				pass("UPDATE machine SET account_id = 'a1', token_hash = 'tk1' WHERE id = 'm'"),
				reject(unique, "INSERT INTO machine(id, hostname, first_seen, last_seen, token_hash) VALUES ('m2', 'h', "+at+", "+at+", 'tk1')"),
				pass("INSERT INTO machine(id, hostname, first_seen, last_seen) VALUES ('m2', 'h', " + at + ", " + at + ")"),
				pass("INSERT INTO machine(id, hostname, first_seen, last_seen) VALUES ('m3', 'h', " + at + ", " + at + ")"),
				reject(foreignKey, "UPDATE machine SET revoked_by = 'nope' WHERE id = 'm2'"),
				reject(foreignKey, "UPDATE session SET account_id = 'nope' WHERE id = 's1'"),
				reject(foreignKey, "UPDATE item SET created_session = 'nope' WHERE id = 'i1'"),
				pass("UPDATE item SET created_by = 'a1', created_session = 's1' WHERE id = 'i1'"),
				// 계정을 가리키는 행이 있으면 계정을 못 지운다(CASCADE 가 없다).
				reject(foreignKey, "DELETE FROM account WHERE id = 'a1'"),
			},
			each(okay, "INSERT INTO judgment(id, at, kind, body, author, via) VALUES ('jv%[1]s', "+at+", 'decision', 'b', 'a1', '%[1]s')", "session", "web", "cli"),
			each(check, "INSERT INTO judgment(id, at, kind, body, via) VALUES ('jx', "+at+", 'decision', 'b', '%[1]s')", "mail", "Web", ""),
			[]step{
				reject(foreignKey, "INSERT INTO judgment(id, at, kind, body, author) VALUES ('jy', "+at+", 'decision', 'b', 'nope')"),
				counted("SELECT count(*) FROM account", 2),
				counted("SELECT count(*) FROM judgment WHERE author = 'a1'", 3),
			},
		)},
		{"암호 재설정 링크(증분 021)", []step{
			pass("INSERT INTO account(id, login, display_name, role, created_at) VALUES ('a1', 'alice', '앨리스', 'admin', " + at + ")"),
			pass("INSERT INTO account(id, login, display_name, role, created_at) VALUES ('a2', 'bob', 'b', 'member', " + at + ")"),
			pass("INSERT INTO password_reset(token_hash, account_id, created_by, created_at, expires_at) VALUES ('r1', 'a2', 'a1', " + at + ", " + at + ")"),
			reject(unique, "INSERT INTO password_reset(token_hash, account_id, created_by, created_at, expires_at) VALUES ('r1', 'a1', 'a1', "+at+", "+at+")"),
			reject(foreignKey, "INSERT INTO password_reset(token_hash, account_id, created_by, created_at, expires_at) VALUES ('r2', 'nope', 'a1', "+at+", "+at+")"),
			reject(foreignKey, "INSERT INTO password_reset(token_hash, account_id, created_by, created_at, expires_at) VALUES ('r2', 'a2', 'nope', "+at+", "+at+")"),
			reject(notNull, "INSERT INTO password_reset(account_id, created_by, created_at, expires_at) VALUES ('a2', 'a1', "+at+", "+at+")"),
			reject(notNull, "INSERT INTO password_reset(token_hash, account_id, created_by, created_at) VALUES ('r2', 'a2', 'a1', "+at+")"),
			// 링크가 가리키는 계정은 못 지운다(CASCADE 가 없다). 쓴 링크는 행을 지운다.
			reject(foreignKey, "DELETE FROM account WHERE id = 'a2'"),
			counted("SELECT count(*) FROM password_reset", 1),
			pass("DELETE FROM password_reset WHERE token_hash = 'r1'"),
			counted("SELECT count(*) FROM password_reset", 0),
		}},
		{"FK 와 함께 지우기", []step{
			reject(foreignKey, "INSERT INTO session(id, project, machine_id, worktree, cc_session_id, opened_at) VALUES ('s3', 'nope', 'm', '/w3', 'c3', "+at+")"),
			reject(foreignKey, "INSERT INTO judgment(id, at, kind, body, supersedes) VALUES ('j2', "+at+", 'decision', 'b', 'nope')"),
			reject(foreignKey, "INSERT INTO landing_queue_resource(row_id, resource) VALUES (999, 'landing')"),
			pass("INSERT INTO signal(session_id, kind, at) VALUES ('s2', 'tool', " + at + ")"),
			pass("INSERT INTO footprint(session_id, path, origin, first_at, last_at) VALUES ('s2', 'a', 'observed', " + at + ", " + at + ")"),
			pass("INSERT INTO session_workspace(session_id, project, path, is_primary) VALUES ('s2', 'p', '/w2', 1)"),
			pass("DELETE FROM session WHERE id = 's2'"),
			counted("SELECT count(*) FROM signal", 0),
			counted("SELECT count(*) FROM footprint", 0),
			counted("SELECT count(*) FROM session_workspace", 0),
			reject(foreignKey, "DELETE FROM session WHERE id = 's1'"), // 판단이 CASCADE 없이 가리킨다
			reject(foreignKey, "DELETE FROM item WHERE id = 'i1'"),    // 개정 이력이 CASCADE 없이 가리킨다
			pass("INSERT INTO item_after(project, item_id, dep_sha) VALUES ('p', 'i2', 'abc')"),
			pass("DELETE FROM item WHERE id = 'i2'"),
			counted("SELECT count(*) FROM item_after", 0),
		}},
		{"NOT NULL", []step{
			reject(notNull, "INSERT INTO project(id, created_at) VALUES ('p3', "+at+")"),
			reject(notNull, "INSERT INTO event(at) VALUES ("+at+")"),
			pass("INSERT INTO event(at, kind) VALUES (" + at + ", 'k')"),
			counted("SELECT count(*) FROM event WHERE payload = '{}'", 2), // 씨앗 한 행 + 방금 한 행
		}},
	} {
		t.Run(sc.name, func(t *testing.T) {
			t.Parallel()
			run(t, openPG(t), sc.steps)
		})
	}
}
