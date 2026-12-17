package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"path/filepath"
	"strings"
	"time"

	"github.com/kweiza/flightdeck/internal/judge"
	"github.com/kweiza/flightdeck/internal/mcpsrv"
	"github.com/kweiza/flightdeck/internal/model"
	"github.com/kweiza/flightdeck/internal/service"
	"github.com/kweiza/flightdeck/internal/store"
	"github.com/kweiza/flightdeck/internal/window"
)

// 훅 — 전부 **fail-open**. 어떤 입력에도, 어떤 실패에도 종료코드 0 이다.
//
// 이것이 깨지면 세션이 안 뜬다. 그래서 이 파일의 모든 경로는 오류를 화면이 아니라
// 로그(stderr)로 보내고 stdout 에는 훅 계약이 요구하는 JSON 만 낸다.

// HookPayload 는 훅 stdin 으로 오는 것 중 이 도구가 쓰는 축이다.
//
// 모르는 필드는 무시한다(DisallowUnknownFields 를 쓰지 않는다) — 플랫폼이 필드를
// 늘리는 것은 정상이고, 그때 훅이 죽으면 세션이 안 뜬다.
type HookPayload struct {
	SessionID      string         `json:"session_id"`
	TranscriptPath string         `json:"transcript_path"`
	CWD            string         `json:"cwd"`
	HookEventName  string         `json:"hook_event_name"`
	Source         string         `json:"source"`
	Prompt         string         `json:"prompt"`
	ToolName       string         `json:"tool_name"`
	ToolInput      map[string]any `json:"tool_input"`
	Trigger        string         `json:"trigger"`
	CustomInstr    string         `json:"custom_instructions"`
	// PermissionMode 는 그 세션의 지금 권한 모드다. UserPromptSubmit 이 싣고 SessionStart 는 안 싣는다
	// (inbox.go 의 inboxMode, 보드 초인종의 봉투 갈래를 고르는 데만 쓴다).
	PermissionMode string `json:"permission_mode"`
	// Reason 은 SessionEnd 가 **끝나는 이유**로 주는 값이다. 시작하는 것의 이름이 아니다.
	// ★ 2.1.221·2.1.222 는 clear 와 resume 에만 쐈고, 2.1.337 은 정상 종료 경로(prompt_input_exit 등)에서도 쏜다(바이너리 실측).
	// 종료 사유의 SessionEnd 는 async 라 프로세스가 끝나며 잘릴 수 있다 - 최선 노력이다. 카드 닫기는 hookSessionEnd 가 clear 만 본다.
	// 그 경계는 DESIGN.md 「SessionEnd」 문단이 말한다.
	Reason string `json:"reason"`
	// StopHookActive 는 지금 이 호출 자체가 **Stop 훅의 주입이 만든 턴**의 끝에서
	// 왔다는 뜻이다. hookStop 이 이것을 확인 없이 넘기면 무한 루프다(hookStop 주석 참고).
	StopHookActive bool `json:"stop_hook_active"`
	// BackgroundTasks·SessionCrons 는 **이 대화가 끝난 것이 아니라 기다리는 중**이라는
	// 하네스의 신호다. Stop 페이로드에만 온다.
	//
	// ★ 이 축은 추론이 아니라 하네스가 그 목적으로 실어 주는 값이다 — 2.1.250 의
	// zod 설명이 문자 그대로 이렇게 적혀 있다:
	//   background_tasks: "In-flight background work (running/pending + backgrounded)
	//     registered in this session. Lets hooks distinguish \"session is done\" from
	//     \"session is paused waiting for background work to wake it\".
	//     Empty array when nothing is in flight."
	//   session_crons: "Session-scoped cron tasks (CronCreate, ScheduleWakeup, /loop)
	//     that will wake this session later. Empty array when none are scheduled."
	// 그리고 페이로드 조립부가 두 키를 Stop·SubagentStop 양쪽에 **조건 없이** 얹는다.
	// 담기는 것은 status 가 running·pending 이면서 backgrounded 인 것뿐이다.
	//
	// ★ 원소의 나머지 필드(command·agent_type·server·tool·name·prompt…)는 안 읽는다.
	// 이 훅이 묻는 것은 "살아 있는 것이 있나" 하나이고, id·type 은 로그 한 줄의 재료다.
	// 모르는 필드는 여기서도 무시된다(파일 머리말의 규율 그대로).
	BackgroundTasks []hookLiveWork `json:"background_tasks"`
	SessionCrons    []hookLiveWork `json:"session_crons"`
	// LastAssistantMessage 는 Stop 이 싣는 직전 응답 전문이다(보통 · 대기 턴 모두 온다 - 실측). 제시 기록 · 묻기 꼴의 재료다(stop_turn.go).
	LastAssistantMessage string `json:"last_assistant_message"`
}

// hookLiveWork 는 background_tasks·session_crons 원소 중 이 도구가 쓰는 축이다.
// 두 배열의 원소 모양은 서로 다르지만(크론에는 type 이 없다) 이 훅이 보는 것은
// 개수와 로그용 이름뿐이라 한 타입으로 받는다 — 없는 키는 빈 문자열이 된다.
type hookLiveWork struct {
	ID   string `json:"id"`
	Type string `json:"type"`
}

// ParseHookPayload 는 훅 stdin 을 읽는다. 순수 함수다.
//
// **빈 입력과 깨진 JSON 을 가른다.** 둘 다 실패지만 처방이 다르다 —
// 빈 입력은 훅이 잘못 연결된 것이고, 깨진 JSON 은 플랫폼이 바뀐 것이다.
// 둘 중 무엇인지 로그에 남지 않으면 그날 아무도 원인을 못 찾는다.
func ParseHookPayload(raw []byte) (HookPayload, error) {
	var p HookPayload
	if len(strings.TrimSpace(string(raw))) == 0 {
		return p, fmt.Errorf("훅 stdin 이 비었다 — 훅이 페이로드 없이 불렸다(연결 오류이거나 수동 실행이다)")
	}
	if err := json.Unmarshal(raw, &p); err != nil {
		return p, fmt.Errorf("훅 페이로드가 JSON 이 아니다(%d바이트): %w", len(raw), err)
	}
	return p, nil
}

// EditedPaths 는 PostToolUse 페이로드에서 편집 대상 경로를 뽑는다. 순수 함수다.
//
// ★ 미커밋 발자국의 **유일한 원천**이다(설계 §6). 여기서 조용히 0건이 되면
// 착수 직후 구간의 경로 겹침 축이 통째로 죽는다 — 그 구간은 브랜치 diff 가 정의상 비어 있다.
// 그래서 도구마다 다른 키 이름을 전부 본다.
func EditedPaths(toolInput map[string]any, cwd string) []string {
	if toolInput == nil {
		return nil
	}
	var out []string
	for _, key := range []string{"file_path", "path", "notebook_path"} {
		if v, ok := toolInput[key].(string); ok && strings.TrimSpace(v) != "" {
			out = append(out, v)
		}
	}
	// ★ 배열형 키다. 앞서 이 자리가 근거로 든 `MultiEdit` 은 **도구로 존재하지 않는다** —
	// 2.1.240 실측: `BUILTIN_TOOL_NAMES` 22종에 없고 이름 상수 정의도 0건이며, 유일한 등장이
	// 권한 규칙 문자열을 Edit 로 접는 레거시 비교 하나다. `file_paths` 라는 키를 쓰는 도구도
	// 그 판에 **0건**이다. 그래서 이 가지는 지금 아무것도 안 잡는 **예방**이다.
	// 지우지 않는 이유는 비용이 0이고, 플랫폼이 배열형을 내기 시작한 날 이 함수가 조용히
	// 0건이 되는 것이 설계 §6 이 가장 두려워하는 모양이기 때문이다(발자국의 유일한 원천).
	// 잡는 것이 생기는 날 이 주석을 실측으로 바꿔라 — 지금 적힌 것은 '없다'는 사실이다.
	if raw, ok := toolInput["file_paths"].([]any); ok {
		for _, v := range raw {
			if s, ok := v.(string); ok && strings.TrimSpace(s) != "" {
				out = append(out, s)
			}
		}
	}
	// ★ codex 갈래. 이 하네스의 `tool_input` 에는 키가 `command` **하나뿐**이고
	// `file_path` 가 아예 없다(2026-08-30 실측, codex-cli 0.151.0) — 위 표만 보면
	// codex 세션의 발자국이 **통째로 0건**이 된다. 그것이 이 함수가 가장 두려워하는
	// 모양이다(위 주석: 미커밋 발자국의 유일한 원천).
	//
	// tool_name 으로 갈래를 트지 않는다. §13 이 적어 뒀듯 그 축은 닫힌 열거가 아니고,
	// 같은 패치가 `apply_patch` 로도 셸 heredoc 으로도 올 수 있다. 내용으로 판별하면
	// 이름이 바뀌는 날에도 산다.
	if cmd, ok := toolInput["command"].(string); ok {
		out = append(out, ApplyPatchPaths(cmd)...)
	}
	return absolutizeAgainst(cwd, out)
}

