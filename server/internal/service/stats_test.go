package service

import (
	"errors"
	"fmt"
	"slices"
	"testing"
	"time"

	"github.com/kweiza/flightdeck/internal/board"
	"github.com/kweiza/flightdeck/internal/model"
	"github.com/kweiza/flightdeck/internal/store"
)

// 대시보드의 순수 함수(stats.go)를 잰다: 기간 값 · 날 경계 · 지표 V1 · 백분위 · 타일 · 기기 · 판단 계열.

func TestParseStatsDaysAndZone(t *testing.T) {
	for raw, want := range map[string]int{"": StatsDaysDefault, "1": 1, "14": 14, "90": 90, "007": 7} {
		if got, err := ParseStatsDays(raw); err != nil || got != want {
			t.Errorf("days %q = %d, %v - %d 여야 한다", raw, got, err, want)
		}
	}
	for _, raw := range []string{"0", "91", "-1", "+5", "1.5", " 7", "7 ", "7d", "1000", "99999999999999999999", "일"} {
		if _, err := ParseStatsDays(raw); !errors.Is(err, ErrStatsDays) {
			t.Errorf("days %q = %v - ErrStatsDays 여야 한다", raw, err)
		}
	}
	for raw, want := range map[string]string{"": "UTC", "UTC": "UTC", "Asia/Seoul": "Asia/Seoul", "America/New_York": "America/New_York",
		"Etc/GMT+5": "Etc/GMT+5"} {
		if loc, err := ParseStatsZone(raw); err != nil || loc.String() != want {
			t.Errorf("tz %q = %v, %v - %s 여야 한다", raw, loc, err, want)
		}
	}
	for _, raw := range []string{"Local", "Mars/Olympus", "../../etc/passwd", "Asia/Seoul ", "asia seoul", "서울", string(make([]byte, 65))} {
		if _, err := ParseStatsZone(raw); !errors.Is(err, ErrStatsZone) {
			t.Errorf("tz %q = %v - ErrStatsZone 여야 한다", raw, err)
		}
	}
}

// 날 경계는 달력의 자정이다: 서울(서머타임 없음)은 늘 24시간, 뉴욕의 서머타임 시작 날은 23시간 · 끝 날은 25시간이다. 자정 바로 앞 마이크로초는
// 앞날, 자정은 그날이고, 기간 밖은 -1 이다.
func TestStatsDayBoundsFollowTheCalendar(t *testing.T) {
	seoul, _ := time.LoadLocation("Asia/Seoul")
	now := time.Date(2026, 12, 5, 0, 30, 0, 0, seoul) // 서울 0시 30분 = UTC 전날 15시 30분
	b := StatsDayBounds(now, 3, seoul)
	if len(b) != 4 || !b[0].Equal(time.Date(2026, 12, 3, 0, 0, 0, 0, seoul)) || !b[3].Equal(time.Date(2026, 12, 6, 0, 0, 0, 0, seoul)) {
		t.Fatalf("서울 경계 %v", b)
	}
	if names := dayNames(b); !slices.Equal(names, []string{"2026-12-03", "2026-12-04", "2026-12-05"}) {
		t.Fatalf("날 이름 %v", names)
	}
	for _, c := range []struct {
		at   time.Time
		want int
	}{
		{b[0].Add(-time.Microsecond), -1},
		{b[0], 0},
		{b[1].Add(-time.Microsecond), 0},
		{b[1], 1},
		{now, 2},
		{b[3], -1},
	} {
		if got := StatsDayIndex(b, c.at); got != c.want {
			t.Errorf("%v 의 날 = %d, 기대 %d", c.at, got, c.want)
		}
	}
	// UTC 로 재면 같은 순간이 다른 날이다 - 날 경계는 요청의 시간대다: 서울 12월 4일 자정은 UTC 로 12월 3일이다.
	ub := StatsDayBounds(now, 3, time.UTC)
	if i := StatsDayIndex(ub, b[1]); i < 0 || dayNames(ub)[i] != "2026-12-03" {
		t.Errorf("UTC 경계에서 서울 12월 4일 자정 = 날 %d(%v), 기대 2026-12-03", i, dayNames(ub))
	}

	ny, _ := time.LoadLocation("America/New_York")
	spring := StatsDayBounds(time.Date(2026, 3, 9, 12, 0, 0, 0, ny), 2, ny) // 3월 8일이 서머타임 시작(23시간)
	fall := StatsDayBounds(time.Date(2026, 11, 2, 12, 0, 0, 0, ny), 2, ny)  // 11월 1일이 서머타임 끝(25시간)
	if d := spring[1].Sub(spring[0]); d != 23*time.Hour {
		t.Errorf("서머타임 시작 날 길이 %v", d)
	}
	if d := fall[1].Sub(fall[0]); d != 25*time.Hour {
		t.Errorf("서머타임 끝 날 길이 %v", d)
	}
	if h, m, _ := spring[1].In(ny).Clock(); h != 0 || m != 0 {
		t.Errorf("서머타임 다음 날 경계가 자정이 아니다: %v", spring[1].In(ny))
	}
}

