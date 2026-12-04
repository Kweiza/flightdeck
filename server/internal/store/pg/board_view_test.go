package pg_test

import (
	"testing"

	"github.com/kweiza/flightdeck/internal/store/pg"
)

// 증분 028(저장된 보기 · 탭 순서)의 제약은 위반 행 INSERT 가 **그 제약 이름으로** 거절되는 것으로 하나씩 잰다(경우마다 한 제약만 어긋나게).
// 앱 역할로 넣는다(서버가 쓰는 길). 보기를 지우면 그 탭 순서가 함께 지워지고(CASCADE), 앱 역할은 TRUNCATE 권한이 없다.
func TestBoardViewChecksRefuseOneByOne(t *testing.T) {
	db := openSubprojectPG(t) // seedSQL(프로젝트 p) + 계정 a1
	mustExec(t, db, `INSERT INTO account(id, login, display_name, role, created_at) VALUES ('a2', 'a2', 'a2', 'member', `+at+`)`)
	app := as(t, db, pg.AppRole)
	view := func(id, owner, name, kind, spec, rev, by string) string {
		return `INSERT INTO board_view(id, project, owner, name, kind, spec, rev, created_by, created_at, updated_by, updated_at) VALUES (` +
			id + `, 'p', ` + owner + `, ` + name + `, ` + kind + `, ` + spec + `, ` + rev + `, ` + by + `, ` + at + `, ` + by + `, ` + at + `)`
	}
	ok := func(id string) string { return view(id, "NULL", "'보기'", "'table'", "'{}'", "1", "'a1'") }
	for _, c := range []struct{ name, sql, code, constraint string }{
		{"id 꼴", view("'view1'", "NULL", "'보기'", "'table'", "'{}'", "1", "'a1'"), "23514", "board_view_id_check"},
		{"id 대문자", view("'vABCDEF0123456789'", "NULL", "'보기'", "'table'", "'{}'", "1", "'a1'"), "23514", "board_view_id_check"},
		{"빈 이름", view("'v0000000000000001'", "NULL", "''", "'table'", "'{}'", "1", "'a1'"), "23514", "board_view_name_check"},
		{"모르는 종류", view("'v0000000000000001'", "NULL", "'보기'", "'board'", "'{}'", "1", "'a1'"), "23514", "board_view_kind_check"},
		{"빈 spec", view("'v0000000000000001'", "NULL", "'보기'", "'table'", "''", "1", "'a1'"), "23514", "board_view_spec_check"},
		{"rev 0", view("'v0000000000000001'", "NULL", "'보기'", "'table'", "'{}'", "0", "'a1'"), "23514", "board_view_rev_check"},
		{"개인 보기의 주인이 만든 사람이 아니다", view("'v0000000000000001'", "'a2'", "'보기'", "'table'", "'{}'", "1", "'a1'"), "23514",
			"board_view_owner_is_creator"},
		{"없는 프로젝트", `INSERT INTO board_view(id, project, owner, name, kind, spec, rev, created_by, created_at, updated_by, updated_at)
			VALUES ('v0000000000000001', 'nope', NULL, '보기', 'table', '{}', 1, 'a1', ` + at + `, 'a1', ` + at + `)`, "23503", "board_view_project_fkey"},
		{"없는 계정", view("'v0000000000000001'", "NULL", "'보기'", "'table'", "'{}'", "1", "'zz'"), "23503", "board_view_created_by_fkey"},
	} {
		refused(t, app, c.sql, c.code, c.constraint, "")
	}
	if n := count(t, db, "SELECT count(*) FROM board_view"); n != 0 {
		t.Fatalf("거절한 INSERT 뒤에 보기가 %d 행이다", n)
	}

	// 받는 꼴(공용 · 개인)은 들어간다 - 위 거절이 제약이 «모두 막는» 탓이 아니다.
	mustExec(t, app, ok("'v0000000000000001'"))
	mustExec(t, app, view("'v0000000000000002'", "'a2'", "'내 것'", "'kanban'", "'{}'", "3", "'a2'"))
	refused(t, app, ok("'v0000000000000001'"), "23505", "board_view_pkey", "")
	pref := func(account, viewID, pos, hidden string) string {
		return `INSERT INTO board_view_pref(account, view_id, position, hidden) VALUES (` + account + `, ` + viewID + `, ` + pos + `, ` + hidden + `)`
	}
	refused(t, app, pref("'a1'", "'v0000000000000001'", "-1", "false"), "23514", "board_view_pref_position_check", "")
	refused(t, app, pref("'a1'", "'v0000000000000009'", "0", "false"), "23503", "board_view_pref_view_id_fkey", "")
	refused(t, app, pref("'a1'", "'v0000000000000001'", "0", "NULL"), "23502", "", "")
	mustExec(t, app, pref("'a1'", "'v0000000000000001'", "0", "false"))
	mustExec(t, app, pref("'a2'", "'v0000000000000001'", "1", "true"))
	mustExec(t, app, pref("'a2'", "'v0000000000000002'", "0", "false"))
	refused(t, app, pref("'a1'", "'v0000000000000001'", "2", "true"), "23505", "board_view_pref_pkey", "")

	// 보기를 지우면 그 탭 순서가 함께 간다(다른 보기의 것은 남는다). 앱 역할은 비우기(TRUNCATE)를 못 한다.
	mustExec(t, app, `DELETE FROM board_view WHERE id = 'v0000000000000001'`)
	if n := count(t, db, "SELECT count(*) FROM board_view_pref"); n != 1 {
		t.Fatalf("보기를 지운 뒤 탭 순서가 %d 행이다(1 이어야 한다 - 남은 보기의 것)", n)
	}
	refused(t, app, "TRUNCATE board_view_pref", "42501", "", "")
	refused(t, app, "TRUNCATE board_view CASCADE", "42501", "", "")
}
