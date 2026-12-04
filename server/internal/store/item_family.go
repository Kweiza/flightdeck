package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"unicode/utf8"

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

// ScopeReader 는 읽기 범위 판정의 재료(세션 · 프로젝트 · 워크스페이스 명부)를 읽는 면이다. *Store 가 단발로, 스냅숏(ItemSnapshot)은 그
// 읽기 트랜잭션 안에서 만족한다 - 워크스페이스 관문(service) 하나가 두 자리에서 같은 함수로 읽는다(관문을 복제하지 않는다).
type ScopeReader interface {
	GetSession(ctx context.Context, id string) (model.Session, error)
	GetProject(ctx context.Context, id string) (model.Project, error)
	WorkspaceRoster(ctx context.Context, project string) (string, []model.WorkspaceMember, error)
}

// FamilyScope 는 가족 좌표의 프로젝트가 호출자의 읽기 범위 안인가다(r 은 같은 스냅숏). 오류는 그 판정을 못 한 것이다 - 가족 축의 실패가
// 된다(범위 안 · 밖 어느 쪽으로도 접지 않는다). nil 이면 전부 범위 안이다(범위를 모르는 호출 - 시험 · 세션 없는 show 와 같은 뜻).
type FamilyScope func(ctx context.Context, r ScopeReader, project string) (bool, error)

// snapScope 는 읽기 트랜잭션 q 위의 ScopeReader 다.
type snapScope struct{ q dbtx }

func (r snapScope) GetSession(ctx context.Context, id string) (model.Session, error) {
	return getSession(ctx, r.q, id)
}
func (r snapScope) GetProject(ctx context.Context, id string) (model.Project, error) {
	return getProject(ctx, r.q, id)
}
func (r snapScope) WorkspaceRoster(ctx context.Context, project string) (string, []model.WorkspaceMember, error) {
	return workspaceRoster(ctx, r.q, project)
}

// ScopeError 는 읽기 범위(FamilyScope) 판정의 실패다. Project 는 아직 열람을 확인하지 못한 좌표라 이 오류의 글은 서버 로그에만 싣는다
// - 응답 · 원장에는 service 가 겉말을 낸다(scopeSafe). 판정 실패는 범위 안 · 밖 어느 쪽으로도 접지 않는다.
type ScopeError struct {
	Project string
	Err     error
}

func (e *ScopeError) Error() string {
	return fmt.Sprintf("읽기 범위 판정 실패(project=%q): %v", clip(e.Project, 64), e.Err)
}

func (e *ScopeError) Unwrap() error { return e.Err }

// judgeScope 는 좌표 프로젝트 project 에 scope 를 q(같은 스냅숏 · 같은 트랜잭션) 위에서 건다 - 가족 · 열린 자식이 이 하나를 지난다.
// scope 가 nil 이면 범위 안이다. 실패는 *ScopeError 다.
func judgeScope(ctx context.Context, q dbtx, scope FamilyScope, project string) (bool, error) {
	if scope == nil {
		return true, nil
	}
	in, err := scope(ctx, snapScope{q}, project)
	if err != nil {
		return false, &ScopeError{Project: project, Err: err}
	}
	return in, nil
}

// familyClosedIn 은 자식 셈의 닫힘 거름이다(model.ClosedItemStates 의 자리표시 - 상태 집합을 문장에 따로 적지 않는다).
var familyClosedIn = "(" + strings.TrimSuffix(strings.Repeat("?, ", len(model.ClosedItemStates)), ", ") + ")"

// familyCountSQL 은 자식 셈을 프로젝트마다 낸다: 전체와 닫히지 않은 수. 상한이 없다(목록 상한과 별개 - 분모는 늘 전부다). 프로젝트로
// 묶는 것은 읽기 범위를 프로젝트마다 재기 위해서다(범위 밖 수를 좌표 없이 셈에 남긴다).
var familyCountSQL = `SELECT project, count(*), count(CASE WHEN state IN ` + familyClosedIn + ` THEN NULL ELSE 1 END) FROM item WHERE ` +
	itemChildrenWhere + ` GROUP BY project ORDER BY project`

