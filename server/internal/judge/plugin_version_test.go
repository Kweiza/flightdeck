package judge

import "testing"

// 판 꼴: 숫자 1~6 자리 셋을 점으로 이은 것뿐 - 접미 · 빈 마디 · 네 마디 · 일곱 자리 · 부호는 거절한다.
func TestParsePluginVersion(t *testing.T) {
	for in, want := range map[string]bool{
		"0.86.0": true, "1.2.3": true, "10.0.123456": true, "01.2.3": true,
		"0.87.0-rc1": false, "1.2": false, "1.2.3.4": false, "1..3": false, "": false, "a.b.c": false,
		"1.2.1234567": false, "+1.2.3": false, "1.2.3 ": false, " 1.2.3": false, "-1.2.3": false,
	} {
		if _, ok := ParsePluginVersion(in); ok != want {
			t.Errorf("ParsePluginVersion(%q) ok=%v, %v 여야 한다", in, ok, want)
		}
	}
	v, _ := ParsePluginVersion("01.2.30")
	if v.String() != "1.2.30" {
		t.Errorf("String = %q", v.String())
	}
}

// 비교는 사전순이 아니라 마디 숫자다(0.9.0 < 0.31.0).
func TestComparePluginVersion(t *testing.T) {
	p := func(s string) PluginVersion { v, _ := ParsePluginVersion(s); return v }
	for _, c := range []struct {
		a, b string
		want int
	}{{"0.9.0", "0.31.0", -1}, {"0.31.0", "0.9.0", 1}, {"1.0.0", "0.99.99", 1}, {"0.86.1", "0.86.1", 0}, {"0.86.1", "0.86.10", -1}, {"2.0.0", "10.0.0", -1}} {
		if got := ComparePluginVersion(p(c.a), p(c.b)); got != c.want {
			t.Errorf("Compare(%s, %s) = %d, %d 여야 한다", c.a, c.b, got, c.want)
		}
	}
}

// 고르기: 실행 가능 · 고아 아님 · 꼴 맞음 가운데 가장 높은 판, 같은 판이면 앞의 것.
func TestPickPluginVersion(t *testing.T) {
	c := func(dir string, orphan, run bool) PluginCand {
		return PluginCand{Path: "/c/" + dir, Dir: dir, Orphaned: orphan, Runnable: run}
	}
	for name, tc := range map[string]struct {
		cands []PluginCand
		want  int
	}{
		"빈 목록":        {nil, -1},
		"semver":      {[]PluginCand{c("0.9.0", false, true), c("0.31.0", false, true)}, 1},
		"고아 뺌":        {[]PluginCand{c("0.86.0", false, true), c("0.87.0", true, true)}, 0},
		"실행 못 함 뺌":    {[]PluginCand{c("0.86.0", false, true), c("0.87.0", false, false)}, 0},
		"접미 거절":       {[]PluginCand{c("0.86.0", false, true), c("0.99.0-rc1", false, true)}, 0},
		"모두 고아":       {[]PluginCand{c("0.86.0", true, true)}, -1},
		"같은 판은 앞":     {[]PluginCand{c("1.2.3", false, true), c("01.2.3", false, true)}, 0},
		"높은 판이 뒤에 고아": {[]PluginCand{c("0.85.0", false, true), c("0.86.0", false, true), c("0.90.0", true, true)}, 1},
	} {
		if got := PickPluginVersion(tc.cands); got != tc.want {
			t.Errorf("%s: Pick = %d, %d 여야 한다", name, got, tc.want)
		}
	}
}

// 훅의 후보 판정: 올라가는 쪽으로만 · 이 기기에서 훅이 돈 판만. 각 줄은 한 겹만 바꾼다.
func TestAgentRootAdvance(t *testing.T) {
	side := func(path, v string) AgentRootSide { return AgentRootSide{Path: path, Version: v, Healthy: true} }
	base := func() AgentAdvanceIn {
		return AgentAdvanceIn{Installed: true, Mine: side("/c/0.87.0", "0.87.0"), Root: side("/c/0.86.0", "0.86.0")}
	}
	cases := []struct {
		name string
		mod  func(*AgentAdvanceIn)
		want bool
	}{
		{"새 판", func(*AgentAdvanceIn) {}, true},
		{"안 깔림", func(in *AgentAdvanceIn) { in.Installed = false }, false},
		{"고정", func(in *AgentAdvanceIn) { in.Pinned = true }, false},
		{"dev", func(in *AgentAdvanceIn) { in.Dev = true }, false},
		{"내 판 못 읽음", func(in *AgentAdvanceIn) { in.Mine.Version = "" }, false},
		{"내 루트 반쪽", func(in *AgentAdvanceIn) { in.Mine.Healthy = false }, false},
		{"내가 체크아웃", func(in *AgentAdvanceIn) { in.Mine.Checkout = true }, false},
		{"내가 고아", func(in *AgentAdvanceIn) { in.Mine.Orphaned = true }, false},
		{"내 판이 이미 짐", func(in *AgentAdvanceIn) { in.MineFailed = true }, false},
		{"이미 내 판", func(in *AgentAdvanceIn) { in.Root = side("/c/0.87.0", "0.87.0") }, false},
		{"이미 후보", func(in *AgentAdvanceIn) { in.Next = side("/c/0.87.0", "0.87.0") }, false},
		{"옛 판", func(in *AgentAdvanceIn) { in.Mine = side("/c/0.85.0", "0.85.0") }, false},
		{"같은 판 다른 자리", func(in *AgentAdvanceIn) { in.Mine = side("/d/0.86.0", "0.86.0") }, false},
		{"가리키는 판 깨짐(옛 판이라도)", func(in *AgentAdvanceIn) { in.Mine = side("/c/0.85.0", "0.85.0"); in.Root.Healthy = false }, true},
		{"가리키는 판이 체크아웃", func(in *AgentAdvanceIn) { in.Root.Checkout = true; in.Root.Version = "9.0.0" }, true},
		{"가리키는 판 꼴 모름", func(in *AgentAdvanceIn) { in.Root.Version = "x" }, true},
		{"더 높은 후보", func(in *AgentAdvanceIn) { in.Next = side("/c/0.88.0", "0.88.0") }, false},
		{"더 높은 후보가 짐", func(in *AgentAdvanceIn) { in.Next = side("/c/0.88.0", "0.88.0"); in.NextFailed = true }, true},
		{"더 높은 후보가 깨짐", func(in *AgentAdvanceIn) { in.Next = side("/c/0.88.0", "0.88.0"); in.Next.Healthy = false }, true},
		{"낮은 후보", func(in *AgentAdvanceIn) { in.Next = side("/c/0.86.5", "0.86.5") }, true},
	}
	for _, c := range cases {
		in := base()
		c.mod(&in)
		if got, why := AgentRootAdvance(in); got != c.want {
			t.Errorf("%s: 후보 냄=%v(%s), %v 여야 한다", c.name, got, why, c.want)
		}
	}
}
