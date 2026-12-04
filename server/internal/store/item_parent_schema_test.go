package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5"

	"github.com/kweiza/flightdeck/internal/model"
	"github.com/kweiza/flightdeck/internal/store/pg"
	"github.com/kweiza/flightdeck/internal/store/storetest"
)

// 증분 027(항목의 부모 칸 parent_project · parent_id 와 부분 색인 item_by_parent)을 잠근다: 더하는 것이 칸 둘 · 색인 하나뿐이고,
// 내림은 두 칸이 모두 NULL 이고 색인이 증분이 만든 꼴 그대로일 때만 한 트랜잭션으로 지우며, 이관 · 대조는 판 27 대상의 칸이 증분이
// 만든 모양 그대로 모두 NULL 인지를 잰다. 자식 찾기의 거름(itemChildrenWhere)은 일반 계획에서 그 색인으로 같은 id 를 가리키는 행만
// 읽는다. 쓰는 길(부모 쓰기 인코더)은 다음 커밋이다 - 그 커밋의 시험이 parentPairFaults 로 실제 행의 짝을 잰다.

// 판 26 → 27 의 카탈로그 차이는 증분 027 이 더한 것뿐이다: 칸 둘(NULL · 기본값 없음 · 제약 없음)과 부분 색인 하나(pg.AddedIndexOf 의
// 꼴 그대로). 제약 · 트리거 · 권한은 그대로다.
func TestMigration027AddsOnlyTheParentColumns(t *testing.T) {
	_, s26 := ledgerAtVersion(t, 26)
	_, s27 := ledgerAtVersion(t, 27)
	added, removed := catalogDiff(catalogSnapshot(t, s26), catalogSnapshot(t, s27))
	var want []string
	for _, c := range pg.PGOnlyColumnsAt(27) {
		if c.Since != 27 {
			continue
		}
		if c.Check != "" {
			t.Errorf("더한 칸 %s.%s 에 제약 %s 가 있다 - 027 은 CHECK 를 달지 않는다", c.Table, c.Col.Name, c.Check)
		}
		want = append(want, "col "+c.Table+"."+c.Col.Name+" "+c.Col.Kind.String()+" YES ")
	}
	ix, ok := pg.AddedIndexOf("item_by_parent")
	if !ok {
		t.Fatal("item_by_parent 의 꼴이 pg.AddedIndexOf 에 없다")
	}
	want = append(want, "idx "+ix.Def)
	slices.Sort(want)
	if len(want) != 3 || len(removed) != 0 || !slices.Equal(added, want) {
		t.Fatalf("증분 027 의 카탈로그 차이가 다르다:\n더함 %q\n지움 %q\n기대 %q", added, removed, want)
	}
}

