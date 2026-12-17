package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net/http"
	"time"

	"github.com/kweiza/flightdeck/internal/auth"
	"github.com/kweiza/flightdeck/internal/judge"
	"github.com/kweiza/flightdeck/internal/model"
)

// MoveVerdict 는 항목을 다른 프로젝트로 옮길 수 있는지의 판정이다.
//
// JudgeClaim 과 같은 모양으로 **사유를 반드시 담는다**. 불리언 실패로 접으면
// 호출자가 무엇을 고쳐야 하는지 모르고, 그러면 우회하거나 포기한다.
type MoveVerdict struct {
	OK     bool
	Code   string // 거절 코드(MoveCode*), 받으면 빈 글
	Reason string
}

// 이동 거절(JudgeMove)의 코드다. 코드 하나에 HTTP 상태 하나(MoveRefusedError.Status)이고, DESIGN 「이동 · 프로젝트 지우기의 부모 규칙」
// 의 이동 거절 표와 시험(TestJudgeMoveCodes)이 이 목록을 돈다. 부모 판정의 이동 거절(judge.CodeMove*)과 다른 층이다 - 이것은 부모를
// 보기 전의 자리 판정이다.
const (
	MoveCodeTargetEmpty   = "move_target_empty"   // 400 대상 프로젝트가 비었다
	MoveCodeItemMissing   = "move_item_missing"   // 404 옮길 항목이 원장에 없다
	MoveCodeSameProject   = "move_same_project"   // 409 이미 그 프로젝트다
	MoveCodeTargetMissing = "move_target_missing" // 404 대상 프로젝트가 원장에 없다(자동으로 만들지 않는다)
	MoveCodeIDTaken       = "move_id_taken"       // 409 대상 프로젝트에 같은 id 항목이 이미 있다(id 충돌)
	MoveCodeClaimed       = "move_claimed"        // 409 살아 있는 선점이 있다
)

var moveStatus = map[string]int{
	MoveCodeTargetEmpty:   http.StatusBadRequest,
	MoveCodeItemMissing:   http.StatusNotFound,
	MoveCodeSameProject:   http.StatusConflict,
	MoveCodeTargetMissing: http.StatusNotFound,
	MoveCodeIDTaken:       http.StatusConflict,
	MoveCodeClaimed:       http.StatusConflict,
}

// JudgeMove 는 이동 가능 여부를 판정한다. 순수 함수다.
//
//   - itemFound:   원 항목이 존재하는가
//   - from, to:    현재 프로젝트 · 대상 프로젝트
//   - holder:      현재 점유자의 session_id. 빈 문자열이면 미선점
//   - targetFound: 대상 프로젝트가 원장에 있는가
//   - targetTaken: 대상 프로젝트에 같은 id 항목이 이미 있는가(항목 키가 (project, id) 라 옮길 자리가 없다)
//
// ★ 종료 상태(done·dropped)는 **막지 않는다.** 끝난 항목도 어느 프로젝트의 이력인지가
// 맞아야 하고, 오히려 그것이 이 명령이 필요한 이유의 절반이다(잘못 등록된 채 끝난 항목).
func JudgeMove(itemFound bool, from, to string, holder string, targetFound, targetTaken bool) MoveVerdict {
	switch {
	case to == "":
		return MoveVerdict{Code: MoveCodeTargetEmpty, Reason: "대상 프로젝트가 비었다"}

	case !itemFound:
		return MoveVerdict{Code: MoveCodeItemMissing, Reason: "그런 항목이 없다"}

	case from == to:
		// 실패로 두는 이유: 성공으로 접으면 "옮겼다"는 출력이 나가는데 아무 일도 안 일어난다.
		// 오타로 같은 이름을 준 사람은 그 출력을 보고 옮겨졌다고 믿는다.
		return MoveVerdict{Code: MoveCodeSameProject, Reason: fmt.Sprintf("이미 프로젝트 %s 다", clip(to, 64))}

	case !targetFound:
		// ★ 없는 프로젝트를 **만들지 않는다.** 자동 생성이 정확히 유령 프로젝트를 만든 경로다
		// (워크트리 이름이 프로젝트가 되어 워크트리마다 프로젝트가 생겼다 — 실물로 재현됐다).
		// 여기서 만들어 주면 오타 하나가 새 프로젝트를 낳고, 그 항목은 다시 실종된다.
		return MoveVerdict{Code: MoveCodeTargetMissing, Reason: fmt.Sprintf(
			"대상 프로젝트 %s 가 원장에 없다 — 자동으로 만들지 않는다(오타 하나가 유령 프로젝트를 낳는다)",
			clip(to, 64))}

	case targetTaken:
		// ★ 부모 판정보다 먼저다. 대상 좌표 (to, id) 를 가리키는 행은 그 자리에 항목이 있으면 남의 진짜 자식이라, 부모 판정에 넘기면
		//   그 관계를 낡은 참조로 읽어 엉뚱한 사유(move_depth)를 낸다.
		return MoveVerdict{Code: MoveCodeIDTaken, Reason: fmt.Sprintf(
			"대상 프로젝트 %s 에 같은 id 의 항목이 이미 있다 — 항목 id 는 프로젝트 안에서 하나다(id 충돌)",
			clip(to, 64))}

	case holder != "":
		// 선점은 세션에 걸리고 세션은 프로젝트에 걸린다. 쥔 채로 옮기면
		// 그 선점이 **남의 프로젝트를 가리키는 세션**의 것이 된다.
		return MoveVerdict{Code: MoveCodeClaimed, Reason: fmt.Sprintf(
			"세션 %s 가 선점하고 있다 — 먼저 반납해라(release 또는 finish)", clip(holder, 40))}

	default:
		return MoveVerdict{OK: true, Reason: fmt.Sprintf("%s → %s 로 옮길 수 있다", clip(from, 64), clip(to, 64))}
	}
}

