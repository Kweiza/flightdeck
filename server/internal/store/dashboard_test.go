package store

import (
	"context"
	"database/sql"
	"maps"
	"slices"
	"strconv"
	"testing"
)

// 대시보드 원장 읽기(store.Dashboard)를 잰다: 타임라인과 같은 랜딩 · 판단 본체 + 사람 차례 진입.

// 진입은 이 프로젝트 · 창 [100s, 200s) 안 · 거른 카드의 것만이다(차례는 서비스가 다시 센다 - 여기는 집합으로 잰다). 남의 프로젝트의 같은 이름 카드 · 창 앞 · 창 끝(반열림) · 거른 카드
// 밖 · 다른 종류(사람 동작)는 안 든다. 랜딩 · 판단은 타임라인 읽기와 같은 값이다(같은 본체).
func TestDashboardReadsTurnsOfOneProject(t *testing.T) {
	onLedger(t, func(t *testing.T, s *Store) {
		ctx := context.Background()
		f := newTimelineFixture(t, s)
		f.event(t, 10, "p", "s1", "item.claim", `{"item":"a"}`)
		f.landing(t, 120, "p", "s1", "ok")
		f.judgment(t, 110, "p", "j1", "decision", "결정", "본문", "/a")
		f.event(t, 99, "p", "", EventItemHumanTurn, `{"item":"a","tx":"committed"}`)  // 창 앞
		f.event(t, 100, "p", "", EventItemHumanTurn, `{"item":"a","tx":"committed"}`) // 창 시작 - 든다
		f.event(t, 150, "p", "", EventItemHumanTurn, `{"item":"b","tx":"committed"}`)
		f.event(t, 151, "p", "", EventItemHumanTurn, `{"item":"z","tx":"committed"}`) // 거른 카드 밖
		f.event(t, 152, "q", "", EventItemHumanTurn, `{"item":"a","tx":"committed"}`) // 남의 프로젝트
		f.event(t, 153, "p", "", EventItemHumanAct, `{"item":"a","tx":"committed"}`)  // 다른 종류
		f.event(t, 200, "p", "", EventItemHumanTurn, `{"item":"a","tx":"committed"}`) // 창 끝(반열림)
		in := TimelineQuery{Project: "p", Items: []string{"a", "b", "c"}, Start: f.at(100), End: f.at(200)}
		got, err := s.Dashboard(ctx, in)
		if err != nil || got.TurnsErr != nil || got.SpansErr != nil || got.JudgmentsErr != nil {
			t.Fatalf("대시보드 = %v · %v · %v · %v", err, got.TurnsErr, got.SpansErr, got.JudgmentsErr)
		}
		var turns []string
		for _, e := range got.Turns {
			turns = append(turns, e.Item+"@"+strconv.Itoa(int(e.At.Sub(f.t0).Seconds())))
		}
		slices.Sort(turns)
		if want := []string{"a@100", "b@150"}; !slices.Equal(turns, want) {
			t.Fatalf("진입 %v - 기대 %v", turns, want)
		}
		tl, err := s.Timeline(ctx, in)
		if err != nil {
			t.Fatal(err)
		}
		if len(got.Landings) != 1 || !slices.Equal(got.Landings[0].Items, []string{"a"}) || len(tl.Landings) != 1 ||
			tl.Landings[0].RowID != got.Landings[0].RowID || len(got.Judgments) != 1 || got.Judgments[0].ID != tl.Judgments[0].ID {
			t.Errorf("랜딩 · 판단이 타임라인 읽기와 다르다: %+v · %+v / %+v · %+v", got.Landings, got.Judgments, tl.Landings, tl.Judgments)
		}
		if got.Sessions != nil {
			t.Errorf("대시보드가 세션 행을 읽었다: %v", got.Sessions)
		}
	})
}

