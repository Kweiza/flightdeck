package service

import (
	"cmp"
	"context"
	"slices"
	"strings"
	"time"

	"github.com/kweiza/flightdeck/internal/board"
	"github.com/kweiza/flightdeck/internal/model"
	"github.com/kweiza/flightdeck/internal/store"
)

// 서버 보드의 결정 화면(스펙 「서버 보드」 화면 6) 읽기 데이터다. 화면 경로 /ui/decisions.json 이 그대로 낸다. 쓰지 않는다(GET).
//
// ★ 열람: 칸반 · 진행과 같은 GateTargetProject(세션 없음) 한 함수 → 없는 프로젝트 404 → 질의는 그 프로젝트의 행만(store.ListJudgments).
//   남의 프로젝트 카드 id 로 거르면 「그 프로젝트에 없는 카드」 404 다(0건이 아니다).
// ★ 질의는 진행 화면 판단 절(Judgments)과 한 벌이다(store.ListJudgments · judgmentRows) - 결정 화면은 종류(decision) · 거르기 · 쪽만 더한다.

// 결정 화면의 쪽과 줄 크기다.
const (
	DecisionPageSize  = 30     // 한 쪽의 줄 수(고정 - 요청이 정하지 않는다)
	DecisionOffsetMax = 100000 // offset 상한(화면 경로가 넘는 값을 400 으로 거절한다)
	// 줄의 제목 · 본문은 룬으로 자른다 - 쓰기 쪽 상한(요청 1 MB)과 짝인 행 크기 상한이다. 잘렸으면 Clipped 이고, 전문은 카드 상세 · CLI 가 낸다.
	decisionTitleRunes = 300
	decisionBodyRunes  = 4000
)

// DecisionQuery 는 결정 화면의 거르기다. 빈 칸은 거르지 않는다(Author 와 NoAuthor 는 함께 걸 수 없다 - 화면 경로가 400 으로 거절한다).
type DecisionQuery struct {
	Project  string
	Text     string     // 검색어(앞뒤 공백을 걷는다 - 공백뿐이면 검색어 없음)
	Item     string     // 걸린 카드(이 프로젝트 항목 id - 다듬지 않고 그대로 맞댄다)
	Author   string     // 쓴 계정 id(다듬지 않는다)
	NoAuthor bool       // 쓴 사람 칸이 빈 판단만
	From, To *time.Time // [From, To) - nil 이면 그 끝을 안 막는다(유무를 값과 따로 든다 - store.JudgmentQuery)
	Offset   int
}

// DecisionCard 는 결정 하나가 거는 카드다. Here 면 이 프로젝트의 카드이고 화면이 그 상세를 연다. Title 은 이 프로젝트 카드의 제목이다(지워진
// 카드 · 남의 프로젝트 카드는 빈 글 - 남의 프로젝트 행은 읽지 않는다).
type DecisionCard struct {
	Project string `json:"project"`
	ID      string `json:"id"`
	Title   string `json:"title"`
	Here    bool   `json:"here"`
}

// DecisionRow 는 결정 목록 한 줄이다(건 카드는 JudgmentRow 의 cards). Clipped 면 제목이나 본문이 잘렸다.
type DecisionRow struct {
	JudgmentRow
	Clipped bool `json:"clipped"`
}

// DecisionAuthor 는 쓴 사람 거르기의 보기 하나다. ID 가 빈 글이면 「계정 없음」(쓴 사람 칸이 빈 판단)이다. Person 은 그 계정 행이다(못
// 찾으면 null - 화면은 id 를 그린다).
type DecisionAuthor struct {
	ID     string        `json:"id"`
	Person *board.Person `json:"person"`
	Count  int           `json:"count"`
}

// DecisionsView 는 결정 화면 한 쪽이다. Total 은 거르기에 맞는 결정 전체 수, Authors 는 이 프로젝트 결정 전체의 쓴 사람 보기(거르기와 무관)다.
// Limit(쪽 크기) · OffsetMax(받는 offset 의 상한)는 화면이 쪽 단추를 짓는 유일한 값이다 - 화면은 쪽 크기 · 상한을 따로 들지 않는다(두 벌이면
// 서버만 바꿨을 때 [다음] 이 줄을 건너뛰거나, 상한 너머 offset 을 보내 400 을 받는다).
type DecisionsView struct {
	Project   string           `json:"project"`
	Total     int              `json:"total"`
	Offset    int              `json:"offset"`
	Limit     int              `json:"limit"`
	OffsetMax int              `json:"offset_max"`
	Results   []DecisionRow    `json:"results"`
	Authors   []DecisionAuthor `json:"authors"`
	Derived
}

