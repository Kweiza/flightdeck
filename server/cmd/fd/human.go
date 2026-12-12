package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/kweiza/flightdeck/internal/judge"
	"github.com/kweiza/flightdeck/internal/window"
)

// 사람 손 판정의 클라이언트 겉(DESIGN 「사람 손」). 판정은 judge.HumanDriven 하나고, 여기는 이 프로세스의 환경 · 하네스 관측 · 설정을
// 그 재료로 옮겨 **훅 하나에 한 번만** 잰다(App.human). 받는 곳 · 배너(coordinatorSkip - SessionStart 에서 여러 번 불린다) · 띄움
// 관측(launchObservation)이 같은 값을 쓴다 - 값이 갈리면 받는 곳 등록과 띄움 기록의 attended 가 어긋난다.

// 끄는 손잡이 · 래퍼 짝을 더하는 환경 변수다. ~/.claude/settings.json 의 env 로 주면 훅이 받는다(셸 프로필은 데스크톱 래퍼가 안 읽는다).
const (
	EnvHumanDriven   = "FD_HUMAN_DRIVEN"   // "legacy" 면 옛 규칙 하나로 판정한다
	EnvHumanWrappers = "FD_HUMAN_WRAPPERS" // "entrypoint:부모실행파일[,entrypoint:부모실행파일…]" - 기본 짝에 더한다
)

// humanDrivenLegacy 는 끄는 손잡이의 값이다(설정 human_driven · 환경 FD_HUMAN_DRIVEN).
const humanDrivenLegacy = "legacy"

// humanBudget 은 하네스 관측 한 번의 예산이다(시스템 호출 몇 번이라 짧다 - 훅 예산을 먹지 않게 넉넉한 상한만 둔다). humanDepth 는 조상 걷기 깊이다.
const (
	humanBudget = 50 * time.Millisecond
	humanDepth  = 24
)

// HumanConfigName 은 설정 폴더(config.json 옆)의 사람 손 설정 파일 이름이다.
//
// ★ config.json 에 두지 않는다. 그 파일은 옛 판 · 새 판 fd setup 이 모두 판 1 꼴(url · token)로 다시 쓰므로 모르는 칸이 한 번의 setup 에
// 지워진다(config.go 머리말). 이 파일은 fd 가 읽기만 하고 쓰지 않는다 - 사람이 손으로 둔다.
const HumanConfigName = "human.json"

// humanFile 은 human.json 의 꼴이다.
type humanFile struct {
	HumanDriven   string               `json:"human_driven,omitempty"`
	HumanWrappers []judge.HumanWrapper `json:"human_wrappers,omitempty"`
}

// humanConfig 는 판정 설정의 실효값이다. Warn 은 못 읽은 것(파일 깨짐 · 모르는 값)이다 - fd doctor 가 찍는다.
type humanConfig struct {
	Legacy   bool
	Wrappers []judge.HumanWrapper
	Source   string
	Warn     string
}

// humanFileMax 는 human.json 크기 상한이다(래퍼 짝 몇 줄 - 넘으면 읽지 않는다).
const humanFileMax = 64 << 10

// loadHumanConfig 는 설정 파일과 환경을 합친다: 환경이 파일을 이기고(끄는 손잡이), 래퍼 짝은 기본 · 파일 · 환경을 모두 더한다.
// 깨진 파일 · 모르는 값은 경고와 함께 기본(켬)으로 읽는다 - 판정을 막지 않는다.
//
// ★ 환경이 끄는 손잡이(FD_HUMAN_DRIVEN=legacy)면 파일을 아예 안 연다 - 손잡이는 파일 자리가 이상할 때(막히는 FIFO · 거대한 파일)의
// 복구 길이기도 하다. 옛 규칙은 래퍼 짝을 안 쓰므로 파일에서 읽을 것도 없다.
func loadHumanConfig(env func(string) (string, bool), home string) humanConfig {
	cfg := humanConfig{Wrappers: append([]judge.HumanWrapper(nil), judge.DefaultHumanWrappers...), Source: "기본"}
	envMode, _ := env(EnvHumanDriven)
	envMode = strings.TrimSpace(envMode)
	mode := ""
	if envMode == humanDrivenLegacy {
		cfg.Source, mode = EnvHumanDriven, envMode
	} else {
		cp, _ := ConfigPath(env, home)
		path := filepath.Join(filepath.Dir(cp), HumanConfigName)
		f, found, warn := readHumanFile(path)
		cfg.Warn = warn
		if found {
			cfg.Source = path
			mode = f.HumanDriven
			cfg.Wrappers = appendWrappers(cfg.Wrappers, f.HumanWrappers)
		}
		if envMode != "" {
			cfg.Source, mode = EnvHumanDriven, envMode
		}
	}
	switch strings.TrimSpace(mode) {
	case "":
	case humanDrivenLegacy:
		cfg.Legacy = true
	default:
		cfg.Warn = joinWarn(cfg.Warn, fmt.Sprintf("human_driven 값 %q 를 모른다 - 켠 채로 둔다(끄려면 %q)", clip(mode, 40), humanDrivenLegacy))
	}
	if v, ok := env(EnvHumanWrappers); ok {
		ws, bad := parseHumanWrappers(v)
		cfg.Wrappers = appendWrappers(cfg.Wrappers, ws)
		if bad != "" {
			cfg.Warn = joinWarn(cfg.Warn, fmt.Sprintf("%s 의 %q 를 못 읽었다(꼴: entrypoint:부모실행파일)", EnvHumanWrappers, clip(bad, 80)))
		}
	}
	return cfg
}

