package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"strings"
	"time"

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
	// convPruneMax 는 SessionStart 한 번이 가지치기에서 재는 비콘 수의 상한이다(넘는 것은 다음 SessionStart 가 잰다).
	convPruneMax = 256
	// pastAsksBudget 은 SessionStart(clear) 의 역조회 하위 기한이다 - 배너 한 줄 몫이라 넘으면 그 줄만 버린다(훅 기한 10초 · 보드 조회 몫).
	pastAsksBudget = 1500 * time.Millisecond
)

// convBeaconEvent 는 그 훅 이름이 대화 비콘을 고치는가다(session-start 는 고치기 전 값을 읽어야 해서 그 훅이 직접 부른다).
func convBeaconEvent(event string) bool { return event == "user-prompt" || event == "stop" }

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
	pid, started := harnessProcOf(a)
	k = window.Key{MachineID: a.machine, ClaudePID: pid, Started: started}
	if !k.Valid() {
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
	next := window.ConvBeaconOf(k, cc)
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

// pruneConvBeacons 는 이 기계의 끝난 창 비콘을 걷는다: 그 pid 의 지금 시작 시각이 비콘의 것과 다르거나 못 읽으면(프로세스가 없거나 pid 가
// 다른 프로세스로 다시 쓰였다) 지운다. 남의 기계 비콘(공유 홈)과 못 읽는 파일(쓰는 중일 수 있다)은 안 건드린다. 시작 시각을 못 읽는
// 플랫폼이면 아무것도 안 지운다(그 플랫폼은 비콘을 쓰지도 않는다). SessionStart 만 부른다(창 비콘 가지치기와 같은 자리).
func (a *App) pruneConvBeacons() {
	if strings.TrimSpace(a.machine) == "" {
		return
	}
	if _, err := window.LaunchedOf(os.Getpid()); errors.Is(err, window.ErrUnsupported) {
		return
	}
	d, err := a.openConvs()
	if err != nil {
		return
	}
	defer d.close()
	names, err := d.names()
	if err != nil {
		return
	}
	for i, name := range names {
		if i >= convPruneMax {
			break
		}
		if !strings.HasSuffix(name, ".json") {
			continue
		}
		raw, err := d.read(name, convFileMax)
		if err != nil {
			continue
		}
		var b window.ConvBeacon
		if json.Unmarshal(raw, &b) != nil || b.MachineID != a.machine || b.Key().FileName() != name {
			continue
		}
		if now, err := window.LaunchedOf(b.ClaudePID); err != nil || now != b.ClaudeStarted {
			_ = d.remove(name)
		}
	}
}

// pastAsksLine 은 옛 대화 old 가 물은 카드의 배너 한 줄이다(GET /api/v1/asks?for_cc=). 셀 것이 없거나 · 거절 · 옛 서버(404) · 기한 넘김 ·
// 응답 꼴이 틀리면 빈 글이다 - 모르면 말하지 않는다.
func (a *App) pastAsksLine(ctx context.Context, old string) string {
	ctx, cancel := context.WithTimeout(ctx, pastAsksBudget)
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

// parsePastAsks 는 역조회 응답에서 옛 대화 몫 카드 수(열린 물음 · 안 닿은 보드 답 - (프로젝트, 카드)마다 한 장)와 잘림을 읽는다. 증명이 선
// 응답(for_cc: ok)이고 두 목록이 다 실렸을 때만 ok 다(거절 · 다른 꼴은 모름). 순수 함수다.
func parsePastAsks(raw []byte) (n int, more, ok bool) {
	var r struct {
		ForCC      string        `json:"for_cc"`
		Open       *[]pastAskRef `json:"open"`
		Deliveries *[]pastAskRef `json:"deliveries"`
		OpenTrunc  bool          `json:"open_truncated"`
		DelivTrunc bool          `json:"deliveries_truncated"`
	}
	if json.Unmarshal(raw, &r) != nil || r.ForCC != "ok" || r.Open == nil || r.Deliveries == nil {
		return 0, false, false
	}
	seen := map[pastAskRef]bool{}
	for _, c := range append(append([]pastAskRef{}, *r.Open...), *r.Deliveries...) {
		if c.Project == "" || c.Item == "" {
			return 0, false, false
		}
		seen[c] = true
	}
	return len(seen), r.OpenTrunc || r.DelivTrunc, true
}

// pastAskRef 는 역조회 응답의 카드 좌표다.
type pastAskRef struct {
	Project string `json:"project"`
	Item    string `json:"item"`
}

// pastAsksBanner 는 배너 한 줄이다(없으면 빈 글). 순수 함수다. 시간을 약속하지 않는다 - 옛 대화 몫이 대기열로 열리는 때는 그 대화의 마지막
// 관측 기준(judge.AliveAt)이지 /clear 시각이 아니고, fork 원본이 살아 있으면 그 몫은 그대로다.
func pastAsksBanner(n int, more bool) string {
	if n <= 0 {
		return ""
	}
	count := fmt.Sprintf("%d장", n)
	if more {
		count = fmt.Sprintf("%d장 넘게", n)
	}
	return "옛 대화(/clear 전)가 물은 카드 " + count + "에 답이 왔거나 기다린다 - 보드에서 이 대화로 넘기기 · `fd board`"
}
