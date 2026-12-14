package window

// 호스트 판별자 - 창 파일(대화 비콘 · 창 증표)을 적은 프로세스가 어느 호스트 · 어느 부팅 · 어느 pid 이름공간에서 돌았나다. 창 좌표의 기계
// 축은 상태 폴더의 machine-id 파일이라, 상태 폴더를 함께 쓰는 두 호스트(공유 홈 · 컨테이너에 묶은 상태 폴더)는 같은 기계 축 · 같은 기기 토큰을
// 쓴다. 한쪽이 남의 창 pid 를 자기 pid 표에서 재면 산 창을 끝났다고 본다 - 그래서 끝난 창 훑기는 pid 를 재기 전에 이 판별자로 「이 호스트의
// 이 부팅 · 이 이름공간」에서 적힌 창만 고른다(HostOf.Relation). 같은 까닭으로 창 좌표에는 pid 표(Space - 부팅 · 이름공간)를 넷째 축으로 싣는다
// (Key.Space): 두 이름공간의 같은 pid · 같은 시작 틱이 한 창이 되지 않는다.
//
//   - ID: 부팅을 넘어 같은 호스트(HostIDOf). darwin 은 IOPlatformUUID(하드웨어 UUID - ioreg), linux 는 machine-id(LinuxMachineIDPaths). 원값은 어디에도 적지
//     않는다 - 응용 몫 접두를 둔 해시(HostIDHash)만 싣는다(같은 값끼리 견주는 데만 쓴다). 못 읽으면 빈 글이다(앞 부팅을 못 가를 뿐이다).
//   - Boot: 이 부팅. darwin 은 kern.bootsessionuuid, linux 는 /proc/sys/kernel/random/boot_id. 필수다.
//   - PidNS: pid 이름공간. linux 는 /proc/self/ns/pid 의 inode(컨테이너마다 다르다), darwin 은 빈 글(이름공간이 없다). linux 에서 필수다.
//
// ★ Boot · PidNS(BootOf)는 값싸게 매번 읽고, ID 는 외부 명령(darwin ioreg)일 수 있어 따로 읽는다(HostIDOf · HostIDWithin) - 훅은 창마다 한 번,
//   상주 프로세스는 실행마다 한 번 읽는다(cmd/fd 가 정한다 - 기한도 부르는 쪽이 고른다).
// ★ 지원 안 되는 플랫폼은 오류를 낸다(proc_other.go 와 같은 규율) - 그 플랫폼은 창 파일 자체를 쓰지 않는다.

import (
	"crypto/sha256"
	"encoding/hex"
	"os"
	"regexp"
	"strings"
	"time"
)

// HostIDBudget 은 ID 읽기 한 번의 기본 기한이다(HostIDOf). darwin 의 ioreg 는 정상이면 수십 ms 다. linux 는 파일 읽기라 기한을 쓰지 않는다.
const HostIDBudget = 2 * time.Second

// HostIDOf 는 기본 기한(HostIDBudget)으로 읽은 이 호스트의 ID 다(HostIDWithin). 못 읽으면 빈 글이다.
func HostIDOf() string { return HostIDWithin(HostIDBudget) }

// Host 는 호스트 판별자다. 영값은 「판별자 없음」(옛 판이 적은 파일 · 적을 때 못 읽음)이다.
type Host struct {
	ID    string `json:"id,omitzero"`
	Boot  string `json:"boot,omitzero"`
	PidNS string `json:"pidns,omitzero"`
}

// Marked 는 판별자가 실렸나다(Boot 가 있어야 판별자다).
func (h Host) Marked() bool { return strings.TrimSpace(h.Boot) != "" }

// Space 는 이 판별자의 pid 표(부팅 · pid 이름공간)다 - 창 좌표의 넷째 축(Key.Space). 판별자가 없으면 빈 글이다. ID 는 넣지 않는다: 같은 부팅 ·
// 같은 이름공간이면 같은 pid 표라 pid · 시작 시각이 프로세스 하나를 가리키고, ID 는 읽기에 실패할 수 있어(외부 명령) 한 창의 좌표가 흔들린다.
// 순수 함수다.
func (h Host) Space() string {
	if !h.Marked() {
		return ""
	}
	sum := sha256.Sum256([]byte("fd-pid-space\x00" + h.Boot + "\x00" + h.PidNS))
	return hex.EncodeToString(sum[:])[:16]
}

// HostIDHash 는 부팅을 넘는 호스트 식별 원값 raw 를 판별자의 ID 로 적는 꼴이다: 종류 접두 kind 와 응용 몫 접두를 둔 sha256 의 앞 16바이트.
// 원값(하드웨어 UUID · machine-id)은 남기지 않는다 - machine-id(5)는 그 값을 기밀로 보고 응용마다 키를 둔 해시로 쓰라고 한다. 빈 원값은
// 빈 글이다. 순수 함수다.
func HostIDHash(kind, raw string) string {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return ""
	}
	sum := sha256.Sum256([]byte("fd-host-id\x00" + kind + "\x00" + raw))
	return kind + ":" + hex.EncodeToString(sum[:16])
}

// LinuxMachineIDPaths 는 linux 의 machine-id 자리다(앞 것부터): systemd 의 /etc/machine-id 와, 그것이 없는 배포(최소 컨테이너 · systemd 없는
// 배포)에서 같은 값을 두는 D-Bus 자리. 뜻이 같은 값이라 같은 종류(linux-mid)로 해시한다 - 한쪽만 남아도 같은 ID 다.
var LinuxMachineIDPaths = []string{"/etc/machine-id", "/var/lib/dbus/machine-id"}

// MachineIDFrom 은 paths 가운데 처음 읽히고 비지 않은 machine-id 의 ID(HostIDHash("linux-mid", …))다. 다 없으면 빈 글이다.
func MachineIDFrom(paths ...string) string {
	for _, p := range paths {
		if b, err := os.ReadFile(p); err == nil {
			if id := HostIDHash("linux-mid", string(b)); id != "" {
				return id
			}
		}
	}
	return ""
}

// FileNameInSpace 는 창 파일 이름 name 의 넷째 조각(pid 표 - Key.FileName)이 space 인가다. 빈 space · 넷째 조각이 없는 이름(옛 판)은 거짓이다.
// 끝난 창 훑기가 내용을 읽기 전에 이 pid 표의 창을 먼저 고르는 데 쓴다(이름은 실마리일 뿐 - 판정은 내용의 판별자다). 순수 함수다.
func FileNameInSpace(name, space string) bool {
	base, ok := strings.CutSuffix(name, ".json")
	if !ok || space == "" {
		return false
	}
	parts := strings.Split(base, "-")
	return len(parts) == 4 && parts[3] == scrub(space)
}

// ioPlatformUUID 는 ioreg 출력의 IOPlatformUUID 줄이다.
var ioPlatformUUID = regexp.MustCompile(`"IOPlatformUUID"\s*=\s*"([0-9A-Fa-f-]+)"`)

// ParseIOPlatformUUID 는 `ioreg -rd1 -c IOPlatformExpertDevice` 출력에서 IOPlatformUUID 값을 낸다(없으면 빈 글). 순수 함수다.
func ParseIOPlatformUUID(out []byte) string {
	if m := ioPlatformUUID.FindSubmatch(out); m != nil {
		return string(m[1])
	}
	return ""
}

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
