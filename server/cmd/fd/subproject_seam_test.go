package main

import (
	"maps"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/kweiza/flightdeck/internal/auth"
	"github.com/kweiza/flightdeck/internal/shellq"
)

// subprojectRevisions 는 원장의 개정 행을 「rev via 세션」 줄로 낸다(오래된 것부터).
func (h *harness) subprojectRevisions() []string {
	h.t.Helper()
	rows, err := h.st.DB().Query(`SELECT rev || ' ' || via || ' ' || coalesce(session_id, '-') FROM project_subproject_revision
		WHERE project = $1 ORDER BY rev`, h.project)
	if err != nil {
		h.t.Fatalf("개정 조회 실패: %v", err)
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var s string
		if err := rows.Scan(&s); err != nil {
			h.t.Fatalf("개정 읽기 실패: %v", err)
		}
		out = append(out, s)
	}
	if err := rows.Err(); err != nil {
		h.t.Fatalf("개정 조회 실패: %v", err)
	}
	return out
}

// newSubprojectOwnerHarness 는 공용 토큰을 켠 하네스와, 계정 owner(관리자)에 묶인 기기 m-o 의 토큰이다 - 서브 프로젝트 쓰기는 계정이
// 정해진 기기 토큰에서만 선다. h.env 는 공용 토큰이다.
func newSubprojectOwnerHarness(t *testing.T) (*harness, string) {
	t.Helper()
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
	return h, dev
}