// MoveRefusedError 는 판정이 거절했을 때의 오류다. 사유 전문과 거절 코드(MoveCode*)를 담는다 - API 는 코드로 상태를 고른다(Status).
type MoveRefusedError struct {
	Project string
	ItemID  string
	To      string
	Code    string
	Reason  string
}

// Status 는 거절 코드의 HTTP 상태다. 모르는 코드는 500 이다(새 코드를 표에 안 넣으면 시험이 빨갛다).
func (e *MoveRefusedError) Status() int {
	if s, ok := moveStatus[e.Code]; ok {
		return s
	}
	return http.StatusInternalServerError
}

func (e *MoveRefusedError) Error() string {
	return fmt.Sprintf("항목 %s 를 %s 로 옮길 수 없다: %s",
		clip(e.ItemID, 64), clip(e.To, 64), e.Reason)
}

// itemKeyedTables 는 (project, item_id) 로 항목을 가리키는 표 — MoveItem 이 함께 옮기는 표다.
//
// 이름을 여기 한 자리에 모아 둔다 — 표가 늘면 이 목록도 늘려야 하고, 흩어 놓으면 늘리는
// 사람이 전부를 못 찾는다. 빠뜨리면 TestMoveItemListCoversEveryTableKeyedToItem 이 스키마에서
// 뽑은 목록과 대조해 빨개진다.
//
// ★ item_revision 은 증분 016 이 더했고 017 이 project 좌표만 바꿀 수 있게 열었다 — 그 전에는
// 이 목록에 없어서 amend 된 항목의 이동이 FK 787 로 거절됐다(2026-09-24 실측).
//
// ★ notification · notification_target(증분 029)도 카드 좌표를 갖는다 - 대상 행의 좌표는 알림 행의 사본이라(열린 대상 색인) 둘을
// 함께 옮겨야 옮긴 뒤의 흔적이 그 알림을 확인한다. 옮긴 자리(P)에 같은 id 의 새 카드가 생겨도 옛 알림은 Q 에 있다.
// ★ attachment_ref(증분 032)의 항목 참조도 카드 좌표를 갖는다 - 옮긴 카드의 첨부가 옮긴 자리에서 보이게 함께 옮긴다(판단 참조는 판단의 프로젝트라
// 안 옮긴다 - item_id 가 NULL 인 행은 이 문장에 안 걸린다).
// ★ answer_delivery(증분 043 - 보드 답의 전달 상태)도 카드 좌표를 갖는다 - 옮긴 카드의 아직 안 닿은 답이 옮긴 자리에서 수령 · 닫기로 끝난다.
var itemKeyedTables = []string{"item_after", "claim", "job", "item_revision", "notification", "notification_target", "attachment_ref",
	"answer_delivery"}

// itemKeyedMove 는 딸린 표 tbl 의 행을 옮기는 문장이다(인자: 새 프로젝트 · 옛 프로젝트 · 항목). 표 이름을 이어 짓는 문장이라 원장 칸
// 관문의 꼴 시험이 이것으로 완성문을 잰다.
func itemKeyedMove(tbl string) string {
	return fmt.Sprintf(`UPDATE %s SET project = ? WHERE project = ? AND item_id = ?`, tbl)
}

