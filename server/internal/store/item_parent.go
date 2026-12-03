package store

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"time"

	"github.com/kweiza/flightdeck/internal/auth"
	"github.com/kweiza/flightdeck/internal/judge"
	"github.com/kweiza/flightdeck/internal/model"
)

// 항목의 부모 칸(증분 027 - item.parent_project · item.parent_id)을 읽고 쓰는 자리다.
//
// ★ 칸의 뜻은 증분 SQL(pg/027_item_parent.sql)이 정본이다: 부모 id 가 NULL 이면 부모가 없고, 부모 프로젝트가 NULL 이면 자식과 같은
// 프로젝트다. 부모 좌표는 늘 COALESCE(parent_project, project) · parent_id 로 읽는다.
//
// ★ 두 칸에 걸친 짝 규칙(부모 프로젝트만 찬 행 없음 · 자기 프로젝트를 명시하지 않음)은 CHECK 가 없어 **쓰는 문장 하나**(putParentSQL)와
// 짝 인코더 하나(encodeParent)가 지킨다. 부모 쓰기(SetParent) · 이동(MoveItem) · 프로젝트 지우기의 낡은 참조 비우기가 모두 이 둘을
// 지난다 - 소스에서 부모 칸을 쓰는 문장이 이 파일 밖에 없는지는 시험이 잰다.

// itemChildrenWhere 는 부모 좌표 하나를 가리키는 자식 행(item)의 거름이다. 자리표시는 둘이고 순서는 **부모 id, 부모 프로젝트**다.
// 자식 있음 · 자식 셈 · 자식 목록 · 이동의 역조회가 모두 이 꼴로 찾는다.
//
// ★ 왜 이 꼴인가: 색인 item_by_parent 의 앞 칸이 parent_id 다. `parent_id = ?` 가 범위 조건이라 같은 id 를 가리키는 행(여러
// 프로젝트의 동명 부모를 가리키는 자식들)만 읽고, 프로젝트는 그 행들에서 거른다 - 프로젝트의 항목 이력을 훑지 않는다(전역 쓰기 잠금
// 아래의 조회다). `parent_id = ?` 는 부분 색인의 조건(parent_id IS NOT NULL)을 함의하므로 일반 계획에서도 그 색인을 탈 수 있다.
// 그 계획과 실제로 읽은 행 수는 item_parent_schema_test.go 가 잰다 - 거름을 바꾸면 그 시험을 같은 꼴로 옮겨라.
const itemChildrenWhere = `parent_id = ? AND COALESCE(parent_project, project) = ?`

// EventItemParent 는 항목의 부모를 바꾼 기록이다(item · before · after · via · 있으면 flattened_from · 행위자). 부모 칸 쓰기와 **같은
// 트랜잭션**의 INSERT 다 - 바뀐 경우에만 하나, unchanged 는 0. 좌표는 {project, item} 꼴이고 before 는 자르지 않는다(되돌리는 쪽이
// 그 값으로 되쓴다). 이벤트 프로젝트는 자식 프로젝트다.
const EventItemParent = "item.parent"

// EventItemFollowupParentSkipped 는 finish 가 후속 하나의 기본 부모를 건너뛴 기록이다(item · code · why). 후속 자체는 만들었다 · 이었다.
// 그 후속을 만든 · 이은 것과 **같은 트랜잭션**의 INSERT 다(RecordFollowupParentSkipped) - 되감기면 함께 사라지고 커밋되면 반드시 있다.
// 예약 이벤트(Tx.LogEvent)로 두면 묶음이 롤백돼도 「건너뛰었다」만 원장에 남고, 커밋 뒤 따로 넣다 실패하면 성공한 마무리의 건너뛰기가 없다.
const EventItemFollowupParentSkipped = "item.followup_parent_skipped"

// RecordFollowupParentSkipped 는 후속 child 의 기본 부모를 건너뛴 기록을 같은 트랜잭션에 넣는다(EventItemFollowupParentSkipped). 이벤트
// 프로젝트는 후속의 프로젝트다.
func (t *Tx) RecordFollowupParentSkipped(child model.ItemRef, sessionID, code, why string) error {
	body, err := json.Marshal(markTxOutcome(map[string]any{"item": child.Item, "code": code, "why": why}, true))
	if err != nil {
		return fmt.Errorf("부모 건너뛰기 기록 직렬화 실패: %w", err)
	}
	if err := t.insertEvent(time.Now(), child.Project, sessionID, EventItemFollowupParentSkipped, string(body)); err != nil {
		return fmt.Errorf("부모 건너뛰기 기록 넣기 실패(project=%q id=%q): %w", clip(child.Project, 64), clip(child.Item, 64), err)
	}
	return nil
}