// 진입 축은 그 축만 실패한다: 상한을 넘거나 항목을 못 읽는 진입 행이 있으면 TurnsErr(Turns nil)이고 랜딩 · 판단은 선다. 거른 카드 밖 행이라도
// 항목을 못 읽으면 실패다(어느 카드의 진입인지 모른다). 기간 끝이 원장 표기로 정확하지 않으면 질의 전에 거절한다.
func TestDashboardTurnsAxisFailsAlone(t *testing.T) {
	onLedger(t, func(t *testing.T, s *Store) {
		ctx := context.Background()
		f := newTimelineFixture(t, s)
		f.judgment(t, 110, "p", "j1", "decision", "결정", "본문", "/a")
		f.event(t, 120, "p", "", EventItemHumanTurn, `{"item":"a","tx":"committed"}`)
		f.event(t, 121, "p", "", EventItemHumanTurn, `{"item":"b","tx":"committed"}`)
		in := TimelineQuery{Project: "p", Items: []string{"a"}, Start: f.at(100), End: f.at(200)}

		was := DashboardTurnRows
		DashboardTurnRows = 1
		got, err := s.Dashboard(ctx, in)
		DashboardTurnRows = was
		if err != nil || got.TurnsErr == nil || got.Turns != nil || got.JudgmentsErr != nil || len(got.Judgments) != 1 {
			t.Fatalf("상한 1 = %v · %v · %+v - 진입 축만 실패여야 한다", err, got.TurnsErr, got.Turns)
		}
		DashboardTurnRows = 2 // 행 둘이 상한과 같으면 선다(넘을 때만 실패)
		got, err = s.Dashboard(ctx, in)
		DashboardTurnRows = was
		if err != nil || got.TurnsErr != nil || len(got.Turns) != 1 {
			t.Fatalf("상한 2 = %v · %v · %+v", err, got.TurnsErr, got.Turns)
		}

		// JSON 이 아닌 진입 행은 원장에 못 선다(event_human_turn_by_item 의 식이 넣을 때 payload 를 json 으로 읽는다) - 항목 없는 꼴로 잰다.
		f.event(t, 130, "p", "", EventItemHumanTurn, `{"items":["a"],"tx":"committed"}`)
		got, err = s.Dashboard(ctx, in)
		if err != nil || got.TurnsErr == nil || got.Turns != nil || got.JudgmentsErr != nil {
			t.Fatalf("못 읽는 진입 = %v · %v · %+v - 진입 축 실패여야 한다", err, got.TurnsErr, got.Turns)
		}

		bad := in
		bad.End = bad.End.Add(1) // 나노초 - 원장 표기로 정확하지 않다
		if _, err := s.Dashboard(ctx, bad); err == nil {
			t.Fatal("정확하지 않은 기간 끝을 받았다")
		}
	})
}

