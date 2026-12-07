package store

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"sort"
	"strconv"
	"time"

	"github.com/jackc/pgx/v5/pgconn"

	"github.com/kweiza/flightdeck/internal/judge"
	"github.com/kweiza/flightdeck/internal/model"
)

// 서버 보드 표 보기의 선행 칩(이 카드를 막는 것 · 이 카드가 막는 것)과 마지막 판단 한 줄의 원장 재료다(스펙 「보기」 4.14.3 의 1). 칸반
// 스냅숏(BoardSnapshot)과 같은 읽기 트랜잭션의 구조 축 끝에서 읽는다 - 카드 · 선행 · 판단이 같은 시점이다. 읽기만 한다.
//
// ★ 다른 카드의 제목 · 상태는 readBoardBriefs 하나로 싣는다(부모 요약과 같은 범위 판정 - 범위 밖은 읽지도 않는다).
// ★ 술어는 기존 질의와 한 조각을 같이 쓴다: 막히는 카드 = liveDependentsSQL(Dependents · DependentItems 와 같은 판정), 마지막 판단 =
//   itemJudgmentWhere(카드 상세의 판단 전문 judgmentsForItem 과 같은 판정 · 같은 순서) - 표가 상세 · 폐기 관문과 다른 사실을 말하지 않게.

// 선행 · 마지막 판단 축의 이름이다(못 읽으면 그 축만 실패 한 줄이다).
const (
	AxisAfter        = "after"
	AxisLastJudgment = "last_judgment"
)

// asideAfterCoords 는 선행 축의 앞 저장점(원래 선행 좌표 - item_after 의 카드 행) 이름이다. 실패 한 줄은 AxisAfter 하나이고, 이 이름은 저장점 ·
// 끼움 자리(asideFault)를 가르는 데만 쓴다: 좌표를 못 읽으면 좌표도 「모름」(After nil)이고, 좌표를 읽은 뒤 막히는 카드 · 요약이 실패하면 좌표는
// 남는다(같은 스냅숏에서 다 읽은 값이다).
const asideAfterCoords = AxisAfter + "/coords"

// liveDependentsSQL 은 프로젝트 하나(첫 자리표시)의 항목을 선행으로 거는 **살아 있는**(open · claimed) 항목 행이다(item_after a · 그 항목 i).
// 판정은 COALESCE(a.dep_project, a.project) 하나다(NULL = 같은 프로젝트 - 증분 015). 폐기 관문(Dependents · DependentItems)과 보드의 막히는
// 카드가 이 한 조각을 쓴다. dep 쪽 색인은 없다(item_after 를 훑는다 - 행이 선행 관계 수뿐이다).
const liveDependentsSQL = ` FROM item_after a JOIN item i ON i.project = a.project AND i.id = a.item_id
		  WHERE COALESCE(a.dep_project, a.project) = ? AND i.state IN ('open', 'claimed')`

// itemJudgmentWhere 는 프로젝트 하나(첫 자리표시)의 항목에 걸린 판단 링크다(judgment j · judgment_link jl). target_project 가 NULL 이면 판단의
// 프로젝트다(증분 009). 카드 상세의 판단 전문(judgmentsForItem)과 표의 마지막 판단(readLastJudgments)이 이 한 조각을 쓴다.
const itemJudgmentWhere = `COALESCE(jl.target_project, j.project) = ? AND jl.target_kind = 'item'`

