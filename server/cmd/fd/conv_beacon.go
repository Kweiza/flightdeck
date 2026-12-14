package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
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
// <상태>/convs/<기계>-<하네스 pid>-<시작 시각>.json   window.ConvBeacon - 그 창의 마지막 cc
//
// ★ 쓰는 훅은 동기 훅 셋(session-start · user-prompt · stop)뿐이다. 하네스는 동기 훅이 끝나기를 기다리므로 /clear 앞 대화의 그것은
//   SessionStart(clear) 전에 끝난다. 비동기 훅(post-tool · pre-compact · session-end)은 /clear 뒤에 늦게 끝나 새 cc 를 옛 cc 로 되돌릴 수
//   있어 쓰지 않는다(session-end 는 바로 /clear 의 끝에 옛 cc 로 뜬다).
// ★ 값이 같으면 쓰지 않는다(매 프롬프트 · 매 턴 끝이다). 폴더 · 파일은 privDir 규율(0700 · 0600 · 심볼릭 안 따라감)이다.
// ★ 창 식별은 채팅 답의 창 식별과 같은 harnessProcOf 다 - 못 가리면(하네스 못 잼 · 시작 시각 못 읽는 플랫폼) 비콘을 읽지도 쓰지도 않는다.

const (
	convsDirName = "convs"
	convFileMax  = 4 << 10 // 비콘 하나의 읽기 상한
	// convPruneMax 는 끝난 창 훑기 한 번(SessionStart 의 가지치기 · fd agent 의 끝 보고)이 읽어 재는 이 기계 창 수의 상한이다(넘는 것은 다음
	// 훑기가 잰다 - 남의 기계 파일과 훑는 쪽이 고르지 않은 창은 세지 않는다, scanConvWindows).
	convPruneMax = 256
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
func (a *App) touchConvBeacon(cc string) (k window.Key, prev window.ConvBeacon, found bool) {
	// 사람 손 판정을 끈 손잡이(FD_HUMAN_DRIVEN=legacy)면 옛 동작이다 - 하네스를 재지 않고 비콘도 없다(/clear 배너도 없다).
	if !ccShape.MatchString(cc) || a.human().Config.Legacy {
		return window.Key{}, window.ConvBeacon{}, false
	}
	if k = a.harnessWindow(); !k.Valid() {
		return k, window.ConvBeacon{}, false
	}
	d, err := a.openConvs()
	if err != nil {
		a.log.Debug("대화 비콘 폴더를 못 열었다", "error", err.Error())
		return k, window.ConvBeacon{}, false
	}
	defer d.close()
	name := k.FileName()
	if raw, err := d.read(name, convFileMax); err == nil && json.Unmarshal(raw, &prev) == nil {
		found = true
	}
	// 판별자를 못 읽었으면 이 창의 앞 비콘이 적은 것을 둔다 - 일시 실패로 판별자를 지우지 않는다(같은 좌표 = 같은 프로세스가 적었다).
	h := convHost()
	if !h.Marked() && found && prev.Key() == k {
		h = prev.Host
	}
	next := window.ConvBeaconOf(k, h, cc)
	if found && prev == next {
		return k, prev, found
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
	k := window.Key{MachineID: a.machine, ClaudePID: ppid, Started: started}
	switch {
	case errors.Is(err, window.ErrUnsupported):
		return convFollow{off: "이 플랫폼(" + runtime.GOOS + ")은 프로세스 시작 시각을 못 읽어 대화 비콘이 없다(linux · darwin 만)"}
	case err != nil:
		return convFollow{off: "하네스 프로세스의 시작 시각을 못 읽었다: " + clip(err.Error(), 200)}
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
// 있다)은 안 건드린다. 시작 시각을 못 읽는 플랫폼이면 아무것도 안 지운다(그 플랫폼은 그 파일들을 쓰지도 않는다). SessionStart 만 부른다.
func (a *App) pruneConvBeacons() {
	if strings.TrimSpace(a.machine) == "" {
		return
	}
	if _, err := convLaunchedOf(os.Getpid()); errors.Is(err, window.ErrUnsupported) {
		return
	}
	root, now := agentRoot(a.env, homeDir(a.env)), time.Now()
	ended, _, _ := scanConvWindows(root, a.machine, convHost(), func(_ string, newest time.Time) bool { return now.Sub(newest) > convRetireAge }, convPruneMax)
	for _, w := range ended {
		retireConvWindowAt(root, w.Key, a.log)
	}
	a.pruneWcredTemps(now)
}

// endedWindow 는 끝난 창 훑기(scanConvWindows)가 낸 끝난 창 하나다: 좌표와, 그 창 파일의 호스트 판별자가 지금 프로세스와 맺는 관계
// (HostThisBoot · HostPastBoot · HostUnmarked - HostElsewhere 는 끝난 창으로 내지 않는다).
type endedWindow struct {
	Key window.Key
	Rel window.HostRelation
}

// scanConvWindows 는 상태 폴더 root 에서 기계 machine 의 창 파일(convWindowDirs - 같은 창은 폴더마다 같은 이름)을 지금 프로세스의 호스트
// 판별자 cur(못 읽었으면 영값)로 훑는다. present 는 이 기계의 창 파일 이름 전부(못 읽는 것 포함)이고, ended 는 그 가운데 want(이름, 그 창
// 파일들 가운데 가장 새 수정 시각)가 받은 것을 이름 순으로 많아야 max 개 읽어 끝난 창으로 잰 것이다. 내용의 좌표가 그 이름 · 이 기계와
// 다르거나 못 읽은 파일은 끝난 창으로 치지 않는다. 나이를 못 잰 파일은 지금 쓴 것으로 친다(오래됐다고 지우지 않는다). 폴더 목록을 못 읽으면
// ok 가 거짓이고 아무 창도 내지 않는다 - 다른 폴더의 같은 창 파일이 안 보이는 채로 그 창의 나이를 잴 수 없고, 부르는 쪽은 present 가 비었다고
// 「파일이 사라졌다」로 읽으면 안 된다. 남의 기계 파일은 이름 머리로 거르고 상한에 세지 않는다.
//
// ★ 끝은 그 창 파일의 판별자(window.Host.Relation)로 먼저 가른다 - pid 를 재기 **전에**:
//   - 이 호스트의 이 부팅 · 이 pid 이름공간(HostThisBoot): pid 표로 잰다(convWindowDead).
//   - 이 호스트의 앞 부팅(HostPastBoot): 재부팅이 그 부팅의 프로세스를 모두 끝냈다 - 재지 않고 끝.
//   - 다른 호스트 · 다른 이름공간 · 지금 판별자를 못 읽음(HostElsewhere): 끝난 창으로 내지 않는다(보고도 지우기도 없음). 상태 폴더를 함께
//     쓰는 남의 산 창을 이 pid 표로 재면 끝났다고 보기 때문이다. 그 파일은 그 호스트의 훑기가 맡는다.
//   - 판별자 없음(HostUnmarked - 옛 판 훅 · 적을 때 못 읽음): pid 표로 잰다. 부르는 쪽이 정한다 - fd agent 는 보고하지 않고(어느 호스트의
//     창인지 증명이 없다), 가지치기는 convRetireAge 를 넘은 것만 걷는다(옛 판의 가지치기와 같은 판정 - 그 파일이 영영 남지 않게 하는 상한).
//   - 한 창의 파일 둘이 다른 관계를 말하면 Elsewhere > ThisBoot > PastBoot > Unmarked 순으로 조심스러운 쪽을 따른다(cautiousRelation).
//
// ★ 상한은 want 가 받은 것만 센다. 가지치기에서 아직 젊은 끝난 창(agent 몫)이나 agent 가 이미 정리한 창이 이름 순 앞자리를 채워 뒤의 창을
// 영영 못 보는 일이 없다.
func scanConvWindows(root, machine string, cur window.Host, want func(name string, newest time.Time) bool, max int) (ended []endedWindow, present map[string]bool, ok bool) {
	present = map[string]bool{}
	if strings.TrimSpace(machine) == "" {
		return nil, present, false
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
	newest := map[string]time.Time{}
	for _, src := range convWindowDirs {
		d, err := openPrivDirExisting(root, src.name)
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			return nil, map[string]bool{}, false
		}
		dirs = append(dirs, opened{d, src.key})
		names, err := d.names()
		if err != nil {
			return nil, map[string]bool{}, false
		}
		for _, name := range names {
			if !strings.HasSuffix(name, ".json") || !strings.HasPrefix(name, mine) {
				continue
			}
			present[name] = true
			at := time.Now()
			if fi, err := d.stat(name); err == nil {
				at = fi.ModTime()
			}
			if at.After(newest[name]) {
				newest[name] = at
			}
		}
	}
	names := make([]string, 0, len(present))
	for name := range present {
		names = append(names, name)
	}
	slices.Sort(names)
	seen := 0
	for _, name := range names {
		if !want(name, newest[name]) {
			continue
		}
		if seen++; seen > max {
			break
		}
		var k window.Key
		rel, read := window.HostUnmarked, false
		for _, o := range dirs {
			raw, err := o.d.read(name, convFileMax)
			if err != nil {
				continue
			}
			fk, h, ok := o.key(raw)
			if !ok || fk.MachineID != machine || fk.FileName() != name {
				continue
			}
			k, read = fk, true
			rel = cautiousRelation(rel, h.Relation(cur))
		}
		if !read {
			continue
		}
		switch {
		case rel == window.HostElsewhere:
		case rel == window.HostPastBoot, convWindowDead(k):
			ended = append(ended, endedWindow{Key: k, Rel: rel})
		}
	}
	return ended, present, true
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

// convHostOf 는 창 파일을 적고 훑는 쪽의 호스트 판별자 읽기다(window.HostOf). 시험이 바꿔 끼운다(다른 호스트 · 앞 부팅 · 못 읽음).
var convHostOf = window.HostOf

// convHost 는 지금 프로세스의 호스트 판별자다 - 못 읽으면 영값(판별자 없음)이다.
func convHost() window.Host {
	h, err := convHostOf()
	if err != nil {
		return window.Host{}
	}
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
