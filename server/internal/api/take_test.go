package api

import (
	"fmt"
	"net/http"
	"os"
	"strings"
	"testing"

	"github.com/kweiza/flightdeck/internal/judge"
)

// 계약 시험 - POST /api/v1/items/{id}/take 가 넘겨받기를 나른다. 로직의 정본은 service.Take 다. 여기서 보는 것은 표면 계약이다: 성공 응답의
// taken_from, 거절 409 의 코드 · current.why, 같은 멱등 키의 성공 재생, 그리고 거절(take_refused · nothing_to_take)은 멱등 표에 남지 않아
// 상태가 바뀐 뒤 같은 키가 새로 판정된다는 것.
func TestTakeEndpointCarriesTheTakeAndDoesNotReplayRefusals(t *testing.T) {
	e := newEnv(t, func(o *Options) { o.Token = sharedToken })
	owner := e.bootstrapOn("admin").AccountID
	dev := bearer(e.device("m-take", owner))
	const win = "w00000000000000dd"
	open := func(cc, cred string) (string, string, int64) {
		t.Helper()
		w := e.write(http.MethodPost, "/api/v1/sessions", map[string]any{
			"project": testProject, "project_path": e.repo, "machine_id": "m-take", "hostname": "h", "worktree": e.repo,
			"cc_session_id": cc, "attended": true, "window": win, "window_cred": cred,
		}, dev)
		if w.Code != http.StatusCreated && w.Code != http.StatusOK {
			t.Fatalf("세션 열기 %d %s", w.Code, w.Body.String())
		}
		b := decodeBody(t, w)
		got, _ := b["window_cred"].(string)
		visit, _ := b["visit"].(float64)
		return b["session"].(map[string]any)["ID"].(string), got, int64(visit)
	}
	h, cred, _ := open("cc-h", "")
	if cred == "" {
		t.Fatal("첫 띄움이 창 증표를 안 냈다")
	}
	for _, id := range []string{"tk", "free"} {
		if w := e.write(http.MethodPost, "/api/v1/items", map[string]any{"project": testProject, "id": id, "title": id, "body": "b"}, dev); w.Code != http.StatusCreated {
			t.Fatalf("항목 %s: %d %s", id, w.Code, w.Body.String())
		}
	}
	if w := e.write(http.MethodPost, "/api/v1/items/tk/claim", map[string]any{"project": testProject, "session_id": h, "session_cc": "cc-h"}, dev); w.Code != http.StatusOK {
		t.Fatalf("H 선점 %d %s", w.Code, w.Body.String())
	}
	r, _, visit := open("cc-r", cred)
	if visit <= 0 {
		t.Fatalf("증명된 띄움이 방문 순번을 안 냈다")
	}
	body := map[string]any{"project": testProject, "session_id": r, "session_cc": "cc-r", "window": win, "window_cred": cred, "visit": visit}

	// 일반 claim 이 창을 실으면 남의 선점 409 에 --take 한 줄이 붙는다.
	held := e.write(http.MethodPost, "/api/v1/items/tk/claim", body, dev)
	if held.Code != http.StatusConflict {
		t.Fatalf("일반 claim = %d %s", held.Code, held.Body.String())
	}
	if g, _ := errorOf(t, held)["guidance"].(string); !strings.Contains(g, "--take") {
		t.Fatalf("claim_held 처방에 --take 가 없다: %s", g)
	}
	// 409 본문의 message 는 쥔 대화의 끝 관측 한 줄을 싣는다(H 는 같은 창에 R 이 들어와 그 창을 떠났다) - 처방에는 안 싣는다.
	_, left, _ := strings.Cut(judge.EndLine(judge.EndView{How: judge.EndWindowLeft}), "쥔 대화는 ") // 시각 없는 꼴의 꼬리 - 응답은 시각을 싣는다
	if m, _ := errorOf(t, held)["message"].(string); !strings.Contains(m, "쥔 대화는 ") || !strings.Contains(m, left) {
		t.Fatalf("claim_held 409 message 에 끝 관측이 없다: %s", m)
	}
	if g, _ := errorOf(t, held)["guidance"].(string); strings.Contains(g, "쥔 대화") {
		t.Fatalf("claim_held 처방에 끝 관측이 섞였다: %s", g)
	}

	// 넘겨받을 것이 없으면 nothing_to_take - 같은 키로 상태가 바뀐 뒤 다시 보내면 새로 판정한다(거절은 재생하지 않는다).
	key := withKey("take:free")
	first := e.do(http.MethodPost, "/api/v1/items/free/take", body, key, dev)
	if first.Code != http.StatusConflict || errorOf(t, first)["code"] != "nothing_to_take" {
		t.Fatalf("빈 항목 = %d %s", first.Code, first.Body.String())
	}
	// H 가 대화를 밝히고 집으면 떠난 뒤 쓰기라 넘겨받기가 holder_signaled 로 거절된다 - 상태만 바꾸려고 밝히지 않은 옛 클라이언트 꼴로 집는다.
	if w := e.write(http.MethodPost, "/api/v1/items/free/claim", map[string]any{"project": testProject, "session_id": h}, dev); w.Code != http.StatusOK {
		t.Fatalf("H 의 free 선점 %d %s", w.Code, w.Body.String())
	}
	second := e.do(http.MethodPost, "/api/v1/items/free/take", body, key, dev)
	if second.Code != http.StatusOK {
		t.Fatalf("상태가 바뀐 뒤 같은 키 = %d %s - 거절을 재생했다", second.Code, second.Body.String())
	}

	// 성공은 taken_from 을 싣고, 같은 키의 다시 보냄은 같은 응답의 재생이다(성공 사건이 하나 그대로).
	okKey := withKey("take:tk")
	got := e.do(http.MethodPost, "/api/v1/items/tk/take", body, okKey, dev)
	if got.Code != http.StatusOK {
		t.Fatalf("넘겨받기 = %d %s", got.Code, got.Body.String())
	}
	from, _ := decodeBody(t, got)["taken_from"].(map[string]any)
	if from["card"] != h {
		t.Fatalf("taken_from = %v", from)
	}
	replay := e.do(http.MethodPost, "/api/v1/items/tk/take", body, okKey, dev)
	if replay.Code != http.StatusOK || replay.Body.String() != got.Body.String() {
		t.Fatalf("같은 키 재생 = %d %s", replay.Code, replay.Body.String())
	}
	if n := e.rawCell("SELECT count(*) FROM event WHERE kind = 'claim.reclaim' AND payload::jsonb->>'via' = 'take' AND payload::jsonb->>'item' = 'tk'"); n != "1" {
		t.Fatalf("성공 사건 %s 행", n)
	}

	// 거절은 409 take_refused 와 current.why 다(대화를 안 밝힌 요청).
	bad := map[string]any{"project": testProject, "session_id": r, "window": win, "window_cred": cred, "visit": visit}
	ref := e.write(http.MethodPost, "/api/v1/items/tk/take", bad, dev)
	if ref.Code != http.StatusConflict || errorOf(t, ref)["code"] != "take_refused" {
		t.Fatalf("거절 = %d %s", ref.Code, ref.Body.String())
	}
	if cur, _ := errorOf(t, ref)["current"].(map[string]any); cur["why"] != "undisclosed" {
		t.Fatalf("current = %v", cur)
	}
	// 꼴이 틀린 창은 400 이다.
	if w := e.write(http.MethodPost, "/api/v1/items/tk/take", map[string]any{"project": testProject, "session_id": r, "session_cc": "cc-r",
		"window": "W-bad", "visit": visit}, dev); w.Code != http.StatusBadRequest {
		t.Fatalf("창 꼴 = %d %s", w.Code, w.Body.String())
	}
	// 방문 순번을 안 실은 넘겨받기는 400 이다(이 경로는 처음 나가는 판부터 방문을 싣는다 - 빼고 받으면 앞 방문의 늦은 요청을 못 가른다).
	noVisit := map[string]any{"project": testProject, "session_id": r, "session_cc": "cc-r", "window": win, "window_cred": cred}
	if w := e.write(http.MethodPost, "/api/v1/items/tk/take", noVisit, dev); w.Code != http.StatusBadRequest || !strings.Contains(w.Body.String(), "visit") {
		t.Fatalf("방문 없는 넘겨받기 = %d %s", w.Code, w.Body.String())
	}
}