// 자정에 서머타임이 시작하는 날(0시가 없다)은 그날 첫 순간이 전환 시각(1시)이다: 산티아고 2026-09-06 · 아바나 2026-03-08 은 23시간이고, 그
// 앞날은 24시간 그대로이며, 날 이름이 되풀이되거나 빠지지 않는다. 전날 23시대의 순간은 전날이다(time.Date 가 내는 전날 23시를 경계로 두면 그
// 한 시간이 다음 날로 간다).
func TestStatsDayBoundsMidnightGap(t *testing.T) {
	for _, c := range []struct {
		zone       string
		gap        [3]int // 자정이 없는 날
		before, on string // 앞날 · 그날 이름
	}{
		{"America/Santiago", [3]int{2026, 9, 6}, "2026-09-05", "2026-09-06"},
		{"America/Havana", [3]int{2026, 3, 8}, "2026-03-07", "2026-03-08"},
	} {
		loc, err := time.LoadLocation(c.zone)
		if err != nil {
			t.Fatal(err)
		}
		day := func(d int, h int) time.Time {
			return time.Date(c.gap[0], time.Month(c.gap[1]), c.gap[2]+d, h, 0, 0, 0, loc)
		}
		b := StatsDayBounds(day(1, 12), 3, loc) // 그 다음 날 정오 - 앞날 · 그날 · 다음 날
		names := dayNames(b)
		if want := []string{c.before, c.on, day(1, 12).Format(time.DateOnly)}; !slices.Equal(names, want) {
			t.Fatalf("%s 날 이름 %v - 기대 %v", c.zone, names, want)
		}
		if got := b[1].In(loc); got.Format(time.DateOnly) != c.on || got.Hour() != 1 || got.Minute() != 0 {
			t.Errorf("%s 의 %s 첫 순간 %v - 그날 1시(전환 시각)여야 한다", c.zone, c.on, got)
		}
		if d := b[1].Sub(b[0]); d != 24*time.Hour {
			t.Errorf("%s 앞날 길이 %v - 24시간이어야 한다", c.zone, d)
		}
		if d := b[2].Sub(b[1]); d != 23*time.Hour {
			t.Errorf("%s 전환 날 길이 %v - 23시간이어야 한다", c.zone, d)
		}
		lateEve := b[1].Add(-30 * time.Minute) // 앞날 23시 30분(옛 오프셋)
		if i := StatsDayIndex(b, lateEve); i != 0 {
			t.Errorf("%s 앞날 23시 30분 %v 의 날 = %d - 앞날(0)이어야 한다", c.zone, lateEve.In(loc), i)
		}
		if i := StatsDayIndex(b, b[1]); i != 1 {
			t.Errorf("%s 전환 순간의 날 = %d - 그날(1)이어야 한다", c.zone, i)
		}
		// 그날이 오늘이면 하루 창은 그날 1시부터다(전날 23시가 아니다)
		if one := StatsDayBounds(day(0, 12), 1, loc); !one[0].Equal(b[1]) || dayNames(one)[0] != c.on {
			t.Errorf("%s 하루 창 %v %v", c.zone, one, dayNames(one))
		}
	}
}

