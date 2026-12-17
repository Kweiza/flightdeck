package service

import (
	"context"
	"encoding/json"
	"fmt"
	"time"

	"github.com/kweiza/flightdeck/internal/board"
	"github.com/kweiza/flightdeck/internal/judge"
	"github.com/kweiza/flightdeck/internal/model"
	"github.com/kweiza/flightdeck/internal/store"
)

// 칸반의 구조 축(스펙 「서버 보드」의 갈래 · 서브태스크): 카드마다의 갈래 · 가족 칩 재료, 머리의 갈래 집계 · 갈래마다 조정 세션 · 낡음 건강
// 줄, 카드 상세의 「알림이 갈 칸」. 판정은 이미 있는 것만 쓴다 - 갈래 judge.AttachOf · tallyBranches, 닫을 차례 board.ChildrenClosed, 사다리
// accountLadders(judge.DoorbellLadder), 낡음 SubprojectHealth. 화면은 갈래 · 낡음 · 사다리를 계산하지 않는다.
//
// ★ 목록 · 갈래 · 가족 · 건강 재료는 칸반 스냅숏(store.BoardSnapshot) 한 읽기다. 조정 세션 · 사다리는 다른 스냅숏이라 표시 전용이다 - 쓰기의
//   기대값으로 쓰지 않는다(쓰기 기대값은 상세의 item.parent · view.rev 뿐이다).
// ★ 안 보임 ≠ 없음: 축을 못 읽으면 그 칸은 null 이고 실패 한 줄이다(칩 0 을 「갈래 없음 · 자식 없음」으로 접지 않는다).

// 칸반 · 카드 상세의 구조 축 실패 이름이다(Failures 한 줄). 갈래 · 가족은 store 의 축 이름 그대로다.
const (
	axisCoordinator      = "coordinator"
	axisRoute            = "route"
	axisSubprojectHealth = "subproject_health"
)

// KanbanFamily 는 칸반 카드의 가족 칩 재료다(카드 상세의 카드도 같은 꼴 - 자식 목록 전체는 상세의 family 칸). Parent 는 부모 요약이다: 부모가
// 없으면 nil, 읽기 범위 밖이면 nil 이고 ParentOutOfScope, 원장에 없으면 좌표만 차고 ParentMissing. Children 은 이 카드를 가리키는 자식 셈
// (자식이 없으면 nil). CloseTurn 은 「닫을 차례」다(board.ChildrenClosed - 서버 판정 하나).
type KanbanFamily struct {
	Parent           *model.ItemBrief  `json:"parent"`
	ParentMissing    bool              `json:"parent_missing"`
	ParentOutOfScope bool              `json:"parent_out_of_scope"`
	Children         *model.ChildCount `json:"children"`
	CloseTurn        bool              `json:"close_turn"`
}

// kanbanFamilyOf 는 칸반 스냅숏의 구조 축에서 카드 it 의 가족 칩 재료를 짓는다. 축을 못 읽었으면(또는 그 부모 좌표가 스냅숏에 없으면) nil 이다.
func kanbanFamilyOf(it model.Item, st *store.BoardStructure) *KanbanFamily {
	if st == nil || st.FamilyErr != nil {
		return nil
	}
	f := &KanbanFamily{}
	if it.Parent != nil {
		p, ok := st.Parents[*it.Parent]
		if !ok {
			return nil // 같은 카드 목록에서 읽은 좌표라 일어나지 않는다 - 일어나면 「부모 없음」으로 지어 내지 않는다
		}
		if p.OutOfScope {
			f.ParentOutOfScope = true
		} else {
			b := p.Brief
			f.Parent, f.ParentMissing = &b, p.Missing
		}
	}
	if c, ok := st.Children[it.ID]; ok {
		f.Children = &c
	}
	f.CloseTurn = board.ChildrenClosed(it.State, f.Children)
	return f
}

