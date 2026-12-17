package pg_test

// 이관 카탈로그(pg.Tables)와 대조 규칙(verify.go)의 순수한 몫을 잰다. 두 원장을 실제로 옮기는 왕복 · 거절 시험은 store 의
// importsqlite_test.go 다.

import (
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/kweiza/flightdeck/internal/store"
	"github.com/kweiza/flightdeck/internal/store/pg"
	"github.com/kweiza/flightdeck/internal/store/storetest"
)

// 이관 판(ImportVersion)은 SQLite 가 멈춘 판(22)이고 import 대상 판이다(빈 Postgres 원장은 `fd migrate --to 22` 까지 깔고 옮긴다).
// 이 바이너리의 판(store.SchemaVersion)은 그 위로 Postgres 에만 오른 증분을 더 갖는데, 그것들은 **옮길 것을 안 바꾸거나 명시한 표
// 하나만 빼는** 증분이어야 한다(ShapeOf): 인덱스만 더하거나(IndexOnly), 이관 밖 새 표만 더하거나(NewTablesOnly - 그 표는 PGOnlyTables
// 이고 대조는 비었는지만 잰다), 기존 표에 NULL 칸만 더하거나(NewColumnsOnly - 그 칸은 PGOnlyColumns 이고 대조는 모양 그대로 모두 NULL
// 인지만 잰다), 명시 폐기 규칙의 옮기는 표 하나만 지우거나(RetiredOf - 그 판부터 TablesAt 이 그 표를 빼고 대조는 의도적 누락으로 적는다).
// 그래야 옮긴 뒤 fd migrate 로 오른 원장도 README 업그레이드 덩이 7 의 재대조가 사본과 맞댄다(ImportCeiling). 기존 표 · 칸 · 행을 바꾸는
// 증분을 그 위에 얹으면 여기서 선다 - 그때는 이관 카탈로그 · 판 범위 · SQLite 원본 고정본 · README 7 의 재대조 순서를 함께 고친다.
// 명시 잠금 규칙의 증분(pg.LockOf - 047)은 빈 대상에서 아무것도 안 바꾼다(store 의 TestLockStepsLeaveAnEmptyLedger 가 잰다).
func TestSchemaVersionAboveImportIsAdditive(t *testing.T) {
	if pg.ImportVersion != 22 {
		t.Fatalf("이관 판 pg.ImportVersion 이 %d 다 - SQLite 판은 22 에서 멈췄다(원본 고정본 storetest.SQLiteV22)", pg.ImportVersion)
	}
	if store.SchemaVersion <= pg.ImportVersion {
		t.Fatalf("store.SchemaVersion %d 이 이관 판 %d 위가 아니다 - 이 단정의 기대를 다시 써라", store.SchemaVersion, pg.ImportVersion)
	}
	for _, st := range pg.Steps {
		if st.To <= pg.ImportVersion {
			continue
		}
		if _, ok := pg.ShapeOf(st); !ok {
			t.Errorf("이관 판 %d 위의 증분 %d(%s)이 인덱스만 · 새 표만 · NULL 칸만 더하거나 명시 폐기 표 하나만 지운 것이 아니다 - 옮긴 원장이 "+
				"이 판에서 사본과 모양이 달라진다", pg.ImportVersion, st.To, st.Name)
		}
	}
	if got := pg.ImportCeiling(); got != store.SchemaVersion {
		t.Fatalf("ImportCeiling = %d(store.SchemaVersion %d) - 이관 판 위의 증분이 빈칸 없이 더하기만 한 것이어야 한다", got, store.SchemaVersion)
	}
}

// 이관 밖 표 목록(PGOnlyTables)은 이관 판 위의 증분이 만든 표와 같다: 그 증분마다 AdditionOf 가 읽은 새 표 이름이 그 판을 Since 로
// 가진 목록과 같은 순서로 같다(이관 판 아래의 새 표 증분 - 021 의 password_reset 같은 - 은 SQLite 에도 있어 옮기는 표다). 목록에 표를 빠뜨리면 이관 대상의 빈 검사 · 대조가 그 표를 못 보고, 판을 틀리게 적으면 낮은 판 대상에 없는
// 표를 찾는다.
func TestPGOnlyTablesAreTheNewTableSteps(t *testing.T) {
	var fromSteps, fromCatalog []string
	for _, st := range pg.Steps {
		if add, ok := pg.AdditionOf(st); ok {
			for _, n := range add.Tables {
				fromSteps = append(fromSteps, fmt.Sprintf("%s@%d", n, st.To))
			}
		}
	}
	for _, tb := range pg.PGOnlyTables() {
		fromCatalog = append(fromCatalog, fmt.Sprintf("%s@%d", tb.Name, tb.Since))
		if _, ok := pg.TableOf(tb.Name); !ok {
			t.Errorf("TableOf(%s) 가 이관 밖 표를 못 찾는다", tb.Name)
		}
		for _, moved := range pg.Tables() {
			if moved.Name == tb.Name {
				t.Errorf("%s 가 옮기는 표와 이관 밖 표 둘 다에 있다", tb.Name)
			}
		}
	}
	if !slices.Equal(fromSteps, fromCatalog) {
		t.Fatalf("증분이 만든 새 표 %v 와 PGOnlyTables %v 가 다르다", fromSteps, fromCatalog)
	}
	for _, c := range []struct {
		v    int
		want int
	}{{pg.ImportVersion, 0}, {23, 0}, {24, 2}, {25, 2}} {
		if got := len(pg.PGOnlyAt(c.v)); got != c.want {
			t.Errorf("PGOnlyAt(%d) 가 %d 개다(기대 %d)", c.v, got, c.want)
		}
	}
}

// 더한 칸 목록(PGOnlyColumns)은 이관 판 위의 증분이 더한 칸과 같다: 그 증분마다 AdditionOf 가 읽은 표 · 칸 · 종류 · CHECK 이름 · 판이
// 목록과 같은 순서로 같다. 목록에 칸을 빠뜨리면 이관 대상의 깨끗함 검사 · 대조 · 칸 관문이 그 칸을 못 보고, 판을 틀리게 적으면 낮은
// 판 대상에 없는 칸을 찾는다. 칸 관문의 표(TableOf)는 더한 칸을 뒤에 잇고, 옮기는 카탈로그(Tables · PGOnlyTables)는 그것을 안 싣는다.
func TestPGOnlyColumnsAreTheNewColumnSteps(t *testing.T) {
	label := func(c pg.AddedColumn) string {
		return fmt.Sprintf("%s.%s %s %s@%d", c.Table, c.Col.Name, c.Col.Kind, c.Check, c.Since)
	}
	var fromSteps, fromCatalog []string
	for _, st := range pg.Steps {
		if add, ok := pg.AdditionOf(st); ok {
			for _, c := range add.Columns {
				fromSteps = append(fromSteps, label(c))
			}
		}
	}
	for _, c := range pg.PGOnlyColumns() {
		fromCatalog = append(fromCatalog, label(c))
		if c.Col.NotNull || c.Col.Key || c.Col.Identity || c.Col.Rowid {
			t.Errorf("더한 칸 %s.%s 의 표시가 NULL 칸이 아니다: %+v", c.Table, c.Col.Name, c.Col)
		}
		if (c.Check == "") != (c.CheckDef == "") {
			t.Errorf("더한 칸 %s.%s 의 제약 이름 %q 과 꼴 %q 이 짝이 아니다", c.Table, c.Col.Name, c.Check, c.CheckDef)
		}
	}
	want := []string{
		"item.subproject_pin text item_subproject_pin_name@25",
		"project_subproject_revision.pinned_open bigint project_subproject_revision_pinned_open@25",
		"project_subproject_revision.pinned_closed bigint project_subproject_revision_pinned_closed@25",
		"session.launch_rel text session_launch_rel_shape@26",
		"session.attended boolean @26",
		"item.parent_project text @27",
		"item.parent_id text @27",
		"session.launched_at text session_launched_at_shape@30",
		"session.launched_rel text session_launched_rel_shape@30",
		"session.launched_attended boolean @30",
		"item.dispatched_cc text @35",
		"notification.turn bigint notification_turn_shape@35",
		"notification_attempt.cc_session_id text @35",
		"item.created_cc text @40",
		"item.inherited_by text @40",
		"item.inherited_cc text @40",
		"item.dispatched_mark text @40",
	}
	if !slices.Equal(fromSteps, fromCatalog) || !slices.Equal(fromCatalog, want) {
		t.Fatalf("증분이 더한 칸 %v 와 PGOnlyColumns %v 가 다르거나 기대 %v 가 아니다", fromSteps, fromCatalog, want)
	}
	for _, c := range []struct{ v, want int }{{pg.ImportVersion, 0}, {24, 0}, {25, 3}, {26, 5}, {27, 7}, {29, 7}, {30, 10}, {34, 10}, {35, 13}, {39, 13}, {40, 17}} {
		if got := len(pg.PGOnlyColumnsAt(c.v)); got != c.want {
			t.Errorf("PGOnlyColumnsAt(%d) 가 %d 개다(기대 %d)", c.v, got, c.want)
		}
	}
	for _, c := range pg.PGOnlyColumns() {
		tb, ok := pg.TableOf(c.Table)
		if !ok || tb.Col(c.Col.Name) == nil || tb.Col(c.Col.Name).Kind != c.Col.Kind {
			t.Errorf("TableOf(%s) 가 더한 칸 %s 를 안 싣는다: %v", c.Table, c.Col.Name, ok)
		}
		for _, list := range [][]pg.Table{pg.Tables(), pg.PGOnlyTables()} {
			for _, base := range list {
				if base.Name == c.Table && base.Col(c.Col.Name) != nil {
					t.Errorf("옮기는 카탈로그의 %s 에 더한 칸 %s 가 실렸다 - 옮기기 · 행 대조가 SQLite 에 없는 칸을 찾는다", c.Table, c.Col.Name)
				}
			}
		}
	}
	// TableOf 는 카탈로그를 고치지 않는다(두 번 불러도 같고, 옮기는 표의 칸 수가 그대로다).
	before := len(pg.Tables()[slices.IndexFunc(pg.Tables(), func(t pg.Table) bool { return t.Name == "item" })].Cols)
	a, _ := pg.TableOf("item")
	b, _ := pg.TableOf("item")
	after := len(pg.Tables()[slices.IndexFunc(pg.Tables(), func(t pg.Table) bool { return t.Name == "item" })].Cols)
	var added []string
	for _, c := range a.Cols[min(before, len(a.Cols)):] {
		added = append(added, c.Name)
	}
	if want := []string{"subproject_pin", "parent_project", "parent_id", "dispatched_cc", "created_cc", "inherited_by", "inherited_cc", "dispatched_mark"}; len(a.Cols) != before+len(want) || len(b.Cols) != len(a.Cols) ||
		after != before || !slices.Equal(added, want) {
		t.Fatalf("TableOf(item) 칸 %d · %d, 옮기는 item 칸 %d → %d, 뒤에 이은 칸 %q - 더한 칸 %q 만 더한 판 순서로 뒤에 이어야 한다",
			len(a.Cols), len(b.Cols), before, after, added, want)
	}
}

