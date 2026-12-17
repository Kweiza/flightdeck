package service

import (
	"cmp"
	"context"
	"slices"
	"strings"
	"time"

	"github.com/kweiza/flightdeck/internal/judge"
	"github.com/kweiza/flightdeck/internal/model"
	"github.com/kweiza/flightdeck/internal/store"
)

// 갈래 읽기 - 카드의 갈래는 저장하지 않고 읽을 때 판정한다. 판정 색인(branchScope)과 집계(tallyBranches)를 여기 하나로 둔다: show ·
// board · 서브 프로젝트 한 장 · 고정 쓰기가 같은 함수를 지나야 화면마다 갈래가 갈리지 않는다.
//
// ★ 갈래는 겹침 · 선점 · 레인 · 추천 판정에 안 들어간다(그 판정은 이 파일의 어느 것도 부르지 않는다 - 감사 시험).

// branchScope 는 갈래 판정 재료를 프로젝트 project 의 판정 색인으로 짓는다(명부 조립 judge.RosterOf 와 judge.SubprojectScopeOf 를 잇는 자리
// 하나). 스냅숏마다 한 번 짓고 카드마다 judge.AttachOf 로 쓴다.
func branchScope(project string, src store.BranchSource) judge.SubprojectScope {
	return judge.SubprojectScopeOf(project, judge.RosterOf(src.Root, src.Members), src.Defs)
}

// launchPlaceBudget 은 세션 열기 응답의 배너 갈래 읽기(launchPlace) 하나의 상한이다. 요청 기한 · 클라이언트 기한이 있으면 각각
// 남은 몫의 절반보다도 작게 쓴다(subReadBudget) - 본 응답(이미 커밋한 세션 열기)을 돌려줄 시간을 남긴다.
const launchPlaceBudget = time.Second

// subReadBudget 은 본 응답을 클라이언트 기한 안에 돌려주려고 곁 읽기에 거는 하위 기한이다(배너 갈래 읽기 launchPlace · 판정 자리 git
// judgeGitBy). 순수 함수다: limit 과, 기한마다(제로값은 모름이라 건너뛴다) now 에서 남은 몫의
// 절반 중 가장 작은 것. 남은 몫이 없으면 0 이하다(읽기는 바로 끊기고 배너만 생략된다).
//
// ★ 클라이언트 기한(FD_TIMEOUT - 짧게 둔 훅)이 1초보다 짧으면 고정 1초로는 갈래 읽기가 클라이언트 기한을 넘겨, 세션은 열려도 훅이 성공
// 응답을 못 받고 뒤의 받는 곳 적기(소켓 등록)를 건너뛴다. 서버의 요청 ctx 는 클라이언트 기한을 모르므로 따로 받는다.
func subReadBudget(limit time.Duration, now time.Time, deadlines ...time.Time) time.Duration {
	budget := limit
	for _, dl := range deadlines {
		if dl.IsZero() {
			continue
		}
		if half := dl.Sub(now) / 2; half < budget {
			budget = half
		}
	}
	return budget
}

