package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"

	"github.com/kweiza/flightdeck/internal/auth"
	"github.com/kweiza/flightdeck/internal/judge"
	"github.com/kweiza/flightdeck/internal/model"
)

// 알림 시도 원장(증분 031 의 notification_attempt). 시도는 (알림, 받는 계정) 하나를 세션 하나에 울리려는 것이고, 쓰는 자리는 둘이다:
//   - 계획 Tx(Tx.PlanAttempts): 새 시도 · 같은 id 재임대 · planned 끝내기(expired) · skipped. 무엇을 쓸지는 판정이 정하고 여기는 그대로 적는다.
//   - 시도 결과 보고 Tx(Tx.SettleAttempts): 점유 agent 의 delivered · unknown · failed. 판정은 judge.JudgeReport 하나다.
//
// 점유가 바뀔 때의 superseded 끝내기는 세션 목록 PUT(Tx.PutDeviceSessions)이 한다.
//
// ★ 시도 행의 지움은 대상 CASCADE 하나다(대상이 지워질 때). fd move 는 대상 좌표만 바꾸므로 시도 행은 그대로다.
// ★ 시각은 서버 시계 하나다(쓰기 재료의 At - 잠금 안에서 읽은 지금).

// PairKey 는 (알림, 받는 계정) 쌍이다 - 계획의 단위.
type PairKey struct {
	Notification int64
	Account      string
}

// AttemptRow 는 시도 행 하나다: 판정 재료(judge.PlanAttempt - 계획 · 전달 상태가 그대로 받는다)와 그 쌍 · 고른 때.
//   - Pinned: 시도 행에 대화의 cc 가 실제로 적혔다(물은 세션 제한 차례의 시도). 거짓이면 PlanAttempt.CC 는 그 세션 행의 **지금** cc 로 채운
//     조회 대체값이다(제한 없는 사다리의 시도 - 행이 /clear 로 rekey 되면 따라간다). 두 값을 가르는 자리는 넘기기의 옛 임대 끝내기
//     (expireReassigned)다 - 받을 대화에 남기는 미고정 임대를 그 대화에 박는다.
type AttemptRow struct {
	judge.PlanAttempt
	Notification int64
	Account      string
	ChosenAt     time.Time
	Pinned       bool
}

// PlanAttemptsOf 는 행들의 판정 재료다(judge.PlanNext · judge.Delivery 의 입력).
func PlanAttemptsOf(rows []AttemptRow) []judge.PlanAttempt {
	out := make([]judge.PlanAttempt, len(rows))
	for i, r := range rows {
		out[i] = r.PlanAttempt
	}
	return out
}

// attemptCols 는 시도 행의 칸이다(scanAttempt 의 차례 - 별칭 a). 고정된 대화의 cc 는 시도 행의 cc, 비었으면(제한 없는 사다리) 그 세션 행의
// 지금 cc 다(judge.PinnedElsewhere 의 재료 - 세션 행이 없으면 빈 글). 어느 쪽인지는 마지막 칸(Pinned)이 가른다.
const attemptCols = `a.id, a.notification_id, a.account_id, a.round, a.rung, a.session_id, a.machine_id,
	coalesce(a.cc_session_id, (SELECT cc_session_id FROM session WHERE id = a.session_id), ''), a.chosen_at, a.lease, a.holder_gen,
	a.leased_at, a.expires_at, coalesce(a.outcome, ''), coalesce(a.why, ''), coalesce(a.settled_at, ''), a.cc_session_id IS NOT NULL`

func scanAttempt(sc interface{ Scan(...any) error }) (AttemptRow, error) {
	var a AttemptRow
	var chosen, leased, expires, settled string
	if err := sc.Scan(&a.ID, &a.Notification, &a.Account, &a.Round, &a.Rung, &a.Session, &a.Machine, &a.CC, &chosen, &a.Lease, &a.HolderGen,
		&leased, &expires, &a.Outcome, &a.Why, &settled, &a.Pinned); err != nil {
		return a, err
	}
	var err error
	for _, f := range []struct {
		dst *time.Time
		src string
	}{{&a.ChosenAt, chosen}, {&a.LeasedAt, leased}, {&a.ExpiresAt, expires}, {&a.SettledAt, settled}} {
		if *f.dst, err = parseTime(f.src); err != nil {
			return a, err
		}
	}
	return a, nil
}

