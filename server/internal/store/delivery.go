package store

import (
	"context"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"time"

	"github.com/kweiza/flightdeck/internal/judge"
	"github.com/kweiza/flightdeck/internal/model"
)

// 보드 답의 전달 상태(증분 043 의 answer_delivery) - 쓰는 자리와 읽는 자리. 판정(받을 대화 · 상태 옮김)은 judge 의 delivery.go 가 하고,
// 이 파일은 같은 Tx 에서 줄을 읽고 쓴다.
//
// ★ 쓰는 자리는 여섯이다: 고르기 기록과 같은 Tx 의 EnqueueAnswerDelivery, 넘기기(HandAsker)와 같은 Tx 의 reassignDeliveries, 차례 진입
//   (EnterHumanTurn · 이동의 잇기 carryHumanTurn)과 같은 Tx 의 supersedeOffTurn, 폐기 닫기(CloseItem 의 dropped - 그 카드의 열린 줄 전부),
//   받을 대화의 출력 시도(SetDeliveryEmitted) · 수령(SetDeliveryReceived - 부르는 쪽이 같은 Tx 에서 카드 닫기까지). 계정 알림의
//   확인(AckNotification · 흔적 확인)은 이 표를 안 건드린다 - 둘은 독립이다(judge 의 delivery.go 머리).
// ★ 열린 줄을 덮는(superseded) 자리는 supersedeOpenDeliveries 하나다 - 고르기(새 답이 옛 답을 대신한다 - 받을 대화와 무관하게 전부),
//   차례 진입(지금 차례가 아닌 줄), 넘기기(넘긴 차례가 아닌 줄), 폐기 닫기(전부 - 버린 카드의 답은 건네지 않는다)가 남길 차례만 달리
//   넘겨 같은 것을 부른다. 줄은 한 차례의 한 답에만 묶인다: 다시 묻기 · 정정이 연 새 차례에 옛 답이 배달되거나, 옛 답의 수령이 새
//   물음 카드를 닫지 않게.
// ★ 상태 옮김 UPDATE 는 문장에 지금 상태 조건을 다시 건다(열린 줄만) - 바뀐 행이 하나가 아니면 Tx 를 되감는다.
// ★ 폐기(dropped)한 카드의 답은 건네지 않는다. 그 술어는 deliveryCardLiveSQL 하나이고 세 자리가 그것만 읽는다: 새 줄을 넣는 자리 하나
//   (insertDelivery - 고르기 · 넘기기가 지난다)가 같은 Tx 에서 카드를 다시 읽어 폐기면 넣지 않는다 - 보드의 [정정]은 폐기한 카드에도
//   기록되지만(고르기 · 엇갈림) 전달 줄은 안 생긴다. 폐기 닫기가 열린 줄을 같은 Tx 로 덮기 전(판 0.108.0 의 44)에 폐기된 카드에는 열린 줄이
//   남아 있을 수 있다: 그 줄은 읽기(받을 대화의 목록 OpenDeliveriesIn · 보드 칩 UnconfirmedDeliveries - deliveryLiveSQL)가 빼고, 출력 · 수령
//   보고는 서비스가 같은 술어(Tx.DeliveryCardLive)로 재 409 로 거절한다(쓰기 0). 증분 045 에서 행을
//   고쳐 덮지 않는 까닭: 045 는 인덱스만 더한 증분(pg.IndexOnly)이라 이관 판 범위 · 기록을 잃지 않는 내림의 바탕이고, 행을 고치는 문장이
//   들면 그 꼴을 잃는다. 읽기 거름은 카드 열쇠(item 의 기본 키)를 줄마다 한 번 본다.

// deliveryCols 는 answer_delivery 를 읽는 칸 순서다(scanDelivery 와 짝).
const deliveryCols = `id, project, item_id, turn, act_event_id, judgment_id, choice, machine_id, cc_session_id, state, emit_count,
	last_emit_at, receipt, created_at, settled_at`

