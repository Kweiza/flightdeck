package api

import (
	"fmt"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"testing"
)

// 꼬리 전용 표면 — 소비자 좌표계는 **HTTP 응답 본문**과 **/metrics 문서**다.
//
// ★ 이 시험이 막는 것: MCP 응답 꼬리가 알림을 가져오려고 화면 표면(dashboard.json)을 쳐서
// **도구 호출 1회마다** 세션 카드 파생(git worktree list · ChangedPaths · UncommittedPaths · UncommittedDelta)이
// 통째로 한 번 더 도는 것. 지금은 무해하지만 세션·워크트리가 늘면
// 모든 도구 응답 지연에 저장소 전수 훑기가 얹힌다.

var deriveCounterRe = regexp.MustCompile(`(?m)^flightdeck_session_card_derives_total (\d+)$`)

// deriveRuns 는 /metrics 문서에서 파생 횟수를 읽는다. **응답 본문에서 읽는다** —
// 서버 내부 카운터를 들여다보면 "지표에 안 뜬다"는 축을 원리적으로 못 본다.
func (e *env) deriveRuns() uint64 {
	e.t.Helper()
	w := e.do(http.MethodGet, "/metrics", nil)
	if w.Code != http.StatusOK {
		e.t.Fatalf("/metrics 가 %d 다", w.Code)
	}
	m := deriveCounterRe.FindStringSubmatch(w.Body.String())
	if m == nil {
		e.t.Fatalf("/metrics 에 세션 카드 파생 축이 없다 — 그 비용이 어느 화면에도 안 뜬다:\n%s", w.Body.String())
	}
	n, err := strconv.ParseUint(m[1], 10, 64)
	if err != nil {
		e.t.Fatalf("파생 횟수를 못 읽었다(%q): %v", m[1], err)
	}
	return n
}

func TestNoticesSkipsSessionCardDerivation(t *testing.T) {
	e := newEnv(t, nil)
	sess := e.openSession("cc-notices-1")

	// 꼬리에 실릴 알림 하나를 넣는다. 응답이 비어 있으면 "싸다"가 아니라
	// "아무것도 안 한다"가 되고, 그러면 이 시험은 비용 축만 보고 값 축은 안 본다.
	w := e.do(http.MethodPost, "/api/v1/judgments", map[string]any{
		"project": testProject, "session_id": sess,
		"kind": "ask", "title": "물어볼 것", "body": "계약 문안을 누가 확정하나",
	}, withKey("cc-notices-1:1"))
	if w.Code != http.StatusCreated {
		t.Fatalf("전제가 깨졌다 — 판단 등록이 %d 다: %s", w.Code, w.Body.String())
	}

	// ── 대조가 성립했는지 먼저 단정한다 ─────────────────────────────────────
	// 화면 표면을 치면 파생 횟수가 **반드시 올라야** 한다. 이것이 거짓이면
	// (카운터가 안 물려 있거나 지표에 안 뜨면) 아래 "안 올랐다"는 단정은
	// 조용히 성립하면서 아무것도 검사하지 않는다.
	before := e.deriveRuns()
	if d := e.do(http.MethodGet, "/api/v1/dashboard.json?project="+testProject, nil); d.Code != http.StatusOK {
		t.Fatalf("전제가 깨졌다 — dashboard.json 이 %d 다: %s", d.Code, d.Body.String())
	}
	afterDash := e.deriveRuns()
	if afterDash <= before {
		t.Fatalf("전제가 깨졌다 — 화면 표면을 쳤는데 파생 횟수가 안 올랐다(%d→%d). "+
			"계측이 안 물려 있으면 아래 단정은 아무것도 안 본다", before, afterDash)
	}

	// ── 본 단정: 꼬리 표면은 그 파생을 안 돈다 ──────────────────────────────
	n := e.do(http.MethodGet, "/api/v1/notices?project="+testProject+"&limit=20", nil)
	if n.Code != http.StatusOK {
		t.Fatalf("notices 가 %d 다: %s", n.Code, n.Body.String())
	}
	if got := e.deriveRuns(); got != afterDash {
		t.Errorf("꼬리 표면이 세션 카드 파생을 돌렸다(%d→%d) — 도구 호출마다 저장소를 전수 훑는다",
			afterDash, got)
	}

	// 값 축: 넣은 알림이 실제로 나와야 한다.
	body := decodeBody(t, n)
	notes, ok := body["notes"].([]any)
	if !ok {
		t.Fatalf("응답에 notes 절이 없다: %s", n.Body.String())
	}
	if len(notes) != 1 {
		t.Fatalf("알림이 %d건이다 — 1건이어야 한다: %s", len(notes), n.Body.String())
	}
	if !strings.Contains(n.Body.String(), "계약 문안을 누가 확정하나") {
		t.Errorf("알림 본문이 응답에 없다: %s", n.Body.String())
	}
}