// MoveItem 은 항목과 **그 항목을 (project, item_id) 로 가리키는 모든 행**을 함께 옮긴다.
//
// ★ 항목 행만 옮기면 안 된다. item_after·claim 은 item(project, id) 에 복합 FK 를 걸고
// (ON UPDATE 는 NO ACTION 이다) job 은 FK 없이 같은 두 칼럼을 들고 있다.
//
// ★ item_dependents 는 2026-08-23 에 증분 011 이 **표째 걷었다**. 앞 회차에는 값만 비우고
// 목록에 남겼는데(그때는 표가 살아 있어 빼면 대조 시험이 빨개졌다), 이제는 반대로 남기면
// 빨개진다 — 그 대조가 살아 있는 스키마를 본다.
//
// ★ FK 검사를 커밋까지 미룬다(deferForeignKeys). 항목 행을 먼저 옮기는 순간 딸린 행이 옛 좌표를 가리키므로, 문장마다
// 검사하면 첫 UPDATE 가 막힌다. 커밋 때는 모두 새 좌표라 맞는다. 미루지 않아도 되는 순서는 없다 - 딸린 행을 먼저 옮기면
// 그 행이 아직 없는 새 좌표를 가리킨다.
//
// ★ **부모 관계를 함께 옮긴다**(증분 027). 부모 칸의 NULL 은 「자식과 같은 프로젝트」라 항목 행만 옮기면 같은 저장값이 새 프로젝트의
// 동명 항목을 가리키게 된다. 그래서 UPDATE **전에** 전체 좌표(이 카드의 부모 · 선행, 이 카드를 가리키는 모든 자식 - 어느 프로젝트든,
// 닫힌 것도 · 대상 좌표를 이미 가리키는 낡은 참조, 그 자식들의 선행)를 잡는다. 그 다음 쓰는 쪽 관문(parentWriteGate - SetParent 와
// 같은 함수: 주체 · 세션 소유, 부모 칸을 다시 쓸 행 - 옮길 카드 자신 포함 - 의 이동 뒤 프로젝트마다 세션 범위)을 다시 재고, judge.PlanMoveParents 로 이동 뒤 좌표를 양방향
// 재판정한다 - 범위를 벗어나거나 깊이 2 가 되거나 자식이 부모를 선행으로 걸게 되면 이동 거절(*judge.ParentRefusal, 원장 변화 0 -
// 조용히 떼지 않는다), 받으면 옮긴 뒤 같은 좌표를 새 자리의 정규 표기로 다시 쓰고 자식마다 item.parent 를 같은 Tx 에 남긴다.
func (t *Tx) MoveItem(w MoveWrite) error {
	project, itemID, toProject, sessionID := w.Project, w.ItemID, w.To, w.SessionID
	pf, err := t.moveParentFacts(project, itemID, toProject)
	if err != nil {
		return err
	}
	// 범위 대상은 이번 이동이 부모 칸을 다시 쓸 행 전부(옮길 카드 자신 포함)의 이동 뒤 좌표다 - 받은 뒤 쓰는 계획과 같은 자리에서 뽑는다.
	now, err := t.parentWriteGate(w.Actor, w.At, sessionID, w.SessionPermit, judge.MoveRewrites(pf).Rows())
	if err != nil {
		return err
	}
	parents, refusal := judge.PlanMoveParents(pf)
	if refusal != nil {
		return refusal
	}
	if _, err := t.tx.ExecContext(t.ctx, deferForeignKeys); err != nil {
		return fmt.Errorf("FK 검사 지연 설정 실패: %w", err)
	}
	// ★ 서브 프로젝트 고정은 옮기며 푼다(같은 UPDATE) - 고정 이름은 떠난 프로젝트의 정의를 가리키고, 대상에 같은 이름이 있으면
	//   엉뚱한 범위에 조용히 붙는다. 앞 값은 기록(pin_before)에 남긴다 - 되돌릴 사람이 무엇이 풀렸는지 본다.
	var pinBefore sql.NullString
	if err := t.tx.QueryRowContext(t.ctx, `SELECT subproject_pin FROM item WHERE project = ? AND id = ?`, project, itemID).
		Scan(&pinBefore); err != nil && !errors.Is(err, sql.ErrNoRows) {
		return fmt.Errorf("항목 고정 조회 실패(project=%q id=%q): %w", clip(project, 64), clip(itemID, 64), err)
	}
	res, err := t.tx.ExecContext(t.ctx,
		`UPDATE item SET project = ?, subproject_pin = NULL WHERE project = ? AND id = ?`, toProject, project, itemID)
	if err != nil {
		return fmt.Errorf("항목 이동 실패(project=%q id=%q to=%q): %w",
			clip(project, 64), clip(itemID, 64), clip(toProject, 64), err)
	}
	if err := affectedOne(res, NFItem, project, itemID); err != nil {
		return err
	}
	if err := t.pinMovedAfterDeps(project, itemID, toProject); err != nil {
		return err
	}
	for _, tbl := range itemKeyedTables {
		if _, err := t.tx.ExecContext(t.ctx, itemKeyedMove(tbl), toProject, project, itemID); err != nil {
			return fmt.Errorf("딸린 행 이동 실패(table=%s project=%q id=%q): %w",
				tbl, clip(project, 64), clip(itemID, 64), err)
		}
	}
	if err := t.carryHumanTurn(project, itemID, toProject); err != nil {
		return err
	}
	if err := t.rewriteMovedParents(parents, sessionID, now, w.Claimed); err != nil {
		return err
	}
	// ★ 원장에 남긴다. publish(SSE)는 지금 보고 있는 사람에게만 가고 사라진다 —
	// 이 명령이 존재하는 이유가 "왜 이 항목이 여기 있나"에 답할 자리가 없어서였는데,
	// 옮긴 사실 자체를 안 남기면 같은 공백을 새로 만든다.
	//
	// **대상 프로젝트에 적는다.** 그 질문은 항목이 지금 있는 자리에서 나오기 때문이다.
	// 떠난 쪽의 사정은 payload 의 from 이 답한다.
	payload := map[string]any{"item": clip(itemID, 100), "from": clip(project, 64), "to": clip(toProject, 64)}
	if pinBefore.Valid {
		payload["pin_before"] = pinBefore.String
	}
	// 부모 관계의 정본 기록은 자식마다의 item.parent(via move, 위 rewriteMovedParents - 같은 Tx)다. 여기는 수만 싣는다(부모가
	// 있었나 · 따라온 자식 · 붙은 낡은 참조).
	if parents.Parent != nil {
		payload["parent"] = parents.Parent
	}
	followed, adopted := 0, 0
	for _, c := range parents.Children {
		if c.Adopted {
			adopted++
		} else {
			followed++
		}
	}
	if followed > 0 {
		payload["children_rewritten"] = followed
	}
	if adopted > 0 {
		payload["children_adopted"] = adopted
	}
	t.LogEvent("item.move", toProject, sessionID, payload)

	return nil
}