// 「NULL 칸만 더한 증분」 판정(NewColumnsOnly)은 닫힌 문장 꼴만 받는다: 기존 표에 기본값 없는 NULL 칸(text · bigint, `<c> IS NULL OR`
// 로 시작하는 이름 붙은 CHECK 하나까지)과 그 칸 위의 `WHERE <c> IS NOT NULL` 부분 색인. 행을 바꾸거나(DEFAULT · NOT NULL · GENERATED),
// 다른 행에 매이거나(REFERENCES), 내림이 남의 칸을 지우게 되거나(IF NOT EXISTS · 이미 있는 칸), 모르는 표 · 그 판에 없는 이관 밖 표 ·
// 섞인 문장 · 「NULL 이면 통과」가 글자로 안 서는 CHECK 는 「NULL 칸만」이 아니다. 이관 판 아래 증분은 받지 않는다.
func TestNewColumnsOnly(t *testing.T) {
	const pin = "ALTER TABLE item ADD COLUMN zz text CONSTRAINT item_zz CHECK (zz IS NULL OR zz ~ '^[a-z]+$');\n"
	const num = "ALTER TABLE item ADD COLUMN yy bigint CONSTRAINT item_yy CHECK (yy IS NULL OR yy >= 0);\n"
	const idx = "CREATE INDEX item_by_zz ON item(project, zz) WHERE zz IS NOT NULL;\n"
	type col = string // 「표.칸 종류 제약」
	for _, c := range []struct {
		name string
		sql  string
		to   int
		cols []col
		idx  []string
	}{
		{"글 칸", "-- 머리말\n\n" + pin, 26, []col{"item.zz text item_zz"}, nil},
		{"수 칸", num, 26, []col{"item.yy bigint item_yy"}, nil},
		{"제약 없는 칸", "ALTER TABLE item ADD COLUMN zz text;", 26, []col{"item.zz text "}, nil},
		{"칸 · 색인 · 칸", pin + idx + num, 26, []col{"item.zz text item_zz", "item.yy bigint item_yy"}, []string{"item_by_zz"}},
		{"줄 바꾼 문장", "ALTER TABLE item\n  ADD COLUMN zz text\n  CONSTRAINT item_zz CHECK (zz IS NULL OR zz ~ 'a;b');", 26,
			[]col{"item.zz text item_zz"}, nil},
		{"그 판에 있는 이관 밖 표", "ALTER TABLE project_subproject ADD COLUMN zz text;", 25, []col{"project_subproject.zz text "}, nil},
		{"불리언 칸", "ALTER TABLE item ADD COLUMN bb boolean;", 27, []col{"item.bb boolean "}, nil},
		{"글 칸 · 불리언 칸", pin + "ALTER TABLE item ADD COLUMN bb boolean;", 27, []col{"item.zz text item_zz", "item.bb boolean "}, nil},
		{"증분 027", stepAt(t, 27).SQL, 27, []col{"item.parent_project text ", "item.parent_id text "}, []string{"item_by_parent"}},
		{"증분 026", stepAt(t, 26).SQL, 26, []col{"session.launch_rel text session_launch_rel_shape", "session.attended boolean "}, nil},
		{"증분 025", stepAt(t, 25).SQL, 25, []col{"item.subproject_pin text item_subproject_pin_name",
			"project_subproject_revision.pinned_open bigint project_subproject_revision_pinned_open",
			"project_subproject_revision.pinned_closed bigint project_subproject_revision_pinned_closed"},
			[]string{"item_by_subproject_pin"}},

		{"이관 판 아래", pin, pg.ImportVersion, nil, nil},
		{"빈 증분", "-- 주석만\n", 26, nil, nil},
		{"색인만", idx, 26, nil, nil},
		{"색인이 칸보다 앞", idx + pin, 26, nil, nil},
		{"DEFAULT", "ALTER TABLE item ADD COLUMN zz text DEFAULT 'a';", 26, nil, nil},
		{"NOT NULL", "ALTER TABLE item ADD COLUMN zz text NOT NULL;", 26, nil, nil},
		{"REFERENCES", "ALTER TABLE item ADD COLUMN zz text REFERENCES account(id);", 26, nil, nil},
		{"GENERATED", "ALTER TABLE item ADD COLUMN zz text GENERATED ALWAYS AS (title) STORED;", 26, nil, nil},
		{"IF NOT EXISTS", "ALTER TABLE item ADD COLUMN IF NOT EXISTS zz text;", 26, nil, nil},
		{"소문자 if not exists", "ALTER TABLE item ADD COLUMN if not exists zz text;", 26, nil, nil},
		{"한 문장에 ADD 둘", "ALTER TABLE item ADD COLUMN zz text, ADD COLUMN yy text;", 26, nil, nil},
		{"CHECK 뒤 ADD", "ALTER TABLE item ADD COLUMN zz text CONSTRAINT item_zz CHECK (zz IS NULL OR zz ~ 'a'), ADD COLUMN yy text;", 26, nil, nil},
		{"이름 없는 CHECK", "ALTER TABLE item ADD COLUMN zz text CHECK (zz IS NULL OR zz ~ 'a');", 26, nil, nil},
		{"NULL 머리 없는 CHECK", "ALTER TABLE item ADD COLUMN zz text CONSTRAINT item_zz CHECK (zz ~ 'a');", 26, nil, nil},
		{"다른 칸의 CHECK", "ALTER TABLE item ADD COLUMN zz text CONSTRAINT item_zz CHECK (title IS NULL OR zz ~ 'a');", 26, nil, nil},
		{"OR 가 더 붙은 CHECK", "ALTER TABLE item ADD COLUMN zz text CONSTRAINT item_zz CHECK (zz IS NULL OR zz ~ 'a' OR true);", 26, nil, nil},
		{"글 칸에 수 CHECK", "ALTER TABLE item ADD COLUMN zz text CONSTRAINT item_zz CHECK (zz IS NULL OR zz >= 0);", 26, nil, nil},
		{"수 칸에 글 CHECK", "ALTER TABLE item ADD COLUMN yy bigint CONSTRAINT item_yy CHECK (yy IS NULL OR yy ~ 'a');", 26, nil, nil},
		{"다른 형", "ALTER TABLE item ADD COLUMN zz jsonb;", 26, nil, nil},
		{"불리언 칸의 CHECK", "ALTER TABLE item ADD COLUMN bb boolean CONSTRAINT item_bb CHECK (bb IS NULL OR bb ~ 'a');", 27, nil, nil},
		{"불리언 칸의 수 CHECK", "ALTER TABLE item ADD COLUMN bb boolean CONSTRAINT item_bb CHECK (bb IS NULL OR bb >= 0);", 27, nil, nil},
		{"불리언 칸의 DEFAULT", "ALTER TABLE item ADD COLUMN bb boolean DEFAULT false;", 27, nil, nil},
		{"불리언 칸의 NOT NULL", "ALTER TABLE item ADD COLUMN bb boolean NOT NULL;", 27, nil, nil},
		{"bool 줄임 이름", "ALTER TABLE item ADD COLUMN bb bool;", 27, nil, nil},
		{"앞 판(026)에 더한 칸", "ALTER TABLE session ADD COLUMN attended boolean;", 27, nil, nil},
		{"앞 판(027)에 더한 칸", "ALTER TABLE item ADD COLUMN parent_id text;", 28, nil, nil},
		{"모르는 표", "ALTER TABLE nope ADD COLUMN zz text;", 26, nil, nil},
		{"그 판에 없는 이관 밖 표", "ALTER TABLE project_subproject ADD COLUMN zz text;", 24, nil, nil},
		{"옮기는 칸", "ALTER TABLE item ADD COLUMN title text;", 26, nil, nil},
		{"앞 판에 더한 칸", "ALTER TABLE item ADD COLUMN subproject_pin text;", 26, nil, nil},
		{"같은 칸 두 번", pin + pin, 26, nil, nil},
		{"UNIQUE 색인", pin + "CREATE UNIQUE INDEX item_by_zz ON item(project, zz) WHERE zz IS NOT NULL;", 26, nil, nil},
		{"조건 없는 색인", pin + "CREATE INDEX item_by_zz ON item(project, zz);", 26, nil, nil},
		{"더하지 않은 칸 조건", pin + "CREATE INDEX item_by_zz ON item(project, zz) WHERE title IS NOT NULL;", 26, nil, nil},
		{"다른 표 색인", pin + "CREATE INDEX event_by_zz ON event(project) WHERE zz IS NOT NULL;", 26, nil, nil},
		{"모르는 칸 색인", pin + "CREATE INDEX item_by_zz ON item(nope, zz) WHERE zz IS NOT NULL;", 26, nil, nil},
		{"같은 색인 두 번", pin + idx + idx, 26, nil, nil},
		{"섞인 문장", pin + "CREATE TABLE a (x text);", 26, nil, nil},
		{"따옴표 이름", `ALTER TABLE item ADD COLUMN "Zz" text;`, 26, nil, nil},
	} {
		cols, idx, ok := pg.NewColumnsOnly(c.sql, c.to)
		var got []col
		for _, a := range cols {
			got = append(got, fmt.Sprintf("%s.%s %s %s", a.Table, a.Col.Name, a.Col.Kind, a.Check))
			if a.Since != c.to {
				t.Errorf("%s: 칸 %s 의 판 %d(기대 %d)", c.name, a.Col.Name, a.Since, c.to)
			}
		}
		if wantOK := c.cols != nil; ok != wantOK || !slices.Equal(got, c.cols) || !slices.Equal(idx, c.idx) {
			t.Errorf("%s: NewColumnsOnly = %v %v, %v(기대 %v %v, %v)", c.name, got, idx, ok, c.cols, c.idx, wantOK)
		}
	}
}

// stepAt 은 판 to 로 오르는 증분이다.
func stepAt(t *testing.T, to int) pg.Step {
	t.Helper()
	for _, st := range pg.Steps {
		if st.To == to {
			return st
		}
	}
	t.Fatalf("판 %d 로 오르는 증분이 없다", to)
	return pg.Step{}
}

// 갈래 판정(AdditionOf)은 셋 가운데 하나만 채운다: 인덱스만은 어느 판이든, 새 표 · NULL 칸은 이관 판 위만. 지금 증분 목록에서 더하기만
// 한 증분과 그 갈래는 019 · 023(인덱스) · 024(새 표) · 025(칸과 부분 색인) · 026(칸만) · 027(칸과 부분 색인) · 028 · 029(새 표) ·
// 030(칸과 부분 색인) · 031(새 표)이고 그것뿐이다.
func TestAdditionOfPicksOneBranch(t *testing.T) {
	var got []string
	for _, st := range pg.Steps {
		add, ok := pg.AdditionOf(st)
		if !ok {
			continue
		}
		branch := "인덱스"
		switch {
		case len(add.Tables) > 0 && len(add.Columns) == 0:
			branch = "표" // 046 은 새 표와 기존 표의 색인을 함께 더한다(NewTablesWithIndexes) - 색인 수는 기존 표의 것이다
		case len(add.Columns) > 0 && len(add.Tables) == 0:
			branch = "칸"
		case len(add.Tables) > 0 || len(add.Indexes) == 0:
			t.Errorf("증분 %d 의 갈래가 섞였다: %+v", st.To, add)
		}
		got = append(got, fmt.Sprintf("%d %s %d", st.To, branch, len(add.Indexes)))
	}
	if want := []string{"19 인덱스 1", "23 인덱스 1", "24 표 0", "25 칸 1", "26 칸 0", "27 칸 1", "28 표 0", "29 표 0", "30 칸 1", "31 표 0", "32 표 0", "33 표 0", "34 표 0", "35 칸 0", "36 표 0", "37 인덱스 1", "39 인덱스 1", "40 칸 0", "41 표 0", "42 인덱스 1", "43 표 0", "44 인덱스 1", "45 인덱스 3", "46 표 1", "48 표 0", "49 표 0", "50 인덱스 1"}; !slices.Equal(got, want) {
		t.Fatalf("더하기만 한 증분 %v(기대 %v)", got, want)
	}
	low := pg.Step{To: 21, SQL: "CREATE TABLE n21 (x text);"}
	if _, ok := pg.AdditionOf(low); ok {
		t.Fatal("이관 판 아래의 새 표 증분을 받았다 - 그 표는 옮기는 표다")
	}
}

// 「새 표만 더한 증분」 판정(NewTablesOnly)은 닫힌 문장 꼴만 받는다: 새 표 · 그 표의 인덱스 · 그 표의 추가 전용 트리거 · 그 표만의
// 행 권한. 기존 표를 건드리거나(ALTER · 인덱스 · 트리거 · 권한), 내림이 남의 표를 지우게 되거나(IF NOT EXISTS), 기존 표에 매이는
// 꼴(INHERITS · PARTITION)은 「새 표만」이 아니다.
func TestNewTablesOnly(t *testing.T) {
	const tbl = "CREATE TABLE a (\n  x text NOT NULL CHECK (x <> ''),\n  PRIMARY KEY (x)\n);\n"
	trig := "CREATE TRIGGER a_no_update BEFORE UPDATE ON a\n  FOR EACH ROW EXECUTE FUNCTION fd_append_only('a 는 추가 전용이다');\n"
	grant := "GRANT SELECT, INSERT, UPDATE, DELETE ON a TO " + pg.AppRole + ";\n"
	for _, c := range []struct {
		name string
		sql  string
		want []string
	}{
		{"표 하나", "-- 머리말\n\n" + tbl, []string{"a"}},
		{"표 · 인덱스 · 트리거 · 권한", tbl + "CREATE UNIQUE INDEX a_by_x ON a(x) WHERE x <> '';\n" + trig + grant, []string{"a"}},
		{"표 둘 · 권한 하나", tbl + "CREATE TABLE b (y text);\n" + "GRANT SELECT, INSERT, UPDATE, DELETE ON a, b TO " + pg.AppRole + ";", []string{"a", "b"}},
		{"증분 024", stepAt(t, 24).SQL, []string{"project_subproject", "project_subproject_revision"}},
		{"표 없음", "-- 주석만\n", nil},
		{"인덱스만", "CREATE INDEX a_by_x ON a(x);", nil},
		{"기존 표 인덱스", tbl + "CREATE INDEX item_by_x ON item(x);", nil},
		{"기존 표 트리거", tbl + "CREATE TRIGGER item_no_update BEFORE UPDATE ON item FOR EACH ROW EXECUTE FUNCTION fd_append_only('x');", nil},
		{"다른 함수의 트리거", tbl + "CREATE TRIGGER a_t BEFORE UPDATE ON a FOR EACH ROW EXECUTE FUNCTION other_fn();", nil},
		{"기존 표 권한", tbl + "GRANT SELECT, INSERT, UPDATE, DELETE ON a, item TO " + pg.AppRole + ";", nil},
		{"다른 역할 권한", tbl + "GRANT SELECT, INSERT, UPDATE, DELETE ON a TO someone;", nil},
		{"TRUNCATE 권한", tbl + "GRANT SELECT, INSERT, UPDATE, DELETE, TRUNCATE ON a TO " + pg.AppRole + ";", nil},
		{"IF NOT EXISTS", "CREATE TABLE IF NOT EXISTS a (x text);", nil},
		{"INHERITS", "CREATE TABLE a (x text) INHERITS (item);", nil},
		{"PARTITION BY", "CREATE TABLE a (x text) PARTITION BY RANGE (x);", nil},
		{"PARTITION OF", "CREATE TABLE a PARTITION OF item FOR VALUES IN ('x');", nil},
		{"ALTER", tbl + "ALTER TABLE item ADD COLUMN z text;", nil},
		{"같은 표 두 번", tbl + tbl, nil},
		{"따옴표 이름", `CREATE TABLE "A" (x text);`, nil},
	} {
		got, ok := pg.NewTablesOnly(c.sql)
		if wantOK := c.want != nil; ok != wantOK || !slices.Equal(got, c.want) {
			t.Errorf("%s: NewTablesOnly = %v, %v(기대 %v, %v)", c.name, got, ok, c.want, wantOK)
		}
	}
}

