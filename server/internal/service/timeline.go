package service

import (
	"context"
	"errors"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/kweiza/flightdeck/internal/board"
	"github.com/kweiza/flightdeck/internal/model"
	"github.com/kweiza/flightdeck/internal/store"
)

// 타임라인 한 장(/ui/timeline.json - 스펙 「서버 보드」 4.14.3 의 2 · 4.14.4): 거른 카드의 기간 [start, end) 안 선점 구간(막대) · 판단 ·
// 사람 동작 · 랜딩(점).
//
// ★ 카드 집합은 칸반 · 표와 같은 함수(buildBoardQuery - 같은 Filter · 같은 열람 관문, 끝남은 KanbanDoneMax 장)다. 새 거르기 키가 없다.
// ★ 서버는 평평한 재료만 낸다(카드 · 막대 · 점 · 세션 · 사람). 줄 묶기(카드 · 세션 · 사람)는 화면의 순수 함수 하나(P.timelineRows)다 -
//   줄을 바꿔도 다시 읽지 않는다.
// ★ 안 보임 ≠ 없음: 원장 읽기 상한을 넘은 축은 실패 한 줄(Derived), 표시 상한으로 뺀 막대 · 점 수 · 읽은 장 밖 카드 수 · 거른 카드에 안
//   걸린 랜딩 수는 Omitted 에 따로 싣는다.

const (
	// TimelineSpanMin · TimelineSpanMax 는 기간 길이의 범위다(질의 span). 기본은 TimelineSpanDefault(스펙 - 7일).
	TimelineSpanMin     = time.Hour
	TimelineSpanMax     = 90 * 24 * time.Hour
	TimelineSpanDefault = 7 * 24 * time.Hour
	// TimelineShownMax 는 응답에 싣는 막대 · 점 각각의 상한이다(늦은 것부터 남긴다 - 앞쪽은 Omitted 로 센다).
	TimelineShownMax   = 2000
	timelineTitleRunes = 200
)

// 점의 종류다.
const (
	TimelinePointJudgment = "judgment"
	TimelinePointHuman    = "human"
	TimelinePointLanding  = "landing"
)

// ErrTimelineSpan 은 기간 길이(span)를 못 읽었다는 입력 오류다(API 의 400 bad_period).
var ErrTimelineSpan = errors.New("span 은 1h 이상 90d 이하의 <정수>h 나 <정수>d 다")

// ParseTimelineSpan 은 질의 span 을 읽는다: 비면 TimelineSpanDefault, `<정수>h` · `<정수>d` 이고 [TimelineSpanMin, TimelineSpanMax] 안이어야
// 한다(아니면 ErrTimelineSpan - 기본값으로 접지 않는다). 순수 함수다.
func ParseTimelineSpan(raw string) (time.Duration, error) {
	if raw == "" {
		return TimelineSpanDefault, nil
	}
	unit := time.Hour
	switch {
	case strings.HasSuffix(raw, "h"):
	case strings.HasSuffix(raw, "d"):
		unit = 24 * time.Hour
	default:
		return 0, ErrTimelineSpan
	}
	num := raw[:len(raw)-1]
	n, err := strconv.Atoi(num)
	if err != nil || num == "" || num[0] < '0' || num[0] > '9' || n > int(TimelineSpanMax/unit) {
		return 0, ErrTimelineSpan
	}
	d := time.Duration(n) * unit
	if d < TimelineSpanMin {
		return 0, ErrTimelineSpan
	}
	return d, nil
}

// timelineSpanText 는 기간 길이의 질의 꼴이다(ParseTimelineSpan 의 역 - 하루로 나눠지면 d, 아니면 h).
func timelineSpanText(d time.Duration) string {
	if d%(24*time.Hour) == 0 {
		return strconv.FormatInt(int64(d/(24*time.Hour)), 10) + "d"
	}
	return strconv.FormatInt(int64(d/time.Hour), 10) + "h"
}

// TimelineInput 은 타임라인 한 건이다. End 가 nil 이면 서버의 지금(실시간 - Live)이다. 기간은 [End - Span, End) 다.
type TimelineInput struct {
	Filter board.Filter
	Span   time.Duration
	End    *time.Time
}