// readHumanFile 은 human.json 을 읽는다. 없으면 found 거짓 · 경고 없음, 못 쓸 것(일반 파일 아님 · 상한 넘음 · 깨짐)은 경고와 함께 found 거짓이다.
//
// ★ 훅의 길이다 - 막히면 안 된다. FIFO · 장치 같은 자리는 막히지 않게 열고(nonblockOpenFlag) 연 핸들로 일반 파일인지 잰 뒤에만 읽는다.
// 크기는 읽기 양으로 막는다(상한 + 1 바이트까지만 읽는다 - 재고 나서 자라는 파일도 같다). 주인 · 권한은 안 본다 - 비밀이 없는, 사람이 둔
// 설정이다.
func readHumanFile(path string) (f humanFile, found bool, warn string) {
	what := "사람 손 설정 " + HumanConfigName
	fail := func(why string) (humanFile, bool, string) {
		return humanFile{}, false, fmt.Sprintf("%s 을 안 읽는다(%s): %s", what, clip(path, 200), clip(why, 200))
	}
	h, err := os.OpenFile(path, os.O_RDONLY|nonblockOpenFlag, 0)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return humanFile{}, false, ""
		}
		return fail(err.Error())
	}
	defer h.Close()
	fi, err := h.Stat()
	switch {
	case err != nil:
		return fail(err.Error())
	case !fi.Mode().IsRegular():
		return fail("일반 파일이 아니다(" + fi.Mode().Type().String() + ")")
	}
	b, err := io.ReadAll(io.LimitReader(h, humanFileMax+1))
	switch {
	case err != nil:
		return fail(err.Error())
	case len(b) > humanFileMax:
		return fail(fmt.Sprintf("상한 %d 바이트를 넘는다", humanFileMax))
	}
	if err := json.Unmarshal(b, &f); err != nil {
		return humanFile{}, false, fmt.Sprintf("%s 을 해석하지 못했다(%s): %s", what, clip(path, 200), clip(err.Error(), 200))
	}
	return f, true, ""
}

