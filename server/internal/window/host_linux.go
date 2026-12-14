//go:build linux

package window

import (
	"fmt"
	"os"
	"strconv"
	"strings"
	"syscall"
	"time"
)

// BootOf 는 지금 프로세스의 부팅 판별자다(host.go - ID 없음): Boot = boot_id, PidNS = /proc/self/ns/pid 의 inode. 둘 가운데 하나라도 못 읽으면
// 오류다(이름공간을 모르면 같은 부팅의 다른 컨테이너와 가를 수 없다).
func BootOf() (Host, error) {
	boot, err := os.ReadFile("/proc/sys/kernel/random/boot_id")
	if err != nil || strings.TrimSpace(string(boot)) == "" {
		return Host{}, fmt.Errorf("boot_id 를 못 읽었다: %v", err)
	}
	fi, err := os.Stat("/proc/self/ns/pid")
	if err != nil {
		return Host{}, fmt.Errorf("pid 이름공간을 못 읽었다: %w", err)
	}
	st, ok := fi.Sys().(*syscall.Stat_t)
	if !ok || st.Ino == 0 {
		return Host{}, fmt.Errorf("pid 이름공간의 inode 를 못 읽었다")
	}
	return Host{Boot: strings.TrimSpace(string(boot)), PidNS: strconv.FormatUint(st.Ino, 10)}, nil
}

// HostIDWithin 은 부팅을 넘는 이 호스트의 ID 다: machine-id 의 해시(MachineIDFrom - /etc/machine-id, 없으면 /var/lib/dbus/machine-id). 둘 다
// 없으면 빈 글이다 - 호스트 이름으로 물러나지 않는다(부팅 사이에 바뀔 수 있고 호스트마다 유일하지도 않다). 파일 읽기라 기한은 쓰지 않는다.
func HostIDWithin(time.Duration) string { return MachineIDFrom(LinuxMachineIDPaths...) }

// HostOf 는 지금 프로세스의 호스트 판별자 전부다(BootOf + HostIDOf).
func HostOf() (Host, error) {
	h, err := BootOf()
	if err != nil {
		return Host{}, err
	}
	h.ID = HostIDOf()
	return h, nil
}
