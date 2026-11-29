package store

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/kweiza/flightdeck/internal/store/pg"
)

// `fd migrate --to N`(N 이 지금 판보다 낮다)의 내림을 잠근다: 인덱스만 더한 증분만 내리고(DownSteps), 내리면 그 인덱스와 판 행만
// 사라지고 행은 그대로이며, 다시 올리면 같은 인덱스가 선다. 그 아래로는 거절하고 아무것도 안 바꾼다.

// 내릴 수 있는 증분은 인덱스만 더한 것뿐이다. SQLite 증분 가운데 지금은 019 하나이고, 두 엔진의 019 가 같은 인덱스를 더한다.
// 그 위의 020(계정 · 귀속)은 표 · 칸을 더하고 옛 행에 값을 쓰며, 021(암호 재설정 링크)은 표를 더하므로 내리지 않는다 - 판 20 원장은
// 19 로, 판 21 원장은 20 으로 못 내린다. 19 위의 판마다 그 판의 증분에서 선다(위에서부터 처음 만나는 인덱스만이 아닌 증분).
func TestDownStepsLowerOnlyIndexOnlySteps(t *testing.T) {
	var downable []int
	for _, m := range migrations {
		if _, ok := pg.IndexOnly(m.SQL); ok {
			downable = append(downable, m.To)
		}
	}
	if !slices.Equal(downable, []int{19}) {
		t.Fatalf("인덱스만 더한 SQLite 증분이 %v 다(기대 [19]) - 내림 · 이관 판 범위가 바뀐다", downable)
	}
	var lite, pgSide []string
	for _, m := range migrations {
		if m.To == 19 {
			lite, _ = pg.IndexOnly(m.SQL)
		}
	}
	for _, st := range pg.Steps {
		if st.To == 19 {
			pgSide, _ = pg.IndexOnly(st.SQL)
		}
	}
	if !slices.Equal(lite, pgSide) || !slices.Equal(lite, []string{"event_by_project_kind"}) {
		t.Fatalf("두 엔진의 019 가 더하는 인덱스가 다르다: SQLite %v · Postgres %v", lite, pgSide)
	}

	got, err := DownSteps(19, 18, migrations)
	if err != nil || len(got) != 1 || got[0].To != 19 {
		t.Fatalf("19→18: %v, %v", got, err)
	}
	type refusal struct {
		from, to int
		want     string
	}
	refusals := []refusal{
		{19, 17, "증분 18"},
		{19, 19, "더 낮은 판으로만"},
		{18, 19, "더 낮은 판으로만"},
		{2, 1, "증분 2"},
	}
	for v := 20; v <= SchemaVersion; v++ {
		refusals = append(refusals, refusal{v, v - 1, fmt.Sprintf("증분 %d", v)}, refusal{v, 18, fmt.Sprintf("증분 %d", v)})
	}
	for _, c := range refusals {
		if _, err := DownSteps(c.from, c.to, migrations); err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%d→%d 를 받았거나 사유가 다르다(기대 %q): %v", c.from, c.to, c.want, err)
		}
	}
	if _, err := DownSteps(19, 18, nil); err == nil || !strings.Contains(err.Error(), "증분이 아니다") {
		t.Errorf("증분 목록에 없는 판을 내렸다: %v", err)
	}
}

// downFacts 는 원장의 판 · 판 19 행 수 · event_by_project_kind 의 있음 · event 행 수다. 엔진마다 카탈로그 질의가 다르다.
func downFacts(t *testing.T, s *Store) (version int, row19 int, index bool, events int) {
	t.Helper()
	ctx := context.Background()
	q := `SELECT max(version), (SELECT count(*) FROM schema_version WHERE version = 19), (SELECT count(*) FROM event) FROM schema_version`
	if err := s.db.QueryRowContext(ctx, q).Scan(&version, &row19, &events); err != nil {
		t.Fatal(err)
	}
	cat := `SELECT count(*) FROM sqlite_master WHERE type = 'index' AND name = 'event_by_project_kind'`
	if s.db.eng == enginePG {
		cat = `SELECT count(*) FROM pg_class WHERE relkind = 'i' AND relname = 'event_by_project_kind'`
	}
	var n int
	if err := s.db.QueryRowContext(ctx, cat).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return version, row19, n == 1, events
}

