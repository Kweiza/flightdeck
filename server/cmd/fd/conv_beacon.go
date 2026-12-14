package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math/rand/v2"
	"os"
	"runtime"
	"slices"
	"strings"
	"time"

	"github.com/kweiza/flightdeck/internal/service"
	"github.com/kweiza/flightdeck/internal/window"
)

// 대화 비콘과 /clear 배너 - 이 창(하네스 프로세스)이 마지막으로 연 대화를 이 기기에 적어 두고, SessionStart(clear) 에서 그 값이 새 대화와
// 다르면 「옛 대화가 물은 카드」를 서버에 거꾸로 물어 한 줄을 낸다(DESIGN 「/clear 뒤 옛 물음」).
// <상태>/convs/<기계>-<하네스 pid>-<시작 시각>-<pid 표>.json   window.ConvBeacon - 그 창의 마지막 cc(이름은 window.Key.FileName)
//
// ★ 쓰는 훅은 동기 훅 셋(session-start · user-prompt · stop)뿐이다. 하네스는 동기 훅이 끝나기를 기다리므로 /clear 앞 대화의 그것은
//   SessionStart(clear) 전에 끝난다. 비동기 훅(post-tool · pre-compact · session-end)은 /clear 뒤에 늦게 끝나 새 cc 를 옛 cc 로 되돌릴 수
//   있어 쓰지 않는다(session-end 는 바로 /clear 의 끝에 옛 cc 로 뜬다).
// ★ 값이 같으면 쓰지 않는다(매 프롬프트 · 매 턴 끝이다). 폴더 · 파일은 privDir 규율(0700 · 0600 · 심볼릭 안 따라감)이다.
// ★ 창 식별은 채팅 답의 창 식별과 같은 harnessWindow 다(하네스 프로세스 + pid 표) - 못 가리면(하네스 못 잼 · 시작 시각 · 부팅 판별자를 못
//   읽음 · 그런 플랫폼) 비콘을 읽지도 쓰지도 않는다.

const (
	convsDirName = "convs"
	convFileMax  = 4 << 10 // 비콘 하나의 읽기 상한
	// convPruneMax 는 끝난 창 훑기 한 번(SessionStart 의 가지치기 · fd agent 의 끝 보고)이 읽어 재는 이 기계 창 수의 상한이다(넘는 것은 다음
	// 훑기가 잰다 - 남의 기계 파일 · 훑는 쪽이 고르지 않은 창 · 남의 호스트 창은 세지 않는다, scanConvWindows).
	convPruneMax = 256
	// convScanReadMax 는 끝난 창 훑기 한 번이 내용을 읽는 창 수의 바깥 상한이다(남의 호스트 창까지 센다 - 그것이 쌓여도 훑기 한 번의 비용을
	// 묶는다). convScanLookMax 는 want 에 묻는(나이를 재는) 창 수의 상한이다 - 받지 않는 창(젊은 창 · 정리한 창)이 쌓여도 묶는다.
	convScanReadMax = 4096
	convScanLookMax = 2 * convScanReadMax
	// convElsewhereOld 는 남의 호스트 창 파일을 「오래됐다」로 로그에 가르는 나이다. 지우지는 않는다: 산 창이 이 나이 안에 그 파일을 다시
	// 쓴다는 보장이 없다(비콘은 값이 같으면 안 쓰고, 증표 파일은 새 방문에만 쓴다) - 나이로는 남의 산 창과 끝난 창을 못 가른다.
	convElsewhereOld = 90 * 24 * time.Hour
	// convRetireAge 는 SessionStart 의 가지치기가 끝난 창의 파일을 걷는 나이다(그 창 파일들 가운데 가장 새것 기준). 갓 끝난 창의 끝 보고와
	// 파일 지우기는 fd agent 몫이고(분 단위), 이것은 agent 가 없는 설치의 상한이다 - 둘이 겹치지 않게 넉넉히 둔다.
	convRetireAge = 30 * 24 * time.Hour
	// pastAsksBudget 은 SessionStart(clear) 의 역조회 하위 기한의 상한이다 - 배너 한 줄 몫이라 넘으면 그 줄만 버린다. 훅의 남은 몫이 더
	// 짧으면 그것이다(pastAsksBudgetAt).
	pastAsksBudget = 1500 * time.Millisecond
	// sessionStartHookTimeout 은 hooks.json 의 SessionStart 훅 기한이다(시험이 그 파일과 맞댄다). sessionStartTail 은 그 안에서 배너를
	// 짓고 내는 몫으로 남겨 두는 시간이다.
	sessionStartHookTimeout = 10 * time.Second
	sessionStartTail        = 1 * time.Second
)

// hookBudgetAt 은 SessionStart 훅이 elapsed 만큼 돈 뒤 상한 limit 인 하위 일의 기한이다: limit 와 훅의 남은 몫(기한 - 끝 몫 - 지난 시간)
// 가운데 짧은 것, 남은 몫이 없으면 0(하지 않는다). 순수 함수다.
func hookBudgetAt(limit, elapsed time.Duration) time.Duration {
	return budgetLeft(limit, sessionStartHookTimeout-sessionStartTail, elapsed)
}

