package store

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/kweiza/flightdeck/internal/model"
	"github.com/kweiza/flightdeck/internal/store/pg"
)

// 증분 025(항목의 서브 프로젝트 고정 칸 · 정의 지우기의 고정 셈 칸)를 잠근다: 더하는 것이 칸 셋 · 그 CHECK 셋 · 부분 색인 하나뿐이고,
// 내림은 그 칸이 모두 NULL 이고 남이 칸에 건 것이 없을 때만 한 트랜잭션으로 지우며, 이관 · 대조는 판 25 대상의 칸이 증분이 만든 모양
// 그대로 모두 NULL 인지를 잰다. 고정 쓰기 길 · 읽기 화면은 다음 커밋의 몫이라 여기서는 칸을 SQL 로 채운다.

// setRevision 은 이름 name 의 범위를 정하는 set 개정이다(ackRevision 위).
func setRevision(name string) model.SubprojectRevision {
	r := ackRevision()
	r.Op, r.Name, r.BaseSHA, r.BaseTop = model.SubprojectSet, name, "", nil
	return r
}

// rmRevision 은 이름 name 의 정의를 지우는 rm 개정이다(앞 범위 before).
func rmRevision(name string, before []string) model.SubprojectRevision {
	r := setRevision(name)
	r.Op, r.Before = model.SubprojectRm, before
	return r
}

// catalogDiff 는 두 카탈로그 한 줄 목록의 차이다(b 에만 있는 줄, a 에만 있는 줄 - 둘 다 정렬).
func catalogDiff(a, b []string) (added, removed []string) {
	for _, l := range b {
		if !slices.Contains(a, l) {
			added = append(added, l)
		}
	}
	for _, l := range a {
		if !slices.Contains(b, l) {
			removed = append(removed, l)
		}
	}
	slices.Sort(added)
	slices.Sort(removed)
	return added, removed
}

// 판 24 → 25 의 카탈로그 차이는 증분 025 가 더한 것뿐이다: 칸 셋(NULL · 기본값 없음) · 그 CHECK 셋(카탈로그의 이름 · 꼴 그대로) ·
// 부분 색인 하나. 다른 칸 · 제약 · 색인 · 트리거 · 권한은 그대로다 - 증분이 옛 것을 안 고친다.
func TestMigration025AddsOnlyThePinColumns(t *testing.T) {
	_, s24 := ledgerAtVersion(t, 24)
	_, s25 := ledgerAtVersion(t, 25)
	added, removed := catalogDiff(catalogSnapshot(t, s24), catalogSnapshot(t, s25))
	want := []string{"idx CREATE INDEX item_by_subproject_pin ON public.item USING btree (project, subproject_pin) WHERE (subproject_pin IS NOT NULL)"}
	for _, c := range pg.PGOnlyColumnsAt(25) {
		want = append(want, "col "+c.Table+"."+c.Col.Name+" "+c.Col.Kind.String()+" YES ", "con "+c.Table+" "+c.Check+" "+c.CheckDef)
	}
	slices.Sort(want)
	if len(removed) != 0 || !slices.Equal(added, want) {
		t.Fatalf("증분 025 의 카탈로그 차이가 다르다:\n더함 %q\n지움 %q\n기대 %q", added, removed, want)
	}
	if n := pgCount(t, s25, `SELECT count(*) FROM schema_version WHERE version = 25`); n != 1 {
		t.Fatalf("판 25 행이 %d 개다", n)
	}
}

