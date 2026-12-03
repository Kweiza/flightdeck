package main

import (
	"slices"
	"strings"
	"testing"

	"github.com/kweiza/flightdeck/internal/judge"
	"github.com/kweiza/flightdeck/internal/model"
	"github.com/kweiza/flightdeck/internal/service"
)

// 섞인 판의 부모 선점(결정 3): 판정은 **그 선점 응답**의 pick_open_children 표지로 한다(따로 /healthz 를 읽지 않는다). 표지를 낸 응답에는
// 경고가 없고, 표지가 없으면(옛 판) 선점은 그대로 서되 맨 앞에 「자식이 열린 부모가 집혔을 수 있다」와 쥔 항목마다 그 하나만 놓는 명령이
// 붙는다. 그 명령을 셸로 나눠 그대로 치면 그 항목만 놓이고, 같은 세션이 쥔 다른 항목은 그대로다.
func TestPickCLICaveatsWhenTheClaimReplyLacksTheMarker(t *testing.T) {
	r := newAddParentRig(t)
	for _, id := range []string{"a", "b", "x"} {
		if code, out := r.add("--id", id); code != 0 {
			t.Fatalf("add %s rc=%d:\n%s", id, code, out)
		}
	}
	r.set("")
	code, out := r.h.run("", "pick", "a")
	if code != 0 || !strings.Contains(out, "선점") || strings.Contains(out, pickCaveatLine) {
		t.Fatalf("표지를 낸 서버의 pick rc=%d:\n%s", code, out)
	}
	if n := r.hit("GET /healthz"); n != 0 {
		t.Fatalf("선점 뒤 /healthz 를 %d 번 읽었다 - 판정은 선점 응답의 표지다", n)
	}

	r.set("oldpick")
	code, out = r.h.run("", "pick", "b", "x")
	if first, _, _ := strings.Cut(strings.TrimSpace(out), "\n"); code != 0 || !strings.Contains(first, pickCaveatLine) {
		t.Fatalf("옛 판 묶음 pick rc=%d:\n%s", code, out)
	}
	var leaves []string
	for _, l := range strings.Split(out, "\n") {
		if l = strings.TrimSpace(l); strings.HasPrefix(l, "fd pick ") && strings.Contains(l, "--leave") {
			leaves = append(leaves, l)
		}
	}
	if len(leaves) != 2 || !strings.HasPrefix(leaves[0], "fd pick b --project "+r.h.project+" ") ||
		!strings.HasPrefix(leaves[1], "fd pick x --project "+r.h.project+" ") {
		t.Fatalf("반납 명령 = %q:\n%s", leaves, out)
	}
	w := shellWords(t, leaves[0])
	pa, why, rc := parsePickArgs(w[1:])
	if rc != 0 || !slices.Equal(pa.ids, []string{"b"}) || pa.project != r.h.project || !pa.leaving || pa.leave != pickCaveatLeaveReason {
		t.Fatalf("파서 왕복 = %+v (%s, %d)", pa, why, rc)
	}
	r.set("")
	if code, out := r.h.run("", w...); code != 0 {
		t.Fatalf("반납 명령 rc=%d:\n%s", code, out)
	}
	for id, want := range map[string]string{"a": "claimed", "b": "open", "x": "claimed"} {
		var st string
		if err := r.h.st.DB().QueryRow(`SELECT state FROM item WHERE project = $1 AND id = $2`, r.h.project, id).Scan(&st); err != nil {
			t.Fatal(err)
		}
		if st != want {
			t.Fatalf("반납 뒤 %s = %s, 원하는 것 %s (그 항목 하나만 놓아야 한다)", id, st, want)
		}
	}
}

// 반납 명령에 끼우는 id · 프로젝트가 따옴표 · 공백 · 한글 · `=` 를 품어도 셸을 지나 실제 파서(parsePickArgs)에 그 글자 그대로 선다.
// 파서가 그대로 못 읽는 꼴(`-` 로 시작 · 앞뒤 공백)은 명령을 내지 않는다(judge.PickCommand).
func TestPickLeaveCommandRoundTripsThroughTheParser(t *testing.T) {
	for _, ref := range []model.ItemRef{
		{Project: "p q", Item: "it's"}, {Project: "한글", Item: "a=b"}, {Project: "p", Item: "x-1"}, {Project: "p", Item: "a b"},
	} {
		cmd, ok := judge.PickCommand(ref, "--leave 'r'")
		if !ok {
			t.Fatalf("%q 에 명령이 없다", ref)
		}
		w := shellWords(t, cmd)
		pa, why, rc := parsePickArgs(w[1:])
		if w[0] != "pick" || rc != 0 || !slices.Equal(pa.ids, []string{ref.Item}) || pa.project != ref.Project || pa.leave != "r" {
			t.Fatalf("%s → %q → %+v (%s, %d)", cmd, w, pa, why, rc)
		}
	}
	for _, ref := range []model.ItemRef{{Project: "p", Item: "-x"}, {Project: "p", Item: " x"}, {Project: "-p", Item: "x"}} {
		if got := pickServerCaveat(pickClaimedOf(ref), ref.Project); strings.Contains(got, "fd pick") || !strings.Contains(got, pickCaveatLine) {
			t.Fatalf("%q 의 경고 = %q", ref, got)
		}
	}
}

// pickClaimedOf 는 ref 하나를 새로 집은 옛 판의 선점 응답(표지 없음)이다.
func pickClaimedOf(ref model.ItemRef) service.PickResult {
	return service.PickResult{Mode: service.PickClaimed, Item: &model.Item{Project: ref.Project, ID: ref.Item}}
}