// budgetLeft 는 쓸 수 있는 몫 room 가운데 elapsed 를 쓴 뒤 상한 limit 인 하위 일의 기한이다: limit 와 남은 몫 가운데 짧은 것, 남은 몫이 없으면
// 0(하지 않는다). 훅마다의 기한 함수(hookBudgetAt · convEndBudgetAt)가 이것 하나를 쓴다. 순수 함수다.
func budgetLeft(limit, room, elapsed time.Duration) time.Duration {
	return max(0, min(limit, room-elapsed))
}

// pastAsksBudgetAt 은 훅이 elapsed 만큼 돈 뒤의 역조회 기한이다(hookBudgetAt - 상한 pastAsksBudget).
func pastAsksBudgetAt(elapsed time.Duration) time.Duration {
	return hookBudgetAt(pastAsksBudget, elapsed)
}

// convBeaconEvent 는 그 훅 이름이 대화 비콘을 고치는가다(session-start 는 고치기 전 값을 읽어야 해서 그 훅이 직접 부른다).
func convBeaconEvent(event string) bool { return event == "user-prompt" || event == "stop" }

// beaconCC 는 대화 비콘에 적을 cc 다: 훅 페이로드의 session_id 뿐이다. 페이로드를 못 읽었을 때 환경 변수(CLAUDE_CODE_SESSION_ID)로
// 물러나지 않는다 - 하네스 프로세스의 환경은 /clear 를 넘어 처음 대화의 cc 로 남을 수 있어, 그 값으로 고치면 비콘이 옛 대화로 되돌아간다.
func beaconCC(p HookPayload) string { return strings.TrimSpace(p.SessionID) }

// openConvs 는 대화 비콘 폴더를 재고(없으면 만든다) 연다.
func (a *App) openConvs() (*privDir, error) {
	return openPrivDir(agentRoot(a.env, homeDir(a.env)), convsDirName)
}

// touchConvBeacon 은 이 창의 대화 비콘을 cc 로 고치고, 이 창의 좌표 k 와 고치기 전에 읽은 비콘(found 가 거짓이면 없음 · 못 읽음)을 낸다.
// 창을 못 가리면 k 가 반쪽이고 아무것도 읽고 쓰지 않는다. 실패는 로그(Debug)만이다 - 배너 하나를 잃을 뿐 세션을 막지 않는다.
//
// fillID 는 비콘 판별자의 빈 ID 를 채워도 되는가다 - SessionStart(세션마다 한 번)만 참이다. 턴마다 하네스가 기다리는 훅(UserPromptSubmit ·
// Stop)은 빈 ID 를 채우려고 ID 를 읽지 않는다: 첫 쓰기에서 ID 를 못 읽은 까닭이 부하로 ioreg 가 늦은 것이면, 그 부하가 이어지는 동안 사람이
// 프롬프트를 칠 때마다 · 턴이 끝날 때마다 기한만큼 늦어진다. 채우는 읽기는 짧은 기한(hostIDFillBudget)이다. 비콘을 처음 짓는 쓰기는 어느
// 훅이든 기본 기한으로 한 번 읽는다(창마다 한 번 - 그 뒤로는 앞 비콘의 판별자를 쓴다).
func (a *App) touchConvBeacon(cc string, fillID bool) (k window.Key, prev window.ConvBeacon, found bool) {
	// 사람 손 판정을 끈 손잡이(FD_HUMAN_DRIVEN=legacy)면 옛 동작이다 - 하네스를 재지 않고 비콘도 없다(/clear 배너도 없다).
	if !ccShape.MatchString(cc) || a.human().Config.Legacy {
		return window.Key{}, window.ConvBeacon{}, false
	}
	if k = a.harnessWindow(); !k.Valid() || k.Space == "" {
		return k, window.ConvBeacon{}, false
	}
	d, err := a.openConvs()
	if err != nil {
		a.log.Debug("대화 비콘 폴더를 못 열었다", "error", err.Error())
		return k, window.ConvBeacon{}, false
	}
	defer d.close()
	name := k.FileName()
	raw, rerr := d.read(name, convFileMax)
	if rerr == nil && json.Unmarshal(raw, &prev) == nil {
		found = true
	}
	// 이 이름의 파일이 이 창의 것이 아니면 남의 것(판별자의 pid 표가 다름 · 새 판의 꼴 - foreignWindowFile)은 덮어쓰지 않고, 손상(꼴이 깨짐 ·
	// 좌표만 안 맞음)은 새로 짓는다. 있는데 못 읽은 파일(일시 오류일 수 있다)은 건드리지 않는다.
	var mine window.Host
	switch {
	case rerr != nil && !errors.Is(rerr, os.ErrNotExist):
		a.log.Debug("이 창 좌표의 대화 비콘을 못 읽었다 - 덮어쓰지 않는다", "reason", "read_failed")
		return k, prev, found
	case rerr == nil && foreignWindowFile(raw, window.ConvBeaconV, k):
		a.log.Debug("이 창 좌표의 대화 비콘이 이 창의 것이 아니다 - 덮어쓰지 않는다", "reason", "not_this_window")
		return k, prev, found
	case found && prev.Key() == k:
		mine = prev.Host
	}
	// 판별자는 처음 쓸 때 정하고 바꾸지 않는다(앞 비콘의 것 - 같은 좌표 = 같은 pid 표). 지을 판별자가 이 좌표의 pid 표가 아니면 쓰지 않는다.
	h := a.windowHostFor(k, mine)
	if h.Space() != k.Space {
		a.log.Debug("대화 비콘에 적을 판별자를 못 지었다", "reason", "host_unreadable")
		return k, prev, found
	}
	// 값이 같으면 쓰지 않는다 - 다만 SessionStart 는 판별자의 ID 가 빈 비콘의 ID 를 짧은 기한으로 읽어 채운다(대화 하나로 쭉 쓰이는 창은
	// 비콘을 다시 쓸 일이 없어, 첫 쓰기에서 못 읽은 ID 가 재부팅 뒤 「ID 모름 = 남의 것」으로 굳는다). ID 가 찬 비콘은 읽지 않으니 정상 창의
	// 비용은 늘지 않는다.
	next := window.ConvBeaconOf(k, h, cc)
	if fillID {
		next.Host = hostWithID(next.Host, a.fillHostID) // ID 가 찼으면 읽지 않는다
	}
	if found && prev == next {
		return k, prev, found // 같은 값(ID 를 못 읽었거나 채우지 않는 훅 포함) - 쓸 것이 없다
	}
	buf, err := json.Marshal(next)
	if err == nil {
		err = d.writeAtomic(name, buf)
	}
	if err != nil {
		a.log.Debug("대화 비콘을 못 적었다", "error", err.Error())
	}
	return k, prev, found
}