// 판 25 원장은 더한 칸이 **모두 NULL 이고** 남이 그 칸에 건 것이 없을 때만 24 로 내린다: 내리면 칸 · 제약 · 부분 색인과 판 25 행만
// 사라지고 모양이 갓 깐 판 24 원장과 같으며(항목 · 고정 없는 개정은 그대로), 다시 올리면 처음 판 25 와 같다. 빈 원장은 한 번에 23
// 까지 내린다. 고정 하나 · rm 개정의 셈 하나 · 남이 칸에 건 색인 · 제약 · 뷰가 있으면 아무것도 안 바꾸고 그것을 대고 거절한다.
func TestMigrateDownDropsOnlyNullPinColumns(t *testing.T) {
	ctx := context.Background()
	_, fresh24 := ledgerAtVersion(t, 24)
	want24 := catalogSnapshot(t, fresh24)
	_, fresh23 := ledgerAtVersion(t, 23)
	want23 := catalogSnapshot(t, fresh23)

	path, s := ledgerAtVersion(t, 25)
	at25 := catalogSnapshot(t, s)
	seed(t, s, "p")
	subprojectAccount(t, s, "a1")
	mustItem(t, s, "p", "i1")
	reviseSubproject(t, s, "p", setRevision("board"), []string{"board"})     // set 개정의 고정 셈은 NULL 이다
	reviseSubproject(t, s, "p", rmRevision("board", []string{"board"}), nil) // 고정 없는 이름의 rm 도 셈을 안 남긴다(NULL)
	reviseSubproject(t, s, "p", setRevision("board"), []string{"board"})
	if err := MigrateTo(ctx, path, 24, quietLog()); err != nil {
		t.Fatalf("고정 없는 25→24 내림(고정 0 인 rm 이력이 있다): %v", err)
	}
	if got := catalogSnapshot(t, s); !slices.Equal(got, want24) {
		added, removed := catalogDiff(want24, got)
		t.Fatalf("25→24 내린 원장이 갓 깐 판 24 와 다르다: 더함 %q 지움 %q", added, removed)
	}
	if v, items, revs := pgCount(t, s, `SELECT max(version) FROM schema_version`), pgCount(t, s, `SELECT count(*) FROM item`),
		pgCount(t, s, `SELECT count(*) FROM project_subproject_revision`); v != 24 || items != 1 || revs != 3 {
		t.Fatalf("내린 뒤 판 %d · 항목 %d · 개정 %d(기대 24 · 1 · 3)", v, items, revs)
	}
	if err := raiseLedger(t, path, 25, nil); err != nil {
		t.Fatalf("24→25 다시 올리기: %v", err)
	}
	if got := catalogSnapshot(t, s); !slices.Equal(got, at25) {
		added, removed := catalogDiff(at25, got)
		t.Fatalf("다시 올린 판 25 가 처음과 다르다: 더함 %q 지움 %q", added, removed)
	}

	emptyPath, empty := ledgerAtVersion(t, 25)
	if err := MigrateTo(ctx, emptyPath, 23, quietLog()); err != nil {
		t.Fatalf("빈 원장의 25→23 내림: %v", err)
	}
	if got := catalogSnapshot(t, empty); !slices.Equal(got, want23) {
		added, removed := catalogDiff(want23, got)
		t.Fatalf("25→23 내린 원장이 갓 깐 판 23 과 다르다: 더함 %q 지움 %q", added, removed)
	}

	for _, c := range []struct {
		name  string
		spoil func(t *testing.T, s *Store)
		want  []string
	}{
		{"고정 하나", func(t *testing.T, s *Store) {
			seed(t, s, "p")
			mustItem(t, s, "p", "i1")
			pgExec(t, s, `UPDATE item SET subproject_pin = 'board' WHERE project = 'p' AND id = 'i1'`)
		}, []string{"증분 25", "item.subproject_pin 1행", "그 값을 잃는다"}},
		{"고정을 푼 rm 개정의 셈", func(t *testing.T, s *Store) {
			seed(t, s, "p")
			subprojectAccount(t, s, "a1")
			mustItem(t, s, "p", "i1")
			reviseSubproject(t, s, "p", setRevision("board"), []string{"board"})
			pgExec(t, s, `UPDATE item SET subproject_pin = 'board' WHERE project = 'p' AND id = 'i1'`)
			reviseSubproject(t, s, "p", rmRevision("board", []string{"board"}), nil)
			pgExec(t, s, `UPDATE item SET subproject_pin = NULL WHERE project = 'p' AND id = 'i1'`) // 카드 고정은 풀어도 개정 행의 셈은 남는다
		}, []string{"project_subproject_revision.pinned_open 1행", "project_subproject_revision.pinned_closed 1행"}},
		{"같은 이름 · 다른 정의의 색인", func(t *testing.T, s *Store) {
			pgExec(t, s, `DROP INDEX item_by_subproject_pin`)
			pgExec(t, s, `CREATE INDEX item_by_subproject_pin ON item(subproject_pin) WHERE subproject_pin IS NOT NULL`)
		}, []string{"item_by_subproject_pin(지금", "남의 인덱스를 지우지 않는다"}},
		{"같은 이름 · 다른 표의 색인", func(t *testing.T, s *Store) {
			pgExec(t, s, `DROP INDEX item_by_subproject_pin`)
			pgExec(t, s, `CREATE INDEX item_by_subproject_pin ON item_after(project)`)
		}, []string{"item_by_subproject_pin(지금", "ON public.item_after"}},
		{"같은 이름 · 다른 정의의 제약", func(t *testing.T, s *Store) {
			pgExec(t, s, `ALTER TABLE project_subproject_revision DROP CONSTRAINT project_subproject_revision_pinned_open`)
			pgExec(t, s, `ALTER TABLE project_subproject_revision ADD CONSTRAINT project_subproject_revision_pinned_open
				CHECK (pinned_open IS NULL OR rev > 0)`)
		}, []string{"project_subproject_revision_pinned_open", "말없이"}},
		{"같은 이름 · 칸을 안 보는 제약", func(t *testing.T, s *Store) { // 칸 의존 재기에 안 걸린다 - 표 + 이름으로 찾아야 잡힌다
			pgExec(t, s, `ALTER TABLE project_subproject_revision DROP CONSTRAINT project_subproject_revision_pinned_open`)
			pgExec(t, s, `ALTER TABLE project_subproject_revision ADD CONSTRAINT project_subproject_revision_pinned_open CHECK (rev > 0)`)
		}, []string{"project_subproject_revision.project_subproject_revision_pinned_open(지금", "CHECK ((rev > 0))", "부딪힌다"}},
		{"남이 건 색인", func(t *testing.T, s *Store) {
			pgExec(t, s, `CREATE INDEX item_pin_foreign ON item(subproject_pin)`)
		}, []string{"item_pin_foreign", "말없이"}},
		{"남이 건 제약", func(t *testing.T, s *Store) {
			pgExec(t, s, `ALTER TABLE project_subproject_revision ADD CONSTRAINT pinned_cap CHECK (pinned_open < 1000)`)
		}, []string{"pinned_cap", "말없이"}},
		{"남이 건 뷰", func(t *testing.T, s *Store) {
			pgExec(t, s, `CREATE VIEW pin_view AS SELECT subproject_pin FROM item`)
		}, []string{"pin_view"}},
	} {
		t.Run(c.name, func(t *testing.T) {
			path, s := ledgerAtVersion(t, 25)
			c.spoil(t, s)
			before := catalogSnapshot(t, s)
			pins := pgCount(t, s, `SELECT (SELECT count(*) FROM item WHERE subproject_pin IS NOT NULL) * 1000 +
				(SELECT count(*) FROM project_subproject_revision WHERE pinned_open IS NOT NULL)`)
			err := MigrateTo(ctx, path, 24, quietLog())
			if err == nil || !strings.Contains(err.Error(), "아무것도 바꾸지 않았다") {
				t.Fatalf("%s 인 원장을 내렸거나 사유가 다르다: %v", c.name, err)
			}
			for _, w := range c.want {
				if !strings.Contains(err.Error(), w) {
					t.Errorf("거절 사유에 %q 가 없다: %v", w, err)
				}
			}
			if v := pgCount(t, s, `SELECT max(version) FROM schema_version`); v != 25 {
				t.Fatalf("거절했는데 판이 %d 다", v)
			}
			after := pgCount(t, s, `SELECT (SELECT count(*) FROM item WHERE subproject_pin IS NOT NULL) * 1000 +
				(SELECT count(*) FROM project_subproject_revision WHERE pinned_open IS NOT NULL)`)
			if got := catalogSnapshot(t, s); !slices.Equal(got, before) || after != pins {
				added, removed := catalogDiff(before, got)
				t.Fatalf("거절했는데 원장이 바뀌었다(값 %d → %d, 더함 %q 지움 %q)", pins, after, added, removed)
			}
		})
	}
}