// 「새 표와 기존 표 색인」 판정(NewTablesWithIndexes)은 NewTablesOnly 의 닫힌 목록에 판 바로 아래 카탈로그 표의 `CREATE INDEX` 만 더 받는다.
// 기존 표의 UNIQUE 색인(아래 판이 받던 행을 거절한다) · 없는 표의 색인 · 새 표 없는 색인 · 기존 표 색인 없는 새 표 · 이관 판 아래 판은
// 이 갈래가 아니다.
func TestNewTablesWithIndexes(t *testing.T) {
	const tbl = "CREATE TABLE a (x text);\n"
	for _, c := range []struct {
		name        string
		sql         string
		to          int
		tables, idx []string
	}{
		{"새 표 · 기존 표 색인", tbl + "CREATE INDEX claim_by_x ON claim(session_id) WHERE released_at IS NULL;", 46, []string{"a"}, []string{"claim_by_x"}},
		{"새 표 색인은 표 갈래", tbl + "CREATE UNIQUE INDEX a_by_x ON a(x);\nCREATE INDEX claim_by_x ON claim(session_id);", 46, []string{"a"}, []string{"claim_by_x"}},
		{"증분 046", stepAt(t, 46).SQL, 46, []string{"conversation_clock", "conversation_window", "conversation_visit", "conversation_end"},
			[]string{"claim_live_by_session"}},
		{"기존 표 UNIQUE", tbl + "CREATE UNIQUE INDEX claim_by_x ON claim(session_id);", 46, nil, nil},
		{"없는 표 색인", tbl + "CREATE INDEX nope_by_x ON nope(x);", 46, nil, nil},
		{"새 표 없음", "CREATE INDEX claim_by_x ON claim(session_id);", 46, nil, nil},
		{"기존 표 색인 없음", tbl, 46, nil, nil},
		{"같은 색인 두 번", tbl + "CREATE INDEX claim_by_x ON claim(session_id);\nCREATE INDEX claim_by_x ON claim(project);", 46, nil, nil},
		{"뒤 판의 표", tbl + "CREATE INDEX conversation_end_by_x ON conversation_end(how);", 46, nil, nil},
		{"이관 판 아래", tbl + "CREATE INDEX claim_by_x ON claim(session_id);", 21, nil, nil},
		{"기존 표 ALTER", tbl + "CREATE INDEX claim_by_x ON claim(session_id);\nALTER TABLE claim ADD COLUMN z text;", 46, nil, nil},
	} {
		tables, idx, ok := pg.NewTablesWithIndexes(c.sql, c.to)
		if wantOK := c.tables != nil; ok != wantOK || !slices.Equal(tables, c.tables) || !slices.Equal(idx, c.idx) {
			t.Errorf("%s: NewTablesWithIndexes = %v %v %v(기대 %v %v)", c.name, tables, idx, ok, c.tables, c.idx)
		}
	}
}

// openImportSource 는 이관 판 SQLite 원본(storetest 의 판 22 고정본)을 읽기 전용으로 연다.
func openImportSource(t *testing.T) *sql.DB {
	t.Helper()
	db, err := sql.Open("sqlite", "file:"+storetest.SQLiteV22(t)+"?mode=ro")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	return db
}

// openPGAt 은 판 v 의 모양(pg.Through)으로 깐 빈 Postgres DB 다(판 행은 없다).
func openPGAt(t *testing.T, v int) *sql.DB {
	t.Helper()
	db, err := sql.Open("pgx", storetest.NewBare(t, ""))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	if _, err := db.Exec(pg.Through(v)); err != nil {
		t.Fatalf("판 %d 의 모양 깔기: %v", v, err)
	}
	return db
}

// catalogDBs 는 이관 카탈로그(pg.Tables)의 표마다 그 표를 살아 있는 꼴로 잴 Postgres DB 다. 지금 판에 있는 표는 지금 판 원장(latest)이고,
// 지금 판이 일부러 지운 표(pg.RetiredAt)는 지운 증분 바로 아래 판으로 깐 DB 다 - 그 표는 그 판까지의 이관 대상에 그 꼴로 있다. 지운
// 표가 지금 판 원장에 남아 있으면 여기서 빨갛다.
func catalogDBs(t *testing.T, latest *sql.DB) map[string]*sql.DB {
	t.Helper()
	out := map[string]*sql.DB{}
	for _, tb := range pg.TablesAt(store.SchemaVersion) {
		out[tb.Name] = latest
	}
	below := map[int]*sql.DB{}
	for _, r := range pg.RetiredAt(store.SchemaVersion) {
		if count(t, latest, `SELECT count(*) FROM pg_tables WHERE schemaname = 'public' AND tablename = '`+r.Table+`'`) != 0 {
			t.Fatalf("판 %d 에 걷은 표 %s 가 지금 판 원장에 있다", r.To, r.Table)
		}
		if below[r.To-1] == nil {
			below[r.To-1] = openPGAt(t, r.To-1)
		}
		out[r.Table] = below[r.To-1]
	}
	if len(out) != len(pg.Tables()) {
		t.Fatalf("잴 DB 를 고른 표 %d 개, 카탈로그 %d 개", len(out), len(pg.Tables()))
	}
	return out
}

