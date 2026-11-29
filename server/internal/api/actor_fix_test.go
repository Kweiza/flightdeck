package api

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"
)

// 행위자 칸이 생긴 뒤 막힌 길과 덜 남은 기록의 회귀 시험 - 원장에 없는 세션의 항목 등록, 항목이 옮겨 간 빈 프로젝트 지우기,
// 제목이 출처를 고르는 길, 화면 쓰기의 주체 기록, 기기 토큰의 수신함 읽기.

// TestAddItemWithAnUnknownSessionLinksNoSessionOnBothEngines 는 전환 단계의 옛 클라이언트 길이다: 아직 원장에 없는 세션 id 로
// 항목을 등록해도(워크스페이스 관문이 그 갈래를 일부러 통과시킨다) 등록이 서고, 출처 칸 created_session 은 NULL 이다. 원장에 있는
// 세션이면 그 세션을 잇는다.
func TestAddItemWithAnUnknownSessionLinksNoSessionOnBothEngines(t *testing.T) {
	for _, eng := range nulEngines {
		t.Run(string(eng), func(t *testing.T) {
			e := newEnvOn(t, eng, nil)
			sess := e.openSession("cc-known")
			e.okBody(t, e.write(http.MethodPost, "/api/v1/items", map[string]any{
				"project": testProject, "session_id": "01GHOSTSESSIONNOTINLEDGER0", "id": "ghost-1", "title": "t", "body": "b",
			}), "원장에 없는 세션의 항목")
			if got := e.cellOrNull("SELECT created_session FROM item WHERE id = 'ghost-1'"); got != "<null>" {
				t.Errorf("원장에 없는 세션의 항목 created_session 이 %q 다 - NULL 이어야 한다", got)
			}
			// 행이 정확히 하나이고 그 칸이 NULL 이다 - 항목을 아예 안 저장하고 성공을 돌려주는 구현을 가른다.
			if n := e.rawCell("SELECT count(*) FROM item WHERE id = 'ghost-1' AND created_session IS NULL"); n != "1" {
				t.Errorf("원장에 없는 세션의 항목이 created_session NULL 인 행 %s개다 - 정확히 1개여야 한다", n)
			}
			e.okBody(t, e.write(http.MethodPost, "/api/v1/items", map[string]any{
				"project": testProject, "session_id": sess, "id": "known-1", "title": "t", "body": "b",
			}), "원장에 있는 세션의 항목")
			if got := e.cellOrNull("SELECT created_session FROM item WHERE id = 'known-1'"); got != sess {
				t.Errorf("원장에 있는 세션의 항목 created_session 이 %q 다 - %q 여야 한다", got, sess)
			}
		})
	}
}

// TestRemoveProjectWhoseItemMovedAwayOnBothEngines 는 빈 껍데기 → 옮기기 → 지우기다: 세션이 만든 항목을 다른 프로젝트로 옮겨
// 그 프로젝트가 비면 지울 수 있어야 하고, 옮겨 간 항목의 출처 칸(created_session)은 지워진 세션을 가리키지 않게 비고 항목 자체는
// 그대로다. 「어느 세션이 만들었나」는 event(item.add) 에 남는다.
func TestRemoveProjectWhoseItemMovedAwayOnBothEngines(t *testing.T) {
	for _, eng := range nulEngines {
		t.Run(string(eng), func(t *testing.T) {
			e := newEnvOn(t, eng, nil)
			e.openSession("cc-dest")
			husk := e.openIn(t, "husk", "cc-husk")
			e.okBody(t, e.write(http.MethodPost, "/api/v1/items", map[string]any{
				"project": "husk", "session_id": husk, "id": "mv-away", "title": "t", "body": "b",
			}), "껍데기의 항목")
			e.okBody(t, e.write(http.MethodPost, "/api/v1/items/mv-away/move", map[string]any{
				"project": "husk", "session_id": husk, "to": testProject,
			}), "옮기기")
			if got := e.cellOrNull("SELECT created_session FROM item WHERE id = 'mv-away'"); got != husk {
				t.Fatalf("전제가 깨졌다 - 옮긴 항목의 created_session 이 %q 다(%q 여야 한다)", got, husk)
			}
			gone := e.okBody(t, e.write(http.MethodPost, "/api/v1/projects/husk/remove", map[string]any{
				"reason": "옮기고 남은 빈 프로젝트", "confirm": true,
			}), "빈 껍데기 지우기")
			if gone["removed"] != true {
				t.Fatalf("빈 껍데기를 안 지웠다: %v", gone)
			}
			if n := e.rawCell("SELECT count(*) FROM session WHERE project = 'husk'"); n != "0" {
				t.Errorf("지운 프로젝트의 세션이 %s행 남았다", n)
			}
			if got := e.cellOrNull("SELECT project || ' ' || coalesce(created_session, '<null>') FROM item WHERE id = 'mv-away'"); got != testProject+" <null>" {
				t.Errorf("옮겨 간 항목이 %q 다 - %s 에 그대로 있고 출처 칸만 비어야 한다", got, testProject)
			}
		})
	}
}

