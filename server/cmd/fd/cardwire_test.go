package main

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/kweiza/flightdeck/internal/board"
	"github.com/kweiza/flightdeck/internal/service"
	"github.com/kweiza/flightdeck/internal/store"
)

// 카드 칸(decision · lines)의 클라이언트 몫(cardwire.go)을 잠근다. 단정의 좌표계는 서버가 실제로 받은 경로와 원장에 저장된 바이트다.

func sampleDecision() *board.DecisionInput {
	return &board.DecisionInput{
		Question: "어느 쪽으로 갈까", Background: "두 길이 있다",
		Options:   []board.OptionInput{{Name: "A", Body: "빠르다"}, {Name: "B", Body: "안전하다"}},
		Recommend: board.RecommendInput{Name: "B", Why: "되돌리기 쉽다"},
	}
}

func strsPtr(v ...string) *[]string { s := append([]string{}, v...); return &s }

func TestCardRoutePicksDedicatedPath(t *testing.T) {
	d := sampleDecision()
	l := &board.LinesInput{Human: strsPtr()}
	cases := []struct {
		path string
		body any
		want string
	}{
		{"/api/v1/items", addReq{Body: "b"}, "/api/v1/items"},
		{"/api/v1/items", addReq{Decision: d}, "/api/v1/items/card"},
		{"/api/v1/items", addReq{Lines: l}, "/api/v1/items/card"},
		{"/api/v1/items/x/amend", amendReq{}, "/api/v1/items/x/amend"},
		{"/api/v1/items/x/amend", amendReq{Lines: l}, "/api/v1/items/x/amend/card"},
		{"/api/v1/items/x/finish", finishReq{Followups: []followupReq{{ID: "f"}}}, "/api/v1/items/x/finish"},
		{"/api/v1/items/x/finish", finishReq{Followups: []followupReq{{ID: "f"}, {ID: "g", Decision: d}}}, "/api/v1/items/x/finish/card"},
		{"/api/v1/judgments", noteReq{}, "/api/v1/judgments"},
	}
	for i, c := range cases {
		if got := cardRoute(c.path, c.body); got != c.want {
			t.Errorf("%d: %s → %s, 기대 %s", i, c.path, got, c.want)
		}
	}
	// 카드 쓰기는 아웃박스에 안 쌓인다(새 경로 · 옛 경로 모두).
	for _, c := range [][2]string{{"add", "/api/v1/items/card"}, {"amend", "/api/v1/items/x/amend/card"}, {"finish", "/api/v1/items/x/finish/card"},
		{"note", "/api/v1/items/card"}} {
		if ok, _ := OutboxEligible(c[0], c[1]); ok {
			t.Errorf("OutboxEligible(%s, %s) 가 참이다", c[0], c[1])
		}
	}
}

// 생략과 [] 가 보내는 바이트에서 갈린다(nil 포인터만 빠진다). 칸이 없는 요청은 이 칸 전과 같은 바이트다.
func TestCardFlagsKeepNilAndEmptyApart(t *testing.T) {
	given := map[string]bool{"lines": true}
	for _, c := range []struct{ in, want string }{
		{`{"human":[]}`, `{"human":[]}`},
		{`{}`, `{}`},
		{`{"human":["확인"],"commit":[]}`, `{"commit":[],"human":["확인"]}`},
	} {
		_, l, err := parseCardFlags(given, "", c.in)
		if err != nil {
			t.Fatalf("%s: %v", c.in, err)
		}
		raw, _ := json.Marshal(l)
		var got, want map[string]any
		_ = json.Unmarshal(raw, &got)
		_ = json.Unmarshal([]byte(c.want), &want)
		gb, _ := json.Marshal(got)
		wb, _ := json.Marshal(want)
		if string(gb) != string(wb) {
			t.Errorf("%s → %s, 기대 %s", c.in, raw, c.want)
		}
	}
	// 엄격 디코드: 모르는 키 · 뒤에 붙은 값 · 빈 값은 거절
	for _, bad := range []string{`{"humans":["x"]}`, `{"human":["x"]} {}`, ``} {
		if _, _, err := parseCardFlags(given, "", bad); err == nil {
			t.Errorf("%q 를 받았다", bad)
		}
	}
	if _, _, err := parseCardFlags(map[string]bool{"decision": true}, `{"question":"q","optoins":[]}`, ""); err == nil {
		t.Errorf("decision 의 모르는 키를 받았다")
	}
	raw, _ := json.Marshal(amendReq{Project: "p"})
	if strings.Contains(string(raw), "decision") || strings.Contains(string(raw), "lines") {
		t.Errorf("칸 없는 amend 에 칸 키가 실렸다: %s", raw)
	}
	raw, _ = json.Marshal(finishReq{Followups: []followupReq{{ID: "f"}}})
	if strings.Contains(string(raw), "decision") || strings.Contains(string(raw), "lines") {
		t.Errorf("칸 없는 후속에 칸 키가 실렸다: %s", raw)
	}
}

