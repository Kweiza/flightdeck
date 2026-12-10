package store

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/kweiza/flightdeck/internal/model"
)

// 담당자 칸(item.assignee) · 띄운 세션 칸(item.dispatched_by)의 저장 몫(증분 022). 누구를 담당자로 할지, 해도 되는지는 service 가
// 쓰기 Tx 안에서 정한다(service 의 planLabelWrite · Assign). 여기는 그 Tx 안에서 읽고 쓰기만 한다.

// EventItemAssign 은 담당자를 바꾼 기록이다(before · after 계정 id, 행위자).
const EventItemAssign = "item.assign"

// EventItemConvention 은 사람 차례 규약 이관(옛 이름 status:owner* → status:human*, 비었던 담당자 채움)과 그 되돌리기 한 건이다.
// payload 에 꼬리표 · 담당자의 전후값과 사유가 있다. 되돌리기가 이 기록을 읽으므로 쓰기와 **같은 Tx** 에 넣는다(Tx.LogEvent 의
// 커밋 뒤 흘리기가 아니다 - 흘리기가 실패하면 되돌릴 근거가 사라진다).
const EventItemConvention = "item.convention"

// OwnerAccount 는 이 Tx 의 스냅숏으로 읽은 소유자 계정이다(Store.OwnerAccount 와 같은 규칙). 비면 소유자를 확정한 기록이 없다.
func (t *Tx) OwnerAccount() (string, error) { return ownerAccount(t.ctx, t.tx) }

// AdminCount 는 이 Tx 의 스냅숏으로 잰 관리자 수다(꺼진 관리자 포함). BootstrapAdmin 의 관문과 같은 수다 - 0 일 때만 부트스트랩이 선다.
func (t *Tx) AdminCount() (int, error) { return adminCount(t.ctx, t.tx) }

// AccountRef 는 담당자 판정에 쓰는 계정 한 행이다.
type AccountRef struct {
	ID, Login string
	Disabled  bool
}

// AccountByLogin 은 로그인 이름의 계정이다. 없으면 NotFoundError(계정)다.
func (t *Tx) AccountByLogin(login string) (AccountRef, error) {
	return t.accountRef(`SELECT id, login, disabled_at FROM account WHERE login = ?`, login)
}

// AccountByID 는 id 의 계정이다. 없으면 NotFoundError(계정)다.
func (t *Tx) AccountByID(id string) (AccountRef, error) {
	return t.accountRef(`SELECT id, login, disabled_at FROM account WHERE id = ?`, id)
}

func (t *Tx) accountRef(q, arg string) (AccountRef, error) {
	var a AccountRef
	var disabled sql.NullString
	err := t.tx.QueryRowContext(t.ctx, q, arg).Scan(&a.ID, &a.Login, &disabled)
	if errors.Is(err, sql.ErrNoRows) {
		return a, notFound(NFAccount, "", arg)
	}
	if err != nil {
		return a, fmt.Errorf("계정 조회 실패: %w", err)
	}
	a.Disabled = disabled.Valid
	return a, nil
}

// SessionKnown 은 id 가 원장의 세션인가다(빈 id 는 거짓).
func (t *Tx) SessionKnown(id string) (bool, error) {
	v, err := t.sessionIfKnown(id)
	return v != nil, err
}

// SetAssignee 는 항목의 담당자를 바꾸고 item.assign 을 남긴다. payload 는 부른 쪽이 채운다(before · after · 행위자).
func (t *Tx) SetAssignee(project, itemID, assignee string, payload map[string]any) error {
	res, err := t.tx.ExecContext(t.ctx, `UPDATE item SET assignee = ? WHERE project = ? AND id = ?`,
		nullStr(assignee), project, itemID)
	if err != nil {
		return fmt.Errorf("항목 담당자 갱신 실패(project=%q id=%q): %w", clip(project, 64), clip(itemID, 64), err)
	}
	if err := affectedOne(res, NFItem, project, itemID); err != nil {
		return err
	}
	t.LogEvent(EventItemAssign, project, "", payload)
	return nil
}

// OpenItemsAll 은 모든 프로젝트의 열린 항목이다(프로젝트 · id 순, 선행 조건은 안 읽는다). 규약 이관이 훑는다.
func (t *Tx) OpenItemsAll() ([]model.Item, error) {
	rows, err := t.tx.QueryContext(t.ctx, `SELECT `+itemCols+` FROM item WHERE state = 'open' ORDER BY project, id`)
	if err != nil {
		return nil, fmt.Errorf("열린 항목 조회 실패: %w", err)
	}
	defer rows.Close()
	var out []model.Item
	for rows.Next() {
		it, err := scanItem(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, it)
	}
	return out, rows.Err()
}

