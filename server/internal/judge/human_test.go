package judge

import (
	"errors"
	"slices"
	"testing"
)

// plan 은 PlanHumanLabels 뒤 ApplyLabels 까지 - 쓰기가 실제로 남기는 꼬리표다.
func plan(t *testing.T, cur, add, rm []string) []string {
	t.Helper()
	a, r, err := PlanHumanLabels(add, rm)
	if err != nil {
		t.Fatalf("PlanHumanLabels(%v, %v): %v", add, rm, err)
	}
	return ApplyLabels(cur, a, r)
}

func TestCanonStatusMapsLegacyNames(t *testing.T) {
	for old, want := range map[string]string{
		"status:owner": StatusHuman, "status:owner-done": StatusHumanDone, "status:owner-ask": StatusHumanAsk,
		" status:owner ": StatusHuman, "status:running": StatusRunning, "status:ownerx": "status:ownerx",
	} {
		if got := CanonStatus(old); got != want {
			t.Errorf("CanonStatus(%q) = %q, want %q", old, got, want)
		}
	}
}

func TestPlanHumanLabels(t *testing.T) {
	cases := []struct {
		name         string
		cur, add, rm []string
		want         []string
	}{
		{"옛 이름 더하기는 새 이름으로", []string{"m"}, []string{"status:owner"}, nil, []string{"m", StatusHuman}},
		{"옛 이름 ask · done 도", nil, []string{"status:owner-ask"}, nil, []string{StatusHumanAsk}},
		// 옛 철자 빼기 + 새 철자 더하기는 교체다 - 빼기가 같은 상태의 새 철자를 이기면 사람 차례가 사라진다(astra 지적)
		{"옛 철자를 새 철자 하나로 교체", []string{"status:owner"}, []string{StatusHuman}, []string{"status:owner"},
			[]string{StatusHuman}},
		// 이관된 카드에 옛 보드가 --rm status:owner 를 보내도 새 철자가 빠진다
		{"옛 철자 빼기는 새 철자도 뺀다", []string{"m", StatusHuman}, nil, []string{"status:owner"}, []string{"m"}},
		// 옛 보드의 「선택」: 이관된 카드에서 owner 빼기 + owner-done 더하기 → human-done 하나
		{"옛 보드 선택 재현", []string{StatusHuman}, []string{"status:owner-done"}, []string{"status:owner"},
			[]string{StatusHumanDone}},
		// 옛 보드의 「선택」이 빼기 없이 와도(옛 판은 status:owner 가 있을 때만 뺀다) 배타로 하나만 남는다
		{"사람 셋 배타", []string{StatusHuman, "m"}, []string{"status:owner-done"}, nil, []string{"m", StatusHumanDone}},
		{"배타는 옛 철자도 뺀다", []string{"status:owner-ask"}, []string{StatusHuman}, nil, []string{StatusHuman}},
		{"같은 상태의 옛 철자는 더하면 새 철자로", []string{"status:owner"}, []string{StatusHuman}, nil, []string{StatusHuman}},
		// 같은 글자를 더하고 빼면 빼기가 이긴다 - 이름을 바꾸기 전에 잰다
		{"옛 이름 더하기 · 빼기 함께면 빼기", []string{StatusHuman}, []string{"status:owner"}, []string{"status:owner"},
			[]string{}},
		{"새 이름 더하기 · 빼기 함께면 빼기", []string{StatusHuman}, []string{StatusHuman}, []string{StatusHuman}, []string{}},
		// 철자가 엇갈린 같은 상태(새 철자 빼기 + 옛 철자 더하기)도 빼기가 이긴다 - 지금 동작을 잠근다(옛 철자 빼기 + 새 철자 더하기의
		// 「교체」와 짝이 아니다: 그쪽은 옛 보드가 실제로 보내는 꼴이고, 이쪽은 보내는 표면이 없다)
		{"새 철자 빼기 + 옛 철자 더하기는 빼기", []string{StatusHuman}, []string{"status:owner"}, []string{StatusHuman}, []string{}},
		{"새 철자 빼기 + 옛 철자 더하기 · 빈 카드", nil, []string{"status:owner"}, []string{StatusHuman}, []string{}},
		{"공백 낀 새 이름도 배타", []string{StatusHumanDone}, []string{" status:human "}, nil, []string{StatusHuman}},
		{"사람 상태 밖은 그대로", []string{"status:owner", "x"}, []string{"y"}, nil, []string{"status:owner", "x", "y"}},
	}
	for _, c := range cases {
		if got := plan(t, c.cur, c.add, c.rm); !slices.Equal(got, c.want) {
			t.Errorf("%s: got %v, want %v", c.name, got, c.want)
		}
	}
}

func TestPlanHumanLabelsRefusesTwoHumanStates(t *testing.T) {
	for _, add := range [][]string{
		{StatusHuman, StatusHumanDone},
		{"status:owner", "status:owner-ask"},
		{StatusHumanAsk, "status:owner-done"},
	} {
		_, _, err := PlanHumanLabels(add, nil)
		var c *HumanConflictError
		if !errors.As(err, &c) {
			t.Errorf("PlanHumanLabels(%v) = %v, want HumanConflictError", add, err)
		}
	}
	// 같은 상태의 두 철자는 충돌이 아니다
	if _, _, err := PlanHumanLabels([]string{"status:owner", StatusHuman}, nil); err != nil {
		t.Errorf("같은 상태의 두 철자가 거절됐다: %v", err)
	}
}