// readConvBeacon 은 좌표 k 의 창 비콘이 적은 대화(cc)를 **읽기만** 한다(폴더도 만들지 않는다 - 비콘을 고치는 것은 훅뿐이다). 좌표가 반쪽 ·
// 폴더나 파일이 없음 · 못 읽음 · 내용의 좌표가 k 와 다름(남의 창 · 다른 기계) · cc 꼴이 틀림이면 ok 가 거짓이다 - 모르면 따라가지 않는다.
func (a *App) readConvBeacon(k window.Key) (cc string, ok bool) {
	return readConvBeaconIn(agentRoot(a.env, homeDir(a.env)), k)
}

// readConvBeaconIn 은 상태 폴더 root 에서 좌표 k 의 창 비콘이 적은 대화를 읽는다(readConvBeacon 의 몸 - fd agent 도 쓴다).
func readConvBeaconIn(root string, k window.Key) (cc string, ok bool) {
	if !k.Valid() {
		return "", false
	}
	d, err := openPrivDirExisting(root, convsDirName)
	if err != nil {
		return "", false
	}
	defer d.close()
	raw, err := d.read(k.FileName(), convFileMax)
	if err != nil {
		return "", false
	}
	var b window.ConvBeacon
	if json.Unmarshal(raw, &b) != nil || b.V != window.ConvBeaconV || b.Key() != k || !ccShape.MatchString(b.CC) {
		return "", false
	}
	return b.CC, true
}

// convMissReason 은 좌표 k 의 비콘을 못 읽은 까닭이다(MCP 가 처음 못 읽은 호출에 한 번 묻는다 - mcpsrv.WithConversationMiss). 읽기만 한다.
// 이 기기의 다른 창 비콘은 있는데 이 좌표만 없으면 좌표 불일치(MCP 의 부모가 훅이 재는 하네스 프로세스와 다르다)이고, 이 기기 비콘이
// 하나도 없으면 훅이 비콘을 안 쓴다(옛 판 훅 · 훅 없음). 이 좌표의 파일이 있는데 못 읽었으면 꼴 · 판이 다르다.
func (a *App) convMissReason(k window.Key) string {
	d, err := openPrivDirExisting(agentRoot(a.env, homeDir(a.env)), convsDirName)
	if err != nil {
		return "이 기기에 대화 비콘 폴더가 없다 - 훅이 비콘을 안 쓴다(옛 판 훅 · 훅 없음)"
	}
	defer d.close()
	names, err := d.names()
	if err != nil {
		return "대화 비콘 폴더를 못 읽었다"
	}
	mine, own, others := window.MachineFilePrefix(a.machine), k.FileName(), 0
	for _, n := range names {
		switch {
		case n == own:
			return "이 창의 대화 비콘을 못 읽었다(꼴 · 판 · 좌표가 이 창과 다르다)"
		case strings.HasSuffix(n, ".json") && strings.HasPrefix(n, mine):
			others++
		}
	}
	if others > 0 {
		return fmt.Sprintf("이 기기의 다른 창 비콘 %d개는 있는데 이 창 좌표(하네스 pid %d)의 비콘이 없다 - MCP 의 부모가 훅이 재는 하네스 프로세스와 다르다",
			others, k.ClaudePID)
	}
	return "이 기기에 대화 비콘이 하나도 없다 - 훅이 비콘을 안 쓴다(옛 판 훅 · 훅 없음)"
}

// convFollow 는 MCP 가 이 창의 대화를 따라가는 재료다: 매 도구 호출 부를 「이 창의 지금 대화」 읽기(read), 그 읽기가 못 읽었을 때의 까닭
// (miss), 아예 못 따라갈 때의 까닭(off - 이때 read · miss 는 nil 이다).
type convFollow struct {
	read func() (string, bool)
	miss func() string
	off  string
	// key 는 그 창의 좌표다(따라갈 수 있을 때만 - off 면 반쪽). 넘겨받기 · 선점 요청이 이 좌표의 증표 파일을 싣는다(mcpBackend.win).
	key window.Key
}

