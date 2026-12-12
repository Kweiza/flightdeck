package judge

import (
	"slices"
	"strings"
)

// 받는 세션 사다리 - 알림 하나를 받는 계정마다 **어느 조정 세션부터** 울릴지다(board/README 「세션에 알림」).
// 순수 함수 하나(DoorbellLadder)이고, 재료는 service 의 계정 사다리 읽기(accountLadders)가 읽기 스냅숏 하나에서 받는 계정마다 모은다 - 원장
// 초인종의 계획기와 보드의 「알림이 갈 칸」 · 조정 세션 줄이 그 한 함수를 지난다.
//
// 칸은 위에서부터 ① 카드(그 카드를 띄웠거나 만들었거나 지금 쥔 세션 - 카드 세션마다 그 원장 세션 id 의 후보가 살아 있으면 그것만,
// 없을 때만 같은 기계 · cc 의 후보) ② 카드 서브
// 프로젝트(그 범위 안에서 띄운 세션) ③ 프로젝트(어느 서브 프로젝트 범위에도 안 드는 자리에서 띄운 세션) ④ 워크스페이스 루트(카드
// 프로젝트가 명부 멤버면 루트 프로젝트의 ③ 몫) ⑤ 프로젝트 전체(그 프로젝트의 조정 세션 전부 - 예전 규칙)다.
//
// ★ 후보는 조정 세션만이다(CoordinatorWhy, 기존 등록 - fd agent 가 맡긴 관측). codex · attended=false 로 관측된 세션은 어느 칸에도 안 선다.
// ★ 띄운 자리를 모르는 세션(launch_rel NULL - 옛 플러그인 · 관측 실패)은 위치의 증거가 없다: ②③④ 에 안 서고, 직접 관계가 입증된
// ① 과 예전 규칙 ⑤ 에만 선다(LaunchBranch 의 known). NULL 을 ③ 으로 올리면 위치를 아는 후보보다 미상 후보가 먼저 울린다.
// ★ 갈래 재료(정의 · 명부)를 못 읽었으면(BranchesKnown 거짓) ②③④ 를 판정하지 않는다 - 재료 없이도 서는 ① 과 ⑤ 만 낸다. 「서브
// 프로젝트 조정 세션 없음」을 지어내지 않는다.
// ★ 한 세션은 처음 든 칸에만 선다(세션 id 로 중복 제거). 그 뒤 빈 칸은 빠진다. 「⑤ 는 위 칸의 합집합 이상」은 중복 제거 **전**의
// 성질이다. 칸 안 순서는 세션 id 오름차순, 칸은 번호 순이다 - 입력 순서 · map 순회에 기대지 않는다.
//
// ★ 물은 세션 제한(Asked.Only)이면 위 다섯 칸을 걷지 않는다: 카드가 열린 물은 차례(AskedTurnOpen)이고 그 차례의 진입 기록이 물은 세션을
// 정했으면(세션 또는 「없음」), 사다리는 그 대화 한 칸(① 번호 · 이름 그대로)이거나 빈 사다리(「받을 세션 없음」)다. 답(고르기 · 했어 · 그
// 차례의 댓글)은 물은 대화로만 간다 - 만든 세션 · 띄운 세션 · ②~⑤ 로 떨어지지 않는다. 물은 세션이 「없음」인 차례(세션 없는 쓰기 · 조정
// 세션을 못 정한 쓰기가 연 차례)는 늘 빈 사다리다. 칸 번호를 새로 만들지 않는 까닭: 칸 번호 · 이름(응답의 rung · name)은 시도 원장과
// 화면이 읽는 닫힌 목록이다(걷은 옛 보드도 목록 밖 번호를 망가진 route 로 읽고 한 곳에도 안 보냈다).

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
// ★ ① 은 세션마다 **직접 키(ID) 먼저**다. 그 id 의 후보가 유효(닫히지 않음 · 조정 판정 통과 · 살아 있는 관측)하면 그것만 ① 이고, 없을
// 때만 보조 키(Machine, CC)로 옮겨 간 후보를 찾는다 - 받는 곳은 프롬프트를 친 cwd 의 세션 행으로 옮겨 다니고 --resume 은 같은 cc 의
// 새 프로세스다. 직접 키가 살아 있는데 보조 키로 넓히면 같은 기계의 다른 프로젝트에서 같은 cc 로 다시 연 세션까지 카드 알림을 받는다.
type CardSession struct {
	ID      string
	Machine string
	CC      string
}

