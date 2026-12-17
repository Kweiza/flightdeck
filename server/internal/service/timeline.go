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
// ★ 안 보임 ≠ 없음: 원장 읽기 상한을 넘은 축은 실패 한 줄(Derived), 표시 상한으로 뺀 막대 · 점 수(와 뺀 점의 카드 연결 수) · 읽은 장 밖 카드
//   수 · 거른 카드에 안 걸린 랜딩 수는 Omitted 에 따로 싣는다.
// ★ 랜딩 점의 근거는 ok 로 닫힌 랜딩 줄 행이다(store.Timeline - 세션의 보고 mode 가 아니다).

const (
	// TimelineSpanMin · TimelineSpanMax 는 기간 길이의 범위다(질의 span). 기본은 TimelineSpanDefault(스펙 - 7일).
	TimelineSpanMin     = time.Hour
	TimelineSpanMax     = 90 * 24 * time.Hour
	TimelineSpanDefault = 7 * 24 * time.Hour
	// TimelineShownMax 는 응답에 싣는 막대 · 점 각각의 상한이다(점은 늦은 것, 막대는 열린 것 · 끝이 늦은 것부터 남긴다 - 나머지는 Omitted 로
	// 센다).
	TimelineShownMax = 2000
	// TimelinePointCardsMax 는 응답에 싣는 (점, 카드) 쌍 총수의 상한이다(점 하나가 카드 여럿에 걸린다 - 판단 링크 · 랜딩 세션이 쥔 카드). 넘으면
	// 그 앞쪽 점을 뺀다.
	TimelinePointCardsMax = 20_000
	timelineTitleRunes    = 200
)

// 점의 종류다.
const (
	TimelinePointJudgment = "judgment"
	TimelinePointHuman    = "human"
	TimelinePointLanding  = "landing"
)

// ErrTimelineSpan 은 기간 길이(span)를 못 읽었다는 입력 오류다(API 의 400 bad_period).
var ErrTimelineSpan = errors.New("span 은 1h 이상 90d 이하의 <정수>h 나 <정수>d 다")

// ErrTimelineEnd · ErrTimelineEndFraction 은 기간 끝(end)을 못 읽었다는 입력 오류다(API 의 400 bad_period).
var (
	ErrTimelineEnd         = errors.New("end 를 RFC 3339 시각으로 읽을 수 없다")
	ErrTimelineEndFraction = errors.New("end 의 소수부가 마이크로초(여섯 자리)보다 잘다 - 원장 표기로 정확한 시각이어야 한다")
)

// ParseTimelineEnd 는 질의 end 를 읽는다: RFC 3339 이고, 소수부의 일곱째 자리부터는 0 이어야 한다(ErrTimelineEndFraction). 그 판정은 파싱
// **전**에 원문으로 한다 - time.Parse 는 나노초 아래 자리를 말없이 버리므로(아홉째 뒤), 파싱 뒤의 정확성 판정(store.ExactStamp)으로는
// `.0000000001` 이 정각으로 읽혀 원래 창에 들 행 하나가 빠진다. 순수 함수다.
func ParseTimelineEnd(raw string) (time.Time, error) {
	if i := strings.IndexByte(raw, '.'); i >= 0 {
		j := i + 1
		for j < len(raw) && raw[j] >= '0' && raw[j] <= '9' {
			j++
		}
		if frac := raw[i+1 : j]; len(frac) > 6 && strings.Trim(frac[6:], "0") != "" {
			return time.Time{}, ErrTimelineEndFraction
		}
	}
	at, err := time.Parse(time.RFC3339, raw)
	if err != nil {
		return time.Time{}, ErrTimelineEnd
	}
	return at, nil
}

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

// TimelineSpan 은 막대 하나다: 세션 Session 이 카드 Item 을 쥔 [Start, End). End 가 null 이면 창 끝까지 닫히지 않았다(실시간 창이면 지금도
// 쥐고 있고, 끝을 준 지난 창이면 그 뒤는 창 밖이라 모른다). Start 는 기간 시작보다 앞일 수 있다(창 앞에서 쥔 구간 - 화면이 창 앞에서 자른다).
// EndKind 는 끝낸 이벤트 종류다(item.claim 이면 앞 반납 기록 없이 다른 세션의 선점 행이 왔다 - 정상 길에는 없는 이상 신호).
type TimelineSpan struct {
	Item    string     `json:"item"`
	Session string     `json:"session"`
	Start   time.Time  `json:"start"`
	End     *time.Time `json:"end"`
	EndKind string     `json:"end_kind"`
}