// BoardLinks 는 칸반 카드들의 선행 · 막히는 카드(BoardAxes.Links) · 마지막 판단(BoardAxes.LastJudgment) 축이다(물었을 때만 - 안 물은 축은
// nil). 축마다 따로 실패한다(보조 축 저장점 - readAside).
type BoardLinks struct {
	// After 는 카드 id → 그 카드의 선행(원장 seq 순서 - afterOf 와 같다)이다. 선행이 없는 카드는 키가 없다. 좌표를 못 읽었으면 nil 이고
	// AfterErr 가 찬다(「선행 없음」이 아니라 「모른다」).
	After map[string][]model.After
	// Briefs 는 카드들의 카드 선행(After 의 Item) · 막히는 카드 좌표마다의 요약이다(readBoardBriefs - 범위 밖이면 OutOfScope, 원장에 없으면
	// Missing). Dependents 는 카드 id → 그 카드를 선행으로 거는 살아 있는 항목이다(readBoardDependents - 셈 · 범위 안 앞 몇 개 좌표). 끝난
	// 카드(judge.ItemDepSatisfied)는 아무것도 막지 않아 키가 없다. 둘 중 하나라도 못 읽으면(좌표를 못 읽었어도) AfterErr 만 찬다(둘 다 nil).
	Briefs     map[model.ItemRef]BoardBrief
	Dependents map[string]BoardDeps
	AfterErr   error
	// LastJudgments 는 카드 id → 그 카드에 걸린 가장 늦은 판단이다(판단이 없는 카드는 키가 없다). 못 읽으면 JudgmentErr 만 찬다.
	LastJudgments map[string]BoardJudgmentLine
	JudgmentErr   error
}

// BoardDeps 는 카드 하나를 선행으로 거는 살아 있는 항목이다: Total 은 전부의 수, Hidden 은 그중 읽기 범위 밖 프로젝트의 수(좌표 · 제목 없이
// 센다), Refs 는 범위 안의 것 중 앞 BoardDependentsLimit 개 좌표(프로젝트 · id 순)다. 수는 셈 질의로, 좌표는 그 상한까지만 읽는다 - 카드
// 하나를 몇만 장이 기다려도 읽는 좌표 · 요약이 카드마다 상한으로 묶인다.
type BoardDeps struct {
	Refs          []model.ItemRef
	Total, Hidden int
}

// BoardDependentsLimit 는 카드 하나의 막히는 카드 좌표를 읽는 상한이다(셈은 상한 없이 전부).
const BoardDependentsLimit = 20

// BoardJudgmentLine 은 카드에 걸린 가장 늦은 판단 한 줄의 재료다. Title · Body 는 앞 judgmentLineRead 글자만 읽는다(한 줄을 짓는 데
// 그 이상이 필요 없다 - 큰 본문을 원장에서 끌어오지 않는다). 줄은 board.JudgmentLine 이 짓는다.
type BoardJudgmentLine struct {
	ID    string
	Kind  model.JudgmentKind
	At    time.Time
	Title string
	Body  string
}

// judgmentLineRead 는 마지막 판단의 제목 · 본문을 원장에서 읽는 글자 수다(board.JudgmentLineRunes 의 줄을 짓기에 넉넉하다 - 줄 상한 + 토큰
// 길이보다 길어 줄에 걸친 토큰을 가림(auth.RedactTokens)이 다 본다).
const judgmentLineRead = 400

// boardLinkBatch 는 마지막 판단 질의 하나에 싣는 카드 id 수다(자식 셈 · 카드 요약과 같은 묶음). 시험이 묶음 경계를 재려고 줄인다.
var boardLinkBatch = 500

// readBoardLinks 는 카드 cards(프로젝트 project 의 열린 · 선점 · 실은 끝남 카드)의 선행 · 마지막 판단 축 중 axes 가 물은 것을 보조 축 저장점
// 셋으로 읽는다: 원래 선행 좌표(asideAfterCoords) → 막히는 카드 · 요약(AxisAfter - 좌표를 읽었을 때만) → 마지막 판단. 축 실패는 그 축의
// 오류 칸이고, 저장점 자체의 실패 · 취소만 반환 오류다(readAside).
func (s *Store) readBoardLinks(aside *Tx, q dbtx, project string, cards []model.Item, axes BoardAxes) (BoardLinks, error) {
	var out BoardLinks
	if axes.Links {
		var err error
		if out, err = s.readBoardAfterAxis(aside, q, project, cards, axes.Scope); err != nil {
			return BoardLinks{}, err
		}
	}
	if !axes.LastJudgment {
		return out, nil
	}
	jerr, err := s.readAside(aside, AxisLastJudgment, func() error {
		return withStatementBudget(aside.ctx, q, lastJudgmentBudget, func() (rerr error) {
			out.LastJudgments, rerr = readLastJudgments(aside.ctx, q, project, cards)
			return rerr
		})
	})
	if err != nil {
		return BoardLinks{}, err
	}
	if jerr != nil {
		out.LastJudgments, out.JudgmentErr = nil, fmt.Errorf("마지막 판단 읽기 실패: %w", jerr)
	}
	return out, nil
}

