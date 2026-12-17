package store

import (
	"context"
	"errors"
	"fmt"
	"log/slog"

	"github.com/kweiza/flightdeck/internal/store/pg"
)

// ActorLockReport 는 늦은 잠금(LockActorColumns) 한 번의 결과다.
type ActorLockReport struct {
	// Already 는 돌기 전에 이미 여섯 칸이 모두 NOT NULL 이었다는 것이다 - 아무것도 안 했다(역할도 안 바꿨다).
	Already bool
	// Locked 는 돈 뒤 여섯 칸이 모두 NOT NULL 이라는 것이다. Already 면 함께 참이다.
	Locked bool
	// Filled 는 귀속으로 채운 빈 칸의 수다(칸마다 센다 - Attribution.Unattributed). 잠그지 않았으면 0 이다.
	Filled int64
	// Mode 는 원장의 마지막 인증 단계 표지다(LastAuthMode 와 같은 읽기 - 표지가 없으면 빈 글, 못 읽었으면 "?"). Already 면 안 읽는다.
	Mode string
	// Owner 는 귀속할 소유자 계정이다(ownerAccount - 047 과 같은 규칙). 없으면 빈 글이다. Already 면 안 읽는다.
	Owner string
	// Dump 는 귀속 전에 뜬 덤프 경로다(판올림 전 덤프와 같은 길 - backupPG). 귀속할 빈 칸이 없었거나 잠그지 않았으면 빈 글이다.
	Dump string
}

// Raised 는 표지가 「올렸다」(transition 이 아님 - 047 · auth.JudgeLedgerMode 와 같은 읽기)인가다.
func (r ActorLockReport) Raised() bool { return r.Mode != "" && r.Mode != "transition" }

// LockActors 는 Postgres 원장 path 에서 판올림 밖의 늦은 잠금(lockActorColumns)을 돈다 - `fd migrate lock-actors` 의 본체다. 원장은 이전
// 실행기와 같이 연다(openMigrator - 판 재기 없이). 귀속 전 덤프는 판올림 전 덤프와 **같은 길**이다(run.backup = backupPG - 덤프 자리
// opt.BackupDir · 기한 opt.DumpTimeout, 스냅숏 · 봉인 · 덮지 않는 게시까지 같다). opt.Target · RequireEmpty 는 쓰지 않는다.
func LockActors(ctx context.Context, path string, opt MigrateOptions, log *slog.Logger) (ActorLockReport, error) {
	if log == nil {
		log = slog.Default()
	}
	s, run, err := openMigrator(path, opt, log)
	if err != nil {
		return ActorLockReport{}, err
	}
	defer s.Close()
	return s.lockActorColumns(ctx, run.backup)
}

// actorLockBackup 은 귀속 전 덤프다(판올림 전 덤프 run.backup 과 같은 꼴 - 실행기 세션 · 덤프를 뜨는 판).
type actorLockBackup func(ctx context.Context, sess *migrateSession, from int) (string, error)

