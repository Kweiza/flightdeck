package api

import (
	"fmt"
	"net/http"
	"slices"
	"sort"
	"strings"
	"testing"

	"github.com/kweiza/flightdeck/internal/authzaudit"
	"github.com/kweiza/flightdeck/internal/board"
	"github.com/kweiza/flightdeck/internal/judge"
	"github.com/kweiza/flightdeck/internal/model"
)

// ringEntrances 는 원장 알림(store 의 Tx.Notify)에 닿는 처리기 전부다 - 호출 그래프 감사가 이 표와 양쪽으로 맞댄다. 참은 /api/v1 쓰기다
// (머리 Fd-Ring 이 ledger 거나 없으면 ledger, 그 밖 값(outside 포함)이면 처리기 전 400). 거짓은 서버 보드 쓰기다(늘 ledger - 원장이 계획하고 fd agent 가
// 울린다). 새 처리기가 알림에 닿으면 감사가 빨개진다 - 그 처리기가 누구의 발송인지 정해 이 표에 올린다.
var ringEntrances = map[string]bool{
	"POST /api/v1/items":                  true, // 세션 없는 새 카드
	"POST /api/v1/items/card":             true, // 세션 없는 새 카드(카드 칸)
	"POST /api/v1/items/{id}/finish/card": true, // 마지막 자식의 닫을 차례(후속 카드 칸)
	"POST /api/v1/items/{id}/act":         true,
	"POST /api/v1/items/{id}/assign":      true,
	"POST /api/v1/judgments":              true, // 사람 노트 꼴
	"POST /api/v1/items/{id}/finish":      true, // 마지막 자식의 닫을 차례
	"POST /ui/act":                        false,
	"POST /ui/add":                        false,
	"POST /ui/assign":                     false,
	"POST /ui/drop":                       false, // 마지막 자식 폐기 → 부모의 닫을 차례
	"POST /api/v1/handoffs":               true,  // 넘김 노트의 댓글 알림
	"POST /ui/handoff":                    false,
}

// ringEntrancePath 는 표의 패턴을 실제 요청 경로로 편다({id} 자리는 아무 카드).
func ringEntrancePath(pat string) (method, path string) {
	method, path, _ = strings.Cut(pat, " ")
	return method, strings.ReplaceAll(path, "{id}", "w1")
}

// notificationsAfter 는 번호 after 뒤에 생긴 알림 행(카드 · 종류 · 발송 표지)이다.
func (e *env) notificationsAfter(after string) []string {
	got := e.rawCell(`SELECT coalesce(string_agg(item_id || ' ' || kind || ' ' || ring_by, ',' ORDER BY id), '') FROM notification WHERE id > ` + after)
	if got == "" {
		return nil
	}
	return strings.Split(got, ",")
}

// lastNotification 은 지금 가장 큰 알림 번호다(없으면 0).
func (e *env) lastNotification() string {
	return e.rawCell(`SELECT coalesce(max(id), 0) FROM notification`)
}

// ringFire 는 입구 하나를 한 번 부른다 - ring 은 실을 표지 머리(없으면 빈 목록)다. 알림이 걸릴 카드와 종류를 낸다.
type ringFire struct {
	prep func(t *testing.T, n int)
	fire func(t *testing.T, n int, ring []reqOpt) (item, kind string)
}

