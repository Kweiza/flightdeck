package api

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/kweiza/flightdeck/internal/auth"
	"github.com/kweiza/flightdeck/internal/store"
)

// 소유권의 둘째 축 - 세션 대행이 아닌 사람 동작(남의 카드 닫기 · 회수 표면)은 계정으로 가른다(service.CanCloseCard · CanReclaim).
// 그리고 인가를 비켜 가는 세 길: 명시했지만 없는 세션, 업그레이드 전에 저장된 성공 응답의 재생, 회수 표면의 무판정.

// assertRefusedUnchanged 는 요청 하나가 want 상태(code 가 비지 않으면 그 오류 코드)이고 원장의 어느 표도 안 바뀌었는지 잰다.
func (e *env) assertRefusedUnchanged(t *testing.T, what string, want int, code string, send func() *httpResult) {
	t.Helper()
	before := e.ledgerPrint()
	r := send()
	if r.status != want || (code != "" && r.code != code) {
		t.Errorf("%s: %d %s - %d %s 여야 한다(%s)", what, r.status, r.code, want, code, clip(r.body, 300))
	}
	if ch := changedTables(before, e.ledgerPrint()); len(ch) > 0 {
		t.Errorf("%s: 거절이 원장 표 %v 를 바꿨다", what, ch)
	}
}

type httpResult struct {
	status     int
	code, body string
}

// resultOf 는 응답의 상태 · 오류 코드 · 본문이다.
func resultOf(w *httptest.ResponseRecorder) *httpResult {
	r := &httpResult{status: w.Code, body: w.Body.String()}
	var m map[string]any
	if w.Code >= 400 && json.Unmarshal(w.Body.Bytes(), &m) == nil {
		if er, ok := m["error"].(map[string]any); ok {
			r.code, _ = er["code"].(string)
		}
	}
	return r
}

// TestNamedButMissingSessionIsNotFoundBeforeAnyWrite 는 고침 2 다: 기기 토큰이 세션 id 를 댔는데 원장에 없으면 404 이고 원장이 그대로다.
// 판정이 그 오류를 버리던 판에서 꼬리표 · 선행 끊기는 세션을 안 읽어 항목을 바꾸고 없는 세션 id 로 이벤트를 남겼다.
func TestNamedButMissingSessionIsNotFoundBeforeAnyWrite(t *testing.T) {
	for _, eng := range nulEngines {
		t.Run(string(eng), func(t *testing.T) {
			e := newEnvOn(t, eng, func(o *Options) { o.Token = sharedToken })
			owner := e.bootstrapOn("admin").AccountID
			dev := bearer(e.device("m-a", owner))
			sess := e.openSessionWith("cc-a", nil, dev)
			// ★ 선행 관계를 **먼저 건다**(ownItem 은 dep-1 뒤). 관계가 없으면 인가가 빠져도 선행 끊기는 「그런 선행이 없다」 404 로 원장을
			//   안 바꿔 이 시험이 아무것도 안 잰다.
			e.okBody(t, e.write(http.MethodPost, "/api/v1/items", map[string]any{
				"project": testProject, "session_id": sess, "id": "dep-1", "title": "t", "body": "b"}, dev), "선행 항목")
			e.okBody(t, e.write(http.MethodPost, "/api/v1/items", map[string]any{
				"project": testProject, "session_id": sess, "id": ownItem, "title": "t", "body": "b",
				"after": []map[string]any{{"item": "dep-1"}}}, dev), "항목")
			afters := func() string {
				return e.rawCell("SELECT count(*) FROM item_after WHERE project = " + sqlLit(testProject) + " AND item_id = " + sqlLit(ownItem))
			}
			if n := afters(); n != "1" {
				t.Fatalf("전제가 깨졌다 - %s 의 선행이 %s건이다(1건이어야 끊기를 잰다)", ownItem, n)
			}
			e.okBody(t, e.write(http.MethodPost, "/api/v1/items/"+ownItem+"/label", map[string]any{
				"project": testProject, "session_id": sess, "add": []string{"keep"}}, dev), "꼬리표")
			const ghost = "no-such-session"
			for _, c := range []struct {
				what, path string
				body       map[string]any
			}{
				{"꼬리표", "/api/v1/items/" + ownItem + "/label", map[string]any{"add": []string{"ghost"}}},
				{"선행 끊기", "/api/v1/items/" + ownItem + "/after/cut", map[string]any{"dep": map[string]any{"item": "dep-1"}}},
			} {
				c.body["project"], c.body["session_id"] = testProject, ghost
				e.assertRefusedUnchanged(t, c.what, http.StatusNotFound, "", func() *httpResult {
					w := e.write(http.MethodPost, c.path, c.body, dev)
					return resultOf(w)
				})
			}
			if n := afters(); n != "1" {
				t.Fatalf("없는 세션을 댄 선행 끊기 뒤 %s 의 선행이 %s건이다 - 관계가 그대로 남아야 한다", ownItem, n)
			}
			// 대조: 같은 기기의 있는 세션이면 같은 요청이 끊는다(위 404 가 「선행이 없어서」가 아니라 세션 때문이다).
			e.okBody(t, e.write(http.MethodPost, "/api/v1/items/"+ownItem+"/after/cut", map[string]any{
				"project": testProject, "session_id": sess, "dep": map[string]any{"item": "dep-1"}}, dev), "선행 끊기")
			if n := afters(); n != "0" {
				t.Fatalf("세션을 연 기기의 선행 끊기 뒤에도 선행이 %s건이다", n)
			}
		})
	}
}

