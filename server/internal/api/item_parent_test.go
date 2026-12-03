package api

import (
	"context"
	"encoding/json"
	"net/http"
	"testing"
	"time"

	"github.com/kweiza/flightdeck/internal/model"
	"github.com/kweiza/flightdeck/internal/service"
	"github.com/kweiza/flightdeck/internal/store"
)

// 카드 부모 라우트(POST /api/v1/items/{id}/parent)의 조립을 잰다: 응답은 서비스가 지은 바이트 그대로, 미들웨어는 아무것도 안 남기고
// 첫 응답은 부모 칸 · item.parent 기록과 같은 트랜잭션에서 공통 멱등 표에 남으며, 같은 키의 재전송(재기동 뒤도)은 지금 관문을 지난 뒤
// 첫 바이트를 받는다. unchanged · 재생은 item.parent 기록도 보드 알림(SSE)도 0 이다. 거절은 어디에도 안 남는다.

// parentEnv 는 계정 기기 토큰 · 그 세션 · 카드 셋(root · kid · other)이다.
type parentEnv struct {
	*env
	dev  reqOpt
	sess string
}

func newParentEnv(t *testing.T) parentEnv {
	t.Helper()
	e := newEnv(t, func(o *Options) { o.Token = sharedToken })
	dev := bearer(e.device("m-pa", e.bootstrapOn("admin").AccountID))
	sess := e.openSessionWith("cc-1", nil, dev)
	for _, id := range []string{"root", "kid", "other"} {
		w := e.do(http.MethodPost, "/api/v1/items", map[string]any{"project": testProject, "session_id": sess, "id": id,
			"title": "t", "body": "b"}, withKey("cc-1:add-"+id), dev)
		if w.Code != http.StatusCreated {
			t.Fatalf("카드 %s %d: %s", id, w.Code, w.Body.String())
		}
	}
	return parentEnv{env: e, dev: dev, sess: sess}
}

func parentPath(id string) string { return "/api/v1/items/" + id + "/parent" }

// rows 는 이 라우트가 건드릴 수 있는 자리다: kid 의 부모 칸 · item.parent 기록 수 · 멱등 기록 수.
func (e parentEnv) rows() [3]string {
	return [3]string{e.rawCell("SELECT COALESCE(parent_id, '-') FROM item WHERE id = 'kid'"),
		e.rawCell("SELECT count(*) FROM event WHERE kind = 'item.parent'"), e.rawCell("SELECT count(*) FROM idempotency")}
}

func parentResultOf(t *testing.T, w interface{ Bytes() []byte }) service.ItemParentResult {
	t.Helper()
	var r service.ItemParentResult
	if err := json.Unmarshal(w.Bytes(), &r); err != nil {
		t.Fatalf("부모 응답을 못 읽었다: %v\n%s", err, w.Bytes())
	}
	return r
}

// noEvent 는 구독에 쌓인 알림이 없는가다(발행은 응답 전 같은 고루틴에서 끝난다 - 기다리지 않는다).
func noEvent(t *testing.T, sub *Sub, what string) {
	t.Helper()
	select {
	case raw := <-sub.ch:
		t.Fatalf("%s: 알림이 나갔다: %s", what, raw)
	default:
	}
}

