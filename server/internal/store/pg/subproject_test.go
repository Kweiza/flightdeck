package pg_test

import (
	"database/sql"
	"fmt"
	"sort"
	"strings"
	"testing"

	"github.com/kweiza/flightdeck/internal/store/pg"
)

// subprojectRevisionRow 는 증분 024 · 025 의 개정 표에 들어가는 행 하나다(칸 → SQL 값). 기본은 CHECK 를 모두 지나는 set 행이다.
func subprojectRevisionRow(rev int, over map[string]string) string {
	row := map[string]string{
		"project": "'p'", "rev": fmt.Sprint(rev), "at": at, "op": "'set'", "name": "'board'", "paths_before": "NULL",
		"reason": "'r'", "author": "'a1'", "machine": "'m'", "session_id": "NULL", "via": "'cli'", "base_sha": "NULL",
		"base_top": "NULL", "idem_key": "NULL", "idem_fp": "NULL", "pinned_open": "NULL", "pinned_closed": "NULL",
	}
	for k, v := range over {
		row[k] = v
	}
	cols := make([]string, 0, len(row))
	for k := range row {
		cols = append(cols, k)
	}
	sort.Strings(cols)
	vals := make([]string, len(cols))
	for i, c := range cols {
		vals[i] = row[c]
	}
	return "INSERT INTO project_subproject_revision(" + strings.Join(cols, ", ") + ") VALUES (" + strings.Join(vals, ", ") + ")"
}

// openSubprojectPG 는 seedSQL 위에 계정 하나를 더한 시험 DB 다(개정의 author FK).
func openSubprojectPG(t *testing.T) *sql.DB {
	t.Helper()
	db := openPG(t)
	mustExec(t, db, `INSERT INTO account(id, login, display_name, role, created_at) VALUES ('a1', 'a1', 'a1', 'admin', `+at+`)`)
	return db
}