// 내림의 재기 · 잠금 · 지우기는 원장 스키마(public)의 객체만 가리킨다 - search_path 에서 public 보다 앞선 스키마(shadow, 내림 역할이
// 지울 수 있다)에 동명 표 · 칸 · 색인과 값 · 행을 두고, 시험 연결이 그 표들을 잡은 채로 25→23 을 내리면 public 쪽 판정대로 선다(public
// 은 비었다 - 판 23, 모양이 갓 깐 판 23 과 같다). shadow 의 표 · 칸 · 색인 · 행은 그대로다. 이름만 쓰면 재기는 shadow 의 값 · 행에
// 거절하고, 잠금은 시험 연결의 잠금 앞에서 서며, 지우기는 shadow 의 색인 · 칸 · 표를 지운다.
func TestMigrateDownStaysInTheLedgerSchema(t *testing.T) {
	ctx := context.Background()
	_, fresh23 := ledgerAtVersion(t, 23)
	want23 := catalogSnapshot(t, fresh23)

	path, s := ledgerAtVersion(t, 25)
	for _, q := range []string{
		`CREATE SCHEMA shadow AUTHORIZATION ` + pg.OwnerRole,
		`CREATE TABLE shadow.item (project text, subproject_pin text)`,
		`CREATE INDEX item_by_subproject_pin ON shadow.item (project, subproject_pin) WHERE subproject_pin IS NOT NULL`,
		`INSERT INTO shadow.item VALUES ('p', 'board')`,
		`CREATE TABLE shadow.project_subproject (name text)`,
		`INSERT INTO shadow.project_subproject VALUES ('board')`,
		`ALTER TABLE shadow.item OWNER TO ` + pg.OwnerRole,
		`ALTER TABLE shadow.project_subproject OWNER TO ` + pg.OwnerRole,
		`DO $$ BEGIN EXECUTE format('ALTER DATABASE %I SET search_path = shadow, public', current_database()); END $$`,
	} {
		pgExec(t, s, q)
	}
	shadow := func() []string {
		return catalogNames(t, s, "shadow 카탈로그", `
			SELECT 'rel ' || c.relname || ' ' || c.relkind::text FROM pg_class c JOIN pg_namespace n ON n.oid = c.relnamespace
			  WHERE n.nspname = 'shadow'
			UNION ALL SELECT 'col ' || table_name || '.' || column_name FROM information_schema.columns WHERE table_schema = 'shadow'
			ORDER BY 1`)
	}
	before := shadow()
	if !slices.Contains(before, "rel item_by_subproject_pin i") || !slices.Contains(before, "col item.subproject_pin") {
		t.Fatalf("전제가 깨졌다 - shadow 에 동명 색인 · 칸이 없다: %q", before)
	}

	holder, err := s.DB().Conn(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer holder.Close()
	htx, err := holder.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = htx.Rollback() }()
	if _, err := htx.ExecContext(ctx, `LOCK TABLE shadow.item, shadow.project_subproject IN ACCESS SHARE MODE`); err != nil {
		t.Fatalf("shadow 표 잡기: %v", err)
	}

	if err := MigrateTo(ctx, path, 23, quietLog()); err != nil {
		t.Fatalf("search_path 앞에 동명 객체가 있는 25→23 내림: %v - public 은 비어 내려가야 한다", err)
	}
	if got := shadow(); !slices.Equal(got, before) {
		added, removed := catalogDiff(before, got)
		t.Fatalf("내림이 shadow 의 객체를 바꿨다: 더함 %q 지움 %q", added, removed)
	}
	if n := pgCount(t, s, `SELECT (SELECT count(*) FROM shadow.item WHERE subproject_pin IS NOT NULL) * 10 +
		(SELECT count(*) FROM shadow.project_subproject)`); n != 11 {
		t.Fatalf("shadow 의 행이 바뀌었다(%d - 11 이어야 한다)", n)
	}
	if err := htx.Rollback(); err != nil {
		t.Fatal(err)
	}
	pgExec(t, s, `DROP SCHEMA shadow CASCADE`)
	pgExec(t, s, `DO $$ BEGIN EXECUTE format('ALTER DATABASE %I RESET search_path', current_database()); END $$`)
	if v := pgCount(t, s, `SELECT max(version) FROM public.schema_version`); v != 23 {
		t.Fatalf("내린 판이 %d 다(23 이어야 한다)", v)
	}
	if got := catalogSnapshot(t, s); !slices.Equal(got, want23) {
		added, removed := catalogDiff(want23, got)
		t.Fatalf("25→23 내린 public 이 갓 깐 판 23 과 다르다: 더함 %q 지움 %q", added, removed)
	}
}