// 첫 처리 → 같은 키 재전송(그대로 · 재기동 뒤) → 새 키의 같은 요청(unchanged) → 기대 부모가 어긋난 떼기(409, 쓰기 0) → 같은 키로 고친
// 떼기(재생이 아니라 새 판정). 알림은 바꾼 두 번만이다. 같은 키의 다른 본문은 409 다.
func TestItemParentRouteReplaysTheFirstBytesWithoutEvents(t *testing.T) {
	e := newParentEnv(t)
	sub := e.srv.hub.Subscribe(testProject, StreamOwner{})
	defer func() { e.srv.hub.Unsubscribe(sub) }()
	e.srv.idem.mu.Lock()
	mem := len(e.srv.idem.entries)
	e.srv.idem.mu.Unlock()

	base := e.rows()
	body := map[string]any{"project": testProject, "parent": map[string]any{"item": "root"}, "expected_parent": nil}
	first := e.do(http.MethodPost, parentPath("kid"), body, withKey("cc-1:K"), e.dev)
	if first.Code != http.StatusOK || first.Header().Get("Idempotency-Replayed") != "" {
		t.Fatalf("첫 붙이기 %d: %s", first.Code, first.Body.String())
	}
	r := parentResultOf(t, first.Body)
	root := &model.ItemRef{Project: testProject, Item: "root"}
	if r.Before != nil || !model.SameRef(r.After, root) || r.Unchanged || r.Via != "cli" || r.Item != "kid" || r.Project != testProject {
		t.Fatalf("첫 붙이기 결과: %+v", r)
	}
	if got := e.rows(); got[0] != "root" || atoi(t, got[1]) != atoi(t, base[1])+1 || atoi(t, got[2]) != atoi(t, base[2])+1 {
		t.Fatalf("첫 붙이기 뒤 (부모, 기록, 멱등) = %v (앞 %v) - 셋 다 하나씩 바뀌어야 한다", got, base)
	}
	if n := e.rawCell("SELECT count(*) FROM idempotency WHERE status = 200 AND body = '" + first.Body.String() + "'"); n != "1" {
		t.Fatalf("첫 응답 바이트가 멱등 기록으로 안 남았다(%s)", n)
	}
	e.srv.idem.mu.Lock()
	memAfter := len(e.srv.idem.entries)
	e.srv.idem.mu.Unlock()
	if memAfter != mem {
		t.Fatalf("이 라우트의 응답이 메모리 멱등 표에 남았다(%d → %d)", mem, memAfter)
	}
	if ev := nextEvent(t, sub); ev.Kind != store.EventItemParent || ev.Detail["item"] != "kid" {
		t.Fatalf("첫 붙이기 알림: %+v", ev)
	}

	for _, restart := range []bool{false, true} {
		if restart {
			e.restart() // 새 서버는 새 허브다 - 그 허브에 다시 구독한다
			e.srv.hub.Unsubscribe(sub)
			sub = e.srv.hub.Subscribe(testProject, StreamOwner{})
		}
		before := e.rows()
		again := e.do(http.MethodPost, parentPath("kid"), body, withKey("cc-1:K"), e.dev)
		if again.Code != http.StatusOK || again.Header().Get("Idempotency-Replayed") != "true" || again.Body.String() != first.Body.String() {
			t.Fatalf("같은 키(재기동 %v) %d replayed=%q:\n처음 %s\n재생 %s", restart, again.Code,
				again.Header().Get("Idempotency-Replayed"), first.Body.String(), again.Body.String())
		}
		if now := e.rows(); now != before {
			t.Fatalf("재생이 원장을 바꿨다 %v → %v", before, now)
		}
		noEvent(t, sub, "재생")
	}

	// 새 키 · 같은 요청: 이미 원하는 끝 상태라 unchanged - 기대값(null)이 지금(root)과 달라도 먼저 unchanged 다. 기록 0 · 알림 0.
	before := e.rows()
	w := e.do(http.MethodPost, parentPath("kid"), body, withKey("cc-1:K2"), e.dev)
	if w.Code != http.StatusOK || !parentResultOf(t, w.Body).Unchanged || w.Header().Get("Idempotency-Replayed") != "" {
		t.Fatalf("새 키의 같은 요청 %d: %s", w.Code, w.Body.String())
	}
	if now := e.rows(); now[0] != before[0] || now[1] != before[1] {
		t.Fatalf("unchanged 가 부모 · 기록을 바꿨다 %v → %v", before, now)
	}
	noEvent(t, sub, "unchanged")

	// 기대 부모가 어긋난 떼기: 409 parent_mismatch, 어느 층에도 안 남는다. 같은 키로 고친 요청은 새로 판정받아 선다.
	before = e.rows()
	bad := map[string]any{"project": testProject, "parent": nil, "expected_parent": map[string]any{"item": "other"}}
	if w := e.do(http.MethodPost, parentPath("kid"), bad, withKey("cc-1:D"), e.dev); w.Code != http.StatusConflict ||
		errorOf(t, w)["code"] != service.CodeParentMismatch {
		t.Fatalf("어긋난 기대 %d: %s", w.Code, w.Body.String())
	}
	if now := e.rows(); now != before {
		t.Fatalf("기대 거절이 원장을 바꿨다 %v → %v", before, now)
	}
	noEvent(t, sub, "기대 거절")
	good := map[string]any{"project": testProject, "parent": nil, "expected_parent": map[string]any{"item": "root"}}
	w = e.do(http.MethodPost, parentPath("kid"), good, withKey("cc-1:D"), e.dev)
	if w.Code != http.StatusOK || w.Header().Get("Idempotency-Replayed") != "" || parentResultOf(t, w.Body).After != nil || e.rows()[0] != "-" {
		t.Fatalf("거절 뒤 같은 키의 고친 떼기 %d replayed=%q: %s", w.Code, w.Header().Get("Idempotency-Replayed"), w.Body.String())
	}
	if ev := nextEvent(t, sub); ev.Kind != store.EventItemParent || ev.Detail["after"] != nil {
		t.Fatalf("떼기 알림: %+v", ev)
	}
	// 첫 키에 다른 본문은 409 다(재생도 쓰기도 아니다).
	before = e.rows()
	if w := e.do(http.MethodPost, parentPath("kid"), good, withKey("cc-1:K"), e.dev); w.Code != http.StatusConflict ||
		errorOf(t, w)["code"] != service.CodeIdempotencyConflict {
		t.Fatalf("같은 키에 다른 본문 %d: %s", w.Code, w.Body.String())
	}
	if now := e.rows(); now != before {
		t.Fatalf("멱등 충돌이 원장을 바꿨다 %v → %v", before, now)
	}
}