// applyPatchDirectives 는 codex apply_patch 가 경로를 싣는 줄머리다. 넷 다 실측했다
// (2026-08-30: Add·Delete 는 단독으로, Update 는 Move to 와 한 패치 안에서 함께 왔다).
//
// **Move to 를 빼지 마라.** 이름을 바꾼 파일은 옛 이름과 새 이름 **둘 다** 발자국이다 —
// 옛 이름을 빼면 그 파일을 만지던 다른 세션과의 겹침이 사라지고, 새 이름을 빼면
// 지금부터의 겹침이 안 잡힌다.
var applyPatchDirectives = []string{
	"*** Add File: ",
	"*** Update File: ",
	"*** Delete File: ",
	"*** Move to: ",
}

// ApplyPatchPaths 는 codex 의 apply_patch 명령 문자열에서 편집 대상 경로를 뽑는다. 순수 함수다.
//
// 경로는 **cwd 상대**로 온다(실측: cwd 가 `…/work` 일 때 `sub/old.txt`). 절대화는
// 여기서 안 한다 — 이 함수는 문자열만 알고 cwd 는 호출부(EditedPaths)가 안다.
func ApplyPatchPaths(command string) []string {
	if !strings.Contains(command, "*** Begin Patch") {
		return nil
	}
	var out []string
	for _, line := range strings.Split(command, "\n") {
		line = strings.TrimRight(line, "\r")
		for _, d := range applyPatchDirectives {
			if !strings.HasPrefix(line, d) {
				continue
			}
			if p := strings.TrimSpace(strings.TrimPrefix(line, d)); p != "" {
				out = append(out, p)
			}
			break
		}
	}
	return out
}

// absolutizeAgainst 는 상대 발자국을 cwd 기준 절대경로로 만든다. 순수 함수다.
//
// ★ **이 변환이 없으면 조용히 틀린다.** 서버의 service.RelPathWithin 은 상대경로를
// 받으면 그대로 통과시키고(`!filepath.IsAbs(q)` 갈래) 그것을 이미 저장소 상대인 값으로
// 취급한다. codex 의 cwd 가 저장소 **하위 디렉토리**면 `sub/old.txt` 가 저장소 뿌리
// 기준으로 해석되어 존재하지 않는 경로의 발자국이 남는다 — 오류 없이.
// 절대경로로 올려 보내면 서버가 워크트리 뿌리 기준으로 다시 상대화하므로 좌표가 맞는다
// (Claude 의 file_path 가 이미 그 경로를 지나간다).
//
// cwd 가 절대경로가 아니면 **바꾸지 않고 그대로 둔다.** 지어내는 것보다 낫고,
// 그 경우 동작은 이 변경 전과 같다.
func absolutizeAgainst(cwd string, paths []string) []string {
	if len(paths) == 0 {
		return paths
	}
	cwd = filepath.Clean(strings.TrimSpace(cwd))
	if !filepath.IsAbs(cwd) {
		return paths
	}
	out := paths[:0:0]
	for _, p := range paths {
		if filepath.IsAbs(p) {
			out = append(out, p)
			continue
		}
		out = append(out, filepath.Join(cwd, p))
	}
	return out
}

// hookOutput 은 훅 stdout 계약이다. additionalContext 가 없으면 **아무것도 안 낸다** —
// 빈 객체를 내면 컨텍스트 예산을 소모하면서 아무 정보도 안 준다.
type hookOutput struct {
	HookSpecificOutput hookSpecific `json:"hookSpecificOutput"`
}

type hookSpecific struct {
	HookEventName     string `json:"hookEventName"`
	AdditionalContext string `json:"additionalContext"`
}

func emitContext(out io.Writer, event, text string) {
	if strings.TrimSpace(text) == "" {
		return
	}
	buf, err := json.Marshal(hookOutput{HookSpecificOutput: hookSpecific{
		HookEventName: event, AdditionalContext: text,
	}})
	if err != nil {
		return // 직렬화가 실패해도 세션을 막지 않는다. 사유는 호출부가 로그로 남긴다
	}
	fmt.Fprintln(out, string(buf))
}

// emitBlock 은 Stop 훅의 decision:block 이다 — 턴을 끝내려는 모델을 reason 과 함께 되살린다.
//
// ★ 무한루프 방벽은 이 함수가 아니라 **호출자의 stop_hook_active 가드**다. block 이 만든
// 턴이 끝나면 Stop 이 stop_hook_active=true 로 다시 오고, hookStop 은 그 자리에서 반환한다 —
// 그래서 block 은 사람이 몰던 턴의 끝마다 최대 한 번이다. 2026-08-04 의 additionalContext
// 무한루프(hook.go 아래 ★★ 실측)와 같은 사슬이고 같은 가드가 끊는다.
// (세션×키) 억제표를 방벽으로 쓰지 않는 이유는 ★★★ 문단이 이미 적었다 — 그것은
// 우연한 edge-triggering 이라 방벽이 못 되고, 여기서는 지속(매 프롬프트 한 번)이 목적이라
// 애초에 억제가 반대 방향이다.
//
// ★ 이 계약(decision/reason 최상위 필드)은 **2026-08-12 에 실물로 실측됐다** — 0.19.0
// 배포 직후, 항목을 선점한 세션이 finish 없이 턴을 끝내자 라이프사이클 관문(stage=finish)의
// block 이 발화했고, 하네스가 "Stop hook feedback:" 으로 reason 전문을 주입하며 **사람 개입
// 없이 턴을 되살렸다**(항목 fd-decision-block-first-live-observation — 그 항목 자체가 실험
// 장치였다). 되살아난 턴이 finish 로 정상 종료됐으므로 stop_hook_active 사슬 절단도 같은
// 실측에 들어 있다. 원문("공개 문서 기준·실측 아직 없음")은 이 문단이 대체한다.
func emitBlock(out io.Writer, reason string) {
	buf, err := json.Marshal(struct {
		Decision string `json:"decision"`
		Reason   string `json:"reason"`
	}{Decision: "block", Reason: reason})
	if err != nil {
		return // 직렬화가 실패해도 세션을 막지 않는다. 사유는 호출부가 로그로 남긴다
	}
	fmt.Fprintln(out, string(buf))
}

// HookNames 는 `fd hook <이름>` 이 아는 이름 전부다. runHook 의 switch 와 이 목록이 한 쌍이고,
// 안내 문구와 hooks.json 잠금 시험(plugin_test · codex_test)이 이 목록을 읽는다 — 이름 목록을 따로 두지 않는다.
var HookNames = []string{
	"session-start", "user-prompt", "post-tool", "pre-compact", "stop", "session-end",
	"worker-card", "worker-close", "ask-tool", "main-tree-guard", "worker-run",
}

