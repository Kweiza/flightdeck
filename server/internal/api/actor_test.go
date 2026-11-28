package api

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"

	"github.com/kweiza/flightdeck/internal/auth"
)

// 행위자는 토큰에서 - 쓰기의 「누가」는 인증 관문이 ctx 에 실은 주체 하나에서 오고, 요청 본문 · 쿼리의 자칭 이름(actor ·
// machine_id · hostname · machine)은 자기 신고로만 남아 주체를 덮지 못한다. 전환 단계(FD_TOKEN)의 지금 배포는 그대로 쓰인다.

// cellOrNull 은 칸 하나를 읽는다. NULL 은 "<null>" 이다.
func (e *env) cellOrNull(q string) string {
	e.t.Helper()
	return e.rawCell("SELECT coalesce((" + q + "), '<null>')")
}

// TestWritesTakeTheActorFromTheDeviceToken 은 기기 토큰으로 온 쓰기 다섯(세션 열기 · 항목 · 판단 · 개정 · 선점 회수)이 행위자 칸을
// 그 토큰의 계정 · 기기로 채우고, 본문이 적은 다른 기기 · 이름이 그것을 못 덮는지 잰다.
func TestWritesTakeTheActorFromTheDeviceToken(t *testing.T) {
	for _, eng := range nulEngines {
		t.Run(string(eng), func(t *testing.T) {
			e := newEnvOn(t, eng, func(o *Options) { o.Token = sharedToken })
			e.bootstrapOn("admin")
			e.member("kim")
			kim := bearer(e.device("m-kim", "kim"))

			// ① 세션 열기: 본문의 machine_id · hostname 은 자칭이다. 기기는 토큰의 것, 이름은 기기 행의 것이다.
			w := e.write(http.MethodPost, "/api/v1/sessions", map[string]any{
				"project": testProject, "project_path": e.repo, "machine_id": "m-forged", "hostname": "forged-host",
				"worktree": e.repo, "cc_session_id": "cc-kim",
			}, kim)
			if w.Code != http.StatusCreated {
				t.Fatalf("세션 열기 %d %s", w.Code, w.Body.String())
			}
			sess := decodeBody(t, w)["session"].(map[string]any)["ID"].(string)
			if got := e.cellOrNull("SELECT machine_id FROM session WHERE id = '" + sess + "'"); got != "m-kim" {
				t.Errorf("세션의 기기가 %q 다 - 본문의 m-forged 가 아니라 토큰의 m-kim 이어야 한다", got)
			}
			if got := e.cellOrNull("SELECT account_id FROM session WHERE id = '" + sess + "'"); got != "kim" {
				t.Errorf("session.account_id 가 %q 다 - 토큰의 계정 kim 이어야 한다", got)
			}
			if n := e.rawCell("SELECT count(*) FROM machine WHERE id = 'm-forged'"); n != "0" {
				t.Errorf("본문이 적은 기기 m-forged 의 행이 생겼다(%s행)", n)
			}
			if got := e.cellOrNull("SELECT hostname FROM machine WHERE id = 'm-kim'"); got != "m-kim" {
				t.Errorf("기기 행의 이름이 %q 로 바뀌었다 - 이름은 기기 행이 정본이다", got)
			}
			var opened map[string]any
			if err := json.Unmarshal([]byte(e.rawCell(
				"SELECT payload FROM event WHERE kind = 'session.open' ORDER BY id DESC LIMIT 1")), &opened); err != nil {
				t.Fatal(err)
			}
			if opened["machine"] != "m-kim" || opened["claimed_machine"] != "m-forged" {
				t.Errorf("session.open payload %v - machine 은 토큰의 기기, 자칭은 claimed_machine 이어야 한다", opened)
			}

			// ② 세션 찾기: 쿼리의 machine 도 자칭이다 - 남의 기기 이름을 적어도 토큰의 기기로 찾는다.
			if w := e.do(http.MethodGet, "/api/v1/sessions?machine=m-forged&worktree="+e.repo+"&cc=cc-kim", nil, kim); w.Code != http.StatusOK {
				t.Errorf("자칭 machine 쿼리로 자기 세션을 못 찾았다 %d %s", w.Code, w.Body.String())
			}

			// ③ 항목 · ④ 판단 · ⑤ 개정.
			e.okBody(t, e.write(http.MethodPost, "/api/v1/items", map[string]any{
				"project": testProject, "session_id": sess, "id": "act-1", "title": "t", "body": "b",
			}, kim), "항목")
			if got := e.cellOrNull("SELECT created_by FROM item WHERE id = 'act-1'"); got != "kim" {
				t.Errorf("item.created_by 가 %q 다", got)
			}
			if got := e.cellOrNull("SELECT created_session FROM item WHERE id = 'act-1'"); got != sess {
				t.Errorf("item.created_session 이 %q 다 - 만든 세션 %q 여야 한다", got, sess)
			}
			if w := e.write(http.MethodPost, "/api/v1/judgments", map[string]any{
				"project": testProject, "session_id": sess, "kind": "decision", "title": "act", "body": "행위자 칸",
				"item_id": "act-1",
			}, kim); w.Code != http.StatusCreated && w.Code != http.StatusOK {
				t.Fatalf("판단 %d %s", w.Code, w.Body.String())
			}
			if got := e.cellOrNull("SELECT author || ' ' || via FROM judgment WHERE title = 'act'"); got != "kim session" {
				t.Errorf("judgment.author · via 가 %q 다 - kim session 이어야 한다", got)
			}
			e.okBody(t, e.write(http.MethodPost, "/api/v1/items/act-1/amend", map[string]any{
				"project": testProject, "session_id": sess, "title": "고친 제목", "reason": "오타",
			}, kim), "개정")
			if got := e.cellOrNull("SELECT author FROM item_revision WHERE item_id = 'act-1'"); got != "kim" {
				t.Errorf("item_revision.author 가 %q 다", got)
			}

			// ⑥ 선점 회수: 본문 actor 가 남의 계정 꼴이어도 행위자는 주체다. 판단 본문 · 이벤트 모두.
			e.okBody(t, e.write(http.MethodPost, "/api/v1/items/act-1/claim",
				map[string]any{"project": testProject, "session_id": sess}, kim), "선점")
			e.okBody(t, e.write(http.MethodPost, "/api/v1/items/act-1/claim/release", map[string]any{
				"project": testProject, "actor": "account:admin", "reason": "시험 회수",
			}, kim), "회수")
			body := e.rawCell("SELECT body FROM judgment WHERE title = '선점 회수: act-1'")
			for _, want := range []string{"행위자: account:kim machine:m-kim.", "자기 신고: account:admin"} {
				if !strings.Contains(body, want) {
					t.Errorf("회수 판단 본문에 %q 가 없다:\n%s", want, body)
				}
			}
			if got := e.cellOrNull("SELECT author || ' ' || via FROM judgment WHERE title = '선점 회수: act-1'"); got != "kim cli" {
				t.Errorf("회수 판단의 author · via 가 %q 다 - kim cli 여야 한다", got)
			}
			var ev map[string]any
			if err := json.Unmarshal([]byte(e.rawCell(
				"SELECT payload FROM event WHERE kind = 'claim.reclaim' ORDER BY id DESC LIMIT 1")), &ev); err != nil {
				t.Fatal(err)
			}
			if ev["actor"] != "account:kim machine:m-kim" || ev["claimed_actor"] != "account:admin" {
				t.Errorf("claim.reclaim payload %v - actor 는 주체, 본문은 claimed_actor 여야 한다", ev)
			}
		})
	}
}