// 계정 주체만 바꾼다: 공용 토큰은 403 parent_forbidden 이고(카드의 존재와 무관하게 - 없는 카드도 같은 403) 원장 변화 0 이다. 꼴
// 거절(parent 생략 · 객체도 null 도 아님 · 빈 item)은 400 이고 쓰기 0 이다. 진짜 없음은 판정 표의 404 로 가른다.
func TestItemParentRouteRefusals(t *testing.T) {
	e := newParentEnv(t)
	attach := map[string]any{"project": testProject, "parent": map[string]any{"item": "root"}}
	for _, c := range []struct {
		name, path string
		body       map[string]any
		opt        reqOpt
		status     int
		code       string
	}{
		{"공용 토큰", parentPath("kid"), attach, bearer(sharedToken), http.StatusForbidden, store.CodeParentForbidden},
		{"공용 토큰 · 없는 카드", parentPath("nope"), attach, bearer(sharedToken), http.StatusForbidden, store.CodeParentForbidden},
		{"parent 생략", parentPath("kid"), map[string]any{"project": testProject}, e.dev, http.StatusBadRequest, "refused"},
		{"parent 가 글", parentPath("kid"), map[string]any{"project": testProject, "parent": "root"}, e.dev, http.StatusBadRequest, "refused"},
		{"빈 item", parentPath("kid"), map[string]any{"project": testProject, "parent": map[string]any{"project": testProject}}, e.dev,
			http.StatusBadRequest, "refused"},
		{"기대가 글", parentPath("kid"), map[string]any{"project": testProject, "parent": nil, "expected_parent": "x"}, e.dev,
			http.StatusBadRequest, "refused"},
		// project 칸을 빈 글로 보낸 것은 생략이 아니다 - 400(같은 프로젝트로 접지 않는다).
		{"빈 부모 project", parentPath("kid"), map[string]any{"project": testProject, "parent": map[string]any{"item": "root", "project": ""}},
			e.dev, http.StatusBadRequest, "refused"},
		{"빈 기대 project", parentPath("kid"), map[string]any{"project": testProject, "parent": nil,
			"expected_parent": map[string]any{"item": "root", "project": ""}}, e.dev, http.StatusBadRequest, "refused"},
		{"공백 품은 자식 id", parentPath("%20kid%20"), map[string]any{"project": testProject, "parent": nil}, e.dev,
			http.StatusBadRequest, "refused"},
		{"없는 카드", parentPath("nope"), attach, e.dev, http.StatusNotFound, "item_missing"},
		{"없는 부모", parentPath("kid"), map[string]any{"project": testProject, "parent": map[string]any{"item": "ghost"}}, e.dev,
			http.StatusNotFound, "parent_missing"},
		{"자기 자신", parentPath("kid"), map[string]any{"project": testProject, "parent": map[string]any{"item": "kid"}}, e.dev,
			http.StatusConflict, "parent_self"},
	} {
		before := e.rows()
		w := e.do(http.MethodPost, c.path, c.body, withKey("cc-1:R"), c.opt)
		if w.Code != c.status || errorOf(t, w)["code"] != c.code {
			t.Errorf("%s: %d %s - %d %s 여야 한다", c.name, w.Code, w.Body.String(), c.status, c.code)
		}
		if now := e.rows(); now != before {
			t.Errorf("%s: 거절이 원장을 바꿨다 %v → %v", c.name, before, now)
		}
	}
	// 거절 뒤 같은 키의 고친 요청은 선다(어느 거절도 그 키에 굳지 않았다).
	if w := e.do(http.MethodPost, parentPath("kid"), attach, withKey("cc-1:R"), e.dev); w.Code != http.StatusOK || e.rows()[0] != "root" {
		t.Fatalf("거절 뒤 같은 키 %d: %s", w.Code, w.Body.String())
	}
}

