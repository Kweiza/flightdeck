package store

import (
	"context"
	"errors"
	"go/ast"
	"go/parser"
	"go/token"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/kweiza/flightdeck/internal/auth"
	"github.com/kweiza/flightdeck/internal/judge"
)

// 관측 트랜잭션의 잠금 시험(설계 「자격 잠금」): 자격 변경과 관측 적재 · 발급은 자격 행에서 한 줄로 서고, want 읽기는 발급과 같은
// ObsTx 안이라 스키마 키를 먼저 잡으며, 이전 실행기는 스키마 키를 전역 키 앞에 잡는다.

// heldObsTx 는 클로저 안에서 멈춰 있는 관측 트랜잭션이다. release 를 부르면 클로저가 끝나고 결과가 done 으로 온다.
type heldObsTx struct {
	release func()
	done    chan error
}

// holdObsTx 는 좌표 (machine, "p") 의 ObsTx 를 열어 body 를 부른 뒤 release 까지 쥐고 있다. body 가 끝나야 돌아온다.
func holdObsTx(t *testing.T, s *Store, machine string, body func(*ObsTx) error) heldObsTx {
	t.Helper()
	in, out := make(chan struct{}), make(chan struct{})
	h := heldObsTx{done: make(chan error, 1)}
	var once bool
	h.release = func() {
		if !once {
			once = true
			close(out)
		}
	}
	go func() {
		h.done <- s.ObsTx(context.Background(), machine, "p", func(o *ObsTx) error {
			err := body(o)
			close(in)
			<-out
			return err
		})
	}()
	select {
	case <-in:
	case err := <-h.done:
		t.Fatalf("쥐려던 관측 트랜잭션이 먼저 끝났다: %v", err)
	case <-time.After(10 * time.Second):
		t.Fatal("관측 트랜잭션이 클로저에 닿지 않았다")
	}
	t.Cleanup(h.release)
	return h
}

// heldTx 는 클로저 안에서 멈춰 있는 업무 쓰기 트랜잭션이다.
func holdTx(t *testing.T, s *Store, body func(*Tx) error) heldObsTx {
	t.Helper()
	in, out := make(chan struct{}), make(chan struct{})
	h := heldObsTx{done: make(chan error, 1)}
	var once bool
	h.release = func() {
		if !once {
			once = true
			close(out)
		}
	}
	go func() {
		h.done <- s.Tx(context.Background(), func(tx *Tx) error {
			err := body(tx)
			close(in)
			<-out
			return err
		})
	}()
	select {
	case <-in:
	case err := <-h.done:
		t.Fatalf("쥐려던 업무 트랜잭션이 먼저 끝났다: %v", err)
	case <-time.After(10 * time.Second):
		t.Fatal("업무 트랜잭션이 클로저에 닿지 않았다")
	}
	t.Cleanup(h.release)
	return h
}

func recvErr(t *testing.T, what string, done <-chan error) error {
	t.Helper()
	select {
	case err := <-done:
		return err
	case <-time.After(10 * time.Second):
		t.Fatalf("10초 안에 끝나지 않았다: %s", what)
		return nil
	}
}