// pinMovedAfterDeps 는 옮길 카드 자신의 선행 행이 가리키는 좌표를 이동 전 그대로 두도록 dep_project 를 고친다(judge.OwnAfterOnMove 와
// 같은 규칙 - 판정이 이동 뒤 선행을 그 함수로 재고, 여기가 같은 꼴로 쓴다). 딸린 행 이동(itemKeyedMove) **앞에** 부른다 - 행이 아직 옛
// 프로젝트에 있어야 project = from 으로 고른다.
//
// ★ dep_project NULL 은 「행과 같은 프로젝트」라, 행만 to 로 옮기면 from/it 이 기다리던 from/next 가 to/next(대개 없는 항목)로 바뀐다.
// 자기 참조가 아닌 같은 프로젝트 선행은 from 을 명시하고, to 를 명시하던 선행은 이제 같은 프로젝트라 NULL(정규 표기)로 비운다. 자기 참조는
// 카드와 함께 따라가므로 NULL 그대로, 항목 축이 아닌 선행(sha · job)과 다른 프로젝트 명시는 손대지 않는다.
func (t *Tx) pinMovedAfterDeps(fromProject, itemID, toProject string) error {
	for _, st := range []struct {
		sql  string
		args []any
	}{
		{`UPDATE item_after SET dep_project = ?
		   WHERE project = ? AND item_id = ? AND dep_item IS NOT NULL AND dep_project IS NULL AND dep_item <> ?`,
			[]any{fromProject, fromProject, itemID, itemID}},
		{`UPDATE item_after SET dep_project = NULL
		   WHERE project = ? AND item_id = ? AND dep_item IS NOT NULL AND dep_project = ?`,
			[]any{fromProject, itemID, toProject}},
	} {
		if _, err := t.tx.ExecContext(t.ctx, st.sql, st.args...); err != nil {
			return fmt.Errorf("옮길 카드의 선행 좌표 고정 실패(project=%q id=%q to=%q): %w",
				clip(fromProject, 64), clip(itemID, 64), clip(toProject, 64), err)
		}
	}
	return nil
}