// launchPlace 는 세션 열기 응답의 띄운 자리 갈래(SessionResult.Launch)다 - 배너가 읽는 화면이라 갈래 이음매가 여기 있다. 띄운 자리
// rel 이 프로젝트 project(실제로 연 세션 행의 프로젝트)의 어느 갈래에 드는가다(judge.LaunchBranch). 갈래 재료(정의 · 명부)는 세션
// 등록 커밋 **뒤** 읽기 스냅숏 하나에서 읽는다 - 이 읽기가 실패해도 세션은 열려 있고(곁가지 읽기가 등록을 깨지 않는다), 그때는 nil 이다.
//
// ★ 부가 표시용 조회라 짧은 하위 기한(subReadBudget - s.launchBudget, 요청 ctx 와 클라이언트 기한 clientDeadline 각각 남은 몫의
// 절반 이하)으로 읽는다. 정의 표 잠금 · 연결 풀 대기로 넘으면 배너만 생략하고 본 응답을 돌려준다 - 클라이언트 기한을 다 쓰면
// 클라이언트는 열린 세션의 성공 응답을 못 받고 뒤의 받는 곳 적기도 건너뛴다.
func (s *Service) launchPlace(ctx context.Context, project string, rel *string, clientDeadline time.Time) *LaunchPlace {
	reqDeadline, _ := ctx.Deadline()
	rctx, cancel := context.WithTimeout(ctx, subReadBudget(s.launchBudget, time.Now(), reqDeadline, clientDeadline))
	defer cancel()
	var src store.BranchSource
	if err := s.st.ReadTx(rctx, func(q store.Reader) error {
		var e error
		src, e = store.BranchSourceIn(rctx, q, project)
		return e
	}); err != nil {
		s.log.WarnContext(ctx, "띄운 자리의 갈래를 못 읽었다 — 배너에 싣지 않는다", "project", clip(project, 64), "error", err.Error())
		return nil
	}
	name, known := judge.LaunchBranch(rel, branchScope(project, src))
	if !known {
		return nil
	}
	return &LaunchPlace{Subproject: name}
}

// doorbellBranches 는 받는 세션 사다리(doorbell.go)의 갈래 이음매다 - 갈래 재료(카드 paths · P · P 가 멤버면 루트)를 읽는 면 r 의
// 저장점 안(store.ContainRead)에서 읽어 in 에 채우고, 지금 새로 맡길 일(ask)의 받는 계정 재료(askScope - P 의 갈래 색인)를 낸다. 못 읽은 몫은
// 그 몫만 모른다(로그만, 오류 없음) - 단 요청 기한이 끝났거나 저장점이 깨졌으면(트랜잭션이 망가졌다) 그것은 스냅숏 전체의 오류다.
//
// ★ 저장점이어야 한다: r 은 화면의 읽기 스냅숏(ReadTx)이기도 하고 계획기의 쓰기 트랜잭션(Tx.Reader)이기도 하다. 계획기는 이 뒤에 시도를
// 쓴다(PlanAttempts) - 갈래 질의 하나가 실패한 채 트랜잭션이 버려지면(PG 25P02) 화면에 보인 ① 의 시도까지 커밋되지 않는다.
//
// ★ 두 몫을 가른다: ask 의 받는 계정은 P 의 갈래 재료만으로 정한다(쓰기 store.askMaterial 이 P 하나만 읽는다), 사다리 ② · ③ · ④ 는 루트
// 재료까지 다 읽어야 판정한다. 루트만 못 읽었을 때 둘을 하나로 접으면 화면은 프로젝트 줄(모든 띄운 계정)을 보이는데 실제 알림은 서브 프로젝트
// 줄의 계정에만 간다. 그래서 P 를 읽었으면 askScope 는 Known 이고, 루트를 못 읽었으면 in 만 모른다(BranchesKnown 거짓).
// ★ in 의 갈래 칸(Attach · ScopeP · Root · ScopeR · BranchesKnown)은 재료를 **다** 읽은 뒤에 한 번에 채운다. P 는 읽고 루트에서 실패한
// 반쯤 찬 재료가 in 에 남으면, 판정이 BranchesKnown 아닌 다른 칸으로 ②③ 을 가르게 바뀌는 순간 반쪽 재료로 칸이 선다.
func (s *Service) doorbellBranches(ctx context.Context, r store.Reader, card store.DoorbellCard, in *judge.LadderInput) (askScope, error) {
	unread := func(what string, err error) error {
		if cerr := ctx.Err(); cerr != nil {
			return cerr
		}
		s.log.WarnContext(ctx, "받는 세션 사다리의 "+what+"를 못 읽었다 — ① · ⑤ 만 낸다", "project", clip(in.Project, 64), "error", err.Error())
		return nil
	}
	read := func(what, project string) (src store.BranchSource, axisErr, err error) {
		axisErr, err = store.ContainRead(ctx, r, what, func(q store.Reader) error {
			var e error
			src, e = store.BranchSourceIn(ctx, q, project)
			return e
		})
		return src, axisErr, err
	}
	src, axisErr, err := read("갈래 재료", in.Project)
	if err != nil {
		return askScope{}, err
	}
	if axisErr != nil {
		return askScope{}, unread("갈래 재료", axisErr)
	}
	ask := askScope{Known: true, Scope: branchScope(in.Project, src)}
	if card.PathsErr != nil { // 카드 경로도 사다리의 갈래 재료다(ask 의 받는 계정 재료는 아니다)
		return ask, unread("카드 경로", card.PathsErr)
	}
	root, scopeR := "", judge.SubprojectScope{} // P 가 멤버면 그 루트(루트 재료도 읽는다)
	if src.Root != "" && src.Root != in.Project {
		rsrc, axisErr, err := read("루트 갈래 재료", src.Root)
		if err != nil {
			return ask, err
		}
		if axisErr != nil {
			return ask, unread("루트 갈래 재료", axisErr)
		}
		root, scopeR = src.Root, branchScope(src.Root, rsrc)
	}
	in.ScopeP, in.Attach, in.Root, in.ScopeR = ask.Scope, judge.AttachOf(card.Paths, card.Pin, ask.Scope), root, scopeR
	in.BranchesKnown = true
	return ask, nil
}

