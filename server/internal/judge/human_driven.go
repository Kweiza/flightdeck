package judge

import (
	"path"
	"strings"
)

// 「사람 손」: 이 세션은 사람이 프롬프트를 치는 세션인가(DESIGN 「사람 손」).
//
// CLAUDE_CODE_SESSION_ATTENDED 는 하네스의 입력 모드를 말할 뿐이다. 데스크톱 래퍼는 stream-json 으로 claude 를 띄우므로 0 이고, 환경은
// 자식에게 물려가므로 환경만으로는 「래퍼가 직접 띄운 사람 세션」과 「그 세션이 띄운 무인 자식」을 못 가른다. 그래서 훅이 자기
// 하네스 프로세스(환경의 pid 를 조상 사슬로 검증)의 부모 실행 파일과 구조화된 argv 를 한 번 재고(window.ObserveClaude), 여기서
// 예 · 아니오 · 모름으로 접는다.
//
// ★ 판정은 라우팅(받는 곳 · 물은 대화)만 가르고 권한 근거가 아니다 - 같은 기기 자격을 나눠 쓰는 프로세스의 자기 관측이다.

// HumanVerdict 는 사람 손 판정 값이다.
type HumanVerdict string

const (
	HumanYes     HumanVerdict = "yes"
	HumanNo      HumanVerdict = "no"
	HumanUnknown HumanVerdict = "unknown"
)

// 판정 근거(Human.Via)다. 낱말은 진단(fd doctor)에 그대로 나간다.
const (
	HumanViaEnv        = "env"        // 규칙 1: 하네스가 스스로 대화형이라 했다(ATTENDED=1)
	HumanViaPrint      = "print"      // 규칙 2: 구조화된 argv 의 옵션 토큰에 -p · --print
	HumanViaUnobserved = "unobserved" // 규칙 3: 하네스 argv · 그 부모를 못 쟀다(또는 부모가 입양 뿌리)
	HumanViaWrapper    = "wrapper"    // 규칙 4: 알려진 래퍼 짝(entrypoint + 부모 실행 파일 basename)
	HumanViaLegacy     = "legacy"     // 규칙 5: 옛 규칙(ATTENDED 값, 없으면 entrypoint == cli) - 끄는 손잡이도 이것 하나
)

// HumanWrapper 는 사람용 데스크톱 래퍼 짝이다: 하네스 환경의 CLAUDE_CODE_ENTRYPOINT 와 하네스 부모 실행 파일의 basename 이 **둘 다**
// 맞아야 한다. entrypoint 는 래퍼 아래 모든 자손이 물려받으므로 혼자로는 거짓 양성이다(셸로 띄운 claude 도 같은 값을 지닌다).
type HumanWrapper struct {
	Entrypoint string `json:"entrypoint"`
	Parent     string `json:"parent"`
}

// DefaultHumanWrappers 는 기본 래퍼 짝이다. 설정이 더할 수는 있어도 뺄 수는 없다(cmd/fd 의 humanConfig).
var DefaultHumanWrappers = []HumanWrapper{{Entrypoint: "orca", Parent: "orca-provider-exec"}}

// humanAdoptRoots 는 부모가 죽은 하네스를 입양하는 뿌리 프로세스 이름이다 - 그 부모는 띄운 쪽이 아니므로 관측 실패다.
var humanAdoptRoots = map[string]bool{"launchd": true, "init": true, "systemd": true}

// HumanObs 는 판정 재료다.
//
// Attended 는 환경 CLAUDE_CODE_SESSION_ATTENDED(nil = 없음), Entrypoint 는 CLAUDE_CODE_ENTRYPOINT 다. Argv 는 하네스의 구조화된 argv
// (nil = 못 읽음), Host 는 하네스 부모의 실행 파일 경로(빈 글 = 못 읽음)다. Legacy 는 끄는 손잡이(human_driven: legacy)다.
type HumanObs struct {
	Attended   *string
	Entrypoint string
	Argv       []string
	Host       string
	Wrappers   []HumanWrapper
	Legacy     bool
}

// Human 은 판정이다.
type Human struct {
	Verdict HumanVerdict
	Via     string
}

