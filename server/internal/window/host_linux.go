//go:build linux

package window

import (
	"fmt"
	"os"
	"strconv"
	"strings"
	"syscall"
)

// HostOf 는 지금 프로세스의 호스트 판별자다(host.go): ID = /etc/machine-id(없으면 호스트 이름), Boot = boot_id, PidNS = /proc/self/ns/pid 의
// inode. Boot · PidNS 가운데 하나라도 못 읽으면 오류다(이름공간을 모르면 같은 부팅의 다른 컨테이너와 가를 수 없다).
func HostOf() (Host, error) {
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
	return Host{ID: stableHostID(), Boot: strings.TrimSpace(string(boot)), PidNS: strconv.FormatUint(st.Ino, 10)}, nil
}

// stableHostID 는 부팅을 넘어 같은 호스트 이름이다: /etc/machine-id, 없으면 호스트 이름, 둘 다 못 읽으면 빈 글.
func stableHostID() string {
	if b, err := os.ReadFile("/etc/machine-id"); err == nil {
		if v := strings.TrimSpace(string(b)); v != "" {
			return "machine-id:" + v
		}
	}
	if h, err := os.Hostname(); err == nil && strings.TrimSpace(h) != "" {
		return "hostname:" + strings.TrimSpace(h)
	}
	return ""
}
