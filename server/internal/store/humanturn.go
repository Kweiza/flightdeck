package store

import (
	"context"
	"encoding/json"
	"fmt"
	"time"

	"github.com/kweiza/flightdeck/internal/judge"
	"github.com/kweiza/flightdeck/internal/model"
)

// 사람 차례의 세대(칸반 보드의 고르기 · 했어가 기대값으로 맞대는 값)를 원장의 이벤트 두 종류에서 파생한다 - 스키마 칸이 없다.
//
// ★ 왜 item.label 이 아니라 따로인가: item.label 은 예약 이벤트다(Tx.LogEvent) - 업무 트랜잭션이 커밋한 **뒤에** 별도 트랜잭션으로
// 흐르고, 그 쓰기가 실패하면 WARN 한 줄로 삼킨다(Store.LogEvent). 그러면 (1) 커밋과 이벤트 사이에 다른 쓰기 트랜잭션이 잠금을 잡아
// 「꼬리표는 사람 차례인데 진입 기록은 없는」 원장을 보고, (2) 기록이 영영 빠질 수 있다. 차례 판정은 쓰기 잠금 아래에서 확정돼야 하므로
// 두 종류는 그 꼬리표 · 노트를 쓰는 **같은 트랜잭션 안에** 넣는다(insertEvent - item.convention 과 같은 길). 그래서 행이 있으면
// 커밋된 것이고, 없으면 그 쓰기도 없다.
//
// ★ 순서의 축은 event.id 다. 이벤트 추가는 업무 쓰기와 같은 전역 잠금 아래에서만 일어나므로(event.go 의 ★) id 순서가 곧 커밋
// 순서다 - 시계(at)를 안 본다(판단의 at 은 잠금 밖에서 잰 값일 수 있다).
const (
	// EventItemHumanTurn 은 카드가 사람 차례(status:human, 옛 철자 status:owner 도)에 들어갔다는 것이다. 들어가게 한 꼬리표 쓰기
	// (fd label · /act 옮기기 · 등록 · 규약 이관 - 어느 길이든 store 의 꼬리표 쓰기 셋)와 같은 트랜잭션에 남는다.
	EventItemHumanTurn = "item.human_turn"
	// EventItemHumanAct 는 사람 동작(고르기 · 했어) 노트가 그 카드에 남았다는 것이다. 노트와 같은 트랜잭션에 남는다(새 길 /act 와
	// 옛 길 /judgments 둘 다 - service 가 노트 꼴로 가린다).
	EventItemHumanAct = "item.human_act"
)

// humanTurnPayload 는 두 이벤트의 payload 다. item 은 자르지 않는다(맞대는 열쇠다). tx 는 같은 트랜잭션이라 늘 커밋이다.
func humanTurnPayload(itemID string, extra map[string]any) (string, error) {
	p := map[string]any{"item": itemID}
	for k, v := range extra {
		p[k] = v
	}
	buf, err := json.Marshal(markTxOutcome(p, true))
	if err != nil {
		return "", fmt.Errorf("사람 차례 기록 직렬화 실패: %w", err)
	}
	return string(buf), nil
}

// logHumanTurnEntry 는 꼬리표가 before 에서 after 로 바뀌며 사람 차례에 들어가면(judge.EntersHumanTurn) 같은 트랜잭션에 진입 기록을
// 넣는다. 들어가지 않으면 아무것도 안 한다. 꼬리표를 쓰는 store 의 자리(AddItem · SetLabels · WriteConvention)가 모두 부른다.
func (t *Tx) logHumanTurnEntry(project, itemID string, before, after []string) error {
	if !judge.EntersHumanTurn(before, after) {
		return nil
	}
	body, err := humanTurnPayload(itemID, nil)
	if err != nil {
		return err
	}
	return t.insertEvent(time.Now(), project, "", EventItemHumanTurn, body)
}

// RecordHumanAct 는 사람 동작(고르기 · 했어) 노트 judgmentID 가 항목에 남았다는 기록을 같은 트랜잭션에 넣는다. 어떤 노트가 사람
// 동작인지는 부른 쪽(service 의 board.HumanNoteAct)이 가린다.
func (t *Tx) RecordHumanAct(project, itemID, judgmentID, act string) error {
	body, err := humanTurnPayload(itemID, map[string]any{"judgment": judgmentID, "mode": act})
	if err != nil {
		return err
	}
	return t.insertEvent(time.Now(), project, "", EventItemHumanAct, body)
}

// HumanTurn 은 쓰기 트랜잭션 안에서 읽은 항목의 사람 차례 세대다(잠금 아래의 재판정).
func (t *Tx) HumanTurn(project, itemID string) (model.HumanTurn, error) {
	return humanTurnOf(t.ctx, t.tx, project, itemID)
}