// 지표 V1: 진입마다 같은 카드의 첫 응답(진입과 같거나 늦고, 그 카드의 다음 진입보다 이른 것)까지다. 응답 없이 다시 들어간 차례 · 아직 답 없는
// 차례는 답 없음이고, 남의 카드 응답 · 진입 앞 응답은 안 센다. 결과는 진입 차례다(입력 차례와 무관).
func TestHumanTurnWaitsIsV1(t *testing.T) {
	t0 := time.Date(2026, 12, 1, 9, 0, 0, 0, time.UTC)
	at := func(m int) time.Time { return t0.Add(time.Duration(m) * time.Minute) }
	entries := []TurnEntry{
		{Item: "b", At: at(100), Seq: 5}, // b 둘째 진입 - 응답 at(130)
		{Item: "a", At: at(0), Seq: 1},   // a: 진입 앞 응답(at(-5))은 안 세고 at(18) 에 답
		{Item: "b", At: at(10), Seq: 2},  // b 첫 진입 - 다음 진입(at(100)) 전에 응답 없음
		{Item: "c", At: at(20), Seq: 3},  // c: 응답과 같은 시각(0 분)
		{Item: "d", At: at(30), Seq: 4},  // d: 응답 없음(아직 사람 차례)
		{Item: "c", At: at(20), Seq: 6},  // c 같은 시각 둘째 진입 - Seq 로 뒤, 응답은 첫 진입 것(다음 진입 = 같은 시각이라 앞 진입은 답 없음)
	}
	notes := []TurnNote{
		{Item: "a", At: at(-5)}, {Item: "a", At: at(18)}, {Item: "a", At: at(40)},
		{Item: "b", At: at(130)},
		{Item: "c", At: at(20)},
		{Item: "x", At: at(1)},
	}
	got := HumanTurnWaits(entries, notes)
	type row struct {
		item     string
		answered bool
		wait     time.Duration
	}
	var rows []row
	for _, w := range got {
		rows = append(rows, row{w.Item, w.Answered, w.Wait})
	}
	want := []row{
		{"a", true, 18 * time.Minute},
		{"b", false, 0},
		{"c", false, 0}, // 같은 시각의 다음 진입(Seq 6)이 있어 응답 at(20) 은 다음 진입 「앞」이 아니다
		{"c", true, 0},
		{"d", false, 0},
		{"b", true, 30 * time.Minute},
	}
	if !slices.Equal(rows, want) {
		t.Fatalf("V1 기다림\n got %v\nwant %v", rows, want)
	}
}

// 백분위는 선형 보간(numpy 기본)이다: [60, 120, 600, 3600] 의 p50 = 360, p90 = 600 + 0.7·3000 = 2700. 값 하나면 그 값, 없으면 nil.
func TestPercentileInterpolates(t *testing.T) {
	xs := []float64{3600, 60, 600, 120}
	if p := Percentile(xs, 0.5); p == nil || *p != 360 {
		t.Errorf("p50 = %s", ptrText(p))
	}
	if p := Percentile(xs, 0.9); p == nil || *p != 2700 {
		t.Errorf("p90 = %s", ptrText(p))
	}
	if !slices.Equal(xs, []float64{3600, 60, 600, 120}) {
		t.Errorf("입력을 바꿨다: %v", xs)
	}
	if p := Percentile([]float64{42}, 0.9); p == nil || *p != 42 {
		t.Errorf("값 하나 p90 = %v", p)
	}
	if p := Percentile(nil, 0.5); p != nil {
		t.Errorf("빈 p50 = %v", *p)
	}
}

