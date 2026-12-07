package service

import (
	"context"
	"errors"
	"math"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"
	_ "time/tzdata" // 날 경계의 시간대(tz)를 이미지에 zoneinfo 가 없어도 읽는다

	"github.com/kweiza/flightdeck/internal/board"
	"github.com/kweiza/flightdeck/internal/model"
	"github.com/kweiza/flightdeck/internal/store"
)

// 대시보드(스펙 「서버 보드」 4.14.3 의 3): 같은 거르기의 카드 집합(buildBoardQuery - 칸반 · 표 · 타임라인과 같은 집합, 같은 열람 관문) 위에
// 타일 넷과 차트 넷을 **읽을 때** 센다(4.14.4 - 쌓아 두는 수가 없다).
//
// ★ 같은 판정은 같은 함수다: 열은 board 의 열, 막힘은 표의 「마지막 판단」 칸과 같은 읽기(store.readLastJudgments), 랜딩 · 판단은 타임라인과
//   같은 원장 읽기(store.readTimelineAxes - 랜딩의 정본은 ok 로 닫힌 줄 행), 사람 동작은 board.HumanNoteAct, 사람 차례 응답 시간(지표 V1)은
//   HumanTurnWaits 하나다.

const (
	// StatsDaysDefault · StatsDaysMax 는 대시보드 기간(날 수)의 기본값과 상한이다(타임라인 기간 상한 90일과 같다).
	StatsDaysDefault = 14
	StatsDaysMax     = 90
	// MachineStaleAfter 는 기기의 관측이 낡았다고 보는 문턱이다(스펙 4.1.4 - 관측 주기 30초의 4배). 기기 관측(U-OBS)이 오기 전에는 작업 세션의
	// 마지막 신호가 그 대리다(board.Worker.SignalAt).
	MachineStaleAfter = 120 * time.Second
	// dashboardBlockedShown · dashboardMachinesShown 은 막힌 카드 · 기기 목록을 싣는 상한이다(수는 상한 없이 전부 센다).
	dashboardBlockedShown  = 20
	dashboardMachinesShown = 50
	// statsZoneMax 는 시간대 이름 글자 수 상한이다(IANA 이름은 이보다 짧다).
	statsZoneMax = 64
)

// ErrStatsDays · ErrStatsZone 은 대시보드 기간(days) · 날 경계 시간대(tz)를 못 읽었다는 입력 오류다(API 의 400 bad_period).
var (
	ErrStatsDays = errors.New("days 는 1 이상 " + strconv.Itoa(StatsDaysMax) + " 이하의 정수다")
	ErrStatsZone = errors.New("tz 는 IANA 시간대 이름이다(예: Asia/Seoul · UTC)")
)

// ParseStatsDays 는 기간 날 수의 질의 값이다(빈 값이면 기본값). 십진 숫자만 받는다(부호 · 공백 · 소수 거절, 1 미만 · StatsDaysMax 초과 거절).
func ParseStatsDays(raw string) (int, error) {
	if raw == "" {
		return StatsDaysDefault, nil
	}
	if strings.TrimLeft(raw, "0123456789") != "" || len(raw) > 3 {
		return 0, ErrStatsDays
	}
	n, err := strconv.Atoi(raw)
	if err != nil || n < 1 || n > StatsDaysMax {
		return 0, ErrStatsDays
	}
	return n, nil
}

// ParseStatsZone 은 날 경계 시간대의 질의 값이다(빈 값이면 UTC). 서버 기계의 시간대(Local)는 받지 않는다 - 같은 주소가 서버마다 다른 날을
// 내면 안 된다.
func ParseStatsZone(raw string) (*time.Location, error) {
	if raw == "" {
		return time.UTC, nil
	}
	if len(raw) > statsZoneMax || raw == "Local" || strings.TrimLeft(raw, "ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz0123456789_+-/") != "" {
		return nil, ErrStatsZone
	}
	loc, err := time.LoadLocation(raw)
	if err != nil {
		return nil, ErrStatsZone
	}
	return loc, nil
}

// DashboardInput 은 대시보드 한 장의 입력이다: 거르기(칸반 · 표 · 타임라인과 같은 키), 기간 날 수, 날 경계 시간대(nil 이면 UTC).
type DashboardInput struct {
	Filter board.Filter
	Days   int
	Zone   *time.Location
}