// runHook 은 훅 하나를 처리한다. **항상 0 을 돌려준다.**
//
// ★ 패닉도 0 이다(로그 한 줄 - 훅 이름과 값의 꼴만). Go 런타임의 패닉 종료는 exit 2 이고, 하네스는 UserPromptSubmit 의 exit 2 를 「막음」으로
// 읽어 사람이 친 프롬프트를 지운다 - 훅의 결함이 사람 입력을 먹으면 안 된다.
func (a *App) runHook(ctx context.Context, event string, stdin io.Reader, out io.Writer) (code int) {
	defer func() {
		if v := recover(); v != nil {
			a.log.Error("훅이 패닉으로 멈췄다 - 0 으로 끝낸다", "mode", clip(event, 40), "reason", "panic", "error", clip(fmt.Sprint(v), 200))
			code = 0
		}
	}()
	raw, rerr := io.ReadAll(io.LimitReader(stdin, 4<<20))
	if rerr != nil {
		a.log.Error("훅 stdin 읽기 실패", "error", rerr.Error(), "mode", event)
		raw = nil
	}
	p, perr := ParseHookPayload(raw)
	if perr != nil {
		// 페이로드가 없어도 SessionStart 는 배너를 내야 한다 — 서버 상태를 알리는 것이
		// 이 훅의 존재 이유이고, 그 이유는 세션 id 를 몰라도 유효하다.
		a.log.Warn("훅 페이로드 해석 실패", "mode", event, "error", perr.Error())
	}

	if convBeaconEvent(event) { // 대화 비콘(conv_beacon.go) - session-start 는 고치기 전 값을 읽어야 해서 그 훅이 직접 고친다
		a.touchConvBeacon(beaconCC(p), false) // 턴마다의 동기 훅 - 빈 ID 를 채우려고 읽지 않는다
	}
	switch event {
	case "session-start":
		a.hookSessionStart(ctx, p, out)
	case "user-prompt":
		a.hookUserPrompt(ctx, p, out)
	case "post-tool":
		a.hookPostTool(ctx, p)
	case "pre-compact":
		a.hookPreCompact(ctx, p)
	case "stop":
		a.hookStop(ctx, p, perr, out)
	case "session-end":
		a.hookSessionEnd(ctx, p)
	case "worker-card":
		a.hookWorkerCard(ctx, raw, out)
	case "worker-close":
		a.hookWorkerClose(ctx, raw, out)
	case "ask-tool":
		a.hookAskTool(raw, p) // 출력 없음 - 질문 도구 훅은 막지 않는다(hook_askq.go)
	case "main-tree-guard":
		// 보통은 main.go 의 이른 진입(runMainTreeGuard)이 newApp 전에 받는다 - 이 갈래는 같은 판정 한 자리로 가는 예비 길이다.
		guardMainTree(a.env, raw, out, a.log)
	case "worker-run":
		a.hookWorkerRun(ctx, raw) // 출력 없음 - 작업자 run 표시(업무 훅과 다른 프로세스, hook_worker_run.go)
	default:
		a.log.Error("모르는 훅 이름", "mode", clip(event, 40),
			"error", strings.Join(HookNames, "|")+" 중 하나여야 한다")
	}
	return 0 // ★ 이 함수의 반환값은 항상 0 이다. 훅이 세션을 막으면 안 된다
}