// mcpConversation 은 MCP 프로세스(부모 = 하네스 pid ppid)의 convFollow 다. 창 좌표는 기동 때 **한 번** 짓는다: 이 기계 · 부모 pid · 그
// 프로세스의 시작 시각 - 훅이 대화 비콘을 적는 좌표(harnessProcOf)와 같은 하네스 프로세스다(MCP 는 하네스가 바로 띄운다). 읽기와 까닭
// 짓기가 같은 좌표를 쓴다(시작 시각을 두 번 재면 둘이 다른 프로세스를 볼 수 있다). 못 지으면 off 가 그 까닭이다(플랫폼 미지원 - 대화 비콘은
// linux · darwin 만 · 부모가 init · 시작 시각 못 읽음). 사람 손 판정을 끈 손잡이(FD_HUMAN_DRIVEN=legacy)면 훅이 비콘을 안 쓰므로 off 다.
// MCP 는 기동 때 cc 그대로이고, 그 사실을 첫 도구 호출이 한 번 말한다(mcpsrv.WithConversationOff).
func (a *App) mcpConversation(ppid int) convFollow {
	if loadHumanConfig(a.env, homeDir(a.env)).Legacy {
		return convFollow{off: EnvHumanDriven + "=legacy 라 훅이 대화 비콘을 안 쓴다"}
	}
	if ppid <= 1 {
		return convFollow{off: fmt.Sprintf("부모 프로세스(하네스)를 못 가렸다(부모 pid %d)", ppid)}
	}
	started, err := window.LaunchedOf(ppid)
	boot, berr := convBootOf()
	k := window.Key{MachineID: a.machine, ClaudePID: ppid, Started: started, Space: boot.Space()}
	switch {
	case errors.Is(err, window.ErrUnsupported):
		return convFollow{off: "이 플랫폼(" + runtime.GOOS + ")은 프로세스 시작 시각을 못 읽어 대화 비콘이 없다(linux · darwin 만)"}
	case err != nil:
		return convFollow{off: "하네스 프로세스의 시작 시각을 못 읽었다: " + clip(err.Error(), 200)}
	case berr != nil || k.Space == "":
		return convFollow{off: "이 호스트의 부팅 판별자를 못 읽어 창 좌표를 못 지었다"}
	case !k.Valid():
		return convFollow{off: "이 창의 좌표를 못 지었다(기계 id · 시작 시각)"}
	}
	return convFollow{
		read: func() (string, bool) { return a.readConvBeacon(k) },
		miss: func() string { return a.convMissReason(k) },
		key:  k,
	}
}

// pruneConvBeacons 는 이 기계의 끝난 지 오래된 창 파일(대화 비콘 · 창 증표 - convWindowDirs)을 걷는다: 그 창의 파일 가운데 가장 새것도
// convRetireAge 보다 오래됐고 그 창이 끝났으면(scanConvWindows - 판별자 없는 옛 창 포함) 그 창의 파일을 함께 지운다(retireConvWindowAt). 갓 끝난 창은 두고, 그 창의
// 끝(하네스 프로세스 사라짐)을 서버에 알리고 파일을 지우는 것은 fd agent 몫이다(agent_conv_end.go) - 가지치기가 먼저 지우면 그 보고의
// 재료(증표 · 대화)가 사라진다. 그래서 이 함수는 agent 가 없는 설치(또는 agent 가 보고하지 못한 창)의 상한일 뿐이다. 시작 시각을 잠깐 못
// 읽은 산 창(권한 · 일시 오류)은 둔다. 남의 기계 파일(공유 홈 - 파일 이름 머리로 거르고 상한에 세지 않는다)과 못 읽는 파일(쓰는 중일 수
// 있다)과 남의 호스트 창(나이와 상관없이 - 로그만)은 안 건드린다. 시작 시각을 못 읽는 플랫폼이면 아무것도 안 지운다(그 플랫폼은 그 파일들을
// 쓰지도 않는다). SessionStart 만 부른다. 지금 호스트의 ID 는 다른 부팅의 창(앞 부팅일 수 있다)이 있을 때만 읽는다(hostProbe - darwin 은 외부 명령).
func (a *App) pruneConvBeacons() {
	if strings.TrimSpace(a.machine) == "" {
		return
	}
	if _, err := convLaunchedOf(os.Getpid()); errors.Is(err, window.ErrUnsupported) {
		return
	}
	root, now := agentRoot(a.env, homeDir(a.env)), time.Now()
	boot, _ := convBootOf()
	// 기억이 없는 프로세스라 시작 자리는 무작위다 - 지금 pid 표가 아닌 창이 읽기 상한보다 많아도 띄움을 거듭하면 모두 읽힌다.
	sc := scanConvWindows(root, a.machine, &hostProbe{cur: boot, id: a.hostID},
		func(_ string, newest func() time.Time) bool { return now.Sub(newest()) > convRetireAge }, convPruneMax, convPruneStart())
	for _, w := range sc.ended {
		retireConvWindowAt(root, w.Key, a.log)
	}
	if len(sc.elsewhere) > 0 {
		a.log.Debug("가지치기: 남의 호스트 창은 두었다", "elsewhere", len(sc.elsewhere), "elsewhere_old", sc.elsewhereOld(now))
	}
	a.pruneWcredTemps(now)
}

// endedWindow 는 끝난 창 훑기(scanConvWindows)가 낸 끝난 창 하나다: 좌표와, 그 창 파일의 호스트 판별자가 지금 프로세스와 맺는 관계
// (HostThisBoot · HostPastBoot · HostUnmarked - HostElsewhere 는 끝난 창으로 내지 않는다).
type endedWindow struct {
	Key window.Key
	Rel window.HostRelation
}

