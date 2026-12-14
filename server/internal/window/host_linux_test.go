//go:build linux

package window

import (
	"os"
	"strings"
	"testing"
)

// linux 의 부팅을 넘는 ID 는 machine-id 의 해시다(원값은 싣지 않는다): /etc/machine-id, 없으면 /var/lib/dbus/machine-id. 둘 다 없으면 빈 글이다 -
// 호스트 이름으로 물러나지 않는다.
func TestLinuxHostIDIsTheMachineID(t *testing.T) {
	var raw string
	for _, p := range []string{"/etc/machine-id", "/var/lib/dbus/machine-id"} {
		if b, err := os.ReadFile(p); err == nil && strings.TrimSpace(string(b)) != "" {
			raw = string(b)
			break
		}
	}
	id := HostIDOf()
	if raw == "" {
		if id != "" {
			t.Fatalf("machine-id 가 없는데 ID = %q", id)
		}
		return
	}
	if id != HostIDHash("linux-mid", raw) || strings.Contains(id, strings.TrimSpace(raw)) {
		t.Fatalf("ID = %q", id)
	}
}
