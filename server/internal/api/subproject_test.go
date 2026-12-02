package api

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"testing"
	"time"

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
			if err := x.ReviseSubproject(testProject, model.SubprojectRevision{Rev: rev, At: time.Now(), Op: model.SubprojectAck,
				Reason: "이대로 둔다", Author: acct, Machine: "m-sp", Via: "cli", BaseSHA: "abc", BaseTop: top}, nil); err != nil {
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
	if h := withTop.History[0]; h.Rev != store.SubprojectHistoryMax || len(h.BaseTop) != len(top) {
		t.Fatalf("base_top 이력의 첫 줄 개정 %d · 이름 %d 개", h.Rev, len(h.BaseTop))
	}
	// 줄 수 상한에서 잘린 읽기는 맨 아래(개정 1)를 안 잰다 - 「끝까지 읽음」으로 넘기면 닫힌 사슬이 열렸다고 나온다.
	if cut, _ := read("&limit=5"); len(cut.History) != 5 || !cut.HistoryMore || cut.HistoryOpen != "" {
		t.Fatalf("limit=5 이력 %d 줄 · 더 %v · 사슬 %q", len(cut.History), cut.HistoryMore, cut.HistoryOpen)
	}
}