// 자격 변경이 먼저 그 행을 잡았으면(lockCredRow) 관측 적재 · 발급은 그 커밋을 기다린 뒤 바뀐 자격을 보고 401(auth.ErrActorGone) · 쓰기 0 ·
// 발급 0 이다. 변경 셋(토큰 교체 · 철회 · 계정 끄기)마다 잰다.
func TestObsWaitsForAPendingCredentialChange(t *testing.T) {
	for _, c := range []struct {
		name   string
		change func(tx *Tx) error
	}{
		{"토큰 교체", func(tx *Tx) error {
			if err := lockCredRow(tx, credMachine, "m-a"); err != nil {
				return err
			}
			_, err := tx.tx.ExecContext(tx.ctx, `UPDATE machine SET token_hash = 'new-hash' WHERE id = 'm-a'`)
			return err
		}},
		{"철회", func(tx *Tx) error {
			if err := lockCredRow(tx, credMachine, "m-a"); err != nil {
				return err
			}
			_, err := tx.tx.ExecContext(tx.ctx, `UPDATE machine SET revoked_at = 't' WHERE id = 'm-a'`)
			return err
		}},
		{"계정 끄기", func(tx *Tx) error {
			if err := lockCredRow(tx, credAccount, "a"); err != nil {
				return err
			}
			_, err := tx.tx.ExecContext(tx.ctx, `UPDATE account SET disabled_at = 't' WHERE id = 'a'`)
			return err
		}},
	} {
		t.Run(c.name, func(t *testing.T) {
			s, pa, _ := obsLedger(t)
			mustObsLoad(t, s, pa, obsIn(1, "", wt("/w/a")))
			before := obsRows(t, s)

			// 적재: 변경이 쥔 동안 끝나지 않고, 커밋 뒤 401 · 쓰기 0.
			ch := holdTx(t, s, c.change)
			done := make(chan error, 1)
			go func() { _, err := obsLoad(s, pa, obsIn(2, "", wt("/w/a"), wt("/w/b")), obsT0); done <- err }()
			if finished, err := finishedOrBlocked(t, "적재가 자격 행에서 선다", s, done); finished {
				t.Fatalf("자격 변경이 쥔 동안 적재가 끝났다: %v", err)
			}
			ch.release()
			if err := recvErr(t, "변경 커밋", ch.done); err != nil {
				t.Fatalf("변경: %v", err)
			}
			if err := recvErr(t, "적재", done); !errors.Is(err, auth.ErrActorGone) {
				t.Fatalf("변경 뒤 적재 = %v(want ErrActorGone)", err)
			}
			if got := obsRows(t, s); !slices.Equal(got, before) {
				t.Fatalf("변경 뒤 적재가 썼다 %v → %v", before, got)
			}
		})
	}
	t.Run("발급", func(t *testing.T) {
		s, pa, _ := obsLedger(t)
		mustObsLoad(t, s, pa, obsIn(1, "", wt("/w/a")))
		ch := holdTx(t, s, func(tx *Tx) error {
			if err := lockCredRow(tx, credMachine, "m-a"); err != nil {
				return err
			}
			_, err := tx.tx.ExecContext(tx.ctx, `UPDATE machine SET revoked_at = 't' WHERE id = 'm-a'`)
			return err
		})
		done := make(chan error, 1)
		go func() { _, err := obsIssue(s, pa, []judge.ObsKey{ancestry(1)}, obsT0); done <- err }()
		if finished, err := finishedOrBlocked(t, "발급이 자격 행에서 선다", s, done); finished {
			t.Fatalf("자격 변경이 쥔 동안 발급이 끝났다: %v", err)
		}
		ch.release()
		if err := recvErr(t, "변경 커밋", ch.done); err != nil {
			t.Fatal(err)
		}
		if err := recvErr(t, "발급", done); !errors.Is(err, auth.ErrActorGone) {
			t.Fatalf("변경 뒤 발급 = %v(want ErrActorGone)", err)
		}
		if got := obsRows(t, s); got[2] != 0 {
			t.Fatalf("변경 뒤 발급이 물음 %d 개를 적었다", got[2])
		}
	})
}

