package api

import (
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/kweiza/flightdeck/internal/service"
	"github.com/kweiza/flightdeck/internal/store"
)

// 사람 동작 라우트(POST /api/v1/items/{id}/act)의 HTTP 표면: 인증 · 인가 · 거절 본문(current) · 멱등(코드별 남김, 재기동 너머 재생과 그
// 재인가) · `/` 를 품은 카드 id. 판정 자체(표지 대조 · 경합 · 롤백)는 service 의 human_act_test.go 가 잰다.

// actCardBody 는 보기 둘(A · B)의 결정 카드 본문이다.
const actCardBody = "### 질문\n무엇으로 할까?\n### 보기: A\n가\n### 보기: B\n나\n선택: A | B"

// actEnv 는 계정 셋(관리자 · alice · bob)의 기기 토큰과, 담당자가 alice 인 사람 차례 결정 카드를 만드는 함수다.
type actEnv struct {
	*env
	adm, alice, bob reqOpt
}

func newActEnv(t *testing.T) actEnv {
	t.Helper()
	e := newEnv(t, func(o *Options) { o.Token = sharedToken })
	admin := e.bootstrapOn("admin").AccountID
	e.member("alice")
	e.member("bob")
	a := actEnv{env: e, adm: bearer(e.device("m-a", admin)), alice: bearer(e.device("m-b", "alice")), bob: bearer(e.device("m-c", "bob"))}
	e.openSessionWith("cc-a", nil, a.adm) // 프로젝트를 등록한다
	return a
}

// card 는 alice 가 맡은 사람 차례 결정 카드 id 를 만든다.
func (a actEnv) card(t *testing.T, id string) {
	t.Helper()
	a.okBody(t, a.write(http.MethodPost, "/api/v1/items", map[string]any{
		"project": testProject, "id": id, "title": id, "body": "결정 카드", "labels": []string{"status:human"}}, a.adm), "항목")
	// 손 꼴 결정 본문은 새 쓰기에서 거절이다(카드 규약) - 옛 카드 꼴은 원장에 직접 둔다(읽기 · 고르기는 옛 꼴을 그대로 받는다).
	a.rawExec("UPDATE item SET assignee = 'alice', body = " + sqlLit(actCardBody) + " WHERE id = " + sqlLit(id))
}

// view 는 상세(GET /api/v1/items/{id})의 view 다 - 화면이 본 표지.
func (a actEnv) view(t *testing.T, id string) map[string]any {
	t.Helper()
	d := a.okBody(t, a.do(http.MethodGet, "/api/v1/items/"+url.PathEscape(id)+"?project="+testProject, nil, a.adm), "상세")
	v, ok := d["view"].(map[string]any)
	if !ok {
		t.Fatalf("상세에 view 가 없다: %v", d)
	}
	return v
}

// choose 는 표지 v 를 그대로 실은 고르기 본문이다.
func choose(v map[string]any, choice string) map[string]any {
	return map[string]any{"project": testProject, "action": "choose", "choice": choice,
		"expected_rev": v["rev"], "expected_column": v["column"], "expected_turn": v["turn"], "expected_human_state": v["human_state"]}
}

func actPath(id string) string { return "/api/v1/items/" + url.PathEscape(id) + "/act" }

func TestHumanActOverHTTP(t *testing.T) {
	a := newActEnv(t)
	a.card(t, "card")
	hz := a.okBody(t, a.do(http.MethodGet, "/healthz", nil), "healthz")
	if hz["human_act"] != true {
		t.Fatalf("/healthz 의 human_act = %v - 보드가 새 길을 못 고른다", hz["human_act"])
	}
	v := a.view(t, "card")
	got := a.okBody(t, a.write(http.MethodPost, actPath("card"), choose(v, "A"), a.alice), "고르기")
	after, _ := got["view"].(map[string]any)
	j, _ := got["judgment"].(map[string]any)
	if after["chosen"] != "A" || after["human_state"] != "back" || j == nil || after["turn"] != v["turn"] || after["acted"] != true ||
		got["unchanged"] != false {
		t.Fatalf("응답 = %v", got)
	}
	if lb := a.rawCell("SELECT labels FROM item WHERE id = 'card'"); lb != `["status:human-done"]` {
		t.Fatalf("꼬리표 = %s", lb)
	}
}

