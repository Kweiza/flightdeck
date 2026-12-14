package api

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/kweiza/flightdeck/internal/model"
	"github.com/kweiza/flightdeck/internal/service"
	"github.com/kweiza/flightdeck/internal/store"
)

// 재기동을 넘는 멱등.
//
// ★ 앞 판의 이 축은 **거짓 초록**이었다. 재전송이 아예 안 일어나는 상태에서
// "판단 수가 그대로다"를 근거로 멱등을 주장했고, 그 단정은 "아무 일도 안 일어남"과
// 구분되지 않았다. 여기서는 **실제로 같은 키의 요청을 재기동 뒤에 다시 보낸다.**

// restart 는 **같은 DB 위에 새 서버를 조립한다.** 프로세스 재기동과 같은 상태다 —
// 메모리 멱등 표가 비고, 남는 것은 DB 뿐이다.
func (e *env) restart() {
	e.t.Helper()
	// 같은 선택지(토큰 · 단계)로 다시 세운다 - 메모리 표만 비고 인증은 그대로다.
	srv := newServer(e.svc, e.srv.opt)
	// ── 대조 전제: 새 서버의 메모리 표가 정말 비었는가 ──
	// 이것이 성립하지 않으면 아래의 "재생됐다"는 DB 가 아니라 메모리가 낸 것이고,
	// 그러면 이 시험은 자기가 지킨다는 축을 원리적으로 못 본다.
	srv.idem.mu.Lock()
	n := len(srv.idem.entries)
	srv.idem.mu.Unlock()
	if n != 0 {
		e.t.Fatalf("전제가 깨졌다 — 새 서버의 메모리 멱등 표에 %d건이 있다", n)
	}
	if srv.idem.db == nil {
		e.t.Fatal("전제가 깨졌다 — 새 서버에 멱등 영속 계층이 안 붙었다")
	}
	e.srv = srv
	e.h = srv.handler()
}

func (e *env) judgmentCount(kind model.JudgmentKind) int {
	e.t.Helper()
	js, err := e.st.ListJudgmentsByKind(context.Background(), testProject, kind, 500)
	if err != nil {
		e.t.Fatalf("판단 조회 실패: %v", err)
	}
	return len(js)
}

// ★ 재기동 뒤 같은 키로 다시 보내면 **재생**이어야 한다.
//
// 이 조합이 나는 상황이 정확히 설계 §7 이 겨냥한 시나리오다 — 서버가 죽어 아웃박스가
// 쌓이고, 살아나서 재생이 돈다. 그때 서버는 방금 재기동해 기억이 비어 있고,
// 판단은 추가 전용이라 그때 들어간 중복은 되돌릴 수 없다.
func TestIdempotencyOutlivesServerRestartForJudgments(t *testing.T) {
	e := newEnv(t, nil)
	sess := e.openSession("cc-1")

	body := map[string]any{
		"project": testProject, "session_id": sess,
		"kind": "decision", "body": "되돌릴 수 없는 판단",
	}
	first := e.do(http.MethodPost, "/api/v1/judgments", body, withKey("cc-1:42"))
	if first.Code != http.StatusCreated {
		t.Fatalf("첫 판단이 %d 다: %s", first.Code, first.Body.String())
	}
	// ── 대조 전제: 정말 한 건 들어갔는가 ──
	if got := e.judgmentCount(model.JudgmentDecision); got != 1 {
		t.Fatalf("전제가 깨졌다 — 첫 요청 뒤 판단이 %d건이다", got)
	}

	e.restart()

	second := e.do(http.MethodPost, "/api/v1/judgments", body, withKey("cc-1:42"))
	if second.Code != first.Code {
		t.Fatalf("재기동 뒤 재시도가 %d 다(첫 응답 %d): %s", second.Code, first.Code, second.Body.String())
	}
	if second.Header().Get("Idempotency-Replayed") != "true" {
		t.Error("재기동 뒤 재시도에 재생 표식이 없다 — 소비자가 '두 번 들어갔나'를 구분할 수 없다")
	}
	if second.Body.String() != first.Body.String() {
		t.Errorf("재생 본문이 다르다:\n%s\n%s", first.Body.String(), second.Body.String())
	}
	// 진짜 축은 여기다: 서버가 **실제로 갖게 된** 판단 수.
	if got := e.judgmentCount(model.JudgmentDecision); got != 1 {
		t.Fatalf("재기동 뒤 재시도로 판단이 %d건이 됐다 — 판단은 추가 전용이라 되돌릴 수 없다", got)
	}

	// ── 대조 ②: 키가 다르면 그대로 하류에 닿아 **한 건이 더 들어간다.**
	//   이 단정이 없으면 위가 "재기동 뒤에는 쓰기가 아예 안 된다"와 구분되지 않는다.
	third := e.do(http.MethodPost, "/api/v1/judgments", body, withKey("cc-1:43"))
	if third.Code != http.StatusCreated {
		t.Fatalf("다른 키의 쓰기가 %d 다: %s", third.Code, third.Body.String())
	}
	if got := e.judgmentCount(model.JudgmentDecision); got != 2 {
		t.Fatalf("다른 키인데 판단이 %d건이다 — 대조가 성립하지 않았다", got)
	}
}