// hookSessionStart 는 보드 요약 + 내 선점 + 미확인 + **서버 상태 배너**를 낸다.
func (a *App) hookSessionStart(ctx context.Context, p HookPayload, out io.Writer) {
	hookBegan := a.now()
	a.bindHookCWD(p)
	// 미등록 표지가 있는 저장소는 어느 서버에도 아무것도 안 보낸다(스펙 4.2.4) - 받는 곳 · 정산 · 관측 같은 네트워크 몫 전부 앞에서 안내만 낸다.
	if a.cli.Endpoint.Unregistered {
		emitContext(out, "SessionStart", a.lang.Text(UnregisteredGuidance+"."))
		return
	}
	turn := a.receiverTurn(p) // 받는 곳 차례는 네트워크 전에 받는다(agent_files.go 의 regTakeTick)
	defer turn.close()
	// 이 기기의 밀린 채팅 답 기록(대화 가리지 않음)은 분리 자식이 정산한다 - 본체는 띄우기만 하고 기다리지 않는다(settle.go startSweep).
	a.startSweep(p.CWD)
	// fd agent 서비스의 판 넘김 후보와 꺼짐 꼬리도 네트워크 전이다 - 느린 서버의 훅 기한에 잘리지 않게(로컬 파일 · 잠금뿐).
	advanceAgentService(a.env, homeDir(a.env), a.log)
	agentTail := ""
	if turn.k != 0 && isDeviceToken(a.cli.Token) {
		agentTail = agentBannerTail(observeAgentHealth(ctx, a.env, true), true, true)
	}
	// 대화 비콘(conv_beacon.go)은 고치기 전 값이 이 창의 /clear 전 대화다 - 첫 네트워크(modeOnce) 전에 읽고 고친다(서버가 죽거나 느려 훅
	// 기한에 잘려도 다음 전환의 재료는 남는다).
	convCC := beaconCC(p)
	convKey, convPrev, convFound := a.touchConvBeacon(convCC, true) // 세션마다 한 번 - 빈 ID 를 채운다
	pastCC := window.PastConversation(p.Source, convKey, convPrev, convFound, convCC)
	mode := a.modeOnce(ctx, p)
	a.cli.Flush(ctx)

	in := SessionStartInput{
		Now:       a.now(),
		ServerURL: a.cli.URL,
		Project:   a.proj.ID,
		Worktree:  a.proj.Worktree,
		Notice:    a.notice,
	}
	banner, reachable := a.ServerBanner(ctx)
	in.Banner = banner

	if pend, err := a.cli.Outbox.List(); err == nil {
		in.Pending = len(pend)
	} else {
		a.log.Warn("아웃박스 조회 실패", "error", err.Error())
		// ★ 로그로만 흘리면 아무도 안 본다. 훅 로그는 사람이 찾아가야 나오고,
		// 셀 수 없는 큐는 재생도 적재도 막힌 상태라 가장 급한 축이다.
		in.Unreadable = append(in.Unreadable, a.cli.Outbox.Dir()+": "+err.Error())
	}
	// ★ 옛 채널 자리의 대기도 더한다. 업그레이드 직후에는 고정 큐가 비어 있고
	// 판단은 전부 옛 자리에 남아 있는 것이 흔한 상태라, 고정 큐만 보면 배너가
	// 조용해진다 — 정작 사람이 물어보지 않고도 보는 유일한 표면이 바로 이 배너다.
	// "이 머신에 쌓여 있다"는 문장은 그대로 참이다: 옛 자리도 이 머신 안이다.
	for _, lo := range a.cli.LegacyLeftovers() {
		in.Pending += lo.Pending
		// ★ lo.Pending 은 셀 수 없었으면 **0 이다** — 사유는 lo.Err 에만 담긴다.
		// 그러니 Err 을 따로 안 옮기면 손상된 큐가 배너에서 정확히 0건으로 보인다.
		if lo.Err != "" {
			in.Unreadable = append(in.Unreadable, lo.Dir+": "+lo.Err)
		}
	}

	cc := a.ccSessionID(p.SessionID)
	if cc == "" {
		in.Notice = strings.TrimSpace(in.Notice + " " + a.sessionEnvName() + " 도 훅 페이로드의 session_id 도 못 읽었다 — 이 세션은 등록되지 않는다(fd doctor 가 그 축을 잰다).")
		emitContext(out, "SessionStart", a.lang.Text(RenderSessionStart(in)))
		return
	}

	// ★ /clear · 재개로 대화가 바뀌면 그 대화는 **언제나 새 카드**다(설계 「/clear 는 새 카드」). 옛 대화의 카드를 새 cc 로 옮기지(rekey)
	// 않는다 - 옮기면 옛 대화가 든 선점 · 레인 · 줄 행이 통째로 새 대화의 것이 된다. 옛 카드는 SessionEnd(clear)가 선점이 없으면 닫고,
	// 선점이 있으면 열린 채 그 선점을 보인다.
	// ★ I-1(최종 리뷰). OpenSession(아래) 은 요청한 프로젝트가 미등록이면 서버가 실제로
	// 연 프로젝트를 a.proj.ID 에 이미 채택해 둔다(app.go 의 adoptResolvedProject — 그래야
	// 이 프로세스의 후속 쓰기가 정상 프로젝트로 간다). 그 채택이 일어났는지는 여기서
	// **호출 전 값을 남겨 뒀다가** 비교해야만 안다 — a.proj.ID 는 그 함수가 직접 고친다.
	requestedProject := a.proj.ID
	// 이 프로세스의 띄운 자리 · attended 관측을 싣는다(SessionStart 만 - launchObservation). 서버는 세션 행에 저장하지 않고 응답의 배너
	// 갈래 · 띄움 기록만 짓는다 - 사다리의 관측은 아래 로컬 받는 곳 적기를 fd agent 가 기기 세션 관측으로 올린 것이다.
	req := a.sessionReq(cc, "")
	obs := a.launchObservation(ctx)
	req.LaunchRel, req.Attended = obs.Rel, obs.Attended
	// 이 열기는 띄움이다 - 사람 손 판정(attended)과 따로 싣는다(launched). 사람 손을 못 가려 attended 를 빼도 서버는 이 띄움의 방문을 적는다
	// (증명된 방문 또는 증명 안 된 방문) - 안 적으면 이 대화가 이 창에서 재개된 사실이 원장에 없어 앞 창의 후계가 이 대화의 선점을 넘겨받는다.
	// 이 창의 식별과 증표도 싣는다(wcred.go - 서버는 띄움에서만 창 · 방문을 적는다). 창 좌표는 대화 비콘과 같은 한 번의 잼(convKey)이다. 증표
	// 범위(서버 기준 URL)는 요청 전에 잰 값으로 파일에 적는다.
	credScope := a.credScope()
	req.Launched = true
	req.Window, req.WindowCred = a.windowProof(convKey)
	res, stale, err := a.openSession(ctx, req, func() time.Duration { return hookBudgetAt(sessionRetryBudget, a.now().Sub(hookBegan)) })
	// 서버에서 새로 받은 응답만 증표 파일에 적는다 - 캐시(stale)에는 증표가 없고 그 방문 번호는 지금 것이 아니다.
	if err == nil && !stale && req.Window != "" {
		a.keepWindowCred(convKey, credScope, cc, res)
	}
	if err != nil {
		a.log.Error("훅에서 세션 열기 실패", "mode", "session-start", "error", err.Error())
		if IsUnregistered(err) {
			in.Notice = strings.TrimSpace(in.Notice + " " + UnregisteredGuidance + ".")
		} else if reachable {
			in.Notice = strings.TrimSpace(in.Notice + " 세션 등록에 실패했다: " + clip(err.Error(), 200))
		}
	} else {
		in.SessionID, in.Created, in.Claims = res.Session.ID, res.Created, res.Claims
		in.ClaimsUnread = derivedFailed(res.Derived, "claims")
		in.ConvClaims = mcpsrv.ConversationClaimsLine(res.ConversationClaims)
		// 캐시 응답은 지금 띄움의 판정이 아니다 - 앞 대화 선점 줄(못 읽음 포함)은 서버에서 새로 받은 응답에서만 낸다.
		if !stale {
			in.PredecessorClaims = mcpsrv.PredecessorClaimsLines(res.PredecessorClaims)
			in.PredecessorUnread = derivedFailed(res.Derived, "predecessor-claims")
		}
		if stale {
			in.Notice = strings.TrimSpace(in.Notice + " 이 세션 정보는 캐시다 — 서버에 아직 등록되지 않았다.")
		}
		// ★ 채택이 실제로 일어났으면 화면에도 옮긴다. 지금까지 이 사실은 서버 로그
		// (session.project.mismatch 이벤트)로만 나갔고, 그 자리는 에이전트가 실제로
		// 읽는 자리가 아니다 — 그래서 프로젝트가 왜 요청과 다른지 아무도 몰랐다.
		if a.proj.ID != requestedProject {
			in.Notice = strings.TrimSpace(in.Notice + fmt.Sprintf(
				" 요청한 프로젝트 %q 는 등록돼 있지 않다 — 이 세션은 %q 다.", requestedProject, a.proj.ID))
			// 머리줄도 실제 프로젝트를 말해야 한다 — 안 그러면 헤더와 notice 가 서로 반박한다.
			in.Project = a.proj.ID
		}
	}

	// 받는 곳(보드 알림의 배달 주소)을 이 기기의 상태 폴더에 적는다. 캐시로 연 카드는 서버가 새로 확인한 세션이 아니니 건너뛴다(inbox.go).
	recv := recvSkipped
	if err == nil && !stale {
		recv = a.registerReceiver(ctx, turn, regEventStart, in.SessionID, mode)
	}

	// ★ **이 한 줄을 지우지 마라 — 그리고 지우면 빨간불이 난다.** 아래 형제와 실패 모양이
	// 같아서(반환값이 없고 사유는 Debug 로만 남는다 — pruneWindows 가 그렇게 정한 바다)
	// 호출이 사라져도 화면·로그·종료코드 어디에도 신호가 없다. 한동안 실제로 이 한 줄을
	// 지워도 cmd/fd 가 통째로 초록이었다. 그래서 이 이음매를 파일시스템 좌표계로 따로
	// 잠갔다 — hook_beacon_test.go 의 TestOnlySessionStartHookPrunesWindowBeacons 가
	// 죽은 창의 비콘을 심고 훅을 실제로 돌린다.
	//
	// 그 표는 **여섯 훅 이벤트를 다 돌려** session-start 에서만 지워지는 것까지 본다.
	// 호출 여부만 재면 runHook 머리에 한 줄 넣는 판도 초록인데, 그 판이 왜 안 되는지는
	// pruneWindows 머리말이 말한다 — 여기서 다시 적지 않는다.
	a.pruneWindows()
	a.pruneConvBeacons() // 대화 비콘도 같은 자리 · 같은 실패 모양(conv_beacon.go)
	// ★ 바이너리 캐시 GC 도 **같은 자리**다. 위 함수가 "훅에서만 한다 — SessionStart
	// 타임아웃이 10초라 디렉토리 하나를 훑을 여유가 있고 MCP 는 도구 응답 지연에
	// 민감하다"고 적어 둔 그 판정이 여기에 그대로 선다. 잴 것도 같은 모양이다 —
	// 디렉토리 하나의 목록 + 파일 몇 개의 stat 이고, 내용은 안 읽으니 비콘 쪽보다 싸다.
	// 이 GC 가 없으면 자리가 소스 트리마다 갈리므로(릴리스마다 키가 바뀐다) 22MB×N 이
	// 무한히 쌓인다 — 상한을 가진 자리가 여기 하나뿐이다.
	//
	// pruneWindows 와 **실패 모양도 같게** 둔다: 반환값이 없고 사유는 Debug 로만 남는다.
	// 캐시가 안 잘린 것에 대해 사용자가 지금 할 수 있는 일이 없고, 세션 시작을 막을
	// 이유는 더더욱 없다(이 훅의 존재 이유는 조정이지 청소가 아니다).
	//
	// ★ **이 한 줄을 지우지 마라 — 그리고 지우면 빨간불이 난다.** 실패가 Debug 로만 남는
	// 위 설계 때문에 이 호출이 사라져도 화면·로그·종료코드 어디에도 신호가 없다(한동안
	// 실제로 전 시험이 초록이었다). 그래서 이 이음매만 파일시스템 좌표계로 따로 잠갔다 —
	// bincache_test.go 의 TestSessionStartHookPrunesBinCache 가 훅을 실제로 돌리고 심어 둔
	// 옛 항목이 사라졌는지를 본다. 형제인 위 pruneWindows 도 이제 같은 대우를 받는다
	// (바로 위 주석이 그 자리를 가리킨다).
	a.pruneBinCache()

	// ★ 훅 배너는 **자기 프로젝트만** 본다(BoardQuery 제로값). 세션 시작마다 형제 큐까지
	//   끌어오면 그 화면이 멤버 수만큼 길어지고, 배너는 사람이 안 부른 자리라 길어지면
	//   그대로 소음이 된다 — 워크스페이스 한 줄은 RenderBoard 의 배너가 이미 낸다.
	// 배너 첫 줄의 조정 역할: 이 프로세스가 조정 세션이고(로컬 관측) 이번 열기가 띄운 자리를 서버에서 갈래로 받았을 때만(캐시 아님).
	if _, why := a.coordinatorSkip(); why == "" && err == nil && !stale {
		in.FirstLineTail = coordinatorBannerTail(res.Launch, recv)
	}

	v, boardBanner, fresh, berr := a.Board(ctx, in.SessionID, BoardQuery{})
	if berr != nil {
		a.log.Error("훅에서 보드 조회 실패", "mode", "session-start", "error", berr.Error())
		if in.Banner == "" && boardBanner != "" {
			in.Banner = boardBanner
		}
	} else {
		in.Board = mcpsrv.RenderBoard(v, mcpsrv.BoardRenderOptions{Self: in.SessionID, Now: a.now()})
		in.BoardStale = !reachable
		in.Asks, in.Blocked = v.Asks, v.Blocked
		if _, why := a.coordinatorSkip(); why == "" && fresh {
			in.FirstLineTail += subprojectBannerTail(v.SubprojectHealth) // 캐시된 보드의 낡음은 지금 경고가 아니다
		}
	}
	// /clear 배너: 이 창의 /clear 전 대화를 비콘으로 알고 서버가 닿고 기기 토큰일 때만 묻는다(그 밖은 역조회가 늘 거절이다).
	if pastCC != "" && reachable && isDeviceToken(a.cli.Token) {
		in.PastAsks = a.pastAsksLine(ctx, pastCC, pastAsksBudgetAt(a.now().Sub(hookBegan)))
	}
	in.FirstLineTail += agentTail
	emitContext(out, "SessionStart", a.lang.Text(RenderSessionStart(in)))
	a.pokeObserve("hook:session-start")
}

