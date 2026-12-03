package main

import (
	"context"
	"database/sql"
	"encoding/json"
	"maps"
	"regexp"
	"strings"
	"testing"

	"github.com/kweiza/flightdeck/internal/model"
	"github.com/kweiza/flightdeck/internal/store"
	"github.com/kweiza/flightdeck/internal/store/storetest"
)

// bfCLILedger 는 판이 맞은 원장에 「A 를 마무리하며 followups 로 B 를 만든」 기록 한 쌍과, 다른 세션에 마무리 기록 없이 후속만 남은 M 을 심는다.
// 짝짓기 · 판정의 세부는 store 시험이 잰다 - 여기서는 명령의 입구(플래그 · 출력 · 지문 왕복 · 판 거절)만 잰다.
func bfCLILedger(t *testing.T) (string, *sql.DB) {
	t.Helper()
	ctx := context.Background()
	dsn := storetest.NewBare(t, "")
	if err := store.Migrate(ctx, dsn, nil); err != nil {
		t.Fatal(err)
	}
	st, err := store.Open(dsn)
	if err != nil {
		t.Fatal(err)
	}
	if err := st.UpsertProject(ctx, model.Project{ID: "p", Path: "/repo/p"}); err != nil {
		t.Fatal(err)
	}
	st.Close()
	db, err := sql.Open("pgx", dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	exec := func(q string, args ...any) {
		t.Helper()
		if _, err := db.Exec(q, args...); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}
	for _, it := range [][2]string{{"A", "2026-01-01T00:00:00Z"}, {"B", "2026-01-01T00:00:10Z"}} {
		exec(`INSERT INTO item(project, id, title, body, paths, labels, state, created_at) VALUES ('p', $1, $1, 'b', '[]', '[]', 'done', $2)`,
			it[0], it[1])
	}
	ev := func(at, session, kind string, payload map[string]any) {
		b, _ := json.Marshal(payload)
		exec(`INSERT INTO event(at, project, session_id, kind, payload) VALUES ($1, 'p', $2, $3, $4)`, at, session, kind, string(b))
	}
	ev("2026-01-01T00:00:11Z", "s1", "item.finish", map[string]any{"item": "A", "mode": "done", "count": 1, store.TxOutcomeKey: store.TxCommitted})
	ev("2026-01-01T00:00:12Z", "s1", "item.followup_created", map[string]any{"item": "B", "why": "w", store.TxOutcomeKey: store.TxCommitted})
	ev("2026-01-01T00:00:13Z", "s2", "item.followup_created", map[string]any{"item": "M", "why": "w", store.TxOutcomeKey: store.TxCommitted})
	return dsn, db
}

// bfState 는 B 의 부모 좌표(같은 프로젝트면 parent_project 가 비어 있다)와 이벤트 수다(원장 변화 0 단정의 좌표).
func bfState(t *testing.T, db *sql.DB) string {
	t.Helper()
	var parent string
	var events int
	if err := db.QueryRow(`SELECT COALESCE(COALESCE(parent_project, project) || '/' || parent_id, '-') FROM item WHERE project = 'p' AND id = 'B'`).Scan(&parent); err != nil {
		t.Fatal(err)
	}
	if err := db.QueryRow(`SELECT count(*) FROM event`).Scan(&events); err != nil {
		t.Fatal(err)
	}
	return parent + " events=" + itoa(int64(events))
}

var bfPrinted = regexp.MustCompile(`(?m)^ {4}(fd migrate backfill-parents(?: --restore)? --expect [0-9a-f]{16})$`)

// printedRun 은 출력에 실린 본 실행 명령 줄을 **그대로** 잘라 같은 --db 로 돌린다(사람이 복사해 붙이는 길 - 명령 문법과 출력이 어긋나면
// 여기서 선다).
func printedRun(t *testing.T, h *harness, dsn, out string) (int, string) {
	t.Helper()
	m := bfPrinted.FindStringSubmatch(out)
	if m == nil {
		t.Fatalf("출력에 본 실행 명령 줄이 없다: %s", out)
	}
	args := append(strings.Fields(m[1])[1:], "--db", dsn)
	return h.run("", args...)
}

// 마른 실행 → 출력에 실린 명령 그대로 본 실행 → 다시 돌리면 쓰기 0 → 낡은 지문은 원장을 안 바꾸고 새 지문을 실은 명령을 낸다 →
// --restore 도 같은 왕복으로 뗀다. 출력에 접속 URL 이 없다.
func TestMigrateBackfillParentsRoundTripsThePrintedCommand(t *testing.T) {
	h := newHarness(t)
	dsn, db := bfCLILedger(t)
	before := bfState(t, db)

	rc, dry := h.run("", "migrate", "backfill-parents", "--db", dsn, "--dry-run")
	if rc != 0 || !strings.Contains(dry, "후속 기록이 가리킨 항목 2 = 채움 1 + 그대로(이미 부모가 있다) 0 + 비움 1") ||
		!strings.Contains(dry, "p/M ← -") || !strings.Contains(dry, store.BackfillPairMissing) || !strings.Contains(dry, "미리 보기") {
		t.Fatalf("마른 실행 rc=%d, 셈 · 비움 목록이 틀렸다: %s", rc, dry)
	}
	if got := bfState(t, db); got != before {
		t.Fatalf("마른 실행이 원장을 바꿨다: %s → %s", before, got)
	}

	rc, run := printedRun(t, h, dsn, dry)
	if rc != 0 || !strings.Contains(run, "적용했다: 1 항목") {
		t.Fatalf("출력의 명령으로 본 실행이 rc=%d: %s", rc, run)
	}
	applied := bfState(t, db)
	if !strings.HasPrefix(applied, "p/A ") {
		t.Fatalf("B 의 부모가 A 가 아니다: %s", applied)
	}

	rc, again := h.run("", "migrate", "backfill-parents", "--db", dsn, "--dry-run")
	if rc != 0 || !strings.Contains(again, "= 채움 0 + 그대로(이미 부모가 있다) 1 + 비움 1") {
		t.Fatalf("다시 잰 마른 실행 rc=%d: %s", rc, again)
	}
	if rc, out := printedRun(t, h, dsn, again); rc != 0 || bfState(t, db) != applied {
		t.Fatalf("재실행이 rc=%d 거나 원장을 바꿨다(%s → %s): %s", rc, applied, bfState(t, db), out)
	}

	// 낡은 지문: 처음 마른 실행의 명령을 지금 원장에 돌린다.
	rc, stale := printedRun(t, h, dsn, dry)
	if rc != 1 || !strings.Contains(stale, "위 목록이 지금 원장이다") || bfState(t, db) != applied {
		t.Fatalf("낡은 지문이 rc=%d 거나 원장을 바꿨다: %s", rc, stale)
	}
	if bfPrinted.FindStringSubmatch(stale)[1] != bfPrinted.FindStringSubmatch(again)[1] {
		t.Fatalf("거절이 실은 명령이 지금 원장의 지문이 아니다:\n%s\n---\n%s", stale, again)
	}

	rc, rdry := h.run("", "migrate", "backfill-parents", "--restore", "--db", dsn, "--dry-run")
	if rc != 0 || !strings.Contains(rdry, "소급 기록이 있는 항목 1 = 뗌 1") || !strings.Contains(rdry, "--restore --expect ") {
		t.Fatalf("되돌리기 마른 실행 rc=%d: %s", rc, rdry)
	}
	if rc, out := printedRun(t, h, dsn, rdry); rc != 0 || !strings.Contains(out, "되돌렸다: 1 항목") || !strings.HasPrefix(bfState(t, db), "- ") {
		t.Fatalf("되돌리기 rc=%d, B 의 부모 %s: %s", rc, bfState(t, db), out)
	}
	for _, out := range []string{dry, run, again, stale, rdry} {
		if strings.Contains(out, dsn) {
			t.Fatalf("출력에 접속 URL 이 실렸다: %s", out)
		}
	}
}

// 사용법 거절은 2 이고 원장을 안 연다: 지문 없는 본 실행 · 마른 실행과 지문을 함께 · 꼴이 틀린 지문 · 남은 인자.
func TestMigrateBackfillParentsRefusesAmbiguousFlags(t *testing.T) {
	h := newHarness(t)
	dsn, db := bfCLILedger(t)
	before := bfState(t, db)
	for _, c := range []struct {
		args []string
		want string
	}{
		{[]string{"--db", dsn}, "기대 지문이 없다"},
		{[]string{"--db", dsn, "--dry-run", "--expect", "0123456789abcdef"}, "함께 줬다"},
		{[]string{"--db", dsn, "--expect", "0123456789ABCDEF"}, "꼴이 틀렸다"},
		{[]string{"--db", dsn, "--dry-run", "extra"}, "쓰는 법"},
	} {
		rc, out := h.run("", append([]string{"migrate", "backfill-parents"}, c.args...)...)
		if rc != 2 || !strings.Contains(out, c.want) || strings.Contains(out, dsn) {
			t.Fatalf("%q: rc=%d(2 여야 한다), %q 없음: %s", c.args, rc, c.want, out)
		}
	}
	if got := bfState(t, db); got != before {
		t.Fatalf("사용법 거절이 원장을 바꿨다: %s → %s", before, got)
	}
}

// 판이 이 바이너리보다 낮은 원장은 열지 않는다(1, 쓰기 0). 옛 바이너리 · 플래그를 앞에 둔 꼴처럼 하위 동사가 판 맞추기의 남은
// 인자로 떨어지면 판 맞추기는 아무것도 안 하고 2 로 선다 - 소급을 부르려던 명령이 판올림으로 바뀌지 않는다.
func TestMigrateBackfillParentsRefusesAnOlderSchemaAndStrayPositionals(t *testing.T) {
	h := newHarness(t)
	dsn := storetest.NewBare(t, "")
	env := maps.Clone(h.env)
	env[backupDirEnv] = fakeDumpOnPath(t, dsn)
	older := itoa(int64(store.SchemaVersion - 1))
	if rc, out := h.runEnv(env, "", "migrate", "--db", dsn, "--to", older); rc != 0 {
		t.Fatalf("판 %s 깔기 rc=%d: %s", older, rc, out)
	}
	version := func() string {
		t.Helper()
		db, err := sql.Open("pgx", dsn)
		if err != nil {
			t.Fatal(err)
		}
		defer db.Close()
		var v int64
		if err := db.QueryRow(`SELECT max(version) FROM schema_version`).Scan(&v); err != nil {
			t.Fatal(err)
		}
		return itoa(v)
	}
	if v := version(); v != older {
		t.Fatalf("깐 판이 %s 다(%s 여야 한다)", v, older)
	}
	if rc, out := h.runEnv(env, "", "migrate", "backfill-parents", "--db", dsn, "--dry-run"); rc != 1 || !strings.Contains(out, "원장을 못 열었다") {
		t.Fatalf("낮은 판 원장을 rc=%d 로 받았다: %s", rc, out)
	}
	for _, args := range [][]string{
		{"migrate", "--db", dsn, "backfill-parents", "--dry-run"},
		{"migrate", "frobnicate", "--db", dsn},
	} {
		rc, out := h.runEnv(env, "", args...)
		if rc != 2 || !strings.Contains(out, "모르는 migrate 하위 동사나 남은 인자") || !strings.Contains(out, "backfill-parents") {
			t.Fatalf("%q: rc=%d(2 여야 한다): %s", args, rc, out)
		}
		if v := version(); v != older {
			t.Fatalf("%q 가 판을 %s 로 바꿨다", args, v)
		}
	}
}
