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
// 칸은 위에서부터 ① 카드(그 카드를 띄웠거나 만들었거나 지금 쥔 세션 - 카드 세션마다 그 원장 세션 id 의 받는 곳이 살아 있으면 그것만,
// 없을 때만 같은 기계 · cc 의 받는 곳) ② 카드 서브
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
//
// ★ 물은 세션(Asker)이 있으면 위 다섯 칸을 걷지 않는다: 카드가 열린 사람 차례(AskedTurnOpen)이고 그 차례에 들어간 쓰기가 물은 세션을
// 남겼으면, 사다리는 그 세션 한 칸(① 번호 · 이름 그대로)이거나 빈 사다리(「받을 세션 없음」)다. 답(고르기 · 했어 · 그 차례의 댓글)은
// 물은 대화로만 간다 - 만든 세션 · 띄운 세션 · ②~⑤ 로 떨어지지 않는다. 칸 번호를 새로 만들지 않는 까닭: 옛 보드는 계약 밖 칸 번호 ·
// 이름을 망가진 route 로 읽고 한 곳에도 안 보낸다(board/README 「세션에 알림」).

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

// CardSession 은 카드에 직접 묶인 세션 하나다(띄운 · 만든 · 지금 선점): 원장 세션 id 와 그 행의 열쇠(기계 · cc).
//
// ★ ① 은 세션마다 **직접 키(ID) 먼저**다. 그 id 의 받는 곳이 유효(닫히지 않음 · 조정 판정 통과 · 소켓 있음)하면 그것만 ① 이고, 없을
// 때만 보조 키(Machine, CC)로 옮겨 간 받는 곳을 찾는다 - 받는 곳은 프롬프트를 친 cwd 의 세션 행으로 옮겨 다니고 --resume 은 같은 cc 의
// 새 프로세스다. 직접 키가 살아 있는데 보조 키로 넓히면 같은 기계의 다른 프로젝트에서 같은 cc 로 다시 연 세션까지 카드 알림을 받는다.
type CardSession struct {
	ID      string
	Machine string
	CC      string
}

// LadderCandidate 는 받는 곳이 적힌 세션 하나다(그 기계의 닫히지 않은 세션). Inbox 가 응답에 그대로 나간다.
//
// ★ Observed 는 소켓 없이 닿는 후보다 - 원장 초인종의 계획은 받는 곳 행이 아니라 기기 세션 관측(fd agent 가 맡긴 세션 목록)에서 후보를
// 짓는다. 소켓은 그 기기의 로컬 등록에만 있고(원장에 안 온다) 닿음은 관측이 말한다. 그때 Inbox 는 세션 id · cc 만 싣고 Attended ·
// LaunchRel 은 관측의 값이다. 칸 판정은 받는 곳 후보와 같은 한 벌이다.
type LadderCandidate struct {
	Inbox     model.SessionInbox
	Project   string
	Machine   string
	CC        string
	Harness   string
	Attended  *bool
	LaunchRel *string
	Observed  bool
}

