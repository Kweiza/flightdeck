//go:build linux

package window

import (
	"os"
	"strings"
	"testing"
)

// linux 의 부팅을 넘는 ID 는 /etc/machine-id 의 해시다(원값은 싣지 않는다). 없으면 빈 글이다 - 호스트 이름으로 물러나지 않는다.
func TestLinuxHostIDIsTheMachineID(t *testing.T) {
	raw, err := os.ReadFile("/etc/machine-id")
	if err != nil || strings.TrimSpace(string(raw)) == "" {
		if id := HostIDOf(); id != "" {
			t.Fatalf("machine-id 가 없는데 ID = %q", id)
		}
		return
	}
	id := HostIDOf()
	if id != HostIDHash("linux-mid", string(raw)) || strings.Contains(id, strings.TrimSpace(string(raw))) {
		t.Fatalf("ID = %q", id)
	}
}
