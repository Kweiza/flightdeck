//go:build darwin

package window

import (
	"context"
	"fmt"
	"os/exec"
	"strings"
	"time"

	"golang.org/x/sys/unix"
)

// BootOf 는 지금 프로세스의 부팅 판별자다(host.go - ID 없음): Boot = kern.bootsessionuuid(darwin 은 pid 이름공간이 없다). 못 읽으면 오류다.
func BootOf() (Host, error) {
	boot, err := unix.Sysctl("kern.bootsessionuuid")
	if err != nil || strings.TrimSpace(boot) == "" {
		return Host{}, fmt.Errorf("kern.bootsessionuuid 를 못 읽었다: %v", err)
	}
	return Host{Boot: strings.TrimSpace(boot)}, nil
}

// ioregBudget 은 IOPlatformUUID 를 읽는 ioreg 한 번의 기한이다.
const ioregBudget = 2 * time.Second

// HostIDOf 는 부팅을 넘는 이 호스트의 ID 다: IOPlatformUUID(하드웨어 UUID)의 해시(HostIDHash). kern.uuid 는 쓰지 않는다 - 그것은 커널 이미지의
// UUID 라 같은 macOS 빌드의 모든 Mac 에서 같고 OS 업데이트마다 바뀐다. 못 읽으면 빈 글이다. 외부 명령이라 부르는 쪽이 자주 부르지 않는다.
func HostIDOf() string {
	ctx, cancel := context.WithTimeout(context.Background(), ioregBudget)
	defer cancel()
	out, err := exec.CommandContext(ctx, "/usr/sbin/ioreg", "-rd1", "-c", "IOPlatformExpertDevice").Output()
	if err != nil {
		return ""
	}
	return HostIDHash("darwin-hw", ParseIOPlatformUUID(out))
}

// HostOf 는 지금 프로세스의 호스트 판별자 전부다(BootOf + HostIDOf). Boot 를 못 읽으면 오류다(ID 는 못 읽어도 빈 글로 둔다).
func HostOf() (Host, error) {
	h, err := BootOf()
	if err != nil {
		return Host{}, err
	}
	h.ID = HostIDOf()
	return h, nil
}