// RungSession 은 사다리 칸에 선 세션 하나다: 원장 세션 id 와 그 세션의 지금 cc. 소켓 · 권한 모드는 싣지 않는다 - 받는 곳(소켓)은 그 기기의
// 로컬 등록에만 있고 원장에 오지 않는다(fd agent 가 그 기기에서 잇는다).
type RungSession struct {
	SessionID   string `json:"session_id"`
	CCSessionID string `json:"cc_session_id"`
}

// LadderCandidate 는 받는 세션 후보 하나다: 받는 계정의 기기가 fd agent 로 「살아 있음」을 맡긴 닫히지 않은 세션(store.DeviceCandidatesIn).
// 닿음은 그 관측이 말한다. Attended · LaunchRel 은 그 관측의 값이다(nil 이면 모른다).
type LadderCandidate struct {
	Session   RungSession
	Project   string
	Machine   string
	CC        string
	Harness   string
	Attended  *bool
	LaunchRel *string
}

// LadderInput 은 사다리 재료다.
//   - Project: 카드의 프로젝트 P. CardSessions: 카드에 직접 묶인 세션들(띄운 · 만든 · 지금 선점, 세션 행의 상태 무관).
//   - BranchesKnown: 갈래 재료를 읽었는가. 거짓이면 Attach · ScopeP · Root · ScopeR 를 안 본다.
//   - Attach: 카드의 갈래(AttachOf - 사라지거나 가려진 고정은 현재 paths 로 다시 분류된 결과다). ScopeP: P 의 판정 색인.
//   - Root: P 가 속한 워크스페이스의 루트(비거나 P 자신이면 ④ 없음). ScopeR: 루트의 판정 색인.
//   - Asked: 열린 물은 차례의 제한(AskedLimit). 제한이면 위 칸을 걷지 않는다.
type LadderInput struct {
	Project       string
	CardSessions  []CardSession
	Asked         AskedLimit
	BranchesKnown bool
	Attach        SubprojectAttach
	ScopeP        SubprojectScope
	Root          string
	ScopeR        SubprojectScope
	Candidates    []LadderCandidate
}

// Rung 은 사다리 한 칸이다. Subproject 는 ② 일 때만 그 서브 프로젝트 이름이다. Sessions 는 세션 id 순이고 비지 않는다.
type Rung struct {
	Rung       int           `json:"rung"`
	Name       string        `json:"name"`
	Subproject string        `json:"subproject,omitempty"`
	Sessions   []RungSession `json:"sessions"`
}

// DoorbellLadder 는 받는 세션 사다리다. 순수 함수다. 후보가 선 칸만 번호 순으로 낸다(빈 결과는 빈 배열 - 「후보 없음」을 확정한 것).
func DoorbellLadder(in LadderInput) []Rung {
	cands := make([]LadderCandidate, 0, len(in.Candidates))
	for _, c := range in.Candidates {
		v := CoordinatorWhy(CoordinatorInput{Source: CoordRegistered, Harness: c.Harness, Attended: c.Attended, HasSocket: true})
		if v.OK() {
			cands = append(cands, c)
		}
	}
	slices.SortFunc(cands, func(a, b LadderCandidate) int { return strings.Compare(a.Session.SessionID, b.Session.SessionID) })

	if in.Asked.Only {
		if in.Asked.Asker == nil {
			return []Rung{}
		}
		return askerLadder(*in.Asked.Asker, cands)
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
			return card[c.Session.SessionID]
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
		rung := Rung{Rung: r, Name: RungNames[r], Sessions: []RungSession{}}
		if r == RungSubproject {
			rung.Subproject = sub
		}
		for _, c := range cands {
			if placed[c.Session.SessionID] || !at(r, c) {
				continue
			}
			placed[c.Session.SessionID] = true
			rung.Sessions = append(rung.Sessions, c.Session)
		}
		if len(rung.Sessions) > 0 {
			out = append(out, rung)
		}
	}
	return out
}

