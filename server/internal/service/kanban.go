package service

import (
	"context"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/kweiza/flightdeck/internal/auth"
	"github.com/kweiza/flightdeck/internal/board"
	"github.com/kweiza/flightdeck/internal/model"
	"github.com/kweiza/flightdeck/internal/store"
)

// 서버 보드(스펙 「서버 보드」)의 읽기 데이터: 칸반 한 장(Kanban)과 카드 상세(KanbanItem). 화면 경로 /ui/board.json · /ui/item.json 이
// 그대로 낸다. 쓰기는 없다 - 화면의 사람 동작은 HumanAct 한 길이다(다음 판의 /ui/* 쓰기).
//
// ★ 열 · 표지 · 카드 본문 판정은 internal/board 의 순수 함수(CardOf · MarkOf · ViewOf · PeopleOf · MyTurn) 그대로다 - MCP show/board 와
//   Python 보드가 같은 함수 · 같은 표로 맞댄다. 여기서 판정을 새로 짓지 않는다.
// ★ 열람: 세션 없는 화면 요청이라 GateTargetProject(세션 없음) - GET /api/v1/dashboard.json · items/{id} 와 같은 문턱이다. 질의는 관문이
//   돌려준 프로젝트의 행만 읽는다.

// 끝남 열에 싣는 장 수다(Python 보드의 「30장씩 더 보기」 · done 상한과 같다).
const (
	KanbanDoneStep = 30
	KanbanDoneMax  = 500
)

// KanbanDone 은 요청한 끝남 장 수를 1..KanbanDoneMax 로 접는다(0 이하는 기본 한 장 묶음). 순수 함수다.
func KanbanDone(n int) int {
	switch {
	case n <= 0:
		return KanbanDoneStep
	case n > KanbanDoneMax:
		return KanbanDoneMax
	}
	return n
}

// axisCloseDeclared 는 칸반 · 카드 상세의 종료 선언 축 이름이다(못 읽으면 Failures 한 줄).
const axisCloseDeclared = "close_declared"

// KanbanCard 는 칸반 카드 하나다: 본문 판정(board.Card) + 읽은 프로젝트 + 화면이 본 표지 + 사람 축 + 내 차례.
//
// Mark 는 BoardSnapshot 한 스냅숏의 개정 번호 · 선점으로 지은 board.MarkOf 다 - 끌어 옮기기(사람 동작 move)가 이것을 그대로 기대값으로
// 보낸다. 사람 축의 브랜치는 다른 시점(세션 카드 파생)일 수 있어 표시 전용이다.
type KanbanCard struct {
	board.Card
	Project string `json:"project"`
	// Mark 는 칸반(board.json)에서 늘 있다. 카드 상세(item.json)는 표지 스냅숏(ShowItem 의 View)을 못 읽었으면 null 이다 - 다른 시점의
	// 선점과 rev 0 으로 지어 내지 않는다(안 보임 ≠ 없음).
	Mark   *board.Mark  `json:"mark"`
	People board.People `json:"people"`
	MyTurn string       `json:"my_turn"` // board.MyTurn: todo · back · 빈 글
	// CloseDeclared 는 열린 · 선점 카드의 종료 선언(닫으려다 롤백된 finish - closeDeclarations 와 같은 규칙)이다. 선점이 아니라 항목에 붙는다
	// - 사람이 그 선점을 회수해도 카드에 남아, 같은 일을 다시 하거나 끝난 일을 폐기할 근거가 된다. 닫힌 카드는 null, 못 읽었으면 null 이고
	// 그 축이 Failures 한 줄(close_declared)이다. 읽었고 0건이면 0 값이다.
	CloseDeclared *model.CloseDeclaration `json:"close_declared"`
	// Subproject 는 이 카드의 갈래와 그 글이다(judge.AttachOf - 고정 · 걸침 · 고정 잃음까지, 카드 머리 칩의 재료). 갈래 재료를 못
	// 읽었으면 null 이고 실패 한 줄(subproject)이다.
	Subproject *KanbanAttach `json:"subproject"`
	// Family 는 가족 칩 재료(부모 요약 · 자식 n/m · 닫을 차례)다. 못 읽었으면 null 이고 실패 한 줄(family)이다.
	Family *KanbanFamily `json:"family"`
}

// KanbanViewer 는 화면을 보는 주체다. Account 가 nil 이면 계정 없는 주체(전환 단계의 공용 토큰 · 무인증)이거나 그 계정 행을 못 찾았다 -
// 「내 차례」가 사람으로 거르지 않는다(board.MyTurn).
type KanbanViewer struct {
	Account *board.Person `json:"account"`
	Kind    string        `json:"kind"`
}