// TurnLatencyOf 는 진입 날마다 · 전체로 센다(기간 밖 진입은 빼고, 백분위는 답한 것만). 지금 사람 차례 열인 카드의 마지막 진입이 답 없으면 「지금
// 기다림」이고 그 밖의 답 없음은 「답 없이 끝남」이다(셋의 합이 진입 수, 백분위는 그대로).
func TestTurnLatencyOfBucketsByEntryDay(t *testing.T) {
	b := StatsDayBounds(time.Date(2026, 12, 3, 12, 0, 0, 0, time.UTC), 3, time.UTC)
	waits := []TurnWait{
		{Item: "out", Entered: b[0].Add(-time.Second), Answered: true, Wait: time.Hour},
		{Item: "a", Entered: b[0], Answered: true, Wait: time.Minute},
		{Item: "b", Entered: b[0].Add(time.Hour), Answered: true, Wait: 2 * time.Minute},
		{Item: "c", Entered: b[1].Add(-time.Microsecond), Answered: false},
		{Item: "d", Entered: b[2], Answered: true, Wait: 10 * time.Minute},
	}
	l := TurnLatencyOf(waits, b, nil)
	if l.Entries != 4 || l.Answered != 3 || l.Unanswered != 1 || l.Waiting != 0 || *l.P50 != 120 || *l.P90 != 120+0.8*480 {
		t.Fatalf("전체 %+v p50 %v p90 %v", l, *l.P50, *l.P90)
	}
	// c 가 지금 사람 차례 열이면 그 마지막 진입은 「지금 기다림」이다. 같은 카드의 앞 진입(다음 진입이 있어 끝남) · 사람 차례가 아닌 카드 e 의
	// 답 없음 · 사람 차례지만 마지막 진입이 답한 카드 a 는 그대로다.
	more := append(slices.Clone(waits),
		TurnWait{Item: "c", Entered: b[2].Add(time.Hour)},
		TurnWait{Item: "e", Entered: b[2].Add(2 * time.Hour)})
	w := TurnLatencyOf(more, b, map[string]bool{"c": true, "a": true})
	if w.Entries != 6 || w.Answered != 3 || w.Waiting != 1 || w.Unanswered != 2 || *w.P50 != *l.P50 || *w.P90 != *l.P90 {
		t.Fatalf("기다림 %+v - 진입 6 · 답 3 · 기다림 1(c 의 마지막) · 끝남 2(c 의 앞 · e), 백분위 그대로", w)
	}
	if d := l.Days[0]; d.N != 2 || *d.P50 != 90 || *d.P90 != 114 {
		t.Errorf("첫날 %+v", d)
	}
	if d := l.Days[1]; d.N != 0 || d.P50 != nil || d.P90 != nil {
		t.Errorf("둘째 날(답 없음만) %+v - n 0 · null 이어야 한다", d)
	}
	if d := l.Days[2]; d.N != 1 || *d.P50 != 600 || *d.P90 != 600 {
		t.Errorf("셋째 날 %+v", d)
	}
}

func kc(id, col string, last model.JudgmentKind) KanbanCard {
	c := KanbanCard{Card: board.Card{ID: id, Title: id + " 제목", Column: col}}
	if last != "" {
		c.LastJudgment = &KanbanJudgmentLine{ID: "j-" + id, Kind: last, Line: string(last), At: time.Date(2026, 12, 1, 0, 0, len(id), 0, time.UTC)}
	}
	return c
}

