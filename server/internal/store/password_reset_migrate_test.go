package store

import (
	"context"
	"slices"
	"testing"

	sqlite3 "modernc.org/sqlite/lib"

	"github.com/kweiza/flightdeck/internal/store/pg"
)

// 증분 021(암호 재설정 링크 표)을 두 엔진에서 잰다: 판 20 원장을 21 로 올리면 있던 계정 행은 그대로이고 password_reset 이
// 선다. 서버가 붙는 자리(SQLite 는 그 파일, Postgres 는 앱 역할의 구성원)에서 행을 넣고 · 읽고 · 지운다. 계정을 안 가리키는
// 행은 FK 로, 키를 뺀 행은 NOT NULL 로 거절된다 - SQLite 는 INTEGER 가 아닌 PRIMARY KEY 에 NULL 을 받으므로 021 이 NOT NULL 을
// 적어야 한다(TestMigration020KeysRefuseNull 과 같은 까닭).
func TestMigration021PasswordResetIsAppWritable(t *testing.T) {
	ctx := context.Background()
	const at = "'2026-01-01T00:00:00.000000Z'"
	const insert = `INSERT INTO password_reset(token_hash, account_id, created_by, created_at, expires_at) VALUES `
	for _, eng := range []string{"sqlite", "postgres"} {
		t.Run(eng, func(t *testing.T) {
			path, s := ledgerAtVersion(t, eng, 20)
			if _, err := s.db.ExecContext(ctx, `INSERT INTO account(id, login, display_name, role, created_at) VALUES
				('a1', 'alice', 'a', 'admin', `+at+`), ('a2', 'bob', 'b', 'member', `+at+`)`); err != nil {
				t.Fatal(err)
			}
			// 21 과 그 위 증분까지 올린다 - 서버 자리는 지금 판만 연다
			if err := raiseLedger(t, path, SchemaVersion, nil); err != nil {
				t.Fatalf("20→%d: %v", SchemaVersion, err)
			}
			var v int
			if err := s.db.QueryRowContext(ctx, `SELECT max(version) FROM schema_version`).Scan(&v); err != nil || v != SchemaVersion {
				t.Fatalf("올린 뒤 판 %d(기대 %d): %v", v, SchemaVersion, err)
			}
			if got := scanStrings(t, s, `SELECT id || '/' || login || '/' || role FROM account ORDER BY id`); !slices.Equal(got,
				[]string{"a1/alice/admin", "a2/bob/member"}) {
				t.Fatalf("올리기가 계정 행을 바꿨다: %v", got)
			}

			dsn := path
			if eng == "postgres" {
				dsn, _ = loginAs(t, s, path, pg.AppRole)
			}
			app, err := OpenWithLogger(dsn, quietLog())
			if err != nil {
				t.Fatalf("서버 자리로 열지 못했다: %v", err)
			}
			defer app.Close()
			exec := func(q string) error {
				_, err := app.db.ExecContext(ctx, q)
				return err
			}

			if err := exec(insert + `('rh1', 'a2', 'a1', ` + at + `, ` + at + `)`); err != nil {
				t.Fatalf("재설정 링크를 못 넣었다: %v", err)
			}
			if got := scanStrings(t, app, `SELECT token_hash || '/' || account_id || '/' || created_by FROM password_reset`); !slices.Equal(got,
				[]string{"rh1/a2/a1"}) {
				t.Fatalf("넣은 링크를 읽으니 %v", got)
			}
			for _, q := range []string{
				insert + `('rh2', 'nope', 'a1', ` + at + `, ` + at + `)`,
				insert + `('rh2', 'a2', 'nope', ` + at + `, ` + at + `)`,
			} {
				if err := exec(q); JudgeError(err).Kind != ConflictMissingRef {
					t.Errorf("계정을 안 가리키는 링크가 FK 로 거절되지 않았다(%s): %v", q, err)
				}
			}
			err = exec(`INSERT INTO password_reset(account_id, created_by, created_at, expires_at) VALUES ('a2', 'a1', ` + at + `, ` + at + `)`)
			if c := driverCodeOf(err); c.state != "23502" && c.sqlite != sqlite3.SQLITE_CONSTRAINT_NOTNULL {
				t.Errorf("키를 뺀 링크가 NOT NULL 로 거절되지 않았다(%v): %v", c, err)
			}

			if err := exec(`DELETE FROM password_reset WHERE token_hash = 'rh1'`); err != nil {
				t.Fatalf("쓴 링크를 못 지웠다: %v", err)
			}
			if got := scanStrings(t, app, `SELECT token_hash FROM password_reset`); len(got) != 0 {
				t.Fatalf("지운 뒤에도 링크가 남았다: %v", got)
			}
		})
	}
}
