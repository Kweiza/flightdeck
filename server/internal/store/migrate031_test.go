package store

import (
	"context"
	"net/url"
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/kweiza/flightdeck/internal/auth"
	"github.com/kweiza/flightdeck/internal/judge"
	"github.com/kweiza/flightdeck/internal/model"
	"github.com/kweiza/flightdeck/internal/store/pg"
	"github.com/kweiza/flightdeck/internal/store/storetest"
)

// 증분 031(기기 점유 · 기기 세션 관측 · 알림 시도)의 올림 · 내림과 앱 역할 권한을 잠근다. 내림은 생존 표 둘을 행이 있어도 비우고 내리고,
// 시도 표는 행이 있거나 번호를 낸 적이 있으면 거절한다(덤프 안내).

// bellLedger 는 원장 s 에 계정 a · 기기 m-a · 세션 하나 · 카드 p/it 의 원장 발송 알림(대상 a)을 심고, 기기 m-a 가 그 세션 목록으로
// 점유를 차지한 상태를 만든다.
func bellLedger(t *testing.T, s *Store) (model.Session, int64) {
	t.Helper()
	seed(t, s, "p")
	addAccount(t, s, "a", auth.RoleMember)
	addDevice(t, s, "m-a", "a", true)
	sess, _, err := s.OpenSessionAs(context.Background(), "p", "m-a", "/w/a", "cc-a", "", model.HarnessClaude, time.Time{})
	if err != nil {
		t.Fatal(err)
	}
	mustItem(t, s, "p", "it")
	n := plantNotification(t, s, "p", "it", "a")
	pgExec(t, s, `UPDATE notification SET ring_by = 'ledger' WHERE id = ?`, n)
	chargeBell(t, s, sess)
	return sess, n
}

// chargeBell 은 기기 m-a 가 세션 sess 하나의 목록으로 점유를 차지하게 한다.
func chargeBell(t *testing.T, s *Store, sess model.Session) {
	t.Helper()
	if _, err := putSessions(s, "m-a", "a", chargeReq(agentX, runX1, 0, 1, obsOf(sess.ID, regA, 1)), bellT0); err != nil {
		t.Fatalf("차지: %v", err)
	}
}