// 항목도 같은 축이다. 중복 id 는 이제 409 인데, 재기동 뒤 재시도가
// **201 이 아니라 409** 를 받으면 클라이언트는 "만들지 못했다"로 읽는다.
func TestIdempotencyOutlivesServerRestartForItems(t *testing.T) {
	e := newEnv(t, nil)
	sess := e.openSession("cc-1")

	body := map[string]any{
		"project": testProject, "session_id": sess,
		"id": "t9-restart", "title": "제목", "body": "본문",
	}
	first := e.do(http.MethodPost, "/api/v1/items", body, withKey("cc-1:1"))
	if first.Code != http.StatusCreated {
		t.Fatalf("첫 등록이 %d 다: %s", first.Code, first.Body.String())
	}

	e.restart()

	second := e.do(http.MethodPost, "/api/v1/items", body, withKey("cc-1:1"))
	if second.Code != http.StatusCreated {
		t.Fatalf("재기동 뒤 재시도가 %d 다 — 재생이면 201 이어야 한다: %s",
			second.Code, second.Body.String())
	}
	if second.Header().Get("Idempotency-Replayed") != "true" {
		t.Error("재생 표식이 없다")
	}
}

// ★ 재기동을 안 넘겨야 하는 쓰기는 **안 넘긴다.** 이것이 위 시험들의 대조다 —
// 이 단정이 없으면 "전부 저장한다"와 "고른 것만 저장한다"가 구분되지 않는다.
//
// 선점 응답은 **지금 상태**라 재생하면 남이 반납한 뒤에도 옛 거절이 나간다.
func TestNonPersistedRouteIsNotReplayedAfterRestart(t *testing.T) {
	e := newEnv(t, nil)
	sess := e.openSession("cc-1")
	if w := e.write(http.MethodPost, "/api/v1/items", map[string]any{
		"project": testProject, "session_id": sess,
		"id": "t9-np", "title": "제목", "body": "본문",
	}); w.Code != http.StatusCreated {
		t.Fatalf("전제가 깨졌다 — 항목 등록이 %d 다: %s", w.Code, w.Body.String())
	}

	claim := map[string]any{"project": testProject, "session_id": sess}
	if w := e.do(http.MethodPost, "/api/v1/items/t9-np/claim", claim, withKey("cc-1:9")); w.Code != http.StatusOK {
		t.Fatalf("선점이 %d 다: %s", w.Code, w.Body.String())
	}

	e.restart()

	w := e.do(http.MethodPost, "/api/v1/items/t9-np/claim", claim, withKey("cc-1:9"))
	if w.Header().Get("Idempotency-Replayed") == "true" {
		t.Fatalf("선점 응답이 재기동을 넘어 재생됐다 — 남이 반납한 뒤에도 옛 답이 나간다: %s",
			w.Body.String())
	}
	// DB 에도 안 남아 있어야 한다.
	if _, err := e.st.GetIdemRecord(context.Background(), "cc-1:9"); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("선점 응답이 멱등 표에 저장됐다: %v", err)
	}
}