// 손으로 적은 이관 카탈로그가 이관 판 SQLite 원본과 Postgres 의 살아 있는 카탈로그와 같다: 표 목록(옮기지 않는 것을 뺀),
// 칸 이름 · 순서 · 타입 · NOT NULL · 행 좌표 칸(SQLite 기본키) · identity · AUTOINCREMENT, 그리고 FK 순서(부모가 먼저).
// 옮기지 않는 표의 이름 목록(LeftBehindNames)도 이관 판 원본에 실제로 있는 표다.
func TestImportCatalogMatchesBothEngines(t *testing.T) {
	lite, pgdb := openImportSource(t), openPG(t)
	if v := count(t, lite, `SELECT max(version) FROM schema_version`); v != pg.ImportVersion {
		t.Fatalf("이관 판 %d 이 SQLite 원본 고정본의 판 %d 과 다르다 - 이관 판이 바뀌면 고정본과 카탈로그를 그 판으로 다시 적어야 한다",
			pg.ImportVersion, v)
	}
	cat := map[string]pg.Table{}
	pos := map[string]int{}
	for i, tb := range pg.Tables() {
		if _, dup := cat[tb.Name]; dup {
			t.Fatalf("카탈로그에 %s 가 두 번 있다", tb.Name)
		}
		cat[tb.Name], pos[tb.Name] = tb, i
	}

	var liteTables []string
	liteAll := map[string]bool{}
	for _, r := range strs(t, lite, `SELECT name FROM sqlite_master WHERE type = 'table' ORDER BY name`) {
		liteAll[r[0]] = true
		if !pg.LeftBehind(r[0]) {
			liteTables = append(liteTables, r[0])
		}
	}
	// 이름 그대로 적은 목록에 낡은 이름이 없다 - 스키마가 FTS 선택지를 바꿔 그림자 표가 달라지면 여기서 빨갛다(남은 표는
	// 위 목록에 섞여 표 수가 어긋난다).
	for _, n := range pg.LeftBehindNames() {
		if !liteAll[n] {
			t.Errorf("옮기지 않는 표 %s 가 판 %d SQLite 원본에 없다 - 목록이 낡았다", n, pg.ImportVersion)
		}
	}
	// PG 의 살아 있는 표 = 옮기는 표 ∪ 이관 밖 표(이 판까지 생긴 것). 이관 밖 표는 아래에서 칸을 따로 맞댄다.
	pgOnly := map[string]pg.Table{}
	for _, tb := range pg.PGOnlyAt(store.SchemaVersion) {
		pgOnly[tb.Name] = tb
	}
	var pgTables []string
	seenPGOnly := 0
	for _, r := range strs(t, pgdb, `SELECT tablename FROM pg_tables WHERE schemaname = 'public' ORDER BY tablename`) {
		if _, ok := pgOnly[r[0]]; ok {
			seenPGOnly++
			continue
		}
		if !pg.LeftBehind(r[0]) {
			pgTables = append(pgTables, r[0])
		}
	}
	if seenPGOnly != len(pgOnly) {
		t.Errorf("PG 에 이관 밖 표가 %d 개다(카탈로그 %d 개)", seenPGOnly, len(pgOnly))
	}
	// 지금 판 원장의 옮기는 표는 지금 판이 걷은 표(pg.RetiredAt)를 뺀 카탈로그다(pg.TablesAt). 걷은 표는 그 아래 판 DB 에서 잰다(catalogDBs).
	live := pg.TablesAt(store.SchemaVersion)
	if len(liteTables) != len(cat) || len(pgTables) != len(live) {
		t.Fatalf("표 수: 카탈로그 %d(지금 판 %d), SQLite %d %v, PG %d %v", len(cat), len(live), len(liteTables), liteTables, len(pgTables), pgTables)
	}
	for _, n := range liteTables {
		if _, ok := cat[n]; !ok {
			t.Errorf("SQLite 의 표 %s 가 카탈로그에 없다", n)
		}
	}
	for _, n := range pgTables {
		if !slices.ContainsFunc(live, func(tb pg.Table) bool { return tb.Name == n }) {
			t.Errorf("PG 의 표 %s 가 지금 판의 카탈로그(pg.TablesAt)에 없다", n)
		}
	}
	dbs := catalogDBs(t, pgdb)

	known := map[string]pg.Kind{"INTEGER": pg.Int, "TEXT": pg.Text, "BLOB": pg.Bytes, "bigint": pg.Int, "text": pg.Text, "bytea": pg.Bytes,
		"boolean": pg.Bool}
	// 모르는 타입은 어느 Kind 와도 같지 않게 한다(맵의 0 값이 pg.Text 라 모르는 타입이 글 칸으로 지나가면 안 된다).
	kindOf := func(table, col, typ string) pg.Kind {
		k, ok := known[typ]
		if !ok {
			t.Errorf("%s.%s 의 타입 %q 를 이 시험이 모른다 - 이관 카탈로그의 Kind 로 옮길 수 없다", table, col, typ)
			return pg.Kind(-1)
		}
		return k
	}
	// 이관 밖 표의 칸도 살아 있는 PG 카탈로그와 같다 - 이관 대상의 빈 검사와 store 의 칸 읽기가 이 카탈로그를 쓴다. PG 쪽은 그 표에
	// 이관 판 위 증분이 더한 칸까지 맞댄다(TableOf - 칸 관문의 표).
	for _, base := range pg.PGOnlyTables() {
		tb, _ := pg.TableOf(base.Name)
		cols := strs(t, pgdb, `SELECT column_name, data_type, is_nullable FROM information_schema.columns
			WHERE table_schema = 'public' AND table_name = $1 ORDER BY ordinal_position`, tb.Name)
		if len(cols) != len(tb.Cols) {
			t.Errorf("이관 밖 표 %s 칸 수: PG %d %v, 카탈로그 %d", tb.Name, len(cols), cols, len(tb.Cols))
			continue
		}
		for i, c := range cols {
			w := tb.Cols[i]
			if c[0] != w.Name || kindOf(tb.Name, c[0], c[1]) != w.Kind || (c[2] == "NO") != w.NotNull {
				t.Errorf("%s.%s: PG (이름 %s 타입 %s nullable %s), 카탈로그 %+v", tb.Name, w.Name, c[0], c[1], c[2], w)
			}
		}
	}
	// 더한 칸의 CHECK 는 카탈로그가 적은 이름 · 꼴(CheckDef) 그대로 살아 있다 - 이관 대상의 깨끗함 검사가 이 글과 맞대므로, 꼴이
	// 어긋나면 갓 올린 판 대상도 「다른 제약」으로 거절된다. 칸마다 걸린 제약은 그것 하나고, CHECK 가 없는 칸(026 의 attended)에는
	// 아무 제약도 없다.
	for _, c := range pg.PGOnlyColumns() {
		got := strs(t, pgdb, `SELECT conname, pg_get_constraintdef(c.oid) FROM pg_constraint c
			JOIN pg_attribute a ON a.attrelid = c.conrelid AND a.attnum = ANY(c.conkey)
			WHERE c.conrelid = $1::regclass AND a.attname = $2 ORDER BY 1`, c.Table, c.Col.Name)
		if c.Check == "" {
			if len(got) != 0 {
				t.Errorf("CHECK 없는 더한 칸 %s.%s 에 제약이 있다: %v", c.Table, c.Col.Name, got)
			}
			continue
		}
		if len(got) != 1 || got[0][0] != c.Check || got[0][1] != c.CheckDef {
			t.Errorf("더한 칸 %s.%s 의 제약: PG %v, 카탈로그 %s %q", c.Table, c.Col.Name, got, c.Check, c.CheckDef)
		}
	}
	for _, tb := range pg.Tables() {
		// SQLite: 선언된 칸(rowid 자리는 빼고).
		ddl := strs(t, lite, `SELECT sql FROM sqlite_master WHERE type = 'table' AND name = ?`, tb.Name)
		if len(ddl) != 1 {
			t.Errorf("SQLite 에 %s 가 없다", tb.Name)
			continue
		}
		if got := strings.Contains(strings.ToUpper(ddl[0][0]), "AUTOINCREMENT"); got != tb.AutoIncrement {
			t.Errorf("%s AUTOINCREMENT: SQLite %v, 카탈로그 %v", tb.Name, got, tb.AutoIncrement)
		}
		var src []pg.Column
		for _, c := range tb.Cols {
			if !c.Rowid {
				src = append(src, c)
			}
		}
		cols := strs(t, lite, `SELECT name, type, "notnull", pk FROM pragma_table_info(?) ORDER BY cid`, tb.Name)
		if len(cols) != len(src) {
			t.Errorf("%s 칸 수: SQLite %d %v, 카탈로그 %d", tb.Name, len(cols), cols, len(src))
			continue
		}
		for i, c := range cols {
			w := src[i]
			inPK := c[3] != "0"
			if c[0] != w.Name || kindOf(tb.Name, c[0], strings.ToUpper(c[1])) != w.Kind || (c[2] == "1" || inPK) != w.NotNull || inPK != w.Key {
				t.Errorf("%s.%s: SQLite (이름 %s 타입 %s notnull %s pk %s), 카탈로그 %+v", tb.Name, w.Name, c[0], c[1], c[2], c[3], w)
			}
		}
		// rowid 자리 칸은 SQLite 기본키가 없는 표의 행 좌표다.
		for _, c := range tb.Cols {
			if c.Rowid && (!c.Key || !c.Identity) {
				t.Errorf("%s.%s 는 rowid 자리라 행 좌표이고 identity 여야 한다: %+v", tb.Name, c.Name, c)
			}
		}

		// PG: 생성 칸(지문)을 뺀 칸 전부 - 이관 판 위 증분이 더한 NULL 칸까지(TableOf). 그 칸은 SQLite 에 없어 위 맞대기에는 없다.
		full, _ := pg.TableOf(tb.Name)
		var pgCols [][]string
		for _, c := range strs(t, dbs[tb.Name], `SELECT column_name, data_type, is_nullable, coalesce(identity_generation, ''),
				coalesce(generation_expression, '') FROM information_schema.columns
			WHERE table_schema = 'public' AND table_name = $1 ORDER BY ordinal_position`, tb.Name) {
			if c[4] != "" {
				if tb.DigestKey == "" || !strings.Contains(c[4], tb.DigestKey) {
					t.Errorf("%s 의 생성 칸 %s(%s)를 카탈로그가 모른다(DigestKey %q)", tb.Name, c[0], c[4], tb.DigestKey)
				}
				continue
			}
			pgCols = append(pgCols, c)
		}
		if len(pgCols) != len(full.Cols) {
			t.Errorf("%s 칸 수: PG %d %v, 카탈로그 %d", tb.Name, len(pgCols), pgCols, len(full.Cols))
			continue
		}
		for i, c := range pgCols {
			w := full.Cols[i]
			if c[0] != w.Name || kindOf(tb.Name, c[0], c[1]) != w.Kind || (c[2] == "NO") != w.NotNull || (c[3] == "ALWAYS") != w.Identity {
				t.Errorf("%s.%s: PG (이름 %s 타입 %s nullable %s identity %s), 카탈로그 %+v", tb.Name, w.Name, c[0], c[1], c[2], c[3], w)
			}
		}
		if tb.DigestKey != "" && tb.Index(tb.DigestKey) < 0 {
			t.Errorf("%s 의 DigestKey %q 가 칸에 없다", tb.Name, tb.DigestKey)
		}
		for _, c := range tb.Cols {
			if c.JSON && c.Kind != pg.Text {
				t.Errorf("%s.%s 는 JSON 칸인데 글이 아니다", tb.Name, c.Name)
			}
		}

		// FK 순서: 부모가 카탈로그에서 먼저다(자기 참조는 커밋까지 미룬 FK 가 받는다).
		for _, f := range strs(t, lite, `SELECT DISTINCT "table" FROM pragma_foreign_key_list(?)`, tb.Name) {
			parent := f[0]
			if parent != tb.Name && pos[parent] >= pos[tb.Name] {
				t.Errorf("%s 의 부모 %s 가 카탈로그에서 뒤에 있다(%d ≥ %d)", tb.Name, parent, pos[parent], pos[tb.Name])
			}
		}
	}
}

// Cell 은 Postgres 가 거절할 값을 사유와 함께 거르고, 바이트를 바꾸지 않는 저장 갈래는 받고, 자유 글의 NUL 은 정해진 규칙으로
// 바꿔 넣으며 그 갈래를 낸다. 식별자 자리(식별자 칸 · JSON 키)의 NUL 은 바꾸지 않고 거절한다.
func TestCellFaults(t *testing.T) {
	text := pg.Column{Name: "t", Kind: pg.Text}
	notNull := pg.Column{Name: "n", Kind: pg.Text, NotNull: true}
	key := pg.Column{Name: "k", Kind: pg.Text, NotNull: true, Key: true, Identifier: true}
	ident := pg.Column{Name: "r", Kind: pg.Text, Identifier: true}
	num := pg.Column{Name: "i", Kind: pg.Int}
	blob := pg.Column{Name: "b", Kind: pg.Bytes}
	doc := pg.Column{Name: "j", Kind: pg.Text, JSON: true}
	capped := pg.Column{Name: "p", Kind: pg.Text, MaxBytes: 4}
	for _, c := range []struct {
		name  string
		col   pg.Column
		in    any
		want  any
		fault pg.Fault
		rw    pg.Rewrite
	}{
		{"NULL 은 받는다", text, nil, nil, "", ""},
		{"빈 글은 NULL 이 아니다", notNull, "", "", "", ""},
		{"NOT NULL 칸의 NULL", notNull, nil, nil, pg.FaultNull, ""},
		{"기본키의 NULL", key, nil, nil, pg.FaultKeyNull, ""},
		{"글의 NUL 은 \\x00 이 된다", text, "a\x00b", `a\x00b`, "", pg.RewriteNUL},
		{"기본키의 NUL 은 거절한다", key, "k\x00", "k\x00", pg.FaultIdentNUL, ""},
		{"참조 칸의 NUL 도 거절한다", ident, "p\x00", "p\x00", pg.FaultIdentNUL, ""},
		{"식별자 칸의 BLOB 에 든 NUL 도 거절한다", ident, []byte{'p', 0}, "p\x00", pg.FaultIdentNUL, ""},
		{"식별자 칸의 \\x00 표기는 그대로다", ident, `p\x00`, `p\x00`, "", ""},
		{"NUL 이 든 칸의 \\x00 표기는 백슬래시가 두 배다", text, `\x00` + "\x00", `\\x00\x00`, "", pg.RewriteNUL},
		{"NUL 이 없는 칸의 \\x00 표기는 그대로다", text, `a\x00\\`, `a\x00\\`, "", ""},
		{"깨진 UTF-8", text, "\xff", "\xff", pg.FaultUTF8, ""},
		{"깨진 UTF-8 은 NUL 보다 먼저 걸린다", text, "\xff\x00", "\xff\x00", pg.FaultUTF8, ""},
		{"글 칸의 BLOB 은 같은 바이트의 글이다", text, []byte("한글"), "한글", "", ""},
		{"글 칸의 BLOB 의 NUL 도 바꿔 넣는다", text, []byte{'a', 0}, `a\x00`, "", pg.RewriteNUL},
		{"글 칸의 정수", text, int64(1), int64(1), pg.FaultStorage, ""},
		{"정수 칸의 글", num, "abc", "abc", pg.FaultStorage, ""},
		{"정수 칸의 실수", num, 1.5, 1.5, pg.FaultStorage, ""},
		{"정수는 받는다", num, int64(-7), int64(-7), "", ""},
		{"bytea 칸의 TEXT 는 같은 바이트다", blob, "x", []byte("x"), "", ""},
		{"bytea 는 NUL 을 받는다", blob, []byte{0, 1}, []byte{0, 1}, "", ""},
		{"깨진 JSON", doc, "[", "[", pg.FaultJSON, ""},
		{"날 NUL 이 든 JSON 은 문서가 아니다", doc, "[\"\x00\"]", "[\"\x00\"]", pg.FaultJSON, ""},
		{"JSON 글 안의 \\u0000", doc, `{"a":"x\u0000"}`, `{"a":"x\\x00"}`, "", pg.RewriteJSONNUL},
		{"JSON 키 안의 \\u0000 은 거절한다", doc, `{"\u0000":1}`, `{"\u0000":1}`, pg.FaultJSONKeyNUL, ""},
		// 키를 바꿔 넣으면 옆 키와 같아진다.
		{"바꾼 키가 옆 키와 같아질 문서", doc, `{"\u0000":1,"\\x00":2}`, `{"\u0000":1,"\\x00":2}`, pg.FaultJSONKeyNUL, ""},
		{"글 값의 \\u0000 뒤에 있어도 키는 거절이다", doc, `{"a":"\u0000","b\u0000":1}`, `{"a":"\u0000","b\u0000":1}`, pg.FaultJSONKeyNUL, ""},
		{"이스케이프된 백슬래시 뒤 u0000 은 글자다", doc, `["\\u0000"]`, `["\\u0000"]`, "", ""},
		// float64 로 못 옮기는 수 뒤에 있어도 \u0000 을 잰다(수를 글 그대로 읽는다).
		{"범위 밖 수 뒤의 \\u0000", doc, `[1e400,"\u0000"]`, `[1e400,"\\x00"]`, "", pg.RewriteJSONNUL},
		{"범위 밖 수는 받는다", doc, `{"n":1e400,"s":"\\u0000"}`, `{"n":1e400,"s":"\\u0000"}`, "", ""},
		// 문서를 디코드해 다시 쓰지 않는다: 다른 글 · 고친 글 안의 다른 이스케이프(다시 쓰면 é · / 가 된다) · 공백 · 수는 원래 바이트다.
		{"고친 글 밖은 원래 바이트다", doc, `{ "h":"\u00e9\/", "n": "\/\u00e9\u0000", "f": 1.50 }`, `{ "h":"\u00e9\/", "n": "\/\u00e9\\x00", "f": 1.50 }`, "", pg.RewriteJSONNUL},
		// 바꾸는 단위가 글 하나다: U+0000 이 없는 옆 글의 \x00 표기는 U+0000 이 없는 문서에서처럼 그대로다.
		{"옆 글의 \\x00 표기는 그대로다", doc, `["\u0000","\\x00"]`, `["\\x00","\\x00"]`, "", pg.RewriteJSONNUL},
		{"같은 글의 \\x00 표기는 백슬래시가 두 배다", doc, `["\\x00\u0000"]`, `["\\\\x00\\x00"]`, "", pg.RewriteJSONNUL},
		{"짝 없는 서로게이트", doc, `["\ud800"]`, `["\ud800"]`, pg.FaultJSONSurrogate, ""},
		// 디코드하면 둘 다 「U+FFFD + U+0000」이라 다른 두 키가 하나가 된다.
		{"U+FFFD 로 같아질 두 키", doc, `{"\ud800\u0000":1,"\ufffd\u0000":2}`, `{"\ud800\u0000":1,"\ufffd\u0000":2}`, pg.FaultJSONSurrogate, ""},
		{"U+0000 없는 문서의 \\x00 표기는 그대로다", doc, `["\\x00"]`, `["\\x00"]`, "", ""},
		{"JSON 은 받는다", doc, `{"a":[1,"b"]}`, `{"a":[1,"b"]}`, "", ""},
		// 상한은 Cell 이 재지 않는다 - 대조는 원문 그대로 맞댄다(ImportCell 만 잰다).
		{"Cell 은 상한을 재지 않는다", capped, "abcde", "abcde", "", ""},
	} {
		got, fault, rw := pg.Cell(c.col, c.in)
		if fault != c.fault || rw != c.rw || pg.RowHash([]any{got}) != pg.RowHash([]any{c.want}) {
			t.Errorf("%s: Cell(%q) = (%#v, %q, %q), 기대 (%#v, %q, %q)", c.name, c.in, got, fault, rw, c.want, c.fault, c.rw)
		}
	}
}