// 타일: 열림(끝남 밖) · 진행 중 · 사람 차례 · 막힘(끝남 밖 + 마지막 판단 blocked). 질의는 거르기의 열을 타일 열과 맞댄 것이고 맞댄 열이 없으면
// null(수 0)이다. 마지막 판단을 못 읽었으면 막힘 수는 null(모름)이다.
func TestDashboardTiles(t *testing.T) {
	cards := []KanbanCard{kc("w", board.ColumnWaiting, model.JudgmentBlocked), kc("h", board.ColumnHuman, ""),
		kc("r", board.ColumnRunning, model.JudgmentDecision), kc("r2", board.ColumnRunning, model.JudgmentBlocked),
		kc("d", board.ColumnDone, model.JudgmentBlocked)}
	f := board.Filter{Project: "p", Label: []string{"bug"}}
	got := map[string]DashboardTile{}
	for _, tl := range dashboardTiles(cards, f, true) {
		got[tl.Key] = tl
	}
	for key, want := range map[string]struct {
		n int
		q string
	}{
		TileOpen:    {4, "project=p&column=waiting&column=owner&column=running&label=bug"},
		TileRunning: {2, "project=p&column=running&label=bug"},
		TileHuman:   {1, "project=p&column=owner&label=bug"},
		TileBlocked: {2, "project=p&column=waiting&column=owner&column=running&label=bug"},
	} {
		tl := got[key]
		if tl.Count == nil || *tl.Count != want.n || tl.Query == nil || *tl.Query != want.q {
			t.Errorf("타일 %s = %s · %s, 기대 %d · %s", key, ptrText(tl.Count), ptrText(tl.Query), want.n, want.q)
		}
	}
	// 거르기에 열이 있으면 맞댄다: 끝남 · 진행 중만 거르면 사람 차례 타일은 갈 표가 없다(null, 수 0).
	f.Column = []string{board.ColumnRunning, board.ColumnDone}
	only := []KanbanCard{cards[2], cards[3], cards[4]}
	for _, tl := range dashboardTiles(only, f, false) {
		switch tl.Key {
		case TileHuman:
			if tl.Query != nil || tl.Count == nil || *tl.Count != 0 {
				t.Errorf("맞댄 열 없는 사람 차례 타일 = %s · %s", ptrText(tl.Count), ptrText(tl.Query))
			}
		case TileOpen:
			if tl.Query == nil || *tl.Query != "project=p&column=running&label=bug" || *tl.Count != 2 {
				t.Errorf("열림 타일 = %s · %s", ptrText(tl.Count), ptrText(tl.Query))
			}
		case TileBlocked:
			if tl.Count != nil {
				t.Errorf("마지막 판단을 못 읽었는데 막힘 수 %d - null 이어야 한다", *tl.Count)
			}
		}
	}
	bl := dashboardBlockedCards(cards)
	if len(bl.Cards) != 2 || bl.Cards[0].ID != "r2" || bl.Cards[1].ID != "w" || bl.More != 0 {
		t.Errorf("막힌 카드 %+v - 늦은 판단부터 r2 · w(끝난 d 는 빠짐)", bl)
	}
}

func TestDashboardBlockedCardsCaps(t *testing.T) {
	var cards []KanbanCard
	for i := range dashboardBlockedShown + 3 {
		cards = append(cards, kc(string(rune('a'+i)), board.ColumnWaiting, model.JudgmentBlocked))
	}
	if bl := dashboardBlockedCards(cards); len(bl.Cards) != dashboardBlockedShown || bl.More != 3 {
		t.Errorf("상한: %d 장 · 더 %d", len(bl.Cards), bl.More)
	}
}

// 기기: 진행 중 카드만, 기기 이름마다 가장 늦은 신호로 가른다(120초 넘으면 낡음, 신호 없으면 모름), 이름 없는 카드는 따로 센다.
func TestDashboardMachines(t *testing.T) {
	now := time.Date(2026, 12, 5, 0, 0, 0, 0, time.UTC)
	ago := func(d time.Duration) *time.Time { at := now.Add(-d); return &at }
	run := func(id, machine string, sig *time.Time) KanbanCard {
		c := kc(id, board.ColumnRunning, "")
		c.People.Worker = &board.Worker{Machine: machine, SignalAt: sig}
		return c
	}
	noWorker := kc("nw", board.ColumnRunning, "")
	waiting := kc("w", board.ColumnWaiting, "")
	waiting.People.Worker = &board.Worker{Machine: "off", SignalAt: ago(time.Hour)}
	m := dashboardMachines([]KanbanCard{
		run("a1", "m-old", ago(MachineStaleAfter+time.Second)),
		run("b1", "m-mixed", ago(time.Hour)), run("b2", "m-mixed", ago(MachineStaleAfter)), // 가장 늦은 신호가 문턱 안 → 신선
		run("c1", "m-quiet", nil),
		run("e1", "", ago(time.Second)), noWorker, waiting,
	}, now)
	if m.ThresholdS != 120 || m.Stale != 1 || m.Fresh != 1 || m.Unknown != 1 || m.CardsUnknown != 2 {
		t.Fatalf("기기 %+v", m)
	}
	var order []string
	for _, x := range m.List {
		order = append(order, x.Machine+":"+x.State)
	}
	if want := []string{"m-old:stale", "m-quiet:unknown", "m-mixed:fresh"}; !slices.Equal(order, want) {
		t.Errorf("기기 차례 %v - 기대 %v", order, want)
	}
}