// DashboardView 는 대시보드 한 장이다(/ui/stats.json). 머리(project · at · viewer · filter · unresolved · labels · branches · 실패 줄)는 질의 한
// 장 · 타임라인과 같은 꼴이다(화면이 같은 머리 함수로 그린다). null 인 칸은 「모름」이다(그 축의 실패 줄이 있다) - 0 과 다르다.
type DashboardView struct {
	Project    string          `json:"project"`
	At         time.Time       `json:"at"`
	Viewer     KanbanViewer    `json:"viewer"`
	Filter     board.Filter    `json:"filter"`
	Unresolved []string        `json:"unresolved"`
	Labels     []string        `json:"labels"`
	Branches   *KanbanBranches `json:"branches"`
	Period     DashboardPeriod `json:"period"`
	// Cards 는 거른 카드 집합(id · 열)이다 - 네 보기가 같은 집합을 낸다는 시험의 좌표다.
	Cards []DashboardCard `json:"cards"`
	// OutsideRead 는 기간 안 선점 구간이 있지만 읽은 장(끝남 KanbanDoneMax 장) 밖이라 활동(사람 차례 · 판단 · 랜딩)을 세지 않은 카드 수다
	// (타임라인 omitted.outside_read 와 같은 셈 - outsideReadCards). 끝남이 잘리지 않았으면 0 이고(옮긴 카드는 이 프로젝트의 카드가 아니다),
	// 잘렸는데 구간 축을 못 읽었으면 null(모름)이다.
	OutsideRead *int                  `json:"outside_read"`
	Tiles       []DashboardTile       `json:"tiles"`
	Blocked     *DashboardBlocked     `json:"blocked"`
	Turns       *TurnLatency          `json:"turns"`
	Landings    *DashboardLandings    `json:"landings"`
	Judgments   *DashboardJudgments   `json:"judgments"`
	Machines    DashboardMachines     `json:"machines"`
	Subprojects *DashboardSubprojects `json:"subprojects"`
	Derived
}

// DashboardPeriod 는 기간이다: [Start, End) - Start 는 시간대 TZ 에서 첫날의 첫 순간(보통 자정 - StatsDayBounds), End 는 지금. DayStarts 는 날마다의 이름(YYYY-MM-DD, 그 시간대)이고
// 차트의 날 배열이 같은 길이 · 같은 차례다.
type DashboardPeriod struct {
	Days      int       `json:"days"`
	TZ        string    `json:"tz"`
	Start     time.Time `json:"start"`
	End       time.Time `json:"end"`
	DayStarts []string  `json:"day_starts"`
}

// DashboardCard 는 거른 카드 하나의 좌표다.
type DashboardCard struct {
	ID     string `json:"id"`
	Column string `json:"column"`
}

// 타일 키다(화면이 그 차례로 그린다).
const (
	TileOpen    = "open"
	TileRunning = "running"
	TileHuman   = "human"
	TileBlocked = "blocked"
)

// DashboardTile 은 타일 하나다: Count 는 거른 카드 집합에서 센 수(null = 모름), Query 는 그 타일을 누르면 갈 표 보기의 거르기 질의(board.Filter
// .Query - 대시보드 거르기의 열을 그 타일의 열과 맞댄 것, 맞댄 열이 없으면 null 이고 수는 0)다.
type DashboardTile struct {
	Key   string  `json:"key"`
	Count *int    `json:"count"`
	Query *string `json:"query"`
}

// DashboardBlocked 는 막힌 카드 목록이다(마지막 판단이 늦은 것부터 dashboardBlockedShown 장, More 는 나머지 수). 막힘에는 거르기 키가 없어
// 타일이 표에서 그 카드만 고를 수 없다 - 대시보드가 직접 늘어놓는다.
type DashboardBlocked struct {
	Cards []BoardCardLine `json:"cards"`
	More  int             `json:"more"`
}

// BoardCardLine 은 카드 한 장의 한 줄이다(대시보드의 막힌 카드 · 칸반 한눈 목록 - cardLineOf 가 짓고, 제목은 timelineTitleRunes 에서
// 자른다). At · Line 의 뜻은 싣는 목록이 정한다.
type BoardCardLine struct {
	ID     string    `json:"id"`
	Title  string    `json:"title"`
	Column string    `json:"column"`
	At     time.Time `json:"at"`
	Line   string    `json:"line"`
}

// TurnLatency 는 사람 차례 응답 시간(지표 V1)이다: 기간 안 진입 수(Entries = Answered + Waiting + Unanswered) · 답한 수 · 지금 기다리는 수(답
// 없고, 그 카드의 마지막 진입이고, 카드가 지금 사람 차례 열이다) · 답 없이 끝난 수(그 밖의 답 없음 - 다음 진입 · 사람 밖에서 끝남), 답한 것의
// p50 · p90(초, 답이 없으면 null - 기다리는 것은 백분위에 안 든다), 진입 날마다의 같은 셈(Days - period.day_starts 와 같은 차례).
type TurnLatency struct {
	Entries    int       `json:"entries"`
	Answered   int       `json:"answered"`
	Waiting    int       `json:"waiting"`
	Unanswered int       `json:"unanswered"`
	P50        *float64  `json:"p50"`
	P90        *float64  `json:"p90"`
	Days       []TurnDay `json:"days"`
}

// TurnDay 는 그날 들어간 사람 차례 중 답한 것의 수와 p50 · p90(초)이다.
type TurnDay struct {
	N   int      `json:"n"`
	P50 *float64 `json:"p50"`
	P90 *float64 `json:"p90"`
}

