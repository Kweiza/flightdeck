package judge

import (
	"path"
	"slices"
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
	HumanViaArgvAmbig  = "argv_ambig" // 규칙 2: -p · --print 낱말이 있는데 옵션인지 앞 옵션의 값인지 못 가른다(모르는 옵션 · 짧은 옵션 묶음)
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
//  2. argv 의 옵션 토큰에 -p · --print → 아니오(print). 그 낱말이 옵션인지 앞 옵션의 값인지 못 가르면 모름(argv_ambig).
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
	switch PrintMode(o.Argv) {
	case PrintYes:
		return Human{Verdict: HumanNo, Via: HumanViaPrint}
	case PrintUnsure:
		return Human{Verdict: HumanUnknown, Via: HumanViaArgvAmbig}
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

// PrintSense 는 argv 에 -p · --print 옵션이 있나의 답이다(있음 · 없음 · 못 가름).
type PrintSense int

const (
	PrintNo     PrintSense = iota // 옵션 자리에 -p · --print 가 없다
	PrintYes                      // 옵션 자리에 -p · --print 가 있다
	PrintUnsure                   // 그 낱말이 있는데 옵션인지 앞 옵션의 값인지 못 가른다
)

// claudeValueOpts 는 하네스(claude) 명령줄에서 값을 **반드시** 받는 옵션이다(`claude --help` 의 `<값>` · `<값...>`, 그리고 도움말에는
// 안 나오지만 CLI 문서 · SDK 가 쓰는 것 - 둘째 줄). 명령줄 해석기는 이
// 옵션 뒤 낱말을 「-」로 시작해도 값으로 먹는다 - `--append-system-prompt -p` 의 -p 는 시스템 프롬프트 글이다. 여러 값(`<값...>`)은 첫 값만
// 이렇게 먹고 그 뒤로는 「-」로 시작하는 낱말에서 멈추므로 첫 값 하나만 건너뛰면 된다.
var claudeValueOpts = setOf(
	"--add-dir", "--agent", "--agents", "--allowedTools", "--allowed-tools", "--append-system-prompt", "--autocompact", "--betas",
	"--debug-file", "--disallowedTools", "--disallowed-tools", "--effort", "--environment", "--fallback-model", "--file",
	"--input-format", "--json-schema", "--max-budget-usd", "--mcp-config", "--model", "-n", "--name", "--output-format",
	"--permission-mode", "--permission-prompts", "--plugin-dir", "--plugin-url", "--remote-control-session-name-prefix",
	"--session-id", "--setting-sources", "--settings", "--system-prompt", "--system-prompt-snapshot", "--tools",
	"--max-turns", "--permission-prompt-tool", "--system-prompt-file", "--append-system-prompt-file", "--max-thinking-tokens", "--resume-session-at",
)

// claudeNoValueOpts 는 값을 안 먹는 옵션이다: 값이 없는 옵션과, 값이 있어도 「-」로 시작하는 다음 낱말은 안 먹는 옵션(`[값]`)이다.
var claudeNoValueOpts = setOf(
	"--allow-account-switch", "--allow-dangerously-skip-permissions", "--ax-screen-reader", "--bg", "--background", "--bare", "--brief",
	"--chrome", "-c", "--continue", "--dangerously-skip-permissions", "--desktop", "--disable-slash-commands",
	"--exclude-dynamic-system-prompt-sections", "--fork-session", "--forward-subagent-text", "-h", "--help", "--ide",
	"--include-hook-events", "--include-partial-messages", "--no-chrome", "--no-session-persistence", "-p", "--print",
	"--replay-user-messages", "--restricted", "--safe-mode", "--strict-mcp-config", "--tmux", "--verbose", "-v", "--version",
	"--cloud", "-d", "--debug", "--from-pr", "--prompt-suggestions", "--remote-control", "-r", "--resume", "--teleport", "-w", "--worktree",
)

func setOf(xs ...string) map[string]bool {
	m := make(map[string]bool, len(xs))
	for _, x := range xs {
		m[x] = true
	}
	return m
}

// PrintMode 는 하네스 argv(argv[0] 은 실행 파일)의 옵션 자리에 -p · --print 가 있나다. 순수 함수다.
//
// ★ 낱말 하나가 정확히 그 옵션일 때만 후보다. 프롬프트는 argv 한 칸에 통째로 들어오므로 글 속의 「-p」는 옵션이 아니다. `--` 뒤는 위치
// 인자라 안 본다.
// ★ 값을 먹는 옵션(claudeValueOpts) 뒤 낱말은 값이다 - 「-p」 한 낱말이어도 옵션이 아니다. 후보 앞에 모르는 옵션(목록 밖 · `=` 없는
// 「-」 낱말)이나 짧은 옵션 묶음(`-cp`)이 있으면 낱말이 값으로 먹혔는지 못 가르므로 PrintUnsure 다 - 아니오로 기울면 래퍼 아래 -p 작업자가
// 래퍼 짝으로 「예」가 되고 원장의 띄움 기록을 덮는다. 후보가 아예 없으면 PrintNo 다(옵션이 없다는 데는 해석이 필요 없다).
func PrintMode(argv []string) PrintSense {
	if len(argv) < 2 {
		return PrintNo
	}
	unsure := false
	args := argv[1:]
	for i := 0; i < len(args); i++ {
		a := args[i]
		switch {
		case a == "--":
			// 앞에 모르는 옵션이 있었으면 그 옵션이 「--」를 값으로 먹었을 수 있다 - 그 뒤에 후보가 있으면 못 가른다.
			if unsure && (slices.Contains(args[i+1:], "-p") || slices.Contains(args[i+1:], "--print")) {
				return PrintUnsure
			}
			return PrintNo
		case a == "-p" || a == "--print":
			if unsure {
				return PrintUnsure
			}
			return PrintYes
		case len(a) < 2 || a[0] != '-' || strings.Contains(a, "="):
			// 위치 인자(프롬프트) · 「-」 한 글자 · 값을 붙여 쓴 옵션(--model=x) - 다음 낱말을 안 먹는다.
		case claudeValueOpts[a]:
			i++ // 다음 낱말은 값이다
		case claudeNoValueOpts[a]:
		case a[1] != '-' && len(a) > 2:
			// 짧은 옵션 묶음(-cp) - 묶음 속 p 가 -p 인지(-c -p), 앞 글자의 값인지(-r 의 값 p) 못 가른다.
			if strings.ContainsRune(a[1:], 'p') {
				return PrintUnsure
			}
			unsure = true
		default:
			unsure = true // 모르는 옵션 - 다음 낱말을 먹는지 모른다
		}
	}
	return PrintNo
}

// hostBase 는 부모 실행 파일 경로의 basename 이다(빈 경로는 빈 글). procargs2 의 실행 경로는 실행할 때 쓴 경로라 상대 경로일 수 있다.
func hostBase(p string) string {
	p = strings.TrimSpace(p)
	if p == "" {
		return ""
	}
	return path.Base(p)
}