// familyTitleCol 은 가족 칸의 제목 칸이다: 상한보다 한 룬 더 읽어(잘렸는지 가른다) 큰 제목을 원장에서 통째로 끌어오지 않는다.
var familyTitleCol = `substr(title, 1, ` + strconv.Itoa(model.FamilyTitleLimit+1) + `)`

// familyChildrenSQL 은 범위 안 프로젝트(뒤에 붙는 IN 목록)의 자식 목록이다. 정렬은 created_at · project · id(같은 시각 · 여러 프로젝트의
// 같은 id 까지 가른다), 상한은 model.FamilyChildLimit.
func familyChildrenSQL(projects int) string {
	return `SELECT project, id, ` + familyTitleCol + `, state FROM item WHERE ` + itemChildrenWhere + ` AND project IN (` +
		strings.TrimSuffix(strings.Repeat("?, ", projects), ", ") + `) ORDER BY created_at, project, id LIMIT ?`
}

// familyTitle 은 읽은 제목(상한 + 1 룬까지)을 상한에서 자르고 잘렸는지를 낸다.
func familyTitle(s string) (string, bool) {
	if utf8.RuneCountInString(s) <= model.FamilyTitleLimit {
		return s, false
	}
	return string([]rune(s)[:model.FamilyTitleLimit]), true
}

// readFamily 는 항목 it 의 가족을 스냅숏 q 에서 읽는다. 셈과 목록 · 범위 판정이 같은 스냅숏이라 목록의 상태와 셈이 어긋나지 않는다.
// 범위 밖 좌표(scope)는 제목 · 상태를 읽지도 않는다.
func readFamily(ctx context.Context, q dbtx, it model.Item, scope FamilyScope) (model.ItemFamily, error) {
	inScope := func(project string) (bool, error) { return judgeScope(ctx, q, scope, project) }

	var f model.ItemFamily
	if it.Parent != nil {
		in, err := inScope(it.Parent.Project)
		if err != nil {
			return model.ItemFamily{}, err
		}
		if !in {
			f.ParentOutOfScope = true
		} else {
			p := model.ItemBrief{ItemRef: *it.Parent}
			var title, state string
			err := q.QueryRowContext(ctx, `SELECT `+familyTitleCol+`, state FROM item WHERE project = ? AND id = ?`, p.Project, p.Item).
				Scan(&title, &state)
			switch {
			case errors.Is(err, sql.ErrNoRows):
				f.ParentMissing = true
			case err != nil:
				return model.ItemFamily{}, fmt.Errorf("부모 항목 조회 실패(project=%q id=%q): %w", clip(p.Project, 64), clip(p.Item, 64), err)
			default:
				p.Title, p.TitleTruncated = familyTitle(title)
				p.State = model.ItemState(state)
			}
			f.Parent = &p
		}
	}

	args := make([]any, 0, len(model.ClosedItemStates)+2)
	for _, st := range model.ClosedItemStates {
		args = append(args, string(st))
	}
	args = append(args, it.ID, it.Project)
	type projectCount struct {
		project     string
		total, open int
	}
	var counts []projectCount
	if err := eachRow(ctx, q, familyCountSQL, args, "자식 셈", func(r *rowSet) error {
		var c projectCount
		if err := r.Scan(&c.project, &c.total, &c.open); err != nil {
			return err
		}
		counts = append(counts, c)
		return nil
	}); err != nil {
		return model.ItemFamily{}, err
	}
	listArgs := []any{it.ID, it.Project}
	listable := 0
	for _, c := range counts {
		f.Total += c.total
		f.Open += c.open
		in, err := inScope(c.project)
		if err != nil {
			return model.ItemFamily{}, err
		}
		if !in {
			f.OutOfScope += c.total
			continue
		}
		listArgs = append(listArgs, c.project)
		listable++
	}
	if listable == 0 {
		return f, nil
	}
	listArgs = append(listArgs, model.FamilyChildLimit)
	err := eachRow(ctx, q, familyChildrenSQL(listable), listArgs, "자식 목록", func(r *rowSet) error {
		var c model.ItemBrief
		var title, state string
		if err := r.Scan(&c.Project, &c.Item, &title, &state); err != nil {
			return err
		}
		c.Title, c.TitleTruncated = familyTitle(title)
		c.State = model.ItemState(state)
		f.Children = append(f.Children, c)
		return nil
	})
	if err != nil {
		return model.ItemFamily{}, err
	}
	f.Truncated = f.Unlisted() > 0
	return f, nil
}

