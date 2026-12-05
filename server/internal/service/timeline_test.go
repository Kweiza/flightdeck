package service

import (
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/kweiza/flightdeck/internal/board"
	"github.com/kweiza/flightdeck/internal/model"
	"github.com/kweiza/flightdeck/internal/store"
)

// 기간 길이는 `<정수>h` · `<정수>d` 이고 1h~90d 다. 비면 7일, 못 읽으면 거절이다(기본값으로 접지 않는다). 질의 꼴로 다시 쓰면 같은 길이다.
func TestParseTimelineSpan(t *testing.T) {
	for raw, want := range map[string]time.Duration{
		"": 7 * 24 * time.Hour, "1h": time.Hour, "6h": 6 * time.Hour, "36h": 36 * time.Hour, "1d": 24 * time.Hour, "90d": 90 * 24 * time.Hour,
		"2160h": 90 * 24 * time.Hour, "01d": 24 * time.Hour,
	} {
		got, err := ParseTimelineSpan(raw)
		if err != nil || got != want {
			t.Errorf("%q = %v, %v(기대 %v)", raw, got, err, want)
		}
		if back, err := ParseTimelineSpan(timelineSpanText(got)); err != nil || back != got {
			t.Errorf("%q 의 질의 꼴 %q 가 %v 로 읽힌다", raw, timelineSpanText(got), back)
		}
	}
	for _, raw := range []string{"0h", "0d", "91d", "2161h", "1w", "h", "d", "-1d", "+1d", " 1d", "1.5d", "1D", "7", "99999999999999999999d"} {
		if _, err := ParseTimelineSpan(raw); err != ErrTimelineSpan {
			t.Errorf("%q 를 받았다(%v)", raw, err)
		}
	}
}

// end 는 RFC 3339 이고 소수부의 일곱째 자리부터는 0 이어야 한다 - 파싱 전에 원문으로 잰다(time.Parse 는 나노초 아래를 말없이 버려
// `.0000000001` 이 정각이 된다).
func TestParseTimelineEnd(t *testing.T) {
	for raw, want := range map[string]string{
		"2026-01-01T00:00:00Z":                "2026-01-01T00:00:00Z",
		"2026-01-01T09:00:00+09:00":           "2026-01-01T00:00:00Z",
		"2026-01-01T00:00:00.123456Z":         "2026-01-01T00:00:00.123456Z",
		"2026-01-01T00:00:00.1234560Z":        "2026-01-01T00:00:00.123456Z",
		"2026-01-01T00:00:00.000000000000Z":   "2026-01-01T00:00:00Z",
		"2026-01-01T00:00:00.000001000+00:00": "2026-01-01T00:00:00.000001Z",
	} {
		got, err := ParseTimelineEnd(raw)
		if err != nil || got.UTC().Format(time.RFC3339Nano) != want {
			t.Errorf("%q = %v, %v(기대 %s)", raw, got, err, want)
		}
	}
	for raw, want := range map[string]error{
		"2026-01-01T00:00:00.0000001Z":    ErrTimelineEndFraction,
		"2026-01-01T00:00:00.000000001Z":  ErrTimelineEndFraction,
		"2026-01-01T00:00:00.0000000001Z": ErrTimelineEndFraction, // time.Parse 는 이것을 정각으로 읽는다
		"2026-01-01T00:00:00.1234565Z":    ErrTimelineEndFraction,
		"2026-01-01":                      ErrTimelineEnd,
		"어제":                              ErrTimelineEnd,
		" 2026-01-01T00:00:00Z":           ErrTimelineEnd,
		"2026-01-01T00:00:00.Z":           ErrTimelineEnd,
	} {
		if _, err := ParseTimelineEnd(raw); err != want {
			t.Errorf("%q 의 거절이 %v(기대 %v)", raw, err, want)
		}
	}
	if at, err := time.Parse(time.RFC3339, "2026-01-01T00:00:00.0000000001Z"); err != nil || at.Nanosecond() != 0 {
		t.Fatalf("전제가 바뀌었다 - time.Parse 가 열째 자리를 %v · %v 로 읽는다", at, err)
	}
}