// putParentSQL 은 부모 칸 두 개를 함께 쓰는 유일한 문장이다(인자: 부모 프로젝트 · 부모 id · 자식 프로젝트 · 자식 id - encodeParent 의
// 두 값을 그대로 싣는다).
const putParentSQL = `UPDATE item SET parent_project = ?, parent_id = ? WHERE project = ? AND id = ?`

// encodeParent 는 자식 프로젝트 childProject 의 부모 좌표 p 를 두 칸 값으로 접는 짝 인코더다: 부모가 없으면 둘 다 NULL, 같은 프로젝트면
// 부모 프로젝트 NULL(item_after.dep_project 와 같은 관례 - 같은 사실을 두 표기로 안 적는다), 그 밖은 둘 다 찬다.
func encodeParent(childProject string, p *model.ItemRef) (project, id sql.NullString) {
	if p == nil {
		return sql.NullString{}, sql.NullString{}
	}
	id = sql.NullString{String: p.Item, Valid: true}
	if p.Project != childProject {
		project = sql.NullString{String: p.Project, Valid: true}
	}
	return project, id
}

// decodeParent 는 두 칸 값을 부모 좌표로 편다(부모 프로젝트가 NULL 이면 자식 프로젝트). 부모 id 가 NULL 이면 부모가 없다 - 부모
// 프로젝트만 찬 반쪽 행도 부모 없음으로 읽는다(그 행은 parentCellsCanonical 이 거짓이라 떼기가 두 칸을 비운다).
func decodeParent(childProject string, project, id sql.NullString) *model.ItemRef {
	if !id.Valid {
		return nil
	}
	p := &model.ItemRef{Project: childProject, Item: id.String}
	if project.Valid {
		p.Project = project.String
	}
	return p
}

// putParent 는 자식 child 의 부모 칸을 p 의 정규 표기로 쓴다(nil 이면 두 칸을 함께 비운다). 판정은 부른 쪽이 이미 했다.
func (t *Tx) putParent(child model.ItemRef, p *model.ItemRef) error {
	pp, pid := encodeParent(child.Project, p)
	res, err := t.tx.ExecContext(t.ctx, putParentSQL, pp, pid, child.Project, child.Item)
	if err != nil {
		return writeErr(err, writeTarget{Target: TargetItem, Project: child.Project, ID: child.Item},
			"항목 부모 갱신 실패(project=%q id=%q)", clip(child.Project, 64), clip(child.Item, 64))
	}
	return affectedOne(res, NFItem, child.Project, child.Item)
}

// parentRow 는 항목 하나의 부모 칸 읽기다: 있나 · 부모 좌표 · 저장 표기가 정규형인가(encodeParent 와 같은가).
type parentRow struct {
	Found     bool
	Parent    *model.ItemRef
	Canonical bool
}

func (t *Tx) parentRowOf(ref model.ItemRef) (parentRow, error) {
	var pp, pid sql.NullString
	err := t.tx.QueryRowContext(t.ctx, `SELECT parent_project, parent_id FROM item WHERE project = ? AND id = ?`,
		ref.Project, ref.Item).Scan(&pp, &pid)
	if errors.Is(err, sql.ErrNoRows) {
		return parentRow{}, nil
	}
	if err != nil {
		return parentRow{}, fmt.Errorf("항목 부모 조회 실패(project=%q id=%q): %w", clip(ref.Project, 64), clip(ref.Item, 64), err)
	}
	r := parentRow{Found: true, Parent: decodeParent(ref.Project, pp, pid)}
	wp, wid := encodeParent(ref.Project, r.Parent)
	r.Canonical = wp == pp && wid == pid
	return r, nil
}

// childrenOf 는 부모 좌표 p 를 가리키는 항목(상태 무관)이다. 정렬은 프로젝트 · id 다(거절 문구 · 다시 쓰기 순서가 같은 입력에 같다).
func (t *Tx) childrenOf(p model.ItemRef) ([]model.ItemRef, error) {
	out := []model.ItemRef{}
	err := eachRow(t.ctx, t.tx, `SELECT project, id FROM item WHERE `+itemChildrenWhere+` ORDER BY project, id`,
		[]any{p.Item, p.Project}, "자식 항목", func(r *rowSet) error {
			var c model.ItemRef
			if err := r.Scan(&c.Project, &c.Item); err != nil {
				return err
			}
			out = append(out, c)
			return nil
		})
	return out, err
}

// childCount 는 부모 좌표 p 를 가리키는 항목 수다(상태 무관 - 닫힌 자식도 한 단계 규칙에 든다).
func (t *Tx) childCount(p model.ItemRef) (int, error) {
	var n int
	if err := t.tx.QueryRowContext(t.ctx, `SELECT count(*) FROM item WHERE `+itemChildrenWhere, p.Item, p.Project).Scan(&n); err != nil {
		return 0, fmt.Errorf("자식 수 조회 실패(project=%q id=%q): %w", clip(p.Project, 64), clip(p.Item, 64), err)
	}
	return n, nil
}