// pruneWindows 는 죽은 창의 비콘을 치운다.
//
// ★ **훅에서만 한다.** SessionStart 타임아웃이 10초(hooks/hooks.json)라
// 디렉토리 하나를 훑을 여유가 있는 쪽이고, MCP 는 도구 응답 지연에 민감하다 —
// 그 지연은 매 도구 호출마다 사람이 기다리는 시간이다.
//
// ★ 그리고 그 훅 중에서도 **session-start 하나다.** 같은 hooks.json 에서 async 가 아닌 것,
// 곧 사람이 그 시간을 통째로 기다리는 것은 다섯이다 — user-prompt 5초 · stop 5초 ·
// session-start 10초(2026-09-24 hooks.json 기준 — 앞의 둘은 한때 2초·3초였다), 그리고
// 작업자를 띄우고 거둘 때만 도는 worker-card 15초 · worker-close 120초.
// user-prompt · stop 은 예산이 가장 작으면서 매 프롬프트·매 턴 끝마다 돈다.
// 작업자 훅 둘은 자기 일(꼬리표 · finish)에 예산을 다 쓴다.
// 나머지 셋(post-tool · pre-compact · session-end)은 async:true 라 예산 논거가 다르지만
// post-tool 은 편집마다 돈다 — 횟수 쪽에서 걸린다. 그래서 "상한 없이 자라는 디렉토리를
// 훑는다"를 감당하는 자리가 여덟 중 여기뿐이다. 여기가 먼저 눈에 띄어서가 아니다.
func (a *App) pruneWindows() {
	if a.beaconDir == "" {
		return
	}
	// 머신 축을 함께 넘긴다 — 이 프로세스는 **남의 머신 pid** 가 살았는지 알 수 없다
	// (공유 홈, window.Prune 주석).
	if _, err := window.Prune(a.beaconDir, a.machine, window.Alive); err != nil {
		a.log.Debug("비콘 가지치기 실패", "error", err.Error())
	}
}

// userPromptBudget 은 user-prompt 훅이 **네트워크에 쓰는 시간의 상한**이다.
//
// ★ 하네스 제한(hooks.json 의 UserPromptSubmit timeout 5초)보다 짧아야 한다. 요청마다 걸리는
// 클라이언트 제한(FD_TIMEOUT 기본 5초)이 하네스 제한과 같아서, 서버가 느리면 클라이언트가
// 스스로 물러나기 전에 하네스가 훅을 죽였다 — 그러면 같은 턴의 다른 플러그인 UPS 훅까지
// **묶음째** 취소되고(2026-09-24 실측: 취소가 든 UPS 묶음 436개가 전부 묶음 전체 취소) 사람은
// 5초를 기다린다. 이 상한 안에서 못 끝나면 알림 없이 조용히 물러난다(훅은 세션을 막지 않는다).
// 프로세스 기동·런처의 소스 훑기 몫으로 1초를 남긴다 — TestUserPromptBudgetFitsTheHookTimeout.
const userPromptBudget = 4 * time.Second

// hookUserPrompt 는 prompt 신호를 남기고 미확인 알림만 주입한다.
//
// 보드 전체를 매 프롬프트마다 넣지 않는다 — 컨텍스트 예산이 이 설계의 제약이고,
// 매번 넣으면 세션이 그것을 읽지 않게 되어 알림 자체가 무의미해진다.
//
// ★ **보드를 부르지 않는다(2026-09-24).** 앞선 판은 미확인(ask·blocked)만 쓰면서 보드 전체
// (dashboard.json)를 불렀고, 서버는 그 조회마다 세션 카드 파생(git worktree list · 세션마다
// 미커밋 경로)을 통째로 돌았다. 대화 기록 전수로 flightdeck UPS 433건이 제한 시간에 취소됐고,
// 그중 419건은 prompt 신호가 이미 원장에 남은 뒤였다 — 늦은 것은 이 조회였다. 지금은 응답
// 꼬리와 같은 꼬리 전용 표면(/api/v1/notices — 파생을 안 돈다)을 읽는다(recentNotes).
// 그 판정대로 **다른 세션이 남긴 것만** 낸다 — 자기가 남긴 blocked 는 자기에게 미확인이 아니다.
func (a *App) hookUserPrompt(ctx context.Context, p HookPayload, out io.Writer) {
	ctx, cancel := context.WithTimeout(ctx, userPromptBudget)
	defer cancel()
	a.bindHookCWD(p)
	turn := a.receiverTurn(p) // 받는 곳 차례는 네트워크 전에 받는다
	defer turn.close()
	// ★ 원문 접수는 **네트워크 전**이다 - 서버가 끊겨 아래에서 일찍 돌아가도 접수는 남는다(정산 · 복구의 재료, chat_turn.go).
	ct := a.intakePrompt(p)
	defer ct.close()
	ct.loadCaps(ctx, a)
	ct.stripIfOff(a)
	sess, fresh := a.beatFromHook(ctx, p, model.SignalPrompt, nil, ct.promptHead())
	if sess == "" {
		return
	}
	// 권한 모드는 프롬프트마다 고쳐 적는다(shift+tab 으로 바꾼 것, 이미 떠 있던 세션의 첫 등록도 여기서).
	// ★ 미확인 조회 **뒤에** 둔다: 같은 예산을 쓰므로 서버가 느리면 이 훅의 본래 일(미확인 주입)이 먼저다.
	// ★ 이번 호출에서 서버가 새로 확인한 세션 행에만 적는다(SessionStart 와 같다). 캐시에서 꺼낸 행은 cc 하나로만 찾은 것이라 다른
	//   워크트리의 행일 수 있다 - 그 행에 이 cwd 기준 관측과 소켓을 적으면 짝이 어긋난다. 다음 프롬프트가 다시 적는다.
	if fresh {
		mode := a.modeOnce(ctx, p)
		defer a.registerReceiver(ctx, turn, regEventPrompt, sess, mode)
	}
	askCC := ""
	if fresh && ct.wantsAsks() {
		askCC = ct.rec.CC
	}
	notes, err := a.recentNotes(ctx, askCC)
	if err != nil {
		a.log.Warn("프롬프트 훅에서 미확인 조회 실패", "error", err.Error())
		return
	}
	var parts []string
	var b strings.Builder
	for _, j := range notes.Notes {
		fmt.Fprintf(&b, "[%s] %s\n", j.Kind, clip(firstLine(j.Title, j.Body), 200))
	}
	if b.Len() > 0 {
		parts = append(parts, "flightdeck 미확인:\n"+strings.TrimRight(b.String(), "\n"))
	}
	var plan chatPlan
	if askCC != "" {
		plan = ct.plan(a, sess, notes.Asks)
		parts = append(parts, plan.lines...)
	}
	// ★ 예산을 넘겼으면 주입만 생략한다(접수 · 보강 · 정산 자식은 그대로) - 출력하지 않은 보드 답은 출력 시도로 적지 않는다.
	if ctx.Err() != nil {
		a.log.Warn("프롬프트 훅이 예산을 넘겨 주입을 생략했다", "reason", "budget")
		parts = nil
	} else {
		plan.commitEmits(a)
	}
	plan.spawn(a, p.CWD)
	if len(parts) == 0 {
		return
	}
	emitContext(out, "UserPromptSubmit", a.lang.Text(strings.Join(parts, "\n")))
}