// PairMaterial 은 쌍 하나의 계획 재료다: 대상(judge.PlanTarget - 난 때 · 확인 · 처리됨)과 알림 칸, 그 쌍의 시도 전부(회차 · id 오름).
// 받는 세션 후보는 DeviceCandidatesIn 이 따로 읽는다.
type PairMaterial struct {
	Key          PairKey
	Target       judge.PlanTarget
	RingBy       string
	Project      string
	Item         string
	Kind         string
	ActorSession string
	// Turn 은 알림이 난 차례의 묶음이다(notification.turn - nil 은 묶음 없는 이 판 앞의 알림, judge.NotificationAsked).
	Turn     *int64
	Attempts []AttemptRow
}

// PairMaterialIn 은 읽는 면 r 에서 읽은 쌍 하나의 계획 재료다. 대상 행이 없으면 ErrNotFound(NFNotification)다.
func PairMaterialIn(ctx context.Context, r Reader, key PairKey) (PairMaterial, error) {
	m := PairMaterial{Key: key, Attempts: []AttemptRow{}}
	var created string
	var turn sql.NullInt64
	err := r.QueryRowContext(ctx, `SELECT t.acked_at IS NOT NULL, t.handled_at IS NOT NULL, n.created_at, n.ring_by, n.project, n.item_id,
		n.kind, coalesce(n.actor_session, ''), n.turn FROM notification_target t JOIN notification n ON n.id = t.notification_id
		WHERE t.notification_id = ? AND t.account_id = ?`, key.Notification, key.Account).Scan(&m.Target.Acked, &m.Target.Handled, &created,
		&m.RingBy, &m.Project, &m.Item, &m.Kind, &m.ActorSession, &turn)
	switch {
	case errors.Is(err, sql.ErrNoRows):
		return PairMaterial{}, notFound(NFNotification, "", fmt.Sprint(key.Notification))
	case err != nil:
		return PairMaterial{}, fmt.Errorf("계획 재료 조회 실패(알림 %d): %w", key.Notification, err)
	}
	if m.Target.CreatedAt, err = parseTime(created); err != nil {
		return PairMaterial{}, err
	}
	if turn.Valid {
		m.Turn = &turn.Int64
	}
	err = eachRow(ctx, r, `SELECT `+attemptCols+` FROM notification_attempt a WHERE a.notification_id = ? AND a.account_id = ?
		ORDER BY a.round, a.id`, []any{key.Notification, key.Account}, "쌍의 시도", func(rs *rowSet) error {
		a, err := scanAttempt(rs)
		m.Attempts = append(m.Attempts, a)
		return err
	})
	if err != nil {
		return PairMaterial{}, err
	}
	return m, nil
}

// PairScanMax 는 대기 쌍 훑기 한 쪽의 기본 크기다(계정 신호 · 주기 훑기가 이만큼씩 끝까지 읽는다).
const PairScanMax = 50

// PairScan 은 대기 쌍 한 쪽 읽기다. Account 가 비면 모든 계정, After 는 배타 경계((알림, 계정) 열쇠 차례), Limit 이 0 이면 PairScanMax.
type PairScan struct {
	Account string
	After   PairKey
	Limit   int
}

