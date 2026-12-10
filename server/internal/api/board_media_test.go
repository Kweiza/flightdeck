package api

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/kweiza/flightdeck/internal/auth"
	"github.com/kweiza/flightdeck/internal/blob"
	"github.com/kweiza/flightdeck/internal/model"
	"github.com/kweiza/flightdeck/internal/service"
	"github.com/kweiza/flightdeck/internal/store"
)

// 보드 첨부 보기: 카드 상세(ui/item.json)의 media 가 줄 갈래(att · 참조 없음 · 옛 경로 · 못 올림)를 내고, 칸반(ui/board.json)의 thumbs 가
// 그 카드가 참조한 그림만 낸다. 같은 카드를 보는 두 사람은 같은 media 를 받는다(뷰어 축이 아니다).
func TestBoardMediaAndThumbs(t *testing.T) {
	e := newAttEnv(t, blob.DefaultLimits)
	e.seedProject(t)
	png := pngBody(5000, 7)
	sha := hexSHA(png)
	if resp, out := e.put(t, e.tokA, png); resp.StatusCode != http.StatusCreated {
		t.Fatalf("PUT %d %s", resp.StatusCode, out)
	}
	vid := append(mp4Head(), make([]byte, 2000)...)
	if resp, out := e.put(t, e.tokA, vid); resp.StatusCode != http.StatusCreated {
		t.Fatalf("PUT 영상 %d %s", resp.StatusCode, out)
	}
	ghost := strings.Repeat("b", 64)
	ctx := auth.WithPrincipal(context.Background(), auth.Principal{Kind: auth.KindDevice, AccountID: e.accA, MachineID: "m-a"})
	body := "그림: att:sha256:" + sha + " 화면.png\n그림: att:sha256:" + ghost + " 없음.png\n그림: att:sha256:" + hexSHA(vid) + " 영상인데그림줄.mp4\n그림: /tmp/old/a.png\n파일: (못 올림: big.zip, 상한 초과)"
	if err := e.st.AddItem(ctx, model.Item{Project: testProject, ID: "med", Title: "med", Body: body, Paths: []string{"x/"}}); err != nil {
		t.Fatal(err)
	}
	media := func(web reqOpt) []service.KanbanMedia {
		w := e.do(http.MethodGet, "/ui/item.json?project="+testProject+"&id=med", nil, web)
		var v struct{ Media []service.KanbanMedia }
		if w.Code != http.StatusOK || json.Unmarshal(w.Body.Bytes(), &v) != nil {
			t.Fatalf("item.json %d %s", w.Code, w.Body.String())
		}
		return v.Media
	}
	got := media(e.webSession(e.accA))
	want := []struct{ state, class, name string }{
		{"att", "image", "화면.png"}, {service.MediaUnreferenced, "", "없음.png"}, {"att", "video", "영상인데그림줄.mp4"}, {"legacy", "", ""}, {"failed", "", "big.zip"},
	}
	if len(got) != len(want) {
		t.Fatalf("media %+v", got)
	}
	for i, w := range want {
		if got[i].State != w.state || string(got[i].Class) != w.class || (w.name != "" && got[i].Name != w.name) {
			t.Errorf("media[%d] = %+v, want %+v", i, got[i], w)
		}
	}
	if got[0].Size != int64(len(png)) || got[0].Mime != "image/png" {
		t.Errorf("att 줄의 저장 사실 = %+v", got[0])
	}
	// 옛 경로 · 못 올림 줄은 밑이름과 소유자 말 한 줄만 싣는다(경로 · 기기 쪽 사유는 화면에 안 나간다).
	if got[3].Name != "a.png" || got[3].Text != "그림이 서버에 없다 · a.png" {
		t.Errorf("옛 경로 줄 = %+v", got[3])
	}
	if got[4].Name != "big.zip" || got[4].Text != "파일을 못 가져왔다 · big.zip" {
		t.Errorf("못 올림 줄 = %+v", got[4])
	}
	// 첨부 줄은 「첨부」 절에만 그려진다 - 규약 줄뿐인 본문의 나머지(body_rest)는 비어 본문 절이 같은 실패를 또 말하지 않는다.
	if w := e.do(http.MethodGet, "/ui/item.json?project="+testProject+"&id=med", nil, e.webSession(e.accA)); !strings.Contains(w.Body.String(), `"body_rest":""`) {
		t.Errorf("규약 줄뿐인 본문의 body_rest 가 비지 않았다: %s", w.Body.String())
	}
	if other := media(e.webSession("b")); len(other) != len(got) || other[0] != got[0] || other[1] != got[1] {
		t.Errorf("두 사람이 다른 media 를 받았다: %+v / %+v", got, other)
	}
	w := e.do(http.MethodGet, "/ui/board.json?project="+testProject, nil, e.webSession(e.accA))
	var b struct {
		Cards []struct {
			ID     string
			Thumbs []service.KanbanMedia
		}
	}
	if w.Code != http.StatusOK || json.Unmarshal(w.Body.Bytes(), &b) != nil {
		t.Fatalf("board.json %d", w.Code)
	}
	found := false
	for _, c := range b.Cards {
		if c.ID == "med" {
			found = true
			if len(c.Thumbs) != 1 || c.Thumbs[0].SHA != sha {
				t.Errorf("썸네일 = %+v (참조 있고 바이트가 그림인 것 하나여야)", c.Thumbs)
			}
		}
	}
	if !found {
		t.Fatal("칸반에 카드가 없다")
	}
}

