package store

import (
	"database/sql"
	"testing"
	"time"

	"github.com/kweiza/flightdeck/internal/judge"
)

// 셋째 읽기(넘기기)의 조합 표(PG 없음): 경계 기록 r 이 차례 · 물은 세션 · 세대를 정하고, 넘기기는 r 뒤 · 같은 차례 · 온전한 꼴일 때만 물은
// 세션 · 세대 · 갈래를 덮는다. 이동 경계의 asker_handed 는 그 갈래를 잇는다. r 이 이 카드의 것이 아니면 넘기기도 안 본다.
func TestAskedTurnFromHandoffCombos(t *testing.T) {
	born := time.Date(2026, 12, 11, 9, 0, 0, 0, time.UTC)
	at := "2026-12-11T09:30:00.000000Z"
	rec := func(id int64, payload string) turnRecord {
		return turnRecord{id: sql.NullInt64{Int64: id, Valid: true}, at: sql.NullString{String: at, Valid: true},
			payload: sql.NullString{String: payload, Valid: true}}
	}
	none := turnRecord{}
	const askerA = `{"session":"s-a","machine":"m","cc":"cc-a"}`
	const askerB = `{"session":"s-b","machine":"m2","cc":"cc-b"}`
	entry := rec(10, `{"item":"c","asker":`+askerA+`}`)
	handoff := func(id int64, turn string, via string) turnRecord {
		return rec(id, `{"item":"c","turn":`+turn+`,"asker":`+askerB+`,"via":"`+via+`"}`)
	}
	type want struct {
		origin, mark int64
		session      string
		known        bool
		handed       string
	}
	for _, c := range []struct {
		name                      string
		entry, boundary, handoffR turnRecord
		born                      time.Time
		want                      want
	}{
		{"진입만", entry, none, none, born, want{10, 10, "s-a", true, ""}},
		{"넘기기가 덮는다", entry, none, handoff(12, "10", judge.HandedBoard), born, want{10, 12, "s-b", true, judge.HandedBoard}},
		{"pick 갈래", entry, none, handoff(12, "10", judge.HandedPick), born, want{10, 12, "s-b", true, judge.HandedPick}},
		{"넘기기가 경계 앞이면 안 덮는다", entry, rec(13, `{"item":"c","carried_turn":10,"asker":`+askerA+`}`),
			handoff(12, "10", judge.HandedBoard), born, want{10, 13, "s-a", true, ""}},
		{"경계 뒤 넘기기는 이은 차례로 잰다", entry, rec(13, `{"item":"c","carried_turn":10,"asker":`+askerA+`}`),
			handoff(14, "10", judge.HandedBoard), born, want{10, 14, "s-b", true, judge.HandedBoard}},
		{"경계가 넘겨받은 갈래를 잇는다", entry, rec(13, `{"item":"c","carried_turn":10,"asker":`+askerB+`,"asker_handed":"board"}`),
			none, born, want{10, 13, "s-b", true, judge.HandedBoard}},
		{"경계의 모르는 갈래는 빈 글", entry, rec(13, `{"item":"c","carried_turn":10,"asker":`+askerB+`,"asker_handed":"x"}`),
			none, born, want{10, 13, "s-b", true, ""}},
		{"물은 세션 없음 경계는 갈래를 안 싣는다", entry, rec(13, `{"item":"c","carried_turn":10,"asker":null,"asker_handed":"board"}`),
			none, born, want{10, 13, "", true, ""}},
		{"차례 다름", entry, none, handoff(12, "9", judge.HandedBoard), born, want{10, 10, "s-a", true, ""}},
		{"차례 못 읽음", entry, none, handoff(12, `"10"`, judge.HandedBoard), born, want{10, 10, "s-a", true, ""}},
		{"갈래 모름", entry, none, handoff(12, "10", "x"), born, want{10, 10, "s-a", true, ""}},
		{"받을 대화 null", entry, none, rec(12, `{"item":"c","turn":10,"asker":null,"via":"board"}`), born, want{10, 10, "s-a", true, ""}},
		{"받을 대화 칸 빔", entry, none, rec(12, `{"item":"c","turn":10,"asker":{"session":"s-b","machine":"m2"},"via":"board"}`), born,
			want{10, 10, "s-a", true, ""}},
		{"payload 못 읽음", entry, none, rec(12, `{`), born, want{10, 10, "s-a", true, ""}},
		{"이 카드의 기록이 아님(RecordOfCard)", entry, none, handoff(12, "10", judge.HandedBoard), born.Add(time.Hour), want{}},
		{"진입 없음", none, none, handoff(12, "10", judge.HandedBoard), born, want{}},
		{"옛 기록 진입(asker 칸 없음)도 넘기면 정해진다", rec(10, `{"item":"c"}`), none, handoff(12, "10", judge.HandedBoard), born,
			want{10, 12, "s-b", true, judge.HandedBoard}},
	} {
		got := askedTurnFrom(c.entry, c.boundary, c.handoffR, c.born)
		session := ""
		if got.Asker != nil {
			session = got.Asker.Session
		}
		g := want{got.Origin, got.Mark, session, got.Known, got.Handed}
		if g != c.want {
			t.Errorf("%s: %+v, want %+v", c.name, g, c.want)
		}
	}
}