// rosterIn 은 프로젝트 쪽 워크스페이스 명부를 이 트랜잭션에서 다시 읽은 판정 표현이다.
func (t *Tx) rosterIn(project string) (judge.Roster, error) {
	root, members, err := t.WorkspaceRoster(project)
	if err != nil {
		return judge.Roster{}, err
	}
	return judge.RosterOf(root, members), nil
}

// writeParent 는 판정을 지난 부모 쓰기 하나다: 칸 쓰기와 item.parent 이벤트를 같은 트랜잭션에 넣는다. payload 에는 부른 쪽의 칸(via ·
// 행위자 …)이 있고 item · before · after 는 여기서 채운다.
func (t *Tx) writeParent(child model.ItemRef, before, after *model.ItemRef, sessionID string, payload map[string]any) error {
	if err := t.putParent(child, after); err != nil {
		return err
	}
	payload["item"], payload["before"], payload["after"] = child.Item, before, after
	body, err := json.Marshal(markTxOutcome(payload, true))
	if err != nil {
		return fmt.Errorf("부모 기록 직렬화 실패: %w", err)
	}
	if err := t.insertEvent(time.Now(), child.Project, sessionID, EventItemParent, string(body)); err != nil {
		return fmt.Errorf("부모 기록 넣기 실패(project=%q id=%q): %w", clip(child.Project, 64), clip(child.Item, 64), err)
	}
	return nil
}

// ParentWrite 는 부모 쓰기 한 번의 요청이다(입구 - add · finish 후속 · 사람 라우트 · backfill - 이 모두 이것으로 Tx.SetParent 를 부른다).
type ParentWrite struct {
	Child  model.ItemRef
	Parent *model.ItemRef // nil 이면 떼기
	// Via 는 어느 입구인가다(add · followup · followup_link · session · cli · web · backfill). 비면 거절한다.
	Via string
	// Actor 는 쓰기 주체다 - 이 트랜잭션에서 RequireActor 로 다시 잰다(철회 · 꺼짐이면 auth.ErrActorGone 그대로, Permit 의 거절도 그대로).
	Actor   Actor
	Claimed string // 요청 본문이 적은 자기 신고 이름(claimed_actor 로만 남는다)
	// SessionID 는 이 쓰기를 부른 세션이다(비면 세션 없는 쓰기). 있으면 원장에 있어야 하고(없으면 NFSession 404), SessionPermit 이 지금
	// 주체가 그 세션 몫을 쓸 수 있다고 해야 하며, 자식 프로젝트가 그 세션 쪽 워크스페이스 안이어야 한다(ParentGateError).
	SessionID string
	// SessionPermit 은 세션 몫 인가다(service 는 CanActOnSession 을 꽂는다). SessionID 가 있는데 nil 이면 거절한다(닫힌 쪽).
	SessionPermit func(now auth.Principal, sess model.Session) error
	At            time.Time // 주체 판정 시각(비면 지금)
	// KeepParent 면 자식에게 이미 부모(부모 id)가 있을 때 쓰지 않고 그대로 둔다 - 판정도 하지 않는다(Unchanged, Before = After = 지금
	// 부모). 기존 부모를 덮지 않는 입구(finish 가 이은 후속, via followup_link)가 쓴다. 「지금 부모가 없음」은 쓰기와 같은 트랜잭션에서
	// 읽은 값이다 - 잠금 밖에서 본 값으로 고르면 그사이 남이 붙인 부모를 덮는다. 쓰는 쪽 관문(주체 · 세션)은 그대로 먼저 지난다.
	KeepParent bool
	// Expect 는 있을 때만 자식이 원장에 있고 unchanged 가 아니면 판정 거절보다 먼저 · 쓰기 전에 지금 부모(같은 트랜잭션에서 다시 읽은
	// 전체 좌표, 없으면 nil)로 부른다 - 거절이면 그 오류 그대로(원장 변화 0). 부른 쪽이 본 부모와 지금 부모를 맞대는 조건부 쓰기(사람
	// 라우트의 expected_parent)다. 이미 원하는 끝 상태면(unchanged - 펴진 최종 부모로 잰다) 부르지 않는다: 원장이 이미 그 요청을 이뤘다.
	Expect func(current *model.ItemRef) error
}

// ParentResult 는 부모 쓰기의 결과다. After 는 쓴 뒤 같은 트랜잭션에서 다시 읽은 행의 부모다(unchanged 면 지금 부모).
type ParentResult struct {
	Child         model.ItemRef  `json:"child"`
	Before        *model.ItemRef `json:"before"`
	After         *model.ItemRef `json:"after"`
	FlattenedFrom *model.ItemRef `json:"flattened_from,omitempty"`
	Unchanged     bool           `json:"unchanged"`
	Via           string         `json:"via"`
}

