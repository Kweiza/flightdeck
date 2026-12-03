package api

import (
	"log/slog"
	"net/http"
	"strings"
	"testing"

	"github.com/kweiza/flightdeck/internal/model"
	"github.com/kweiza/flightdeck/internal/service"
)

// 열린 자식이 있는 부모의 선점 거절의 HTTP 몫: 409 open_children(message 에 상세, guidance 에 자식 명령), 멱등 표에 안 남아 자식이
// 닫힌 뒤 같은 키의 재시도는 선다(200). 이미 일부를 집은 묶음의 200(본문에 거절 구성원)은 남아 같은 키가 첫 응답을 그대로 재생한다.
// /healthz 는 능력 표지 pick_open_children 을 늘 참으로 낸다.
func TestClaimRefusesAParentWithOpenChildren(t *testing.T) {
	e := newEnv(t, nil)
	sess := e.openSession("cc-oc")
	for _, b := range []map[string]any{
		{"id": "P"}, {"id": "C", "parent": map[string]any{"item": "P"}}, {"id": "X"},
	} {
		b["project"], b["session_id"], b["title"], b["body"] = testProject, sess, "t", "b"
		if w := e.write(http.MethodPost, "/api/v1/items", b); w.Code != http.StatusCreated {
			t.Fatalf("등록 %v: %d %s", b["id"], w.Code, w.Body.String())
		}
	}
	idem := func() int {
		return countRowsAPI(t, e, `SELECT count(*) FROM idempotency`)
	}

	claim := map[string]any{"project": testProject, "session_id": sess}
	before := idem()
	w := e.write(http.MethodPost, "/api/v1/items/P/claim", claim, withKey("K-P"))
	body := decodeBody(t, w)
	errObj, _ := body["error"].(map[string]any)
	if w.Code != http.StatusConflict || errObj["code"] != service.CodeOpenChildren ||
		!strings.Contains(errObj["message"].(string), "열린 자식 1건") || !strings.Contains(errObj["guidance"].(string), "fd pick C --project cp") {
		t.Fatalf("부모 선점 = %d %s", w.Code, w.Body.String())
	}
	if idem() != before {
		t.Fatal("open_children 409 가 멱등 표에 남았다")
	}

	// 묶음 [X, P]: X 는 집고 P 는 거절 구성원 - 200 이 남고 같은 키는 첫 바이트를 재생한다.
	bundle := map[string]any{"project": testProject, "session_id": sess, "item_ids": []string{"X", "P"}}
	first := e.write(http.MethodPost, "/api/v1/items/X/claim", bundle, withKey("K-XP"))
	if first.Code != http.StatusOK || !strings.Contains(first.Body.String(), `"reason_code":"open-children"`) ||
		!strings.Contains(first.Body.String(), `"commands":["fd pick C --project cp"]`) {
		t.Fatalf("묶음 [X, P] = %d %s", first.Code, first.Body.String())
	}
	if err := e.st.FinishItem(t.Context(), testProject, "X", sess, model.ItemDone, ""); err != nil {
		t.Fatal(err)
	}
	if again := e.write(http.MethodPost, "/api/v1/items/X/claim", bundle, withKey("K-XP")); again.Code != http.StatusOK ||
		again.Body.String() != first.Body.String() {
		t.Fatalf("같은 키 재생이 첫 응답이 아니다: %d %s", again.Code, again.Body.String())
	}

	// 자식이 닫히면 거절됐던 같은 키가 선다(옛 409 재생 아님).
	if err := e.st.SetItemState(t.Context(), testProject, "C", model.ItemDone, ""); err != nil {
		t.Fatal(err)
	}
	if w := e.write(http.MethodPost, "/api/v1/items/P/claim", claim, withKey("K-P")); w.Code != http.StatusOK ||
		decodeBody(t, w)["mode"] != "claimed" {
		t.Fatalf("자식이 닫힌 뒤 같은 키 = %d %s", w.Code, w.Body.String())
	}

	if v, ok := decodeBody(t, e.do(http.MethodGet, "/healthz", nil))["pick_open_children"].(bool); !ok || !v {
		t.Fatal("healthz 에 pick_open_children 표지가 없다")
	}
}

