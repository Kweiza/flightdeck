package main

import (
	"context"
	"os"
	"os/user"
	"runtime"
	"strings"
	"time"

	"github.com/kweiza/flightdeck/internal/judge"
)

// fd agent 의 건강 - SessionStart 배너 꼬리 · fd doctor 줄 · fd agent status 머리 · fd setup 절이 이 한 벌(agentHealthFacts → 순수 함수)을
// 쓴다. 문구를 자리마다 두면 한 자리만 고쳤을 때 같은 상태를 다르게 말한다.

// agentHealthFacts 는 이 기기 fd agent 의 관측이다. 네트워크를 안 쓴다.
type agentHealthFacts struct {
	Supported    bool
	Running      bool // agent 잠금이 쥐어져 있다
	Run          agentRunInfo
	RunOK        bool
	Installed    bool // service.json 이 읽힌다
	Rec          agentServiceRecord
	DefOnly      string // 기록 없이 기본 라벨의 정의 파일만 남았다(그 자리)
	Root         judge.AgentRootSide
	Next         judge.AgentRootSide
	Failed       agentFailRec
	StaleTmpl    bool   // launch 머리가 이 판의 틀과 다르다
	RunCheckout  bool   // 도는 agent 의 루트가 저장소 체크아웃이다
	CacheVersion string // 플러그인 캐시에서 고른 설치본 판(fd-hook 과 같은 규칙)
	Ctl          string // 배너용: 깔림 + 꺼짐일 때만 잰 관리자 상태("loaded" · "unloaded" · "")
}

// observeAgentHealth 는 관측을 모은다. withCtl 이면 깔림 + 꺼짐일 때 관리자에게 올라 있는지 묻는다(배너의 「다시 뜨는 중」).
func observeAgentHealth(ctx context.Context, get func(string) (string, bool), withCtl bool) agentHealthFacts {
	home := homeDir(get)
	root := agentRoot(get, home)
	f := agentHealthFacts{Supported: agentSupported && ctlFor(runtime.GOOS) != nil}
	f.Running = !agentOff(root)
	if f.Running {
		f.Run, f.RunOK = readRunInfo(root)
		f.RunCheckout = f.RunOK && f.Run.Root != "" && isCheckout(f.Run.Root, home)
	}
	f.CacheVersion = installedPluginVersion(home)
	dir, suffix, err := agentServiceDir(get, home)
	if err != nil {
		return f
	}
	if d, err := openServiceDir(dir); err == nil {
		if rec, err := readRecord(d); err == nil {
			f.Installed, f.Rec = true, rec
			if r, err := d.readLine(svcRoot); err == nil {
				f.Root = observeRoot(r, home)
			} else {
				f.Root = judge.AgentRootSide{Path: "(없음)"}
			}
			if n, err := d.readLine(svcNext); err == nil {
				f.Next = observeRoot(n, home)
			}
			f.Failed = readFailRec(d)
			if b, err := d.read(svcLaunch, svcFileMax); err != nil || !strings.HasPrefix(string(b), "#!/bin/sh\n"+launchHeadV1+" ") {
				f.StaleTmpl = true
			}
		}
		d.close()
	}
	if !f.Installed {
		unit, _ := agentUnitPaths(runtime.GOOS, get, home, defaultAgentLabel(runtime.GOOS, osUserName(), suffix))
		if _, err := os.Lstat(unit); err == nil {
			f.DefOnly = unit
		}
	}
	if withCtl && f.Installed && !f.Running {
		if c := ctlFor(runtime.GOOS); c != nil {
			cctx, cancel := context.WithTimeout(ctx, time.Second)
			if loaded, _, err := c.State(cctx, f.Rec.Label); err == nil {
				f.Ctl = map[bool]string{true: "loaded", false: "unloaded"}[loaded]
			}
			cancel()
		}
	}
	return f
}