// TimelinePoint 는 점 하나다: 판단(judgment) · 사람 동작(human - 보드 사람 노트, Act 가 그 동작) · 랜딩(landing - ok 로 닫힌 랜딩 줄 행,
// 카드는 그 순간 그 세션이 쥔 거른 카드). Key 는 판단 id(누르면 카드 상세의 그 판단으로 간다)나 「landing:<줄 행 id>」다. Line 은 한 줄(토큰 가림 · 120 룬)이고 본문은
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

// TimelineOmitted 는 응답에 안 실은 것의 수다: 표시 상한(TimelineShownMax · TimelinePointCardsMax)으로 뺀 막대 · 앞쪽 점과 그 점의 (점, 카드)
// 쌍, 구간이 있지만 읽은 장 밖인 카드(끝남 KanbanDoneMax 장 밖 · 옮긴 카드), 그 순간 거른 카드를 쥐지 않은 세션의 랜딩.
type TimelineOmitted struct {
	Spans             int `json:"spans"`
	Points            int `json:"points"`
	PointCards        int `json:"point_cards"`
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
	var read store.TimelineRead
	if len(ids) > 0 { // 거른 카드가 없으면 그릴 막대 · 점이 없다 - 원장의 기간 읽기(창 앞 이력 접기)를 돌리지 않는다
		if read, err = s.st.Timeline(ctx, store.TimelineQuery{Project: q.view.Project, Items: ids, Start: start, End: end}); err != nil {
			return TimelineView{}, err
		}
	}
	if read.SpansErr != nil {
		s.failQuery(ctx, q.d, store.AxisTimelineSpans, read.SpansErr)
	}
	if read.JudgmentsErr != nil {
		s.failQuery(ctx, q.d, store.AxisTimelineJudgments, read.JudgmentsErr)
	}
	view := timelineCompose(q.view.Cards, boardReadSet(q.snap), read, q.accounts)
	view.Project, view.At, view.Start, view.End, view.Span, view.Live = q.view.Project, now, start, end, timelineSpanText(in.Span), live
	view.Viewer, view.Filter, view.Unresolved, view.Labels, view.Branches = q.view.Viewer, q.view.Filter, q.view.Unresolved, q.view.Labels, q.view.Branches
	view.Derived = q.d.result(now)
	return view, nil
}

// boardReadSet 은 스냅숏이 읽은 장(거르기 전 열린 카드 + 끝남 KanbanDoneMax 장)의 카드 id 집합이다. 타임라인 · 대시보드가 「읽은 장 밖」을
// 이것으로 가른다.
func boardReadSet(snap store.BoardSnapshot) map[string]bool {
	titles := snapshotTitles(snap) // 읽은 장의 정의는 한 자리(snapshotTitles)다
	out := make(map[string]bool, len(titles))
	for id := range titles {
		out[id] = true
	}
	return out
}

// outsideReadCards 는 기간과 겹치는 구간 spans 가 있지만 읽은 장(readSet) 밖인 카드의 수다(끝남 KanbanDoneMax 장 밖 · 옮긴 카드 · 읽은 뒤 생긴
// 카드 - 카드 행이 없어 거르기를 잴 수 없다). 타임라인의 omitted.outside_read 와 대시보드의 outside_read 가 이 하나로 센다. 순수 함수다.
func outsideReadCards(spans []store.ClaimSpan, readSet map[string]bool) int {
	outside := map[string]bool{}
	for _, sp := range spans {
		if !readSet[sp.Item] {
			outside[sp.Item] = true
		}
	}
	return len(outside)
}

