package main

import (
	"slices"
	"strings"
	"testing"

	"github.com/kweiza/flightdeck/internal/judge"
	"github.com/kweiza/flightdeck/internal/model"
	"github.com/kweiza/flightdeck/internal/service"
)

// 섞인 판의 부모 선점: 판정은 **그 선점 응답**의 pick_open_children 표지로 한다(따로 /healthz 를 읽지 않는다). 표지를 낸 응답에는
// 경고가 없고, 표지가 없으면(옛 판) 선점은 그대로 서되 맨 앞에 「자식이 열린 부모가 집혔을 수 있다」와 새로 집은 선두의 그 하나만 놓는
// 명령이 붙는다. 옛 서버의 묶음 구성원은 새로 집었는지 가를 칸이 없어 명령 대신 안내 한 줄이다. 그 명령을 셸로 나눠 그대로 치면 그
// 항목만 놓이고, 같은 세션이 쥔 다른 항목은 그대로다.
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
	if len(leaves) != 1 || !strings.HasPrefix(leaves[0], "fd pick b --project "+r.h.project+" ") ||
		!strings.Contains(out, "묶음 구성원 1건은 이 응답이 새로 집었는지 이미 쥐고 있었는지 가르지 않는다") {
		t.Fatalf("반납 명령 = %q (새로 집은 선두 b 하나 · 가를 수 없는 구성원 x 는 안내만):\n%s", leaves, out)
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

// 형제 선점의 처방이 내는 leave 명령(judge.SiblingClaimGuidance · judge.UndisclosedSiblingGuidance 의 leave)도 셸을 지나 실제 파서
// (parsePickArgs)에 그 항목 · 그 프로젝트 · 반납 사유 그대로 선다. 파서가 그대로 못 읽는 꼴(`-` 로 시작 · 앞뒤 공백 · 빈 프로젝트 · 제어
// 문자)이면 명령 줄을 내지 않는다 - `-x` 는 깃발로, 다듬어진 --project 는 다른 프로젝트로 읽힌다.
func TestSiblingLeaveCommandRoundTripsThroughTheParser(t *testing.T) {
	guidances := func(ref model.ItemRef) map[string]string {
		return map[string]string{"형제 pick 거절": judge.SiblingClaimGuidance(ref.Project, ref.Item),
			"대화를 안 밝힌 형제 leave": judge.UndisclosedSiblingGuidance(judge.CloseLeave, ref.Project, ref.Item)}
	}
	for _, ref := range []model.ItemRef{
		{Project: "p q", Item: "it's"}, {Project: "한글", Item: "a=b"}, {Project: "p", Item: "x-1"}, {Project: "p", Item: "a b"},
	} {
		for name, g := range guidances(ref) {
			_, rest, ok := strings.Cut(g, "`fd pick ")
			cmd, _, closed := strings.Cut(rest, "`")
			if !ok || !closed {
				t.Fatalf("%s %q: 처방에 leave 명령이 없다: %q", name, ref, g)
			}
			w := shellWords(t, "fd pick "+cmd)
			pa, why, rc := parsePickArgs(w[1:])
			if w[0] != "pick" || rc != 0 || !slices.Equal(pa.ids, []string{ref.Item}) || pa.project != ref.Project || !pa.leaving || pa.leave != "사유" {
				t.Fatalf("%s: %s → %q → %+v (%s, %d)", name, cmd, w, pa, why, rc)
			}
		}
	}
	for _, ref := range []model.ItemRef{{Project: "p", Item: "-x"}, {Project: "p", Item: " x"}, {Project: "-p", Item: "x"},
		{Project: "p ", Item: "x"}, {Project: "", Item: "x"}, {Project: "p", Item: "x\ny"}} {
		for name, g := range guidances(ref) {
			if strings.Contains(g, "fd pick") {
				t.Errorf("%s %q: 파서가 그대로 못 읽는 값에 명령이 섰다: %q", name, ref, g)
			}
		}
	}
}

// 반납 명령은 새로 집은 것에만 선다: 이미 쥐던 선두(재개) · 재개 구성원(mode resumed)에는 명령도 안내도 없고, 새로 집은 구성원(mode
// claimed)에는 명령, mode 칸이 없는 구성원에는 명령 없이 안내 한 줄이다. 아무것도 새로 집지 않은 재개만인 응답에는 경고 자체가 없다.
func TestPickCaveatLeavesOnlyWhatThisCallClaimed(t *testing.T) {
	member := func(id string, mode service.PickMode) service.BundleMember {
		return service.BundleMember{Item: model.Item{Project: "p", ID: id}, Claimed: true, Mode: mode}
	}
	res := service.PickResult{Mode: service.PickResumed, Item: &model.Item{Project: "p", ID: "lead"},
		Bundle: &service.BundleInfo{Members: []service.BundleMember{member("held", service.PickResumed), member("new", service.PickClaimed),
			member("old", ""), {Item: model.Item{Project: "p", ID: "refused"}, Rejection: &model.Rejection{Item: "refused"}}}}}
	got := pickServerCaveat(res, "p")
	var leaves []string
	for _, l := range strings.Split(got, "\n") {
		if l = strings.TrimSpace(l); strings.HasPrefix(l, "fd pick ") {
			leaves = append(leaves, l)
		}
	}
	if len(leaves) != 1 || !strings.HasPrefix(leaves[0], "fd pick new --project p ") || !strings.Contains(got, "묶음 구성원 1건은") {
		t.Fatalf("경고 = %q - 새로 집은 구성원 new 하나만 명령, 칸 없는 old 는 안내", got)
	}
	resumedOnly := service.PickResult{Mode: service.PickResumed, Item: &model.Item{Project: "p", ID: "lead"},
		Bundle: &service.BundleInfo{Members: []service.BundleMember{member("held", service.PickResumed)}}}
	if got := pickServerCaveat(resumedOnly, "p"); got != "" {
		t.Fatalf("재개만인 응답의 경고 = %q - 새로 집은 것이 없으면 없다", got)
	}
}

// pickClaimedOf 는 ref 하나를 새로 집은 옛 판의 선점 응답(표지 없음)이다.
func pickClaimedOf(ref model.ItemRef) service.PickResult {
	return service.PickResult{Mode: service.PickClaimed, Item: &model.Item{Project: ref.Project, ID: ref.Item}}
}