// 판단 계열: 보드 사람 노트는 종류와 무관하게 사람 동작, 네 종류는 제 계열, 나머지는 그 밖이다.
func TestJudgmentSeries(t *testing.T) {
	human := store.TimelineJudgment{Kind: model.JudgmentDecision, Title: board.NoteTitle(board.CommentTitle), Body: "봤다"}
	for _, c := range []struct {
		j    store.TimelineJudgment
		want string
	}{
		{human, SeriesHuman},
		{store.TimelineJudgment{Kind: model.JudgmentDecision, Title: "정함"}, "decision"},
		{store.TimelineJudgment{Kind: model.JudgmentHandoff}, "handoff"},
		{store.TimelineJudgment{Kind: model.JudgmentBlocked}, "blocked"},
		{store.TimelineJudgment{Kind: model.JudgmentAsk}, "ask"},
		{store.TimelineJudgment{Kind: model.JudgmentVerified}, SeriesOther},
		{store.TimelineJudgment{Kind: model.JudgmentDraft}, SeriesOther},
	} {
		if got := judgmentSeries(c.j); got != c.want {
			t.Errorf("%+v 의 계열 %s, 기대 %s", c.j, got, c.want)
		}
	}
}

// 서브 프로젝트: 갈래 재료 실패 · 낡음 실패는 nil(모름), 정의 없음은 defined 거짓, 그 밖은 낡음의 수.
func TestDashboardSubprojects(t *testing.T) {
	defs := store.BoardStructure{}
	defs.Branch.Source.Defs = []model.Subproject{{Name: "web"}}
	failed := store.BoardStructure{}
	failed.Branch.Err = errors.New("못 읽음")
	h := &KanbanHealth{SubprojectHealth: SubprojectHealth{Warn: 2, Pending: 1, Unknown: 3}}
	if got := dashboardSubprojects(nil, h); got != nil {
		t.Errorf("구조 축 없음 = %+v", got)
	}
	if got := dashboardSubprojects(&failed, h); got != nil {
		t.Errorf("갈래 재료 실패 = %+v", got)
	}
	if got := dashboardSubprojects(&store.BoardStructure{}, nil); got == nil || got.Defined {
		t.Errorf("정의 없음 = %+v", got)
	}
	if got := dashboardSubprojects(&defs, nil); got != nil {
		t.Errorf("낡음 실패 = %+v", got)
	}
	if got := dashboardSubprojects(&defs, h); got == nil || !got.Defined || got.Warn != 2 || got.Pending != 1 || got.Unknown != 3 {
		t.Errorf("낡음 = %+v", got)
	}
}