// backfill 목록은 열린 · 선점된 항목 가운데 옛 경로 줄이 있는 것만, 본문 해시 · 본문을 쓴 주체와 함께 쪽 단위로 낸다(읽기 - 쓰기 0). 없는
// 프로젝트는 404 다(빈 목록으로 접지 않는다).
func TestLegacyItemsRoute(t *testing.T) {
	e := newEnv(t, nil)
	sess := e.openSession("cc-1")
	e.addItemIn(t, testProject, sess, "old", map[string]any{"body": "그림: ~/shots/a.png"})
	e.addItemIn(t, testProject, sess, "new", map[string]any{"body": "그림: att:sha256:" + strings.Repeat("c", 64)})
	e.addItemIn(t, testProject, sess, "shut", map[string]any{"body": "영상: /tmp/v.mp4"})
	if _, err := e.st.DB().Exec(`UPDATE item SET state = 'done' WHERE project = $1 AND id = 'shut'`, testProject); err != nil {
		t.Fatal(err)
	}
	writes := func() (n [4]int64) {
		if err := e.st.DB().QueryRow(`SELECT (SELECT count(*) FROM event), (SELECT count(*) FROM item_revision), (SELECT count(*) FROM session),
			(SELECT count(*) FROM item)`).Scan(&n[0], &n[1], &n[2], &n[3]); err != nil {
			t.Fatal(err)
		}
		return n
	}
	before := writes()
	w := e.do(http.MethodGet, "/api/v1/attachments/legacy/items?project="+testProject, nil)
	var got service.LegacyItems
	if w.Code != http.StatusOK || json.Unmarshal(w.Body.Bytes(), &got) != nil {
		t.Fatalf("legacy %d %s", w.Code, w.Body.String())
	}
	if len(got.Items) != 1 || got.Items[0].ID != "old" || got.Items[0].BodySHA256 != store.BodyDigest("그림: ~/shots/a.png") ||
		len(got.Items[0].Writers) != 1 || got.Next != "" {
		t.Fatalf("legacy 목록 = %+v", got)
	}
	if w.Header().Get(HeaderAttachments) != "1" {
		t.Error("첨부 능력 머리가 없다")
	}
	if after := writes(); after != before {
		t.Fatalf("읽기가 썼다: 이벤트 · 개정 · 세션 · 항목 %v → %v", before, after)
	}
	if w := e.do(http.MethodGet, "/api/v1/attachments/legacy/items?project=no-such-project", nil); w.Code != http.StatusNotFound ||
		strings.Contains(w.Body.String(), "no_route") {
		t.Fatalf("없는 프로젝트 %d %s", w.Code, w.Body.String())
	}
}

// 목록은 쪽 바이트 상한에서 끊고 next 커서로 이어 읽는다 - 쪽을 다 이으면 빠짐 · 겹침 없이 전부다.
func TestLegacyItemsPages(t *testing.T) {
	e := newEnv(t, nil)
	sess := e.openSession("cc-1")
	fill := strings.Repeat("가", 300000) // 90만 바이트 - 다섯이면 쪽 상한(4 MiB)을 넘는다
	want := []string{}
	for i := 0; i < 6; i++ {
		id := "big-" + string(rune('a'+i))
		e.addItemIn(t, testProject, sess, id, map[string]any{"body": "파일: /tmp/x.log\n" + fill})
		want = append(want, id)
	}
	var ids []string
	after, pages := "", 0
	for {
		q := "/api/v1/attachments/legacy/items?project=" + testProject
		if after != "" {
			q += "&after=" + after
		}
		w := e.do(http.MethodGet, q, nil)
		var page service.LegacyItems
		if w.Code != http.StatusOK || json.Unmarshal(w.Body.Bytes(), &page) != nil {
			t.Fatalf("쪽 %d: %d", pages, w.Code)
		}
		pages++
		for _, it := range page.Items {
			ids = append(ids, it.ID)
		}
		if page.Next == "" {
			break
		}
		if w.Body.Len() > 8<<20 || pages > 5 {
			t.Fatalf("쪽이 끊기지 않는다(%d 바이트, %d 쪽)", w.Body.Len(), pages)
		}
		after = page.Next
	}
	if pages < 2 || strings.Join(ids, ",") != strings.Join(want, ",") {
		t.Fatalf("쪽 %d, 항목 %v", pages, ids)
	}
}

