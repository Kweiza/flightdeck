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