// 내릴 수 있는 증분이 더한 인덱스는 모두 그 꼴(pg.AddedIndexOf)이 있고, 그 꼴은 갓 깐 지금 판 원장의 pg_get_indexdef 그대로다 - 내림의
// 정의 대조가 손으로 쓴 꼴에 기대지 않는다. 목록은 소스(증분 SQL 의 AdditionOf)에서 찾는다.
func TestAddedIndexDefsMatchAFreshLedger(t *testing.T) {
	_, s := ledgerAtVersion(t, SchemaVersion)
	var names []string
	for _, m := range pgMigrations {
		if add, ok := downShape(m); ok {
			names = append(names, add.Indexes...)
		}
	}
	if len(names) < 4 {
		t.Fatalf("내릴 수 있는 증분의 인덱스가 %d 개다(%q) - 019 · 023 · 025 · 027 의 넷은 있어야 한다", len(names), names)
	}
	for _, name := range names {
		want, ok := pg.AddedIndexOf(name)
		if !ok {
			t.Errorf("인덱스 %s 의 꼴이 pg.AddedIndexOf 에 없다", name)
			continue
		}
		var got, table string
		if err := s.db.QueryRow(`SELECT pg_get_indexdef(i.oid), t.relname FROM pg_class i JOIN pg_index x ON x.indexrelid = i.oid
			JOIN pg_class t ON t.oid = x.indrelid WHERE i.relname = $1`, name).Scan(&got, &table); err != nil {
			t.Fatalf("인덱스 %s: %v", name, err)
		}
		if got != want.Def || table != want.Table {
			t.Errorf("인덱스 %s 의 꼴이 다르다:\n원장 %s (%s)\n목록 %s (%s)", name, got, table, want.Def, want.Table)
		}
	}
}

// 여러 판의 내림은 한 트랜잭션이다: 25→23 에서 판 25 의 칸을 지운 뒤 판 24 의 표 지우기가 실패하면(남이 그 표에 뷰를 걸었다 - 미리
// 재기가 못 보는 것) 칸 · 제약 · 색인 · 판 25 행까지 통째로 되감겨 처음 판 25 그대로다. 단마다 커밋했다면 판 24 에 칸 없는 원장이 남는다.
func TestMigrateDownIsOneTransaction(t *testing.T) {
	ctx := context.Background()
	path, s := ledgerAtVersion(t, 25)
	pgExec(t, s, `CREATE VIEW subproject_names AS SELECT name FROM project_subproject`)
	before := catalogSnapshot(t, s)
	err := MigrateTo(ctx, path, 23, quietLog())
	if err == nil || !strings.Contains(err.Error(), "project_subproject") {
		t.Fatalf("뷰가 걸린 표를 지우는 내림이 지나갔거나 사유가 다르다: %v", err)
	}
	if v, rows := pgCount(t, s, `SELECT max(version) FROM schema_version`),
		pgCount(t, s, `SELECT count(*) FROM schema_version WHERE version IN (24, 25)`); v != 25 || rows != 2 {
		t.Fatalf("실패한 내림 뒤 판 %d · 판 24 · 25 행 %d(기대 25 · 2) - 앞 단이 따로 커밋됐다", v, rows)
	}
	if got := catalogSnapshot(t, s); !slices.Equal(got, before) {
		added, removed := catalogDiff(before, got)
		t.Fatalf("실패한 내림 뒤 원장 모양이 바뀌었다: 더함 %q 지움 %q", added, removed)
	}
}