// TestHumanActRefusalsOverHTTP 는 거절마다 업무 표가 그대로이고 멱등 표에는 KeepIdemResponse 가 남기는 코드만 한 행이 느는지,
// 409 의 current 가 인가를 지난 거절에만 실리는지 잰다.
func TestHumanActRefusalsOverHTTP(t *testing.T) {
	a := newActEnv(t)
	a.card(t, "card")
	v := a.view(t, "card")
	a.card(t, "edited")
	ev := a.view(t, "edited")
	body := actCardBody + "\n덧붙임"
	if err := a.st.Tx(t.Context(), func(x *store.Tx) error {
		_, err := x.AmendItem(testProject, "edited", store.AmendPatch{Body: &body, Reason: "고침"}, "")
		return err
	}); err != nil {
		t.Fatal(err)
	}
	a.card(t, "shut")
	sv := a.view(t, "shut")
	a.rawExec("UPDATE item SET state = 'done', closed_at = '2026-01-02T00:00:00.000000Z' WHERE id = 'shut'")
	toDone := map[string]any{"project": testProject, "action": "move", "to": "done", "expected_rev": v["rev"], "expected_column": v["column"]}
	noTurn := choose(v, "A")
	delete(noTurn, "expected_turn")
	noState := choose(v, "A")
	delete(noState, "expected_human_state")

	cases := []struct {
		name    string
		path    string
		body    map[string]any
		who     []reqOpt
		status  int
		code    string
		current bool
	}{
		{"낡은 개정", actPath("edited"), choose(ev, "A"), []reqOpt{a.alice}, 409, service.CodeRevMismatch, true},
		{"닫힌 카드", actPath("shut"), choose(sv, "A"), []reqOpt{a.alice}, 409, service.CodeItemClosed, true},
		{"끝남으로", actPath("card"), toDone, []reqOpt{a.alice}, 409, service.CodeDoneByCoordinator, false},
		{"없는 보기", actPath("card"), choose(v, "C"), []reqOpt{a.alice}, 400, service.CodeBadChoice, false},
		{"세대 없음", actPath("card"), noTurn, []reqOpt{a.alice}, 400, service.CodeExpectedMissing, false},
		{"사람 상태 없음", actPath("card"), noState, []reqOpt{a.alice}, 400, service.CodeExpectedMissing, false},
		{"남의 카드", actPath("card"), choose(v, "A"), []reqOpt{a.bob}, 403, "human_act_forbidden", false},
		{"없는 카드", actPath("ghost"), choose(v, "A"), []reqOpt{a.alice}, 404, "", false},
		{"쿠키만", actPath("card"), choose(v, "A"), []reqOpt{a.webSession("alice")}, 401, "", false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			before := a.ledgerPrint()
			w := a.write(http.MethodPost, c.path, c.body, c.who...)
			if w.Code != c.status {
				t.Fatalf("%d %s, want %d", w.Code, w.Body.String(), c.status)
			}
			er := errorOf(t, w)
			if c.code != "" && er["code"] != c.code {
				t.Fatalf("code = %v, want %s", er["code"], c.code)
			}
			if _, has := er["current"]; has != c.current {
				t.Fatalf("current 있음 = %v, want %v: %s", has, c.current, w.Body.String())
			}
			wantChanged := []string{}
			if KeepIdemResponse(replayNeedsHumanAct, w.Code, RecordedErrorCode(w.Body.Bytes())) {
				wantChanged = []string{"idempotency"}
			}
			if ch := changedTables(before, a.ledgerPrint()); !slices.Equal(ch, wantChanged) && !(len(ch) == 0 && len(wantChanged) == 0) {
				t.Fatalf("바뀐 표 = %v, want %v", ch, wantChanged)
			}
		})
	}
}

