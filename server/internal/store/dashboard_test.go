package store

import (
	"context"
	"slices"
	"strconv"
	"testing"
)

// 대시보드 원장 읽기(store.Dashboard)를 잰다: 타임라인과 같은 랜딩 · 판단 본체 + 사람 차례 진입.

// 진입은 이 프로젝트 · 창 [100s, 200s) 안 · 거른 카드의 것만 id 순이다. 남의 프로젝트의 같은 이름 카드 · 창 앞 · 창 끝(반열림) · 거른 카드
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
		if want := []string{"a@100", "b@150"}; !slices.Equal(turns, want) {
			t.Fatalf("진입 %v - 기대 %v", turns, want)
		}
		if got.Turns[0].ID >= got.Turns[1].ID {
			t.Errorf("진입이 id 순이 아니다: %+v", got.Turns)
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