// PendingPairsIn 은 계획이 다시 볼 쌍을 (알림, 계정) 오름으로 한 쪽 읽는다: 원장 발송(ring_by ledger)이고 대상이 열려 있거나 planned 시도가
// 남은 쌍. 끝났는지(회차 · 창 · 소진)는 판정이 가르므로 여기서는 거르지 않는다(넓은 쪽). 한 쪽이 Limit 보다 짧으면 끝이다.
//
// ★ 대상이 닫혔어도 planned 시도가 남은 쌍을 함께 낸다 - 확인 · 처리됨은 계획 신호를 안 내므로, 재기동으로 때 더미를 잃은 뒤 그 planned 를
// closed 로 끝낼 자리가 훑기뿐이다. 열린 쌍의 planned 도 낸다 - 세션 목록 PUT · 기기 철회의 계정 신호가 그 planned 를 곧바로 끝내야 한다.
func PendingPairsIn(ctx context.Context, r Reader, q PairScan) ([]PairKey, error) {
	limit := q.Limit
	if limit <= 0 {
		limit = PairScanMax
	}
	where := `n.ring_by = ? AND (t.notification_id, t.account_id) > (?, ?) AND (t.acked_at IS NULL AND t.handled_at IS NULL OR
		EXISTS (SELECT 1 FROM notification_attempt a WHERE a.notification_id = t.notification_id AND a.account_id = t.account_id AND
			a.outcome IS NULL))`
	args := []any{model.RingLedger, q.After.Notification, q.After.Account}
	if q.Account != "" {
		where += ` AND t.account_id = ?`
		args = append(args, q.Account)
	}
	args = append(args, limit)
	out := []PairKey{}
	err := eachRow(ctx, r, `SELECT t.notification_id, t.account_id FROM notification_target t JOIN notification n ON n.id = t.notification_id
		WHERE `+where+` ORDER BY t.notification_id, t.account_id LIMIT ?`, args, "대기 쌍", func(rs *rowSet) error {
		var k PairKey
		if err := rs.Scan(&k.Notification, &k.Account); err != nil {
			return err
		}
		out = append(out, k)
		return nil
	})
	return out, err
}

// DeviceAttemptsQuery 는 기기 시도 목록 한 쪽 읽기다(GET /api/v1/devices/self/attempts). Machine · Account 는 지금 주체의 기기 · 계정,
// (Agent, Gen) 은 요청의 점유, After 는 배타 id 경계, Limit 은 1 ~ model.AttemptsPageMax, Now 는 서버 지금이다.
type DeviceAttemptsQuery struct {
	Machine, Account string
	Agent            string
	Gen              int64
	After            int64
	Limit            int
	Now              time.Time
}

// DeviceAttemptsIn 은 기기가 울릴 시도 한 쪽이다: 이 기기 · 이 계정 · planned · holder_gen = 지금 세대 · 기한 안 · 대상 열림 · 원장 발송,
// id 오름. (Agent, Gen) 이 기기의 지금 점유가 아니면 *judge.DeviceRefusal(agent_superseded)이다. age_s · expires_in_ms 는 서버 시계로 잰다.
// ★ 시도의 cc 는 계획이 고른 대화의 cc(notification_attempt.cc_session_id - 물은 세션 제한 차례)이고, 없으면 지금 세션 행의 cc 다. 고른 뒤
// 그 세션 행이 /clear 로 rekey 돼도 고른 대화의 cc 를 낸다 - 기기는 지금 등록의 cc 와 다르면 보내지 않고 cc_mismatch 로 끝낸다(다른 대화에
// 울리지 않는다).
func DeviceAttemptsIn(ctx context.Context, r Reader, q DeviceAttemptsQuery) (model.DeviceAttemptsPage, error) {
	page := model.DeviceAttemptsPage{Attempts: []model.DeviceAttempt{}}
	if q.Limit < 1 || q.Limit > model.AttemptsPageMax {
		return page, fmt.Errorf("시도 목록 한 쪽은 1 ~ %d 개다(받은 %d)", model.AttemptsPageMax, q.Limit)
	}
	row, err := DeviceReportIn(ctx, r, q.Machine)
	if err != nil {
		return page, err
	}
	if row == nil || row.Agent != q.Agent || row.Gen != q.Gen {
		return page, judge.SupersededRefusal()
	}
	now := atStamp(q.Now)
	err = eachRow(ctx, r, `SELECT a.id, a.holder_gen, a.lease, a.notification_id, n.created_at, a.round, a.rung, a.session_id,
		coalesce(a.cc_session_id, s.cc_session_id, ''), n.kind, n.project, n.item_id, a.expires_at
		FROM notification_attempt a JOIN notification_target t ON t.notification_id = a.notification_id AND t.account_id = a.account_id
		JOIN notification n ON n.id = a.notification_id LEFT JOIN session s ON s.id = a.session_id
		WHERE a.machine_id = ? AND a.account_id = ? AND a.outcome IS NULL AND a.holder_gen = ? AND a.expires_at > ? AND a.id > ?
			AND t.acked_at IS NULL AND t.handled_at IS NULL AND n.ring_by = ?
		ORDER BY a.id LIMIT ?`, []any{q.Machine, q.Account, row.Gen, fmtTime(now), q.After, model.RingLedger, q.Limit + 1},
		"기기 시도 목록", func(rs *rowSet) error {
			var d model.DeviceAttempt
			var expires string
			if err := rs.Scan(&d.ID, &d.Gen, &d.Lease, &d.Notification, &d.CreatedAt, &d.Round, &d.Rung, &d.Session, &d.CC, &d.Kind,
				&d.Project, &d.Item, &expires); err != nil {
				return err
			}
			created, err := parseTime(d.CreatedAt)
			if err != nil {
				return err
			}
			exp, err := parseTime(expires)
			if err != nil {
				return err
			}
			d.AgeS = max(int64(now.Sub(created)/time.Second), 0)
			d.ExpiresInMS = exp.Sub(now).Milliseconds()
			page.Attempts = append(page.Attempts, d)
			return nil
		})
	if err != nil {
		return model.DeviceAttemptsPage{Attempts: []model.DeviceAttempt{}}, err
	}
	if len(page.Attempts) > q.Limit {
		page.Attempts, page.More = page.Attempts[:q.Limit], true
	}
	return page, nil
}