func TestMigrate031(t *testing.T) {
	ctx := context.Background()
	_, fresh30 := ledgerAtVersion(t, 30)
	want30 := catalogSnapshot(t, fresh30)
	_, fresh31 := ledgerAtVersion(t, 31)
	want31 := catalogSnapshot(t, fresh31)
	bellTables := []string{"device_report", "device_session", "notification_attempt"}
	rows := func(t *testing.T, s *Store) []int64 {
		t.Helper()
		var out []int64
		for _, tb := range bellTables {
			out = append(out, pgCount(t, s, `SELECT count(*) FROM `+tb))
		}
		return out
	}
	sameCatalog := func(t *testing.T, s *Store, want []string, what string) {
		t.Helper()
		if got := catalogSnapshot(t, s); !slices.Equal(got, want) {
			added, removed := catalogDiff(want, got)
			t.Fatalf("%s: 더함 %q 지움 %q", what, added, removed)
		}
	}

	path, s := ledgerAtVersion(t, 30)
	t.Run("올림", func(t *testing.T) {
		if err := raiseLedger(t, path, 31, nil); err != nil {
			t.Fatalf("30→31: %v", err)
		}
		sameCatalog(t, s, want31, "올린 판 31 이 갓 깐 판 31 과 다르다")
		if got := rows(t, s); !slices.Equal(got, []int64{0, 0, 0}) {
			t.Fatalf("새 표 행 %v", got)
		}
	})
	t.Run("빈 내림", func(t *testing.T) {
		if err := MigrateTo(ctx, path, 30, quietLog()); err != nil {
			t.Fatalf("빈 표의 31→30: %v", err)
		}
		sameCatalog(t, s, want30, "내린 판 30 이 갓 깐 판 30 과 다르다")
		if err := raiseLedger(t, path, 31, nil); err != nil {
			t.Fatalf("다시 올리기: %v", err)
		}
		sameCatalog(t, s, want31, "다시 올린 판 31 이 다르다")
	})
	var sess model.Session
	var n int64
	t.Run("생존 행만 있으면 비우고 내린다", func(t *testing.T) {
		// 기기 세션 쓰기는 지금 판의 표(증분 036 의 대화 관측)까지 쓴다 - 꼭대기로 올린 뒤 쓰고, 30 으로 내린다(그 위 판의 생존 표도 비운다).
		if err := raiseLedger(t, path, SchemaVersion, nil); err != nil {
			t.Fatalf("31→%d: %v", SchemaVersion, err)
		}
		sess, n = bellLedger(t, s)
		if got := rows(t, s); !slices.Equal(got, []int64{1, 1, 0}) {
			t.Fatalf("전제: 생존 행 %v", got)
		}
		if err := MigrateTo(ctx, path, 30, quietLog()); err != nil {
			t.Fatalf("생존 행이 있는 31→30: %v", err)
		}
		sameCatalog(t, s, want30, "생존 행을 비우고 내린 판 30 이 다르다")
		if err := raiseLedger(t, path, 31, nil); err != nil {
			t.Fatalf("다시 올리기: %v", err)
		}
		if got := rows(t, s); !slices.Equal(got, []int64{0, 0, 0}) {
			t.Fatalf("다시 올린 생존 표에 옛 행 %v", got)
		}
	})
	t.Run("시도 행이 있으면 거절 - 생존 행도 그대로", func(t *testing.T) {
		// 시도 쓰기는 지금 판의 칸(증분 035 의 시도 대화 cc)까지 쓴다 - 꼭대기로 올린 뒤 쓰고, 30 으로의 내림이 증분 31 에서 서는지 잰다(그
		// 위 판들은 비우거나 빈 것이라 서지 않는다 - 한 트랜잭션이라 선 내림은 아무것도 안 바꾼다).
		if err := raiseLedger(t, path, SchemaVersion, nil); err != nil {
			t.Fatalf("31→%d: %v", SchemaVersion, err)
		}
		chargeBell(t, s, sess)
		mustPlan(t, s, PairKey{Notification: n, Account: "a"}, judge.Plan{New: []judge.PlanChoice{choice(1, sess)}}, bellT0)
		mustRefuseDown(t, path, s, 30, "증분 31", "notification_attempt 1행", "전달 시도 기록을", "fd migrate --rollback")
		if got := rows(t, s); !slices.Equal(got, []int64{1, 1, 1}) {
			t.Fatalf("거절한 내림 뒤 행 %v(기대 생존 행까지 그대로)", got)
		}
	})
	t.Run("번호를 낸 뒤 대상 CASCADE 로 빈 표도 거절", func(t *testing.T) {
		if err := s.DeleteItem(ctx, "p", "it"); err != nil {
			t.Fatal(err)
		}
		if n := pgCount(t, s, `SELECT count(*) FROM notification_attempt`); n != 0 {
			t.Fatalf("전제: 시도 표가 비어야 한다(%d)", n)
		}
		mustRefuseDown(t, path, s, 30, "번호를 낸 적이 있다", "notification_attempt.id 마지막 1", "fd migrate --rollback")
	})

	// 덤프 복원은 시도 번호를 덤프 때 자리로 되감는다: 복원한 원장의 다음 번호는 덤프 때 마지막 번호 + 1 이고(처음부터가 아니다),
	// 그 번호는 덤프 뒤 원래 원장이 이미 다른 시도에 냈을 수 있다 - 기기가 번호와 함께 논리 키(난 때 · 알림 · 회차 · 세션)를 맞대는 까닭.
	// 덤프 · 복원은 클러스터 안 사본(CREATE DATABASE … TEMPLATE)으로 흉내 낸다 - 시퀀스 상태가 덤프 · 복원과 같이 옮겨진다.
	t.Run("덤프 복원 뒤 다음 id", func(t *testing.T) {
		path, s := ledgerAtVersion(t, SchemaVersion)
		sess, n := bellLedger(t, s)
		key := PairKey{Notification: n, Account: "a"}
		first := mustPlan(t, s, key, judge.Plan{New: []judge.PlanChoice{choice(1, sess)}}, bellT0).IDs[0]

		_ = s.Close()
		storetest.SettleClients(t, path, 0)
		u, err := url.Parse(path)
		if err != nil {
			t.Fatal(err)
		}
		name := strings.TrimPrefix(u.Path, "/")
		copyName := name + "_dump"
		admin := pgOpen(t, os.Getenv(storetest.EnvDSN))
		if _, err := admin.db.ExecContext(ctx, `CREATE DATABASE "`+copyName+`" TEMPLATE "`+name+`"`); err != nil {
			t.Fatalf("사본: %v", err)
		}
		t.Cleanup(func() {
			_, _ = admin.db.ExecContext(context.Background(), `DROP DATABASE IF EXISTS "`+copyName+`" WITH (FORCE)`)
		})

		s = pgOpen(t, path)
		after := mustPlan(t, s, key, judge.Plan{New: []judge.PlanChoice{{Round: 2, Rung: 1, Session: sess.ID, Machine: "m-a"}}},
			bellT0.Add(time.Hour)).IDs[0]
		u.Path = "/" + copyName
		restored := pgOpen(t, u.String())
		again := mustPlan(t, restored, key, judge.Plan{New: []judge.PlanChoice{{Round: 3, Rung: 1, Session: sess.ID, Machine: "m-a"}}},
			bellT0.Add(2*time.Hour)).IDs[0]
		if again != first+1 || again != after {
			t.Fatalf("복원한 원장의 다음 번호 %d(덤프 때 마지막 %d, 원래 원장이 덤프 뒤 낸 번호 %d)", again, first, after)
		}
		if a, b := attemptOf(t, s, after), attemptOf(t, restored, again); a.Round == b.Round {
			t.Fatalf("같은 번호가 같은 논리 키를 가리킨다 - 시험 전제가 깨졌다: %+v · %+v", a, b)
		}
	})
}