// agentOffNotInstalled 는 서비스가 안 깔린 기기의 꺼짐 줄이다(doctor · status 같은 말).
const agentOffNotInstalled = "fd agent 꺼짐 - 초인종이 안 간다(fd agent install 로 사용자 서비스에 건다)"

// healthLine 은 줄 하나다(Warn 이면 doctor 가 ! 를 단다).
type healthLine struct {
	Warn bool
	Text string
}

// agentHealthLines 는 doctor · status 가 내는 줄이다: 첫 줄이 켜짐 · 꺼짐, 나머지는 서비스의 사정. 순수 함수다.
func agentHealthLines(f agentHealthFacts) []healthLine {
	if !f.Supported {
		return []healthLine{{false, "fd agent - 이 플랫폼에서는 서비스로 못 건다(fd agent run 을 직접 띄운다)"}}
	}
	var out []healthLine
	switch {
	case f.Running && f.RunOK && f.Run.Service:
		out = append(out, healthLine{false, "fd agent 켜짐 - 서비스 " + orDash(f.Rec.Label) + " · 판 " + orDash(f.Run.Version)})
	case f.Running && f.RunOK:
		out = append(out, healthLine{false, "fd agent 켜짐 - 손으로 띄움(fd agent status 로 서버마다 본다)"})
	case f.Running:
		out = append(out, healthLine{false, "fd agent 켜짐(fd agent status 로 서버마다 본다)"})
	case f.Installed:
		out = append(out, healthLine{true, "fd agent 꺼짐 - 서비스 " + f.Rec.Label + " 이 깔렸는데 안 돈다(로그 " + agentLogWhere(f.Rec) + ")"})
	case f.DefOnly != "":
		out = append(out, healthLine{true, "fd agent 꺼짐 - 서비스 정의만 남았다(" + f.DefOnly + ") - fd agent install 로 다시 깔거나 fd agent uninstall 로 걷는다"})
	default:
		out = append(out, healthLine{true, agentOffNotInstalled})
	}
	if f.RunCheckout && !(f.Installed && f.Rec.Dev) {
		out = append(out, healthLine{true, "fd agent 가 저장소 체크아웃에서 돈다(" + f.Run.Root + ") - 설치본으로 돌리려면 fd agent install"})
	}
	if !f.Installed {
		return out
	}
	if !f.Root.Healthy {
		out = append(out, healthLine{true, "서비스가 가리키는 판이 없다(" + f.Root.Path + ") - 세션을 하나 열면 훅이 새 판을 후보로 내고, 아니면 fd agent install"})
	}
	if f.StaleTmpl {
		out = append(out, healthLine{true, "서비스 진입 스크립트(launch)가 이 판의 틀과 다르다 - fd agent install 로 다시 깐다"})
	}
	if f.Rec.Dev {
		out = append(out, healthLine{true, "서비스가 저장소 체크아웃에서 돈다(--dev, " + f.Root.Path + ") - 판을 안 올린다"})
	}
	if f.Rec.Pinned {
		out = append(out, healthLine{false, "서비스 판이 " + orDash(f.Root.Version) + " 에 고정됐다(--pin) - 훅이 판을 안 올린다(풀기: 고정 없이 fd agent install)"})
	}
	if f.Failed.V == 1 && f.Failed.Root != f.Root.Path {
		still := "" // 「옛 판으로 돈다」는 도는 동안만 참이다(꺼짐이면 첫 줄이 그 사정을 말한다)
		if f.Running {
			still = " - 옛 판으로 돈다"
		}
		out = append(out, healthLine{true, "새 판 " + orDash(f.Failed.Version) + " 이 검증에 졌다" + still + "(" + clip(f.Failed.Why, 160) +
			") · 다시 재려면 그 판의 세션에서 fd agent install"})
	}
	if f.Next.Path != "" && f.Next.Path != f.Root.Path && !f.Failed.names(f.Next.Path, f.Next.Version) {
		out = append(out, healthLine{false, "판 넘김 대기 - 후보 " + orDash(f.Next.Version) + "(도는 agent 가 30초 안에 잰다)"})
	}
	// 설치본이 이미 검증에 진 판이면 「새 세션을 열면 넘어간다」가 거짓이다 - 위의 검증 실패 줄이 그 사정을 말한다.
	if rv, ok := judge.ParsePluginVersion(f.Run.Version); ok && f.Running && f.Run.Service && !f.Rec.Pinned && !f.Rec.Dev {
		if iv, ok := judge.ParsePluginVersion(f.CacheVersion); ok && judge.ComparePluginVersion(rv, iv) < 0 && !failedVersion(f.Failed, iv) {
			out = append(out, healthLine{false, "fd agent 판 " + f.Run.Version + " < 설치본 " + f.CacheVersion + " - 새 세션을 열면 넘어간다"})
		}
	}
	return out
}