// hookPostTool 은 tool 신호와 **미커밋 발자국**을 남긴다.
//
// ★ 보내기 전에 git 이 무시하는 경로를 뺀다. 안 빼면 스크래치가 발자국이 되고, 그러면
// 표류 처방이 그것을 근거로 헛발화하고 두 세션이 각자 워크트리에서 같은 이름의 스크래치를
// 쓸 때 **물리적으로 충돌할 수 없는 것**에 겹침이 뜬다(DropIgnoredPaths 주석 참조).
// 여기서 거르는 이유는 좌표계다 — 무시 여부는 그 경로가 든 트리만 답할 수 있고,
// 그 트리를 아는 것은 서버가 아니라 이 프로세스다.
func (a *App) hookPostTool(ctx context.Context, p HookPayload) {
	a.bindHookCWD(p)
	_, _ = a.beatFromHook(ctx, p, model.SignalTool, DropIgnoredPaths(a.log, EditedPaths(p.ToolInput, p.CWD)), nil)
	a.pokeObserve("hook:post-tool")
}

// hookPreCompact 는 압축 직전에 초안 판단을 남긴다.
//
// ★ 이 훅이 지키는 것은 **좌표**다: 압축 뒤 세션이 "나는 무엇을 쥐고 있었나 · 어느 경로를
// 만지고 있었나"를 잃는 것을 막는다. 대화 본문을 복원하지는 못한다 —
// transcript 형식은 이 설계가 기대는 플랫폼 사실 목록(§13)에 없으므로 파싱하지 않는다.
// 못 하는 것을 하는 척하지 않는다.
func (a *App) hookPreCompact(ctx context.Context, p HookPayload) {
	// ★ 다른 다섯 훅과 같은 자리다 — 이것만 빠져 있었다.
	//
	// 규율이 `git worktree add` 를 지시하므로 대화는 도중에 트리를 옮긴다. 그때 훅
	// 프로세스의 cwd 와 페이로드의 cwd 가 갈리고, 좌표를 다시 안 풀면 이 초안이
	// **엉뚱한 카드**로 간다. 압축 직전 초안은 그 대화가 컨텍스트를 잃기 직전에 남기는
	// 마지막 기록이라 가장 나쁜 자리에서 어긋난다 — 복귀한 세션이 자기 카드에서 못 찾는다.
	a.bindHookCWD(p)
	cc := a.ccSessionID(p.SessionID)
	if cc == "" {
		a.log.Warn("pre-compact: 세션 id 를 못 읽어 초안을 남기지 못했다")
		return
	}
	res, _, err := a.OpenSession(ctx, cc, "")
	if err != nil {
		a.log.Error("pre-compact: 세션 좌표를 못 얻었다", "error", err.Error())
		return
	}
	// ★ I-1: 이 함수는 아래에서 noteReq{Project: a.proj.ID, …} 로 **프로젝트 좌표를 실어
	// 쓴다** — hookSessionStart 와 달리 이 훅이 실제로 그 값을 소비하는 자리다. 별도
	// 처리가 필요 없는 이유는 여기가 아니라 위 OpenSession 호출 자체에 있다:
	// a.OpenSession → a.openSession 이 성공하면 서버가 실제로 연 프로젝트로 a.proj.ID 를
	// 이미 채택한 뒤다(app.go 의 adoptResolvedProject) — 그래서 몇 줄 아래의 a.proj.ID 는
	// 항상 서버가 방금 이 세션에 실제로 매긴 값이고, 이 함수가 화면에 알림을 못 내는 것
	// (이 훅은 additionalContext 에 notice 채널이 없다)도 문제가 안 된다.
	var b strings.Builder
	fmt.Fprintf(&b, "압축 직전 자동 초안(trigger=%s).\n", clip(p.Trigger, 40))
	if len(res.Claims) > 0 {
		fmt.Fprintf(&b, "이 세션이 쥔 항목: %s\n", strings.Join(res.Claims, " "))
	} else {
		b.WriteString("이 세션이 쥔 항목: 없음\n")
	}
	if line := mcpsrv.ConversationClaimsLine(res.ConversationClaims); line != "" {
		b.WriteString(line + "\n")
	}
	fmt.Fprintf(&b, "워크트리 %s · 브랜치 %s\n", a.proj.Worktree, orDash(res.Branch))
	if s := strings.TrimSpace(p.CustomInstr); s != "" {
		fmt.Fprintf(&b, "압축 지시: %s\n", clip(s, 1000))
	}
	b.WriteString("압축 뒤 세션에게: 판단 본문은 이 초안에 없다 — note 로 남긴 것만 남는다.")

	a.cli.Session = res.Session.ID
	if _, werr := a.cli.Write(ctx, "note", "/api/v1/judgments", noteReq{
		Project: a.proj.ID, SessionID: res.Session.ID, Kind: string(model.JudgmentDraft),
		Title: "압축 직전 초안", Body: b.String(),
	}); werr != nil {
		a.log.Error("pre-compact 초안 저장 실패", "error", werr.Error())
	}
}

