package store

import (
	"bytes"
	"context"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/kweiza/flightdeck/internal/store/pg"
	"github.com/kweiza/flightdeck/internal/store/storetest"
)

// 증분 038(옛 보드의 세션 받는 곳 표 session_inbox 걷기)을 잠근다: 이관 · 대조가 대상의 판으로 그 표를 옮기거나 「의도적 누락」으로
// 적고, 38→37 내림이 기준선 꼴 그대로 빈 표를 되살려 옛 바이너리(0.103)의 SQL 이 앱 역할로 돌며, 올림 · 내림 모두 원장 스키마 밖의
// 동명 표를 건드리지 않고, 되살릴 이름이 원장에 이미 있으면 아무것도 안 바꾸고 거절한다.

// retiredInbox 는 증분 038 이 걷은 표 이름이다(pg.RetiredAt 에서 읽는다 - 시험이 이름을 따로 들지 않는다).
func retiredInbox(t *testing.T) string {
	t.Helper()
	gone := pg.RetiredAt(38)
	if len(gone) != 1 || gone[0].To != 38 {
		t.Fatalf("판 38 의 폐기 규칙이 %+v 다 - 표 하나여야 한다", gone)
	}
	return gone[0].Table
}

// 판 22 고정본(세션 받는 곳 행이 있다)을 판 22 · 37 · 38 대상에 옮기고 맞댄다. 22 · 37 은 그 표를 그대로 옮기고 맞대며(행 수 · 지문이
// 같다), 38 은 옮기지도 맞대지도 않고 「의도적 누락」(판 38 · 원본 행 수)으로 적는다 - 「같다」로 넘기지 않는다. 나머지 표는 어느 판이든
// 모두 맞는다.
func TestImportSessionInboxFollowsTheTargetVersion(t *testing.T) {
	ctx := context.Background()
	table := retiredInbox(t)
	for _, c := range []struct {
		v    int
		kept bool
	}{{pg.ImportVersion, true}, {37, true}, {38, false}} {
		t.Run(fmt.Sprint("판 ", c.v), func(t *testing.T) {
			src := storetest.SQLiteV22(t)
			dsn, dst := importTargetAt(t, c.v)
			rep, err := importLedger(t, ctx, src, dsn, TransferOptions{})
			if err != nil {
				t.Fatalf("판 %d 대상에 이관: %v", c.v, err)
			}
			srcRows := -1
			for _, r := range rep.Rows {
				if r.Table == table {
					srcRows = r.Rows
				}
			}
			if srcRows < 1 {
				t.Fatalf("원본의 %s 행 수가 %d 다 - 고정본에 행이 있어야 이 시험이 잰다", table, srcRows)
			}
			settleLedger(t, dsn)
			var logged bytes.Buffer
			ver, err := VerifySQLite(ctx, src, dsn, slog.New(slog.NewTextHandler(&logged, nil)))
			if err != nil {
				t.Fatalf("판 %d 대상의 대조: %v", c.v, err)
			}
			for _, r := range []TransferReport{rep, ver} {
				if !r.Matched() || len(r.Tables) != len(pg.TablesAt(c.v)) {
					t.Fatalf("판 %d: 맞댄 표 %d 개(그 판의 표 %d 개), 맞음 %v", c.v, len(r.Tables), len(pg.TablesAt(c.v)), r.Matched())
				}
				var got *pg.TableCheck
				for i := range r.Tables {
					if r.Tables[i].Table == table {
						got = &r.Tables[i]
					}
				}
				switch {
				case c.kept && (got == nil || got.Source != srcRows || got.Target != srcRows || !got.OK() || len(r.Omitted) != 0):
					t.Fatalf("판 %d 는 %s 를 옮기고 맞대야 한다: 대조 %+v · 누락 %+v", c.v, table, got, r.Omitted)
				case !c.kept && (got != nil || !slices.Equal(r.Omitted, []OmittedTable{{Table: table, Since: 38, Rows: srcRows}})):
					t.Fatalf("판 %d 는 %s 를 「의도적 누락」으로만 적어야 한다: 대조 %+v · 누락 %+v", c.v, table, got, r.Omitted)
				}
			}
			if c.kept {
				if n := pgCount(t, dst, `SELECT count(*) FROM `+inLedger(table)); n != int64(srcRows) {
					t.Fatalf("판 %d 대상의 %s 가 %d 행이다(원본 %d)", c.v, table, n, srcRows)
				}
				if strings.Contains(logged.String(), "의도적 누락") {
					t.Fatalf("판 %d 대조가 누락을 적었다: %s", c.v, logged.String())
				}
				return
			}
			if n := pgCount(t, dst, `SELECT count(*) WHERE to_regclass(?) IS NOT NULL`, inLedger(table)); n != 0 {
				t.Fatalf("판 %d 대상에 %s 가 있다", c.v, table)
			}
			if line := logged.String(); !strings.Contains(line, "의도적 누락") || !strings.Contains(line, "table="+table) ||
				!strings.Contains(line, fmt.Sprintf("source_rows=%d", srcRows)) {
				t.Fatalf("대조 로그가 누락 · 원본 행 수를 안 적었다: %q", line)
			}
		})
	}
}