// deliveryOpenSQL 은 열린 줄(출력 · 수령을 기다림 - judge.DeliveryOpen)의 술어다.
const deliveryOpenSQL = `state IN ('` + judge.DeliveryPending + `', '` + judge.DeliveryEmitted + `')`

// deliveryCardLiveSQL 은 「전달 줄을 건넬 카드인가」(폐기하지 않은 카드)의 술어 하나다(머리의 ★): 카드 (project, item) 를 가리키는 두 식을
// 받아 짓는다 - 넣기(insertDelivery) · 읽기 거름(deliveryLiveSQL) · 보고 거절(Tx.DeliveryCardLive)이 이 글을 그대로 쓴다.
func deliveryCardLiveSQL(project, item string) string {
	return `NOT EXISTS (SELECT 1 FROM item WHERE item.project = ` + project + ` AND item.id = ` + item + ` AND item.state = '` +
		string(model.ItemDropped) + `')`
}

// deliveryLiveSQL 은 건넬 줄의 술어다: 열린 줄이고 그 카드가 폐기되지 않았다(머리의 ★ - 폐기 닫기가 덮기 전에 남은 줄을 읽기에서 뺀다).
// answer_delivery 를 별칭 없이 읽는 문장에 쓴다.
var deliveryLiveSQL = deliveryOpenSQL + ` AND ` + deliveryCardLiveSQL("answer_delivery.project", "answer_delivery.item_id")

// Delivery 는 전달 줄 하나다. 시각 칸은 서버 시계(UTC)이고 없으면 영값이다.
//   - Turn · ActEvent · Judgment · Choice: 어느 답인가(그 차례의 처음 진입 id, 고르기 동작 기록 id, 고르기 노트, 고른 답의 열쇠).
//   - Machine · CC: 받을 대화. State · EmitCount · LastEmitAt · Receipt · SettledAt: 전달 상태(judge 의 Delivery* · Receipt*).
type Delivery struct {
	ID         string    `json:"id"`
	Project    string    `json:"project"`
	Item       string    `json:"item"`
	Turn       int64     `json:"turn"`
	ActEvent   int64     `json:"act_event"`
	Judgment   string    `json:"judgment"`
	Choice     string    `json:"choice"`
	Machine    string    `json:"-"`
	CC         string    `json:"-"`
	State      string    `json:"state"`
	EmitCount  int64     `json:"emit_count"`
	LastEmitAt time.Time `json:"last_emit_at,omitzero"`
	Receipt    string    `json:"receipt,omitempty"`
	CreatedAt  time.Time `json:"created_at"`
	SettledAt  time.Time `json:"settled_at,omitzero"`
}

func scanDelivery(rs interface{ Scan(...any) error }) (Delivery, error) {
	var d Delivery
	var lastEmit, receipt, settled sql.NullString
	var created string
	if err := rs.Scan(&d.ID, &d.Project, &d.Item, &d.Turn, &d.ActEvent, &d.Judgment, &d.Choice, &d.Machine, &d.CC, &d.State, &d.EmitCount,
		&lastEmit, &receipt, &created, &settled); err != nil {
		return Delivery{}, err
	}
	var err error
	if d.CreatedAt, err = parseTime(created); err != nil {
		return Delivery{}, fmt.Errorf("전달 줄 %s 의 만든 시각 해석 실패: %w", d.ID, err)
	}
	for _, c := range []struct {
		v   sql.NullString
		dst *time.Time
	}{{lastEmit, &d.LastEmitAt}, {settled, &d.SettledAt}} {
		if !c.v.Valid {
			continue
		}
		if *c.dst, err = parseTime(c.v.String); err != nil {
			return Delivery{}, fmt.Errorf("전달 줄 %s 의 시각 해석 실패: %w", d.ID, err)
		}
	}
	d.Receipt = receipt.String
	return d, nil
}

