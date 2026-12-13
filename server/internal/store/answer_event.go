package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/kweiza/flightdeck/internal/judge"
)

// 채팅 답의 곁 기록 셋 - 엇갈림(item.answer_conflict) · 후보(item.answer_candidate) · 재확인(item.answer_reaffirm). 모두 사람 동작(/act)의
// 쓰기 Tx 안에서 insertEvent 로 남는다(커밋 뒤 예약 LogEvent 가 아니다 - 후보 · 재확인은 판정이 읽는 상태를 싣고, 예약은 쓰기 실패를 삼킨다).
//
// ★ 셋은 사람 동작 기록(EventItemHumanAct)이 **아니다**(재확인도 고르기 기록을 다시 만들지 않는다). 그래서 사람 차례 세대(humanTurnOf - 마지막 동작 · 고른 보기)와 물은 차례 경계
// (askedTurnOf)는 이 둘을 안 읽는다 - 엇갈림을 적어도 확정 값(turnChoice)은 그대로이고, 후보를 적어도 사람 상태 · 고른 보기가 안 바뀐다.
// ★ 「지금 후보」는 그 차례(사람 차례 진입 id - view.turn) 뒤의 마지막 후보 기록이다. 정정(새 차례)이 들어가면 앞 차례의 후보는 저절로 낡는다.
// 항목 키 색인(증분 042 의 event_answer_candidate_by_item)을 탄다 - 전역 쓰기 잠금 안의 읽기라 프로젝트 이력에 비례하지 않게.
const (
	EventItemAnswerConflict  = "item.answer_conflict"
	EventItemAnswerCandidate = "item.answer_candidate"
	EventItemAnswerReaffirm  = "item.answer_reaffirm"
)

// AnswerConflict 는 엇갈림 기록 하나다: 차례 Turn 에 이미 확정된 값(Kept · 그 출처 KeptVia · 채팅이면 KeptCC)을 그대로 두고, 늦게 온 다른
// 답(Late · 출처 LateVia · 채팅이면 LateMachine · LateCC)과 가린 인용(Quote)을 남긴다.
type AnswerConflict struct {
	Turn                int64
	Kept, KeptVia       string
	KeptCC              string
	Late, LateVia       string
	LateMachine, LateCC string
	Quote               string
}

// RecordAnswerConflict 는 엇갈림 기록 한 줄을 이 Tx 에 넣는다.
func (t *Tx) RecordAnswerConflict(project, itemID, session string, c AnswerConflict, at time.Time) error {
	body, err := humanTurnPayload(itemID, map[string]any{"turn": c.Turn, "kept": c.Kept, "kept_via": c.KeptVia, "kept_cc": c.KeptCC,
		"late": c.Late, "late_via": c.LateVia, "late_machine": c.LateMachine, "late_cc": c.LateCC, "quote": c.Quote})
	if err != nil {
		return err
	}
	return t.insertEvent(at, project, session, EventItemAnswerConflict, body)
}

// AnswerCandidate 는 후보 기록 하나다: 차례 Turn · 세대 Mark 에서 대화(Machine, CC)의 순번 Seq 답이 보기 Choice 를 가리킨다고 본 후보와 그
// 후보 토큰(ID - judge.CandidateTokenOK 꼴, 비밀이 아니라 확인 줄과 맞대는 이름표다)이다.
type AnswerCandidate struct {
	Turn, Mark  int64
	ID          string
	Choice      string
	Machine, CC string
	Seq         int64
	Quote       string
}

// RecordAnswerCandidate 는 후보 기록 한 줄을 이 Tx 에 넣는다 - 그 차례의 「지금 후보」를 덮는다(CurrentCandidate).
func (t *Tx) RecordAnswerCandidate(project, itemID, session string, c AnswerCandidate, at time.Time) error {
	if !judge.CandidateTokenOK(c.ID) {
		return fmt.Errorf("후보 토큰 꼴이 아니다(project=%q item=%q)", clip(project, 64), clip(itemID, 64))
	}
	body, err := humanTurnPayload(itemID, map[string]any{"turn": c.Turn, "mark": c.Mark, "token": c.ID, "choice": c.Choice,
		"machine": c.Machine, "cc": c.CC, "seq": c.Seq, "quote": c.Quote})
	if err != nil {
		return err
	}
	return t.insertEvent(at, project, session, EventItemAnswerCandidate, body)
}

// currentCandidateSQL 은 카드의 차례 진입 id 뒤 마지막 후보 기록이다(event_answer_candidate_by_item 의 범위 끝 한 행 - kind 는 글자 그대로,
// 023 의 ★).
const currentCandidateSQL = `SELECT payload, at FROM event
	WHERE project = ? AND kind = 'item.answer_candidate' AND (payload::json ->> 'item') = ? AND id > ?
	ORDER BY id DESC LIMIT 1`

