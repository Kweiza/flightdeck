package service

import (
	"context"
	"sort"
	"time"

	"github.com/kweiza/flightdeck/internal/board"
	"github.com/kweiza/flightdeck/internal/judge"
	"github.com/kweiza/flightdeck/internal/model"
	"github.com/kweiza/flightdeck/internal/store"
)

// 서버 보드의 거르기 · 질의 한 장(스펙 「서버 보드」 4.14.2) - 칸반 · 표 · 타임라인 · 대시보드가 같은 함수로 카드 집합을 읽는다
// (BoardQuery · KanbanQuery 가 buildBoardQuery 하나를 지난다). 「같은 거르기면 네 보기의 카드 집합이 같다」가 함수 하나라 선다.
//
// ★ 거르기는 카드를 다 지은 뒤 board.Filter.Match(순수)로 한다. 사실(board.CardFacts)은 지은 카드 · 원장 칸에서만 채운다 - 요청이 대는
//   값이 아니다. 머리 수(counts) · 꼬리표 보기(labels) · 읽은 끝남 장 수(done_read) · 못 채운 사람 축 게이지는 거르기 전 카드로 센다.
// ★ 열람: 세션 없는 화면 요청이라 GateTargetProject(세션 없음) 한 자리이고, 질의는 관문이 돌려준 프로젝트의 행만 읽는다(관문이 허가한 값이
//   쓰는 값이다).

// BoardQueryInput 은 질의 한 건이다. Filter.Project 가 좌표다(board.ParseFilterQuery 가 필수로 잰다). Done 은 끝남 열에 실을 장 수다
// (KanbanDone 으로 접는다 - 거르기는 그 장 안에서 한다).
type BoardQueryInput struct {
	Filter board.Filter
	Done   int
}

// BoardQueryView 는 거른 카드 집합 한 장이다.
//
// Counts 는 거르기 전 열마다의 수(끝남은 원장의 닫힌 항목 전체 수 - 칸반 머리와 같은 뜻), Matched 는 읽은 카드 중 거르기에 맞은 열마다의
// 수다(끝남은 읽은 장 안에서). Counts 의 blocked(CountBlocked)는 거르기 전 막힌 카드 수, mine(CountMine)은 거르기 전 내 할 일 수,
// answered(CountAnswered)는 거르기 전 돌아간 카드 수다 - 셋 다 칸반 한 장(board.json)만 싣고(boardShape.glance), 그 축을 못 읽은 때(실패 한 줄
// last_judgment · turn_at)는 키가 없다(「모름」을 0 으로 접지 않는다). DoneRead 는 거르기 전에 읽은 끝남 장 수(「더 보기」의 재료), Labels 는 거르기 전 카드의 꼬리표 중 꼬리표 거르기
// 꼴을 지나는 것 전부(글자 순 - 꼬리표 거르기의 보기, board.FilterValueOK - 보인 꼬리표는 고르면 거른다)다. Unresolved 는 이번 답에 적용하지 못한 거르기 키다: 갈래 축을 못 읽었거나(실패 한 줄 subproject) 갈래가 없는
// 프로젝트면 branch 를 거르지 않고 여기에 싣는다(안 보임 ≠ 없음 - 화면이 「갈래 거르기 꺼짐」을 말한다).
type BoardQueryView struct {
	Project    string         `json:"project"`
	At         time.Time      `json:"at"`
	Viewer     KanbanViewer   `json:"viewer"`
	Filter     board.Filter   `json:"filter"`
	Counts     map[string]int `json:"counts"`
	Matched    map[string]int `json:"matched"`
	Done       int            `json:"done"`
	DoneRead   int            `json:"done_read"`
	Labels     []string       `json:"labels"`
	Unresolved []string       `json:"unresolved"`
	// Branches 는 갈래 집계(갈래마다 열린 수 · 이름 글)다 - 갈래 거르기 보기 · 갈래 묶음의 이름. 갈래 재료를 못 읽었으면 null(실패 한 줄
	// subproject)이다. 조정 세션 줄(coordinators · project_coordinator · 갈래의 coordinator)은 칸반 머리(KanbanQuery)만 채운다 - 질의 한 장
	// (/ui/query.json)에서는 늘 null 이다(안 읽는다 - 실패가 아니다).
	Branches *KanbanBranches `json:"branches"`
	Cards    []KanbanCard    `json:"cards"`
	Derived
}

// CountBlocked 는 Counts 의 막힌 카드 수 키다(열 넷과 나란한 키 - 열이 아니다).
const CountBlocked = "blocked"