// timelineCompose 는 거른 카드 cards · 읽은 장(readSet - 거르기 전 카드 id) · 원장의 기간 읽기 · 계정으로 타임라인을 짜맞춘다. 순수 함수다.
//
// 막대는 거른 카드의 구간만 싣고, 거르기에 빠진 카드(읽은 장 안)는 조용히 빼며, 읽은 장 밖 카드의 구간은 카드 수로 센다. 랜딩은 원장 읽기가
// 접는 도중 잡은 그 순간 그 세션의 거른 카드에 건다(없으면 센다). 판단은 보드 사람 노트면 사람 동작(board.HumanNoteAct), 아니면 판단이다.
func timelineCompose(cards []KanbanCard, readSet map[string]bool, read store.TimelineRead, accounts map[string]board.Person) TimelineView {
	v := TimelineView{Cards: make([]TimelineCard, 0, len(cards)), Spans: []TimelineSpan{}, Points: []TimelinePoint{},
		Sessions: []TimelineSession{}, People: []board.Person{}, Unresolved: []string{}, Labels: []string{}}
	matched := make(map[string]bool, len(cards))
	for _, c := range cards {
		title, _ := cutRunes(c.Title, timelineTitleRunes)
		v.Cards = append(v.Cards, TimelineCard{ID: c.ID, Title: title, Column: c.Column, State: c.State})
		matched[c.ID] = true
	}
	for _, sp := range read.Spans {
		if matched[sp.Item] {
			v.Spans = append(v.Spans, TimelineSpan{Item: sp.Item, Session: sp.SessionID, Start: sp.Start, End: sp.End, EndKind: sp.EndKind})
		}
	}
	v.Omitted.OutsideRead = outsideReadCards(read.Spans, readSet)
	for _, l := range read.Landings {
		if len(l.Items) == 0 {
			v.Omitted.LandingsUnmatched++
			continue
		}
		v.Points = append(v.Points, TimelinePoint{Kind: TimelinePointLanding, Key: "landing:" + strconv.FormatInt(l.RowID, 10), At: l.At,
			Items: l.Items, Session: l.SessionID})
	}
	for _, j := range read.Judgments {
		p := TimelinePoint{Kind: TimelinePointJudgment, Key: j.ID, At: j.At, Items: j.Items, JudgmentKind: j.Kind, Session: j.SessionID,
			Author: j.Author, Via: j.Via,
			Line: kanbanJudgmentLine(store.BoardJudgmentLine{ID: j.ID, Kind: j.Kind, At: j.At, Title: j.Title, Body: j.Body}, true).Line}
		if p.Act = board.HumanNoteAct(j.Note()); p.Act != "" {
			p.Kind = TimelinePointHuman
		}
		v.Points = append(v.Points, p)
	}
	v.Spans, v.Omitted.Spans, _ = timelineShown(v.Spans, spanKeptFirst, spanOrder, nil)
	v.Points, v.Omitted.Points, v.Omitted.PointCards = timelineShown(v.Points, pointKeptFirst, pointOrder,
		func(p TimelinePoint) int { return len(p.Items) })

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

// timelineShown 은 막대 · 점의 표시 상한을 건다: 남길 차례(keptFirst - 앞이 먼저 남는다)로 TimelineShownMax 개까지, cost(nil 이 아니면 -
// 점의 카드 수)의 합이 TimelinePointCardsMax 를 넘기 전까지 남기고(넘는 것부터는 그 뒤가 모두 빠진다 - 「앞쪽 n개 생략」), 남긴 것을 그릴
// 차례(order)로 다시 늘어놓는다. 뺀 수와 뺀 것의 cost 합을 낸다. 같은 입력에 같은 답이다(두 차례 모두 열쇠로 동률을 가른다). 순수 함수다.
func timelineShown[T any](xs []T, keptFirst, order func(a, b T) bool, cost func(T) int) (kept []T, cut, cutCost int) {
	sort.SliceStable(xs, func(a, b int) bool { return keptFirst(xs[a], xs[b]) })
	total := 0
	n := 0
	for ; n < len(xs) && n < TimelineShownMax; n++ {
		if cost == nil {
			continue
		}
		if c := cost(xs[n]); total+c <= TimelinePointCardsMax {
			total += c
			continue
		}
		break
	}
	for _, x := range xs[n:] {
		cut++
		if cost != nil {
			cutCost += cost(x)
		}
	}
	kept = xs[:n:n]
	sort.SliceStable(kept, func(a, b int) bool { return order(kept[a], kept[b]) })
	return kept, cut, cutCost
}

// spanKeptFirst 는 막대의 남길 차례다: 열린 막대(창 끝까지 쥔 것 - 지금 상태에 가장 중요하다)가 먼저, 그다음 끝 시각이 늦은 것, 같으면
// 시작이 늦은 것 · 열쇠(카드 · 세션). spanOrder 는 그릴 차례(시작 순 · 열쇠)다.
func spanKeptFirst(a, b TimelineSpan) bool {
	if (a.End == nil) != (b.End == nil) {
		return a.End == nil
	}
	if a.End != nil && !a.End.Equal(*b.End) {
		return a.End.After(*b.End)
	}
	if !a.Start.Equal(b.Start) {
		return a.Start.After(b.Start)
	}
	return spanKey(a) < spanKey(b)
}

func spanOrder(a, b TimelineSpan) bool {
	if !a.Start.Equal(b.Start) {
		return a.Start.Before(b.Start)
	}
	return spanKey(a) < spanKey(b)
}

func spanKey(s TimelineSpan) string { return s.Item + "\x00" + s.Session }

// pointKeptFirst 는 점의 남길 차례(늦은 것 먼저, 같은 때는 열쇠 큰 것), pointOrder 는 그릴 차례(때 순 · 열쇠)다.
func pointKeptFirst(a, b TimelinePoint) bool {
	if !a.At.Equal(b.At) {
		return a.At.After(b.At)
	}
	return a.Key > b.Key
}

func pointOrder(a, b TimelinePoint) bool {
	if !a.At.Equal(b.At) {
		return a.At.Before(b.At)
	}
	return a.Key < b.Key
}