// ParentGateError 는 부모 쓰기의 **쓰는 쪽** 관문 거절이다(세션이 자식 프로젝트에 닿지 않는다 · 부른 쪽이 전체 좌표를 안 넘겼다).
// 아무것도 쓰기 전에 난다. 부모 관계 판정의 업무 거절(*judge.ParentRefusal)이 아니다 - finish 의 후속처럼 묶음 안의 부수 쓰기도 이것을
// 그 후속 하나의 건너뛰기로 삼키지 않는다(쓰는 쪽이 틀렸다는 뜻이라 묶음 전체의 문제다).
type ParentGateError struct {
	Code     string // session_scope · parent_bad_ref
	Reason   string
	Guidance string
}

// ParentGateError 의 코드다(parent_bad_ref 만 400, 그 밖 403 - Status).
const (
	// CodeSessionScope 는 세션이 쓰기 대상 항목의 프로젝트에 닿지 않는다는 코드다.
	CodeSessionScope = "session_scope"
	// CodeParentForbidden 은 이 주체가 기존 카드의 부모를 바꾸지 못한다는 코드다(사람 라우트의 계정 주체 판정 - service.CanSetItemParent).
	CodeParentForbidden = "parent_forbidden"
	// CodeParentBadRef 는 부른 쪽이 자식 · 부모 좌표의 프로젝트나 항목 id 를 비워 넘겼다는 코드다(400 - 배선 실수다. 상대 좌표가
	// 「부모 없음」 404 로 숨지 않게 판정 앞에서 막는다).
	CodeParentBadRef = "parent_bad_ref"
)

func (e *ParentGateError) Error() string { return e.Code + ": " + e.Reason }

// Status 는 이 거절의 HTTP 상태다(parent_bad_ref 400, 그 밖 403).
func (e *ParentGateError) Status() int {
	if e.Code == CodeParentBadRef {
		return http.StatusBadRequest
	}
	return http.StatusForbidden
}

// badParentRef 는 부모 쓰기 좌표 하나가 전체 좌표가 아니면(프로젝트나 항목 id 가 빔) parent_bad_ref 거절을 낸다.
func badParentRef(what string, r *model.ItemRef) error {
	if r == nil || r.Project != "" && r.Item != "" {
		return nil
	}
	return &ParentGateError{Code: CodeParentBadRef,
		Reason:   fmt.Sprintf("%s 좌표가 전체 좌표가 아니다(project=%q item=%q)", what, clip(r.Project, 64), clip(r.Item, 64)),
		Guidance: "부모 쓰기는 자식 · 부모 모두 {project, item} 을 채운 전체 좌표로 부른다 - 상대 좌표는 입구에서 풀어라."}
}

// SetParent 는 자식 항목의 부모를 쓰는 유일한 판정 길이다. 같은 쓰기 트랜잭션 안에서 차례로:
//
//  0. 자식 · 부모 좌표가 전체 좌표가 아니면(프로젝트나 항목 id 가 빔) parent_bad_ref(ParentGateError 400 - 원장을 읽기 전이다).
//  1. 쓰는 쪽 관문(parentWriteGate - 이동과 같은 함수): 주체를 다시 잰다(RequireActor - 철회 · 꺼짐 · DB 오류는 그대로 올린다, 업무
//     거절로 바꾸지 않는다). 세션이 있으면 원장에 있나(404) · 지금 주체가 그 세션 몫을 쓰나(SessionPermit) · 자식 프로젝트가 그 세션
//     쪽 워크스페이스 안인가(ParentGateError). 「자식과 부모가 같은 명부」(판정 3 · 5)와 「이 세션이 그 자식에 쓸 수 있음」은 다른 판정이다.
//  2. 판정 재료를 다시 읽고(KeepParent 인데 지금 부모가 있으면 여기서 그대로 둔다) judge.PlanParent. 자식이 있고 unchanged 가 아니면
//     판정 거절보다 먼저 Expect(있으면 - 쓰기 전 지금 부모로 맞대기, 거절이면 원장 변화 0). 그다음 판정 거절이면
//     *judge.ParentRefusal(원장 변화 0).
//  3. unchanged 면 쓰지 않는다(이벤트 0). 아니면 칸 쓰기 + item.parent 이벤트(같은 Tx) 뒤 행을 다시 읽어 낸다.
func (t *Tx) SetParent(w ParentWrite) (ParentResult, error) {
	now, err := t.ParentWriter(w)
	if err != nil {
		return ParentResult{}, err
	}
	f, err := t.parentFacts(w.Child, w.Parent)
	if err != nil {
		return ParentResult{}, err
	}
	if w.KeepParent && f.Current != nil {
		return ParentResult{Child: w.Child, Before: f.Current, After: f.Current, Unchanged: true, Via: w.Via}, nil
	}
	// ★ 맞대기(Expect)는 자식 있음 다음 · 다른 판정 거절 앞이다(설계 순서: 항목 404 → expected_parent → 판정). 그 사이 남이 부모를
	//   바꿨다는 원인이 그 바뀐 상태로 잰 판정 거절(parent_not_root · child_after_parent …)에 가리지 않는다. 이미 원하는 끝 상태(unchanged
	//   - 펴진 최종 부모로 잰다)면 맞대지 않는다. 판정이 거절이면 plan 은 영값이라 맞댄다.
	plan, refusal := judge.PlanParent(f)
	if w.Expect != nil && f.ChildFound && !plan.Unchanged {
		if err := w.Expect(f.Current); err != nil {
			return ParentResult{}, err
		}
	}
	if refusal != nil {
		return ParentResult{}, refusal
	}
	res := ParentResult{Child: w.Child, Before: f.Current, After: plan.Target, FlattenedFrom: plan.FlattenedFrom,
		Unchanged: plan.Unchanged, Via: w.Via}
	if plan.Unchanged {
		return res, nil
	}
	payload := ActorPayload(now, w.Claimed, map[string]any{"via": w.Via})
	if plan.FlattenedFrom != nil {
		payload["flattened_from"] = plan.FlattenedFrom
	}
	if err := t.writeParent(w.Child, f.Current, plan.Target, w.SessionID, payload); err != nil {
		return ParentResult{}, err
	}
	row, err := t.parentRowOf(w.Child)
	if err != nil {
		return ParentResult{}, err
	}
	res.After = row.Parent
	return res, nil
}