// CountMine 은 Counts 의 내 할 일 수 키다(거르기 전 카드 중 보는 사람의 my_turn 이 todo 인 것 - 상태 띠 「내 차례」 수).
// CountAnswered 는 Counts 의 돌아간 카드 수 키다(한눈 answered 의 전체 수 - 사람 차례 축을 못 읽어 돌아간 때를 모르면 키가 없다).
const (
	CountMine     = "mine"
	CountAnswered = "answered"
)

// glanceShown 은 한눈 목록마다 싣는 카드 수 상한이다(수는 Counts 가 상한 없이 말한다).
const glanceShown = 5

// BoardGlance 는 거르기 전 카드의 한눈 목록 셋이다(KanbanView.Glance). 목록마다 시각이 늦은 것부터(같으면 id 순 - newerLine) 앞
// glanceShown 장이다.
//
//   - Blocked: 막힌 카드(blockedLine - 대시보드 막힌 카드와 같은 판정 · 같은 줄: 시각 · 줄은 마지막 판단의 것). 마지막 판단 축을 못
//     읽었으면 null 이다(실패 한 줄 last_judgment - 빈 목록 「막힘 없음」으로 지어 내지 않는다).
//   - Running: 진행 중 열 카드. 시각은 작업 세션의 마지막 신호(People.Worker.SignalAt), 그것이 없으면 선점 시각(store.BoardClaim.At), 선점도
//     없으면(꼬리표만 진행 중) 생성 시각이고, 줄은 카드 요약이다.
//   - Answered: 조정자에게 돌아간 카드(owner_state back - board.InHumanTurnState, 열과 무관: 선점돼 진행 중 열에 있어도 든다 - 화면의 「반영됨」
//     과 같은 판정이다). 시각은 카드의 back_at(KanbanCard.BackAt - 돌아간 때)이고, 줄은 마지막 판단 한 줄(사람 노트)이다 - 그 축을 못 읽었으면
//     빈 줄이다. 사람 차례 축을 못 읽어 back_at 을 모르면 null 이다(실패 한 줄 turn_at - 순서를 지어 내지 않는다).
//   - MyAnswered: Answered 가운데 보는 사람의 것(my_turn back - 내가 만든 카드)이다. 시각 · 줄 · 차례가 Answered 와 같고, 프로젝트 전체 최근
//     glanceShown 장에 묻혀도 내 것은 따로 앞 glanceShown 장이 실린다(아래 판 「방금 한 것」이 내 것부터 - 거르기와 무관하다). Answered 가
//     null 이면 이것도 null 이다.
type BoardGlance struct {
	Blocked    []BoardCardLine `json:"blocked"`
	Running    []BoardCardLine `json:"running"`
	Answered   []BoardCardLine `json:"answered"`
	MyAnswered []BoardCardLine `json:"my_answered"`
}

// glanceBuilder 는 거르기 전 카드를 한 장씩 받아 한눈 목록을 짓는다 - 목록마다 앞 glanceShown 장과 수(lineTop)만 쥔다(카드 전부를 쥐고
// 줄 세우지 않는다). blocked 가 nil 이면 마지막 판단 축을 모르고, answered(· myAnswered)가 nil 이면 돌아간 때를 모른다.
type glanceBuilder struct {
	blocked, running, answered, myAnswered *lineTop
	mine                                   int // 내 할 일(my_turn todo) 수
	claims                                 map[string]store.BoardClaim
}

// newGlance 는 빈 한눈이다. judged 는 마지막 판단 축을 읽었는가, claims 는 살아 있는 선점(진행 중 시각의 대체)이다.
func newGlance(judged bool, claims map[string]store.BoardClaim) *glanceBuilder {
	b := &glanceBuilder{running: newLineTop(glanceShown), answered: newLineTop(glanceShown), myAnswered: newLineTop(glanceShown), claims: claims}
	if judged {
		b.blocked = newLineTop(glanceShown)
	}
	return b
}