// branchLadder 는 빈 카드로 읽은 프로젝트 사다리 재료 in 을 갈래 ref 에 붙은 카드의 것으로 바꾼다 - 초인종(Doorbell)이 그 갈래의 카드에
// 짓는 재료와 같다: 서브 프로젝트는 그 이름에 고정한 빈 카드(doorbellBranches 에 DoorbellCard{Pin: name} 을 준 것과 같은 Attach), 멤버는
// 그 멤버 자리 안 경로의 카드(AttachOf 가 내는 갈래 = 멤버 · inside). 멤버 갈래의 카드도 이 프로젝트(루트)의 카드라 알림은 이 프로젝트의
// 사다리로 간다(멤버 프로젝트의 사다리가 아니다). 칸반 갈래 머리가 갈래마다 재료를 다시 읽지 않는다. 갈래 재료를 못 읽었으면 그대로다.
func branchLadder(in judge.LadderInput, ref judge.BranchRef) judge.LadderInput {
	if !in.BranchesKnown {
		return in
	}
	if ref.Kind == judge.BranchSubproject {
		in.Attach = judge.AttachOf(nil, ref.Name, in.ScopeP)
	} else {
		in.Attach = judge.SubprojectAttach{Branch: &ref, Why: judge.AttachInside}
	}
	return in
}

// SubprojectBranchCount 는 갈래 하나의 열린 카드(open · claimed) 수다. Pinned 는 그 가운데 사람이 고정해 붙은 카드 수다.
type SubprojectBranchCount struct {
	Kind   string `json:"kind"`
	Name   string `json:"name"`
	Open   int    `json:"open"`
	Pinned int    `json:"pinned"`
}

// SubprojectPinLostCount 는 정의에 없는(지웠거나 가려진) 이름에 고정된 열린 카드 수다 - 그 카드들은 자동으로 읽힌다.
type SubprojectPinLostCount struct {
	Name string `json:"name"`
	Why  string `json:"why"` // judge.PinGone · PinShadowed
	Open int    `json:"open"`
}

// SubprojectBranches 는 한 스냅숏의 갈래 집계다(서브 프로젝트 한 장 · 보드가 같은 함수로 짓는다). 목록은 비어도 빈 배열이다 - 「집계했는데
// 0」과 「안 실었다(칸 없음)」를 가른다.
type SubprojectBranches struct {
	// Branches 는 살아 있는 갈래마다 한 줄이다(0 장인 갈래도) - 서브 프로젝트(이름순) 먼저, 멤버(id 순) 뒤.
	Branches         []SubprojectBranchCount  `json:"branches"`
	ProjectShareOpen int                      `json:"project_share_open"` // 어느 갈래에도 안 붙은 열린 카드 수
	PinsLost         []SubprojectPinLostCount `json:"pins_lost"`          // 이름순
	Shadowed         []judge.SubprojectShadow `json:"shadowed"`           // 명부와 겹쳐 가려진 정의(이름순)
}