// ParentWriter 는 SetParent 의 0 · 1 단계(쓰는 쪽)다: via · 전체 좌표 · 쓰는 쪽 관문(parentWriteGate - 이동과 같은 함수). 지금 주체를
// 돌려준다. 새 항목의 부모 미리 판정(PlanNewChildParent)도 같은 길을 지나고, 멱등 기록을 재생하는 입구(사람 라우트)는 재생 **앞에서**
// 이것만 따로 부른다 - 재생도 지금 주체 · 세션 관문을 지난 뒤에만 낸다(그 뒤 SetParent 가 같은 트랜잭션에서 한 번 더 지난다).
func (t *Tx) ParentWriter(w ParentWrite) (auth.Principal, error) {
	if w.Via == "" {
		return auth.Principal{}, errors.New("부모 쓰기의 via 가 비었다")
	}
	for _, r := range []struct {
		what string
		ref  *model.ItemRef
	}{{"자식", &w.Child}, {"부모", w.Parent}} {
		if err := badParentRef(r.what, r.ref); err != nil {
			return auth.Principal{}, err
		}
	}
	return t.parentWriteGate(w.Actor, w.At, w.SessionID, w.SessionPermit, []model.ItemRef{w.Child})
}

// PlanNewChildParent 는 **아직 만들지 않은** 항목 w.Child 의 부모 판정을 미리 한다(add 의 부모 - 결정: 거절한 add 는 원장 변화 0).
// add 는 같은 쓰기 트랜잭션에서 이것을 item.add 예약(LogEvent - 되감겨도 남는다) · INSERT **전에** 부르고, 받으면 INSERT 뒤
// SetParent 로 같은 판정을 다시 지나 쓴다(같은 Tx 라 답이 같다 - 판정의 정본은 SetParent 하나다).
//
// 재료는 SetParent 와 같은 자리에서 읽는다. 다른 것은 자식 쪽뿐이다: 자식 행이 아직 없으므로 있음 · 정규형은 참, 지금 부모는 없음,
// 선행은 이 요청의 after(INSERT 뒤 원장이 갖게 될 것), 자식 수는 원장에서 센다(이 좌표를 가리키던 낡은 참조가 있으면 INSERT 순간
// 자식이 생긴다). 같은 좌표의 항목이 이미 있으면 판정하지 않는다 - 그 등록은 INSERT 의 중복 거절이 맡는다.
// 떼기(w.Parent nil)는 판정할 것이 없다(unchanged).
func (t *Tx) PlanNewChildParent(w ParentWrite, after []model.After) (judge.ParentPlan, error) {
	if _, err := t.ParentWriter(w); err != nil {
		return judge.ParentPlan{}, err
	}
	if w.Parent == nil {
		return judge.ParentPlan{Unchanged: true}, nil
	}
	cr, err := t.parentRowOf(w.Child)
	if err != nil || cr.Found {
		return judge.ParentPlan{}, err
	}
	f := judge.ParentFacts{Child: w.Child, ChildFound: true, Canonical: true, ChildAfter: after, Want: w.Parent}
	if err := t.wantFacts(&f); err != nil {
		return judge.ParentPlan{}, err
	}
	plan, refusal := judge.PlanParent(f)
	if refusal != nil {
		return judge.ParentPlan{}, refusal
	}
	return plan, nil
}

