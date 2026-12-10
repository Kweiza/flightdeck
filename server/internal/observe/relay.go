package observe

import (
	"slices"
	"strings"
	"time"
)

// 훅 → fd agent 넘기기의 순수 판정(설계 「fd agent 의 관측 루프」). 파일 I/O 는 cmd/fd 의 agent 상태 폴더 helper(잰 핸들)가 한다 - 이
// 패키지는 꼴 · 이름 · 판정만 갖는다.
//
//	<상태>/agent/relay/beat/<destKey>-<nameKey>.json   맥박 - 그 서버 agent 의 맥박 writer 하나만 쓴다
//	<상태>/agent/relay/wake/<destKey>-<repoKey>.json   깨움 - 훅이 저장소마다 덮어쓴다(잠금 없음), agent 는 읽기만

// BeatState 는 맥박이 알리는 점유 상태다.
type BeatState string

const (
	BeatServing   BeatState = "serving"   // 점유를 쥐고 관측 루프가 최근에 진척했다
	BeatPending   BeatState = "pending"   // 아직 점유 미확인(시작 · 재차지 · 확인 만료 뒤) - 기한(agent 가 정한다) 안
	BeatStuck     BeatState = "stuck"     // 점유 미확인이 기한을 넘었다 - 훅은 agent 없음으로 보고 지금처럼 자식을 띄운다
	BeatElsewhere BeatState = "elsewhere" // 다른 실행이 이 기기를 쥐었다(409 agent_conflict) - 기한 없이 이 폴더의 훅을 막는다
	BeatOff       BeatState = "off"       // agent 의 자동 관측이 꺼졌다(맥박은 실효 상태를 진단에 알릴 뿐 - 훅은 자식 갈래)
)

const (
	// BeatSchema 는 맥박 · 깨움 꼴의 판이다.
	BeatSchema = 1
	// BeatEvery 는 맥박 writer 의 주기다.
	BeatEvery = 5 * time.Second
	// BeatFresh 는 맥박이 살아 있다고 보는 나이 상한이다. 넘으면 훅은 지금처럼 분리 자식을 띄운다 - 복구 시간이 아니라 맥박 만료다.
	BeatFresh = 15 * time.Second
	// WakeActive 는 깨움이 이 안이면 그 저장소를 「활동 있음」으로 보는 창이다.
	WakeActive = 10 * time.Minute
	// BeatReposMax 는 맥박에 싣는 저장소 열쇠 수 상한이다(agent 대상 상한과 같다).
	BeatReposMax = 64
	// BeatBytesMax · WakeBytesMax 는 읽기 상한이다.
	BeatBytesMax = 4 << 10
	WakeBytesMax = 256
)

// AgentBeat 는 맥박 파일의 꼴이다. 경로 · 토큰 · 프로젝트 이름은 싣지 않는다(저장소는 해시 열쇠).
type AgentBeat struct {
	Schema int       `json:"schema"`
	Dest   string    `json:"dest"`
	Server string    `json:"server"`
	State  BeatState `json:"state"`
	PID    int       `json:"pid"`
	At     time.Time `json:"at"`
	Repos  []string  `json:"repos"` // serving · pending · stuck 일 때 맡은 저장소 열쇠(정렬, 상한 BeatReposMax)
	// On · OnBy 는 agent 프로세스가 본 자동 관측 스위치와 그것을 정한 자리(AutoSource)다 - 서비스 agent 는 셸의 FD_OBSERVE 를 못 보므로
	// 진단은 셸 값이 아니라 이것으로 agent 의 실효 상태를 말한다.
	On   bool   `json:"on"`
	OnBy string `json:"on_by,omitempty"`
}

// Wake 는 깨움 파일의 꼴이다 - 저장소 열쇠는 이름에 있고 내용은 시각뿐이다.
type Wake struct {
	Schema int       `json:"schema"`
	At     time.Time `json:"at"`
}

// HandVerdict 는 훅이 이 대상을 어떻게 할지다.
type HandVerdict int

const (
	HandChild HandVerdict = iota // 맥박 없음 · 낡음 · 꼴 다름 · 이 저장소를 안 맡음 → 지금처럼 분리 자식
	HandWake                     // serving 이고 이 저장소를 맡음 · pending(기한 안 - 저장소 무관) → 깨움 파일만
	HandNone                     // elsewhere → 아무것도 안 함(이긴 상태 폴더의 agent 가 이 기기의 관측을 맡는다)
)

// BeatName 은 (목적지, 서버 이름) 의 맥박 파일 이름이다.
func BeatName(dest, server string) string { return DestKey(dest) + "-" + keyOf(server, 16) + ".json" }

// WakePrefix 는 목적지의 깨움 파일 이름 머리다.
func WakePrefix(dest string) string { return DestKey(dest) + "-" }

// WakeName 은 (목적지, 저장소 열쇠) 의 깨움 파일 이름이다.
func WakeName(dest, repoKey string) string { return WakePrefix(dest) + repoKey + ".json" }

// WakeKey 는 깨움 파일 이름에서 저장소 열쇠를 꺼낸다(목적지 머리 · 꼴이 다르면 거짓).
func WakeKey(dest, name string) (string, bool) {
	k, ok := strings.CutPrefix(name, WakePrefix(dest))
	if !ok {
		return "", false
	}
	k, ok = strings.CutSuffix(k, ".json")
	if !ok || len(k) != 32 || strings.Trim(k, "0123456789abcdef") != "" {
		return "", false
	}
	return k, true
}

// BeatAlive 는 맥박이 지금 살아 있는 이 목적지 · 서버의 것인가다. 순수 함수다. 미래 시각은 거짓이다(within).
func BeatAlive(b AgentBeat, ok bool, dest, server string, now time.Time) bool {
	return ok && b.Schema == BeatSchema && b.Dest == dest && b.Server == server && within(b.At, now, BeatFresh)
}

// JudgeHand 는 맥박이 대상 t 에 무엇을 말하는가다. 순수 함수다. elsewhere 맥박에는 저장소를 안 따진다 - 진 상태 폴더의 훅은 어느 저장소에도
// 자식을 띄우지 않는다. pending 도 저장소를 안 따진다 - 점유가 정해지기 전(첫 차지 · 대상 목록 전)에 진 폴더가 될 수 있는 훅이 자식을
// 띄우지 않게(깨움은 agent 가 대상을 다시 짓게 한다). stuck(기한을 넘긴 pending) · off 는 자식 갈래다 - agent 가 관측을 못 하는 동안 관측이
// 0 이 되지 않게.
func JudgeHand(b AgentBeat, ok bool, t Target, now time.Time) HandVerdict {
	if !BeatAlive(b, ok, t.Dest, t.ServerName, now) {
		return HandChild
	}
	switch b.State {
	case BeatElsewhere:
		return HandNone
	case BeatPending:
		return HandWake
	case BeatServing:
		if slices.Contains(b.Repos, RepoKey(t.CommonDir)) {
			return HandWake
		}
	}
	return HandChild
}