// hookStop 은 턴이 끝날 때 처방을 받아 낸다.
//
// ★ 턴 끝에 모으는 이유: 한 턴에 파일 20개를 고쳐도 처방은 1회로 묶인다.
// 그리고 에이전트가 다음 턴을 시작하기 전이라 사람을 안 기다린다.
//
// ★ fail-open 이다. 서버가 죽어도 조용히 반환한다 — 훅이 세션을 막으면 안 된다.
//
// ★★ **stop_hook_active 면 아무것도 안 낸다. 이 가드가 없으면 무한 루프다.**
// 2026-08-04 실측(Claude Code 2.1.221): Stop 훅의 additionalContext 는 붙기만 하는 것이
// 아니라 **모델을 다시 부른다**. 그 턴이 끝나면 Stop 이 또 불리고, 또 주입한다.
// 무가드 판을 실제로 돌려 루프를 냈고 사람이 인터럽트로 끊었다.
// 그리고 이 가드는 임시방편이 아니라 옳은 의미론이다 — 처방은 **사람이 몰던 턴의 끝**에
// 한 번 뜨는 것이지, 자기가 만든 턴의 끝에 다시 뜨는 것이 아니다.
//
// ★★★ **가드는 파싱 성패에 달려 있어야지, 억제에 기대면 안 된다.** runHook 은 페이로드
// 해석이 실패해도(session-start 가 페이로드 없이 배너를 내야 하므로) 경고만 남기고
// 제로값 HookPayload 로 계속 진행한다 — 그 제로값의 StopHookActive 는 항상 false 다.
// 플랫폼이 Stop 페이로드 모양을 바꾸는 날 이 훅의 모든 호출이 파싱에 실패하면
// 재진입 가드가 **매번** 꺼진다. 그때 남는 방벽은 처방의 (세션×키) 당 1회 억제뿐인데,
// 그것은 우연한 edge-triggering이라 재진입 턴이 새 경로를 편집하면(새 outside:<path> 키)
// 뚫린다. 그래서 파싱 자체가 실패했으면 이 가드가 참인지 거짓인지 알 수 없다는 뜻이고,
// 모르면 안전한 쪽(아무것도 안 낸다)으로 fail-close 한다 — 다른 훅과 달리 이 훅만
// **재진입이 세션을 못 쓰게 만들 수 있어** fail-open 원칙보다 이 가드가 앞선다.
func (a *App) hookStop(ctx context.Context, p HookPayload, perr error, out io.Writer) {
	if perr != nil {
		// 페이로드를 못 읽었으니 이 호출이 재진입인지 알 길이 없다 — 모르면 안 낸다.
		a.log.Warn("stop: 페이로드 해석 실패 — 재진입 여부를 몰라 처방을 안 낸다", "error", perr.Error())
		return
	}
	// ★ 채팅 답 몫(제시 기록 · 묻기 꼴 · 정산 자식)은 재진입 · 대기 가드 **앞**이다 - 그 턴의 응답도 사람이 보는 글이다. 이 몫은 출력도
	//   네트워크도 없다(쓰기는 분리 자식). 「[fd 질문 꼴]」 막음의 까닭만 돌려주고, 그것은 아래 보통 갈래만 낸다.
	a.bindHookCWD(p)
	s4 := a.stopTurn(p)
	if p.StopHookActive {
		// 내가 만든 턴이다. 여기서 또 내면 그 턴이 또 턴을 만든다.
		return
	}
	if live := len(p.BackgroundTasks) + len(p.SessionCrons); live > 0 {
		// ★★ **이 대화는 끝난 것이 아니라 기다리는 중이다 — 서버도 안 부르고 반환한다.**
		//
		// 바로 위 가드가 못 끊는 사슬이 여기 있다. stop_hook_active 는 **한 query 호출
		// 안**의 재진입만 표시한다 — 백그라운드 작업이 끝나며 만드는 기상 턴은 새 query
		// 호출이라 그 값이 false 로 시작하고, 그래서 그 턴 끝에 관문이 다시 발화한다.
		// block 이 턴을 되살리면 되살아난 턴은 여전히 기다리는 중이라 또 대기 프로세스를
		// 띄우고, 그것이 끝나며 또 기상 턴을 만든다 — 배가한다.
		// 2026-08-28 실측: block 76회 중 67회(88.2%)가 백그라운드 작업이 살아 있는 동안
		// 떴고, 대기 셸 59개 중 26개(44%)가 block 이 되살린 턴에서 났다(동시 최대 11개).
		// 하네스의 폭주 차단기(연속 block 8회)도 안 걸린다 — query 당 1회씩이라 그 계수가
		// 매번 0으로 리셋된다. 즉 이 사슬에는 상위 방벽이 없다.
		//
		// ★ **처방까지 함께 삼키는 것이 의도다.** block 만 막는 판은 못 끊는다 —
		// additionalContext 도 모델을 다시 부르기 때문이다(2026-08-04 실측, 위 ★★ 문단.
		// 하네스 집계부가 additionalContexts 를 blockingErrors 와 같은 배열에 담아 턴을
		// 잇는다). 잃는 것은 없다: 마지막 작업이 끝난 턴에는 두 배열이 비므로 관문도
		// 처방도 **정확히 한 번** 그때 뜬다 — 억지 쿨다운이 아니라 공짜 edge-trigger 다.
		//
		// ★ **자리가 서버 호출 앞이어야 한다.** 처방 응답을 만드는 쪽이 그 자리에서
		// (세션×키) 억제를 태우므로(service/prescribe.go 의 "처방 발화" 문단), 부르고 나서
		// 출력만 삼키면 그 처방은 영영 소실된다. 여기서 반환하면 아무것도 안 태운다.
		//
		// ★ 구 하네스(이 키를 안 싣던 판)에서는 둘 다 빈 슬라이스라 이 가드가 안 걸린다 —
		// 그때 동작은 오늘 그대로다. 필드가 늘어난 것이지 계약이 바뀐 것이 아니다.
		a.log.Info("stop: 대기 중이라 처방을 안 냈다",
			"background_tasks", len(p.BackgroundTasks), "session_crons", len(p.SessionCrons),
			"first", liveWorkName(p))
		return
	}
	// 관측 찌르기는 재진입 · 대기 가드를 지난 이 갈래에서만 - 그 갈래는 위에서 이미 돌아갔다.
	defer a.pokeObserve("hook:stop")
	// 처방을 못 받아도(서버 끊김) 「[fd 질문 꼴]」 막음은 낸다 - 그 접수의 막음 표지를 이미 쥐었으므로 안 내면 그 질문은 표지도 막음도 없이 사라진다.
	text, lifecycle := a.stopPrescriptions(ctx, p)
	var reasons []string
	if lifecycle != "" {
		reasons = append(reasons, lifecycle)
	}
	if s4 != "" {
		reasons = append(reasons, s4)
	}
	if len(reasons) > 0 {
		if text != "" {
			reasons = append(reasons, text) // 처방을 잃지 않는다 — block 턴에서 additionalContext 는 안 나간다
		}
		emitBlock(out, a.lang.Text(strings.Join(reasons, "\n\n")))
		return
	}
	if text != "" {
		emitContext(out, "Stop", a.lang.Text(text))
	}
}

// stopPrescriptions 는 보통 갈래의 처방 글과 수명 관문 까닭이다(못 받으면 둘 다 빈 글 - 사유는 로그).
func (a *App) stopPrescriptions(ctx context.Context, p HookPayload) (text, lifecycle string) {
	cc := a.ccSessionID(p.SessionID)
	if cc == "" {
		a.log.Warn("stop: 세션 id 를 못 읽어 처방을 못 냈다")
		return "", ""
	}
	res, _, err := a.OpenSession(ctx, cc, "")
	if err != nil {
		a.log.Warn("stop: 세션 좌표를 못 얻었다", "error", err.Error())
		return "", ""
	}
	a.cli.Session = res.Session.ID

	// ★ I-1: 이 훅은 a.proj.ID 를 **안 싣는다** — 본문은 빈 구조체이고 경로는
	// 세션 id(res.Session.ID)뿐이라 프로젝트 좌표가 요청에 아예 없다. 그래서 위
	// OpenSession 이 프로젝트를 다른 것으로 채택했더라도(app.go 의 adoptResolvedProject)
	// 이 쓰기는 애초에 그 값을 안 보므로 영향이 없다 — 별도 처리가 필요 없다.
	//
	// ★ 리터럴 "prescriptions" 대신 CmdPrescriptions 를 쓴다(CmdProjectRemove 와 같은
	// 이유) — offline.go·outbox.go 가 이 이름으로 명시 갈래를 잡아 뒀다.
	wr, err := a.cli.Write(ctx, CmdPrescriptions,
		"/api/v1/sessions/"+urlPath(res.Session.ID)+"/prescriptions", struct{}{})
	if err != nil {
		a.log.Warn("stop: 처방 조회 실패", "error", err.Error())
		return "", ""
	}
	var got struct {
		Shown     []PrescriptionLine `json:"shown"`
		Folded    int                `json:"folded"`
		Lifecycle *struct {
			Stage  string `json:"stage"`
			Reason string `json:"reason"`
		} `json:"lifecycle"`
	}
	if err := json.Unmarshal(wr.Body, &got); err != nil {
		a.log.Warn("stop: 처방 응답 해석 실패", "error", err.Error())
		return "", ""
	}

	if got.Lifecycle != nil && strings.TrimSpace(got.Lifecycle.Reason) != "" {
		lifecycle = got.Lifecycle.Reason
	}
	return RenderPrescriptions(got.Shown, got.Folded), lifecycle
}

// liveWorkName 은 대기 로그에 실을 이름 하나다 — 무엇을 기다리다 조용했는지 모르면
// 나중에 이 가드가 과발화했는지 아닌지를 로그만 보고 못 가른다.
func liveWorkName(p HookPayload) string {
	for _, w := range p.BackgroundTasks {
		if w.Type != "" {
			return w.Type + ":" + w.ID
		}
		return w.ID
	}
	for _, w := range p.SessionCrons {
		return "cron:" + w.ID
	}
	return ""
}

// beatFromHook 은 신호 하나를 남기고 세션 id 를 돌려준다(부르는 쪽이 bindHookCWD 를 먼저 한다). 실패하면 빈 문자열이다. fresh 는 그 세션 행을 이번 호출에서 서버가 새로
// 확인했는가다(거짓이면 미도달이라 캐시에서 꺼낸 행 - cc 하나로 찾은 것이라 지금 cwd 의 행이 아닐 수 있다).
//
// head 는 prompt 신호에 함께 실을 사람 프롬프트 앞부분이다(없으면 nil - chatTurn.promptHead).
func (a *App) beatFromHook(ctx context.Context, p HookPayload, kind model.SignalKind, paths []string, head *beatReq) (id string, fresh bool) {
	cc := a.ccSessionID(p.SessionID)
	if cc == "" {
		a.log.Warn("훅에 세션 id 가 없다", "mode", string(kind))
		return "", false
	}
	res, stale, err := a.OpenSession(ctx, cc, "")
	if err != nil {
		a.log.Warn("훅에서 세션 좌표를 못 얻었다", "mode", string(kind), "error", err.Error())
		return "", false
	}
	a.cli.Session = res.Session.ID
	// ★ I-1: beatReq 에도 프로젝트 필드가 없다(wire.go) — 신호는 세션 id 경로 하나로
	// 귀속된다. hookStop 과 같은 이유로 이 쓰기는 a.proj.ID 를 안 읽으므로 프로젝트
	// 채택 여부와 무관하다.
	if _, werr := a.cli.Write(ctx, "beat",
		"/api/v1/sessions/"+urlPath(res.Session.ID)+"/signals",
		beatOf(kind, paths, head)); werr != nil {
		a.log.Warn("신호 기록 실패", "mode", string(kind), "error", werr.Error())
	}
	return res.Session.ID, !stale
}

