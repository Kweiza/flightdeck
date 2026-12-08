package board

import (
	"slices"
	"strings"
	"time"

	"github.com/kweiza/flightdeck/internal/judge"
	"github.com/kweiza/flightdeck/internal/model"
)

// 열(column)의 키다. 화면이 이 키를 읽는다(사람 차례 열의 키는 옛 낱말 owner 그대로).
const (
	ColumnDone    = "done"    // 끝남: 닫힌 항목(done · dropped)
	ColumnRunning = "running" // 진행 중: 꼬리표 status:running, 또는 어느 세션이 선점 중
	ColumnHuman   = "owner"   // 사람 차례: 사람 셋 중 하나(옛 철자 status:owner* 도)
	ColumnWaiting = "waiting" // 대기: 그 밖의 열린 항목
)

// 사람 차례 열 안의 묶음이다(카드 JSON 의 owner_state).
const (
	HumanTodo = "todo" // status:human - 담당자가 할 일
	HumanBack = "back" // status:human-done · status:human-ask - 조정자에게 돌아간 것
)

// NoteMark 는 보드가 남기는 사람 노트의 제목 머리다. ChoicePrefix 는 고르기 노트 본문의 머리다(Chosen 이 다시 읽는다).
const (
	NoteMark     = "[fdboard]"
	ChoicePrefix = "소유자 선택: "
)

// summaryRunes 는 카드 요약 한 줄의 글자 상한이다.
const summaryRunes = 200

// artifactLedgerHead 로 시작하는 줄은 요약으로 안 쓴다(장부 머리 줄이 카드마다 같은 첫 줄이 된다).
const artifactLedgerHead = "(Artifact 장부"

// statusLabels 는 열을 가르는 꼬리표다(새 이름, 판정 · 화면 순서). 카드의 꼬리표 칩에서는 뺀다 - 열이 이미 말한다.
var statusLabels = append(slices.Clone(judge.HumanStatuses), judge.StatusRunning)

// canonSet 은 꼬리표를 새 이름으로 읽은 집합이다(두 철자를 judge.CanonStatus 한 자리에서 접는다).
func canonSet(labels []string) map[string]bool {
	set := make(map[string]bool, len(labels))
	for _, l := range labels {
		set[judge.CanonStatus(l)] = true
	}
	return set
}

// Column 은 카드의 열이다. 순수 함수다. 닫힘이 먼저, 그다음 진행 중(꼬리표나 선점 - 선점이 사람 차례를 이긴다), 사람 차례, 대기.
func Column(it model.Item, claimed bool) string {
	if it.State.Closed() {
		return ColumnDone
	}
	set := canonSet(it.Labels)
	if set[judge.StatusRunning] || claimed {
		return ColumnRunning
	}
	for _, h := range judge.HumanStatuses {
		if set[h] {
			return ColumnHuman
		}
	}
	return ColumnWaiting
}

// HumanState 는 사람 차례 열 안의 묶음이다: HumanBack(조정자에게 돌아간 것이 먼저) · HumanTodo · 빈 글. 순수 함수다. 두 철자를 다 읽는다.
func HumanState(labels []string) string {
	set := canonSet(labels)
	switch {
	case set[judge.StatusHumanDone] || set[judge.StatusHumanAsk]:
		return HumanBack
	case set[judge.StatusHuman]:
		return HumanTodo
	}
	return ""
}

// InHumanTurnState 는 열린 카드가 사람 차례 상태(할 일 · 돌아간 것 - HumanState)에 있는가다. 열과 무관하다 - 선점돼 진행 중 열에 있는 카드도
// 꼬리표가 차례를 정한다(MyTurn 과 같은 판정). 닫힌 카드는 아니다. 순수 함수다. 사람 차례 시각을 읽는 자리(store 의 읽을 카드 고르기 ·
// service 의 turn_at · back_at)가 이 하나로 같은 카드를 고른다.
func InHumanTurnState(column, humanState string) bool {
	return column != ColumnDone && humanState != ""
}

// Summary 는 본문의 요약 한 줄이다: 규약 줄이 차지한 줄 · 코드 덩이 안의 줄 · 장부 머리 줄이 아닌 첫 줄(앞뒤 공백을 걷고 200자까지). 순수 함수다.
func Summary(body string) string { return summaryOf(scanLines(body)) }

// summaryOf 는 Summary 를 본문 한 번의 줄 해석(scanLines) 위에서 잰다 - 규약 줄 · 결정 꼴 · 본문 나머지와 같은 줄 경계 · 코드 덩이 문맥이다.
// 규약 줄은 키 줄부터 값 줄까지 빠진다(빈 `그림:` 다음 줄의 경로도). 코드 덩이는 울타리 줄까지 통째로 예시 글이라 요약이 아니다.
func summaryOf(bl *bodyLines) string {
	for i := range bl.spans {
		if bl.owned[i] || bl.fenced[i] {
			continue
		}
		if line := strip(bl.text(i)); line != "" && !strings.HasPrefix(line, artifactLedgerHead) {
			return ClipRunes(line, summaryRunes)
		}
	}
	return ""
}

// JudgmentLineRunes 는 표 보기의 마지막 판단 한 줄의 룬 상한이다.
const JudgmentLineRunes = 120

