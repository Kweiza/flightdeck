package board

import (
	"slices"
	"strings"
	"time"
)

// 서버 보드의 진행 현황(스펙 「서버 보드」 화면 4): 사람 → 세션 → 그 세션이 선점한 카드 · 그 세션이 띄운 작업자 카드(dispatched_by) 묶음.
// 묶는 규칙은 순수 함수 ProgressTree 하나다 - 서버가 정해 싣고 화면은 그대로 그린다(화면이 묶음을 새로 짓지 않게).
//
// ★ 작업자 세션 접기: 선점이 **전부** 남(목록에 있는 다른 세션)이 띄운 카드인 세션은 맨 위 줄로 그리지 않고, 그 카드를 띄운 세션의 작업자
//   줄 안에 그린다 - 조정 세션 밑에 그 작업자들이 모인다(같은 세션을 두 번 그리지 않는다). 하나라도 자기 몫(띄운 사람 없음 · 자기가 띄움 ·
//   목록 밖 세션이 띄움)이 있으면 맨 위 줄로 그리고, 남이 띄운 카드는 그 띄운 세션의 작업자 줄에도 나온다(카드가 있는 자리 둘 다).
// ★ 순서는 명시한다(맵 순회에 맡기지 않는다): 사람은 로그인 순, 계정을 모르는 세션 묶음이 맨 뒤 · 세션은 마지막 신호 최신 순(신호 없음이
//   뒤), 같으면 id · 선점 카드는 선점 시각 순, 같으면 id · 작업자 카드는 id 순.

// ProgressDerive 는 창 안 세션의 git 파생 축이다. Branch · Ahead 가 nil 이면 그 축을 못 읽었다(빈 브랜치 이름과 가른다).
type ProgressDerive struct {
	Branch       *string `json:"branch"`
	Ahead        *int    `json:"ahead"`
	Paths        int     `json:"paths"`
	HasFootprint bool    `json:"has_footprint"`
	Observing    bool    `json:"observing"` // 첫 읽기 중 - 비어 있는 것은 「없음」이 아니라 「아직 모름」
	Error        string  `json:"error,omitempty"`
}

// ProgressNote 는 세션의 최근 판단 한 줄이다.
type ProgressNote struct {
	ID    string    `json:"id"`
	Kind  string    `json:"kind"`
	Title string    `json:"title"`
	At    time.Time `json:"at"`
}

// ProgressSessionFacts 는 진행 현황의 세션 한 줄이다. Found 가 거짓이면 세션 행이 없다(지워진 세션을 가리키는 선점 · dispatched_by).
// Window 가 참이면 창 안 세션이라 Derive 를 읽었다 - 거짓이면 창 밖 선점 · 띄운 세션이고 Derive 는 nil 이다(안 읽음).
type ProgressSessionFacts struct {
	ID          string     `json:"id"`
	Found       bool       `json:"found"`
	Label       string     `json:"label"`
	State       string     `json:"state"`
	BlockedWhy  string     `json:"blocked_why,omitempty"`
	AccountID   string     `json:"account_id"`
	MachineName string     `json:"machine_name"`
	Hostname    string     `json:"hostname"`
	LastSignal  *time.Time `json:"last_signal"`
	// Signals 는 신호 종류(prompt · tool · mcp · commit · push)마다의 마지막 시각이다(온 적 없는 종류는 키가 없다). 화면은 접지 않고
	// 나란히 그리고 활동(prompt · tool · commit)을 따로 말한다 - 하나로 접으면 읽기 전용 MCP 호출만 한 세션이 일하는 것처럼 보인다(설계 §4).
	// LastSignal 은 그 가운데 가장 늦은 것이고 정렬에만 쓴다.
	Signals map[string]time.Time `json:"signals"`
	Window  bool                 `json:"in_span"`
	Derive  *ProgressDerive      `json:"derive"`
	Note    *ProgressNote        `json:"note"`
}

// ProgressCardFacts 는 열린 · 선점 카드 하나다. Holder 는 살아 있는 선점의 세션(없으면 빈 글), DispatchedBy 는 그 카드를 띄운 세션이다.
type ProgressCardFacts struct {
	ID           string
	Title        string
	Column       string
	DispatchedBy string
	Holder       string
	ClaimedAt    *time.Time
}

// ProgressCard 는 그리는 카드 줄이다.
type ProgressCard struct {
	ID     string     `json:"id"`
	Title  string     `json:"title"`
	Column string     `json:"column"`
	Since  *time.Time `json:"since"` // 선점 시각(선점이 없으면 null)
}

// ProgressWorker 는 띄운 작업자 카드 한 줄이다. Worker 는 그 카드를 지금 쥔 세션이다(null 이면 작업자가 아직 안 잡았거나 놓았다).
type ProgressWorker struct {
	Card   ProgressCard          `json:"card"`
	Worker *ProgressSessionFacts `json:"worker"`
}

// ProgressSession 은 세션 한 줄과 그 밑의 카드들이다.
type ProgressSession struct {
	ProgressSessionFacts
	Claimed []ProgressCard   `json:"claimed"`
	Workers []ProgressWorker `json:"workers"`
}