// lastJudgmentBudget 은 마지막 판단 축 문장 하나(카드 묶음 하나)의 시간 상한이다. 카드마다 걸린 판단을 판단 시각으로 줄 세워 한 행을
// 고르므로(judgment_link_by_target 에는 시각이 없다) 판단이 몇만 건 걸린 카드는 그 수만큼 읽는다 - 넘으면 이 축만 실패한다(실패 한 줄
// last_judgment · 막힘을 모른다). 칸반 · 표 · 대시보드 한 장이 그 카드 하나에 서지 않는다. 시험이 경계를 재려고 줄인다.
var lastJudgmentBudget = 2 * time.Second

// withStatementBudget 은 fn 의 문장마다 시간 상한 d 를 건다(statement_timeout 을 이 트랜잭션에만 - set_config 의 is_local). fn 이 끝나면
// 앞 값으로 되돌린다. fn 이 실패하면 되돌리지 않는다 - 부른 쪽의 보조 축 저장점(readAside)이 되감으며 설정도 함께 되돌아간다(Postgres 는
// 되감긴 하위 트랜잭션의 설정 변경을 버린다). 상한을 넘은 오류는 그 상한을 말한다.
func withStatementBudget(ctx context.Context, q dbtx, d time.Duration, fn func() error) error {
	var prev string
	if err := q.QueryRowContext(ctx, `SELECT current_setting('statement_timeout')`).Scan(&prev); err != nil {
		return fmt.Errorf("문장 시간 상한 읽기 실패: %w", err)
	}
	if _, err := q.ExecContext(ctx, `SELECT set_config('statement_timeout', ?, true)`, millis(max(d, time.Millisecond))); err != nil { // 0 은 「상한 없음」이다
		return fmt.Errorf("문장 시간 상한 걸기 실패: %w", err)
	}
	if err := fn(); err != nil {
		if pe := (*pgconn.PgError)(nil); errors.As(err, &pe) && pe.Code == pgQueryCanceled {
			return fmt.Errorf("시간 상한(%s)을 넘었다: %w", d, err)
		}
		return err
	}
	if _, err := q.ExecContext(ctx, `SELECT set_config('statement_timeout', ?, true)`, prev); err != nil {
		return fmt.Errorf("문장 시간 상한 되돌리기 실패: %w", err)
	}
	return nil
}

// pgQueryCanceled 는 문장이 시간 상한(statement_timeout)으로 끊긴 SQLSTATE 다.
const pgQueryCanceled = "57014"

// readBoardAfterAxis 는 선행 축(선행 좌표 → 막히는 카드 · 요약)이다 - readBoardLinks 의 앞 두 저장점.
func (s *Store) readBoardAfterAxis(aside *Tx, q dbtx, project string, cards []model.Item, scope FamilyScope) (BoardLinks, error) {
	ctx := aside.ctx
	var out BoardLinks
	cerr, err := s.readAside(aside, asideAfterCoords, func() (rerr error) {
		out.After, rerr = readBoardAfter(ctx, q, project, cards)
		return rerr
	})
	if err != nil {
		return BoardLinks{}, err
	}
	if cerr != nil {
		out.After, out.AfterErr = nil, fmt.Errorf("선행 좌표 읽기 실패: %w", cerr)
	} else {
		aerr, err := s.readAside(aside, AxisAfter, func() (rerr error) {
			if out.Dependents, rerr = readBoardDependents(ctx, q, project, cards, scope); rerr != nil {
				return rerr
			}
			out.Briefs, rerr = readBoardBriefs(ctx, q, linkRefs(project, cards, out.After, out.Dependents), scope)
			return rerr
		})
		if err != nil {
			return BoardLinks{}, err
		}
		if aerr != nil {
			out.Briefs, out.Dependents, out.AfterErr = nil, nil, fmt.Errorf("선행 · 막히는 카드 읽기 실패: %w", aerr)
		}
	}
	return out, nil
}

