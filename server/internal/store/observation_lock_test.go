package store

import (
	"context"
	"errors"
	"fmt"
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
			if finished, err := finishedOr(t, "적재가 자격 행에서 선다", done, lockWaiter(t, s)); finished {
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
		if finished, err := finishedOr(t, "발급이 자격 행에서 선다", done, lockWaiter(t, s)); finished {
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

// 관측 트랜잭션이 먼저 자격 행을 잡았으면 실제 자격 변경 다섯(토큰 교체 · 철회 · 계정 끄기 · 관리자 복구의 다시 켜기 · 암호 재설정의 기기
// 철회)은 그 커밋을 기다린다 - 적재는 그대로 서고 변경은 그 뒤에 선다. beat 의 last_seen 갱신(TouchMachine)은 기다리지 않는다.
func TestCredentialChangesWaitForAnOpenObsTx(t *testing.T) {
	ctx := context.Background()
	var resetToken string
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
		// 재설정은 기기 행을 잡지 않고 계정 행 하나를 잡는다(관측이 계정 행 → 기기 행 순이라 그것으로 한 줄로 선다). 기기 행의 철회 UPDATE 는
		// FOR KEY SHARE 와 안 부딪히므로, 계정 행 잠금을 빼면 관측이 쥔 동안 끝난다.
		{"암호 재설정", func(t *testing.T, s *Store) {
			g, err := s.IssueResetLink(ctx, "a", AccountActor("adm"), At(obsT0))
			if err != nil {
				t.Fatal(err)
			}
			resetToken = g.Token
		}, func(s *Store) error {
			_, err := s.ConsumeReset(ctx, resetToken, "new-hash", "", At(obsT0))
			return err
		}, `SELECT count(*) FROM machine WHERE id = 'm-a' AND revoked_at IS NOT NULL`},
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
			if finished, err := finishedOr(t, "자격 변경이 관측 뒤에 선다", done, lockWaiter(t, s)); finished {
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
	if finished, err := finishedOr(t, "철회가 적재 뒤에 선다", done, lockWaiter(t, s)); finished {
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
//
// 갱신 문장이 잠금 없는 도우미(revokeMachineRow 처럼 여러 길이 같이 쓰는 한 자리)에 있으면, 그 도우미를 부르는 **모든** 자리가 그 호출
// 앞에서 lockCredRow 를 불러야 한다(한 겹만 따라간다 - 도우미를 부르는 도우미는 그 자체가 거절이다). 부르는 자리가 없는 도우미도 거절이다.
func TestCredentialWritesTakeTheCredRowLockFirst(t *testing.T) {
	credWrite := regexp.MustCompile(`(?s)UPDATE\s+(machine\s+SET\b.*\b(token_hash|revoked_at)\s*=|account\s+SET\b.*\bdisabled_at\s*=)`)
	files, err := filepath.Glob("*.go")
	if err != nil {
		t.Fatal(err)
	}
	fset := token.NewFileSet()
	firstCall := func(body ast.Node, name string, after token.Pos) []token.Pos {
		var out []token.Pos
		ast.Inspect(body, func(n ast.Node) bool {
			if c, ok := n.(*ast.CallExpr); ok {
				if id, ok := c.Fun.(*ast.Ident); ok && id.Name == name && c.Pos() > after {
					out = append(out, c.Pos())
				}
			}
			return true
		})
		return out
	}
	type fnInfo struct {
		decl *ast.FuncDecl
		lock token.Pos
	}
	var fns []fnInfo
	writes := 0
	helpers := map[string]string{} // 잠금 없이 자격 칸을 바꾸는 도우미 → 그 갱신 자리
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
			if locks := firstCall(fn.Body, "lockCredRow", token.NoPos); len(locks) > 0 {
				lock = locks[0]
			}
			fns = append(fns, fnInfo{fn, lock})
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
				switch {
				case lock == token.NoPos && fn.Recv == nil:
					helpers[fn.Name.Name] = fset.Position(lit.Pos()).String()
				case lock == token.NoPos || lock > lit.Pos():
					t.Errorf("%s %s: 자격 칸 갱신 앞에 lockCredRow 가 없다", fset.Position(lit.Pos()), fn.Name.Name)
				}
				return true
			})
		}
	}
	for helper, at := range helpers {
		callers := 0
		for _, f := range fns {
			for _, call := range firstCall(f.decl.Body, helper, token.NoPos) {
				callers++
				if _, isHelper := helpers[f.decl.Name.Name]; isHelper || f.lock == token.NoPos || f.lock > call {
					t.Errorf("%s %s: 잠금 없이 자격 칸을 바꾸는 %s(%s)를 lockCredRow 앞에서 부른다", fset.Position(call), f.decl.Name.Name,
						helper, at)
				}
			}
		}
		if callers == 0 {
			t.Errorf("%s %s: 자격 칸 갱신 앞에 lockCredRow 가 없고 부르는 자리도 없다", at, helper)
		}
	}
	if writes < 4 {
		t.Fatalf("자격 칸 갱신 문장을 %d 개만 찾았다(토큰 교체 · 철회 · 계정 끄기/켜기 · 복구 - 4 이상)", writes)
	}
}

// obsTxForbidden 는 관측 트랜잭션 안에서 부르면 안 되는 이름이다 - 다른 트랜잭션을 여는 것(Tx · ReadTx · ObsTx · txRun · runTx · begin)과
// 이벤트를 따로 넣는 LogEvent. 관측 트랜잭션이 연결 하나를 쥔 채 그것을 부르면 Go 안에서 두 연결이 서로를 기다리는 고리가 생기고(DB 는
// 그 고리를 모른다), lock_timeout 으로만 풀린다.
var obsTxForbidden = map[string]bool{"Tx": true, "ReadTx": true, "ObsTx": true, "txRun": true, "runTx": true, "begin": true, "LogEvent": true}

// obsTxClosureViolations 는 files 에서 ObsTx(…, func(o *ObsTx) error {…}) 클로저마다, 그 몸과 거기서 닿는 ObsTx 메서드 · store 의
// 패키지 함수(이름으로 따라간다)에서 obsTxForbidden 을 부르는 자리를 찾는다. 찾은 클로저 수도 낸다.
func obsTxClosureViolations(fset *token.FileSet, files map[string]*ast.File) (int, []string) {
	methods, funcs := map[string]*ast.FuncDecl{}, map[string]*ast.FuncDecl{}
	for name, f := range files {
		if !strings.HasPrefix(name, "internal/store/") || strings.Contains(strings.TrimPrefix(name, "internal/store/"), "/") {
			continue
		}
		for _, d := range f.Decls {
			fn, ok := d.(*ast.FuncDecl)
			if !ok || fn.Body == nil {
				continue
			}
			if fn.Recv == nil {
				funcs[fn.Name.Name] = fn
				continue
			}
			if st, ok := fn.Recv.List[0].Type.(*ast.StarExpr); ok {
				if id, ok := st.X.(*ast.Ident); ok && id.Name == "ObsTx" {
					methods[fn.Name.Name] = fn
				}
			}
		}
	}
	var bad []string
	closures := 0
	for _, f := range files {
		ast.Inspect(f, func(n ast.Node) bool {
			call, ok := n.(*ast.CallExpr)
			if !ok || len(call.Args) == 0 {
				return true
			}
			if sel, ok := call.Fun.(*ast.SelectorExpr); !ok || sel.Sel.Name != "ObsTx" {
				return true
			}
			lit, ok := call.Args[len(call.Args)-1].(*ast.FuncLit)
			if !ok {
				return true
			}
			closures++
			seen := map[ast.Node]bool{}
			var walk func(body ast.Node, where string)
			walk = func(body ast.Node, where string) {
				if seen[body] {
					return
				}
				seen[body] = true
				ast.Inspect(body, func(n ast.Node) bool {
					c, ok := n.(*ast.CallExpr)
					if !ok {
						return true
					}
					switch fn := c.Fun.(type) {
					case *ast.SelectorExpr:
						if obsTxForbidden[fn.Sel.Name] {
							bad = append(bad, fmt.Sprintf("%s: %s 안에서 %s", fset.Position(c.Pos()), where, fn.Sel.Name))
						}
						if m, ok := methods[fn.Sel.Name]; ok {
							walk(m.Body, "ObsTx."+fn.Sel.Name)
						}
					case *ast.Ident:
						if obsTxForbidden[fn.Name] {
							bad = append(bad, fmt.Sprintf("%s: %s 안에서 %s", fset.Position(c.Pos()), where, fn.Name))
						}
						if d, ok := funcs[fn.Name]; ok {
							walk(d.Body, fn.Name)
						}
					}
					return true
				})
			}
			walk(lit.Body, "관측 트랜잭션 클로저")
			return true
		})
	}
	return closures, bad
}

// 관측 트랜잭션(ObsTx)의 클로저와 거기서 닿는 ObsTx 메서드 · store 함수는 다른 트랜잭션을 열거나 LogEvent 를 부르지 않는다. 시험 아닌
// 소스 전부에서 클로저를 찾고(수는 소스에서), 탐지가 살아 있는지 일부러 어긴 조각으로 먼저 잰다.
func TestObsTxClosuresOpenNoOtherTransaction(t *testing.T) {
	probe := token.NewFileSet()
	pf, err := parser.ParseFile(probe, "probe.go", `package store
func (s *Store) probe() { _ = s.ObsTx(nil, "d", "p", func(o *ObsTx) error { o.helper(); return nil }) }
func (o *ObsTx) helper() { record(o) }
func record(o *ObsTx) { o.s.LogEvent("x", "", "", nil) }`, 0)
	if err != nil {
		t.Fatal(err)
	}
	if n, bad := obsTxClosureViolations(probe, map[string]*ast.File{"internal/store/probe.go": pf}); n != 1 || len(bad) != 1 {
		t.Fatalf("탐지가 죽었다: 클로저 %d · 걸림 %v", n, bad)
	}
	fset, files := parseServerSource(t)
	n, bad := obsTxClosureViolations(fset, files)
	if n < 2 {
		t.Fatalf("관측 트랜잭션 클로저를 %d 개만 찾았다(적재 · want - 2 이상)", n)
	}
	for _, b := range bad {
		t.Error(b)
	}
}

// credKeys 는 FK 가 쓸 수 있는 유일 색인 칸이다 - 이 칸을 바꾸는 갱신은 그 행을 FOR UPDATE 세기로 잡는다(아니면 FOR NO KEY UPDATE).
var credKeys = map[string]*regexp.Regexp{
	"project": regexp.MustCompile(`(?i)\bid\s*=`),
	"account": regexp.MustCompile(`(?i)\b(id|login)\s*=`),
	"machine": regexp.MustCompile(`(?i)\b(id|token_hash)\s*=`),
}

var (
	credForUpdate = regexp.MustCompile(`(?is)\bFROM\s+(project|account|machine)\b[^;]*\bFOR\s+UPDATE\b`)
	credDelete    = regexp.MustCompile(`(?i)\bDELETE\s+FROM\s+(project|account|machine)\b`)
	credUpdate    = regexp.MustCompile(`(?is)\bUPDATE\s+(project|account|machine)\s+SET\b(.*)`)
	credUpsert    = regexp.MustCompile(`(?is)\bINSERT\s+INTO\s+(project|account|machine)\b.*\bDO\s+UPDATE\s+SET\b(.*)`)
	sqlWhere      = regexp.MustCompile(`(?i)\bWHERE\b`)
)

// credLockOf 는 문장 글 하나가 프로젝트 · 계정 · 기기 행을 FOR KEY SHARE 와 부딪히는 세기로 잡는 표다(없으면 빈 글): 명시적 FOR UPDATE,
// 지우기, SET 절(WHERE 앞)이 키 칸을 바꾸는 갱신 · 덮어쓰기.
func credLockOf(q string) string {
	if m := credForUpdate.FindStringSubmatch(q); m != nil {
		return strings.ToLower(m[1])
	}
	if m := credDelete.FindStringSubmatch(q); m != nil {
		return strings.ToLower(m[1])
	}
	for _, re := range []*regexp.Regexp{credUpdate, credUpsert} {
		if m := re.FindStringSubmatch(q); m != nil {
			tb := strings.ToLower(m[1])
			set := sqlWhere.Split(m[2], 2)[0]
			if credKeys[tb].MatchString(set) {
				return tb
			}
		}
	}
	return ""
}

// txHandleTypes 는 트랜잭션 핸들의 타입 이름이다 - 이것을 받는(받는 쪽 · 매개) store 함수만 트랜잭션 안의 일로 따라간다.
var txHandleTypes = map[string]bool{"Tx": true, "txConn": true, "dbtx": true, "Reader": true}

func takesTxHandle(fn *ast.FuncDecl) bool {
	var fields []*ast.Field
	if fn.Recv != nil {
		fields = append(fields, fn.Recv.List...)
	}
	fields = append(fields, fn.Type.Params.List...)
	for _, f := range fields {
		t := f.Type
		if st, ok := t.(*ast.StarExpr); ok {
			t = st.X
		}
		if sel, ok := t.(*ast.SelectorExpr); ok {
			t = sel.Sel
		}
		if id, ok := t.(*ast.Ident); ok && txHandleTypes[id.Name] {
			return true
		}
	}
	return false
}

// txOpeners 는 새 트랜잭션을 여는 이름이다 - 그 인자 클로저는 따로 센다(다른 트랜잭션).
var txOpeners = map[string]bool{"Tx": true, "txRun": true, "ReadTx": true, "ObsTx": true, "runTx": true}

// credRowLocks 는 files 의 업무 쓰기 트랜잭션(Tx · txRun 에 넘긴 클로저)마다, 그 몸과 거기서 이름으로 닿는 store 의 트랜잭션 핸들 함수
// (다른 트랜잭션을 여는 호출의 인자는 빼고)가 프로젝트 · 계정 · 기기 행 가운데 어느 것을 FOR UPDATE 세기로 잡는지 모은다. 결과는 클로저 자리
// → 표 → 그 잠금에 닿은 길이다.
func credRowLocks(fset *token.FileSet, files map[string]*ast.File) map[string]map[string]string {
	decls := map[string][]*ast.FuncDecl{}
	for name, f := range files {
		if !strings.HasPrefix(name, "internal/store/") || strings.Contains(strings.TrimPrefix(name, "internal/store/"), "/") {
			continue
		}
		for _, d := range f.Decls {
			if fn, ok := d.(*ast.FuncDecl); ok && fn.Body != nil && takesTxHandle(fn) {
				decls[fn.Name.Name] = append(decls[fn.Name.Name], fn)
			}
		}
	}
	out := map[string]map[string]string{}
	for _, f := range files {
		ast.Inspect(f, func(n ast.Node) bool {
			call, ok := n.(*ast.CallExpr)
			if !ok {
				return true
			}
			sel, ok := call.Fun.(*ast.SelectorExpr)
			if !ok || (sel.Sel.Name != "Tx" && sel.Sel.Name != "txRun") || len(call.Args) == 0 {
				return true
			}
			lit, ok := call.Args[len(call.Args)-1].(*ast.FuncLit)
			if !ok {
				return true
			}
			tables := map[string]string{}
			seen := map[*ast.FuncDecl]bool{}
			var walk func(body ast.Node, via string)
			walk = func(body ast.Node, via string) {
				mark := func(tb string) {
					if _, ok := tables[tb]; !ok && tb != "" {
						tables[tb] = via
					}
				}
				ast.Inspect(body, func(n ast.Node) bool {
					switch x := n.(type) {
					case *ast.BasicLit:
						if x.Kind == token.STRING {
							if v, err := strconv.Unquote(x.Value); err == nil {
								mark(credLockOf(v))
							}
						}
					case *ast.CallExpr:
						var name string
						switch fn := x.Fun.(type) {
						case *ast.SelectorExpr:
							name = fn.Sel.Name
						case *ast.Ident:
							name = fn.Name
						}
						if txOpeners[name] {
							return false // 다른 트랜잭션이다
						}
						for _, a := range x.Args {
							if id, ok := a.(*ast.Ident); ok {
								switch {
								case name == "lockCredRow" && id.Name == "credAccount":
									mark("account")
								case name == "lockCredRow" && id.Name == "credMachine":
									mark("machine")
								case name == "lockProjectRow" && id.Name == "projectRowRemove":
									mark("project")
								}
							}
						}
						for _, d := range decls[name] {
							if !seen[d] {
								seen[d] = true
								walk(d.Body, via+" → "+name)
							}
						}
					}
					return true
				})
			}
			walk(lit.Body, "클로저")
			if len(tables) > 0 {
				out[fset.Position(lit.Pos()).String()] = tables
			}
			return true
		})
	}
	return out
}

// 교착이 없는 근거(설계 「자격 잠금」)의 전제를 소스로 잰다: 업무 쓰기 트랜잭션은 프로젝트 · 계정 · 기기 행 가운데 **하나만** FOR UPDATE
// 세기로 잡는다. 관측 트랜잭션은 그 셋을 이 순서로 FOR KEY SHARE 로 잡으므로, 업무 쓰기가 둘을 잡으면 고리가 설 수 있다. 업무 쓰기 클로저를
// 소스에서 찾고(이름으로 닿는 함수까지), 탐지가 살아 있는지 일부러 어긴 조각으로 먼저 잰다.
func TestBusinessWritesLockOneCredentialRow(t *testing.T) {
	probe := token.NewFileSet()
	pf, err := parser.ParseFile(probe, "probe.go", `package store
func (s *Store) probe() error { return s.Tx(nil, func(t *Tx) error { _ = lockCredRow(t, credMachine, "m"); return both(t) }) }
func both(t *Tx) error { _, err := t.tx.ExecContext(t.ctx, "UPDATE account SET login = ? WHERE id = ?", "l", "a"); return err }`, 0)
	if err != nil {
		t.Fatal(err)
	}
	if got := credRowLocks(probe, map[string]*ast.File{"internal/store/probe.go": pf}); len(got) != 1 {
		t.Fatalf("탐지가 죽었다: %v", got)
	} else {
		for _, tb := range got {
			if tb["account"] == "" || tb["machine"] == "" {
				t.Fatalf("탐지가 죽었다: %v", got)
			}
		}
	}
	fset, files := parseServerSource(t)
	got := credRowLocks(fset, files)
	kinds := map[string]bool{}
	for at, tb := range got {
		for k := range tb {
			kinds[k] = true
		}
		if len(tb) > 1 {
			t.Errorf("%s: 업무 쓰기가 자격 · 프로젝트 행 %v 를 FOR UPDATE 세기로 함께 잡는다 - 관측 트랜잭션과 고리가 설 수 있다", at, tb)
		}
	}
	for at, tb := range got {
		t.Logf("%s: %v", at, tb)
	}
	if len(got) < 5 || len(kinds) != 3 {
		t.Fatalf("그 행을 잡는 업무 쓰기를 %d 곳(표 %v)만 찾았다 - 토큰 교체 · 철회 · 계정 끄기/켜기 · 복구 · 지우기, 세 표 모두여야 한다", len(got), kinds)
	}
}