// 판 38 대상에 걷은 표의 이름이 다시 있으면(누가 그 이름으로 표를 만들고 행을 넣었다) 이관(예행 · 본 실행)도 대조도 그 이름을 대고
// 거절하고, 그 표와 행은 그대로다 - 「의도적 누락」은 그 표가 실제로 없을 때만이다. 이관은 다른 표도 옮기지 않는다(빈 대상 그대로).
func TestRetiredTableMustBeAbsentForImportAndVerify(t *testing.T) {
	ctx := context.Background()
	table := retiredInbox(t)
	// 원본은 하위 시험마다 새로 뜬다 - 한 하위 시험이 이관에 성공하면(거절이 빠진 판) 원본에 이관 표지가 붙어, 공유하면 뒤 하위 시험이
	// 제 단정에 닿기 전에 「이미 옮겼다」로 선다.
	revive := func(t *testing.T, dst *Store) {
		t.Helper()
		pgExec(t, dst, `CREATE TABLE public.`+table+` (x text)`)
		pgExec(t, dst, `INSERT INTO public.`+table+` VALUES ('kept')`)
	}
	refused := func(t *testing.T, what string, err error, dst *Store) {
		t.Helper()
		if err == nil || !strings.Contains(err.Error(), "판 38 의 증분이 지운 표 "+table+" 가 있다") {
			t.Fatalf("%s: 걷은 표가 다시 있는 판 38 대상을 받았거나 사유가 다르다: %v", what, err)
		}
		if n := pgCount(t, dst, `SELECT count(*) FROM public.`+table+` WHERE x = 'kept'`); n != 1 {
			t.Fatalf("%s: 다시 만든 %s 의 행이 %d 개다(1 이어야 한다 - 건드리지 않는다)", what, table, n)
		}
	}
	for _, dry := range []bool{true, false} {
		t.Run(fmt.Sprint("이관 예행 ", dry), func(t *testing.T) {
			src := storetest.SQLiteV22(t)
			dsn, dst := importTargetAt(t, 38)
			revive(t, dst)
			_, err := importLedger(t, ctx, src, dsn, TransferOptions{DryRun: dry})
			refused(t, "이관", err, dst)
			if n := pgCount(t, dst, `SELECT count(*) FROM item`); n != 0 {
				t.Fatalf("거절한 이관이 카드 %d 개를 옮겼다", n)
			}
		})
	}
	t.Run("대조", func(t *testing.T) {
		src := storetest.SQLiteV22(t)
		dsn, dst := importTargetAt(t, 38)
		if _, err := importLedger(t, ctx, src, dsn, TransferOptions{}); err != nil {
			t.Fatalf("판 38 대상에 이관: %v", err)
		}
		settleLedger(t, dsn)
		if _, err := VerifySQLite(ctx, src, dsn, quietLog()); err != nil {
			t.Fatalf("걷은 표가 없는 판 38 대상의 대조: %v", err)
		}
		revive(t, dst)
		settleLedger(t, dsn)
		_, err := VerifySQLite(ctx, src, dsn, quietLog())
		refused(t, "대조", err, dst)
	})
}