// cardHarness 는 옛 서버 흉내를 낄 수 있는 하네스다. mode: "" | old(전용 경로 404 no_route) | oldplain(평문 404) | oldhealth(old + healthz 의
// card_fields 없음).
func cardHarness(t *testing.T) (*harness, *atomic.Value, func(string) int, func()) {
	h := newHarness(t)
	var mu sync.Mutex
	hits := map[string]int{}
	var mode atomic.Value
	mode.Store("")
	h.down()
	h.wrap = func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			mu.Lock()
			hits[r.Method+" "+r.URL.Path]++
			mu.Unlock()
			m := mode.Load().(string)
			card := r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/card")
			switch {
			case card && m == "oldplain":
				http.NotFound(w, r)
				return
			case card && m != "":
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusNotFound)
				_, _ = io.WriteString(w, `{"error":{"code":"no_route","message":"그런 표면이 없다","guidance":"정본 표면은 /api/v1/ 아래에 있다."}}`)
				return
			case r.URL.Path == "/healthz" && (m == "oldhealth" || m == "oldplain"):
				w.Header().Set("Content-Type", "application/json")
				_, _ = io.WriteString(w, `{"ok":true}`)
				return
			}
			next.ServeHTTP(w, r)
		})
	}
	h.up()
	hitsOf := func(k string) int { mu.Lock(); defer mu.Unlock(); return hits[k] }
	reset := func() { mu.Lock(); clear(hits); mu.Unlock() }
	return h, &mode, hitsOf, reset
}

func writeJSONFile(t *testing.T, v any) string {
	t.Helper()
	raw, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	p := filepath.Join(t.TempDir(), "x.json")
	if err := os.WriteFile(p, raw, 0o600); err != nil {
		t.Fatal(err)
	}
	return p
}

