package main

import (
	"context"
	"testing"

	"github.com/kweiza/flightdeck/internal/model"
)

// `fd show` 의 가족 줄이 실물 서버(REST)를 왕복해 화면까지 온다: 부모 카드는 자식 n/m 과 목록, 자식 카드는 부모 한 줄.
func TestShowCLIFamilyLines(t *testing.T) {
	h := newHarness(t)
	add := func(args ...string) {
		t.Helper()
		if code, out := h.run("", append([]string{"add", "--title", "제목", "--body", "본문"}, args...)...); code != 0 {
			t.Fatalf("전제 구성 실패 — add %v rc=%d:\n%s", args, code, out)
		}
	}
	add("--id", "root")
	add("--id", "k1", "--parent", "root")
	add("--id", "k2", "--parent", "root")
	if err := h.st.SetItemState(context.Background(), h.project, "k1", model.ItemDone, ""); err != nil {
		t.Fatalf("전제 구성 실패 — 자식 닫기: %v", err)
	}

	code, out := h.run("", "show", "root")
	if code != 0 {
		t.Fatalf("show root rc=%d:\n%s", code, out)
	}
	mustContain(t, "부모 카드 show", out, "자식 1/2 열림 · 닫힘 1", "  - k1 (프로젝트 "+h.project+") — done · 제목",
		"  - k2 (프로젝트 "+h.project+") — open · 제목")

	code, out = h.run("", "show", "k2")
	if code != 0 {
		t.Fatalf("show k2 rc=%d:\n%s", code, out)
	}
	mustContain(t, "자식 카드 show", out, "부모: root (프로젝트 "+h.project+") — open · 제목")
}