// DashboardLandings 는 날마다 랜딩 수(거른 카드를 쥔 ok 랜딩 줄 행 - 카드 여럿이어도 하나)와, 거른 카드를 안 쥔 랜딩 행 수다.
type DashboardLandings struct {
	Days      []int `json:"days"`
	Unmatched int   `json:"unmatched"`
}

// 판단 계열이다(이 차례로 쌓는다 - 범주 색 슬롯 차례). 사람 동작은 보드 사람 노트(board.HumanNoteAct - 타임라인의 사람 점과 같은 가름), 그
// 밖은 나머지 종류(now · rejected · not-done · verified · draft)를 접은 회색 계열이다.
const (
	SeriesHuman = "human"
	SeriesOther = "other"
)

// DashboardJudgmentSeries 는 판단 차트의 계열 차례다.
var DashboardJudgmentSeries = []string{string(model.JudgmentDecision), string(model.JudgmentHandoff), string(model.JudgmentBlocked),
	string(model.JudgmentAsk), SeriesHuman, SeriesOther}

// DashboardJudgments 는 날마다 계열별 판단 수다(거른 카드에 걸린 판단 - 카드 여럿에 걸려도 한 번). Days[i] 는 Series 와 같은 차례의 수다.
type DashboardJudgments struct {
	Series []string `json:"series"`
	Days   [][]int  `json:"days"`
}

// 기기 상태다.
const (
	MachineStale   = "stale"
	MachineFresh   = "fresh"
	MachineUnknown = "unknown"
)

// DashboardMachines 는 거른 진행 중 카드의 작업 기기를 신호 나이로 가른 수다(기기 이름마다 가장 늦은 신호 - MachineStaleAfter 를 넘으면
// 낡음, 신호가 없으면 모름). 기기 이름을 모르는 카드는 CardsUnknown 으로 센다(기기로 묶을 수 없다). List 는 낡음 · 모름 · 신선 차례로
// dashboardMachinesShown 개까지다.
type DashboardMachines struct {
	ThresholdS   int                `json:"threshold_s"`
	Stale        int                `json:"stale"`
	Fresh        int                `json:"fresh"`
	Unknown      int                `json:"unknown"`
	CardsUnknown int                `json:"cards_unknown"`
	List         []DashboardMachine `json:"list"`
	More         int                `json:"more"`
}

// DashboardMachine 은 기기 하나다.
type DashboardMachine struct {
	Machine  string     `json:"machine"`
	State    string     `json:"state"`
	SignalAt *time.Time `json:"signal_at"`
}

// DashboardSubprojects 는 서브 프로젝트 낡음 건수다(칸반 머리의 낡음과 같은 판정 - 자르기 전 경고 · 아직 없음 · 미확인 수). Defined 가 거짓이면
// 그 프로젝트에 서브 프로젝트 정의가 없다(수는 0 - 「낡음 없음」이 아니라 「잴 것 없음」).
type DashboardSubprojects struct {
	Defined bool `json:"defined"`
	Warn    int  `json:"warn"`
	Pending int  `json:"pending"`
	Unknown int  `json:"unknown"`
}