// 관측 트랜잭션이 먼저 자격 행을 잡았으면 실제 자격 변경 넷(토큰 교체 · 철회 · 계정 끄기 · 관리자 복구의 다시 켜기)은 그 커밋을 기다린다 -
// 적재는 그대로 서고 변경은 그 뒤에 선다. beat 의 last_seen 갱신(TouchMachine)은 기다리지 않는다.
func TestCredentialChangesWaitForAnOpenObsTx(t *testing.T) {
	ctx := context.Background()
	for _, c := range []struct {
		name    string
		prepare func(t *testing.T, s *Store)
		change  func(s *Store) error
		applied string // 변경이 선 뒤 참이어야 하는 질의(count = 1)
	}{
		{"토큰 교체", nil, func(s *Store) error {
			return s.Tx(ctx, func(tx *Tx) error {
				return attachDeviceToken(tx, "m-a", "a", "m-a", "fdd_new", "", fmtTime(obsT0))
			})
		}, `SELECT count(*) FROM machine WHERE id = 'm-a' AND token_prefix IS NOT NULL`},
		{"철회", nil, func(s *Store) error {
			_, err := s.RevokeMachine(ctx, "m-a", auth.Principal{AccountID: "adm"}, func(auth.Principal, string) error { return nil }, At(obsT0))
			return err
		}, `SELECT count(*) FROM machine WHERE id = 'm-a' AND revoked_at IS NOT NULL`},
		{"계정 끄기", nil, func(s *Store) error {
			_, err := s.SetAccountDisabled(ctx, "a", true, AccountActor("adm"), At(obsT0))
			return err
		}, `SELECT count(*) FROM account WHERE id = 'a' AND disabled_at IS NOT NULL`},
		{"관리자 복구", func(t *testing.T, s *Store) {
			pgExec(t, s, `UPDATE account SET role = ?, disabled_at = 't' WHERE id = 'a'`, auth.RoleAdmin)
		}, func(s *Store) error {
			_, err := s.RecoverAdmin(ctx, "a", obsT0)
			return err
		}, `SELECT count(*) FROM account WHERE id = 'a' AND disabled_at IS NULL`},
	} {
		t.Run(c.name, func(t *testing.T) {
			s, pa, _ := obsLedger(t)
			addAccount(t, s, "adm", auth.RoleAdmin)
			if c.prepare != nil {
				c.prepare(t, s)
			}
			// 관측 트랜잭션은 적재 · 발급과 같은 주체 재기(actorNow - 자격 행 잠금 뒤)를 지나고 쥔다. 다시 켜기는 꺼진 계정이라 주체 재기가
			// 거절하지만 잠금은 그 앞에서 이미 쥐었다.
			ho := holdObsTx(t, s, "m-a", func(o *ObsTx) error {
				_ = o.actorNow(pa, obsT0)
				return nil
			})
			// beat 는 서지 않는다.
			if err := s.Tx(ctx, func(tx *Tx) error { return tx.TouchMachine("m-a", obsT0.Add(time.Minute)) }); err != nil {
				t.Fatalf("관측이 쥔 동안 beat: %v", err)
			}
			done := make(chan error, 1)
			go func() { done <- c.change(s) }()
			if finished, err := finishedOrBlocked(t, "자격 변경이 관측 뒤에 선다", s, done); finished {
				t.Fatalf("관측 트랜잭션이 쥔 동안 자격 변경이 끝났다: %v", err)
			}
			ho.release()
			if err := recvErr(t, "관측 트랜잭션", ho.done); err != nil {
				t.Fatalf("관측 트랜잭션: %v", err)
			}
			if err := recvErr(t, "자격 변경", done); err != nil {
				t.Fatalf("관측 뒤 자격 변경: %v", err)
			}
			if n := pgCount(t, s, c.applied); n != 1 {
				t.Fatalf("변경이 안 섰다(%s = %d)", c.applied, n)
			}
		})
	}
}

// 적재가 먼저 선 경우: 적재가 커밋한 뒤에 변경이 서고, 그 뒤의 읽기는 자격 대조로 그 관측을 안 본다.
func TestObsLoadFirstThenCredentialChange(t *testing.T) {
	ctx := context.Background()
	s, pa, _ := obsLedger(t)
	addAccount(t, s, "adm", auth.RoleAdmin)
	ho := holdObsTx(t, s, "m-a", func(o *ObsTx) error {
		_, err := o.Load(pa, obsIn(1, "", wt("/w/a")), At(obsT0))
		return err
	})
	done := make(chan error, 1)
	go func() {
		_, err := s.RevokeMachine(ctx, "m-a", auth.Principal{AccountID: "adm"}, func(auth.Principal, string) error { return nil }, At(obsT0))
		done <- err
	}()
	if finished, err := finishedOrBlocked(t, "철회가 적재 뒤에 선다", s, done); finished {
		t.Fatalf("적재가 쥔 동안 철회가 끝났다: %v", err)
	}
	ho.release()
	if err := recvErr(t, "적재", ho.done); err != nil {
		t.Fatalf("적재: %v", err)
	}
	if err := recvErr(t, "철회", done); err != nil {
		t.Fatalf("철회: %v", err)
	}
	if got := obsRows(t, s); got[0] != 1 || got[1] != 1 {
		t.Fatalf("먼저 선 적재가 안 남았다 %v", got)
	}
	if v := obsView(t, s); len(v.Repos) != 0 {
		t.Fatalf("철회 뒤 읽기가 그 관측을 본다 %+v", v.Repos)
	}
}

