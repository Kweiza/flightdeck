package main

import (
	"maps"
	"net/http"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/kweiza/flightdeck/internal/auth"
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

// TestProjectSubSeam 은 `fd project sub` 가 실제 서버 조립(라우트 · 본문 해석 · 인가)을 끝까지 지나는지 잰다. 본문 필드 이름
// (subprojectReq)이 서버의 subprojectRequest 와 어긋나면 서버가 0값을 받아 400 이 나므로 첫 단정에서 빨갛다.
//
//   - 세션 환경이 있으면 그 세션을 서버에서 찾아 본문에 싣고(via=session), 세션을 열지 않는다(POST /api/v1/sessions 0).
//   - 세션 환경이 없으면 via=cli 다.
//   - --rev 는 줄 때만 보낸다: 안 주면 머리가 몇이든 쓰이고, 0 을 주면 0 을 보내 409 다.
//   - 세션 환경의 세션이 서버에 없으면 아무것도 안 보낸다. 공용 토큰은 403 한 줄이다.
//   - 라우트를 모르는 서버(no_route)면 서버를 올리라고 말한다.
func TestProjectSubSeam(t *testing.T) {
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
	var noRoute atomic.Bool
	h.down()
	h.wrap = func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			key := r.Method + " " + r.URL.Path
			mu.Lock()
			hits[key]++
			mu.Unlock()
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
	want := []string{"1 session " + sess, "2 cli -", "3 cli -"}
	if got := h.subprojectRevisions(); !slices.Equal(got, want) {
		t.Fatalf("개정 %q, %q 여야 한다", got, want)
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

	noRoute.Store(true)
	resetHits()
	if code, out := h.runEnv(noSess, "", "project", "sub", "set", "api", "api", "--reason", "api"); code != 1 ||
		!strings.Contains(out, "서버가 이 판보다 낮다 - 서브 프로젝트가 없다(/fd-update 로 서버를 올려라)") {
		t.Fatalf("라우트를 모르는 서버 rc=%d:\n%s", code, out)
	}
	if n := hitsOf(openSession); n != 0 {
		t.Fatalf("라우트를 모르는 서버에 세션 열기가 %d 번 나갔다", n)
	}
	if got := h.subprojectRevisions(); len(got) != 3 {
		t.Fatalf("거절 뒤 개정이 %d 개다(3 이어야 한다): %q", len(got), got)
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