// kanbanFamilyFrom 은 show 의 가족 칸(같은 스냅숏의 ItemFamily)을 칸반 카드의 꼴로 옮긴다. 가족을 못 읽었으면 nil 이다.
func kanbanFamilyFrom(state model.ItemState, f *model.ItemFamily) *KanbanFamily {
	if f == nil {
		return nil
	}
	out := &KanbanFamily{Parent: f.Parent, ParentMissing: f.ParentMissing, ParentOutOfScope: f.ParentOutOfScope}
	if f.Total > 0 {
		out.Children = &model.ChildCount{Open: f.Open, Total: f.Total}
	}
	out.CloseTurn = board.ChildrenClosed(state, out.Children)
	return out
}

// KanbanAttach 는 카드 하나의 갈래 판정과 그 사람 글이다(board.BranchText · PinLostText - show · CLI 와 같은 말). 화면은 글을 짓지
// 않고 싣는다 - 칩의 생김(고정 · 걸침 · 잃은 고정)만 판정 칸에서 고른다.
type KanbanAttach struct {
	judge.SubprojectAttach
	Text        string `json:"text"`
	PinLostText string `json:"pin_lost_text"`
}

func kanbanAttach(a judge.SubprojectAttach) *KanbanAttach {
	return &KanbanAttach{SubprojectAttach: a, Text: board.BranchText(a), PinLostText: board.PinLostText(a)}
}

// KanbanBranch 는 갈래 하나의 열린 카드 수 · 이름 글(board.BranchRefText)과 그 갈래의 조정 세션 줄 자리다. Coordinator 는
// KanbanBranches.Coordinators 의 자리 번호이고, nil 이면 그 줄을 못 읽었다(실패 한 줄 coordinator).
type KanbanBranch struct {
	SubprojectBranchCount
	Text        string `json:"text"`
	Coordinator *int   `json:"coordinator"`
}

// KanbanBranches 는 칸반 머리의 갈래 집계(tallyBranches 그대로 - 열린 · 진행 중 카드)와 갈래마다의 조정 세션 줄이다. 정의 · 멤버가 없는
// 프로젝트는 Branches 가 빈 목록이고 줄을 안 짓는다(null - 갈래 거르기 · 머리를 안 그린다). Notes 는 가려진 정의 · 정의에 없는 고정 수의
// 줄이다(board.ShadowedText · PinsLostCountText - `fd project sub ls` 와 같은 말).
//
// ★ 조정 세션 줄은 표(Coordinators) 하나에 같은 결과를 한 번만 싣고, 갈래 · 프로젝트 몫(ProjectCoordinator)은 그 자리 번호로 가리킨다 -
// 서브 프로젝트 · 멤버 갈래는 대개 같은 프로젝트 조정 세션으로 올라가므로, 갈래마다 세션 목록을 복제하면 응답이 정의 수 × 후보 수로
// 부푼다. 갈래가 있는데 표 · 자리가 null 이면 못 읽었다(실패 한 줄 coordinator).
type KanbanBranches struct {
	Branches           []KanbanBranch         `json:"branches"`
	ProjectShareOpen   int                    `json:"project_share_open"`
	Coordinators       []*ProgressCoordinator `json:"coordinators"`
	ProjectCoordinator *int                   `json:"project_coordinator"`
	Notes              []string               `json:"notes"`
}

// dropCoordinators 는 조정 세션 줄을 통째로 미확인으로 둔다(표 · 자리 모두 null).
func (b *KanbanBranches) dropCoordinators() {
	b.Coordinators, b.ProjectCoordinator = nil, nil
	for i := range b.Branches {
		b.Branches[i].Coordinator = nil
	}
}

// KanbanHealth 는 서브 프로젝트 낡음(기본 브랜치 몫)과 그 한 줄이다 - 한 줄은 doctor · ls · 배너와 같은 SubprojectHealth.Line 이다.
type KanbanHealth struct {
	SubprojectHealth
	Line string `json:"line"`
}