// Dashboard 는 대시보드 한 장을 낸다: 같은 거르기의 카드 집합(shapeDashboard - 건강 · 마지막 판단만 읽는다) → 기간 [tz 의 (오늘 - (days-1))
// 날 첫 순간, 지금)의 원장 재료(store.Dashboard - 한 읽기 트랜잭션, 거른 카드가 없거나 창이 비면 안 읽는다) → 타일 · 차트.
func (s *Service) Dashboard(ctx context.Context, in DashboardInput) (DashboardView, error) {
	days, loc := in.Days, in.Zone
	if days < 1 || days > StatsDaysMax {
		return DashboardView{}, ErrStatsDays // 원장을 읽기 전에 거절한다
	}
	if loc == nil {
		loc = time.UTC
	}
	q, err := s.buildBoardQuery(ctx, BoardQueryInput{Filter: in.Filter, Done: KanbanDoneMax}, shapeDashboard)
	if err != nil {
		return DashboardView{}, err
	}
	now := q.view.At
	bounds := StatsDayBounds(now, days, loc)
	end := now.UTC().Truncate(time.Microsecond)
	ids := make([]string, 0, len(q.view.Cards))
	for _, c := range q.view.Cards {
		ids = append(ids, c.ID)
	}
	// closedCut: 끝남이 KanbanDoneMax 장에서 잘렸다 - 읽은 장 밖 카드를 세려면 구간(선점 이력 접기)이 있어야 한다. 안 잘렸으면 구간은 랜딩을
	// 카드에 잡는 데만 쓴다(랜딩 행이 0 이면 접지 않는다).
	closedCut := q.snap.ClosedTotal > len(q.snap.Closed)
	var read store.DashboardRead
	// 거른 카드가 없으면 셀 것이 없고, 창이 비었으면(days=1 이고 마이크로초로 자른 지금이 오늘의 첫 순간 - [자정, 자정)) 셀 때가 없다 - 원장의
	// 기간 읽기를 돌리지 않는다(빈 창은 거절이 아니라 0 이다).
	if len(ids) > 0 && bounds[0].Before(end) {
		in := store.TimelineQuery{Project: q.view.Project, Items: ids, Start: bounds[0], End: end, FoldOnlyWithLandings: !closedCut}
		if read, err = s.st.Dashboard(ctx, in); err != nil {
			return DashboardView{}, err
		}
	}
	for _, f := range []struct {
		axis string
		err  error
	}{{store.AxisTimelineSpans, read.SpansErr}, {store.AxisTimelineJudgments, read.JudgmentsErr}, {store.AxisDashboardTurns, read.TurnsErr}} {
		if f.err != nil {
			q.d.fail(f.axis, f.err)
		}
	}
	health := s.kanbanHealth(ctx, q.view.Project, q.snap, q.axes.HealthBy, q.d)
	view := dashboardCompose(q.view.Cards, read, bounds, now, q.snap.Structure, health)
	view.OutsideRead = dashboardOutside(read, boardReadSet(q.snap), closedCut)
	view.Project, view.At, view.Viewer, view.Filter = q.view.Project, now, q.view.Viewer, q.view.Filter
	view.Unresolved, view.Labels, view.Branches = q.view.Unresolved, q.view.Labels, q.view.Branches
	view.Period = DashboardPeriod{Days: days, TZ: loc.String(), Start: bounds[0], End: end, DayStarts: dayNames(bounds)}
	view.Tiles = dashboardTiles(q.view.Cards, q.view.Filter, q.snap.Structure != nil && q.snap.Structure.JudgmentErr == nil)
	view.Derived = q.d.result(now)
	return view, nil
}

// StatsDayBounds 는 지금 now 가 든 날까지 days 날의 경계(days+1 개)다: b[i] 는 시간대 loc 에서 (오늘 - (days-1) + i) 날의 첫 순간이고 b[days] 는
// 내일의 첫 순간이다. 날은 달력으로 짓는다(24시간 더하기가 아니다 - 서머타임의 23 · 25시간 날도 그날이 그날이다). 첫 순간은 보통 자정이고,
// 자정이 없는 날(dayStart)은 그 전환 시각이다. 순수 함수다.
func StatsDayBounds(now time.Time, days int, loc *time.Location) []time.Time {
	y, m, d := now.In(loc).Date()
	out := make([]time.Time, days+1)
	for i := range out {
		out[i] = dayStart(y, m, d-(days-1)+i, loc)
	}
	return out
}

// dayStart 는 시간대 loc 에서 달력 날 (y, m, d)(넘친 d 는 time.Date 처럼 정규화한다)의 첫 순간이다. 자정에 서머타임이 시작해 0시가 1시로 뛰는
// 날(America/Santiago 9월 · America/Havana 3월)에는 그날 0시가 없다 - time.Date 는 없는 시각을 앞 오프셋으로 읽어 **전날 23시**를 낸다.
// 그러면 날짜가 목표와 어긋나므로 그 순간의 시간대 구간 끝(ZoneBounds - 다음 전환, 곧 그날의 첫 순간)으로 바로잡는다. 순수 함수다.
func dayStart(y int, m time.Month, d int, loc *time.Location) time.Time {
	wy, wm, wd := time.Date(y, m, d, 12, 0, 0, 0, time.UTC).Date() // 목표 날(달력 셈은 시간대와 무관하다)
	t := time.Date(y, m, d, 0, 0, 0, 0, loc)
	if ty, tm, td := t.Date(); ty != wy || tm != wm || td != wd {
		if _, next := t.ZoneBounds(); !next.IsZero() {
			t = next
		}
	}
	return t
}

// StatsDayIndex 는 시각 t 가 든 날의 차례다(경계 bounds - StatsDayBounds, [b[i], b[i+1]) 이면 i). 기간 밖이면 -1 이다. 순수 함수다.
func StatsDayIndex(bounds []time.Time, t time.Time) int {
	i := sort.Search(len(bounds), func(i int) bool { return bounds[i].After(t) }) - 1
	if i < 0 || i >= len(bounds)-1 {
		return -1
	}
	return i
}

// dayNames 는 경계의 날 이름(YYYY-MM-DD, 경계의 시간대 - 경계가 그날의 첫 순간이라 그날이다)이다 - 마지막 경계(내일)는 뺀다.
func dayNames(bounds []time.Time) []string {
	out := make([]string, 0, len(bounds)-1)
	for _, b := range bounds[:len(bounds)-1] {
		out = append(out, b.Format(time.DateOnly))
	}
	return out
}

