package store

import (
	"context"
	"encoding/json"
	"errors"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5/pgconn"

	"github.com/kweiza/flightdeck/internal/model"
	"github.com/kweiza/flightdeck/internal/store/pg"
)

// 증분 026(세션의 띄운 자리 launch_rel · 사람이 연 세션 attended)을 잠근다: 더하는 것이 칸 둘 · launch_rel 의 CHECK 하나뿐이고, 내림은
// 두 칸이 모두 NULL 일 때만(자동으로 비우지 않는다) 한 트랜잭션으로 지우며, 이관 · 대조는 판 26 대상의 칸이 증분이 만든 모양 그대로
// 모두 NULL 인지를 잰다. 쓰는 길(setSessionLaunch - 받는 곳 적기 안)은 두 칸을 통째 갈음하고 다시 읽은 행을 돌려주며, 원장 백업 · 복원은 NULL · "" · false 를
// 가른다.

func boolp(b bool) *bool { return &b }

// 판 25 → 26 의 카탈로그 차이는 증분 026 이 더한 것뿐이다: 칸 둘(NULL · 기본값 없음)과 launch_rel 의 CHECK 하나(카탈로그의 이름 ·
// 꼴 그대로). attended 에는 제약이 없다. 색인 · 트리거 · 권한은 그대로다.
func TestMigration026AddsOnlyTheLaunchColumns(t *testing.T) {
	_, s25 := ledgerAtVersion(t, 25)
	_, s26 := ledgerAtVersion(t, 26)
	added, removed := catalogDiff(catalogSnapshot(t, s25), catalogSnapshot(t, s26))
	var want []string
	for _, c := range pg.PGOnlyColumnsAt(26) {
		if c.Since != 26 {
			continue
		}
		want = append(want, "col "+c.Table+"."+c.Col.Name+" "+c.Col.Kind.String()+" YES ")
		if c.Check != "" {
			want = append(want, "con "+c.Table+" "+c.Check+" "+c.CheckDef)
		}
	}
	slices.Sort(want)
	if len(want) != 3 || len(removed) != 0 || !slices.Equal(added, want) {
		t.Fatalf("증분 026 의 카탈로그 차이가 다르다:\n더함 %q\n지움 %q\n기대 %q", added, removed, want)
	}
}