// conversation 은 후보의 대화 열쇠(기계, cc)다.
func (c LadderCandidate) conversation() CardSession { return CardSession{Machine: c.Machine, CC: c.CC} }

// askerLadder 는 물은 세션 a 가 있는 차례의 사다리다(cands 는 조정 판정을 통과해 세션 id 순으로 놓인 후보): 같은 대화(기계 · cc 가 a 와
// 같은 후보)만 남기고 그 안에서 ① 의 규칙(cardRung - 직접 키 먼저, 없으면 보조 키)을 쓴다. 같은 cc 의 --resume(다른 워크트리 · 다른
// 원장 행)은 보조 키로 서고, 같은 원장 행이라도 cc 가 바뀌었으면(/clear 뒤 rekey) 다른 대화라 서지 않는다. 남는 후보가 없으면 빈 사다리다.
func askerLadder(a CardSession, cands []LadderCandidate) []Rung {
	same := make([]LadderCandidate, 0, 1)
	for _, c := range cands {
		if a.SameLedgerConversation(c.conversation()) {
			same = append(same, c)
		}
	}
	pick := cardRung([]CardSession{a}, same)
	rung := Rung{Rung: RungCard, Name: RungNames[RungCard], Sessions: []RungSession{}}
	for _, c := range same {
		if pick[c.Session.SessionID] {
			rung.Sessions = append(rung.Sessions, c.Session)
		}
	}
	if len(rung.Sessions) == 0 {
		return []Rung{}
	}
	return []Rung{rung}
}

// AskedLimit 은 카드 하나의 물은 세션 제한이다(원장 계획과 보드의 사다리 화면이 같은 값을 읽는다).
//   - Only 거짓: 제한 없음 - 위 다섯 칸 그대로다(차례 밖 카드 · 물은 세션 기록이 없는 옛 차례 · 진행 중 카드).
//   - Only 참 · Asker 있음: 그 대화(기계 · cc)의 한 칸이거나 빈 사다리다.
//   - Only 참 · Asker nil: 「물은 세션 없음」 - 늘 빈 사다리다(세션 없는 쓰기 · 조정 세션을 못 정한 쓰기가 연 차례).
type AskedLimit struct {
	Only  bool
	Asker *CardSession
}

// NotificationAsked 는 알림 하나의 계획이 쓸 물은 세션 제한이다. 순수 함수다. bound 는 그 알림이 난 순간의 차례 묶음(notification.turn -
// nil 은 묶음이 없는 이 판 앞의 알림, 0 은 열린 물은 차례 밖에서 난 알림, 양수는 그 차례의 처음 진입 기록 id), turn · card 는 카드의
// 지금 차례 묶음(열린 물은 차례가 아니거나 기록이 없으면 0)과 지금 제한이다.
//
//   - 묶음 없음: 지금 카드의 제한 그대로다.
//   - 0: 제한 없음(그 알림이 난 때 카드는 물은 차례 밖이었다 - 나중에 누가 물어도 그 알림의 받는 쪽이 바뀌지 않는다).
//   - 지금 차례와 같음: 지금 제한(그 차례의 물은 세션)이다.
//   - 다름(다시 물음 · 진행 중 · 사람 차례 밖 · 닫힘): stop - 그 알림의 초인종을 멈춘다. 낡은 답을 새 물은 세션이나 예전 사다리로 울리지 않는다.
func NotificationAsked(bound *int64, turn int64, card AskedLimit) (limit AskedLimit, stop bool) {
	switch {
	case bound == nil:
		return card, false
	case *bound == 0:
		return AskedLimit{}, false
	case *bound == turn:
		return card, false
	}
	return AskedLimit{}, true
}

// TurnSession 은 사람 차례에 들어가는 쓰기에 걸린 세션 하나의 판정 재료다: 원장 세션 id 와 물은 대화의 열쇠(기계 · cc), 그 대화(그 cc)의
// 마지막 띄움 관측(하네스 · attended - 그 cc 로 남은 띄움 기록 가운데 마지막 것, 없으면 Launched nil).
type TurnSession struct {
	CardSession
	Harness  string
	Launched *bool
}