// readAside 는 읽기 스냅숏 t 안에서 보조 축 하나(가족 · 갈래)를 저장점(Tx.Savepoint - 저장점 규칙은 그 하나다)에 가둬 읽는다. fn 이
// 실패하면 저장점까지 되돌리고 그 오류를 axisErr 로 낸다 - 트랜잭션은 살아 있어 뒤 축이 그대로 읽힌다(PG 는 문장 하나가 실패하면
// 트랜잭션의 뒤 문장을 다 거절한다). 저장점을 만들거나 되돌리거나 풀지 못했으면(*SavepointError - 트랜잭션은 망가진 것으로 표시된다)
// 또는 ctx 가 끝났으면 그것은 스냅숏 전체의 오류(err)다.
func (s *Store) readAside(t *Tx, axis string, fn func() error) (axisErr, err error) {
	ferr := t.Savepoint(func(sp *Tx) error {
		if err := fn(); err != nil {
			return err
		}
		if s.asideFault != nil && s.asideFault(axis) {
			_, err := sp.tx.ExecContext(sp.ctx, `SELECT 1/0`) // 시험의 끼움 자리 - 진짜 질의 실패로 트랜잭션을 버린다(운영은 nil)
			return err
		}
		return nil
	})
	if ferr == nil {
		return nil, nil
	}
	if spe := (*SavepointError)(nil); errors.As(ferr, &spe) {
		return nil, fmt.Errorf("보조 조회(%s): %w", axis, ferr)
	}
	if cerr := t.ctx.Err(); cerr != nil {
		return nil, cerr
	}
	return ferr, nil
}

// openChildCountSQL 은 거름 where 에 걸린 부모마다 · 자식 프로젝트마다의 열린 자식 수다. 상한이 없다 - 판정은 범위와 무관하게 전부
// 센다. 프로젝트로 묶는 것은 읽기 범위를 프로젝트마다 재기 위해서다(범위 밖은 수로만 남긴다).
func openChildCountSQL(where string) string {
	return `SELECT parent_id, project, count(*) FROM item WHERE ` + where + ` AND state NOT IN ` + familyClosedIn +
		` GROUP BY parent_id, project ORDER BY parent_id, project`
}

// openChildListSQL 은 범위 안 프로젝트(IN 목록)의 열린 자식을 부모마다 앞 몇 개(마지막 자리표시)씩 낸다. 정렬은 가족 목록과 같다
// (created_at · project · id). 범위 밖 프로젝트를 IN 목록에서 뺀 **뒤** 부모마다 자른다 - 앞 몇 개를 고른 뒤 가리면 보이는 자식의
// 명령까지 사라진다.
func openChildListSQL(where string, projects int) string {
	return `SELECT parent_id, project, id FROM (SELECT parent_id, project, id, row_number() OVER (PARTITION BY parent_id ` +
		`ORDER BY created_at, project, id) AS rn FROM item WHERE ` + where + ` AND state NOT IN ` + familyClosedIn + ` AND project IN (` +
		strings.TrimSuffix(strings.Repeat("?, ", projects), ", ") + `)) c WHERE rn <= ? ORDER BY parent_id, rn`
}

