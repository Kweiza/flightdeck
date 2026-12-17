package api

import (
	"net/http"
	"testing"

	"github.com/kweiza/flightdeck/internal/auth"
	"github.com/kweiza/flightdeck/internal/screen"
	"github.com/kweiza/flightdeck/internal/web"
)

// TestScreenFontPassesTheGateAlone 는 화면 글꼴 면제(JudgeScreenFont)가 GET · HEAD 의 screen.FontPath 한 자리뿐인지 잰다: 자격증명 없는
// 요청이 그 자리에서는 글꼴(font/woff2)을 받고, 다른 메서드 · 다른 글꼴 이름 · 정규화 안 된 꼴 · 이웃 화면 자원은 그대로 401 이다.
// 계정 단계 · 전환 단계 둘 다 잰다 - 면제가 단계마다 갈리지 않는다. Fallback 은 운영과 같은 web 처리기다(글꼴을 실제로 낸다).
func TestScreenFontPassesTheGateAlone(t *testing.T) {
	for _, c := range []struct {
		method, path string
		want         bool
	}{
		{http.MethodGet, screen.FontPath, true},
		{http.MethodHead, screen.FontPath, true},
		{http.MethodPost, screen.FontPath, false},
		{http.MethodGet, screen.FontPath + "/", false},
		{http.MethodGet, "/ui/font/OFL.txt", false},
		{http.MethodGet, "/ui/font/", false},
		{http.MethodGet, "/ui/img/empty.png", false},
		{http.MethodGet, "/ui/board.json", false},
	} {
		if got := JudgeScreenFont(c.method, c.path); got != c.want {
			t.Errorf("JudgeScreenFont(%s %s) = %v", c.method, c.path, got)
		}
	}
	for _, mode := range []auth.Mode{auth.ModeAccounts, auth.ModeTransition} {
		e := newEnv(t, func(o *Options) { o.Token, o.AuthMode, o.Fallback = sharedToken, mode, web.New(nil) })
		for _, m := range []string{http.MethodGet, http.MethodHead} {
			w := e.do(m, screen.FontPath, nil)
			if w.Code != http.StatusOK || w.Header().Get("Content-Type") != "font/woff2" {
				t.Fatalf("%s: 자격증명 없는 %s %s 가 %d %q 다 - 세션 전 화면의 글꼴이 401 로 접힌다", mode, m, screen.FontPath, w.Code, w.Header().Get("Content-Type"))
			}
		}
		for _, c := range []struct{ method, path string }{
			{http.MethodPost, screen.FontPath},
			{http.MethodGet, "/ui/font/nope.woff2"},
			{http.MethodGet, "/ui/font/../board.json"},
			{http.MethodGet, "/ui/img/empty.png"},
			{http.MethodGet, "/ui/board.json"},
		} {
			if w := e.do(c.method, c.path, nil, withKey("k:1")); w.Code != http.StatusUnauthorized {
				t.Errorf("%s: 자격증명 없는 %s %s 가 %d 다 - 글꼴 면제가 그 한 자리 밖으로 샜다", mode, c.method, c.path, w.Code)
			}
		}
	}
}
