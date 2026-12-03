package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/kweiza/flightdeck/internal/auth"
	"github.com/kweiza/flightdeck/internal/service"
	"github.com/kweiza/flightdeck/internal/store"
)

// TestParentSeam 은 `fd parent` 가 실제 서버 조립(라우트 · 본문 해석 · 인가 · 판정)을 끝까지 지나는지 잰다. 본문 필드 이름
// (itemParentReq)이 서버의 itemParentRequest 와 어긋나면 서버가 400 을 내므로 첫 단정에서 빨갛다.
//
//   - 붙이기 · 펴기 · 같은 값(바뀐 것 없음) · 떼기의 결과 줄은 응답의 실제 앞 → 뒤다. --expect · --expect-none 이 어긋나면 409 이고
//     쓰기 0 이다.
//   - 인자 거절은 요청 0(종료 2)이다. 공용 토큰은 403 parent_forbidden 이다(새 권한 없음).
//   - 능력 표지를 못 읽거나 없으면 POST 0 이다. 라우트를 모르는 서버의 평문 404 · JSON no_route 와 새 서버의 진짜 parent_missing 은
//     서로 다른 줄이다.
//   - 27→26 내림 거절이 안내하는 `fd parent <항목> --none` 을 실제 파서로 불러, 부모 프로젝트만 찬 반쪽 행을 비워 내림을 실제로 푼다.
func TestParentSeam(t *testing.T) {
	const shared = "harness-shared-token"
	h := newHarnessAuth(t, shared)
	h.env["FD_TOKEN"] = shared
	dev, err := auth.NewToken(auth.DeviceToken)
	if err != nil {
		t.Fatal(err)
	}
	at := time.Now().UTC().Format("2006-01-02T15:04:05.000000Z")
	for _, q := range []string{
		`INSERT INTO account(id, login, display_name, role, created_at) VALUES ('owner', 'owner', 'owner', 'admin', '` + at + `')`,
		`INSERT INTO machine(id, hostname, first_seen, last_seen, account_id, name, token_hash, token_prefix)
		 VALUES ('m-o', 'm-o', '` + at + `', '` + at + `', 'owner', 'm-o', '` + auth.Hash(dev) + `', '` + auth.Prefix(dev) + `')`,
	} {
		if _, err := h.st.DB().Exec(q); err != nil {
			t.Fatalf("준비 실패: %v", err)
		}
	}
	var mu sync.Mutex
	hits := map[string]int{}
	var mode atomic.Value // "" | plain404 | noroute | oldhealth
	mode.Store("")
	var plainShape string
	isParent := func(r *http.Request) bool {
		return r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/parent")
	}
	h.down()
	h.wrap = func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			mu.Lock()
			hits[r.Method+" "+r.URL.Path]++
			mu.Unlock()
			switch m := mode.Load().(string); {
			case m == "plain404" && isParent(r):
				// 이 라우트를 모르는 서버의 실제 응답(화면 Fallback): 이 서버도 모르는 경로로 바꿔 같은 조립에 넘긴다.
				old := r.Clone(r.Context())
				old.URL.Path, old.URL.RawPath = strings.TrimSuffix(r.URL.Path, "/parent")+"/parent-unknown-to-this-server", ""
				rec := httptest.NewRecorder()
				next.ServeHTTP(rec, old)
				mu.Lock()
				plainShape = fmt.Sprintf("%d %s", rec.Code, rec.Header().Get("Content-Type"))
				mu.Unlock()
				maps.Copy(w.Header(), rec.Header())
				w.WriteHeader(rec.Code)
				_, _ = w.Write(rec.Body.Bytes())
				return
			case m == "noroute" && isParent(r):
				// 화면 Fallback 없는 조립(API 만)의 모르는 경로 응답 꼴(api.handleUnmatched).
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusNotFound)
				_, _ = io.WriteString(w, `{"error":{"code":"no_route","message":"그런 표면이 없다","guidance":"정본 표면은 /api/v1/ 아래에 있다."}}`)
				return
			case strings.HasPrefix(m, "body:") && isParent(r):
				// 결과가 아닌 2xx(앞단이 지은 응답 · 꼴이 바뀐 서버): 원장에는 아무것도 안 쓴다.
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusOK)
				_, _ = io.WriteString(w, strings.TrimPrefix(m, "body:"))
				return
			case m == "oldhealth" && r.URL.Path == "/healthz":
				rec := httptest.NewRecorder()
				next.ServeHTTP(rec, r)
				var body map[string]any
				_ = json.Unmarshal(rec.Body.Bytes(), &body)
				delete(body, "item_parent")
				raw, _ := json.Marshal(body)
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(rec.Code)
				_, _ = w.Write(raw)
				return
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
	posts := func() int {
		mu.Lock()
		defer mu.Unlock()
		n := 0
		for k, v := range hits {
			if strings.HasPrefix(k, "POST ") && strings.HasSuffix(k, "/parent") {
				n += v
			}
		}
		return n
	}
	withSess := maps.Clone(h.env)
	withSess["FD_TOKEN"] = dev
	asOwner := maps.Clone(withSess)
	delete(asOwner, "CLAUDE_CODE_SESSION_ID") // 부모 쓰기는 via=cli 로 잰다(세션은 add 가 프로젝트를 등록하려고 연다)
	for _, id := range []string{"root", "mid", "kid", "half"} {
		if code, out := h.runEnv(withSess, "", "add", "--id", id, "--title", "제목", "--body", "본문"); code != 0 {
			t.Fatalf("전제 add %s rc=%d:\n%s", id, code, out)
		}
	}
	parentCell := func(id string) string {
		var pp, pid *string
		if err := h.st.DB().QueryRow(`SELECT parent_project, parent_id FROM item WHERE project = $1 AND id = $2`, h.project, id).Scan(&pp, &pid); err != nil {
			t.Fatal(err)
		}
		s := func(p *string) string {
			if p == nil {
				return "-"
			}
			return *p
		}
		return s(pp) + ":" + s(pid)
	}
	fdp := func(args ...string) (int, string) {
		return h.runEnv(asOwner, "", append([]string{"parent"}, args...)...)
	}

	if code, out := fdp("mid", "root"); code != 0 || !strings.Contains(out, "parent mid: 부모 없음 → root (via cli)") {
		t.Fatalf("붙이기 rc=%d:\n%s", code, out)
	}
	if code, out := fdp("kid", "mid", "--expect-none"); code != 0 ||
		!strings.Contains(out, "parent kid: 부모 없음 → root - 고른 부모 mid 가 다른 카드의 자식이라 그 뿌리 밑으로 폈다") {
		t.Fatalf("펴지는 붙이기 rc=%d:\n%s", code, out)
	}
	if code, out := fdp("kid", "root"); code != 0 || !strings.Contains(out, "parent kid: 바뀐 것 없음(이미 root)") {
		t.Fatalf("같은 값 rc=%d:\n%s", code, out)
	}
	if code, out := fdp("kid", "--none", "--expect-none"); code != 1 || !strings.Contains(out, "409 "+service.CodeParentMismatch) ||
		parentCell("kid") != "-:root" {
		t.Fatalf("어긋난 --expect-none rc=%d(칸 %s):\n%s", code, parentCell("kid"), out)
	}
	if code, out := fdp("kid", "--none", "--expect", "mid"); code != 1 || !strings.Contains(out, "409 "+service.CodeParentMismatch) {
		t.Fatalf("어긋난 --expect rc=%d:\n%s", code, out)
	}
	if code, out := fdp("kid", "--none", "--expect", "root", "--expect-project", h.project, "--project", h.project); code != 0 ||
		!strings.Contains(out, "parent kid: root → 부모 없음") || parentCell("kid") != "-:-" {
		t.Fatalf("맞는 --expect 떼기 rc=%d:\n%s", code, out)
	}

	// 인자 거절: 요청 0, 종료 2. 빈 위치 인자는 지우고 앞당기지 않는다.
	reset()
	for _, c := range []struct {
		args []string
		want string
	}{
		{[]string{"", "root"}, "항목이 비었다"},
		{[]string{"kid", " "}, "부모가 비었다"},
		{[]string{"kid"}, "인자가 맞지 않는다"},
		{[]string{"kid", "root", "--none"}, "인자가 맞지 않는다"},
		{[]string{"kid", "--none", "--parent-project", h.project}, "--parent-project 는 --none 과 함께 쓰지 않는다"},
		{[]string{"kid", "root", "--parent-project", ""}, "--parent-project 가 비었다"},
		{[]string{"kid", "root", "--expect", "x", "--expect-none"}, "둘 중 하나다"},
		{[]string{"kid", "root", "--expect-project", h.project}, "--expect-project 는 --expect 와 함께만"},
		{[]string{"kid", "root", "--expect", ""}, "--expect 가 비었다"},
	} {
		if code, out := fdp(c.args...); code != 2 || !strings.Contains(out, c.want) || !strings.Contains(out, "쓰기 0") {
			t.Fatalf("인자 %q rc=%d(2 · %q):\n%s", c.args, code, c.want, out)
		}
	}
	mu.Lock()
	n := len(hits)
	mu.Unlock()
	if n != 0 {
		t.Fatalf("인자 거절에 요청이 나갔다: %v", hits)
	}

	// 공용 토큰(계정 없음): 403 parent_forbidden - 새 권한 없음.
	asShared := maps.Clone(asOwner)
	asShared["FD_TOKEN"] = shared
	if code, out := h.runEnv(asShared, "", "parent", "kid", "root"); code != 1 || !strings.Contains(out, "403 "+store.CodeParentForbidden) ||
		parentCell("kid") != "-:-" {
		t.Fatalf("공용 토큰 rc=%d:\n%s", code, out)
	}

	// 능력 표지 없음: POST 0. 라우트 없는 서버(평문 404 · no_route)와 진짜 parent_missing 은 다른 줄이다(각 POST 1).
	mode.Store("oldhealth")
	reset()
	if code, out := fdp("kid", "root"); code != 1 || !strings.Contains(out, "item_parent 표지가 없다") || !strings.Contains(out, "쓰기 0") ||
		posts() != 0 {
		t.Fatalf("표지 없는 서버 rc=%d post=%d:\n%s", code, posts(), out)
	}
	for _, c := range []struct{ mode, want string }{
		{"plain404", "부모를 바꾸지 못했다: 404 (코드 없음) - 서버 판이 이 판보다 낮을 수 있다"},
		{"noroute", "부모를 바꾸지 못했다: 서버가 이 판보다 낮다 - 카드 부모 바꾸기가 없다"},
		{"", "부모를 바꾸지 못했다: 404 parent_missing - " + parentCodeWords["parent_missing"]},
	} {
		mode.Store(c.mode)
		reset()
		target := "root"
		if c.mode == "" {
			target = "ghost"
		}
		code, out := fdp("kid", target)
		if code != 1 || !strings.Contains(out, c.want) || posts() != 1 || parentCell("kid") != "-:-" {
			t.Fatalf("%q rc=%d post=%d:\n%s", c.mode, code, posts(), out)
		}
	}
	// 2xx 인데 이 요청의 결과가 아니면(빈 객체 · null · 다른 카드) 성공 줄 · 종료 0 이 아니라 「결과 미확인」과 그 카드의 show 다.
	for _, body := range []string{`{}`, `null`,
		`{"project":"` + h.project + `","item":"other","before":null,"after":null,"unchanged":false,"via":"cli"}`} {
		mode.Store("body:" + body)
		reset()
		code, out := fdp("kid", "root")
		if code != 1 || !strings.Contains(out, "부모 쓰기 결과 미확인") || strings.Contains(out, "parent kid:") ||
			!strings.Contains(out, "`fd show 'kid' --project '"+h.project+"'`") || posts() != 1 || parentCell("kid") != "-:-" {
			t.Fatalf("결과 아닌 2xx %s rc=%d post=%d:\n%s", body, code, posts(), out)
		}
	}
	mode.Store("")
	mu.Lock()
	shape := plainShape
	mu.Unlock()
	if shape != "404 text/plain; charset=utf-8" {
		t.Fatalf("대조 전제: 평문 404 흉내가 %q 를 냈다", shape)
	}
	mode.Store("")

	// 반쪽 행(부모 프로젝트만 참): 27→26 내림이 거절되고, 그 거절이 안내하는 명령이 실제로 칸을 비워 내림이 선다.
	if _, err := h.st.DB().Exec(`UPDATE item SET parent_project = 'zz' WHERE project = $1 AND id = 'half'`, h.project); err != nil {
		t.Fatal(err)
	}
	if code, out := fdp("mid", "--none"); code != 0 {
		t.Fatalf("mid 떼기 rc=%d:\n%s", code, out)
	}
	quiet := slog.New(slog.NewTextHandler(io.Discard, nil))
	h.down()
	err = store.MigrateTo(context.Background(), h.db, 26, quiet)
	if err == nil || !strings.Contains(err.Error(), "item.parent_project 1행") || !strings.Contains(err.Error(), "`fd parent <항목> --none`") ||
		!strings.Contains(err.Error(), "계정 기기 토큰(fd login)이 필요하다") {
		t.Fatalf("반쪽 행의 27→26 내림: %v", err)
	}
	h.up()
	if code, out := fdp("half", "--none"); code != 0 || !strings.Contains(out, "parent half: 부모 없음 → 부모 없음 - 부모 id 없이 부모 프로젝트만 찬 칸을 비웠다") ||
		parentCell("half") != "-:-" {
		t.Fatalf("반쪽 행 떼기 rc=%d(칸 %s):\n%s", code, parentCell("half"), out)
	}
	h.down()
	if err := store.MigrateTo(context.Background(), h.db, 26, quiet); err != nil {
		t.Fatalf("반쪽 행을 비운 뒤 27→26 내림: %v", err)
	}
}