// 판 38 대상은 걷은 표의 원본 값을 재지 않는다: 그 표 소켓의 NUL(식별자 칸 - 바꿔 넣지 않고 거절하는 값)과 모드의 NUL(바꿔 넣는 값)이 든
// 같은 원본이 판 37 대상에는 사전 검사로 거절되고(예행 · 본 실행 · 대조), 판 38 대상에는 그 표를 「의도적 누락」(원본 행 수)으로 적고
// 옮기며 맞는다 - 걸린 칸 · 바꾼 칸 보고 · 바꾼 행 수 · 바꾼 칸 기록 파일에 그 표가 없다. 옮기는 표의 바꾼 칸(항목 본문의 NUL)은 어느 판이든
// 그대로 센다.
func TestRetiredTableValuesDoNotGateTheVersionThatDropsIt(t *testing.T) {
	ctx := context.Background()
	table := retiredInbox(t)
	broken := func(t *testing.T) string {
		t.Helper()
		src := storetest.SQLiteV22(t)
		liteExec(t, src, `UPDATE `+table+` SET socket = CAST(X'2F72756E2F6E756C00' AS TEXT), mode = CAST(X'6D00' AS TEXT);
			UPDATE item SET body = CAST(X'6100' AS TEXT) WHERE rowid = (SELECT min(rowid) FROM item)`)
		return src
	}
	// faultsOf · rewritesOf 는 보고의 갈래 가운데 표 tb 의 것 「칸/사유」다.
	faultsOf := func(rep TransferReport, tb string) []string {
		var out []string
		for _, g := range rep.Faults {
			if g.Table == tb {
				out = append(out, g.Column+"/"+string(g.Reason))
			}
		}
		return out
	}
	rewritesOf := func(rep TransferReport, tb string) []string {
		var out []string
		for _, g := range rep.Rewrites {
			if g.Table == tb {
				out = append(out, g.Column+"/"+string(g.Reason))
			}
		}
		return out
	}
	rows := func(rep TransferReport) int {
		for _, r := range rep.Rows {
			if r.Table == table {
				return r.Rows
			}
		}
		return -1
	}
	t.Run("판 37 은 거절", func(t *testing.T) {
		src := broken(t)
		dsn, dst := importTargetAt(t, 37)
		for _, dry := range []bool{true, false} {
			rep, err := importLedger(t, ctx, src, dsn, TransferOptions{DryRun: dry})
			if err == nil || !strings.Contains(err.Error(), "사전 검사") {
				t.Fatalf("예행 %v: 걷지 않는 판 37 대상이 걸린 원본을 받았다: %v", dry, err)
			}
			if got := faultsOf(rep, table); !slices.Equal(got, []string{"socket/" + string(pg.FaultIdentNUL)}) {
				t.Fatalf("예행 %v: %s 의 걸린 칸 = %v - 소켓의 NUL 이 걸려야 한다(전제)", dry, table, got)
			}
			if got := rewritesOf(rep, table); !slices.Equal(got, []string{"mode/" + string(pg.RewriteNUL)}) || rep.RewrittenRows != 2 {
				t.Fatalf("예행 %v: %s 의 바꾼 칸 = %v · 바꾼 행 %d - 모드의 NUL 과 항목 본문 두 행이어야 한다(전제)", dry, table, got, rep.RewrittenRows)
			}
			if n := pgCount(t, dst, `SELECT count(*) FROM item`); n != 0 {
				t.Fatalf("예행 %v: 거절했는데 카드 %d 개를 옮겼다", dry, n)
			}
		}
		// 대조도 같은 원본의 그 표 값을 잰다(옮긴 쪽은 깨기 전 원본).
		vdsn, _ := importTargetAt(t, 37)
		if _, err := importLedger(t, ctx, storetest.SQLiteV22(t), vdsn, TransferOptions{}); err != nil {
			t.Fatalf("판 37 대상에 온전한 원본 이관: %v", err)
		}
		settleLedger(t, vdsn)
		rep, err := VerifySQLite(ctx, src, vdsn, quietLog())
		if err == nil || !strings.Contains(err.Error(), "사전 검사") || len(faultsOf(rep, table)) == 0 {
			t.Fatalf("판 37 대조가 %s 의 걸린 값을 안 쟀다: %v · %+v", table, err, rep.Faults)
		}
	})
	t.Run("판 38 은 의도적 누락", func(t *testing.T) {
		src := broken(t)
		dsn, dst := importTargetAt(t, 38)
		for _, dry := range []bool{true, false} {
			rep, err := importLedger(t, ctx, src, dsn, TransferOptions{DryRun: dry})
			if err != nil {
				t.Fatalf("예행 %v: 판 38 대상이 걷은 표의 값으로 거절했다: %v", dry, err)
			}
			if len(rep.Faults) != 0 || len(rewritesOf(rep, table)) != 0 || rep.RewrittenRows != 1 ||
				!slices.Equal(rewritesOf(rep, "item"), []string{"body/" + string(pg.RewriteNUL)}) {
				t.Fatalf("예행 %v: 걸린 칸 %+v · 바꾼 칸 %+v · 바꾼 행 %d - 걷은 표는 빠지고 항목 본문 한 행만이어야 한다", dry, rep.Faults,
					rep.Rewrites, rep.RewrittenRows)
			}
			if rows(rep) != 1 || !slices.Equal(rep.Omitted, []OmittedTable{{Table: table, Since: 38, Rows: 1}}) {
				t.Fatalf("예행 %v: 원본 행 수 %d · 누락 %+v - 걷은 표는 행 수만 적는다", dry, rows(rep), rep.Omitted)
			}
			if dry {
				continue
			}
			if rep.RewriteRecord == "" {
				t.Fatal("항목 본문을 바꿨는데 바꾼 칸 기록이 없다")
			}
			for _, c := range readRecord(t, rep.RewriteRecord) {
				if c.Table != "item" {
					t.Errorf("바꾼 칸 기록에 옮기지 않은 표의 칸이 있다: %+v", c)
				}
			}
		}
		if n := pgCount(t, dst, `SELECT count(*) FROM item`); n == 0 {
			t.Fatal("판 38 이관이 카드를 안 옮겼다")
		}
		settleLedger(t, dsn)
		ver, err := VerifySQLite(ctx, src, dsn, quietLog())
		if err != nil || len(ver.Faults) != 0 || len(rewritesOf(ver, table)) != 0 ||
			!slices.Equal(ver.Omitted, []OmittedTable{{Table: table, Since: 38, Rows: 1}}) {
			t.Fatalf("판 38 대조 = 걸린 칸 %+v · 바꾼 칸 %+v · 누락 %+v, %v - 걷은 표 값은 안 재고 맞아야 한다", ver.Faults, ver.Rewrites,
				ver.Omitted, err)
		}
	})
}

// 빈 대상 검사(`fd migrate --to 38 --require-empty` 와 그 예행 `--dry-run` - requireEmptyTarget)도 걷은 표의 부재를 이관과 같은 검사 · 같은
// 사유로 잰다: 판 38 원장에 누가 그 이름의 표를 다시 만들고 행을 넣었으면 다른 표가 비었어도 「빈 원장」이 아니다. 둘 다 거절하고 판 38 과
// 그 표 · 행이 그대로다. 다시 만들기 전의 같은 원장은 둘 다 받는다(전제).
func TestRequireEmptyRefusesARevivedRetiredTable(t *testing.T) {
	ctx := context.Background()
	table := retiredInbox(t)
	path, s := ledgerAtVersion(t, 38)
	_ = s.Close() // 재기 · 실행기는 붙은 연결이 없을 때 잰다(settleLedger)
	with := func(f func(s *Store)) {
		t.Helper()
		s := pgOpen(t, path)
		defer s.Close()
		f(s)
	}
	judge := func() (probe, real error) {
		t.Helper()
		settleLedger(t, path)
		probe = ProbeEmptyTarget(ctx, path, 38)
		settleLedger(t, path)
		m, run := pgMigrator(t, path, MigrateOptions{Target: 38, RequireEmpty: true, BackupDir: t.TempDir()})
		run.backup = func(context.Context, *migrateSession, int) (string, error) { return "시험 덤프", nil }
		real = m.migrateTo(ctx, run)
		_ = m.Close()
		return probe, real
	}
	if probe, real := judge(); probe != nil || real != nil {
		t.Fatalf("갓 깐 판 38 원장을 빈 대상으로 안 받았다(전제) - 재기 %v, 실행기 %v", probe, real)
	}
	with(func(s *Store) {
		pgExec(t, s, `CREATE TABLE public.`+table+` (x text)`)
		pgExec(t, s, `INSERT INTO public.`+table+` VALUES ('kept')`)
	})
	probe, real := judge()
	for who, err := range map[string]error{"재기(--dry-run)": probe, "실행기": real} {
		if err == nil || !strings.Contains(err.Error(), "판 38 의 증분이 지운 표 "+table+" 가 있다") {
			t.Errorf("%s 가 다시 만든 %s 를 이관과 같은 사유로 거절하지 않았다: %v", who, table, err)
		}
	}
	with(func(s *Store) {
		if n := pgCount(t, s, `SELECT count(*) FROM public.`+table+` WHERE x = 'kept'`); n != 1 {
			t.Fatalf("다시 만든 %s 의 행이 %d 개다(1 이어야 한다 - 건드리지 않는다)", table, n)
		}
		if v := pgCount(t, s, `SELECT max(version) FROM public.schema_version`); v != 38 {
			t.Fatalf("거절했는데 판이 %d 다", v)
		}
	})
}