// add 는 거르기 전 카드 c 하나를 한눈에 넣는다.
func (b *glanceBuilder) add(c KanbanCard) {
	if c.MyTurn == board.HumanTodo {
		b.mine++
	}
	if l, ok := blockedLine(c); ok && b.blocked != nil {
		b.blocked.push(l)
	}
	if c.Column == board.ColumnRunning {
		at := c.CreatedAt
		if w := c.People.Worker; w != nil && w.SignalAt != nil {
			at = *w.SignalAt
		} else if cl, ok := b.claims[c.ID]; ok {
			at = cl.At
		}
		b.running.push(cardLineOf(c, at, c.Summary))
	}
	// 돌아간 것은 열과 무관하다(차례는 꼬리표가 정한다 - 선점돼 진행 중 열에 있는 돌아간 카드도 화면은 「반영됨」이다): 진행 중 목록과 따로 센다.
	if c.HumanState != board.HumanBack || !board.InHumanTurnState(c.Column, c.HumanState) || b.answered == nil {
		return
	}
	if c.BackAt == nil {
		b.answered, b.myAnswered = nil, nil // 돌아간 때를 모른다(사람 차례 축 실패) - 순서를 지어 내지 않는다
		return
	}
	line := ""
	if c.LastJudgment != nil {
		line = c.LastJudgment.Line
	}
	l := cardLineOf(c, *c.BackAt, line)
	b.answered.push(l)
	if c.MyTurn == board.HumanBack {
		b.myAnswered.push(l)
	}
}

// view 는 지은 한눈과, 그 수를 counts 에 싣는다(CountMine · CountBlocked · CountAnswered - 축을 모르는 수는 키가 없다).
func (b *glanceBuilder) view(counts map[string]int) BoardGlance {
	g := BoardGlance{Running: b.running.lines}
	counts[CountMine] = b.mine
	if b.blocked != nil {
		g.Blocked, counts[CountBlocked] = b.blocked.lines, b.blocked.total
	}
	if b.answered != nil {
		g.Answered, g.MyAnswered, counts[CountAnswered] = b.answered.lines, b.myAnswered.lines, b.answered.total
	}
	return g
}

// humanTurnTimes 는 사람 차례 상태의 카드(board.InHumanTurnState - 열과 무관)의 turn_at · back_at 이다(st - 사람 차례 축이 읽은 그 카드의
// 두 기록 원문, 없으면 영 값, born - 지금 카드의 생성 시각, now - 읽는 때). 해석은 쓰는 쪽(이동)과 같은 사슬 하나다(store.HumanTurnStamps -
// 쓰는 고리만 해석하고, 생성 앞 기록은 옛 카드의 것이라 버리고, 지금 뒤 · 못 읽은 시각은 건너뛰며 unknown 을 세운다). 순수 함수다.
//
//   - 할 일(HumanTodo): turnAt 은 마지막 진입 시각, 쓸 진입이 없으면 nil(배포 전 카드 - unknown 이면 「없음」이 아니라 「못 읽음」).
//     backAt 은 nil.
//   - 돌아간 것(HumanBack): backAt 은 마지막 진입 뒤 마지막 사람 동작(고르기 · 했어) 시각, 동작 기록이 없으면(꼬리표만 바꿔 돌려보냈다)
//     마지막 진입 시각, 진입도 없으면(보드에서 맡긴 새 일 · 배포 전 카드) 생성 시각이다 - 기록이 없는 대체는 돌아간 때의 하한이다.
//     unknown 이면 그 하한을 고른 까닭이 「못 읽음」이다. turnAt 은 nil.
func humanTurnTimes(state string, st store.HumanTurnStamps, born, now time.Time) (turnAt, backAt *time.Time, unknown bool) {
	switch state {
	case board.HumanTodo:
		at, unk := st.TurnAt(born, now)
		if at.IsZero() {
			return nil, nil, unk
		}
		return &at, nil, unk
	case board.HumanBack:
		at, unk := st.BackAt(born, now)
		return nil, &at, unk
	}
	return nil, nil, false
}

// BoardQuery 는 프로젝트 하나의 거른 카드 집합을 낸다(/ui/query.json). 칸반 머리가 없으니 낡음(건강) 축은 안 읽고, 표 전용 축(선행 · 막히는
// 카드 · 마지막 판단 - store.BoardAxes.Links)은 읽는다.
func (s *Service) BoardQuery(ctx context.Context, in BoardQueryInput) (BoardQueryView, error) {
	q, err := s.buildBoardQuery(ctx, in, shapeTable)
	if err != nil {
		return BoardQueryView{}, err
	}
	q.view.Derived = q.d.result(q.view.At)
	return q.view, nil
}

// boardShape 는 질의 한 장을 그리는 보기다 - 같은 카드 집합 위에 보기마다 읽는 축만 다르다(카드 집합 · 거르기 사실은 모양과 무관하다).
type boardShape int

