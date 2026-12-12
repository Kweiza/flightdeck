package window

import (
	"errors"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"
)

// ErrUnsupported 는 이 플랫폼에서 계보를 읽을 수 없다는 뜻이다.
//
// ★ 빈 값이 아니라 오류인 것이 계약이다(internal/service/disk_other.go 선례).
// StartedOf 가 빈 문자열을 내면 대조가 언제나 통과해 pid 재사용 방어가 조용히 사라진다.
var ErrUnsupported = errors.New("이 플랫폼에서는 프로세스 계보를 읽을 수 없다")

// Ancestors 는 pid 에서 위로 올라가며 만난 pid 를 순서대로 낸다(자기 자신을 포함한다).
// 순수 함수다 — 프로세스 표를 인자로 받으므로 시험이 진짜 /proc 을 안 건드린다.
//
// ★ 깊이 제한이 필수다. PPid 가 자기 자신을 가리키는 표(컨테이너 pid 네임스페이스에서
// 실제로 나온다)를 만나면 제한이 없을 때 영원히 돈다.
//
// ★ 중간에 못 읽어도 **읽은 데까지 낸다.** 조상 하나를 못 읽었다고 전부 버리면
// 그 아래에서 이미 찾은 비콘까지 못 쓰게 된다.
func Ancestors(pid int, ppidOf func(int) (int, error), max int) []int {
	if pid <= 0 || max <= 0 {
		return nil
	}
	out := make([]int, 0, max)
	seen := make(map[int]bool, max)
	cur := pid
	for len(out) < max {
		if cur <= 1 || seen[cur] {
			break
		}
		seen[cur] = true
		out = append(out, cur)
		pp, err := ppidOf(cur)
		if err != nil {
			break
		}
		cur = pp
	}
	return out
}

// ── 하네스 관측(사람 손 판정의 재료) ──

// ProcSeal 은 하네스 관측이 읽는 OS 씰 셋이다. 시험이 가짜 프로세스 표를 꽂는다.
type ProcSeal struct {
	PPid func(int) (int, error)
	Exec func(int) (string, error)
	Argv func(int) ([]string, error)
}

// OSProcs 는 이 플랫폼의 씰이다(못 읽는 플랫폼은 셋 다 ErrUnsupported).
func OSProcs() ProcSeal { return ProcSeal{PPid: PPidOf, Exec: ExecPathOf, Argv: ArgvOf} }

// 관측 실패 까닭(ClaudeObs.Why)이다. 빈 글이면 하네스의 argv 와 그 부모를 다 읽었다.
const (
	ClaudeNoPID       = "no_claude_pid"       // 환경에 CLAUDE_PID 가 없거나 pid 꼴이 아니다
	ClaudeNotAncestor = "claude_not_ancestor" // 그 pid 가 이 프로세스의 조상 사슬에 없다(물려받은 남의 환경 · 미지원 플랫폼 · 이 프로세스 자신)
	ClaudeNested      = "claude_nested"       // 이 프로세스와 그 pid 사이에 같은 이름의 하네스가 또 있다(안쪽 하네스가 물려받은 바깥 값)
	ClaudeNoExec      = "no_exec"             // 그 pid 나 사이 프로세스의 실행 경로를 못 읽어 바깥 값인지 못 가린다
	ClaudeNoArgv      = "no_argv"             // 하네스의 argv 를 못 읽었다(부모는 읽었다)
	ClaudeNoParent    = "no_parent"           // 하네스의 부모 pid · 실행 경로를 못 읽었다(권한 · 사라짐)
	ClaudeAdopted     = "adopted"             // 하네스의 부모가 pid 1 이다(부모가 죽어 입양됐다)
	ClaudeBudget      = "budget"              // 예산 안에 못 끝냈다
)

// ClaudeObs 는 하네스(Claude Code) 프로세스 관측이다. PID 가 0 이면 하네스를 검증하지 못했다.
//
// Argv 는 하네스의 구조화된 argv 다(nil = 못 읽음). Host 는 하네스 **부모**의 실행 파일 경로다(빈 글 = 못 읽음 - Why 가 말한다).
// Chain 은 이 프로세스에서 하네스까지의 pid 사슬이다(진단용).
type ClaudeObs struct {
	PID   int
	Argv  []string
	Host  string
	Chain []int
	Why   string
}