// TestClosingAnotherDevicesCardIsAPersonAction 는 중요 3 이다: 은퇴한 기기의 낡은 카드는 같은 계정의 다른 기기나 관리자가 사유를 달아
// 닫는다(사람 동작). 다른 계정의 회원은 403 이고 그 안내가 맞는 표면(fd close --session … --why)을 가리킨다. 닫기 밖의 상태 쓰기는
// 지금처럼 그 세션을 연 기기만 한다.
func TestClosingAnotherDevicesCardIsAPersonAction(t *testing.T) {
	for _, eng := range nulEngines {
		t.Run(string(eng), func(t *testing.T) {
			e := newEnvOn(t, eng, func(o *Options) { o.Token = sharedToken })
			owner := e.bootstrapOn("admin").AccountID
			old := bearer(e.device("m-retired", owner))
			sameAccount := bearer(e.device("m-new", owner))
			e.member("kim")
			kim := bearer(e.device("m-kim", "kim"))
			e.rawExec("INSERT INTO account(id, login, display_name, role, created_at) VALUES (" +
				sqlLit("admin2", "admin2", "admin2", "admin", time.Now().UTC().Format("2006-01-02T15:04:05.000000Z")) + ")")
			admin2 := bearer(e.device("m-admin2", "admin2"))
			sess := e.openSessionWith("cc-retired", nil, old)
			sess2 := e.openSessionWith("cc-retired-2", nil, old)
			patch := func(id string, body map[string]any, tok reqOpt) *httpResult {
				w := e.write(http.MethodPatch, "/api/v1/sessions/"+id, body, tok)
				return resultOf(w)
			}
			done := func(why string) map[string]any { return map[string]any{"state": "done", "why": why} }
			stateOf := func(id string) string { return e.rawCell("SELECT state FROM session WHERE id = " + sqlLit(id)) }

			e.assertRefusedUnchanged(t, "다른 계정 회원의 닫기", http.StatusForbidden, "session_not_yours", func() *httpResult {
				r := patch(sess, done("남이 닫는다"), kim)
				if !strings.Contains(r.body, "fd close --session") {
					t.Errorf("403 안내가 사람의 닫기 표면을 안 가리킨다: %s", r.body)
				}
				return r
			})
			e.assertRefusedUnchanged(t, "같은 계정 다른 기기의 닫기(사유 없음)", http.StatusBadRequest, "", func() *httpResult {
				return patch(sess, done(""), sameAccount)
			})
			e.assertRefusedUnchanged(t, "같은 계정 다른 기기의 멈춤(닫기 밖)", http.StatusForbidden, "session_not_yours", func() *httpResult {
				return patch(sess, map[string]any{"state": "paused"}, sameAccount)
			})
			if r := patch(sess, done("은퇴한 기기의 낡은 카드"), sameAccount); r.status != http.StatusOK || stateOf(sess) != "done" {
				t.Fatalf("같은 계정 다른 기기의 사유 있는 닫기가 %d %s · 상태 %s 다", r.status, r.body, stateOf(sess))
			}
			if r := patch(sess2, done("관리자가 정리한다"), admin2); r.status != http.StatusOK || stateOf(sess2) != "done" {
				t.Fatalf("관리자의 사유 있는 닫기가 %d %s · 상태 %s 다", r.status, r.body, stateOf(sess2))
			}
		})
	}
}