// parentWriteGate 는 부모 칸을 쓰는 쓰기(SetParent · 이동)의 **쓰는 쪽** 관문 하나다. 전역 잠금을 쥔 같은 쓰기 트랜잭션에서 부른다:
// 주체를 다시 재고(RequireActor, at 이 비면 지금), 세션이 있으면 원장에 있나(NFSession 404) · SessionPermit(nil 이면 닫힌 쪽 오류) ·
// 부모 칸을 다시 쓸 항목 targets 의 프로젝트마다 그 세션 쪽 워크스페이스 안인가(ParentGateError)를 잰다. targets 가 비면(부모 칸을
// 안 쓰는 이동) 범위는 잴 것이 없다. 통과한 지금 주체를 낸다(이벤트의 행위자).
func (t *Tx) parentWriteGate(a Actor, at time.Time, sessionID string, permit func(auth.Principal, model.Session) error,
	targets []model.ItemRef) (auth.Principal, error) {
	if at.IsZero() {
		at = time.Now()
	}
	now, err := t.RequireActor(a, at)
	if err != nil {
		return auth.Principal{}, err
	}
	if sessionID == "" {
		return now, nil
	}
	if permit == nil {
		return auth.Principal{}, errors.New("세션 몫 인가(SessionPermit)가 없는 세션 부모 쓰기다")
	}
	sess, err := t.GetSession(sessionID)
	if err != nil {
		return auth.Principal{}, err
	}
	if err := permit(now, sess); err != nil {
		return auth.Principal{}, err
	}
	if len(targets) == 0 {
		return now, nil
	}
	r, err := t.rosterIn(sess.Project)
	if err != nil {
		return auth.Principal{}, err
	}
	for _, c := range targets {
		if !judge.InWorkspace(sess.Project, c.Project, r) {
			return auth.Principal{}, &ParentGateError{Code: CodeSessionScope,
				Reason: fmt.Sprintf("세션 %s(프로젝트 %s)는 항목 %s/%s 의 프로젝트에 닿지 않는다", clip(sess.ID, 64), clip(sess.Project, 64),
					clip(c.Project, 64), clip(c.Item, 64)),
				Guidance: "그 프로젝트(또는 같은 워크스페이스)의 세션에서 부르거나 세션 없이 사람 명령으로 해라."}
		}
	}
	return now, nil
}

// parentFacts 는 judge.PlanParent 의 재료를 이 트랜잭션에서 다시 읽는다. 자식이 없거나 떼기면 더 읽지 않는다(판정이 거기서 끝난다).
func (t *Tx) parentFacts(child model.ItemRef, want *model.ItemRef) (judge.ParentFacts, error) {
	f := judge.ParentFacts{Child: child, Want: want}
	cr, err := t.parentRowOf(child)
	if err != nil {
		return f, err
	}
	f.ChildFound, f.Current, f.Canonical = cr.Found, cr.Parent, cr.Canonical
	if !f.ChildFound || want == nil {
		return f, nil
	}
	if f.ChildAfter, err = afterOf(t.ctx, t.tx, child.Project, child.Item); err != nil {
		return f, err
	}
	return f, t.wantFacts(&f)
}

// wantFacts 는 판정 재료 가운데 자식 행 밖의 것(자식 수 · 요청 부모 · 펴진 뿌리 · 자식 쪽 명부)을 이 트랜잭션에서 읽어 f 에 채운다.
// f.Child · f.Want 가 차 있어야 한다. 있는 자식의 부모 쓰기(parentFacts)와 새 항목의 미리 판정(PlanNewChildParent)이 이 하나를 쓴다.
func (t *Tx) wantFacts(f *judge.ParentFacts) error {
	var err error
	if f.ChildKids, err = t.childCount(f.Child); err != nil {
		return err
	}
	wr, err := t.parentRowOf(*f.Want)
	if err != nil {
		return err
	}
	f.WantFound, f.WantParent = wr.Found, wr.Parent
	if f.WantParent != nil {
		rr, err := t.parentRowOf(*f.WantParent)
		if err != nil {
			return err
		}
		f.RootFound, f.RootParent = rr.Found, rr.Parent
	}
	f.Roster, err = t.rosterIn(f.Child.Project)
	return err
}

