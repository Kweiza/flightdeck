package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/kweiza/flightdeck/internal/model"
	"github.com/kweiza/flightdeck/internal/service"
)

// TestAddParentSeam 은 `fd add --parent` 가 실제 서버 조립을 끝까지 지나는지, 그리고 섞인 판에서 부모를 잃은 카드를 만들지 않는지
// 잰다.
//
//   - 능력 표지(/healthz 의 item_parent)를 못 읽으면(평문 404 · JSON no_route) 또는 표지가 없으면(옛 서버) 등록 POST 도 세션 열기도
//     0 번이고 「보내지 않았다」다. 평문 404 와 no_route 는 서로 다른 까닭 토막을 낸다.
//   - 진짜 parent_missing(새 서버의 거절)은 위의 「확인하지 못했다」와 다른 줄이다(POST 1 번 · 원장 변화 0).
//   - 표지를 본 뒤 응답 카드에 부모가 없으면(서버가 칸을 버렸다) 카드는 생겼고 「부모 미확인 · 재조회」로 종료 1 이다.
//   - 자식을 부모로 고르면 뿌리 밑으로 펴지고 화면이 그것을 말한다. 인자 거절은 쓰기 0(종료 2)이다.
func TestAddParentSeam(t *testing.T) {
	h := newHarness(t)
	var mu sync.Mutex
	hits := map[string]int{}
	var mode atomic.Value // "" | plain404 | noroute | oldhealth | dropparent
	mode.Store("")
	var shape string
	h.down()
	h.wrap = func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			mu.Lock()
			hits[r.Method+" "+r.URL.Path]++
			mu.Unlock()
			m := mode.Load().(string)
			switch {
			case r.URL.Path == "/healthz" && m == "plain404":
				// 이 서버가 모르는 경로의 실제 응답(화면 Fallback) - 손으로 지은 본문이 아니다.
				old := r.Clone(r.Context())
				old.URL.Path = "/healthz-unknown-to-this-server"
				rec := httptest.NewRecorder()
				next.ServeHTTP(rec, old)
				mu.Lock()
				shape = fmt.Sprintf("%d %s", rec.Code, rec.Header().Get("Content-Type"))
				mu.Unlock()
				maps.Copy(w.Header(), rec.Header())
				w.WriteHeader(rec.Code)
				_, _ = w.Write(rec.Body.Bytes())
				return
			case r.URL.Path == "/healthz" && m == "noroute":
				// 화면 Fallback 없는 조립(API 만)의 모르는 경로 응답 꼴(api.handleUnmatched).
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusNotFound)
				_, _ = io.WriteString(w, `{"error":{"code":"no_route","message":"그런 표면이 없다","guidance":"정본 표면은 /api/v1/ 아래에 있다."}}`)
				return
			case r.URL.Path == "/healthz" && m == "oldhealth":
				// 옛 서버: 같은 healthz 에 item_parent 칸만 없다.
				rec := httptest.NewRecorder()
				next.ServeHTTP(rec, r)
				var body map[string]any
				if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
					t.Errorf("healthz 해석: %v", err)
				}
				delete(body, "item_parent")
				raw, _ := json.Marshal(body)
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(rec.Code)
				_, _ = w.Write(raw)
				return
			case r.Method == http.MethodPost && r.URL.Path == "/api/v1/items" && m == "dropparent":
				// 옛 서버의 POST: 모르는 parent 칸을 조용히 버리고 만든다.
				var body map[string]any
				raw, _ := io.ReadAll(r.Body)
				_ = json.Unmarshal(raw, &body)
				delete(body, "parent")
				raw, _ = json.Marshal(body)
				r.Body, r.ContentLength = io.NopCloser(bytes.NewReader(raw)), int64(len(raw))
				r.Header.Set("Content-Length", strconv.Itoa(len(raw)))
			}
			next.ServeHTTP(w, r)
		})
	}
	h.up()
	reset := func() {
		mu.Lock()
		clear(hits)
		mu.Unlock()
	}
	hitsOf := func(k string) int {
		mu.Lock()
		defer mu.Unlock()
		return hits[k]
	}
	const addPost, sessPost = "POST /api/v1/items", "POST /api/v1/sessions"
	items := func() int {
		var n int
		if err := h.st.DB().QueryRow(`SELECT count(*) FROM item`).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	add := func(args ...string) (int, string) {
		return h.run("", append([]string{"add", "--title", "제목", "--body", "본문"}, args...)...)
	}

	if code, out := add("--id", "root"); code != 0 {
		t.Fatalf("root rc=%d:\n%s", code, out)
	}
	if code, out := add("--id", "mid", "--parent", "root"); code != 0 || !strings.Contains(out, "부모: root (프로젝트 "+h.project+")") {
		t.Fatalf("mid rc=%d:\n%s", code, out)
	}
	if code, out := add("--id", "leaf", "--parent", "mid"); code != 0 || !strings.Contains(out, "부모: root") ||
		!strings.Contains(out, "고른 부모 mid") || !strings.Contains(out, "폈다") {
		t.Fatalf("leaf(펴짐) rc=%d:\n%s", code, out)
	}

	// 인자 거절: 쓰기 0, 요청 0.
	reset()
	for _, c := range []struct {
		args []string
		want string
	}{
		{[]string{"--id", "x", "--parent-project", h.project}, "--parent-project 는 --parent 와 함께만"},
		{[]string{"--id", "x", "--parent", ""}, "--parent 가 비었다"},
		{[]string{"--id", "x", "--parent", "root", "--parent-project", " "}, "--parent-project 가 비었다"},
	} {
		if code, out := add(c.args...); code != 2 || !strings.Contains(out, c.want) {
			t.Fatalf("인자 %q rc=%d:\n%s", c.args, code, out)
		}
	}
	mu.Lock()
	n := len(hits)
	mu.Unlock()
	if n != 0 {
		t.Fatalf("인자 거절에 요청이 나갔다: %v", hits)
	}

	// 능력 표지를 못 읽음 · 표지 없음: POST 0 · 세션 열기 0 · 항목 0.
	before := items()
	for _, c := range []struct{ mode, want string }{
		{"plain404", "(/healthz 404 (알려진 코드 없음))"},
		{"noroute", "(/healthz 404 no_route)"},
		{"oldhealth", "item_parent 표지가 없다"},
	} {
		mode.Store(c.mode)
		reset()
		code, out := add("--id", "kid-"+c.mode, "--parent", "root")
		if code != 1 || !strings.Contains(out, "항목을 만들지 않았다") || !strings.Contains(out, c.want) ||
			!strings.Contains(out, "쓰기 0") {
			t.Fatalf("%s rc=%d:\n%s", c.mode, code, out)
		}
		if p, s := hitsOf(addPost), hitsOf(sessPost); p != 0 || s != 0 {
			t.Fatalf("%s: 등록 POST %d · 세션 열기 %d(0 · 0 이어야 한다)", c.mode, p, s)
		}
	}
	mu.Lock()
	got := shape
	mu.Unlock()
	if got != "404 text/plain; charset=utf-8" {
		t.Fatalf("대조 전제: 평문 404 흉내가 %q 를 냈다", got)
	}
	if items() != before {
		t.Fatalf("표지 거절이 항목을 만들었다")
	}
	// 대조: 같은 조립에서 부모 없는 등록은 표지를 안 본다(옛 서버에서도 그대로 선다).
	mode.Store("oldhealth")
	reset()
	if code, out := add("--id", "plain"); code != 0 || hitsOf("GET /healthz") != 0 || hitsOf(addPost) != 1 {
		t.Fatalf("부모 없는 등록 rc=%d healthz=%d post=%d:\n%s", code, hitsOf("GET /healthz"), hitsOf(addPost), out)
	}

	// 진짜 parent_missing: 보냈고(POST 1) 서버가 거절했다 - 「확인하지 못했다」와 다른 줄, 원장 변화 0.
	mode.Store("")
	reset()
	before = items()
	code, out := add("--id", "orphan", "--parent", "nope")
	if code != 1 || !strings.Contains(out, "항목을 못 만들었다: 서버가 404 로 거절했다") || !strings.Contains(out, "부모 "+h.project+"/nope 가 원장에 없다") ||
		strings.Contains(out, "확인하지 못했다") || hitsOf(addPost) != 1 || items() != before {
		t.Fatalf("parent_missing rc=%d post=%d:\n%s", code, hitsOf(addPost), out)
	}

	// 표지를 본 뒤 옛 서버처럼 칸을 버린 201: 카드는 생겼고 부모는 모른다.
	mode.Store("dropparent")
	code, out = add("--id", "lost", "--parent", "root")
	if code != 1 || !strings.Contains(out, "카드 lost 는 만들어졌다") || !strings.Contains(out, "부모(root)는 확인하지 못했다") ||
		!strings.Contains(out, "`fd show 'lost'`") {
		t.Fatalf("부모를 버린 201 rc=%d:\n%s", code, out)
	}
	var pid *string
	if err := h.st.DB().QueryRow(`SELECT parent_id FROM item WHERE id = 'lost'`).Scan(&pid); err != nil || pid != nil {
		t.Fatalf("전제: 버린 칸이면 부모가 없어야 한다(%v %v)", pid, err)
	}

	// MCP 백엔드(운영 배선 newApp → newMCPBackend)도 같은 관문 · 같은 응답 꼴을 지난다: 표지가 없으면 거절(POST 0), 펴지면
	// parent_flattened_from 이 MCP 결과까지 온다.
	ctx := context.Background()
	backend := newMCPBackend(newApp(envOf(h.env), quietLogger(), t.TempDir(), strings.NewReader("")))
	in := service.AddItemInput{Project: h.project, ID: "mcp-kid", Title: "t", Body: "b", Parent: &model.ItemRef{Item: "mid"}}
	mode.Store("oldhealth")
	reset()
	var ref *service.RefusedError
	if _, err := backend.AddItem(ctx, in); !errors.As(err, &ref) || !strings.Contains(ref.Reason, "item_parent 표지가 없다") ||
		hitsOf(addPost) != 0 {
		t.Fatalf("MCP 옛 서버: %v post=%d", err, hitsOf(addPost))
	}
	mode.Store("")
	res, err := backend.AddItem(ctx, in)
	if err != nil || !model.SameRef(res.Parent, &model.ItemRef{Project: h.project, Item: "root"}) ||
		!model.SameRef(res.ParentFlattenedFrom, &model.ItemRef{Project: h.project, Item: "mid"}) {
		t.Fatalf("MCP 펴짐: %+v %+v %v", res.Parent, res.ParentFlattenedFrom, err)
	}
}