// want 읽기는 발급과 같은 ObsTx 안이다 - 첫 문장이 스키마 키(공유)라, 그것이 열린 동안 실제 33→32 내림은 관측 표 잠금이 아니라 스키마
// 키에서 기다리고, 놓으면 둘 다 교착 없이 끝난다. 내림 뒤의 want 는 판 확인에서 닫힌다(ObsSchemaError - 쓰기 0).
func TestObsWantAndARealDowngradeBothFinish(t *testing.T) {
	ctx := context.Background()
	path, s := ledgerAtVersion(t, 33)
	addProjectRow(t, s, "p")
	addAccount(t, s, "a", auth.RoleMember)
	pa := obsPrincipal(addDevice(t, s, "m-a", "a", true), "m-a")
	pb := obsPrincipal(addDevice(t, s, "m-b", "a", true), "m-b")
	for i, p := range []auth.Principal{pa, pb} {
		in := obsIn(1, "", wt("/w/a"))
		sha, at := hex40(10+i), "2026-12-01T08:00:00Z"
		in.Repo.DefaultRemote, in.Repo.DefaultRemoteSHA, in.Repo.DefaultFetchedAt = ptr("origin"), &sha, &at
		mustObsLoad(t, s, p, in)
	}
	want := func(o *ObsTx) (ObsWantResult, error) {
		res, ok, err := o.Want(pa, nil, obsT0, obsT0.Add(10*time.Minute))
		if err == nil && !ok {
			err = errors.New("발급하지 않았다")
		}
		return res, err
	}
	var first ObsWantResult
	ho := holdObsTx(t, s, "m-a", func(o *ObsTx) error {
		var err error
		first, err = want(o)
		return err
	})
	if len(first.Plan.Keys) == 0 {
		t.Fatal("전제: 끝 후보 둘이 갈려 물음이 있어야 한다")
	}
	down := make(chan error, 1)
	go func() { down <- MigrateTo(ctx, path, 32, quietLog()) }()
	waitUntil(t, "내림이 스키마 키에서 기다린다", func() bool {
		for _, l := range advisoryLocks(t, s, false) {
			if l.sub == 1 && l.key == schemaLockKey && l.mode == "ExclusiveLock" {
				return true
			}
		}
		select {
		case err := <-down:
			t.Fatalf("want 트랜잭션이 열린 동안 내림이 끝났다: %v", err)
		default:
		}
		return false
	})
	for _, q := range lockWaitQueries(t, s) {
		if !strings.Contains(q, "pg_advisory_lock") {
			t.Fatalf("내림이 스키마 키가 아닌 자리에서 기다린다: %q", q)
		}
	}
	ho.release()
	if err := recvErr(t, "want 트랜잭션", ho.done); err != nil {
		t.Fatalf("want 트랜잭션: %v", err)
	}
	if err := recvErr(t, "내림", down); err != nil {
		t.Fatalf("내림: %v", err)
	}
	err := s.ObsTx(ctx, "m-a", "p", func(o *ObsTx) error { _, err := want(o); return err })
	var se *ObsSchemaError
	if !errors.As(err, &se) || se.Ledger != 32 {
		t.Fatalf("내림 뒤 want = %v(want ObsSchemaError 32)", err)
	}
}

func ptr(s string) *string { return &s }

// countingReader 는 읽기 질의마다 돌려준 행의 바이트(pg_column_size 합)를 센다 - 같은 질의 · 인자를 합계 꼴로 한 번 더 돌린다.
type countingReader struct {
	t     *testing.T
	q     Reader
	bytes int64
}

func (c *countingReader) measure(ctx context.Context, q string, args []any) {
	var n int64
	if err := c.q.QueryRowContext(ctx, `SELECT COALESCE(sum(pg_column_size(m.*)), 0) FROM (`+q+`) m`, args...).Scan(&n); err != nil {
		c.t.Fatalf("읽은 바이트 재기: %v\n%s", err, q)
	}
	c.bytes += n
}

func (c *countingReader) QueryContext(ctx context.Context, q string, args ...any) (*rowSet, error) {
	c.measure(ctx, q, args)
	return c.q.QueryContext(ctx, q, args...)
}

func (c *countingReader) QueryRowContext(ctx context.Context, q string, args ...any) *row {
	c.measure(ctx, q, args)
	return c.q.QueryRowContext(ctx, q, args...)
}