// 이관 · 대조는 판 25 대상의 더한 칸을 잰다: 칸이 없거나 · 형 · NOT NULL · 기본값 · 생성 칸 · 제약(없음 · 다른 꼴 · NOT VALID · 더함)이
// 증분이 만든 것과 다르면 그 칸 이름과 무엇이 다른지를 대고 거절한다(예행도 같은 판정) - 아무것도 옮기지 않는다. 판 24 대상은 그
// 칸을 묻지 않는다(없다).
func TestImportTargetChecksAddedColumnsShape(t *testing.T) {
	ctx := context.Background()
	const dropPin = `ALTER TABLE item DROP CONSTRAINT item_subproject_pin_name`
	for _, c := range []struct {
		name, col, why string
		spoil          []string
	}{
		{"칸이 없다", "item.subproject_pin", "가 없다", []string{`ALTER TABLE item DROP COLUMN subproject_pin`}},
		{"다른 형", "project_subproject_revision.pinned_open", "integer 형이다",
			[]string{`ALTER TABLE project_subproject_revision ALTER COLUMN pinned_open TYPE integer`}},
		{"NOT NULL", "item.subproject_pin", "NOT NULL 이다", []string{`ALTER TABLE item ALTER COLUMN subproject_pin SET NOT NULL`}},
		{"기본값", "project_subproject_revision.pinned_closed", "기본값을 갖는다",
			[]string{`ALTER TABLE project_subproject_revision ALTER COLUMN pinned_closed SET DEFAULT 0`}},
		{"생성 칸", "item.subproject_pin", "생성 칸이다", []string{`ALTER TABLE item DROP COLUMN subproject_pin`,
			`ALTER TABLE item ADD COLUMN subproject_pin text GENERATED ALWAYS AS (NULL::text) STORED`}},
		{"제약이 없다", "item.subproject_pin", "다른 제약을 갖는다(없음", []string{dropPin}},
		{"제약 꼴이 다르다", "item.subproject_pin", "다른 제약", []string{dropPin,
			`ALTER TABLE item ADD CONSTRAINT item_subproject_pin_name CHECK (subproject_pin IS NULL OR subproject_pin ~ '^[a-z]+$')`}},
		{"검사 안 한 제약", "item.subproject_pin", "NOT VALID", []string{dropPin, `ALTER TABLE item ADD CONSTRAINT item_subproject_pin_name ` +
			`CHECK (subproject_pin IS NULL OR subproject_pin ~ '^[a-z0-9][a-z0-9-]{0,39}$') NOT VALID`}},
		{"제약이 더 있다", "project_subproject_revision.pinned_open", "다른 제약",
			[]string{`ALTER TABLE project_subproject_revision ADD CONSTRAINT pinned_cap CHECK (pinned_open < 1000)`}},
	} {
		t.Run(c.name, func(t *testing.T) {
			dsn, dst := importTargetAt(t, 25)
			for _, q := range c.spoil {
				pgExec(t, dst, q)
			}
			before := targetRows(t, dst)
			src := importSource(t, importSeed)
			for _, dry := range []bool{true, false} {
				_, err := importLedger(t, ctx, src, dsn, TransferOptions{DryRun: dry})
				if err == nil || !strings.Contains(err.Error(), "이관 밖 칸 "+c.col) || !strings.Contains(err.Error(), c.why) {
					t.Fatalf("예행 %v: %s 대상을 받았거나 사유가 다르다(기대 %s · %q): %v", dry, c.name, c.col, c.why, err)
				}
			}
			if after := targetRows(t, dst); after != before {
				t.Fatalf("거절했는데 대상 행 수가 %d → %d", before, after)
			}
		})
	}

	// 판 24 대상은 칸을 안 묻는다 - 판 24 에 칸이 없는 것이 온전한 모양이다.
	dsn, _ := importTargetAt(t, 24)
	if _, err := importLedger(t, ctx, importSource(t, importSeed), dsn, TransferOptions{DryRun: true}); err != nil {
		t.Fatalf("판 24 대상의 예행: %v", err)
	}
}

// 옮긴 뒤 대조도 같은 판정이다: 판 25 대상에 옮긴 원장은 칸이 모두 NULL 이라 맞고, 그 뒤 고정 하나 · 개정 행 고정 셈이 생기거나 칸
// 제약이 바뀌면 그 칸을 대고 거절한다 - 서버가 이미 쓴 원장은 사본과 맞댈 원장이 아니다.
func TestVerifySQLiteChecksAddedColumns(t *testing.T) {
	ctx := context.Background()
	for _, c := range []struct {
		name, want string
		spoil      []string
	}{
		{"고정 하나", "이관 밖 칸 item.subproject_pin 에 값이 있다(1행)",
			[]string{`UPDATE item SET subproject_pin = 'board' WHERE id = 'i1'`}},
		{"제약을 지웠다", "item.subproject_pin 가 다른 제약을 갖는다", []string{`ALTER TABLE item DROP CONSTRAINT item_subproject_pin_name`}},
	} {
		t.Run(c.name, func(t *testing.T) {
			dsn, dst := importTargetAt(t, 25)
			src := importSource(t, importSeed)
			if _, err := importLedger(t, ctx, src, dsn, TransferOptions{}); err != nil {
				t.Fatalf("이관: %v", err)
			}
			settleLedger(t, dsn)
			if _, err := VerifySQLite(ctx, src, dsn, quietLog()); err != nil {
				t.Fatalf("전제가 깨졌다 - 온전한 판 25 대상의 대조: %v", err)
			}
			for _, q := range c.spoil {
				pgExec(t, dst, q)
			}
			settleLedger(t, dsn)
			if _, err := VerifySQLite(ctx, src, dsn, quietLog()); err == nil || !strings.Contains(err.Error(), c.want) {
				t.Fatalf("%s 인 대상을 대조가 받았거나 사유가 다르다(기대 %q): %v", c.name, c.want, err)
			}
		})
	}
}