// timelineCompose 는 거른 카드의 막대 · 점만 싣는다: 거르기에 빠진 카드(읽은 장 안)는 조용히 빼고, 읽은 장 밖 카드는 수로 센다. 랜딩은 원장
// 읽기가 접는 도중 잡은 카드에 걸고(키는 줄 행 id), 카드가 없으면 센다. 보드 사람 노트는 사람 동작, 나머지는 판단이며 한 줄은 토큰을
// 가린다. 세션 · 사람 칸은 실은 막대 · 점이 가리킨 것만이다.
func TestTimelineComposeKeepsOnlyMatchedCards(t *testing.T) {
	t0 := time.Date(2026, 5, 6, 0, 0, 0, 0, time.UTC)
	at := func(s int) time.Time { return t0.Add(time.Duration(s) * time.Second) }
	end := func(s int) *time.Time { e := at(s); return &e }
	cards := []KanbanCard{{Card: board.Card{ID: "a", Title: strings.Repeat("가", 250), Column: board.ColumnRunning}},
		{Card: board.Card{ID: "b", Title: "b", Column: board.ColumnDone}}}
	readSet := map[string]bool{"a": true, "b": true, "f": true} // f 는 읽었지만 거르기에 빠졌다
	read := store.TimelineRead{
		Spans: []store.ClaimSpan{
			{Item: "a", SessionID: "s1", Start: at(10), End: end(50), EndKind: "item.finish"},
			{Item: "b", SessionID: "s2", Start: at(20)},
			{Item: "f", SessionID: "s3", Start: at(5)},                // 거르기 밖 - 조용히 뺀다
			{Item: "x", SessionID: "s4", Start: at(5)},                // 읽은 장 밖
			{Item: "y", SessionID: "s4", Start: at(5), End: end(6)},   // 읽은 장 밖
			{Item: "y", SessionID: "s5", Start: at(6), EndKind: "x"},  // 같은 카드는 한 번 센다
			{Item: "a", SessionID: "s9", Start: at(50), End: end(50)}, // 길이 0
		},
		Landings: []store.TimelineLanding{
			{RowID: 7, At: at(30), SessionID: "s1", Items: []string{"a"}}, // a 를 쥐었다
			{RowID: 8, At: at(50), SessionID: "s1"},                       // 거른 카드를 안 쥐었다
			{RowID: 9, At: at(30), SessionID: "s3"},                       // 거르기 밖 카드만 쥐었다
		},
		Judgments: []store.TimelineJudgment{
			{ID: "j1", Kind: "decision", At: at(40), Body: "fds_0123456789abcdefABCDEF0123456789 를 썼다", SessionID: "s1",
				Items: []string{"a", "b"}},
			{ID: "j2", Kind: "decision", At: at(41), Title: board.NoteTitle(board.CommentTitle), Body: "사람 댓글", Author: "acc-1",
				Via: "web", Items: []string{"b"}},
			{ID: "j3", Kind: "decision", At: at(42), Title: board.NoteTitle(board.CommentTitle), Body: "세션이 흉내 낸 노트", SessionID: "s2",
				Items: []string{"b"}},
		},
		Sessions: map[string]store.BoardSession{
			"s1": {SessionID: "s1", Found: true, MachineName: "기기1", AccountID: "acc-1", Label: "일꾼"},
			"s2": {SessionID: "s2", Found: true, Hostname: "host2"},
			"s9": {SessionID: "s9"},
			"s3": {SessionID: "s3", Found: true, AccountID: "acc-3"},
		},
	}
	accounts := map[string]board.Person{"acc-1": {ID: "acc-1", Login: "one"}, "acc-3": {ID: "acc-3", Login: "three"}}
	v := timelineCompose(cards, readSet, read, accounts)

	if len(v.Cards) != 2 || []rune(v.Cards[0].Title)[200] != '…' || len([]rune(v.Cards[0].Title)) != 201 {
		t.Fatalf("카드 %d 장 · 제목 %d 룬", len(v.Cards), len([]rune(v.Cards[0].Title)))
	}
	var spans []string
	for _, s := range v.Spans {
		spans = append(spans, s.Item+" "+s.Session)
	}
	if want := []string{"a s1", "b s2", "a s9"}; !slices.Equal(spans, want) {
		t.Fatalf("막대 %q(기대 %q - 시작 순)", spans, want)
	}
	var points []string
	for _, p := range v.Points {
		points = append(points, fmt.Sprintf("%s %s %s %s", p.Kind, p.Key, strings.Join(p.Items, ","), p.Act))
	}
	want := []string{"landing landing:7 a ", "judgment j1 a,b ", "human j2 b " + board.ActNote, "judgment j3 b "}
	if !slices.Equal(points, want) {
		t.Fatalf("점 %q(기대 %q)", points, want)
	}
	if l := v.Points[1].Line; strings.Contains(l, "0123456789abcdef") || !strings.HasPrefix(l, "fds_…") {
		t.Errorf("판단 한 줄이 토큰을 안 가렸다: %q", v.Points[1].Line)
	}
	if o := v.Omitted; o.OutsideRead != 2 || o.LandingsUnmatched != 2 || o.Spans != 0 || o.Points != 0 || o.PointCards != 0 {
		t.Errorf("생략 %+v(기대 읽은 장 밖 2 · 안 걸린 랜딩 2)", o)
	}
	var sess []string
	for _, s := range v.Sessions {
		sess = append(sess, fmt.Sprintf("%s %v %s %s %s", s.ID, s.Found, s.Machine, s.Account, s.Label))
	}
	if want := []string{"s1 true 기기1 acc-1 일꾼", "s2 true host2  ", "s9 false   "}; !slices.Equal(sess, want) {
		t.Errorf("세션 %q(기대 %q - 거르기 밖 s3 · 읽은 장 밖 s4 없음)", sess, want)
	}
	if len(v.People) != 1 || v.People[0].ID != "acc-1" {
		t.Errorf("사람 %v(기대 acc-1 하나 - s3 의 계정은 실은 것이 가리키지 않는다)", v.People)
	}
}