// TestTransitionSharedTokenWritesKeepTheirShape 는 기존 배포 비파괴다: 기본 단계(transition)에서 FD_TOKEN 으로 붙은 쓰기는
// 지금처럼 본문의 기기 · 이름으로 세션을 열고(그 배포에서는 그것이 기기를 아는 유일한 길이다), 계정이 없는 주체라 계정 칸은
// 비고, 판단의 via 는 지금 규칙(세션 · [fdboard] · cli) 그대로다.
func TestTransitionSharedTokenWritesKeepTheirShape(t *testing.T) {
	e := newEnv(t, func(o *Options) { o.Token = sharedToken })
	shared := bearer(sharedToken)
	w := e.write(http.MethodPost, "/api/v1/sessions", map[string]any{
		"project": testProject, "project_path": e.repo, "machine_id": "m1", "hostname": "host1",
		"worktree": e.repo, "cc_session_id": "cc-shared",
	}, shared)
	if w.Code != http.StatusCreated {
		t.Fatalf("공용 토큰의 세션 열기 %d %s", w.Code, w.Body.String())
	}
	sess := decodeBody(t, w)["session"].(map[string]any)["ID"].(string)
	if got := e.cellOrNull("SELECT machine_id || ' ' || coalesce(account_id, '<null>') FROM session WHERE id = '" + sess + "'"); got != "m1 <null>" {
		t.Errorf("공용 토큰 세션의 기기 · 계정이 %q 다 - 본문 기기 m1 · 계정 NULL 이어야 한다", got)
	}
	if got := e.cellOrNull("SELECT hostname FROM machine WHERE id = 'm1'"); got != "host1" {
		t.Errorf("공용 토큰의 기기 행 이름이 %q 다", got)
	}
	if w := e.do(http.MethodGet, "/api/v1/sessions?machine=m1&worktree="+e.repo+"&cc=cc-shared", nil, shared); w.Code != http.StatusOK {
		t.Errorf("공용 토큰이 machine 쿼리로 세션을 못 찾았다 %d %s", w.Code, w.Body.String())
	}
	e.okBody(t, e.write(http.MethodPost, "/api/v1/items", map[string]any{
		"project": testProject, "session_id": sess, "id": "sh-1", "title": "t", "body": "b",
	}, shared), "항목")
	if got := e.cellOrNull("SELECT created_by FROM item WHERE id = 'sh-1'"); got != "<null>" {
		t.Errorf("공용 토큰 항목의 created_by 가 %q 다 - 계정이 없는 주체라 NULL 이어야 한다", got)
	}
	for _, c := range []struct{ title, session, via string }{
		{"with-session", sess, "session"},
		{"[fdboard] 소유자 선택: A", "", "web"},
		{"plain", "", "cli"},
	} {
		req := map[string]any{"project": testProject, "kind": "decision", "title": c.title, "body": "b", "item_id": "sh-1"}
		if c.session != "" {
			req["session_id"] = c.session
		}
		if w := e.write(http.MethodPost, "/api/v1/judgments", req, shared); w.Code != http.StatusCreated && w.Code != http.StatusOK {
			t.Fatalf("판단(%s) %d %s", c.title, w.Code, w.Body.String())
		}
		if got := e.cellOrNull("SELECT coalesce(author, '<null>') || ' ' || via FROM judgment WHERE title = '" + c.title + "'"); got != "<null> "+c.via {
			t.Errorf("판단 %q 의 author · via 가 %q 다 - NULL %s 여야 한다", c.title, got, c.via)
		}
	}
}