// parseHumanWrappers 는 "entrypoint:부모[,entrypoint:부모…]" 를 푼다. 못 읽은 첫 조각을 bad 로 낸다. 순수 함수다.
func parseHumanWrappers(v string) (ws []judge.HumanWrapper, bad string) {
	for _, part := range strings.Split(v, ",") {
		part = strings.TrimSpace(part)
		if part == "" {
			continue
		}
		e, p, ok := strings.Cut(part, ":")
		e, p = strings.TrimSpace(e), strings.TrimSpace(p)
		if !ok || e == "" || p == "" || strings.ContainsAny(p, `/\`) {
			if bad == "" {
				bad = part
			}
			continue
		}
		ws = append(ws, judge.HumanWrapper{Entrypoint: e, Parent: p})
	}
	return ws, bad
}

// appendWrappers 는 빈 칸이 없는 짝만 더한다(빈 짝은 judge 도 안 맞추지만 진단에 빈 줄을 안 남긴다).
func appendWrappers(dst, add []judge.HumanWrapper) []judge.HumanWrapper {
	for _, w := range add {
		if strings.TrimSpace(w.Entrypoint) != "" && strings.TrimSpace(w.Parent) != "" {
			dst = append(dst, judge.HumanWrapper{Entrypoint: strings.TrimSpace(w.Entrypoint), Parent: strings.TrimSpace(w.Parent)})
		}
	}
	return dst
}

// probeClaude 는 하네스 관측 씰이다(CLAUDE_PID 값 → 관측). 시험이 바꿔 끼워 몇 번 불렸는지 · 어떤 관측을 받았는지를 정한다.
var probeClaude = func(claudePID string) window.ClaudeObs {
	return window.ObserveClaudeWithin(humanBudget, os.Getpid(), claudePID, window.OSProcs(), humanDepth)
}

// humanResult 는 이 프로세스의 사람 손 판정 한 벌이다(재료 · 관측 · 판정 · 설정).
type humanResult struct {
	Obs     judge.HumanObs
	Claude  window.ClaudeObs
	Verdict judge.Human
	Config  humanConfig
}

// human 은 이 프로세스의 사람 손 판정이다. 처음 부를 때 한 번만 재고 기억한다(훅 프로세스 하나 = 훅 호출 하나).
//
// ★ 끄는 손잡이면 하네스를 재지 않는다 - 옛 규칙은 환경만 본다.
func (a *App) human() humanResult {
	if a.humanRes != nil {
		return *a.humanRes
	}
	cfg := loadHumanConfig(a.env, homeDir(a.env))
	o := judge.HumanObs{Wrappers: cfg.Wrappers, Legacy: cfg.Legacy}
	if v, ok := a.env("CLAUDE_CODE_SESSION_ATTENDED"); ok {
		o.Attended = &v
	}
	o.Entrypoint, _ = a.env("CLAUDE_CODE_ENTRYPOINT")
	var c window.ClaudeObs
	if !cfg.Legacy {
		pid, _ := a.env("CLAUDE_PID")
		c = probeClaude(pid)
		o.Argv, o.Host = c.Argv, c.Host
	}
	r := humanResult{Obs: o, Claude: c, Verdict: judge.HumanDriven(o), Config: cfg}
	a.humanRes = &r
	return r
}

// routingAttended 는 받는 곳 · 배너가 쓸 「사람이 연 세션인가」다(모름은 옛 규칙 값 - judge.Human.Routing).
func (a *App) routingAttended() bool {
	r := a.human()
	return r.Verdict.Routing(r.Obs)
}

// humanDoctorLine 은 fd doctor 의 사람 손 한 줄이다: 판정 · 근거 · 하네스까지의 사슬(실행 파일 basename) · 받는 소켓 유무. 사슬 이름은
// 이 진단에서만 따로 읽는다(판정 경로는 이름을 안 쓴다).
func (a *App) humanDoctorLine(execOf func(int) (string, error)) string {
	r := a.human()
	var b strings.Builder
	fmt.Fprintf(&b, "  사람 손 판정 %s (%s)", r.Verdict.Verdict, r.Verdict.Via)
	switch {
	case r.Config.Legacy:
		fmt.Fprintf(&b, " · 끔(%s, %s)", humanDrivenLegacy, r.Config.Source)
	case r.Claude.Why != "":
		fmt.Fprintf(&b, " · 하네스 관측 실패 %s", r.Claude.Why)
	}
	if len(r.Claude.Chain) > 0 {
		names := make([]string, 0, len(r.Claude.Chain)+1)
		for _, pid := range r.Claude.Chain {
			names = append(names, procName(execOf, pid))
		}
		if r.Claude.Host != "" {
			names = append(names, filepath.Base(r.Claude.Host))
		}
		b.WriteString(" · 하네스 사슬 " + strings.Join(names, " → "))
	}
	sock, _ := a.env(EnvMessagingSocket)
	b.WriteString(" · 받는 소켓 " + map[bool]string{true: "있음", false: "없음"}[strings.TrimSpace(sock) != ""])
	if r.Config.Warn != "" {
		b.WriteString(" · ! " + clip(r.Config.Warn, 200))
	}
	return b.String()
}

func procName(execOf func(int) (string, error), pid int) string {
	p, err := execOf(pid)
	if err != nil || strings.TrimSpace(p) == "" {
		return fmt.Sprintf("pid %d", pid)
	}
	return filepath.Base(p)
}