// 0.103 바이너리가 세션 받는 곳에 쓰던 SQL 이다(그 판 store/inbox.go 의 PutInbox · DropInbox · ListInbox 문자열 그대로). 38→37 로
// 내린 원장에서 옛 바이너리가 다시 도는지를 지금 Go 함수가 아니라 이 글로 잰다 - 지금 판은 그 함수를 갖지 않는다.
const (
	binaryInboxCurrent = `SELECT socket, seen_at FROM session_inbox WHERE session_id = ?`
	binaryInboxEvict   = `DELETE FROM session_inbox WHERE machine_id = ? AND socket = ? AND session_id <> ?`
	binaryInboxPut     = `
		INSERT INTO session_inbox(session_id, machine_id, socket, mode, seen_at) VALUES (?, ?, ?, ?, ?)
		ON CONFLICT(session_id) DO UPDATE SET machine_id = excluded.machine_id, socket = excluded.socket,
		  mode = COALESCE(NULLIF(excluded.mode, ''), session_inbox.mode), seen_at = excluded.seen_at`
	binaryInboxDrop = `DELETE FROM session_inbox WHERE session_id = ? AND socket = ?` + ` AND seen_at = ?`
	binaryInboxList = `
		SELECT i.session_id, s.cc_session_id, i.socket, i.mode, i.seen_at
		  FROM session_inbox i JOIN session s ON s.id = i.session_id
		 WHERE s.project = ? AND s.machine_id = ? AND s.state <> ?
		 ORDER BY i.session_id`
)

// 38→37 로 내린 원장은 갓 깐 판 37 과 카탈로그(칸 · 제약 · 색인 · 권한)가 같고, 되살린 표의 주인은 소유 역할이다. 실제 앱 역할 연결이
// 0.103 의 SQL 로 받는 곳을 적고 · 고치고 · 읽고 · 지운다. 같은 기기 · 소켓을 다른 세션이 적으면 유일 위반, 없는 세션이면 FK 위반,
// 빈 소켓이면 CHECK 위반이다. 앱 역할은 그 표를 비우거나 지우지 못한다.
func TestRestoredSessionInboxServesTheOldBinary(t *testing.T) {
	ctx := context.Background()
	table := retiredInbox(t)
	_, fresh37 := ledgerAtVersion(t, 37)
	want37 := catalogSnapshot(t, fresh37)

	path, owner := ledgerAtVersion(t, 38)
	seed(t, owner, "p")
	a := mustSessionAtOldSchema(t, owner, "p", "cc-a")
	b := mustSessionAtOldSchema(t, owner, "p", "cc-b")
	if err := MigrateTo(ctx, path, 37, quietLog()); err != nil {
		t.Fatalf("38→37 내림: %v", err)
	}
	if got := catalogSnapshot(t, owner); !slices.Equal(got, want37) {
		added, removed := catalogDiff(want37, got)
		t.Fatalf("38→37 내린 원장이 갓 깐 판 37 과 다르다: 더함 %q 지움 %q", added, removed)
	}
	if who := pgString(t, owner, `SELECT pg_get_userbyid(relowner) FROM pg_class WHERE oid = 'public.`+table+`'::regclass`); who != pg.OwnerRole {
		t.Fatalf("되살린 %s 의 주인이 %s 다(%s 여야 한다)", table, who, pg.OwnerRole)
	}

	dsn, _ := loginAs(t, owner, path, pg.AppRole)
	app := pgOpen(t, dsn)
	if n := pgCount(t, app, `SELECT count(*) WHERE pg_has_role(current_user, ?, 'MEMBER') AND NOT pg_has_role(current_user, ?, 'MEMBER')`,
		pg.AppRole, pg.OwnerRole); n != 1 {
		t.Fatal("시험 연결이 앱 역할만의 연결이 아니다")
	}
	stamp := func(sec int) string { return fmtTime(time.Date(2026, 12, 1, 0, 0, sec, 0, time.UTC)) }
	exec := func(q string, args ...any) (int64, error) {
		res, err := app.db.ExecContext(ctx, q, args...)
		if err != nil {
			return 0, err
		}
		return res.RowsAffected()
	}
	put := func(sess, socket, mode, seen string) {
		t.Helper()
		if _, err := exec(binaryInboxEvict, "m1", socket, sess); err != nil {
			t.Fatalf("같은 소켓의 옛 받는 곳 지우기: %v", err)
		}
		if _, err := exec(binaryInboxPut, sess, "m1", socket, mode, seen); err != nil {
			t.Fatalf("받는 곳 적기(%s): %v", sess, err)
		}
	}
	list := func() []string {
		t.Helper()
		rows, err := app.db.QueryContext(ctx, binaryInboxList, "p", "m1", "done")
		if err != nil {
			t.Fatalf("받는 곳 목록: %v", err)
		}
		defer rows.Close()
		var out []string
		for rows.Next() {
			var id, cc, socket, mode, seen string
			if err := rows.Scan(&id, &cc, &socket, &mode, &seen); err != nil {
				t.Fatal(err)
			}
			out = append(out, strings.Join([]string{cc, socket, mode, seen}, " "))
		}
		if err := rows.Err(); err != nil {
			t.Fatal(err)
		}
		return out
	}

	put(a, "/run/a.sock", "default", stamp(1))
	put(a, "/run/a.sock", "", stamp(2)) // 빈 모드는 옛 값을 둔다
	var socket, seen string
	if err := app.db.QueryRowContext(ctx, binaryInboxCurrent, a).Scan(&socket, &seen); err != nil || socket != "/run/a.sock" || seen != stamp(2) {
		t.Fatalf("받는 곳 읽기 %q %q: %v", socket, seen, err)
	}
	if got, want := list(), []string{"cc-a /run/a.sock default " + stamp(2)}; !slices.Equal(got, want) {
		t.Fatalf("받는 곳 목록 %q(기대 %q)", got, want)
	}

	for _, c := range []struct {
		name, state string
		args        []any
	}{
		{"같은 기기 · 소켓의 다른 세션", "23505", []any{b, "m1", "/run/a.sock", "", stamp(3)}},
		{"없는 세션", "23503", []any{"no-such-session", "m1", "/run/x.sock", "", stamp(3)}},
		{"빈 소켓", "23514", []any{b, "m1", "", "", stamp(3)}},
	} {
		if _, err := exec(binaryInboxPut, c.args...); driverCodeOf(err).state != c.state {
			t.Fatalf("%s: SQLSTATE %q(기대 %s): %v", c.name, driverCodeOf(err).state, c.state, err)
		}
	}

	put(b, "/run/a.sock", "plan", stamp(4)) // 옛 바이너리의 길: 같은 소켓의 다른 세션을 먼저 지우고 적는다
	if got, want := list(), []string{"cc-b /run/a.sock plan " + stamp(4)}; !slices.Equal(got, want) {
		t.Fatalf("소켓을 넘겨받은 뒤 목록 %q(기대 %q)", got, want)
	}
	if n, err := exec(binaryInboxDrop, b, "/run/a.sock", stamp(3)); err != nil || n != 0 {
		t.Fatalf("옛 세대로 지우기가 %d 행(%v) - 0 이어야 한다", n, err)
	}
	if n, err := exec(binaryInboxDrop, b, "/run/a.sock", stamp(4)); err != nil || n != 1 {
		t.Fatalf("받는 곳 지우기가 %d 행(%v) - 1 이어야 한다", n, err)
	}
	if got := list(); len(got) != 0 {
		t.Fatalf("지운 뒤 목록 %q", got)
	}
	for _, q := range []string{`TRUNCATE ` + table, `DROP TABLE ` + table, `ALTER TABLE ` + table + ` ADD COLUMN x text`} {
		if _, err := exec(q); err == nil || driverCodeOf(err).state != "42501" {
			t.Errorf("앱 역할이 %q 를 했거나 다른 오류다: %v", q, err)
		}
	}
}

