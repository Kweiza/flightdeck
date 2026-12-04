package board

import (
	"slices"
	"time"
)

// 카드의 사람 축(스펙 「카드 사람 축과 규약 재편」): 작성자 · 담당자 · 작업 중 사용자(계정 · 기기 · 브랜치 · 나이). 보드 화면(칸반 · 카드 상세)이
// 이 판정 하나로 그린다.
//
// ★ 행위자는 토큰에서 왔다 - 여기 들어오는 것은 쓰기 때의 인증 주체가 채운 원장 칸(item.created_by · item.assignee · 세션의 계정 - session.account_id, 비면 machine.account_id)과
//   서버의 관측(세션 카드의 git 브랜치 · 신호 시각)뿐이다. 못 채운 칸은 빈 채로 두고 Unfilled 에 축 이름을 단다 - 화면은 「미확인」이라 쓰고,
//   서비스는 그 가운데 채웠어야 하는 축(OwedUnfilled)을 /metrics 에 센다(V2). 0 이나 다른 사람 이름으로 접지 않는다.

// 사람 축 이름이다(People.Unfilled · /metrics 의 axis 라벨).
const (
	AxisAuthor        = "author"
	AxisAssignee      = "assignee"
	AxisWorkerAccount = "worker_account"
	AxisWorkerMachine = "worker_machine"
	AxisWorkerBranch  = "worker_branch"
	AxisWorkerAge     = "worker_age"
)

// Axes 는 사람 축 이름 전부다(화면 · 계측 순서).
var Axes = []string{AxisAuthor, AxisAssignee, AxisWorkerAccount, AxisWorkerMachine, AxisWorkerBranch, AxisWorkerAge}

// Person 은 사람 축 한 칸에 그릴 계정이다(email · 역할은 싣지 않는다).
type Person struct {
	ID       string `json:"id"`
	Login    string `json:"login"`
	Name     string `json:"name"`
	Disabled bool   `json:"disabled,omitempty"`
}

// Worker 는 진행 중 카드의 작업 중 사용자다. 빈 칸은 「미확인」이다(People.Unfilled 에 그 축 이름이 있다).
type Worker struct {
	Account *Person `json:"account"`
	Machine string  `json:"machine"`
	Branch  string  `json:"branch"`
	// SignalAt 은 그 세션의 마지막 신호 시각이다. 기기 관측(U-OBS)이 오기 전의 나이 대리라 화면은 「신호」라 부른다.
	SignalAt *time.Time `json:"signal_at"`
	// Dispatched 는 선점이 아니라 status:running 을 단 세션(item.dispatched_by - 작업자를 띄운 세션)에서 읽었다는 것이다.
	Dispatched bool `json:"dispatched,omitempty"`
}

// People 은 카드 하나의 사람 축이다. Author 가 nil 이면 미확인, Assignee 가 nil 이면 담당자가 없거나(Unfilled 에 assignee 가 없을 때)
// 미확인(있을 때)이다. Worker 는 진행 중 열에서만 있다.
type People struct {
	Author   *Person  `json:"author"`
	Assignee *Person  `json:"assignee"`
	Worker   *Worker  `json:"worker"`
	Unfilled []string `json:"unfilled"`
}

// WorkerFacts 는 작업 중 세션 하나의 원장 사실이다. Found 가 거짓이면 그 세션 행이 원장에 없다.
type WorkerFacts struct {
	Found       bool
	MachineName string // 기기 로그인 때 정한 이름(machine.name)
	Hostname    string // 세션 열기가 실은 관측(machine.hostname) - 이름이 없는 옛 기기의 자리
	AccountID   string
	Branch      string // 그 세션 워크트리의 git 브랜치(못 읽었으면 빈 글)
	LastSignal  *time.Time
	Dispatched  bool
}

// PeopleFacts 는 사람 축 판정의 입력 전부다. Worker 가 nil 이면 작업 중 세션을 모른다(선점도 띄운 세션도 없다).
type PeopleFacts struct {
	CreatedBy  string
	Assignee   string
	Column     string // Column(it, claimed) 또는 표지의 열
	HumanState string // HumanState(labels)
	Worker     *WorkerFacts
	Accounts   map[string]Person
}

