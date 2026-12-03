package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"time"

	"github.com/kweiza/flightdeck/internal/model"
)

// 카드의 서브 프로젝트 고정(item.subproject_pin, 증분 025)과 갈래 판정의 재료 읽기.
//
// ★ 고정은 칸 하나다 - 자동 갈래는 저장하지 않고 읽을 때 판정한다(service.branchScope → judge.AttachOf). 그래서 여기는 고정 쓰기 ·
// 판정 재료(정의 · 명부) · 판정할 카드(열린 · 진행 중)를 읽기만 한다.

// EventItemSubprojectPin 은 카드의 서브 프로젝트 고정을 바꾼 기록이다(item · before · after · via · 행위자). 고정 쓰기와 **같은
// 트랜잭션**의 INSERT 다(Tx.SetSubprojectPin) - 커밋 뒤 따로 남기는 예약 이벤트(LogEvent)는 커밋 직후 중단이면 빠지고, 롤백이면 안
// 바뀐 쓰기의 기록이 남는다.
const EventItemSubprojectPin = "item.subproject_pin"

// SetSubprojectPin 은 항목의 서브 프로젝트 고정을 pin(빈 글이면 자동 - NULL)으로 바꾸고 같은 트랜잭션에 item.subproject_pin 을
// 넣는다. payload 는 부른 쪽이 채운다(item · before · after · via · 행위자). 항목이 없으면 NFItem, 이벤트를 못 넣으면 그 오류다 - 부른
// 쪽이 트랜잭션을 되감는다(고정과 기록은 함께 남거나 함께 안 남는다).
//
// ★ 고정은 개정 번호(item_revision) · 열 · 사람 차례 세대를 안 바꾼다 - 칸반 표지(board.Mark)가 그대로다.
func (t *Tx) SetSubprojectPin(project, itemID, pin, sessionID string, payload map[string]any) error {
	res, err := t.tx.ExecContext(t.ctx, `UPDATE item SET subproject_pin = ? WHERE project = ? AND id = ?`,
		nullStr(pin), project, itemID)
	if err != nil {
		return writeErr(err, writeTarget{Target: TargetItem, Project: project, ID: itemID},
			"항목 서브 프로젝트 고정 갱신 실패(project=%q id=%q)", clip(project, 64), clip(itemID, 64))
	}
	if err := affectedOne(res, NFItem, project, itemID); err != nil {
		return err
	}
	body, err := json.Marshal(markTxOutcome(payload, true))
	if err != nil {
		return fmt.Errorf("서브 프로젝트 고정 기록 직렬화 실패: %w", err)
	}
	if err := t.insertEvent(time.Now(), project, sessionID, EventItemSubprojectPin, string(body)); err != nil {
		return fmt.Errorf("서브 프로젝트 고정 기록 넣기 실패(project=%q id=%q): %w", clip(project, 64), clip(itemID, 64), err)
	}
	return nil
}

// BranchSource 는 프로젝트 하나의 갈래 판정 재료다: 서브 프로젝트 정의(이름순)와 그 프로젝트가 속한 워크스페이스의 루트 · 명부
// (WorkspaceRoster). service.branchScope 가 이것으로 judge.SubprojectScope 를 한 번 짓는다.
type BranchSource struct {
	Defs    []model.Subproject
	Root    string
	Members []model.WorkspaceMember
}

// branchSource 는 BranchSource 를 읽는 면 q 에서 읽는다. 스냅숏(ReadTx)과 쓰기 트랜잭션(Tx.BranchSource)이 같은 함수를 지난다.
func branchSource(ctx context.Context, q Reader, project string) (BranchSource, error) {
	var b BranchSource
	var err error
	if b.Defs, err = subprojectDefs(ctx, q, project); err != nil {
		return BranchSource{}, err
	}
	if b.Root, b.Members, err = workspaceRoster(ctx, q, project); err != nil {
		return BranchSource{}, err
	}
	return b, nil
}

// BranchSourceIn 은 읽는 면 q(ReadTx 스냅숏)에서 BranchSource 를 읽는다 - 다른 읽기와 한 스냅숏에 묶을 자리(세션 열기 뒤 띄운 자리
// 갈래 · 받는 세션 사다리)가 별도 연결을 열지 않게.
func BranchSourceIn(ctx context.Context, q Reader, project string) (BranchSource, error) {
	return branchSource(ctx, q, project)
}