// TimelineView 는 타임라인 한 장이다. Cards 는 거르기에 맞은 카드 전부(칸반 · 표와 같은 집합 - 기간 안에 아무 일이 없는 카드도 싣는다,
// 화면이 「조용한 카드 n장」을 센다), Spans · Points 는 그 카드의 것만이다.
type TimelineView struct {
	Project    string       `json:"project"`
	At         time.Time    `json:"at"`
	Start      time.Time    `json:"start"`
	End        time.Time    `json:"end"`
	Span       string       `json:"span"`
	Live       bool         `json:"live"`
	Viewer     KanbanViewer `json:"viewer"`
	Filter     board.Filter `json:"filter"`
	Unresolved []string     `json:"unresolved"`
	// Labels · Branches 는 거르기 칸의 보기다(질의 한 장과 같은 값 - 거르기 전 카드의 꼬리표 · 갈래 집계, 조정 세션 자리는 늘 null).
	Labels   []string          `json:"labels"`
	Branches *KanbanBranches   `json:"branches"`
	Cards    []TimelineCard    `json:"cards"`
	Spans    []TimelineSpan    `json:"spans"`
	Points   []TimelinePoint   `json:"points"`
	Sessions []TimelineSession `json:"sessions"`
	People   []board.Person    `json:"people"`
	Omitted  TimelineOmitted   `json:"omitted"`
	Derived
}

// TimelineCard 는 줄 이름에 쓰는 카드 칸이다(제목은 timelineTitleRunes 에서 자른다).
type TimelineCard struct {
	ID     string          `json:"id"`
	Title  string          `json:"title"`
	Column string          `json:"column"`
	State  model.ItemState `json:"state"`
}

// TimelineSpan 은 막대 하나다: 세션 Session 이 카드 Item 을 쥔 [Start, End). End 가 null 이면 아직 쥐었다. Start 는 기간 시작보다 앞일 수
// 있다(창 앞에서 쥔 구간 - 화면이 창 끝에서 자른다). EndKind 는 끝낸 이벤트 종류다(item.claim 이면 다른 세션이 넘겨받았다).
type TimelineSpan struct {
	Item    string     `json:"item"`
	Session string     `json:"session"`
	Start   time.Time  `json:"start"`
	End     *time.Time `json:"end"`
	EndKind string     `json:"end_kind"`
}

// TimelinePoint 는 점 하나다: 판단(judgment) · 사람 동작(human - 보드 사람 노트, Act 가 그 동작) · 랜딩(landing - 그 시각 그 세션이 쥔
// 거른 카드). Key 는 판단 id(누르면 카드 상세의 그 판단으로 간다)나 「landing:<이벤트 id>」다. Line 은 한 줄(토큰 가림 · 120 룬)이고 본문은
// 싣지 않는다 - 전문은 카드 상세가 낸다.
type TimelinePoint struct {
	Kind         string             `json:"kind"`
	Key          string             `json:"key"`
	At           time.Time          `json:"at"`
	Items        []string           `json:"items"`
	JudgmentKind model.JudgmentKind `json:"judgment_kind,omitempty"`
	Act          string             `json:"act,omitempty"`
	Line         string             `json:"line"`
	Session      string             `json:"session"`
	Author       string             `json:"author"`
	Via          string             `json:"via"`
}

// TimelineSession 은 막대 · 점이 가리킨 세션의 칸이다(Found 거짓 = 세션 행이 원장에 없다). Machine 은 기기 이름(없으면 호스트 이름),
// Account 는 그 세션의 계정 id(비면 계정에 안 묶인 세션 - 「계정 미확인」 줄)다.
type TimelineSession struct {
	ID      string `json:"id"`
	Found   bool   `json:"found"`
	Label   string `json:"label"`
	Machine string `json:"machine"`
	Account string `json:"account"`
}