// 인덱스 키 상한(Column.MaxBytes)은 Postgres 로 옮겨 넣을 값의 규칙(ImportCell)에만 있다. 대조가 지나는 Cell · SettledCell
// 은 같은 값을 받는다. ImportCell 은 Cell 의 다른 검사 · 바꿔 넣기를 그대로 하고, 상한은 바꿔 넣은 값(옮겨 넣을 바이트)으로 잰다.
func TestImportCellAloneCapsTheIndexKey(t *testing.T) {
	capped := pg.Column{Name: "p", Kind: pg.Text, MaxBytes: 4}
	for _, c := range []struct {
		name  string
		in    any
		fault pg.Fault
		rw    pg.Rewrite
	}{
		{"상한까지는 받는다", "abcd", "", ""},
		{"상한을 넘는 글", "abcde", pg.FaultTooLong, ""},
		{"상한은 글자가 아니라 바이트다", "가나", pg.FaultTooLong, ""},
		{"상한 칸의 BLOB 도 바이트로 잰다", []byte("abcde"), pg.FaultTooLong, ""},
		{"다른 검사가 먼저다", "\xffbcde", pg.FaultUTF8, ""},
		{"바꿔 넣은 값이 상한 안이면 받는다", "\x00", "", pg.RewriteNUL},
		{"바꿔 넣은 값으로 잰다", "a\x00", pg.FaultTooLong, ""},
		{"NULL 은 받는다", nil, "", ""},
	} {
		got, fault, rw := pg.ImportCell(capped, c.in)
		want, _, _ := pg.Cell(capped, c.in)
		if fault != c.fault || rw != c.rw || pg.RowHash([]any{got}) != pg.RowHash([]any{want}) {
			t.Errorf("%s: ImportCell(%q) = (%#v, %q, %q), 기대 (%#v, %q, %q)", c.name, c.in, got, fault, rw, want, c.fault, c.rw)
		}
	}
	for _, in := range []string{"abcde", "가나"} {
		if _, f, _ := pg.Cell(capped, in); f != "" {
			t.Errorf("Cell(%q) 이 상한을 쟀다(%q)", in, f)
		}
		if _, f, _ := pg.SettledCell(capped, in); f != "" {
			t.Errorf("SettledCell(%q) 이 상한을 쟀다(%q)", in, f)
		}
	}
	// 상한이 없는 칸은 Cell 과 같다.
	if _, f, _ := pg.ImportCell(pg.Column{Name: "t", Kind: pg.Text}, strings.Repeat("a", 10000)); f != "" {
		t.Fatalf("상한이 없는 칸을 쟀다: %q", f)
	}
}

// 행 지문은 NULL 과 빈 글을 가르고, 칸 경계가 밀린 행을 가르고, 바이트 하나의 차이를 가르고, 바이트가 같은 다른 저장
// 타입(정수 7 · 글 '7' · BLOB X'37' · 실수 7)을 가른다.
func TestRowHashSeparates(t *testing.T) {
	for _, p := range [][2][]any{
		{{nil}, {""}},
		{{"ab", "c"}, {"a", "bc"}},
		{{nil, "a"}, {"a", nil}},
		{{"2026-01-01T00:00:00.000000Z"}, {"2026-01-01T00:00:00.000001Z"}},
		{{[]byte{}}, {nil}},
		{{int64(10)}, {int64(1)}},
		{{"7"}, {int64(7)}},
		{{[]byte("7")}, {int64(7)}},
		{{"7"}, {[]byte("7")}},
		{{7.0}, {int64(7)}},
		{{""}, {[]byte{}}},
	} {
		if pg.RowHash(p[0]) == pg.RowHash(p[1]) {
			t.Errorf("%#v 와 %#v 의 지문이 같다", p[0], p[1])
		}
	}
	if got, fault, _ := pg.Cell(pg.Column{Name: "b", Kind: pg.Bytes, NotNull: true}, []byte(nil)); fault != "" || got.([]byte) == nil {
		t.Errorf("길이 0 BLOB(nil 조각)이 빈 bytea 가 아니다: (%#v, %q) - pgx 는 nil 조각을 NULL 로 보낸다", got, fault)
	}
	// 바이트가 그대로인 두 갈래는 Cell 이 칸 타입으로 옮긴 뒤 대상에서 읽은 값과 지문이 같다.
	for _, c := range []struct {
		col    pg.Column
		src    any
		target any
	}{
		{pg.Column{Name: "t", Kind: pg.Text}, []byte("x"), "x"},
		{pg.Column{Name: "b", Kind: pg.Bytes}, "x", []byte("x")},
	} {
		got, fault, _ := pg.Cell(c.col, c.src)
		if fault != "" || pg.RowHash([]any{got}) != pg.RowHash([]any{c.target}) {
			t.Errorf("%s 칸의 %#v: Cell 뒤 (%#v, %q) 가 대상 값 %#v 와 지문이 다르다", c.col.Kind, c.src, got, fault, c.target)
		}
	}
}

// 사전 검사를 지난 값(Fault 가 빈)은 Cell 뒤 NULL 이거나 칸 타입의 꼴이고, 저장 타입이 칸과 달라 걸린 값은 원래 타입을
// 그대로 둔다. 행 지문의 표지가 이것에 기댄다 - 원본은 Cell 뒤의 타입, 대상은 칸 타입이라 지난 행은 표지가 같고 걸린 행은
// 다르다(RowHash 의 ★).
func TestCellKeepsTheColumnType(t *testing.T) {
	goType := map[pg.Kind]string{pg.Text: "string", pg.Int: "int64", pg.Bytes: "[]uint8"}
	stored := []any{nil, int64(7), 7.5, "7", []byte("7"), []byte(nil), "", "[]", "\xff"}
	typeName := func(v any) string {
		switch v.(type) {
		case nil:
			return "nil"
		case int64:
			return "int64"
		case float64:
			return "float64"
		case string:
			return "string"
		case []byte:
			return "[]uint8"
		}
		return "?"
	}
	for _, kind := range []pg.Kind{pg.Text, pg.Int, pg.Bytes} {
		for _, json := range []bool{false, true} {
			if json && kind != pg.Text {
				continue
			}
			col := pg.Column{Name: "c", Kind: kind, JSON: json}
			for _, v := range stored {
				got, fault, _ := pg.Cell(col, v)
				switch {
				case fault == "" && got != nil && typeName(got) != goType[kind]:
					t.Errorf("%s 칸(JSON %v)이 %#v 를 받아 %s 로 냈다 - 칸 타입(%s)이 아니다", kind, json, v, typeName(got), goType[kind])
				case fault == pg.FaultStorage && typeName(got) != typeName(v):
					t.Errorf("%s 칸이 걸린 %#v 를 %s 로 바꿨다 - 원래 저장 타입을 둬야 한다", kind, v, typeName(got))
				case fault == "" && v == nil && got != nil:
					t.Errorf("%s 칸이 NULL 을 %#v 로 냈다", kind, got)
				}
			}
		}
	}
}

// SettledCell 은 값을 바꾸지 않는다(변환 없이 맞댄다): Cell 이 받는 두 갈래(글 칸의 BLOB, bytea 칸의 TEXT)는 저장 갈래 오류,
// 글 칸의 NUL 은 식별자 칸이든 아니든 FaultNUL, 깨진 JSON 은 FaultJSON 으로 건다. 이관이 jsonb 때문에 거는 JSON 규칙(글 · 키의
// \u0000, 짝 없는 서로게이트)은 걸지 않는다 - 두 엔진이 다 글 칸에 담고 SQLite 의 JSON 함수도 읽는 원문이다.
func TestSettledCellComparesVerbatim(t *testing.T) {
	text, bytes := pg.Column{Name: "c", Kind: pg.Text}, pg.Column{Name: "c", Kind: pg.Bytes}
	doc := pg.Column{Name: "c", Kind: pg.Text, JSON: true}
	for _, c := range []struct {
		col  pg.Column
		v    any
		want pg.Fault
	}{
		{text, []byte("x"), pg.FaultStorage},
		{bytes, "x", pg.FaultStorage},
		{text, "a\x00b", pg.FaultNUL},
		{text, []byte("a\x00b"), pg.FaultNUL},
		{doc, `["\u0000"]`, ""},
		{doc, `["\ud800"]`, ""},
		{doc, `{"\u0000":1}`, ""},
		{doc, "[", pg.FaultJSON},
		{pg.Column{Name: "c", Kind: pg.Text, Identifier: true}, "a\x00", pg.FaultNUL},
		{doc, "[\"\x00\"]", pg.FaultJSON},
		{text, `a\x00b`, ""},
		{doc, `["\\x00"]`, ""},
		{text, "x", ""},
		{bytes, []byte("x"), ""},
		{bytes, []byte{0}, ""},
		{pg.Column{Name: "c", Kind: pg.Int}, int64(1), ""},
		{text, nil, ""},
	} {
		got, fault, rw := pg.SettledCell(c.col, c.v)
		if fault != c.want || rw != "" {
			t.Errorf("%s 칸의 %q: (%q, %q), 기대 (%q, \"\")", c.col.Kind, c.v, fault, rw, c.want)
		}
		if pg.RowHash([]any{got}) != pg.RowHash([]any{c.v}) {
			t.Errorf("%s 칸이 %q 를 %#v 로 바꿨다", c.col.Kind, c.v, got)
		}
	}
}

// 대조는 행 순서를 묻지 않고, 중복 수까지 세며, 한쪽에만 있는 행을 양쪽으로 늘어놓는다.
func TestCompare(t *testing.T) {
	m := func(v, key string) pg.RowMark { return pg.RowMark{Hash: pg.RowHash([]any{v}), Key: key} }
	same := pg.Compare("t", []pg.RowMark{m("a", "1"), m("b", "2")}, []pg.RowMark{m("b", "2"), m("a", "1")})
	if !same.OK() || same.MissingSource+same.MissingTarget != 0 {
		t.Fatalf("순서만 다른 두 쪽이 어긋났다: %+v", same)
	}
	dup := pg.Compare("t", []pg.RowMark{m("a", "1"), m("a", "1")}, []pg.RowMark{m("a", "1"), m("b", "2")})
	if dup.OK() || dup.MissingTarget != 1 || dup.MissingSource != 1 ||
		len(dup.OnlySource) != 1 || dup.OnlySource[0] != "1" || len(dup.OnlyTarget) != 1 || dup.OnlyTarget[0] != "2" {
		t.Fatalf("중복과 바뀐 행을 못 갈랐다: %+v", dup)
	}
	var many []pg.RowMark
	for i := range pg.MaxListed + 5 {
		many = append(many, m(strings.Repeat("x", i+1), "k"))
	}
	cut := pg.Compare("t", many, nil)
	if cut.MissingTarget != pg.MaxListed+5 || len(cut.OnlySource) != pg.MaxListed {
		t.Fatalf("늘어놓기 상한: 수 %d · 목록 %d", cut.MissingTarget, len(cut.OnlySource))
	}
}

// 순번: 발급된 최고 번호가 있으면 그 다음부터, 없으면 1 부터 낸다. 대조는 다음 번호가 그 번호보다 커야 맞다.
// RESTART WITH n 뒤의 시퀀스는 last_value = n · is_called = 거짓이다.
func TestSequence(t *testing.T) {
	for _, c := range []struct {
		floor, next int64
	}{{0, 1}, {1, 2}, {41, 42}} {
		restart := pg.Sequence(c.floor)
		if got := pg.NextValue(restart, false); got != c.next {
			t.Errorf("floor %d: RESTART WITH %d 뒤 다음 번호 %d, 기대 %d", c.floor, restart, got, c.next)
		}
		if !(pg.SequenceCheck{Floor: c.floor, Next: c.next}).OK() {
			t.Errorf("floor %d · 다음 %d 가 어긋남으로 나왔다", c.floor, c.next)
		}
	}
	if (pg.SequenceCheck{Floor: 3, Next: 3}).OK() {
		t.Error("발급된 번호를 다시 내는 순번이 맞다고 나왔다")
	}
}

