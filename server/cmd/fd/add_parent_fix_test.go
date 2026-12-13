package main

import (
	"encoding/json"
	"io"
	"maps"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
)

// addParentRig 는 부모를 실은 등록의 섞인 판 · 실패 갈래를 고르는 앞단을 단 하네스다. mode 로 갈래를 고르고, 요청 수를 경로별로 센다.
type addParentRig struct {
	h    *harness
	mode atomic.Value
	mu   sync.Mutex
	hits map[string]int
}

const (
	addPostKey  = "POST /api/v1/items"
	sessPostKey = "POST /api/v1/sessions"
	// leakCode 는 앞단이 오류 본문 code 칸에 되비춘 자격증명 흉내다 - 진단 출력에 나오면 안 된다.
	leakCode = "Bearer-s3cret-reflected"
)

func newAddParentRig(t *testing.T) *addParentRig {
	r := &addParentRig{h: newHarness(t), hits: map[string]int{}}
	r.mode.Store("")
	r.h.down()
	r.h.wrap = func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, q *http.Request) {
			r.mu.Lock()
			r.hits[q.Method+" "+q.URL.Path]++
			r.mu.Unlock()
			m := r.mode.Load().(string)
			switch {
			case (q.URL.Path == "/healthz" && (m == "oldhealth" || m == "oldpick")) ||
				(q.Method == http.MethodPost && strings.HasSuffix(q.URL.Path, "/claim") && m == "oldpick"):
				// 옛 서버: 같은 healthz 에 item_parent(oldpick 이면 pick_open_children) 칸만 없다. oldpick 은 선점 응답의 같은 표지도,
				// 묶음 구성원의 mode 칸도 없다.
				rec := httptest.NewRecorder()
				next.ServeHTTP(rec, q)
				var body map[string]any
				if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
					t.Errorf("%s 해석: %v", q.URL.Path, err)
				}
				delete(body, map[string]string{"oldhealth": "item_parent", "oldpick": "pick_open_children"}[m])
				if b, ok := body["bundle"].(map[string]any); ok && m == "oldpick" {
					// 옛 서버의 묶음 구성원에는 새 선점 · 재개를 가르는 칸(mode)도 없다.
					ms, _ := b["members"].([]any)
					for _, x := range ms {
						if mm, ok := x.(map[string]any); ok {
							delete(mm, "mode")
						}
					}
				}
				raw, _ := json.Marshal(body)
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(rec.Code)
				_, _ = w.Write(raw)
				return
			case q.URL.Path == "/healthz" && m == "leak":
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusNotFound)
				_, _ = io.WriteString(w, `{"error":{"code":"`+leakCode+`","message":"`+leakCode+`"}}`)
				return
			case q.Method == http.MethodPost && q.URL.Path == "/api/v1/sessions" && m == "sessrefuse":
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusForbidden)
				_, _ = io.WriteString(w, `{"error":{"code":"forbidden","message":"세션 열기 거절"}}`)
				return
			case q.Method == http.MethodPost && q.URL.Path == "/api/v1/items" && m == "dropparent":
				// 옛 서버의 POST: 모르는 parent 칸을 조용히 버리고 만든다(지문도 버린 본문 - 같은 요청이면 같은 키 · 같은 지문이다).
				var body map[string]any
				raw, _ := io.ReadAll(q.Body)
				_ = json.Unmarshal(raw, &body)
				delete(body, "parent")
				raw, _ = json.Marshal(body)
				q.Body, q.ContentLength = io.NopCloser(strings.NewReader(string(raw))), int64(len(raw))
				q.Header.Del("Content-Length")
			}
			next.ServeHTTP(w, q)
		})
	}
	r.h.up()
	return r
}

func (r *addParentRig) set(mode string) {
	r.mode.Store(mode)
	r.mu.Lock()
	clear(r.hits)
	r.mu.Unlock()
}

func (r *addParentRig) hit(k string) int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.hits[k]
}

