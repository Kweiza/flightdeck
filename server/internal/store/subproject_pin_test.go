package store

import (
	"context"
	"encoding/json"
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
	reviseSubproject(t, s, "p", setRevision("board"), []string{"board"}) // set 개정의 고정 셈은 NULL 이다
	if err := MigrateTo(ctx, path, 24, quietLog()); err != nil {
		t.Fatalf("고정 없는 25→24 내림: %v", err)
	}
	if got := catalogSnapshot(t, s); !slices.Equal(got, want24) {
		added, removed := catalogDiff(want24, got)
		t.Fatalf("25→24 내린 원장이 갓 깐 판 24 와 다르다: 더함 %q 지움 %q", added, removed)
	}
	if v, items, revs := pgCount(t, s, `SELECT max(version) FROM schema_version`), pgCount(t, s, `SELECT count(*) FROM item`),
		pgCount(t, s, `SELECT count(*) FROM project_subproject_revision`); v != 24 || items != 1 || revs != 1 {
		t.Fatalf("내린 뒤 판 %d · 항목 %d · 개정 %d(기대 24 · 1 · 1)", v, items, revs)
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
		{"rm 개정의 고정 셈", func(t *testing.T, s *Store) {
			seed(t, s, "p")
			subprojectAccount(t, s, "a1")
			reviseSubproject(t, s, "p", setRevision("board"), []string{"board"})
			reviseSubproject(t, s, "p", rmRevision("board", []string{"board"}), nil)
		}, []string{"project_subproject_revision.pinned_open 1행", "project_subproject_revision.pinned_closed 1행"}},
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
			wrote, err = x.ReviseSubproject("p", r, nil)
			return err
		}); err != nil {
			t.Fatalf("rm 개정: %v", err)
		}
		want := model.SubprojectPinned{Open: 3, Closed: 2}
		if wrote.Pinned == nil || *wrote.Pinned != want || wrote.Rev != 2 || wrote.Op != model.SubprojectRm {
			t.Fatalf("쓴 rm 개정 %+v(셈 %v) - 기대 rev 2 · 셈 %+v", wrote, wrote.Pinned, want)
		}

		snap, err := s.SubprojectSnapshot(ctx, "p", 10, false)
		if err != nil {
			t.Fatal(err)
		}
		if len(snap.History) != 2 || snap.History[0].Pinned == nil || *snap.History[0].Pinned != want || snap.History[1].Pinned != nil {
			t.Fatalf("다시 읽은 이력의 셈이 다르다: %+v", snap.History)
		}
		if n := pgCount(t, s, `SELECT count(*) FROM item WHERE subproject_pin = 'board'`); n != 6 {
			t.Fatalf("rm 뒤 고정이 %d 개다(6 - rm 은 고정을 안 푼다)", n)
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
		if _, err := s.SubprojectSnapshot(ctx, "p", 10, false); err == nil || !strings.Contains(err.Error(), "고정 수가 반쪽이다") {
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