// 두 엔진에서: 판 19 원장을 18 로 내리면 그 인덱스와 판 19 행만 사라지고 행은 그대로다. 더 내리기(17)는 거절하고 아무것도 안
// 바꾼다. 다시 올리면 같은 인덱스가 선다. 19 위로 올린 원장은 한 판도 못 내린다(증분 020 · 021 은 인덱스만 더한 것이 아니다).
func TestMigrateDownIsLossless(t *testing.T) {
	ctx := context.Background()
	for _, eng := range []string{"sqlite", "postgres"} {
		t.Run(eng, func(t *testing.T) {
			path, s := ledgerAtVersion(t, eng, 19)
			if _, err := s.db.ExecContext(ctx, `INSERT INTO event(at, project, kind, payload) VALUES (?, 'p', 'item.finish', '{}')`,
				fmtTime(time.Now())); err != nil {
				t.Fatal(err)
			}
			if v, r, idx, n := downFacts(t, s); v != 19 || r != 1 || !idx || n != 1 {
				t.Fatalf("전제가 깨졌다: 판 %d · 판 19 행 %d · 인덱스 %v · 이벤트 %d", v, r, idx, n)
			}

			if err := MigrateTo(ctx, path, 18, quietLog()); err != nil {
				t.Fatalf("19→18 내림: %v", err)
			}
			if v, r, idx, n := downFacts(t, s); v != 18 || r != 0 || idx || n != 1 {
				t.Fatalf("내린 뒤: 판 %d · 판 19 행 %d · 인덱스 %v · 이벤트 %d(기대 18 · 0 · false · 1)", v, r, idx, n)
			}
			if eng == "sqlite" {
				if bs := backupsOf(t, path); len(bs) != 0 {
					t.Errorf("내림이 판올림 전 백업을 떴다: %v", bs)
				}
			}

			// SQLite 의 증분 018 은 표를 바꾼 증분이고, Postgres 의 판 18 은 기준선이다 - 사유가 엔진마다 다르다.
			why := "인덱스만 더한 것이 아니라"
			if eng == "postgres" {
				why = "기준선은 내리지 않는다"
			}
			if err := MigrateTo(ctx, path, 17, quietLog()); err == nil || !strings.Contains(err.Error(), why) {
				t.Fatalf("18→17 을 받았거나 사유가 다르다(기대 %q): %v", why, err)
			}
			if v, _, _, n := downFacts(t, s); v != 18 || n != 1 {
				t.Fatalf("거절했는데 원장이 바뀌었다: 판 %d · 이벤트 %d", v, n)
			}

			// 다시 올린다.
			up := func(target int) {
				t.Helper()
				if err := raiseLedger(t, path, target, nil); err != nil {
					t.Fatalf("판 %d 로 다시 올리기: %v", target, err)
				}
			}
			up(19)
			if v, r, idx, n := downFacts(t, s); v != 19 || r != 1 || !idx || n != 1 {
				t.Fatalf("다시 올린 뒤: 판 %d · 판 19 행 %d · 인덱스 %v · 이벤트 %d", v, r, idx, n)
			}

			// 19 위의 판은 내리지 않는다 - 판마다 한 판 내리기를 거절하고 아무것도 안 바꾼다(인덱스 · 판 19 행 · 행 그대로).
			for v := 20; v <= SchemaVersion; v++ {
				up(v)
				if err := MigrateTo(ctx, path, v-1, quietLog()); err == nil || !strings.Contains(err.Error(), fmt.Sprintf("증분 %d", v)) {
					t.Fatalf("%d→%d 를 받았거나 사유가 다르다: %v", v, v-1, err)
				}
				if got, r, idx, n := downFacts(t, s); got != v || r != 1 || !idx || n != 1 {
					t.Fatalf("%d→%d 를 거절했는데 원장이 바뀌었다: 판 %d · 판 19 행 %d · 인덱스 %v · 이벤트 %d", v, v-1, got, r, idx, n)
				}
			}
		})
	}
}