// elsewhereWindow 는 끝난 창 훑기가 읽은 남의 호스트 창(HostElsewhere) 하나다: 파일 이름과 그 창 파일들 가운데 가장 새 수정 시각.
type elsewhereWindow struct {
	Name   string
	Newest time.Time
}

// convScan 은 끝난 창 훑기 한 번의 결과다(scanConvWindows).
type convScan struct {
	ended     []endedWindow
	elsewhere []elsewhereWindow
	// present 는 이 기계의 창 파일 이름 전부(못 읽는 것 포함)다.
	present map[string]bool
	// ok 가 거짓이면 폴더 목록을 못 읽었다 - 아무 창도 내지 않고, present 가 비었다고 「파일이 사라졌다」로 읽으면 안 된다.
	ok bool
	// next 는 다음 훑기가 「지금 pid 표가 아닌 창」을 읽기 시작할 자리다(scanConvWindows 의 start - 돌려 가며 읽기).
	next int
}

// elsewhereOld 는 남의 호스트 창 가운데 convElsewhereOld 보다 오래된 것의 수다(로그 몫).
func (sc convScan) elsewhereOld(now time.Time) int {
	n := 0
	for _, e := range sc.elsewhere {
		if now.Sub(e.Newest) > convElsewhereOld {
			n++
		}
	}
	return n
}

// hostProbe 는 훑는 쪽의 호스트 판별자다: 부팅 판별자 cur 는 미리 읽고, 부팅을 넘는 ID 는 cur.ID 가 비었고 앞 부팅일 수 있는 파일(부팅이
// 다르고 ID 가 있음)을 처음 만났을 때 id 로 한 번 읽는다 - darwin 의 ID 는 외부 명령이라 앞 부팅 창이 없는 훑기는 읽지 않는다.
type hostProbe struct {
	cur    window.Host
	id     func() string
	idRead bool
}

// relation 은 파일의 판별자 h 가 훑는 쪽과 맺는 관계다(window.Host.Relation).
func (p *hostProbe) relation(h window.Host) window.HostRelation {
	if !p.idRead && p.id != nil && p.cur.ID == "" && p.cur.Marked() && h.Marked() && h.Boot != p.cur.Boot && h.ID != "" {
		p.cur.ID, p.idRead = p.id(), true
	}
	return h.Relation(p.cur)
}