// TestProjectSubSeam 은 `fd project sub` 가 실제 서버 조립(라우트 · 본문 해석 · 인가)을 끝까지 지나는지 잰다. 본문 필드 이름
// (subprojectReq)이 서버의 subprojectRequest 와 어긋나면 서버가 0값을 받아 400 이 나므로 첫 단정에서 빨갛다.
//
//   - 세션 환경이 있으면 그 세션을 서버에서 찾아 본문에 싣고(via=session), 세션을 열지 않는다(POST /api/v1/sessions 0).
//   - 세션 환경이 없으면 via=cli 다.
//   - --rev 는 줄 때만 보낸다: 안 주면 머리가 몇이든 쓰이고, 0 을 주면 0 을 보내 409 다.
//   - 세션 환경의 세션이 서버에 없으면 아무것도 안 보낸다. 공용 토큰은 403 한 줄이다.
//   - 라우트를 모르는 서버(no_route)면 서버를 올리라고 말한다.
func TestProjectSubSeam(t *testing.T) {
	h, dev := newSubprojectOwnerHarness(t)

	var mu sync.Mutex
	hits := map[string]int{}
	var noRoute, cut atomic.Bool
	h.down()
	h.wrap = func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			key := r.Method + " " + r.URL.Path
			mu.Lock()
			hits[key]++
			mu.Unlock()
			if cut.Load() && r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/subprojects") {
				next.ServeHTTP(httptest.NewRecorder(), r) // 서버는 처리했고 응답만 잃는다
				if conn, _, err := w.(http.Hijacker).Hijack(); err == nil {
					_ = conn.Close()
				}
				return
			}
			if noRoute.Load() && r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/subprojects") {
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusNotFound)
				_, _ = w.Write([]byte(`{"error":{"code":"no_route","message":"모르는 경로"}}`))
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
		openSession = "POST /api/v1/sessions"
		write       = "POST /api/v1/projects/testproj/subprojects"
	)

	asOwner := maps.Clone(h.env)
	asOwner["FD_TOKEN"] = dev
	if code, out := h.runEnv(asOwner, "", "add", "--id", "card", "--title", "제목", "--body", "본문"); code != 0 {
		t.Fatalf("전제 구성 실패 - add rc=%d:\n%s", code, out)
	}
	var sess string
	if err := h.st.DB().QueryRow(`SELECT id FROM session WHERE machine_id = 'm-o'`).Scan(&sess); err != nil {
		t.Fatalf("기기 m-o 의 세션을 못 찾았다: %v", err)
	}

	resetHits()
	code, out := h.runEnv(asOwner, "", "project", "sub", "set", "board", "board/", "--reason", "보드를 나눈다")
	if code != 0 || !strings.Contains(out, "set board: (없음) → [board] (개정 1 · via session "+sess+")") {
		t.Fatalf("세션 환경의 set rc=%d:\n%s", code, out)
	}
	if n, w := hitsOf(openSession), hitsOf(write); n != 0 || w != 1 {
		t.Fatalf("세션 열기 %d 번 · 쓰기 %d 번(0 · 1 이어야 한다)", n, w)
	}

	noSess := maps.Clone(asOwner)
	delete(noSess, "CLAUDE_CODE_SESSION_ID")
	if code, out := h.runEnv(noSess, "", "project", "sub", "rm", "board", "--reason", "접는다", "--rev", "1"); code != 0 ||
		!strings.Contains(out, "rm board: [board] → (없음) (개정 2 · via cli)") {
		t.Fatalf("세션 밖 rm --rev 1 rc=%d:\n%s", code, out)
	}
	if code, out := h.runEnv(noSess, "", "project", "sub", "set", "web", "web", "--reason", "웹", "--rev", "1"); code != 1 ||
		!strings.Contains(out, "409 subproject_rev_mismatch") || !strings.Contains(out, "지금은 개정 2 다") {
		t.Fatalf("낡은 --rev rc=%d:\n%s", code, out)
	}
	if code, out := h.runEnv(noSess, "", "project", "sub", "set", "web", "web", "--reason", "웹"); code != 0 ||
		!strings.Contains(out, "(개정 3 · via cli)") {
		t.Fatalf("--rev 없이 rc=%d(안 준 --rev 를 0 으로 보내면 409 다):\n%s", code, out)
	}
	if code, out := h.runEnv(noSess, "", "project", "sub", "set", "api", "api", "--reason", "api", "--rev", "0"); code != 1 ||
		!strings.Contains(out, "409 subproject_rev_mismatch") {
		t.Fatalf("--rev 0 rc=%d(준 0 은 보내야 한다):\n%s", code, out)
	}
	if code, out := h.runEnv(noSess, "", "project", "sub", "ls"); code != 0 || !strings.Contains(out, "개정 3") || !strings.Contains(out, "web") {
		t.Fatalf("ls rc=%d:\n%s", code, out)
	}
	if code, out := h.runEnv(noSess, "", "project", "sub", "ls", "--history", "--limit", "1"); code != 0 ||
		strings.Count(out, "\n  개정 ") != 1 || !strings.Contains(out, "  개정 3 · ") || !strings.Contains(out, "더 오래된 개정이 있다") {
		t.Fatalf("ls --history --limit 1 rc=%d(최근 한 줄과 「더 있다」여야 한다):\n%s", code, out)
	}
	if code, out := h.runEnv(noSess, "", "project", "sub", "ls", "--limit", "1"); code != 2 {
		t.Fatalf("--history 없는 --limit rc=%d:\n%s", code, out)
	}
	want := []string{"1 session " + sess, "2 cli -", "3 cli -"}
	if got := h.subprojectRevisions(); !slices.Equal(got, want) {
		t.Fatalf("개정 %q, %q 여야 한다", got, want)
	}

	// 빈 위치 인자는 지우고 앞당기지 않는다 - `set "" api src` 가 api 를 이름으로 삼으면 다른 정의를 고친다.
	resetHits()
	for _, args := range [][]string{{"set", "", "api", "src"}, {"set", "  ", "api"}, {"set", "api", "", "src"}, {"rm", ""}} {
		code, out := h.runEnv(noSess, "", append(append([]string{"project", "sub"}, args...), "--reason", "빈칸")...)
		if code != 2 || !strings.Contains(out, "비었다 - 고치지 않았다(쓰기 0)") {
			t.Fatalf("빈 위치 인자 %q rc=%d(2 여야 한다):\n%s", args, code, out)
		}
	}
	if w := hitsOf(write); w != 0 {
		t.Fatalf("빈 위치 인자에 쓰기가 %d 번 나갔다", w)
	}
	if got := h.subprojectRevisions(); !slices.Equal(got, want) {
		t.Fatalf("빈 위치 인자 뒤 개정 %q, %q 여야 한다", got, want)
	}

	resetHits()
	ghost := maps.Clone(noSess)
	ghost["FD_SESSION"] = "s-ghost"
	if code, out := h.runEnv(ghost, "", "project", "sub", "set", "api", "api", "--reason", "api"); code != 1 ||
		!strings.Contains(out, "고치지 않았다(쓰기 0): 세션 환경(FD_SESSION)의 세션") {
		t.Fatalf("없는 세션 환경 rc=%d:\n%s", code, out)
	}
	sharedNoSess := maps.Clone(h.env)
	delete(sharedNoSess, "CLAUDE_CODE_SESSION_ID")
	if code, out := h.runEnv(sharedNoSess, "", "project", "sub", "set", "api", "api", "--reason", "api"); code != 1 ||
		!strings.Contains(out, "403 subproject_forbidden") {
		t.Fatalf("공용 토큰 rc=%d:\n%s", code, out)
	}
	if w := hitsOf(write); w != 1 {
		t.Fatalf("쓰기가 %d 번 나갔다(없는 세션 환경은 0, 공용 토큰은 1 이어야 한다)", w)
	}

	// 「쓰기 0」 관문(세션 확인)은 아웃박스 Flush 보다 먼저다: 쌓인 판단이 있어도 세션 확인이 실패하면 판단 POST 도 0 이다.
	// 대조 - 같은 신원의 다음 쓰기(세션 밖)는 그 판단을 실제로 내보낸다(재생할 수 있는 항목이었다).
	const judgments = "POST /api/v1/judgments"
	ob := newOutbox(envOf(noSess), h.home)
	h.down()
	if code, out := h.runEnv(noSess, "", "note", "--kind", "decision", "--body", "쌓인 판단"); code != 0 || !strings.Contains(out, "아웃박스에 쌓았다") {
		t.Fatalf("오프라인 note rc=%d:\n%s", code, out)
	}
	h.up()
	if pend, err := ob.List(); err != nil || len(pend) != 1 {
		t.Fatalf("전제가 깨졌다 - 아웃박스 %d 건(err=%v), 1 건이어야 한다", len(pend), err)
	}
	resetHits()
	if code, out := h.runEnv(ghost, "", "project", "sub", "set", "api", "api", "--reason", "api"); code != 1 ||
		!strings.Contains(out, "고치지 않았다(쓰기 0)") {
		t.Fatalf("아웃박스가 찬 채 없는 세션 환경 rc=%d:\n%s", code, out)
	}
	if j, w := hitsOf(judgments), hitsOf(write); j != 0 || w != 0 {
		t.Fatalf("세션 확인 실패인데 판단 POST %d 번 · 정의 POST %d 번이 나갔다(둘 다 0 이어야 한다)", j, w)
	}
	if pend, err := ob.List(); err != nil || len(pend) != 1 {
		t.Fatalf("세션 확인 실패 뒤 아웃박스 %d 건(err=%v) - 그대로 1 건이어야 한다", len(pend), err)
	}
	if code, out := h.runEnv(noSess, "", "project", "sub", "set", "api", "api", "--reason", "api"); code != 0 {
		t.Fatalf("대조 쓰기 rc=%d:\n%s", code, out)
	}
	if j, w := hitsOf(judgments), hitsOf(write); j != 1 || w != 1 {
		t.Fatalf("대조 쓰기의 판단 POST %d 번 · 정의 POST %d 번(1 · 1 이어야 한다 - 0 이면 위 단정이 헛돈다)", j, w)
	}

	noRoute.Store(true)
	resetHits()
	withSess := maps.Clone(asOwner)
	withSess["FD_SESSION"] = sess
	for _, env := range []map[string]string{noSess, asOwner, withSess} {
		if code, out := h.runEnv(env, "", "project", "sub", "set", "web", "api", "--reason", "api"); code != 1 ||
			!strings.Contains(out, "서버가 이 판보다 낮다 - 서브 프로젝트가 없다(/fd-update 로 서버를 올려라)") {
			t.Fatalf("라우트를 모르는 서버 rc=%d:\n%s", code, out)
		}
	}
	if n, w := hitsOf(openSession), hitsOf(write); n != 0 || w != 3 {
		t.Fatalf("라우트를 모르는 서버에 세션 열기 %d 번 · 쓰기 %d 번(0 · 3 이어야 한다 - 세션 환경이 있어도 열지 않는다)", n, w)
	}
	if got := h.subprojectRevisions(); len(got) != 4 {
		t.Fatalf("거절 뒤 개정이 %d 개다(4 여야 한다): %q", len(got), got)
	}

	// 보낸 뒤 응답을 잃으면 「못 고쳤다」가 아니라 「결과 모름」이다 - 서버는 실제로 고쳤다.
	noRoute.Store(false)
	cut.Store(true)
	if code, out := h.runEnv(noSess, "", "project", "sub", "set", "web", "web2", "--reason", "응답을 잃는다"); code != 1 ||
		!strings.Contains(out, "결과 모름 — `fd project sub ls --history --project "+shellq.Quote(h.project)+"` 로 확인 뒤 다시") ||
		strings.Contains(out, "고치지 못했다") {
		t.Fatalf("응답을 잃은 쓰기 rc=%d:\n%s", code, out)
	}
	if got := h.subprojectRevisions(); len(got) != 5 {
		t.Fatalf("응답을 잃은 쓰기 뒤 개정이 %d 개다(5 여야 한다 - 서버는 처리했다): %q", len(got), got)
	}
}

// TestProjectSubIsRefusedOfflineAndKeyIsNotStable 은 서브 프로젝트 쓰기가 아웃박스에 안 쌓이고(지금 정의를 보고 하는 판단이다),
// 멱등 키를 실행마다 새로 짓는지 본다(같은 본문의 두 번째 실행도 새 개정이다).
func TestProjectSubIsRefusedOfflineAndKeyIsNotStable(t *testing.T) {
	if v := JudgeOffline(CmdProjectSub); v.Mode != OfflineRefuse || !strings.Contains(v.Reason, "되돌릴 수 없다") {
		t.Fatalf("열화 처방 %+v - 거절이고 사유가 왜 재생이 위험한지 말해야 한다", v)
	}
	if ok, _ := OutboxEligible(CmdProjectSub, subprojectsPath("p")); ok {
		t.Error("아웃박스 적격으로 판정했다")
	}
	if stable, reason := IdempotencyStable(CmdProjectSub); stable || strings.Contains(reason, "모르는 명령") {
		t.Fatalf("멱등 키 고정 %v(%s) - 실행마다 새 키여야 하고 자기 사유가 있어야 한다", stable, reason)
	}
}