// newDeliveryID 는 전달 줄의 무작위 id 다(16진 12자). identity 가 아닌 까닭은 증분 043 의 ★ - 수령 표지 · 기기 로컬 기록이 이 값을 열쇠로
// 쓰므로, 내렸다 다시 올린 원장이 옛 번호를 다시 내지 않게 한다.
func newDeliveryID() string {
	var b [6]byte
	fillRandom(b[:])
	return hex.EncodeToString(b[:])
}

// DeliveryWrite 는 고르기 하나의 전달 줄 재료다(고르기를 쓴 같은 Tx 의 값).
//   - ActEvent · Judgment · Choice: 고르기 동작 기록 id, 고르기 노트 id, 고른 답의 열쇠(board.ChosenOf).
//   - WriterMachine · WriterCC: 답을 쓴 대화(채팅 답 - 보드면 빈 글). 물은 대화 자신이면 전달 줄을 안 쓴다(judge.DeliveryTarget).
type DeliveryWrite struct {
	Project, Item           string
	ActEvent                int64
	Judgment, Choice        string
	WriterMachine, WriterCC string
	At                      time.Time
}

// EnqueueAnswerDelivery 는 고르기 w 의 전달 줄을 같은 Tx 에 쓴다: 먼저 같은 카드의 열린 줄을 **받을 대화와 무관하게** 모두 덮고(superseded -
// 새 답이 옛 답의 전달을 대신한다. 새 답을 물은 대화 자신이 썼거나 건넬 대화가 없어도 옛 답이 그 대화에 계속 실리지 않게), 카드의 마지막
// 물은 차례(LastAskedTurn - 정정이 새로 연 차례면 그 차례)를 이 Tx 에서 읽어 받을 대화(judge.DeliveryTarget)가 있을 때만 pending 한 줄을
// 넣는다. 받을 대화가 없거나 카드가 폐기됐으면(insertDelivery) 새 줄 없이 빈 id 다.
func (t *Tx) EnqueueAnswerDelivery(w DeliveryWrite) (string, error) {
	at := w.At
	if at.IsZero() {
		at = time.Now()
	}
	if err := t.supersedeOpenDeliveries(w.Project, w.Item, 0, at); err != nil {
		return "", err
	}
	open, err := t.LastAskedTurn(w.Project, w.Item)
	if err != nil {
		return "", err
	}
	to := judge.DeliveryTarget(open.Asked, w.WriterMachine, w.WriterCC)
	if to == nil || open.Turn <= 0 {
		return "", nil
	}
	stamp := fmtTime(atStamp(at))
	return t.insertDelivery(Delivery{Project: w.Project, Item: w.Item, Turn: open.Turn, ActEvent: w.ActEvent, Judgment: w.Judgment,
		Choice: w.Choice, Machine: to.Machine, CC: to.CC}, stamp)
}

// insertDelivery 는 pending 줄 하나를 넣고 그 id 를 낸다. 새 줄을 넣는 유일한 자리다: 같은 Tx 에서 카드를 다시 읽어 건넬 카드가 아니면
// (deliveryCardLiveSQL - 폐기한 카드) 넣지 않고 빈 id 다(머리의 ★). 카드가 없으면 오류다.
func (t *Tx) insertDelivery(d Delivery, stamp string) (string, error) {
	var live bool
	if err := t.tx.QueryRowContext(t.ctx, `SELECT `+deliveryCardLiveSQL("card.project", "card.id")+` FROM item card WHERE card.project = ? AND card.id = ?`,
		d.Project, d.Item).Scan(&live); err != nil {
		return "", fmt.Errorf("전달 줄의 카드 상태 조회 실패(project=%q item=%q): %w", clip(d.Project, 64), clip(d.Item, 64), err)
	}
	if !live {
		return "", nil
	}
	id := newDeliveryID()
	if _, err := t.tx.ExecContext(t.ctx, `INSERT INTO answer_delivery(id, project, item_id, turn, act_event_id, judgment_id, choice,
		machine_id, cc_session_id, state, emit_count, created_at) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, 0, ?)`,
		id, d.Project, d.Item, d.Turn, d.ActEvent, d.Judgment, d.Choice, d.Machine, d.CC, judge.DeliveryPending, stamp); err != nil {
		return "", fmt.Errorf("전달 줄 쓰기 실패(project=%q item=%q): %w", clip(d.Project, 64), clip(d.Item, 64), err)
	}
	return id, nil
}