func (r *addParentRig) items(t *testing.T) int {
	t.Helper()
	var n int
	if err := r.h.st.DB().QueryRow(`SELECT count(*) FROM item`).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

func (r *addParentRig) add(args ...string) (int, string) {
	return r.h.run("", append([]string{"add", "--title", "제목", "--body", "본문"}, args...)...)
}

// CLI 갈래: 남은 인자 · 세션 열기 실패 · 알려진 코드 밖의 표지 실패는 모두 등록 POST 0 이다.
func TestAddParentCLIRefusesBeforeAnyWrite(t *testing.T) {
	r := newAddParentRig(t)
	if code, out := r.add("--id", "root"); code != 0 {
		t.Fatalf("root rc=%d:\n%s", code, out)
	}

	// 남은 인자: 파서가 `b` 에서 멈춰 뒤의 --parent 를 버린다 - 어떤 요청보다 먼저 종료 2.
	r.set("")
	before := r.items(t)
	if code, out := r.add("--id", "x", "--path", "a", "b", "--parent", "root"); code != 2 || !strings.Contains(out, `알 수 없는 인자 "b"`) {
		t.Fatalf("남은 인자 rc=%d:\n%s", code, out)
	}
	r.mu.Lock()
	n := len(r.hits)
	r.mu.Unlock()
	if n != 0 || r.items(t) != before {
		t.Fatalf("남은 인자에 요청이 나갔다(%v) 또는 항목이 생겼다", r.hits)
	}

	// --cc-session 으로 댄 세션을 못 열었다(서버 거절): 부모 add 는 등록 POST 0 · 종료 1.
	r.set("sessrefuse")
	code, out := r.add("--id", "kid", "--parent", "root", "--cc-session", r.h.env[claudeSessionEnv])
	if code != 1 || !strings.Contains(out, "항목을 만들지 않았다(등록 POST 0)") || !strings.Contains(out, "이 세션(--cc-session · 세션 환경)을 열지 못했다") ||
		r.hit(sessPostKey) == 0 || r.hit(addPostKey) != 0 || r.items(t) != before {
		t.Fatalf("세션 열기 실패 + parent rc=%d sess=%d post=%d:\n%s", code, r.hit(sessPostKey), r.hit(addPostKey), out)
	}
	// 부모 없는 add 도 같다(P17): 세션 축(--cc-session · 하네스 세션 환경)이 있는데 못 열었으면 빈 세션으로 보내지 않는다 - 보내면 서버가
	// 사람이 만든 새 카드로 알린다(알림 원장의 add).
	for name, args := range map[string][]string{"--cc-session": {"--cc-session", r.h.env[claudeSessionEnv]}, "세션 환경": nil} {
		r.set("sessrefuse")
		code, out := r.add(append([]string{"--id", "plain"}, args...)...)
		if code != 1 || !strings.Contains(out, "세션 없는 사람 카드로 보내지 않는다") || r.hit(addPostKey) != 0 || r.items(t) != before {
			t.Fatalf("세션 열기 실패 + 부모 없음(%s) rc=%d post=%d:\n%s", name, code, r.hit(addPostKey), out)
		}
	}
	// 대조: 세션 축이 없는 실행(세션 밖의 사람 셸)은 세션 없이 보낸다(POST 1 · 생김).
	r.set("sessrefuse")
	bare := maps.Clone(r.h.env)
	delete(bare, "CLAUDE_CODE_SESSION_ID")
	if code, out := r.h.runEnv(bare, "", "add", "--title", "제목", "--body", "본문", "--id", "plain"); code != 0 || r.hit(addPostKey) != 1 ||
		r.items(t) != before+1 {
		t.Fatalf("세션 축 없는 add rc=%d post=%d:\n%s", code, r.hit(addPostKey), out)
	}

	// 표지 조회가 알려진 코드 밖의 code 로 실패: 상태만 내고 그 글(되비친 자격증명)은 싣지 않는다.
	r.set("leak")
	code, out = r.add("--id", "kid2", "--parent", "root")
	if code != 1 || strings.Contains(out, leakCode) || !strings.Contains(out, "/healthz 404 (알려진 코드 없음)") || r.hit(addPostKey) != 0 {
		t.Fatalf("알려진 코드 밖 rc=%d post=%d:\n%s", code, r.hit(addPostKey), out)
	}
}

// MCP 갈래: 첫 tools/call 부터 운영 배선(newMCPBackend · REST)으로 잰다.
//   - 옛 서버(표지 없음)에서 첫 호출이 add(parent) 면 항목 POST 0 이다(MCP 의 세션 열기는 도구와 무관한 프로세스 공통이라 따로다).
//   - 같은 키의 201 재생은 첫 응답 본문으로 부모를 확인한다: 첫 201 에 부모가 없었으면 재생도 「부모 미확인」(isError 아님), 정상 재생은
//     「폈다」를 유지한다.
//   - REST 의 부모 판정 거절은 코드(parent_missing)를 싣는다(같은 프로세스 백엔드와 같은 표면).
func TestAddParentOverMCPRestBackend(t *testing.T) {
	r := newAddParentRig(t)
	rig := newMCPRig(t, r.h, "cc-mcp-parent")
	call := func(args map[string]any) (string, bool) {
		t.Helper()
		return mcpText(t, lastFrame(t, mcpServe(t, rig, mcpCall("add", args))))
	}
	addArgs := func(id, parent string) map[string]any {
		a := map[string]any{"id": id, "title": id + " 제목", "body": id + " 본문"}
		if parent != "" {
			a["parent"] = map[string]any{"item": parent}
		}
		return a
	}

	r.set("oldhealth")
	before := r.items(t)
	body, isErr := call(addArgs("first", "root"))
	if !isErr || !strings.Contains(body, "item_parent 표지가 없다") || r.hit(addPostKey) != 0 || r.items(t) != before {
		t.Fatalf("옛 서버 첫 호출 add(parent): isErr=%v post=%d\n%s", isErr, r.hit(addPostKey), body)
	}

	r.set("")
	for _, a := range []map[string]any{addArgs("root", ""), addArgs("mid", "root")} {
		if body, isErr := call(a); isErr {
			t.Fatalf("준비 %v: %s", a["id"], body)
		}
	}
	// 부모 판정 거절의 코드.
	if body, isErr := call(addArgs("orphan", "nope")); !isErr || !strings.Contains(body, "parent_missing") {
		t.Fatalf("REST 의 parent_missing: isErr=%v\n%s", isErr, body)
	}

	// 정상 재생: 같은 인자 두 번 - 둘째는 재생이고 폈다를 유지한다.
	for i := range 2 {
		body, isErr := call(addArgs("leaf", "mid"))
		if isErr || !strings.Contains(body, "부모: root") || !strings.Contains(body, "고른 부모 mid") || !strings.Contains(body, "폈다") {
			t.Fatalf("leaf #%d: isErr=%v\n%s", i, isErr, body)
		}
		if i == 1 && !strings.Contains(body, "replay") {
			t.Fatalf("둘째 호출이 재생 사실을 말하지 않는다:\n%s", body)
		}
	}

	// 부모를 버린 201 과 그 재생: 둘 다 「부모 미확인」이고 isError 가 아니다(카드는 생겼다).
	r.set("dropparent")
	for i := range 2 {
		body, isErr := call(addArgs("lost", "root"))
		if isErr || !strings.Contains(body, "부모 미확인") || !strings.Contains(body, "다시 부르지 마라") || !strings.Contains(body, "`fd show 'lost'`") {
			t.Fatalf("lost #%d: isErr=%v\n%s", i, isErr, body)
		}
		if i == 1 && !strings.Contains(body, "replay") {
			t.Fatalf("둘째 호출이 재생이 아니다(전제):\n%s", body)
		}
	}
}
