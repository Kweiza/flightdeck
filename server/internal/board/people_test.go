package board

import (
	"slices"
	"testing"
	"time"
)

var peopleAccounts = map[string]Person{
	"alice": {ID: "alice", Login: "alice", Name: "앨리스"},
	"bob":   {ID: "bob", Login: "bob", Name: "밥", Disabled: true},
}

// TestPeopleOf 는 사람 축 판정 표다: 원장 칸이 있으면 그 계정, 없거나 계정 행이 없으면 「미확인」(Unfilled 에 축 이름). 담당자는 비어도 되지만
// 사람 차례(todo)에는 있어야 하고, 작업 중 축은 진행 중 열에서만 있다.
func TestPeopleOf(t *testing.T) {
	sig := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	full := &WorkerFacts{Found: true, MachineName: "build-1", Hostname: "h", AccountID: "bob", Branch: "feat-x", LastSignal: &sig}
	cases := []struct {
		name       string
		f          PeopleFacts
		author     string
		assignee   string
		worker     bool
		machine    string
		unfilled   []string
		dispatched bool
	}{
		{name: "대기 · 담당 없음", f: PeopleFacts{CreatedBy: "alice", Column: ColumnWaiting}, author: "alice"},
		{name: "작성자 칸 없음(옛 행)", f: PeopleFacts{Column: ColumnWaiting}, unfilled: []string{AxisAuthor}},
		{name: "작성자 계정 행 없음", f: PeopleFacts{CreatedBy: "ghost", Column: ColumnWaiting}, unfilled: []string{AxisAuthor}},
		{name: "사람 차례인데 담당자 없음", f: PeopleFacts{CreatedBy: "alice", Column: ColumnHuman, HumanState: HumanTodo}, author: "alice",
			unfilled: []string{AxisAssignee}},
		{name: "돌아간 것은 담당자 없어도 됨", f: PeopleFacts{CreatedBy: "alice", Column: ColumnHuman, HumanState: HumanBack}, author: "alice"},
		{name: "담당자 계정 행 없음", f: PeopleFacts{CreatedBy: "alice", Assignee: "ghost", Column: ColumnWaiting}, author: "alice",
			unfilled: []string{AxisAssignee}},
		{name: "사람 차례 · 꺼진 담당자", f: PeopleFacts{CreatedBy: "alice", Assignee: "bob", Column: ColumnHuman, HumanState: HumanTodo},
			author: "alice", assignee: "bob"},
		{name: "진행 중 · 다 채움", f: PeopleFacts{CreatedBy: "alice", Column: ColumnRunning, Worker: full}, author: "alice", worker: true,
			machine: "build-1"},
		{name: "진행 중 · 이름 없는 옛 기기는 호스트 이름",
			f: PeopleFacts{CreatedBy: "alice", Column: ColumnRunning, Worker: &WorkerFacts{Found: true, Hostname: "h", AccountID: "bob",
				Branch: "b", LastSignal: &sig}}, author: "alice", worker: true, machine: "h"},
		{name: "진행 중 · 세션 모름", f: PeopleFacts{CreatedBy: "alice", Column: ColumnRunning}, author: "alice", worker: true,
			unfilled: []string{AxisWorkerAccount, AxisWorkerMachine, AxisWorkerBranch, AxisWorkerAge}},
		{name: "진행 중 · 세션 행 없음", f: PeopleFacts{CreatedBy: "alice", Column: ColumnRunning, Worker: &WorkerFacts{Found: false,
			AccountID: "bob", Branch: "b"}}, author: "alice", worker: true,
			unfilled: []string{AxisWorkerAccount, AxisWorkerMachine, AxisWorkerBranch, AxisWorkerAge}},
		{name: "진행 중 · 띄운 세션(브랜치 모름)", f: PeopleFacts{CreatedBy: "alice", Column: ColumnRunning, Worker: &WorkerFacts{Found: true,
			MachineName: "m", AccountID: "alice", LastSignal: &sig, Dispatched: true}}, author: "alice", worker: true, machine: "m",
			unfilled: []string{AxisWorkerBranch}, dispatched: true},
		{name: "끝남에는 작업 중 축이 없다", f: PeopleFacts{CreatedBy: "alice", Column: ColumnDone, Worker: full}, author: "alice"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			c.f.Accounts = peopleAccounts
			p := PeopleOf(c.f)
			if got := idOf(p.Author); got != c.author {
				t.Errorf("작성자 = %q, 기대 %q", got, c.author)
			}
			if got := idOf(p.Assignee); got != c.assignee {
				t.Errorf("담당자 = %q, 기대 %q", got, c.assignee)
			}
			if (p.Worker != nil) != c.worker {
				t.Fatalf("작업 중 축 = %v, 기대 있음 %v", p.Worker, c.worker)
			}
			if p.Worker != nil {
				if p.Worker.Machine != c.machine || p.Worker.Dispatched != c.dispatched {
					t.Errorf("작업 중 = %+v, 기대 기기 %q 띄움 %v", p.Worker, c.machine, c.dispatched)
				}
			}
			want := c.unfilled
			if want == nil {
				want = []string{}
			}
			if !slices.Equal(p.Unfilled, want) {
				t.Errorf("못 채움 = %v, 기대 %v", p.Unfilled, want)
			}
			for _, a := range p.Unfilled {
				if !slices.Contains(Axes, a) {
					t.Errorf("못 채움 축 %q 가 Axes 에 없다 - /metrics 가 그 줄을 못 낸다", a)
				}
			}
		})
	}
	// 꺼진 계정은 사람 칸에 그대로 실린다(이름을 지우지 않는다).
	p := PeopleOf(PeopleFacts{CreatedBy: "bob", Column: ColumnWaiting, Accounts: peopleAccounts})
	if p.Author == nil || !p.Author.Disabled || p.Author.Name != "밥" {
		t.Fatalf("꺼진 작성자 = %+v", p.Author)
	}
}

