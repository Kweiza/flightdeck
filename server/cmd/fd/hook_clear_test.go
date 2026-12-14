package main

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/kweiza/flightdeck/internal/mcpsrv"
	"github.com/kweiza/flightdeck/internal/model"
	"github.com/kweiza/flightdeck/internal/service"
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
// 카드로 넘어가지 않는다. 그리고 SessionEnd(clear)는 **아무것도 안 든 카드만** 닫는다(비었을 때만 닫기 - 셈과 닫기가 서버의 한 쓰기 잠금):
// 선점 · 레인 · 줄 행 어느 것을 든 카드도 열린 채 남아 보드 카드 목록에서 점유자로 보인다. 표의 줄마다 행으로 단정한다.
//
// /clear 를 실제 훅 둘로 흉내낸다: 새 cc 의 SessionStart, 그리고 옛 cc 의 SessionEnd(clear).
//
// ★ 이 시험은 훅의 rekey 걷기를 **가르지 않는다** - 하네스에 창 비콘이 없어 옛 rekey 갈래가 애초에 안 탄다(darwin 은 시작 시각도 못 읽는다).
// 그 축은 TestHookPathsDoNotRekey(소스 감사 - 모든 플랫폼)와 hook_beacon_test.go(linux 실물)가 잰다.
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
		{name: "레인만", wantOpen: true, lanes: 1, hold: func(t *testing.T, h *harness, card string) {
			if _, err := h.st.AcquireResource(context.Background(), h.project, "lane", store.Holder{SessionID: card}, time.Now()); err != nil {
				t.Fatal(err)
			}
		}},
		{name: "줄 행만", wantOpen: true, queue: 1, hold: func(t *testing.T, h *harness, card string) {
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
			// 열린 채 남은 카드는 보드의 살아 있는 카드에 보인다 - 닫혔으면 점유자가 카드 목록에서 사라진다.
			if live := liveCardIDs(t, h); slices.Contains(live, old.ID) != c.wantOpen {
				t.Errorf("옛 카드 %s 가 보드 카드 목록에 %v - 열림 %v 와 같아야 한다(%v)", old.ID, !c.wantOpen, c.wantOpen, live)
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

// liveCardIDs 는 서버 보드(service.Board)의 살아 있는 카드 id 다.
func liveCardIDs(t *testing.T, h *harness) []string {
	t.Helper()
	view, err := h.svc.Board(context.Background(), h.project, service.BoardOptions{})
	if err != nil {
		t.Fatalf("보드 조회 실패: %v", err)
	}
	var out []string
	for _, c := range view.Sessions {
		out = append(out, c.View.Session.ID)
	}
	return out
}

// ★ 레인을 든 채 /clear 한 앞 카드: 보드의 레인 절이 그 카드를 점유자로 이름 대고, 카드 목록에도 그 카드가 있다(닫히지 않았다). 닫힌
// 카드였다면 레인 절에는 id 가 나오지만 그 id 의 카드는 목록에 없어 누가 쥐었는지 따라갈 길이 없었다.
func TestClearLeavesTheLaneHolderVisibleOnTheBoard(t *testing.T) {
	h := newHarness(t)
	cwd := t.TempDir()
	if code, out := h.run(sessionStartPayload("cc-lane-old", cwd), "hook", "session-start"); code != 0 {
		t.Fatalf("첫 SessionStart(%d): %s", code, out)
	}
	app := newApp(envOf(h.env), quietLogger(), cwd, strings.NewReader(""))
	old := cardsFor(t, h, app.machine, app.proj.Worktree)[0]
	if _, err := h.st.AcquireResource(context.Background(), h.project, "lane", store.Holder{SessionID: old.ID}, time.Now()); err != nil {
		t.Fatal(err)
	}
	h.run(sessionStartPayload("cc-lane-new", cwd), "hook", "session-start")
	h.run(clearEndPayload(t, "cc-lane-old", cwd), "hook", "session-end")

	view, err := h.svc.Board(context.Background(), h.project, service.BoardOptions{})
	if err != nil {
		t.Fatal(err)
	}
	holder := ""
	if view.Lane != nil {
		for _, rl := range view.Lane.Resources {
			if rl.Resource == "lane" && rl.Holder != nil {
				holder = rl.Holder.SessionID
			}
		}
	}
	if holder != old.ID {
		t.Fatalf("보드 레인 절의 점유자 %q - 앞 카드 %s 여야 한다", holder, old.ID)
	}
	if !slices.Contains(liveCardIDs(t, h), old.ID) {
		t.Errorf("레인 점유자 %s 가 보드 카드 목록에 없다 - /clear 가 레인을 든 카드를 닫았다", old.ID)
	}
	rendered := mcpsrv.RenderBoard(view, mcpsrv.BoardRenderOptions{Now: time.Now(), Detail: true})
	if !strings.Contains(rendered, old.ID) {
		t.Errorf("렌더된 보드가 레인 점유자 %s 를 이름 대지 않는다:\n%s", old.ID, rendered)
	}
}

// ★ 옛 서버(비었을 때만 닫기 경로가 없다 - 실제 mux 의 text/plain 404)면 훅은 옛 닫기(PATCH)로 떨어진다: 빈 앞 카드는 옛 판 거동대로 닫힌다.
func TestClearOnAnOldServerFallsBackToThePlainClose(t *testing.T) {
	h := newHarness(t)
	var idleHits atomic.Int32
	old := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/close-idle") {
			idleHits.Add(1)
			http.NotFound(w, r) // 옛 판 mux 가 모르는 경로에 내는 그대로
			return
		}
		h.srv.Config.Handler.ServeHTTP(w, r)
	}))
	defer old.Close()
	env := map[string]string{}
	for k, v := range h.env {
		env[k] = v
	}
	env["FD_URL"] = old.URL
	cwd := t.TempDir()
	if code, out := h.runEnv(env, sessionStartPayload("cc-o-old", cwd), "hook", "session-start"); code != 0 {
		t.Fatalf("첫 SessionStart(%d): %s", code, out)
	}
	app := newApp(envOf(h.env), quietLogger(), cwd, strings.NewReader(""))
	card := cardsFor(t, h, app.machine, app.proj.Worktree)[0]
	h.runEnv(env, sessionStartPayload("cc-o-new", cwd), "hook", "session-start")
	h.runEnv(env, clearEndPayload(t, "cc-o-old", cwd), "hook", "session-end")
	if idleHits.Load() != 1 {
		t.Fatalf("비었을 때만 닫기를 %d번 불렀다(1번이어야 한다)", idleHits.Load())
	}
	got, err := h.st.GetSession(context.Background(), card.ID)
	if err != nil {
		t.Fatal(err)
	}
	if got.State != model.SessionDone {
		t.Errorf("옛 서버에서 빈 앞 카드가 %q - 옛 닫기로 닫혀야 한다", got.State)
	}
}