// parentCells 는 항목 행마다 「project/id parent_project parent_id」 꼴의 정렬된 목록이다(NULL 은 <null>).
func parentCells(t *testing.T, s *Store) []string {
	t.Helper()
	rows, err := s.db.Query(`SELECT project || '/' || id, COALESCE(parent_project, '<null>'), COALESCE(parent_id, '<null>')
		FROM item ORDER BY project, id`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var at, pp, pid string
		if err := rows.Scan(&at, &pp, &pid); err != nil {
			t.Fatal(err)
		}
		out = append(out, at+" "+pp+" "+pid)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	return out
}

// 판 27 원장은 두 칸이 **모두 NULL 일 때만** 26 으로 내린다(항목이 있어도 된다): 칸 둘 · 색인과 판 27 행만 사라지고 갓 깐 판 26 과
// 같으며, 다시 올리면 처음 판 27 과 같다. 부모가 하나라도 있으면(같은 프로젝트 · 다른 프로젝트 · 닫힌 자식 · 짝이 깨진 반쪽 행) 아무것도
// 안 바꾸고 그 칸과 비우는 길(한 번만)을 대고 거절한다. 같은 이름의 색인이 증분이 만든 꼴이 아니면(칸 순서를 바꿔 다시 만듦 · 부분
// 조건이 다름) · 남이 칸에 색인을 걸었으면 거절한다 - 이름만 보고 지우면 남의 색인을 지운다.
func TestMigrateDownRefusesFilledParentColumns(t *testing.T) {
	ctx := context.Background()
	_, fresh26 := ledgerAtVersion(t, 26)
	want26 := catalogSnapshot(t, fresh26)

	path, s := ledgerAtVersion(t, 27)
	at27 := catalogSnapshot(t, s)
	seed(t, s, "p")
	mustItem(t, s, "p", "i1") // 부모 없는 항목은 내림을 막지 않는다
	if err := MigrateTo(ctx, path, 26, quietLog()); err != nil {
		t.Fatalf("부모 없는 27→26 내림: %v", err)
	}
	if got := catalogSnapshot(t, s); !slices.Equal(got, want26) {
		added, removed := catalogDiff(want26, got)
		t.Fatalf("27→26 내린 원장이 갓 깐 판 26 과 다르다: 더함 %q 지움 %q", added, removed)
	}
	if v, n := pgCount(t, s, `SELECT max(version) FROM schema_version`), pgCount(t, s, `SELECT count(*) FROM item`); v != 26 || n != 1 {
		t.Fatalf("내린 뒤 판 %d · 항목 %d(기대 26 · 1)", v, n)
	}
	if err := raiseLedger(t, path, 27, nil); err != nil {
		t.Fatalf("26→27 다시 올리기: %v", err)
	}
	if got := catalogSnapshot(t, s); !slices.Equal(got, at27) {
		added, removed := catalogDiff(at27, got)
		t.Fatalf("다시 올린 판 27 이 처음과 다르다: 더함 %q 지움 %q", added, removed)
	}

	const release = "`fd parent <항목> --none`"
	// 그 명령은 계정 주체만 받는다 - 공용 토큰 · 무인증 원장이 막힌 길을 안내받지 않게 자격 전제와 다른 프로젝트 깃발을 같이 댄다.
	const creds, other = "계정 기기 토큰(fd login)이 필요하다", "다른 프로젝트 카드면 --project <p>"
	for _, c := range []struct {
		name string
		to   int
		fill []string // 항목 p/i1 · p/i2 · q/j1 이 있는 원장에 거는 SQL
		want []string
		miss []string // 사유에 없어야 할 것
	}{
		{"같은 프로젝트 부모", 26, []string{`UPDATE item SET parent_id = 'i2' WHERE project = 'p' AND id = 'i1'`},
			[]string{"증분 27", "item.parent_id 1행", "그 값을 잃는다", release, creds, other}, []string{"item.parent_project"}},
		{"다른 프로젝트 부모", 26, []string{`UPDATE item SET parent_project = 'p', parent_id = 'i2' WHERE project = 'q' AND id = 'j1'`},
			[]string{"item.parent_project 1행", "item.parent_id 1행", release}, nil},
		{"닫힌 자식의 부모", 26, []string{`UPDATE item SET state = 'done', closed_at = 't', parent_id = 'i2' WHERE project = 'p' AND id = 'i1'`},
			[]string{"item.parent_id 1행"}, nil},
		{"부모 프로젝트만 찬 반쪽 행", 26, []string{`UPDATE item SET parent_project = 'q' WHERE project = 'p' AND id = 'i1'`},
			[]string{"item.parent_project 1행", release, creds, other}, []string{"item.parent_id"}},
		{"칸 순서를 바꾼 같은 이름 색인", 26, []string{`DROP INDEX item_by_parent`,
			`CREATE INDEX item_by_parent ON item(parent_project, parent_id) WHERE parent_id IS NOT NULL`},
			[]string{"item_by_parent(지금", "(parent_project, parent_id)", "남의 인덱스를 지우지 않는다"}, []string{"그 값을 잃는다"}},
		{"부분 조건이 다른 같은 이름 색인", 26, []string{`DROP INDEX item_by_parent`,
			`CREATE INDEX item_by_parent ON item(parent_id, parent_project) WHERE parent_project IS NOT NULL`},
			[]string{"item_by_parent(지금", "남의 인덱스를 지우지 않는다"}, nil},
		{"색인이 없다", 26, []string{`DROP INDEX item_by_parent`}, []string{"item_by_parent(없다)"}, nil},
		{"남이 건 색인", 26, []string{`CREATE INDEX item_parent_foreign ON item(parent_project)`}, []string{"item_parent_foreign", "말없이"}, nil},
		{"남이 건 제약", 26, []string{`ALTER TABLE item ADD CONSTRAINT parent_not_self CHECK (parent_id <> id)`},
			[]string{"parent_not_self", "말없이"}, nil},
		// 여러 판 내림은 한 트랜잭션이다: 026 이 거절하면 027 의 칸 · 색인도 그대로다(027 이 비었어도 칸이 안 지워진다).
		{"026 거절 · 027 빈 칸", 25, []string{`UPDATE session SET attended = true`}, []string{"증분 26", "session.attended 1행"},
			[]string{"증분 27"}},
		{"026 거절 · 027 값", 25, []string{`UPDATE session SET attended = true`,
			`UPDATE item SET parent_id = 'i2' WHERE project = 'p' AND id = 'i1'`},
			[]string{"증분 26", "증분 27", "session.attended 1행", "item.parent_id 1행"}, nil},
	} {
		t.Run(c.name, func(t *testing.T) {
			path, s := ledgerAtVersion(t, 27)
			seed(t, s, "p")
			seed(t, s, "q")
			mustItem(t, s, "p", "i1")
			mustItem(t, s, "p", "i2")
			mustItem(t, s, "q", "j1")
			mustSession(t, s, "p", "cc-a")
			for _, q := range c.fill {
				pgExec(t, s, q)
			}
			before, cells := catalogSnapshot(t, s), parentCells(t, s)
			err := MigrateTo(ctx, path, c.to, quietLog())
			if err == nil || !strings.Contains(err.Error(), "아무것도 바꾸지 않았다") {
				t.Fatalf("%s 인 원장을 내렸거나 사유가 다르다: %v", c.name, err)
			}
			for _, w := range c.want {
				if !strings.Contains(err.Error(), w) {
					t.Errorf("거절 사유에 %q 가 없다: %v", w, err)
				}
			}
			for _, w := range c.miss {
				if strings.Contains(err.Error(), w) {
					t.Errorf("거절 사유에 %q 가 있다: %v", w, err)
				}
			}
			if n := strings.Count(err.Error(), release); n > 1 {
				t.Errorf("비우는 길이 %d 번 실렸다(짝 칸은 같은 길 하나): %v", n, err)
			}
			if v := pgCount(t, s, `SELECT max(version) FROM schema_version`); v != 27 {
				t.Fatalf("거절했는데 판이 %d 다", v)
			}
			if got := catalogSnapshot(t, s); !slices.Equal(got, before) {
				added, removed := catalogDiff(before, got)
				t.Fatalf("거절했는데 원장 모양이 바뀌었다: 더함 %q 지움 %q", added, removed)
			}
			if got := parentCells(t, s); !slices.Equal(got, cells) {
				t.Fatalf("거절했는데 부모 칸이 %q → %q", cells, got)
			}
		})
	}
}

// 이관 · 대조는 판 27 대상의 더한 칸을 잰다: 형 · 제약 · 기본값 · NOT NULL 이 증분이 만든 것과 다르면 그 칸을 대고 거절한다(예행 · 본
// 실행 - 아무것도 안 옮긴다). 온전한 빈 판 27 대상에는 22 판 SQLite 원본이 옮겨지고 대조가 맞으며 옮긴 항목의 두 칸은 모두 NULL 이다.
// 그 뒤 두 칸 가운데 **한 칸이라도** 차면(짝이 깨진 반쪽 행 포함) 대조가 그 칸을 대고 거절한다 - 서버가 이미 쓴 원장이다.
func TestImportAndVerifyCheckParentColumns(t *testing.T) {
	ctx := context.Background()
	for _, c := range []struct {
		name, col, why string
		spoil          []string
	}{
		{"칸이 없다", "item.parent_id", "가 없다", []string{`DROP INDEX item_by_parent`, `ALTER TABLE item DROP COLUMN parent_id`}},
		{"다른 형", "item.parent_project", "character varying(64) 형이다",
			[]string{`ALTER TABLE item ALTER COLUMN parent_project TYPE varchar(64)`}},
		{"제약이 있다", "item.parent_id", "다른 제약", []string{`ALTER TABLE item ADD CONSTRAINT parent_shape CHECK (parent_id <> '')`}},
		{"기본값", "item.parent_project", "기본값을 갖는다", []string{`ALTER TABLE item ALTER COLUMN parent_project SET DEFAULT 'p'`}},
		{"NOT NULL", "item.parent_id", "NOT NULL 이다", []string{`ALTER TABLE item ALTER COLUMN parent_id SET NOT NULL`}},
	} {
		t.Run(c.name, func(t *testing.T) {
			dsn, dst := importTargetAt(t, 27)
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

	for _, c := range []struct{ name, spoil, want string }{
		{"같은 프로젝트 부모", `UPDATE item SET parent_id = 'i2' WHERE id = 'i1'`, "이관 밖 칸 item.parent_id 에 값이 있다(1행)"},
		{"부모 프로젝트만", `UPDATE item SET parent_project = 'p' WHERE id = 'i1'`, "이관 밖 칸 item.parent_project 에 값이 있다(1행)"},
	} {
		t.Run("대조 "+c.name, func(t *testing.T) {
			dsn, dst := importTargetAt(t, 27)
			src := importSource(t, importSeed)
			if _, err := importLedger(t, ctx, src, dsn, TransferOptions{}); err != nil {
				t.Fatalf("22 판 원본을 판 27 대상에 옮기기: %v", err)
			}
			settleLedger(t, dsn)
			if _, err := VerifySQLite(ctx, src, dsn, quietLog()); err != nil {
				t.Fatalf("전제가 깨졌다 - 온전한 판 27 대상의 대조: %v", err)
			}
			if n := pgCount(t, dst, `SELECT count(*) FROM item WHERE parent_project IS NULL AND parent_id IS NULL`); n < 2 ||
				n != pgCount(t, dst, `SELECT count(*) FROM item`) {
				t.Fatalf("옮긴 항목 %d 행의 두 칸이 모두 NULL 이 아니다(항목이 둘은 있어야 한다)", n)
			}
			pgExec(t, dst, c.spoil)
			settleLedger(t, dsn)
			if _, err := VerifySQLite(ctx, src, dsn, quietLog()); err == nil || !strings.Contains(err.Error(), c.want) {
				t.Fatalf("%s 인 대상을 대조가 받았거나 사유가 다르다(기대 %q): %v", c.name, c.want, err)
			}
		})
	}
}

// parentPairFaults 는 원장의 실제 행에서 부모 짝 규칙을 어긴 것을 찾는다(「꼴 project/id」 정렬 목록, 없으면 빈 목록). 두 칸에 CHECK
// 가 없어(증분 027 의 ★) 짝 규칙은 쓰는 자리 하나가 지키고, 쓰는 시험(부모 쓰기 · 이동 · 지우기)이 끝에 이것으로 실제 행을 잰다. 꼴은
// 넷이다:
//   - project_only: 부모 id 가 NULL 인데 부모 프로젝트만 있다(떼기가 한 칸만 비웠다)
//   - self_project: 부모 프로젝트가 자식 프로젝트와 같다(같은 프로젝트는 NULL 로 적는다 - 이동이 뜻을 바꾸지 않게 표기가 하나다)
//   - orphan: 가리키는 부모 항목이 원장에 없다
//   - depth2: 부모에게 또 부모가 있다(한 단계 - 자기 자신을 가리키는 행도 여기 걸린다)
func parentPairFaults(t *testing.T, s *Store) []string {
	t.Helper()
	rows, err := s.db.Query(`
		SELECT 'project_only ' || c.project || '/' || c.id FROM item c WHERE c.parent_id IS NULL AND c.parent_project IS NOT NULL
		UNION ALL SELECT 'self_project ' || c.project || '/' || c.id FROM item c WHERE c.parent_project = c.project
		UNION ALL SELECT 'orphan ' || c.project || '/' || c.id FROM item c WHERE c.parent_id IS NOT NULL AND NOT EXISTS (
		  SELECT 1 FROM item p WHERE p.project = COALESCE(c.parent_project, c.project) AND p.id = c.parent_id)
		UNION ALL SELECT 'depth2 ' || c.project || '/' || c.id FROM item c JOIN item p
		  ON p.project = COALESCE(c.parent_project, c.project) AND p.id = c.parent_id WHERE p.parent_id IS NOT NULL
		ORDER BY 1`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	out := []string{}
	for rows.Next() {
		var f string
		if err := rows.Scan(&f); err != nil {
			t.Fatal(err)
		}
		out = append(out, f)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	return out
}

// 짝 감사(parentPairFaults)가 네 꼴을 각각 실제 행에서 잡고, 맞는 짝(같은 프로젝트 NULL · 다른 프로젝트 명시 · 닫힌 부모)은 잡지
// 않는다 - 감사가 무르면 쓰는 시험이 그것을 부르며 초록으로 숨는다. 꼴마다 따로 넣어 한 꼴의 판정만 빼도 그 행이 빨갛다.
func TestParentPairAuditCatchesEachShape(t *testing.T) {
	setup := func(t *testing.T) *Store {
		_, s := ledgerAtVersion(t, SchemaVersion)
		seed(t, s, "p")
		seed(t, s, "q")
		for _, at := range [][2]string{{"p", "root"}, {"p", "kid"}, {"q", "far"}, {"p", "done"}, {"p", "x"}} {
			mustItem(t, s, at[0], at[1])
		}
		pgExec(t, s, `UPDATE item SET state = 'done', closed_at = 't' WHERE project = 'p' AND id = 'done'`)
		pgExec(t, s, `UPDATE item SET parent_id = 'root' WHERE project = 'p' AND id = 'kid'`)
		pgExec(t, s, `UPDATE item SET parent_project = 'p', parent_id = 'done' WHERE project = 'q' AND id = 'far'`)
		return s
	}
	if got := parentPairFaults(t, setup(t)); len(got) != 0 {
		t.Fatalf("맞는 짝을 감사가 잡았다: %q", got)
	}
	for _, c := range []struct{ name, spoil, want string }{
		{"부모 프로젝트만", `UPDATE item SET parent_project = 'q' WHERE project = 'p' AND id = 'x'`, "project_only p/x"},
		{"자기 프로젝트 명시", `UPDATE item SET parent_project = 'p', parent_id = 'root' WHERE project = 'p' AND id = 'x'`, "self_project p/x"},
		{"고아", `UPDATE item SET parent_project = 'q', parent_id = 'root' WHERE project = 'p' AND id = 'x'`, "orphan p/x"},
		{"깊이 2", `UPDATE item SET parent_id = 'kid' WHERE project = 'p' AND id = 'x'`, "depth2 p/x"},
	} {
		t.Run(c.name, func(t *testing.T) {
			s := setup(t)
			pgExec(t, s, c.spoil)
			if got := parentPairFaults(t, s); !slices.Equal(got, []string{c.want}) {
				t.Fatalf("감사가 %q 를 냈다(기대 [%s])", got, c.want)
			}
		})
	}
}

// parentPlanNode 는 EXPLAIN (ANALYZE, FORMAT JSON) 의 계획 마디 하나다(쓰는 칸만).
type parentPlanNode struct {
	Type      string           `json:"Node Type"`
	Relation  string           `json:"Relation Name"`
	Index     string           `json:"Index Name"`
	IndexCond string           `json:"Index Cond"`
	Rows      float64          `json:"Actual Rows"`
	Loops     float64          `json:"Actual Loops"`
	Filtered  float64          `json:"Rows Removed by Filter"`
	Rechecked float64          `json:"Rows Removed by Index Recheck"`
	Hit       float64          `json:"Shared Hit Blocks"`
	Read      float64          `json:"Shared Read Blocks"`
	Plans     []parentPlanNode `json:"Plans"`
}

func (n parentPlanNode) walk(f func(parentPlanNode)) {
	f(n)
	for _, c := range n.Plans {
		c.walk(f)
	}
}

// 자식 찾기의 거름(itemChildrenWhere)은 일반 계획에서 item_by_parent 의 parent_id 범위로 읽고, 실제로 읽는 행이 **같은 id 를 가리키는
// 행 수**를 넘지 않고, 그 색인에서 읽은 쪽 수가 색인 전체의 일부다 - 프로젝트의 항목 이력이나 부모 있는 행 전체를 훑지 않는다.
// 자료는 여러 프로젝트에 같은 이름의 부모 P 를 두고(「id 는 사실상 전역 유일」에 기대지 않는다) 그 P 마다 자식을, 다른 부모 Q… 를
// 가리키는 자식을 훨씬 많이(부모 id 마다 따로 - 같은 키는 B-tree 가 한 줄로 묶어 색인이 작아진다. 색인을 훑으면 쪽 수로 드러나게),
// 부모 없는 이력을 넣는다. 결과는 그 좌표의 자식(같은 프로젝트 NULL
// 표기 · 다른 프로젝트 명시 표기)과 정확히 같다.
//
// ★ 일반 계획(plan_cache_mode = force_generic_plan)으로 잰다 - 서버는 pgx 의 문 캐시로 이 문장을 prepared 문으로 두고 여섯 번째
// 실행부터 값을 모르는 계획으로 바꿀 수 있다(event_project_kind_plan_test.go 의 ★). 마디 이름보다 읽은 행 · 쪽 수를 판정한다.
func TestItemChildrenWhereReadsOnlyThatParentID(t *testing.T) {
	ctx := context.Background()
	s := newPGStore(t, lockTimeout)
	pgExec(t, s, `
		INSERT INTO project(id, path, created_at) SELECT 'p' || lpad(i::text, 2, '0'), '/r/' || i, 't' FROM generate_series(0, 39) AS i;
		INSERT INTO item(project, id, title, body, created_at)
		  SELECT 'p' || lpad((i % 40)::text, 2, '0'), 'h' || i, 't', 'b', 't' FROM generate_series(1, 20000) AS i;
		INSERT INTO item(project, id, title, body, created_at)
		  SELECT 'p' || lpad(i::text, 2, '0'), v, 't', 'b', 't' FROM generate_series(0, 39) AS i, (VALUES ('P'), ('Q')) AS x(v);
		INSERT INTO item(project, id, title, body, created_at, parent_id)
		  SELECT 'p' || lpad((i % 40)::text, 2, '0'), 'c' || i, 't', 'b', 't', 'P' FROM generate_series(0, 119) AS i;
		INSERT INTO item(project, id, title, body, created_at, parent_id)
		  SELECT 'p' || lpad((i % 40)::text, 2, '0'), 'd' || i, 't', 'b', 't', 'Q' || i FROM generate_series(0, 19999) AS i;
		INSERT INTO item(project, id, title, body, created_at, parent_project, parent_id) VALUES
		  ('p08', 'x1', 't', 'b', 't', 'p07', 'P'), ('p09', 'x2', 't', 'b', 't', 'p07', 'P');
		ANALYZE item;`)
	sameID := pgCount(t, s, `SELECT count(*) FROM item WHERE parent_id = 'P'`)
	ixPages := pgCount(t, s, `SELECT relpages FROM pg_class WHERE relname = 'item_by_parent'`)
	if ixPages < 40 {
		t.Fatalf("전제가 깨졌다 - item_by_parent 가 %d 쪽뿐이다(색인 전체 훑기와 범위 읽기를 쪽 수로 못 가른다)", ixPages)
	}

	c, err := s.db.raw.Conn(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	simple := pgx.QueryExecModeSimpleProtocol
	if _, err := c.ExecContext(ctx, `SET plan_cache_mode = force_generic_plan`, simple); err != nil {
		t.Fatal(err)
	}
	bound, err := enginePG.bind(`SELECT project, id FROM item WHERE ` + itemChildrenWhere + ` ORDER BY project, id`)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := c.ExecContext(ctx, "PREPARE children AS "+bound, simple); err != nil {
		t.Fatalf("PREPARE: %v", err)
	}
	rows, err := c.QueryContext(ctx, "EXECUTE children('P', 'p07')", simple)
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for rows.Next() {
		var p, id string
		if err := rows.Scan(&p, &id); err != nil {
			t.Fatal(err)
		}
		got = append(got, p+"/"+id)
	}
	if err := rows.Close(); err != nil {
		t.Fatal(err)
	}
	if want := []string{"p07/c47", "p07/c7", "p07/c87", "p08/x1", "p09/x2"}; !slices.Equal(got, want) {
		t.Fatalf("p07/P 의 자식이 %q 다(기대 %q)", got, want)
	}

	assertReadsOnlyThatParentID(t, c, "children('P', 'p07')", "(parent_id = $1)", sameID, ixPages)

	// 부모 pick 의 열린 자식 셈 · 목록(readOpenChildren - 쓰기 잠금 안에서도 돈다)도 같은 범위 하나로 읽는다.
	args := "'P', 'p07', 'done', 'dropped'"
	for name, q := range map[string]string{"opencount": openChildCountSQL(itemChildrenWhere), "openlist": openChildListSQL(itemChildrenWhere, 2)} {
		bound, err := enginePG.bind(q)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := c.ExecContext(ctx, "PREPARE "+name+" AS "+bound, simple); err != nil {
			t.Fatalf("PREPARE %s: %v", name, err)
		}
		exec := name + "(" + args + ")"
		if name == "openlist" {
			exec = name + "(" + args + ", 'p07', 'p08', 3)"
		}
		assertReadsOnlyThatParentID(t, c, exec, "(parent_id = $1)", sameID, ixPages)
	}
}

// assertReadsOnlyThatParentID 는 준비된 문 exec 의 일반 계획이 item_by_parent 의 parent_id 범위(Index Cond 에 cond)로, 같은 id 를
// 가리키는 행 수(sameID)를 넘지 않게 · 색인 쪽(ixPages)의 4분의 1 안에서 읽는지 잰다. 그 계획을 돌려준다(보고 · 기록용).
func assertReadsOnlyThatParentID(t *testing.T, c *sql.Conn, exec, cond string, sameID, ixPages int64) string {
	t.Helper()
	ctx := context.Background()
	simple := pgx.QueryExecModeSimpleProtocol
	var raw string
	if err := c.QueryRowContext(ctx, "EXPLAIN (ANALYZE, BUFFERS, FORMAT JSON) EXECUTE "+exec, simple).Scan(&raw); err != nil {
		t.Fatalf("EXPLAIN: %v", err)
	}
	var plans []struct {
		Plan parentPlanNode `json:"Plan"`
	}
	if err := json.Unmarshal([]byte(raw), &plans); err != nil || len(plans) != 1 {
		t.Fatalf("계획을 못 읽었다(%v): %s", err, raw)
	}
	var bad []string
	used := false
	var ixBlocks float64
	plans[0].Plan.walk(func(n parentPlanNode) {
		if n.Relation != "item" && !strings.HasPrefix(n.Index, "item") {
			return
		}
		switch {
		case n.Type == "Seq Scan":
			bad = append(bad, "item 을 Seq Scan 으로 읽는다")
		case n.Index != "" && n.Index != "item_by_parent":
			bad = append(bad, n.Type+" "+n.Index+" 로 읽는다")
		case n.Index == "item_by_parent":
			used = true
			ixBlocks += n.Hit + n.Read // Index Scan 이면 힙 쪽도 든다 - 그래도 색인 전체보다 훨씬 적어야 한다
			if !strings.Contains(n.IndexCond, cond) {
				bad = append(bad, "parent_id 가 범위 조건이 아니다: "+n.IndexCond)
			}
		}
		loops := max(n.Loops, 1)
		if read := n.Rows*loops + n.Filtered + n.Rechecked; read > float64(sameID) {
			bad = append(bad, fmt.Sprintf("%s %s 가 %.0f 행을 읽는다", n.Type, n.Index, read))
		}
	})
	if !used {
		bad = append(bad, "item_by_parent 를 안 탄다")
	}
	// 행 수만으로는 색인 안에서 얼마나 훑었는지 안 보인다(앞 칸이 아닌 칸의 조건도 Index Cond 로 나와 걸러진 행이 0 이다). 읽은
	// 쪽 수가 색인 전체의 4분의 1 을 넘으면 parent_id 범위가 아니라 색인을 훑은 것이다.
	if ixBlocks*4 > float64(ixPages) {
		bad = append(bad, fmt.Sprintf("item_by_parent 로 %.0f 쪽을 읽는다(색인 %d 쪽)", ixBlocks, ixPages))
	}
	if len(bad) > 0 {
		t.Fatalf("%s 의 일반 계획이 어긋났다(같은 id 를 가리키는 행 %d) - %s:\n%s", exec, sameID, strings.Join(bad, "; "), raw)
	}
	return fmt.Sprintf("item_by_parent 로 %.0f 쪽(색인 %d 쪽)", ixBlocks, ixPages)
}

// 칸반 · 대시보드의 자식 셈(readChildCountsOf - childCountSQL)은 이번 응답에 실을 카드 id 의 parent_id 범위로 읽는다: 큰 이력(다른 프로젝트의
// 가족 이력 · 같은 프로젝트의 지난 부모들) 옆 작은 프로젝트의 카드 둘을 세도, 읽는 행은 그 두 id 를 가리키는 행 수를 넘지 않고 색인의 일부만
// 읽는다. 옛 프로젝트 전체 셈(parent_id IS NOT NULL AND COALESCE(parent_project, project) = ?)은 부모 있는 행 전체를 훑는다 - 같은 자료에서
// 그 계획을 함께 찍어 기록에 남긴다. 결과(셈)는 그 좌표의 자식과 정확히 같다.
func TestBoardChildCountReadsOnlyTheShownParents(t *testing.T) {
	ctx := context.Background()
	s := newPGStore(t, lockTimeout)
	pgExec(t, s, `
		INSERT INTO project(id, path, created_at) SELECT 'p' || lpad(i::text, 2, '0'), '/r/' || i, 't' FROM generate_series(0, 39) AS i;
		INSERT INTO project(id, path, created_at) VALUES ('sm', '/r/sm', 't');
		INSERT INTO item(project, id, title, body, created_at)
		  SELECT 'p' || lpad(i::text, 2, '0'), v, 't', 'b', 't' FROM generate_series(0, 39) AS i, (VALUES ('a'), ('b')) AS x(v);
		INSERT INTO item(project, id, title, body, created_at, parent_id)
		  SELECT 'p' || lpad((i % 40)::text, 2, '0'), 'd' || i, 't', 'b', 't', 'Q' || i FROM generate_series(0, 19999) AS i;
		INSERT INTO item(project, id, title, body, created_at, parent_id)
		  SELECT 'p' || lpad((i % 40)::text, 2, '0'), 'e' || i, 't', 'b', 't', 'a' FROM generate_series(0, 79) AS i;
		INSERT INTO item(project, id, title, body, created_at) VALUES ('sm', 'a', 't', 'b', 't'), ('sm', 'b', 't', 'b', 't'), ('sm', 'c', 't', 'b', 't');
		INSERT INTO item(project, id, title, body, created_at, state, parent_id)
		  SELECT 'sm', 'old' || i, 't', 'b', 't', 'done', 'past' || (i % 2000) FROM generate_series(0, 7999) AS i;
		INSERT INTO item(project, id, title, body, created_at, parent_id) VALUES ('sm', 'k1', 't', 'b', 't', 'a'), ('sm', 'k3', 't', 'b', 't', 'b');
		INSERT INTO item(project, id, title, body, created_at, state, parent_id) VALUES ('sm', 'k2', 't', 'b', 't', 'done', 'a');
		INSERT INTO item(project, id, title, body, created_at, parent_project, parent_id) VALUES ('p03', 'x1', 't', 'b', 't', 'sm', 'a');
		ANALYZE item;`)
	sameID := pgCount(t, s, `SELECT count(*) FROM item WHERE parent_id IN ('a', 'b', 'c')`)
	ixPages := pgCount(t, s, `SELECT relpages FROM pg_class WHERE relname = 'item_by_parent'`)
	if ixPages < 40 {
		t.Fatalf("전제가 깨졌다 - item_by_parent 가 %d 쪽뿐이다", ixPages)
	}
	var got map[string]model.ChildCount
	if err := s.readTx(ctx, func(q *txConn) (err error) {
		got, err = readChildCountsOf(ctx, q, "sm", []string{"c", "a", "b", "a"})
		return err
	}); err != nil {
		t.Fatal(err)
	}
	want := map[string]model.ChildCount{"a": {Total: 3, Open: 2}, "b": {Total: 1, Open: 1}}
	if len(got) != len(want) || got["a"] != want["a"] || got["b"] != want["b"] {
		t.Fatalf("sm 의 자식 셈 = %v - %v 여야 한다(자식 없는 c 는 키가 없다, 다른 프로젝트의 같은 id 부모는 세지 않는다)", got, want)
	}

	c, err := s.db.raw.Conn(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	simple := pgx.QueryExecModeSimpleProtocol
	if _, err := c.ExecContext(ctx, `SET plan_cache_mode = force_generic_plan`, simple); err != nil {
		t.Fatal(err)
	}
	bound, err := enginePG.bind(childCountSQL(3))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := c.ExecContext(ctx, "PREPARE shown AS "+bound, simple); err != nil {
		t.Fatalf("PREPARE: %v", err)
	}
	plan := assertReadsOnlyThatParentID(t, c, "shown('done', 'dropped', 'a', 'b', 'c', 'sm')", "(parent_id = ANY", sameID, ixPages)
	// 옛 프로젝트 전체 셈의 계획(기록용 - 단정하지 않는다): 같은 자료에서 몇 쪽 · 몇 행을 읽는지.
	old, err := enginePG.bind(`SELECT parent_id, count(*) FROM item WHERE parent_id IS NOT NULL AND COALESCE(parent_project, project) = ? GROUP BY parent_id`)
	if err != nil {
		t.Fatal(err)
	}
	var raw string
	if _, err := c.ExecContext(ctx, "PREPARE whole AS "+old, simple); err != nil {
		t.Fatalf("PREPARE: %v", err)
	}
	if err := c.QueryRowContext(ctx, "EXPLAIN (ANALYZE, BUFFERS, FORMAT JSON) EXECUTE whole('sm')", simple).Scan(&raw); err != nil {
		t.Fatal(err)
	}
	var plans []struct {
		Plan parentPlanNode `json:"Plan"`
	}
	if err := json.Unmarshal([]byte(raw), &plans); err != nil || len(plans) != 1 {
		t.Fatalf("옛 계획을 못 읽었다(%v)", err)
	}
	var blocks, rows float64
	plans[0].Plan.walk(func(n parentPlanNode) {
		if n.Relation == "item" || strings.HasPrefix(n.Index, "item") {
			blocks += n.Hit + n.Read
			rows += n.Rows*max(n.Loops, 1) + n.Filtered + n.Rechecked
		}
	})
	t.Logf("응답 카드 셈: %s · 그 id 를 가리키는 행 %d / 옛 프로젝트 전체 셈: %.0f 쪽 · %.0f 행", plan, sameID, blocks, rows)
}

// 판올림 실행기는 이름 찾기를 원장 스키마(public)에 묶는다(engine.ledgerPin): search_path 에서 public 보다 앞선 스키마(shadow, 소유 역할이
// 쓸 수 있다)에 동명 표 item 과 행을 두고 26→27 을 올리면, 칸 둘 · 색인은 public.item 에만 생기고 shadow 의 표 · 칸 · 행은 그대로다.
// 판 행은 public.schema_version 에 하나(27)만 더해진다. 묶지 않으면 증분 SQL 의 `ALTER TABLE item` 이 shadow.item 을 바꾸고 판만 오른다.
func TestMigrateUpStaysInTheLedgerSchema(t *testing.T) {
	_, fresh27 := ledgerAtVersion(t, 27)
	want27 := catalogSnapshot(t, fresh27)

	path, s := ledgerAtVersion(t, 26)
	for _, q := range []string{
		`CREATE SCHEMA shadow AUTHORIZATION ` + pg.OwnerRole,
		`CREATE TABLE shadow.item (project text, id text)`,
		`INSERT INTO shadow.item VALUES ('p', 'a')`,
		`ALTER TABLE shadow.item OWNER TO ` + pg.OwnerRole,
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
	if !slices.Contains(before, "rel item r") {
		t.Fatalf("전제가 깨졌다 - shadow 에 동명 표가 없다: %q", before)
	}

	if err := raiseLedger(t, path, 27, nil); err != nil {
		t.Fatalf("search_path 앞에 동명 표가 있는 26→27 판올림: %v", err)
	}
	if got := shadow(); !slices.Equal(got, before) {
		added, removed := catalogDiff(before, got)
		t.Fatalf("판올림이 shadow 의 객체를 바꿨다: 더함 %q 지움 %q", added, removed)
	}
	if n := pgCount(t, s, `SELECT count(*) FROM shadow.item WHERE project = 'p' AND id = 'a'`); n != 1 {
		t.Fatalf("shadow 의 행이 바뀌었다(%d - 1 이어야 한다)", n)
	}
	pgExec(t, s, `DROP SCHEMA shadow CASCADE`)
	pgExec(t, s, `DO $$ BEGIN EXECUTE format('ALTER DATABASE %I RESET search_path', current_database()); END $$`)
	if v := pgCount(t, s, `SELECT max(version) FROM public.schema_version`); v != 27 {
		t.Fatalf("올린 판이 %d 다(27 이어야 한다)", v)
	}
	if n := pgCount(t, s, `SELECT count(*) FROM public.schema_version WHERE version = 27`); n != 1 {
		t.Fatalf("판 27 행이 %d 개다(1 이어야 한다)", n)
	}
	if got := catalogSnapshot(t, s); !slices.Equal(got, want27) {
		added, removed := catalogDiff(want27, got)
		t.Fatalf("26→27 올린 public 이 갓 깐 판 27 과 다르다: 더함 %q 지움 %q", added, removed)
	}
}

// 기준선 단은 이름 찾기를 묶지 않지만(준비가 스스로 정한다) 판 행은 원장 스키마로 한정해 적는다(engine.versionTable): search_path 맨 앞에
// 빈 스키마(shadow)가 있어 기준선이 그쪽에 깔리면 판 행을 public 에 못 적어 통째로 되감긴다 - 원장 스키마 밖에 깔린 원장에 기준선 판을 적지 않는다.
func TestBaselineVersionRowStaysInTheLedgerSchema(t *testing.T) {
	dsn := storetest.NewBare(t, "")
	s := pgOpen(t, dsn)
	pgExec(t, s, `CREATE EXTENSION pg_trgm SCHEMA public`) // 준비의 IF NOT EXISTS 가 건너뛰게 - 확장이 shadow 에 깔려 다른 자리에서 서지 않게
	pgExec(t, s, `CREATE SCHEMA shadow`)
	pgExec(t, s, `GRANT USAGE, CREATE ON SCHEMA shadow TO PUBLIC`) // 기준선은 소유 역할로 표를 만든다 - 쓸 수 없는 스키마는 search_path 에서 빠진다
	pgExec(t, s, `DO $$ BEGIN EXECUTE format('ALTER DATABASE %I SET search_path = shadow, public', current_database()); END $$`)
	s.db.raw.SetMaxIdleConns(0)

	err := MigrateTo(context.Background(), dsn, pg.BaselineVersion, quietLog())
	if err == nil {
		t.Fatal("기준선이 원장 스키마 밖에 깔렸는데 판 행을 적고 성공했다")
	}
	if !strings.Contains(err.Error(), "버전 기록 실패") {
		t.Fatalf("판 행을 적는 자리가 아닌 데서 멈췄다(이 시험이 재는 것이 아니다): %v", err)
	}
	if n := pgCount(t, s, `SELECT count(*) FROM pg_class c JOIN pg_namespace n ON n.oid = c.relnamespace
		WHERE n.nspname IN ('shadow', 'public') AND c.relkind = 'r'`); n != 0 {
		t.Fatalf("되감기지 않았다 - 표 %d 개가 남았다", n)
	}
}
