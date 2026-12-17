package store

import (
	"context"
	"errors"
	"fmt"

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
}

// Raised 는 표지가 「올렸다」(transition 이 아님 - 047 · auth.JudgeLedgerMode 와 같은 읽기)인가다.
func (r ActorLockReport) Raised() bool { return r.Mode != "" && r.Mode != "transition" }

// LockActorColumns 는 판올림 밖에서 증분 047 의 귀속 · 잠금(pg.ActorLock)을 한 번 더 돈다. 판 47 을 지난 **뒤에** FD_AUTH=accounts 로
// 옮긴 원장은 판올림이 다시 오지 않아 전환 단계 쓰기의 빈 행위자 칸이 귀속되지도 잠기지도 않는다 - 이 자리가 그 원장을 같은 규칙으로
// 닫는다. 이미 잠긴 원장에서는 아무것도 안 한다(멱등).
//
//   - 이전 실행기와 같은 자리에서 돈다: 실행기 세션(openMigrateSession - 자기 · 스키마 · 전역 잠금)을 쥐고 그 위 트랜잭션 하나
//     (sessionTx)다. 증분 047 이 도는 자리와 같아 다른 실행기 · 관측 적재 · 업무 쓰기와 같은 순서로 줄을 서고, 업무 쓰기의 원장 칸
//     관문(cellgate.go - 유지 보수 길은 안 지난다)을 안 탄다. 판 · 잠금 · 빈 칸 · 표지 · 소유자를 모두 그 트랜잭션의 스냅숏으로 잰다.
//   - 판이 pg.ActorLockVersion 아래면 아무것도 안 하고 거절한다 - 그 판의 서버는 칸이 비는 쓰기를 한다.
//   - 여섯 칸이 모두 NOT NULL 이면 Already 로 끝낸다. 역할을 바꾸기 **전에** 잰다 - 소유 역할에 들지 못한 접속(서버 계정)도 잠긴 원장에서는
//     실패하지 않고 「이미 잠겼다」를 받는다.
//   - 아니면 증분과 같은 자리(stepBody)처럼 이름 찾기를 원장 스키마에 묶고 소유 역할로 바꿔 탄 뒤 pg.ActorLock 을 그대로 돈다. 판정
//     (표지가 「올렸다」인가 · 소유자가 있는가)은 그 SQL 안에 있다 - 여기서 다시 판정하지 않고, 돈 뒤의 잠금만 다시 재어 Locked 를 낸다.
//     잠그지 않았으면 그 SQL 이 아무것도 안 바꾼 것이다(블록이 바꾸기 전에 돌아온다). Mode · Owner 는 사람에게 사유를 말하는 데만 쓴다.
//
// ★ 판 행은 적지 않는다 - 판은 이미 47 이상이고, 이 자리는 증분이 아니라 그 증분의 판정을 지금 표지로 다시 재는 것이다.
func (s *Store) LockActorColumns(ctx context.Context) (ActorLockReport, error) {
	var rep ActorLockReport
	sess, err := s.openMigrateSession(ctx)
	if err != nil {
		return ActorLockReport{}, err
	}
	defer sess.release()
	err = s.sessionTx(ctx, sess, "행위자 칸 잠금", func(ctx context.Context, tx *txConn) error {
		rep = ActorLockReport{}
		eng := tx.dialect()
		if eng != enginePG {
			return errors.New("행위자 칸 잠금은 Postgres 원장에서만 돈다")
		}
		if _, err := tx.ExecContext(ctx, eng.ledgerPin()); err != nil {
			return fmt.Errorf("이름 찾기를 원장 스키마에 묶지 못했다: %w", err)
		}
		_, v, _, err := readMigrationState(ctx, tx)
		if err != nil {
			return err
		}
		if v < pg.ActorLockVersion {
			return fmt.Errorf("원장이 %d판이다 - 행위자 칸 잠금은 %d판 이상에서만 돈다(먼저 fd migrate 로 판을 올려라)", v, pg.ActorLockVersion)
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
		if rep.Mode, err = lastAuthMode(ctx, tx); err != nil {
			return err
		}
		if rep.Owner, err = ownerAccount(ctx, tx); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, eng.stepRole()); err != nil {
			return fmt.Errorf("소유 역할로 바꾸지 못했다(소유 역할 %s 에 드는 접속 - migrate 서비스의 초사용자 - 으로 돌려라): %w", pg.OwnerRole, err)
		}
		if _, err := tx.ExecContext(ctx, pg.ActorLock); err != nil {
			return fmt.Errorf("행위자 칸 귀속 · 잠금 실패: %w", err)
		}
		if n, err = actorColumnLocks(ctx, tx); err != nil {
			return err
		}
		if rep.Locked = n == len(actorColumns); rep.Locked {
			rep.Filled = before.Unattributed()
		}
		return nil
	})
	if err != nil {
		return ActorLockReport{}, err
	}
	return rep, nil
}