// tallyBranches 는 카드 cards(열린 · 진행 중)를 판정 색인 scope 로 갈래마다 센다. 카드마다의 갈래도 함께 낸다(보드가 싣는다).
// 순수 함수다.
func tallyBranches(scope judge.SubprojectScope, cards []store.BranchCard) (SubprojectBranches, map[string]judge.SubprojectAttach) {
	out := SubprojectBranches{Branches: []SubprojectBranchCount{}, PinsLost: []SubprojectPinLostCount{},
		Shadowed: append([]judge.SubprojectShadow{}, scope.Shadowed...)}
	at := map[judge.BranchRef]int{}
	for _, d := range scope.Live {
		at[judge.BranchRef{Kind: judge.BranchSubproject, Name: d.Name}] = len(out.Branches)
		out.Branches = append(out.Branches, SubprojectBranchCount{Kind: judge.BranchSubproject, Name: d.Name})
	}
	for _, id := range scope.Members() {
		at[judge.BranchRef{Kind: judge.BranchMember, Name: id}] = len(out.Branches)
		out.Branches = append(out.Branches, SubprojectBranchCount{Kind: judge.BranchMember, Name: id})
	}
	lost := map[judge.PinLost]int{}
	attached := make(map[string]judge.SubprojectAttach, len(cards))
	for _, c := range cards {
		a := judge.AttachOf(c.Paths, c.Pin, scope)
		attached[c.ID] = a
		if a.Branch == nil {
			out.ProjectShareOpen++
		} else if i, ok := at[*a.Branch]; ok {
			out.Branches[i].Open++
			if a.Pinned {
				out.Branches[i].Pinned++
			}
		}
		if a.PinLost != nil {
			lost[*a.PinLost]++
		}
	}
	for l, n := range lost {
		out.PinsLost = append(out.PinsLost, SubprojectPinLostCount{Name: l.Name, Why: l.Why, Open: n})
	}
	slices.SortFunc(out.PinsLost, func(a, b SubprojectPinLostCount) int {
		return cmp.Or(strings.Compare(a.Name, b.Name), strings.Compare(a.Why, b.Why))
	})
	return out, attached
}

// branchOfItem 은 항목 하나의 갈래다(show). 재료를 못 읽었으면 nil 이다 - 소비자는 없는 것을 「프로젝트 몫」으로 접지 않는다.
func branchOfItem(it model.Item, b store.BranchRead) *judge.SubprojectAttach {
	if b.Err != nil {
		return nil
	}
	a := judge.AttachOf(it.Paths, it.SubprojectPin, branchScope(it.Project, b.Source))
	return &a
}

// cardBranches 는 칸반 카드들의 갈래다: 열린 · 진행 중 카드 open 은 갈래마다 센다(tallyBranches - 갈래 집계 카드와 같은 술어), 끝남 열 카드
// closed 는 세지 않고 카드의 갈래만 낸다(칩). 갈래 재료 src 는 카드와 한 스냅숏이다. 순수 함수다.
func cardBranches(project string, src store.BranchSource, open, closed []model.Item) (SubprojectBranches, map[string]judge.SubprojectAttach) {
	scope := branchScope(project, src)
	cards := make([]store.BranchCard, 0, len(open))
	for _, it := range open {
		cards = append(cards, store.BranchCard{ID: it.ID, State: it.State, Paths: it.Paths, Pin: it.SubprojectPin})
	}
	counts, attach := tallyBranches(scope, cards)
	for _, it := range closed {
		attach[it.ID] = judge.AttachOf(it.Paths, it.SubprojectPin, scope)
	}
	return counts, attach
}