// readOpenChildren 은 거름 where(자리표시 값 whereArgs)에 걸린 부모들의 열린 자식을 q 에서 읽는다(부모 id → 셈 · 범위 안 앞 limit 개).
// 셈과 목록 · 범위 판정이 같은 스냅숏 · 같은 트랜잭션이고, 질의는 부모 수와 무관하게 둘이다(셈 하나 · 목록 하나). 범위 밖 프로젝트의
// 자식은 좌표를 읽지 않고 수(Hidden)로만 낸다. 열린 자식이 없는 부모는 키가 없다(빈 값이 답이다). 읽기 · 범위 판정의 실패는 오류다 -
// 「열린 자식 없음」으로 접지 않는다(안 보임은 없음이 아니다).
func readOpenChildren(ctx context.Context, q dbtx, where string, whereArgs []any, scope FamilyScope, limit int) (
	map[string]model.OpenChildren, error) {
	args := append([]any(nil), whereArgs...)
	for _, st := range model.ClosedItemStates {
		args = append(args, string(st))
	}
	type parentCount struct {
		parent, project string
		open            int
	}
	var counts []parentCount
	if err := eachRow(ctx, q, openChildCountSQL(where), args, "열린 자식 셈", func(r *rowSet) error {
		var c parentCount
		if err := r.Scan(&c.parent, &c.project, &c.open); err != nil {
			return err
		}
		counts = append(counts, c)
		return nil
	}); err != nil {
		return nil, err
	}
	out := map[string]model.OpenChildren{}
	judged := map[string]bool{}
	listArgs := append([]any(nil), args...)
	listable := 0
	for _, c := range counts {
		in, seen := judged[c.project]
		if !seen {
			var err error
			if in, err = judgeScope(ctx, q, scope, c.project); err != nil {
				return nil, err
			}
			judged[c.project] = in
			if in {
				listArgs = append(listArgs, c.project)
				listable++
			}
		}
		oc := out[c.parent]
		oc.Total += c.open
		if !in {
			oc.Hidden += c.open
		}
		out[c.parent] = oc
	}
	if listable == 0 || limit <= 0 {
		return out, nil
	}
	listArgs = append(listArgs, limit)
	if err := eachRow(ctx, q, openChildListSQL(where, listable), listArgs, "열린 자식 목록", func(r *rowSet) error {
		var parent string
		var c model.ItemRef
		if err := r.Scan(&parent, &c.Project, &c.Item); err != nil {
			return err
		}
		oc := out[parent]
		oc.Listed = append(oc.Listed, c)
		out[parent] = oc
		return nil
	}); err != nil {
		return nil, err
	}
	return out, nil
}

// openChildrenBatch 는 OpenChildrenOfParents 가 한 문장에 싣는 부모 id 수다. 넘으면 잘라 같은 읽기 스냅숏에서 여러 번 묻는다(자리표시 수를
// 묶는다 - 넘침을 빈 결과로 접지 않는다).
const openChildrenBatch = 500

// parentsChildrenWhere 는 프로젝트 하나(마지막 자리표시)의 부모 id n 개(IN 목록)를 가리키는 자식의 거름이다. `parent_id IN (…)` 은
// 부분 색인 item_by_parent 의 조건(parent_id IS NOT NULL)을 함의해 그 색인의 parent_id 범위로 읽는다(쓰기 잠금 안의 부모 하나 거름
// itemChildrenWhere 와 같은 꼴).
func parentsChildrenWhere(n int) string {
	return `parent_id IN (` + strings.TrimSuffix(strings.Repeat("?, ", n), ", ") + `) AND COALESCE(parent_project, project) = ?`
}