// TestParentIsRefusedOfflineAndKeyIsNotStable 은 부모 쓰기가 아웃박스에 안 쌓이고(지금 부모를 보고 하는 판단이다) 멱등 키를 실행마다
// 새로 지으며, 결과 모름의 확인 명령이 그 카드의 show(대상 프로젝트)인지 본다.
func TestParentIsRefusedOfflineAndKeyIsNotStable(t *testing.T) {
	if v := JudgeOffline(CmdParent); v.Mode != OfflineRefuse || strings.TrimSpace(v.Reason) == "" {
		t.Fatalf("열화 처방 %+v - 거절이고 사유가 있어야 한다", v)
	}
	if ok, _ := OutboxEligible(CmdParent, itemParentPath("kid")); ok {
		t.Error("아웃박스 적격으로 판정했다")
	}
	if stable, reason := IdempotencyStable(CmdParent); stable || strings.Contains(reason, "모르는 명령") {
		t.Fatalf("멱등 키 고정 %v(%s) - 실행마다 새 키여야 하고 자기 사유가 있어야 한다", stable, reason)
	}
	path := itemParentPath("it 1")
	if got := itemParentTarget(path); got != "it 1" {
		t.Fatalf("경로 왕복: %q", got)
	}
	for _, c := range []struct {
		body []byte
		want string
	}{
		{[]byte(`{"project":"other proj","parent":null}`), "`fd show 'it 1' --project 'other proj'` 으로"},
		{[]byte(`{"parent":null}`), "`fd show 'it 1'` 으로"},
		{[]byte(`not json`), "`fd show 'it 1'` 으로"},
	} {
		if got := OutcomeUnknownReason(CmdParent, path, c.body); !strings.Contains(got, c.want) {
			t.Errorf("본문 %q: %q - %q 를 담아야 한다", c.body, got, c.want)
		}
	}
	if got := OutcomeUnknownReason(CmdParent, "/api/v1/elsewhere", nil); !strings.Contains(got, "`fd show <항목>` 으로") {
		t.Errorf("항목을 못 집은 경로: %q", got)
	}
}