func idOf(p *Person) string {
	if p == nil {
		return ""
	}
	return p.ID
}

// TestMyTurn 은 내 차례 표다: 담당자가 나인 할 일(todo) · 내가 만든 돌아간 것(back). 계정 없는 주체는 사람으로 못 거르니 사람 차례 전부.
func TestMyTurn(t *testing.T) {
	cases := []struct {
		name   string
		f      PeopleFacts
		viewer string
		want   string
	}{
		{"내가 담당인 할 일", PeopleFacts{Assignee: "alice", CreatedBy: "bob", Column: ColumnHuman, HumanState: HumanTodo}, "alice", HumanTodo},
		{"남이 담당인 할 일", PeopleFacts{Assignee: "bob", CreatedBy: "alice", Column: ColumnHuman, HumanState: HumanTodo}, "alice", ""},
		{"내가 만든 돌아간 것", PeopleFacts{Assignee: "bob", CreatedBy: "alice", Column: ColumnHuman, HumanState: HumanBack}, "alice", HumanBack},
		{"남이 만든 돌아간 것", PeopleFacts{Assignee: "alice", CreatedBy: "bob", Column: ColumnHuman, HumanState: HumanBack}, "alice", ""},
		{"대기 카드는 차례가 아니다", PeopleFacts{Assignee: "alice", CreatedBy: "alice", Column: ColumnWaiting}, "alice", ""},
		{"끝난 카드는 차례가 아니다", PeopleFacts{Assignee: "alice", Column: ColumnDone, HumanState: HumanTodo}, "alice", ""},
		{"계정 없는 주체 · 할 일", PeopleFacts{Assignee: "bob", Column: ColumnHuman, HumanState: HumanTodo}, "", HumanTodo},
		{"계정 없는 주체 · 돌아간 것", PeopleFacts{CreatedBy: "bob", Column: ColumnHuman, HumanState: HumanBack}, "", HumanBack},
		{"계정 없는 주체 · 진행 중", PeopleFacts{Column: ColumnRunning}, "", ""},
		{"담당 칸이 빈 할 일을 빈 보는 사람과 맞대지 않는다", PeopleFacts{Column: ColumnHuman, HumanState: HumanTodo}, "alice", ""},
	}
	for _, c := range cases {
		if got := MyTurn(c.f, c.viewer); got != c.want {
			t.Errorf("%s: MyTurn = %q, 기대 %q", c.name, got, c.want)
		}
	}
}