// TestAccountWritesDoNotPickTheSurfaceFromTheTitle 는 출처(judgment.via)를 서버가 주체에서 정하는지 잰다: 기기 토큰으로 세션 없이
// 쓴 판단은 제목이 [fdboard] 로 시작해도 cli 다(제목은 요청 본문이다). 계정이 없는 공용 토큰의 같은 판단은 옛 행 규칙대로 web 이다
// (TestTransitionSharedTokenWritesKeepTheirShape).
func TestAccountWritesDoNotPickTheSurfaceFromTheTitle(t *testing.T) {
	e := newEnv(t, func(o *Options) { o.Token = sharedToken })
	owner := e.bootstrapOn("admin").AccountID // 등록 단계 전에는 소유자 계정의 기기만 세션을 연다
	kim := bearer(e.device("m-kim", owner))
	sess := e.openSessionWith("cc-kim", nil, kim)
	e.okBody(t, e.write(http.MethodPost, "/api/v1/items", map[string]any{
		"project": testProject, "session_id": sess, "id": "via-1", "title": "t", "body": "b",
	}, kim), "항목")
	if w := e.write(http.MethodPost, "/api/v1/judgments", map[string]any{
		"project": testProject, "kind": "decision", "title": "[fdboard] 소유자 선택: A", "body": "b", "item_id": "via-1",
	}, kim); w.Code != http.StatusCreated && w.Code != http.StatusOK {
		t.Fatalf("판단 %d %s", w.Code, w.Body.String())
	}
	if got := e.cellOrNull("SELECT author || ' ' || via FROM judgment WHERE title = '[fdboard] 소유자 선택: A'"); got != owner+" cli" {
		t.Errorf("기기 토큰의 [fdboard] 판단 author · via 가 %q 다 - 소유자 cli 여야 한다(제목은 출처가 아니다)", got)
	}
}

// screenForm 은 화면 폼 하나를 조립 서버에 낸다(출처 머리 · 폼 본문 · 멱등 키).
func (e *env) screenForm(path string, form url.Values, opts ...reqOpt) *httptest.ResponseRecorder {
	e.t.Helper()
	return e.write(http.MethodPost, path, form.Encode(), append([]reqOpt{
		withHeader("Content-Type", "application/x-www-form-urlencoded"), screenOrigin()}, opts...)...)
}

// eventPayload 는 kind 의 가장 최근 이벤트 payload 다.
func (e *env) eventPayload(kind string) map[string]any {
	e.t.Helper()
	var m map[string]any
	if err := json.Unmarshal([]byte(e.rawCell("SELECT payload FROM event WHERE kind = '"+kind+"' ORDER BY id DESC LIMIT 1")), &m); err != nil {
		e.t.Fatalf("%s payload: %v", kind, err)
	}
	return m
}

