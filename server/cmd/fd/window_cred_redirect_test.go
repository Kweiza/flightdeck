package main

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
)

// ★ 창 증표를 실은 요청(세션 열기 · 일반 선점 · 넘겨받기)은 같은 출처라도 서버 기준 경로 밖으로 가는 리다이렉트를 따라가지 않는다 - 307 ·
// 308 은 본문(증표)을 다시 보낸다. 기준 경로 밖 자리는 본문을 한 바이트도 못 받는다. 증표 없는 무토큰 본문은 지금대로 같은 출처를 따라간다(대조 -
// 변이가 닿았는지).
func TestWindowCredBodyDoesNotFollowRedirectsOutsideTheBase(t *testing.T) {
	var mu sync.Mutex
	var outside []int // 기준 경로 밖 자리가 받은 본문 바이트 수
	var origin *httptest.Server
	origin = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasPrefix(r.URL.Path, "/a/"):
			http.Redirect(w, r, origin.URL+"/b"+strings.TrimPrefix(r.URL.Path, "/a"), http.StatusTemporaryRedirect)
		case strings.HasPrefix(r.URL.Path, "/b/"):
			body, _ := io.ReadAll(r.Body)
			mu.Lock()
			outside = append(outside, len(body))
			mu.Unlock()
			_, _ = w.Write([]byte(`{}`))
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(origin.Close)
	h := newHarness(t)
	env := map[string]string{}
	for k, v := range h.env {
		env[k] = v
	}
	// 토큰은 안 싣는다 - Bearer 를 실은 요청은 본문과 무관하게 기준 경로 밖 리다이렉트를 거절해(withinBaseClient) 대조가 서지 않는다.
	env["FD_URL"] = origin.URL + "/a"
	delete(env, "FD_TOKEN")
	cli := newClient(ResolveStateDir(envOf(env), ""), envOf(env), h.home, quietLogger())
	take := func(body any) []int {
		t.Helper()
		mu.Lock()
		outside = nil
		mu.Unlock()
		_, _ = cli.Write(context.Background(), "pick", "/api/v1/items/x/take", body)
		mu.Lock()
		defer mu.Unlock()
		return append([]int(nil), outside...)
	}
	if got := take(takeReq{Item: "x", Project: "p", SessionID: "s", SessionCC: "cc", Window: "w0000000000000001"}); len(got) != 1 || got[0] == 0 {
		t.Fatalf("증표 없는 본문의 같은 출처 리다이렉트 = 받은 본문 %v - 따라가야 한다(대조)", got)
	}
	cred := newCred(t)
	for name, body := range map[string]any{
		"넘겨받기":  takeReq{Item: "x", Project: "p", SessionID: "s", SessionCC: "cc", Window: "w0000000000000001", WindowCred: cred, Visit: 3},
		"선점":    claimReq{Project: "p", SessionID: "s", Window: "w0000000000000001", WindowCred: cred, Visit: 3},
		"세션 열기": openReq{Project: "p", Launched: true, Window: "w0000000000000001", WindowCred: cred},
	} {
		if got := take(body); len(got) != 0 {
			t.Errorf("%s: 증표를 실은 본문이 기준 경로 밖 자리에 갔다(받은 본문 %v 바이트)", name, got)
		}
	}
}