// 031 의 꼴: 세대 칸(관측 세대 · 임대 세대)은 1 이상이고(서버가 내는 점유 세대가 1 부터다), 기기 세션 관측은 세션 열쇠 하나로 찾는
// 색인이 있다(세션 행이 지워질 때의 CASCADE · 세션 목록 PUT 의 주인 읽기). 관측 시각 색인은 없다 - 후보 읽기는 세션 · 기기 열쇠로 좁힌
// 뒤 시각을 거른다.
func TestDoorbellShape(t *testing.T) {
	_, s := ledgerAtVersion(t, SchemaVersion)
	sess, n := bellLedger(t, s)
	mustPlan(t, s, PairKey{Notification: n, Account: "a"}, judge.Plan{New: []judge.PlanChoice{choice(1, sess)}}, bellT0)
	for _, q := range []string{
		`UPDATE device_session SET obs_gen = 0`,
		`UPDATE notification_attempt SET holder_gen = 0`,
	} {
		if _, err := s.db.ExecContext(context.Background(), q); err == nil || !strings.Contains(err.Error(), "23514") {
			t.Errorf("%q: %v(기대 CHECK 거절)", q, err)
		}
	}
	got := scanStrings(t, s, `SELECT regexp_replace(indexdef, '^.* USING ', '') FROM pg_indexes WHERE tablename = 'device_session'
		ORDER BY 1`)
	if want := []string{"btree (machine_id, session_id)", "btree (session_id)"}; !slices.Equal(got, want) {
		t.Fatalf("기기 세션 색인 %q(기대 %q)", got, want)
	}
}

// 앱 역할(서버가 붙는 역할)은 새 표 셋에 읽기 · 쓰기 · 지우기를 하고, 시도 번호를 되감거나 표를 비우거나 꼴을 바꾸지 못한다. 세션 목록
// PUT · 계획 · 보고 · 기기 시도 목록이 앱 역할로 끝까지 돈다.
func TestAttemptAppRole(t *testing.T) {
	ctx := context.Background()
	path, owner := ledgerAtVersion(t, SchemaVersion)
	sess, n := bellLedger(t, owner)
	dsn, _ := loginAs(t, owner, path, pg.AppRole)
	app, err := OpenWithLogger(dsn, quietLog())
	if err != nil {
		t.Fatalf("앱 역할로 열지 못했다: %v", err)
	}
	defer app.Close()

	if _, err := putSessions(app, "m-a", "a", holdReq(agentX, runX1, 1, 2, obsOf(sess.ID, regA, 2)), bellT0.Add(time.Second)); err != nil {
		t.Fatalf("앱 역할 세션 목록: %v", err)
	}
	key := PairKey{Notification: n, Account: "a"}
	id := mustPlan(t, app, key, judge.Plan{New: []judge.PlanChoice{choice(1, sess)}}, bellT0).IDs[0]
	page, err := DeviceAttemptsIn(ctx, app.db, DeviceAttemptsQuery{Machine: "m-a", Account: "a", Agent: agentX, Gen: 1, Limit: 10,
		Now: bellT0.Add(time.Second)})
	if err != nil || len(page.Attempts) != 1 || page.Attempts[0].ID != id {
		t.Fatalf("앱 역할 시도 목록 %+v, %v", page, err)
	}
	p := auth.Principal{Kind: auth.KindDevice, AccountID: "a", MachineID: "m-a"}
	if res, err := settleReport(app, p, n, report(agentX, 1, item(id, 1, 1, model.OutcomeDelivered, "")), bellT0.Add(2*time.Second)); err != nil ||
		res.Results[0].Result != model.ReportSettled {
		t.Fatalf("앱 역할 보고 %+v, %v", res, err)
	}
	if _, err := putSessions(app, "m-a", "a", holdReq(agentX, runX1, 1, 3), bellT0.Add(3*time.Second)); err != nil {
		t.Fatalf("앱 역할 목록 비우기(관측 행 지우기): %v", err)
	}
	for _, q := range []string{
		`SELECT setval(pg_get_serial_sequence('notification_attempt', 'id'), 1)`,
		`TRUNCATE notification_attempt`,
		`TRUNCATE device_report`,
		`ALTER TABLE device_session ADD COLUMN x text`,
		`DROP TABLE notification_attempt`,
	} {
		if _, err := app.db.ExecContext(ctx, q); err == nil || !strings.Contains(err.Error(), "42501") && !strings.Contains(err.Error(),
			"must be owner") && !strings.Contains(err.Error(), "permission denied") {
			t.Errorf("앱 역할이 %q 를 했다: %v", q, err)
		}
	}
	if err := app.DeleteItem(ctx, "p", "it"); err != nil {
		t.Fatalf("앱 역할 카드 지우기: %v", err)
	}
	if n := pgCount(t, owner, `SELECT count(*) FROM notification_attempt`); n != 0 {
		t.Fatalf("카드를 지웠는데 시도 %d 행", n)
	}
}
