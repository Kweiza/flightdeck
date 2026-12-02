package api

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strconv"
	"sync/atomic"
	"testing"
	"time"

	"github.com/kweiza/flightdeck/internal/judge"
	"github.com/kweiza/flightdeck/internal/model"
	"github.com/kweiza/flightdeck/internal/service"
)

// 카드 고정 라우트(POST /api/v1/items/{id}/subproject)의 조립을 잰다: 응답은 서비스가 지은 바이트 그대로, 미들웨어는 아무것도 안
// 남기고 첫 응답은 고정과 같은 트랜잭션에서 공통 멱등 표에 남으며, 같은 키의 재전송(재기동 뒤도)은 첫 바이트를 받고 값을 되돌리지
// 않는다. 거절은 어디에도 안 남아 같은 키가 다시 판정받는다. 키 이름 공간은 주체마다 하나다.

// pinEnv 는 계정 기기 토큰 · 그 세션 · 정의(board · hooks) · 카드 하나(board 안 경로)다.
type pinEnv struct {
	*env
	dev  reqOpt
	sess string
}

func newPinEnv(t *testing.T) pinEnv {
	t.Helper()
	e := newEnv(t, func(o *Options) { o.Token = sharedToken })
	dev := bearer(e.device("m-sp", e.bootstrapOn("admin").AccountID))
	sess := e.openSessionWith("cc-1", nil, dev)
	for i, name := range []string{"board", "hooks"} {
		w := e.do(http.MethodPost, "/api/v1/projects/"+testProject+"/subprojects",
			map[string]any{"op": "set", "name": name, "paths": []string{name}, "reason": "나눈다"}, withKey("cc-1:def-"+name), dev)
		if w.Code != http.StatusOK {
			t.Fatalf("정의 %d %d: %s", i, w.Code, w.Body.String())
		}
	}
	w := e.do(http.MethodPost, "/api/v1/items", map[string]any{"project": testProject, "session_id": sess, "id": "card",
		"title": "t", "body": "b", "paths": []string{"board/a.go"}}, withKey("cc-1:add"), dev)
	if w.Code != http.StatusCreated && w.Code != http.StatusOK {
		t.Fatalf("카드 %d: %s", w.Code, w.Body.String())
	}
	return pinEnv{env: e, dev: dev, sess: sess}
}

const pinPath = "/api/v1/items/card/subproject"

func (e pinEnv) pinCol() string {
	return e.rawCell("SELECT COALESCE(subproject_pin, '-') FROM item WHERE id = 'card'")
}

func (e pinEnv) pinRows() [3]string {
	return [3]string{e.pinCol(), e.rawCell("SELECT count(*) FROM idempotency"),
		e.rawCell("SELECT count(*) FROM event WHERE kind = 'item.subproject_pin'")}
}

func pinResultOf(t *testing.T, w interface{ Bytes() []byte }) service.PinResult {
	t.Helper()
	var r service.PinResult
	if err := json.Unmarshal(w.Bytes(), &r); err != nil {
		t.Fatalf("고정 응답을 못 읽었다: %v\n%s", err, w.Bytes())
	}
	return r
}