// RewriteDepProject 는 이 항목을 가리키던 선행 참조를 **새 프로젝트로 다시 쓴다**(증분 015).
//
// ★ **이 함수가 있기 전에는 그 관계가 죽었다.** 옛 프로젝트에 남은 항목이 옮겨 간 항목을
// dep_item 으로 가리키면 그 참조는 같은 프로젝트 안에서만 해석돼, 이동 직후부터
// 「그 항목이 큐에 없다」(after-unknown)가 됐다. 막지 않고 수만 세어 알렸던 것이
// MoveResult.CrossRefs 이고, 이제 그 수는 **다시 쓴 건수**가 된다.
//
// ★ **dep_project 가 비어 있던 행만 고친다.** 이미 다른 프로젝트를 명시한 행은 이 항목을
// 가리키는 것이 아니다 — 같은 id 를 가진 남의 항목을 가리킨다(항목 id 는 프로젝트마다
// 독립이다). 그것까지 고치면 이 이동이 무관한 관계를 조용히 옮긴다.
//
// ★ **자기 자신은 안 고친다.** 옮겨 간 항목이 스스로를 선행으로 가리키는 행(스키마가
// 막지 않는다)은 이동과 함께 새 프로젝트로 따라갔으므로 이미 자기 프로젝트다.
func (t *Tx) RewriteDepProject(fromProject, itemID, toProject string) (int, error) {
	res, err := t.tx.ExecContext(t.ctx, `
		UPDATE item_after SET dep_project = ?
		WHERE dep_item = ? AND project = ? AND dep_project IS NULL AND item_id <> ?`,
		toProject, itemID, fromProject, itemID)
	if err != nil {
		return 0, fmt.Errorf("선행 참조 다시 쓰기 실패(project=%q id=%q → %q): %w",
			clip(fromProject, 64), clip(itemID, 64), clip(toProject, 64), err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return 0, fmt.Errorf("선행 참조 다시 쓰기 결과 확인 실패(project=%q id=%q): %w",
			clip(fromProject, 64), clip(itemID, 64), err)
	}
	return int(n), nil
}

// ★ **DependentsAcross 는 걷었다(증분 015).** 그 함수는 "옮기면 몇 건이 표현 불가가
// 되나"를 셌는데, 이제 그 관계는 표현 가능하고 RewriteDepProject 가 **다시 쓴다**.
// 세기만 하는 함수를 남겨 두면 다음 사람이 그 수를 "끊긴 건수"로 읽고, 실제로는
// 아무것도 안 끊긴 이동에 경고를 붙인다 — 그 오독이 이 축의 유일한 위험이다.

// MoveWrite 는 항목 하나를 다른 프로젝트로 옮기는 요청이다. 관문 재료(Actor · Claimed · SessionID · SessionPermit · At)는 부모
// 쓰기(ParentWrite)와 같은 뜻이고 같은 관문 함수(parentWriteGate)가 쓰기 트랜잭션 안에서 다시 잰다 - 서비스의 앞 검사(actOnSession)
// 뒤 잠금을 기다리는 동안 철회 · 꺼짐이 먼저 커밋되면 이동은 서지 않는다.
type MoveWrite struct {
	Project   string // 지금 있는 프로젝트
	ItemID    string
	To        string // 대상 프로젝트
	SessionID string // 누가 옮겼는지(비면 세션 없는 쓰기). 있으면 원장에 있어야 한다(NFSession 404)
	Actor     Actor
	Claimed   string
	// SessionPermit 은 세션 몫 인가다(service 는 CanActOnSession 을 꽂는다). SessionID 가 있는데 nil 이면 거절한다(닫힌 쪽).
	SessionPermit func(now auth.Principal, sess model.Session) error
	At            time.Time // 주체 판정 시각(비면 지금)
}

// MoveItem 은 판정 → 이동을 한 트랜잭션으로 감싼 것이다.
//
// 판정에 필요한 상태(항목 존재·점유자·대상 프로젝트 존재·대상 자리의 같은 id)를 **같은 트랜잭션 안에서** 읽는다.
// 밖에서 읽어 넘기면 그 사이 남이 선점해도 이 이동이 통과한다.
func (s *Store) MoveItem(ctx context.Context, w MoveWrite) (crossRefs int, err error) {
	project, itemID, toProject := w.Project, w.ItemID, w.To
	err = s.Tx(ctx, func(t *Tx) error {
		_, gerr := t.GetItem(project, itemID)
		found := gerr == nil
		if gerr != nil && !errors.Is(gerr, ErrNotFound) {
			return gerr
		}
		// ★ claimRow 는 **반납된 선점도 낸다**(이력이 자산이라 그렇게 설계돼 있다).
		// ReleasedAt 을 안 보면 한 번이라도 잡혔던 항목은 영영 못 옮긴다 —
		// 그리고 옮겨야 할 항목은 대부분 그 모양이다(잡아서 일하다 잘못 등록된 것을 알았으므로).
		var holder string
		if found {
			if c, cerr := t.claimRow(project, itemID); cerr == nil {
				if c.ReleasedAt == nil {
					holder = c.SessionID
				}
			} else if !errors.Is(cerr, ErrNotFound) {
				return cerr
			}
		}
		targetFound, terr := t.projectExists(toProject)
		if terr != nil {
			return terr
		}
		taken := false
		if targetFound && toProject != project {
			_, terr := t.GetItem(toProject, itemID)
			if terr != nil && !errors.Is(terr, ErrNotFound) {
				return terr
			}
			taken = terr == nil
		}
		if v := JudgeMove(found, project, toProject, holder, targetFound, taken); !v.OK {
			return &MoveRefusedError{Project: project, ItemID: itemID, To: toProject, Code: v.Code, Reason: v.Reason}
		}
		if err := t.MoveItem(w); err != nil {
			return err
		}
		// ★ **이동 뒤에 다시 쓴다.** 순서가 뒤바뀌면 아직 옛 프로젝트에 있는 항목을
		//   가리키는 참조에 새 프로젝트를 적게 되고, 그 사이 이동이 거절되면 원장에
		//   가리킬 곳 없는 참조가 남는다. 같은 트랜잭션이라 둘은 함께 커밋되거나 함께
		//   롤백된다.
		n, derr := t.RewriteDepProject(project, itemID, toProject)
		if derr != nil {
			return derr
		}
		crossRefs = n
		// ★ 판단 연결도 다시 쓴다. 이것이 없으면 옮긴 항목의 판단이 조회에서 사라진다 —
		//   연결 행은 그대로인데 target_project 가 비어 있으면 판단의 프로젝트, 곧 옛
		//   프로젝트로 해석되기 때문이다(2026-09-24 실측: 판단 7건이 show·pick 에서 사라졌다).
		return t.RewriteJudgmentLinkProject(project, itemID, toProject)
	})
	return crossRefs, err
}

// RewriteJudgmentLinkProject 는 옮긴 항목을 가리키던 판단 연결에 **새 프로젝트를 박는다.**
//
// ★ 옛 프로젝트로 해석되던 연결만 고친다 — COALESCE(target_project, 판단의 프로젝트) 가
//
//	옛 프로젝트인 행이다. 다른 프로젝트를 명시한 연결은 같은 id 의 **남의 항목**을
//	가리키므로 건드리지 않는다(RewriteDepProject 와 같은 규율).
//
// ★ 판단 자신은 안 옮긴다. 판단은 추가 전용이고 프로젝트를 넘지 못한다 — 넘는 것은 연결의
//
//	target_project 다(증분 009 의 관례). 조회는 그 칼럼으로 새 자리에서 판단을 찾는다.
func (t *Tx) RewriteJudgmentLinkProject(fromProject, itemID, toProject string) error {
	if _, err := t.tx.ExecContext(t.ctx,
		`UPDATE judgment_link SET target_project = ?
		  WHERE target_kind = 'item' AND target_id = ?
		    AND COALESCE(target_project,
		                 (SELECT j.project FROM judgment j WHERE j.id = judgment_link.judgment_id)) = ?`,
		toProject, itemID, fromProject); err != nil {
		return fmt.Errorf("판단 연결 이동 실패(project=%q id=%q to=%q): %w",
			clip(fromProject, 64), clip(itemID, 64), clip(toProject, 64), err)
	}
	return nil
}

// projectExists 는 대상 프로젝트가 원장에 있는지다.
func (t *Tx) projectExists(id string) (bool, error) {
	var n int
	if err := t.tx.QueryRowContext(t.ctx,
		`SELECT COUNT(*) FROM project WHERE id = ?`, id).Scan(&n); err != nil {
		return false, fmt.Errorf("프로젝트 조회 실패(id=%q): %w", clip(id, 64), err)
	}
	return n > 0, nil
}