// supersedeOpenDeliveries 는 카드 (project, item)의 열린 전달 줄 가운데 차례가 keepTurn 이 아닌 것을 superseded 로 덮는다(keepTurn 이 0 이면
// 전부 - 줄의 turn 은 늘 양수다). 열린 줄을 덮는 유일한 자리다(머리의 ★). 카드 열쇠의 부분 색인(answer_delivery_by_item)을 탄다.
func (t *Tx) supersedeOpenDeliveries(project, item string, keepTurn int64, at time.Time) error {
	if _, err := t.tx.ExecContext(t.ctx, `UPDATE answer_delivery SET state = ?, settled_at = ?
		WHERE project = ? AND item_id = ? AND `+deliveryOpenSQL+` AND turn <> ?`, judge.DeliverySuperseded, fmtTime(atStamp(at)), project, item,
		keepTurn); err != nil {
		return fmt.Errorf("카드의 열린 전달 줄 덮기 실패(project=%q item=%q): %w", clip(project, 64), clip(item, 64), err)
	}
	return nil
}

// supersedeOffTurn 은 차례 진입(EnterHumanTurn - 다시 묻기 · 정정, 이동의 잇기 carryHumanTurn)과 같은 Tx 몫이다: 진입 기록을 쓴 뒤 카드의
// 마지막 물은 차례(LastAskedTurn - 수령 판정이 맞대는 것과 같은 읽기)가 아닌 열린 줄을 덮는다. 새 진입은 새 차례라 열린 줄이 모두 덮이고,
// 이동의 잇기는 옛 차례(처음 진입 id)를 그대로 이으므로 그 차례의 아직 안 닿은 답은 옮긴 자리에서 수령으로 끝난다(move.go 의 표 목록 ★).
// 열린 줄이 없으면 차례를 읽지 않는다(진입마다 전역 쓰기 잠금 안의 읽기를 늘리지 않게).
func (t *Tx) supersedeOffTurn(project, item string) error {
	var one int
	switch err := t.tx.QueryRowContext(t.ctx, `SELECT 1 FROM answer_delivery WHERE project = ? AND item_id = ? AND `+deliveryOpenSQL+` LIMIT 1`,
		project, item).Scan(&one); {
	case errors.Is(err, sql.ErrNoRows):
		return nil
	case err != nil:
		return fmt.Errorf("카드의 열린 전달 줄 조회 실패(project=%q item=%q): %w", clip(project, 64), clip(item, 64), err)
	}
	open, err := t.LastAskedTurn(project, item)
	if err != nil {
		return err
	}
	return t.supersedeOpenDeliveries(project, item, open.Turn, time.Now())
}

