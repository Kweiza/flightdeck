package main

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"maps"
	"regexp"
	"strings"
	"testing"

	"github.com/kweiza/flightdeck/internal/model"
	"github.com/kweiza/flightdeck/internal/store"
	"github.com/kweiza/flightdeck/internal/store/storetest"
)

// bfCLILedger 는 판이 맞은 원장에 「A 를 마무리하며 followups 로 B 를 만든」 옛 꼴 한 벌(마무리 판단과 그 링크 · 마무리 기록 · 후속 기록)과,
// 다른 세션에 마무리 기록 없이 후속만 남은 M 을 심는다. 짝짓기 · 증거 · 판정의 세부는 store 시험이 잰다 - 여기서는 명령의 입구(플래그 ·
// 출력 · 지문 왕복 · 자리표시 · 판 거절)만 잰다.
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
	if err := st.UpsertMachine(ctx, model.Machine{ID: "m1", Hostname: "dev"}); err != nil {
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
	exec(`INSERT INTO session(id, project, machine_id, worktree, cc_session_id, state, opened_at) VALUES ('s1', 'p', 'm1', '/w/s1', 's1', 'active',
		'2026-01-01T00:00:00Z')`)
	exec(`INSERT INTO judgment(id, project, session_id, at, kind, title, body) VALUES ('j1', 'p', 's1', '2026-01-01T00:00:10Z', 'handoff', 't', 'b')`)
	exec(`INSERT INTO judgment_link(judgment_id, target_kind, target_id) VALUES ('j1', 'item', 'A'), ('j1', 'item', 'B')`)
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

var bfPrinted = regexp.MustCompile(`(?m)^ {4}(fd migrate backfill-parents(?: --restore)? --expect [0-9a-f]{16}(?: --db ` +
	regexp.QuoteMeta(backfillDBPlaceholder) + `)?)$`)

// printedArgs 는 출력에 실린 본 실행 명령 줄을 **그대로** 잘라 낸 인자다(맨 앞 `fd` 만 뗀다 - 사람이 복사해 붙이는 길, 시험이 아무것도
// 덧붙이지 않는다).
func printedArgs(t *testing.T, out string) []string {
	t.Helper()
	m := bfPrinted.FindStringSubmatch(out)
	if m == nil {
		t.Fatalf("출력에 본 실행 명령 줄이 없다: %s", out)
	}
	return strings.Fields(m[1])[1:]
}

// 원장을 환경(FD_DB)으로 받으면 칠 명령도 --db 없이 나오고, 그 줄을 같은 환경에서 그대로 치면 쓴다. 다시 돌리면 쓰기 0, 낡은 지문은 원장을
// 안 바꾸고 새 지문을 실은 명령을 낸다. 출력에 접속 URL 이 없다.
func TestMigrateBackfillParentsRoundTripsThePrintedCommand(t *testing.T) {
	h := newHarness(t)
	dsn, db := bfCLILedger(t)
	env := maps.Clone(h.env)
	env[dbEnv] = dsn
	before := bfState(t, db)

	rc, dry := h.runEnv(env, "", "migrate", "backfill-parents", "--dry-run")
	if rc != 0 || !strings.Contains(dry, "후속 기록이 가리킨 항목 2 = 채움 1 + 그대로(부모 기록이 이미 있다) 0 + 비움 1") ||
		!strings.Contains(dry, "p/M ← -") || !strings.Contains(dry, store.BackfillPairMissing) || !strings.Contains(dry, "    p/B ← p/A\n") ||
		!strings.Contains(dry, "행 변경 없음 - 이벤트 번호에 틈이 남을 수 있다") || !strings.Contains(dry, "잠금 안 시간") {
		t.Fatalf("마른 실행 rc=%d, 셈 · 채움 · 비움 목록 · 문구가 틀렸다: %s", rc, dry)
	}
	if got := bfState(t, db); got != before {
		t.Fatalf("마른 실행이 원장을 바꿨다: %s → %s", before, got)
	}
	if strings.Contains(dry, "--db") {
		t.Fatalf("환경으로 받은 원장인데 칠 명령에 --db 가 실렸다: %s", dry)
	}

	rc, run := h.runEnv(env, "", printedArgs(t, dry)...)
	if rc != 0 || !strings.Contains(run, "적용했다: 1 항목") {
		t.Fatalf("출력의 명령으로 본 실행이 rc=%d: %s", rc, run)
	}
	applied := bfState(t, db)
	if !strings.HasPrefix(applied, "p/A ") {
		t.Fatalf("B 의 부모가 A 가 아니다: %s", applied)
	}

	rc, again := h.runEnv(env, "", "migrate", "backfill-parents", "--dry-run")
	if rc != 0 || !strings.Contains(again, "= 채움 0 + 그대로(부모 기록이 이미 있다) 1 + 비움 1") {
		t.Fatalf("다시 잰 마른 실행 rc=%d: %s", rc, again)
	}
	if rc, out := h.runEnv(env, "", printedArgs(t, again)...); rc != 0 || bfState(t, db) != applied {
		t.Fatalf("재실행이 rc=%d 거나 원장을 바꿨다(%s → %s): %s", rc, applied, bfState(t, db), out)
	}

	// 낡은 지문: 처음 마른 실행의 명령을 지금 원장에 돌린다.
	rc, stale := h.runEnv(env, "", printedArgs(t, dry)...)
	if rc != 1 || !strings.Contains(stale, "위 목록이 지금 원장이다") || !strings.Contains(stale, "행 변경 없음") || bfState(t, db) != applied {
		t.Fatalf("낡은 지문이 rc=%d 거나 원장을 바꿨다: %s", rc, stale)
	}
	if bfPrinted.FindStringSubmatch(stale)[1] != bfPrinted.FindStringSubmatch(again)[1] {
		t.Fatalf("거절이 실은 명령이 지금 원장의 지문이 아니다:\n%s\n---\n%s", stale, again)
	}
	for _, out := range []string{dry, run, again, stale} {
		if strings.Contains(out, dsn) {
			t.Fatalf("출력에 접속 URL 이 실렸다: %s", out)
		}
	}
}

// --db 를 명시했으면 칠 명령은 URL 대신 자리표시를 싣는다. 그 줄을 그대로 치면 파서가 서고(원장 변화 0), 자리표시를 같은 대상으로 바꿔
// 치면 쓴다 - 환경의 FD_DB 가 다른 원장을 가리켜도 복사한 명령이 그쪽에 커밋하지 않는다.
func TestMigrateBackfillParentsPrintsAPlaceholderForAnExplicitDB(t *testing.T) {
	h := newHarness(t)
	dsn, db := bfCLILedger(t)
	other, otherDB := bfCLILedger(t) // 환경이 가리키는 다른 원장(같은 내용)
	env := maps.Clone(h.env)
	env[dbEnv] = other
	before, otherBefore := bfState(t, db), bfState(t, otherDB)

	rc, dry := h.runEnv(env, "", "migrate", "backfill-parents", "--db", dsn, "--dry-run")
	args := printedArgs(t, dry)
	if rc != 0 || args[len(args)-2] != "--db" || args[len(args)-1] != backfillDBPlaceholder || strings.Contains(dry, dsn) {
		t.Fatalf("마른 실행 rc=%d, 칠 명령 %q: %s", rc, args, dry)
	}
	rc, verbatim := h.runEnv(env, "", args...)
	if rc != 2 || !strings.Contains(verbatim, "자리표시") || bfState(t, db) != before || bfState(t, otherDB) != otherBefore {
		t.Fatalf("자리표시 그대로가 rc=%d 거나 원장을 바꿨다: %s", rc, verbatim)
	}
	filled := append(append([]string{}, args[:len(args)-1]...), dsn)
	if rc, out := h.runEnv(env, "", filled...); rc != 0 || !strings.Contains(out, "적용했다: 1 항목") || bfState(t, otherDB) != otherBefore {
		t.Fatalf("자리표시를 바꿔 친 명령 rc=%d(다른 원장 %s → %s): %s", rc, otherBefore, bfState(t, otherDB), out)
	}
	if !strings.HasPrefix(bfState(t, db), "p/A ") {
		t.Fatalf("B 의 부모가 A 가 아니다: %s", bfState(t, db))
	}
	// 다른 원장에서 받은 지문은 같은 내용의 원장에도 통하지 않는다(지문에 원장 정체가 든다).
	rc, odry := h.runEnv(env, "", "migrate", "backfill-parents", "--dry-run")
	if rc != 0 {
		t.Fatalf("다른 원장 마른 실행 rc=%d: %s", rc, odry)
	}
	cross := append(printedArgs(t, odry), "--db", dsn)
	if rc, out := h.runEnv(env, "", cross...); rc != 1 || !strings.Contains(out, "다른 원장의 지문") {
		t.Fatalf("다른 원장의 지문이 rc=%d: %s", rc, out)
	}

	rc, rdry := h.runEnv(env, "", "migrate", "backfill-parents", "--restore", "--db", dsn, "--dry-run")
	if rc != 0 || !strings.Contains(rdry, "소급 기록이 있는 항목 1 = 뗌 1") || !strings.Contains(rdry, "--restore --expect ") {
		t.Fatalf("되돌리기 마른 실행 rc=%d: %s", rc, rdry)
	}
	rargs := printedArgs(t, rdry)
	rfilled := append(append([]string{}, rargs[:len(rargs)-1]...), dsn)
	if rc, out := h.runEnv(env, "", rfilled...); rc != 0 || !strings.Contains(out, "되돌렸다: 1 항목") || !strings.HasPrefix(bfState(t, db), "- ") {
		t.Fatalf("되돌리기 rc=%d, B 의 부모 %s: %s", rc, bfState(t, db), out)
	}
}

// 사용법 거절은 2 이고 원장을 안 연다: 지문 없는 본 실행 · 마른 실행과 지문을 함께 · 꼴이 틀린 지문 · 남은 인자 · 자리표시 그대로의 --db.
// 꼴 오류 문구는 입력 원문을 싣지 않는다(그 자리에 붙여 넣은 접속 URL 의 비밀번호가 나가지 않게).
func TestMigrateBackfillParentsRefusesAmbiguousFlags(t *testing.T) {
	h := newHarness(t)
	dsn, db := bfCLILedger(t)
	before := bfState(t, db)
	const secret = "postgres://u:s3cr3tpw@h/db"
	for _, c := range []struct {
		args []string
		want string
	}{
		{[]string{"--db", dsn}, "기대 지문이 없다"},
		{[]string{"--db", dsn, "--dry-run", "--expect", "0123456789abcdef"}, "함께 줬다"},
		{[]string{"--db", dsn, "--expect", "0123456789ABCDEF"}, "꼴이 틀렸다"},
		{[]string{"--db", dsn, "--expect", secret}, "꼴이 틀렸다(받은 값 26 바이트)"},
		{[]string{"--db", dsn, "--dry-run", "extra"}, "쓰는 법"},
		{[]string{"--db", backfillDBPlaceholder, "--dry-run"}, "자리표시"},
	} {
		rc, out := h.run("", append([]string{"migrate", "backfill-parents"}, c.args...)...)
		if rc != 2 || !strings.Contains(out, c.want) || strings.Contains(out, dsn) || strings.Contains(out, "s3cr3tpw") {
			t.Fatalf("%q: rc=%d(2 여야 한다), %q 없음: %s", c.args, rc, c.want, out)
		}
	}
	if got := bfState(t, db); got != before {
		t.Fatalf("사용법 거절이 원장을 바꿨다: %s → %s", before, got)
	}
}

// 보고 없이 끝난 실패의 종료 코드: 커밋 결과 미확인은 3(다시 마른 실행으로 대조하라), 그 밖은 1(행 변경 없음).
func TestBackfillFailureExitSeparatesAnUnknownCommit(t *testing.T) {
	var out bytes.Buffer
	if rc := backfillFailureExit(&out, &store.BackfillCommitUnknownError{Err: errors.New("끊겼다")}); rc != exitCommitUnknown ||
		!strings.Contains(out.String(), "커밋 결과 미확인") || !strings.Contains(out.String(), "--dry-run 으로 원장을 대조") ||
		strings.Contains(out.String(), "행 변경 없음") {
		t.Fatalf("결과 모름 rc=%d: %s", rc, out.String())
	}
	out.Reset()
	if rc := backfillFailureExit(&out, errors.New("판단 표 실패")); rc != 1 || !strings.Contains(out.String(), "행 변경 없음") {
		t.Fatalf("그 밖의 실패 rc=%d: %s", rc, out.String())
	}
}

// 채움 목록은 상한까지 한 줄씩이고, 넘으면 남은 수만 낸다(목록 전부는 지문에 든다). 그대로는 지금 부모가 있는 것 · 없는 것으로 나눠 센다.
func TestBackfillReportListsFillsUpToTheCap(t *testing.T) {
	report := func(n int) string {
		rep := store.BackfillReport{Kept: []store.BackfillEntry{
			{Child: model.ItemRef{Project: "p", Item: "k1"}, Parent: &model.ItemRef{Project: "p", Item: "r"}},
			{Child: model.ItemRef{Project: "p", Item: "k2"}},
		}}
		for i := range n {
			rep.Filled = append(rep.Filled, store.BackfillEntry{Child: model.ItemRef{Project: "p", Item: "c" + strings.Repeat("x", i)},
				Parent: &model.ItemRef{Project: "p", Item: "r"}, Depth: 1})
		}
		var out bytes.Buffer
		printBackfillReport(&out, rep)
		return out.String()
	}
	for _, c := range []struct {
		n, lines int
		rest     string
	}{{backfillListCap, backfillListCap, ""}, {backfillListCap + 3, backfillListCap, "    … 그 밖 3 건(목록 전부는 지문에 든다)\n"}} {
		out := report(c.n)
		if got := strings.Count(out, " ← p/r\n"); got != c.lines {
			t.Fatalf("채움 %d 건에 목록 줄 %d (기대 %d)", c.n, got, c.lines)
		}
		if has := strings.Contains(out, "그 밖"); has != (c.rest != "") || (c.rest != "" && !strings.Contains(out, c.rest)) {
			t.Fatalf("채움 %d 건의 남은 수 줄이 틀렸다:\n%s", c.n, out)
		}
		if !strings.Contains(out, "그대로: 지금 부모 있음 1 · 없음 1(") {
			t.Fatalf("그대로의 갈래가 없다:\n%s", out)
		}
	}
}

// 판이 이 바이너리보다 낮은 원장은 열지 않는다(1, 쓰기 0). 옛 바이너리 · 플래그를 앞에 둔 꼴처럼 하위 동사가 판 맞추기의 남은
// 인자로 떨어지면 판 맞추기는 아무것도 안 하고 2 로 선다 - 소급을 부르려던 명령이 판올림으로 바뀌지 않는다. 그 문구는 남은 인자의
// 원문을 싣지 않는다. `fd version` 은 하위 동사 목록을 낸다(옛 판은 목록이 없다 - 치기 전에 판을 본다).
func TestMigrateBackfillParentsRefusesAnOlderSchemaAndStrayPositionals(t *testing.T) {
	h := newHarness(t)
	if rc, out := h.run("", "version"); rc != 0 || !strings.Contains(out, "fd api=") || !strings.Contains(out, "migrate=backfill-parents,") {
		t.Fatalf("fd version rc=%d: %s", rc, out)
	}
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
		{"migrate", "--db", dsn, "postgres://u:s3cr3tpw@h/db"},
	} {
		rc, out := h.runEnv(env, "", args...)
		if rc != 2 || !strings.Contains(out, "모르는 migrate 하위 동사나 남은 인자") || !strings.Contains(out, "backfill-parents") ||
			strings.Contains(out, "s3cr3tpw") || strings.Contains(out, "frobnicate") {
			t.Fatalf("%q: rc=%d(2 여야 한다): %s", args, rc, out)
		}
		if v := version(); v != older {
			t.Fatalf("%q 가 판을 %s 로 바꿨다", args, v)
		}
	}
}