// JudgmentLine 은 판단 하나의 한 줄이다: 제목의 첫 비지 않은 줄, 제목이 비었으면 본문의 첫 비지 않은 줄(앞뒤 공백 걷음), JudgmentLineRunes
// 에서 자른다. 순수 함수다(표 보기의 마지막 판단 칸 - 원장은 앞 몇백 글자만 읽어 넘긴다).
func JudgmentLine(title, body string) string {
	for _, src := range []string{title, body} {
		for _, line := range splitLines(src) {
			if line = strip(line); line != "" {
				return ClipRunes(line, JudgmentLineRunes)
			}
		}
	}
	return ""
}

// IsHumanNote 는 보드가 남긴 사람 노트인가다: 제목 머리가 NoteMark 이고 세션이 없다(보드는 세션 없이 쓴다). 순수 함수다.
// 세션이 NoteMark 제목을 흉내 내 쓴 노트는 사람 노트가 아니다 - 고른 보기 · 수신함이 믿는 기준이라서.
func IsHumanNote(j model.Judgment) bool {
	return strings.HasPrefix(j.Title, NoteMark) && j.SessionID == ""
}

// Chosen 은 사람이 보드에서 고른 보기다(LastChoiceNote - 가장 늦은 고르기 노트, 때가 같으면 id 가 큰 것). 조정자가 다시 묻는
// 중(status:human)이면 빈 글이다. 순수 함수다. 고르기 노트는 제목과 본문 둘 다로 가린다(HumanNoteAct) - 댓글은 본문이 흉내 내도 아니다.
func Chosen(judgments []model.Judgment, labels []string) string {
	if canonSet(labels)[judge.StatusHuman] {
		return ""
	}
	return choiceOf(LastChoiceNote(judgments))
}

// choiceOf 는 고르기 노트가 고른 보기다(노트가 없으면 빈 글).
func choiceOf(pick *model.Judgment) string {
	if pick == nil {
		return ""
	}
	return strip(strings.TrimPrefix(pick.Body, ChoicePrefix))
}

// Card 는 칸반 카드 하나다. 규약 줄 칸(Directives)이 카드 칸과 같은 높이로 펴진다.
type Card struct {
	ID           string          `json:"id"`
	Title        string          `json:"title"`
	Summary      string          `json:"summary"`
	Decision     *Decision       `json:"decision"`
	Labels       []string        `json:"labels"`        // 열을 가르는 꼬리표(두 철자)를 뺀 칩
	StatusLabels []string        `json:"status_labels"` // 열을 가르는 꼬리표, 새 이름으로
	HumanState   string          `json:"owner_state"`
	State        model.ItemState `json:"state"`
	CloseReason  string          `json:"close_reason"`
	Column       string          `json:"column"`
	Claimed      bool            `json:"claimed"`
	CreatedAt    time.Time       `json:"created_at"`
	ClosedAt     *time.Time      `json:"closed_at"`
	UpdatedAt    time.Time       `json:"updated_at"`
	Directives
}

// CardOf 는 항목 하나를 칸반 카드로 읽는다. 순수 함수다. 결정 꼴이면 요약은 질문 첫 줄이고, 커밋: 줄이 없으면 랜딩 sha 가 커밋이다.
func CardOf(it model.Item, claimed bool, b Bases) Card {
	return cardFrom(it, claimed, parse(it.Body, b))
}

// cardFrom 은 본문 해석(parse) 하나로 카드를 짓는다(CardOf · CardWithRest).
func cardFrom(it model.Item, claimed bool, p *parsed) Card {
	d := p.dirs
	if len(d.Commits) == 0 && it.LandedRef != "" {
		d.Commits = []Commit{commitOf(it.LandedRef, p.repo)}
	}
	c := Card{ID: it.ID, Title: it.Title, Decision: p.dec, Labels: []string{}, StatusLabels: []string{},
		HumanState: HumanState(it.Labels), State: it.State, CloseReason: it.CloseReason, Column: Column(it, claimed),
		Claimed: claimed, CreatedAt: it.CreatedAt, ClosedAt: it.ClosedAt, UpdatedAt: it.CreatedAt, Directives: d}
	if c.Title == "" {
		c.Title = it.ID
	}
	if c.Decision != nil {
		first := ""
		if lines := splitLines(c.Decision.Question); len(lines) > 0 {
			first = lines[0]
		}
		c.Summary = ClipRunes(first, summaryRunes)
	} else {
		c.Summary = summaryOf(p.lines)
	}
	set := canonSet(it.Labels)
	for _, l := range it.Labels {
		if !slices.Contains(statusLabels, judge.CanonStatus(l)) {
			c.Labels = append(c.Labels, l)
		}
	}
	for _, l := range statusLabels {
		if set[l] {
			c.StatusLabels = append(c.StatusLabels, l)
		}
	}
	if it.ClosedAt != nil {
		c.UpdatedAt = *it.ClosedAt
	}
	return c
}

// ChildrenClosed 는 부모 카드의 「닫을 차례」 칩 판정이다(자식이 다 닫히면 부모는 닫자고 제안만 한다 - 닫기는 조정 세션이 판단과 함께).
// 순수 함수다. 부모가 닫히지 않았고 자식이 있고(Total > 0) 다 닫혔으면(Open == 0) 참이다. 자식을 다 뗀 0/0 · 셈을 못 읽음(nil)은 거짓이다
// - 안 보임은 「다 닫힘」이 아니다. Python 보드의 children_closed 와 같은 규칙이다(짝 표 testdata/cards.json 의 children_closed).
func ChildrenClosed(state model.ItemState, c *model.ChildCount) bool {
	return !state.Closed() && c != nil && c.Total > 0 && c.Open == 0
}