// 칸 묶음의 지문은 그 묶음의 옮길 값으로 정해진다: 지문 칸(snapshot.key)은 KeyDigest 로, 부분 인덱스는 조건 칸이 NULL 인 행만,
// NULL 이 든 행은 묶음 밖이다. 정수 칸만으로 된 묶음은 사전 검사가 재지 않는다(Mergeable).
func TestUniquePrint(t *testing.T) {
	table := func(name string) pg.Table {
		for _, tb := range pg.Tables() {
			if tb.Name == name {
				return tb
			}
		}
		t.Fatalf("표 %s 가 없다", name)
		return pg.Table{}
	}
	row := func(tb pg.Table, kv ...any) []any {
		vals := make([]any, len(tb.Cols))
		for i := 0; i < len(kv); i += 2 {
			vals[tb.Index(kv[i].(string))] = kv[i+1]
		}
		return vals
	}
	snap := table("snapshot")
	pk := snap.Uniques()[0]
	if pk.Name != "snapshot_pkey" || !slices.Equal(pk.Cols, []string{"project", "key"}) {
		t.Fatalf("snapshot 기본키 %+v", pk)
	}
	fp := func(tb pg.Table, u pg.Unique, vals []any) string {
		h, ok := tb.UniquePrint(u, vals)
		if !ok {
			return "밖"
		}
		return fmt.Sprintf("%x", h[:4])
	}
	a := fp(snap, pk, row(snap, "project", "p", "key", "k", "value", "1"))
	if a != fp(snap, pk, row(snap, "project", "p", "key", "k", "value", "2")) ||
		a == fp(snap, pk, row(snap, "project", "q", "key", "k", "value", "1")) ||
		a == fp(snap, pk, row(snap, "project", "p", "key", "k2", "value", "1")) {
		t.Fatal("snapshot 기본키 지문이 기본키 칸만으로 정해지지 않는다")
	}
	d := pg.KeyDigest("k")
	if a == fp(snap, pk, row(snap, "project", "p", "key", d[:])) {
		t.Fatal("지문 칸을 지문으로 재지 않았다")
	}
	if fp(snap, pk, row(snap, "project", "p")) != "밖" || fp(snap, pk, row(snap, "project", "p", "key", []byte("k"))) != "밖" {
		t.Fatal("지문 칸이 글이 아닌 행이 묶음에 들었다")
	}
	hold := table("resource_hold")
	one := hold.Uniques()[1]
	if one.Name != "resource_one_holder" || one.WhereNull != "released_at" {
		t.Fatalf("resource_hold 의 묶음 %+v", hold.Uniques())
	}
	live := row(hold, "project", "p", "resource", "env:db")
	if fp(hold, one, live) == "밖" || fp(hold, one, row(hold, "project", "p", "resource", "env:db", "released_at", "t")) != "밖" {
		t.Fatal("부분 인덱스의 조건 칸을 재지 않았다")
	}
	if hold.Mergeable(hold.Uniques()[0]) || !hold.Mergeable(one) {
		t.Fatal("정수 칸만으로 된 기본키와 글 칸 묶음을 못 갈랐다")
	}
}

// 손으로 적은 기본키 · UNIQUE 칸 묶음(Table.Uniques)이 기준선의 유일 인덱스 전부와 같다: 이름 · 칸(지문 칸은 key_digest) · 부분
// 인덱스 조건. 사전 검사의 겹침 재기(FaultUnique)가 기준선이 거절할 겹침을 빠짐없이 본다. 지금 판이 걷은 표는 걷기 바로 아래 판의
// DB 에서 잰다(catalogDBs).
func TestUniquesMatchTheBaseline(t *testing.T) {
	dbs := catalogDBs(t, openPG(t))
	n := 0
	for _, tb := range pg.Tables() {
		var want, got []string
		for _, u := range tb.Uniques() {
			cols := slices.Clone(u.Cols)
			for i, c := range cols {
				if c == tb.DigestKey {
					cols[i] = c + "_digest"
				}
			}
			pred := ""
			if u.WhereNull != "" {
				pred = "(" + u.WhereNull + " IS NULL)"
			}
			want = append(want, u.Name+" ("+strings.Join(cols, ",")+") "+pred)
		}
		for _, r := range strs(t, dbs[tb.Name], `SELECT c.relname, coalesce(pg_get_expr(i.indpred, i.indrelid), ''),
				(SELECT string_agg(a.attname, ',' ORDER BY k.ord) FROM unnest(i.indkey::int2[]) WITH ORDINALITY AS k(attnum, ord)
				 JOIN pg_attribute a ON a.attrelid = i.indrelid AND a.attnum = k.attnum)
			FROM pg_index i JOIN pg_class c ON c.oid = i.indexrelid
			WHERE i.indisunique AND i.indrelid = format('%I', $1::text)::regclass`, tb.Name) {
			got = append(got, r[0]+" ("+r[2]+") "+r[1])
		}
		slices.Sort(want)
		slices.Sort(got)
		if !slices.Equal(want, got) {
			t.Errorf("%s 의 유일 묶음: 카탈로그 %q, 기준선 %q", tb.Name, want, got)
		}
		n += len(got)
	}
	// 표마다 기본키 하나 + 기준선의 UNIQUE 제약 하나 · 부분 · UNIQUE 인덱스 셋 + 증분 020 의 UNIQUE 제약 셋 · UNIQUE 인덱스 하나
	if n != len(pg.Tables())+8 {
		t.Fatalf("기준선의 유일 인덱스 %d 개, 기대 %d 개", n, len(pg.Tables())+8)
	}
}

// 식별자 칸(Column.Identifier) 표시가 기준선과 맞는다: Postgres 의 유일 인덱스 · FK 에 드는 글 칸은 다 식별자 칸이고(지문 칸은
// key_digest 대신 key), FK 없이 다른 행을 이름으로 가리키는 칸(손 목록)만 더 있다. 이름이 식별자 꼴(id · project · *_id ·
// *_project · dep_*)인 글 칸도 다 식별자 칸이다. 그래서 바꿔 넣은 NUL 이 기본키 · UNIQUE 겹침(FaultUnique)이나 다른 행을 가리키는
// 값을 만들 길이 없다. 지금 판이 걷은 표는 걷기 바로 아래 판의 DB 에서 잰다(catalogDBs).
func TestIdentifierColumnsMatchTheBaseline(t *testing.T) {
	dbs := catalogDBs(t, openPG(t))
	// FK 가 없는 참조 칸: 다른 행(항목 · 작업 · 커밋 · 세션 · 프로젝트)을 이름으로 가리킨다.
	byName := []string{"item_after.dep_item", "item_after.dep_job", "item_after.dep_sha", "item_after.dep_project",
		"pick_eval.project", "pick_eval.session_id", "pick_eval.picked", "judgment_link.target_project",
		"resource_hold.job_id", "job.item_id", "event.project", "event.session_id",
		// 증분 020: 기기 코드 흐름에서 클라이언트가 보낸 옛 machine-id. 없는 기기일 수 있어 FK 가 없다.
		"device_code.machine_hint"}
	inBaseline := map[string]bool{}
	for _, tb := range pg.Tables() {
		for _, r := range strs(t, dbs[tb.Name], `SELECT a.attname FROM pg_index i JOIN pg_attribute a ON a.attrelid = i.indrelid
				AND a.attnum = ANY(i.indkey::int2[]) WHERE i.indisunique AND i.indrelid = format('%I', $1::text)::regclass
			UNION SELECT a.attname FROM pg_constraint c JOIN pg_attribute a ON a.attrelid = c.conrelid AND a.attnum = ANY(c.conkey)
				WHERE c.contype = 'f' AND c.conrelid = format('%I', $1::text)::regclass`, tb.Name) {
			name := r[0]
			if tb.DigestKey != "" && name == tb.DigestKey+"_digest" {
				name = tb.DigestKey
			}
			inBaseline[tb.Name+"."+name] = true
		}
	}
	identName := func(n string) bool {
		return n == "id" || n == "project" || strings.HasSuffix(n, "_id") || strings.HasSuffix(n, "_project") ||
			strings.HasPrefix(n, "dep_")
	}
	var extra []string
	for _, tb := range pg.Tables() {
		for _, u := range tb.Uniques() {
			for _, n := range u.Cols {
				if !tb.Cols[tb.Index(n)].Identifier {
					t.Errorf("%s 의 유일 묶음 %s 의 칸 %s 가 식별자 칸이 아니다", tb.Name, u.Name, n)
				}
			}
		}
		for _, c := range tb.Cols {
			at := tb.Name + "." + c.Name
			if c.Kind != pg.Text {
				continue
			}
			switch {
			case inBaseline[at] && !c.Identifier:
				t.Errorf("%s 는 기준선의 유일 인덱스 · FK 칸인데 식별자 칸이 아니다", at)
			case identName(c.Name) && !c.Identifier:
				t.Errorf("%s 는 식별자 이름인데 식별자 칸이 아니다", at)
			case c.Identifier && !inBaseline[at]:
				extra = append(extra, at)
			}
		}
	}
	if len(inBaseline) == 0 {
		t.Fatal("기준선에서 유일 인덱스 · FK 칸을 하나도 못 읽었다")
	}
	slices.Sort(extra)
	slices.Sort(byName)
	if !slices.Equal(extra, byName) {
		t.Errorf("기준선 밖의 식별자 칸 %q, 기대(FK 없는 참조 칸) %q", extra, byName)
	}
}

// 칸 하나를 통째로 거절하는 갈래는 행 좌표 그대로고, JSON 글 하나를 거절한 갈래(짝 없는 서로게이트 · 키의 U+0000)는 그 글의
// 자리를 덧붙인다 - 큰 문서에서 고칠 글을 찾게.
func TestFaultLabelPointsAtTheRefusedString(t *testing.T) {
	text := pg.Column{Name: "c", Kind: pg.Text}
	doc := pg.Column{Name: "c", Kind: pg.Text, JSON: true}
	for _, c := range []struct {
		col  pg.Column
		v    any
		f    pg.Fault
		want string
	}{
		{doc, `{"a":{"b\u0000":1}}`, pg.FaultJSONKeyNUL, `id=1 JSON "/a/b\x00"`},
		{doc, []byte(`[0,{"x":"\udc00"}]`), pg.FaultJSONSurrogate, `id=1 JSON "/1/x"`},
		{doc, `{"a/b":{"~\u0000":1}}`, pg.FaultJSONKeyNUL, `id=1 JSON "/a~1b/~0\x00"`},
		{doc, "[", pg.FaultJSON, `id=1`},
		{text, "a\x00", pg.FaultIdentNUL, `id=1`},
		{text, "\xff", pg.FaultUTF8, `id=1`},
	} {
		if got := pg.FaultLabel("id=1", c.col, c.v, c.f); got != c.want {
			t.Errorf("FaultLabel(%q, %s) = %q, 기대 %q", c.v, c.f, got, c.want)
		}
	}
}

// jsonb 는 이관이 바꿔 넣는 JSON(\u0000)과 거절하는 JSON(짝 없는 서로게이트)을 둘 다 거절하고, 바꿔 넣은 문서 · 짝 맞은
// 서로게이트는 받는다. JSON 칸은 Postgres 에서 text 지만 jsonb 로 읽는 질의가 있어, 그 하나가 남의 행에 든 것이라도 질의가 통째로
// 죽는다 - 그래서 Cell 이 jsonb 가 거절할 문서를 그대로 옮기지 않는다.
func TestJSONBRefusesWhatImportRewritesOrRefuses(t *testing.T) {
	db := openPG(t)
	doc := pg.Column{Name: "j", Kind: pg.Text, JSON: true}
	for in, jsonb := range map[string]bool{
		`["\u0000"]`: false, `{"\u0000":1}`: false, `["\ud800"]`: false, `["\udc00"]`: false,
		`["\\x00"]`: true, `["\ud83d\ude00"]`: true, `["\\u0000"]`: true,
	} {
		var out string
		err := db.QueryRow(`SELECT ($1::text)::jsonb::text`, in).Scan(&out)
		if (err == nil) != jsonb {
			t.Errorf("jsonb(%s): 받음 %v(%v), 기대 %v", in, err == nil, err, jsonb)
		}
		got, fault, rw := pg.Cell(doc, in)
		if jsonb != (fault == "" && rw == "") {
			t.Errorf("Cell(%s) = (%s, %q, %q) - jsonb 가 거절할 문서를 그대로 옮기거나 받는 문서를 건드렸다", in, got, fault, rw)
		}
		if rw != "" {
			if err := db.QueryRow(`SELECT ($1::text)::jsonb::text`, got).Scan(&out); err != nil {
				t.Errorf("바꿔 넣은 %s 를 jsonb 가 거절한다: %v", got, err)
			}
		}
	}
}

