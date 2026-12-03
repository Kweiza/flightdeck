package main

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/kweiza/flightdeck/internal/model"
	"github.com/kweiza/flightdeck/internal/service"
)

// CLI fd pick · fd amend 의 꼬리도 MCP 와 같은 함수(mcpsrv.PickOverlapTail · AmendOverlapTail)와 같은 렌더로 겹침과 같은 일의 갈래 표지를
// 낸다: 다른 기기의 조정 세션이 부모 P 를 쥐었을 때 자식 C1 을 집으면 그 겹침이 그대로 나고 줄 끝에 「부모 P 의 자식 C1」이 붙는다.
// amend 는 본문의 수 한 줄이 가리키는 쌍 · 표지를 꼬리에 실제로 낸다.
func TestCLIPickAndAmendTailCarryTheSameWorkNote(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	if code, out := h.run("", "open"); code != 0 {
		t.Fatalf("세션 열기 실패(%d):\n%s", code, out)
	}
	if err := h.st.UpsertMachine(ctx, model.Machine{ID: "m-other", Hostname: "other-host"}); err != nil {
		t.Fatal(err)
	}
	coord, _, err := h.st.OpenSession(ctx, h.project, "m-other", "/wt-other", "cc-other", "조정", time.Now())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := h.svc.AddItem(ctx, service.AddItemInput{Project: h.project, ID: "P", Title: "부모", Body: "b", Paths: []string{"src/"}}); err != nil {
		t.Fatal(err)
	}
	if _, err := h.svc.Pick(ctx, service.PickInput{Project: h.project, SessionID: coord.ID, ItemID: "P"}); err != nil {
		t.Fatal(err)
	}
	if _, err := h.svc.AddItem(ctx, service.AddItemInput{Project: h.project, ID: "C1", Title: "자식", Body: "b", Paths: []string{"src/a.go"},
		Parent: &model.ItemRef{Item: "P"}}); err != nil {
		t.Fatal(err)
	}

	const head = "겹침 1건 (거르지 않고 알린다 · 상대 규모 큰 순) - 그중 같은 일의 갈래 1건("
	const note = "[같은 일의 갈래: 부모 P 의 자식 C1]"
	code, out := h.run("", "pick", "C1")
	if code != 0 || !strings.Contains(out, head) || !strings.Contains(out, note) || strings.Contains(out, "경로 축을 읽지 않았다") {
		t.Fatalf("fd pick(%d) 꼬리에 겹침 · 표지가 없다:\n%s", code, out)
	}
	code, out = h.run("", "amend", "C1", "--path", "src/a.go", "--path", "src/b.go", "--reason", "범위 넓힘")
	if code != 0 || !strings.Contains(out, "겹침 중 같은 일의 갈래 1건(") || !strings.Contains(out, head) || !strings.Contains(out, note) {
		t.Fatalf("fd amend(%d) 본문 · 꼬리에 표지가 없다:\n%s", code, out)
	}
}
