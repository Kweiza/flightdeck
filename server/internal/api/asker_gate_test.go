package api

import (
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/kweiza/flightdeck/internal/judge"
	"github.com/kweiza/flightdeck/internal/model"
	"github.com/kweiza/flightdeck/internal/service"
)

// 물은 차례 관문의 거절은 409 asker_only 이고 「아직 준비 안 됨」이다: 멱등 표에 안 남아 유예 뒤 같은 키의 재시도가 옛 409 · 옛
// current 를 재생하지 않는다. current 는 차례 · 물은 대화(앞 8자) · 살아 있는 끝이다. 다시 태우기가 읽는 표(IsNotReadyCode)도 같다.
func TestAskerOnlyIsANotReadyConflict(t *testing.T) {
	seen := time.Date(2026, 12, 11, 10, 0, 0, 0, time.UTC)
	err := fmt.Errorf("감쌈: %w", &service.AskerOnlyError{Project: "p", Item: "card", Op: judge.GatePick, Turn: 42,
		Asker:    judge.CardSession{ID: "01SESSIONIDXXXX", Machine: "machine-long-id", CC: "cc-abcdefghij"},
		LastSeen: &seen, AliveUntil: seen.Add(judge.AskerGrace)})
	c := ClassifyError(err)
	if c.Status != http.StatusConflict || c.Code != service.CodeAskerOnly || c.Internal {
		t.Fatalf("분류 = %+v", c)
	}
	if !strings.Contains(c.Message, "카드 card 는 물은 세션의 몫이다") || !strings.Contains(c.Message, "machine-/cc-abcde") ||
		!strings.Contains(c.Message, "2026-12-11T10:15:00Z") {
		t.Fatalf("message = %q", c.Message)
	}
	if !strings.Contains(c.Guidance, "fd pick --leave") || !strings.Contains(c.Guidance, "fd land --leave") {
		t.Fatalf("guidance 에 자원 놓기가 없다: %q", c.Guidance)
	}
	cur, ok := c.Current.(map[string]any)
	if !ok || cur["turn"] != int64(42) || cur["op"] != "pick" || cur["alive_until"] != "2026-12-11T10:15:00.000000Z" ||
		cur["last_seen"] != "2026-12-11T10:00:00.000000Z" {
		t.Fatalf("current = %#v", c.Current)
	}
	if a := cur["asker"].(map[string]string); a["session"] != "01SESSIO" || a["machine"] != "machine-" || a["cc"] != "cc-abcde" {
		t.Fatalf("current.asker = %#v", a)
	}
	if !IsNotReadyCode(service.CodeAskerOnly) || IsNotReadyCode("claim_held") {
		t.Fatal("IsNotReadyCode 가 표와 어긋난다")
	}
	if KeepIdemResponse(replayAsIs, http.StatusConflict, service.CodeAskerOnly) {
		t.Fatal("asker_only 409 를 멱등 표에 남긴다")
	}
}

// gateEnv 는 관문 HTTP 시험의 서버다: 손으로 미는 시계, 계정 기기 둘(같은 계정 · 다른 기계), 물은 대화와 남의 대화 세션 하나씩. 카드는
// 시계를 밀기 전에 만든다(진입 기록의 시각은 실제 시계라, 시계를 민 뒤 만든 카드는 제 진입 기록보다 늦게 태어난다).
type gateEnv struct {
	*env
	clk          *obsClock
	adm, far     reqOpt
	asker, other string
}

func newGateEnv(t *testing.T) *gateEnv {
	t.Helper()
	e := newEnv(t, func(o *Options) { o.Token = sharedToken })
	clk := &obsClock{}
	clk.set(time.Now().UTC().Add(-time.Minute))
	e.svc = service.New(e.st, slog.New(slog.NewJSONHandler(e.logs, nil)), service.WithClock(clk.now))
	e.restart()
	admin := e.bootstrapOn("admin").AccountID
	g := &gateEnv{env: e, clk: clk, adm: bearer(e.device("m-a", admin)), far: bearer(e.device("m-b", admin))}
	g.asker = e.openSessionWith("cc-asker", nil, g.adm)
	g.other = e.openSessionWith("cc-other", nil, g.far)
	// 둘 다 사람이 띄운 조정 세션이다(물은 세션은 띄움 관측이 있는 대화만 - 없으면 물은 세션 「없음」 차례다).
	for _, id := range []string{g.asker, g.other} {
		e.rawExec("UPDATE session SET harness = 'claude', launched_at = '2026-01-01T00:00:00.000000Z', launched_attended = true WHERE id = " +
			sqlLit(id))
		e.rawExec(coordLaunchSQL(id))
	}
	return g
}

