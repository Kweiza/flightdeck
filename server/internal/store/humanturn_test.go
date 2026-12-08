package store

import (
	"database/sql"
	"testing"
	"time"
)

// TestHumanTurnChain 은 사람 차례 시각 사슬(HumanTurnStamps.TurnAt · BackAt - 쓰는 쪽 이동과 읽는 쪽 칸반이 같이 쓴다)을 표로 잰다:
// 쓰는 고리만 해석하고, 기록 없음은 조용히 · 못 읽음 · 지금 뒤는 unknown 을 세우고 다음 고리로, 생성 앞은 옛 카드의 것이라 조용히
// 다음 고리로, 쓴 동작 고리의 at_unknown 표지는 잇는다.
func TestHumanTurnChain(t *testing.T) {
	born := time.Date(2026, 3, 1, 0, 0, 0, 0, time.UTC)
	now := born.Add(48 * time.Hour)
	entry, act := born.Add(time.Hour), born.Add(2*time.Hour)
	at := func(t time.Time) sql.NullString { return sql.NullString{String: fmtTime(t), Valid: true} }
	raw := func(s string) sql.NullString { return sql.NullString{String: s, Valid: true} }
	future := raw("2099-01-01T00:00:00.000000Z")
	early := at(born.Add(-time.Hour))
	type want struct {
		turn    time.Time // 영 시각 = 없음
		turnUnk bool
		back    time.Time
		backUnk bool
	}
	cases := []struct {
		name string
		st   HumanTurnStamps
		w    want
	}{
		{"기록 없음", HumanTurnStamps{}, want{time.Time{}, false, born, false}},
		{"둘 다 성함", HumanTurnStamps{Entry: at(entry), Act: at(act)}, want{entry, false, act, false}},
		{"진입만 성함", HumanTurnStamps{Entry: at(entry)}, want{entry, false, entry, false}},
		{"동작만 성함", HumanTurnStamps{Act: at(act)}, want{time.Time{}, false, act, false}},
		// 동작이 성하면 진입은 해석하지 않는다 - 망가진 진입이 돌아간 카드를 「모름」으로 만들지 않는다.
		{"동작 성함 · 진입 망가짐", HumanTurnStamps{Entry: raw("망가짐"), Act: at(act)}, want{time.Time{}, true, act, false}},
		{"동작 성함 · 진입 빈 글", HumanTurnStamps{Entry: raw(""), Act: at(act)}, want{time.Time{}, true, act, false}},
		{"동작 망가짐 · 진입 성함", HumanTurnStamps{Entry: at(entry), Act: raw("어제쯤")}, want{entry, false, entry, true}},
		{"동작 빈 글 · 진입 망가짐", HumanTurnStamps{Entry: raw("2026-13-45T99:00:00Z"), Act: raw("")}, want{time.Time{}, true, born, true}},
		{"진입만 망가짐", HumanTurnStamps{Entry: raw("망가짐")}, want{time.Time{}, true, born, true}},
		// 지금 뒤(2099)는 아직 오지 않은 때다 - 채택하지 않고 다음 하한으로 간다.
		{"동작 2099", HumanTurnStamps{Entry: at(entry), Act: future}, want{entry, false, entry, true}},
		{"진입 2099", HumanTurnStamps{Entry: future}, want{time.Time{}, true, born, true}},
		// 생성 앞은 같은 좌표 옛 카드의 기록이다 - 「없음」으로 다음 고리로 간다(남의 시각을 채택하지 않는다).
		{"동작 생성 앞", HumanTurnStamps{Entry: at(entry), Act: early}, want{entry, false, entry, false}},
		{"진입 생성 앞", HumanTurnStamps{Entry: early}, want{time.Time{}, false, born, false}},
		{"경계: 생성 시각 그대로", HumanTurnStamps{Entry: at(born)}, want{born, false, born, false}},
		{"경계: 지금 그대로", HumanTurnStamps{Act: at(now)}, want{time.Time{}, false, now, false}},
		// 이동이 하한을 싣고 남긴 동작(at_unknown)을 쓰면 「모름」을 잇는다. 쓰지 않으면(할 일 - 진입만 본다) 잇지 않는다.
		{"표지 단 동작", HumanTurnStamps{Entry: at(entry), Act: at(act), ActAtUnknown: true}, want{entry, false, act, true}},
		{"표지 단 동작이 2099", HumanTurnStamps{Entry: at(entry), Act: future, ActAtUnknown: true}, want{entry, false, entry, true}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			turn, turnUnk := c.st.TurnAt(born, now)
			if !turn.Equal(c.w.turn) || turnUnk != c.w.turnUnk {
				t.Errorf("TurnAt = %v · unknown %v - %v · %v 여야 한다", turn, turnUnk, c.w.turn, c.w.turnUnk)
			}
			back, backUnk := c.st.BackAt(born, now)
			if !back.Equal(c.w.back) || backUnk != c.w.backUnk {
				t.Errorf("BackAt = %v · unknown %v - %v · %v 여야 한다", back, backUnk, c.w.back, c.w.backUnk)
			}
		})
	}
}

// TestAtUnknownMarked 는 동작 기록 payload 의 at_unknown 표지 읽기를 잰다: JSON 불리언 true 만이 아니라 false 가 아닌 모든 꼴(남이 쓴
// 문자열 · null · 못 읽은 payload)을 「모름」으로 본다 - 「앎」으로 접지 않는다.
func TestAtUnknownMarked(t *testing.T) {
	for payload, want := range map[string]bool{
		`{"item":"a","tx":"committed"}`:                     false,
		`{"item":"a","at_unknown":false}`:                   false,
		`{"item":"a","at_unknown":true}`:                    true,
		`{"item":"a","at_unknown":"true"}`:                  true,
		`{"item":"a","at_unknown":null}`:                    true,
		`{"item":"a","nested":{"at_unknown":true}}`:         false,
		`{"item":"a","at_unknown":true`:                     true,
		`{"item":"a","mode":"done","judgment":"","tx":"x"}`: false,
	} {
		if got := atUnknownMarked(payload); got != want {
			t.Errorf("atUnknownMarked(%s) = %v - %v 여야 한다", payload, got, want)
		}
	}
}