// Decisions 는 프로젝트 하나의 결정(kind=decision 판단) 한 쪽이다. 정정된 결정을 거르지 않고 표식만 붙인다(Judgments 와 같다).
func (s *Service) Decisions(ctx context.Context, in DecisionQuery) (DecisionsView, error) {
	project, err := s.GateTargetProject(ctx, "", in.Project)
	if err != nil {
		return DecisionsView{}, err
	}
	if _, err := s.st.GetProject(ctx, project); err != nil {
		return DecisionsView{}, err
	}
	page, err := s.st.ListJudgments(ctx, store.JudgmentQuery{Project: project, Kinds: []model.JudgmentKind{model.JudgmentDecision},
		Item: in.Item, Author: in.Author, NoAuthor: in.NoAuthor, From: in.From, To: in.To, Text: strings.TrimSpace(in.Text),
		Offset: in.Offset, Limit: DecisionPageSize, CountAuthors: true})
	if err != nil {
		return DecisionsView{}, err
	}
	now := s.now()
	d := &derive{}
	accounts := boardPersons(page.Accounts)
	view := DecisionsView{Project: project, Total: page.Total, Offset: in.Offset, Limit: DecisionPageSize, OffsetMax: DecisionOffsetMax,
		Results: make([]DecisionRow, 0, len(page.Judgments)), Authors: DecisionAuthors(page.AuthorCounts, accounts)}
	for _, r := range s.judgmentRows(ctx, project, page, accounts, d) {
		row := DecisionRow{JudgmentRow: r}
		var cutTitle, cutBody bool
		row.Title, cutTitle = cutRunes(row.Title, decisionTitleRunes)
		row.Body, cutBody = cutRunes(row.Body, decisionBodyRunes)
		row.Clipped = cutTitle || cutBody
		view.Results = append(view.Results, row)
	}
	view.Derived = d.result(now)
	return view, nil
}

// DecisionCards 는 판단 링크 가운데 카드(item) 링크를 결정 줄의 카드로 옮긴다. 순수 함수다. 링크의 빈 프로젝트는 판단 자신의 프로젝트다
// (model.JudgmentLink.TargetProject). titles 는 부르는 쪽이 이미 읽은 이 프로젝트 항목 id → 제목이다(판단 목록은 store.JudgmentPage.Items,
// 진행 화면은 칸반 스냅숏 - snapshotTitles). 남의 프로젝트 카드는 titles 를 보지 않는다(같은 id 의 이 프로젝트 제목이 붙지 않게).
func DecisionCards(project string, links []model.JudgmentLink, titles map[string]string) []DecisionCard {
	out := []DecisionCard{}
	for _, l := range links {
		if l.TargetKind != "item" {
			continue
		}
		c := DecisionCard{Project: cmp.Or(l.TargetProject, project), ID: l.TargetID}
		if c.Here = c.Project == project; c.Here {
			c.Title = titles[l.TargetID]
		}
		out = append(out, c)
	}
	return out
}

// DecisionAuthors 는 쓴 사람 수(계정 id → 수, 빈 글 = 계정 없음)를 거르기 보기 목록으로 옮긴다. 순수 함수다. 많이 쓴 사람 먼저, 같으면 id 순이고
// 「계정 없음」은 맨 뒤다.
func DecisionAuthors(counts map[string]int, accounts map[string]board.Person) []DecisionAuthor {
	out := make([]DecisionAuthor, 0, len(counts))
	for id, n := range counts {
		out = append(out, DecisionAuthor{ID: id, Person: board.PersonOf(accounts, id), Count: n})
	}
	slices.SortFunc(out, func(a, b DecisionAuthor) int {
		if (a.ID == "") != (b.ID == "") {
			if a.ID == "" {
				return 1
			}
			return -1
		}
		return cmp.Or(cmp.Compare(b.Count, a.Count), cmp.Compare(a.ID, b.ID))
	})
	return out
}

// cutRunes 는 s 를 n 룬까지 자른다(자르면 끝에 「…」, 둘째 값이 참). 순수 함수다. 줄바꿈 · 마크다운은 그대로 둔다(clip 은 제어 글자를 걷는다 -
// 본문에는 맞지 않는다).
func cutRunes(s string, n int) (string, bool) {
	count := 0
	for i := range s {
		if count == n {
			return s[:i] + "…", true
		}
		count++
	}
	return s, false
}
