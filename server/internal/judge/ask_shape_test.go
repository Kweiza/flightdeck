package judge

import "testing"

// TestAskShapeGolden 은 AskShape 를 금 표 testdata/ask_shapes.json 과 맞댄다.
func TestAskShapeGolden(t *testing.T) {
	var cases []struct {
		Name string `json:"name"`
		Text string `json:"text"`
		Want string `json:"want"`
	}
	ReadGoldenCases(t, "ask_shapes.json", &cases, func() int { return len(cases) }, 15)
	for _, c := range cases {
		if got := AskShape(c.Text); string(got) != c.Want {
			t.Errorf("%s: AskShape(%q) = %q, 금 표 %q", c.Name, c.Text, got, c.Want)
		}
	}
}

func TestYesNoOptions(t *testing.T) {
	cases := []struct {
		labels []string
		want   bool
	}{
		{[]string{"Yes", "No"}, true},
		{[]string{"Yes, proceed", "No, cancel"}, true},
		{[]string{"아니요", "네 (추천)"}, true},
		{[]string{"예", "아니오"}, true},
		{[]string{"OK.", "Nope!"}, true},
		{[]string{"Yes", "Yes"}, false},
		{[]string{"빠른 길", "느린 길"}, false},
		{[]string{"Yes", "No", "Later"}, false},
		{[]string{"Yesterday", "Now"}, false},
		{[]string{"지금", "나중에"}, false},
		// 한 글자 낱말 · 낱말 안 빗금 · 줄표는 예/아니오가 아니다(고르는 질문 - 카드).
		{[]string{"Y axis", "N axis"}, false},
		{[]string{"N/A", "Yes"}, false},
		{[]string{"Okay-ish fallback", "No-cache mode"}, false},
		{[]string{"y", "No"}, false},
		{[]string{"Yes", "n"}, false},
		{[]string{"No. Cancel", "Yes (default)"}, true},
	}
	for _, c := range cases {
		if got := YesNoOptions(c.labels); got != c.want {
			t.Errorf("YesNoOptions(%q) = %v, want %v", c.labels, got, c.want)
		}
	}
}
