package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/kweiza/flightdeck/internal/board"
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
	return t.recordHumanActAt(time.Now(), false, project, itemID, judgmentID, act)
}

// recordHumanActAt 은 RecordHumanAct 의 몸이다(기록 시각 at). 이동의 잇기(carryHumanTurn)가 옛 기록의 시각을 그대로 싣는다 - 차례의
// 순서는 event.id 이고 시각은 「그 동작이 언제였나」(back_at)만 말한다. atUnknown 이면 at 은 옛 시각을 못 읽어 대신 넣은 하한이다 -
// payload 의 at_unknown 이 그 사실을 행에 남긴다(「기록 없음」으로 넣은 하한과 가른다).
func (t *Tx) recordHumanActAt(at time.Time, atUnknown bool, project, itemID, judgmentID, act string) error {
	fields := map[string]any{"judgment": judgmentID, "mode": act}
	if atUnknown {
		fields["at_unknown"] = true
	}
	body, err := humanTurnPayload(itemID, fields)
	if err != nil {
		return err
	}
	return t.insertEvent(at, project, "", EventItemHumanAct, body)
}

// HumanTurn 은 쓰기 트랜잭션 안에서 읽은 항목의 사람 차례 세대다(잠금 아래의 재판정).
func (t *Tx) HumanTurn(project, itemID string) (model.HumanTurn, error) {
	return humanTurnOf(t.ctx, t.tx, project, itemID)
}

// humanTurnOf 는 HumanTurn 의 몸이다(읽는 면 q - ReadTx 스냅숏도 같은 판정으로 읽는다). 그 항목의 마지막 진입 기록, 그 뒤의 마지막
// 동작 기록, 그 기록이 가리키는 노트(고른 보기 - model.HumanTurn.Note)를 읽는다.
//
// ★ 항목 키로 바로 찾는다(증분 023 의 event_human_turn_by_item - (project, kind, payload 의 item, id)). 문장마다 그 항목의 행 범위
// 끝 하나만 읽는다 - 프로젝트의 진입 · 동작 이력이 길어도 쓰기 잠금을 쥐는 시간이 그것에 비례하지 않는다.
//
// ★ 배포 전 카드(세대 0 - 진입 기록이 없다)에 동작 기록도 없으면 「기록 없음」을 「안 골랐다」로 확정하지 않는다: 세션 없는 고르기
// 노트가 하나라도 걸려 있으면 그 노트로 「이미 골랐다」고 본다(legacyChoiceNote). 그 노트가 이 차례의 것인지 지난 차례의 것인지
// 가를 기록이 없어서다 - 옛 보드가 노트만 쓰고 꼬리표에서 실패한 채 배포되면 같은 차례에 두 번째 고르기가 들어간다. 명시적으로
// 다시 물으면(진입 기록이 생긴다) 세대가 0 이 아니게 돼 고를 수 있다.
func humanTurnOf(ctx context.Context, q Reader, project, itemID string) (model.HumanTurn, error) {
	out, _, err := humanTurnRecords(ctx, q, project, itemID)
	return out, err
}

// humanTurnStamps 는 사람 차례 두 기록(마지막 진입 · 그 뒤 마지막 동작)의 시각 원문이다(기록이 없으면 NULL). 세대 판정은 시각을 안
// 보므로 해석은 쓰는 쪽(carryHumanTurn)만 한다(backAt) - 시각 칸이 망가져도 고르기 · 했어의 세대 판정은 선다.
type humanTurnStamps struct{ entry, act sql.NullString }

// found 는 두 기록 중 하나라도 있는가다.
func (s humanTurnStamps) found() bool { return s.entry.Valid || s.act.Valid }

// backAt 은 이 기록들로 읽는 「돌아간 때」다 - 마지막 동작, 없으면 마지막 진입, 둘 다 없으면 born(카드 생성 시각)이다. 앞 것은 뒤 것의
// 뒤에 오므로 사슬의 어느 고리든 돌아간 때의 하한이다(칸반 back_at 의 대체 - service.humanTurnTimes 와 같은 사슬). 있는 기록의 시각을
// 못 읽으면(recordTime 오류 - 빈 시각 · 망가진 글) 그 고리를 건너뛰고 다음 하한으로 가며 unknown 을 세운다: 시각은 경계(event.id)가
// 아니라 표시에만 쓰이므로 그 때문에 이동을 거절하지 않고, 「기록 없음」으로 고른 하한과 「못 읽음」으로 고른 하한을 가른다. 순수 함수다.
func (s humanTurnStamps) backAt(born time.Time) (at time.Time, unknown bool) {
	for _, ns := range []sql.NullString{s.act, s.entry} {
		t, err := recordTime(ns)
		switch {
		case err != nil:
			unknown = true
		case !t.IsZero():
			return t, unknown
		}
	}
	return born, unknown
}