// 보낸 실행의 대화 머리(ReporterCCHeader): 떠난 대화 H 의 표지를 다른 대화 R 의 실행(기기 훑기)이 대신 올리면 H 의 떠난 뒤 쓰기로 안 센다 - R 의
// 넘겨받기를 거짓 holder_signaled 로 막지 않는다. 머리가 없거나(옛 클라이언트) 꼴이 틀려도 안 센다. H 자신의 실행이 올린 것만 센다. 전달
// 보고 · 채팅 답의 처리기도 같은 머리를 서비스에 넘긴다(소스에서 잰다).
func TestReporterHeaderGatesWritesAfterLeave(t *testing.T) {
	e := newEnv(t, func(o *Options) { o.Token = sharedToken })
	owner := e.bootstrapOn("admin").AccountID
	dev := bearer(e.device("m-rep", owner))
	const win = "w00000000000000de"
	open := func(cc, cred string) (string, string) {
		t.Helper()
		w := e.write(http.MethodPost, "/api/v1/sessions", map[string]any{
			"project": testProject, "project_path": e.repo, "machine_id": "m-rep", "hostname": "h", "worktree": e.repo,
			"cc_session_id": cc, "attended": true, "window": win, "window_cred": cred,
		}, dev)
		if w.Code != http.StatusCreated && w.Code != http.StatusOK {
			t.Fatalf("세션 열기 %d %s", w.Code, w.Body.String())
		}
		b := decodeBody(t, w)
		got, _ := b["window_cred"].(string)
		return b["session"].(map[string]any)["ID"].(string), got
	}
	h, cred := open("cc-h", "")
	open("cc-r", cred) // 같은 창의 /clear - H 가 떠난다
	signaled := func() int {
		var n int
		if err := e.st.DB().QueryRow(`SELECT count(*) FROM conversation_visit WHERE cc_session_id = 'cc-h' AND last_signal_seq IS NOT NULL`).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	mark := func(seq int, opts ...reqOpt) {
		t.Helper()
		body := map[string]any{"kind": "unlinked", "mark": map[string]any{"cc": "cc-h", "seq": seq, "text": "밀린 답", "why": "no_card"}}
		if w := e.do(http.MethodPost, "/api/v1/sessions/"+h+"/signals", body, append(opts, dev, withKey(fmt.Sprintf("mark-%d", seq)))...); w.Code != http.StatusAccepted {
			t.Fatalf("표지 %d: %d %s", seq, w.Code, w.Body.String())
		}
	}
	mark(1, withHeader(ReporterCCHeader, "cc-r"))
	mark(2)
	mark(3, withHeader(ReporterCCHeader, " cc-h"))
	if n := signaled(); n != 0 {
		t.Fatalf("H 자신이 보내지 않은 표지가 떠난 뒤 쓰기로 섰다(%d)", n)
	}
	mark(4, withHeader(ReporterCCHeader, "cc-h"))
	if n := signaled(); n != 1 {
		t.Fatalf("H 자신이 보낸 표지가 떠난 뒤 쓰기로 안 섰다(%d)", n)
	}
	src, err := os.ReadFile("handlers_delivery.go")
	if err != nil {
		t.Fatal(err)
	}
	items, err := os.ReadFile("handlers_items.go")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(src), "Reporter: reporterCC(r)") || !strings.Contains(string(items), "in.Reporter = reporterCC(r)") {
		t.Fatal("전달 보고 · 채팅 답 처리기가 보낸 대화 머리를 서비스에 안 넘긴다")
	}
}