// TestHumanActStaleRefusalRecoversWithTheSameKey 는 지금 표지를 싣는 409 가 멱등 기록에 안 남아, 원장이 풀린 뒤 같은 키 · 같은 본문의
// 재시도가 새로 처리되어 서고, 그다음 같은 키는 재기동 너머에서도 그 성공을 재생하는지 잰다. 풀리는 길은 선점이다: 세션이 카드를 쥔
// 동안 화면의 표지(사람 차례 열)는 column_mismatch 이고, 선점이 풀리면 같은 본문이 맞는 표지다. 다시 묻기는 풀림이 아니다 - 그 앞에 본
// 표지는 새 세대에서 turn_changed 다(이것도 안 남긴다).
func TestHumanActStaleRefusalRecoversWithTheSameKey(t *testing.T) {
	a := newActEnv(t)
	a.card(t, "card")
	v := a.view(t, "card")
	sid := a.openSessionWith("cc-grab", nil, a.adm)
	if _, err := a.st.ClaimItem(t.Context(), testProject, "card", sid, time.Now()); err != nil {
		t.Fatal(err)
	}
	req := choose(v, "B")
	idem := a.rawCount("idempotency")
	w := a.do(http.MethodPost, actPath("card"), req, a.alice, withKey("act:1"))
	if w.Code != http.StatusConflict || errorOf(t, w)["code"] != service.CodeColumnMismatch {
		t.Fatalf("선점 중 = %d %s", w.Code, w.Body.String())
	}
	if n := a.rawCount("idempotency"); n != idem {
		t.Fatalf("지금 표지 409 가 멱등 표에 %d행을 남겼다", n-idem)
	}
	// 선점을 푼다 - 그 카드를 연 계정 · 기기(a.adm)의 놓기다(계정으로 연 카드의 선점은 그 주체만 다룬다 - store.Tx.ClaimOwned).
	mustWrite(t, a.write(http.MethodPost, "/api/v1/claims/leave", map[string]any{
		"project": testProject, "session_id": sid, "item_id": "card", "reason": "선점을 푼다"}, a.adm), "leave")
	w = a.do(http.MethodPost, actPath("card"), req, a.alice, withKey("act:1"))
	if w.Code != http.StatusOK || w.Header().Get("Idempotency-Replayed") != "" {
		t.Fatalf("풀린 뒤 같은 키 = %d replayed=%q %s", w.Code, w.Header().Get("Idempotency-Replayed"), w.Body.String())
	}
	a.restart()
	w = a.do(http.MethodPost, actPath("card"), req, a.alice, withKey("act:1"))
	if w.Code != http.StatusOK || w.Header().Get("Idempotency-Replayed") != "true" {
		t.Fatalf("재기동 뒤 같은 키 = %d replayed=%q %s", w.Code, w.Header().Get("Idempotency-Replayed"), w.Body.String())
	}
	if n := a.rawCell("SELECT count(*) FROM judgment WHERE title LIKE '[fdboard] 소유자 선택%'"); n != "1" {
		t.Fatalf("고르기 노트 %s건 - 재생이 다시 썼다", n)
	}

	// 조정자가 다시 묻는다(fd label: human-done 은 이미다 - human 으로). 그 앞에 본 표지(v)는 새 세대에서 turn_changed 이고 안 남는다.
	a.okBody(t, a.write(http.MethodPost, "/api/v1/items/card/label", map[string]any{
		"project": testProject, "add": []string{"status:human"}}, a.adm), "다시 묻기")
	idem = a.rawCount("idempotency")
	w = a.do(http.MethodPost, actPath("card"), choose(v, "A"), a.alice, withKey("act:4"))
	er := errorOf(t, w)
	cur, _ := er["current"].(map[string]any)
	if w.Code != http.StatusConflict || er["code"] != service.CodeTurnChanged || cur == nil || cur["turn"] == v["turn"] {
		t.Fatalf("다시 묻기 뒤 옛 표지 = %d %s", w.Code, w.Body.String())
	}
	if n := a.rawCount("idempotency"); n != idem {
		t.Fatalf("turn_changed 409 가 멱등 표에 %d행을 남겼다", n-idem)
	}
	a.okBody(t, a.write(http.MethodPost, actPath("card"), choose(a.view(t, "card"), "A"), a.alice), "다시 읽은 표지로 고르기")
}