// coordLaunchSQL 은 세션 행 id 의 지금 대화(기계, cc)에 사람이 띄운 claude 의 띄움 관측(증분 041 의 conversation_launch)을 남기는 문장이다 -
// 세션 열기 길(MarkLaunched)이 같은 Tx 에 남기는 것과 같은 값이다. 물은 대화의 자격은 이 관측만 읽는다(세션 행의 띄움 칸이 아니다).
func coordLaunchSQL(id string) string {
	return `INSERT INTO conversation_launch(machine_id, cc_session_id, harness, attended, launched_at)
		SELECT machine_id, cc_session_id, 'claude', true, '2026-01-01T00:00:00.000000Z' FROM session WHERE id = ` + sqlLit(id) + `
		ON CONFLICT (machine_id, cc_session_id) DO UPDATE SET harness = excluded.harness, attended = excluded.attended`
}

// card 는 물은 대화가 만든 사람 차례 카드(asked) 또는 차례 밖 카드다.
func (g *gateEnv) card(t *testing.T, id string, asked bool) {
	t.Helper()
	b := map[string]any{"project": testProject, "id": id, "title": "t", "body": "b", "session_id": g.asker}
	if asked {
		b["labels"] = []string{judge.StatusHuman}
	}
	g.okBody(t, g.write(http.MethodPost, "/api/v1/items", b, g.adm), id)
}

func (g *gateEnv) beat(t *testing.T) {
	t.Helper()
	if err := g.svc.Beat(t.Context(), g.asker, model.SignalPrompt, nil); err != nil {
		t.Fatal(err)
	}
}

// claim 은 남의 대화의 선점이다(ids 가 둘 이상이면 묶음 - 첫째가 선두).
func (g *gateEnv) claim(key string, ids ...string) *httptest.ResponseRecorder {
	body := map[string]any{"project": testProject, "session_id": g.other}
	if len(ids) > 1 {
		body["item_ids"] = ids
	}
	return g.do(http.MethodPost, "/api/v1/items/"+ids[0]+"/claim", body, g.far, withKey(key))
}

func (g *gateEnv) state(t *testing.T, id string) string {
	t.Helper()
	return g.rawCell("SELECT state FROM item WHERE project = " + sqlLit(testProject) + " AND id = " + sqlLit(id))
}