// want 재료 읽기(obsWantRead)는 발급 전용 투영이다: 답 이력(다른 끝의 옛 답 · 큰 파일 답) · 다른 기기의 큰 축이 늘어도 PUT 하나가 읽는
// 바이트가 그대로다.
func TestObsWantReadBytesDoNotGrowWithHistory(t *testing.T) {
	ctx := context.Background()
	s, pa, pb := obsLedger(t)
	for i, p := range []auth.Principal{pa, pb} {
		in := obsIn(1, "", wt("/w/main"), judge.ObsWorktree{Path: "/w/x", HeadSHA: ptr(hex40(30 + i)), Errors: "{}"})
		in.Repo.DefaultLocalSHA = ptr(hex40(10 + i))
		mustObsLoad(t, s, p, in)
	}
	// 끝 후보 커밋의 명부 파일 답(큰 본문)이 이미 있다 - want 는 그 답이 있다는 것만 알면 되고 본문은 읽지 않는다.
	big := strings.Repeat("A", 200<<10)
	for _, sha := range []string{hex40(10), hex40(11)} {
		pgExec(t, s, `INSERT INTO observation_answer(machine_id, project, kind, a, b, content_b64, cred, at) VALUES ('m-a', 'p', 'file', ?, ?,
			?, ?, ?)`, sha, ".flightdeck.yaml", big, pa.DeviceToken, fmtTime(obsT0))
	}
	read := func() (ObsWantResult, int64) {
		var res ObsWantResult
		c := &countingReader{t: t}
		if err := s.ReadTx(ctx, func(q Reader) error {
			c.q = q
			var err error
			res, err = obsWantRead(ctx, c, "p", "m-a", nil)
			return err
		}); err != nil {
			t.Fatalf("want 읽기: %v", err)
		}
		return res, c.bytes
	}
	before, b1 := read()
	if b1 == 0 || len(before.Plan.Keys) == 0 {
		t.Fatalf("전제: 읽은 바이트 %d · 물음 %v", b1, before.Plan.Keys)
	}
	if b1 > 16<<10 {
		t.Fatalf("want 읽기가 %d 바이트를 읽었다 - 파일 답 본문을 읽는다", b1)
	}
	// 이력: 이 기기의 옛 끝에 대한 조상 답 · 큰 파일 답, 다른 기기의 큰 축.
	for i := range 200 {
		pgExec(t, s, `INSERT INTO observation_answer(machine_id, project, kind, a, b, result, cred, at) VALUES ('m-a', 'p', 'ancestry', ?, ?,
			'ancestor', ?, ?)`, hex40(1000+i), hex40(5000+i), pa.DeviceToken, fmtTime(obsT0))
	}
	for i := range 20 {
		pgExec(t, s, `INSERT INTO observation_answer(machine_id, project, kind, a, b, content_b64, cred, at) VALUES ('m-a', 'p', 'file', ?, ?,
			?, ?, ?)`, hex40(9000+i), ".flightdeck.yaml", big, pa.DeviceToken, fmtTime(obsT0))
		pgExec(t, s, `INSERT INTO observation_answer(machine_id, project, kind, a, b, content_b64, cred, at) VALUES ('m-b', 'p', 'file', ?, ?,
			?, ?, ?)`, hex40(9000+i), ".flightdeck.yaml", big, pb.DeviceToken, fmtTime(obsT0))
	}
	pgExec(t, s, `UPDATE observation_worktree SET changed = ? WHERE machine_id = 'm-b'`, `{"paths":["`+big+`"]}`)
	after, b2 := read()
	if b2 != b1 {
		t.Fatalf("이력이 늘자 PUT 하나가 읽는 바이트가 %d → %d", b1, b2)
	}
	if !slices.EqualFunc(after.Plan.Keys, before.Plan.Keys, func(x, y judge.ObsKey) bool { return x == y }) {
		t.Fatalf("이력이 want 를 바꿨다 %v → %v", before.Plan.Keys, after.Plan.Keys)
	}
}

