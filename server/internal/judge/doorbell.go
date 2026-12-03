package judge

import (
	"slices"
	"strings"

	"github.com/kweiza/flightdeck/internal/model"
)

// 받는 세션 사다리 - 보드가 소유자 동작을 카드 하나에 대해 알릴 때 **어느 조정 세션부터** 울릴지다(board/README 「세션에 알림」).
// 순수 함수 하나(DoorbellLadder)이고, 재료는 service.DoorbellRoute 가 읽기 스냅숏 하나에서 모은다. 서버는 사다리 전체를 한 번에 내고,
// 걷는 것(한 칸에 하나도 못 넣으면 다음 칸)은 받는 쪽이다.
//
// 칸은 위에서부터 ① 카드(그 카드를 띄웠거나 만들었거나 지금 쥔 세션과 같은 Claude Code 세션 - 기계 · cc 로 맞춘다) ② 카드 서브
// 프로젝트(그 범위 안에서 띄운 세션) ③ 프로젝트(어느 서브 프로젝트 범위에도 안 드는 자리에서 띄운 세션) ④ 워크스페이스 루트(카드
// 프로젝트가 명부 멤버면 루트 프로젝트의 ③ 몫) ⑤ 프로젝트 전체(그 프로젝트의 조정 세션 전부 - 예전 규칙)다.
//
// ★ 후보는 조정 세션만이다(CoordinatorWhy, 기존 등록 행). 옛 판이 남긴 codex · attended=false 행은 어느 칸에도 안 선다.
// ★ 띄운 자리를 모르는 세션(launch_rel NULL - 옛 플러그인 · 관측 실패)은 위치의 증거가 없다: ②③④ 에 안 서고, 직접 관계가 입증된
// ① 과 예전 규칙 ⑤ 에만 선다(LaunchBranch 의 known). NULL 을 ③ 으로 올리면 위치를 아는 후보보다 미상 후보가 먼저 울린다.
// ★ 갈래 재료(정의 · 명부)를 못 읽었으면(BranchesKnown 거짓) ②③④ 를 판정하지 않는다 - 재료 없이도 서는 ① 과 ⑤ 만 낸다. 「서브
// 프로젝트 조정 세션 없음」을 지어내지 않는다.
// ★ 한 세션은 처음 든 칸에만 선다(세션 id 로 중복 제거). 그 뒤 빈 칸은 빠진다. 「⑤ 는 위 칸의 합집합 이상」은 중복 제거 **전**의
// 성질이다. 칸 안 순서는 세션 id 오름차순, 칸은 번호 순이다 - 입력 순서 · map 순회에 기대지 않는다.

// 칸 번호와 이름이다(응답의 rung · name).
const (
	RungCard          = 1
	RungSubproject    = 2
	RungProject       = 3
	RungWorkspaceRoot = 4
	RungProjectAll    = 5
)

// RungNames 는 칸 번호의 이름이다(1~5). 응답 · 보드 · 시험이 이 표 하나를 쓴다.
var RungNames = map[int]string{
	RungCard:          "card",
	RungSubproject:    "subproject",
	RungProject:       "project",
	RungWorkspaceRoot: "workspace_root",
	RungProjectAll:    "project_all",
}

// SessionKey 는 Claude Code 세션 하나의 열쇠다(기계 · cc). 받는 곳은 프롬프트를 친 cwd 의 세션 행으로 옮겨 다니고 --resume 은 같은
// cc 의 새 프로세스라, ① 은 세션 행 id 가 아니라 이 열쇠로 맞춘다.
type SessionKey struct {
	Machine string
	CC      string
}

// LadderCandidate 는 받는 곳이 적힌 세션 하나다(그 기계의 닫히지 않은 세션). Inbox 가 응답에 그대로 나간다.
type LadderCandidate struct {
	Inbox     model.SessionInbox
	Project   string
	Machine   string
	CC        string
	Harness   string
	Attended  *bool
	LaunchRel *string
}