// TestScreenWritesRecordThePrincipalOnBothEngines 는 화면 쓰기가 게이트를 지난 주체를 원장에 남기는지 잰다(조립 서버 - 화면이
// api 의 폴백으로 같은 사슬을 탄다): 항목 폐기의 판단(작성자 · 출처 web · 본문의 행위자 문장)과 이벤트의 actor, 프로젝트 보관을
// 관리자 둘이 번갈아 했을 때 web.project.view 이벤트가 누가 했는지를 가른다. 화면 쓰기는 브라우저 주체(화면 세션)만 낸다
// (auth.JudgeScreenWriter) - REST 쓰기는 기기 토큰이다.
func TestScreenWritesRecordThePrincipalOnBothEngines(t *testing.T) {
	for _, eng := range nulEngines {
		t.Run(string(eng), func(t *testing.T) {
			e := newEnvOn(t, eng, func(o *Options) { o.Token = sharedToken })
			e.withScreen()
			first := e.bootstrapOn("admin").AccountID
			e.rawExec("INSERT INTO account(id, login, display_name, role, created_at) VALUES (" +
				sqlLit("admin2", "admin2", "admin2", "admin", time.Now().UTC().Format("2006-01-02T15:04:05.000000Z")) + ")")
			a1 := bearer(e.device("m-a1", first))
			w1, w2 := e.webSession(first), e.webSession("admin2")
			sess := e.openSessionWith("cc-screen", nil, a1)
			e.okBody(t, e.write(http.MethodPost, "/api/v1/items", map[string]any{
				"project": testProject, "session_id": sess, "id": "drop-1", "title": "t", "body": "b",
			}, a1), "항목")

			// ① 항목 폐기.
			if w := e.screenForm("/actions/drop", url.Values{"project": {testProject}, "item": {"drop-1"},
				"reason": {"화면에서 폐기하는 시험 사유다"}}, w1); w.Code != http.StatusSeeOther {
				t.Fatalf("폐기 %d %s", w.Code, w.Body.String())
			}
			who := "account:" + first
			if got := e.cellOrNull("SELECT author || ' ' || via FROM judgment WHERE title = '항목 폐기: drop-1'"); got != first+" web" {
				t.Errorf("폐기 판단의 author · via 가 %q 다 - %s web 이어야 한다", got, first)
			}
			body := e.rawCell("SELECT body FROM judgment WHERE title = '항목 폐기: drop-1'")
			if want := "행위자: 대시보드(사람) · " + who + "."; !strings.Contains(body, want) {
				t.Errorf("폐기 판단 본문에 %q 가 없다:\n%s", want, body)
			}
			if ev := e.eventPayload("web.item.drop"); ev["actor"] != who {
				t.Errorf("web.item.drop payload %v - actor 가 주체 %q 여야 한다", ev, who)
			}

			// ② 관리자 둘이 번갈아 보관 · 풀기 - 이벤트가 누구였는지를 가른다.
			for _, c := range []struct {
				axis string
				as   reqOpt
				want string
			}{
				{"archive", w1, who},
				{"unarchive", w2, "account:admin2"},
			} {
				if w := e.screenForm("/actions/project-view", url.Values{"project": {testProject},
					"axis": {c.axis + ":" + testProject}}, c.as); w.Code != http.StatusSeeOther {
					t.Fatalf("%s %d %s", c.axis, w.Code, w.Body.String())
				}
				if ev := e.eventPayload("web.project.view"); ev["axis"] != c.axis || ev["actor"] != c.want {
					t.Errorf("web.project.view payload %v - axis %s · actor %q 여야 한다", ev, c.axis, c.want)
				}
			}

			// ③ 선점 회수 · 줄 행 회수: 화면은 자기 신고 칸이 없다 - 행위자는 주체, 표면은 web, claimed_actor 는 없다.
			e.okBody(t, e.write(http.MethodPost, "/api/v1/items", map[string]any{
				"project": testProject, "session_id": sess, "id": "rc-1", "title": "t", "body": "b",
			}, a1), "항목")
			e.okBody(t, e.write(http.MethodPost, "/api/v1/items/rc-1/claim",
				map[string]any{"project": testProject, "session_id": sess}, a1), "선점")
			row := e.okBody(t, e.write(http.MethodPost, "/api/v1/landing", map[string]any{
				"project": testProject, "session_id": sess, "mode": LandModeAcquire,
			}, a1), "land acquire")
			for _, c := range []struct {
				path, item, title, kind string
			}{
				{"/actions/reclaim", "rc-1", "선점 회수: rc-1", "claim.reclaim"},
				{"/actions/lane-release", itoa(intOf(t, row, "row_id")), "랜딩 줄 행 회수: " + sess, "lane.release"},
			} {
				if w := e.screenForm(c.path, url.Values{"project": {testProject}, "item": {c.item},
					"reason": {"화면에서 회수하는 시험 사유다"}}, w2); w.Code != http.StatusSeeOther {
					t.Fatalf("%s %d %s", c.path, w.Code, w.Body.String())
				}
				who2 := "account:admin2"
				q := "FROM judgment WHERE title = " + sqlLit(c.title)
				if got := e.cellOrNull("SELECT author || ' ' || via " + q); got != "admin2 web" {
					t.Errorf("%s 판단의 author · via 가 %q 다 - admin2 web 이어야 한다", c.path, got)
				}
				if body, want := e.rawCell("SELECT body "+q), "행위자: 대시보드(사람) · "+who2+"."; !strings.Contains(body, want) {
					t.Errorf("%s 판단 본문에 %q 가 없다:\n%s", c.path, want, body)
				}
				if ev := e.eventPayload(c.kind); ev["actor"] != who2 || ev["claimed_actor"] != nil {
					t.Errorf("%s payload %v - actor 는 주체 %q, claimed_actor 는 없어야 한다", c.kind, ev, who2)
				}
			}
		})
	}
}