// 켠 관문의 HTTP 몫: 살아 있는 남의 선점은 409 asker_only(message · guidance · current.turn)이고 선점 · item.claim · 멱등 기록이 0, 실패
// 계측(item.claim.fail, 원인 asker-only)이 하나다. 유예 뒤 같은 키는 옛 409 를 재생하지 않고 선다. 묶음은 선두 거절이면 전체 409(나머지
// 안 집힘), 뒤 구성원 거절이면 200 부분 성공(reason_code asker-only)이고 같은 키는 재기동 뒤에도 첫 바이트를 재생한다 - 유예 뒤 빠진 카드는
// 새 요청으로 집힌다. /healthz 는 관문 표지 asker_gate 를 낸다.
func TestAskerGateRefusesOverHTTP(t *testing.T) {
	g := newGateEnv(t)
	for _, c := range []struct {
		id    string
		asked bool
	}{{"g-solo", true}, {"g-lead", true}, {"g-x", false}, {"g-y", false}, {"g-tail", true}} {
		g.card(t, c.id, c.asked)
	}
	g.beat(t)
	idem := func() string { return g.rawCell("SELECT count(*) FROM idempotency") }
	fails := func() string {
		return g.rawCell("SELECT count(*) FROM event WHERE kind = 'item.claim.fail' AND payload::jsonb->>'cause' = 'asker-only'")
	}
	before := idem()

	w := g.claim("K-solo", "g-solo")
	cur := wantErr(t, "살아 있는 남의 선점", w, http.StatusConflict, service.CodeAskerOnly)
	if er := errorOf(t, w); cur["turn"] == nil || cur["op"] != "pick" || !strings.Contains(er["message"].(string), "물은 세션의 몫") ||
		er["guidance"] == "" {
		t.Fatalf("409 본문 = %s", w.Body.String())
	}
	if idem() != before || g.rawCell("SELECT count(*) FROM claim") != "0" || fails() != "1" ||
		g.rawCell("SELECT count(*) FROM event WHERE kind = 'item.claim'") != "0" {
		t.Fatalf("거절의 자국: 멱등 %s→%s · 선점 %s · 실패 계측 %s", before, idem(), g.rawCell("SELECT count(*) FROM claim"), fails())
	}

	lead := g.claim("K-lead", "g-lead", "g-x")
	wantErr(t, "선두가 거절된 묶음", lead, http.StatusConflict, service.CodeAskerOnly)
	if g.state(t, "g-x") != "open" || g.state(t, "g-lead") != "open" {
		t.Fatal("선두가 거절된 묶음이 구성원을 집었다")
	}

	first := g.claim("K-tail", "g-y", "g-tail")
	if first.Code != http.StatusOK || !strings.Contains(first.Body.String(), `"reason_code":"asker-only"`) || g.state(t, "g-y") != "claimed" ||
		g.state(t, "g-tail") != "open" {
		t.Fatalf("뒤 구성원이 거절된 묶음 = %d %s", first.Code, first.Body.String())
	}
	// 유예 뒤 거절됐던 같은 키는 같은 서버(메모리 멱등 표 그대로)에서도 새로 판정된다 - 409 를 남겼으면 여기서 재생한다.
	g.clk.step(judge.AskerGrace + time.Second)
	if w := g.claim("K-solo", "g-solo"); w.Code != http.StatusOK || w.Header().Get("Idempotency-Replayed") != "" || g.state(t, "g-solo") != "claimed" {
		t.Fatalf("유예 뒤 거절됐던 같은 키 = %d %s", w.Code, w.Body.String())
	}
	g.svc = service.New(g.st, slog.New(slog.NewJSONHandler(g.logs, nil)), service.WithClock(g.clk.now))
	g.restart()
	if again := g.claim("K-tail", "g-y", "g-tail"); again.Code != http.StatusOK || again.Body.String() != first.Body.String() {
		t.Fatalf("재기동 · 유예 뒤 같은 키 = %d, 첫 바이트와 다르다:\n%s", again.Code, again.Body.String())
	}
	if g.state(t, "g-tail") != "open" {
		t.Fatal("부분 성공의 재생이 빠진 카드를 새로 집었다")
	}
	if w := g.claim("K-tail-2", "g-tail"); w.Code != http.StatusOK || g.state(t, "g-tail") != "claimed" {
		t.Fatalf("유예 뒤 빠진 카드의 새 요청 = %d %s", w.Code, w.Body.String())
	}
	if v, ok := decodeBody(t, g.do(http.MethodGet, "/healthz", nil))["asker_gate"].(bool); !ok || !v {
		t.Fatal("healthz 에 asker_gate 표지가 없다")
	}
}

// finish 의 차례 조건: 음수는 400 bad_expect_turn, 다른 차례는 409 turn_changed(쓰기 0 · current 없음), 그 차례면 관문 판정 그대로다.
func TestFinishExpectTurnOverHTTP(t *testing.T) {
	g := newGateEnv(t)
	g.card(t, "g-turn", true)
	g.beat(t)
	finish := func(sess string, by reqOpt, expect any) *httptest.ResponseRecorder {
		b := map[string]any{"project": testProject, "session_id": sess, "outcome": "done", "title": "t", "body": "끝"}
		if expect != nil {
			b["expect_turn"] = expect
		}
		return g.write(http.MethodPost, "/api/v1/items/g-turn/finish", b, by)
	}
	cur := wantErr(t, "남의 finish", finish(g.other, g.far, nil), http.StatusConflict, service.CodeAskerOnly)
	turn, _ := cur["turn"].(float64)
	if turn <= 0 {
		t.Fatalf("asker_only 의 current.turn = %v", cur)
	}
	wantErr(t, "음수 차례", finish(g.asker, g.adm, -1), http.StatusBadRequest, "bad_expect_turn")
	w := finish(g.asker, g.adm, int64(turn)+1000)
	if cur := wantErr(t, "다른 차례", w, http.StatusConflict, service.CodeTurnChanged); cur != nil ||
		!strings.Contains(errorOf(t, w)["message"].(string), "물은 차례가 바뀌었다") {
		t.Fatalf("turn_changed 본문 = %s", w.Body.String())
	}
	if g.state(t, "g-turn") != "open" || g.rawCell("SELECT count(*) FROM event WHERE kind = 'item.finish'") != "0" {
		t.Fatal("거절된 finish 가 썼다")
	}
	g.okBody(t, finish(g.asker, g.adm, int64(turn)), "그 차례의 물은 대화 finish")
}