// LadderInput 은 사다리 재료다.
//   - Project: 카드의 프로젝트 P. CardSessions: 카드에 직접 묶인 세션들(띄운 · 만든 · 지금 선점, 세션 행의 상태 무관).
//   - BranchesKnown: 갈래 재료를 읽었는가. 거짓이면 Attach · ScopeP · Root · ScopeR 를 안 본다.
//   - Attach: 카드의 갈래(AttachOf - 사라지거나 가려진 고정은 현재 paths 로 다시 분류된 결과다). ScopeP: P 의 판정 색인.
//   - Root: P 가 속한 워크스페이스의 루트(비거나 P 자신이면 ④ 없음). ScopeR: 루트의 판정 색인.
//   - Asker: 열린 사람 차례의 물은 세션(없으면 nil - 물은 세션 기록이 없는 옛 차례 · 차례 밖 카드). 있으면 위 칸을 걷지 않는다.
type LadderInput struct {
	Project       string
	CardSessions  []CardSession
	Asker         *CardSession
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
		v := CoordinatorWhy(CoordinatorInput{Source: CoordRegistered, Harness: c.Harness, Attended: c.Attended,
			HasSocket: c.Inbox.Socket != "" || c.Observed})
		if v.OK() {
			cands = append(cands, c)
		}
	}
	slices.SortFunc(cands, func(a, b LadderCandidate) int { return strings.Compare(a.Inbox.SessionID, b.Inbox.SessionID) })

	if in.Asker != nil {
		return askerLadder(*in.Asker, cands)
	}
	card := cardRung(in.CardSessions, cands)
	sub := ""
	if in.BranchesKnown && in.Attach.Branch != nil && in.Attach.Branch.Kind == BranchSubproject {
		sub = in.Attach.Branch.Name
	}
	member := in.BranchesKnown && in.Root != "" && in.Root != in.Project

	// at 은 후보 c 가 칸 r 에 드는가다(중복 제거 전).
	at := func(r int, c LadderCandidate) bool {
		switch r {
		case RungCard:
			return card[c.Inbox.SessionID]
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

// askerLadder 는 물은 세션 a 가 있는 차례의 사다리다(cands 는 조정 판정을 통과해 세션 id 순으로 놓인 후보): 같은 대화(기계 · cc 가 a 와
// 같은 후보)만 남기고 그 안에서 ① 의 규칙(cardRung - 직접 키 먼저, 없으면 보조 키)을 쓴다. 같은 cc 의 --resume(다른 워크트리 · 다른
// 원장 행)은 보조 키로 서고, 같은 원장 행이라도 cc 가 바뀌었으면(/clear 뒤 rekey) 다른 대화라 서지 않는다. 남는 후보가 없으면 빈 사다리다.
func askerLadder(a CardSession, cands []LadderCandidate) []Rung {
	same := make([]LadderCandidate, 0, 1)
	for _, c := range cands {
		if a.Machine != "" && a.CC != "" && c.Machine == a.Machine && c.CC == a.CC {
			same = append(same, c)
		}
	}
	pick := cardRung([]CardSession{a}, same)
	rung := Rung{Rung: RungCard, Name: RungNames[RungCard], Sessions: []model.SessionInbox{}}
	for _, c := range same {
		if pick[c.Inbox.SessionID] {
			rung.Sessions = append(rung.Sessions, c.Inbox)
		}
	}
	if len(rung.Sessions) == 0 {
		return []Rung{}
	}
	return []Rung{rung}
}

// TurnSession 은 사람 차례에 들어가는 쓰기에 걸린 세션 하나의 원장 재료다(열쇠 · 하네스 · attended - 세션 행의 값).
type TurnSession struct {
	CardSession
	Harness  string
	Attended *bool
}

// AskerOf 는 사람 차례에 들어가는 쓰기의 물은 세션이다. 순수 함수다. writer 는 쓴 세션(원장에 없거나 세션 없는 쓰기면 nil), dispatcher
// 는 쓴 뒤 카드를 띄운 세션(없으면 nil)이다.
//
//   - 쓴 세션이 조정 세션이면 그 세션이다.
//   - 쓴 세션이 조정 세션이 아니면(무인 작업자 · 다른 하네스 · cc 없는 CLI) 카드를 띄운 조정 세션으로 접는다 - 작업자가 물은 것의 답은
//     그 작업자를 띄운 대화가 받는다. 띄운 세션도 조정 세션이 아니거나 없으면 물은 세션이 없다.
//   - 세션 없는 쓰기(보드의 사람 동작 · 원장에 없는 세션)는 물은 세션이 없다 - 예전 사다리 그대로다.
//
// 조정 판정은 사다리 후보와 같은 CoordinatorWhy(기존 등록 행 - 미상 하네스 · attended 는 호환 예외로 통과)이고, 받는 소켓은 묻는 순간의
// 일이 아니라 답할 때(사다리)의 일이라 여기서는 있다고 친다. 기계 · cc 가 빈 세션은 나중에 같은 대화를 찾을 열쇠가 없어 조정 세션으로
// 치지 않는다.
func AskerOf(writer, dispatcher *TurnSession) *CardSession {
	if writer == nil {
		return nil
	}
	for _, s := range []*TurnSession{writer, dispatcher} {
		if s != nil && s.ID != "" && s.Machine != "" && s.CC != "" &&
			CoordinatorWhy(CoordinatorInput{Source: CoordRegistered, Harness: s.Harness, Attended: s.Attended, HasSocket: true}).OK() {
			out := s.CardSession
			return &out
		}
	}
	return nil
}

// cardRung 은 ① 에 서는 후보 세션 id 다(cands 는 이미 조정 판정을 통과한 유효 후보). 카드 세션마다 따로 고른다: 직접 키(원장 세션 id)의
// 후보가 있으면 그것만, 없으면 보조 키(기계 · cc)가 같은 후보 전부. cc 가 빈 세션(CLI)은 보조 키가 없다.
func cardRung(sessions []CardSession, cands []LadderCandidate) map[string]bool {
	live := make(map[string]bool, len(cands))
	for _, c := range cands {
		live[c.Inbox.SessionID] = true
	}
	out := map[string]bool{}
	for _, cs := range sessions {
		if cs.ID != "" && live[cs.ID] {
			out[cs.ID] = true
			continue
		}
		if cs.Machine == "" || cs.CC == "" {
			continue
		}
		for _, c := range cands {
			if c.Machine == cs.Machine && c.CC == cs.CC {
				out[c.Inbox.SessionID] = true
			}
		}
	}
	return out
}