// KanbanView 는 칸반 한 장이다. Counts 의 done 은 원장의 닫힌 항목 전체 수다(실은 장 수가 아니다).
type KanbanView struct {
	Project string         `json:"project"`
	At      time.Time      `json:"at"`
	Viewer  KanbanViewer   `json:"viewer"`
	Counts  map[string]int `json:"counts"`
	Done    int            `json:"done"`
	Cards   []KanbanCard   `json:"cards"`
	// Branches 는 갈래 집계와 갈래마다의 조정 세션 줄이다(갈래 재료를 못 읽었으면 null - 실패 한 줄 subproject).
	Branches *KanbanBranches `json:"branches"`
	// SubprojectHealth 는 서브 프로젝트 낡음과 그 한 줄이다(정의가 없으면 null - 갈래 거르기 머리의 건강 줄).
	SubprojectHealth *KanbanHealth `json:"subproject_health"`
	Derived
}

// Kanban 은 프로젝트 하나의 칸반 한 장을 낸다. done 은 끝남 열에 실을 장 수다(KanbanDone 으로 접는다).
func (s *Service) Kanban(ctx context.Context, project string, done int) (KanbanView, error) {
	project, err := s.GateTargetProject(ctx, "", project)
	if err != nil {
		return KanbanView{}, err
	}
	proj, err := s.st.GetProject(ctx, project)
	if err != nil {
		return KanbanView{}, err
	}
	done = KanbanDone(done)
	axes := s.kanbanAxes()
	snap, err := s.st.BoardSnapshot(ctx, project, done, axes)
	if err != nil {
		return KanbanView{}, err
	}
	now := s.now()
	d := &derive{}
	if snap.Structure.FamilyErr != nil {
		d.fail(store.AxisFamily, snap.Structure.FamilyErr)
	}
	attach, branchView := kanbanBranches(project, snap, d)
	accounts := boardPersons(snap.Accounts)
	viewerID, viewer := kanbanViewer(ctx, accounts)
	var branches map[string]string
	if len(snap.Claims) > 0 { // 브랜치는 선점 세션의 것만 쓴다 - 선점이 없으면 git 파생을 돌릴 까닭이 없다
		branches = s.sessionBranches(ctx, proj, now, d)
	}
	view := KanbanView{Project: project, At: now, Viewer: viewer, Done: done, Cards: []KanbanCard{},
		Counts: map[string]int{board.ColumnHuman: 0, board.ColumnRunning: 0, board.ColumnWaiting: 0, board.ColumnDone: 0}}
	owed := map[string]int{}
	bases := board.Bases{Repo: proj.RemoteURL} // 커밋 링크의 재료(원문은 응답에 안 나간다 - board.CommitURL 이 주소를 다시 짓는다)
	decls, derr := s.closeDeclarationsOf(ctx, project, snap.Items)
	if derr != nil {
		d.fail(axisCloseDeclared, derr)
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
		kc := KanbanCard{Card: c, Project: project, Mark: &mark, People: board.PeopleOf(facts),
			MyTurn: board.MyTurn(facts, viewerID), CloseDeclared: decl, Family: kanbanFamilyOf(it, snap.Structure)}
		if a, ok := attach[it.ID]; ok {
			kc.Subproject = kanbanAttach(a)
		}
		for _, a := range board.OwedUnfilled(facts, kc.People) {
			owed[a]++
		}
		view.Counts[c.Column]++
		view.Cards = append(view.Cards, kc)
	}
	for _, it := range snap.Items {
		add(it, closeDeclaredOf(decls, it.ID, derr == nil))
	}
	for _, it := range snap.Closed {
		add(it, nil)
	}
	if snap.ClosedTotal > view.Counts[board.ColumnDone] {
		view.Counts[board.ColumnDone] = snap.ClosedTotal
	}
	view.Branches = branchView
	view.SubprojectHealth = s.kanbanHealth(ctx, project, snap, axes.HealthBy)
	if ids := s.kanbanCoordinators(ctx, project, branchView, d); len(ids) > 0 {
		lines := []*ProgressCoordinator{branchView.ProjectCoordinator}
		for _, b := range branchView.Branches {
			lines = append(lines, b.Coordinator)
		}
		if err := s.addSessions(ctx, snap.Sessions, ids); err != nil {
			// 세션 칸을 못 읽으면 줄의 세션이 「세션 행 없음」으로 그려진다 - 줄을 통째로 미확인으로 둔다(안 보임 ≠ 없음).
			d.fail(axisCoordinator, err)
			branchView.ProjectCoordinator = nil
			for i := range branchView.Branches {
				branchView.Branches[i].Coordinator = nil
			}
		} else {
			fillCoordFacts(snap.Sessions, accounts, lines...)
		}
	}
	s.setUnfilled(project, owed)
	view.Derived = d.result(now)
	return view, nil
}

