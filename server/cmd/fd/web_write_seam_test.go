package main

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"net/url"
	"strings"
	"testing"

	"github.com/kweiza/flightdeck/internal/api"
	"github.com/kweiza/flightdeck/internal/model"
	"github.com/kweiza/flightdeck/internal/screen"
)

// 서버 보드의 회수 셋(선점 회수 · 줄 행 회수 · 항목 폐기)이 **조립된 서버에서** 실제로 통하는가.
//
// ★ 화면 쓰기 시험이 게이트 사슬 밖의 처리기를 직접 누르면 사슬(인증 · 출처 · 멱등 키 요구 · 재생)이 버튼을 죽여도 초록이다 - 옛
// 대시보드의 폼 버튼 둘이 그렇게 죽은 채로 전 스위트가 초록이었다. 여기서는 조립 서버가 화면 데이터로 낸 값으로 **브라우저가 짓는
// 본문 그대로**(보드 스크립트 순수 덩이의 claimTarget · laneTarget · dropTarget 과 같은 칸) 보내고, 브라우저가 싣는 머리만 싣는다.

// boardGet 은 화면 데이터 하나를 읽어 v 로 푼다(화면의 getJSON 과 같은 요청 - 쿠키 · 같은 출처 fetch).
func boardGet(t *testing.T, h *harness, path string, v any) {
	t.Helper()
	res, err := h.srv.Client().Get(h.srv.URL + "/" + path)
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	body, _ := io.ReadAll(res.Body)
	if res.StatusCode != http.StatusOK {
		t.Fatalf("GET %s = %d: %s", path, res.StatusCode, clip(string(body), 3000))
	}
	if err := json.Unmarshal(body, v); err != nil {
		t.Fatalf("GET %s 를 못 풀었다: %v\n%s", path, err, clip(string(body), 3000))
	}
}

// boardWrite 는 화면의 write() 가 보내는 요청 하나다 - JSON 본문 · ui- 멱등 키 · 같은 출처 머리. headers 가 있으면 출처 머리를 그것으로 바꾼다.
func boardWrite(t *testing.T, h *harness, path string, body any, key string, headers map[string]string) (int, string) {
	t.Helper()
	raw, err := json.Marshal(body)
	if err != nil {
		t.Fatal(err)
	}
	req, _ := http.NewRequest(http.MethodPost, h.srv.URL+"/"+path, bytes.NewReader(raw))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Idempotency-Key", key)
	if headers == nil {
		headers = map[string]string{"Origin": h.srv.URL, "Sec-Fetch-Site": "same-origin"}
	}
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	res, err := h.srv.Client().Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	got, _ := io.ReadAll(res.Body)
	return res.StatusCode, string(got)
}

// progressSeen 은 진행 화면이 회수 대상을 묶는 데 쓰는 칸만이다.
type progressSeen struct {
	Claims []struct {
		Item   string `json:"item"`
		Holder string `json:"holder"`
		Since  string `json:"since"`
	} `json:"claims"`
	Lane *struct {
		Resources []struct {
			Holder *struct {
				SessionID string `json:"session_id"`
			} `json:"holder"`
			Entries []struct {
				RowID     int64  `json:"row_id"`
				SessionID string `json:"session_id"`
			} `json:"entries"`
		} `json:"resources"`
	} `json:"lane"`
}