// TimelineOmitted 는 응답에 안 실은 것의 수다: 표시 상한(TimelineShownMax)으로 뺀 앞쪽 막대 · 점, 구간이 있지만 읽은 장 밖인 카드(끝남
// KanbanDoneMax 장 밖 · 옮긴 카드), 그 시각 거른 카드를 쥐지 않은 세션의 랜딩.
type TimelineOmitted struct {
	Spans             int `json:"spans"`
	Points            int `json:"points"`
	OutsideRead       int `json:"outside_read"`
	LandingsUnmatched int `json:"landings_unmatched"`
}

// Timeline 은 프로젝트 하나의 타임라인을 낸다: 카드 집합(buildBoardQuery - 타임라인 모양) → 원장의 기간 읽기(store.Timeline) → 짜맞춤
// (timelineCompose - 순수).
func (s *Service) Timeline(ctx context.Context, in TimelineInput) (TimelineView, error) {
	q, err := s.buildBoardQuery(ctx, BoardQueryInput{Filter: in.Filter, Done: KanbanDoneMax}, shapeTimeline)
	if err != nil {
		return TimelineView{}, err
	}
	now := q.view.At
	end, live := now.UTC().Truncate(time.Microsecond), in.End == nil
	if !live {
		end = in.End.UTC()
	}
	start := end.Add(-in.Span)
	ids := make([]string, 0, len(q.view.Cards))
	for _, c := range q.view.Cards {
		ids = append(ids, c.ID)
	}
	read, err := s.st.Timeline(ctx, store.TimelineQuery{Project: q.view.Project, Items: ids, Start: start, End: end})
	if err != nil {
		return TimelineView{}, err
	}
	if read.SpansErr != nil {
		q.d.fail(store.AxisTimelineSpans, read.SpansErr)
	}
	if read.JudgmentsErr != nil {
		q.d.fail(store.AxisTimelineJudgments, read.JudgmentsErr)
	}
	readSet := make(map[string]bool, len(q.snap.Items)+len(q.snap.Closed))
	for _, it := range append(append([]model.Item(nil), q.snap.Items...), q.snap.Closed...) {
		readSet[it.ID] = true
	}
	view := timelineCompose(q.view.Cards, readSet, read, q.accounts)
	view.Project, view.At, view.Start, view.End, view.Span, view.Live = q.view.Project, now, start, end, timelineSpanText(in.Span), live
	view.Viewer, view.Filter, view.Unresolved, view.Labels, view.Branches = q.view.Viewer, q.view.Filter, q.view.Unresolved, q.view.Labels, q.view.Branches
	view.Derived = q.d.result(now)
	return view, nil
}