// 파생 축이 /metrics 문서에 **세 줄 전부** 뜬다(횟수·카드 수·시간).
// 횟수만 있으면 "자주 도는가"는 답하되 "얼마나 비싼가"는 답하지 못한다.
func TestMetricsExposesDerivationCost(t *testing.T) {
	e := newEnv(t, nil)
	e.openSession("cc-notices-2")
	if d := e.do(http.MethodGet, "/api/v1/dashboard.json?project="+testProject, nil); d.Code != http.StatusOK {
		t.Fatalf("전제가 깨졌다 — dashboard.json 이 %d 다", d.Code)
	}

	out := e.do(http.MethodGet, "/metrics", nil).Body.String()
	for _, want := range []string{
		"flightdeck_session_card_derives_total",
		"flightdeck_session_cards_total",
		"flightdeck_session_card_derive_seconds_total",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("지표 문서에 %q 가 없다:\n%s", want, out)
		}
	}
	// 라우트 라벨이 갈려야 꼬리 트래픽과 화면 트래픽을 구분할 수 있다.
	if e.do(http.MethodGet, "/api/v1/notices?project="+testProject, nil).Code != http.StatusOK {
		t.Fatal("notices 호출이 실패했다")
	}
	out = e.do(http.MethodGet, "/metrics", nil).Body.String()
	want := fmt.Sprintf("flightdeck_requests_total{route=%q,status=\"200\"}", "GET /api/v1/notices")
	if !strings.Contains(out, want) {
		t.Errorf("지표 문서에 꼬리 표면의 라우트 라벨이 없다 — 화면 트래픽과 한 덩어리로 남는다:\n%s", out)
	}
}