// 정의 지우기(rm)는 같은 트랜잭션에서 지우기 **직전에** 그 이름에 걸린 고정을 세어 개정 행에 남긴다: 열림 = open · claimed, 닫힘 =
// done · dropped. 다른 이름 · 다른 프로젝트의 고정은 안 센다. 쓴 개정(ReviseSubproject 의 반환)과 다시 읽은 이력이 같은 셈이고, set ·
// ack 개정은 셈이 없다(부른 쪽이 넣어도 지운다). 고정 자체는 rm 이 안 푼다(카드에 남아 「정의에 없다」로 읽힌다).
func TestReviseSubprojectRmCountsPinsBeforeDeleting(t *testing.T) {
	onLedger(t, func(t *testing.T, s *Store) {
		ctx := context.Background()
		seed(t, s, "p")
		seed(t, s, "q")
		subprojectAccount(t, s, "a1")
		for _, id := range []string{"o1", "o2", "c1", "d1", "x1", "n1", "u1"} {
			mustItem(t, s, "p", id)
		}
		mustItem(t, s, "q", "q1")
		pgExec(t, s, `UPDATE item SET state = 'claimed' WHERE project = 'p' AND id = 'c1'`)
		pgExec(t, s, `UPDATE item SET state = 'done' WHERE project = 'p' AND id = 'd1'`)
		pgExec(t, s, `UPDATE item SET state = 'dropped', close_reason = '안 한다' WHERE project = 'p' AND id = 'x1'`)
		pgExec(t, s, `UPDATE item SET subproject_pin = 'board' WHERE (project = 'p' AND id IN ('o1', 'o2', 'c1', 'd1', 'x1'))
			OR (project = 'q' AND id = 'q1')`)
		pgExec(t, s, `UPDATE item SET subproject_pin = 'other' WHERE project = 'p' AND id = 'n1'`)

		set := setRevision("board")
		set.Pinned = &model.SubprojectPinned{Open: 9, Closed: 9} // 부른 쪽이 넣은 셈은 쓰지 않는다
		reviseSubproject(t, s, "p", set, []string{"board"})

		var wrote model.SubprojectRevision
		if err := s.Tx(ctx, func(x *Tx) error {
			head, err := x.SubprojectHead("p")
			if err != nil {
				return err
			}
			r := rmRevision("board", []string{"board"})
			r.Rev, r.At = head+1, time.Now()
			wrote, err = x.ReviseSubproject("p", r, nil, true)
			return err
		}); err != nil {
			t.Fatalf("rm 개정: %v", err)
		}
		want := model.SubprojectPinned{Open: 3, Closed: 2}
		if wrote.Pinned == nil || *wrote.Pinned != want || wrote.Rev != 2 || wrote.Op != model.SubprojectRm {
			t.Fatalf("쓴 rm 개정 %+v(셈 %v) - 기대 rev 2 · 셈 %+v", wrote, wrote.Pinned, want)
		}

		snap, err := s.SubprojectSnapshot(ctx, "p", 10, false, time.Time{})
		if err != nil {
			t.Fatal(err)
		}
		if len(snap.History) != 2 || snap.History[0].Pinned == nil || *snap.History[0].Pinned != want || snap.History[1].Pinned != nil {
			t.Fatalf("다시 읽은 이력의 셈이 다르다: %+v", snap.History)
		}
		if n := pgCount(t, s, `SELECT count(*) FROM item WHERE subproject_pin = 'board'`); n != 6 {
			t.Fatalf("rm 뒤 고정이 %d 개다(6 - rm 은 고정을 안 푼다)", n)
		}

		// 가려진 정의(live 거짓)의 rm 은 고정이 있어도 세지 않고, 살아 있어도 고정이 없으면 셈을 안 남긴다 - 두 칸 NULL.
		for _, c := range []struct {
			name string
			live bool
		}{{"other", false}, {"quiet", true}} {
			reviseSubproject(t, s, "p", setRevision(c.name), []string{c.name})
			var got model.SubprojectRevision
			if err := s.Tx(ctx, func(x *Tx) error {
				head, err := x.SubprojectHead("p")
				if err != nil {
					return err
				}
				r := rmRevision(c.name, []string{c.name})
				r.Rev, r.At = head+1, time.Now()
				got, err = x.ReviseSubproject("p", r, nil, c.live)
				return err
			}); err != nil {
				t.Fatalf("rm %s: %v", c.name, err)
			}
			if n := pgCount(t, s, `SELECT count(*) FROM project_subproject_revision WHERE op = 'rm' AND name = ?
				AND pinned_open IS NULL AND pinned_closed IS NULL`, c.name); got.Pinned != nil || n != 1 {
				t.Fatalf("rm %s(live %v) 의 셈 %v · 두 칸 NULL 인 행 %d - 셈 없음 · 1 이어야 한다", c.name, c.live, got.Pinned, n)
			}
		}

		// 영속 응답 꼴: 셈은 rm 개정에만 {"Open","Closed"} 로 붙고, 없으면 칸이 없다.
		rm, _ := json.Marshal(snap.History[0])
		st, _ := json.Marshal(snap.History[1])
		if !strings.Contains(string(rm), `"Pinned":{"Open":3,"Closed":2}`) || strings.Contains(string(st), "Pinned") {
			t.Fatalf("개정 JSON 꼴이 다르다:\nrm %s\nset %s", rm, st)
		}
	})
}

// 같은 판의 원장 안에서 셈 칸은 짝이다: 하나만 찬 개정 행(손으로 만진 원장)은 읽기가 거절한다 - 반쪽 셈을 0 으로 읽으면 「고정이 없었다」
// 로 보인다.
func TestSubprojectHistoryRefusesAHalfPinnedPair(t *testing.T) {
	onLedger(t, func(t *testing.T, s *Store) {
		ctx := context.Background()
		seed(t, s, "p")
		subprojectAccount(t, s, "a1")
		pgExec(t, s, `INSERT INTO project_subproject_revision(project, rev, at, op, name, paths_before, reason, author, machine, via,
			pinned_open) VALUES ('p', 1, ?, 'rm', 'board', '["board"]', 'r', 'a1', 'm1', 'cli', 1)`, fmtTime(time.Now()))
		if _, err := s.SubprojectSnapshot(ctx, "p", 10, false, time.Time{}); err == nil || !strings.Contains(err.Error(), "고정 수가 반쪽이다") {
			t.Fatalf("반쪽 셈을 읽었다: %v", err)
		}
	})
}

