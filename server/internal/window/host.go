package window

// 호스트 판별자 - 창 파일(대화 비콘 · 창 증표)을 적은 프로세스가 어느 호스트 · 어느 부팅 · 어느 pid 이름공간에서 돌았나다. 창 좌표의 기계
// 축은 상태 폴더의 machine-id 파일이라, 상태 폴더를 함께 쓰는 두 호스트(공유 홈 · 컨테이너에 묶은 상태 폴더)는 같은 기계 축 · 같은 기기 토큰을
// 쓴다. 한쪽이 남의 창 pid 를 자기 pid 표에서 재면 산 창을 끝났다고 본다 - 그래서 끝난 창 훑기는 pid 를 재기 전에 이 판별자로 「이 호스트의
// 이 부팅 · 이 이름공간」에서 적힌 창만 고른다(HostOf.Relation).
//
//   - ID: 부팅을 넘어 같은 호스트 이름. darwin 은 kern.uuid(하드웨어 UUID), linux 는 /etc/machine-id(없으면 호스트 이름). 못 읽으면 빈 글.
//   - Boot: 이 부팅. darwin 은 kern.bootsessionuuid, linux 는 /proc/sys/kernel/random/boot_id. 필수다.
//   - PidNS: pid 이름공간. linux 는 /proc/self/ns/pid 의 inode(컨테이너마다 다르다), darwin 은 빈 글(이름공간이 없다). linux 에서 필수다.
//
// ★ 지원 안 되는 플랫폼은 오류를 낸다(proc_other.go 와 같은 규율) - 그 플랫폼은 창 파일 자체를 쓰지 않는다.

import "strings"

// Host 는 호스트 판별자다. 영값은 「판별자 없음」(옛 판이 적은 파일 · 적을 때 못 읽음)이다.
type Host struct {
	ID    string `json:"id,omitzero"`
	Boot  string `json:"boot,omitzero"`
	PidNS string `json:"pidns,omitzero"`
}

// Marked 는 판별자가 실렸나다(Boot 가 있어야 판별자다).
func (h Host) Marked() bool { return strings.TrimSpace(h.Boot) != "" }

// HostRelation 은 창 파일의 판별자가 지금 프로세스의 판별자와 어떤 관계인가다(Host.Relation).
type HostRelation int

const (
	// HostUnmarked: 파일에 판별자가 없다(옛 판 훅 · 적을 때 못 읽음). 어느 호스트의 창인지 모른다.
	HostUnmarked HostRelation = iota
	// HostThisBoot: 이 호스트의 이 부팅 · 이 pid 이름공간에서 적힌 창이다 - pid 표로 끝을 잴 수 있다.
	HostThisBoot
	// HostPastBoot: 이 호스트의 앞 부팅에서 적힌 창이다 - 그 부팅의 프로세스는 모두 끝났다(pid 를 재지 않고 끝).
	HostPastBoot
	// HostElsewhere: 다른 호스트 · 같은 부팅의 다른 pid 이름공간 · 지금 판별자를 못 읽음 - 이 프로세스는 그 창의 끝을 잴 수 없다.
	HostElsewhere
)

// Relation 은 파일의 판별자 h 와 지금 프로세스의 판별자 cur(못 읽었으면 영값)의 관계다. 순수 함수다.
//
// ★ 같은 부팅(Boot 같음)은 같은 커널이다 - pid 이름공간까지 같아야 이 pid 표로 잴 수 있다(ID 는 보지 않는다: 호스트 이름이 부팅 중에 바뀔 수
// 있다). 다른 부팅은 ID 가 둘 다 있고 같을 때만 「이 호스트의 앞 부팅」이다 - 재부팅은 그 부팅의 모든 프로세스를 끝냈다. ID 를 모르면 다른
// 호스트와 가를 수 없어 Elsewhere 다(남의 산 창을 끝났다고 보지 않는다).
func (h Host) Relation(cur Host) HostRelation {
	switch {
	case !h.Marked():
		return HostUnmarked
	case !cur.Marked():
		return HostElsewhere
	case h.Boot == cur.Boot:
		if h.PidNS == cur.PidNS {
			return HostThisBoot
		}
		return HostElsewhere
	case strings.TrimSpace(h.ID) != "" && h.ID == cur.ID:
		return HostPastBoot
	}
	return HostElsewhere
}