// 남의 선점 거절(409 claim_held)은 멱등 표에 안 남는다: 응답 글이 그 순간의 쥔 쪽 · 쥔 대화의 끝 관측을 싣으므로, 같은 키의 재시도는 매번
// 새로 판정한다 - 끝이 관측된 뒤에는 새 끝 줄을, 쥔 쪽이 놓은 뒤에는 선점 성공을 낸다. 성공(200)과 다른 거절 코드의 저장 · 재생은 그대로다.
func TestClaimHeldIsJudgedAfreshOnTheSameKey(t *testing.T) {
	e := newEnv(t, func(o *Options) { o.Token = sharedToken })
	owner := e.bootstrapOn("admin").AccountID
	dev := bearer(e.device("m-held", owner))
	open := func(win, cc string) (string, string, int64) {
		t.Helper()
		w := e.write(http.MethodPost, "/api/v1/sessions", map[string]any{
			"project": testProject, "project_path": e.repo, "machine_id": "m-held", "hostname": "h", "worktree": e.repo,
			"cc_session_id": cc, "attended": true, "window": win,
		}, dev)
		if w.Code != http.StatusCreated && w.Code != http.StatusOK {
			t.Fatalf("세션 열기 %d %s", w.Code, w.Body.String())
		}
		b := decodeBody(t, w)
		cred, _ := b["window_cred"].(string)
		visit, _ := b["visit"].(float64)
		return b["session"].(map[string]any)["ID"].(string), cred, int64(visit)
	}
	const winH, winZ = "w00000000000000e1", "w00000000000000e2"
	h, credH, visitH := open(winH, "cc-h")
	z, _, _ := open(winZ, "cc-z")
	if credH == "" || visitH <= 0 {
		t.Fatalf("H 의 창 증표 %q · 방문 %d", credH, visitH)
	}
	if w := e.write(http.MethodPost, "/api/v1/items", map[string]any{"project": testProject, "id": "hz", "title": "hz", "body": "b"}, dev); w.Code != http.StatusCreated {
		t.Fatalf("항목: %d %s", w.Code, w.Body.String())
	}
	if w := e.write(http.MethodPost, "/api/v1/items/hz/claim", map[string]any{"project": testProject, "session_id": h, "session_cc": "cc-h"}, dev); w.Code != http.StatusOK {
		t.Fatalf("H 선점 %d %s", w.Code, w.Body.String())
	}
	body := map[string]any{"project": testProject, "session_id": z, "session_cc": "cc-z"}
	key := withKey("claim:hz")
	first := e.do(http.MethodPost, "/api/v1/items/hz/claim", body, key, dev)
	m1, _ := errorOf(t, first)["message"].(string)
	if first.Code != http.StatusConflict || errorOf(t, first)["code"] != "claim_held" || !strings.Contains(m1, judge.EndLine(judge.EndView{How: judge.EndNone})) {
		t.Fatalf("첫 claim = %d %s", first.Code, first.Body.String())
	}
	// H 의 종료 훅이 끝을 알린 뒤 같은 키의 재시도는 새 끝 줄을 싣는다(옛 「끝 보고 없음」을 재생하지 않는다).
	if w := e.write(http.MethodPost, "/api/v1/conversations/ended", map[string]any{"session_cc": "cc-h", "window": winH, "window_cred": credH,
		"visit": visitH, "how": judge.EndSessionEnd}, dev); w.Code != http.StatusOK {
		t.Fatalf("H 의 끝 보고 %d %s", w.Code, w.Body.String())
	}
	second := e.do(http.MethodPost, "/api/v1/items/hz/claim", body, key, dev)
	m2, _ := errorOf(t, second)["message"].(string)
	if second.Code != http.StatusConflict || !strings.Contains(m2, "끝났다고 보고됐다(SessionEnd)") || strings.Contains(m2, "끝 보고 없음") {
		t.Fatalf("끝 관측이 바뀐 뒤 같은 키 = %d %s - 옛 거절을 재생했다", second.Code, second.Body.String())
	}
	// H 가 놓은 뒤 같은 키의 재시도는 선점이 선다(옛 409 를 재생하지 않는다). 그 성공은 같은 키로 그대로 재생된다.
	if w := e.write(http.MethodPost, "/api/v1/claims/leave", map[string]any{"project": testProject, "session_id": h, "session_cc": "cc-h",
		"item_id": "hz", "reason": "r"}, dev); w.Code != http.StatusOK {
		t.Fatalf("H 놓기 %d %s", w.Code, w.Body.String())
	}
	third := e.do(http.MethodPost, "/api/v1/items/hz/claim", body, key, dev)
	if third.Code != http.StatusOK {
		t.Fatalf("쥔 쪽이 놓은 뒤 같은 키 = %d %s - 옛 거절을 재생했다", third.Code, third.Body.String())
	}
	if again := e.do(http.MethodPost, "/api/v1/items/hz/claim", body, key, dev); again.Code != http.StatusOK || again.Body.String() != third.Body.String() {
		t.Fatalf("성공의 같은 키 재생 = %d %s", again.Code, again.Body.String())
	}
	if n := e.rawCell("SELECT count(*) FROM event WHERE kind = 'item.claim' AND payload::jsonb->>'item' = 'hz' AND payload::jsonb->>'tx' = 'committed'"); n != "2" {
		t.Fatalf("커밋된 선점 사건 %s 행 - H 하나 · Z 하나여야 한다(성공 재생은 다시 쓰지 않는다)", n)
	}
	// 다른 거절 코드는 그대로 남아 재생된다: 없는 항목의 선점 거절을 같은 키로 다시 보내면 그 항목을 만든 뒤에도 첫 응답이다.
	missKey := withKey("claim:later")
	miss := e.do(http.MethodPost, "/api/v1/items/later/claim", body, missKey, dev)
	if miss.Code < 400 || miss.Code >= 500 {
		t.Fatalf("없는 항목 선점 = %d %s", miss.Code, miss.Body.String())
	}
	if w := e.write(http.MethodPost, "/api/v1/items", map[string]any{"project": testProject, "id": "later", "title": "l", "body": "b"}, dev); w.Code != http.StatusCreated {
		t.Fatalf("항목 later: %d %s", w.Code, w.Body.String())
	}
	if w := e.do(http.MethodPost, "/api/v1/items/later/claim", body, missKey, dev); w.Code != miss.Code || w.Body.String() != miss.Body.String() {
		t.Fatalf("다른 거절의 같은 키 = %d %s, want 재생 %d %s", w.Code, w.Body.String(), miss.Code, miss.Body.String())
	}
}

// 멱등 저장 판정: 남의 선점 거절(409 claim_held)과 넘겨받기 거절만 상태 409 에서 빠지고, 다른 409 코드 · 성공은 그대로 남는다.
func TestKeepIdemResponseDropsOnlyHolderStateConflicts(t *testing.T) {
	for _, c := range []struct {
		status int
		code   string
		keep   bool
	}{
		{http.StatusConflict, "claim_held", false}, {http.StatusConflict, "take_refused", false}, {http.StatusConflict, "nothing_to_take", false},
		{http.StatusConflict, "claim_refused", true}, {http.StatusConflict, "item_closed", true}, {http.StatusConflict, "resource_held", true},
		{http.StatusConflict, "", true}, {http.StatusOK, "", true}, {http.StatusBadRequest, "claim_held", true},
	} {
		if got := KeepIdemResponse(replayAsIs, c.status, c.code); got != c.keep {
			t.Errorf("KeepIdemResponse(%d, %q) = %v, want %v", c.status, c.code, got, c.keep)
		}
	}
}
