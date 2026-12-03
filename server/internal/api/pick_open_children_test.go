package api

import (
	"net/http"
	"strings"
	"testing"

	"github.com/kweiza/flightdeck/internal/model"
	"github.com/kweiza/flightdeck/internal/service"
)

// 열린 자식이 있는 부모의 선점 거절(Q8)의 HTTP 몫: 409 open_children(message 에 상세, guidance 에 자식 명령), 멱등 표에 안 남아 자식이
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

func countRowsAPI(t *testing.T, e *env, q string) int {
	t.Helper()
	var n int
	if err := e.st.DB().QueryRow(q).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}
