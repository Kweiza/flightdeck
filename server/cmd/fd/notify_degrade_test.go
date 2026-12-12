package main

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/kweiza/flightdeck/internal/mcpsrv"
	"github.com/kweiza/flightdeck/internal/service"
)

// 캐시(열화) 응답의 미확인 셈은 버린다(P11): 보드 · 공지 둘 다, 서버가 살아 있을 때 받은 「미확인 n」을 서버가 죽은 뒤 캐시에서 다시 꺼내
// 지금 수처럼 말하지 않는다(다른 기기가 그 사이 확인했을 수 있다). 노트 · 보드의 나머지는 캐시 그대로다. 꼬리 셈은 부른 세션을 실어
// 묻는다(P9 - 서버가 그 세션이 조정 세션일 때만 싣는다).
func TestDegradedReadsDropTheNotifyCount(t *testing.T) {
	var sessions atomic.Value
	sessions.Store("")
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/api/v1/dashboard.json":
			fmt.Fprint(w, `{"project":{"ID":"p"},"notify":{"unacked":3}}`)
		case "/api/v1/notices":
			sessions.Store(r.URL.Query().Get("session"))
			fmt.Fprint(w, `{"notes":[{"item":"x","body":"노트"}],"notify":{"unacked":3}}`)
		default:
			http.NotFound(w, r)
		}
	}))
	home := t.TempDir()
	env := map[string]string{"FD_URL": srv.URL, "FD_STATE_DIR": home + "/state", "FD_PROJECT": "p", "FD_LOG": "error", "HOME": home}
	b := newMCPBackend(newApp(envOf(env), quietLogger(), t.TempDir(), strings.NewReader("")))
	ctx := context.Background()
	opt := service.BoardOptions{Self: "s-1", IncludeNotes: true}
	v, err := b.Board(ctx, "p", opt)
	if err != nil || v.Notify == nil || v.Notify.Unacked != 3 {
		t.Fatalf("살아 있는 보드: %+v %v", v.Notify, err)
	}
	n, err := b.RecentNotes(ctx, "p", "s-1", 5)
	if err != nil || n.Notify == nil || n.Notify.Unacked != 3 || sessions.Load() != "s-1" {
		t.Fatalf("살아 있는 공지: %+v %v (세션 %q)", n.Notify, err, sessions.Load())
	}
	srv.Close()
	v, err = b.Board(ctx, "p", opt)
	var deg *mcpsrv.Degraded
	if !errors.As(err, &deg) || deg.Mode != mcpsrv.DegradedCache || v.Project.ID != "p" || v.Notify != nil {
		t.Fatalf("캐시 보드: project=%q notify=%+v err=%v", v.Project.ID, v.Notify, err)
	}
	n, err = b.RecentNotes(ctx, "p", "s-1", 5)
	if !errors.As(err, &deg) || len(n.Notes) != 1 || n.Notify != nil {
		t.Fatalf("캐시 공지: %+v %v", n, err)
	}
}

// 캐시에서 꺼낸 notices 응답에는 이 대화 몫 물음(asks)이 없다: CLI 꼬리(App.recentNotes) · MCP 백엔드(RecentNotes) 둘 다(decodeNotices 한
// 함수). 낡은 물음으로 채팅 답을 확정하면 넘겨진 · 끝난 차례에 쓴다. 살아 있는 응답은 칸 그대로다.
func TestCachedNoticesDropTheAsks(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.URL.Path != "/api/v1/notices" {
			http.NotFound(w, r)
			return
		}
		fmt.Fprint(w, `{"notes":[{"item":"x","body":"노트"}],"asks":{"for_cc":"ok","open":[{"project":"p","item":"a","asked_turn":7,"asked_mark":9}],`+
			`"queue_takeable":[],"recent_chosen":[],"open_truncated":false,"queue_takeable_truncated":false,"recent_chosen_truncated":false,`+
			`"asks_unknown":false}}`)
	}))
	home := t.TempDir()
	env := map[string]string{"FD_URL": srv.URL, "FD_STATE_DIR": home + "/state", "FD_PROJECT": "p", "FD_LOG": "error", "HOME": home}
	app := newApp(envOf(env), quietLogger(), t.TempDir(), strings.NewReader(""))
	b := newMCPBackend(app)
	ctx := context.Background()
	live, err := app.recentNotes(ctx, "")
	if err != nil || live.Asks == nil || len(live.Asks.Open) != 1 || live.Asks.Open[0].AskedMark != 9 {
		t.Fatalf("살아 있는 CLI 꼬리: %+v %v", live.Asks, err)
	}
	if n, err := b.RecentNotes(ctx, "p", "", 20); err != nil || n.Asks == nil {
		t.Fatalf("살아 있는 MCP 공지: %+v %v", n.Asks, err)
	}
	srv.Close()
	cached, err := app.recentNotes(ctx, "")
	if err != nil || len(cached.Notes) != 1 || cached.Asks != nil {
		t.Fatalf("캐시 CLI 꼬리: notes=%d asks=%+v err=%v", len(cached.Notes), cached.Asks, err)
	}
	n, err := b.RecentNotes(ctx, "p", "", 20)
	var deg *mcpsrv.Degraded
	if !errors.As(err, &deg) || len(n.Notes) != 1 || n.Asks != nil {
		t.Fatalf("캐시 MCP 공지: notes=%d asks=%+v err=%v", len(n.Notes), n.Asks, err)
	}
}