// 5xx 는 어느 층에도 저장되지 않는다 — 일시 장애를 영구 응답으로 굳히면 안 된다.
func TestServerErrorIsNotPersisted(t *testing.T) {
	e := newEnv(t, nil)
	// 멱등 조회는 「없음」을 내는 영속 계층으로 바꿔 요청이 핸들러까지 닿게 하고(닫힌 DB 의 조회 실패는 핸들러 앞 503 이다 -
	// TestBrokenIdemLookupRefusesWithZeroWrites), 판단 대상 프로젝트를 아예 안 만든 채 저장 계층을 닫아 핸들러가 5xx 를 내게 한다.
	mem := newMemBacking()
	e.srv.idem.db = mem
	if err := e.st.Close(); err != nil {
		t.Fatalf("DB 닫기 실패: %v", err)
	}
	w := e.do(http.MethodPost, "/api/v1/judgments", map[string]any{
		"project": testProject, "session_id": "s", "kind": "decision", "body": "본문",
	}, withKey("cc-1:5xx"))
	// ── 대조 전제: 정말 핸들러가 낸 5xx 인가 ──
	if w.Code < 500 || errorOf(t, w)["code"] == CodeIdempotencyUnavailable {
		t.Fatalf("전제가 성립하지 않았다 — 핸들러의 5xx 여야 한다: %d %s", w.Code, w.Body.String())
	}
	if n := mem.size(); n != 0 {
		t.Fatalf("5xx 를 영속 표에 %d 건 저장했다", n)
	}
	e.srv.idem.mu.Lock()
	defer e.srv.idem.mu.Unlock()
	for k := range e.srv.idem.entries {
		if strings.HasSuffix(k, "cc-1:5xx") {
			t.Fatalf("5xx 를 메모리 표에 남겼다(%q)", k)
		}
	}
}

// memBacking 은 메모리 위의 영속 계층이다: 조회는 남은 기록 아니면 「없음」, 저장은 그대로 남긴다. onGet 은 조회 결과를 정한
// **뒤** 부른다 - 「조회와 키 잡기 사이」에 남의 커밋을 결정론적으로 끼우는 자리다.
type memBacking struct {
	mu    sync.Mutex
	recs  map[string]store.IdemRecord
	onGet func(key string)
	// subTaken 은 서브 프로젝트 개정 원장에 남은 키 지문이다(SubprojectIdemTaken).
	subTaken map[string]bool
}

func newMemBacking() *memBacking { return &memBacking{recs: map[string]store.IdemRecord{}} }

func (b *memBacking) GetIdemRecord(_ context.Context, key string) (store.IdemRecord, error) {
	b.mu.Lock()
	r, ok := b.recs[key]
	hook := b.onGet
	b.mu.Unlock()
	if hook != nil {
		hook(key)
	}
	if !ok {
		return store.IdemRecord{}, store.ErrNotFound
	}
	return r, nil
}

func (b *memBacking) PutIdemRecord(_ context.Context, r store.IdemRecord, _ time.Duration, _ int) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.recs[r.Key] = r
	return nil
}

func (b *memBacking) SubprojectIdemTaken(_ context.Context, keyDigest string) (bool, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.subTaken[keyDigest], nil
}

func (b *memBacking) size() int {
	b.mu.Lock()
	defer b.mu.Unlock()
	return len(b.recs)
}

// faultyBacking 은 진짜 영속 계층(inner) 앞에서 조회 · 저장을 골라 고장 낸다. 고장 내지 않은 갈래는 inner 로 간다.
type faultyBacking struct {
	inner           idemBacking
	get, put, taken error
}

