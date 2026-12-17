package service

import (
	"context"
	"time"

	"github.com/kweiza/flightdeck/internal/judge"
	"github.com/kweiza/flightdeck/internal/store"
)

// 갈래 관리 화면(서버 보드의 page=subprojects, `/projects/{key}/subprojects`)의 읽기다.
//
// ★ 새 읽기 길이 아니다: 정의 · 개정 머리 · 명부 · 갈래 집계 · 낡음 재료 · 이력은 GET subprojects 와 같은 한 스냅숏(Subprojects)이고, 화면
//   자리(SubprojectsQuery.Screen - 칸반 건강과 같은 git 자리 · 예산)로 읽는다. 열린 카드 수 · 낡음 · 조정 세션은 서버 판정을 칸반 머리와
//   같은 꼴(branchesView · healthView · branchCoordinators)로 옮겨 싣는다 - 화면은 판정을 짓지 않는다.
// ★ 쓰기 기대값은 rev 하나다. 그것은 정의와 같은 스냅숏이다. 조정 세션 줄은 다른 읽기라 표시 전용이다.
// ★ 열람은 칸반과 같은 문턱(GateTargetProject, 세션 없음)이다. 쓰지 않는다(세션 · 이벤트 · 멱등 표도).

// SubprojectsBoardHistory 는 화면에 싣는 이력 줄 수다(더 오래된 것은 history_more - `fd project sub ls --history`).
const SubprojectsBoardHistory = 50

// SubprojectsBoardView 는 갈래 관리 화면 한 장이다. 칸 이름을 명시한다(SubprojectsPage 를 품으면 갈래 집계의 branches 칸과 화면 머리의
// branches 칸이 겹친다).
type SubprojectsBoardView struct {
	Project     string             `json:"project"`
	At          time.Time          `json:"at"`
	Rev         int64              `json:"rev"` // 개정 머리 - 쓰기의 expected_rev 로 그대로 싣는다
	Subprojects []SubprojectView   `json:"subprojects"`
	Root        string             `json:"root"`
	Members     []SubprojectMember `json:"members"`
	// Branches 는 갈래마다 열린 · 고정 카드 수와 조정 세션 줄(칸반 머리와 같은 꼴)이다. 갈래가 없으면 Branches.branches 가 빈 목록이고
	// 줄을 안 짓는다.
	Branches *KanbanBranches          `json:"branches"`
	Shadowed []judge.SubprojectShadow `json:"shadowed"`
	// Health 는 낡음(기본 브랜치 몫)과 그 한 줄 · 건마다의 짧은 글(texts[i] = items[i] 의 DriftShort)이다. 정의가 없으면 null 이다.
	Health      *SubprojectsBoardHealth `json:"health"`
	History     []SubprojectHistoryRow  `json:"history"`
	HistoryMore bool                    `json:"history_more"`
	HistoryOpen string                  `json:"history_open"`
	Derived
}

// SubprojectsBoardHealth 는 칸반 머리의 낡음(KanbanHealth)에 건마다의 짧은 글을 더한 것이다 - 화면이 낡음 문장을 짓지 않게.
type SubprojectsBoardHealth struct {
	KanbanHealth
	Texts []string `json:"texts"`
}

// SubprojectsBoard 는 프로젝트 project 의 갈래 관리 화면 한 장을 낸다.
func (s *Service) SubprojectsBoard(ctx context.Context, project string) (SubprojectsBoardView, error) {
	project, err := s.GateTargetProject(ctx, "", project)
	if err != nil {
		return SubprojectsBoardView{}, err
	}
	page, err := s.Subprojects(ctx, project, SubprojectsQuery{HistoryLimit: SubprojectsBoardHistory, Screen: true})
	if err != nil {
		return SubprojectsBoardView{}, err
	}
	now := s.now()
	d := &derive{}
	view := SubprojectsBoardView{Project: page.Project, At: now, Rev: page.Rev, Subprojects: page.Subprojects, Root: page.Root,
		Members: page.Members, Branches: branchesView(page.SubprojectBranches), Shadowed: page.Shadowed,
		History: page.History, HistoryMore: page.HistoryMore, HistoryOpen: page.HistoryOpen}
	if view.History == nil {
		view.History = []SubprojectHistoryRow{}
	}
	if h := healthView(page.Health); h != nil {
		view.Health = &SubprojectsBoardHealth{KanbanHealth: *h, Texts: make([]string, 0, len(h.Items))}
		for _, it := range h.Items {
			view.Health.Texts = append(view.Health.Texts, DriftShort(it))
		}
	}
	if len(view.Branches.Branches) > 0 { // 갈래가 없으면 조정 세션 줄도 계정 읽기도 없다
		if accts, err := s.st.BoardAccounts(ctx); err != nil {
			s.failQuery(ctx, d, axisCoordinator, err) // 계정 축 없이 그리면 띄운 사람이 「없음」으로 보인다 - 줄을 미확인으로 둔다
		} else {
			s.branchCoordinators(ctx, page.Project, view.Branches, map[string]store.BoardSession{}, boardPersons(accts), d)
		}
	}
	view.Derived = d.result(now)
	return view, nil
}