// ★ fd 꼴 404(코드가 실린 「그 세션이 없다」)는 옛 서버가 아니다 - 훅은 조건 없는 닫기(PATCH)로 떨어지지 않는다. 그 가름(OldServerStatus 의
// 코드 축)이 바뀌면 새 서버에서도 레인을 든 카드를 PATCH 로 닫는 길이 조용히 열린다.
func TestClearDoesNotFallBackOnAnFdShaped404(t *testing.T) {
	h := newHarness(t)
	var idleHits, patches atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/close-idle") {
			idleHits.Add(1)
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusNotFound)
			_, _ = w.Write([]byte(`{"error":{"code":"session_not_found","message":"세션이 없다","request_id":"r1"}}`))
			return
		}
		if r.Method == http.MethodPatch && strings.HasPrefix(r.URL.Path, "/api/v1/sessions/") {
			patches.Add(1)
		}
		h.srv.Config.Handler.ServeHTTP(w, r)
	}))
	defer srv.Close()
	env := map[string]string{}
	for k, v := range h.env {
		env[k] = v
	}
	env["FD_URL"] = srv.URL
	cwd := t.TempDir()
	if code, out := h.runEnv(env, sessionStartPayload("cc-f-old", cwd), "hook", "session-start"); code != 0 {
		t.Fatalf("첫 SessionStart(%d): %s", code, out)
	}
	h.runEnv(env, sessionStartPayload("cc-f-new", cwd), "hook", "session-start")
	h.runEnv(env, clearEndPayload(t, "cc-f-old", cwd), "hook", "session-end")
	if idleHits.Load() != 1 || patches.Load() != 0 {
		t.Fatalf("비었을 때만 닫기 %d번 · PATCH %d번 - 1번 · 0번이어야 한다(fd 꼴 404 는 옛 서버가 아니다)", idleHits.Load(), patches.Load())
	}
}