const (
	// shapeKanban: 칸반 머리 - 낡음(건강) · 마지막 판단(막힘) · 사람 차례 시각(turn_at · back_at) 축을 읽고 표 전용 축(선행 · 막히는 카드)은 안 읽는다.
	shapeKanban boardShape = iota
	// shapeTable: 질의 한 장(/ui/query.json · 표) - 표 전용 축(선행 · 막히는 카드 · 마지막 판단)을 읽는다.
	shapeTable
	// shapeTimeline: 타임라인 - 건강 · 표 전용 축과 세션 브랜치(git 파생)를 안 읽는다. 타임라인은 그 칸을 그리지 않고, 브랜치는 거르기
	// 사실(board.CardFacts)이 아니라 카드 집합이 같다.
	shapeTimeline
	// shapeDashboard: 대시보드 - 건강(서브 프로젝트 낡음 차트)과 마지막 판단(막힘 타일)만 읽는다. 선행 · 막히는 카드와 세션 브랜치는 안 읽는다.
	shapeDashboard
)

// axes 는 모양이 읽는 축이다(base - 모든 모양이 같이 쓰는 구조 축 · 범위 · 건강 기한 - 위에 모양마다 켜는 축). 모양마다 축을 정하는 자리는
// 이 하나다.
func (sh boardShape) axes(base store.BoardAxes) store.BoardAxes {
	base.Health = sh == shapeKanban || sh == shapeDashboard
	base.Links = sh == shapeTable
	base.LastJudgment = sh != shapeTimeline
	base.HumanTurns = sh == shapeKanban
	return base
}

// receivers 는 모양이 열린 물은 차례 카드의 받을 세션 칸(KanbanCard.Receiver)과 머리 답 대기 집계(KanbanView.ReceiverWaits)를 읽는가다 - 칸반 한
// 장만(카드 칩 · 머리 줄을 그리는 화면).
func (sh boardShape) receivers() bool { return sh == shapeKanban }

// glance 는 모양이 한눈(KanbanView.Glance · counts.blocked)을 짓는가다 - 칸반 한 장만(내 차례 화면의 상태 띠 · 아래 판이 쓴다).
func (sh boardShape) glance() bool { return sh == shapeKanban }

// sessionBranches 는 모양이 작업 중 세션의 git 브랜치 칸을 그리는가다(칸반 · 표 - 타임라인 · 대시보드는 그 칸이 없다).
func (sh boardShape) sessionBranches() bool { return sh == shapeKanban || sh == shapeTable }

// boardQuery 는 buildBoardQuery 가 지은 한 장과, 칸반 머리가 이어 쓰는 같은 스냅숏의 재료다.
type boardQuery struct {
	view       BoardQueryView
	snap       store.BoardSnapshot
	axes       store.BoardAxes
	branchView *KanbanBranches
	accounts   map[string]board.Person
	owed       map[string]int // 거르기 전 카드의 못 채운 사람 축 수(게이지)
	glance     *BoardGlance   // 칸반 한 장만(boardShape.glance) - 그 밖의 모양은 nil
	waits      *ReceiverWaits // 칸반 한 장만(boardShape.receivers) - 그 밖의 모양 · 못 읽음은 nil
	d          *derive
}