// WriteConvention 은 규약 이관(또는 그 되돌리기) 한 건을 쓴다: 꼬리표 · 담당자를 바꾸고 같은 Tx 에 item.convention 을 넣는다.
func (t *Tx) WriteConvention(project, itemID string, labels []string, assignee string, payload map[string]any) error {
	before, err := t.GetItem(project, itemID)
	if err != nil {
		return err
	}
	labelsJSON, err := marshalStrings(labels)
	if err != nil {
		return fmt.Errorf("항목 labels 직렬화 실패(id=%q): %w", clip(itemID, 64), err)
	}
	res, err := t.tx.ExecContext(t.ctx, `UPDATE item SET labels = ?, assignee = ? WHERE project = ? AND id = ?`,
		labelsJSON, nullStr(assignee), project, itemID)
	if err != nil {
		return fmt.Errorf("규약 이관 쓰기 실패(project=%q id=%q): %w", clip(project, 64), clip(itemID, 64), err)
	}
	if err := affectedOne(res, NFItem, project, itemID); err != nil {
		return err
	}
	// 규약 이관은 묻기가 아니다 - 세션 없는 쓰기라 물은 세션이 없다.
	if err := t.logHumanTurnEntry(project, itemID, before.Labels, labels, "", ""); err != nil {
		return err
	}
	body, err := json.Marshal(markTxOutcome(payload, true)) // 같은 Tx 라 이 행이 남으면 커밋된 것이다
	if err != nil {
		return fmt.Errorf("규약 이관 기록 직렬화 실패: %w", err)
	}
	return t.insertEvent(time.Now(), project, "", EventItemConvention, string(body))
}

// ConventionRecord 는 item.convention 한 건이다(payload 는 원문).
type ConventionRecord struct {
	ID      int64
	Project string
	Payload string
}

// ConventionRecords 는 item.convention 전부다(id 순).
func (t *Tx) ConventionRecords() ([]ConventionRecord, error) {
	rows, err := t.tx.QueryContext(t.ctx, `SELECT id, project, payload FROM event WHERE kind = ? ORDER BY id`, EventItemConvention)
	if err != nil {
		return nil, fmt.Errorf("규약 이관 기록 조회 실패: %w", err)
	}
	defer rows.Close()
	var out []ConventionRecord
	for rows.Next() {
		var r ConventionRecord
		var project sql.NullString
		if err := rows.Scan(&r.ID, &project, &r.Payload); err != nil {
			return nil, fmt.Errorf("규약 이관 기록 해석 실패: %w", err)
		}
		r.Project = str(project)
		out = append(out, r)
	}
	return out, rows.Err()
}

// UnassignedHumanRows 는 원장 전체(닫힌 항목 포함)에서 사람 차례(status:human)인데 담당자가 빈 행 수다. 판정은 증분 022 트리거와 같다 -
// labels 가 JSON 배열이고 그 원소 하나가 글자 그대로 "status:human" 인 행(배열이 아니거나 못 읽으면 원소가 없다). Postgres 이관은 그
// 트리거가 있는 원장에 원본 행을 INSERT 하므로 이 수가 0 이 아니면 이관이 선다 - `fd admin board-convention` 이 이관 전에 이 수를 낸다.
func (t *Tx) UnassignedHumanRows() (int, error) {
	rows, err := t.tx.QueryContext(t.ctx, `SELECT labels FROM item WHERE assignee IS NULL`)
	if err != nil {
		return 0, fmt.Errorf("담당자 없는 항목 조회 실패: %w", err)
	}
	defer rows.Close()
	n := 0
	for rows.Next() {
		var labels sql.NullString
		if err := rows.Scan(&labels); err != nil {
			return 0, fmt.Errorf("담당자 없는 항목 해석 실패: %w", err)
		}
		if labelsHaveElement(labels.String, statusHuman) {
			n++
		}
	}
	return n, rows.Err()
}

// statusHuman 은 트리거가 재는 글자다(judge.StatusHuman 과 같다 - store 는 judge 를 가져오지 않는다. 시험이 맞댄다).
const statusHuman = "status:human"

// labelsHaveElement 는 labels 가 JSON 배열이고 그 원소 하나가 글자 그대로 want 인가다. 순수 함수다. 배열이 아니거나 못 읽으면 거짓이다
// (트리거의 json_valid · json_type = 'array' 갈래, Postgres fd_labels_have 와 같은 뜻). 못 푸는 원소는 찾는 값일 수 없다.
func labelsHaveElement(labels, want string) bool {
	var elems []json.RawMessage
	if json.Unmarshal([]byte(labels), &elems) != nil {
		return false
	}
	for _, e := range elems {
		var s string
		if json.Unmarshal(e, &s) == nil && s == want {
			return true
		}
	}
	return false
}