// dashboardCompose 는 거른 카드 cards · 원장 재료 read · 날 경계 bounds · 지금 now · 구조 축 st · 낡음 health 로 차트와 막힌 카드를 짓는다. 축을
// 못 읽은 차트는 nil(모름)이다. 순수 함수다.
func dashboardCompose(cards []KanbanCard, read store.DashboardRead, bounds []time.Time, now time.Time, st *store.BoardStructure,
	health *KanbanHealth) DashboardView {
	v := DashboardView{Cards: make([]DashboardCard, 0, len(cards)), Unresolved: []string{}, Labels: []string{}}
	for _, c := range cards {
		v.Cards = append(v.Cards, DashboardCard{ID: c.ID, Column: c.Column})
	}
	if st != nil && st.JudgmentErr == nil {
		v.Blocked = dashboardBlockedCards(cards)
	}
	if read.LandingsErr == nil { // 랜딩 행 0 은 선점 이력 접기가 실패해도 0 이다(store.TimelineRead.LandingsErr)
		v.Landings = landingDays(read.Landings, bounds)
	}
	if read.JudgmentsErr == nil {
		v.Judgments = judgmentDays(read.Judgments, bounds)
		if read.TurnsErr == nil {
			born, human := map[string]time.Time{}, map[string]bool{}
			for _, c := range cards {
				born[c.ID], human[c.ID] = c.CreatedAt, c.Column == board.ColumnHuman
			}
			v.Turns = TurnLatencyOf(HumanTurnWaits(turnEntries(read.Turns, born), turnResponses(read.Judgments)), bounds, human)
		}
	}
	v.Machines = dashboardMachines(cards, now)
	v.Subprojects = dashboardSubprojects(st, health)
	return v
}

// dashboardTiles 는 타일 넷이다: 열림(끝남 밖) · 진행 중 · 사람 차례 · 막힘(끝남 밖이고 마지막 판단이 blocked - 마지막 판단 축을 못 읽었으면
// 모름). 타일의 질의는 대시보드 거르기 f 의 열을 그 타일의 열과 맞댄 것이다(막힘은 열림과 같은 질의 - 막힘 거르기 키가 없다). 순수 함수다.
func dashboardTiles(cards []KanbanCard, f board.Filter, judged bool) []DashboardTile {
	openCols := []string{board.ColumnWaiting, board.ColumnHuman, board.ColumnRunning}
	tiles := []struct {
		key  string
		cols []string
		hit  func(KanbanCard) bool
	}{
		{TileOpen, openCols, func(c KanbanCard) bool { return c.Column != board.ColumnDone }},
		{TileRunning, []string{board.ColumnRunning}, func(c KanbanCard) bool { return c.Column == board.ColumnRunning }},
		{TileHuman, []string{board.ColumnHuman}, func(c KanbanCard) bool { return c.Column == board.ColumnHuman }},
		{TileBlocked, openCols, cardBlocked},
	}
	out := make([]DashboardTile, 0, len(tiles))
	for _, t := range tiles {
		tile := DashboardTile{Key: t.key, Query: tileQuery(f, t.cols)}
		if t.key != TileBlocked || judged {
			n := 0
			for _, c := range cards {
				if t.hit(c) {
					n++
				}
			}
			tile.Count = &n
		}
		out = append(out, tile)
	}
	return out
}

// cardBlocked 는 카드가 막혔는가다: 끝나지 않았고 마지막 판단(표의 「마지막 판단」 칸과 같은 값)의 종류가 blocked 다.
func cardBlocked(c KanbanCard) bool {
	return c.Column != board.ColumnDone && c.LastJudgment != nil && c.LastJudgment.Kind == model.JudgmentBlocked
}

// tileQuery 는 거르기 f 의 열을 cols 와 맞댄 표 보기 질의다(f 에 열이 없으면 cols 전부). 맞댄 열이 없으면 nil 이다 - 그 타일의 카드는 이 거르기에
// 들 수 없다.
func tileQuery(f board.Filter, cols []string) *string {
	keep := cols
	if len(f.Column) > 0 {
		keep = slices.DeleteFunc(slices.Clone(cols), func(c string) bool { return !slices.Contains(f.Column, c) })
	}
	if len(keep) == 0 {
		return nil
	}
	f.Column = keep
	q := f.Query()
	return &q
}

// dashboardBlockedCards 는 막힌 카드 목록이다(마지막 판단이 늦은 것부터, 같으면 id 순 - 앞 dashboardBlockedShown 장과 나머지 수).
func dashboardBlockedCards(cards []KanbanCard) *DashboardBlocked {
	top := newLineTop(dashboardBlockedShown)
	for _, c := range cards {
		if l, ok := blockedLine(c); ok {
			top.push(l)
		}
	}
	return &DashboardBlocked{Cards: top.lines, More: top.total - len(top.lines)}
}