// scanConvWindows 는 상태 폴더 root 에서 기계 machine 의 창 파일(convWindowDirs - 같은 창은 폴더마다 같은 이름)을 훑는 쪽의 호스트
// 판별자 probe(부팅 판별자를 못 읽었으면 영값)로 훑는다. want(이름, 그 창 파일들 가운데 가장 새 수정 시각을 재는 함수)가 받은 창을 읽어
// 끝난 창(ended)과 남의 호스트 창(elsewhere)으로 가른다. 내용의 좌표가 그 이름 · 이 기계와 다르거나 못 읽은 파일은 끝난 창으로 치지 않는다.
// 나이를 못 잰 파일은 지금 쓴 것으로 친다(오래됐다고 지우지 않는다). 남의 기계 파일은 이름 머리로 거르고 상한에 세지 않는다.
//
// ★ 끝은 그 창 파일의 판별자(window.Host.Relation)로 먼저 가른다 - pid 를 재기 **전에**:
//   - 이 호스트의 이 부팅 · 이 pid 이름공간(HostThisBoot): pid 표로 잰다(convWindowDead).
//   - 이 호스트의 앞 부팅(HostPastBoot): 재부팅이 그 부팅의 프로세스를 모두 끝냈다 - 재지 않고 끝.
//   - 다른 호스트 · 다른 이름공간 · 지금 판별자를 못 읽음(HostElsewhere): 끝난 창으로 내지 않는다(보고도 지우기도 없음 - elsewhere 로만 낸다).
//     상태 폴더를 함께 쓰는 남의 산 창을 이 pid 표로 재면 끝났다고 보기 때문이다. 그 파일은 그 호스트의 훑기가 맡는다.
//   - 판별자 없음(HostUnmarked - 옛 판 훅): pid 표로 잰다. 부르는 쪽이 정한다 - fd agent 는 보고하지 않고(어느 호스트의 창인지 증명이
//     없다), 가지치기는 convRetireAge 를 넘은 것만 걷는다(옛 판의 가지치기와 같은 판정 - 그 파일이 영영 남지 않게 하는 상한).
//   - 한 창의 두 파일은 같은 pid 표(이름의 넷째 조각)라 부팅 · 이름공간이 같다. ID 는 한쪽에만 있을 수 있어(처음 쓸 때 못 읽고 뒤 쓰기에서
//     채움 - hostWithID) 빈 ID 를 다른 파일의 ID 로 채운 뒤 잰다. 그래도 둘이 다른 관계를 말하면(ID 가 서로 다름) Elsewhere > ThisBoot >
//     PastBoot > Unmarked 순으로 조심스러운 쪽을 따른다(cautiousRelation).
//
// ★ 읽는 차례: 이름의 넷째 조각이 지금 pid 표인 창(이 부팅 · 이 이름공간 - ID 없이도 잰다)을 이름 순으로 먼저, 나머지(다른 pid 표 · 옛 판
// 이름)는 start 자리부터 돌려 가며 읽는다. 다음 훑기의 시작 자리가 next 다 - 부르는 쪽이 기억하거나(agent) 기억 없이 무작위로 준다(가지치기).
// 그래서 남의 것 창이 아무리 쌓여도 이 부팅의 끝난 창은 굶지 않고, 나머지도 언젠가 모두 읽힌다.
// ★ 상한: max 는 want 가 받고 남의 호스트 창이 아닌 것만 센다(가지치기에서 아직 젊은 끝난 창, agent 가 이미 정리한 창, 남의 호스트 창이
// 자리를 채워 뒤의 창을 영영 못 보는 일이 없다). 내용 읽기는 convScanReadMax, want 에 묻기(나이 재기 - 파일마다 stat)는 convScanLookMax 가
// 따로 묶는다 - 훑기 한 번의 비용이 파일 수와 상관없이 묶인다. 목록 읽기(이름)만 파일 수에 비례한다.
func scanConvWindows(root, machine string, probe *hostProbe, want func(name string, newest func() time.Time) bool, max, start int) convScan {
	sc := convScan{present: map[string]bool{}}
	if strings.TrimSpace(machine) == "" {
		return sc
	}
	mine := window.MachineFilePrefix(machine)
	type opened struct {
		d   *privDir
		key func(raw []byte) (window.Key, window.Host, bool)
	}
	var dirs []opened
	defer func() {
		for _, o := range dirs {
			o.d.close()
		}
	}()
	for _, src := range convWindowDirs {
		d, err := openPrivDirExisting(root, src.name)
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			return convScan{present: map[string]bool{}}
		}
		dirs = append(dirs, opened{d, src.key})
		names, err := d.names()
		if err != nil {
			return convScan{present: map[string]bool{}}
		}
		for _, name := range names {
			if strings.HasSuffix(name, ".json") && strings.HasPrefix(name, mine) {
				sc.present[name] = true
			}
		}
	}
	sc.ok = true
	newestOf := func(name string) time.Time {
		var newest time.Time
		for _, o := range dirs {
			at := time.Now()
			if fi, err := o.d.stat(name); errors.Is(err, os.ErrNotExist) {
				continue
			} else if err == nil {
				at = fi.ModTime()
			}
			if at.After(newest) {
				newest = at
			}
		}
		return newest
	}
	space := probe.cur.Space()
	var own, rest []string
	for name := range sc.present {
		if window.FileNameInSpace(name, space) {
			own = append(own, name)
		} else {
			rest = append(rest, name)
		}
	}
	slices.Sort(own)
	slices.Sort(rest)
	from := 0
	if len(rest) > 0 {
		from = ((start % len(rest)) + len(rest)) % len(rest)
	}
	sc.next = from
	counted, reads, looks := 0, 0, 0
	for i := range len(own) + len(rest) {
		var name string
		if i < len(own) {
			name = own[i]
		} else {
			j := i - len(own)
			name = rest[(from+j)%len(rest)]
			sc.next = (from + j) % len(rest)
		}
		if counted >= max || reads >= convScanReadMax || looks >= convScanLookMax {
			return sc
		}
		looks++
		var newest time.Time
		newestFn := func() time.Time {
			if newest.IsZero() {
				newest = newestOf(name)
			}
			return newest
		}
		if !want(name, newestFn) {
			continue
		}
		reads++
		var k window.Key
		var hosts []window.Host
		for _, o := range dirs {
			raw, err := o.d.read(name, convFileMax)
			if err != nil {
				continue
			}
			fk, h, ok := o.key(raw)
			if !ok || fk.MachineID != machine || fk.FileName() != name {
				continue
			}
			k = fk
			hosts = append(hosts, h)
		}
		rel := window.HostUnmarked
		for _, h := range sharedHostID(hosts) {
			rel = cautiousRelation(rel, probe.relation(h))
		}
		if len(hosts) > 0 && rel == window.HostElsewhere {
			sc.elsewhere = append(sc.elsewhere, elsewhereWindow{Name: name, Newest: newestFn()})
			continue
		}
		counted++
		if len(hosts) > 0 && (rel == window.HostPastBoot || convWindowDead(k)) {
			sc.ended = append(sc.ended, endedWindow{Key: k, Rel: rel})
		}
	}
	sc.next = from // 끝까지 읽었다 - 다음 훑기도 같은 자리부터
	return sc
}

// sharedHostID 는 한 창의 파일들이 적은 판별자 hosts 에서 빈 ID 를 다른 파일의 ID 로 채운 것이다(한 창의 판별자는 하나 - 같은 pid 표이고 ID
// 는 뒤 쓰기에서 채워질 수 있다, hostWithID). 서로 다른 ID 가 둘 이상이면 그대로 둔다(조심스러운 쪽 - cautiousRelation 이 가른다). 순수 함수다.
func sharedHostID(hosts []window.Host) []window.Host {
	id := ""
	for _, h := range hosts {
		switch {
		case h.ID == "":
		case id == "":
			id = h.ID
		case id != h.ID:
			return hosts
		}
	}
	out := slices.Clone(hosts)
	for i := range out {
		if out[i].ID == "" && out[i].Marked() {
			out[i].ID = id
		}
	}
	return out
}