// afterParentRefusal 은 선행 추가(addAfter - 원장의 선행 INSERT 자리 하나)의 부모 판정이다: 항목에 부모가 있고 새 선행이 그 부모의 전체
// 좌표를 가리키면 거절한다(PlanParent 8 과 같은 술어 judge.AfterHitsParent - 부모를 정한 뒤 선행으로 우회하지 못하게).
func (t *Tx) afterParentRefusal(project, itemID string, a model.After) error {
	if a.Item == "" {
		return nil
	}
	r, err := t.parentRowOf(model.ItemRef{Project: project, Item: itemID})
	if err != nil || r.Parent == nil || !judge.AfterHitsParent(project, a, *r.Parent) {
		return err
	}
	return &judge.ParentRefusal{Code: judge.CodeChildAfterParent,
		Reason: fmt.Sprintf("항목 %s/%s 의 부모 %s/%s 를 선행으로 걸 수 없다 - 자식이 부모를 기다리면 둘 다 영영 못 끝난다",
			clip(project, 64), clip(itemID, 64), clip(r.Parent.Project, 64), clip(r.Parent.Item, 64)),
		Guidance: "부모를 먼저 떼거나(fd parent <항목> --none) 그 선행을 빼라."}
}

// moveParentFacts 는 이동의 부모 판정 재료를 옮기기 **전**에 읽는다(전체 좌표 · 원장 꼴 선행 - 옮긴 뒤에는 NULL 표기의 뜻이 바뀐다).
// 대상 좌표 (to, itemID) 에 항목이 이미 있으면 이동은 그 앞(JudgeMove 의 id 충돌)에서 거절되므로, 그 좌표를 가리키는 행은 여기서 늘
// 낡은 참조(붙음)다.
func (t *Tx) moveParentFacts(project, itemID, to string) (judge.MoveFacts, error) {
	f := judge.MoveFacts{Item: model.ItemRef{Project: project, Item: itemID}, To: to, Rosters: map[string]judge.Roster{}}
	r, err := t.parentRowOf(f.Item)
	if err != nil {
		return f, err
	}
	f.Parent = r.Parent
	if f.ItemAfter, err = afterOf(t.ctx, t.tx, project, itemID); err != nil {
		return f, err
	}
	for _, src := range []struct {
		at      model.ItemRef
		adopted bool
	}{{f.Item, false}, {model.ItemRef{Project: to, Item: itemID}, true}} {
		refs, err := t.childrenOf(src.at)
		if err != nil {
			return f, err
		}
		for _, ref := range refs {
			c := judge.MoveChild{Ref: ref, Adopted: src.adopted}
			if c.After, err = afterOf(t.ctx, t.tx, ref.Project, ref.Item); err != nil {
				return f, err
			}
			if src.adopted {
				if c.Kids, err = t.childCount(ref); err != nil {
					return f, err
				}
			}
			f.Children = append(f.Children, c)
		}
	}
	projects := []string{to}
	for _, c := range f.Children {
		projects = append(projects, c.Ref.Project)
	}
	for _, p := range projects {
		if _, ok := f.Rosters[p]; ok {
			continue
		}
		if f.Rosters[p], err = t.rosterIn(p); err != nil {
			return f, err
		}
	}
	return f, nil
}

// rewriteMovedParents 는 이동 뒤 부모 칸을 새 자리의 정규 표기로 다시 쓴다. 옮긴 카드의 부모는 전체 좌표가 그대로라 칸만 다시
// 쓴다(이벤트 없음). 자식(따라옴 - 어느 프로젝트든, 옛 프로젝트의 NULL 표기만 고치지 않는다 · 붙음)은 부모가 (to, itemID) 로 바뀌거나
// 살아나므로 자식마다 item.parent(via move, before = 이동 전 전체 좌표)를 칸 쓰기와 같은 Tx 에 남긴다(writeParent).
func (t *Tx) rewriteMovedParents(plan judge.MovePlan, sessionID string, now auth.Principal, claimed string) error {
	if plan.Parent != nil {
		if err := t.putParent(plan.At, plan.Parent); err != nil {
			return err
		}
	}
	at := plan.At
	for _, c := range plan.Children {
		before := c.Before
		if err := t.writeParent(c.Child, &before, &at, sessionID, ActorPayload(now, claimed, map[string]any{"via": "move"})); err != nil {
			return err
		}
	}
	return nil
}