// TestRingEntryHandlers 는 원장 발송 표지가 입구에서 정해져 알림 행까지 가는지 잰다(전환 뒤 행렬): 입구 표 × 표지(REST 는 머리 ledger · 없음
// 둘 다 ledger - 머리 없이 쓰던 옛 보드를 걷었다, 서버 보드는 늘 ledger), 그 밖 머리(outside 포함)는 처리기 전 400 bad_ring 에 쓰기 0, 서버 보드의 마지막 자식 폐기는 부모 알림 1 · 같은 요청 재생과
// 다시 폐기는 0, 그리고 표 밖 처리기가 알림에 닿지 않는지(호출 그래프 감사).
func TestRingEntryHandlers(t *testing.T) {
	t.Run("호출 그래프 감사", func(t *testing.T) {
		reach := func(except ...string) map[string]string {
			g := apiGraphOver(t, func(root string) (*authzaudit.Store, error) {
				return authzaudit.LoadStoreReaching(root, "Notify", except...)
			})
			routes, err := g.RouteHandlers("s.routes")
			if err != nil {
				t.Fatal(err)
			}
			for pat := range ringEntrances {
				if _, ok := routes[pat]; !ok {
					t.Errorf("입구 표의 %s 가 라우터에 없다", pat)
				}
			}
			out := map[string]string{}
			for pat, h := range routes {
				if path := g.ReachesWrite(h); path != nil {
					out[pat] = strings.Join(path, " → ")
				}
			}
			return out
		}
		// 상태 쓰기(SetItemState)는 닫는 갈래가 CloseItem → 닫을 차례 → 알림으로 잇지만, 운영 호출부는 선점(ClaimItem 이 claimed 로)
		// 하나뿐이다(넘겨받기도 같은 선점 함수다) - 이름으로 잇는 그래프에서 그것을 끊고 잰 것이 입구 표와 같아야 한다. 끊어서 빠진 처리기는 ringStaticOnly 와 같아야 하고
		// (늘면 새 길이 그 끊음 뒤에 숨는다), 선점이 알림을 안 쓰는 것은 아래 마무리 갈래의 준비가 잰다.
		ringStaticOnly := []string{"GET /api/v1/items/next", "POST /api/v1/items/{id}/claim", "POST /api/v1/items/{id}/take"}
		cut, full := reach("SetItemState"), reach()
		for pat, path := range cut {
			if _, ok := ringEntrances[pat]; !ok {
				t.Errorf("%s 가 원장 알림에 닿는데(%s) 입구 표에 없다 - 누구의 발송인지 정해 표에 올려라", pat, path)
			}
		}
		for pat := range ringEntrances {
			if _, ok := cut[pat]; !ok {
				t.Errorf("입구 표의 %s 가 원장 알림에 안 닿는다 - 표에서 지워라(또는 감사의 길 찾기가 무너졌다)", pat)
			}
		}
		var only []string
		for pat := range full {
			if _, ok := cut[pat]; !ok {
				only = append(only, pat)
			}
		}
		sort.Strings(only)
		if !slices.Equal(only, ringStaticOnly) {
			t.Errorf("상태 쓰기를 끊어 빠진 처리기 %v - %v 여야 한다(선점 길만 그 끊음에 기댄다)", only, ringStaticOnly)
		}
	})

	t.Run("판정 표", func(t *testing.T) {
		for pat, rest := range ringEntrances {
			method, path := ringEntrancePath(pat)
			for _, header := range []string{"", model.RingLedger} {
				if got, err := judge.RingByEntry(method, path, header); err != nil || got != model.RingLedger {
					t.Errorf("%s · 머리 %q = %q, %v - ledger 여야 한다", pat, header, got, err)
				}
			}
			if _, err := judge.RingByEntry(method, path, model.RingOutside); rest && err == nil {
				t.Errorf("%s · 머리 outside 를 받았다 - 울리지 않게 하는 값은 없다(400 bad_ring)", pat)
			}
		}
	})

	u := newUIEnv(t)
	admWeb := u.webSession(u.adminID)
	add := func(t *testing.T, id string) {
		t.Helper()
		u.okBody(t, u.write(http.MethodPost, "/api/v1/items", map[string]any{"project": testProject, "id": id, "title": id, "body": "b"}, u.adm), "카드 "+id)
	}
	// family 는 부모 하나와 자식 하나를 만들어 묶는다 - 자식이 닫히면 부모가 닫을 차례를 받는다.
	family := func(t *testing.T, par, kid string) {
		t.Helper()
		add(t, par)
		add(t, kid)
		u.rawExec(`UPDATE item SET parent_id = ` + sqlLit(par) + ` WHERE project = ` + sqlLit(testProject) + ` AND id = ` + sqlLit(kid))
	}

	t.Run("모르는 머리는 처리기 전 400", func(t *testing.T) {
		twice := func(r *http.Request) {
			r.Header.Add(model.HeaderRing, model.RingLedger)
			r.Header.Add(model.HeaderRing, model.RingLedger)
		}
		before := u.ledgerPrint()
		keys := u.rawCell(`SELECT count(*) FROM idempotency`)
		for pat, rest := range ringEntrances {
			if !rest {
				continue
			}
			method, path := ringEntrancePath(pat)
			for _, bad := range []struct {
				name string
				opt  reqOpt
			}{{"outside", withHeader(model.HeaderRing, model.RingOutside)}, {"대문자", withHeader(model.HeaderRing, "Ledger")}, {"두 번", twice}} {
				w := u.write(method, path, map[string]any{"project": testProject, "id": "ring-bad", "title": "t", "body": "b"}, u.alice, bad.opt)
				wantErr(t, pat+" · "+bad.name, w, http.StatusBadRequest, model.CodeBadRing)
			}
		}
		if ch := businessChange(before, u.ledgerPrint()); len(ch) != 0 || u.rawCell(`SELECT count(*) FROM idempotency`) != keys {
			t.Fatalf("bad_ring 뒤 바뀐 표 %v - 처리기 · 멱등 기록 전에 거절해야 한다", ch)
		}
	})

	// handoffPrep 은 넘길 카드(머리 갈래마다 새 카드 - 같은 카드를 다시 넘기면 unchanged 라 노트가 없다)를 만들고(알림은 그 앞에서 난다)
	// 그 카드 id 와 넘기는 본문을 handoffItem · handoffs 에 둔다(uiEnv.handoffReady).
	handoffs, handoffItem := map[string]map[string]any{}, map[string]string{}
	handoffPrep := func(base string) func(*testing.T, int) {
		return func(t *testing.T, n int) {
			id := fmt.Sprintf("%s-%d", base, n)
			handoffItem[base], handoffs[base] = id, u.handoffReady(t, id)
		}
	}
	fires := map[string]ringFire{
		"POST /api/v1/handoffs": {prep: handoffPrep("ring-hand-api"), fire: func(t *testing.T, n int, ring []reqOpt) (string, string) {
			u.okBody(t, u.write(http.MethodPost, "/api/v1/handoffs", handoffs["ring-hand-api"], append([]reqOpt{u.adm}, ring...)...), "넘기기")
			return handoffItem["ring-hand-api"], judge.NotifyComment
		}},
		"POST /ui/handoff": {prep: handoffPrep("ring-hand-ui"), fire: func(t *testing.T, n int, _ []reqOpt) (string, string) {
			u.okBody(t, u.write(http.MethodPost, "/ui/handoff", handoffs["ring-hand-ui"], uiOpt(admWeb)...), "보드 넘기기")
			return handoffItem["ring-hand-ui"], judge.NotifyComment
		}},
		"POST /api/v1/items": {fire: func(t *testing.T, n int, ring []reqOpt) (string, string) {
			id := fmt.Sprintf("ring-add-%d", n)
			u.okBody(t, u.write(http.MethodPost, "/api/v1/items", map[string]any{"project": testProject, "id": id, "title": id, "body": "b"},
				append([]reqOpt{u.alice}, ring...)...), "새 카드")
			return id, judge.NotifyAdd
		}},
		"POST /api/v1/items/card": {fire: func(t *testing.T, n int, ring []reqOpt) (string, string) {
			id := fmt.Sprintf("ring-addcard-%d", n)
			u.okBody(t, u.write(http.MethodPost, "/api/v1/items/card", map[string]any{"project": testProject, "id": id, "title": id, "body": "b",
				"lines": map[string]any{"human": []string{"본다"}}}, append([]reqOpt{u.alice}, ring...)...), "새 카드(칸)")
			return id, judge.NotifyAdd
		}},
		"POST /api/v1/items/{id}/act": {fire: func(t *testing.T, n int, ring []reqOpt) (string, string) {
			u.okBody(t, u.write(http.MethodPost, "/api/v1/items/w1/act", map[string]any{"project": testProject, "action": "note",
				"text": fmt.Sprintf("댓글 %d", n)}, append([]reqOpt{u.alice}, ring...)...), "댓글")
			return "w1", judge.NotifyComment
		}},
		"POST /api/v1/items/{id}/assign": {fire: func(t *testing.T, n int, ring []reqOpt) (string, string) {
			u.okBody(t, u.write(http.MethodPost, "/api/v1/items/w1/assign", map[string]any{"project": testProject,
				"login": []string{"bob", "alice"}[n%2]}, append([]reqOpt{u.adm}, ring...)...), "담당자")
			return "w1", judge.NotifyAssign
		}},
		"POST /api/v1/judgments": {fire: func(t *testing.T, n int, ring []reqOpt) (string, string) {
			w := u.write(http.MethodPost, "/api/v1/judgments", map[string]any{"project": testProject, "kind": "decision", "item_id": "w1",
				"title": board.NoteTitle(board.CommentTitle), "body": fmt.Sprintf("세션 없는 사람 댓글 %d", n)}, append([]reqOpt{u.alice}, ring...)...)
			if w.Code != http.StatusCreated && w.Code != http.StatusOK {
				t.Fatalf("판단 노트 = %d %s", w.Code, w.Body.String())
			}
			return "w1", judge.NotifyComment
		}},
		"POST /api/v1/items/{id}/finish": {
			prep: func(t *testing.T, n int) {
				par, kid := fmt.Sprintf("ring-par-%d", n), fmt.Sprintf("ring-kid-%d", n)
				family(t, par, kid)
				mark := u.lastNotification()
				u.okBody(t, u.write(http.MethodPost, "/api/v1/items/"+kid+"/claim", map[string]any{"project": testProject, "session_id": u.admSess}, u.adm), "선점")
				if got := u.notificationsAfter(mark); len(got) != 0 {
					t.Fatalf("선점이 알림 %v 를 썼다 - 호출 그래프 감사가 선점 길을 끊고 잰 전제가 깨졌다", got)
				}
			},
			fire: func(t *testing.T, n int, ring []reqOpt) (string, string) {
				par, kid := fmt.Sprintf("ring-par-%d", n), fmt.Sprintf("ring-kid-%d", n)
				u.okBody(t, u.write(http.MethodPost, "/api/v1/items/"+kid+"/finish", map[string]any{"project": testProject, "session_id": u.admSess,
					"outcome": "done", "title": "닫음", "body": "닫는다. 기각한 것 없음, 안 한 것 없음"}, append([]reqOpt{u.adm}, ring...)...), "마무리")
				return par, judge.NotifyChildrenClosed
			},
		},
		"POST /api/v1/items/{id}/finish/card": {
			prep: func(t *testing.T, n int) {
				par, kid := fmt.Sprintf("ring-cpar-%d", n), fmt.Sprintf("ring-ckid-%d", n)
				family(t, par, kid)
				u.okBody(t, u.write(http.MethodPost, "/api/v1/items/"+kid+"/claim", map[string]any{"project": testProject, "session_id": u.admSess}, u.adm), "선점")
			},
			fire: func(t *testing.T, n int, ring []reqOpt) (string, string) {
				par, kid := fmt.Sprintf("ring-cpar-%d", n), fmt.Sprintf("ring-ckid-%d", n)
				u.okBody(t, u.write(http.MethodPost, "/api/v1/items/"+kid+"/finish/card", map[string]any{"project": testProject, "session_id": u.admSess,
					"outcome": "done", "title": "닫음", "body": "닫는다. 기각한 것 없음, 안 한 것 없음",
					// 칸 경로는 칸이 하나 이상이라야 한다(card_fields_missing). 후속이 부모(par)를 기다리게 해(after) 부모 판정이 건너뛰므로 par 의 열린
					// 자식이 늘지 않는다 - 이 마무리가 마지막 자식을 닫는다.
					"followups": []map[string]any{{"id": kid + "-fu", "title": "후속", "after": []map[string]any{{"item": par}},
						"lines": map[string]any{"human": []string{"확인"}}}}}, append([]reqOpt{u.adm}, ring...)...), "마무리(칸)")
				return par, judge.NotifyChildrenClosed
			},
		},
		"POST /ui/act": {fire: func(t *testing.T, n int, _ []reqOpt) (string, string) {
			u.okBody(t, u.write(http.MethodPost, "/ui/act", map[string]any{"project": testProject, "id": "w1", "action": "note",
				"text": fmt.Sprintf("보드 댓글 %d", n)}, uiOpt(u.aliceWeb)...), "보드 댓글")
			return "w1", judge.NotifyComment
		}},
		"POST /ui/add": {fire: func(t *testing.T, n int, _ []reqOpt) (string, string) {
			w := u.write(http.MethodPost, "/ui/add", map[string]any{"project": testProject, "title": fmt.Sprintf("보드에서 맡김 %d", n), "body": ""},
				uiOpt(u.aliceWeb)...)
			if w.Code != http.StatusCreated {
				t.Fatalf("보드 새 카드 = %d %s", w.Code, w.Body.String())
			}
			id, _ := decodeBody(t, w)["item"].(map[string]any)["ID"].(string)
			return id, judge.NotifyAsk
		}},
		"POST /ui/assign": {fire: func(t *testing.T, n int, _ []reqOpt) (string, string) {
			u.okBody(t, u.write(http.MethodPost, "/ui/assign", map[string]any{"project": testProject, "id": "h2", "login": "bob"}, uiOpt(admWeb)...),
				"보드 담당자")
			return "h2", judge.NotifyAssign
		}},
		"POST /ui/drop": {
			prep: func(t *testing.T, n int) { family(t, "ring-dpar", "ring-dkid") },
			fire: func(t *testing.T, n int, _ []reqOpt) (string, string) {
				body := dropSeen(t, u.env, testProject, "ring-dkid", admWeb)
				body["project"], body["id"], body["reason"] = testProject, "ring-dkid", "마지막 자식을 버린다"
				first := u.do(http.MethodPost, "/ui/drop", body, append(uiOpt(admWeb), withKey("ring-drop-1"))...)
				if first.Code != http.StatusOK {
					t.Fatalf("보드 폐기 = %d %s", first.Code, first.Body.String())
				}
				// 같은 요청 재생과 이미 폐기된 카드 다시 폐기는 알림을 더 쓰지 않는다(바깥의 「새 알림 정확히 하나」가 잰다).
				replay := u.do(http.MethodPost, "/ui/drop", body, append(uiOpt(admWeb), withKey("ring-drop-1"))...)
				if replay.Code != http.StatusOK || replay.Header().Get("Idempotency-Replayed") != "true" {
					t.Errorf("같은 키 재생 = %d · 재생 머리 %q %s", replay.Code, replay.Header().Get("Idempotency-Replayed"), replay.Body.String())
				}
				// 다른 키로 같은 본(open)을 다시 보내면 본 상태가 지금(dropped)과 달라 쓰기 0 이다.
				wantErr(t, "다시 폐기", u.do(http.MethodPost, "/ui/drop", body, append(uiOpt(admWeb), withKey("ring-drop-2"))...),
					http.StatusConflict, "item_changed")
				return "ring-dpar", judge.NotifyChildrenClosed
			},
		},
	}
	pats := make([]string, 0, len(ringEntrances))
	for pat := range ringEntrances {
		pats = append(pats, pat)
		if _, ok := fires[pat]; !ok {
			t.Fatalf("입구 %s 를 부르는 길이 시험에 없다", pat)
		}
	}
	sort.Strings(pats)
	for _, pat := range pats {
		cases := []struct {
			ring []reqOpt
			want string
		}{{nil, model.RingLedger}}
		if ringEntrances[pat] {
			cases = []struct {
				ring []reqOpt
				want string
			}{{[]reqOpt{ringLedger()}, model.RingLedger}, {nil, model.RingLedger}}
		}
		for n, c := range cases {
			t.Run(fmt.Sprintf("%s · 머리 %d개", pat, len(c.ring)), func(t *testing.T) {
				f := fires[pat]
				if f.prep != nil {
					f.prep(t, n)
				}
				mark := u.lastNotification()
				item, kind := f.fire(t, n, c.ring)
				if got, want := u.notificationsAfter(mark), []string{item + " " + kind + " " + c.want}; !slices.Equal(got, want) {
					t.Fatalf("새 알림 %v - %v 여야 한다", got, want)
				}
			})
		}
	}
}