// NotificationAttempts 는 알림 하나의 전달 재료다: 발송 표지와 받는 계정 몫의 시도 전부(회차 · id 오름).
type NotificationAttempts struct {
	RingBy   string
	Attempts []AttemptRow
}

// NotificationAttemptsIn 은 받는 계정 account 몫의 알림 ids 각각의 전달 재료다(알림 목록 항목의 전달 상태를 판정이 가른다). 그 계정의 대상이
// 아닌 id 는 빠진다.
func NotificationAttemptsIn(ctx context.Context, r Reader, account string, ids []int64) (map[int64]NotificationAttempts, error) {
	out := make(map[int64]NotificationAttempts, len(ids))
	if len(ids) == 0 {
		return out, nil
	}
	in, args := inList(ids)
	if err := eachRow(ctx, r, `SELECT n.id, n.ring_by FROM notification_target t JOIN notification n ON n.id = t.notification_id
		WHERE t.account_id = ? AND t.notification_id IN `+in, append([]any{account}, args...), "알림 발송 표지", func(rs *rowSet) error {
		var id int64
		var ring string
		if err := rs.Scan(&id, &ring); err != nil {
			return err
		}
		out[id] = NotificationAttempts{RingBy: ring, Attempts: []AttemptRow{}}
		return nil
	}); err != nil {
		return nil, err
	}
	err := eachRow(ctx, r, `SELECT `+attemptCols+` FROM notification_attempt a WHERE a.account_id = ? AND a.notification_id IN `+in+`
		ORDER BY a.notification_id, a.round, a.id`, append([]any{account}, args...), "알림 시도", func(rs *rowSet) error {
		a, err := scanAttempt(rs)
		if err != nil {
			return err
		}
		n := out[a.Notification]
		n.Attempts = append(n.Attempts, a)
		out[a.Notification] = n
		return nil
	})
	return out, err
}

// AttemptPlan 은 쌍 하나의 계획(judge.PlanNext 가 잠금 아래 다시 읽은 재료로 정한 것)을 원장에 적을 재료다. At 은 잠금 안의 지금이다.
type AttemptPlan struct {
	Key  PairKey
	Plan judge.Plan
	At   time.Time
}