// humanTurnOf 는 HumanTurn 의 몸이다(읽는 면 q - ReadTx 스냅숏도 같은 판정으로 읽는다).
//
// ★ 항목은 payload 의 item 으로 가린다. SQL 이 아니라 Go 가 읽는다(payloadTopString - ClaimHolderAt 의 ★: Postgres 의 JSON
// 해석은 남의 행에 든 \u0000 하나로 질의 전체를 죽인다). SQL 은 (project, kind, id) 인덱스로 이 프로젝트의 그 종류만 늦은 것부터
// 읽고, 진입은 그 항목의 첫 행에서 멈춘다. 동작은 그 진입 id 뒤만 읽는다. 원장의 판단 · 링크는 읽지 않는다.
func humanTurnOf(ctx context.Context, q Reader, project, itemID string) (model.HumanTurn, error) {
	var out model.HumanTurn
	turn, _, err := lastEventFor(ctx, q, project, EventItemHumanTurn, itemID, 0)
	if err != nil {
		return out, err
	}
	out.Turn = turn
	acted, payload, err := lastEventFor(ctx, q, project, EventItemHumanAct, itemID, turn)
	if err != nil || acted == 0 {
		return out, err
	}
	out.Acted = model.HumanActCarried // 동작 이름을 못 읽은 기록도 「남았다」다 - 차례를 다시 열지 않는 쪽으로 접는다
	if mode, ok, _ := payloadTopString(payload, "mode"); ok && mode != "" {
		out.Acted = mode
	}
	return out, nil
}

// humanTurnEventsSQL 은 이 프로젝트의 그 종류 사람 차례 기록 가운데 id 가 하한 이상인 것을 늦은 것부터 읽는다. event_by_project_kind
// 의 (project, kind) 범위 하나만 읽는다 - 다른 프로젝트 · 다른 종류의 행은 안 읽는다(TestEventPlanStatementsHoldTheirPlan 이 일반
// 계획으로 잰다).
//
// ★ LIMIT 을 걸지 않는다. 걸면 일반 계획(project 값을 모른다)이 기본키를 거꾸로 훑으며 거르는 쪽을 고른다 - 그 프로젝트의 그 종류가
// 드물면 원장 전체를 읽는다(쓰기 잠금 아래에서). 이 범위는 그 프로젝트가 사람 차례에 들어간 횟수(동작은 그 진입 뒤의 횟수)라 작다.
const humanTurnEventsSQL = `SELECT id, payload FROM event WHERE project = ? AND kind = ? AND id >= ? ORDER BY id DESC`

// lastEventFor 는 이 프로젝트의 kind 이벤트 가운데 id 가 after 보다 크고 payload 의 item 이 itemID 인 것의 가장 큰 id 와 그
// payload 다(없으면 0). 늦은 것부터 읽어 그 항목의 첫 행에서 멈춘다.
func lastEventFor(ctx context.Context, q Reader, project, kind, itemID string, after int64) (int64, string, error) {
	rows, err := q.QueryContext(ctx, humanTurnEventsSQL, project, kind, after+1)
	if err != nil {
		return 0, "", fmt.Errorf("사람 차례 기록 조회 실패(project=%q item=%q kind=%s): %w", clip(project, 64), clip(itemID, 64), kind, err)
	}
	defer rows.Close()
	for rows.Next() {
		var id int64
		var payload string
		if err := rows.Scan(&id, &payload); err != nil {
			return 0, "", fmt.Errorf("사람 차례 기록 행 해석 실패: %w", err)
		}
		item, ok, err := payloadTopString(payload, "item")
		if err != nil {
			return 0, "", fmt.Errorf("사람 차례 기록 payload 해석 실패(id=%d): %w", id, err)
		}
		if ok && item == itemID {
			return id, payload, nil
		}
	}
	if err := rows.Err(); err != nil {
		return 0, "", fmt.Errorf("사람 차례 기록 순회 실패: %w", err)
	}
	return 0, "", nil
}

// carryHumanTurn 은 프로젝트를 옮긴 항목(이미 toProject 에 있다)의 사람 차례 세대를 새 프로젝트로 잇는다. 세대 기록은 이벤트의
// 프로젝트로 찾으므로(humanTurnOf) 옮긴 카드는 새 프로젝트에서 기록이 없다. 사람 차례인 카드면 새 프로젝트에 진입을 새로 남기고(세대가
// 바뀐다 - 옮기기 전에 본 표지는 낡는다), 옛 차례에 이미 남은 사람 동작이 있으면 그 뒤에 이어 남긴다(옮겼다고 이 차례의 고르기가
// 다시 열리지 않게).
func (t *Tx) carryHumanTurn(fromProject, itemID, toProject string) error {
	it, err := t.GetItem(toProject, itemID)
	if err != nil {
		return err
	}
	if !judge.InHumanTurn(it.Labels) {
		return nil
	}
	old, err := humanTurnOf(t.ctx, t.tx, fromProject, itemID)
	if err != nil {
		return err
	}
	if err := t.logHumanTurnEntry(toProject, itemID, nil, it.Labels); err != nil {
		return err
	}
	if old.Acted == "" {
		return nil
	}
	return t.RecordHumanAct(toProject, itemID, "", old.Acted)
}