// cautiousRelation 은 한 창의 두 파일이 말한 관계 a · b 가운데 조심스러운 쪽이다(Elsewhere > ThisBoot > PastBoot > Unmarked - 재지 않음 >
// pid 로 잼 > 재지 않고 끝 > 판별자 없음). 순수 함수다.
func cautiousRelation(a, b window.HostRelation) window.HostRelation {
	rank := func(r window.HostRelation) int {
		switch r {
		case window.HostElsewhere:
			return 3
		case window.HostThisBoot:
			return 2
		case window.HostPastBoot:
			return 1
		}
		return 0
	}
	if rank(b) > rank(a) {
		return b
	}
	return a
}

// convWindowDead 는 좌표 k 의 창이 끝났나다: 그 pid 의 시작 시각을 읽었고 다르거나, 못 읽었고 그 프로세스가 없을 때.
func convWindowDead(k window.Key) bool {
	now, err := convLaunchedOf(k.ClaudePID)
	if err != nil {
		return processGone(k.ClaudePID)
	}
	return now != k.Started
}

// convLaunchedOf 는 가지치기가 쓰는 프로세스 시작 시각 읽기다(window.LaunchedOf). 시험이 바꿔 끼운다(일시 실패).
var convLaunchedOf = window.LaunchedOf

// convPruneStart 는 가지치기 훑기의 시작 자리다(기억이 없는 프로세스라 무작위 - scanConvWindows 의 start). 시험이 바꿔 끼운다.
var convPruneStart = rand.Int

// convLaunchedAt 은 창 좌표의 시작 시각 글을 벽시계 시각으로 옮긴다(window.LaunchedAt - 옛 이름 증표 물러섬의 수정 시각 맞대기). 시험이 바꿔
// 끼운다.
var convLaunchedAt = window.LaunchedAt

// convBootOf · convHostIDOf 는 창 파일을 적고 훑는 쪽의 호스트 판별자 읽기다(window.BootOf - 부팅 · pid 이름공간, window.HostIDWithin - 부팅을
// 넘는 ID, 기한 안에서). 시험이 바꿔 끼운다(다른 호스트 · 앞 부팅 · 못 읽음 · 읽은 기한 재기).
var (
	convBootOf   = window.BootOf
	convHostIDOf = window.HostIDWithin
)

// hostIDFillBudget 은 이미 적힌 창 파일의 빈 ID 를 **채우기만** 하는 읽기의 기한이다(fillHostID). 정상 ioreg 는 수십 ms 라 넉넉하고, 부하로
// 늦는 동안 세션 열기 한 번에 더해지는 지연이 이 값으로 묶인다(새로 짓는 판별자는 기본 기한 window.HostIDBudget).
const hostIDFillBudget = 250 * time.Millisecond

// convHost 는 지금 프로세스의 호스트 판별자 전부다(부팅 + ID) - 부팅 판별자를 못 읽으면 영값(판별자 없음)이다. ID 는 외부 명령일 수 있어
// 부르는 쪽이 자주 부르지 않는다(훅은 hostID 로 프로세스마다 한 번, agent 는 agentRunner.curHost 로 실행마다 한 번).
func convHost() window.Host {
	h, err := convBootOf()
	if err != nil || !h.Marked() {
		return window.Host{}
	}
	h.ID = convHostIDOf(window.HostIDBudget)
	return h
}

// hostIDWithin 은 이 프로세스의 부팅을 넘는 호스트 ID 를 기한 d 로 읽은 것이다(convHostIDOf). 읽혔으면 다시 읽지 않고, 못 읽었으면 그보다
// 긴 기한의 요청만 다시 읽는다 - 채우기만 하는 짧은 읽기(fillHostID)가 못 읽어도 같은 프로세스의 새로 짓는 쓰기(hostID)는 기본 기한으로 한 번
// 더 읽고, 기본 기한으로 못 읽은 뒤의 짧은 읽기는 띄우지 않는다. 빈 글도 그대로 둔다.
func (a *App) hostIDWithin(d time.Duration) string {
	if a.hostIDVal == "" && a.hostIDTried < d {
		a.hostIDVal, a.hostIDTried = convHostIDOf(d), d
	}
	return a.hostIDVal
}

// hostID 는 새로 짓는 판별자의 ID 다(기본 기한 window.HostIDBudget - hostIDWithin).
func (a *App) hostID() string { return a.hostIDWithin(window.HostIDBudget) }

// fillHostID 는 이미 적힌 창 파일의 빈 ID 를 채우는 읽기다(짧은 기한 hostIDFillBudget - hostIDWithin). SessionStart 만 부른다(touchConvBeacon ·
// keepWindowCred).
func (a *App) fillHostID() string { return a.hostIDWithin(hostIDFillBudget) }

// knownHostID 는 이 프로세스가 이미 읽은 hostID 다(안 읽었으면 빈 글 - 읽지 않는다). 폴더 잠금 안처럼 외부 명령을 띄우면 안 되는 자리가 쓴다.
func (a *App) knownHostID() string { return a.hostIDVal }

// needsHostID 는 창 파일의 판별자 h 가 ID 를 채워야 하는가다(부팅 판별자는 있고 ID 가 빔). 순수 함수다.
func needsHostID(h window.Host) bool { return h.Marked() && strings.TrimSpace(h.ID) == "" }