// OpenChildrenOfParents 는 프로젝트 project 의 부모 카드 parents(추천 후보 id)마다(부모 id → 값) 열린 자식을 한 읽기 스냅숏에서 읽는다
// (추천 후보 묶음의 재료 - 쓰기 잠금 밖). limit 은 부모마다 범위 안 목록의 수다. 후보가 아닌 부모(이미 닫힌 부모 등)의 자식은 읽지도
// 범위를 재지도 않는다 - 그 범위 판정 하나의 실패가 무관한 후보의 추천을 깨지 않게. 후보가 없으면 조회하지 않는다(빈 값).
func (s *Store) OpenChildrenOfParents(ctx context.Context, project string, parents []string, scope FamilyScope, limit int) (
	map[string]model.OpenChildren, error) {
	out := map[string]model.OpenChildren{}
	seen := make(map[string]bool, len(parents))
	ids := make([]string, 0, len(parents))
	for _, id := range parents {
		if !seen[id] {
			seen[id] = true
			ids = append(ids, id)
		}
	}
	if len(ids) == 0 {
		return out, nil
	}
	err := s.readTx(ctx, func(q *txConn) error {
		for rest := ids; len(rest) > 0; {
			n := min(len(rest), openChildrenBatch)
			args := make([]any, 0, n+1)
			for _, id := range rest[:n] {
				args = append(args, id)
			}
			args = append(args, project)
			rest = rest[n:]
			m, err := readOpenChildren(ctx, q, parentsChildrenWhere(n), args, scope, limit)
			if err != nil {
				return err
			}
			for k, v := range m {
				out[k] = v
			}
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}

// OpenChildren 은 쓰기 트랜잭션 안에서 부모 parent 하나의 열린 자식을 다시 읽는다(명시 선점의 잠금 안 재판정 - 부모 좌표의 색인 범위
// 하나로 읽고, 범위 판정도 같은 트랜잭션 위에서 잰다).
func (t *Tx) OpenChildren(parent model.ItemRef, scope FamilyScope, limit int) (model.OpenChildren, error) {
	m, err := readOpenChildren(t.ctx, t.tx, itemChildrenWhere, []any{parent.Item, parent.Project}, scope, limit)
	return m[parent.Item], err
}

// childCountSQL 은 프로젝트 하나의 부모 id n 개(parentsChildrenWhere)를 가리키는 자식 셈을 부모 id 마다 낸다(전체 · 닫히지 않은 수 -
// familyCountSQL 과 같은 뜻). 색인 item_by_parent 의 parent_id 범위로 읽는다 - 프로젝트의 부모 있는 행 전체(다른 프로젝트 가족 이력까지)를
// 훑지 않는다. 읽기 스냅숏의 조회다(쓰기 잠금 밖).
func childCountSQL(n int) string {
	return `SELECT parent_id, count(*), count(CASE WHEN state IN ` + familyClosedIn + ` THEN NULL ELSE 1 END) FROM item WHERE ` +
		parentsChildrenWhere(n) + ` GROUP BY parent_id ORDER BY parent_id`
}

// childCountBatch 는 자식 셈 질의 하나에 싣는 부모 id 수다(자리표시 수 상한을 넉넉히 밑돈다).
const childCountBatch = 500

// readChildCountsOf 는 프로젝트 project 의 카드 ids(이번 응답에 실을 카드 - 칸반 · 대시보드) 중 자식이 있는 것의 자식 셈이다(카드 id →
// 셈). 자식의 프로젝트 · 읽기 범위와 무관하게 센다 - 수만 내고 자식 좌표 · 제목은 싣지 않는다(show 가족의 셈과 같다). 질의는 ids 묶음마다
// 하나다(카드 수 / childCountBatch). 응답에 안 싣는 카드(과거 부모)의 자식은 읽지도 않는다. ids 가 없으면 조회하지 않는다.
func readChildCountsOf(ctx context.Context, q dbtx, project string, ids []string) (map[string]model.ChildCount, error) {
	out := map[string]model.ChildCount{}
	rest := slices.Compact(slices.Sorted(slices.Values(ids))) // 질의 순서를 고정하고 같은 id 를 두 번 싣지 않는다
	for len(rest) > 0 {
		n := min(len(rest), childCountBatch)
		args := make([]any, 0, len(model.ClosedItemStates)+n+1)
		for _, st := range model.ClosedItemStates {
			args = append(args, string(st))
		}
		for _, id := range rest[:n] {
			args = append(args, id)
		}
		args = append(args, project)
		rest = rest[n:]
		if err := eachRow(ctx, q, childCountSQL(n), args, "카드 자식 셈", func(r *rowSet) error {
			var id string
			var c model.ChildCount
			if err := r.Scan(&id, &c.Total, &c.Open); err != nil {
				return err
			}
			out[id] = c
			return nil
		}); err != nil {
			return nil, err
		}
	}
	return out, nil
}