// lockActorColumns 는 판올림 밖에서 증분 047 의 귀속 · 잠금(pg.ActorLock)을 한 번 더 돈다. 판 47 을 지난 **뒤에** FD_AUTH=accounts 로
// 옮긴 원장은 판올림이 다시 오지 않아 전환 단계 쓰기의 빈 행위자 칸이 귀속되지도 잠기지도 않는다 - 이 자리가 그 원장을 같은 규칙으로
// 닫는다. 이미 잠긴 원장에서는 아무것도 안 한다(멱등).
//
//   - 이미 잠겼는지를 **잠금 없이** 먼저 읽는다(actorColumnLocks - 여섯 칸 NOT NULL 은 내림 · 이 자리만 바꾼다). 잠겼으면 실행기 잠금
//     (자기 · 스키마 배타 · 전역 업무)을 잡지 않고 Already 로 끝낸다 - 재실행이 업무 쓰기 · 관측 적재를 세우지 않는다.
//   - 아니면 이전 실행기와 같은 자리에서 돈다: 실행기 세션(openMigrateSession)을 쥐고, 그 위 트랜잭션(sessionTx)마다 판 · 잠금 · 빈 칸 ·
//     표지 · 소유자를 그 스냅숏으로 다시 잰다. 증분 047 이 도는 자리와 같아 다른 실행기 · 관측 적재 · 업무 쓰기와 같은 순서로 줄을 서고, 업무
//     쓰기의 원장 칸 관문(cellgate.go)을 안 탄다.
//   - 판은 이 바이너리의 판(SchemaVersion)과 같아야 한다 - 낮으면 그 판의 서버가 칸이 비는 쓰기를 하고(먼저 fd migrate), 높으면 이 바이너리의
//     귀속 SQL 이 그 판의 규칙이 아닐 수 있다(거절).
//   - 재기(첫 트랜잭션)에서 귀속할 빈 칸이 있고 그 SQL 이 귀속할 원장(표지 「올렸다」 · 소유자 있음)이면 **귀속 전에** 덤프를 뜬다(backup -
//     판올림 전 덤프와 같은 길). 빈 칸이 없으면 덤프 없이 잠그기만 한다. 덤프가 실패하면 아무것도 안 바꾸고 선다.
//   - 잠그기(둘째 트랜잭션)는 증분과 같은 자리(stepBody)처럼 이름 찾기를 원장 스키마에 묶고 소유 역할로 바꿔 탄 뒤 pg.ActorLock 을 그대로
//     돈다. 판정(표지가 「올렸다」인가 · 소유자가 있는가)은 그 SQL 안에 있다. 다만 덤프 없이 빈 칸을 채우는 일은 없다: 이 트랜잭션에서 다시
//     잰 빈 칸이 있는데 덤프를 안 떴으면(첫 판정과 SQL 의 판정이 갈렸다) 커밋하지 않는다. 커밋 직전에 실행기 잠금을 다시 잰다(stepBody 와 같다).
//
// ★ 판 행은 적지 않는다 - 이 자리는 증분이 아니라 그 증분의 판정을 지금 표지로 다시 재는 것이다.
func (s *Store) lockActorColumns(ctx context.Context, backup actorLockBackup) (ActorLockReport, error) {
	if !s.Postgres() {
		return ActorLockReport{}, errors.New("행위자 칸 잠금은 Postgres 원장에서만 돈다")
	}
	if n, err := actorColumnLocks(ctx, s.db); err != nil {
		return ActorLockReport{}, err
	} else if n == len(actorColumns) {
		return ActorLockReport{Already: true, Locked: true}, nil
	}
	sess, err := s.openMigrateSession(ctx)
	if err != nil {
		return ActorLockReport{}, err
	}
	defer sess.release()
	var rep ActorLockReport
	var from int
	var pending int64
	err = s.sessionTx(ctx, sess, "행위자 칸 잠금 재기", func(ctx context.Context, tx *txConn) error {
		rep = ActorLockReport{}
		if from, err = actorLockReady(ctx, tx); err != nil {
			return err
		}
		n, err := actorColumnLocks(ctx, tx)
		if err != nil {
			return err
		}
		if n == len(actorColumns) {
			rep.Already, rep.Locked = true, true
			return nil
		}
		before, err := readAttribution(ctx, tx)
		if err != nil {
			return err
		}
		pending = before.Unattributed()
		if rep.Mode, err = lastAuthMode(ctx, tx); err != nil {
			return err
		}
		rep.Owner, err = ownerAccount(ctx, tx)
		return err
	})
	if err != nil || rep.Already {
		return rep, err
	}
	if pending > 0 && rep.Raised() && rep.Owner != "" {
		if rep.Dump, err = backup(ctx, sess, from); err != nil {
			return ActorLockReport{}, fmt.Errorf("귀속 전 덤프를 뜨지 못했다 - 아무것도 안 바꿨다: %w", err)
		}
	}
	err = s.sessionTx(ctx, sess, "행위자 칸 잠금", func(ctx context.Context, tx *txConn) error {
		rep.Locked, rep.Filled = false, 0
		if _, err := actorLockReady(ctx, tx); err != nil {
			return err
		}
		before, err := readAttribution(ctx, tx)
		if err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, tx.dialect().stepRole()); err != nil {
			return fmt.Errorf("소유 역할로 바꾸지 못했다(소유 역할 %s 에 드는 접속 - migrate 서비스의 초사용자 - 으로 돌려라): %w", pg.OwnerRole, err)
		}
		if _, err := tx.ExecContext(ctx, pg.ActorLock); err != nil {
			return fmt.Errorf("행위자 칸 귀속 · 잠금 실패: %w", err)
		}
		n, err := actorColumnLocks(ctx, tx)
		if err != nil {
			return err
		}
		if rep.Locked = n == len(actorColumns); rep.Locked {
			rep.Filled = before.Unattributed()
		}
		if rep.Filled > 0 && rep.Dump == "" {
			return fmt.Errorf("귀속할 빈 칸 %d 개를 덤프 없이 채우려 했다(재기의 판정과 귀속 SQL 의 판정이 갈렸다) - 되감는다", rep.Filled)
		}
		return sess.held(ctx)
	})
	if err != nil {
		return ActorLockReport{}, err
	}
	return rep, nil
}

// actorLockReady 는 늦은 잠금 트랜잭션의 첫 단계다: 이름 찾기를 원장 스키마에 묶고, 원장의 판이 이 바이너리의 판인가를 잰다. 판을 낸다.
func actorLockReady(ctx context.Context, tx *txConn) (int, error) {
	if _, err := tx.ExecContext(ctx, tx.dialect().ledgerPin()); err != nil {
		return 0, fmt.Errorf("이름 찾기를 원장 스키마에 묶지 못했다: %w", err)
	}
	_, v, _, err := readMigrationState(ctx, tx)
	if err != nil {
		return 0, err
	}
	switch {
	case v < pg.ActorLockVersion:
		return v, fmt.Errorf("원장이 %d판이다 - 행위자 칸 잠금은 %d판 이상에서만 돈다(먼저 fd migrate 로 판을 올려라)", v, pg.ActorLockVersion)
	case v != SchemaVersion:
		return v, fmt.Errorf("원장이 %d판인데 이 바이너리는 %d판이다 - 판이 같은 바이너리로 돌려라(낮으면 먼저 fd migrate 로 올린다)", v, SchemaVersion)
	}
	return v, nil
}