// 올림(038 의 DROP)과 내림(되살리기)은 원장 스키마(public)의 표만 가리킨다: search_path 에서 public 보다 앞선 스키마(shadow - 소유 역할이
// 쓰고 만들 수 있다)에 동명 표 · 색인과 행을 두고 37→38→37 을 돌면, public 의 표만 지워지고 빈 채로 되살아나며(FK 는 public 의 세션을
// 가리킨다) shadow 의 표 · 색인 · 행은 그대로다. 038 은 원장의 그 표 행을 버린다(되살린 표는 비었다).
func TestSessionInboxRetireStaysInTheLedgerSchema(t *testing.T) {
	ctx := context.Background()
	table := retiredInbox(t)
	_, fresh37 := ledgerAtVersion(t, 37)
	want37 := catalogSnapshot(t, fresh37)

	path, s := ledgerAtVersion(t, 37)
	seed(t, s, "p")
	a := mustSessionAtOldSchema(t, s, "p", "cc-a")
	pgExec(t, s, `INSERT INTO public.`+table+`(session_id, machine_id, socket, mode, seen_at) VALUES (?, 'm1', '/run/a.sock', '', ?)`,
		a, fmtTime(time.Now().UTC()))
	for _, q := range []string{
		`CREATE SCHEMA shadow AUTHORIZATION ` + pg.OwnerRole,
		`CREATE TABLE shadow.` + table + ` (session_id text, socket text)`,
		`CREATE UNIQUE INDEX ` + table + `_socket ON shadow.` + table + ` (socket)`,
		`INSERT INTO shadow.` + table + ` VALUES ('s', '/run/shadow.sock')`,
		`ALTER TABLE shadow.` + table + ` OWNER TO ` + pg.OwnerRole,
		`DO $$ BEGIN EXECUTE format('ALTER DATABASE %I SET search_path = shadow, public', current_database()); END $$`,
	} {
		pgExec(t, s, q)
	}
	shadow := func() []string {
		return catalogNames(t, s, "shadow 카탈로그", `
			SELECT 'rel ' || c.relname || ' ' || c.relkind::text FROM pg_class c JOIN pg_namespace n ON n.oid = c.relnamespace
			  WHERE n.nspname = 'shadow'
			UNION ALL SELECT 'col ' || table_name || '.' || column_name FROM information_schema.columns WHERE table_schema = 'shadow'
			UNION ALL SELECT 'row ' || session_id || ' ' || socket FROM shadow.`+table+`
			ORDER BY 1`)
	}
	before := shadow()
	if !slices.Contains(before, "rel "+table+" r") || !slices.Contains(before, "rel "+table+"_socket i") ||
		!slices.Contains(before, "row s /run/shadow.sock") {
		t.Fatalf("전제가 깨졌다 - shadow 에 동명 표 · 색인 · 행이 없다: %q", before)
	}
	inPublic := func() int64 {
		return pgCount(t, s, `SELECT count(*) FROM pg_class c JOIN pg_namespace n ON n.oid = c.relnamespace
			WHERE n.nspname = 'public' AND c.relname = ?`, table)
	}

	if err := raiseLedger(t, path, 38, nil); err != nil {
		t.Fatalf("search_path 앞에 동명 표가 있는 37→38 판올림: %v", err)
	}
	if got := shadow(); !slices.Equal(got, before) {
		added, removed := catalogDiff(before, got)
		t.Fatalf("올림이 shadow 를 바꿨다: 더함 %q 지움 %q", added, removed)
	}
	if n := inPublic(); n != 0 {
		t.Fatalf("올림 뒤 public 에 %s 가 %d 개 남았다", table, n)
	}

	if err := MigrateTo(ctx, path, 37, quietLog()); err != nil {
		t.Fatalf("search_path 앞에 동명 표가 있는 38→37 내림: %v", err)
	}
	if got := shadow(); !slices.Equal(got, before) {
		added, removed := catalogDiff(before, got)
		t.Fatalf("내림이 shadow 를 바꿨다: 더함 %q 지움 %q", added, removed)
	}
	if n := inPublic(); n != 1 {
		t.Fatalf("내림 뒤 public 의 %s 가 %d 개다", table, n)
	}
	if n := pgCount(t, s, `SELECT count(*) FROM public.`+table); n != 0 {
		t.Fatalf("되살린 표에 행이 %d 개다 - 038 은 원장의 행을 버린다", n)
	}
	if n := pgCount(t, s, `SELECT count(*) FROM pg_constraint k JOIN pg_class r ON r.oid = k.confrelid JOIN pg_namespace n ON n.oid = r.relnamespace
		WHERE k.conrelid = 'public.`+table+`'::regclass AND k.contype = 'f' AND n.nspname = 'public'`); n != 2 {
		t.Fatalf("되살린 표의 FK 가운데 public 을 가리키는 것이 %d 개다(2 여야 한다)", n)
	}

	pgExec(t, s, `DROP SCHEMA shadow CASCADE`)
	pgExec(t, s, `DO $$ BEGIN EXECUTE format('ALTER DATABASE %I RESET search_path', current_database()); END $$`)
	if v := pgCount(t, s, `SELECT max(version) FROM public.schema_version`); v != 37 {
		t.Fatalf("내린 판이 %d 다(37 여야 한다)", v)
	}
	if got := catalogSnapshot(t, s); !slices.Equal(got, want37) {
		added, removed := catalogDiff(want37, got)
		t.Fatalf("38→37 내린 public 이 갓 깐 판 37 과 다르다: 더함 %q 지움 %q", added, removed)
	}
}