// 거절 구성원이 있는 묶음 선점의 200 은 영속 멱등 기록으로 남아 **서버 재기동**(새 Service · 새 메모리 표 · 같은 원장) 너머로도 같은 키가
// 첫 바이트를 재생한다 - 그 사이 부모의 자식이 닫혀도 부모를 새로 집지 않는다. 전부 성공한 묶음 · 단독 선점은 지금처럼 영속 기록이 없다.
// 선점 응답은 서버의 판정 표지(pick_open_children)를 싣는다(집는 fd 의 섞인 판 경고가 이것을 읽는다).
func TestPartialBundleClaimReplaysAcrossRestart(t *testing.T) {
	e := newEnv(t, nil)
	sess := e.openSession("cc-oc-restart")
	for _, b := range []map[string]any{
		{"id": "P"}, {"id": "C", "parent": map[string]any{"item": "P"}}, {"id": "X"}, {"id": "Y"}, {"id": "Z"},
	} {
		b["project"], b["session_id"], b["title"], b["body"] = testProject, sess, "t", "b"
		if w := e.write(http.MethodPost, "/api/v1/items", b); w.Code != http.StatusCreated {
			t.Fatalf("등록 %v: %d %s", b["id"], w.Code, w.Body.String())
		}
	}
	idem := func() int { return countRowsAPI(t, e, `SELECT count(*) FROM idempotency`) }
	state := func(id string) string {
		var st string
		if err := e.st.DB().QueryRow(`SELECT state FROM item WHERE project = $1 AND id = $2`, testProject, id).Scan(&st); err != nil {
			t.Fatal(err)
		}
		return st
	}

	// 대조: 전부 성공한 묶음 · 단독은 영속 기록 0.
	before := idem()
	if w := e.write(http.MethodPost, "/api/v1/items/Y/claim",
		map[string]any{"project": testProject, "session_id": sess, "item_ids": []string{"Y", "Z"}}, withKey("K-YZ")); w.Code != http.StatusOK ||
		decodeBody(t, w)["pick_open_children"] != true {
		t.Fatalf("전부 성공 묶음 = %d %s", w.Code, w.Body.String())
	}
	if idem() != before {
		t.Fatal("전부 성공한 묶음이 영속 멱등 기록을 남겼다")
	}

	bundle := map[string]any{"project": testProject, "session_id": sess, "item_ids": []string{"X", "P"}}
	first := e.write(http.MethodPost, "/api/v1/items/X/claim", bundle, withKey("K-XP-R"))
	if first.Code != http.StatusOK || !strings.Contains(first.Body.String(), `"reason_code":"open-children"`) ||
		!strings.Contains(first.Body.String(), `"pick_open_children":true`) {
		t.Fatalf("묶음 [X, P] = %d %s", first.Code, first.Body.String())
	}
	if idem() != before+1 {
		t.Fatalf("부분 성공 200 의 영속 기록 = %d, 원하는 것 %d", idem(), before+1)
	}

	e.svc = service.New(e.st, slog.New(slog.NewJSONHandler(e.logs, nil)))
	e.restart()
	if err := e.st.SetItemState(t.Context(), testProject, "C", model.ItemDone, ""); err != nil {
		t.Fatal(err)
	}
	again := e.write(http.MethodPost, "/api/v1/items/X/claim", bundle, withKey("K-XP-R"))
	if again.Code != http.StatusOK || again.Body.String() != first.Body.String() {
		t.Fatalf("재기동 뒤 같은 키 = %d, 첫 바이트와 다르다:\n%s\n---\n%s", again.Code, again.Body.String(), first.Body.String())
	}
	if st := state("P"); st != string(model.ItemOpen) {
		t.Fatalf("재기동 뒤 같은 키가 P 를 집었다(%s)", st)
	}
}