// failedVersion 은 검증 실패 기록이 판 v 를 짚는가다(판 비교 - 문자열 꼴이 달라도 같은 판이면 같다). 순수 함수다.
func failedVersion(r agentFailRec, v judge.PluginVersion) bool {
	fv, ok := judge.ParsePluginVersion(r.Version)
	return r.V == 1 && ok && judge.ComparePluginVersion(fv, v) == 0
}

// agentBannerTail 은 SessionStart 첫 줄 꼬리다 - 이 세션이 받는 곳을 적고(receiver) 그 서버 토큰이 기기 토큰(device)이고 agent 가 꺼졌을
// 때만 낸다. 순수 함수다.
func agentBannerTail(f agentHealthFacts, receiver, device bool) string {
	if !f.Supported || !receiver || !device || f.Running {
		return ""
	}
	switch {
	case f.Installed && f.Ctl == "loaded":
		return " · fd agent 다시 뜨는 중(서비스 " + f.Rec.Label + " - 안 뜨면 fd agent status)"
	case f.Installed:
		return " · fd agent 꺼짐 - 서비스는 깔렸는데 안 돈다(fd agent status)"
	case f.DefOnly != "":
		return " · fd agent 꺼짐 - 서비스 정의만 남았다(fd agent install)"
	}
	return " · fd agent 꺼짐 - 이 기기 세션에 보드 알림이 안 울린다(한 번: fd agent install)"
}

// RenderAgentSetup 은 fd setup 의 초인종 절이다(PlanSetup 밖 - codex 절과 같은 까닭: Ready 의 뜻을 가르지 않는다). 이 기기가 그 서버에 기기
// 토큰을 쥐었을 때만 낸다. 순수 함수다.
func RenderAgentSetup(f agentHealthFacts, device bool) string {
	if !f.Supported || !device {
		return ""
	}
	var b strings.Builder
	b.WriteString("\n■ 보드 알림 초인종(fd agent) - 이 기기 세션이 받으려면(위 판정과 따로다)\n")
	lines := agentHealthLines(f)
	switch {
	case f.Running:
		b.WriteString("  ✓ " + lines[0].Text + "\n")
	case f.Installed:
		b.WriteString("  " + lines[0].Text + "\n    $ fd agent status\n")
	default:
		b.WriteString("  사용자 서비스가 안 깔렸다 - 보드 알림이 이 기기 세션에 안 울린다.\n    $ fd agent install\n")
		b.WriteString("    왜: 로그인 · 재부팅 뒤에도 fd agent 가 저절로 뜨고, 플러그인 판이 오르면 새 판으로 넘어간다\n")
	}
	for _, l := range lines[1:] {
		if l.Warn {
			b.WriteString("  ! " + l.Text + "\n")
		}
	}
	return b.String()
}

// osUserName 은 기본 라벨의 사용자 이름이다(launchd 라벨 무리 com.<사용자>.flightdeck-* - 보드 install.sh 의 id -un 과 같은 값).
func osUserName() string {
	if u, err := user.Current(); err == nil {
		return u.Username
	}
	return ""
}