// 증분 024 의 CHECK 는 위반 행 INSERT 가 **그 제약 이름으로** 거절되는 것으로 하나씩 잰다 - 경우마다 정확히 한 제약만 어긋나게
// 적는다(둘이 어긋나면 어느 쪽이 먼저 걸렸는지가 시험을 가린다). 앱 역할로 넣는다(서버가 쓰는 길).
func TestSubprojectChecksRefuseOneByOne(t *testing.T) {
	db := openSubprojectPG(t)
	app := as(t, db, pg.AppRole)
	ack := map[string]string{"op": "'ack'", "name": "NULL", "base_sha": "'abc'", "base_top": `'["a"]'`}
	with := func(base map[string]string, kv ...string) map[string]string {
		out := map[string]string{}
		for k, v := range base {
			out[k] = v
		}
		for i := 0; i+1 < len(kv); i += 2 {
			out[kv[i]] = kv[i+1]
		}
		return out
	}
	const r = "project_subproject_revision_"
	for _, c := range []struct {
		name       string
		over       map[string]string
		constraint string
	}{
		{"rev 0", with(nil, "rev", "0"), r + "rev_check"},
		{"모르는 op", with(nil, "op", "'mv'"), r + "op_check"},
		{"이름 꼴", with(nil, "name", "'Board'"), r + "name_check"},
		{"빈 사유", with(nil, "reason", "''"), r + "reason_check"},
		{"모르는 via", with(nil, "via", "'api'"), r + "via_check"},
		{"set 인데 이름 없음", with(nil, "name", "NULL"), r + "ack_unnamed"},
		{"ack 인데 이름 있음", with(ack, "name", "'board'"), r + "ack_unnamed"},
		{"ack 인데 앞 값", with(ack, "paths_before", `'["a"]'`), r + "ack_no_before"},
		{"ack 인데 기준 sha 없음", with(ack, "base_sha", "NULL"), r + "ack_has_base"},
		{"ack 인데 기준 top 없음", with(ack, "base_top", "NULL"), r + "ack_has_base"},
		{"rm 인데 앞 값 없음", with(nil, "op", "'rm'"), r + "rm_has_before"},
		{"via=session 인데 세션 없음", with(nil, "via", "'session'"), r + "session_via"},
		{"세션 있는데 via=cli", with(nil, "session_id", "'s1'"), r + "session_via"},
		{"via=web 인데 기기 있음", with(nil, "via", "'web'"), r + "web_no_machine"},
		{"via=cli 인데 기기 없음", with(nil, "machine", "NULL"), r + "web_no_machine"},
		{"멱등 키만", with(nil, "idem_key", "'k'"), r + "idem_pair"},
		{"멱등 지문만", with(nil, "idem_fp", "'f'"), r + "idem_pair"},
		{"열린 고정 셈 음수", with(nil, "op", "'rm'", "paths_before", `'["a"]'`, "pinned_open", "-1", "pinned_closed", "0"), r + "pinned_open"},
		{"닫힌 고정 셈 음수", with(nil, "op", "'rm'", "paths_before", `'["a"]'`, "pinned_open", "0", "pinned_closed", "-1"), r + "pinned_closed"},
	} {
		refused(t, app, subprojectRevisionRow(1, c.over), "23514", c.constraint, "")
	}
	for _, c := range []struct{ name, sql, constraint string }{
		{"정의 이름 꼴", `INSERT INTO project_subproject VALUES ('p', 'a_b', '["a"]', ` + at + `, ` + at + `)`, "project_subproject_name_check"},
		{"정의 이름 41자", `INSERT INTO project_subproject VALUES ('p', '` + strings.Repeat("a", 41) + `', '["a"]', ` + at + `, ` + at + `)`, "project_subproject_name_check"},
		{"빈 범위", `INSERT INTO project_subproject VALUES ('p', 'a', '[]', ` + at + `, ` + at + `)`, "project_subproject_paths_check"},
	} {
		refused(t, app, c.sql, "23514", c.constraint, "")
	}
	if n := count(t, db, "SELECT (SELECT count(*) FROM project_subproject) + (SELECT count(*) FROM project_subproject_revision)"); n != 0 {
		t.Fatalf("거절한 INSERT 뒤에 행이 %d 개다", n)
	}

	// 받는 꼴 넷(set · rm · ack · 세션 · 화면 · 멱등 짝)은 들어간다 - 위 거절이 CHECK 가 «모두 막는» 탓이 아니다.
	for i, over := range []map[string]string{
		nil,
		with(nil, "op", "'rm'", "paths_before", `'["a"]'`),
		ack,
		with(nil, "via", "'session'", "session_id", "'s1'"),
		with(nil, "via", "'web'", "machine", "NULL", "idem_key", "'k'", "idem_fp", "'f'"),
		with(nil, "op", "'rm'", "paths_before", `'["a"]'`, "pinned_open", "0", "pinned_closed", "3"),
	} {
		mustExec(t, app, subprojectRevisionRow(i+1, over))
	}
	refused(t, app, subprojectRevisionRow(9, with(nil, "idem_key", "'k'", "idem_fp", "'g'")), "23505", "project_subproject_revision_idem", "")
	refused(t, app, subprojectRevisionRow(1, nil), "23505", "project_subproject_revision_pkey", "")
}