// AttemptPlanned 는 계획 쓰기의 결과다: 이번에 planned 가 된 시도(재임대 · 새것)의 id 와 그 기기들(커밋 뒤 깨울 기기 - CommitSignal.WakePlan).
type AttemptPlanned struct {
	IDs      []int64
	Machines []string
}

// PlanAttempts 는 계획을 Expire → Relet → New → Skip 순서로 적는다(같은 id 가 Expire 와 Relet 에 함께 오면 끝낸 뒤 곧 다시 임대한다).
//   - Expire: planned → expired(Why). Relet: failed · expired → 같은 id 를 planned 로(lease + 1, 그 기기의 지금 세대, 새 기한, 끝값 비움).
//   - New: 새 planned(lease 1, 그 기기의 지금 세대). Skip: skipped(actor) 한 줄(임대 없이 곧 끝난 행 - 기한 = 고른 때).
//
// 행마다 지금 상태를 문장 조건으로 다시 걸고(이 쌍의 행 · 끝내기는 planned · 재임대는 failed · expired 와 그 기기) 바뀐 행이 하나가 아니면
// 오류다 - 잠금 아래 다시 읽은 재료와 원장이 어긋났다는 뜻이라 Tx 를 되감는다. 임대의 세대는 그 기기의 지금 점유에서 읽는다(점유가 없으면
// 오류). 커밋 뒤 planned 가 된 시도의 기기를 깨운다.
func (t *Tx) PlanAttempts(p AttemptPlan) (AttemptPlanned, error) {
	out := AttemptPlanned{IDs: []int64{}, Machines: []string{}}
	now := atStamp(p.At)
	stamp, expires := fmtTime(now), fmtTime(now.Add(model.AttemptLeaseSeconds*time.Second))
	key := []any{p.Key.Notification, p.Key.Account}
	gens := map[string]int64{} // 기기마다 지금 점유 세대(한 계획 안에서 한 번 읽는다)
	holderGen := func(machine string) (int64, error) {
		if g, ok := gens[machine]; ok {
			return g, nil
		}
		g, err := t.holderGen(machine)
		gens[machine] = g
		return g, err
	}
	for _, e := range p.Plan.Expire {
		if !judge.RingWhy(model.OutcomeExpired, e.Why) {
			return out, fmt.Errorf("시도 %d 를 끝낼 까닭 %q 이 expired 의 허용 목록 밖이다", e.ID, clip(e.Why, 32))
		}
		if err := t.execOne(fmt.Sprintf("시도 %d 끝내기", e.ID), `UPDATE notification_attempt SET outcome = ?, why = ?, settled_at = ?
			WHERE id = ? AND notification_id = ? AND account_id = ? AND outcome IS NULL`,
			append([]any{model.OutcomeExpired, e.Why, stamp, e.ID}, key...)...); err != nil {
			return out, err
		}
	}
	for _, c := range p.Plan.Relet {
		gen, err := holderGen(c.Machine)
		if err != nil {
			return out, err
		}
		// 칸 · 대화도 다시 적는다 - 세션이 칸을 옮긴 뒤(직접 열쇠를 잃음)의 재임대면 행의 칸이 그 회차에 실제로 고른 칸이어야 하고, 고른
		// 대화의 cc 는 이번에 고른 것이다(제한 없는 사다리면 NULL - 지금 세션 행의 cc).
		if err := t.execOne(fmt.Sprintf("시도 %d 다시 내기", c.ID), `UPDATE notification_attempt SET lease = lease + 1, holder_gen = ?,
			rung = ?, cc_session_id = ?, leased_at = ?, expires_at = ?, outcome = NULL, why = NULL, settled_at = NULL
			WHERE id = ? AND notification_id = ? AND account_id = ? AND machine_id = ? AND outcome IN ('failed', 'expired')`,
			append([]any{gen, c.Rung, nullStr(c.CC), stamp, expires, c.ID}, append(key, c.Machine)...)...); err != nil {
			return out, err
		}
		out.IDs, out.Machines = append(out.IDs, c.ID), append(out.Machines, c.Machine)
	}
	for _, c := range p.Plan.New {
		gen, err := holderGen(c.Machine)
		if err != nil {
			return out, err
		}
		id, err := t.insertAttempt(p.Key, c, gen, stamp, expires, "", "", "")
		if err != nil {
			return out, err
		}
		out.IDs, out.Machines = append(out.IDs, id), append(out.Machines, c.Machine)
	}
	if c := p.Plan.Skip; c != nil {
		gen, err := holderGen(c.Machine)
		if err != nil {
			return out, err
		}
		if _, err := t.insertAttempt(p.Key, *c, gen, stamp, stamp, model.OutcomeSkipped, model.WhyActor, stamp); err != nil {
			return out, err
		}
	}
	t.wakePlanMachines(out.Machines)
	return out, nil
}