// KanbanJudgment 는 카드 상세의 판단 하나다(전문). Author 는 judgment.author 의 계정(nil 이면 미확인 - 옛 행), Via 는 어느 표면이 썼나
// (session · web · cli, 빈 글이면 원장에 칸이 없다), Act 는 보드 사람 노트면 그 동작(board.HumanNoteAct)이다.
type KanbanJudgment struct {
	model.Judgment
	Author *board.Person `json:"author"`
	Via    string        `json:"via"`
	Act    string        `json:"act"`
}

// KanbanRevision 은 개정 이력 한 줄이다(고친 계정 - nil 이면 미확인).
type KanbanRevision struct {
	model.ItemRevision
	Author *board.Person `json:"author"`
}

// KanbanItemView 는 카드 상세다. View 는 ShowItem 의 표지(같은 스냅숏) - 고르기 · 했어 · 옮기기가 그대로 기대값으로 보낸다. Card 의 열 ·
// 고른 보기는 그 표지에서 온다(목록 표지와 같은 규칙: 사람이 본 열과 보내는 열이 같다).
type KanbanItemView struct {
	Project   string           `json:"project"`
	At        time.Time        `json:"at"` // 이 상세를 지은 서버 시각 - 화면의 나이(「신호 N분 전」)가 이 시각 기준이다
	Item      model.Item       `json:"item"`
	Card      KanbanCard       `json:"card"`
	View      *board.View      `json:"view"`
	Judgments []KanbanJudgment `json:"judgments"`
	Revisions []KanbanRevision `json:"revisions"`
	Viewer    KanbanViewer     `json:"viewer"`
	// Claim 은 살아 있는 선점이다(없으면 null) - 표지(View)와 같은 스냅숏이다. 상세의 [폐기]가 본 상태(expected_holder · expected_since)로
	// 그대로 싣는다. 스냅숏을 못 읽었으면(View 가 null) 이것도 null 이고 화면은 [폐기]를 안 단다.
	Claim *ClaimNow `json:"claim"`
	// Family 는 show 의 가족 칸 전체다(부모 요약 · 자식 n/m · 자식 목록 앞 model.FamilyChildLimit 개 - ShowItem 과 같은 스냅숏). 못 읽었으면
	// null 이고 실패 한 줄(family)이다. 카드 머리 칩은 Card.Family(같은 값을 칸반 꼴로)다.
	Family *model.ItemFamily `json:"family"`
	// Route 는 이 카드의 「알림이 갈 칸」이다(받는 세션 사다리 첫 칸 - 다른 스냅숏 · 표시 전용). 못 읽었으면 null 이고 실패 한 줄(route)이다.
	Route *ProgressCoordinator `json:"route"`
	Derived
}