// P3: 구간을 랜딩 잡기에만 쓰는 읽기(FoldOnlyWithLandings - 대시보드)는 기간 안 ok 랜딩 행이 0 이면 선점 이력을 접지 않는다 - 창 앞 이력이 상한을
// 넘어도 랜딩은 0(실패 아님)이다. 타임라인 읽기(0 값)는 그대로 접고 상한에서 구간 축이 실패하지만, 랜딩 행 0 을 읽었으므로 랜딩만의 실패
// (LandingsErr)는 없다. 랜딩 행이 있으면 둘 다 접고 둘 다 실패다(잡을 수 없는 랜딩을 0 으로 세지 않는다).
func TestDashboardSkipsTheFoldWithoutLandings(t *testing.T) {
	onLedger(t, func(t *testing.T, s *Store) {
		ctx := context.Background()
		f := newTimelineFixture(t, s)
		f.event(t, 10, "p", "s1", "item.claim", `{"item":"a"}`) // 창 앞 이력 둘 - 상한 1 을 넘는다
		f.event(t, 20, "p", "s2", "item.claim", `{"item":"b"}`)
		f.judgment(t, 110, "p", "j1", "decision", "결정", "본문", "/a")
		in := TimelineQuery{Project: "p", Items: []string{"a", "b"}, Start: f.at(100), End: f.at(200)}
		was := TimelineSeedRows
		TimelineSeedRows = 1
		defer func() { TimelineSeedRows = was }()

		dash := in
		dash.FoldOnlyWithLandings = true
		got, err := s.Dashboard(ctx, dash)
		if err != nil || got.SpansErr != nil || got.LandingsErr != nil || got.Spans != nil || got.Landings != nil || len(got.Judgments) != 1 {
			t.Fatalf("랜딩 0 · 접기 건너뜀 = %v · 구간 %v · 랜딩 %v · %+v - 실패 없이 랜딩 0 이어야 한다", err, got.SpansErr, got.LandingsErr, got.Spans)
		}
		tl, err := s.Timeline(ctx, in)
		if err != nil || tl.SpansErr == nil || tl.LandingsErr != nil {
			t.Fatalf("타임라인 = %v · 구간 %v · 랜딩 %v - 늘 접어 상한에서 구간 축이 실패하고 랜딩(행 0)은 실패가 아니다", err, tl.SpansErr, tl.LandingsErr)
		}
		folded, err := s.Dashboard(ctx, in) // 끝남이 잘린 대시보드(구간이 필요하다)도 타임라인과 같다
		if err != nil || folded.SpansErr == nil || folded.LandingsErr != nil {
			t.Fatalf("늘 접는 대시보드 = %v · %v · %v", err, folded.SpansErr, folded.LandingsErr)
		}

		f.landing(t, 120, "p", "s1", "ok")
		got, err = s.Dashboard(ctx, dash)
		if err != nil || got.SpansErr == nil || got.LandingsErr == nil || got.Landings != nil {
			t.Fatalf("랜딩 행 하나 = %v · 구간 %v · 랜딩 %v - 접어야 하고 상한에서 둘 다 실패여야 한다", err, got.SpansErr, got.LandingsErr)
		}
		TimelineSeedRows = was
		got, err = s.Dashboard(ctx, dash)
		if err != nil || got.SpansErr != nil || got.LandingsErr != nil || len(got.Landings) != 1 || !slices.Equal(got.Landings[0].Items, []string{"a"}) {
			t.Fatalf("상한 안 = %v · %+v - 랜딩 하나가 a 에 걸려야 한다", err, got.Landings)
		}
	})
}