// hookSessionEnd 는 떠나는 대화의 받는 곳을 끝 표지로 닫고, /clear 면 그 카드를 닫는다.
//
// ★ reason 은 **끝나는 이유**이지 시작하는 것의 이름이 아니다. 2.1.221·2.1.222 는 `clear`(clearConversation)와
// `resume`(돌고 있는 REPL 의 대화 갈아타기 · /fork)에만 쐈고, 2.1.337 은 정상 종료 경로에도 쏜다(바이너리 실측). hooks.json 은
// matcher 를 안 둔다 - 받는 곳의 끝 표지(「그 cc 가 이 프로세스를 떠났다」)는 모든 사유에 맞다. 종료 사유의 훅은 async 라 프로세스가
// 끝나며 잘릴 수 있어 최선 노력이고, fd agent 의 소켓 재기가 뒤를 받친다.
//
// ★ **카드는 clear 만 닫는다.** matcher 가 넓으니 이 갈래가 유일한 거름이다 - 없으면 살아 있는 세션(resume · /fork 는 같은 프로세스가
// 계속 산다)과 정상 종료한 세션의 카드가 조용히 닫힌다.
//
// ★ /clear 뒤의 새 대화는 SessionStart 가 새 cc 로 새 카드를 연다 - 여기서 닫는 것은 떠난 대화의 카드다. 같은 cc 로 다시 열면(재개)
// store 의 "열면 살아난다"(Tx.OpenSession)가 되살린다.
func (a *App) hookSessionEnd(ctx context.Context, p HookPayload) {
	began := a.now()
	a.bindHookCWD(p)
	// 이 창의 방문이 끝났다는 관측을 서버에 알린다(사유 무관 - 표시 · 계측 전용, conv_end.go). 대화는 페이로드의 session_id 뿐이다(환경
	// 변수는 /clear 를 넘어 처음 대화로 남을 수 있다 - beaconCC). ★ 본문(방문 번호)은 지금 - 종료 사건 시점 - 짓는다: 보낼 때 증표 파일을
	// 다시 읽으면 그 사이 같은 창이 A → B → A 로 돌아온 뒤의 새 방문을 고른다. ★ 보내기는 맨 뒤다(defer): 끝 보고는 서버의 전역 쓰기 잠금
	// Tx 라, 앞에 서면 서버가 바쁠 때 그 대기가 훅 기한을 먹고 아래 기존 업무(/clear 로 떠난 빈 카드 닫기)가 빠진다. 보고의 기한은 보낼 때 잰
	// 훅의 남은 몫과 convEndBudget 가운데 짧은 것이다(convEndBudgetAt - 앞 업무가 기한을 다 먹었으면 안 보낸다).
	endReq, endOK := a.conversationEndReq(a.harnessWindow(), beaconCC(p), judge.EndSessionEnd, p.Reason)
	defer func() {
		if endOK {
			a.sendConversationEnd(ctx, endReq, convEndBudgetAt(a.now().Sub(began)))
		}
	}()
	// 받는 곳은 끝 사유와 무관하게 끝 표지로 닫는다 - 그 cc 의 대화가 이 프로세스에서 끝났다(늦은 프롬프트가 되살리지 못하게).
	turn := a.receiverTurn(p)
	defer turn.close()
	a.registerReceiver(ctx, turn, regEventEnd, "", nil)
	if p.Reason != "clear" {
		a.log.Debug("session-end: clear 가 아니라 카드는 안 닫는다", "reason", clip(p.Reason, 40))
		return
	}
	cc := a.ccSessionID(p.SessionID)
	if cc == "" {
		a.log.Warn("session-end: 세션 id 를 못 읽어 카드를 못 닫았다")
		return
	}
	res, _, err := a.OpenSession(ctx, cc, "")
	if err != nil {
		a.log.Warn("session-end: 세션 좌표를 못 얻었다", "error", err.Error())
		return
	}
	// ★ I-1: 아래 CloseSession 은 PATCH 본문에 상태·사유만 싣고 경로가 세션 id 다
	// (patchStateReq, wire.go) — 프로젝트 좌표가 요청에 없다. hookStop·beatFromHook 과
	// 같은 이유로 이 쓰기는 a.proj.ID 를 안 읽는다.
	//
	// ★ **아무것도 안 든 카드만 닫는다**(선점 · 레인 · 줄 행 - 모든 프로젝트). 닫힌 카드는 보드 카드 목록에서 빠져 그 점유자가 안 보이게
	// 되고, 그러면 항목 · 레인을 아무도 못 집는데 누가 잡았는지도 안 보인다(레인이면 뒤에 선 세션 전원이 fd lane wait 에서 선다). 셈과
	// 닫기는 서버의 한 쓰기 잠금 안이다(CloseIdleSession - service.CloseIdle). 선점은 응답에 이미 있어 미리 거른다(쓰기 한 번을 아낀다).
	//
	// 옛 서버(그 경로가 없다)면 옛 닫기로 떨어진다 - 옛 서버의 닫기 관문(선점만)이 옛 거동 그대로다. 옛 서버에서 레인 · 줄 행만 든 카드는
	// 닫히는 것이 그 판의 규율이었다.
	if len(res.Claims) > 0 {
		a.log.Info("session-end: 선점이 남아 있어 카드를 안 닫는다",
			"session_id", clip(res.Session.ID, 64), "claims", len(res.Claims))
		return
	}
	// 이 훅이 본 끝난 대화(cc)를 함께 싣는다 - 비동기 훅이 늦게 닿는 사이 그 카드가 다른 대화로 옮겨졌으면 서버가 닫지 않는다.
	_, old, cerr := a.CloseIdleSession(ctx, res.Session.ID, cc, "/clear")
	if old {
		a.log.Info("session-end: 옛 서버라 비었을 때만 닫기가 없다 - 옛 닫기로 닫는다", "session_id", clip(res.Session.ID, 64))
		_, cerr = a.CloseSession(ctx, res.Session.ID, "/clear")
	}
	var ae *APIError
	switch {
	case cerr == nil:
	case errors.As(cerr, &ae) && (ae.Code == store.CodeSessionHoldsWork || ae.Code == store.CodeSessionHoldsClaims ||
		ae.Code == service.CodeSessionConversationMoved):
		a.log.Info("session-end: 보유물이 남았거나 다른 대화의 카드라 안 닫는다", "session_id", clip(res.Session.ID, 64), "code", ae.Code)
	default:
		a.log.Warn("session-end: 카드를 못 닫았다",
			"session_id", clip(res.Session.ID, 64), "error", cerr.Error())
	}
}

var _ = service.APIVersion // 훅도 같은 계약 버전을 쓴다
var _ = time.Second

// bindHookCWD 는 훅 페이로드의 cwd 로 프로젝트 좌표와 클라이언트를 다시 정한다(cwd 가 없으면 그대로). 모든 훅이 세션 좌표 · 받는 곳
// 차례 앞에서 한 번 부른다 - 규율이 git worktree add 를 지시하므로 대화는 도중에 트리를 옮긴다.
func (a *App) bindHookCWD(p HookPayload) {
	if strings.TrimSpace(p.CWD) != "" {
		a.bindProject(resolveProject(a.env, p.CWD))
	}
}

// derivedFailed 는 파생 결과 d 에 이름이 axis 인 실패가 있나다. 순수 함수다.
func derivedFailed(d service.Derived, axis string) bool {
	for _, f := range d.Failures {
		if f.Axis == axis {
			return true
		}
	}
	return false
}

// beatOf 는 신호 요청 본문이다(head 가 있으면 그 앞부분 · 순번을 싣는다).
func beatOf(kind model.SignalKind, paths []string, head *beatReq) beatReq {
	r := beatReq{Kind: string(kind), Paths: paths}
	if head != nil {
		r.Head, r.Seq = head.Head, head.Seq
	}
	return r
}