// launchCells 는 세션 행마다 「id launch_rel attended」 꼴의 정렬된 목록이다(NULL 은 <null>).
func launchCells(t *testing.T, s *Store) []string {
	t.Helper()
	rows, err := s.db.Query(`SELECT id, COALESCE('"' || launch_rel || '"', '<null>'), COALESCE(attended::text, '<null>') FROM session ORDER BY id`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var id, rel, att string
		if err := rows.Scan(&id, &rel, &att); err != nil {
			t.Fatal(err)
		}
		out = append(out, id+" "+rel+" "+att)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	return out
}

// 판 26 원장은 두 칸이 **모두 NULL 일 때만** 25 로 내린다(NULL 인 세션 행이 있어도 된다): 칸 · 제약과 판 26 행만 사라지고 갓 깐 판 25
// 와 같으며, 다시 올리면 처음 판 26 과 같다. "" · false 도 값이다 - 하나라도 있으면 아무것도 안 바꾸고 그 칸을 대고 거절한다(다음
// 세션 열기가 다시 채운다고 자동으로 비우지 않는다 - 닫힌 세션의 관측은 되살릴 길이 없다).
func TestMigrateDownRefusesFilledLaunchColumns(t *testing.T) {
	ctx := context.Background()
	_, fresh25 := ledgerAtVersion(t, 25)
	want25 := catalogSnapshot(t, fresh25)

	path, s := ledgerAtVersion(t, 26)
	at26 := catalogSnapshot(t, s)
	seed(t, s, "p")
	mustSession(t, s, "p", "cc-null") // 두 칸 NULL 인 행은 내림을 막지 않는다
	if err := MigrateTo(ctx, path, 25, quietLog()); err != nil {
		t.Fatalf("NULL 칸만 있는 26→25 내림: %v", err)
	}
	if got := catalogSnapshot(t, s); !slices.Equal(got, want25) {
		added, removed := catalogDiff(want25, got)
		t.Fatalf("26→25 내린 원장이 갓 깐 판 25 와 다르다: 더함 %q 지움 %q", added, removed)
	}
	if v, n := pgCount(t, s, `SELECT max(version) FROM schema_version`), pgCount(t, s, `SELECT count(*) FROM session`); v != 25 || n != 1 {
		t.Fatalf("내린 뒤 판 %d · 세션 %d(기대 25 · 1)", v, n)
	}
	if err := raiseLedger(t, path, 26, nil); err != nil {
		t.Fatalf("25→26 다시 올리기: %v", err)
	}
	if got := catalogSnapshot(t, s); !slices.Equal(got, at26) {
		added, removed := catalogDiff(at26, got)
		t.Fatalf("다시 올린 판 26 이 처음과 다르다: 더함 %q 지움 %q", added, removed)
	}

	for _, c := range []struct {
		name string
		to   int
		fill []string // 세션 cc-a 에 거는 SQL(그 밖 준비)
		want []string
		miss []string // 사유에 없어야 할 것
	}{
		{"빈 띄운 자리(뿌리)", 25, []string{`UPDATE session SET launch_rel = ''`}, []string{"증분 26", "session.launch_rel 1행", "그 값을 잃는다"},
			[]string{"session.attended"}},
		{"하위 경로", 25, []string{`UPDATE session SET launch_rel = 'board/src'`}, []string{"session.launch_rel 1행"}, nil},
		{"거짓", 25, []string{`UPDATE session SET attended = false`}, []string{"session.attended 1행"}, []string{"session.launch_rel"}},
		{"참", 25, []string{`UPDATE session SET attended = true`}, []string{"session.attended 1행"}, nil},
		{"남이 건 색인", 25, []string{`CREATE INDEX session_attended_foreign ON session(attended)`}, []string{"session_attended_foreign", "말없이"}, nil},
		// 여러 판 내림은 한 트랜잭션이다: 025 가 거절하면 026 의 칸 · 값도 그대로다(026 이 비었어도 칸이 안 지워진다).
		{"025 거절 · 026 빈 칸", 24, []string{`UPDATE item SET subproject_pin = 'board'`}, []string{"증분 25", "item.subproject_pin 1행"},
			[]string{"증분 26"}},
		{"025 거절 · 026 값", 24, []string{`UPDATE item SET subproject_pin = 'board'`, `UPDATE session SET attended = true, launch_rel = 'x'`},
			[]string{"증분 25", "증분 26", "session.attended 1행", "session.launch_rel 1행"}, nil},
	} {
		t.Run(c.name, func(t *testing.T) {
			path, s := ledgerAtVersion(t, 26)
			seed(t, s, "p")
			mustItem(t, s, "p", "i1")
			mustSession(t, s, "p", "cc-a")
			for _, q := range c.fill {
				pgExec(t, s, q)
			}
			before, cells := catalogSnapshot(t, s), launchCells(t, s)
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
					t.Errorf("거절 사유에 %q 가 있다(그 칸은 비었다): %v", w, err)
				}
			}
			if v := pgCount(t, s, `SELECT max(version) FROM schema_version`); v != 26 {
				t.Fatalf("거절했는데 판이 %d 다", v)
			}
			if got := catalogSnapshot(t, s); !slices.Equal(got, before) {
				added, removed := catalogDiff(before, got)
				t.Fatalf("거절했는데 원장 모양이 바뀌었다: 더함 %q 지움 %q", added, removed)
			}
			if got := launchCells(t, s); !slices.Equal(got, cells) {
				t.Fatalf("거절했는데 세션 칸이 %q → %q", cells, got)
			}
		})
	}
}

