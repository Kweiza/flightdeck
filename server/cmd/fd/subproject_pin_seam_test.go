package main

import (
	"database/sql"
	"fmt"
	"maps"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/kweiza/flightdeck/internal/auth"
	"github.com/kweiza/flightdeck/internal/judge"
	"github.com/kweiza/flightdeck/internal/service"
	"github.com/kweiza/flightdeck/internal/shellq"
)

// pinOfCard 는 원장의 카드 고정이다(NULL 이면 "-").
func (h *harness) pinOfCard(id string) string {
	h.t.Helper()
	var pin sql.NullString
	if err := h.st.DB().QueryRow(`SELECT subproject_pin FROM item WHERE project = $1 AND id = $2`, h.project, id).Scan(&pin); err != nil {
		h.t.Fatalf("고정 조회 실패: %v", err)
	}
	if !pin.Valid {
		return "-"
	}
	return pin.String
}

// TestProjectSubPinSeam 은 `fd project sub pin` 이 실제 서버 조립(라우트 · 본문 해석 · 인가 · 갈래 판정)을 끝까지 지나는지 잰다.
// 본문 필드 이름(subprojectPinReq)이 서버의 subprojectPinRequest 와 어긋나면 서버가 0값을 받아 400 이 나므로 첫 단정에서 빨갛다.
//
//   - 세션 환경이 있으면 via=session, 없으면 via=cli. 결과 줄은 앞 → 뒤 · 지금 갈래다. 같은 값은 「바뀐 것 없음」이다.
//   - ls 는 갈래마다 열린 카드 수 · 고정 수, rm 은 그 이름에 고정돼 있던 카드 수, show 는 갈래 줄 · 잃은 고정 줄을 낸다.
//   - 빈 위치 인자 · 맞지 않는 인자는 쓰기 0 이다.
//   - 라우트를 모르는 옛 서버(화면 Fallback 의 평문 404 - 코드 없음)면 서버 판을 보고 올리라고 말하고, 쌓인 판단도 안 보낸다(이
//     실행의 쓰기 0).
//   - 보낸 뒤 응답을 잃으면 「결과 모름」이고 확인 명령은 그 카드의 show(대상 프로젝트)다.
func TestProjectSubPinSeam(t *testing.T) {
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
	var oldShape string // 옛 서버 흉내가 실제로 낸 응답의 상태 · 꼴(대조 전제)
	var noRoute, cut atomic.Bool
	isPin := func(r *http.Request) bool {
		return r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/subproject")
	}
	h.down()
	h.wrap = func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			mu.Lock()
			hits[r.Method+" "+r.URL.Path]++
			mu.Unlock()
			if cut.Load() && isPin(r) {
				next.ServeHTTP(httptest.NewRecorder(), r) // 서버는 처리했고 응답만 잃는다
				if conn, _, err := w.(http.Hijacker).Hijack(); err == nil {
					_ = conn.Close()
				}
				return
			}
			if noRoute.Load() && isPin(r) {
				// 이 라우트를 모르는 서버(0.67)의 실제 응답: 같은 조립(게이트 · 멱등 · 화면 Fallback)이 모르는 경로를 받은 것이다.
				// 이 서버도 모르는 경로로 바꿔 같은 핸들러에 넘긴다 - 손으로 지은 본문이 아니다.
				old := r.Clone(r.Context())
				old.URL.Path, old.URL.RawPath = strings.TrimSuffix(r.URL.Path, "/subproject")+"/subproject-unknown-to-this-server", ""
				rec := httptest.NewRecorder()
				next.ServeHTTP(rec, old)
				mu.Lock()
				oldShape = fmt.Sprintf("%d %s", rec.Code, rec.Header().Get("Content-Type"))
				mu.Unlock()
				maps.Copy(w.Header(), rec.Header())
				w.WriteHeader(rec.Code)
				_, _ = w.Write(rec.Body.Bytes())
				return
			}
			next.ServeHTTP(w, r)
		})
	}
	h.up()
	hitsOf := func(key string) int {
		mu.Lock()
		defer mu.Unlock()
		return hits[key]
	}
	resetHits := func() {
		mu.Lock()
		clear(hits)
		mu.Unlock()
	}
	const (
		pinWrite  = "POST /api/v1/items/card/subproject"
		judgments = "POST /api/v1/judgments"
	)

	asOwner := maps.Clone(h.env)
	asOwner["FD_TOKEN"] = dev
	if code, out := h.runEnv(asOwner, "", "add", "--id", "card", "--title", "제목", "--body", "본문", "--path", "board/a.go"); code != 0 {
		t.Fatalf("전제 구성 실패 - add rc=%d:\n%s", code, out)
	}
	var sess string
	if err := h.st.DB().QueryRow(`SELECT id FROM session WHERE machine_id = 'm-o'`).Scan(&sess); err != nil {
		t.Fatalf("기기 m-o 의 세션을 못 찾았다: %v", err)
	}
	noSess := maps.Clone(asOwner)
	delete(noSess, "CLAUDE_CODE_SESSION_ID")
	for _, def := range [][]string{{"board", "board/"}, {"hooks", "hooks/"}} {
		if code, out := h.runEnv(noSess, "", "project", "sub", "set", def[0], def[1], "--reason", "나눈다"); code != 0 {
			t.Fatalf("정의 %s rc=%d:\n%s", def[0], code, out)
		}
	}

	resetHits()
	code, out := h.runEnv(asOwner, "", "project", "sub", "pin", "card", "hooks")
	if code != 0 || !strings.Contains(out, "pin card: 자동 → hooks · 지금 갈래: 서브 프로젝트 hooks (사람이 고정) (via session "+sess+")") {
		t.Fatalf("세션 환경의 pin rc=%d:\n%s", code, out)
	}
	if n, w := hitsOf("POST /api/v1/sessions"), hitsOf(pinWrite); n != 0 || w != 1 {
		t.Fatalf("세션 열기 %d 번 · 고정 쓰기 %d 번(0 · 1 이어야 한다)", n, w)
	}
	if code, out := h.runEnv(noSess, "", "project", "sub", "pin", "card", "hooks"); code != 0 ||
		!strings.Contains(out, "pin card: 바뀐 것 없음(이미 hooks) · 지금 갈래: 서브 프로젝트 hooks (사람이 고정) (via cli)") {
		t.Fatalf("같은 고정 rc=%d:\n%s", code, out)
	}
	if code, out := h.runEnv(noSess, "", "project", "sub", "ls"); code != 0 ||
		!strings.Contains(out, "열린 카드(진행 중 포함): board 0 · hooks 1(고정 1) · 프로젝트 몫 0") {
		t.Fatalf("ls 갈래 셈 rc=%d:\n%s", code, out)
	}
	if code, out := h.runEnv(noSess, "", "project", "sub", "rm", "hooks", "--reason", "접는다"); code != 0 ||
		!strings.Contains(out, "이 이름에 고정돼 있던 카드 열림 1 · 닫힘 0 장은 이제 자동으로 읽힌다") {
		t.Fatalf("고정된 이름의 rm rc=%d:\n%s", code, out)
	}
	if code, out := h.runEnv(noSess, "", "project", "sub", "ls"); code != 0 ||
		!strings.Contains(out, "열린 카드(진행 중 포함): board 1 · 프로젝트 몫 0") ||
		!strings.Contains(out, "고정한 이름 hooks 가 정의에 없다(지웠다) - 열린 카드 1 장을 자동으로 읽는다") {
		t.Fatalf("rm 뒤 ls rc=%d:\n%s", code, out)
	}
	if code, out := h.runEnv(noSess, "", "show", "card"); code != 0 || !strings.Contains(out, "\n갈래: 서브 프로젝트 board\n") ||
		!strings.Contains(out, "\n고정한 서브 프로젝트 hooks 가 정의에 없다(지웠다) - 자동으로 읽는다\n") {
		t.Fatalf("잃은 고정의 show rc=%d:\n%s", code, out)
	}
	if code, out := h.runEnv(noSess, "", "project", "sub", "pin", "card", "--auto"); code != 0 ||
		!strings.Contains(out, "pin card: hooks → 자동 · 지금 갈래: 서브 프로젝트 board (via cli)") {
		t.Fatalf("--auto rc=%d:\n%s", code, out)
	}
	if got := h.pinOfCard("card"); got != "-" {
		t.Fatalf("--auto 뒤 고정 %q - 칸이 NULL 이어야 한다", got)
	}

	// 빈 위치 인자는 지우고 앞당기지 않는다 - `pin "" board` 가 board 를 항목으로 삼으면 다른 카드를 고친다. 맞지 않는 인자도 쓰기 0.
	resetHits()
	for _, c := range []struct {
		args []string
		want string
	}{
		{[]string{"", "board"}, "pin 의 항목이 비었다 - 고치지 않았다(쓰기 0)"},
		{[]string{"card", " "}, "pin 의 이름이 비었다 - 고치지 않았다(쓰기 0)"},
		{[]string{"  ", "--auto"}, "pin 의 항목이 비었다 - 고치지 않았다(쓰기 0)"},
		{[]string{"card"}, "pin 의 인자가 맞지 않는다"},
		{[]string{"card", "board", "--auto"}, "pin 의 인자가 맞지 않는다"},
	} {
		code, out := h.runEnv(noSess, "", append([]string{"project", "sub", "pin"}, c.args...)...)
		if code != 2 || !strings.Contains(out, c.want) {
			t.Fatalf("인자 %q rc=%d(2 · %q 여야 한다):\n%s", c.args, code, c.want, out)
		}
	}
	if n := len(hits); n != 0 {
		t.Fatalf("인자 거절에 요청이 %d 갈래 나갔다: %v", n, hits)
	}

	// 상태 거절은 서버 코드 그대로 다듬는다: 없는 이름 · 기대가 어긋난 고정.
	if code, out := h.runEnv(noSess, "", "project", "sub", "pin", "card", "nope"); code != 1 ||
		!strings.Contains(out, "subproject_not_found") || !strings.Contains(out, "fd project sub ls 로 정의를 본다") {
		t.Fatalf("없는 이름 rc=%d:\n%s", code, out)
	}

	// 라우트를 모르는 옛 서버(0.67 - 모르는 경로는 화면 Fallback 의 평문 404 다): 고정 POST 가 Flush 보다 먼저라 쌓인 판단도 안
	// 나간다(이 실행의 쓰기 0).
	ob := newOutbox(envOf(noSess), h.home)
	h.down()
	if code, out := h.runEnv(noSess, "", "note", "--kind", "decision", "--body", "쌓인 판단"); code != 0 || !strings.Contains(out, "아웃박스에 쌓았다") {
		t.Fatalf("오프라인 note rc=%d:\n%s", code, out)
	}
	h.up()
	if pend, err := ob.List(); err != nil || len(pend) != 1 {
		t.Fatalf("전제가 깨졌다 - 아웃박스 %d 건(err=%v), 1 건이어야 한다", len(pend), err)
	}
	noRoute.Store(true)
	resetHits()
	if code, out := h.runEnv(noSess, "", "project", "sub", "pin", "card", "board"); code != 1 ||
		!strings.Contains(out, "고정을 바꾸지 못했다: 404 (코드 없음) - 서버 판이 이 판보다 낮을 수 있다") ||
		!strings.Contains(out, "/fd-update 로 서버를 올려라") {
		t.Fatalf("라우트를 모르는 서버 rc=%d:\n%s", code, out)
	}
	mu.Lock()
	shape := oldShape
	mu.Unlock()
	if shape != "404 text/plain; charset=utf-8" {
		t.Fatalf("대조 전제가 깨졌다 - 옛 서버 흉내의 응답이 %q 다(화면 Fallback 의 평문 404 여야 한다)", shape)
	}
	if j, w := hitsOf(judgments), hitsOf(pinWrite); j != 0 || w != 1 {
		t.Fatalf("옛 서버의 404 에 판단 POST %d 번 · 고정 POST %d 번(0 · 1 이어야 한다)", j, w)
	}
	if pend, err := ob.List(); err != nil || len(pend) != 1 {
		t.Fatalf("옛 서버의 404 뒤 아웃박스 %d 건(err=%v) - 그대로 1 건이어야 한다", len(pend), err)
	}
	noRoute.Store(false)
	resetHits()
	if code, out := h.runEnv(noSess, "", "project", "sub", "pin", "card", "board"); code != 0 {
		t.Fatalf("대조 고정 rc=%d:\n%s", code, out)
	}
	if j, w := hitsOf(judgments), hitsOf(pinWrite); j != 1 || w != 1 {
		t.Fatalf("대조 고정의 판단 POST %d 번 · 고정 POST %d 번(1 · 1 이어야 한다 - 0 이면 위 단정이 헛돈다)", j, w)
	}

	// 보낸 뒤 응답을 잃으면 「못 고쳤다」가 아니라 「결과 모름」이다 - 서버는 실제로 고쳤다.
	cut.Store(true)
	if code, out := h.runEnv(noSess, "", "project", "sub", "pin", "card", "--auto"); code != 1 ||
		!strings.Contains(out, "결과 모름 — `fd show 'card' --project "+shellq.Quote(h.project)+"` 으로 확인 뒤 다시") ||
		strings.Contains(out, "바꾸지 못했다") {
		t.Fatalf("응답을 잃은 고정 rc=%d:\n%s", code, out)
	}
	if got := h.pinOfCard("card"); got != "-" {
		t.Fatalf("응답을 잃은 고정 뒤 %q - 서버는 처리했다(자동이어야 한다)", got)
	}
}