// notices 의 asks 칸은 대화를 밝힌 부름(session · session_cc)에만 실린다. 안 밝히면 칸이 없고(옛 fd · MCP 의 바이트), 두 값은 원값
// 그대로라 두 번 · 빈 값 · 앞뒤 공백 · session 없는 session_cc · 해석 못 한 질의는 400 bad_query 다. 기기 토큰이 아닌 주체(여기는 무인증)는
// 대화의 기계를 몰라 거절 표지 no_device 와 빈 목록이다. /healthz 는 능력 표지 asks 를 늘 참으로 낸다.
func TestNoticesCarryAsksOnlyForAProvenConversation(t *testing.T) {
	e := newEnv(t, nil)
	sess := e.openSession("cc-asks-1")
	base := "/api/v1/notices?project=" + testProject + "&limit=20"

	plain := e.do(http.MethodGet, base+"&session="+sess, nil)
	if plain.Code != http.StatusOK {
		t.Fatalf("밝히지 않은 부름이 %d 다: %s", plain.Code, plain.Body.String())
	}
	if _, has := decodeBody(t, plain)["asks"]; has {
		t.Errorf("session_cc 없는 부름에 asks 칸이 있다: %s", plain.Body.String())
	}

	asked := e.do(http.MethodGet, base+"&session="+sess+"&session_cc=cc-asks-1", nil)
	if asked.Code != http.StatusOK {
		t.Fatalf("밝힌 부름이 %d 다: %s", asked.Code, asked.Body.String())
	}
	asks, ok := decodeBody(t, asked)["asks"].(map[string]any)
	if !ok || asks["for_cc"] != "refused" || asks["refused"] != "no_device" || asks["asks_unknown"] != false {
		t.Fatalf("무인증 주체의 asks: %s", asked.Body.String())
	}
	for _, k := range []string{"open_truncated", "queue_takeable_truncated", "recent_chosen_truncated", "deliveries_truncated"} { // 목록마다 잘림 표지가 늘 있다
		if v, has := asks[k]; !has || v != false {
			t.Errorf("거절된 asks 의 %s: %v(있음 %v)", k, v, has)
		}
	}
	for _, k := range []string{"open", "queue_takeable", "recent_chosen", "deliveries"} {
		if v, ok := asks[k].([]any); !ok || len(v) != 0 {
			t.Errorf("거절된 asks 의 %s 가 빈 배열이 아니다: %s", k, asked.Body.String())
		}
	}

	for _, bad := range []string{
		"&session=" + sess + "&session_cc=",
		"&session=" + sess + "&session_cc=%20cc-asks-1",
		"&session=" + sess + "&session_cc=cc-asks-1&session_cc=cc-asks-1",
		"&session_cc=cc-asks-1",
		"&session=%20" + sess + "&session_cc=cc-asks-1",
		"&session=" + sess + "&session_cc=cc-asks-1&x=%zz",
	} {
		w := e.do(http.MethodGet, base+bad, nil)
		if ev, _ := decodeBody(t, w)["error"].(map[string]any); w.Code != http.StatusBadRequest || ev["code"] != "bad_query" {
			t.Errorf("%q: %d %s, want 400 bad_query", bad, w.Code, w.Body.String())
		}
	}

	h := e.do(http.MethodGet, "/healthz", nil)
	if v, ok := decodeBody(t, h)["asks"].(bool); !ok || !v {
		t.Fatalf("healthz asks: %s", h.Body.String())
	}
	if v, ok := decodeBody(t, h)["deliveries"].(bool); !ok || !v {
		t.Fatalf("healthz deliveries: %s", h.Body.String())
	}
	if v, ok := decodeBody(t, h)["chat_answers"].(bool); !ok || !v {
		t.Fatalf("healthz chat_answers: %s", h.Body.String())
	}
}

// 보드 답 전달 보고(POST /api/v1/deliveries/{id}/emitted · /received)는 대화 칸이 없으면 400 bad_delivery, 대화 증명이 안 서는 주체(여기서는
// 무인증 - 기기 토큰이 아니다)는 줄이 있든 없든 403 delivery_forbidden 이다(줄이 있는지 가늠하지 못한다). 받을 대화 판정 · 상태 옮김은
// service 의 delivery_test 가 잰다.
func TestDeliveryRoutesRefuseBeforeTheLedger(t *testing.T) {
	e := newEnv(t, nil)
	sess := e.openSession("cc-dl-1")
	for _, verb := range []string{"emitted", "received"} {
		path := "/api/v1/deliveries/abcdef012345/" + verb
		w := e.do(http.MethodPost, path, map[string]any{"session_id": sess}, withKey("dl-"+verb+"-1"))
		if ev, _ := decodeBody(t, w)["error"].(map[string]any); w.Code != http.StatusBadRequest || ev["code"] != "bad_delivery" {
			t.Errorf("%s 대화 칸 없음: %d %s, want 400 bad_delivery", verb, w.Code, w.Body.String())
		}
		w = e.do(http.MethodPost, path, map[string]any{"session_id": sess, "session_cc": "cc-dl-1", "receipt": "transcript"}, withKey("dl-"+verb+"-2"))
		if ev, _ := decodeBody(t, w)["error"].(map[string]any); w.Code != http.StatusForbidden || ev["code"] != "delivery_forbidden" {
			t.Errorf("%s 기기 토큰 아님: %d %s, want 403 delivery_forbidden", verb, w.Code, w.Body.String())
		}
	}
}