// 순서 1(라우트): K 로 고정(커밋 - 응답은 잃었다 치자) → 다른 키로 푼다 → 재기동 → K 재전송은 첫 응답 바이트 그대로 · 재생 표식이고
// 고정은 풀린 채다. 미들웨어의 메모리 표에는 이 라우트의 자리가 안 남는다. K 에 다른 본문은 409 다.
func TestSubprojectPinRouteReplaysTheFirstBytes(t *testing.T) {
	e := newPinEnv(t)
	e.srv.idem.mu.Lock()
	mem := len(e.srv.idem.entries)
	e.srv.idem.mu.Unlock()

	base := e.pinRows()
	body := map[string]any{"project": testProject, "name": "hooks", "session_id": e.sess}
	first := e.do(http.MethodPost, pinPath, body, withKey("cc-1:K"), e.dev)
	if first.Code != http.StatusOK || first.Header().Get("Idempotency-Replayed") != "" {
		t.Fatalf("첫 고정 %d: %s", first.Code, first.Body.String())
	}
	r := pinResultOf(t, first.Body)
	if r.After == nil || *r.After != "hooks" || r.Before != nil || r.Via != "session" || r.Subproject.Why != judge.AttachPinned {
		t.Fatalf("첫 고정 결과: %+v", r)
	}
	e.srv.idem.mu.Lock()
	memAfter := len(e.srv.idem.entries)
	e.srv.idem.mu.Unlock()
	if memAfter != mem {
		t.Fatalf("이 라우트의 응답이 메모리 멱등 표에 남았다(%d → %d)", mem, memAfter)
	}
	if got := e.pinRows(); got[0] != "hooks" || atoi(t, got[1]) != atoi(t, base[1])+1 || got[2] != "1" || base[2] != "0" {
		t.Fatalf("첫 고정 뒤 (고정, 멱등 기록, 고정 기록) = %v (앞 %v) - 고정 · 멱등 기록 · 고정 기록이 하나씩 늘어야 한다", got, base)
	}
	if n := e.rawCell("SELECT count(*) FROM idempotency WHERE fingerprint IS NOT NULL AND status = 200 AND body = '" +
		first.Body.String() + "'"); n != "1" {
		t.Fatalf("첫 응답 바이트가 멱등 기록으로 안 남았다(%s)", n)
	}

	// 보드(dashboard.json - service.Board 하나)가 같은 판정으로 그 고정을 싣는다: 카드마다 갈래 · 갈래마다 셈.
	dash := e.okBody(t, e.do(http.MethodGet, "/api/v1/dashboard.json?project="+testProject, nil, e.dev), "dashboard.json")
	raw, _ := json.Marshal(dash["subprojects"])
	var sp service.BoardSubprojects
	if err := json.Unmarshal(raw, &sp); err != nil || sp.Cards["card"].Branch == nil || sp.Cards["card"].Branch.Name != "hooks" ||
		!sp.Cards["card"].Pinned || len(sp.Branches) != 2 || sp.Branches[1].Name != "hooks" || sp.Branches[1].Pinned != 1 {
		t.Fatalf("dashboard.json 의 갈래 축(err=%v): %s", err, raw)
	}

	if w := e.do(http.MethodPost, pinPath, map[string]any{"project": testProject, "auto": true}, withKey("cc-1:K2"), e.dev); w.Code != http.StatusOK {
		t.Fatalf("풀기 %d: %s", w.Code, w.Body.String())
	}
	e.restart()
	before := e.pinRows()
	again := e.do(http.MethodPost, pinPath, body, withKey("cc-1:K"), e.dev)
	if again.Code != http.StatusOK || again.Header().Get("Idempotency-Replayed") != "true" || again.Body.String() != first.Body.String() ||
		again.Header().Get("Content-Type") != first.Header().Get("Content-Type") {
		t.Fatalf("재기동 뒤 같은 키 %d replayed=%q:\n처음 %s\n재생 %s", again.Code, again.Header().Get("Idempotency-Replayed"),
			first.Body.String(), again.Body.String())
	}
	if now := e.pinRows(); now != before || now[0] != "-" {
		t.Fatalf("재생이 원장을 바꿨다(값을 되돌렸다) %v → %v", before, now)
	}
	other := map[string]any{"project": testProject, "name": "board", "session_id": e.sess}
	if w := e.do(http.MethodPost, pinPath, other, withKey("cc-1:K"), e.dev); w.Code != http.StatusConflict ||
		errorOf(t, w)["code"] != service.CodeIdempotencyConflict {
		t.Fatalf("같은 키에 다른 본문 %d: %s", w.Code, w.Body.String())
	}
	if now := e.pinRows(); now != before {
		t.Fatalf("멱등 충돌이 원장을 바꿨다 %v → %v", before, now)
	}

	// 재생의 상태는 기록 그대로다 - 핸들러가 200 을 박지 않는다: 기록의 상태를 201 로 바꿔 두면 같은 키의 재생도 201 이다.
	e.rawExec("UPDATE idempotency SET status = 201 WHERE key LIKE '%cc-1:K'")
	if w := e.do(http.MethodPost, pinPath, body, withKey("cc-1:K"), e.dev); w.Code != http.StatusCreated ||
		w.Header().Get("Idempotency-Replayed") != "true" || w.Body.String() != first.Body.String() {
		t.Fatalf("기록의 상태 201 인 재생 %d replayed=%q: %s - 201 · 첫 바이트여야 한다", w.Code, w.Header().Get("Idempotency-Replayed"),
			w.Body.String())
	}
}

