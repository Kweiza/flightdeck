package judge

import "testing"

// TestCheckStatusLabels 는 더하는 status: 꼬리표의 판정을 표로 잰다(기대 코드 · 고친 꼴은 이 표가 정본이다).
func TestCheckStatusLabels(t *testing.T) {
	cases := []struct {
		label, code, fix string
	}{
		{"status:human", "", ""},
		{"status:human-done", "", ""},
		{"status:human-ask", "", ""},
		{"status:running", "", ""},
		{"status:owner", "", ""},
		{"status:owner-done", "", ""},
		{"status:owner-ask", "", ""},
		{" status:running ", "", ""},
		{"fires:2026-12-31", "", ""},
		{"statusless", "", ""},
		{"status:blocked", "label_status", ""},
		{"Status:Human", "label_status_case", "status:human"},
		{" status:Running ", "label_status_case", "status:running"},
		{"STATUS:OWNER-ASK", "label_status_case", "status:owner-ask"},
		{"Status:whatever", "label_status", ""},
	}
	for _, c := range cases {
		got := CheckStatusLabels([]string{c.label})
		switch {
		case c.code == "" && len(got) != 0:
			t.Errorf("%q: 문제 없어야 한다: %+v", c.label, got)
		case c.code != "" && (len(got) != 1 || got[0].Code != c.code || got[0].Fix != c.fix || got[0].Label != c.label):
			t.Errorf("%q: got %+v, want code=%s fix=%s", c.label, got, c.code, c.fix)
		}
	}
}