func (f faultyBacking) GetIdemRecord(ctx context.Context, key string) (store.IdemRecord, error) {
	if f.get != nil {
		return store.IdemRecord{}, f.get
	}
	return f.inner.GetIdemRecord(ctx, key)
}
func (f faultyBacking) PutIdemRecord(ctx context.Context, r store.IdemRecord, ttl time.Duration, max int) error {
	if f.put != nil {
		return f.put
	}
	return f.inner.PutIdemRecord(ctx, r, ttl, max)
}
func (f faultyBacking) SubprojectIdemTaken(ctx context.Context, keyDigest string) (bool, error) {
	if f.taken != nil {
		return false, f.taken
	}
	return f.inner.SubprojectIdemTaken(ctx, keyDigest)
}

var errBrokenBacking = errors.New("저장소가 고장났다")

// warnedWithError 는 msg 를 품은 WARN 줄 가운데 원인(error 칸)을 실은 것의 수다.
func (e *env) warnedWithError(msg string) int {
	e.t.Helper()
	n := 0
	for _, r := range e.logs.records(e.t) {
		if m, _ := r["msg"].(string); strings.Contains(m, msg) && r["level"] == "WARN" {
			if _, ok := r["error"]; !ok {
				e.t.Errorf("경고에 원인 전문이 없다: %v", r)
			}
			n++
		}
	}
	return n
}

// 공통 원장 조회가 실패하면 「기록 없음」이 아니다 - 쓰기 0 의 503 idempotency_unavailable 이다. 없음으로 접으면 재기동 뒤 같은 키의
// 재시도가 판단을 두 번 남긴다. 거절은 어디에도 안 남아 같은 키가 고친 뒤 그대로 선다. 조회 실패는 원인과 함께 로그에 남는다.
func TestBrokenIdemLookupRefusesWithZeroWrites(t *testing.T) {
	e := newEnv(t, nil)
	sess := e.openSession("cc-1")
	real := e.srv.idem.db
	e.srv.idem.db = faultyBacking{inner: real, get: errBrokenBacking}
	note := map[string]any{"project": testProject, "session_id": sess, "kind": "decision", "body": "본문"}

	w := e.do(http.MethodPost, "/api/v1/judgments", note, withKey("cc-1:broken"))
	if w.Code != http.StatusServiceUnavailable || errorOf(t, w)["code"] != CodeIdempotencyUnavailable {
		t.Fatalf("공통 원장 조회 실패가 %d 다 - 503 %s 여야 한다: %s", w.Code, CodeIdempotencyUnavailable, w.Body.String())
	}
	if got := e.judgmentCount(model.JudgmentDecision); got != 0 {
		t.Fatalf("조회 실패로 거절했는데 판단이 %d 건 들어갔다", got)
	}
	if e.warnedWithError("멱등 키 조회 실패") == 0 {
		t.Error("조회가 고장났는데 아무 줄도 안 남았다")
	}

	e.srv.idem.db = real
	if w := e.do(http.MethodPost, "/api/v1/judgments", note, withKey("cc-1:broken")); w.Code != http.StatusCreated ||
		w.Header().Get("Idempotency-Replayed") != "" {
		t.Fatalf("고친 뒤 같은 키가 %d replayed=%q - 새로 처리돼야 한다(거절은 안 남는다): %s", w.Code,
			w.Header().Get("Idempotency-Replayed"), w.Body.String())
	}
}