// 항목 읽기(itemCols · scanItem)는 고정 칸을 싣는다: 고정한 항목은 그 이름, 안 한 항목은 빈 글(자동)이다. JSON 에서는 고정이 있을 때만
// SubprojectPin 칸이 나온다.
func TestItemReadsCarryTheSubprojectPin(t *testing.T) {
	onLedger(t, func(t *testing.T, s *Store) {
		ctx := context.Background()
		seed(t, s, "p")
		mustItem(t, s, "p", "i1")
		mustItem(t, s, "p", "i2")
		pgExec(t, s, `UPDATE item SET subproject_pin = 'board' WHERE project = 'p' AND id = 'i1'`)
		pinned, err := s.GetItem(ctx, "p", "i1")
		if err != nil {
			t.Fatal(err)
		}
		auto, err := s.GetItem(ctx, "p", "i2")
		if err != nil {
			t.Fatal(err)
		}
		if pinned.SubprojectPin != "board" || auto.SubprojectPin != "" {
			t.Fatalf("고정 %q · 자동 %q(기대 board · 빈 글)", pinned.SubprojectPin, auto.SubprojectPin)
		}
		a, _ := json.Marshal(pinned)
		b, _ := json.Marshal(auto)
		if !strings.Contains(string(a), `"SubprojectPin":"board"`) || strings.Contains(string(b), "SubprojectPin") {
			t.Fatalf("항목 JSON 꼴이 다르다:\n고정 %s\n자동 %s", a, b)
		}
	})
}

// 고정 쓰기(Tx.SetSubprojectPin)는 칸 UPDATE 와 기록(item.subproject_pin) INSERT 를 한 트랜잭션에 한다: 기록이 못 들어가면 고정도 안
// 남고(트리거로 INSERT 를 막는다), 없는 항목은 NFItem 이다. 고정은 개정 번호 · 열을 바꾸지 않는다.
func TestSetSubprojectPinWritesPinAndEventTogether(t *testing.T) {
	onLedger(t, func(t *testing.T, s *Store) {
		ctx := context.Background()
		seed(t, s, "p")
		mustItem(t, s, "p", "it")
		pin := func(v string) error {
			return s.Tx(ctx, func(x *Tx) error {
				return x.SetSubprojectPin("p", "it", v, "", map[string]any{"item": "it", "after": v})
			})
		}
		if err := pin("board"); err != nil {
			t.Fatal(err)
		}
		if n := pgCount(t, s, `SELECT count(*) FROM item WHERE id = 'it' AND subproject_pin = 'board'`); n != 1 {
			t.Fatalf("고정이 안 남았다(%d)", n)
		}
		var payload string
		if err := s.DB().QueryRow(`SELECT payload FROM event WHERE kind = $1`, EventItemSubprojectPin).Scan(&payload); err != nil {
			t.Fatalf("기록이 없다: %v", err)
		}
		if !strings.Contains(payload, `"after":"board"`) || !strings.Contains(payload, TxOutcomeKey) {
			t.Fatalf("기록 꼴: %s", payload)
		}
		if n := pgCount(t, s, `SELECT count(*) FROM item_revision WHERE item_id = 'it'`); n != 0 {
			t.Fatalf("고정이 항목 개정을 %d 개 남겼다", n)
		}

		pgExec(t, s, `CREATE FUNCTION no_pin_event() RETURNS trigger LANGUAGE plpgsql AS $$
			BEGIN IF NEW.kind = 'item.subproject_pin' THEN RAISE EXCEPTION 'no pin event'; END IF; RETURN NEW; END $$`)
		pgExec(t, s, `CREATE TRIGGER no_pin_event BEFORE INSERT ON event FOR EACH ROW EXECUTE FUNCTION no_pin_event()`)
		if err := pin(""); err == nil {
			t.Fatal("기록 INSERT 가 막혔는데 고정 쓰기가 섰다")
		}
		if n := pgCount(t, s, `SELECT count(*) FROM item WHERE id = 'it' AND subproject_pin = 'board'`); n != 1 {
			t.Fatal("기록이 못 들어갔는데 고정이 바뀌었다 - 한 트랜잭션이 아니다")
		}
		pgExec(t, s, `DROP TRIGGER no_pin_event ON event`)
		if err := pin(""); err != nil {
			t.Fatal(err)
		}
		if n := pgCount(t, s, `SELECT count(*) FROM item WHERE id = 'it' AND subproject_pin IS NULL`); n != 1 {
			t.Fatal("풀기가 칸을 NULL 로 안 돌렸다")
		}
		if err := s.Tx(ctx, func(x *Tx) error { return x.SetSubprojectPin("p", "nope", "board", "", nil) }); !errors.Is(err, ErrNotFound) {
			t.Fatalf("없는 항목: %v", err)
		}
	})
}