// KanbanItem 은 카드 상세를 낸다. 관문 · 표지 · 판단 · 개정은 ShowItem 그대로이고, 사람 축만 따로 읽는다(store.ItemPeople - 표시 전용).
func (s *Service) KanbanItem(ctx context.Context, project, itemID string) (KanbanItemView, error) {
	res, err := s.ShowItem(ctx, ShowInput{Project: project, ItemID: itemID})
	if err != nil {
		return KanbanItemView{}, err
	}
	it := res.Item
	project = it.Project
	now := s.now()
	d := &derive{}
	d.failures = append(d.failures, res.Failures...)
	ppl, err := s.st.ItemPeople(ctx, project, it.ID)
	if err != nil {
		return KanbanItemView{}, err
	}
	accounts := boardPersons(ppl.Accounts)
	viewerID, viewer := kanbanViewer(ctx, accounts)
	claimed := ppl.Claim != nil
	// 프로젝트 등록은 커밋 링크(remote_url)와 작업 중 브랜치의 재료다. 못 읽으면 커밋은 sha 글자만, 브랜치는 미확인이고 Failures 한 줄이다.
	proj, perr := s.st.GetProject(ctx, project)
	if perr != nil {
		d.fail("project", perr)
	}
	c := board.CardOf(it, claimed, board.Bases{Repo: proj.RemoteURL})
	var mark *board.Mark
	if res.View != nil {
		m := res.View.Mark
		mark = &m
		c.Column = m.Column
		if c.Decision != nil {
			c.Decision.Chosen = res.View.Chosen
		}
	}
	var branches map[string]string
	if claimed && perr == nil {
		branches = s.sessionBranches(ctx, proj, now, d)
	}
	facts := peopleFacts(it, c.Column, ppl.CreatedBy, workerFacts(it, c.Column, ppl.Claim, ppl.Sessions, branches), accounts)
	out := KanbanItemView{Project: project, At: now, Item: it, View: res.View, Viewer: viewer, Family: res.Family,
		Card: KanbanCard{Card: c, Project: project, Mark: mark, People: board.PeopleOf(facts), MyTurn: board.MyTurn(facts, viewerID),
			Family: kanbanFamilyFrom(it.State, res.Family)},
		Judgments: make([]KanbanJudgment, 0, len(res.Judgments)), Revisions: make([]KanbanRevision, 0, len(res.Revisions))}
	if res.Subproject != nil {
		out.Card.Subproject = kanbanAttach(*res.Subproject)
	}
	if out.Route = s.cardRoute(ctx, project, it.ID, d); out.Route != nil {
		if err := s.addSessions(ctx, ppl.Sessions, out.Route.sessionIDs()); err != nil {
			d.fail(axisRoute, err) // 줄의 세션이 「세션 행 없음」으로 그려지지 않게 줄째 미확인으로 둔다(안 보임 ≠ 없음)
			out.Route = nil
		} else {
			fillCoordFacts(ppl.Sessions, accounts, out.Route)
		}
	}
	if res.Claim != nil {
		at := res.Claim.At
		out.Claim = &ClaimNow{Holder: res.Claim.SessionID, Since: &at}
	}
	if it.State == model.ItemOpen || it.State == model.ItemClaimed { // 닫힌 카드의 종료 선언은 뜻이 없다(null)
		decls, err := s.closeDeclarationsOf(ctx, project, []model.Item{it})
		if err != nil {
			d.fail(axisCloseDeclared, err)
		}
		out.Card.CloseDeclared = closeDeclaredOf(decls, it.ID, err == nil)
	}
	for _, j := range res.Judgments {
		a := ppl.JudgmentAuthors[j.ID]
		out.Judgments = append(out.Judgments, KanbanJudgment{Judgment: j, Author: board.PersonOf(accounts, a.Author), Via: a.Via,
			Act: board.HumanNoteAct(j)})
	}
	for _, r := range res.Revisions {
		out.Revisions = append(out.Revisions, KanbanRevision{ItemRevision: r, Author: board.PersonOf(accounts, ppl.RevisionAuthors[r.Rev])})
	}
	out.Derived = d.result(now)
	return out, nil
}

// workerFacts 는 진행 중 카드의 작업 중 세션 사실이다: 살아 있는 선점의 세션, 선점이 없으면 status:running 을 단 세션(dispatched_by -
// 작업자를 띄운 세션, 그 계정 · 기기에서 돈다). 띄운 세션의 브랜치는 작업자의 것이 아니라 싣지 않는다(미확인). 진행 중이 아니거나 둘 다
// 없으면 nil 이다.
func workerFacts(it model.Item, column string, claim *store.BoardClaim, sessions map[string]store.BoardSession,
	branches map[string]string) *board.WorkerFacts {
	if column != board.ColumnRunning {
		return nil
	}
	sid, dispatched := "", false
	switch {
	case claim != nil:
		sid = claim.SessionID
	case it.DispatchedBy != "":
		sid, dispatched = it.DispatchedBy, true
	default:
		return nil
	}
	bs := sessions[sid]
	f := &board.WorkerFacts{Found: bs.Found, MachineName: bs.MachineName, Hostname: bs.Hostname, AccountID: bs.AccountID,
		LastSignal: bs.LastSignal, Dispatched: dispatched}
	if !dispatched {
		f.Branch = branches[sid]
	}
	return f
}

// peopleFacts 는 항목 · 열 · 만든 계정 · 작업 중 세션을 사람 축 판정의 입력으로 묶는다.
func peopleFacts(it model.Item, column, createdBy string, w *board.WorkerFacts, accounts map[string]board.Person) board.PeopleFacts {
	return board.PeopleFacts{CreatedBy: createdBy, Assignee: it.Assignee, Column: column, HumanState: board.HumanState(it.Labels),
		Worker: w, Accounts: accounts}
}