// TestEveryWriteRouteSitsBehindTheGate 는 경로 감사다: mux 에 등록된 쓰기 경로(GET · HEAD 밖) 전부가 주체 없이는 401 이다 - 곧
// 핸들러에 닿는 쓰기는 모두 게이트가 실은 주체를 ctx 에 들고 온다. 면제는 세션 이전 경로(JudgePreSessionPath) 둘뿐이다.
// 개수를 따로 찍는다(경로가 늘면 이 수가 는다 - 줄면 등록 훑기가 무너진 것이다).
func TestEveryWriteRouteSitsBehindTheGate(t *testing.T) {
	e := newEnv(t, func(o *Options) { o.Token = sharedToken; o.AuthMode = auth.ModeAccounts })
	writes, exempt := 0, 0
	for route, site := range registeredRoutes(t) {
		method, _, _ := strings.Cut(route, " ")
		path := site.path // 키는 /api/v1 을 벗긴 것이다 - 게이트 판정도 요청도 등록된 그대로의 경로로 한다
		if method == http.MethodGet || method == http.MethodHead {
			continue
		}
		writes++
		if JudgePreSessionPath(path) {
			exempt++
			continue
		}
		concrete := strings.NewReplacer("{id}", "x", "{name}", "x", "{key}", "x").Replace(path)
		if strings.ContainsAny(concrete, "{}") {
			t.Fatalf("%s 의 경로 자리를 못 채웠다 - 감사 시험의 치환표에 그 이름을 더해라", route)
		}
		if w := e.write(method, concrete, map[string]any{}); w.Code != http.StatusUnauthorized {
			t.Errorf("%s 가 주체 없이 %d 다 - 게이트 뒤가 아니다", route, w.Code)
		}
	}
	t.Logf("쓰기 경로 %d개: 게이트 뒤 %d · 세션 이전 면제 %d", writes, writes-exempt, exempt)
	if writes < 25 || exempt != 2 {
		t.Fatalf("쓰기 경로 %d개 · 면제 %d개 - 등록 훑기가 무너졌거나 면제가 늘었다", writes, exempt)
	}
}
