package api

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"

	"github.com/kweiza/flightdeck/internal/judge"
)

// addParentCounts 는 add 거절이 건드릴 수 있는 원장 자리 넷의 행 수다(항목 · 선행 · 이벤트 · 멱등).
func (e *env) addParentCounts() [4]int {
	e.t.Helper()
	var out [4]int
	for i, q := range []string{
		`SELECT count(*) FROM item`, `SELECT count(*) FROM item_after`,
		`SELECT count(*) FROM event`, `SELECT count(*) FROM idempotency`,
	} {
		if err := e.st.DB().QueryRow(q).Scan(&out[i]); err != nil {
			e.t.Fatalf("%s: %v", q, err)
		}
	}
	return out
}

func addBody(id string, parent map[string]any, after ...map[string]any) map[string]any {
	b := map[string]any{"project": testProject, "id": id, "title": id + " 제목", "body": id + " 본문"}
	if parent != nil {
		b["parent"] = parent
	}
	if len(after) > 0 {
		b["after"] = after
	}
	return b
}

// 없는 부모로 add 하면 404 parent_missing 이고 원장 변화가 0 이다: 항목 · 선행 · 이벤트(item.add 예약 · item.add.fail 계측 포함) ·
// 멱등 행 각각. 부모 카드를 만든 뒤 **같은 키 · 같은 본문**으로 다시 보내면 옛 404 가 재생되지 않고 201 로 선다(부모 칸 · 이벤트 하나).
func TestAddWithMissingParentWritesNothingAndSameKeyLaterSucceeds(t *testing.T) {
	e := newEnv(t, nil)
	e.openSession("cc-1") // 프로젝트 등록
	body := addBody("kid", map[string]any{"item": "mom"}, map[string]any{"item": "dep"})
	before := e.addParentCounts()
	w := e.do(http.MethodPost, "/api/v1/items", body, withKey("add-kid-1"))
	if w.Code != http.StatusNotFound || errorOf(t, w)["code"] != judge.CodeParentMissing {
		t.Fatalf("없는 부모: %d %s", w.Code, w.Body.String())
	}
	if after := e.addParentCounts(); after != before {
		t.Fatalf("거절한 add 가 원장을 바꿨다(항목 · 선행 · 이벤트 · 멱등): %v → %v", before, after)
	}
	// 대조: 부모 아닌 거절(빈 제목 - 꼴 400)은 멱등 행을 남긴다 - 위 단정이 멱등 표를 실제로 재고 있다.
	w = e.do(http.MethodPost, "/api/v1/items", map[string]any{"project": testProject, "id": "x", "title": " ", "body": "b"}, withKey("add-x"))
	if w.Code != http.StatusBadRequest {
		t.Fatalf("대조 400: %d %s", w.Code, w.Body.String())
	}
	if got := e.addParentCounts(); got[3] != before[3]+1 {
		t.Fatalf("대조 400 뒤 멱등 행 %d → %d(하나 늘어야 한다 - 0 이면 위 단정이 헛돈다)", before[3], got[3])
	}

	e.okBody(t, e.write(http.MethodPost, "/api/v1/items", addBody("mom", nil)), "부모 만들기")
	w = e.do(http.MethodPost, "/api/v1/items", body, withKey("add-kid-1"))
	if w.Code != http.StatusCreated || w.Header().Get("Idempotency-Replayed") == "true" {
		t.Fatalf("부모를 만든 뒤 같은 키: %d replayed=%q %s", w.Code, w.Header().Get("Idempotency-Replayed"), w.Body.String())
	}
	var res struct {
		Item struct {
			ID     string
			Parent *struct{ Project, Item string }
		} `json:"item"`
		Flattened json.RawMessage `json:"parent_flattened_from"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &res); err != nil {
		t.Fatal(err)
	}
	if res.Item.Parent == nil || res.Item.Parent.Item != "mom" || res.Item.Parent.Project != testProject || res.Flattened != nil {
		t.Fatalf("응답 부모: %s", w.Body.String())
	}
	var n int
	if err := e.st.DB().QueryRow(`SELECT count(*) FROM event WHERE kind = 'item.parent'`).Scan(&n); err != nil || n != 1 {
		t.Fatalf("item.parent 이벤트 %d(%v) - 하나여야 한다", n, err)
	}
	// 같은 키를 또 보내면 이제는 첫 성공의 재생이다(새 항목 · 이벤트 0).
	again := e.do(http.MethodPost, "/api/v1/items", body, withKey("add-kid-1"))
	if again.Code != http.StatusCreated || again.Header().Get("Idempotency-Replayed") != "true" {
		t.Fatalf("성공 뒤 같은 키: %d replayed=%q", again.Code, again.Header().Get("Idempotency-Replayed"))
	}
}

// 부모 판정 거절은 모두 쓰기 0 이고 표의 코드다. 같은 요청의 after 가 **펴진 최종 부모**면 child_after_parent, 펴기 전 부모(형제)를
// 선행으로 거는 것은 받는다. 펴지면 응답 최상위 parent_flattened_from 이 요청한 부모다.
func TestAddParentRefusalsAndFlatteningOverHTTP(t *testing.T) {
	e := newEnv(t, nil)
	e.openSession("cc-1")
	e.openSessionWith("cc-2", map[string]any{"project": "zz", "machine_id": "m2"})
	for _, id := range []string{"root", "mid"} {
		e.okBody(t, e.write(http.MethodPost, "/api/v1/items", addBody(id, nil)), id)
	}
	e.okBody(t, e.write(http.MethodPost, "/api/v1/items", addBody("mid2", map[string]any{"item": "root"})), "mid2")
	far := addBody("far", nil)
	far["project"] = "zz" // 명부 밖 다른 프로젝트(이 원장에는 워크스페이스가 없다)
	e.okBody(t, e.write(http.MethodPost, "/api/v1/items", far), "far")
	// 낡은 참조: 아직 없는 좌표 cp/ghost 를 가리키는 행 - ghost 를 만들면 그 순간 자식이 생긴다.
	if _, err := e.st.DB().Exec(`UPDATE item SET parent_id = 'ghost' WHERE project = $1 AND id = 'mid'`, testProject); err != nil {
		t.Fatal(err)
	}
	cases := []struct {
		name string
		body map[string]any
		code string
		st   int
	}{
		{"자기 자신(아직 없다)", addBody("self", map[string]any{"item": "self"}), judge.CodeParentMissing, 404},
		{"없는 프로젝트", addBody("o", map[string]any{"item": "root", "project": "nowhere"}), judge.CodeParentMissing, 404},
		{"워크스페이스 밖", addBody("o2", map[string]any{"item": "far", "project": "zz"}), judge.CodeParentOutside, 400},
		{"펴진 최종 부모를 선행으로", addBody("k1", map[string]any{"item": "mid2"}, map[string]any{"item": "root"}), judge.CodeChildAfterParent, 409},
		{"최종 부모를 선행으로(프로젝트 명시)", addBody("k2", map[string]any{"item": "root"}, map[string]any{"item": "root", "project": testProject}), judge.CodeChildAfterParent, 409},
		{"자식이 생기는 좌표", addBody("ghost", map[string]any{"item": "root"}), judge.CodeChildHasChildren, 409},
	}
	for _, c := range cases {
		before := e.addParentCounts()
		w := e.write(http.MethodPost, "/api/v1/items", c.body)
		if w.Code != c.st || errorOf(t, w)["code"] != c.code {
			t.Fatalf("%s: %d %s(%d %s 여야 한다)", c.name, w.Code, w.Body.String(), c.st, c.code)
		}
		if after := e.addParentCounts(); after != before {
			t.Fatalf("%s: 원장 변화 %v → %v", c.name, before, after)
		}
	}
	// 꼴 거절(400 refused): 빈 item · 공백 품은 id. 다듬지 않는다.
	for _, p := range []map[string]any{{"item": ""}, {"item": " root"}, {"project": testProject}} {
		if w := e.write(http.MethodPost, "/api/v1/items", addBody("bad", p)); w.Code != http.StatusBadRequest || errorOf(t, w)["code"] != "refused" {
			t.Fatalf("꼴 거절 %v: %d %s", p, w.Code, w.Body.String())
		}
	}

	// 형제 선행은 받는다: mid2 밑으로 펴져 root 의 자식이 되고, 선행 mid2 는 형제다.
	w := e.write(http.MethodPost, "/api/v1/items", addBody("sib", map[string]any{"item": "mid2"}, map[string]any{"item": "mid2"}))
	if w.Code != http.StatusCreated {
		t.Fatalf("형제 선행: %d %s", w.Code, w.Body.String())
	}
	body := w.Body.String()
	for _, want := range []string{`"Parent":{"project":"cp","item":"root"}`, `"parent_flattened_from":{"project":"cp","item":"mid2"}`} {
		if !strings.Contains(body, want) {
			t.Fatalf("펴진 응답에 %s 가 없다: %s", want, body)
		}
	}
	var payload string
	if err := e.st.DB().QueryRow(`SELECT payload FROM event WHERE kind = 'item.add' AND payload LIKE '%"sib"%'`).Scan(&payload); err != nil ||
		!strings.Contains(payload, `"parent":{"project":"cp","item":"root"}`) {
		t.Fatalf("item.add payload 의 부모: %q %v", payload, err)
	}
	// 부모 없는 등록의 응답에는 새 칸이 없다(바이트가 이 칸 전과 같다).
	if w := e.write(http.MethodPost, "/api/v1/items", addBody("plain", nil)); strings.Contains(w.Body.String(), "parent") ||
		strings.Contains(w.Body.String(), "Parent") {
		t.Fatalf("부모 없는 등록 응답에 부모 칸: %s", w.Body.String())
	}
}

// /healthz 는 능력 표지 item_parent 를 늘 참으로 낸다(fd 가 부모를 실은 등록 전에 읽는다).
func TestHealthzAdvertisesItemParent(t *testing.T) {
	e := newEnv(t, nil)
	w := e.do(http.MethodGet, "/healthz", nil)
	if v, ok := decodeBody(t, w)["item_parent"].(bool); !ok || !v {
		t.Fatalf("healthz item_parent: %s", w.Body.String())
	}
}

// 부모를 실은 add 가 세션 id 를 **명시했는데 원장에 없으면** 404 이고 원장 변화가 0 이다(항목 · 선행 · 이벤트). 전환 단계 주체(공용
// 토큰 · 무인증)도 같다 - 그 주체는 없는 세션 id 로 부모 없는 add 를 하던 옛 클라이언트가 있어 세션 칸만 비우고 받았는데, 그 빈 값을
// 부모 쓰기에 넘기면 「명시했지만 없음」이 「생략」이 되어 세션 소유 · 범위 관문을 건너뛴다. 부모 없는 add 는 옛 동작 그대로 201 이고,
// 세션을 생략한 부모 add 도 201 이다(세션 없는 쓰기).
func TestAddParentWithNamedButMissingSessionIsNotFound(t *testing.T) {
	for _, mode := range []struct {
		name string
		tune func(*Options)
		auth []reqOpt
	}{
		{"무인증", nil, nil},
		{"공용 토큰", func(o *Options) { o.Token = sharedToken }, []reqOpt{bearer(sharedToken)}},
	} {
		t.Run(mode.name, func(t *testing.T) {
			e := newEnv(t, mode.tune)
			e.openSessionWith("cc-1", nil, mode.auth...)
			e.okBody(t, e.write(http.MethodPost, "/api/v1/items", addBody("mom", nil), mode.auth...), "부모")
			const ghost = "no-such-session"
			withSession := func(b map[string]any, sess string) map[string]any {
				b["session_id"] = sess
				return b
			}
			before := e.addParentCounts()
			w := e.write(http.MethodPost, "/api/v1/items", withSession(addBody("kid", map[string]any{"item": "mom"},
				map[string]any{"item": "mom2"}), ghost), mode.auth...)
			if w.Code != http.StatusNotFound || errorOf(t, w)["code"] != "not_found" || !strings.Contains(w.Body.String(), ghost) {
				t.Fatalf("없는 세션 + parent: %d %s", w.Code, w.Body.String())
			}
			if after := e.addParentCounts(); after[0] != before[0] || after[1] != before[1] || after[2] != before[2] {
				t.Fatalf("거절한 add 가 원장을 바꿨다(항목 · 선행 · 이벤트): %v → %v", before, after)
			}
			// 대조: 부모가 없으면 같은 없는 세션으로도 옛 동작 그대로 201(세션 칸만 빈다).
			if w := e.write(http.MethodPost, "/api/v1/items", withSession(addBody("plain", nil), ghost), mode.auth...); w.Code != http.StatusCreated {
				t.Fatalf("없는 세션 + 부모 없음(옛 동작): %d %s", w.Code, w.Body.String())
			}
			// 대조: 세션을 생략한 부모 add 는 세션 없는 쓰기로 선다.
			if w := e.write(http.MethodPost, "/api/v1/items", addBody("kid", map[string]any{"item": "mom"}), mode.auth...); w.Code != http.StatusCreated {
				t.Fatalf("세션 생략 + parent: %d %s", w.Code, w.Body.String())
			}
		})
	}
}