// blockedLine 은 막힌 카드(cardBlocked)의 한 줄이다: 마지막 판단의 시각 · 줄. 막히지 않았으면 거짓이다. 대시보드의 막힌 카드와 칸반
// 한눈의 막힘이 이 하나를 쓴다. 순수 함수다.
func blockedLine(c KanbanCard) (BoardCardLine, bool) {
	if !cardBlocked(c) {
		return BoardCardLine{}, false
	}
	return cardLineOf(c, c.LastJudgment.At, c.LastJudgment.Line), true
}

// cardLineOf 는 카드 c 의 한 줄(시각 at · 줄 line)이다 - 제목은 timelineTitleRunes 에서 자른다. 순수 함수다.
func cardLineOf(c KanbanCard, at time.Time, line string) BoardCardLine {
	title, _ := cutRunes(c.Title, timelineTitleRunes)
	return BoardCardLine{ID: c.ID, Title: title, Column: c.Column, At: at, Line: line}
}

// newerLine 은 한 줄 a 가 b 보다 앞에 서는가다: 시각이 늦은 것부터, 같으면 id 순. 순수 함수다.
func newerLine(a, b BoardCardLine) bool {
	if !a.At.Equal(b.At) {
		return a.At.After(b.At)
	}
	return a.ID < b.ID
}

// lineTop 은 한 줄 목록의 앞 limit 장(newerLine 순)과 넣은 전체 수(total)다. 넣을 때마다 제자리에 끼워 limit 장만 쥔다 - 후보 전부를
// 쥐고 줄 세우지 않는다. lines 는 비어도 빈 목록이다(JSON []).
type lineTop struct {
	limit, total int
	lines        []BoardCardLine
}

func newLineTop(limit int) *lineTop { return &lineTop{limit: limit, lines: []BoardCardLine{}} }

// push 는 한 줄 l 을 넣는다.
func (t *lineTop) push(l BoardCardLine) {
	t.total++
	i := sort.Search(len(t.lines), func(i int) bool { return newerLine(l, t.lines[i]) })
	if i >= t.limit {
		return
	}
	t.lines = slices.Insert(t.lines, i, l)
	if len(t.lines) > t.limit {
		t.lines = t.lines[:t.limit]
	}
}

// landingDays 는 날마다 랜딩 수다: 거른 카드를 쥔 랜딩 행 하나가 그 닫힌 날에 1(타임라인의 랜딩 점 하나와 같다), 안 쥔 행은 Unmatched.
func landingDays(ls []store.TimelineLanding, bounds []time.Time) *DashboardLandings {
	out := &DashboardLandings{Days: make([]int, len(bounds)-1)}
	for _, l := range ls {
		if len(l.Items) == 0 {
			out.Unmatched++
			continue
		}
		if i := StatsDayIndex(bounds, l.At); i >= 0 {
			out.Days[i]++
		}
	}
	return out
}

// judgmentSeries 는 판단 하나의 계열이다(DashboardJudgmentSeries 중 하나).
func judgmentSeries(j store.TimelineJudgment) string {
	if board.HumanNoteAct(j.Note()) != "" {
		return SeriesHuman
	}
	switch j.Kind {
	case model.JudgmentDecision, model.JudgmentHandoff, model.JudgmentBlocked, model.JudgmentAsk:
		return string(j.Kind)
	}
	return SeriesOther
}

// judgmentDays 는 날마다 계열별 판단 수다(판단 하나 = 한 번).
func judgmentDays(js []store.TimelineJudgment, bounds []time.Time) *DashboardJudgments {
	out := &DashboardJudgments{Series: slices.Clone(DashboardJudgmentSeries), Days: make([][]int, len(bounds)-1)}
	for i := range out.Days {
		out.Days[i] = make([]int, len(out.Series))
	}
	for _, j := range js {
		if i := StatsDayIndex(bounds, j.At); i >= 0 {
			out.Days[i][slices.Index(out.Series, judgmentSeries(j))]++
		}
	}
	return out
}

// TurnEntry 는 카드 Item 이 사람 차례에 들어간 기록이다(Seq 는 같은 시각의 차례 - 원장 id).
type TurnEntry struct {
	Item string
	At   time.Time
	Seq  int64
}

// TurnNote 는 카드 Item 에 남은 사람의 응답 노트다(board.TurnResponse 를 지난 것).
type TurnNote struct {
	Item string
	At   time.Time
}

// TurnWait 는 사람 차례 하나의 기다림이다: Answered 면 Wait 가 진입에서 첫 응답까지다.
type TurnWait struct {
	Item     string
	Entered  time.Time
	Answered bool
	Wait     time.Duration
}