// 무인증(전환 단계 - 토큰 없는 원장)도 새 권한이 없다: 403 parent_forbidden, 쓰기 0. 같은 주체의 add(parent)는 그대로 선다 - 새 카드의
// 부모는 기존 부모를 덮지 않으므로 이 라우트의 우회로가 아니다.
func TestItemParentRouteAnonymousHasNoNewPower(t *testing.T) {
	e := newEnv(t, nil)
	e.openSession("cc-1")
	e.okBody(t, e.write(http.MethodPost, "/api/v1/items", addBody("root", nil)), "root")
	e.okBody(t, e.write(http.MethodPost, "/api/v1/items", addBody("kid", nil)), "kid")
	w := e.write(http.MethodPost, parentPath("kid"), map[string]any{"project": testProject, "parent": map[string]any{"item": "root"}})
	if w.Code != http.StatusForbidden || errorOf(t, w)["code"] != store.CodeParentForbidden {
		t.Fatalf("무인증 부모 바꾸기 %d: %s", w.Code, w.Body.String())
	}
	if n := e.rawCell("SELECT count(*) FROM item WHERE parent_id IS NOT NULL"); n != "0" {
		t.Fatalf("무인증 거절 뒤 부모 칸 %s", n)
	}
	e.okBody(t, e.write(http.MethodPost, "/api/v1/items", addBody("kid2", map[string]any{"item": "root"})), "add(parent)")
}

// 이 라우트의 기록은 미들웨어가 재생하지 않는다 - 서비스가 지금 세션 범위 관문을 지난 뒤에만 낸다: 세션 몫으로 명부 멤버 프로젝트의
// 카드에 K 로 부모를 붙이고(커밋) → 멤버가 명부에서 빠진다 → 같은 K 는 403 session_scope 이고 원장 그대로다(재기동 뒤도).
func TestItemParentReplayPassesTheSessionScope(t *testing.T) {
	e := newParentEnv(t)
	c := context.Background()
	if err := e.st.UpsertProject(c, model.Project{ID: "mem", Path: "/nope/mem", DefaultBranch: "main"}); err != nil {
		t.Fatal(err)
	}
	if err := e.st.ReplaceWorkspaceMembers(c, testProject, []model.WorkspaceMember{{Project: "mem", Path: "mem"}}, time.Now()); err != nil {
		t.Fatal(err)
	}
	if err := e.st.AddItem(c, model.Item{Project: "mem", ID: "mc", Title: "t", Body: "b", CreatedAt: time.Now()}); err != nil {
		t.Fatal(err)
	}
	cell := func() string {
		return e.rawCell("SELECT COALESCE(parent_project, '-') || '/' || COALESCE(parent_id, '-') FROM item WHERE id = 'mc'")
	}
	body := map[string]any{"project": "mem", "parent": map[string]any{"item": "root", "project": testProject}, "session_id": e.sess}
	w := e.do(http.MethodPost, parentPath("mc"), body, withKey("cc-1:S"), e.dev)
	if w.Code != http.StatusOK || parentResultOf(t, w.Body).Via != "session" || cell() != testProject+"/root" {
		t.Fatalf("멤버 카드에 루트 부모 %d: %s (칸 %s)", w.Code, w.Body.String(), cell())
	}
	if err := e.st.ReplaceWorkspaceMembers(c, testProject, nil, time.Now()); err != nil {
		t.Fatal(err)
	}
	for _, restart := range []bool{false, true} {
		if restart {
			e.restart()
		}
		before := e.rows()
		w := e.do(http.MethodPost, parentPath("mc"), body, withKey("cc-1:S"), e.dev)
		if w.Code != http.StatusForbidden || errorOf(t, w)["code"] != store.CodeSessionScope || w.Header().Get("Idempotency-Replayed") != "" {
			t.Fatalf("명부에서 빠진 뒤 같은 키(재기동 %v) %d replayed=%q: %s", restart, w.Code, w.Header().Get("Idempotency-Replayed"),
				w.Body.String())
		}
		if now := e.rows(); now != before {
			t.Fatalf("거절된 재생이 원장을 바꿨다 %v → %v", before, now)
		}
	}
}