// timelineCompose 는 거른 카드 cards · 읽은 장(readSet - 거르기 전 카드 id) · 원장의 기간 읽기 · 계정으로 타임라인을 짜맞춘다. 순수 함수다.
//
// 막대는 거른 카드의 구간만 싣고, 거르기에 빠진 카드(읽은 장 안)는 조용히 빼며, 읽은 장 밖 카드의 구간은 카드 수로 센다. 랜딩은 그 시각 그
// 세션이 쥔 거른 카드에 건다(없으면 센다). 판단은 보드 사람 노트면 사람 동작(board.HumanNoteAct), 아니면 판단이다.
func timelineCompose(cards []KanbanCard, readSet map[string]bool, read store.TimelineRead, accounts map[string]board.Person) TimelineView {
	v := TimelineView{Cards: make([]TimelineCard, 0, len(cards)), Spans: []TimelineSpan{}, Points: []TimelinePoint{},
		Sessions: []TimelineSession{}, People: []board.Person{}, Unresolved: []string{}, Labels: []string{}}
	matched := make(map[string]bool, len(cards))
	for _, c := range cards {
		title, _ := cutRunes(c.Title, timelineTitleRunes)
		v.Cards = append(v.Cards, TimelineCard{ID: c.ID, Title: title, Column: c.Column, State: c.State})
		matched[c.ID] = true
	}
	var held []store.ClaimSpan
	outside := map[string]bool{}
	for _, sp := range read.Spans {
		switch {
		case matched[sp.Item]:
			held = append(held, sp)
		case !readSet[sp.Item]:
			outside[sp.Item] = true
		}
	}
	v.Omitted.OutsideRead = len(outside)
	for _, sp := range held {
		v.Spans = append(v.Spans, TimelineSpan{Item: sp.Item, Session: sp.SessionID, Start: sp.Start, End: sp.End, EndKind: sp.EndKind})
	}
	for _, l := range read.Landings {
		items := heldAt(held, l.SessionID, l.At)
		if len(items) == 0 {
			v.Omitted.LandingsUnmatched++
			continue
		}
		v.Points = append(v.Points, TimelinePoint{Kind: TimelinePointLanding, Key: "landing:" + strconv.FormatInt(l.EventID, 10), At: l.At,
			Items: items, Session: l.SessionID})
	}
	for _, j := range read.Judgments {
		p := TimelinePoint{Kind: TimelinePointJudgment, Key: j.ID, At: j.At, Items: j.Items, JudgmentKind: j.Kind, Session: j.SessionID,
			Author: j.Author, Via: j.Via,
			Line: kanbanJudgmentLine(store.BoardJudgmentLine{ID: j.ID, Kind: j.Kind, At: j.At, Title: j.Title, Body: j.Body}, true).Line}
		if p.Act = board.HumanNoteAct(model.Judgment{Title: j.Title, Body: j.Body, SessionID: j.SessionID}); p.Act != "" {
			p.Kind = TimelinePointHuman
		}
		v.Points = append(v.Points, p)
	}
	v.Spans, v.Omitted.Spans = latestShown(v.Spans, func(s TimelineSpan) (time.Time, string) { return s.Start, s.Item + "\x00" + s.Session })
	v.Points, v.Omitted.Points = latestShown(v.Points, func(p TimelinePoint) (time.Time, string) { return p.At, p.Key })

	sessions, people := map[string]bool{}, map[string]bool{}
	for _, sp := range v.Spans {
		sessions[sp.Session] = true
	}
	for _, p := range v.Points {
		sessions[p.Session] = true
		people[p.Author] = true
	}
	for id := range sessions {
		if id == "" {
			continue
		}
		bs := read.Sessions[id]
		machine := bs.MachineName
		if machine == "" {
			machine = bs.Hostname
		}
		v.Sessions = append(v.Sessions, TimelineSession{ID: id, Found: bs.Found, Label: bs.Label, Machine: machine, Account: bs.AccountID})
		people[bs.AccountID] = true
	}
	sort.Slice(v.Sessions, func(a, b int) bool { return v.Sessions[a].ID < v.Sessions[b].ID })
	for id := range people {
		if p, ok := accounts[id]; ok && id != "" {
			v.People = append(v.People, p)
		}
	}
	sort.Slice(v.People, func(a, b int) bool { return v.People[a].ID < v.People[b].ID })
	return v
}

// heldAt 은 막대 spans 중 세션 session 이 시각 at 에 쥔 카드다(store.ClaimSpan.Holds - 구간 규칙과 같은 반열림). 글자 순.
func heldAt(spans []store.ClaimSpan, session string, at time.Time) []string {
	var out []string
	for _, sp := range spans {
		if sp.SessionID == session && sp.Holds(at) {
			out = append(out, sp.Item)
		}
	}
	sort.Strings(out)
	return out
}

// latestShown 은 xs 를 때(key 의 시각) 순으로 늘어놓되 TimelineShownMax 를 넘으면 늦은 것부터 그만큼만 남기고 뺀 수를 낸다(같은 때는 key 의
// 글로 가른다 - 같은 입력에 같은 답). 순수 함수다.
func latestShown[T any](xs []T, key func(T) (time.Time, string)) ([]T, int) {
	sort.SliceStable(xs, func(a, b int) bool {
		ta, ka := key(xs[a])
		tb, kb := key(xs[b])
		if !ta.Equal(tb) {
			return ta.Before(tb)
		}
		return ka < kb
	})
	if cut := len(xs) - TimelineShownMax; cut > 0 {
		return xs[cut:], cut
	}
	return xs, 0
}
