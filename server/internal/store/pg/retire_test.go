package pg_test

// 명시 폐기 규칙(증분 038 - 옛 보드의 받는 곳 표 session_inbox 를 걷는다)의 순수한 몫을 잰다: 꼴 판정(RetiredOf · ShapeOf), 판마다 옮기는
// 표 · 의도적 누락(TablesAt · RetiredAt), 내림이 되살릴 기준선 문장(BaselineDDL). 원장에서 올리고 내리는 시험은 store 의
// session_inbox_retire_test.go 다.

import (
	"slices"
	"strings"
	"testing"

	"github.com/kweiza/flightdeck/internal/store/pg"
)

// 폐기 꼴은 폐기 규칙의 판 · 표 한 쌍(38 · session_inbox)의 `DROP TABLE` 한 문장만이다: 다른 표 · 다른 판 · 문장이 더 붙은 꼴 ·
// IF EXISTS · CASCADE · 한정 이름 · 따옴표 식별자 · 소문자 꼴은 아니다. 주석 · 빈 줄은 건너뛴다. ShapeOf 는 폐기 갈래를 Retired 로만 채우고
// 더하기 갈래와 섞지 않는다.
func TestRetiredOfTakesOnlyTheNamedDrop(t *testing.T) {
	real := stepAt(t, 38)
	if got, ok := pg.RetiredOf(real); !ok || got != "session_inbox" {
		t.Fatalf("증분 038 = %q, %v - session_inbox 폐기여야 한다", got, ok)
	}
	for _, c := range []struct {
		name string
		st   pg.Step
		want bool
	}{
		{"주석 · 빈 줄 뒤 한 문장", pg.Step{To: 38, SQL: "-- 걷는다\n\nDROP TABLE session_inbox;\n"}, true},
		{"세미콜론 없는 한 문장", pg.Step{To: 38, SQL: "DROP TABLE session_inbox"}, true},
		{"다른 표", pg.Step{To: 38, SQL: "DROP TABLE item;"}, false},
		{"다른 판(39)", pg.Step{To: 39, SQL: "DROP TABLE session_inbox;"}, false},
		{"다른 판(37)", pg.Step{To: 37, SQL: "DROP TABLE session_inbox;"}, false},
		{"이관 판 아래", pg.Step{To: pg.ImportVersion, SQL: "DROP TABLE session_inbox;"}, false},
		{"다른 표 DROP 이 더 붙었다", pg.Step{To: 38, SQL: "DROP TABLE session_inbox;\nDROP TABLE item;"}, false},
		{"같은 DROP 이 두 번", pg.Step{To: 38, SQL: "DROP TABLE session_inbox;\nDROP TABLE session_inbox;"}, false},
		{"권한 문장이 더 붙었다", pg.Step{To: 38, SQL: "DROP TABLE session_inbox;\nGRANT SELECT, INSERT, UPDATE, DELETE ON item TO fd_app;"}, false},
		{"앞에 다른 문장", pg.Step{To: 38, SQL: "CREATE INDEX x ON item(id);\nDROP TABLE session_inbox;"}, false},
		{"두 표를 한 문장에", pg.Step{To: 38, SQL: "DROP TABLE session_inbox, item;"}, false},
		{"IF EXISTS", pg.Step{To: 38, SQL: "DROP TABLE IF EXISTS session_inbox;"}, false},
		{"CASCADE", pg.Step{To: 38, SQL: "DROP TABLE session_inbox CASCADE;"}, false},
		{"한정 이름", pg.Step{To: 38, SQL: "DROP TABLE public.session_inbox;"}, false},
		{"따옴표 식별자", pg.Step{To: 38, SQL: `DROP TABLE "session_inbox";`}, false},
		{"소문자 꼴", pg.Step{To: 38, SQL: "drop table session_inbox;"}, false},
		{"빈 증분", pg.Step{To: 38, SQL: "-- 아무것도 안 한다\n"}, false},
	} {
		got, ok := pg.RetiredOf(c.st)
		if ok != c.want || (ok && got != "session_inbox") {
			t.Errorf("%s: RetiredOf = %q, %v(기대 %v)", c.name, got, ok, c.want)
		}
		sh, sok := pg.ShapeOf(c.st)
		if sok != c.want || sh.Retired != got || len(sh.Indexes)+len(sh.Tables)+len(sh.Columns) != 0 {
			t.Errorf("%s: ShapeOf = %+v, %v - 폐기 판정과 같아야 하고 더하기 갈래가 비어야 한다", c.name, sh, sok)
		}
	}
	// 더하기 갈래는 Retired 를 채우지 않는다.
	sh, ok := pg.ShapeOf(stepAt(t, 32))
	if !ok || sh.Retired != "" || len(sh.Tables) != 2 {
		t.Fatalf("증분 032 의 꼴 = %+v, %v - 새 표 둘만이어야 한다", sh, ok)
	}
}