// 조건부 개정은 전용 경로다: 기대가 어긋나면 409 와 그 코드이고 본문이 그대로, 기대 해시가 없거나 꼴이 틀리면 400, 맞으면 고친다.
func TestConditionalAmendRoute(t *testing.T) {
	e := newEnv(t, nil)
	sess := e.openSession("cc-1")
	e.addItemIn(t, testProject, sess, "c1", nil)
	// 조건부 개정은 첨부 줄 값 치환만 받는다(board.MediaOnlyRewrite) - 이관 전 경로 줄을 가진 본문을 원장에 직접 둔다.
	const orig, moved = "c1 본문\n그림: /x/a.png", "c1 본문\n그림: (못 올림: a.png, 허용 밖)"
	if _, err := e.st.DB().Exec(`UPDATE item SET body = $1 WHERE project = $2 AND id = 'c1'`, orig, testProject); err != nil {
		t.Fatal(err)
	}
	post := func(body map[string]any) *httptest.ResponseRecorder {
		return e.write(http.MethodPost, "/api/v1/items/c1/amend/conditional", body)
	}
	base := func(sha string) map[string]any {
		return map[string]any{"project": testProject, "session_id": sess, "body": moved, "reason": "r", "expected_body_sha256": sha}
	}
	if w := post(base(store.BodyDigest("다른 본문"))); w.Code != http.StatusConflict || !strings.Contains(w.Body.String(), store.AmendBodyChanged) {
		t.Fatalf("해시 다름 %d %s", w.Code, w.Body.String())
	}
	for _, b := range []map[string]any{base(""), base("ABC"), {"project": testProject, "session_id": sess, "reason": "r",
		"expected_body_sha256": store.BodyDigest(orig)}} {
		if w := post(b); w.Code != http.StatusBadRequest {
			t.Fatalf("조건 없는 요청 %v → %d %s", b, w.Code, w.Body.String())
		}
	}
	if _, err := e.st.DB().Exec(`UPDATE item SET state = 'done' WHERE project = $1 AND id = 'c1'`, testProject); err != nil {
		t.Fatal(err)
	}
	if w := post(base(store.BodyDigest(orig))); w.Code != http.StatusConflict || !strings.Contains(w.Body.String(), store.AmendItemClosed) {
		t.Fatalf("닫힘 %d %s", w.Code, w.Body.String())
	}
	it, err := e.st.GetItem(context.Background(), testProject, "c1")
	if err != nil || it.Body != orig {
		t.Fatalf("본문이 바뀌었다: %+v %v", it, err)
	}
	if _, err := e.st.DB().Exec(`UPDATE item SET state = 'open' WHERE project = $1 AND id = 'c1'`, testProject); err != nil {
		t.Fatal(err)
	}
	// 첨부 값 치환 밖을 바꾼 본문은 열림 · 해시를 지난 뒤 400 이고 본문이 그대로다.
	over := base(store.BodyDigest(orig))
	over["body"] = moved + "\n덧붙임"
	if w := post(over); w.Code != http.StatusBadRequest || !strings.Contains(w.Body.String(), "backfill_not_media_only") {
		t.Fatalf("첨부 밖 바꿈 %d %s", w.Code, w.Body.String())
	}
	if it, _ := e.st.GetItem(context.Background(), testProject, "c1"); it.Body != orig {
		t.Fatalf("거절인데 본문이 바뀌었다: %q", it.Body)
	}
	if w := post(base(store.BodyDigest(orig))); w.Code != http.StatusOK {
		t.Fatalf("조건 맞음 %d %s", w.Code, w.Body.String())
	}
	if it, _ := e.st.GetItem(context.Background(), testProject, "c1"); it.Body != moved {
		t.Fatalf("조건이 맞았는데 안 고쳤다: %q", it.Body)
	}
}