// 수신함의 for_cc: 원값 하나만 받고(두 번 · 빈 값 · 앞뒤 공백은 400 bad_query), 그 기계(토큰의 기계)에 없는 대화는 404, 있으면 scope 를
// 싣는다. 빼면 scope 가 없다(가르지 않는다).
func TestInboxForCCOverHTTP(t *testing.T) {
	g := newGateEnv(t)
	g.card(t, "g-in", true)
	g.beat(t)
	inbox := func(q string, by reqOpt) *httptest.ResponseRecorder {
		return g.do(http.MethodGet, "/api/v1/inbox?project="+testProject+"&view=notifications"+q, nil, by)
	}
	for _, q := range []string{"&for_cc=cc-asker&for_cc=cc-asker", "&for_cc=", "&for_cc=%20cc-asker"} {
		wantErr(t, "for_cc "+q, inbox(q, g.adm), http.StatusBadRequest, "bad_query")
	}
	wantErr(t, "없는 대화", inbox("&for_cc=cc-none", g.adm), http.StatusNotFound, "not_found")
	wantErr(t, "다른 기계의 대화", inbox("&for_cc=cc-other", g.adm), http.StatusNotFound, "not_found")
	mine := g.okBody(t, inbox("&for_cc=cc-asker", g.adm), "물은 대화의 수신함")
	if sc, _ := mine["scope"].(map[string]any); sc == nil || sc["for_cc"] != "cc-asker" || sc["split"] != true {
		t.Fatalf("scope = %v", mine["scope"])
	}
	other := g.okBody(t, inbox("&for_cc=cc-other", g.far), "남의 대화의 수신함")
	if sc, _ := other["scope"].(map[string]any); sc == nil || sc["for_cc"] != "cc-other" {
		t.Fatalf("남의 대화 scope = %v", other["scope"])
	}
	if whole := g.okBody(t, inbox("", g.adm), "가르지 않은 수신함"); whole["scope"] != nil {
		t.Fatalf("for_cc 없는 수신함에 scope = %v", whole["scope"])
	}
	// 대기열 숨김 표지(queue=hide)는 값 hide 하나 · for_cc 와 함께만이다 - 모르는 값 · 두 번 · 가르지 않은 읽기에 실리면 400(말없이 무시하지 않는다)
	for _, q := range []string{"&for_cc=cc-asker&queue=show", "&for_cc=cc-asker&queue=hide&queue=hide", "&for_cc=cc-asker&queue=", "&queue=hide"} {
		wantErr(t, "queue "+q, inbox(q, g.adm), http.StatusBadRequest, "bad_query")
	}
	// 받을 세션 없는 돌아온 카드(세션 없는 쓰기가 연 차례에 사람이 답했다): 숨김을 안 실으면 「받을 세션 없음」 묶음, 실으면 수만 센다
	g.okBody(t, g.write(http.MethodPost, "/api/v1/items", map[string]any{"project": testProject, "id": "g-q", "title": "t", "body": "b",
		"labels": []string{judge.StatusHuman}}, g.adm), "세션 없는 사람 차례 카드")
	g.okBody(t, g.write(http.MethodPost, "/api/v1/items/g-q/label", map[string]any{"project": testProject, "add": []string{judge.StatusHumanDone},
		"rm": []string{judge.StatusHuman}}, g.adm), "사람이 답했다")
	returned := func(body map[string]any) []string {
		var ids []string
		for _, c := range body["returned"].([]any) {
			ids = append(ids, c.(map[string]any)["item"].(string))
		}
		return ids
	}
	grouped := g.okBody(t, inbox("&for_cc=cc-asker", g.adm), "숨김 없는 수신함")
	if sc, _ := grouped["scope"].(map[string]any); sc == nil || sc["no_receiver"] != float64(1) || sc["queued"] != float64(0) ||
		sc["queued_notifications"] != float64(0) ||
		!slices.Contains(returned(grouped), "g-q") {
		t.Fatalf("숨김 없는 scope = %v returned %v", grouped["scope"], returned(grouped))
	}
	hidden := g.okBody(t, inbox("&for_cc=cc-asker&queue=hide", g.adm), "대기열 숨김 수신함")
	if sc, _ := hidden["scope"].(map[string]any); sc == nil || sc["queued"] != float64(1) || sc["no_receiver"] != float64(0) ||
		sc["queued_notifications"] != float64(1) || slices.Contains(returned(hidden), "g-q") { // 답 알림 하나도 그 카드의 몫을 따른다
		t.Fatalf("대기열 숨김 scope = %v returned %v", hidden["scope"], returned(hidden))
	}
}