// HumanDriven 은 사람 손 판정이다. 순수 함수다. 위에서 처음 맞는 규칙이 이긴다:
//
//  1. ATTENDED == "1" → 예(env). 하네스는 자기 ATTENDED 를 스스로 정해 -p 자식에게 1 이 새지 않는다(실측) - 그래서 좁히지 않는다.
//  2. argv 의 옵션 토큰에 -p · --print → 아니오(print).
//  3. 하네스 argv · 부모를 못 쟀다 · 부모가 입양 뿌리(launchd · init · systemd) → 모름(unobserved). argv 를 못 읽었으면 -p 인지 모르므로
//     래퍼 짝으로 예를 내지 않는다.
//  4. entrypoint 와 부모 basename 이 같은 래퍼 짝 → 예(wrapper).
//  5. 그 밖 → 옛 규칙(legacy).
//
// 끄는 손잡이(Legacy)면 규칙 5 하나다. CLAUDE_CODE_CHILD_SESSION 은 안 쓴다 - claude 가 자기 자식(훅 · 셸)에게 늘 1 로 주어 아무것도
// 못 가른다(실측).
func HumanDriven(o HumanObs) Human {
	if o.Legacy {
		return legacyHuman(o)
	}
	if o.Attended != nil && strings.TrimSpace(*o.Attended) == "1" {
		return Human{Verdict: HumanYes, Via: HumanViaEnv}
	}
	if PrintMode(o.Argv) {
		return Human{Verdict: HumanNo, Via: HumanViaPrint}
	}
	host := hostBase(o.Host)
	if o.Argv == nil || host == "" || humanAdoptRoots[host] {
		return Human{Verdict: HumanUnknown, Via: HumanViaUnobserved}
	}
	entry := strings.TrimSpace(o.Entrypoint)
	for _, w := range o.Wrappers {
		if w.Entrypoint != "" && w.Parent != "" && entry == w.Entrypoint && host == w.Parent {
			return Human{Verdict: HumanYes, Via: HumanViaWrapper}
		}
	}
	return legacyHuman(o)
}

// legacyHuman 은 옛 규칙이다(0.106 까지의 sessionAttended 그대로): ATTENDED 가 있으면 그 값이 "1" 인가, 없으면 entrypoint 가 cli 인가.
func legacyHuman(o HumanObs) Human {
	yes := false
	if o.Attended != nil {
		yes = strings.TrimSpace(*o.Attended) == "1"
	} else {
		yes = strings.TrimSpace(o.Entrypoint) == "cli"
	}
	if yes {
		return Human{Verdict: HumanYes, Via: HumanViaLegacy}
	}
	return Human{Verdict: HumanNo, Via: HumanViaLegacy}
}

// Attended 는 원장에 적을 값이다: 예 → 참, 아니오 → 거짓, 모름 → nil(적지 않는다 - 앞서 적힌 값을 덮지 않는다).
func (h Human) Attended() *bool {
	switch h.Verdict {
	case HumanYes:
		v := true
		return &v
	case HumanNo:
		v := false
		return &v
	}
	return nil
}

// Routing 은 받는 곳 · 배너(조정 세션인가)에 쓸 값이다: 모름이면 옛 규칙의 값으로 메운다 - 라우팅은 오늘 동작 그대로 둔다.
func (h Human) Routing(o HumanObs) bool {
	if h.Verdict == HumanUnknown {
		return legacyHuman(o).Verdict == HumanYes
	}
	return h.Verdict == HumanYes
}

// PrintMode 는 하네스 argv(argv[0] 은 실행 파일)의 옵션 토큰에 -p · --print 가 있나다. 순수 함수다.
//
// ★ 낱말 하나가 정확히 그 옵션일 때만이다. 프롬프트는 argv 한 칸에 통째로 들어오므로 글 속의 「-p」는 옵션이 아니다. `--` 뒤는 위치
// 인자라 안 본다. 옵션 값 자리에 우연히 「-p」 한 낱말만 온 드문 경우는 아니오로 기운다 - 그 손해는 받는 곳이 안 생기는 것뿐이다.
func PrintMode(argv []string) bool {
	if len(argv) < 2 {
		return false
	}
	for _, a := range argv[1:] {
		switch a {
		case "--":
			return false
		case "-p", "--print":
			return true
		}
	}
	return false
}

// hostBase 는 부모 실행 파일 경로의 basename 이다(빈 경로는 빈 글). procargs2 의 실행 경로는 실행할 때 쓴 경로라 상대 경로일 수 있다.
func hostBase(p string) string {
	p = strings.TrimSpace(p)
	if p == "" {
		return ""
	}
	return path.Base(p)
}