// 차트 축 실패는 그 차트만 nil 이다: 랜딩 실패 → 랜딩(구간만 실패하고 랜딩 행 0 을 읽었으면 랜딩은 0), 판단 축 → 판단 · V1(응답 재료), 진입 축
// → V1.
func TestDashboardComposeUnknownIsNotZero(t *testing.T) {
	b := StatsDayBounds(time.Date(2026, 12, 3, 12, 0, 0, 0, time.UTC), 2, time.UTC)
	boom := errors.New("못 읽음")
	ok := dashboardCompose(nil, store.DashboardRead{}, b, b[1], nil, nil)
	if ok.Landings == nil || ok.Judgments == nil || ok.Turns == nil || len(ok.Landings.Days) != 2 || len(ok.Judgments.Days) != 2 || len(ok.Turns.Days) != 2 {
		t.Fatalf("빈 카드 집합은 0 이다(모름 아님): %+v", ok)
	}
	for _, c := range []struct {
		name                    string
		read                    store.DashboardRead
		landings, judgments, v1 bool
	}{
		{"구간 · 랜딩", store.DashboardRead{TimelineRead: store.TimelineRead{SpansErr: boom, LandingsErr: boom}}, false, true, true},
		{"구간만(랜딩 행 0 을 읽음)", store.DashboardRead{TimelineRead: store.TimelineRead{SpansErr: boom}}, true, true, true},
		{"판단", store.DashboardRead{TimelineRead: store.TimelineRead{JudgmentsErr: boom}}, true, false, false},
		{"진입", store.DashboardRead{TurnsErr: boom}, true, true, false},
	} {
		v := dashboardCompose(nil, c.read, b, b[1], nil, nil)
		if (v.Landings != nil) != c.landings || (v.Judgments != nil) != c.judgments || (v.Turns != nil) != c.v1 {
			t.Errorf("%s 실패: 랜딩 %v · 판단 %v · V1 %v", c.name, v.Landings != nil, v.Judgments != nil, v.Turns != nil)
		}
	}
}

// P1: 같은 좌표(project/id)의 옛 카드를 옮기고 새로 만들면 옛 카드의 진입이 원장에 남는다 - 새 카드의 생성 시각 앞 진입은 짝에서 빠진다.
// 생성과 같은 시각의 진입(만들며 사람 차례로 든 카드)은 남는다.
func TestTurnEntriesDropTurnsBeforeTheCardWasBorn(t *testing.T) {
	t0 := time.Date(2026, 12, 2, 9, 0, 0, 0, time.UTC)
	b := StatsDayBounds(t0.Add(12*time.Hour), 2, time.UTC)
	reborn := kc("x", board.ColumnWaiting, "")
	reborn.CreatedAt = t0.Add(time.Hour) // 옛 x 의 진입(t0) 뒤에 다시 만든 x
	born := kc("y", board.ColumnHuman, "")
	born.CreatedAt = t0
	read := store.DashboardRead{Turns: []store.HumanTurnEntry{{ID: 1, At: t0, Item: "x"}, {ID: 2, At: t0, Item: "y"}}}
	read.Judgments = []store.TimelineJudgment{
		{ID: "n1", Kind: model.JudgmentDecision, At: t0.Add(2 * time.Hour), Title: board.NoteTitle(board.CommentTitle), Body: "새 x 의 첫 댓글",
			Items: []string{"x"}},
	}
	v := dashboardCompose([]KanbanCard{reborn, born}, read, b, b[2], nil, nil)
	if v.Turns == nil || v.Turns.Entries != 1 || v.Turns.Answered != 0 || v.Turns.Waiting != 1 || v.Turns.P90 != nil {
		t.Fatalf("V1 %+v - 옛 x 의 진입은 빠지고(새 x 의 댓글과 짝이 안 됨) y 의 진입(생성과 같은 시각)만 지금 기다림이어야 한다", v.Turns)
	}
	if got := turnEntries(read.Turns, map[string]time.Time{"x": t0.Add(-time.Second)}); len(got) != 2 {
		t.Errorf("생성 뒤의 진입이 빠졌다: %+v", got)
	}
}