// 거절(400 꼴 · 404 없는 정의 · 409 끝난 카드 · 403 공용 토큰)은 어느 층에도 안 남는다: 같은 키로 고친 요청은 재생이 아니라 처음부터
// 판정받아 선다. 거절 사이 고정 · 멱등 기록 · 고정 기록은 그대로다.
func TestSubprojectPinRefusalIsRejudgedUnderTheSameKey(t *testing.T) {
	e := newPinEnv(t)
	for _, c := range []struct {
		name   string
		body   map[string]any
		opt    reqOpt
		status int
		code   string
	}{
		{"이름과 auto 둘 다", map[string]any{"project": testProject, "name": "board", "auto": true}, e.dev, http.StatusBadRequest,
			service.CodeSubprojectPinTarget},
		{"없는 정의", map[string]any{"project": testProject, "name": "web"}, e.dev, http.StatusNotFound, judge.SubprojectNotFound},
		{"공용 토큰", map[string]any{"project": testProject, "name": "board"}, bearer(sharedToken), http.StatusForbidden, "subproject_forbidden"},
		{"없는 항목", map[string]any{"project": "nope", "name": "board"}, e.dev, http.StatusNotFound, "not_found"},
	} {
		before := e.pinRows()
		w := e.do(http.MethodPost, pinPath, c.body, withKey("cc-1:R"), c.opt)
		if w.Code != c.status || errorOf(t, w)["code"] != c.code {
			t.Errorf("%s: %d %s - %d %s 여야 한다", c.name, w.Code, w.Body.String(), c.status, c.code)
		}
		if now := e.pinRows(); now != before {
			t.Errorf("%s: 거절이 원장을 바꿨다 %v → %v", c.name, before, now)
		}
	}
	e.rawExec("UPDATE item SET state = 'done' WHERE id = 'card'")
	if w := e.do(http.MethodPost, pinPath, map[string]any{"project": testProject, "name": "board"}, withKey("cc-1:R"), e.dev); w.Code != http.StatusConflict ||
		errorOf(t, w)["code"] != "item_closed" {
		t.Fatalf("끝난 카드 %d: %s", w.Code, w.Body.String())
	}
	e.rawExec("UPDATE item SET state = 'open' WHERE id = 'card'")
	w := e.do(http.MethodPost, pinPath, map[string]any{"project": testProject, "name": "board"}, withKey("cc-1:R"), e.dev)
	if w.Code != http.StatusOK || w.Header().Get("Idempotency-Replayed") != "" || e.pinCol() != "board" {
		t.Fatalf("거절 뒤 같은 키의 고친 요청 %d replayed=%q: %s", w.Code, w.Header().Get("Idempotency-Replayed"), w.Body.String())
	}
}