// 점이 표시 상한(TimelineShownMax)을 넘으면 늦은 것부터 그만큼 남기고 뺀 수 · 뺀 점의 카드 연결 수를 센다 - 남긴 것은 때 순이다. 막대는 열린
// 막대(창 끝까지 쥔 것)를 먼저 남기고 나머지는 끝 시각이 늦은 순이다 - 시작이 이른 긴 열린 막대가 짧은 막대들에 밀려 빠지지 않는다. 남긴 막대는
// 시작 순이다.
func TestTimelineComposeCapsKeepTheLatest(t *testing.T) {
	t0 := time.Date(2026, 5, 6, 0, 0, 0, 0, time.UTC)
	sec := func(i int) time.Time { return t0.Add(time.Duration(i) * time.Second) }
	end := func(i int) *time.Time { e := sec(i); return &e }
	var read store.TimelineRead
	n := TimelineShownMax + 3
	read.Spans = append(read.Spans, store.ClaimSpan{Item: "a", SessionID: "old-open", Start: sec(-1000)}) // 가장 이른 시작 - 열림
	for i := n - 2; i >= 0; i-- {                                                                         // 거꾸로 넣어도 같다
		read.Spans = append(read.Spans, store.ClaimSpan{Item: "a", SessionID: fmt.Sprint("s", i), Start: sec(i), End: end(i + 1)})
		read.Judgments = append(read.Judgments, store.TimelineJudgment{ID: fmt.Sprintf("j%05d", i), Kind: "handoff", At: sec(i),
			Body: "본문", Items: []string{"a", "b"}})
	}
	read.Judgments = append(read.Judgments, store.TimelineJudgment{ID: "j-last", Kind: "handoff", At: sec(n), Items: []string{"a"}})
	cards := []KanbanCard{{Card: board.Card{ID: "a"}}, {Card: board.Card{ID: "b"}}}
	v := timelineCompose(cards, map[string]bool{"a": true, "b": true}, read, nil)
	if len(v.Spans) != TimelineShownMax || v.Omitted.Spans != 3 || v.Spans[0].Session != "old-open" || v.Spans[1].Session != "s3" ||
		v.Spans[len(v.Spans)-1].Session != fmt.Sprint("s", n-2) {
		t.Fatalf("막대 %d · 생략 %d · 첫 %s · 둘째 %s(기대 열린 old-open 먼저, 닫힌 것은 끝이 늦은 순 - s0..s2 가 빠진다)", len(v.Spans),
			v.Omitted.Spans, v.Spans[0].Session, v.Spans[1].Session)
	}
	if len(v.Points) != TimelineShownMax || v.Omitted.Points != 3 || v.Omitted.PointCards != 6 || v.Points[0].Key != "j00003" ||
		v.Points[len(v.Points)-1].Key != "j-last" {
		t.Fatalf("점 %d · 생략 %d · 생략 연결 %d · 첫 %s", len(v.Points), v.Omitted.Points, v.Omitted.PointCards, v.Points[0].Key)
	}
}