// humanTurnRecords 는 humanTurnOf 의 몸이다 - 세대와 함께 그 두 기록의 시각 원문(humanTurnStamps)을 낸다. 이동의 잇기(carryHumanTurn)가
// 옛 시각을 새 프로젝트로 옮기는 데 쓴다(쓰기 Tx 의 원장 칸 관문을 지나는 한 항목 문장 둘 - 묶음 문장이 아니다).
func humanTurnRecords(ctx context.Context, q Reader, project, itemID string) (model.HumanTurn, humanTurnStamps, error) {
	var out model.HumanTurn
	var at humanTurnStamps
	fail := func(what string, err error) (model.HumanTurn, humanTurnStamps, error) {
		return model.HumanTurn{}, humanTurnStamps{}, fmt.Errorf("사람 차례 %s 조회 실패(project=%q item=%q): %w", what, clip(project, 64), clip(itemID, 64), err)
	}
	if err := q.QueryRowContext(ctx, humanTurnEntrySQL, project, itemID).Scan(&out.Turn, &at.entry); err != nil && !errors.Is(err, sql.ErrNoRows) {
		return fail("진입 기록", err)
	}
	var payload string
	switch err := q.QueryRowContext(ctx, humanTurnActSQL, project, itemID, out.Turn).Scan(&payload, &at.act); {
	case errors.Is(err, sql.ErrNoRows):
		if out.Turn != 0 {
			return out, at, nil
		}
		note, err := legacyChoiceNote(ctx, q, project, itemID)
		if err != nil || note == nil {
			return out, at, err
		}
		out.Acted, out.Note = board.ActChoose, note
		return out, at, nil
	case err != nil:
		return fail("동작 기록", err)
	}
	out.Acted = model.HumanActCarried // 동작 이름을 못 읽은 기록도 「남았다」다 - 차례를 다시 열지 않는 쪽으로 접는다
	if mode, ok, _ := payloadTopString(payload, "mode"); ok && mode != "" {
		out.Acted = mode
	}
	id, ok, _ := payloadTopString(payload, "judgment")
	if !ok || id == "" {
		return out, at, nil // 노트 없이 이어 남긴 기록이다 - 고른 보기를 모른다
	}
	j, err := scanJudgment(q.QueryRowContext(ctx, `SELECT `+judgmentCols+` FROM judgment WHERE id = ?`, id))
	switch {
	case errors.Is(err, sql.ErrNoRows):
		return out, at, nil
	case err != nil:
		return fail("동작 노트", err)
	}
	out.Note = &j
	return out, at, nil
}

// humanTurnEntrySQL · humanTurnActSQL 은 그 항목의 마지막 진입 기록(id)과, 진입 id 뒤의 마지막 동작 기록(payload)이다.
// event_human_turn_by_item 의 범위 끝 한 행을 읽는다(TestEventPlanStatementsHoldTheirPlan 이 일반 계획으로 잰다).
//
// ★ kind 는 글자 그대로 적는다 - 부분 인덱스(그 두 종류만)라 kind = $n 이면 일반 계획이 인덱스의 조건을 증명하지 못한다(023 의 ★).
// 항목 식(payload::json ->> 'item')도 인덱스의 식과 글자까지 같아야 그 인덱스를 탄다.
const (
	humanTurnEntrySQL = `SELECT id, at FROM event
		WHERE project = ? AND kind = 'item.human_turn' AND (payload::json ->> 'item') = ?
		ORDER BY id DESC LIMIT 1`
	humanTurnActSQL = `SELECT payload, at FROM event
		WHERE project = ? AND kind = 'item.human_act' AND (payload::json ->> 'item') = ? AND id > ?
		ORDER BY id DESC LIMIT 1`
)