// TestHumanActCurrentIsNotReplayedAfterDemotion 은 지금 표지(current)를 실은 409 를 받은 주체가 그 카드를 잃은 뒤 같은 키로 다시
// 보내면, 옛 409 의 current(고른 보기 · 세대)를 재생으로 받지 않고 지금 판정(403, current 없음)을 받는지 잰다 - 그 409 는 멱등 기록에
// 없다. 관리자에서 회원으로 강등된 주체(서버 소유자가 아닌 관리자)도 같다.
func TestHumanActCurrentIsNotReplayedAfterDemotion(t *testing.T) {
	a := newActEnv(t)
	a.member("carol")
	a.rawExec("UPDATE account SET role = 'admin' WHERE id = 'carol'")
	carol := bearer(a.device("m-d", "carol"))
	a.card(t, "card")
	v := a.view(t, "card")
	a.okBody(t, a.write(http.MethodPost, actPath("card"), choose(v, "A"), a.alice), "첫 고르기")
	// 지금 표지를 싣는 409 는 낡은 차례(turn_changed)로 만든다 - 같은 차례의 둘째 고르기는 200 conflict 라 409 가 아니다.
	stale := choose(v, "B")
	stale["expected_turn"] = v["turn"].(float64) + 1000
	for _, c := range []struct {
		name    string
		who     reqOpt
		key     string
		demote  string
		restore string
	}{
		{"담당자가 카드를 넘김", a.alice, "act:5", "UPDATE item SET assignee = 'bob' WHERE id = 'card'",
			"UPDATE item SET assignee = 'alice' WHERE id = 'card'"},
		{"관리자가 회원으로 강등", carol, "act:6", "UPDATE account SET role = 'member' WHERE id = 'carol'",
			"UPDATE account SET role = 'admin' WHERE id = 'carol'"},
	} {
		t.Run(c.name, func(t *testing.T) {
			w := a.do(http.MethodPost, actPath("card"), stale, c.who, withKey(c.key))
			er := errorOf(t, w)
			if w.Code != http.StatusConflict || er["code"] != service.CodeTurnChanged || er["current"] == nil {
				t.Fatalf("인가된 둘째 고르기 = %d %s", w.Code, w.Body.String())
			}
			a.rawExec(c.demote)
			defer a.rawExec(c.restore)
			for _, restart := range []bool{false, true} {
				if restart {
					a.restart()
				}
				w = a.do(http.MethodPost, actPath("card"), stale, c.who, withKey(c.key))
				er = errorOf(t, w)
				if _, has := er["current"]; w.Code != http.StatusForbidden || has || w.Header().Get("Idempotency-Replayed") != "" {
					t.Fatalf("잃은 뒤 같은 키(재기동 %v) = %d replayed=%q %s", restart, w.Code,
						w.Header().Get("Idempotency-Replayed"), w.Body.String())
				}
			}
		})
	}
}