// 거절 구성원이 있는 묶음 선점의 200 을 영속 멱등 기록에 남기지 못하면 그 200 을 내보내지 않는다: 응답은 멱등 표에 안 남는 5xx
// (claim_unrecorded - 원문 없이 고정 문구)이고, 구성원 선점은 이미 커밋됐다. 아직 아무 응답도 안 나갔으므로 같은 키의 재시도는 재생이
// 아니라 지금 상태로 다시 판정된다 - 그 사이 자식이 닫혔으면 부모도 집고, 이미 쥔 선두는 재개다.
func TestPartialBundleClaimIsNotSentWhenItCannotBeRecorded(t *testing.T) {
	e := newEnv(t, nil)
	sess := e.openSession("cc-oc-unsealed")
	for _, b := range []map[string]any{{"id": "P"}, {"id": "C", "parent": map[string]any{"item": "P"}}, {"id": "X"}} {
		b["project"], b["session_id"], b["title"], b["body"] = testProject, sess, "t", "b"
		if w := e.write(http.MethodPost, "/api/v1/items", b); w.Code != http.StatusCreated {
			t.Fatalf("등록 %v: %d %s", b["id"], w.Code, w.Body.String())
		}
	}
	state := func(id string) string {
		var st string
		if err := e.st.DB().QueryRow(`SELECT state FROM item WHERE project = $1 AND id = $2`, testProject, id).Scan(&st); err != nil {
			t.Fatal(err)
		}
		return st
	}
	const marker = "fd-test-idem-refused"
	for _, q := range []string{
		`CREATE FUNCTION no_idem_record() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN RAISE EXCEPTION '` + marker + `'; END $$`,
		`CREATE TRIGGER no_idem_record BEFORE INSERT ON idempotency FOR EACH ROW EXECUTE FUNCTION no_idem_record()`,
	} {
		if _, err := e.st.DB().Exec(q); err != nil {
			t.Fatal(err)
		}
	}
	idem := countRowsAPI(t, e, `SELECT count(*) FROM idempotency`)

	bundle := map[string]any{"project": testProject, "session_id": sess, "item_ids": []string{"X", "P"}}
	first := e.do(http.MethodPost, "/api/v1/items/X/claim", bundle, withKey("K-XP-U"))
	if first.Code != http.StatusInternalServerError || errorOf(t, first)["code"] != service.CodePartialClaimUnsealed {
		t.Fatalf("기록 못 한 부분 성공 = %d %s - 200 이 나가면 안 된다", first.Code, first.Body.String())
	}
	if strings.Contains(first.Body.String(), marker) || strings.Contains(first.Body.String(), "idempotency") {
		t.Fatalf("기록 실패의 원문이 응답에 실렸다: %s", first.Body.String())
	}
	if !strings.Contains(e.logs.String(), marker) {
		t.Fatal("기록 실패의 원문이 서버 로그에도 없다")
	}
	if st := state("X"); st != string(model.ItemClaimed) || state("P") != string(model.ItemOpen) ||
		countRowsAPI(t, e, `SELECT count(*) FROM idempotency`) != idem {
		t.Fatalf("X = %s P = %s 멱등 기록 %d → %d - 선점은 커밋되고 기록은 0 이어야 한다", st, state("P"), idem,
			countRowsAPI(t, e, `SELECT count(*) FROM idempotency`))
	}

	if _, err := e.st.DB().Exec(`DROP TRIGGER no_idem_record ON idempotency`); err != nil {
		t.Fatal(err)
	}
	if err := e.st.SetItemState(t.Context(), testProject, "C", model.ItemDone, ""); err != nil {
		t.Fatal(err)
	}
	again := e.do(http.MethodPost, "/api/v1/items/X/claim", bundle, withKey("K-XP-U"))
	body := decodeBody(t, again)
	if again.Code != http.StatusOK || again.Header().Get("Idempotency-Replayed") == "true" || body["mode"] != string(service.PickResumed) ||
		state("P") != string(model.ItemClaimed) {
		t.Fatalf("같은 키의 재시도 = %d (재생 %q, P = %s) %s - 재생이 아니라 지금 상태로 다시 판정해야 한다", again.Code,
			again.Header().Get("Idempotency-Replayed"), state("P"), again.Body.String())
	}
	// 구성원 칸 mode 가 새 선점과 재개를 가른다(섞인 판의 반납 안내가 새로 집은 것에만 명령을 낸다): P 는 이번에 새로 집혔다.
	members, _ := body["bundle"].(map[string]any)["members"].([]any)
	if len(members) != 1 || members[0].(map[string]any)["mode"] != string(service.PickClaimed) {
		t.Fatalf("구성원 = %v, 원하는 것 P 하나 · mode claimed", members)
	}
	// 같은 묶음을 다시 집으면 구성원도 재개다(mode resumed - 이미 쥐던 것에 반납 명령을 내지 않게).
	third := decodeBody(t, e.write(http.MethodPost, "/api/v1/items/X/claim", bundle))
	members, _ = third["bundle"].(map[string]any)["members"].([]any)
	if len(members) != 1 || members[0].(map[string]any)["mode"] != string(service.PickResumed) {
		t.Fatalf("다시 집은 묶음의 구성원 = %v, 원하는 것 mode resumed", members)
	}
}