// 키 이름 공간은 주체마다 하나다: 고정에 쓴 K 는 공통 영속 표에 있으므로 영속 라우트(판단) · 메모리 전용 라우트(세션 열기) · 개정
// 라우트(서브 프로젝트 쓰기) 모두 409 이고 재기동 뒤에도 그렇다. 거꾸로 다른 라우트의 K 로 고정하면 409 다 - 메모리 자리, 개정 원장,
// 재기동 뒤의 영속 표(서비스가 트랜잭션 안에서 본다) 어느 길로든.
func TestSubprojectPinKeySharesOneNamespace(t *testing.T) {
	e := newPinEnv(t)
	note := map[string]any{"project": testProject, "session_id": e.sess, "kind": "decision", "body": "본문"}
	open := map[string]any{"project": testProject, "project_path": e.repo, "machine_id": "m1", "hostname": "host1",
		"worktree": e.repo, "cc_session_id": "cc-2", "label": "둘째"}
	sub := map[string]any{"op": "set", "name": "web", "paths": []string{"web"}, "reason": "나눈다"}
	subPath := "/api/v1/projects/" + testProject + "/subprojects"
	pin := map[string]any{"project": testProject, "name": "board"}
	conflict := func(what string, w interface{ Bytes() []byte }, code int) {
		t.Helper()
		var body struct {
			Error struct {
				Code string `json:"code"`
			} `json:"error"`
		}
		_ = json.Unmarshal(w.Bytes(), &body)
		if code != http.StatusConflict || body.Error.Code != "idempotency_conflict" {
			t.Fatalf("%s: %d %q - 409 idempotency_conflict 여야 한다", what, code, body.Error.Code)
		}
	}
	try := func(what, method, path string, body map[string]any, key string) {
		t.Helper()
		w := e.do(method, path, body, withKey(key), e.dev)
		conflict(what, w.Body, w.Code)
	}

	// ① 고정의 K → 다른 라우트 409, 재기동 뒤에도(메모리 전용 라우트는 영속 표를 키를 잡은 뒤 본다).
	if w := e.do(http.MethodPost, pinPath, pin, withKey("cc-1:P"), e.dev); w.Code != http.StatusOK {
		t.Fatalf("고정 %d: %s", w.Code, w.Body.String())
	}
	for range 2 {
		try("고정의 키로 판단 쓰기", http.MethodPost, "/api/v1/judgments", note, "cc-1:P")
		try("고정의 키로 세션 열기", http.MethodPost, "/api/v1/sessions", open, "cc-1:P")
		try("고정의 키로 서브 프로젝트 쓰기", http.MethodPost, subPath, sub, "cc-1:P")
		e.restart()
	}

	// ② 다른 라우트의 K → 고정 409.
	unpin := map[string]any{"project": testProject, "auto": true}
	if w := e.do(http.MethodPost, "/api/v1/judgments", note, withKey("cc-1:J"), e.dev); w.Code != http.StatusCreated {
		t.Fatalf("판단 %d: %s", w.Code, w.Body.String())
	}
	try("판단의 키로 고정(메모리 자리)", http.MethodPost, pinPath, unpin, "cc-1:J")
	e.restart()
	try("판단의 키로 고정(재기동 뒤 - 영속 표)", http.MethodPost, pinPath, unpin, "cc-1:J")
	if w := e.do(http.MethodPost, subPath, sub, withKey("cc-1:S"), e.dev); w.Code != http.StatusOK {
		t.Fatalf("서브 프로젝트 쓰기 %d: %s", w.Code, w.Body.String())
	}
	e.restart()
	try("개정 원장의 키로 고정", http.MethodPost, pinPath, unpin, "cc-1:S")
	if w := e.do(http.MethodPost, "/api/v1/sessions", open, withKey("cc-1:M"), e.dev); w.Code != http.StatusOK && w.Code != http.StatusCreated {
		t.Fatalf("세션 열기 %d: %s", w.Code, w.Body.String())
	}
	try("메모리 원장의 키로 고정", http.MethodPost, pinPath, unpin, "cc-1:M")
	if e.pinCol() != "board" {
		t.Fatalf("충돌이 고정을 바꿨다: %s", e.pinCol())
	}

	// 대조: 새 키는 선다.
	if w := e.do(http.MethodPost, pinPath, unpin, withKey("cc-1:new"), e.dev); w.Code != http.StatusOK || e.pinCol() != "-" {
		t.Fatalf("새 키의 풀기 %d: %s", w.Code, w.Body.String())
	}
}

// 메모리 전용 라우트가 공통 영속 표를 못 읽으면 쓰기 0 의 503 이다 - 「키 없음」으로 접으면 고정에 쓴 키로 두 번째 쓰기가 선다.
func TestMemoryOnlyRouteFailsClosedOnTheCommonLedger(t *testing.T) {
	e := newPinEnv(t)
	open := map[string]any{"project": testProject, "project_path": e.repo, "machine_id": "m1", "hostname": "host1",
		"worktree": e.repo, "cc_session_id": "cc-2", "label": "둘째"}
	sessions := func() string { return e.rawCell("SELECT count(*) FROM session") }
	before := sessions()
	real := e.srv.idem.db
	e.srv.idem.db = faultyBacking{inner: real, get: errBrokenBacking}
	w := e.do(http.MethodPost, "/api/v1/sessions", open, withKey("cc-1:fc"), e.dev)
	if w.Code != http.StatusServiceUnavailable || errorOf(t, w)["code"] != CodeIdempotencyUnavailable || sessions() != before {
		t.Fatalf("공통 원장 조회 실패 뒤 세션 열기 %d %s · 세션 %s → %s", w.Code, w.Body.String(), before, sessions())
	}
	e.srv.idem.db = real
	if w := e.do(http.MethodPost, "/api/v1/sessions", open, withKey("cc-1:fc"), e.dev); w.Code != http.StatusOK && w.Code != http.StatusCreated {
		t.Fatalf("고친 뒤 같은 키 %d: %s", w.Code, w.Body.String())
	}
}