// TestProjectSubPinIsRefusedOfflineAndKeyIsNotStable 은 고정 쓰기가 아웃박스에 안 쌓이고(지금 정의 · 기대 고정을 보고 하는
// 판단이다), 멱등 키를 실행마다 새로 짓는지 본다.
func TestProjectSubPinIsRefusedOfflineAndKeyIsNotStable(t *testing.T) {
	if v := JudgeOffline(CmdProjectSubPin); v.Mode != OfflineRefuse || strings.TrimSpace(v.Reason) == "" {
		t.Fatalf("열화 처방 %+v - 거절이고 사유가 있어야 한다", v)
	}
	if ok, _ := OutboxEligible(CmdProjectSubPin, subprojectPinPath("card")); ok {
		t.Error("아웃박스 적격으로 판정했다")
	}
	if stable, reason := IdempotencyStable(CmdProjectSubPin); stable || strings.Contains(reason, "모르는 명령") {
		t.Fatalf("멱등 키 고정 %v(%s) - 실행마다 새 키여야 하고 자기 사유가 있어야 한다", stable, reason)
	}
}

// TestPinOutcomeUnknownNamesTheCardShow 는 고정의 결과 모름 확인 명령이 그 카드의 show 이고, 대상 프로젝트를 본문에서 집는지 본다
// (--project 로 다른 프로젝트 카드를 고정했으면 이 저장소의 show 로는 못 본다).
func TestPinOutcomeUnknownNamesTheCardShow(t *testing.T) {
	path := subprojectPinPath("it 1")
	cases := []struct {
		body []byte
		want string
	}{
		{[]byte(`{"project":"other proj","name":"board"}`), "`fd show 'it 1' --project 'other proj'` 으로"},
		{[]byte(`{"name":"board"}`), "`fd show 'it 1'` 으로"},
		{nil, "`fd show 'it 1'` 으로"},
		{[]byte(`not json`), "`fd show 'it 1'` 으로"},
	}
	for _, c := range cases {
		if got := OutcomeUnknownReason(CmdProjectSubPin, path, c.body); !strings.Contains(got, c.want) {
			t.Errorf("본문 %q: %q - %q 를 담아야 한다", c.body, got, c.want)
		}
	}
	if got := OutcomeUnknownReason(CmdProjectSubPin, "/api/v1/elsewhere", nil); !strings.Contains(got, "`fd show <항목>` 으로") {
		t.Errorf("항목을 못 집은 경로: %q", got)
	}
}