// CurrentCandidate 는 카드의 차례 turn(사람 차례 진입 id) 뒤의 마지막 후보 토큰이다. 없으면 빈 글이다. 기록의 토큰 칸을 못 읽으면 빈 글이다 -
// 못 읽은 후보로 승격을 세우지 않는다(요청의 토큰과 맞지 않아 candidate_stale 로 접힌다). 읽기 오류는 오류다.
func (t *Tx) CurrentCandidate(project, itemID string, turn int64) (string, error) {
	c, err := currentCandidateIn(t.ctx, t.tx, project, itemID, turn)
	if err != nil || c == nil {
		return "", err
	}
	return c.Token, nil
}

// CandidateFact 는 보드가 그리는 카드의 「지금 후보」다: 토큰(확인 줄 · [이대로 확정]이 싣는 이름표 - 비밀이 아니다), 후보 보기(고른 답의
// 열쇠 - board.ChoiceKey), 가린 인용, 때. 어느 대화가 남겼는지(기계 · cc)는 싣지 않는다.
type CandidateFact struct {
	Token  string    `json:"token"`
	Choice string    `json:"choice"`
	Quote  string    `json:"quote"`
	At     time.Time `json:"at"`
}

// currentCandidateIn 은 카드의 차례 turn 뒤 마지막 후보 기록이다(사람 동작의 대조 · 보드의 그림이 같은 문장 · 같은 판정). 없거나 토큰 칸을
// 못 읽으면 nil 이다. 읽기 오류는 오류다.
func currentCandidateIn(ctx context.Context, r Reader, project, itemID string, turn int64) (*CandidateFact, error) {
	var payload, at string
	switch err := r.QueryRowContext(ctx, currentCandidateSQL, project, itemID, turn).Scan(&payload, &at); {
	case errors.Is(err, sql.ErrNoRows):
		return nil, nil
	case err != nil:
		return nil, fmt.Errorf("지금 후보 조회 실패(project=%q item=%q): %w", clip(project, 64), clip(itemID, 64), err)
	}
	tok, ok, err := payloadTopString(payload, "token")
	if err != nil || !ok || !judge.CandidateTokenOK(tok) {
		return nil, nil
	}
	c := &CandidateFact{Token: tok}
	c.Choice, _, _ = payloadTopString(payload, "choice")
	c.Quote, _, _ = payloadTopString(payload, "quote")
	c.At, _ = parseStamp(at)
	return c, nil
}

// ConflictFact 는 보드가 그리는 카드의 「답 엇갈림」이다: 이미 확정된 값과 그 출처, 늦게 온 다른 답과 그 출처, 가린 인용, 때. 대화 좌표(기계 ·
// cc)는 싣지 않는다.
type ConflictFact struct {
	Kept    string    `json:"kept"`
	KeptVia string    `json:"kept_via"`
	Late    string    `json:"late"`
	LateVia string    `json:"late_via"`
	Quote   string    `json:"quote"`
	At      time.Time `json:"at"`
}

// answerConflictSQL 은 카드의 차례 진입 id 뒤 마지막 엇갈림 기록이다(증분 045 의 event_answer_conflict_by_item 범위 끝 한 행 - kind 는 글자
// 그대로). 정정(새 차례 진입)이 들어가면 앞 차례의 엇갈림은 범위 밖이 된다.
const answerConflictSQL = `SELECT at, payload FROM event
	WHERE project = ? AND kind = 'item.answer_conflict' AND (payload::json ->> 'item') = ? AND id > ?
	ORDER BY id DESC LIMIT 1`

// AnswerFacts 는 카드 상세의 채팅 답 칸이다(지금 차례의 후보 · 엇갈림 - 없으면 null).
type AnswerFacts struct {
	Candidate *CandidateFact `json:"candidate"`
	Conflict  *ConflictFact  `json:"conflict"`
}