// 고정 라우트의 기록은 미들웨어가 재생하지 않는다 - 서비스가 지금 세션 · 명부 관문을 지난 뒤에만 낸다: 세션 몫으로 명부 멤버
// 프로젝트의 카드를 K 로 풀고(커밋) → 그 멤버가 명부에서 빠진다 → 같은 K 는 400 refused 이고 고정 · 멱등 기록 · 고정 기록이 그대로다.
// 미들웨어가 같은 지문의 영속 기록을 바로 재생하면(idemRoute.txLedger 를 안 보면) 옛 성공 200 이 나간다.
func TestSubprojectPinRouteReplayPassesTheRosterGate(t *testing.T) {
	e := newPinEnv(t)
	c := context.Background()
	if err := e.st.UpsertProject(c, model.Project{ID: "mem", Path: "/nope/mem", DefaultBranch: "main"}); err != nil {
		t.Fatal(err)
	}
	if err := e.st.ReplaceWorkspaceMembers(c, testProject, []model.WorkspaceMember{{Project: "mem", Path: "mem"}}, time.Now()); err != nil {
		t.Fatal(err)
	}
	if err := e.st.AddItem(c, model.Item{Project: "mem", ID: "mc", Title: "t", Body: "b", Paths: []string{"x.go"}, CreatedAt: time.Now()}); err != nil {
		t.Fatal(err)
	}
	e.rawExec("UPDATE item SET subproject_pin = 'old' WHERE id = 'mc'")
	rows := func() [3]string {
		return [3]string{e.rawCell("SELECT COALESCE(subproject_pin, '-') FROM item WHERE id = 'mc'"),
			e.rawCell("SELECT count(*) FROM idempotency"), e.rawCell("SELECT count(*) FROM event WHERE kind = 'item.subproject_pin'")}
	}
	path := "/api/v1/items/mc/subproject"
	body := map[string]any{"project": "mem", "auto": true, "session_id": e.sess}
	if w := e.do(http.MethodPost, path, body, withKey("cc-1:R"), e.dev); w.Code != http.StatusOK || pinResultOf(t, w.Body).Via != "session" {
		t.Fatalf("명부 안 멤버 카드 풀기 %d: %s", w.Code, w.Body.String())
	}
	if err := e.st.ReplaceWorkspaceMembers(c, testProject, nil, time.Now()); err != nil {
		t.Fatal(err)
	}
	for _, restart := range []bool{false, true} {
		if restart {
			e.restart()
		}
		before := rows()
		w := e.do(http.MethodPost, path, body, withKey("cc-1:R"), e.dev)
		if w.Code != http.StatusBadRequest || errorOf(t, w)["code"] != "refused" || w.Header().Get("Idempotency-Replayed") != "" {
			t.Fatalf("명부에서 빠진 뒤 같은 키(재기동 %v) %d replayed=%q: %s - 400 refused 여야 한다", restart, w.Code,
				w.Header().Get("Idempotency-Replayed"), w.Body.String())
		}
		if now := rows(); now != before || now[0] != "-" {
			t.Fatalf("거절된 재생이 원장을 바꿨다 %v → %v", before, now)
		}
	}
}

// 공통 멱등 표는 메모리 키를 잡은 **뒤에** 본다: 판단 쓰기가 키 K 를 잡기 직전(시험 끼움 자리)에 고정이 같은 K 로 커밋하고 메모리
// 자리를 비우면, 판단은 409 이고(판단 0) 고정의 첫 응답 바이트는 공통 표에 그대로 남아 고정의 재전송이 그것을 재생받는다. 잡기 전에만
// 보면 판단이 서고 그 저장이 고정의 첫 응답을 덮는다.
func TestCommonLedgerIsReadAfterTheMemoryClaim(t *testing.T) {
	e := newPinEnv(t)
	note := map[string]any{"project": testProject, "session_id": e.sess, "kind": "decision", "body": "본문"}
	pin := map[string]any{"project": testProject, "name": "hooks"}
	var pinned *httptest.ResponseRecorder
	var fired atomic.Bool // 끼운 고정 요청도 begin 을 지나 이 후크에 다시 닿는다 - 한 번만 끼운다(sync.Once 는 안에서 다시 부르면 멈춘다)
	e.srv.idem.seam = func(at idemSeam) {
		if at == seamBeforeClaim && fired.CompareAndSwap(false, true) {
			pinned = e.do(http.MethodPost, pinPath, pin, withKey("cc-1:X"), e.dev)
		}
	}
	judgments := func() string { return e.rawCell("SELECT count(*) FROM judgment") }
	before := judgments()
	w := e.do(http.MethodPost, "/api/v1/judgments", note, withKey("cc-1:X"), e.dev)
	e.srv.idem.seam = nil
	if pinned == nil || pinned.Code != http.StatusOK {
		t.Fatalf("끼움 자리의 고정이 안 섰다: %v", pinned)
	}
	if w.Code != http.StatusConflict || errorOf(t, w)["code"] != "idempotency_conflict" || judgments() != before {
		t.Fatalf("고정이 먼저 커밋한 키로 판단 %d %s · 판단 %s → %s - 409 · 판단 0 이어야 한다", w.Code, w.Body.String(), before, judgments())
	}
	if got := e.rawCell("SELECT body FROM idempotency WHERE key LIKE '%cc-1:X'"); got != pinned.Body.String() {
		t.Fatalf("고정의 첫 응답이 바뀌었다:\n처음 %s\n지금 %s", pinned.Body.String(), got)
	}
	again := e.do(http.MethodPost, pinPath, pin, withKey("cc-1:X"), e.dev)
	if again.Code != http.StatusOK || again.Header().Get("Idempotency-Replayed") != "true" || again.Body.String() != pinned.Body.String() {
		t.Fatalf("고정의 재전송 %d replayed=%q: %s", again.Code, again.Header().Get("Idempotency-Replayed"), again.Body.String())
	}
}