// TestClosingACardThatHoldsAClaimIsRefusedOnTheServer 는 고침 2 의 막음 2 다: 선점을 든 카드는 서버가 닫지 않는다(409
// session_holds_claims, 원장 변화 0). 선점 검사가 CLI 에만 있던 판에서는 같은 계정의 다른 기기 · 관리자의 사유 있는 닫기가 선점 중인
// 카드를 done 으로 내려 보드에서 점유자가 사라졌다. 그 카드를 연 기기의 닫기도 같다(어느 길로도 안 닫힌다). 선점을 푼 뒤에는 닫힌다.
func TestClosingACardThatHoldsAClaimIsRefusedOnTheServer(t *testing.T) {
	for _, eng := range nulEngines {
		t.Run(string(eng), func(t *testing.T) {
			e := newEnvOn(t, eng, func(o *Options) { o.Token = sharedToken })
			owner := e.bootstrapOn("admin").AccountID
			old := bearer(e.device("m-retired", owner))
			sameAccount := bearer(e.device("m-new", owner))
			sess := e.openSessionWith("cc-holding", nil, old)
			e.okBody(t, e.write(http.MethodPost, "/api/v1/items", map[string]any{
				"project": testProject, "session_id": sess, "id": "held-1", "title": "t", "body": "b"}, old), "항목")
			e.okBody(t, e.write(http.MethodPost, "/api/v1/items/held-1/claim",
				map[string]any{"project": testProject, "session_id": sess}, old), "선점")
			done := map[string]any{"state": "done", "why": "은퇴한 기기의 카드"}
			// 거절은 세션 · 선점을 안 바꾼다(실패 이벤트 session.state.fail 은 남는다 - 인가 거절이 아니라 상태 충돌이다).
			for what, tok := range map[string]reqOpt{"같은 계정 다른 기기": sameAccount, "그 카드의 기기": old} {
				before := e.rawCell("SELECT count(*) FROM event WHERE kind = 'session.state'")
				r := resultOf(e.write(http.MethodPatch, "/api/v1/sessions/"+sess, done, tok))
				if r.status != http.StatusConflict || r.code != "session_holds_claims" || !strings.Contains(r.body, "held-1") {
					t.Errorf("%s의 선점 든 카드 닫기: %d %s - 409 session_holds_claims 로 든 선점을 짚어야 한다(%s)", what, r.status, r.code, clip(r.body, 300))
				}
				if st := e.rawCell("SELECT state FROM session WHERE id = " + sqlLit(sess)); st != "active" {
					t.Errorf("%s: 거절했는데 카드 상태가 %s 다", what, st)
				}
				if n := e.rawCell("SELECT count(*) FROM claim WHERE released_at IS NULL AND session_id = " + sqlLit(sess)); n != "1" {
					t.Errorf("%s: 거절했는데 살아 있는 선점이 %s건이다", what, n)
				}
				if after := e.rawCell("SELECT count(*) FROM event WHERE kind = 'session.state'"); after != before {
					t.Errorf("%s: 거절했는데 닫기 이벤트(session.state)가 %s → %s 다", what, before, after)
				}
			}
			e.okBody(t, e.write(http.MethodPost, "/api/v1/items/held-1/claim/release",
				map[string]any{"project": testProject, "reason": "은퇴한 기기의 선점을 푼다"}, sameAccount), "회수")
			if w := e.write(http.MethodPatch, "/api/v1/sessions/"+sess, done, sameAccount); w.Code != http.StatusOK {
				t.Fatalf("선점을 푼 뒤의 닫기가 %d %s 다", w.Code, clip(w.Body.String(), 300))
			}
			if st := e.rawCell("SELECT state FROM session WHERE id = " + sqlLit(sess)); st != "done" {
				t.Fatalf("선점을 푼 뒤 닫았는데 상태가 %s 다", st)
			}
		})
	}
}

