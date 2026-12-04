package store

import (
	"context"
	"fmt"
	"sort"
	"strconv"
	"strings"
	"time"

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

// liveDependentsSQL 은 프로젝트 하나(첫 자리표시)의 항목을 선행으로 거는 **살아 있는**(open · claimed) 항목 행이다(item_after a · 그 항목 i).
// 판정은 COALESCE(a.dep_project, a.project) 하나다(NULL = 같은 프로젝트 - 증분 015). 폐기 관문(Dependents · DependentItems)과 보드의 막히는
// 카드가 이 한 조각을 쓴다. dep 쪽 색인은 없다(item_after 를 한 번 훑는다 - 행이 선행 관계 수뿐이다).
const liveDependentsSQL = ` FROM item_after a JOIN item i ON i.project = a.project AND i.id = a.item_id
		  WHERE COALESCE(a.dep_project, a.project) = ? AND i.state IN ('open', 'claimed')`

// itemJudgmentWhere 는 프로젝트 하나(첫 자리표시)의 항목에 걸린 판단 링크다(judgment j · judgment_link jl). target_project 가 NULL 이면 판단의
// 프로젝트다(증분 009). 카드 상세의 판단 전문(judgmentsForItem)과 표의 마지막 판단(readLastJudgments)이 이 한 조각을 쓴다.
const itemJudgmentWhere = `COALESCE(jl.target_project, j.project) = ? AND jl.target_kind = 'item'`

// BoardLinks 는 칸반 카드들의 선행 · 막히는 카드 · 마지막 판단 축이다. 축마다 따로 실패한다(보조 축 저장점 - readAside).
type BoardLinks struct {
	// Briefs 는 카드들의 카드 선행(After.Item) · 막히는 카드 좌표마다의 요약이다(readBoardBriefs - 범위 밖이면 OutOfScope, 원장에 없으면
	// Missing). Dependents 는 카드 id → 그 카드를 선행으로 거는 살아 있는 항목 좌표(프로젝트 · id 순, 상한 없음 - 서비스가 자른다)다.
	// 둘 중 하나라도 못 읽으면 AfterErr 만 찬다(둘 다 nil - 「선행 없음」이 아니라 「모른다」).
	Briefs     map[model.ItemRef]BoardBrief
	Dependents map[string][]model.ItemRef
	AfterErr   error
	// LastJudgments 는 카드 id → 그 카드에 걸린 가장 늦은 판단이다(판단이 없는 카드는 키가 없다). 못 읽으면 JudgmentErr 만 찬다.
	LastJudgments map[string]BoardJudgmentLine
	JudgmentErr   error
}

// BoardJudgmentLine 은 카드에 걸린 가장 늦은 판단 한 줄의 재료다. Title · Body 는 앞 judgmentLineRead 글자만 읽는다(한 줄을 짓는 데
// 그 이상이 필요 없다 - 큰 본문을 원장에서 끌어오지 않는다). 줄은 board.JudgmentLine 이 짓는다.
type BoardJudgmentLine struct {
	ID    string
	Kind  model.JudgmentKind
	At    time.Time
	Title string
	Body  string
}

// judgmentLineRead 는 마지막 판단의 제목 · 본문을 원장에서 읽는 글자 수다(board.JudgmentLineRunes 의 줄을 짓기에 넉넉하다).
const judgmentLineRead = 400

// boardLinkBatch 는 마지막 판단 질의 하나에 싣는 카드 id 수다(자식 셈 · 카드 요약과 같은 묶음). 시험이 묶음 경계를 재려고 줄인다.
var boardLinkBatch = 500

// readBoardLinks 는 카드 cards(프로젝트 project 의 열린 · 선점 · 실은 끝남 카드)의 선행 · 마지막 판단 축을 보조 축 저장점 둘로 읽는다.
// 축 실패는 그 축의 오류 칸이고, 저장점 자체의 실패 · 취소만 반환 오류다(readAside).
func (s *Store) readBoardLinks(aside *Tx, q dbtx, project string, cards []model.Item, scope FamilyScope) (BoardLinks, error) {
	ctx := aside.ctx
	var out BoardLinks
	aerr, err := s.readAside(aside, AxisAfter, func() (rerr error) {
		if out.Dependents, rerr = readLiveDependents(ctx, q, project, cards); rerr != nil {
			return rerr
		}
		out.Briefs, rerr = readBoardBriefs(ctx, q, linkRefs(project, cards, out.Dependents), scope)
		return rerr
	})
	if err != nil {
		return BoardLinks{}, err
	}
	if aerr != nil {
		out.Briefs, out.Dependents, out.AfterErr = nil, nil, fmt.Errorf("선행 · 막히는 카드 읽기 실패: %w", aerr)
	}
	jerr, err := s.readAside(aside, AxisLastJudgment, func() (rerr error) {
		out.LastJudgments, rerr = readLastJudgments(ctx, q, project, cards)
		return rerr
	})
	if err != nil {
		return BoardLinks{}, err
	}
	if jerr != nil {
		out.LastJudgments, out.JudgmentErr = nil, fmt.Errorf("마지막 판단 읽기 실패: %w", jerr)
	}
	return out, nil
}

// readLiveDependents 는 카드 cards 마다 그 카드를 선행으로 거는 살아 있는 항목 좌표다(liveDependentsSQL - 질의 하나). 카드가 아닌 선행(읽은
// 장 밖 닫힌 항목)을 가리키는 행은 버린다. 같은 (항목, 선행)이 여러 행이어도 한 번이다. 좌표는 프로젝트 · id 순이다.
func readLiveDependents(ctx context.Context, q dbtx, project string, cards []model.Item) (map[string][]model.ItemRef, error) {
	out := map[string][]model.ItemRef{}
	if len(cards) == 0 {
		return out, nil
	}
	here := make(map[string]bool, len(cards))
	for _, it := range cards {
		here[it.ID] = true
	}
	err := eachRow(ctx, q, `SELECT DISTINCT a.dep_item, a.project, a.item_id`+liveDependentsSQL+
		` AND a.dep_item IS NOT NULL ORDER BY a.dep_item, a.project, a.item_id`, []any{project}, "막히는 카드", func(r *rowSet) error {
		var dep, p, id string
		if err := r.Scan(&dep, &p, &id); err != nil {
			return err
		}
		if here[dep] {
			out[dep] = append(out[dep], model.ItemRef{Project: p, Item: id})
		}
		return nil
	})
	return out, err
}

// linkRefs 는 요약을 읽을 좌표다: 카드들의 카드 선행(빈 프로젝트 = 이 프로젝트)과 막히는 카드. 순수 함수다.
func linkRefs(project string, cards []model.Item, deps map[string][]model.ItemRef) []model.ItemRef {
	var refs []model.ItemRef
	for _, it := range cards {
		for _, a := range it.After {
			if a.Item != "" {
				refs = append(refs, AfterRef(project, a))
			}
		}
	}
	for _, it := range cards {
		refs = append(refs, deps[it.ID]...)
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
// 순서 at DESC, id DESC). 질의는 카드 id 묶음(boardLinkBatch)마다 하나다(judgment_link_by_target 색인 + judgment 기본 키).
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
		args := make([]any, 0, n+1)
		args = append(args, project)
		for _, id := range ids[:n] {
			args = append(args, id)
		}
		ids = ids[n:]
		if err := eachRow(ctx, q, `SELECT DISTINCT ON (jl.target_id) jl.target_id, j.id, j.kind, j.at, substr(COALESCE(j.title, ''), 1, `+read+
			`), substr(j.body, 1, `+read+`) FROM judgment j JOIN judgment_link jl ON jl.judgment_id = j.id WHERE `+itemJudgmentWhere+
			` AND jl.target_id IN (`+strings.TrimSuffix(strings.Repeat("?, ", n), ", ")+`) ORDER BY jl.target_id, j.at DESC, j.id DESC`,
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
