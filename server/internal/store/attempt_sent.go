package store

import (
	"context"
	"fmt"

	"github.com/kweiza/flightdeck/internal/judge"
	"github.com/kweiza/flightdeck/internal/model"
)

// 서버 보드의 보낸 쪽 집계 재료 - 보는 계정이 사람으로 보낸(actor = 그 계정 · actor_session 없음) 원장 발송 알림의 열린 대상과 그 시도다.
// 어느 기기 · 세션이 받았는지는 싣지 않는다(판정이 상태만 낸다). 작업자 세션이 낸 알림(닫을 차례 등)은 actor_session 이 있어 빠진다.

// SentTargetsMax 는 보낸 쪽 집계가 읽는 열린 대상의 상한이다(최근 것부터). 넘으면 SentTargets.Clipped 다.
const SentTargetsMax = 500

// SentTarget 은 열린 대상 하나의 전달 재료다: 카드(대상 좌표 - 옮긴 카드는 새 좌표), 대상(judge.PlanTarget), 그 쌍의 시도 전부(회차 · id 오름).
type SentTarget struct {
	Item     string
	Target   judge.PlanTarget
	Attempts []AttemptRow
}

// SentTargets 는 보낸 쪽 집계 한 읽기다. Clipped 면 상한에서 잘랐다(오래된 대상이 빠졌다).
type SentTargets struct {
	Targets []SentTarget
	Clipped bool
}

// SentTargetsIn 은 프로젝트 project 카드에 계정 actor 가 사람으로 보낸 원장 발송 알림의 열린 대상을 최근 것부터 SentTargetsMax 개까지 읽는다.
func SentTargetsIn(ctx context.Context, r Reader, project, actor string) (SentTargets, error) {
	out := SentTargets{Targets: []SentTarget{}}
	if actor == "" {
		return out, nil
	}
	type pair struct {
		n int64
		a string
	}
	at := map[pair]int{} // 쌍 → out.Targets 의 자리
	seen := map[int64]bool{}
	var ids []int64
	err := eachRow(ctx, r, `SELECT t.notification_id, t.account_id, t.item_id, n.created_at
		FROM notification_target t JOIN notification n ON n.id = t.notification_id
		WHERE t.project = ? AND n.actor = ? AND n.actor_session IS NULL AND n.ring_by = ? AND t.acked_at IS NULL AND t.handled_at IS NULL
		ORDER BY t.notification_id DESC, t.account_id LIMIT ?`, []any{project, actor, model.RingLedger, SentTargetsMax + 1},
		"보낸 알림 대상", func(rs *rowSet) error {
			var k pair
			var item, created string
			if err := rs.Scan(&k.n, &k.a, &item, &created); err != nil {
				return err
			}
			c, err := parseTime(created)
			if err != nil {
				return err
			}
			if len(out.Targets) == SentTargetsMax {
				out.Clipped = true
				return nil
			}
			if !seen[k.n] { // 알림 번호는 시도 읽기의 IN 목록에 한 번만
				seen[k.n] = true
				ids = append(ids, k.n)
			}
			at[k] = len(out.Targets)
			out.Targets = append(out.Targets, SentTarget{Item: item, Target: judge.PlanTarget{CreatedAt: c}, Attempts: []AttemptRow{}})
			return nil
		})
	if err != nil || len(ids) == 0 {
		return out, err
	}
	in, args := inList(ids)
	err = eachRow(ctx, r, `SELECT `+attemptCols+` FROM notification_attempt a WHERE a.notification_id IN `+in+`
		ORDER BY a.notification_id, a.account_id, a.round, a.id`, args, "보낸 알림 시도", func(rs *rowSet) error {
		a, err := scanAttempt(rs)
		if err != nil {
			return err
		}
		if i, ok := at[pair{n: a.Notification, a: a.Account}]; ok {
			out.Targets[i].Attempts = append(out.Targets[i].Attempts, a)
		}
		return nil
	})
	if err != nil {
		return SentTargets{}, fmt.Errorf("보낸 알림 집계: %w", err)
	}
	return out, nil
}
