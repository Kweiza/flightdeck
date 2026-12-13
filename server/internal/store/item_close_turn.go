package store

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/kweiza/flightdeck/internal/auth"
	"github.com/kweiza/flightdeck/internal/judge"
	"github.com/kweiza/flightdeck/internal/model"
)

// 마지막 자식이 닫힐 때 부모의 「닫을 차례」를 판정하고 기록하는 자리다. 판정은 항목을 닫는 유일한 쓰기(CloseItem)의 끝에서 같은
// 트랜잭션으로 돈다 - finish 와 웹 폐기가 모두 그 쓰기를 지나므로 입구마다 따로 두지 않는다.
//
// ★ 전이 판정(부모 식별 · 부모 열림 · 열린 자식 0)과 이벤트 INSERT 는 닫힘과 함께 성공하거나 롤백한다(저장점에 가두지 않는다). 셈을
//   못 읽었는데 닫힘만 커밋하면, 같은 키는 첫 응답을 재생하고 새 키는 이미 닫힌 자식을 본다(ItemClosedError) - 그 전이는 다시 오지
//   않는다. 꼬리 표시용 읽기(범위 · 쥔 세션 - ParentTurnOf)만 부른 쪽이 저장점에 가둔다(그 실패를 흡수할지는 부른 쪽이 정한다).
// ★ 전이는 한 번이다: 종료 UPDATE 가 open|claimed 행만 닫으므로(CloseItem 의 술어) 이 판정은 직전에 열린 자식이 닫힌 쓰기에서만 돌고,
//   두 자식의 동시 마무리는 전역 쓰기 잠금으로 줄 서 뒤의 것만 열린 수 0 을 본다. 다 닫힌 뒤 새 자식이 붙고 다시 다 닫히면 새 전이다.
// ★ 떼기 · 이동으로 열린 자식이 빠져 「다 닫힘」이 되는 것은 전이가 아니다(자식을 닫은 쓰기가 없다) - 보드 칩은 셈에서 파생해 그대로 보인다.
// ★ 알림(kind children_closed)은 이 이벤트 INSERT 바로 뒤, 같은 트랜잭션에서 Tx.Notify 로 쓴다 - 누가 울리나(ring_by)도 그 한 자리가
//   요청 문맥의 원장 발송 표지로 정한다(서버 보드의 폐기 · 표지를 실은 finish 는 ledger). 받는 사람 규칙은 DESIGN 「마지막 자식의 닫을
//   차례」가 정본이다.

// EventItemChildrenClosed 는 마지막 자식이 닫혀 부모의 자식이 다 닫힌 전이 기록이다(parent · last · total · via · 행위자). 닫는 쓰기와
// **같은 트랜잭션**의 INSERT 다. 이벤트 프로젝트는 부모 프로젝트, 세션 칸은 닫은 세션(없으면 NULL)이다.
const EventItemChildrenClosed = "item.children_closed"

// 닫는 입구(Closer.Via). 이벤트에 실려 웹 폐기 · 세션의 마무리 · store 직접 호출을 가른다(알림 원장의 자기 알림 빼기가 이것과 행위자를
// 본다).
const (
	CloseViaFinish   = "finish"   // 세션의 마무리(service 의 Finish)
	CloseViaWeb      = "web"      // 화면의 항목 폐기
	CloseViaDirect   = "direct"   // store 를 직접 부른 자리(시험 · 도구 - SetItemState · FinishItem)
	CloseViaChat     = "chat"     // 채팅이 연 물음 카드를 그 대화의 답과 같은 Tx 에서 닫음(service 의 humanAnswerTx)
	CloseViaDelivery = "delivery" // 물음 카드를 보드 답의 수령과 같은 Tx 에서 닫음(service 의 DeliveryReceived)
)

// Closer 는 항목을 닫는 쪽이다: 입구 · 주체(행위자 이름 · 계정) · 세션(없으면 빈 글).
type Closer struct {
	Via       string
	Actor     auth.Principal
	SessionID string
	// SessionCC 는 요청이 밝힌 대화다(session_cc - 비면 밝히지 않음, judge.WriterOf). FinishItemAs 의 선점 주인 판정(Tx.ClaimOwned)이 쓴다.
	SessionCC string
	// At 은 닫는 시각이다(서비스 시계 - closed_at 과 닫기 흔적의 시각). 영값이면 지금이다(store 를 직접 부르는 자리).
	At time.Time
	// HeldTurn 은 닫기 흔적이 확인으로 적지 않을 열린 물은 차례다(finish 의 관문 판정 - judge.CloseHeldTurn, TraceBy.HeldTurn 으로 간다).
	// 0 이면 지금처럼이다(그 밖의 닫는 입구는 싣지 않는다).
	HeldTurn int64
}