// readBoardDependents 는 카드 cards 마다 그 카드를 선행으로 거는 살아 있는 항목이다(liveDependentsSQL - 폐기 관문과 같은 판정). 끝난 카드는
// 묻지 않는다(judge.ItemDepSatisfied - 선행 판정과 같은 함수: 끝난 선행은 충족이라 아무것도 막지 않는다). 질의는 둘이다(카드 수 · 팬아웃과
// 무관): 셈(막히는 카드 · 그 항목의 프로젝트마다 COUNT) → 프로젝트마다 읽기 범위를 한 번 잰 뒤(judgeScope - 요약과 같은 판정) → 범위 안
// 프로젝트의 좌표만 카드마다 앞 BoardDependentsLimit 개(row_number). 범위 밖은 수(Hidden)로만 남고 좌표를 읽지 않는다. 범위 판정 · 읽기 실패는
// 오류다(「없음」으로 접지 않는다).
func readBoardDependents(ctx context.Context, q dbtx, project string, cards []model.Item, scope FamilyScope) (map[string]BoardDeps, error) {
	out := map[string]BoardDeps{}
	ids := make([]string, 0, len(cards))
	for _, it := range cards {
		if !judge.ItemDepSatisfied(it.State) {
			ids = append(ids, it.ID)
		}
	}
	if len(ids) == 0 {
		return out, nil
	}
	sort.Strings(ids) // 질의를 고정한다(같은 입력에 같은 질의)
	type count struct {
		dep, project string
		n            int
	}
	var counts []count
	if err := eachRow(ctx, q, `SELECT a.dep_item, a.project, COUNT(DISTINCT a.item_id)`+liveDependentsSQL+
		` AND a.dep_item = ANY(?::text[]) GROUP BY a.dep_item, a.project ORDER BY a.dep_item, a.project`, []any{project, ids}, "막히는 카드 수",
		func(r *rowSet) error {
			var c count
			if err := r.Scan(&c.dep, &c.project, &c.n); err != nil {
				return err
			}
			counts = append(counts, c)
			return nil
		}); err != nil {
		return nil, err
	}
	in := map[string]bool{}
	for _, c := range counts { // 프로젝트는 셈의 차례(dep · 프로젝트 순)대로 한 번씩 잰다
		if _, ok := in[c.project]; ok {
			continue
		}
		ok, err := judgeScope(ctx, q, scope, c.project)
		if err != nil {
			return nil, err
		}
		in[c.project] = ok
	}
	var deps, projects []string
	for _, c := range counts {
		d := out[c.dep]
		d.Total += c.n
		if !in[c.project] {
			d.Hidden += c.n
		} else {
			if len(deps) == 0 || deps[len(deps)-1] != c.dep {
				deps = append(deps, c.dep)
			}
			if !slices.Contains(projects, c.project) {
				projects = append(projects, c.project)
			}
		}
		out[c.dep] = d
	}
	if len(deps) == 0 {
		return out, nil
	}
	err := eachRow(ctx, q, `SELECT dep_item, project, item_id FROM (SELECT d.dep_item, d.project, d.item_id, row_number() OVER (PARTITION BY `+
		`d.dep_item ORDER BY d.project, d.item_id) AS rn FROM (SELECT DISTINCT a.dep_item, a.project, a.item_id`+liveDependentsSQL+
		` AND a.dep_item = ANY(?::text[]) AND a.project = ANY(?::text[])) d) x WHERE rn <= ? ORDER BY dep_item, rn`,
		[]any{project, deps, projects, BoardDependentsLimit}, "막히는 카드", func(r *rowSet) error {
			var dep, p, id string
			if err := r.Scan(&dep, &p, &id); err != nil {
				return err
			}
			d := out[dep]
			d.Refs = append(d.Refs, model.ItemRef{Project: p, Item: id})
			out[dep] = d
			return nil
		})
	return out, err
}

