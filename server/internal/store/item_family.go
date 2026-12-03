package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"

	"github.com/kweiza/flightdeck/internal/model"
)

// show 의 가족 칸(부모 요약 · 자식 n/m · 자식 목록)을 읽는 자리다. 쓰지 않는다 - 부모 칸 쓰기는 item_parent.go 하나다.

// AxisFamily 는 가족 칸의 축 이름이다(ItemSnapshot 의 보조 조회 · show 의 파생 실패 축이 같은 이름을 쓴다).
const AxisFamily = "family"

// AxisSubproject 는 갈래 축의 이름이다(가족과 같은 자리).
const AxisSubproject = "subproject"

// FamilyRead 는 스냅숏 하나에서 읽은 가족 칸이다. Err 가 있으면 그 축만 못 읽은 것이다(나머지 축은 그대로 쓴다).
type FamilyRead struct {
	Family model.ItemFamily
	Err    error
}

// familyClosedIn 은 자식 셈의 닫힘 거름이다(model.ClosedItemStates 의 자리표시 - 상태 집합을 문장에 따로 적지 않는다).
var familyClosedIn = "(" + strings.TrimSuffix(strings.Repeat("?, ", len(model.ClosedItemStates)), ", ") + ")"

// familyCountSQL 은 자식 셈이다: 전체와 닫히지 않은 수. 상한이 없다(목록 상한과 별개 - 분모는 늘 전부다).
var familyCountSQL = `SELECT count(*), count(CASE WHEN state IN ` + familyClosedIn + ` THEN NULL ELSE 1 END) FROM item WHERE ` +
	itemChildrenWhere

// familyChildrenSQL 은 자식 목록이다. 정렬은 created_at · project · id(같은 시각 · 여러 프로젝트의 같은 id 까지 가른다), 상한은
// model.FamilyChildLimit.
const familyChildrenSQL = `SELECT project, id, title, state FROM item WHERE ` + itemChildrenWhere +
	` ORDER BY created_at, project, id LIMIT ?`

// readFamily 는 항목 it 의 가족을 스냅숏 q 에서 읽는다. 셈과 목록이 같은 스냅숏이라 목록의 상태와 셈이 어긋나지 않는다.
func readFamily(ctx context.Context, q Reader, it model.Item) (model.ItemFamily, error) {
	var f model.ItemFamily
	if it.Parent != nil {
		p := model.ItemBrief{ItemRef: *it.Parent}
		var state string
		err := q.QueryRowContext(ctx, `SELECT title, state FROM item WHERE project = ? AND id = ?`, p.Project, p.Item).
			Scan(&p.Title, &state)
		switch {
		case errors.Is(err, sql.ErrNoRows):
			f.ParentMissing = true
		case err != nil:
			return model.ItemFamily{}, fmt.Errorf("부모 항목 조회 실패(project=%q id=%q): %w", clip(p.Project, 64), clip(p.Item, 64), err)
		default:
			p.State = model.ItemState(state)
		}
		f.Parent = &p
	}
	args := make([]any, 0, len(model.ClosedItemStates)+2)
	for _, st := range model.ClosedItemStates {
		args = append(args, string(st))
	}
	args = append(args, it.ID, it.Project)
	if err := q.QueryRowContext(ctx, familyCountSQL, args...).Scan(&f.Total, &f.Open); err != nil {
		return model.ItemFamily{}, fmt.Errorf("자식 셈 실패(project=%q id=%q): %w", clip(it.Project, 64), clip(it.ID, 64), err)
	}
	if f.Total == 0 {
		return f, nil
	}
	err := eachRow(ctx, q, familyChildrenSQL, []any{it.ID, it.Project, model.FamilyChildLimit}, "자식 목록", func(r *rowSet) error {
		var c model.ItemBrief
		var state string
		if err := r.Scan(&c.Project, &c.Item, &c.Title, &state); err != nil {
			return err
		}
		c.State = model.ItemState(state)
		f.Children = append(f.Children, c)
		return nil
	})
	if err != nil {
		return model.ItemFamily{}, err
	}
	return f, nil
}

// readAsideSavepoint 는 보조 조회를 가두는 저장점 이름이다. 보조 조회는 차례로 하나씩이라(겹치지 않는다) 이름 하나로 된다.
const readAsideSavepoint = "fd_read_aside"

// readAside 는 읽기 스냅숏 q 안에서 보조 축 하나(가족 · 갈래)를 저장점에 가둬 읽는다. fn 이 실패하면 저장점까지 되돌리고 그 오류를
// axisErr 로 낸다 - 트랜잭션은 살아 있어 뒤 축이 그대로 읽힌다(PG 는 문장 하나가 실패하면 트랜잭션의 뒤 문장을 다 거절한다).
// 저장점을 만들거나 되돌리거나 풀지 못했거나 ctx 가 끝났으면 그것은 스냅숏 전체의 오류(err)다.
func (s *Store) readAside(ctx context.Context, q *txConn, axis string, fn func() error) (axisErr, err error) {
	if _, err := q.ExecContext(ctx, "SAVEPOINT "+readAsideSavepoint); err != nil {
		return nil, fmt.Errorf("보조 조회(%s) 저장점 만들기 실패: %w", axis, err)
	}
	ferr := fn()
	if ferr == nil && s.asideFault != nil && s.asideFault(axis) {
		_, ferr = q.ExecContext(ctx, `SELECT 1/0`) // 시험의 끼움 자리 - 진짜 질의 실패로 트랜잭션을 버린다(운영은 nil)
	}
	if ferr != nil {
		if cerr := ctx.Err(); cerr != nil {
			return nil, cerr
		}
		if _, err := q.ExecContext(ctx, "ROLLBACK TO SAVEPOINT "+readAsideSavepoint); err != nil {
			return nil, fmt.Errorf("보조 조회(%s) 저장점 되돌리기 실패: %w (원인: %v)", axis, err, ferr)
		}
	}
	if _, err := q.ExecContext(ctx, "RELEASE SAVEPOINT "+readAsideSavepoint); err != nil {
		return nil, fmt.Errorf("보조 조회(%s) 저장점 풀기 실패: %w", axis, err)
	}
	return ferr, nil
}
