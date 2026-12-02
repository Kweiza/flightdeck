package api

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/kweiza/flightdeck/internal/model"
	"github.com/kweiza/flightdeck/internal/service"
	"github.com/kweiza/flightdeck/internal/store"
)

// subprojectRows 는 서브 프로젝트 쓰기가 닿을 수 있는 원장 자리의 행 수다.
type subprojectRows struct{ revisions, defs, idem, events int }

func (e *env) subprojectLedger() subprojectRows {
	e.t.Helper()
	var r subprojectRows
	if err := e.st.DB().QueryRow(`SELECT (SELECT count(*) FROM project_subproject_revision), (SELECT count(*) FROM project_subproject),
		(SELECT count(*) FROM idempotency), (SELECT count(*) FROM event)`).Scan(&r.revisions, &r.defs, &r.idem, &r.events); err != nil {
		e.t.Fatalf("원장 행 세기 실패: %v", err)
	}
	return r
}

func subprojectResultOf(t *testing.T, w interface{ Bytes() []byte }) service.SubprojectResult {
	t.Helper()
	var r service.SubprojectResult
	if err := json.Unmarshal(w.Bytes(), &r); err != nil {
		t.Fatalf("서브 프로젝트 응답을 못 읽었다: %v\n%s", err, w.Bytes())
	}
	return r
}

// 서브 프로젝트 쓰기의 멱등은 개정 행이 정본이다: 같은 키의 재전송은 재기동 뒤에도 재생 표식과 같은 개정을 받고 개정은 하나뿐이며,
// 미들웨어는 이 라우트의 응답을 메모리 표에도 원장 멱등 표에도 남기지 않는다. 같은 키에 다른 본문은 409, 다른 키는 새 개정이다.
// 읽기(GET)는 원장에 아무것도 안 쓴다.
func TestSubprojectWriteReplaysFromTheRevisionRow(t *testing.T) {
	e := newEnv(t, func(o *Options) { o.Token = sharedToken })
	dev := bearer(e.device("m-sp", e.bootstrapOn("admin").AccountID))
	sess := e.openSessionWith("cc-1", nil, dev)
	path := "/api/v1/projects/" + testProject + "/subprojects"
	body := map[string]any{"op": "set", "name": "board", "paths": []string{"board"}, "reason": "보드를 나눈다", "session_id": sess}

	before := e.subprojectLedger()
	e.srv.idem.mu.Lock()
	memBefore := len(e.srv.idem.entries)
	e.srv.idem.mu.Unlock()

	first := e.do(http.MethodPost, path, body, withKey("cc-1:sp"), dev)
	if first.Code != http.StatusOK || first.Header().Get("Idempotency-Replayed") != "" {
		t.Fatalf("첫 쓰기 %d replayed=%q: %s", first.Code, first.Header().Get("Idempotency-Replayed"), first.Body.String())
	}
	firstBody := first.Body.String()
	got := subprojectResultOf(t, first.Body)
	if got.Rev != 1 || got.Via != "session" || got.SessionID != sess || strings.Contains(firstBody, "replayed") {
		t.Fatalf("첫 쓰기 결과: %+v", got)
	}
	afterFirst := e.subprojectLedger()
	e.srv.idem.mu.Lock()
	memAfter := len(e.srv.idem.entries)
	e.srv.idem.mu.Unlock()
	if memAfter != memBefore {
		t.Fatalf("이 라우트의 응답이 메모리 멱등 표에 남았다(%d → %d)", memBefore, memAfter)
	}

	e.restart()
	again := e.do(http.MethodPost, path, body, withKey("cc-1:sp"), dev)
	if again.Code != http.StatusOK || again.Header().Get("Idempotency-Replayed") != "true" {
		t.Fatalf("재기동 뒤 같은 키 %d replayed=%q: %s", again.Code, again.Header().Get("Idempotency-Replayed"), again.Body.String())
	}
	if again.Body.String() != firstBody { // 재생은 처음 성공 응답 그대로다(재생 표식은 헤더에만)
		t.Fatalf("재생 본문이 처음과 다르다:\n처음 %s\n재생 %s", firstBody, again.Body.String())
	}
	if now := e.subprojectLedger(); now != afterFirst {
		t.Fatalf("재생이 원장을 바꿨다 %+v → %+v", afterFirst, now)
	}
	// 개정 · 정의가 하나씩 늘고, 멱등 표와 이벤트는 처음 그대로다.
	if want := (subprojectRows{before.revisions + 1, before.defs + 1, before.idem, before.events}); afterFirst != want {
		t.Fatalf("첫 쓰기 뒤 원장 %+v, %+v 여야 한다", afterFirst, want)
	}

	other := map[string]any{"op": "set", "name": "board", "paths": []string{"board/ui"}, "reason": "보드를 나눈다", "session_id": sess}
	if w := e.do(http.MethodPost, path, other, withKey("cc-1:sp"), dev); w.Code != http.StatusConflict ||
		errorOf(t, w)["code"] != service.CodeIdempotencyConflict || w.Header().Get("Idempotency-Replayed") != "" {
		t.Fatalf("같은 키에 다른 본문 %d: %s", w.Code, w.Body.String())
	}
	if now := e.subprojectLedger(); now != afterFirst {
		t.Fatalf("멱등 충돌이 원장을 바꿨다 %+v → %+v", afterFirst, now)
	}

	if w := e.do(http.MethodPost, path, body, withKey("cc-1:sp2"), dev); w.Code != http.StatusOK || subprojectResultOf(t, w.Body).Rev != 2 {
		t.Fatalf("다른 키는 새 개정이어야 한다 %d: %s", w.Code, w.Body.String())
	}

	mid := e.subprojectLedger()
	if w := e.do(http.MethodGet, path, nil, dev); w.Code != http.StatusOK {
		t.Fatalf("읽기 %d: %s", w.Code, w.Body.String())
	}
	if now := e.subprojectLedger(); now != mid {
		t.Fatalf("읽기가 원장을 바꿨다 %+v → %+v", mid, now)
	}
}

