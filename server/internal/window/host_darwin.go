//go:build darwin

package window

import (
	"fmt"
	"strings"

	"golang.org/x/sys/unix"
)

// HostOf 는 지금 프로세스의 호스트 판별자다(host.go): ID = kern.uuid, Boot = kern.bootsessionuuid. Boot 를 못 읽으면 오류다(ID 는 못 읽어도 빈
// 글로 둔다 - 앞 부팅의 창을 못 가를 뿐이다).
func HostOf() (Host, error) {
	boot, err := unix.Sysctl("kern.bootsessionuuid")
	if err != nil || strings.TrimSpace(boot) == "" {
		return Host{}, fmt.Errorf("kern.bootsessionuuid 를 못 읽었다: %v", err)
	}
	id, _ := unix.Sysctl("kern.uuid")
	return Host{ID: strings.TrimSpace(id), Boot: strings.TrimSpace(boot)}, nil
}