// Ladder 는 물은 대화 사다리의 꼴이다(AskerSessionOf).
//   - LadderEntry: 새 차례 진입 기록(쓴 대화 → 앞 차례의 물은 대화 → 띄운 대화 → 만든 대화).
//   - LadderQueue: pick 대기열의 받을 대화(쓴 대화 → 띄운 대화) - 이미 대기열에 있는 답을 누가 집을 수 있는지는 진입 사다리의 새 칸으로
//     바뀌지 않는다.
type Ladder int

const (
	LadderEntry Ladder = iota + 1
	LadderQueue
)

// AskerMaterial 은 물은 대화 사다리의 재료다(칸마다 그 대화의 판정 재료, 없으면 nil).
//   - Writer: 사람 차례로 들인 쓰기의 세션(세션 없는 쓰기 · 원장에 없는 세션이면 nil).
//   - Previous: 같은 카드의 바로 앞 차례의 물은 대화(넘기기로 바뀐 값 포함). 앞 차례가 없거나 「없음」이거나, 그 차례 뒤 다른 대화가 카드를
//     다시 띄웠으면(PreviousStands 거짓) nil 이다 - 그 거름은 재료를 읽는 쪽이 PreviousStands 로 한다. 대기열 사다리는 안 쓴다.
//   - Dispatcher: 카드를 띄운 대화(LadderDispatcher - 그 열쇠의 cc 는 띄운 순간의 대화).
//   - Creator: 카드를 만든 세션(그 열쇠의 cc 는 만든 순간의 대화 - item.created_cc, 없으면 nil). 대기열 사다리는 안 쓴다.
//   - AuthMachine: 기기 토큰 쓰기의 인증된 기계(그 밖의 주체는 빈 글).
type AskerMaterial struct {
	Writer, Previous, Dispatcher, Creator *TurnSession
	AuthMachine                           string
}

// Dispatch 는 카드의 띄운 대화 한 쌍이다: 띄운 세션(원장 세션 id)과 띄운 순간의 cc. By 가 비면 띄운 대화가 없다. CC 가 빈 쌍은 띄운 순간의
// 대화를 모르는 옛 띄움(증분 035 앞)이다.
type Dispatch struct {
	By, CC string
}

// pinned 는 쌍이 고정 주소(세션과 띄운 순간의 cc 둘 다)인가다.
func (d Dispatch) pinned() bool { return d.By != "" && d.CC != "" }

// LadderDispatcher 는 사다리 ladder 의 띄운 대화 칸에 설 쌍이다. 순수 함수다. own 은 카드 자신의 띄운 쌍(item.dispatched_by · dispatched_cc),
// inherited 는 후속이 원래 카드에서 물려받은 쌍(item.inherited_by · inherited_cc - 증분 040)이다.
//   - 카드 자신의 띄운 쌍이 고정 주소면 그것이다.
//   - 아니면 진입 사다리는 물려받은 쌍을 쓴다(고정 주소일 때만 - Heritable 과 같은 순서). 대기열 사다리는 안 쓴다 - 물려받은 대화는 새 차례의 배달 주소일 뿐이고,
//     이미 대기열에 있는 답을 누가 집을 수 있는지(pick 대기열의 받을 대화)를 넓히지 않는다.
//   - 둘 다 아니면 카드 자신의 띄운 세션 그대로다(cc 가 빈 옛 띄움은 이 판 앞처럼 그 세션 행의 지금 cc 로 짓는다 - 그 카드를 띄운 것은 사실이다).
func LadderDispatcher(own, inherited Dispatch, ladder Ladder) Dispatch {
	switch {
	case own.pinned():
		return own
	case ladder == LadderEntry && inherited.pinned():
		return inherited
	}
	return own
}