// 새 클라이언트 → 옛 서버: 칸 쓰기는 전용 경로 404 = 쓰기 0 이고 card_fields_unsupported 를 낸다. healthz 가 신판이라 답해도(그 사이 교체)
// 같다. 칸 없는 쓰기는 옛 경로 그대로 간다.
func TestCardWriteOnOldServerWritesNothing(t *testing.T) {
	h, mode, hitsOf, reset := cardHarness(t)
	dec := "@" + writeJSONFile(t, sampleDecision())
	count := func() int {
		var n int
		if err := h.st.DB().QueryRow(`SELECT count(*) FROM item`).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	for _, c := range []struct{ mode, want string }{
		{"old", "전용 경로가 404"}, // healthz 는 신판(card_fields 참)인데 POST 는 404
		{"oldhealth", "전용 경로를 모르는 판"},
		{"oldplain", "전용 경로를 모르는 판"},
	} {
		mode.Store(c.mode)
		reset()
		before := count()
		code, out := h.run("", "add", "--id", "k-"+c.mode, "--title", "t", "--decision", dec)
		if code != 1 || !strings.Contains(out, cardFieldsUnsupported) || !strings.Contains(out, c.want) || !strings.Contains(out, "카드를 등록 · 개정 · 마무리하지 않았다") {
			t.Fatalf("%s rc=%d:\n%s", c.mode, code, out)
		}
		if hitsOf("POST /api/v1/items/card") != 1 || hitsOf("POST /api/v1/items") != 0 || count() != before {
			t.Fatalf("%s: card=%d old=%d items %d→%d", c.mode, hitsOf("POST /api/v1/items/card"), hitsOf("POST /api/v1/items"), before, count())
		}
	}
	// MCP 백엔드도 같은 Client 를 탄다: 거절 · 옛 경로 0.
	mode.Store("oldhealth")
	reset()
	backend := newMCPBackend(newApp(envOf(h.env), quietLogger(), t.TempDir(), strings.NewReader("")))
	_, err := backend.AddItem(context.Background(), service.AddItemInput{Project: h.project, ID: "k-mcp", Title: "t",
		Card: &board.CardFields{Decision: sampleDecision()}})
	if err == nil || !strings.Contains(err.Error(), cardFieldsUnsupported) || hitsOf("POST /api/v1/items") != 0 {
		t.Fatalf("MCP 옛 서버: %v old=%d", err, hitsOf("POST /api/v1/items"))
	}
	// 도구 글은 거절이다 - 「찾는 것이 없다」(404 옮김)가 아니다.
	var refused *service.RefusedError
	if !errors.As(err, &refused) || errors.Is(err, store.ErrNotFound) {
		t.Fatalf("MCP 옛 서버 오류가 거절이 아니다: %T %v", err, err)
	}
	// 대조: 칸 없는 쓰기는 옛 서버에서도 옛 경로로 선다.
	reset()
	if code, out := h.run("", "add", "--id", "plain", "--title", "t", "--body", "b"); code != 0 || hitsOf("POST /api/v1/items") != 1 ||
		hitsOf("POST /api/v1/items/card") != 0 {
		t.Fatalf("칸 없는 등록 rc=%d:\n%s", code, out)
	}
}

// CLI · MCP 각각 자유 본문 없는 decision 을 보내면 저장 바이트가 서버가 지은 정본(board.Compose)이다. amend 의 lines 는 [] 로 지우고 생략으로
// 보존한다.
func TestCardFieldsStoredBytes(t *testing.T) {
	h := newHarness(t).withOwner()
	d := sampleDecision()
	if code, out := h.run("", "add", "--id", "c-cli", "--title", "t", "--decision", "@"+writeJSONFile(t, d)); code != 0 {
		t.Fatalf("CLI add rc=%d:\n%s", code, out)
	}
	want := board.Compose("", board.CardFields{Decision: d})
	if got := h.item("c-cli").Body; got != want {
		t.Fatalf("CLI 저장 바이트:\n%q\n기대\n%q", got, want)
	}
	// amend: lines 를 더하고(결정은 보존), 다시 [] 로 지운다.
	if code, out := h.run("", "amend", "c-cli", "--lines", `{"human":["보드에서 고른다"]}`, "--reason", "사람 줄"); code != 0 {
		t.Fatalf("amend lines rc=%d:\n%s", code, out)
	}
	withHuman := board.Compose("", board.CardFields{Decision: d, Lines: &board.LinesInput{Human: strsPtr("보드에서 고른다")}})
	if got := h.item("c-cli").Body; got != withHuman {
		t.Fatalf("amend lines 저장:\n%q\n기대\n%q", got, withHuman)
	}
	if code, out := h.run("", "amend", "c-cli", "--lines", `{"human":[]}`, "--reason", "지움"); code != 0 {
		t.Fatalf("amend [] rc=%d:\n%s", code, out)
	}
	if got := h.item("c-cli").Body; got != want {
		t.Fatalf("[] 로 지운 뒤:\n%q\n기대\n%q", got, want)
	}
	// 손으로 쓴 결정은 CLI 에서 하위 코드와 함께 거절된다(400 card_convention).
	hand := "### 질문\nq\n### 배경\nb\n### 보기: A\nx\n### 보기: B\ny\n선택: A / B\n"
	if code, out := h.run(hand, "add", "--id", "c-hand", "--title", "t", "--body", "-"); code != 1 ||
		!strings.Contains(out, "card_convention") || !strings.Contains(out, "decision_handwritten") {
		t.Fatalf("손 꼴 add rc=%d:\n%s", code, out)
	}

	// MCP: body 없이 decision 만.
	rig := newMCPRig(t, h, "cc-mcp-card")
	fr := mcpServe(t, rig, mcpCall("add", map[string]any{"id": "c-mcp", "title": "t", "decision": d}))
	if len(fr) != 1 || fr[0].Error != nil || strings.Contains(string(fr[0].Result), `"isError":true`) {
		t.Fatalf("MCP add: %+v %s", fr, fr[0].Result)
	}
	if got := h.item("c-mcp").Body; got != want {
		t.Fatalf("MCP 저장 바이트:\n%q\n기대\n%q", got, want)
	}
	fr = mcpServe(t, rig, mcpCall("amend", map[string]any{"item_id": "c-mcp", "reason": "r", "lines": map[string]any{"human": []string{"보드에서 고른다"}}}))
	if len(fr) != 1 || strings.Contains(string(fr[0].Result), `"isError":true`) || h.item("c-mcp").Body != withHuman {
		t.Fatalf("MCP amend lines: %s\n%q", fr[0].Result, h.item("c-mcp").Body)
	}
	// MCP finish: 후속에 body 와 decision 을 함께 - 후속 카드 저장 바이트가 Compose(body, decision) 이다(칸 싣기를 빠뜨리면 결정 없는 카드다).
	fr = mcpServe(t, rig,
		mcpCall("add", map[string]any{"id": "c-mcp-lead", "title": "t", "body": "b"}),
		mcpCall("pick", map[string]any{"item_id": "c-mcp-lead"}),
		mcpCall("finish", map[string]any{"item_id": "c-mcp-lead", "outcome": "done", "body": "판단",
			"followups": []any{map[string]any{"id": "c-mcp-fu", "title": "고르기", "body": "앞 글", "decision": d}}}))
	for i := range fr {
		if txt, isErr := mcpText(t, fr[i]); isErr {
			t.Fatalf("MCP %d: %s", i, txt)
		}
	}
	if got, want := h.item("c-mcp-fu").Body, board.Compose("앞 글", board.CardFields{Decision: d}); got != want {
		t.Fatalf("MCP finish 후속 저장 바이트:\n%q\n기대\n%q", got, want)
	}
}

func TestWriteRecordDefinite(t *testing.T) {
	cases := []struct {
		err  error
		want bool
	}{
		{nil, false},
		{&APIError{Status: 400, Code: "card_convention"}, true},
		{&APIError{Status: 404, Code: cardFieldsUnsupported}, true},
		{&APIError{Status: 500, Code: "card_compose_failed"}, false},
		{ErrOutcomeUnknown, false},
		{errors.New("망"), false},
	}
	for i, c := range cases {
		if got := (&writeRecord{Err: c.err}).definitelyRefused(); got != c.want {
			t.Errorf("%d: %v → %v", i, c.err, got)
		}
	}
	r := &writeRecord{Err: &APIError{Status: 400, Code: "card_convention",
		Raw: `{"error":{"code":"card_convention","problems":[{"code":"decision_handwritten","text":"비밀 글"},{"code":"Bad Code!"}]}}`}}
	if st, code, sub := r.refusalCodes(); st != 400 || code != "card_convention" || len(sub) != 1 || sub[0] != "decision_handwritten" {
		t.Errorf("refusalCodes: %d %q %v", st, code, sub)
	}
}

// --decision 의 출처 꼴(origin)은 질문 도구 훅 몫이라 CLI 가 거절한다(추천 필수를 건너뛰는 길을 사람 셸에 안 연다).
func TestParseCardFlagsRefusesTheDecisionOrigin(t *testing.T) {
	_, _, err := parseCardFlags(map[string]bool{"decision": true},
		`{"question":"q","background":"b","options":[{"name":"A","body":"a"},{"name":"B","body":"b"}],"recommend":{"name":"","why":""},"origin":"tool"}`, "")
	if err == nil || !strings.Contains(err.Error(), "origin") {
		t.Fatalf("origin 을 받았다: %v", err)
	}
}
