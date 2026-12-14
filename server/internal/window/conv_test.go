package window

import "testing"

// PastConversation 은 /clear 하나에서만, 같은 창(기계 · pid · 시작 시각)의 비콘이 다른 cc 를 가리킬 때만 옛 cc 를 낸다. 겹마다 하나씩 뺀다.
func TestPastConversationOnlyOnClearOfTheSameWindow(t *testing.T) {
	k := Key{MachineID: "m", ClaudePID: 42, Started: "100.000001"}
	prev := ConvBeaconOf(k, Host{}, "cc-old")
	for _, tc := range []struct {
		name   string
		source string
		k      Key
		prev   ConvBeacon
		found  bool
		cc     string
		want   string
	}{
		{"clear · 같은 창 · 다른 cc(대조군)", "clear", k, prev, true, "cc-new", "cc-old"},
		{"startup", "startup", k, prev, true, "cc-new", ""},
		{"resume", "resume", k, prev, true, "cc-new", ""},
		{"compact", "compact", k, prev, true, "cc-new", ""},
		{"fork", "fork", k, prev, true, "cc-new", ""},
		{"비콘 없음", "clear", k, ConvBeacon{}, false, "cc-new", ""},
		{"같은 cc", "clear", k, prev, true, "cc-old", ""},
		{"다른 시작 시각(pid 재사용)", "clear", k, ConvBeaconOf(Key{MachineID: "m", ClaudePID: 42, Started: "200.000001"}, Host{}, "cc-old"), true, "cc-new", ""},
		{"다른 pid", "clear", k, ConvBeaconOf(Key{MachineID: "m", ClaudePID: 43, Started: "100.000001"}, Host{}, "cc-old"), true, "cc-new", ""},
		{"다른 기계", "clear", k, ConvBeaconOf(Key{MachineID: "n", ClaudePID: 42, Started: "100.000001"}, Host{}, "cc-old"), true, "cc-new", ""},
		{"반쪽 좌표", "clear", Key{MachineID: "m", ClaudePID: 42}, ConvBeaconOf(Key{MachineID: "m", ClaudePID: 42}, Host{}, "cc-old"), true, "cc-new", ""},
		{"다른 판", "clear", k, ConvBeacon{V: 2, MachineID: "m", ClaudePID: 42, ClaudeStarted: "100.000001", CC: "cc-old"}, true, "cc-new", ""},
		{"빈 cc 비콘", "clear", k, ConvBeaconOf(k, Host{}, ""), true, "cc-new", ""},
	} {
		if got := PastConversation(tc.source, tc.k, tc.prev, tc.found, tc.cc); got != tc.want {
			t.Errorf("%s: %q, want %q", tc.name, got, tc.want)
		}
	}
}
