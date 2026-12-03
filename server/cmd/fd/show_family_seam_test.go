package main

import (
	"context"
	"fmt"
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

// 긴 제목 자식이 가족 칸으로 응답을 부풀려 CLI 가 부모 본문까지 못 읽는 일이 없다: 350 KiB 제목 자식 50개(전문이면 응답이 클라이언트의 읽기
// 상한 16 MiB 를 넘는다)여도 서버가 가족 제목을 잘라 보내므로 `fd show` 가 본문 · 셈 · 자식 줄을 낸다.
func TestShowCLIReadsBodyDespiteHugeChildTitles(t *testing.T) {
	h := newHarness(t)
	if code, out := h.run("", "add", "--id", "root", "--title", "뿌리", "--body", "뿌리 본문 끝까지 읽힘"); code != 0 {
		t.Fatalf("전제 구성 실패 — add root rc=%d:\n%s", code, out)
	}
	c := context.Background()
	for i := 0; i < 50; i++ {
		if code, out := h.run("", "add", "--id", fmt.Sprintf("k%02d", i), "--title", "자식", "--body", "본문", "--parent", "root"); code != 0 {
			t.Fatalf("전제 구성 실패 — add k%02d rc=%d:\n%s", i, code, out)
		}
	}
	if _, err := h.st.DB().ExecContext(c, `UPDATE item SET title = repeat('x', 350 * 1024) WHERE project = $1 AND parent_id = 'root'`,
		h.project); err != nil {
		t.Fatalf("전제 구성 실패 — 긴 제목: %v", err)
	}
	code, out := h.run("", "show", "root")
	if code != 0 {
		t.Fatalf("show root rc=%d:\n%.2000s", code, out)
	}
	mustContain(t, "긴 제목 자식의 부모 show", out, "뿌리 본문 끝까지 읽힘", "자식 50/50 열림 · 닫힘 0", "  - k00 (프로젝트 "+h.project+") — open · xxx")
}
