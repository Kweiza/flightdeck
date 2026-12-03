package web

import (
	"context"
	"net/http"
	"net/url"
	"testing"

	"github.com/kweiza/flightdeck/internal/model"
	"github.com/kweiza/flightdeck/internal/service"
	"github.com/kweiza/flightdeck/internal/store"
)

// C-9: 화면 폐기로 부모의 마지막 열린 자식을 닫으면 닫을 차례 기록(item.children_closed)이 하나, 입구는 web, 세션 칸은 비고, 폐기 판단도
// 하나다. 부모는 열린 채다(화면 폐기에는 세션 꼬리가 없다 - 기록과 보드 칩이 알린다).
func TestDropOfTheLastChildRecordsTheParentTurn(t *testing.T) {
	f := newFixture(t).withRepo("feat")
	f.openSession("cc-1", "트랙2")
	f.addItem("par", "부모", nil, nil)
	if _, err := f.svc.AddItem(context.Background(), service.AddItemInput{Project: testProject, ID: "kid", Title: "자식", Body: "자식 본문",
		Parent: &model.ItemRef{Item: "par"}}); err != nil {
		t.Fatal(err)
	}
	rec := f.post("/actions/drop", url.Values{"project": {testProject}, "item": {"kid"}, "reason": {"필요 없어졌다"}})
	if rec.Code != http.StatusSeeOther {
		t.Fatalf("status = %d\n%s", rec.Code, rec.Body.String())
	}
	var n int
	var via, sess string
	if err := f.st.DB().QueryRow(`SELECT count(*), max(payload::jsonb->>'via'), COALESCE(max(session_id), '') FROM event WHERE kind = $1`,
		store.EventItemChildrenClosed).Scan(&n, &via, &sess); err != nil {
		t.Fatal(err)
	}
	if n != 1 || via != store.CloseViaWeb || sess != "" {
		t.Fatalf("기록 %d · 입구 %q · 세션 %q, 원하는 것 1 · web · 없음", n, via, sess)
	}
	var j int
	if err := f.st.DB().QueryRow(`SELECT count(*) FROM judgment WHERE title = '항목 폐기: kid'`).Scan(&j); err != nil || j != 1 {
		t.Fatalf("폐기 판단 %d %v", j, err)
	}
	if it, err := f.st.GetItem(context.Background(), testProject, "par"); err != nil || it.State != model.ItemOpen {
		t.Fatalf("부모 = %v %v", it.State, err)
	}
}