// 개정 표는 추가 전용이다: 칸마다 UPDATE, DELETE 는 앱 역할에게도 주인에게도 트리거가 23000 으로 막고(제약 자리에 트리거 이름),
// TRUNCATE 는 앱 역할이 권한부터 없고(42501) 주인은 문 트리거가 막는다. 정의 표는 지금값이라 앱 역할이 고치고 지운다(rm).
func TestSubprojectRevisionIsAppendOnly(t *testing.T) {
	db := openSubprojectPG(t)
	mustExec(t, db, subprojectRevisionRow(1, nil))
	mustExec(t, db, `INSERT INTO project_subproject VALUES ('p', 'board', '["board"]', `+at+`, `+at+`)`)
	app, owner := as(t, db, pg.AppRole), as(t, db, pg.OwnerRole)
	cols := strs(t, db, `SELECT column_name FROM information_schema.columns
		WHERE table_schema = 'public' AND table_name = 'project_subproject_revision' ORDER BY ordinal_position`)
	if len(cols) != 17 {
		t.Fatalf("개정 표 칸이 %d 개다(17 이어야 한다 - 024 의 15 와 025 의 고정 셈 둘): %v", len(cols), cols)
	}
	const tb = "project_subproject_revision"
	for _, who := range []*sql.Conn{app, owner} {
		for _, c := range cols {
			refused(t, who, "UPDATE "+tb+" SET "+c[0]+" = "+c[0], "23000", tb+"_no_update",
				"project_subproject_revision 은 추가 전용이다 - 되돌리기는 새 개정으로 남겨라")
		}
		refused(t, who, "DELETE FROM "+tb, "23000", tb+"_no_delete", "project_subproject_revision 은 삭제할 수 없다")
	}
	refused(t, app, "TRUNCATE "+tb, "42501", "", "")
	refused(t, owner, "TRUNCATE "+tb, "23000", tb+"_no_truncate", "project_subproject_revision 은 비울 수 없다 - 추가 전용이다")
	if n := count(t, db, "SELECT count(*) FROM "+tb); n != 1 {
		t.Fatalf("거절 뒤 개정이 %d 행이다(1 이어야 한다)", n)
	}

	mustExec(t, app, `UPDATE project_subproject SET paths = '["ui"]' WHERE project = 'p' AND name = 'board'`)
	mustExec(t, app, `DELETE FROM project_subproject WHERE project = 'p' AND name = 'board'`)
	refused(t, app, "TRUNCATE project_subproject", "42501", "", "")
}

// 증분 025 의 항목 고정 칸(item.subproject_pin)은 앱 역할이 표 권한 그대로 쓰고 지운다(따로 GRANT 가 없다). 값은 NULL(자동)이거나
// 정의 이름 꼴이다 - 꼴 밖은 그 제약 이름으로 23514. FK 는 없어 정의가 없는 이름도 들어간다(정의가 지워져도 고정은 남는다).
func TestItemSubprojectPinIsANameOrNull(t *testing.T) {
	db := openPG(t)
	app := as(t, db, pg.AppRole)
	if n := count(t, db, `SELECT count(*) FROM item WHERE subproject_pin IS NOT NULL`); n != 0 {
		t.Fatalf("증분 025 가 기존 항목에 고정을 채웠다(%d행) - NULL 이 자동이다", n)
	}
	for _, bad := range []string{"'Board'", "'a_b'", "''", "'-a'", "'" + strings.Repeat("a", 41) + "'"} {
		refused(t, app, "UPDATE item SET subproject_pin = "+bad+" WHERE id = 'i1'", "23514", "item_subproject_pin_name", "")
	}
	mustExec(t, app, `UPDATE item SET subproject_pin = 'no-such-def' WHERE id = 'i1'`)
	mustExec(t, app, `UPDATE item SET subproject_pin = '`+strings.Repeat("a", 40)+`' WHERE id = 'i2'`)
	if n := count(t, db, `SELECT count(*) FROM item WHERE subproject_pin IS NOT NULL`); n != 2 {
		t.Fatalf("고정 둘을 썼는데 %d행이다", n)
	}
	mustExec(t, app, `UPDATE item SET subproject_pin = NULL WHERE id = 'i1'`)
	if n := count(t, db, `SELECT count(*) FROM item WHERE project = 'p' AND subproject_pin = 'no-such-def'`); n != 0 {
		t.Fatalf("고정을 풀었는데 %d행이 남았다", n)
	}
}