// (점, 카드) 쌍 총수가 TimelinePointCardsMax 를 넘으면 그 앞쪽 점을 뺀다(늦은 점부터 남긴다 - 넘게 하는 점부터는 그 앞이 모두 빠진다). 경계에
// 꼭 맞으면 다 싣는다.
func TestTimelineComposeCapsPointCardPairs(t *testing.T) {
	t0 := time.Date(2026, 5, 6, 0, 0, 0, 0, time.UTC)
	ids := make([]string, 0, 200)
	cards := []KanbanCard{}
	for i := 0; i < 200; i++ {
		ids = append(ids, fmt.Sprintf("c%03d", i))
		cards = append(cards, KanbanCard{Card: board.Card{ID: ids[i]}})
	}
	read := func(points int) store.TimelineRead {
		var r store.TimelineRead
		for i := 0; i < points; i++ { // 점마다 카드 200 장 - 랜딩(세션이 쥔 카드)과 판단(링크)을 섞는다
			if i%2 == 0 {
				r.Landings = append(r.Landings, store.TimelineLanding{RowID: int64(i), At: t0.Add(time.Duration(i) * time.Second), SessionID: "s", Items: ids})
			} else {
				r.Judgments = append(r.Judgments, store.TimelineJudgment{ID: fmt.Sprintf("j%03d", i), Kind: "handoff", At: t0.Add(time.Duration(i) * time.Second),
					Items: ids})
			}
		}
		return r
	}
	fit := TimelinePointCardsMax / 200
	v := timelineCompose(cards, map[string]bool{}, read(fit), nil)
	if len(v.Points) != fit || v.Omitted.Points != 0 || v.Omitted.PointCards != 0 {
		t.Fatalf("경계에 꼭 맞는 쌍(%d)을 뺐다: 점 %d · 생략 %+v", TimelinePointCardsMax, len(v.Points), v.Omitted)
	}
	v = timelineCompose(cards, map[string]bool{}, read(fit+3), nil)
	pairs := 0
	for _, p := range v.Points {
		pairs += len(p.Items)
	}
	if len(v.Points) != fit || pairs > TimelinePointCardsMax || v.Omitted.Points != 3 || v.Omitted.PointCards != 600 ||
		!v.Points[0].At.Equal(t0.Add(3*time.Second)) {
		t.Fatalf("쌍 상한: 점 %d · 쌍 %d · 생략 %+v · 첫 %v", len(v.Points), pairs, v.Omitted, v.Points[0].At)
	}
}

// 랜딩 점의 근거는 ok 로 닫힌 줄 행이다(세션이 보낸 보고의 mode 가 아니다): 레인을 회수당한 세션 a 가 카드를 쥔 채 ok 를 보고하면 laneNotMine
// 갈래라(reclaimed) 줄 행은 force 그대로이고 점이 없다 - 두 보고 모두 mode ok 인 lane.report 이벤트를 남기지만 점은 실제로 ok 로 닫은 b 의 것
// 하나다(실제 Land · ReleaseLaneRow · LandReport 길).
func TestTimelineLandingIsTheOKClosedLaneRowNotTheReport(t *testing.T) {
	s, st := newSvc(t)
	a, b := twoSessions(t, s)
	addItem(t, s, "p", "x", nil, nil)
	addItem(t, s, "p", "y", nil, nil)
	claimed(t, s, "p", a, "x")
	claimed(t, s, "p", b, "y")

	mine, err := s.Land(ctx(), LandInput{Project: "p", SessionID: a})
	if err != nil || mine.State != "turn" {
		t.Fatalf("a 의 줄 서기: %+v · %v", mine, err)
	}
	if _, err := s.ReleaseLaneRow(ctx(), "p", mine.RowID, "operator", "응답이 없어 사람이 회수한다"); err != nil {
		t.Fatalf("회수: %v", err)
	}
	if rep, err := s.LandReport(ctx(), LandReportInput{Project: "p", SessionID: a, Kind: model.LandingLeftOK}); err != nil || rep.State != "reclaimed" {
		t.Fatalf("회수당한 a 의 ok 보고 = %+v · %v(기대 reclaimed)", rep, err)
	}
	theirs, err := s.Land(ctx(), LandInput{Project: "p", SessionID: b})
	if err != nil || theirs.State != "turn" {
		t.Fatalf("b 의 줄 서기: %+v · %v", theirs, err)
	}
	if rep, err := s.LandReport(ctx(), LandReportInput{Project: "p", SessionID: b, Kind: model.LandingLeftOK}); err != nil || rep.State != "released" {
		t.Fatalf("b 의 ok 보고 = %+v · %v", rep, err)
	}
	if n := countRows(t, st, `SELECT count(*) FROM event WHERE kind = 'lane.report' AND payload LIKE '%"mode":"ok"%'`); n != 2 {
		t.Fatalf("mode ok 인 랜딩 보고 이벤트가 %d 건이다(기대 2 - 둘 다 보고는 남는다)", n)
	}

	v, err := s.Timeline(ctx(), TimelineInput{Filter: board.Filter{Project: "p"}, Span: time.Hour})
	if err != nil {
		t.Fatal(err)
	}
	var lands []string
	for _, p := range v.Points {
		if p.Kind == TimelinePointLanding {
			lands = append(lands, p.Session+" "+strings.Join(p.Items, ","))
		}
	}
	if want := []string{b + " y"}; !slices.Equal(lands, want) || v.Omitted.LandingsUnmatched != 0 || len(v.Failures) != 0 {
		t.Fatalf("랜딩 점 %q · 생략 %+v · 실패 %v(기대 %q - 회수당한 a 의 ok 보고는 점이 아니다)", lands, v.Omitted, v.Failures, want)
	}
}