// CloseTurn 은 닫는 쓰기 하나가 연 부모의 「닫을 차례」다: Last 가 닫혀 Parent 의 자식 Total 개가 다 닫혔다.
type CloseTurn struct {
	Parent model.ItemRef
	Last   model.ItemRef
	Total  int
}

// closeTurn 은 방금 닫은 항목 last 가 부모의 마지막 열린 자식이었으면 item.children_closed 를 넣고 전이를 낸다. 부모가 없거나 · 원장에
// 없거나 · 이미 닫혔거나 · 열린 자식이 남았으면 nil 이다. 읽기 · 쓰기 실패는 오류다(파일 머리의 ★ - 닫힘과 함께 롤백).
func (t *Tx) closeTurn(last model.ItemRef, by Closer) (*CloseTurn, error) {
	pr, err := t.parentRowOf(last)
	if err != nil {
		return nil, err
	}
	if pr.Parent == nil {
		return nil, nil
	}
	p := *pr.Parent
	var state string
	switch err := t.tx.QueryRowContext(t.ctx, `SELECT state FROM item WHERE project = ? AND id = ?`, p.Project, p.Item).Scan(&state); {
	case errors.Is(err, sql.ErrNoRows):
		return nil, nil // 원장에 없는 부모(지워진 프로젝트 · 옛 판의 이동) - 닫을 카드가 없다
	case err != nil:
		return nil, fmt.Errorf("부모 상태 조회 실패(project=%q id=%q): %w", clip(p.Project, 64), clip(p.Item, 64), err)
	}
	if model.ItemState(state).Closed() {
		return nil, nil // 이미 닫힌 부모 - 닫힌 부모 · 열린 자식 관계는 허용이지만 차례는 없다
	}
	total, open, err := t.childTally(p)
	if err != nil {
		return nil, err
	}
	if err := t.s.closeFaultAt(t, closeFaultTally); err != nil {
		return nil, err
	}
	if open > 0 {
		return nil, nil
	}
	payload := map[string]any{"parent": p, "last": last, "total": total, "via": by.Via}
	if by.Actor.AccountID != "" {
		payload["actor_account"] = by.Actor.AccountID
	}
	body, err := json.Marshal(markTxOutcome(ActorPayload(by.Actor, "", payload), true))
	if err != nil {
		return nil, fmt.Errorf("닫을 차례 기록 직렬화 실패: %w", err)
	}
	if err := t.insertEvent(time.Now(), p.Project, by.SessionID, EventItemChildrenClosed, string(body)); err != nil {
		return nil, fmt.Errorf("닫을 차례 기록 넣기 실패(project=%q id=%q): %w", clip(p.Project, 64), clip(p.Item, 64), err)
	}
	// 닫을 차례는 부모를 쥔(없으면 만든) 계정에 알린다 - 이 기록과 같은 Tx 다. 세션이 닫았으면(finish) 그 세션만 울릴 때 뺀다(actor_session).
	if _, err := t.Notify(NotifyWrite{Project: p.Project, ItemID: p.Item, Kind: judge.NotifyChildrenClosed,
		Actor: by.Actor.AccountID, ActorSession: by.SessionID, At: by.At}); err != nil {
		return nil, err
	}
	return &CloseTurn{Parent: p, Last: last, Total: total}, nil
}

// childTally 는 부모 좌표 p 를 가리키는 자식의 전체 수와 닫히지 않은 수다(show 가족의 셈과 같은 문장 familyCountSQL - 색인
// item_by_parent 의 parent_id 범위로 읽는다. 전역 쓰기 잠금 아래의 조회다).
func (t *Tx) childTally(p model.ItemRef) (total, open int, err error) {
	args := make([]any, 0, len(model.ClosedItemStates)+2)
	for _, st := range model.ClosedItemStates {
		args = append(args, string(st))
	}
	args = append(args, p.Item, p.Project)
	err = eachRow(t.ctx, t.tx, familyCountSQL, args, "자식 셈", func(r *rowSet) error {
		var project string
		var n, o int
		if err := r.Scan(&project, &n, &o); err != nil {
			return err
		}
		total += n
		open += o
		return nil
	})
	if err != nil {
		return 0, 0, err
	}
	return total, open, nil
}