// TestBoardRecoverWritesGoThroughTheAssembledServer - 진행 화면이 그린 값으로 보낸 회수 셋을 조립 서버가 받아들이고(200) 원장이 그만큼
// 바뀐다. 옛 대시보드 주소는 보드의 진행 화면으로 넘어가고, 지운 폼 경로는 더는 없다.
func TestBoardRecoverWritesGoThroughTheAssembledServer(t *testing.T) {
	h := newHarness(t)

	const item = "victim-item"
	if code, out := h.run("", "add", "--id", item, "--title", "회수 대상", "--body", "조립 서버 쓰기 시험의 대상이다"); code != 0 {
		t.Fatalf("항목 추가 실패(code=%d): %s", code, out)
	}
	if code, out := h.run("", "pick", item); code != 0 {
		t.Fatalf("선점 실패(code=%d): %s", code, out)
	}
	// 레인에 한 명 세워 줄 회수가 실제 대상을 갖게 한다.
	if code, out := h.run("", "land"); code != 0 {
		t.Fatalf("줄 서기 실패(code=%d): %s", code, out)
	}

	q := "?project=" + url.QueryEscape(h.project)
	var v progressSeen
	boardGet(t, h, "ui/progress.json"+q, &v)
	if len(v.Claims) != 1 || v.Claims[0].Item != item || v.Lane == nil || len(v.Lane.Resources) != 1 || len(v.Lane.Resources[0].Entries) != 1 {
		t.Fatalf("전제가 깨졌다 - 진행 화면에 선점 하나 · 줄 행 하나가 아니다: %+v", v)
	}
	lane := v.Lane.Resources[0]
	row := lane.Entries[0]
	held := lane.Holder != nil && lane.Holder.SessionID == row.SessionID
	c := v.Claims[0]

	const reason = "조립 서버 쓰기 경로를 재는 시험이다"
	steps := []struct {
		name, path string
		body       map[string]any
	}{
		{"줄 행 회수", "ui/lane-release", map[string]any{"project": h.project, "row": row.RowID, "reason": reason,
			"expected_session": row.SessionID, "expected_held": held}},
		{"선점 회수", "ui/reclaim", map[string]any{"project": h.project, "id": c.Item, "reason": reason,
			"expected_holder": c.Holder, "expected_since": c.Since}},
	}
	for i, s := range steps {
		if code, got := boardWrite(t, h, s.path, s.body, "ui-0000000000000000000000000000000"+string(rune('a'+i)), nil); code != http.StatusOK {
			t.Fatalf("%s: 화면이 짓는 본문 그대로 보냈는데 %d 다 - 200 이어야 한다.\n응답: %s", s.name, code, clip(got, 3000))
		}
	}

	// 폐기는 상세(item.json)의 본 상태를 묶는다 - 회수 뒤라 점유자가 없다.
	var d struct {
		Project string `json:"project"`
		Item    struct {
			State string
		} `json:"item"`
		Claim *struct {
			Holder string `json:"holder"`
		} `json:"claim"`
	}
	boardGet(t, h, "ui/item.json"+q+"&id="+url.QueryEscape(item), &d)
	if d.Item.State != string(model.ItemOpen) || d.Claim != nil {
		t.Fatalf("회수 뒤 상세 = %+v - 열려 있고 점유자가 없어야 한다(선점 회수가 실제로 안 들어갔다)", d)
	}
	if code, got := boardWrite(t, h, "ui/drop", map[string]any{"project": h.project, "id": item, "reason": reason,
		"expected_state": d.Item.State, "expected_holder": ""}, "ui-0000000000000000000000000000000z", nil); code != http.StatusOK {
		t.Fatalf("항목 폐기: %d - 200 이어야 한다.\n응답: %s", code, clip(got, 3000))
	}
	if it := h.item(item); it.State != model.ItemDropped {
		t.Fatalf("폐기 뒤 항목 상태가 %q 다 - dropped 여야 한다", it.State)
	}

	// 옛 주소: /dashboard 는 진행 화면으로 넘기고, 지운 폼 경로는 없다(게이트를 지난 뒤의 404 - 쓰기 0).
	cli := h.srv.Client()
	cli.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	// 화면은 탑재(/fd-<포트>-<꼬리>/) 아래다 - 탑재 밖의 옛 주소는 먼저 탑재 안으로 303 이다(api 의 mount.go).
	su, _ := url.Parse(h.srv.URL)
	res, err := cli.Get(h.srv.URL + "/" + api.MountName(su.Host, "http", testBoardMount.Key) + screen.DashboardPath + q)
	if err != nil {
		t.Fatal(err)
	}
	res.Body.Close()
	if loc := res.Header.Get("Location"); res.StatusCode != http.StatusSeeOther || !strings.Contains(loc, "page=progress") {
		t.Errorf("옛 대시보드 주소 = %d %q - 진행 화면으로 303 이어야 한다", res.StatusCode, loc)
	}
	for _, gone := range []string{"/actions/reclaim", "/actions/drop", "/actions/lane-release"} {
		req, _ := http.NewRequest(http.MethodPost, h.srv.URL+gone+"?key=web"+strings.ReplaceAll(gone, "/", ":")+":1", strings.NewReader("project="+url.QueryEscape(h.project)))
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		req.Header.Set("Origin", h.srv.URL)
		req.Header.Set("Sec-Fetch-Site", "same-origin")
		res, err := cli.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		res.Body.Close()
		if res.StatusCode != http.StatusNotFound {
			t.Errorf("지운 폼 경로 %s = %d - 404 여야 한다", gone, res.StatusCode)
		}
	}
}

// TestScreenWriteFromAnotherSiteIsRefused - 화면 쓰기의 출처 대조. 공격자는 경로 · 칸 이름 · 키 모양을 다 안다(공개돼 있다) - 막는 것은
// 출처 머리 대조 하나다. 단정의 좌표계는 상태코드가 아니라 **서버가 실제로 갖게 된 것**이다(403 인데 폐기가 들어갔으면 위 단정은 아무것도
// 안 지킨 것이다).
func TestScreenWriteFromAnotherSiteIsRefused(t *testing.T) {
	h := newHarness(t)

	const item = "csrf-victim"
	if code, out := h.run("", "add", "--id", item, "--title", "외부 출처 시험 대상",
		"--body", "이 항목이 외부 사이트에서 폐기되면 안 된다"); code != 0 {
		t.Fatalf("항목 추가 실패(code=%d): %s", code, out)
	}
	body := map[string]any{"project": h.project, "id": item, "reason": "외부 사이트가 낸 폐기다", "expected_state": "open", "expected_holder": ""}

	for i, c := range []struct {
		name    string
		headers map[string]string
	}{
		{"다른 출처가 밝혀진 경우", map[string]string{"Origin": "https://evil.example", "Sec-Fetch-Site": "cross-site"}},
		{"Origin 만 다른 경우", map[string]string{"Origin": "https://evil.example"}},
		{"출처를 아예 안 밝힌 경우", map[string]string{}},
	} {
		t.Run(c.name, func(t *testing.T) {
			if code, got := boardWrite(t, h, "ui/drop", body, "ui-0000000000000000000000000000000"+string(rune('a'+i)), c.headers); code != http.StatusForbidden {
				t.Errorf("외부 출처 쓰기가 %d 다 - 403 이어야 한다.\n응답: %s", code, clip(got, 3000))
			}
		})
	}
	if it := h.item(item); it.State != model.ItemOpen {
		t.Fatalf("외부 출처 요청 뒤 항목 상태가 %q 다 - open 이어야 한다. 폐기가 실제로 들어갔다", it.State)
	}
}