// TestReclaimSurfacesNeedOwnerAdminOrTheSameAccount 는 중요 4 다: 회수 표면 다섯(REST 선점 회수 · 줄 행 회수, 화면의 회수 · 줄 행
// 회수 · 폐기)은 소유자 · 관리자, 또는 대상 세션과 같은 계정만 한다. 다른 계정 회원은 403 이고 원장이 그대로다(실패 이벤트도 없다).
// REST 표면은 기기 토큰으로, 화면 표면은 그 사람의 화면 세션으로 낸다(화면 쓰기는 브라우저 주체만 - auth.JudgeScreenWriter).
func TestReclaimSurfacesNeedOwnerAdminOrTheSameAccount(t *testing.T) {
	for _, eng := range nulEngines {
		t.Run(string(eng), func(t *testing.T) {
			e := newEnvOn(t, eng, func(o *Options) { o.Token = sharedToken })
			e.withScreen()
			owner := e.bootstrapOn("admin").AccountID
			od := bearer(e.device("m-owner", owner))
			e.member("kim")
			e.member("lee")
			kim2 := bearer(e.device("m-kim-2", "kim"))
			lee := bearer(e.device("m-lee", "lee"))
			// 사람마다의 두 자격증명 - REST 는 기기 토큰, 화면은 화면 세션이다.
			restAs := map[string]reqOpt{"owner": od, "kim": kim2, "lee": lee}
			webAs := map[string]reqOpt{"owner": e.webSession(owner), "kim": e.webSession("kim"), "lee": e.webSession("lee")}
			// 등록 단계 전이라 세션은 소유자 기기만 연다 - 회원 kim 의 세션은 그 행의 계정을 kim 으로 두어 흉내 낸다(등록 단계 뒤의 모양).
			kimSess := func(cc string) string {
				id := e.openSessionWith(cc, nil, od)
				e.rawExec("UPDATE session SET account_id = 'kim' WHERE id = " + sqlLit(id))
				return id
			}
			claim := func(sess, item string) {
				e.okBody(t, e.write(http.MethodPost, "/api/v1/items", map[string]any{
					"project": testProject, "session_id": sess, "id": item, "title": "t", "body": "b"}, od), "항목")
				e.okBody(t, e.write(http.MethodPost, "/api/v1/items/"+item+"/claim",
					map[string]any{"project": testProject, "session_id": sess}, od), "선점")
			}
			s1, s2, s3 := kimSess("cc-k1"), kimSess("cc-k2"), kimSess("cc-k3")
			claim(s1, "rc-1")
			claim(s2, "drop-1")
			claim(s3, "rc-2")
			row := itoa(intOf(t, e.okBody(t, e.write(http.MethodPost, "/api/v1/landing", map[string]any{
				"project": testProject, "session_id": s1, "mode": LandModeAcquire}, od), "land acquire"), "row_id"))
			reason := "회수 판정을 재는 시험 사유다"
			rest := func(path string) func(string) *httpResult {
				return func(who string) *httpResult {
					w := e.write(http.MethodPost, path, map[string]any{"project": testProject, "reason": reason}, restAs[who])
					return resultOf(w)
				}
			}
			screen := func(path, item string) func(string) *httpResult {
				return func(who string) *httpResult {
					w := e.screenForm(path, url.Values{"project": {testProject}, "item": {item}, "reason": {reason}}, webAs[who])
					return resultOf(w)
				}
			}
			surfaces := []struct {
				what string
				code string
				send func(string) *httpResult
				ok   int
			}{
				{"REST 선점 회수", "reclaim_forbidden", rest("/api/v1/items/rc-2/claim/release"), http.StatusOK},
				{"REST 줄 행 회수", "reclaim_forbidden", rest("/api/v1/landing/rows/" + row + "/release"), http.StatusOK},
				{"화면 선점 회수", "", screen("/actions/reclaim", "rc-1"), http.StatusSeeOther},
				{"화면 폐기", "", screen("/actions/drop", "drop-1"), http.StatusSeeOther},
			}
			for _, c := range surfaces {
				e.assertRefusedUnchanged(t, "다른 계정 회원의 "+c.what, http.StatusForbidden, c.code, func() *httpResult { return c.send("lee") })
			}
			// 화면 줄 행 회수도 같은 판정이다(REST 와 같은 행이라 회수 전에 잰다).
			e.assertRefusedUnchanged(t, "다른 계정 회원의 화면 줄 행 회수", http.StatusForbidden, "", func() *httpResult {
				return screen("/actions/lane-release", row)("lee")
			})
			// 같은 계정(kim 의 다른 기기 · kim 의 화면 세션) · 관리자(소유자)는 지난다.
			who := []string{"owner", "kim", "kim", "kim"}
			for i, c := range surfaces {
				if r := c.send(who[i]); r.status != c.ok {
					t.Errorf("%s: %d %s - %d 여야 한다", c.what, r.status, clip(r.body, 300), c.ok)
				}
			}
		})
	}
}