// 칸반의 사람 차례 시각(readLastHumanTurns)은 카드마다 그 프로젝트 · 그 카드의 가장 늦은 진입과, 그 진입 **뒤**(id 순 - 진입이 없으면
// 처음부터)의 가장 늦은 사람 동작이다(남의 프로젝트는 안 든다, 두 기록이 다 없는 카드는 키가 없다 - humanTurnOf 와 같은 규칙). 질의 수는
// 카드 수가 아니라 묶음(boardLinkBatch) 수다 - 카드가 늘어도 묶음 하나면 질의 하나다.
func TestLastHumanTurnsPerCardInOneQuery(t *testing.T) {
	onLedger(t, func(t *testing.T, s *Store) {
		ctx := context.Background()
		f := newTimelineFixture(t, s)
		f.event(t, 100, "p", "", EventItemHumanTurn, `{"item":"a","tx":"committed"}`)
		f.event(t, 150, "p", "", EventItemHumanAct, `{"item":"a","tx":"committed"}`)  // a 의 지난 차례 동작 - 마지막 진입 앞이라 안 든다
		f.event(t, 300, "p", "", EventItemHumanTurn, `{"item":"a","tx":"committed"}`) // a 의 마지막
		f.event(t, 200, "p", "", EventItemHumanTurn, `{"item":"b","tx":"committed"}`)
		f.event(t, 400, "q", "", EventItemHumanTurn, `{"item":"b","tx":"committed"}`) // 남의 프로젝트
		f.event(t, 500, "p", "", EventItemHumanAct, `{"item":"b","tx":"committed"}`)  // b 의 진입 뒤 동작
		f.event(t, 550, "p", "", EventItemHumanAct, `{"item":"b","tx":"committed"}`)  // b 의 마지막 동작
		f.event(t, 600, "q", "", EventItemHumanAct, `{"item":"b","tx":"committed"}`)  // 남의 프로젝트
		f.event(t, 700, "p", "", EventItemHumanAct, `{"item":"d","tx":"committed"}`)  // 진입 없이 동작만
		sec := func(ns sql.NullString) int {
			if !ns.Valid {
				return -1
			}
			at, err := parseTime(ns.String)
			if err != nil {
				t.Fatalf("시각 원문 %q: %v", ns.String, err)
			}
			return int(at.Sub(f.t0).Seconds())
		}
		read := func(ids []string) (map[string][2]int, int) {
			t.Helper()
			var got map[string][2]int
			qc := &queryCounter{}
			if err := s.ReadTx(ctx, func(q Reader) error {
				qc.Reader = q
				m, err := readLastHumanTurns(ctx, qc, "p", ids)
				got = map[string][2]int{}
				for k, v := range m {
					got[k] = [2]int{sec(v.Entry), sec(v.Act)}
				}
				return err
			}); err != nil {
				t.Fatal(err)
			}
			return got, qc.n
		}
		few, n1 := read([]string{"a", "b", "c", "d"})
		if want := map[string][2]int{"a": {300, -1}, "b": {200, 550}, "d": {-1, 700}}; !maps.Equal(few, want) {
			t.Fatalf("(진입, 동작) = %v - %v 여야 한다(-1 은 기록 없음)", few, want)
		}
		many := []string{"a", "b", "d"}
		for i := range 60 {
			many = append(many, "n"+strconv.Itoa(i))
		}
		got, n2 := read(many)
		if len(got) != 3 || n1 != 1 || n2 != 1 {
			t.Fatalf("카드 4 → 63 장: 질의 %d → %d, 값 %v - 둘 다 질의 하나여야 한다", n1, n2, got)
		}
		defer func(b int) { boardLinkBatch = b }(boardLinkBatch)
		boardLinkBatch = 25
		if got, n := read(many); len(got) != 3 || n != 3 {
			t.Fatalf("묶음 25 에 카드 63 장 = 질의 %d, 값 %v - 질의 셋이어야 한다", n, got)
		}
		if _, n := read(nil); n != 0 {
			t.Fatalf("사람 차례 카드가 없는데 질의 %d 번", n)
		}
		// 있는 기록의 빈 · 망가진 시각은 축 오류가 아니라 그 카드의 원문이다(해석은 사슬이 카드마다 한다 - 남의 카드 a 는 그대로 선다).
		// 빈 글은 기록 부재(SQL NULL - 위 a 의 동작 · d 의 진입)와 다르게 실린다. 동작의 at_unknown 표지는 그 행의 payload 에서 읽는다.
		pgExec(t, s, `INSERT INTO event (at, project, kind, payload) VALUES ('망가짐', 'p', ?, '{"item":"e","tx":"committed"}')`, EventItemHumanTurn)
		pgExec(t, s, `INSERT INTO event (at, project, kind, payload) VALUES ('', 'p', ?, '{"item":"e","tx":"committed","at_unknown":true}')`, EventItemHumanAct)
		var m map[string]HumanTurnStamps
		if err := s.ReadTx(ctx, func(q Reader) (err error) { m, err = readLastHumanTurns(ctx, q, "p", []string{"a", "e"}); return err }); err != nil {
			t.Fatalf("망가진 시각의 카드가 있는 묶음 = %v - 축 오류가 아니어야 한다", err)
		}
		if e := m["e"]; e != (HumanTurnStamps{Entry: sql.NullString{String: "망가짐", Valid: true}, Act: sql.NullString{String: "", Valid: true}, ActAtUnknown: true}) {
			t.Errorf("e 의 원문 = %+v - 진입 「망가짐」 · 동작 빈 글(NULL 아님) · at_unknown 표지", e)
		}
		if a := m["a"]; sec(a.Entry) != 300 || a.Act.Valid || a.ActAtUnknown {
			t.Errorf("a 의 원문 = %+v - 망가진 남의 카드와 무관하게 진입 300 · 동작 없음", a)
		}
	})
}