// ParentTurnOf 는 전이 turn 의 꼬리 칸을 이 트랜잭션에서 읽는다: 부모 프로젝트가 마무리한 쓰기 w 의 읽기 범위(scope) 안인가, 안이면
// 부모를 지금 쥔 쪽(이 쓰기 · 다른 세션 · 없음)과 쥔 다른 세션이 닫힌 카드인가. 「이 쓰기」는 선점 주인 판정(Tx.ClaimOwned 의 Owns)이다 - 이 쓰기가
// 끝낼 수 있는 선점(같은 대화의 형제 카드가 쥔 부모 포함)은 Self 다. 범위 밖이면 쥔 쪽을 읽지 않는다. 표시용 읽기라 부른
// 쪽이 저장점(Tx.Savepoint · SavepointValue)에 가둔다 - 실패하면 저장점까지만 되돌리고, 부른 쪽이 그 실패를 흡수할지 정한다. 마무리
// (service 의 parentTurnTail)는 흡수할 수 있는 실패(범위 판정의 오류처럼 드라이버 오류가 아닌 것)만 꼬리 「못 읽었다」
// (model.ParentTurn.Unread)로 접고 전이 · 이벤트 · 판단을 커밋한다. 드라이버 오류(Unabsorbable - SQLSTATE 가 있는 질의 실패 · 문장
// 시한 · 연결 · 트랜잭션 실패)는 마무리 전체와 함께 되감긴다. 저장점 밖에서 받고 이어 가는 자리는 소스 감사(savepoint_guard_test.go)가
// 잡는다.
func (t *Tx) ParentTurnOf(turn CloseTurn, scope FamilyScope, w ClaimWriter) (model.ParentTurn, error) {
	out := model.ParentTurn{Parent: turn.Parent, Total: turn.Total}
	// 범위 판정은 가족 · 열린 자식과 같은 judgeScope 하나다 - 실패는 *ScopeError 라, 마무리가 되감길 때 실패 원장(service 의 logFail)이
	// 원문(확인 못 한 프로젝트 이름 · 드라이버 글) 대신 겉말을 싣는다.
	in, err := judgeScope(t.ctx, t.tx, scope, turn.Parent.Project)
	if err != nil {
		return model.ParentTurn{}, err
	}
	if !in {
		out.OutOfScope = true
		return out, nil
	}
	if err := t.s.closeFaultAt(t, closeFaultView); err != nil {
		return model.ParentTurn{}, err
	}
	live, err := t.LiveClaim(turn.Parent.Project, turn.Parent.Item)
	var own ClaimOwnership
	if err == nil {
		if own, err = t.ClaimOwned(live.SessionID, w); err != nil {
			return model.ParentTurn{}, err
		}
	}
	switch {
	case errors.Is(err, ErrNotFound):
		out.Holder = model.ParentHolderNone
	case err != nil:
		return model.ParentTurn{}, err
	case own.Owns():
		out.Holder = model.ParentHolderSelf
	default:
		out.Holder, out.HolderSession = model.ParentHolderOther, live.SessionID
		// 쥔 세션이 닫힌 카드면(pick 이 닫힌 카드의 새 선점을 거절하는 것과 같은 판정 - SessionState.Closed) 그 세션은 부모를 닫으러
		// 오지 않는다. 선점은 살아 있으므로 쥔 쪽은 그대로 other 이고 표지만 단다(model.ParentTurn.HolderEnded).
		holder, err := t.GetSession(live.SessionID)
		if err != nil {
			return model.ParentTurn{}, err
		}
		out.HolderEnded = holder.State.Closed()
	}
	return out, nil
}

// 시험의 끼움 자리(Store.closeFault) 단계: 전이 셈을 읽은 뒤(같은 트랜잭션 - 닫힘과 함께 롤백) · 꼬리 쥔 세션을 읽기 전(저장점 안).
const (
	closeFaultTally = "tally"
	closeFaultView  = "view"
)

// closeFaultAt 은 시험의 끼움 자리다: closeFault 가 그 단계에서 참이면 진짜 질의 실패(0 나누기)로 트랜잭션을 버린다. 운영은 nil 이다.
func (s *Store) closeFaultAt(t *Tx, stage string) error { return s.faultAt(t, s.closeFault, stage) }

// faultAt 은 끼움 자리 hook 이 그 단계에서 참이면 진짜 질의 실패(0 나누기)로 트랜잭션을 버린다. 운영은 hook 이 nil 이다.
func (s *Store) faultAt(t *Tx, hook func(string) bool, stage string) error {
	if hook == nil || !hook(stage) {
		return nil
	}
	_, err := t.tx.ExecContext(t.ctx, `SELECT 1/0`)
	if err == nil {
		err = fmt.Errorf("끼운 실패(%s)", stage) // SQLite 는 0 나누기가 NULL 이다 - 실패를 그대로 낸다
	}
	return err
}