// reassignDeliveries 는 넘기기(HandAsker)의 같은 Tx 몫이다: 넘긴 차례(turn)가 아닌 열린 줄을 먼저 덮고(supersedeOpenDeliveries - 지난 차례의
// 답은 새 대화로 옮기지 않는다), 남은 열린 줄 가운데 받을 대화가 to 가 아닌 것을 superseded 로 두고 같은 답(차례 · 동작 기록 · 노트 · 답)을
// to 에 pending 한 줄로 다시 넣는다(출력 시도 수는 0 부터 - 새 대화는 아직 아무것도 못 봤다). to 에 이미 열린 줄이면 그대로다(id · 출력
// 시도 수를 잇는다).
func (t *Tx) reassignDeliveries(project, item string, turn int64, to judge.CardSession, at time.Time) error {
	if err := t.supersedeOpenDeliveries(project, item, turn, at); err != nil {
		return err
	}
	var moved []Delivery
	if err := eachRow(t.ctx, t.tx, `SELECT `+deliveryCols+` FROM answer_delivery WHERE project = ? AND item_id = ? AND `+deliveryOpenSQL+`
		AND NOT (machine_id = ? AND cc_session_id = ?) ORDER BY created_at, id`, []any{project, item, to.Machine, to.CC},
		"넘긴 카드의 열린 전달 줄", func(rs *rowSet) error {
			d, err := scanDelivery(rs)
			if err != nil {
				return err
			}
			moved = append(moved, d)
			return nil
		}); err != nil {
		return err
	}
	stamp := fmtTime(atStamp(at))
	for _, d := range moved {
		res, err := t.tx.ExecContext(t.ctx, `UPDATE answer_delivery SET state = ?, settled_at = ? WHERE id = ? AND `+deliveryOpenSQL,
			judge.DeliverySuperseded, stamp, d.ID)
		if err != nil {
			return fmt.Errorf("넘긴 카드의 전달 줄 %s 덮기 실패: %w", d.ID, err)
		}
		if err := oneDeliveryRow(res, d.ID); err != nil {
			return err
		}
		d.Machine, d.CC = to.Machine, to.CC
		if _, err := t.insertDelivery(d, stamp); err != nil {
			return err
		}
	}
	return nil
}

// DeliveryOf 는 전달 줄 id 를 이 Tx 에서 읽는다(없으면 found 거짓).
func (t *Tx) DeliveryOf(id string) (Delivery, bool, error) {
	d, err := scanDelivery(t.tx.QueryRowContext(t.ctx, `SELECT `+deliveryCols+` FROM answer_delivery WHERE id = ?`, id))
	switch {
	case errors.Is(err, sql.ErrNoRows):
		return Delivery{}, false, nil
	case err != nil:
		return Delivery{}, false, fmt.Errorf("전달 줄 조회 실패(id=%q): %w", clip(id, 64), err)
	}
	return d, true, nil
}

// DeliveryCardLive 는 전달 줄 id 의 카드가 건넬 카드인가(deliveryCardLiveSQL - 폐기하지 않은 카드)를 이 Tx 에서 읽는다. 줄이 없으면 오류다.
func (t *Tx) DeliveryCardLive(id string) (bool, error) {
	var live bool
	if err := t.tx.QueryRowContext(t.ctx, `SELECT `+deliveryCardLiveSQL("answer_delivery.project", "answer_delivery.item_id")+
		` FROM answer_delivery WHERE id = ?`, id).Scan(&live); err != nil {
		return false, fmt.Errorf("전달 줄의 카드 상태 조회 실패(id=%q): %w", clip(id, 64), err)
	}
	return live, nil
}

// SetDeliveryEmitted 는 열린 줄 id 의 출력 시도 하나를 적는다(emitted, 시도 수 +1, 마지막 시각 at).
func (t *Tx) SetDeliveryEmitted(id string, at time.Time) error {
	res, err := t.tx.ExecContext(t.ctx, `UPDATE answer_delivery SET state = ?, emit_count = emit_count + 1, last_emit_at = ?
		WHERE id = ? AND `+deliveryOpenSQL, judge.DeliveryEmitted, fmtTime(atStamp(at)), id)
	if err != nil {
		return fmt.Errorf("전달 줄 %s 의 출력 시도 쓰기 실패: %w", clip(id, 64), err)
	}
	return oneDeliveryRow(res, id)
}