// AnswerFactsOf 는 카드의 차례 turn(사람 차례 진입 id - 상세 표지의 view.turn) 뒤의 후보 · 엇갈림이다. turn 이 0 이면(차례 없음) 둘 다 없다.
// 읽기 오류는 오류다(화면은 「못 읽음」 - 「없음」이 아니다).
func (s *Store) AnswerFactsOf(ctx context.Context, project, itemID string, turn int64) (AnswerFacts, error) {
	var out AnswerFacts
	if turn <= 0 {
		return out, nil
	}
	c, err := currentCandidateIn(ctx, s.db, project, itemID, turn)
	if err != nil {
		return AnswerFacts{}, err
	}
	out.Candidate = c
	var at, payload string
	switch err := s.db.QueryRowContext(ctx, answerConflictSQL, project, itemID, turn).Scan(&at, &payload); {
	case errors.Is(err, sql.ErrNoRows):
	case err != nil:
		return AnswerFacts{}, fmt.Errorf("답 엇갈림 조회 실패(project=%q item=%q): %w", clip(project, 64), clip(itemID, 64), err)
	default:
		var p struct {
			Kept    string `json:"kept"`
			KeptVia string `json:"kept_via"`
			Late    string `json:"late"`
			LateVia string `json:"late_via"`
			Quote   string `json:"quote"`
		}
		if json.Unmarshal([]byte(payload), &p) == nil && p.Late != "" {
			f := &ConflictFact{Kept: p.Kept, KeptVia: p.KeptVia, Late: p.Late, LateVia: p.LateVia, Quote: p.Quote}
			f.At, _ = parseStamp(at)
			out.Conflict = f
		}
	}
	return out, nil
}

// EventSessionPromptHead 는 사람이 친 프롬프트 앞부분 한 줄이다(보드 세션 카드의 「최근 소유자 지시」). 세션 신호(session.beat - 같은 종류의
// 마지막 시각만 덮는다)와 따로 둔 사건이라 재개 · /clear 뒤에도 대화(cc)마다 섞이지 않는다.
const EventSessionPromptHead = "session.prompt_head"

// RecordPromptHead 는 프롬프트 앞부분 한 줄을 이 Tx 에 넣는다(prompt 신호와 같은 Tx). cc 는 세션 행의 지금 대화, seq 는 그 대화의 접수
// 순번, head 는 부른 쪽이 가린 뒤 자른 조각이다.
func (t *Tx) RecordPromptHead(project, session, cc string, seq int64, head string, at time.Time) error {
	body, err := json.Marshal(map[string]any{"cc": cc, "seq": seq, "head": head})
	if err != nil {
		return fmt.Errorf("프롬프트 머리 직렬화 실패: %w", err)
	}
	return t.insertEvent(at, project, session, EventSessionPromptHead, string(body))
}

// AnswerReaffirm 은 재확인 기록 하나다: 차례 Turn 에 이미 고른 값과 같은 답을 대화(Machine, CC)가 순번 Seq 로 다시 말했다. 확정 값 · 사람
// 상태는 그대로이고, 그 대화의 마지막 답 순번만 앞으로 간다 - 늦게 닿은 앞선 순번의 다른 답이 이 말을 뒤집지 않게(나중 말이 이긴다).
type AnswerReaffirm struct {
	Turn        int64
	Machine, CC string
	Seq         int64
}

// RecordAnswerReaffirm 은 재확인 기록 한 줄을 이 Tx 에 넣는다.
func (t *Tx) RecordAnswerReaffirm(project, itemID, session string, r AnswerReaffirm, at time.Time) error {
	body, err := humanTurnPayload(itemID, map[string]any{"turn": r.Turn, "machine": r.Machine, "cc": r.CC, "seq": r.Seq})
	if err != nil {
		return err
	}
	return t.insertEvent(at, project, session, EventItemAnswerReaffirm, body)
}

// lastReaffirmSQL 은 카드의 차례 진입 id 뒤 그 대화(기계, cc)의 재확인 기록 가운데 가장 큰 순번이다(kind 는 글자 그대로). 항목 키 색인
// (증분 044 의 event_answer_reaffirm_by_item)을 (project, 항목, id > 차례 진입) 범위로 탄다 - 전역 쓰기 잠금 안의 읽기라 프로젝트 이력에
// 비례하지 않게. 훑는 것은 그 카드 그 차례의 재확인 기록뿐이다.
const lastReaffirmSQL = `SELECT COALESCE(MAX((payload::json ->> 'seq')::bigint), 0) FROM event
	WHERE project = ? AND kind = 'item.answer_reaffirm' AND (payload::json ->> 'item') = ? AND id > ?
	AND (payload::json ->> 'machine') = ? AND (payload::json ->> 'cc') = ?`

// LastReaffirmSeq 는 카드의 차례 turn(사람 차례 진입 id) 뒤 대화(machine, cc)의 재확인 순번 최댓값이다(없으면 0). 읽기 오류는 오류다.
func (t *Tx) LastReaffirmSeq(project, itemID string, turn int64, machine, cc string) (int64, error) {
	var seq int64
	if err := t.tx.QueryRowContext(t.ctx, lastReaffirmSQL, project, itemID, turn, machine, cc).Scan(&seq); err != nil {
		return 0, fmt.Errorf("재확인 순번 조회 실패(project=%q item=%q): %w", clip(project, 64), clip(itemID, 64), err)
	}
	return seq, nil
}
