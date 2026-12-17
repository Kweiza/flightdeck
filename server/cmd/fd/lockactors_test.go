package main

import (
	"context"
	"database/sql"
	"maps"
	"path/filepath"
	"strings"
	"testing"

	"github.com/kweiza/flightdeck/internal/model"
	"github.com/kweiza/flightdeck/internal/store"
	"github.com/kweiza/flightdeck/internal/store/storetest"
)

// `fd migrate lock-actors` 의 네 갈래를 한 원장으로 지난다: 표지가 없으면(전환 단계) 잠그지 않고 1, accounts 표지를 적어도 빈 칸을
// 귀속할 소유자가 없으면 잠그지 않고 1, 소유자가 생기면 빈 칸을 그 계정에 귀속하고 잠가 0, 다시 치면 「이미 잠겼다」로 0. 잠그지 않은
// 갈래는 칸 값도 잠금도 바꾸지 않는다. 출력에 접속 URL 이 없다.
func TestMigrateLockActorsWalksEveryOutcome(t *testing.T) {
	ctx := context.Background()
	h := newHarness(t)
	dsn := storetest.NewBare(t, "")
	if err := store.Migrate(ctx, dsn, nil); err != nil {
		t.Fatal(err)
	}
	st, err := store.Open(dsn)
	if err != nil {
		t.Fatal(err)
	}
	if err := st.UpsertMachine(ctx, model.Machine{ID: "m1", Hostname: "dev"}); err != nil { // 전환 단계 쓰기 - 계정 칸이 빈다
		t.Fatal(err)
	}
	db, err := sql.Open("pgx", dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	machine := func() (account sql.NullString, notNull bool) {
		t.Helper()
		if err := db.QueryRow(`SELECT account_id FROM machine WHERE id = 'm1'`).Scan(&account); err != nil {
			t.Fatal(err)
		}
		if err := db.QueryRow(`SELECT attnotnull FROM pg_attribute WHERE attrelid = 'machine'::regclass AND attname = 'account_id'`).Scan(&notNull); err != nil {
			t.Fatal(err)
		}
		return account, notNull
	}
	env := maps.Clone(h.env)
	env[dbEnv] = dsn
	run := func(wantRC int, want string) {
		t.Helper()
		rc, out := h.runEnv(env, "", "migrate", "lock-actors")
		if rc != wantRC || !strings.Contains(out, want) || strings.Contains(out, dsn) {
			t.Fatalf("rc=%d(기대 %d), %q 가 없거나 접속 URL 이 실렸다: %s", rc, wantRC, want, out)
		}
	}

	run(1, "인증 단계 표지가 accounts 가 아니다(표지 없음)")
	if acc, nn := machine(); acc.Valid || nn {
		t.Fatalf("표지 없는 원장이 바뀌었다: 계정 %v · 잠금 %v", acc, nn)
	}

	if err := st.NoteAuthMode(ctx, "accounts"); err != nil {
		t.Fatal(err)
	}
	st.Close()
	run(1, "소유자 계정을 확정할 기록이 없다")
	if acc, nn := machine(); acc.Valid || nn {
		t.Fatalf("소유자 없는 원장이 바뀌었다: 계정 %v · 잠금 %v", acc, nn)
	}

	if _, err := db.Exec(`INSERT INTO account(id, login, display_name, role, created_at)
		VALUES ('owner', 'owner', 'owner', 'admin', '2026-03-01T00:00:00.000000Z')`); err != nil {
		t.Fatal(err)
	}
	// 귀속할 빈 칸이 있으면 귀속 전에 덤프부터 뜬다 - 덤프 자리가 없으면 아무것도 안 바꾸고 선다.
	run(1, "귀속 전 덤프를 뜨지 못했다")
	if acc, nn := machine(); acc.Valid || nn {
		t.Fatalf("덤프 없이 원장이 바뀌었다: 계정 %v · 잠금 %v", acc, nn)
	}
	env[backupDirEnv] = fakeDumpOnPath(t, dsn)
	run(0, "잠갔다: 빈 행위자 칸 1 개를 소유자 계정(owner)에 귀속")
	if rc, out := h.runEnv(env, "", "migrate", "lock-actors"); rc != 0 || strings.Contains(out, "귀속 전 덤프:") {
		t.Fatalf("이미 잠긴 원장이 덤프를 떴거나 실패했다(rc=%d): %s", rc, out)
	}
	if acc, nn := machine(); acc.String != "owner" || !nn {
		t.Fatalf("잠근 뒤 기기 계정 %v · 잠금 %v(기대 owner · 참)", acc, nn)
	}

	run(0, "이미 잠겼다")
	if got, _ := filepath.Glob(filepath.Join(env[backupDirEnv], "fd-*.dump")); len(got) != 1 {
		t.Fatalf("귀속 전 덤프가 %d 개다(기대 1): %v", len(got), got)
	}
	if rc, out := h.runEnv(env, "", "migrate", "lock-actors", "stray"); rc != 2 || !strings.Contains(out, "쓰는 법") {
		t.Fatalf("남은 인자 rc=%d: %s", rc, out)
	}
}