// SetDeliveryReceived 는 열린 줄 id 를 받음(next - judge.DeliveryReceived · DeliveryClosed)으로 끝낸다(근거 receipt, 시각 at). 묻기 카드
// 닫기는 부르는 쪽이 같은 Tx 에서 한다 - 닫기가 실패하면 이 쓰기도 함께 되감긴다.
func (t *Tx) SetDeliveryReceived(id, next, receipt string, at time.Time) error {
	if next != judge.DeliveryReceived && next != judge.DeliveryClosed {
		return fmt.Errorf("받음 상태가 아니다(%q)", clip(next, 16))
	}
	res, err := t.tx.ExecContext(t.ctx, `UPDATE answer_delivery SET state = ?, receipt = ?, settled_at = ? WHERE id = ? AND `+deliveryOpenSQL,
		next, receipt, fmtTime(atStamp(at)), id)
	if err != nil {
		return fmt.Errorf("전달 줄 %s 의 수령 쓰기 실패: %w", clip(id, 64), err)
	}
	return oneDeliveryRow(res, id)
}

// oneDeliveryRow 는 상태 옮김 UPDATE 가 정확히 한 줄을 바꿨나다(아니면 오류 - Tx 를 되감는다).
func oneDeliveryRow(res sql.Result, id string) error {
	n, err := res.RowsAffected()
	if err != nil {
		return fmt.Errorf("전달 줄 %s 의 바뀐 행 수를 못 읽었다: %w", clip(id, 64), err)
	}
	if n != 1 {
		return fmt.Errorf("전달 줄 %s 의 상태 옮김이 %d 행을 바꿨다(열린 줄 하나여야 한다)", clip(id, 64), n)
	}
	return nil
}

// OpenDeliveriesIn 은 대화 (machine, cc) 몫의 건넬 전달 줄(deliveryLiveSQL - 열린 줄 · 폐기 안 한 카드)을 만든 순서대로 limit 줄까지 읽는다
// (notices asks 의 deliveries - 읽기 스냅숏 r). 부르는 쪽이 limit 을 상한 + 1 로 불러 잘림을 잰다.
func OpenDeliveriesIn(ctx context.Context, r Reader, machine, cc string, limit int) ([]Delivery, error) {
	out := []Delivery{}
	err := eachRow(ctx, r, `SELECT `+deliveryCols+` FROM answer_delivery WHERE machine_id = ? AND cc_session_id = ? AND `+deliveryLiveSQL+`
		ORDER BY created_at, id LIMIT ?`, []any{machine, cc, limit}, "이 대화 몫 전달 줄", func(rs *rowSet) error {
		d, err := scanDelivery(rs)
		if err != nil {
			return err
		}
		out = append(out, d)
		return nil
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}

// UnconfirmedDeliveries 는 프로젝트 project 의 카드 items 가운데 「전달 미확인」(judge.DeliveryUnconfirmed - 건넬 줄(deliveryLiveSQL)의 출력
// 시도가 문턱 이상) 줄이 있는 카드와 그 줄(시도 수가 가장 많은 것, 같으면 먼저 만든 것)이다. 보드 카드 표지의 재료다.
func (s *Store) UnconfirmedDeliveries(ctx context.Context, project string, items []string) (map[string]Delivery, error) {
	out := map[string]Delivery{}
	if len(items) == 0 {
		return out, nil
	}
	in, args := inList(items)
	args = append([]any{project}, args...)
	// 문턱은 SQL 에 다시 적지 않는다 - 출력 시도가 한 번이라도 있는 열린 줄을 읽고 판정은 judge.DeliveryUnconfirmed 하나가 한다.
	err := eachRow(ctx, s.db, `SELECT `+deliveryCols+` FROM answer_delivery WHERE project = ? AND `+deliveryLiveSQL+` AND emit_count > 0
		AND item_id IN `+in+` ORDER BY emit_count DESC, created_at, id`, args, "전달 미확인 카드", func(rs *rowSet) error {
		d, err := scanDelivery(rs)
		if err != nil {
			return err
		}
		if _, seen := out[d.Item]; !seen && judge.DeliveryUnconfirmed(d.State, d.EmitCount) {
			out[d.Item] = d
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}