// TestInboxTakesTheMachineFromTheDeviceToken 은 수신함 읽기의 기기가 토큰에서 오는지 잰다(스펙 4.3.5): 기기 토큰은 machine 쿼리
// 없이 자기 기기의 받는 곳만 읽고, 남의 기기를 적어도 자기 것이다. 기기를 모르는 공용 토큰만 쿼리가 필요하다(없으면 400).
func TestInboxTakesTheMachineFromTheDeviceToken(t *testing.T) {
	e := newEnv(t, func(o *Options) { o.Token = sharedToken })
	// 두 기기 모두 소유자 계정의 것이다 - 등록 단계 전에는 소유자 기기만 세션을 연다. 수신함의 축은 계정이 아니라 기기다.
	owner := e.bootstrapOn("admin").AccountID
	devs := map[string]reqOpt{"m-kim": bearer(e.device("m-kim", owner)), "m-lee": bearer(e.device("m-lee", owner))}
	for m, tok := range devs {
		sess := e.openSessionWith("cc-"+m, nil, tok)
		e.okBody(t, e.write(http.MethodPut, "/api/v1/sessions/"+sess+"/inbox", map[string]any{
			"socket": "/tmp/fd-test/" + m + ".sock", "mode": "default",
		}, tok), "받는 곳 적기("+m+")")
	}
	sockets := func(w *httptest.ResponseRecorder, what string) []string {
		t.Helper()
		body := e.okBody(t, w, what)
		rows, _ := body["inbox"].([]any)
		var out []string
		for _, r := range rows {
			out = append(out, r.(map[string]any)["socket"].(string))
		}
		return out
	}
	for m, tok := range devs {
		want := "/tmp/fd-test/" + m + ".sock"
		for _, q := range []string{"", "&machine=m-kim", "&machine=m-lee"} {
			got := sockets(e.do(http.MethodGet, "/api/v1/inbox?project="+testProject+q, nil, tok), m+" 수신함"+q)
			if len(got) != 1 || got[0] != want {
				t.Errorf("%s 의 기기 토큰으로 읽은 수신함(쿼리 %q)이 %v 다 - 자기 기기의 %s 하나여야 한다", m, q, got, want)
			}
		}
	}
	shared := bearer(sharedToken)
	if w := e.do(http.MethodGet, "/api/v1/inbox?project="+testProject, nil, shared); w.Code != http.StatusBadRequest {
		t.Errorf("공용 토큰의 machine 없는 읽기가 %d 다 - 400 이어야 한다", w.Code)
	}
	if got := sockets(e.do(http.MethodGet, "/api/v1/inbox?project="+testProject+"&machine=m-lee", nil, shared), "공용 토큰 수신함"); len(got) != 1 || got[0] != "/tmp/fd-test/m-lee.sock" {
		t.Errorf("공용 토큰이 machine=m-lee 로 읽은 수신함이 %v 다", got)
	}
}