// buildBoardQuery 는 질의 한 장을 짓는다: 계정 없는 주체의 @me 거절(400 filter_needs_account - 원장을 읽기 전) → 열람 관문 → 한 읽기
// 스냅숏 → 카드마다 칸반 카드(열 · 표지 · 사람 축 · 내 차례 · 갈래 · 가족 · 선행)를 짓고 거르기 전 수를 센 뒤 거르기. 같은 스냅숏에서 모양(shape)이
// 그리는 축만 읽는다: 칸반은 낡음 축(store.BoardAxes.Health) · 마지막 판단(막힘) · 사람 차례 시각(turn_at · back_at)을 읽고 표 전용 축(선행 · 막히는
// 카드)은 안 읽는다(칸반은 그 칸을 그리지 않는다 - after · blocks 는 늘 null 이고 그 축의 실패 줄도 없다). 표(질의 한 장)는 건강 · 진입 대신 표
// 전용 축을 읽는다. 타임라인은 둘 다 안 읽고 세션 브랜치(git 파생)도 안
// 돌린다(작업 중 사용자의 브랜치 칸이 빈다 - 타임라인은 그 칸을 그리지 않는다). 대시보드는 건강과 마지막 판단만(boardShape.axes).
func (s *Service) buildBoardQuery(ctx context.Context, in BoardQueryInput, shape boardShape) (*boardQuery, error) {
	f := in.Filter
	if f.UsesMe() && principalOf(ctx).AccountID == "" {
		return nil, &board.FilterError{Code: board.CodeFilterNeedsAccount, Key: "@me",
			Reason: "계정 없는 주체는 「나」(@me)로 거를 수 없다 - 계정으로 로그인한 화면에서만 뜻이 있다"}
	}
	project, err := s.GateTargetProject(ctx, "", f.Project)
	if err != nil {
		return nil, err
	}
	f.Project = project
	proj, err := s.st.GetProject(ctx, project)
	if err != nil {
		return nil, err
	}
	done := KanbanDone(in.Done)
	axes := shape.axes(s.kanbanAxes())
	snap, err := s.st.BoardSnapshot(ctx, project, done, axes)
	if err != nil {
		return nil, err
	}
	now := s.now()
	d := &derive{}
	var links store.BoardLinks
	var turns map[string]store.HumanTurnStamps
	if st := snap.Structure; st != nil {
		// 질의 · 범위 판정 실패의 원문은 로그에만 - show 의 가족과 같은 고정 문구(failQuery)다.
		if st.FamilyErr != nil {
			s.failQuery(ctx, d, store.AxisFamily, st.FamilyErr)
		}
		if st.AfterErr != nil {
			s.failQuery(ctx, d, store.AxisAfter, st.AfterErr)
		}
		if st.JudgmentErr != nil {
			s.failQuery(ctx, d, store.AxisLastJudgment, st.JudgmentErr)
		}
		if st.HumanTurnsErr != nil {
			s.failQuery(ctx, d, store.AxisHumanTurns, st.HumanTurnsErr)
		}
		links, turns = st.BoardLinks, st.HumanTurns
	}
	attach, branchView := s.kanbanBranches(ctx, project, snap, d)
	var receivers map[string]*board.Receiver
	var waits *ReceiverWaits
	if shape.receivers() {
		receivers, waits = s.openReceivers(ctx, project, snap.Items, now, d)
	}
	accounts := boardPersons(snap.Accounts)
	viewerID, viewer := kanbanViewer(ctx, accounts)
	var branches map[string]string
	if len(snap.Claims) > 0 && shape.sessionBranches() { // 브랜치는 선점 세션의 것만 쓴다 - 선점이 없으면 git 파생을 돌릴 까닭이 없다
		branches = s.sessionBranches(ctx, proj, now, d)
	}
	match := f
	view := BoardQueryView{Project: project, At: now, Viewer: viewer, Filter: f, Done: done, Cards: []KanbanCard{}, Labels: []string{},
		Unresolved: []string{}, Counts: columnZero(), Matched: columnZero(), Branches: branchView}
	if len(f.Branch) > 0 && (attach == nil || branchView == nil || len(branchView.Branches) == 0) {
		match.Branch = nil // 갈래 축을 못 읽었거나 갈래가 없다 - 지어 거르지 않고 못 적용한 키로 말한다
		view.Unresolved = append(view.Unresolved, board.FilterBranch)
	}
	owed := map[string]int{}
	var glance *glanceBuilder // 거르기 전 카드의 한눈 목록 · 막힌 수(칸반 한 장만)
	if shape.glance() {
		glance = newGlance(links.LastJudgments != nil, snap.Claims)
	}
	labels := map[string]bool{}
	bases := board.Bases{Repo: proj.RemoteURL} // 커밋 링크의 재료(원문은 응답에 안 나간다 - board.CommitURL 이 주소를 다시 짓는다)
	decls, derr := s.closeDeclarationsOf(ctx, project, snap.Items)
	if derr != nil {
		s.failQuery(ctx, d, axisCloseDeclared, derr)
	}
	add := func(it model.Item, decl *model.CloseDeclaration) {
		claim, claimed := snap.Claims[it.ID]
		c := board.CardOf(it, claimed, bases)
		var held *store.BoardClaim
		if claimed {
			held = &claim
		}
		facts := peopleFacts(it, c.Column, snap.CreatedBy[it.ID], workerFacts(it, c.Column, held, snap.Sessions, branches), accounts)
		mark := board.MarkOf(it, claimed, snap.Revs[it.ID])
		kc := KanbanCard{Card: c, Project: project, Mark: &mark, Receiver: receivers[it.ID], People: board.PeopleOf(facts),
			MyTurn: board.MyTurn(facts, viewerID), CloseDeclared: decl, Family: kanbanFamilyOf(it, snap.Structure)}
		if links.After != nil { // 좌표를 못 읽었거나 안 읽었으면 null 이다(「선행 없음」 빈 목록으로 지어 내지 않는다)
			kc.After = kanbanAfters(project, links.After[it.ID], links.Briefs)
		}
		if links.Dependents != nil { // 끝난 카드는 키가 없다(아무것도 막지 않는다 - 빈 목록)
			kc.Blocks = kanbanBlocks(links.Dependents[it.ID], links.Briefs)
		}
		if links.LastJudgments != nil {
			l, ok := links.LastJudgments[it.ID]
			judgeCard(&kc, l, ok)
		}
		if turns != nil && board.InHumanTurnState(c.Column, c.HumanState) { // 열과 무관 - 선점돼 진행 중 열에 있는 할 일도 진입 시각을 싣는다
			kc.TurnAt, kc.BackAt, kc.AtUnknown = humanTurnTimes(c.HumanState, turns[it.ID], it.CreatedAt, now)
		}
		var at *judge.SubprojectAttach
		if a, ok := attach[it.ID]; ok {
			kc.Subproject = kanbanAttach(a)
			at = &a
		}
		for _, a := range board.OwedUnfilled(facts, kc.People) {
			owed[a]++
		}
		view.Counts[c.Column]++
		if glance != nil {
			glance.add(kc)
		}
		if c.Column == board.ColumnDone {
			view.DoneRead++
		}
		for _, l := range c.Labels {
			if board.FilterValueOK(board.FilterLabel, l) {
				labels[l] = true
			}
		}
		if !match.Match(cardFacts(kc, it, at, facts), viewerID) {
			return
		}
		view.Matched[c.Column]++
		view.Cards = append(view.Cards, kc)
	}
	for _, it := range snap.Items {
		add(it, closeDeclaredOf(decls, it.ID, derr == nil))
	}
	for _, it := range snap.Closed {
		add(it, nil)
	}
	var g *BoardGlance
	if glance != nil {
		v := glance.view(view.Counts)
		g = &v
	}
	if snap.ClosedTotal > view.Counts[board.ColumnDone] {
		view.Counts[board.ColumnDone] = snap.ClosedTotal
	}
	for l := range labels {
		view.Labels = append(view.Labels, l)
	}
	sort.Strings(view.Labels)
	return &boardQuery{view: view, snap: snap, axes: axes, branchView: branchView, accounts: accounts, owed: owed, glance: g, waits: waits,
		d: d}, nil
}

