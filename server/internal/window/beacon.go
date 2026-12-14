// Package window 는 Claude Code 창 하나를 가리키는 비콘을 다룬다.
//
// ★ 왜 이 패키지가 internal 에 있나. 쓰는 쪽이 둘이다 — 심는 것은 internal/mcpsrv,
// 읽고 고치는 것은 cmd/fd 의 훅이다. cmd/fd 는 package main 이라 mcpsrv 가 임포트할 수 없으므로
// 두 쪽이 공유하는 판단은 여기 말고 살 자리가 없다.
//
// ★ 그리고 그 판단은 **한 벌이어야 한다.** claude_started 를 얻는 헬퍼가 두 벌이 되면
// 쓰는 쪽과 읽는 쪽의 문자열이 갈려 pid 재사용 방어가 조용히 죽는다.
package window

import (
	"encoding/json"
	"fmt"
	"strconv"
	"strings"
)

// Key 는 창 하나의 좌표다. 파일명이 곧 이 값이다.
//
// ★ 축이 셋인 이유. machine 은 여러 머신이 한 홈을 공유(NFS)할 때, pid 는 창끼리,
// started 는 pid 재사용을 가른다. 셋 중 하나라도 빠지면 남의 창 비콘을 자기 것으로 읽는 길이 열린다.
//
// ★ 넷째 축 Space 는 pid 표다(Host.Space - 부팅 · pid 이름공간). 상태 폴더 · 기기 토큰을 함께 쓰는 두 pid 이름공간(같은 부팅의 두 컨테이너)은
// 같은 pid · 같은 시작 틱의 다른 프로세스를 가질 수 있다 - pid · 시작 시각만으로는 두 창이 한 파일 · 한 창 식별을 나눠 쓴다. 대화 비콘 ·
// 창 증표의 좌표는 이 축을 싣고(파일 내용의 판별자에서 온다 - ConvBeacon.Key), 빈 값은 그 축이 없던 옛 판 파일 이름 그대로다(FileName).
type Key struct {
	MachineID string
	ClaudePID int
	Started   string
	Space     string
}

// FileName 은 이 좌표의 파일 이름이다.
//
// ★ machine id 는 hostname 에서 온다(mcpsrv/identity.go). 즉 **외부 입력**이고
// 경로 구분자가 들어올 수 있다. 그대로 쓰면 디렉토리를 벗어나므로 안전하게 바꾼다.
// 세 좌표를 "-" 로 이으므로, scrub 결과는 "-" 를 절대 포함하면 안 된다 —
// 포함하면 파일명이 몇 개 조각으로 갈려서 다른 Key 끼리도 같은 이름이 된다.
// 따라서 세 좌표 모두 scrub 을 거친다.
//
// ★ Space 가 있으면 넷째 조각으로 붙는다(scrub 은 "-" 를 안 내므로 조각 수로 옛 이름과 갈린다). 없으면 옛 판과 같은 이름이다 - 옛 판 fd 는
// 넷째 조각이 붙은 파일을 내용의 좌표와 이름이 안 맞는 파일로 보고 읽지도 지우지도 않는다.
func (k Key) FileName() string {
	name := scrub(k.MachineID) + "-" + scrub(strconv.Itoa(k.ClaudePID)) + "-" + scrub(k.Started)
	if k.Space != "" {
		name += "-" + scrub(k.Space)
	}
	return name + ".json"
}

// MachineFilePrefix 는 기계 machine 의 비콘 파일 이름 머리다(FileName 의 앞 몫) - 공유 홈의 남의 기계 비콘을 읽지 않고 이름으로 거른다.
// 머리가 같아도 다른 기계일 수 있으니(이스케이프한 기계 id 가 다른 id 의 앞 몫) 내용의 기계 id 를 따로 맞댄다.
func MachineFilePrefix(machine string) string { return scrub(machine) + "-" }

// Valid 는 이 좌표로 파일을 만들어도 되는지다. 빈 축이 있으면 안 된다 —
// 빈 값끼리는 서로 같아 보여서 다른 창이 한 파일을 공유하게 된다.
func (k Key) Valid() bool {
	return strings.TrimSpace(k.MachineID) != "" && k.ClaudePID > 0 && strings.TrimSpace(k.Started) != ""
}

// ★ scrub 는 입력을 파일명으로 안전한 문자열로 바꾼다. 처음엔 안전하지 않은 바이트를 모두
// 같은 "-" 로 붕괴했는데, 그렇게 하면 다른 입력이 같은 출력이 되고 Key 끼리 충돌한다.
// 따라서 안전하지 않은 바이트는 "_HH" (16진)로 이스케이프하는 방식으로 바꿨다. 그러면
// 같은 입력만 같은 출력을 낸다. 비용은 읽기 어려워진다는 것 — 예를 들어 "web.corp" 는
// "web_2ecorp" 이 되는데, 이것은 정하는 바다.
// 빈 입력 가드는 "_" 를 쓴다 — "x" 같은 일반 문자를 쓰면 scrub("x") 와 충돌한다.
// "_" 는 안전한데, scrub 이 내보내는 "_" 는 항상 "_5f" 같은 3바이트 이스케이프의 시작이고
// 1바이트 "_" 는 빈 입력에서만 나오기 때문이다.
func scrub(s string) string {
	var b strings.Builder
	for i := 0; i < len(s); i++ {
		c := s[i]
		switch {
		case (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9'):
			b.WriteByte(c)
		default:
			fmt.Fprintf(&b, "_%02x", c)
		}
	}
	out := b.String()
	if out == "" {
		return "_"
	}
	return out
}

// Beacon 은 창 하나가 남긴 내용이다.
//
// ★ CCSessionID 와 SessionID 는 **훅만 쓴다.** MCP 는 자리가 비었을 때 초벌로 채울 뿐
// 이미 있는 값을 덮지 않는다 — MCP 는 대화 중간에 재기동되고, 그때 덮으면 훅이 방금 고친
// 값을 낡은 env 값으로 되돌린다(설계 개정 ②).
type Beacon struct {
	ClaudePID     int    `json:"claude_pid"`
	ClaudeStarted string `json:"claude_started"`
	MachineID     string `json:"machine_id"`
	Worktree      string `json:"worktree"`
	CCSessionID   string `json:"cc_session_id"`
	SessionID     string `json:"session_id"`
	UpdatedAt     string `json:"updated_at"`
}

// Key 는 이 비콘이 주장하는 좌표다.
func (b Beacon) Key() Key {
	return Key{MachineID: b.MachineID, ClaudePID: b.ClaudePID, Started: b.ClaudeStarted}
}

func Encode(b Beacon) ([]byte, error) {
	raw, err := json.MarshalIndent(b, "", "  ")
	if err != nil {
		return nil, fmt.Errorf("비콘 직렬화 실패: %w", err)
	}
	return append(raw, '\n'), nil
}

func Decode(raw []byte) (Beacon, error) {
	var b Beacon
	if err := json.Unmarshal(raw, &b); err != nil {
		return Beacon{}, fmt.Errorf("비콘이 JSON 이 아니다(%d바이트): %w", len(raw), err)
	}
	return b, nil
}
