package main

import (
	"strings"
	"testing"
)

// 섞인 판의 부모 선점(결정 3): 서버가 pick_open_children 표지를 내면 집은 응답에 경고가 없고, 표지가 없거나(옛 판) 못 읽으면 선점은
// 그대로 서되(쓰기를 막지 않는다) 맨 앞에 「자식이 열린 부모가 집혔을 수 있다」 한 줄이 붙는다. 못 읽은 까닭은 상태 · 알려진 코드만이다.
func TestPickCLICaveatsWhenTheServerDoesNotJudgeOpenChildren(t *testing.T) {
	r := newAddParentRig(t)
	for _, id := range []string{"a", "b", "c"} {
		if code, out := r.add("--id", id); code != 0 {
			t.Fatalf("add %s rc=%d:\n%s", id, code, out)
		}
	}
	for _, c := range []struct {
		mode, item string
		want       []string
	}{
		{"", "a", nil},
		{"oldpick", "b", []string{pickCaveatLine, "pick_open_children 표지를 안 낸다"}},
		{"leak", "c", []string{pickCaveatLine, "/healthz 404 (알려진 코드 없음)"}},
	} {
		r.set(c.mode)
		code, out := r.h.run("", "pick", c.item)
		if code != 0 || !strings.Contains(out, "선점") {
			t.Fatalf("%q 의 pick rc=%d:\n%s", c.mode, code, out)
		}
		if c.want == nil && strings.Contains(out, pickCaveatLine) {
			t.Fatalf("표지를 낸 서버인데 경고가 붙었다:\n%s", out)
		}
		for _, w := range c.want {
			if !strings.Contains(out, w) {
				t.Fatalf("%q: %q 가 없다:\n%s", c.mode, w, out)
			}
		}
		if strings.Contains(out, leakCode) {
			t.Fatalf("되비친 글이 실렸다:\n%s", out)
		}
	}
}