// holderGen 은 기기 machine 의 지금 점유 세대다(임대의 holder_gen). 점유가 없으면 오류다 - 받는 세션 후보는 점유가 맡긴 목록에서만 온다.
func (t *Tx) holderGen(machine string) (int64, error) {
	row, err := DeviceReportIn(t.ctx, t.tx, machine)
	if err != nil {
		return 0, err
	}
	if row == nil {
		return 0, fmt.Errorf("기기 %s 에 점유가 없다 - 세션 목록을 맡기지 않은 기기에 시도를 낼 수 없다", clip(machine, 64))
	}
	return row.Gen, nil
}

// insertAttempt 는 시도 행 하나를 적고 id 를 돌려준다. outcome 이 빈 글이면 planned 다(why · settled_at 도 비운다).
func (t *Tx) insertAttempt(k PairKey, n judge.PlanChoice, gen int64, stamp, expires, outcome, why, settled string) (int64, error) {
	var id int64
	err := t.tx.QueryRowContext(t.ctx, `INSERT INTO notification_attempt(notification_id, account_id, round, rung, session_id, machine_id,
		cc_session_id, chosen_at, lease, holder_gen, leased_at, expires_at, outcome, why, settled_at)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, 1, ?, ?, ?, ?, ?, ?)
		RETURNING id`, k.Notification, k.Account, n.Round, n.Rung, n.Session, n.Machine, nullStr(n.CC), stamp, gen, stamp, expires,
		nullStr(outcome), nullStr(why), nullStr(settled)).Scan(&id)
	if err != nil {
		return 0, fmt.Errorf("시도 쓰기 실패(알림 %d · 회차 %d · 세션 %s): %w", k.Notification, n.Round, clip(n.Session, 64), err)
	}
	return id, nil
}