// INSERT 는 identity 가 있는 표에만 OVERRIDING SYSTEM VALUE 를 붙이고, 행마다 칸 수만큼 자리표시를 둔다. 칸 이름은
// Postgres 쪽 SelectSQL 과 같다 - item_after 의 seq 도 rowid 로 바뀌지 않고 제 이름이다.
func TestInsertSQL(t *testing.T) {
	for _, tb := range pg.Tables() {
		q := tb.InsertSQL(3)
		_, id := tb.Identity()
		if strings.Contains(q, "OVERRIDING SYSTEM VALUE") != id {
			t.Errorf("%s: identity %v 인데 %q", tb.Name, id, q)
		}
		if n := strings.Count(q, "?"); n != 3*len(tb.Cols) {
			t.Errorf("%s: 자리표시 %d, 기대 %d", tb.Name, n, 3*len(tb.Cols))
		}
		cols := strings.TrimPrefix(tb.SelectSQL(false), "SELECT ")
		cols = strings.TrimSuffix(cols, " FROM "+tb.Name)
		if !strings.HasPrefix(q, "INSERT INTO "+tb.Name+" ("+cols+")") {
			t.Errorf("%s: 넣는 칸이 읽는 칸(%s)과 다르다: %q", tb.Name, cols, q)
		}
	}
	after := pg.Tables()[slices.IndexFunc(pg.Tables(), func(tb pg.Table) bool { return tb.Name == "item_after" })]
	if q := after.InsertSQL(1); strings.Contains(q, "rowid") {
		t.Errorf("item_after INSERT 에 rowid 가 있다: %q", q)
	}
}