// 저장(Put)의 실패는 요청을 죽이지 않는다 - 업무는 이미 커밋됐고 응답도 나갔다. 다만 삼키지도 않는다.
func TestBrokenIdemSaveDoesNotFailTheRequestButIsLogged(t *testing.T) {
	e := newEnv(t, nil)
	e.srv.idem.db = faultyBacking{inner: e.srv.idem.db, put: errBrokenBacking}
	sess := e.openSession("cc-1")

	w := e.do(http.MethodPost, "/api/v1/judgments", map[string]any{
		"project": testProject, "session_id": sess, "kind": "decision", "body": "본문",
	}, withKey("cc-1:broken-put"))
	if w.Code != http.StatusCreated {
		t.Fatalf("멱등 기록 저장 고장이 요청을 죽였다: %d %s", w.Code, w.Body.String())
	}
	if e.warnedWithError("멱등 기록 저장 실패") == 0 {
		t.Error("영속 계층이 고장났는데 아무 줄도 안 남았다 — 보장이 꺼진 사실이 어디에도 없다")
	}
}

// ─────────────────────────────────────────────────────────────────────────────
// 어느 라우트를 남기나 — 순수 함수
// ─────────────────────────────────────────────────────────────────────────────

func TestJudgePersistIdempotency(t *testing.T) {
	cases := []struct {
		method, path string
		want         bool
		wantInReason string
	}{
		// REST 등록: 카드 · 알림과 같은 트랜잭션에서 서비스가 공통 표에 남긴다(service.AddAsk) - 미들웨어는 안 남긴다.
		{http.MethodPost, "/api/v1/items", false, "한 트랜잭션에 쓴다"},
		{http.MethodPost, "/api/v1/items/t9-a/finish", true, "추가 전용"},
		// 카드 칸 입구 둘: 마무리는 옛 경로와 같은 영속, 등록은 옛 등록과 같이 업무 트랜잭션이 정본이다.
		{http.MethodPost, "/api/v1/items/t9-a/finish/card", true, "추가 전용"},
		{http.MethodPost, "/api/v1/items/a%2Fb/finish/card", true, "추가 전용"},
		{http.MethodPost, "/api/v1/items/card", false, "한 트랜잭션에 쓴다"},
		{http.MethodPost, "/api/v1/items/t9-a/finish/cards", false, "메모리 표로 충분"},
		{http.MethodPost, "/api/v1/items/t9-a/finish/card/x", false, "메모리 표로 충분"},
		{http.MethodPost, "/api/v1/judgments", true, "추가 전용"},
		{http.MethodPost, "/api/v1/counters/contract_revision/next", true, "되돌릴 수 없다"},

		// 되돌릴 수 있거나(upsert) 응답이 지금 상태인 것들.
		{http.MethodPost, "/api/v1/sessions", false, "메모리 표로 충분"},
		{http.MethodPatch, "/api/v1/sessions/s1", false, "메모리 표로 충분"},
		{http.MethodPost, "/api/v1/sessions/s1/signals", false, "메모리 표로 충분"},
		{http.MethodPost, "/api/v1/footprints", false, "메모리 표로 충분"},
		{http.MethodPost, "/api/v1/items/t9-a/claim", false, "메모리 표로 충분"},
		{http.MethodPut, "/api/v1/snapshots/k", false, "메모리 표로 충분"},

		// 랜딩 레인 둘. 안 남기는 것이 판정이고, **사유가 서로 다르다** —
		// 하나는 응답이 지금 상태라서, 하나는 두 번째 호출이 구조적으로 거절돼서다.
		{http.MethodPost, "/api/v1/landing", false, "지금 내 차례인가"},
		{http.MethodPost, "/api/v1/landing/rows/12/release", false, "중복이 원리적으로 안 생긴다"},
		// 선점 회수 — 레인 회수와 같은 사유(두 번째 호출은 살아 있는 선점이 없어 거절).
		{http.MethodPost, "/api/v1/items/t9-a/claim/release", false, "중복이 원리적으로 안 생긴다"},
		// 서브 프로젝트 쓰기: 개정을 남기지만 개정 행이 멱등 기록이라 미들웨어 기록은 안 남긴다.
		{http.MethodPost, "/api/v1/projects/p1/subprojects", false, "개정 행이 멱등 기록"},
		{http.MethodPost, "/api/v1/projects/a%2Fb/subprojects", false, "개정 행이 멱등 기록"},
		{http.MethodPost, "/api/v1/projects/p1/subprojectsX", false, "메모리 표로 충분"},
		// 카드 고정: 서비스가 고정과 같은 트랜잭션에서 공통 표에 남긴다 - 미들웨어는 안 남긴다.
		{http.MethodPost, "/api/v1/items/t9-a/subproject", false, "한 트랜잭션에 쓴다"},
		{http.MethodPost, "/api/v1/items/t9-a/subprojectX", false, "메모리 표로 충분"},
		// 카드 부모: 고정과 같다(부모 칸 · 기록과 같은 트랜잭션).
		{http.MethodPost, "/api/v1/items/t9-a/parent", false, "한 트랜잭션에 쓴다"},
		{http.MethodPost, "/api/v1/items/t9-a/parentX", false, "메모리 표로 충분"},
		// 표 밖: 경계는 구조로 잡는다(접두 문자열이면 아래가 통과한다).
		{http.MethodPost, "/api/v1/landingX", false, "메모리 표로 충분"},
		{http.MethodPost, "/api/v1/landing/rows/12", false, "메모리 표로 충분"},
		{http.MethodPost, "/api/v1/landing/rows/12/released", false, "메모리 표로 충분"},

		// 읽기.
		{http.MethodGet, "/api/v1/items/next", false, "읽기 요청"},
		{http.MethodGet, "/api/v1/judgments", false, "읽기 요청"},

		// ★ 표 밖: 접두 문자열로 맞추면 아래가 통과한다. 경계는 구조로 잡는다.
		{http.MethodPost, "/api/v1/itemsXYZ", false, "메모리 표로 충분"},
		{http.MethodPost, "/api/v1/items/a/b/c", false, "메모리 표로 충분"},
		{http.MethodPost, "/api/v1/items/a/finished", false, "메모리 표로 충분"},
		{http.MethodPost, "/api/v2/judgments", false, "메모리 표로 충분"},
		{http.MethodPost, "/judgments", false, "메모리 표로 충분"},
		{http.MethodPost, "", false, "메모리 표로 충분"},
	}
	for _, c := range cases {
		t.Run(c.method+" "+c.path, func(t *testing.T) {
			got := JudgePersistIdempotency(c.method, c.path)
			if got.Persist != c.want {
				t.Errorf("Persist = %v, want %v (사유: %s)", got.Persist, c.want, got.Reason)
			}
			if !strings.Contains(got.Reason, c.wantInReason) {
				t.Errorf("사유에 %q 가 없다: %q", c.wantInReason, got.Reason)
			}
		})
	}
}