// Heritable 은 후속 카드가 원래 카드에서 물려받을 띄운 쌍이다. 순수 함수다. 원래 카드 자신의 띄운 쌍, 없으면 원래 카드가 물려받은 쌍이다 -
// 띄우지 않고 집은 후속에서 또 후속을 만들어도 처음 띄운 대화가 사슬로 이어진다. 고정 주소(세션 · 띄운 순간의 cc)인 쌍만 넘긴다 - cc 가 빈
// 옛 띄움을 넘기면 그 세션 행의 **지금** cc 로 지어져 띄운 적 없는 대화가 받는다.
func Heritable(own, inherited Dispatch) Dispatch {
	switch {
	case own.pinned():
		return own
	case inherited.pinned():
		return inherited
	}
	return Dispatch{}
}

// PreviousStands 는 앞 차례의 물은 대화 칸이 이번 진입 사다리에 서나다. 순수 함수다. marked 는 앞 차례의 물은 대화를 정한 기록(진입 · 넘기기 ·
// 이동이 이어 남긴 기록)이 그때 실은 카드의 띄움 표지다(item.dispatched_mark - 띄우는 쓰기마다 새로 정한다, 빈 글은 띄운 적 없음. nil 이면 그
// 기록이 표지를 안 실었다 - 이 판 앞의 기록), now 는 지금 표지다.
//   - 표지를 알면: 그 사이 카드를 다시 띄우지 않았을 때만 선다. 누가(처음 띄운 대화 자신이든 다른 대화든) 카드를 실제로 다시 띄웠으면
//     띄운 대화가 받는다(앞 차례 대화가 아니다). 다시 띄우지 않았으면 쓴 대화가 조정 대화가 아닌 작업자의 정정도 넘겨받은 앞 차례 대화로
//     간다(띄운 대화로 되돌아가지 않는다). 띄운 세션 행이 지워져 띄운 세션 칸만 빈 것은 다시 띄움이 아니다(표지가 그대로다).
//   - 모르면: 이 판 앞 규칙 그대로 세션 없는 쓰기(보드 정정 · 재진입)에만 선다.
func PreviousStands(sessionWrite bool, marked *string, now string) bool {
	if marked == nil {
		return !sessionWrite
	}
	return *marked == now
}

// AskerOf 는 사람 차례에 들어가는 쓰기의 물은 세션이다(AskerSessionOf 가 고른 대화의 열쇠). 순수 함수다.
func AskerOf(m AskerMaterial, ladder Ladder) *CardSession {
	s := AskerSessionOf(m, ladder)
	if s == nil {
		return nil
	}
	out := s.CardSession
	return &out
}

// AskerSessionOf 는 사다리 ladder 의 칸 가운데 위에서 처음 조정 대화(AskerFit)인 칸의 재료 그 자체다(없으면 nil) - 띄움 관측까지 실어
// 받을 대상 판정(HandoffFit)의 재료로도 쓴다(pick 대기열). 순수 함수다.
//
//   - 진입(LadderEntry): 쓴 대화 → 같은 카드 앞 차례의 물은 대화 → 띄운 대화 → 만든 대화. 무인 작업자가 물은 것의 답은 그 작업자를
//     띄운 대화가, 보드 · 세션 없는 쓰기가 들인 차례의 답은 앞 차례에 물은 대화나 카드를 띄운 · 만든 대화가 받는다. 세션 없는 쓰기(Writer
//     nil)는 첫 칸만 건너뛴다. 앞 차례 칸이 서는지는 재료가 이미 걸렀다(PreviousStands).
//   - 대기열(LadderQueue): 쓴 대화 → 띄운 대화. 세션 없는 쓰기는 받을 대화가 없다(nil). 앞 차례 · 만든 대화 칸은 재료에 있어도 안 본다.
//   - 기기 토큰 쓰기의 쓴 세션이 인증된 기계의 것이 아니면 사다리 전체가 nil 이다 - 쓴 세션을 그 쓰기에 결박할 수 없다(아래 칸으로도
//     접지 않는다). 공용 토큰 · 무인증 · 서버 안 호출은 단일 소유자 신뢰 경로라 기계를 가르지 않는다.
//
// ★ 세션 없는 쓰기(nil - 첫 칸만 건너뜀)와 결박할 수 없는 쓰기(사다리 전체 nil)는 다른 값이다.
// ★ 조정 판정은 받는 계정 고르기와 같은 띄움 관측 하나(LaunchedCoordinator - 하네스 claude · attended 가 참으로 관측된 띄움)다. 받는 곳
// 소켓 분류의 호환 규칙(CoordinatorWhy 의 CoordRegistered - 미상을 통과시킨다)을 쓰면 받는 곳을 적지 않는 무인 작업자(attended 미상)가
// 제 자신을 물은 세션으로 남긴다. 대화 단위로 재는 까닭: 조정 세션의 하위 작업자(Agent)는 같은 cc 의 다른 워크트리 행으로 쓰고 그 행에는
// 띄움 관측이 없다 - 그 쓰기도 같은 조정 대화의 물음이다. 기계 · cc 가 빈 세션은 나중에 같은 대화를 찾을 열쇠가 없어 치지 않는다.
func AskerSessionOf(m AskerMaterial, ladder Ladder) *TurnSession {
	if askerUnbound(m) {
		return nil
	}
	var rungs []*TurnSession
	switch ladder {
	case LadderEntry:
		rungs = []*TurnSession{m.Writer, m.Previous, m.Dispatcher, m.Creator}
	case LadderQueue:
		if m.Writer == nil {
			return nil
		}
		rungs = []*TurnSession{m.Writer, m.Dispatcher}
	}
	for _, s := range rungs {
		if AskerFit(s) {
			return s
		}
	}
	return nil
}