// InsertSQL 을 부르는(가리키는) 자리는 이관(store 의 copyTables) 하나다. 그 함수의
// Postgres 쪽 INSERT 는 identity 칸에 옛 번호를 넣는 구절(OVERRIDING SYSTEM VALUE)을 붙이는데, 그 구절이 이 패키지 안에
// 있어서 서버 코드의 OVERRIDING 을 훑는 시험(TestServerCodeNeverOverridesIdentity)이 앱 코드의 호출을 못 본다. 그래서
// 부르는 자리를 소스에서 잠근다.
// 함수 값으로 넘기는 자리(`f := t.InsertSQL`)와 패키지 수준 초기화도 센다.
func TestInsertSQLIsCalledOnlyByTheImport(t *testing.T) {
	root, err := filepath.Abs("../../..") // server 모듈 뿌리
	if err != nil {
		t.Fatal(err)
	}
	fset := token.NewFileSet()
	var got []string
	scanned := 0
	err = filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		switch {
		case err != nil:
			return err
		case d.IsDir() || !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go"):
			return nil
		}
		f, err := parser.ParseFile(fset, path, nil, 0)
		if err != nil {
			return err
		}
		scanned++
		rel, _ := filepath.Rel(root, path)
		for _, decl := range f.Decls {
			where := "(패키지 수준)"
			if fn, ok := decl.(*ast.FuncDecl); ok {
				where = fn.Name.Name
			}
			ast.Inspect(decl, func(n ast.Node) bool {
				if sel, ok := n.(*ast.SelectorExpr); ok && sel.Sel.Name == "InsertSQL" {
					got = append(got, filepath.ToSlash(rel)+" "+where)
				}
				return true
			})
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if scanned < 50 {
		t.Fatalf("훑은 Go 파일이 %d 개다 - 뿌리(%s)를 잘못 잡았다", scanned, root)
	}
	slices.Sort(got)
	if want := []string{"internal/store/importsqlite.go copyTables"}; !slices.Equal(got, want) {
		t.Errorf("InsertSQL(OVERRIDING SYSTEM VALUE 를 붙인 INSERT)을 부르는 자리가 다르다\n 얻음 %v\n 기대 %v", got, want)
	}
}

// 옮기지 않는 표는 이름이 정확히 맞아야 한다 - judgment_fts 로 시작하는 다른 표는 옮긴다(모르는 표면 이관이 거절한다).
func TestLeftBehindIsExact(t *testing.T) {
	for name, want := range map[string]bool{
		"schema_version": true, "sqlite_sequence": true, "sqlite_stat1": true,
		"judgment_fts": true, "judgment_fts_data": true, "judgment_fts_idx": true, "judgment_fts_docsize": true,
		"judgment_fts_config":  true,
		"judgment_fts_content": false, "judgment_fts2": false, "judgment_ftsx": false, "judgment": false, "schema_versions": false,
	} {
		if got := pg.LeftBehind(name); got != want {
			t.Errorf("LeftBehind(%q) = %v, 기대 %v", name, got, want)
		}
	}
}

// 「인덱스만 더한 증분」 판정(IndexOnly)은 `CREATE INDEX <이름> ON …` 문장만 받는다: 주석 줄 · 빈 줄은 건너뛰고, 이름을 적힌 순서로
// 낸다. 아래 판의 원장이 받던 행을 거절하는 것(UNIQUE), 트랜잭션 안에서 못 도는 것(CONCURRENTLY), 내림이 남의 인덱스를 지우게 되는 것
// (IF NOT EXISTS), 모르는 꼴(따옴표 이름 · 줄 끝 주석 · 다른 문장)은 「인덱스만」이 아니다.
func TestIndexOnly(t *testing.T) {
	for _, c := range []struct {
		name string
		sql  string
		want []string
	}{
		{"하나", "-- 머리말\n\nCREATE INDEX a_by_x ON a(x);\n", []string{"a_by_x"}},
		{"둘", "CREATE INDEX a_by_x ON a(x);\ncreate index b_by_y on b (y, id);", []string{"a_by_x", "b_by_y"}},
		{"여러 줄", "CREATE INDEX a_by_x\n  ON a(x, y);", []string{"a_by_x"}},
		{"빈 증분", "-- 주석만\n", nil},
		{"UNIQUE", "CREATE UNIQUE INDEX a_by_x ON a(x);", nil},
		{"CONCURRENTLY", "CREATE INDEX CONCURRENTLY a_by_x ON a(x);", nil},
		{"IF NOT EXISTS", "CREATE INDEX IF NOT EXISTS a_by_x ON a(x);", nil},
		{"따옴표 이름", `CREATE INDEX "A" ON a(x);`, nil},
		{"줄 끝 주석", "CREATE INDEX a_by_x ON a(x); -- 끝", nil},
		{"다른 문장이 섞였다", "CREATE INDEX a_by_x ON a(x);\nALTER TABLE a ADD COLUMN z text;", nil},
		{"표 만들기", "CREATE TABLE a(x text);", nil},
		{"이름 없는 인덱스", "CREATE INDEX ON a(x);", nil},
	} {
		got, ok := pg.IndexOnly(c.sql)
		if wantOK := c.want != nil; ok != wantOK || !slices.Equal(got, c.want) {
			t.Errorf("%s: IndexOnly = %v, %v(기대 %v, %v)", c.name, got, ok, c.want, wantOK)
		}
	}
}

// 이관 판 범위는 ImportFloor · ImportCeiling 에서 온다: 이관 판에서 아래로(원본 · 대상) 인덱스만 더한 증분을, 위로(대상만) 받는 꼴의
// 증분(ShapeOf - 더하기 · 명시 폐기)을 따라 닿는 판이고 기준선 아래로는 안 간다. 지금 이관 판 22 의 증분이 표를 바꿨으므로 바닥은 이관
// 판이다 - 그 아래 021 · 020 도 표 · 칸을 더했고 019 만 인덱스를 더했다. 그 위 023 은 인덱스만(사람 차례 기록의 항목 인덱스), 024 는
// 이관 밖 새 표만(서브 프로젝트), 025 · 026 · 027 은 NULL 칸만(항목 고정 · 개정 행 고정 셈, 세션의 띄운 자리 · 사람이 연 세션, 항목의
// 부모) 더했고, 028 · 029 는 이관 밖 새 표만(서버 보드 저장된 보기, 알림 원장), 030 은 NULL 칸만(세션의 띄움 기록), 031 · 032 · 033 ·
// 034 · 036 은 이관 밖 새 표만(기기 점유 · 기기 세션 관측 · 알림 시도, 첨부, 기기 관측, 서버 비밀, 대화 관측), 035 는 NULL 칸만(물은
// 대화의 묶음), 037 은 인덱스만(대화로 세션 찾기) 더했고, 038 은 명시 폐기 표 하나(session_inbox)만 지웠고, 039 는 인덱스만(넘기기 기록을 항목으로
// 찾기) 더했고, 040 은 NULL 칸만(카드를 만든 대화), 041 은 이관 밖 새 표만(대화의 띄움 관측), 042 는 인덱스만(채팅 답 후보 기록을 항목으로 찾기), 043 은 이관 밖 새 표만(보드 답의 전달 상태), 044 는 인덱스만(채팅 답 재확인 기록을 항목으로 찾기), 045 는 인덱스만(세션 카드의 대화 표지 · 채팅 답 엇갈림 찾기), 046 은 이관 밖 새 표와 기존 표 claim 의 색인(대화 창의 증표 · 방문, 살아 있는 선점의 세션 색인)만 더했고, 047 은 명시 잠금 규칙의 칸만 잠그고 빈 대상에서는 아무것도 안 바꾸고(pg.LockOf), 048 · 049 는 이관 밖 새 표만(프로젝트 저장소 지문 · 작업자 run 표시), 050 은 인덱스만(ok 로 닫힌 랜딩 줄 행 찾기) 더했으므로 대상의 꼭대기는 50 이다.
// 아래쪽은 새 표 증분을 건너지 않는다.
func TestImportFloorFollowsTheIndexOnlySteps(t *testing.T) {
	top := pg.Steps[len(pg.Steps)-1].To
	if got := pg.ImportFloor(); got != pg.ImportVersion || pg.ImportCeiling() != top || top != 50 || pg.BaselineVersion != 18 {
		t.Fatalf("ImportFloor = %d · ImportCeiling = %d(기준선 %d, 이관 판 %d, 꼭대기 증분 %d) - 바닥은 이관 판, 꼭대기는 50 이어야 한다",
			got, pg.ImportCeiling(), pg.BaselineVersion, pg.ImportVersion, top)
	}
	for _, c := range []struct {
		v              int
		source, target bool
	}{
		{pg.BaselineVersion, false, false},
		{pg.ImportVersion - 1, false, false},
		{pg.ImportVersion, true, true},
		{pg.ImportVersion + 1, false, true}, // SQLite 에는 이 판이 없다 - Postgres 원장만 인덱스를 얹고 받는다
		{pg.ImportCeiling() + 1, false, false},
	} {
		if got := pg.Transferable(c.v, false); got != c.source {
			t.Errorf("Transferable(%d, 원본) = %v(기대 %v)", c.v, got, c.source)
		}
		if got := pg.Transferable(c.v, true); got != c.target {
			t.Errorf("Transferable(%d, 대상) = %v(기대 %v)", c.v, got, c.target)
		}
	}
	for _, s := range pg.Steps {
		_, ok := pg.IndexOnly(s.SQL)
		if want := s.To == 19 || s.To == 23 || s.To == 37 || s.To == 39 || s.To == 42 || s.To == 44 || s.To == 45 || s.To == 50; ok != want {
			t.Errorf("증분 %d(%s)의 「인덱스만」 판정이 %v 다(기대 %v)", s.To, s.Name, ok, want)
		}
		_, fresh := pg.NewTablesOnly(s.SQL)
		if want := s.To == 21 || s.To == 24 || s.To == 28 || s.To == 29 || s.To == 31 || s.To == 32 || s.To == 33 || s.To == 34 || s.To == 36 || s.To == 41 || s.To == 43 || s.To == 48 || s.To == 49; fresh != want { // 021 은 이관 판 아래라 옮기는 표다(바닥은 그것을 안 건넌다)
			t.Errorf("증분 %d(%s)의 「새 표만」 판정이 %v 다(기대 %v)", s.To, s.Name, fresh, want)
		}
		_, _, cols := pg.NewColumnsOnly(s.SQL, s.To)
		if want := s.To == 25 || s.To == 26 || s.To == 27 || s.To == 30 || s.To == 35 || s.To == 40; cols != want { // 022 는 칸을 더했지만 이관 판(옮기는 칸)이고 채움 · 기본값이 있다
			t.Errorf("증분 %d(%s)의 「NULL 칸만」 판정이 %v 다(기대 %v)", s.To, s.Name, cols, want)
		}
	}

	// 규칙 자체는 지금 목록과 떼어 잰다: 꼭대기에서 아래로 인덱스만 더한 증분만 거스르고, 표를 바꾼 증분 · 빈칸 · 기준선에서 선다.
	idx := func(to int) pg.Step { return pg.Step{To: to, SQL: "CREATE INDEX x" + fmt.Sprint(to) + " ON a(x);"} }
	tbl := func(to int) pg.Step {
		return pg.Step{To: to, SQL: "ALTER TABLE a ADD COLUMN y" + fmt.Sprint(to) + " text;"}
	}
	fresh := func(to int) pg.Step { return pg.Step{To: to, SQL: "CREATE TABLE n" + fmt.Sprint(to) + " (x text);"} }
	for _, c := range []struct {
		name      string
		steps     []pg.Step
		top, want int
	}{
		{"인덱스 하나", []pg.Step{idx(19)}, 19, 18},
		{"표를 바꾼 꼭대기", []pg.Step{tbl(19)}, 19, 19},
		{"인덱스 둘", []pg.Step{idx(19), idx(20)}, 20, 18},
		{"인덱스 위의 표", []pg.Step{idx(19), tbl(20)}, 20, 20},
		{"표 위의 인덱스", []pg.Step{tbl(19), idx(20)}, 20, 19},
		{"새 표는 아래로 안 건넌다", []pg.Step{idx(19), fresh(20)}, 20, 20},
		{"꼭대기가 목록보다 낮다", []pg.Step{idx(19), tbl(20)}, 19, 18},
		{"빈칸", []pg.Step{idx(19), idx(21)}, 21, 20},
		{"증분 없음", nil, 18, 18},
	} {
		if got := pg.FloorOf(c.steps, c.top, 18); got != c.want {
			t.Errorf("%s: 바닥 %d(기대 %d)", c.name, got, c.want)
		}
	}

	// 꼭대기 규칙도 떼어 잰다: 이관 판에서 위로 더하기만 한 증분과 명시 폐기 증분만 따르고, 표를 바꾼 증분 · 빈칸에서 선다. 이관 판
	// 아래 증분은 보지 않는다. 새 표 · NULL 칸 갈래는 이관 판 위의 증분만 받는다(그 아래의 새 표 · 칸은 SQLite 에도 있어 옮기는 것이다).
	// 폐기 갈래는 폐기 규칙의 판 · 표 한 쌍(38 · session_inbox)의 `DROP TABLE` 한 문장만 받는다.
	col := func(to int) pg.Step {
		return pg.Step{To: to, SQL: "ALTER TABLE item ADD COLUMN z" + fmt.Sprint(to) + " text;"}
	}
	dflt := func(to int) pg.Step {
		return pg.Step{To: to, SQL: "ALTER TABLE item ADD COLUMN z" + fmt.Sprint(to) + " text DEFAULT 'a';"}
	}
	drop := func(to int, sql string) pg.Step { return pg.Step{To: to, SQL: sql} }
	iv := pg.ImportVersion
	for _, c := range []struct {
		name       string
		steps      []pg.Step
		base, want int
	}{
		{"위 증분 없음", []pg.Step{tbl(iv - 1), tbl(iv)}, iv, iv},
		{"인덱스 하나", []pg.Step{tbl(iv), idx(iv + 1)}, iv, iv + 1},
		{"인덱스 둘", []pg.Step{tbl(iv), idx(iv + 1), idx(iv + 2)}, iv, iv + 2},
		{"인덱스 위의 표", []pg.Step{tbl(iv), idx(iv + 1), tbl(iv + 2)}, iv, iv + 1},
		{"표가 바로 위", []pg.Step{tbl(iv), tbl(iv + 1), idx(iv + 2)}, iv, iv},
		{"빈칸", []pg.Step{tbl(iv), idx(iv + 2)}, iv, iv},
		{"아래 인덱스는 안 본다", []pg.Step{idx(iv - 1), tbl(iv)}, iv, iv},
		{"새 표 하나", []pg.Step{tbl(iv), fresh(iv + 1)}, iv, iv + 1},
		{"인덱스 위의 새 표", []pg.Step{tbl(iv), idx(iv + 1), fresh(iv + 2)}, iv, iv + 2},
		{"새 표 위의 표", []pg.Step{tbl(iv), fresh(iv + 1), tbl(iv + 2)}, iv, iv + 1},
		{"NULL 칸 하나", []pg.Step{tbl(iv), col(iv + 1)}, iv, iv + 1},
		{"새 표 위의 NULL 칸", []pg.Step{tbl(iv), fresh(iv + 1), col(iv + 2)}, iv, iv + 2},
		{"기본값 칸에서 선다", []pg.Step{tbl(iv), dflt(iv + 1), idx(iv + 2)}, iv, iv},
		{"이관 판 아래 인덱스는 따른다", []pg.Step{tbl(iv - 2), idx(iv - 1)}, iv - 2, iv - 1},
		{"이관 판 아래 새 표는 안 따른다", []pg.Step{tbl(iv - 2), fresh(iv - 1)}, iv - 2, iv - 2},
		{"이관 판 아래 NULL 칸은 안 따른다", []pg.Step{tbl(iv - 2), col(iv - 1)}, iv - 2, iv - 2},
		{"폐기 규칙의 표 하나를 지운 증분", []pg.Step{tbl(37), drop(38, "DROP TABLE session_inbox;")}, 37, 38},
		{"폐기 위의 인덱스", []pg.Step{tbl(37), drop(38, "DROP TABLE session_inbox;"), idx(39)}, 37, 39},
		{"다른 표를 지운 038 에서 선다", []pg.Step{tbl(37), drop(38, "DROP TABLE item;"), idx(39)}, 37, 37},
		{"문장이 더 붙은 038 에서 선다", []pg.Step{tbl(37), drop(38, "DROP TABLE session_inbox;\nCREATE INDEX x ON item(id);")}, 37, 37},
		{"다른 판의 같은 DROP 에서 선다", []pg.Step{tbl(37), idx(38), drop(39, "DROP TABLE session_inbox;")}, 37, 38},
	} {
		if got := pg.CeilingOf(c.steps, c.base); got != c.want {
			t.Errorf("%s: 꼭대기 %d(기대 %d)", c.name, got, c.want)
		}
	}
}

// 비밀 칸 표시(Column.Secret)는 이름이 `_hash` 로 끝나는 칸 전부이고 그것뿐이다 - 암호 지문 · 토큰 · 쿠키 · 기기 코드 · 재설정
// 링크의 sha256.
// 새 해시 칸이 표시 없이 들어오면 그 원값이 행 좌표 · 오류 · 바꾼 칸 기록으로 나간다.
func TestSecretColumnsAreTheHashColumns(t *testing.T) {
	var marked, hashes []string
	for _, tb := range pg.Tables() {
		for _, c := range tb.Cols {
			if c.Secret {
				marked = append(marked, tb.Name+"."+c.Name)
			}
			if strings.HasSuffix(c.Name, "_hash") {
				hashes = append(hashes, tb.Name+"."+c.Name)
			}
		}
	}
	want := []string{"account.password_hash", "invite.token_hash", "machine.token_hash", "web_session.id_hash",
		"password_reset.token_hash", "device_code.code_hash"}
	if !slices.Equal(marked, hashes) || len(marked) != len(want) {
		t.Fatalf("비밀 칸 %v, `_hash` 칸 %v (기대 %v)", marked, hashes, want)
	}
	for _, w := range want {
		if !slices.Contains(marked, w) {
			t.Errorf("%s 가 비밀 칸이 아니다", w)
		}
	}
}

// 행 좌표는 비밀 키 칸을 원값 대신 지문으로 적고, 그 밖의 칸은 원값 그대로다. 지문은 같은 값이면 같고, 원값의 어떤 조각도 싣지
// 않는다. 대조의 행 지문(Mark 의 Hash)은 원값으로 잰다 - 키가 같고 내용이 다른 두 행은 지문이 다르다.
func TestRowLabelsFingerprintSecretKeys(t *testing.T) {
	var ws pg.Table
	for _, tb := range pg.Tables() {
		if tb.Name == "web_session" {
			ws = tb
		}
	}
	const raw = "9f86d081884c7d659a2feaa0c55ad015a3bf4f1b2b0b822cd15d6c15b0f00a08"
	row := []any{raw, "a1", "t", "t", "t", nil}
	m := ws.Mark(row)
	if want := "id_hash=" + pg.SecretMark(raw); m.Key != want || strings.Contains(m.Key, raw[:12]) {
		t.Fatalf("web_session 행 좌표 %q, 기대 %q", m.Key, want)
	}
	if got := pg.SecretMark(raw); !strings.HasPrefix(got, "sha256:") || len(got) != len("sha256:")+12 || got != pg.SecretMark([]byte(raw)) {
		t.Fatalf("지문 꼴 %q", got)
	}
	sum := sha256.Sum256([]byte(raw))
	if got := pg.SecretDigest(raw); got != "sha256:"+hex.EncodeToString(sum[:]) || got != pg.SecretDigest([]byte(raw)) ||
		!strings.HasPrefix(got, pg.SecretMark(raw)) {
		t.Fatalf("전체 지문 꼴 %q - 「sha256:」 뒤 sha256 전부여야 하고 12자 지문이 그 앞부분이어야 한다", got)
	}
	other := slices.Clone(row)
	other[5] = "ua"
	if o := ws.Mark(other); o.Key != m.Key || o.Hash == m.Hash {
		t.Fatalf("키가 같고 내용이 다른 행: 좌표 %q · %q, 행 지문이 같다 %v", m.Key, o.Key, o.Hash == m.Hash)
	}
	if got := pg.CoordLabel(nil, raw); got != pg.LabelValue(raw) || !strings.Contains(got, raw) {
		t.Fatalf("칸을 모르는 좌표는 원값 꼴이어야 한다: %q", got)
	}
	if got := pg.CoordLabel(&ws.Cols[1], "a1"); got != `"a1"` {
		t.Fatalf("비밀 아닌 칸의 좌표 %q", got)
	}
}

// 비밀 칸의 NUL 은 바꿔 넣지 않고 거절한다 - 바꾸면 바꾼 칸 기록이 그 원래 바이트를 담는다. 비밀이 아닌 자유 글(user_agent)은
// 바꿔 넣는다.
func TestSecretColumnsRefuseNUL(t *testing.T) {
	for _, tb := range pg.Tables() {
		for _, c := range tb.Cols {
			_, fault, rw := pg.Cell(c, "a\x00b")
			switch {
			case c.Secret && (fault != pg.FaultSecretNUL || rw != ""):
				t.Errorf("비밀 칸 %s.%s 의 NUL: 거절 %q · 바꿈 %q", tb.Name, c.Name, fault, rw)
			case tb.Name == "web_session" && c.Name == "user_agent" && rw != pg.RewriteNUL:
				t.Errorf("web_session.user_agent 의 NUL 을 바꿔 넣지 않았다: 거절 %q · 바꿈 %q", fault, rw)
			}
		}
	}
}

// 불리언 칸(Bool - 이관 판 위 증분이 더한 칸에만 온다)의 저장 갈래는 Go 의 bool 하나다: 글 · 정수 · 바이트는 FaultStorage 이고, bool 은
// 다른 종류 칸에서 FaultStorage 다. NULL 은 NULL 칸이라 지나간다. 글 칸으로 새어 지나가면 칸 관문 · 대조가 「참」 글을 불리언으로 받는다.
func TestBoolCellStorage(t *testing.T) {
	b := pg.Column{Name: "bb", Kind: pg.Bool}
	for _, c := range []struct {
		name  string
		col   pg.Column
		v     any
		fault pg.Fault
	}{
		{"참", b, true, ""},
		{"거짓", b, false, ""},
		{"NULL", b, nil, ""},
		{"글", b, "true", pg.FaultStorage},
		{"정수", b, int64(1), pg.FaultStorage},
		{"바이트", b, []byte("t"), pg.FaultStorage},
		{"글 칸의 bool", pg.Column{Name: "t", Kind: pg.Text}, true, pg.FaultStorage},
		{"수 칸의 bool", pg.Column{Name: "n", Kind: pg.Int}, false, pg.FaultStorage},
	} {
		for name, f := range map[string]func(pg.Column, any) (any, pg.Fault, pg.Rewrite){"Cell": pg.Cell, "SettledCell": pg.SettledCell} {
			if _, got, _ := f(c.col, c.v); got != c.fault {
				t.Errorf("%s %s: 거절 %q(기대 %q)", name, c.name, got, c.fault)
			}
		}
	}
	if pg.Bool.String() != "boolean" {
		t.Fatalf("Bool.String() = %q", pg.Bool.String())
	}
}