// TestPinDoneLines 는 결과 한 줄의 꼴이다(순수 함수).
func TestPinDoneLines(t *testing.T) {
	hooks, auto := "hooks", ""
	r := service.PinResult{Item: "c", Before: &auto, After: &hooks, Via: "cli"}
	r.Subproject.Why = "none"
	if got := pinDone(r, true); got != "pin c: 자동 → hooks · 첫 처리 당시 갈래: 없음(서브 프로젝트 정의 · 멤버가 없다) (via cli) - 같은 요청의 재시도라 처음 응답을 다시 냈다" {
		t.Fatalf("재생 줄: %q", got)
	}
}

// TestSubprojectRmAndBranchLines 는 rm 결과의 푼 고정 글과 ls 갈래 줄의 꼴이다(순수 함수): 셈 칸이 없는 rm 은 「풀린 고정 0」, set 은
// 고정 글이 없다. 살아 있는 갈래가 없으면 「열린 카드」 줄이 없고(가려진 정의 줄은 남는다), 집계 칸이 없는 응답(옛 서버)은 아무
// 줄도 없다.
func TestSubprojectRmAndBranchLines(t *testing.T) {
	ch := &service.SubprojectChange{Name: "board", Before: []string{"board"}}
	if got := subprojectDone(service.SubprojectResult{Op: "rm", Rev: 3, Via: "cli", Change: ch}, false); !strings.HasSuffix(got, " - 풀린 고정 0") {
		t.Fatalf("셈 없는 rm: %q", got)
	}
	pinned := subprojectDone(service.SubprojectResult{Op: "rm", Rev: 3, Via: "cli", Change: ch,
		Pinned: &service.SubprojectPinnedView{Open: 2, Closed: 1}}, false)
	if !strings.Contains(pinned, "열림 2 · 닫힘 1 장은 이제 자동으로 읽힌다") || strings.Contains(pinned, "풀린 고정 0") {
		t.Fatalf("셈 있는 rm: %q", pinned)
	}
	if got := subprojectDone(service.SubprojectResult{Op: "set", Rev: 3, Via: "cli", Change: ch}, false); strings.Contains(got, "고정") {
		t.Fatalf("set 에 고정 글: %q", got)
	}
	var b strings.Builder
	renderSubprojectBranches(&b, service.SubprojectBranches{Branches: []service.SubprojectBranchCount{}, ProjectShareOpen: 3,
		Shadowed: []judge.SubprojectShadow{{Name: "api", Code: judge.SubprojectNameTaken}}})
	if got := b.String(); strings.Contains(got, "열린 카드") || !strings.Contains(got, "가려진 정의: api") {
		t.Fatalf("살아 있는 갈래 없는 ls:\n%s", got)
	}
	b.Reset()
	renderSubprojectBranches(&b, service.SubprojectBranches{ProjectShareOpen: 3})
	if b.Len() != 0 {
		t.Fatalf("집계 칸 없는 응답에 줄이 나왔다:\n%s", b.String())
	}
	b.Reset()
	renderSubprojectBranches(&b, service.SubprojectBranches{Branches: []service.SubprojectBranchCount{{Kind: judge.BranchSubproject, Name: "board", Open: 1}},
		ProjectShareOpen: 2})
	if got := b.String(); got != "열린 카드(진행 중 포함): board 1 · 프로젝트 몫 2\n" {
		t.Fatalf("갈래 있는 ls: %q", got)
	}
}
