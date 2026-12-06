package judge

import (
	"strconv"
	"strings"
)

// 플러그인 판 규칙 - 판 꼴 · 비교 · 캐시에서 고르기 · fd agent 서비스의 후보 판정의 한 벌이다.
//
// ★ 판 고르기는 두 진입점에 산다: Go 쪽(훅의 후보 판정 · install 의 내림 판정 · doctor 의 「설치본 판」)과 codex 훅의 고정 진입점
//   (cmd/fd/assets/fd-hook - Go 바이너리를 고르기 **전에** 돌아 이 함수를 못 부른다). 그래서 셸 쪽은 이 규칙을 그대로 옮겨 적고,
//   한 표 시험(cmd/fd 의 TestPluginPickRuleSharedWithFdHook)이 이 함수와 실제 스크립트를 같은 표로 돈다 - 한쪽만 바뀌면 빨갛다.

// PluginVersion 은 플러그인 판(major.minor.patch)이다.
type PluginVersion struct{ Major, Minor, Patch int }

func (v PluginVersion) String() string {
	return strconv.Itoa(v.Major) + "." + strconv.Itoa(v.Minor) + "." + strconv.Itoa(v.Patch)
}

// ParsePluginVersion 은 판 글을 읽는다. 꼴은 숫자 1~6 자리 셋을 점으로 이은 것뿐이다 - 접미(-rc1 · +build)는 거절한다(떼고 읽으면 다른 두
// 판이 같은 판이 된다).
func ParsePluginVersion(s string) (PluginVersion, bool) {
	parts := strings.Split(s, ".")
	if len(parts) != 3 {
		return PluginVersion{}, false
	}
	var n [3]int
	for i, p := range parts {
		if len(p) == 0 || len(p) > 6 {
			return PluginVersion{}, false
		}
		for _, c := range p {
			if c < '0' || c > '9' {
				return PluginVersion{}, false
			}
		}
		n[i], _ = strconv.Atoi(p)
	}
	return PluginVersion{n[0], n[1], n[2]}, true
}

// ComparePluginVersion 은 a 와 b 의 차례다(-1 · 0 · 1).
func ComparePluginVersion(a, b PluginVersion) int {
	for _, d := range [3]int{a.Major - b.Major, a.Minor - b.Minor, a.Patch - b.Patch} {
		switch {
		case d < 0:
			return -1
		case d > 0:
			return 1
		}
	}
	return 0
}

// PluginCand 는 플러그인 캐시의 판 디렉토리 하나다(Dir 는 그 판 디렉토리 이름 - 판 글).
type PluginCand struct {
	Path     string
	Dir      string
	Orphaned bool // Claude Code 가 지울 판으로 단 표지(.orphaned_at)가 있다
	Runnable bool // bin/fd 가 실행 가능한 파일이다
}

// PickPluginVersion 은 캐시의 판들 가운데 고를 하나의 차례 번호다(없으면 -1). 실행 가능하고 · 고아가 아니고 · 판 꼴이 맞는 것 가운데 가장 높은 판,
// 같은 판이면 앞의 것(부르는 쪽이 경로 순으로 준다 - 셸 glob 과 같은 차례).
func PickPluginVersion(cands []PluginCand) int {
	best, bestV := -1, PluginVersion{}
	for i, c := range cands {
		v, ok := ParsePluginVersion(c.Dir)
		if !ok || c.Orphaned || !c.Runnable {
			continue
		}
		if best < 0 || ComparePluginVersion(v, bestV) > 0 {
			best, bestV = i, v
		}
	}
	return best
}

// AgentRootSide 는 fd agent 서비스가 다루는 플러그인 루트 하나의 관측이다.
type AgentRootSide struct {
	Path     string // 실경로(비면 없음)
	Version  string // plugin.json 의 판 글(못 읽었으면 빈 글)
	Healthy  bool   // 디렉토리 · 실행 가능한 bin/fd · 읽히는 plugin.json 이 다 있다
	Checkout bool   // 루트나 그 조상(HOME 까지)에 .git 이 있다 - 저장소 체크아웃
	Orphaned bool   // .orphaned_at 이 있다
}

// AgentAdvanceIn 은 훅이 서비스 후보(next)를 낼지 정하는 입력이다.
type AgentAdvanceIn struct {
	Installed  bool // service.json 이 있고 읽힌다
	Pinned     bool // 사람이 --pin 으로 판을 고정했다
	Dev        bool // 사람이 --dev 로 저장소 체크아웃을 걸었다
	Mine       AgentRootSide
	Root       AgentRootSide // 검증된 값(launch 가 탄다)
	Next       AgentRootSide // 지금 후보(없으면 Path 가 빈 글)
	MineFailed bool          // next.failed 가 바로 내 (루트, 판)이다
	NextFailed bool          // next.failed 가 지금 후보의 (루트, 판)이다
}

// AgentRootAdvance 는 SessionStart 훅이 자기 플러그인 루트를 fd agent 서비스의 후보(next)로 낼지다. 순수 함수다.
//
// 후보는 검증 전 값이다 - 도는 agent 의 selfwatch(또는 root 가 깨졌을 때 launch)가 그 판의 selfcheck 로 잰 뒤에만 root 가 된다. 그래서
// 여기는 「올라가는 쪽으로만 · 이 기기에서 훅이 돈 판만」을 지킨다: 낮은 판 · 고아 판 · 체크아웃 · 이미 진 판은 안 낸다.
func AgentRootAdvance(in AgentAdvanceIn) (bool, string) {
	mv, mok := ParsePluginVersion(in.Mine.Version)
	switch {
	case !in.Installed:
		return false, "서비스가 안 깔렸다"
	case in.Pinned:
		return false, "사람이 판을 고정했다(--pin)"
	case in.Dev:
		return false, "저장소 체크아웃을 걸었다(--dev)"
	case in.Mine.Path == "" || !mok || !in.Mine.Healthy:
		return false, "내 루트 · 판을 못 읽었다"
	case in.Mine.Checkout:
		return false, "내 루트가 저장소 체크아웃이다"
	case in.Mine.Orphaned:
		return false, "내 판이 고아 표지를 달았다"
	case in.MineFailed:
		return false, "내 판은 이미 검증에 졌다"
	case in.Mine.Path == in.Root.Path:
		return false, "이미 내 판을 돈다"
	case in.Mine.Path == in.Next.Path:
		return false, "이미 후보다"
	}
	if nv, ok := ParsePluginVersion(in.Next.Version); ok && in.Next.Path != "" && !in.NextFailed && in.Next.Healthy && ComparePluginVersion(nv, mv) >= 0 {
		return false, "더 높거나 같은 판이 이미 후보다"
	}
	if !in.Root.Healthy {
		return true, "가리키는 판이 깨졌다"
	}
	if in.Root.Checkout {
		return true, "가리키는 판이 저장소 체크아웃이다"
	}
	rv, ok := ParsePluginVersion(in.Root.Version)
	if !ok || ComparePluginVersion(rv, mv) < 0 {
		return true, "내 판이 더 높다"
	}
	return false, "가리키는 판이 같거나 더 높다"
}