// 이전 실행기는 스키마 키(배타)를 전역 키 **앞에** 잡는다 - 열린 관측 트랜잭션을 기다리는 동안 업무 쓰기는 서지 않는다. 관측 트랜잭션이
// 끝나면 실행기가 세 키를 다 쥔다.
func TestMigratorWaitsForObsWithoutHoldingBusinessWrites(t *testing.T) {
	ctx := context.Background()
	s := newPGStore(t, lockTimeout)
	addProjectRow(t, s, "p")
	ho := holdObsTx(t, s, "m-a", func(*ObsTx) error { return nil })
	type opened struct {
		m   *migrateSession
		err error
	}
	got := make(chan opened, 1)
	go func() { m, err := s.openMigrateSession(ctx); got <- opened{m, err} }()
	waitUntil(t, "실행기가 스키마 키에서 기다린다", func() bool {
		for _, l := range advisoryLocks(t, s, false) {
			if l.sub == 1 && l.key == schemaLockKey {
				return true
			}
		}
		return false
	})
	start := time.Now()
	if err := s.Tx(ctx, noop); err != nil {
		t.Fatalf("실행기가 관측을 기다리는 동안 업무 쓰기: %v", err)
	}
	if took := time.Since(start); took > lockTimeout/2 {
		t.Fatalf("실행기가 관측을 기다리는 동안 업무 쓰기가 %s 섰다", took)
	}
	ho.release()
	if err := recvErr(t, "관측 트랜잭션", ho.done); err != nil {
		t.Fatal(err)
	}
	var o opened
	select {
	case o = <-got:
	case <-time.After(10 * time.Second):
		t.Fatal("관측이 끝난 뒤에도 실행기가 잠금을 못 받았다")
	}
	if o.err != nil {
		t.Fatalf("실행기: %v", o.err)
	}
	defer o.m.release()
	if err := o.m.held(ctx); err != nil {
		t.Fatalf("실행기가 세 키를 다 쥐지 않았다: %v", err)
	}
}

// 자격 칸(machine.token_hash · revoked_at, account.disabled_at)을 바꾸는 저장 계층 함수는 모두 그 갱신 문장 **앞에서** lockCredRow 를
// 부른다 - 관측과 자격 행에서 한 줄로 서는 약속이 새 길에서 빠지지 않게. 토큰 교체는 token_hash 유일 색인 때문에 잠금 없이도 갱신이
// FOR UPDATE 세기를 받지만, 판정할 옛 값을 잠금 뒤에 읽는 순서까지 같은 규칙으로 잰다. 수는 소스에서 찾는다.
func TestCredentialWritesTakeTheCredRowLockFirst(t *testing.T) {
	credWrite := regexp.MustCompile(`(?s)UPDATE\s+(machine\s+SET\b.*\b(token_hash|revoked_at)\s*=|account\s+SET\b.*\bdisabled_at\s*=)`)
	files, err := filepath.Glob("*.go")
	if err != nil {
		t.Fatal(err)
	}
	fset := token.NewFileSet()
	writes := 0
	for _, name := range files {
		if strings.HasSuffix(name, "_test.go") {
			continue
		}
		f, err := parser.ParseFile(fset, name, nil, 0)
		if err != nil {
			t.Fatal(err)
		}
		for _, d := range f.Decls {
			fn, ok := d.(*ast.FuncDecl)
			if !ok || fn.Body == nil {
				continue
			}
			lock := token.NoPos
			ast.Inspect(fn.Body, func(n ast.Node) bool {
				if c, ok := n.(*ast.CallExpr); ok {
					if id, ok := c.Fun.(*ast.Ident); ok && id.Name == "lockCredRow" && lock == token.NoPos {
						lock = c.Pos()
					}
				}
				return true
			})
			ast.Inspect(fn.Body, func(n ast.Node) bool {
				lit, ok := n.(*ast.BasicLit)
				if !ok || lit.Kind != token.STRING {
					return true
				}
				v, err := strconv.Unquote(lit.Value)
				if err != nil || !credWrite.MatchString(v) {
					return true
				}
				writes++
				if lock == token.NoPos || lock > lit.Pos() {
					t.Errorf("%s %s: 자격 칸 갱신 앞에 lockCredRow 가 없다", fset.Position(lit.Pos()), fn.Name.Name)
				}
				return true
			})
		}
	}
	if writes < 4 {
		t.Fatalf("자격 칸 갱신 문장을 %d 개만 찾았다(토큰 교체 · 철회 · 계정 끄기/켜기 · 복구 - 4 이상)", writes)
	}
}