// columnZero 는 네 열이 모두 0 인 수 표다(JSON 이 늘 네 키다).
func columnZero() map[string]int {
	return map[string]int{board.ColumnHuman: 0, board.ColumnRunning: 0, board.ColumnWaiting: 0, board.ColumnDone: 0}
}

// cardFacts 는 지은 칸반 카드 kc 와 그 원장 항목 it · 갈래 at(nil = 갈래 축 못 읽음) · 사람 축 사실에서 거르기 사실을 뽑는다. 순수 함수다.
// 작업자 · 기기는 화면이 그리는 값(People.Worker)과 같은 세션의 것이다 - 계정은 판정 전 원값(그 세션의 계정 id), 기기는 그린 이름.
// 작업 중 사용자는 셋으로 가른다: 작업 세션 참조(선점 · 띄운 세션)가 없으면 「없음」(@none), 참조한 세션 행과 그 계정을 읽었으면 그 계정,
// 그 밖(세션 행이 원장에 없다 · 계정 없는 세션)은 「모름」(WorkerKnown 거짓 - 화면의 「미확인」과 같은 카드, 어느 worker 값에도 안 든다).
func cardFacts(kc KanbanCard, it model.Item, at *judge.SubprojectAttach, facts board.PeopleFacts) board.CardFacts {
	key, known := board.BranchKey(at)
	cf := board.CardFacts{Card: kc.Card, Branch: key, BranchKnown: known, Assignee: it.Assignee, Author: facts.CreatedBy,
		Parent: it.Parent, MyTurn: kc.MyTurn, WorkerKnown: facts.Worker == nil}
	if w := facts.Worker; w != nil && w.Found && w.AccountID != "" {
		cf.Worker, cf.WorkerKnown = w.AccountID, true
	}
	if kc.People.Worker != nil {
		cf.Machine = kc.People.Worker.Machine
	}
	return cf
}