// TestHumanActReplayRechecksTheCurrentAssignee 는 성공의 재생이 지금 주체 · 지금 담당자로 다시 인가되는지 잰다: 고른 뒤 카드가 남에게
// 넘어가면 고른 사람의 같은 키는 403 이고(옛 성공을 못 받는다), 아무것도 안 쓴다.
func TestHumanActReplayRechecksTheCurrentAssignee(t *testing.T) {
	a := newActEnv(t)
	a.card(t, "card")
	req := choose(a.view(t, "card"), "A")
	if w := a.do(http.MethodPost, actPath("card"), req, a.alice, withKey("act:2")); w.Code != http.StatusOK {
		t.Fatalf("고르기 = %d %s", w.Code, w.Body.String())
	}
	a.rawExec("UPDATE item SET assignee = 'bob' WHERE id = 'card'")
	a.restart()
	before := a.ledgerPrint()
	w := a.do(http.MethodPost, actPath("card"), req, a.alice, withKey("act:2"))
	if w.Code != http.StatusForbidden || errorOf(t, w)["code"] != "human_act_forbidden" {
		t.Fatalf("넘어간 뒤 재생 = %d %s", w.Code, w.Body.String())
	}
	if ch := changedTables(before, a.ledgerPrint()); len(ch) != 0 {
		t.Fatalf("재생 거절이 표 %v 를 바꿨다", ch)
	}
	a.rawExec("UPDATE item SET assignee = 'alice' WHERE id = 'card'")
	if w := a.do(http.MethodPost, actPath("card"), req, a.alice, withKey("act:2")); w.Code != http.StatusOK ||
		w.Header().Get("Idempotency-Replayed") != "true" {
		t.Fatalf("다시 맡은 뒤 재생 = %d replayed=%q", w.Code, w.Header().Get("Idempotency-Replayed"))
	}
}

// TestHumanActReplayTrimsLikeTheFirstRun 은 재생의 재인가가 처음 처리와 같은 함수로 요청 칸을 다듬는지 잰다: 앞뒤 공백이 붙은 동작
// 이름(" done ")으로 선 요청의 같은 키는 재기동 뒤에도 그 성공을 재생한다(재인가가 다듬지 않으면 모르는 동작으로 403 이다).
func TestHumanActReplayTrimsLikeTheFirstRun(t *testing.T) {
	a := newActEnv(t)
	a.card(t, "card")
	v := a.view(t, "card")
	req := map[string]any{"project": " " + testProject + " ", "action": " done ", "expected_rev": v["rev"], "expected_column": v["column"],
		"expected_turn": v["turn"], "expected_human_state": v["human_state"]}
	if w := a.do(http.MethodPost, actPath("card"), req, a.alice, withKey("act:7")); w.Code != http.StatusOK {
		t.Fatalf("공백 붙은 했어 = %d %s", w.Code, w.Body.String())
	}
	a.restart()
	w := a.do(http.MethodPost, actPath("card"), req, a.alice, withKey("act:7"))
	if w.Code != http.StatusOK || w.Header().Get("Idempotency-Replayed") != "true" {
		t.Fatalf("재기동 뒤 같은 키 = %d replayed=%q %s", w.Code, w.Header().Get("Idempotency-Replayed"), w.Body.String())
	}
}

// TestHumanActSlashIDPersistsAcrossRestart 는 `/` 를 품은 카드 id(`a%2Fb`)의 사람 동작도 원장 멱등 대상이라, 재기동 뒤 같은 키가
// 댓글을 두 번 남기지 않고 재생되는지 잰다.
func TestHumanActSlashIDPersistsAcrossRestart(t *testing.T) {
	a := newActEnv(t)
	a.card(t, "a/b")
	note := map[string]any{"project": testProject, "action": "note", "text": "한마디"}
	path := actPath("a/b")
	if path != "/api/v1/items/a%2Fb/act" {
		t.Fatalf("경로 = %s", path)
	}
	if w := a.do(http.MethodPost, path, note, a.bob, withKey("act:3")); w.Code != http.StatusOK {
		t.Fatalf("댓글 = %d %s", w.Code, w.Body.String())
	}
	a.restart()
	w := a.do(http.MethodPost, path, note, a.bob, withKey("act:3"))
	if w.Code != http.StatusOK || w.Header().Get("Idempotency-Replayed") != "true" {
		t.Fatalf("재기동 뒤 = %d replayed=%q %s", w.Code, w.Header().Get("Idempotency-Replayed"), w.Body.String())
	}
	if n := a.rawCell("SELECT count(*) FROM judgment WHERE title = '[fdboard] 소유자 댓글'"); n != "1" {
		t.Fatalf("댓글 %s건 - 재기동 뒤 재시도가 다시 썼다", n)
	}
}