// LadderInput 은 사다리 재료다.
//   - Project: 카드의 프로젝트 P. CardKeys: 카드에 직접 묶인 세션들의 열쇠(띄운 · 만든 · 지금 선점, 세션 행의 상태 무관).
//   - BranchesKnown: 갈래 재료를 읽었는가. 거짓이면 Attach · ScopeP · Root · ScopeR 를 안 본다.
//   - Attach: 카드의 갈래(AttachOf - 사라지거나 가려진 고정은 현재 paths 로 다시 분류된 결과다). ScopeP: P 의 판정 색인.
//   - Root: P 가 속한 워크스페이스의 루트(비거나 P 자신이면 ④ 없음). ScopeR: 루트의 판정 색인.
type LadderInput struct {
	Project       string
	CardKeys      []SessionKey
	BranchesKnown bool
	Attach        SubprojectAttach
	ScopeP        SubprojectScope
	Root          string
	ScopeR        SubprojectScope
	Candidates    []LadderCandidate
}

// Rung 은 사다리 한 칸이다. Subproject 는 ② 일 때만 그 서브 프로젝트 이름이다. Sessions 는 세션 id 순이고 비지 않는다.
type Rung struct {
	Rung       int                  `json:"rung"`
	Name       string               `json:"name"`
	Subproject string               `json:"subproject,omitempty"`
	Sessions   []model.SessionInbox `json:"sessions"`
}

// DoorbellLadder 는 받는 세션 사다리다. 순수 함수다. 후보가 선 칸만 번호 순으로 낸다(빈 결과는 빈 배열 - 「후보 없음」을 확정한 것).
func DoorbellLadder(in LadderInput) []Rung {
	cands := make([]LadderCandidate, 0, len(in.Candidates))
	for _, c := range in.Candidates {
		v := CoordinatorWhy(CoordinatorInput{Source: CoordRegistered, Harness: c.Harness, Attended: c.Attended, HasSocket: c.Inbox.Socket != ""})
		if v.OK() {
			cands = append(cands, c)
		}
	}
	slices.SortFunc(cands, func(a, b LadderCandidate) int { return strings.Compare(a.Inbox.SessionID, b.Inbox.SessionID) })

	keys := map[SessionKey]bool{}
	for _, k := range in.CardKeys {
		if k.Machine != "" && k.CC != "" { // cc 가 빈 세션(CLI)은 Claude Code 세션 열쇠가 아니다
			keys[k] = true
		}
	}
	sub := ""
	if in.BranchesKnown && in.Attach.Branch != nil && in.Attach.Branch.Kind == BranchSubproject {
		sub = in.Attach.Branch.Name
	}
	member := in.BranchesKnown && in.Root != "" && in.Root != in.Project

	// at 은 후보 c 가 칸 r 에 드는가다(중복 제거 전).
	at := func(r int, c LadderCandidate) bool {
		switch r {
		case RungCard:
			return keys[SessionKey{Machine: c.Machine, CC: c.CC}]
		case RungSubproject:
			if sub == "" || c.Project != in.Project {
				return false
			}
			name, known := LaunchBranch(c.LaunchRel, in.ScopeP)
			return known && name == sub
		case RungProject:
			if !in.BranchesKnown || c.Project != in.Project {
				return false
			}
			name, known := LaunchBranch(c.LaunchRel, in.ScopeP)
			return known && name == ""
		case RungWorkspaceRoot:
			if !member || c.Project != in.Root {
				return false
			}
			name, known := LaunchBranch(c.LaunchRel, in.ScopeR)
			return known && name == ""
		case RungProjectAll:
			return c.Project == in.Project
		}
		return false
	}

	out := []Rung{}
	placed := map[string]bool{}
	for r := RungCard; r <= RungProjectAll; r++ {
		rung := Rung{Rung: r, Name: RungNames[r], Sessions: []model.SessionInbox{}}
		if r == RungSubproject {
			rung.Subproject = sub
		}
		for _, c := range cands {
			if placed[c.Inbox.SessionID] || !at(r, c) {
				continue
			}
			placed[c.Inbox.SessionID] = true
			rung.Sessions = append(rung.Sessions, c.Inbox)
		}
		if len(rung.Sessions) > 0 {
			out = append(out, rung)
		}
	}
	return out
}