// 되살릴 이름(표 · 기본키 색인 · 유일 색인 · 표의 행 형 - 관계가 아닌 열거 형도)이 원장 스키마에 이미 있으면 38→37 내림은 그 이름을 대고 거절하며 판 38 과
// 카탈로그가 그대로다. 남의 것을 덮거나 지우지 않고, 기본키 색인 이름이 부딪혀 Postgres 가 딴 이름을 짓는 표도 세우지 않는다.
func TestMigrateDownRefusesWhenTheRetiredNameIsTaken(t *testing.T) {
	table := retiredInbox(t)
	for _, c := range []struct {
		name, make, want string
	}{
		{"같은 이름 표", `CREATE TABLE public.` + table + ` (x text)`, table + "(relkind r)"},
		{"같은 이름 뷰", `CREATE VIEW public.` + table + ` AS SELECT 1 AS x`, table + "(relkind v)"},
		{"기본키 색인 이름", `CREATE INDEX ` + table + `_pkey ON public.machine (id)`, table + "_pkey(relkind i)"},
		{"유일 색인 이름", `CREATE INDEX ` + table + `_socket ON public.machine (id)`, table + "_socket(relkind i)"},
		{"같은 이름 복합 형", `CREATE TYPE public.` + table + ` AS (x text)`, table + "(relkind c)"},
		{"관계 없는 같은 이름 형", `CREATE TYPE public.` + table + ` AS ENUM ('x')`, table + "(형)"},
	} {
		t.Run(c.name, func(t *testing.T) {
			path, s := ledgerAtVersion(t, 38)
			pgExec(t, s, c.make)
			mustRefuseDown(t, path, s, 37, "증분 38", table, c.want, "이미 있다")
			if v := pgCount(t, s, `SELECT max(version) FROM public.schema_version`); v != 38 {
				t.Fatalf("거절했는데 판이 %d 다", v)
			}
		})
	}
}