// HumanTurnWaits 는 지표 V1(사람 차례 응답 지연)이다: 진입 기록마다 **다음 진입 전의 첫 사람 노트**까지의 기다림 - 같은 카드의 응답 노트 중
// 진입 시각과 같거나 늦고 그 카드의 다음 진입보다 이른 첫 것이다. 차례가 이미 끝난 뒤(세션이 꼬리표를 옮겨 사람 차례를 나간 뒤)의 노트도 다음
// 진입 전이면 응답으로 센다 - 차례에서 나간 기록이 같은 Tx 로 남지 않아 가를 수 없다(그 기다림은 노트까지 길어진다). 다음 진입 전에 노트가
// 없으면 답 없음이다. 스펙 부록의 기준선 정의(status:owner 가 생긴 꼬리표 기록 → 같은 항목의 첫 [fdboard] 판단)와 뼈대는 같고, 진입은 꼬리표
// 쓰기와 같은 Tx 의 진입 기록, 응답은 「다음 진입 전」으로 묶고 「사람 차례로 옮김」 노트(진입 자신의 자취)를 뺀다는 것이 다르다. 결과는 진입
// 차례(시각, 같으면 Seq)다. 순수 함수다.
func HumanTurnWaits(entries []TurnEntry, notes []TurnNote) []TurnWait {
	es := slices.Clone(entries)
	sort.SliceStable(es, func(a, b int) bool {
		if !es[a].At.Equal(es[b].At) {
			return es[a].At.Before(es[b].At)
		}
		return es[a].Seq < es[b].Seq
	})
	byItem := map[string][]time.Time{}
	for _, n := range notes {
		byItem[n.Item] = append(byItem[n.Item], n.At)
	}
	for _, ts := range byItem {
		slices.SortFunc(ts, func(a, b time.Time) int { return a.Compare(b) })
	}
	next := map[string]int{} // 카드마다 다음 진입의 차례(es 안)
	nextOf := make([]int, len(es))
	for i := len(es) - 1; i >= 0; i-- {
		n, ok := next[es[i].Item]
		if !ok {
			n = -1
		}
		nextOf[i], next[es[i].Item] = n, i
	}
	out := make([]TurnWait, 0, len(es))
	for i, e := range es {
		w := TurnWait{Item: e.Item, Entered: e.At}
		ts := byItem[e.Item]
		k := sort.Search(len(ts), func(k int) bool { return !ts[k].Before(e.At) })
		if k < len(ts) && (nextOf[i] < 0 || ts[k].Before(es[nextOf[i]].At)) {
			w.Answered, w.Wait = true, ts[k].Sub(e.At)
		}
		out = append(out, w)
	}
	return out
}

// TurnLatencyOf 는 기다림들(HumanTurnWaits - 진입 차례)을 기간 bounds 의 진입 날마다 · 전체로 센다(백분위는 답한 것만, 초). human 은 지금 사람
// 차례 열에 있는 카드다: 그 카드의 마지막 진입이 답 없으면 「지금 기다림」(Waiting), 그 밖의 답 없음은 「답 없이 끝남」(Unanswered)이다. 순수
// 함수다.
func TurnLatencyOf(waits []TurnWait, bounds []time.Time, human map[string]bool) *TurnLatency {
	out := &TurnLatency{Days: make([]TurnDay, len(bounds)-1)}
	last := map[string]int{} // 카드마다 마지막 진입의 차례(waits 는 진입 차례다)
	for i, w := range waits {
		last[w.Item] = i
	}
	var all []float64
	perDay := make([][]float64, len(bounds)-1)
	for k, w := range waits {
		i := StatsDayIndex(bounds, w.Entered)
		if i < 0 {
			continue
		}
		out.Entries++
		if !w.Answered {
			if human[w.Item] && last[w.Item] == k {
				out.Waiting++
			} else {
				out.Unanswered++
			}
			continue
		}
		out.Answered++
		sec := w.Wait.Seconds()
		all = append(all, sec)
		perDay[i] = append(perDay[i], sec)
	}
	out.P50, out.P90 = Percentile(all, 0.5), Percentile(all, 0.9)
	for i, xs := range perDay {
		out.Days[i] = TurnDay{N: len(xs), P50: Percentile(xs, 0.5), P90: Percentile(xs, 0.9)}
	}
	return out
}

// Percentile 은 xs 의 p 분위수다(선형 보간 - 정렬한 값의 순위 p·(n-1) 사이를 잇는다). 값이 없으면 nil 이다. 순수 함수다(xs 를 안 바꾼다).
func Percentile(xs []float64, p float64) *float64 {
	if len(xs) == 0 {
		return nil
	}
	s := slices.Clone(xs)
	slices.Sort(s)
	r := p * float64(len(s)-1)
	lo := int(math.Floor(r))
	hi := min(lo+1, len(s)-1)
	v := s[lo] + (s[hi]-s[lo])*(r-float64(lo))
	return &v
}