// sessionBranches 는 프로젝트의 창 안 세션마다 git 이 읽은 브랜치다(세션 카드 파생 - 옛 GET / 대시보드가 렌더마다 돌던 그 길, 같은 보관본).
// 못 읽은 세션은 키가 없다(미확인). 파생 전체가 실패하면 빈 표와 파생 실패 한 줄이다 - 칸반을 죽이지 않는다.
func (s *Service) sessionBranches(ctx context.Context, proj model.Project, now time.Time, d *derive) map[string]string {
	cards, _, err := s.sessionCardsAndRoots(ctx, proj, s.cut(now, 0), "", readScreen, d)
	if err != nil {
		d.fail("branch", err)
		return nil
	}
	out := make(map[string]string, len(cards))
	for _, c := range cards {
		if c.BranchKnown && c.View.Branch != "" {
			out[c.View.Session.ID] = c.View.Branch
		}
	}
	return out
}

// boardPersons 는 원장 계정 칸을 사람 축의 계정으로 옮긴다.
func boardPersons(in map[string]store.BoardAccount) map[string]board.Person {
	out := make(map[string]board.Person, len(in))
	for id, a := range in {
		out[id] = board.Person{ID: a.ID, Login: a.Login, Name: a.DisplayName, Disabled: a.Disabled}
	}
	return out
}

// kanbanViewer 는 요청 주체(게이트가 ctx 에 실은 것)의 계정 id 와 화면에 그릴 꼴이다. 주체가 없는 ctx(서버 안 호출)는 계정 없는 주체다.
func kanbanViewer(ctx context.Context, accounts map[string]board.Person) (string, KanbanViewer) {
	p, _ := auth.FromContext(ctx)
	return p.AccountID, KanbanViewer{Account: board.PersonOf(accounts, p.AccountID), Kind: string(p.Kind)}
}

// BoardViewer 는 요청 주체를 화면에 그릴 꼴과, 담당자로 고를 수 있는 계정(켜진 계정 · 로그인 순)이다(화면 머리 - /ui/projects.json). 둘은
// 계정 표 한 읽기에서 낸다. 고를 수 있는지는 표시일 뿐이다 - 담당자 쓰기(Assign)가 쓰기 Tx 안에서 대상 계정을 다시 잰다.
func (s *Service) BoardViewer(ctx context.Context) (KanbanViewer, []board.Person, error) {
	accts, err := s.st.BoardAccounts(ctx)
	if err != nil {
		return KanbanViewer{}, nil, err
	}
	persons := boardPersons(accts)
	_, v := kanbanViewer(ctx, persons)
	pick := make([]board.Person, 0, len(persons))
	for _, p := range persons {
		if !p.Disabled {
			pick = append(pick, p)
		}
	}
	slices.SortFunc(pick, func(a, b board.Person) int { return strings.Compare(a.Login, b.Login) }) // 맵 순회 순서에 맡기지 않는다
	return v, pick, nil
}

// boardUnfilled 는 서버 보드의 「사람 축 못 채움」 게이지다: 프로젝트마다 마지막으로 그린 칸반 한 장의 축별 수(board.OwedUnfilled). 렌더마다
// 쌓지 않는다 - 같은 카드의 같은 칸을 읽기마다 다시 세면 탭 수 × 갱신 수만큼 부푼 수가 「지금 못 채운 것」을 가린다.
type boardUnfilled struct {
	mu sync.Mutex
	n  map[string]map[string]int // 프로젝트 -> 축 -> 수
}

// setUnfilled 는 프로젝트 하나의 마지막 칸반의 못 채움으로 그 몫을 갈아 끼운다.
func (s *Service) setUnfilled(project string, owed map[string]int) {
	s.unfilled.mu.Lock()
	defer s.unfilled.mu.Unlock()
	if s.unfilled.n == nil {
		s.unfilled.n = map[string]map[string]int{}
	}
	s.unfilled.n[project] = owed
}

// BoardUnfilled 는 프로젝트마다 마지막으로 그린 칸반의 못 채운 사람 축 수의 합이다(축 이름 -> 수, board.OwedAxes 의 축만). 게이지다 -
// 원장 · 관측이 채우면 다음 칸반에서 줄어든다. 스펙 V2 는 이것이 0 이다.
func (s *Service) BoardUnfilled() map[string]int {
	s.unfilled.mu.Lock()
	defer s.unfilled.mu.Unlock()
	out := map[string]int{}
	for _, axes := range s.unfilled.n {
		for a, n := range axes {
			out[a] += n
		}
	}
	return out
}