// kanbanAxes 는 칸반 스냅숏이 함께 읽을 구조 축이다: 부모 좌표의 읽기 범위는 show 의 가족과 같은 판정(세션 없는 화면 요청), 건강 예산은
// 보드 화면 자리(healthScreenBudget - 스냅숏 앞에서 센다, 실시계).
func (s *Service) kanbanAxes() store.BoardAxes {
	return store.BoardAxes{Structure: true, Scope: s.scoped(showFamilyScope("")), HealthBy: time.Now().Add(healthScreenBudget)}
}

// kanbanBranches 는 칸반 스냅숏의 갈래 재료로 카드마다의 갈래(열린 · 진행 중 · 끝남 열 모두)와 머리의 집계를 짓는다(갈래 이음매
// cardBranches). 갈래 재료를 못 읽었으면 둘 다 nil 이고 실패 한 줄(subproject)이다.
func (s *Service) kanbanBranches(ctx context.Context, project string, snap store.BoardSnapshot, d *derive) (map[string]judge.SubprojectAttach, *KanbanBranches) {
	if snap.Structure == nil {
		return nil, nil
	}
	if snap.Structure.Branch.Err != nil {
		s.failQuery(ctx, d, store.AxisSubproject, snap.Structure.Branch.Err)
		return nil, nil
	}
	counts, attach := cardBranches(project, snap.Structure.Branch.Source, snap.Items, snap.Closed)
	return attach, branchesView(counts)
}

// branchesView 는 갈래 집계 counts 를 화면 머리의 꼴로 옮긴다: 갈래마다의 글(board.BranchRefText)과 가려진 정의 · 정의에 없는 고정 수의 줄
// (`fd project sub ls` 와 같은 말). 조정 세션 줄은 비어 있다(branchCoordinators 가 채운다). 칸반 머리와 갈래 관리 화면이 이 하나를 쓴다.
// 순수 함수다.
func branchesView(counts SubprojectBranches) *KanbanBranches {
	out := &KanbanBranches{Branches: make([]KanbanBranch, 0, len(counts.Branches)), ProjectShareOpen: counts.ProjectShareOpen,
		Notes: []string{}}
	for _, b := range counts.Branches {
		out.Branches = append(out.Branches, KanbanBranch{SubprojectBranchCount: b,
			Text: board.BranchRefText(judge.BranchRef{Kind: b.Kind, Name: b.Name})})
	}
	for _, sh := range counts.Shadowed {
		out.Notes = append(out.Notes, board.ShadowedText(sh))
	}
	for _, l := range counts.PinsLost {
		out.Notes = append(out.Notes, board.PinsLostCountText(l.Name, l.Why, l.Open))
	}
	return out
}

// kanbanHealth 는 스냅숏의 건강 재료로 낡음과 그 한 줄을 짓는다(정의가 없으면 nil). git 은 화면 자리(readScreen)에서 by 까지만 읽는다.
// 원장 재료를 못 읽었으면(HealthRead.Err - 시간 초과 · 질의 실패) nil 과 실패 한 줄(subproject_health)이다 - 읽었지만 판정할 수 없는 것
// (저장소 없음 · git 실패)만 건강 한 줄의 미확인 글로 싣는다(안 보임 ≠ 없음 - 조회 실패를 「낡음 판정」처럼 그리지 않는다).
func (s *Service) kanbanHealth(ctx context.Context, project string, snap store.BoardSnapshot, by time.Time, d *derive) *KanbanHealth {
	if snap.Structure == nil || snap.Structure.Health == nil {
		return nil
	}
	if err := snap.Structure.Health.Err; err != nil {
		s.failQuery(ctx, d, axisSubprojectHealth, err)
		return nil
	}
	return healthView(s.subprojectHealth(ctx, readScreen, by, healthSource{Project: project, Branch: snap.Structure.Branch.Source,
		Read: *snap.Structure.Health}, false))
}