// 마지막 자식의 마무리를 같은 키로 다시 보내면 첫 응답(닫을 차례 꼬리 포함)의 재생이고 이벤트 0 이다. 다른 키로 다시 보내면 409
// item_closed 이고 역시 이벤트 0 이다(쓰기 Tx 앞 관문 - 시도 · 실패 이벤트도 안 남긴다).
func TestFinishAgainReplaysTheTailOrRefusesWithoutEvents(t *testing.T) {
	e := newEnv(t, nil)
	sess := e.openSession("cc-oc-again")
	for _, b := range []map[string]any{{"id": "P"}, {"id": "C", "parent": map[string]any{"item": "P"}}} {
		b["project"], b["session_id"], b["title"], b["body"] = testProject, sess, "t", "b"
		if w := e.write(http.MethodPost, "/api/v1/items", b); w.Code != http.StatusCreated {
			t.Fatalf("등록 %v: %d %s", b["id"], w.Code, w.Body.String())
		}
	}
	if w := e.write(http.MethodPost, "/api/v1/items/C/claim", map[string]any{"project": testProject, "session_id": sess}); w.Code != http.StatusOK {
		t.Fatalf("선점: %d %s", w.Code, w.Body.String())
	}
	body := map[string]any{"project": testProject, "session_id": sess, "outcome": "done", "title": "끝", "body": "판단 본문"}
	first := e.do(http.MethodPost, "/api/v1/items/C/finish", body, withKey("fin-C"))
	if first.Code != http.StatusOK || !strings.Contains(first.Body.String(), `"parent_turn"`) {
		t.Fatalf("마지막 자식 마무리 = %d %s", first.Code, first.Body.String())
	}
	events := func() int { return countRowsAPI(t, e, `SELECT count(*) FROM event`) }
	before := events()
	again := e.do(http.MethodPost, "/api/v1/items/C/finish", body, withKey("fin-C"))
	if again.Code != http.StatusOK || again.Body.String() != first.Body.String() || events() != before {
		t.Fatalf("같은 키 = %d (이벤트 %d → %d):\n%s", again.Code, before, events(), again.Body.String())
	}
	other := e.do(http.MethodPost, "/api/v1/items/C/finish", body, withKey("fin-C-2"))
	if other.Code != http.StatusConflict || errorOf(t, other)["code"] != "item_closed" || events() != before {
		t.Fatalf("다른 키 = %d (이벤트 %d → %d) %s", other.Code, before, events(), other.Body.String())
	}
}

func countRowsAPI(t *testing.T, e *env, q string) int {
	t.Helper()
	var n int
	if err := e.st.DB().QueryRow(q).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}