// 038(올림)은 지울 표가 기준선이 만든 그 표의 모양(칸 · 제약 · 색인 · 주인)일 때만 지운다. 판 37 에서 원래 표를 다른 이름으로 옮기고 같은
// 이름에 다른 표(같은 주인 · 행 있음)를 두었거나, 기준선 표에 칸 · 색인을 더했거나, 주인이 다르거나, 기준선 밖 객체를 그 표에 자동 삭제
// 종속으로 묶었으면(OWNED BY 시퀀스 · 확장 통계 · 트리거 - CASCADE 없는 DROP 도 함께 지운다) 37→38 은 거절하고 판 37 · 그 표 · 행 · 카탈로그 · 그
// 종속(시퀀스는 번호 상태째)이 그대로다. 기준선 그대로의 표는 행과 함께 지우고, 기준 모양을 잰 사본(retireProbe)은 어느 쪽이든 남지 않는다.
func TestRetireUpDropsOnlyTheBaselineTable(t *testing.T) {
	table := retiredInbox(t)
	probes := func(t *testing.T, s *Store) int64 {
		t.Helper()
		return pgCount(t, s, `SELECT count(*) FROM pg_class WHERE relname LIKE ?`, retireProbe+"%")
	}
	baselineRow := func(t *testing.T, s *Store) {
		t.Helper()
		seed(t, s, "p")
		a := mustSessionAtOldSchema(t, s, "p", "cc-a")
		pgExec(t, s, `INSERT INTO public.`+table+`(session_id, machine_id, socket, mode, seen_at) VALUES (?, 'm1', '/run/a.sock', '', ?)`,
			a, fmtTime(time.Now().UTC()))
	}
	for _, c := range []struct {
		name string
		make []string
		want string
		keep string // 거절 뒤 1 을 내야 하는 질의(그 종속이 제 상태째 남았다) - 비면 안 잰다
	}{
		{"원래 표를 옮기고 같은 이름에 다른 표", []string{
			`ALTER TABLE public.` + table + ` RENAME TO ` + table + `_moved`,
			`CREATE TABLE public.` + table + ` (session_id text PRIMARY KEY, note text NOT NULL)`,
			`ALTER TABLE public.` + table + ` OWNER TO ` + pg.OwnerRole,
			`INSERT INTO public.` + table + ` VALUES ('s', 'keep')`,
		}, "기준선이 만든 그 표의 모양이 아니다", ""},
		{"기준선 표에 칸을 더함", []string{`ALTER TABLE public.` + table + ` ADD COLUMN note text`}, "기준선에 없는 것", ""},
		{"기준선 표에 색인을 더함", []string{`CREATE INDEX ` + table + `_mode ON public.` + table + ` (mode)`}, table + "_mode", ""},
		{"기준선 표의 제약을 뺌", []string{`ALTER TABLE public.` + table + ` DROP CONSTRAINT ` + table + `_socket_check`}, "빠진 것", ""},
		{"주인이 다름", []string{`ALTER TABLE public.` + table + ` OWNER TO postgres`}, "증분 38", ""},
		// 칸 · 제약 · 색인은 기준선 그대로인데 기준선 밖 객체가 그 표에 자동 삭제로 묶였다 - CASCADE 없는 DROP 도 그것을 함께 지운다.
		{"OWNED BY 로 묶은 시퀀스", []string{
			`CREATE SEQUENCE public.` + table + `_note_seq`,
			`ALTER SEQUENCE public.` + table + `_note_seq OWNER TO ` + pg.OwnerRole,
			`SELECT setval('public.` + table + `_note_seq', 41)`,
			`ALTER SEQUENCE public.` + table + `_note_seq OWNED BY public.` + table + `.socket`,
		}, "dep sequence public." + table + "_note_seq",
			`SELECT count(*) FROM public.` + table + `_note_seq WHERE last_value = 41 AND is_called`},
		{"확장 통계", []string{`CREATE STATISTICS public.` + table + `_st ON machine_id, socket FROM public.` + table},
			"dep statistics object public." + table + "_st", `SELECT count(*) FROM pg_statistic_ext WHERE stxname = '` + table + `_st'`},
		{"트리거", []string{
			`CREATE FUNCTION public.` + table + `_noop() RETURNS trigger LANGUAGE plpgsql AS $$BEGIN RETURN NEW; END$$`,
			`CREATE TRIGGER ` + table + `_noop BEFORE INSERT ON public.` + table + ` FOR EACH ROW EXECUTE FUNCTION public.` + table + `_noop()`,
		}, "dep trigger " + table + "_noop on public." + table, `SELECT count(*) FROM pg_trigger WHERE tgname = '` + table + `_noop'`},
	} {
		t.Run(c.name, func(t *testing.T) {
			path, s := ledgerAtVersion(t, 37)
			baselineRow(t, s)
			for _, q := range c.make {
				pgExec(t, s, q)
			}
			before := catalogSnapshot(t, s)
			rows := pgCount(t, s, `SELECT count(*) FROM public.`+table)
			err := raiseLedger(t, path, 38, nil)
			if err == nil || !strings.Contains(err.Error(), c.want) {
				t.Fatalf("다른 모양의 %s 를 지웠거나 사유가 다르다(기대 %q): %v", table, c.want, err)
			}
			t.Logf("거절: %v", err)
			if v := pgCount(t, s, `SELECT max(version) FROM public.schema_version`); v != 37 {
				t.Fatalf("거절했는데 판이 %d 다", v)
			}
			if got := catalogSnapshot(t, s); !slices.Equal(got, before) {
				added, removed := catalogDiff(before, got)
				t.Fatalf("거절했는데 카탈로그가 바뀌었다: 더함 %q 지움 %q", added, removed)
			}
			if n := pgCount(t, s, `SELECT count(*) FROM public.`+table); n != rows || n == 0 {
				t.Fatalf("거절했는데 %s 의 행이 %d → %d 다", table, rows, n)
			}
			if n := probes(t, s); n != 0 {
				t.Fatalf("기준 모양 사본이 %d 개 남았다", n)
			}
			if c.keep != "" {
				if n := pgCount(t, s, c.keep); n != 1 {
					t.Fatalf("거절했는데 그 종속이 제 상태째 남지 않았다(%s = %d)", c.keep, n)
				}
			}
		})
	}
	// 잠금이 먼저다: 다른 연결이 그 표를 고치는 중(커밋 전)이면 올림은 잠금을 기다렸다가 고친 것이 커밋된 뒤의 모양을 재고 거절한다 - 잠그기
	// 전에 잰 옛 모양으로 통과한 뒤 그사이 바뀐 표를 행째 지우지 않는다. 고치는 쪽은 그 표만 쥐는 맨 연결 트랜잭션이다(업무 Tx 는 전역 업무
	// 잠금을 쥐어 올림을 관문 앞에서 막는다).
	t.Run("잠금을 기다린 사이 칸을 더함", func(t *testing.T) {
		ctx := context.Background()
		path, s := ledgerAtVersion(t, 37)
		baselineRow(t, s)
		alter, err := s.db.raw.BeginTx(ctx, nil)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = alter.Rollback() })
		if _, err := alter.ExecContext(ctx, `ALTER TABLE public.`+table+` ADD COLUMN note text`); err != nil {
			t.Fatal(err)
		}
		m, run := pgMigrator(t, path, MigrateOptions{Target: 38, BackupDir: t.TempDir()})
		run.backup = func(context.Context, *migrateSession, int) (string, error) { return "시험 덤프", nil }
		done := make(chan error, 1)
		go func() { done <- m.migrateTo(ctx, run) }()
		waitUntil(t, "올림이 그 표의 잠금을 기다린다", func() bool {
			return pgCount(t, s, `SELECT count(*) FROM pg_locks WHERE relation = to_regclass(?) AND NOT granted`, "public."+table) == 1
		})
		if err := alter.Commit(); err != nil {
			t.Fatal(err)
		}
		select {
		case err = <-done:
		case <-time.After(20 * time.Second):
			t.Fatal("잠금을 놓은 뒤 20초 안에 올림이 끝나지 않았다")
		}
		if err == nil || !strings.Contains(err.Error(), "기준선에 없는 것") {
			t.Fatalf("잠금을 기다린 사이 칸이 더해진 %s 를 지웠거나 사유가 다르다: %v", table, err)
		}
		if v := pgCount(t, s, `SELECT max(version) FROM public.schema_version`); v != 37 {
			t.Fatalf("거절했는데 판이 %d 다", v)
		}
		if n := pgCount(t, s, `SELECT count(*) FROM public.`+table+` WHERE note IS NULL`); n != 1 {
			t.Fatalf("거절했는데 %s 의 행이 %d 개다(1 이어야 한다)", table, n)
		}
	})
	t.Run("기준선 그대로", func(t *testing.T) {
		path, s := ledgerAtVersion(t, 37)
		baselineRow(t, s)
		if err := raiseLedger(t, path, 38, nil); err != nil {
			t.Fatalf("기준선 그대로의 %s 를 걷는 37→38: %v", table, err)
		}
		if n := pgCount(t, s, `SELECT count(*) FROM pg_class c JOIN pg_namespace n ON n.oid = c.relnamespace
			WHERE n.nspname = 'public' AND c.relname = ?`, table); n != 0 {
			t.Fatalf("올림 뒤 public 에 %s 가 %d 개 남았다", table, n)
		}
		if n := probes(t, s); n != 0 {
			t.Fatalf("기준 모양 사본이 %d 개 남았다", n)
		}
	})
}