// healthView 는 낡음 h 와 그 한 줄(SubprojectHealth.Line - doctor · ls · 배너와 같은 글)이다. h 가 nil 이면 nil 이다. 순수 함수다.
func healthView(h *SubprojectHealth) *KanbanHealth {
	if h == nil {
		return nil
	}
	return &KanbanHealth{SubprojectHealth: *h, Line: h.Line()}
}

// kanbanCoordinators 는 갈래마다 · 프로젝트 몫의 조정 세션 줄을 읽기 스냅숏 하나에서 짓는다: 이 프로젝트의 재료(띄움 기록 · 계정마다 후보 ·
// 갈래 색인)를 한 번 읽고(accountLadders - 빈 카드), 갈래마다 그 갈래에 지금 새로 맡길 일(ask)이 받을 계정(askRecipients - 쓰기의 askMaterial 과
// 같은 규칙)마다 그 갈래에 붙은 카드의 재료로 바꾼 사다리의 첫 칸이다(branchLadder - 서브 프로젝트는 고정한 빈 카드, 멤버는 그 자리 안 카드:
// 초인종이 그 갈래 카드에 짓는 것과 같은 재료 · 같은 judge.DoorbellLadder). 프로젝트 몫은 빈 카드다. 질의가 정의 · 멤버 수에 비례하지 않는다.
// 같은 결과는 표에 한 번만 싣는다(coordKey). 표시 전용이다. 못 읽으면 표 · 자리가 모두 nil 이고 실패 한 줄(coordinator)이다. 반환은 표에 든
// 세션 id 들이다(세션 칸을 함께 읽는다).
func (s *Service) kanbanCoordinators(ctx context.Context, project string, b *KanbanBranches, d *derive) []string {
	if b == nil || len(b.Branches) == 0 {
		return nil // 갈래가 없는 프로젝트는 갈래 머리를 안 그린다 - 프로젝트 몫 줄은 진행 화면에 있다(null = 안 지었다)
	}
	var lines []*ProgressCoordinator
	share, at := 0, make([]int, len(b.Branches))
	err := s.st.ReadTx(ctx, func(r store.Reader) error {
		now := s.now()
		launched, err := store.LaunchedCoordinatorsIn(ctx, r, project, now)
		if err != nil {
			return err
		}
		base, per, err := s.accountLadders(ctx, r, project, store.DoorbellCard{}, nil, launchedAccounts(launched), now)
		if err != nil {
			return err
		}
		lines = nil // 읽기를 다시 하면 처음부터 짓는다
		seen := map[string]int{}
		put := func(c *ProgressCoordinator) int {
			k := coordKey(c)
			if n, ok := seen[k]; ok {
				return n
			}
			seen[k] = len(lines)
			lines = append(lines, c)
			return len(lines) - 1
		}
		rule, accounts := askRecipients(base.Ask, nil, launched)
		share = put(coordLine(rule, accounts, base.In.BranchesKnown, per, nil))
		for i, br := range b.Branches {
			ref := judge.BranchRef{Kind: br.Kind, Name: br.Name}
			rule, accounts := askRecipients(base.Ask, &ref, launched)
			at[i] = put(coordLine(rule, accounts, base.In.BranchesKnown, per, func(in judge.LadderInput) judge.LadderInput { return branchLadder(in, ref) }))
		}
		return ctx.Err()
	})
	if err != nil {
		s.failQuery(ctx, d, axisCoordinator, err)
		return nil
	}
	b.Coordinators, b.ProjectCoordinator = lines, &share
	for i := range b.Branches {
		n := at[i]
		b.Branches[i].Coordinator = &n
	}
	var ids []string
	for _, c := range lines {
		ids = append(ids, c.sessionIDs()...)
	}
	return ids
}