// clearOrphanParents 는 지울 프로젝트 project 를 부모 프로젝트로 명시한 행(다른 프로젝트의 자식 - 그 프로젝트에 항목이 없을 때만
// 지우므로 모두 이미 고아다)의 부모 칸을 뗀다. 부모 id 가 NULL 인 반쪽 행도 든다 - 두 칸을 짝 인코더로 함께 비워야 지운 프로젝트 이름이
// 칸에 남지 않는다(남으면 27→26 내림도 계속 선다). 행마다 item.parent(via project_remove, before 는 저장 칸을 짝 디코더로 읽은 좌표 -
// 반쪽 행은 nil)를 하나씩 남기고 **실제로 뗀 수**를 낸다.
func (t *Tx) clearOrphanParents(project string, now auth.Principal) (int, error) {
	var kids []model.ItemRef
	var befores []*model.ItemRef
	err := eachRow(t.ctx, t.tx, orphanParentRefsSQL+` ORDER BY project, id`, []any{project}, "지울 프로젝트를 가리키는 부모 칸",
		func(r *rowSet) error {
			var c model.ItemRef
			var pp, pid sql.NullString
			if err := r.Scan(&c.Project, &c.Item, &pp, &pid); err != nil {
				return err
			}
			kids, befores = append(kids, c), append(befores, decodeParent(c.Project, pp, pid))
			return nil
		})
	if err != nil {
		return 0, err
	}
	for i, c := range kids {
		if err := t.writeParent(c, befores[i], nil, "", ActorPayload(now, "", map[string]any{"via": "project_remove"})); err != nil {
			return i, err
		}
	}
	return len(kids), nil
}

// orphanParentWhere 는 프로젝트(인자 하나)를 부모 프로젝트로 명시한 행의 거름이다 - 부모 id 가 NULL 인 반쪽 행도 든다. 셈
// (projectRefCountsBy 의 item_parent_foreign)과 비우기(orphanParentRefsSQL)가 이 거름 하나를 쓴다.
//
// ★ 반쪽 행은 부분 색인 item_by_parent(parent_id IS NOT NULL) 밖이라 이 거름은 색인 범위로 좁혀지지 않는다 - 프로젝트 지우기(드문 관리
// 동작)만 이 거름을 쓴다.
const orphanParentWhere = `parent_project = ?`

// orphanParentRefsSQL 은 지울 프로젝트를 부모 프로젝트로 명시한 행과 그 두 칸이다(인자: 프로젝트).
const orphanParentRefsSQL = `SELECT project, id, parent_project, parent_id FROM item WHERE ` + orphanParentWhere

// removalParentFacts 는 프로젝트를 지우기 **전**(같은 Tx, 명부 행이 아직 있다)에 그 프로젝트가 명부를 주던 멤버(members - 지우기 전에
// 읽은 project 의 명부)의 살아 있는 프로젝트 간 부모 관계(부모 항목이 원장에 있는 것)와 멤버마다 지우기 전 명부를 읽는다. 같은 프로젝트
// 부모(부모 프로젝트 NULL)는 늘 범위 안이라 읽지 않고, 지울 프로젝트를 가리키던 행은 앞에서 비웠다.
func (t *Tx) removalParentFacts(members []model.WorkspaceMember) ([]judge.ParentLink, map[string]judge.Roster, error) {
	var links []judge.ParentLink
	before := map[string]judge.Roster{}
	for _, m := range members {
		err := eachRow(t.ctx, t.tx, `
			SELECT i.id, i.parent_project, i.parent_id FROM item i
			JOIN item p ON p.project = i.parent_project AND p.id = i.parent_id
			WHERE i.project = ? AND i.parent_id IS NOT NULL AND i.parent_project IS NOT NULL
			ORDER BY i.id`, []any{m.Project}, "멤버의 프로젝트 간 부모 관계", func(r *rowSet) error {
			l := judge.ParentLink{Child: model.ItemRef{Project: m.Project}}
			if err := r.Scan(&l.Child.Item, &l.Parent.Project, &l.Parent.Item); err != nil {
				return err
			}
			links = append(links, l)
			return nil
		})
		if err != nil {
			return nil, nil, err
		}
		if before[m.Project], err = t.rosterIn(m.Project); err != nil {
			return nil, nil, err
		}
	}
	return links, before, nil
}

// removalParentScope 는 프로젝트 project 를 지운 **뒤**(같은 Tx - 명부 행은 project 의 FK CASCADE 로 이미 사라졌다) 지우기 전에 읽은
// 관계 links 를 멤버마다 지운 뒤 명부로 다시 재(judge.PlanProjectRemovalParents) 지우기 전에는 범위 안이던 관계가 하나라도 밖이 되면
// *judge.ParentRefusal 을 낸다(부른 쪽이 Tx 를 되감는다). 지우기 전부터 밖이던 관계는 이 지우기가 바꾸지 않으므로 막지 않는다. 그 밖의
// 프로젝트는 명부가 바뀌지 않는다(멤버로 담긴 루트의 명부에서 project 한 줄이 빠질 뿐이고 그 줄을 가리키던 부모는 앞에서 비웠다).
func (t *Tx) removalParentScope(project string, links []judge.ParentLink, before map[string]judge.Roster) error {
	after := make(map[string]judge.Roster, len(before))
	for p := range before {
		r, err := t.rosterIn(p)
		if err != nil {
			return err
		}
		after[p] = r
	}
	if r := judge.PlanProjectRemovalParents(project, links, before, after); r != nil {
		return r
	}
	return nil
}