// 표 밖 케이스: 사유는 **어떤 입력에도** 비면 안 된다.
func TestJudgePersistIdempotencyAlwaysGivesReason(t *testing.T) {
	methods := []string{"GET", "POST", "PUT", "PATCH", "DELETE", "HEAD", "", "post"}
	paths := []string{"", "/", "//", "/api", "/api/v1", "/api/v1/items", "/api/v1/items/",
		"/api/v1/items//finish", "/api/v1/counters//next", strings.Repeat("/x", 40)}
	for _, m := range methods {
		for _, p := range paths {
			if strings.TrimSpace(JudgePersistIdempotency(m, p).Reason) == "" {
				t.Fatalf("사유가 비었다: %q %q", m, p)
			}
		}
	}
	// 소문자 메서드도 같은 판정이어야 한다 — 대소문자로 축이 갈리면 우회가 생긴다.
	if JudgePersistIdempotency("post", "/api/v1/judgments").Persist !=
		JudgePersistIdempotency("POST", "/api/v1/judgments").Persist {
		t.Fatal("메서드 대소문자에 따라 판정이 갈린다")
	}
}

// 영속 표에 남은 기록이라도 지금 저장 판정(KeepIdemResponse)이 남기지 않을 응답이면 재생하지 않고 새로 처리한다 - 그 판정이 생기기 전의 판이
// 남긴 남의 선점 거절(409 claim_held)이 배포 뒤 같은 키의 재시도에 TTL 동안 나가지 않게. 지금도 남기는 응답(200 · 다른 409)은 그대로 재생한다.
func TestPersistedRecordIsReplayedOnlyWhenTheRuleStillKeepsIt(t *testing.T) {
	ctx := context.Background()
	for _, c := range []struct {
		name       string
		status     int
		code       string
		wantReplay bool
	}{
		{"옛 판의 claim_held 409", http.StatusConflict, "claim_held", false},
		{"옛 판의 넘겨받기 거절 409", http.StatusConflict, service.TakeRefusalCodes[0], false},
		{"다른 409", http.StatusConflict, "item_closed", true},
		{"성공", http.StatusOK, "", true},
	} {
		mem := newMemBacking()
		s := newIdemStoreOn(mem)
		body := []byte(`{"ok":true}`)
		if c.code != "" {
			body, _ = json.Marshal(ErrorBody{Error: ErrorDetail{Code: c.code, Message: "m"}})
		}
		mem.recs["k"] = store.IdemRecord{Key: "k", Fingerprint: "fp", Status: c.status, ContentType: "application/json", Body: body, At: time.Now()}
		e, replay, m, err := s.begin(ctx, "k", "fp", idemRouteOf(PersistVerdict{Persist: true}, replayAsIs))
		if err != nil || e == nil || replay != c.wantReplay || (m != nil && m.Conflict) {
			t.Errorf("%s: entry=%v replay=%v match=%+v err=%v", c.name, e != nil, replay, m, err)
		}
		// 재생하지 않는 기록은 「기록 없음」과 한 경로다 - 같은 키가 보드 이름 공간에 있으면 그 충돌 확인을 건너뛰지 않는다.
		if !c.wantReplay {
			mem.recs[BoardIdemKey("k")] = store.IdemRecord{Key: BoardIdemKey("k"), Fingerprint: "fp-b", Status: http.StatusOK, ContentType: "application/json",
				Body: []byte(`{}`), At: time.Now()}
			if _, replay, m, err := newIdemStoreOn(mem).begin(ctx, "k", "fp", idemRouteOf(PersistVerdict{Persist: true}, replayAsIs)); err != nil || replay || m == nil || !m.Conflict {
				t.Errorf("%s: 보드 이름 공간 충돌 = replay %v match %+v err %v", c.name, replay, m, err)
			}
			delete(mem.recs, BoardIdemKey("k"))
		}
		// 개정 원장 확인도 건너뛰지 않는다: 같은 키가 서브 프로젝트 쓰기에 쓰였으면 재생하지 않는 기록은 충돌이고, 재생하는 기록은 그대로 재생이다.
		mem.subTaken = map[string]bool{idemKeyDigest("k"): true}
		if _, replay, m, err := newIdemStoreOn(mem).begin(ctx, "k", "fp", idemRouteOf(PersistVerdict{Persist: true}, replayAsIs)); err != nil ||
			replay != c.wantReplay || (m != nil && m.Conflict) == c.wantReplay || (!c.wantReplay && !strings.Contains(m.Reason, "서브 프로젝트")) {
			t.Errorf("%s: 개정 원장에 같은 키 = replay %v match %+v err %v", c.name, replay, m, err)
		}
		mem.subTaken = nil
		// 다른 지문은 기록이 무엇이든 충돌이다(재생 판정과 무관하다).
		if _, replay, m, err := newIdemStoreOn(mem).begin(ctx, "k", "fp-other", idemRouteOf(PersistVerdict{Persist: true}, replayAsIs)); err != nil || replay || m == nil || !m.Conflict {
			t.Errorf("%s: 다른 지문 = replay %v match %+v err %v", c.name, replay, m, err)
		}
	}
}

func newIdemStoreOn(b idemBacking) *idemStore {
	s := newIdemStore(time.Hour, 16, time.Now)
	s.db = b
	return s
}
