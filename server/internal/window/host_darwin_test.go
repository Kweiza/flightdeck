//go:build darwin

package window

import (
	"os/exec"
	"strings"
	"testing"

	"golang.org/x/sys/unix"
)

// ★ darwin 의 부팅을 넘는 ID 는 하드웨어 UUID(IOPlatformUUID)에서 짓는다 - 커널 이미지 UUID(kern.uuid)가 아니다. kern.uuid 는 같은 macOS 빌드의
// 모든 Mac 에서 같고 OS 업데이트마다 바뀌어 호스트를 못 가른다. 이 시험은 ioreg 출력을 따로 읽어(파서도 따로) 같은 값을 짓는지 본다.
func TestDarwinHostIDIsTheHardwareUUID(t *testing.T) {
	out, err := exec.Command("/usr/sbin/ioreg", "-rd1", "-c", "IOPlatformExpertDevice").Output()
	if err != nil {
		t.Skipf("ioreg 를 못 돌렸다: %v", err)
	}
	var raw string
	for _, line := range strings.Split(string(out), "\n") {
		if k, v, ok := strings.Cut(line, "="); ok && strings.TrimSpace(k) == `"IOPlatformUUID"` {
			raw = strings.Trim(strings.TrimSpace(v), `"`)
		}
	}
	if raw == "" {
		t.Skip("이 기계의 ioreg 출력에 IOPlatformUUID 가 없다")
	}
	id := HostIDOf()
	if id == "" || id != HostIDHash("darwin-hw", raw) {
		t.Fatalf("ID = %q, want 하드웨어 UUID 의 해시", id)
	}
	if strings.Contains(strings.ToUpper(id), strings.ToUpper(raw[:8])) {
		t.Fatalf("ID 에 원값이 실렸다: %q", id)
	}
	if ku, err := unix.Sysctl("kern.uuid"); err == nil && strings.TrimSpace(ku) != "" {
		if id == HostIDHash("darwin-hw", ku) || strings.EqualFold(strings.TrimSpace(ku), raw) {
			t.Fatalf("ID 가 커널 이미지 UUID(kern.uuid)에서 왔다")
		}
	}
	if h, err := HostOf(); err != nil || h.ID != id {
		t.Fatalf("HostOf 의 ID = %+v, %v", h, err)
	}
}