// execOne 은 한 행만 바꿔야 하는 문장을 돌린다 - 바뀐 행이 하나가 아니면 오류다(what 은 오류 글의 주어).
func (t *Tx) execOne(what, q string, args ...any) error {
	res, err := t.tx.ExecContext(t.ctx, q, args...)
	if err != nil {
		return fmt.Errorf("%s 실패: %w", what, err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return fmt.Errorf("%s 의 바뀐 행 수를 못 읽었다: %w", what, err)
	}
	if n != 1 {
		return fmt.Errorf("%s 가 %d 행을 바꿨다(1 행이어야 한다 - 다시 읽은 재료와 원장이 어긋났다)", what, n)
	}
	return nil
}

// AttemptSettle 은 시도 결과 보고 하나다(POST /api/v1/notifications/{id}/delivered). Principal 은 쓰기 Tx 에서 다시 잰 지금 주체(기기 토큰 -
// 기기 · 계정), Notification 은 경로의 알림, At 은 잠금 안의 지금이다.
type AttemptSettle struct {
	Principal    auth.Principal
	Notification int64
	Report       model.AttemptReport
	At           time.Time
}

// SettleAttempts 는 시도 결과 보고를 판정하고(judge.JudgeReport - 묶음 전체를 쓰기 전에) 받은 항목만 적는다.
//   - 꼴 → *judge.DeviceRefusal(bad_report · bad_why · dup_attempt). 계정 갈래(남의 알림 · 남의 시도 · 없는 시도) → ErrNotFound(NFNotification).
//     기기 갈래 → attempt_forbidden, 점유 갈래 → agent_superseded, 상충 끝값 → attempt_settled(*judge.DeviceRefusal). 어느 거절이든 쓰기 0 이다.
//   - 받으면 settled 항목만 쓴다(stale · unchanged 는 쓰기 0 - 임대(gen, lease)나 논리 키(알림 난 때 · 회차 · 세션)가 지금 행과 다르면
//     stale 이다). 행마다 같은 임대 · 회차 · 세션 · 끝나지 않은 상태를 문장 조건으로 다시 걸고 바뀐 행이 하나가 아니면 오류(Tx 되감김)다.
//   - settled 가 하나라도 있으면 커밋 뒤 이 계정에 계획 신호를 낸다.
func (t *Tx) SettleAttempts(w AttemptSettle) (model.AttemptReportResults, error) {
	if r := judge.CheckAttemptReport(w.Report); r != nil {
		return model.AttemptReportResults{}, r
	}
	p := w.Principal
	in := judge.ReportInput{Principal: p, Notification: w.Notification, Report: w.Report, Rows: map[int64]judge.ReportedRow{}}
	if err := t.tx.QueryRowContext(t.ctx, `SELECT EXISTS (SELECT 1 FROM notification_target WHERE notification_id = ? AND account_id = ?)`,
		w.Notification, p.AccountID).Scan(&in.TargetMine); err != nil {
		return model.AttemptReportResults{}, fmt.Errorf("보고 대상 조회 실패(알림 %d): %w", w.Notification, err)
	}
	ids := make([]int64, len(w.Report.Attempts))
	for i, a := range w.Report.Attempts {
		ids[i] = a.ID
	}
	ph, args := inList(ids)
	if err := eachRow(t.ctx, t.tx, `SELECT a.id, a.notification_id, a.account_id, a.machine_id, a.holder_gen, a.lease, n.created_at,
		a.round, a.session_id, coalesce(a.outcome, ''), coalesce(a.why, '') FROM notification_attempt a JOIN notification n ON n.id = a.notification_id
		WHERE a.id IN `+ph, args, "보고한 시도", func(rs *rowSet) error {
		var id int64
		row := judge.ReportedRow{ReportedAttempt: judge.ReportedAttempt{Found: true}}
		if err := rs.Scan(&id, &row.Notification, &row.Account, &row.Machine, &row.Lease.HolderGen, &row.Lease.Lease, &row.Lease.Key.CreatedAt,
			&row.Lease.Key.Round, &row.Lease.Key.Session, &row.Lease.Outcome, &row.Lease.Why); err != nil {
			return err
		}
		in.Rows[id] = row
		return nil
	}); err != nil {
		return model.AttemptReportResults{}, err
	}
	var err error
	if in.Holder, err = DeviceReportIn(t.ctx, t.tx, p.MachineID); err != nil {
		return model.AttemptReportResults{}, err
	}
	v := judge.JudgeReport(in)
	switch {
	case v.NotFound:
		return model.AttemptReportResults{}, notFound(NFNotification, "", fmt.Sprint(w.Notification))
	case v.Refusal != nil:
		return model.AttemptReportResults{}, v.Refusal
	}
	stamp := fmtTime(atStamp(w.At))
	for _, s := range v.Settle {
		if err := t.execOne(fmt.Sprintf("시도 %d 결과 적기", s.ID), `UPDATE notification_attempt SET outcome = ?, why = ?, settled_at = ?
			WHERE id = ? AND holder_gen = ? AND lease = ? AND round = ? AND session_id = ? AND (outcome IS NULL OR outcome = 'expired')`,
			s.Outcome, nullStr(s.Why), stamp, s.ID, s.Gen, s.Lease, s.Round, s.Session); err != nil {
			return model.AttemptReportResults{}, err
		}
	}
	if len(v.Settle) > 0 {
		t.planAccounts([]string{p.AccountID})
	}
	return model.AttemptReportResults{Results: v.Results}, nil
}
