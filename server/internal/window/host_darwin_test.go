//go:build darwin

package window

import (
	"os/exec"
	"strings"
	"testing"
	"time"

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

// ID 읽기는 부르는 쪽이 준 기한을 지킨다 - 기한이 다 된 읽기는 ioreg 를 기다리지 않고 빈 글이다(채우기만 하는 짧은 읽기가 이것에 기댄다).
func TestDarwinHostIDKeepsTheBudget(t *testing.T) {
	if _, err := exec.LookPath("/usr/sbin/ioreg"); err != nil {
		t.Skipf("ioreg 가 없다: %v", err)
	}
	if HostIDOf() == "" {
		t.Skip("이 기계에서는 기본 기한으로도 ID 를 못 읽는다")
	}
	began := time.Now()
	if id := HostIDWithin(time.Nanosecond); id != "" {
		t.Fatalf("기한이 다 된 읽기가 ID 를 냈다: %q", id)
	}
	if took := time.Since(began); took > time.Second {
		t.Fatalf("기한이 다 된 읽기가 %v 걸렸다", took)
	}
}
