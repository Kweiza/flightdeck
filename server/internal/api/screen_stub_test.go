package api

import (
	"encoding/json"
	"fmt"
	"net/http"

	"github.com/kweiza/flightdeck/internal/screen"
)

// loginScreens 는 로그인 폼만 fn 으로 그리는 시험용 렌더러다. 다른 화면은 상태 코드만 쓴다.
func loginScreens(fn func(w http.ResponseWriter, r *http.Request, v LoginView)) screen.Renderer {
	return screen.RendererFunc(func(w http.ResponseWriter, r *http.Request, status int, v screen.View) {
		if l, ok := v.(screen.Login); ok {
			fn(w, r, l)
			return
		}
		w.WriteHeader(status)
	})
}

// viewScreens 는 화면 값을 JSON 으로 쓰는 시험용 렌더러다. 머리 X-Screen 이 화면 꼴이다(screenName).
func viewScreens() screen.Renderer {
	return screen.RendererFunc(func(w http.ResponseWriter, r *http.Request, status int, v screen.View) {
		w.Header().Set("Content-Type", "application/json; charset=utf-8")
		w.Header().Set("X-Screen", screenName(v))
		w.WriteHeader(status)
		_ = json.NewEncoder(w).Encode(v)
	})
}

func screenName(v any) string { return fmt.Sprintf("%T", v) }