// 커밋 뒤에 남기는 라우트(판단)는 영속 기록을 다 남길 때까지 메모리 자리를 쥔다: 판단이 커밋된 뒤 · 그 기록을 남기기 직전(끼움
// 자리)에 캐시를 밀어내고(상한 0 - 닫힌 자리는 모두 나간다) 같은 K 로 고정하면, 고정은 409 이고 쓰기는 판단 하나뿐이다(고정 · 고정
// 기록 0, 멱등 기록은 판단의 것). 재기동 뒤에도 K 는 판단의 재생이고 고정은 409 다. 자리를 저장 전에 닫으면 밀려난 틈에 두 원장 모두
// 「없음」이라 고정이 선다.
func TestPersistedClaimIsHeldUntilTheRecordIsSaved(t *testing.T) {
	e := newPinEnv(t)
	note := map[string]any{"project": testProject, "session_id": e.sess, "kind": "decision", "body": "본문"}
	pin := map[string]any{"project": testProject, "name": "hooks"}
	var pinned *httptest.ResponseRecorder
	var fired atomic.Bool
	e.srv.idem.seam = func(at idemSeam) {
		if at != seamBeforePersist || !fired.CompareAndSwap(false, true) {
			return
		}
		idem := e.srv.idem
		idem.mu.Lock()
		keep := idem.max
		idem.max = 0
		idem.mu.Unlock()
		pinned = e.do(http.MethodPost, pinPath, pin, withKey("cc-1:X"), e.dev)
		idem.mu.Lock()
		idem.max = keep
		idem.mu.Unlock()
	}
	judgments := func() int { return atoi(t, e.rawCell("SELECT count(*) FROM judgment")) }
	beforeJ, before := judgments(), e.pinRows()
	w := e.do(http.MethodPost, "/api/v1/judgments", note, withKey("cc-1:X"), e.dev)
	e.srv.idem.seam = nil
	if w.Code != http.StatusCreated || !fired.Load() {
		t.Fatalf("판단 %d(끼움 %v): %s", w.Code, fired.Load(), w.Body.String())
	}
	if pinned == nil {
		t.Fatal("끼움 자리의 고정이 안 불렸다")
	}
	if pinned.Code != http.StatusConflict || errorOf(t, pinned)["code"] != "idempotency_conflict" {
		t.Fatalf("판단의 기록 저장 전 같은 K 고정 %d: %s - 409 idempotency_conflict 여야 한다", pinned.Code, pinned.Body.String())
	}
	if now := e.pinRows(); judgments() != beforeJ+1 || now[0] != before[0] || now[2] != before[2] ||
		atoi(t, now[1]) != atoi(t, before[1])+1 {
		t.Fatalf("쓰기가 판단 하나가 아니다: 판단 %d → %d · (고정, 멱등 기록, 고정 기록) %v → %v", beforeJ, judgments(), before, now)
	}
	if got := e.rawCell("SELECT body FROM idempotency WHERE key LIKE '%cc-1:X'"); got != w.Body.String() {
		t.Fatalf("K 의 멱등 기록이 판단의 첫 응답이 아니다:\n판단 %s\n기록 %s", w.Body.String(), got)
	}
	e.restart()
	if p := e.do(http.MethodPost, pinPath, pin, withKey("cc-1:X"), e.dev); p.Code != http.StatusConflict {
		t.Fatalf("재기동 뒤 같은 K 고정 %d: %s", p.Code, p.Body.String())
	}
	again := e.do(http.MethodPost, "/api/v1/judgments", note, withKey("cc-1:X"), e.dev)
	if again.Code != http.StatusCreated || again.Header().Get("Idempotency-Replayed") != "true" || again.Body.String() != w.Body.String() ||
		judgments() != beforeJ+1 || e.pinCol() != before[0] {
		t.Fatalf("재기동 뒤 판단 재전송 %d replayed=%q · 판단 %d · 고정 %s", again.Code, again.Header().Get("Idempotency-Replayed"),
			judgments(), e.pinCol())
	}
}