// turnEntries 는 원장의 진입 기록을 V1 입력으로 옮긴다. 카드의 지금 생성 시각 born 보다 앞선 진입은 뺀다 - 같은 좌표(project/id)의 옛 카드를
// 옮기고 다시 만들면 옛 카드의 진입이 이 프로젝트 원장에 남는데, 그것은 새 카드의 차례가 아니다(새 카드의 첫 노트와 짝이 되면 V1 표본을 지어
// 낸다). 만들며 사람 차례로 든 카드의 진입은 생성과 같은 Tx 라 생성 시각과 같거나 늦다.
func turnEntries(rs []store.HumanTurnEntry, born map[string]time.Time) []TurnEntry {
	out := make([]TurnEntry, 0, len(rs))
	for _, r := range rs {
		if !turnOfCard(r.At, born[r.Item]) {
			continue
		}
		out = append(out, TurnEntry{Item: r.Item, At: r.At, Seq: r.ID})
	}
	return out
}

// turnOfCard 는 진입 시각 at 이 생성 시각 born 인 지금 카드의 진입인가다(turnEntries 의 까닭 - 같은 좌표 옛 카드의 진입은 아니다). 칸반의
// 마지막 진입(KanbanCard.TurnAt)도 이 하나로 가린다. 순수 함수다.
func turnOfCard(at, born time.Time) bool { return !at.Before(born) }

// turnResponses 는 기간 안 판단 중 사람의 응답 노트(board.TurnResponse)를 그것이 걸린 카드마다 V1 입력으로 옮긴다.
func turnResponses(js []store.TimelineJudgment) []TurnNote {
	var out []TurnNote
	for _, j := range js {
		if !board.TurnResponse(j.Note()) {
			continue
		}
		for _, item := range j.Items {
			out = append(out, TurnNote{Item: item, At: j.At})
		}
	}
	return out
}

// dashboardOutside 는 읽은 장 밖 카드 수(DashboardView.OutsideRead)다: 끝남이 잘리지 않았으면(closedCut 거짓) 0, 잘렸는데 구간 축을 못
// 읽었으면 nil(모름), 그 밖은 outsideReadCards(타임라인과 같은 셈)다. 순수 함수다.
func dashboardOutside(read store.DashboardRead, readSet map[string]bool, closedCut bool) *int {
	n := 0
	if closedCut {
		if read.SpansErr != nil {
			return nil
		}
		n = outsideReadCards(read.Spans, readSet)
	}
	return &n
}

// dashboardMachines 는 거른 진행 중 카드의 작업 기기를 신호 나이로 가른다(지금 now 기준).
func dashboardMachines(cards []KanbanCard, now time.Time) DashboardMachines {
	out := DashboardMachines{ThresholdS: int(MachineStaleAfter / time.Second), List: []DashboardMachine{}}
	latest := map[string]*time.Time{}
	var names []string
	for _, c := range cards {
		if c.Column != board.ColumnRunning {
			continue
		}
		w := c.People.Worker
		if w == nil || w.Machine == "" {
			out.CardsUnknown++
			continue
		}
		prev, seen := latest[w.Machine]
		if !seen {
			names = append(names, w.Machine)
		}
		if w.SignalAt != nil && (prev == nil || w.SignalAt.After(*prev)) {
			at := *w.SignalAt
			prev = &at
		}
		latest[w.Machine] = prev
	}
	rank := map[string]int{MachineStale: 0, MachineUnknown: 1, MachineFresh: 2}
	list := make([]DashboardMachine, 0, len(names))
	for _, n := range names {
		m := DashboardMachine{Machine: n, SignalAt: latest[n], State: MachineFresh}
		switch {
		case m.SignalAt == nil:
			m.State = MachineUnknown
			out.Unknown++
		case now.Sub(*m.SignalAt) > MachineStaleAfter:
			m.State = MachineStale
			out.Stale++
		default:
			out.Fresh++
		}
		list = append(list, m)
	}
	sort.SliceStable(list, func(a, b int) bool {
		if rank[list[a].State] != rank[list[b].State] {
			return rank[list[a].State] < rank[list[b].State]
		}
		return list[a].Machine < list[b].Machine
	})
	if len(list) > dashboardMachinesShown {
		out.More = len(list) - dashboardMachinesShown
		list = list[:dashboardMachinesShown]
	}
	out.List = list
	return out
}

// dashboardSubprojects 는 서브 프로젝트 낡음 건수다: 갈래 재료를 못 읽었거나(실패 줄 subproject) 낡음을 못 읽었으면(실패 줄
// subproject_health) nil(모름), 정의가 없으면 Defined 거짓, 그 밖은 칸반 머리의 낡음과 같은 수다.
func dashboardSubprojects(st *store.BoardStructure, health *KanbanHealth) *DashboardSubprojects {
	if st == nil || st.Branch.Err != nil {
		return nil
	}
	if len(st.Branch.Source.Defs) == 0 {
		return &DashboardSubprojects{}
	}
	if health == nil {
		return nil
	}
	return &DashboardSubprojects{Defined: true, Warn: health.Warn, Pending: health.Pending, Unknown: health.Unknown}
}