// linkRefs 는 요약을 읽을 좌표다: 카드들의 카드 선행(빈 프로젝트 = 이 프로젝트)과 막히는 카드(범위 안 앞 몇 개). 순수 함수다.
func linkRefs(project string, cards []model.Item, after map[string][]model.After, deps map[string]BoardDeps) []model.ItemRef {
	var refs []model.ItemRef
	for _, it := range cards {
		for _, a := range after[it.ID] {
			if a.Item != "" {
				refs = append(refs, AfterRef(project, a))
			}
		}
	}
	for _, it := range cards {
		refs = append(refs, deps[it.ID].Refs...)
	}
	return refs
}

// AfterRef 는 프로젝트 project 의 항목에 걸린 카드 선행 a 의 좌표다(빈 프로젝트 = 같은 프로젝트 - 증분 015). 순수 함수다.
func AfterRef(project string, a model.After) model.ItemRef {
	if a.Project != "" {
		project = a.Project
	}
	return model.ItemRef{Project: project, Item: a.Item}
}

// readLastJudgments 는 카드 cards 마다 그 카드에 걸린 가장 늦은 판단이다(itemJudgmentWhere - 상세 판단 전문의 첫 판단과 같은 판정 · 같은
// 순서 at DESC, id DESC). 질의는 카드 id 묶음(boardLinkBatch)마다 하나이고, 카드마다 한 행만 고른다(LATERAL ... LIMIT 1 -
// judgment_link_by_target 색인 + judgment 기본 키): 제목 · 본문의 앞 몇백 자는 고른 한 행에서만 잘라 읽는다(걸린 판단 전부를 풀지 않는다).
func readLastJudgments(ctx context.Context, q dbtx, project string, cards []model.Item) (map[string]BoardJudgmentLine, error) {
	out := map[string]BoardJudgmentLine{}
	ids := make([]string, 0, len(cards))
	for _, it := range cards {
		ids = append(ids, it.ID)
	}
	sort.Strings(ids) // 질의 순서를 고정한다(같은 입력에 같은 질의)
	read := strconv.Itoa(judgmentLineRead)
	for len(ids) > 0 {
		n := min(len(ids), boardLinkBatch)
		args := []any{ids[:n:n], project}
		ids = ids[n:]
		if err := eachRow(ctx, q, `SELECT t.id, l.id, l.kind, l.at, l.title, l.body FROM unnest(?::text[]) AS t(id) CROSS JOIN LATERAL (`+
			`SELECT j.id, j.kind, j.at, substr(COALESCE(j.title, ''), 1, `+read+`) AS title, substr(j.body, 1, `+read+`) AS body FROM judgment j `+
			`JOIN judgment_link jl ON jl.judgment_id = j.id WHERE `+itemJudgmentWhere+` AND jl.target_id = t.id ORDER BY j.at DESC, j.id DESC LIMIT 1) l`,
			args, "카드의 마지막 판단", func(r *rowSet) error {
				var item, at, kind string
				var l BoardJudgmentLine
				if err := r.Scan(&item, &l.ID, &kind, &at, &l.Title, &l.Body); err != nil {
					return err
				}
				t, err := parseTime(at)
				if err != nil {
					return err
				}
				l.Kind, l.At = model.JudgmentKind(kind), t
				out[item] = l
				return nil
			}); err != nil {
			return nil, err
		}
	}
	return out, nil
}