// 옮기기는 고정을 같은 UPDATE 로 푼다(다른 프로젝트의 정의에 같은 이름이 있으면 엉뚱한 범위에 붙는다) - 앞 값은 item.move 기록의
// pin_before 에 남는다. 고정이 없던 카드의 기록에는 그 칸이 없다.
func TestMoveItemClearsThePinAndRecordsIt(t *testing.T) {
	onLedger(t, func(t *testing.T, s *Store) {
		ctx := context.Background()
		seed(t, s, "p")
		seed(t, s, "q")
		mustItem(t, s, "p", "pinned")
		mustItem(t, s, "p", "plain")
		pgExec(t, s, `UPDATE item SET subproject_pin = 'board' WHERE id = 'pinned'`)
		for _, id := range []string{"pinned", "plain"} {
			if _, err := s.MoveItem(ctx, MoveWrite{Project: "p", ItemID: id, To: "q"}); err != nil {
				t.Fatalf("%s 옮기기: %v", id, err)
			}
		}
		if n := pgCount(t, s, `SELECT count(*) FROM item WHERE project = 'q' AND subproject_pin IS NULL`); n != 2 {
			t.Fatalf("옮긴 뒤 고정 없는 카드 %d 개(2)", n)
		}
		rows, err := s.DB().Query(`SELECT payload FROM event WHERE kind = 'item.move' ORDER BY id`)
		if err != nil {
			t.Fatal(err)
		}
		defer rows.Close()
		var got []string
		for rows.Next() {
			var p string
			if err := rows.Scan(&p); err != nil {
				t.Fatal(err)
			}
			got = append(got, p)
		}
		if len(got) != 2 || !strings.Contains(got[0], `"pin_before":"board"`) || strings.Contains(got[1], "pin_before") {
			t.Fatalf("옮기기 기록: %q", got)
		}
	})
}

// 상세(ItemSnapshot)의 갈래 재료는 항목과 한 시점이다: 항목을 읽은 뒤 다른 연결이 정의를 커밋해도 이 스냅숏의 정의에 안 섞인다.
// 다음 읽기는 본다.
func TestItemSnapshotBranchIsTheSameMoment(t *testing.T) {
	onLedger(t, func(t *testing.T, s *Store) {
		ctx := context.Background()
		seed(t, s, "p")
		subprojectAccount(t, s, "a1")
		mustItem(t, s, "p", "it")
		fired := false
		s.snapshotGap = func() {
			if !fired {
				fired = true
				reviseSubproject(t, s, "p", setRevision("board"), []string{"board"})
			}
		}
		snap, err := s.ItemSnapshot(ctx, "p", "it", nil)
		s.snapshotGap = nil
		if err != nil || !fired || snap.Branch.Err != nil {
			t.Fatalf("스냅숏 = %v (끼움 %v, 갈래 %v)", err, fired, snap.Branch.Err)
		}
		if len(snap.Branch.Source.Defs) != 0 || snap.Branch.Cards != nil {
			t.Fatalf("끼움 뒤 정의가 스냅숏에 섞였다(또는 상세가 집계 카드를 읽었다): %+v", snap.Branch)
		}
		next, err := s.ItemSnapshot(ctx, "p", "it", nil)
		if err != nil || len(next.Branch.Source.Defs) != 1 {
			t.Fatalf("다음 읽기가 정의를 못 봤다: %+v, %v", next.Branch, err)
		}
	})
}

// 보드 스냅숏(OpenSnapshot)의 갈래 집계 카드는 열린 · 진행 중이다(큐 Items 는 열린 것만 - 술어가 다르다). 닫힌 카드는 안 들어간다.
// 갈래 재료를 못 읽으면(정의 표가 안 읽힌다) 그 축만 Err 이고 나머지 축은 그대로다 - 보드 전체가 실패하지 않는다.
func TestOpenSnapshotBranchCardsAndAxisFailure(t *testing.T) {
	onLedger(t, func(t *testing.T, s *Store) {
		ctx := context.Background()
		seed(t, s, "p")
		for _, id := range []string{"o", "c", "d"} {
			mustItem(t, s, "p", id)
		}
		pgExec(t, s, `UPDATE item SET state = 'claimed' WHERE id = 'c'`)
		pgExec(t, s, `UPDATE item SET state = 'done' WHERE id = 'd'`)
		pgExec(t, s, `UPDATE item SET subproject_pin = 'board' WHERE id = 'c'`)
		snap, err := s.OpenSnapshot(ctx, "p", time.Time{})
		if err != nil || snap.Branch.Err != nil {
			t.Fatal(err, snap.Branch.Err)
		}
		var ids []string
		for _, c := range snap.Branch.Cards {
			ids = append(ids, c.ID+":"+string(c.State)+":"+c.Pin)
		}
		if !slices.Equal(ids, []string{"o:open:", "c:claimed:board"}) || len(snap.Items) != 1 {
			t.Fatalf("집계 카드 %v · 큐 %d(o · c 와 큐 1 이어야 한다)", ids, len(snap.Items))
		}

		pgExec(t, s, `ALTER TABLE project_subproject RENAME TO project_subproject_gone`)
		broken, err := s.OpenSnapshot(ctx, "p", time.Time{})
		if err != nil || broken.Branch.Err == nil || len(broken.Items) != 1 {
			t.Fatalf("정의를 못 읽는 보드 = %v, 갈래 %v, 큐 %d - 그 축만 실패여야 한다", err, broken.Branch.Err, len(broken.Items))
		}
		item, err := s.ItemSnapshot(ctx, "p", "o", nil)
		if err != nil || item.Branch.Err == nil || item.Item.ID != "o" {
			t.Fatalf("정의를 못 읽는 상세 = %v, 갈래 %v", err, item.Branch.Err)
		}
		pgExec(t, s, `ALTER TABLE project_subproject_gone RENAME TO project_subproject`)
	})
}