func TestNeedsAssignee(t *testing.T) {
	// 두 술어(꼬리표 · 담당자)를 겹마다 잰다.
	if !NeedsAssignee([]string{StatusHuman}, "") {
		t.Error("사람 차례 · 담당자 없음이 위반이 아니다")
	}
	if NeedsAssignee([]string{StatusHuman}, "a") {
		t.Error("담당자가 있는데 위반이다")
	}
	for _, ls := range [][]string{{StatusHumanDone}, {"status:humane"}, {`x"status:human`}, {"status:owner"}, nil} {
		if NeedsAssignee(ls, "") {
			t.Errorf("%v 가 사람 차례로 읽혔다", ls)
		}
	}
}

// TestWireName 은 클라이언트가 보내는 철자가 사람 셋은 옛 이름, 나머지는 그대로이고, 서버의 읽기(CanonStatus)가 그것을 다시 새 이름으로
// 접는지 잰다 - 보낸 철자와 저장되는 이름이 한 표(LegacyHumanStatus)에서 나온다.
func TestWireName(t *testing.T) {
	for _, n := range HumanStatuses {
		w := WireName(n)
		if _, ok := LegacyHumanStatus[w]; !ok || CanonStatus(w) != n {
			t.Errorf("WireName(%s) = %s - 옛 이름이고 CanonStatus 로 %s 가 돼야 한다", n, w, n)
		}
	}
	for _, n := range []string{StatusRunning, "m", "status:owner"} {
		if WireName(n) != n {
			t.Errorf("WireName(%s) = %s, want 그대로", n, WireName(n))
		}
	}
}

// TestEntersHumanTurn 은 사람 차례에 「들어감」이 두 철자를 접어 재고, 철자만 바꾸는 쓰기 · 이미 사람 차례인 카드의 다른 꼬리표 쓰기는
// 들어감이 아닌지 잰다(차례 세대가 이것으로 선다).
func TestEntersHumanTurn(t *testing.T) {
	cases := []struct {
		name          string
		before, after []string
		want          bool
	}{
		{"새로 붙음", nil, []string{StatusHuman}, true},
		{"옛 철자로 붙음", []string{"x"}, []string{"status:owner", "x"}, true},
		{"공백 섞인 철자", []string{StatusHumanDone}, []string{" status:human "}, true},
		{"돌려보냄에서 다시 묻기", []string{StatusHumanDone}, []string{StatusHuman}, true},
		{"철자만 바꿈", []string{"status:owner"}, []string{StatusHuman}, false},
		{"이미 사람 차례에 다른 꼬리표", []string{StatusHuman}, []string{StatusHuman, "x"}, false},
		{"빠짐", []string{StatusHuman}, []string{StatusHumanDone}, false},
		{"사람 차례가 아닌 채", []string{"x"}, []string{StatusRunning}, false},
	}
	for _, c := range cases {
		if got := EntersHumanTurn(c.before, c.after); got != c.want {
			t.Errorf("%s: EntersHumanTurn(%v, %v) = %v", c.name, c.before, c.after, got)
		}
	}
}

// TestDecisionTurnLabels 는 결정 칸 카드의 사람 차례 들이기를 겹마다 잰다: 결정 칸이 없으면 그대로, 사람 상태(새 · 옛 철자, 셋 모두)가 이미
// 있으면 그대로, 없으면 status:human 을 더한다 - status:running 이 있어도 꼬리표만 더한다. 받은 꼬리표 배열을 고치지 않는다.
func TestDecisionTurnLabels(t *testing.T) {
	cases := []struct {
		name   string
		labels []string
		dec    bool
		want   []string
	}{
		{"결정 칸 없음", []string{"m"}, false, []string{"m"}},
		{"결정 칸 없음 · 꼬리표 없음", nil, false, nil},
		{"결정 칸 · 꼬리표 없음", nil, true, []string{StatusHuman}},
		{"결정 칸 · 보통 꼬리표", []string{"m"}, true, []string{"m", StatusHuman}},
		{"이미 사람 차례", []string{StatusHuman}, true, []string{StatusHuman}},
		{"옛 철자 사람 차례", []string{"status:owner"}, true, []string{"status:owner"}},
		{"세션 차례로 돌린 것", []string{StatusHumanDone}, true, []string{StatusHumanDone}},
		{"옛 철자 human-ask", []string{" status:owner-ask "}, true, []string{" status:owner-ask "}},
		{"진행 중", []string{StatusRunning}, true, []string{StatusRunning, StatusHuman}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			in := slices.Clone(c.labels)
			got := DecisionTurnLabels(in, c.dec)
			if !slices.Equal(got, c.want) {
				t.Fatalf("DecisionTurnLabels(%v, %v) = %v, want %v", c.labels, c.dec, got, c.want)
			}
			if !slices.Equal(in, c.labels) {
				t.Fatalf("받은 꼬리표를 고쳤다: %v → %v", c.labels, in)
			}
		})
	}
	// 여유 용량이 있는 배열에 더해도 받은 배열의 뒤를 덮지 않는다(사본).
	base := make([]string, 1, 4)
	base[0] = "m"
	got := DecisionTurnLabels(base, true)
	got[0] = "x"
	if base[0] != "m" {
		t.Fatal("결과가 받은 배열을 공유한다")
	}
}