// 멱등 키 이름 공간은 주체마다 하나다: 서브 프로젝트 쓰기의 키는 개정 행(idem_key)에, 그 밖 라우트의 키는 공통 원장(메모리 · 영속
// idempotency 표)에 남지만, 같은 주체의 같은 키가 다른 라우트에서 또 성공하면 안 된다. 두 방향 모두 409 idempotency_conflict 이고
// 원장 변화 0 이다 - 재기동(메모리가 빈다) 뒤에도.
func TestSubprojectIdemKeySharesOneNamespace(t *testing.T) {
	e := newEnv(t, func(o *Options) { o.Token = sharedToken })
	dev := bearer(e.device("m-sp", e.bootstrapOn("admin").AccountID))
	sess := e.openSessionWith("cc-1", nil, dev)
	path := "/api/v1/projects/" + testProject + "/subprojects"
	sub := func(name string) map[string]any {
		return map[string]any{"op": "set", "name": name, "paths": []string{name}, "reason": "나눈다", "session_id": sess}
	}
	note := map[string]any{"project": testProject, "session_id": sess, "kind": "decision", "body": "본문"}
	open := map[string]any{"project": testProject, "project_path": e.repo, "machine_id": "m1", "hostname": "host1",
		"worktree": e.repo, "cc_session_id": "cc-2", "label": "둘째"}
	judgments := func() int {
		var n int
		if err := e.st.DB().QueryRow(`SELECT count(*) FROM judgment`).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	conflict := func(what string, w interface {
		Result() *http.Response
	}) {
		t.Helper()
		res := w.Result()
		var body struct {
			Error struct {
				Code string `json:"code"`
			} `json:"error"`
		}
		_ = json.NewDecoder(res.Body).Decode(&body)
		if res.StatusCode != http.StatusConflict || body.Error.Code != "idempotency_conflict" {
			t.Fatalf("%s: %d %q - 409 idempotency_conflict 여야 한다", what, res.StatusCode, body.Error.Code)
		}
	}

	// ① 개정 원장에 남은 키 → 다른 라우트(영속 · 메모리 전용) 409. 재기동 뒤에도.
	if w := e.do(http.MethodPost, path, sub("board"), withKey("cc-1:ns-a"), dev); w.Code != http.StatusOK {
		t.Fatalf("서브 프로젝트 쓰기 %d: %s", w.Code, w.Body.String())
	}
	notes, rows := judgments(), e.subprojectLedger()
	for round := range 2 {
		conflict("개정 원장의 키로 판단 쓰기", e.do(http.MethodPost, "/api/v1/judgments", note, withKey("cc-1:ns-a"), dev))
		conflict("개정 원장의 키로 세션 열기", e.do(http.MethodPost, "/api/v1/sessions", open, withKey("cc-1:ns-a"), dev))
		if n, now := judgments(), e.subprojectLedger(); n != notes || now != rows {
			t.Fatalf("충돌이 원장을 바꿨다(%d 회차): 판단 %d → %d · %+v → %+v", round, notes, n, rows, now)
		}
		e.restart()
	}

	// ② 공통 원장에 남은 키 → 서브 프로젝트 쓰기 409. 메모리(세션 열기 - 영속 안 함)와 영속(판단 - 재기동 뒤).
	if w := e.do(http.MethodPost, "/api/v1/sessions", open, withKey("cc-1:ns-mem"), dev); w.Code != http.StatusOK && w.Code != http.StatusCreated {
		t.Fatalf("세션 열기 %d: %s", w.Code, w.Body.String())
	}
	conflict("메모리 원장의 키로 서브 프로젝트 쓰기", e.do(http.MethodPost, path, sub("web"), withKey("cc-1:ns-mem"), dev))
	if w := e.do(http.MethodPost, "/api/v1/judgments", note, withKey("cc-1:ns-per"), dev); w.Code != http.StatusCreated {
		t.Fatalf("판단 쓰기 %d: %s", w.Code, w.Body.String())
	}
	conflict("메모리 · 영속 원장의 키로 서브 프로젝트 쓰기", e.do(http.MethodPost, path, sub("web"), withKey("cc-1:ns-per"), dev))
	e.restart()
	conflict("영속 원장의 키로 서브 프로젝트 쓰기(재기동 뒤)", e.do(http.MethodPost, path, sub("web"), withKey("cc-1:ns-per"), dev))
	if now := e.subprojectLedger(); now.revisions != rows.revisions || now.defs != rows.defs {
		t.Fatalf("충돌이 개정을 남겼다 %+v → %+v", rows, now)
	}

	// 대조: 새 키는 그대로 쓰인다 - 위 409 가 라우트 고장이 아니다.
	if w := e.do(http.MethodPost, path, sub("web"), withKey("cc-1:ns-new"), dev); w.Code != http.StatusOK {
		t.Fatalf("새 키의 서브 프로젝트 쓰기 %d: %s", w.Code, w.Body.String())
	}
	if w := e.do(http.MethodPost, "/api/v1/judgments", note, withKey("cc-1:ns-new2"), dev); w.Code != http.StatusCreated {
		t.Fatalf("새 키의 판단 쓰기 %d: %s", w.Code, w.Body.String())
	}
}

// 키 이름 공간의 조회는 닫힌 쪽으로 실패한다: 개정 원장 조회가 실패하면 다른 라우트(영속 · 메모리 전용)가, 공통 영속 원장 조회가
// 실패하면 서브 프로젝트 쓰기가 503 idempotency_unavailable 이고 원장 변화 0 이다 - 「키 없음」으로 접으면 다른 라우트에 이미 쓰인
// 키로 두 번째 쓰기가 선다. 고친 뒤 같은 키는 그대로 선다(거절은 어디에도 안 남고 잡은 메모리 자리도 놓았다).
func TestIdemNamespaceLookupFailsClosed(t *testing.T) {
	e := newEnv(t, func(o *Options) { o.Token = sharedToken })
	dev := bearer(e.device("m-sp", e.bootstrapOn("admin").AccountID))
	sess := e.openSessionWith("cc-1", nil, dev)
	path := "/api/v1/projects/" + testProject + "/subprojects"
	sub := map[string]any{"op": "set", "name": "board", "paths": []string{"board"}, "reason": "나눈다", "session_id": sess}
	note := map[string]any{"project": testProject, "session_id": sess, "kind": "decision", "body": "본문"}
	open := map[string]any{"project": testProject, "project_path": e.repo, "machine_id": "m1", "hostname": "host1",
		"worktree": e.repo, "cc_session_id": "cc-2", "label": "둘째"}
	counts := func() [3]int {
		var c [3]int
		if err := e.st.DB().QueryRow(`SELECT (SELECT count(*) FROM judgment), (SELECT count(*) FROM session),
			(SELECT count(*) FROM project_subproject_revision)`).Scan(&c[0], &c[1], &c[2]); err != nil {
			t.Fatal(err)
		}
		return c
	}
	unavailable := func(what string, w *httptest.ResponseRecorder) {
		t.Helper()
		if w.Code != http.StatusServiceUnavailable || errorOf(t, w)["code"] != CodeIdempotencyUnavailable {
			t.Fatalf("%s: %d %s - 503 %s 여야 한다", what, w.Code, w.Body.String(), CodeIdempotencyUnavailable)
		}
	}
	real := e.srv.idem.db
	before := counts()

	// ① 개정 원장을 못 읽는다 → 판단(영속) · 세션 열기(메모리 전용) 거절.
	e.srv.idem.db = faultyBacking{inner: real, taken: errBrokenBacking}
	unavailable("개정 원장 조회 실패 뒤 판단 쓰기", e.do(http.MethodPost, "/api/v1/judgments", note, withKey("cc-1:fc-note"), dev))
	unavailable("개정 원장 조회 실패 뒤 세션 열기", e.do(http.MethodPost, "/api/v1/sessions", open, withKey("cc-1:fc-open"), dev))
	// ② 공통 영속 원장을 못 읽는다 → 서브 프로젝트 쓰기 거절.
	e.srv.idem.db = faultyBacking{inner: real, get: errBrokenBacking}
	unavailable("공통 원장 조회 실패 뒤 서브 프로젝트 쓰기", e.do(http.MethodPost, path, sub, withKey("cc-1:fc-sub"), dev))
	if now := counts(); now != before {
		t.Fatalf("조회 실패로 거절했는데 원장이 바뀌었다(판단 · 세션 · 개정) %v → %v", before, now)
	}

	// 대조: 고친 뒤 같은 키는 그대로 선다 - 위 503 이 라우트 고장이 아니고, 거절이 키를 붙들지 않았다.
	e.srv.idem.db = real
	if w := e.do(http.MethodPost, "/api/v1/judgments", note, withKey("cc-1:fc-note"), dev); w.Code != http.StatusCreated {
		t.Fatalf("고친 뒤 판단 쓰기 %d: %s", w.Code, w.Body.String())
	}
	if w := e.do(http.MethodPost, "/api/v1/sessions", open, withKey("cc-1:fc-open"), dev); w.Code != http.StatusOK && w.Code != http.StatusCreated {
		t.Fatalf("고친 뒤 세션 열기 %d: %s", w.Code, w.Body.String())
	}
	if w := e.do(http.MethodPost, path, sub, withKey("cc-1:fc-sub"), dev); w.Code != http.StatusOK {
		t.Fatalf("고친 뒤 서브 프로젝트 쓰기 %d: %s", w.Code, w.Body.String())
	}
	if now := counts(); now != [3]int{before[0] + 1, before[1] + 1, before[2] + 1} {
		t.Fatalf("고친 뒤 원장 %v - %v 에서 하나씩 늘어야 한다", now, before)
	}
}

// 개정 라우트도 메모리 키를 **잡은 뒤** 공통 영속 원장을 본다 - 다른 라우트가 키를 잡은 뒤 개정 원장을 보는 순서와 같다.
//
// 결정론적 순서: 판단 K 가 메모리 자리를 쥔 채 진행 중일 때 개정 K 가 오면 메모리 자리에서 409 다. 영속 원장을 먼저 보면, 그 조회와
// 키 잡기 사이에 판단 K 가 커밋되고 메모리에서 밀려날 때(끼움 onGet 이 그 틈을 만든다) 영속 표에 판단 K 가 있는데도 개정 K 가 선다.
// 이어 판단 K 커밋 → 메모리에서 K 밀어내기 → 개정 K 는 영속 원장으로 409 이고, 잡았던 메모리 자리를 놓는다.
func TestRevisionRouteClaimsTheKeyBeforeTheCommonLedger(t *testing.T) {
	s := newIdemStore(time.Hour, 16, time.Now)
	s.log = slog.New(slog.NewTextHandler(io.Discard, nil))
	b := newMemBacking()
	s.db = b
	ctx := context.Background()
	const key = `d "acct" "m1" K`
	inMemory := func() bool {
		s.mu.Lock()
		defer s.mu.Unlock()
		_, ok := s.entries[key]
		return ok
	}
	commitAndEvict := func(e *idemEntry) {
		s.finish(ctx, key, e, replayAsIs, http.StatusCreated, "application/json; charset=utf-8", []byte(`{"id":"j1"}`), true)
		s.mu.Lock()
		delete(s.entries, key) // 다른 요청들이 표를 채워 밀어낸 꼴이다
		s.mu.Unlock()
	}

	note, replay, m, err := s.begin(ctx, key, "fp-note", idemRoute{persist: true})
	if note == nil || replay || m != nil || err != nil {
		t.Fatalf("전제가 깨졌다 - 판단 K 가 키를 못 잡았다: %v %v %+v %v", note, replay, m, err)
	}
	fired := false
	b.onGet = func(string) {
		if !fired {
			fired = true
			commitAndEvict(note)
		}
	}
	e, replay, m, err := s.begin(ctx, key, "fp-sub", idemRoute{revision: true})
	if e != nil || replay || err != nil || m == nil || !m.Conflict {
		t.Fatalf("진행 중인 판단 K 옆의 개정 K: entry=%v replay=%v 판정=%+v err=%v (끼움 %v) - 메모리 자리에서 409 여야 한다",
			e != nil, replay, m, err, fired)
	}
	b.onGet = nil
	if !fired {
		commitAndEvict(note)
	}
	if b.size() != 1 || inMemory() {
		t.Fatalf("전제가 깨졌다 - 판단 K 가 영속 표에 %d 건 · 메모리에 %v(1 · 거짓이어야 한다)", b.size(), inMemory())
	}
	e, replay, m, err = s.begin(ctx, key, "fp-sub", idemRoute{revision: true})
	if e != nil || replay || err != nil || m == nil || !m.Conflict {
		t.Fatalf("커밋 · 밀어내기 뒤 개정 K: entry=%v replay=%v 판정=%+v err=%v - 영속 원장으로 409 여야 한다", e != nil, replay, m, err)
	}
	if inMemory() {
		t.Fatal("충돌인데 개정 K 가 잡았던 메모리 자리를 안 놓았다 - 같은 키의 다음 요청이 그 자리를 기다리다 선다")
	}
}

// 거절(400 꼴 · 404 없는 프로젝트 · 409 상태)은 어디에도 저장되지 않는다: 같은 키로 고친 요청을 다시 보내면 재생이 아니라 처음부터
// 다시 판정해 새 개정을 남긴다. 거절 사이 원장(개정 · 정의 · 멱등 표)과 메모리 멱등 표는 그대로다.
func TestSubprojectRefusalIsRejudgedUnderTheSameKey(t *testing.T) {
	e := newEnv(t, func(o *Options) { o.Token = sharedToken })
	dev := bearer(e.device("m-sp", e.bootstrapOn("admin").AccountID))
	e.openSessionWith("cc-1", nil, dev) // 프로젝트를 등록한다
	path := "/api/v1/projects/" + testProject + "/subprojects"
	set := func(name string, rev *int64) map[string]any {
		b := map[string]any{"op": "set", "name": name, "paths": []string{name}, "reason": "나눈다"}
		if rev != nil {
			b["expected_rev"] = *rev
		}
		return b
	}
	stale := int64(7)
	memory := func() int {
		e.srv.idem.mu.Lock()
		defer e.srv.idem.mu.Unlock()
		return len(e.srv.idem.entries)
	}
	for i, c := range []struct {
		name       string
		badPath    string
		bad, fixed map[string]any
		status     int
		code       string
	}{
		{"400 꼴", path, set("Bad Name", nil), set("board", nil), http.StatusBadRequest, service.CodeSubprojectName},
		{"404 없는 프로젝트", "/api/v1/projects/nope/subprojects", set("web", nil), set("web", nil), http.StatusNotFound, ""},
		{"409 상태", path, set("api", &stale), set("api", nil), http.StatusConflict, service.CodeSubprojectRevMismatch},
	} {
		key := withKey("cc-1:rejudge-" + strconv.Itoa(i))
		rows, mem := e.subprojectLedger(), memory()
		w := e.do(http.MethodPost, c.badPath, c.bad, key, dev)
		if w.Code != c.status || (c.code != "" && errorOf(t, w)["code"] != c.code) {
			t.Fatalf("%s: 거절 %d %s", c.name, w.Code, w.Body.String())
		}
		if now := e.subprojectLedger(); now != rows || memory() != mem {
			t.Fatalf("%s: 거절이 저장됐다 %+v → %+v · 메모리 %d → %d", c.name, rows, now, mem, memory())
		}
		w = e.do(http.MethodPost, path, c.fixed, key, dev)
		if w.Code != http.StatusOK || w.Header().Get("Idempotency-Replayed") != "" || subprojectResultOf(t, w.Body).Rev != int64(i+1) {
			t.Fatalf("%s: 같은 키로 고친 요청 %d replayed=%q - 다시 판정해 개정 %d 여야 한다: %s", c.name, w.Code,
				w.Header().Get("Idempotency-Replayed"), i+1, w.Body.String())
		}
		if now := e.subprojectLedger(); now.revisions != rows.revisions+1 || now.idem != rows.idem {
			t.Fatalf("%s: 고친 요청 뒤 원장 %+v (앞 %+v)", c.name, now, rows)
		}
	}
}

// 이력 응답은 크기가 묶인다: ack 개정 200 개에 최상위 이름이 개정마다 ≈ 100 KiB 면 다 실은 이력은 20 MiB 로 클라이언트의 응답
// 상한(16 MiB - 넘으면 잘린 본문을 해석하다 실패한다)을 넘는다. 기본 이력은 base_top 을 빼서 줄 전부가 작게 실리고, base_top 을
// 물으면 바이트 상한(SubprojectHistoryMaxBytes)에서 잘라 history_more 를 켠다. 사슬 판정은 둘 다 읽은 개정 전부로 해 닫힌다.
func TestSubprojectHistoryStaysUnderTheResponseCap(t *testing.T) {
	e := newEnv(t, func(o *Options) { o.Token = sharedToken })
	acct := e.bootstrapOn("admin").AccountID
	dev := bearer(e.device("m-sp", acct))
	e.openSessionWith("cc-1", nil, dev) // 프로젝트를 등록한다
	top := make([]string, 400)
	for i := range top {
		top[i] = fmt.Sprintf("%03d-%s", i, strings.Repeat("n", 246))
	}
	if full := store.SubprojectHistoryMax * len(top) * 250; full <= 16<<20 {
		t.Fatalf("전제가 깨졌다 - 이력 전부가 %d 바이트다(16 MiB 를 넘어야 한다)", full)
	}
	if err := e.st.Tx(context.Background(), func(x *store.Tx) error {
		for rev := int64(1); rev <= store.SubprojectHistoryMax; rev++ {
			if _, err := x.ReviseSubproject(testProject, model.SubprojectRevision{Rev: rev, At: time.Now(), Op: model.SubprojectAck,
				Reason: "이대로 둔다", Author: acct, Machine: "m-sp", Via: "cli", BaseSHA: "abc", BaseTop: top}, nil, false); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	read := func(q string) (service.SubprojectsPage, int) {
		t.Helper()
		w := e.do(http.MethodGet, "/api/v1/projects/"+testProject+"/subprojects?history=1"+q, nil, dev)
		if w.Code != http.StatusOK {
			t.Fatalf("이력 읽기%s %d: %.300s", q, w.Code, w.Body.String())
		}
		n := w.Body.Len()
		var page service.SubprojectsPage
		if err := json.Unmarshal(w.Body.Bytes(), &page); err != nil {
			t.Fatalf("이력 응답 해석: %v", err)
		}
		return page, n
	}

	plain, n := read("")
	if n > service.SubprojectHistoryMaxBytes || len(plain.History) != store.SubprojectHistoryMax || plain.HistoryMore || plain.HistoryOpen != "" {
		t.Fatalf("기본 이력 %d 바이트 · %d 줄 · 더 %v · 사슬 %q - base_top 을 빼고 줄 전부가 실려야 한다", n, len(plain.History),
			plain.HistoryMore, plain.HistoryOpen)
	}
	for _, h := range plain.History {
		if h.BaseTop != nil {
			t.Fatalf("기본 이력 개정 %d 에 base_top 이 실렸다", h.Rev)
		}
	}

	withTop, n := read("&base_top=1")
	if n > service.SubprojectHistoryMaxBytes+64<<10 || !withTop.HistoryMore || len(withTop.History) == 0 ||
		len(withTop.History) >= store.SubprojectHistoryMax || withTop.HistoryOpen != "" {
		t.Fatalf("base_top 이력 %d 바이트 · %d 줄 · 더 %v · 사슬 %q - 바이트 상한에서 잘리고 더 있다고 말해야 한다", n,
			len(withTop.History), withTop.HistoryMore, withTop.HistoryOpen)
	}
	if h := withTop.History[0]; h.Rev != store.SubprojectHistoryMax || h.BaseTop == nil || len(*h.BaseTop) != len(top) {
		t.Fatalf("base_top 이력의 첫 줄 개정 %d · 이름 %v", h.Rev, h.BaseTop != nil)
	}
	// 줄 수 상한에서 잘린 읽기는 맨 아래(개정 1)를 안 잰다 - 「끝까지 읽음」으로 넘기면 닫힌 사슬이 열렸다고 나온다.
	if cut, _ := read("&limit=5"); len(cut.History) != 5 || !cut.HistoryMore || cut.HistoryOpen != "" {
		t.Fatalf("limit=5 이력 %d 줄 · 더 %v · 사슬 %q", len(cut.History), cut.HistoryMore, cut.HistoryOpen)
	}
}

// gitPlumb 는 dir 에서 git 을 돌려 표준 출력을 낸다(stdin 은 in). 전역 · 시스템 설정을 안 읽는다.
func gitPlumb(t *testing.T, dir, in string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	cmd.Stdin = strings.NewReader(in)
	cmd.Env = append(os.Environ(), "GIT_CONFIG_GLOBAL="+os.DevNull, "GIT_CONFIG_NOSYSTEM=1",
		"GIT_AUTHOR_NAME=t", "GIT_AUTHOR_EMAIL=t@example.invalid", "GIT_COMMITTER_NAME=t", "GIT_COMMITTER_EMAIL=t@example.invalid")
	out, err := cmd.Output()
	if err != nil {
		t.Fatalf("git %q: %v", args, err)
	}
	return strings.TrimSpace(string(out))
}

// ack 의 기준 최상위 이름에 UTF-8 이 아닌 바이트가 있어도 첫 응답과 같은 키의 재생은 바이트까지 같다 - 이름은 읽는 자리(TreeFacts)에서
// U+FFFD 로 정규화돼 저장 · 응답 · 재생이 같은 문자열을 쓴다. 정규화가 빠지면 첫 응답은 그 자리를 이스케이프(\ufffd)로 내고 재생은
// 저장에서 풀린 U+FFFD 를 날 바이트로 내 갈린다. 파일 시스템이 그런 이름을 거부할 수 있어 트리는 git 배관으로 짓는다.
func TestSubprojectAckReplayIsByteIdenticalForNonUTF8TopNames(t *testing.T) {
	e := newEnv(t, func(o *Options) { o.Token = sharedToken })
	dev := bearer(e.device("m-sp", e.bootstrapOn("admin").AccountID))
	e.openSessionWith("cc-1", nil, dev) // 프로젝트를 등록한다
	repo := filepath.Join(t.TempDir(), "raw")
	if err := os.MkdirAll(repo, 0o755); err != nil {
		t.Fatal(err)
	}
	gitPlumb(t, repo, "", "init", "-q")
	blob := gitPlumb(t, repo, "x\n", "hash-object", "-w", "--stdin")
	tree := gitPlumb(t, repo, "100644 blob "+blob+"\ta\xffb\x00"+"100644 blob "+blob+"\tok\x00", "mktree", "-z")
	gitPlumb(t, repo, "", "update-ref", "refs/heads/main", gitPlumb(t, repo, "", "commit-tree", tree, "-m", "raw"))
	if raw := gitPlumb(t, repo, "", "ls-tree", "-z", "--name-only", "refs/heads/main"); !strings.Contains(raw, "a\xffb") {
		t.Fatalf("전제가 깨졌다 - 트리에 UTF-8 이 아닌 이름이 없다: %q", raw)
	}
	e.rawExec(fmt.Sprintf(`UPDATE project SET path = '%s', default_branch = 'main' WHERE id = '%s'`, repo, testProject))

	path := "/api/v1/projects/" + testProject + "/subprojects"
	ack := map[string]any{"op": "ack", "reason": "이대로 둔다"}
	first := e.do(http.MethodPost, path, ack, withKey("cc-1:ack-raw"), dev)
	if first.Code != http.StatusOK || first.Header().Get("Idempotency-Replayed") != "" {
		t.Fatalf("첫 ack %d replayed=%q: %s", first.Code, first.Header().Get("Idempotency-Replayed"), first.Body.String())
	}
	firstBody := append([]byte(nil), first.Body.Bytes()...)
	if got := subprojectResultOf(t, first.Body); !slices.Equal(got.Base.Top, []string{"a\uFFFDb", "ok"}) {
		t.Fatalf("ack 기준 최상위 이름 %q - UTF-8 이 아닌 바이트는 U+FFFD 여야 한다", got.Base.Top)
	}
	if !utf8.Valid(firstBody) || bytes.Contains(firstBody, []byte(`\ufffd`)) {
		t.Fatalf("첫 응답이 이름을 이스케이프로 냈다(정규화 전 바이트가 응답에 닿았다): %s", firstBody)
	}
	again := e.do(http.MethodPost, path, ack, withKey("cc-1:ack-raw"), dev)
	if again.Code != http.StatusOK || again.Header().Get("Idempotency-Replayed") != "true" {
		t.Fatalf("같은 키 재전송 %d replayed=%q: %s", again.Code, again.Header().Get("Idempotency-Replayed"), again.Body.String())
	}
	if !bytes.Equal(again.Body.Bytes(), firstBody) {
		t.Fatalf("재생 본문이 첫 응답과 바이트가 다르다:\n처음 %q\n재생 %q", firstBody, again.Body.Bytes())
	}
}

// base_top 을 물은 이력에서 빈 트리의 ack 는 `"base_top":[]` 로 칸이 있다(「이름 없음」과 「안 실음」을 가른다). 안 물었으면 칸이 없고,
// set 줄은 물어도 칸이 없다(기준 이름을 안 남긴다).
func TestSubprojectHistoryBaseTopOfAnEmptyTreeIsAnEmptyArray(t *testing.T) {
	e := newEnv(t, func(o *Options) { o.Token = sharedToken })
	acct := e.bootstrapOn("admin").AccountID
	dev := bearer(e.device("m-sp", acct))
	e.openSessionWith("cc-1", nil, dev) // 프로젝트를 등록한다
	if err := e.st.Tx(context.Background(), func(x *store.Tx) error {
		if _, err := x.ReviseSubproject(testProject, model.SubprojectRevision{Rev: 1, At: time.Now(), Op: model.SubprojectAck,
			Reason: "빈 저장소", Author: acct, Machine: "m-sp", Via: "cli", BaseSHA: "abc", BaseTop: []string{}}, nil, false); err != nil {
			return err
		}
		_, err := x.ReviseSubproject(testProject, model.SubprojectRevision{Rev: 2, At: time.Now(), Op: model.SubprojectSet, Name: "board",
			Reason: "나눈다", Author: acct, Machine: "m-sp", Via: "cli", BaseSHA: "abc"}, []string{"board"}, false)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	rows := func(q string) (string, []map[string]json.RawMessage) {
		t.Helper()
		w := e.do(http.MethodGet, "/api/v1/projects/"+testProject+"/subprojects?history=1"+q, nil, dev)
		var page struct {
			History []map[string]json.RawMessage `json:"history"`
		}
		if w.Code != http.StatusOK || json.Unmarshal(w.Body.Bytes(), &page) != nil || len(page.History) != 2 {
			t.Fatalf("이력 읽기%s %d: %s", q, w.Code, w.Body.String())
		}
		return w.Body.String(), page.History
	}

	_, asked := rows("&base_top=1")
	if top, ok := asked[1]["base_top"]; !ok || string(top) != "[]" {
		t.Fatalf("base_top 을 물은 이력의 빈 트리 ack 줄 base_top=%s (칸 %v) - `[]` 여야 한다", top, ok)
	}
	if _, ok := asked[0]["base_top"]; ok {
		t.Fatalf("set 줄에 base_top 칸이 실렸다: %s", asked[0]["base_top"])
	}
	if body, _ := rows(""); strings.Contains(body, "base_top") {
		t.Fatalf("base_top 을 안 물은 이력에 그 칸이 있다: %s", body)
	}
}