// P7: 읽은 장 밖 카드 수는 타임라인과 같은 셈(outsideReadCards - 구간이 있지만 읽은 장 밖인 카드, 카드마다 한 번)이다. 대시보드는 끝남이
// 잘렸을 때만 세고(안 잘렸으면 0), 잘렸는데 구간 축을 못 읽었으면 nil(모름)이다.
func TestDashboardOutsideReadIsTheTimelineCount(t *testing.T) {
	t0 := time.Date(2026, 12, 2, 9, 0, 0, 0, time.UTC)
	spans := []store.ClaimSpan{{Item: "in", Start: t0}, {Item: "old", Start: t0}, {Item: "old", Start: t0.Add(time.Hour)}, {Item: "gone", Start: t0}}
	readSet := map[string]bool{"in": true}
	if n := outsideReadCards(spans, readSet); n != 2 {
		t.Fatalf("읽은 장 밖 %d - old · gone 둘이어야 한다", n)
	}
	tl := timelineCompose([]KanbanCard{kc("in", board.ColumnRunning, "")}, readSet, store.TimelineRead{Spans: spans}, nil)
	read := store.DashboardRead{TimelineRead: store.TimelineRead{Spans: spans}}
	if got := dashboardOutside(read, readSet, true); got == nil || *got != tl.Omitted.OutsideRead {
		t.Errorf("대시보드 %s · 타임라인 %d - 같은 셈이어야 한다", ptrText(got), tl.Omitted.OutsideRead)
	}
	if got := dashboardOutside(read, readSet, false); got == nil || *got != 0 {
		t.Errorf("끝남이 안 잘렸는데 %s - 0 이어야 한다", ptrText(got))
	}
	read.SpansErr = errors.New("창 앞 상한")
	if got := dashboardOutside(read, readSet, true); got != nil {
		t.Errorf("구간 축 실패인데 %d - null(모름)이어야 한다", *got)
	}
}

// ptrText 는 시험 메시지의 포인터 값이다(nil 은 null - 주소가 아니라 값을 보인다).
func ptrText[T any](p *T) string {
	if p == nil {
		return "null"
	}
	return fmt.Sprint(*p)
}

// P8: 빈 반열림 창(days=1 이고 지금이 그 시간대 오늘의 첫 순간 - [자정, 자정))은 거절(기간 오류)이 아니라 원장 읽기를 건너뛴 0 이다: 타일은
// 스냅숏에서 세고 차트는 0건이다.
func TestDashboardEmptyWindowIsZeroNotRefused(t *testing.T) {
	seoul, err := time.LoadLocation("Asia/Seoul")
	if err != nil {
		t.Fatal(err)
	}
	midnight := time.Date(2026, 12, 5, 0, 0, 0, 0, seoul)
	s, _ := newSvc(t, WithClock(func() time.Time { return midnight }))
	twoSessions(t, s)
	addItem(t, s, "p", "x", nil, nil)
	v, err := s.Dashboard(ctx(), DashboardInput{Filter: board.Filter{Project: "p"}, Days: 1, Zone: seoul})
	if err != nil {
		t.Fatalf("빈 창 = %v - 0 이어야 한다(거절 아님)", err)
	}
	if !v.Period.Start.Equal(v.Period.End) || len(v.Period.DayStarts) != 1 || v.Period.DayStarts[0] != "2026-12-05" {
		t.Fatalf("기간 %+v - [자정, 자정) 하루", v.Period)
	}
	if v.Turns == nil || v.Turns.Entries != 0 || v.Landings == nil || !slices.Equal(v.Landings.Days, []int{0}) || v.Judgments == nil ||
		len(v.Judgments.Days) != 1 || len(v.Failures) != 0 || v.OutsideRead == nil || *v.OutsideRead != 0 {
		t.Fatalf("빈 창 차트 V1 %+v · 랜딩 %+v · 판단 %+v · 실패 %v · 밖 %s - 0건이어야 한다", v.Turns, v.Landings, v.Judgments, v.Failures,
			ptrText(v.OutsideRead))
	}
	if tl := v.Tiles[0]; tl.Key != TileOpen || tl.Count == nil || *tl.Count != 1 {
		t.Errorf("타일 %+v - 열림 1(스냅숏에서 센다)", tl)
	}
}
