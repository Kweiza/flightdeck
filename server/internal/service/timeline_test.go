package service

import (
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/kweiza/flightdeck/internal/board"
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

// timelineCompose 는 거른 카드의 막대 · 점만 싣는다: 거르기에 빠진 카드(읽은 장 안)는 조용히 빼고, 읽은 장 밖 카드는 수로 센다. 랜딩은 그
// 시각 그 세션이 쥔 거른 카드에 걸고(반열림 - 구간 끝 시각의 랜딩은 안 걸린다), 없으면 센다. 보드 사람 노트는 사람 동작, 나머지는 판단이며
// 한 줄은 토큰을 가린다. 세션 · 사람 칸은 실은 막대 · 점이 가리킨 것만이다.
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
			{EventID: 7, At: at(30), SessionID: "s1"}, // a 를 쥐었다
			{EventID: 8, At: at(50), SessionID: "s1"}, // 끝 시각 - 이미 비었다
			{EventID: 9, At: at(30), SessionID: "s3"}, // 거르기 밖 카드만 쥐었다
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
	if o := v.Omitted; o.OutsideRead != 2 || o.LandingsUnmatched != 2 || o.Spans != 0 || o.Points != 0 {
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

// 막대 · 점이 표시 상한(TimelineShownMax)을 넘으면 늦은 것부터 그만큼 남기고 뺀 수를 센다 - 남긴 것은 때 순이다.
func TestTimelineComposeCapsKeepTheLatest(t *testing.T) {
	t0 := time.Date(2026, 5, 6, 0, 0, 0, 0, time.UTC)
	var read store.TimelineRead
	n := TimelineShownMax + 3
	for i := n - 1; i >= 0; i-- { // 거꾸로 넣어도 때 순으로 남긴다
		read.Spans = append(read.Spans, store.ClaimSpan{Item: "a", SessionID: fmt.Sprint("s", i), Start: t0.Add(time.Duration(i) * time.Second)})
		read.Judgments = append(read.Judgments, store.TimelineJudgment{ID: fmt.Sprintf("j%05d", i), Kind: "handoff", At: t0.Add(time.Duration(i) * time.Second),
			Body: "본문", Items: []string{"a"}})
	}
	v := timelineCompose([]KanbanCard{{Card: board.Card{ID: "a"}}}, map[string]bool{"a": true}, read, nil)
	if len(v.Spans) != TimelineShownMax || v.Omitted.Spans != 3 || !v.Spans[0].Start.Equal(t0.Add(3*time.Second)) ||
		!v.Spans[len(v.Spans)-1].Start.Equal(t0.Add(time.Duration(n-1)*time.Second)) {
		t.Fatalf("막대 %d · 생략 %d · 첫 %v", len(v.Spans), v.Omitted.Spans, v.Spans[0].Start)
	}
	if len(v.Points) != TimelineShownMax || v.Omitted.Points != 3 || v.Points[0].Key != "j00003" {
		t.Fatalf("점 %d · 생략 %d · 첫 %s", len(v.Points), v.Omitted.Points, v.Points[0].Key)
	}
}