// TestReplayReauthorizesAStoredSuccess 는 중요 5 다: 앞선 판(소유권 판정 전)이 영속 멱등 표에 남긴 성공 응답 - 같은 계정의 다른 기기가
// 남의 세션에 쓴 판단 - 을 올린 뒤 같은 키로 다시 보내면, 재생하기 전에 지금 인가를 다시 재서 403 이고 원장이 그대로다. 세션을 연
// 기기의 저장된 성공은 그대로 재생된다(재생 자체를 막은 것이 아니다).
func TestReplayReauthorizesAStoredSuccess(t *testing.T) {
	for _, eng := range nulEngines {
		t.Run(string(eng), func(t *testing.T) {
			e := newEnvOn(t, eng, func(o *Options) { o.Token = sharedToken })
			owner := e.bootstrapOn("admin").AccountID
			victim := bearer(e.device("m-v", owner))
			other := bearer(e.device("m-o", owner))
			sess := e.openSessionWith("cc-v", nil, victim)
			const path = "/api/v1/judgments"
			note := map[string]any{"project": testProject, "session_id": sess, "kind": "decision", "title": "옛 판의 판단", "body": "b"}
			raw, err := json.Marshal(note)
			if err != nil {
				t.Fatal(err)
			}
			stored := func(machine, key string) {
				p := auth.Principal{Kind: auth.KindDevice, AccountID: owner, MachineID: machine}
				if err := e.st.PutIdemRecord(context.Background(), store.IdemRecord{
					Key: ScopeIdempotencyKey(p, key), Fingerprint: Fingerprint(http.MethodPost, path, raw),
					Status: http.StatusCreated, ContentType: contentTypeJSON, Body: []byte(`{"judgment":{"id":"j-old"}}`),
					At: time.Now(),
				}, 24*time.Hour, 0); err != nil {
					t.Fatal(err)
				}
			}
			stored("m-o", "old:1")
			stored("m-v", "old:2")
			e.restart() // 메모리 표가 빈 새 판 - 남은 것은 영속 표뿐이다
			e.assertRefusedUnchanged(t, "남의 세션 판단의 저장된 성공", http.StatusForbidden, "session_not_yours", func() *httpResult {
				w := e.do(http.MethodPost, path, note, other, withKey("old:1"))
				if w.Header().Get("Idempotency-Replayed") != "" {
					t.Errorf("지금이면 403 인 쓰기의 옛 성공이 재생됐다")
				}
				return resultOf(w)
			})
			w := e.do(http.MethodPost, path, note, victim, withKey("old:2"))
			if w.Code != http.StatusCreated || w.Header().Get("Idempotency-Replayed") != "true" {
				t.Fatalf("세션을 연 기기의 저장된 성공이 %d replayed=%q 다 - 재생돼야 한다", w.Code, w.Header().Get("Idempotency-Replayed"))
			}
		})
	}
}

// TestReplaySessionWrite 는 재생 전에 다시 잴 쓰기를 요청에서 고르는 순수 함수다.
func TestReplaySessionWrite(t *testing.T) {
	cases := []struct {
		method, path, body string
		ok                 bool
		id, state, why     string
	}{
		{http.MethodPatch, "/api/v1/sessions/s1", `{"state":"done","why":"w"}`, true, "s1", "done", "w"},
		{http.MethodPost, "/api/v1/sessions/s1/signals", `{"kind":"prompt"}`, true, "s1", "", ""},
		{http.MethodPost, "/api/v1/judgments", `{"session_id":"s2","title":"t"}`, true, "s2", "", ""},
		{http.MethodPost, "/api/v1/items", `{"title":"t"}`, false, "", "", ""},
		{http.MethodPost, "/api/v1/sessions", `{"cc_session_id":"c"}`, false, "", "", ""},
		{http.MethodPost, "/api/v1/judgments", `not json`, false, "", "", ""},
	}
	for _, c := range cases {
		w, ok := ReplaySessionWrite(c.method, c.path, []byte(c.body))
		if ok != c.ok || w.SessionID != c.id || string(w.State) != c.state || w.Why != c.why {
			t.Errorf("%s %s %s: %+v %v", c.method, c.path, c.body, w, ok)
		}
	}
}