// branchCoordinators 는 갈래마다 · 프로젝트 몫 조정 세션 줄을 짓고(kanbanCoordinators) 그 세션 사실을 채운다 - 칸반 머리와 갈래 관리 화면이
// 이 하나를 쓴다. rows 는 이미 읽은 세션 칸이다(없는 id 만 더 읽는다 - addSessions). 세션 칸을 못 읽으면 줄의 세션이 「세션 행 없음」으로
// 그려지므로 줄을 통째로 미확인으로 둔다(안 보임 ≠ 없음 - 실패 한 줄 coordinator).
func (s *Service) branchCoordinators(ctx context.Context, project string, b *KanbanBranches, rows map[string]store.BoardSession,
	accounts map[string]board.Person, d *derive) {
	ids := s.kanbanCoordinators(ctx, project, b, d)
	if len(ids) == 0 {
		return
	}
	if err := s.addSessions(ctx, rows, ids); err != nil {
		s.failQuery(ctx, d, axisCoordinator, err)
		b.dropCoordinators()
		return
	}
	fillCoordFacts(rows, accounts, b.Coordinators...)
}

// coordKey 는 조정 세션 줄(세션 사실을 채우기 전)의 같음 열쇠다 - 칸 · 이름 · 갈래 · degraded · 세션(id · 프로젝트 · 띄운 자리)이 같으면 같은
// 줄이다(사실은 세션 id 로 같은 칸에서 채운다). 순수 함수다.
func coordKey(c *ProgressCoordinator) string {
	b, err := json.Marshal(c)
	if err != nil {
		return fmt.Sprintf("%p", c) // 일어나지 않는다 - 나면 묶지 않는다(줄이 늘 뿐 틀리지 않는다)
	}
	return string(b)
}

// cardRoute 는 카드 하나의 「알림이 갈 칸」이다: 그 카드의 사람 동작(댓글 · 했어 · 고르기 · 옮기기 · 담당자) 알림이 받을 계정(store.CardRecipientsIn
// - 쓰기와 같은 재료 · 규칙)마다 그 카드의 사다리 첫 칸(accountLadders - 카드의 세션 열쇠 · 고정 · 경로). 읽기 스냅숏 하나이고 표시 전용이다.
// 못 읽으면 nil 과 실패 한 줄(route)이다.
func (s *Service) cardRoute(ctx context.Context, project, itemID string, d *derive) *ProgressCoordinator {
	var out *ProgressCoordinator
	err := s.st.ReadTx(ctx, func(r store.Reader) error {
		card, keys, err := cardSessionsIn(ctx, r, project, itemID)
		if err != nil {
			return err
		}
		rule, accounts, err := store.CardRecipientsIn(ctx, r, project, itemID)
		if err != nil {
			return err
		}
		base, per, err := s.accountLadders(ctx, r, project, card, keys, accounts, s.now())
		if err != nil {
			return err
		}
		out = coordLine(rule, accounts, base.In.BranchesKnown, per, nil)
		return ctx.Err()
	})
	if err != nil {
		s.failQuery(ctx, d, axisRoute, err)
		return nil
	}
	return out
}

// fillCoordFacts 는 조정 세션 줄들의 세션 사실을 세션 칸 rows 에서 채운다(없는 세션은 Found 거짓 - 지어 내지 않는다). 받는 계정의 사람 칸은
// 원장 계정 칸이다(세션은 그 계정 기기의 후보라 세션마다 계정을 따로 싣지 않는다). 창 판정(in_span)은 하지 않는다 - null 이고 화면은 「관측 안 함」이다(진행 화면의 창 판정을 다른 스냅숏에서 흉내 내지 않는다).
func fillCoordFacts(rows map[string]store.BoardSession, accounts map[string]board.Person, lines ...*ProgressCoordinator) {
	for _, c := range lines {
		if c == nil {
			continue
		}
		for a := range c.Accounts {
			line := &c.Accounts[a]
			line.Account = board.PersonOf(accounts, line.AccountID)
			for i := range line.Sessions {
				id := line.Sessions[i].ID
				line.Sessions[i].ProgressSessionFacts = sessionFacts(rows[id], id, nil) // 칸반 · 상세는 창을 재지 않는다(관측 안 함)
			}
		}
	}
}
