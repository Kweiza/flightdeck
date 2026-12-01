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

// TestWorkerCloseOwnerSendsOldSpelling 은 FD_OWNER 가 **보내는** 꼬리표가 옛 철자(status:owner)이고 새 서버가 그것을 새 이름
// (status:human)으로 저장하는지 본다. 원장만 보면 두 철자가 갈리지 않아 요청 본문을 함께 잰다. 섞인 판(새 훅 · 옛 서버, 다른 기기의
// 옛 보드)에서 옛 서버에는 옛 보드가 읽는 철자로 남아야 한다 - 새 철자를 직접 쓰는 것은 옛 이름 읽기를 걷는 판의 몫이다.
func TestWorkerCloseOwnerSendsOldSpelling(t *testing.T) {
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
	if !slices.Equal(add, []string{"status:owner"}) || !slices.Equal(rm, []string{"status:running"}) {
		t.Fatalf("FD_OWNER 가 add=%v rm=%v 를 보냈다 - add [status:owner] rm [status:running] 이어야 한다", add, rm)
	}
	if it := h.item("wc-n"); !hasLabel(it, "status:human") || hasLabel(it, "status:owner") || it.Assignee != "owner" {
		t.Fatalf("사람 차례로 안 갔다: %v (담당자 %q)", it.Labels, it.Assignee)
	}
}