// hostWithID 는 판별자 h 의 ID 가 비었으면 id() 로 채운 것이다. 판별자의 부팅 · 이름공간은 처음 쓸 때 굳지만 ID 는 좌표(pid 표)의 재료가
// 아니라 채워도 좌표가 그대로다 - 첫 쓰기에서 ID 를 못 읽은 창(로그인 직후 부하로 ioreg 가 늦음 · machine-id 가 늦게 생김)이 재부팅 뒤 「ID
// 모름 = 남의 것」으로 영영 남지 않게 채운다. 이미 있는 ID 는 바꾸지 않고, 채울 것이 없으면 id 를 부르지 않는다.
func hostWithID(h window.Host, id func() string) window.Host {
	if needsHostID(h) {
		h.ID = id()
	}
	return h
}

// windowHostFor 는 좌표 k 의 창 파일에 적을 호스트 판별자다(windowHostWith - ID 는 hostID).
func (a *App) windowHostFor(k window.Key, prev window.Host) window.Host {
	return windowHostWith(k, prev, a.hostID)
}

// windowHostWith 는 좌표 k 의 창 파일에 적을 호스트 판별자다. 그 창의 앞 파일 판별자 prev 의 pid 표가 k 의 것이면 그것 그대로다(판별자는
// 처음 쓸 때 정하고 바꾸지 않는다 - 그래서 ID 는 창마다 한 번 읽고, 빈 ID 는 hostWithID 가 채운다). 아니면 지금 부팅 판별자 + ID(id())이고,
// 그 pid 표가 k 의 것이 아니면(부팅 판별자를 못 읽음) 영값이다 - 부르는 쪽은 쓰지 않는다. 판별자를 못 읽은 일시 실패에 앞 값을 이어 쓰지 않는다.
func windowHostWith(k window.Key, prev window.Host, id func() string) window.Host {
	if k.Space == "" {
		return window.Host{}
	}
	if prev.Space() == k.Space {
		return prev
	}
	h, err := convBootOf()
	if err != nil || h.Space() != k.Space {
		return window.Host{}
	}
	h.ID = id()
	return h
}

// pastAsksLine 은 옛 대화 old 가 물은 카드의 배너 한 줄이다(GET /api/v1/asks?for_cc=). 셀 것이 없거나 · 거절 · 옛 서버(404) · 기한 넘김 ·
// 응답 꼴이 틀리면 빈 글이다 - 모르면 말하지 않는다.
func (a *App) pastAsksLine(ctx context.Context, old string, budget time.Duration) string {
	if budget <= 0 {
		return "" // 훅의 남은 몫이 없다 - 배너 한 줄을 버린다
	}
	ctx, cancel := context.WithTimeout(ctx, budget)
	defer cancel()
	raw, err := a.cli.ReadFresh(ctx, "/api/v1/asks?for_cc="+urlValue(old))
	if err != nil {
		a.log.Debug("옛 대화 물음을 못 읽었다", "error", clip(err.Error(), 200))
		return ""
	}
	n, more, ok := parsePastAsks(raw)
	if !ok {
		a.log.Debug("옛 대화 물음 응답의 꼴이 틀렸다")
		return ""
	}
	return pastAsksBanner(n, more)
}

// parsePastAsks 는 역조회 응답(service.PastAsks)에서 옛 대화 몫 카드 수(프로젝트마다 센 수의 합 - 서버가 (프로젝트, 카드)마다 한 장으로
// 셌다)와 잘림을 읽는다. 증명이 선 응답(for_cc: ok)이고 프로젝트 목록이 실렸을 때만 ok 다(거절 · 다른 꼴 · 빈 프로젝트 · 음수는 모름).
// 순수 함수다.
func parsePastAsks(raw []byte) (n int, more, ok bool) {
	var r struct {
		ForCC     string                    `json:"for_cc"`
		Projects  *[]service.PastAskProject `json:"projects"`
		Truncated bool                      `json:"truncated"`
	}
	if json.Unmarshal(raw, &r) != nil || r.ForCC != service.AsksForCCOK || r.Projects == nil {
		return 0, false, false
	}
	for _, p := range *r.Projects {
		if p.Project == "" || p.Cards < 0 {
			return 0, false, false
		}
		n += p.Cards
	}
	return n, r.Truncated, true
}

// pastAsksBanner 는 배너 한 줄이다(없으면 빈 글). 순수 함수다. 시간을 약속하지 않는다 - 옛 대화 몫이 대기열로 열리는 때는 그 대화의 마지막
// 관측 기준(judge.AliveAt)이지 /clear 시각이 아니고, fork 원본이 살아 있으면 그 몫은 그대로다.
//
// ★ 잘림(more)은 「옛 대화 몫이 n장보다 많다」가 아니다 - 서버의 후보 읽기가 상한에 닿았다는 것이고, 못 읽은 후보는 다른 대화 몫일 수도 있다.
// 그래서 확인한 수와 조회 한계를 나눠 말한다(「확인된 n장 · 일부 미조회」). 확인한 카드가 0장이어도 잘림이면 말한다 - 못 본 것은 없는
// 것이 아니다.
func pastAsksBanner(n int, more bool) string {
	const tail = " - 보드에서 이 대화로 넘기기 · `fd board`"
	switch {
	case more:
		return fmt.Sprintf("옛 대화(/clear 전)가 물은 카드: 확인된 %d장 · 일부 미조회", n) + tail
	case n > 0:
		return fmt.Sprintf("옛 대화(/clear 전)가 물은 카드 %d장에 답이 왔거나 기다린다", n) + tail
	}
	return ""
}
