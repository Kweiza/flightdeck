package main

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/kweiza/flightdeck/internal/model"
	"github.com/kweiza/flightdeck/internal/store"
)

// cardsFor 는 이 (machine, worktree) 의 카드를 **서버가 실제로 갖게 된 것**에서 센다.
//
// ★ 렌더된 배너로 세지 않는다. 배너 문자열로 단정하면 판정기가 도는 순간 전제도 함께 통과하는 순환 전제가 된다.
func cardsFor(t *testing.T, h *harness, machine, worktree string) []model.Session {
	t.Helper()
	all, err := h.st.ListSessions(context.Background(), h.project)
	if err != nil {
		t.Fatalf("세션 전수 조회 실패: %v", err)
	}
	var out []model.Session
	for _, s := range all {
		if s.MachineID == machine && s.Worktree == worktree {
			out = append(out, s)
		}
	}
	return out
}

// clearEndPayload 는 cc 의 대화가 /clear 로 끝날 때 플랫폼이 주는 SessionEnd stdin 이다.
func clearEndPayload(t *testing.T, cc, cwd string) string {
	t.Helper()
	buf, err := json.Marshal(map[string]any{"session_id": cc, "cwd": cwd, "hook_event_name": "SessionEnd", "reason": "clear"})
	if err != nil {
		t.Fatal(err)
	}
	return string(buf)
}

// ★ /clear 는 언제나 새 카드다(설계 「/clear 는 새 카드」) - 옛 대화의 카드가 든 것(선점 · 레인 · 줄 행)은 옛 카드에 그대로 남고 새 대화의
// 카드로 넘어가지 않는다. 그리고 「보유물이 남는다」와 「카드가 열린 채 남는다」는 다르다: SessionEnd(clear)의 닫기 관문은 선점만 보므로
// 선점을 든 카드는 열린 채 남고, 레인 · 줄 행만 든 카드는 닫히되 그 행은 닫힌 카드에 남는다. 표의 줄마다 행으로 단정한다.
//
// /clear 를 실제 훅 둘로 흉내낸다: 새 cc 의 SessionStart, 그리고 옛 cc 의 SessionEnd(clear).
func TestClearOpensNewCardAndLeavesWhatTheOldCardHolds(t *testing.T) {
	cases := []struct {
		name     string
		hold     func(t *testing.T, h *harness, card string)
		wantOpen bool // 옛 카드가 열린 채 남는가
		lanes    int  // 옛 카드에 남은 살아 있는 레인
		queue    int  // 옛 카드에 남은 살아 있는 줄 행
		claims   int  // 옛 카드에 남은 살아 있는 선점
	}{
		{name: "선점", wantOpen: true, claims: 1, hold: func(t *testing.T, h *harness, card string) {
			ctx := context.Background()
			if err := h.st.AddItem(ctx, model.Item{Project: h.project, ID: "clear-held", Title: "t", Body: "b", CreatedAt: time.Now()}); err != nil {
				t.Fatal(err)
			}
			if _, err := h.st.ClaimItem(ctx, h.project, "clear-held", card, time.Time{}); err != nil {
				t.Fatal(err)
			}
		}},
		{name: "레인만", wantOpen: false, lanes: 1, hold: func(t *testing.T, h *harness, card string) {
			if _, err := h.st.AcquireResource(context.Background(), h.project, "lane", store.Holder{SessionID: card}, time.Now()); err != nil {
				t.Fatal(err)
			}
		}},
		{name: "줄 행만", wantOpen: false, queue: 1, hold: func(t *testing.T, h *harness, card string) {
			if err := h.st.Tx(context.Background(), func(tx *store.Tx) error {
				_, err := tx.EnqueueLanding(h.project, card, []string{"lane"}, time.Now())
				return err
			}); err != nil {
				t.Fatal(err)
			}
		}},
		{name: "빈 카드", wantOpen: false, hold: func(*testing.T, *harness, string) {}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			h := newHarness(t)
			ctx := context.Background()
			cwd := t.TempDir()
			app := newApp(envOf(h.env), quietLogger(), cwd, strings.NewReader(""))
			wt := app.proj.Worktree

			if code, out := h.run(sessionStartPayload("cc-old", cwd), "hook", "session-start"); code != 0 {
				t.Fatalf("첫 SessionStart 훅 종료코드 %d: %s", code, out)
			}
			cards := cardsFor(t, h, app.machine, wt)
			if len(cards) != 1 || cards[0].CCSessionID != "cc-old" {
				t.Fatalf("전제: 첫 훅 뒤 카드 %+v", cards)
			}
			old := cards[0]
			c.hold(t, h, old.ID)

			if code, out := h.run(sessionStartPayload("cc-new", cwd), "hook", "session-start"); code != 0 {
				t.Fatalf("/clear 뒤 SessionStart 훅 종료코드 %d: %s", code, out)
			}
			if code, out := h.run(clearEndPayload(t, "cc-old", cwd), "hook", "session-end"); code != 0 {
				t.Fatalf("SessionEnd(clear) 훅 종료코드 %d: %s", code, out)
			}

			cards = cardsFor(t, h, app.machine, wt)
			if len(cards) != 2 {
				t.Fatalf("/clear 뒤 카드가 %d장이다(%+v) - 옛 카드 · 새 카드 둘이어야 한다", len(cards), cards)
			}
			var fresh model.Session
			for _, s := range cards {
				if s.ID != old.ID {
					fresh = s
				}
			}
			if fresh.CCSessionID != "cc-new" {
				t.Fatalf("새 카드의 cc 가 %q 다(want cc-new)", fresh.CCSessionID)
			}
			got, err := h.st.GetSession(ctx, old.ID)
			if err != nil {
				t.Fatal(err)
			}
			if got.CCSessionID != "cc-old" {
				t.Fatalf("옛 카드의 cc 가 %q 로 옮겨졌다 - /clear 가 카드를 rekey 했다", got.CCSessionID)
			}
			if open := got.State != model.SessionDone; open != c.wantOpen {
				t.Fatalf("옛 카드 상태 %q - 열림 %v 여야 한다", got.State, c.wantOpen)
			}
			for _, row := range []struct {
				what string
				card string
				sql  string
				want int
			}{
				{"옛 카드의 선점", old.ID, `SELECT count(*) FROM claim WHERE session_id = $1 AND released_at IS NULL`, c.claims},
				{"옛 카드의 레인", old.ID, `SELECT count(*) FROM resource_hold WHERE session_id = $1 AND released_at IS NULL`, c.lanes},
				{"옛 카드의 줄 행", old.ID, `SELECT count(*) FROM landing_queue WHERE session_id = $1 AND left_at IS NULL`, c.queue},
				{"새 카드의 선점", fresh.ID, `SELECT count(*) FROM claim WHERE session_id = $1 AND released_at IS NULL`, 0},
				{"새 카드의 레인", fresh.ID, `SELECT count(*) FROM resource_hold WHERE session_id = $1 AND released_at IS NULL`, 0},
				{"새 카드의 줄 행", fresh.ID, `SELECT count(*) FROM landing_queue WHERE session_id = $1 AND left_at IS NULL`, 0},
			} {
				var n int
				if err := h.st.DB().QueryRowContext(ctx, row.sql, row.card).Scan(&n); err != nil {
					t.Fatalf("%s 세기 실패: %v", row.what, err)
				}
				if n != row.want {
					t.Errorf("%s %d행(want %d)", row.what, n, row.want)
				}
			}
		})
	}
}
