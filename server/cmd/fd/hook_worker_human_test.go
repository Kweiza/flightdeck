package main

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"slices"
	"strings"
	"sync"
	"testing"
)

// TestWorkerCloseOwnerSendsNewName 은 FD_OWNER 가 **보내는** 꼬리표가 새 이름(status:human)인지 본다. 새 서버는 옛 이름을 받아도
// 새 이름으로 바꿔 적어 원장만 보면 갈리지 않는다 - 그래서 요청 본문을 잰다. 배포 순서(플러그인 → 컨테이너)의 창에 새 훅이 옛
// 서버(이름을 안 바꾼다)에 옛 이름을 쓰면, 그 카드는 이관 전까지 옛 철자로 남는다.
func TestWorkerCloseOwnerSendsNewName(t *testing.T) {
	h := newHarness(t)
	repo := fdRepo(t, true)
	h.seedOwner()
	h.addItem("wc-n")
	tu := h.launch(repo, "fd:wc-n")

	// 같은 서버 주소에서 요청 본문만 엿본다(자격증명은 그 주소에 묶여 있다 - 앞단을 다른 주소로 두면 401 이다).
	inner := h.srv.Config.Handler
	var mu sync.Mutex
	var sent []map[string]any
	h.srv.Config.Handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/label") {
			b, _ := io.ReadAll(r.Body)
			r.Body = io.NopCloser(bytes.NewReader(b))
			var m map[string]any
			if json.Unmarshal(b, &m) == nil {
				mu.Lock()
				sent = append(sent, m)
				mu.Unlock()
			}
		}
		inner.ServeHTTP(w, r)
	})
	t.Cleanup(func() { h.srv.Config.Handler = inner })

	_, out := h.run(closePayload(t, repo, "ag", tu, "FD_OWNER wc-n\n"), "hook", "worker-close")
	mustContain(t, "systemMessage", out, "wc-n: 사람 차례로 돌림")

	strs := func(v any) []string {
		var o []string
		if a, ok := v.([]any); ok {
			for _, x := range a {
				if s, ok := x.(string); ok {
					o = append(o, s)
				}
			}
		}
		return o
	}
	mu.Lock()
	defer mu.Unlock()
	if len(sent) != 1 {
		t.Fatalf("꼬리표 요청이 %d번 갔다(%v) - 한 번이어야 한다", len(sent), sent)
	}
	add, rm := strs(sent[0]["add"]), strs(sent[0]["rm"])
	if !slices.Equal(add, []string{"status:human"}) || !slices.Equal(rm, []string{"status:running"}) {
		t.Fatalf("FD_OWNER 가 add=%v rm=%v 를 보냈다 - add [status:human] rm [status:running] 이어야 한다", add, rm)
	}
	if it := h.item("wc-n"); !hasLabel(it, "status:human") || it.Assignee != "owner" {
		t.Fatalf("사람 차례로 안 갔다: %v (담당자 %q)", it.Labels, it.Assignee)
	}
}