// TestHumanActRouting 은 판정 셋(미들웨어 영속 판정 · 재생 인가 갈래 · 남김)이 /act 를 경로 마디로 가르는지 잰다. /act 는 업무 트랜잭션
// 멱등이라 미들웨어는 영속도 메모리도 안 남긴다(사유는 「한 트랜잭션」) - 마디가 다른 경로는 기본 가지다.
func TestHumanActRouting(t *testing.T) {
	for _, c := range []struct {
		path string
		want bool
	}{
		{"/api/v1/items/x/act", true},
		{"/api/v1/items/a%2Fb/act", true},
		{"/api/v1/items/a/b/act", false}, // 마디가 여섯이다 - 라우터도 /act 로 안 고른다
		{"/api/v1/items/x/acts", false},
		{"/api/v1/items/x/act/y", false},
	} {
		if got := JudgePersistIdempotency(http.MethodPost, c.path); got.Persist || strings.Contains(got.Reason, "한 트랜잭션") != c.want {
			t.Errorf("JudgePersistIdempotency(%s) = %+v, 업무 트랜잭션 갈래 want %v", c.path, got, c.want)
		}
	}
	if JudgePersistIdempotency(http.MethodGet, "/api/v1/items/x/act").Persist {
		t.Error("읽기가 원장 멱등 대상이다")
	}
	e := newEnv(t, nil)
	for _, c := range []struct {
		target string
		want   replayRule
	}{
		{"/api/v1/items/x/act", replayNeedsHumanAct},
		{"/api/v1/items/a%2Fb/act", replayNeedsHumanAct},
		{"/api/v1/items/x/assign", replayNeedsAssign},
		{"/api/v1/items/x/label", replayAsIs},
	} {
		r := httptest.NewRequest(http.MethodPost, c.target, nil)
		_, pattern := e.srv.mux.Handler(r)
		if got := ReplayRule(r.Method, pattern, r.URL.Path); got != c.want {
			t.Errorf("%s (패턴 %q) → %v, want %v", c.target, pattern, got, c.want)
		}
	}
	// 사람 동작 · 담당자 바꾸기 라우트는 업무 트랜잭션 멱등이라(담당자는 알림 원장부터 - 담당자 · 알림 · 응답을 한 Tx 에 봉인한다) 미들웨어는
	// 어느 응답도 안 남긴다(성공 · 지금 표지 409 · 그 밖 거절 모두 - 성공은 서비스가 같은 트랜잭션에 남기고 거절은 저장 0). 같은 코드
	// 글자라도 다른 라우트(꼬리표)의 409 는 남긴다.
	for _, rule := range []replayRule{replayNeedsHumanAct, replayNeedsAssign} {
		for _, status := range []int{http.StatusOK, http.StatusBadRequest, http.StatusNotFound, http.StatusConflict} {
			if KeepIdemResponse(rule, status, service.CodeDoneByCoordinator) {
				t.Errorf("라우트(%v)의 %d 를 미들웨어가 남긴다 - 업무 트랜잭션이 정본이다", rule, status)
			}
		}
	}
	for _, code := range service.HumanActCurrentCodes {
		if KeepIdemResponse(replayNeedsHumanAct, http.StatusConflict, code) {
			t.Errorf("사람 동작의 지금 표지 409 %s 를 남긴다", code)
		}
		if !KeepIdemResponse(replayAsIs, http.StatusConflict, code) {
			t.Errorf("다른 라우트의 409 %s 는 남겨야 한다", code)
		}
	}
}