// 폐기 규칙은 이관 판 위의 판 · 옮기는 표 한 쌍이고, 그 판의 지금 증분이 그 표의 폐기 꼴이다. 거꾸로 이관 판 위에서 폐기 꼴인 증분은
// 모두 규칙에 있다. 판 37 까지의 옮기는 표는 카탈로그(Tables) 그대로이고, 판 38 부터는 session_inbox 하나만 빠진다(FK 순서 그대로).
func TestRetirementsAreAboveTheImportAndNamedInTheSteps(t *testing.T) {
	top := pg.Steps[len(pg.Steps)-1].To
	rules := pg.RetiredAt(top)
	if len(rules) != 1 || rules[0] != (pg.Retirement{To: 38, Table: "session_inbox"}) {
		t.Fatalf("폐기 규칙 %+v - 「38 · session_inbox」 한 건이어야 한다", rules)
	}
	var fromSteps []pg.Retirement
	for _, st := range pg.Steps {
		if name, ok := pg.RetiredOf(st); ok {
			fromSteps = append(fromSteps, pg.Retirement{To: st.To, Table: name})
		}
	}
	if !slices.Equal(fromSteps, rules) {
		t.Fatalf("폐기 꼴인 증분 %+v 와 규칙 %+v 가 다르다", fromSteps, rules)
	}
	names := func(ts []pg.Table) []string {
		var out []string
		for _, tb := range ts {
			out = append(out, tb.Name)
		}
		return out
	}
	all := names(pg.Tables())
	for _, r := range rules {
		if r.To <= pg.ImportVersion || !slices.Contains(all, r.Table) {
			t.Errorf("폐기 규칙 %+v 가 이관 판 위의 옮기는 표가 아니다", r)
		}
	}
	for _, v := range []int{pg.ImportVersion, 25, 37} {
		if got := names(pg.TablesAt(v)); !slices.Equal(got, all) || len(pg.RetiredAt(v)) != 0 {
			t.Errorf("TablesAt(%d) = %v, RetiredAt = %v - 판 38 아래는 카탈로그 그대로여야 한다", v, got, pg.RetiredAt(v))
		}
	}
	want := slices.DeleteFunc(slices.Clone(all), func(n string) bool { return n == "session_inbox" })
	for _, v := range []int{38, top, top + 1} {
		if got := names(pg.TablesAt(v)); !slices.Equal(got, want) || len(want) != len(all)-1 {
			t.Errorf("TablesAt(%d) = %v(기대 %v) - session_inbox 하나만 빠져야 한다", v, got, want)
		}
	}
	// 카탈로그 자체는 그대로다 - 판 22..37 대상은 그 표를 계속 옮긴다.
	if !slices.Contains(names(pg.Tables()), "session_inbox") {
		t.Fatal("Tables 에서 session_inbox 가 빠졌다 - 판 22..37 대상의 이관 · 대조가 그 행을 버린다")
	}
	// 판 37 의 모양(Through)은 걷는 증분 앞에서 멈추고, 지금 판의 모양은 시험 원판(Latest)과 같다.
	if drop := stepAt(t, 38).SQL; strings.Contains(pg.Through(37), drop) || !strings.Contains(pg.Through(38), drop) || pg.Through(top) != pg.Latest() {
		t.Fatal("Through 가 판 v 까지의 증분만 싣지 않는다")
	}
}

// 내림이 되살리는 문장은 기준선의 그 표 문장 그대로다(주석을 걷은 것): CREATE TABLE 하나와 그 표의 유일 색인 하나. 이름은 표 · 기본키
// 색인 · 명시 색인이다. 기준선에 다른 표의 REFERENCES · 트리거 같은 문장이 그 표를 가리키면 거짓이다(item) - 빼고 되살리면 기준선과
// 다른 표가 선다. 없는 표도 거짓이다.
func TestBaselineDDLReadsOneTable(t *testing.T) {
	stmts, names, ok := pg.BaselineDDL("session_inbox")
	if !ok || len(stmts) != 2 {
		t.Fatalf("BaselineDDL(session_inbox) = %q, %v", stmts, ok)
	}
	if !strings.HasPrefix(stmts[0], "CREATE TABLE session_inbox (") || !strings.Contains(stmts[0], "REFERENCES session(id) ON DELETE CASCADE") ||
		!strings.Contains(stmts[0], "REFERENCES machine(id)") || !strings.Contains(stmts[0], "CHECK (length(socket) > 0)") {
		t.Errorf("표 문장이 기준선과 다르다: %q", stmts[0])
	}
	if stmts[1] != "CREATE UNIQUE INDEX session_inbox_socket ON session_inbox(machine_id, socket)" {
		t.Errorf("색인 문장 %q", stmts[1])
	}
	for _, s := range stmts {
		if strings.Contains(s, "--") || strings.Contains(s, ";") || !strings.Contains(pg.Baseline, s[:strings.Index(s, "(")]) {
			t.Errorf("주석 · 구분자가 남았거나 기준선에 없는 문장이다: %q", s)
		}
	}
	if want := []string{"session_inbox", "session_inbox_pkey", "session_inbox_socket"}; !slices.Equal(names, want) {
		t.Errorf("이름 %v(기대 %v)", names, want)
	}
	for _, table := range []string{"item", "judgment", "nope"} {
		if s, n, ok := pg.BaselineDDL(table); ok {
			t.Errorf("BaselineDDL(%s) 를 받았다: %q %q", table, s, n)
		}
	}
}