// ObserveClaude 는 환경이 알려 준 하네스 pid(claudeEnv - CLAUDE_PID 값)를 이 프로세스(self)의 조상 사슬로 검증하고, 그 하네스의 argv 와
// 부모 실행 경로를 읽는다. 순수 함수다 - 프로세스 표는 seal 로 받는다.
//
// ★ 이름으로 「처음 만나는 claude」를 찾지 않는다. 환경은 자식에게 물려가므로 CLAUDE_PID 만 믿으면 남의 하네스를 잴 수 있고, 이름으로
// 찾으면 claude 가 띄운 claude 에서 엉뚱한 쪽을 잡는다. 환경이 준 pid 가 **내 조상**일 때만 쓴다.
// ★ argv 는 부모를 못 읽어도 낸다 - 「-p 로 띄운 무인 세션」은 부모 없이도 판정된다(judge.HumanDriven 의 규칙 2 가 규칙 3 앞이다).
func ObserveClaude(self int, claudeEnv string, seal ProcSeal, maxDepth int) ClaudeObs {
	pid, err := strconv.Atoi(strings.TrimSpace(claudeEnv))
	if err != nil || pid <= 1 {
		return ClaudeObs{Why: ClaudeNoPID}
	}
	chain := Ancestors(self, seal.PPid, maxDepth)
	at := slices.Index(chain, pid)
	// ★ at == 0 은 그 pid 가 이 프로세스 자신이다 - 조상이 아니다(사이 프로세스 비교의 chain[1:at] 도 서지 않는다).
	if at <= 0 {
		return ClaudeObs{Why: ClaudeNotAncestor}
	}
	// ★ 사이에 같은 이름의 하네스가 또 있으면 CLAUDE_PID 는 안쪽 하네스가 물려받은 바깥 하네스의 값이다 - 그대로 쓰면 바깥 세션의
	// argv · 부모로 안쪽(대개 -p 작업자)을 판정한다. 하네스는 자기 훅에 자기 pid 를 주므로(실측) 지금은 안 나오는 꼴이지만, 그 약속이
	// 바뀌어도 조용한 거짓 양성 대신 모름이 되게 막는다. 이름 비교는 모름 쪽으로만 쓴다.
	// ★ 이름을 못 읽은 것은 「이름이 다른 것」이 아니다 - 비교할 이름(그 pid · 사이 프로세스) 하나라도 못 읽으면 바깥 값이 아니라고 말할
	// 수 없으므로 모름이다. 사이가 없으면(at == 1) 비교할 것이 없다.
	if at > 1 {
		name := execBase(seal, pid)
		if name == "" {
			return ClaudeObs{Why: ClaudeNoExec}
		}
		for _, mid := range chain[1:at] {
			switch execBase(seal, mid) {
			case "":
				return ClaudeObs{Why: ClaudeNoExec}
			case name:
				return ClaudeObs{Why: ClaudeNested}
			}
		}
	}
	o := ClaudeObs{PID: pid, Chain: chain[:at+1]}
	if argv, err := seal.Argv(pid); err == nil && len(argv) > 0 {
		o.Argv = argv
	}
	pp, err := seal.PPid(pid)
	switch {
	case err != nil || pp <= 0:
		o.Why = ClaudeNoParent
		return o
	case pp == 1:
		o.Why = ClaudeAdopted
		return o
	}
	host, err := seal.Exec(pp)
	if err != nil || strings.TrimSpace(host) == "" {
		o.Why = ClaudeNoParent
		return o
	}
	// 부모는 읽었는데 argv 를 못 읽었으면 그 까닭을 진단에 남긴다(판정은 argv 가 nil 이라 이미 모름이다).
	if o.Argv == nil {
		o.Why = ClaudeNoArgv
	}
	o.Host = host
	return o
}

// execBase 는 pid 의 실행 파일 basename 이다(못 읽으면 빈 글).
func execBase(seal ProcSeal, pid int) string {
	p, err := seal.Exec(pid)
	if err != nil || strings.TrimSpace(p) == "" {
		return ""
	}
	return filepath.Base(p)
}

// ObserveClaudeWithin 은 ObserveClaude 를 예산 budget 안에서만 기다린다. 넘으면 Why 가 ClaudeBudget 인 빈 관측이다(훅은 짧게 사는
// 프로세스라 늦게 끝나는 고루틴은 그대로 버린다 - 결과는 안 쓴다).
func ObserveClaudeWithin(budget time.Duration, self int, claudeEnv string, seal ProcSeal, maxDepth int) ClaudeObs {
	done := make(chan ClaudeObs, 1)
	go func() { done <- ObserveClaude(self, claudeEnv, seal, maxDepth) }()
	t := time.NewTimer(budget)
	defer t.Stop()
	select {
	case o := <-done:
		return o
	case <-t.C:
		return ClaudeObs{Why: ClaudeBudget}
	}
}