// BranchSource 는 쓰기 트랜잭션 안에서 다시 읽은 갈래 판정 재료다(고정 쓰기의 판정은 잠금 아래 값으로 한다).
func (t *Tx) BranchSource(project string) (BranchSource, error) {
	return branchSource(t.ctx, t.tx, project)
}

// BranchCard 는 갈래 집계에 들어가는 카드 하나다(열린 · 진행 중 카드의 경로와 고정만).
type BranchCard struct {
	ID    string
	State model.ItemState
	Paths []string
	Pin   string
}

// branchCardsSQL 은 갈래 집계의 카드다: 열린(open)과 진행 중(claimed) - 큐(open_items)의 뜻은 open 만이고, 갈래 · 열린 카드 집계는
// 사람이 볼 「아직 안 끝난 카드」라 진행 중을 함께 센다. 카드별 선행 조건(afterOf)은 안 읽는다 - 집계에 쓰지 않는다.
const branchCardsSQL = `SELECT id, state, paths, subproject_pin FROM item WHERE project = ? AND state IN (?, ?) ORDER BY created_at, id`

// branchCards 는 갈래 집계의 카드를 읽는 면 q 에서 읽는다(OpenSnapshot · SubprojectSnapshot 이 같은 함수를 지난다).
func branchCards(ctx context.Context, q Reader, project string) ([]BranchCard, error) {
	out := []BranchCard{}
	err := eachRow(ctx, q, branchCardsSQL, []any{project, model.ItemOpen, model.ItemClaimed}, "갈래 집계 카드",
		func(r *rowSet) error {
			var c BranchCard
			var state, paths string
			var pin sql.NullString
			if err := r.Scan(&c.ID, &state, &paths, &pin); err != nil {
				return err
			}
			c.State, c.Pin = model.ItemState(state), str(pin)
			if err := json.Unmarshal([]byte(paths), &c.Paths); err != nil {
				return fmt.Errorf("항목 paths 해석 실패(id=%q): %w", clip(c.ID, 64), err)
			}
			out = append(out, c)
			return nil
		})
	return out, err
}

// BranchRead 는 스냅숏 하나에서 읽은 갈래 축이다. Err 가 있으면 그 축만 못 읽은 것이다(나머지 축은 그대로 쓴다) - 정의 · 명부를 못
// 읽어 보드 전체가 500 이 되지 않게.
//
// ★ 스냅숏의 마지막 질의다: PG 에서 트랜잭션 안 질의가 실패하면 그 트랜잭션의 뒤 질의도 모두 실패한다. 앞 축을 다 읽은 뒤 이것을
// 읽어야 그 실패가 이 축에 갇힌다(읽기 트랜잭션은 늘 되감는다).
type BranchRead struct {
	Source BranchSource
	Cards  []BranchCard // 물은 스냅숏(OpenSnapshot · SubprojectSnapshot)에서만 찬다
	Err    error
}

// readBranch 는 BranchRead 를 읽는다. 오류는 반환하지 않고 Err 에 싣는다(그 축만 실패). ctx 가 끝났으면 그것은 스냅숏 전체의
// 오류라 그대로 낸다.
func readBranch(ctx context.Context, q Reader, project string, cards bool) (BranchRead, error) {
	b, err := branchRead(ctx, q, project, cards)
	if err != nil {
		if cerr := ctx.Err(); cerr != nil {
			return BranchRead{}, cerr
		}
	}
	return branchAxis(b, err), nil
}

// branchRead 는 갈래 재료를 읽는다(오류를 그대로 낸다 - 저장점에 가둬 읽는 쪽(ItemSnapshot)이 받는다).
func branchRead(ctx context.Context, q Reader, project string, cards bool) (BranchRead, error) {
	var b BranchRead
	src, err := branchSource(ctx, q, project)
	if err == nil && cards {
		b.Cards, err = branchCards(ctx, q, project)
	}
	if err != nil {
		return BranchRead{}, err
	}
	b.Source = src
	return b, nil
}

// branchAxis 는 갈래 읽기 결과를 축 하나로 접는다: 오류면 Err 만 찬 BranchRead(그 축만 실패).
func branchAxis(b BranchRead, err error) BranchRead {
	if err != nil {
		return BranchRead{Err: fmt.Errorf("갈래 재료(서브 프로젝트 정의 · 명부) 읽기 실패: %w", err)}
	}
	return b
}
