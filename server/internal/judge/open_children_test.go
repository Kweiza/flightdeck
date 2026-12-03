package judge

import (
	"slices"
	"strings"
	"testing"

	"github.com/kweiza/flightdeck/internal/model"
)

// 열린 자식 판정(OpenChildrenRejection)의 순수 몫: 열린 자식 0 이면 거절이 없고, 있으면 범위 안 자식의 명령을 인용해 싣고(제어 문자
// 값은 명령 없이 수로), 범위 밖은 수로만 말한다. 긴 id · 공백 든 프로젝트도 명령이 통째로 남는다(Detail 과 따로).
func TestOpenChildrenRejection(t *testing.T) {
	long := strings.Repeat("a", 100)
	c := func(oc model.OpenChildren) Candidate { return Candidate{Item: model.Item{ID: "P"}, OpenChildren: oc} }

	if _, ok := OpenChildrenRejection(c(model.OpenChildren{})); ok {
		t.Fatal("열린 자식 0 인데 거절했다")
	}
	// 범위 밖만 있어도 막는다 - 좌표 없이 수로.
	r, ok := OpenChildrenRejection(c(model.OpenChildren{Total: 2, Hidden: 2}))
	if !ok || len(r.Commands) != 0 || !strings.Contains(r.Detail, "열린 자식 2건") || !strings.Contains(r.Detail, "범위 밖 2건") {
		t.Fatalf("범위 밖만 = %v %+v", ok, r)
	}
	r, ok = OpenChildrenRejection(c(model.OpenChildren{Total: 5, Hidden: 1, Listed: []model.ItemRef{
		{Project: "동 명", Item: long}, {Project: "p", Item: "bad\nid"}, {Project: "p", Item: "c"}}}))
	want := []string{"fd pick " + long + " --project '동 명'", "fd pick c --project p"}
	if !ok || r.Item != "P" || r.Reason != RejectOpenChildren || !slices.Equal(r.Commands, want) {
		t.Fatalf("거절 = %+v (명령 기대 %q)", r, want)
	}
	if !strings.Contains(r.Detail, "명령 없는 범위 안 2건") || !strings.Contains(r.Detail, "범위 밖 1건") || strings.Contains(r.Detail, "fd pick") {
		t.Fatalf("상세 = %q", r.Detail)
	}
}

// 명령에 끼울 값이 파서가 위치 인자 · 그 값으로 못 읽는 꼴이면(`-` 로 시작 · 앞뒤 공백 · 빈 값 · 제어 문자) 명령 줄을 내지 않는다 -
// 인용과 별개다(`'-x'` 도 셸을 지나면 -x 라 파서가 깃발로 읽는다). 열린 자식 거절 · 닫을 차례 꼬리가 같은 함수(PickCommand)를 쓴다.
func TestPickCommandRefusesValuesTheParserCannotReadBack(t *testing.T) {
	for _, bad := range []model.ItemRef{
		{Project: "p", Item: "-x"}, {Project: "p", Item: "--leave"}, {Project: "p", Item: " x"}, {Project: "p", Item: "x "},
		{Project: "p", Item: ""}, {Project: "p", Item: "a\tb"}, {Project: "-p", Item: "x"}, {Project: " p", Item: "x"}, {Project: "", Item: "x"},
	} {
		if cmd, ok := PickCommand(bad); ok || cmd != "" {
			t.Fatalf("%q 에 명령 %q", bad, cmd)
		}
		r, ok := OpenChildrenRejection(Candidate{Item: model.Item{ID: "P"}, OpenChildren: model.OpenChildren{Total: 1, Listed: []model.ItemRef{bad}}})
		if !ok || len(r.Commands) != 0 || !strings.Contains(r.Detail, "명령 없는 범위 안 1건") {
			t.Fatalf("%q 의 거절 = %+v", bad, r)
		}
	}
	if cmd, ok := PickCommand(model.ItemRef{Project: "동 명", Item: "x-1"}, "--leave", "'r'"); !ok || cmd != "fd pick x-1 --project '동 명' --leave 'r'" {
		t.Fatalf("허용 값 = %q %v", cmd, ok)
	}
}

// 추천 축의 순서(④ 선행 → ④b 열린 자식)는 고정이고, 종료 · 선점 축이 먼저 끝내면 열린 자식 축에 안 닿는다. 열린 자식으로 탈락한 부모는
// 묶음에 흡수되지 않는다(흡수는 사유가 전부 after-unmet-item 일 때만).
func TestOpenChildrenAxisOrderAndNoAbsorb(t *testing.T) {
	oc := model.OpenChildren{Total: 1, Listed: []model.ItemRef{{Project: "p", Item: "kid"}}}
	blocked := Candidate{Item: model.Item{ID: "P", State: model.ItemOpen, After: []model.After{{Item: "lead"}}}, OpenChildren: oc}
	in := EligibleInput{Self: "me", Facts: AfterFacts{ItemStates: map[string]model.ItemState{"lead": model.ItemOpen}}}
	rs := rejectionsFor(blocked, in)
	if len(rs) != 2 || rs[0].Reason != AfterUnmetItem || rs[1].Reason != RejectOpenChildren {
		t.Fatalf("축 순서 = %+v", rs)
	}
	for name, c := range map[string]Candidate{
		"닫힘":    {Item: model.Item{ID: "P", State: model.ItemDone}, OpenChildren: oc},
		"남의 선점": {Item: model.Item{ID: "P", State: model.ItemClaimed}, ClaimedBy: "other", OpenChildren: oc},
		"내 선점":  {Item: model.Item{ID: "P", State: model.ItemClaimed}, ClaimedBy: "me", OpenChildren: oc},
	} {
		if rs := rejectionsFor(c, in); len(rs) != 1 || rs[0].Reason == RejectOpenChildren {
			t.Fatalf("%s: %+v", name, rs)
		}
	}

	// 선두 lead 의 선행 대기만 있는 부모도 열린 자식이 있으면 흡수되지 않는다.
	lead := Candidate{Item: model.Item{ID: "lead", State: model.ItemOpen}}
	b, rej := EligibleBundle(EligibleInput{Self: "me", Candidates: []Candidate{lead, blocked}, Facts: in.Facts}, SiblingIndex{})
	if b == nil || b.Lead.Item.ID != "lead" || len(b.Members) != 0 {
		t.Fatalf("묶음 = %+v", b)
	}
	var got []string
	for _, r := range rej {
		if r.Item == "P" {
			got = append(got, r.Reason)
		}
	}
	if !slices.Equal(got, []string{AfterUnmetItem, RejectOpenChildren}) {
		t.Fatalf("P 의 탈락 = %q", got)
	}
}