// legacyChoiceNote 는 항목에 걸린 세션 없는 고르기 노트 가운데 가장 늦은 것이다(없으면 nil). 배포 전 카드의 접기(humanTurnOf)만
// 부른다. 꼴은 board.HumanNoteAct 의 고르기와 같다(제목 · 본문 머리 둘 다, 세션 없음). 항목 링크(judgment_link_by_target)로
// 그 항목의 판단만 읽는다.
func legacyChoiceNote(ctx context.Context, q Reader, project, itemID string) (*model.Judgment, error) {
	j, err := scanJudgment(q.QueryRowContext(ctx,
		`SELECT `+judgmentCols+`
		   FROM judgment j JOIN judgment_link jl ON jl.judgment_id = j.id
		  WHERE COALESCE(jl.target_project, j.project) = ?
		    AND jl.target_kind = 'item' AND jl.target_id = ?
		    AND j.session_id IS NULL AND starts_with(j.title, ?) AND starts_with(j.body, ?)
		  ORDER BY j.at DESC, j.id DESC LIMIT 1`,
		project, itemID, board.NoteTitle(board.ChoicePrefix), board.ChoicePrefix))
	switch {
	case errors.Is(err, sql.ErrNoRows):
		return nil, nil
	case err != nil:
		return nil, fmt.Errorf("배포 전 고르기 노트 조회 실패(project=%q item=%q): %w", clip(project, 64), clip(itemID, 64), err)
	}
	return &j, nil
}

// carryHumanTurn 은 프로젝트를 옮긴 항목(이미 toProject 에 있다)의 사람 차례 기록을 새 프로젝트로 잇는다. 세대 기록은 이벤트의
// 프로젝트로 찾으므로(humanTurnOf · readLastHumanTurns) 옮긴 카드는 새 프로젝트에서 자기 기록이 없고, 새 프로젝트에 같은 id 로 살다
// 떠난 옛 카드의 기록이 남아 있을 수 있다. 그래서 이동이 남긴 기록이 새 프로젝트에서 이 카드 세대의 경계다(id 순 - 그 앞 기록은 이
// 카드의 것이 아니다):
//
//   - 사람 차례인 카드면 새 프로젝트에 진입을 새로 남긴다(세대가 바뀐다 - 옮기기 전에 본 표지는 낡는다).
//   - 옛 차례에 이미 남은 사람 동작이 있으면 그 뒤에 이어 남긴다(옮겼다고 이 차례의 고르기가 다시 열리지 않게). 시각은 옛 동작의
//     시각이다(돌아간 때 back_at 을 잃지 않는다).
//   - 사람 차례가 아니고 옛 동작도 없는데 옛 프로젝트에 진입 기록이 있거나 새 프로젝트에 같은 id 의 옛 기록이 있으면, 이어 남긴
//     동작(이름 모름 - model.HumanActCarried) 하나로 경계를 긋는다. 시각은 옛 프로젝트에서 읽던 back_at 의 재료(마지막 진입, 없으면
//     카드 생성 시각 - 기록 없는 대체와 같은 하한)다 - 새 프로젝트의 남의 기록 시각을 채택하지 않는다.
//
// 옛 기록의 시각을 못 읽어도 이동은 선다(humanTurnStamps.backAt - 다음 하한으로 가고 이어 남긴 기록에 at_unknown 을 단다). 경계는
// 이 기록의 id 이지 시각이 아니다.
func (t *Tx) carryHumanTurn(fromProject, itemID, toProject string) error {
	it, err := t.GetItem(toProject, itemID)
	if err != nil {
		return err
	}
	old, oldAt, err := humanTurnRecords(t.ctx, t.tx, fromProject, itemID)
	if err != nil {
		return err
	}
	_, stale, err := humanTurnRecords(t.ctx, t.tx, toProject, itemID)
	if err != nil {
		return err
	}
	human := judge.InHumanTurn(it.Labels)
	if human {
		if err := t.logHumanTurnEntry(toProject, itemID, nil, it.Labels); err != nil {
			return err
		}
	}
	if old.Acted == "" && (human || !oldAt.found() && !stale.found()) {
		return nil // 이을 동작이 없고, 진입이 경계이거나 끊을 옛 기록 · 옮길 옛 시각이 없다
	}
	act, note := old.Acted, ""
	if act == "" {
		act = model.HumanActCarried
	}
	if old.Note != nil {
		note = old.Note.ID // 이긴 노트를 그대로 가리킨다 - 옮긴 뒤에도 고른 보기가 같다
	}
	at, unknown := oldAt.backAt(it.CreatedAt)
	return t.recordHumanActAt(at, unknown, toProject, itemID, note, act)
}