// ProgressPerson 은 사람 하나의 세션 묶음이다. Account 가 nil 이면 계정을 모르는 세션들이다(계정에 안 묶인 기기 · 지워진 세션 · 계정 행 없음).
type ProgressPerson struct {
	Account  *Person           `json:"account"`
	Sessions []ProgressSession `json:"sessions"`
}

// ProgressTree 는 세션 · 카드를 사람 → 세션 → 카드로 묶는다. 순수 함수다. sessions 에 없는 세션 id 를 가리키는 카드는 그 세션 줄이 없어
// 띄운 쪽 · 쥔 쪽 어디에도 안 붙는다 - 부르는 쪽이 선점 세션 · 띄운 세션을 sessions 에 모두 넣는다(서비스가 그렇게 짓는다).
func ProgressTree(sessions []ProgressSessionFacts, cards []ProgressCardFacts, accounts map[string]Person) []ProgressPerson {
	byID := make(map[string]ProgressSessionFacts, len(sessions))
	for _, s := range sessions {
		byID[s.ID] = s
	}
	claimed := map[string][]ProgressCardFacts{}    // 세션 -> 쥔 카드
	dispatched := map[string][]ProgressCardFacts{} // 세션 -> 띄운 카드
	for _, c := range cards {
		if c.Holder != "" {
			claimed[c.Holder] = append(claimed[c.Holder], c)
		}
		if c.DispatchedBy != "" {
			dispatched[c.DispatchedBy] = append(dispatched[c.DispatchedBy], c)
		}
	}
	// foreign 은 카드 c 가 쥔 세션 h 의 몫이 아니라 목록에 있는 다른 세션이 띄운 것인가다.
	foreign := func(c ProgressCardFacts, h string) bool {
		_, ok := byID[c.DispatchedBy]
		return c.DispatchedBy != "" && c.DispatchedBy != h && ok
	}
	folded := func(id string) bool {
		mine := claimed[id]
		if len(mine) == 0 {
			return false
		}
		for _, c := range mine {
			if !foreign(c, id) {
				return false
			}
		}
		return true
	}

	groups := map[string]*ProgressPerson{}
	for _, s := range sessions {
		if folded(s.ID) {
			continue
		}
		key, acct := "", PersonOf(accounts, s.AccountID)
		if acct != nil {
			key = acct.ID
		}
		g := groups[key]
		if g == nil {
			g = &ProgressPerson{Account: acct, Sessions: []ProgressSession{}}
			groups[key] = g
		}
		row := ProgressSession{ProgressSessionFacts: s, Claimed: []ProgressCard{}, Workers: []ProgressWorker{}}
		for _, c := range claimed[s.ID] {
			if !foreign(c, s.ID) {
				row.Claimed = append(row.Claimed, progressCard(c))
			}
		}
		for _, c := range dispatched[s.ID] {
			if c.Holder == s.ID { // 띄운 세션이 스스로 쥐었다 - 자기 선점 줄에 이미 있다
				continue
			}
			w := ProgressWorker{Card: progressCard(c)}
			if h, ok := byID[c.Holder]; ok {
				w.Worker = &h
			}
			row.Workers = append(row.Workers, w)
		}
		slices.SortStableFunc(row.Claimed, func(a, b ProgressCard) int {
			if c := compareTimes(a.Since, b.Since, false); c != 0 {
				return c
			}
			return strings.Compare(a.ID, b.ID)
		})
		slices.SortStableFunc(row.Workers, func(a, b ProgressWorker) int { return strings.Compare(a.Card.ID, b.Card.ID) })
		g.Sessions = append(g.Sessions, row)
	}

	out := make([]ProgressPerson, 0, len(groups))
	for _, g := range groups {
		slices.SortStableFunc(g.Sessions, func(a, b ProgressSession) int {
			if c := compareTimes(a.LastSignal, b.LastSignal, true); c != 0 {
				return c
			}
			return strings.Compare(a.ID, b.ID)
		})
		out = append(out, *g)
	}
	slices.SortStableFunc(out, func(a, b ProgressPerson) int {
		switch {
		case a.Account == nil && b.Account == nil:
			return 0
		case a.Account == nil:
			return 1
		case b.Account == nil:
			return -1
		}
		if c := strings.Compare(a.Account.Login, b.Account.Login); c != 0 {
			return c
		}
		return strings.Compare(a.Account.ID, b.Account.ID)
	})
	return out
}

func progressCard(c ProgressCardFacts) ProgressCard {
	return ProgressCard{ID: c.ID, Title: c.Title, Column: c.Column, Since: c.ClaimedAt}
}

// compareTimes 는 nil 을 늘 뒤로 보내는 시각 비교다. newest 면 최신이 앞이다.
func compareTimes(a, b *time.Time, newest bool) int {
	switch {
	case a == nil && b == nil:
		return 0
	case a == nil:
		return 1
	case b == nil:
		return -1
	}
	c := a.Compare(*b)
	if newest {
		c = -c
	}
	return c
}