// PeopleOf 는 카드 하나의 사람 축이다. 순수 함수다.
func PeopleOf(f PeopleFacts) People {
	p := People{Unfilled: []string{}}
	miss := func(axis string) { p.Unfilled = append(p.Unfilled, axis) }
	person := func(id string) *Person { return PersonOf(f.Accounts, id) }
	if p.Author = person(f.CreatedBy); p.Author == nil {
		miss(AxisAuthor)
	}
	// 담당자는 사람이 고르는 값이라 비어도 된다 - 다만 사람 차례(todo)는 언제나 담당자가 있어야 한다(V3). 있다고 적혔는데 그 계정 행이
	// 없는 것도 미확인이다.
	if p.Assignee = person(f.Assignee); p.Assignee == nil && (f.Assignee != "" || f.HumanState == HumanTodo) {
		miss(AxisAssignee)
	}
	if f.Column != ColumnRunning {
		return p
	}
	w := &Worker{}
	p.Worker = w
	facts := WorkerFacts{}
	if f.Worker != nil && f.Worker.Found {
		facts = *f.Worker
	}
	w.Dispatched = f.Worker != nil && f.Worker.Dispatched
	if w.Account = person(facts.AccountID); w.Account == nil {
		miss(AxisWorkerAccount)
	}
	if w.Machine = facts.MachineName; w.Machine == "" {
		w.Machine = facts.Hostname
	}
	if w.Machine == "" {
		miss(AxisWorkerMachine)
	}
	if w.Branch = facts.Branch; w.Branch == "" {
		miss(AxisWorkerBranch)
	}
	if w.SignalAt = facts.LastSignal; w.SignalAt == nil {
		miss(AxisWorkerAge)
	}
	return p
}

// OwedAxes 는 /metrics 의 「사람 축 못 채움」(스펙 V2 - 진행 중 카드의 작업 중 사용자 · 기기 · 브랜치 · 나이)이 세는 축이다(계측 순서).
var OwedAxes = []string{AxisWorkerAccount, AxisWorkerMachine, AxisWorkerBranch, AxisWorkerAge}

// OwedUnfilled 는 p.Unfilled(PeopleOf(f)) 가운데 원장 · 관측이 채웠어야 하는 축이다 - /metrics 의 「사람 축 못 채움」. 순수 함수다.
//
// 열린 진행 중 카드에 작업 중 세션의 참조(선점 · 띄운 세션 dispatched_by)가 있을 때의 작업 중 사용자 축(OwedAxes)만 센다. 설계상 비는
// 칸은 세지 않는다: 참조가 없는 진행 중 카드(사람이 옮긴 카드 - 채울 근거가 없다), 띄운 세션의 브랜치(작업자의 것이 아니라 싣지
// 않는다). 다른 열 · 닫힌 카드와 작성자 · 담당자(옛 행 · 사람이 고르는 값)도 이 계측의 축이 아니다 - 화면은 그대로 「미확인」을 그린다.
// 참조한 세션 행이 원장에 없으면(Found 거짓) 그 축들은 센다 - 참조가 있는데 못 채운 것이다.
func OwedUnfilled(f PeopleFacts, p People) []string {
	if f.Column != ColumnRunning || f.Worker == nil {
		return nil
	}
	var out []string
	for _, a := range p.Unfilled {
		if !slices.Contains(OwedAxes, a) || (a == AxisWorkerBranch && f.Worker.Dispatched) {
			continue
		}
		out = append(out, a)
	}
	return out
}

// PersonOf 는 계정 id 의 사람 칸이다. 빈 id · 원장에 없는 계정은 nil(미확인)이다. 순수 함수다.
func PersonOf(accounts map[string]Person, id string) *Person {
	if a, ok := accounts[id]; ok && id != "" {
		return &a
	}
	return nil
}

// MyTurn 은 이 카드가 보는 사람(viewer, 계정 id)의 「내 차례」인가다: HumanTodo(담당자가 나인 사람 차례) · HumanBack(내가 만든 카드가
// human-done · human-ask 로 조정자에게 돌아가 있다) · 빈 글. 닫힌 카드는 차례가 아니다. 순수 함수다.
//
// 계정 없는 주체(전환 단계의 공용 토큰 · 무인증 - viewer 가 빈 글)는 사람으로 거를 수 없으므로 사람 차례 열 전부를 그대로 낸다 - 화면이
// 「계정 없는 로그인이라 담당자로 거르지 않음」을 말한다. 다른 사람 이름으로 대신 거르지 않는다.
func MyTurn(f PeopleFacts, viewer string) string {
	if f.Column == ColumnDone {
		return ""
	}
	switch f.HumanState {
	case HumanTodo:
		if viewer == "" || f.Assignee == viewer {
			return HumanTodo
		}
	case HumanBack:
		if viewer == "" || f.CreatedBy == viewer {
			return HumanBack
		}
	}
	return ""
}