// 원장 조회를 마치지 않은 임시 선점으로 충돌을 확정하지 않는다: 공통 표에 K/A(판단)가 있는 채 재기동 → 잘못된 K/B 가 메모리 자리를
// 잡고 원장 조회 전(끼움 자리)에 원래 요청 K/A 가 온다 → K/A 는 K/B 의 결정을 기다린 뒤 다시 판정해 첫 응답의 재생이고, K/B 는
// 원장에서 409 다. 판단은 처음 하나뿐이다. 임시 선점의 지문만 보고 409 를 내면 정당한 재전송까지 거절된다.
func TestUnsettledClaimDoesNotDecideAConflict(t *testing.T) {
	e := newPinEnv(t)
	noteA := map[string]any{"project": testProject, "session_id": e.sess, "kind": "decision", "body": "A"}
	noteB := map[string]any{"project": testProject, "session_id": e.sess, "kind": "decision", "body": "B"}
	first := e.do(http.MethodPost, "/api/v1/judgments", noteA, withKey("cc-1:K"), e.dev)
	if first.Code != http.StatusCreated {
		t.Fatalf("K/A 판단 %d: %s", first.Code, first.Body.String())
	}
	e.restart()
	judgments := func() string { return e.rawCell("SELECT count(*) FROM judgment") }
	before := judgments()

	var a *httptest.ResponseRecorder
	aDone := make(chan struct{})
	awaiting := make(chan struct{}, 1)
	var fired atomic.Bool
	e.srv.idem.seam = func(at idemSeam) {
		switch {
		case at == seamAwaitHolder:
			select {
			case awaiting <- struct{}{}:
			default:
			}
		case at == seamClaimed && fired.CompareAndSwap(false, true): // K/B 가 자리를 잡았고 원장 조회 전이다
			go func() {
				defer close(aDone)
				a = e.do(http.MethodPost, "/api/v1/judgments", noteA, withKey("cc-1:K"), e.dev)
			}()
			select { // K/A 가 K/B 의 자리를 기다리기 시작했거나(고친 길) 그 자리에서 이미 판정을 냈다
			case <-awaiting:
			case <-aDone:
			}
		}
	}
	b := e.do(http.MethodPost, "/api/v1/judgments", noteB, withKey("cc-1:K"), e.dev)
	<-aDone
	e.srv.idem.seam = nil
	if !fired.Load() {
		t.Fatal("전제가 깨졌다 - K/B 의 잡은 뒤 끼움 자리에 안 닿았다")
	}
	if b.Code != http.StatusConflict || errorOf(t, b)["code"] != "idempotency_conflict" {
		t.Fatalf("K/B %d: %s - 원장의 K/A 로 409 여야 한다", b.Code, b.Body.String())
	}
	if a.Code != http.StatusCreated || a.Header().Get("Idempotency-Replayed") != "true" || a.Body.String() != first.Body.String() {
		t.Fatalf("K/B 의 임시 선점 옆 K/A 재전송 %d replayed=%q: %s - 첫 응답의 재생이어야 한다", a.Code,
			a.Header().Get("Idempotency-Replayed"), a.Body.String())
	}
	if now := judgments(); now != before {
		t.Fatalf("판단이 %s → %s - 처음 하나뿐이어야 한다", before, now)
	}
}

func atoi(t *testing.T, s string) int {
	t.Helper()
	n, err := strconv.Atoi(s)
	if err != nil {
		t.Fatalf("수가 아니다: %q", s)
	}
	return n
}