// 이관 · 대조는 판 26 대상의 더한 칸을 잰다: attended 의 형 · 제약, launch_rel 의 제약이 증분이 만든 것과 다르면 그 칸을 대고 거절한다
// (예행 · 본 실행). 온전한 판 26 대상에는 22 판 SQLite 원본이 옮겨지고 대조가 맞으며, 그 뒤 세션 칸에 값이 생기면("" · false 포함)
// 대조가 그 칸을 대고 거절한다 - 서버가 이미 쓴 원장이다.
func TestImportAndVerifyCheckLaunchColumns(t *testing.T) {
	ctx := context.Background()
	for _, c := range []struct {
		name, col, why string
		spoil          []string
	}{
		{"불리언이 아니다", "session.attended", "text 형이다", []string{`ALTER TABLE session ALTER COLUMN attended TYPE text`}},
		{"불리언 칸에 제약", "session.attended", "다른 제약", []string{`ALTER TABLE session ADD CONSTRAINT attended_yes CHECK (attended)`}},
		{"불리언 칸에 기본값", "session.attended", "기본값을 갖는다", []string{`ALTER TABLE session ALTER COLUMN attended SET DEFAULT false`}},
		{"띄운 자리 제약이 없다", "session.launch_rel", "다른 제약을 갖는다(없음", []string{`ALTER TABLE session DROP CONSTRAINT session_launch_rel_shape`}},
	} {
		t.Run(c.name, func(t *testing.T) {
			dsn, dst := importTargetAt(t, 26)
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
		{"빈 띄운 자리", `UPDATE session SET launch_rel = '' WHERE id = 's1'`, "이관 밖 칸 session.launch_rel 에 값이 있다(1행)"},
		{"거짓", `UPDATE session SET attended = false WHERE id = 's1'`, "이관 밖 칸 session.attended 에 값이 있다(1행)"},
	} {
		t.Run("대조 "+c.name, func(t *testing.T) {
			dsn, dst := importTargetAt(t, 26)
			src := importSource(t, importSeed)
			if _, err := importLedger(t, ctx, src, dsn, TransferOptions{}); err != nil {
				t.Fatalf("22 판 원본을 판 26 대상에 옮기기: %v", err)
			}
			settleLedger(t, dsn)
			if _, err := VerifySQLite(ctx, src, dsn, quietLog()); err != nil {
				t.Fatalf("전제가 깨졌다 - 온전한 판 26 대상의 대조: %v", err)
			}
			if n := pgCount(t, dst, `SELECT count(*) FROM session WHERE launch_rel IS NULL AND attended IS NULL`); n == 0 ||
				n != pgCount(t, dst, `SELECT count(*) FROM session`) {
				t.Fatalf("옮긴 세션 %d 행의 두 칸이 모두 NULL 이 아니다", n)
			}
			pgExec(t, dst, c.spoil)
			settleLedger(t, dsn)
			if _, err := VerifySQLite(ctx, src, dsn, quietLog()); err == nil || !strings.Contains(err.Error(), c.want) {
				t.Fatalf("%s 인 대상을 대조가 받았거나 사유가 다르다(기대 %q): %v", c.name, c.want, err)
			}
		})
	}
}

// setSessionLaunch 는 두 칸을 통째 갈음하고 같은 Tx 에서 다시 읽은 행을 돌려준다: nil 은 NULL 로 적고, "" · false 는 값이며
// (NULL 과 다르다), 다시 읽은 세션 · 세션 목록 · 3중키 조회가 같은 값을 낸다. 없는 세션은 ErrNotFound 이고 원장이 안 바뀐다. 증분
// 026 의 CHECK 가 마지막 방어다 - 정규형 검사를 건너뛴 값은 23514 로 트랜잭션째 선다.
func TestSetSessionLaunchReplacesBoth(t *testing.T) {
	onLedger(t, func(t *testing.T, s *Store) {
		ctx := context.Background()
		seed(t, s, "p")
		sess := mustSession(t, s, "p", "cc-1")
		if sess.LaunchRel != nil || sess.Attended != nil {
			t.Fatalf("새 세션의 두 칸이 NULL 이 아니다: %v %v", sess.LaunchRel, sess.Attended)
		}
		set := func(rel *string, att *bool) model.Session {
			t.Helper()
			var out model.Session
			if err := s.Tx(ctx, func(tx *Tx) error {
				var err error
				out, err = tx.setSessionLaunch(sess.ID, rel, att)
				return err
			}); err != nil {
				t.Fatalf("setSessionLaunch(%v, %v): %v", rel, att, err)
			}
			return out
		}
		same := func(label string, got model.Session, rel *string, att *bool) {
			t.Helper()
			if !reflect.DeepEqual(got.LaunchRel, rel) || !reflect.DeepEqual(got.Attended, att) {
				t.Fatalf("%s: 돌려준 행 %v %v(기대 %v %v)", label, got.LaunchRel, got.Attended, rel, att)
			}
			read, err := s.GetSession(ctx, sess.ID)
			if err != nil {
				t.Fatal(err)
			}
			found, err := s.FindSession(ctx, "m1", "/w/cc-1", "cc-1")
			if err != nil {
				t.Fatal(err)
			}
			for _, x := range []model.Session{read, found} {
				if !reflect.DeepEqual(x, got) {
					t.Fatalf("%s: 다시 읽은 행이 돌려준 행과 다르다:\n돌려줌 %+v\n읽음 %+v", label, got, x)
				}
			}
		}
		same("둘 다 NULL", set(nil, nil), nil, nil)
		same("뿌리 · 거짓", set(strp(""), boolp(false)), strp(""), boolp(false))
		same("nil 은 NULL 로 갈음한다", set(nil, nil), nil, nil)
		same("하위 경로만 - attended 는 NULL", set(strp("board/src"), nil), strp("board/src"), nil)
		same("참만 - launch_rel 은 NULL", set(nil, boolp(true)), nil, boolp(true))
		same("같은 값", set(strp("board/src"), boolp(true)), strp("board/src"), boolp(true))
		// OpenSessionAs 의 재개는 두 칸을 안 건드린다(선언 칸이 아니다).
		again, created, err := s.OpenSessionAs(ctx, "p", "m1", "/w/cc-1", "cc-1", "새 라벨", "claude", sess.OpenedAt)
		if err != nil || created {
			t.Fatalf("재개: %v %v", created, err)
		}
		same("재개 뒤", again, strp("board/src"), boolp(true))

		before := launchCells(t, s)
		err = s.Tx(ctx, func(tx *Tx) error {
			_, err := tx.setSessionLaunch("없는-세션", strp("a"), boolp(true))
			return err
		})
		if !errors.Is(err, ErrNotFound) {
			t.Fatalf("없는 세션: %v(기대 ErrNotFound)", err)
		}
		for _, bad := range []string{"a//b", "/abs", "a/", "a\nb"} {
			err = s.Tx(ctx, func(tx *Tx) error {
				_, err := tx.setSessionLaunch(sess.ID, strp(bad), boolp(false))
				return err
			})
			var pgErr *pgconn.PgError
			if !errors.As(err, &pgErr) || pgErr.Code != "23514" || pgErr.ConstraintName != "session_launch_rel_shape" {
				t.Fatalf("CHECK 밖 값 %q: %v(기대 23514 session_launch_rel_shape)", bad, err)
			}
		}
		if got := launchCells(t, s); !slices.Equal(got, before) {
			t.Fatalf("거절한 쓰기 뒤 세션 칸이 %q → %q", before, got)
		}
	})
}

// 원장 백업 · 복원은 두 칸의 NULL · "" · false · 값을 가른다: 세 세션(NULL/NULL, ""/false, 하위 경로/true)을 읽어 빈 원장에 되쓰면
// 같은 원장이고, JSON 한 줄 왕복도 같다. 칸이 생기기 전 판이 쓴 원장 줄(키 없음)은 NULL 로 읽힌다.
func TestLedgerCarriesLaunchColumns(t *testing.T) {
	withLedgers(t, func(t *testing.T, open func(*testing.T) *Store) {
		ctx := context.Background()
		src := open(t)
		seed(t, src, "p")
		mustSession(t, src, "p", "cc-null")
		root, sub := mustSession(t, src, "p", "cc-root"), mustSession(t, src, "p", "cc-sub")
		pgExec(t, src, `UPDATE session SET launch_rel = '', attended = false WHERE id = ?`, root.ID)
		pgExec(t, src, `UPDATE session SET launch_rel = 'board/src', attended = true WHERE id = ?`, sub.ID)

		want, err := src.ReadLedger(ctx)
		if err != nil {
			t.Fatal(err)
		}
		var cells []string
		for _, x := range want.Sessions {
			b, err := json.Marshal(x)
			if err != nil {
				t.Fatal(err)
			}
			var back LedgerSession
			if err := json.Unmarshal(b, &back); err != nil || !reflect.DeepEqual(back, x) {
				t.Fatalf("원장 세션 줄 JSON 왕복이 다르다(%v): %s → %+v", err, b, back)
			}
			rel, att := "<null>", "<null>"
			if x.LaunchRel != nil {
				rel = `"` + *x.LaunchRel + `"`
			}
			if x.Attended != nil {
				att = map[bool]string{true: "true", false: "false"}[*x.Attended]
			}
			cells = append(cells, x.CCSessionID+" "+rel+" "+att)
		}
		slices.Sort(cells)
		if wantCells := []string{`cc-null <null> <null>`, `cc-root "" false`, `cc-sub "board/src" true`}; !slices.Equal(cells, wantCells) {
			t.Fatalf("원장이 읽은 세션 칸 %q(기대 %q)", cells, wantCells)
		}

		dst := open(t)
		if err := dst.WriteLedger(ctx, want); err != nil {
			t.Fatalf("WriteLedger: %v", err)
		}
		got, err := dst.ReadLedger(ctx)
		if err != nil {
			t.Fatal(err)
		}
		if !reflect.DeepEqual(want, got) {
			t.Fatalf("원본과 복원본이 다르다:\n원본 %+v\n복원 %+v", want.Sessions, got.Sessions)
		}
		if !slices.Equal(launchCells(t, src), launchCells(t, dst)) {
			t.Fatalf("복원한 원장의 세션 칸이 다르다: %q · %q", launchCells(t, src), launchCells(t, dst))
		}

		var old LedgerSession
		if err := json.Unmarshal([]byte(`{"id":"s","project":"p","machine_id":"m1","worktree":"/w","cc_session_id":"c",`+
			`"label":null,"state":"active","blocked_why":null,"opened_at":"x","harness":null,"account_id":null}`), &old); err != nil {
			t.Fatal(err)
		}
		if old.LaunchRel != nil || old.Attended != nil {
			t.Fatalf("옛 원장 줄의 두 칸이 NULL 이 아니다: %v %v", old.LaunchRel, old.Attended)
		}
	})
}