// askerUnbound 는 기기 토큰 쓰기의 쓴 세션이 인증된 기계의 것이 아닌가다(사다리 전체 nil). 순수 함수다.
func askerUnbound(m AskerMaterial) bool {
	return m.Writer != nil && m.AuthMachine != "" && m.Writer.Machine != m.AuthMachine
}

// AskerSettled 는 지금까지 채운 칸만으로 사다리 ladder 의 답이 정해졌나다 - 참이면 아직 안 채운 아래 칸을 읽지 않아도 AskerSessionOf 의
// 값이 같다. 순수 함수다. 재료를 칸 순서(쓴 대화 → 앞 차례 → 띄운 대화 → 만든 대화)로 채우는 쪽(store 의 askerMaterial)이 칸마다 부른다 -
// 적격 작성자가 있는 흔한 쓰기가 전역 쓰기 잠금 안에서 앞 차례 기록 · 다른 대화의 관측을 읽지 않게 한다.
//   - 결박할 수 없는 쓰기: 정해졌다(nil).
//   - 대기열 사다리의 세션 없는 부름: 정해졌다(nil).
//   - 채운 칸 가운데 조정 대화가 있다: 정해졌다(위 칸이 이긴다 - 아래 칸은 답을 못 바꾼다).
func AskerSettled(m AskerMaterial, ladder Ladder) bool {
	return askerUnbound(m) || (ladder == LadderQueue && m.Writer == nil) || AskerSessionOf(m, ladder) != nil
}

// AskerFit 은 대화 하나가 물은 대화가 될 수 있나다: 원장 세션 id · 기계 · cc 가 다 있고, 그 대화의 띄움 관측이 조정 세션
// (LaunchedCoordinator)이다. 순수 함수다.
func AskerFit(s *TurnSession) bool {
	return s != nil && s.ID != "" && s.Machine != "" && s.CC != "" && LaunchedCoordinator(s.Harness, s.Launched)
}

// cardRung 은 ① 에 서는 후보 세션 id 다(cands 는 이미 조정 판정을 통과한 유효 후보). 카드 세션마다 따로 고른다: 직접 키(원장 세션 id)의
// 후보가 있으면 그것만, 없으면 보조 키(기계 · cc)가 같은 후보 전부. cc 가 빈 세션(CLI)은 보조 키가 없다.
func cardRung(sessions []CardSession, cands []LadderCandidate) map[string]bool {
	live := make(map[string]bool, len(cands))
	for _, c := range cands {
		live[c.Session.SessionID] = true
	}
	out := map[string]bool{}
	for _, cs := range sessions {
		if cs.ID != "" && live[cs.ID] {
			out[cs.ID] = true
			continue
		}
		for _, c := range cands {
			if cs.SameLedgerConversation(c.conversation()) {
				out[c.Session.SessionID] = true
			}
		}
	}
	return out
}