// 37→38→37→38 을 돌면 판마다 갓 깐 그 판과 카탈로그가 같다(올림이 행을 버리고, 내림이 빈 표를 되살리며, 다시 올림이 그 표를 걷는다).
func TestSessionInboxRetireRoundTrip(t *testing.T) {
	ctx := context.Background()
	table := retiredInbox(t)
	_, fresh38 := ledgerAtVersion(t, 38)
	want38 := catalogSnapshot(t, fresh38)

	path, s := ledgerAtVersion(t, 37)
	want37 := catalogSnapshot(t, s)
	if slices.Equal(want37, want38) {
		t.Fatal("판 37 과 38 의 카탈로그가 같다 - 맞대기의 좌표가 틀렸다")
	}
	seed(t, s, "p")
	a := mustSessionAtOldSchema(t, s, "p", "cc-a")
	pgExec(t, s, `INSERT INTO `+table+`(session_id, machine_id, socket, mode, seen_at) VALUES (?, 'm1', '/run/a.sock', '', ?)`,
		a, fmtTime(time.Now().UTC()))
	for i, step := range []struct {
		to   int
		want []string
	}{{38, want38}, {37, want37}, {38, want38}} {
		var err error
		if step.to > 37 {
			err = raiseLedger(t, path, step.to, nil)
		} else {
			err = MigrateTo(ctx, path, step.to, quietLog())
		}
		if err != nil {
			t.Fatalf("왕복 %d 번째(→%d): %v", i+1, step.to, err)
		}
		if got := catalogSnapshot(t, s); !slices.Equal(got, step.want) {
			added, removed := catalogDiff(step.want, got)
			t.Fatalf("왕복 %d 번째(→%d)가 갓 깐 그 판과 다르다: 더함 %q 지움 %q", i+1, step.to, added, removed)
		}
		if v := pgCount(t, s, `SELECT max(version) FROM schema_version`); v != int64(step.to) {
			t.Fatalf("왕복 %d 번째의 판이 %d 다", i+1, v)
		}
		if step.to == 37 {
			if n := pgCount(t, s, `SELECT count(*) FROM `+table); n != 0 {
				t.Fatalf("되살린 표에 행이 %d 개다 - 038 이 버린 행이 돌아왔다", n)
			}
		}
	}
	if n := pgCount(t, s, `SELECT count(*) FROM session WHERE id = ?`, a); n != 1 {
		t.Fatal("왕복이 세션 행을 지웠다")
	}
}
